//go:build unix

package docs

import "syscall"

// setLimits caps the child's address space and CPU seconds. Zero leaves a
// limit unchanged.
func setLimits(memBytes, cpuSeconds uint64) {
	if memBytes > 0 {
		_ = syscall.Setrlimit(syscall.RLIMIT_AS, &syscall.Rlimit{Cur: memBytes, Max: memBytes})
	}
	if cpuSeconds > 0 {
		_ = syscall.Setrlimit(syscall.RLIMIT_CPU, &syscall.Rlimit{Cur: cpuSeconds, Max: cpuSeconds})
	}
}
