package runstate

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// holdingWorktree adds a linked worktree to root (inside the test's temp
// directories) and has its run hold x-1.
func holdingWorktree(t *testing.T, root string) string {
	t.Helper()
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, root, "worktree", "add", "-q", wt, "-b", "wt")
	t.Setenv("BOPS_RUN", "")
	s, err := Open(wt, Write)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.Run().Hold("x-1")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	return wt
}

// holdOfX1 is the stranded flag of the one hold of x-1, read from the main
// checkout.
func holdOfX1(t *testing.T, root string) bool {
	t.Helper()
	s, err := Open(root, Read)
	if err != nil {
		t.Fatal(err)
	}
	var found, stranded bool
	for _, h := range s.Holds() {
		if h.ID == "x-1" {
			found, stranded = true, h.Stranded
		}
	}
	if !found {
		t.Fatal("x-1 is held by no run")
	}
	return stranded
}

func TestAHoldInAnIntactWorktreeIsNotStranded(t *testing.T) {
	root, _ := repo(t)
	holdingWorktree(t, root)
	if holdOfX1(t, root) {
		t.Error("a hold of a worktree that exists reads as stranded")
	}
}

// git worktree move takes the worktree off its old path and keeps it listed:
// its run is alive (bops-gmgf).
func TestAHoldOfAMovedWorktreeIsNotStranded(t *testing.T) {
	root, _ := repo(t)
	wt := holdingWorktree(t, root)
	moved := filepath.Join(t.TempDir(), "moved")
	git(t, root, "worktree", "move", wt, moved)
	if _, err := os.Stat(wt); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old path still there: %v", err)
	}
	if holdOfX1(t, root) {
		t.Error("a hold of a worktree git worktree move moved reads as stranded")
	}
}

// A run made before git_dir was recorded learns it when bops next runs in its
// worktree, so a later move is still seen.
func TestARunWithoutGitDirLearnsItWhereItRuns(t *testing.T) {
	root, _ := repo(t)
	wt := holdingWorktree(t, root)
	s, err := Open(wt, Write)
	if err != nil {
		t.Fatal(err)
	}
	s.Run().GitDir = "" // as an older bops left it
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(wt, Write) // bops runs there again
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	moved := filepath.Join(t.TempDir(), "moved")
	git(t, root, "worktree", "move", wt, moved)
	if holdOfX1(t, root) {
		t.Error("a hold of a moved worktree reads as stranded after bops ran there again")
	}
}

func TestAHoldOfARemovedWorktreeIsStranded(t *testing.T) {
	root, _ := repo(t)
	wt := holdingWorktree(t, root)
	git(t, root, "worktree", "remove", "--force", wt)
	if !holdOfX1(t, root) {
		t.Error("a hold of a worktree git worktree remove removed does not read as stranded")
	}
}

// rm -rf of a worktree leaves git listing it, marked prunable: it is gone.
func TestAHoldOfADeletedUnprunedWorktreeIsStranded(t *testing.T) {
	root, _ := repo(t)
	wt := holdingWorktree(t, root)
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	if !holdOfX1(t, root) {
		t.Error("a hold of a deleted worktree git has not pruned does not read as stranded")
	}
	git(t, root, "worktree", "prune")
	if !holdOfX1(t, root) {
		t.Error("a hold of a deleted, pruned worktree does not read as stranded")
	}
}

// A renamed parent directory leaves git listing the worktree at its old path,
// prunable, until git worktree repair: the worktree is not found, so its hold
// reads as stranded, and as live again once repaired.
func TestAHoldOfAWorktreeUnderARenamedParentFollowsGitsRecord(t *testing.T) {
	root, _ := repo(t)
	wt := holdingWorktree(t, root)
	parent := filepath.Dir(wt)
	renamed := parent + "-renamed"
	if err := os.Rename(parent, renamed); err != nil {
		t.Fatal(err)
	}
	if !holdOfX1(t, root) {
		t.Error("git lists the worktree at a path that is gone (prunable): its hold should read as stranded")
	}
	git(t, root, "worktree", "repair", filepath.Join(renamed, "wt"))
	if holdOfX1(t, root) {
		t.Error("a hold of a worktree git worktree repair found at its new path reads as stranded")
	}
}

// Where git worktree list fails, a hold whose path is gone is not stranded:
// the safe error is to keep a live run's hold.
func TestAHoldIsNotStrandedWhereGitCannotListWorktrees(t *testing.T) {
	root, _ := repo(t)
	wt := holdingWorktree(t, root)
	git(t, root, "worktree", "remove", "--force", wt)
	old := gitWorktreeList
	defer func() { gitWorktreeList = old }()
	gitWorktreeList = func(string) ([]byte, error) { return nil, errors.New("boom") }
	if holdOfX1(t, root) {
		t.Error("a hold reads as stranded though git worktree list failed")
	}
}

