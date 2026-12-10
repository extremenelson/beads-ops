package intent_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// strandedBesideLiveRef is a clone under lock.mode ref in which run A (the
// main checkout's) holds nothing, a removed worktree's run STR holds x-1 at
// stale, its claim since taken over by a live sibling worktree's run LIVE,
// whose hold of x-1 is at live, the ref's value. LIVE's worktree sorts
// before STR's, so a lookup by bead id alone meets LIVE's hold first.
func strandedBesideLiveRef(t *testing.T) (a *rig, stale, live string) {
	t.Helper()
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	main := client(t, remote, "A", bd)
	git(t, main.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	base := t.TempDir()
	liveWT, gone := filepath.Join(base, "a-live"), filepath.Join(base, "b-stranded")
	git(t, main.dir, "worktree", "add", "-q", gone, "-b", "gone")
	git(t, main.dir, "worktree", "add", "-q", liveWT, "-b", "live")
	t.Setenv("BOPS_RUN", "")

	str := &lock.Lock{Git: lock.Exec{Dir: main.dir}, Journal: newMemJournal(), Run: "STR", Actor: "tester", Machine: "box"}
	res, err := str.Acquire(bg, "x-1")
	if err != nil || res.Outcome != lock.Owned {
		t.Fatalf("acquire: %+v, %v", res, err)
	}
	stale = res.SHA
	lv := &lock.Lock{Git: lock.Exec{Dir: main.dir}, Journal: newMemJournal(), Run: "LIVE", Actor: "tester", Machine: "box"}
	if res, err = lv.Replace(bg, "x-1", stale, lock.StateHeld); err != nil || res.Outcome != lock.Owned {
		t.Fatalf("takeover: %+v, %v", res, err)
	}
	live = res.SHA
	putHold(t, gone, "STR", runstate.Entry{Phase: runstate.PhaseHeld, SHA: stale})
	putHold(t, liveWT, "LIVE", runstate.Entry{Phase: runstate.PhaseHeld, SHA: live})
	git(t, main.dir, "worktree", "remove", "--force", gone)
	n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:LIVE"}
	markLanded(n)
	return rigAt(t, main.dir, "A", bd), stale, live
}

// liveKept fails unless LIVE's hold of x-1 is still at live, not given away,
// the ref is still live, and STR's hold is gone.
func liveKept(t *testing.T, a *rig, live string) {
	t.Helper()
	if got := liveSHA(t, a, "x-1"); got != live {
		t.Errorf("ref = %q; want the live sibling's claim %s kept", got, live)
	}
	holds := map[string]runstate.Entry{}
	for _, h := range openStore(t, a.dir, "A").Holds() {
		if h.ID == "x-1" {
			holds[h.Run] = h.Entry
		}
	}
	if e, ok := holds["LIVE"]; !ok || e.SHA != live || e.Given() || e.Intended != "" {
		t.Errorf("holds = %+v; want LIVE's hold at %s kept as it was", holds, live)
	}
	if _, ok := holds["STR"]; ok {
		t.Errorf("holds = %+v; want the stranded hold dropped", holds)
	}
}

// A release from a run that holds nothing, of a stranded worktree's hold
// whose claim a live sibling has since taken over, settles the stranded hold
// it releases, not the sibling's: it is lost, and the sibling's ref and hold
// are left as they were, whichever reason it gives (bops-1005).
func TestReleaseOfAStrandedHoldBesideALiveSiblingKeepsTheSiblings(t *testing.T) {
	for _, reason := range []string{"blocked", "done"} {
		t.Run(reason, func(t *testing.T) {
			a, _, live := strandedBesideLiveRef(t)
			out, err := intent.Release(bg, a.env, "x-1", reason)
			if err != nil || out.Outcome != intent.OutcomeLost {
				t.Fatalf("release: %+v, %v", out, err)
			}
			if h := out.Holder; h == nil || h.Run != "LIVE" {
				t.Errorf("holder = %+v; want LIVE", h)
			}
			liveKept(t, a, live)
			if slices.ContainsFunc(a.bd.beads["x-1"].Comments, func(c string) bool { return strings.HasPrefix(c, "bops:released ") }) {
				t.Errorf("comments = %q; want no release written", a.bd.beads["x-1"].Comments)
			}
		})
	}
}

// releasedWithDeletePending claims x-1 as A and releases it with the ref
// delete failing, so the hold is left delete pending for sync.
func releasedWithDeletePending(t *testing.T) *rig {
	t.Helper()
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	a.git.beforePush = func() { a.git.offline = true }
	out, err := intent.Release(bg, a.env, "x-1", "blocked")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.RefPending {
		t.Fatalf("release: %+v, %v", out, err)
	}
	a.git.offline = false
	return rigAt(t, a.dir, "A", bd)
}

// A release whose ref delete failed records which run's hold asked for it,
// and sync finishes that delete.
func TestSyncFinishesADeleteItsHoldsReleaseRecorded(t *testing.T) {
	a := releasedWithDeletePending(t)
	e, ok := a.store.Entry("x-1")
	if !ok || !e.DeletePending || e.DeleteRun != "A" || e.DeleteSHA != e.SHA {
		t.Fatalf("hold = %+v, %v; want delete pending, recorded as A's at its sha", e, ok)
	}
	if out, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatalf("sync: %+v, %v", out, err)
	}
	if got := liveSHA(t, a, "x-1"); got != "" {
		t.Errorf("ref = %q; want it deleted", got)
	}
	if _, ok := openStore(t, a.dir, "A").Entry("x-1"); ok {
		t.Error("hold kept; want it dropped")
	}
}

