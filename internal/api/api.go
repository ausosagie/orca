// Package api serves the HTTP endpoints that apps connect to, and forwards each
// request to the model that should answer it.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ausosagie/orca/internal/ollama"
	"github.com/ausosagie/orca/internal/router"
)

const (
	// claudePrefix starts the name of every model that Anthropic serves. Orca
	// refuses names it doesn't recognize, so that a mistyped local model never
	// sends a private prompt to the cloud.
	claudePrefix = "claude-"
	// destinationHeader tells the app which model answered.
	destinationHeader = "X-Orca-Destination"
	// classHeader is Claude Code's label for the kind of request.
	classHeader = "X-Claude-Code-Request-Class"
)

// Options configures a Server. AnthropicURL, OllamaURL, BatchModel and Logger
// are required.
type Options struct {
	AnthropicURL *url.URL
	OllamaURL    *url.URL
	BatchModel   string // Ollama model that serves orca/batch
	Logger       *slog.Logger

	// ForwardClaudeLogin allows requests signed in with a Claude account, and
	// not an API key, to be passed on to Anthropic. The sign-in is never stored
	// or logged.
	ForwardClaudeLogin bool

	// FastModel is an Ollama model that answers Claude Code's side requests,
	// such as naming a session, when it can do so within MaxWait. Claude answers
	// the rest. If FastModel is empty or MaxWait is zero, Claude answers them all.
	FastModel string
	MaxWait   time.Duration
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

	fast          *fastModel   // nil if side requests always go to Claude
	localRequests atomic.Int32 // requests that local models are working on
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

	if opts.FastModel != "" {
		s.fast = &fastModel{
			name:    opts.FastModel,
			maxWait: opts.MaxWait,
			url:     opts.OllamaURL.JoinPath("/v1/messages"),
			ollama:  s.ollama,
		}
	}

	s.mux.HandleFunc("POST /v1/messages", s.serveMessages)
	s.mux.HandleFunc("POST /v1/messages/count_tokens", s.serveCountTokens)
	s.mux.HandleFunc("POST /v1/chat/completions", s.serveChatCompletions)
	return s
}

// MeasureLocalModels times the local models, which can take several seconds.
// The Server works before and during the call, but doesn't use the fast model
// until its speed is known.
func (s *Server) MeasureLocalModels(ctx context.Context) error {
	if s.fast == nil {
		return nil
	}
	return s.fast.measure(ctx)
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
	case model == router.BatchModel:
		s.sendToOllama(w, r, body)
	case strings.HasPrefix(model, claudePrefix):
		if s.answerFast(w, r, body, model) {
			return
		}
		if r.Context().Err() != nil {
			return // the app disconnected, so nobody is waiting for a reply
		}
		s.sendToAnthropic(w, r)
	default:
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("unknown model %q, available: %s and Claude models", model, router.BatchModel))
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
	if model != router.BatchModel {
		writeError(w, r, http.StatusBadRequest, fmt.Sprintf("model %q is not available here, available: %s", model, router.BatchModel))
		return
	}
	s.sendToOllama(w, r, body)
}

// answerFast answers a small side request with the local model. It reports
// false, without replying, if Claude should answer instead.
func (s *Server) answerFast(w http.ResponseWriter, r *http.Request, body []byte, model string) bool {
	if s.fast == nil {
		return false
	}
	req := router.Request{
		Model:    model,
		Class:    r.Header.Get(classHeader),
		TextOnly: isTextOnly(body),
		Tokens:   estimatedTokens(body),
	}
	if req.Role() != router.RoleFast {
		return false
	}

	busy := s.localRequests.Add(1) > 1
	defer s.localRequests.Add(-1)
	start := time.Now()
	reply, err := s.fast.answer(r.Context(), req, body, busy)
	elapsed := time.Since(start).Round(time.Millisecond)
	if err != nil {
		s.logger.Info("Local model skipped", "role", router.RoleFast, "model", s.fast.name, "reason", err, "after", elapsed)
		return false
	}
	s.logger.Info("Request answered", "role", router.RoleFast, "by", "ollama", "model", s.fast.name, "took", elapsed)
	w.Header().Set("Content-Type", reply.contentType)
	w.Header().Set(destinationHeader, "ollama/"+s.fast.name)
	if _, err := w.Write(reply.body); err != nil {
		s.logger.Info("App disconnected before the reply was sent", "error", err)
	}
	return true
}

// sendToAnthropic forwards a request exactly as received.
func (s *Server) sendToAnthropic(w http.ResponseWriter, r *http.Request) {
	if usesClaudeLogin(r.Header) && !s.forwardLogin {
		writeError(w, r, http.StatusForbidden, "this request is signed in with a Claude account, start Orca with -forward_claude_login to allow that")
		return
	}
	s.logger.Info("Routing request", "path", r.URL.Path, "to", "anthropic", "class", r.Header.Get(classHeader))
	s.anthropic.ServeHTTP(w, r)
}

// sendToOllama sends a request to the batch model, after checking that the
// whole prompt fits. Ollama would otherwise cut it short without saying so.
func (s *Server) sendToOllama(w http.ResponseWriter, r *http.Request, body []byte) {
	s.localRequests.Add(1)
	defer s.localRequests.Add(-1)

	contextTokens, err := s.ollama.ContextLength(r.Context(), s.batchModel)
	if r.Context().Err() != nil {
		return // the app disconnected, so nobody is waiting for a reply
	}
	if err != nil {
		s.logger.Error("Checking the local model", "error", err)
		writeError(w, r, http.StatusBadGateway, "local model unavailable: "+err.Error())
		return
	}
	promptTokens := estimatedTokens(body)
	maxTokens := router.LocalModel{ContextTokens: contextTokens}.MaxPromptTokens()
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

// isTextOnly reports whether a request in Anthropic's format has nothing but
// text in it. Tools and connected servers are excluded because local models may
// not support them, and because their settings can contain credentials.
func isTextOnly(body []byte) bool {
	var req struct {
		Tools      []json.RawMessage `json:"tools"`
		MCPServers []json.RawMessage `json:"mcp_servers"`
		Messages   []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return false
	}
	if len(req.Tools) > 0 || len(req.MCPServers) > 0 {
		return false
	}
	for _, message := range req.Messages {
		var text string
		if err := json.Unmarshal(message.Content, &text); err == nil {
			continue // content can be a plain string instead of blocks
		}
		var blocks []struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(message.Content, &blocks); err != nil {
			return false
		}
		for _, block := range blocks {
			if block.Type != "text" {
				return false
			}
		}
	}
	return true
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
