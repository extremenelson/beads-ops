package intent_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/forge"
	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// lock.mode none: a repository on one machine, with no git remote at all.
// Every git call is recorded, and none may happen.

type noGit struct {
	t     *testing.T
	calls [][]string
	// local allows the local branch listings status makes under lock.mode
	// none, which answer with no branch.
	local bool
}

func (g *noGit) Run(_ context.Context, c lock.Cmd) (lock.Output, error) {
	g.calls = append(g.calls, c.Args)
	if g.local && (c.Args[0] == "for-each-ref" && !strings.Contains(strings.Join(c.Args, " "), "refs/bops") || c.Args[0] == "worktree") {
		return lock.Output{}, nil
	}
	g.t.Errorf("lock.mode none ran git %v", c.Args)
	return lock.Output{Stderr: "fatal: 'origin' does not appear to be a git repository"}, errors.New("exit status 128")
}

type offRig struct {
	env   *intent.Env
	bd    *fakeBD
	store *runstate.Store
}

func lockOffRig(t *testing.T, run string, bd *fakeBD) *offRig {
	t.Helper()
	bareRemote(t) // isolates git config and state; this repository never uses it
	dir := filepath.Join(t.TempDir(), run)
	git(t, filepath.Dir(dir), "init", "-q", dir)
	s := openStore(t, dir, run)
	env := &intent.Env{BD: bd, Run: s.Run(), Store: s, Sleep: func(time.Duration) {}, LockOff: true,
		Lock: &lock.Lock{Git: &noGit{t: t}, Journal: s, Run: run, Actor: "tester"}}
	return &offRig{env: env, bd: bd, store: s}
}

func saysLockOff(t *testing.T, warnings []string) {
	t.Helper()
	if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "lock.mode is none") }) {
		t.Errorf("warnings %v do not say the lock is off", warnings)
	}
}

func TestLockOffClaimUsesTheLedgerAlone(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	r := lockOffRig(t, "A", bd)

	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeClaimed || out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	saysLockOff(t, out.Warnings)
	b := bd.beads["x-1"]
	if b.Assignee != "tester" || b.Status != "in_progress" || !slices.Contains(b.Labels, "run:A") {
		t.Errorf("ledger = %+v", b)
	}
	if !slices.ContainsFunc(b.Comments, func(c string) bool { return strings.HasPrefix(c, "bops:claimed run=A ") }) {
		t.Errorf("comments = %v", b.Comments)
	}
	// The Dolt remote list is read once, only to decide whether there is
	// anywhere to publish (bops-oy9.2); it is never compared with a lock remote.
	if bd.count("update x-1 --claim") != 1 || bd.count("dolt remote") != 1 {
		t.Errorf("calls = %v", bd.calls)
	}
	if e, ok := r.store.Entry("x-1"); !ok || !e.Legacy() {
		t.Errorf("journal = %+v, %v; want a hold with no ref", e, ok)
	}

	again, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || again.Outcome != intent.OutcomeHeld {
		t.Fatalf("repeat claim: %+v, %v", again, err)
	}
}

func TestLockOffClaimRefusesAnAssignedBead(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "other", "in_progress", []string{"run:B"}
	r := lockOffRig(t, "A", bd)

	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeRefused || !out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.wrote("x-1") {
		t.Errorf("calls = %v", bd.calls)
	}
}

func TestLockOffClaimRefusesABlockingLabel(t *testing.T) {
	bd := newBD()
	bd.add("x-1").Labels = []string{"frozen"}
	r := lockOffRig(t, "A", bd)
	r.env.BlockingLabels = []string{"frozen"}
	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "frozen") {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.wrote("x-1") {
		t.Errorf("calls = %v", bd.calls)
	}
}

// Two worktrees of one clone share the ledger, so bd's own compare-and-set on
// --claim decides; the loser is told who won.
func TestLockOffClaimLosesARaceOnTheLedger(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	bd.fail = func(args []string) error {
		if args[0] == "update" && slices.Contains(args, "--claim") {
			n := bd.beads["x-1"]
			n.Assignee, n.Status, n.Labels = "other", "in_progress", []string{"run:B"}
			return errors.New("issue x-1 already claimed by other")
		}
		return nil
	}

	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeLost || out.Holder == nil || out.Holder.Actor != "other" || out.Holder.Run != "B" {
		t.Fatalf("%+v (holder %+v), %v", out, out.Holder, err)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("a lost claim was journaled")
	}
}

func TestLockOffClaimWithNoDoltRemoteStillClaims(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	bd.fail = func(args []string) error {
		if args[0] == "dolt" {
			return errors.New("no remote configured")
		}
		return nil
	}
	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeClaimed || bd.beads["x-1"].Assignee != "tester" {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestLockOffReleaseWritesTheLedgerOnly(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("claim: %+v, %v", out, err)
	}

	out, err := intent.Release(bg, r.env, "x-1", "scope")
	if err != nil || out.Outcome != intent.OutcomeReleased || out.RefPending {
		t.Fatalf("%+v, %v", out, err)
	}
	saysLockOff(t, out.Warnings)
	b := bd.beads["x-1"]
	if b.Assignee != "" || b.Status != "open" || slices.Contains(b.Labels, "run:A") || !slices.Contains(b.Labels, "bops:hold") {
		t.Errorf("ledger = %+v", b)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold not dropped")
	}
}

// A hold journaled under lock.mode ref still has a sha. With the lock off it
// is released from the ledger, never by reading or deleting its ref.
func TestLockOffReleaseIgnoresARefLeftFromModeRef(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:A"}
	r := lockOffRig(t, "A", bd)
	if err := r.store.Confirm("x-1", "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	out, err := intent.Release(bg, r.env, "x-1", "blocked")
	if err != nil || out.Outcome != intent.OutcomeReleased || bd.beads["x-1"].Status != "blocked" {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestLockOffReleaseIsLostWhenTheLedgerShowsAnotherRun(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("claim: %+v, %v", out, err)
	}
	n := bd.beads["x-1"]
	n.Assignee, n.Labels = "other", []string{"run:B"} // taken over with claim --force
	calls := len(bd.calls)

	out, err := intent.Release(bg, r.env, "x-1", "scope")
	if err != nil || out.Outcome != intent.OutcomeLost || out.Holder == nil || out.Holder.Run != "B" {
		t.Fatalf("%+v, %v", out, err)
	}
	for _, c := range bd.calls[calls:] {
		if c[0] == "update" || c[0] == "label" || (c[0] == "comments" && c[1] == "add") {
			t.Errorf("a lost release wrote %v", c)
		}
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("lost hold not dropped")
	}
}

func TestLockOffForceTakesAStaleLedgerClaim(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "other", "in_progress", []string{"run:B"}
	n.Updated = time.Now().Add(-3 * time.Hour)
	r := lockOffRig(t, "A", bd)

	out, err := intent.Claim(bg, r.env, "x-1", true)
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	saysLockOff(t, out.Warnings)
	b := bd.beads["x-1"]
	if b.Assignee != "tester" || !slices.Contains(b.Labels, "run:A") || slices.Contains(b.Labels, "run:B") {
		t.Errorf("ledger = %+v", b)
	}
	if !slices.ContainsFunc(b.Comments, func(c string) bool { return strings.Contains(c, "takeover=B") }) {
		t.Errorf("comments = %v", b.Comments)
	}
	if e, ok := r.store.Entry("x-1"); !ok || !e.Legacy() {
		t.Errorf("journal = %+v, %v", e, ok)
	}
}

// With the lock off the pull comes before the read, so a label another
// machine added is seen and the claim refuses with no ledger write.
func TestLockOffClaimSeesALabelFromThePull(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	bd.remotes = `[{"name":"origin","url":"git+https://example.com/ledger.git"}]`
	bd.onPull = func() { n.Labels = append(n.Labels, "frozen") }
	r := lockOffRig(t, "A", bd)
	r.env.BlockingLabels = []string{"frozen"}
	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "frozen") || bd.wrote("x-1") {
		t.Fatalf("%+v, %v, %v", out, err, bd.calls)
	}
}

func TestLockOffRepeatClaimOfALabelledBeadIsHeld(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("claim: %+v, %v", out, err)
	}
	n.Labels = append(n.Labels, "frozen")
	r.env.BlockingLabels = []string{"frozen"}
	if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeHeld {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestLockOffForceIgnoresBlockingLabels(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "other", "in_progress", []string{"run:B", "frozen"}
	n.Updated = time.Now().Add(-3 * time.Hour)
	r := lockOffRig(t, "A", bd)
	r.env.BlockingLabels = []string{"frozen"}
	if out, err := intent.Claim(bg, r.env, "x-1", true); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestLockOffForceRefusesAFreshLedgerClaim(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "other", "in_progress", []string{"run:B"}
	n.Updated = time.Now().Add(-time.Minute)
	r := lockOffRig(t, "A", bd)

	out, err := intent.Claim(bg, r.env, "x-1", true)
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestLockOffResumeIsRefused(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	n.Status, n.Labels = "in_progress", []string{"bops:landing"}
	r := lockOffRig(t, "A", bd)

	out, err := intent.ClaimResume(bg, r.env, "x-1")
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "lock.mode") {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.wrote("x-1") {
		t.Errorf("calls = %v", bd.calls)
	}
}

func TestLockOffStaleAgesFromTheLedger(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:A"}
	n.Updated = time.Now().Add(-3 * time.Hour)
	r := lockOffRig(t, "A", bd)

	out, err := intent.Stale(bg, r.env, intent.StaleOpts{AllMachines: true})
	if err != nil || len(out.Stale) != 1 || out.Stale[0].Source != "ledger" || len(out.Orphans) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	saysLockOff(t, out.Warnings)
}

func TestLockOffNextReadsNoRefs(t *testing.T) {
	r := lockOffRig(t, "A", newBD())
	out, err := intent.Next(bg, r.env, intent.NextOpts{})
	if err != nil || len(out.Candidates) != 2 {
		t.Fatalf("%+v, %v", out, err)
	}
	saysLockOff(t, out.Warnings)
}

// A hold with a sha from lock.mode ref is not reported lost because no ref
// is read: sync keeps every hold that is not stranded.
func TestLockOffSessionStartKeepsHolds(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:A"}
	r := lockOffRig(t, "A", bd)
	if err := r.store.Confirm("x-1", "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}

	out, err := intent.SessionStart(bg, r.env)
	if err != nil || !out.Synced || len(out.LostClaims) != 0 || !slices.Equal(out.Mine, []string{"x-1"}) {
		t.Fatalf("%+v, %v", out, err)
	}
	saysLockOff(t, out.Warnings)
	if b := bd.beads["x-1"]; b.Assignee != "tester" || b.Status != "in_progress" {
		t.Errorf("ledger = %+v", b)
	}
}

func TestLockOffLandAndSweep(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("claim: %+v, %v", out, err)
	}
	land, err := intent.Land(bg, r.env, "x-1", intent.LandOpts{Ref: refMerged, SHA: sha})
	if err != nil || land.Outcome != intent.OutcomeLanded {
		t.Fatalf("land: %+v, %v", land, err)
	}
	saysLockOff(t, land.Warnings)
	if out, err := intent.Release(bg, r.env, "x-1", "done"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release: %+v, %v", out, err)
	}
	if b := bd.beads["x-1"]; b.Status != "in_progress" || !slices.Contains(b.Labels, "bops:landing") {
		t.Fatalf("ledger after release done = %+v", b)
	}

	sw, err := intent.Sweep(bg, r.env, &fakeForge{merged: map[string]forge.Merged{refMerged: forge.Yes}}, false)
	if err != nil || !slices.Equal(sw.Closed, []string{"x-1"}) {
		t.Fatalf("sweep: %+v, %v", sw, err)
	}
	saysLockOff(t, sw.Warnings)
	if bd.beads["x-1"].Status != "closed" {
		t.Errorf("ledger = %+v", bd.beads["x-1"])
	}
}

func TestLockOffLandIsLostWhenTheLedgerShowsAnotherRun(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("claim: %+v, %v", out, err)
	}
	n := bd.beads["x-1"]
	n.Assignee, n.Labels = "other", []string{"run:B"}

	land, err := intent.Land(bg, r.env, "x-1", intent.LandOpts{Ref: refMerged, SHA: sha})
	if err != nil || land.Outcome != intent.OutcomeLost || land.Holder == nil || land.Holder.Run != "B" {
		t.Fatalf("land: %+v, %v", land, err)
	}
	if n.Metadata != nil {
		t.Errorf("a lost land wrote metadata %s", n.Metadata)
	}
}

// lock.remote names the remote that holds claim refs. With the lock off it is
// never consulted: no git call, no Dolt remote comparison, no no_origin.
func TestLockOffIgnoresANonDefaultLockRemote(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	r.env.Lock.Remote = "upstream" // no such git remote exists
	g := r.env.Lock.Git.(*noGit)

	if out, err := intent.Next(bg, r.env, intent.NextOpts{}); err != nil {
		t.Fatalf("next: %+v, %v", out, err)
	}
	claim, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || claim.Outcome != intent.OutcomeClaimed {
		t.Fatalf("claim: %+v, %v", claim, err)
	}
	saysLockOff(t, claim.Warnings)
	if out, err := intent.SessionStart(bg, r.env); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("session-start: %+v, %v", out, err)
	}
	if out, err := intent.Release(bg, r.env, "x-1", "scope"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release: %+v, %v", out, err)
	}
	// The Dolt remote list is read only to decide whether there is anywhere
	// to publish; it is never compared with a lock remote.
	if len(g.calls) != 0 {
		t.Errorf("git calls = %v; bd calls = %v", g.calls, bd.calls)
	}
}

// doltWithNoRemote makes the fake answer as bd 1.3.4 does with no Dolt remote
// configured: `dolt remote list --json` prints [], `dolt pull` exits 1 with
// "Error 1105: no remote", and `dolt push` prints a note and exits 0.
func doltWithNoRemote(bd *fakeBD) {
	bd.remotes = "[]"
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "pull" {
			return errors.New("bd dolt pull: exit status 1: Error: fetch from origin/main: Error 1105: no remote")
		}
		return nil
	}
}

func saysUnpublished(t *testing.T, what string, warnings []string) {
	t.Helper()
	if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "no Dolt remote: ledger not published") }) {
		t.Errorf("%s: warnings %v do not say the ledger was not published", what, warnings)
	}
}

