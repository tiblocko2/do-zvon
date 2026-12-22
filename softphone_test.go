package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/emiago/sipgo/sip"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
	"github.com/zaf/g711"
)

func checkWebPhone(t *testing.T, c *control, addr string, pool *mediaPool, a, b *phone) {
	var err error
	c.gateway, err = newGateway(addr, pool)
	if err != nil {
		t.Fatal(err)
	}
	defer c.gateway.mux.Close()
	h := httptest.NewServer(c.handler(rand.Text(), addr))
	defer h.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	dial := func(origin string) (*websocket.Conn, error) {
		sock, _, err := websocket.Dial(ctx, h.URL+"/phone/socket", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {origin}}})
		return sock, err
	}
	if ws, err := dial("https://other.test"); err == nil {
		ws.CloseNow()
		t.Fatal("accepted cross-origin login")
	}
	read := func(ws *websocket.Conn, kind string) phoneMessage {
		t.Helper()
		var msg phoneMessage
		if err := wsjson.Read(ctx, ws, &msg); err != nil || msg.Type != kind {
			t.Fatalf("expected %s, got %s: %v", kind, msg.Type, err)
		}
		return msg
	}
	login := func(pw string) *websocket.Conn {
		ws, err := dial(h.URL)
		if err != nil {
			t.Fatal(err)
		}
		if err = wsjson.Write(ctx, ws, phoneMessage{Type: "login", Number: b.number, Password: pw, LocalAudio: true}); err != nil {
			t.Fatal(err)
		}
		return ws
	}
	bad := login(rand.Text())
	if read(bad, "error").Code != 403 {
		t.Fatal("accepted wrong password")
	}
	bad.CloseNow()
	web := login(b.password)
	defer web.CloseNow()
	if r := read(web, "ready"); r.Number != b.number || !r.Recording || r.Domain != c.Domain {
		t.Fatal("wrong web registration")
	}
	a.auth(a.start(sip.REGISTER, a.number))
	a.read("SIP/2.0 200")
	inv := a.start(sip.INVITE, b.number)
	a.auth(inv)
	a.read("SIP/2.0 100")
	a.read("SIP/2.0 180")
	incoming := read(web, "incoming")
	if incoming.Number != a.number || incoming.ID == "" {
		t.Fatal("missing caller information")
	}
	if err := wsjson.Write(ctx, web, phoneMessage{Type: "hangup", ID: incoming.ID}); err != nil {
		t.Fatal(err)
	}
	a.follow(inv, a.read("SIP/2.0 603").(*sip.Response), sip.ACK, false)
	read(web, "end")
	replacement := login(b.password)
	defer replacement.CloseNow()
	read(replacement, "ready")
	web.CloseNow()
	if err := wsjson.Write(ctx, replacement, phoneMessage{Type: "dial", ID: "test", Number: "101", SDP: "malformed"}); err != nil {
		t.Fatal(err)
	}
	if read(replacement, "end").Code != 488 {
		t.Fatal("bad SDP accepted")
	}
	if rows := testRows(t, c); len(rows) != 0 {
		t.Fatal("recorded an unanswered call")
	}

	// Supply a real offer but never run the ICE checks, just like a
	// browser with no usable local candidate for 127.0.0.1.
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	if _, err = pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio); err != nil {
		t.Fatal(err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	inv = a.start(sip.INVITE, b.number)
	a.auth(inv)
	a.read("SIP/2.0 100")
	a.read("SIP/2.0 180")
	id := read(replacement, "incoming").ID
	write := func(msg phoneMessage) {
		t.Helper()
		msg.ID = id
		if err := wsjson.Write(ctx, replacement, msg); err != nil {
			t.Fatal(err)
		}
	}
	write(phoneMessage{Type: "answer", SDP: offer.SDP})
	if !read(replacement, "sdp").LocalAudio {
		t.Fatal("no fallback available")
	}
	read(replacement, "local-audio")
	write(phoneMessage{Type: "audio-ready"})
	ok := a.read("SIP/2.0 200").(*sip.Response)
	a.follow(inv, ok, sip.ACK, true)
	read(replacement, "connected")
	remote, valid := parseAudio(ok.Body())
	if !valid {
		t.Fatal("bad audio answer")
	}
	// Pin the two symmetric RTP endpoints before checking both directions.
	left := packet(0, 0x32)
	right := packet(0, 0x51)
	for range 3 {
		sendMedia(t, a.media, remote.endpoint, left)
		write(phoneMessage{Type: "samples", Samples: g711.DecodeUlaw(right[12:])})
		time.Sleep(15 * time.Millisecond)
	}
	var buf [512]byte
	a.media.SetReadDeadline(time.Now().Add(time.Second))
	n, _, err := a.media.ReadFromUDPAddrPort(buf[:])
	var got rtp.Packet
	if err != nil || got.Unmarshal(buf[:n]) != nil || got.PayloadType != 0 || !bytes.Equal(got.Payload, right[12:]) {
		t.Fatal("missing WebSocket to SIP audio", err)
	}
	if !bytes.Equal(read(replacement, "samples").Samples, g711.DecodeUlaw(left[12:])) {
		t.Fatal("missing SIP to WebSocket audio")
	}
	drain(a)
	control := func(action, want string) {
		t.Helper()
		write(phoneMessage{Type: "control", State: action})
		for {
			var msg phoneMessage
			if err := wsjson.Read(ctx, replacement, &msg); err != nil {
				t.Fatal(err)
			}
			if msg.Type == "samples" {
				continue
			}
			if msg.Type != "state" || msg.State != want || msg.ID != id {
				t.Fatalf("%s: unexpected response %+v", action, msg)
			}
			break
		}
	}
	control("hold", "hold")
	music(t, a)
	control("resume", "talk")
	a.follow(inv, ok, sip.BYE, true)
	a.read("SIP/2.0 200")
	checkRecording(t, c, true)
}

func TestPhoneModule(t *testing.T) {
	c := &control{gateway: &gateway{}, allocation: &allocation{Register: true}}
	r := httptest.NewRequest("GET", "http://localhost/phone/socket", nil)
	r.Header.Set("Origin", "http://localhost")
	w := httptest.NewRecorder()
	c.handler("key", "").ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("accepted login with calls disabled")
	}
}
