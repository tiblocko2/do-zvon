package events

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"time"

	bolt "go.etcd.io/bbolt"
)

var (
	records       = []byte("calls")
	seen          = []byte("events")
	metadata      = []byte("metadata")
	scopeKey      = []byte("scope")
	cursorPattern = regexp.MustCompile(`^[0-9]{19}\.[a-zA-Z0-9_-]{8,80}$`)
	scopePattern  = regexp.MustCompile(`^(standalone|[a-z0-9][a-z0-9_-]{0,63}/[a-z0-9][a-z0-9_-]{0,63})$`)
)

// Bind both the PBX queue and the Logger archive to a single branch.
func Open(path, scope string, buckets ...[]byte) (*bolt.DB, error) {
	if !scopePattern.MatchString(scope) {
		return nil, errors.New("invalid company/branch scope")
	}
	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		return nil, err
	}
	err = db.Update(func(tx *bolt.Tx) error {
		meta, err := tx.CreateBucketIfNotExists(metadata)
		if err != nil {
			return err
		}
		if old := meta.Get(scopeKey); old != nil && string(old) != scope {
			return errors.New("database belongs to another branch")
		}
		for _, name := range buckets {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return err
			}
		}
		return meta.Put(scopeKey, []byte(scope))
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

var invalidEvent = errors.New("conflicting event")

func appendBatch(db *bolt.DB, batch []Event) error {
	return db.Update(func(tx *bolt.Tx) error {
		calls, ids := tx.Bucket(records), tx.Bucket(seen)
		for _, e := range batch {
			key, id := []byte(e.key()), []byte(e.EventID)
			if old := ids.Get(id); old != nil {
				if !bytes.Equal(old, key) {
					return invalidEvent
				}
				continue
			}
			row := Record{Call: e.Call}
			if data := calls.Get(key); data != nil {
				if err := json.Unmarshal(data, &row); err != nil {
					return err
				}
				if row.From != e.From || row.To != e.To || row.Third != e.Third || row.LinkedID != e.LinkedID {
					return invalidEvent
				}
			}
			row.add(e.Change)
			data, err := json.Marshal(row)
			if err != nil {
				return err
			}
			if err = calls.Put(key, data); err != nil {
				return err
			}
			if err = ids.Put(id, key); err != nil {
				return err
			}
		}
		return nil
	})
}

// Only the PBX sets Own and Since, based on the authenticated session.
type Filter struct {
	Own       string    `json:"own,omitempty"`
	Since     time.Time `json:"since,omitzero"`
	Number    string    `json:"number,omitempty"`
	Direction string    `json:"direction,omitempty"`
	Result    string    `json:"result,omitempty"`
	Before    string    `json:"before,omitempty"`
	Until     time.Time `json:"until,omitzero"`
}
type Page struct {
	Rows []Record `json:"rows"`
	Next string   `json:"next,omitempty"`
}

func (q Filter) Valid() bool {
	return (q.Own == "" || number.MatchString(q.Own)) && (q.Number == "" || number.MatchString(q.Number)) &&
		(q.Before == "" || cursorPattern.MatchString(q.Before)) &&
		slices.Contains([]string{"", "internal", "incoming", "outgoing"}, q.Direction) &&
		(q.Direction == "" || q.Direction == "internal" || q.Number != "" || q.Own != "") &&
		slices.Contains([]string{"", "answered", "busy", "declined", "no_answer", "cancelled", "unavailable", "failed", "missed"}, q.Result)
}

func (q Filter) Matches(r *Record) bool {
	if r.Ended.IsZero() || r.Started.Before(q.Since) || (!q.Until.IsZero() && !r.Started.Before(q.Until)) {
		return false
	}
	if q.Own != "" && r.From != q.Own && r.To != q.Own && r.Third != q.Own {
		return false
	}
	if q.Number != "" && r.From != q.Number && r.To != q.Number && r.Third != q.Number {
		return false
	}
	perspective := q.Own
	if perspective == "" {
		perspective = q.Number
	}
	r.Direction = "internal"
	if perspective == r.From {
		r.Direction = "outgoing"
	} else if perspective == r.To || perspective != "" && perspective == r.Third {
		r.Direction = "incoming"
	}
	if q.Direction != "" && q.Direction != "internal" && q.Direction != r.Direction {
		return false
	}
	r.Missed = r.Missed && r.Direction != "outgoing"
	return q.Result == "" || q.Result == r.Result || (q.Result == "missed" && r.Missed)
}

func history(ctx context.Context, db *bolt.DB, q Filter) (Page, error) {
	page := Page{Rows: []Record{}}
	err := db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(records).Cursor()
		k, v := c.Last()
		if q.Before != "" {
			if key, _ := c.Seek([]byte(q.Before)); key != nil {
				k, v = c.Prev()
			} else {
				k, v = c.Last()
			}
		}
		for ; k != nil; k, v = c.Prev() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var row Record
			if err := json.Unmarshal(v, &row); err != nil {
				return err
			}
			if row.Started.Before(q.Since) {
				break
			}
			if !q.Matches(&row) {
				continue
			}
			if len(page.Rows) == 50 {
				page.Next = page.Rows[49].key()
				break
			}
			page.Rows = append(page.Rows, row)
		}
		return nil
	})
	return page, err
}
