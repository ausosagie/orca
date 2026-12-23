package main

import (
	"fmt"
	"strings"

	"github.com/ausosagie/orca/internal/api"
	"github.com/ausosagie/orca/internal/ollama"
	"github.com/ausosagie/orca/internal/prices"
	"github.com/ausosagie/orca/internal/router"
)

// defaultPool is used if orca.yaml has no models.
var defaultPool = []router.Model{{Name: "llama3.1:latest", Provider: router.Ollama, Tier: router.TierLow}}

// providerVariables are the environment variables with Orca's key for each provider
// that needs one.
var providerVariables = map[string]string{
	router.OpenRouter: "OPENROUTER_API_KEY",
	router.Gemini:     "GEMINI_API_KEY",
}

// checkPool returns an error if Orca can't use a model in the pool. Checking this at
// the start keeps a mistake from being noticed only when the model is needed.
// localProvider is the provider of local models that Orca uses.
func checkPool(pool []router.Model, localProvider string) error {
	seen := make(map[string]bool)
	for _, m := range pool {
		name := m.Name
		if m.IsLocal() {
			name = api.LocalName(m.Provider, name)
		}
		if seen[name] {
			return fmt.Errorf("%q is there twice, but a name must stand for one model, so keep only one of them", m.Name)
		}
		seen[name] = true
		if name == "orca" || name == "orca:latest" || strings.HasPrefix(name, "orca/") {
			return fmt.Errorf("%q is a name that apps use to let Orca choose", m.Name)
		}
		var err error
		switch m.Provider {
		case router.Ollama:
			if localProvider != router.Ollama {
				return fmt.Errorf("%q has the provider ollama, but with lmstudio_url Orca uses LM Studio instead of Ollama", m.Name)
			}
			err = checkOllamaModel(m.Name)
		case router.LMStudio:
			if localProvider != router.LMStudio {
				return fmt.Errorf("%q has the provider lmstudio, which needs lmstudio_url", m.Name)
			}
		case router.OpenRouter:
			err = checkOpenRouterModel(m.Name)
		case router.Gemini:
			if _, ok := prices.GeminiModel(m.Name); !ok {
				err = fmt.Errorf("%q must be a Gemini model that Orca knows the price of, such as gemini-4-hydrogen", m.Name)
			}
		default:
			err = fmt.Errorf("%q has the unknown provider %q, want %s, %s, %s or %s", m.Name, m.Provider, router.Ollama, router.LMStudio, router.OpenRouter, router.Gemini)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// checkOllamaModel returns an error if Ollama wouldn't run a model on this device.
func checkOllamaModel(name string) error {
	if ollama.IsCloudModel(name) {
		return fmt.Errorf("%q runs on Ollama's cloud service, choose a model that runs on this device", name)
	}
	return nil
}

// checkOpenRouterModel refuses names that let OpenRouter pick the model, because the
// user should know what they pay for.
func checkOpenRouterModel(name string) error {
	author, model, _ := strings.Cut(name, "/")
	if author == "" || model == "" || strings.ContainsAny(name, "@, ") {
		return fmt.Errorf("%q is not the full name of an OpenRouter model, such as openai/gpt-5-mini", name)
	}
	if author == "openrouter" || strings.HasPrefix(name, "~") {
		return fmt.Errorf("%q can stand for different models, choose one model", name)
	}
	return nil
}

// poolText lists the pool on one line, as in "low: ollama/llama3.1:latest".
func poolText(pool []router.Model) string {
	var parts []string
	for _, m := range pool {
		parts = append(parts, fmt.Sprintf("%s: %s", m.Tier, m))
	}
	return strings.Join(parts, ", ")
}

// poolWarnings says which models in the pool can't be used, and which keys are for
// models that aren't in it. keys has Orca's key for each provider in providerVariables.
func poolWarnings(pool []router.Model, keys map[string]string, hasLimit bool) []string {
	var warnings []string
	for _, provider := range []string{router.OpenRouter, router.Gemini} {
		count := 0
		for _, m := range pool {
			if m.Provider == provider {
				count++
			}
		}
		variable := providerVariables[provider]
		var needs []string
		if keys[provider] == "" {
			needs = append(needs, variable)
		}
		if !hasLimit {
			needs = append(needs, limitFlag)
		}
		switch {
		case count == 0 && keys[provider] != "":
			warnings = append(warnings, fmt.Sprintf("%s isn't used, because models in orca.yaml has none from %s", variable, provider))
		case count > 0 && len(needs) > 0:
			warnings = append(warnings, fmt.Sprintf("Models from %s are off, they need %s", provider, strings.Join(needs, " and ")))
		}
	}
	return warnings
}
