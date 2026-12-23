package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ausosagie/orca/internal/keys"
	"github.com/ausosagie/orca/internal/router"
)

// localPool has only the fake model of a fakeProvider.
var localPool = []router.Model{{Name: "local", Provider: router.Ollama, Tier: router.TierMedium}}

// received is a request that reached a fake provider.
type received struct {
	uri    string
	header http.Header
	body   string
}

// fakeProvider stands in for Anthropic or Ollama and records what it is sent.
// Tests may change how it replies before sending it requests.
type fakeProvider struct {
	url         *url.URL
	contentType string
	status      int // 200 if 0
	reply       string
	delay       time.Duration // time to wait before replying

	mu       sync.Mutex
	requests []received
}

func newFakeProvider(t *testing.T) *fakeProvider {
	t.Helper()
	p := &fakeProvider{contentType: "application/json", reply: `{"ok":true}`}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ps":
			writeReply(t, w, `{"models":[{"name":"local:latest","context_length":1000}]}`)
			return
		case "/api/generate": // a speed test: 500 tokens in one second
			writeReply(t, w, `{"prompt_eval_count":500,"prompt_eval_duration":1000000000}`)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("Fake provider could not read the request body: %v", err)
		}
		p.mu.Lock()
		p.requests = append(p.requests, received{uri: r.RequestURI, header: r.Header, body: string(body)})
		p.mu.Unlock()

		select {
		case <-time.After(p.delay):
		case <-r.Context().Done():
			return // Orca stopped waiting
		}
		w.Header().Set("Content-Type", p.contentType)
		if p.status != 0 {
			w.WriteHeader(p.status)
		}
		writeReply(t, w, p.reply)
	}))
	t.Cleanup(server.Close)
	p.url = mustParseURL(t, server.URL)
	return p
}

// received returns the requests so far, not counting questions about models.
func (p *fakeProvider) received() []received {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests
}

// writeReply sends a fake provider's reply.
func writeReply(t *testing.T, w io.Writer, reply string) {
	t.Helper()
	if _, err := io.WriteString(w, reply); err != nil {
		t.Errorf("Fake provider could not reply: %v", err)
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("Parsing test server URL: %v", err)
	}
	return u
}

// newKeyStore returns a store with no app keys in it.
func newKeyStore(t *testing.T) *keys.Store {
	t.Helper()
	return keys.NewStore(filepath.Join(t.TempDir(), "keys.json"))
}

