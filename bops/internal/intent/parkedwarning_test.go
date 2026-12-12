package intent_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// The warning that a done release given back on a parked bead leaves it for a
// person to close (bops-9xxq): not said when it is stale.

// parkedAdviceSaid reports whether any warning carries the close-by-hand
// advice or the parked-done clause.
func parkedAdviceSaid(ws []string) bool {
	return slices.ContainsFunc(ws, func(w string) bool {
		return strings.Contains(w, "close it by hand") || strings.Contains(w, "so it got no bops:landing")
	})
}

// A claim that finishes a stranded done release on a bead a person set open
// for rework, then claims it, says nothing to close it and leaves no
// needs-human label to refuse the rework claim.
func TestAClaimThatReclaimsAParkedBeadGivesNoWarningAndNoNeedsHuman(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	bd.beads["x-1"].Status = "open"
	out, err := intent.Claim(bg, a.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	if parkedAdviceSaid(out.Warnings) {
		t.Errorf("warnings = %q; want no close-by-hand warning", out.Warnings)
	}
	if needsHumanAdded(bd) {
		t.Errorf("labels = %q; want no needs-human", bd.beads["x-1"].Labels)
	}
}

// The same under lock.mode none.
func TestLockOffClaimThatReclaimsAParkedBeadGivesNoWarningAndNoNeedsHuman(t *testing.T) {
	r := owedDoneOff(t)
	r.bd.beads["x-1"].Status = "open"
	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	if parkedAdviceSaid(out.Warnings) {
		t.Errorf("warnings = %q; want no close-by-hand warning", out.Warnings)
	}
	if needsHumanAdded(r.bd) {
		t.Errorf("labels = %q; want no needs-human", r.bd.beads["x-1"].Labels)
	}
}

// A reclaiming claim in every shape isReclaim accepts: both statuses, plain
// and forced. Where the claim takes the bead there is no warning and no label;
// where it ends without (a forced claim has nothing to take over from an
// unheld bead), the bead still waits for a person, so it is warned and marked.
func TestAReclaimingClaimInEveryShapeEndsConsistent(t *testing.T) {
	for _, status := range []string{"open", "ready"} {
		for _, force := range []bool{false, true} {
			t.Run(status+map[bool]string{false: "", true: "/force"}[force], func(t *testing.T) {
				remote, bd := bareRemote(t), newBD()
				bd.add("x-1")
				a := client(t, remote, "A", bd)
				doneDisplayFails(t, a, bd, "")()
				bd.beads["x-1"].Status = status
				out, err := intent.Claim(bg, a.env, "x-1", force)
				if err != nil {
					t.Fatalf("%+v, %v", out, err)
				}
				warned := parkedAdviceSaid(out.Warnings)
				if claimed := out.Outcome == intent.OutcomeClaimed; claimed == (warned || needsHumanAdded(bd)) {
					t.Errorf("outcome %q, warnings %q, labels %q; want warning and label exactly when the bead was not taken", out.Outcome, out.Warnings, bd.beads["x-1"].Labels)
				}
				if warned != needsHumanAdded(bd) {
					t.Errorf("warnings %q, labels %q; want the warning and the label together", out.Warnings, bd.beads["x-1"].Labels)
				}
			})
		}
	}
}

// A claim that finishes the stranded release on an open bead and is then
// refused (a blocking label) leaves the bead warned and marked, as before the
// claim was a reclaim: nothing else says a person must close it.
func TestAClaimRefusedAfterFinishingTheReleaseStillWarnsAndMarks(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	a.env.BlockingLabels = []string{"frozen"}
	doneDisplayFails(t, a, bd, "")()
	bd.beads["x-1"].Status = "open"
	bd.beads["x-1"].Labels = append(bd.beads["x-1"].Labels, "frozen")
	out, err := intent.Claim(bg, a.env, "x-1", false)
	if err != nil || out.Outcome == intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	if !parkedDoneWarned(out.Warnings, "open") || !needsHumanAdded(bd) {
		t.Errorf("warnings = %q, labels %q; want the warning and needs-human", out.Warnings, bd.beads["x-1"].Labels)
	}
}

// A resume is not a reclaim: it finishes the stranded release on an open bead
// and refuses (no claim to resume), so it warns and marks like any command.
func TestAClaimResumeOfAParkedBeadStillWarnsAndMarks(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	bd.beads["x-1"].Status = "open"
	out, err := intent.ClaimResume(bg, a.env, "x-1")
	if err != nil || out.Outcome == intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	if !parkedDoneWarned(out.Warnings, "open") || !needsHumanAdded(bd) {
		t.Errorf("warnings = %q, labels %q; want the warning and needs-human", out.Warnings, bd.beads["x-1"].Labels)
	}
}

// The same under lock.mode none, and a deferred bead, which a claim refuses.
func TestLockOffClaimRefusedStillWarnsAndMarksParkedBeads(t *testing.T) {
	for _, status := range []string{"blocked", "deferred", "review"} {
		t.Run(status, func(t *testing.T) {
			r := owedDoneOff(t)
			r.bd.beads["x-1"].Status = status
			out, err := intent.Claim(bg, r.env, "x-1", false)
			if err != nil || out.Outcome == intent.OutcomeClaimed {
				t.Fatalf("%+v, %v", out, err)
			}
			if !slices.ContainsFunc(out.Warnings, func(w string) bool {
				return strings.Contains(w, "the bead is "+status+", so it is given back with no bops:landing")
			}) || !needsHumanAdded(r.bd) {
				t.Errorf("warnings = %q, labels %q; want the warning and needs-human", out.Warnings, r.bd.beads["x-1"].Labels)
			}
		})
	}
}

// parkedThenPushChanges is a rig whose stranded done release is finished by a
// note on a bead set from, and whose ledger push merges the bead's status to
// to, as another clone's change would.
func parkedThenPushChanges(t *testing.T, from, to string) (*rig, *fakeBD, []string) {
	t.Helper()
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	bd.beads["x-1"].Status = from
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "push" {
			bd.beads["x-1"].Status = to
		}
		return nil
	}
	out, err := intent.Note(bg, a.env, "x-1", "NEXT: more")
	if err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	return a, bd, out.Warnings
}

