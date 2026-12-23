package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ausosagie/orca/internal/router"
)

const (
	// foreignBody is a request in Gemini's format with an output limit that is far
	// above what the other models can write, as the Antigravity CLI sends it.
	foreignBody = `{"contents":[{"role":"user","parts":[{"text":"Hi"}]}],"generationConfig":{"maxOutputTokens":65536}}`

	foreignStream = `event: message_start
data: {"type":"message_start","message":{"id":"m1","usage":{"input_tokens":10,"output_tokens":1}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"%s"}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5,"cost":0.25}}

event: message_stop
data: {"type":"message_stop"}

`
)

func foreignPath(model string) string {
	return "/v1beta/models/" + model + ":streamGenerateContent?alt=sse"
}

func streamSaying(text string) http.HandlerFunc {
	return replyWith(http.StatusOK, "text/event-stream", fmt.Sprintf(foreignStream, text))
}

// startForeignOrca is like startAutoOrca, with models that answer translated
// requests by saying where they are.
func startForeignOrca(t *testing.T, measure bool) autoOrca {
	t.Helper()
	orca := startAutoOrca(t, measure, nil)
	orca.cloud.handle = streamSaying("cloud")
	orca.replyLocally(streamSaying("local"))
	return orca
}

// said returns the text of a whole stream in Gemini's format, or the stream itself
// if it isn't whole.
func said(resp *http.Response, stream string) string {
	var text strings.Builder
	var finish string
	for line := range strings.Lines(stream) {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var event struct {
			Candidates []struct {
				Content struct {
					Parts []struct{ Text string }
				}
				FinishReason string
			}
		}
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return stream
		}
		for _, c := range event.Candidates {
			for _, p := range c.Content.Parts {
				text.WriteString(p.Text)
			}
			finish += c.FinishReason
		}
	}
	if resp.StatusCode != http.StatusOK || finish != "STOP" {
		return fmt.Sprintf("%d %s", resp.StatusCode, stream)
	}
	return text.String()
}

func maxTokens(t *testing.T, body string) int {
	t.Helper()
	var request struct {
		MaxTokens int `json:"max_tokens"`
	}
	if err := json.Unmarshal([]byte(body), &request); err != nil {
		t.Fatalf("Decoding %s: %v", body, err)
	}
	return request.MaxTokens
}

func TestTranslatedForOpenRouter(t *testing.T) {
	orca := startForeignOrca(t, false)
	resp, reply := post(t, orca.address+foreignPath(paidModel)+"&key=app-secret", foreignBody, map[string]string{
		geminiKeyHeader: orca.openKey, "Authorization": "Bearer login", "X-Api-Key": "app-secret", "Cookie": "session", "Accept-Encoding": "br",
	})

	if got := said(resp, reply); got != "cloud" {
		t.Errorf("Reply says %q, want cloud", got)
	}
	if got, want := resp.Header.Get(destinationHeader), "openrouter/"+paidModel; got != want {
		t.Errorf("%s = %q, want %q", destinationHeader, got, want)
	}
	requests := orca.cloud.received()
	if len(requests) != 1 {
		t.Fatalf("OpenRouter received %d requests, want 1", len(requests))
	}
	req := requests[0]
	if req.uri != "/v1/messages" {
		t.Errorf("OpenRouter received a request for %q, want /v1/messages", req.uri)
	}
	if want := `"messages":[{"role":"user","content":[{"type":"text","text":"Hi"}]}]`; !strings.Contains(req.body, want) {
		t.Errorf("OpenRouter received %s, want it to contain %s", req.body, want)
	}
	// The model can't write more, and setting more aside would pass the limit.
	if got := maxTokens(t, req.body); got != 4000 {
		t.Errorf("OpenRouter received max_tokens = %d, want 4000", got)
	}
	if got, want := req.header.Get("Authorization"), "Bearer openrouter-key"; got != want {
		t.Errorf("OpenRouter received Authorization = %q, want %q", got, want)
	}
	for _, name := range []string{geminiKeyHeader, "X-Api-Key", "Cookie", keyHeader} {
		if got := req.header.Values(name); len(got) > 0 {
			t.Errorf("OpenRouter received %s = %q, want none", name, got)
		}
	}
	orca.waitForSpending(t, 0.25)
	rec := waitForRecords(t, orca.usageDir, 1)[0]
	if rec.App != "open" || rec.Requested != paidModel || rec.Provider != "openrouter" || rec.Tokens == nil || rec.Tokens.Output != 5 {
		t.Errorf("Recorded %+v with tokens %+v, want app open, %s from openrouter and 5 tokens out", rec, rec.Tokens, paidModel)
	}
}

