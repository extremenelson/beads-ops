//go:build !unix

package proc

import (
	"os/exec"
	"time"
)

// OwnGroup does nothing where there are no POSIX process groups.
func OwnGroup(cmd *exec.Cmd) {}

// terminate kills the process: Windows has no SIGTERM, and exec's own kill
// after the grace then has nothing left to do.
func terminate(cmd *exec.Cmd, _ time.Duration) error { return cmd.Process.Kill() }
