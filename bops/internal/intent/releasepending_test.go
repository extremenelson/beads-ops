package intent_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// A plain release whose ledger push fails keeps its claim ref, release
// pending, so no other machine meets a remote ledger showing the claim with
// no ref; a sync that pushes then deletes it.
func TestReleaseKeepsTheRefUntilItsLedgerPushLands(t *testing.T) {
	for _, reason := range []string{"blocked", "scope", "abandoned", "human"} {
		t.Run(reason, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			mustClaim(t, a, "x-1")
			down := true
			var refAtPush []string
			pushFails(t, bd, a, "x-1", &down, &refAtPush)

			out, err := intent.ReleaseWithText(bg, a.env, "x-1", reason, "why it goes back")
			if err != nil || out.Outcome != intent.OutcomeReleased || !out.LedgerPending || !out.RefPending {
				t.Fatalf("%+v, %v", out, err)
			}
			if out.SavedTo != "" { // the text is in the local ledger; the push carries it
				t.Errorf("saved_to = %q, want none", out.SavedTo)
			}
			if !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "the claim ref stays until it lands") }) {
				t.Errorf("warnings = %q", out.Warnings)
			}
			sha := liveSHA(t, a, "x-1")
			if sha == "" {
				t.Fatal("the claim ref was deleted while the remote ledger may still show the claim")
			}
			if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending || e.SHA != sha {
				t.Fatalf("journal = %+v, %v; want release pending on the live ref", e, ok)
			}
			if n := bd.beads["x-1"]; n.Assignee != "" || slices.Contains(n.Labels, "run:A") {
				t.Errorf("local ledger = %+v, want released", n)
			}

			// A sync that cannot push keeps the ref; one that can deletes it.
			if _, err := intent.Sync(bg, a.env, false); err == nil || liveSHA(t, a, "x-1") == "" {
				t.Fatalf("sync with the remote down: %v; ref %q", err, liveSHA(t, a, "x-1"))
			}
			down = false
			s, err := intent.Sync(bg, a.env, false)
			if err != nil || len(s.LostClaims) != 0 {
				t.Fatalf("sync: %+v, %v", s, err)
			}
			if liveSHA(t, a, "x-1") != "" {
				t.Error("sync pushed the release but left the claim ref")
			}
			if len(refAtPush) == 0 || refAtPush[0] == "" {
				t.Errorf("ref at the first push that landed = %q, want it still there", refAtPush)
			}
			if _, ok := a.store.Entry("x-1"); ok {
				t.Error("hold kept after the release finished")
			}
			if n := bd.beads["x-1"]; n.Assignee != "" || slices.Contains(n.Labels, "run:A") {
				t.Errorf("sync showed the released claim again: %+v", n)
			}
		})
	}
}

// The next command on the bead from this clone pushes a pending release and
// then deletes its ref, as sync does: here the release's own repeat, which
// then answers as a replay.
func TestReleasePendingIsFinishedByTheNextCommandOnTheBead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	down := true
	var refAtPush []string
	pushFails(t, bd, a, "x-1", &down, &refAtPush)
	if out, err := intent.Release(bg, a.env, "x-1", "scope"); err != nil || !out.RefPending || liveSHA(t, a, "x-1") == "" {
		t.Fatalf("%+v, %v", out, err)
	}
	down = false
	out, err := intent.Release(bg, a.env, "x-1", "scope")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "x-1") != "" || len(refAtPush) == 0 || refAtPush[0] == "" {
		t.Errorf("ref %q; ref at push %q", liveSHA(t, a, "x-1"), refAtPush)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after the release finished")
	}
}

// A plain release whose local ledger write fails has not happened: the claim
// and its ref stay this run's, ledger pending, and the text is saved.
func TestReleaseKeepsTheClaimWhenItCannotWriteTheLedger(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	bd.fail = func(args []string) error {
		if args[0] == "comments" && args[1] == "add" && args[2] == "x-1" {
			return errors.New("dolt: database is locked")
		}
		return nil
	}
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "blocked", "why it goes back")
	if err == nil || out.SavedTo == "" {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "x-1") == "" {
		t.Fatal("ref deleted by a release that did not happen")
	}
	if e, ok := a.store.Entry("x-1"); !ok || e.ReleasePending || !e.LedgerPending {
		t.Fatalf("journal = %+v, %v; want the claim kept, ledger pending", e, ok)
	}
	// Its rerun, whose push fails, is the release now: the ref stays,
	// release pending, until a push lands.
	down := true
	var refAtPush []string
	pushFails(t, bd, a, "x-1", &down, &refAtPush)
	if out, err := intent.Release(bg, a.env, "x-1", "blocked"); err != nil || out.Outcome != intent.OutcomeReleased || !out.RefPending || liveSHA(t, a, "x-1") == "" {
		t.Fatalf("rerun with the push failing: %+v, %v; ref %q", out, err, liveSHA(t, a, "x-1"))
	}
	if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending || e.SHA != liveSHA(t, a, "x-1") {
		t.Fatalf("journal = %+v, %v; want release pending on the live ref", e, ok)
	}
	down = false
	if _, err := intent.Sync(bg, a.env, false); err != nil || liveSHA(t, a, "x-1") != "" {
		t.Fatalf("sync: %v; ref %q", err, liveSHA(t, a, "x-1"))
	}
}

