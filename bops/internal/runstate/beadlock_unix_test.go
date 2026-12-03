//go:build !windows

package runstate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

// flock's busy answers are ErrBeadBusy, and a file system with no locks is
// ErrBeadLockUnsupported, so a command can run unserialized there and warn
// rather than fail (bops-yph).
func TestLockErrorNamesBusyAndUnsupported(t *testing.T) {
	// A slice, not a map: on Linux ENOTSUP and EOPNOTSUPP are one value.
	for _, c := range []struct{ err, want error }{
		{syscall.EWOULDBLOCK, ErrBeadBusy},
		{syscall.ENOTSUP, ErrBeadLockUnsupported},
		{syscall.EOPNOTSUPP, ErrBeadLockUnsupported},
		{syscall.ENOLCK, ErrBeadLockUnsupported},
	} {
		if got := lockError(c.err); !errors.Is(got, c.want) {
			t.Errorf("%v: got %v, want %v", c.err, got, c.want)
		}
	}
	if got := lockError(syscall.EIO); errors.Is(got, ErrBeadBusy) || errors.Is(got, ErrBeadLockUnsupported) {
		t.Errorf("EIO must stay itself, got %v", got)
	}
}

// A lock file pruned between LockBead opening it and locking it would leave
// LockBead holding a file no path names, beside a fresh one another process
// can lock. LockBead re-checks after locking that the path still names its
// file, and takes the new one if not (bops-exb).
func TestLockBeadRetakesAFilePrunedBeforeItLocked(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	path := beadLockPath(s.dir, "x-1")
	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	pruned := false
	beforeFlock = func() {
		if !pruned {
			pruned = true
			_ = os.Remove(path)
		}
	}
	t.Cleanup(func() { beforeFlock = func() {} })

	release, err := s.LockBead("x-1")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if !pruned {
		t.Fatal("the hook must have run")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("LockBead must hold a file the path names: %v", err)
	}
	if _, err := s.LockBead("x-1"); !errors.Is(err, ErrBeadBusy) {
		t.Fatalf("the file at the path must be the one held: %v", err)
	}
}

// PruneBeadLocks removes the lock files of beads no run holds and that no
// process has locked, and keeps the rest (bops-exb).
func TestPruneBeadLocksRemovesOnlyFreeUnheldFiles(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	path := firstOrEmpty(stateFiles(t, stateHome))
	held := `{"version":6,"runs":{"` + s.worktree + `":{"id":"RUN","machine":"m","actor":"a","started_at":"2026-11-09T00:00:00Z","held":{"held-1":{"sha":"aaa","phase":"held"}}},` +
		`"/elsewhere":{"id":"SIB","machine":"m","actor":"b","started_at":"2026-11-09T00:00:00Z","held":{"held-2":{"sha":"bbb","phase":"held"}}}}}`
	if err := os.WriteFile(path, []byte(held), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"held-1", "held-2", "free-1", "free-2", "busy-1"} {
		release, err := s.LockBead(id)
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	busy, err := s.LockBead("busy-1")
	if err != nil {
		t.Fatal(err)
	}
	defer busy()
	other := filepath.Join(s.dir, "beads", "notes.txt") // not a lock file bops names
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	n, err := s.PruneBeadLocks()
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("pruned %d files, want the 2 free unheld ones", n)
	}
	for id, want := range map[string]bool{"held-1": true, "held-2": true, "free-1": false, "free-2": false, "busy-1": true} {
		_, err := os.Stat(beadLockPath(s.dir, id))
		if got := err == nil; got != want {
			t.Errorf("%s: file present = %v, want %v", id, got, want)
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("a file bops did not name must be left: %v", err)
	}
	if _, err := s.LockBead("busy-1"); !errors.Is(err, ErrBeadBusy) {
		t.Errorf("a held lock must stay held through a prune: %v", err)
	}
}

// A prune removes nothing until the state file on disk carries this version:
// bops 0.4.0 to 0.4.3 accepts an older file and does not re-check after locking, so
// it could lock a pruned file while a newer bops locks its replacement. A
// read-only stamp can be skipped, so the prune checks the file itself
// (bops-exb).
func TestPruneBeadLocksNeedsAStampedFile(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	path := firstOrEmpty(stateFiles(t, stateHome))
	release, err := s.LockBead("free-1")
	if err != nil {
		t.Fatal(err)
	}
	release()
	older := `{"version":3,"runs":{"` + s.worktree + `":{"id":"RUN","machine":"m","actor":"a","started_at":"2026-11-09T00:00:00Z"}}}`
	if err := os.WriteFile(path, []byte(older), 0o600); err != nil {
		t.Fatal(err)
	}

	n, err := s.PruneBeadLocks()
	if err != nil || n != 0 {
		t.Fatalf("an unstamped file must prune nothing: %d, %v", n, err)
	}
	if _, err := os.Stat(beadLockPath(s.dir, "free-1")); err != nil {
		t.Fatalf("the lock file must be left: %v", err)
	}
}

// A file that keeps being replaced between open and flock is given up on as
// busy after lockFileTries attempts, rather than looping (bops-exb).
func TestLockBeadGivesUpWhenItsFileKeepsBeingPruned(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	path := beadLockPath(s.dir, "x-1")
	calls := 0
	beforeFlock = func() { calls++; _ = os.Remove(path) }
	t.Cleanup(func() { beforeFlock = func() {} })

	if _, err := s.LockBead("x-1"); !errors.Is(err, ErrBeadBusy) {
		t.Fatalf("want ErrBeadBusy, got %v", err)
	}
	if calls != lockFileTries {
		t.Fatalf("tried %d times, want %d", calls, lockFileTries)
	}
}

// A re-check that cannot stat the path reports why, rather than retrying and
// calling the bead busy (bops-exb).
func TestLockBeadReportsAReCheckItCannotMake(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory it has no permission on")
	}
	root, _ := repo(t)
	s := open(t, root, Read)
	dir := filepath.Dir(beadLockPath(s.dir, "x-1"))
	beforeFlock = func() { _ = os.Chmod(dir, 0o000) }
	t.Cleanup(func() { beforeFlock = func() {}; _ = os.Chmod(dir, 0o700) })

	_, err := s.LockBead("x-1")
	if err == nil || errors.Is(err, ErrBeadBusy) {
		t.Fatalf("a failed re-check must be its own error, got %v", err)
	}
}

