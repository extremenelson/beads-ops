package intent_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// A pending release --reason done that cannot be finished is best effort in
// note, land and claim --resume: they warn ledger_pending and go on, on the
// claim ref. Sync and release still fail on it, and the next sync finishes it.

// donePushFails claims, lands and releases x-1 done while the ledger push
// fails, leaving the hold release pending with its display written. Setting
// *down false lets pushes through again.
func donePushFails(t *testing.T, a *rig, bd *fakeBD) *bool {
	t.Helper()
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	down := true
	var refAtPush []string
	pushFails(t, bd, a, "x-1", &down, &refAtPush)
	if out, err := intent.Release(bg, a.env, "x-1", "done"); err != nil || !out.LedgerPending {
		t.Fatalf("release: %+v, %v", out, err)
	}
	if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending || e.LedgerPending {
		t.Fatalf("journal = %+v, %v; want release pending, display written", e, ok)
	}
	return &down
}

func ledgerPendingWarned(t *testing.T, warnings []string) {
	t.Helper()
	for _, w := range warnings {
		if strings.HasPrefix(w, "ledger_pending: ") && strings.Contains(w, "bops sync") {
			return
		}
	}
	t.Errorf("warnings %q; want a ledger_pending one", warnings)
}

func stillLanding(t *testing.T, a *rig) {
	t.Helper()
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateLanding {
		t.Errorf("ref = %+v, %v; want the landing ref kept", ref, err)
	}
	if e, ok := a.store.Entry("x-1"); !ok || !e.Given() {
		t.Errorf("journal = %+v, %v; want the hold still given away", e, ok)
	}
}

func TestNoteAfterADoneReleaseWhosePushFailsWarnsAndAnswersNotHeld(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	down := donePushFails(t, a, bd)
	landing := liveSHA(t, a, "x-1")
	out, err := intent.Note(bg, a.env, "x-1", "hi\n\nNEXT: none")
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "not held by this run") {
		t.Fatalf("%+v, %v; want refused, not held", out, err)
	}
	ledgerPendingWarned(t, out.Warnings)
	stillLanding(t, a)
	if liveSHA(t, a, "x-1") != landing {
		t.Error("note refreshed a released bead's landing ref")
	}
	// release and sync still fail on it.
	if r, err := intent.Release(bg, a.env, "x-1", "done"); err == nil {
		t.Errorf("release with the push down: %+v; want an error", r)
	}
	if _, err := intent.Sync(bg, a.env, false); err == nil {
		t.Error("sync pushed through a down remote")
	}
	*down = false
	if s, err := intent.Sync(bg, a.env, false); err != nil || len(s.LostClaims) != 0 {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after sync finished the release")
	}
}

// A display still owed stays recorded through a note, and sync writes it.
func TestNoteAfterADoneReleaseWhoseDisplayFailsKeepsItOwed(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	letThrough := doneDisplayFails(t, a, bd, "")
	out, err := intent.Note(bg, a.env, "x-1", "hi\n\nNEXT: none")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v; want refused, not held", out, err)
	}
	ledgerPendingWarned(t, out.Warnings)
	stillLanding(t, a)
	if e, _ := a.store.Entry("x-1"); !e.LedgerPending {
		t.Fatalf("journal = %+v; want the display still owed", e)
	}
	letThrough()
	if s, err := intent.Sync(bg, a.env, false); err != nil || len(s.LostClaims) != 0 {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
}

// Offline, the landing ref cannot be read: note still answers.
func TestNoteOfflineAfterADoneReleaseWhosePushFailedAnswers(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	donePushFails(t, a, bd)
	a.git.offline = true
	out, err := intent.Note(bg, a.env, "x-1", "hi\n\nNEXT: none")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v; want refused, not held", out, err)
	}
	ledgerPendingWarned(t, out.Warnings)
	if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending {
		t.Errorf("journal = %+v, %v; want the release still pending", e, ok)
	}
}

// A pending release that is not a done one (reap's) is owed the same way:
// note warns ledger_pending and answers not held, as for a done one, and the
// release stays pending (bops-7dvh).
func TestNoteWarnsOnAPendingReleaseThatIsNotDone(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1")
	down := true
	var refAtPush []string
	pushFails(t, bdB, a, "x-1", &down, &refAtPush)
	if out, err := intent.Reap(bg, b.env, intent.ReapOpts{}); err != nil || len(out.Released) != 1 {
		t.Fatalf("%+v, %v", out, err)
	}
	out, err := intent.Note(bg, b.env, "x-1", "hi\n\nNEXT: none")
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "not held by this run") {
		t.Fatalf("%+v, %v; want refused, not held", out, err)
	}
	ledgerPendingWarned(t, out.Warnings)
	if e, ok := b.store.Entry("x-1"); !ok || !e.ReleasePending {
		t.Errorf("journal = %+v, %v; want the release still pending", e, ok)
	}
}

