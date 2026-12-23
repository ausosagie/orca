package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	// titleRequest is shaped like the request Claude Code sends to name a
	// session.
	titleRequest = `{"model":"claude-sonnet-5-6", "tools":[], "messages":[], "output_config":{"format":{"type":"json_schema","schema":{"type":"object","required":["title"]}}}}`

	goodTitle = `{"content":[{"type":"text","text":"{\"title\":\"Invoice retries\"}"}],"stop_reason":"end_turn"}`

	goodTitleStream = `event: message_start
data: {"type":"message_start","message":{}}

event: content_block_delta
data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"{\"title\":"}}

event: content_block_delta
data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"\"Invoice retries\"}"}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}

event: message_stop
data: {"type":"message_stop"}

`
)

// startFastOrca runs Orca with a fast model whose speed has been measured, and
// returns its address.
func startFastOrca(t *testing.T, anthropic, ollama *fakeProvider, maxWait time.Duration) string {
	t.Helper()
	return startLoggingFastOrca(t, anthropic, ollama, maxWait, slog.New(slog.DiscardHandler))
}

// startLoggingFastOrca is startFastOrca with a log that the test can read.
func startLoggingFastOrca(t *testing.T, anthropic, ollama *fakeProvider, maxWait time.Duration, logger *slog.Logger) string {
	t.Helper()
	orca := New(Options{
		AnthropicURL:       anthropic.url,
		OllamaURL:          ollama.url,
		Models:             localPool,
		Keys:               newKeyStore(t),
		Logger:             logger,
		ForwardClaudeLogin: true,
		FastModel:          "local",
		MaxWait:            maxWait,
		NoLocalThinking:    true, // must not affect the fast model
	})
	if err := orca.MeasureLocalModels(t.Context()); err != nil {
		t.Fatalf("Measuring the fake local model: %v", err)
	}
	server := httptest.NewServer(orca)
	t.Cleanup(server.Close)
	return server.URL
}

func TestFastRequestAnsweredLocally(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		reply       string
	}{
		{name: "complete_reply", contentType: "application/json", reply: goodTitle},
		{name: "streamed_reply", contentType: "text/event-stream", reply: goodTitleStream},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			anthropic, ollama := newFakeProvider(t), newFakeProvider(t)
			ollama.contentType, ollama.reply = test.contentType, test.reply
			orca := startFastOrca(t, anthropic, ollama, 5*time.Second)

			resp, got := post(t, orca+"/v1/messages", titleRequest, map[string]string{
				classHeader: "auxiliary",
				"X-Api-Key": "secret",
				"Cookie":    "session=secret",
			})

			if resp.StatusCode != http.StatusOK {
				t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusOK)
			}
			if got != test.reply {
				t.Errorf("reply = %q, want %q", got, test.reply)
			}
			if h := resp.Header.Get("Content-Type"); h != test.contentType {
				t.Errorf("Content-Type = %q, want %q", h, test.contentType)
			}
			if n := len(anthropic.received()); n != 0 {
				t.Errorf("Anthropic received %d requests, want 0", n)
			}
			requests := ollama.received()
			if len(requests) != 1 {
				t.Fatalf("Ollama received %d requests, want 1", len(requests))
			}
			for _, name := range []string{"Authorization", "X-Api-Key", "Cookie"} {
				if h := requests[0].header.Get(name); h != "" {
					t.Errorf("Ollama received %s = %q, want it removed", name, h)
				}
			}
			if body := requests[0].body; strings.Contains(body, "reasoning_effort") {
				t.Errorf("Ollama received %s, want no thinking settings", body)
			}
		})
	}
}

