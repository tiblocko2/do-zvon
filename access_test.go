package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tiblocko2/do-zvon/internal/recorder"
)

type portalTest struct {
	t *testing.T
	h http.Handler
}

func (p portalTest) call(key, method, path, body string, code int) []byte {
	p.t.Helper()
	r := httptest.NewRequest(method, "/api/"+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	w := httptest.NewRecorder()
	p.h.ServeHTTP(w, r)
	if w.Code != code {
		p.t.Fatalf("%s %s: got %d, want %d", method, path, w.Code, code)
	}
	return w.Body.Bytes()
}

const testCredentials = `{"login":"Anna","password":"example-portal-password"}`

func (p portalTest) login() string {
	p.t.Helper()
	var response struct{ Token string }
	if json.Unmarshal(p.call("", "POST", "login", testCredentials, 200), &response) != nil || response.Token == "" {
		p.t.Fatal("missing session")
	}
	return response.Token
}

func TestPortalAccess(t *testing.T) {
	c := &control{Domain: "lab.test", path: filepath.Join(t.TempDir(), "config.json")}
	p := portalTest{t, c.handler("root", "")}
	p.call("", "GET", "session", "", 401)
	p.call("", "POST", "login", testCredentials, 401)
	p.call("root", "POST", "templates", `{"name":"Дежурный","rights":["overview.view"],"scope":"own"}`, 204)
	p.call("root", "POST", "templates", `{"name":"дежурный","rights":[],"scope":"own"}`, 409)
	p.call("root", "POST", "users", `{"login":"anna","name":"Анна","password":"example-portal-password","template":"Дежурный","rights":["overview.view","accounts.view"],"scope":"own"}`, 204)
	if len(c.Accounts) != 0 {
		t.Fatal("portal user consumed SIP quota")
	}
	data := p.call("root", "GET", "users", "", 200)
	var list struct {
		Templates []roleTemplate
		Users     []portalUser
	}
	if json.Unmarshal(data, &list) != nil || len(list.Templates) != 11 || len(list.Users) != 1 || bytes.Contains(data, []byte("hash")) || bytes.Contains(data, []byte(c.Access.Users["anna"].Hash)) {
		t.Fatal("bad directory")
	}
	for _, tpl := range list.Templates {
		if !tpl.valid() {
			t.Error(tpl.Name)
		}
	}
	p.call("", "POST", "login", `{"login":"anna","password":"wrong"}`, 401)
	key := p.login()
	p.call(key, "GET", "history", "", 403)
	p.call(key, "GET", "session", "", 200)
	p.call(key, "GET", "accounts", "", 200)
	p.call(key, "GET", "status", "", 200)
	for _, route := range []string{"GET users", "POST users", "PUT users/anna", "DELETE users/anna", "POST templates", "DELETE templates/abc", "POST accounts", "PUT accounts/101", "DELETE accounts/101", "GET recordings", "GET recordings/abc", "PUT config"} {
		method, path, _ := strings.Cut(route, " ")
		p.call(key, method, path, "{}", 403)
	}
	p.call("root", "DELETE", "templates/"+list.Templates[10].ID, "", 204)
	p.call(key, "GET", "status", "", 200)
	p.call("root", "PUT", "config", `{"domain":"new.test"}`, 204)
	raw, err := os.ReadFile(c.path)
	if err != nil || bytes.Contains(raw, []byte("example-portal-password")) || bytes.Contains(raw, []byte(key)) {
		t.Fatal("unsafe config")
	}
	restored := &control{path: c.path}
	if err = json.Unmarshal(raw, restored); err != nil {
		t.Fatal(err)
	}
	other := portalTest{t, restored.handler("root", "")}
	other.call(key, "GET", "session", "", 401)
	other.call(other.login(), "GET", "accounts", "", 200)
	p.call(key, "DELETE", "session", "", 204)
	p.call(key, "GET", "status", "", 401)
	expired := p.login()
	c.sessions[expired] = portalSession{c.Access.Users["anna"], time.Now().Add(-time.Minute)}
	p.call(expired, "GET", "session", "", 401)
	key = p.login()
	p.call("root", "PUT", "users/anna", `{"login":"anna","name":"Аня","scope":"own","rights":[],"disabled":true}`, 204)
	p.call(key, "GET", "session", "", 401)
	p.call("", "POST", "login", testCredentials, 401)
	p.call("root", "PUT", "users/anna", `{"login":"anna","name":"Аня","scope":"own","rights":[],"password":"another-portal-password"}`, 204)
	p.call("", "POST", "login", testCredentials, 401)
	p.call("root", "DELETE", "users/anna", "", 204)
	if len(c.Access.Users) != 0 {
		t.Fatal("user was not removed")
	}
}

func TestPortalRecordings(t *testing.T) {
	s := testRecorder(t)
	c := &control{Domain: "lab.test", path: filepath.Join(t.TempDir(), "config.json"), records: s, Accounts: map[string]string{"101": "hash"}}
	p := portalTest{t, c.handler("root", "")}
	makeCall := func(from, to string) {
		r := s.start(from, to)
		sendTimed(r, 0, 0, 0)
		r.finish()
		s.wg.Wait()
	}
	makeCall("101", "103")
	time.Sleep(2 * time.Millisecond)
	p.call("root", "POST", "users", `{"login":"anna","name":"Анна","number":"101","password":"example-portal-password","scope":"own","rights":["recordings.view","recordings.play","overview.view"]}`, 204)
	makeCall("102", "101")
	makeCall("102", "104")
	key := p.login()
	var visible []recorder.Info
	if json.Unmarshal(p.call(key, "GET", "recordings", "", 200), &visible) != nil || len(visible) != 1 || visible[0].To != "101" {
		t.Fatal(visible)
	}
	rows := testRows(t, c)
	if len(rows) != 3 {
		t.Fatal(rows)
	}
	for _, row := range rows {
		path := "recordings/" + row.ID
		if row.ID == visible[0].ID {
			p.call(key, "GET", path, "", 200)
			p.call(key, "GET", path+"?download=1", "", 403)
			p.call("root", "GET", path+"?download=1", "", 200)
		} else {
			p.call(key, "GET", path, "", 404)
		}
	}
	s.lastFailure.Store(&recorder.Start{From: "102", To: "104"})
	if !bytes.Contains(p.call(key, "GET", "status", "", 200), []byte(`"last_recording_error":null`)) {
		t.Fatal("leaked last recording error")
	}
	p.call("root", "DELETE", "accounts/101", "", 204)
	p.call(key, "GET", "session", "", 401)
	p.call("root", "POST", "accounts", `{"number":"101","password":"example-new-number"}`, 204)
	key = p.login()
	if string(bytes.TrimSpace(p.call(key, "GET", "recordings", "", 200))) != "[]" {
		t.Fatal("number reuse")
	}
	p.call(key, "GET", "recordings/"+visible[0].ID, "", 404)
	p.call("root", "PUT", "users/anna", `{"login":"anna","name":"Анна","scope":"branch","rights":["recordings.view","recordings.download"]}`, 204)
	key = p.login()
	p.call(key, "GET", "recordings/"+visible[0].ID, "", 403)
	p.call(key, "GET", "recordings/"+visible[0].ID+"?download=1", "", 200)
}

func TestPortalValidation(t *testing.T) {
	c := &control{Domain: "lab.test", path: filepath.Join(t.TempDir(), "missing", "config.json")}
	p := portalTest{t, c.handler("root", "")}
	for _, rights := range []string{`["unknown"]`, `["users.manage"]`, `["accounts.delete"]`, `["recordings.play"]`, `["overview.view","overview.view"]`} {
		p.call("root", "POST", "templates", `{"name":"test","scope":"branch","rights":`+rights+"} ", 400)
	}
	p.call("root", "POST", "users", `{"login":"anna","name":"Анна","scope":"own","rights":[],"password":"123"}`, 400)
	p.call("root", "POST", "users", `{"login":"anna","name":"Анна","scope":"own","rights":[],"number":"101","password":"example-portal-password"}`, 400)
	p.call("root", "POST", "users", `{"login":"anna","name":"Анна","scope":"own","rights":[],"password":"example-portal-password"}`, 500)
	if len(c.Access.Users) > 0 {
		t.Fatal("failed write published")
	}
}

func TestPortalOwner(t *testing.T) {
	c := &control{Domain: "lab.test", path: filepath.Join(t.TempDir(), "config.json")}
	p := portalTest{t, c.handler("root", "")}
	data, err := json.Marshal(map[string]any{
		"login": "anna", "name": "Анна", "password": "example-portal-password",
		"rights": fullAccess.Rights, "scope": "branch", "template": "Владелец компании",
	})
	if err != nil {
		t.Fatal(err)
	}
	p.call("root", "POST", "users", string(data), 204)
	key := p.login()
	p.call(key, "DELETE", "users/anna", "", 403)
	p.call(key, "POST", "users", `{"login":"reader","name":"Reader","scope":"own","rights":[],"password":"example-test-reader"}`, 204)
	p.call(key, "DELETE", "users/reader", "", 204)
	p.call("root", "DELETE", "users/anna", "", 204)
	p.call(key, "GET", "users", "", 401)
}
