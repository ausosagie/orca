package spending

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// openLedger opens a Ledger in dir that the test closes when it ends.
func openLedger(t *testing.T, dir string, limits Limits) *Ledger {
	t.Helper()
	l, err := Open(dir, limits)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { l.Close() }) // closing twice is harmless
	return l
}

// preventSaving puts a directory where spending.json belongs, which no file can
// replace. The function it returns removes the directory.
func preventSaving(t *testing.T, dir string) (allow func()) {
	t.Helper()
	path := filepath.Join(dir, "spending.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

// mustReserve reserves money that is known to be available.
func mustReserve(t *testing.T, l *Ledger, app string, amount Amount) *Reservation {
	t.Helper()
	r, err := l.Reserve(app, amount)
	if err != nil {
		t.Fatalf("Reserve(%q, %s): %v", app, amount, err)
	}
	return r
}

func TestDollars(t *testing.T) {
	tests := []struct {
		dollars float64
		want    Amount
	}{
		{dollars: 0, want: 0},
		{dollars: 1.5, want: 1_500_000_000},
		{dollars: 0.1 + 0.2, want: 300_000_000},
		{dollars: 0.0000000001, want: 1}, // rounds up, so that nothing is free by accident
		{dollars: -1, want: maxDollars * 1e9},
		{dollars: math.NaN(), want: maxDollars * 1e9},
		{dollars: math.Inf(1), want: maxDollars * 1e9},
	}
	for _, test := range tests {
		if got := Dollars(test.dollars); got != test.want {
			t.Errorf("Dollars(%v) = %d, want %d", test.dollars, got, test.want)
		}
	}
}

func TestAmountString(t *testing.T) {
	for amount, want := range map[Amount]string{0: "$0.00", Dollars(5): "$5.00", Dollars(0.0012): "$0.001200"} {
		if got := amount.String(); got != want {
			t.Errorf("Amount(%d).String() = %q, want %q", amount, got, want)
		}
	}
}

func TestReserveStopsAtLimits(t *testing.T) {
	tests := []struct {
		name    string
		app     string
		amount  Amount
		wantErr *LimitError // nil if there is enough money
	}{
		{name: "up_to_app_limit", app: "a", amount: 5},
		{name: "over_app_limit", app: "a", amount: 6, wantErr: &LimitError{App: "a", Highest: 6, Left: 5, Limit: 20}},
		{name: "up_to_total", app: "c", amount: 10},
		{name: "over_total", app: "c", amount: 11, wantErr: &LimitError{Highest: 11, Left: 10, Limit: 40}},
		{name: "huge", app: "c", amount: math.MaxInt64, wantErr: &LimitError{App: "c", Highest: math.MaxInt64, Left: 20, Limit: 20}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			l := openLedger(t, t.TempDir(), Limits{Total: 40, PerApp: 20})
			mustReserve(t, l, "a", 15)
			mustReserve(t, l, "b", 15)

			_, err := l.Reserve(test.app, test.amount)

			if test.wantErr == nil {
				if err != nil {
					t.Errorf("Reserve(%q, %d) = %v, want no error", test.app, test.amount, err)
				}
				return
			}
			var got *LimitError
			if !errors.As(err, &got) {
				t.Fatalf("Reserve(%q, %d) = %v, want a LimitError", test.app, test.amount, err)
			}
			if *got != *test.wantErr {
				t.Errorf("Reserve(%q, %d) = %+v, want %+v", test.app, test.amount, *got, *test.wantErr)
			}
		})
	}
}

func TestNegativeReservationIsRefused(t *testing.T) {
	l := openLedger(t, t.TempDir(), Limits{Total: 10, PerApp: 10})
	if _, err := l.Reserve("a", -1); err == nil {
		t.Error("Reserve(-1) succeeded, want an error")
	}
}

func TestLimitBelowSpending(t *testing.T) {
	dir := t.TempDir()
	l := openLedger(t, dir, Limits{Total: 10, PerApp: 10})
	mustReserve(t, l, "a", 10)
	l.Close()

	l = openLedger(t, dir, Limits{Total: 5, PerApp: 5})
	_, err := l.Reserve("a", 1)
	var limitErr *LimitError
	if !errors.As(err, &limitErr) || limitErr.Left != 0 {
		t.Errorf("Reserve after lowering the limit = %v, want a LimitError with nothing left", err)
	}
}

func TestSettle(t *testing.T) {
	l := openLedger(t, t.TempDir(), Limits{Total: 10, PerApp: 10})
	r := mustReserve(t, l, "a", 10)
	if err := r.Settle(4); err != nil {
		t.Fatalf("Settle(4): %v", err)
	}
	if err := r.Settle(0); err != nil { // must not give the money back twice
		t.Fatalf("Second Settle: %v", err)
	}
	if _, err := l.Reserve("a", 7); err == nil {
		t.Error("Reserve(7) succeeded with 6 left, want an error")
	}
	mustReserve(t, l, "a", 6)
}

func TestSettleAboveReservation(t *testing.T) {
	l := openLedger(t, t.TempDir(), Limits{Total: 10, PerApp: 10})
	if err := mustReserve(t, l, "a", 5).Settle(9); err != nil {
		t.Fatalf("Settle(9): %v", err)
	}
	if _, err := l.Reserve("a", 2); err == nil {
		t.Error("Reserve(2) succeeded with 1 left, want an error")
	}
}

func TestConcurrentReservationsStayWithinLimit(t *testing.T) {
	const limit = 10
	l := openLedger(t, t.TempDir(), Limits{Total: limit, PerApp: limit})
	var wg sync.WaitGroup
	granted := make(chan struct{}, 50)
	for range 50 {
		wg.Go(func() {
			if _, err := l.Reserve("a", 1); err == nil {
				granted <- struct{}{}
			}
		})
	}
	wg.Wait()
	if got := len(granted); got != limit {
		t.Errorf("%d reservations of 1 were granted, want %d", got, limit)
	}
}

func TestSpendingSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	limits := Limits{Total: 10, PerApp: 10}
	l := openLedger(t, dir, limits)
	if err := mustReserve(t, l, "a", 5).Settle(2); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	mustReserve(t, l, "a", 3) // Orca stops before this is settled
	l.Close()

	l = openLedger(t, dir, limits)
	if _, err := l.Reserve("a", 6); err == nil {
		t.Error("Reserve(6) succeeded after a restart with 5 left, want an error")
	}
	mustReserve(t, l, "a", 5)
}

