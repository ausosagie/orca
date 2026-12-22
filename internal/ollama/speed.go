package ollama

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"
)

// Speed is how quickly a model gets ready to reply.
type Speed struct {
	TokensPerSecond float64 // prompt reading speed
	LoadTime        time.Duration
}

// MeasureSpeed times how long the model takes to load and to read a short prompt.
// Models read long prompts more slowly, so TokensPerSecond is optimistic for
// those.
func (c *Client) MeasureSpeed(ctx context.Context, model string) (Speed, error) {
	// If the model is already loaded, unload it so that loading can be timed.
	unload := map[string]any{"model": model, "keep_alive": 0}
	if err := c.call(ctx, http.MethodPost, "/api/generate", unload, nil); err != nil {
		return Speed{}, fmt.Errorf("unload %q: %w", model, err)
	}
	req := map[string]any{
		"model":   model,
		"prompt":  randomPrompt(500),
		"stream":  false,
		"options": map[string]any{"num_predict": 1},
	}
	// Ollama reports durations in nanoseconds, the unit of time.Duration.
	var resp struct {
		Tokens int           `json:"prompt_eval_count"`
		Read   time.Duration `json:"prompt_eval_duration"`
		Load   time.Duration `json:"load_duration"`
	}
	if err := c.call(ctx, http.MethodPost, "/api/generate", req, &resp); err != nil {
		return Speed{}, fmt.Errorf("time a prompt on %q: %w", model, err)
	}
	if resp.Tokens <= 0 || resp.Read <= 0 {
		return Speed{}, errors.New("no prompt timing in Ollama's reply")
	}
	return Speed{
		TokensPerSecond: float64(resp.Tokens) / resp.Read.Seconds(),
		LoadTime:        resp.Load,
	}, nil
}

// randomPrompt returns a prompt of roughly the given number of words. Random
// words stop Ollama from reusing work cached for an earlier prompt.
func randomPrompt(words int) string {
	vocabulary := strings.Fields("func return error context server node model request stream token cache route budget value string buffer")
	var b strings.Builder
	for range words {
		b.WriteString(vocabulary[rand.IntN(len(vocabulary))])
		b.WriteByte(' ')
	}
	return b.String()
}
