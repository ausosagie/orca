package config

import (
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"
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
	unset := flags.String("batch_model", "default", "")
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

	if err := Apply(flags, path); err != nil {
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
		t.Errorf("batch_model = %q, want %q", got, want)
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
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			flags := flag.NewFlagSet("test", flag.ContinueOnError)
			flags.Int("port", 1, "")
			if err := Apply(flags, writeSettings(t, test.content)); err == nil {
				t.Errorf("Apply(%q) succeeded, want an error", test.content)
			}
		})
	}
}

func TestApplyWithoutSettings(t *testing.T) {
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	for _, content := range []string{"", "# Only a comment.\n"} {
		if err := Apply(flags, writeSettings(t, content)); err != nil {
			t.Errorf("Apply(%q) returned an error: %v", content, err)
		}
	}
	if err := Apply(flags, filepath.Join(t.TempDir(), "orca.yaml")); err != nil {
		t.Errorf("Apply(missing file) returned an error: %v", err)
	}
}

func TestApplyRejectsUnreadableFile(t *testing.T) {
	flags := flag.NewFlagSet("test", flag.ContinueOnError)
	// A directory can't be read as a file, even by an administrator.
	if err := Apply(flags, t.TempDir()); err == nil {
		t.Error("Apply with an unreadable file succeeded, want an error")
	}
}
