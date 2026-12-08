package intent_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// The mirror of sweep's re-check: a sweep elsewhere closes a bead on an
// earlier landing, taking bops:landing off, and pushes first; then this
// clone's land, or release --reason done, push is rejected and its retry
// pull merges that close in, cell by cell, under the newer landing. Nobody
// judged that landing, so land and release read the bead again after a push
// that pulled and reopen it to in_progress with a warning.

// sweptOnFirst is what the retry pull merges in: sweep's close of x-1 on the
// first landing (prRef at prSHA), with bops:landing taken off.
func sweptOnFirst(b *bead) func() {
	return func() {
		b.Status = "closed"
		b.CloseReason = "merged via " + prRef + " (" + prSHA + ")"
		b.Labels = slices.DeleteFunc(b.Labels, func(l string) bool { return l == "bops:landing" })
	}
}

// claimedWithEarlierLanding claims x-1 on A, whose ledger already shows a
// landing by another run (the one a sweep elsewhere closes on).
func claimedWithEarlierLanding(t *testing.T) (*rig, *fakeBD) {
	t.Helper()
	remote, bd := bareRemote(t), newBD()
	markLanded(bd.add("x-1"))
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	return a, bd
}

func TestLandReopensABeadASweepClosedUnderItsRejectedPush(t *testing.T) {
	a, bd := claimedWithEarlierLanding(t)
	start := rejectFirstPush(bd, sweptOnFirst(bd.beads["x-1"]))
	out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: relandRef, SHA: relandSHA})
	if err != nil || out.Outcome != intent.OutcomeLanded {
		t.Fatalf("%+v, %v", out, err)
	}
	b := bd.beads["x-1"]
	if b.Status != "in_progress" {
		t.Errorf("status = %s; want in_progress", b.Status)
	}
	if l := latestLanded(t, b); l["sha"] != relandSHA || l["run"] != a.env.Run.ID {
		t.Errorf("latest landed = %v; want this land's", l)
	}
	if !hasWarning(out.Warnings, "x-1", "closed elsewhere", "land reopened it to in_progress") {
		t.Errorf("warnings = %q; want one naming the reopen", out.Warnings)
	}
	// The claim's run: label shows it held: its release labels it, not land.
	if slices.Contains(b.Labels, "bops:landing") {
		t.Errorf("labels = %v; want no bops:landing on a held bead", b.Labels)
	}
	if reopen, push := lastIndex(bd.calls, "update x-1 --status in_progress --if-status closed"), lastIndex(bd.calls, "dolt push"); reopen < start || push < reopen {
		t.Errorf("calls = %v; want the reopen, then a push", bd.calls[start:])
	}
	// The release and a later sweep then judge this landing as usual.
	rel, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || rel.Outcome != intent.OutcomeReleased || b.Status != "in_progress" || !slices.Contains(b.Labels, "bops:landing") {
		t.Fatalf("release: %+v, %v, %+v", rel, err, b)
	}
}

// A close by hand merged in under the landing is reopened too: the person
// closed the bead before this landing reached the remote.
func TestLandReopensABeadClosedByHandUnderItsRejectedPush(t *testing.T) {
	a, bd := claimedWithEarlierLanding(t)
	rejectFirstPush(bd, func() { bd.beads["x-1"].Status = "closed" })
	out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: relandRef, SHA: relandSHA})
	if err != nil || bd.beads["x-1"].Status != "in_progress" || !hasWarning(out.Warnings, "x-1", "reopened") {
		t.Fatalf("%+v, %v, status %s", out, err, bd.beads["x-1"].Status)
	}
}

// A push that lands first try pulled nothing in: nothing is read again.
func TestLandWithoutARetryPullReadsNothingAgain(t *testing.T) {
	a, bd := claimedWithEarlierLanding(t)
	if _, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: relandRef, SHA: relandSHA}); err != nil {
		t.Fatal(err)
	}
	if push, show := lastIndex(bd.calls, "dolt push"), lastIndex(bd.calls, "show"); show > push {
		t.Errorf("calls = %v; want no read after the push", bd.calls)
	}
}

// A bead bd will not reopen stays closed, with a warning naming the command
// that reopens it, scrubbed.
func TestLandWarnsWhenItCannotReopen(t *testing.T) {
	a, bd := claimedWithEarlierLanding(t)
	rejectFirstPush(bd, sweptOnFirst(bd.beads["x-1"]))
	reject := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "update" && slices.Contains(args, "--if-status") {
			return errors.New("bd: database is read-only at https://user:hunter2@example.com/db")
		}
		return reject(args)
	}
	out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: relandRef, SHA: relandSHA})
	if err != nil || bd.beads["x-1"].Status != "closed" {
		t.Fatalf("%+v, %v", out, err)
	}
	if !hasWarning(out.Warnings, "x-1", "could not reopen", "bd update x-1 --status in_progress") {
		t.Errorf("warnings = %q", out.Warnings)
	}
	if strings.Contains(strings.Join(out.Warnings, "\n"), "hunter2") {
		t.Errorf("warnings = %q; want the credential scrubbed", out.Warnings)
	}
}

