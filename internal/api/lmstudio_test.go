package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ausosagie/orca/internal/keys"
	"github.com/ausosagie/orca/internal/router"
	"github.com/ausosagie/orca/internal/usage"
)

// Like localPool and testPool, with the local model in LM Studio.
var (
	lmStudioPool     = []router.Model{{Name: "local", Provider: router.LMStudio, Tier: router.TierMedium}}
	lmStudioAndCloud = append(slices.Clone(lmStudioPool), testPool[1])
)

func TestLMStudioBatchRouting(t *testing.T) {
	var gotAuth, gotAPIKey, gotCookie, gotModel string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/models", func(w http.ResponseWriter, r *http.Request) {
		writeReply(t, w, `{"models":[{"key":"meta/muse-glimmer-1.5","loaded_instances":[{"id":"muse-1","config":{"context_length":1024}},{"id":"muse-2","config":{"context_length":8192}}]}]}`)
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
		writeReply(t, w, `{"id":"chat-1","choices":[{"message":{"role":"assistant","content":"bonjour"}}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`)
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
		Models:       []router.Model{{Name: "meta/muse-glimmer-1.5", Provider: router.LMStudio, Tier: router.TierLow}},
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
	if gotModel != "muse-2" {
		t.Errorf("forwarded model = %q, want the ID of the largest copy %q", gotModel, "muse-2")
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

// fakeLMStudio holds one model, "local", and reads 500 tokens in a second. Tests
// may change its fields, with mu held once Orca has its address.
type fakeLMStudio struct {
	url *url.URL

	mu          sync.Mutex
	copies      []int // the context length of each loaded copy, called copy-1 and so on
	loadContext int   // context length of a copy that Orca loads
	loadSeconds float64
	loadStatus  int           // of the reply to a load
	measureTime time.Duration // how long a speed test takes
	loads       int
	forwarded   []string // the model named in each request from an app
	reply       string
}

func newFakeLMStudio(t *testing.T, copies ...int) *fakeLMStudio {
	t.Helper()
	f := &fakeLMStudio{copies: copies, loadContext: 1000, loadSeconds: 0.001, loadStatus: http.StatusOK, reply: localReplyText}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/chat" {
			f.mu.Lock()
			wait := f.measureTime
			f.mu.Unlock()
			select {
			case <-time.After(wait):
			case <-r.Context().Done():
				return // Orca stopped waiting
			}
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/models":
			var list []string
			for i, length := range f.copies {
				list = append(list, fmt.Sprintf(`{"id":"copy-%d","config":{"context_length":%d}}`, i+1, length))
			}
			writeReply(t, w, `{"models":[{"key":"local","loaded_instances":[`+strings.Join(list, ",")+`]}]}`)
		case "/api/v1/models/load":
			var body struct {
				Model string `json:"model"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Model != "local" {
				t.Errorf("Fake LM Studio was asked to load %q (%v), want %q", body.Model, err, "local")
			}
			f.loads++
			if f.loadStatus != http.StatusOK {
				http.Error(w, "out of memory", f.loadStatus)
				return
			}
			f.copies = append(f.copies, f.loadContext)
			writeReply(t, w, fmt.Sprintf(`{"instance_id":"copy-%d","load_time_seconds":%g,"load_config":{"context_length":%d}}`, len(f.copies), f.loadSeconds, f.loadContext))
		case "/api/v1/chat":
			writeReply(t, w, `{"stats":{"input_tokens":500,"time_to_first_token_seconds":1}}`)
		default:
			var body struct {
				Model string `json:"model"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("Fake LM Studio could not read a request for %s: %v", r.URL.Path, err)
			}
			f.forwarded = append(f.forwarded, body.Model)
			writeReply(t, w, f.reply)
		}
	}))
	t.Cleanup(server.Close)
	f.url = mustParseURL(t, server.URL)
	return f
}

// set replaces the loaded copies.
func (f *fakeLMStudio) set(copies ...int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.copies = copies
}

// lastModel returns the model named in the last request from an app.
func (f *fakeLMStudio) lastModel() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.forwarded) == 0 {
		return ""
	}
	return f.forwarded[len(f.forwarded)-1]
}

