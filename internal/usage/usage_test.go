package usage

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ausosagie/orca/internal/spending"
)

var december = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

func mustAdd(t *testing.T, l *Log, r Record) {
	t.Helper()
	if err := l.Add(r); err != nil {
		t.Fatalf("Add(%+v): %v", r, err)
	}
}

func TestRecordsAreReadBack(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "new", "usage")
	cost := spending.Dollars(0.25)
	full := Record{
		Time: december, App: "app", Requested: "claude-x", Model: "local", Provider: "ollama", Status: 200, Seconds: 1.5,
		Tokens: &Tokens{Input: 30, Cached: 20, Output: 10}, Cost: &cost,
	}
	l := NewLog(dir)
	mustAdd(t, l, full)
	mustAdd(t, l, Record{Time: december})

	got, unreadable, err := Read(dir, "2026-12")
	if err != nil || unreadable != 0 || len(got) != 2 {
		t.Fatalf("Read = %d records, %d unreadable, error %v, want 2, 0 and no error", len(got), unreadable, err)
	}
	if got[0].Tokens == nil || *got[0].Tokens != *full.Tokens {
		t.Errorf("Tokens = %v, want %v", got[0].Tokens, *full.Tokens)
	}
	if got[0].Cost == nil || *got[0].Cost != cost {
		t.Errorf("Cost = %v, want %v", got[0].Cost, cost)
	}
	got[0].Tokens, got[0].Cost, full.Tokens, full.Cost = nil, nil, nil, nil // compared above
	if got[0] != full {
		t.Errorf("First record = %+v, want %+v", got[0], full)
	}
	if got[1].Tokens != nil || got[1].Cost != nil {
		t.Errorf("Second record has tokens %v and cost %v, want neither", got[1].Tokens, got[1].Cost)
	}

	for path, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, "2026-12.jsonl"): 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); runtime.GOOS != "windows" && got != want { // Windows has no such permissions
			t.Errorf("Permissions of %s = %v, want %v", path, got, want)
		}
	}
}

func TestMonthsAreInUTC(t *testing.T) {
	dir := t.TempDir()
	newYork := time.FixedZone("", -5*60*60)
	mustAdd(t, NewLog(dir), Record{Time: time.Date(2026, 12, 31, 20, 0, 0, 0, newYork)})
	for month, want := range map[string]int{"2026-12": 0, "2027-01": 1} {
		if got, _, err := Read(dir, month); err != nil || len(got) != want {
			t.Errorf("Read(%s) = %d records, error %v, want %d", month, len(got), err, want)
		}
	}
}

func TestReadSkipsDamagedLines(t *testing.T) {
	dir := t.TempDir()
	const content = `{"model":"a"}` + "\n\n" + `{"model":` + "\n" + `{"model":"b"}` + "\n" + `{"mod`
	if err := os.WriteFile(filepath.Join(dir, "2026-12.jsonl"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got, unreadable, err := Read(dir, "2026-12")
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(got) != 2 || unreadable != 2 {
		t.Errorf("Read = %d records and %d unreadable, want 2 and 2", len(got), unreadable)
	}
}

// A record that was cut off must not damage the next one.
func TestAddAfterHalfWrittenRecord(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "2026-12.jsonl"), []byte(`{"model":"par`), 0o600); err != nil {
		t.Fatal(err)
	}
	l := NewLog(dir)
	mustAdd(t, l, Record{Time: december})
	mustAdd(t, l, Record{Time: december})
	if got, unreadable, err := Read(dir, "2026-12"); err != nil || len(got) != 2 || unreadable != 1 {
		t.Errorf("Read = %d records, %d unreadable, error %v, want 2, 1 and no error", len(got), unreadable, err)
	}
}

func TestReadErrors(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "2026-11.jsonl"), 0o700); err != nil { // can't be read as a file
		t.Fatal(err)
	}
	for _, month := range []string{"2026-11", "2026-13", "", "../2026-12"} {
		if _, _, err := Read(dir, month); err == nil {
			t.Errorf("Read(%q) returned no error", month)
		}
	}
}

func TestLongModelNamesAreCut(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("x", 100_000)
	mustAdd(t, NewLog(dir), Record{Time: december, Requested: long, Model: long})
	info, err := os.Stat(filepath.Join(dir, "2026-12.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if got, most := info.Size(), int64(1000); got > most {
		t.Errorf("File has %d bytes, want at most %d", got, most)
	}
}

func TestConcurrentAdd(t *testing.T) {
	dir := t.TempDir()
	l := NewLog(dir)
	const n = 50
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			if err := l.Add(Record{Time: december}); err != nil {
				t.Errorf("Add: %v", err)
			}
		})
	}
	wg.Wait()
	if got, unreadable, err := Read(dir, "2026-12"); err != nil || unreadable != 0 || len(got) != n {
		t.Errorf("Read = %d records, %d unreadable, error %v, want %d, 0 and no error", len(got), unreadable, err, n)
	}
}