// A single-machine ledger with no Dolt remote has nothing to publish: every
// command that pulls or pushes skips that step with a warning, not an error.
func TestLockOffWithNoDoltRemotePublishesNothing(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	bd.add("x-2")
	r := lockOffRig(t, "A", bd)
	doltWithNoRemote(bd)
	for _, id := range []string{"x-1", "x-2"} {
		if out, err := intent.Claim(bg, r.env, id, false); err != nil || out.Outcome != intent.OutcomeClaimed {
			t.Fatalf("claim %s: %+v, %v", id, out, err)
		}
	}
	calls := len(bd.calls)

	rel, err := intent.Release(bg, r.env, "x-2", "scope")
	if err != nil || rel.Outcome != intent.OutcomeReleased || rel.LedgerPending {
		t.Fatalf("release: %+v, %v", rel, err)
	}
	saysUnpublished(t, "release", rel.Warnings)

	land, err := intent.Land(bg, r.env, "x-1", intent.LandOpts{Ref: refMerged, SHA: sha})
	if err != nil || land.Outcome != intent.OutcomeLanded {
		t.Fatalf("land: %+v, %v", land, err)
	}
	saysUnpublished(t, "land", land.Warnings)
	if done, err := intent.Release(bg, r.env, "x-1", "done"); err != nil || done.LedgerPending {
		t.Fatalf("release done: %+v, %v", done, err)
	}

	sw, err := intent.Sweep(bg, r.env, &fakeForge{merged: map[string]forge.Merged{refMerged: forge.Yes}}, false)
	if err != nil || !slices.Equal(sw.Closed, []string{"x-1"}) {
		t.Fatalf("sweep: %+v, %v", sw, err)
	}
	saysUnpublished(t, "sweep", sw.Warnings)

	sy, err := intent.Sync(bg, r.env, false)
	if err != nil || sy.Pulled || sy.Pushed {
		t.Fatalf("sync: %+v, %v", sy, err)
	}
	saysUnpublished(t, "sync", sy.Warnings)

	ss, err := intent.SessionStart(bg, r.env)
	if err != nil || !ss.Synced {
		t.Fatalf("session-start: %+v, %v", ss, err)
	}
	saysUnpublished(t, "session-start", ss.Warnings)

	for _, c := range bd.calls[calls:] {
		if c[0] == "dolt" && (c[1] == "pull" || c[1] == "push") {
			t.Errorf("with no Dolt remote, ran bd %v", c)
		}
	}
}

// With a Dolt remote configured, lock.mode none publishes as before, and a
// failed push or pull is the same failure it always was.
func TestLockOffWithADoltRemoteAFailedPublishStillFails(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	bd.add("x-2")
	bd.remotes = `[{"name":"origin","url":"git+https://example.com/ledger.git"}]`
	r := lockOffRig(t, "A", bd)
	for _, id := range []string{"x-1", "x-2"} {
		if out, err := intent.Claim(bg, r.env, id, false); err != nil || out.Outcome != intent.OutcomeClaimed {
			t.Fatalf("claim %s: %+v, %v", id, out, err)
		}
	}
	failing := "push"
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == failing {
			return errors.New("bd dolt " + failing + ": exit status 1: rejected")
		}
		return nil
	}

	if land, err := intent.Land(bg, r.env, "x-1", intent.LandOpts{Ref: refMerged, SHA: sha}); err == nil || !strings.Contains(err.Error(), "push failed") {
		t.Fatalf("land: %+v, %v; want push failed", land, err)
	}
	if done, err := intent.Release(bg, r.env, "x-1", "done"); err != nil || !done.LedgerPending {
		t.Fatalf("release done: %+v, %v; want ledger_pending", done, err)
	}
	if sw, err := intent.Sweep(bg, r.env, &fakeForge{merged: map[string]forge.Merged{refMerged: forge.Yes}}, false); err == nil || !strings.Contains(err.Error(), "push failed") {
		t.Fatalf("sweep: %+v, %v; want push failed", sw, err)
	}
	if rel, err := intent.Release(bg, r.env, "x-2", "scope"); err != nil || !rel.LedgerPending {
		t.Fatalf("release: %+v, %v; want ledger_pending", rel, err)
	}
	if sy, err := intent.Sync(bg, r.env, false); err == nil || sy.Pushed {
		t.Fatalf("sync: %+v, %v; want a push error", sy, err)
	}
	failing = "pull"
	if ss, err := intent.SessionStart(bg, r.env); err == nil || ss.Synced {
		t.Fatalf("session-start: %+v, %v; want a sync error", ss, err)
	}
	if bd.count("dolt push") == 0 {
		t.Errorf("never pushed: %v", bd.calls)
	}
}

func TestLockOffReleaseDoneWithoutALandRecordIsRefused(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("claim: %+v, %v", out, err)
	}
	out, err := intent.Release(bg, r.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Detail, "bops land") {
		t.Fatalf("%+v, %v", out, err)
	}
	if b := bd.beads["x-1"]; b.Status != "in_progress" || b.Assignee == "" || slices.Contains(b.Labels, "bops:landing") {
		t.Fatalf("the claim must be untouched: %+v", b)
	}
}

// claim follows the other commands under lock.mode none with no Dolt remote:
// it skips the pull and push and warns that the ledger was not published,
// instead of passing on bd's "Error 1105: no remote" from the pull
// (bops-oy9.2).
func TestLockOffClaimWithNoDoltRemoteSkipsThePull(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	doltWithNoRemote(bd)
	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("claim: %+v, %v", out, err)
	}
	saysUnpublished(t, "claim", out.Warnings)
	for _, w := range out.Warnings {
		if strings.Contains(w, "ledger not pulled") || strings.Contains(w, "1105") {
			t.Errorf("claim passed on bd's pull error: %q", w)
		}
	}
	for _, c := range bd.calls {
		if c[0] == "dolt" && (c[1] == "pull" || c[1] == "push") {
			t.Errorf("with no Dolt remote, claim ran bd %v", c)
		}
	}
}

// With a Dolt remote, a lock-off claim still pulls, and a failed pull is the
// same warning as before.
func TestLockOffClaimWithADoltRemoteWarnsOnAFailedPull(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	bd.remotes = `[{"name":"origin","url":"git+https://example.com/ledger.git"}]`
	r := lockOffRig(t, "A", bd)
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "pull" {
			return errors.New("bd dolt pull: exit status 1: unreachable")
		}
		return nil
	}
	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("claim: %+v, %v", out, err)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool {
		return strings.Contains(w, "ledger not pulled: bd dolt pull: exit status 1: unreachable")
	}) {
		t.Errorf("warnings = %v, want the failed pull", out.Warnings)
	}
	if slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "no Dolt remote") }) {
		t.Errorf("warnings = %v: a ledger with a remote is published", out.Warnings)
	}
}

