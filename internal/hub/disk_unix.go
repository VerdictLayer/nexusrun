//go:build linux || darwin || freebsd

package hub

import "syscall"

// FreeBytes reports the space available to this user on the file system
// holding path, or -1 when it cannot be told.
func FreeBytes(path string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return -1
	}
	return int64(st.Bavail) * int64(st.Bsize)
}
