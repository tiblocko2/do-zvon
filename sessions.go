package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"net/http"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/time/rate"
)

type portalSession struct {
	user    *storedUser
	expires time.Time
}
type userKey struct{}

func currentUser(r *http.Request) *storedUser {
	return r.Context().Value(userKey{}).(*storedUser)
}

func bearer(r *http.Request) string {
	key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return key
}

func (c *control) loginHandler() http.HandlerFunc {
	// Bound the amount of password hashing on the PBX, including unknown logins.
	limiter := rate.NewLimiter(3, 12)
	dummy, _ := bcrypt.GenerateFromPassword([]byte(rand.Text()), bcrypt.DefaultCost)
	return func(w http.ResponseWriter, r *http.Request) {
		if !limiter.Allow() {
			w.WriteHeader(429)
			return
		}
		var in struct{ Login, Password string }
		if !readJSON(w, r, &in) {
			return
		}
		login := strings.ToLower(strings.TrimSpace(in.Login))
		c.mu.RLock()
		u := c.Access.Users[login]
		c.mu.RUnlock()
		hash := dummy
		if u != nil {
			hash = []byte(u.Hash)
		}
		err := bcrypt.CompareHashAndPassword(hash, []byte(in.Password))
		c.mu.Lock()
		if err != nil || len(in.Password) > 72 || u == nil || u.Disabled || c.Access.Users[login] != u {
			c.mu.Unlock()
			w.WriteHeader(401)
			return
		}
		now := time.Now()
		if c.sessions == nil {
			c.sessions = map[string]portalSession{}
		}
		var oldest string
		count := 0
		for key, s := range c.sessions {
			if !s.expires.After(now) {
				delete(c.sessions, key)
				continue
			}
			if s.user == u {
				count++
				if oldest == "" || s.expires.Before(c.sessions[oldest].expires) {
					oldest = key
				}
			}
		}
		if count >= 8 {
			delete(c.sessions, oldest)
		}
		key := rand.Text() + rand.Text()
		c.sessions[key] = portalSession{u, now.Add(8 * time.Hour)}
		c.mu.Unlock()
		respondJSON(w, map[string]string{"token": key})
	}
}

func (c *control) principal(admin, key string) *storedUser {
	var u *storedUser
	if admin != "" && subtle.ConstantTimeCompare([]byte(key), []byte(admin)) == 1 {
		u = &storedUser{portalUser: portalUser{Name: "Администратор узла", policy: fullAccess}}
	} else {
		c.mu.RLock()
		s, ok := c.sessions[key]
		if ok && s.expires.After(time.Now()) && !s.user.Disabled && c.Access.Users[s.user.Login] == s.user {
			u = s.user
		}
		c.mu.RUnlock()
	}
	return u
}

func (c *control) protected(admin string, api http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := c.principal(admin, bearer(r))
		if u == nil {
			w.WriteHeader(401)
			return
		}
		api.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, u)))
	}
}

func requireRight(right string, fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !currentUser(r).allows(right) {
			w.WriteHeader(403)
			return
		}
		fn(w, r)
	}
}

func (c *control) sessionInfo(w http.ResponseWriter, r *http.Request) {
	u := currentUser(r)
	data := map[string]any{
		"user": u.portalUser, "domain": c.domain(),
		"capabilities": map[string]bool{"recording": c.records != nil, "register": c.registrationEnabled(), "event_logger": c.events != nil},
	}
	if u.allows(numbers) {
		data["accounts_limit"] = c.accountLimit()
		data["subscription"] = c.allocation
	}
	respondJSON(w, data)
}

func (c *control) logout(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	delete(c.sessions, bearer(r))
	c.mu.Unlock()
	w.WriteHeader(204)
}
