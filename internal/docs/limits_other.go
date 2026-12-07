//go:build !unix

package docs

// setLimits is a no-op where rlimits do not exist; the parent's wall-clock
// timeout and output bound still apply.
func setLimits(memBytes, cpuSeconds uint64) {}