func TestTranslatedForLocalModel(t *testing.T) {
	tests := []struct {
		name    string
		limit   string
		wantMin int
		wantMax int
	}{
		// What the prompt leaves of the context of 1,000.
		{name: "too_high", limit: `"maxOutputTokens":65536`, wantMin: 750, wantMax: 999},
		{name: "missing", limit: ``, wantMin: 750, wantMax: 999},
		{name: "low", limit: `"maxOutputTokens":100`, wantMin: 100, wantMax: 100},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			orca := startForeignOrca(t, false)
			requests := make(chan received, 1)
			orca.replyLocally(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("Reading the request: %v", err)
				}
				requests <- received{uri: r.RequestURI, header: r.Header, body: string(data)}
				streamSaying("local")(w, r)
			})
			body := strings.Replace(foreignBody, `"maxOutputTokens":65536`, test.limit, 1)
			resp, reply := orca.postGemini(t, foreignPath("orca/batch")+"&key=app-secret", orca.localKey, body)

			if got := said(resp, reply); got != "local" {
				t.Fatalf("Reply says %q, want local", got)
			}
			req := <-requests
			if req.uri != "/v1/messages" || !strings.Contains(req.body, `"model":"local"`) {
				t.Errorf("Ollama received %s %s, want /v1/messages and the model local", req.uri, req.body)
			}
			if got := maxTokens(t, req.body); got < test.wantMin || got > test.wantMax {
				t.Errorf("Ollama received max_tokens = %d, want from %d to %d", got, test.wantMin, test.wantMax)
			}
			if n := len(orca.cloud.received()); n != 0 {
				t.Errorf("Cloud providers received %d requests, want 0", n)
			}
		})
	}
}

// The method comes after the last colon.
func TestTranslatedModelWithColon(t *testing.T) {
	orca := startPaidOrca(t, 10, 10, func(o *Options) {
		o.Models = []router.Model{{Name: "maker/model:free", Provider: router.OpenRouter, Tier: router.TierLow}}
	})
	orca.cloud.prices = strings.Replace(paidPrices, paidModel, "maker/model:free", 1)
	orca.cloud.handle = streamSaying("cloud")
	resp, reply := orca.postGemini(t, foreignPath("maker/model:free"), orca.openKey, foreignBody)
	if got := said(resp, reply); got != "cloud" {
		t.Errorf("Reply says %q, want cloud", got)
	}
}

func TestTranslatedReplyAfterEarlyStatus(t *testing.T) {
	orca := startForeignOrca(t, false)
	orca.cloud.handle = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusEarlyHints)
		streamSaying("cloud")(w, r)
	}
	resp, reply := orca.postGemini(t, foreignPath(paidModel), orca.openKey, foreignBody)
	if got := said(resp, reply); got != "cloud" {
		t.Errorf("Reply says %q, want cloud", got)
	}
}