// A lock-off claim publishes through pushLedger too, so a push another
// machine's publish rejected is retried after a pull (bops-bze).
func TestLockOffClaimRetriesARejectedPush(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	bd.remotes = `[{"name":"origin","url":"git+https://example.com/ledger.git"}]`
	r := lockOffRig(t, "A", bd)
	rejectPushes(bd, 3)

	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.count("dolt push") != 4 {
		t.Errorf("pushes = %d, want 4", bd.count("dolt push"))
	}
	if slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "ledger not pushed") }) {
		t.Errorf("a push accepted on a retry must not warn: %v", out.Warnings)
	}
}

// owedDoneOff is a hold released --reason done under lock.mode ref whose
// display is still owed (ledger_pending) in a repository now on lock.mode
// none, with the ledger still showing run A's claim.
func owedDoneOff(t *testing.T) *offRig {
	t.Helper()
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:A"}
	r := lockOffRig(t, "A", bd)
	if err := r.store.Confirm("x-1", "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	ownClaim(t, r.store, n, "A")
	if err := r.store.SetReleaseOwed("x-1", "", ""); err != nil {
		t.Fatal(err)
	}
	return r
}

// ownClaim records the claim id of run's hold of x-1 and the bops:claimed
// comment carrying it, as the claim that took the hold wrote it.
func ownClaim(t *testing.T, s *runstate.Store, n *bead, run string) {
	t.Helper()
	nonce, err := s.ClaimNonce("x-1", run)
	if err != nil || nonce == "" {
		t.Fatalf("claim id %q, %v", nonce, err)
	}
	n.Comments = append(n.Comments, "bops:claimed run="+run+" actor=tester machine=box claim="+nonce)
}

// The ledger is the only lock with the lock off: sync writes the owed
// display before it drops the given hold, or the claim would stay shown.
func TestLockOffSyncWritesAnOwedReleaseDisplay(t *testing.T) {
	r := owedDoneOff(t)

	out, err := intent.Sync(bg, r.env, false)
	if err != nil || len(out.LostClaims) != 0 || len(out.StrandedHolds) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	b := r.bd.beads["x-1"]
	if b.Assignee != "" || b.Status != "in_progress" || slices.Contains(b.Labels, "run:A") || !slices.Contains(b.Labels, "bops:landing") {
		t.Errorf("ledger = %+v", b)
	}
	if !slices.ContainsFunc(b.Comments, func(c string) bool { return strings.HasPrefix(c, "bops:released run=A reason=done op=") }) {
		t.Errorf("comments = %v", b.Comments)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold not dropped")
	}
}

// A display write that fails keeps the hold, so the next sync writes it.
func TestLockOffSyncKeepsAnOwedReleaseWhoseDisplayFails(t *testing.T) {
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
		return strings.HasPrefix(w, "x-1: ") && strings.Contains(w, "not on the ledger yet") &&
			strings.HasSuffix(w, "or bops release x-1 --reason done gives it back")
	}) {
		t.Errorf("warnings = %v", out.Warnings)
	}
	if e, ok := r.store.Entry("x-1"); !ok || !e.LedgerPending || !e.ReleasePending {
		t.Fatalf("hold = %+v, %v; want it kept, display owed", e, ok)
	}

	r.bd.fail = nil
	if out, err := intent.Sync(bg, r.env, false); err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	if b := r.bd.beads["x-1"]; slices.Contains(b.Labels, "run:A") || !slices.Contains(b.Labels, "bops:landing") {
		t.Errorf("ledger = %+v", b)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold not dropped")
	}
}

// A given hold of another run whose owed display keeps failing is kept,
// and the warning names the release that gives it back, which refuses a
// live hold of another run: in its worktree, under its BOPS_RUN name if it
// has one (in this worktree too). Once that worktree is removed (a
// stranded hold), any worktree of the clone may run it, and does.
func TestLockOffSyncKeptHoldOfAnotherRunNamesItsRelease(t *testing.T) {
	for _, tc := range []struct {
		name, run, syncAs string
		here              bool
	}{
		{"sibling worktree", "", "", false},
		{"named run in a sibling worktree", "loop", "", false},
		{"named run in this worktree", "loop", "", true},
		{"worktree's own run, from a named sync", "", "orch", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bd := newBD()
			n := bd.add("x-1")
			n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:SIB"}
			markLanded(n)
			r := lockOffRig(t, "A", bd) // its bareRemote isolates the state the stores below share
			dir := filepath.Join(t.TempDir(), "main")
			git(t, filepath.Dir(dir), "init", "-q", dir)
			git(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
			wt := dir
			if !tc.here {
				wt = filepath.Join(t.TempDir(), "wt")
				git(t, dir, "worktree", "add", "-q", wt, "-b", "wt")
			}
			t.Setenv("BOPS_RUN", tc.run)
			sib := openStore(t, wt, "SIB")
			if err := sib.Confirm("x-1", "0123456789abcdef0123456789abcdef01234567"); err != nil {
				t.Fatal(err)
			}
			ownClaim(t, sib, n, "SIB")
			if err := sib.SetReleaseOwed("x-1", "", ""); err != nil {
				t.Fatal(err)
			}
			sib.Close()
			t.Setenv("BOPS_RUN", tc.syncAs)
			s := openStore(t, dir, "A")
			r.env.Store, r.env.Run, r.env.Lock.Journal, r.store = s, s.Run(), s, s
			bd.fail = func(args []string) error {
				if args[0] == "update" {
					return errors.New("bd: database is locked")
				}
				return nil
			}
			warned := func(want string) {
				t.Helper()
				out, err := intent.Sync(bg, r.env, false)
				if err != nil {
					t.Fatalf("%+v, %v", out, err)
				}
				if !slices.ContainsFunc(out.Warnings, func(w string) bool {
					return strings.HasPrefix(w, "x-1: ") && strings.HasSuffix(w, "; the next bops sync retries it, "+want)
				}) {
					t.Errorf("warnings = %q; want one ending %q", out.Warnings, want)
				}
			}
			cmd := "bops release x-1 --reason done"
			if tc.run != "" || tc.syncAs != "" || !tc.here {
				cmd = "BOPS_RUN=" + tc.run + " " + cmd
			}
			if tc.here {
				warned("or " + cmd + " gives it back")
				// The advised release, run here as the named run, finishes it.
				bd.fail = nil
				t.Setenv("BOPS_RUN", tc.run)
				named := openStore(t, dir, "SIB")
				r.env.Store, r.env.Run, r.env.Lock.Journal, r.env.Lock.Run = named, named.Run(), named, "SIB"
				out, err := intent.Release(bg, r.env, "x-1", "done")
				if err != nil || out.Outcome != intent.OutcomeReleased {
					t.Fatalf("release as the named run: %+v, %v", out, err)
				}
				if b := bd.beads["x-1"]; b.Assignee != "" || slices.Contains(b.Labels, "run:SIB") {
					t.Errorf("ledger = %+v; want the claim taken off", b)
				}
				return
			}
			real, err := filepath.EvalSymlinks(wt)
			if err != nil {
				t.Fatal(err)
			}
			warned("or " + cmd + ", run in the worktree \"" + real + "\", gives it back")
			git(t, dir, "worktree", "remove", "--force", wt)
			warned("or bops release x-1 --reason done, run from any worktree of this clone, gives it back")
			bd.fail = nil
			// Run A finishes SIB's release as SIB's, as under the lock: it
			// gives the bead back and answers that the earlier release is done.
			out, err := intent.Release(bg, r.env, "x-1", "done")
			if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Detail, "had not finished") {
				t.Fatalf("release of the stranded hold: %+v, %v", out, err)
			}
			if _, ok := r.store.Entry("x-1"); ok {
				t.Error("hold kept")
			}
			b := bd.beads["x-1"]
			if b.Assignee != "" || slices.Contains(b.Labels, "run:SIB") {
				t.Errorf("ledger = %+v; want the claim taken off", b)
			}
			if !slices.ContainsFunc(b.Comments, func(c string) bool { return strings.HasPrefix(c, "bops:released run=SIB reason=done op=") }) {
				t.Errorf("comments = %q; want the display written as SIB's release", b.Comments)
			}
		})
	}
}

// A sync run under a BOPS_RUN name advises its own kept hold's release
// under that name, so it is not refused from a shell without it.
func TestLockOffSyncKeptHoldOfANamedRunNamesIt(t *testing.T) {
	t.Setenv("BOPS_RUN", "loop")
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
		return strings.HasPrefix(w, "x-1: ") && strings.HasSuffix(w, "or BOPS_RUN=loop bops release x-1 --reason done gives it back")
	}) {
		t.Errorf("warnings = %q", out.Warnings)
	}
}

// noBeadWarning fails the test if sync warned about x-1.
func noBeadWarning(t *testing.T, warnings []string) {
	t.Helper()
	if slices.ContainsFunc(warnings, func(w string) bool { return strings.HasPrefix(w, "x-1: ") }) {
		t.Errorf("warnings = %v", warnings)
	}
}

// A ledger that does not show the hold's claim owes nothing: a display
// already written (on a bead in progress or closed), another run's claim taken with the lock off (or
// beside this one), or a release that was not a done one and kept the
// ledger_pending of its claim. Neither does a hold whose ref delete was
// pending, nor a bead bd says does not exist. The hold is dropped with
// nothing written.
func TestLockOffSyncWritesNoDisplayTheLedgerNoLongerOwes(t *testing.T) {
	for name, set := range map[string]func(r *offRig){
		"closed, another run": func(r *offRig) {
			b := r.bd.beads["x-1"]
			b.Status, b.Labels = "closed", []string{"run:B"}
		},
		"closed, written": func(r *offRig) {
			if err := r.store.SetReleaseOwed("x-1", "A", "op-1"); err != nil {
				t.Fatal(err)
			}
			b := r.bd.beads["x-1"]
			b.Status, b.Assignee, b.Labels = "closed", "", nil
			b.Comments = []string{"bops:released run=A reason=done op=op-1"}
		},
		"written": func(r *offRig) {
			if err := r.store.SetReleaseOwed("x-1", "A", "op-1"); err != nil {
				t.Fatal(err)
			}
			b := r.bd.beads["x-1"]
			b.Assignee, b.Labels = "", []string{"bops:landing"}
			b.Comments = []string{"bops:released run=A reason=done op=op-1"}
		},
		"reopened, another run": func(r *offRig) {
			b := r.bd.beads["x-1"]
			b.Status, b.Labels = "open", []string{"run:B"}
		},
		"another run":        func(r *offRig) { r.bd.beads["x-1"].Labels = []string{"run:B"} },
		"another run beside": func(r *offRig) { r.bd.beads["x-1"].Labels = []string{"run:A", "run:B"} },
		"not a done release": func(r *offRig) {
			b := r.bd.beads["x-1"]
			b.Assignee, b.Status, b.Labels = "", "blocked", nil
		},
		"delete pending": func(r *offRig) {
			if err := r.store.IntendDelete("x-1", heldSHA(r.store, "x-1")); err != nil {
				t.Fatal(err)
			}
		},
		"no such bead": func(r *offRig) {
			r.bd.fail = func(args []string) error {
				if args[0] == "show" {
					return errors.New("bd show x-1: no issues found matching the provided IDs")
				}
				return nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := owedDoneOff(t)
			set(r)
			out, err := intent.Sync(bg, r.env, false)
			if err != nil {
				t.Fatalf("%+v, %v", out, err)
			}
			noBeadWarning(t, out.Warnings)
			if r.bd.wrote("x-1") {
				t.Errorf("wrote the ledger: %v", r.bd.calls)
			}
			if _, ok := r.store.Entry("x-1"); ok {
				t.Error("hold not dropped")
			}
		})
	}
}

