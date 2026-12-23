package api

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ausosagie/orca/internal/router"
	"github.com/ausosagie/orca/internal/usage"
)

const (
	geminiPath = "/v1beta/models/gemini-4-neon:streamGenerateContent?alt=sse"
	// geminiBody has every part that the Antigravity CLI sends. The spaces and
	// the long number show whether it is forwarded unchanged.
	geminiBody = `{"contents": [{"role":"user","parts":[{"text":"a <b>"}]},
		{"role":"model","parts":[{"text":"Hm","thought":true},{"functionCall":{"name":"read_file","id":"c1","args":{"n":12345678901234567890}},"thoughtSignature":"c2ln"}]},
		{"role":"user","parts":[{"functionResponse":{"name":"read_file","id":"c1","response":{"output":"text"}}}]}],
		"generationConfig":{"maxOutputTokens":1000,"thinkingConfig":{"includeThoughts":true,"thinkingLevel":"HIGH"}},
		"systemInstruction":{"parts":[{"text":"Help"}]},
		"tools":[{"functionDeclarations":[{"name":"read_file","parametersJsonSchema":{"type":"object"}}]}]}`

	// geminiStream costs $4.6275: 0.9M new tokens at $3.75, 0.1M cached at $0.15
	// and 0.0825M written at $15.
	geminiStream = "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"Hi\"}]}}],\"usageMetadata\":{\"promptTokenCount\":1000000,\"cachedContentTokenCount\":100000,\"thoughtsTokenCount\":10}}\r\n\r\n" +
		"data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"\"}]},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":900000,\"toolUsePromptTokenCount\":100000,\"cachedContentTokenCount\":100000,\"candidatesTokenCount\":2500,\"thoughtsTokenCount\":80000}}\r\n\r\n"
	geminiCost = 3.375 + 0.015 + 1.2375
)

// startGeminiOrca runs Orca with a Gemini key and a fake Google that gives
// geminiStream.
func startGeminiOrca(t *testing.T, limit float64, change func(*Options)) paidOrca {
	t.Helper()
	orca := startPaidOrca(t, limit, limit, func(o *Options) {
		o.GeminiURL = o.AnthropicURL
		o.GeminiKey = "google-key"
		o.Models = append(slices.Clone(testPool), router.Model{Name: "gemini-4-neon", Provider: router.Gemini, Tier: router.TierMax})
		if change != nil {
			change(o)
		}
	})
	orca.cloud.handle = replyWith(http.StatusOK, "text/event-stream", geminiStream)
	return orca
}

// postGemini sends a request as Google's own library does.
func (o paidOrca) postGemini(t *testing.T, path, key, body string) (*http.Response, string) {
	t.Helper()
	return post(t, o.address+path, body, map[string]string{geminiKeyHeader: key})
}

