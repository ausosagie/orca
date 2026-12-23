package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ausosagie/orca/internal/usage"
)

const autoBody = `{"model":"orca/auto","max_tokens":100,"messages":[{"role":"user","content":"Hi"}]}`

// localReplyText is what the fake local model says, unlike chatReply.
const localReplyText = `{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`

// autoOrca is a running Orca that can choose between a fake local model, which
// reads 500 tokens in a second and holds 1,000, and a fake OpenRouter.
type autoOrca struct {
	paidOrca
	usageDir string
	local    *atomic.Pointer[http.HandlerFunc] // how the local model replies
	measured *atomic.Int32                     // speed tests so far
}

// startAutoOrca starts an autoOrca. If measure is true, it already knows the local
// model's speed.
func startAutoOrca(t *testing.T, measure bool, change func(*Options)) autoOrca {
	t.Helper()
	orca := autoOrca{usageDir: t.TempDir(), local: new(atomic.Pointer[http.HandlerFunc]), measured: new(atomic.Int32)}
	orca.replyLocally(replyWith(http.StatusOK, "application/json", localReplyText))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Failed writes mean Orca has gone, which the test notices.
		switch r.URL.Path {
		case "/api/ps":
			io.WriteString(w, `{"models":[{"name":"local:latest","context_length":1000}]}`)
		case "/api/generate":
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("Fake Ollama could not read the request body: %v", err)
			}
			if strings.Contains(string(body), "num_predict") {
				orca.measured.Add(1)
			}
			io.WriteString(w, `{"prompt_eval_count":500,"prompt_eval_duration":1000000000}`)
		default:
			(*orca.local.Load())(w, r)
		}
	}))
	t.Cleanup(server.Close)
	orca.paidOrca = startPaidOrca(t, 10, 10, func(o *Options) {
		o.OllamaURL = mustParseURL(t, server.URL)
		o.MaxWait = 500 * time.Millisecond // 250 tokens
		o.Usage = usage.NewLog(orca.usageDir)
		if change != nil {
			change(o)
		}
	})
	if measure {
		orca.waitUntilMeasured(t)
	}
	return orca
}

// waitUntilMeasured sends requests until Orca prefers the local model. The first
// one makes Orca measure it.
func (o autoOrca) waitUntilMeasured(t *testing.T) {
	t.Helper()
	for start := time.Now(); !strings.Contains(o.logs.String(), "local=first"); time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatalf("Orca did not measure the local model within 5s:\n%s", o.logs)
		}
		o.ask(t, autoBody)
	}
}

func (o autoOrca) replyLocally(h http.HandlerFunc) { o.local.Store(&h) }

// ask sends a request and returns which model answered, or the error.
func (o autoOrca) ask(t *testing.T, body string) string {
	t.Helper()
	resp, reply := o.post(t, "/v1/chat/completions", body)
	switch {
	case resp.StatusCode == http.StatusOK && reply == chatReply && resp.Header.Get(destinationHeader) == "openrouter/"+paidModel:
		return "cloud"
	case resp.StatusCode == http.StatusOK && reply == localReplyText && strings.HasSuffix(resp.Header.Get(destinationHeader), "/local"):
		return "local"
	}
	return fmt.Sprintf("%d %s", resp.StatusCode, reply)
}

// chat returns a request with these messages, starting with the user's.
func chat(messages ...string) string {
	var b strings.Builder
	b.WriteString(`{"model":"orca/auto","max_tokens":100,"messages":[{"role":"system","content":"Be nice."}`)
	for i, text := range messages {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		fmt.Fprintf(&b, `,{"role":%q,"content":%q}`, role, text)
	}
	b.WriteString("]}")
	return b.String()
}

// long returns text of about n tokens.
func long(n int) string { return strings.Repeat("word ", n*4/5) }

