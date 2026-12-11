package intent_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// A hold with no recorded release run (marked owed by a bops before release
// runs) is read against its own run, not against the first hold of the bead
// in the clone: with a live sibling's hold listed first, this run's own
// run: label on the closed bead is not another run's claim, so the owed
// display is written, not dropped with the claim left (bops-x9m6).
func TestHoldWithoutAReleaseRunBesideALiveSiblingDoesNotReadItsOwnLabelAsAnotherRuns(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a0 := client(t, remote, "ROOT", bd)
	git(t, a0.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	base := t.TempDir()
	live, mine := filepath.Join(base, "a-live"), filepath.Join(base, "b-mine")
	git(t, a0.dir, "worktree", "add", "-q", live, "-b", "live")
	git(t, a0.dir, "worktree", "add", "-q", mine, "-b", "mine")
	a := rigAt(t, mine, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	if err := a.store.SetReleaseOwed("x-1", "", ""); err != nil {
		t.Fatal(err)
	}
	git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
	putHold(t, live, "LIVE", runstate.Entry{Phase: runstate.PhaseHeld, SHA: siblingSHA, Claim: "0a0b0c0d0e0f"})
	if err := a.store.Refresh(); err != nil {
		t.Fatal(err)
	}
	if h := a.store.Holds(); len(h) != 2 || h[0].Run != "LIVE" {
		t.Fatalf("holds = %+v; want the live sibling's listed first", h)
	}
	n := bd.beads["x-1"]
	n.Status, n.Assignee, n.Labels = "closed", "tester", []string{"run:A"}
	out, err := intent.Sync(bg, a.env, false)
	// The live sibling's own hold, whose ref is gone too, is listed now (one
	// per run, bops-njg0) and settled as lost; this run's hold is not.
	if err != nil || !slices.Equal(out.LostClaims, []string{"x-1"}) {
		t.Fatalf("%+v, %v", out, err)
	}
	closedReleased(t, n, "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// runClaimCommentAt adds run's bops:claimed comment to b, created at at: a claim of
// that run on the ledger, older or newer than a hold's own.
func runClaimCommentAt(b *bead, run string, at time.Time) {
	for len(b.CommentTimes) < len(b.Comments) {
		b.CommentTimes = append(b.CommentTimes, time.Time{})
	}
	b.Comments = append(b.Comments, "bops:claimed run="+run+" actor=someone machine=other claim=0a0b0c0d0e0f")
	b.CommentTimes = append(b.CommentTimes, at)
}

// landedBy marks b landed by run, as bops land does.
func landedBy(b *bead, run string) {
	b.Metadata = []byte(`{"bops":{"landed":[{"ref":"https://github.com/o/r/pull/1","sha":"abc1234","run":"` + run + `","at":"t"}]}}`)
}

func releasedComments(b *bead) int {
	n := 0
	for _, c := range b.Comments {
		if strings.HasPrefix(c, "bops:released ") {
			n++
		}
	}
	return n
}

// ledgerPushes counts the ledger pushes among the bd calls since before.
func ledgerPushes(bd *fakeBD, before int) int {
	n := 0
	for _, c := range bd.calls[before:] {
		if len(c) > 1 && c[0] == "dolt" && c[1] == "push" {
			n++
		}
	}
	return n
}

// A run: label whose claim is older than the hold's own is a leftover (a
// lock-off or never-cleaned claim), not another run's claim: a done release's
// owed display on the closed bead is written over it, taking it and this
// run's own label off, whether the landing ref is gone or still stands
// (bops-x9m6).
func TestOwedDoneDisplayOnAClosedBeadIgnoresARunLabelOlderThanTheHold(t *testing.T) {
	for _, ref := range []bool{false, true} {
		t.Run(map[bool]string{false: "ref gone", true: "ref stands"}[ref], func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			doneDisplayFails(t, a, bd, "shipped")()
			if !ref {
				git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
			}
			n := bd.beads["x-1"]
			n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:A", "run:B"}
			runClaimCommentAt(n, "B", time.Now().Add(-time.Hour))
			out, err := intent.Sync(bg, a.env, false)
			if err != nil || len(out.LostClaims) != 0 {
				t.Fatalf("%+v, %v", out, err)
			}
			closedReleased(t, n, "A")
			if droppedWarning(out.Warnings) {
				t.Errorf("warnings = %q; want none of another run's claim", out.Warnings)
			}
			if _, ok := a.store.Entry("x-1"); ok {
				t.Error("hold kept")
			}
		})
	}
}

// droppedWarning reports whether warnings say a done display was dropped
// beside another run's claim.
func droppedWarning(warnings []string) bool {
	return slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "shows another run's claim") })
}

