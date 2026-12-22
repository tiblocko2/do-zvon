package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"log"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/tiblocko2/do-zvon/internal/events"
)

// The snapshot belongs to the local switch. Never use delayed CEL delivery
// to decide who is connected now. A topology change invalidates old commands.
type liveCall struct {
	ID        string    `json:"id"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	Third     string    `json:"third,omitempty"`
	State     string    `json:"state"`
	Started   time.Time `json:"started"`
	Recording string    `json:"recording"`
	record    *recording
}

func (r *conversation) updateLive() {
	v := liveCall{ID: rand.Text(), From: r.left.number, State: "talk", Started: r.started, Recording: "off", record: r.bridge.record}
	if r.right != nil {
		v.To = r.right.number
	}
	if r.third != nil {
		v.Third = r.third.number
	}
	switch {
	case r.park != "":
		v.State = "parked"
		v.To = r.park
	case r.conference:
		v.State = "conference"
	case r.third != nil:
		v.State = "consulting"
	case r.pending != nil:
		v.State = "dialing"
	case r.owner != nil:
		v.State = "hold"
	}
	r.s.mu.Lock()
	delete(r.s.active, r.view.ID)
	r.view = v
	r.s.active[v.ID] = r
	r.s.mu.Unlock()
}

func (c *control) liveList(w http.ResponseWriter, req *http.Request) {
	user := currentUser(req)
	rows := []liveCall{}
	if s := c.switchboard; s != nil {
		s.mu.Lock()
		for _, room := range s.active {
			v := room.view
			if user.Scope != "branch" {
				if user.Number == "" || user.LinkedAt.IsZero() || v.Started.Before(user.LinkedAt) || user.Number != v.From && user.Number != v.To && user.Number != v.Third {
					continue
				}
				if v.State == "consulting" {
					continue
				}
			}
			if v.record != nil {
				v.Recording = "on"
				if v.record.failed.Load() {
					v.Recording = "failed"
				}
			}
			rows = append(rows, v)
		}
		s.mu.Unlock()
	}
	slices.SortFunc(rows, func(a, b liveCall) int { return a.Started.Compare(b.Started) })
	respondJSON(w, rows)
}

type liveCommand struct {
	id, action, actor, side, target string
	monitor                         *supervision
	reply                           chan int
}

func (c *control) dispatch(u *storedUser, cmd liveCommand) int {
	if u == nil || u.Scope != "branch" || !u.allows(viewLive) || !u.allows("live."+cmd.action) {
		return 403
	}
	if cmd.action != "hangup" && cmd.action != "listen" && !numberPattern.MatchString(cmd.side) {
		return 400
	}
	if cmd.action == "transfer" && !numberPattern.MatchString(cmd.target) {
		return 400
	}
	if u.Login == "" {
		cmd.actor = "@admin"
	} else {
		cmd.actor = u.Login
	}
	s := c.switchboard
	if s == nil {
		return 503
	}
	s.mu.Lock()
	room := s.active[cmd.id]
	s.mu.Unlock()
	if room == nil {
		return 404
	}
	cmd.reply = make(chan int, 1)
	select {
	case <-room.done:
		return 404
	case <-time.After(time.Second):
		return 503
	case room.admin <- cmd:
		return <-cmd.reply
	}
}

func (c *control) liveAction(w http.ResponseWriter, req *http.Request) {
	var data struct{ Action, Side, Target string }
	if !readJSON(w, req, &data) {
		return
	}
	if data.Action != "transfer" && data.Action != "hangup" {
		w.WriteHeader(400)
		return
	}
	code := c.dispatch(currentUser(req), liveCommand{id: req.PathValue("id"), action: data.Action, side: data.Side, target: data.Target})
	if code == 0 {
		code = 204
	}
	w.WriteHeader(code)
}

func (r *conversation) manage(cmd liveCommand) int {
	if r.view.ID != cmd.id {
		return 409
	}
	if cmd.action == "hangup" {
		auditLive(r.trace, cmd, "hangup", "")
		r.terminate(nil, "admin")
		return 0
	}
	if r.view.State != "talk" {
		return 409
	}
	side := r.right
	if cmd.side == r.left.number {
		side = r.left
	} else if cmd.side != r.right.number && cmd.action != "listen" {
		return 400
	}
	if cmd.action == "transfer" {
		code := r.apply(operation{kind: "blind", number: side.number, dialog: side.id.Value(), source: side.source, target: cmd.target})
		if code == 0 {
			auditLive(r.trace, cmd, "transfer", cmd.target)
		}
		return code
	}
	m := cmd.monitor
	if m == nil || r.bridge.monitor != nil {
		return 409
	}
	m.mode = cmd.action
	if side == r.right {
		m.side = 1
	}
	trace := r.trace
	actor, id := cmd.actor, cmd.id
	m.disconnected = func() { auditLive(trace, liveCommand{actor: actor, id: id}, "disconnect", "") }
	auditLive(trace, cmd, cmd.action, side.number)
	r.bridge.connectMonitor(m)
	return 0
}

func auditLive(trace *callTrace, cmd liveCommand, action, target string) {
	log.Printf("live call=%s actor=%s action=%s target=%s", cmd.id, cmd.actor, action, target)
	if trace == nil {
		return
	}
	trace.client.enqueue(events.Event{Call: trace.call, Change: events.Change{EventID: rand.Text(), At: time.Now(), Kind: "live_" + action, Actor: cmd.actor, Target: target}})
}

// Credentials are sent in the first same-origin message, never in URLs.
// Recheck the actual portal session while streaming. No SIP credentials
// or Recorder permissions can substitute for the selected live permission.
func (c *control) liveSocket(admin string) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		origin, err := url.Parse(req.Header.Get("Origin"))
		if err != nil || origin.Host == "" || (origin.Scheme != "https" && !(origin.Scheme == "http" && slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, origin.Hostname()))) {
			w.WriteHeader(403)
			return
		}
		conn, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(2048)
		ctx, cancel := context.WithCancel(req.Context())
		defer cancel()
		deadline, stop := context.WithTimeout(ctx, 5*time.Second)
		var input struct{ Token, ID, Mode, Side string }
		err = wsjson.Read(deadline, conn, &input)
		stop()
		if err != nil || !slices.Contains([]string{"listen", "whisper", "barge"}, input.Mode) {
			return
		}
		u := c.principal(admin, input.Token)
		m := newSupervision()
		code := c.dispatch(u, liveCommand{id: input.ID, action: input.Mode, side: input.Side, monitor: m})
		if code != 0 {
			_ = conn.Close(websocket.StatusPolicyViolation, "unavailable")
			return
		}
		defer close(m.stop)
		go func() {
			defer cancel()
			for {
				kind, data, err := conn.Read(ctx)
				if err != nil || input.Mode == "listen" || kind != websocket.MessageBinary || len(data) != 2*frameSamples {
					return
				}
				var f pcmFrame
				for i := range f {
					f[i] = int16(binary.LittleEndian.Uint16(data[i*2:]))
				}
				select {
				case m.voice <- f:
				default:
				}
			}
		}()
		check := time.NewTicker(500 * time.Millisecond)
		defer check.Stop()
		var data [2 * frameSamples]byte
		for {
			select {
			case <-m.done:
				return
			case <-ctx.Done():
				return
			case <-check.C:
				if u.Login != "" && c.principal(admin, input.Token) != u {
					return
				}
			case f := <-m.audio:
				for i, v := range f {
					binary.LittleEndian.PutUint16(data[i*2:], uint16(v))
				}
				deadline, stop := context.WithTimeout(ctx, time.Second)
				err := conn.Write(deadline, websocket.MessageBinary, data[:])
				stop()
				if err != nil {
					return
				}
			}
		}
	}
}
