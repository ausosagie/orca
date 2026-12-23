package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ausosagie/orca/internal/atomicfile"
	"github.com/ausosagie/orca/internal/prices"
	"github.com/ausosagie/orca/internal/router"
	"github.com/ausosagie/orca/internal/spending"
)

const (
	paidModel = "maker/model"
	// paidBody is a request that can cost about $3.09 with the prices below.
	paidBody = `{"model":"maker/model","max_tokens":1000,"messages":[{"role":"user","content":"Hi"}]}`
	// paidPrices has a model that costs $1 for 1,000 tokens in either direction.
	// Each request also reserves $2 for hiddenTokens.
	paidPrices = `{"data":[{"id":"maker/model","context_length":9000,"architecture":{"output_modalities":["text"]},
		"pricing":{"prompt":"0.001","completion":"0.001"},"top_provider":{"max_completion_tokens":4000}}]}`

	chatReply  = `{"choices":[],"usage":{"prompt_tokens":5,"cost":0.25}}`
	chatStream = `: OPENROUTER PROCESSING

data: {"choices":[{"delta":{"content":"Hi"}}]}

data: {"choices":[],"usage":{"cost":0.25}}

data: [DONE]

`
	messageStream = `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":1000,"cache_read_input_tokens":0,"output_tokens":1,"cost":0}}}

event: message_delta
data: {"type":"message_delta","usage":{"output_tokens":2000,"cost":0.25}}

event: message_stop
data: {"type":"message_stop"}

`
)

// testPool has a model on this device and a better one in the cloud, so naming the
// cloud model leaves no other choice.
var testPool = []router.Model{
	{Name: "local", Provider: router.Ollama, Tier: router.TierMedium},
	{Name: paidModel, Provider: router.OpenRouter, Tier: router.TierHigh},
}

// newLedger returns a Ledger with nothing spent and limits in US dollars.
func newLedger(t *testing.T, total, perApp float64) *spending.Ledger {
	t.Helper()
	return openLedger(t, t.TempDir(), total, perApp)
}

func openLedger(t *testing.T, dir string, total, perApp float64) *spending.Ledger {
	t.Helper()
	l, err := spending.Open(dir, spending.Limits{Total: spending.Dollars(total), PerApp: spending.Dollars(perApp)})
	if err != nil {
		t.Fatalf("Opening the ledger: %v", err)
	}
	t.Cleanup(func() { l.Close() }) // closing can't lose anything
	return l
}

// paidOrca is a running Orca server that may use OpenRouter, and has two apps.
type paidOrca struct {
	server            *Server
	address           string
	cloud             *paidProvider
	openKey, localKey string
	spendingFile      string
	logs              *logBuffer
}

// paidProvider stands in for both OpenRouter and Anthropic. By default, it gives
// chatReply. Tests may change it before sending requests.
type paidProvider struct {
	*httptest.Server
	handle http.HandlerFunc
	prices string

	mu       sync.Mutex
	lookups  int // of prices
	requests []received
}

func (p *paidProvider) received() []received {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests
}

// replyWith returns a handler that gives the same reply every time.
func replyWith(status int, contentType, reply string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		io.WriteString(w, reply) // a failure means Orca has gone, which the test notices
	}
}

func newPaidProvider(t *testing.T) *paidProvider {
	t.Helper()
	p := &paidProvider{prices: paidPrices, handle: replyWith(http.StatusOK, "application/json", chatReply)}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			p.mu.Lock()
			p.lookups++
			p.mu.Unlock()
			io.WriteString(w, p.prices)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("Fake provider could not read the request body: %v", err)
		}
		p.mu.Lock()
		p.requests = append(p.requests, received{uri: r.RequestURI, header: r.Header, body: string(body)})
		p.mu.Unlock()
		p.handle(w, r)
	}))
	t.Cleanup(p.Server.Close)
	return p
}

// logBuffer is a buffer that is safe for concurrent use.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// startPaidOrca runs Orca with spending limits in US dollars. change may adjust
// its options.
func startPaidOrca(t *testing.T, total, perApp float64, change func(*Options)) paidOrca {
	t.Helper()
	store := newKeyStore(t)
	openKey, err := store.Create("open", true)
	if err != nil {
		t.Fatalf("Creating a key: %v", err)
	}
	localKey, err := store.Create("private", false)
	if err != nil {
		t.Fatalf("Creating a local-only key: %v", err)
	}
	dir := t.TempDir()
	cloud := newPaidProvider(t)
	address := mustParseURL(t, cloud.URL)
	logs := new(logBuffer)
	opts := Options{
		AnthropicURL:  address,
		OllamaURL:     address,
		Models:        testPool,
		Keys:          store,
		AnthropicKey:  "anthropic-key",
		OpenRouterURL: address,
		OpenRouterKey: "openrouter-key",
		Ledger:        openLedger(t, dir, total, perApp),
		Logger:        slog.New(slog.NewTextHandler(logs, nil)),
	}
	if change != nil {
		change(&opts)
	}
	handler := New(opts)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return paidOrca{
		server: handler, address: server.URL, cloud: cloud, openKey: openKey, localKey: localKey, logs: logs,
		spendingFile: filepath.Join(dir, "spending.json"),
	}
}

// post sends a request with the key of the app that may use cloud models.
func (o paidOrca) post(t *testing.T, path, body string) (*http.Response, string) {
	t.Helper()
	return post(t, o.address+path, body, map[string]string{"Authorization": "Bearer " + o.openKey})
}

