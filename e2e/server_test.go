package e2e

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	claudeRequest = `{"model":"claude-opus-5-5","max_tokens":10,"messages":[{"role":"user","content":"Reply OK"}]}`
	batchRequest  = `{"model":"orca/batch","max_tokens":10,"messages":[{"role":"user","content":"Reply OK"}]}`

	// Settings with a pool of fake models.
	localPool = `models: [{name: "fake:latest", provider: ollama, tier: low}]` + "\n"
	mixedPool = `models:
  - {name: "fake:latest", provider: ollama, tier: low}
  - {name: fake/model, provider: openrouter, tier: medium}
`
	planPool = mixedPool + "  - {name: gemini-4-hydrogen, provider: gemini, tier: high}\n"
)

func TestRouting(t *testing.T) {
	t.Parallel()
	cloud, local := startFakeProvider(t), startFakeProvider(t)
	orca := startOrcaWithSettings(t, localPool+"monthly_limit: 5", []string{"ANTHROPIC_API_KEY=provider-key"},
		"-anthropic_url="+cloud.url, "-ollama_url="+local.url)

	// The first key is created while Orca is running, and must work right away.
	open := orca.createKey(t, "open")
	private := orca.createKey(t, "-local_only", "private")

	tests := []struct {
		name                 string
		path, key, body      string
		wantStatus           int
		wantCloud, wantLocal int // requests that each provider should receive
	}{
		{name: "claude", path: "/v1/messages", key: open, body: claudeRequest, wantStatus: http.StatusOK, wantCloud: 1},
		{name: "batch", path: "/v1/messages", key: open, body: batchRequest, wantStatus: http.StatusOK, wantLocal: 1},
		{name: "batch_openai_format", path: "/v1/chat/completions", key: private, body: batchRequest, wantStatus: http.StatusOK, wantLocal: 1},
		{name: "local_only_app_asks_for_claude", path: "/v1/messages", key: private, body: claudeRequest, wantStatus: http.StatusBadRequest},
		{name: "no_key", path: "/v1/messages", body: claudeRequest, wantStatus: http.StatusUnauthorized},
		{name: "wrong_key", path: "/v1/messages", key: "orca_wrong", body: batchRequest, wantStatus: http.StatusUnauthorized},
		{name: "unknown_model", path: "/v1/messages", key: open, body: `{"model":"gpt-5"}`, wantStatus: http.StatusBadRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cloudBefore, localBefore := len(cloud.received()), len(local.received())

			status, reply := post(t, orca.address+test.path, bearer(test.key), test.body)

			if status != test.wantStatus {
				t.Errorf("Status = %d, want %d, reply: %s", status, test.wantStatus, reply)
			}
			wantReply := anthropicStream
			if test.path == "/v1/chat/completions" {
				wantReply = openAIStream
			}
			if status == http.StatusOK && reply != wantReply {
				t.Errorf("Reply = %q, want the provider's reply unchanged: %q", reply, wantReply)
			}
			if got := len(cloud.received()) - cloudBefore; got != test.wantCloud {
				t.Errorf("Cloud provider received %d requests, want %d", got, test.wantCloud)
			}
			if got := len(local.received()) - localBefore; got != test.wantLocal {
				t.Errorf("Local provider received %d requests, want %d", got, test.wantLocal)
			}
		})
	}
	if got := cloud.orcaKeyHeaders(); len(got) > 0 {
		t.Errorf("Cloud provider received Orca keys in headers %q, want none", got)
	}
	if got := local.orcaKeyHeaders(); len(got) > 0 {
		t.Errorf("Local provider received Orca keys in headers %q, want none", got)
	}
	for _, secret := range []string{"orca_", "provider-key"} {
		if strings.Contains(orca.log.String(), secret) {
			t.Errorf("orca's log contains %q, want no keys in it", secret)
		}
	}
}

