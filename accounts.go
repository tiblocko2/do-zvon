package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"time"
)

var numberPattern = regexp.MustCompile(`^[0-9]{2,12}$`)
var passwordPattern = regexp.MustCompile(`^[!-~]{12,128}$`)

type accountStatus struct {
	Number  string     `json:"number"`
	Expires *time.Time `json:"expires,omitempty"`
}

func (c *control) listAccounts(w http.ResponseWriter, r *http.Request) {
	c.mu.RLock()
	now := time.Now()
	rows := make([]accountStatus, 0, len(c.Accounts))
	for _, n := range slices.Sorted(maps.Keys(c.Accounts)) {
		row := accountStatus{Number: n}
		if b := c.live[n]; b.until.After(now) {
			row.Expires = &b.until
		}
		rows = append(rows, row)
	}
	c.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rows)
}

func (c *control) writeAccount(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Number   string `json:"number"`
		Password string `json:"password"`
	}
	n := r.PathValue("number")
	if r.Method != "DELETE" {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		dec.DisallowUnknownFields()
		if dec.Decode(&in) != nil || !passwordPattern.MatchString(in.Password) {
			w.WriteHeader(400)
			return
		}
		if r.Method == "POST" {
			n = in.Number
		} else if in.Number != "" && in.Number != n {
			w.WriteHeader(400)
			return
		}
	}
	if !numberPattern.MatchString(n) {
		w.WriteHeader(400)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, exists := c.Accounts[n]
	if r.Method == "POST" {
		if !c.registrationEnabled() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if exists {
			w.WriteHeader(409)
			return
		}
		if len(c.Accounts) >= c.accountLimit() {
			w.WriteHeader(422)
			return
		}
	} else if !exists {
		w.WriteHeader(404)
		return
	}
	next := maps.Clone(c.Accounts)
	if next == nil {
		next = make(map[string]string)
	}
	// Keep a branch-specific Digest realm stable across domain changes.
	realm := c.Realm
	if realm == "" {
		realm = rand.Text()
	}
	if r.Method == "DELETE" {
		delete(next, n)
	} else {
		next[n] = fmt.Sprintf("%x", sha256.Sum256([]byte(n+":"+realm+":"+in.Password)))
	}
	access := c.Access
	if r.Method == "DELETE" {
		access = access.unlink(n)
	}
	if err := c.persist(c.Domain, realm, next, access); err != nil {
		w.WriteHeader(500)
		return
	}
	c.Accounts, c.Realm = next, realm
	c.publishAccess(access)
	delete(c.live, n)
	delete(c.challenges, "REGISTER:"+n)
	delete(c.challenges, "INVITE:"+n)
	w.WriteHeader(204)
}
