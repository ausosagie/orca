package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ausosagie/orca/internal/api"
	"github.com/ausosagie/orca/internal/spending"
	"github.com/ausosagie/orca/internal/usage"
)

// unusedPort is reserved, so no program on this device listens on it.
const unusedPort = "1"

func runStatus(t *testing.T, args ...string) string {
	t.Helper()
	var out strings.Builder
	if err := status(args, &out); err != nil {
		t.Fatalf("status(%q): %v", args, err)
	}
	return out.String()
}

func TestStatusOutput(t *testing.T) {
	dir := t.TempDir()
	const spent = `{"unit":"billionths of a US dollar","limits":{"total":5000000000,"per_app":2000000000},"months":{"2026-12":{"code":120000000,"claw":4000000}}}`
	if err := os.WriteFile(filepath.Join(dir, "spending.json"), []byte(spent), 0o600); err != nil {
		t.Fatal(err)
	}
	log := usage.NewLog(usageDir(dir))
	when := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	cost := spending.Dollars(0.12)
	for _, r := range []usage.Record{
		{App: "code", Model: "claude-x", Provider: "anthropic", Status: 200, Seconds: 1, Tokens: &usage.Tokens{Input: 12_000, Cached: 9_000, Output: 500}},
		{App: "code", Model: "claude-x", Provider: "anthropic", Status: 200, Seconds: 2, Tokens: &usage.Tokens{Input: 1_500_000, Output: 5}},
		{App: "code", Model: "claude-x", Provider: "anthropic", Status: 200, Seconds: 6}, // cut off
		{App: "code", Model: "claude-x", Provider: "anthropic", Status: 529, Seconds: 90},
		{App: "claw", Model: "gemma", Provider: "ollama", Status: 200, Seconds: 4, Tokens: &usage.Tokens{Input: 10, Output: 5}},
		{App: "claw", Model: "gemma", Provider: "ollama", Seconds: 9}, // no reply
		{App: "bad\x1b[2J", Model: "a/c", Provider: "openrouter", Status: 200, Seconds: 1, Tokens: &usage.Tokens{Input: 1, Output: 1}, Cost: &cost},
		{Model: "a/b\x1b[2J", Provider: "openrouter", Status: 429, Cost: &cost},
	} {
		r.Time = when
		if err := log.Add(r); err != nil {
			t.Fatal(err)
		}
	}

	const want = `Orca isn't running on port 1.

Paid with Orca's own API keys in 2026-12 (UTC)

APP       SPENT      LIMIT
claw      $0.004000  $2.00
code      $0.12      $2.00
All apps  $0.12      $5.00

Requests in 2026-12 (UTC)

APP       SENT TO     MODEL     REQUESTS  FAILED  TOKENS IN  CACHED  TOKENS OUT  AVERAGE TIME
code      anthropic   claude-x  4         1       1.5M       9000    505         3.0s
claw      ollama      gemma     2         1       10         0       5           4.0s
(no key)  openrouter  a/b?[2J   1         1       -          -       -           -
bad?[2J   openrouter  a/c       1         0       1          0       1           1.0s

Answered on this device: 1 of 5 requests (20%)
Tokens leave out 1 requests whose reply was cut off or didn't report them.
`
	if got := runStatus(t, "-config_dir="+dir, "-port="+unusedPort, "-month=2026-12"); got != want {
		t.Errorf("status printed:\n%s\nwant:\n%s", got, want)
	}
}

func TestStatusWithoutRecords(t *testing.T) {
	const want = `Orca isn't running on port 1.

Orca's own API keys have no spending limit, so they can't spend anything.

No requests recorded in 2026-12 (UTC).
`
	dir := t.TempDir()
	if got := runStatus(t, "-config_dir="+dir, "-port="+unusedPort, "-month=2026-12"); got != want {
		t.Errorf("status printed:\n%s\nwant:\n%s", got, want)
	}
}