// landedAgain claims x-1 on A over an earlier landing and lands it again,
// pushed: what a release --reason done then gives back.
func landedAgain(t *testing.T) (*rig, *fakeBD) {
	t.Helper()
	a, bd := claimedWithEarlierLanding(t)
	if out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: relandRef, SHA: relandSHA}); err != nil || out.Outcome != intent.OutcomeLanded {
		t.Fatalf("land: %+v, %v", out, err)
	}
	return a, bd
}

func TestDoneReleaseReopensABeadASweepClosedOnAnEarlierLanding(t *testing.T) {
	a, bd := landedAgain(t)
	start := rejectFirstPush(bd, sweptOnFirst(bd.beads["x-1"]))
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	b := bd.beads["x-1"]
	// Reopened as the done display left it, not cleaned up as a close.
	doneReleased(t, b, a.env.Run.ID)
	if b.Status != "in_progress" {
		t.Errorf("status = %s; want in_progress", b.Status)
	}
	if !hasWarning(out.Warnings, "x-1", "earlier landing", relandSHA, "reopened it to in_progress") {
		t.Errorf("warnings = %q; want one naming the reopen and the landing", out.Warnings)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	if reopen, push := lastIndex(bd.calls, "update x-1 --status in_progress --if-status closed"), lastIndex(bd.calls, "dolt push"); reopen < start || push < reopen {
		t.Errorf("calls = %v; want the reopen, then a push", bd.calls[start:])
	}
	// A later sweep judges this landing: merged, so it closes the bead on it.
	sw, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || !slices.Equal(sw.Closed, []string{"x-1"}) || !strings.Contains(b.CloseReason, relandRef) {
		t.Fatalf("sweep: %+v, %v, %+v", sw, err, b)
	}
}

// A sweep close of this release's own landing judged it: the close stands,
// and the cleanup of bops:landing (closedSincePush) runs as before.
func TestDoneReleaseKeepsASweepCloseOfItsOwnLanding(t *testing.T) {
	a, bd := landedAgain(t)
	b := bd.beads["x-1"]
	start := rejectFirstPush(bd, func() {
		b.Status = "closed"
		b.CloseReason = "merged via " + relandRef + " (" + relandSHA + ")"
	})
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || len(out.Warnings) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	closedReleased(t, b, a.env.Run.ID)
	if n := countFrom(bd, start, "update x-1 --status"); n != 0 {
		t.Errorf("calls = %v; want no reopen", bd.calls[start:])
	}
}

// A reopen that fails keeps the hold, its display written, and the next
// command reopens the bead, though bops:landing is gone from it.
func TestDoneReleaseReopenThatFailsIsRetried(t *testing.T) {
	a, bd := landedAgain(t)
	rejectFirstPush(bd, sweptOnFirst(bd.beads["x-1"]))
	reject, failing := bd.fail, true
	bd.fail = func(args []string) error {
		if failing && args[0] == "update" && slices.Contains(args, "--if-status") {
			return errors.New("bd: database is locked")
		}
		return reject(args)
	}
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || !out.LedgerPending || !hasWarning(out.Warnings, "ledger cleanup pending", "could not be reopened") {
		t.Fatalf("%+v, %v", out, err)
	}
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Fatal("hold dropped; want it kept to retry the reopen")
	}
	failing = false
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	if b := bd.beads["x-1"]; b.Status != "in_progress" || !slices.Contains(b.Labels, "bops:landing") {
		t.Errorf("bead = %+v; want it reopened with bops:landing", b)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after the retry")
	}
}

// countFrom counts the calls since start that begin with prefix.
func countFrom(bd *fakeBD, start int, prefix string) int {
	n := 0
	for _, c := range bd.calls[start:] {
		if strings.HasPrefix(strings.Join(c, " "), prefix) {
			n++
		}
	}
	return n
}

