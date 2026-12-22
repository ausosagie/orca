package spending

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

var lockFileEx = syscall.NewLazyDLL("kernel32.dll").NewProc("LockFileEx")

// lockFile locks the file at path until the result is closed. The system also
// unlocks it when the program ends, even after a crash.
func lockFile(path string) (*os.File, error) {
	const (
		failImmediately = 0x1
		exclusive       = 0x2
		lockViolation   = syscall.Errno(33) // another program has the lock
	)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	// The lock covers one byte from the start, whether or not the file has one.
	ok, _, err := lockFileEx.Call(f.Fd(), failImmediately|exclusive, 0, 1, 0, uintptr(unsafe.Pointer(new(syscall.Overlapped))))
	if ok == 0 {
		f.Close()
		if errors.Is(err, lockViolation) {
			err = errors.New("another Orca is using it")
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return f, nil
}