// spent returns what all apps have spent, in US dollars. Call it only from the
// test's own goroutine.
func (o paidOrca) spent(t *testing.T) float64 {
	t.Helper()
	dollars, err := o.readSpending()
	if err != nil {
		t.Fatalf("Reading spending: %v", err)
	}
	return dollars
}

// readSpending is like spent, and can be called from any goroutine.
func (o paidOrca) readSpending() (float64, error) {
	data, err := atomicfile.Read(o.spendingFile)
	if err != nil {
		return 0, err
	}
	var file struct {
		Months map[string]map[string]int64 `json:"months"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return 0, err
	}
	var total int64
	for _, apps := range file.Months {
		for _, amount := range apps {
			total += amount
		}
	}
	return float64(total) / 1e9, nil
}

// waitForSpending waits until the amount spent is want. Orca records it just
// after the app has its reply.
func (o paidOrca) waitForSpending(t *testing.T, want float64) {
	t.Helper()
	var got float64
	for start := time.Now(); time.Since(start) < 5*time.Second; time.Sleep(time.Millisecond) {
		if got = o.spent(t); math.Abs(got-want) < 1e-6 {
			return
		}
	}
	t.Errorf("Spent $%v, want $%v", got, want)
}

func TestOpenRouterRequest(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		t.Run(path, func(t *testing.T) {
			orca := startPaidOrca(t, 100, 100, nil)
			// Different prices show whether each one is used in the right place.
			orca.cloud.prices = strings.Replace(paidPrices, `"completion":"0.001"`, `"completion":"0.003","input_cache_write":"0.002","request":"0.5"`, 1)
			body := `{"model":"maker/model","max_tokens":10,"messages":[{"role":"user","content":"a <b> & c"}],"provider":{"sort":"price"},"seed":12345678901234567890}`
			resp, reply := post(t, orca.address+path+"?key=app-secret", body, map[string]string{
				"Authorization":     "Bearer login",
				"X-Api-Key":         "app-secret",
				"Cookie":            "session",
				"X-Some-Feature":    "on",
				"Anthropic-Version": "2023-06-01",
				keyHeader:           orca.openKey,
			})

			if resp.StatusCode != http.StatusOK || reply != chatReply {
				t.Errorf("Reply = %d %q, want %d %q", resp.StatusCode, reply, http.StatusOK, chatReply)
			}
			if got, want := resp.Header.Get(destinationHeader), "openrouter/maker/model"; got != want {
				t.Errorf("%s = %q, want %q", destinationHeader, got, want)
			}
			requests := orca.cloud.received()
			if len(requests) != 1 {
				t.Fatalf("OpenRouter received %d requests, want 1", len(requests))
			}
			req := requests[0]
			if req.uri != path {
				t.Errorf("OpenRouter received a request for %q, want %q", req.uri, path)
			}
			if got, want := req.header.Get("Authorization"), "Bearer openrouter-key"; got != want {
				t.Errorf("OpenRouter received Authorization = %q, want %q", got, want)
			}
			if got, want := req.header.Get("Anthropic-Version"), "2023-06-01"; got != want {
				t.Errorf("OpenRouter received Anthropic-Version = %q, want %q", got, want)
			}
			for _, name := range []string{"X-Api-Key", "Cookie", "X-Some-Feature", keyHeader} {
				if got := req.header.Values(name); len(got) > 0 {
					t.Errorf("OpenRouter received %s = %q, want none", name, got)
				}
			}
			var sent struct {
				Model     string
				MaxTokens int         `json:"max_tokens"`
				Seed      json.Number // must keep every digit
				Messages  []struct{ Content string }
				Provider  struct {
					Sort     string
					MaxPrice map[string]string `json:"max_price"`
				}
			}
			if err := json.Unmarshal([]byte(req.body), &sent); err != nil {
				t.Fatalf("OpenRouter received an invalid body: %v\n%s", err, req.body)
			}
			if sent.Model != paidModel || sent.MaxTokens != 10 || sent.Seed != "12345678901234567890" || sent.Provider.Sort != "price" {
				t.Errorf("OpenRouter received %s, want the app's values kept", req.body)
			}
			if len(sent.Messages) != 1 || sent.Messages[0].Content != "a <b> & c" {
				t.Errorf("OpenRouter received messages %+v, want the app's message kept", sent.Messages)
			}
			if got, want := sent.Provider.MaxPrice, map[string]string{"prompt": "1000", "completion": "3000", "request": "0.5"}; !maps.Equal(got, want) {
				t.Errorf("OpenRouter received max_price = %v, want %v", got, want)
			}
			orca.waitForSpending(t, 0.25)
		})
	}
}

func TestOutputLimitIsAdded(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string // value of max_tokens
	}{
		{name: "missing", body: `{"model":"maker/model","messages":[]}`, want: "4000"},
		{name: "null", body: `{"model":"maker/model","max_tokens":null,"provider":null,"messages":[]}`, want: "4000"},
		{name: "newer_field", body: `{"model":"maker/model","max_completion_tokens":7,"messages":[]}`},
		{name: "only_for_reasoning", body: `{"model":"maker/model","reasoning":{"max_tokens":500},"messages":[]}`, want: "4000"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			orca := startPaidOrca(t, 10, 10, nil)
			orca.post(t, "/v1/chat/completions", test.body)
			requests := orca.cloud.received()
			if len(requests) != 1 {
				t.Fatalf("OpenRouter received %d requests, want 1", len(requests))
			}
			var sent map[string]json.RawMessage
			if err := json.Unmarshal([]byte(requests[0].body), &sent); err != nil {
				t.Fatalf("OpenRouter received an invalid body: %v", err)
			}
			if got := string(sent["max_tokens"]); got != test.want {
				t.Errorf("OpenRouter received max_tokens = %q, want %q", got, test.want)
			}
		})
	}
}

func TestRefusedPaidRequests(t *testing.T) {
	const claudeBody = `{"model":"claude-opus-5-5","max_tokens":10,"messages":[]}`
	tests := []struct {
		name        string
		change      func(*Options)
		path        string // /v1/chat/completions if empty
		body        string
		localOnly   bool
		wantStatus  int
		wantMessage string
	}{
		{name: "model_not_allowed", body: `{"model":"maker/other","messages":[]}`, wantStatus: http.StatusBadRequest, wantMessage: "unknown model"},
		{name: "model_not_allowed_in_other_format", path: "/v1/messages", body: `{"model":"maker/other","max_tokens":10,"messages":[]}`, wantStatus: http.StatusBadRequest, wantMessage: "unknown model"},
		{name: "variant_not_allowed", body: `{"model":"maker/model:online","messages":[]}`, wantStatus: http.StatusBadRequest, wantMessage: "unknown model"},
		{name: "local_only_app", body: paidBody, localOnly: true, wantStatus: http.StatusForbidden, wantMessage: "local-only"},
		{name: "no_openrouter_key", change: func(o *Options) { o.OpenRouterKey = "" }, body: paidBody, wantStatus: http.StatusForbidden, wantMessage: "OPENROUTER_API_KEY"},
		{name: "no_limit", change: func(o *Options) { o.Ledger = nil }, body: paidBody, wantStatus: http.StatusForbidden, wantMessage: "monthly_limit"},
		{name: "claude_without_limit", change: func(o *Options) { o.Ledger = nil }, path: "/v1/messages", body: claudeBody, wantStatus: http.StatusForbidden, wantMessage: "monthly_limit"},
		{name: "claude_with_unknown_price", path: "/v1/messages", body: `{"model":"claude-opus-99","max_tokens":10,"messages":[]}`, wantStatus: http.StatusForbidden, wantMessage: "price"},
		{name: "claude_without_max_tokens", path: "/v1/messages", body: `{"model":"claude-opus-5-5","messages":[]}`, wantStatus: http.StatusBadRequest, wantMessage: "max_tokens"},
		{name: "claude_with_web_search", path: "/v1/messages", body: `{"model":"claude-opus-5-5","max_tokens":10,"messages":[],"tools":[{"type":"web_search_20250305"}]}`, wantStatus: http.StatusBadRequest, wantMessage: "web_search"},
		{name: "over_app_limit", body: `{"model":"maker/model","max_tokens":3000,"messages":[]}`, wantStatus: http.StatusPaymentRequired, wantMessage: `$4.00 is left of app \"open\"'s monthly limit`},
		// The app chose this limit for this model, so Orca doesn't lower it.
		{name: "own_output_limit", body: `{"model":"maker/model","max_completion_tokens":50000,"messages":[]}`, wantStatus: http.StatusPaymentRequired, wantMessage: "could cost up to $52"},
		{name: "own_price_limit", body: `{"model":"maker/model","messages":[],"provider":{"max_price":{"prompt":9999}}}`, wantStatus: http.StatusBadRequest, wantMessage: "max_price"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			orca := startPaidOrca(t, 10, 4, test.change)
			path, key := test.path, orca.openKey
			if path == "" {
				path = "/v1/chat/completions"
			}
			if test.localOnly {
				key = orca.localKey
			}
			resp, reply := post(t, orca.address+path, test.body, map[string]string{"Authorization": "Bearer " + key})

			if resp.StatusCode != test.wantStatus {
				t.Errorf("Status = %d, want %d", resp.StatusCode, test.wantStatus)
			}
			if !strings.Contains(reply, test.wantMessage) {
				t.Errorf("Reply = %s, want it to contain %q", reply, test.wantMessage)
			}
			if n := len(orca.cloud.received()); n != 0 {
				t.Errorf("Provider received %d requests, want 0", n)
			}
			if test.localOnly && orca.cloud.lookups != 0 {
				t.Errorf("OpenRouter received %d price lookups for a local-only app, want 0", orca.cloud.lookups)
			}
			if got := orca.spent(t); got != 0 {
				t.Errorf("Spent $%v, want nothing", got)
			}
		})
	}
}

