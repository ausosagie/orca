package main

import (
	"strings"
	"testing"
)

func TestServeRejectsLeftoverArguments(t *testing.T) {
	// The unusable port makes serve return even if the check is missing.
	err := serve([]string{"-port=-1", "-forward_claude_login", "false"})
	if err == nil || !strings.Contains(err.Error(), "unexpected argument") {
		t.Errorf("serve(-forward_claude_login false) = %v, want an unexpected argument error", err)
	}
}

func TestServeRejectsCloudModels(t *testing.T) {
	for _, flag := range []string{"-batch_model=gemma4:cloud", "-fast_model=gemma4:cloud"} {
		err := serve([]string{"-port=-1", flag})
		if err == nil || !strings.Contains(err.Error(), "cloud service") {
			t.Errorf("serve(%s) = %v, want a cloud service error", flag, err)
		}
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
