package intent_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// cutAfterPush lets the first claim ref push land and then cuts the network,
// as a process killed once its landing is on the remote: the push's reply and
// every remote call after it fail.
type cutAfterPush struct {
	lock.Git
	cut bool
}

func (g *cutAfterPush) Run(ctx context.Context, c lock.Cmd) (lock.Output, error) {
	remote := c.Args[0] == "push" || c.Args[0] == "ls-remote" || c.Args[0] == "fetch"
	if g.cut && remote {
		return lock.Output{Stderr: "fatal: unable to access remote"}, errors.New("exit status 128")
	}
	out, err := g.Git.Run(ctx, c)
	if c.Args[0] == "push" && strings.Contains(strings.Join(c.Args, " "), "refs/bops/claims/") && err == nil {
		g.cut = true
		return lock.Output{Stderr: "fatal: unable to access remote"}, errors.New("exit status 128")
	}
	return out, err
}

// strandedDoneKilledAfterLanding has a sibling worktree's run claim and land
// x-1, removes that worktree, and has the main checkout's run A release the
// stranded hold done with text and an op id of its own, stopped once its ref
// is landing and before it marks the hold. It returns A's rig, the network
// back.
func strandedDoneKilledAfterLanding(t *testing.T, bd *fakeBD) *rig {
	t.Helper()
	remote := bareRemote(t)
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	mustClaim(t, rigAt(t, wt, "SIB", bd), "x-1")
	git(t, a.dir, "worktree", "remove", "--force", wt)
	markLanded(bd.beads["x-1"])
	main := rigAt(t, a.dir, "A", bd)
	main.env.Lock.Git = &cutAfterPush{Git: main.git}
	if _, err := intent.ReleaseOp(bg, main.env, "x-1", "done", "shipped", "op-7"); lock.CodeOf(err) != lock.CodeUnreachable {
		t.Fatalf("release: %v; want it stopped after its landing push", err)
	}
	if e, ok := main.store.Entry("x-1"); !ok || e.Given() || e.Intended == "" || e.ReleaseRun != "A" || e.ReleaseOp != "op-7" {
		t.Fatalf("hold = %+v, %v; want it unmarked, its landing in flight, the release recorded ahead", e, ok)
	}
	main.env.Lock.Git = main.git
	landingStays(t, main, "x-1")
	return main
}

// A done release of a stranded hold killed after its ref went landing, before
// it marked the hold, recorded its run and op first: sync finishes it as that
// release, under its op, not as the stranded run's, and its repeat replays.
func TestStrandedDoneReleaseKilledBeforeMarkingIsFinishedBySyncAsItself(t *testing.T) {
	bd := newBD()
	a := strandedDoneKilledAfterLanding(t, bd)
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
	if c := bd.beads["x-1"].Comments; !strings.HasSuffix(c[len(c)-1], "run=A reason=done op=op-7") {
		t.Errorf("comment = %q; want the releasing run's op, without text", c[len(c)-1])
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after sync finished the release")
	}
	out, err := intent.ReleaseOp(bg, a.env, "x-1", "done", "shipped", "op-7")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed ||
		!strings.Contains(strings.Join(out.Warnings, "\n"), "recorded earlier without this text") {
		t.Fatalf("%+v, %v; want the repeat replayed", out, err)
	}
	landingStays(t, a, "x-1")
}

