//go:build !unix

package docs

import (
	"errors"
	"os"
	"path/filepath"
)

// lockDir takes the collection's change lock with an exclusive lock file, on
// systems where this package does not use file locking.
func lockDir(dir string) (func(), error) {
	if _, err := os.Stat(dir); err != nil {
		return nil, err
	}
	p := filepath.Join(dir, "lock.pid")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, errors.New("another change to this collection is in progress (or " + p + " was left by one that stopped; delete it)")
	}
	f.Close()
	return func() { _ = os.Remove(p) }, nil
}
