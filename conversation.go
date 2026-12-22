package main

import (
	"context"
	"crypto/rand"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/emiago/sipgo/sip"
)

// One signalling loop owns changes to a live conversation. The switch mutex
// protects only the indexes used to find it, never signalling or media I/O.
type conversation struct {
	s                         *callSwitch
	domain                    string
	commands                  chan operation
	done                      chan struct{}
	bridge                    *mediaBridge
	left, right, third, owner *leg
	trace                     *callTrace
	hangup                    chan *leg
	pending                   *attempt
	park                      string
	recall                    <-chan time.Time
	conference                bool
	view                      liveCall
	started                   time.Time
	admin                     chan liveCommand
}

type operation struct {
	kind, number, source, dialog, target string
	reply                                chan int
}

// The gateway supplies the authenticated source and dialog. A phone can
// claim someone else's ringing/parked call only inside the configured group.
func (s *callSwitch) perform(op operation) int {
	if s == nil {
		return 503
	}
	c := s.c
	c.mu.RLock()
	peer := c.live[op.number]
	valid := peer.source == op.source && peer.until.After(time.Now()) && c.callsEnabled()
	c.mu.RUnlock()
	if !valid {
		return 403
	}
	s.mu.Lock()
	r := s.busy[op.number]
	switch op.kind {
	case "pickup", "retrieve":
		if !(c.pickup[op.number] && c.pickup[op.target]) && !(op.kind == "retrieve" && op.number == op.target) {
			s.mu.Unlock()
			return 403
		}
		if r != nil {
			s.mu.Unlock()
			return 486
		}
		if op.kind == "pickup" {
			r = s.ringing[op.target]
		} else {
			r = s.parked[op.target]
		}
	}
	s.mu.Unlock()
	if r == nil {
		return 481
	}
	op.reply = make(chan int, 1)
	select {
	case <-r.done:
		return 481
	case <-time.After(500 * time.Millisecond):
		return 503
	case r.commands <- op:
		return <-op.reply
	}
}

func (r *conversation) reserve(number, source string) (binding, int) {
	if !numberPattern.MatchString(number) {
		return binding{}, 404
	}
	c := r.s.c
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.callsEnabled() || !strings.EqualFold(c.Domain, r.domain) {
		return binding{}, 403
	}
	if _, ok := c.Accounts[number]; !ok {
		return binding{}, 404
	}
	peer := c.live[number]
	if !peer.until.After(time.Now()) || source != "" && peer.source != source {
		return binding{}, 480
	}
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	if r.s.busy[number] != nil {
		return binding{}, 486
	}
	r.s.busy[number] = r
	return peer, 0
}

func (r *conversation) invite(from, to string, peer binding, body []byte) *sip.Request {
	out := sip.NewRequest(sip.INVITE, peer.contact.Address)
	out.SetDestination(peer.source)
	out.SetTransport("UDP")
	caller := &sip.FromHeader{Address: sip.Uri{Scheme: "sip", User: from, Host: r.domain}}
	caller.Params.Add("tag", rand.Text())
	out.AppendHeader(caller)
	out.AppendHeader(&sip.ToHeader{Address: sip.Uri{Scheme: "sip", User: to, Host: r.domain}})
	out.AppendHeader(sip.HeaderClone(&r.s.contact))
	out.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	out.SetBody(body)
	return out
}

func (r *conversation) cleanup() {
	r.bridge.disconnectMonitor()
	close(r.done)
	if r.pending != nil {
		r.abort(487)
	}
	s := r.s
	s.mu.Lock()
	delete(s.active, r.view.ID)
	for _, index := range []map[string]*conversation{s.busy, s.parked, s.ringing} {
		for n, owner := range index {
			if owner == r {
				delete(index, n)
			}
		}
	}
	for _, l := range []*leg{r.left, r.right, r.third} {
		if l != nil {
			delete(s.dialogs, l.key())
		}
	}
	s.mu.Unlock()
	if r.bridge != nil {
		r.bridge.close()
	}
}

func (r *conversation) remove(l *leg, bye bool) {
	r.s.mu.Lock()
	delete(r.s.dialogs, l.key())
	delete(r.s.busy, l.number)
	r.s.mu.Unlock()
	r.bridge.remove(l.media)
	if bye {
		go r.s.send(l.request(sip.BYE))
	}
}

