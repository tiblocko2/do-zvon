package main

import (
	"crypto/rand"
	"net/http"
	"time"

	"github.com/tiblocko2/do-zvon/internal/events"
	"github.com/tiblocko2/do-zvon/internal/recorder"
)

// The Recorder goroutine only reads client and call. SIP owns the outcome.
type callTrace struct {
	client *eventClient
	call   events.Call
	code   int
	reason string
}

func (c *eventClient) begin(from, to string, now time.Time) *callTrace {
	if c == nil {
		return nil
	}
	id := rand.Text()
	t := &callTrace{client: c, call: events.Call{ID: id, LinkedID: id, From: from, To: to, Started: now}, code: 502, reason: "error"}
	t.emit("started", "")
	return t
}

func (t *callTrace) next(from, to string) *callTrace { return t.linked(from, to, "") }
func (t *callTrace) linked(from, to, third string) *callTrace {
	if t == nil {
		return nil
	}
	next := &callTrace{client: t.client, call: events.Call{ID: rand.Text(), LinkedID: t.call.LinkedID, From: from, To: to, Third: third, Started: time.Now()}, code: 502, reason: "error"}
	next.emit("started", "")
	return next
}

func (t *callTrace) emit(kind, id string) {
	if t == nil {
		return
	}
	change := events.Change{Kind: kind, EventID: rand.Text(), At: t.call.Started.Add(time.Since(t.call.Started)), RecordingID: id}
	if kind == "started" {
		change.At = t.call.Started
	}
	if kind == "ended" {
		change.Code = t.code
		change.Reason = t.reason
	}
	t.client.enqueue(events.Event{Call: t.call, Change: change})
}

func (t *callTrace) end(code int, reason string) {
	if t != nil {
		t.code = code
		t.reason = reason
	}
}
func (t *callTrace) response(code int) { t.end(code, "response") }
func (t *callTrace) finish()           { t.emit("ended", "") }

func (c *eventClient) status() any {
	if c == nil {
		return nil
	}
	return map[string]any{"online": c.online.Load(), "pending": c.pending.Load(), "limit": c.limit, "dropped": c.dropped.Load()}
}

func (c *control) history(w http.ResponseWriter, r *http.Request) {
	if c.events == nil {
		w.WriteHeader(503)
		return
	}
	user := currentUser(r)
	values := r.URL.Query()
	filter := events.Filter{Number: values.Get("number"), Direction: values.Get("direction"), Result: values.Get("result"), Before: values.Get("before")}
	for name, target := range map[string]*time.Time{"since": &filter.Since, "until": &filter.Until} {
		if v := values.Get(name); v != "" {
			at, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				w.WriteHeader(400)
				return
			}
			*target = at
		}
	}
	if !filter.Until.IsZero() && !filter.Since.Before(filter.Until) {
		w.WriteHeader(400)
		return
	}
	if user.Scope != "branch" {
		if user.Scope != "own" || user.Number == "" || user.LinkedAt.IsZero() {
			respondJSON(w, events.Page{Rows: []events.Record{}})
			return
		}
		filter.Own = user.Number
		if filter.Since.Before(user.LinkedAt) {
			filter.Since = user.LinkedAt
		}
	}
	if !filter.Valid() {
		w.WriteHeader(400)
		return
	}
	var page events.Page
	if err := c.events.request(r.Context(), "/history", filter, &page); err != nil {
		w.WriteHeader(502)
		return
	}
	for i := range page.Rows {
		row := &page.Rows[i]
		if !filter.Matches(row) {
			w.WriteHeader(502)
			return
		}
		if !user.allows(recordings) || (!user.allows(listen) && !user.allows(download)) || c.records == nil || !recorder.ValidID(row.RecordingID) {
			row.RecordingID = ""
		}
		for j := range row.Events {
			row.Events[j].RecordingID = ""
			if user.Scope != "branch" || !user.allows(viewLive) {
				row.Events[j].Actor = ""
				row.Events[j].Target = ""
			}
		}
	}
	respondJSON(w, page)
}
