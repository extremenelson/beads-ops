package intent_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// supersededSetup is supersededThenFailedPush with B's rig returned, and B's
// claim moved to landing first when landing is set: A's moot release of x-1 is
// superseded by B's display on A's ledger by a sync whose push failed.
func supersededSetup(t *testing.T, landing bool) (a, b *rig, bdA *fakeBD, down *bool, at *[]bead, ws *[]string) {
	t.Helper()
	remote := bareRemote(t)
	bdA = newBD()
	bdA.add("x-1")
	bdA.add("x-2")
	a = client(t, remote, "A", bdA)
	var warnings []string
	a.env.PushWarn = func(w string) { warnings = append(warnings, w) }
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	d := true
	at = shownAtPush(bdA, "x-1", &d, nil)
	if out, err := intent.Release(bg, a.env, "x-1", "scope"); err != nil || !out.RefPending {
		t.Fatalf("release: %+v, %v", out, err)
	}
	bdB := newBD()
	bdB.add("x-1")
	b = client(t, remote, "B", bdB)
	b.env.Lock.Actor = "bob"
	takeOver(t, b, "x-1")
	if landing {
		if res, err := b.env.Lock.Replace(bg, "x-1", liveSHA(t, b, "x-1"), lock.StateLanding); err != nil || res.Outcome != lock.Owned {
			t.Fatalf("landing: %+v, %v", res, err)
		}
	}
	if _, err := intent.Sync(bg, a.env, false); err == nil {
		t.Fatal("sync answered ok while the remote was down")
	}
	if recs, err := a.store.SupersededDisplays(); err != nil || len(recs) != 1 || recs[0].Bead != "x-1" {
		t.Fatalf("records after the failed push = %+v, %v; want x-1's", recs, err)
	}
	*at = nil
	return a, b, bdA, &d, at, &warnings
}

func deleteRefOf(t *testing.T, r *rig, id string) {
	t.Helper()
	if res, err := r.env.Lock.Delete(bg, id, liveSHA(t, r, id)); err != nil || res.Outcome != lock.Gone {
		t.Fatalf("delete ref: %+v, %v", res, err)
	}
}

func pushViaRelease(t *testing.T, a *rig) {
	t.Helper()
	if out, err := intent.Release(bg, a.env, "x-2", "blocked"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
}

func recordCount(t *testing.T, a *rig) int {
	t.Helper()
	recs, err := a.store.SupersededDisplays()
	if err != nil {
		t.Fatal(err)
	}
	return len(recs)
}

// absentFirst makes the first n ls-remote reads of x-1's claim ref answer that
// there is none, as reads racing a ref swap, or a mirror not yet caught up,
// would.
type absentFirst struct {
	lock.Git
	left *int
}

func (g absentFirst) Run(ctx context.Context, c lock.Cmd) (lock.Output, error) {
	if c.Args[0] == "ls-remote" && *g.left > 0 && slices.ContainsFunc(c.Args, func(a string) bool { return strings.HasSuffix(a, "refs/bops/claims/x-1") }) {
		*g.left--
		return lock.Output{}, nil
	}
	return g.Git.Run(ctx, c)
}

// Reads that find no claim ref, the check's first and the one it makes under
// the bead's lock, are not yet the holder having released: the display is
// taken down only when a read made after them finds none too. Here that read
// finds the ref where it was, and leaves the display and its record as they
// are.
func TestSupersedeRecordIsNotCorrectedOnAbsentRefReadsAlone(t *testing.T) {
	a, _, bdA, down, at, ws := supersededSetup(t, false)
	left := 2
	a.env.Lock.Git = absentFirst{a.env.Lock.Git, &left}
	*down = false
	pushViaRelease(t, a)
	if left != 0 {
		t.Fatalf("%d absent reads never happened", left)
	}
	if len(*at) == 0 {
		t.Fatal("nothing pushed")
	}
	showsClaim(t, "at the push", (*at)[0], "bob", "B")
	showsClaim(t, "after", *bdA.beads["x-1"], "bob", "B")
	if warned(*ws, "claim ref is gone") {
		t.Errorf("warnings = %q: a display was taken down on one absent read", *ws)
	}
}

// Both reads finding no ref is the holder having released: corrected.
func TestSupersedeRecordIsCorrectedOnceTwoReadsFindTheRefGone(t *testing.T) {
	a, b, _, down, at, ws := supersededSetup(t, false)
	deleteRefOf(t, b, "x-1")
	*down = false
	pushViaRelease(t, a)
	showsNoClaim(t, "at the push", (*at)[0])
	if !warned(*ws, "claim ref is gone") {
		t.Errorf("warnings = %q", *ws)
	}
	if n := recordCount(t, a); n != 0 {
		t.Errorf("%d records left after a correction that landed", n)
	}
}

// A bead another bops process on this machine is working on is skipped, with
// a warning, not allowed to fail the push of another bead: its record is kept
// for the next push, which corrects it once the bead is free.
func TestSupersedeRecordOfABusyBeadIsSkippedAndKept(t *testing.T) {
	a, b, bdA, down, at, ws := supersededSetup(t, false)
	deleteRefOf(t, b, "x-1")
	*down = false
	unlock, err := a.store.LockBead("x-1") // another process's lock, as the file lock sees it
	if err != nil {
		t.Fatal(err)
	}
	pushViaRelease(t, a)
	if len(*at) == 0 {
		t.Fatal("the busy bead's record failed the push of another bead")
	}
	if !warned(*ws, "x-1: a claim display this machine wrote over a release could not be checked") {
		t.Errorf("warnings = %q", *ws)
	}
	if n := recordCount(t, a); n != 1 {
		t.Fatalf("%d records after the push, want the busy bead's kept", n)
	}
	unlock()
	*at = nil
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatalf("sync: %v", err)
	}
	showsNoClaim(t, "after the bead was free", *bdA.beads["x-1"])
	if n := recordCount(t, a); n != 0 {
		t.Errorf("%d records left once corrected and pushed", n)
	}
}

