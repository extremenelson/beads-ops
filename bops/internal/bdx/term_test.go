package bdx

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// script writes an executable stand-in for bd.
func script(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM is POSIX; Windows kills bd as before")
	}
	p := filepath.Join(t.TempDir(), "bd")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// runReady runs bd in the background and cancels its context once the script
// has created ready, which it does after setting its trap. Timing the cancel
// from bd's start instead is flaky on macOS: the first exec of a newly
// written executable can stall for seconds before the shell runs, and a
// SIGTERM in that window kills the shell before it reads its trap.
func runReady(t *testing.T, bd, ready string) (time.Time, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := (Exec{Bin: bd}).Run(ctx, "dolt", "pull")
		done <- err
	}()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	wait := 30 * time.Second
	if d, ok := t.Deadline(); ok && time.Until(d)/2 < wait {
		wait = max(time.Until(d)/2, 5*time.Second)
	}
	timeout := time.After(wait)
	for {
		select {
		case err := <-done:
			t.Fatalf("bd exited before it was ready: %v", err)
		case <-timeout:
			cancel()
			<-done
			t.Fatal("bd never became ready")
		case <-tick.C:
		}
		if _, err := os.Stat(ready); err == nil {
			break
		}
	}
	cancelled := time.Now()
	cancel()
	return cancelled, <-done
}

// When a command's context ends, by its time running out or a cancel, bd is
// asked to stop with SIGTERM before anything kills it, so it can stop between
// steps of a Dolt merge. The test cancels, for the reason runReady gives.
func TestRunSendsSIGTERMWhenCancelled(t *testing.T) {
	dir := t.TempDir()
	mark, ready := filepath.Join(dir, "term"), filepath.Join(dir, "ready")
	t.Setenv("BDX_TEST_MARK", mark)
	t.Setenv("BDX_TEST_READY", ready)
	bd := script(t, `trap 'echo term > "$BDX_TEST_MARK"; exit 143' TERM
: > "$BDX_TEST_READY"
while :; do sleep 0.05; done
`)
	if _, err := runReady(t, bd, ready); err == nil {
		t.Fatal("a cancelled bd must fail")
	}
	if b, err := os.ReadFile(mark); err != nil || string(b) != "term\n" {
		t.Errorf("bd did not see SIGTERM: %q, %v", b, err)
	}
}

// A bd that ignores SIGTERM is killed once the grace is over, and not before.
func TestRunKillsABDThatIgnoresSIGTERM(t *testing.T) {
	old := TermGrace
	TermGrace = 300 * time.Millisecond
	t.Cleanup(func() { TermGrace = old })
	ready := filepath.Join(t.TempDir(), "ready")
	t.Setenv("BDX_TEST_READY", ready)
	bd := script(t, `trap '' TERM
: > "$BDX_TEST_READY"
while :; do sleep 0.05; done
`)
	start, err := runReady(t, bd, ready)
	if err == nil {
		t.Fatal("a killed bd must fail")
	}
	took := time.Since(start)
	if took < TermGrace {
		t.Errorf("took %v; killed before the %v grace", took, TermGrace)
	}
	if took > 3*time.Second {
		t.Errorf("took %v; want the kill soon after the %v grace", took, TermGrace)
	}
}
