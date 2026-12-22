package api

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ausosagie/orca/internal/keys"
	"github.com/ausosagie/orca/internal/usage"
)

func TestLMStudioBatchRouting(t *testing.T) {
	var gotAuth, gotAPIKey, gotCookie, gotModel string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"models":[{"key":"meta/muse-glimmer-1.5","loaded_instances":[{"id":"muse-1","config":{"context_length":8192}},{"id":"muse-2","config":{"context_length":1024}}]}]}`)
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAPIKey = r.Header.Get("X-Api-Key")
		gotCookie = r.Header.Get("Cookie")
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode forwarded request: %v", err)
		}
		gotModel = body.Model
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
	usageDir := t.TempDir()
	server := New(Options{
		AnthropicURL: anthropicURL,
		LMStudioURL:  lmURL,
		BatchModel:   "meta/muse-glimmer-1.5",
		Keys:         newKeyStore(t),
		Usage:        usage.NewLog(usageDir),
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
	if gotModel != "muse-1" {
		t.Errorf("forwarded model = %q, want checked instance ID %q", gotModel, "muse-1")
	}
	if gotAuth != "" || gotAPIKey != "" || gotCookie != "" {
		t.Errorf("forwarded auth headers: authorization=%q x-api-key=%q cookie=%q, want all empty", gotAuth, gotAPIKey, gotCookie)
	}
	records, damaged, err := usage.Read(usageDir, time.Now().UTC().Format("2006-01"))
	if err != nil {
		t.Fatalf("read usage log: %v", err)
	}
	if damaged != 0 || len(records) != 1 {
		t.Fatalf("usage records = %d (damaged %d), want 1", len(records), damaged)
	}
	if records[0].Provider != "lmstudio" || records[0].Model != "meta/muse-glimmer-1.5" {
		t.Errorf("usage record = %+v, want provider lmstudio and model meta/muse-glimmer-1.5", records[0])
	}
}

func TestLMStudioPromptTooLong(t *testing.T) {
	var forwarded atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"models":[{"key":"meta/muse-glimmer-1.5","loaded_instances":[{"id":"muse-1","config":{"context_length":100}}]}]}`)
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		forwarded.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	lmServer := httptest.NewServer(mux)
	t.Cleanup(lmServer.Close)
	server := New(Options{
		AnthropicURL: mustParseURL(t, "http://127.0.0.1:1"),
		LMStudioURL:  mustParseURL(t, lmServer.URL),
		BatchModel:   "meta/muse-glimmer-1.5",
		Keys:         newKeyStore(t),
		Logger:       slog.New(slog.DiscardHandler),
	})

	longPrompt := strings.Repeat("word ", 400)
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4141/v1/chat/completions", strings.NewReader(`{"model":"orca/batch","messages":[{"role":"user","content":"`+longPrompt+`"}]}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d (body: %s)", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "too long") {
		t.Errorf("body = %q, want it to mention too long", rec.Body.String())
	}
	if forwarded.Load() != 0 {
		t.Errorf("LM Studio received %d requests, want 0", forwarded.Load())
	}
}

func TestLMStudioRefusesLocalOnlyKey(t *testing.T) {
	var forwarded atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"models":[{"key":"meta/muse-glimmer-1.5","loaded_instances":[{"id":"muse-1","config":{"context_length":8192}}]}]}`)
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		forwarded.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	lmServer := httptest.NewServer(mux)
	t.Cleanup(lmServer.Close)

	store := keys.NewStore(filepath.Join(t.TempDir(), "keys.json"))
	localKey, err := store.Create("private", false)
	if err != nil {
		t.Fatal(err)
	}
	server := New(Options{
		AnthropicURL: mustParseURL(t, "http://127.0.0.1:1"),
		LMStudioURL:  mustParseURL(t, lmServer.URL),
		BatchModel:   "meta/muse-glimmer-1.5",
		Keys:         store,
		Logger:       slog.New(slog.DiscardHandler),
	})

	for _, model := range []string{"orca/batch", "orca/auto"} {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4141/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"secret"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+localKey)
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: status = %d, want %d (body: %s)", model, rec.Code, http.StatusForbidden, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "local-only") {
			t.Errorf("%s: body = %q, want it to mention local-only", model, rec.Body.String())
		}
	}
	if forwarded.Load() != 0 {
		t.Errorf("LM Studio received %d requests, want 0", forwarded.Load())
	}
}

func TestLMStudioFastModelAndReloadedContext(t *testing.T) {
	var ctxLen atomic.Int32
	ctxLen.Store(10_000)
	var gotModel atomic.Value

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/models", func(w http.ResponseWriter, r *http.Request) {
		n := ctxLen.Load()
		body := `{"models":[{"key":"liquid/lfm2.5-1.2b","loaded_instances":[{"id":"lfm-inst-1","config":{"context_length":` + strconv.Itoa(int(n)) + `}}]}]}`
		_, _ = io.WriteString(w, body)
	})
	mux.HandleFunc("POST /api/v1/chat", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"stats":{"input_tokens":500,"time_to_first_token_seconds":1.0}}`)
	})
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode fast request: %v", err)
		}
		gotModel.Store(body.Model)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, goodTitle)
	})
	lmServer := httptest.NewServer(mux)
	t.Cleanup(lmServer.Close)
	anthropic := newFakeProvider(t)
	usageDir := t.TempDir()
	server := New(Options{
		AnthropicURL:       anthropic.url,
		LMStudioURL:        mustParseURL(t, lmServer.URL),
		BatchModel:         "liquid/lfm2.5-1.2b",
		FastModel:          "liquid/lfm2.5-1.2b",
		MaxWait:            5 * time.Second,
		ForwardClaudeLogin: true,
		Keys:               newKeyStore(t),
		Usage:              usage.NewLog(usageDir),
		Logger:             slog.New(slog.DiscardHandler),
	})
	if err := server.MeasureLocalModels(t.Context()); err != nil {
		t.Fatalf("MeasureLocalModels: %v", err)
	}
	orca := httptest.NewServer(server)
	t.Cleanup(orca.Close)

	// First request fits and goes to LM Studio's checked instance ID.
	resp, _ := post(t, orca.URL+"/v1/messages", titleRequest, map[string]string{classHeader: "auxiliary"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if got, want := resp.Header.Get(destinationHeader), "lmstudio/liquid/lfm2.5-1.2b"; got != want {
		t.Errorf("%s = %q, want %q", destinationHeader, got, want)
	}
	if model, _ := gotModel.Load().(string); model != "lfm-inst-1" {
		t.Errorf("fast request model = %q, want checked instance ID %q", model, "lfm-inst-1")
	}
	records, _, err := usage.Read(usageDir, time.Now().UTC().Format("2006-01"))
	if err != nil {
		t.Fatalf("read usage log: %v", err)
	}
	if len(records) != 1 || records[0].Provider != "lmstudio" {
		t.Errorf("usage records = %+v, want 1 record with provider lmstudio", records)
	}

	// Reload the model with a smaller context length than when it was measured.
	ctxLen.Store(10)
	resp, _ = post(t, orca.URL+"/v1/messages", titleRequest, map[string]string{classHeader: "auxiliary"})
	if got, want := resp.Header.Get(destinationHeader), "anthropic"; got != want {
		t.Errorf("after smaller reload, %s = %q, want %q", destinationHeader, got, want)
	}
	if n := len(anthropic.received()); n != 1 {
		t.Errorf("Anthropic received %d requests, want 1", n)
	}
}
