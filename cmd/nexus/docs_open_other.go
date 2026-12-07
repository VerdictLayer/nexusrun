//go:build !unix

package main

import "os"

// openNoFollow opens path read-only. The caller's Lstat and SameFile checks
// refuse a symlink here.
func openNoFollow(path string) (*os.File, error) { return os.Open(path) }
