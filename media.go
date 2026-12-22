package main

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"

	"github.com/pion/rtp"
)

// Bind only even ports, leaving adjacent RTCP ports unused. Advance across
// calls so that late packets normally arrive at a closed socket.
type mediaPool struct {
	bind, advertised  netip.Addr
	mu                sync.Mutex
	first, last, next int
}

func newMediaPool(listen, advertise string, first, last int) (*mediaPool, error) {
	bind, err := netip.ParseAddrPort(listen)
	if err != nil || !bind.Addr().Is4() {
		return nil, errors.New("listen must be an IPv4 address and port")
	}
	public, err := netip.ParseAddrPort(advertise)
	if err != nil || !public.Addr().Is4() || public.Addr().IsUnspecified() || public.Addr().IsMulticast() {
		return nil, errors.New("advertise must specify a reachable IPv4 address and port")
	}
	if first < 1024 || first%2 != 0 || last > 65535 || last < first+2 {
		return nil, errors.New("invalid RTP range: start must be even and include at least two even ports above 1023")
	}
	return &mediaPool{bind: bind.Addr(), advertised: public.Addr(), first: first, last: last, next: first}, nil
}

func (p *mediaPool) listen() (*net.UDPConn, error) {
	var err error
	for i := p.first; i <= p.last; i += 2 {
		port := p.next
		p.next += 2
		if p.next > p.last {
			p.next = p.first
		}
		var conn *net.UDPConn
		conn, err = net.ListenUDP("udp4", &net.UDPAddr{IP: p.bind.AsSlice(), Port: port})
		if err == nil {
			return conn, nil
		}
	}
	return nil, err
}

type mediaBridge struct {
	monitor        *supervision
	caller, callee *net.UDPConn
	ip             netip.Addr
	offer          audio
	wg             sync.WaitGroup
	store          *recordClient
	from, to       string
	record         *recording
	trace          *callTrace
	mu             sync.Mutex
	pair           [2]*mediaPeer
	held, third    *mediaPeer
	peers          map[*mediaPeer]bool
	codec          byte
	stop           chan struct{}
	started        bool
}

func (p *mediaPool) reserve(offer audio) (*mediaBridge, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, err := p.listen()
	if err != nil {
		return nil, err
	}
	b, err := p.listen()
	if err != nil {
		a.Close()
		return nil, err
	}
	return &mediaBridge{caller: a, callee: b, ip: p.advertised, offer: offer}, nil
}

func (b *mediaBridge) close() {
	if b.stop != nil {
		close(b.stop)
	}
	for p := range b.peers {
		p.conn.Close()
	}
	b.caller.Close()
	b.callee.Close()
	b.wg.Wait()
	if b.record != nil {
		b.record.finish()
	}
}

func localPort(c *net.UDPConn) uint16 {
	return c.LocalAddr().(*net.UDPAddr).AddrPort().Port()
}

func (b *mediaBridge) outboundSDP() []byte {
	return b.offer.describe(b.ip, localPort(b.callee))
}

func (b *mediaBridge) connect(answer audio, caller, callee string) []byte {
	var allowed [128]bool
	for _, pt := range answer.formats {
		if !slices.Contains(b.offer.formats, pt) {
			return nil
		}
		switch pt {
		case "0":
			allowed[0] = true
		case "8":
			allowed[8] = true
		}
	}
	a, errA := netip.ParseAddrPort(caller)
	c, errB := netip.ParseAddrPort(callee)
	if errA != nil || errB != nil || !allowed[0] && !allowed[8] {
		return nil
	}
	left := &mediaPeer{conn: b.caller, ip: a.Addr().Unmap(), sdp: b.offer.endpoint}
	right := &mediaPeer{conn: b.callee, ip: c.Addr().Unmap(), sdp: answer.endpoint}
	b.pair = [2]*mediaPeer{left, right}
	b.peers = map[*mediaPeer]bool{left: true, right: true}
	b.stop = make(chan struct{})
	if answer.formats[0] == "8" {
		b.codec = 8
	}
	b.record = b.store.startTracked(b.from, b.to, "", b.trace)
	b.wg.Go(func() { left.forward(b, allowed) })
	b.wg.Go(func() { right.forward(b, allowed) })
	return answer.describe(b.ip, localPort(b.caller))
}

type mediaPeer struct {
	conn    *net.UDPConn
	ip      netip.Addr
	sdp     netip.AddrPort
	mu      sync.Mutex
	remote  netip.AddrPort
	samples []int16 // guarded by bridge.mu, only used in a conference
}

// Symmetric RTP. Never dial an address supplied in SDP. Behind NAT the
// translated port is learned once from valid RTP on the SIP peer's IP.
func (p *mediaPeer) accept(src netip.AddrPort) bool {
	if src.Addr() != p.ip || (p.sdp.Addr() == p.ip && src.Port() != p.sdp.Port()) {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.remote.IsValid() {
		p.remote = src
	}
	return src == p.remote
}

func (p *mediaPeer) forward(b *mediaBridge, allowed [128]bool) {
	var buf [2049]byte
	var packet rtp.Packet
	for {
		n, src, err := p.conn.ReadFromUDPAddrPort(buf[:])
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		if n == len(buf) || packet.Unmarshal(buf[:n]) != nil || packet.Version != 2 ||
			!allowed[packet.PayloadType] || len(packet.Payload) == 0 || !p.accept(src) {
			continue
		}
		b.route(p, &packet, buf[:n])
	}
}

func (p *mediaPeer) send(data []byte) {
	p.mu.Lock()
	dst := p.remote
	p.mu.Unlock()
	if dst.IsValid() {
		_, _ = p.conn.WriteToUDPAddrPort(data, dst)
	}
}