func TestFastRequestFallsBackToClaude(t *testing.T) {
	const longWait = 5 * time.Second
	tests := []struct {
		name    string
		class   string
		body    string
		reply   string // from the local model
		stream  bool
		delay   time.Duration
		maxWait time.Duration
	}{
		{
			name:    "main_request",
			class:   "main",
			body:    titleRequest,
			reply:   goodTitle,
			maxWait: longWait,
		},
		{
			name:    "request_with_tools",
			class:   "auxiliary",
			body:    `{"model":"claude-sonnet-5-6", "tools":[{"name":"Bash"}]}`,
			reply:   goodTitle,
			maxWait: longWait,
		},
		{
			name:    "request_with_server_credentials",
			class:   "auxiliary",
			body:    `{"model":"claude-sonnet-5-6", "mcp_servers":[{"authorization_token":"secret"}]}`,
			reply:   goodTitle,
			maxWait: longWait,
		},
		{
			name:    "request_with_image",
			class:   "auxiliary",
			body:    `{"model":"claude-sonnet-5-6", "messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"image"}]}]}`,
			reply:   goodTitle,
			maxWait: longWait,
		},
		{
			name:    "haiku_without_label",
			body:    `{"model":"claude-haiku-5-5", "messages":[]}`,
			reply:   goodTitle,
			maxWait: longWait,
		},
		{
			name:    "text_around_json",
			class:   "auxiliary",
			body:    titleRequest,
			reply:   "{\"content\":[{\"type\":\"text\",\"text\":\"```json\\n{\\\"title\\\":\\\"Invoices\\\"}\\n```\"}],\"stop_reason\":\"end_turn\"}",
			maxWait: longWait,
		},
		{
			name:    "missing_field",
			class:   "auxiliary",
			body:    titleRequest,
			reply:   `{"content":[{"type":"text","text":"{\"name\":\"Invoices\"}"}],"stop_reason":"end_turn"}`,
			maxWait: longWait,
		},
		{
			name:    "empty_reply",
			class:   "auxiliary",
			body:    `{"model":"claude-sonnet-5-6"}`,
			reply:   `{"content":[],"stop_reason":"end_turn"}`,
			maxWait: longWait,
		},
		{
			name:    "reply_cut_short",
			class:   "auxiliary",
			body:    `{"model":"claude-sonnet-5-6"}`,
			reply:   `{"content":[{"type":"text","text":"Invoice re"}],"stop_reason":"max_tokens"}`,
			maxWait: longWait,
		},
		{
			name:    "stream_ends_early",
			class:   "auxiliary",
			body:    titleRequest,
			reply:   `data: {"type":"content_block_delta","delta":{"text":"{\"title\":\"a\"}"}}` + "\n\n",
			stream:  true,
			maxWait: longWait,
		},
		{
			name:    "reply_too_slow",
			class:   "auxiliary",
			body:    titleRequest,
			reply:   goodTitle,
			delay:   longWait,
			maxWait: 300 * time.Millisecond,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			anthropic, ollama := newFakeProvider(t), newFakeProvider(t)
			ollama.reply, ollama.delay = test.reply, test.delay
			if test.stream {
				ollama.contentType = "text/event-stream"
			}
			orca := startFastOrca(t, anthropic, ollama, test.maxWait)

			resp, _ := post(t, orca+"/v1/messages", test.body, map[string]string{classHeader: test.class})

			if got, want := resp.Header.Get(destinationHeader), "anthropic"; got != want {
				t.Errorf("%s = %q, want %q", destinationHeader, got, want)
			}
			requests := anthropic.received()
			if len(requests) != 1 {
				t.Fatalf("Anthropic received %d requests, want 1", len(requests))
			}
			if requests[0].body != test.body {
				t.Errorf("Anthropic received body %s, want %s", requests[0].body, test.body)
			}
		})
	}
}

func TestSkippedLocalReplyIsNotLogged(t *testing.T) {
	const private = "PRIVATE"
	// text returns a complete reply from the local model with this text.
	text := func(s string) string {
		return `{"content":[{"type":"text","text":` + strconv.Quote(s) + `}],"stop_reason":"end_turn"}`
	}
	tests := []struct {
		name        string
		body        string
		status      int // from the local model
		contentType string
		reply       string
		wantReason  string
	}{
		{
			name:       "missing_field",
			body:       `{"model":"claude-sonnet-5-6","output_config":{"format":{"schema":{"required":["PRIVATE_FIELD"]}}}}`,
			reply:      text(`{}`),
			wantReason: "it lacks a required field",
		},
		{
			name:       "unreadable_format",
			body:       `{"model":"claude-sonnet-5-6","output_config":{"format":{"schema":{"required":"PRIVATE"}}}}`,
			reply:      text(`{}`),
			wantReason: "the requested format can't be read",
		},
		// Go's JSON errors quote the character that they stop at.
		{name: "text_is_not_json", body: titleRequest, reply: text("~"), wantReason: "it is not a JSON object"},
		{name: "reply_is_not_json", body: titleRequest, reply: "~", wantReason: "it is not a valid message"},
		{name: "stream_is_not_json", body: titleRequest, contentType: "text/event-stream", reply: "data: ~\n\n", wantReason: "an event that is not valid"},
		{
			name:        "stream_ends_early",
			body:        titleRequest,
			contentType: "text/event-stream",
			reply:       `data: {"type":"content_block_delta","delta":{"text":"PRIVATE"}}` + "\n\n",
			wantReason:  "the stream ended early",
		},
		{
			name:       "output_limit",
			body:       titleRequest,
			reply:      `{"content":[{"type":"text","text":"PRIVATE"}],"stop_reason":"max_tokens"}`,
			wantReason: "max_tokens",
		},
		{
			name:       "unknown_stop_reason",
			body:       titleRequest,
			reply:      `{"content":[{"type":"text","text":"PRIVATE"}],"stop_reason":"PRIVATE_STOP"}`,
			wantReason: "it stopped early",
		},
		{name: "error_status", body: titleRequest, status: http.StatusInternalServerError, reply: "PRIVATE", wantReason: "status 500"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			anthropic, ollama := newFakeProvider(t), newFakeProvider(t)
			ollama.status, ollama.reply = test.status, test.reply
			if test.contentType != "" {
				ollama.contentType = test.contentType
			}
			logs := new(logBuffer)
			orca := startLoggingFastOrca(t, anthropic, ollama, 5*time.Second, slog.New(slog.NewTextHandler(logs, nil)))

			post(t, orca+"/v1/messages", test.body, map[string]string{classHeader: "auxiliary"})

			got := logs.String()
			if !strings.Contains(got, "Local model skipped") || !strings.Contains(got, test.wantReason) {
				t.Errorf("Log = %q, want the local model skipped because %q", got, test.wantReason)
			}
			if strings.Contains(got, private) || strings.Contains(got, "~") {
				t.Errorf("Log = %q, want nothing from the request or reply in it", got)
			}
		})
	}
}