func TestDeletedKeyStopsWorking(t *testing.T) {
	t.Parallel()
	local := startFakeProvider(t)
	orca := startOrcaWithSettings(t, localPool, nil, "-ollama_url="+local.url)
	orca.createKey(t, "kept") // so that keys are still required afterwards
	key := orca.createKey(t, "removed")

	if status, reply := post(t, orca.address+"/v1/messages", bearer(key), batchRequest); status != http.StatusOK {
		t.Fatalf("Status before deleting the key = %d, want %d, reply: %s", status, http.StatusOK, reply)
	}
	orca.manageKeys(t, "delete", "removed")
	if status, _ := post(t, orca.address+"/v1/messages", bearer(key), batchRequest); status != http.StatusUnauthorized {
		t.Errorf("Status after deleting the key = %d, want %d", status, http.StatusUnauthorized)
	}
}

func TestClaudeLoginNeedsOptIn(t *testing.T) {
	t.Parallel()
	login := map[string]string{"Authorization": "Bearer login", "Anthropic-Beta": "oauth-2025-04-20"}
	tests := []struct {
		name       string
		settings   string
		wantStatus int
		wantCloud  int
	}{
		{name: "default", wantStatus: http.StatusForbidden},
		{name: "allowed_in_settings", settings: "forward_claude_login: true", wantStatus: http.StatusOK, wantCloud: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cloud := startFakeProvider(t)
			orca := startOrcaWithSettings(t, test.settings, nil, "-anthropic_url="+cloud.url)
			if status, reply := post(t, orca.address+"/v1/messages", login, claudeRequest); status != test.wantStatus {
				t.Errorf("Status = %d, want %d, reply: %s", status, test.wantStatus, reply)
			}
			if got := len(cloud.received()); got != test.wantCloud {
				t.Errorf("Cloud provider received %d requests, want %d", got, test.wantCloud)
			}
		})
	}
}

func TestBatchThinkingFromSettings(t *testing.T) {
	t.Parallel()
	tests := []struct {
		settings string
		wantOff  bool
	}{
		{settings: ""},
		{settings: "batch_thinking: false", wantOff: true},
	}
	for _, test := range tests {
		local := startFakeProvider(t)
		orca := startOrcaWithSettings(t, localPool+test.settings, nil, "-ollama_url="+local.url)
		if status, reply := post(t, orca.address+"/v1/chat/completions", nil, batchRequest); status != http.StatusOK {
			t.Errorf("With settings %q: reply = %d %s, want %d", test.settings, status, reply, http.StatusOK)
		}
		requests := local.received()
		if len(requests) != 1 {
			t.Errorf("With settings %q: local model received %d requests, want 1", test.settings, len(requests))
			continue
		}
		if got := strings.Contains(requests[0].body, `"reasoning_effort":"none"`); got != test.wantOff {
			t.Errorf("With settings %q: request turns thinking off = %t, want %t: %s", test.settings, got, test.wantOff, requests[0].body)
		}
	}
}

func TestFastModelFromSettings(t *testing.T) {
	t.Parallel()
	cloud, local := startFakeProvider(t), startFakeProvider(t)
	orca := startOrcaWithSettings(t, "fast_model: fake:latest\nmax_wait: 5s", nil,
		"-anthropic_url="+cloud.url, "-ollama_url="+local.url)

	// Claude answers until Orca has measured the local model.
	header := map[string]string{"X-Claude-Code-Request-Class": "auxiliary", "X-Api-Key": "app-key"}
	for start := time.Now(); len(local.received()) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("Local model received no side requests after 5s")
		}
		if status, reply := post(t, orca.address+"/v1/messages", header, claudeRequest); status != http.StatusOK || reply != anthropicStream {
			t.Fatalf("Reply = %d %q, want %d %q", status, reply, http.StatusOK, anthropicStream)
		}
	}
}

