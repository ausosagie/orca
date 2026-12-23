package api

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ausosagie/orca/internal/spending"
	"github.com/ausosagie/orca/internal/usage"
)

// waitForRecords returns the n records in dir. Orca adds one just after the app
// has its reply.
func waitForRecords(t *testing.T, dir string, n int) []usage.Record {
	t.Helper()
	month := time.Now().UTC().Format(usage.MonthFormat)
	for start := time.Now(); ; time.Sleep(time.Millisecond) {
		records, unreadable, err := usage.Read(dir, month)
		if err != nil {
			t.Fatalf("Reading records: %v", err)
		}
		if len(records) == n && unreadable == 0 {
			return records
		}
		if len(records) > n || time.Since(start) > 5*time.Second {
			t.Fatalf("Orca saved %d records, want %d", len(records), n)
		}
	}
}

// waitForChoices is like waitForRecords for choices.
func waitForChoices(t *testing.T, dir string, n int) []usage.Choice {
	t.Helper()
	month := time.Now().UTC().Format(usage.MonthFormat)
	for start := time.Now(); ; time.Sleep(time.Millisecond) {
		choices, unreadable, err := usage.ReadChoices(dir, month)
		if err != nil {
			t.Fatalf("Reading choices: %v", err)
		}
		if len(choices) == n && unreadable == 0 {
			return choices
		}
		if len(choices) > n || time.Since(start) > 5*time.Second {
			t.Fatalf("Orca saved %d choices, want %d", len(choices), n)
		}
	}
}

// startRecordingOrca runs Orca with OpenRouter, a local model and usage records
// in the returned directory.
func startRecordingOrca(t *testing.T, change func(*Options)) (orca paidOrca, dir string) {
	t.Helper()
	dir = t.TempDir()
	local := newFakeProvider(t)
	orca = startPaidOrca(t, 10, 10, func(o *Options) {
		o.OllamaURL = local.url
		o.Usage = usage.NewLog(dir)
		if change != nil {
			change(o)
		}
	})
	return orca, dir
}

