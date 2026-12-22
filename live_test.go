package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/pion/rtp"
	"github.com/zaf/g711"
)

func (p portalTest) live() liveCall {
	p.t.Helper()
	var rows []liveCall
	if err := json.Unmarshal(p.call("root", "GET", "live", "", 200), &rows); err != nil || len(rows) != 1 {
		p.t.Fatalf("unexpected live list %v %+v", err, rows)
	}
	return rows[0]
}

func TestLivePolicy(t *testing.T) {
	for i, tpl := range standardTemplates {
		if !tpl.valid() || tpl.allows(viewLive) != (i == 0 || i == 2 || i == 4 || i == 6) {
			t.Error(tpl.Name)
		}
		for _, right := range []string{moveLive, endLive, hearLive, coachLive, joinLive} {
			if tpl.allows(right) != (i == 0) {
				t.Error(tpl.Name, right)
			}
		}
	}
	for _, p := range []policy{{[]string{viewLive, coachLive}, "own"}, {[]string{hearLive}, "branch"}, {[]string{endLive}, "branch"}} {
		if p.valid() {
			t.Error(p)
		}
	}
	c := &control{}
	p := portalTest{t, c.handler("root", "")}
	p.call("", "GET", "live", "", 401)
	for _, right := range []string{listen, hearLive, coachLive, joinLive, moveLive, endLive} {
		u := &storedUser{portalUser: portalUser{policy: policy{[]string{viewLive, right}, "branch"}}}
		for _, act := range []string{"listen", "whisper", "barge", "hangup", "transfer"} {
			code := c.dispatch(u, liveCommand{action: act, side: "102", target: "103"})
			if (code == 403) == ("live."+act == right) {
				t.Errorf("%s -> %s: %d", right, act, code)
			}
		}
	}
}

func testLive(t *testing.T, c *control, a, b *phone, dialog string, toA, toB netip.AddrPort) {
	h := c.handler("root", "")
	p := portalTest{t, h}
	srv := httptest.NewServer(h)
	defer srv.Close()
	user := &storedUser{portalUser: portalUser{Login: "viewer", Number: "103", policy: policy{[]string{viewLive}, "own"}}, LinkedAt: time.Now().Add(-time.Minute)}
	c.mu.Lock()
	c.Access.Users = map[string]*storedUser{"viewer": user}
	c.sessions = map[string]portalSession{"test": {user: user, expires: time.Now().Add(time.Minute)}}
	c.mu.Unlock()
	row := p.live()
	if row.From != "101" || row.To != "102" || row.Recording != "on" || row.State != "talk" {
		t.Fatal(row)
	}
	if string(p.call("test", "GET", "live", "", 200)) != "[]\n" {
		t.Fatal("foreign call visible")
	}
	p.call("test", "POST", "live/"+row.ID, `{"action":"hangup"}`, 403)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	open := func(key string) *websocket.Conn {
		ws, _, err := websocket.Dial(ctx, srv.URL+"/live/socket", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {srv.URL}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := wsjson.Write(ctx, ws, map[string]string{"id": row.ID, "token": key, "mode": "listen", "side": "102"}); err != nil {
			t.Fatal(err)
		}
		return ws
	}
	denied := open("test")
	if _, _, err := denied.Read(ctx); err == nil {
		t.Fatal("read audio without permission")
	}
	denied.CloseNow()
	ws := open("root")
	defer ws.CloseNow()
	audio := func() []byte {
		kind, data, err := ws.Read(ctx)
		if err != nil || kind != websocket.MessageBinary || len(data) != 320 {
			t.Fatalf("missing audio %v", err)
		}
		return data
	}
	audio()
	checkAudio(t, a.media, b.media, toA, toB, "0")
	heard := false
	for range 8 {
		data := audio()
		if binary.LittleEndian.Uint16(data) != 0 {
			heard = true
			break
		}
	}
	if !heard {
		t.Fatal("supervisor heard only silence")
	}
	control := func(kind string) {
		if code := c.switchboard.perform(operation{kind: kind, number: "102", source: b.conn.LocalAddr().String(), dialog: dialog}); code != 0 {
			t.Fatal(code)
		}
	}
	control("hold")
	for {
		if _, _, err := ws.Read(ctx); err != nil {
			break
		}
	}
	if ctx.Err() != nil || p.live().State != "hold" {
		t.Fatal("monitor survived hold")
	}
	p.call("root", "POST", "live/"+row.ID, `{"action":"hangup"}`, 404)
	control("resume")
	// A logged-out supervisor must not continue receiving audio.
	listener := &storedUser{portalUser: portalUser{Login: "supervisor", policy: policy{[]string{viewLive, hearLive}, "branch"}}}
	c.mu.Lock()
	c.Access.Users[listener.Login] = listener
	c.sessions["live-session"] = portalSession{user: listener, expires: time.Now().Add(time.Minute)}
	c.mu.Unlock()
	row = p.live()
	ws = open("live-session")
	defer ws.CloseNow()
	audio()
	p.call("live-session", "DELETE", "session", "", 204)
	for {
		if _, _, err := ws.Read(ctx); err != nil {
			break
		}
	}
	if ctx.Err() != nil {
		t.Fatal("monitor survived session revocation")
	}
	p.call("root", "POST", "live/"+p.live().ID, `{"action":"hangup"}`, 204)
	a.acceptBye()
	b.acceptBye()
	waitUntil(t, func() bool {
		rows := p.page("root", "").Rows
		if len(rows) == 0 {
			return false
		}
		actions := map[string]bool{}
		for _, e := range rows[0].Events {
			if e.Actor == "@admin" {
				actions[e.Kind] = true
			}
		}
		return actions["live_listen"] && actions["live_disconnect"] && actions["live_hangup"]
	})
}

func TestSupervisorMix(t *testing.T) {
	for _, mode := range []string{"listen", "whisper", "barge"} {
		t.Run(mode, func(t *testing.T) {
			a, b := testSocket(t), testSocket(t)
			left, right := testSocket(t), testSocket(t)
			m := newSupervision()
			m.side, m.mode = 1, mode
			bridge := mediaBridge{monitor: m, pair: [2]*mediaPeer{
				{conn: left, remote: a.LocalAddr().(*net.UDPAddr).AddrPort()},
				{conn: right, remote: b.LocalAddr().(*net.UDPAddr).AddrPort()},
			}}
			for i, p := range bridge.pair {
				data := packet(0, byte(40+i))
				var pkt rtp.Packet
				if err := pkt.Unmarshal(data); err != nil {
					t.Fatal(err)
				}
				bridge.route(p, &pkt, data)
			}
			var voice pcmFrame
			voice[0] = 8000
			m.voice <- voice
			bridge.supervise(rtp.Header{Version: 2})
			frame := <-m.audio
			if frame[0] != int16((int(g711.DecodeUlawFrame(40))+int(g711.DecodeUlawFrame(41)))/2) {
				t.Fatal("bad supervisor mix")
			}
			for i, p := range []*net.UDPConn{a, b} {
				var data [512]byte
				p.SetReadDeadline(time.Now().Add(time.Second))
				n, err := p.Read(data[:])
				if err != nil || n != 172 {
					t.Fatal(err, n)
				}
				want := byte(41 - i)
				if mode == "barge" || (mode == "whisper" && i == 1) {
					want = g711.EncodeUlawFrame(int16((int(g711.DecodeUlawFrame(want)) + 8000) / 2))
				}
				if data[12] != want {
					t.Fatalf("wrong voice routing to side %d", i)
				}
			}
		})
	}
}
