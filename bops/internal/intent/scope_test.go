package intent_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// sibling claims id from a second worktree of a's clone, as a /bead-loop
// orchestrator's run does, and returns that run's rig and its worktree.
func sibling(t *testing.T, a *rig, id string) (*rig, string) {
	t.Helper()
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	s := rigAt(t, wt, "SIB", a.bd)
	mustClaim(t, s, id)
	return s, wt
}

// session-start runs on every session start in any checkout, so it writes
// nothing for a hold another run owns: no display repair, no heartbeat, even
// over a status a person set (bops-yr2). A stranded one is only listed.
func TestSessionStartLeavesAnotherRunsHoldAlone(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	a := client(t, remote, "A", bd)
	_, wt := sibling(t, a, "x-1")
	n.Status, n.Assignee = "deferred", "" // a person parked it; the display drifted

	main := rigAt(t, a.dir, "A", bd)
	bd.calls = nil
	out, err := intent.SessionStart(bg, main.env)
	if err != nil || len(out.LostClaims) != 0 || len(out.StrandedHolds) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.wrote("x-1") || bd.count("heartbeat") != 0 {
		t.Errorf("session-start touched another run's hold: %v", bd.calls)
	}
	if n.Status != "deferred" {
		t.Errorf("status = %q, want deferred kept", n.Status)
	}

	git(t, a.dir, "worktree", "remove", "--force", wt)
	main = rigAt(t, a.dir, "A", bd)
	bd.calls = nil
	out, err = intent.SessionStart(bg, main.env)
	if err != nil || strings.Join(out.StrandedHolds, ",") != "x-1" {
		t.Fatalf("a stranded hold is still listed: %+v, %v", out, err)
	}
	if bd.wrote("x-1") || bd.count("heartbeat") != 0 {
		t.Errorf("session-start wrote for a stranded hold: %v", bd.calls)
	}
	if h := main.store.Holds(); len(h) != 1 || h[0].ID != "x-1" {
		t.Errorf("the stranded hold must stay for sync or release to settle: %+v", h)
	}

	// With no refs to read, it is still listed as stranded.
	if err := os.Rename(remote, remote+".away"); err != nil {
		t.Fatal(err)
	}
	main = rigAt(t, a.dir, "A", bd)
	out, err = intent.SessionStart(bg, main.env)
	if err == nil || out == nil || strings.Join(out.StrandedHolds, ",") != "x-1" || len(out.PendingReleases) != 0 {
		t.Fatalf("failed fetch: want x-1 under stranded_holds: %+v, %v", out, err)
	}
	if err := os.Rename(remote+".away", remote); err != nil {
		t.Fatal(err)
	}
}

// sync settles every hold in the clone against its ref, but re-displays and
// heartbeats only its own run's: a heartbeat from here would hide another
// run dying (bops-yr2). A lost claim is still reported, whoever held it.
func TestSyncRepairsOnlyItsOwnRunsDisplay(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	a := client(t, remote, "A", bd)
	sibling(t, a, "x-1")
	n.Assignee = "other"

	main := rigAt(t, a.dir, "A", bd)
	bd.calls = nil
	out, err := intent.Sync(bg, main.env, true)
	if err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.wrote("x-1") || bd.count("heartbeat") != 0 {
		t.Errorf("sync re-displayed or heartbeat another run's live hold: %v", bd.calls)
	}

	git(t, a.dir, "push", "-q", "origin", ":refs/bops/claims/x-1") // someone deleted the claim
	main = rigAt(t, a.dir, "A", bd)
	out, err = intent.Sync(bg, main.env, true)
	if err != nil || !slices.Contains(out.LostClaims, "x-1") {
		t.Fatalf("another run's lost claim is still reported: %+v, %v", out, err)
	}
}

// A person who parks a held bead keeps that status through sync; only who
// holds it is repaired (bops-yr2).
func TestSyncKeepsAParkedStatusOnAHeldBead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")

	for _, parked := range []string{"blocked", "deferred"} {
		n.Status, n.Assignee = parked, "other"
		bd.calls = nil
		if _, err := intent.Sync(bg, a.env, true); err != nil {
			t.Fatal(err)
		}
		if n.Status != parked || n.Assignee != "tester" || !slices.Contains(n.Labels, "run:A") {
			t.Errorf("%s: ledger = %+v, want %s kept and the holder repaired", parked, n, parked)
		}
		if bd.count("update x-1 --assignee tester") != 1 || bd.count("update x-1 --assignee tester --status") != 0 {
			t.Errorf("%s: calls = %v, want one assignee-only update", parked, bd.calls)
		}
	}
}

