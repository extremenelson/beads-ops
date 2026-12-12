package intent_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// needsHumanAdded reports whether the bead x-1 carries the needs-human label.
func needsHumanAdded(bd *fakeBD) bool {
	return slices.Contains(bd.beads["x-1"].Labels, intent.LabelNeedsHuman)
}

// labelAddedWarned reports whether ws holds the parked-done warning saying the
// needs-human label was added.
func labelAddedWarned(ws []string) bool {
	return slices.ContainsFunc(ws, func(w string) bool {
		return strings.Contains(w, "close it by hand once it does") && strings.Contains(w, "needs-human label was added")
	})
}

// A done release given back on a bead a person set blocked, deferred or open
// leaves the needs-human label on it, so it leaves every loop's ready list
// and a person closes it after the merge (bops-p79b).
func TestReleaseDoneOnAParkedBeadAddsNeedsHuman(t *testing.T) {
	for _, status := range parkedStatuses {
		t.Run(status, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			mustClaim(t, a, "x-1")
			markLanded(bd.beads["x-1"])
			bd.beads["x-1"].Status = status
			out, err := intent.Release(bg, a.env, "x-1", "done")
			if err != nil || out.Outcome != intent.OutcomeReleased {
				t.Fatalf("%+v, %v", out, err)
			}
			if !needsHumanAdded(bd) {
				t.Errorf("labels = %q; want needs-human", bd.beads["x-1"].Labels)
			}
			if !labelAddedWarned(out.Warnings) {
				t.Errorf("warnings = %q; want the warning to say the label was added", out.Warnings)
			}
		})
	}
}

// A done release finished by a later command, after one killed before its
// display landed and a person parked the bead, adds the label too: sync, and
// the release's own repeat.
func TestSettledDoneReleaseOnAParkedBeadAddsNeedsHuman(t *testing.T) {
	for _, status := range parkedStatuses {
		t.Run(status+" sync", func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			doneDisplayFails(t, a, bd, "")()
			bd.beads["x-1"].Status = status
			out, err := intent.Sync(bg, a.env, false)
			if err != nil || !needsHumanAdded(bd) || !labelAddedWarned(out.Warnings) {
				t.Fatalf("%+v, %v; labels %q; want needs-human added and said", out, err, bd.beads["x-1"].Labels)
			}
		})
		t.Run(status+" repeat", func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			doneDisplayFails(t, a, bd, "shipped")()
			bd.beads["x-1"].Status = status
			out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
			if err != nil || !needsHumanAdded(bd) || !labelAddedWarned(out.Warnings) {
				t.Fatalf("%+v, %v; labels %q; want needs-human added and said", out, err, bd.beads["x-1"].Labels)
			}
		})
	}
}

// With the lock off, sync's give-back of an owed done release on a parked
// bead adds the label as well.
func TestLockOffSettledDoneReleaseOnAParkedBeadAddsNeedsHuman(t *testing.T) {
	r := owedDoneOff(t)
	r.bd.beads["x-1"].Status = "blocked"
	out, err := intent.Sync(bg, r.env, false)
	if err != nil || !needsHumanAdded(r.bd) || !labelAddedWarned(out.Warnings) {
		t.Fatalf("%+v, %v; labels %q; want needs-human added and said", out, err, r.bd.beads["x-1"].Labels)
	}
}

// With the lock off, a command that finishes a given done release before it
// acts (finishGivenOff, here a claim) on a parked bead adds the label too.
func TestLockOffClaimFinishingAGivenDoneReleaseOnAParkedBeadAddsNeedsHuman(t *testing.T) {
	r := owedDoneOff(t)
	r.bd.beads["x-1"].Status = "blocked"
	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || !needsHumanAdded(r.bd) {
		t.Fatalf("%+v, %v; labels %q; want needs-human added", out, err, r.bd.beads["x-1"].Labels)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool {
		return strings.Contains(w, "finished the release --reason done") && strings.Contains(w, "needs-human label was added")
	}) {
		t.Errorf("warnings = %q; want the finished-release warning to say the label was added", out.Warnings)
	}
}

