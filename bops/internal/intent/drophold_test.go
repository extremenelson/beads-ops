package intent_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// A part-way release whose bead cannot be read fails every push, and its
// error names the way out: release with the drop-hold option, which drops the
// local hold without reading the bead and says what it left undone
// (bops-0033).
func TestDropHoldIsAWayOutWhenAPartReleasesBeadCannotBeRead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	down := false
	failComment, failShow := true, false
	shownAtPush(bd, "x-1", &down, func(args []string) error {
		switch {
		case failComment && args[0] == "comments" && args[1] == "add" && args[2] == "x-1":
			return errors.New("dolt: database is locked")
		case args[0] == "comments" && args[1] == "add" && args[2] == "x-2":
			failShow = true
		case failShow && args[0] == "show" && args[1] == "x-1":
			return errors.New("dolt: database is locked")
		}
		return nil
	})
	if _, err := intent.Release(bg, a.env, "x-1", "scope"); err == nil {
		t.Fatal("release answered ok")
	}
	failComment = false
	out, err := intent.Release(bg, a.env, "x-2", "scope")
	if err != nil || !warned(out.Warnings, "x-1: its ledger display could not be read") {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if !warned(out.Warnings, "--drop-hold") {
		t.Errorf("the unreadable-bead warning does not name --drop-hold: %q", out.Warnings)
	}
	// The plain release still cannot read the bead.
	if _, err := intent.Release(bg, a.env, "x-1", "abandoned"); err == nil {
		t.Fatal("plain release of an unreadable bead answered ok")
	}
	if _, held := a.env.Run.Held["x-1"]; !held {
		t.Fatal("the failed release dropped the hold")
	}
	// The option takes only abandoned, and no text.
	if _, err := intent.ReleaseDropHold(bg, a.env, "x-1", "done", ""); !errors.Is(err, intent.ErrPrecondition) {
		t.Errorf("drop-hold with done: %v", err)
	}
	if _, err := intent.ReleaseDropHold(bg, a.env, "x-1", "abandoned", "why"); !errors.Is(err, intent.ErrPrecondition) {
		t.Errorf("drop-hold with text: %v", err)
	}
	out, err = intent.ReleaseDropHold(bg, a.env, "x-1", "abandoned", "")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("drop-hold: %+v, %v", out, err)
	}
	if !warned(out.Warnings, "claim ref") || !warned(out.Warnings, "ledger display") {
		t.Errorf("drop-hold does not say what it left undone: %+v", out)
	}
	if _, held := a.env.Run.Held["x-1"]; held {
		t.Error("the hold is still kept")
	}
	// A run that holds nothing is refused.
	if out, err := intent.ReleaseDropHold(bg, a.env, "x-1", "abandoned", ""); err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Detail, "does not hold") {
		t.Errorf("second drop-hold: %+v, %v", out, err)
	}
	if _, held := a.env.Run.Held["x-2"]; !held {
		t.Error("the drop of x-1 took x-2's hold too")
	}
}