func TestUsageIsRecorded(t *testing.T) {
	const (
		stream        = "text/event-stream"
		claude        = "claude-opus-5-5"
		claudeRequest = `{"model":"claude-opus-5-5","max_tokens":5000,"messages":[{"role":"user","content":"private words"}]}`
		localRequest  = `{"model":"orca/batch","messages":[{"role":"user","content":"private words"}]}`
		claudeReply   = `{"content":[{"text":"private words"}],"usage":{"input_tokens":5,"cache_read_input_tokens":20,"cache_creation_input_tokens":300,"output_tokens":7}}`
		claudeEvents  = `data: {"type":"message_start","message":{"usage":{"input_tokens":5,"cache_read_input_tokens":20,"cache_creation_input_tokens":300,"output_tokens":1}}}

data: {"type":"message_delta","usage":{"output_tokens":7}}

data: {"type":"message_stop"}

`
		openAIReply  = `{"usage":{"prompt_tokens":325,"prompt_tokens_details":{"cached_tokens":20},"completion_tokens":7,"cost":0.25}}`
		openAIEvents = `data: {"choices":[{"delta":{"content":"private words"}}],"usage":null}

data: {"choices":[],"usage":{"prompt_tokens":325,"prompt_tokens_details":null,"completion_tokens":7}}

data: [DONE]

`
	)
	all := &usage.Tokens{Input: 325, Cached: 20, Output: 7}
	quarter, nothing := spending.Dollars(0.25), spending.Amount(0)
	ownKey := map[string]string{"X-Api-Key": "own-key"}
	tests := []struct {
		name        string
		path, body  string
		header      map[string]string // the default makes Orca pay
		contentType string
		status      int
		reply       string
		want        usage.Record
	}{
		{name: "own_credential", path: "/v1/messages", body: claudeRequest, header: ownKey, contentType: "application/json", status: 200, reply: claudeReply,
			want: usage.Record{Requested: claude, Model: claude, Provider: "anthropic", Status: 200, Tokens: all}},
		{name: "own_credential_stream", path: "/v1/messages", body: claudeRequest, header: ownKey, contentType: stream, status: 200, reply: claudeEvents,
			want: usage.Record{Requested: claude, Model: claude, Provider: "anthropic", Status: 200, Tokens: all}},
		{name: "own_credential_error", path: "/v1/messages", body: claudeRequest, header: ownKey, contentType: "application/json", status: 529, reply: claudeReply,
			want: usage.Record{Requested: claude, Model: claude, Provider: "anthropic", Status: 529}},
		{name: "stream_cut_off", path: "/v1/messages", body: claudeRequest, header: ownKey, contentType: stream, status: 200, reply: strings.TrimSuffix(claudeEvents, "data: {\"type\":\"message_stop\"}\n\n"),
			want: usage.Record{Requested: claude, Model: claude, Provider: "anthropic", Status: 200}},
		{name: "strange_tokens", path: "/v1/messages", body: claudeRequest, header: ownKey, contentType: "application/json", status: 200, reply: `{"usage":{"input_tokens":"many","output_tokens":1}}`,
			want: usage.Record{Requested: claude, Model: claude, Provider: "anthropic", Status: 200}},
		{name: "negative_tokens", path: "/v1/messages", body: claudeRequest, header: ownKey, contentType: "application/json", status: 200, reply: `{"usage":{"input_tokens":-5,"output_tokens":1}}`,
			want: usage.Record{Requested: claude, Model: claude, Provider: "anthropic", Status: 200}},
		{name: "negative_output", path: "/v1/messages", body: claudeRequest, header: ownKey, contentType: "application/json", status: 200, reply: `{"usage":{"input_tokens":5,"output_tokens":-1}}`,
			want: usage.Record{Requested: claude, Model: claude, Provider: "anthropic", Status: 200}},
		{name: "paid_strange_tokens", path: "/v1/chat/completions", body: paidBody, contentType: "application/json", status: 200, reply: `{"usage":{"prompt_tokens":"many","cost":0.25}}`,
			want: usage.Record{Requested: paidModel, Model: paidModel, Provider: "openrouter", Status: 200, Cost: &quarter}},
		{name: "local", path: "/v1/chat/completions", body: localRequest, contentType: "application/json", status: 200, reply: openAIReply,
			want: usage.Record{Requested: "orca/batch", Model: "local", Provider: "ollama", Status: 200, Tokens: all}},
		{name: "local_stream", path: "/v1/chat/completions", body: localRequest, contentType: stream, status: 200, reply: openAIEvents,
			want: usage.Record{Requested: "orca/batch", Model: "local", Provider: "ollama", Status: 200, Tokens: &usage.Tokens{Input: 325, Output: 7}}},
		{name: "local_stream_without_usage", path: "/v1/chat/completions", body: localRequest, contentType: stream, status: 200, reply: "data: {\"choices\":[]}\n\ndata: [DONE]\n\n",
			want: usage.Record{Requested: "orca/batch", Model: "local", Provider: "ollama", Status: 200}},
		{name: "paid", path: "/v1/chat/completions", body: paidBody, contentType: "application/json", status: 200, reply: openAIReply,
			want: usage.Record{Requested: paidModel, Model: paidModel, Provider: "openrouter", Status: 200, Tokens: all, Cost: &quarter}},
		{name: "paid_error", path: "/v1/chat/completions", body: paidBody, contentType: "application/json", status: 429, reply: `{"error":{}}`,
			want: usage.Record{Requested: paidModel, Model: paidModel, Provider: "openrouter", Status: 429, Cost: &nothing}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			orca, dir := startRecordingOrca(t, nil)
			answer := replyWith(test.status, test.contentType, test.reply)
			handler := func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(20 * time.Millisecond) // the clock on Windows moves in steps of up to 16 ms
				answer(w, r)
			}
			orca.cloud.handle = handler
			if test.want.Provider == "ollama" {
				local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/ps":
						// Failures mean Orca has gone, which the test notices.
						io.WriteString(w, `{"models":[{"name":"local:latest","context_length":1000}]}`)
					case "/api/generate":
						io.WriteString(w, `{}`)
					default:
						handler(w, r)
					}
				}))
				defer local.Close()
				orca, dir = startRecordingOrca(t, func(o *Options) { o.OllamaURL = mustParseURL(t, local.URL) })
			}
			header := map[string]string{"Authorization": "", keyHeader: orca.openKey}
			for name, value := range test.header {
				header[name] = value
			}

			resp, reply := post(t, orca.address+test.path, test.body, header)
			if resp.StatusCode != test.status || reply != test.reply {
				t.Errorf("Reply = %d %q, want %d %q", resp.StatusCode, reply, test.status, test.reply)
			}

			got := waitForRecords(t, dir, 1)[0]
			if since := time.Since(got.Time); since < 0 || since > time.Minute {
				t.Errorf("Time = %v, want about now", got.Time)
			}
			if got.Seconds <= 0 || got.Seconds > 60 {
				t.Errorf("Seconds = %v, want a short time", got.Seconds)
			}
			test.want.App = "open"
			if diff := diffRecords(got, test.want); diff != "" {
				t.Errorf("Record is wrong: %s", diff)
			}

			wantFiles := 1
			if test.path != "/v1/messages" { // then Orca chose the model
				waitForChoices(t, dir, 1)
				wantFiles = 2
			}
			files, err := filepath.Glob(filepath.Join(dir, "*"))
			if err != nil || len(files) != wantFiles {
				t.Fatalf("Record files = %q, error %v, want %d", files, err, wantFiles)
			}
			for _, file := range files {
				content, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				for _, secret := range []string{"private words", "own-key", orca.openKey, "anthropic-key", "openrouter-key"} {
					if strings.Contains(string(content), secret) {
						t.Errorf("%s contains %q:\n%s", file, secret, content)
					}
				}
			}
		})
	}
}