// Another command on the bead finishes it the same way.
func TestStrandedDoneReleaseKilledBeforeMarkingIsFinishedByNoteAsItself(t *testing.T) {
	bd := newBD()
	a := strandedDoneKilledAfterLanding(t, bd)
	if out, err := intent.Note(bg, a.env, "x-1", "late\n\nNEXT: none"); err != nil || out.Outcome == intent.OutcomeNoted {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
	if c := bd.beads["x-1"].Comments; !strings.HasSuffix(c[len(c)-1], "run=A reason=done op=op-7") {
		t.Errorf("comment = %q", c[len(c)-1])
	}
	landingStays(t, a, "x-1")
}

// A landing of a stranded hold that recorded nothing ahead (a bops before
// the write-ahead) is finished by sync as the run its landing commit names,
// under that run's plain op, so the run's repeat with text replays.
func TestSyncFinishesAnUnrecordedStrandedLandingAsTheLandingRun(t *testing.T) {
	bd := newBD()
	remote := bareRemote(t)
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	mustClaim(t, rigAt(t, wt, "SIB", bd), "x-1")
	git(t, a.dir, "worktree", "remove", "--force", wt)
	markLanded(bd.beads["x-1"])
	main := rigAt(t, a.dir, "A", bd)
	if res, err := main.env.Lock.Replace(bg, "x-1", liveSHA(t, main, "x-1"), lock.StateLanding); err != nil || res.Outcome == lock.Lost {
		t.Fatalf("%+v, %v", res, err)
	}
	if out, err := intent.Sync(bg, main.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
	if strings.Contains(strings.Join(bd.beads["x-1"].Comments, "\n"), "run=SIB reason=done") {
		t.Error("the release was written as the stranded run's")
	}
	out, err := intent.ReleaseWithText(bg, main.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed {
		t.Fatalf("%+v, %v; want the landing run's repeat replayed", out, err)
	}
	landingStays(t, main, "x-1")
}

// cutBeforeLanding fails every claim ref push and every remote read after
// it without pushing, as a release whose landing never reaches the remote.
type cutBeforeLanding struct {
	lock.Git
	cut bool
}

func (g *cutBeforeLanding) Run(ctx context.Context, c lock.Cmd) (lock.Output, error) {
	if c.Args[0] == "push" && strings.Contains(strings.Join(c.Args, " "), "refs/bops/claims/") {
		g.cut = true
	}
	if g.cut && (c.Args[0] == "push" || c.Args[0] == "ls-remote" || c.Args[0] == "fetch") {
		return lock.Output{Stderr: "fatal: unable to access remote"}, errors.New("exit status 128")
	}
	return g.Git.Run(ctx, c)
}

// A done release whose landing never landed leaves its write-ahead on the
// hold. A bops before release_sha in the same clone then lands the bead as
// the same run: its state write ahead of the push drops release_sha (it does
// not know it) and keeps release_run and release_op, and it is killed once
// the landing is on the remote, before it confirms. The sync that adopts the
// landing drops the stale write-ahead and finishes it under the run's plain
// op, so that bops's repeat replays.
func TestALaterLandingByAnOlderBopsIsNotTakenForAStaleWriteAhead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	held := liveSHA(t, a, "x-1")
	a.env.Lock.Git = &cutBeforeLanding{Git: a.git}
	if _, err := intent.ReleaseOp(bg, a.env, "x-1", "done", "shipped", "op-7"); lock.CodeOf(err) != lock.CodeUnreachable {
		t.Fatalf("release: %v; want its landing push failed", err)
	}
	a = rigAt(t, a.dir, "A", bd)
	if _, err := a.env.Lock.Settle("x-1", held); err != nil { // the next command finds the landing never landed
		t.Fatal(err)
	}
	if e, ok := a.store.Entry("x-1"); !ok || e.Given() || e.SHA != held || e.Intended != "" || e.ReleaseRun != "A" || e.ReleaseOp != "op-7" || e.ReleaseSHA != held {
		t.Fatalf("hold = %+v, %v; want it held, the release recorded ahead over its sha", e, ok)
	}
	// The older bops's state write drops release_sha and keeps the rest.
	files, err := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "bops", "*", "state.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("state files: %v, %v", files, err)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	older := strings.Replace(string(b), `"release_sha": "`+held+`"`, `"release_sha": ""`, 1)
	if older == string(b) {
		t.Fatalf("no release_sha in:\n%s", b)
	}
	if err := os.WriteFile(files[0], []byte(older), 0o600); err != nil {
		t.Fatal(err)
	}
	// Its landing reaches the remote and it is killed before it confirms.
	old := rigAt(t, a.dir, "A", bd)
	old.env.Lock.Git = &cutAfterPush{Git: old.git}
	if _, err := old.env.Lock.Replace(bg, "x-1", held, lock.StateLanding); lock.CodeOf(err) != lock.CodeUnreachable {
		t.Fatalf("landing: %v; want it stopped after its push", err)
	}
	a = rigAt(t, a.dir, "A", bd) // a new process
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
	if strings.Contains(strings.Join(bd.beads["x-1"].Comments, "\n"), "op=op-7") {
		t.Error("the landing was written under the stale write-ahead's op")
	}
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed {
		t.Fatalf("%+v, %v; want the older bops's repeat replayed", out, err)
	}
	landingStays(t, a, "x-1")
}

// failIntent is a store that cannot record a done release ahead.
type failIntent struct{ intent.HoldStore }

func (failIntent) SetReleaseIntent(string, string, string) error { return errors.New("disk full") }

// A done release that cannot record its run and op before its ref goes
// landing stops there, with the claim unchanged, so it can be run again.
func TestDoneReleaseStopsWhenItsWriteAheadFails(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	held := liveSHA(t, a, "x-1")
	a.env.Store = failIntent{a.store}
	out, err := intent.ReleaseOp(bg, a.env, "x-1", "done", "shipped", "op-9")
	if lock.CodeOf(err) != lock.CodeJournal || out == nil || out.Outcome != intent.OutcomeError {
		t.Fatalf("%+v, %v; want state_write_failed", out, err)
	}
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.SHA != held || ref.State != lock.StateHeld {
		t.Fatalf("ref = %+v, %v; want the claim unchanged", ref, err)
	}
	if e, ok := a.store.Entry("x-1"); !ok || e.Given() || e.Intended != "" {
		t.Fatalf("hold = %+v, %v; want it held as before", e, ok)
	}
	a.env.Store = a.store
	if out, err := intent.ReleaseOp(bg, a.env, "x-1", "done", "shipped", "op-9"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v; want the retry released", out, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
	landingStays(t, a, "x-1")
}

// A done release whose landing never landed leaves its write-ahead on the
// hold. A release --reason scope after it is not that done release: the
// write-ahead goes as its ref delete starts, so the hold that delete leaves
// given (its push failed) carries no done release's record, and sync
// finishes it as the scope release, with nothing written under the old op.
func TestANonDoneReleaseDropsAnUnlandedDoneReleasesWriteAhead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	held := liveSHA(t, a, "x-1")
	a.env.Lock.Git = &cutBeforeLanding{Git: a.git}
	if _, err := intent.ReleaseOp(bg, a.env, "x-1", "done", "shipped", "op-7"); lock.CodeOf(err) != lock.CodeUnreachable {
		t.Fatalf("release: %v; want its landing push failed", err)
	}
	a = rigAt(t, a.dir, "A", bd) // a new process, the network back
	if e, ok := a.store.Entry("x-1"); !ok || e.Given() || e.ReleaseRun != "A" || e.ReleaseOp != "op-7" || e.ReleaseSHA != held {
		t.Fatalf("hold = %+v, %v; want it held, the done release recorded ahead", e, ok)
	}
	a.git.beforePush = func() { a.git.offline = true } // the ref delete's push fails
	out, err := intent.Release(bg, a.env, "x-1", "scope")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.RefPending {
		t.Fatalf("%+v, %v; want released, its ref delete pending", out, err)
	}
	// The done release's record (its op) is gone; what is left is this
	// release's own, the hold's run and sha (bops-1005).
	if e, ok := a.store.Entry("x-1"); !ok || !e.Given() || e.ReleaseOp != "" || !e.ReleaseOwn(a.store.HolderRun("x-1")) {
		t.Fatalf("hold = %+v, %v; want it given, the done release's record gone", e, ok)
	}
	a.git.offline = false
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after sync finished the release")
	}
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref != nil {
		t.Errorf("ref = %+v, %v; want it deleted", ref, err)
	}
	b := bd.beads["x-1"]
	all := strings.Join(b.Comments, "\n")
	if strings.Contains(all, "op=op-7") || strings.Contains(all, "reason=done") || slices.Contains(b.Labels, "bops:landing") {
		t.Errorf("ledger = %+v; want nothing finished as the done release", b)
	}
	if b.Status != "open" || !slices.Contains(b.Labels, "bops:hold") || !strings.Contains(all, "bops:released run=A reason=scope ") {
		t.Errorf("ledger = %+v; want the scope release shown", b)
	}
}

// Sweep over a landing whose hold the release never marked, with the
// release's write-ahead on it, writes that release's display under its
// recorded op before it deletes the landing ref: once the ref is gone the
// hold no longer reads as a landing, and nothing would write it.
func TestSweepFinishesAnUnmarkedLandingAsItsWriteAheadBeforeDeletingTheRef(t *testing.T) {
	bd := newBD()
	a := strandedDoneKilledAfterLanding(t, bd)
	// The landing commit is A's: sweep closes it as the latest landing's.
	bd.beads["x-1"].Metadata = json.RawMessage(`{"bops":{"landed":[{"ref":"https://github.com/o/r/pull/1","sha":"abc1234","run":"A","at":"t"}]}}`)
	// Its landing write settled (adopted, as a command that read the ref
	// would): the hold is at the landing, nothing in flight, still unmarked.
	if state, err := a.env.Lock.Settle("x-1", liveSHA(t, a, "x-1")); err != nil || state != lock.Adopted {
		t.Fatalf("settle: %v, %v", state, err)
	}
	if e, ok := a.store.Entry("x-1"); !ok || e.Given() || e.Intended != "" || e.ReleaseRun != "A" || e.ReleaseOp != "op-7" {
		t.Fatalf("hold = %+v, %v; want it at the landing, unmarked, the release recorded ahead", e, ok)
	}
	writtenFirst := false
	a.git.beforePush = func() { // the landing ref's delete
		writtenFirst = strings.Contains(strings.Join(bd.beads["x-1"].Comments, "\n"), "run=A reason=done op=op-7")
	}
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || !slices.Contains(out.Closed, "x-1") {
		t.Fatalf("%+v, %v; want it closed", out, err)
	}
	if !writtenFirst {
		t.Error("the release's display was not written under its recorded op before the ref delete")
	}
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref != nil {
		t.Errorf("ref = %+v, %v; want it deleted", ref, err)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after sweep")
	}
	if strings.Contains(strings.Join(bd.beads["x-1"].Comments, "\n"), "run=SIB reason=done") {
		t.Error("the release was written as the stranded run's")
	}
}

// A reap whose releaseDisplay fails, after its takeover and before it marks
// the hold release pending, leaves the live held hold with no done release's
// write-ahead: the takeover's own confirm dropped it (bops-bs4m).
func TestAReapWhoseDisplayFailsLeavesNoWriteAheadOnTheHeldHold(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	mustClaim(t, rigAt(t, wt, "SIB", bd), "x-1")
	git(t, a.dir, "worktree", "remove", "--force", wt)
	markLanded(bd.beads["x-1"])
	main := rigAt(t, a.dir, "A", bd)
	main.env.Lock.Git = &cutBeforeLanding{Git: main.git}
	if _, err := intent.ReleaseOp(bg, main.env, "x-1", "done", "shipped", "op-7"); lock.CodeOf(err) != lock.CodeUnreachable {
		t.Fatalf("release: %v; want its landing push failed", err)
	}
	main = rigAt(t, a.dir, "A", bd) // a new process, the network back
	before, ok := main.store.Entry("x-1")
	if !ok || before.ReleaseOp != "op-7" {
		t.Fatalf("hold = %+v, %v; want the done release recorded ahead", before, ok)
	}
	bd.beads["x-1"].Metadata = nil
	later(main, 3*time.Hour)
	bd.fail = func(args []string) error {
		if args[0] == "update" {
			return errors.New("signal: terminated") // the reap's releaseDisplay fails
		}
		return nil
	}
	_, _ = intent.Reap(bg, main.env, intent.ReapOpts{})
	e, ok := main.store.Entry("x-1")
	if !ok || e.SHA == before.SHA || e.ReleaseRun != "" || e.ReleaseOp != "" || e.ReleaseSHA != "" {
		t.Fatalf("hold = %+v, %v; want it taken over at a new sha with no write-ahead", e, ok)
	}
}

// A claim --force from another run of the clone over the stranded hold is a
// takeover: it leaves the hold held with no write-ahead at once, before any
// release that follows, so a crash after it leaves none either.
func TestAForceClaimOverAStrandedDoneReleaseLeavesNoWriteAhead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	mustClaim(t, rigAt(t, wt, "SIB", bd), "x-1")
	git(t, a.dir, "worktree", "remove", "--force", wt)
	markLanded(bd.beads["x-1"])
	main := rigAt(t, a.dir, "A", bd)
	main.env.Lock.Git = &cutBeforeLanding{Git: main.git}
	if _, err := intent.ReleaseOp(bg, main.env, "x-1", "done", "shipped", "op-7"); lock.CodeOf(err) != lock.CodeUnreachable {
		t.Fatalf("release: %v; want its landing push failed", err)
	}
	if e, ok := main.store.Entry("x-1"); !ok || e.ReleaseOp != "op-7" {
		t.Fatalf("hold = %+v, %v; want the done release recorded ahead", e, ok)
	}
	wt2 := filepath.Join(t.TempDir(), "wt2")
	git(t, a.dir, "worktree", "add", "-q", wt2, "-b", "wt2")
	other := rigAt(t, wt2, "B", bd)
	later(other, 3*time.Hour)
	out, err := intent.Claim(bg, other.env, "x-1", true)
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("claim --force: %+v, %v", out, err)
	}
	e, ok := other.store.Entry("x-1")
	if !ok || e.ReleaseRun != "" || e.ReleaseOp != "" || e.ReleaseSHA != "" {
		t.Fatalf("hold = %+v, %v; want the takeover to leave no write-ahead", e, ok)
	}
}

