package main

import (
	"crypto/rand"
	"crypto/subtle"
	"strconv"
	"strings"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
)

type binding struct {
	contact sip.ContactHeader
	source  string
	until   time.Time
	callID  string
	seq     uint32
}
type challenge struct {
	nonce string
	until time.Time
}

func digestChallenge(realm, nonce string) *digest.Challenge {
	return &digest.Challenge{Realm: realm, Nonce: nonce, Algorithm: "SHA-256", QOP: []string{"auth"}}
}

func (c *control) register(req *sip.Request, now time.Time) *sip.Response {
	reply := func(code int, reason string) *sip.Response { return sip.NewResponseFromRequest(req, code, reason, nil) }
	if !c.registrationEnabled() {
		return reply(403, "Registration Disabled")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	to, from := req.To(), req.From()
	if to == nil || from == nil || req.CallID() == nil || req.CSeq() == nil {
		return reply(400, "Bad Request")
	}
	n := to.Address.User
	if !strings.EqualFold(req.Recipient.Host, c.Domain) || !strings.EqualFold(to.Address.Host, c.Domain) || !strings.EqualFold(from.Address.Host, c.Domain) || from.Address.User != n || !numberPattern.MatchString(n) {
		return reply(403, "Forbidden")
	}
	if fail := c.authenticate(req, n, now); fail != nil {
		return fail
	}
	return c.updateBinding(req, n, now)
}

// Called under c.mu. Nonces are single-use and scoped to method and number.
func (c *control) authenticate(req *sip.Request, n string, now time.Time) *sip.Response {
	reply := func(code int, reason string) *sip.Response { return sip.NewResponseFromRequest(req, code, reason, nil) }
	key := string(req.Method) + ":" + n
	ha1, known := c.Accounts[n]
	ch := c.challenges[key]
	auth := req.GetHeader("Authorization")
	if auth == nil || !ch.until.After(now) {
		if !ch.until.After(now) {
			ch = challenge{rand.Text(), now.Add(time.Minute)}
			if known {
				if c.challenges == nil {
					c.challenges = make(map[string]challenge)
				}
				c.challenges[key] = ch
			}
		}
		if !known && auth != nil {
			return reply(403, "Forbidden")
		}
		res := reply(401, "Unauthorized")
		res.AppendHeader(sip.NewHeader("WWW-Authenticate", digestChallenge(c.Realm, ch.nonce).String()))
		return res
	}
	a, err := digest.ParseCredentials(auth.Value())
	if err != nil || !known || a.Username != n || a.Realm != c.Realm || a.Nonce != ch.nonce || a.URI != req.Recipient.String() || !strings.EqualFold(a.Algorithm, "SHA-256") || a.QOP != "auth" || a.Nc < 1 || a.Cnonce == "" {
		return reply(403, "Forbidden")
	}
	expected, err := digest.Digest(digestChallenge(c.Realm, ch.nonce), digest.Options{Method: string(req.Method), URI: a.URI, Username: n, A1: ha1, Count: a.Nc, Cnonce: a.Cnonce})
	if err != nil || subtle.ConstantTimeCompare([]byte(expected.Response), []byte(a.Response)) != 1 {
		return reply(403, "Forbidden")
	}
	delete(c.challenges, key)
	return nil
}

func (c *control) updateBinding(req *sip.Request, n string, now time.Time) *sip.Response {
	reply := func(code int, reason string) *sip.Response { return sip.NewResponseFromRequest(req, code, reason, nil) }
	b := c.live[n]
	if !b.until.After(now) {
		delete(c.live, n)
		b = binding{}
	}
	if len(req.GetHeaders("Contact"))+len(req.GetHeaders("m")) > 1 {
		return reply(400, "One Contact Required")
	}
	if h := req.Contact(); h != nil {
		expiry := "3600"
		if e := req.GetHeader("Expires"); e != nil {
			expiry = e.Value()
		}
		if v, ok := h.Params.Get("expires"); ok {
			expiry = v
		}
		seconds, err := strconv.ParseUint(expiry, 10, 32)
		if err != nil || h.Address.Wildcard && seconds != 0 || !h.Address.Wildcard && (h.Address.Host == "" || h.Address.Scheme != "sip") {
			return reply(400, "Invalid Contact")
		}
		id, seq := req.CallID().Value(), req.CSeq().SeqNo
		if b.callID == id && seq <= b.seq {
			return reply(500, "Out of Order")
		}
		if seconds == 0 {
			if h.Address.Wildcard || h.Address.String() == b.contact.Address.String() {
				delete(c.live, n)
				b = binding{}
			}
		} else {
			b = binding{*h, req.Source(), now.Add(time.Duration(min(seconds, 3600)) * time.Second), id, seq}
			if c.live == nil {
				c.live = make(map[string]binding)
			}
			c.live[n] = b
		}
	}
	res := reply(200, "OK")
	if b.until.After(now) {
		out := b.contact
		out.Params = sip.NewParams()
		out.Params.Add("expires", strconv.Itoa(int((b.until.Sub(now)+time.Second-1)/time.Second)))
		res.AppendHeader(&out)
	}
	return res
}
