package intent_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// The transitions of a resume hold: a claim --resume whose put-back failed
// after ledger_conflict, which keeps the bead journalled with resumed=<run>
// (status resume_holds) (bops-3ee4).

// resumeHeld has B resume A's landing x-1 on a stuck ledger with the
// put-back failing, so B keeps the hold as a resume of A. It returns the
// landing ref's value; B's git is the plain one again.
func resumeHeld(t *testing.T) (a, b *rig, bd *fakeBD, landing string) {
	t.Helper()
	a, b, bd, landing = resumeOnAStuckLedger(t)
	b.env.Lock.Git = &pushOf{Git: b.git, sha: landing}
	if out, err := intent.ClaimResume(bg, b.env, "x-1"); lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || !out.Held {
		t.Fatalf("out %+v, err %v", out, err)
	}
	b.env.Lock.Git = b.git
	if e, ok := b.env.Lock.Journal.Entry("x-1"); !ok || e.Resumed != "A" || !e.LedgerPending || e.Given() {
		t.Fatalf("hold = %+v, %t", e, ok)
	}
	return a, b, bd, landing
}

// resumeHoldsOf is status's resume_holds and whether a warning names one.
func resumeHoldsOf(t *testing.T, r *rig) ([]intent.ResumeHold, bool) {
	t.Helper()
	st, err := intent.Status(bg, r.env, intent.StatusOpts{})
	if err != nil {
		t.Fatal(err)
	}
	return st.ResumeHolds, slices.ContainsFunc(st.Warnings, func(w string) bool {
		return strings.Contains(w, "after a claim --resume that failed on ledger_conflict")
	})
}

// claimedBy counts the bops:claimed comments of run on b, and of them those
// that carry resumed=<resumed>.
func claimedBy(b *bead, run, resumed string) (all, marked int) {
	for _, c := range b.Comments {
		if strings.HasPrefix(c, "bops:claimed run="+run+" ") {
			all++
			if strings.Contains(c+" ", " resumed="+resumed+" ") {
				marked++
			}
		}
	}
	return all, marked
}

