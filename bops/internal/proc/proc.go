// Package proc stops a child process gently when its context ends.
package proc

import (
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"time"
)

// Stop makes cmd, made by exec.CommandContext, ask its process to stop with
// SIGTERM when the context ends, rather than exec's default SIGKILL, and kill
// it only if it is still running grace later. grace is also how long Wait
// waits for a child that inherited the output pipes before closing them.
//
// A signal the process can handle lets it clean up first: git, for one,
// removes the ref *.lock files it holds on SIGTERM, which a kill in the middle
// of a ref transaction leaves behind for every later fetch to trip over.
func Stop(cmd *exec.Cmd, grace time.Duration) {
	cmd.Cancel = func() error { return Terminate(cmd.Process) }
	cmd.WaitDelay = grace
}

// Terminate asks p to stop. Windows has no SIGTERM, so there it is killed.
func Terminate(p *os.Process) error {
	if runtime.GOOS == "windows" {
		return p.Kill()
	}
	return p.Signal(syscall.SIGTERM)
}