// A bead closed by hand that still shows the hold's claim, or a display half
// written (bops:landing, no comment), gets the display without bops:landing
// with the lock off too, as with it on: no assignee, no run label, the
// bops:released comment, and a half-written bops:landing taken off.
func TestLockOffSyncCleansUpAnOwedReleaseOnAClosedBead(t *testing.T) {
	for name, set := range map[string]func(b *bead){
		"claim shown":  func(b *bead) {},
		"half written": func(b *bead) { b.Assignee, b.Labels = "", []string{"bops:landing"} },
	} {
		t.Run(name, func(t *testing.T) {
			r := owedDoneOff(t)
			b := r.bd.beads["x-1"]
			set(b)
			b.Status = "closed"
			before := len(r.bd.calls)
			out, err := intent.Sync(bg, r.env, false)
			if err != nil {
				t.Fatalf("%+v, %v", out, err)
			}
			noBeadWarning(t, out.Warnings)
			noLandingAdded(t, r.bd, before, "x-1")
			closedReleased(t, b, "A")
			if _, ok := r.store.Entry("x-1"); ok {
				t.Error("hold not dropped")
			}
		})
	}
}

// A display on a closed bead whose write fails with the lock off keeps the
// hold, its display still owed, and the next sync writes it once, without
// bops:landing.
func TestLockOffSyncKeepsAnOwedReleaseOnAClosedBeadWhoseWriteFails(t *testing.T) {
	for _, op := range []string{"op-1", ""} { // recorded by the release, or by an older bops without one
		t.Run("op "+op, func(t *testing.T) { lockOffClosedWriteFails(t, op) })
	}
}

func lockOffClosedWriteFails(t *testing.T, op string) {
	r := owedDoneOff(t)
	if err := r.store.SetReleaseOwed("x-1", "A", op); err != nil {
		t.Fatal(err)
	}
	b := r.bd.beads["x-1"]
	b.Status = "closed"
	failing := true
	r.bd.fail = func(args []string) error {
		if failing && args[0] == "comments" && args[1] == "add" {
			return errors.New("bd: database is locked")
		}
		return nil
	}
	before := len(r.bd.calls)
	if out, err := intent.Sync(bg, r.env, false); err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	if e, ok := r.store.Entry("x-1"); !ok || !e.LedgerPending {
		t.Fatalf("hold = %+v, %v; want it kept, display owed", e, ok)
	}
	failing = false
	if out, err := intent.Sync(bg, r.env, false); err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	noLandingAdded(t, r.bd, before, "x-1")
	closedReleased(t, b, "A")
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold not dropped")
	}
}

// A given hold with no display owed (its release display is written, only
// its push or ref delete was left) is dropped as before, with nothing written.
func TestLockOffSyncDropsAGivenHoldThatOwesNoDisplay(t *testing.T) {
	r := owedDoneOff(t)
	if err := r.store.SetLedgerPending("x-1", false); err != nil {
		t.Fatal(err)
	}
	if out, err := intent.Sync(bg, r.env, false); err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	if r.bd.wrote("x-1") {
		t.Errorf("wrote the ledger: %v", r.bd.calls)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold not dropped")
	}
}

// A display only part written (its update landed, its comment did not) is
// still owed: sync writes the comment, the record a repeat of the release
// replays from.
func TestLockOffSyncFinishesAPartWrittenReleaseDisplay(t *testing.T) {
	r := owedDoneOff(t)
	b := r.bd.beads["x-1"]
	b.Assignee, b.Labels = "", []string{"bops:landing"}
	out, err := intent.Sync(bg, r.env, false)
	if err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	noBeadWarning(t, out.Warnings)
	if !slices.ContainsFunc(b.Comments, func(c string) bool { return strings.HasPrefix(c, "bops:released run=A reason=done op=") }) {
		t.Errorf("comments = %v", b.Comments)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold not dropped")
	}
}

// The display is written as the release that marked the hold: the run and
// op it recorded, not the hold's own.
func TestLockOffSyncWritesAnOwedReleaseDisplayAsItsRelease(t *testing.T) {
	r := owedDoneOff(t)
	if err := r.store.SetReleaseOwed("x-1", "R", "op-7"); err != nil {
		t.Fatal(err)
	}
	if out, err := intent.Sync(bg, r.env, false); err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	b := r.bd.beads["x-1"]
	if !slices.Contains(b.Comments, "bops:released run=R reason=done op=op-7") || slices.Contains(b.Labels, "run:A") {
		t.Errorf("ledger = %+v", b)
	}
}

// A show that fails for any other reason keeps the hold, as a failed write does.
func TestLockOffSyncKeepsAnOwedReleaseWhoseShowFails(t *testing.T) {
	r := owedDoneOff(t)
	r.bd.fail = func(args []string) error {
		if args[0] == "show" {
			return errors.New("bd: database is locked")
		}
		return nil
	}
	out, err := intent.Sync(bg, r.env, false)
	if err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool {
		return strings.HasPrefix(w, "x-1: ") && strings.Contains(w, "not on the ledger yet")
	}) {
		t.Errorf("warnings = %v", out.Warnings)
	}
	if e, ok := r.store.Entry("x-1"); !ok || !e.LedgerPending {
		t.Fatalf("hold = %+v, %v; want it kept, display owed", e, ok)
	}
	if r.bd.wrote("x-1") {
		t.Errorf("wrote the ledger: %v", r.bd.calls)
	}
}

// failPull makes bd dolt pull fail with msg on a ledger with a Dolt remote.
func failPull(bd *fakeBD, msg string) {
	bd.remotes = `[{"name":"origin","url":"git+https://example.com/ledger.git"}]`
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "pull" {
			return errors.New(msg)
		}
		return nil
	}
}

// owedDoneWarning reports whether warnings carry the per-hold warning a
// failed lock-off pull gives a hold of x-1 whose done display is owed,
// naming the bead and the release that gives it back.
func owedDoneWarning(warnings []string) bool {
	return slices.ContainsFunc(warnings, func(w string) bool {
		return strings.HasPrefix(w, "x-1: the release --reason done of x-1 by run A ") &&
			strings.Contains(w, "only after a successful pull, so the ledger still shows the claim") &&
			strings.HasSuffix(w, "or bops release x-1 --reason done gives it back")
	})
}

// With the lock off, sync writes an owed done display only after a pull
// that succeeds. One that fails, stuck on a conflict or not, writes
// nothing and keeps the hold, and warns for that hold, naming the bead and
// the release that gives it back, as the ledger, the only lock, still shows
// the claim. The next sync whose pull succeeds writes the display.
func TestLockOffSyncWhosePullFailsWarnsPerOwedRelease(t *testing.T) {
	for _, tc := range []struct{ name, msg string }{
		{"unreachable", "bd dolt pull: exit status 1: unreachable"},
		{"ledger conflict", "Error: merge origin/main: merge conflicts in issues require operator resolution; merge aborted and working set restored"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := owedDoneOff(t)
			live := r.bd.add("x-2")
			live.Assignee, live.Status, live.Labels = "tester", "in_progress", []string{"run:A"}
			if err := r.store.Confirm("x-2", "0123456789abcdef0123456789abcdef01234567"); err != nil {
				t.Fatal(err)
			}
			failPull(r.bd, tc.msg)

			out, err := intent.Sync(bg, r.env, false)
			if err == nil {
				t.Fatalf("%+v: want the failed pull", out)
			}
			if !owedDoneWarning(out.Warnings) {
				t.Errorf("warnings = %v, want x-1 named with its release", out.Warnings)
			}
			if slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.HasPrefix(w, "x-2: ") }) {
				t.Errorf("warnings = %v: a live claim owes no display", out.Warnings)
			}
			if r.bd.wrote("x-1") {
				t.Errorf("wrote the ledger: %v", r.bd.calls)
			}
			if e, ok := r.store.Entry("x-1"); !ok || !e.LedgerPending || !e.ReleasePending {
				t.Fatalf("hold = %+v, %v; want it kept, display owed", e, ok)
			}

			r.bd.fail = nil
			// A new command, so no conflict is carried over from the last one.
			env := &intent.Env{BD: r.bd, Run: r.store.Run(), Store: r.store, Sleep: func(time.Duration) {}, LockOff: true,
				Lock: &lock.Lock{Git: &noGit{t: t}, Journal: r.store, Run: "A", Actor: "tester"}}
			out, err = intent.Sync(bg, env, false)
			if err != nil || owedDoneWarning(out.Warnings) {
				t.Fatalf("%+v, %v", out, err)
			}
			if b := r.bd.beads["x-1"]; slices.Contains(b.Labels, "run:A") || !slices.Contains(b.Labels, "bops:landing") {
				t.Errorf("ledger = %+v", b)
			}
			if _, ok := r.store.Entry("x-1"); ok {
				t.Error("hold not dropped")
			}
		})
	}
}

// Session-start's sync warns for its own owed release on a failed pull too,
// and a live claim, which owes no display, is not warned about.
func TestLockOffSessionStartWhosePullFailsWarnsPerOwedRelease(t *testing.T) {
	r := owedDoneOff(t)
	live := r.bd.add("x-2")
	live.Assignee, live.Status, live.Labels = "tester", "in_progress", []string{"run:A"}
	if err := r.store.Confirm("x-2", "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	failPull(r.bd, "bd dolt pull: exit status 1: unreachable")

	out, err := intent.SessionStart(bg, r.env)
	if err == nil || out.Synced {
		t.Fatalf("%+v, %v: want the failed sync", out, err)
	}
	if !owedDoneWarning(out.Warnings) {
		t.Errorf("warnings = %v, want x-1 named with its release", out.Warnings)
	}
	if slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.HasPrefix(w, "x-2: ") }) {
		t.Errorf("warnings = %v: a live claim owes no display", out.Warnings)
	}
	if r.bd.wrote("x-1") {
		t.Errorf("wrote the ledger: %v", r.bd.calls)
	}
}