// A landing's ref gone is sweep's case: the display is left, the record
// cleared, with a warning.
func TestSupersedeRecordOfALandingWhoseRefIsGoneIsLeftForSweep(t *testing.T) {
	a, b, _, down, at, ws := supersededSetup(t, true)
	deleteRefOf(t, b, "x-1")
	*down = false
	pushViaRelease(t, a)
	showsLanding(t, "at the push", (*at)[0])
	if !warned(*ws, "left as it is for bops sweep") {
		t.Errorf("warnings = %q", *ws)
	}
	if n := recordCount(t, a); n != 0 {
		t.Errorf("%d records left", n)
	}
}

// A display someone changed since is not the record's to correct: nothing is
// written and the record is cleared.
func TestSupersedeRecordOfAChangedDisplayWritesNothing(t *testing.T) {
	a, b, bdA, down, _, ws := supersededSetup(t, false)
	deleteRefOf(t, b, "x-1")
	n := bdA.beads["x-1"]
	n.Assignee, n.Status, n.Labels = "carol", "open", nil
	updates := bdA.count("update x-1")
	*down = false
	pushViaRelease(t, a)
	if bdA.count("update x-1") != updates || bdA.beads["x-1"].Assignee != "carol" {
		t.Errorf("x-1 written: %+v", bdA.beads["x-1"])
	}
	if warned(*ws, "claim ref is gone") {
		t.Errorf("warnings = %q", *ws)
	}
	if c := recordCount(t, a); c != 0 {
		t.Errorf("%d records left", c)
	}
}

// A closed bead is not corrected, and its record is cleared.
func TestSupersedeRecordOfAClosedBeadWritesNothing(t *testing.T) {
	a, b, bdA, down, _, _ := supersededSetup(t, false)
	deleteRefOf(t, b, "x-1")
	bdA.beads["x-1"].Status = "closed"
	updates := bdA.count("update x-1")
	*down = false
	pushViaRelease(t, a)
	if bdA.count("update x-1") != updates {
		t.Errorf("a closed bead was written: %+v", bdA.beads["x-1"])
	}
	if c := recordCount(t, a); c != 0 {
		t.Errorf("%d records left", c)
	}
}