// A sweep close of this landing itself judged it: land leaves it closed.
func TestLandKeepsASweepCloseOfItsOwnLanding(t *testing.T) {
	a, bd := claimedWithEarlierLanding(t)
	b := bd.beads["x-1"]
	start := rejectFirstPush(bd, func() {
		b.Status = "closed"
		b.CloseReason = "merged via " + relandRef + " (" + relandSHA + ")"
	})
	out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: relandRef, SHA: relandSHA})
	if err != nil || b.Status != "closed" || hasWarning(out.Warnings, "reopened") || countFrom(bd, start, "update x-1 --status") != 0 {
		t.Fatalf("%+v, %v, %+v", out, err, b)
	}
}

// A bead no run: label shows held gets bops:landing back with the reopen,
// or a later sweep with no landing ref to find would never judge it.
func TestLandReopenOfAnUnheldBeadAddsTheLandingLabel(t *testing.T) {
	a, bd := claimedWithEarlierLanding(t)
	b := bd.beads["x-1"]
	swept := sweptOnFirst(b)
	rejectFirstPush(bd, func() {
		swept()
		b.Labels = slices.DeleteFunc(b.Labels, func(l string) bool { return strings.HasPrefix(l, "run:") })
	})
	if _, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: relandRef, SHA: relandSHA}); err != nil {
		t.Fatal(err)
	}
	if b.Status != "in_progress" || !slices.Contains(b.Labels, "bops:landing") {
		t.Errorf("bead = %+v; want it reopened with bops:landing", b)
	}
}

// A repeat of a land whose first push failed re-checks after its own push
// pulls, as the first would have.
func TestLandReplayReopensABeadASweepClosedUnderItsPush(t *testing.T) {
	a, bd := claimedWithEarlierLanding(t)
	bd.fail = func(args []string) error {
		if args[0] == "dolt" {
			return errors.New("remote down")
		}
		return nil
	}
	if _, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: relandRef, SHA: relandSHA}); err == nil {
		t.Fatal("want the push failure")
	}
	rejectFirstPush(bd, sweptOnFirst(bd.beads["x-1"]))
	out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: relandRef, SHA: relandSHA})
	if err != nil || !out.Replayed || bd.beads["x-1"].Status != "in_progress" || !hasWarning(out.Warnings, "land reopened it") {
		t.Fatalf("%+v, %v, status %s", out, err, bd.beads["x-1"].Status)
	}
}

// The reopen's own push may pull the same close in again (a slow merge
// elsewhere): it is re-checked and reopened again, then pushed.
func TestDoneReleaseReopensAgainWhenTheReopensPushPullsTheCloseAgain(t *testing.T) {
	a, bd := landedAgain(t)
	b := bd.beads["x-1"]
	rejections := 0
	bd.fail = func(args []string) error {
		// The release's first push, then the reopen's first push.
		reopens := bd.count("update x-1 --status in_progress --if-status closed")
		if args[0] == "dolt" && args[1] == "push" && rejections == reopens && rejections < 2 {
			rejections++
			return errors.New("rejected: non-fast-forward")
		}
		return nil
	}
	swept := sweptOnFirst(b)
	merges := 0
	bd.onPull = func() {
		if merges < rejections {
			merges++
			swept()
		}
	}
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	if b.Status != "in_progress" || !slices.Contains(b.Labels, "bops:landing") || bd.count("update x-1 --status in_progress --if-status closed") != 2 {
		t.Errorf("bead = %+v, calls = %v; want two reopens, ending in progress", b, bd.calls)
	}
	if lastIndex(bd.calls, "dolt push") < lastIndex(bd.calls, "update x-1 --status") {
		t.Errorf("calls = %v; want a push after the last reopen", bd.calls)
	}
}

// A sweep close of an earlier landing that reached this clone's ledger
// before the release (another process's pull) is reopened by the release,
// which then writes its display on the bead in progress.
func TestDoneReleaseReopensABeadAlreadyClosedOnAnEarlierLanding(t *testing.T) {
	a, bd := landedAgain(t)
	b := bd.beads["x-1"]
	sweptOnFirst(b)()
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, b, a.env.Run.ID)
	if b.Status != "in_progress" || !hasWarning(out.Warnings, "reopened it to in_progress") {
		t.Errorf("bead = %+v, warnings %q; want it reopened", b, out.Warnings)
	}
	landingStays(t, a, "x-1") // for sweep to judge
}