// A failed pull warns only for a display this machine's ledger shows owed,
// read locally as a sync that pulled would read it: every case a sync
// finds owing nothing (TestLockOffSyncWritesNoDisplayTheLedgerNoLongerOwes)
// gets no warning, a release that was not a done one included, though its
// journal flags are a done one's; so does a claim shown that the hold did
// not make (unmatched), which must not be marked done; and so does a live
// claim. Nothing is written and no hold dropped: that waits for the pull.
func TestLockOffSyncWhosePullFailsWarnsOnlyForADisplayOwed(t *testing.T) {
	for name, set := range map[string]func(r *offRig){
		"another run": func(r *offRig) { r.bd.beads["x-1"].Labels = []string{"run:B"} },
		"written": func(r *offRig) {
			if err := r.store.SetReleaseOwed("x-1", "A", "op-1"); err != nil {
				t.Fatal(err)
			}
			b := r.bd.beads["x-1"]
			b.Assignee, b.Labels = "", []string{"bops:landing"}
			b.Comments = []string{"bops:released run=A reason=done op=op-1"}
		},
		"not a done release": func(r *offRig) {
			b := r.bd.beads["x-1"]
			b.Assignee, b.Status, b.Labels = "", "blocked", nil
		},
		"delete pending": func(r *offRig) {
			if err := r.store.IntendDelete("x-1", heldSHA(r.store, "x-1")); err != nil {
				t.Fatal(err)
			}
		},
		"unmatched": func(r *offRig) {
			b := r.bd.beads["x-1"]
			b.Comments = append(b.Comments, "bops:claimed run=A actor=tester machine=box2 claim=ffffffffffff")
		},
		"no such bead": func(r *offRig) {},
	} {
		t.Run(name, func(t *testing.T) {
			r := owedDoneOff(t)
			set(r)
			before, _ := r.store.Entry("x-1")
			failPull(r.bd, "bd dolt pull: exit status 1: unreachable")
			if name == "no such bead" {
				r.bd.fail = func(args []string) error {
					switch {
					case args[0] == "dolt" && args[1] == "pull":
						return errors.New("bd dolt pull: exit status 1: unreachable")
					case args[0] == "show":
						return errors.New("bd show x-1: no issues found matching the provided IDs")
					}
					return nil
				}
			}
			for _, cmd := range []string{"sync", "session-start"} {
				var warnings []string
				var err error
				if cmd == "sync" {
					var out *intent.SyncOut
					out, err = intent.Sync(bg, r.env, false)
					warnings = out.Warnings
				} else {
					var out *intent.SessionStartOut
					out, err = intent.SessionStart(bg, r.env)
					warnings = out.Warnings
				}
				if err == nil {
					t.Fatalf("%s: want the failed pull", cmd)
				}
				noBeadWarning(t, warnings)
			}
			if r.bd.wrote("x-1") {
				t.Errorf("wrote the ledger: %v", r.bd.calls)
			}
			if e, ok := r.store.Entry("x-1"); !ok || e != before {
				t.Errorf("hold = %+v, %v; want it kept as it was", e, ok)
			}
		})
	}
}

// A bead whose show fails for another reason after a failed pull is named
// without the release advice: whether its display is owed is not known.
func TestLockOffSyncWhosePullFailsNamesAnUnreadableBeadWithoutAdvice(t *testing.T) {
	r := owedDoneOff(t)
	r.bd.remotes = `[{"name":"origin","url":"git+https://example.com/ledger.git"}]`
	r.bd.fail = func(args []string) error {
		switch {
		case args[0] == "dolt" && args[1] == "pull":
			return errors.New("bd dolt pull: exit status 1: unreachable")
		case args[0] == "show":
			return errors.New("bd: database is locked")
		}
		return nil
	}
	unread := func(warnings []string) bool {
		return slices.ContainsFunc(warnings, func(w string) bool {
			return strings.HasPrefix(w, "x-1: the release of x-1 by run A that lock.mode ref left given away may still owe its ledger display") &&
				strings.Contains(w, "could not be read to tell: bd: database is locked") &&
				!strings.Contains(w, "bops release")
		})
	}
	out, err := intent.Sync(bg, r.env, false)
	if err == nil || !unread(out.Warnings) {
		t.Errorf("sync: %v, %v", out.Warnings, err)
	}
	ss, err := intent.SessionStart(bg, r.env)
	if err == nil || !unread(ss.Warnings) {
		t.Errorf("session-start: %v, %v", ss.Warnings, err)
	}
	if e, ok := r.store.Entry("x-1"); !ok || !e.LedgerPending {
		t.Errorf("hold = %+v, %v; want it kept, display owed", e, ok)
	}
}

// A display only part written (bops:landing on, the claim off, no
// bops:released comment of the release) is owed as one not written, so a
// failed pull warns for it with the release advice.
func TestLockOffSyncWhosePullFailsWarnsForADisplayPartWritten(t *testing.T) {
	r := owedDoneOff(t)
	b := r.bd.beads["x-1"]
	b.Assignee, b.Labels = "", []string{"bops:landing"}
	failPull(r.bd, "bd dolt pull: exit status 1: unreachable")
	out, err := intent.Sync(bg, r.env, false)
	if err == nil || !owedDoneWarning(out.Warnings) {
		t.Errorf("sync: %v, %v; want x-1 named with its release", out.Warnings, err)
	}
	ss, err := intent.SessionStart(bg, r.env)
	if err == nil || !owedDoneWarning(ss.Warnings) {
		t.Errorf("session-start: %v, %v; want x-1 named with its release", ss.Warnings, err)
	}
	if r.bd.wrote("x-1") {
		t.Errorf("wrote the ledger: %v", r.bd.calls)
	}
}

// The reads that tell whether a display is owed stop pullReserve before the
// deadline, as session-start keeps that time to report: with none left, each
// hold is named without the release advice and the ledger is not read.
func TestLockOffSessionStartWhosePullFailsKeepsItsReserve(t *testing.T) {
	r := owedDoneOff(t)
	failPull(r.bd, "bd dolt pull: exit status 1: unreachable")
	r.env.PullReserve = time.Hour
	ctx, cancel := context.WithTimeout(bg, time.Minute)
	defer cancel()
	out, err := intent.SessionStart(ctx, r.env)
	if err == nil {
		t.Fatalf("%+v: want the failed sync", out)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool {
		return strings.HasPrefix(w, "x-1: the release of x-1 by run A that lock.mode ref left given away may still owe its ledger display") &&
			strings.Contains(w, "could not be read to tell") && !strings.Contains(w, "bops release")
	}) {
		t.Errorf("warnings = %v", out.Warnings)
	}
	// Between the pull and session-start's report (its stale read lists the
	// beads in progress first), sync reads nothing.
	pulled := slices.IndexFunc(r.bd.calls, func(c []string) bool { return c[0] == "dolt" && c[1] == "pull" })
	report := slices.IndexFunc(r.bd.calls, func(c []string) bool { return c[0] == "list" })
	if pulled < 0 || report < pulled {
		t.Fatalf("calls %v", r.bd.calls)
	}
	for _, c := range r.bd.calls[pulled+1 : report] {
		t.Errorf("read the ledger with no time left: bd %v", c)
	}
}

// Under lock.mode ref a failed pull adds no such warning: the claim ref,
// not the ledger, holds the bead there, and its landing is already pushed.
func TestRefModeSyncWhosePullFailsDoesNotWarnPerOwedRelease(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	if err := a.store.SetReleaseOwed("x-1", "", ""); err != nil {
		t.Fatal(err)
	}
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "pull" {
			return errors.New("bd dolt pull: exit status 1: unreachable")
		}
		return nil
	}
	out, err := intent.Sync(bg, a.env, false)
	if err == nil || !strings.Contains(err.Error(), "unreachable") {
		t.Fatalf("%+v, %v; want the failed pull", out, err)
	}
	if slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "lock.mode ref left owing") }) {
		t.Errorf("warnings = %v", out.Warnings)
	}
}

// A lock-off release of a given hold finishes that release, as under the
// lock: run as the releasing run it answers released, as a replay; a
// display write that fails keeps the hold, still owed, and fails the
// release rather than dropping the hold with the display unwritten.
func TestLockOffReleaseOfAGivenHoldFinishesThatRelease(t *testing.T) {
	r := owedDoneOff(t)
	r.bd.fail = func(args []string) error {
		if args[0] == "update" {
			return errors.New("bd: database is locked")
		}
		return nil
	}
	out, err := intent.Release(bg, r.env, "x-1", "done")
	if err == nil {
		t.Fatalf("%+v: want the failed display write", out)
	}
	if e, ok := r.store.Entry("x-1"); !ok || !e.LedgerPending || !e.ReleasePending {
		t.Fatalf("hold = %+v, %v; want it kept, display owed", e, ok)
	}

	r.bd.fail = nil
	out, err = intent.Release(bg, r.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	finishedRelease(t, out.Warnings, "A", "marked bops:landing")
	saysLockOff(t, out.Warnings)
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	b := r.bd.beads["x-1"]
	if slices.Contains(b.Labels, "run:A") || !slices.Contains(b.Labels, "bops:landing") {
		t.Errorf("ledger = %+v", b)
	}
	n := 0
	for _, c := range b.Comments {
		if strings.HasPrefix(c, "bops:released ") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("comments = %q; want one bops:released", b.Comments)
	}
}

// A lock-off release of a given hold that owes no display writes nothing
// and drops the hold, as sync would, answering that the earlier release is
// done; one whose bead cannot be read fails and keeps it, still owed.
func TestLockOffReleaseOfAGivenHoldThatOwesNothing(t *testing.T) {
	for name, set := range map[string]func(r *offRig){
		"another run": func(r *offRig) { r.bd.beads["x-1"].Labels = []string{"run:B"} },
		"written": func(r *offRig) {
			if err := r.store.SetReleaseOwed("x-1", "A", "op-1"); err != nil {
				t.Fatal(err)
			}
			b := r.bd.beads["x-1"]
			b.Assignee, b.Labels = "", []string{"bops:landing"}
			b.Comments = []string{"bops:released run=A reason=done op=op-1"}
		},
		"not a done release": func(r *offRig) {
			b := r.bd.beads["x-1"]
			b.Assignee, b.Status, b.Labels = "", "blocked", nil
		},
		"delete pending": func(r *offRig) {
			if err := r.store.IntendDelete("x-1", heldSHA(r.store, "x-1")); err != nil {
				t.Fatal(err)
			}
		},
		"no such bead": func(r *offRig) {
			r.bd.fail = func(args []string) error {
				if args[0] == "show" {
					return errors.New("bd show x-1: no issues found matching the provided IDs")
				}
				return nil
			}
		},
		"unreadable": func(r *offRig) {
			r.bd.fail = func(args []string) error {
				if args[0] == "show" {
					return errors.New("bd: database is locked")
				}
				return nil
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := owedDoneOff(t)
			set(r)
			out, err := intent.Release(bg, r.env, "x-1", "done")
			if r.bd.wrote("x-1") {
				t.Errorf("wrote the ledger: %v", r.bd.calls)
			}
			_, kept := r.store.Entry("x-1")
			if name == "unreadable" {
				if err == nil || !kept {
					t.Errorf("%+v, %v, kept %v; want a failed release and the hold kept", out, err, kept)
				}
				return
			}
			if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Detail, "had not finished") || kept {
				t.Errorf("%+v, %v, kept %v", out, err, kept)
			}
		})
	}
}

