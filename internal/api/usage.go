package api

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httputil"
	"strings"
	"time"

	"github.com/ausosagie/orca/internal/spending"
	"github.com/ausosagie/orca/internal/usage"
)

// forward sends a request that Orca doesn't pay for through proxy, and records
// it as rec. The app receives the reply unchanged.
func (s *Server) forward(w http.ResponseWriter, r *http.Request, proxy *httputil.ReverseProxy, rec usage.Record) {
	rec.Time = time.Now()
	m := &meter{done: func() {}}
	// The proxy panics if the app disconnects, so this can't just come last.
	defer func() { s.record(rec, m, nil) }()
	m.attach(proxy).ServeHTTP(w, r)
}

// record saves what is known about a request once its reply has ended. A failure
// is only logged, because the app's reply matters more.
func (s *Server) record(rec usage.Record, m *meter, cost *spending.Amount) {
	if s.usage == nil {
		return
	}
	rec.Seconds = time.Since(rec.Time).Seconds()
	rec.Status = m.status
	rec.Cost = cost
	if tokens, known := m.tokens(); known {
		rec.Tokens = &tokens
	}
	if err := s.usage.Add(rec); err != nil {
		s.logger.Error("Recording usage", "error", err)
	}
}

// meterReply returns a meter that has read a complete reply.
func meterReply(reply *localReply) *meter {
	m := &meter{
		done:   func() {},
		body:   io.NopCloser(bytes.NewReader(reply.body)),
		status: http.StatusOK,
		stream: strings.HasPrefix(reply.contentType, "text/event-stream"),
		left:   -1,
	}
	_, _ = io.Copy(io.Discard, m) // reading from memory can't fail
	return m
}

// tokenReport is a provider's report of the tokens it used, in any API format.
type tokenReport struct {
	// Anthropic's format. The three input fields don't overlap.
	Input      int64 `json:"input_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
	CacheWrite int64 `json:"cache_creation_input_tokens"`
	Output     int64 `json:"output_tokens"`

	// OpenAI's format. The prompt includes what was cached.
	Prompt        int64 `json:"prompt_tokens"`
	PromptDetails struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	Completion int64 `json:"completion_tokens"`

	// Gemini's format. The prompt includes what was cached, and the reply doesn't
	// include thoughts.
	GeminiPrompt     int64 `json:"promptTokenCount"`
	GeminiCached     int64 `json:"cachedContentTokenCount"`
	GeminiToolPrompt int64 `json:"toolUsePromptTokenCount"`
	GeminiReply      int64 `json:"candidatesTokenCount"`
	GeminiThoughts   int64 `json:"thoughtsTokenCount"`
}

// total combines the formats, of which a report uses only one.
func (t tokenReport) total() usage.Tokens {
	return usage.Tokens{
		Input:  t.Input + t.CacheRead + t.CacheWrite + t.Prompt + t.GeminiPrompt + t.GeminiToolPrompt,
		Cached: t.CacheRead + t.PromptDetails.Cached + t.GeminiCached,
		Output: t.Output + t.Completion + t.GeminiReply + t.GeminiThoughts,
	}
}