func TestLMStudioFromSettings(t *testing.T) {
	t.Parallel()
	cloud, local := startFakeProvider(t), startFakeProvider(t)
	settings := "lmstudio_url: " + local.url + "\nmodels: [{name: fake/local, provider: lmstudio, tier: low}]\nfast_model: fake/local\nmax_wait: 5s\nforward_claude_login: true"
	orca := startOrcaWithSettings(t, settings, nil, "-anthropic_url="+cloud.url)
	open, private := orca.createKey(t, "open"), orca.createKey(t, "-local_only", "private")

	if status, reply := post(t, orca.address+"/v1/chat/completions", bearer(private), batchRequest); status != http.StatusForbidden {
		t.Errorf("Reply to a local-only app = %d %s, want %d", status, reply, http.StatusForbidden)
	}
	if n := len(local.received()); n != 0 {
		t.Errorf("LM Studio received %d requests from a local-only app, want 0", n)
	}
	if status, reply := post(t, orca.address+"/v1/chat/completions", bearer(open), batchRequest); status != http.StatusOK || reply != openAIStream {
		t.Errorf("Reply = %d %q, want %d %q", status, reply, http.StatusOK, openAIStream)
	}
	requests := local.received()
	if len(requests) != 1 || !strings.Contains(requests[0].body, `"model":"fake-copy"`) {
		t.Fatalf("LM Studio received %+v, want one request for the loaded copy", requests)
	}

	// Claude answers side requests until Orca has measured the fast model.
	header := map[string]string{"X-Orca-Key": open, "X-Api-Key": "own-key", "X-Claude-Code-Request-Class": "auxiliary"}
	for start := time.Now(); len(local.received()) == 1; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("LM Studio received no side requests after 5s")
		}
		if status, reply := post(t, orca.address+"/v1/messages", header, claudeRequest); status != http.StatusOK || reply != anthropicStream {
			t.Fatalf("Reply = %d %q, want %d %q", status, reply, http.StatusOK, anthropicStream)
		}
	}

	// The fast model works now, but not for a local-only app.
	before := len(local.received())
	header["X-Orca-Key"] = private
	if status, reply := post(t, orca.address+"/v1/messages", header, claudeRequest); status != http.StatusForbidden {
		t.Errorf("Reply to a local-only app's side request = %d %s, want %d", status, reply, http.StatusForbidden)
	}
	if got := len(local.received()); got != before {
		t.Errorf("LM Studio received %d side requests from a local-only app, want 0", got-before)
	}
}

// Go's HTTP client logs what a server sends after its reply, unless Orca stops it.
func TestTextAfterReplyIsNotLogged(t *testing.T) {
	t.Parallel()
	closed := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(closed)
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Errorf("Fake server could not read the request: %v", err)
		}
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("Hijack: %v", err)
			return
		}
		defer conn.Close()
		io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}") // a failure shows up in the reply
		time.Sleep(100 * time.Millisecond)                                     // until Orca has read the reply
		io.WriteString(conn, "ZEBRASECRET")
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Errorf("Reading after the extra text = %v, want Orca to close the connection", err)
		}
	}))
	defer server.Close()
	orca := startOrca(t, nil, "-anthropic_url="+server.URL)
	if status, reply := post(t, orca.address+"/v1/messages", map[string]string{"X-Api-Key": "own-key"}, claudeRequest); status != http.StatusOK || reply != "{}" {
		t.Errorf("Reply = %d %q, want %d {}", status, reply, http.StatusOK)
	}
	<-closed // the log line would come before this
	if strings.Contains(orca.log.String(), "ZEBRASECRET") {
		t.Error("The log has text from the server in it")
	}
}

