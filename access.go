package main

import (
	"crypto/rand"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	overview       = "overview.view"
	numbers        = "accounts.view"
	createNumber   = "accounts.create"
	changePassword = "accounts.password"
	deleteNumber   = "accounts.delete"
	settings       = "settings.manage"
	viewHistory    = "history.view"
	viewLive       = "live.view"
	moveLive       = "live.transfer"
	endLive        = "live.hangup"
	hearLive       = "live.listen"
	coachLive      = "live.whisper"
	joinLive       = "live.barge"
	recordings     = "recordings.view"
	listen         = "recordings.play"
	download       = "recordings.download"
	manageAccess   = "users.manage"
)

type policy struct {
	Rights []string `json:"rights"`
	Scope  string   `json:"scope"`
}

func (p policy) allows(right string) bool {
	return slices.Contains(p.Rights, right)
}

var fullAccess = policy{[]string{overview, numbers, createNumber, changePassword, deleteNumber, settings, recordings, listen, download, manageAccess, viewHistory, viewLive, moveLive, endLive, hearLive, coachLive, joinLive}, "branch"}

func (p policy) valid() bool {
	if p.Rights == nil || (p.Scope != "branch" && p.Scope != "own") {
		return false
	}
	seen := map[string]bool{}
	for _, right := range p.Rights {
		if seen[right] || !fullAccess.allows(right) {
			return false
		}
		seen[right] = true
	}
	if (seen[listen] || seen[download]) && !seen[recordings] {
		return false
	}
	if (seen[moveLive] || seen[endLive] || seen[hearLive] || seen[coachLive] || seen[joinLive]) && (!seen[viewLive] || p.Scope != "branch") {
		return false
	}
	if (seen[createNumber] || seen[changePassword] || seen[deleteNumber]) && !seen[numbers] {
		return false
	}
	// A user administrator can reset anyone else's password. Never delegate
	// that power to an otherwise restricted account.
	// Existing owners retain their previous rights without gaining history
	// on an unrelated password change or when a custom template is reused.
	if seen[manageAccess] {
		if p.Scope != "branch" {
			return false
		}
		for _, right := range fullAccess.Rights {
			if right != viewHistory && !strings.HasPrefix(right, "live.") && !seen[right] {
				return false
			}
		}
	}
	return true
}

type roleTemplate struct {
	ID   string `json:"id,omitempty"` // Only custom templates have IDs.
	Name string `json:"name"`
	policy
}

var standardTemplates = []roleTemplate{
	{Name: "Владелец компании", policy: fullAccess},
	{Name: "Администратор АТС", policy: policy{[]string{overview, numbers, createNumber, changePassword, deleteNumber, settings}, "own"}},
	{Name: "Руководитель филиала", policy: policy{[]string{overview, numbers, viewHistory, viewLive, recordings, listen}, "branch"}},
	{Name: "Руководитель отдела", policy: policy{[]string{viewHistory, recordings, listen}, "own"}},
	{Name: "Супервизор", policy: policy{[]string{numbers, viewHistory, viewLive, recordings, listen}, "own"}},
	{Name: "Контроль качества", policy: policy{[]string{viewHistory, recordings, listen}, "branch"}},
	{Name: "Оператор", policy: policy{[]string{viewHistory, viewLive, recordings, listen}, "own"}},
	{Name: "Сотрудник", policy: policy{[]string{viewHistory, recordings}, "own"}},
	{Name: "Аналитик", policy: policy{[]string{overview, viewHistory, recordings}, "branch"}},
	{Name: "Техническая поддержка", policy: policy{[]string{overview, numbers}, "own"}},
}

type portalUser struct {
	Login    string `json:"login"`
	Name     string `json:"name"`
	Number   string `json:"number,omitempty"`
	Disabled bool   `json:"disabled"`
	Template string `json:"template,omitempty"`
	policy
}

// Published users are immutable. Only portalUser is sent to the browser.
type storedUser struct {
	portalUser
	Hash     string    `json:"hash"`
	LinkedAt time.Time `json:"linked_at,omitzero"`
}

type accessConfig struct {
	Users     map[string]*storedUser `json:"users,omitempty"`
	Templates []roleTemplate         `json:"templates,omitempty"`
}

var loginPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{1,47}$`)

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		http.Error(w, "Некорректные данные", 400)
		return false
	}
	return true
}

func respondJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (c *control) listAccess(w http.ResponseWriter, r *http.Request) {
	c.mu.RLock()
	users := make([]portalUser, 0, len(c.Access.Users))
	for _, key := range slices.Sorted(maps.Keys(c.Access.Users)) {
		users = append(users, c.Access.Users[key].portalUser)
	}
	templates := slices.Concat(standardTemplates, c.Access.Templates)
	c.mu.RUnlock()
	respondJSON(w, map[string]any{"users": users, "templates": templates})
}

func (c *control) writeTemplate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
		policy
	}
	if r.Method == "POST" {
		if !readJSON(w, r, &in) {
			return
		}
		in.Name = strings.TrimSpace(in.Name)
		if !validName(in.Name) || !in.valid() {
			http.Error(w, "Проверьте название и права шаблона", 400)
			return
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	next := c.Access
	if r.Method == "DELETE" {
		i := slices.IndexFunc(next.Templates, func(t roleTemplate) bool { return t.ID == r.PathValue("id") })
		if i < 0 {
			w.WriteHeader(404)
			return
		}
		next.Templates = slices.Delete(slices.Clone(next.Templates), i, i+1)
	} else {
		for _, t := range slices.Concat(standardTemplates, next.Templates) {
			if strings.EqualFold(t.Name, in.Name) {
				http.Error(w, "Шаблон с таким названием уже есть", 409)
				return
			}
		}
		next.Templates = append(slices.Clone(next.Templates), roleTemplate{rand.Text(), in.Name, in.policy})
	}
	c.saveAccess(w, next)
}

func (c *control) writeUser(w http.ResponseWriter, r *http.Request) {
	var in struct {
		portalUser
		Password string `json:"password"`
	}
	login := r.PathValue("login")
	var hash []byte
	if r.Method != "DELETE" {
		if !readJSON(w, r, &in) {
			return
		}
		in.Login = strings.ToLower(strings.TrimSpace(in.Login))
		in.Name = strings.TrimSpace(in.Name)
		if r.Method == "POST" {
			login = in.Login
		}
		if login != in.Login || !loginPattern.MatchString(login) || !validName(in.Name) || !in.valid() {
			http.Error(w, "Проверьте логин, имя и сочетание прав", 400)
			return
		}
		if in.Password != "" || r.Method == "POST" {
			if len([]rune(in.Password)) < 12 || len(in.Password) > 72 {
				http.Error(w, "Пароль должен содержать от 12 символов и до 72 байт", 400)
				return
			}
			var err error
			hash, err = bcrypt.GenerateFromPassword([]byte(in.Password), bcrypt.DefaultCost)
			if err != nil {
				w.WriteHeader(500)
				return
			}
		}
	}
	actor := currentUser(r)
	if actor.Login == login {
		http.Error(w, "Нельзя изменить свой доступ в текущей сессии", 403)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// The administrator may have been blocked while bcrypt was running.
	if actor.Login != "" && c.sessions[bearer(r)].user != actor {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	old := c.Access.Users[login]
	if r.Method == "POST" && old != nil {
		http.Error(w, "Логин уже занят", 409)
		return
	}
	if r.Method != "POST" && old == nil {
		http.Error(w, "Пользователь не найден", 404)
		return
	}
	next := c.Access
	next.Users = maps.Clone(next.Users)
	if next.Users == nil {
		next.Users = make(map[string]*storedUser)
	}
	if r.Method == "DELETE" {
		delete(next.Users, login)
	} else {
		if in.Template != "" && (old == nil || old.Template != in.Template) && !slices.ContainsFunc(slices.Concat(standardTemplates, next.Templates), func(t roleTemplate) bool { return t.Name == in.Template }) {
			http.Error(w, "Шаблон не найден", 400)
			return
		}
		u := &storedUser{portalUser: in.portalUser, Hash: string(hash)}
		if hash == nil {
			u.Hash = old.Hash
		}
		if u.Number != "" {
			if _, ok := c.Accounts[u.Number]; !ok {
				http.Error(w, "Номер отсутствует в филиале", 400)
				return
			}
			u.LinkedAt = time.Now()
			if old != nil && old.Number == u.Number {
				u.LinkedAt = old.LinkedAt
			}
		}
		next.Users[login] = u
	}
	c.saveAccess(w, next)
}

// Call with c.mu held. Commit the entire node configuration before publishing.
func (c *control) saveAccess(w http.ResponseWriter, next accessConfig) {
	if err := c.persist(c.Domain, c.Realm, c.Accounts, next); err != nil {
		w.WriteHeader(500)
		return
	}
	c.publishAccess(next)
	w.WriteHeader(204)
}

func (c *control) publishAccess(next accessConfig) {
	c.Access = next
	for key, s := range c.sessions {
		if next.Users[s.user.Login] != s.user {
			delete(c.sessions, key)
		}
	}
}

func (a accessConfig) unlink(number string) accessConfig {
	a.Users = maps.Clone(a.Users)
	for login, u := range a.Users {
		if u.Number == number {
			copyUser := *u
			copyUser.Number = ""
			copyUser.LinkedAt = time.Time{}
			a.Users[login] = &copyUser
		}
	}
	return a
}
