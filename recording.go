package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/tiblocko2/do-zvon/internal/recorder"
)

type recordClient struct {
	base, token string
	client      *http.Client
	failures    atomic.Uint64
	mu          sync.Mutex
	stopping    chan struct{}
	wg          sync.WaitGroup
}

func newRecordClient(base, token string) (*recordClient, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") || u.RawQuery != "" || u.Fragment != "" || len(token) < 32 {
		return nil, errors.New("specify Recorder HTTP(S) URL and DO_ZVON_RECORDER_TOKEN of at least 32 characters")
	}
	return &recordClient{base: strings.TrimRight(base, "/"), token: token, stopping: make(chan struct{}), client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}
func (s *recordClient) errors() uint64 {
	if s == nil {
		return 0
	}
	return s.failures.Load()
}
func (s *recordClient) stop() {
	s.mu.Lock()
	close(s.stopping)
	s.mu.Unlock()
	s.wg.Wait()
}

type recording struct {
	start  recorder.Start
	frames chan []byte
	drops  atomic.Uint64
}

func (s *recordClient) start(from, to string) *recording {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.stopping:
		return nil
	default:
	}
	r := &recording{start: recorder.Start{From: from, To: to, Started: time.Now()}, frames: make(chan []byte, 256)}
	s.wg.Go(func() {
		if err := s.stream(r); err != nil {
			s.failures.Add(1)
			log.Printf("Recorder: %v", err)
		}
	})
	return r
}

// Never block the relay on network or disk. Copy before reusing the RTP buffer.
func (r *recording) push(channel int, packet []byte) {
	if len(r.frames) == cap(r.frames) {
		r.drops.Add(1)
		return
	}
	frame := make([]byte, 9+len(packet))
	frame[0] = byte(channel)
	binary.BigEndian.PutUint64(frame[1:], uint64(time.Since(r.start.Started)))
	copy(frame[9:], packet)
	select {
	case r.frames <- frame:
	default:
		r.drops.Add(1)
	}
}

func (s *recordClient) stream(r *recording) error {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, s.base+"/stream", &websocket.DialOptions{HTTPClient: s.client, HTTPHeader: http.Header{"Authorization": {"Bearer " + s.token}}})
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	if err = wsjson.Write(ctx, conn, r.start); err != nil {
		return err
	}
	for {
		var frame []byte
		var ok bool
		select {
		case frame, ok = <-r.frames:
		case <-s.stopping:
			select {
			case frame, ok = <-r.frames:
			default:
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if !ok {
			defer cancel()
			if err = wsjson.Write(ctx, conn, recorder.End{Elapsed: time.Since(r.start.Started), Dropped: r.drops.Load()}); err != nil {
				return err
			}
			var id string
			return wsjson.Read(ctx, conn, &id)
		}
		err = conn.Write(ctx, websocket.MessageBinary, frame)
		cancel()
		if err != nil {
			return err
		}
	}
}

func (s *recordClient) proxy(w http.ResponseWriter, r *http.Request) {
	if s == nil {
		if r.PathValue("id") != "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, "[]")
		return
	}
	path := "/recordings"
	timeout := 3 * time.Second
	if id := r.PathValue("id"); id != "" {
		if strings.ContainsAny(id, "./\\") {
			http.NotFound(w, r)
			return
		}
		path += "/" + url.PathEscape(id)
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", s.base+path, nil)
	if err != nil {
		w.WriteHeader(502)
		return
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	res, err := s.client.Do(req)
	if err != nil {
		w.WriteHeader(502)
		return
	}
	defer res.Body.Close()
	if res.StatusCode == 404 {
		http.NotFound(w, r)
		return
	}
	if res.StatusCode != 200 {
		w.WriteHeader(502)
		return
	}
	if path == "/recordings" {
		w.Header().Set("Content-Type", "application/json")
	} else {
		w.Header().Set("Content-Type", "audio/wav")
	}
	_, _ = io.Copy(w, res.Body)
}
