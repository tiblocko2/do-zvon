// Package events defines the branch PBX / Event Logger protocol.
package events

import (
	"fmt"
	"regexp"
	"slices"
	"time"
)

type Call struct {
	LinkedID string    `json:"linked_id,omitempty"`
	Third    string    `json:"third,omitempty"`
	ID       string    `json:"call_id"`
	From     string    `json:"from"`
	To       string    `json:"to"`
	Started  time.Time `json:"started"`
}

type Change struct {
	Actor       string    `json:"actor,omitempty"`
	Target      string    `json:"target,omitempty"`
	EventID     string    `json:"event_id"`
	At          time.Time `json:"at"`
	Kind        string    `json:"kind"`
	Code        int       `json:"code,omitempty"`
	Reason      string    `json:"reason,omitempty"`
	RecordingID string    `json:"recording_id,omitempty"`
}

type Event struct {
	Call
	Change
}

type Record struct {
	Call
	Answered    time.Time `json:"answered,omitzero"`
	Ended       time.Time `json:"ended,omitzero"`
	Duration    int64     `json:"duration_ms"`
	Talk        int64     `json:"talk_ms"`
	Held        int64     `json:"held_ms"`
	Result      string    `json:"result"`
	Direction   string    `json:"direction"`
	Missed      bool      `json:"missed"`
	Recording   string    `json:"recording"`
	RecordingID string    `json:"recording_id,omitempty"`
	Events      []Change  `json:"events"`
}

var (
	identifier = regexp.MustCompile(`^[a-zA-Z0-9_-]{8,80}$`)
	number     = regexp.MustCompile(`^[0-9]{2,12}$`)
)

func (e Event) Valid() bool {
	if e.LinkedID != "" && !identifier.MatchString(e.LinkedID) || e.Third != "" && !number.MatchString(e.Third) {
		return false
	}
	if !identifier.MatchString(e.ID) || !identifier.MatchString(e.EventID) || !number.MatchString(e.From) || !number.MatchString(e.To) ||
		e.Started.Year() < 2000 || e.Started.Year() > 2200 || e.At.Before(e.Started) || e.At.Sub(e.Started) > 24*time.Hour {
		return false
	}
	if e.RecordingID != "" && (e.Kind != "saved" || !identifier.MatchString(e.RecordingID)) {
		return false
	}
	switch e.Kind {
	case "live_transfer", "live_hangup", "live_listen", "live_whisper", "live_barge", "live_disconnect":
		return len(e.Actor) > 0 && len(e.Actor) <= 64 && (e.Target == "" || number.MatchString(e.Target))
	case "ended":
		return e.Code >= 200 && e.Code <= 699 && slices.Contains([]string{"caller", "callee", "limit", "no_ack", "error", "cancel", "response", "switch", "admin"}, e.Reason)
	case "saved":
		return e.RecordingID != "" && e.Code == 0 && e.Reason == ""
	case "started", "ringing", "answered", "recording", "recording_failed", "hold", "resume", "park", "pickup", "blind", "consult", "transfer", "conference", "retrieve", "recall":
		return e.Code == 0 && e.Reason == ""
	}
	return false
}

// Fixed width, sortable even when two attempts have the same timestamp.
func (c Call) key() string { return fmt.Sprintf("%019d.%s", c.Started.UnixNano(), c.ID) }

func outcome(code int) string {
	switch code {
	case 486, 600:
		return "busy"
	case 603, 403:
		return "declined"
	case 487:
		return "cancelled"
	case 408:
		return "no_answer"
	case 404, 480:
		return "unavailable"
	}
	return "failed"
}

// Recompute from the small per-call timeline. Recorder acknowledgements can
// arrive before or after BYE and retries need not arrive in time order.
func (r *Record) add(change Change) {
	r.Events = append(r.Events, change)
	slices.SortStableFunc(r.Events, func(a, b Change) int { return a.At.Compare(b.At) })
	r.Recording = "off"
	var held time.Time
	var paused time.Duration
	r.Held = 0
	for _, e := range r.Events {
		if !held.IsZero() && (e.Kind == "resume" || e.Kind == "ended") {
			paused += e.At.Sub(held)
			held = time.Time{}
		}
		switch e.Kind {
		case "hold", "park":
			if held.IsZero() && !r.Answered.IsZero() {
				held = e.At
			}
		case "answered":
			r.Answered = e.At
		case "ended":
			r.Ended = e.At
			r.Duration = r.Ended.Sub(r.Started).Milliseconds()
			r.Result = outcome(e.Code)
		case "recording":
			r.Recording = "pending"
		case "saved":
			r.Recording = "saved"
			r.RecordingID = e.RecordingID
		case "recording_failed":
			r.Recording = "failed"
		}
	}
	if !r.Answered.IsZero() && !r.Ended.IsZero() {
		r.Result = "answered"
		r.Held = paused.Milliseconds()
		r.Talk = max(0, (r.Ended.Sub(r.Answered) - paused).Milliseconds())
	}
	r.Missed = r.Result == "no_answer" || r.Result == "cancelled" || r.Result == "unavailable"
}