// startOrca runs Orca on a test server and returns its address.
func startOrca(t *testing.T, anthropic, ollama *url.URL, forwardLogin bool) string {
	t.Helper()
	server := httptest.NewServer(New(Options{
		AnthropicURL:       anthropic,
		OllamaURL:          ollama,
		Models:             localPool,
		Keys:               newKeyStore(t),
		ForwardClaudeLogin: forwardLogin,
		Logger:             slog.New(slog.DiscardHandler),
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// post sends a request that carries a credential, and returns the response and
// its body.
func post(t *testing.T, address, body string, header map[string]string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, address, strings.NewReader(body))
	if err != nil {
		t.Fatalf("Creating request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer secret")
	for name, value := range header {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Sending request: %v", err)
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("Reading response: %v", err)
	}
	return resp, string(reply)
}

func TestClaudeRequestIsForwardedUnchanged(t *testing.T) {
	anthropic, ollama := newFakeProvider(t), newFakeProvider(t)
	orca := startOrca(t, anthropic.url, ollama.url, true)

	// The odd spacing and unknown field must survive, because Claude Code adds
	// new fields over time.
	const body = `{"model":"claude-opus-5-6",  "new_field":{"b":1,"a":2}, "messages":[]}`
	const beta = "oauth-2025-04-20,something-new"
	resp, _ := post(t, orca+"/v1/messages?beta=true", body, map[string]string{"Anthropic-Beta": beta})

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if got, want := resp.Header.Get("X-Orca-Destination"), "anthropic"; got != want {
		t.Errorf("X-Orca-Destination = %q, want %q", got, want)
	}
	got := anthropic.received()
	if len(got) != 1 {
		t.Fatalf("Anthropic received %d requests, want 1", len(got))
	}
	if got[0].body != body {
		t.Errorf("forwarded body = %s, want %s", got[0].body, body)
	}
	if want := "/v1/messages?beta=true"; got[0].uri != want {
		t.Errorf("forwarded URI = %q, want %q", got[0].uri, want)
	}
	if h := got[0].header.Get("Anthropic-Beta"); h != beta {
		t.Errorf("forwarded Anthropic-Beta = %q, want %q", h, beta)
	}
	if h, want := got[0].header.Get("Authorization"), "Bearer secret"; h != want {
		t.Errorf("forwarded Authorization = %q, want %q", h, want)
	}
	if n := len(ollama.received()); n != 0 {
		t.Errorf("Ollama received %d requests, want 0", n)
	}
}

func TestTokenCountIsForwarded(t *testing.T) {
	anthropic, ollama := newFakeProvider(t), newFakeProvider(t)
	orca := startOrca(t, anthropic.url, ollama.url, true)

	resp, _ := post(t, orca+"/v1/messages/count_tokens", `{"model":"claude-opus-5-6"}`, nil)

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if n := len(anthropic.received()); n != 1 {
		t.Errorf("Anthropic received %d requests, want 1", n)
	}
}

func TestClaudeLoginNeedsOptIn(t *testing.T) {
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
		anthropic, ollama := newFakeProvider(t), newFakeProvider(t)
		orca := startOrca(t, anthropic.url, ollama.url, false)

		resp, _ := post(t, orca+path, `{"model":"claude-opus-5-6"}`, map[string]string{"Anthropic-Beta": "oauth-2025-04-20"})

		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("POST %s with a Claude login: status = %d, want %d", path, resp.StatusCode, http.StatusForbidden)
		}
		if n := len(anthropic.received()); n != 0 {
			t.Errorf("POST %s with a Claude login: Anthropic received %d requests, want 0", path, n)
		}
	}
}

func TestBatchRequestStaysLocal(t *testing.T) {
	for _, path := range []string{"/v1/messages", "/v1/chat/completions"} {
		anthropic, ollama := newFakeProvider(t), newFakeProvider(t)
		orca := startOrca(t, anthropic.url, ollama.url, true)

		resp, _ := post(t, orca+path, `{"model":"orca/batch","Model":"claude-opus-5-6","temperature":0.5}`, map[string]string{"X-Api-Key": "secret", "Cookie": "session=secret"})

		if resp.StatusCode != http.StatusOK {
			t.Errorf("POST %s: status = %d, want %d", path, resp.StatusCode, http.StatusOK)
		}
		if got, want := resp.Header.Get("X-Orca-Destination"), "ollama/local"; got != want {
			t.Errorf("POST %s: X-Orca-Destination = %q, want %q", path, got, want)
		}
		if n := len(anthropic.received()); n != 0 {
			t.Errorf("POST %s: Anthropic received %d requests, want 0", path, n)
		}
		requests := ollama.received()
		if len(requests) != 1 {
			t.Errorf("POST %s: Ollama received %d requests, want 1", path, len(requests))
			continue
		}
		type fields struct {
			Model       string
			Temperature float64
		}
		var got fields
		if err := json.Unmarshal([]byte(requests[0].body), &got); err != nil {
			t.Errorf("POST %s: decoding forwarded body: %v", path, err)
		}
		if want := (fields{Model: "local", Temperature: 0.5}); got != want {
			t.Errorf("POST %s: forwarded fields = %+v, want %+v", path, got, want)
		}
		for _, name := range []string{"Authorization", "X-Api-Key", "Cookie"} {
			if h := requests[0].header.Get(name); h != "" {
				t.Errorf("POST %s: Ollama received %s = %q, want it removed", path, name, h)
			}
		}
	}
}

// Decoding a number into a float64 would round a large one, such as an ID.
func TestLargeNumbersKeepTheirValue(t *testing.T) {
	const number = "9007199254740993"
	body, err := withFields([]byte(`{"model":"orca/batch","seed":`+number+`}`), map[string]any{"model": "local"})
	if err != nil {
		t.Fatalf("withFields: %v", err)
	}
	if !strings.Contains(string(body), number) {
		t.Errorf("withFields = %s, want it to contain %s", body, number)
	}
}

func TestBatchThinking(t *testing.T) {
	// The thinking request asks for thinking in every way that Ollama understands.
	const (
		plain    = `{"model":"orca/batch","temperature":0.5}`
		thinking = `{"model":"orca/batch","temperature":0.5,"thinking":{"type":"enabled","budget_tokens":2000},"Thinking":{"type":"adaptive"},"reasoning_effort":"high","Reasoning_Effort":"low","reasoning":{"effort":"high"},"REASONING":{"effort":"low"}}`
		off      = `{"model":"local","temperature":0.5,"thinking":{"type":"disabled"},"reasoning_effort":"none","reasoning":{"effort":"none"}}`
		tools    = `{"model":"orca/batch","reasoning_effort":"high","Tools":[{"type":"function","name":"read"}]}`
		untyped  = `{"model":"orca/batch","tools":[{"name":"read","input_schema":{}}]}`
		result   = `{"model":"orca/batch","messages":[{"role":"user","content":"Hi"},{"role":"tool","tool_call_id":"1","content":"Done"}]}`
		block    = `{"model":"orca/batch","messages":[{"role":"user","content":[{"type":"text","text":"Hi"},{"type":"tool_result","tool_use_id":"1","content":"Done"}]}]}`
		chat     = `{"model":"orca/batch","temperature":0.5,"messages":[{"role":"user","content":[{"type":"text","text":"What is a tool_result?"}]}]}`
		noTools  = `{"model":"orca/batch","temperature":0.5,"tools":[]}`
	)
	local := func(body string) string { return strings.Replace(body, "orca/batch", "local", 1) }
	// canonical makes equal JSON objects equal strings.
	canonical := func(t *testing.T, body string) string {
		t.Helper()
		var fields map[string]any
		if err := json.Unmarshal([]byte(body), &fields); err != nil {
			t.Fatalf("Decoding %s: %v", body, err)
		}
		sorted, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return string(sorted)
	}
	tests := []struct {
		name       string
		noThinking bool
		body       string
		want       string
	}{
		{name: "app_decides", body: thinking, want: local(thinking)},
		{name: "nothing_added", body: plain, want: local(plain)},
		{name: "off", noThinking: true, body: plain, want: off},
		{name: "off_overrides_app", noThinking: true, body: thinking, want: off},
		{name: "tools_keep_thinking", noThinking: true, body: tools, want: local(tools)},
		{name: "tool_without_type", noThinking: true, body: untyped, want: local(untyped)},
		{name: "openai_tool_result", noThinking: true, body: result, want: local(result)},
		{name: "anthropic_tool_result", noThinking: true, body: block, want: local(block)},
		{name: "messages_without_tools", noThinking: true, body: chat, want: strings.Replace(off, "{", `{"messages":[{"role":"user","content":[{"type":"text","text":"What is a tool_result?"}]}],`, 1)},
		{name: "empty_tool_list", noThinking: true, body: noTools, want: strings.Replace(off, "{", `{"tools":[],`, 1)},
	}
	for _, test := range tests {
		for endpoint, path := range map[string]string{"messages": "/v1/messages", "chat": "/v1/chat/completions"} {
			t.Run(test.name+"_"+endpoint, func(t *testing.T) {
				ollama := newFakeProvider(t)
				server := httptest.NewServer(New(Options{
					AnthropicURL:    newFakeProvider(t).url,
					OllamaURL:       ollama.url,
					Models:          localPool,
					NoLocalThinking: test.noThinking,
					Keys:            newKeyStore(t),
					Logger:          slog.New(slog.DiscardHandler),
				}))
				defer server.Close()

				if resp, reply := post(t, server.URL+path, test.body, nil); resp.StatusCode != http.StatusOK {
					t.Fatalf("POST %s = %d %s, want %d", path, resp.StatusCode, reply, http.StatusOK)
				}
				requests := ollama.received()
				if len(requests) != 1 {
					t.Fatalf("Ollama received %d requests, want 1", len(requests))
				}
				if got, want := canonical(t, requests[0].body), canonical(t, test.want); got != want {
					t.Errorf("Ollama received %s, want %s", got, want)
				}
			})
		}
	}
}

func TestInvalidRequests(t *testing.T) {
	tests := []struct {
		name string
		path string
		body string
		want string // part of the error message
	}{
		{
			name: "prompt_longer_than_context",
			path: "/v1/messages",
			body: `{"model":"orca/batch","messages":"` + strings.Repeat("word ", 1000) + `"}`,
			want: "prompt is too long",
		},
		{
			name: "unknown_orca_model",
			path: "/v1/messages",
			body: `{"model":"orca/typo"}`,
			want: "orca/typo",
		},
		{
			name: "token_count_for_local_model",
			path: "/v1/messages/count_tokens",
			body: `{"model":"orca/batch","messages":"private"}`,
			want: "token counting is not available",
		},
		{
			name: "cloud_model_in_openai_format",
			path: "/v1/chat/completions",
			body: `{"model":"some-cloud-model"}`,
			want: "some-cloud-model",
		},
		{
			name: "missing_model",
			path: "/v1/messages",
			body: `{}`,
			want: "does not name a model",
		},
		{
			name: "invalid_json",
			path: "/v1/messages",
			body: `{`,
			want: "not a valid JSON object",
		},
		{
			name: "wrong_case_for_local_model",
			path: "/v1/messages",
			body: `{"model":"Orca/batch"}`,
			want: "unknown model",
		},
		{
			name: "space_before_local_model",
			path: "/v1/messages",
			body: `{"model":" orca/batch"}`,
			want: "unknown model",
		},
		{
			name: "local_model_outside_the_pool",
			path: "/v1/messages",
			body: `{"model":"local:8b"}`,
			want: "unknown model",
		},
		{
			name: "wrong_case_in_token_count",
			path: "/v1/messages/count_tokens",
			body: `{"model":"Orca/batch"}`,
			want: "token counting is not available",
		},
		{
			name: "body_is_not_an_object",
			path: "/v1/messages",
			body: `[]`,
			want: "not a valid JSON object",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			anthropic, ollama := newFakeProvider(t), newFakeProvider(t)
			orca := startOrca(t, anthropic.url, ollama.url, true)

			resp, reply := post(t, orca+test.path, test.body, nil)

			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("POST %s: status = %d, want %d", test.path, resp.StatusCode, http.StatusBadRequest)
			}
			var got struct {
				Error struct{ Message string }
			}
			if err := json.Unmarshal([]byte(reply), &got); err != nil {
				t.Fatalf("POST %s: decoding error reply %q: %v", test.path, reply, err)
			}
			if !strings.Contains(got.Error.Message, test.want) {
				t.Errorf("POST %s: error message = %q, want it to contain %q", test.path, got.Error.Message, test.want)
			}
			if n := len(anthropic.received()) + len(ollama.received()); n != 0 {
				t.Errorf("POST %s: providers received %d requests, want 0", test.path, n)
			}
		})
	}
}

