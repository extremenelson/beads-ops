package intent_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// failReleasedComment makes bd refuse the bops:released comment of x-1 while
// *broken is set; every other write goes through.
func failReleasedComment(t *testing.T, bd *fakeBD, broken *bool) {
	t.Helper()
	t.Cleanup(intent.SetReleaseCommentRollForward(true))
	bd.fail = func(args []string) error {
		if *broken && len(args) > 2 && args[0] == "comments" && args[1] == "add" && args[2] == "x-1" {
			return errors.New("bd comments add: boom")
		}
		return nil
	}
}

// A release whose bd update lands and whose bops:released comment fails is
// finished, not kept as a claim: the update stands, the comment is owed, and
// the next sync writes it, pushes, and deletes the ref, never redisplaying
// the bead as held (bops-5l73).
func TestReleaseWhoseCommentFailsAfterItsUpdateRollsForward(t *testing.T) {
	for _, reason := range []string{"blocked", "human", "scope", "abandoned"} {
		t.Run(reason, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			mustClaim(t, a, "x-1")
			broken := true
			failReleasedComment(t, bd, &broken)

			out, err := intent.ReleaseWithText(bg, a.env, "x-1", reason, "why it goes back")
			if err != nil || out.Outcome != intent.OutcomeReleased || !out.LedgerPending || !out.RefPending {
				t.Fatalf("%+v, %v", out, err)
			}
			if out.SavedTo == "" {
				t.Error("the text is in no ledger comment, so it should be saved to a file")
			}
			n := bd.beads["x-1"]
			wantStatus := map[string]string{"blocked": "blocked", "human": "open", "scope": "open", "abandoned": "open"}[reason]
			if n.Assignee != "" || n.Status != wantStatus || slices.Contains(n.Labels, "run:A") {
				t.Fatalf("ledger = %+v, want the release's update", n)
			}
			if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending || e.LedgerPending {
				t.Fatalf("journal = %+v, %v; want release pending, no claim display owed", e, ok)
			}
			if liveSHA(t, a, "x-1") == "" {
				t.Fatal("the ref went before its ledger push")
			}

			// Sync while the comment still fails keeps everything as it was.
			_, _ = intent.Sync(bg, a.env, false)
			if releasedComments(n) != 0 {
				t.Fatalf("a comment landed while bd refuses it: %v", n.Comments)
			}
			if n.Assignee != "" || n.Status != wantStatus || slices.Contains(n.Labels, "run:A") {
				t.Fatalf("sync redisplayed the claim: %+v", n)
			}
			if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending || e.ReleaseComment == "" {
				t.Fatalf("a failed sync lost the owed comment: %+v, %v", e, ok)
			}
			if liveSHA(t, a, "x-1") == "" {
				t.Fatal("a failed sync deleted the ref before the comment was written")
			}

			broken = false
			s, err := intent.Sync(bg, a.env, false)
			if err != nil || len(s.LostClaims) != 0 {
				t.Fatalf("sync: %+v, %v", s, err)
			}
			if n.Assignee != "" || n.Status != wantStatus || slices.Contains(n.Labels, "run:A") {
				t.Errorf("sync redisplayed the claim: %+v", n)
			}
			if got := releasedComments(n); got != 1 {
				t.Errorf("released comments = %d, want 1: %v", got, n.Comments)
			}
			if liveSHA(t, a, "x-1") != "" {
				t.Error("sync left the claim ref")
			}
			if _, ok := a.store.Entry("x-1"); ok {
				t.Error("hold kept after the release finished")
			}

			// The rerun finds the comment sync wrote and replays.
			again, err := intent.ReleaseWithText(bg, a.env, "x-1", reason, "why it goes back")
			if err != nil || again.Outcome != intent.OutcomeReleased || !again.Replayed {
				t.Fatalf("rerun: %+v, %v", again, err)
			}
			if got := releasedComments(n); got != 1 {
				t.Errorf("rerun wrote another comment: %v", n.Comments)
			}
		})
	}
}

// A rerun of the release while its comment is still owed writes the comment
// as it finishes the release, and answers as a replay.
func TestRerunOfAReleaseWithAnOwedCommentFinishesItAndReplays(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	broken := true
	failReleasedComment(t, bd, &broken)
	if out, err := intent.Release(bg, a.env, "x-1", "blocked"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	broken = false
	out, err := intent.Release(bg, a.env, "x-1", "blocked")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("rerun: %+v, %v", out, err)
	}
	n := bd.beads["x-1"]
	if got := releasedComments(n); got != 1 {
		t.Errorf("released comments = %d, want 1: %v", got, n.Comments)
	}
	if n.Status != "blocked" || n.Assignee != "" {
		t.Errorf("ledger = %+v", n)
	}
	if liveSHA(t, a, "x-1") != "" {
		t.Error("the rerun left the claim ref")
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// Any other bead's push from the clone before sync does not undo the release:
// the bead stays released, never shown as held.
func TestUnrelatedPushDoesNotRedisplayAReleaseWithAnOwedComment(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	broken := true
	failReleasedComment(t, bd, &broken)
	if _, err := intent.Release(bg, a.env, "x-1", "blocked"); err != nil {
		t.Fatal(err)
	}
	mustClaim(t, a, "x-2")
	if _, err := intent.Release(bg, a.env, "x-2", "blocked"); err != nil {
		t.Fatal(err)
	}
	if n := bd.beads["x-1"]; n.Status != "blocked" || n.Assignee != "" {
		t.Errorf("x-1 redisplayed: %+v", n)
	}
}

// A done release whose update lands and whose comment fails keeps its display
// owed; sync writes the comment and does not show the claim again.
func TestDoneReleaseWhoseCommentFailsAfterItsUpdateIsFinishedBySync(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	broken := true
	failReleasedComment(t, bd, &broken)
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	n := bd.beads["x-1"]
	if n.Assignee != "" || !slices.Contains(n.Labels, "bops:landing") || slices.Contains(n.Labels, "run:A") {
		t.Fatalf("ledger = %+v, want the done update", n)
	}
	broken = false
	if s, err := intent.Sync(bg, a.env, false); err != nil || len(s.LostClaims) != 0 {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	if n.Assignee != "" || !slices.Contains(n.Labels, "bops:landing") || slices.Contains(n.Labels, "run:A") || n.Status != "in_progress" {
		t.Errorf("sync redisplayed the claim: %+v", n)
	}
	if got := releasedComments(n); got != 1 {
		t.Errorf("released comments = %d, want 1: %v", got, n.Comments)
	}
	again, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || !again.Replayed {
		t.Fatalf("rerun: %+v, %v", again, err)
	}
}

// Under lock.mode none the release is finished with a warning when its
// comment fails after its update, and sync leaves the bead released.
func TestLockOffReleaseWhoseCommentFailsAfterItsUpdateRollsForward(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("claim: %+v, %v", out, err)
	}
	broken := true
	failReleasedComment(t, bd, &broken)
	out, err := intent.Release(bg, r.env, "x-1", "blocked")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	broken = false
	if _, err := intent.Sync(bg, r.env, false); err != nil {
		t.Fatal(err)
	}
	n := bd.beads["x-1"]
	if n.Assignee != "" || n.Status != "blocked" || slices.Contains(n.Labels, "run:A") {
		t.Errorf("sync redisplayed the claim: %+v", n)
	}
}