// A release lock.mode ref left owed whose own op was another (it carried
// text) is finished under the advised release's op when that release is the
// releasing run's, as under the lock, so it answers released, not refused.
func TestLockOffReleaseFinishesAnOwedReleaseUnderItsOwnOp(t *testing.T) {
	r := owedDoneOff(t)
	if err := r.store.SetReleaseOwed("x-1", "A", "d-textop"); err != nil {
		t.Fatal(err)
	}
	out, err := intent.Release(bg, r.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	b := r.bd.beads["x-1"]
	if !slices.ContainsFunc(b.Comments, func(c string) bool { return c == "bops:released run=A reason=done op="+out.OpID }) {
		t.Errorf("comments = %q; want the display under op %s", b.Comments, out.OpID)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// A release of a given hold for another reason finishes the earlier done
// release, under the op it recorded, and is refused: it never writes its
// own reason over a bead that release landed.
func TestLockOffReleaseForAnotherReasonFinishesTheDoneRelease(t *testing.T) {
	r := owedDoneOff(t)
	if err := r.store.SetReleaseOwed("x-1", "A", "d-earlier"); err != nil {
		t.Fatal(err)
	}
	out, err := intent.Release(bg, r.env, "x-1", "scope")
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Detail, "had not finished") {
		t.Fatalf("%+v, %v", out, err)
	}
	b := r.bd.beads["x-1"]
	if !slices.Contains(b.Comments, "bops:released run=A reason=done op=d-earlier") ||
		slices.ContainsFunc(b.Comments, func(c string) bool { return strings.Contains(c, "reason=scope") }) {
		t.Errorf("comments = %q; want the done release's display only", b.Comments)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// The releasing run's release carries its text into the display it writes,
// under its own op. Its op is recorded on the hold before the write, so a
// write cut short leaves the hold owed under that op, and the display a
// later sync writes, or finds written, is that release's.
func TestLockOffReleaseWritesItsTextUnderItsOp(t *testing.T) {
	r := owedDoneOff(t)
	r.bd.fail = func(args []string) error {
		if args[0] == "comments" && len(args) > 1 && args[1] == "add" {
			return errors.New("bd: database is locked")
		}
		return nil
	}
	out, err := intent.ReleaseWithText(bg, r.env, "x-1", "done", "shipped")
	if err == nil {
		t.Fatalf("%+v: want the failed comment write", out)
	}
	if e, ok := r.store.Entry("x-1"); !ok || e.ReleaseOp != out.OpID || e.ReleaseRun != "A" || !e.LedgerPending {
		t.Fatalf("hold = %+v, %v; want it kept, owed under op %s", e, ok, out.OpID)
	}

	r.bd.fail = nil
	out, err = intent.ReleaseWithText(bg, r.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	b := r.bd.beads["x-1"]
	if !slices.Contains(b.Comments, "bops:released run=A reason=done op="+out.OpID+"\nshipped") {
		t.Errorf("comments = %q; want the text under op %s", b.Comments, out.OpID)
	}
}

// The display a lock-off release finishes on a bead closed by hand, parked,
// or part written is the one sync would write: closed or parked, given back
// with no bops:landing; part written, completed once.
func TestLockOffReleaseFinishesAnOwedDisplayOnAnyBead(t *testing.T) {
	for name, set := range map[string]func(b *bead){
		"closed":       func(b *bead) { b.Status = "closed" },
		"parked":       func(b *bead) { b.Status = "blocked" },
		"part written": func(b *bead) { b.Assignee, b.Labels = "", []string{"bops:landing"} },
	} {
		t.Run(name, func(t *testing.T) {
			r := owedDoneOff(t)
			b := r.bd.beads["x-1"]
			set(b)
			out, err := intent.Release(bg, r.env, "x-1", "done")
			if err != nil || out.Outcome != intent.OutcomeReleased {
				t.Fatalf("%+v, %v", out, err)
			}
			if _, ok := r.store.Entry("x-1"); ok {
				t.Error("hold kept")
			}
			n := 0
			for _, c := range b.Comments {
				if strings.HasPrefix(c, "bops:released run=A reason=done op="+out.OpID) {
					n++
				}
			}
			landing := slices.Contains(b.Labels, "bops:landing")
			if b.Assignee != "" || slices.Contains(b.Labels, "run:A") || n != 1 || landing != (name == "part written") {
				t.Errorf("ledger = %+v, %d released comments", b, n)
			}
			if name == "closed" {
				closedReleased(t, b, "A")
			}
		})
	}
}

// On a failed pull the advice is the one a failed display write gives
// (releaseAdvice): a sibling worktree's live hold is named with its worktree,
// and session-start, which settles only its own run's holds, says nothing of
// it. Once that worktree is removed (a stranded hold) session-start would
// leave it to bops sync, so both warn, naming any worktree of the clone.
func TestLockOffSyncWhosePullFailsNamesAnotherRunsRelease(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:SIB"}
	markLanded(n)
	r := lockOffRig(t, "A", bd)
	dir := filepath.Join(t.TempDir(), "main")
	git(t, filepath.Dir(dir), "init", "-q", dir)
	git(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, dir, "worktree", "add", "-q", wt, "-b", "wt")
	t.Setenv("BOPS_RUN", "")
	sib := openStore(t, wt, "SIB")
	if err := sib.Confirm("x-1", "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	ownClaim(t, sib, n, "SIB")
	if err := sib.SetReleaseOwed("x-1", "", ""); err != nil {
		t.Fatal(err)
	}
	sib.Close()
	s := openStore(t, dir, "A")
	r.env.Store, r.env.Run, r.env.Lock.Journal, r.store = s, s.Run(), s, s
	failPull(bd, "bd dolt pull: exit status 1: unreachable")
	warns := func(warnings []string, want string) bool {
		return slices.ContainsFunc(warnings, func(w string) bool {
			return strings.HasPrefix(w, "x-1: the release --reason done of x-1 by run SIB ") && strings.HasSuffix(w, want)
		})
	}
	real, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatal(err)
	}
	inWorktree := "or BOPS_RUN= bops release x-1 --reason done, run in the worktree \"" + real + "\", gives it back"
	if out, err := intent.Sync(bg, r.env, false); err == nil || !warns(out.Warnings, inWorktree) {
		t.Errorf("sync: %q, %v; want a failed pull and a warning ending %q", out.Warnings, err, inWorktree)
	}
	if out, err := intent.SessionStart(bg, r.env); err == nil || warns(out.Warnings, "") {
		t.Errorf("session-start: %q, %v; another run's live hold is not its to settle", out.Warnings, err)
	}

	git(t, dir, "worktree", "remove", "--force", wt)
	anyWorktree := "or bops release x-1 --reason done, run from any worktree of this clone, gives it back"
	if out, err := intent.Sync(bg, r.env, false); err == nil || !warns(out.Warnings, anyWorktree) {
		t.Errorf("sync: %q, %v; want a warning ending %q", out.Warnings, err, anyWorktree)
	}
	if out, err := intent.SessionStart(bg, r.env); err == nil || !warns(out.Warnings, anyWorktree) {
		t.Errorf("session-start: %q, %v; want a warning ending %q", out.Warnings, err, anyWorktree)
	}
	if bd.wrote("x-1") {
		t.Errorf("wrote the ledger: %v", bd.calls)
	}
}

// A done release of a bead closed by hand writes its display without
// bops:landing with the lock off too, and for a hold with no ref (claimed
// with the lock off) once the lock is on: bops:landing on a closed bead is
// never taken off.
func TestDoneReleaseOfABeadClosedByHandIsCleanedUpWithoutARef(t *testing.T) {
	for _, lockOn := range []bool{false, true} {
		t.Run(map[bool]string{false: "lock off", true: "legacy hold"}[lockOn], func(t *testing.T) {
			bd := newBD()
			bd.add("x-1")
			r := lockOffRig(t, "A", bd)
			if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
				t.Fatalf("%+v, %v", out, err)
			}
			markLanded(bd.beads["x-1"])
			bd.beads["x-1"].Status = "closed"
			r.env.LockOff = !lockOn
			if lockOn { // a lock remote is read for warnings; there is none here
				r.env.Lock.Git = quietNoGit{}
			}
			out, err := intent.ReleaseWithText(bg, r.env, "x-1", "done", "shipped")
			closedCleanedUp(t, out, err, bd, r.store, "x-1", "A")
			if c := bd.beads["x-1"].Comments; out.SavedTo != "" || !strings.HasSuffix(c[len(c)-1], "\nshipped") {
				t.Errorf("saved_to %q, comments %q; want the text on the ledger", out.SavedTo, c)
			}
		})
	}
}

// quietNoGit fails every git command, as a repository with no remote does.
type quietNoGit struct{}

func (quietNoGit) Run(context.Context, lock.Cmd) (lock.Output, error) {
	return lock.Output{Stderr: "fatal: 'origin' does not appear to be a git repository"}, errors.New("exit status 128")
}

// A legacy hold's done release on a bead still in progress writes the
// display as before.
func TestLegacyHoldDoneReleaseOfAnOpenBeadWritesTheDisplay(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	markLanded(bd.beads["x-1"])
	r.env.LockOff = false
	r.env.Lock.Git = quietNoGit{}
	out, err := intent.Release(bg, r.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || strings.Contains(out.Detail, "closed") {
		t.Fatalf("%+v, %v", out, err)
	}
	if n := bd.beads["x-1"]; !slices.Contains(n.Labels, "bops:landing") || !strings.Contains(strings.Join(n.Comments, "\n"), "bops:released run=A reason=done") {
		t.Errorf("ledger = %+v", n)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// finishedRelease reports whether warnings name the release of run
// finished first.
func finishedRelease(t *testing.T, warnings []string, run, want string) {
	t.Helper()
	if !slices.ContainsFunc(warnings, func(w string) bool {
		return strings.HasPrefix(w, "finished the release") && strings.Contains(w, "of x-1 by run "+run+" ") && strings.Contains(w, want)
	}) {
		t.Errorf("warnings %v do not name the finished release (%q)", warnings, want)
	}
}

// A claim of a bead whose done release display is still owed (carried over
// from lock.mode ref) writes that display first, finishing the old release,
// then claims afresh: the bead is landing now, so the claim is refused, and
// the warning says how to rework it. A sync after it owes nothing.
func TestLockOffClaimFinishesAnOwedReleaseFirst(t *testing.T) {
	r := owedDoneOff(t)

	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "in_progress") {
		t.Fatalf("%+v, %v", out, err)
	}
	finishedRelease(t, out.Warnings, "A", "bd label remove x-1 bops:landing")
	b := r.bd.beads["x-1"]
	if b.Assignee != "" || slices.Contains(b.Labels, "run:A") || !slices.Contains(b.Labels, "bops:landing") {
		t.Errorf("ledger = %+v", b)
	}
	if !slices.ContainsFunc(b.Comments, func(c string) bool { return strings.HasPrefix(c, "bops:released run=A reason=done op=") }) {
		t.Errorf("comments = %v", b.Comments)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold not dropped")
	}

	r.bd.calls = nil
	if out, err := intent.Sync(bg, r.env, false); err != nil {
		t.Fatalf("sync: %+v, %v", out, err)
	}
	if r.bd.wrote("x-1") {
		t.Errorf("sync wrote the ledger: %v", r.bd.calls)
	}
}

// The case the old answer broke: a person reopened the bead to rework it,
// and the run claims it again. The claim finishes the old release (given
// back with no bops:landing on a bead not in progress), then claims afresh;
// the next sync leaves the reworked bead's claim alone.
func TestLockOffClaimOfAReopenedBeadFinishesTheOldReleaseThenClaims(t *testing.T) {
	r := owedDoneOff(t)
	r.bd.beads["x-1"].Status = "open"

	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	// The claim reclaims the bead, so nothing is left for a person to close
	// and no needs-human label refuses the rework (bops-9xxq).
	if parkedAdviceSaid(out.Warnings) || needsHumanAdded(r.bd) {
		t.Errorf("warnings %q, labels %q; want no close-by-hand warning and no needs-human", out.Warnings, r.bd.beads["x-1"].Labels)
	}
	b := r.bd.beads["x-1"]
	if !slices.ContainsFunc(b.Comments, func(c string) bool { return strings.HasPrefix(c, "bops:released run=A reason=done op=") }) {
		t.Errorf("comments = %v", b.Comments)
	}
	if e, ok := r.store.Entry("x-1"); !ok || e.Given() || e.LedgerPending {
		t.Fatalf("hold = %+v, %v; want a fresh claim", e, ok)
	}

	if out, err := intent.Sync(bg, r.env, false); err != nil {
		t.Fatalf("sync: %+v, %v", out, err)
	}
	if b.Assignee != "tester" || b.Status != "in_progress" || !slices.Contains(b.Labels, "run:A") || slices.Contains(b.Labels, "bops:landing") {
		t.Errorf("ledger after sync = %+v", b)
	}
	if _, ok := r.store.Entry("x-1"); !ok {
		t.Error("sync dropped the fresh claim")
	}
}

// A display write that fails fails the claim and keeps the hold, still
// owed, for the next command or sync; nothing is claimed over it.
func TestLockOffClaimFailsWhenTheOwedDisplayFails(t *testing.T) {
	r := owedDoneOff(t)
	r.bd.fail = func(args []string) error {
		if args[0] == "update" {
			return errors.New("bd: database is locked")
		}
		return nil
	}

	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err == nil || out.Outcome != intent.OutcomeError {
		t.Fatalf("%+v, %v", out, err)
	}
	if e, ok := r.store.Entry("x-1"); !ok || !e.LedgerPending || !e.ReleasePending {
		t.Fatalf("hold = %+v, %v; want it kept, display owed", e, ok)
	}
	if r.bd.count("update x-1 --claim") != 0 {
		t.Errorf("claimed over the owed display: %v", r.bd.calls)
	}
}

// A given hold that owes no display is only dropped, and the claim goes on.
func TestLockOffClaimDropsAGivenHoldThatOwesNothing(t *testing.T) {
	r := owedDoneOff(t)
	if err := r.store.SetLedgerPending("x-1", false); err != nil {
		t.Fatal(err)
	}
	b := r.bd.beads["x-1"]
	b.Assignee, b.Status, b.Labels = "", "open", nil

	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	finishedRelease(t, out.Warnings, "A", "so nothing is written")
	if slices.ContainsFunc(b.Comments, func(c string) bool { return strings.HasPrefix(c, "bops:released") }) {
		t.Errorf("comments = %v", b.Comments)
	}
}

// note finishes the owed release first too, and the bead is then not held.
func TestLockOffNoteFinishesAnOwedReleaseFirst(t *testing.T) {
	r := owedDoneOff(t)

	out, err := intent.Note(bg, r.env, "x-1", "more work")
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "not held") {
		t.Fatalf("%+v, %v", out, err)
	}
	finishedRelease(t, out.Warnings, "A", "bops:landing")
	b := r.bd.beads["x-1"]
	if slices.Contains(b.Labels, "run:A") || !slices.Contains(b.Labels, "bops:landing") {
		t.Errorf("ledger = %+v", b)
	}
	if slices.ContainsFunc(b.Comments, func(c string) bool { return strings.Contains(c, "more work") }) {
		t.Errorf("noted on a released bead: %v", b.Comments)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold not dropped")
	}
}

// A note whose finish fails warns ledger_pending and is refused: the hold
// stays given, still owed, and is no claim.
func TestLockOffNoteWhoseOwedDisplayFailsIsNotHeld(t *testing.T) {
	r := owedDoneOff(t)
	r.bd.fail = func(args []string) error {
		if args[0] == "update" {
			return errors.New("bd: database is locked")
		}
		return nil
	}

	out, err := intent.Note(bg, r.env, "x-1", "more work")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v", out, err)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool {
		return strings.HasPrefix(w, "ledger_pending: ") && strings.HasSuffix(w, "bops sync from this checkout finishes it")
	}) {
		t.Errorf("warnings = %v", out.Warnings)
	}
	if e, ok := r.store.Entry("x-1"); !ok || !e.LedgerPending || !e.ReleasePending {
		t.Fatalf("hold = %+v, %v; want it kept, display owed", e, ok)
	}
	if slices.ContainsFunc(r.bd.beads["x-1"].Comments, func(c string) bool { return strings.Contains(c, "more work") }) {
		t.Errorf("noted on a released bead: %v", r.bd.beads["x-1"].Comments)
	}
}

// land finishes the owed release first too, and does not land a bead this
// run no longer holds.
func TestLockOffLandFinishesAnOwedReleaseFirst(t *testing.T) {
	r := owedDoneOff(t)

	land, err := intent.Land(bg, r.env, "x-1", intent.LandOpts{Ref: refMerged, SHA: sha})
	if err != nil || land.Outcome != intent.OutcomeRefused || land.Reason != "x-1 is not held by this run" {
		t.Fatalf("land: %+v, %v", land, err)
	}
	finishedRelease(t, land.Warnings, "A", "bops:landing")
	if n := r.bd.beads["x-1"]; n.Metadata != nil {
		t.Errorf("land wrote metadata %s", n.Metadata)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold not dropped")
	}
}

// A land whose finish fails warns ledger_pending and is refused, its hold
// kept, still owed.
func TestLockOffLandWhoseOwedDisplayFailsIsNotHeld(t *testing.T) {
	r := owedDoneOff(t)
	r.bd.fail = func(args []string) error {
		if args[0] == "update" {
			return errors.New("bd: database is locked")
		}
		return nil
	}

	land, err := intent.Land(bg, r.env, "x-1", intent.LandOpts{Ref: refMerged, SHA: sha})
	if err != nil || land.Outcome != intent.OutcomeRefused || land.Reason != "x-1 is not held by this run" {
		t.Fatalf("land: %+v, %v", land, err)
	}
	if !slices.ContainsFunc(land.Warnings, func(w string) bool { return strings.HasPrefix(w, "ledger_pending: ") }) {
		t.Errorf("warnings = %v", land.Warnings)
	}
	if e, ok := r.store.Entry("x-1"); !ok || !e.LedgerPending || !e.ReleasePending {
		t.Fatalf("hold = %+v, %v; want it kept, display owed", e, ok)
	}
	if n := r.bd.beads["x-1"]; n.Metadata != nil {
		t.Errorf("land wrote metadata %s", n.Metadata)
	}
}

// claim --resume finishes the owed release first too, then is refused as
// any resume is with the lock off; a failed finish warns and is refused,
// its hold kept.
func TestLockOffResumeFinishesAnOwedReleaseFirst(t *testing.T) {
	r := owedDoneOff(t)
	out, err := intent.ClaimResume(bg, r.env, "x-1")
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "claim --resume needs the claim ref") {
		t.Fatalf("%+v, %v", out, err)
	}
	finishedRelease(t, out.Warnings, "A", "bops:landing")
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold not dropped")
	}

	r = owedDoneOff(t)
	r.bd.fail = func(args []string) error {
		if args[0] == "update" {
			return errors.New("bd: database is locked")
		}
		return nil
	}
	out, err = intent.ClaimResume(bg, r.env, "x-1")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v", out, err)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.HasPrefix(w, "ledger_pending: ") }) {
		t.Errorf("warnings = %v", out.Warnings)
	}
	if e, ok := r.store.Entry("x-1"); !ok || !e.LedgerPending || !e.ReleasePending {
		t.Fatalf("hold = %+v, %v; want it kept, display owed", e, ok)
	}
}

