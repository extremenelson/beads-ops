package intent_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

const siblingSHA = "fedcba9876543210fedcba9876543210fedcba98"

// strandedBesideLive is a clone under lock.mode none in which run A (this
// worktree's) holds nothing, a removed worktree's run STR holds x-1 given
// away (a release --reason done lock.mode ref left owing its display, the
// ledger still showing STR's claim), and a live sibling worktree's run LIVE
// holds x-1 too, not given (given too, a release that owes nothing since
// the ledger shows STR's claim, with liveGiven). Store.Holds sorts by
// worktree: liveFirst names them so LIVE's comes before STR's, and a lookup
// by bead id alone meets the live hold first.
func strandedBesideLive(t *testing.T, liveFirst, liveGiven bool) *offRig {
	t.Helper()
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:STR"}
	markLanded(n)
	r := lockOffRig(t, "A", bd) // its bareRemote isolates the state the stores below share
	dir := filepath.Join(t.TempDir(), "main")
	git(t, filepath.Dir(dir), "init", "-q", dir)
	git(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	base := t.TempDir()
	live, gone := filepath.Join(base, "b-live"), filepath.Join(base, "a-stranded")
	if liveFirst {
		live, gone = filepath.Join(base, "a-live"), filepath.Join(base, "b-stranded")
	}
	git(t, dir, "worktree", "add", "-q", gone, "-b", "gone")
	git(t, dir, "worktree", "add", "-q", live, "-b", "live")
	t.Setenv("BOPS_RUN", "")

	str := openStore(t, gone, "STR")
	if err := str.Confirm("x-1", "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	ownClaim(t, str, n, "STR")
	if err := str.SetReleaseOwed("x-1", "", ""); err != nil {
		t.Fatal(err)
	}
	str.Close()
	// LIVE's hold is written into its own journal directly: a Confirm from
	// its worktree would find STR's hold of x-1 and act on that.
	w, err := runstate.Open(live, runstate.Write)
	if err != nil {
		t.Fatal(err)
	}
	w.Run().ID, w.Run().Actor, w.Run().Machine = "LIVE", "tester", "box"
	w.Run().Held = runstate.Held{"x-1": {Phase: runstate.PhaseHeld, SHA: siblingSHA, Claim: "0a0b0c0d0e0f",
		ReleasePending: liveGiven, LedgerPending: liveGiven}}
	if err := w.Save(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	git(t, dir, "worktree", "remove", "--force", gone)

	s := openStore(t, dir, "A")
	r.env.Store, r.env.Run, r.env.Lock.Journal, r.store = s, s.Run(), s, s
	return r
}

// holdsOf lists, by run, the holds of x-1 left in the clone.
func holdsOf(t *testing.T, r *offRig) map[string]runstate.Entry {
	t.Helper()
	if err := r.store.Refresh(); err != nil {
		t.Fatal(err)
	}
	out := map[string]runstate.Entry{}
	for _, h := range r.store.Holds() {
		if h.ID == "x-1" {
			out[h.Run] = h.Entry
		}
	}
	return out
}

// onlyLiveLeft fails the test unless STR's given hold was finished and
// dropped while LIVE's hold of the same bead is left as it was (not given,
// unless liveGiven).
func onlyLiveLeft(t *testing.T, r *offRig, liveGiven bool) {
	t.Helper()
	holds := holdsOf(t, r)
	if _, ok := holds["STR"]; ok {
		t.Errorf("holds = %+v; want the stranded hold finished and dropped", holds)
	}
	if e, ok := holds["LIVE"]; !ok || e.Given() != liveGiven || e.SHA != siblingSHA || e.LedgerPending != liveGiven {
		t.Errorf("holds = %+v; want the live sibling's hold kept as it was", holds)
	}
	b := r.bd.beads["x-1"]
	if !slices.ContainsFunc(b.Comments, func(c string) bool { return strings.HasPrefix(c, "bops:released run=STR reason=done op=") }) {
		t.Errorf("comments = %q; want the display written as STR's release", b.Comments)
	}
	if slices.Contains(b.Labels, "run:STR") || !slices.Contains(b.Labels, "bops:landing") {
		t.Errorf("ledger = %+v; want STR's claim taken off and the bead landing", b)
	}
}

// Under lock.mode none, a release, claim, note or land from a run that
// holds nothing finishes the stranded given hold of its bead, the one it
// found, and not a live sibling's hold of the same bead, whichever of the
// two the clone lists first; and finishing it drops only that hold.
func TestLockOffFinishesTheStrandedGivenHoldNotALiveSiblings(t *testing.T) {
	for _, liveFirst := range []bool{true, false} {
		for cmd, run := range map[string]func(r *offRig) ([]string, error){
			"release": func(r *offRig) ([]string, error) {
				out, err := intent.Release(bg, r.env, "x-1", "done")
				if err == nil && (out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Detail, "had not finished")) {
					t.Errorf("release: %+v; want the earlier release named as finished now", out)
				}
				return out.Warnings, err
			},
			"claim": func(r *offRig) ([]string, error) {
				out, err := intent.Claim(bg, r.env, "x-1", false)
				return out.Warnings, err
			},
			"note": func(r *offRig) ([]string, error) {
				out, err := intent.Note(bg, r.env, "x-1", "progress\n\nNEXT: more")
				return out.Warnings, err
			},
			"land": func(r *offRig) ([]string, error) {
				out, err := intent.Land(bg, r.env, "x-1", intent.LandOpts{Ref: refMerged, SHA: "abc1234"})
				return out.Warnings, err
			},
		} {
			name := cmd + "/stranded first"
			if liveFirst {
				name = cmd + "/live first"
			}
			t.Run(name, func(t *testing.T) {
				r := strandedBesideLive(t, liveFirst, false)
				warnings, err := run(r)
				if err != nil {
					t.Fatalf("%s: %v (warnings %q)", cmd, err, warnings)
				}
				finishedRelease(t, warnings, "STR", "marked bops:landing")
				onlyLiveLeft(t, r, false)
			})
		}
	}
}

// Sync finishing a stranded given hold drops that hold only, not a live
// sibling's hold of the same bead, and finishes it even when the live hold
// is listed first.
func TestLockOffSyncFinishingAStrandedHoldKeepsALiveSiblings(t *testing.T) {
	for _, liveFirst := range []bool{true, false} {
		r := strandedBesideLive(t, liveFirst, false)
		out, err := intent.Sync(bg, r.env, false)
		if err != nil {
			t.Fatalf("live first %v: %+v, %v", liveFirst, out, err)
		}
		onlyLiveLeft(t, r, false)
	}
}

// With a live sibling's given hold of the bead too (a release that owes
// nothing, the ledger showing STR's claim), a release, claim, note, land or
// sync finishes the stranded worktree's release, wherever the live hold
// sorts, writing one done display; LIVE's release of that claim then owes
// nothing, so its hold is dropped too rather than finished into a second
// display over STR's.
func TestLockOffFinishesAStrandedGivenHoldBesideALiveGivenOne(t *testing.T) {
	for _, liveFirst := range []bool{true, false} {
		for cmd, run := range map[string]func(r *offRig) ([]string, error){
			"release": func(r *offRig) ([]string, error) {
				out, err := intent.Release(bg, r.env, "x-1", "done")
				return out.Warnings, err
			},
			"claim": func(r *offRig) ([]string, error) {
				out, err := intent.Claim(bg, r.env, "x-1", false)
				return out.Warnings, err
			},
			"note": func(r *offRig) ([]string, error) {
				out, err := intent.Note(bg, r.env, "x-1", "progress\n\nNEXT: more")
				return out.Warnings, err
			},
			"land": func(r *offRig) ([]string, error) {
				out, err := intent.Land(bg, r.env, "x-1", intent.LandOpts{Ref: refMerged, SHA: "abc1234"})
				return out.Warnings, err
			},
			"sync": func(r *offRig) ([]string, error) {
				out, err := intent.Sync(bg, r.env, false)
				if err == nil && len(out.Deferred) != 0 {
					t.Errorf("deferred = %q; want nothing left for a later sync", out.Deferred)
				}
				return out.Warnings, err
			},
		} {
			name := cmd + "/stranded first"
			if liveFirst {
				name = cmd + "/live first"
			}
			t.Run(name, func(t *testing.T) {
				r := strandedBesideLive(t, liveFirst, true)
				warnings, err := run(r)
				if err != nil {
					t.Fatalf("%s: %v (warnings %q)", cmd, err, warnings)
				}
				if cmd != "sync" {
					finishedRelease(t, warnings, "STR", "marked bops:landing")
				}
				if holds := holdsOf(t, r); len(holds) != 0 {
					t.Errorf("holds = %+v; want both releases settled", holds)
				}
				b := r.bd.beads["x-1"]
				var released []string
				for _, c := range b.Comments {
					if strings.HasPrefix(c, "bops:released ") {
						released = append(released, c)
					}
				}
				if len(released) != 1 || !strings.HasPrefix(released[0], "bops:released run=STR reason=done op=") {
					t.Errorf("comments = %q; want STR's done display alone", b.Comments)
				}
				if slices.Contains(b.Labels, "run:STR") || !slices.Contains(b.Labels, "bops:landing") {
					t.Errorf("ledger = %+v; want STR's claim taken off and the bead landing", b)
				}
			})
		}
	}
}

// A lock-off release from a run that holds nothing, of a stranded
// worktree's hold that is no release, gives the bead back and drops that
// hold only, not a live sibling's hold of the same bead.
func TestLockOffReleaseOfAStrandedHoldKeepsALiveSiblings(t *testing.T) {
	r := strandedAndLive(t, "run:STR")
	out, err := intent.Release(bg, r.env, "x-1", "blocked")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	holds := holdsOf(t, r)
	if _, ok := holds["STR"]; ok {
		t.Errorf("holds = %+v; want the stranded hold dropped", holds)
	}
	if e, ok := holds["LIVE"]; !ok || e.SHA != siblingSHA {
		t.Errorf("holds = %+v; want the live sibling's hold kept", holds)
	}
}

// liveGivenOnly is a clone under lock.mode none in which run A holds
// nothing and a live sibling worktree's run SIB holds x-1 given away, its
// release --reason done owing its display (the ledger still shows SIB's
// claim).
func liveGivenOnly(t *testing.T) *offRig {
	t.Helper()
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:SIB"}
	markLanded(n)
	r := lockOffRig(t, "A", bd)
	dir := filepath.Join(t.TempDir(), "main")
	git(t, filepath.Dir(dir), "init", "-q", dir)
	git(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, dir, "worktree", "add", "-q", wt, "-b", "wt")
	t.Setenv("BOPS_RUN", "")
	sib := openStore(t, wt, "SIB")
	if err := sib.Confirm("x-1", "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	ownClaim(t, sib, n, "SIB")
	if err := sib.SetReleaseOwed("x-1", "", ""); err != nil {
		t.Fatal(err)
	}
	sib.Close()
	s := openStore(t, dir, "A")
	r.env.Store, r.env.Run, r.env.Lock.Journal, r.store = s, s.Run(), s, s
	return r
}

// A release from a run that holds nothing leaves a live sibling's given
// hold alone (a live run's hold is not one it may act on) and says it does
// not hold the bead; note and land, like claim, finish it as SIB's release.
func TestLockOffLiveSiblingsGivenHold(t *testing.T) {
	t.Run("release", func(t *testing.T) {
		r := liveGivenOnly(t)
		out, err := intent.Release(bg, r.env, "x-1", "done")
		if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Detail, "does not hold") {
			t.Fatalf("%+v, %v", out, err)
		}
		if e, ok := holdsOf(t, r)["SIB"]; !ok || !e.Given() || !e.LedgerPending {
			t.Errorf("SIB's hold = %+v, %v; want it kept, still owed", e, ok)
		}
		if slices.ContainsFunc(r.bd.beads["x-1"].Comments, func(c string) bool { return strings.HasPrefix(c, "bops:released ") }) {
			t.Errorf("comments = %q; want nothing written", r.bd.beads["x-1"].Comments)
		}
	})
	for cmd, run := range map[string]func(r *offRig) ([]string, error){
		"note": func(r *offRig) ([]string, error) {
			out, err := intent.Note(bg, r.env, "x-1", "progress\n\nNEXT: more")
			return out.Warnings, err
		},
		"land": func(r *offRig) ([]string, error) {
			out, err := intent.Land(bg, r.env, "x-1", intent.LandOpts{Ref: refMerged, SHA: "abc1234"})
			return out.Warnings, err
		},
	} {
		t.Run(cmd, func(t *testing.T) {
			r := liveGivenOnly(t)
			warnings, err := run(r)
			if err != nil {
				t.Fatalf("%s: %v (warnings %q)", cmd, err, warnings)
			}
			finishedRelease(t, warnings, "SIB", "marked bops:landing")
			if _, ok := holdsOf(t, r)["SIB"]; ok {
				t.Error("SIB's hold kept")
			}
			if !slices.ContainsFunc(r.bd.beads["x-1"].Comments, func(c string) bool { return strings.HasPrefix(c, "bops:released run=SIB reason=done op=") }) {
				t.Errorf("comments = %q; want SIB's release written", r.bd.beads["x-1"].Comments)
			}
		})
	}
}

// A release from a run that holds nothing, of a stranded worktree's hold
// that is no release, finds a live sibling's claim on the ledger: it is
// lost, and only the stranded hold is dropped, not the live sibling's.
func TestLockOffLostReleaseOfAStrandedHoldKeepsALiveSiblings(t *testing.T) {
	r := strandedAndLive(t, "run:LIVE")
	out, err := intent.Release(bg, r.env, "x-1", "blocked")
	if err != nil || out.Outcome != intent.OutcomeLost {
		t.Fatalf("%+v, %v", out, err)
	}
	holds := holdsOf(t, r)
	if _, ok := holds["STR"]; ok {
		t.Errorf("holds = %+v; want the stranded hold dropped", holds)
	}
	if e, ok := holds["LIVE"]; !ok || e.SHA != siblingSHA {
		t.Errorf("holds = %+v; want the live sibling's hold kept", holds)
	}
}

// strandedAndLive is a clone under lock.mode none in which run A holds
// nothing and a removed worktree's run STR and a live sibling's run LIVE
// both hold x-1, neither given, the ledger showing label.
func strandedAndLive(t *testing.T, label string) *offRig {
	t.Helper()
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{label}
	r := lockOffRig(t, "A", bd)
	dir := filepath.Join(t.TempDir(), "main")
	git(t, filepath.Dir(dir), "init", "-q", dir)
	git(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	base := t.TempDir()
	live, gone := filepath.Join(base, "a-live"), filepath.Join(base, "b-stranded")
	git(t, dir, "worktree", "add", "-q", gone, "-b", "gone")
	git(t, dir, "worktree", "add", "-q", live, "-b", "live")
	t.Setenv("BOPS_RUN", "")
	for wt, run := range map[string]string{gone: "STR", live: "LIVE"} {
		w, err := runstate.Open(wt, runstate.Write)
		if err != nil {
			t.Fatal(err)
		}
		w.Run().ID, w.Run().Actor, w.Run().Machine = run, "tester", "box"
		w.Run().Held = runstate.Held{"x-1": {Phase: runstate.PhaseHeld, SHA: siblingSHA}}
		if err := w.Save(); err != nil {
			t.Fatal(err)
		}
		w.Close()
	}
	git(t, dir, "worktree", "remove", "--force", gone)
	s := openStore(t, dir, "A")
	r.env.Store, r.env.Run, r.env.Lock.Journal, r.store = s, s.Run(), s, s
	return r
}

// putHold writes run's journal in worktree wt directly, holding x-1 as e:
// a journal call from there would find another run's hold of x-1 and act
// on that.
func putHold(t *testing.T, wt, run string, e runstate.Entry) {
	t.Helper()
	w, err := runstate.Open(wt, runstate.Write)
	if err != nil {
		t.Fatal(err)
	}
	w.Run().ID, w.Run().Actor, w.Run().Machine = run, "tester", "box"
	w.Run().Held = runstate.Held{"x-1": e}
	if err := w.Save(); err != nil {
		t.Fatal(err)
	}
	w.Close()
}

// withWorktrees makes a clone for r with worktrees named names under one
// directory, so Store.Holds lists them in that order, and returns their
// paths and the main checkout's.
func withWorktrees(t *testing.T, names ...string) (string, []string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "main")
	git(t, filepath.Dir(dir), "init", "-q", dir)
	git(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	base := t.TempDir()
	var wts []string
	for _, n := range names {
		wt := filepath.Join(base, n)
		git(t, dir, "worktree", "add", "-q", wt, "-b", n)
		wts = append(wts, wt)
	}
	t.Setenv("BOPS_RUN", "")
	return dir, wts
}

// A release from a run that holds nothing, with two removed worktrees'
// holds of the bead, finishes the given one (the release lock.mode ref left
// owing) though the other sorts first.
func TestLockOffReleaseFinishesAGivenStrandedHoldBeforeAnUngivenOne(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:STR2"}
	markLanded(n)
	r := lockOffRig(t, "A", bd)
	dir, wts := withWorktrees(t, "a-str1", "b-str2")
	str2 := openStore(t, wts[1], "STR2")
	if err := str2.Confirm("x-1", "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	ownClaim(t, str2, n, "STR2")
	if err := str2.SetReleaseOwed("x-1", "", ""); err != nil {
		t.Fatal(err)
	}
	str2.Close()
	putHold(t, wts[0], "STR1", runstate.Entry{Phase: runstate.PhaseHeld, SHA: siblingSHA})
	for _, wt := range wts {
		git(t, dir, "worktree", "remove", "--force", wt)
	}
	s := openStore(t, dir, "A")
	r.env.Store, r.env.Run, r.env.Lock.Journal, r.store = s, s.Run(), s, s

	out, err := intent.Release(bg, r.env, "x-1", "done")
	if err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	finishedRelease(t, out.Warnings, "STR2", "marked bops:landing")
	if _, ok := holdsOf(t, r)["STR2"]; ok {
		t.Error("STR2's given hold kept; want it finished and dropped")
	}
}

// A lock-off release --reason done of this run's own hold, with a removed
// worktree's given hold of the bead beside it (its release owing nothing:
// the ledger shows this run's claim), drops that given hold too, so a later
// sync writes no second done display over this one.
func TestLockOffDoneReleaseDropsAGivenHoldBesideIt(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:A"}
	markLanded(n)
	r := lockOffRig(t, "A", bd)
	dir, wts := withWorktrees(t, "a-stranded")
	s := openStore(t, dir, "A")
	if err := s.Confirm("x-1", "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	ownClaim(t, s, n, "A")
	putHold(t, wts[0], "STR", runstate.Entry{Phase: runstate.PhaseHeld, SHA: siblingSHA, Claim: "0a0b0c0d0e0f", ReleasePending: true, LedgerPending: true})
	git(t, dir, "worktree", "remove", "--force", wts[0])
	if err := s.Refresh(); err != nil {
		t.Fatal(err)
	}
	r.env.Store, r.env.Run, r.env.Lock.Journal, r.store = s, s.Run(), s, s

	out, err := intent.Release(bg, r.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	if holds := holdsOf(t, r); len(holds) != 0 {
		t.Errorf("holds = %+v; want none left", holds)
	}
	if out, err := intent.Sync(bg, r.env, false); err != nil {
		t.Fatalf("sync: %+v, %v", out, err)
	}
	var released []string
	for _, c := range n.Comments {
		if strings.HasPrefix(c, "bops:released ") {
			released = append(released, c)
		}
	}
	if len(released) != 1 || !strings.HasPrefix(released[0], "bops:released run=A reason=done") {
		t.Errorf("comments = %q; want this run's done display alone", n.Comments)
	}
}
