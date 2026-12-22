package main

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiblocko2/do-zvon/internal/events"
)

const testScope = "demo/branch1"

var eventKey = rand.Text() + rand.Text()

func testLogger(t *testing.T) http.Handler {
	t.Helper()
	logger, err := events.New(filepath.Join(t.TempDir(), "archive.db"), testScope, eventKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logger.Close() })
	return logger
}

func testClient(t *testing.T, addr, path string, limit int64) *eventClient {
	t.Helper()
	c, err := newEventClient(addr, eventKey, testScope, path, limit)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func withEvents(t *testing.T, ctl *control) *atomic.Bool {
	t.Helper()
	logger := testLogger(t)
	offline := new(atomic.Bool)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			w.WriteHeader(503)
			return
		}
		logger.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	ctl.events = testClient(t, srv.URL, filepath.Join(t.TempDir(), "outbox.db"), 100)
	t.Cleanup(ctl.events.close)
	return offline
}

func waitUntil(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(6 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for events")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (p portalTest) page(key, query string) events.Page {
	p.t.Helper()
	var page events.Page
	if err := json.Unmarshal(p.call(key, "GET", "history"+query, "", 200), &page); err != nil {
		p.t.Fatal(err)
	}
	return page
}

func checkCallHistory(t *testing.T, c *control, scenario string) {
	t.Helper()
	p := portalTest{t, c.handler("root", "")}
	want := map[string]string{
		"cancel": "cancelled", "cancel-race": "cancelled", "timeout": "no_answer", "busy": "busy",
		"web-phone": "declined", "offline": "unavailable", "bad-answer": "failed", "bad-offer": "failed",
		"caller-bye": "answered", "callee-bye": "answered", "forged-bye": "answered",
		"recorder-offline": "answered", "logger-offline": "answered",
	}[scenario]
	if want == "" {
		if c.events.pending.Load() != 0 || len(p.page("root", "").Rows) != 0 {
			t.Fatal("unauthenticated attempt in history")
		}
		return
	}
	var row events.Record
	waitUntil(t, func() bool {
		if c.events.pending.Load() != 0 {
			return false
		}
		page := p.page("root", "")
		if scenario == "web-phone" {
			// The browser declines the first call, then answers the second.
			if len(page.Rows) < 2 {
				return false
			}
			if len(page.Rows) != 2 || page.Rows[0].Result != "answered" {
				t.Fatal("missing second browser call")
			}
			row = page.Rows[1]
			return true
		}
		if len(page.Rows) == 0 {
			return false
		}
		if len(page.Rows) != 1 {
			t.Fatalf("got %d CDRs", len(page.Rows))
		}
		row = page.Rows[0]
		return want != "answered" || row.Recording == "saved" || row.Recording == "failed"
	})
	if row.From != "101" || row.To != "102" || row.Result != want || row.Events[0].Kind != "started" || row.Ended.Before(row.Started) {
		t.Fatalf("unexpected CDR %+v", row)
	}
	if want == "answered" {
		if row.Answered.IsZero() || row.Talk > row.Duration {
			t.Fatal("invalid answer time")
		}
		if scenario == "recorder-offline" {
			if row.Recording != "failed" || row.RecordingID != "" {
				t.Fatal("missing recording error")
			}
		} else {
			if row.Recording != "saved" || row.RecordingID == "" {
				t.Fatal("no recording link")
			}
			p.call("root", "GET", "recordings/"+row.RecordingID, "", 200)
		}
	} else if row.Recording != "off" || !row.Answered.IsZero() || row.Talk != 0 {
		t.Fatal("unexpected answer")
	}
}

func TestOutboxRestart(t *testing.T) {
	logger := testLogger(t)
	var reject atomic.Bool
	reject.Store(true)
	var delivered atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate losing the acknowledgement after a successful commit.
		if r.URL.Path == "/events" && reject.Load() {
			logger.ServeHTTP(httptest.NewRecorder(), r)
			delivered.Store(true)
			w.WriteHeader(503)
			return
		}
		logger.ServeHTTP(w, r)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "outbox.db")
	c := testClient(t, srv.URL, path, 2)
	trace := c.begin("101", "102", time.Now())
	trace.response(486)
	trace.finish()
	trace.emit("ringing", "")
	waitUntil(t, delivered.Load)
	c.close()
	if c.pending.Load() != 2 || c.dropped.Load() != 1 {
		t.Fatal("bad queue counters")
	}
	if wrong, err := newEventClient(srv.URL, eventKey, "demo/branch2", path, 2); err == nil {
		wrong.close()
		t.Fatal("foreign queue accepted")
	}
	reject.Store(false)
	c = testClient(t, srv.URL, path, 2)
	defer c.close()
	waitUntil(t, func() bool { return c.pending.Load() == 0 })
	var page events.Page
	if err := c.request(t.Context(), "/history", events.Filter{}, &page); err != nil || len(page.Rows) != 1 || len(page.Rows[0].Events) != 2 || page.Rows[0].Result != "busy" {
		t.Fatalf("lost or duplicated CDR %v %+v", err, page)
	}
}

