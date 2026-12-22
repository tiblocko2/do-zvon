package main

import (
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

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/tiblocko2/do-zvon/internal/recorder"
)

type recordClient struct {
	base, token string
	client      *http.Client
	failures    atomic.Uint64
	lastFailure atomic.Pointer[recorder.Start]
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

func (s *recordClient) lastError() *recorder.Start {
	if s == nil {
		return nil
	}
	return s.lastFailure.Load()
}

func (s *recordClient) stop() {
	s.mu.Lock()
	close(s.stopping)
	s.mu.Unlock()
	s.wg.Wait()
}

type recording struct {
	failed  atomic.Bool
	start   recorder.Start
	frames  chan []byte
	drops   atomic.Uint64
	elapsed atomic.Int64
	id      string
}

func (s *recordClient) start(from, to string) *recording {
	return s.startTracked(from, to, "", nil)
}

func (s *recordClient) startTracked(from, to, third string, trace *callTrace) *recording {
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
	r := &recording{start: recorder.Start{From: from, To: to, Third: third, Started: time.Now()}, frames: make(chan []byte, 256)}
	trace.emit("recording", "")
	s.wg.Go(func() {
		if err := s.stream(r); err != nil {
			r.failed.Store(true)
			trace.emit("recording_failed", "")
			s.lastFailure.Store(&r.start)
			s.failures.Add(1)
			log.Printf("Recorder: %v", err)
		} else {
			trace.emit("saved", r.id)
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

func (r *recording) finish() {
	r.elapsed.Store(int64(time.Since(r.start.Started)))
	close(r.frames)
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
			elapsed := time.Duration(r.elapsed.Load())
			if elapsed == 0 {
				elapsed = time.Since(r.start.Started)
			}
			if err = wsjson.Write(ctx, conn, recorder.End{Elapsed: elapsed, Dropped: r.drops.Load()}); err != nil {
				return err
			}
			if err := wsjson.Read(ctx, conn, &r.id); err != nil {
				return err
			}
			if !recorder.ValidID(r.id) {
				return errors.New("invalid Recorder acknowledgement")
			}
			return nil
		}
		err = conn.Write(ctx, websocket.MessageBinary, frame)
		cancel()
		if err != nil {
			return err
		}
	}
}

func (s *recordClient) serve(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	id := r.PathValue("id")
	if id != "" {
		action := listen
		if r.URL.Query().Has("download") {
			action = download
		}
		if !u.allows(action) {
			w.WriteHeader(403)
			return
		}
	}
	// Recorder holds a branch archive. A personal session may only open an
	// item from the same filtered list, even when the caller knows its ID.
	if u.Scope != "branch" || id == "" {
		rows, err := s.recent(r.Context())
		if err != nil {
			w.WriteHeader(502)
			return
		}
		visible := make([]recorder.Info, 0, len(rows))
		allowed := false
		for _, row := range rows {
			if u.Scope == "branch" || (u.Scope == "own" && u.Number != "" && !u.LinkedAt.IsZero() &&
				!row.Started.Before(u.LinkedAt) && (row.From == u.Number || row.To == u.Number || row.Third == u.Number)) {
				visible = append(visible, row)
				if row.ID == id {
					allowed = true
				}
			}
		}
		if id == "" {
			respondJSON(w, visible)
			return
		}
		if !allowed {
			http.NotFound(w, r)
			return
		}
	}
	if r.URL.Query().Has("download") {
		w.Header().Set("Content-Disposition", "attachment; filename=recording.wav")
	}
	s.proxy(w, r)
}

func (s *recordClient) get(ctx context.Context, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", s.base+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	return s.client.Do(req)
}

func (s *recordClient) recent(ctx context.Context) ([]recorder.Info, error) {
	if s == nil {
		return []recorder.Info{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	res, err := s.get(ctx, "/recordings")
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil, errors.New("cannot list recordings")
	}
	var rows []recorder.Info
	err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&rows)
	return rows, err
}

func (s *recordClient) proxy(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s == nil || id == "" || strings.ContainsAny(id, "./\\") {
		http.NotFound(w, r)
		return
	}
	const timeout = 2 * time.Minute
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout))
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	res, err := s.get(ctx, "/recordings/"+url.PathEscape(id))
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
	w.Header().Set("Content-Type", "audio/wav")
	_, _ = io.Copy(w, res.Body)
}
