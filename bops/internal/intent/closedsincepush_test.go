package intent_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// No command but sync pulls before it finishes a pending release --reason
// done, so a bead closed by hand in another clone can still read in progress
// here: the display goes on with bops:landing, and the push's retry pull
// merges the close in under it. The bead is read again after such a push,
// and a closed one loses bops:landing and is pushed again.

// handClosedElsewhere closes x-1 by hand in clone B and pushes it, a close
// clone A's ledger has not pulled. A's next push is rejected until a pull
// merges it in as Dolt does: the status from B, A's own label and comment
// writes kept. It returns the number of pulls A has made since.
func handClosedElsewhere(t *testing.T, bdA, bdB *fakeBD) func() int {
	t.Helper()
	if _, err := bdB.Run(bg, "close", "x-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := bdB.Run(bg, "dolt", "push"); err != nil {
		t.Fatal(err)
	}
	behind := true
	before := bdA.fail
	bdA.fail = func(args []string) error {
		if behind && args[0] == "dolt" && args[1] == "push" {
			return errors.New("rejected: non-fast-forward")
		}
		if before != nil {
			return before(args)
		}
		return nil
	}
	bdA.onPull = func() {
		if behind {
			bdA.beads["x-1"].Status = bdB.beads["x-1"].Status
			behind = false
		}
	}
	start := bdA.count("dolt pull")
	return func() int { return bdA.count("dolt pull") - start }
}

// twoClones gives clone A, with its own ledger, and clone B's ledger, both
// with x-1 open.
func twoClones(t *testing.T) (*rig, *fakeBD, *fakeBD) {
	t.Helper()
	remote := bareRemote(t)
	bdA, bdB := newBD(), newBD()
	bdA.add("x-1")
	bdB.add("x-1")
	return client(t, remote, "A", bdA), bdA, bdB
}

