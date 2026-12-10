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
		// unrecorded: a release pending on a held ref with no record of a
		// release of the hold (an owed done release goes landing first),
		// which sync does not finish: it warns, clears the flag and leaves
		// the hold a stranded claim (bops-1005).
		unrecorded bool
	}{
		{"release pending", func(s *rig) error { return s.store.SetReleasePending("x-1", true) }, false},
		{"release owed", func(s *rig) error { return s.store.SetReleaseOwed("x-1", "", "") }, true},
		{"delete pending", func(s *rig) error { return s.store.IntendDelete("x-1", heldSHA(s.store, "x-1")) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			s, wt := sibling(t, a, "x-1")
			sha := heldSHA(s.store, "x-1")
			if err := tc.give(s); err != nil {
				t.Fatal(err)
			}
			git(t, a.dir, "worktree", "remove", "--force", wt)

			main := rigAt(t, a.dir, "A", bd)
			bd.calls = nil
			out, err := intent.SessionStart(bg, main.env)
			if tc.unrecorded {
				// Not a release sync finishes: listed as the stranded claim
				// sync keeps it as, and warned of (bops-0xta).
				if err != nil || len(out.PendingReleases) != 0 || strings.Join(out.StrandedHolds, ",") != "x-1" ||
					!slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "release_pending") }) {
					t.Fatalf("want x-1 under stranded_holds only, the unrecorded release warned of: %+v, %v", out, err)
				}
				main = rigAt(t, a.dir, "A", bd)
				out, err := intent.Sync(bg, main.env, false)
				if err != nil || !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "release_pending") }) {
					t.Fatalf("sync: %+v, %v; want the unrecorded release warned of", out, err)
				}
				if h := openStore(t, a.dir, "A").Holds(); len(h) != 1 || h[0].Entry.Given() || !h[0].Stranded {
					t.Errorf("holds = %+v; want the hold kept as a stranded claim", h)
				}
				if got := liveSHA(t, main, "x-1"); got != sha {
					t.Errorf("ref = %q; want it left at the hold's sha %s", got, sha)
				}
				return
			}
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

// displacedBeside sets a clone up with run A's hold of x-1 at old, the ref
// since replaced (fresh) by a claim from outside this clone, and a sibling
// worktree's run SIB holding x-1 at fresh beside A's stale hold.
func displacedBeside(t *testing.T) (a *rig, wt, old, fresh string) {
	t.Helper()
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a = client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	old = liveSHA(t, a, "x-1")
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt = filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	rigAt(t, wt, "SIB", bd)
	return a, wt, old, holdBeside(t, a, wt, old)
}

