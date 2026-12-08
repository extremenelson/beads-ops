//go:build unix

package proc

import (
	"os/exec"
	"syscall"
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
