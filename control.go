package main

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
)

//go:embed web/*
var assets embed.FS

type control struct {
	mu         sync.RWMutex
	allocation *allocation
	records    *recordClient
	gateway    *gateway
	CompanyID  string            `json:"company_id,omitempty"`
	BranchID   string            `json:"branch_id,omitempty"`
	Domain     string            `json:"domain"`
	Realm      string            `json:"realm,omitempty"`
	Accounts   map[string]string `json:"accounts,omitempty"`
	live       map[string]binding
	challenges map[string]challenge
	path       string
	requests   atomic.Uint64
	rejected   atomic.Uint64
}

var domainPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$`)

func (c *control) domain() string { c.mu.RLock(); defer c.mu.RUnlock(); return c.Domain }
func (c *control) save(domain string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if domain == c.Domain {
		return nil
	}
	if err := c.persist(domain, c.Realm, c.Accounts); err != nil {
		return err
	}
	c.Domain = domain
	c.live = nil
	c.challenges = nil
	return nil
}
func (c *control) persist(domain, realm string, accounts map[string]string) error {
	data, err := json.Marshal(&control{
		CompanyID: c.CompanyID, BranchID: c.BranchID,
		Domain: domain, Realm: realm, Accounts: accounts,
	})
	if err != nil {
		return err
	}
	if err = os.WriteFile(c.path+".tmp", data, 0600); err != nil {
		return err
	}
	if err = os.Rename(c.path+".tmp", c.path); err != nil {
		return err
	}

	return nil
}
func (c *control) handler(token, sipAddress string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /phone/socket", c.phoneSocket)
	api := http.NewServeMux()
	api.HandleFunc("GET /api/accounts", c.listAccounts)
	api.HandleFunc("POST /api/accounts", c.writeAccount)
	api.HandleFunc("PUT /api/accounts/{number}", c.writeAccount)
	api.HandleFunc("DELETE /api/accounts/{number}", c.writeAccount)
	api.HandleFunc("GET /api/recordings", c.records.proxy)
	api.HandleFunc("GET /api/recordings/{id}", c.records.proxy)
	static, _ := fs.Sub(assets, "web")
	mux.Handle("/", http.FileServer(http.FS(static)))
	api.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(405)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		c.mu.RLock()
		domain, used := c.Domain, len(c.Accounts)
		c.mu.RUnlock()
		json.NewEncoder(w).Encode(map[string]any{
			"name": "do-zvon", "domain": domain, "sip_address": sipAddress,
			"requests": c.requests.Load(), "rejected": c.rejected.Load(),
			"subscription": c.allocation, "accounts_used": used, "accounts_limit": c.accountLimit(),
			"recording_errors":     c.records.errors(),
			"last_recording_error": c.records.lastError(),
			"capabilities": map[string]bool{
				"options": true, "register": c.registrationEnabled(), "calls": c.callsEnabled(),
				"recording": c.records != nil, "event_logger": false,
			},
		})
	})
	api.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			w.WriteHeader(405)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			http.Error(w, "JSON required", 415)
			return
		}
		var input struct {
			Domain string `json:"domain"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&input); err != nil {
			http.Error(w, "Invalid JSON", 400)
			return
		}
		input.Domain = strings.ToLower(strings.TrimSpace(input.Domain))
		if len(input.Domain) > 253 || !domainPattern.MatchString(input.Domain) {
			http.Error(w, "Invalid SIP domain", 400)
			return
		}
		if err := c.save(input.Domain); err != nil {
			http.Error(w, "Cannot persist configuration", 500)
			return
		}
		w.WriteHeader(204)
	})
	mux.Handle("/api/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "Unauthorized", 401)
			return
		}
		api.ServeHTTP(w, r)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Permissions-Policy", "microphone=(self), camera=(), clipboard-read=()")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; media-src 'self' blob:; frame-ancestors 'none'")
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}