// A hold whose release's delete is pending, with a write in flight, whose
// ref is gone by the time sync runs, is dropped: the delete is done, and
// the write cannot land on a ref no longer there to lease on (bops-1005).
func TestSyncDropsADeletePendingHoldWithAWriteInFlightOnceItsRefIsGone(t *testing.T) {
	a := releasedWithDeletePending(t)
	e, _ := a.store.Entry("x-1")
	e.Intended = "0123456789abcdef0123456789abcdef01234567"
	writeEntry(t, a.dir, "A", "x-1", e)
	other := &lock.Lock{Git: lock.Exec{Dir: a.dir}, Journal: newMemJournal(), Run: "F", Actor: "tester"}
	if res, err := other.Delete(bg, "x-1", e.SHA); err != nil || res.Outcome != lock.Gone {
		t.Fatalf("delete: %+v, %v", res, err)
	}
	r := rigAt(t, a.dir, "A", a.bd)
	if out, err := intent.Sync(bg, r.env, false); err != nil {
		t.Fatalf("sync: %+v, %v", out, err)
	}
	if h, ok := openStore(t, a.dir, "A").Entry("x-1"); ok {
		t.Errorf("hold = %+v; want it dropped", h)
	}
}

// A released hold whose delete is pending with no record (an older bops's
// release) is not finished as a delete either: sync warns, clears the flag
// and leaves the ref. Its release_pending is kept, so a later settle
// finishes that release as before.
func TestSyncLeavesTheRefOfAnUnrecordedReleasedDelete(t *testing.T) {
	a := releasedWithDeletePending(t)
	e, _ := a.store.Entry("x-1")
	sha := e.SHA
	e.DeleteRun, e.DeleteSHA = "", ""
	writeEntry(t, a.dir, "A", "x-1", e)
	r := rigAt(t, a.dir, "A", a.bd)
	out, err := intent.Sync(bg, r.env, false)
	if err != nil {
		t.Fatalf("sync: %+v, %v", out, err)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "delete_pending") }) {
		t.Errorf("warnings = %q; want the unrecorded delete named", out.Warnings)
	}
	if got := liveSHA(t, r, "x-1"); got != sha {
		t.Errorf("ref = %q; want it left at %s", got, sha)
	}
	if h, ok := openStore(t, a.dir, "A").Entry("x-1"); !ok || h.DeletePending {
		t.Errorf("hold = %+v, %v; want it kept with delete_pending cleared", h, ok)
	}
}

// A delete pending no release of this hold recorded (one an older bops
// marked, which could be another run's fresh claim) is not finished: sync
// warns, clears the flag and leaves the ref, and so does a command that
// finishes pending releases first. A person releases the bead if it is dead.
func TestAnUnrecordedDeletePendingIsNotFinished(t *testing.T) {
	setup := func(t *testing.T) (*rig, string) {
		// A's live claim, which an older bops marked delete pending with
		// no record (as it marked whichever run's hold it found).
		remote, bd := bareRemote(t), newBD()
		bd.add("x-1")
		a := client(t, remote, "A", bd)
		mustClaim(t, a, "x-1")
		e, _ := openStore(t, a.dir, "A").Entry("x-1")
		e.DeletePending = true
		writeEntry(t, a.dir, "A", "x-1", e)
		return rigAt(t, a.dir, "A", bd), e.SHA
	}
	check := func(t *testing.T, a *rig, sha string, warnings []string) {
		t.Helper()
		if got := liveSHA(t, a, "x-1"); got != sha {
			t.Errorf("ref = %q; want it left at %s", got, sha)
		}
		if e, ok := openStore(t, a.dir, "A").Entry("x-1"); !ok || e.DeletePending || e.SHA != sha {
			t.Errorf("hold = %+v, %v; want it kept with delete_pending cleared", e, ok)
		}
		if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "delete_pending") }) {
			t.Errorf("warnings = %q; want the unrecorded delete named", warnings)
		}
	}
	t.Run("sync", func(t *testing.T) {
		a, sha := setup(t)
		out, err := intent.Sync(bg, a.env, false)
		if err != nil {
			t.Fatalf("sync: %+v, %v", out, err)
		}
		check(t, a, sha, out.Warnings)
		// A later sync keeps the claim: the flag is gone, not deferred.
		if out, err := intent.Sync(bg, rigAt(t, a.dir, "A", a.bd).env, false); err != nil {
			t.Fatalf("second sync: %+v, %v", out, err)
		}
		if got := liveSHA(t, a, "x-1"); got != sha {
			t.Errorf("after a second sync, ref = %q; want it left at %s", got, sha)
		}
	})
	t.Run("stale record", func(t *testing.T) {
		// A record this run made at another sha, which a bops that does not
		// know the fields kept past a later write: not this hold's delete.
		a, sha := setup(t)
		e, _ := a.store.Entry("x-1")
		e.DeleteRun, e.DeleteSHA = a.store.HolderRun("x-1"), "0123456789abcdef0123456789abcdef01234567"
		writeEntry(t, a.dir, "A", "x-1", e)
		a = rigAt(t, a.dir, "A", a.bd)
		out, err := intent.Sync(bg, a.env, false)
		if err != nil {
			t.Fatalf("sync: %+v, %v", out, err)
		}
		check(t, a, sha, out.Warnings)
	})
	t.Run("note", func(t *testing.T) {
		a, sha := setup(t)
		out, err := intent.Note(bg, a.env, "x-1", "progress")
		if err != nil {
			t.Fatalf("note: %+v, %v", out, err)
		}
		// The note refreshes the claim it finds still held: the ref moves on
		// from sha, under this run, and the hold with it.
		now := liveSHA(t, a, "x-1")
		if now == "" || now == sha {
			t.Errorf("ref = %q; want the claim kept and refreshed", now)
		}
		check(t, a, now, out.Warnings)
	})
}