// A claim newer than the hold's is another run's: the owed display is not
// written over it, but this run's own leftovers on the bead (its run: label
// and a half-written bops:landing of its own landing) are taken off, the
// other run's label and assignee kept, and the ledger is pushed. With the
// landing ref standing it is deleted too, leased on the hold's sha, rather
// than left for gc (bops-x9m6).
func TestOwedDoneDisplayBesideANewerClaimOnAClosedBeadTakesOnlyItsOwnLeftoversOff(t *testing.T) {
	for _, ref := range []bool{false, true} {
		t.Run(map[bool]string{false: "ref gone", true: "ref stands"}[ref], func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			doneDisplayFails(t, a, bd, "shipped")()
			if !ref {
				git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
			}
			n := bd.beads["x-1"]
			n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:A", "run:B", "bops:landing"}
			landedBy(n, "A")
			runClaimCommentAt(n, "B", time.Now().Add(time.Hour))
			before := len(bd.calls)
			out, err := intent.Sync(bg, a.env, false)
			if err != nil || len(out.LostClaims) != 0 {
				t.Fatalf("%+v, %v", out, err)
			}
			if !slices.Equal(n.Labels, []string{"run:B"}) || n.Assignee != "someone" || n.Status != "closed" {
				t.Errorf("assignee %q, labels %v, status %s; want only run:B left, still its claim", n.Assignee, n.Labels, n.Status)
			}
			if k := releasedComments(n); k != 0 {
				t.Errorf("%d released comments; want the display left unwritten", k)
			}
			if !droppedWarning(out.Warnings) {
				t.Errorf("warnings = %q; want the dropped display named", out.Warnings)
			}
			if ledgerPushes(bd, before) == 0 {
				t.Error("no ledger push; want the cleanup published")
			}
			if _, ok := a.store.Entry("x-1"); ok {
				t.Error("hold kept")
			}
			if live := liveSHA(t, a, "x-1"); live != "" {
				t.Errorf("landing ref at %s; want it deleted, not left for gc", live)
			}
		})
	}
}

// Another run's own bops:landing, on a landing it made, is not this run's
// half-written one: only a landing this run made is taken off.
func TestOwedDoneDisplayBesideANewerClaimLeavesThatRunsLanding(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
	n := bd.beads["x-1"]
	n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:A", "run:B", "bops:landing"}
	landedBy(n, "B")
	runClaimCommentAt(n, "B", time.Now().Add(time.Hour))
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(n.Labels, []string{"run:B", "bops:landing"}) || n.Assignee != "someone" {
		t.Errorf("assignee %q, labels %v; want run:A taken off and B's claim and landing kept", n.Assignee, n.Labels)
	}
}

// A claim comment of the run with no time behind an older timed one cannot be
// told from a newer claim: the run's label still counts as another run's.
func TestOwedDoneDisplayBesideAnUntimedClaimCommentIsLeftAlone(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
	n := bd.beads["x-1"]
	n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:A", "run:B"}
	runClaimCommentAt(n, "B", time.Now().Add(-time.Hour))
	runClaimCommentAt(n, "B", time.Time{})
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(n.Labels, []string{"run:B"}) || n.Assignee != "someone" || releasedComments(n) != 0 {
		t.Errorf("assignee %q, labels %v, %d released; want B's claim kept and no display written", n.Assignee, n.Labels, releasedComments(n))
	}
}

