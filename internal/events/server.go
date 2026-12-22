package events

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	bolt "go.etcd.io/bbolt"
)

const BatchSize = 64

type Server struct {
	db *bolt.DB
	http.Handler
}

func (s *Server) Close() error { return s.db.Close() }

func New(path, scope, token string) (*Server, error) {
	if len(token) < 32 {
		return nil, errors.New("set DO_ZVON_EVENT_TOKEN to at least 32 characters")
	}
	db, err := Open(path, scope, records, seen)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /events", func(w http.ResponseWriter, r *http.Request) {
		var batch []Event
		if !decode(w, r, &batch) || len(batch) == 0 || len(batch) > BatchSize {
			w.WriteHeader(400)
			return
		}
		for _, e := range batch {
			if !e.Valid() {
				w.WriteHeader(400)
				return
			}
		}
		if err := appendBatch(db, batch); err != nil {
			if errors.Is(err, invalidEvent) {
				w.WriteHeader(409)
			} else {
				w.WriteHeader(500)
			}
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /history", func(w http.ResponseWriter, r *http.Request) {
		var q Filter
		if !decode(w, r, &q) || !q.Valid() {
			w.WriteHeader(400)
			return
		}
		page, err := history(r.Context(), db, q)
		if err != nil {
			w.WriteHeader(500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(page)
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte("Bearer "+token), []byte(r.Header.Get("Authorization"))) != 1 || r.Header.Get("X-Branch") != scope {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
	return &Server{db, handler}, nil
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	d.DisallowUnknownFields()
	return d.Decode(dst) == nil && d.Decode(new(any)) == io.EOF
}
