package intent_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// After a run drops its own hold, the claim ref is still on the lock remote
// under that run: a plain claim loses the push to its own ref, adopts it and
// journals the hold, so sync heartbeats the claim and it does not go stale
// (bops-3cue).
func TestClaimAfterASelfDropHoldAdoptsItsOwnRef(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	sha := liveSHA(t, a, "x-1")
	if out, err := intent.ReleaseDropHold(bg, a.env, "x-1", "abandoned", ""); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("drop-hold: %+v, %v", out, err)
	}
	if _, held := a.env.Run.Held["x-1"]; held {
		t.Fatal("the hold is still kept")
	}
	out, err := intent.Claim(bg, a.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeHeld {
		t.Fatalf("claim after drop-hold: %+v, %v", out, err)
	}
	h, held := a.env.Run.Held["x-1"]
	if !held || h.SHA != sha || h.Given() {
		t.Fatalf("hold after the claim = %+v, %v; want a held hold of the live ref %s", h, held, sha)
	}
	if !warned(out.Warnings, "adopted") {
		t.Errorf("the claim does not say it adopted its own ref: %q", out.Warnings)
	}
	// A second claim finds the hold it journaled and adopts nothing again.
	if out, err := intent.Claim(bg, a.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeHeld || warned(out.Warnings, "adopted") {
		t.Errorf("second claim: %+v, %v", out, err)
	}
}

// Another run of the clone (a stranded worktree's) holds the bead too: the
// adoption is journaled for this run, and the other run's hold is left as it
// was, not taken over by this run's ref.
func TestAdoptingItsOwnRefLeavesAStrandedRunsHoldAlone(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	sha := liveSHA(t, a, "x-1")
	wt := filepath.Join(t.TempDir(), "gone")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "gone")
	t.Setenv("BOPS_RUN", "")
	other := strings.Repeat("b", 40)
	w, err := runstate.Open(wt, runstate.Write)
	if err != nil {
		t.Fatal(err)
	}
	w.Run().ID, w.Run().Actor, w.Run().Machine = "S9", "tester", "box"
	w.Run().Held = runstate.Held{"x-1": {Phase: runstate.PhaseHeld, SHA: other, Claim: "0a0b0c0d0e0f"}}
	if err := w.Save(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	git(t, a.dir, "worktree", "remove", "--force", wt)
	if err := a.store.Refresh(); err != nil {
		t.Fatal(err)
	}
	if out, err := intent.ReleaseDropHold(bg, a.env, "x-1", "abandoned", ""); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("drop-hold: %+v, %v", out, err)
	}
	if out, err := intent.Claim(bg, a.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeHeld {
		t.Fatalf("claim: %+v, %v", out, err)
	}
	if h := a.env.Run.Held["x-1"]; h.SHA != sha {
		t.Errorf("this run's hold = %+v; want the live ref %s", h, sha)
	}
	for _, h := range a.store.Holds() {
		if h.ID == "x-1" && h.Run == "S9" && (h.Entry.SHA != other || h.Entry.Intended != "") {
			t.Errorf("the stranded run's hold = %+v; want it as it was", h.Entry)
		}
	}
}

// The same adoption when the ledger shows the bead claimable, so the claim
// reaches the push and loses it to its own ref.
func TestClaimThatLosesThePushToItsOwnRefAdoptsIt(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	sha := liveSHA(t, a, "x-1")
	if out, err := intent.ReleaseDropHold(bg, a.env, "x-1", "abandoned", ""); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("drop-hold: %+v, %v", out, err)
	}
	n := bd.beads["x-1"]
	n.Assignee, n.Status, n.Labels = "", "open", nil
	out, err := intent.Claim(bg, a.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeHeld {
		t.Fatalf("claim: %+v, %v", out, err)
	}
	if h, held := a.env.Run.Held["x-1"]; !held || h.SHA != sha || h.Given() {
		t.Errorf("hold = %+v, %v; want a held hold of %s", h, held, sha)
	}
}

// A ref of this run that is no longer in state held (a landing) is not
// adopted: the claim answers as before and journals nothing.
func TestClaimDoesNotAdoptItsOwnLandingRef(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	sha := liveSHA(t, a, "x-1")
	if out, err := intent.ReleaseDropHold(bg, a.env, "x-1", "abandoned", ""); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("drop-hold: %+v, %v", out, err)
	}
	if res, err := a.env.Lock.Replace(bg, "x-1", sha, lock.StateLanding); err != nil || res.Outcome != lock.Owned {
		t.Fatalf("landing ref: %+v, %v", res, err)
	}
	if _, err := intent.Claim(bg, a.env, "x-1", false); err != nil {
		t.Fatal(err)
	}
	if h, held := a.env.Run.Held["x-1"]; held {
		t.Errorf("a landing ref was adopted: %+v", h)
	}
}

