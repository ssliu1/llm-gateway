// Package billing implements pricing, balance freezing/settlement and reconciliation.
package billing

// Price is the price of one upstream model, in micro-units per million tokens.
type Price struct {
	InputPerMtok  int64
	OutputPerMtok int64
}

// Cost returns the charge in micro-units for the given token usage.
// It rounds up so the gateway never undercharges by a fraction of a micro-unit; all math is integer.
func (p Price) Cost(promptTokens, completionTokens int) int64 {
	total := int64(promptTokens)*p.InputPerMtok + int64(completionTokens)*p.OutputPerMtok
	return (total + 999_999) / 1_000_000
}
