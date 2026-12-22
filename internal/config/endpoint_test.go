package config

import "testing"

func TestEndpoint(t *testing.T) {
	for _, c := range []struct{ base, path, want string }{
		{"https://api.openai.com", "/v1/chat/completions", "https://api.openai.com/v1/chat/completions"},
		{"https://api.openai.com/v1/", "/v1/chat/completions", "https://api.openai.com/v1/chat/completions"},
		{"http://mock:9000/", "/v1/models", "http://mock:9000/v1/models"},
		{"https://api.deepseek.com", "/v1/chat/completions", "https://api.deepseek.com/chat/completions"},
		{"https://api.deepseek.com/", "/v1/models", "https://api.deepseek.com/models"},
		{"https://api.deepseek.com/anthropic", "/v1/messages", "https://api.deepseek.com/anthropic/v1/messages"},
	} {
		if got := (&Provider{BaseURL: c.base}).Endpoint(c.path); got != c.want {
			t.Errorf("%s + %s = %s, want %s", c.base, c.path, got, c.want)
		}
	}
}