func (f *fakeLMStudio) counts() (loads, forwarded int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.loads, len(f.forwarded)
}

func TestLMStudioContextIsCheckedEachTime(t *testing.T) {
	lm := newFakeLMStudio(t)
	server := httptest.NewServer(New(Options{
		AnthropicURL: mustParseURL(t, "http://127.0.0.1:1"),
		LMStudioURL:  lm.url,
		Models:       lmStudioPool,
		Keys:         newKeyStore(t),
		Logger:       slog.New(slog.DiscardHandler),
	}))
	t.Cleanup(server.Close)
	body := `{"model":"orca/batch","messages":[{"role":"user","content":"` + long(400) + `"}]}`

	for _, test := range []struct {
		name      string
		copies    []int
		wantModel string // "" if the prompt is too long
	}{
		{name: "fits", copies: []int{8000}, wantModel: "copy-1"},
		{name: "reloaded_smaller", copies: []int{100}},
		{name: "only_the_second_copy_is_large_enough", copies: []int{100, 8000}, wantModel: "copy-2"},
		{name: "no_room_for_a_reply", copies: []int{400}}, // the prompt is about 344 tokens
	} {
		lm.set(test.copies...)
		_, before := lm.counts()
		resp, reply := post(t, server.URL+"/v1/chat/completions", body, nil)
		_, after := lm.counts()
		if test.wantModel == "" {
			if resp.StatusCode != http.StatusBadRequest || !strings.Contains(reply, "too long") {
				t.Errorf("%s: reply = %d %s, want %d saying too long", test.name, resp.StatusCode, reply, http.StatusBadRequest)
			}
			if after != before {
				t.Errorf("%s: LM Studio received the prompt, want it refused", test.name)
			}
			continue
		}
		if resp.StatusCode != http.StatusOK || after != before+1 {
			t.Errorf("%s: reply = %d %s after %d requests to LM Studio, want %d after 1", test.name, resp.StatusCode, reply, after-before, http.StatusOK)
			continue
		}
		if got := lm.lastModel(); got != test.wantModel {
			t.Errorf("%s: request was for %q, want %q", test.name, got, test.wantModel)
		}
	}
}

func TestLMStudioRefusesLocalOnlyKey(t *testing.T) {
	lm := newFakeLMStudio(t) // nothing is loaded, so a refusal must come before loading
	orca := startPaidOrca(t, 10, 10, func(o *Options) {
		o.LMStudioURL, o.Models = lm.url, lmStudioAndCloud
		o.FastModel = "local"
		o.MaxWait = 5 * time.Second
	})
	const gemini = `{"contents":[{"role":"user","parts":[{"text":"secret"}]}]}`
	const claude = `{"model":"claude-haiku-5-5","max_tokens":10,"messages":[{"role":"user","content":"secret"}]}`
	for _, test := range []struct {
		name, path, body string
		ownKey           bool // whether the app also has its own key for Anthropic
	}{
		{name: "openai_batch", path: "/v1/chat/completions", body: `{"model":"orca/batch","messages":[{"role":"user","content":"secret"}]}`},
		{name: "openai_auto", path: "/v1/chat/completions", body: autoBody},
		{name: "anthropic_batch", path: "/v1/messages", body: `{"model":"orca/batch","max_tokens":10,"messages":[{"role":"user","content":"secret"}]}`},
		{name: "anthropic_auto", path: "/v1/messages", body: autoBody},
		{name: "gemini_batch", path: "/v1beta/models/orca/batch:generateContent", body: gemini},
		{name: "gemini_auto_stream", path: "/v1beta/models/orca/auto:streamGenerateContent?alt=sse", body: gemini},
		{name: "openai_low", path: "/v1/chat/completions", body: chatAs("orca/low")},
		{name: "openai_above_every_tier", path: "/v1/chat/completions", body: chatAs("orca/max")},
		{name: "side_request", path: "/v1/messages", body: claude},
		{name: "side_request_with_own_key", path: "/v1/messages", body: claude, ownKey: true},
	} {
		header := map[string]string{"Authorization": "Bearer " + orca.localKey, classHeader: "auxiliary"}
		if test.ownKey {
			header = map[string]string{keyHeader: orca.localKey, "X-Api-Key": "own-key", classHeader: "auxiliary"}
		}
		resp, reply := post(t, orca.address+test.path, test.body, header)
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(reply, "local-only") {
			t.Errorf("%s: reply = %d %s, want %d saying local-only", test.name, resp.StatusCode, reply, http.StatusForbidden)
		}
		if strings.Contains(reply, "available") || strings.Contains(reply, "orca/") {
			t.Errorf("%s: reply = %s, want it not to suggest a model that is refused too", test.name, reply)
		}
	}
	if loads, forwarded := lm.counts(); loads != 0 || forwarded != 0 {
		t.Errorf("LM Studio got %d loads and %d prompts, want none", loads, forwarded)
	}
	if n := len(orca.cloud.received()); n != 0 {
		t.Errorf("Cloud providers received %d requests, want 0", n)
	}
}

