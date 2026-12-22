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

	"go.yaml.in/yaml/v3"
)

// Apply sets flags from the settings file at path, which has one "name: value"
// line for each flag. Flags given on the command line keep their value. A
// missing file changes nothing. The file can't set config_dir, because that flag
// says where the file is.
func Apply(flags *flag.FlagSet, path string) error {
	settings, err := Read(path)
	if err != nil {
		return err
	}
	given := make(map[string]bool)
	flags.Visit(func(f *flag.Flag) { given[f.Name] = true })
	// Sorting makes the same mistake come up first each time.
	for _, name := range slices.Sorted(maps.Keys(settings)) {
		value := settings[name]
		if flags.Lookup(name) == nil || name == "config_dir" {
			return fmt.Errorf("%s has an unknown setting %q", path, name)
		}
		if given[name] {
			continue
		}
		if err := flags.Set(name, value); err != nil {
			return fmt.Errorf("%s has an invalid value for %s: %w", path, name, err)
		}
	}
	return nil
}

// Read returns the settings in the file at path by name, without checking them. A
// missing file has no settings.
func Read(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var settings map[string]string
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&settings); err != nil && !errors.Is(err, io.EOF) { // EOF means an empty file
		return nil, fmt.Errorf("read settings from %s: %w", path, err)
	}
	// YAML files can have several parts. Only the first is used, so settings in
	// another would be lost.
	if err := decoder.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s has settings after a line with --- or ..., remove that line", path)
	}
	return settings, nil
}
