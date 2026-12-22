package main

import (
	"crypto/rand"
	"encoding/binary"
	"math"
	"net"
	"net/netip"
	"time"

	"github.com/pion/rtp"
	"github.com/zaf/g711"
)

// A bridge has either two directly connected peers, an isolated music
// listener (optionally alongside a private pair), or three mixed peers.
// The signalling loop is the sole writer of the topology and peer set.
func (b *mediaBridge) attach(conn *net.UDPConn, source netip.Addr, answer audio) *mediaPeer {
	p := &mediaPeer{conn: conn, ip: source, sdp: answer.endpoint}
	b.peers[p] = true
	var allowed [128]bool
	allowed[b.codec] = true
	b.wg.Go(func() { p.forward(b, allowed) })
	return p
}

func (b *mediaBridge) remove(p *mediaPeer) {
	delete(b.peers, p)
	p.conn.Close()
}

func (b *mediaBridge) switchTo(left, right, held, third *mediaPeer) {
	b.disconnectMonitor()
	b.mu.Lock()
	defer b.mu.Unlock()
	for p := range b.peers {
		p.samples = nil
	}
	b.pair = [2]*mediaPeer{left, right}
	b.held, b.third = held, third
	if !b.started && (held != nil || third != nil) {
		b.started = true
		b.wg.Go(b.generate)
	}
}

// Silence on hold, and no audio from a private consultation in another
// pair's WAV. Close the old queue before enabling the new pair.
func (b *mediaBridge) recordingFor(from, to, third string, t *callTrace) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.record != nil {
		b.record.finish()
	}
	b.record = b.store.startTracked(from, to, third, t)
}

func (b *mediaBridge) route(p *mediaPeer, packet *rtp.Packet, data []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.third != nil || b.monitor != nil {
		if p != b.pair[0] && p != b.pair[1] && p != b.third {
			return
		}
		decode := g711.DecodeUlawFrame
		if packet.PayloadType == 8 {
			decode = g711.DecodeAlawFrame
		}
		// Bound each participant's jitter buffer to 120 ms.
		if len(p.samples)+len(packet.Payload) <= 960 {
			for _, v := range packet.Payload {
				p.samples = append(p.samples, decode(v))
			}
		}
		if b.third != nil {
			return
		}
	}
	for i, src := range b.pair {
		if src == p {
			if b.monitor == nil || !b.monitor.speaksTo(1-i) {
				b.pair[1-i].send(data)
			}
			if b.record != nil {
				b.record.push(i, data)
			}
			return
		}
	}
}

const frameSamples = 160

type pcmFrame [frameSamples]int16

// An original arpeggio with a soft attack and decay, at 8 kHz.
func musicFrame(tick int) (samples pcmFrame) {
	notes := [...]float64{293.66, 369.99, 440, 554.37, 493.88, 440, 369.99, 329.63, 246.94, 293.66, 369.99, 440, 392, 329.63, 293.66, 220}
	f := notes[tick/20%len(notes)]
	for i := range samples {
		t := float64(tick%20*frameSamples+i) / 8000
		envelope := min(1, t*50) * math.Exp(-6*t) * min(1, (0.4-t)*40)
		samples[i] = int16(envelope * (3600*math.Sin(2*math.Pi*f*t) + 950*math.Sin(4*math.Pi*f*t)))
	}
	return
}

func mixed(a, b pcmFrame) (out pcmFrame) {
	for i := range out {
		out[i] = int16((int(a[i]) + int(b[i])) / 2)
	}
	return
}

func renderPacket(h rtp.Header, frame pcmFrame) []byte {
	encode := g711.EncodeUlawFrame
	if h.PayloadType == 8 {
		encode = g711.EncodeAlawFrame
	}
	p := rtp.Packet{Header: h, Payload: make([]byte, frameSamples)}
	for i, v := range frame {
		p.Payload[i] = encode(v)
	}
	data, _ := p.Marshal()
	return data
}

func (b *mediaBridge) generate() {
	timer := time.NewTicker(20 * time.Millisecond)
	defer timer.Stop()
	var seed [10]byte
	rand.Read(seed[:])
	h := rtp.Header{Version: 2, PayloadType: b.codec, SSRC: binary.BigEndian.Uint32(seed[:]), Timestamp: binary.BigEndian.Uint32(seed[4:]), SequenceNumber: binary.BigEndian.Uint16(seed[8:])}
	for tick := 0; ; tick++ {
		select {
		case <-b.stop:
			return
		case <-timer.C:
		}
		h.SequenceNumber++
		h.Timestamp += frameSamples
		b.mu.Lock()
		if b.held != nil {
			b.held.send(renderPacket(h, musicFrame(tick)))
		} else if b.third != nil {
			b.mix(h)
		} else if b.monitor != nil {
			b.supervise(h)
		}
		b.mu.Unlock()
	}
}

type supervision struct {
	mode         string
	side         int
	audio, voice chan pcmFrame
	stop, done   chan struct{}
	disconnected func()
}

func newSupervision() *supervision {
	return &supervision{audio: make(chan pcmFrame, 5), voice: make(chan pcmFrame, 5), stop: make(chan struct{}), done: make(chan struct{})}
}

func (m *supervision) speaksTo(side int) bool {
	return m.mode == "barge" || m.mode == "whisper" && m.side == side
}

func (b *mediaBridge) connectMonitor(m *supervision) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.monitor = m
	if !b.started {
		b.started = true
		b.wg.Go(b.generate)
	}
}

// The monitor is scoped to this exact pair. Never follow a transfer,
// a private consultation or a conference, even with the same call ID.
func (b *mediaBridge) disconnectMonitor() {
	if b == nil || b.monitor == nil {
		return
	}
	b.mu.Lock()
	m := b.monitor
	b.monitor = nil
	for _, p := range b.pair {
		p.samples = nil
	}
	b.mu.Unlock()
	close(m.done)
	m.disconnected()
}

func (b *mediaBridge) supervise(h rtp.Header) {
	m := b.monitor
	var input [2]pcmFrame
	for i, p := range b.pair {
		n := copy(input[i][:], p.samples)
		p.samples = p.samples[:copy(p.samples, p.samples[n:])]
	}
	select {
	case m.audio <- mixed(input[0], input[1]):
	default:
	}
	var voice pcmFrame
	select {
	case voice = <-m.voice:
	default:
	}
	for i, p := range b.pair {
		if !m.speaksTo(i) {
			continue
		}
		audio := input[1-i]
		if voice != (pcmFrame{}) {
			audio = mixed(audio, voice)
		}
		p.send(renderPacket(h, audio))
	}
}

func (b *mediaBridge) mix(h rtp.Header) {
	peers := [3]*mediaPeer{b.pair[0], b.pair[1], b.third}
	var input [3]pcmFrame
	for i, p := range peers {
		n := copy(input[i][:], p.samples)
		p.samples = p.samples[:copy(p.samples, p.samples[n:])]
	}
	for i, p := range peers {
		// Each participant hears only the two other voices.
		data := renderPacket(h, mixed(input[(i+1)%3], input[(i+2)%3]))
		p.send(data)
		if i == 0 && b.record != nil {
			b.record.push(0, renderPacket(h, input[0]))
			b.record.push(1, data)
		}
	}
}
