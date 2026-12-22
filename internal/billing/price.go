package billing

// Price is the price of one upstream model, in micro-units per million tokens.
type Price struct {
	InputPerMtok       int64
	CachedInputPerMtok int64 // for input the provider read from its prompt cache; equal to InputPerMtok if it has no own price
	OutputPerMtok      int64
}

// Cost returns the charge in micro-units for the given token usage. cachedTokens is the part of promptTokens that the
// provider read from its prompt cache; pass 0 for the worst case.
// It rounds up so the gateway never undercharges by a fraction of a micro-unit; all math is integer.
func (p Price) Cost(promptTokens, cachedTokens, completionTokens int) int64 {
	total := int64(promptTokens-cachedTokens)*p.InputPerMtok +
		int64(cachedTokens)*p.CachedInputPerMtok +
		int64(completionTokens)*p.OutputPerMtok
	return (total + 999_999) / 1_000_000
}
