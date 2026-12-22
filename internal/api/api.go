// Package api serves the HTTP endpoints that apps connect to, and forwards each
// request to the model that should answer it.
package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/ausosagie/orca/internal/ollama"
)

const (
	// batchName is the model name apps use for background work.
	batchName = "orca/batch"
	// claudePrefix starts the name of every model that Anthropic serves. Orca
	// refuses names it doesn't recognize, so that a mistyped local model never
	// sends a private prompt to the cloud.
	claudePrefix = "claude-"
	// destinationHeader tells the app which model answered.
	destinationHeader = "X-Orca-Destination"
)

// Options configures a Server. Every field except ForwardClaudeLogin is
// required.
type Options struct {
	AnthropicURL *url.URL
	OllamaURL    *url.URL
	BatchModel   string // Ollama model that serves orca/batch
	Logger       *slog.Logger

	// ForwardClaudeLogin allows requests signed in with a Claude account, and
	// not an API key, to be passed on to Anthropic. The sign-in is never stored
	// or logged.
	ForwardClaudeLogin bool
}

// Server is an http.Handler that routes requests to models. It is safe for
// concurrent use.
type Server struct {
	mux          *http.ServeMux
	anthropic    *httputil.ReverseProxy
	local        *httputil.ReverseProxy
	ollama       *ollama.Client
	batchModel   string
	forwardLogin bool
	logger       *slog.Logger
}

// New returns a Server configured by opts.
func New(opts Options) *Server {
	s := &Server{
		mux:          http.NewServeMux(),
		ollama:       ollama.New(opts.OllamaURL),
		batchModel:   opts.BatchModel,
		forwardLogin: opts.ForwardClaudeLogin,
		logger:       opts.Logger,
	}
	s.anthropic = s.newProxy(opts.AnthropicURL, "anthropic")
	// Ollama never needs the app's credentials, so they stop here.
	s.local = s.newProxy(opts.OllamaURL, "ollama/"+opts.BatchModel, "Authorization", "X-Api-Key", "Cookie")

	s.mux.HandleFunc("POST /v1/messages", s.serveMessages)
	s.mux.HandleFunc("POST /v1/messages/count_tokens", s.serveCountTokens)
	s.mux.HandleFunc("POST /v1/chat/completions", s.serveChatCompletions)
	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// serveMessages handles requests in Anthropic's format.
func (s *Server) serveMessages(w http.ResponseWriter, r *http.Request) {
	body, model, err := readRequest(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	switch {
	case model == batchName:
		s.sendToOllama(w, r, body)
	case strings.HasPrefix(model, claudePrefix):
		s.sendToAnthropic(w, r)
	default:
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("unknown model %q, available: %s and Claude models", model, batchName))
	}
}

// serveCountTokens handles token counting in Anthropic's format. Only prompts
// for Claude may reach Anthropic, even to be counted.
func (s *Server) serveCountTokens(w http.ResponseWriter, r *http.Request) {
	_, model, err := readRequest(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if !strings.HasPrefix(model, claudePrefix) {
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("token counting is not available for %q", model))
		return
	}
	s.sendToAnthropic(w, r)
}

// serveChatCompletions handles requests in OpenAI's format.
func (s *Server) serveChatCompletions(w http.ResponseWriter, r *http.Request) {
	body, model, err := readRequest(r)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if model != batchName {
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("model %q is not available here, available: %s", model, batchName))
		return
	}
	s.sendToOllama(w, r, body)
}

// sendToAnthropic forwards a request exactly as received.
func (s *Server) sendToAnthropic(w http.ResponseWriter, r *http.Request) {
	if usesClaudeLogin(r.Header) && !s.forwardLogin {
		writeError(w, r, http.StatusForbidden, "this request is signed in with a Claude account, start Orca with -forward_claude_login to allow that")
		return
	}
	s.logger.Info("Routing request", "path", r.URL.Path, "to", "anthropic", "class", r.Header.Get("X-Claude-Code-Request-Class"))
	s.anthropic.ServeHTTP(w, r)
}

// sendToOllama sends a request to the batch model, after checking that the
// whole prompt fits. Ollama would otherwise cut it short without saying so.
func (s *Server) sendToOllama(w http.ResponseWriter, r *http.Request, body []byte) {
	contextTokens, err := s.ollama.ContextLength(r.Context(), s.batchModel)
	if r.Context().Err() != nil {
		return // the app disconnected, so nobody is waiting for a reply
	}
	if err != nil {
		s.logger.Error("Checking the local model", "error", err)
		writeError(w, r, http.StatusBadGateway, "local model unavailable: "+err.Error())
		return
	}
	// Keep a quarter of the context free for the reply.
	promptTokens, maxTokens := estimatedTokens(body), contextTokens*3/4
	if promptTokens > maxTokens {
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("prompt is too long: about %d tokens > %d maximum", promptTokens, maxTokens))
		return
	}

	body, err = withModel(body, s.batchModel)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, err.Error())
		return
	}
	setBody(r, body)
	s.logger.Info("Routing request", "path", r.URL.Path, "to", "ollama", "model", s.batchModel, "estimated_tokens", promptTokens)
	s.local.ServeHTTP(w, r)
}

// newProxy returns a proxy that forwards requests to target, leaving out the
// named request headers. ReverseProxy passes streamed replies on immediately.
func (s *Server) newProxy(target *url.URL, destination string, withoutHeaders ...string) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			for _, name := range withoutHeaders {
				pr.Out.Header.Del(name)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Set(destinationHeader, destination)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() != nil {
				return // the app disconnected, so nobody is waiting for a reply
			}
			s.logger.Error("Forwarding request", "to", destination, "error", err)
			writeError(w, r, http.StatusBadGateway, "could not reach "+destination)
		},
	}
}

// readRequest returns a request's body and the model it asks for. The body can
// still be forwarded afterwards.
func readRequest(r *http.Request) (body []byte, model string, err error) {
	body, err = io.ReadAll(r.Body)
	if err != nil {
		return nil, "", fmt.Errorf("read request body: %w", err)
	}
	setBody(r, body)

	// Decoding into a struct would also accept "Model", which providers may read
	// differently from Orca. Map keys must match exactly.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, "", fmt.Errorf("request body is not a valid JSON object: %w", err)
	}
	if err := json.Unmarshal(fields["model"], &model); err != nil || model == "" {
		return nil, "", errors.New("request does not name a model")
	}
	return body, model, nil
}

func setBody(r *http.Request, body []byte) {
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
}

// withModel returns a copy of a JSON request body that asks for another model.
// Every other field keeps its value.
func withModel(body []byte, model string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	name, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	// Ollama ignores case in field names, so "Model" could override the choice.
	for field := range fields {
		if strings.EqualFold(field, "model") {
			delete(fields, field)
		}
	}
	fields["model"] = name
	return json.Marshal(fields)
}

// estimatedTokens returns a deliberately high guess at a request's size. English
// text averages about four bytes per token, but code and other languages use
// fewer.
func estimatedTokens(body []byte) int {
	return len(body) / 3
}

// usesClaudeLogin reports whether a request is signed in with a Claude account.
// Those requests carry an OAuth beta value.
func usesClaudeLogin(h http.Header) bool {
	return h.Get("Authorization") != "" && strings.Contains(strings.Join(h.Values("Anthropic-Beta"), ","), "oauth")
}