func TestAutoChoosesByWait(t *testing.T) {
	orca := startAutoOrca(t, true, nil)
	for _, test := range []struct{ name, body, want string }{
		{name: "short", body: chat("Hi"), want: "local"},
		{name: "too_slow", body: chat(long(400)), want: "cloud"},
		{name: "does_not_fit", body: chat(long(1500)), want: "cloud"},
	} {
		if got := orca.ask(t, test.body); got != test.want {
			t.Errorf("%s: answered by %s, want %s", test.name, got, test.want)
		}
	}
	for _, r := range orca.cloud.received() {
		if !strings.Contains(r.body, `"model":"maker/model"`) {
			t.Errorf("OpenRouter received %s, want its own model name", r.body)
		}
	}
}

func TestAutoKeepsConversationTogether(t *testing.T) {
	orca := startAutoOrca(t, true, nil)
	steps := []struct{ name, body, want string }{
		{name: "starts_locally", body: chat("Hi"), want: "local"},
		{name: "stays_local_when_slow", body: chat("Hi", long(400), "More"), want: "local"},
		{name: "leaves_when_too_long", body: chat("Hi", long(1500), "More"), want: "cloud"},
		{name: "starts_in_cloud", body: chat(long(400)), want: "cloud"},
		{name: "stays_in_cloud", body: chat(long(400), "Yes", "More"), want: "cloud"},
		{name: "another_one_is_separate", body: chat("Hello"), want: "local"},
		// The same first words don't make it the same conversation.
		{name: "new_with_long_instructions", body: strings.Replace(chat("Hi"), "Be nice.", long(400), 1), want: "cloud"},
		{name: "new_with_short_instructions", body: chat("Hi"), want: "local"},
	}
	for _, step := range steps {
		if got := orca.ask(t, step.body); got != step.want {
			t.Errorf("%s: answered by %s, want %s", step.name, got, step.want)
		}
	}
}

func TestAutoAvoidsBusyModel(t *testing.T) {
	orca := startAutoOrca(t, true, nil)
	started, release := make(chan struct{}, 10), make(chan struct{})
	orca.replyLocally(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		replyWith(http.StatusOK, "application/json", localReplyText)(w, r)
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, err := http.NewRequest(http.MethodPost, orca.address+"/v1/chat/completions", strings.NewReader(`{"model":"orca/batch","messages":[]}`))
		if err != nil {
			t.Errorf("Creating request: %v", err)
			return
		}
		req.Header.Set(keyHeader, orca.openKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("Sending request: %v", err)
			return
		}
		resp.Body.Close()
	}()
	<-started
	time.AfterFunc(2*time.Second, func() { close(release) }) // or a second local request would never end
	got := orca.ask(t, autoBody)
	<-done
	if got != "cloud" {
		t.Errorf("Answered by %s while the local model was busy, want cloud", got)
	}
}

func TestAutoTriesTheOtherModel(t *testing.T) {
	orca := startAutoOrca(t, true, nil)
	broken := replyWith(http.StatusTooManyRequests, "application/json", `{"error":"cloud is busy"}`)
	working := replyWith(http.StatusOK, "application/json", chatReply)

	orca.cloud.handle = broken
	if got := orca.ask(t, chat(long(300))); got != "local" {
		t.Errorf("With OpenRouter busy: answered by %s, want local", got)
	}
	if got := orca.ask(t, chat(long(1500))); !strings.Contains(got, "429") || !strings.Contains(got, "cloud is busy") {
		t.Errorf("With OpenRouter busy and a long prompt: reply = %s, want OpenRouter's error", got)
	}
	orca.cloud.handle = working
	if got := orca.ask(t, chat(long(300), "Yes", "More")); got != "cloud" {
		t.Errorf("After OpenRouter recovers: answered by %s, want cloud", got)
	}

	orca.replyLocally(replyWith(http.StatusInternalServerError, "application/json", `{"error":"local is broken"}`))
	if got := orca.ask(t, chat("Hi")); got != "cloud" {
		t.Errorf("With the local model broken: answered by %s, want cloud", got)
	}
	orca.cloud.handle = broken
	if got := orca.ask(t, chat("Hi")); !strings.Contains(got, "429") {
		t.Errorf("With both broken: reply = %s, want the last error", got)
	}
}