// A record naming no valid bead id is dropped with a warning and fails no push.
func TestSupersedeRecordWithAnInvalidBeadIDIsDropped(t *testing.T) {
	a, _, _, down, at, ws := supersededSetup(t, false)
	if err := a.store.SetSupersededDisplay(runstate.SupersededDisplay{Bead: "x-9.lock", SHA: "aaa"}); err != nil {
		t.Fatal(err)
	}
	*down = false
	pushViaRelease(t, a)
	if len(*at) == 0 {
		t.Fatal("nothing pushed")
	}
	if !warned(*ws, "not a bead id") {
		t.Errorf("warnings = %q", *ws)
	}
	recs, _ := a.store.SupersededDisplays()
	for _, r := range recs {
		if r.Bead == "x-9.lock" {
			t.Error("the invalid record was kept")
		}
	}
}

// failRecord is a state store that cannot record a superseding display.
type failRecord struct{ intent.HoldStore }

func (failRecord) SetSupersededDisplay(runstate.SupersededDisplay) error {
	return errors.New("state dir read-only")
}

// A display that cannot be recorded is not written: a sync dropping the moot
// hold keeps the hold, writes nothing and publishes nothing.
func TestSupersedingDisplayThatCannotBeRecordedIsNotWrittenBeforeDrop(t *testing.T) {
	a, bdA, down, at, _ := pendingThenTakenOver(t)
	*down = false
	a.env.Store = failRecord{a.env.Store}
	if _, err := intent.Sync(bg, a.env, false); err == nil {
		t.Fatal("sync answered ok with the display unrecorded")
	}
	if n := bdA.beads["x-1"]; n.Assignee == "bob" || slices.Contains(n.Labels, "run:B") {
		t.Errorf("a display was written unrecorded: %+v", n)
	}
	if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending {
		t.Errorf("hold = %+v, %v; want the moot hold kept", e, ok)
	}
	if len(*at) != 0 {
		t.Errorf("pushed %+v", *at)
	}
}

// The same for the check a push makes of a hold it keeps.
func TestSupersedingDisplayThatCannotBeRecordedIsNotWrittenBeforeAPush(t *testing.T) {
	a, bdA, down, at, _ := pendingThenTakenOver(t)
	*down = false
	a.env.Store = failRecord{a.env.Store}
	out, err := intent.Release(bg, a.env, "x-2", "scope")
	if err == nil && (out == nil || !out.LedgerPending) {
		t.Fatalf("release x-2: %+v, %v; want the push to fail", out, err)
	}
	if n := bdA.beads["x-1"]; n.Assignee == "bob" || slices.Contains(n.Labels, "run:B") {
		t.Errorf("a display was written unrecorded: %+v", n)
	}
	if len(*at) != 0 {
		t.Errorf("pushed %+v", *at)
	}
}

// A record written by another process of the clone after this push took its
// snapshot is not in the push: the landed push leaves it.
func TestLandedPushLeavesARecordWrittenAfterItsSnapshot(t *testing.T) {
	a, _, bdA, down, _, _ := supersededSetup(t, false)
	*down = false
	newer := time.Now().Add(time.Hour).UTC()
	replaced := false
	prev := bdA.fail
	bdA.fail = func(args []string) error {
		if len(args) > 1 && args[0] == "dolt" && args[1] == "push" && !replaced {
			replaced = true
			if err := a.store.SetSupersededDisplay(runstate.SupersededDisplay{Bead: "x-1", At: newer, SHA: "zzz", Run: "C", State: "held"}); err != nil {
				t.Error(err)
			}
		}
		if prev != nil {
			return prev(args)
		}
		return nil
	}
	pushViaRelease(t, a)
	if !replaced {
		t.Fatal("no push")
	}
	recs, err := a.store.SupersededDisplays()
	if err != nil || len(recs) != 1 || recs[0].SHA != "zzz" {
		t.Errorf("records = %+v, %v; want the newer record kept", recs, err)
	}
}

// A push that failed leaves the record for the next one.
func TestFailedPushLeavesTheSupersedeRecord(t *testing.T) {
	a, _, _, _, _, _ := supersededSetup(t, false)
	// supersededSetup's own failed sync already left it; one more failed push
	// (the remote is still down) must not lose it.
	_, _ = intent.Sync(bg, a.env, false)
	if n := recordCount(t, a); n != 1 {
		t.Errorf("%d records after another failed push, want 1", n)
	}
}
