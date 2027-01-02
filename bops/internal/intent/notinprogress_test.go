package intent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/forge"
	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// parkedStatuses are the statuses a person can move a claimed bead to by
// hand, other than closed: none is one sweep reads.
var parkedStatuses = []string{"blocked", "deferred", "open"}

// givenBack checks a done release of a bead not in progress was given back
// with no done display: its status left as the person set it, no
// bops:landing, the claim taken off (no assignee, no run label) and run's
// bops:released reason=done comment written once, so a repeat replays.
func givenBack(t *testing.T, bd *fakeBD, before int, id, status, run string) {
	t.Helper()
	noLandingAdded(t, bd, before, id)
	b := bd.beads[id]
	n := 0
	for _, c := range b.Comments {
		if strings.HasPrefix(c, "bops:released run="+run+" reason=done ") {
			n++
		}
	}
	runLabel := slices.ContainsFunc(b.Labels, func(l string) bool { return strings.HasPrefix(l, "run:") })
	if b.Status != status || b.Assignee != "" || runLabel || slices.Contains(b.Labels, "bops:landing") || n != 1 {
		t.Errorf("ledger = %+v, %d released comments; want status %s, the claim off, no bops:landing, one release comment", b, n, status)
	}
	for _, c := range bd.calls[before:] {
		if c[0] == "update" && slices.Contains(c, id) && slices.Contains(c, "--status") {
			t.Errorf("status written: bd %v", c)
		}
	}
}

// A release --reason done whose display is still owed, on a bead a person
// parked after the release, gets no done display: bops:landing there is a
// label sweep (in-progress beads only) would never take off. sync gives the
// hold back (the claim taken off, the release's comment written, the status
// left), deletes the landing ref, which no landing shows any more, and warns
// that sweep will not close the bead.
func TestReleaseDonePendingOnAParkedBeadWritesNoDisplay(t *testing.T) {
	for _, status := range parkedStatuses {
		t.Run(status, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			doneDisplayFails(t, a, bd, "")()
			bd.beads["x-1"].Status = status
			before := len(bd.calls)
			out, err := intent.Sync(bg, a.env, false)
			if err != nil || len(out.LostClaims) != 0 || len(out.Warnings) != 1 || !parkedDoneWarned(out.Warnings, status) {
				t.Fatalf("%+v, %v; want only the sweep-will-not-close warning", out, err)
			}
			if _, ok := a.store.Entry("x-1"); ok {
				t.Error("hold kept")
			}
			givenBack(t, bd, before, "x-1", status, "A")
			claimRefDeleted(t, a, "x-1")
		})
	}
}

// The release's own repeat does the same, with its op and text, so it
// finds its record and answers replayed: the text is on the ledger.
func TestReleaseDonePendingOnAParkedBeadIsReplayedByItsRepeat(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "shipped")()
	bd.beads["x-1"].Status = "blocked"
	before := len(bd.calls)
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed || out.SavedTo != "" || !parkedDoneWarnedBy(out.Warnings, "blocked", "this release --reason done") {
		t.Fatalf("%+v, %v; want it replayed, with the sweep-will-not-close warning", out, err)
	}
	givenBack(t, bd, before, "x-1", "blocked", "A")
	if c := bd.beads["x-1"].Comments; !strings.HasSuffix(c[len(c)-1], "op="+out.OpID+"\nshipped") {
		t.Errorf("comment = %q", c[len(c)-1])
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	claimRefDeleted(t, a, "x-1")
}

