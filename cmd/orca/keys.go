package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"text/tabwriter"

	"github.com/ausosagie/orca/internal/keys"
)

var errNoConfigDir = errors.New("no home directory to keep settings in, choose a directory with -config_dir")

// manageKeys creates, lists or deletes app keys, and writes the result to out.
func manageKeys(args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("no keys command given, available: create, list, delete")
	}
	command := args[0]
	flags := flag.NewFlagSet("keys "+command, flag.ExitOnError)
	configDir := configDirFlag(flags)

	switch command {
	case "create":
		localOnly := flags.Bool("local_only", false, "never send this app's requests to cloud models")
		name, err := parseAppName(flags, args[1:])
		if err != nil {
			return err
		}
		store, err := openStore(*configDir)
		if err != nil {
			return err
		}
		key, err := store.Create(name, !*localOnly)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "Key for %s: %s\nSave it now, Orca can't show it again. Every app now needs a key.\n", name, key)
		return err
	case "list":
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() > 0 {
			return fmt.Errorf("unexpected argument %q", flags.Arg(0))
		}
		store, err := openStore(*configDir)
		if err != nil {
			return err
		}
		return listApps(out, store)
	case "delete":
		name, err := parseAppName(flags, args[1:])
		if err != nil {
			return err
		}
		store, err := openStore(*configDir)
		if err != nil {
			return err
		}
		if err := store.Delete(name); err != nil {
			return err
		}
		// Deleting the last key lets every app in again, which the list shows.
		return listApps(out, store)
	default:
		return fmt.Errorf("unknown keys command %q, available: create, list, delete", command)
	}
}

// parseAppName parses args, which must end with one app name. Flags after the
// name would otherwise be ignored, and a lost -local_only would expose an app's
// requests to the cloud.
func parseAppName(flags *flag.FlagSet, args []string) (string, error) {
	if err := flags.Parse(args); err != nil {
		return "", err
	}
	if flags.NArg() != 1 {
		return "", fmt.Errorf("want one app name after any flags, got %q", flags.Args())
	}
	return flags.Arg(0), nil
}

func listApps(out io.Writer, store *keys.Store) error {
	apps, err := store.Apps()
	if err != nil {
		return err
	}
	if len(apps) == 0 {
		_, err := fmt.Fprintln(out, "No app keys yet, so any app on this device can use Orca.")
		return err
	}
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	// tabwriter keeps the text until Flush, which reports any write error.
	fmt.Fprintln(table, "APP\tMODELS\tCREATED")
	for _, app := range apps {
		models := "local only"
		if app.AllowCloud {
			models = "local and cloud"
		}
		fmt.Fprintf(table, "%s\t%s\t%s\n", app.Name, models, app.Created.Local().Format("2006-01-02"))
	}
	return table.Flush()
}

// defaultConfigDir returns the directory for orca.yaml and the app keys, or "" if
// the system doesn't say where settings belong.
func defaultConfigDir() string {
	userDir := os.UserConfigDir
	if runtime.GOOS == "windows" {
		// Windows can copy the config directory to the user's other devices, and
		// each would then spend the full limit. This one stays on the device.
		userDir = os.UserCacheDir
	}
	base, err := userDir()
	if err != nil {
		return "" // openStore and checkConfigDir report this if no flag replaces it
	}
	return filepath.Join(base, "orca")
}

func settingsPath(configDir string) string { return filepath.Join(configDir, "orca.yaml") }

func usageDir(configDir string) string { return filepath.Join(configDir, "usage") }

func configDirFlag(flags *flag.FlagSet) *string {
	return flags.String("config_dir", defaultConfigDir(), "directory with orca.yaml, the app keys and usage records")
}

// checkConfigDir returns an error if dir is unknown, or if the user chose it and
// it doesn't exist. The server would otherwise run without the app keys.
func checkConfigDir(dir string) error {
	if dir == "" {
		return errNoConfigDir
	}
	if dir == defaultConfigDir() {
		return nil // it doesn't exist until there are settings or keys to put in it
	}
	if _, err := os.Stat(dir); err != nil {
		return fmt.Errorf("invalid -config_dir: %w", err)
	}
	return nil
}

func openStore(configDir string) (*keys.Store, error) {
	if configDir == "" {
		return nil, errNoConfigDir
	}
	return keys.NewStore(filepath.Join(configDir, "keys.json")), nil
}
