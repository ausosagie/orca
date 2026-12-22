package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
