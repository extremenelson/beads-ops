package intent_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// inFlightLanding leaves x-1 as a done release killed after its landing push
// landed and before it recorded that: the landing write still in flight in
// the journal, the hold not marked. It returns a rig reopened on that journal.
func inFlightLanding(t *testing.T) (*rig, *fakeBD) {
	t.Helper()
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	held := liveSHA(t, a, "x-1")
	res, err := a.env.Lock.Replace(bg, "x-1", held, lock.StateLanding)
	if err != nil || res.Outcome == lock.Lost {
		t.Fatalf("%+v, %v", res, err)
	}
	writeEntry(t, a.dir, "A", "x-1", runstate.Entry{Phase: runstate.PhaseHeld, SHA: held, Intended: res.SHA})
	return rigAt(t, a.dir, "A", bd), bd
}

// A release for another reason whose first ref read fails (markLandingHold
// leaves the write in flight) and whose second succeeds finds the landing
// in verifyHold: it finishes that done release rather than give the bead
// back and delete its landing ref.
func TestReleaseScopeFinishesALandingItsFirstReadMissed(t *testing.T) {
	for _, reason := range []string{"scope", "abandoned"} {
		t.Run(reason, func(t *testing.T) {
			r, bd := inFlightLanding(t)
			r.git.failReads = 1
			out, err := intent.Release(bg, r.env, "x-1", reason)
			if err != nil || out.Outcome != intent.OutcomeRefused {
				t.Fatalf("%+v, %v; want refused, the earlier done release finished", out, err)
			}
			if r.git.failReads != 0 {
				t.Fatalf("the first ref read did not fail: %+v", out)
			}
			landingStays(t, r, "x-1")
			doneReleased(t, bd.beads["x-1"], "A")
			if strings.Contains(strings.Join(bd.beads["x-1"].Comments, "\n"), "reason="+reason) {
				t.Errorf("comments = %q; want no %s display", bd.beads["x-1"].Comments, reason)
			}
			if _, ok := r.store.Entry("x-1"); ok {
				t.Error("hold kept")
			}
		})
	}
}

// A done release in the same place finishes the landing too, written once.
func TestReleaseDoneFinishesALandingItsFirstReadMissed(t *testing.T) {
	r, bd := inFlightLanding(t)
	r.git.failReads = 1
	out, err := intent.Release(bg, r.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed {
		t.Fatalf("%+v, %v; want the done release replayed", out, err)
	}
	if r.git.failReads != 0 {
		t.Fatalf("the first ref read did not fail: %+v", out)
	}
	landingStays(t, r, "x-1")
	doneReleased(t, bd.beads["x-1"], "A")
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// With no store to mark the hold in, it is dropped and the landing left for
// sweep, as markLandingHold does: still not deleted.
func TestReleaseScopeWithNoStoreLeavesALandingItsFirstReadMissed(t *testing.T) {
	r, bd := inFlightLanding(t)
	r.env.Store = nil
	r.git.failReads = 1
	out, err := intent.Release(bg, r.env, "x-1", "scope")
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Detail, "sweep") {
		t.Fatalf("%+v, %v; want refused, left for sweep", out, err)
	}
	if r.git.failReads != 0 {
		t.Fatal("the first ref read did not fail")
	}
	landingStays(t, r, "x-1")
	if strings.Contains(strings.Join(bd.beads["x-1"].Comments, "\n"), "reason=scope") {
		t.Errorf("comments = %q; want no scope display", bd.beads["x-1"].Comments)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// On a bead closed by hand meanwhile the found landing is finished as a done
// release on a closed bead is (doneOnClosed): the done display without
// bops:landing, the status left closed, no scope display, the hold dropped.
func TestReleaseScopeFinishesALandingItsFirstReadMissedOnAClosedBead(t *testing.T) {
	r, bd := inFlightLanding(t)
	bd.beads["x-1"].Status = "closed"
	r.git.failReads = 1
	out, err := intent.Release(bg, r.env, "x-1", "scope")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v", out, err)
	}
	if r.git.failReads != 0 {
		t.Fatal("the first ref read did not fail")
	}
	b := bd.beads["x-1"]
	comments := strings.Join(b.Comments, "\n")
	if b.Status != "closed" || slices.Contains(b.Labels, "bops:landing") || !strings.Contains(comments, "bops:released run=A reason=done") || strings.Contains(comments, "reason=scope") {
		t.Errorf("ledger = %+v; want the done release shown on the closed bead, without bops:landing or a scope display", b)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// One whose closed bead shows another run's claim leaves that claim alone:
// no done display and no scope display, only the hold dropped, with a
// warning.
func TestReleaseScopeFoundLandingLeavesAnotherRunsClaimOnAClosedBead(t *testing.T) {
	r, bd := inFlightLanding(t)
	n := bd.beads["x-1"]
	n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:B"}
	before := len(bd.calls)
	r.git.failReads = 1
	out, err := intent.Release(bg, r.env, "x-1", "scope")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v", out, err)
	}
	if r.git.failReads != 0 {
		t.Fatal("the first ref read did not fail")
	}
	foreignClaimLeft(t, r, bd, before, out.Warnings, "release", true)
	foreignClaimDetail(t, out.Detail)
}

// On a bead a person parked meanwhile it is finished as a done release on a
// bead not in progress is (doneOffProgress): given back without bops:landing,
// the status left, and no scope display, which would have set it open.
func TestReleaseScopeFinishesALandingItsFirstReadMissedOnAParkedBead(t *testing.T) {
	r, bd := inFlightLanding(t)
	bd.beads["x-1"].Status = "blocked"
	r.git.failReads = 1
	out, err := intent.Release(bg, r.env, "x-1", "scope")
	if err != nil || out.Outcome == intent.OutcomeLost {
		t.Fatalf("%+v, %v", out, err)
	}
	if r.git.failReads != 0 {
		t.Fatal("the first ref read did not fail")
	}
	if !parkedDoneWarned(out.Warnings, "blocked") {
		t.Errorf("warnings = %q; want the sweep-will-not-close warning", out.Warnings)
	}
	b := bd.beads["x-1"]
	comments := strings.Join(b.Comments, "\n")
	if b.Status != "blocked" || slices.Contains(b.Labels, "bops:landing") || !strings.Contains(comments, "bops:released run=A reason=done") || strings.Contains(comments, "reason=scope") {
		t.Errorf("ledger = %+v; want the done release shown on the blocked bead, without bops:landing or a scope display", b)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}
