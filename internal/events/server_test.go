package events

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func TestLogger(t *testing.T) {
	const scope = "demo/branch1"
	token := rand.Text() + rand.Text()
	path := filepath.Join(t.TempDir(), "calls.db")
	s, err := New(path, scope, token)
	if err != nil {
		t.Fatal(err)
	}
	request := func(path, branch, key string, data any, status int) []byte {
		t.Helper()
		body, err := json.Marshal(data)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", path, bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("X-Branch", branch)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s: %d, want %d", path, w.Code, status)
		}
		return w.Body.Bytes()
	}
	request("/history", scope, "invalid", Filter{}, 401)
	request("/history", "demo/branch2", token, Filter{}, 401)
	request("/events", scope, token, []Event{{}}, 400)
	start := time.Now().UTC().Truncate(time.Millisecond)
	call := Call{ID: rand.Text(), Started: start, From: "101", To: "102"}
	event := func(kind string, sec int) Event {
		return Event{call, Change{Kind: kind, At: call.Started.Add(time.Duration(sec) * time.Second), EventID: rand.Text()}}
	}
	ended := event("ended", 15)
	ended.Code, ended.Reason = 200, "caller"
	answer := event("answered", 5)
	batch := []Event{ended, answer, event("started", 0), event("ringing", 1), answer}
	request("/events", scope, token, batch, 204)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if other, err := New(path, "demo/branch2", token); err == nil {
		other.Close()
		t.Fatal("opened foreign archive")
	}
	s, err = New(path, scope, token)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	request("/events", scope, token, batch, 204)
	page := func(filter Filter) Page {
		t.Helper()
		var p Page
		if err := json.Unmarshal(request("/history", scope, token, filter, 200), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	rows := page(Filter{}).Rows
	if len(rows) != 1 || len(rows[0].Events) != 4 || rows[0].Events[0].Kind != "started" || rows[0].Talk != 10000 || rows[0].Duration != 15000 || rows[0].Result != "answered" {
		t.Fatalf("unexpected timeline %+v", rows)
	}
	batch = nil
	for i := range 52 {
		call.ID = rand.Text()
		call.Started = start.Add(time.Duration(i+1) * time.Second)
		e := event("ended", 3)
		e.Code, e.Reason = 487, "cancel"
		batch = append(batch, e)
	}
	request("/events", scope, token, batch, 204)
	first := page(Filter{})
	if len(first.Rows) != 50 || first.Next == "" {
		t.Fatal("missing cursor")
	}
	last := page(Filter{Before: first.Next})
	if len(last.Rows) != 3 || last.Next != "" || !last.Rows[0].Started.Before(first.Rows[49].Started) {
		t.Fatal("wrong second page")
	}
	if len(page(Filter{Since: start, Until: start.Add(time.Second)}).Rows) != 1 {
		t.Fatal("date interval must be half-open")
	}
	if len(page(Filter{Own: "101", Result: "missed"}).Rows) != 0 || len(page(Filter{Own: "102", Result: "missed"}).Rows) != 50 {
		t.Fatal("wrong missed calls")
	}
}
