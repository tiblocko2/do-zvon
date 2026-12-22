package main

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

type phoneMessage struct {
	Type       string `json:"type"`
	State      string `json:"state,omitempty"`
	Pickup     bool   `json:"pickup,omitempty"`
	ID         string `json:"id,omitempty"`
	Number     string `json:"number,omitempty"`
	Password   string `json:"password,omitempty"`
	SDP        string `json:"sdp,omitempty"`
	Code       int    `json:"code,omitempty"`
	Domain     string `json:"domain,omitempty"`
	Recording  bool   `json:"recording,omitempty"`
	LocalAudio bool   `json:"local_audio,omitempty"`
	Samples    []byte `json:"samples,omitempty"`
}

type webPhone struct {
	ctx                              context.Context
	cancel                           context.CancelFunc
	c                                *control
	ws                               *websocket.Conn
	ua                               sipgo.DialogUA
	number, password, domain, source string
	mu                               sync.Mutex
	active                           *webCall
	localAudio                       bool
}
type webCall struct {
	sipID      string
	updates    chan phoneMessage
	phone      *webPhone
	ctx        context.Context
	cancel     context.CancelFunc
	id         string
	answer     chan string
	done       chan struct{}
	dialogID   string
	incoming   *sipgo.DialogServerSession
	remoteEnd  chan struct{}
	audioReady chan struct{}
	samples    chan []byte
}

// Accept SIP only from the local PBX and wait for sipgo to insert the
// listener in its connection pool before issuing REGISTER.
type sipLink struct {
	net.PacketConn
	peer  string
	ready chan struct{}
	once  sync.Once
}

func (l *sipLink) ReadFrom(b []byte) (int, net.Addr, error) {
	l.once.Do(func() { close(l.ready) })
	for {
		n, src, err := l.PacketConn.ReadFrom(b)
		if err != nil || src.String() == l.peer {
			return n, src, err
		}
	}
}

func (c *control) phoneSocket(w http.ResponseWriter, r *http.Request) {
	origin, err := url.Parse(r.Header.Get("Origin"))
	if err != nil || origin.Host == "" || (origin.Scheme != "https" && !(origin.Scheme == "http" && slices.Contains([]string{"127.0.0.1", "localhost", "::1"}, origin.Hostname()))) {
		http.Error(w, "HTTPS or localhost required", 403)
		return
	}
	if c.gateway == nil || !c.registrationEnabled() || !c.callsEnabled() {
		http.Error(w, "Calls disabled", 403)
		return
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(32768)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var login phoneMessage
	deadline, stop := context.WithTimeout(ctx, 8*time.Second)
	err = wsjson.Read(deadline, ws, &login)
	stop()
	if err != nil {
		return
	}
	p := &webPhone{ctx: ctx, cancel: cancel, c: c, ws: ws, number: login.Number, password: login.Password, domain: c.domain()}
	if login.Type != "login" || !numberPattern.MatchString(login.Number) || !passwordPattern.MatchString(login.Password) {
		p.send(phoneMessage{Type: "error", Code: 403})
		return
	}
	p.localAudio = login.LocalAudio && c.gateway.loopback
	p.serve()
}

func (p *webPhone) serve() {
	agent, err := sipgo.NewUA()
	if err != nil {
		return
	}
	defer agent.Close()
	server, err := sipgo.NewServer(agent)
	if err != nil {
		return
	}
	addr := p.c.gateway.addr
	sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: addr.Addr().AsSlice()})
	if err != nil {
		return
	}
	defer sock.Close()
	p.source = sock.LocalAddr().String()
	client, err := sipgo.NewClient(agent, sipgo.WithClientAddr(p.source), sipgo.WithClientConnectionAddr(p.source), sipgo.WithClientNAT())
	if err != nil {
		return
	}
	p.ua = sipgo.DialogUA{Client: client, RewriteContact: true, ContactHDR: sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: p.number, Host: addr.Addr().String(), Port: int(localPort(sock))}}}
	server.OnInvite(p.invite)
	server.OnAck(p.dialog)
	server.OnBye(p.dialog)
	link := &sipLink{PacketConn: sock, ready: make(chan struct{}), peer: addr.String()}
	go server.ServeUDP(link)
	<-link.ready
	if !p.register() {
		p.send(phoneMessage{Type: "error", Code: 403})
		return
	}
	defer func() {
		p.cancel()
		p.c.mu.Lock()
		if p.c.live[p.number].source == p.source {
			delete(p.c.live, p.number)
		}
		p.c.mu.Unlock()
		p.mu.Lock()
		active := p.active
		p.mu.Unlock()
		if active != nil {
			select {
			case <-active.done:
			case <-time.After(3 * time.Second):
			}
		}
	}()
	p.c.phones.Store(p.source, p)
	defer p.c.phones.Delete(p.source)
	p.send(phoneMessage{Type: "ready", Number: p.number, Domain: p.domain, Recording: p.c.records != nil, Pickup: p.c.pickup[p.number]})
	go p.keepAlive()
	for {
		var msg phoneMessage
		if wsjson.Read(p.ctx, p.ws, &msg) != nil || !p.owns(false) {
			return
		}
		if msg.Type == "dial" {
			if !numberPattern.MatchString(msg.Number) || msg.ID == "" || len(msg.ID) > 64 {
				return
			}
			call := p.begin(msg.ID, nil)
			if call == nil {
				p.send(phoneMessage{Type: "end", ID: msg.ID, Code: 486})
				continue
			}
			go call.dial(msg)
			continue
		}
		p.mu.Lock()
		call := p.active
		var dialog string
		if call != nil {
			dialog = call.sipID
		}
		p.mu.Unlock()
		if msg.Type == "control" {
			claim := msg.State == "pickup" || msg.State == "retrieve"
			if claim && call != nil || !claim && (call == nil || call.id != msg.ID || dialog == "") {
				continue
			}
			code := p.c.switchboard.perform(operation{kind: msg.State, number: p.number, source: p.source, dialog: dialog, target: msg.Number})
			if code != 0 || claim {
				p.send(phoneMessage{Type: "control-result", ID: msg.ID, Code: code})
			}
			continue
		}
		if call == nil || call.id != msg.ID {
			continue
		}
		switch msg.Type {
		case "answer":
			select {
			case call.answer <- msg.SDP:
			default:
			}
		case "hangup":
			call.cancel()
		case "audio-ready":
			select {
			case call.audioReady <- struct{}{}:
			default:
			}
		case "samples":
			if len(msg.Samples) == 320 {
				select {
				case call.samples <- msg.Samples:
				default:
				}
			}
		}
	}
}