// release --reason done of a resume hold while the conflict stands gives it
// (release pending), so status no longer lists it; once the conflict is
// resolved, sync finishes the release and drops the entry. The claim display
// the hold owed is never written: the ledger shows B's done release only.
func TestResumeHoldReleasedDoneLeavesResumeHoldsAndIsDroppedOnceFinished(t *testing.T) {
	_, b, bd, landing := resumeHeld(t)
	if holds, warned := resumeHoldsOf(t, b); len(holds) != 1 || !warned {
		t.Fatalf("resume_holds before the release = %+v, warned %t", holds, warned)
	}
	out, err := intent.Release(bg, b.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.LedgerPending {
		t.Fatalf("release: %+v, %v", out, err)
	}
	e, ok := b.store.Entry("x-1")
	if !ok || !e.Given() {
		t.Fatalf("hold after the release = %+v, %t; want it given", e, ok)
	}
	if holds, warned := resumeHoldsOf(t, b); len(holds) != 0 || warned {
		t.Errorf("resume_holds after the release = %+v, warned %t", holds, warned)
	}
	if ref, err := b.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateLanding || ref.Run != "B" || ref.SHA == landing {
		t.Errorf("ref = %+v, %v; want B's landing", ref, err)
	}

	bd.fail = nil // resolved
	c := rigAt(t, b.dir, "B", bd)
	if s, err := intent.Sync(bg, c.env, false); err != nil || len(s.LostClaims) != 0 {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	if e, ok := c.store.Entry("x-1"); ok {
		t.Errorf("hold kept after sync finished the release: %+v", e)
	}
	doneReleased(t, bd.beads["x-1"], "B")
	if all, _ := claimedBy(bd.beads["x-1"], "B", "A"); all != 0 {
		t.Errorf("a claim display was written for the released hold: %q", bd.beads["x-1"].Comments)
	}
	if holds, warned := resumeHoldsOf(t, c); len(holds) != 0 || warned {
		t.Errorf("resume_holds after sync = %+v, warned %t", holds, warned)
	}
}

// A resume_holds row names the worktree that holds the bead, which its next
// step says to run from (bops-k347).
func TestResumeHoldRowCarriesTheHoldingWorktree(t *testing.T) {
	_, b, _, _ := resumeHeld(t)
	holds, _ := resumeHoldsOf(t, b)
	if len(holds) != 1 || holds[0].Worktree == "" || holds[0].Worktree != b.store.Worktree() {
		t.Fatalf("resume_holds = %+v; want worktree %q", holds, b.store.Worktree())
	}
	raw, err := json.Marshal(holds[0])
	if err != nil || !strings.Contains(string(raw), `"worktree":`) {
		t.Errorf("row JSON = %s, %v; want a worktree member", raw, err)
	}
}

// A done release lands the hold: its Resumed run is dropped with it, as no
// display with resumed= is ever written for a landed hold (bops-k347).
func TestResumeHoldLandedClearsResumed(t *testing.T) {
	_, b, _, _ := resumeHeld(t)
	if _, err := intent.Release(bg, b.env, "x-1", "done"); err != nil {
		t.Fatal(err)
	}
	e, ok := b.store.Entry("x-1")
	if !ok || !e.Given() || e.Resumed != "" {
		t.Errorf("hold after the done release = %+v, %t; want it given with no resumed run", e, ok)
	}
}

// A resume hold whose ref another run took meanwhile is lost at sync: it is
// reported under lost_claims, its entry dropped, and the display it owed,
// with resumed=, is never written.
func TestResumeHoldWhoseRefMovedIsLostAtSync(t *testing.T) {
	a, b, bd, _ := resumeHeld(t)
	takeOver(t, a, "x-1")
	bd.fail = nil // resolved
	c := rigAt(t, b.dir, "B", bd)
	s, err := intent.Sync(bg, c.env, false)
	if err != nil || !slices.Equal(s.LostClaims, intent.IDList{"x-1"}) {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	if d := s.LostClaimsDetail; len(d) != 1 || d[0].Holder == nil || d[0].Holder.Run != "A" {
		t.Errorf("lost_claims_detail = %+v", d)
	}
	if e, ok := c.store.Entry("x-1"); ok {
		t.Errorf("the lost resume hold is still journalled: %+v", e)
	}
	if all, _ := claimedBy(bd.beads["x-1"], "B", "A"); all != 0 {
		t.Errorf("sync wrote the lost hold's display: %q", bd.beads["x-1"].Comments)
	}
	if holds, warned := resumeHoldsOf(t, c); len(holds) != 0 || warned {
		t.Errorf("resume_holds after sync = %+v, warned %t", holds, warned)
	}
}

// A resume hold whose claim ref was deleted remotely (reaped, or gc'd) is
// no claim to resume either: sync reports it lost, so status leaves it out.
func TestStatusLeavesOutAResumeHoldWhoseRefWasDeleted(t *testing.T) {
	a, b, bd, _ := resumeHeld(t)
	if res, err := a.env.Lock.Delete(bg, "x-1", liveSHA(t, a, "x-1")); err != nil || res.Outcome != lock.Gone {
		t.Fatalf("delete: %+v, %v", res, err)
	}
	if holds, warned := resumeHoldsOf(t, b); len(holds) != 0 || warned {
		t.Errorf("resume_holds with the ref deleted = %+v, warned %t", holds, warned)
	}
	bd.fail = nil // resolved
	c := rigAt(t, b.dir, "B", bd)
	if s, err := intent.Sync(bg, c.env, false); err != nil || !slices.Equal(s.LostClaims, intent.IDList{"x-1"}) {
		t.Fatalf("sync: %+v, %v", s, err)
	}
}

// With no fresh fetch of the claim refs (here lock.mode none, which reads
// none), a ref missing from them says nothing: the hold stays listed.
func TestStatusKeepsAResumeHoldWhenRefsWereNotFetched(t *testing.T) {
	_, b, _, _ := resumeHeld(t)
	b.env.LockOff = true
	if holds, warned := resumeHoldsOf(t, b); len(holds) != 1 || holds[0].ID != "x-1" || !warned {
		t.Errorf("resume_holds with the refs not fetched = %+v, warned %t; want the hold kept", holds, warned)
	}
}

// With the lock on and the claim-ref fetch failing, the local copy is as of
// the last fetch: a ref missing from it is not known to be gone, so the hold
// stays listed, even after an earlier fetch pruned the deleted ref.
func TestStatusKeepsAResumeHoldWhenTheFetchFailed(t *testing.T) {
	a, b, _, _ := resumeHeld(t)
	if res, err := a.env.Lock.Delete(bg, "x-1", liveSHA(t, a, "x-1")); err != nil || res.Outcome != lock.Gone {
		t.Fatalf("delete: %+v, %v", res, err)
	}
	if holds, _ := resumeHoldsOf(t, b); len(holds) != 0 { // this fetch prunes the local copy
		t.Fatalf("resume_holds after a fetch that pruned the ref = %+v", holds)
	}
	b.env.Lock.Git = fetchFails{b.git}
	if holds, warned := resumeHoldsOf(t, b); len(holds) != 1 || holds[0].ID != "x-1" || !warned {
		t.Errorf("resume_holds with the fetch failed = %+v, warned %t; want the hold kept", holds, warned)
	}
}

// pushLandsButFails pushes every commit, but answers a push of sha with a
// failure, as a push whose answer was lost after the remote took it, and
// then fails every ls-remote, so the push's outcome cannot be read back.
type pushLandsButFails struct {
	lock.Git
	sha  string
	down bool
}

func (p *pushLandsButFails) Run(ctx context.Context, c lock.Cmd) (lock.Output, error) {
	if p.down && c.Args[0] == "ls-remote" {
		return lock.Output{Stderr: "fatal: unable to access remote"}, errors.New("exit status 128")
	}
	out, err := p.Git.Run(ctx, c)
	if err == nil && c.Args[0] == "push" && strings.HasPrefix(c.Args[len(c.Args)-1], p.sha+":") {
		p.down = true
		return lock.Output{Stderr: "fatal: the remote end hung up unexpectedly"}, errors.New("exit status 128")
	}
	return out, err
}

// A put-back whose outcome was unknown but that landed: the hold is kept as
// a resume, but status leaves it out, the ref being landing again. Once the
// conflict is resolved, a repeat claim --resume settles the hold displaced
// and resumes afresh: its entry carries no resumed run and owes no display,
// and the one display it writes is a fresh resume of A's landing.
func TestResumeHoldWhosePutBackLandedIsResumedAfresh(t *testing.T) {
	_, b, bd, landing := resumeOnAStuckLedger(t)
	b.env.Lock.Git = &pushLandsButFails{Git: b.git, sha: landing}
	out, err := intent.ClaimResume(bg, b.env, "x-1")
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || !out.Held || !out.LedgerPending {
		t.Fatalf("out %+v, err %v", out, err)
	}
	b.env.Lock.Git = b.git
	if liveSHA(t, b, "x-1") != landing {
		t.Fatal("the put-back did not land; the case was not driven")
	}
	e, ok := b.env.Lock.Journal.Entry("x-1")
	if !ok || e.Resumed != "A" || !e.LedgerPending || e.SHA == landing {
		t.Fatalf("hold = %+v, %t", e, ok)
	}
	held := e.SHA
	if holds, warned := resumeHoldsOf(t, b); len(holds) != 0 || warned {
		t.Errorf("resume_holds with the put-back landed = %+v, warned %t", holds, warned)
	}

	bd.fail = nil // resolved
	c := rigAt(t, b.dir, "B", bd)
	again, err := intent.ClaimResume(bg, c.env, "x-1")
	if err != nil || again.Outcome != intent.OutcomeClaimed || again.LedgerPending {
		t.Fatalf("claim --resume once resolved: %+v, %v", again, err)
	}
	live := liveSHA(t, c, "x-1")
	if live == landing || live == held {
		t.Errorf("ref = %s; want a fresh resume (landing %s, old hold %s)", live, landing, held)
	}
	if e, ok := c.env.Lock.Journal.Entry("x-1"); !ok || e.SHA != live || e.Resumed != "" || e.LedgerPending || e.Given() {
		t.Errorf("hold after the fresh resume = %+v, %t", e, ok)
	}
	if all, marked := claimedBy(bd.beads["x-1"], "B", "A"); all != 1 || marked != 1 {
		t.Errorf("claim displays = %d (%d with resumed=A); want the fresh resume's one: %q", all, marked, bd.beads["x-1"].Comments)
	}
	if holds, warned := resumeHoldsOf(t, c); len(holds) != 0 || warned {
		t.Errorf("resume_holds after the fresh resume = %+v, warned %t", holds, warned)
	}
}

// A resume hold whose worktree is removed is stranded: status leaves it out
// of resume_holds by design (stranded_holds is where it is reported), though
// the journal keeps it with resumed=A, and no display is written for it.
func TestStrandedResumeHoldIsLeftOutOfResumeHolds(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	landAndFinish(t, a, "x-1")
	landing := liveSHA(t, a, "x-1")
	b := client(t, remote, "B", bd)
	git(t, b.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, b.dir, "worktree", "add", "-q", wt, "-b", "wt")
	s := rigAt(t, wt, "SIB", bd)
	stuckAfter(t, bd, 0)
	s.env.Lock.Git = &pushOf{Git: s.git, sha: landing}
	if out, err := intent.ClaimResume(bg, s.env, "x-1"); lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || !out.Held {
		t.Fatalf("out %+v, err %v", out, err)
	}
	s.env.Lock.Git = s.git
	if holds, warned := resumeHoldsOf(t, s); len(holds) != 1 || holds[0].Run != "SIB" || holds[0].Resumed != "A" || !warned {
		t.Fatalf("resume_holds from the live worktree = %+v, warned %t", holds, warned)
	}
	git(t, b.dir, "worktree", "remove", "--force", wt)

	main := rigAt(t, b.dir, "B", bd)
	if holds, warned := resumeHoldsOf(t, main); len(holds) != 0 || warned {
		t.Errorf("resume_holds with the worktree removed = %+v, warned %t", holds, warned)
	}
	i := slices.IndexFunc(main.store.Holds(), func(h runstate.Hold) bool { return h.ID == "x-1" })
	if i < 0 {
		t.Fatal("the stranded resume hold is not journalled")
	}
	if h := main.store.Holds()[i]; !h.Stranded || h.Run != "SIB" || h.Entry.Resumed != "A" || !h.Entry.LedgerPending {
		t.Errorf("stranded hold = %+v", h)
	}
	if all, _ := claimedBy(bd.beads["x-1"], "SIB", "A"); all != 0 {
		t.Errorf("a display was written for the stranded hold: %q", bd.beads["x-1"].Comments)
	}
}