// A done display still owed when such a close arrives is written on the
// reopened bead, not given back as on a bead closed by hand.
func TestFinishingAnOwedDoneDisplayReopensABeadClosedOnAnEarlierLanding(t *testing.T) {
	a, bd := landedAgain(t)
	failing := true
	bd.fail = func(args []string) error {
		if failing && args[0] == "update" && slices.Contains(args, "bops:landing") {
			return errors.New("signal: terminated")
		}
		return nil
	}
	if out, err := intent.Release(bg, a.env, "x-1", "done"); err != nil || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	failing = false
	b := bd.beads["x-1"]
	sweptOnFirst(b)()
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	doneReleased(t, b, a.env.Run.ID)
	if b.Status != "in_progress" {
		t.Errorf("status = %s; want in_progress", b.Status)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// claim --resume does not take over a hold whose reopen is owed when the
// finish's push fails: the bead shows no bops:landing, yet the hold still
// owes the reopen.
func TestResumeRefusesWhileAReopenIsOwedAndThePushFails(t *testing.T) {
	a, bd := landedAgain(t)
	rejectFirstPush(bd, sweptOnFirst(bd.beads["x-1"]))
	reject := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "update" && slices.Contains(args, "--if-status") {
			return errors.New("bd: database is locked")
		}
		return reject(args)
	}
	if out, err := intent.Release(bg, a.env, "x-1", "done"); err != nil || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "push" {
			return errors.New("remote down")
		}
		return nil
	}
	if out, err := intent.ClaimResume(bg, a.env, "x-1"); err == nil && out.Outcome == intent.OutcomeClaimed {
		t.Fatalf("%+v; resumed a closed bead with its reopen owed", out)
	}
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Fatal("hold dropped")
	}
}