func TestHistoryScope(t *testing.T) {
	ctl := &control{Domain: "lab.test", path: filepath.Join(t.TempDir(), "config.json"), Accounts: map[string]string{"102": "x"}, records: testRecorder(t)}
	withEvents(t, ctl)
	p := portalTest{t, ctl.handler("root", "")}
	user := `{"login":"anna","name":"Анна","password":"example-portal-password","scope":"own","rights":["history.view"],"number":"102"}`
	p.call("root", "POST", "users", user, 204)
	key := p.login()
	start := time.Now()
	recording := "1700000000000-" + rand.Text()
	for i, pair := range [][2]string{{"101", "102"}, {"101", "102"}, {"102", "103"}, {"103", "104"}} {
		at := start.Add(-time.Hour)
		if i > 0 {
			at = time.Now()
		}
		trace := ctl.events.begin(pair[0], pair[1], at)
		if i == 1 {
			trace.response(408)
		} else {
			trace.emit("answered", "")
			trace.end(200, "callee")
			trace.emit("saved", recording)
		}
		trace.finish()
	}
	waitUntil(t, func() bool { return ctl.events.pending.Load() == 0 })
	if len(p.page("root", "").Rows) != 4 || len(p.page(key, "?scope=branch&own=103").Rows) != 2 || len(p.page(key, "?number=104").Rows) != 0 {
		t.Fatal("scope leak")
	}
	if rows := p.page(key, "?direction=incoming&result=missed").Rows; len(rows) != 1 || rows[0].Result != "no_answer" {
		t.Fatal("missed filter")
	}
	if rows := p.page("root", "?number=103&direction=incoming").Rows; len(rows) != 1 || rows[0].From != "102" {
		t.Fatal("number filter")
	}
	if body := string(p.call(key, "GET", "history?direction=outgoing", "", 200)); strings.Contains(body, recording) || !strings.Contains(body, "answered") {
		t.Fatal("recording id leak or missing row")
	}
	p.call(key, "GET", "recordings/"+recording, "", 403)
	p.call("root", "GET", "history?direction=incoming", "", 400)
	p.call("root", "GET", "history?since=invalid", "", 400)
	p.call("root", "GET", "history?result=x", "", 400)
	p.call("root", "PUT", "users/anna", strings.Replace(user, `"number":"102"`, `"number":""`, 1), 204)
	if len(p.page(p.login(), "").Rows) != 0 {
		t.Fatal("unlinked user saw calls")
	}
}

func TestHistoryTemplates(t *testing.T) {
	expected := []string{"branch", "", "branch", "own", "own", "branch", "own", "own", "branch", ""}
	for i, p := range standardTemplates {
		if p.allows(viewHistory) != (expected[i] != "") || (p.allows(viewHistory) && p.Scope != expected[i]) {
			t.Error(p.Name)
		}
	}
	old := policy{Rights: []string{overview, numbers, createNumber, changePassword, deleteNumber, settings, recordings, listen, download, manageAccess}, Scope: "branch"}
	if !old.valid() || old.allows(viewHistory) {
		t.Fatal("old owner policy changed")
	}
}
