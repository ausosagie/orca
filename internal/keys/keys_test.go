package keys

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	return NewStore(filepath.Join(t.TempDir(), "orca", "keys.json"))
}

func mustCreate(t *testing.T, s *Store, name string, allowCloud bool) string {
	t.Helper()
	key, err := s.Create(name, allowCloud)
	if err != nil {
		t.Fatalf("Create(%q, %t) returned an error: %v", name, allowCloud, err)
	}
	return key
}

func TestIdentify(t *testing.T) {
	s := newTestStore(t)
	private := mustCreate(t, s, "private", false)
	open := mustCreate(t, s, "open", true)

	tests := []struct {
		name      string
		key       string
		wantApp   string
		wantCloud bool
		wantErr   error
	}{
		{name: "local_only", key: private, wantApp: "private"},
		{name: "not_local_only", key: open, wantApp: "open", wantCloud: true},
		{name: "wrong_key", key: Prefix + "wrong", wantErr: ErrUnknownKey},
		{name: "no_key", key: "", wantErr: ErrUnknownKey},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := s.Identify(test.key)
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("Identify(%q) error = %v, want %v", test.key, err, test.wantErr)
			}
			if got.Name != test.wantApp || got.AllowCloud != test.wantCloud {
				t.Errorf("Identify(%q) = %+v, want name %q and cloud allowed %t", test.key, got, test.wantApp, test.wantCloud)
			}
		})
	}
}

func TestIdentifyBeforeFirstKey(t *testing.T) {
	s := newTestStore(t)
	if app, err := s.Identify(""); err != nil || app.Name != "" || !app.AllowCloud {
		t.Errorf(`Identify("") = %+v, %v, want an app with no name that may use the cloud`, app, err)
	}
	if _, err := s.Identify(Prefix + "deleted"); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("Identify(unknown key) error = %v, want %v", err, ErrUnknownKey)
	}
}

func TestIdentifyRejectsDamagedFile(t *testing.T) {
	for _, content := range []string{"", "[{", "null", "{}"} {
		path := filepath.Join(t.TempDir(), "keys.json")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewStore(path).Identify(""); err == nil {
			t.Errorf("Identify with key file %q succeeded, want an error", content)
		}
	}
}

func TestIdentifyRejectsUnreadableFile(t *testing.T) {
	// A directory can't be read as a file, even by an administrator.
	if app, err := NewStore(t.TempDir()).Identify(""); err == nil {
		t.Errorf(`Identify("") with an unreadable key file = %+v, want an error`, app)
	}
}

func TestCreateKeepsDamagedFile(t *testing.T) {
	const damaged = `[{"name":"app"`
	path := filepath.Join(t.TempDir(), "keys.json")
	if err := os.WriteFile(path, []byte(damaged), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(path).Create("new", true); err == nil {
		t.Error("Create with a damaged key file succeeded, want an error")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != damaged {
		t.Errorf("Key file after Create = %q, want it unchanged: %q", got, damaged)
	}
}

func TestIdentifyWhileKeysChange(t *testing.T) {
	s := newTestStore(t)
	key := mustCreate(t, s, "app", true)

	changesDone := make(chan error, 1)
	go func() {
		// A second Store stands in for the "orca keys" command.
		other := NewStore(s.path)
		for range 200 {
			if _, err := other.Create("temporary", true); err != nil {
				changesDone <- err
				return
			}
			if err := other.Delete("temporary"); err != nil {
				changesDone <- err
				return
			}
		}
		changesDone <- nil
	}()
	for {
		if _, err := s.Identify(key); err != nil {
			t.Errorf("Identify while keys change returned an error: %v", err)
			<-changesDone
			return
		}
		select {
		case err := <-changesDone:
			if err != nil {
				t.Errorf("Changing keys returned an error: %v", err)
			}
			return
		case <-time.After(time.Millisecond): // or on Windows the file would always be open
		}
	}
}

func TestIdentifyRejectsLostFile(t *testing.T) {
	s := newTestStore(t)
	key := mustCreate(t, s, "app", true)
	if _, err := s.Identify(key); err != nil {
		t.Fatalf("Identify returned an error: %v", err)
	}
	if err := os.Remove(s.path); err != nil {
		t.Fatal(err)
	}
	if app, err := s.Identify(""); err == nil {
		t.Errorf(`Identify("") after the key file was lost = %+v, want an error`, app)
	}
}

func TestLostCloudSettingMeansLocalOnly(t *testing.T) {
	s := newTestStore(t)
	key := mustCreate(t, s, "app", true)
	data, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	misspelled := strings.Replace(string(data), "allow_cloud", "allowed_cloud", 1)
	if err := os.WriteFile(s.path, []byte(misspelled), 0o600); err != nil {
		t.Fatal(err)
	}

	app, err := s.Identify(key)
	if err != nil {
		t.Fatalf("Identify returned an error: %v", err)
	}
	if app.AllowCloud {
		t.Error("AllowCloud = true after its setting was lost, want false")
	}
}

func TestCreateRejectsDuplicateAndEmptyNames(t *testing.T) {
	s := newTestStore(t)
	mustCreate(t, s, "app", true)
	for _, name := range []string{"app", ""} {
		if _, err := s.Create(name, false); err == nil {
			t.Errorf("Create(%q) succeeded, want an error", name)
		}
	}
}

func TestDelete(t *testing.T) {
	s := newTestStore(t)
	key := mustCreate(t, s, "first", false)
	other := mustCreate(t, s, "second", false)

	if err := s.Delete("first"); err != nil {
		t.Fatalf("Delete(first) returned an error: %v", err)
	}
	if _, err := s.Identify(key); !errors.Is(err, ErrUnknownKey) {
		t.Errorf("Identify(deleted key) error = %v, want %v", err, ErrUnknownKey)
	}
	if _, err := s.Identify(other); err != nil {
		t.Errorf("Identify(remaining key) returned an error: %v", err)
	}
	if err := s.Delete("first"); err == nil {
		t.Error("Delete(first) succeeded twice, want an error the second time")
	}
}

func TestFileIsPrivateAndHasNoKeys(t *testing.T) {
	s := newTestStore(t)
	key := mustCreate(t, s, "app", false)

	info, err := os.Stat(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := info.Mode().Perm(), os.FileMode(0o600); runtime.GOOS != "windows" && got != want { // Windows has no such permissions
		t.Errorf("Key file permissions = %o, want %o", got, want)
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), strings.TrimPrefix(key, Prefix)) {
		t.Error("Key file contains the key itself, want only its hash")
	}
}
