package api

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ausosagie/orca/internal/router"
)

// A broken server can repeat the prompt in places that Go quotes in its errors.
func TestBrokenRepliesAreNotQuotedInTheLog(t *testing.T) {
	const secret = "ZEBRASECRET"
	for _, test := range []struct {
		name, reply string // with ECHO for the text of the request
		wantLog     string
	}{
		{name: "not_http", reply: "ECHO\r\n\r\n", wantLog: "not valid HTTP"},
		{name: "status", reply: "HTTP/1.1 ECHO\r\n\r\n", wantLog: "not valid HTTP"},
		{name: "redirect", reply: "HTTP/1.1 302 ECHO\r\nLocation: /elsewhere\r\nConnection: close\r\nContent-Length: 0\r\n\r\n", wantLog: "unexpected redirect"},
		{name: "header", reply: "HTTP/1.1 200 OK\r\nECHO\r\n\r\n", wantLog: "not valid HTTP"},
		{name: "trailer", reply: "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n1\r\nx\r\n0\r\nECHO\r\n\r\n", wantLog: "A reply broke off"},
		{name: "closed", reply: "", wantLog: "closed early"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("Fake server could not read the request: %v", err)
				}
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Errorf("Hijack: %v", err)
					return
				}
				defer conn.Close()
				if !strings.Contains(string(body), secret) {
					// Orca is asking about the model.
					const list = `{"models":[{"name":"local:latest","context_length":1000}],"prompt_eval_count":500,"prompt_eval_duration":1000000000}`
					io.WriteString(conn, "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n"+list) // a failure shows up in the log
					return
				}
				io.WriteString(conn, strings.ReplaceAll(test.reply, "ECHO", string(body)))
			}))
			t.Cleanup(server.Close)
			address := mustParseURL(t, server.URL)
			logs := new(logBuffer)
			orca := New(Options{
				AnthropicURL: address,
				OllamaURL:    address,
				Models:       []router.Model{{Name: "local", Provider: router.Ollama, Tier: router.TierLow}},
				Keys:         newKeyStore(t),
				Logger:       slog.New(slog.NewTextHandler(logs, nil)),
				FastModel:    "local",
				MaxWait:      5 * time.Second,
			})
			if err := orca.MeasureLocalModels(t.Context()); err != nil {
				t.Fatalf("Measuring the fake local model: %v", err)
			}
			for _, request := range []struct{ name, model, class string }{
				{name: "local", model: "orca/low"},
				{name: "anthropic", model: "claude-opus-5-6"},
				{name: "fast", model: "claude-haiku-5-5", class: sideClass},
			} {
				body := `{"model":"` + request.model + `","max_tokens":10,"messages":[{"role":"user","content":"` + secret + `"}]}`
				req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:4141/v1/messages", strings.NewReader(body))
				req.Header.Set("X-Api-Key", "own-key")
				req.Header.Set(classHeader, request.class)
				before := len(logs.String())
				orca.ServeHTTP(httptest.NewRecorder(), req)
				if got := logs.String()[before:]; !strings.Contains(got, test.wantLog) {
					t.Errorf("%s: log = %q, want %q in it", request.name, got, test.wantLog)
				}
			}
			if strings.Contains(logs.String(), secret) {
				t.Errorf("The log has text from the prompt in it:\n%s", logs)
			}
		})
	}
}

// Text left over from a reply to one app must not be read as an answer to Orca.
func TestPromptsHaveTheirOwnConnections(t *testing.T) {
	var mu sync.Mutex
	prompts, questions := make(map[string]bool), make(map[string]bool) // by the address of the connection
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/api/") {
			questions[r.RemoteAddr] = true
			io.WriteString(w, `{"models":[{"name":"local:latest","context_length":1000}]}`) // a failure shows up in the reply
			return
		}
		prompts[r.RemoteAddr] = true
		replyWith(http.StatusOK, "application/json", localReplyText)(w, r)
	}))
	defer server.Close()
	orca := startAutoOrca(t, false, func(o *Options) { o.OllamaURL = mustParseURL(t, server.URL) })
	for range 3 {
		if got := orca.ask(t, chatAs("orca/batch")); got != "local" {
			t.Fatalf("Answered by %s, want local", got)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(prompts) == 0 || len(questions) == 0 {
		t.Fatalf("Connections = %d for prompts and %d for questions, want some of each", len(prompts), len(questions))
	}
	for address := range prompts {
		if questions[address] {
			t.Error("Orca asked a question over a connection that had carried a prompt")
		}
	}
}
