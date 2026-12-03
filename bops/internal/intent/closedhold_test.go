package intent_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// A note on a bead a person closed by hand is refused, with next saying
// what to do: refreshing its ref would make it newer than the close, which
// gc keeps for good. Nothing is written and the ref is left as it was.
func TestNoteOnABeadClosedByHandIsRefused(t *testing.T) {
	for _, landed := range []bool{true, false} {
		remote, bd := bareRemote(t), newBD()
		bd.add("x-1")
		a := client(t, remote, "A", bd)
		mustClaim(t, a, "x-1")
		if landed {
			markLanded(bd.beads["x-1"])
		}
		bd.beads["x-1"].Status = "closed"
		sha, comments := liveSHA(t, a, "x-1"), len(bd.beads["x-1"].Comments)
		bd.calls = nil
		out, err := intent.Note(bg, a.env, "x-1", "progress\n\nNEXT: more")
		if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "closed") || out.SavedTo == "" {
			t.Fatalf("landed=%v: %+v, %v", landed, out, err)
		}
		// A release of a closed bead needs no land record, so next is the same.
		if !strings.Contains(out.Next, "the bead was closed") || !strings.Contains(out.Next, "release x-1 --reason done") || !strings.Contains(out.Next, "leaves it closed") {
			t.Errorf("landed=%v: next = %q", landed, out.Next)
		}
		if liveSHA(t, a, "x-1") != sha {
			t.Error("the ref was refreshed")
		}
		if len(bd.beads["x-1"].Comments) != comments || bd.count("heartbeat") != 0 {
			t.Errorf("note wrote the ledger: %v", bd.calls)
		}
		if _, ok := a.store.Entry("x-1"); !ok {
			t.Error("the hold must stay for the release")
		}
	}
}

// A note repeated on a bead closed since is refused too, still replayed.
func TestNoteRepeatOnABeadClosedByHandIsRefused(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	if out, err := intent.Note(bg, a.env, "x-1", "NEXT: more"); err != nil || out.Outcome != intent.OutcomeNoted {
		t.Fatalf("%+v, %v", out, err)
	}
	bd.beads["x-1"].Status = "closed"
	sha := liveSHA(t, a, "x-1")
	out, err := intent.Note(bg, a.env, "x-1", "NEXT: more")
	if err != nil || out.Outcome != intent.OutcomeRefused || !out.Replayed || out.Next == "" || out.SavedTo != "" {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "x-1") != sha {
		t.Error("the ref was refreshed")
	}
}

// A note whose status read fails still notes, with a warning: a note must
// work when it can.
func TestNoteWhoseStatusReadFailsStillNotes(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	bd.fail = func(args []string) error {
		if args[0] == "show" {
			return errors.New("database is locked")
		}
		return nil
	}
	out, err := intent.Note(bg, a.env, "x-1", "NEXT: more")
	if err != nil || out.Outcome != intent.OutcomeNoted || !strings.Contains(strings.Join(out.Warnings, "\n"), "ledger status not checked") {
		t.Fatalf("%+v, %v", out, err)
	}
}

// A renew refuses a bead closed by hand, with next, and renews the others;
// one ledger read covers them all.
func TestRenewRefusesABeadClosedByHand(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	markLanded(bd.beads["x-1"])
	bd.beads["x-1"].Status = "closed"
	closedSHA, openSHA := liveSHA(t, a, "x-1"), liveSHA(t, a, "x-2")
	bd.calls = nil
	out, err := intent.Renew(bg, a.env, []string{"x-1", "x-2"})
	if err != nil || !out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	renewed(t, out, map[string]string{"x-1": intent.OutcomeRefused, "x-2": intent.OutcomeRenewed})
	if b := out.Beads[0]; !strings.Contains(b.Reason, "closed") || !strings.Contains(b.Next, "bops release x-1 --reason done") {
		t.Errorf("x-1: %+v", b)
	}
	if out.Beads[1].Next != "" {
		t.Errorf("x-2: %+v", out.Beads[1])
	}
	if liveSHA(t, a, "x-1") != closedSHA || liveSHA(t, a, "x-2") == openSHA {
		t.Error("want the closed bead's ref left and the open one's refreshed")
	}
	if n := bd.count("show"); n != 1 {
		t.Errorf("bd show ran %d times; want one read for every bead", n)
	}
	noLedgerWrites(t, bd)
}

