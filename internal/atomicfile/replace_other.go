//go:build !windows

package atomicfile

import (
	"os"
	"path/filepath"
)

// replace renames a file over another one, and waits until the new name is on the
// disk.
func replace(from, to string) error {
	dir, err := os.Open(filepath.Dir(to)) // first, so that failing changes nothing
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := os.Rename(from, to); err != nil {
		return err
	}
	return dir.Sync()
}

// inUse is always false, because only Windows refuses to replace an open file.
func inUse(error) bool { return false }
