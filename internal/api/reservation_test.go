package api_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// useUpstream replaces provider 1 with a test server, for replies the mock provider cannot give.
func (e *env) useUpstream(t *testing.T, reply http.HandlerFunc) {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		reply(w, r)
	}))
	t.Cleanup(s.Close)
	if _, err := e.db.Exec("UPDATE providers SET base_url = ? WHERE id = 1", s.URL); err != nil {
		t.Fatal(err)
	}
	e.reloadConfig(t)
}

// replyJSON is an upstream that always answers 200 with this body.
func replyJSON(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body)
	}
}

// A negative max_tokens used to make the token reservation negative, which refilled the key's tokens-per-minute
// bucket: with the bucket empty, one such request let the next normal one through, again and again.
func TestNegativeMaxTokensIsRejectedAndDoesNotRefillTPM(t *testing.T) {
	e, do := newEnv(t, setup{})
	if _, err := e.db.Exec("UPDATE api_keys SET tpm = 200"); err != nil {
		t.Fatal(err)
	}
	e.useUpstream(t, replyJSON(`{"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":170}}`))
	send := func(limit string) (int, string) {
		resp := do("/v1/chat/completions", `{"model":"chat-default",`+limit+`,"messages":[{"role":"user","content":"hi"}]}`, nil)
		return resp.StatusCode, readAll(t, resp)
	}
	if code, body := send(`"max_tokens":170`); code != 200 {
		t.Fatalf("first request: %d %s", code, body)
	}
	if code, _ := send(`"max_tokens":170`); code != 429 {
		t.Fatalf("the bucket should be empty now, got %d", code)
	}
	for _, limit := range []string{
		`"max_tokens":-100000`,
		`"max_completion_tokens":-100000`,
		`"max_tokens":50,"max_completion_tokens":-1`,
		`"max_tokens":-1,"max_completion_tokens":50`,
		`"max_tokens":-100000.0`,
	} {
		if code, body := send(limit); code != 400 || !strings.Contains(body, "invalid_max_tokens") {
			t.Errorf("%s: want 400 invalid_max_tokens, got %d %s", limit, code, body)
		}
		if code, _ := send(`"max_tokens":170`); code != 429 {
			t.Errorf("after %s the bucket must still be empty, got %d", limit, code)
		}
	}
}

// Values the gateway cannot read as a whole number are refused, because it would reserve for its default while the
// provider may act on the value. null and 0 still mean "not set", and 5.0 is 5.
func TestMaxTokensValidation(t *testing.T) {
	e, do := newEnv(t, setup{})
	e.useUpstream(t, replyJSON(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	for value, want := range map[string]int{
		"null": 200, "0": 200, "5": 200, "5.0": 200, "32768": 200,
		"32769": 400, "1e30": 400, "2.5": 400, `"5"`: 400,
	} {
		for _, field := range []string{"max_tokens", "max_completion_tokens"} {
			body := fmt.Sprintf(`{"model":"chat-default",%q:%s,"messages":[{"role":"user","content":"hi"}]}`, field, value)
			resp := do("/v1/chat/completions", body, nil)
			if got := readAll(t, resp); resp.StatusCode != want {
				t.Errorf("%s=%s: want %d, got %d %s", field, value, want, resp.StatusCode, got)
			}
		}
	}
}