func TestGeminiRequest(t *testing.T) {
	dir := t.TempDir()
	orca := startGeminiOrca(t, 100, func(o *Options) { o.Usage = usage.NewLog(dir) })
	resp, reply := post(t, orca.address+geminiPath+"&key=app-secret", geminiBody, map[string]string{
		geminiKeyHeader:     orca.openKey,
		"Authorization":     "Bearer login",
		"X-Api-Key":         "app-secret",
		"Cookie":            "session",
		"X-Some-Feature":    "on",
		"X-Goog-Api-Client": "client",
		"Content-Type":      "application/x-protobuf",
		"Accept-Encoding":   "br", // Orca couldn't read the usage in such a reply
	})

	if resp.StatusCode != http.StatusOK || reply != geminiStream {
		t.Errorf("Reply = %d %q, want %d %q", resp.StatusCode, reply, http.StatusOK, geminiStream)
	}
	if got, want := resp.Header.Get(destinationHeader), "gemini/gemini-4-neon"; got != want {
		t.Errorf("%s = %q, want %q", destinationHeader, got, want)
	}
	requests := orca.cloud.received()
	if len(requests) != 1 {
		t.Fatalf("Google received %d requests, want 1", len(requests))
	}
	req := requests[0]
	if req.uri != geminiPath {
		t.Errorf("Google received a request for %q, want %q", req.uri, geminiPath)
	}
	if req.body != geminiBody {
		t.Errorf("Google received the body %q, want it unchanged: %q", req.body, geminiBody)
	}
	if got, want := req.header.Values(geminiKeyHeader), "google-key"; len(got) != 1 || got[0] != want {
		t.Errorf("Google received %s = %q, want only %q", geminiKeyHeader, got, want)
	}
	if got, want := req.header.Get("X-Goog-Api-Client"), "client"; got != want {
		t.Errorf("Google received X-Goog-Api-Client = %q, want %q", got, want)
	}
	if got, want := req.header.Get("Content-Type"), "application/json"; got != want {
		t.Errorf("Google received Content-Type = %q, want %q", got, want)
	}
	if got := req.header.Get("Accept-Encoding"); strings.Contains(got, "br") {
		t.Errorf("Google received Accept-Encoding = %q, want none from the app", got)
	}
	for _, name := range []string{"Authorization", "X-Api-Key", "Cookie", "X-Some-Feature", keyHeader} {
		if got := req.header.Values(name); len(got) > 0 {
			t.Errorf("Google received %s = %q, want none", name, got)
		}
	}
	orca.waitForSpending(t, geminiCost)

	rec := waitForRecords(t, dir, 1)[0]
	if rec.App != "open" || rec.Provider != "gemini" || rec.Model != "gemini-4-neon" || rec.Requested != "gemini-4-neon" {
		t.Errorf("Recorded %+v, want app open and model gemini-4-neon from gemini", rec)
	}
	if want := (usage.Tokens{Input: 1_000_000, Cached: 100_000, Output: 82_500}); rec.Tokens == nil || *rec.Tokens != want {
		t.Errorf("Recorded tokens %+v, want %+v", rec.Tokens, want)
	}
}

func TestGeminiCostByReply(t *testing.T) {
	const (
		whole   = `{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":100}}`
		partial = `{"candidates":[{"content":{}}],"usageMetadata":{"promptTokenCount":1000,"candidatesTokenCount":10}}`
		cost    = (1000*3.75 + 100*15) / 1e6
	)
	highest := (float64(len(geminiBody)+hiddenTokens)*3.75 + 1000*15) / 1e6
	tests := []struct {
		name        string
		stream      bool
		status      int
		reply       string
		wantDollars float64
	}{
		{name: "whole_reply", status: http.StatusOK, reply: whole, wantDollars: cost},
		{name: "stream", stream: true, status: http.StatusOK, reply: "data: " + partial + "\n\ndata: " + whole + "\n\n", wantDollars: cost},
		{name: "usage_after_the_end", stream: true, status: http.StatusOK, reply: "data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\ndata: " + strings.Replace(whole, `"finishReason":"STOP"`, "", 1) + "\n\n", wantDollars: cost},
		{name: "blocked_prompt", stream: true, status: http.StatusOK, reply: `data: {"promptFeedback":{"blockReason":"SAFETY"},"usageMetadata":{"promptTokenCount":1000}}` + "\n\n", wantDollars: 1000 * 3.75 / 1e6},
		{name: "refused", status: http.StatusTooManyRequests, reply: `{"error":{"code":429}}`, wantDollars: 0},
		{name: "timeout", status: http.StatusGatewayTimeout, reply: `{"error":{"code":504}}`, wantDollars: 0},
		{name: "negative_output", status: http.StatusOK, reply: `{"candidates":[],"usageMetadata":{"promptTokenCount":9,"candidatesTokenCount":-1}}`, wantDollars: highest},
		{name: "cut_off", stream: true, status: http.StatusOK, reply: "data: " + partial + "\n\n", wantDollars: highest},
		{name: "error_in_stream", stream: true, status: http.StatusOK, reply: "data: " + partial + "\n\ndata: {\"error\":{\"code\":500}}\n\n", wantDollars: highest},
		{name: "no_usage", status: http.StatusOK, reply: `{"candidates":[{"finishReason":"STOP"}]}`, wantDollars: highest},
		{name: "empty_usage", status: http.StatusOK, reply: `{"candidates":[{"finishReason":"STOP"}],"usageMetadata":{}}`, wantDollars: highest},
		{name: "more_cached_than_sent", status: http.StatusOK, reply: `{"candidates":[],"usageMetadata":{"promptTokenCount":1,"cachedContentTokenCount":9000}}`, wantDollars: highest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			orca := startGeminiOrca(t, 100, nil)
			path, kind := "/v1beta/models/gemini-4-neon:generateContent", "application/json"
			if test.stream {
				path, kind = geminiPath, "text/event-stream"
			}
			orca.cloud.handle = replyWith(test.status, kind, test.reply)
			resp, reply := orca.postGemini(t, path, orca.openKey, geminiBody)
			if resp.StatusCode != test.status || reply != test.reply {
				t.Errorf("Reply = %d %q, want %d %q", resp.StatusCode, reply, test.status, test.reply)
			}
			orca.waitForSpending(t, test.wantDollars)
		})
	}
}

