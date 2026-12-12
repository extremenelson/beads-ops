package intent_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// foreignClosedOff is owedDoneOff with the bead since closed by hand and
// claimed by run B: it shows run:A (the hold's own leftover) and run:B, whose
// claim is newer than the hold's.
func foreignClosedOff(t *testing.T) *offRig {
	t.Helper()
	r := owedDoneOff(t)
	n := r.bd.beads["x-1"]
	n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:A", "run:B"}
	runClaimCommentAt(n, "B", time.Now().Add(time.Hour))
	return r
}

// Under lock.mode none a done display still owed, dropped on a closed bead
// that shows another run's claim, is warned of as the lock path warns
// (foreignClosedWarning), and a release repeat is refused with the lock path's
// own Detail, not the generic "that is done now" (bops-wl34). The display is
// not written, the other run's claim is kept, and the hold's own label is off.
func TestLockOffDoneDisplayDroppedBesideAnotherRunsClaimIsWarnedOf(t *testing.T) {
	r := foreignClosedOff(t)
	out, err := intent.ReleaseWithText(bg, r.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v", out, err)
	}
	if !droppedWarning(out.Warnings) {
		t.Errorf("warnings = %q; want the dropped display named", out.Warnings)
	}
	if !strings.Contains(out.Detail, "its display was not written: the bead is closed and shows another run's claim") {
		t.Errorf("detail = %q; want the dropped display said", out.Detail)
	}
	n := r.bd.beads["x-1"]
	if k := releasedComments(n); k != 0 {
		t.Errorf("%d released comments; want the display left unwritten", k)
	}
	if !slices.Equal(n.Labels, []string{"run:B"}) || n.Assignee != "someone" || n.Status != "closed" {
		t.Errorf("assignee %q, labels %v, status %s; want only run:B left, still its claim", n.Assignee, n.Labels, n.Status)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// A claim finishes the owed release first (finishGivenOff), so it warns the
// same way, takes the hold's own label off with no push, and leaves the other
// run's claim.
func TestLockOffClaimWarnsOfADoneDisplayDroppedBesideAnotherRunsClaim(t *testing.T) {
	r := foreignClosedOff(t)
	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v", out, err)
	}
	if !droppedWarning(out.Warnings) {
		t.Errorf("warnings = %q; want the dropped display named", out.Warnings)
	}
	n := r.bd.beads["x-1"]
	if k := releasedComments(n); k != 0 || !slices.Equal(n.Labels, []string{"run:B"}) {
		t.Errorf("%d released comments, labels %v; want none written and only run:B left", k, n.Labels)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// A release repeat, once the hold is dropped, is refused with the same
// Detail, not "that is done now".
func TestLockOffReleaseRepeatAfterADroppedForeignDisplayKeepsTheDetail(t *testing.T) {
	r := foreignClosedOff(t)
	if _, err := intent.Sync(bg, r.env, false); err != nil {
		t.Fatal(err)
	}
	out, err := intent.Release(bg, r.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v", out, err)
	}
	if strings.Contains(out.Detail, "that is done now") {
		t.Errorf("detail = %q; want no generic answer", out.Detail)
	}
	n := r.bd.beads["x-1"]
	if k := releasedComments(n); k != 0 || !slices.Equal(n.Labels, []string{"run:B"}) {
		t.Errorf("%d released comments, labels %v; want none and only run:B", k, n.Labels)
	}
}

// A note finishes the owed release first, as a claim does.
func TestLockOffNoteWarnsOfADoneDisplayDroppedBesideAnotherRunsClaim(t *testing.T) {
	r := foreignClosedOff(t)
	out, err := intent.Note(bg, r.env, "x-1", "more work")
	if err != nil {
		t.Fatal(err)
	}
	if !droppedWarning(out.Warnings) {
		t.Errorf("warnings = %q; want the dropped display named", out.Warnings)
	}
	n := r.bd.beads["x-1"]
	if k := releasedComments(n); k != 0 || !slices.Equal(n.Labels, []string{"run:B"}) {
		t.Errorf("%d released comments, labels %v; want none and only run:B", k, n.Labels)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// A hold with no op id and no run: label of its own is not a done display
// owed: nothing is warned of, as before.
func TestLockOffHoldWithNoDoneRecordBesideAnotherRunsClaimIsNotWarnedOf(t *testing.T) {
	r := foreignClosedOff(t)
	r.bd.beads["x-1"].Labels = []string{"run:B"}
	out, err := intent.Sync(bg, r.env, false)
	if err != nil {
		t.Fatal(err)
	}
	if droppedWarning(out.Warnings) {
		t.Errorf("warnings = %q; want no dropped display said", out.Warnings)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// Sync drops the hold the same way and warns of it.
func TestLockOffSyncWarnsOfADoneDisplayDroppedBesideAnotherRunsClaim(t *testing.T) {
	r := foreignClosedOff(t)
	out, err := intent.Sync(bg, r.env, false)
	if err != nil {
		t.Fatal(err)
	}
	if !droppedWarning(out.Warnings) {
		t.Errorf("warnings = %q; want the dropped display named", out.Warnings)
	}
	if k := releasedComments(r.bd.beads["x-1"]); k != 0 {
		t.Errorf("%d released comments; want the display left unwritten", k)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// A display written whole, with another run's claim shown since, is not
// told as dropped: the repeat answers as before.
func TestLockOffDoneDisplayWrittenWholeBesideAnotherRunsClaimIsNotWarnedOf(t *testing.T) {
	r := foreignClosedOff(t)
	if err := r.store.SetReleaseOwed("x-1", "A", "d-earlier"); err != nil {
		t.Fatal(err)
	}
	r.bd.beads["x-1"].Comments = append(r.bd.beads["x-1"].Comments, "bops:released run=A reason=done op=d-earlier")
	out, err := intent.Release(bg, r.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v", out, err)
	}
	if droppedWarning(out.Warnings) || strings.Contains(out.Detail, "was not written") {
		t.Errorf("warnings = %q, detail = %q; want no dropped display said", out.Warnings, out.Detail)
	}
	if !strings.Contains(out.Detail, "had not finished; that is done now") {
		t.Errorf("detail = %q; want the generic answer", out.Detail)
	}
}
