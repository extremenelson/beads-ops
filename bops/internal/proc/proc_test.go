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

// awaitReady waits for the file ready to exist, which the script creates
// once its trap is set, then calls cancel and returns when it cancelled and
// what done yields. Cancelling on a timer from the start instead races the
// trap: on a loaded machine sh may not have set it yet, and SIGTERM then
// kills sh outright.
func awaitReady(t *testing.T, ready string, cancel context.CancelFunc, done <-chan error) (time.Time, error) {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	wait := 30 * time.Second
	if d, ok := t.Deadline(); ok {
		wait = min(wait, time.Until(d)/2)
	}
	timeout := time.After(wait)
	for {
		select {
		case err := <-done:
			t.Fatalf("the command exited before it was ready: %v", err)
		case <-timeout:
			cancel()
			<-done
			t.Fatal("the command never became ready")
		case <-tick.C:
		}
		if _, err := os.Stat(ready); err == nil {
			break
		}
	}
	cancel()
	cancelled := time.Now()
	return cancelled, <-done
}

// runReady runs cmd, which creates the file ready once its trap is set, and
// cancels it through cancel once ready exists.
func runReady(t *testing.T, cmd *exec.Cmd, ready string, cancel context.CancelFunc) (time.Time, error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Run() }()
	return awaitReady(t, ready, cancel, done)
}

// A cancelled command is sent SIGTERM, which it can handle, before any kill.
// The paths reach the script through its environment, not its text, so a
// temp path holding a quote or $ cannot break it.
func TestStopSendsSIGTERMFirst(t *testing.T) {
	posix(t)
	dir := t.TempDir()
	mark, ready := filepath.Join(dir, "term"), filepath.Join(dir, "ready")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", `trap 'echo term > "$PROC_TEST_MARK"; exit 143' TERM
: > "$PROC_TEST_READY"
while :; do sleep 0.05; done`)
	cmd.Env = append(os.Environ(), "PROC_TEST_MARK="+mark, "PROC_TEST_READY="+ready)
	Stop(cmd, 5*time.Second)
	if _, err := runReady(t, cmd, ready, cancel); err == nil {
		t.Fatal("a cancelled command must fail")
	}
	if b, err := os.ReadFile(mark); err != nil || string(b) != "term\n" {
		t.Errorf("the command did not see SIGTERM: %q, %v", b, err)
	}
}

// A command that ignores SIGTERM is killed, but only once the grace is over.
// It cancels once the script has set its trap, for the reason awaitReady
// gives: a SIGTERM before the trap kills sh at once, inside the grace.
func TestStopKillsOnlyAfterTheGrace(t *testing.T) {
	posix(t)
	const grace = 400 * time.Millisecond
	ready := filepath.Join(t.TempDir(), "ready")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", `trap '' TERM
: > "$PROC_TEST_READY"
while :; do sleep 0.05; done`)
	cmd.Env = append(os.Environ(), "PROC_TEST_READY="+ready)
	Stop(cmd, grace)
	start, err := runReady(t, cmd, ready, cancel)
	if err == nil {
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
