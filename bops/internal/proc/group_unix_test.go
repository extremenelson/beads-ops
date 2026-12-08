//go:build unix

package proc

import (
	"os/exec"
	"syscall"
	"testing"
)

func TestOwnGroupStartsANewProcessGroup(t *testing.T) {
	cmd := exec.Command("sleep", "5")
	OwnGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	pgid, err := syscall.Getpgid(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if pgid != cmd.Process.Pid || pgid == syscall.Getpgrp() {
		t.Errorf("child pgid %d, its pid %d, ours %d; want a group of its own", pgid, cmd.Process.Pid, syscall.Getpgrp())
	}
}