func TestFastRequestSkipsBusyModel(t *testing.T) {
	anthropic, local := newFakeProvider(t), newFakeProvider(t)
	local.reply, local.delay = goodTitle, 10*time.Second
	orca := startFastOrca(t, anthropic, local, 5*time.Second)

	// Keep the local model busy until the end of the test.
	ctx, cancel := context.WithCancel(t.Context())
	batch, err := http.NewRequestWithContext(ctx, http.MethodPost, orca+"/v1/messages", strings.NewReader(`{"model":"orca/batch"}`))
	if err != nil {
		t.Fatalf("Creating batch request: %v", err)
	}
	batchDone := make(chan struct{})
	go func() {
		defer close(batchDone)
		if resp, err := http.DefaultClient.Do(batch); err == nil {
			resp.Body.Close()
			t.Error("Batch request finished early, so the local model was not busy")
		}
	}()
	defer func() {
		cancel()
		<-batchDone
	}()
	for start := time.Now(); len(local.received()) == 0; time.Sleep(time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("Batch request did not reach the local model")
		}
	}

	resp, _ := post(t, orca+"/v1/messages", titleRequest, map[string]string{classHeader: "auxiliary"})

	if got, want := resp.Header.Get(destinationHeader), "anthropic"; got != want {
		t.Errorf("%s = %q, want %q", destinationHeader, got, want)
	}
	if n := len(local.received()); n != 1 {
		t.Errorf("Ollama received %d requests, want only the batch request", n)
	}
}

func TestReloadCountsTowardsWait(t *testing.T) {
	// The model takes 10s to load. Another app then loads it with a different
	// context, so Ollama has to load it again.
	var measured atomic.Bool
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/generate":
			writeReply(t, w, `{"prompt_eval_count":500,"prompt_eval_duration":1000000000,"load_duration":10000000000}`)
		case r.URL.Path == "/api/ps" && measured.Load():
			writeReply(t, w, `{"models":[{"name":"local:latest","context_length":9000}]}`)
		case r.URL.Path == "/api/ps":
			writeReply(t, w, `{"models":[{"name":"local:latest","context_length":1000}]}`)
		default:
			t.Errorf("Ollama received a request for %s, want Claude to answer", r.URL.Path)
		}
	}))
	t.Cleanup(ollama.Close)
	anthropic := newFakeProvider(t)
	orca := startFastOrca(t, anthropic, &fakeProvider{url: mustParseURL(t, ollama.URL)}, 5*time.Second)
	measured.Store(true)

	post(t, orca+"/v1/messages", titleRequest, map[string]string{classHeader: "auxiliary"})

	if n := len(anthropic.received()); n != 1 {
		t.Errorf("Anthropic received %d requests, want 1", n)
	}
}

func TestFastModelIsOffByDefault(t *testing.T) {
	anthropic, ollama := newFakeProvider(t), newFakeProvider(t)
	ollama.reply = goodTitle
	orca := startOrca(t, anthropic.url, ollama.url, true)

	post(t, orca+"/v1/messages", titleRequest, map[string]string{classHeader: "auxiliary"})

	if n := len(anthropic.received()); n != 1 {
		t.Errorf("Anthropic received %d requests, want 1", n)
	}
	if n := len(ollama.received()); n != 0 {
		t.Errorf("Ollama received %d requests, want 0", n)
	}
}
