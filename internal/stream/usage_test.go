package stream

import "testing"

func TestCachedPromptTokens(t *testing.T) {
	cases := []struct {
		name                      string
		prompt, details, cacheHit int
		want                      int
	}{
		{"none", 100, 0, 0, 0},
		{"OpenAI", 100, 90, 0, 90},
		{"DeepSeek", 100, 0, 90, 90},
		{"both are the same number, not added", 100, 90, 90, 90},
		{"everything cached", 100, 100, 0, 100},
		{"negative", 100, -1, 0, 0},
		{"more than the prompt", 100, 101, 0, 0},
		{"prompt not reported", 0, 90, 0, 0},
	}
	for _, c := range cases {
		u := Usage{PromptTokens: c.prompt, PromptCacheHitTokens: c.cacheHit}
		u.PromptTokensDetails.CachedTokens = c.details
		if got := u.CachedPromptTokens(); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}
