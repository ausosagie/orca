package atomicfile

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

func TestWriteReplacesFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.json")
	for _, content := range []string{"a long first version", "second"} {
		if err := Write(path, []byte(content)); err != nil {
			t.Fatalf("Write(%q): %v", content, err)
		}
		if got, err := Read(path); err != nil || string(got) != content {
			t.Errorf("Read = %q, %v, want %q", got, err, content)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); runtime.GOOS != "windows" && got != 0o600 { // Windows has no such permissions
		t.Errorf("Permissions = %o, want 600", got)
	}
	if got, want := fileNames(t, dir), []string{"file.json"}; !slices.Equal(got, want) {
		t.Errorf("Files after Write = %q, want %q", got, want)
	}
}

func TestFailedWriteLeavesNothingBehind(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "file.json"), 0o700); err != nil { // can't be replaced by a file
		t.Fatal(err)
	}
	if err := Write(filepath.Join(dir, "file.json"), []byte("new")); err == nil {
		t.Error("Write over a directory succeeded, want an error")
	}
	if got, want := fileNames(t, dir), []string{"file.json"}; !slices.Equal(got, want) {
		t.Errorf("Files after Write = %q, want %q", got, want)
	}
}

func TestReadMissingFile(t *testing.T) {
	if _, err := Read(filepath.Join(t.TempDir(), "file.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Read = %v, want %v", err, fs.ErrNotExist)
	}
}

// Another process, such as orca status, may have the file open at that moment.
func TestWriteWhileFileIsOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file.json")
	if err := Write(path, []byte("old")); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	timer := time.AfterFunc(50*time.Millisecond, func() { f.Close() })
	defer timer.Stop()
	if err := Write(path, []byte("new")); err != nil {
		t.Errorf("Write while the file was open: %v", err)
	}
	if got, err := Read(path); err != nil || string(got) != "new" {
		t.Errorf("Read = %q, %v, want %q", got, err, "new")
	}
}

func TestReadDuringWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file.json")
	versions := [][]byte{bytes.Repeat([]byte("a"), 10_000), bytes.Repeat([]byte("b"), 20_000)}
	if err := Write(path, versions[0]); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 100 {
			if err := Write(path, versions[i%2]); err != nil {
				t.Errorf("Write: %v", err)
				return
			}
		}
	}()
	for {
		got, err := Read(path)
		if err != nil {
			t.Errorf("Read: %v", err)
		} else if !bytes.Equal(got, versions[0]) && !bytes.Equal(got, versions[1]) {
			t.Errorf("Read returned %d bytes that are neither version", len(got))
		}
		select {
		case <-done:
			return
		case <-time.After(time.Millisecond): // or the writer would never find the file closed
		}
	}
}

// fileNames returns the names of the files in dir.
func fileNames(t *testing.T, dir string) []string {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range files {
		names = append(names, f.Name())
	}
	return names
}
