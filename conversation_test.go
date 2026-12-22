package main

import (
	"bytes"
	"net/netip"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/pion/rtp"
	"github.com/tiblocko2/do-zvon/internal/events"
	"github.com/zaf/g711"
)

func (p *phone) acceptCall(out *sip.Request) (*sip.Response, netip.AddrPort) {
	p.t.Helper()
	offer, ok := parseAudio(out.Body())
	if !ok {
		p.t.Fatal("bad invite SDP")
	}
	answer := sip.NewResponseFromRequest(out, 200, "OK", testSDP(p.media, "0"))
	answer.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	answer.AppendHeader(p.start(sip.REGISTER, p.number).Contact())
	p.send(answer)
	p.read("ACK")
	return answer, offer.endpoint
}
func (p *phone) acceptBye() {
	p.t.Helper()
	bye := p.read("BYE").(*sip.Request)
	p.send(sip.NewResponseFromRequest(bye, 200, "OK", nil))
}
func (p *phone) acceptCancel(out *sip.Request) {
	p.t.Helper()
	cancel := p.read("CANCEL").(*sip.Request)
	p.send(sip.NewResponseFromRequest(cancel, 200, "OK", nil))
	p.send(sip.NewResponseFromRequest(out, 487, "Request Terminated", nil))
	p.read("ACK")
}

func (p *phone) hangup(out *sip.Request, res *sip.Response) {
	bye := p.start(sip.BYE, out.From().Address.User)
	bye.From().Params = res.To().Params
	bye.To().Params = out.From().Params
	*bye.CallID() = *out.CallID()
	bye.CSeq().SeqNo = out.CSeq().SeqNo + 1
	bye.Recipient = out.Contact().Address
	p.send(bye)
	p.read("SIP/2.0 200")
}

func drain(p *phone) {
	var buf [512]byte
	p.media.SetReadDeadline(time.Now().Add(10 * time.Millisecond))
	for {
		if _, err := p.media.Read(buf[:]); err != nil {
			return
		}
	}
}

func music(t *testing.T, p *phone) {
	t.Helper()
	var buf [512]byte
	p.media.SetReadDeadline(time.Now().Add(time.Second))
	for range 8 {
		n, err := p.media.Read(buf[:])
		if err != nil {
			t.Fatal(err)
		}
		var pkt rtp.Packet
		if pkt.Unmarshal(buf[:n]) != nil || pkt.PayloadType != 0 || len(pkt.Payload) != 160 {
			t.Fatal("bad music")
		}
		if bytes.Equal(pkt.Payload, packet(0, 0x51)[12:]) || bytes.Equal(pkt.Payload, packet(0, 0x32)[12:]) {
			t.Fatal("heard private conversation")
		}
		if !bytes.Equal(pkt.Payload, bytes.Repeat(pkt.Payload[:2], 80)) {
			return
		}
	}
	t.Fatal("no music")
}

