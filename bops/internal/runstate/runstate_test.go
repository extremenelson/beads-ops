package runstate

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// repo creates a clone with one commit and isolates the state directory.
func repo(t *testing.T) (root, stateHome string) {
	t.Helper()
	root = filepath.Join(t.TempDir(), "main")
	if err := os.MkdirAll(filepath.Join(root, "sub", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	stateHome = t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("BEADS_ACTOR", "tester")
	git(t, root, "init", "-q")
	git(t, root, "config", "user.email", "t@example.invalid")
	git(t, root, "config", "user.name", "tester")
	git(t, root, "commit", "-q", "--allow-empty", "-m", "init")
	return root, stateHome
}

func worktree(t *testing.T, root, name string) string {
	t.Helper()
	path := filepath.Join(filepath.Dir(root), name)
	git(t, root, "worktree", "add", "-q", path, "-b", name)
	return path
}

func open(t *testing.T, dir string, mode Mode) *Store {
	t.Helper()
	s, err := Open(dir, mode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func stateFiles(t *testing.T, stateHome string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(stateHome, "bops", "*", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestSubfolderKeepsRunIdentity(t *testing.T) {
	root, _ := repo(t)
	id := open(t, root, Read).Run().ID
	if got := open(t, filepath.Join(root, "sub", "deep"), Read).Run().ID; got != id {
		t.Errorf("subfolder run = %s, want %s", got, id)
	}
}

func TestWorktreeHasOwnRunInTheCloneState(t *testing.T) {
	root, stateHome := repo(t)
	wt := worktree(t, root, "wt")

	main := open(t, root, Read).Run().ID
	other := open(t, wt, Read).Run().ID
	if main == other {
		t.Errorf("worktree shares the root's run id %s", main)
	}
	if again := open(t, filepath.Join(wt, "."), Read).Run().ID; again != other {
		t.Errorf("worktree run changed: %s then %s", other, again)
	}
	if files := stateFiles(t, stateHome); len(files) != 1 {
		t.Errorf("want one state file per clone, got %v", files)
	}
}

// A run recorded under one hostname, read from a worktree whose run was
// recorded under another (the machine renamed between them), is still this
// machine's: the clone's state is on this host (bops-z6k5).
func TestARunRecordedUnderAnOldHostnameIsThisMachines(t *testing.T) {
	root, _ := repo(t)
	t.Setenv("BOPS_MACHINE", "Alexs-MacBook-Pro.local")
	old := open(t, root, Read).Run()
	t.Setenv("BOPS_MACHINE", "Alexs-MacBook-Pro-3.local")
	s := open(t, worktree(t, root, "wt"), Read)
	if s.Run().Machine == old.Machine {
		t.Fatalf("both runs recorded %q; want the rename between them", old.Machine)
	}
	for _, c := range []struct {
		run, machine string
		want         bool
	}{
		{old.ID, old.Machine, true},
		{old.ID, "", true},
		{"", old.Machine, true},
		{"elsewhere", old.Machine, true},
		{s.Run().ID, s.Run().Machine, true},
		{"elsewhere", "far", false},
		{"", "", false},
	} {
		if got := s.OnThisMachine(c.run, c.machine); got != c.want {
			t.Errorf("OnThisMachine(%q, %q) = %v, want %v", c.run, c.machine, got, c.want)
		}
	}
}

// With several other runs of the clone holding one bead, every lookup picks
// the same hold, so the entry Settle reads and the run it judges a claim
// against are one hold's (bops-z6k5), not two map iterations' picks.
func TestTheHoldOfABeadManyRunsHoldIsPickedTheSameEveryTime(t *testing.T) {
	root, _ := repo(t)
	for _, name := range []string{"wt-a", "wt-b", "wt-c", "wt-d"} {
		s := open(t, worktree(t, root, name), Write)
		s.Run().Hold("x-1")
		if err := s.Save(); err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
	s := open(t, root, Read)
	first := s.HolderRun("x-1")
	if first == "" {
		t.Fatal("HolderRun found no hold of x-1")
	}
	for i := 0; i < 200; i++ {
		if got := s.HolderRun("x-1"); got != first {
			t.Fatalf("HolderRun call %d = %q, first = %q; want one hold every time", i, got, first)
		}
	}
}

func TestHoldsAreVisibleAcrossWorktrees(t *testing.T) {
	root, _ := repo(t)
	wt := worktree(t, root, "wt")

	s := open(t, wt, Write)
	s.Run().Hold("x-1")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s.Close()

	holds := open(t, root, Read).Holds()
	if len(holds) != 1 || holds[0].ID != "x-1" || holds[0].Stranded {
		t.Fatalf("holds from the root = %+v", holds)
	}
}

func TestRemovedWorktreeHoldIsRecoverable(t *testing.T) {
	root, stateHome := repo(t)
	wt := worktree(t, root, "wt")

	s := open(t, wt, Write)
	s.Run().Hold("x-1")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	git(t, root, "worktree", "remove", "--force", wt)

	s = open(t, root, Write)
	holds := s.Holds()
	if len(holds) != 1 || holds[0].ID != "x-1" || !holds[0].Stranded {
		t.Fatalf("want one stranded hold, got %+v", holds)
	}
	s.DropHold("x-1")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s.Close()

	if holds := open(t, root, Read).Holds(); len(holds) != 0 {
		t.Errorf("hold should be gone: %+v", holds)
	}
	b, err := os.ReadFile(stateFiles(t, stateHome)[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), wt) {
		t.Errorf("removed worktree should be pruned from the state file:\n%s", b)
	}
}

func TestStrandedHoldSurvivesSaveUntilDropped(t *testing.T) {
	root, _ := repo(t)
	wt := worktree(t, root, "wt")
	s := open(t, wt, Write)
	s.Run().Hold("x-1")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	git(t, root, "worktree", "remove", "--force", wt)

	s = open(t, root, Write)
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if holds := open(t, root, Read).Holds(); len(holds) != 1 {
		t.Errorf("Save must keep a stranded hold: %+v", holds)
	}
}

func shortLockWait(t *testing.T) {
	t.Helper()
	old := lockWait
	lockWait = 100 * time.Millisecond
	t.Cleanup(func() { lockWait = old })
}

func TestWriteLockIsPerClone(t *testing.T) {
	root, _ := repo(t)
	wt := worktree(t, root, "wt")
	shortLockWait(t)

	first := open(t, root, Write)
	if _, err := Open(wt, Write); err == nil || !strings.Contains(err.Error(), "state lock") {
		t.Fatalf("a second writer in another worktree should wait and fail, got %v", err)
	}
	first.Close()
	open(t, wt, Write)
}

func TestReadDoesNotWaitForAWriter(t *testing.T) {
	root, _ := repo(t)
	id := open(t, root, Read).Run().ID
	shortLockWait(t)
	open(t, root, Write)

	s, err := Open(root, Read)
	if err != nil {
		t.Fatalf("read blocked by a writer: %v", err)
	}
	if s.Run().ID != id {
		t.Errorf("run = %s, want %s", s.Run().ID, id)
	}
}

func TestAbandonedLockIsBroken(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Write)
	lock := filepath.Join(s.dir, "lock")
	old := time.Now().Add(-2 * lockStale)
	if err := os.Chtimes(lock, old, old); err != nil {
		t.Fatal(err)
	}
	s.locked = false // simulate the crashed owner, which never removes it

	shortLockWait(t)
	open(t, root, Write)
}

func TestLegacyHeldListStillLoads(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	dir := filepath.Dir(firstOrEmpty(stateFiles(t, stateHome)))
	legacy := `{"runs":{"` + s.worktree + `":{"id":"RUN","machine":"m","actor":"a","started_at":"2026-11-09T00:00:00Z","held":["x-1","x-2"]}}}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	w := open(t, root, Write)
	if got := w.Run().HeldIDs(); len(got) != 2 || got[0] != "x-1" || got[1] != "x-2" {
		t.Fatalf("held = %v", got)
	}
	e, ok := w.Entry("x-1")
	if !ok || !e.Legacy() {
		t.Errorf("entry = %+v, %v", e, ok)
	}
	if err := w.Save(); err != nil {
		t.Fatal(err)
	}
	w.Close()

	b, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"version": 7`) {
		t.Errorf("not migrated:\n%s", b)
	}
	if got := open(t, root, Read).Run().HeldIDs(); len(got) != 2 {
		t.Errorf("after migration: %v", got)
	}
}

func firstOrEmpty(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

func TestNewerStateFileIsRefused(t *testing.T) {
	root, stateHome := repo(t)
	open(t, root, Read)
	path := firstOrEmpty(stateFiles(t, stateHome))
	if err := os.WriteFile(path, []byte(`{"version":99,"runs":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(root, Read); err == nil || !strings.Contains(err.Error(), "upgrade") {
		t.Fatalf("err = %v", err)
	}
}

func TestCloseLeavesAnotherProcessesLock(t *testing.T) {
	root, _ := repo(t)
	first := open(t, root, Write)
	lock := filepath.Join(first.dir, "lock")
	if err := os.WriteFile(lock, []byte("someone else\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	first.Close()
	if _, err := os.Stat(lock); err != nil {
		t.Errorf("another process's lock was removed: %v", err)
	}
}

// The journal must not need the lock between its own writes, or a command
// would hold it across a push.
func TestJournalHoldsNoLockBetweenWrites(t *testing.T) {
	root, _ := repo(t)
	shortLockWait(t)
	s := open(t, root, Read)
	if err := s.Intend("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	other := open(t, root, Write) // would fail if Intend had kept the lock
	other.Close()

	if e, _ := s.Entry("x-1"); e.Phase != PhasePushing || e.Intended != "aaa" {
		t.Errorf("after intend: %+v", e)
	}
	if err := s.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := s.Intend("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-1"); e.Phase != PhaseHeld || e.SHA != "aaa" || e.Intended != "bbb" {
		t.Errorf("a refresh must keep the claim: %+v", e)
	}
	if err := s.Abandon("x-1"); err != nil {
		t.Fatal(err)
	}
	if e, ok := s.Entry("x-1"); !ok || e.Intended != "" || e.SHA != "aaa" {
		t.Errorf("after abandon: %+v, %v", e, ok)
	}

	again := open(t, root, Read)
	if e, ok := again.Entry("x-1"); !ok || e.SHA != "aaa" {
		t.Errorf("not persisted: %+v, %v", e, ok)
	}
}

func TestAbandonRemovesAnUnconfirmedEntry(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	if err := s.Intend("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := s.Abandon("x-1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Entry("x-1"); ok {
		t.Error("a write that never landed leaves nothing")
	}
}

func TestJournalWritesDoNotLoseOtherWorktrees(t *testing.T) {
	root, _ := repo(t)
	wt := worktree(t, root, "wt")
	a, b := open(t, root, Read), open(t, wt, Read)
	if err := a.Intend("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := b.Intend("x-2", "bbb"); err != nil { // b read the file before a wrote
		t.Fatal(err)
	}
	if err := a.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if holds := open(t, root, Read).Holds(); len(holds) != 2 {
		t.Errorf("a write dropped another worktree's hold: %+v", holds)
	}
}

func TestStrandedHoldIsFinishedFromAnotherWorktree(t *testing.T) {
	root, _ := repo(t)
	wt := worktree(t, root, "wt")
	s := open(t, wt, Read)
	if err := s.Intend("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := s.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	git(t, root, "worktree", "remove", "--force", wt)

	m := open(t, root, Read)
	if e, ok := m.Entry("x-1"); !ok || e.SHA != "aaa" {
		t.Fatalf("entry = %+v, %v", e, ok)
	}
	if err := m.IntendDelete("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if holds := open(t, root, Read).Holds(); len(holds) != 1 || !holds[0].Entry.DeletePending || holds[0].Run == m.Run().ID {
		t.Fatalf("holds = %+v", holds)
	}
	if err := m.Drop("x-1"); err != nil {
		t.Fatal(err)
	}
	if holds := open(t, root, Read).Holds(); len(holds) != 0 {
		t.Errorf("holds = %+v", holds)
	}
}

// With two runs of a clone holding the same bead, the ...Of writes and
// DropOf act on the named run's hold only, from any worktree; a run that
// does not hold the bead changes nothing.
func TestOneRunsHoldIsChangedBesideAnothersOfTheSameBead(t *testing.T) {
	root, _ := repo(t)
	a := open(t, worktree(t, root, "a"), Read)
	if err := a.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	b := open(t, worktree(t, root, "b"), Write)
	b.Run().put("x-1", Entry{Phase: PhaseHeld, SHA: "bbb"}) // a Confirm from b would find a's hold
	if err := b.Save(); err != nil {
		t.Fatal(err)
	}
	b.Close()
	runA, runB := a.Run().ID, b.Run().ID
	byRun := func() map[string]Entry {
		t.Helper()
		out := map[string]Entry{}
		for _, h := range open(t, root, Read).Holds() {
			out[h.Run] = h.Entry
		}
		return out
	}

	m := open(t, root, Read)
	// A release's write-ahead and its whole display, on run b's hold only.
	if err := m.SetLedgerPendingOf(runB, "x-1", true); err != nil {
		t.Fatal(err)
	}
	if err := m.SetLedgerPendingOf(runA, "x-1", true); err != nil {
		t.Fatal(err)
	}
	if err := m.SetReleasePendingOf(runB, "x-1", true); err != nil {
		t.Fatal(err)
	}
	if err := m.SetReleasePendingOf("nobody", "x-1", true); err == nil {
		t.Error("SetReleasePendingOf a run that holds nothing: want an error")
	}
	holds := byRun()
	if e := holds[runA]; !e.LedgerPending || e.ReleasePending {
		t.Errorf("run a's hold = %+v; want only its own ledger_pending", e)
	}
	if e := holds[runB]; e.LedgerPending || !e.ReleasePending {
		t.Errorf("run b's hold = %+v; want release pending, its write-ahead cleared", e)
	}
	if err := m.SetReleasePendingOf(runB, "x-1", false); err != nil {
		t.Fatal(err)
	}
	if err := m.SetLedgerPendingOf(runA, "x-1", false); err != nil {
		t.Fatal(err)
	}
	if err := m.SetLedgerPendingOf(runB, "x-1", true); err != nil {
		t.Fatal(err)
	}
	if err := m.SetReleaseOwedOf(runB, "x-1", "R", "op-1"); err != nil {
		t.Fatal(err)
	}
	if err := m.SetReleaseOwedOf("nobody", "x-1", "R", "op-1"); err == nil {
		t.Error("SetReleaseOwedOf a run that holds nothing: want an error")
	}
	holds = byRun()
	if e := holds[runA]; e.SHA != "aaa" || e.LedgerPending || e.ReleasePending {
		t.Errorf("run a's hold = %+v; want it unchanged", e)
	}
	if e := holds[runB]; e.SHA != "bbb" || !e.LedgerPending || !e.ReleasePending || e.ReleaseOp != "op-1" {
		t.Errorf("run b's hold = %+v; want it marked owed", e)
	}
	if err := m.DropOf("nobody", "x-1"); err != nil {
		t.Fatal(err)
	}
	if err := m.DropOf(runB, "x-1"); err != nil {
		t.Fatal(err)
	}
	if holds := byRun(); len(holds) != 1 || holds[runA].SHA != "aaa" {
		t.Errorf("holds = %+v; want run a's alone", holds)
	}
}

func TestBeadsActorOverridesTheSavedActor(t *testing.T) {
	root, _ := repo(t)
	open(t, root, Read)
	t.Setenv("BEADS_ACTOR", "someone-else")
	s := open(t, root, Read)
	if s.Run().Actor != "someone-else" {
		t.Fatalf("actor = %q", s.Run().Actor)
	}
	if err := s.Intend("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if s.Run().Actor != "someone-else" {
		t.Errorf("a journal write reverted the actor to %q", s.Run().Actor)
	}
}

func TestSaveNeedsWriteMode(t *testing.T) {
	root, _ := repo(t)
	if err := open(t, root, Read).Save(); err == nil {
		t.Error("Save on a Read store should fail")
	}
}

func TestOutsideGitUsesTheDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(dir))
	id := open(t, dir, Read).Run().ID
	if got := open(t, dir, Read).Run().ID; got != id {
		t.Errorf("run = %s, want %s", got, id)
	}
}

// A bead's lock is held by one open at a time, and released when its holder
// lets go (bops-yph).
func TestLockBeadIsExclusive(t *testing.T) {
	root, _ := repo(t)
	a, b := open(t, root, Read), open(t, root, Read)
	unlock, err := a.LockBead("x-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.LockBead("x-1"); !errors.Is(err, ErrBeadBusy) {
		t.Fatalf("a held bead is busy, got %v", err)
	}
	other, err := b.LockBead("x-2")
	if err != nil {
		t.Fatalf("another bead is free: %v", err)
	}
	other()
	unlock()
	again, err := b.LockBead("x-1")
	if err != nil {
		t.Fatalf("a released bead is free: %v", err)
	}
	again()
	if _, err := a.LockBead(""); err == nil {
		t.Error("an empty id must not name a lock file")
	}
	// Every id names a plain file inside beads/: no path, no device name, and
	// ids differing only in case are separate locks on a case-insensitive disk.
	for _, id := range []string{"..", "a/b", `a\b`, "nul", "con", "X-1", "x-1"} {
		release, err := a.LockBead(id)
		if err != nil {
			t.Fatalf("%q: %v", id, err)
		}
		defer release()
	}
	entries, err := os.ReadDir(filepath.Join(a.dir, "beads"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 8 { // x-1 and x-2 above, and six more ids here
		t.Errorf("want one lock file per id, got %d", len(entries))
	}
	for _, e := range entries {
		if name := strings.TrimSuffix(e.Name(), ".lock"); len(name) != 32 || strings.ContainsAny(name, "./\\") {
			t.Errorf("lock file %q is not a 32-hex-digit name", e.Name())
		}
	}
}

// The operating system releases a bead's lock when its holder dies, so a
// crashed bops leaves nothing to clean up.
//
// The child says on stdout once it holds the lock, and the parent touches the
// lock only after that. A parent that instead polled by taking and releasing
// the lock could hold it at the moment the child made its one attempt; the
// child then exited busy, and the parent waited out its deadline for a lock
// nobody would take.
func TestLockBeadIsReleasedWhenItsHolderDies(t *testing.T) {
	if root := os.Getenv("BOPS_TEST_HOLD_BEAD"); root != "" {
		s, err := Open(root, Read)
		if err != nil {
			fmt.Fprintln(os.Stderr, "open:", err)
			os.Exit(2)
		}
		if _, err := s.LockBead("x-1"); err != nil {
			fmt.Fprintln(os.Stderr, "lock:", err)
			os.Exit(3)
		}
		fmt.Println(holdingBead)
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	root, _ := repo(t)
	child := exec.Command(os.Args[0], "-test.run=^TestLockBeadIsReleasedWhenItsHolderDies$")
	child.Env = append(os.Environ(), "BOPS_TEST_HOLD_BEAD="+root)
	var stderr bytes.Buffer
	child.Stderr = &stderr
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	// A child stuck before it says so is killed, which ends the read below,
	// so the test fails here rather than at the package's timeout.
	stuck := time.AfterFunc(time.Minute, func() { _ = child.Process.Kill() })
	holding := false
	lines := bufio.NewScanner(stdout)
	for !holding && lines.Scan() {
		holding = lines.Text() == holdingBead
	}
	if !stuck.Stop() {
		holding = false // killed as stuck, even if its line came just before
	}
	if !holding { // the child has exited or was killed as stuck
		_ = child.Process.Kill()
		t.Fatalf("the child never took the lock: %v (read: %v)\n%s", child.Wait(), lines.Err(), stderr.Bytes())
	}
	s := open(t, root, Read)
	if unlock, err := s.LockBead("x-1"); !errors.Is(err, ErrBeadBusy) {
		if err == nil {
			unlock()
		}
		t.Fatalf("a live holder's lock is busy, got %v", err)
	}
	_ = child.Process.Kill()
	_ = child.Wait()
	unlock, err := s.LockBead("x-1")
	if err != nil {
		t.Fatalf("a dead holder's lock is free: %v", err)
	}
	unlock()
}

// holdingBead is the line TestLockBeadIsReleasedWhenItsHolderDies's child
// prints once it holds the lock.
const holdingBead = "bops-test: holding the bead lock"

// Matches reads one run's entry as the file holds it now, and writes nothing.
func TestMatchesReadsOneRunWithoutWriting(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	if err := s.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	w := open(t, worktree(t, root, "wt-matches"), Write) // another run holding it differently
	w.Run().Held = Held{"x-1": {SHA: "zzz", Phase: PhaseHeld}}
	if err := w.Save(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	files := stateFiles(t, stateHome)
	before, err := os.Stat(files[0])
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := s.Refresh(); err != nil { // the caller re-reads under the bead lock
		t.Fatal(err)
	}
	held := Entry{SHA: "aaa", Phase: PhaseHeld}
	if !s.Matches(s.Run().ID, "x-1", held) {
		t.Fatal("its own run's entry matches whatever another run holds")
	}
	if s.Matches(s.Run().ID, "x-1", Entry{SHA: "bbb", Phase: PhaseHeld}) {
		t.Fatal("a different entry does not match")
	}
	after, err := os.Stat(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) {
		t.Error("Matches rewrote the state file")
	}
}

// A write confirmed over a delete that never finished is the claim now:
// sync must not go on to delete it.
func TestConfirmClearsADeleteThatNeverFinished(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	if err := s.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := s.IntendDelete("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := s.Confirm("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-1"); e.DeletePending || e.SHA != "bbb" {
		t.Fatalf("entry = %+v", e)
	}
}

// A release waiting on its ledger push survives a reopen, and a confirmed
// write (a claim again) clears it, as it clears a pending delete.
func TestReleasePendingPersistsAndConfirmClearsIt(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	if err := s.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetLedgerPending("x-1", true); err != nil { // a release's write-ahead
		t.Fatal(err)
	}
	if err := s.SetReleasePending("x-1", true); err != nil {
		t.Fatal(err)
	}
	if e, _ := open(t, root, Read).Entry("x-1"); !e.ReleasePending || e.LedgerPending || e.SHA != "aaa" {
		t.Fatalf("reopened entry = %+v; want release pending, its display owed no more", e)
	}
	if err := s.SetReleasePending("x-none", true); err == nil {
		t.Error("marked a bead no run holds release pending, which nothing would finish")
	}
	if _, ok := s.Entry("x-none"); ok {
		t.Error("SetReleasePending made an entry for a bead not held")
	}
	if err := s.Confirm("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-1"); e.ReleasePending || e.SHA != "bbb" {
		t.Fatalf("entry = %+v", e)
	}
}

// A done release marks its hold release pending and its display owed in one
// write, so no crash leaves one flag without the other.
func TestSetReleaseOwedSetsBothFlagsAtOnce(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	if err := s.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetReleaseOwed("x-1", "run-a", "op-a"); err != nil {
		t.Fatal(err)
	}
	if e, _ := open(t, root, Read).Entry("x-1"); !e.ReleasePending || !e.LedgerPending || !e.Given() || e.SHA != "aaa" ||
		e.ReleaseRun != "run-a" || e.ReleaseOp != "op-a" {
		t.Fatalf("reopened entry = %+v", e)
	}
	// A claim confirmed again is no release: what it recorded goes.
	if err := s.Confirm("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if e, _ := open(t, root, Read).Entry("x-1"); e.Given() || e.ReleaseRun != "" || e.ReleaseOp != "" {
		t.Fatalf("reconfirmed entry = %+v", e)
	}
	if err := s.SetReleaseOwed("x-none", "", ""); err == nil {
		t.Error("marked a bead no run holds, which nothing would finish")
	}
	if _, ok := s.Entry("x-none"); ok {
		t.Error("SetReleaseOwed made an entry for a bead not held")
	}
}

// A release's write-ahead records its event line with ledger_pending, tied to
// the hold's sha: it is the hold's while ledger pending at that sha, and goes
// once the release is whole, the claim is shown again, or the ref moves.
func TestSetPartReleaseIsTheHoldsOnlyAtItsSHA(t *testing.T) {
	const ev = "bops:released run=A reason=scope op=o-1"
	for _, tc := range []struct {
		name string
		then func(s *Store) error
	}{
		{"release whole", func(s *Store) error { return s.SetReleasePendingOf("", "x-1", true) }},
		{"claim shown again", func(s *Store) error { return s.SetLedgerPendingOf("", "x-1", false) }},
		{"delete", func(s *Store) error { return s.IntendDelete("x-1", "aaa") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _ := repo(t)
			s := open(t, root, Read)
			if err := s.Confirm("x-1", "aaa"); err != nil {
				t.Fatal(err)
			}
			if err := s.SetPartReleaseOf("", "x-1", ev); err != nil {
				t.Fatal(err)
			}
			if e, _ := open(t, root, Read).Entry("x-1"); !e.LedgerPending || e.PartRelease() != ev || e.PartSHA != "aaa" {
				t.Fatalf("reopened entry = %+v", e)
			}
			if err := tc.then(s); err != nil {
				t.Fatal(err)
			}
			if e, _ := open(t, root, Read).Entry("x-1"); e.PartEvent != "" || e.PartSHA != "" || e.PartRelease() != "" {
				t.Fatalf("entry after = %+v", e)
			}
		})
	}
	// The hold's own refresh carries it to the new sha; another run's
	// takeover does not.
	t.Run("refresh then takeover", func(t *testing.T) {
		root, _ := repo(t)
		s := open(t, root, Read)
		if err := s.Confirm("x-1", "aaa"); err != nil {
			t.Fatal(err)
		}
		if err := s.SetPartReleaseOf("", "x-1", ev); err != nil {
			t.Fatal(err)
		}
		if err := s.Intend("x-1", "bbb"); err != nil {
			t.Fatal(err)
		}
		if err := s.Confirm("x-1", "bbb"); err != nil {
			t.Fatal(err)
		}
		if e, _ := open(t, root, Read).Entry("x-1"); e.PartRelease() != ev || e.PartSHA != "bbb" {
			t.Fatalf("after the hold's refresh: %+v", e)
		}
		t.Setenv("BOPS_RUN", "other")
		other := open(t, root, Read)
		t.Setenv("BOPS_RUN", "")
		if err := other.Intend("x-1", "ccc"); err != nil {
			t.Fatal(err)
		}
		if err := other.Confirm("x-1", "ccc"); err != nil {
			t.Fatal(err)
		}
		if e, _ := open(t, root, Read).Entry("x-1"); e.PartEvent != "" || e.PartSHA != "" {
			t.Fatalf("after a takeover: %+v", e)
		}
	})
	// A sibling run's own refresh, its confirm never journaled, adopted by
	// Settle in this run (a confirm with no claim stamp) carries it too; a
	// refresh in flight does not hide it.
	t.Run("sibling refresh adopted", func(t *testing.T) {
		root, _ := repo(t)
		t.Setenv("BOPS_RUN", "sib")
		sib := open(t, root, Read)
		t.Setenv("BOPS_RUN", "")
		if err := sib.Confirm("x-1", "aaa"); err != nil {
			t.Fatal(err)
		}
		if err := sib.SetPartReleaseOf("", "x-1", ev); err != nil {
			t.Fatal(err)
		}
		if err := sib.Intend("x-1", "bbb"); err != nil {
			t.Fatal(err)
		}
		if e, _ := open(t, root, Read).Entry("x-1"); e.Intended != "bbb" || e.PartRelease() != ev {
			t.Fatalf("with its refresh in flight: %+v", e)
		}
		if err := open(t, root, Read).Confirm("x-1", "bbb"); err != nil {
			t.Fatal(err)
		}
		if e, _ := open(t, root, Read).Entry("x-1"); e.PartRelease() != ev || e.PartSHA != "bbb" {
			t.Fatalf("after Settle adopted the sibling's refresh: %+v", e)
		}
	})
	// Kept by a bops that does not know it, through a write to another sha,
	// it is stale.
	if e := (Entry{SHA: "bbb", Phase: PhaseHeld, LedgerPending: true, PartEvent: ev, PartSHA: "aaa"}); e.PartRelease() != "" {
		t.Error("a record over another sha read as the hold's")
	}
	root, _ := repo(t)
	if err := open(t, root, Read).SetPartReleaseOf("", "x-none", ev); err == nil {
		t.Error("recorded a release on a bead not held")
	}
}

// A resume kept after ledger_conflict records the replaced ref's run with its
// display owed; writing the display clears it, a refresh does not.
func TestSetResumeHeldIsClearedWithItsDisplay(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	if err := s.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetResumeHeld("x-1", "run-a"); err != nil {
		t.Fatal(err)
	}
	if e, _ := open(t, root, Read).Entry("x-1"); !e.LedgerPending || e.Resumed != "run-a" || e.SHA != "aaa" {
		t.Fatalf("reopened entry = %+v", e)
	}
	if err := s.SetLedgerPending("x-1", true); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-1"); e.Resumed != "run-a" {
		t.Fatalf("a display still owed lost its resumed run: %+v", e)
	}
	if err := s.SetLedgerPending("x-1", false); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-1"); e.Resumed != "" {
		t.Fatalf("a written display kept its resumed run: %+v", e)
	}
	// A refresh (renew, note) confirms a new sha but owes the display still.
	if err := s.SetResumeHeld("x-1", "run-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.Intend("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if err := s.Confirm("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-1"); e.Resumed != "run-a" || !e.LedgerPending || e.SHA != "bbb" {
		t.Fatalf("a refresh dropped the resumed run: %+v", e)
	}
	// Another run of the clone confirming a write over the hold took it over.
	t.Setenv("BOPS_RUN", "other")
	other := open(t, root, Read)
	t.Setenv("BOPS_RUN", "")
	if err := other.Confirm("x-1", "ccc"); err != nil {
		t.Fatal(err)
	}
	if e, _ := open(t, root, Read).Entry("x-1"); e.Resumed != "" || e.SHA != "ccc" {
		t.Fatalf("a takeover kept the resumed run: %+v", e)
	}
	if err := s.SetResumeHeld("x-none", "run-a"); err == nil {
		t.Error("marked a bead no run holds")
	}
	if _, ok := s.Entry("x-none"); ok {
		t.Error("SetResumeHeld made an entry for a bead not held")
	}
}

// Marking a hold's release owed (a hold that landed) drops the resumed run:
// no display with resumed= is ever written for a landed hold. A refresh over
// the sha a release intent was recorded at may not be a landing (the release
// can fail before it), so it keeps the resumed run (bops-k347).
func TestReleaseOwedClearsResumed(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	if err := s.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetResumeHeld("x-1", "run-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetReleaseIntent("x-1", "run-b", "op"); err != nil {
		t.Fatal(err)
	}
	if err := s.Intend("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if err := s.Confirm("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-1"); e.Resumed != "run-a" || e.SHA != "bbb" {
		t.Fatalf("a write over the release intent's sha dropped the resumed run: %+v", e)
	}
	if err := s.SetReleaseOwed("x-1", "run-b", "op"); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-1"); e.Resumed != "" || !e.Given() {
		t.Fatalf("an owed release kept the resumed run: %+v", e)
	}
}

// Every id the claim contract accepts names a lock file, the longest too.
func TestLockBeadTakesTheLongestValidID(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	release, err := s.LockBead(strings.Repeat("a", 128))
	if err != nil {
		t.Fatal(err)
	}
	release()
}

// A newer bops stamps its version on the state file as soon as it opens it,
// read-only commands included, so an older bops that takes no bead lock
// refuses the clone from then on rather than only after the newer one first
// writes (bops-j9k). Every run's holds come through, and a file already at
// this version is not rewritten.
func TestOpenStampsAnOlderStateFile(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	path := firstOrEmpty(stateFiles(t, stateHome))
	older := `{"version":2,"runs":{` +
		`"` + s.worktree + `":{"id":"RUN","machine":"m","actor":"a","started_at":"2026-11-09T00:00:00Z","held":{"x-1":{"sha":"aaa","phase":"held"}}},` +
		`"/elsewhere":{"id":"SIB","machine":"m","actor":"b","started_at":"2026-11-09T00:00:00Z","held":{"x-2":{"sha":"bbb","phase":"held"}}}}}`
	if err := os.WriteFile(path, []byte(older), 0o600); err != nil {
		t.Fatal(err)
	}

	r := open(t, root, Read)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"version": 7`) {
		t.Fatalf("opening must stamp the version:\n%s", b)
	}
	for id, sha := range map[string]string{"x-1": "aaa", "x-2": "bbb"} {
		if e, ok := r.Entry(id); !ok || e.SHA != sha {
			t.Fatalf("stamping must keep every run's holds: %s = %+v, %v\n%s", id, e, ok, b)
		}
	}

	if err := os.WriteFile(path, []byte(older), 0o600); err != nil {
		t.Fatal(err)
	}
	w := open(t, root, Write)
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), `"version": 7`) {
		t.Fatalf("a write open must stamp the version too:\n%s", b)
	}
	w.Close()

	// write always indents, so a rewrite of this compact file would show.
	current := `{"version":7,"runs":{"` + s.worktree + `":{"id":"RUN","machine":"m","actor":"a","started_at":"2026-11-09T00:00:00Z"}}}`
	if err := os.WriteFile(path, []byte(current), 0o600); err != nil {
		t.Fatal(err)
	}
	open(t, root, Read)
	if b, err := os.ReadFile(path); err != nil || string(b) != current {
		t.Fatalf("a file already at this version must not be rewritten: %v\n%s", err, b)
	}
}

// Stamping is best-effort for a read-only command: one that cannot take the
// state lock still reads the file, and a later command stamps it (bops-j9k).
// The other process's lock is left alone.
func TestReadOpenSkipsTheStampWhenTheLockIsBusy(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	path := firstOrEmpty(stateFiles(t, stateHome))
	older := `{"version":2,"runs":{"` + s.worktree + `":{"id":"RUN","machine":"m","actor":"a","started_at":"2026-11-09T00:00:00Z","held":{"x-1":{"sha":"aaa","phase":"held"}}}}}`
	if err := os.WriteFile(path, []byte(older), 0o600); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(filepath.Dir(path), "lock")
	if err := os.WriteFile(lock, []byte("other\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Under the full wait: the stamp must not spend a command's budget on a
	// lock another process (a crashed one, say) holds.
	start := time.Now()
	r, err := Open(root, Read)
	if took := time.Since(start); took > lockWait/2 { // gstack-timing-ok: bound is half the 30 s wait the stamp must not take
		t.Fatalf("a read waited %v for the stamp's lock", took)
	}
	if err != nil {
		t.Fatalf("a read must not fail for want of the stamp: %v", err)
	}
	if e, ok := r.Entry("x-1"); !ok || e.SHA != "aaa" {
		t.Fatalf("the read must still see the file: %+v, %v", e, ok)
	}
	if b, _ := os.ReadFile(path); string(b) != older {
		t.Fatalf("the file must be left for a later command to stamp:\n%s", b)
	}
	if b, _ := os.ReadFile(lock); string(b) != "other\n" {
		t.Fatalf("another process's lock must be left alone: %q", b)
	}
}

// A read-only command in a state directory it cannot write still reads, and
// leaves the file for a later command to stamp (bops-j9k).
func TestReadOpenSkipsTheStampWhenTheDirIsReadOnly(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions that bind the caller")
	}
	root, stateHome := repo(t)
	s := open(t, root, Read)
	path := firstOrEmpty(stateFiles(t, stateHome))
	older := `{"version":2,"runs":{"` + s.worktree + `":{"id":"RUN","machine":"m","actor":"a","started_at":"2026-11-09T00:00:00Z","held":{"x-1":{"sha":"aaa","phase":"held"}}}}}`
	if err := os.WriteFile(path, []byte(older), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	r, err := Open(root, Read)
	if err != nil {
		t.Fatalf("a read must not fail for want of the stamp: %v", err)
	}
	if e, ok := r.Entry("x-1"); !ok || e.SHA != "aaa" {
		t.Fatalf("the read must still see the file: %+v, %v", e, ok)
	}
	if b, _ := os.ReadFile(path); string(b) != older {
		t.Fatalf("the file must be left for a later command to stamp:\n%s", b)
	}
}

// The stamp writes the run's stored actor, not this process's BEADS_ACTOR,
// which names who is acting now and is never saved by a read.
func TestStampKeepsTheStoredActor(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	path := firstOrEmpty(stateFiles(t, stateHome))
	older := `{"version":2,"runs":{"` + s.worktree + `":{"id":"RUN","machine":"m","actor":"stored","started_at":"2026-11-09T00:00:00Z"}}}`
	if err := os.WriteFile(path, []byte(older), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEADS_ACTOR", "someone-else")

	r := open(t, root, Read)
	if r.run.Actor != "someone-else" {
		t.Fatalf("this process acts as BEADS_ACTOR: %q", r.run.Actor)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"version": 7`) || !strings.Contains(string(b), `"actor": "stored"`) || strings.Contains(string(b), "someone-else") {
		t.Fatalf("the stamp must keep the stored actor:\n%s", b)
	}
}

// A read-only stamp whose lock it took but whose write fails still reads,
// leaves the file as it was and lets go of the lock (bops-mx0).
func TestReadOpenSkipsTheStampWhenTheWriteFails(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	path := firstOrEmpty(stateFiles(t, stateHome))
	older := `{"version":2,"runs":{"` + s.worktree + `":{"id":"RUN","machine":"m","actor":"a","started_at":"2026-11-09T00:00:00Z","held":{"x-1":{"sha":"aaa","phase":"held"}}}}}`
	if err := os.WriteFile(path, []byte(older), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path+".tmp", 0o700); err != nil { // write's temp file cannot be created
		t.Fatal(err)
	}

	r, err := Open(root, Read)
	if err != nil {
		t.Fatalf("a read must not fail for want of the stamp: %v", err)
	}
	if e, ok := r.Entry("x-1"); !ok || e.SHA != "aaa" {
		t.Fatalf("the read must still see the file: %+v, %v", e, ok)
	}
	if b, _ := os.ReadFile(path); string(b) != older {
		t.Fatalf("the file must be left for a later command to stamp:\n%s", b)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "lock")); !os.IsNotExist(err) {
		t.Fatalf("the stamp must let go of the lock: %v", err)
	}
}

// The stamp's re-read under the lock still refuses a file a newer bops wrote
// since Open's first read, and lets go of the lock (bops-mx0).
func TestStampRefusesANewerFileOnReRead(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	path := firstOrEmpty(stateFiles(t, stateHome))
	if err := os.WriteFile(path, []byte(`{"version":99,"runs":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s.st.Version = 2 // as Open's first read found it

	if err := s.stamp(Read); err == nil || !strings.Contains(err.Error(), "upgrade it") {
		t.Fatalf("a newer file must be refused: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "lock")); !os.IsNotExist(err) {
		t.Fatalf("the stamp must let go of the lock: %v", err)
	}
}

// A state file gone by the stamp's re-read is not recreated, empty, by a
// read-only command (bops-mx0).
func TestStampDoesNotRecreateAVanishedFile(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	path := firstOrEmpty(stateFiles(t, stateHome))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	s.st.Version = 2
	run := s.run

	if err := s.stamp(Read); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		b, _ := os.ReadFile(path)
		t.Fatalf("the stamp must not write a file it no longer finds:\n%s", b)
	}
	if s.run != run {
		t.Fatal("the store must keep handing out its run")
	}
}

// A stamp whose re-read lacks this worktree's run keeps the run it hands out
// and does not write it back; the next write that needs it does (bops-mx0).
func TestStampKeepsItsRunWhenTheReReadLacksIt(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	path := firstOrEmpty(stateFiles(t, stateHome))
	older := `{"version":2,"runs":{"/elsewhere":{"id":"SIB","machine":"m","actor":"b","started_at":"2026-11-09T00:00:00Z"}}}`
	if err := os.WriteFile(path, []byte(older), 0o600); err != nil {
		t.Fatal(err)
	}
	s.st.Version = 2
	run := s.run

	if err := s.stamp(Read); err != nil {
		t.Fatal(err)
	}
	if s.run != run {
		t.Fatal("the store must keep handing out its run")
	}
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), `"version": 7`) || !strings.Contains(string(b), `"SIB"`) || strings.Contains(string(b), run.ID) {
		t.Fatalf("the stamp must write only what it re-read:\n%s", b)
	}
}

// A run with no stored actor is not given this process's actor by a read or
// a stamp; only the run this process hands out gets a default, in memory
// (bops-mx0).
func TestStampLeavesASiblingsEmptyActor(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	path := firstOrEmpty(stateFiles(t, stateHome))
	older := `{"version":2,"runs":{` +
		`"` + s.worktree + `":{"id":"RUN","machine":"m","started_at":"2026-11-09T00:00:00Z"},` +
		`"/elsewhere":{"id":"SIB","machine":"m","started_at":"2026-11-09T00:00:00Z"}}}`
	if err := os.WriteFile(path, []byte(older), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEADS_ACTOR", "someone-else")

	r := open(t, root, Read)
	if r.run.Actor != "someone-else" {
		t.Fatalf("this process acts as BEADS_ACTOR: %q", r.run.Actor)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"version": 7`) || strings.Contains(string(b), "someone-else") {
		t.Fatalf("the stamp must not save this process's actor on any run:\n%s", b)
	}
}

// With no BEADS_ACTOR, a run recorded without an actor is handed out as the
// git user, and only that run is saved with it; a sibling's stays as stored
// (bops-mx0). A claim ref must never carry an empty actor.
func TestOpenDefaultsOnlyItsOwnEmptyActor(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	path := firstOrEmpty(stateFiles(t, stateHome))
	stored := `{"version":7,"runs":{` +
		`"` + s.worktree + `":{"id":"RUN","machine":"m","started_at":"2026-11-09T00:00:00Z"},` +
		`"/elsewhere":{"id":"SIB","machine":"m","started_at":"2026-11-09T00:00:00Z"}}}`
	if err := os.WriteFile(path, []byte(stored), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEADS_ACTOR", "")
	want := Actor()
	if want == "" {
		t.Fatal("Actor() must never be empty")
	}

	w := open(t, root, Write)
	if w.Run().Actor != want {
		t.Fatalf("this run must default to Actor() %q: %q", want, w.Run().Actor)
	}
	if err := w.write(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(b), `"actor": `+strconv.Quote(want)) != 1 {
		t.Fatalf("only this run may be saved with the default actor:\n%s", b)
	}
}

// Two processes that both find events.jsonl full must not both rotate it:
// the second would move the first's fresh file over events.jsonl.1 and lose
// the old copy. Rotation re-checks the size under its own lock (bops-qef).
func TestLogRotationKeepsTheOldCopyWhenTwoRotateAtOnce(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	path := filepath.Join(s.dir, "events.jsonl")
	old := strings.Repeat(`{"step":"OLD"}`+"\n", eventsMax/15+1)
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	// The first Log has seen the file full; before it rotates, another
	// process rotates and appends.
	raced := false
	beforeRotate = func() {
		if raced {
			return
		}
		raced = true
		s.Log(Event{Step: "OTHER"})
	}
	t.Cleanup(func() { beforeRotate = func() {} })

	s.Log(Event{Step: "MINE"})

	b, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"OLD"`) {
		t.Fatalf("the old copy was lost; events.jsonl.1 holds %d bytes: %.200s", len(b), b)
	}
	cur, _ := os.ReadFile(path)
	if !strings.Contains(string(cur), "OTHER") || !strings.Contains(string(cur), "MINE") {
		t.Fatalf("both new lines belong in events.jsonl:\n%s", cur)
	}
}

// A rotation another process is in the middle of is left to it: Log appends
// and does not wait (bops-qef).
func TestLogSkipsARotationAnotherProcessHolds(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	path := filepath.Join(s.dir, "events.jsonl")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", eventsMax)), 0o600); err != nil {
		t.Fatal(err)
	}
	release, err := lockFile(filepath.Join(s.dir, "events.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	s.Log(Event{Step: "MINE"})
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf("a rotation another process holds must be left to it: %v", err)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "MINE") {
		t.Fatal("the line must still be appended")
	}
}

// A rotation lock that cannot be taken for any reason but another holder
// (here a directory where events.lock should be) still rotates, unserialized
// as before, rather than let events.jsonl grow without end (bops-qef).
func TestLogRotatesWhenItsLockCannotBeTaken(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	path := filepath.Join(s.dir, "events.jsonl")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", eventsMax)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(s.dir, "events.lock"), 0o700); err != nil {
		t.Fatal(err)
	}

	s.Log(Event{Step: "MINE"})
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("a lock that cannot be taken must not stop rotation: %v", err)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "MINE") || len(b) > 1000 {
		t.Fatalf("the line belongs in a fresh events.jsonl: %d bytes", len(b))
	}
}

// BOPS_RUN gives a command a run of its own in a worktree, apart from the
// worktree's run, and the same name finds the same run again (bops-4ez).
func TestNamedRunIsApartFromItsWorktreesRun(t *testing.T) {
	root, _ := repo(t)
	own := open(t, root, Write)
	own.Run().Hold("hand-1")
	if err := own.Save(); err != nil {
		t.Fatal(err)
	}
	own.Close()

	t.Setenv("BOPS_RUN", "bead-loop")
	named := open(t, root, Write)
	if named.Run().ID == own.Run().ID || named.Run().Name != "bead-loop" {
		t.Fatalf("BOPS_RUN must name a run of its own: %+v, worktree's is %s", named.Run(), own.Run().ID)
	}
	if named.Worktree() != own.Worktree() {
		t.Fatalf("a named run belongs to its worktree: %s, want %s", named.Worktree(), own.Worktree())
	}
	if _, ok := named.Run().Held["hand-1"]; ok {
		t.Fatal("a named run must not hold the worktree run's beads")
	}
	named.Run().Hold("loop-1")
	if err := named.Save(); err != nil {
		t.Fatal(err)
	}
	named.Close()

	if again := open(t, root, Read); again.Run().ID != named.Run().ID {
		t.Fatalf("the same BOPS_RUN must find the same run: %s, want %s", again.Run().ID, named.Run().ID)
	}
	t.Setenv("BOPS_RUN", "")
	s := open(t, root, Read)
	if s.Run().ID != own.Run().ID {
		t.Fatalf("unset, a command is the worktree's run: %s, want %s", s.Run().ID, own.Run().ID)
	}
	runs := map[string]string{}
	for _, h := range s.Holds() {
		if h.Stranded {
			t.Errorf("a live worktree's named run is not stranded: %+v", h)
		}
		runs[h.ID] = h.Run
	}
	if runs["hand-1"] != own.Run().ID || runs["loop-1"] != named.Run().ID {
		t.Fatalf("holds = %v", runs)
	}
}

func TestBadRunNameIsRefused(t *testing.T) {
	root, _ := repo(t)
	for _, bad := range []string{"-x", "a/b", "a b", "#run=x", strings.Repeat("a", 65)} {
		t.Setenv("BOPS_RUN", bad)
		if s, err := Open(root, Read); err == nil {
			s.Close()
			t.Errorf("BOPS_RUN %q was accepted", bad)
		}
	}
}

// A worktree whose root contains the run separator would have its own run's
// key read back as a named run of the prefix, and its live holds as stranded,
// so run state refuses to open there, in every mode, and records nothing
// (bops-1tym).
func TestWorktreeRootWithRunSeparatorIsRefused(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Write)
	s.Run().Hold("own-1")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	before, err := os.ReadFile(stateFiles(t, stateHome)[0])
	if err != nil {
		t.Fatal(err)
	}

	wt := filepath.Join(filepath.Dir(root), "wt#run=x")
	git(t, root, "worktree", "add", "-q", wt, "-b", "wt-sep")
	for _, name := range []string{"", "loop"} {
		t.Setenv("BOPS_RUN", name)
		for _, mode := range []Mode{Read, Write, ReadOnly} {
			bad, err := Open(wt, mode)
			if err == nil {
				bad.Close()
				t.Fatalf("BOPS_RUN %q, mode %d: run state opened in a worktree whose root contains %q", name, mode, runSep)
			}
			// The root as git prints it, which may differ from wt by a
			// symlinked temp dir, so match its last element.
			if !strings.Contains(err.Error(), runSep) || !strings.Contains(err.Error(), "wt#run=x") || !strings.Contains(err.Error(), "bops doctor") {
				t.Errorf("the refusal must name the problem and the root: %v", err)
			}
		}
	}
	t.Setenv("BOPS_RUN", "")

	after, err := os.ReadFile(stateFiles(t, stateHome)[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Errorf("a refused open must not write the state file:\nbefore %s\nafter  %s", before, after)
	}
	for _, h := range open(t, root, Read).Holds() {
		if h.Stranded || h.Worktree != s.Worktree() {
			t.Errorf("no hold may be keyed under the refused root or read stranded: %+v", h)
		}
	}
}

// A named run whose worktree is removed is stranded like any other, and
// pruned once it holds nothing.
func TestNamedRunOfARemovedWorktreeIsStranded(t *testing.T) {
	root, stateHome := repo(t)
	wt := worktree(t, root, "wt")
	t.Setenv("BOPS_RUN", "loop")
	s := open(t, wt, Write)
	s.Run().Hold("x-1")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	git(t, root, "worktree", "remove", "--force", wt)

	t.Setenv("BOPS_RUN", "")
	s = open(t, root, Write)
	if holds := s.Holds(); len(holds) != 1 || !holds[0].Stranded {
		t.Fatalf("want one stranded hold, got %+v", holds)
	}
	s.DropHold("x-1")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	b, err := os.ReadFile(stateFiles(t, stateHome)[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "#run=loop") {
		t.Errorf("an empty named run of a removed worktree must be pruned:\n%s", b)
	}
}

func TestDropOfAHoldWithItsDisplayOwedRecordsItsClaimID(t *testing.T) {
	r := &Run{Held: Held{
		"x-1": {Phase: PhaseHeld, Claim: "aaa", LedgerPending: true},
		"x-2": {Phase: PhaseHeld, Claim: "bbb"},
		"x-3": {Phase: PhaseHeld, LedgerPending: true},
	}}
	for _, id := range []string{"x-1", "x-2", "x-3"} {
		r.Drop(id)
	}
	if r.Unwritten["x-1"] != "aaa" {
		t.Errorf("x-1: want its claim id recorded: %v", r.Unwritten)
	}
	if len(r.Unwritten) != 1 {
		t.Errorf("a hold with its display whole, or no claim id, records nothing: %v", r.Unwritten)
	}
}

// A version 4 file, the last before named runs, loads with its holds and is
// stamped at the current version, which a bops that knows no named run refuses.
func TestVersionFourStateLoadsAndIsStamped(t *testing.T) {
	root, stateHome := repo(t)
	s := open(t, root, Read)
	path := firstOrEmpty(stateFiles(t, stateHome))
	v4 := `{"version":4,"runs":{"` + s.worktree + `":{"id":"RUN","machine":"m","actor":"a","started_at":"2026-11-09T00:00:00Z","held":{"x-1":{"sha":"aaa","phase":"held"}}}}}`
	if err := os.WriteFile(path, []byte(v4), 0o600); err != nil {
		t.Fatal(err)
	}
	w := open(t, root, Write)
	if w.Run().ID != "RUN" {
		t.Fatalf("the worktree's run must be the stored one: %+v", w.Run())
	}
	if e, ok := w.Entry("x-1"); !ok || e.SHA != "aaa" {
		t.Fatalf("hold lost: %+v %v", e, ok)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), `"version": 7`) {
		t.Fatalf("not stamped:\n%s", b)
	}
}

// A done release's write-ahead survives the confirmed write of its landing,
// marks nothing pending, and goes when the hold is released another way.
func TestSetReleaseIntentSurvivesConfirm(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	if err := s.SetReleaseIntent("x-1", "run-a", "op-a"); err == nil {
		t.Error("recorded a release on a bead no run holds")
	}
	if err := s.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetReleaseIntent("x-1", "run-a", "op-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmLanding("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if e, _ := open(t, root, Read).Entry("x-1"); e.Given() || e.LedgerPending || e.SHA != "bbb" || e.ReleaseRun != "run-a" || e.ReleaseOp != "op-a" || e.ReleaseSHA != "aaa" {
		t.Fatalf("reopened entry = %+v; want the write-ahead kept with the sha it was written over, nothing pending", e)
	}
	if err := s.SetReleasePending("x-1", true); err != nil {
		t.Fatal(err)
	}
	// It records its own release instead: the hold's run and sha, no op
	// (bops-1005).
	if e, _ := open(t, root, Read).Entry("x-1"); !e.ReleasePending || e.ReleaseOp != "" || e.ReleaseRun != s.Run().ID || e.ReleaseSHA != "bbb" {
		t.Fatalf("entry = %+v; a release that is not done records no done release", e)
	}
	// A ref delete of a hold not given (a release that is not done) drops it too.
	if err := s.Confirm("x-2", "ccc"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetReleaseIntent("x-2", "run-a", "op-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.IntendDelete("x-2", "ccc"); err != nil {
		t.Fatal(err)
	}
	if e, _ := open(t, root, Read).Entry("x-2"); !e.DeletePending || e.ReleaseRun != "" || e.ReleaseOp != "" || e.ReleaseSHA != "" {
		t.Fatalf("entry = %+v; a delete records no done release", e)
	}
	// A hold already owed keeps the release it records.
	if err := s.SetReleaseOwed("x-1", "run-b", "op-b"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetReleasePending("x-1", true); err != nil {
		t.Fatal(err)
	}
	if e, _ := open(t, root, Read).Entry("x-1"); !e.ReleasePending || !e.LedgerPending || e.ReleaseRun != "run-b" || e.ReleaseOp != "op-b" || e.ReleaseSHA != "" {
		t.Fatalf("entry = %+v; want the owed release kept, tied to no sha", e)
	}
}

// A confirmed write that is not a landing (a takeover's held claim, a
// refresh) drops a done release's write-ahead even over the sha it was
// recorded over (bops-bs4m).
func TestReleaseIntentGoesWithANonLandingWrite(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	for _, step := range []func() error{
		func() error { return s.Confirm("x-1", "aaa") },
		func() error { return s.SetReleaseIntent("x-1", "run-a", "op-a") },
		func() error { return s.Confirm("x-1", "bbb") }, // a takeover over aaa
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	if e, _ := open(t, root, Read).Entry("x-1"); e.SHA != "bbb" || e.ReleaseRun != "" || e.ReleaseOp != "" || e.ReleaseSHA != "" {
		t.Fatalf("entry = %+v; want the write-ahead dropped by a write that is not a landing", e)
	}
}

// A done release's write-ahead is its landing's only: a confirmed write over
// a later sha than the one it was recorded over drops it, as does one over a
// record with no sha (a bops before release_sha dropped it).
func TestReleaseIntentGoesWithAWriteNotOverItsSHA(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	for _, step := range []func() error{
		func() error { return s.Confirm("x-1", "aaa") },
		func() error { return s.SetReleaseIntent("x-1", "run-a", "op-a") },
		func() error { return s.ConfirmLanding("x-1", "bbb") }, // its landing
		func() error { return s.ConfirmLanding("x-1", "ccc") }, // a later write
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	if e, _ := open(t, root, Read).Entry("x-1"); e.ReleaseRun != "" || e.ReleaseOp != "" || e.ReleaseSHA != "" {
		t.Fatalf("entry = %+v; want the write-ahead dropped by a write over a later sha", e)
	}
	// A landing that never landed (Abandon) leaves the record over the
	// hold's own sha, which no landing has replaced.
	if err := s.SetReleaseIntent("x-1", "run-a", "op-a"); err != nil {
		t.Fatal(err)
	}
	if err := s.Intend("x-1", "lll"); err != nil {
		t.Fatal(err)
	}
	if err := s.Abandon("x-1"); err != nil {
		t.Fatal(err)
	}
	if e, _ := open(t, root, Read).Entry("x-1"); e.SHA != "ccc" || e.Intended != "" || e.ReleaseRun != "run-a" || e.ReleaseSHA != "ccc" {
		t.Fatalf("entry = %+v; want the record kept over the unchanged sha", e)
	}
	if err := s.SetReleaseIntent("x-1", "run-a", "op-a"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(s.dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"release_sha": "ccc"`) {
		t.Fatalf("release_sha not written:\n%s", b)
	}
	// What a bops before release_sha leaves: the record without its sha.
	if err := os.WriteFile(filepath.Join(s.dir, "state.json"), []byte(strings.Replace(string(b), `"release_sha": "ccc"`, `"release_sha": ""`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Confirm("x-1", "ddd"); err != nil {
		t.Fatal(err)
	}
	if e, _ := open(t, root, Read).Entry("x-1"); e.ReleaseRun != "" || e.ReleaseOp != "" {
		t.Fatalf("entry = %+v; want a record with no sha dropped", e)
	}
}

// IsID accepts every id NewID writes and nothing else of another shape.
func TestIsIDAcceptsExactlyNewIDsShape(t *testing.T) {
	for range 100 {
		if id := NewID(); !IsID(id) {
			t.Fatalf("IsID(%q) = false for a NewID", id)
		}
	}
	for _, s := range []string{
		"",
		"zzz",
		"01M8G1K10KYXH1EB0J8MTVJ29",   // 25
		"01M8G1K10KYXH1EB0J8MTVJ2955", // 27
		"01m8g1k10kyxh1eb0j8mtvj295",  // lowercase
		"81M8G1K10KYXH1EB0J8MTVJ295",  // top bits set
		"01M8G1K10KYXH1EB0J8MTVJ29U",  // U is not in the alphabet
		"01M8G1K10KYXH1EB0J8MTVJ29I",
		"01M8G1K10KYXH1EB0J8MTVJ29-",
	} {
		if IsID(s) {
			t.Errorf("IsID(%q) = true", s)
		}
	}
	if !IsID("7ZZZZZZZZZZZZZZZZZZZZZZZZZ") || !IsID("00000000000000000000000000") {
		t.Error("IsID refuses the bounds of the id range")
	}
}

// A hold's claim id is recorded once and kept: a retry reads it back, a
// refresh (renew, note), another worktree settling the hold and a release
// owed keep it, so the owed
// display can be matched to it. A confirmed write that starts a new claim
// over a given hold clears it, and a bead not held gets none.
func TestClaimNonceIsKeptWithItsHoldAndClearedByANewClaim(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	if n, err := s.ClaimNonce("x-1", s.Run().ID); err != nil || n != "" {
		t.Fatalf("a bead not held got %q, %v", n, err)
	}
	if err := s.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ClaimNonce("x-1", "other-run"); err != nil || n != "" {
		t.Fatalf("another run's claim got %q, %v", n, err)
	}
	first, err := s.ClaimNonce("x-1", s.Run().ID)
	if err != nil || len(first) != 12 {
		t.Fatalf("%q, %v", first, err)
	}
	if again, _ := s.ClaimNonce("x-1", s.Run().ID); again != first {
		t.Fatalf("retry got %q, want %q", again, first)
	}
	if err := s.Confirm("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	// Another run of the clone settling the hold (sync adopting its landing
	// push, say) writes into it and keeps its claim id.
	t.Setenv("BOPS_RUN", "other")
	other := open(t, root, Read)
	t.Setenv("BOPS_RUN", "")
	if err := other.Confirm("x-1", "bbc"); err != nil {
		t.Fatal(err)
	}
	if n, err := other.ClaimNonce("x-1", other.Run().ID); err != nil || n != "" {
		t.Fatalf("another run got the hold's claim id: %q, %v", n, err)
	}
	if err := s.SetReleaseOwed("x-1", "", ""); err != nil {
		t.Fatal(err)
	}
	if e, _ := open(t, root, Read).Entry("x-1"); e.Claim != first {
		t.Fatalf("reopened entry = %+v; want claim %q", e, first)
	}
	if err := s.Confirm("x-1", "ccc"); err != nil { // a new claim over the given hold
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-1"); e.Claim != "" {
		t.Fatalf("a new claim kept the old claim id: %+v", e)
	}
}

// IDTime reads back the millisecond NewID wrote into an id, and is not ok for
// a string of another shape.
func TestIDTimeReadsNewIDsTime(t *testing.T) {
	before := time.Now().Truncate(time.Millisecond)
	id := NewID()
	after := time.Now()
	got, ok := IDTime(id)
	if !ok || got.Before(before) || got.After(after) {
		t.Fatalf("IDTime(%q) = %v, %v; want between %v and %v", id, got, ok, before, after)
	}
	if got, ok := IDTime("00000000000000000000000000"); !ok || got.UnixMilli() != 0 {
		t.Errorf("IDTime of the zero id = %v, %v", got, ok)
	}
	if got, ok := IDTime("7ZZZZZZZZZZZZZZZZZZZZZZZZZ"); !ok || got.UnixMilli() != 1<<48-1 {
		t.Errorf("IDTime of the largest id = %v (%d ms), %v", got, got.UnixMilli(), ok)
	}
	for _, s := range []string{"", "zzz", "81M8G1K10KYXH1EB0J8MTVJ295", "01m8g1k10kyxh1eb0j8mtvj295"} {
		if _, ok := IDTime(s); ok {
			t.Errorf("IDTime(%q) ok", s)
		}
	}
}

// A ReadOnly open, a bops older than min_bops reading, never writes the
// state file: it records no new run, stamps no older file, and refuses every
// later write, so the file stays byte-identical and keeps fields this bops
// would not know. With no file it creates none.
func TestReadOnlyOpenNeverWritesTheStateFile(t *testing.T) {
	root, stateHome := repo(t)
	r := open(t, root, ReadOnly)
	if r.Run() == nil || r.Run().ID == "" {
		t.Fatal("a ReadOnly open must still hand out a run")
	}
	if files := stateFiles(t, stateHome); len(files) != 0 {
		t.Fatalf("a ReadOnly open with no state file created %v", files)
	}

	open(t, root, Read)
	path := firstOrEmpty(stateFiles(t, stateHome))
	// An older version, no run for this worktree, and a field this bops
	// does not know: each would make a Read open rewrite the file.
	older := `{"version":5,"runs":{"/elsewhere":{"id":"SIB","machine":"m","actor":"b","started_at":"2026-11-09T00:00:00Z","held":{"x-2":{"sha":"bbb","phase":"held","from_a_newer_bops":"keep"}}}}}`
	if err := os.WriteFile(path, []byte(older), 0o600); err != nil {
		t.Fatal(err)
	}
	r = open(t, root, ReadOnly)
	if e, ok := r.Entry("x-2"); !ok || e.SHA != "bbb" {
		t.Fatalf("a ReadOnly open must still read the file: %+v, %v", e, ok)
	}
	for name, err := range map[string]error{
		"SetLedgerPending": r.SetLedgerPending("x-2", true),
		"Drop":             r.Drop("x-2"),
		"Intend":           r.Intend("x-3", "ccc"),
	} {
		if !errors.Is(err, ErrReadOnly) {
			t.Errorf("%s on a ReadOnly store: %v, want ErrReadOnly", name, err)
		}
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != older {
		t.Fatalf("a ReadOnly open must leave the file byte-identical: %v\n%s", err, b)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(path), "lock")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a ReadOnly open must leave no state lock: %v", err)
	}
}

// With two runs of a clone holding the same bead at different shas,
// IntendDelete and DropAt act only on the hold at the sha named (confirmed
// or intended), from any worktree; a sha no hold is at changes nothing.
func TestDeleteMarksAndDropsOnlyTheHoldAtItsSHA(t *testing.T) {
	root, _ := repo(t)
	a := open(t, worktree(t, root, "a"), Read)
	if err := a.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	b := open(t, worktree(t, root, "b"), Write)
	b.Run().put("x-1", Entry{Phase: PhaseHeld, SHA: "bbb", Intended: "ccc"})
	if err := b.Save(); err != nil {
		t.Fatal(err)
	}
	b.Close()
	runA, runB := a.Run().ID, b.Run().ID
	byRun := func() map[string]Entry {
		t.Helper()
		out := map[string]Entry{}
		for _, h := range open(t, root, Read).Holds() {
			out[h.Run] = h.Entry
		}
		return out
	}

	m := open(t, root, Read)
	if err := m.IntendDelete("x-1", "zzz"); err != nil {
		t.Fatal(err)
	}
	if err := m.DropAt("x-1", "zzz"); err != nil {
		t.Fatal(err)
	}
	if h := byRun(); len(h) != 2 || h[runA].DeletePending || h[runB].DeletePending {
		t.Fatalf("holds = %+v; a sha no hold is at changes nothing", h)
	}
	// Run b's hold is confirmed at bbb with a write to ccc in flight: a
	// delete leased on either sha neither marks nor (at bbb) drops it.
	for _, sha := range []string{"bbb", "ccc"} {
		if err := m.IntendDelete("x-1", sha); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.DropAt("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if h := byRun(); len(h) != 2 || h[runA].DeletePending || h[runB].DeletePending {
		t.Fatalf("holds = %+v; a hold with another write in flight is not at its confirmed sha, nor marked for the one it intends", h)
	}
	if err := m.IntendDelete("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if h := byRun(); !h[runA].DeletePending || h[runB].DeletePending {
		t.Fatalf("holds = %+v; want only run a's hold delete pending", h)
	}
	if err := m.DropAt("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if h := byRun(); len(h) != 1 || h[runB].SHA != "bbb" || h[runB].DeletePending {
		t.Fatalf("holds = %+v; want run b's hold only, unmarked", h)
	}
	if err := m.DropAt("x-1", "ccc"); err != nil { // its intended value
		t.Fatal(err)
	}
	if h := byRun(); len(h) != 0 {
		t.Fatalf("holds = %+v; a hold intending the sha goes too", h)
	}
}

// A hold's claim time is stamped when its first ref write is journaled,
// carried through the claim's later writes, stamped again by a new claim over
// a given hold when that write is journaled, and read back only while it is
// tied to the hold's sha.
func TestClaimTimeIsStampedByTheClaimAndKeptByItsWrites(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	claim := time.Date(2026, 12, 1, 9, 30, 15, 500, time.UTC)
	s.Now = func() time.Time { return claim }
	if err := s.Intend("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-1"); !e.ClaimTime().IsZero() {
		t.Fatalf("a write in flight has a claim time: %+v", e)
	}
	s.Now = func() time.Time { return claim.Add(time.Hour) } // the push confirmed later, or adopted by sync
	if err := s.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	want := claim.Truncate(time.Second)
	if e, _ := s.Entry("x-1"); !e.ClaimTime().Equal(want) {
		t.Fatalf("after the claim: %+v", e)
	}
	// A refresh keeps the claim's time.
	s.Now = func() time.Time { return claim.Add(2 * time.Hour) }
	if err := s.Intend("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if err := s.Confirm("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if e, _ := open(t, root, Read).Entry("x-1"); !e.ClaimTime().Equal(want) || e.ClaimedSHA != "bbb" {
		t.Fatalf("after a refresh, reopened: %+v", e)
	}
	// A new claim over the given hold takes the time its write was
	// journaled, not the confirm's (a sync adopting it later).
	if err := s.SetReleaseOwed("x-1", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Intend("x-1", "ccc"); err != nil {
		t.Fatal(err)
	}
	s.Now = func() time.Time { return claim.Add(5 * time.Hour) }
	if err := s.Confirm("x-1", "ccc"); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-1"); !e.ClaimTime().Equal(claim.Add(2 * time.Hour).Truncate(time.Second)) {
		t.Fatalf("a new claim over the given hold: %+v", e)
	}
	// A hold with no ref (lock.mode none) records none.
	if err := s.Confirm("x-2", ""); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-2"); e.ClaimedAt != "" || !e.ClaimTime().IsZero() {
		t.Fatalf("a hold with no ref: %+v", e)
	}
}

// A claim whose write was journaled with no stamp (by a bops before
// claimed_at), or a new claim over a given hold with none pending, is never
// stamped at confirm, which may be a sync adopting it hours later: its time
// is unknown.
func TestClaimTimeIsNotStampedAtConfirm(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Read)
	if err := s.update(func() { s.run.put("x-1", Entry{Phase: PhasePushing, Intended: "aaa"}) }); err != nil {
		t.Fatal(err)
	}
	if err := s.Confirm("x-1", "aaa"); err != nil { // Settle adopting it
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-1"); e.ClaimedAt != "" || !e.ClaimTime().IsZero() {
		t.Fatalf("an unstamped write adopted: %+v", e)
	}
	// A given hold whose new claim was journaled by a bops that does not
	// reset the stamp: the old claim's stamp is not this one's.
	if err := s.update(func() {
		s.run.put("x-2", Entry{Phase: PhaseHeld, SHA: "aaa", ReleasePending: true, Intended: "bbb", ClaimedAt: "2026-12-01T09:00:00Z", ClaimedSHA: "aaa"})
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Confirm("x-2", "bbb"); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-2"); e.ClaimedAt != "" || !e.ClaimTime().IsZero() {
		t.Fatalf("an old claim's stamp kept by a new claim: %+v", e)
	}
}

// A takeover by another run of this clone, which writes into the hold it
// takes, is a new claim: stamped when its write is journaled. Settle
// adopting a sibling run's own refresh carries the sibling's stamp.
func TestClaimTimeOfATakeoverByAnotherRun(t *testing.T) {
	root, _ := repo(t)
	a := open(t, root, Read)
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	a.Now = func() time.Time { return t0 }
	if err := a.Intend("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := a.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	// A refresh by a, which b's sync adopts.
	if err := a.Intend("x-1", "aab"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BOPS_RUN", "other")
	b := open(t, root, Read)
	t.Setenv("BOPS_RUN", "")
	b.Now = func() time.Time { return t0.Add(time.Hour) }
	if err := b.Confirm("x-1", "aab"); err != nil {
		t.Fatal(err)
	}
	if e, _ := b.Entry("x-1"); !e.ClaimTime().Equal(t0) || e.ClaimedSHA != "aab" {
		t.Fatalf("a sibling's refresh adopted: %+v", e)
	}
	// b takes the hold over: its own time.
	if err := b.Intend("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if err := b.Confirm("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if e, _ := b.Entry("x-1"); !e.ClaimTime().Equal(t0.Add(time.Hour)) || e.ClaimedSHA != "bbb" {
		t.Fatalf("takeover: %+v", e)
	}
}

// A write that did not land (Settle Kept), whether the claim's refresh, a
// takeover or a new claim over a given hold, leaves the standing claim's
// stamp as it was; a pending stamp is tied only to the write it was made
// for, never to another that lands.
func TestClaimTimeAfterAWriteThatDidNotLand(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	claimed := func(t *testing.T) (*Store, string) {
		root, _ := repo(t)
		s := open(t, root, Read)
		s.Now = func() time.Time { return t0 }
		if err := s.Intend("x-1", "aaa"); err != nil {
			t.Fatal(err)
		}
		if err := s.Confirm("x-1", "aaa"); err != nil {
			t.Fatal(err)
		}
		s.Now = func() time.Time { return t0.Add(time.Hour) }
		return s, root
	}
	t.Run("refresh", func(t *testing.T) {
		s, _ := claimed(t)
		if err := s.Intend("x-1", "bbb"); err != nil {
			t.Fatal(err)
		}
		if err := s.Abandon("x-1"); err != nil {
			t.Fatal(err)
		}
		if e, _ := s.Entry("x-1"); e.SHA != "aaa" || e.ClaimedSHA != "aaa" || !e.ClaimTime().Equal(t0) {
			t.Fatalf("%+v", e)
		}
	})
	t.Run("given", func(t *testing.T) {
		s, _ := claimed(t)
		if err := s.SetReleaseOwed("x-1", "", ""); err != nil {
			t.Fatal(err)
		}
		if err := s.Intend("x-1", "bbb"); err != nil {
			t.Fatal(err)
		}
		if err := s.Abandon("x-1"); err != nil {
			t.Fatal(err)
		}
		if e, _ := s.Entry("x-1"); !e.Given() || e.SHA != "aaa" || !e.ClaimTime().Equal(t0) || e.PendingClaimAt != "" {
			t.Fatalf("after the abandoned claim: %+v", e)
		}
		s.Now = func() time.Time { return t0.Add(2 * time.Hour) }
		if err := s.Intend("x-1", "ccc"); err != nil {
			t.Fatal(err)
		}
		if err := s.Confirm("x-1", "ccc"); err != nil {
			t.Fatal(err)
		}
		if e, _ := s.Entry("x-1"); !e.ClaimTime().Equal(t0.Add(2 * time.Hour)) {
			t.Fatalf("the next claim: %+v", e)
		}
	})
	t.Run("takeover", func(t *testing.T) {
		a, root := claimed(t)
		t.Setenv("BOPS_RUN", "other")
		b := open(t, root, Read)
		t.Setenv("BOPS_RUN", "")
		b.Now = a.Now
		if err := b.Intend("x-1", "bbb"); err != nil {
			t.Fatal(err)
		}
		if err := b.Abandon("x-1"); err != nil {
			t.Fatal(err)
		}
		if e, _ := b.Entry("x-1"); e.SHA != "aaa" || !e.ClaimTime().Equal(t0) || e.PendingClaimAt != "" {
			t.Fatalf("after the abandoned takeover: %+v", e)
		}
	})
	t.Run("a takeover's stamp not tied to the holder's own write", func(t *testing.T) {
		a, root := claimed(t)
		t.Setenv("BOPS_RUN", "other")
		b := open(t, root, Read)
		t.Setenv("BOPS_RUN", "")
		b.Now = a.Now
		if err := a.Intend("x-1", "aab"); err != nil { // the holder's own refresh
			t.Fatal(err)
		}
		if err := b.Intend("x-1", "bbb"); err != nil { // a takeover in flight beside it
			t.Fatal(err)
		}
		if err := a.Refresh(); err != nil {
			t.Fatal(err)
		}
		if err := a.Confirm("x-1", "aab"); err != nil { // the refresh won
			t.Fatal(err)
		}
		if e, _ := a.Entry("x-1"); !e.ClaimTime().Equal(t0) || e.PendingClaimAt != "" {
			t.Fatalf("the takeover's stamp tied to the holder's refresh: %+v", e)
		}
	})
	t.Run("unstamped and stale holds", func(t *testing.T) {
		root, _ := repo(t)
		s := open(t, root, Read)
		if err := s.update(func() {
			s.run.put("x-1", Entry{Phase: PhaseHeld, SHA: "aaa", Intended: "bbb"})
			s.run.put("x-2", Entry{Phase: PhaseHeld, SHA: "bbb", Intended: "ccc", ClaimedAt: "2026-12-01T09:00:00Z", ClaimedSHA: "aaa"})
		}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"x-1", "x-2"} {
			if err := s.Abandon(id); err != nil {
				t.Fatal(err)
			}
			if e, _ := s.Entry(id); e.Intended != "" || !e.ClaimTime().IsZero() {
				t.Errorf("%s: %+v", id, e)
			}
		}
		if e, _ := s.Entry("x-2"); e.ClaimedSHA != "aaa" {
			t.Errorf("a stale stamp changed: %+v", e)
		}
	})
	t.Run("a sibling's refresh that did not land", func(t *testing.T) {
		a, root := claimed(t)
		if err := a.Intend("x-1", "aab"); err != nil {
			t.Fatal(err)
		}
		t.Setenv("BOPS_RUN", "other")
		b := open(t, root, Read)
		t.Setenv("BOPS_RUN", "")
		if err := b.Abandon("x-1"); err != nil { // Settle Kept, from b's sync
			t.Fatal(err)
		}
		if e, _ := b.Entry("x-1"); e.SHA != "aaa" || e.ClaimedSHA != "aaa" || !e.ClaimTime().Equal(t0) {
			t.Fatalf("%+v", e)
		}
	})
	t.Run("a pending stamp left by an older bops", func(t *testing.T) {
		// A new claim's pending stamp that a bops without it carried through
		// its adoption of that write and a later new claim is not the later
		// claim's.
		root, _ := repo(t)
		s := open(t, root, Read)
		if err := s.update(func() {
			s.run.put("x-1", Entry{Phase: PhaseHeld, SHA: "xxx", ReleasePending: true, Intended: "yyy", PendingClaimAt: "2026-12-01T09:00:00Z", PendingClaimSHA: "xxx"})
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.Confirm("x-1", "yyy"); err != nil {
			t.Fatal(err)
		}
		if e, _ := s.Entry("x-1"); e.ClaimedAt != "" || !e.ClaimTime().IsZero() || e.PendingClaimAt != "" {
			t.Fatalf("%+v", e)
		}
	})
}

// A stamp not tied to the hold's sha is stale (a bops that does not know
// claimed_sha wrote the hold last, maybe a new claim) and reads as unknown,
// as do a hold with no stamp and an unreadable one; a later write never
// revives a stale one.
func TestClaimTimeNotTiedToTheHoldsSHAIsUnknown(t *testing.T) {
	const at = "2026-12-01T09:00:00Z"
	for name, e := range map[string]Entry{
		"stale":      {Phase: PhaseHeld, SHA: "bbb", ClaimedAt: at, ClaimedSHA: "aaa"},
		"no sha":     {Phase: PhaseHeld, ClaimedAt: at},
		"no stamp":   {Phase: PhaseHeld, SHA: "aaa", ClaimedSHA: "aaa"},
		"unreadable": {Phase: PhaseHeld, SHA: "aaa", ClaimedAt: "yesterday", ClaimedSHA: "aaa"},
	} {
		if got := e.ClaimTime(); !got.IsZero() {
			t.Errorf("%s: ClaimTime = %v", name, got)
		}
	}
	root, _ := repo(t)
	s := open(t, root, Read)
	if err := s.Intend("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := s.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := s.update(func() { // as a bops without claimed_sha refreshing it
		e := s.run.Held["x-1"]
		e.SHA = "bbb"
		s.run.Held["x-1"] = e
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Confirm("x-1", "ccc"); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-1"); !e.ClaimTime().IsZero() || e.ClaimedSHA != "aaa" {
		t.Fatalf("a stale stamp revived: %+v", e)
	}
}

// A hold takes its claim id at Confirm; dropped with its display owed, the
// id is recorded and persisted in the run, and a new hold of the bead clears
// it (bops-k84i).
func TestUnwrittenClaimPersistsAndANewHoldClearsIt(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Write)
	defer s.Close()
	if err := s.Intend("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	if err := s.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	e, _ := s.Entry("x-1")
	if e.Claim == "" {
		t.Fatalf("a confirmed claim has its claim id: %+v", e)
	}
	if err := s.SetLedgerPending("x-1", true); err != nil {
		t.Fatal(err)
	}
	if err := s.Drop("x-1"); err != nil {
		t.Fatal(err)
	}
	if got := s.Run().Unwritten["x-1"]; got != e.Claim {
		t.Fatalf("unwritten = %q; want %q", got, e.Claim)
	}
	if got := open(t, root, Read).Run().Unwritten["x-1"]; got != e.Claim {
		t.Fatalf("not persisted: %q", got)
	}
	if err := s.Intend("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if err := s.Confirm("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if got := s.Run().Unwritten["x-1"]; got != "" {
		t.Errorf("a new hold must clear the marker: %q", got)
	}
	if got := open(t, root, Read).Run().Unwritten["x-1"]; got != "" {
		t.Errorf("the cleared marker is persisted: %q", got)
	}
}
