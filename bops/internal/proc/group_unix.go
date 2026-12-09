//go:build unix

package proc

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// OwnGroup starts cmd in a process group of its own, so a signal sent to the
// caller's group (Ctrl-C at a terminal, a supervisor's group kill) does not
// reach it as well: only the caller signals it, through Stop. A child that
// counts signals (bops stops gently on the first and dies on the second)
// would otherwise take the caller's SIGTERM as its second.
func OwnGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// terminate sends SIGTERM to cmd's whole process group, then SIGKILL to it
// grace later. The group's id is the leader's pid, because Stop started cmd
// with Setpgid.
func terminate(cmd *exec.Cmd, grace time.Duration) error {
	pgid := cmd.Process.Pid
	if err := syscall.Kill(-pgid, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		// The group could not be signalled (EPERM after a setuid exec, say):
		// fall back to the leader alone, as before groups.
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	time.AfterFunc(grace, func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
	return nil
}