func TestStoppingFinishesOpenRequests(t *testing.T) {
	t.Parallel()
	local := startFakeProvider(t)
	local.hold = make(chan struct{})
	orca := startOrcaWithSettings(t, localPool, nil, "-ollama_url="+local.url)

	var wg sync.WaitGroup
	defer wg.Wait() // also if post ends the test early
	wg.Go(func() {
		defer close(local.hold)
		for start := time.Now(); len(local.received()) == 0; time.Sleep(time.Millisecond) {
			if time.Since(start) > 5*time.Second {
				t.Error("Local model received no request after 5s")
				return
			}
		}
		if err := orca.interrupt(); err != nil {
			t.Errorf("Stopping orca: %v", err)
		}
		// Wait until orca is stopping, so that the reply can only arrive after.
		for start := time.Now(); !strings.Contains(orca.log.String(), "Stopping"); time.Sleep(time.Millisecond) {
			if time.Since(start) > 5*time.Second {
				t.Error("orca did not start stopping after 5s")
				return
			}
		}
		time.Sleep(50 * time.Millisecond) // long enough to cut the request off, if it were going to
	})
	status, reply := post(t, orca.address+"/v1/messages", nil, batchRequest)

	if status != http.StatusOK || reply != anthropicStream {
		t.Errorf("Reply = %d %q, want %d %q", status, reply, http.StatusOK, anthropicStream)
	}
}

func TestSpendingLimit(t *testing.T) {
	t.Parallel()
	cloud := startFakeProvider(t)
	// A request reserves about 2 cents and costs 1, so the third doesn't fit.
	const settings = mixedPool + "monthly_limit: 5\nmonthly_limit_per_app: 0.035"
	const body = `{"model":"fake/model","max_tokens":18000,"messages":[{"role":"user","content":"Reply OK"}]}`
	orca := startOrcaWithSettings(t, settings, []string{"OPENROUTER_API_KEY=provider-key"}, "-openrouter_url="+cloud.url)
	first, second := orca.createKey(t, "first"), orca.createKey(t, "second")
	private := orca.createKey(t, "-local_only", "private")

	steps := []struct {
		name, path, key string
		wantStatus      int
	}{
		{name: "first_request", path: "/v1/chat/completions", key: first, wantStatus: http.StatusOK},
		{name: "other_format", path: "/v1/messages", key: first, wantStatus: http.StatusOK},
		{name: "over_limit", path: "/v1/chat/completions", key: first, wantStatus: http.StatusPaymentRequired},
		{name: "other_app_has_its_own_limit", path: "/v1/chat/completions", key: second, wantStatus: http.StatusOK},
		{name: "local_only_app", path: "/v1/chat/completions", key: private, wantStatus: http.StatusForbidden},
	}
	paid := 0
	for _, step := range steps {
		status, reply := post(t, orca.address+step.path, bearer(step.key), body)
		if status != step.wantStatus {
			t.Errorf("%s: status = %d, want %d, reply: %s", step.name, status, step.wantStatus, reply)
		}
		if status != http.StatusOK {
			continue
		}
		// The next request must not start before this one's real cost is known.
		paid++
		for start := time.Now(); strings.Count(orca.log.String(), "Request paid") < paid; time.Sleep(time.Millisecond) {
			if time.Since(start) > 5*time.Second {
				t.Fatalf("%s: orca did not record the cost after 5s", step.name)
			}
		}
	}
	if got, want := len(cloud.received()), 3; got != want {
		t.Errorf("OpenRouter received %d requests, want %d", got, want)
	}
	for _, req := range cloud.received() {
		if got, want := req.header.Get("Authorization"), "Bearer provider-key"; got != want {
			t.Errorf("OpenRouter received Authorization = %q, want %q", got, want)
		}
	}
	for _, secret := range []string{"orca_", "provider-key"} {
		if strings.Contains(orca.log.String(), secret) {
			t.Errorf("orca's log contains %q, want no keys in it", secret)
		}
	}
}

