// Command orca makes local and cloud models available through one address.
//
// Usage:
//
//	orca serve [flags]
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
	default:
		return fmt.Errorf("unknown command %q, try: orca serve", args[0])
	}
}