// Another run's claim on the parked bead (claimed and parked since) is left
// alone: the hold is dropped and the landing ref deleted, nothing written.
func TestReleaseDonePendingOnAParkedBeadLeavesAnotherRunsClaim(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	b := bd.beads["x-1"]
	b.Status, b.Assignee, b.Labels = "blocked", "other", []string{"run:B"}
	before := len(bd.calls)
	if out, err := intent.Sync(bg, a.env, false); err != nil || strings.Contains(strings.Join(out.Warnings, "\n"), "x-1") {
		t.Fatalf("%+v, %v", out, err)
	}
	for _, c := range bd.calls[before:] {
		if slices.Contains(c, "x-1") && (c[0] == "update" || c[0] == "label" || c[0] == "comments" && c[1] == "add") {
			t.Errorf("wrote the ledger: bd %v", c)
		}
	}
	if b.Assignee != "other" || !slices.Contains(b.Labels, "run:B") {
		t.Errorf("ledger = %+v; another run's claim overwritten", b)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	claimRefDeleted(t, a, "x-1")
}

// A first release --reason done of a bead a person parked while it was held
// is given back the same way: no bops:landing, the status left as the
// person set it, the claim ref deleted rather than made landing, the text on
// the ledger, and a warning naming the status. A repeat replays.
func TestReleaseDoneOnAParkedBeadGivesTheHoldBackWithNoDisplay(t *testing.T) {
	for _, status := range parkedStatuses {
		t.Run(status, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			mustClaim(t, a, "x-1")
			markLanded(bd.beads["x-1"])
			bd.beads["x-1"].Status = status
			before, pushes := len(bd.calls), bd.count("dolt push")
			out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
			if err != nil || out.Outcome != intent.OutcomeReleased || out.LedgerPending || out.RefPending || out.SavedTo != "" {
				t.Fatalf("%+v, %v", out, err)
			}
			if !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, status) }) {
				t.Errorf("warnings = %q; want one naming %s", out.Warnings, status)
			}
			givenBack(t, bd, before, "x-1", status, "A")
			if c := bd.beads["x-1"].Comments; !strings.HasSuffix(c[len(c)-1], "\nshipped") {
				t.Errorf("comment = %q", c[len(c)-1])
			}
			if bd.count("dolt push") == pushes {
				t.Error("not pushed")
			}
			if _, ok := a.store.Entry("x-1"); ok {
				t.Error("hold kept")
			}
			claimRefDeleted(t, a, "x-1")
			again, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
			if err != nil || again.Outcome != intent.OutcomeReleased || !again.Replayed {
				t.Fatalf("repeat: %+v, %v; want it replayed", again, err)
			}
		})
	}
}

// A done release with no land record on a parked bead is still refused, the
// hold kept: only a closed bead skips the land check.
func TestReleaseDoneOnAParkedBeadWithoutALandRecordIsRefused(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	bd.beads["x-1"].Status = "blocked"
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Detail, "land record") {
		t.Fatalf("%+v, %v", out, err)
	}
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Error("hold dropped")
	}
}

// With the lock off, and for a hold claimed with it off once it is on, a
// done release of a parked bead is given back the same way: with the lock
// off the ledger is the only lock, so the claim must come off.
func TestReleaseDoneOnAParkedBeadWithoutARefIsGivenBack(t *testing.T) {
	for _, lockOn := range []bool{false, true} {
		t.Run(map[bool]string{false: "lock off", true: "legacy hold"}[lockOn], func(t *testing.T) {
			bd := newBD()
			bd.add("x-1")
			r := lockOffRig(t, "A", bd)
			if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
				t.Fatalf("%+v, %v", out, err)
			}
			markLanded(bd.beads["x-1"])
			bd.beads["x-1"].Status = "deferred"
			r.env.LockOff = !lockOn
			if lockOn {
				r.env.Lock.Git = quietNoGit{}
			}
			before := len(bd.calls)
			out, err := intent.Release(bg, r.env, "x-1", "done")
			if err != nil || out.Outcome != intent.OutcomeReleased || !strings.Contains(out.Detail, "deferred") {
				t.Fatalf("%+v, %v", out, err)
			}
			givenBack(t, bd, before, "x-1", "deferred", "A")
			if _, ok := r.store.Entry("x-1"); ok {
				t.Error("hold kept")
			}
		})
	}
}