// beside a newer claim of run B on x-1 closed, with a's landing ref standing
// and the display owed.
func ownedBesideNewerClaim(t *testing.T) (a *rig, bd *fakeBD, remote string) {
	t.Helper()
	remote, bd = bareRemote(t), newBD()
	bd.add("x-1")
	a = client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	n := bd.beads["x-1"]
	n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:A", "run:B"}
	runClaimCommentAt(n, "B", time.Now().Add(time.Hour))
	return a, bd, remote
}

// A landing ref whose delete fails keeps the hold, the error says the ref is
// not deleted yet, and the next sync deletes it and drops the hold.
func TestOwedDoneDisplayBesideANewerClaimKeepsTheHoldWhenTheRefDeleteFails(t *testing.T) {
	a, _, _ := ownedBesideNewerClaim(t)
	a.git.beforePush = func() { a.git.offline = true }
	out, err := intent.Sync(bg, a.env, false)
	said := strings.Join(out.Warnings, "\n")
	if err != nil {
		said += "\n" + err.Error()
	}
	if !strings.Contains(said, "landing ref is not deleted yet") {
		t.Errorf("sync said %q; want the ref not deleted yet", said)
	}
	a.git.offline = false
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Fatal("hold dropped with the ref still standing")
	}
	if liveSHA(t, a, "x-1") == "" {
		t.Fatal("landing ref gone")
	}
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after the retry")
	}
	if live := liveSHA(t, a, "x-1"); live != "" {
		t.Errorf("landing ref at %s; want it deleted", live)
	}
}

// A landing ref another run took before the delete is that run's: the lease
// refuses the delete, the hold is dropped, the other run's ref stands, and no
// warning says the ref was deleted.
func TestOwedDoneDisplayBesideANewerClaimLeavesARefAnotherRunTook(t *testing.T) {
	a, bd, remote := ownedBesideNewerClaim(t)
	b := client(t, remote, "B", bd)
	a.git.beforePush = func() { takeOver(t, b, "x-1") }
	out, err := intent.Sync(bg, a.env, false)
	if err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	ref, rerr := b.env.Lock.Read(bg, "x-1")
	if rerr != nil || ref == nil || ref.Run != "B" {
		t.Errorf("ref = %+v, %v; want B's, not deleted", ref, rerr)
	}
	if slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "landing ref is deleted") }) {
		t.Errorf("warnings = %q; want none saying the ref was deleted", out.Warnings)
	}
	if n := bd.beads["x-1"]; !slices.Contains(n.Labels, "run:B") || n.Assignee != "someone" {
		t.Errorf("assignee %q, labels %v; want B's claim kept", n.Assignee, n.Labels)
	}
}

// A push that fails keeps the hold and its landing ref, still owed, so the
// next command does it again, and nothing is lost.
func TestOwedDoneDisplayBesideANewerClaimKeepsTheHoldWhenThePushFails(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	n := bd.beads["x-1"]
	n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:A", "run:B"}
	runClaimCommentAt(n, "B", time.Now().Add(time.Hour))
	failing := true
	bd.fail = func(args []string) error {
		if failing && args[0] == "dolt" && len(args) > 1 && args[1] == "push" {
			return errString("remote unreachable")
		}
		return nil
	}
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Logf("first sync: %+v, %v", out, err)
	}
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Fatal("hold dropped with its push failing")
	}
	if liveSHA(t, a, "x-1") == "" {
		t.Fatal("landing ref deleted with its push failing")
	}
	failing = false
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if !slices.Equal(n.Labels, []string{"run:B"}) {
		t.Errorf("labels = %v; want run:A taken off", n.Labels)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	if live := liveSHA(t, a, "x-1"); live != "" {
		t.Errorf("landing ref at %s; want it deleted", live)
	}
}

type errString string

func (e errString) Error() string { return string(e) }