// holdBeside replaces the ref of x-1 at old from outside this clone and
// gives the sibling run of worktree wt its own hold of the new value,
// beside A's hold. It returns the new value.
func holdBeside(t *testing.T, a *rig, wt, old string) string {
	t.Helper()
	other := &lock.Lock{Git: lock.Exec{Dir: a.dir}, Journal: newMemJournal(), Run: "F", Actor: "tester"}
	res, err := other.Replace(bg, "x-1", old, lock.StateHeld)
	if err != nil || res.Outcome != lock.Owned {
		t.Fatalf("replace: %+v, %v", res, err)
	}
	w, err := runstate.Open(wt, runstate.Write)
	if err != nil {
		t.Fatal(err)
	}
	w.Run().Hold("x-1")
	if err := w.Save(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	s, err := runstate.Open(wt, runstate.Read)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Confirm("x-1", res.SHA); err != nil {
		t.Fatal(err)
	}
	return res.SHA
}

// onlySibling fails unless the clone's one hold of x-1 is SIB's, at fresh.
func onlySibling(t *testing.T, a *rig, fresh string) {
	t.Helper()
	holds := openStore(t, a.dir, "A").Holds()
	if len(holds) != 1 || holds[0].Run != "SIB" || holds[0].Entry.SHA != fresh {
		t.Fatalf("holds = %+v; want only the sibling's hold at %s", holds, fresh)
	}
}

// Every command that finds this run's hold displaced, or loses a leased
// write, drops that hold only: another run of the clone holding the bead at
// the sha that displaced it keeps its hold.
func TestADisplacedHoldIsDroppedBesideASiblingsFreshHold(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, a *rig)
	}{
		{"sync", func(t *testing.T, a *rig) {
			if _, err := intent.Sync(bg, a.env, true); err != nil {
				t.Fatal(err)
			}
		}},
		{"claim of a held bead", func(t *testing.T, a *rig) {
			_, _ = intent.Claim(bg, a.env, "x-1", false)
		}},
		{"release", func(t *testing.T, a *rig) {
			out, err := intent.Release(bg, a.env, "x-1", "blocked")
			if err != nil || out.Outcome != intent.OutcomeLost {
				t.Fatalf("release: %+v, %v", out, err)
			}
		}},
		{"note", func(t *testing.T, a *rig) {
			_, _ = intent.Note(bg, a.env, "x-1", "progress")
		}},
		{"note on a discarded pushing claim", func(t *testing.T, a *rig) {
			// a's own claim of old was still pushing when the ref moved on:
			// settling discards it, and the hold found instead is SIB's.
			w, err := runstate.Open(a.dir, runstate.Write)
			if err != nil {
				t.Fatal(err)
			}
			w.Run().Held["x-1"] = runstate.Entry{Phase: runstate.PhasePushing, Intended: liveSHAOf(t, w, a)}
			if err := w.Save(); err != nil {
				t.Fatal(err)
			}
			w.Close()
			_, _ = intent.Note(bg, a.env, "x-1", "progress")
		}},
		{"note on a release pending", func(t *testing.T, a *rig) {
			if err := a.store.SetReleasePending("x-1", true); err != nil {
				t.Fatal(err)
			}
			_, _ = intent.Note(bg, a.env, "x-1", "progress")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _, fresh := displacedBeside(t)
			tc.run(t, a)
			onlySibling(t, a, fresh)
		})
	}
}

// liveSHAOf is the sha a's hold of x-1 is at in w, the stale value the ref
// has moved on from.
func liveSHAOf(t *testing.T, w *runstate.Store, a *rig) string {
	t.Helper()
	e, ok := w.Run().Held["x-1"]
	if !ok || e.SHA == "" {
		t.Fatalf("a holds no x-1 at a sha: %+v", w.Run().Held)
	}
	return e.SHA
}

// A release --reason done whose landing write loses its lease to another
// run of the clone, after the hold was checked, drops this run's hold only.
func TestALostLandingKeepsASiblingsFreshHold(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	old := liveSHA(t, a, "x-1")
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	rigAt(t, wt, "SIB", bd)
	if _, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: prRef, SHA: prSHA}); err != nil {
		t.Fatal(err)
	}
	old = liveSHA(t, a, "x-1")
	var fresh string
	a.git.beforePush = func() { fresh = holdBeside(t, a, wt, old) }
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if fresh == "" || err != nil || out.Outcome != intent.OutcomeLost {
		t.Fatalf("release: %+v, %v (fresh %q)", out, err, fresh)
	}
	onlySibling(t, a, fresh)
}

// A refresh (note) whose leased write loses to another run of the clone,
// after this run's hold was checked, drops this run's hold only.
func TestALostRefreshKeepsASiblingsFreshHold(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	old := liveSHA(t, a, "x-1")
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	rigAt(t, wt, "SIB", bd)
	var fresh string
	a.git.beforePush = func() { fresh = holdBeside(t, a, wt, old) }
	out, err := intent.Note(bg, a.env, "x-1", "progress")
	if fresh == "" {
		t.Fatalf("note pushed nothing: %+v, %v", out, err)
	}
	onlySibling(t, a, fresh)
}
