package providers

import (
	"encoding/json"
	"testing"

	"github.com/ssliu1/llm-gateway/internal/config"
)

// The default limit is sent under the name the provider knows; a limit set by the client is never renamed.
func TestWithOutputLimit(t *testing.T) {
	const other = "https://api.deepseek.com"
	tests := []struct {
		name, baseURL, body, want string
	}{
		{"no limit", other, `{"n":2}`, `{"max_tokens":4096,"n":2}`},
		{"no limit, OpenAI", "https://api.openai.com", `{"n":2}`, `{"max_completion_tokens":4096,"n":2}`},
		{"OpenAI in capitals, with a port", "https://API.OpenAI.com:443/", `{}`, `{"max_completion_tokens":4096}`},
		{"OpenAI only in the path", "https://proxy.example/api.openai.com", `{}`, `{"max_tokens":4096}`},
		{"OpenAI only as a prefix", "https://api.openai.com.example", `{}`, `{"max_tokens":4096}`},
		{"OpenAI only as the user name", "https://api.openai.com@proxy.example", `{}`, `{"max_tokens":4096}`},
		{"null and 0 are replaced", other, `{"max_tokens":null,"max_completion_tokens":0}`, `{"max_tokens":4096}`},
		{"null and 0 are replaced, OpenAI", "https://api.openai.com", `{"max_tokens":0,"max_completion_tokens":null}`, `{"max_completion_tokens":4096}`},
		{"old name kept for OpenAI", "https://api.openai.com", `{"max_tokens":7}`, `{"max_tokens":7}`},
		{"new name kept for others", other, `{"max_completion_tokens":7}`, `{"max_completion_tokens":7}`},
		{"both kept", other, `{"max_tokens":7,"max_completion_tokens":8}`, `{"max_completion_tokens":8,"max_tokens":7}`},
		{"0 next to a limit is dropped", other, `{"max_tokens":7,"max_completion_tokens":0}`, `{"max_tokens":7}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, err := ParseChatBody([]byte(tt.body))
			if err != nil {
				t.Fatal(err)
			}
			before := toJSON(t, body)
			if got := toJSON(t, WithOutputLimit(body, &config.Provider{BaseURL: tt.baseURL}, 4096)); got != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
			if after := toJSON(t, body); after != before {
				t.Errorf("the client's body was changed from %s to %s", before, after)
			}
		})
	}
}

// toJSON encodes the body with sorted keys.
func toJSON(t *testing.T, body ChatBody) string {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
