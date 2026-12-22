package main

import (
	"errors"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ausosagie/orca/internal/keys"
)

func TestManageKeys(t *testing.T) {
	dir := "-config_dir=" + t.TempDir()
	steps := []struct {
		args []string
		want string // part of the output
	}{
		{args: []string{"list", dir}, want: "No app keys yet"},
		{args: []string{"create", dir, "-local_only", "notes"}, want: keys.Prefix},
		{args: []string{"list", dir}, want: "local only"},
		{args: []string{"delete", dir, "notes"}, want: "No app keys yet"},
	}
	for _, step := range steps {
		var out strings.Builder
		if err := manageKeys(step.args, &out); err != nil {
			t.Fatalf("manageKeys(%q) returned an error: %v", step.args, err)
		}
		if !strings.Contains(out.String(), step.want) {
			t.Errorf("manageKeys(%q) wrote %q, want it to contain %q", step.args, out.String(), step.want)
		}
	}
}

func TestManageKeysRejectsMistakes(t *testing.T) {
	dir := "-config_dir=" + t.TempDir()
	tests := []struct {
		name string
		args []string
	}{
		{name: "no_command"},
		{name: "unknown_command", args: []string{"add", dir, "notes"}},
		{name: "no_app_name", args: []string{"create", dir}},
		{name: "flag_after_name", args: []string{"create", dir, "notes", "-local_only"}},
		{name: "unknown_app", args: []string{"delete", dir, "notes"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var out strings.Builder
			if err := manageKeys(test.args, &out); err == nil {
				t.Errorf("manageKeys(%q) succeeded and wrote %q, want an error", test.args, out.String())
			}
		})
	}
}

func TestMissingConfigDir(t *testing.T) {
	missing := t.TempDir() + "/missing"
	if err := serve([]string{"-port=-1", "-config_dir=" + missing}); err == nil || !strings.Contains(err.Error(), "invalid -config_dir") {
		t.Errorf("serve with a missing directory = %v, want an invalid -config_dir error", err)
	}

	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "") // used in place of HOME on Linux
	t.Setenv("LocalAppData", "")    // used in place of HOME on Windows
	if err := serve([]string{"-port=-1"}); !errors.Is(err, errNoConfigDir) {
		t.Errorf("serve without a home directory = %v, want %v", err, errNoConfigDir)
	}
	if err := manageKeys([]string{"create", "notes"}, io.Discard); !errors.Is(err, errNoConfigDir) {
		t.Errorf("manageKeys(create) without a home directory = %v, want %v", err, errNoConfigDir)
	}
}

func TestDefaultConfigDirOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Windows has a config directory that is copied to other devices")
	}
	local := t.TempDir()
	t.Setenv("AppData", t.TempDir())
	t.Setenv("LocalAppData", local)
	if got, want := defaultConfigDir(), filepath.Join(local, "orca"); got != want {
		t.Errorf("defaultConfigDir() = %q, want %q", got, want)
	}
}
