package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/icholy/digest"
)

func TestAccountRegistration(t *testing.T) {
	c := &control{Domain: "office.test", path: filepath.Join(t.TempDir(), "config.json")}
	h := c.handler("key", "")
	api := func(method, path, body string, code int) string {
		t.Helper()
		req := httptest.NewRequest(method, "/api/accounts"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer key")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatalf("%s %s got %d", method, path, w.Code)
		}
		return w.Body.String()
	}
	const pass = "test-password-777"
	const body = `{"number":"101","password":"` + pass + `"}`
	api("POST", "", `{"number":"101","password":"short"}`, 400)
	api("POST", "", body, 204)
	api("POST", "", body, 409)
	data, err := os.ReadFile(c.path)
	if err != nil || strings.Contains(string(data), pass) {
		t.Fatal("storage")
	}
	restored := &control{path: c.path}
	if err = json.Unmarshal(data, restored); err != nil {
		t.Fatal(err)
	}
	c = restored
	h = c.handler("key", "")
	now := time.Now()
	req := sip.NewRequest(sip.REGISTER, sip.Uri{Scheme: "sip", Host: "office.test"})
	addr := sip.Uri{Scheme: "sip", Host: "office.test", User: "101"}
	req.AppendHeader(&sip.ToHeader{Address: addr})
	req.AppendHeader(&sip.FromHeader{Address: addr})
	call := sip.CallIDHeader("abc")
	req.AppendHeader(&call)
	req.AppendHeader(&sip.CSeqHeader{SeqNo: 1, MethodName: sip.REGISTER})
	req.AppendHeader(&sip.ContactHeader{Address: sip.Uri{Scheme: "sip", Host: "127.0.0.1", User: "101"}})
	check := func(code int) *sip.Response {
		t.Helper()
		res := c.register(req, now)
		if res.StatusCode != code {
			t.Fatalf("got %d want %d", res.StatusCode, code)
		}
		return res
	}
	sign := func(password string) {
		t.Helper()
		req.RemoveHeader("Authorization")
		challenge, err := digest.ParseChallenge(check(401).GetHeader("WWW-Authenticate").Value())
		if err != nil {
			t.Fatal(err)
		}
		cred, err := digest.Digest(challenge, digest.Options{Method: "REGISTER", URI: req.Recipient.String(), Username: "101", Password: password})
		if err != nil {
			t.Fatal(err)
		}
		req.AppendHeader(sip.NewHeader("Authorization", cred.String()))
		req.CSeq().SeqNo++
	}
	req.To().Address.Host = "other.test"
	check(403)
	req.To().Address.Host = "office.test"
	sign("incorrect")
	check(403)
	sign(pass)
	check(200)
	if !strings.Contains(api("GET", "", "", 200), "expires") {
		t.Fatal("missing registration")
	}
	check(401)
	now = now.Add(2 * time.Hour)
	req.RemoveHeader("Contact")
	sign(pass)
	if check(200).Contact() != nil {
		t.Fatal("expired binding returned")
	}
	req.AppendHeader(&sip.ContactHeader{Address: addr})
	sign(pass)
	check(200)
	req.AppendHeader(sip.NewHeader("Expires", "0"))
	sign(pass)
	check(200)
	if len(c.live) != 0 {
		t.Fatal("still registered")
	}
	req.RemoveHeader("Expires")
	sign(pass)
	check(200)
	api("PUT", "/101", `{"password":"new-password-123"}`, 204)
	if len(c.live) != 0 {
		t.Fatal("rotation kept binding")
	}
	sign(pass)
	check(403)
	sign("new-password-123")
	check(200)
	if err := c.save("other.test"); err != nil || len(c.live) != 0 || len(c.Accounts) != 1 {
		t.Fatal("domain change")
	}
	api("DELETE", "/101", "", 204)
	if len(c.Accounts) != 0 {
		t.Fatal("delete")
	}
}