// An app sends its next request as soon as it has the reply, so the real cost
// must be recorded before the stream is closed.
func TestGeminiCostIsKnownBeforeStreamCloses(t *testing.T) {
	orca := startGeminiOrca(t, 100, nil)
	closeStream := make(chan struct{})
	orca.cloud.handle = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, geminiStream) // a failure means Orca has gone, which the test notices
		w.(http.Flusher).Flush()
		<-closeStream
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, err := http.NewRequest(http.MethodPost, orca.address+geminiPath, strings.NewReader(geminiBody))
		if err != nil {
			t.Errorf("Creating a request: %v", err)
			return
		}
		req.Header.Set(geminiKeyHeader, orca.openKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("Sending a request: %v", err)
			return
		}
		defer resp.Body.Close()
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Errorf("Reading the reply: %v", err)
		}
	}()
	orca.waitForSpending(t, geminiCost)
	close(closeStream)
	<-done
}

func TestGeminiRefusals(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		local      bool // whether the app is local-only
		key        string
		body       string // geminiBody if empty
		header     map[string]string
		limit      float64
		change     func(*Options)
		wantStatus int
		wantError  string
		wantName   string // of the status, checked if set
	}{
		{name: "local_only_app", local: true, wantStatus: http.StatusForbidden, wantError: "local-only"},
		{name: "unknown_key", key: "orca_wrong", wantStatus: http.StatusUnauthorized, wantError: "unknown Orca key"},
		{name: "own_google_key", key: "AIza-app-secret", wantStatus: http.StatusUnauthorized, wantError: "unknown Orca key"},
		{name: "no_provider_key", change: func(o *Options) { o.GeminiKey = "" }, wantStatus: http.StatusForbidden, wantError: "GEMINI_API_KEY"},
		{name: "no_limit", change: func(o *Options) { o.Ledger = nil }, wantStatus: http.StatusForbidden, wantError: "monthly_limit"},
		{name: "over_limit", limit: 0.01, wantStatus: http.StatusPaymentRequired, wantError: "limit", wantName: "FAILED_PRECONDITION"},
		{name: "web_search", body: `{"contents":[],"tools":[{"googleSearch":{}}],"generationConfig":{"maxOutputTokens":10}}`, wantStatus: http.StatusBadRequest, wantError: "googleSearch", wantName: "INVALID_ARGUMENT"},
		{name: "unknown_model", path: "/v1beta/models/gemini-9:generateContent", wantStatus: http.StatusBadRequest, wantError: "unknown model"},
		{name: "not_in_the_pool", path: "/v1beta/models/gemini-4-carbon:generateContent", wantStatus: http.StatusBadRequest, wantError: "unknown model"},
		{name: "local_model", path: "/v1beta/models/orca-batch:generateContent", wantStatus: http.StatusBadRequest, wantError: "unknown model"},
		{name: "claude_with_own_credential", path: "/v1beta/models/claude-fable-5-2:generateContent", header: map[string]string{"X-Api-Key": "own-key"}, wantStatus: http.StatusBadRequest, wantError: "unknown model"},
		{name: "other_method", path: "/v1beta/models/gemini-4-neon:batchGenerateContent", wantStatus: http.StatusNotFound, wantError: "batchGenerateContent"},
		{name: "no_method", path: "/v1beta/models/gemini-4-neon", wantStatus: http.StatusNotFound, wantError: "not available"},
		{name: "stream_as_a_list", path: "/v1beta/models/gemini-4-neon:streamGenerateContent", wantStatus: http.StatusBadRequest, wantError: "alt=sse"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			limit := test.limit
			if limit == 0 {
				limit = 100
			}
			orca := startGeminiOrca(t, limit, test.change)
			path, key := test.path, test.key
			if path == "" {
				path = geminiPath
			}
			if key == "" {
				key = orca.openKey
			}
			if test.local {
				key = orca.localKey
			}
			body := test.body
			if body == "" {
				body = geminiBody
			}
			header := map[string]string{"Authorization": "", geminiKeyHeader: key}
			maps.Copy(header, test.header)
			resp, reply := post(t, orca.address+path, body, header)
			if resp.StatusCode != test.wantStatus {
				t.Errorf("Status = %d, want %d", resp.StatusCode, test.wantStatus)
			}
			var got struct {
				Error struct {
					Code            int
					Message, Status string
				}
			}
			if err := json.Unmarshal([]byte(reply), &got); err != nil {
				t.Fatalf("Reply %q is not valid JSON: %v", reply, err)
			}
			if got.Error.Code != test.wantStatus || got.Error.Status == "" || !strings.Contains(got.Error.Message, test.wantError) {
				t.Errorf("Error = %+v, want code %d, a status and a message containing %q", got.Error, test.wantStatus, test.wantError)
			}
			if test.wantName != "" && got.Error.Status != test.wantName {
				t.Errorf("Error status = %q, want %q", got.Error.Status, test.wantName)
			}
			if n := len(orca.cloud.received()); n != 0 {
				t.Errorf("Google received %d requests, want 0", n)
			}
			if strings.Contains(orca.logs.String()+reply, "AIza-app-secret") {
				t.Error("The log or the reply has the app's Google key in it")
			}
		})
	}
}

