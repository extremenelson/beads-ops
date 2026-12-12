package intent_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// movedRun is a clone, under lock.mode none, in which a worktree's run holds
// x-1 and the worktree is then moved with git worktree move (or removed, when
// remove is set); run A, which holds nothing, is the clone's other worktree.
func movedRun(t *testing.T, remove bool) *offRig {
	t.Helper()
	bd := newBD()
	bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	dir, wts := withWorktrees(t, "wt-s")
	w, err := runstate.Open(wts[0], runstate.Write)
	if err != nil {
		t.Fatal(err)
	}
	w.Run().ID, w.Run().Actor, w.Run().Machine = "S", "tester", "box"
	w.Run().Held = runstate.Held{"x-1": {Phase: runstate.PhaseHeld, SHA: strings.Repeat("a", 40), Claim: "0a0b0c0d0e0f"}}
	if err := w.Save(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if remove {
		git(t, dir, "worktree", "remove", "--force", wts[0])
	} else {
		git(t, dir, "worktree", "move", wts[0], filepath.Join(t.TempDir(), "moved"))
	}
	s := openStore(t, dir, "A")
	r.env.Store, r.env.Run, r.env.Lock.Journal, r.store = s, s.Run(), s, s
	return r
}

// A hold whose worktree was moved is alive: release --drop-hold finds no
// stranded hold to drop and leaves it (bops-gmgf).
func TestDropHoldLeavesTheHoldOfAMovedWorktree(t *testing.T) {
	r := movedRun(t, false)
	out, err := intent.ReleaseDropHold(bg, r.env, "x-1", "abandoned", "")
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Detail, "does not hold") {
		t.Fatalf("drop-hold: %+v, %v", out, err)
	}
	if holds := holdsOf(t, r); len(holds) != 1 {
		t.Errorf("holds = %+v; want the moved worktree's hold kept", holds)
	}
}

// Sync lists no stranded hold for a moved worktree's run, and a removed
// worktree's still reads as one.
func TestSyncListsNoStrandedHoldForAMovedWorktree(t *testing.T) {
	out, err := intent.Sync(bg, movedRun(t, false).env, false)
	if err != nil || len(out.StrandedHolds) != 0 {
		t.Fatalf("sync after a move: %+v, %v", out, err)
	}
	out, err = intent.Sync(bg, movedRun(t, true).env, false)
	if err != nil || strings.Join(out.StrandedHolds, ",") != "x-1" {
		t.Fatalf("sync after a remove: %+v, %v", out, err)
	}
}