func TestNewMonthStartsAtZero(t *testing.T) {
	l := openLedger(t, t.TempDir(), Limits{Total: 10, PerApp: 10})
	// Already January in some time zones, but not in UTC.
	now := time.Date(2027, 1, 1, 1, 0, 0, 0, time.FixedZone("ahead", 2*60*60))
	l.now = func() time.Time { return now }
	old := mustReserve(t, l, "a", 10)
	if _, err := l.Reserve("a", 1); err == nil {
		t.Error("Reserve succeeded in the last hour of the month with nothing left, want an error")
	}

	now = now.Add(time.Hour)
	mustReserve(t, l, "a", 10)
	// This money belongs to December, so it must not make room in January.
	if err := old.Settle(0); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	if _, err := l.Reserve("a", 1); err == nil {
		t.Error("Reserve succeeded after settling last month's request, want an error")
	}
}

func TestDamagedFileIsAnError(t *testing.T) {
	const header = `{"unit":"billionths of a US dollar",`
	for name, content := range map[string]string{
		"empty":          "",
		"half":           header + `"months":{"2026-12":{"a":`,
		"null":           "null",
		"no_months":      header + `"other":{}}`,
		"null_month":     header + `"months":{"2026-12":null}}`,
		"negative":       header + `"months":{"2026-12":{"a":-5}}}`,
		"unknown_unit":   `{"unit":"dollars","months":{}}`,
		"unknown_period": header + `"months":{"December":{"a":5}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "spending.json"), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if l, err := Open(dir, Limits{Total: 10, PerApp: 10}); err == nil {
				l.Close()
				t.Errorf("Open with %q succeeded, want an error", content)
			}
		})
	}
}

func TestDeletedFileDoesNotResetSpending(t *testing.T) {
	dir := t.TempDir()
	l := openLedger(t, dir, Limits{Total: 10, PerApp: 10})
	mustReserve(t, l, "a", 9)
	if err := os.Remove(filepath.Join(dir, "spending.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve("a", 2); err == nil {
		t.Error("Reserve(2) succeeded after deleting the file with 1 left, want an error")
	}
}

func TestReservationNeedsSavedFile(t *testing.T) {
	dir := t.TempDir()
	l := openLedger(t, dir, Limits{Total: 10, PerApp: 10})
	allowSaving := preventSaving(t, dir)
	var limitErr *LimitError
	if _, err := l.Reserve("a", 1); err == nil || errors.As(err, &limitErr) {
		t.Errorf("Reserve without saving = %v, want an error about saving", err)
	}
	allowSaving()
	mustReserve(t, l, "a", 10) // the failed one must not count
}

func TestOnlyOneLedgerForEachFile(t *testing.T) {
	dir := t.TempDir()
	limits := Limits{Total: 10, PerApp: 10}
	first := openLedger(t, dir, limits)
	if second, err := Open(dir, limits); err == nil {
		second.Close()
		t.Error("Open succeeded while another Ledger uses the file, want an error")
	} else if !strings.Contains(err.Error(), "another Orca") {
		t.Errorf("Open while another Ledger uses the file = %v, want an error that names another Orca", err)
	}
	first.Close()
	openLedger(t, dir, limits)
}

func TestFileDeletedBetweenRuns(t *testing.T) {
	dir := t.TempDir()
	limits := Limits{Total: 10, PerApp: 10}
	openLedger(t, dir, limits).Close()
	if err := os.Remove(filepath.Join(dir, "spending.json")); err != nil {
		t.Fatal(err)
	}
	if l, err := Open(dir, limits); err == nil {
		l.Close()
		t.Error("Open without the file it used before succeeded, want an error")
	}

	// Deleting both files starts again on purpose.
	if err := os.Remove(filepath.Join(dir, "spending.lock")); err != nil {
		t.Fatal(err)
	}
	openLedger(t, dir, limits)
}

func TestUnreadableFileIsAnError(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "spending.json"), 0o700); err != nil { // can't be read as a file
		t.Fatal(err)
	}
	if l, err := Open(dir, Limits{Total: 10, PerApp: 10}); err == nil {
		l.Close()
		t.Error("Open with an unreadable file succeeded, want an error")
	}
}

func TestConcurrentSettling(t *testing.T) {
	const requests = 50
	l := openLedger(t, t.TempDir(), Limits{Total: 2 * requests, PerApp: 2 * requests})
	var wg sync.WaitGroup
	for range requests {
		r := mustReserve(t, l, "a", 2)
		wg.Go(func() {
			if err := r.Settle(1); err != nil {
				t.Errorf("Settle(1): %v", err)
			}
		})
	}
	wg.Wait()
	if _, err := l.Reserve("a", requests+1); err == nil {
		t.Errorf("Reserve(%d) succeeded with %d left, want an error", requests+1, requests)
	}
	mustReserve(t, l, "a", requests)
}

func TestSettleThatCannotBeSaved(t *testing.T) {
	dir := t.TempDir()
	l := openLedger(t, dir, Limits{Total: 10, PerApp: 10})
	r := mustReserve(t, l, "a", 10)
	allowSaving := preventSaving(t, dir)
	if err := r.Settle(1); err == nil {
		t.Error("Settle without saving succeeded, want an error")
	}
	allowSaving()
	if _, err := l.Reserve("a", 1); err == nil {
		t.Error("Reserve(1) succeeded, want the full amount to stay spent")
	}
}

func TestRead(t *testing.T) {
	dir := t.TempDir()
	if apps, limits, err := Read(dir, "2026-12"); len(apps) != 0 || limits != (Limits{}) || err != nil {
		t.Errorf("Read without a file = %v, %v, %v, want nothing", apps, limits, err)
	}

	first := openLedger(t, dir, Limits{Total: 100, PerApp: 50})
	first.now = func() time.Time { return time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC) }
	mustReserve(t, first, "app", 30)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	// The new limits must be saved before anything else is spent.
	want := Limits{Total: 200, PerApp: 70}
	openLedger(t, dir, want)

	apps, limits, err := Read(dir, "2026-12") // while the ledger is open
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(apps) != 1 || apps["app"] != 30 {
		t.Errorf("Read spending = %v, want 30 for app", apps)
	}
	if limits != want {
		t.Errorf("Read limits = %+v, want %+v", limits, want)
	}
	if apps, _, err := Read(dir, "2026-11"); len(apps) != 0 || err != nil {
		t.Errorf("Read of another month = %v, %v, want nothing", apps, err)
	}
}

// Files from before limits were saved have none.
func TestFileWithoutLimits(t *testing.T) {
	dir := t.TempDir()
	const old = `{"unit":"billionths of a US dollar","months":{"2026-12":{"app":30}}}`
	if err := os.WriteFile(filepath.Join(dir, "spending.json"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	openLedger(t, dir, Limits{Total: 100, PerApp: 50})
	apps, limits, err := Read(dir, "2026-12")
	if err != nil || apps["app"] != 30 || limits.Total != 100 {
		t.Errorf("Read = %v, %+v, %v, want 30 for app and a total limit of 100", apps, limits, err)
	}
}

func TestForgetLimits(t *testing.T) {
	dir := t.TempDir()
	if err := ForgetLimits(dir); err != nil {
		t.Errorf("ForgetLimits without a file: %v", err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Errorf("ForgetLimits left files %v, error %v, want none", files, err)
	}

	l := openLedger(t, dir, Limits{Total: 100, PerApp: 50})
	l.now = func() time.Time { return time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC) }
	mustReserve(t, l, "app", 30)
	if err := ForgetLimits(dir); err == nil {
		t.Error("ForgetLimits succeeded while another Orca uses the limits")
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ForgetLimits(dir); err != nil {
		t.Fatalf("ForgetLimits: %v", err)
	}
	apps, limits, err := Read(dir, "2026-12")
	if err != nil || apps["app"] != 30 || limits != (Limits{}) {
		t.Errorf("Read = %v, %+v, %v, want 30 for app and no limits", apps, limits, err)
	}
}

func TestUnsavedLimitsAreAnError(t *testing.T) {
	dir := t.TempDir()
	if err := openLedger(t, dir, Limits{Total: 100, PerApp: 50}).Close(); err != nil {
		t.Fatal(err)
	}
	// The file can still be read. Unix needs a read-only directory to stop it from
	// being replaced, and Windows needs a read-only file.
	if err := os.Chmod(filepath.Join(dir, "spending.json"), 0o400); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) }) // or the directory can't be removed
	if l, err := Open(dir, Limits{Total: 200, PerApp: 50}); err == nil {
		l.Close()
		t.Error("Open succeeded without saving the new limits")
	}
}
