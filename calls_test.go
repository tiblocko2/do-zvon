package main

import (
	"crypto/rand"
	"fmt"
	"net"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
)

type phone struct {
	t                        *testing.T
	conn                     net.Conn
	number, password, domain string
}

func newPhone(t *testing.T, addr, n, pw, domain string) *phone {
	conn, err := net.Dial("udp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return &phone{t, conn, n, pw, domain}
}

func (p *phone) send(m sip.Message) {
	p.t.Helper()
	if _, err := p.conn.Write([]byte(m.String())); err != nil {
		p.t.Fatal(err)
	}
}
func (p *phone) read(want string) sip.Message {
	p.t.Helper()
	buf := make([]byte, 8192)
	p.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := p.conn.Read(buf)
	if err != nil {
		p.t.Fatalf("%s waiting for %s: %v", p.number, want, err)
	}
	m, err := sip.ParseMessage(buf[:n])
	if err != nil || !strings.HasPrefix(string(buf[:n]), want+" ") {
		p.t.Fatalf("%s want %s got %s (%v)", p.number, want, strings.Split(string(buf[:n]), "\r\n")[0], err)
	}
	return m
}

func (p *phone) start(method sip.RequestMethod, target string) *sip.Request {
	host, port, _ := sip.ParseAddr(p.conn.LocalAddr().String())
	uri := sip.Uri{Scheme: "sip", Host: p.domain, User: target}
	req := sip.NewRequest(method, uri)
	if method == sip.REGISTER {
		req.Recipient.User = ""
	}
	via := &sip.ViaHeader{ProtocolName: "SIP", ProtocolVersion: "2.0", Transport: "UDP", Host: host, Port: port}
	via.Params.Add("branch", sip.GenerateBranch())
	via.Params.Add("rport", "")
	req.AppendHeader(via)
	from := &sip.FromHeader{Address: sip.Uri{Scheme: "sip", Host: p.domain, User: p.number}}
	from.Params.Add("tag", rand.Text())
	req.AppendHeader(from)
	req.AppendHeader(&sip.ToHeader{Address: uri})
	id := sip.CallIDHeader(rand.Text())
	req.AppendHeader(&id)
	req.AppendHeader(&sip.CSeqHeader{SeqNo: 1, MethodName: method})
	req.AppendHeader(&sip.ContactHeader{Address: sip.Uri{Scheme: "sip", Host: host, Port: port, User: p.number}})
	req.SetBody(nil)
	if method == sip.INVITE {
		req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
		req.SetBody([]byte("v=0\r\ns=offer\r\n"))
	}
	return req
}

func (p *phone) auth(req *sip.Request) {
	p.send(req)
	res := p.read("SIP/2.0 401").(*sip.Response)
	if req.Method == sip.INVITE {
		p.follow(req, res, sip.ACK, false)
	}
	challenge, err := digest.ParseChallenge(res.GetHeader("WWW-Authenticate").Value())
	if err != nil {
		p.t.Fatal(err)
	}
	cred, err := digest.Digest(challenge, digest.Options{Method: string(req.Method), URI: req.Recipient.String(), Username: p.number, Password: p.password})
	if err != nil {
		p.t.Fatal(err)
	}
	req.AppendHeader(sip.NewHeader("Authorization", cred.String()))
	req.CSeq().SeqNo++
	req.Via().Params.Add("branch", sip.GenerateBranch())
	p.send(req)
}

func (p *phone) follow(inv *sip.Request, res *sip.Response, method sip.RequestMethod, newBranch bool) *sip.Request {
	r := inv.Clone()
	r.Method = method
	r.CSeq().MethodName = method
	if method == sip.BYE {
		r.CSeq().SeqNo++
	}
	if newBranch {
		r.Via().Params.Add("branch", sip.GenerateBranch())
	}
	if res != nil {
		*r.To() = *res.To()
		if res.Contact() != nil {
			r.Recipient = res.Contact().Address
		}
	}
	r.RemoveHeader("Authorization")
	r.RemoveHeader("Content-Type")
	r.SetBody(nil)
	p.send(r)
	return r
}

func TestInternalCalls(t *testing.T) {
	for _, scenario := range []string{"caller-bye", "callee-bye", "cancel", "busy", "wrong-password", "offline", "timeout", "forged-bye", "cancel-race", "unregistered", "foreign-domain"} {
		t.Run(scenario, func(t *testing.T) {
			ua, err := sipgo.NewUA()
			if err != nil {
				t.Fatal(err)
			}
			defer ua.Close()
			server, err := sipgo.NewServer(ua)
			if err != nil {
				t.Fatal(err)
			}
			socket, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer socket.Close()
			addr := socket.LocalAddr().String()
			c := &control{Domain: "branch.test", path: filepath.Join(t.TempDir(), "pbx.json")}
			ringTimeout := 30 * time.Second
			if scenario == "timeout" {
				ringTimeout = 350 * time.Millisecond
			}
			if err = installCalls(ua, server, c, addr, addr, ringTimeout); err != nil {
				t.Fatal(err)
			}
			server.OnRegister(func(r *sip.Request, tx sip.ServerTransaction) { _ = tx.Respond(c.register(r, time.Now())) })
			go server.ServeUDP(socket)
			create := func(n string) *phone {
				pw := rand.Text()
				req := httptest.NewRequest("POST", "/api/accounts", strings.NewReader(fmt.Sprintf(`{"number":"%s","password":"%s"}`, n, pw)))
				w := httptest.NewRecorder()
				c.writeAccount(w, req)
				if w.Code != 204 {
					t.Fatal(w.Code)
				}
				return newPhone(t, addr, n, pw, c.Domain)
			}
			a, b := create("101"), create("102")
			exercise(t, a, b, scenario)
		})
	}
}

func exercise(t *testing.T, a, b *phone, scenario string) {
	for _, p := range []*phone{a, b} {
		if scenario == "unregistered" && p == a || scenario == "offline" && p == b {
			continue
		}
		p.auth(p.start(sip.REGISTER, p.number))
		p.read("SIP/2.0 200")
	}
	if scenario == "wrong-password" {
		a.password = rand.Text()
	}
	inv := a.start(sip.INVITE, b.number)
	if scenario == "foreign-domain" {
		inv.Recipient.Host = "foreign.test"
	}
	if scenario == "unregistered" || scenario == "foreign-domain" {
		a.send(inv)
		a.read("SIP/2.0 403")
		return
	}
	a.auth(inv)
	if scenario == "wrong-password" {
		a.read("SIP/2.0 403")
		return
	}
	if scenario == "offline" {
		a.read("SIP/2.0 480")
		return
	}
	a.read("SIP/2.0 100")
	out := b.read("INVITE").(*sip.Request)
	if out.CallID().Value() == inv.CallID().Value() || out.GetHeader("Authorization") != nil || string(out.Body()) != string(inv.Body()) {
		t.Fatal("invalid outbound leg")
	}
	ringing := sip.NewResponseFromRequest(out, 180, "Ringing", nil)
	b.send(ringing)
	early := a.read("SIP/2.0 180").(*sip.Response)
	*out.To() = *ringing.To()
	if scenario == "timeout" {
		timeout := a.read("SIP/2.0 408").(*sip.Response)
		a.follow(inv, timeout, sip.ACK, false)
		cancel := b.read("CANCEL").(*sip.Request)
		b.send(sip.NewResponseFromRequest(cancel, 200, "OK", nil))
		b.send(sip.NewResponseFromRequest(out, 487, "Request Terminated", nil))
		b.read("ACK")
		return
	}
	if scenario == "cancel" || scenario == "cancel-race" {
		a.follow(inv, nil, sip.CANCEL, false)
		a.read("SIP/2.0 200")
		terminated := a.read("SIP/2.0 487").(*sip.Response)
		a.follow(inv, terminated, sip.ACK, false)
		cancel := b.read("CANCEL").(*sip.Request)
		b.send(sip.NewResponseFromRequest(cancel, 200, "OK", nil))
		if scenario == "cancel-race" {
			late := sip.NewResponseFromRequest(out, 200, "OK", nil)
			late.AppendHeader(b.start(sip.REGISTER, b.number).Contact())
			b.send(late)
			b.read("ACK")
			bye := b.read("BYE").(*sip.Request)
			b.send(sip.NewResponseFromRequest(bye, 200, "OK", nil))
			return
		}
		b.send(sip.NewResponseFromRequest(out, 487, "Request Terminated", nil))
		b.read("ACK")
		return
	}
	if scenario == "busy" {
		b.send(sip.NewResponseFromRequest(out, 486, "Busy Here", nil))
		b.read("ACK")
		a.follow(inv, a.read("SIP/2.0 486").(*sip.Response), sip.ACK, false)
		return
	}
	answer := sip.NewResponseFromRequest(out, 200, "OK", []byte("v=0\r\ns=answer\r\n"))
	answer.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	answer.AppendHeader(b.start(sip.REGISTER, b.number).Contact())
	b.send(answer)
	b.read("ACK")
	ok := a.read("SIP/2.0 200").(*sip.Response)
	if ok.To().Value() != early.To().Value() || string(ok.Body()) != string(answer.Body()) {
		t.Fatal("bad answer")
	}
	a.follow(inv, ok, sip.ACK, true)
	b.send(answer)
	b.read("ACK")
	if scenario == "forged-bye" {
		forged := b.start(sip.BYE, b.number)
		*forged.From() = *inv.From()
		*forged.To() = *ok.To()
		*forged.CallID() = *inv.CallID()
		forged.CSeq().SeqNo = inv.CSeq().SeqNo + 1
		b.send(forged)
		b.read("SIP/2.0 481")
	}
	if scenario == "caller-bye" || scenario == "forged-bye" {
		a.follow(inv, ok, sip.BYE, true)
		a.read("SIP/2.0 200")
		bye := b.read("BYE").(*sip.Request)
		if bye.CallID().Value() != out.CallID().Value() {
			t.Fatal("wrong dialog")
		}
		b.send(sip.NewResponseFromRequest(bye, 200, "OK", nil))
	} else {
		bye := b.start(sip.BYE, a.number)
		bye.From().Params = answer.To().Params
		bye.To().Params = out.From().Params
		*bye.CallID() = *out.CallID()
		bye.Recipient = out.Contact().Address
		b.send(bye)
		b.read("SIP/2.0 200")
		other := a.read("BYE").(*sip.Request)
		if other.CallID().Value() != inv.CallID().Value() {
			t.Fatal("wrong dialog")
		}
		a.send(sip.NewResponseFromRequest(other, 200, "OK", nil))
	}
}