func TestOpenRouterNeedsAppKey(t *testing.T) {
	orca := startPaidOrca(t, 10, 10, func(o *Options) { o.Keys = newKeyStore(t) })
	resp, reply := post(t, orca.address+"/v1/chat/completions", paidBody, nil)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(reply, "orca keys create") {
		t.Errorf("Reply = %d %s, want %d and how to create a key", resp.StatusCode, reply, http.StatusForbidden)
	}
	if n := len(orca.cloud.received()); n != 0 {
		t.Errorf("OpenRouter received %d requests, want 0", n)
	}
}

func TestCostOfReply(t *testing.T) {
	const (
		highest       = -1 // stands for the full reservation
		claudeRequest = `{"model":"claude-opus-5-5","max_tokens":5000,"messages":[]}`
		stream        = "text/event-stream; charset=utf-8"
	)
	tests := []struct {
		name        string
		body        string
		status      int
		contentType string
		reply       string
		want        float64
	}{
		{name: "chat", body: paidBody, status: 200, contentType: "application/json", reply: chatReply, want: 0.25},
		{name: "chat_stream", body: paidBody, status: 200, contentType: stream, reply: chatStream, want: 0.25},
		{name: "message_stream", body: paidBody, status: 200, contentType: stream, reply: messageStream, want: 0.25},
		{name: "free", body: paidBody, status: 200, contentType: "application/json", reply: `{"usage":{"cost":0}}`, want: 0},
		{name: "own_provider_key", body: paidBody, status: 200, contentType: "application/json", reply: `{"usage":{"cost":0.01,"is_byok":true,"cost_details":{"upstream_inference_cost":0.5}}}`, want: 0.51},
		{name: "refused_by_provider", body: paidBody, status: 429, contentType: "application/json", reply: `{"error":{}}`, want: 0},
		{name: "failed_at_provider", body: paidBody, status: 502, contentType: "application/json", reply: `{"error":{}}`, want: 0},
		{name: "timeout_408", body: paidBody, status: 408, contentType: "text/html", reply: "timeout", want: highest},
		{name: "timeout_504", body: paidBody, status: 504, contentType: "text/html", reply: "timeout", want: highest},
		{name: "timeout_524", body: paidBody, status: 524, contentType: "text/html", reply: "timeout", want: highest},
		{name: "error_in_reply", body: paidBody, status: 200, contentType: "application/json", reply: `{"error":{"code":502},"usage":{"cost":0}}`, want: highest},
		{name: "error_in_stream", body: paidBody, status: 200, contentType: stream, reply: "data: {\"usage\":{\"cost\":0}}\n\ndata: {\"error\":{\"code\":502}}\n\ndata: [DONE]\n\n", want: highest},
		{name: "broken_event", body: paidBody, status: 200, contentType: stream, reply: "data: {\"usage\":{\"cost\":0.25}}\n\ndata: {oops\n\ndata: [DONE]\n\n", want: highest},
		{name: "windows_line_ends", body: paidBody, status: 200, contentType: stream, reply: strings.ReplaceAll(chatStream, "\n", "\r\n"), want: 0.25},
		{name: "own_provider_key_without_cost", body: paidBody, status: 200, contentType: "application/json", reply: `{"usage":{"cost":0,"is_byok":true}}`, want: highest},
		{name: "claude_stream_without_final_usage", body: claudeRequest, status: 200, contentType: stream, reply: "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\ndata: {\"type\":\"message_stop\"}\n\n", want: highest},
		{name: "no_cost", body: paidBody, status: 200, contentType: "application/json", reply: `{"usage":{"prompt_tokens":5}}`, want: highest},
		{name: "negative_cost", body: paidBody, status: 200, contentType: "application/json", reply: `{"usage":{"cost":-5}}`, want: highest},
		{name: "not_json", body: paidBody, status: 200, contentType: "application/json", reply: `{"usage":`, want: highest},
		{name: "unfinished_stream", body: paidBody, status: 200, contentType: stream, reply: strings.TrimSuffix(chatStream, "data: [DONE]\n\n"), want: highest},
		{name: "more_than_expected", body: paidBody, status: 200, contentType: "application/json", reply: `{"usage":{"cost":7}}`, want: 7},
		{name: "claude", body: claudeRequest, status: 200, contentType: "application/json", reply: `{"usage":{"input_tokens":1000,"output_tokens":2000}}`, want: 0.044},
		{name: "claude_stream", body: claudeRequest, status: 200, contentType: stream, reply: messageStream, want: 0.044},
		{name: "claude_with_empty_usage", body: claudeRequest, status: 200, contentType: "application/json", reply: `{"usage":{}}`, want: highest},
		{name: "claude_stream_with_empty_usage", body: claudeRequest, status: 200, contentType: stream, reply: strings.Replace(messageStream, `"usage":{"output_tokens":2000,"cost":0.25}`, `"usage":{}`, 1), want: highest},
		{name: "claude_without_usage", body: claudeRequest, status: 200, contentType: "application/json", reply: `{"content":[]}`, want: highest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			orca := startPaidOrca(t, 10, 10, nil)
			var reserved float64 // written before Orca gets a reply, so it is safe to read afterwards
			reply := replyWith(test.status, test.contentType, test.reply)
			orca.cloud.handle = func(w http.ResponseWriter, r *http.Request) {
				var err error
				if reserved, err = orca.readSpending(); err != nil {
					t.Errorf("Reading spending: %v", err)
				}
				reply(w, r)
			}

			resp, got := orca.post(t, "/v1/messages", test.body)

			if resp.StatusCode != test.status || got != test.reply {
				t.Errorf("Reply = %d %q, want %d %q", resp.StatusCode, got, test.status, test.reply)
			}
			if reserved == 0 {
				t.Error("Nothing was reserved while the request was running")
			}
			want := test.want
			if want == highest {
				want = reserved
				waitForLog(t, orca.logs, "Cost is unknown")
			}
			orca.waitForSpending(t, want)
		})
	}
}