// Reasons for refusing a request can quote it, so they must not be logged.
func TestRefusedGeminiPromptIsNotLogged(t *testing.T) {
	const config = `"generationConfig":{"maxOutputTokens":10}`
	bodies := map[string]string{
		"repeated_argument": `{"contents":[{"parts":[{"functionCall":{"name":"f","args":{"PRIVATE":1,"PRIVATE":2}}}]}],` + config + `}`,
		"file_type":         `{"contents":[{"parts":[{"inlineData":{"mimeType":"PRIVATE"}}]}],` + config + `}`,
		"output_limit":      `{"generationConfig":{"maxOutputTokens":"PRIVATE"}}`,
		"unknown_field":     `{"contents":[{"PRIVATE":1}],` + config + `}`,
	}
	orca := startGeminiOrca(t, 100, nil)
	for name, body := range bodies {
		if resp, reply := orca.postGemini(t, geminiPath, orca.openKey, body); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: reply = %d %q, want %d", name, resp.StatusCode, reply, http.StatusBadRequest)
		}
	}
	for _, key := range []string{orca.openKey, orca.localKey} {
		if resp, reply := orca.postGemini(t, "/v1beta/models/PRIVATE:generateContent", key, geminiBody); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("Unknown model: reply = %d %q, want %d", resp.StatusCode, reply, http.StatusBadRequest)
		}
	}
	if logs := orca.logs.String(); strings.Contains(logs, "PRIVATE") {
		t.Errorf("Log = %q, want nothing from the requests in it", logs)
	}
}

// Without any Orca keys, every program on the device can use Orca, but not spend
// money.
func TestGeminiNeedsAnApp(t *testing.T) {
	orca := startGeminiOrca(t, 100, func(o *Options) { o.Keys = newKeyStore(t) })
	resp, reply := orca.postGemini(t, geminiPath, "AIza-app-secret", geminiBody)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(reply, "need an Orca key") {
		t.Errorf("Reply = %d %q, want %d and that it needs an Orca key", resp.StatusCode, reply, http.StatusForbidden)
	}
	if n := len(orca.cloud.received()); n != 0 {
		t.Errorf("Google received %d requests, want 0", n)
	}
}

func TestGoogleKeyStaysAwayFromOtherProviders(t *testing.T) {
	orca := startPaidOrca(t, 100, 100, nil)
	post(t, orca.address+"/v1/messages", `{"model":"claude-opus-5-5","max_tokens":10,"messages":[]}`, map[string]string{
		keyHeader: orca.openKey, "X-Api-Key": "claude-secret", geminiKeyHeader: "AIza-app-secret",
	})
	for _, name := range []string{"X-Api-Key", "Authorization"} {
		header := map[string]string{keyHeader: orca.openKey, "Authorization": ""}
		header[name] = "AIza-app-secret"
		resp, reply := post(t, orca.address+"/v1/messages", `{"model":"claude-opus-5-5","max_tokens":10,"messages":[]}`, header)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("Reply to a Google key in %s = %d %q, want %d", name, resp.StatusCode, reply, http.StatusForbidden)
		}
	}
	requests := orca.cloud.received()
	if len(requests) != 1 {
		t.Fatalf("Anthropic received %d requests, want 1", len(requests))
	}
	if got := requests[0].header.Values(geminiKeyHeader); len(got) > 0 {
		t.Errorf("Anthropic received %s = %q, want none", geminiKeyHeader, got)
	}
}

