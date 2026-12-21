package api_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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

// lastUsage waits for the usage row of the only request that reached a provider and returns its tokens and charge.
func lastUsage(t *testing.T, e *env) (prompt, completion int, cost int64) {
	t.Helper()
	waitForUsage(t, e, 5*time.Second)
	if err := e.db.QueryRow("SELECT prompt_tokens, completion_tokens, cost_micros FROM usage_events").Scan(&prompt, &completion, &cost); err != nil {
		t.Fatal(err)
	}
	return prompt, completion, cost
}

// With n = 10 the provider generates ten completions of up to max_tokens each. The reservations used to cover only
// one, and a charge is capped at the reservation, so nine of them were served for free.
func TestReservationsCoverAllCompletions(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 10_000_000})
	if _, err := e.db.Exec("UPDATE api_keys SET tpm = 5000"); err != nil {
		t.Fatal(err)
	}
	e.useUpstream(t, replyJSON(`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":1000,"total_tokens":1010}}`))
	body := `{"model":"chat-default","n":10,"max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`
	resp := do("/v1/chat/completions", body, nil)
	if got := readAll(t, resp); resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, got)
	}
	// Prices: 1 micro per input token, 2 per output token.
	if _, _, cost := lastUsage(t, e); cost != 10*1+1000*2 {
		t.Errorf("charged %d, want 2010", cost)
	}
	estInput := len(body) / 4
	var frozen int
	if err := e.db.QueryRow("SELECT amount_micros FROM balance_txns WHERE type = 'freeze'").Scan(&frozen); err != nil {
		t.Fatal(err)
	}
	if want := estInput*1 + 10*100*2; frozen != want {
		t.Errorf("reserved %d micros, want %d", frozen, want)
	}
	if got, want := resp.Header.Get("X-RateLimit-Remaining-Tokens"), fmt.Sprint(5000-estInput-10*100); got != want {
		t.Errorf("tokens left after the reservation: %s, want %s", got, want)
	}
}

func TestNValidation(t *testing.T) {
	e, do := newEnv(t, setup{})
	e.useUpstream(t, replyJSON(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	for value, want := range map[string]int{
		"null": 200, "1": 200, "128": 200,
		"0": 400, "-1": 400, "129": 400, "1.5": 400, `"2"`: 400, "[2]": 400,
	} {
		resp := do("/v1/chat/completions", `{"model":"chat-default","n":`+value+`,"messages":[{"role":"user","content":"hi"}]}`, nil)
		body := readAll(t, resp)
		if resp.StatusCode != want || (want == 400 && !strings.Contains(body, "invalid_n")) {
			t.Errorf("n=%s: want %d, got %d %s", value, want, resp.StatusCode, body)
		}
	}
}

// Anthropic has no n: the client gets one completion and pays for that one, whatever was reserved.
func TestAnthropicReturnsAndChargesOneCompletion(t *testing.T) {
	e, do := newEnv(t, setup{billing: true, balance: 10_000_000})
	e.addAnthropicProvider(t)
	resp := do("/v1/chat/completions", `{"model":"claude-default","n":3,"max_tokens":5,"messages":[{"role":"user","content":"hello"}]}`, nil)
	body := readAll(t, resp)
	if resp.StatusCode != 200 || strings.Count(body, `"finish_reason"`) != 1 {
		t.Fatalf("want one completion: %d %s", resp.StatusCode, body)
	}
	// Prices: 3 micros per input token, 15 per output token.
	prompt, completion, cost := lastUsage(t, e)
	if completion != 5 || cost != int64(prompt*3+completion*15) {
		t.Fatalf("prompt=%d completion=%d cost=%d", prompt, completion, cost)
	}
	assertSettled(t, e)
}
