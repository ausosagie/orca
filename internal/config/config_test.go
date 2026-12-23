package config

import (
	"flag"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ausosagie/orca/internal/router"
)

func writeSettings(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "orca.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestApply(t *testing.T) {
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	port := flags.Int("port", 1, "")
	model := flags.String("fast_model", "", "")
	wait := flags.Duration("max_wait", time.Second, "")
	login := flags.Bool("forward_claude_login", false, "")
	unset := flags.String("strategy", "default", "")
	if err := flags.Parse([]string{"-port=2"}); err != nil {
		t.Fatal(err)
	}
	path := writeSettings(t, `
# A comment.
port: 3
fast_model: llama3.1:latest
max_wait: 20s
forward_claude_login: true
`)

	if _, err := Apply(flags, path); err != nil {
		t.Fatalf("Apply returned an error: %v", err)
	}
	if *port != 2 {
		t.Errorf("port = %d, want 2 from the command line", *port)
	}
	if got, want := *model, "llama3.1:latest"; got != want {
		t.Errorf("fast_model = %q, want %q", got, want)
	}
	if got, want := *wait, 20*time.Second; got != want {
		t.Errorf("max_wait = %s, want %s", got, want)
	}
	if !*login {
		t.Error("forward_claude_login = false, want true")
	}
	if got, want := *unset, "default"; got != want {
		t.Errorf("strategy = %q, want %q", got, want)
	}
}

func TestApplyRejectsMistakes(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{name: "unknown_setting", content: "prot: 3"},
		{name: "invalid_value", content: "port: many"},
		{name: "repeated_setting", content: "port: 3\nport: 4"},
		{name: "second_part", content: "port: 3\n---\nport: 4"},
		{name: "text_after_end", content: "port: 3\n...\ngarbage: ["},
		{name: "not_settings", content: "- port"},
		{name: "list_for_a_flag", content: "port: [3]"},
		{name: "no_models", content: "models:"},
		{name: "empty_models", content: "models: []"},
		{name: "models_as_text", content: "models: llama3.1"},
		{name: "model_as_text", content: "models: [llama3.1]"},
		{name: "model_without_name", content: "models: [{provider: ollama, tier: low}]"},
		{name: "model_without_provider", content: "models: [{name: a, tier: low}]"},
		{name: "model_without_tier", content: "models: [{name: a, provider: ollama}]"},
		{name: "model_with_empty_tier", content: "models: [{name: a, provider: ollama, tier: }]"},
		{name: "model_with_unknown_tier", content: "models: [{name: a, provider: ollama, tier: best}]"},
		{name: "model_with_unknown_field", content: "models: [{name: a, provider: ollama, tier: low, teir: low}]"},
		{name: "model_with_repeated_field", content: "models: [{name: a, provider: ollama, tier: low, tier: high}]"},
		{name: "repeated_models", content: "models: [{name: a, provider: ollama, tier: low}]\nmodels: [{name: b, provider: ollama, tier: low}]"},
		{name: "app_with_unknown_tier", content: "apps: {a: {tier: best}}"},
		{name: "app_with_unknown_strategy", content: "apps: {a: {strategy: fast}}"},
		{name: "app_with_unknown_field", content: "apps: {a: {local_only: true}}"},
		{name: "app_as_text", content: "apps: {a: low}"},
		{name: "repeated_app", content: "apps: {a: {tier: low}, a: {tier: high}}"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			flags := flag.NewFlagSet("test", flag.ContinueOnError)
			flags.Int("port", 1, "")
			if _, err := Apply(flags, writeSettings(t, test.content)); err == nil {
				t.Errorf("Apply(%q) succeeded, want an error", test.content)
			}
		})
	}
}

func TestReadPool(t *testing.T) {
	settings, err := Read(writeSettings(t, `
port: 3
models:   # the pool
  - {name: "gemma4:26b", provider: ollama, tier: low}
  - name: maker/model:free
    provider: openrouter
    tier: max
apps:
  openclaw: {tier: high, strategy: quality}
  claude-code: {strategy: local}
  other:
`))
	if err != nil {
		t.Fatalf("Read returned an error: %v", err)
	}
	if want := map[string]string{"port": "3"}; !maps.Equal(settings.Flags, want) {
		t.Errorf("Flags = %q, want %q", settings.Flags, want)
	}
	wantModels := []router.Model{
		{Name: "gemma4:26b", Provider: "ollama", Tier: router.TierLow},
		{Name: "maker/model:free", Provider: "openrouter", Tier: router.TierMax},
	}
	if !slices.Equal(settings.Models, wantModels) {
		t.Errorf("Models = %#v, want %#v", settings.Models, wantModels)
	}
	wantApps := map[string]router.Preference{
		"openclaw":    {Tier: router.TierHigh, Strategy: router.Quality},
		"claude-code": {Strategy: router.Local},
		"other":       {},
	}
	if !maps.Equal(settings.Apps, wantApps) {
		t.Errorf("Apps = %+v, want %+v", settings.Apps, wantApps)
	}
}

