// Command orca makes local and cloud models available through one address.
//
// Usage:
//
//	orca serve [flags]
//	orca keys create|list|delete [flags] [app name]
//	orca status [flags]
//	orca explain [flags]
//
// Run "orca serve -help" for the flags.
package main

import (
	"errors"
	"fmt"
	"os"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "orca: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("no command given, try: orca serve")
	}
	switch args[0] {
	case "serve":
		return serve(args[1:])
	case "keys":
		return manageKeys(args[1:], os.Stdout)
	case "status":
		return status(args[1:], os.Stdout)
	case "explain":
		return explain(args[1:], os.Stdout)
	default:
		return fmt.Errorf("unknown command %q, available: serve, keys, status, explain", args[0])
	}
}
