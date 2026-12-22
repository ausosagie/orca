// Package spending records what each app spends in a month, and refuses requests
// that could pass a limit.
package spending

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Amount is a sum of money in billionths of a US dollar. Whole numbers add up
// exactly, and even one token of a cheap model costs more than one.
type Amount int64

// maxDollars is far above any sensible limit, and far below what would overflow
// an Amount when many are added together.
const maxDollars = 1_000_000

// Dollars converts a number of US dollars to an Amount, rounding up. Anything
// that isn't an amount from zero to maxDollars becomes maxDollars, so that a
// price nobody understands is refused instead of being free.
func Dollars(d float64) Amount {
	if !(d >= 0 && d <= maxDollars) { // also true if d is not a number
		d = maxDollars
	}
	// Rounding first stops 0.1 + 0.2 from costing a billionth more than 0.3.
	return Amount(math.Ceil(math.Round(d*1e12) / 1e3))
}

// String returns a in dollars. Amounts under a cent keep more digits.
func (a Amount) String() string {
	d := float64(a) / 1e9
	if a != 0 && math.Abs(d) < 0.01 {
		return fmt.Sprintf("$%.6f", d)
	}
	return fmt.Sprintf("$%.2f", d)
}

// Limits is the most that may be spent in one calendar month, in UTC.
type Limits struct {
	Total  Amount `json:"total"`   // by all apps together
	PerApp Amount `json:"per_app"` // by each app
}

// LimitError means that a request could pass a limit, so it must not be sent.
type LimitError struct {
	App     string // the app that reached its own limit, or "" for the total
	Highest Amount // the most the request could cost
	Left    Amount // what may still be spent this month
	Limit   Amount
}

func (e *LimitError) Error() string {
	whose := "Orca's"
	if e.App != "" {
		whose = fmt.Sprintf("app %q's", e.App)
	}
	return fmt.Sprintf("this request could cost up to %s, but only %s is left of %s monthly limit of %s", e.Highest, e.Left, whose, e.Limit)
}

// unit is written to the file, to explain its numbers to people who open it.
const unit = "billionths of a US dollar"

// record is the content of the file.
type record struct {
	Unit string `json:"unit"`
	// Limits is only for people and Read. Orca enforces the ones it starts with.
	Limits Limits `json:"limits"`
	// Months has what each app spent, by month and then by app name. It includes
	// the highest possible cost of requests that are still running.
	Months map[string]map[string]Amount `json:"months"`
}

// Ledger keeps a record of spending in a file. Only one Ledger can use a file at
// a time, because two would each allow the full limit. It is safe for concurrent
// use.
type Ledger struct {
	path   string
	limits Limits
	now    func() time.Time
	lock   *os.File

	mu     sync.Mutex // guards months, and writing the file
	months map[string]map[string]Amount
}

// Open returns a Ledger that uses spending.json in dir, and creates it the first
// time. If the file has disappeared since, that is an error, because starting
// again from zero would allow the full limit a second time. The caller must
// close the Ledger.
func Open(dir string, limits Limits) (*Ledger, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lock, err := lockFile(filepath.Join(dir, "spending.lock"))
	if err != nil {
		return nil, err
	}
	l := &Ledger{path: filepath.Join(dir, "spending.json"), limits: limits, now: time.Now, lock: lock}
	if err := l.load(); err != nil {
		lock.Close()
		return nil, err
	}
	return l, nil
}

// load reads the file, or creates it the first time. The lock file has text in it
// once that has happened.
func (l *Ledger) load() error {
	info, err := l.lock.Stat()
	if err != nil {
		return err
	}
	usedBefore := info.Size() > 0

	saved, err := read(l.path)
	l.months = saved.Months
	if errors.Is(err, fs.ErrNotExist) {
		if usedBefore {
			return fmt.Errorf("%s is missing, restore it, or delete %s as well to start again from zero", l.path, l.lock.Name())
		}
		l.months = make(map[string]map[string]Amount)
		err = nil
	}
	if err != nil {
		return fmt.Errorf("read spending from %s: %w", l.path, err)
	}
	if saved.Months == nil || saved.Limits != l.limits {
		if err := l.save(); err != nil {
			return fmt.Errorf("save spending: %w", err)
		}
	}
	if !usedBefore {
		if _, err := l.lock.WriteString("Shows that spending.json exists.\n"); err != nil {
			return err
		}
	}
	return nil
}

// ForgetLimits records that Orca now runs without limits, so it can't spend
// anything. It does nothing if Orca never had a limit.
func ForgetLimits(dir string) error {
	if _, err := os.Stat(filepath.Join(dir, "spending.json")); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	l, err := Open(dir, Limits{}) // saves the limits
	if err != nil {
		return err
	}
	return l.Close()
}