// With the lock off, sync gives back a done release still owed on a bead
// set parked or reopened that still shows the hold's claim: its run label
// and assignee taken off, so the ledger, the only lock, shows no holder and
// another run's claim of the bead, once open, is not refused. It warns, as
// finishGivenOff does, that sweep will not close the bead.
func TestLockOffSyncGivesBackAnOwedReleaseOnAParkedBead(t *testing.T) {
	for _, status := range parkedStatuses {
		t.Run(status, func(t *testing.T) {
			r := owedDoneOff(t)
			r.bd.beads["x-1"].Status = status
			before := len(r.bd.calls)
			out, err := intent.Sync(bg, r.env, false)
			if err != nil {
				t.Fatalf("%+v, %v", out, err)
			}
			noBeadWarning(t, out.Warnings)
			if !parkedDoneWarned(out.Warnings, status) {
				t.Errorf("warnings = %q; want the sweep-will-not-close warning", out.Warnings)
			}
			givenBack(t, r.bd, before, "x-1", status, "A")
			if _, ok := r.store.Entry("x-1"); ok {
				t.Error("hold not dropped")
			}
			// A person closes it after the merge; with needs-human on it, no
			// run claims it before then, so the label is cleared first.
			r.bd.beads["x-1"].Status = "open"
			r.bd.beads["x-1"].Labels = slices.DeleteFunc(r.bd.beads["x-1"].Labels, func(l string) bool { return l == intent.LabelNeedsHuman })
			b := lockOffRig(t, "B", r.bd)
			if out, err := intent.Claim(bg, b.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
				t.Fatalf("claim after the give-back: %+v, %v", out, err)
			}
		})
	}
}

// closedGivenBack checks a release of a closed bead with reason: released, a
// warning naming the close, the bead still closed with its claim taken off,
// no label of the release's reason, its comment written once, and the hold
// gone.
func closedGivenBack(t *testing.T, out *intent.ReleaseOut, err error, bd *fakeBD, hold func() bool, reason string) {
	t.Helper()
	if err != nil || out.Outcome != intent.OutcomeReleased || out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "closed") }) {
		t.Errorf("warnings = %q; want one naming the close", out.Warnings)
	}
	b := bd.beads["x-1"]
	n := 0
	for _, c := range b.Comments {
		if strings.HasPrefix(c, "bops:released run=A reason="+reason+" ") {
			n++
		}
	}
	bad := slices.ContainsFunc(b.Labels, func(l string) bool {
		return strings.HasPrefix(l, "run:") || l == "bops:landing" || l == "bops:hold" || l == intent.LabelNeedsHuman
	})
	if b.Status != "closed" || b.Assignee != "" || bad || n != 1 {
		t.Errorf("ledger = %+v, %d released comments; want it closed, its claim off, no reason label", b, n)
	}
	for _, c := range bd.calls {
		if c[0] == "update" && slices.Contains(c, "--status") {
			t.Errorf("status written on a closed bead: bd %v", c)
		}
	}
	if hold() {
		t.Error("hold kept")
	}
}

// Any release of a bead a person closed by hand, with or without a land
// record, skips the land check, leaves the bead closed (a scope release no
// longer reopens it), deletes the claim ref and drops the hold. A repeat
// replays.
func TestReleaseOfABeadClosedByHandLeavesItClosed(t *testing.T) {
	for _, reason := range intent.ReleaseReasons {
		t.Run(reason, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			mustClaim(t, a, "x-1")
			bd.beads["x-1"].Status = "closed" // no land record
			bd.calls = nil
			out, err := intent.Release(bg, a.env, "x-1", reason)
			closedGivenBack(t, out, err, bd, func() bool { _, ok := a.store.Entry("x-1"); return ok }, reason)
			claimRefDeleted(t, a, "x-1")
			again, err := intent.Release(bg, a.env, "x-1", reason)
			if err != nil || again.Outcome != intent.OutcomeReleased || !again.Replayed {
				t.Fatalf("repeat: %+v, %v; want it replayed", again, err)
			}
		})
	}
}

