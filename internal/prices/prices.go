// Package prices works out what requests to paid models cost.
package prices

import "math"

// perToken converts a price for a million tokens to a price for one.
const perToken = 1e-6

// Rates are the highest prices that can apply to a request, in US dollars.
type Rates struct {
	Prompt    float64 // for each input token, not counting storing it in a cache
	Input     float64 // for each input token, including storing it in a cache
	Output    float64 // for each output token, including reasoning
	Request   float64 // for the request itself
	MaxOutput int     // most output tokens the model can write
	Context   int     // most input and output tokens together, or 0 if unknown
}

// Likely estimates what a request costs, to compare models with each other. How long
// the reply will be isn't known, so this takes the same length for each model.
func (r Rates) Likely(inputTokens int) float64 {
	const outputTokens = 1000
	return r.Request + r.Prompt*float64(inputTokens) + r.Output*outputTokens
}

// Highest returns the most a request can cost.
func (r Rates) Highest(inputTokens, outputTokens int) float64 {
	return r.Request + r.Input*float64(inputTokens) + r.Output*float64(outputTokens)
}

// PerMillion converts a price for one token to a price for a million. It removes
// the tiny errors of binary fractions, which could put a price just under itself.
func PerMillion(price float64) float64 {
	return math.Round(price*1e12) / 1e6
}
