package intent_test

import (
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// A plain release whose ledger push keeps failing keeps its claim ref, and
// sync refreshes that ref as it does a live claim's, so it does not go stale
// for another machine's reap to take over (bops-7dvh).
func TestSyncRefreshesAPendingReleasesRefSoReapDoesNotTakeIt(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1") // B's clock is three hours on
	down := true
	var refAtPush []string
	pushFails(t, a.bd, a, "x-1", &down, &refAtPush)
	if out, err := intent.Release(bg, a.env, "x-1", "scope"); err != nil || !out.RefPending {
		t.Fatalf("release: %+v, %v", out, err)
	}
	before := liveSHA(t, a, "x-1")

	// A's sync, still unable to push, stamps the ref 2.5 hours on.
	later(a, 150*time.Minute)
	a.env.Lock.Now = a.env.Now
	if _, err := intent.Sync(bg, a.env, false); err == nil {
		t.Fatal("sync pushed through a down remote")
	}
	after := liveSHA(t, a, "x-1")
	if after == "" || after == before {
		t.Fatalf("ref %q after the sync, was %q; want it refreshed", after, before)
	}
	if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending || e.SHA != after || !e.ReleaseOwn(a.env.Run.ID) || e.Refreshing {
		t.Fatalf("journal = %+v, %v; want the release still pending on the refreshed ref", e, ok)
	}

	// B sees the bead claimed and the ref half an hour old: not stale.
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Released) != 0 || len(out.Failed) != 0 {
		t.Fatalf("reap took a pending release's refreshed ref: %+v", out)
	}
	if n := bdB.beads["x-1"]; n.Assignee != "tester" {
		t.Errorf("reap wrote the ledger: %+v", n)
	}
	if got := liveSHA(t, a, "x-1"); got != after {
		t.Errorf("ref %q after reap, want %q", got, after)
	}

	// The refreshed hold is still this release's: the next sync that pushes
	// deletes the ref.
	down = false
	if _, err := intent.Sync(bg, a.env, false); err != nil || liveSHA(t, a, "x-1") != "" {
		t.Fatalf("sync: %v; ref %q", err, liveSHA(t, a, "x-1"))
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after the release finished")
	}
}

// Without the refresh the same ref is stale, so reap would take it: the test
// above is about the refresh and not the clocks.
func TestReapTakesAPendingReleasesRefThatWasNotRefreshed(t *testing.T) {
	a, b, _ := reapWorld(t, "x-1")
	down := true
	var refAtPush []string
	pushFails(t, a.bd, a, "x-1", &down, &refAtPush)
	if out, err := intent.Release(bg, a.env, "x-1", "scope"); err != nil || !out.RefPending {
		t.Fatalf("release: %+v, %v", out, err)
	}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if err != nil || len(out.Released) != 1 {
		t.Fatalf("%+v, %v; want the stale ref taken", out, err)
	}
}

// Note, land and claim go on beside a plain release waiting on its push, as
// beside a done one: they warn ledger_pending, and note works offline.
func TestNoteAndLandWarnBesideAPlainReleaseWaitingOnItsPush(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	down := true
	var refAtPush []string
	pushFails(t, bd, a, "x-1", &down, &refAtPush)
	if out, err := intent.Release(bg, a.env, "x-1", "scope"); err != nil || !out.RefPending {
		t.Fatalf("release: %+v, %v", out, err)
	}
	out, err := intent.Note(bg, a.env, "x-1", "hi\n\nNEXT: none")
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "not held by this run") {
		t.Fatalf("note: %+v, %v; want refused, not held", out, err)
	}
	ledgerPendingWarned(t, out.Warnings)

	land, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: "https://github.com/o/r/pull/2", SHA: "def5678"})
	if err != nil || land.Outcome != intent.OutcomeRefused {
		t.Fatalf("land: %+v, %v; want refused, not held", land, err)
	}
	ledgerPendingWarned(t, land.Warnings)

	a.git.offline = true
	off, err := intent.Note(bg, a.env, "x-1", "hi\n\nNEXT: none")
	if err != nil || off.Outcome != intent.OutcomeRefused {
		t.Fatalf("offline note: %+v, %v; want refused, not held", off, err)
	}
	ledgerPendingWarned(t, off.Warnings)
	if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending {
		t.Errorf("journal = %+v, %v; want the release still pending", e, ok)
	}
}
