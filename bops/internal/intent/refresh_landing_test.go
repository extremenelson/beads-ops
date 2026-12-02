package intent_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// landingEntry leaves id with a journal entry that points at its live ref,
// a landing ref, as a release --reason done killed between its landing write
// and its journal drop leaves it. It returns the landing sha and a fresh rig,
// as the next bops process would open.
func landingEntry(t *testing.T, a *rig, bd *fakeBD, id string, e runstate.Entry) (string, *rig) {
	t.Helper()
	mustClaim(t, a, id)
	markLanded(bd.beads[id])
	res, err := a.env.Lock.Replace(bg, id, liveSHA(t, a, id), lock.StateLanding)
	if err != nil || res.Outcome == lock.Lost {
		t.Fatalf("%+v, %v", res, err)
	}
	e.Phase, e.SHA = runstate.PhaseHeld, res.SHA
	writeEntry(t, a.dir, "A", id, e)
	return res.SHA, rigAt(t, a.dir, "A", bd)
}

// keptLanding checks the ref is still the landing commit itself: no refresh
// wrote over it, held or otherwise.
func keptLanding(t *testing.T, r *rig, id, landing string) {
	t.Helper()
	ref, err := r.env.Lock.Read(bg, id)
	if err != nil || ref == nil || ref.State != lock.StateLanding || ref.SHA != landing {
		t.Errorf("ref = %+v, %v; want the landing %s kept", ref, err, landing)
	}
}

// A note or renew on a hold whose journal entry points at a landing ref
// leaves the ref landing, each time it runs: the refresh never turns it back
// into a held claim.
func TestNoteAndRenewKeepALandingRefTheJournalPointsAt(t *testing.T) {
	for _, tc := range []struct {
		name  string
		entry runstate.Entry
	}{
		{"plain entry", runstate.Entry{}},
		// A refresh killed in flight whose commit is no longer here to tell.
		{"lost refresh in flight", runstate.Entry{Intended: "0123456789abcdef0123456789abcdef01234567"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			bd.add("x-2")
			a := client(t, remote, "A", bd)
			noted, n := landingEntry(t, a, bd, "x-1", tc.entry)
			renewed, r := landingEntry(t, a, bd, "x-2", tc.entry)
			for i := 0; i < 2; i++ {
				if out, err := intent.Note(bg, n.env, "x-1", "late\n\nNEXT: none"); err != nil || out.Outcome == intent.OutcomeNoted {
					t.Errorf("note %d = %+v, %v; want not noted", i, out, err)
				}
				keptLanding(t, n, "x-1", noted)
				if out, err := intent.Renew(bg, r.env, []string{"x-2"}); err != nil || out.Beads[0].Outcome == intent.OutcomeRenewed {
					t.Errorf("renew %d = %+v, %v; want not renewed", i, out, err)
				}
				keptLanding(t, r, "x-2", renewed)
			}
			doneReleased(t, bd.beads["x-1"], "A")
			doneReleased(t, bd.beads["x-2"], "A")
			if _, ok := n.store.Entry("x-1"); ok {
				t.Error("x-1 hold kept after note")
			}
			if _, ok := r.store.Entry("x-2"); ok {
				t.Error("x-2 hold kept after renew")
			}
		})
	}
}

// sweep on such a hold settles the refresh that never landed and finishes the
// done release, as for any landing hold, rather than leave it pending.
func TestSweepFinishesALandingHoldWithALostRefreshInFlight(t *testing.T) {
	a, bd := landed(t)
	sha := liveSHA(t, a, "x-1")
	writeEntry(t, a.dir, "A", "x-1", runstate.Entry{Phase: runstate.PhaseHeld, SHA: sha, Intended: "2222222222222222222222222222222222222222"})
	r := rigAt(t, a.dir, "A", bd)
	out, err := intent.Sweep(bg, r.env, mergedForge{}, false)
	if err != nil || strings.Join(out.Closed, ",") != "x-1" {
		t.Fatalf("%+v, %v", out, err)
	}
	if b := bd.beads["x-1"]; b.Status != "closed" || b.Assignee != "" ||
		!strings.Contains(strings.Join(b.Comments, "\n"), "bops:released run=A reason=done") {
		t.Errorf("ledger = %+v; want closed with the done release shown", b)
	}
	if ref, err := r.env.Lock.Read(bg, "x-1"); err != nil || ref != nil {
		t.Errorf("ref = %+v, %v; want it deleted", ref, err)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept after sweep")
	}
}

// The same lost refresh over a plain held claim is settled and the claim
// refreshed as before: note notes and renew renews.
func TestNoteAndRenewRefreshAHeldClaimWithALostRefreshInFlight(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	sha := liveSHA(t, a, "x-1")
	writeEntry(t, a.dir, "A", "x-1", runstate.Entry{Phase: runstate.PhaseHeld, SHA: sha, Intended: "0123456789abcdef0123456789abcdef01234567"})
	r := rigAt(t, a.dir, "A", bd)
	if out, err := intent.Note(bg, r.env, "x-1", "hi\n\nNEXT: none"); err != nil || out.Outcome != intent.OutcomeNoted {
		t.Fatalf("%+v, %v", out, err)
	}
	if out, err := intent.Renew(bg, r.env, []string{"x-1"}); err != nil || out.Beads[0].Outcome != intent.OutcomeRenewed {
		t.Fatalf("%+v, %v", out, err)
	}
	if ref, err := r.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateHeld || ref.SHA == sha {
		t.Errorf("ref = %+v, %v; want a refreshed held claim", ref, err)
	}
	if e, ok := r.store.Entry("x-1"); !ok || e.Intended != "" {
		t.Errorf("hold = %+v, %v; want it held with nothing in flight", e, ok)
	}
}

// fetchFails fails every git fetch, so a ref's state cannot be read while
// ls-remote still finds it.
type fetchFails struct{ lock.Git }

func (g fetchFails) Run(ctx context.Context, c lock.Cmd) (lock.Output, error) {
	if c.Args[0] == "fetch" {
		return lock.Output{Stderr: "fatal: early EOF"}, errors.New("exit status 128")
	}
	return g.Git.Run(ctx, c)
}

// When the landing check cannot read the ref, the refresh still leaves a
// landing alone: note warns and renew fails, and the ref stays landing.
func TestNoteAndRenewKeepALandingTheyCannotRead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	landing, r := landingEntry(t, a, bd, "x-1", runstate.Entry{Intended: "0123456789abcdef0123456789abcdef01234567"})
	real := r.env.Lock.Git
	r.env.Lock.Git = fetchFails{real}
	out, err := intent.Note(bg, r.env, "x-1", "late\n\nNEXT: none")
	if err != nil || !strings.Contains(strings.Join(out.Warnings, "\n"), "is landing") {
		t.Errorf("note = %+v, %v; want a warning that the ref is landing", out, err)
	}
	if rn, err := intent.Renew(bg, r.env, []string{"x-1"}); err == nil || rn.Beads[0].Outcome == intent.OutcomeRenewed {
		t.Errorf("renew = %+v, %v; want it to fail", rn, err)
	}
	r.env.Lock.Git = real
	keptLanding(t, r, "x-1", landing)
}