func TestCheckGeminiRequest(t *testing.T) {
	const config = `"generationConfig":{"maxOutputTokens":10}`
	image := `{"inlineData":{"mimeType":"image/png","data":"` + strings.Repeat("A", 5000) + `"}}`
	tests := []struct {
		name       string
		body       string
		wantImages int
		wantErr    string // empty if the request is fine
	}{
		{name: "text", body: `{"contents":[{"parts":[{"text":"Hi"}]}],` + config + `}`},
		{name: "null_fields", body: `{"contents":null,"tools":null,"toolConfig":null,"systemInstruction":null,` + config + `}`},
		{name: "image", body: `{"contents":[{"parts":[` + image + `]}],` + config + `}`, wantImages: 1},
		{name: "image_in_system", body: `{"contents":[],"systemInstruction":{"parts":[` + image + `]},` + config + `}`, wantImages: 1},
		{name: "images_in_result", body: `{"contents":[{"parts":[{"functionResponse":{"name":"f","response":{},"parts":[` + image + `,` + image + `]}}]}],` + config + `}`, wantImages: 2},
		{name: "function_choice", body: `{"contents":[],"toolConfig":{"functionCallingConfig":{"mode":"ANY"}},` + config + `}`},
		{name: "one_candidate_as_text", body: `{"contents":[],"generationConfig":{"maxOutputTokens":10,"candidateCount":1,"responseModalities":["TEXT"]}}`},

		{name: "no_output_limit", body: `{"contents":[]}`, wantErr: "maxOutputTokens is missing"},
		{name: "output_limit_zero", body: `{"generationConfig":{"maxOutputTokens":0}}`, wantErr: "at least 1"},
		{name: "output_limit_as_text", body: `{"generationConfig":{"maxOutputTokens":"10"}}`, wantErr: "want a number"},
		{name: "other_name_for_limit", body: `{"generationConfig":{"maxOutputTokens":10,"max_output_tokens":9000}}`, wantErr: "max_output_tokens"},
		{name: "limit_twice", body: `{"generationConfig":{"maxOutputTokens":10,"maxOutputTokens":9000}}`, wantErr: "maxOutputTokens"},
		{name: "other_name_for_config", body: `{"generation_config":{},` + config + `}`, wantErr: "generation_config"},
		{name: "candidates", body: `{"generationConfig":{"maxOutputTokens":10,"candidateCount":2}}`, wantErr: "one candidate"},
		{name: "sound_reply", body: `{"generationConfig":{"maxOutputTokens":10,"responseModalities":["TEXT","AUDIO"]}}`, wantErr: "only TEXT"},
		{name: "faster_processing", body: `{"serviceTier":"priority",` + config + `}`, wantErr: "serviceTier"},
		{name: "stored_prompt", body: `{"cachedContent":"cachedContents/x",` + config + `}`, wantErr: "cachedContent"},
		{name: "model_in_body", body: `{"model":"models/gemini-4-carbon",` + config + `}`, wantErr: "model"},
		{name: "web_search", body: `{"tools":[{"functionDeclarations":[]},{"googleSearch":{}}],` + config + `}`, wantErr: "googleSearch"},
		{name: "web_search_beside_functions", body: `{"tools":[{"functionDeclarations":[],"googleSearch":{}}],` + config + `}`, wantErr: "googleSearch"},
		{name: "tools_not_a_list", body: `{"tools":{"googleSearch":{}},` + config + `}`, wantErr: "tools is not a list"},
		{name: "contents_not_a_list", body: `{"contents":{"parts":[]},` + config + `}`, wantErr: "contents is not a list"},
		{name: "tool_config", body: `{"toolConfig":{"retrievalConfig":{}},` + config + `}`, wantErr: "retrievalConfig"},
		{name: "document", body: `{"contents":[{"parts":[{"inlineData":{"mimeType":"application/pdf","data":"AA"}}]}],` + config + `}`, wantErr: "application/pdf"},
		{name: "document_in_result", body: `{"contents":[{"parts":[{"functionResponse":{"name":"f","parts":[{"inlineData":{"mimeType":"application/pdf"}}]}}]}],` + config + `}`, wantErr: "application/pdf"},
		{name: "file_by_address", body: `{"contents":[{"parts":[{"fileData":{"fileUri":"x"}}]}],` + config + `}`, wantErr: "fileData"},
		{name: "file_by_address_in_result", body: `{"contents":[{"parts":[{"functionResponse":{"name":"f","parts":[{"fileData":{"fileUri":"x"}}]}}]}],` + config + `}`, wantErr: "fileData"},
		{name: "file_by_address_in_system", body: `{"systemInstruction":{"parts":[{"fileData":{"fileUri":"x"}}]},` + config + `}`, wantErr: "fileData"},
		{name: "part_not_an_object", body: `{"contents":[{"parts":["Hi"]}],` + config + `}`, wantErr: "not an object"},
		{name: "unknown_content_field", body: `{"contents":[{"parts":[],"new":1}],` + config + `}`, wantErr: "new"},
		{name: "unknown_data_field", body: `{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png","new":1}}]}],` + config + `}`, wantErr: "new"},
		{name: "unknown_result_field", body: `{"contents":[{"parts":[{"functionResponse":{"name":"f","new":1}}]}],` + config + `}`, wantErr: "new"},
		{name: "result_in_result", body: `{"contents":[{"parts":[{"functionResponse":{"name":"f","parts":[{"functionResponse":{}}]}}]}],` + config + `}`, wantErr: "functionResponse"},
		{name: "animation", body: `{"contents":[{"parts":[{"inlineData":{"mimeType":"image/gif"}}]}],` + config + `}`, wantErr: "image/gif"},
		{name: "second_object", body: `{"contents":[],` + config + `} {"tools":[{"googleSearch":{}}]}`, wantErr: "not valid JSON"},
		{name: "fields_after_the_end", body: `{"contents":[],` + config + `},"tools":[{"googleSearch":{}}]}`, wantErr: "not valid JSON"},
		{name: "empty", body: "", wantErr: "not valid JSON"},
		{name: "list", body: "[1]", wantErr: "not a JSON object"},
		{name: "not_utf8", body: "{\"contents\":[{\"parts\":[{\"text\":\"\xff\"}]}]," + config + `}`, wantErr: "UTF-8"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := checkGeminiRequest([]byte(test.body))
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Errorf("checkGeminiRequest(%.200s) = %v, want an error containing %q", test.body, err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("checkGeminiRequest(%.200s) = %v, want no error", test.body, err)
			}
			want := paidSize{input: len(test.body) + hiddenTokens + test.wantImages*(paidImageTokens-5000), output: 10}
			if got != want {
				t.Errorf("checkGeminiRequest(%.200s) = %+v, want %+v", test.body, got, want)
			}
		})
	}
}

