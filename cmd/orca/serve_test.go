package main

import (
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ausosagie/orca/internal/spending"
)

func TestServeRejectsLeftoverArguments(t *testing.T) {
	// The unusable port makes serve return even if the check is missing.
	err := serve([]string{"-port=-1", "-config_dir=" + t.TempDir(), "-forward_claude_login", "false"})
	if err == nil || !strings.Contains(err.Error(), "unexpected argument") {
		t.Errorf("serve(-forward_claude_login false) = %v, want an unexpected argument error", err)
	}
}

func TestServeRejectsCloudModels(t *testing.T) {
	for _, flag := range []string{"-batch_model=gemma4:cloud", "-fast_model=gemma4:cloud"} {
		err := serve([]string{"-port=-1", "-config_dir=" + t.TempDir(), flag})
		if err == nil || !strings.Contains(err.Error(), "cloud service") {
			t.Errorf("serve(%s) = %v, want a cloud service error", flag, err)
		}
	}
}

func TestServeRejectsUnsafeProviderSettings(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		url     string
		wantErr string
	}{
		{name: "orca_key_as_provider_key", key: "orca_secret", url: "https://api.anthropic.com", wantErr: "holds an Orca key"},
		{name: "openrouter_key", key: "sk-or-secret", url: "https://api.anthropic.com", wantErr: "another provider's key"},
		{name: "unencrypted", url: "http://api.anthropic.com", wantErr: "must start with https"},
		{name: "unencrypted_on_this_device", url: "http://127.0.0.1:1", wantErr: "invalid port"}, // from -port=-1, so the address was accepted
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("ANTHROPIC_API_KEY", test.key)
			err := serve([]string{"-port=-1", "-config_dir=" + t.TempDir(), "-anthropic_url=" + test.url})
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("serve = %v, want an error containing %q", err, test.wantErr)
			}
			if test.key != "" && strings.Contains(err.Error(), test.key) {
				t.Errorf("serve = %v, want an error without the key", err)
			}
		})
	}
}

func TestServeRejectsOllamaElsewhere(t *testing.T) {
	for _, address := range []string{"http://192.168.1.20:11434", "https://ollama.com"} {
		err := serve([]string{"-port=-1", "-config_dir=" + t.TempDir(), "-ollama_url=" + address})
		if err == nil || !strings.Contains(err.Error(), "must be on this device") {
			t.Errorf("serve with Ollama at %s = %v, want an error that it must be on this device", address, err)
		}
	}
}

func TestServeRejectsLMStudioElsewhere(t *testing.T) {
	for _, address := range []string{"http://192.168.1.20:1234", "https://lmstudio.ai"} {
		err := serve([]string{"-port=-1", "-config_dir=" + t.TempDir(), "-lmstudio_url=" + address})
		if err == nil || !strings.Contains(err.Error(), "must be on this device") {
			t.Errorf("serve with LM Studio at %s = %v, want an error that it must be on this device", address, err)
		}
	}
}

func TestServeRejectsBothLocalBackends(t *testing.T) {
	err := serve([]string{"-port=-1", "-config_dir=" + t.TempDir(), "-ollama_url=http://127.0.0.1:11434", "-lmstudio_url=http://127.0.0.1:1234", "-batch_model=meta/muse-glimmer-1.5"})
	if err == nil || !strings.Contains(err.Error(), "not both") {
		t.Errorf("serve with both -ollama_url and -lmstudio_url = %v, want an error saying not both", err)
	}
}

func TestServeRequiresBatchModelWithLMStudio(t *testing.T) {
	err := serve([]string{"-port=-1", "-config_dir=" + t.TempDir(), "-lmstudio_url=http://127.0.0.1:1234"})
	if err == nil || !strings.Contains(err.Error(), "batch_model") {
		t.Errorf("serve with -lmstudio_url and no -batch_model = %v, want an error mentioning batch_model", err)
	}
}

func TestServeLMStudioFromSettingsFile(t *testing.T) {
	tests := []struct {
		name     string
		settings string
		wantErr  string
	}{
		{
			name:     "both_addresses_set",
			settings: "ollama_url: http://127.0.0.1:11434\nlmstudio_url: http://127.0.0.1:1234\nbatch_model: meta/muse-glimmer-1.5\n",
			wantErr:  "not both",
		},
		{
			name:     "missing_batch_model",
			settings: "lmstudio_url: http://127.0.0.1:1234\n",
			wantErr:  "batch_model",
		},
		{
			name:     "valid_lmstudio_settings",
			settings: "lmstudio_url: http://127.0.0.1:1234\nbatch_model: meta/muse-glimmer-1.5\n",
			wantErr:  "invalid port", // from -port=-1, so validation passed
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(settingsPath(dir), []byte(test.settings), 0o600); err != nil {
				t.Fatal(err)
			}
			err := serve([]string{"-port=-1", "-config_dir=" + dir})
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Errorf("serve with %q = %v, want an error containing %q", test.settings, err, test.wantErr)
			}
		})
	}
}

