// Package atomicfile replaces and reads whole files, so that a reader never sees
// half of one, even while another process writes it.
package atomicfile

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Write replaces the file at path in one step. Once it returns without an error,
// the new content survives a power cut. The directory must exist. On Unix, only
// the current user can read the file. On Windows, that depends on the directory,
// and Write can wait about a second for other processes to close the file.
func Write(path string, data []byte) error {
	name := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	// A file can only be renamed in one step within the same disk.
	f, err := os.CreateTemp(filepath.Dir(path), name+"-*.tmp")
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
	return retry(func() error { return replace(f.Name(), path) })
}

// Read returns the content of the file at path. If there is no file, the error
// matches fs.ErrNotExist. On Windows, Read can wait about a second for another
// process that is replacing the file.
func Read(path string) ([]byte, error) {
	var data []byte
	err := retry(func() (err error) {
		data, err = os.ReadFile(path)
		return err
	})
	return data, err
}

// retry calls f again for about a second while another process is using the file.
// That happens on Windows, where a file can't be replaced while it is being read.
func retry(f func() error) error {
	const longestWait = 512 * time.Millisecond
	for wait := time.Millisecond; ; wait *= 2 {
		err := f()
		if err == nil || !inUse(err) || wait > longestWait {
			return err
		}
		time.Sleep(wait)
	}
}