// diffRecords describes how got differs from want, apart from the times. It
// returns "" if they match.
func diffRecords(got, want usage.Record) string {
	var b strings.Builder
	if (got.Tokens == nil) != (want.Tokens == nil) || got.Tokens != nil && *got.Tokens != *want.Tokens {
		fmt.Fprintf(&b, "tokens = %+v, want %+v; ", got.Tokens, want.Tokens)
	}
	if (got.Cost == nil) != (want.Cost == nil) || got.Cost != nil && *got.Cost != *want.Cost {
		fmt.Fprintf(&b, "cost = %v, want %v; ", got.Cost, want.Cost)
	}
	got.Time, got.Seconds, got.Tokens, got.Cost = time.Time{}, 0, nil, nil
	want.Time, want.Seconds, want.Tokens, want.Cost = time.Time{}, 0, nil, nil
	if got != want {
		fmt.Fprintf(&b, "other fields = %+v, want %+v", got, want)
	}
	return b.String()
}

func TestFastReplyIsRecorded(t *testing.T) {
	const tokens = `"usage":{"input_tokens":30,"output_tokens":4}`
	fast := usage.Record{App: "open", Requested: "claude-sonnet-5-6", Model: "local", Provider: "ollama", Status: 200, Tokens: &usage.Tokens{Input: 30, Output: 4}}
	tests := []struct {
		name, contentType, reply string
		want                     usage.Record
	}{
		{name: "whole", contentType: "application/json", reply: strings.Replace(goodTitle, `{"content"`, `{`+tokens+`,"content"`, 1), want: fast},
		{name: "streamed", contentType: "text/event-stream", reply: strings.Replace(goodTitleStream, `"delta":{"stop_reason":"end_turn"}`, `"delta":{"stop_reason":"end_turn"},`+tokens, 1), want: fast},
		// Only Claude's answer counts if the local one can't be used.
		{name: "unusable", contentType: "application/json", reply: `{}`,
			want: usage.Record{App: "open", Requested: "claude-sonnet-5-6", Model: "claude-sonnet-5-6", Provider: "anthropic", Status: 200}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			const delay = 30 * time.Millisecond
			dir := t.TempDir()
			anthropic, ollama := newFakeProvider(t), newFakeProvider(t)
			ollama.contentType, ollama.reply, ollama.delay = test.contentType, test.reply, delay
			anthropic.delay = delay
			store := newKeyStore(t)
			key, err := store.Create("open", true)
			if err != nil {
				t.Fatalf("Creating a key: %v", err)
			}
			orca := New(Options{
				AnthropicURL: anthropic.url, OllamaURL: ollama.url, Models: localPool, FastModel: "local", MaxWait: 5 * time.Second,
				Keys: store, Logger: slog.New(slog.DiscardHandler), Usage: usage.NewLog(dir),
			})
			if err := orca.MeasureLocalModels(t.Context()); err != nil {
				t.Fatalf("Measuring the fake local model: %v", err)
			}
			server := httptest.NewServer(orca)
			defer server.Close()

			post(t, server.URL+"/v1/messages", titleRequest, map[string]string{classHeader: "auxiliary", keyHeader: key, "Authorization": "", "X-Api-Key": "own-key"})

			got := waitForRecords(t, dir, 1)[0]
			if diff := diffRecords(got, test.want); diff != "" {
				t.Errorf("Record is wrong: %s", diff)
			}
			// The clock on Windows moves in steps of up to 16 ms.
			if want := (delay - 16*time.Millisecond).Seconds(); got.Seconds < want {
				t.Errorf("Seconds = %v, want at least %v", got.Seconds, want)
			}
		})
	}
}