// The same with the lock off, and for a hold claimed with it off.
func TestReleaseOfABeadClosedByHandWithoutARefLeavesItClosed(t *testing.T) {
	for _, lockOn := range []bool{false, true} {
		for _, reason := range []string{"done", "scope", "human"} {
			t.Run(map[bool]string{false: "lock off", true: "legacy hold"}[lockOn]+"/"+reason, func(t *testing.T) {
				bd := newBD()
				bd.add("x-1")
				r := lockOffRig(t, "A", bd)
				if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
					t.Fatalf("%+v, %v", out, err)
				}
				bd.beads["x-1"].Status = "closed"
				r.env.LockOff = !lockOn
				if lockOn {
					r.env.Lock.Git = quietNoGit{}
				}
				bd.calls = nil
				out, err := intent.Release(bg, r.env, "x-1", reason)
				closedGivenBack(t, out, err, bd, func() bool { _, ok := r.store.Entry("x-1"); return ok }, reason)
			})
		}
	}
}

// A close that lands between the release's status check and its display
// write (another process on this ledger) still never has its status
// changed: a scope release writes no --status open on it.
func TestReleaseScopeOnABeadClosedMeanwhileLeavesItClosed(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	shows := 0
	bd.fail = func(args []string) error {
		if args[0] == "show" && slices.Contains(args, "x-1") {
			if shows++; shows == 2 { // the display's own read
				bd.beads["x-1"].Status = "closed"
			}
		}
		return nil
	}
	bd.calls = nil
	out, err := intent.Release(bg, a.env, "x-1", "scope")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	b := bd.beads["x-1"]
	if b.Status != "closed" || slices.Contains(b.Labels, "bops:hold") {
		t.Errorf("ledger = %+v; want it left closed, with no bops:hold", b)
	}
}

// A done release's display write that first sees the bead parked (after
// the release's own check made the ref landing) adds no bops:landing and
// writes the rest of the give-back; the landing ref stays, and gc deletes
// it once it sees the release's comment on a bead with no bops:landing.
func TestReleaseDoneOnABeadParkedMeanwhileAddsNoLanding(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	shows := 0
	bd.fail = func(args []string) error {
		if args[0] == "show" && slices.Contains(args, "x-1") {
			if shows++; shows == 2 { // the display's own read
				bd.beads["x-1"].Status = "blocked"
			}
		}
		return nil
	}
	before := len(bd.calls)
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	givenBack(t, bd, before, "x-1", "blocked", "A")
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateLanding {
		t.Errorf("ref = %+v, %v; want the landing ref left for gc", ref, err)
	}
}

// A claim whose own ledger display never landed leaves the bead reading
// open, though no person parked it: a done release then refuses, changing
// nothing, rather than give back a bead whose merge request is open. Once
// sync writes the display, the release goes on as usual.
func TestReleaseDoneWhoseClaimDisplayIsPendingIsRefused(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	broken := true
	bd.fail = func(args []string) error {
		if broken && args[0] == "update" {
			return errors.New("bd update: boom")
		}
		return nil
	}
	if out, err := intent.Claim(bg, a.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	broken = false
	markLanded(bd.beads["x-1"])
	sha := liveSHA(t, a, "x-1")
	before := len(bd.calls)
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Detail, "bops sync") {
		t.Fatalf("%+v, %v", out, err)
	}
	if slices.ContainsFunc(bd.calls[before:], func(c []string) bool {
		return slices.Contains(c, "x-1") && (c[0] == "update" || c[0] == "comments" && c[1] == "add")
	}) {
		t.Errorf("wrote the ledger: %v", bd.calls[before:])
	}
	if _, ok := a.store.Entry("x-1"); !ok || liveSHA(t, a, "x-1") != sha {
		t.Error("hold or ref changed")
	}
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	out, err = intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || !slices.Contains(bd.beads["x-1"].Labels, "bops:landing") {
		t.Fatalf("%+v, %v, ledger %+v", out, err, bd.beads["x-1"])
	}
}

