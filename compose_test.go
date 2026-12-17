package main

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// Opt-in only. Creates two temporary extensions on each local Compose node.
func TestComposeCalls(t *testing.T) {
	token := os.Getenv("DO_ZVON_COMPOSE_TEST_TOKEN")
	if token == "" {
		t.Skip("local Compose test disabled")
	}
	client := http.Client{Timeout: 3 * time.Second}
	for i := 1; i <= 2; i++ {
		t.Run(fmt.Sprintf("branch%d", i), func(t *testing.T) {
			base := fmt.Sprintf("http://127.0.0.1:%d/api/", i*10000+8080)
			addr := fmt.Sprintf("127.0.0.1:%d", i*10000+5060)
			api := func(method, path, body string, out any) {
				t.Helper()
				req, err := http.NewRequest(method, base+path, strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				if res.StatusCode >= 300 {
					t.Fatalf("%s %s: %s", method, path, res.Status)
				}
				if out != nil {
					if err := json.NewDecoder(res.Body).Decode(out); err != nil {
						t.Fatal(err)
					}
				}
			}
			var status struct {
				Domain string `json:"domain"`
			}
			api("GET", "status", "", &status)
			create := func() *phone {
				id, err := rand.Int(rand.Reader, big.NewInt(100000000))
				if err != nil {
					t.Fatal(err)
				}
				n := fmt.Sprintf("98%08d", id)
				password := rand.Text()
				api("POST", "accounts", fmt.Sprintf(`{"number":"%s","password":"%s"}`, n, password), nil)
				t.Cleanup(func() { api("DELETE", "accounts/"+n, "", nil) })
				return newPhone(t, addr, n, password, status.Domain)
			}
			exercise(t, create(), create(), "caller-bye")
		})
	}
}