func TestServeRoutesToLMStudioFromSettingsFile(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"models":[{"key":"meta/muse-glimmer-1.5","loaded_instances":[{"id":"muse-1","config":{"context_length":8192}}]}]}`)
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chat-1","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
	})
	lm := httptest.NewServer(mux)
	t.Cleanup(lm.Close)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	dir := t.TempDir()
	settings := fmt.Sprintf("port: %d\nlmstudio_url: %s\nbatch_model: meta/muse-glimmer-1.5\n", port, lm.URL)
	if err := os.WriteFile(settingsPath(dir), []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}

	bin := filepath.Join(t.TempDir(), "orca")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	cmd := exec.Command(bin, "serve", "-config_dir="+dir)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start orca: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get(base + "/orca/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("orca did not become ready in time")
		}
		time.Sleep(25 * time.Millisecond)
	}

	resp, err := http.Post(base+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"orca/batch","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("POST /v1/chat/completions: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want %d (body: %s)", resp.StatusCode, http.StatusOK, body)
	}
	if got, want := resp.Header.Get("X-Orca-Destination"), "lmstudio/meta/muse-glimmer-1.5"; got != want {
		t.Errorf("X-Orca-Destination = %q, want %q", got, want)
	}
}

func TestServeRejectsUnsafeOpenRouterSettings(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		flag    string
		wantErr string
	}{
		{name: "orca_key_as_provider_key", key: "orca_secret", flag: "-monthly_limit=5", wantErr: "holds an Orca key"},
		{name: "anthropic_key", key: "sk-ant-secret", flag: "-monthly_limit=5", wantErr: "another provider's key"},
		{name: "unencrypted", flag: "-openrouter_url=http://openrouter.ai/api", wantErr: "must start with https"},
		{name: "negative_limit", flag: "-monthly_limit=-1", wantErr: "invalid -monthly_limit"},
		{name: "limit_not_a_number", flag: "-monthly_limit=NaN", wantErr: "invalid -monthly_limit"},
		{name: "huge_limit", flag: "-monthly_limit=100000", wantErr: "invalid -monthly_limit"},
		{name: "negative_app_limit", flag: "-monthly_limit_per_app=-1", wantErr: "invalid -monthly_limit_per_app"},
		{name: "model_without_author", flag: "-openrouter_models=gpt-5-mini", wantErr: "not the full name"},
		{name: "local_model_name", flag: "-openrouter_models=orca/batch", wantErr: "not the full name"},
		{name: "model_with_preset", flag: "-openrouter_models=openai/gpt-5-mini@preset/x", wantErr: "not the full name"},
		{name: "router", flag: "-openrouter_models=openai/gpt-5-mini,openrouter/auto", wantErr: "different models"},
		{name: "alias", flag: "-openrouter_models=~openai/gpt-latest", wantErr: "different models"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("OPENROUTER_API_KEY", test.key)
			err := serve([]string{"-port=-1", "-config_dir=" + t.TempDir(), test.flag})
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("serve(%s) = %v, want an error containing %q", test.flag, err, test.wantErr)
			}
			if test.key != "" && strings.Contains(err.Error(), test.key) {
				t.Errorf("serve = %v, want an error without the key", err)
			}
		})
	}
}

func TestServeRejectsUnsafeGeminiSettings(t *testing.T) {
	tests := []struct {
		name     string
		variable string
		key      string
		url      string
		wantErr  string
	}{
		{name: "orca_key_as_provider_key", variable: "GEMINI_API_KEY", key: "orca_secret", wantErr: "holds an Orca key"},
		{name: "anthropic_key", variable: "GEMINI_API_KEY", key: "sk-ant-secret", wantErr: "another provider's key"},
		{name: "openrouter_key", variable: "GEMINI_API_KEY", key: "sk-or-secret", wantErr: "another provider's key"},
		{name: "google_key_for_anthropic", variable: "ANTHROPIC_API_KEY", key: "AIzasecret", wantErr: "another provider's key"},
		{name: "google_key_for_openrouter", variable: "OPENROUTER_API_KEY", key: "AIzasecret", wantErr: "another provider's key"},
		{name: "unencrypted", variable: "GEMINI_API_KEY", url: "http://generativelanguage.googleapis.com", wantErr: "invalid -gemini_url: it must start with https"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(test.variable, test.key)
			args := []string{"-port=-1", "-config_dir=" + t.TempDir()}
			if test.url != "" {
				args = append(args, "-gemini_url="+test.url)
			}
			err := serve(args)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("serve(%q) = %v, want an error containing %q", args, err, test.wantErr)
			}
			if test.key != "" && strings.Contains(err.Error(), test.key) {
				t.Errorf("serve = %v, want an error without the key", err)
			}
		})
	}
}

func TestSpendingLimits(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want spending.Limits
	}{
		{name: "none", want: spending.Limits{}},
		{name: "total_only", args: []string{"-monthly_limit=5"}, want: spending.Limits{Total: 5e9, PerApp: 5e9}},
		{name: "both", args: []string{"-monthly_limit=5", "-monthly_limit_per_app=2"}, want: spending.Limits{Total: 5e9, PerApp: 2e9}},
		{name: "zero_for_each_app", args: []string{"-monthly_limit=5", "-monthly_limit_per_app=0"}, want: spending.Limits{Total: 5e9}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			flags := flag.NewFlagSet("test", flag.ContinueOnError)
			total, perApp := flags.Float64(limitFlag, 0, ""), flags.Float64(appLimitFlag, 0, "")
			if err := flags.Parse(test.args); err != nil {
				t.Fatalf("Parse(%q): %v", test.args, err)
			}
			got, err := spendingLimits(flags, *total, *perApp)
			if err != nil {
				t.Fatalf("spendingLimits with %q: %v", test.args, err)
			}
			if got != test.want {
				t.Errorf("spendingLimits with %q = %+v, want %+v", test.args, got, test.want)
			}
		})
	}
}

func TestParseOpenRouterModels(t *testing.T) {
	for list, want := range map[string][]string{
		"":                             nil,
		"openai/gpt-5-mini":            {"openai/gpt-5-mini"},
		" a/b , c/d:free,, ":           {"a/b", "c/d:free"},
		"qwen/qwen3-coder,z-ai/glm-5 ": {"qwen/qwen3-coder", "z-ai/glm-5"},
	} {
		got, err := parseOpenRouterModels(list)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("parseOpenRouterModels(%q) = %q, %v, want %q", list, got, err, want)
		}
	}
}

func TestServeRejectsUnknownPlanModels(t *testing.T) {
	for _, model := range []string{"gemini-9", "gemini-4-hydrogen-high", "claude-opus-5-6", "orca/batch", "maker/other"} {
		err := serve([]string{"-port=-1", "-config_dir=" + t.TempDir(), "-openrouter_models=maker/model", "-plan_model=" + model})
		if err == nil || !strings.Contains(err.Error(), "invalid -plan_model") || !strings.Contains(err.Error(), model) {
			t.Errorf("serve with plan model %s = %v, want an error that names it", model, err)
		}
	}
	for _, model := range []string{"", "gemini-4-hydrogen", "maker/model"} {
		// The port is checked later, and stops Orca from starting.
		err := serve([]string{"-port=-1", "-config_dir=" + t.TempDir(), "-openrouter_models=maker/model", "-plan_model=" + model})
		if err == nil || !strings.Contains(err.Error(), "invalid port") {
			t.Errorf("serve with plan model %q = %v, want only an error about the port", model, err)
		}
	}
}

func TestPlanModelNeeds(t *testing.T) {
	tests := []struct {
		name                         string
		model, geminiKey, openRouter string
		hasLimit                     bool
		want                         string
	}{
		{name: "not_set"},
		{name: "gemini", model: "gemini-4-hydrogen", geminiKey: "key", hasLimit: true},
		{name: "openrouter", model: "maker/model", openRouter: "key", hasLimit: true},
		{name: "gemini_with_the_other_key", model: "gemini-4-hydrogen", openRouter: "key", hasLimit: true, want: "GEMINI_API_KEY"},
		{name: "openrouter_with_the_other_key", model: "maker/model", geminiKey: "key", hasLimit: true, want: "OPENROUTER_API_KEY"},
		{name: "no_limit", model: "gemini-4-hydrogen", geminiKey: "key", want: "monthly_limit"},
		{name: "nothing", model: "gemini-4-hydrogen", want: "GEMINI_API_KEY and monthly_limit"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := planModelNeeds(test.model, test.geminiKey, test.openRouter, test.hasLimit); got != test.want {
				t.Errorf("planModelNeeds(%q, %q, %q, %t) = %q, want %q", test.model, test.geminiKey, test.openRouter, test.hasLimit, got, test.want)
			}
		})
	}
}

func TestServeReadsSettingsFile(t *testing.T) {
	tests := []struct {
		name     string
		settings string
		wantErr  string
	}{
		{name: "setting_is_used", settings: "fast_model: gemma4:cloud", wantErr: "cloud service"},
		{name: "config_dir", settings: "config_dir: /elsewhere", wantErr: "unknown setting"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "orca.yaml"), []byte(test.settings), 0o600); err != nil {
				t.Fatal(err)
			}
			err := serve([]string{"-port=-1", "-config_dir=" + dir})
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Errorf("serve with %q = %v, want an error containing %q", test.settings, err, test.wantErr)
			}
		})
	}
}

func TestParseHTTPURL(t *testing.T) {
	tests := []struct {
		raw     string
		wantErr bool
	}{
		{raw: "http://localhost:11434"},
		{raw: "https://api.anthropic.com"},
		{raw: "localhost:11434", wantErr: true},
		{raw: "ftp://localhost", wantErr: true},
		{raw: "http://", wantErr: true},
		{raw: "", wantErr: true},
	}
	for _, test := range tests {
		got, err := parseHTTPURL(test.raw)
		if gotErr := err != nil; gotErr != test.wantErr {
			t.Errorf("parseHTTPURL(%q) error = %v, want error: %t", test.raw, err, test.wantErr)
			continue
		}
		if err == nil && got.String() != test.raw {
			t.Errorf("parseHTTPURL(%q) = %q, want %q", test.raw, got, test.raw)
		}
	}
}
