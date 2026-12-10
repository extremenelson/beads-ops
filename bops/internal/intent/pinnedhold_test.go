package intent_test

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
	return strandedBeside(t, false)
}

// strandedBeside is strandedBesideLiveRef, with STR's hold a legacy one (no
// sha, as a bops before the lock wrote it) when legacy is set.
func strandedBeside(t *testing.T, legacy bool) (a *rig, stale, live string) {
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
	strHold := runstate.Entry{Phase: runstate.PhaseHeld, SHA: stale}
	if legacy {
		strHold.SHA = ""
	}
	putHold(t, gone, "STR", strHold)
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

// A release from a run that holds nothing, of a removed worktree's legacy
// hold (no sha) beside a live sibling's hold of the same bead, whose claim
// the ledger shows, is lost: the legacy hold only is dropped, the sibling's
// ref and hold are left, and nothing is written over the sibling's claim
// (bops-1005).
func TestReleaseOfALegacyStrandedHoldBesideALiveSiblingKeepsTheSiblings(t *testing.T) {
	a, _, live := strandedBeside(t, true)
	out, err := intent.Release(bg, a.env, "x-1", "blocked")
	if err != nil || out.Outcome != intent.OutcomeLost {
		t.Fatalf("release: %+v, %v", out, err)
	}
	if h := out.Holder; h == nil || h.Run != "LIVE" {
		t.Errorf("holder = %+v; want LIVE", h)
	}
	liveKept(t, a, live)
	if slices.ContainsFunc(a.bd.beads["x-1"].Comments, func(c string) bool { return strings.HasPrefix(c, "bops:released ") }) {
		t.Errorf("comments = %q; want no release written over the sibling's claim", a.bd.beads["x-1"].Comments)
	}
}

// legacyStranded is a clone under lock.mode ref in which run A (the main
// checkout's, actor tester) holds nothing and a removed worktree's run STR,
// whose actor is actor, holds x-1 as a legacy hold (no sha, no ref). The
// bead is in progress; the caller sets its labels, assignee and comments.
func legacyStranded(t *testing.T, actor string) (*rig, *bead) {
	t.Helper()
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	main := client(t, remote, "A", bd)
	git(t, main.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	gone := filepath.Join(t.TempDir(), "b-stranded")
	git(t, main.dir, "worktree", "add", "-q", gone, "-b", "gone")
	t.Setenv("BOPS_RUN", "")
	w, err := runstate.Open(gone, runstate.Write)
	if err != nil {
		t.Fatal(err)
	}
	w.Run().ID, w.Run().Actor, w.Run().Machine = "STR", actor, "box"
	w.Run().Held = runstate.Held{"x-1": {Phase: runstate.PhaseHeld}}
	if err := w.Save(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	git(t, main.dir, "worktree", "remove", "--force", gone)
	n.Status = "in_progress"
	return rigAt(t, main.dir, "A", bd), n
}

// The release of a legacy hold (no ref, so the ledger is its claim) whose
// bead still shows the hold's own run: label beside another run's is lost
// only when that run's newest bops:claimed comment is newer than the hold's:
// an older label is a leftover, and the release goes ahead rather than
// leave the bead in progress with no hold (bops-0xta).
func TestReleaseOfALegacyHoldBesideALeftoverRunLabel(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	old, str := "bops:claimed run=OLD actor=tester machine=box", "bops:claimed run=STR actor=tester machine=box"
	for _, c := range []struct {
		name     string
		comments []string
		times    []time.Time
		unread   bool // the comments cannot be read
		wantLost bool
	}{
		{"older label is a leftover", []string{old, str}, []time.Time{t0, t0.Add(time.Hour)}, false, false},
		{"label with no claim comment beside the hold's is a leftover", []string{str}, []time.Time{t0}, false, false},
		{"newer claim is another's", []string{old, str}, []time.Time{t0.Add(2 * time.Hour), t0.Add(time.Hour)}, false, true},
		{"a claim as new as the hold's may be live", []string{old, str}, []time.Time{t0, t0}, false, true},
		{"no claim comment to compare may be live", nil, nil, false, true},
		{"unreadable comments fail the release", []string{old, str}, []time.Time{t0, t0.Add(time.Hour)}, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, n := legacyStranded(t, "tester")
			n.Assignee, n.Labels = "tester", []string{"run:OLD", "run:STR"}
			n.Comments, n.CommentTimes = c.comments, c.times
			if c.unread {
				a.bd.fail = func(args []string) error {
					if len(args) > 1 && args[0] == "comments" && args[1] == "x-1" {
						return errors.New("comments unreadable")
					}
					return nil
				}
			}
			out, err := intent.Release(bg, a.env, "x-1", "blocked")
			if c.unread {
				// Not judged on a failed read: the release fails, writing
				// nothing, and the hold is kept for a retry.
				if err == nil {
					t.Fatalf("release: %+v; want it failed on the unreadable comments", out)
				}
				if _, ok := openStore(t, a.dir, "A").Entry("x-1"); !ok {
					t.Error("hold dropped; want it kept for a retry")
				}
				if slices.ContainsFunc(n.Comments, func(s string) bool { return strings.HasPrefix(s, "bops:released ") }) || n.Status != "in_progress" {
					t.Errorf("bead = %+v; want nothing written", n)
				}
				return
			}
			if err != nil {
				t.Fatalf("release: %+v, %v", out, err)
			}
			released := slices.ContainsFunc(n.Comments, func(s string) bool { return strings.HasPrefix(s, "bops:released ") })
			if c.wantLost {
				if out.Outcome != intent.OutcomeLost || out.Holder == nil || out.Holder.Run != "OLD" || released {
					t.Errorf("release: %+v (holder %+v), released %v; want lost to OLD, nothing written", out, out.Holder, released)
				}
				return
			}
			if out.Outcome != intent.OutcomeReleased || !released {
				t.Errorf("release: %+v (holder %+v), released %v; want released over the leftover label", out, out.Holder, released)
			}
		})
	}
}

// A removed worktree's legacy hold (no sha, no ref) given back with
// release_pending is a pending release session-start lists as such: it has
// no ref for a record to be checked against, so it is never taken for an
// older bops's unrecorded mark (bops-0xta).
func TestSessionStartListsAGivenLegacyStrandedHoldAsPendingRelease(t *testing.T) {
	a, n := legacyStranded(t, "tester")
	n.Assignee, n.Labels = "tester", []string{"run:STR"}
	if err := openStore(t, a.dir, "A").SetReleasePendingOf("STR", "x-1", true); err != nil {
		t.Fatal(err)
	}
	out, err := intent.SessionStart(bg, rigAt(t, a.dir, "A", a.bd).env)
	if err != nil || strings.Join(out.PendingReleases, ",") != "x-1" || len(out.StrandedHolds) != 0 {
		t.Fatalf("want x-1 under pending_releases only: %+v, %v", out, err)
	}
	if slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "release_pending") }) {
		t.Errorf("warnings = %q; want no unrecorded release named", out.Warnings)
	}
}