func TestLandAfterADoneReleaseWhosePushFailsWarnsAndGoesOn(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	first, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: "https://github.com/o/r/pull/1", SHA: "abc1234"})
	if err != nil || first.Outcome != intent.OutcomeLanded {
		t.Fatalf("land: %+v, %v", first, err)
	}
	down := true
	var refAtPush []string
	pushFails(t, bd, a, "x-1", &down, &refAtPush)
	if out, err := intent.Release(bg, a.env, "x-1", "done"); err != nil || !out.LedgerPending {
		t.Fatalf("release: %+v, %v", out, err)
	}
	// A retry of the landing answers replayed.
	out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: "https://github.com/o/r/pull/1", SHA: "abc1234"})
	if err != nil || out.Outcome != intent.OutcomeLanded || !out.Replayed {
		t.Fatalf("%+v, %v; want the landing replayed", out, err)
	}
	ledgerPendingWarned(t, out.Warnings)
	// Another landing needs the bead back first.
	out, err = intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: "https://github.com/o/r/pull/2", SHA: "def5678"})
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "not held by this run") {
		t.Fatalf("%+v, %v; want refused, not held", out, err)
	}
	ledgerPendingWarned(t, out.Warnings)
	stillLanding(t, a)
}

// claim --resume takes the landing back on the claim ref. The release's
// display, written on this machine's ledger, goes out with the next push
// under the resume's claim display.
func TestResumeAfterADoneReleaseWhosePushFailsTakesTheBeadBack(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	down := donePushFails(t, a, bd)
	out, err := intent.ClaimResume(bg, a.env, "x-1")
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v; want resumed", out, err)
	}
	ledgerPendingWarned(t, out.Warnings)
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateHeld {
		t.Fatalf("ref = %+v, %v; want a held claim", ref, err)
	}
	if e, ok := a.store.Entry("x-1"); !ok || e.Given() || e.ReleaseRun != "" || e.ReleaseOp != "" {
		t.Fatalf("journal = %+v, %v; want a plain claim", e, ok)
	}
	b := bd.beads["x-1"]
	if !strings.Contains(strings.Join(b.Comments, "\n"), "bops:released run=A reason=done") || !slices.Contains(b.Labels, "run:A") || slices.Contains(b.Labels, "bops:landing") {
		t.Fatalf("ledger = %+v; want the release recorded under the resume's display", b)
	}
	*down = false
	held := liveSHA(t, a, "x-1")
	if s, err := intent.Sync(bg, a.env, false); err != nil || len(s.LostClaims) != 0 {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	if liveSHA(t, a, "x-1") != held {
		t.Error("sync changed the resumed claim's ref")
	}
	if e, ok := a.store.Entry("x-1"); !ok || e.Given() {
		t.Errorf("journal = %+v, %v; want the resumed claim kept", e, ok)
	}
	if n, err := intent.Note(bg, a.env, "x-1", "rework\n\nNEXT: none"); err != nil || n.Outcome != intent.OutcomeNoted {
		t.Errorf("note: %+v, %v", n, err)
	}
}

// A release display not yet written would be lost or written over the
// resume, so claim --resume still fails until it is written.
func TestResumeAfterADoneReleaseWhoseDisplayFailsStillFails(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")
	out, err := intent.ClaimResume(bg, a.env, "x-1")
	if err == nil || out.Outcome == intent.OutcomeClaimed {
		t.Fatalf("%+v, %v; want an error", out, err)
	}
	stillLanding(t, a)
	if e, _ := a.store.Entry("x-1"); !e.LedgerPending {
		t.Errorf("journal = %+v; want the display still owed", e)
	}
}

// A resume from another worktree of the clone, over a done release whose push
// failed there, records the claim under the resuming run: its note and land
// work, and nothing is left stranded under the releasing run.
func TestResumeFromAnotherWorktreeOverAGivenHoldIsThisRunsClaim(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	sib := rigAt(t, wt, "SIB", bd)
	down := donePushFails(t, sib, bd)
	main := rigAt(t, a.dir, "A", bd)
	out, err := intent.ClaimResume(bg, main.env, "x-1")
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v; want resumed", out, err)
	}
	ledgerPendingWarned(t, out.Warnings)
	if _, ok := main.env.Run.Held["x-1"]; !ok {
		t.Fatalf("resumed claim not in the resuming run's journal: %+v", main.env.Run.Held)
	}
	for _, h := range main.store.Holds() {
		if h.ID == "x-1" && h.Run != main.env.Run.ID {
			t.Errorf("hold %+v left under another run", h)
		}
	}
	*down = false
	if n, err := intent.Note(bg, main.env, "x-1", "rework\n\nNEXT: none"); err != nil || n.Outcome != intent.OutcomeNoted {
		t.Fatalf("note: %+v, %v", n, err)
	}
	if s, err := intent.Sync(bg, main.env, false); err != nil || len(s.LostClaims) != 0 || len(s.StrandedHolds) != 0 {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	if ref, err := main.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateHeld {
		t.Errorf("ref = %+v, %v; want the resumed claim", ref, err)
	}
}

