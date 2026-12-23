package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ausosagie/orca/internal/usage"
)

func TestExplain(t *testing.T) {
	dir := t.TempDir()
	log := usage.NewLog(usageDir(dir))
	at := func(minute int) time.Time { return time.Date(2026, 12, 5, 10, minute, 0, 0, time.UTC) }
	for _, c := range []usage.Choice{
		{Time: at(3), App: "openclaw", Requested: "orca/high", Tier: "high", Strategy: "economy", Tokens: 12_345, Reason: "it is the only model that can answer", Models: []usage.Considered{
			{Model: "gemini-4-hydrogen", Provider: "gemini", Tier: "high", Answered: true, Result: "answered"},
			{Model: "gemma4:26b", Provider: "ollama", Tier: "low", Result: "below the tier"},
		}},
		{Time: at(1), App: "agy", Requested: "first", Tier: "low", Strategy: "local", Reason: "x"},
		{Time: at(2), Requested: "second\x1b[31m", Tier: "low", Strategy: "local", Reason: "x"},
	} {
		if err := log.AddChoice(c); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) string {
		t.Helper()
		var out strings.Builder
		if err := explain(append([]string{"-config_dir=" + dir, "-month=2026-12"}, args...), &out); err != nil {
			t.Fatalf("explain(%q): %v", args, err)
		}
		return out.String()
	}

	got := run()
	for _, want := range []string{
		"openclaw asked for orca/high, about 12.3K tokens\nTier high or better, strategy economy: it is the only model that can answer\n",
		"* gemini-4-hydrogen  gemini  high  answered\n",
		"  gemma4:26b         ollama  low   below the tier\n",
		"An app without a key asked for second?[31m",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("explain printed no %q:\n%s", want, got)
		}
	}
	if first, second, third := strings.Index(got, "first"), strings.Index(got, "second"), strings.Index(got, "orca/high"); first < 0 || first > second || second > third {
		t.Errorf("explain printed the requests in another order than they were sent in:\n%s", got)
	}
	if got := run("-n=1"); strings.Contains(got, "second") || !strings.Contains(got, "orca/high") {
		t.Errorf("explain -n=1 = %s, want only the last request", got)
	}
	if got := run("-app=agy"); strings.Contains(got, "openclaw") || !strings.Contains(got, "first") {
		t.Errorf("explain -app=agy = %s, want only that app's request", got)
	}
	if got := run("-month=2026-11"); !strings.Contains(got, "chose no models in 2026-11") {
		t.Errorf("explain for a month without requests = %s, want it to say so", got)
	}

	if err := os.WriteFile(filepath.Join(usageDir(dir), "2026-10.choices.jsonl"), []byte("{damaged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := run("-month=2026-10"); !strings.Contains(got, "Left out 1 damaged") {
		t.Errorf("explain with a damaged line = %s, want it to say so", got)
	}
}

func TestExplainRejectsMistakes(t *testing.T) {
	for _, arg := range []string{"extra", "-n=0", "-month=December"} {
		if err := explain([]string{"-config_dir=" + t.TempDir(), arg}, new(strings.Builder)); err == nil {
			t.Errorf("explain(%s) succeeded, want an error", arg)
		}
	}
}
