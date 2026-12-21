package main

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/emiago/sipgo/sip"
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
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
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
		if err = wsjson.Write(ctx, ws, phoneMessage{Type: "login", Number: b.number, Password: pw}); err != nil {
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
	a.follow(inv, a.read("SIP/2.0 486").(*sip.Response), sip.ACK, false)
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