// Requests to the same provider share a proxy, so their replies must not mix.
func TestConcurrentRequestsAreRecordedSeparately(t *testing.T) {
	orca, dir := startRecordingOrca(t, nil)
	var arrived sync.WaitGroup
	arrived.Add(2)
	orca.cloud.handle = func(w http.ResponseWriter, r *http.Request) {
		arrived.Done()
		arrived.Wait() // both requests are now running
		fmt.Fprintf(w, `{"usage":{"input_tokens":%s,"output_tokens":1}}`, r.Header.Get("Test-Tokens"))
	}
	want := map[string]int64{"claude-a": 11, "claude-b": 22}
	var wg sync.WaitGroup
	for model, tokens := range want {
		wg.Go(func() {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, orca.address+"/v1/messages", strings.NewReader(`{"model":"`+model+`"}`))
			if err != nil {
				t.Errorf("Creating request: %v", err)
				return
			}
			req.Header.Set(keyHeader, orca.openKey)
			req.Header.Set("X-Api-Key", "own-key")
			req.Header.Set("Test-Tokens", strconv.FormatInt(tokens, 10))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Errorf("Sending request: %v", err)
				return
			}
			defer resp.Body.Close()
			reply, err := io.ReadAll(resp.Body)
			if wantReply := fmt.Sprintf(`{"usage":{"input_tokens":%d,"output_tokens":1}}`, tokens); err != nil || string(reply) != wantReply {
				t.Errorf("Reply to %s = %q, error %v, want %q", model, reply, err, wantReply)
			}
		})
	}
	wg.Wait()
	for _, got := range waitForRecords(t, dir, 2) {
		if got.Tokens == nil || got.Tokens.Input != want[got.Model] {
			t.Errorf("Tokens for %s = %+v, want %d input tokens", got.Model, got.Tokens, want[got.Model])
		}
	}
}

// Orca must not keep a huge reply in memory, but the app still gets all of it.
func TestHugeReplyIsNotMeasured(t *testing.T) {
	huge := strings.Repeat("x", maxUnread+1<<20)
	replies := map[string]string{
		"application/json":  `{"content":"` + huge + `","usage":{"input_tokens":1,"output_tokens":1,"cost":0.25}}`,
		"text/event-stream": "data: {\"content\":\"" + huge + "\"}\n\n" + chatStream,
	}
	for contentType, reply := range replies {
		t.Run(contentType, func(t *testing.T) {
			orca, dir := startRecordingOrca(t, nil)
			orca.cloud.handle = replyWith(http.StatusOK, contentType, reply)
			if _, got := orca.post(t, "/v1/chat/completions", paidBody); got != reply {
				t.Errorf("Reply has %d bytes, want the original %d", len(got), len(reply))
			}
			got := waitForRecords(t, dir, 1)[0]
			if got.Tokens != nil {
				t.Errorf("Tokens = %+v, want none", got.Tokens)
			}
			waitForLog(t, orca.logs, "Cost is unknown")
		})
	}
}

func TestCompressedReplyToOwnCredentialIsRead(t *testing.T) {
	orca, dir := startRecordingOrca(t, nil)
	const reply = `{"usage":{"input_tokens":30,"output_tokens":4}}`
	orca.cloud.handle = func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Header.Get("Accept-Encoding"), "gzip"; got != want {
			t.Errorf("Provider received Accept-Encoding = %q, want %q", got, want)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		// Failures mean Orca has gone, which the test notices.
		zip := gzip.NewWriter(w)
		io.WriteString(zip, reply)
		zip.Close()
	}
	resp, got := post(t, orca.address+"/v1/messages", `{"model":"claude-opus-5-5"}`, map[string]string{
		keyHeader: orca.openKey, "Authorization": "", "X-Api-Key": "own-key", "Accept-Encoding": "br, gzip",
	})
	if got != reply || resp.Header.Get("Content-Encoding") != "" {
		t.Errorf("Reply = %q with Content-Encoding %q, want %q without one", got, resp.Header.Get("Content-Encoding"), reply)
	}
	if tokens := waitForRecords(t, dir, 1)[0].Tokens; tokens == nil || tokens.Input != 30 {
		t.Errorf("Tokens = %+v, want 30 input tokens", tokens)
	}
}