// A given hold another run of this clone left (a sibling worktree's) is
// finished the same way, as that run's release, and the claim then goes on.
func TestLockOffClaimFinishesAnotherRunsOwedRelease(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "tester", "open", []string{"run:SIB"}
	r := lockOffRig(t, "A", bd) // its bareRemote isolates the state the stores below share
	dir := filepath.Join(t.TempDir(), "main")
	git(t, filepath.Dir(dir), "init", "-q", dir)
	git(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, dir, "worktree", "add", "-q", wt, "-b", "wt")
	sib := openStore(t, wt, "SIB")
	if err := sib.Confirm("x-1", "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	ownClaim(t, sib, n, "SIB")
	if err := sib.SetReleaseOwed("x-1", "", ""); err != nil {
		t.Fatal(err)
	}
	sib.Close()
	s := openStore(t, dir, "A")
	r.env.Store, r.env.Run, r.env.Lock.Journal, r.store = s, s.Run(), s, s

	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	if parkedAdviceSaid(out.Warnings) {
		t.Errorf("warnings = %q; want no close-by-hand warning from a claim that reclaims", out.Warnings)
	}
	if !slices.ContainsFunc(n.Comments, func(c string) bool { return strings.HasPrefix(c, "bops:released run=SIB reason=done op=") }) {
		t.Errorf("comments = %v", n.Comments)
	}
	if slices.Contains(n.Labels, "run:SIB") || !slices.Contains(n.Labels, "run:A") {
		t.Errorf("ledger = %+v", n)
	}
	for _, h := range s.Holds() {
		if h.ID == "x-1" && h.Run == "SIB" {
			t.Errorf("SIB's hold kept: %+v", h)
		}
	}
}

// The finish neither pulls nor pushes: note stays offline, and a claim
// refused after it leaves the display for the next push. A claim --force
// is refused too, the warning saying how to rework the bead.
func TestLockOffFinishLeavesThePushToTheNextOne(t *testing.T) {
	r := owedDoneOff(t)
	r.bd.remotes = `[{"name":"origin","url":"git+https://example.com/ledger.git"}]`
	out, err := intent.Note(bg, r.env, "x-1", "more work")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v", out, err)
	}
	finishedRelease(t, out.Warnings, "A", "bops:landing")
	if r.bd.count("dolt push") != 0 || r.bd.count("dolt pull") != 0 {
		t.Errorf("note went to the remote: %v", r.bd.calls)
	}

	r = owedDoneOff(t)
	claim, err := intent.Claim(bg, r.env, "x-1", true)
	if err != nil || claim.Outcome == intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", claim, err)
	}
	finishedRelease(t, claim.Warnings, "A", "bd label remove x-1 bops:landing")
	if b := r.bd.beads["x-1"]; !slices.Contains(b.Labels, "bops:landing") || b.Assignee != "" {
		t.Errorf("ledger = %+v", b)
	}
}

