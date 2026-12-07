//go:build unix

package main

import (
	"os"
	"syscall"
)

// openNoFollow opens path read-only and refuses a final symlink.
func openNoFollow(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
}
