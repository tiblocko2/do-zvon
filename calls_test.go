package main

import (
	"crypto/rand"
	"fmt"
	"net"
	"net/http/httptest"
	"net/netip"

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
	media                    *net.UDPConn
	number, password, domain string
}

func newPhone(t *testing.T, addr, n, pw, domain string) *phone {
	conn, err := net.Dial("udp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	media := testSocket(t)
	return &phone{t: t, conn: conn, media: media, number: n, password: pw, domain: domain}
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
		req.SetBody(testSDP(p.media, "8 0 101"))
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
	for _, scenario := range []string{"caller-bye", "callee-bye", "cancel", "busy", "wrong-password", "offline", "timeout", "forged-bye", "cancel-race", "unregistered", "foreign-domain", "bad-offer", "bad-answer", "recorder-offline", "logger-offline", "web-phone",
		"hold", "blind", "consult", "return", "decline", "conference", "park", "recall", "pickup", "cancel-consult", "consult-timeout", "live", "portal-transfer"} {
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
			c := &control{Domain: "branch.test", path: filepath.Join(t.TempDir(), "pbx.json"), pickup: map[string]bool{"102": true, "103": true}}
			c.records = testRecorder(t)
			loggerOffline := withEvents(t, c)
			ringTimeout := 30 * time.Second
			if scenario == "timeout" || scenario == "consult-timeout" {
				ringTimeout = 350 * time.Millisecond
			}
			pool, err := newMediaPool(addr, addr, 32000, 32999)
			if err != nil {
				t.Fatal(err)
			}
			if err = installCalls(ua, server, c, addr, addr, ringTimeout, pool); err != nil {
				t.Fatal(err)
			}
			if scenario == "recall" {
				c.switchboard.parkTimeout = 180 * time.Millisecond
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
			switch scenario {
			case "hold", "blind", "consult", "return", "decline", "conference", "park", "recall", "pickup", "cancel-consult", "consult-timeout", "live", "portal-transfer":
				checkControls(t, c, a, b, create("103"), scenario)
				return
			case "logger-offline":
				loggerOffline.Store(true)
				exercise(t, a, b, "caller-bye")
				waitUntil(t, func() bool { return !c.events.online.Load() && c.events.pending.Load() >= 4 })
				portalTest{t, c.handler("root", "")}.call("root", "GET", "history", "", 502)
				loggerOffline.Store(false)
				checkCallHistory(t, c, scenario)
				return
			case "recorder-offline":
				offline := httptest.NewServer(nil)
				offline.Close()
				c.records.base = offline.URL
				exercise(t, a, b, "caller-bye")
				c.records.wg.Wait()
				if c.records.errors() != 1 || c.records.lastError() == nil || c.records.lastError().From != a.number {
					t.Fatal("missing Recorder failure")
				}
				checkCallHistory(t, c, scenario)
				return
			case "web-phone":
				checkWebPhone(t, c, addr, pool, a, b)
				checkCallHistory(t, c, scenario)
				return
			}
			exercise(t, a, b, scenario)
			checkCallHistory(t, c, scenario)
			if scenario == "caller-bye" || scenario == "callee-bye" {
				checkRecording(t, c, scenario == "callee-bye")
			} else if scenario != "forged-bye" {
				if len(testRows(t, c)) != 0 {
					t.Fatal("unexpected recording")
				}
			}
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
	if scenario == "bad-offer" {
		inv.SetBody(testSDP(a.media, "111"))
	}
	if scenario == "foreign-domain" {
		inv.Recipient.Host = "foreign.test"
	}
	if scenario == "unregistered" || scenario == "foreign-domain" {
		a.send(inv)
		a.read("SIP/2.0 403")
		return
	}
	a.auth(inv)
	if scenario == "bad-offer" {
		a.follow(inv, a.read("SIP/2.0 488").(*sip.Response), sip.ACK, false)
		return
	}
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
	toB, valid := parseAudio(out.Body())
	if !valid || strings.Join(toB.formats, " ") != "8 0" || toB.endpoint.Addr() != netip.MustParseAddr("127.0.0.1") ||
		toB.endpoint.Port() == localPort(a.media) || out.CallID().Value() == inv.CallID().Value() || out.GetHeader("Authorization") != nil {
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
	format := "8"
	if scenario == "callee-bye" {
		format = "0"
	}
	if scenario == "bad-answer" {
		format = "111"
	}
	answer := sip.NewResponseFromRequest(out, 200, "OK", testSDP(b.media, format))
	answer.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	answer.AppendHeader(b.start(sip.REGISTER, b.number).Contact())
	b.send(answer)
	b.read("ACK")
	if scenario == "bad-answer" {
		a.follow(inv, a.read("SIP/2.0 488").(*sip.Response), sip.ACK, false)
		bye := b.read("BYE").(*sip.Request)
		b.send(sip.NewResponseFromRequest(bye, 200, "OK", nil))
		return
	}
	ok := a.read("SIP/2.0 200").(*sip.Response)
	toA, valid := parseAudio(ok.Body())
	if !valid || strings.Join(toA.formats, " ") != format || toA.endpoint.Addr() != toB.endpoint.Addr() ||
		toA.endpoint.Port() == localPort(b.media) || toA.endpoint == toB.endpoint || ok.To().Value() != early.To().Value() {
		t.Fatal("bad answer")
	}
	a.follow(inv, ok, sip.ACK, true)
	b.send(answer)
	b.read("ACK")
	checkAudio(t, a.media, b.media, toA.endpoint, toB.endpoint, format)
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
