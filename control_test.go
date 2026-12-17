package main

import (
	"github.com/emiago/sipgo/sip"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestControlAuthorizationAndLiveConfiguration(t *testing.T) {
	c := &control{Domain: "old.pbx.test", path: filepath.Join(t.TempDir(), "config.json")}
	h := c.handler("secret", "127.0.0.1:5060")
	for _, tc := range []struct {
		method, path, body, token string
		code                      int
	}{
		{"GET", "/api/status", "", "", 401},
		{"GET", "/api/accounts", "", "", 401},
		{"POST", "/api/accounts", "", "", 401},
		{"DELETE", "/api/accounts/101", "", "", 401},
		{"PUT", "/api/config", `{"domain":"new.pbx.test"}`, "", 401},
		{"PUT", "/api/config", `{"domain":"../../bad"}`, "secret", 400},
		{"PUT", "/api/config", `{"domain":"new.pbx.test"}`, "secret", 204},
		{"GET", "/api/status", "", "secret", 200},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer "+tc.token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code {
			t.Fatalf("%s: %d %s", tc.path, w.Code, w.Body.String())
		}
	}
	data, err := os.ReadFile(c.path)
	if err != nil || !strings.Contains(string(data), "new.pbx.test") {
		t.Fatalf("persistence: %s %v", data, err)
	}
	for _, host := range []string{"old.pbx.test", "new.pbx.test"} {
		got := response(sip.NewRequest(sip.OPTIONS, sip.Uri{Host: host}), c.domain()).StatusCode
		if (host == "new.pbx.test") != (got == 200) {
			t.Fatalf("live SIP configuration: %s %d", host, got)
		}
	}
}

func TestFailedSaveKeepsDomain(t *testing.T) {
	c := &control{Domain: "old.pbx.test", path: filepath.Join(t.TempDir(), "missing", "config.json")}
	if c.save("new.pbx.test") == nil || c.domain() != "old.pbx.test" {
		t.Fatal("failed save changed domain")
	}
}

func TestWebAssets(t *testing.T) {
	h := (&control{}).handler("secret", "")
	for _, path := range []string{"/", "/app.js", "/style.css"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 {
			t.Fatalf("%s: %d", path, w.Code)
		}
	}
}
