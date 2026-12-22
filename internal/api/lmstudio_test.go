package api

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestLMStudioBatchRouting(t *testing.T) {
	var gotAuth, gotAPIKey, gotCookie string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"models":[{"key":"meta/muse-glimmer-1.5","loaded_instances":[{"id":"muse-1","config":{"context_length":8192}}]}]}`)
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAPIKey = r.Header.Get("X-Api-Key")
		gotCookie = r.Header.Get("Cookie")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chat-1","choices":[{"message":{"role":"assistant","content":"bonjour"}}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`)
	})
	lmServer := httptest.NewServer(mux)
	t.Cleanup(lmServer.Close)
	lmURL, err := url.Parse(lmServer.URL)
	if err != nil {
		t.Fatalf("parse LM Studio URL: %v", err)
	}
	anthropicURL, err := url.Parse("http://127.0.0.1:1")
	if err != nil {
		t.Fatalf("parse Anthropic URL: %v", err)
	}
	server := New(Options{
		AnthropicURL: anthropicURL,
		LMStudioURL:  lmURL,
		BatchModel:   "meta/muse-glimmer-1.5",
		Keys:         newKeyStore(t),
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4141/v1/chat/completions", strings.NewReader(`{"model":"orca/batch","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("X-Api-Key", "secret")
	req.Header.Set("Cookie", "session=secret")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got, want := rec.Header().Get(destinationHeader), "lmstudio/meta/muse-glimmer-1.5"; got != want {
		t.Errorf("%s = %q, want %q", destinationHeader, got, want)
	}
	if gotAuth != "" || gotAPIKey != "" || gotCookie != "" {
		t.Errorf("forwarded auth headers: authorization=%q x-api-key=%q cookie=%q, want all empty", gotAuth, gotAPIKey, gotCookie)
	}
}
