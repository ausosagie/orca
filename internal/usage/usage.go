// Package usage keeps a record of the requests that Orca sent to models. It has
// no text from prompts or replies in it.
package usage

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ausosagie/orca/internal/spending"
)

// Record describes one request.
type Record struct {
	Time      time.Time `json:"time"`          // when Orca sent it
	App       string    `json:"app,omitempty"` // empty if the app has no Orca key
	Requested string    `json:"requested"`     // the model that the app asked for
	Model     string    `json:"model"`         // the model that Orca sent it to
	Provider  string    `json:"provider"`      // "ollama", "anthropic", "openrouter" or "gemini"
	Status    int       `json:"status"`        // HTTP status, or 0 if there was no reply
	Seconds   float64   `json:"seconds"`       // time until the reply ended

	// Tokens is nil if the provider didn't report them, or the reply was cut off.
	Tokens *Tokens `json:"tokens,omitempty"`
	// Cost is what counts towards the spending limits, in billionths of a US
	// dollar. It is nil if Orca didn't pay.
	Cost *spending.Amount `json:"cost,omitempty"`
}

// Tokens is the size of a request and its reply.
type Tokens struct {
	Input  int64 `json:"input"`  // the whole prompt, including Cached
	Cached int64 `json:"cached"` // the part of Input that the model had read before
	Output int64 `json:"output"`
}

// MonthFormat is the time layout of the months that Read accepts.
const MonthFormat = "2006-01"

// Log adds records to files in a directory, one for each month in UTC. It is safe
// for concurrent use.
type Log struct {
	dir string
	mu  sync.Mutex // keeps lines whole
}

// NewLog returns a Log that keeps its files in dir. The first record creates dir.
func NewLog(dir string) *Log {
	return &Log{dir: dir}
}

// Add saves a record.
func (l *Log) Add(r Record) error {
	r.Time = r.Time.UTC()
	r.Requested, r.Model = shorten(r.Requested), shorten(r.Model)
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return err
	}
	// Opening the file each time lets the user delete it while Orca is running.
	f, err := os.OpenFile(monthPath(l.dir, r.Time.Format(MonthFormat)), os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if endsMidLine(f) {
		line = append([]byte{'\n'}, line...)
	}
	if _, err := f.Write(line); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// endsMidLine reports whether the last write to f stopped halfway, such as on a
// full disk. The next record would otherwise be lost with it.
func endsMidLine(f *os.File) bool {
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return false
	}
	last := make([]byte, 1)
	_, err = f.ReadAt(last, info.Size()-1)
	return err == nil && last[0] != '\n'
}

// shorten limits the length of a model name, because apps choose it.
func shorten(name string) string {
	const longest = 200
	if len(name) <= longest {
		return name
	}
	return name[:longest] + "..."
}

// Read returns the records of a month, such as "2026-12", from the files in dir.
// It leaves out lines that it can't read, and returns how many there are. A
// month without a file has no records.
func Read(dir, month string) (records []Record, unreadable int, err error) {
	if _, err := time.Parse(MonthFormat, month); err != nil {
		return nil, 0, fmt.Errorf("%q is not a month, want one such as 2026-12", month)
	}
	f, err := os.Open(monthPath(dir, month))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	lines := bufio.NewReader(f)
	for {
		line, err := lines.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var r Record
			if json.Unmarshal(line, &r) == nil {
				records = append(records, r)
			} else {
				unreadable++
			}
		}
		if errors.Is(err, io.EOF) {
			return records, unreadable, nil
		}
		if err != nil {
			return nil, 0, err
		}
	}
}

func monthPath(dir, month string) string {
	return filepath.Join(dir, month+".jsonl")
}