// A prune keeps the lock file of a bead this process holds but has not yet
// written to the state file (bops-exb).
func TestPruneBeadLocksKeepsAnUnsavedOwnHold(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	path := firstOrEmpty(stateFiles(t, stateHome))
	if err := os.WriteFile(path, []byte(`{"version":6,"runs":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	release, err := s.LockBead("mine-1")
	if err != nil {
		t.Fatal(err)
	}
	release()
	s.Run().Hold("mine-1")

	if n, err := s.PruneBeadLocks(); err != nil || n != 0 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	if _, err := os.Stat(beadLockPath(s.dir, "mine-1")); err != nil {
		t.Fatalf("this process's unsaved hold lost its lock file: %v", err)
	}
}

// A prune that finds its path now names another file, one a LockBead created
// after the prune opened the old, leaves the new file alone (bops-exb).
func TestPruneLockFileLeavesAReplacedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old, err := os.Open(path) // keeps the old file's inode from being reused
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	pruneOpened = func() {
		_ = os.Remove(path)
		_ = os.WriteFile(path, nil, 0o600)
	}
	t.Cleanup(func() { pruneOpened = func() {} })

	removed, err := pruneLockFile(path)
	if err != nil || removed {
		t.Fatalf("removed = %v, %v; want false, nil", removed, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the new file must be left: %v", err)
	}
}

// holdPruneGate holds the prune gate as a prune does around one file, until
// the returned function runs.
func holdPruneGate(dir string) (func(), bool) {
	g := openPruneGate(dir)
	if g == nil || !g.hold() {
		g.close()
		return nil, false
	}
	return func() { g.release(); g.close() }, true
}

// stampState writes a state file of this version holding no runs, so a
// prune may remove every file no process has locked.
func stampState(t *testing.T, stateHome string) {
	t.Helper()
	path := firstOrEmpty(stateFiles(t, stateHome))
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"version":%d,"runs":{}}`, stateVersion)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A prune locks each file it may remove for a moment. LockBead, which gc,
// sweep and sync's held-claim settle try only once, used to answer busy in
// that moment, so the bead was deferred as another bops process's though
// nobody held it. It now waits for the prune and looks again, and takes the
// lock.
func TestLockBeadWaitsOutAPruneHoldingItsFile(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	other := open(t, root, Read) // another bops process sharing the clone
	stampState(t, stateHome)
	release, err := s.LockBead("x-1")
	if err != nil {
		t.Fatal(err)
	}
	release()

	type result struct {
		release func()
		err     error
	}
	got := make(chan result, 1)
	waiting := make(chan struct{}, 1)
	pruneGateBusy = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	tried := false
	pruneLocked = func() {
		tried = true
		go func() {
			r, err := other.LockBead("x-1")
			got <- result{r, err}
		}()
		select {
		case <-waiting: // it waits for this prune to finish
		case r := <-got: // it answered while this prune held the file
			got <- r
		case <-time.After(time.Minute):
			t.Error("LockBead neither answered nor waited for the prune")
		}
	}
	t.Cleanup(func() { pruneLocked, pruneGateBusy = func() {}, func() {} })

	n, err := s.PruneBeadLocks()
	pruneLocked = func() {}
	if err != nil || n != 1 || !tried {
		t.Fatalf("pruned %d, %v (hook ran: %v); want the one free file", n, err, tried)
	}
	var r result
	select {
	case r = <-got:
	case <-time.After(time.Minute):
		t.Fatal("LockBead never answered")
	}
	if r.err != nil {
		t.Fatalf("a lock held only by a prune deferred the bead: %v", r.err)
	}
	defer r.release()
	if _, err := os.Stat(beadLockPath(s.dir, "x-1")); err != nil {
		t.Fatalf("LockBead must hold a file the path names: %v", err)
	}
	waited := false
	pruneGateBusy = func() { waited = true }
	if _, err := s.LockBead("x-1"); !errors.Is(err, ErrBeadBusy) {
		t.Fatalf("a real holder's lock must stay busy: %v", err)
	}
	if waited {
		t.Error("with no prune running, a busy LockBead must not wait on the gate")
	}
}

// A prune that keeps the gate (a stopped process) holds a busy LockBead only
// up to pruneGateWait, which then answers busy as before.
func TestLockBeadWaitsForAPruneOnlySoLong(t *testing.T) {
	root, _ := repo(t)
	a, b := open(t, root, Read), open(t, root, Read)
	unlock, err := a.LockBead("x-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	done, ok := holdPruneGate(a.dir)
	if !ok {
		t.Fatal("a free gate must be taken")
	}
	defer func() { done() }()
	wait := pruneGateWait
	pruneGateWait = 50 * time.Millisecond
	waits := 0
	pruneGateBusy = func() { waits++ }
	t.Cleanup(func() { pruneGateWait, pruneGateBusy = wait, func() {} })

	start := time.Now()
	if _, err := b.LockBead("x-1"); !errors.Is(err, ErrBeadBusy) {
		t.Fatalf("want ErrBeadBusy, got %v", err)
	}
	if d := time.Since(start); d < pruneGateWait {
		t.Errorf("answered after %v, before the %v it waits for a prune", d, pruneGateWait)
	}
	if waits != 1 {
		t.Fatalf("waited on the gate %d times, want 1", waits)
	}
	// The prune is stuck, so later tries in this process do not wait again.
	pruneGateWait = time.Minute
	if _, err := b.LockBead("x-1"); !errors.Is(err, ErrBeadBusy) {
		t.Fatalf("want ErrBeadBusy, got %v", err)
	}
	if waits != 1 {
		t.Fatal("a stuck prune's gate must be tried without waiting")
	}
	// Once the gate is free, a later stuck prune is waited for again.
	done()
	done = func() {}
	if _, err := b.LockBead("x-1"); !errors.Is(err, ErrBeadBusy) {
		t.Fatalf("want ErrBeadBusy, got %v", err)
	}
	again, ok := holdPruneGate(a.dir)
	if !ok {
		t.Fatal("a free gate must be taken")
	}
	defer again()
	pruneGateWait = 50 * time.Millisecond
	if _, err := b.LockBead("x-1"); !errors.Is(err, ErrBeadBusy) {
		t.Fatalf("want ErrBeadBusy, got %v", err)
	}
	if waits != 2 {
		t.Fatalf("waited on the gate %d times after it was free again, want 2", waits)
	}
}

// A prune leaves every file while a busy LockBead holds the gate to look
// again, so the file it is about to lock is not removed under it.
func TestPruneBeadLocksSkipsWhileALockBeadLooksAgain(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	stampState(t, stateHome)
	release, err := s.LockBead("free-1")
	if err != nil {
		t.Fatal(err)
	}
	release()
	done, ok := shareAfterPrune(s.dir, 0)
	if !ok {
		t.Fatal("a free gate must be shared")
	}
	if n, err := s.PruneBeadLocks(); err != nil || n != 0 {
		t.Fatalf("pruned %d, %v; want nothing while the gate is shared", n, err)
	}
	if _, err := os.Stat(beadLockPath(s.dir, "free-1")); err != nil {
		t.Fatalf("the lock file must be left: %v", err)
	}
	done()
	if n, err := s.PruneBeadLocks(); err != nil || n != 1 {
		t.Fatalf("pruned %d, %v; want the free file once the gate is free", n, err)
	}
}

// Prunes running beside one-shot LockBead calls on beads nobody holds never
// make one answer busy. Before the gate, a LockBead that met a prune's brief
// lock did, and gc, sweep or sync deferred the bead.
func TestConcurrentPrunesNeverDeferAFreeBead(t *testing.T) {
	root, stateHome := repo(t)
	locker, pruner := open(t, root, Read), open(t, root, Read)
	stampState(t, stateHome)
	// Two prunes in a tight loop may keep the gate between them longer than
	// the real bound on a slow machine; this test is about prunes being
	// taken for holders, not that bound.
	wait := pruneGateWait
	pruneGateWait = time.Minute
	t.Cleanup(func() { pruneGateWait = wait })
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := pruner.PruneBeadLocks(); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	busy := 0
	for i := range 3000 {
		id := fmt.Sprintf("x-%d", i%4)
		release, err := locker.LockBead(id)
		if errors.Is(err, ErrBeadBusy) {
			busy++
			continue
		}
		if err != nil {
			t.Error(err)
			break
		}
		release()
	}
	close(stop)
	wg.Wait()
	if busy > 0 {
		t.Fatalf("%d of 3000 tries on beads nobody held answered busy", busy)
	}
}

// A prune that finds the gate held by another prune prunes nothing that time,
// and a later one prunes as usual.
func TestPruneBeadLocksSkipsWhileAnotherPruneHoldsTheGate(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	stampState(t, stateHome)
	release, err := s.LockBead("free-1")
	if err != nil {
		t.Fatal(err)
	}
	release()
	done, ok := holdPruneGate(s.dir)
	if !ok {
		t.Fatal("a free gate must be taken")
	}
	if n, err := s.PruneBeadLocks(); err != nil || n != 0 {
		t.Fatalf("pruned %d, %v; want nothing while another prune holds the gate", n, err)
	}
	done()
	if n, err := s.PruneBeadLocks(); err != nil || n != 1 {
		t.Fatalf("pruned %d, %v; want the free file once the gate is free", n, err)
	}
}

// A gate that cannot be opened (here a directory where the file should be)
// leaves a prune ungated, so lock files do not pile up, and a busy LockBead
// answers busy at once, as before the gate.
func TestAnUnopenableGateLeavesPruneAndLockBeadAsBefore(t *testing.T) {
	root, stateHome := repo(t)
	s, other := open(t, root, Read), open(t, root, Read)
	stampState(t, stateHome)
	if err := os.Mkdir(pruneGatePath(s.dir), 0o700); err != nil {
		t.Fatal(err)
	}
	release, err := s.LockBead("free-1")
	if err != nil {
		t.Fatal(err)
	}
	release()
	if n, err := s.PruneBeadLocks(); err != nil || n != 1 {
		t.Fatalf("pruned %d, %v; an unopenable gate must leave the prune ungated", n, err)
	}
	unlock, err := s.LockBead("held-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	waited := false
	pruneGateBusy = func() { waited = true }
	t.Cleanup(func() { pruneGateBusy = func() {} })
	if _, err := other.LockBead("held-1"); !errors.Is(err, ErrBeadBusy) {
		t.Fatalf("want ErrBeadBusy, got %v", err)
	}
	if waited {
		t.Error("a LockBead that cannot open the gate must not wait on it")
	}
}

// A prune of a file another prune removed first finds nothing to do.
func TestPruneLockFileOfAMissingFileRemovesNothing(t *testing.T) {
	removed, err := pruneLockFile(filepath.Join(t.TempDir(), "gone.lock"))
	if err != nil || removed {
		t.Fatalf("removed = %v, %v; want false, nil", removed, err)
	}
}
