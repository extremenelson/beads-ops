package proc

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func posix(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM is POSIX; Windows kills the process")
	}
}

// A cancelled command is sent SIGTERM, which it can handle, before any kill.
func TestStopSendsSIGTERMFirst(t *testing.T) {
	posix(t)
	mark := filepath.Join(t.TempDir(), "term")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", `trap 'echo term > "`+mark+`"; exit 143' TERM
while :; do sleep 0.05; done`)
	Stop(cmd, 5*time.Second)
	if err := cmd.Run(); err == nil {
		t.Fatal("a cancelled command must fail")
	}
	if b, err := os.ReadFile(mark); err != nil || string(b) != "term\n" {
		t.Errorf("the command did not see SIGTERM: %q, %v", b, err)
	}
}

// A command that ignores SIGTERM is killed, but only once the grace is over.
func TestStopKillsOnlyAfterTheGrace(t *testing.T) {
	posix(t)
	const grace = 400 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", `trap '' TERM
while :; do sleep 0.05; done`)
	Stop(cmd, grace)
	start := time.Now()
	if err := cmd.Run(); err == nil {
		t.Fatal("a killed command must fail")
	}
	took := time.Since(start)
	if took < grace {
		t.Errorf("took %v; killed before the %v grace", took, grace)
	}
	if took > 3*time.Second {
		t.Errorf("took %v; want the kill soon after the %v grace", took, grace)
	}
}
