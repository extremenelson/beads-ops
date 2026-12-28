package intent_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// collideGit fails a fetch of the whole claim namespace, one with no negative
// refspec, as git does on a case-insensitive filesystem when two claim refs
// differ only in case, so the test needs no such filesystem (bops-tmon). A
// fetch that leaves a name out, and every other call, reaches the real git.
type collideGit struct {
	lock.Git
	full int  // fetches of the whole namespace refused
	off  bool // the pair is gone: fetch as git does

	// after, once off, is run after each fetch of the whole namespace, to
	// leave the local copy as git does on a case-insensitive filesystem.
	after func()
}

func (g *collideGit) Run(ctx context.Context, c lock.Cmd) (lock.Output, error) {
	whole := c.Args[0] == "fetch" && !slices.ContainsFunc(c.Args, func(a string) bool { return strings.HasPrefix(a, "^") }) &&
		slices.ContainsFunc(c.Args, func(a string) bool { return strings.HasSuffix(a, "refs/bops/claims/*:refs/bops/seen/*") })
	if whole && g.off && g.after != nil {
		_, _ = g.Git.Run(ctx, c) // on a folding filesystem it may well exit 1; the silent exit 0 is the case under test
		g.after()
		return lock.Output{}, nil
	}
	if whole && !g.off {
		g.full++
		return lock.Output{Stderr: " ! [new ref]         refs/bops/claims/bad;ref -> refs/bops/seen/bad;ref  (unable to update local ref)\n" +
			"error: some local refs could not be updated; try running\n 'git remote prune origin' to remove any old, conflicting branches\n"}, errors.New("exit status 1")
	}
	return g.Git.Run(ctx, c)
}

// A remote holding claim refs "Bad;ref" and "bad;ref", the first at a live
// claim's sha, the second at another's, and one valid claim beside them.
// Neither name is a valid bead id. The remote is reftable, as the one the
// bead measured: a files-backend remote on a case-insensitive filesystem
// cannot hold the pair itself. The returned clone is a, wrapped in collideGit
// unless this filesystem really collides.
func collisionWorld(t *testing.T) (a *rig, cg *collideGit, keptSHA, extraSHA string) {
	t.Helper()
	bareRemote(t) // the environment of a scratch repo
	remote := filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", "--ref-format=reftable", remote).CombinedOutput(); err != nil {
		t.Skipf("this git cannot make a reftable remote: %v: %s", err, out)
	}
	bd := newBD()
	bd.add("x-live")
	bd.add("x-other")
	a = client(t, remote, "A", bd)
	c := client(t, remote, "C", bd)
	mustClaim(t, a, "x-live")
	mustClaim(t, c, "x-other")
	keptSHA, extraSHA = liveSHA(t, a, "x-live"), liveSHA(t, c, "x-other")
	git(t, a.dir, "push", "-q", "origin", keptSHA+":refs/bops/claims/Bad;ref")
	git(t, c.dir, "push", "-q", "origin", extraSHA+":refs/bops/claims/bad;ref")
	if !caseInsensitive(t) {
		cg = &collideGit{Git: a.env.Lock.Git}
		a.env.Lock.Git = cg
	}
	return a, cg, keptSHA, extraSHA
}

// caseInsensitive reports whether this filesystem folds letter case, so the
// real git collides without help.
func caseInsensitive(t *testing.T) bool {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(filepath.Join(dir, "A"))
	return err == nil
}

func claimRefsOnRemote(t *testing.T, a *rig) string {
	t.Helper()
	return git(t, a.dir, "ls-remote", "origin", "refs/bops/claims/*")
}

