package main

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"
)

func TestCompanyPlan(t *testing.T) {
	data, err := os.ReadFile("company.example.json")
	if err != nil {
		t.Fatal(err)
	}
	a, err := readPlan("company.example.json", "demo", "branch1")
	if err != nil || a.Branch.Accounts != 60 || a.BranchCount != 2 || !a.Register || !a.Calls {
		t.Fatalf("allocation: %+v %v", a, err)
	}
	for _, tc := range []struct{ from, to string }{
		{`"branch_limit": 2`, `"branch_limit": 1`},
		{`"account_limit": 100`, `"account_limit": 99`},
		{`"branch2"`, `"branch1"`},
		{`"branch2"`, `"branch 2"`},
		{`"accounts": 40`, `"accounts": -1`},
		{`"register", "calls"`, `"calls"`},
		{`"calls"`, `"future-module"`},
		{`"modules"`, `"typo"`},
		{`"name": "Демо-компания"`, `"name": ""`},
	} {
		path := filepath.Join(t.TempDir(), "company.json")
		bad := strings.Replace(string(data), tc.from, tc.to, 1)
		if bad == string(data) {
			t.Fatal("fixture changed", tc.from)
		}
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readPlan(path, "demo", "branch1"); err == nil {
			t.Error("accepted", tc.to)
		}
	}
	for _, ids := range [][2]string{{"other", "branch1"}, {"demo", "missing"}, {"demo", ""}, {"", "branch2"}} {
		if _, err := readPlan("company.example.json", ids[0], ids[1]); err == nil {
			t.Errorf("accepted %v", ids)
		}
	}
}

func planAPI(c *control, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/api/"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	c.handler("test", "127.0.0.1:5060").ServeHTTP(w, req)
	return w
}

func TestVolumeBinding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	c := &control{path: path, Domain: "old.test", Realm: "old-realm", Accounts: map[string]string{"101": "private-hash"}}
	a, err := readPlan("company.example.json", "demo", "branch1")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.bind(a); err != nil {
		t.Fatal(err)
	}
	read := func() *control {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		restored := &control{path: path}
		if err := json.Unmarshal(data, restored); err != nil {
			t.Fatal(err)
		}
		if restored.Accounts["101"] != "private-hash" || restored.Realm != "old-realm" || restored.BranchID != "branch1" || restored.CompanyID != "demo" {
			t.Fatal("identity or SIP data lost")
		}
		return restored
	}
	read()
	if w := planAPI(c, "PUT", "config", `{"domain":"new.test","branch_id":"branch2"}`); w.Code != 400 {
		t.Fatal("accepted branch override")
	}
	if err := c.save("new.test"); err != nil {
		t.Fatal(err)
	}
	if w := planAPI(c, "POST", "accounts", `{"number":"102","password":"test-example-102"}`); w.Code != 204 {
		t.Fatal(w.Code)
	}
	restored := read()
	if restored.Domain != "new.test" || len(restored.Accounts) != 2 {
		t.Fatal("missing saved data")
	}
	wrong := *a
	wrong.Company.ID = "elsewhere"
	if restored.bind(&wrong) == nil || restored.bind(nil) == nil {
		t.Fatal("accepted company change or standalone fallback")
	}
	wrong = *a
	wrong.Branch.ID = "branch2"
	if restored.bind(&wrong) == nil || restored.bind(a) != nil {
		t.Fatal("branch mismatch")
	}
	res := planAPI(restored, "GET", "status", "")
	body := res.Body.String()
	if res.Code != 200 || strings.Contains(body, "private-hash") || strings.Contains(body, "branch2") || !strings.Contains(body, `"accounts_used":2`) || !strings.Contains(body, `"accounts_limit":60`) {
		t.Fatal("invalid status response")
	}
}

func TestAccountAllocation(t *testing.T) {
	a := &allocation{Branch: branch{Accounts: 1}, Register: true}
	c := &control{Domain: "office.test", path: filepath.Join(t.TempDir(), "config.json"), allocation: a}
	var wg sync.WaitGroup
	results := make(chan int, 12)
	for i := range 12 {
		wg.Go(func() {
			body := fmt.Sprintf(`{"number":"%d","password":"example-credential"}`, 100+i)
			results <- planAPI(c, "POST", "accounts", body).Code
		})
	}
	wg.Wait()
	close(results)
	created := 0
	for status := range results {
		if status == 204 {
			created++
		} else if status != 422 {
			t.Fatal(status)
		}
	}
	if created != 1 || len(c.Accounts) != 1 {
		t.Fatal("concurrent quota not enforced")
	}
	for n := range c.Accounts {
		if w := planAPI(c, "PUT", "accounts/"+n, `{"password":"example-updated"}`); w.Code != 204 {
			t.Fatal("password at limit", w.Code)
		}
		if w := planAPI(c, "DELETE", "accounts/"+n, ""); w.Code != 204 {
			t.Fatal("delete at limit", w.Code)
		}
	}
	if w := planAPI(c, "POST", "accounts", `{"number":"202","password":"example-credential"}`); w.Code != 204 {
		t.Fatal("quota not released")
	}
}

func TestModuleAccess(t *testing.T) {
	c := &control{Domain: "office.test", allocation: &allocation{Register: true}}
	if _, fail, _ := c.route(sip.NewRequest(sip.INVITE, sip.Uri{}), time.Now()); fail == nil || fail.StatusCode != 403 {
		t.Fatal("calls must be blocked")
	}
	c.allocation.Register = false
	if res := c.register(sip.NewRequest(sip.REGISTER, sip.Uri{}), time.Now()); res.StatusCode != 403 {
		t.Fatal("registration must be blocked")
	}
	if w := planAPI(c, "POST", "accounts", `{"number":"101","password":"example-credential"}`); w.Code != 403 {
		t.Fatal("account creation must be blocked")
	}
	body := planAPI(c, "GET", "status", "").Body.String()
	if strings.Contains(body, `"register":true`) || strings.Contains(body, `"calls":true`) {
		t.Fatal("status ignores plan")
	}
}
