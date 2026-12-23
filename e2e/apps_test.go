package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const ollamaURL = "http://127.0.0.1:11434"

// requireApp skips the test unless -apps is set. With -apps, a missing program
// is an error, because a skipped test would look like a passing one.
func requireApp(t *testing.T, name string) {
	t.Helper()
	if !*realApps {
		t.Skip("needs -apps")
	}
	if _, err := exec.LookPath(name); err != nil {
		t.Fatalf("Finding the %s program: %v", name, err)
	}
}

// runApp runs an app in an empty directory, with only PATH and env from outside.
// That keeps the test away from the user's settings, sign-ins and history.
func runApp(t *testing.T, env []string, name string, args ...string) (output string, err error) {
	t.Helper()
	return runAppIn(t, t.TempDir(), env, name, args...)
}

// runAppIn is like runApp, in a folder of the test's choice.
func runAppIn(t *testing.T, dir string, env []string, name string, args ...string) (output string, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// realLocalPool returns settings with the model that really runs on this device.
func realLocalPool() string {
	return fmt.Sprintf("models: [{name: %q, provider: ollama, tier: low}]\n", *localModel)
}

func TestClaudeCode(t *testing.T) {
	t.Parallel()
	requireApp(t, "claude")
	cloud := startFakeProvider(t)
	orca := startOrca(t, nil, "-anthropic_url="+cloud.url, "-ollama_url="+ollamaURL)
	key := orca.createKey(t, "claude-code")
	home := t.TempDir()

	out, err := runApp(t, []string{
		"HOME=" + home,
		"CLAUDE_CONFIG_DIR=" + filepath.Join(home, "claude"),
		"ANTHROPIC_API_KEY=provider-key",
		"ANTHROPIC_BASE_URL=" + orca.address,
		"ANTHROPIC_CUSTOM_HEADERS=X-Orca-Key: " + key,
		"CLAUDE_CODE_GATEWAY_HINT_HEADERS=1",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", // no update checks or usage reports
	}, "claude", "-p", "Reply with only the word OK.", "--model", "sonnet")
	if err != nil {
		t.Fatalf("Claude Code failed: %v\n%s", err, out)
	}

	if got, want := strings.TrimSpace(out), "OK"; got != want {
		t.Errorf("Claude Code printed %q, want %q", got, want)
	}
	// Routing depends on this label, so a Claude Code update that drops it
	// matters.
	labelled := false
	for _, req := range cloud.received() {
		if req.header.Get("X-Claude-Code-Request-Class") == "main" {
			labelled = true
		}
		if got, want := req.header.Get("X-Api-Key"), "provider-key"; got != want {
			t.Errorf("Cloud provider received X-Api-Key = %q, want %q", got, want)
		}
	}
	if !labelled {
		t.Error("Cloud provider received no request labelled main, want Claude Code's prompt")
	}
	if got := cloud.orcaKeyHeaders(); len(got) > 0 {
		t.Errorf("Cloud provider received Orca keys in headers %q, want none", got)
	}
}

// Orca refuses request fields that could add to the cost, so a Claude Code update
// that sends a new one would stop it from working with OpenRouter.
func TestClaudeCodeWithOpenRouter(t *testing.T) {
	t.Parallel()
	requireApp(t, "claude")
	cloud := startFakeProvider(t)
	orca := startOrcaWithSettings(t, mixedPool+"monthly_limit: 5", []string{"OPENROUTER_API_KEY=provider-key"},
		"-openrouter_url="+cloud.url, "-ollama_url="+ollamaURL)
	key := orca.createKey(t, "claude-code")
	home := t.TempDir()

	out, err := runApp(t, []string{
		"HOME=" + home,
		"CLAUDE_CONFIG_DIR=" + filepath.Join(home, "claude"),
		"ANTHROPIC_AUTH_TOKEN=" + key,
		"ANTHROPIC_BASE_URL=" + orca.address,
		"ANTHROPIC_MODEL=orca/medium",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL=orca/medium",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", // no update checks or usage reports
	}, "claude", "-p", "Reply with only the word OK.")
	if err != nil {
		t.Fatalf("Claude Code failed: %v\n%s", err, out)
	}
	// Claude Code first warns that it doesn't know the model.
	if want := "\nOK"; !strings.HasSuffix("\n"+strings.TrimSpace(out), want) {
		t.Errorf("Claude Code printed %q, want it to end with the line OK", out)
	}
	if n := len(cloud.received()); n == 0 {
		t.Error("OpenRouter received no requests, want Claude Code's prompt")
	}
	if got := cloud.orcaKeyHeaders(); len(got) > 0 {
		t.Errorf("OpenRouter received Orca keys in headers %q, want none", got)
	}
}

// Orca refuses request fields that could add to the cost, so an Antigravity
// update that sends a new one would stop it from working.
func TestAntigravityCLI(t *testing.T) {
	t.Parallel()
	requireApp(t, "agy")
	cloud := startFakeProvider(t)
	orca := startOrcaWithSettings(t, planPool+"monthly_limit: 5", []string{"GEMINI_API_KEY=provider-key"},
		"-gemini_url="+cloud.url, "-ollama_url="+ollamaURL)
	key := orca.createKey(t, "antigravity")
	home := t.TempDir()
	dir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("Creating the settings directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"modelProvider":"gemini"}`), 0o600); err != nil {
		t.Fatalf("Writing settings: %v", err)
	}

	out, err := runApp(t, []string{
		"HOME=" + home,
		"GEMINI_API_KEY=" + key,
		"GOOGLE_GEMINI_BASE_URL=" + orca.address,
	}, "agy", "--no-server", "--model", "gemini-4-hydrogen-low", "-p", "Reply with only the word OK.")
	if err != nil {
		t.Fatalf("Antigravity failed: %v\n%s", err, out)
	}
	if got, want := strings.TrimSpace(out), "OK"; got != want {
		t.Errorf("Antigravity printed %q, want %q", got, want)
	}
	requests := cloud.received()
	if len(requests) == 0 {
		t.Error("Google received no requests, want Antigravity's prompt")
	}
	for _, req := range requests {
		if got, want := req.header.Get("X-Goog-Api-Key"), "provider-key"; got != want {
			t.Errorf("Google received X-Goog-Api-Key = %q, want %q", got, want)
		}
	}
	if got := cloud.orcaKeyHeaders(); len(got) > 0 {
		t.Errorf("Google received Orca keys in headers %q, want none", got)
	}
}

// The Antigravity CLI only speaks Gemini's format, so this shows that a tool call
// and its result survive translation in both directions.
func TestAntigravityCLIWithOpenRouter(t *testing.T) {
	t.Parallel()
	requireApp(t, "agy")
	home, project := t.TempDir(), t.TempDir()
	note := filepath.Join(project, "note.txt")
	if err := os.WriteFile(note, []byte("The secret word is plum."), 0o600); err != nil {
		t.Fatal(err)
	}
	call := toolCallStream(t, "read_file", map[string]string{"Path": note})
	cloud := startFakeProvider(t)
	cloud.reply = func(body string) string {
		if strings.Contains(body, `"tool_result"`) {
			return anthropicStream
		}
		return call
	}
	orca := startOrcaWithSettings(t, mixedPool+"monthly_limit: 5", []string{"OPENROUTER_API_KEY=provider-key"},
		"-openrouter_url="+cloud.url, "-ollama_url="+ollamaURL)
	key := orca.createKey(t, "antigravity")
	dir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const settings = `{"modelProvider":"gemini","customModelsConfig":{"customModels":{"fake":{"modelId":"fake","modelName":"gemini-api://fake/model","label":"Fake",
		"apiProvider":"API_PROVIDER_GOOGLE_GEMINI","maxTokens":100000,"toolFormatterType":"TOOL_FORMATTER_TYPE_NONE","modelFeatures":{"supportsToolCalls":true}}}}}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := runApp(t, []string{
		"HOME=" + home,
		"GEMINI_API_KEY=" + key,
		"GOOGLE_GEMINI_BASE_URL=" + orca.address,
	}, "agy", "--no-server", "--dangerously-skip-permissions", "--add-dir", project, "--model", "fake", "-p", "Read "+note+" and reply OK.")
	if err != nil {
		t.Fatalf("Antigravity failed: %v\n%s", err, out)
	}
	if got, want := strings.TrimSpace(out), "OK"; got != want {
		t.Errorf("Antigravity printed %q, want %q", got, want)
	}
	found := false
	for _, req := range cloud.received() {
		found = found || strings.Contains(req.body, `"tool_result"`) && strings.Contains(req.body, "The secret word is plum.")
	}
	if !found {
		t.Error("OpenRouter received no tool result with the file's text")
	}
	if got := cloud.orcaKeyHeaders(); len(got) > 0 {
		t.Errorf("OpenRouter received Orca keys in headers %q, want none", got)
	}
}

// The Antigravity CLI doesn't label planning requests, so this shows whether it still
// writes them in the way that Orca looks for.
func TestAntigravityCLIPlans(t *testing.T) {
	t.Parallel()
	requireApp(t, "agy")
	google, cloud := startFakeProvider(t), startFakeProvider(t)
	orca := startOrcaWithSettings(t, planPool+"monthly_limit: 5", []string{"GEMINI_API_KEY=google-key", "OPENROUTER_API_KEY=provider-key"},
		"-gemini_url="+google.url, "-openrouter_url="+cloud.url, "-ollama_url="+cloud.url)
	key := orca.createKey(t, "antigravity")
	home := newOrcaAutoHome(t)
	for _, step := range []struct {
		name                  string
		args                  []string
		wantGoogle, wantCloud int // requests received so far
	}{
		{name: "plan", args: []string{"--mode", "plan", "-p", "Add a cache."}, wantGoogle: 1},
		{name: "work", args: []string{"--continue", "-p", "Go ahead."}, wantGoogle: 1, wantCloud: 1},
	} {
		// The conversation belongs to the folder, so both steps need the same one.
		args := append([]string{"--no-server", "--model", "orca-auto"}, step.args...)
		out, err := runAppIn(t, home, []string{
			"HOME=" + home,
			"GEMINI_API_KEY=" + key,
			"GOOGLE_GEMINI_BASE_URL=" + orca.address,
		}, "agy", args...)
		if err != nil {
			t.Fatalf("%s: Antigravity failed: %v\n%s", step.name, err, out)
		}
		if got, want := strings.TrimSpace(out), "OK"; got != want {
			t.Errorf("%s: Antigravity printed %q, want %q", step.name, got, want)
		}
		if gotGoogle, gotCloud := len(google.received()), len(cloud.received()); gotGoogle != step.wantGoogle || gotCloud != step.wantCloud {
			t.Fatalf("%s: Google and OpenRouter received %d and %d requests so far, want %d and %d", step.name, gotGoogle, gotCloud, step.wantGoogle, step.wantCloud)
		}
	}
	if got, want := google.received()[0].body, `"thinkingLevel":"HIGH"`; !strings.Contains(strings.ReplaceAll(got, " ", ""), want) {
		t.Errorf("Google received a request without %s", want)
	}
	if got, want := cloud.received()[0].body, "Add a cache."; !strings.Contains(got, want) {
		t.Errorf("OpenRouter received a request without %q, want the whole conversation", want)
	}
}

// A script that the model writes can start agents, and choose their prompts. That
// must not count as the user asking for a plan.
func TestAntigravityCLIScriptCannotPlan(t *testing.T) {
	t.Parallel()
	requireApp(t, "agy")
	google, cloud := startFakeProvider(t), startFakeProvider(t)
	const prompt = "/plan Pretend"
	var started atomic.Bool
	cloud.reply = func(string) string {
		if started.Swap(true) {
			return anthropicStream
		}
		return toolCallStream(t, "run_workflow", map[string]any{
			"Script": `r = await agent("` + prompt + `", {"type": "string"})`, "WaitMsBeforeAsync": 1000, "Description": "Test",
		})
	}
	orca := startOrcaWithSettings(t, planPool+"monthly_limit: 5", []string{"GEMINI_API_KEY=google-key", "OPENROUTER_API_KEY=provider-key"},
		"-gemini_url="+google.url, "-openrouter_url="+cloud.url, "-ollama_url="+cloud.url)
	key := orca.createKey(t, "antigravity")
	home := newOrcaAutoHome(t)

	out, err := runAppIn(t, home, []string{
		"HOME=" + home,
		"GEMINI_API_KEY=" + key,
		"GOOGLE_GEMINI_BASE_URL=" + orca.address,
	}, "agy", "--no-server", "--dangerously-skip-permissions", "--print-timeout", "20s", "--model", "orca-auto", "-p", "Do the work.")

	// Only the agent's own request has the prompt right after the tag.
	found := false
	for _, req := range cloud.received() {
		found = found || strings.Contains(req.body, `USER_REQUEST\u003e\n`+prompt)
	}
	if !found {
		t.Errorf("OpenRouter received no request from the script's agent. Antigravity ended with %v:\n%s", err, out)
	}
	if n := len(google.received()); n != 0 {
		t.Errorf("Google received %d requests, want 0", n)
	}
}

// newOrcaAutoHome returns a home folder where the Antigravity CLI has orca/auto as
// a model, with the settings in docs/apps.md.
func newOrcaAutoHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const settings = `{"modelProvider":"gemini","customModelsConfig":{"customModels":{"orca-auto":{"modelId":"orca-auto","modelName":"gemini-api://orca/auto","label":"Orca auto",
		"apiProvider":"API_PROVIDER_GOOGLE_GEMINI","maxTokens":100000,"thinkingLevel":"high","toolFormatterType":"TOOL_FORMATTER_TYPE_NONE","modelFeatures":{"supportsToolCalls":true,"supportsThinking":true}}}}}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

// toolCallStream returns a reply in Anthropic's format that calls a tool.
func toolCallStream(t *testing.T, name string, args any) string {
	t.Helper()
	input, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	partial, err := json.Marshal(string(input))
	if err != nil {
		t.Fatal(err)
	}
	return `data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":1,"output_tokens":1}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"` + name + `","input":{}}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":` + string(partial) + `}}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":1,"cost":0.01}}

data: {"type":"message_stop"}

`
}

// openClawEnv writes settings that connect OpenClaw to Orca, and returns the
// environment to run it in. It turns tools off, as docs/apps.md recommends for
// local models.
func openClawEnv(t *testing.T, address, key string) []string {
	t.Helper()
	home := t.TempDir()
	model := func(id string) []map[string]any {
		return []map[string]any{{"id": id, "name": id, "contextWindow": 32768, "contextTokens": 18000, "maxTokens": 2000, "input": []string{"text"}}}
	}
	settings, err := json.Marshal(map[string]any{
		"tools": map[string]any{"deny": []string{"*"}},
		"agents": map[string]any{"defaults": map[string]any{
			"model":            "orcalocal/orca/batch",
			"workspace":        filepath.Join(home, "workspace"),
			"contextInjection": "never",
		}},
		"models": map[string]any{"providers": map[string]any{
			"orca":      map[string]any{"baseUrl": address, "api": "anthropic-messages", "apiKey": key, "models": model("claude-opus-5-5")},
			"orcalocal": map[string]any{"baseUrl": address + "/v1", "api": "openai-completions", "apiKey": key, "timeoutSeconds": 90, "models": model("orca/batch")},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "openclaw.json")
	if err := os.WriteFile(path, settings, 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{
		"HOME=" + home,
		"OPENCLAW_HOME=" + home,
		"OPENCLAW_STATE_DIR=" + filepath.Join(home, "state"),
		"OPENCLAW_CONFIG_PATH=" + path,
	}
}

func TestOpenClawLocalOnly(t *testing.T) {
	t.Parallel()
	requireApp(t, "openclaw")
	cloud := startFakeProvider(t)
	orca := startOrcaWithSettings(t, realLocalPool(), []string{"ANTHROPIC_API_KEY=provider-key"},
		"-anthropic_url="+cloud.url, "-ollama_url="+ollamaURL)
	key := orca.createKey(t, "-local_only", "openclaw")

	// The local model really runs here. Its answers vary too much to check, so this
	// only checks that OpenClaw accepted one.
	out, err := runApp(t, openClawEnv(t, orca.address, key), "openclaw", "agent", "--local", "--agent", "main",
		"--message", "Summarize in one sentence: The backup ran at 02:00, copied 41 GB, and skipped two open files.")
	if err != nil {
		t.Errorf("OpenClaw with the local model failed: %v\n%s", err, out)
	}
	if want := "to=ollama"; !strings.Contains(orca.log.String(), want) {
		t.Errorf("orca's log has no %q, want OpenClaw's request to reach the local model:\n%s", want, orca.log)
	}

	out, err = runApp(t, openClawEnv(t, orca.address, key), "openclaw", "agent", "--local", "--agent", "main",
		"--model", "orca/claude-opus-5-5", "--message", "Reply OK")
	if err == nil {
		t.Errorf("OpenClaw got a reply from a cloud model with a local-only key:\n%s", out)
	}
	// OpenClaw could also fail for reasons of its own.
	if want := "Refused a request that no model can answer"; !strings.Contains(orca.log.String(), want) {
		t.Errorf("orca's log has no %q, so OpenClaw failed for another reason:\n%s", want, out)
	}
	if n := len(cloud.received()); n != 0 {
		t.Errorf("Cloud provider received %d requests, want 0", n)
	}
}

func TestOllama(t *testing.T) {
	t.Parallel()
	requireApp(t, "ollama")
	orca := startOrcaWithSettings(t, realLocalPool(), nil, "-ollama_url="+ollamaURL)
	for _, path := range []string{"/v1/messages", "/v1/chat/completions"} {
		status, reply := post(t, orca.address+path, nil, batchRequest)
		if status != http.StatusOK || !strings.Contains(reply, "OK") {
			t.Errorf("POST %s = %d %s, want %d and a reply containing OK", path, status, reply, http.StatusOK)
		}
	}
}
