package intent_test

import (
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// showsNoClaim fails t unless n shows no holder: no assignee, no run label,
// not in progress.
func showsNoClaim(t *testing.T, what string, n bead) {
	t.Helper()
	if n.Assignee != "" || n.Status == "in_progress" {
		t.Errorf("%s: ledger shows %+v, want no holder (no assignee, not in progress)", what, n)
	}
	for _, l := range n.Labels {
		if strings.HasPrefix(l, "run:") {
			t.Errorf("%s: ledger keeps %s", what, l)
		}
	}
}

// supersededThenFailedPush leaves A's moot release of x-1 superseded, by a
// sync whose push failed, with B's claim display on A's ledger and A's hold
// dropped: the display is local only, and nothing in A's journal owes it any
// more.
func supersededThenFailedPush(t *testing.T) (a *rig, bdA *fakeBD, down *bool, at *[]bead, ws *[]string) {
	t.Helper()
	a, bdA, down, at, ws = pendingThenTakenOver(t)
	if _, err := intent.Sync(bg, a.env, false); err == nil {
		t.Fatal("sync answered ok while the remote was down")
	}
	if len(*at) != 0 {
		t.Fatalf("pushed %+v with the remote down", *at)
	}
	showsClaim(t, "on A's ledger after the failed push", *bdA.beads["x-1"], "bob", "B")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Fatal("lost hold kept: only the superseding display is owed now")
	}
	return a, bdA, down, at, ws
}

// deleteHolderRef is the holder of x-1's claim ref releasing it on its own
// machine: the ref is gone.
func deleteHolderRef(t *testing.T, a *rig, id string) {
	t.Helper()
	res, err := a.env.Lock.Delete(bg, id, liveSHA(t, a, id))
	if err != nil || res.Outcome != lock.Gone {
		t.Fatalf("delete ref: %+v, %v", res, err)
	}
}

// A superseding display left local by a failed push is checked against the
// claim ref again before the next push: the holder having released
// elsewhere meanwhile, the display it showed is corrected, not published.
func TestFailedSupersedeThenHolderReleasesIsCorrectedBeforeTheNextPush(t *testing.T) {
	a, bdA, down, at, ws := supersededThenFailedPush(t)
	deleteHolderRef(t, a, "x-1")
	*down = false
	if out, err := intent.Release(bg, a.env, "x-2", "blocked"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if len(*at) == 0 {
		t.Fatal("nothing pushed")
	}
	showsNoClaim(t, "at the push", (*at)[0])
	showsNoClaim(t, "after", *bdA.beads["x-1"])
	if !warned(*ws, "x-1: a claim display this machine wrote") {
		t.Errorf("warnings = %q", *ws)
	}
}

// The holder having moved on to another run's claim, the display follows the
// ref's present holder.
func TestFailedSupersedeThenAnotherRunTakesOverIsCorrectedToIt(t *testing.T) {
	a, _, down, at, ws := supersededThenFailedPush(t)
	takeOver(t, a, "x-1") // run A's own ref now, at a new sha, actor tester
	*down = false
	if out, err := intent.Release(bg, a.env, "x-2", "blocked"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if len(*at) == 0 {
		t.Fatal("nothing pushed")
	}
	showsClaim(t, "at the push", (*at)[0], "tester", "A")
	if !warned(*ws, "x-1: a claim display this machine wrote") {
		t.Errorf("warnings = %q", *ws)
	}
}

// A display whose ref is still the holder it showed is left alone, and the
// record clears once a push lands, so a later change to the bead is not
// touched by a check with nothing left to check.
func TestSupersedeRecordClearsOnceTheDisplayLanded(t *testing.T) {
	a, bdA, down, at, ws := supersededThenFailedPush(t)
	*down = false
	if out, err := intent.Release(bg, a.env, "x-2", "blocked"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if len(*at) == 0 {
		t.Fatal("nothing pushed")
	}
	showsClaim(t, "at the push", (*at)[0], "bob", "B")
	if warned(*ws, "x-1: a claim display this machine wrote") {
		t.Errorf("warnings = %q: a ref still the display's holder's needs no correction", *ws)
	}
	// The holder releases after the display landed: the record is gone, so
	// the next push leaves the bead's ledger display as it is.
	deleteHolderRef(t, a, "x-1")
	bdA.beads["x-1"].Assignee = "carol"
	if out, err := intent.Release(bg, a.env, "x-2", "scope"); err != nil {
		t.Fatalf("second release: %+v, %v", out, err)
	}
	if got := bdA.beads["x-1"].Assignee; got != "carol" {
		t.Errorf("a landed display was corrected again: assignee %q", got)
	}
}

// A claim ref that cannot be read fails the push with nothing published, as
// every other check of a release left on this machine's ledger does, and the
// record stays for the next push.
func TestSupersedeRecordWithAnUnreadableRefFailsThePush(t *testing.T) {
	a, _, down, at, _ := supersededThenFailedPush(t)
	*down = false
	git := a.env.Lock.Git
	a.env.Lock.Git = unreadableRef{git}
	_, err := intent.Sync(bg, a.env, false)
	if err == nil || !strings.Contains(err.Error(), "x-1") {
		t.Fatalf("sync answered %v with the display unchecked; want an error naming x-1", err)
	}
	if len(*at) != 0 {
		t.Errorf("the ledger was pushed with the display unchecked: %+v", *at)
	}
	// Once the ref reads again the record is still there to check.
	a.env.Lock.Git = git
	deleteHolderRef(t, a, "x-1")
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if len(*at) == 0 {
		t.Fatal("the retry pushed nothing")
	}
	showsNoClaim(t, "at the retry's push", (*at)[0])
}
