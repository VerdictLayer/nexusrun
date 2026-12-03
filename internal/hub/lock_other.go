//go:build !unix && !windows

package hub

import (
	"errors"
	"os"
	"path/filepath"
)

// lock serializes installs, updates and removals with an exclusive lock
// file, on systems without file locking.
func lock(root string) (func(), error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	p := filepath.Join(root, "lock.pid")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, errors.New("another Hub install, update or removal is in progress (or " + p + " was left by one that stopped; delete it)")
	}
	f.Close()
	return func() { _ = os.Remove(p) }, nil
}
