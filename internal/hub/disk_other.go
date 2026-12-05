//go:build !linux && !darwin && !freebsd && !windows

package hub

// FreeBytes cannot tell free space on this platform.
func FreeBytes(path string) int64 { return -1 }
