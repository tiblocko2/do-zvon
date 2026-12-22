package main

import (
	"context"
	"crypto/rand"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

// One switch per branch. Only registered UDP peers are supported.
// Never use a peer-supplied Contact or Route as a network destination.
type callSwitch struct {
	c           *control
	client      *sipgo.Client
	contact     sip.ContactHeader
	media       *mediaPool
	ringTimeout time.Duration
	mu          sync.Mutex
	busy        map[string]bool
	dialogs     map[string]*leg
}
type leg struct {
	source string
	target sip.Uri
	local  sip.FromHeader
	remote sip.ToHeader
	id     sip.CallIDHeader
	seq    uint32
	ack    chan struct{}
	hangup chan *leg
}

func installCalls(ua *sipgo.UserAgent, srv *sipgo.Server, c *control, listen, advertise string, ringTimeout time.Duration, media *mediaPool) error {
	host, port, err := sip.ParseAddr(advertise)
	if err != nil {
		return err
	}
	client, err := sipgo.NewClient(ua, sipgo.WithClientAddr(advertise), sipgo.WithClientConnectionAddr(listen), sipgo.WithClientNAT())
	if err != nil {
		return err
	}
	s := &callSwitch{
		c: c, client: client, media: media, ringTimeout: ringTimeout,
		contact: sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: "pbx", Host: host, Port: port}},
		busy:    make(map[string]bool), dialogs: make(map[string]*leg),
	}
	srv.OnInvite(s.invite)
	srv.OnAck(s.inDialog)
	srv.OnBye(s.inDialog)
	srv.OnCancel(func(r *sip.Request, tx sip.ServerTransaction) { s.reply(r, tx, 481, "Call Does Not Exist") })
	return nil
}

func (s *callSwitch) reply(r *sip.Request, tx sip.ServerTransaction, code int, reason string) {
	if code >= 400 && code != 401 {
		s.c.rejected.Add(1)
	}
	if err := tx.Respond(sip.NewResponseFromRequest(r, code, reason, nil)); err != nil {
		log.Print(err)
	}
}

func (c *control) route(r *sip.Request, now time.Time) (binding, *sip.Response, *callTrace) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var trace *callTrace
	fail := func(code int, msg string) (binding, *sip.Response, *callTrace) {
		return binding{}, sip.NewResponseFromRequest(r, code, msg, nil), trace
	}
	if !c.callsEnabled() {
		return fail(403, "Internal Calls Disabled")
	}
	from, to := r.From(), r.To()
	if from == nil || to == nil || r.CallID() == nil || r.CSeq() == nil || !from.Params.Has("tag") || r.Contact() == nil {
		return fail(400, "Bad Request")
	}
	if to.Params.Has("tag") {
		return fail(501, "Re-INVITE Not Supported")
	}
	a, b := from.Address.User, r.Recipient.User
	if !strings.EqualFold(r.Recipient.Host, c.Domain) || !strings.EqualFold(from.Address.Host, c.Domain) || !strings.EqualFold(to.Address.Host, c.Domain) || b != to.Address.User || !numberPattern.MatchString(a) || !numberPattern.MatchString(b) {
		return fail(403, "Forbidden")
	}
	caller := c.live[a]
	if !caller.until.After(now) || caller.source != r.Source() {
		return fail(403, "Registration Required")
	}
	if res := c.authenticate(r, a, now); res != nil {
		return binding{}, res, nil
	}
	trace = c.events.begin(a, b, now)
	if a == b {
		return fail(486, "Busy Here")
	}
	if _, exists := c.Accounts[b]; !exists {
		return fail(404, "Not Found")
	}
	callee := c.live[b]
	if !callee.until.After(now) {
		return fail(480, "Temporarily Unavailable")
	}
	if len(r.Body()) > 0 && !isSDP(r.GetHeader("Content-Type")) {
		return fail(415, "Unsupported Media Type")
	}
	return callee, nil, trace
}

func isSDP(h sip.Header) bool {
	if h == nil {
		return false
	}
	typ, _, _ := strings.Cut(h.Value(), ";")
	return strings.EqualFold(strings.TrimSpace(typ), "application/sdp")
}

