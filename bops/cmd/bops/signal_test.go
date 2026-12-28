package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	bops "github.com/extremenelson/beads-ops/bops"
	"github.com/extremenelson/beads-ops/bops/internal/manifest"
)

// asMainEnv makes the test binary run as bops (main) rather than as tests,
// so a test can signal a real bops process without building one.
const asMainEnv = "BOPS_TEST_AS_MAIN"

// helperMain is main, or with BOPS_TEST_HOLD=1 a process that only waits
// on interruptible's context and reports, for the second-signal test.
func helperMain() {
	if os.Getenv("BOPS_TEST_HOLD") != "1" {
		main()
	}
	ctx, _ := interruptible(os.Stderr)
	os.Stdout.WriteString("ready\n")
	<-ctx.Done()
	os.Stdout.WriteString("cancelled\n")
	time.Sleep(30 * time.Second)
	os.Exit(0)
}

func skipNoSignals(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM is POSIX; on Windows a stopped process is killed")
	}
}

// sigGit runs git in dir with no user or system config.
func sigGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir, c.Env = dir, append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func refLockFiles(t *testing.T, gitDir string) []string {
	t.Helper()
	var locks []string
	err := filepath.WalkDir(gitDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(p, ".lock") {
			locks = append(locks, strings.TrimPrefix(p, gitDir+string(filepath.Separator)))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return locks
}

func waitFor(t *testing.T, path, what string) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
	}
}

// A bops sent SIGTERM in the middle of a claim-ref fetch passes the signal
// on to git, which removes its ref locks, and exits only after git has. A
// bops that died at once would leave git running orphaned, holding
// refs/bops/seen/*.lock until it finished, and every later fetch failing.
// A reference-transaction hook holds the fetch at "prepared", where git holds
// the locks. Everything runs in a scratch clone of a scratch bare remote.
func TestSIGTERMMidFetchLeavesNoRefLock(t *testing.T) { midFetchSignal(t, syscall.SIGTERM) }

// A closed terminal's SIGHUP does the same (bops-9xny).
func TestSIGHUPMidFetchLeavesNoRefLock(t *testing.T) { midFetchSignal(t, syscall.SIGHUP) }

func midFetchSignal(t *testing.T, sig syscall.Signal) {
	t.Helper()
	skipNoSignals(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	root := t.TempDir()
	bare, dir := filepath.Join(root, "origin.git"), filepath.Join(root, "a")
	sigGit(t, root, "init", "-q", "--bare", bare)
	sigGit(t, root, "clone", "-q", bare, dir)
	sigGit(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	sigGit(t, dir, "push", "-q", "origin", "HEAD:refs/heads/main", "HEAD:refs/bops/claims/x-1")

	hooks := filepath.Join(root, "hooks")
	if err := os.Mkdir(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	mark, pidFile := filepath.Join(hooks, "prepared"), filepath.Join(hooks, "pid")
	// The paths reach the hook through bops's and git's inherited
	// environment, not its text, so a temp directory holding ' or $ cannot
	// break the hook.
	t.Setenv("BOPS_TEST_HOOK_PID", pidFile)
	t.Setenv("BOPS_TEST_HOOK_MARK", mark)
	hook := "#!/bin/sh\n[ \"$1\" = prepared ] || exit 0\ngrep -q refs/bops/seen/ || exit 0\n" +
		"exec >/dev/null 2>&1 </dev/null\necho $$ > \"$BOPS_TEST_HOOK_PID\"\n: > \"$BOPS_TEST_HOOK_MARK\"\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(hooks, "reference-transaction"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { killPidFile(pidFile) }) // the hook outlives git; end its sleep
	sigGit(t, dir, "config", "core.hooksPath", hooks)

	cmd := exec.Command(os.Args[0], "stale", "--json")
	var stdout strings.Builder
	cmd.Dir, cmd.Stdout = dir, &stdout
	cmd.Env = append(os.Environ(), asMainEnv+"=1", "BOPS_TEST_HOLD=",
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "XDG_STATE_HOME="+filepath.Join(root, "state"),
		"BOPS_RUN=", "BEADS_DIR=", "BEADS_DB=")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	waitFor(t, mark, "the fetch never reached its ref transaction")
	gitDir := filepath.Join(dir, ".git")
	if held := refLockFiles(t, gitDir); len(held) == 0 {
		t.Fatal("no ref lock held at prepared; the test would prove nothing")
	}
	if err := cmd.Process.Signal(sig); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != exitCantRun {
			t.Errorf("exit = %v; want exit %d, the command reporting what stopped it, not a death by signal", err, exitCantRun)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("bops did not exit after %v", sig)
	}
	if left := refLockFiles(t, gitDir); len(left) != 0 {
		t.Fatalf("bops stopped mid-fetch and left ref locks behind: %v", left)
	}
	if !strings.Contains(stdout.String(), interruptWarning) {
		t.Errorf("the document does not say a signal stopped it:\n%s", stdout.String())
	}
	sigGit(t, dir, "config", "--unset", "core.hooksPath")
	sigGit(t, dir, "fetch", "--no-tags", "--prune", "origin", "+refs/bops/claims/*:refs/bops/seen/*")
}

// The first signal only asks bops to stop; a second ends it at once, with
// the signal's default action.
func TestSecondSignalEndsBopsAtOnce(t *testing.T) {
	skipNoSignals(t)
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), asMainEnv+"=1", "BOPS_TEST_HOLD=1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	lines := bufio.NewScanner(out)
	expect := func(want string) {
		t.Helper()
		if !lines.Scan() || lines.Text() != want {
			t.Fatalf("helper said %q (%v); want %q", lines.Text(), lines.Err(), want)
		}
	}
	expect("ready")
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	expect("cancelled") // the first signal cancelled the context and did not end it
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	// The signal goroutine restores the default action just after the
	// cancel; a signal sent before it does is taken as the first one again,
	// so keep sending until one ends the process.
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(10 * time.Second)
	for {
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Fatal(err)
		}
		select {
		case err := <-exited:
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Fatalf("exit = %v; want death by SIGTERM", err)
			}
			if ws, ok := ee.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
				t.Fatalf("exit = %v; want death by SIGTERM", err)
			}
			return
		case <-deadline:
			t.Fatal("a second SIGTERM did not end the process")
		case <-tick.C:
		}
	}
}

