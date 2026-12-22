package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = t.TempDir()
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	return string(out), err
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
	orca := startOrca(t, []string{"OPENROUTER_API_KEY=provider-key"},
		"-openrouter_url="+cloud.url, "-openrouter_models=fake/model", "-monthly_limit=5", "-ollama_url="+ollamaURL)
	key := orca.createKey(t, "claude-code")
	home := t.TempDir()

	out, err := runApp(t, []string{
		"HOME=" + home,
		"CLAUDE_CONFIG_DIR=" + filepath.Join(home, "claude"),
		"ANTHROPIC_AUTH_TOKEN=" + key,
		"ANTHROPIC_BASE_URL=" + orca.address,
		"ANTHROPIC_MODEL=fake/model",
		"ANTHROPIC_DEFAULT_HAIKU_MODEL=fake/model",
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
	orca := startOrca(t, []string{"GEMINI_API_KEY=provider-key"},
		"-gemini_url="+cloud.url, "-monthly_limit=5", "-ollama_url="+ollamaURL)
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
	args, err := json.Marshal(map[string]string{"Path": note})
	if err != nil {
		t.Fatal(err)
	}
	partial, err := json.Marshal(string(args))
	if err != nil {
		t.Fatal(err)
	}
	call := `data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":1,"output_tokens":1}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file","input":{}}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":` + string(partial) + `}}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":1,"cost":0.01}}

data: {"type":"message_stop"}

`
	cloud := startFakeProvider(t)
	cloud.reply = func(body string) string {
		if strings.Contains(body, `"tool_result"`) {
			return anthropicStream
		}
		return call
	}
	orca := startOrca(t, []string{"OPENROUTER_API_KEY=provider-key"},
		"-openrouter_url="+cloud.url, "-openrouter_models=fake/model", "-monthly_limit=5", "-ollama_url="+ollamaURL)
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
	orca := startOrca(t, []string{"ANTHROPIC_API_KEY=provider-key"},
		"-anthropic_url="+cloud.url, "-ollama_url="+ollamaURL, "-batch_model="+*localModel)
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
	if want := "Refused a cloud model"; !strings.Contains(orca.log.String(), want) {
		t.Errorf("orca's log has no %q, so OpenClaw failed for another reason:\n%s", want, out)
	}
	if n := len(cloud.received()); n != 0 {
		t.Errorf("Cloud provider received %d requests, want 0", n)
	}
}

func TestOllama(t *testing.T) {
	t.Parallel()
	requireApp(t, "ollama")
	orca := startOrca(t, nil, "-ollama_url="+ollamaURL, "-batch_model="+*localModel)
	for _, path := range []string{"/v1/messages", "/v1/chat/completions"} {
		status, reply := post(t, orca.address+path, nil, batchRequest)
		if status != http.StatusOK || !strings.Contains(reply, "OK") {
			t.Errorf("POST %s = %d %s, want %d and a reply containing OK", path, status, reply, http.StatusOK)
		}
	}
}