// git runs at most once per Store however often Holds is called, and a
// failure is warned of once, through the Store's Warn, not on standard error.
func TestWorktreeListRunsOncePerStoreAndWarnsThroughWarn(t *testing.T) {
	root, _ := repo(t)
	wt := holdingWorktree(t, root)
	git(t, root, "worktree", "remove", "--force", wt)
	old := gitWorktreeList
	defer func() { gitWorktreeList = old }()
	calls := 0
	gitWorktreeList = func(string) ([]byte, error) { calls++; return nil, errors.New("boom") }
	s, err := Open(root, Read)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var warned []string
	s.Warn = func(w string) { warned = append(warned, w) }
	for i := 0; i < 3; i++ {
		for _, h := range s.Holds() {
			if h.Stranded {
				t.Errorf("hold %s reads as stranded though git worktree list failed", h.ID)
			}
		}
	}
	if calls != 1 {
		t.Errorf("git worktree list ran %d times for one Store, want 1", calls)
	}
	if len(warned) != 1 || !strings.Contains(warned[0], "boom") {
		t.Errorf("warnings = %q, want one naming the failure", warned)
	}
}

// A git that does not return is cut off, and the hold is kept.
func TestAHungWorktreeListTimesOutAndKeepsTheHold(t *testing.T) {
	root, _ := repo(t)
	wt := holdingWorktree(t, root)
	git(t, root, "worktree", "remove", "--force", wt)
	s, err := Open(root, Read) // before the stub: Open runs git itself
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := worktreeListTimeout
	worktreeListTimeout = 200 * time.Millisecond
	defer func() { worktreeListTimeout = old }()
	var warned []string
	s.Warn = func(w string) { warned = append(warned, w) }
	start := time.Now()
	for _, h := range s.Holds() {
		if h.Stranded {
			t.Errorf("hold %s reads as stranded though git worktree list timed out", h.ID)
		}
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("Holds took %s with a hung git", d)
	}
	if len(warned) != 1 || !strings.Contains(warned[0], "timed out") {
		t.Errorf("warnings = %q, want one naming the timeout", warned)
	}
}

// A worktree made at a path an earlier one was removed from has a git
// directory of its own: its run records that one, not the removed worktree's.
func TestARunRefreshesAStaleGitDir(t *testing.T) {
	root, _ := repo(t)
	wt := holdingWorktree(t, root)
	s, err := Open(wt, Write)
	if err != nil {
		t.Fatal(err)
	}
	want := s.Run().GitDir
	s.Run().GitDir = filepath.Join(t.TempDir(), "gone")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(wt, Read)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.Run().GitDir; got != want {
		t.Errorf("git_dir = %q, want %q", got, want)
	}
}

// A locked worktree whose path is missing (media not mounted) is kept by git,
// so its run is alive: its hold is not stranded.
func TestAHoldOfALockedWorktreeWithAMissingPathIsNotStranded(t *testing.T) {
	root, _ := repo(t)
	wt := holdingWorktree(t, root)
	git(t, root, "worktree", "lock", wt)
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	if holdOfX1(t, root) {
		t.Error("a hold of a locked worktree whose path is missing reads as stranded")
	}
	git(t, root, "worktree", "unlock", wt)
	git(t, root, "worktree", "prune")
	if !holdOfX1(t, root) {
		t.Error("a hold of an unlocked, pruned worktree does not read as stranded")
	}
}

// A hook's GIT_DIR must not make git describe another repository, and a
// failure carries git's own message.
func TestWorktreeListIgnoresRepoEnvAndReportsStderr(t *testing.T) {
	root, _ := repo(t)
	other, _ := repo(t)
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	out, err := gitWorktreeList(root)
	if err != nil {
		t.Fatal(err)
	}
	first, _, _ := strings.Cut(string(out), "\n")
	if got := canonDir(strings.TrimPrefix(first, "worktree ")); got != canonDir(root) {
		t.Errorf("listing describes %s, want %s", got, canonDir(root))
	}
	_, err = gitWorktreeList(t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "not a git repository") {
		t.Errorf("err = %v, want git's own message", err)
	}
}

// A re-read of the state file (Refresh, taken by LockBead) keeps the git
// directory Open learned, and the next write persists it.
func TestRefreshKeepsTheGitDirOpenLearned(t *testing.T) {
	root, _ := repo(t)
	wt := holdingWorktree(t, root)
	s, err := Open(wt, Write)
	if err != nil {
		t.Fatal(err)
	}
	want := s.Run().GitDir
	s.Run().GitDir = ""
	if err := s.Save(); err != nil { // the file now has no git_dir, as an older bops left it
		t.Fatal(err)
	}
	s.Run().GitDir = want // Open's learning
	if err := s.Refresh(); err != nil {
		t.Fatal(err)
	}
	if got := s.Run().GitDir; got != want {
		t.Fatalf("git_dir after Refresh = %q, want %q", got, want)
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(wt, Read)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.Run().GitDir; got != want {
		t.Errorf("persisted git_dir = %q, want %q", got, want)
	}
}