// A status the push merged in is the one the warning names; back in progress
// or closed, there is no warning, and back in progress the needs-human label
// comes off.
func TestAParkedDoneWarningNamesTheStatusThePushMergedIn(t *testing.T) {
	_, _, ws := parkedThenPushChanges(t, "blocked", "open")
	if !parkedDoneWarned(ws, "open") || parkedDoneWarned(ws, "blocked") {
		t.Errorf("warnings = %q; want the status open named", ws)
	}
}

func TestAParkedDoneWarningIsSilentWhenThePushMergedInProgress(t *testing.T) {
	_, bd, ws := parkedThenPushChanges(t, "blocked", "in_progress")
	if parkedAdviceSaid(ws) {
		t.Errorf("warnings = %q; want none", ws)
	}
	if needsHumanAdded(bd) {
		t.Errorf("labels = %q; want needs-human removed", bd.beads["x-1"].Labels)
	}
}

// A failed removal of the needs-human label warns and does not fail the
// command.
func TestAParkedDoneLabelRemovalThatFailsWarns(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	bd.beads["x-1"].Status = "blocked"
	bd.fail = func(args []string) error {
		switch {
		case args[0] == "dolt" && args[1] == "push":
			bd.beads["x-1"].Status = "in_progress"
		case args[0] == "label" && args[1] == "remove":
			return errors.New("label store down")
		}
		return nil
	}
	out, err := intent.Note(bg, a.env, "x-1", "NEXT: more")
	if err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "removing the needs-human label failed") }) {
		t.Errorf("warnings = %q; want the failed removal said", out.Warnings)
	}
}