// The error must have lines that can be copied into the file.
func TestApplyReplacesOldSettings(t *testing.T) {
	tests := []struct {
		name, content string
		want          []router.Model
	}{
		{name: "all", content: "batch_model: gemma4:26b\nopenrouter_models: a/b:free, c/d, a/b:free,\nplan_model: gemini-4-hydrogen", want: []router.Model{
			{Name: "gemma4:26b", Provider: "ollama", Tier: router.TierLow},
			{Name: "a/b:free", Provider: "openrouter", Tier: router.TierMedium},
			{Name: "c/d", Provider: "openrouter", Tier: router.TierMedium},
			{Name: "gemini-4-hydrogen", Provider: "gemini", Tier: router.TierHigh},
		}},
		{name: "plan_model_from_openrouter", content: "openrouter_models: a/b, c/d\nplan_model: c/d", want: []router.Model{
			{Name: "llama3.1:latest", Provider: "ollama", Tier: router.TierLow},
			{Name: "a/b", Provider: "openrouter", Tier: router.TierMedium},
			{Name: "c/d", Provider: "openrouter", Tier: router.TierHigh},
		}},
		{name: "same_name_twice", content: "lmstudio_url: http://127.0.0.1:1234\nbatch_model: a/b\nopenrouter_models: A/b, c/d", want: []router.Model{
			{Name: "a/b", Provider: "lmstudio", Tier: router.TierLow},
			{Name: "c/d", Provider: "openrouter", Tier: router.TierMedium},
		}},
		{name: "ollama_name_like_openrouter", content: "batch_model: a/b\nopenrouter_models: a/b", want: []router.Model{
			{Name: "a/b", Provider: "ollama", Tier: router.TierLow},
			{Name: "a/b", Provider: "openrouter", Tier: router.TierMedium},
		}},
		{name: "lm_studio_without_a_model", content: "lmstudio_url: http://127.0.0.1:1234\nplan_model: gemini-4-hydrogen", want: []router.Model{
			{Name: "gemini-4-hydrogen", Provider: "gemini", Tier: router.TierHigh},
		}},
		{name: "old_and_new", content: "batch_model: gemma4:26b\nmodels: [{name: x, provider: ollama, tier: low}]", want: []router.Model{
			{Name: "gemma4:26b", Provider: "ollama", Tier: router.TierLow},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// They count as old even if a flag still has the name.
			flags := flag.NewFlagSet("test", flag.ContinueOnError)
			flags.String("batch_model", "", "")
			_, err := Apply(flags, writeSettings(t, test.content))
			if err == nil {
				t.Fatalf("Apply(%q) succeeded, want an error", test.content)
			}
			_, lines, ok := strings.Cut(err.Error(), "\n\n")
			if !ok {
				t.Fatalf("Apply(%q) = %v, want lines to copy after an empty one", test.content, err)
			}
			settings, err := Read(writeSettings(t, lines))
			if err != nil {
				t.Fatalf("Reading the suggested lines: %v\n%s", err, lines)
			}
			if !slices.Equal(settings.Models, test.want) {
				t.Errorf("Suggested models = %#v, want %#v", settings.Models, test.want)
			}
		})
	}
}

func TestApplyWithoutSettings(t *testing.T) {
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	for _, content := range []string{"", "# Only a comment.\n"} {
		if _, err := Apply(flags, writeSettings(t, content)); err != nil {
			t.Errorf("Apply(%q) returned an error: %v", content, err)
		}
	}
	if _, err := Apply(flags, filepath.Join(t.TempDir(), "orca.yaml")); err != nil {
		t.Errorf("Apply(missing file) returned an error: %v", err)
	}
}

func TestApplyRejectsUnreadableFile(t *testing.T) {
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	// A directory can't be read as a file, even by an administrator.
	if _, err := Apply(flags, t.TempDir()); err == nil {
		t.Error("Apply with an unreadable file succeeded, want an error")
	}
}
