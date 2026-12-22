package budget

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRunHash(t *testing.T) {
	of := func(messages string) string { return RunHash(1, "", json.RawMessage(messages)) }
	const system, question = `{"role":"system","content":"It is 10:15."}`, `{"role":"user","content":"Compare these papers."}`
	start := of(`[` + system + `,` + question + `]`)
	if len(start) != 32 || strings.Contains(start, "papers") {
		t.Fatalf("hash %q", start)
	}

	same := map[string]string{
		"the conversation grows": `[` + system + `,` + question + `,{"role":"assistant","content":null,"tool_calls":[{"id":"1"}]},
			{"role":"tool","tool_call_id":"1","content":"..."},{"role":"user","content":"And now?"}]`,
		"another time in the system prompt": `[{"role":"system","content":"It is 10:16."},` + question + `]`,
		"no system prompt":                  `[` + question + `]`,
		"other spacing and field order":     `[ { "content" : "Compare these papers." , "role" : "user" } ]`,
	}
	for name, messages := range same {
		if of(messages) != start {
			t.Errorf("%s: must be the same task", name)
		}
	}
	if of(`[{"role":"user","content":"Another question."}]`) == start {
		t.Error("another question must be another task")
	}
	if RunHash(2, "", json.RawMessage(`[`+question+`]`)) == start {
		t.Error("another key must be another task")
	}

	parts := of(`[{"role":"user","content":[{"type":"text","text":"a"}]}]`)
	if parts == "" || parts != of(`[{"role":"user","content":[{"text":"a","type":"text"}]}]`) {
		t.Error("content made of parts must work too")
	}

	// The header beats the messages, and its value cannot be mistaken for a message.
	byID := RunHash(1, "42", json.RawMessage(`[`+question+`]`))
	if byID == start || byID != RunHash(1, "42", nil) || byID == of(`[{"role":"user","content":42}]`) {
		t.Error("X-Run-Id must decide alone")
	}

	for _, none := range []string{``, `null`, `[]`, `{}`, `"x"`, `[1]`, `[` + system + `]`, `[{"role":"user"}]`} {
		if got := of(none); got != "" {
			t.Errorf("%s: got %q, want no task", none, got)
		}
	}
}
