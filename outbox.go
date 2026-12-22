package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tiblocko2/do-zvon/internal/events"
	bolt "go.etcd.io/bbolt"
)

var pendingBucket = []byte("outbox")

type eventClient struct {
	base, token, scope string
	http               *http.Client
	db                 *bolt.DB
	limit              int64
	pending, dropped   atomic.Int64
	online             atomic.Bool
	mu                 sync.RWMutex
	stopped            bool
	input              chan events.Event
	wake               chan struct{}
	cancel             context.CancelFunc
	wg                 sync.WaitGroup
}

func newEventClient(base, token, scope, path string, limit int64) (*eventClient, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || u.RawQuery != "" || u.Fragment != "" || len(token) < 32 || limit < 1 {
		return nil, errors.New("specify Event Logger HTTP(S) URL, DO_ZVON_EVENT_TOKEN of at least 32 characters and a positive outbox limit")
	}
	db, err := events.Open(path, scope, pendingBucket)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &eventClient{base: strings.TrimRight(base, "/"), token: token, scope: scope, db: db, limit: limit,
		http:  &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		input: make(chan events.Event, 1024), wake: make(chan struct{}, 1), cancel: cancel}
	err = db.View(func(tx *bolt.Tx) error { c.pending.Store(int64(tx.Bucket(pendingBucket).Stats().KeyN)); return nil })
	if err != nil {
		cancel()
		db.Close()
		return nil, err
	}
	c.wg.Go(func() { c.persist(c.input) })
	c.wg.Go(func() { c.deliver(ctx) })
	return c, nil
}

func (c *eventClient) close() {
	c.mu.Lock()
	c.stopped = true
	close(c.input)
	c.mu.Unlock()
	c.cancel()
	c.wg.Wait()
	c.http.CloseIdleConnections()
	if err := c.db.Close(); err != nil {
		log.Print(err)
	}
}

func (c *eventClient) lost(n int64) {
	c.pending.Add(-n)
	count := c.dropped.Add(n)
	if count == n || count/1000 != (count-n)/1000 {
		log.Printf("Event Logger outbox: %d events lost", count)
	}
}

// Never wait for disk, a network acknowledgement or free queue space in SIP.
func (c *eventClient) enqueue(e events.Event) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.stopped {
		return
	}
	// Invalid data must not poison the head of the persistent queue.
	if c.pending.Add(1) <= c.limit && e.Valid() {
		select {
		case c.input <- e:
			return
		default:
		}
	}
	c.lost(1)
}

func (c *eventClient) persist(input <-chan events.Event) {
	for first := range input {
		batch := []events.Event{first}
		for len(batch) < events.BatchSize && len(input) > 0 {
			batch = append(batch, <-input)
		}
		err := c.db.Update(func(tx *bolt.Tx) error {
			b := tx.Bucket(pendingBucket)
			for _, e := range batch {
				n, err := b.NextSequence()
				if err != nil {
					return err
				}
				data, err := json.Marshal(e)
				if err != nil {
					return err
				}
				if err = b.Put(binary.BigEndian.AppendUint64(nil, n), data); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			log.Printf("outbox write: %v", err)
			c.lost(int64(len(batch)))
			continue
		}
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
}

func (c *eventClient) request(ctx context.Context, path string, body, reply any) error {
	method := "GET"
	var data []byte
	if body != nil {
		method = "POST"
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-Branch", c.scope)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if reply != nil && res.StatusCode == 200 {
		return json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(reply)
	}
	if reply == nil && res.StatusCode == 204 {
		return nil
	}
	return errors.New(res.Status)
}

// No transaction stays open across HTTP. Only this goroutine deletes rows,
// and only after the Logger has committed the whole batch.
func (c *eventClient) sendBatch(ctx context.Context) (int, error) {
	var batch []json.RawMessage
	var keys [][]byte
	err := c.db.View(func(tx *bolt.Tx) error {
		cur := tx.Bucket(pendingBucket).Cursor()
		for k, v := cur.First(); k != nil && len(batch) < events.BatchSize; k, v = cur.Next() {
			batch = append(batch, bytes.Clone(v))
			keys = append(keys, bytes.Clone(k))
		}
		return nil
	})
	if err != nil || len(batch) == 0 {
		return 0, err
	}
	if err = c.request(ctx, "/events", batch, nil); err != nil {
		return 0, err
	}
	err = c.db.Update(func(tx *bolt.Tx) error {
		for _, k := range keys {
			if err := tx.Bucket(pendingBucket).Delete(k); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		c.pending.Add(-int64(len(batch)))
	}
	return len(batch), err
}

func (c *eventClient) deliver(ctx context.Context) {
	retry := time.Second
	for ctx.Err() == nil {
		n, err := c.sendBatch(ctx)
		if err == nil && n == 0 {
			err = c.request(ctx, "/health", nil, nil)
		}
		c.online.Store(err == nil)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(retry):
			}
			retry = min(30*time.Second, retry*2)
			continue
		}
		retry = time.Second
		if n == events.BatchSize {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
		case <-time.After(15 * time.Second):
		}
	}
}