// The release of a stranded run's legacy hold whose bead shows no run:
// label, only an assignee, is that run's when the assignee is the stranded
// run's actor, not only the caller's (bops-0xta).
func TestReleaseOfALegacyHoldAssignedToTheStrandedRunsActor(t *testing.T) {
	a, n := legacyStranded(t, "someone-else")
	n.Assignee = "someone-else"
	out, err := intent.Release(bg, a.env, "x-1", "blocked")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release: %+v (holder %+v), %v; want released", out, out.Holder, err)
	}
	if _, ok := openStore(t, a.dir, "A").Entry("x-1"); ok {
		t.Error("hold kept; want the legacy hold released")
	}
}

// A ref delete leased on S neither marks nor drops this run's hold that is
// confirmed at S with a stale write still in flight: that hold is not at S
// (Entry.At), and its write is left for sync to settle, whether the delete
// lands or loses (bops-1005).
func TestADeleteLeasedOnSLeavesAHoldAtSWithAWriteInFlight(t *testing.T) {
	const stale = "0123456789abcdef0123456789abcdef01234567"
	for _, lost := range []bool{false, true} {
		name := "deleted"
		if lost {
			name = "lost"
		}
		t.Run(name, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			mustClaim(t, a, "x-1")
			e, _ := openStore(t, a.dir, "A").Entry("x-1")
			s := e.SHA
			e.Intended = stale
			writeEntry(t, a.dir, "A", "x-1", e)
			want := e
			if lost {
				f := &lock.Lock{Git: lock.Exec{Dir: a.dir}, Journal: newMemJournal(), Run: "F", Actor: "tester"}
				if res, err := f.Replace(bg, "x-1", s, lock.StateHeld); err != nil || res.Outcome != lock.Owned {
					t.Fatalf("takeover: %+v, %v", res, err)
				}
			}
			st := openStore(t, a.dir, "A")
			l := &lock.Lock{Git: lock.Exec{Dir: a.dir}, Journal: st, Run: "D", Actor: "tester"}
			res, err := l.Delete(bg, "x-1", s)
			if err != nil {
				t.Fatalf("delete: %+v, %v", res, err)
			}
			if wantOut := map[bool]lock.Outcome{false: lock.Gone, true: lock.Lost}[lost]; res.Outcome != wantOut {
				t.Errorf("delete = %s; want %s", res.Outcome, wantOut)
			}
			if h, ok := openStore(t, a.dir, "A").Entry("x-1"); !ok || h.DeletePending || h.DeleteRun != "" || h != want {
				t.Errorf("hold = %+v, %v; want it left as %+v, unmarked", h, ok, want)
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

// A released hold whose delete and release are pending with no record (an
// older bops's release, which may have marked another run's fresh claim) is
// finished neither as a delete nor as a release: sync warns, clears each
// flag and leaves the ref, and later syncs leave it too (bops-1005).
func TestSyncLeavesTheRefOfAnUnrecordedReleasedDelete(t *testing.T) {
	a := releasedWithDeletePending(t)
	e, _ := a.store.Entry("x-1")
	sha := e.SHA
	if !e.ReleasePending {
		t.Fatalf("hold = %+v; want release pending too, as a release leaves it", e)
	}
	e.DeleteRun, e.DeleteSHA, e.ReleaseRun, e.ReleaseSHA = "", "", "", ""
	writeEntry(t, a.dir, "A", "x-1", e)
	var warned []string
	for i := range 3 {
		r := rigAt(t, a.dir, "A", a.bd)
		out, err := intent.Sync(bg, r.env, false)
		if err != nil {
			t.Fatalf("sync %d: %+v, %v", i, out, err)
		}
		warned = append(warned, out.Warnings...)
		if got := liveSHA(t, r, "x-1"); got != sha {
			t.Fatalf("sync %d: ref = %q; want it left at %s", i, got, sha)
		}
	}
	for _, flag := range []string{"delete_pending", "release_pending"} {
		if !slices.ContainsFunc(warned, func(w string) bool { return strings.Contains(w, flag) }) {
			t.Errorf("warnings = %q; want the unrecorded %s named", warned, flag)
		}
	}
	if h, ok := openStore(t, a.dir, "A").Entry("x-1"); ok && h.Given() {
		t.Errorf("hold = %+v; want neither flag left", h)
	}
}

// A release whose ledger push failed records the hold's own run and sha with
// release_pending, and sync finishes it: pushes the ledger, then deletes
// the ref and drops the hold (bops-1005).
func TestSyncFinishesAReleaseItsHoldRecorded(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	down := true
	var refAtPush []string
	pushFails(t, bd, a, "x-1", &down, &refAtPush)
	out, err := intent.Release(bg, a.env, "x-1", "blocked")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.RefPending {
		t.Fatalf("release: %+v, %v", out, err)
	}
	e, ok := a.store.Entry("x-1")
	if !ok || !e.ReleasePending || e.DeletePending || !e.ReleaseOwn(a.store.HolderRun("x-1")) {
		t.Fatalf("hold = %+v, %v; want release pending, recorded as the hold's own at its sha", e, ok)
	}
	down = false
	if s, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	if got := liveSHA(t, a, "x-1"); got != "" {
		t.Errorf("ref = %q; want it deleted", got)
	}
	if _, ok := openStore(t, a.dir, "A").Entry("x-1"); ok {
		t.Error("hold kept; want it dropped")
	}
}

// A release pending that no release of this hold recorded, met on a held ref
// whose release display is on this machine's ledger but not pushed, is not
// finished, and that display is not published either: the next ledger push
// shows the hold's claim again first, so the remote ledger never shows
// "released" over a claim whose ref is kept, which may be a live sibling's
// (bops-0xta).
func TestAnUnrecordedReleasePendingIsNotPublished(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	down := true
	var refAtPush []string
	pushFails(t, bd, a, "x-1", &down, &refAtPush)
	if out, err := intent.Release(bg, a.env, "x-1", "blocked"); err != nil || !out.RefPending {
		t.Fatalf("release: %+v, %v", out, err)
	}
	e, _ := openStore(t, a.dir, "A").Entry("x-1")
	run, sha := a.store.HolderRun("x-1"), e.SHA
	if !e.ReleasePending || e.DeletePending || e.LedgerPending {
		t.Fatalf("hold = %+v; want only release pending, its display written locally", e)
	}
	e.ReleaseRun, e.ReleaseSHA = "", "" // as an older bops left it
	writeEntry(t, a.dir, "A", "x-1", e)
	// What each ledger push publishes of the bead.
	type shown struct {
		status string
		run    bool
	}
	var published []shown
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "push" {
			n := bd.beads["x-1"]
			published = append(published, shown{n.Status, slices.Contains(n.Labels, "run:"+run)})
		}
		return nil
	}
	var warned []string
	for i := range 2 {
		r := rigAt(t, a.dir, "A", bd)
		out, err := intent.Sync(bg, r.env, false)
		if err != nil {
			t.Fatalf("sync %d: %+v, %v", i, out, err)
		}
		warned = append(warned, out.Warnings...)
		if got := liveSHA(t, r, "x-1"); got != sha {
			t.Fatalf("sync %d: ref = %q; want it left at %s", i, got, sha)
		}
	}
	if !slices.ContainsFunc(warned, func(w string) bool { return strings.Contains(w, "release_pending") }) {
		t.Errorf("warnings = %q; want the unrecorded release named", warned)
	}
	if len(published) == 0 {
		t.Fatal("no ledger push; want the claim shown again and pushed")
	}
	for i, p := range published {
		if p.status != "in_progress" || !p.run {
			t.Errorf("push %d published %+v; want the hold's claim (in_progress, run:%s), never its release", i, p, run)
		}
	}
	if h, ok := openStore(t, a.dir, "A").Entry("x-1"); !ok || h.Given() || h.LedgerPending {
		t.Errorf("hold = %+v, %v; want a claim, its display shown again", h, ok)
	}
}

// A release pending whose record is missing (an older bops's mark) or stale
// (made at another sha, kept past a later write by a bops that does not know
// the fields) is not this hold's release: sync, a sync that does not push,
// and a command that finishes pending releases first each warn, clear the
// flag and keep the claim and its ref, never deleting it (bops-0xta).
func TestAnUnrecordedOrStaleReleasePendingIsNotFinished(t *testing.T) {
	setup := func(t *testing.T, stale bool) (*rig, string) {
		remote, bd := bareRemote(t), newBD()
		bd.add("x-1")
		a := client(t, remote, "A", bd)
		mustClaim(t, a, "x-1")
		down := true
		var refAtPush []string
		pushFails(t, bd, a, "x-1", &down, &refAtPush)
		if out, err := intent.Release(bg, a.env, "x-1", "blocked"); err != nil || !out.RefPending {
			t.Fatalf("release: %+v, %v", out, err)
		}
		bd.fail = nil
		e, _ := openStore(t, a.dir, "A").Entry("x-1")
		if !e.ReleaseOwn(a.store.HolderRun("x-1")) {
			t.Fatalf("hold = %+v; want the release recorded as the hold's own", e)
		}
		if stale {
			e.ReleaseSHA = "0123456789abcdef0123456789abcdef01234567"
		} else {
			e.ReleaseRun, e.ReleaseSHA = "", ""
		}
		writeEntry(t, a.dir, "A", "x-1", e)
		return rigAt(t, a.dir, "A", bd), e.SHA
	}
	check := func(t *testing.T, a *rig, warnings []string, refreshed bool, sha string) {
		t.Helper()
		got := liveSHA(t, a, "x-1")
		if got == "" || (!refreshed && got != sha) {
			t.Errorf("ref = %q; want the claim kept (at %s unless refreshed)", got, sha)
		}
		if h, ok := openStore(t, a.dir, "A").Entry("x-1"); !ok || h.Given() || h.SHA != got {
			t.Errorf("hold = %+v, %v; want it kept as a claim at the ref", h, ok)
		}
		if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "release_pending") }) {
			t.Errorf("warnings = %q; want the unrecorded release named", warnings)
		}
		if slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "released on this machine's ledger only") }) {
			t.Errorf("warnings = %q; want it not reported as a release owed its push", warnings)
		}
	}
	for _, stale := range []bool{false, true} {
		name := "unrecorded"
		if stale {
			name = "stale"
		}
		t.Run(name+" sync", func(t *testing.T) {
			a, sha := setup(t, stale)
			out, err := intent.Sync(bg, a.env, false)
			if err != nil {
				t.Fatalf("sync: %+v, %v", out, err)
			}
			check(t, a, out.Warnings, false, sha)
		})
		t.Run(name+" sync --no-push", func(t *testing.T) {
			a, sha := setup(t, stale)
			out, err := intent.Sync(bg, a.env, true)
			if err != nil {
				t.Fatalf("sync: %+v, %v", out, err)
			}
			check(t, a, out.Warnings, false, sha)
		})
		t.Run(name+" note", func(t *testing.T) {
			a, sha := setup(t, stale)
			out, err := intent.Note(bg, a.env, "x-1", "progress")
			if err != nil {
				t.Fatalf("note: %+v, %v", out, err)
			}
			check(t, a, out.Warnings, true, sha)
		})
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
	t.Run("stale record note", func(t *testing.T) {
		// A record at another sha, met by a command that finishes pending
		// releases first: not this hold's delete, so not finished.
		a, sha := setup(t)
		e, _ := a.store.Entry("x-1")
		e.DeleteRun, e.DeleteSHA = a.store.HolderRun("x-1"), "0123456789abcdef0123456789abcdef01234567"
		writeEntry(t, a.dir, "A", "x-1", e)
		a = rigAt(t, a.dir, "A", a.bd)
		out, err := intent.Note(bg, a.env, "x-1", "progress")
		if err != nil {
			t.Fatalf("note: %+v, %v", out, err)
		}
		now := liveSHA(t, a, "x-1")
		if now == "" || now == sha {
			t.Errorf("ref = %q; want the claim kept and refreshed", now)
		}
		check(t, a, now, out.Warnings)
	})
}