func checkControls(t *testing.T, c *control, a, b, d *phone, scenario string) {
	t.Helper()
	s := c.switchboard
	for _, p := range []*phone{a, b, d} {
		p.auth(p.start(sip.REGISTER, p.number))
		p.read("SIP/2.0 200")
	}
	control := func(p *phone, dialog, kind, target string, want int) {
		t.Helper()
		got := s.perform(operation{kind: kind, number: p.number, source: p.conn.LocalAddr().String(), dialog: dialog, target: target})
		if got != want {
			t.Fatalf("%s: got %d, want %d", kind, got, want)
		}
	}
	inv := a.start(sip.INVITE, b.number)
	a.auth(inv)
	a.read("SIP/2.0 100")
	out := b.read("INVITE").(*sip.Request)
	ring := sip.NewResponseFromRequest(out, 180, "Ringing", nil)
	b.send(ring)
	*out.To() = *ring.To()
	a.read("SIP/2.0 180")
	if scenario == "pickup" {
		control(d, "", "pickup", "101", 403)
		control(d, "", "pickup", "102", 0)
		b.acceptCancel(out)
		b = d
		out = b.read("INVITE").(*sip.Request)
	}
	id := out.CallID().Value()
	_, toB := b.acceptCall(out)
	ok := a.read("SIP/2.0 200").(*sip.Response)
	a.follow(inv, ok, sip.ACK, true)
	answer, _ := parseAudio(ok.Body())
	toA := answer.endpoint
	checkAudio(t, a.media, b.media, toA, toB, "0")
	drain(a)
	drain(b)
	control(b, "wrong", "hold", "", 403)
	final := b
	switch scenario {
	case "live":
		testLive(t, c, a, b, id, toA, toB)
		return
	case "pickup":
	case "hold":
		control(b, id, "hold", "", 0)
		control(a, inv.CallID().Value(), "resume", "", 486)
		sendMedia(t, b.media, toB, packet(0, 0x51))
		sendMedia(t, a.media, toA, packet(0, 0x32))
		music(t, a)
		var data [256]byte
		b.media.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		if _, err := b.media.Read(data[:]); err == nil {
			t.Fatal("audio leaked during hold")
		}
		control(b, id, "resume", "", 0)
		drain(a)
		checkAudio(t, a.media, b.media, toA, toB, "0")
	case "park", "recall", "blind", "consult", "return", "conference", "decline", "cancel-consult", "consult-timeout", "portal-transfer":
		switch scenario {
		case "park", "recall":
			control(b, id, "park", "", 0)
			b.acceptBye()
			music(t, a)
			if scenario == "recall" {
				d = b
			} else {
				control(d, "", "retrieve", "102", 0)
			}
		case "blind":
			control(b, id, "blind", d.number, 0)
		case "portal-transfer":
			p := portalTest{t, c.handler("root", "")}
			row := p.live()
			p.call("root", "POST", "live/"+row.ID, `{"action":"transfer","side":"102","target":"103"}`, 204)
			p.call("root", "POST", "live/"+row.ID, `{"action":"hangup"}`, 404)
		default:
			control(b, id, "consult", "999", 404)
			control(b, id, "consult", d.number, 0)
		}
		toThird := d.read("INVITE").(*sip.Request)
		ringing := sip.NewResponseFromRequest(toThird, 180, "Ringing", nil)
		d.send(ringing)
		*toThird.To() = *ringing.To()
		music(t, a)
		if scenario == "decline" || scenario == "cancel-consult" || scenario == "consult-timeout" {
			if scenario == "decline" {
				d.send(sip.NewResponseFromRequest(toThird, 603, "Decline", nil))
				d.read("ACK")
			} else {
				if scenario == "cancel-consult" {
					control(b, id, "resume", "", 0)
				}
				d.acceptCancel(toThird)
			}
			waitUntil(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.busy[d.number] == nil })
			drain(a)
			checkAudio(t, a.media, b.media, toA, toB, "0")
			break
		}
		thirdOK, toD := d.acceptCall(toThird)
		if scenario == "blind" || scenario == "park" || scenario == "recall" || scenario == "portal-transfer" {
			if scenario == "blind" || scenario == "portal-transfer" {
				b.acceptBye()
			}
			final = d
			drain(a)
			checkAudio(t, a.media, d.media, toA, toD, "0")
			break
		}
		checkAudio(t, b.media, d.media, toB, toD, "0")
		music(t, a)
		drain(b)
		drain(d)
		switch scenario {
		case "consult":
			control(b, id, "complete", "", 0)
			b.acceptBye()
			final = d
			drain(a)
			checkAudio(t, a.media, d.media, toA, toD, "0")
		case "return":
			control(b, id, "resume", "", 0)
			d.acceptBye()
			drain(a)
			checkAudio(t, a.media, b.media, toA, toB, "0")
		case "conference":
			control(b, id, "conference", "", 0)
			verifyMix(t, []*phone{a, b, d}, []netip.AddrPort{toA, toB, toD})
			d.hangup(toThird, thirdOK)
			waitUntil(t, func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.busy[d.number] == nil })
			drain(a)
			drain(b)
			checkAudio(t, a.media, b.media, toA, toB, "0")
		}
	}
	a.follow(inv, ok, sip.BYE, true)
	a.read("SIP/2.0 200")
	final.acceptBye()
	waitUntil(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.dialogs) == 0 && len(s.busy) == 0 && len(s.parked) == 0 && len(s.ringing) == 0
	})
	c.records.wg.Wait()
	waitUntil(t, func() bool { return c.events.pending.Load() == 0 })
	page := portalTest{t, c.handler("root", "")}.page("root", "")
	if len(page.Rows) == 0 {
		t.Fatal("missing history")
	}
	if scenario == "hold" && (page.Rows[0].Held < 50 || page.Rows[0].Talk+page.Rows[0].Held > page.Rows[0].Duration) {
		t.Fatal("hold counted as talk")
	}
	for _, row := range page.Rows {
		if row.LinkedID == "" || row.LinkedID != page.Rows[0].LinkedID {
			t.Fatal("broken call chain")
		}
	}
	if scenario == "consult" || scenario == "conference" {
		rows := testRows(t, c)
		if len(rows) != len(page.Rows) || len(rows) < 3 {
			t.Fatalf("unsegmented history: %d recordings, %d rows", len(rows), len(page.Rows))
		}
		private := false
		for _, row := range rows {
			if row.From == "102" && row.To == "103" && row.Third == "" {
				private = true
			}
		}
		if !private {
			t.Fatal("missing private recording")
		}
		if rows := (eventsForNumber(t, c, "101")); len(rows) != len(page.Rows)-1 {
			t.Fatal("private segment in caller history")
		}
	}
}

func verifyMix(t *testing.T, phones []*phone, targets []netip.AddrPort) {
	t.Helper()
	values := []byte{0x12, 0x39, 0x96}
	var heard [3]bool
	for range 20 {
		for i, p := range phones {
			sendMedia(t, p.media, targets[i], packet(0, values[i]))
		}
		for i, p := range phones {
			var buf [512]byte
			p.media.SetReadDeadline(time.Now().Add(time.Second))
			n, err := p.media.Read(buf[:])
			if err != nil {
				t.Fatal(err)
			}
			var pkt rtp.Packet
			if pkt.Unmarshal(buf[:n]) != nil || len(pkt.Payload) != 160 {
				t.Fatal("invalid mixed audio")
			}
			x := int(g711.DecodeUlawFrame(values[(i+1)%3]))
			y := int(g711.DecodeUlawFrame(values[(i+2)%3]))
			if pkt.Payload[0] == g711.EncodeUlawFrame(int16((x+y)/2)) {
				heard[i] = true
			}
		}
		if heard[0] && heard[1] && heard[2] {
			return
		}
	}
	t.Fatalf("mix incorrect: %v", heard)
}

func eventsForNumber(t *testing.T, c *control, n string) []events.Record {
	var page events.Page
	if err := c.events.request(t.Context(), "/history", events.Filter{Own: n}, &page); err != nil {
		t.Fatal(err)
	}
	return page.Rows
}
