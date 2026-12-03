//go:build unix

package main

import "syscall"

// execLauncher replaces this process with the bundle launcher, so signals
// and the exit status belong to the app.
func execLauncher(path string, args []string) error {
	return syscall.Exec(path, append([]string{path}, args...), launcherEnv())
}
