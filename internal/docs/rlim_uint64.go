//go:build unix && !freebsd && !dragonfly

package docs

// rlim converts a limit to this system's Rlimit field type.
func rlim(v uint64) uint64 { return v }
