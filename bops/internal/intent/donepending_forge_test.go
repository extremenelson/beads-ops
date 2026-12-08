package intent_test

import (
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// A note or land that first finishes a pending release --reason done softens
// only a passing failure to read its claim ref (unreachable, a rate limit
// among them) to a ledger_pending warning. A forge refusal that lasts until a
// person acts (a disabled or archived repository, an IP allow list) keeps
// its code, forge_refused, and fails the command, as a git_auth error does:
// no later sync clears it, so going on would only hide it.

const (
	lastingRefusal = "This repository was archived so it is read-only."
	passingRefusal = "API rate limit exceeded for 203.0.113.7."
)

// doneReleasePending leaves x-1 released done by A with its ledger push
// failed, so its hold is release pending and its landing ref is the remote's.
func doneReleasePending(t *testing.T) *rig {
	t.Helper()
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	donePushFails(t, a, bd)
	return a
}

func releaseStillPending(t *testing.T, a *rig) {
	t.Helper()
	if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending || !e.Given() {
		t.Errorf("journal = %+v, %v; want the release still pending, the hold given away", e, ok)
	}
}

func noLedgerPendingWarning(t *testing.T, warnings []string) {
	t.Helper()
	for _, w := range warnings {
		if strings.HasPrefix(w, "ledger_pending") {
			t.Errorf("warnings %q; want no ledger_pending warning for a lasting refusal", warnings)
		}
	}
}

func TestNoteFinishingADoneReleaseFailsOnALastingForgeRefusal(t *testing.T) {
	a := doneReleasePending(t)
	a.git.forge = lastingRefusal
	out, err := intent.Note(bg, a.env, "x-1", "hi\n\nNEXT: none")
	if lock.CodeOf(err) != lock.CodeForgeRefused || out == nil || out.Outcome != intent.OutcomeError {
		t.Fatalf("%+v, %v; want a forge_refused failure", out, err)
	}
	noLedgerPendingWarning(t, out.Warnings)
	releaseStillPending(t, a)
}

func TestLandFinishingADoneReleaseFailsOnALastingForgeRefusal(t *testing.T) {
	a := doneReleasePending(t)
	a.git.forge = lastingRefusal
	out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: "https://github.com/o/r/pull/1", SHA: "abc1234"})
	if lock.CodeOf(err) != lock.CodeForgeRefused || out == nil || out.Outcome != intent.OutcomeError {
		t.Fatalf("%+v, %v; want a forge_refused failure", out, err)
	}
	noLedgerPendingWarning(t, out.Warnings)
	releaseStillPending(t, a)
}

// A passing refusal (a rate limit, a repository read-only for a while)
// clears by itself, so note and land warn ledger_pending, naming it, and go
// on: the bead is released by this run, which they answer as not held.
func TestFinishingADoneReleaseWarnsOnAPassingForgeRefusal(t *testing.T) {
	for _, reason := range []string{passingRefusal, "The repository is temporarily read-only. Please try again later."} {
		for _, cmd := range []string{"note", "land"} {
			t.Run(cmd+" "+reason, func(t *testing.T) {
				a := doneReleasePending(t)
				a.git.forge = reason
				var warnings []string
				var outcome, why string
				var err error
				if cmd == "note" {
					out, nerr := intent.Note(bg, a.env, "x-1", "hi\n\nNEXT: none")
					err = nerr
					if out != nil {
						warnings, outcome, why = out.Warnings, out.Outcome, out.Reason
					}
				} else {
					out, lerr := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: "https://github.com/o/r/pull/1", SHA: "abc1234"})
					err = lerr
					if out != nil {
						warnings, outcome, why = out.Warnings, out.Outcome, out.Reason
					}
				}
				if err != nil || outcome != intent.OutcomeRefused || !strings.Contains(why, "not held by this run") {
					t.Fatalf("%s, %q, %v; want refused, not held", outcome, why, err)
				}
				ledgerPendingWarned(t, warnings)
				if !strings.Contains(strings.Join(warnings, "\n"), reason) {
					t.Errorf("warnings %q; want the forge's reason named", warnings)
				}
				releaseStillPending(t, a)
			})
		}
	}
}
