//go:build !unix

package proc

import "os/exec"

// OwnGroup does nothing where there are no POSIX process groups.
func OwnGroup(cmd *exec.Cmd) {}