// A give-back of an owed display whose push fails keeps the hold marked
// delete pending, so the next sync deletes the landing ref rather than
// finish it as a landing and leave it.
func TestReleaseDonePendingOnAParkedBeadWhosePushFailsDeletesTheRefLater(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	bd.beads["x-1"].Status = "blocked"
	pushFails := true
	bd.fail = func(args []string) error {
		if pushFails && args[0] == "dolt" && args[1] == "push" {
			return errors.New("bd dolt push: unreachable")
		}
		return nil
	}
	before := len(bd.calls)
	// sync's own push fails too, so it errs; the hold's warning says why.
	if out, _ := intent.Sync(bg, a.env, false); out == nil || !parkedDoneWarned(out.Warnings, "blocked") {
		t.Fatalf("%+v; want a warning", out)
	}
	givenBack(t, bd, before, "x-1", "blocked", "A")
	if e, ok := a.store.Entry("x-1"); !ok || !e.DeletePending {
		t.Fatalf("journal = %+v, %v; want the hold kept, delete pending", e, ok)
	}
	pushFails = false
	if out, err := intent.Sync(bg, a.env, false); err != nil || parkedDoneWarned(out.Warnings, "blocked") {
		t.Fatalf("%+v, %v; want the ref deleted with no second warning", out, err)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	claimRefDeleted(t, a, "x-1")
	givenBack(t, bd, before, "x-1", "blocked", "A")
}

// Whichever command finishes a done release stranded on a bead a person
// parked meanwhile (doneOffProgress) says, as a first done release of a
// parked bead does, that sweep will not close the bead: it got no
// bops:landing, and its landing ref is deleted.
func TestAStrandedDoneReleaseFinishedOnAParkedBeadWarns(t *testing.T) {
	cmds := map[string]func(a *rig) ([]string, error){
		"note": func(a *rig) ([]string, error) {
			out, err := intent.Note(bg, a.env, "x-1", "NEXT: more")
			return warningsOf(out, err, func() []string { return out.Warnings })
		},
		"renew": func(a *rig) ([]string, error) {
			out, err := intent.Renew(bg, a.env, []string{"x-1"})
			return warningsOf(out, err, func() []string { return out.Warnings })
		},
		"claim": func(a *rig) ([]string, error) {
			out, err := intent.Claim(bg, a.env, "x-1", false)
			return warningsOf(out, err, func() []string { return out.Warnings })
		},
		"land": func(a *rig) ([]string, error) {
			out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: prRef, SHA: prSHA})
			return warningsOf(out, err, func() []string { return out.Warnings })
		},
		"release": func(a *rig) ([]string, error) {
			out, err := intent.Release(bg, a.env, "x-1", "scope")
			return warningsOf(out, err, func() []string { return out.Warnings })
		},
		"sync": func(a *rig) ([]string, error) {
			out, err := intent.Sync(bg, a.env, false)
			return warningsOf(out, err, func() []string { return out.Warnings })
		},
	}
	for name, run := range cmds {
		t.Run(name, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			doneDisplayFails(t, a, bd, "")()
			bd.beads["x-1"].Status = "blocked"
			before := len(bd.calls)
			ws, err := run(a)
			if err != nil {
				t.Fatalf("%v; warnings %q", err, ws)
			}
			if !parkedDoneWarned(ws, "blocked") {
				t.Errorf("warnings = %q; want the sweep-will-not-close warning", ws)
			}
			givenBack(t, bd, before, "x-1", "blocked", "A")
			claimRefDeleted(t, a, "x-1")
		})
	}
}

