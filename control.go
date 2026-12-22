package main

import (
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed web/*
var assets embed.FS

type control struct {
	mu          sync.RWMutex
	allocation  *allocation
	records     *recordClient
	events      *eventClient
	gateway     *gateway
	switchboard *callSwitch
	phones      sync.Map // gateway SIP source -> authenticated webPhone
	pickup      map[string]bool
	CompanyID   string            `json:"company_id,omitempty"`
	BranchID    string            `json:"branch_id,omitempty"`
	Domain      string            `json:"domain"`
	Realm       string            `json:"realm,omitempty"`
	Accounts    map[string]string `json:"accounts,omitempty"`
	Access      accessConfig      `json:"access,omitzero"`
	sessions    map[string]portalSession
	live        map[string]binding
	challenges  map[string]challenge
	path        string
	requests    atomic.Uint64
	rejected    atomic.Uint64
}

var domainPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$`)

func (c *control) domain() string { c.mu.RLock(); defer c.mu.RUnlock(); return c.Domain }
func (c *control) save(domain string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if domain == c.Domain {
		return nil
	}
	if err := c.persist(domain, c.Realm, c.Accounts, c.Access); err != nil {
		return err
	}
	c.Domain = domain
	c.live = nil
	c.challenges = nil
	return nil
}
func (c *control) persist(domain, realm string, accounts map[string]string, access accessConfig) error {
	data, err := json.Marshal(&control{
		CompanyID: c.CompanyID, BranchID: c.BranchID,
		Domain: domain, Realm: realm, Accounts: accounts, Access: access,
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
	mux.HandleFunc("GET /live/socket", c.liveSocket(token))
	api := http.NewServeMux()
	mux.HandleFunc("POST /api/login", c.loginHandler())
	api.HandleFunc("GET /api/session", c.sessionInfo)
	api.HandleFunc("DELETE /api/session", c.logout)
	api.HandleFunc("GET /api/users", requireRight(manageAccess, c.listAccess))
	api.HandleFunc("POST /api/users", requireRight(manageAccess, c.writeUser))
	api.HandleFunc("PUT /api/users/{login}", requireRight(manageAccess, c.writeUser))
	api.HandleFunc("DELETE /api/users/{login}", requireRight(manageAccess, c.writeUser))
	api.HandleFunc("POST /api/templates", requireRight(manageAccess, c.writeTemplate))
	api.HandleFunc("DELETE /api/templates/{id}", requireRight(manageAccess, c.writeTemplate))
	api.HandleFunc("GET /api/accounts", requireRight(numbers, c.listAccounts))
	api.HandleFunc("POST /api/accounts", requireRight(createNumber, c.writeAccount))
	api.HandleFunc("PUT /api/accounts/{number}", requireRight(changePassword, c.writeAccount))
	api.HandleFunc("DELETE /api/accounts/{number}", requireRight(deleteNumber, c.writeAccount))
	api.HandleFunc("GET /api/recordings", requireRight(recordings, c.records.serve))
	api.HandleFunc("GET /api/history", requireRight(viewHistory, c.history))
	api.HandleFunc("GET /api/live", requireRight(viewLive, c.liveList))
	api.HandleFunc("POST /api/live/{id}", requireRight(viewLive, c.liveAction))
	api.HandleFunc("GET /api/recordings/{id}", requireRight(recordings, c.records.serve))
	static, _ := fs.Sub(assets, "web")
	mux.Handle("/", http.FileServer(http.FS(static)))
	api.HandleFunc("/api/status", requireRight(overview, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(405)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		c.mu.RLock()
		domain, used := c.Domain, len(c.Accounts)
		registered := 0
		now := time.Now()
		for _, b := range c.live {
			if b.until.After(now) {
				registered++
			}
		}
		c.mu.RUnlock()
		u := currentUser(r)
		last := c.records.lastError()
		if !u.allows(recordings) || u.Scope != "branch" {
			last = nil
		}
		json.NewEncoder(w).Encode(map[string]any{
			"registered": registered,
			"name":       "do-zvon", "domain": domain, "sip_address": sipAddress,
			"requests": c.requests.Load(), "rejected": c.rejected.Load(),
			"subscription": c.allocation, "accounts_used": used, "accounts_limit": c.accountLimit(),
			"recording_errors":     c.records.errors(),
			"last_recording_error": last,
			"outbox":               c.events.status(),
			"capabilities": map[string]bool{
				"options": true, "register": c.registrationEnabled(), "calls": c.callsEnabled(),
				"recording": c.records != nil, "event_logger": c.events != nil,
			},
		})
	}))
	api.HandleFunc("/api/config", requireRight(settings, func(w http.ResponseWriter, r *http.Request) {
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
	}))
	mux.Handle("/api/", c.protected(token, api))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Permissions-Policy", "microphone=(self), camera=(), clipboard-read=()")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; media-src 'self' blob:; frame-ancestors 'none'")
		w.Header().Set("Cache-Control", "no-store")
		mux.ServeHTTP(w, r)
	})
}
