package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/ausosagie/orca/internal/api"
	"github.com/ausosagie/orca/internal/config"
	"github.com/ausosagie/orca/internal/spending"
	"github.com/ausosagie/orca/internal/usage"
)

const defaultPort = 4141

// status writes a report to out: whether Orca is running, what it spent, and
// where it sent requests.
func status(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("status", flag.ExitOnError)
	configDir := configDirFlag(flags)
	port := flags.Int("port", 0, "port that Orca listens on (default: the one in orca.yaml, or "+strconv.Itoa(defaultPort)+")")
	month := flags.String("month", time.Now().UTC().Format(usage.MonthFormat), "month to show, in UTC")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if err := checkConfigDir(*configDir); err != nil {
		return err
	}
	if *port == 0 {
		var err error
		if *port, err = configuredPort(*configDir); err != nil {
			return err
		}
	}

	records, unreadable, err := usage.Read(usageDir(*configDir), *month)
	if err != nil {
		return err
	}
	spent, limits, err := spending.Read(*configDir, *month)
	if err != nil {
		return err
	}

	var b strings.Builder
	if isRunning(*port) {
		fmt.Fprintf(&b, "Orca is running on port %d.\n", *port)
	} else {
		fmt.Fprintf(&b, "Orca isn't running on port %d.\n", *port)
	}
	writeSpending(&b, *month, spent, limits)
	writeUsage(&b, *month, records)
	if unreadable > 0 {
		fmt.Fprintf(&b, "\nLeft out %d damaged lines in %s.\n", unreadable, usageDir(*configDir))
	}
	_, err = io.WriteString(out, b.String())
	return err
}

// configuredPort returns the port in orca.yaml, or the default one.
func configuredPort(configDir string) (int, error) {
	settings, err := config.Read(settingsPath(configDir))
	if err != nil {
		return 0, err
	}
	value, ok := settings.Flags["port"]
	if !ok {
		return defaultPort, nil
	}
	port, err := strconv.ParseInt(value, 0, strconv.IntSize) // like the -port flag
	if err != nil {
		return 0, fmt.Errorf("%s has an invalid port: %w", settingsPath(configDir), errors.Unwrap(err))
	}
	return int(port), nil
}

// isRunning reports whether Orca, and not another program, answers on port.
func isRunning(port int) bool {
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, api.HealthPath))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(io.LimitReader(resp.Body, 100))
	return err == nil && string(reply) == api.HealthReply
}

// writeSpending writes what each app spent through Orca's own keys. Writing to b
// can't fail, here and below.
func writeSpending(b *strings.Builder, month string, spent map[string]spending.Amount, limits spending.Limits) {
	if len(spent) == 0 && limits.Total == 0 {
		fmt.Fprint(b, "\nOrca's own API keys have no spending limit, so they can't spend anything.\n")
		return
	}
	fmt.Fprintf(b, "\nPaid with Orca's own API keys in %s (UTC)\n\n", month)
	table := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "APP\tSPENT\tLIMIT")
	var total spending.Amount
	for _, app := range slices.Sorted(maps.Keys(spent)) {
		total += spent[app]
		fmt.Fprintf(table, "%s\t%s\t%s\n", printable(app), spent[app], limits.PerApp)
	}
	fmt.Fprintf(table, "All apps\t%s\t%s\n", total, limits.Total)
	table.Flush()
}

// route is a row in the table of requests.
type route struct {
	app, provider, model string
}

// totals adds up the requests that took one route.
type totals struct {
	requests, failed int
	unmeasured       int // successful requests without known tokens
	tokens           usage.Tokens
	seconds          float64 // of successful requests
}

func (t *totals) add(r usage.Record) {
	t.requests++
	if r.Status != http.StatusOK {
		t.failed++
		return
	}
	t.seconds += r.Seconds
	if r.Tokens == nil {
		t.unmeasured++
		return
	}
	t.tokens.Input += r.Tokens.Input
	t.tokens.Cached += r.Tokens.Cached
	t.tokens.Output += r.Tokens.Output
}

// writeUsage writes where requests went, with the busiest routes first.
func writeUsage(b *strings.Builder, month string, records []usage.Record) {
	if len(records) == 0 {
		fmt.Fprintf(b, "\nNo requests recorded in %s (UTC).\n", month)
		return
	}
	routes := make(map[route]*totals)
	var all, local, lmStudio totals
	for _, r := range records {
		key := route{app: r.App, provider: r.Provider, model: r.Model}
		if routes[key] == nil {
			routes[key] = new(totals)
		}
		routes[key].add(r)
		all.add(r)
		switch r.Provider {
		case "ollama":
			local.add(r)
		case "lmstudio": // which may run models on another device
			lmStudio.add(r)
		}
	}
	order := slices.SortedFunc(maps.Keys(routes), func(x, y route) int {
		return cmp.Or(
			cmp.Compare(routes[y].requests, routes[x].requests),
			cmp.Compare(x.app, y.app),
			cmp.Compare(x.provider, y.provider),
			cmp.Compare(x.model, y.model),
		)
	})

	fmt.Fprintf(b, "\nRequests in %s (UTC)\n\n", month)
	table := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "APP\tSENT TO\tMODEL\tREQUESTS\tFAILED\tTOKENS IN\tCACHED\tTOKENS OUT\tAVERAGE TIME")
	for _, key := range order {
		t := routes[key]
		in, cached, out, average := "-", "-", "-", "-"
		if succeeded := t.requests - t.failed; succeeded > 0 {
			average = fmt.Sprintf("%.1fs", t.seconds/float64(succeeded))
			if t.unmeasured < succeeded {
				in, cached, out = formatCount(t.tokens.Input), formatCount(t.tokens.Cached), formatCount(t.tokens.Output)
			}
		}
		app := cmp.Or(printable(key.app), "(no key)")
		fmt.Fprintf(table, "%s\t%s\t%s\t%d\t%d\t%s\t%s\t%s\t%s\n", app, printable(key.provider), printable(key.model), t.requests, t.failed, in, cached, out, average)
	}
	table.Flush()

	if answered := all.requests - all.failed; answered > 0 {
		answeredHere, byLMStudio := local.requests-local.failed, lmStudio.requests-lmStudio.failed
		b.WriteByte('\n')
		if answeredHere > 0 || byLMStudio == 0 {
			fmt.Fprintf(b, "Answered on this device: %d of %d requests (%d%%)\n", answeredHere, answered, 100*answeredHere/answered)
		}
		if byLMStudio > 0 {
			fmt.Fprintf(b, "Answered by LM Studio, on this device or one linked to it: %d of %d requests (%d%%)\n", byLMStudio, answered, 100*byLMStudio/answered)
		}
	}
	if all.unmeasured > 0 {
		fmt.Fprintf(b, "Tokens leave out %d requests whose reply was cut off or didn't report them.\n", all.unmeasured)
	}
}

// formatCount shortens large numbers, as in 12.3K.
func formatCount(n int64) string {
	switch {
	case n < 10_000:
		return strconv.FormatInt(n, 10)
	case n < 999_950: // which would round to 1000.0K
		return fmt.Sprintf("%.1fK", float64(n)/1e3)
	default:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	}
}

// printable replaces characters that could change what the terminal shows. Apps
// choose the model names that they send.
func printable(name string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, name)
}
