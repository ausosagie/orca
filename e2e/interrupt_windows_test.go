package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

var generateConsoleCtrlEvent = syscall.NewLazyDLL("kernel32.dll").NewProc("GenerateConsoleCtrlEvent")

// allowInterrupt prepares cmd for interrupt. In a process group of its own, orca
// can be interrupted without the test.
func allowInterrupt(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

// interrupt sends Ctrl+Break, because Windows can't send Ctrl+C to one process
// group. Go programs get the same signal for both.
func interrupt(p *os.Process) error {
	if ok, _, err := generateConsoleCtrlEvent.Call(syscall.CTRL_BREAK_EVENT, uintptr(p.Pid)); ok == 0 {
		return fmt.Errorf("send Ctrl+Break: %w", err)
	}
	return nil
}
