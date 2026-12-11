package intent_test

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// holdsByRun lists, by run, the holds of x-1 in the clone a's store reads
// afresh.
func holdsByRun(t *testing.T, a *rig) map[string]runstate.Entry {
	t.Helper()
	out := map[string]runstate.Entry{}
	for _, h := range openStore(t, a.dir, "A").Holds() {
		if h.ID == "x-1" {
			out[h.Run] = h.Entry
		}
	}
	return out
}

// Sync lists every hold of the clone, not the first of each bead: with a
// stranded worktree's hold of x-1 beside a live sibling's, which sorts first,
// the stranded one is listed too, once, and both holds are kept (bops-njg0).
func TestSyncSeesEachOfTwoHoldsOfOneBead(t *testing.T) {
	a, _, live := strandedBesideLiveRef(t)
	out, err := intent.Sync(bg, a.env, false)
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if !slices.Equal(out.StrandedHolds, []string{"x-1"}) {
		t.Errorf("stranded_holds = %q; want x-1 once", []string(out.StrandedHolds))
	}
	if h := holdsByRun(t, a); len(h) != 2 || h["LIVE"].SHA != live {
		t.Errorf("holds = %+v; want both kept", h)
	}
}

// Session-start lists the stranded worktree's hold of x-1 as stranded though a
// live sibling's hold of the same bead sorts before it, and lists it once
// (bops-njg0).
func TestSessionStartSeesAStrandedHoldBesideALiveSiblingsOfTheBead(t *testing.T) {
	a, _, _ := strandedBesideLiveRef(t)
	out, err := intent.SessionStart(bg, a.env)
	if err != nil {
		t.Fatalf("session-start: %v", err)
	}
	if !slices.Equal(out.StrandedHolds, []string{"x-1"}) {
		t.Errorf("stranded_holds = %q; want x-1 once", []string(out.StrandedHolds))
	}
}

// Two stranded worktrees' given holds of one bead are both settled by a
// session-start's listing, which names the bead once under pending_releases.
func TestSessionStartNamesABeadOnceForTwoStrandedGivenHolds(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	main := client(t, remote, "A", bd)
	git(t, main.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	base := t.TempDir()
	one, two := filepath.Join(base, "a-one"), filepath.Join(base, "b-two")
	git(t, main.dir, "worktree", "add", "-q", one, "-b", "one")
	git(t, main.dir, "worktree", "add", "-q", two, "-b", "two")
	t.Setenv("BOPS_RUN", "")
	putHold(t, one, "ONE", runstate.Entry{Phase: runstate.PhaseHeld, SHA: siblingSHA, ReleasePending: true})
	putHold(t, two, "TWO", runstate.Entry{Phase: runstate.PhaseHeld, SHA: "0123456789abcdef0123456789abcdef01234567", ReleasePending: true})
	git(t, main.dir, "worktree", "remove", "--force", one)
	git(t, main.dir, "worktree", "remove", "--force", two)
	n.Status = "open"
	a := rigAt(t, main.dir, "A", bd)
	out, err := intent.SessionStart(bg, a.env)
	if err != nil {
		t.Fatalf("session-start: %v", err)
	}
	pending := 0
	for _, id := range out.PendingReleases {
		if id == "x-1" {
			pending++
		}
	}
	if pending > 1 {
		t.Errorf("pending_releases = %q; want x-1 once", []string(out.PendingReleases))
	}
}

// Under lock.mode none, a land of this run's own hold whose bead the ledger
// shows another run's claim drops this run's hold only: two other runs' holds
// of the same bead are kept (bops-njg0).
func TestLockOffLostLandDropsOnlyThisRunsHold(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:LIVE"}
	r := lockOffRig(t, "A", bd)
	dir, wts := withWorktrees(t, "a-live", "b-stranded")
	putHold(t, dir, "A", runstate.Entry{Phase: runstate.PhaseHeld, SHA: siblingSHA})
	putHold(t, wts[0], "LIVE", runstate.Entry{Phase: runstate.PhaseHeld, SHA: siblingSHA})
	putHold(t, wts[1], "STR", runstate.Entry{Phase: runstate.PhaseHeld, SHA: siblingSHA})
	git(t, dir, "worktree", "remove", "--force", wts[1])
	s := openStore(t, dir, "A")
	r.env.Store, r.env.Run, r.env.Lock.Journal, r.store = s, s.Run(), s, s
	out, err := intent.Land(bg, r.env, "x-1", intent.LandOpts{Ref: refMerged, SHA: "abc1234"})
	if err != nil || out.Outcome != intent.OutcomeLost {
		t.Fatalf("land: %+v, %v", out, err)
	}
	holds := holdsOf(t, r)
	if _, ok := holds["A"]; ok {
		t.Errorf("holds = %+v; want this run's hold dropped", holds)
	}
	for _, other := range []string{"STR", "LIVE"} {
		if _, ok := holds[other]; !ok {
			t.Errorf("holds = %+v; want %s's hold kept", holds, other)
		}
	}
}