// A /bead-loop orchestrator that sets BOPS_RUN claims in a named run of the
// main checkout, so a session started there is not that run: it neither
// re-displays nor heartbeats the orchestrator's holds, and does not list
// them as its own or as stranded (bops-4ez). A person's hand claim, note,
// sync and release there still work, and only the orchestrator's run can
// give its bead back.
func TestNamedRunKeepsTheMainCheckoutsSessionsOff(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	bd.add("y-1")
	a := client(t, remote, "A", bd)

	t.Setenv("BOPS_RUN", "bead-loop")
	loop := rigAt(t, a.dir, "LOOP", bd)
	mustClaim(t, loop, "x-1")
	sha := liveSHA(t, loop, "x-1")
	n.Status, n.Assignee = "deferred", "" // a person parked it; the display drifted

	t.Setenv("BOPS_RUN", "")
	main := rigAt(t, a.dir, "A", bd)
	bd.calls = nil
	out, err := intent.SessionStart(bg, main.env)
	if err != nil || len(out.Mine) != 0 || len(out.StrandedHolds) != 0 || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.wrote("x-1") || bd.count("heartbeat") != 0 || liveSHA(t, main, "x-1") != sha {
		t.Errorf("session-start touched the orchestrator's hold: %v", bd.calls)
	}
	if n.Status != "deferred" || n.Assignee != "" {
		t.Errorf("ledger = %+v, want it as the person left it", n)
	}

	mustClaim(t, main, "y-1")
	if o, err := intent.Note(bg, main.env, "y-1", "hand work\n\nNEXT: finish"); err != nil || o.Outcome != intent.OutcomeNoted {
		t.Fatalf("note: %+v, %v", o, err)
	}
	if _, err := intent.Sync(bg, main.env, true); err != nil {
		t.Fatal(err)
	}
	if o, err := intent.Release(bg, main.env, "x-1", "abandoned"); err != nil || o.Outcome != intent.OutcomeRefused {
		t.Fatalf("the checkout's run released the orchestrator's bead: %+v, %v", o, err)
	}
	if o, err := intent.Release(bg, main.env, "y-1", "abandoned"); err != nil || o.Outcome != intent.OutcomeReleased {
		t.Fatalf("release y-1: %+v, %v", o, err)
	}

	t.Setenv("BOPS_RUN", "bead-loop")
	loop = rigAt(t, a.dir, "LOOP", bd)
	if o, err := intent.Release(bg, loop.env, "x-1", "abandoned"); err != nil || o.Outcome != intent.OutcomeReleased {
		t.Fatalf("the orchestrator's run must still release its bead: %+v, %v", o, err)
	}
}

// A removed worktree's hold that was given back and waits only on its ledger
// push or ref delete is a pending release, not a stranded hold: releasing it
// again or claim --force is wrong for it, and only a full bops sync finishes
// it. session-start lists it under pending_releases and leaves it for sync.
func TestSessionStartListsAGivenStrandedHoldAsPendingRelease(t *testing.T) {
	for _, tc := range []struct {
		name string
		give func(s *rig) error
	}{
		{"release pending", func(s *rig) error { return s.store.SetReleasePending("x-1", true) }},
		{"release owed", func(s *rig) error { return s.store.SetReleaseOwed("x-1", "", "") }},
		{"delete pending", func(s *rig) error { return s.store.IntendDelete("x-1") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			s, wt := sibling(t, a, "x-1")
			if err := tc.give(s); err != nil {
				t.Fatal(err)
			}
			git(t, a.dir, "worktree", "remove", "--force", wt)

			main := rigAt(t, a.dir, "A", bd)
			bd.calls = nil
			out, err := intent.SessionStart(bg, main.env)
			if err != nil || len(out.StrandedHolds) != 0 || strings.Join(out.PendingReleases, ",") != "x-1" {
				t.Fatalf("want x-1 under pending_releases only: %+v, %v", out, err)
			}
			if bd.wrote("x-1") || bd.count("heartbeat") != 0 {
				t.Errorf("session-start wrote for another run's pending release: %v", bd.calls)
			}
			if h := main.store.Holds(); len(h) != 1 || h[0].ID != "x-1" {
				t.Errorf("the pending release must stay for sync to finish: %+v", h)
			}

			// A sync that fails still lists it, from this machine's copy.
			if err := os.Rename(remote, remote+".away"); err != nil {
				t.Fatal(err)
			}
			main = rigAt(t, a.dir, "A", bd)
			out, err = intent.SessionStart(bg, main.env)
			if err == nil || out == nil || out.Synced || len(out.StrandedHolds) != 0 || strings.Join(out.PendingReleases, ",") != "x-1" {
				t.Fatalf("failed sync: want x-1 under pending_releases only: %+v, %v", out, err)
			}
			if err := os.Rename(remote+".away", remote); err != nil {
				t.Fatal(err)
			}

			main = rigAt(t, a.dir, "A", bd)
			if out, err := intent.Sync(bg, main.env, false); err != nil || len(out.StrandedHolds) != 0 {
				t.Fatalf("sync: %+v, %v", out, err)
			}
			if h := main.store.Holds(); len(h) != 0 {
				t.Errorf("sync left the pending release: %+v", h)
			}
			main = rigAt(t, a.dir, "A", bd)
			if out, err := intent.SessionStart(bg, main.env); err != nil || len(out.PendingReleases) != 0 || len(out.StrandedHolds) != 0 {
				t.Errorf("after sync: %+v, %v", out, err)
			}
		})
	}
}