// With the lock off, a failed label write in a command that finishes a given
// done release still finishes it (the hold is dropped) and the warning says the
// bead was not marked.
func TestLockOffClaimFinishingAGivenDoneReleaseWhoseLabelWriteFailsStillFinishes(t *testing.T) {
	r := owedDoneOff(t)
	r.bd.beads["x-1"].Status = "blocked"
	r.bd.fail = func(args []string) error {
		if args[0] == "label" && args[1] == "add" && args[3] == intent.LabelNeedsHuman {
			return errors.New("label write refused")
		}
		return nil
	}
	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil && out == nil {
		t.Fatalf("%v", err)
	}
	if _, ok := r.store.Entry("x-1"); ok && out != nil && out.Outcome == intent.OutcomeClaimed {
		t.Error("hold kept")
	}
	if out == nil || !slices.ContainsFunc(out.Warnings, func(w string) bool {
		return strings.Contains(w, "finished the release --reason done") && strings.Contains(w, "adding the needs-human label failed")
	}) {
		t.Errorf("%+v, %v; want the finished-release warning to say the label failed", out, err)
	}
}

// A done release of a bead still in progress is the ordinary landing: no
// needs-human label.
func TestReleaseDoneInProgressAddsNoNeedsHuman(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	if needsHumanAdded(bd) {
		t.Errorf("labels = %q; want no needs-human", bd.beads["x-1"].Labels)
	}
}

// A bead a person already labelled needs-human takes the done release as
// well (bd label add on an existing label is harmless), and the same release
// given again does not fail or add a second label.
func TestDoneReleaseOnAParkedBeadAlreadyLabelledAndRepeated(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	bd.beads["x-1"].Status = "blocked"
	bd.beads["x-1"].Labels = append(bd.beads["x-1"].Labels, intent.LabelNeedsHuman)
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || !labelAddedWarned(out.Warnings) {
		t.Fatalf("first: %+v, %v", out, err)
	}
	again, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil {
		t.Fatalf("repeat: %+v, %v", again, err)
	}
	n := 0
	for _, l := range bd.beads["x-1"].Labels {
		if l == intent.LabelNeedsHuman {
			n++
		}
	}
	if n != 1 {
		t.Errorf("labels = %q; want needs-human once", bd.beads["x-1"].Labels)
	}
	for _, w := range again.Warnings {
		if strings.Contains(w, "label failed") {
			t.Errorf("repeat warned of a failed label: %q", again.Warnings)
		}
	}
}

// A label write that fails still releases, and the warning says the bead was
// not marked, on the direct path and the settle path.
func TestFailedNeedsHumanWriteStillReleasesAndSaysSo(t *testing.T) {
	failLabel := func(bd *fakeBD) {
		prev := bd.fail
		bd.fail = func(args []string) error {
			if args[0] == "label" && args[1] == "add" && args[3] == intent.LabelNeedsHuman {
				return errors.New("label write refused")
			}
			if prev != nil {
				return prev(args)
			}
			return nil
		}
	}
	said := func(ws []string) bool {
		return slices.ContainsFunc(ws, func(w string) bool {
			return strings.Contains(w, "close it by hand once it does") &&
				strings.Contains(w, "adding the needs-human label failed") && strings.Contains(w, "label write refused")
		})
	}
	t.Run("direct", func(t *testing.T) {
		remote, bd := bareRemote(t), newBD()
		bd.add("x-1")
		a := client(t, remote, "A", bd)
		mustClaim(t, a, "x-1")
		markLanded(bd.beads["x-1"])
		bd.beads["x-1"].Status = "blocked"
		failLabel(bd)
		out, err := intent.Release(bg, a.env, "x-1", "done")
		if err != nil || out.Outcome != intent.OutcomeReleased || !said(out.Warnings) || needsHumanAdded(bd) {
			t.Fatalf("%+v, %v; labels %q", out, err, bd.beads["x-1"].Labels)
		}
		if _, ok := a.store.Entry("x-1"); ok {
			t.Error("hold kept")
		}
	})
	t.Run("settle", func(t *testing.T) {
		remote, bd := bareRemote(t), newBD()
		bd.add("x-1")
		a := client(t, remote, "A", bd)
		doneDisplayFails(t, a, bd, "")()
		bd.beads["x-1"].Status = "blocked"
		failLabel(bd)
		out, err := intent.Sync(bg, a.env, false)
		if err != nil || !said(out.Warnings) || needsHumanAdded(bd) {
			t.Fatalf("%+v, %v; labels %q", out, err, bd.beads["x-1"].Labels)
		}
		if _, ok := a.store.Entry("x-1"); ok {
			t.Error("hold kept")
		}
	})
}