// land keeps an owed display owed too, and sync writes it.
func TestLandAfterADoneReleaseWhoseDisplayFailsKeepsItOwed(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	letThrough := doneDisplayFails(t, a, bd, "")
	out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: "https://github.com/o/r/pull/2", SHA: "def5678"})
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "not held by this run") {
		t.Fatalf("%+v, %v; want refused, not held", out, err)
	}
	ledgerPendingWarned(t, out.Warnings)
	stillLanding(t, a)
	if e, _ := a.store.Entry("x-1"); !e.LedgerPending {
		t.Fatalf("journal = %+v; want the display still owed", e)
	}
	letThrough()
	if s, err := intent.Sync(bg, a.env, false); err != nil || len(s.LostClaims) != 0 {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
}

// A pending release that is not a done one (reap's) goes on as a done one
// does: resume warns ledger_pending, and claims nothing while the ref is held.
func TestResumeWarnsOnAPendingReleaseThatIsNotDone(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1")
	down := true
	var refAtPush []string
	pushFails(t, bdB, a, "x-1", &down, &refAtPush)
	if out, err := intent.Reap(bg, b.env, intent.ReapOpts{}); err != nil || len(out.Released) != 1 {
		t.Fatalf("%+v, %v", out, err)
	}
	out, err := intent.ClaimResume(bg, b.env, "x-1")
	if err != nil || out.Outcome == intent.OutcomeClaimed {
		t.Fatalf("%+v, %v; want a refusal, no error", out, err)
	}
	ledgerPendingWarned(t, out.Warnings)
	if e, ok := b.store.Entry("x-1"); !ok || !e.ReleasePending {
		t.Errorf("journal = %+v, %v; want the release still pending", e, ok)
	}
}

// A resume that cannot go on leaves the pending release as it was: offline,
// it fails without dropping the hold.
func TestResumeOfflineOverAGivenHoldFailsAndKeepsIt(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	donePushFails(t, a, bd)
	a.git.offline = true
	if out, err := intent.ClaimResume(bg, a.env, "x-1"); err == nil || out.Outcome == intent.OutcomeClaimed {
		t.Fatalf("%+v, %v; want an error", out, err)
	}
	if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending {
		t.Errorf("journal = %+v, %v; want the release still pending", e, ok)
	}
}

// A refused resume (another actor) leaves another worktree's pending release
// as it was.
func TestRefusedResumeKeepsAnotherWorktreesGivenHold(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	sib := rigAt(t, wt, "SIB", bd)
	donePushFails(t, sib, bd)
	other := rigAt(t, a.dir, "A", bd)
	other.env.Run.Actor = "someone-else"
	out, err := intent.ClaimResume(bg, other.env, "x-1")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v; want refused", out, err)
	}
	if e, ok := other.store.Entry("x-1"); !ok || !e.ReleasePending {
		t.Errorf("journal = %+v, %v; want the release still pending", e, ok)
	}
	if ref, err := other.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateLanding {
		t.Errorf("ref = %+v, %v; want the landing ref kept", ref, err)
	}
}

// Only an unreachable remote is downgraded: a refused credential reading the
// ref keeps its code and still fails note.
func TestNoteAfterADoneReleaseStillFailsOnAnAuthError(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	donePushFails(t, a, bd)
	a.git.authFail = true
	out, err := intent.Note(bg, a.env, "x-1", "hi\n\nNEXT: none")
	if err == nil || lock.CodeOf(err) != lock.CodeAuth || out.Outcome != intent.OutcomeError {
		t.Fatalf("%+v, %v; want a git_auth failure", out, err)
	}
	if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending {
		t.Errorf("journal = %+v, %v; want the release still pending", e, ok)
	}
}

// On a ledger stuck for a person, note warns and answers as before, and
// claim --resume fails with ledger_conflict, its pending release kept.
func TestADoneReleaseOnAStuckLedgerWarnsInNoteAndFailsResume(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	donePushFails(t, a, bd)
	stuckAfter(t, bd, 0)
	r := rigAt(t, a.dir, "A", bd)
	out, err := intent.Note(bg, r.env, "x-1", "hi\n\nNEXT: none")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("note: %+v, %v; want refused, not held", out, err)
	}
	ledgerPendingWarned(t, out.Warnings)
	r = rigAt(t, a.dir, "A", bd)
	c, err := intent.ClaimResume(bg, r.env, "x-1")
	if lock.CodeOf(err) != lock.CodeLedgerConflict || c.Outcome == intent.OutcomeClaimed {
		t.Fatalf("resume: %+v, %v; want ledger_conflict", c, err)
	}
	if e, ok := r.store.Entry("x-1"); !ok || !e.ReleasePending {
		t.Errorf("journal = %+v, %v; want the release still pending", e, ok)
	}
	stillLanding(t, r)
}
