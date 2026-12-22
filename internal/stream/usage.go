package stream

// Usage is the usage object of an OpenAI-style response, complete or streamed.
type Usage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"` // OpenAI, and most compatible providers
	} `json:"prompt_tokens_details"`
	PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"` // DeepSeek's own name for the same number
}

// CachedPromptTokens is the part of PromptTokens that the provider read from its prompt cache. An impossible count is
// treated as 0, so a wrong report can only lead to the normal price.
func (u Usage) CachedPromptTokens() int {
	n := u.PromptTokensDetails.CachedTokens
	if n == 0 {
		n = u.PromptCacheHitTokens
	}
	if n < 0 || n > u.PromptTokens {
		return 0
	}
	return n
}
