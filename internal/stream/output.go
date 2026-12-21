package stream

// Output is the generated part of one chat choice: the "delta" of a streamed chunk or the "message" of a
// non-streaming reply. Both have the same shape.
type Output struct {
	Content          string `json:"content"`
	ReasoningContent string `json:"reasoning_content"` // sent by some OpenAI-compatible providers, billed as output
	ToolCalls        []struct {
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

// Bytes is the size of the generated text, tool calls included.
func (o Output) Bytes() int {
	n := len(o.Content) + len(o.ReasoningContent)
	for _, tc := range o.ToolCalls {
		n += len(tc.Function.Name) + len(tc.Function.Arguments)
	}
	return n
}

// EstimateTokens turns a size in bytes into tokens at four bytes per token, rounded up. It is only used when a
// provider reports no usage: a tokenizer per model would be more exact, but this is a fallback.
func EstimateTokens(bytes int) int { return (bytes + 3) / 4 }