func killPidFile(path string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
		}
	}
}

// The interrupt warning reaches the text output too, not only --json.
func TestInterruptWarningInTextOutput(t *testing.T) {
	defer func(f func() bool) { interrupted = f }(interrupted)
	interrupted = func() bool { return true }
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := os.CreateTemp(t.TempDir(), "out")
	errf, _ := os.CreateTemp(t.TempDir(), "err")
	emit(m, "stale", false, nil, errors.New("context canceled"), out, errf)
	b, _ := os.ReadFile(errf.Name())
	if !strings.Contains(string(b), interruptWarning) {
		t.Errorf("stderr = %q; want the interrupt warning", b)
	}
}

// serve-mcp asked to stop while it waits for a request ends quietly, with
// no error, though its input never closes.
func TestServeMCPEndsQuietlyOnSignal(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	defer w.Close()
	ctx, cancel := context.WithCancel(t.Context())
	out, _ := os.CreateTemp(t.TempDir(), "out")
	errf, _ := os.CreateTemp(t.TempDir(), "err")
	done := make(chan int, 1)
	go func() { done <- cmdServeMCP(ctx, m, nil, r, out, errf) }()
	cancel()
	select {
	case code := <-done:
		b, _ := os.ReadFile(errf.Name())
		if code != exitVerdict || len(b) != 0 {
			t.Errorf("exit %d, stderr %q; want exit %d and nothing on stderr", code, b, exitVerdict)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve-mcp kept waiting for input after it was asked to stop")
	}
}

// A command reading text from a pipe that never closes (note, release
// --file -) stops reading when a signal asks it to stop.
func TestStdinReadEndsOnSignal(t *testing.T) {
	r, w := io.Pipe()
	defer w.Close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { _, err := io.ReadAll(untilDone{ctx, r}); done <- err }()
	if _, err := w.Write([]byte("part")); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("read = %v; want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the read kept waiting after the signal")
	}
}

// holdHelper starts a process that waits on interruptible's context, by way of
// argv when it is not empty (nohup, say), and returns it once it is ready.
func holdHelper(t *testing.T, argv ...string) (cmd *exec.Cmd, expect func(string)) {
	t.Helper()
	skipNoSignals(t)
	argv = append(argv, os.Args[0])
	cmd = exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(os.Environ(), asMainEnv+"=1", "BOPS_TEST_HOLD=1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	lines := bufio.NewScanner(out)
	expect = func(want string) {
		t.Helper()
		if !lines.Scan() || lines.Text() != want {
			t.Fatalf("helper said %q (%v); want %q", lines.Text(), lines.Err(), want)
		}
	}
	expect("ready")
	return cmd, expect
}

// Closing the terminal (SIGHUP) stops bops as SIGTERM does, and a repeat, from
// the kernel and the shell both, does not end it before its children have
// stopped. A SIGTERM after it still does (bops-9xny).
func TestSIGHUPStopsBopsGently(t *testing.T) {
	cmd, expect := holdHelper(t)
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	expect("cancelled")
	for range 5 { // over the moment the other signals' default action returns
		if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
			t.Fatalf("a repeated SIGHUP ended bops: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("bops was gone before SIGTERM: %v", err)
	}
	var ee *exec.ExitError
	if err := cmd.Wait(); !errors.As(err, &ee) {
		t.Fatalf("exit = %v; want death by SIGTERM", err)
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Errorf("exit = %v; want death by SIGTERM", ee)
	}
}

// Under nohup, which starts bops with SIGHUP ignored, it stays ignored.
func TestSIGHUPStaysIgnoredUnderNohup(t *testing.T) {
	skipNoSignals(t)
	nohup, err := exec.LookPath("nohup")
	if err != nil {
		t.Skip("no nohup")
	}
	cmd, expect := holdHelper(t, nohup)
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	// "cancelled" may come only now. The helper prints it for either signal, so
	// the SIGTERM after it tells them apart: the first one only cancels.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	expect("cancelled")
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err := <-exited:
		t.Errorf("SIGTERM was taken as the second signal, so SIGHUP was not ignored: %v", err)
	case <-time.After(500 * time.Millisecond):
		_ = cmd.Process.Kill()
		<-exited
	}
}
