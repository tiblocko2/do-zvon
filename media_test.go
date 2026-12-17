package main

import (
	"bytes"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func testSocket(t *testing.T) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func testSDP(c *net.UDPConn, formats string) []byte {
	return fmt.Appendf(nil, "v=0\r\no=phone 42 1 IN IP4 127.0.0.1\r\ns=test\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio %d RTP/AVP %s\r\na=sendrecv\r\n", localPort(c), formats)
}

func TestAudioSDP(t *testing.T) {
	input := string(testSDP(testSocket(t), "111 8 0"))
	a, ok := parseAudio([]byte(input))
	if !ok || strings.Join(a.formats, " ") != "8 0" {
		t.Fatal("missing G.711 codecs")
	}
	for _, bad := range []string{
		"", "v=0\r\ns=offer\r\n",
		strings.Replace(input, "audio", "video", 1),
		strings.Replace(input, "111 8 0", "111", 1),
		strings.Replace(input, "RTP/AVP", "RTP/SAVP", 1),
		strings.Replace(input, "sendrecv", "inactive", 1),
		strings.ReplaceAll(input, "127.0.0.1", "0.0.0.0"),
		strings.Replace(input, fmt.Sprint(a.endpoint.Port())+" RTP", "0 RTP", 1),
		input + "a=rtpmap:8 opus/48000/2\r\n",
		input + "m=video 4010 RTP/AVP 96\r\n",
	} {
		if _, ok := parseAudio([]byte(bad)); ok {
			t.Errorf("accepted incompatible SDP: %q", bad)
		}
	}
}

func packet(pt, mark byte) []byte {
	data := []byte{0x80, pt, 0, 1, 0, 0, 0, 160, 1, 2, 3, mark}
	return append(data, bytes.Repeat([]byte{mark, mark + 1}, 80)...)
}

func sendMedia(t *testing.T, c *net.UDPConn, to netip.AddrPort, data []byte) {
	t.Helper()
	if _, err := c.WriteToUDPAddrPort(data, to); err != nil {
		t.Fatal(err)
	}
}

// Prime both NAT mappings, then verify the unmodified payload and the
// source port on both return paths. The first datagrams may be discarded.
func checkAudio(t *testing.T, a, b *net.UDPConn, toA, toB netip.AddrPort, format string) {
	t.Helper()
	pt := byte(8)
	if format == "0" {
		pt = 0
	}
	left, right := packet(pt, 0x32), packet(pt, 0x51)
	receive := func(c *net.UDPConn, from netip.AddrPort, want []byte) bool {
		var buf [512]byte
		c.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		n, src, err := c.ReadFromUDPAddrPort(buf[:])
		if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
			return false
		}
		if err != nil || src != from || !bytes.Equal(buf[:n], want) {
			t.Fatalf("RTP from %v, expected %v, %d bytes: %v", src, from, n, err)
		}
		return true
	}
	var gotA, gotB bool
	for i := 0; i < 15 && (!gotA || !gotB); i++ {
		sendMedia(t, a, toA, left)
		sendMedia(t, b, toB, right)
		gotA = gotA || receive(a, toA, right)
		gotB = gotB || receive(b, toB, left)
	}
	if !gotA || !gotB {
		t.Fatalf("RTP missing: caller=%v callee=%v", gotA, gotB)
	}
}

func TestSymmetricRTP(t *testing.T) {
	ip := netip.MustParseAddr("192.0.2.1")
	p := mediaPeer{ip: ip, sdp: netip.MustParseAddrPort("10.0.0.5:4000")}
	if p.accept(netip.MustParseAddrPort("192.0.2.2:4000")) ||
		!p.accept(netip.AddrPortFrom(ip, 5010)) || p.accept(netip.AddrPortFrom(ip, 5020)) {
		t.Fatal("NAT mapping not pinned to first source on SIP peer IP")
	}
}

func TestMediaPool(t *testing.T) {
	const addr = "127.0.0.1:5060"
	for _, ports := range [][2]int{{0, 100}, {10001, 10003}, {16000, 16001}, {10000, 65536}} {
		if _, err := newMediaPool(addr, addr, ports[0], ports[1]); err == nil {
			t.Errorf("accepted range %v", ports)
		}
	}
	pool, err := newMediaPool(addr, addr, 33000, 33007)
	if err != nil {
		t.Fatal(err)
	}
	a, b := testSocket(t), testSocket(t)
	offer, _ := parseAudio(testSDP(a, "8"))
	answer, _ := parseAudio(testSDP(b, "8"))
	bridge, err := pool.reserve(offer)
	if err != nil {
		t.Fatal(err)
	}
	c, d := testSocket(t), testSocket(t)
	otherOffer, _ := parseAudio(testSDP(c, "0"))
	otherAnswer, _ := parseAudio(testSDP(d, "0"))
	other, err := pool.reserve(otherOffer)
	if err != nil {
		t.Fatal(err)
	}
	defer other.close()
	if extra, err := pool.reserve(offer); err == nil {
		extra.close()
		t.Fatal("exceeded range")
	}
	if bridge.connect(audio{formats: []string{"0"}}, addr, addr) != nil {
		t.Fatal("accepted unoffered codec")
	}
	if bridge.connect(answer, addr, addr) == nil {
		t.Fatal("answer rejected")
	}
	if other.connect(otherAnswer, addr, addr) == nil {
		t.Fatal("second call rejected")
	}
	ip := netip.MustParseAddr("127.0.0.1")
	toA := netip.AddrPortFrom(ip, localPort(bridge.caller))
	toB := netip.AddrPortFrom(ip, localPort(bridge.callee))
	toC := netip.AddrPortFrom(ip, localPort(other.caller))
	toD := netip.AddrPortFrom(ip, localPort(other.callee))
	checkAudio(t, a, b, toA, toB, "8")
	checkAudio(t, c, d, toC, toD, "0")
	// After locking both endpoints, neither spoofed nor malformed packets may pass.
	sendMedia(t, c, toA, packet(8, 7))
	sendMedia(t, a, toA, packet(0, 8))
	sendMedia(t, a, toA, []byte("bad"))
	sendMedia(t, a, toA, packet(8, 9))
	b.SetReadDeadline(time.Now().Add(time.Second))
	var buf [512]byte
	for {
		n, _, err := b.ReadFromUDPAddrPort(buf[:])
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(buf[:n], packet(8, 0x32)) {
			continue
		}
		if !bytes.Equal(buf[:n], packet(8, 9)) {
			t.Fatal("unexpected packet forwarded")
		}
		break
	}
	bridge.close()
	checkAudio(t, c, d, toC, toD, "0")
	again, err := pool.reserve(offer)
	if err != nil {
		t.Fatal("ports leaked", err)
	}
	again.close()
}