// A local model must not keep working for an app that has gone.
func TestTranslatedRequestIsCancelled(t *testing.T) {
	orca := startForeignOrca(t, false)
	started, stopped := make(chan struct{}), make(chan struct{})
	orca.replyLocally(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil { // or a lost connection isn't noticed
			t.Errorf("Reading the request: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
		close(stopped)
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, orca.address+foreignPath("orca/batch"), strings.NewReader(foreignBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(geminiKeyHeader, orca.localKey)
	go func() {
		<-started
		cancel()
	}()
	if resp, err := http.DefaultClient.Do(req); err == nil {
		io.Copy(io.Discard, resp.Body) // ends with an error once the request is cancelled
		resp.Body.Close()
	}
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Error("The local model was still working 5s after the app disconnected")
	}
}

func TestTranslatedForAuto(t *testing.T) {
	orca := startForeignOrca(t, false)
	orca.replyLocally(replyWith(http.StatusOK, "application/json", localReplyText))
	orca.cloud.handle = replyWith(http.StatusOK, "application/json", chatReply)
	orca.waitUntilMeasured(t)
	orca.cloud.handle = streamSaying("cloud")
	orca.replyLocally(streamSaying("local"))

	turn := func(texts ...string) string {
		var contents []string
		for i, text := range texts {
			role := []string{"user", "model"}[i%2]
			contents = append(contents, fmt.Sprintf(`{"role":%q,"parts":[{"text":%q}]}`, role, text))
		}
		return `{"contents":[` + strings.Join(contents, ",") + `],"generationConfig":{"maxOutputTokens":100}}`
	}
	ask := func(key, body string) string {
		resp, reply := orca.postGemini(t, foreignPath("orca/auto"), key, body)
		return said(resp, reply)
	}
	for _, step := range []struct{ name, body, want string }{
		{name: "short", body: turn("Hi"), want: "local"},
		{name: "stays_local_when_slow", body: turn("Hi", long(400), "More"), want: "local"},
		{name: "too_slow", body: turn(long(400)), want: "cloud"},
		{name: "stays_in_cloud", body: turn(long(400), "Yes", "More"), want: "cloud"},
	} {
		if got := ask(orca.openKey, step.body); got != step.want {
			t.Errorf("%s: reply says %q, want %s", step.name, got, step.want)
		}
	}

	orca.replyLocally(replyWith(http.StatusInternalServerError, "application/json", `{"error":{"message":"broken"}}`))
	if got := ask(orca.openKey, turn("Hello")); got != "cloud" {
		t.Errorf("With a broken local model, reply says %q, want cloud", got)
	}
	before := len(orca.cloud.received())
	if got := ask(orca.localKey, turn("Hello")); !strings.HasPrefix(got, "500 ") || !strings.Contains(got, `"message":"broken"`) || !strings.Contains(got, `"status":"INTERNAL"`) {
		t.Errorf("With a local-only key and a broken local model, reply = %q, want the error in Gemini's format", got)
	}
	if after := len(orca.cloud.received()); after != before {
		t.Errorf("Cloud providers received %d requests from a local-only app, want 0", after-before)
	}
}

func TestTranslatedRefusals(t *testing.T) {
	tests := []struct {
		name       string
		model      string
		local      bool // use the local-only key
		body       string
		wantStatus int
		want       string
	}{
		{name: "local_only", model: paidModel, local: true, body: foreignBody, wantStatus: http.StatusForbidden, want: "local-only"},
		{name: "over_limit", model: paidModel, body: strings.Replace(foreignBody, "Hi", strings.Repeat("a", 9000), 1), wantStatus: http.StatusPaymentRequired, want: "FAILED_PRECONDITION"},
		{name: "too_long_for_local", model: "orca/batch", body: strings.Replace(foreignBody, "Hi", long(1500), 1), wantStatus: http.StatusBadRequest, want: "too long"},
		{name: "web_search", model: paidModel, body: `{"contents":[{"parts":[{"text":"Hi"}]}],"tools":[{"googleSearch":{}}]}`, wantStatus: http.StatusBadRequest, want: "googleSearch"},
		{name: "unknown_model", model: "maker/other", body: foreignBody, wantStatus: http.StatusBadRequest, want: "unknown model"},
		{name: "repeated_argument", model: "orca/batch", body: `{"contents":[{"role":"model","parts":[{"functionCall":{"name":"f","args":{"PRIVATE":1,"PRIVATE":2}}}]}]}`, wantStatus: http.StatusBadRequest, want: "repeated"},
		{name: "repeated_field", model: "orca/batch", body: `{"contents":[{"parts":[{"text":"PRIVATE","text":"Hi"}]}]}`, wantStatus: http.StatusBadRequest, want: "repeated"},
		{name: "unknown_field", model: "orca/auto", body: `{"PRIVATE":1}`, wantStatus: http.StatusBadRequest, want: "PRIVATE"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			orca := startForeignOrca(t, false)
			orca.replyLocally(func(http.ResponseWriter, *http.Request) { t.Error("Ollama received a request, want none") })
			key := orca.openKey
			if test.local {
				key = orca.localKey
			}
			resp, reply := orca.postGemini(t, foreignPath(test.model), key, test.body)
			if resp.StatusCode != test.wantStatus || !strings.Contains(reply, test.want) {
				t.Errorf("Reply = %d %s, want %d and %q", resp.StatusCode, reply, test.wantStatus, test.want)
			}
			if want := fmt.Sprintf(`"code":%d`, test.wantStatus); !strings.Contains(reply, want) {
				t.Errorf("Reply = %s, want Gemini's format with %s", reply, want)
			}
			if n := len(orca.cloud.received()); n != 0 {
				t.Errorf("Cloud providers received %d requests, want 0", n)
			}
			if strings.Contains(orca.logs.String(), "PRIVATE") {
				t.Errorf("Log = %s, want nothing from the request in it", orca.logs)
			}
		})
	}
}

// The app must not take half a reply for a whole one.
func TestTranslatedReplyIsCutOff(t *testing.T) {
	for name, end := range map[string]func(){
		"connection_lost": func() { panic(http.ErrAbortHandler) },
		"ends_too_soon":   func() {},
	} {
		t.Run(name, func(t *testing.T) {
			orca := startForeignOrca(t, false)
			orca.cloud.handle = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				start, _, _ := strings.Cut(fmt.Sprintf(foreignStream, "cloud"), "event: message_delta")
				io.WriteString(w, start) // a failure means Orca has gone, which the test notices
				w.(http.Flusher).Flush()
				end()
			}
			req, err := http.NewRequest(http.MethodPost, orca.address+foreignPath(paidModel), strings.NewReader(foreignBody))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(geminiKeyHeader, orca.openKey)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Sending request: %v", err)
			}
			defer resp.Body.Close()
			reply, err := io.ReadAll(resp.Body)
			if err == nil {
				t.Error("Reading the reply succeeded, want an error because it was cut off")
			}
			if !strings.Contains(string(reply), "cloud") || strings.Contains(string(reply), "finishReason") {
				t.Errorf("Reply = %s, want the text so far and no finishReason", reply)
			}
			waitForLog(t, orca.logs, "Cost is unknown")
			if got := orca.spent(t); got < 4 {
				t.Errorf("Spent $%v, want the full reservation of over $4", got)
			}
		})
	}
}

func TestTranslatedWholeReply(t *testing.T) {
	orca := startForeignOrca(t, false)
	orca.cloud.handle = replyWith(http.StatusOK, "application/json", `{"type":"message","content":[{"type":"text","text":"Hello"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5,"cost":0.25}}`)
	resp, reply := orca.postGemini(t, "/v1beta/models/maker%2Fmodel:generateContent", orca.openKey, foreignBody)
	if resp.StatusCode != http.StatusOK || !strings.Contains(reply, `"parts":[{"text":"Hello"}]`) || !strings.Contains(reply, `"finishReason":"STOP"`) {
		t.Errorf("Reply = %d %s, want Hello in Gemini's format", resp.StatusCode, reply)
	}
	orca.waitForSpending(t, 0.25)
}
