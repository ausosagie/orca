package prices

// Gemini has Google's prices for one Gemini model, in US dollars for a million
// tokens. All prompt lengths cost the same.
type Gemini struct {
	input, output, cacheRead float64
	// cacheWrites says whether Google charges extra for prompts that it caches.
	cacheWrites bool
}

// geminiCacheWrite is the price of storing input, relative to reading it.
const geminiCacheWrite = 1.25

// geminiContext is the context size of every model in geminiModels, from their pages
// at https://ai.google.dev/gemini-api/docs/models on 2026-12-22. For Gemini 3 models
// it is the limit for the prompt alone.
const geminiContext = 1_048_576

// geminiModels has the paid prices from
// https://ai.google.dev/gemini-api/docs/pricing on 2026-12-22. Google has no API
// for them, so new models must be added here.
//
// Two prices only apply from January 2027, and are used early because they are
// the higher ones: Gemini 3.6 and 3.8 Flash cost half as much until then, and
// Gemini 4 models have no charge for storing input until January 12.
var geminiModels = map[string]Gemini{
	"gemini-4-carbon":       {input: 4, output: 20, cacheRead: 0.20, cacheWrites: true},
	"gemini-4-neon":         {input: 3, output: 15, cacheRead: 0.15, cacheWrites: true},
	"gemini-4-hydrogen":     {input: 1.50, output: 7.50, cacheRead: 0.075, cacheWrites: true},
	"gemini-helium":         {input: 1.50, output: 7.50, cacheRead: 0.075, cacheWrites: true},
	"gemini-3.8-flash":      {input: 1.50, output: 7.50, cacheRead: 0.15},
	"gemini-3.6-flash":      {input: 1.50, output: 7.50, cacheRead: 0.15},
	"gemini-3.5-flash-lite": {input: 0.30, output: 2.50, cacheRead: 0.03},
	"gemini-3.1-flash-lite": {input: 0.25, output: 1.50, cacheRead: 0.025},
}

// GeminiModel returns the prices of a Gemini model, if Orca knows them.
func GeminiModel(name string) (Gemini, bool) {
	g, ok := geminiModels[name]
	return g, ok
}

// newInput returns the price of input that wasn't cached. Google doesn't report
// how much of it was stored, so this assumes all of it.
func (g Gemini) newInput() float64 {
	if g.cacheWrites {
		return g.input * geminiCacheWrite
	}
	return g.input
}

// Rates returns the highest prices that can apply to g. MaxOutput isn't set,
// because Orca only pays for requests that say how much output they want.
func (g Gemini) Rates() Rates {
	return Rates{Prompt: g.input * perToken, Input: g.newInput() * perToken, Output: g.output * perToken, Context: geminiContext}
}

// GeminiUsage is what Google reports about a finished request.
type GeminiUsage struct {
	Prompt     int `json:"promptTokenCount"`        // including Cached
	Cached     int `json:"cachedContentTokenCount"` // read from the cache
	ToolPrompt int `json:"toolUsePromptTokenCount"` // input that tools added
	Reply      int `json:"candidatesTokenCount"`    // not counting Thoughts
	Thoughts   int `json:"thoughtsTokenCount"`
}

// Cost returns the highest price that a finished request can have, in US dollars.
func (g Gemini) Cost(u GeminiUsage) float64 {
	dollars := g.newInput()*float64(u.Prompt-u.Cached+u.ToolPrompt) +
		g.cacheRead*float64(u.Cached) +
		g.output*float64(u.Reply+u.Thoughts)
	return dollars * perToken
}