// A bead the ledger no longer shows in progress (closed, or kept out of the
// pool by a label) is not work to resume: its own ref is not adopted.
func TestClaimDoesNotAdoptItsOwnRefOfABeadTheLedgerClosed(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	if out, err := intent.ReleaseDropHold(bg, a.env, "x-1", "abandoned", ""); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("drop-hold: %+v, %v", out, err)
	}
	n := bd.beads["x-1"]
	n.Assignee, n.Status, n.Labels = "", "closed", nil
	if _, err := intent.Claim(bg, a.env, "x-1", false); err != nil {
		t.Fatal(err)
	}
	if h, held := a.env.Run.Held["x-1"]; held {
		t.Errorf("a closed bead's ref was adopted: %+v", h)
	}
}

// A ref written on another machine under this run's id is not adopted.
func TestClaimDoesNotAdoptItsRunsRefFromAnotherMachine(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	if out, err := intent.ReleaseDropHold(bg, a.env, "x-1", "abandoned", ""); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("drop-hold: %+v, %v", out, err)
	}
	a.env.Lock.Machine = "elsewhere"
	if _, err := intent.Claim(bg, a.env, "x-1", false); err != nil {
		t.Fatal(err)
	}
	if h, held := a.env.Run.Held["x-1"]; held {
		t.Errorf("another machine's ref was adopted: %+v", h)
	}
}

// drop-hold of a bead no run of the clone holds refuses and changes nothing.
func TestDropHoldRefusesABeadNoRunHolds(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	out, err := intent.ReleaseDropHold(bg, r.env, "x-1", "abandoned", "")
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Detail, "nothing to drop") {
		t.Fatalf("drop-hold: %+v, %v", out, err)
	}
	if holds := holdsOf(t, r); len(holds) != 0 {
		t.Errorf("holds = %+v; want none", holds)
	}
}

// A claim that loses to a ref of another run adopts nothing.
func TestClaimLosingToAnotherRunsRefAdoptsNothing(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a, b := client(t, remote, "A", bd), client(t, remote, "B", bd)
	mustClaim(t, a, "x-1")
	if out, err := intent.Claim(bg, b.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeLost {
		t.Fatalf("claim: %+v, %v", out, err)
	}
	if _, held := b.env.Run.Held["x-1"]; held {
		t.Error("the loser journaled a hold")
	}
}

// strandedRuns is a clone, under lock.mode none, in which run A holds nothing
// and each of runs holds x-1, not given, from a worktree since removed.
func strandedRuns(t *testing.T, runs ...string) *offRig {
	t.Helper()
	r, _, _ := strandedRunsAt(t, runs...)
	return r
}

// strandedRunsAt is strandedRuns with the clone's directory and the paths the
// removed worktrees had, in the order of runs.
func strandedRunsAt(t *testing.T, runs ...string) (*offRig, string, []string) {
	t.Helper()
	bd := newBD()
	bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	names := make([]string, len(runs))
	for i, run := range runs {
		names[i] = "wt-" + strings.ToLower(run)
	}
	dir, wts := withWorktrees(t, names...)
	for i, run := range runs {
		w, err := runstate.Open(wts[i], runstate.Write)
		if err != nil {
			t.Fatal(err)
		}
		w.Run().ID, w.Run().Actor, w.Run().Machine = run, "tester", "box"
		w.Run().Held = runstate.Held{"x-1": {Phase: runstate.PhaseHeld, SHA: strings.Repeat(string(rune('a'+i)), 40), Claim: "0a0b0c0d0e0f"}}
		if err := w.Save(); err != nil {
			t.Fatal(err)
		}
		w.Close()
	}
	for _, wt := range wts {
		git(t, dir, "worktree", "remove", "--force", wt)
	}
	s := openStore(t, dir, "A")
	r.env.Store, r.env.Run, r.env.Lock.Journal, r.store = s, s.Run(), s, s
	return r, dir, wts
}

// With one stranded run's hold, drop-hold drops it and no other.
func TestDropHoldDropsTheOneStrandedWorktreesHold(t *testing.T) {
	r := strandedRuns(t, "S1")
	out, err := intent.ReleaseDropHold(bg, r.env, "x-1", "abandoned", "")
	if err != nil || out.Outcome != intent.OutcomeReleased || !warned(out.Warnings, "run S1") {
		t.Fatalf("drop-hold: %+v, %v", out, err)
	}
	if holds := holdsOf(t, r); len(holds) != 0 {
		t.Errorf("holds = %+v; want the stranded hold dropped", holds)
	}
}

// With two stranded runs of the clone holding the bead, drop-hold cannot tell
// which owns the live ref: it refuses, lists them and drops neither.
func TestDropHoldRefusesAndListsSeveralStrandedRuns(t *testing.T) {
	r := strandedRuns(t, "S1", "S2")
	out, err := intent.ReleaseDropHold(bg, r.env, "x-1", "abandoned", "")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("drop-hold: %+v, %v", out, err)
	}
	for _, run := range []string{"S1", "S2"} {
		if !strings.Contains(out.Detail, run) {
			t.Errorf("detail %q does not list run %s", out.Detail, run)
		}
	}
	if holds := holdsOf(t, r); len(holds) != 2 {
		t.Errorf("holds = %+v; want both kept", holds)
	}
}

