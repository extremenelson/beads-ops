// Package proc stops a child process gently when its context ends.
package proc

import (
	"os/exec"
	"time"
)

// Stop makes cmd, made by exec.CommandContext, ask its process to stop with
// SIGTERM when the context ends, rather than exec's default SIGKILL, and kill
// it only if it is still running grace later. grace is also how long Wait
// waits for a child that inherited the output pipes before closing them.
//
// Where there are POSIX process groups, Stop starts cmd in a group of its own
// (see OwnGroup) and sends both the SIGTERM and the later SIGKILL to the whole
// group, so the command's own children (ssh under git, helpers under gh) are
// stopped with it, not left running as orphans. The group is signalled by its
// leader's pid, which the kernel does not reuse while a member lives. The
// SIGKILL timer is not disarmed when the command exits sooner, so if every
// member is gone the kill grace later goes to a pid that is free again; that
// needs the whole pid space to wrap inside the grace, which is unlikely but,
// unlike exec's own kill of a reaped child, not guarded. A command's children
// that start their own group (a nested bops, a daemon) are not signalled, and
// a daemon that does not (one started without setsid) is stopped with the
// command. A nested bops killed at the end of its grace leaves its own
// children running. So do SIGQUIT and SIGKILL to bops itself. These limits
// are accepted (bops-9xny).
//
// The group is also in the background of the caller's terminal, so a child
// that reads or prompts there is stopped by SIGTTIN or SIGTTOU, silently,
// until the context ends: a command that could prompt must be told not to
// (lock.Exec and bdx.Exec do).
//
// Call Stop before cmd starts.
//
// A signal the process can handle lets it clean up first: git, for one,
// removes the ref *.lock files it holds on SIGTERM, which a kill in the middle
// of a ref transaction leaves behind for every later fetch to trip over.
func Stop(cmd *exec.Cmd, grace time.Duration) {
	OwnGroup(cmd)
	cmd.Cancel = func() error { return terminate(cmd, grace) }
	cmd.WaitDelay = grace
}