func TestStatus(t *testing.T) {
	t.Parallel()
	cloud, local := startFakeProvider(t), startFakeProvider(t)
	orca := startOrcaWithSettings(t, localPool+"monthly_limit: 5", nil,
		"-anthropic_url="+cloud.url, "-ollama_url="+local.url)
	key := orca.createKey(t, "tester")
	post(t, orca.address+"/v1/chat/completions", bearer(key), batchRequest)
	post(t, orca.address+"/v1/messages", map[string]string{"X-Orca-Key": key, "X-Api-Key": "provider-key"}, claudeRequest)

	port := orca.address[strings.LastIndex(orca.address, ":")+1:]
	status := func() string {
		cmd := exec.CommandContext(t.Context(), orcaPath, "status", "-config_dir="+orca.configDir, "-port="+port)
		cmd.Env = []string{"HOME=" + t.TempDir()}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("orca status: %v\n%s", err, out)
		}
		return string(out)
	}
	// Orca adds each record just after the app has its reply.
	want := []string{"Orca is running on port " + port, "$5.00", "tester", "fake:latest", "claude-opus-5-5", "1 of 2 requests (50%)"}
	var got string
	for start := time.Now(); time.Since(start) < 5*time.Second; time.Sleep(50 * time.Millisecond) {
		if got = status(); strings.Contains(got, want[len(want)-1]) {
			break
		}
	}
	for _, text := range want {
		if !strings.Contains(got, text) {
			t.Errorf("orca status has no %q:\n%s", text, got)
		}
	}
}

func TestStatusForgetsRemovedLimit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const old = `{"unit":"billionths of a US dollar","limits":{"total":5000000000,"per_app":5000000000},"months":{}}`
	if err := os.WriteFile(filepath.Join(dir, "spending.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	startOrca(t, nil, "-config_dir="+dir) // without a limit
	cmd := exec.CommandContext(t.Context(), orcaPath, "status", "-config_dir="+dir, "-port=1")
	cmd.Env = []string{"HOME=" + t.TempDir()}
	out, err := cmd.CombinedOutput()
	if want := "no spending limit"; err != nil || !strings.Contains(string(out), want) {
		t.Errorf("orca status = %v, want it to contain %q:\n%s", err, want, out)
	}
}

func TestAutoModel(t *testing.T) {
	t.Parallel()
	const body = `{"model":"orca/auto","max_tokens":10,"messages":[{"role":"user","content":"Reply OK"}]}`
	cloud, local := startFakeProvider(t), startFakeProvider(t)
	orca := startOrcaWithSettings(t, mixedPool+"monthly_limit: 5\napps: {open: {tier: low}, private: {tier: low}}", []string{"OPENROUTER_API_KEY=provider-key"},
		"-openrouter_url="+cloud.url, "-ollama_url="+local.url)
	open, private := orca.createKey(t, "open"), orca.createKey(t, "-local_only", "private")

	if status, reply := post(t, orca.address+"/v1/messages", bearer(private), body); status != http.StatusOK {
		t.Errorf("Local-only app: status = %d, want %d, reply: %s", status, http.StatusOK, reply)
	}
	if n := len(cloud.received()); n != 0 {
		t.Errorf("Cloud provider received %d requests from a local-only app, want 0", n)
	}
	// OpenRouter answers until Orca has measured the local model.
	for start := time.Now(); len(local.received()) < 2; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("Local model received no request from the other app after 5s")
		}
		if status, reply := post(t, orca.address+"/v1/chat/completions", bearer(open), body); status != http.StatusOK || reply != openAIStream {
			t.Fatalf("Reply = %d %q, want %d %q", status, reply, http.StatusOK, openAIStream)
		}
	}
	if n := len(cloud.received()); n == 0 {
		t.Error("Cloud provider received no requests, want the first one")
	}
}

