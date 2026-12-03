package intent_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// touchRows is a bd ready reply of workable beads in order; each row is an
// id followed by its touches: paths.
func touchRows(rows ...[]string) []byte {
	var out []string
	for k, r := range rows {
		labels := []string{}
		for _, p := range r[1:] {
			labels = append(labels, fmt.Sprintf("%q", "touches:"+p))
		}
		out = append(out, fmt.Sprintf(`{"id":%q,"title":"t","description":"d","acceptance_criteria":"ac","status":"open","priority":2,"issue_type":"task","owner":"o","labels":[%s],"created_at":"2026-10-%02dT00:00:00Z","updated_at":"2026-10-01T00:00:00Z"}`, r[0], strings.Join(labels, ","), k+1))
	}
	return []byte("[" + strings.Join(out, ",") + "]")
}

func candidate(out *intent.NextOut, id string) *intent.Candidate {
	for k := range out.Candidates {
		if out.Candidates[k].ID == id {
			return &out.Candidates[k]
		}
	}
	return nil
}

// A claims x-busy, which declares bops/internal/intent/. With
// --avoid-conflicts, B's next leaves out the beads whose paths overlap it,
// and keeps the ones that declare other paths or none.
func TestNextAvoidConflicts(t *testing.T) {
	remote := bareRemote(t)
	bd := newBD()
	bd.add("x-busy").Labels = []string{"touches:bops/internal/intent/"}
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-busy")
	b := client(t, remote, "B", bd)
	bd.ready = touchRows(
		[]string{"x-1", "bops/internal/intent/intent.go"},
		[]string{"x-2", "docs/PROCESS.md"},
		[]string{"x-3"},
		[]string{"x-4", "docs/", "bops/*.go"},
	)

	out, err := intent.Next(bg, b.env, intent.NextOpts{N: 10, IncludeUnworkable: true, AvoidConflicts: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := workable(out); !slices.Equal(got, []string{"x-2", "x-3"}) {
		t.Fatalf("workable = %v, want [x-2 x-3]", got)
	}
	if out.ExcludedCount != 2 {
		t.Errorf("excluded_count = %d, want 2", out.ExcludedCount)
	}
	if c := candidate(out, "x-1"); c == nil || !slices.Contains(c.WhyNot, "touches: bops/internal/intent/intent.go overlaps bops/internal/intent/ of claimed x-busy") {
		t.Errorf("x-1: %+v", c)
	}
	if c := candidate(out, "x-4"); c == nil || !slices.Contains(c.WhyNot, "touches: bops/*.go overlaps bops/internal/intent/ of claimed x-busy") {
		t.Errorf("x-4: %+v", c)
	}
	if c := candidate(out, "x-2"); c == nil || !slices.Equal(c.Touches, []string{"docs/PROCESS.md"}) {
		t.Errorf("x-2: %+v, want its touches shown", c)
	}

	// Without the flag the paths are only shown.
	out, err = intent.Next(bg, b.env, intent.NextOpts{N: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := workable(out); !slices.Equal(got, []string{"x-1", "x-2", "x-3", "x-4"}) {
		t.Fatalf("workable without --avoid-conflicts = %v", got)
	}
	if c := candidate(out, "x-4"); !slices.Equal(c.Touches, []string{"docs/", "bops/*.go"}) {
		t.Errorf("x-4 touches = %v", c.Touches)
	}
}

// The claim's paths are read even when B's ledger still shows the claimed
// bead open: it is in B's ready list with its labels, and its ref is held.
func TestNextAvoidConflictsWithAClaimTheLedgerHasNotCaughtUpWith(t *testing.T) {
	remote := bareRemote(t)
	bdA, bdB := newBD(), newBD()
	bdA.add("x-1").Labels = []string{"touches:docs/PROCESS.md"}
	bdB.add("x-1")
	a, b := client(t, remote, "A", bdA), client(t, remote, "B", bdB)
	mustClaim(t, a, "x-1")
	bdB.ready = touchRows([]string{"x-1", "docs/PROCESS.md"}, []string{"x-2", "docs/"}, []string{"x-3", "bops/"})

	out, err := intent.Next(bg, b.env, intent.NextOpts{N: 10, IncludeUnworkable: true, AvoidConflicts: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := workable(out); !slices.Equal(got, []string{"x-3"}) {
		t.Fatalf("workable = %v, want [x-3]", got)
	}
	if c := candidate(out, "x-2"); c == nil || !slices.Contains(c.WhyNot, "touches: docs/ overlaps docs/PROCESS.md of claimed x-1") {
		t.Errorf("x-2: %+v", c)
	}
}

// Nothing in progress declares a path, so nothing conflicts with it, not even
// a bead that declares the whole repo.
func TestNextAvoidConflictsWithNoDeclaredClaims(t *testing.T) {
	remote := bareRemote(t)
	bd := newBD()
	bd.add("x-busy")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-busy")
	bd.ready = touchRows([]string{"x-1", "*"}, []string{"x-2"})
	out, err := intent.Next(bg, a.env, intent.NextOpts{N: 10, AvoidConflicts: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := workable(out); !slices.Equal(got, []string{"x-1", "x-2"}) {
		t.Fatalf("workable = %v", got)
	}
}

// A claim whose touches: covers the whole repo screens out every candidate
// that declares a path, and next says so once in its warnings.
func TestNextAvoidConflictsWarnsOnAWholeRepoClaim(t *testing.T) {
	remote := bareRemote(t)
	bd := newBD()
	bd.add("x-busy").Labels = []string{"touches:docs/", "touches:./*"}
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-busy")
	b := client(t, remote, "B", bd)
	bd.ready = touchRows([]string{"x-1", "bops/"}, []string{"x-2"}, []string{"x-3", "web/x.ts"})
	out, err := intent.Next(bg, b.env, intent.NextOpts{N: 10, IncludeUnworkable: true, AvoidConflicts: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := workable(out); !slices.Equal(got, []string{"x-2"}) {
		t.Fatalf("workable = %v, want [x-2]", got)
	}
	const warn = "touches:./* of claimed x-busy covers the whole repo, so --avoid-conflicts leaves out every candidate that declares touches:"
	if n := slices.Index(out.Warnings, warn); n < 0 || slices.Index(out.Warnings[n+1:], warn) >= 0 {
		t.Errorf("warnings = %q, want %q once", out.Warnings, warn)
	}
	// Without the flag there is no screen, so no warning.
	out, err = intent.Next(bg, b.env, intent.NextOpts{N: 10})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(out.Warnings, ";"), "whole repo") {
		t.Errorf("warnings without --avoid-conflicts = %q", out.Warnings)
	}
}

// claim --next --avoid-conflicts passes the whole-repo warning on.
func TestClaimNextAvoidConflictsWarnsOnAWholeRepoClaim(t *testing.T) {
	remote := bareRemote(t)
	bdA, bdB := newBD(), newBD()
	bdA.add("x-busy").Labels = []string{"touches:*"}
	a, b := client(t, remote, "A", bdA), client(t, remote, "B", bdB)
	mustClaim(t, a, "x-busy")
	claimRows(bdB, []string{"x-busy", "*"}, []string{"x-1", "bops/x.go"}, []string{"x-2"})
	b.env.AvoidConflicts = true
	out, err := intent.ClaimNext(bg, b.env)
	if err != nil || out.Outcome != intent.OutcomeClaimed || out.ID != "x-2" {
		t.Fatalf("%+v, %v, want x-2", out, err)
	}
	if !slices.Contains(out.Warnings, "touches:* of claimed x-busy covers the whole repo, so --avoid-conflicts leaves out every candidate that declares touches:") {
		t.Errorf("warnings = %q", out.Warnings)
	}
}

// A stale claim still screens, and why_not says it is stale; a fresh one's
// why_not does not.
func TestNextAvoidConflictsSaysWhenTheClaimIsStale(t *testing.T) {
	remote := bareRemote(t)
	bd := newBD()
	bd.add("x-busy").Labels = []string{"touches:docs/"}
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-busy")
	b := client(t, remote, "B", bd)
	bd.ready = touchRows([]string{"x-1", "docs/a.md"}, []string{"x-2", "bops/"})
	const fresh = "touches: docs/a.md overlaps docs/ of claimed x-busy"
	for _, tc := range []struct {
		later time.Duration
		want  string
	}{{0, fresh}, {3 * time.Hour, fresh + " (stale, still counted; see bops stale)"}} {
		at := time.Now().UTC().Add(tc.later)
		b.env.Now = func() time.Time { return at }
		out, err := intent.Next(bg, b.env, intent.NextOpts{N: 10, IncludeUnworkable: true, AvoidConflicts: true})
		if err != nil {
			t.Fatal(err)
		}
		if got := workable(out); !slices.Equal(got, []string{"x-2"}) {
			t.Fatalf("+%v: workable = %v, want [x-2]", tc.later, got)
		}
		if c := candidate(out, "x-1"); c == nil || !slices.Contains(c.WhyNot, tc.want) {
			t.Errorf("+%v: x-1 = %+v, want why_not %q", tc.later, c, tc.want)
		}
	}
}

// With the lock off there are no refs: a claim is judged stale on the ledger.
func TestNextAvoidConflictsSaysWhenALedgerClaimIsStale(t *testing.T) {
	remote := bareRemote(t)
	bd := newBD()
	bd.add("x-busy").Labels = []string{"touches:docs/"}
	a := client(t, remote, "A", bd)
	a.env.LockOff = true
	mustClaim(t, a, "x-busy")
	b := client(t, remote, "B", bd)
	b.env.LockOff = true
	bd.ready = touchRows([]string{"x-1", "docs/a.md"})
	updated := bd.beads["x-busy"].Updated
	const fresh = "touches: docs/a.md overlaps docs/ of claimed x-busy"
	for _, tc := range []struct {
		later time.Duration
		want  string
	}{{10 * time.Minute, fresh}, {3 * time.Hour, fresh + " (stale, still counted; see bops stale)"}} {
		at := updated.Add(tc.later)
		b.env.Now = func() time.Time { return at }
		out, err := intent.Next(bg, b.env, intent.NextOpts{N: 10, IncludeUnworkable: true, AvoidConflicts: true})
		if err != nil {
			t.Fatal(err)
		}
		if c := candidate(out, "x-1"); c == nil || c.Workable || !slices.Contains(c.WhyNot, tc.want) {
			t.Errorf("+%v: x-1 = %+v, want why_not %q", tc.later, c, tc.want)
		}
	}
}

// When the in-progress list cannot be read, the screen still uses the claim
// refs and says it saw only those.
func TestNextAvoidConflictsWarnsWhenTheListFails(t *testing.T) {
	remote := bareRemote(t)
	bdA, bdB := newBD(), newBD()
	bdA.add("x-1").Labels = []string{"touches:docs/"}
	bdB.add("x-1")
	a, b := client(t, remote, "A", bdA), client(t, remote, "B", bdB)
	mustClaim(t, a, "x-1")
	bdB.ready = touchRows([]string{"x-1", "docs/"}, []string{"x-2", "docs/a.md"})
	bdB.fail = func(args []string) error {
		if args[0] == "list" {
			return fmt.Errorf("list down")
		}
		return nil
	}
	out, err := intent.Next(bg, b.env, intent.NextOpts{N: 10, AvoidConflicts: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := workable(out); len(got) != 0 {
		t.Errorf("workable = %v, want none", got)
	}
	if !strings.Contains(strings.Join(out.Warnings, ";"), "conflict screening sees only claimed beads bd ready still lists") {
		t.Errorf("warnings = %v", out.Warnings)
	}
}

// status shows a claim's declared paths.
func TestStatusShowsTouches(t *testing.T) {
	a, bd, _ := staleWorld(t)
	bd.beads["x-live"].Labels = append(bd.beads["x-live"].Labels, "touches:bops/cmd/", "touches:docs/PROCESS.md")
	out, err := intent.Status(bg, a.env, intent.StatusOpts{})
	if err != nil {
		t.Fatal(err)
	}
	m := statusByID(out)
	if got := m["x-live"].Touches; !slices.Equal(got, []string{"bops/cmd/", "docs/PROCESS.md"}) {
		t.Errorf("x-live touches = %v", got)
	}
	if got := m["x-here"].Touches; got != nil {
		t.Errorf("x-here touches = %v, want none", got)
	}
}

// Candidates in one answer screen each other: walking it in order, a
// workable candidate whose paths overlap an earlier workable one's is not
// workable, named in why_not, until the answer holds n workable candidates.
func TestNextAvoidConflictsScreensCandidatesInOneAnswer(t *testing.T) {
	remote := bareRemote(t)
	bd := newBD()
	bd.add("x-busy").Labels = []string{"touches:cmd/"}
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-busy")
	bd.ready = touchRows(
		[]string{"x-1", "bops/internal/"},
		[]string{"x-2", "cmd/main.go"}, // a live claim's: screens no later one
		[]string{"x-3", "bops/internal/intent/intent.go"},
		[]string{"x-4", "docs/"},
		[]string{"x-5"},
		[]string{"x-6", "docs/PROCESS.md", "cmd/x.go"},
		[]string{"x-7", "README.md"},
	)

	out, err := intent.Next(bg, a.env, intent.NextOpts{N: 10, IncludeUnworkable: true, AvoidConflicts: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := workable(out); !slices.Equal(got, []string{"x-1", "x-4", "x-5", "x-7"}) {
		t.Fatalf("workable = %v, want [x-1 x-4 x-5 x-7]", got)
	}
	if out.ExcludedCount != 3 { // x-2 and x-6 by the claim, x-3 by x-1
		t.Errorf("excluded_count = %d, want 3", out.ExcludedCount)
	}
	if c := candidate(out, "x-3"); c == nil || !slices.Equal(c.WhyNot, []string{"touches: bops/internal/intent/intent.go overlaps bops/internal/ of candidate x-1"}) {
		t.Errorf("x-3: %+v", c)
	}
	if c := candidate(out, "x-6"); c == nil || !slices.Equal(c.WhyNot, []string{"touches: cmd/x.go overlaps cmd/ of claimed x-busy"}) {
		t.Errorf("x-6 must name only the live claim, as it was never workable: %+v", c)
	}
	var ids []string
	for _, c := range out.Candidates {
		ids = append(ids, c.ID)
	}
	if !slices.Equal(ids[:4], []string{"x-1", "x-4", "x-5", "x-7"}) {
		t.Errorf("order = %v, want the workable ones first", ids)
	}

	// Without --include-unworkable, the answer still fills n workable slots.
	out, err = intent.Next(bg, a.env, intent.NextOpts{N: 3, AvoidConflicts: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := workable(out); !slices.Equal(got, []string{"x-1", "x-4", "x-5"}) || len(out.Candidates) != 3 {
		t.Fatalf("n=3: candidates = %+v", out.Candidates)
	}

	// A bead past the answer is not screened against the beads in it.
	out, err = intent.Next(bg, a.env, intent.NextOpts{N: 1, AvoidConflicts: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := workable(out); !slices.Equal(got, []string{"x-1"}) || out.ExcludedCount != 2 {
		t.Fatalf("n=1: workable = %v, excluded_count = %d, want [x-1] and only the claim's x-2 and x-6", got, out.ExcludedCount)
	}

	// Without the flag nothing is screened.
	out, err = intent.Next(bg, a.env, intent.NextOpts{N: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := workable(out); len(got) != 7 {
		t.Fatalf("workable without --avoid-conflicts = %v", got)
	}
}

// claimRows gives b's ledger the beads touchRows lists, and its bd ready
// that reply.
func claimRows(bd *fakeBD, rows ...[]string) {
	for _, r := range rows {
		bd.add(r[0])
	}
	bd.ready = touchRows(rows...)
}

// claim --next --avoid-conflicts skips a candidate a live claim's paths
// overlap; without the flag it takes it.
func TestClaimNextAvoidConflicts(t *testing.T) {
	for _, avoid := range []bool{true, false} {
		remote := bareRemote(t)
		bdA, bdB := newBD(), newBD()
		bdA.add("x-busy").Labels = []string{"touches:bops/"}
		a, b := client(t, remote, "A", bdA), client(t, remote, "B", bdB)
		mustClaim(t, a, "x-busy")
		claimRows(bdB, []string{"x-busy", "bops/"}, []string{"x-1", "bops/x.go"}, []string{"x-2", "docs/"})
		b.env.ClaimSeed = func() uint64 { return 0 }
		b.env.AvoidConflicts = avoid
		want := "x-2"
		if !avoid {
			want = "x-1"
		}
		out, err := intent.ClaimNext(bg, b.env)
		if err != nil || out.Outcome != intent.OutcomeClaimed || out.ID != want {
			t.Fatalf("avoid=%v: %+v, %v, want %s", avoid, out, err, want)
		}
		if len(out.Skipped) != 0 {
			t.Errorf("avoid=%v: skipped = %+v, want none tried", avoid, out.Skipped)
		}
	}
}

// claim --next takes one bead, so its candidates do not screen each other:
// the per-run rotation still reaches a bead that overlaps an earlier one.
func TestClaimNextAvoidConflictsKeepsTheRotation(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	claimRows(bd, []string{"x-1", "docs/"}, []string{"x-2", "docs/PROCESS.md"})
	a := client(t, remote, "A", bd)
	a.env.ClaimSeed = func() uint64 { return 1 }
	a.env.AvoidConflicts = true
	out, err := intent.ClaimNext(bg, a.env)
	if err != nil || out.Outcome != intent.OutcomeClaimed || out.ID != "x-2" {
		t.Fatalf("seed 1 over two P2 beads starts at the second: %+v, %v", out, err)
	}
}

// After a lost race, claim --next's refreshed list is screened too: the bead
// just taken is now a live claim, and a candidate it overlaps is skipped.
func TestClaimNextAvoidConflictsAfterALostRace(t *testing.T) {
	for _, avoid := range []bool{true, false} {
		remote := bareRemote(t)
		bdA, bdB := newBD(), newBD()
		bdA.add("x-1").Labels = []string{"touches:bops/"}
		a, b := client(t, remote, "A", bdA), client(t, remote, "B", bdB)
		claimRows(bdB, []string{"x-1", "bops/"}, []string{"x-2", "bops/x.go"}, []string{"x-3", "docs/"})
		b.env.ClaimSeed = func() uint64 { return 0 }
		b.env.AvoidConflicts = avoid
		b.git.beforePush = func() { mustClaim(t, a, "x-1") } // runs once
		want := "x-3"
		if !avoid {
			want = "x-2"
		}
		out, err := intent.ClaimNext(bg, b.env)
		if err != nil || out.Outcome != intent.OutcomeClaimed || out.ID != want {
			t.Fatalf("avoid=%v: %+v, %v, want %s", avoid, out, err, want)
		}
		if len(out.Skipped) != 1 || out.Skipped[0].ID != "x-1" || out.Skipped[0].Outcome != intent.OutcomeLost {
			t.Errorf("avoid=%v: skipped = %+v, want only the lost x-1", avoid, out.Skipped)
		}
	}
}

// A lost claim's next_candidate is screened with --avoid-conflicts.
func TestLostClaimNextCandidateAvoidsConflicts(t *testing.T) {
	for _, avoid := range []bool{true, false} {
		remote := bareRemote(t)
		bdA, bdB := newBD(), newBD()
		bdA.add("x-1").Labels = []string{"touches:bops/"}
		a, b := client(t, remote, "A", bdA), client(t, remote, "B", bdB)
		mustClaim(t, a, "x-1")
		claimRows(bdB, []string{"x-1", "bops/"}, []string{"x-2", "bops/x.go"}, []string{"x-3", "docs/"})
		b.env.AvoidConflicts = avoid
		want := "x-3"
		if !avoid {
			want = "x-2"
		}
		out, err := intent.Claim(bg, b.env, "x-1", false)
		if err != nil || out.Outcome != intent.OutcomeLost {
			t.Fatalf("avoid=%v: %+v, %v", avoid, out, err)
		}
		if out.NextCandidate != want {
			t.Errorf("avoid=%v: next_candidate = %q, want %s", avoid, out.NextCandidate, want)
		}
	}
}

// A claim --next that the screen leaves with nothing workable says the
// screen may be why.
func TestClaimNextAvoidConflictsSaysWhyNothingIsWorkable(t *testing.T) {
	remote := bareRemote(t)
	bdA, bdB := newBD(), newBD()
	bdA.add("x-busy").Labels = []string{"touches:bops/"}
	a, b := client(t, remote, "A", bdA), client(t, remote, "B", bdB)
	mustClaim(t, a, "x-busy")
	claimRows(bdB, []string{"x-busy", "bops/"}, []string{"x-1", "bops/x.go"})
	b.env.AvoidConflicts = true
	out, err := intent.ClaimNext(bg, b.env)
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "--avoid-conflicts may have left some out") {
		t.Fatalf("%+v, %v", out, err)
	}
}

// A candidate the screen drops does not screen later ones: only those still
// workable count as earlier.
func TestNextAvoidConflictsADroppedCandidateScreensNothing(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	a := client(t, remote, "A", bd)
	bd.ready = touchRows([]string{"x-1", "a/"}, []string{"x-2", "a/b/", "c/"}, []string{"x-3", "c/d.go"})
	out, err := intent.Next(bg, a.env, intent.NextOpts{N: 2, AvoidConflicts: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := workable(out); !slices.Equal(got, []string{"x-1", "x-3"}) || out.ExcludedCount != 1 {
		t.Fatalf("workable = %v, excluded_count = %d, want [x-1 x-3] and 1", got, out.ExcludedCount)
	}
}

// A refresh that screens the rest out after a lost race says so too: the bead
// just lost is now a live claim, and the one overlapping it leaves next.
func TestClaimNextAvoidConflictsSaysWhyTheRestLeft(t *testing.T) {
	remote := bareRemote(t)
	bdA, bdB := newBD(), newBD()
	bdA.add("x-1").Labels = []string{"touches:bops/"}
	a, b := client(t, remote, "A", bdA), client(t, remote, "B", bdB)
	claimRows(bdB, []string{"x-1", "bops/"}, []string{"x-2", "bops/x.go"})
	b.env.ClaimSeed = func() uint64 { return 0 }
	b.env.AvoidConflicts = true
	b.git.beforePush = func() { mustClaim(t, a, "x-1") }
	out, err := intent.ClaimNext(bg, b.env)
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "skipped 1 of the 2") || !strings.Contains(out.Reason, "--avoid-conflicts may have left some out") {
		t.Fatalf("%+v, %v", out, err)
	}
}