// gc --ref-sha deletes an invalid-name claim ref by its sha although the
// remote holds another claim ref whose name differs from it only in case, which
// the local copy cannot hold: the fetch falls back to the remote's own list
// (ls-remote), and the warning names the collision.
func TestGCRefSHADeletesThroughACaseCollision(t *testing.T) {
	a, cg, keptSHA, extraSHA := collisionWorld(t)
	pre, err := intent.GC(bg, a.env, intent.GCOpts{RefSHAs: []string{extraSHA}, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(pre.Deleted) != 0 {
		t.Errorf("preview deleted: %+v", pre)
	}
	out, err := intent.GC(bg, a.env, intent.GCOpts{RefSHAs: []string{extraSHA}})
	if err != nil || out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	if len(out.Deleted) != 1 || out.Deleted[0].SHA != extraSHA || out.Deleted[0].Why != intent.GCInvalid {
		t.Fatalf("deleted %+v, want the ref at %s", out.Deleted, extraSHA)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool {
		return strings.Contains(w, "differ only in letter case") && strings.Contains(w, "gc --ref-sha")
	}) {
		t.Errorf("no warning names the collision: %v", out.Warnings)
	}
	left := claimRefsOnRemote(t, a)
	if strings.Contains(left, "claims/bad;ref") || !strings.Contains(left, "claims/Bad;ref") {
		t.Errorf("remote refs after the delete:\n%s", left)
	}
	// What the pair left behind is the other half: with no pair left, the
	// plain fetch works again.
	if cg != nil {
		cg.off = true
	}
	again, err := intent.GC(bg, a.env, intent.GCOpts{RefSHAs: []string{keptSHA}})
	if err != nil || len(again.Deleted) != 1 {
		t.Fatalf("second delete: %+v, %v", again, err)
	}
	if left := claimRefsOnRemote(t, a); strings.Contains(strings.ToLower(left), "bad;ref") {
		t.Errorf("remote refs after both deletes:\n%s", left)
	}
}

// Measured on macOS git 2.56.1: only the first fetch of such a pair exits 1;
// later ones exit 0 with one of the pair missing locally. A run after another
// command's fetch must still find the ref by its sha.
func TestGCRefSHAFindsARefAFetchLeftOutSilently(t *testing.T) {
	a, _, _, extraSHA := collisionWorld(t)
	if _, err := intent.Stale(bg, a.env, intent.StaleOpts{AllMachines: true}); err != nil {
		t.Fatal(err)
	}
	if cg, ok := a.env.Lock.Git.(*collideGit); ok {
		cg.off = true // the fetch now exits 0, as git's later ones do, with one name missing
	}
	out, err := intent.GC(bg, a.env, intent.GCOpts{RefSHAs: []string{extraSHA}})
	if err != nil || out.Negative() || len(out.Deleted) != 1 || out.Deleted[0].SHA != extraSHA {
		t.Fatalf("%+v, %v", out, err)
	}
	if left := claimRefsOnRemote(t, a); strings.Contains(left, "claims/bad;ref") {
		t.Errorf("remote refs after the delete:\n%s", left)
	}
}

// The remote's list is what settles which claim refs exist, so a list that
// cannot be read is said, not skipped; the delete is still a leased push on
// the fetched copy's sha (red team: a swallowed Listed error).
func TestGCRefSHAWarnsWhenTheRemoteListCannotBeRead(t *testing.T) {
	a, c, g, _ := gcWorld(t)
	shared, _, _ := gcBadRefs(t, a, c)
	g.git.failReads = 1 // the one ls-remote of the list fails; the delete's own lease does not need it
	out, err := intent.GC(bg, g.env, intent.GCOpts{RefSHAs: []string{shared}})
	if err != nil || out.Negative() || len(out.Deleted) == 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "remote's list of claim refs could not be read") }) {
		t.Errorf("no warning says the remote's list was not read: %v", out.Warnings)
	}
}

// Any fetch failure that is not a case collision still stops gc --ref-sha with
// nothing deleted, as the contract says of a failed ref fetch, and the error
// keeps the fetch's own code (here a locked local ref, ref_contention).
func TestGCRefSHAStopsOnAFetchFailureThatIsNotACollision(t *testing.T) {
	a, c, g, _ := gcWorld(t)
	shared, _, names := gcBadRefs(t, a, c)
	g.git.fetchLock = 1
	out, err := intent.GC(bg, g.env, intent.GCOpts{RefSHAs: []string{shared}})
	if err == nil || lock.CodeOf(err) != lock.CodeContention || !strings.Contains(err.Error(), "nothing was deleted") {
		t.Fatalf("error %v (code %q), out %+v", err, lock.CodeOf(err), out)
	}
	if len(out.Deleted) != 0 {
		t.Errorf("deleted %+v", out.Deleted)
	}
	left := git(t, a.dir, "ls-remote", "origin", "refs/bops/claims/*")
	for _, n := range names {
		if !strings.Contains(left, n) {
			t.Errorf("%q deleted though the fetch failed", n)
		}
	}
}