// Each provider must only get its own key.
func TestGeminiSettings(t *testing.T) {
	t.Parallel()
	google, other := startFakeProvider(t), startFakeProvider(t)
	orca := startOrcaWithSettings(t, "models: [{name: gemini-4-neon, provider: gemini, tier: max}]\nmonthly_limit: 5",
		[]string{"GEMINI_API_KEY=google-key", "OPENROUTER_API_KEY=openrouter-key", "ANTHROPIC_API_KEY=anthropic-key"},
		"-gemini_url="+google.url, "-openrouter_url="+other.url, "-anthropic_url="+other.url)
	key := orca.createKey(t, "app")

	const body = `{"contents":[{"parts":[{"text":"Reply OK"}]}],"generationConfig":{"maxOutputTokens":10}}`
	status, reply := post(t, orca.address+"/v1beta/models/gemini-4-neon:streamGenerateContent?alt=sse", map[string]string{"X-Goog-Api-Key": key}, body)

	if status != http.StatusOK || reply != geminiStream {
		t.Errorf("Reply = %d %q, want %d %q", status, reply, http.StatusOK, geminiStream)
	}
	requests := google.received()
	if len(requests) != 1 {
		t.Fatalf("Google received %d requests, want 1", len(requests))
	}
	if got, want := requests[0].header.Get("X-Goog-Api-Key"), "google-key"; got != want {
		t.Errorf("Google received X-Goog-Api-Key = %q, want %q", got, want)
	}
	if got := len(other.received()); got != 0 {
		t.Errorf("Other providers received %d requests, want 0", got)
	}
}

// The Antigravity SDK can't send a key for a local model in any other way.
func TestLocalModelWithKeyInAddress(t *testing.T) {
	t.Parallel()
	local := startFakeProvider(t)
	orca := startOrcaWithSettings(t, localPool, nil, "-ollama_url="+local.url)
	key := orca.createKey(t, "-local_only", "sdk")

	status, reply := post(t, orca.address+"/key/"+key+"/v1/chat/completions", nil, batchRequest)

	if status != http.StatusOK || reply != openAIStream {
		t.Errorf("Reply = %d %q, want %d %q", status, reply, http.StatusOK, openAIStream)
	}
	if got := len(local.received()); got != 1 {
		t.Errorf("Ollama received %d requests, want 1", got)
	}
	if strings.Contains(orca.log.String(), "orca_") {
		t.Error("orca's log has the key in it")
	}
}

// An app that only speaks Gemini's format can use models that don't.
func TestTranslation(t *testing.T) {
	t.Parallel()
	cloud, local := startFakeProvider(t), startFakeProvider(t)
	orca := startOrcaWithSettings(t, mixedPool+"monthly_limit: 5", []string{"OPENROUTER_API_KEY=provider-key"},
		"-openrouter_url="+cloud.url, "-ollama_url="+local.url)
	open, private := orca.createKey(t, "open"), orca.createKey(t, "-local_only", "private")

	const body = `{"contents":[{"parts":[{"text":"Reply OK"}]}],"generationConfig":{"maxOutputTokens":65536}}`
	for _, test := range []struct {
		name, model, key     string
		wantStatus           int
		wantCloud, wantLocal int // requests received so far
	}{
		{name: "openrouter", model: "fake/model", key: open, wantStatus: http.StatusOK, wantCloud: 1},
		{name: "local", model: "orca/batch", key: private, wantStatus: http.StatusOK, wantCloud: 1, wantLocal: 1},
		{name: "local_only", model: "fake/model", key: private, wantStatus: http.StatusForbidden, wantCloud: 1, wantLocal: 1},
	} {
		status, reply := post(t, orca.address+"/v1beta/models/"+test.model+":streamGenerateContent?alt=sse", map[string]string{"X-Goog-Api-Key": test.key}, body)
		if status != test.wantStatus {
			t.Errorf("%s: status = %d, want %d: %s", test.name, status, test.wantStatus, reply)
		}
		if status == http.StatusOK && (!strings.Contains(reply, `"text":"OK"`) || !strings.Contains(reply, `"finishReason":"STOP"`)) {
			t.Errorf("%s: reply = %s, want OK in Gemini's format", test.name, reply)
		}
		if gotCloud, gotLocal := len(cloud.received()), len(local.received()); gotCloud != test.wantCloud || gotLocal != test.wantLocal {
			t.Errorf("%s: OpenRouter received %d requests and Ollama %d so far, want %d and %d", test.name, gotCloud, gotLocal, test.wantCloud, test.wantLocal)
		}
	}
}