// The Antigravity SDK sends a field that Google doesn't document.
func TestGeminiSessionIsRemoved(t *testing.T) {
	// The exact text matters, because escaping it would make the request longer.
	const (
		start = `"contents":[{"parts":[{"text":"PRIVATE <b>"}]}],"generationConfig":{"maxOutputTokens":10}`
		end   = `"systemInstruction":{"parts":[{"functionCall":{"name":"f","args":{"n":12345678901234567890}}}]}`
		want  = "{" + start + "," + end + "}"
	)
	for _, session := range []string{`"PRIVATE"`, `123`, `null`} {
		t.Run(session, func(t *testing.T) {
			orca := startGeminiOrca(t, 100, nil)
			resp, reply := orca.postGemini(t, geminiPath, orca.openKey, "{"+start+`,"sessionId":`+session+","+end+"}")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("Reply = %d %q, want %d", resp.StatusCode, reply, http.StatusOK)
			}
			requests := orca.cloud.received()
			if len(requests) != 1 {
				t.Fatalf("Google received %d requests, want 1", len(requests))
			}
			if got := requests[0].body; got != want {
				t.Errorf("Google received %s, want %s", got, want)
			}
			if logs := orca.logs.String(); strings.Contains(logs, "PRIVATE") {
				t.Errorf("Log = %q, want nothing from the request in it", logs)
			}
		})
	}
}