func waitForLog(t *testing.T, logs *logBuffer, text string) {
	t.Helper()
	for start := time.Now(); !strings.Contains(logs.String(), text); time.Sleep(time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatalf("Orca's log has no %q after 5s:\n%s", text, logs)
		}
	}
}

func TestClaudeIsPaidWithOrcaKey(t *testing.T) {
	orca := startPaidOrca(t, 10, 10, nil)
	orca.cloud.handle = replyWith(http.StatusOK, "application/json", `{"usage":{"input_tokens":1,"output_tokens":1}}`)
	const body = `{"model":"claude-opus-5-5",  "max_tokens":10,"messages":[]}`
	orca.post(t, "/v1/messages", body)

	requests := orca.cloud.received()
	if len(requests) != 1 {
		t.Fatalf("Anthropic received %d requests, want 1", len(requests))
	}
	if got, want := requests[0].header.Get("X-Api-Key"), "anthropic-key"; got != want {
		t.Errorf("Anthropic received X-Api-Key = %q, want %q", got, want)
	}
	if got := requests[0].body; got != body {
		t.Errorf("Anthropic received %s, want the body unchanged: %s", got, body)
	}
	for name, values := range requests[0].header {
		if strings.Contains(strings.Join(values, " "), "openrouter-key") {
			t.Errorf("Anthropic received the OpenRouter key in %s", name)
		}
	}
}

