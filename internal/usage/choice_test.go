package usage

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestChoicesAreSeparateFromRecords(t *testing.T) {
	dir := t.TempDir()
	log := NewLog(dir)
	c := Choice{
		Time: time.Date(2026, 12, 31, 23, 30, 0, 0, time.FixedZone("behind", -3600)), App: "app", Requested: strings.Repeat("a", 300), Tier: "high",
		Strategy: "economy", Tokens: 5, Reason: "why", Models: []Considered{{Model: "m", Provider: "p", Tier: "high", Answered: true, Result: "answered"}},
	}
	if err := log.AddChoice(c); err != nil {
		t.Fatal(err)
	}
	if err := log.Add(Record{Time: c.Time, Model: "m"}); err != nil {
		t.Fatal(err)
	}

	got, unreadable, err := ReadChoices(dir, "2027-01") // the month in UTC
	if err != nil || unreadable != 0 || len(got) != 1 {
		t.Fatalf("ReadChoices = %+v, %d unreadable, error %v, want one choice", got, unreadable, err)
	}
	c.Time, c.Requested = c.Time.UTC(), shorten(c.Requested)
	if !reflect.DeepEqual(got[0], c) {
		t.Errorf("ReadChoices = %+v, want %+v", got[0], c)
	}
	if records, unreadable, err := Read(dir, "2027-01"); err != nil || unreadable != 0 || len(records) != 1 {
		t.Errorf("Read = %+v, %d unreadable, error %v, want one record", records, unreadable, err)
	}
	if _, _, err := ReadChoices(dir, "../2027-01"); err == nil {
		t.Error("ReadChoices with a path succeeded, want an error")
	}
}