func (s *callSwitch) invite(r *sip.Request, tx sip.ServerTransaction) {
	s.c.requests.Add(1)
	ctx, cancel := context.WithTimeout(context.Background(), s.ringTimeout)
	defer cancel()
	if !tx.OnCancel(func(*sip.Request) { cancel() }) {
		return
	}
	peer, fail, trace := s.c.route(r, time.Now())
	defer trace.finish()
	if fail != nil {
		trace.response(fail.StatusCode)
		if fail.StatusCode != 401 {
			s.c.rejected.Add(1)
		}
		if err := tx.Respond(fail); err != nil {
			log.Print(err)
		}
		return
	}
	a, b := r.From().Address.User, r.Recipient.User
	reject := func(req *sip.Request, code int, reason string) {
		trace.response(code)
		s.reply(req, tx, code, reason)
	}
	s.mu.Lock()
	if s.busy[a] || s.busy[b] {
		s.mu.Unlock()
		reject(r, 486, "Busy Here")
		return
	}
	s.busy[a], s.busy[b] = true, true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.busy, a); delete(s.busy, b); s.mu.Unlock() }()
	offer, ok := parseAudio(r.Body())
	if !ok {
		reject(r, 488, "Not Acceptable Here")
		return
	}
	bridge, err := s.media.reserve(offer)
	if err != nil {
		log.Printf("RTP allocation: %v", err)
		reject(r, 503, "Service Unavailable")
		return
	}
	defer bridge.close()
	s.reply(r, tx, 100, "Trying")
	in := r.Clone()
	in.To().Params.Add("tag", rand.Text())
	out := sip.NewRequest(sip.INVITE, peer.contact.Address)
	out.SetDestination(peer.source)
	out.SetTransport("UDP")
	from := &sip.FromHeader{Address: sip.Uri{Scheme: "sip", User: a, Host: r.Recipient.Host}}
	from.Params.Add("tag", rand.Text())
	out.AppendHeader(from)
	out.AppendHeader(&sip.ToHeader{Address: sip.Uri{Scheme: "sip", User: b, Host: r.Recipient.Host}})
	out.AppendHeader(sip.HeaderClone(&s.contact))
	out.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	out.SetBody(bridge.outboundSDP())
	down, err := s.client.TransactionRequest(ctx, out)
	if err != nil {
		reject(in, 502, "Bad Gateway")
		return
	}

	var provisional, ringing bool
	for {
		select {
		case <-ctx.Done():
			if ctx.Err() == context.DeadlineExceeded {
				reject(in, 408, "Request Timeout")
			} else {
				trace.end(487, "cancel")
			}
			go s.cancelPending(out, down, provisional, peer.source)

			return
		case <-down.Done():
			reject(in, 408, "Request Timeout")
			return
		case res := <-down.Responses():
			if res.Source() != peer.source {
				continue
			}
			if res.IsProvisional() {
				provisional = true
				if res.StatusCode == 180 || res.StatusCode == 183 {
					if !ringing {
						trace.emit("ringing", "")
						ringing = true
					}
					s.reply(in, tx, 180, "Ringing")
				}
				continue
			}
			if !res.IsSuccess() {
				code, reason := res.StatusCode, res.Reason
				if code < 400 || code > 699 || code == 401 || code == 407 {
					code, reason = 502, "Bad Gateway"
				}
				reject(in, code, reason)
				return
			}
			s.connect(ctx, in, tx, out, down, res, peer.source, bridge, trace)
			return
		}
	}
}

func outboundLeg(out *sip.Request, res *sip.Response, source string) *leg {
	if res.To() == nil || !res.To().Params.Has("tag") || res.CallID() == nil || res.CallID().Value() != out.CallID().Value() {
		return nil
	}
	target := out.Recipient
	if h := res.Contact(); h != nil {
		target = h.Address
	}
	return &leg{source: source, target: target, local: *out.From(), remote: *res.To(), id: *out.CallID(), seq: out.CSeq().SeqNo}
}

func (l *leg) request(method sip.RequestMethod) *sip.Request {
	req := sip.NewRequest(method, l.target)
	req.SetDestination(l.source)
	req.SetTransport("UDP")
	req.AppendHeader(sip.HeaderClone(&l.local))
	req.AppendHeader(sip.HeaderClone(&l.remote))
	req.AppendHeader(sip.HeaderClone(&l.id))
	seq := l.seq
	if method == sip.BYE {
		seq++
	}
	req.AppendHeader(&sip.CSeqHeader{SeqNo: seq, MethodName: method})
	return req
}

func (s *callSwitch) send(req *sip.Request) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := s.client.Do(ctx, req); err != nil {
		log.Printf("%s: %v", req.Method, err)
	}
}

// Wait for a provisional response before CANCEL. A racing 2xx still needs ACK and BYE.
func (s *callSwitch) cancelPending(out *sip.Request, tx sip.ClientTransaction, ready bool, source string) {
	timer := time.NewTimer(64 * sip.T1)
	defer timer.Stop()
	sent := false
	for {
		if ready && !sent {
			cancel := out.Clone()
			cancel.Method = sip.CANCEL
			cancel.CSeq().MethodName = sip.CANCEL
			cancel.RemoveHeader("Content-Type")
			cancel.RemoveHeader("Contact")
			cancel.SetBody(nil)
			go s.send(cancel)
			sent = true
		}
		select {
		case <-timer.C:
			tx.Terminate()
			return
		case <-tx.Done():
			return
		case res := <-tx.Responses():
			if res.Source() != source {
				continue
			}
			if res.IsProvisional() {
				ready = true
				continue
			}
			if res.IsSuccess() {
				if l := outboundLeg(out, res, source); l != nil {
					if err := s.acknowledge(tx, l); err != nil {
						log.Print(err)
					}
					s.send(l.request(sip.BYE))
				}
			}
			return
		}
	}
}