// A renew whose status read fails renews all the same, with a warning: it
// is a heartbeat, so it fails open.
func TestRenewWhoseStatusReadFailsStillRenews(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	bd.beads["x-1"].Status = "closed"
	bd.fail = func(args []string) error {
		if args[0] == "show" {
			return errors.New("database is locked")
		}
		return nil
	}
	out, err := intent.Renew(bg, a.env, []string{"x-1"})
	if err != nil || out.Negative() || !strings.Contains(strings.Join(out.Warnings, "\n"), "ledger status not checked") {
		t.Fatalf("%+v, %v", out, err)
	}
}

// A done release on a closed bead whose ref delete fails answers released
// with ref_pending, the hold kept marked for delete; bops sync deletes it.
func TestReleaseDoneOnABeadClosedByHandWhoseRefDeleteFailsIsFinishedBySync(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	bd.beads["x-1"].Status = "closed"
	down := true
	a.env.Lock.Git = &pushesFail{Git: a.env.Lock.Git, down: &down}
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.RefPending || !strings.Contains(strings.Join(out.Warnings, "\n"), "claim ref not removed yet") {
		t.Fatalf("%+v, %v", out, err)
	}
	closedReleased(t, bd.beads["x-1"], "A")
	if e, ok := a.store.Entry("x-1"); !ok || !e.DeletePending {
		t.Fatalf("hold = %+v, %v; want it kept, delete pending", e, ok)
	}
	down = false
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	claimRefDeleted(t, a, "x-1")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after sync")
	}
	again, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || again.Outcome != intent.OutcomeReleased || !again.Replayed {
		t.Fatalf("repeat: %+v, %v; want it replayed", again, err)
	}
	closedReleased(t, bd.beads["x-1"], "A")
}

// The closed check reuses the land check's read of the bead: a second read
// that fails can no longer let a closed bead get the display with
// bops:landing.
func TestReleaseDoneOnABeadClosedByHandReadsItOnce(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	bd.beads["x-1"].Status = "closed"
	shows := 0
	bd.fail = func(args []string) error {
		if args[0] == "show" {
			if shows++; shows > 1 {
				return errors.New("database is locked")
			}
		}
		return nil
	}
	before := len(bd.calls)
	out, err := intent.Release(bg, a.env, "x-1", "done")
	closedCleanedUp(t, out, err, bd, a.store, "x-1", "A")
	noLandingAdded(t, bd, before, "x-1")
	claimRefDeleted(t, a, "x-1")
}

// A bead bd does not know, beside a closed one, does not hide the close: bd
// leaves the missing id out.
func TestRenewRefusesAClosedBeadBesideAMissingOne(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	bd.beads["x-1"].Status = "closed"
	sha := liveSHA(t, a, "x-1")
	out, _ := intent.Renew(bg, a.env, []string{"x-1", "x-9"})
	renewed(t, out, map[string]string{"x-1": intent.OutcomeRefused, "x-9": intent.OutcomeRefused})
	if out.Beads[0].Next == "" || liveSHA(t, a, "x-1") != sha {
		t.Errorf("closed bead renewed: %+v", out)
	}
}

// A batch read bd fails as a whole falls back to one read per bead, so the
// closed bead is still refused and the other renewed.
func TestRenewWhoseBatchReadFailsReadsEachBead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	bd.beads["x-1"].Status = "closed"
	bd.fail = func(args []string) error {
		if args[0] == "show" && len(args) > 3 {
			return errors.New("ambiguous id")
		}
		return nil
	}
	out, err := intent.Renew(bg, a.env, []string{"x-1", "x-2"})
	if err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	renewed(t, out, map[string]string{"x-1": intent.OutcomeRefused, "x-2": intent.OutcomeRenewed})
}

// A ledger read that hangs runs out its own clock, not the command's: the
// beads are renewed with one warning, and no read per bead follows.
func TestRenewWhoseStatusReadHangsStillRenews(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	bd.fail = func(args []string) error {
		if args[0] == "show" {
			return fmt.Errorf("bd show: %w", context.DeadlineExceeded) // as a read that ran out its clock
		}
		return nil
	}
	bd.calls = nil
	out, err := intent.Renew(bg, a.env, []string{"x-1", "x-2"})
	if err != nil || out.Negative() || !strings.Contains(strings.Join(out.Warnings, "\n"), "ledger status not checked") {
		t.Fatalf("%+v, %v", out, err)
	}
	if n := bd.count("show"); n != 1 {
		t.Errorf("bd show ran %d times; want no read per bead after the clock ran out", n)
	}
}
