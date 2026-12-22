package api_test

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// A provider reports more output tokens than max_tokens allows. DeepSeek did this in 8 of 13,965 real calls. The charge
// stops at the reservation, and the log says how much was not charged.
func TestAnswerAboveTheReservationIsLogged(t *testing.T) {
	var out bytes.Buffer // slog.JSONHandler locks around each write
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&out, nil)))
	defer slog.SetDefault(old)

	e, do := newEnv(t, setup{billing: true, balance: 10_000_000})
	e.useUpstream(t, replyJSON(`{"choices":[{"message":{"content":"D"}}],"usage":{"prompt_tokens":10,"completion_tokens":400}}`))
	readAll(t, do("/v1/chat/completions", chatBody, nil)) // max_tokens 5
	reserved := int64(len(chatBody)/4 + 5*2)
	if _, _, cost := lastUsage(t, e); cost != reserved {
		t.Fatalf("charged %d, want the reservation %d", cost, reserved)
	}
	assertSettled(t, e)
	var line string
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.Contains(l, "answer cost more than was reserved") {
			line = l
		}
	}
	for _, want := range []string{`"level":"WARN"`, `"request_id":"req_`, `"provider":"mock-0"`, `"completion_tokens":400`, `"cost_micros":810`} {
		if !strings.Contains(line, want) {
			t.Errorf("no %s in the log line %q", want, line)
		}
	}
}