func (s *callSwitch) acknowledge(tx sip.ClientTransaction, l *leg) error {
	ack := l.request(sip.ACK)
	if err := sipgo.ClientRequestBuild(s.client, ack); err != nil {
		return err
	}
	tx.OnRetransmission(func(res *sip.Response) {
		if res.IsSuccess() && res.Source() == l.source {
			_ = s.client.WriteRequest(ack.Clone())
		}
	})
	return s.client.WriteRequest(ack.Clone())
}

func (l *leg) key() string {
	local, _ := l.local.Params.Get("tag")
	remote, _ := l.remote.Params.Get("tag")
	return sip.DialogIDMake(l.id.Value(), local, remote)
}

func (s *callSwitch) connect(ctx context.Context, in *sip.Request, tx sip.ServerTransaction, out *sip.Request, down sip.ClientTransaction, res *sip.Response, source string, bridge *mediaBridge, trace *callTrace) {
	b := outboundLeg(out, res, source)
	if b == nil {
		s.reply(in, tx, 502, "Invalid Dialog")
		return
	}
	a := &leg{source: in.Source(), target: in.Contact().Address, id: *in.CallID(), seq: in.CSeq().SeqNo,
		local:  sip.FromHeader{Address: in.To().Address, Params: in.To().Params},
		remote: sip.ToHeader{Address: in.From().Address, Params: in.From().Params},
		ack:    make(chan struct{}, 1), hangup: make(chan *leg, 2)}
	b.hangup = a.hangup
	ka, kb := a.key(), b.key()
	s.mu.Lock()
	s.dialogs[ka], s.dialogs[kb] = a, b
	s.mu.Unlock()
	defer func() { s.mu.Lock(); delete(s.dialogs, ka); delete(s.dialogs, kb); s.mu.Unlock() }()
	if err := s.acknowledge(down, b); err != nil {
		s.reply(in, tx, 502, "Bad Gateway")
		return
	}
	if ctx.Err() != nil {
		if ctx.Err() == context.DeadlineExceeded {
			trace.response(408)
			s.reply(in, tx, 408, "Request Timeout")
		} else {
			trace.end(487, "cancel")
		}
		go s.send(b.request(sip.BYE))
		return
	}
	audioAnswer, ok := parseAudio(res.Body())
	var body []byte
	if ok && isSDP(res.GetHeader("Content-Type")) {
		bridge.store = s.c.records
		bridge.trace = trace
		bridge.from, bridge.to = in.From().Address.User, in.Recipient.User
		body = bridge.connect(audioAnswer, in.Source(), source)
	}
	if body == nil {
		trace.response(488)
		s.reply(in, tx, 488, "Not Acceptable Here")
		go s.send(b.request(sip.BYE))
		return
	}
	answer := sip.NewResponseFromRequest(in, 200, "OK", body)
	answer.AppendHeader(sip.HeaderClone(&s.contact))
	answer.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	if err := tx.Respond(answer); err != nil || ctx.Err() == context.Canceled {
		if ctx.Err() == context.Canceled {
			trace.end(487, "cancel")
		}
		go s.send(b.request(sip.BYE))
		return
	}
	trace.emit("answered", "")
	// The UAS retransmits the final answer until ACK, independently of the client leg.
	delay := sip.T1
	retry := time.NewTimer(delay)
	defer retry.Stop()
	limit := time.NewTimer(64 * sip.T1)
	defer limit.Stop()
	for {
		select {
		case <-a.ack:
			retry.Stop()
			limit.Reset(4 * time.Hour)
			select {
			case l := <-a.hangup:
				if l == a {
					trace.end(200, "caller")
					go s.send(b.request(sip.BYE))
				} else {
					trace.end(200, "callee")
					go s.send(a.request(sip.BYE))
				}
			case <-limit.C:
				trace.end(200, "limit")
				go s.send(a.request(sip.BYE))
				go s.send(b.request(sip.BYE))
			}
			return
		case <-limit.C:
			trace.end(408, "no_ack")
			go s.send(a.request(sip.BYE))
			go s.send(b.request(sip.BYE))
			return
		case <-retry.C:
			if err := tx.Respond(answer); err != nil {
				go s.send(b.request(sip.BYE))
				return
			}
			delay = min(2*delay, sip.T2)
			retry.Reset(delay)
		}
	}
}

func (s *callSwitch) inDialog(r *sip.Request, tx sip.ServerTransaction) {
	s.c.requests.Add(1)
	key, err := sip.DialogIDFromRequestUAS(r)
	s.mu.Lock()
	l := s.dialogs[key]
	s.mu.Unlock()
	if err != nil || l == nil || l.source != r.Source() || r.CSeq() == nil {
		if !r.IsAck() {
			s.reply(r, tx, 481, "Call Does Not Exist")
		}
		return
	}
	if r.IsAck() {
		if l.ack != nil && l.seq == r.CSeq().SeqNo {
			select {
			case l.ack <- struct{}{}:
			default:
			}
		}
		return
	}
	if l.ack != nil && r.CSeq().SeqNo <= l.seq {
		s.reply(r, tx, 500, "Out of Order")
		return
	}
	s.reply(r, tx, 200, "OK")
	select {
	case l.hangup <- l:
	default:
	}
}