// Close lets another Ledger use the file.
func (l *Ledger) Close() error {
	return l.lock.Close()
}

// Read returns what each app spent in a month in UTC, such as "2026-12", and the
// limits that Orca last started with. It reads the file that a Ledger keeps in
// dir, even while the Ledger is open. If Orca never had a limit, there is no file
// and everything is zero.
func Read(dir, month string) (apps map[string]Amount, limits Limits, err error) {
	path := filepath.Join(dir, "spending.json")
	r, err := read(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, Limits{}, nil
	}
	if err != nil {
		return nil, Limits{}, fmt.Errorf("read spending from %s: %w", path, err)
	}
	return r.Months[month], r.Limits, nil
}

// read returns the content of the file at path. A damaged file is an error,
// because starting again from zero would allow the full limit a second time.
func read(path string) (record, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return record{}, err
	}
	var r record
	if err := json.Unmarshal(data, &r); err != nil {
		return record{}, err
	}
	if r.Unit != unit {
		return record{}, fmt.Errorf("unit is %q, want %q", r.Unit, unit)
	}
	if r.Months == nil {
		return record{}, errors.New("it has no months")
	}
	for month, apps := range r.Months {
		if _, err := time.Parse(monthFormat, month); err != nil {
			return record{}, fmt.Errorf("%q is not a month", month)
		}
		if apps == nil {
			return record{}, fmt.Errorf("%s has no apps", month)
		}
		for app, amount := range apps {
			if amount < 0 {
				return record{}, fmt.Errorf("%q spent less than nothing in %s", app, month)
			}
		}
	}
	return r, nil
}

const monthFormat = "2006-01"

// Reserve sets aside the most that an app's request could cost, before it is
// sent. It returns a *LimitError if that could pass a limit. The money counts as
// spent until Settle corrects it, even if Orca stops in between.
func (l *Ledger) Reserve(app string, highest Amount) (*Reservation, error) {
	if highest < 0 {
		return nil, fmt.Errorf("cost of %s is less than nothing", highest)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	month := l.now().UTC().Format(monthFormat)
	var total Amount
	for _, amount := range l.months[month] {
		total += amount
	}
	// Comparing with what is left can't overflow, unlike adding to the total.
	if left := max(0, l.limits.PerApp-l.months[month][app]); highest > left {
		return nil, &LimitError{App: app, Highest: highest, Left: left, Limit: l.limits.PerApp}
	}
	if left := max(0, l.limits.Total-total); highest > left {
		return nil, &LimitError{Highest: highest, Left: left, Limit: l.limits.Total}
	}
	if err := l.add(month, app, highest); err != nil {
		return nil, err
	}
	return &Reservation{ledger: l, month: month, app: app, amount: highest}, nil
}

// add changes what an app spent and saves it. If saving fails, nothing changes.
// The caller must hold l.mu.
func (l *Ledger) add(month, app string, amount Amount) error {
	if l.months[month] == nil {
		l.months[month] = make(map[string]Amount)
	}
	l.months[month][app] += amount
	if err := l.save(); err != nil {
		l.months[month][app] -= amount
		return fmt.Errorf("save spending: %w", err)
	}
	return nil
}

// save replaces the file in one step, so that a crash can't leave half of it.
func (l *Ledger) save() error {
	data, err := json.MarshalIndent(record{Unit: unit, Limits: l.limits, Months: l.months}, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(l.path), "spending-*.tmp") // readable only by this user
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // does nothing once the file has been renamed
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil { // or a power cut could lose it
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), l.path); err != nil {
		return err
	}
	// The new name must survive a power cut too.
	dir, err := os.Open(filepath.Dir(l.path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// Reservation is money set aside for one request.
type Reservation struct {
	ledger  *Ledger
	month   string
	app     string
	amount  Amount
	settled bool // guarded by ledger.mu
}

// Amount returns the money that was set aside.
func (r *Reservation) Amount() Amount {
	return r.amount
}

// Settle replaces the money set aside with what the request really cost. Only
// the first call counts. If saving fails, the full amount stays spent.
func (r *Reservation) Settle(cost Amount) error {
	r.ledger.mu.Lock()
	defer r.ledger.mu.Unlock()
	if r.settled {
		return nil
	}
	r.settled = true
	if cost == r.amount {
		return nil
	}
	// The cost belongs to the month the request started in.
	return r.ledger.add(r.month, r.app, cost-r.amount)
}