// An app's own credential isn't Orca's money, so limits and the checks that
// belong to them don't apply.
func TestOwnCredentialHasNoLimit(t *testing.T) {
	orca := startPaidOrca(t, 0, 0, func(o *Options) { o.Ledger = nil })
	resp, _ := post(t, orca.address+"/v1/messages", `{"model":"claude-opus-99","speed":"fast"}`, map[string]string{
		keyHeader: orca.openKey, "Authorization": "", "X-Api-Key": "app-key",
	})
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
}

func TestCompressedReplyIsRead(t *testing.T) {
	orca := startPaidOrca(t, 10, 10, nil)
	orca.cloud.handle = func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept-Encoding"); strings.Contains(got, "br") {
			t.Errorf("Provider received Accept-Encoding = %q, which allows replies that Orca can't read", got)
		}
		replyWith(http.StatusOK, "application/json", `{"usage":{"input_tokens":1000,"output_tokens":2000,"cost":0.044}}`)(w, r)
	}
	for _, body := range []string{`{"model":"claude-opus-5-5","max_tokens":10,"messages":[]}`, paidBody} {
		post(t, orca.address+"/v1/messages", body, map[string]string{"Authorization": "Bearer " + orca.openKey, "Accept-Encoding": "br"})
	}
	orca.waitForSpending(t, 0.088)
}

func TestConcurrentRequestsStayWithinLimit(t *testing.T) {
	orca := startPaidOrca(t, 7, 7, nil) // enough for two requests at once
	release := make(chan struct{})
	orca.cloud.handle = func(w http.ResponseWriter, r *http.Request) {
		<-release
		replyWith(http.StatusOK, "application/json", chatReply)(w, r)
	}
	statuses := make(chan int, 10)
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, orca.address+"/v1/chat/completions", strings.NewReader(paidBody))
			if err != nil {
				t.Errorf("Creating request: %v", err)
				return
			}
			req.Header.Set("Authorization", "Bearer "+orca.openKey)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("Sending request: %v", err)
				return
			}
			resp.Body.Close()
			statuses <- resp.StatusCode
		})
	}
	for range 8 { // the refused ones finish while the others wait
		select {
		case status := <-statuses:
			if status != http.StatusPaymentRequired {
				t.Errorf("Status = %d, want %d", status, http.StatusPaymentRequired)
			}
		case <-time.After(10 * time.Second):
			t.Error("Timed out waiting for 8 requests to be refused")
		}
	}
	close(release)
	wg.Wait()
	if got := len(orca.cloud.received()); got != 2 {
		t.Errorf("OpenRouter received %d requests, want 2", got)
	}
	orca.waitForSpending(t, 0.50)
}

func TestDisconnectedAppCountsInFull(t *testing.T) {
	orca := startPaidOrca(t, 10, 10, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	orca.cloud.handle = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[]}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done() // Orca must pass on that the app has gone
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, orca.address+"/v1/chat/completions", strings.NewReader(paidBody))
	if err != nil {
		t.Fatalf("Creating request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+orca.openKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Sending request: %v", err)
	}
	defer resp.Body.Close()
	if _, err := resp.Body.Read(make([]byte, 1)); err != nil {
		t.Fatalf("Reading the start of the reply: %v", err)
	}
	reserved := orca.spent(t)
	cancel()

	waitForLog(t, orca.logs, "Cost is unknown")
	if got := orca.spent(t); got != reserved || got == 0 {
		t.Errorf("Spent $%v, want the full $%v", got, reserved)
	}
}

func TestUnreachableProviderCostsNothing(t *testing.T) {
	orca := startPaidOrca(t, 10, 10, func(o *Options) {
		o.AnthropicURL = &url.URL{Scheme: "http", Host: "127.0.0.1:1"}
	})
	resp, _ := orca.post(t, "/v1/messages", `{"model":"claude-opus-5-5","max_tokens":10,"messages":[]}`)
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("Status = %d, want %d", resp.StatusCode, http.StatusBadGateway)
	}
	orca.waitForSpending(t, 0)
}

