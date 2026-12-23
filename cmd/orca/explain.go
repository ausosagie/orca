package main

import (
	"cmp"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ausosagie/orca/internal/usage"
)

// explain writes a report to out: how Orca chose models for the latest requests.
func explain(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("explain", flag.ExitOnError)
	configDir := configDirFlag(flags)
	count := flags.Int("n", 5, "how many requests to show")
	app := flags.String("app", "", "show only requests from the app with this name (default: all apps)")
	month := flags.String("month", time.Now().UTC().Format(usage.MonthFormat), "month to show, in UTC")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if *count < 1 {
		return fmt.Errorf("invalid -n: want at least 1, got %d", *count)
	}
	if err := checkConfigDir(*configDir); err != nil {
		return err
	}
	choices, unreadable, err := usage.ReadChoices(usageDir(*configDir), *month)
	if err != nil {
		return err
	}
	if *app != "" {
		choices = slices.DeleteFunc(choices, func(c usage.Choice) bool { return c.App != *app })
	}

	// Orca saves a choice once the reply has ended, which can be in another order.
	slices.SortStableFunc(choices, func(x, y usage.Choice) int { return x.Time.Compare(y.Time) })

	var b strings.Builder
	if len(choices) == 0 {
		fmt.Fprintf(&b, "Orca chose no models in %s (UTC).\n", *month)
	}
	for i, c := range choices[max(0, len(choices)-*count):] {
		if i > 0 {
			fmt.Fprintln(&b)
		}
		writeChoice(&b, c)
	}
	if unreadable > 0 {
		fmt.Fprintf(&b, "\nLeft out %d damaged lines in %s.\n", unreadable, usageDir(*configDir))
	}
	_, err = io.WriteString(out, b.String())
	return err
}

// writeChoice writes one choice, with a line for each model. Writing to b can't fail.
func writeChoice(b *strings.Builder, c usage.Choice) {
	fmt.Fprintf(b, "%s  %s asked for %s, about %s tokens\n", c.Time.Local().Format("2006-01-02 15:04:05"), cmp.Or(printable(c.App), "An app without a key"), printable(c.Requested), formatCount(int64(c.Tokens)))
	fmt.Fprintf(b, "Tier %s or better, strategy %s: %s\n", printable(c.Tier), printable(c.Strategy), printable(c.Reason))
	table := tabwriter.NewWriter(b, 0, 0, 2, ' ', 0)
	for _, m := range c.Models {
		mark := " "
		if m.Answered {
			mark = "*"
		}
		fmt.Fprintf(table, "%s %s\t%s\t%s\t%s\n", mark, printable(m.Model), printable(m.Provider), printable(m.Tier), printable(m.Result))
	}
	table.Flush()
}