// A removed worktree's release --reason done that stopped after its ref went
// landing and before it marked the hold is not given back in the journal, but
// a full sync marks it owed and finishes it. Once the refs are read,
// session-start lists it under pending_releases like any other pending
// release, still writing nothing; a hold whose ref is landing at another sha,
// or whose refs could not be read, stays stranded.
func TestSessionStartListsAnUnmarkedStrandedDoneReleaseAsPendingRelease(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pending bool
		// entry is the journal the release left, given the claim's sha and
		// the landing's; nil leaves the one the landing write recorded.
		entry func(held, landing string) *runstate.Entry
	}{
		{"landing at the hold's sha", true, func(string, string) *runstate.Entry { return nil }},
		{"landing write in flight", true, func(held, landing string) *runstate.Entry {
			return &runstate.Entry{Phase: runstate.PhaseHeld, SHA: held, Intended: landing}
		}},
		{"landing at another sha", false, func(string, string) *runstate.Entry {
			return &runstate.Entry{Phase: runstate.PhaseHeld, SHA: strings.Repeat("0", 40)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			s, wt := sibling(t, a, "x-1")
			markLanded(bd.beads["x-1"])
			before := liveSHA(t, s, "x-1")
			res, err := s.env.Lock.Replace(bg, "x-1", before, lock.StateLanding)
			if err != nil || res.Outcome == lock.Lost {
				t.Fatalf("%+v, %v", res, err)
			}
			if e := tc.entry(before, res.SHA); e != nil {
				writeEntry(t, wt, "SIB", "x-1", *e)
			}
			if e, ok := s.store.Entry("x-1"); !ok || e.Given() {
				t.Fatalf("hold = %+v, %v; want one not marked", e, ok)
			}
			git(t, a.dir, "worktree", "remove", "--force", wt)

			main := rigAt(t, a.dir, "A", bd)
			bd.calls = nil
			out, err := intent.SessionStart(bg, main.env)
			want, other := out.PendingReleases, out.StrandedHolds
			if !tc.pending {
				want, other = out.StrandedHolds, out.PendingReleases
			}
			if err != nil || strings.Join(want, ",") != "x-1" || len(other) != 0 {
				t.Fatalf("pending=%v: %+v, %v", tc.pending, out, err)
			}
			if bd.wrote("x-1") || bd.count("heartbeat") != 0 {
				t.Errorf("session-start wrote for another run's hold: %v", bd.calls)
			}
			if h := main.store.Holds(); len(h) != 1 || h[0].ID != "x-1" || h[0].Entry.Given() {
				t.Errorf("session-start must leave the hold unmarked for sync: %+v", h)
			}

			// With no refs to read, it is listed as stranded, as before.
			if err := os.Rename(remote, remote+".away"); err != nil {
				t.Fatal(err)
			}
			main = rigAt(t, a.dir, "A", bd)
			out, err = intent.SessionStart(bg, main.env)
			if err == nil || out == nil || strings.Join(out.StrandedHolds, ",") != "x-1" || len(out.PendingReleases) != 0 {
				t.Fatalf("failed fetch: want x-1 under stranded_holds: %+v, %v", out, err)
			}
			if err := os.Rename(remote+".away", remote); err != nil {
				t.Fatal(err)
			}
			// So it is with the lock off.
			main = rigAt(t, a.dir, "A", bd)
			main.env.LockOff = true
			out, err = intent.SessionStart(bg, main.env)
			if err != nil || strings.Join(out.StrandedHolds, ",") != "x-1" || len(out.PendingReleases) != 0 {
				t.Fatalf("lock off: want x-1 under stranded_holds: %+v, %v", out, err)
			}
			if !tc.pending {
				// A full sync agrees: the hold stays stranded.
				main = rigAt(t, a.dir, "A", bd)
				if out, err := intent.Sync(bg, main.env, false); err != nil || strings.Join(out.StrandedHolds, ",") != "x-1" || len(out.LostClaims) != 0 {
					t.Fatalf("sync: %+v, %v", out, err)
				}
				if h := main.store.Holds(); len(h) != 1 || h[0].Entry.Given() {
					t.Errorf("sync must keep the stranded hold: %+v", h)
				}
				return
			}

			main = rigAt(t, a.dir, "A", bd)
			if out, err := intent.Sync(bg, main.env, false); err != nil || len(out.StrandedHolds) != 0 || len(out.LostClaims) != 0 {
				t.Fatalf("sync: %+v, %v", out, err)
			}
			if h := main.store.Holds(); len(h) != 0 {
				t.Errorf("sync left the done release: %+v", h)
			}
			doneReleased(t, bd.beads["x-1"], "SIB")
			main = rigAt(t, a.dir, "A", bd)
			if out, err := intent.SessionStart(bg, main.env); err != nil || len(out.PendingReleases) != 0 || len(out.StrandedHolds) != 0 {
				t.Errorf("after sync: %+v, %v", out, err)
			}
		})
	}
}
