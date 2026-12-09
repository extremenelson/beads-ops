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

// sync skips a given hold whose id fails lock.ValidateID, even where its owed
// done display would fail (lock.mode none): it warns once with the id in
// lock.ShowID's form, in place of a retry and releaseAdvice's bops release,
// which would refuse the id, with InvalidIDReason and the state file the hold
// stays in.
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
	noRawID(t, out.Warnings, shown+": "+intent.InvalidIDReason, "/state.json\" is skipped by bops sync and the ledger push")
	if n := named(t, out.Warnings); n != 1 {
		t.Errorf("the id is named %d times in %q, want once", n, out.Warnings)
	}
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
