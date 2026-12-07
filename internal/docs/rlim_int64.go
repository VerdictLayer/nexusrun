//go:build freebsd || dragonfly

package docs

import "math"

// rlim converts a limit to this system's Rlimit field type, which is signed
// here.
func rlim(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}