func TestCancelledRequestsAreRecorded(t *testing.T) {
	orca, dir := startRecordingOrca(t, nil)
	orca.cloud.handle = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// A failure means Orca has gone, which the test notices.
		io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}
	for i, body := range []string{`{"model":"claude-opus-5-5"}`, paidBody} {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, orca.address+"/v1/messages", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(keyHeader, orca.openKey)
		req.Header.Set("X-Api-Key", "own-key") // not used for OpenRouter
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Sending request: %v", err)
		}
		defer resp.Body.Close()
		if _, err := resp.Body.Read(make([]byte, 1)); err != nil {
			t.Fatalf("Reading the start of the reply: %v", err)
		}
		cancel()

		got := waitForRecords(t, dir, i+1)[i]
		if got.Status != 200 || got.Tokens != nil {
			t.Errorf("Record = %+v, want status 200 without tokens", got)
		}
		if paid := body == paidBody; paid != (got.Cost != nil) {
			t.Errorf("Record of %s has cost %v, want one = %t", body, got.Cost, paid)
		} else if paid && float64(*got.Cost)/1e9 != orca.spent(t) {
			t.Errorf("Cost = %v, want the $%v that counts as spent", got.Cost, orca.spent(t))
		}
	}
}

func TestUnreachableProviderIsRecorded(t *testing.T) {
	orca, dir := startRecordingOrca(t, func(o *Options) { o.AnthropicURL = &url.URL{Scheme: "http", Host: "127.0.0.1:1"} })
	const body = `{"model":"claude-opus-5-5","max_tokens":10,"messages":[]}`
	nothing := spending.Amount(0)
	for i, test := range []struct {
		credential string
		wantCost   *spending.Amount
	}{
		{credential: "own-key"},
		{wantCost: &nothing}, // Orca would have paid
	} {
		post(t, orca.address+"/v1/messages", body, map[string]string{keyHeader: orca.openKey, "Authorization": "", "X-Api-Key": test.credential})
		want := usage.Record{App: "open", Requested: "claude-opus-5-5", Model: "claude-opus-5-5", Provider: "anthropic", Cost: test.wantCost}
		if diff := diffRecords(waitForRecords(t, dir, i+1)[i], want); diff != "" {
			t.Errorf("Record with credential %q is wrong: %s", test.credential, diff)
		}
	}
}

// Only requests that Orca sent to a model count.
func TestOtherRequestsAreNotRecorded(t *testing.T) {
	orca, dir := startRecordingOrca(t, nil)
	for _, request := range []struct{ path, key, body string }{
		{path: countTokensPath, key: orca.openKey, body: `{"model":"claude-opus-5-5"}`},
		{path: "/v1/messages", key: orca.localKey, body: `{"model":"claude-opus-5-5"}`},
		{path: "/v1/messages", key: orca.openKey, body: `{"model":"unknown"}`},
		{path: "/v1/messages", key: orca.openKey, body: `{"model":"claude- some private words"}`},
		{path: "/v1/messages", key: "wrong", body: `{"model":"claude-opus-5-5"}`},
	} {
		post(t, orca.address+request.path, request.body, map[string]string{keyHeader: request.key})
	}
	// Records are added in order, so the last request shows that the others had none.
	post(t, orca.address+"/v1/messages", `{"model":"claude-last"}`, map[string]string{keyHeader: orca.openKey})
	if got, want := waitForRecords(t, dir, 1)[0].Model, "claude-last"; got != want {
		t.Errorf("Recorded model = %q, want %q", got, want)
	}
}

func TestUnsavedUsageDoesNotStopRequests(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	orca, _ := startRecordingOrca(t, func(o *Options) { o.Usage = usage.NewLog(blocked) })
	if resp, reply := orca.post(t, "/v1/chat/completions", paidBody); resp.StatusCode != http.StatusOK || reply != chatReply {
		t.Errorf("Reply = %d %q, want %d %q", resp.StatusCode, reply, http.StatusOK, chatReply)
	}
	waitForLog(t, orca.logs, "Recording usage")
}

func TestHealth(t *testing.T) {
	orca, _ := startRecordingOrca(t, nil)
	resp, err := http.Get(orca.address + HealthPath) // without a key
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK || string(reply) != HealthReply {
		t.Errorf("Reply = %d %q, error %v, want %d %q", resp.StatusCode, reply, err, http.StatusOK, HealthReply)
	}
}
