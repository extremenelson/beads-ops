//go:build unix

package proc

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// awaitFile polls for path to hold text, up to d, and returns what it read.
func awaitFile(path string, d time.Duration) string {
	deadline := time.Now().Add(d)
	for {
		b, err := os.ReadFile(path)
		if err == nil && len(b) > 0 {
			return string(b)
		}
		if time.Now().After(deadline) {
			return ""
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A cancelled command's own children get SIGTERM too, not only the command.
// The script starts a grandchild that traps TERM and creates ready once the
// trap is set; the command itself just waits on it. The grandchild stops when
// the stop file appears, so a failing run leaves no orphan behind.
func TestStopSignalsTheWholeProcessGroup(t *testing.T) {
	dir := t.TempDir()
	mark, ready, stop := filepath.Join(dir, "term"), filepath.Join(dir, "ready"), filepath.Join(dir, "stop")
	t.Cleanup(func() { _ = os.WriteFile(stop, []byte("x"), 0o600) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", `sh -c 'trap "echo term > \"\$PROC_TEST_MARK\"; exit 0" TERM
: > "$PROC_TEST_READY"
while [ ! -e "$PROC_TEST_STOP" ]; do sleep 0.05; done' &
wait`)
	cmd.Env = append(os.Environ(), "PROC_TEST_MARK="+mark, "PROC_TEST_READY="+ready, "PROC_TEST_STOP="+stop)
	Stop(cmd, 5*time.Second)
	if _, err := runReady(t, cmd, ready, cancel); err == nil {
		t.Fatal("a cancelled command must fail")
	}
	if got := awaitFile(mark, 5*time.Second); got != "term\n" {
		t.Errorf("the grandchild did not see SIGTERM: %q", got)
	}
}

// A grandchild that ignores SIGTERM is killed with the command once the grace
// is over, and not before.
func TestStopKillsTheWholeProcessGroupAfterTheGrace(t *testing.T) {
	const grace = 400 * time.Millisecond
	dir := t.TempDir()
	pidFile, ready := filepath.Join(dir, "pid"), filepath.Join(dir, "ready")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", `trap '' TERM
sh -c 'trap "" TERM
echo $$ > "$PROC_TEST_PID"
: > "$PROC_TEST_READY"
while :; do sleep 0.05; done' &
wait`)
	cmd.Env = append(os.Environ(), "PROC_TEST_PID="+pidFile, "PROC_TEST_READY="+ready)
	Stop(cmd, grace)
	start, err := runReady(t, cmd, ready, cancel)
	if err == nil {
		t.Fatal("a killed command must fail")
	}
	pid, perr := strconv.Atoi(strings.TrimSpace(awaitFile(pidFile, time.Second)))
	if perr != nil {
		t.Fatalf("no grandchild pid: %v", perr)
	}
	gone := false
	for time.Since(start) < 5*time.Second {
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			gone = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !gone {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("grandchild %d survived the kill", pid)
	}
	// start is stamped after cancel returned, a hair after the timer began.
	if took := time.Since(start); took < grace-50*time.Millisecond {
		t.Errorf("took %v; killed before the %v grace", took, grace)
	}
}

// Signalling a command that has already exited and been reaped reports it
// done, not an error, so exec does not surface a spurious failure.
func TestTerminateOfAReapedCommandIsProcessDone(t *testing.T) {
	cmd := exec.Command("true")
	OwnGroup(cmd)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if err := terminate(cmd, time.Second); !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("terminate of a reaped command = %v; want os.ErrProcessDone", err)
	}
}
