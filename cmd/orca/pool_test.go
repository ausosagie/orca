package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/ausosagie/orca/internal/router"
)

func TestCheckPool(t *testing.T) {
	tests := []struct {
		name     string
		lmStudio bool // whether Orca uses LM Studio instead of Ollama
		provider string
		models   []string
		wantErr  string // or empty if the models are fine
	}{
		{name: "ollama", provider: "ollama", models: []string{"llama3.1", "gemma4:26b", "hf.co/maker/model:q4"}},
		{name: "openrouter", provider: "openrouter", models: []string{"openai/gpt-5-mini", "maker/model:free"}},
		{name: "gemini", provider: "gemini", models: []string{"gemini-4-hydrogen"}},
		{name: "repeated", provider: "ollama", models: []string{"a", "b", "a"}, wantErr: "twice"},
		{name: "repeated_without_tag", provider: "ollama", models: []string{"llama3.1", "Llama3.1:latest"}, wantErr: "twice"},
		{name: "ollama_cloud", provider: "ollama", models: []string{"gpt-oss:120b-cloud"}, wantErr: "cloud service"},
		{name: "own_name", provider: "ollama", models: []string{"orca"}, wantErr: "let Orca choose"},
		{name: "own_name_with_tag", provider: "ollama", models: []string{"orca:latest"}, wantErr: "let Orca choose"},
		{name: "own_name_in_capitals", provider: "ollama", models: []string{"Orca"}, wantErr: "let Orca choose"},
		{name: "own_name_in_full", provider: "ollama", models: []string{"registry.ollama.ai/library/orca"}, wantErr: "let Orca choose"},
		{name: "own_hint_in_capitals", provider: "ollama", models: []string{"Orca/High"}, wantErr: "let Orca choose"},
		{name: "own_hint", provider: "openrouter", models: []string{"orca/high"}, wantErr: "let Orca choose"},
		{name: "no_author", provider: "openrouter", models: []string{"gpt-5-mini"}, wantErr: "not the full name"},
		{name: "no_model", provider: "openrouter", models: []string{"openai/"}, wantErr: "not the full name"},
		{name: "list", provider: "openrouter", models: []string{"a/b,c/d"}, wantErr: "not the full name"},
		{name: "preset", provider: "openrouter", models: []string{"openai/gpt-5-mini@preset/x"}, wantErr: "not the full name"},
		{name: "router", provider: "openrouter", models: []string{"openrouter/auto"}, wantErr: "different models"},
		{name: "alias", provider: "openrouter", models: []string{"~openai/gpt-latest"}, wantErr: "different models"},
		{name: "unknown_gemini", provider: "gemini", models: []string{"gemini-9"}, wantErr: "knows the price"},
		{name: "gemini_with_level", provider: "gemini", models: []string{"gemini-4-hydrogen-high"}, wantErr: "knows the price"},
		{name: "claude", provider: "anthropic", models: []string{"claude-opus-5-6"}, wantErr: `unknown provider "anthropic"`},
		{name: "lm_studio", lmStudio: true, provider: "lmstudio", models: []string{"meta/muse-glimmer-1.5"}},
		{name: "lm_studio_with_cloud_model", lmStudio: true, provider: "openrouter", models: []string{"a/b"}},
		{name: "lm_studio_repeated", lmStudio: true, provider: "lmstudio", models: []string{"a/b", "A/B"}, wantErr: "twice"},
		{name: "lm_studio_own_name", lmStudio: true, provider: "lmstudio", models: []string{"Orca"}, wantErr: "let Orca choose"},
		{name: "lm_studio_without_address", provider: "lmstudio", models: []string{"a"}, wantErr: "needs lmstudio_url"},
		{name: "ollama_with_lm_studio", lmStudio: true, provider: "ollama", models: []string{"a"}, wantErr: "instead of Ollama"},
		{name: "wrong_case", provider: "Ollama", models: []string{"a"}, wantErr: "unknown provider"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var pool []router.Model
			for _, name := range test.models {
				pool = append(pool, router.Model{Name: name, Provider: test.provider, Tier: router.TierLow})
			}
			localProvider := router.Ollama
			if test.lmStudio {
				localProvider = router.LMStudio
			}
			err := checkPool(pool, localProvider)
			if test.wantErr == "" {
				if err != nil {
					t.Errorf("checkPool(%v) = %v, want no error", pool, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Errorf("checkPool(%v) = %v, want an error containing %q", pool, err, test.wantErr)
			}
		})
	}
	if err := checkPool(defaultPool, router.Ollama); err != nil {
		t.Errorf("checkPool(defaultPool) = %v, want no error", err)
	}
}

func TestPoolWarnings(t *testing.T) {
	openRouter := router.Model{Name: "a/b", Provider: router.OpenRouter, Tier: router.TierLow}
	gemini := router.Model{Name: "gemini-4-hydrogen", Provider: router.Gemini, Tier: router.TierHigh}
	both := map[string]string{router.OpenRouter: "key", router.Gemini: "key"}
	tests := []struct {
		name     string
		pool     []router.Model
		keys     map[string]string
		hasLimit bool
		want     []string // part of each warning
	}{
		{name: "nothing_needed", pool: defaultPool},
		{name: "all_there", pool: []router.Model{openRouter, gemini}, keys: both, hasLimit: true},
		{name: "wrong_key", pool: []router.Model{gemini}, keys: map[string]string{router.OpenRouter: "key"}, hasLimit: true, want: []string{"OPENROUTER_API_KEY isn't used", "gemini are off, they need GEMINI_API_KEY"}},
		{name: "no_limit", pool: []router.Model{openRouter, gemini}, keys: both, want: []string{"openrouter are off, they need monthly_limit", "gemini are off, they need monthly_limit"}},
		{name: "nothing_there", pool: []router.Model{openRouter}, want: []string{"they need OPENROUTER_API_KEY and monthly_limit"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := poolWarnings(test.pool, test.keys, test.hasLimit)
			if !slices.EqualFunc(got, test.want, strings.Contains) {
				t.Errorf("poolWarnings = %q, want warnings with %q", got, test.want)
			}
		})
	}
}