// A process killed between doneOffProgress's give-back and its push leaves
// the hold with no ledger_pending and no delete intent, its ref landing, the
// bead parked and given back. The next command still deletes the landing ref
// and warns, once, that sweep will not close the bead (bops-ymuh).
func TestADoneReleaseKilledBetweenGiveBackAndPushOnAParkedBeadStillDeletesAndWarns(t *testing.T) {
	cmds := map[string]func(a *rig) ([]string, error){
		"note": func(a *rig) ([]string, error) {
			out, err := intent.Note(bg, a.env, "x-1", "NEXT: more")
			return warningsOf(out, err, func() []string { return out.Warnings })
		},
		"renew": func(a *rig) ([]string, error) {
			out, err := intent.Renew(bg, a.env, []string{"x-1"})
			return warningsOf(out, err, func() []string { return out.Warnings })
		},
		"claim": func(a *rig) ([]string, error) {
			out, err := intent.Claim(bg, a.env, "x-1", false)
			return warningsOf(out, err, func() []string { return out.Warnings })
		},
		"land": func(a *rig) ([]string, error) {
			out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: prRef, SHA: prSHA})
			return warningsOf(out, err, func() []string { return out.Warnings })
		},
		"release": func(a *rig) ([]string, error) {
			out, err := intent.Release(bg, a.env, "x-1", "scope")
			return warningsOf(out, err, func() []string { return out.Warnings })
		},
		"sync": func(a *rig) ([]string, error) {
			out, err := intent.Sync(bg, a.env, false)
			return warningsOf(out, err, func() []string { return out.Warnings })
		},
	}
	for name, run := range cmds {
		t.Run(name, func(t *testing.T) {
			a, bd := killedAfterGiveBack(t)
			before := len(bd.calls)
			ws, err := run(a)
			if err != nil {
				t.Fatalf("%v; warnings %q", err, ws)
			}
			if !parkedDoneWarned(ws, "blocked") {
				t.Errorf("warnings = %q; want the sweep-will-not-close warning", ws)
			}
			if _, ok := a.store.Entry("x-1"); ok {
				t.Error("hold kept")
			}
			claimRefDeleted(t, a, "x-1")
			// One bops:released comment still (the killed process's), none
			// from the finishing command.
			givenBack(t, bd, before, "x-1", "blocked", "A")
		})
	}
}

// killedAfterGiveBack is a rig whose done release on a parked bead was killed
// at its ledger push, after the give-back: the hold is kept with neither
// ledger_pending nor delete pending, the ref landing.
func killedAfterGiveBack(t *testing.T) (*rig, *fakeBD) {
	t.Helper()
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	bd.beads["x-1"].Status = "blocked"
	killed, hit := true, false
	bd.fail = func(args []string) error {
		if killed && args[0] == "dolt" && args[1] == "push" {
			hit = true
			panic("killed")
		}
		return nil
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = intent.Note(bg, a.env, "x-1", "NEXT: more")
	}()
	killed = false
	bd.fail = nil
	if !hit {
		t.Fatal("the push the process was killed at never ran")
	}
	e, ok := a.store.Entry("x-1")
	if !ok || e.LedgerPending || e.DeletePending {
		t.Fatalf("journal = %+v, %v; want the hold kept with neither ledger_pending nor delete pending", e, ok)
	}
	return a, bd
}

// A failed read of the bead on that finishing path keeps the hold, so a later
// command finishes it, rather than pushing and dropping the hold with the
// landing ref left (bops-ymuh).
func TestAKilledDoneReleaseOnAParkedBeadWithAFailedReadKeepsTheHold(t *testing.T) {
	a, bd := killedAfterGiveBack(t)
	bd.fail = func(args []string) error {
		if args[0] == "show" {
			return errors.New("bd show: unreadable")
		}
		return nil
	}
	// Whether the command itself errs is its own business; the hold must stay.
	_, _ = intent.Note(bg, a.env, "x-1", "NEXT: more")
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Fatal("hold dropped on a failed read")
	}
	bd.fail = nil
	before := len(bd.calls)
	out, err := intent.Note(bg, a.env, "x-1", "NEXT: more")
	if err != nil || !parkedDoneWarned(out.Warnings, "blocked") {
		t.Fatalf("%+v, %v; want the warning once the read works", out, err)
	}
	claimRefDeleted(t, a, "x-1")
	givenBack(t, bd, before, "x-1", "blocked", "A")
}

