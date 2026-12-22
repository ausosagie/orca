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

func TestServeRejectsUnsafeProviderSettings(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		url     string
		wantErr string
	}{
		{name: "orca_key_as_provider_key", key: "orca_secret", url: "https://api.anthropic.com", wantErr: "holds an Orca key"},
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
