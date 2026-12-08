package intent_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// badID fails lock.ValidateID with shell metacharacters and a backslash. It
// reaches a hold only through run state written by hand or corrupted: claim
// paths validate.
const badID = "x-9;$(touch pwned)`id`|cat\\"

// noRawID fails t if any warning holds badID as it is, and requires one that
// contains each of want.
func noRawID(t *testing.T, warnings []string, want ...string) {
	t.Helper()
	for _, w := range warnings {
		if strings.Contains(w, badID) || strings.Contains(w, "touch pwned") {
			t.Errorf("warning prints the id raw: %q", w)
		}
	}
	if !slices.ContainsFunc(warnings, func(w string) bool {
		for _, s := range want {
			if !strings.Contains(w, s) {
				return false
			}
		}
		return true
	}) {
		t.Errorf("warnings = %q, want one with %q", warnings, want)
	}
}

// sync's warning for a given hold whose owed done display fails names the
// hold with the id in lock.ShowID's form, and in place of a retry and
// releaseAdvice's bops release, which would refuse the id, gives
// InvalidIDReason's advice and names the state file the hold is in.
func TestSyncWarningShowsAnInvalidHoldID(t *testing.T) {
	shown := lock.ShowID(badID)
	if shown == badID || !strings.HasPrefix(shown, "invalid-id:") {
		t.Fatalf("ShowID(%q) = %q", badID, shown)
	}
	bd := newBD()
	n := bd.add(badID)
	n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:A"}
	r := lockOffRig(t, "A", bd)
	if err := r.store.Confirm(badID, "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetReleaseOwed(badID, "", ""); err != nil {
		t.Fatal(err)
	}
	bd.fail = func(args []string) error {
		if args[0] == "update" || args[0] == "show" {
			return errors.New("bd: database is locked")
		}
		return nil
	}
	out, err := intent.Sync(bg, r.env, false)
	if err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	noRawID(t, out.Warnings, shown+": ", "no bops sync settles it, as its id "+shown+" is "+intent.InvalidIDReason, "/state.json\", which a lead edits by hand")
	for _, w := range out.Warnings {
		if strings.Contains(w, "bops release invalid-id") || strings.Contains(w, "retries it") {
			t.Errorf("warning advises a release that refuses the id, or a retry that cannot settle it: %q", w)
		}
	}
}

// A valid id prints as itself in the same warning.
func TestSyncWarningShowsAValidHoldIDUnchanged(t *testing.T) {
	r := owedDoneOff(t)
	r.bd.fail = func(args []string) error {
		if args[0] == "update" {
			return errors.New("bd: database is locked")
		}
		return nil
	}
	out, err := intent.Sync(bg, r.env, false)
	if err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool {
		return strings.HasPrefix(w, "x-1: ") && strings.HasSuffix(w, "or bops release x-1 --reason done gives it back")
	}) {
		t.Errorf("warnings = %q", out.Warnings)
	}
}

// land's ledger push checks this clone's pending releases; one whose id
// fails lock.ValidateID cannot have its claim ref read, so the push fails.
// A land replayed then publishes the ledger again and warns with that
// failure, which names the id in lock.ShowID's form only and, as no bops
// command takes such an id, gives InvalidIDReason's advice; the first land's
// error does too.
func TestLandWarningShowsAnInvalidHoldID(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	if err := a.store.Confirm(badID, "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	if err := a.store.SetReleasePending(badID, true); err != nil {
		t.Fatal(err)
	}
	shown := lock.ShowID(badID)
	want := []string{shown + ": a release on this machine's ledger is not on the remote yet", "so the ledger is not pushed; its id " + shown + " is " + intent.InvalidIDReason}
	opts := intent.LandOpts{Ref: "https://github.com/o/r/pull/1", SHA: "abc1234"}
	out, err := intent.Land(bg, a.env, "x-1", opts)
	if err == nil || out.Outcome != intent.OutcomeLanded {
		t.Fatalf("land: %+v, %v; want landed with the push failed", out, err)
	}
	noRawID(t, []string{err.Error()}, want...)

	again, err := intent.Land(bg, a.env, "x-1", opts)
	if err != nil || !again.Replayed {
		t.Fatalf("land again: %+v, %v; want it replayed", again, err)
	}
	noRawID(t, again.Warnings, append(want, "ledger not published")...)
}

// The ledger-pull-failure warning names the bead its run state recorded in
// lock.ShowID's form: the record is a file anyone can edit.
func TestPullFailureShowsAnInvalidBeadID(t *testing.T) {
	d := intent.DescribePullFailure(&runstate.LedgerPullFailure{Command: "claim", Bead: badID, Detail: "remote hung up"})
	noRawID(t, []string{d}, " for "+lock.ShowID(badID)+" at ")
}

// status's warning and resume_holds next for a claim --resume hold whose id
// fails lock.ValidateID name it in lock.ShowID's form and, as claim --resume
// and release would refuse it, give InvalidIDReason's advice.
func TestStatusResumeHoldShowsAnInvalidID(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	if err := a.store.Confirm(badID, "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	if err := a.store.SetResumeHeld(badID, "B"); err != nil {
		t.Fatal(err)
	}
	st, err := intent.Status(bg, a.env, intent.StatusOpts{})
	if err != nil {
		t.Fatalf("status: %+v, %v", st, err)
	}
	shown := lock.ShowID(badID)
	noRawID(t, st.Warnings, shown+": held by run ", "its id "+shown+" is "+intent.InvalidIDReason)
	if len(st.ResumeHolds) != 1 || strings.Contains(st.ResumeHolds[0].Next, "bops claim --resume") || !strings.Contains(st.ResumeHolds[0].Next, intent.InvalidIDReason) {
		t.Errorf("resume_holds = %+v", st.ResumeHolds)
	}
}