// A hold whose release is given and owes its display or ref delete is not
// dropped: bops sync finishes it, and dropping it would lose what it owes.
func TestDropHoldRefusesAGivenHold(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	_, wts := withWorktrees(t, "wt-a")
	s, err := runstate.Open(wts[0], runstate.Write)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.Run().ID, s.Run().Actor, s.Run().Machine = "A", "tester", "box"
	s.Run().Held = runstate.Held{"x-1": {Phase: runstate.PhaseHeld, SHA: strings.Repeat("a", 40), Claim: "0a0b0c0d0e0f", ReleasePending: true, LedgerPending: true}}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	lk := *r.env.Lock
	lk.Journal = s
	env := *r.env
	env.Store, env.Run, env.Lock = s, s.Run(), &lk
	out, err := intent.ReleaseDropHold(bg, &env, "x-1", "abandoned", "")
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Detail, "already given") {
		t.Fatalf("drop-hold: %+v, %v", out, err)
	}
	if err := s.Refresh(); err != nil {
		t.Fatal(err)
	}
	if _, held := s.Run().Held["x-1"]; !held {
		t.Error("the given hold was dropped")
	}
}

// The way out the refusal names works: with a stranded run's worktree
// recreated at its listed path, drop-hold run from there drops that run's hold
// and the other stranded run's stays.
func TestDropHoldFromARecreatedWorktreeDropsThatRunsHold(t *testing.T) {
	r, dir, wts := strandedRunsAt(t, "S1", "S2")
	git(t, dir, "worktree", "add", "-q", wts[0], "wt-s1")
	s, err := runstate.Open(wts[0], runstate.Write)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	lk := *r.env.Lock
	lk.Journal = s
	env := *r.env
	env.Store, env.Run, env.Lock = s, s.Run(), &lk
	out, err := intent.ReleaseDropHold(bg, &env, "x-1", "abandoned", "")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("drop-hold: %+v, %v", out, err)
	}
	if err := s.Refresh(); err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, h := range s.Holds() {
		if h.ID == "x-1" {
			left = append(left, h.Run)
		}
	}
	if len(left) != 1 || left[0] != "S2" {
		t.Errorf("runs still holding x-1 = %v; want only S2", left)
	}
}

// A part-way release whose bead cannot be read fails every push, and its
// error names the way out: release with the drop-hold option, which drops the
// local hold without reading the bead and says what it left undone
// (bops-0033).
func TestDropHoldIsAWayOutWhenAPartReleasesBeadCannotBeRead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	down := false
	failComment, failShow := true, false
	shownAtPush(bd, "x-1", &down, func(args []string) error {
		switch {
		case failComment && args[0] == "comments" && args[1] == "add" && args[2] == "x-1":
			return errors.New("dolt: database is locked")
		case args[0] == "comments" && args[1] == "add" && args[2] == "x-2":
			failShow = true
		case failShow && args[0] == "show" && args[1] == "x-1":
			return errors.New("dolt: database is locked")
		}
		return nil
	})
	if _, err := intent.Release(bg, a.env, "x-1", "scope"); err == nil {
		t.Fatal("release answered ok")
	}
	failComment = false
	out, err := intent.Release(bg, a.env, "x-2", "scope")
	if err != nil || !warned(out.Warnings, "x-1: its ledger display could not be read") {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if !warned(out.Warnings, "--drop-hold") {
		t.Errorf("the unreadable-bead warning does not name --drop-hold: %q", out.Warnings)
	}
	// The plain release still cannot read the bead.
	if _, err := intent.Release(bg, a.env, "x-1", "abandoned"); err == nil {
		t.Fatal("plain release of an unreadable bead answered ok")
	}
	if _, held := a.env.Run.Held["x-1"]; !held {
		t.Fatal("the failed release dropped the hold")
	}
	// The option takes only abandoned, and no text.
	if _, err := intent.ReleaseDropHold(bg, a.env, "x-1", "done", ""); !errors.Is(err, intent.ErrPrecondition) {
		t.Errorf("drop-hold with done: %v", err)
	}
	if _, err := intent.ReleaseDropHold(bg, a.env, "x-1", "abandoned", "why"); !errors.Is(err, intent.ErrPrecondition) {
		t.Errorf("drop-hold with text: %v", err)
	}
	out, err = intent.ReleaseDropHold(bg, a.env, "x-1", "abandoned", "")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("drop-hold: %+v, %v", out, err)
	}
	if !warned(out.Warnings, "claim ref") || !warned(out.Warnings, "ledger display") {
		t.Errorf("drop-hold does not say what it left undone: %+v", out)
	}
	if _, held := a.env.Run.Held["x-1"]; held {
		t.Error("the hold is still kept")
	}
	// A run that holds nothing is refused.
	if out, err := intent.ReleaseDropHold(bg, a.env, "x-1", "abandoned", ""); err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Detail, "does not hold") {
		t.Errorf("second drop-hold: %+v, %v", out, err)
	}
	if _, held := a.env.Run.Held["x-2"]; !held {
		t.Error("the drop of x-1 took x-2's hold too")
	}
}