// With the lock off the release publishes its own display and is checked
// the same way; its warning goes to the command's document.
func TestALockOffDoneReleaseReopensABeadASweepClosedOnAnEarlierLanding(t *testing.T) {
	bd := newBD()
	markLanded(bd.add("x-1"))
	bd.remotes = `[{"name":"origin","url":"git+file:///elsewhere"}]`
	r := lockOffRig(t, "A", bd)
	var warned []string
	r.env.PushWarn = func(w string) { warned = append(warned, w) }
	if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	if out, err := intent.Land(bg, r.env, "x-1", intent.LandOpts{Ref: relandRef, SHA: relandSHA, NoForge: true}); err != nil || out.Outcome != intent.OutcomeLanded {
		t.Fatalf("land: %+v, %v", out, err)
	}
	rejectFirstPush(bd, sweptOnFirst(bd.beads["x-1"]))
	out, err := intent.Release(bg, r.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	b := bd.beads["x-1"]
	if b.Status != "in_progress" || !slices.Contains(b.Labels, "bops:landing") {
		t.Errorf("bead = %+v; want it reopened with bops:landing", b)
	}
	if !hasWarning(append(out.Warnings, warned...), "x-1", "reopened it to in_progress") {
		t.Errorf("warnings = %q, %q; want the reopen named", out.Warnings, warned)
	}
}

// A sweep close of this run's own landing that reached the ledger before
// the release judged it: the release gives it back closed, as before.
func TestDoneReleaseOnABeadSweptOnItsOwnLandingLeavesItClosed(t *testing.T) {
	a, bd := landedAgain(t)
	b := bd.beads["x-1"]
	b.Status, b.CloseReason = "closed", "merged via "+relandRef+" ("+relandSHA+")"
	start := len(bd.calls)
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	closedReleased(t, b, a.env.Run.ID)
	if n := countFrom(bd, start, "update x-1 --status"); n != 0 {
		t.Errorf("calls = %v; want no reopen", bd.calls[start:])
	}
}

// The same for a done display still owed when that close arrives.
func TestFinishingAnOwedDoneDisplayOnABeadSweptOnItsOwnLandingLeavesItClosed(t *testing.T) {
	a, bd := landedAgain(t)
	failing := true
	bd.fail = func(args []string) error {
		if failing && args[0] == "update" && slices.Contains(args, "bops:landing") {
			return errors.New("signal: terminated")
		}
		return nil
	}
	if out, err := intent.Release(bg, a.env, "x-1", "done"); err != nil || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	failing = false
	b := bd.beads["x-1"]
	b.Status, b.CloseReason = "closed", "merged via "+relandRef+" ("+relandSHA+")"
	start := len(bd.calls)
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	closedReleased(t, b, a.env.Run.ID)
	if n := countFrom(bd, start, "update x-1 --status"); n != 0 {
		t.Errorf("calls = %v; want no reopen", bd.calls[start:])
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// A reopen that fails when the release found the bead already closed keeps
// the hold, and sync reopens it.
func TestDoneReleaseOnABeadAlreadyClosedRetriesAFailedReopen(t *testing.T) {
	a, bd := landedAgain(t)
	b := bd.beads["x-1"]
	sweptOnFirst(b)()
	failing := true
	bd.fail = func(args []string) error {
		if failing && args[0] == "update" && slices.Contains(args, "--if-status") {
			return errors.New("bd: database is locked")
		}
		return nil
	}
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	if _, ok := a.store.Entry("x-1"); !ok || b.Status != "closed" {
		t.Fatalf("hold %v, status %s; want the hold kept, the bead still closed", ok, b.Status)
	}
	failing = false
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	if b.Status != "in_progress" || !slices.Contains(b.Labels, "bops:landing") {
		t.Errorf("bead = %+v; want it reopened with bops:landing", b)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after the retry")
	}
}

// With the lock off, sync finishing an owed done display on a bead a sweep
// closed on an earlier landing reopens it and writes the display.
func TestLockOffSyncFinishingAnOwedDisplayReopensABeadSweptOnAnEarlierLanding(t *testing.T) {
	r := owedDoneOff(t)
	b := r.bd.beads["x-1"]
	b.Metadata = []byte(`{"bops":{"landed":[{"ref":"` + prRef + `","sha":"` + prSHA + `","run":"R","at":"t"},{"ref":"` + relandRef + `","sha":"` + relandSHA + `","run":"A","at":"t"}]}}`)
	sweptOnFirst(b)()
	var warned []string
	r.env.PushWarn = func(w string) { warned = append(warned, w) }
	if _, err := intent.Sync(bg, r.env, false); err != nil {
		t.Fatal(err)
	}
	if b.Status != "in_progress" || !slices.Contains(b.Labels, "bops:landing") || slices.Contains(b.Labels, "run:A") {
		t.Errorf("bead = %+v; want it reopened with the done display", b)
	}
	if !hasWarning(warned, "x-1", "reopened it to in_progress") {
		t.Errorf("warnings = %q", warned)
	}
}

// With the lock off a done release that finds the bead already closed on an
// earlier landing reopens it first, so a failed push still leaves the
// reopen on this machine's ledger for bops sync to publish.
func TestALockOffDoneReleaseOnABeadAlreadyClosedReopensItFirst(t *testing.T) {
	bd := newBD()
	markLanded(bd.add("x-1"))
	bd.remotes = `[{"name":"origin","url":"git+file:///elsewhere"}]`
	r := lockOffRig(t, "A", bd)
	if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	if out, err := intent.Land(bg, r.env, "x-1", intent.LandOpts{Ref: relandRef, SHA: relandSHA, NoForge: true}); err != nil || out.Outcome != intent.OutcomeLanded {
		t.Fatalf("land: %+v, %v", out, err)
	}
	b := bd.beads["x-1"]
	sweptOnFirst(b)()
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "push" {
			return errors.New("remote down")
		}
		return nil
	}
	out, err := intent.Release(bg, r.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, b, "A")
	if b.Status != "in_progress" || !hasWarning(out.Warnings, "reopened it to in_progress") {
		t.Errorf("bead = %+v, warnings %q; want it reopened locally", b, out.Warnings)
	}
}

// A landed ref ShowRef escapes (an & in its query): sweep's close of this
// run's own landing, in the form it writes now or as an older bops wrote it
// (the ref as it is), still reads as that landing's close, so neither land's
// re-check nor a done release reopens the bead.
func TestASweepCloseOfAnEscapedRefsOwnLandingLeavesItClosed(t *testing.T) {
	const ref = relandRef + "?tab=x&y"
	for _, reason := range []string{
		`merged via invalid-ref:https\x3a//github.com/o/r/pull/7\x3ftab\x3dx\x26y (` + relandSHA + ")",
		"merged via " + ref + " (" + relandSHA + ")",
	} {
		a, bd := claimedWithEarlierLanding(t)
		b := bd.beads["x-1"]
		start := rejectFirstPush(bd, func() { b.Status, b.CloseReason = "closed", reason })
		if out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: ref, SHA: relandSHA}); err != nil || out.Outcome != intent.OutcomeLanded {
			t.Fatalf("%s: land: %+v, %v", reason, out, err)
		}
		if b.Status != "closed" || countFrom(bd, start, "update x-1 --status") != 0 {
			t.Errorf("%s: land reopened it: status %s, calls %v", reason, b.Status, bd.calls[start:])
		}
		start = len(bd.calls)
		out, err := intent.Release(bg, a.env, "x-1", "done")
		if err != nil || out.Outcome != intent.OutcomeReleased {
			t.Fatalf("%s: release: %+v, %v", reason, out, err)
		}
		closedReleased(t, b, a.env.Run.ID)
		if n := countFrom(bd, start, "update x-1 --status"); n != 0 {
			t.Errorf("%s: calls = %v; want no reopen", reason, bd.calls[start:])
		}
	}
}
