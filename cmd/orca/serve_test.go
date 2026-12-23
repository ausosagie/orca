package main

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	err := serve([]string{"-port=-1", "-config_dir=" + t.TempDir(), "-fast_model=gemma4:cloud"})
	if err == nil || !strings.Contains(err.Error(), "cloud service") {
		t.Errorf("serve(-fast_model=gemma4:cloud) = %v, want a cloud service error", err)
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
	err := serve([]string{"-port=-1", "-config_dir=" + t.TempDir(), "-ollama_url=http://127.0.0.1:11434", "-lmstudio_url=http://127.0.0.1:1234"})
	if err == nil || !strings.Contains(err.Error(), "not both") {
		t.Errorf("serve with both -ollama_url and -lmstudio_url = %v, want an error saying not both", err)
	}
}

func TestServeRequiresModelsWithLMStudio(t *testing.T) {
	err := serve([]string{"-port=-1", "-config_dir=" + t.TempDir(), "-lmstudio_url=http://127.0.0.1:1234"})
	if err == nil || !strings.Contains(err.Error(), "set models") {
		t.Errorf("serve with -lmstudio_url and no models = %v, want an error that says to set them", err)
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
			settings: "ollama_url: http://127.0.0.1:11434\nlmstudio_url: http://127.0.0.1:1234\nmodels: [{name: meta/muse-glimmer-1.5, provider: lmstudio, tier: low}]\n",
			wantErr:  "not both",
		},
		{
			name:     "missing_models",
			settings: "lmstudio_url: http://127.0.0.1:1234\n",
			wantErr:  "set models",
		},
		{
			name:     "old_batch_model",
			settings: "lmstudio_url: http://127.0.0.1:1234\nbatch_model: meta/muse-glimmer-1.5\n",
			wantErr:  `- {name: "meta/muse-glimmer-1.5", provider: lmstudio, tier: low}`,
		},
		{
			name:     "valid_lmstudio_settings",
			settings: "lmstudio_url: http://127.0.0.1:1234\nmodels: [{name: meta/muse-glimmer-1.5, provider: lmstudio, tier: low}]\n",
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

func TestServeReadsSettingsFile(t *testing.T) {
	tests := []struct {
		name     string
		settings string
		wantErr  string
	}{
		{name: "setting_is_used", settings: "fast_model: gemma4:cloud", wantErr: "cloud service"},
		{name: "config_dir", settings: "config_dir: /elsewhere", wantErr: "unknown setting"},
		{name: "strategy", settings: "strategy: cheap", wantErr: "invalid -strategy"},
		{name: "pool_is_checked", settings: "models: [{name: gemma4:cloud, provider: ollama, tier: low}]", wantErr: "cloud service"},
		{name: "old_setting", settings: "batch_model: gemma4:26b", wantErr: `- {name: "gemma4:26b", provider: ollama, tier: low}`},
		// The port is checked last, so everything else was accepted.
		{name: "pool", settings: "strategy: local\nmodels: [{name: gemma4, provider: ollama, tier: low}]\napps: {a: {tier: low}}", wantErr: "invalid port"},
		{name: "nothing", wantErr: "invalid port"},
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