func (r *conversation) notify(l *leg, state, peer string, code int) {
	if l == nil {
		return
	}
	raw, ok := r.s.c.phones.Load(l.source)
	if !ok {
		return
	}
	p := raw.(*webPhone)
	p.mu.Lock()
	defer p.mu.Unlock()
	call := p.active
	if call == nil || call.sipID != l.id.Value() {
		return
	}
	msg := phoneMessage{Type: "state", ID: call.id, State: state, Number: peer, Code: code}
	select {
	case call.updates <- msg:
	default:
	}
}

func (r *conversation) other(l *leg) *leg {
	if l == r.left {
		return r.right
	}
	return r.left
}

func (r *conversation) publish(code int) {
	r.updateLive()
	if r.park != "" {
		r.notify(r.left, "parked", r.park, 0)
		return
	}
	if r.conference {
		for _, l := range []*leg{r.left, r.right, r.third} {
			r.notify(l, "conference", "", 0)
		}
		return
	}
	if r.owner == nil {
		r.notify(r.left, "talk", r.right.number, code)
		r.notify(r.right, "talk", r.left.number, code)
		return
	}
	r.notify(r.other(r.owner), "waiting", r.owner.number, 0)
	switch {
	case r.pending != nil:
		r.notify(r.owner, "dialing", r.pending.number, 0)
	case r.third != nil:
		r.notify(r.owner, "consulting", r.third.number, 0)
		r.notify(r.third, "guest", r.owner.number, 0)
	default:
		r.notify(r.owner, "hold", r.other(r.owner).number, 0)
	}
}

func (r *conversation) run(limit <-chan time.Time) {
	r.hangup = r.left.hangup
	r.started = time.Now()
	r.admin = make(chan liveCommand)
	r.updateLive()
	for {
		var detach <-chan struct{}
		if r.bridge.monitor != nil {
			detach = r.bridge.monitor.stop
		}
		var result <-chan dialResult
		if r.pending != nil {
			result = r.pending.result
		}
		select {
		case <-detach:
			r.bridge.disconnectMonitor()
		case cmd := <-r.admin:
			code := r.manage(cmd)
			cmd.reply <- code
			if cmd.action == "hangup" && code == 0 {
				return
			}
		case op := <-r.commands:
			op.reply <- r.apply(op)
		case res := <-result:
			if !r.join(res) {
				return
			}
		case <-r.recall:
			r.recall = nil
			if r.pending != nil {
				r.abort(487)
			}
			if r.dial("recall", r.park, "") != 0 {
				r.terminate(nil, "limit")
				return
			}
		case ended := <-r.hangup:
			if !r.leave(ended) {
				return
			}
		case <-limit:
			r.terminate(nil, "limit")
			return
		}
	}
}

func (r *conversation) terminate(except *leg, reason string) {
	r.trace.end(200, reason)
	for _, l := range []*leg{r.left, r.right, r.third} {
		if l != nil && l != except {
			go r.s.send(l.request(sip.BYE))
		}
	}
}

func (r *conversation) leave(l *leg) bool {
	if l != r.left && l != r.right && l != r.third {
		return true
	}
	if r.conference {
		r.bridge.switchTo(nil, nil, nil, nil)
		r.remove(l, false)
		if l == r.left {
			r.left = r.third
		} else if l == r.right {
			r.right = r.third
		}
		r.third = nil
		r.conference = false
		r.segment("resume")
		r.direct(0)
		return true
	}
	if l == r.third {
		r.bridge.switchTo(nil, nil, nil, nil)
		r.remove(l, false)
		r.third = nil
		r.segment("resume")
		r.direct(0)
		return true
	}
	reason := "caller"
	if l == r.right {
		reason = "callee"
	}
	r.terminate(l, reason)
	return false
}