// The pool leaves LM Studio out for these apps, but sending must not depend on that.
func TestSendToLocalRefusesLocalOnlyApp(t *testing.T) {
	lm := newFakeLMStudio(t, 1000)
	orca := startAutoOrca(t, false, func(o *Options) { o.LMStudioURL, o.Models = lm.url, lmStudioPool })
	body := []byte(chatAs("local"))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
	orca.server.sendToLocal(rec, req, appRequest{app: keys.App{Name: "private"}, body: body, requested: "local"}, orca.server.local["local"])
	if rec.Code != http.StatusForbidden {
		t.Errorf("Status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	if _, forwarded := lm.counts(); forwarded != 0 {
		t.Errorf("LM Studio received %d requests, want 0", forwarded)
	}
}

// The user can change the context in LM Studio before Orca loads the model again.
func TestLMStudioContextAfterUnload(t *testing.T) {
	for _, name := range []string{"orca/batch", "orca"} {
		t.Run(name, func(t *testing.T) {
			lm := newFakeLMStudio(t)
			lm.loadContext = 200
			orca := startAutoOrca(t, false, func(o *Options) { o.LMStudioURL, o.Models = lm.url, lmStudioAndCloud })
			if err := orca.server.local["local"].measure(t.Context()); err != nil {
				t.Fatalf("Measuring the fake local model: %v", err)
			}
			lm.mu.Lock()
			lm.copies, lm.loadContext = nil, 8000
			lm.mu.Unlock()
			body := `{"model":"` + name + `","messages":[{"role":"user","content":"` + long(200) + `"}]}`
			if got := orca.ask(t, body); got != "local" {
				t.Errorf("Answered by %s, want local, which would now load with a larger context", got)
			}
		})
	}
}

// A cloud model that is busy doesn't make a prompt too long.
func TestCloudErrorWithUnloadedLMStudio(t *testing.T) {
	lm := newFakeLMStudio(t)
	orca := startAutoOrca(t, false, func(o *Options) { o.LMStudioURL, o.Models = lm.url, lmStudioAndCloud })
	if err := orca.server.local["local"].measure(t.Context()); err != nil {
		t.Fatalf("Measuring the fake local model: %v", err)
	}
	lm.set()
	before, _ := lm.counts()
	orca.cloud.handle = replyWith(http.StatusTooManyRequests, "application/json", `{"error":{"message":"busy"}}`)
	body := chat(strings.Repeat("long ", 1500))
	for range 2 {
		resp, reply := orca.post(t, "/v1/chat/completions", body)
		if resp.StatusCode != http.StatusTooManyRequests {
			t.Errorf("Reply = %d %s, want the cloud model's %d", resp.StatusCode, reply, http.StatusTooManyRequests)
		}
	}
	if loads, _ := lm.counts(); loads != before {
		t.Errorf("Orca loaded the local model %d times, want 0", loads-before)
	}
}

func TestConversationWaitsForLoadTime(t *testing.T) {
	lm := newFakeLMStudio(t, 1000) // loaded, so measuring can't tell how long loading takes
	orca := startAutoOrca(t, true, func(o *Options) { o.LMStudioURL, o.Models = lm.url, lmStudioAndCloud })
	lm.set()
	if got := orca.ask(t, chat("Start")); got != "cloud" {
		t.Fatalf("With the load time unknown: answered by %s, want cloud", got)
	}
	for start := time.Now(); !orca.server.local["local"].isMeasured(true) || orca.server.localRequests.Load() > 0; time.Sleep(time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("Orca did not measure the load time within 5s")
		}
	}
	if got := orca.ask(t, chat("Start", "OK", "Next")); got != "local" {
		t.Errorf("With the load time known: answered by %s, want local", got)
	}
}

