package lock

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// refLocks lists the *.lock files under a git dir.
func refLocks(t *testing.T, gitDir string) []string {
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

// A fetch cut off by its context in the middle of its ref transaction is
// asked to stop with SIGTERM, which git handles by removing its ref locks; a
// kill would leave refs/bops/seen/*.lock behind and fail every later fetch.
// A reference-transaction hook holds the fetch at "prepared", where git holds
// the locks, so the cancel lands there every time.
func TestCancelledFetchLeavesNoRefLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM is POSIX; on Windows git is killed as before")
	}
	r := bare(t)
	a, b := client(t, r, "A"), client(t, r, "B")
	acquire(t, a, "x-1")

	hooks := t.TempDir()
	mark, pidFile := filepath.Join(hooks, "prepared"), filepath.Join(hooks, "pid")
	// The paths reach the hook through git's inherited environment, not its
	// text, so a temp directory holding ' or $ cannot break the hook.
	t.Setenv("BOPS_TEST_HOOK_PID", pidFile)
	t.Setenv("BOPS_TEST_HOOK_MARK", mark)
	hook := "#!/bin/sh\n[ \"$1\" = prepared ] || exit 0\ncat >/dev/null\n" +
		"exec >/dev/null 2>&1 </dev/null\necho $$ > \"$BOPS_TEST_HOOK_PID\"\n: > \"$BOPS_TEST_HOOK_MARK\"\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(hooks, "reference-transaction"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { // the hook outlives git; end its sleep
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				if p, err := os.FindProcess(pid); err == nil {
					_ = p.Kill()
				}
			}
		}
	})
	sh(t, b.dir, "config", "core.hooksPath", hooks)

	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- b.lock.Fetch(cctx) }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(mark); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the fetch never reached its ref transaction")
		}
	}
	gitDir := filepath.Join(b.dir, ".git")
	if held := refLocks(t, gitDir); len(held) == 0 {
		t.Fatal("no ref lock held at prepared; the test would prove nothing")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a cancelled fetch must fail")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the cancelled fetch did not return")
	}
	if left := refLocks(t, gitDir); len(left) != 0 {
		t.Fatalf("a cancelled fetch left ref locks behind: %v", left)
	}
	sh(t, b.dir, "config", "--unset", "core.hooksPath")
	if err := b.lock.Fetch(ctx); err != nil {
		t.Fatalf("the next fetch: %v", err)
	}
	if seen, err := b.lock.Seen(ctx); err != nil || len(seen) != 1 {
		t.Fatalf("seen after the next fetch = %+v, %v", seen, err)
	}
}
