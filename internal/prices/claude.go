package prices

import (
	"cmp"
	"regexp"
)

// Claude has Anthropic's prices for one Claude model, in US dollars for a million
// tokens.
type Claude struct {
	input, output, cacheRead float64
	context                  int // in tokens, or 0 for claudeContext
	// Prompts with more than longPrompt tokens cost longFactor times as much. If
	// longPrompt is 0, all prompts cost the same.
	longPrompt int
	longFactor float64
}

// claudeContext is the context size of all models that don't have their own in
// claudeModels. The sizes are from
// https://platform.claude.com/docs/en/models/overview on 2026-12-22.
const claudeContext = 1_000_000

const (
	cacheWrite5m = 1.25 // price of storing input for 5 minutes, relative to reading it
	cacheWrite1h = 2.0  // the same for an hour
	usOnly       = 1.1  // extra for an account that keeps its requests in the US
)

// claudeModels has the prices from
// https://platform.claude.com/docs/en/about-claude/pricing on 2026-12-21.
// Anthropic has no API for them, so new models must be added here.
var claudeModels = map[string]Claude{
	"claude-fable-5-2":  {input: 8, output: 40, cacheRead: 0.20},
	"claude-fable-5-1":  {input: 10, output: 50, cacheRead: 0.25},
	"claude-fable-5":    {input: 10, output: 50, cacheRead: 1},
	"claude-opus-5-6":   {input: 4, output: 20, cacheRead: 0.20},
	"claude-opus-5-5":   {input: 4, output: 20, cacheRead: 0.20},
	"claude-opus-5":     {input: 5, output: 25, cacheRead: 0.50},
	"claude-opus-4-8":   {input: 5, output: 25, cacheRead: 0.50},
	"claude-opus-4-7":   {input: 5, output: 25, cacheRead: 0.50},
	"claude-opus-4-6":   {input: 5, output: 25, cacheRead: 0.50},
	"claude-opus-4-5":   {input: 5, output: 25, cacheRead: 0.50, context: 200_000},
	"claude-sonnet-5-6": {input: 2, output: 10, cacheRead: 0.10},
	"claude-sonnet-5-5": {input: 2, output: 10, cacheRead: 0.10},
	"claude-sonnet-5":   {input: 2, output: 10, cacheRead: 0.20},
	"claude-sonnet-4-6": {input: 3, output: 15, cacheRead: 0.30},
	"claude-haiku-5-5":  {input: 0.10, output: 0.50, cacheRead: 0.01, longPrompt: 100_000, longFactor: 5},
	"claude-haiku-4-5":  {input: 1, output: 5, cacheRead: 0.10, context: 200_000},
}

// releaseDate ends the full name of some models, such as
// claude-haiku-4-5-20251001.
var releaseDate = regexp.MustCompile(`-20\d{6}$`)

// ClaudeModel returns the prices of a Claude model, and whether they are known.
func ClaudeModel(name string) (Claude, bool) {
	c, ok := claudeModels[releaseDate.ReplaceAllString(name, "")]
	return c, ok
}

// Rates returns the highest prices that can apply to c. MaxOutput isn't set,
// because every request to Anthropic says how much output it wants.
func (c Claude) Rates() Rates {
	factor := usOnly * perToken
	if c.longPrompt > 0 {
		factor *= c.longFactor
	}
	return Rates{
		Prompt:  c.input * factor,
		Input:   c.input * cacheWrite1h * factor,
		Output:  c.output * factor,
		Context: cmp.Or(c.context, claudeContext),
	}
}

// ClaudeUsage is what Anthropic reports about a finished request.
type ClaudeUsage struct {
	InputTokens   int `json:"input_tokens"` // not counting the cache
	OutputTokens  int `json:"output_tokens"`
	CacheRead     int `json:"cache_read_input_tokens"`
	CacheWrite    int `json:"cache_creation_input_tokens"` // for any length of time
	CacheCreation struct {
		OneHour int `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	Geography string `json:"inference_geo"`
}

// Cost returns the price of a finished request in US dollars.
func (c Claude) Cost(u ClaudeUsage) float64 {
	oneHour := u.CacheCreation.OneHour
	fiveMinutes := max(0, u.CacheWrite-oneHour)
	dollars := c.input*float64(u.InputTokens) +
		c.input*cacheWrite5m*float64(fiveMinutes) +
		c.input*cacheWrite1h*float64(oneHour) +
		c.cacheRead*float64(u.CacheRead) +
		c.output*float64(u.OutputTokens)
	if c.longPrompt > 0 && u.InputTokens+u.CacheRead+fiveMinutes+oneHour > c.longPrompt {
		dollars *= c.longFactor
	}
	if u.Geography == "us" {
		dollars *= usOnly
	}
	return dollars * perToken
}
