//go:build !unix

package docs

import "os/exec"

// ownGroup is a no-op where process groups are not available; cancellation
// kills the direct child only.
func ownGroup(cmd *exec.Cmd) {}