// Money that was already spent still shows after the limit is removed.
func TestStatusWithoutLimit(t *testing.T) {
	dir := t.TempDir()
	const spent = `{"unit":"billionths of a US dollar","months":{"2026-12":{"code":120000000}}}`
	if err := os.WriteFile(filepath.Join(dir, "spending.json"), []byte(spent), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, want := runStatus(t, "-config_dir="+dir, "-port="+unusedPort, "-month=2026-12"), "All apps  $0.12  $0.00"; !strings.Contains(got, want) {
		t.Errorf("status has no %q:\n%s", want, got)
	}
}

func TestConfiguredPort(t *testing.T) {
	for settings, want := range map[string]int{"": 4141, "port: 5000": 5000, "port: 0x1388": 5000} {
		dir := t.TempDir()
		if err := os.WriteFile(settingsPath(dir), []byte(settings), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, err := configuredPort(dir); err != nil || got != want {
			t.Errorf("configuredPort with %q = %d, %v, want %d", settings, got, err, want)
		}
	}
}

func TestStatusReportsDamagedLines(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(usageDir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(usageDir(dir), "2026-12.jsonl"), []byte("oops\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, want := runStatus(t, "-config_dir="+dir, "-port="+unusedPort, "-month=2026-12"), "Left out 1 damaged lines"; !strings.Contains(got, want) {
		t.Errorf("status has no %q:\n%s", want, got)
	}
}

// The port comes from orca.yaml, and only Orca counts as running.
func TestStatusFindsOrca(t *testing.T) {
	tests := []struct {
		name  string
		reply string
		want  string
	}{
		{name: "orca", reply: api.HealthReply, want: "Orca is running on port "},
		{name: "another_program", reply: "<html>", want: "Orca isn't running on port "},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != api.HealthPath {
					t.Errorf("status asked for %s, want %s", r.URL.Path, api.HealthPath)
				}
				w.Write([]byte(test.reply)) // a failure means status has gone, which the test notices
			}))
			defer server.Close()
			u, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			// status ignores the other settings.
			if err := os.WriteFile(settingsPath(dir), []byte("fast_model: x\nport: "+u.Port()), 0o600); err != nil {
				t.Fatal(err)
			}
			if got, want := runStatus(t, "-config_dir="+dir), test.want+u.Port()+"."; !strings.HasPrefix(got, want) {
				t.Errorf("status = %q, want it to start with %q", got, want)
			}
		})
	}
}

func TestStatusErrors(t *testing.T) {
	badPort, badSpending := t.TempDir(), t.TempDir()
	if err := os.WriteFile(settingsPath(badPort), []byte("port: many"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badSpending, "spending.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "extra_argument", args: []string{"-config_dir=" + t.TempDir(), "now"}, want: "unexpected argument"},
		{name: "bad_month", args: []string{"-config_dir=" + t.TempDir(), "-port=1", "-month=December"}, want: "is not a month"},
		{name: "missing_directory", args: []string{"-config_dir=/does/not/exist"}, want: "invalid -config_dir"},
		{name: "bad_port", args: []string{"-config_dir=" + badPort}, want: "invalid port"},
		{name: "damaged_spending", args: []string{"-config_dir=" + badSpending, "-port=1"}, want: "read spending"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := status(test.args, new(strings.Builder)); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("status(%q) = %v, want an error containing %q", test.args, err, test.want)
			}
		})
	}
}

func TestStatusShowsLMStudioSeparately(t *testing.T) {
	const (
		here     = "Answered on this device: "
		lmStudio = "Answered by LM Studio, on this device or one linked to it: "
	)
	tests := []struct {
		name      string
		providers []string // "x failed" is a request that x didn't answer
		want      []string
		dontWant  string
	}{
		{name: "only_lmstudio", providers: []string{"lmstudio"}, want: []string{lmStudio + "1 of 1 requests (100%)"}, dontWant: here},
		{
			name:      "both",
			providers: []string{"lmstudio", "ollama", "ollama", "anthropic"},
			want:      []string{here + "2 of 4 requests (50%)", lmStudio + "1 of 4 requests (25%)"},
		},
		{name: "failed", providers: []string{"lmstudio", "lmstudio failed"}, want: []string{lmStudio + "1 of 1 requests (100%)"}, dontWant: here},
		{name: "neither", providers: []string{"anthropic"}, want: []string{here + "0 of 1 requests (0%)"}, dontWant: lmStudio},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			log := usage.NewLog(usageDir(dir))
			for _, provider := range test.providers {
				provider, failed := strings.CutSuffix(provider, " failed")
				r := usage.Record{Time: time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC), App: "app", Model: "m", Provider: provider, Status: 200}
				if failed {
					r.Status = 502
				}
				if err := log.Add(r); err != nil {
					t.Fatal(err)
				}
			}
			got := runStatus(t, "-config_dir="+dir, "-port="+unusedPort, "-month=2026-12")
			for _, want := range test.want {
				if !strings.Contains(got, want) {
					t.Errorf("status printed:\n%s\nwant it to contain %q", got, want)
				}
			}
			if test.dontWant != "" && strings.Contains(got, test.dontWant) {
				t.Errorf("status printed:\n%s\nwant it not to contain %q", got, test.dontWant)
			}
		})
	}
}

func TestFormatCount(t *testing.T) {
	tests := []struct {
		n    int64
		want string
	}{
		{0, "0"}, {9_999, "9999"}, {10_000, "10.0K"}, {999_949, "999.9K"}, {999_950, "1.0M"}, {12_340_000, "12.3M"},
	}
	for _, test := range tests {
		if got := formatCount(test.n); got != test.want {
			t.Errorf("formatCount(%d) = %q, want %q", test.n, got, test.want)
		}
	}
}