// A repeat under another reason while a release waits on its push is not
// that release: it fails, and the ref stays.
func TestPendingReleaseRepeatUnderAnotherReasonIsNotReplayed(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	rejectPushes(bd, 100)
	first, err := intent.ReleaseWithText(bg, a.env, "x-1", "blocked", "BLOCKER: x")
	if err != nil || !first.RefPending {
		t.Fatalf("first: %+v, %v", first, err)
	}
	for _, out := range []func() (*intent.ReleaseOut, error){
		func() (*intent.ReleaseOut, error) {
			return intent.ReleaseOp(bg, a.env, "x-1", "scope", "BLOCKER: x", first.OpID)
		},
		func() (*intent.ReleaseOut, error) { return intent.Release(bg, a.env, "x-1", "scope") },
	} {
		if out, err := out(); err == nil || out.Replayed {
			t.Fatalf("other reason while pending: %+v, %v", out, err)
		}
	}
	if liveSHA(t, a, "x-1") == "" {
		t.Fatal("ref dropped while the push is still pending")
	}
}

// An earlier hold's release with the same derived op never stands in for the
// release now pending: after a re-claim released blocked, a repeat of the
// first hold's scope release is not answered replayed.
func TestPendingReleaseIsNotReplayedFromAnEarlierHold(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	if out, err := intent.Release(bg, a.env, "x-1", "scope"); err != nil || out.Outcome != intent.OutcomeReleased || out.RefPending {
		t.Fatalf("first release: %+v, %v", out, err)
	}
	n := bd.beads["x-1"]
	n.Labels = slices.DeleteFunc(n.Labels, func(l string) bool { return l == "bops:hold" })
	mustClaim(t, a, "x-1")
	rejectPushes(bd, 100)
	if out, err := intent.Release(bg, a.env, "x-1", "blocked"); err != nil || !out.RefPending {
		t.Fatalf("second release: %+v, %v", out, err)
	}
	if out, err := intent.Release(bg, a.env, "x-1", "scope"); err == nil || out.Replayed {
		t.Fatalf("an earlier hold's release stood in: %+v, %v", out, err)
	}
	if liveSHA(t, a, "x-1") == "" {
		t.Fatal("ref dropped while the push is still pending")
	}
}

// A repeat with text the pending release was written without replays, and
// saves the text, which is not on the ledger.
func TestPendingReleaseReplayWithNewTextSavesIt(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	rejectPushes(bd, 100)
	first, err := intent.ReleaseOp(bg, a.env, "x-1", "scope", "", "my-op")
	if err != nil || !first.RefPending {
		t.Fatalf("first: %+v, %v", first, err)
	}
	out, err := intent.ReleaseOp(bg, a.env, "x-1", "scope", "why it goes back", "my-op")
	if err != nil || !out.Replayed || !out.RefPending || out.SavedTo == "" {
		t.Fatalf("%+v, %v", out, err)
	}
}

// A repeat while this machine is offline, the ref read failing before any
// push, answers as the pending release it is, not unreachable.
func TestPendingReleaseRepeatOfflineIsReplayed(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	rejectPushes(bd, 100)
	if out, err := intent.Release(bg, a.env, "x-1", "blocked"); err != nil || !out.RefPending {
		t.Fatalf("first: %+v, %v", out, err)
	}
	a.git.offline = true
	out, err := intent.Release(bg, a.env, "x-1", "blocked")
	if err != nil || !out.Replayed || !out.RefPending || !out.LedgerPending {
		t.Fatalf("offline repeat: %+v, %v", out, err)
	}
	a.git.offline = false
	if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending {
		t.Fatalf("journal = %+v, %v; want release pending", e, ok)
	}
}

// A push that stops on a merge conflict needing a person keeps the ref, and
// the first answer and its repeat both say the ledger is stuck.
func TestReleasePushOnAStuckLedgerKeepsTheRefAndSaysSo(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "push" {
			return errors.New("Error: merge origin/main: merge conflicts in issues require operator resolution; merge aborted and working set restored")
		}
		return nil
	}
	stuck := func(out *intent.ReleaseOut) bool {
		return slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "until a person resolves it") })
	}
	out, err := intent.Release(bg, a.env, "x-1", "human")
	if err != nil || !out.RefPending || !out.LedgerPending || !stuck(out) || liveSHA(t, a, "x-1") == "" {
		t.Fatalf("first: %+v, %v", out, err)
	}
	out, err = intent.Release(bg, a.env, "x-1", "human")
	if err != nil || !out.Replayed || !out.RefPending || !stuck(out) || liveSHA(t, a, "x-1") == "" {
		t.Fatalf("repeat: %+v, %v", out, err)
	}
}