// warningsOf is a command's warnings, or none for a nil result.
func warningsOf[T any](out *T, err error, ws func() []string) ([]string, error) {
	if out == nil {
		return nil, err
	}
	return ws(), err
}

// parkedDoneWarned reports whether ws says x-1, set status, will not be
// closed by sweep and is for a person to close, naming run A's release as
// one this command finished.
func parkedDoneWarned(ws []string, status string) bool {
	return parkedDoneWarnedBy(ws, status, "the release --reason done by run A, which this command finished")
}

// parkedDoneWarnedBy is parkedDoneWarned naming the release as by.
func parkedDoneWarnedBy(ws []string, status, by string) bool {
	return slices.ContainsFunc(ws, func(w string) bool {
		return strings.HasPrefix(w, "x-1 was set "+status+" on the ledger before "+by+", so it got no bops:landing") &&
			strings.Contains(w, "will not be closed when its merge request merges: close it by hand once it does")
	})
}

// A finished done release whose landing ref delete fails still warns, once:
// the hold is kept delete pending, and the next sync deletes the ref
// without saying it again.
func TestAStrandedDoneReleaseOnAParkedBeadWhoseRefDeleteFailsWarnsOnce(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	bd.beads["x-1"].Status = "blocked"
	before := len(bd.calls)
	a.env.Lock.Git = &deleteFails{Git: a.git}
	out, _ := intent.Note(bg, a.env, "x-1", "NEXT: more")
	if out == nil || !parkedDoneWarned(out.Warnings, "blocked") {
		t.Fatalf("%+v; want the sweep-will-not-close warning", out)
	}
	if e, ok := a.store.Entry("x-1"); !ok || !e.DeletePending {
		t.Fatalf("journal = %+v, %v; want the hold kept, delete pending", e, ok)
	}
	a.env.Lock.Git = a.git
	sout, err := intent.Sync(bg, a.env, false)
	if err != nil || parkedDoneWarned(sout.Warnings, "blocked") {
		t.Fatalf("%+v, %v; want the ref deleted with no second warning", sout, err)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	claimRefDeleted(t, a, "x-1")
	givenBack(t, bd, before, "x-1", "blocked", "A")
}

// stealBeforeDelete has another run take a bead's ref just before this
// run's leased delete of it.
type stealBeforeDelete struct {
	lock.Git
	thief *lock.Lock
	id    string
	done  bool
}

func (g *stealBeforeDelete) Run(ctx context.Context, c lock.Cmd) (lock.Output, error) {
	if !g.done && c.Args[0] == "push" && strings.HasPrefix(c.Args[len(c.Args)-1], ":") {
		g.done = true
		sha, found, err := g.thief.Live(ctx, g.id)
		if err != nil || !found {
			return lock.Output{}, fmt.Errorf("thief read: %v, %v", found, err)
		}
		if _, err := g.thief.Replace(ctx, g.id, sha, lock.StateHeld); err != nil {
			return lock.Output{}, err
		}
	}
	return g.Git.Run(ctx, c)
}

// One whose landing ref another run took before its delete gives the bead
// back but does not warn: the bead is that run's, which the command names
// as the holder, and the ref is left alone.
func TestAStrandedDoneReleaseOnAParkedBeadWhoseRefWasTakenDoesNotWarn(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	b := client(t, remote, "B", newBD())
	doneDisplayFails(t, a, bd, "")()
	bd.beads["x-1"].Status = "blocked"
	a.env.Lock.Git = &stealBeforeDelete{Git: a.git, thief: b.env.Lock, id: "x-1"}
	out, err := intent.Sync(bg, a.env, false)
	if err != nil || parkedDoneWarned(out.Warnings, "blocked") || len(out.LostClaims) != 1 {
		t.Fatalf("%+v, %v; want x-1 lost to B and no sweep-will-not-close warning", out, err)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	if liveSHA(t, a, "x-1") == "" {
		t.Error("B's ref was deleted")
	}
	a.env.Lock.Git = a.git
	if out, err := intent.Sync(bg, a.env, false); err != nil || strings.Contains(strings.Join(out.Warnings, "\n"), "x-1") {
		t.Fatalf("%+v, %v; want nothing more for x-1", out, err)
	}
	if liveSHA(t, a, "x-1") == "" {
		t.Error("B's ref was deleted on retry")
	}
}

// One whose push merges in a close made elsewhere meanwhile does not tell a
// person to close the bead: it is closed.
func TestAStrandedDoneReleaseOnAParkedBeadClosedElsewhereDoesNotWarn(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	bd.beads["x-1"].Status = "blocked"
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "push" {
			bd.beads["x-1"].Status = "closed" // the pull before the push merged it in
		}
		return nil
	}
	out, err := intent.Note(bg, a.env, "x-1", "NEXT: more")
	if err != nil || out == nil || strings.Contains(strings.Join(out.Warnings, "\n"), "close it by hand") {
		t.Fatalf("%+v, %v; want no close-it-by-hand warning", out, err)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	claimRefDeleted(t, a, "x-1")
}

// parkingForge reports every ref merged and, asked, parks x-1 first: a
// person sets it blocked between sweep's list read and its bead lock.
type parkingForge struct {
	mergedForge
	bd *fakeBD
}

func (f parkingForge) IsMerged(ctx context.Context, ref string) (forge.Merged, string) {
	f.bd.beads["x-1"].Status = "blocked"
	return f.mergedForge.IsMerged(ctx, ref)
}

// Sweep, finishing a stranded done release of a bead parked after its list
// read, gives the bead back, lists it pending and closes nothing. It says
// nothing to close it by hand: the bead is pending (bops-9xxq).
func TestSweepFinishingAStrandedDoneReleaseOnAParkedBeadListsItPendingWithoutWarning(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	// Landed by this run, so sweep takes the landing ref for its own.
	bd.beads["x-1"].Metadata = json.RawMessage(`{"bops":{"landed":[{"ref":"https://github.com/o/r/pull/1","sha":"abc1234","run":"` + a.env.Run.ID + `","at":"t"}]}}`)
	before := len(bd.calls)
	out, err := intent.Sweep(bg, a.env, parkingForge{bd: bd}, false)
	if err != nil || len(out.Closed) != 0 || !slices.Contains(out.Pending, "x-1") || parkedAdviceSaid(out.Warnings) {
		t.Fatalf("%+v, %v; want nothing closed, x-1 pending and no sweep-will-not-close warning", out, err)
	}
	givenBack(t, bd, before, "x-1", "blocked", "A")
	claimRefDeleted(t, a, "x-1")
}

// A failed read after the push keeps the warning: only a close the read
// shows drops it.
func TestAStrandedDoneReleaseOnAParkedBeadWhoseReadAfterPushFailsWarns(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	bd.beads["x-1"].Status = "blocked"
	pushed := false
	bd.fail = func(args []string) error {
		switch {
		case args[0] == "dolt" && args[1] == "push":
			pushed = true
		case pushed && args[0] == "show":
			return errors.New("bd show: database is busy")
		}
		return nil
	}
	out, err := intent.Note(bg, a.env, "x-1", "NEXT: more")
	if out == nil || !parkedDoneWarned(out.Warnings, "blocked") {
		t.Fatalf("%+v, %v; want the sweep-will-not-close warning", out, err)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	claimRefDeleted(t, a, "x-1")
}
