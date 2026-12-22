//go:build !unix && !windows

package spending

import (
	"errors"
	"os"
)

// lockFile always fails here. Without a lock, two servers could each spend the
// full limit.
func lockFile(string) (*os.File, error) {
	return nil, errors.New("spending limits are not available on this system yet")
}