func TestPlanningNeedsAHighTier(t *testing.T) {
	t.Parallel()
	google, cloud, local := startFakeProvider(t), startFakeProvider(t), startFakeProvider(t)
	env := []string{"GEMINI_API_KEY=google-key", "OPENROUTER_API_KEY=provider-key"}
	flags := []string{"-gemini_url=" + google.url, "-openrouter_url=" + cloud.url, "-ollama_url=" + local.url}
	orca := startOrcaWithSettings(t, planPool+"monthly_limit: 5\napps: {private: {tier: low}}", env, flags...)
	open, private := orca.createKey(t, "open"), orca.createKey(t, "-local_only", "private")

	for _, test := range []struct {
		name, key, text                  string
		wantStatus                       int
		wantGoogle, wantCloud, wantLocal int // requests received so far
	}{
		{name: "plan", key: open, text: "/plan Add a cache.", wantStatus: http.StatusOK, wantGoogle: 1},
		{name: "work", key: open, text: "Add a cache.", wantStatus: http.StatusOK, wantGoogle: 1, wantCloud: 1},
		{name: "local_only_work", key: private, text: "Add a cache.", wantStatus: http.StatusOK, wantGoogle: 1, wantCloud: 1, wantLocal: 1},
		{name: "local_only_plan", key: private, text: "/plan Add a cache.", wantStatus: http.StatusForbidden, wantGoogle: 1, wantCloud: 1, wantLocal: 1},
	} {
		body := `{"contents":[{"role":"user","parts":[{"text":"<USER_REQUEST>\n` + test.text + `\n</USER_REQUEST>"}]}],"generationConfig":{"maxOutputTokens":65536}}`
		status, reply := post(t, orca.address+"/v1beta/models/orca/auto:streamGenerateContent?alt=sse", map[string]string{"X-Goog-Api-Key": test.key}, body)
		if status != test.wantStatus || status == http.StatusOK && !strings.Contains(reply, `"text":"OK"`) {
			t.Errorf("%s: reply = %d %s, want %d", test.name, status, reply, test.wantStatus)
		}
		if gotGoogle, gotCloud, gotLocal := len(google.received()), len(cloud.received()), len(local.received()); gotGoogle != test.wantGoogle || gotCloud != test.wantCloud || gotLocal != test.wantLocal {
			t.Errorf("%s: Google, OpenRouter and Ollama received %d, %d and %d requests so far, want %d, %d and %d",
				test.name, gotGoogle, gotCloud, gotLocal, test.wantGoogle, test.wantCloud, test.wantLocal)
		}
	}
}

func TestWarnsAboutUnusableSettings(t *testing.T) {
	t.Parallel()
	orca := startOrcaWithSettings(t, planPool+"apps: {mistyped: {tier: low}}", []string{"OPENROUTER_API_KEY=provider-key"})
	// A warning can come just after the address that startOrca waits for.
	for _, want := range []string{"gemini are off, they need GEMINI_API_KEY and monthly_limit", "openrouter are off, they need monthly_limit", "app=mistyped"} {
		for start := time.Now(); !strings.Contains(orca.log.String(), want); time.Sleep(time.Millisecond) {
			if time.Since(start) > 5*time.Second {
				t.Fatalf("Without a Gemini key, a limit and the app's key, orca's log has no %q:\n%s", want, orca.log)
			}
		}
	}
}