func TestPriceLookupFailureRefusesRequest(t *testing.T) {
	orca := startPaidOrca(t, 10, 10, nil)
	orca.cloud.prices = "not a list"
	resp, _ := orca.post(t, "/v1/chat/completions", paidBody)
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("Status = %d, want %d", resp.StatusCode, http.StatusBadGateway)
	}
	if n := len(orca.cloud.received()); n != 0 {
		t.Errorf("OpenRouter received %d requests, want 0", n)
	}
}

func TestCheckPaidRequest(t *testing.T) {
	const image = `{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}`
	tests := []struct {
		name          string
		fields        string // added to a request with one message
		content       string // of the message, "Hi" if empty
		wantImages    int
		wantOutput    int
		wantReasoning int
		wantErr       bool
	}{
		{name: "plain"},
		{name: "output_limit", fields: `"max_tokens":5`, wantOutput: 5},
		{name: "both_output_limits", fields: `"max_tokens":5,"max_completion_tokens":9`, wantOutput: 9},
		{name: "both_output_limits_reversed", fields: `"max_tokens":9,"max_completion_tokens":5`, wantOutput: 9},
		{name: "limit_hidden_by_other_case", fields: `"max_tokens":9,"MAX_TOKENS":null,"max_completion_tokens":5`, wantOutput: 9},
		{name: "reasoning_limit", fields: `"max_tokens":5,"reasoning":{"max_tokens":9}`, wantOutput: 5, wantReasoning: 9},
		{name: "no_reasoning", fields: `"max_tokens":5,"reasoning":{"max_tokens":0}`, wantOutput: 5},
		{name: "negative_reasoning", fields: `"max_tokens":5,"reasoning":{"max_tokens":-9}`, wantErr: true},
		{name: "only_reasoning_limit", fields: `"reasoning":{"max_tokens":9}`, wantReasoning: 9},
		{name: "thinking_limit", fields: `"max_tokens":5,"thinking":{"type":"enabled","budget_tokens":9}`, wantOutput: 5, wantReasoning: 9},
		{name: "provider_choice", fields: `"provider":{"only":["a"],"zdr":true}`},
		{name: "null_provider", fields: `"provider":null`},
		{name: "tool_choices", fields: `"tool_choice":"required"`},
		{name: "tool_choice_function", fields: `"tools":[{"type":"function","function":{"name":"f"}}],"tool_choice":{"type":"function","function":{"name":"f"}}`},
		{name: "tool_choice_in_anthropic_format", fields: `"tools":[{"name":"f"}],"tool_choice":{"type":"tool","name":"f"}`},
		{name: "null_extras", fields: `"plugins":null,"service_tier":null`},
		{name: "function_tool", fields: `"tools":[{"type":"function","function":{"name":"f"}}]`},
		{name: "clear_context", fields: `"context_management":{"edits":[{"type":"clear_thinking_20251015"}]}`},
		{name: "text_modality", fields: `"modalities":["text"]`},
		{name: "images", content: `[{"type":"text","text":"a"},` + image + `,` + image + `]`, wantImages: 2},
		{name: "image_in_tool_result", content: `[{"type":"tool_result","content":[{"type":"image"}]}]`, wantImages: 1},
		{name: "image_in_system", fields: `"system":[{"type":"image"}]`, wantImages: 1},
		{name: "tool_input_may_have_any_type", content: `[{"type":"tool_use","input":{"type":"document"}}]`},

		{name: "zero_output", fields: `"max_tokens":0`, wantErr: true},
		{name: "negative_output", fields: `"max_tokens":-5`, wantErr: true},
		{name: "text_output", fields: `"max_tokens":"5"`, wantErr: true},
		{name: "huge_output", fields: `"max_tokens":1e30`, wantErr: true},
		{name: "backup_models", fields: `"models":["a/b"]`, wantErr: true},
		{name: "fallbacks", fields: `"fallbacks":[]`, wantErr: true},
		{name: "preset", fields: `"preset":"x"`, wantErr: true},
		{name: "plugins", fields: `"plugins":[{"id":"web"}]`, wantErr: true},
		{name: "unknown_field", fields: `"new_thing":true`, wantErr: true},
		{name: "speed", fields: `"speed":"fast"`, wantErr: true},
		{name: "web_search_options", fields: `"web_search_options":{}`, wantErr: true},
		{name: "provider_options", fields: `"provider":{"options":{"openai":{"max_tokens":99999}}}`, wantErr: true},
		{name: "provider_text", fields: `"provider":"openai"`, wantErr: true},
		{name: "reasoning_mode", fields: `"reasoning":{"mode":"pro"}`, wantErr: true},
		{name: "server_tool_choice", fields: `"tool_choice":{"type":"openrouter:web_search"}`, wantErr: true},
		{name: "wrapped_server_tool_choice", fields: `"tools":[{"name":"f"}],"tool_choice":{"type":"function","function":{"name":"openrouter:web_search"}}`, wantErr: true},
		{name: "server_tool_choice_in_anthropic_format", fields: `"tool_choice":{"type":"tool","name":"web_search"}`, wantErr: true},
		{name: "server_tool_choice_text", fields: `"tool_choice":"web_search"`, wantErr: true},
		{name: "fractional_output", fields: `"max_tokens":1.5`, wantErr: true},
		{name: "pdf_as_image", content: `[{"type":"image_url","image_url":{"url":"data:application/pdf;base64,AAAA"}}]`, wantErr: true},
		{name: "pdf_as_image_in_anthropic_format", content: `[{"type":"image","source":{"type":"base64","media_type":"application/pdf","data":"AAAA"}}]`, wantErr: true},
		{name: "not_utf8", content: "\"\xff\"", wantErr: true},
		{name: "other_case", fields: `"Max_Tokens":5`, wantErr: true},
		{name: "repeated_field", fields: `"max_tokens":5,"max_tokens":500`, wantErr: true},
		{name: "several_replies", fields: `"n":2`, wantErr: true},
		{name: "faster_tier", fields: `"service_tier":"priority"`, wantErr: true},
		{name: "tier_list", fields: `"service_tier":["priority"]`, wantErr: true},
		{name: "image_modality", fields: `"modalities":["text","image"]`, wantErr: true},
		{name: "server_tool", fields: `"tools":[{"type":"openrouter:web_search"}]`, wantErr: true},
		{name: "summarize_context", fields: `"context_management":{"edits":[{"type":"compact_20260112"}]}`, wantErr: true},
		{name: "unknown_context_option", fields: `"context_management":{"other":[]}`, wantErr: true},
		{name: "document", content: `[{"type":"document"}]`, wantErr: true},
		{name: "document_in_tool_result", content: `[{"type":"tool_result","content":[{"type":"document"}]}]`, wantErr: true},
		{name: "audio", content: `[{"type":"input_audio"}]`, wantErr: true},
		{name: "content_without_type", content: `[{}]`, wantErr: true},
		{name: "content_object", content: `{"type":"text"}`, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fields, content := test.fields, test.content
			if fields != "" {
				fields = "," + fields
			}
			if content == "" {
				content = `"Hi"`
			}
			body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":%s}]%s}`, content, fields)
			got, err := checkPaidRequest([]byte(body))
			if gotErr := err != nil; gotErr != test.wantErr {
				t.Fatalf("checkPaidRequest(%s) error = %v, want error: %t", body, err, test.wantErr)
			}
			if err != nil {
				return
			}
			want := paidSize{input: len(body) + hiddenTokens + test.wantImages*paidImageTokens, output: test.wantOutput, reasoning: test.wantReasoning}
			if got != want {
				t.Errorf("checkPaidRequest(%s) = %+v, want %+v", body, got, want)
			}
		})
	}
	const reply = `{"model":"m","messages":[{"role":"assistant","content":"Hi","model":"m","images":[],"annotations":[],"refusal":null}]}`
	if _, err := checkPaidRequest([]byte(reply)); err != nil {
		t.Errorf("checkPaidRequest with an earlier reply in it: %v", err)
	}
	for _, body := range []string{`{"model":"m"}`, `{"model":"m","messages":["Hi"]}`, `{"model":"m","messages":[{"role":"user","content":"Hi","files":[1]}]}`} {
		if _, err := checkPaidRequest([]byte(body)); err == nil {
			t.Errorf("checkPaidRequest(%s) succeeded, want an error", body)
		}
	}
}