func TestBatchDoesNotFallBackToCloud(t *testing.T) {
	anthropic := newFakeProvider(t)
	stopped := httptest.NewServer(http.NotFoundHandler())
	stopped.Close()
	orca := startOrca(t, anthropic.url, mustParseURL(t, stopped.URL), true)

	resp, _ := post(t, orca+"/v1/messages", `{"model":"orca/batch"}`, nil)

	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status with Ollama stopped = %d, want %d", resp.StatusCode, http.StatusBadGateway)
	}
	if n := len(anthropic.received()); n != 0 {
		t.Errorf("Anthropic received %d requests, want 0", n)
	}
}

func TestStreamIsNotDelayed(t *testing.T) {
	const first = "event: ping\n\n"
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeReply(t, w, first)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(upstream.Close)
	target := mustParseURL(t, upstream.URL)
	orca := startOrca(t, target, target, true)

	// The provider won't finish until release is closed, so a delayed first
	// event shows up as a timeout.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	defer close(release)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, orca+"/v1/messages", strings.NewReader(`{"model":"claude-opus-5-6"}`))
	if err != nil {
		t.Fatalf("Creating request: %v", err)
	}
	req.Header.Set("X-Api-Key", "secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Response did not start while the provider was still sending: %v", err)
	}
	defer resp.Body.Close()
	got := make([]byte, len(first))
	if _, err := io.ReadFull(resp.Body, got); err != nil {
		t.Fatalf("First event did not arrive while the provider was still sending: %v", err)
	}
	if string(got) != first {
		t.Errorf("first event = %q, want %q", got, first)
	}
}