func TestLMStudioAuto(t *testing.T) {
	lm := newFakeLMStudio(t, 1000) // loaded before Orca measures it
	orca := startAutoOrca(t, true, func(o *Options) { o.LMStudioURL, o.Models = lm.url, lmStudioAndCloud })
	if got := orca.ask(t, chat("Loaded")); got != "local" {
		t.Errorf("with the model loaded, answered by %s, want local", got)
	}
	if loads, _ := lm.counts(); loads != 0 {
		t.Errorf("Orca loaded %d copies of a loaded model, want 0", loads)
	}

	// Nobody knows how long it takes to load, so Orca must find out first. That must
	// go on after the request that starts it, so it takes longer than one.
	lm.mu.Lock()
	lm.copies, lm.measureTime = nil, 100*time.Millisecond
	lm.mu.Unlock()
	if got := orca.ask(t, chat("Unloaded")); got != "cloud" {
		t.Errorf("with the load time unknown, answered by %s, want cloud", got)
	}
	for start := time.Now(); ; time.Sleep(5 * time.Millisecond) {
		if loads, _ := lm.counts(); loads == 1 {
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatal("Orca did not measure the load time within 5s")
		}
	}
	// Each try spends some of the app's limit, so there shouldn't be many.
	for start := time.Now(); orca.ask(t, autoBody) != "local"; time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("Orca did not use the model again within 5s")
		}
	}

	// It loads in a millisecond, so now a request may wait for that.
	lm.set()
	if got := orca.ask(t, chat("Unloaded again")); got != "local" {
		t.Errorf("with a short load time, answered by %s, want local", got)
	}
	if got := orca.ask(t, chat(long(1500))); got != "cloud" {
		t.Errorf("a prompt that doesn't fit was answered by %s, want cloud", got)
	}
}

func TestLMStudioAutoWithSlowLoad(t *testing.T) {
	lm := newFakeLMStudio(t)
	lm.loadSeconds = 10
	orca := startAutoOrca(t, true, func(o *Options) { o.LMStudioURL, o.Models = lm.url, lmStudioAndCloud })
	lm.set()
	before, _ := lm.counts()
	if got := orca.ask(t, chat("Unloaded")); got != "cloud" {
		t.Errorf("with a load time of 10s, answered by %s, want cloud", got)
	}
	if loads, _ := lm.counts(); loads != before {
		t.Errorf("Orca loaded the model %d more times, want 0", loads-before)
	}
}

func TestLMStudioAutoAfterFailedLoad(t *testing.T) {
	lm := newFakeLMStudio(t, 1000)
	orca := startAutoOrca(t, true, func(o *Options) { o.LMStudioURL, o.Models = lm.url, lmStudioAndCloud })
	lm.mu.Lock()
	lm.copies, lm.loadStatus = nil, http.StatusInsufficientStorage
	lm.mu.Unlock()
	orca.ask(t, chat("Unloaded")) // makes Orca measure the load time, which fails
	for start := time.Now(); !strings.Contains(orca.logs.String(), "Could not measure"); time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatalf("Orca did not try to measure the load time within 5s:\n%s", orca.logs)
		}
	}
	lm.set(1000) // the user loads it, and its speed is still known
	// Orca still counts the model as busy for a moment after it logs the failure. The
	// tries are few, because the local model also answers once the limit is spent.
	got := orca.ask(t, chat("Loaded again"))
	for try := 1; got != "local" && try < 5; try++ {
		time.Sleep(100 * time.Millisecond)
		got = orca.ask(t, chat("Loaded again"))
	}
	if got != "local" {
		t.Errorf("answered by %s, want local", got)
	}
}

