//go:build !windows

package runstate

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// lockFile takes an exclusive flock on path without waiting. The lock belongs
// to the open file, so the kernel drops it when the process exits however it
// exits. A prune may unlink the file between this open and the flock; the
// path then names a new file another process can lock, so after locking it
// checks the path still names the file it holds, and starts again if not
// (bops-exb).
func lockFile(path string) (func(), error) {
	for try := 0; ; try++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		beforeFlock()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			_ = f.Close()
			return nil, lockError(err)
		}
		same, err := namesFile(path, f)
		if err == nil && same {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		if try == lockFileTries-1 {
			return nil, errLockFileReplaced // someone else is at it
		}
	}
}

// lockFileTries bounds lockFile's restarts after a prune replaced its file.
const lockFileTries = 10

// beforeFlock runs between lockFile's open and its flock. Tests set it to
// prune the file in that window; a test that does must not run in parallel.
var beforeFlock = func() {}

// pruneOpened runs between pruneLockFile's open and its flock. Tests set it
// to replace the file in that window; a test that does must not run in
// parallel.
var pruneOpened = func() {}

// pruneLocked runs once pruneLockFile holds its file's lock. Tests set it to
// try the bead's lock while the prune holds it; a test that does must not run
// in parallel.
var pruneLocked = func() {}

// namesFile reports whether path still names the open file f. A path that
// names nothing is false; a check that cannot be made is an error.
func namesFile(path string, f *os.File) (bool, error) {
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	pi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return os.SameFile(fi, pi), nil
}

// pruneLockFile removes path if it can lock it at once, unlinking it while it
// holds the lock. A busy file, or one the path no longer names, is left.
func pruneLockFile(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	pruneOpened()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return false, nil
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	pruneLocked()
	if same, err := namesFile(path, f); err != nil || !same {
		return false, err
	}
	if err := os.Remove(path); err != nil {
		return false, err
	}
	return true, nil
}

// pruneGatePath is the file a prune holds exclusively while it locks a bead
// lock file, and a busy LockBead holds shared to look again. It is beside beads/,
// not in it, so it is never a bead's file and no prune removes it.
func pruneGatePath(dir string) string { return filepath.Join(dir, "beads-prune.lock") }

// pruneGatePoll is how often a busy LockBead tries the gate again.
const pruneGatePoll = 2 * time.Millisecond

// pruneGateBusy runs when a busy LockBead first finds a prune holding the
// gate. Tests set it to see that LockBead is waiting; a test that does must
// not run in parallel.
var pruneGateBusy = func() {}

// pruneGate is the gate as a prune holds it: around each file it locks, so
// a busy LockBead waits for one file's work at most, however many files the
// prune covers. A nil gate (one that could not be opened) holds nothing, and
// the prune runs ungated, as before the gate, rather than letting lock files
// pile up.
type pruneGate struct{ f *os.File }

func openPruneGate(dir string) *pruneGate {
	f, err := os.OpenFile(pruneGatePath(dir), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil
	}
	return &pruneGate{f}
}

// hold takes the gate exclusively without waiting. One a busy LockBead or
// another prune holds is false, and the prune leaves that file for a later
// one; a lock it cannot take for any other reason (a file system with no
// locks) is true, ungated.
func (g *pruneGate) hold() bool {
	if g == nil {
		return true
	}
	err := syscall.Flock(int(g.f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	return err == nil || !errors.Is(lockError(err), ErrBeadBusy)
}

func (g *pruneGate) release() {
	if g != nil {
		_ = syscall.Flock(int(g.f.Fd()), syscall.LOCK_UN)
	}
}

func (g *pruneGate) close() {
	if g != nil {
		_ = g.f.Close()
	}
}

// shareAfterPrune takes the gate shared, waiting up to wait for a prune that
// holds it, so no prune holds any bead's file while it is held. A gate it
// cannot take in that time, or at all, is false.
func shareAfterPrune(dir string, wait time.Duration) (func(), bool) {
	f, err := os.OpenFile(pruneGatePath(dir), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	deadline := time.Now().Add(wait)
	for waited := false; ; waited = true {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(lockError(err), ErrBeadBusy) || !time.Now().Before(deadline) {
			_ = f.Close()
			return nil, false
		}
		if !waited {
			pruneGateBusy()
		}
		time.Sleep(pruneGatePoll)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, true
}

// lockError names flock's two expected failures: another holder, and a file
// system with no locks.
func lockError(err error) error {
	switch {
	case errors.Is(err, syscall.EWOULDBLOCK), errors.Is(err, syscall.EAGAIN):
		return ErrBeadBusy
	case errors.Is(err, syscall.ENOTSUP), errors.Is(err, syscall.EOPNOTSUPP), errors.Is(err, syscall.ENOLCK):
		return ErrBeadLockUnsupported
	}
	return err
}