func TestAutoOverLimitIsLocal(t *testing.T) {
	orca := startAutoOrca(t, false, func(o *Options) { o.Ledger = newLedger(t, 0.01, 0.01) })
	if got := orca.ask(t, autoBody); got != "local" {
		t.Errorf("Answered by %s, want local", got)
	}
	if n := len(orca.cloud.received()); n != 0 {
		t.Errorf("OpenRouter received %d requests, want 0", n)
	}
}

func TestAutoWithoutCloud(t *testing.T) {
	tests := []struct {
		name   string
		change func(*Options)
		key    func(autoOrca) string
	}{
		{name: "local_only_app", key: func(o autoOrca) string { return o.localKey }},
		{name: "no_openrouter_key", change: func(o *Options) { o.OpenRouterKey = "" }},
		{name: "no_limit", change: func(o *Options) { o.Ledger = nil }},
		{name: "no_models", change: func(o *Options) { o.OpenRouterModels = nil }},
		{name: "no_app_keys", change: func(o *Options) { o.Keys = newKeyStore(t) }, key: func(autoOrca) string { return "" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			orca := startAutoOrca(t, false, test.change)
			key := orca.openKey
			if test.key != nil {
				key = test.key(orca)
			}
			header := map[string]string{"Authorization": "", keyHeader: key}
			resp, reply := post(t, orca.address+"/v1/chat/completions", chat(long(400)), header)
			if resp.StatusCode != http.StatusOK || reply != localReplyText {
				t.Errorf("Reply = %d %s, want the local model's", resp.StatusCode, reply)
			}
			// A failure must not reach the cloud either.
			orca.replyLocally(replyWith(http.StatusInternalServerError, "application/json", "{}"))
			if resp, _ := post(t, orca.address+"/v1/chat/completions", autoBody, header); resp.StatusCode != http.StatusInternalServerError {
				t.Errorf("Status with a broken local model = %d, want %d", resp.StatusCode, http.StatusInternalServerError)
			}
			if resp, _ := post(t, orca.address+"/v1/chat/completions", chat(long(1500)), header); resp.StatusCode != http.StatusBadRequest {
				t.Errorf("Status for a long prompt = %d, want %d", resp.StatusCode, http.StatusBadRequest)
			}
			if n := len(orca.cloud.received()); n != 0 {
				t.Errorf("The cloud received %d requests, want 0", n)
			}
		})
	}
}

func TestAutoWithOllamaStopped(t *testing.T) {
	orca := startAutoOrca(t, false, func(o *Options) { o.OllamaURL = mustParseURL(t, "http://127.0.0.1:1") })
	if got := orca.ask(t, autoBody); got != "cloud" {
		t.Errorf("Answered by %s, want cloud", got)
	}
}

func TestAutoMeasuresOnce(t *testing.T) {
	orca := startAutoOrca(t, false, nil)
	if n := orca.measured.Load(); n != 0 {
		t.Errorf("Orca measured the local model %d times before it was needed, want 0", n)
	}
	if got := orca.ask(t, autoBody); got != "cloud" {
		t.Errorf("First request answered by %s, want cloud while the speed is unknown", got)
	}
	orca.waitUntilMeasured(t)
	if n := orca.measured.Load(); n != 1 {
		t.Errorf("Orca measured the local model %d times, want 1", n)
	}
}