func TestStrategyAndWaitFromSettings(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		settings  string
		wantLocal bool
	}{
		{settings: "strategy: local", wantLocal: true}, // although its speed isn't known
		{settings: "max_wait: 1ns"},                    // no local model is ever that fast
	} {
		cloud, local := startFakeProvider(t), startFakeProvider(t)
		orca := startOrcaWithSettings(t, mixedPool+"monthly_limit: 5\n"+test.settings, []string{"OPENROUTER_API_KEY=provider-key"},
			"-openrouter_url="+cloud.url, "-ollama_url="+local.url)
		key := orca.createKey(t, "tester")
		const body = `{"model":"orca/low","max_tokens":10,"messages":[{"role":"user","content":"Reply OK"}]}`
		for i := range 3 {
			if status, reply := post(t, orca.address+"/v1/chat/completions", bearer(key), body); status != http.StatusOK {
				t.Errorf("%s: status = %d, want %d, reply: %s", test.settings, status, http.StatusOK, reply)
			}
			if i == 0 && !test.wantLocal {
				time.Sleep(200 * time.Millisecond) // long enough to measure the fake model
			}
		}
		wantCloud, wantLocal := 3, 0
		if test.wantLocal {
			wantCloud, wantLocal = 0, 3
		}
		if gotCloud, gotLocal := len(cloud.received()), len(local.received()); gotCloud != wantCloud || gotLocal != wantLocal {
			t.Errorf("%s: OpenRouter and Ollama received %d and %d requests, want %d and %d", test.settings, gotCloud, gotLocal, wantCloud, wantLocal)
		}
	}
}

func TestWithoutSettings(t *testing.T) {
	t.Parallel()
	local := startFakeProvider(t)
	orca := startOrca(t, nil, "-ollama_url="+local.url)
	// The fake Ollama doesn't have the default model, but Orca must ask it to load it.
	status, reply := post(t, orca.address+"/v1/chat/completions", nil, batchRequest)
	if want := "see Orca's log"; status != http.StatusBadGateway || !strings.Contains(reply, want) {
		t.Errorf("Reply = %d %s, want %d saying %q", status, reply, http.StatusBadGateway, want)
	}
	if want := `Checking the local model" error="model \"llama3.1:latest`; !strings.Contains(orca.log.String(), want) {
		t.Errorf("Orca's log has no %s", want)
	}
}

// Settings from before the pool must not start Orca with another choice of models
// than the user made.
func TestOldSettingsStopOrca(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "orca.yaml"), []byte("batch_model: fake:latest\nplan_model: gemini-4-hydrogen\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, orcaPath, "serve", "-port=0", "-config_dir="+dir)
	cmd.Env = []string{"HOME=" + t.TempDir()}
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Error("orca serve ended without an error")
	}
	for _, want := range []string{`- {name: "fake:latest", provider: ollama, tier: low}`, `- {name: "gemini-4-hydrogen", provider: gemini, tier: high}`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("orca serve printed no %s:\n%s", want, out)
		}
	}
}

func TestExplain(t *testing.T) {
	t.Parallel()
	cloud, local := startFakeProvider(t), startFakeProvider(t)
	orca := startOrcaWithSettings(t, mixedPool+"monthly_limit: 5", []string{"OPENROUTER_API_KEY=provider-key"},
		"-openrouter_url="+cloud.url, "-ollama_url="+local.url)
	key := orca.createKey(t, "tester")
	const body = `{"model":"orca","max_tokens":10,"messages":[{"role":"user","content":"Reply OK"}]}`
	if status, reply := post(t, orca.address+"/v1/chat/completions", bearer(key), body); status != http.StatusOK {
		t.Fatalf("Status = %d, want %d, reply: %s", status, http.StatusOK, reply)
	}

	explain := func() string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), orcaPath, "explain", "-config_dir="+orca.configDir)
		cmd.Env = []string{"HOME=" + t.TempDir()}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("orca explain: %v\n%s", err, out)
		}
		return string(out)
	}
	var got string
	for start := time.Now(); time.Since(start) < 5*time.Second; time.Sleep(50 * time.Millisecond) {
		if got = explain(); strings.Contains(got, "tester asked for orca") {
			break
		}
	}
	for _, want := range []string{"tester asked for orca", "Tier medium or better, strategy economy", "* fake/model", "answered", "below the tier"} {
		if !strings.Contains(got, want) {
			t.Errorf("orca explain has no %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Reply OK") {
		t.Errorf("orca explain shows text from the request:\n%s", got)
	}
}