func (p *webPhone) send(m phoneMessage) {
	ctx, cancel := context.WithTimeout(p.ctx, 3*time.Second)
	defer cancel()
	if wsjson.Write(ctx, p.ws, m) != nil {
		p.cancel()
	}
}
func (p *webPhone) request(method sip.RequestMethod, to string) *sip.Request {
	dst := sip.Uri{Scheme: "sip", Host: p.domain, User: to}
	req := sip.NewRequest(method, dst)
	if method == sip.REGISTER {
		req.Recipient.User = ""
	}
	req.SetDestination(p.c.gateway.addr.String())
	from := &sip.FromHeader{Address: sip.Uri{Scheme: "sip", Host: p.domain, User: p.number}}
	from.Params.Add("tag", rand.Text())
	req.AppendHeader(from)
	req.AppendHeader(&sip.ToHeader{Address: dst})
	req.AppendHeader(sip.HeaderClone(&p.ua.ContactHDR))
	return req
}

func (p *webPhone) register() bool {
	ctx, cancel := context.WithTimeout(p.ctx, 4*time.Second)
	defer cancel()
	req := p.request(sip.REGISTER, p.number)
	req.AppendHeader(sip.NewHeader("Expires", "90"))
	res, err := p.ua.Client.Do(ctx, req)
	if err != nil || res == nil || res.StatusCode != 401 {
		return false
	}
	res, err = p.ua.Client.DoDigestAuth(ctx, req, res, sipgo.DigestAuth{Username: p.number, Password: p.password})
	return err == nil && res != nil && res.IsSuccess() && p.owns(false)
}

// A replacement phone, password rotation or domain change revokes this socket.
// Refresh only the binding we still own, never reclaim a displaced number.
func (p *webPhone) owns(refresh bool) bool {
	c := p.c
	c.mu.Lock()
	defer c.mu.Unlock()
	b := c.live[p.number]
	if b.source != p.source || !b.until.After(time.Now()) || c.Domain != p.domain {
		return false
	}
	if refresh {
		b.until = time.Now().Add(90 * time.Second)
		c.live[p.number] = b
	}
	return true
}
func (p *webPhone) keepAlive() {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(p.ctx, 5*time.Second)
			err := p.ws.Ping(ctx)
			cancel()
			if err != nil || !p.owns(true) {
				p.cancel()
				return
			}
		}
	}
}

func (p *webPhone) begin(id string, in *sipgo.DialogServerSession) *webCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active != nil || p.ctx.Err() != nil {
		return nil
	}
	ctx, cancel := context.WithCancel(p.ctx)
	call := &webCall{phone: p, ctx: ctx, cancel: cancel, id: id, incoming: in, answer: make(chan string, 1), done: make(chan struct{}), remoteEnd: make(chan struct{}, 1)}
	call.updates = make(chan phoneMessage, 8)
	if p.localAudio {
		call.audioReady = make(chan struct{}, 1)
		call.samples = make(chan []byte, 4)
	}
	if in != nil {
		call.dialogID = in.ID
		call.sipID = in.InviteRequest.CallID().Value()
	}
	p.active = call
	return call
}
func (call *webCall) finish(code int) {
	call.cancel()
	p := call.phone
	p.mu.Lock()
	p.active = nil
	p.mu.Unlock()
	close(call.done)
	p.send(phoneMessage{Type: "end", ID: call.id, Code: code})
}