func TestAutoStreamIsNotDelayed(t *testing.T) {
	orca := startAutoOrca(t, true, nil)
	release := make(chan struct{})
	defer close(release)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second) // if the stream is held back
	defer cancel()
	orca.replyLocally(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: first\n\n") // a failure means Orca has gone, which the test notices
		w.(http.Flusher).Flush()
		<-release
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, orca.address+"/v1/chat/completions", strings.NewReader(autoBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(keyHeader, orca.openKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Sending request: %v", err)
	}
	defer resp.Body.Close()
	start := make([]byte, len("data: first"))
	if _, err := io.ReadFull(resp.Body, start); err != nil || string(start) != "data: first" {
		t.Errorf("Start of the reply = %q, error %v", start, err)
	}
}

func TestAutoIsRecorded(t *testing.T) {
	orca := startAutoOrca(t, false, nil)
	orca.cloud.handle = replyWith(http.StatusTooManyRequests, "application/json", "{}")
	if got := orca.ask(t, autoBody); got != "local" {
		t.Fatalf("Answered by %s, want local", got)
	}
	records := waitForRecords(t, orca.usageDir, 2)
	for i, want := range []struct {
		model  string
		status int
	}{{model: paidModel, status: 429}, {model: "local", status: 200}} {
		if got := records[i]; got.Requested != "orca/auto" || got.Model != want.model || got.Status != want.status {
			t.Errorf("Record %d = %+v, want orca/auto sent to %s with status %d", i, got, want.model, want.status)
		}
	}
}

func TestAutoUsesFirstCloudModel(t *testing.T) {
	orca := startAutoOrca(t, false, func(o *Options) { o.OpenRouterModels = []string{paidModel, "maker/other"} })
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		// A long prompt never goes to the local model.
		resp, reply := orca.post(t, path, chat(long(1500)))
		if got, want := resp.Header.Get(destinationHeader), "openrouter/"+paidModel; got != want {
			t.Errorf("%s: destination = %q, want %q, reply: %d %s", path, got, want, resp.StatusCode, reply)
		}
	}
}

func TestAutoRetriesAfterBrokenErrorReply(t *testing.T) {
	orca := startAutoOrca(t, true, nil)
	orca.replyLocally(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(http.StatusInternalServerError)
		io.WriteString(w, "x") // and then the connection breaks
	})
	if got := orca.ask(t, autoBody); got != "cloud" {
		t.Errorf("Answered by %s, want cloud", got)
	}
}

func TestAutoWithOllamaStuck(t *testing.T) {
	stuck := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer stuck.Close()
	orca := startAutoOrca(t, false, func(o *Options) { o.OllamaURL = mustParseURL(t, stuck.URL) })
	if got := orca.ask(t, autoBody); got != "cloud" {
		t.Errorf("Answered by %s, want cloud", got)
	}
}

// Each try reloads the model, so failures must not repeat on every request.
func TestAutoFailedMeasurement(t *testing.T) {
	var tries atomic.Int32
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/generate" {
			tries.Add(1)
		}
		io.WriteString(w, `{}`) // no timing; a failed write means Orca has gone
	}))
	defer broken.Close()
	orca := startAutoOrca(t, false, func(o *Options) { o.OllamaURL = mustParseURL(t, broken.URL) })
	orca.ask(t, autoBody)
	waitForLog(t, orca.logs, "Could not measure the batch model")
	before := tries.Load()
	for range 3 {
		if got := orca.ask(t, autoBody); got != "cloud" {
			t.Errorf("Answered by %s, want cloud", got)
		}
	}
	if after := tries.Load(); after != before {
		t.Errorf("Orca called the broken model %d more times, want none", after-before)
	}
}

func TestMeasuringAgainAfterFailure(t *testing.T) {
	ollama := newFakeProvider(t)
	m := New(Options{AnthropicURL: ollama.url, OllamaURL: ollama.url, BatchModel: "local"}).batch
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.measure(cancelled); err == nil {
		t.Fatal("measure succeeded with a cancelled context")
	}
	if m.needsMeasuring(false) {
		t.Error("The model needs measuring right after a failure, want a pause")
	}
	if m.needsMeasuring(true) {
		t.Error("The load time needs measuring right after a failure, want a pause")
	}
	m.retryAt = time.Now()
	if !m.needsMeasuring(false) {
		t.Error("The model doesn't need measuring after the pause")
	}
	if err := m.measure(t.Context()); err != nil {
		t.Fatalf("measure: %v", err)
	}
	if m.needsMeasuring(false) {
		t.Error("The model needs measuring although its speed is known")
	}
}

