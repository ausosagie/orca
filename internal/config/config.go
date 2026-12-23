// Package config reads Orca's settings file.
package config

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/ausosagie/orca/internal/router"
	"go.yaml.in/yaml/v3"
)

// Settings is what a settings file says.
type Settings struct {
	Flags  map[string]string            // the settings that are also flags, by name
	Models []router.Model               // the pool, or nil if the file has none
	Apps   map[string]router.Preference // by the name of the app's key
}

// Apply reads the settings file at path, and sets flags from the lines that have the
// name of one. Flags given on the command line keep their value. A missing file
// changes nothing. The file can't set config_dir, because that flag says where the
// file is.
func Apply(flags *flag.FlagSet, path string) (Settings, error) {
	settings, err := Read(path)
	if err != nil {
		return Settings{}, err
	}
	if err := checkOldSettings(settings.Flags); err != nil {
		return Settings{}, fmt.Errorf("%s %w", path, err)
	}
	given := make(map[string]bool)
	flags.Visit(func(f *flag.Flag) { given[f.Name] = true })
	// Sorting makes the same mistake come up first each time.
	for _, name := range slices.Sorted(maps.Keys(settings.Flags)) {
		value := settings.Flags[name]
		if flags.Lookup(name) == nil || name == "config_dir" {
			return Settings{}, fmt.Errorf("%s has an unknown setting %q", path, name)
		}
		if given[name] {
			continue
		}
		if err := flags.Set(name, value); err != nil {
			return Settings{}, fmt.Errorf("%s has an invalid value for %s: %w", path, name, err)
		}
	}
	return settings, nil
}

// Read returns the settings in the file at path. It checks models and apps, but not
// Flags. A missing file has no settings.
func Read(path string) (Settings, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Settings{}, nil
	}
	if err != nil {
		return Settings{}, err
	}
	var lines map[string]yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&lines); err != nil && !errors.Is(err, io.EOF) { // EOF means an empty file
		return Settings{}, fmt.Errorf("read settings from %s: %w", path, err)
	}
	// YAML files can have several parts. Only the first is used, so settings in
	// another would be lost.
	if err := decoder.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return Settings{}, fmt.Errorf("%s has settings after a line with --- or ..., remove that line", path)
	}

	settings := Settings{Flags: make(map[string]string)}
	for _, name := range slices.Sorted(maps.Keys(lines)) {
		node := lines[name]
		var err error
		switch name {
		case "models":
			settings.Models, err = readModels(&node)
		case "apps":
			settings.Apps, err = readApps(&node)
		default:
			var value string
			err = node.Decode(&value)
			settings.Flags[name] = value
		}
		if err != nil {
			return Settings{}, fmt.Errorf("%s has an invalid value for %s: %w", path, name, err)
		}
	}
	return settings, nil
}

// readModels reads the pool. Every model needs all fields, because a guess could
// send prompts to the wrong place or give weak answers.
func readModels(node *yaml.Node) ([]router.Model, error) {
	var entries []map[string]string
	if err := node.Decode(&entries); err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, errors.New("the list is empty, add a model or remove the setting")
	}
	var models []router.Model
	for i, entry := range entries {
		// The name helps to find the mistake, but may be missing.
		where := fmt.Sprintf("model %d (%q)", i+1, entry["name"])
		if err := checkFields(entry, "name", "provider", "tier"); err != nil {
			return nil, fmt.Errorf("%s: %w", where, err)
		}
		for _, field := range []string{"name", "provider", "tier"} {
			if entry[field] == "" {
				return nil, fmt.Errorf("%s: %s is missing", where, field)
			}
		}
		tier, err := router.ParseTier(entry["tier"])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", where, err)
		}
		models = append(models, router.Model{Name: entry["name"], Provider: entry["provider"], Tier: tier})
	}
	return models, nil
}

// readApps reads what each app prefers.
func readApps(node *yaml.Node) (map[string]router.Preference, error) {
	var entries map[string]map[string]string
	if err := node.Decode(&entries); err != nil {
		return nil, err
	}
	apps := make(map[string]router.Preference)
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[name]
		if err := checkFields(entry, "tier", "strategy"); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		var preference router.Preference
		var err error
		if text, ok := entry["tier"]; ok {
			if preference.Tier, err = router.ParseTier(text); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
		}
		if text, ok := entry["strategy"]; ok {
			if preference.Strategy, err = router.ParseStrategy(text); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
		}
		apps[name] = preference
	}
	return apps, nil
}

// checkFields returns an error if entry has a field that isn't in known.
func checkFields(entry map[string]string, known ...string) error {
	for _, field := range slices.Sorted(maps.Keys(entry)) {
		if !slices.Contains(known, field) {
			return fmt.Errorf("unknown field %q, want %s", field, strings.Join(known, ", "))
		}
	}
	return nil
}

// checkOldSettings returns an error if there are settings that models replaced. It
// says what to write instead.
func checkOldSettings(settings map[string]string) error {
	var old []string
	for _, name := range []string{"batch_model", "openrouter_models", "plan_model"} {
		if _, ok := settings[name]; ok {
			old = append(old, name)
		}
	}
	if len(old) == 0 {
		return nil
	}

	batch, plan := settings["batch_model"], settings["plan_model"]
	local := router.Ollama
	if settings["lmstudio_url"] != "" {
		local = router.LMStudio
	} else if batch == "" {
		batch = "llama3.1:latest" // what Orca used without the setting
	}
	var models []router.Model
	if batch != "" {
		models = append(models, router.Model{Name: batch, Provider: local, Tier: router.TierLow})
	}
	seen := make(map[string]bool)
	if local == router.LMStudio {
		// It can have the same names as OpenRouter, but a name can only be there once.
		// Ollama's names are different, because they always have a tag.
		seen[strings.ToLower(batch)] = true
	}
	for name := range strings.SplitSeq(settings["openrouter_models"], ",") {
		name = strings.TrimSpace(name)
		tier := router.TierMedium
		if name != "" && name == plan {
			tier, plan = router.TierHigh, ""
		}
		if seen[strings.ToLower(name)] || name == "" {
			continue
		}
		seen[strings.ToLower(name)] = true
		models = append(models, router.Model{Name: name, Provider: router.OpenRouter, Tier: tier})
	}
	if plan != "" {
		models = append(models, router.Model{Name: plan, Provider: router.Gemini, Tier: router.TierHigh})
	}

	if len(models) == 0 {
		return fmt.Errorf("has settings that were replaced: %s. Remove them, and list your models from LM Studio under models, see docs/apps.md", strings.Join(old, ", "))
	}
	var b strings.Builder
	for _, m := range models {
		fmt.Fprintf(&b, "\n  - {name: %q, provider: %s, tier: %s}", m.Name, m.Provider, m.Tier)
	}
	return fmt.Errorf("has settings that were replaced: %s. Remove them and add these lines, or only the ones missing if there is a list of models already, after checking that each tier suits the model:\n\nmodels:%s", strings.Join(old, ", "), b.String())
}