func (r *conversation) apply(op operation) int {
	if op.kind == "retrieve" && r.park != "" && op.target == r.park && r.pending == nil {
		return r.dial("retrieve", op.number, op.source)
	}
	if r.park != "" || r.conference {
		return 481
	}
	actor := r.left
	if actor.number != op.number {
		actor = r.right
	}
	if actor.number != op.number || actor.source != op.source || actor.id.Value() != op.dialog {
		return 403
	}
	if r.owner != nil && actor != r.owner {
		return 486
	}
	switch op.kind {
	case "hold":
		if r.owner != nil {
			return 486
		}
		r.hold(actor)
	case "resume":
		if r.owner == nil {
			return 481
		}
		if r.pending != nil {
			r.abort(487)
		}
		if r.third != nil {
			r.bridge.switchTo(nil, nil, nil, nil)
			r.remove(r.third, true)
			r.third = nil
			r.segment("resume")
		} else {
			r.trace.emit("resume", "")
		}
		r.direct(0)
		return 0
	case "blind", "consult":
		if r.pending != nil || r.third != nil {
			return 486
		}
		prior := r.owner
		r.owner = actor
		if code := r.dial(op.kind, op.target, ""); code != 0 {
			r.owner = prior
			return code
		}
		if prior == nil {
			r.hold(actor)
		}
	case "complete", "conference":
		if r.third == nil {
			return 481
		}
		if op.kind == "complete" {
			r.transfer()
			return 0
		}
		r.bridge.switchTo(nil, nil, nil, nil)
		r.conference = true
		r.owner = nil
		r.segment("conference")
		r.bridge.switchTo(r.left.media, r.right.media, nil, r.third.media)
	case "park":
		if r.third != nil || r.pending != nil {
			return 486
		}
		r.s.mu.Lock()
		if r.s.parked[actor.number] != nil {
			r.s.mu.Unlock()
			return 486
		}
		r.s.parked[actor.number] = r
		r.s.mu.Unlock()
		r.park = actor.number
		peer := r.other(actor)
		r.bridge.switchTo(nil, nil, peer.media, nil)
		r.remove(actor, true)
		r.left, r.right, r.owner = peer, nil, nil
		r.trace.emit("park", "")
		r.recall = time.After(r.s.parkTimeout)
	default:
		return 400
	}
	r.publish(0)
	return 0
}

func (r *conversation) hold(actor *leg) {
	r.owner = actor
	r.bridge.switchTo(nil, nil, r.other(actor).media, nil)
	r.trace.emit("hold", "")
}

func (r *conversation) direct(code int) {
	r.owner = nil
	r.bridge.switchTo(r.left.media, r.right.media, nil, nil)
	r.publish(code)
}

func (r *conversation) transfer() {
	r.bridge.switchTo(nil, nil, nil, nil)
	peer := r.other(r.owner)
	r.remove(r.owner, true)
	r.left, r.right, r.third = peer, r.third, nil
	r.segment("transfer")
	r.direct(0)
}

func (r *conversation) segment(kind string) {
	r.trace.end(200, "switch")
	r.trace.finish()
	third := ""
	if r.conference {
		third = r.third.number
	}
	r.trace = r.trace.linked(r.left.number, r.right.number, third)
	r.trace.emit(kind, "")
	r.trace.emit("answered", "")
	r.bridge.recordingFor(r.left.number, r.right.number, third, r.trace)
}

// One additional SIP leg can be in flight. It never owns the established
// pair's sockets and cannot affect their audio until the loop accepts it.
type attempt struct {
	kind, number string
	conn         *net.UDPConn
	result       chan dialResult
	stopped      chan struct{}
	cancel       context.CancelFunc
	trace        *callTrace
}

type dialResult struct {
	code   int
	leg    *leg
	answer audio
	source netip.Addr
	tx     sip.ClientTransaction
}

func (r *conversation) dial(kind, number, source string) int {
	peer, code := r.reserve(number, source)
	if code != 0 {
		return code
	}
	pool := r.s.media
	pool.mu.Lock()
	conn, err := pool.listen()
	pool.mu.Unlock()
	if err != nil {
		r.s.mu.Lock()
		delete(r.s.busy, number)
		r.s.mu.Unlock()
		return 503
	}
	from := r.left.number
	if kind == "consult" {
		from = r.owner.number
	}
	if kind == "blind" {
		from = r.other(r.owner).number
	}
	ctx, cancel := context.WithTimeout(context.Background(), r.s.ringTimeout)
	d := &attempt{kind: kind, number: number, conn: conn, cancel: cancel, result: make(chan dialResult), stopped: make(chan struct{}), trace: r.trace.next(from, number)}
	r.pending = d
	d.trace.emit(kind, "")
	format := "0"
	if r.bridge.codec == 8 {
		format = "8"
	}
	out := r.invite(from, number, peer, audio{formats: []string{format}}.describe(pool.advertised, localPort(conn)))
	go func() {
		result := r.s.dialLeg(ctx, d, out, peer, format)
		select {
		case d.result <- result:
		case <-r.done:
			r.s.rejectLate(result)
		case <-d.stopped:
			r.s.rejectLate(result)
		}
	}()
	return 0
}