// A needs-human label a person set before the release is not one this release
// added, so it stays when the push merges the bead back in progress.
func TestAParkedDoneLabelAPersonSetStaysWhenThePushMergedInProgress(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	bd.beads["x-1"].Status = "blocked"
	bd.beads["x-1"].Labels = append(bd.beads["x-1"].Labels, "needs-human")
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "push" {
			bd.beads["x-1"].Status = "in_progress"
		}
		return nil
	}
	if _, err := intent.Note(bg, a.env, "x-1", "NEXT: more"); err != nil {
		t.Fatal(err)
	}
	if !needsHumanAdded(bd) {
		t.Errorf("labels = %q; want the person's needs-human kept", bd.beads["x-1"].Labels)
	}
}

func TestAParkedDoneWarningIsSilentWhenThePushMergedAClose(t *testing.T) {
	_, _, ws := parkedThenPushChanges(t, "blocked", "closed")
	if parkedAdviceSaid(ws) {
		t.Errorf("warnings = %q; want none", ws)
	}
}

// A custom status gets neutral wording that names it, with no advice to
// close the bead by hand, whether it is read before the push or merged in.
func TestAParkedDoneWarningForACustomStatusIsNeutral(t *testing.T) {
	for name, run := range map[string]func(t *testing.T) []string{
		"before the push": func(t *testing.T) []string {
			_, _, ws := parkedThenPushChanges(t, "review", "review")
			return ws
		},
		"merged in": func(t *testing.T) []string {
			_, _, ws := parkedThenPushChanges(t, "blocked", "review")
			return ws
		},
	} {
		t.Run(name, func(t *testing.T) {
			ws := run(t)
			if !slices.ContainsFunc(ws, func(w string) bool {
				return strings.HasPrefix(w, "x-1 was set review on the ledger") && strings.Contains(w, "will not close the bead when its merge request merges")
			}) {
				t.Errorf("warnings = %q; want neutral wording naming review", ws)
			}
			if strings.Contains(strings.Join(ws, "\n"), "close it by hand") {
				t.Errorf("warnings = %q; want no close-by-hand advice", ws)
			}
		})
	}
}

// A claim of a bead in a status it cannot take (blocked) is refused after it
// finishes the release, so nothing reclaims the bead: it is still warned and
// marked for a person.
func TestAClaimRefusedOnABlockedBeadStillWarnsAndMarksIt(t *testing.T) {
	for _, status := range []string{"blocked", "deferred"} {
		t.Run(status, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			doneDisplayFails(t, a, bd, "")()
			bd.beads["x-1"].Status = status
			out, err := intent.Claim(bg, a.env, "x-1", false)
			if err != nil || out.Outcome == intent.OutcomeClaimed {
				t.Fatalf("%+v, %v", out, err)
			}
			if !parkedDoneWarned(out.Warnings, status) || !needsHumanAdded(bd) {
				t.Errorf("warnings = %q, labels %q; want the warning and needs-human", out.Warnings, bd.beads["x-1"].Labels)
			}
		})
	}
}

// When the push that publishes the label removal fails, the command still
// succeeds and says the removal is not on the remote yet.
func TestAParkedDoneLabelRemovalPushThatFailsWarns(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	bd.beads["x-1"].Status = "blocked"
	removed := false
	bd.fail = func(args []string) error {
		switch {
		case args[0] == "label" && args[1] == "remove":
			removed = true
		case args[0] == "dolt" && args[1] == "push" && removed:
			return errors.New("remote gone")
		case args[0] == "dolt" && args[1] == "push":
			bd.beads["x-1"].Status = "in_progress"
		}
		return nil
	}
	out, err := intent.Note(bg, a.env, "x-1", "NEXT: more")
	if err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "the push of that failed") }) {
		t.Errorf("warnings = %q; want the failed push of the removal said", out.Warnings)
	}
}