func (p *webPhone) dialog(req *sip.Request, tx sip.ServerTransaction) {
	p.mu.Lock()
	call := p.active
	id, err := sip.DialogIDFromRequestUAS(req)
	if call != nil && call.incoming == nil {
		id, err = sip.DialogIDFromRequestUAC(req)
	}
	valid := err == nil && call != nil && id == call.dialogID
	p.mu.Unlock()
	if req.IsAck() {
		if valid && call.incoming != nil {
			_ = call.incoming.ReadAck(req, tx)
		}
		return
	}
	if !valid {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 481, "Unknown Dialog", nil))
		return
	}
	_ = tx.Respond(sip.NewResponseFromRequest(req, 200, "OK", nil))
	select {
	case call.remoteEnd <- struct{}{}:
	default:
	}
}

func (call *webCall) talk(id string, bye func(context.Context) error) {
	call.phone.mu.Lock()
	call.sipID = id
	call.phone.mu.Unlock()
	call.phone.send(phoneMessage{Type: "connected", ID: call.id})
	limit := time.After(4 * time.Hour)
wait:
	for {
		select {
		case msg := <-call.updates:
			call.phone.send(msg)
		case <-call.remoteEnd:
			return
		case <-call.ctx.Done():
			break wait
		case <-limit:
			break wait
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = bye(ctx)
}

func (call *webCall) dial(msg phoneMessage) {
	p := call.phone
	code := 488
	defer func() { call.finish(code) }()
	m, err := call.media(msg.SDP)
	if err != nil {
		return
	}
	defer m.close()
	req := p.request(sip.INVITE, msg.Number)
	req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	req.SetBody(m.sdp())
	code = 502
	dialog, err := p.ua.WriteInvite(call.ctx, req)
	if err != nil {
		return
	}
	defer dialog.Close()
	ctx, cancel := context.WithTimeout(call.ctx, 35*time.Second)
	defer cancel()
	err = dialog.WaitAnswer(ctx, sipgo.AnswerOptions{Username: p.number, Password: p.password, OnResponse: func(r *sip.Response) error {
		if r.StatusCode == 180 {
			p.send(phoneMessage{Type: "ringing", ID: call.id})
		}
		return nil
	}})
	if err != nil {
		var fail *sipgo.ErrDialogResponse
		if errors.As(err, &fail) {
			code = fail.Res.StatusCode
		}
		if call.ctx.Err() != nil {
			code = 0
		}
		return
	}
	p.mu.Lock()
	call.dialogID = dialog.ID
	p.mu.Unlock()
	if dialog.Ack(ctx) != nil {
		return
	}
	answer, ok := parseAudio(dialog.InviteResponse.Body())
	if !ok || !slices.Equal(answer.formats, []string{"0"}) {
		code = 488
		_ = dialog.Bye(ctx)
		return
	}
	m.connect(answer.endpoint.Port())
	code = 0
	call.talk(req.CallID().Value(), dialog.Bye)
}

func (p *webPhone) invite(req *sip.Request, tx sip.ServerTransaction) {
	offer, ok := parseAudio(req.Body())
	if !ok || !slices.Contains(offer.formats, "0") || !p.owns(false) {
		_ = tx.Respond(sip.NewResponseFromRequest(req, 488, "PCMU Required", nil))
		return
	}
	d, err := p.ua.ReadInvite(req, tx)
	if err != nil {
		return
	}
	defer d.Close()
	call := p.begin(rand.Text(), d)
	if call == nil {
		_ = d.Respond(486, "Busy Here", nil)
		return
	}
	code := 0
	defer func() { call.finish(code) }()
	if d.Respond(180, "Ringing", nil) != nil {
		return
	}
	p.send(phoneMessage{Type: "incoming", ID: call.id, Number: req.From().Address.User})
	stop := context.AfterFunc(d.Context(), call.cancel)
	defer stop()
	select {
	case <-call.ctx.Done():
		if d.Context().Err() == nil {
			_ = d.Respond(603, "Decline", nil)
		}
		return
	case sdp := <-call.answer:
		m, err := call.media(sdp)
		if err != nil {
			code = 488
			_ = d.Respond(488, "No media", nil)
			return
		}
		defer m.close()
		if d.RespondSDP(m.sdp()) != nil {
			return
		}
		m.connect(offer.endpoint.Port())
		call.talk(req.CallID().Value(), d.Bye)
	}
}