func TestConversationsAreSafeForConcurrentUse(t *testing.T) {
	var c conversations
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			id, _, _ := conversationID(fmt.Sprint(i), []byte(autoBody))
			c.set(id, localFirst)
			if use, ok := c.get(id); !ok || use != localFirst {
				t.Errorf("get = %q, %t, want %q", use, ok, localFirst)
			}
		})
	}
	wg.Wait()
}

func TestEscapingDoesNotGrowRequests(t *testing.T) {
	const body = `{"messages":"<a href=\"x\">&</a>","model":"m"}`
	got, err := withModel([]byte(body), "m")
	if err != nil || string(got) != body {
		t.Errorf("withModel = %s, %v, want %s", got, err, body)
	}
}

func TestConversationID(t *testing.T) {
	const first = `{"messages":[{"role":"system","content":"Noon"},{"role":"user","content":[{"type":"text","text":"Hi","cache_control":{"type":"ephemeral"}}]}]}`
	base, continues, ok := conversationID("app", []byte(first))
	if !ok || continues {
		t.Fatalf("conversationID = continues %t, ok %t, want a new conversation", continues, ok)
	}
	const reply = `,{"role":"assistant","content":"Yes"},{"role":"user","content":"More"}]}`
	tests := []struct {
		name, app, body         string
		wantSame, wantContinues bool
	}{
		{name: "later_request", app: "app", body: `{"messages":[{"role":"system","content":"One"},{"role":"user","content":[{"type":"text","text":"Hi"}]}` + reply, wantSame: true, wantContinues: true},
		{name: "text_without_list", app: "app", body: `{"messages":[{"role":"user","content":"Hi"}` + reply, wantSame: true, wantContinues: true},
		{name: "other_app", app: "other", body: first},
		{name: "other_text", app: "app", body: strings.Replace(first, "Hi", "Hello", 1)},
	}
	for _, test := range tests {
		got, continues, ok := conversationID(test.app, []byte(test.body))
		if !ok || (got == base) != test.wantSame || continues != test.wantContinues {
			t.Errorf("%s: same = %t, continues = %t, ok = %t, want %t, %t, true", test.name, got == base, continues, ok, test.wantSame, test.wantContinues)
		}
	}
	for _, body := range []string{`{}`, `{"messages":[]}`, `{"messages":"x"}`, `{"messages":[{"role":"system","content":"Hi"}]}`} {
		if _, _, ok := conversationID("app", []byte(body)); ok {
			t.Errorf("conversationID(%s) found a conversation, want none", body)
		}
	}
}

func TestConversationsAreForgotten(t *testing.T) {
	var c conversations
	for i := range maxConversations + 10 {
		id, _, _ := conversationID(fmt.Sprint(i), []byte(autoBody))
		c.set(id, localFirst)
	}
	if n := len(c.uses); n > maxConversations {
		t.Errorf("%d conversations are remembered, want at most %d", n, maxConversations)
	}
	id, _, _ := conversationID("old", []byte(autoBody))
	c.uses[id] = conversation{use: localFirst, last: time.Now().Add(-2 * conversationLife)}
	if _, ok := c.get(id); ok {
		t.Error("An old conversation is still remembered")
	}
	c.uses[id] = conversation{use: localFirst, last: time.Now().Add(-conversationLife / 2)}
	if _, ok := c.get(id); !ok || time.Since(c.uses[id].last) > time.Minute {
		t.Errorf("found = %t, last used %v ago, want a conversation that was just used", ok, time.Since(c.uses[id].last))
	}
}