func TestImageDataIsNotCountedAsText(t *testing.T) {
	data := strings.Repeat("A", 1_000_000)
	for name, block := range map[string]string{
		"anthropic": `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + data + `"}}`,
		"openai":    `{"type":"image_url","image_url":{"url":"data:image/png;base64,` + data + `"}}`,
	} {
		got, err := checkPaidRequest([]byte(`{"messages":[{"role":"user","content":[` + block + `]}]}`))
		if err != nil {
			t.Fatalf("checkPaidRequest with an image in the %s format: %v", name, err)
		}
		if got.input < 25_000 || got.input > 30_000 {
			t.Errorf("checkPaidRequest with an image in the %s format gives %d input tokens, want 25,000 to 30,000", name, got.input)
		}
	}
}

func TestDefaultOutput(t *testing.T) {
	tests := []struct {
		name         string
		rates        prices.Rates
		promptTokens int
		want         int
	}{
		{name: "short_prompt", rates: prices.Rates{MaxOutput: 5000, Context: 50_000}, promptTokens: 1000, want: 5000},
		{name: "long_prompt", rates: prices.Rates{MaxOutput: 45_000, Context: 50_000}, promptTokens: 30_000, want: 20_000 - hiddenTokens},
		{name: "no_room", rates: prices.Rates{MaxOutput: 45_000, Context: 50_000}, promptTokens: 60_000, want: 1000},
		{name: "unknown_context", rates: prices.Rates{MaxOutput: 5000}, promptTokens: 60_000, want: 5000},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := defaultOutput(test.rates, test.promptTokens); got != test.want {
				t.Errorf("defaultOutput(%+v, %d) = %d, want %d", test.rates, test.promptTokens, got, test.want)
			}
		})
	}
}