func TestDraftModelIsRefused(t *testing.T) {
	lm := newFakeLMStudio(t, 8000)
	orca := startPaidOrca(t, 10, 10, func(o *Options) { o.LMStudioURL, o.Models = lm.url, lmStudioAndCloud })
	for _, field := range []string{"draft_model", "Draft_Model"} {
		resp, reply := orca.post(t, "/v1/chat/completions", `{"model":"orca/batch","`+field+`":"other","messages":[]}`)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(reply, "draft_model") {
			t.Errorf("Reply to a request with %s = %d %s, want %d naming the field", field, resp.StatusCode, reply, http.StatusBadRequest)
		}
		if isTextOnly([]byte(`{"messages":[],"` + field + `":"other"}`)) {
			t.Errorf("isTextOnly with %s = true, want false", field)
		}
	}
	if _, forwarded := lm.counts(); forwarded != 0 {
		t.Errorf("LM Studio received %d requests, want 0", forwarded)
	}
}

func TestLMStudioFastModelAfterUnload(t *testing.T) {
	tests := []struct {
		name                  string
		loadedWhenMeasured    bool
		loadContext           int
		wantLocal, wantClaude int
		wantLoads             int // after measuring
	}{
		{name: "load_time_unknown", loadedWhenMeasured: true, loadContext: 1000, wantClaude: 1},
		{name: "loads_quickly", loadContext: 1000, wantLocal: 1, wantLoads: 1},
		{name: "loads_with_a_smaller_context", loadContext: 10, wantClaude: 1, wantLoads: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			lm := newFakeLMStudio(t)
			lm.reply = goodTitle
			if test.loadedWhenMeasured {
				lm.set(1000)
			}
			anthropic := newFakeProvider(t)
			orca := New(Options{
				AnthropicURL:       anthropic.url,
				LMStudioURL:        lm.url,
				Models:             lmStudioPool,
				FastModel:          "local",
				MaxWait:            5 * time.Second,
				ForwardClaudeLogin: true,
				Keys:               newKeyStore(t),
				Logger:             slog.New(slog.DiscardHandler),
			})
			if err := orca.MeasureLocalModels(t.Context()); err != nil {
				t.Fatalf("MeasureLocalModels: %v", err)
			}
			server := httptest.NewServer(orca)
			t.Cleanup(server.Close)
			before, _ := lm.counts()
			lm.mu.Lock()
			lm.copies, lm.loadContext = nil, test.loadContext
			lm.mu.Unlock()

			post(t, server.URL+"/v1/messages", titleRequest, map[string]string{classHeader: "auxiliary"})

			loads, local := lm.counts()
			if got := lm.lastModel(); test.wantLocal > 0 && got != "copy-1" {
				t.Errorf("Request was for %q, want the copy that was loaded, %q", got, "copy-1")
			}
			if claude := len(anthropic.received()); local != test.wantLocal || claude != test.wantClaude {
				t.Errorf("LM Studio got %d requests and Claude %d, want %d and %d", local, claude, test.wantLocal, test.wantClaude)
			}
			if loads-before != test.wantLoads {
				t.Errorf("Orca loaded the model %d times, want %d", loads-before, test.wantLoads)
			}
		})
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
		writeReply(t, w, body)
	})
	mux.HandleFunc("POST /api/v1/chat", func(w http.ResponseWriter, r *http.Request) {
		writeReply(t, w, `{"stats":{"input_tokens":500,"time_to_first_token_seconds":1.0}}`)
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
		writeReply(t, w, goodTitle)
	})
	lmServer := httptest.NewServer(mux)
	t.Cleanup(lmServer.Close)
	anthropic := newFakeProvider(t)
	usageDir := t.TempDir()
	server := New(Options{
		AnthropicURL:       anthropic.url,
		LMStudioURL:        mustParseURL(t, lmServer.URL),
		Models:             lmStudioPool,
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
