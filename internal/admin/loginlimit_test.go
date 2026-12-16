package admin

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/ssliu1/llm-gateway/internal/ratelimit"
)

// login posts credentials and returns the status and the Retry-After header.
func (e *env) login(user, pw string) (int, string) {
	e.t.Helper()
	req, _ := http.NewRequest("POST", e.ts.URL+"/admin/api/login", jsonBody(map[string]string{"username": user, "password": pw}))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode, resp.Header.Get("Retry-After")
}

// Issue #30: failed logins per username are limited; once the bucket is empty even the right password gets 429
// (the password is not checked, so a blocked guesser learns nothing). Successful logins do not use up the bucket.
func TestLoginFailuresAreLimited(t *testing.T) {
	e := newEnv(t)
	e.srv.LoginLimit = &LoginLimit{Limiter: ratelimit.New(e.srv.RDB), PerUser: 3, PerAddress: 100}

	for i := 0; i < 5; i++ { // successes are refunded: more than the limit in a row is fine
		if st, _ := e.login("root", "pw"); st != 200 {
			t.Fatalf("successful login %d: status %d", i, st)
		}
	}
	for i := 0; i < 3; i++ {
		if st, _ := e.login("root", "wrong"); st != 401 {
			t.Fatalf("failed login %d: status %d, want 401", i, st)
		}
	}
	st, retry := e.login("root", "pw")
	if st != 429 || retry == "" {
		t.Fatalf("after 3 failures: status %d Retry-After %q, want 429 with Retry-After", st, retry)
	}
	if st, _ := e.login("someone-else", "x"); st != 401 { // other usernames have their own bucket
		t.Fatalf("other username: status %d, want 401", st)
	}
}

// One address trying many usernames is limited by the per-address bucket.
func TestLoginFailuresPerAddressAreLimited(t *testing.T) {
	e := newEnv(t)
	e.srv.LoginLimit = &LoginLimit{Limiter: ratelimit.New(e.srv.RDB), PerUser: 100, PerAddress: 4}
	for i := 0; i < 4; i++ {
		if st, _ := e.login("user-"+string(rune('a'+i)), "x"); st != 401 {
			t.Fatalf("attempt %d: status %d", i, st)
		}
	}
	if st, _ := e.login("user-z", "x"); st != 429 {
		t.Fatalf("status %d, want 429 from the address bucket", st)
	}
}

func jsonBody(v any) io.Reader {
	b, _ := json.Marshal(v)
	return bytes.NewReader(b)
}
