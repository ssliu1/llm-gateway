package api_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// useUpstream replaces provider 1 with a test server, for replies the mock provider cannot give. The request body has
// always been read completely before reply runs, which can read it again.
func (e *env) useUpstream(t *testing.T, reply http.HandlerFunc) {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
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

// Without an output limit the gateway used to reserve for a default that the provider was never told, and output above
// it was free: 2070 of 10020 micros were charged here. The provider in this test has 5000 tokens to say and obeys
// max_tokens.
func TestProviderGetsTheLimitThatWasReserved(t *testing.T) {
	tests := []struct {
		name, limit string // limit goes into the request as is
		sent        string // limit fields the provider must receive
		generated   int    // tokens, over all completions
		reserved    int    // output tokens reserved for
	}{
		{"omitted", ``, `max_tokens=4096`, 4096, 4096},
		{"max_tokens 0", `"max_tokens":0,`, `max_tokens=4096`, 4096, 4096},
		{"max_tokens null", `"max_tokens":null,`, `max_tokens=4096`, 4096, 4096},
		{"max_completion_tokens 0", `"max_completion_tokens":0,`, `max_tokens=4096`, 4096, 4096},
		{"max_completion_tokens null", `"max_completion_tokens":null,`, `max_tokens=4096`, 4096, 4096},
		{"omitted, two completions", `"n":2,`, `max_tokens=4096`, 2 * 4096, 2 * 4096},
		{"both set, max_tokens larger", `"max_tokens":5000,"max_completion_tokens":5,`, `max_tokens=5000 max_completion_tokens=5`, 5000, 5000},
		{"both set, max_tokens smaller", `"max_tokens":5,"max_completion_tokens":5000,`, `max_tokens=5 max_completion_tokens=5000`, 5, 5000},
		{"0 next to a limit", `"max_tokens":50,"max_completion_tokens":0,`, `max_tokens=50`, 50, 50},
		{"set by the client", `"max_tokens":50,`, `max_tokens=50`, 50, 50},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, do := newEnv(t, setup{billing: true, balance: 10_000_000})
			var sent []string // written before the reply is sent, read after it has arrived
			e.useUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				var req map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				for _, field := range []string{"max_tokens", "max_completion_tokens"} {
					if v, ok := req[field]; ok {
						sent = append(sent, field+"="+string(v))
					}
				}
				limit, n := 5000, 1
				_ = json.Unmarshal(req["max_tokens"], &limit) // keeps 5000 when the field is missing or null
				_ = json.Unmarshal(req["n"], &n)
				if limit == 0 {
					limit = 5000
				}
				replyJSON(fmt.Sprintf(`{"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":%d}}`, n*min(5000, limit)))(w, r)
			})
			body := `{"model":"chat-default",` + tt.limit + `"messages":[{"role":"user","content":"hi, tell me everything"}]}`
			resp := do("/v1/chat/completions", body, nil)
			if got := readAll(t, resp); resp.StatusCode != 200 {
				t.Fatalf("status %d: %s", resp.StatusCode, got)
			}
			if got := strings.Join(sent, " "); got != tt.sent {
				t.Errorf("the provider received %q, want %q", got, tt.sent)
			}
			var reserved int
			if err := e.db.QueryRow("SELECT amount_micros FROM balance_txns WHERE type = 'freeze'").Scan(&reserved); err != nil {
				t.Fatal(err)
			}
			// Prices: 1 micro per input token, 2 per output token.
			if want := len(body)/4 + 2*tt.reserved; reserved != want {
				t.Errorf("reserved %d micros, want %d", reserved, want)
			}
			prompt, completion, cost := lastUsage(t, e)
			if want := int64(20 + 2*tt.generated); completion != tt.generated || cost != want {
				t.Errorf("charged %d micros for %d+%d tokens, want %d for 20+%d", cost, prompt, completion, want, tt.generated)
			}
		})
	}
}

// Both limits are checked, whichever one the provider would obey.
func TestLargerOfTwoLimitsIsChecked(t *testing.T) {
	_, do := newEnv(t, setup{})
	for _, limits := range []string{`"max_tokens":32769,"max_completion_tokens":5`, `"max_tokens":5,"max_completion_tokens":32769`} {
		resp := do("/v1/chat/completions", `{"model":"chat-default",`+limits+`,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if body := readAll(t, resp); resp.StatusCode != 400 || !strings.Contains(body, "max_tokens_too_large") {
			t.Errorf("%s: want 400 max_tokens_too_large, got %d %s", limits, resp.StatusCode, body)
		}
	}
}

// A key with fewer tokens per minute than the default limit can still send requests without a limit, and the tokens
// they use are counted.
func TestDefaultLimitAboveTPM(t *testing.T) {
	e, do := newEnv(t, setup{})
	if _, err := e.db.Exec("UPDATE api_keys SET tpm = 1000"); err != nil {
		t.Fatal(err)
	}
	e.useUpstream(t, replyJSON(`{"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":580}}`))
	send := func(limit string) int {
		resp := do("/v1/chat/completions", `{"model":"chat-default",`+limit+`"messages":[{"role":"user","content":"hi"}]}`, nil)
		readAll(t, resp)
		return resp.StatusCode
	}
	if code := send(""); code != 200 {
		t.Fatalf("first request without a limit: %d", code)
	}
	lastUsage(t, e) // the refund comes before the usage row
	if code := send(""); code != 429 {
		t.Errorf("600 of 1000 tokens are used, a second request without a limit: want 429, got %d", code)
	}
	if code := send(`"max_tokens":300,`); code != 200 {
		t.Errorf("400 tokens are left, a request for 300: want 200, got %d", code)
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
