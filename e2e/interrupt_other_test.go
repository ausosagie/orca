//go:build !windows

package e2e

import (
	"os"
	"os/exec"
)

// allowInterrupt prepares cmd for interrupt. Only Windows needs that.
func allowInterrupt(*exec.Cmd) {}

// interrupt does what Ctrl+C does.
func interrupt(p *os.Process) error { return p.Signal(os.Interrupt) }
