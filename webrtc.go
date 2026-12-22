package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/zaf/g711"
)

// ICE Lite responds to checks on one published UDP port per branch.
// The gateway's SIP and clear RTP legs stay inside this PBX.
type gateway struct {
	addr     netip.AddrPort
	mux      io.Closer
	api      *webrtc.API
	loopback bool
}

var pcmu = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypePCMU, ClockRate: 8000, Channels: 1}

func newGateway(listen string, pool *mediaPool) (*gateway, error) {
	addr, err := netip.ParseAddrPort(listen)
	if err != nil {
		return nil, err
	}
	m := &webrtc.MediaEngine{}
	if err = m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: pcmu, PayloadType: 0}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	var settings webrtc.SettingEngine
	settings.SetLite(true)
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	settings.SetIncludeLoopbackCandidate(true)
	if addr.Addr().IsUnspecified() {
		addr = netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), addr.Port())
	}
	if pool.bind != pool.advertised {
		err = settings.SetICEAddressRewriteRules(webrtc.ICEAddressRewriteRule{External: []string{pool.advertised.String()}, AsCandidateType: webrtc.ICECandidateTypeHost, Mode: webrtc.ICEAddressRewriteReplace})
		if err != nil {
			return nil, err
		}
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: pool.bind.AsSlice(), Port: pool.first + 1})
	if err != nil {
		return nil, err
	}
	mux := webrtc.NewICEUDPMux(nil, conn)
	settings.SetICEUDPMux(mux)
	return &gateway{addr: addr, mux: mux, api: webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(settings)), loopback: pool.advertised.IsLoopback()}, nil
}

type rtcMedia struct {
	pc       *webrtc.PeerConnection
	socket   *net.UDPConn
	local    *webrtc.TrackLocalStaticRTP
	remote   atomic.Pointer[netip.AddrPort]
	ip       netip.Addr
	fallback *webCall
}

func (m *rtcMedia) close() { m.socket.Close(); m.pc.Close() }
func (m *rtcMedia) sdp() []byte {
	return (audio{formats: []string{"0"}}).describe(m.ip, localPort(m.socket))
}

func (call *webCall) media(offer string) (*rtcMedia, error) {
	g := call.phone.c.gateway
	pc, err := g.api.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return nil, err
	}
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: g.addr.Addr().AsSlice()})
	if err != nil {
		pc.Close()
		return nil, err
	}
	m := &rtcMedia{pc: pc, socket: socket, ip: g.addr.Addr()}
	ready := make(chan struct{}, 1)
	failed := make(chan struct{}, 1)
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		switch state {
		case webrtc.PeerConnectionStateConnected:
			select {
			case ready <- struct{}{}:
			default:
			}
		case webrtc.PeerConnectionStateFailed:
			select {
			case failed <- struct{}{}:
			default:
			}
		}
	})
	if err = m.negotiate(call, offer, ready, failed); err != nil {
		m.close()
		return nil, err
	}
	return m, nil
}
func (m *rtcMedia) negotiate(call *webCall, offer string, ready, failed <-chan struct{}) error {
	pc := m.pc
	track, err := webrtc.NewTrackLocalStaticRTP(pcmu, "audio", "do-zvon")
	if err != nil {
		return err
	}
	m.local = track
	sender, err := pc.AddTrack(track)
	if err != nil {
		return err
	}
	go func() {
		for {
			if _, _, err := sender.ReadRTCP(); err != nil {
				return
			}
		}
	}()
	pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			p, _, err := t.ReadRTP()
			if err != nil {
				return
			}
			dst := m.remote.Load()
			if dst == nil || p.PayloadType != 0 || len(p.Payload) > 1500 {
				continue
			}
			// Never forward WebRTC-specific header extensions to a SIP endpoint.
			clean := rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: p.SequenceNumber, Timestamp: p.Timestamp, SSRC: p.SSRC, Marker: p.Marker}, Payload: p.Payload}
			if b, err := clean.Marshal(); err == nil {
				_, _ = m.socket.WriteToUDPAddrPort(b, *dst)
			}
		}
	})
	if err = pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return err
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err = pc.SetLocalDescription(answer); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(call.ctx, 10*time.Second)
	defer cancel()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-gathered:
	}
	call.phone.send(phoneMessage{Type: "sdp", ID: call.id, SDP: pc.LocalDescription().SDP, LocalAudio: call.phone.localAudio})
	var fallback <-chan time.Time
	if call.phone.localAudio {
		fallback = time.After(2 * time.Second)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ready:
		go func() {
			select {
			case <-failed:
				call.cancel()
			case <-call.ctx.Done():
			}
		}()
		return nil
	case <-failed:
		if !call.phone.localAudio {
			return io.ErrUnexpectedEOF
		}
	case <-fallback:
	}
	// Firefox and Edge may not gather any compatible local candidate for
	// 127.0.0.1. Switch only this leg, before creating/answering a SIP call.
	pc.Close()
	m.fallback = call
	call.phone.send(phoneMessage{Type: "local-audio", ID: call.id})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-call.audioReady:
		return nil
	}
}

// Only the PBX bridge port crosses from SDP. The gateway always sends
// packets to its configured local SIP peer, including inside Docker.
func (m *rtcMedia) connect(port uint16) {
	dst := netip.AddrPortFrom(m.ip, port)
	if m.fallback != nil {
		go m.sendLocalAudio(dst)
	}
	m.remote.Store(&dst)
	go func() {
		var buf [2048]byte
		// WebRTC uses one SSRC for the outgoing track. Keep its clock
		// continuous across changes of SIP peers, music and mixer output.
		var seq uint16
		var stamp uint32
		for {
			n, src, err := m.socket.ReadFromUDPAddrPort(buf[:])
			if err != nil {
				return
			}
			var p rtp.Packet
			if src == dst && p.Unmarshal(buf[:n]) == nil && p.PayloadType == 0 {
				if c := m.fallback; c != nil {
					c.phone.send(phoneMessage{Type: "samples", ID: c.id, Samples: g711.DecodeUlaw(p.Payload)})
				} else {
					p.SequenceNumber, p.Timestamp = seq, stamp
					seq++
					stamp += uint32(len(p.Payload))
					_ = m.local.WriteRTP(&p)
				}
			}
		}
	}()
}

// One mono PCM16 frame (20 ms, 8 kHz) per message on the authenticated
// phone socket. The server owns the RTP headers and fixes the destination.
func (m *rtcMedia) sendLocalAudio(dst netip.AddrPort) {
	c := m.fallback
	var seed [10]byte
	rand.Read(seed[:])
	p := rtp.Packet{Header: rtp.Header{Version: 2, Marker: true,
		SSRC: binary.BigEndian.Uint32(seed[:]), Timestamp: binary.BigEndian.Uint32(seed[4:]), SequenceNumber: binary.BigEndian.Uint16(seed[8:])}}
	for {
		select {
		case <-c.ctx.Done():
			return
		case data := <-c.samples:
			p.Payload = g711.EncodeUlaw(data)
			buf, err := p.Marshal()
			if err != nil {
				return
			}
			if _, err = m.socket.WriteToUDPAddrPort(buf, dst); err != nil {
				return
			}
			p.SequenceNumber++
			p.Timestamp += 160
			p.Marker = false
		}
	}
}