// A note finishing an owed done display, on a bead closed by hand in clone
// B and pushed, ends with the bead closed and without bops:landing.
func TestFinishingADoneReleaseMeetsAHandCloseFromAnotherClone(t *testing.T) {
	a, bdA, bdB := twoClones(t)
	doneDisplayFails(t, a, bdA, "")()
	pulls := handClosedElsewhere(t, bdA, bdB)
	if _, err := intent.Note(bg, a.env, "x-1", "hi\n\nNEXT: none"); err != nil {
		t.Fatal(err)
	}
	if pulls() != 1 {
		t.Errorf("pulls = %d; want only the push's retry pull", pulls())
	}
	closedReleased(t, bdA.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	landingStays(t, a, "x-1") // for gc, as on any closed bead finishDone ends on
	// The cleanup was pushed: the last push follows the last write.
	writes, pushes := lastIndex(bdA.calls, "update"), lastIndex(bdA.calls, "dolt push")
	if pushes < writes {
		t.Errorf("calls = %v; want a push after the cleanup", bdA.calls)
	}
}

// lastIndex is the index of the last call starting with prefix, or -1.
func lastIndex(calls [][]string, prefix string) int {
	for i := len(calls) - 1; i >= 0; i-- {
		if strings.HasPrefix(strings.Join(calls[i], " "), prefix) {
			return i
		}
	}
	return -1
}

// With no close elsewhere the push lands first try: no pull, and the
// display keeps bops:landing for sweep.
func TestFinishingADoneReleaseWithoutACloseElsewherePullsNothing(t *testing.T) {
	a, bdA, _ := twoClones(t)
	doneDisplayFails(t, a, bdA, "")()
	start := bdA.count("dolt pull")
	if _, err := intent.Note(bg, a.env, "x-1", "hi\n\nNEXT: none"); err != nil {
		t.Fatal(err)
	}
	if n := bdA.count("dolt pull") - start; n != 0 {
		t.Errorf("pulls = %d; want none", n)
	}
	doneReleased(t, bdA.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// The release itself meets the same close when its push pulls it in.
func TestADoneReleaseMeetsAHandCloseFromAnotherClone(t *testing.T) {
	a, bdA, bdB := twoClones(t)
	mustClaim(t, a, "x-1")
	markLanded(bdA.beads["x-1"])
	pulls := handClosedElsewhere(t, bdA, bdB)
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || out.LedgerPending || len(out.Warnings) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if pulls() != 1 {
		t.Errorf("pulls = %d; want only the push's retry pull", pulls())
	}
	closedReleased(t, bdA.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// A cleanup whose write fails keeps the hold, its display written, and the
// next command checks again and cleans it up, with no pull of its own.
func TestACleanupAfterAHandCloseWhoseWriteFailsIsRetried(t *testing.T) {
	for _, cmd := range []string{"release", "note"} {
		t.Run(cmd, func(t *testing.T) {
			a, bdA, bdB := twoClones(t)
			if cmd == "note" {
				doneDisplayFails(t, a, bdA, "")()
			} else {
				mustClaim(t, a, "x-1")
				markLanded(bdA.beads["x-1"])
			}
			pulls := handClosedElsewhere(t, bdA, bdB)
			pulled := bdA.fail
			failing := true
			bdA.fail = func(args []string) error {
				if failing && args[0] == "update" && !slices.Contains(args, "--add-label") && slices.Contains(args, "bops:landing") {
					return errors.New("bd: database is locked")
				}
				return pulled(args)
			}
			if cmd == "note" {
				out, err := intent.Note(bg, a.env, "x-1", "hi\n\nNEXT: none")
				if err != nil {
					t.Fatal(err)
				}
				ledgerPendingWarned(t, out.Warnings)
			} else {
				out, err := intent.Release(bg, a.env, "x-1", "done")
				if err != nil || !out.LedgerPending || !strings.Contains(strings.Join(out.Warnings, "\n"), "ledger cleanup pending") {
					t.Fatalf("%+v, %v", out, err)
				}
			}
			if e, ok := a.store.Entry("x-1"); !ok || e.LedgerPending || !e.ReleasePending {
				t.Fatalf("hold = %+v, %v; want it kept, its display written", e, ok)
			}
			if !slices.Contains(bdA.beads["x-1"].Labels, "bops:landing") {
				t.Fatalf("labels = %v; want the failed cleanup to leave bops:landing", bdA.beads["x-1"].Labels)
			}
			failing = false
			if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
				t.Fatalf("%+v, %v", out, err)
			}
			closedReleased(t, bdA.beads["x-1"], "A")
			if _, ok := a.store.Entry("x-1"); ok {
				t.Error("hold kept")
			}
			if pulls() != 2 { // the push's retry pull, then sync's own
				t.Errorf("pulls = %d", pulls())
			}
		})
	}
}

// A bead reopened and claimed by another run since keeps that claim: the
// check after the pull leaves a closed bead showing another run alone.
func TestACloseElsewhereWithAnotherRunsClaimIsLeft(t *testing.T) {
	for _, cmd := range []string{"note", "release"} {
		t.Run(cmd, func(t *testing.T) {
			a, bdA, bdB := twoClones(t)
			if cmd == "note" {
				doneDisplayFails(t, a, bdA, "")()
			} else {
				mustClaim(t, a, "x-1")
				markLanded(bdA.beads["x-1"])
			}
			pulls := handClosedElsewhere(t, bdA, bdB)
			merge := bdA.onPull
			bdA.onPull = func() {
				merge()
				n := bdA.beads["x-1"]
				n.Labels = append(n.Labels, "run:C")
			}
			var warnings []string
			if cmd == "note" {
				out, err := intent.Note(bg, a.env, "x-1", "hi\n\nNEXT: none")
				if err != nil {
					t.Fatal(err)
				}
				warnings = out.Warnings
			} else {
				out, err := intent.Release(bg, a.env, "x-1", "done")
				if err != nil || out.LedgerPending {
					t.Fatalf("%+v, %v", out, err)
				}
				warnings = out.Warnings
			}
			if len(warnings) != 0 || pulls() != 1 {
				t.Fatalf("warnings %q, %d pulls; want the push to land after one pull", warnings, pulls())
			}
			if n := bdA.beads["x-1"]; !slices.Contains(n.Labels, "run:C") || !slices.Contains(n.Labels, "bops:landing") {
				t.Errorf("labels = %v; want another run's claim left as it is", n.Labels)
			}
			if _, ok := a.store.Entry("x-1"); ok {
				t.Error("hold kept")
			}
		})
	}
}

// A push that pulled in something else leaves the display as it is.
func TestAPullingPushOnABeadStillInProgressKeepsTheLanding(t *testing.T) {
	for _, lockOff := range []bool{false, true} {
		t.Run(map[bool]string{false: "lock on", true: "lock off"}[lockOff], func(t *testing.T) {
			bd := newBD()
			bd.add("x-1")
			var env *intent.Env
			if lockOff {
				bd.remotes = `[{"name":"origin","url":"git+file:///elsewhere"}]`
				r := lockOffRig(t, "A", bd)
				env = r.env
				if out, err := intent.Claim(bg, env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
					t.Fatalf("%+v, %v", out, err)
				}
			} else {
				a := client(t, bareRemote(t), "A", bd)
				env = a.env
				mustClaim(t, a, "x-1")
			}
			markLanded(bd.beads["x-1"])
			rejectPushes(bd, 1)
			out, err := intent.Release(bg, env, "x-1", "done")
			if err != nil || out.LedgerPending || strings.Contains(strings.Join(out.Warnings, "\n"), "pending") {
				t.Fatalf("%+v, %v", out, err)
			}
			if bd.count("dolt pull") == 0 {
				t.Fatal("no retry pull")
			}
			doneReleased(t, bd.beads["x-1"], "A")
		})
	}
}

// A cleanup whose re-read or second push fails keeps the hold, and sync
// finishes it.
func TestACleanupAfterAHandCloseWhoseReadOrPushFailsIsRetried(t *testing.T) {
	for _, step := range []string{"show", "dolt push"} {
		t.Run(step, func(t *testing.T) {
			a, bdA, bdB := twoClones(t)
			mustClaim(t, a, "x-1")
			markLanded(bdA.beads["x-1"])
			handClosedElsewhere(t, bdA, bdB)
			merged := bdA.fail
			// "show" fails the read after the pull; "dolt push" fails the
			// push after the cleanup's write.
			armed, failing := false, true
			bdA.onPull = func(merge func()) func() {
				return func() { merge(); armed = armed || step == "show" }
			}(bdA.onPull)
			bdA.fail = func(args []string) error {
				cleanup := args[0] == "update" && !slices.Contains(args, "--add-label") && slices.Contains(args, "bops:landing")
				if cleanup && step == "dolt push" {
					armed = true
				}
				if failing && armed && strings.HasPrefix(strings.Join(args, " "), step) {
					return errors.New("bd: database is locked")
				}
				return merged(args)
			}
			out, err := intent.Release(bg, a.env, "x-1", "done")
			if err != nil || !out.LedgerPending || !strings.Contains(strings.Join(out.Warnings, "\n"), "ledger cleanup pending") {
				t.Fatalf("%+v, %v", out, err)
			}
			if e, ok := a.store.Entry("x-1"); !ok || e.LedgerPending || !e.ReleasePending {
				t.Fatalf("hold = %+v, %v; want it kept, its display written", e, ok)
			}
			failing = false
			if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
				t.Fatalf("%+v, %v", out, err)
			}
			closedReleased(t, bdA.beads["x-1"], "A")
			if _, ok := a.store.Entry("x-1"); ok {
				t.Error("hold kept")
			}
		})
	}
}

// A failed cleanup's hold whose landing ref gc deleted since (the bead is
// closed) is still cleaned up, not just dropped.
func TestACleanupPendingWhoseLandingRefWentIsStillCleanedUp(t *testing.T) {
	a, bdA, bdB := twoClones(t)
	mustClaim(t, a, "x-1")
	markLanded(bdA.beads["x-1"])
	handClosedElsewhere(t, bdA, bdB)
	merged := bdA.fail
	failing := true
	bdA.fail = func(args []string) error {
		if failing && args[0] == "update" && !slices.Contains(args, "--add-label") && slices.Contains(args, "bops:landing") {
			return errors.New("bd: database is locked")
		}
		return merged(args)
	}
	if out, err := intent.Release(bg, a.env, "x-1", "done"); err != nil || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	failing = false
	git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	closedReleased(t, bdA.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// A bead deleted from the ledger does not keep a finished display's hold
// forever: the check after the push finds nothing to clean up.
func TestFinishingADoneReleaseOfADeletedBeadDropsTheHold(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	donePushFails(t, a, bd)
	bd.fail = func(args []string) error { // bd delete x-1 since; pushes land again
		if args[0] == "show" && slices.Contains(args, "x-1") {
			return errors.New("Error: no issues found matching the provided IDs")
		}
		return nil
	}
	if out, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// A close this clone's ledger first shows after the release's closed check
// and before its display write gets no bops:landing either.
func TestADoneReleaseWhoseBeadClosesBeforeItsDisplayAddsNoLanding(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	a.git.beforePush = func() { bd.beads["x-1"].Status = "closed" } // the ref going landing
	if out, err := intent.Release(bg, a.env, "x-1", "done"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	closedReleased(t, bd.beads["x-1"], "A")
}

// With the lock off the release publishes its own display, holding nothing
// to finish it later, and is checked the same way after a pulling push.
func TestALockOffDoneReleaseMeetsAHandCloseFromAnotherClone(t *testing.T) {
	bdA, bdB := newBD(), newBD()
	bdA.add("x-1")
	bdB.add("x-1")
	bdA.remotes = `[{"name":"origin","url":"git+file:///elsewhere"}]`
	a := lockOffRig(t, "A", bdA)
	if out, err := intent.Claim(bg, a.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	markLanded(bdA.beads["x-1"])
	pulls := handClosedElsewhere(t, bdA, bdB)
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	if pulls() != 1 {
		t.Errorf("pulls = %d; want only the push's retry pull", pulls())
	}
	closedReleased(t, bdA.beads["x-1"], "A")
}

// cleanupFails releases x-1 done on A after B's hand close, with the
// cleanup's write failing, leaving the hold kept with its display written.
// Setting *failing false lets the write through again.
func cleanupFails(t *testing.T) (*rig, *fakeBD, *bool) {
	t.Helper()
	a, bdA, bdB := twoClones(t)
	mustClaim(t, a, "x-1")
	markLanded(bdA.beads["x-1"])
	handClosedElsewhere(t, bdA, bdB)
	merged := bdA.fail
	failing := true
	bdA.fail = func(args []string) error {
		if failing && args[0] == "update" && !slices.Contains(args, "--add-label") && slices.Contains(args, "bops:landing") {
			return errors.New("bd: database is locked")
		}
		return merged(args)
	}
	if out, err := intent.Release(bg, a.env, "x-1", "done"); err != nil || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	return a, bdA, &failing
}

// Once the landing ref is gone, a bead read that fails keeps the hold that
// retries the cleanup, rather than drop it as a lost claim.
func TestACleanupPendingWhoseRefWentAndReadFailsKeepsTheHold(t *testing.T) {
	a, bdA, failing := cleanupFails(t)
	*failing = false
	git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
	reading := true
	bdA.fail = func(args []string) error {
		if reading && args[0] == "show" {
			return errors.New("bd: database is locked")
		}
		return nil
	}
	if out, err := intent.Sync(bg, a.env, false); err == nil && len(out.LostClaims) != 0 {
		t.Fatalf("%+v; the hold was dropped as lost", out)
	}
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Fatal("hold dropped on a failed read")
	}
	reading = false
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	closedReleased(t, bdA.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// claim --resume does not take back a landing whose cleanup after a close
// elsewhere is unfinished: it would claim a closed bead and drop the hold
// that retries the cleanup.
func TestResumeRefusesWhileACleanupAfterACloseElsewhereIsPending(t *testing.T) {
	a, bdA, failing := cleanupFails(t)
	landing := liveSHA(t, a, "x-1")
	if out, err := intent.ClaimResume(bg, a.env, "x-1"); err == nil && out.Outcome == intent.OutcomeClaimed {
		t.Fatalf("%+v; resumed a closed bead with its cleanup pending", out)
	}
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Fatal("hold dropped")
	}
	if liveSHA(t, a, "x-1") != landing {
		t.Error("the landing ref changed")
	}
	*failing = false
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	closedReleased(t, bdA.beads["x-1"], "A")
}

// A close another process on this clone's ledger merged in between the
// display write and the push (the push then lands first try, pulling
// nothing) is cleaned up too.
func TestACloseMergedInByAnotherProcessBeforeThePushIsCleanedUp(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	merged, pulls := false, bd.count("dolt pull")
	bd.fail = func(args []string) error {
		if !merged && args[0] == "dolt" && args[1] == "push" {
			bd.beads["x-1"].Status, merged = "closed", true
		}
		return nil
	}
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	if n := bd.count("dolt pull") - pulls; n != 0 {
		t.Errorf("pulls = %d; want none", n)
	}
	closedReleased(t, bd.beads["x-1"], "A")
}

// claim --resume refuses too when the cleanup is owed and the finish's own
// push fails before it can be retried.
func TestResumeRefusesWhenACleanupIsOwedAndThePushFails(t *testing.T) {
	a, bdA, failing := cleanupFails(t)
	*failing = false
	bdA.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "push" {
			return errors.New("remote down")
		}
		return nil
	}
	landing := liveSHA(t, a, "x-1")
	if out, err := intent.ClaimResume(bg, a.env, "x-1"); err == nil && out.Outcome == intent.OutcomeClaimed {
		t.Fatalf("%+v; resumed a closed bead with its cleanup owed", out)
	}
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Fatal("hold dropped")
	}
	if liveSHA(t, a, "x-1") != landing {
		t.Error("the landing ref changed")
	}
}

// A done hold whose landing ref is gone and whose bead bd says no longer
// exists is dropped, not kept for good.
func TestACleanupPendingWhoseRefWentAndBeadIsDeletedDropsTheHold(t *testing.T) {
	a, bdA, failing := cleanupFails(t)
	*failing = false
	git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
	bdA.fail = func(args []string) error {
		if args[0] == "show" && slices.Contains(args, "x-1") {
			return errors.New("Error: no issues found matching the provided IDs")
		}
		return nil
	}
	if out, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept for a deleted bead")
	}
}

// lockOffClosedElsewhere claims and lands x-1 on a lock-off rig whose next
// push meets B's hand close.
func lockOffClosedElsewhere(t *testing.T) (*intent.Env, *fakeBD) {
	t.Helper()
	bdA, bdB := newBD(), newBD()
	bdA.add("x-1")
	bdB.add("x-1")
	bdA.remotes = `[{"name":"origin","url":"git+file:///elsewhere"}]`
	a := lockOffRig(t, "A", bdA)
	if out, err := intent.Claim(bg, a.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	markLanded(bdA.beads["x-1"])
	handClosedElsewhere(t, bdA, bdB)
	return a.env, bdA
}

// With the lock off, another run's claim merged in is left as it is.
func TestALockOffCloseElsewhereWithAnotherRunsClaimIsLeft(t *testing.T) {
	env, bdA := lockOffClosedElsewhere(t)
	merge := bdA.onPull
	bdA.onPull = func() {
		merge()
		bdA.beads["x-1"].Labels = append(bdA.beads["x-1"].Labels, "run:C")
	}
	if out, err := intent.Release(bg, env, "x-1", "done"); err != nil || out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	if n := bdA.beads["x-1"]; !slices.Contains(n.Labels, "run:C") || !slices.Contains(n.Labels, "bops:landing") {
		t.Errorf("labels = %v; want another run's claim left as it is", n.Labels)
	}
}

// With the lock off a failed cleanup is a warning: no hold retries it.
func TestALockOffCleanupThatFailsWarns(t *testing.T) {
	env, bdA := lockOffClosedElsewhere(t)
	merged := bdA.fail
	bdA.fail = func(args []string) error {
		if args[0] == "update" && !slices.Contains(args, "--add-label") && slices.Contains(args, "bops:landing") {
			return errors.New("bd: database is locked")
		}
		return merged(args)
	}
	out, err := intent.Release(bg, env, "x-1", "done")
	if err != nil || !out.LedgerPending || !strings.Contains(strings.Join(out.Warnings, "\n"), "ledger cleanup pending") {
		t.Fatalf("%+v, %v", out, err)
	}
}