// A timeout keeps the full reservation, so that it can be checked exactly.
func TestReservedAmount(t *testing.T) {
	tests := []struct {
		name string
		body string
		want func(bodySize int) float64
	}{
		{
			name: "openrouter",
			body: paidBody,
			want: func(size int) float64 { return 0.001*float64(size+hiddenTokens) + 0.001*1000 },
		},
		{
			name: "openrouter_without_output_limit",
			body: `{"model":"maker/model","messages":[]}`,
			want: func(size int) float64 { return 0.001*float64(size+hiddenTokens) + 0.001*4000 },
		},
		{
			name: "openrouter_with_reasoning",
			body: `{"model":"maker/model","max_tokens":500,"reasoning":{"max_tokens":3000},"messages":[]}`,
			want: func(size int) float64 { return 0.001*float64(size+hiddenTokens) + 0.001*3500 },
		},
		{
			name: "claude",
			body: `{"model":"claude-opus-5-5","max_tokens":5000,"messages":[]}`,
			want: func(size int) float64 { return 1.1e-6 * (8*float64(size+hiddenTokens) + 20*5000) },
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			orca := startPaidOrca(t, 10, 10, nil)
			orca.cloud.handle = replyWith(http.StatusGatewayTimeout, "text/html", "timeout")
			orca.post(t, "/v1/messages", test.body)
			waitForLog(t, orca.logs, "Cost is unknown")
			if got, want := orca.spent(t), test.want(len(test.body)); math.Abs(got-want) > 1e-6 {
				t.Errorf("Reserved $%v, want $%v", got, want)
			}
		})
	}
}

func TestLostConnectionCountsInFull(t *testing.T) {
	orca := startPaidOrca(t, 10, 10, nil)
	orca.cloud.handle = func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) } // closes the connection
	resp, _ := orca.post(t, "/v1/chat/completions", paidBody)
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("Status = %d, want %d", resp.StatusCode, http.StatusBadGateway)
	}
	waitForLog(t, orca.logs, "Cost is unknown")
	if got := orca.spent(t); got < 3 {
		t.Errorf("Spent $%v, want the full reservation of over $3", got)
	}
}

func TestPaidRedirectIsNotPassedOn(t *testing.T) {
	orca := startPaidOrca(t, 10, 10, nil)
	orca.cloud.handle = func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com", http.StatusTemporaryRedirect)
	}
	resp, _ := orca.post(t, "/v1/chat/completions", paidBody)
	if resp.StatusCode != http.StatusBadGateway || resp.Header.Get("Location") != "" {
		t.Errorf("Reply = %d to %q, want %d and no address", resp.StatusCode, resp.Header.Get("Location"), http.StatusBadGateway)
	}
	waitForLog(t, orca.logs, "Cost is unknown")
}

func TestUnsavedSpendingStopsRequests(t *testing.T) {
	orca := startPaidOrca(t, 10, 10, nil)
	if err := os.Remove(orca.spendingFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(orca.spendingFile, 0o700); err != nil { // no file can replace a directory
		t.Fatal(err)
	}
	resp, _ := orca.post(t, "/v1/chat/completions", paidBody)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("Status = %d, want %d", resp.StatusCode, http.StatusInternalServerError)
	}
	if n := len(orca.cloud.received()); n != 0 {
		t.Errorf("OpenRouter received %d requests, want 0", n)
	}
}

func TestStreamInPieces(t *testing.T) {
	orca := startPaidOrca(t, 10, 10, nil)
	orca.cloud.handle = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := range len(chatStream) {
			io.WriteString(w, chatStream[i:i+1]) // a failure means Orca has gone, which the test notices
			w.(http.Flusher).Flush()
		}
	}
	if _, reply := orca.post(t, "/v1/chat/completions", paidBody); reply != chatStream {
		t.Errorf("Reply = %q, want %q", reply, chatStream)
	}
	orca.waitForSpending(t, 0.25)
}

// An app can send its next request as soon as it sees the end of a stream, while
// the provider still has the connection open.
func TestCostIsKnownWhenStreamEnds(t *testing.T) {
	orca := startPaidOrca(t, 4, 4, nil) // enough for one request at a time
	release := make(chan struct{})
	defer close(release)
	orca.cloud.handle = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, chatStream)
		w.(http.Flusher).Flush()
		<-release
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, orca.address+"/v1/chat/completions", strings.NewReader(paidBody))
	if err != nil {
		t.Fatalf("Creating request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+orca.openKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Sending request: %v", err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadFull(resp.Body, make([]byte, len(chatStream))); err != nil {
		t.Fatalf("Reading the stream: %v", err)
	}
	if got, want := orca.spent(t), 0.25; got != want {
		t.Errorf("Spent $%v when the stream ended, want $%v", got, want)
	}
}

func TestCountingTokensNeedsNoLimit(t *testing.T) {
	orca := startPaidOrca(t, 0, 0, func(o *Options) { o.Ledger = nil })
	resp, _ := orca.post(t, "/v1/messages/count_tokens", `{"model":"claude-opus-5-5","messages":[]}`)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Status = %d, want %d", resp.StatusCode, http.StatusOK)
	}
}

func TestOpenRouterKeyIsNotSentToAnthropic(t *testing.T) {
	orca := startPaidOrca(t, 10, 10, nil)
	for _, name := range []string{"Authorization", "X-Api-Key"} {
		for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
			resp, _ := post(t, orca.address+path, claudeRequest, map[string]string{keyHeader: orca.openKey, name: "Bearer sk-or-v1-secret"})
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("POST %s with an OpenRouter key in %s: status = %d, want %d", path, name, resp.StatusCode, http.StatusForbidden)
			}
		}
	}
	if n := len(orca.cloud.received()); n != 0 {
		t.Errorf("Anthropic received %d requests, want 0", n)
	}
}