func (s *callSwitch) rejectLate(res dialResult) {
	if res.leg != nil {
		_ = s.acknowledge(res.tx, res.leg)
		go s.send(res.leg.request(sip.BYE))
	}
}

func (s *callSwitch) dialLeg(ctx context.Context, d *attempt, out *sip.Request, peer binding, format string) dialResult {
	down, err := s.client.TransactionRequest(ctx, out)
	if err != nil {
		return dialResult{code: 502}
	}
	provisional, ringing := false, false
	for {
		select {
		case <-ctx.Done():
			go s.cancelPending(out, down, provisional, peer.source)
			return dialResult{code: 408}
		case <-down.Done():
			return dialResult{code: 408}
		case res := <-down.Responses():
			if res.Source() != peer.source {
				continue
			}
			if res.IsProvisional() {
				provisional = true
				if !ringing && (res.StatusCode == 180 || res.StatusCode == 183) {
					d.trace.emit("ringing", "")
					ringing = true
				}
				continue
			}
			if !res.IsSuccess() {
				code := res.StatusCode
				if code < 400 || code > 699 {
					code = 502
				}
				return dialResult{code: code}
			}
			l := outboundLeg(out, res, peer.source)
			if l == nil {
				return dialResult{code: 502}
			}
			answer, ok := parseAudio(res.Body())
			addr, err := netip.ParseAddrPort(peer.source)
			if !ok || !isSDP(res.GetHeader("Content-Type")) || len(answer.formats) != 1 || answer.formats[0] != format || err != nil {
				s.rejectLate(dialResult{leg: l, tx: down})
				return dialResult{code: 488}
			}
			return dialResult{leg: l, answer: answer, source: addr.Addr().Unmap(), tx: down}
		}
	}
}

func (r *conversation) abort(code int) {
	d := r.pending
	close(d.stopped)
	d.cancel()
	d.conn.Close()
	d.trace.response(code)
	d.trace.finish()
	r.s.mu.Lock()
	delete(r.s.busy, d.number)
	r.s.mu.Unlock()
	r.pending = nil
}

func (r *conversation) join(res dialResult) bool {
	d := r.pending
	if res.code == 0 {
		l := res.leg
		l.number = d.number
		l.hangup = r.hangup
		r.s.mu.Lock()
		r.s.dialogs[l.key()] = l
		r.s.mu.Unlock()
		if err := r.s.acknowledge(res.tx, l); err != nil {
			r.s.mu.Lock()
			delete(r.s.dialogs, l.key())
			r.s.mu.Unlock()
			go r.s.send(l.request(sip.BYE))
			res.code = 502
		}
	}
	if res.code != 0 {
		r.abort(res.code)
		if d.kind == "recall" {
			r.terminate(nil, "limit")
			return false
		}
		if r.park == "" {
			r.trace.emit("resume", "")
			r.direct(res.code)
		}
		return true
	}
	d.cancel()
	r.pending = nil
	l := res.leg
	l.media = r.bridge.attach(d.conn, res.source, res.answer)
	r.trace.end(200, "switch")
	r.trace.finish()
	r.trace = d.trace
	r.trace.emit("answered", "")
	switch d.kind {
	case "consult":
		r.third = l
		r.bridge.recordingFor(r.owner.number, l.number, "", r.trace)
		r.bridge.switchTo(r.owner.media, l.media, r.other(r.owner).media, nil)
		r.publish(0)
	default:
		if r.park != "" {
			r.s.mu.Lock()
			delete(r.s.parked, r.park)
			r.s.mu.Unlock()
			r.park = ""
			r.recall = nil
		} else {
			peer := r.other(r.owner)
			r.remove(r.owner, true)
			r.left = peer
		}
		r.right = l
		r.bridge.recordingFor(r.left.number, l.number, "", r.trace)
		r.direct(0)
	}
	return true
}