// A reap is not a done release either. A done release of a stranded hold
// whose landing never landed leaves its write-ahead on that hold, and a reap
// from the same clone takes the claim over (the takeover replaces the sha
// the record was written over, so the record would stay) and releases it:
// the hold its failed ledger push leaves release pending carries no done
// release's record, and sync finishes it as the reap's release.
func TestAReapDropsAnUnlandedDoneReleasesWriteAhead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	mustClaim(t, rigAt(t, wt, "SIB", bd), "x-1")
	git(t, a.dir, "worktree", "remove", "--force", wt)
	markLanded(bd.beads["x-1"])
	main := rigAt(t, a.dir, "A", bd)
	main.env.Lock.Git = &cutBeforeLanding{Git: main.git}
	if _, err := intent.ReleaseOp(bg, main.env, "x-1", "done", "shipped", "op-7"); lock.CodeOf(err) != lock.CodeUnreachable {
		t.Fatalf("release: %v; want its landing push failed", err)
	}
	main = rigAt(t, a.dir, "A", bd) // a new process, the network back
	if e, ok := main.store.Entry("x-1"); !ok || e.Given() || e.ReleaseRun != "A" || e.ReleaseOp != "op-7" {
		t.Fatalf("hold = %+v, %v; want it held, the done release recorded ahead", e, ok)
	}
	bd.beads["x-1"].Metadata = nil // no landed record for reap to keep the claim on
	later(main, 3*time.Hour)
	down := true
	var refAtPush []string
	pushFails(t, bd, main, "x-1", &down, &refAtPush) // the release's ledger push fails
	out, err := intent.Reap(bg, main.env, intent.ReapOpts{})
	if err != nil || reapIDs(out.Released) != "x-1" || !strings.Contains(out.Released[0].Detail, "pending") {
		t.Fatalf("%+v, %v; want it reaped, its push pending", out, err)
	}
	// The done release's record (its op) is gone; what is left is the reap's
	// release's own, the hold's run and sha (bops-1005).
	if e, ok := main.store.Entry("x-1"); !ok || !e.ReleasePending || e.ReleaseOp != "" || !e.ReleaseOwn(main.store.HolderRun("x-1")) {
		t.Fatalf("hold = %+v, %v; want it release pending, the done release's record gone", e, ok)
	}
	down = false
	if out, err := intent.Sync(bg, main.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if _, ok := main.store.Entry("x-1"); ok {
		t.Error("hold kept after sync finished the release")
	}
	if ref, err := main.env.Lock.Read(bg, "x-1"); err != nil || ref != nil {
		t.Errorf("ref = %+v, %v; want it deleted", ref, err)
	}
	b := bd.beads["x-1"]
	all := strings.Join(b.Comments, "\n")
	if strings.Contains(all, "op=op-7") || strings.Contains(all, "reason=done") || slices.Contains(b.Labels, "bops:landing") {
		t.Errorf("ledger = %+v; want nothing finished as the done release", b)
	}
	if !strings.Contains(all, "bops:released run=A reason=abandoned ") {
		t.Errorf("ledger = %+v; want the reap's release shown", b)
	}
}