// A real gc run, which judges every claim from the ledger, still deletes
// nothing when the claim refs cannot all be read, and its error names the
// collision and the way out.
func TestGCRealRunStillRefusesThroughACaseCollision(t *testing.T) {
	a, _, _, _ := collisionWorld(t)
	_, err := intent.GC(bg, a.env, intent.GCOpts{})
	if err == nil || !strings.Contains(err.Error(), "differ only in letter case") || !strings.Contains(err.Error(), "gc --ref-sha") {
		t.Errorf("error %v", err)
	}
	if left := claimRefsOnRemote(t, a); !strings.Contains(left, "claims/x-live") || !strings.Contains(left, "claims/x-other") {
		t.Errorf("a real run deleted valid claim refs:\n%s", left)
	}
}

// stale and status keep working: the refs they can read are as fresh as the
// fetch left them, the warning names the collision, and the extra ref is
// listed with its sha, which gc --ref-sha takes.
func TestStaleReadsThroughACaseCollision(t *testing.T) {
	a, _, _, extraSHA := collisionWorld(t)
	st, err := intent.Stale(bg, a.env, intent.StaleOpts{AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(st.Warnings, func(w string) bool { return strings.Contains(w, "differ only in letter case") }) {
		t.Errorf("no warning names the collision: %v", st.Warnings)
	}
	if !slices.ContainsFunc(st.InvalidIDs, func(x intent.InvalidID) bool { return x.SHA == extraSHA }) {
		t.Errorf("the extra ref is not listed with its sha: %+v", st.InvalidIDs)
	}
}

// A live claim whose ref is the unreadable one of a pair of valid ids that
// differ only in case is not judged from the ledger alone: its ref is held, so
// stale must not list it, though the bead's ledger activity is old (red team).
func TestStaleDoesNotJudgeAClaimWhoseRefCollides(t *testing.T) {
	a, _, keptSHA, _ := collisionWorld(t)
	git(t, a.dir, "push", "-q", "origin", keptSHA+":refs/bops/claims/X-LIVE") // "X-LIVE" sorts first, so x-live is the extra
	// A clone that never held a local copy:
	git(t, a.dir, "update-ref", "-d", "refs/bops/seen/x-live")
	a.bd.beads["x-live"].Updated = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	st, err := intent.Stale(bg, a.env, intent.StaleOpts{AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range st.Stale {
		if s.ID == "x-live" {
			t.Errorf("x-live listed as stale from the ledger though its ref is held: %+v", st.Stale)
		}
	}
	for _, o := range st.Orphans {
		if o.ID == "x-live" {
			t.Errorf("x-live listed as an orphan: %+v", st.Orphans)
		}
	}
}

// status, run first, reads the claims it can and says why not all.
func TestStatusReadsThroughACaseCollision(t *testing.T) {
	a, _, _, _ := collisionWorld(t)
	s, err := intent.Status(bg, a.env, intent.StatusOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(s.Warnings, func(w string) bool { return strings.Contains(w, "differ only in letter case") }) {
		t.Errorf("status: no warning names the collision: %v", s.Warnings)
	}
}

// A fetch of claim refs that differ only in case can exit 0 with one missing
// locally, or stored under the other's name at the other's sha: measured on
// macOS with git 2.98.0 on the first fetch after the twin appears, when this
// clone already had a copy of x-live, and with git 2.56.1 on every fetch after
// the first that failed. stale and status must not judge x-live, claimed just
// now, by its twin's three-hour-old claim or by the ledger alone (bops-b3wx).
func TestStaleAndStatusSeeAClaimASilentFetchMisplaced(t *testing.T) {
	for _, tc := range []struct{ name, leaves string }{
		{"real git", ""}, // only where the filesystem folds case
		{"own copy missing", "X-LIVE"},
		{"twin's sha under its name", "x-live"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.leaves == "" && !caseInsensitive(t) {
				t.Skip("this filesystem keeps both names")
			}
			bareRemote(t) // the environment of a scratch repo
			remote := filepath.Join(t.TempDir(), "remote.git")
			if out, err := exec.Command("git", "init", "-q", "--bare", "--ref-format=reftable", remote).CombinedOutput(); err != nil {
				t.Skipf("this git cannot make a reftable remote: %v: %s", err, out)
			}
			bd := newBD()
			bd.add("x-live")
			bd.add("X-LIVE")
			a, c := client(t, remote, "A", bd), client(t, remote, "C", bd)
			mustClaim(t, a, "x-live")
			if err := a.env.Lock.Fetch(bg); err != nil { // a holds a good copy of x-live
				t.Fatal(err)
			}
			c.env.Lock.Now = func() time.Time { return time.Now().UTC().Add(-3 * time.Hour) }
			mustClaim(t, c, "X-LIVE")
			twin := liveSHA(t, c, "X-LIVE")
			bd.beads["x-live"].Updated = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
			if tc.leaves != "" {
				a.env.Lock.Git = &collideGit{Git: a.env.Lock.Git, off: true, after: func() {
					git(t, a.dir, "update-ref", "-d", "refs/bops/seen/X-LIVE")
					git(t, a.dir, "update-ref", "-d", "refs/bops/seen/x-live")
					git(t, a.dir, "update-ref", "refs/bops/seen/"+tc.leaves, twin)
				}}
			}
			st, err := intent.Stale(bg, a.env, intent.StaleOpts{AllMachines: true})
			if err != nil {
				t.Fatal(err)
			}
			if slices.ContainsFunc(st.Stale, func(s intent.StaleClaim) bool { return s.ID == "x-live" }) ||
				slices.ContainsFunc(st.Orphans, func(o intent.Orphan) bool { return o.ID == "x-live" }) {
				t.Errorf("a live claim is listed: stale %+v, orphans %+v", st.Stale, st.Orphans)
			}
			if !slices.ContainsFunc(st.Warnings, func(w string) bool { return strings.Contains(w, "differ only in letter case") }) {
				t.Errorf("no warning names the collision: %v", st.Warnings)
			}
			if tc.leaves == "" { // stale's fetch has already met the twin: status needs the same first fetch
				git(t, a.dir, "update-ref", "refs/bops/seen/x-live", liveSHA(t, a, "x-live"))
			}
			s, err := intent.Status(bg, a.env, intent.StatusOpts{})
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(s.Claims, func(c intent.StatusClaim) bool { return c.ID == "x-live" })
			if i < 0 {
				t.Fatalf("status does not show x-live: %+v", s.Claims)
			}
			if c := s.Claims[i]; c.State != "live" || c.Source != "ref+ledger" {
				t.Errorf("status shows the live claim as %s from %s: %+v", c.State, c.Source, c)
			}
		})
	}
}

// A remote list that cannot be read is said, and the fetched copy is used.
func TestStaleAndStatusWarnWhenTheRemoteListCannotBeRead(t *testing.T) {
	const want = "remote's list of claim refs could not be read"
	warned := func(ws []string) bool {
		return slices.ContainsFunc(ws, func(w string) bool { return strings.Contains(w, want) })
	}
	bd := newBD()
	bd.add("x-1")
	g := client(t, bareRemote(t), "A", bd)
	mustClaim(t, g, "x-1")
	g.git.failReads = 1
	st, err := intent.Stale(bg, g.env, intent.StaleOpts{AllMachines: true})
	if err != nil || !warned(st.Warnings) {
		t.Errorf("stale: %v, %+v", err, st)
	}
	g.git.failReads = 1
	s, err := intent.Status(bg, g.env, intent.StatusOpts{})
	if err != nil || !warned(s.Warnings) {
		t.Errorf("status: %v, %+v", err, s)
	}
}