// otherCloneClaims makes the ledger show a claim another clone made under
// this hold's run (its run state copied, run id and all): the run label is
// the same, and the newest bops:claimed comment carries another claim id,
// or, from a bops before claim ids, none.
func otherCloneClaims(r *offRig, comment string) *bead {
	b := r.bd.beads["x-1"]
	b.Assignee, b.Status, b.Labels = "tester", "in_progress", []string{"run:A"}
	b.Comments = append(b.Comments, "bops:released run=A reason=done op=d-0000000000000001", comment)
	return b
}

// leftAlone checks the other clone's claim is as it was: nothing marked
// landing or released over it, and this clone's hold dropped with the
// unmatched warning.
func leftAlone(t *testing.T, r *offRig, b *bead, comments int, warnings []string) {
	t.Helper()
	if b.Assignee != "tester" || b.Status != "in_progress" || !slices.Contains(b.Labels, "run:A") || slices.Contains(b.Labels, "bops:landing") {
		t.Errorf("ledger = %+v", b)
	}
	if len(b.Comments) != comments {
		t.Errorf("comments = %v", b.Comments)
	}
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	if !slices.ContainsFunc(warnings, func(w string) bool {
		return strings.Contains(w, "x-1 by run A that lock.mode ref left owing its ledger display was not written") && strings.Contains(w, "bops claim --force x-1")
	}) {
		t.Errorf("warnings %v do not say the display was not written", warnings)
	}
}

// A second clone claimed the bead under the same run, so the newest
// bops:claimed comment carries its claim id, not this hold's: sync drops
// the hold with a warning and writes nothing over that claim.
func TestLockOffSyncLeavesAnotherClonesClaimUnderTheSameRun(t *testing.T) {
	for name, comment := range map[string]string{
		"another claim id":         "bops:claimed run=A actor=tester machine=box2 claim=ffffffffffff",
		"no claim id (older bops)": "bops:claimed run=A actor=tester machine=box2",
	} {
		t.Run(name, func(t *testing.T) {
			r := owedDoneOff(t)
			b := otherCloneClaims(r, comment)
			n := len(b.Comments)
			r.bd.calls = nil
			out, err := intent.Sync(bg, r.env, false)
			if err != nil {
				t.Fatalf("%+v, %v", out, err)
			}
			if r.bd.wrote("x-1") {
				t.Errorf("sync wrote the ledger: %v", r.bd.calls)
			}
			leftAlone(t, r, b, n, out.Warnings)
		})
	}
}

// claim and note finish the given hold the same way: the other clone's
// claim is left alone, and neither command writes as this run over it.
func TestLockOffClaimAndNoteLeaveAnotherClonesClaimUnderTheSameRun(t *testing.T) {
	const other = "bops:claimed run=A actor=tester machine=box2 claim=ffffffffffff"
	r := owedDoneOff(t)
	b := otherCloneClaims(r, other)
	n := len(b.Comments)
	rel, err := intent.Release(bg, r.env, "x-1", "done")
	if err != nil || rel.Outcome == intent.OutcomeReleased {
		t.Fatalf("release: %+v, %v", rel, err)
	}
	leftAlone(t, r, b, n, rel.Warnings)

	r = owedDoneOff(t)
	b = otherCloneClaims(r, other)
	n = len(b.Comments)
	out, err := intent.Note(bg, r.env, "x-1", "more work")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("note: %+v, %v", out, err)
	}
	leftAlone(t, r, b, n, out.Warnings)

	r = owedDoneOff(t)
	b = otherCloneClaims(r, other)
	n = len(b.Comments)
	claim, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || claim.Outcome == intent.OutcomeClaimed {
		t.Fatalf("claim: %+v, %v", claim, err)
	}
	leftAlone(t, r, b, n, claim.Warnings)
}

// A hold with no claim id (taken by a bops before claim ids) matches no
// comment, even one the same clone wrote: its display is not written.
func TestLockOffHoldWithNoClaimIDWritesNoDisplay(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:A"}
	n.Comments = []string{"bops:claimed run=A actor=tester machine=box"}
	r := lockOffRig(t, "A", bd)
	if err := r.store.Confirm("x-1", "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	if err := r.store.SetReleaseOwed("x-1", "", ""); err != nil {
		t.Fatal(err)
	}
	out, err := intent.Sync(bg, r.env, false)
	if err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	leftAlone(t, r, n, 1, out.Warnings)
}

// The hold's own claim, later comments by other runs' notes aside, is
// still finished: only bops:claimed comments are compared.
func TestLockOffSyncFinishesTheHoldsOwnClaimPastOtherComments(t *testing.T) {
	r := owedDoneOff(t)
	b := r.bd.beads["x-1"]
	b.Comments = append(b.Comments, "bops:note run=A op=d-0000000000000002\nwork")
	if _, err := intent.Sync(bg, r.env, false); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(b.Labels, "bops:landing") || slices.Contains(b.Labels, "run:A") {
		t.Errorf("ledger = %+v", b)
	}
}

// A claim's comment carries the hold's claim id; a retry writes no second
// one, and a fresh claim by the same run after a release writes its own.
func TestLockOffClaimCommentCarriesTheHoldsClaimID(t *testing.T) {
	bd := newBD()
	b := bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	e, _ := r.store.Entry("x-1")
	if e.Claim == "" || len(b.Comments) != 1 || b.Comments[0] != "bops:claimed run=A actor=tester machine=box claim="+e.Claim {
		t.Fatalf("hold %+v, comments %v", e, b.Comments)
	}
	if _, err := intent.Sync(bg, r.env, false); err != nil {
		t.Fatal(err)
	}
	if len(b.Comments) != 1 {
		t.Errorf("a retry wrote another: %v", b.Comments)
	}
	if out, err := intent.Release(bg, r.env, "x-1", "scope"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release: %+v, %v", out, err)
	}
	b.Labels = slices.DeleteFunc(b.Labels, func(l string) bool { return l == "bops:hold" })
	if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("re-claim: %+v, %v", out, err)
	}
	again, _ := r.store.Entry("x-1")
	if again.Claim == "" || again.Claim == e.Claim || b.Comments[len(b.Comments)-1] != "bops:claimed run=A actor=tester machine=box claim="+again.Claim {
		t.Errorf("hold %+v, comments %v", again, b.Comments)
	}
}

// failNonce is a store that cannot record a claim id.
type failNonce struct{ intent.HoldStore }

func (failNonce) ClaimNonce(string, string) (string, error) { return "", errors.New("disk full") }

// A claim id that cannot be recorded writes no bops:claimed comment: one
// with no id could never be matched to the hold. The lock-off claim stands,
// warning that its display is incomplete.
func TestClaimWritesNoCommentWhenItsClaimIDIsNotRecorded(t *testing.T) {
	bd := newBD()
	b := bd.add("x-1")
	r := lockOffRig(t, "A", bd)
	r.env.Store = failNonce{r.env.Store}
	out, err := intent.Claim(bg, r.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool {
		return strings.HasPrefix(w, "ledger display incomplete: ") && strings.Contains(w, "disk full")
	}) {
		t.Errorf("warnings = %v", out.Warnings)
	}
	if bd.count("comments add") != 0 || len(b.Comments) != 0 {
		t.Errorf("comments = %v", b.Comments)
	}
}

// On a bead a person closed meanwhile, the release a note finishes says it
// stays closed, not that a person must close it.
func TestLockOffNoteOfAClosedBeadSaysItStaysClosed(t *testing.T) {
	r := owedDoneOff(t)
	r.bd.beads["x-1"].Status = "closed"
	out, err := intent.Note(bg, r.env, "x-1", "NEXT: more")
	if err != nil {
		t.Fatalf("%+v, %v", out, err)
	}
	finishedRelease(t, out.Warnings, "A", "the bead is closed, so it is given back with no bops:landing and stays closed")
	if w := strings.Join(out.Warnings, "\n"); strings.Contains(w, "close it by hand") {
		t.Errorf("warnings = %q; a closed bead needs no close", w)
	}
}
