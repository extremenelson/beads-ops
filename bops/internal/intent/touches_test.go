package intent_test

import (
	"context"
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

// claimRows gives b's ledger the beads touchRows lists, with their paths,
// and its bd ready that reply.
func claimRows(bd *fakeBD, rows ...[]string) {
	for _, r := range rows {
		n := bd.add(r[0])
		for _, p := range r[1:] {
			n.Labels = append(n.Labels, "touches:"+p)
		}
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

// overlapWarnings is the claim overlap warnings in ws.
func overlapWarnings(ws []string) []string {
	var out []string
	for _, w := range ws {
		if strings.HasPrefix(w, "claimed ") && strings.HasSuffix(w, "(--avoid-conflicts warns, never refuses)") {
			out = append(out, w)
		}
	}
	return out
}

// A plain claim <id> --avoid-conflicts screens the named bead itself: it is
// claimed anyway, and warns on each live claim it overlaps, stale ones
// marked. Without the flag nothing is checked.
func TestClaimByIDAvoidConflictsWarns(t *testing.T) {
	for _, avoid := range []bool{true, false} {
		remote := bareRemote(t)
		bd := newBD()
		bd.add("x-busy").Labels = []string{"touches:bops/"}
		bd.add("x-docs").Labels = []string{"touches:docs/a.md"}
		bd.add("x-other").Labels = []string{"touches:web/"}
		bd.add("x-1").Labels = []string{"touches:bops/x.go", "touches:docs/"}
		a, c := client(t, remote, "A", bd), client(t, remote, "C", bd)
		mustClaim(t, a, "x-busy")
		mustClaim(t, c, "x-docs")
		mustClaim(t, c, "x-other")
		b := client(t, remote, "B", bd)
		b.env.AvoidConflicts = avoid
		at := time.Now().UTC().Add(3 * time.Hour)
		b.env.Now = func() time.Time { return at }
		out := mustClaim(t, b, "x-1")
		got := overlapWarnings(out.Warnings)
		if !avoid {
			if len(got) != 0 {
				t.Errorf("without the flag: warnings = %q", got)
			}
			continue
		}
		want := []string{
			"claimed x-1, but touches: bops/x.go overlaps bops/ of claimed x-busy (stale, still counted; see bops stale) (--avoid-conflicts warns, never refuses)",
			"claimed x-1, but touches: docs/ overlaps docs/a.md of claimed x-docs (stale, still counted; see bops stale) (--avoid-conflicts warns, never refuses)",
		}
		if !slices.Equal(got, want) {
			t.Errorf("warnings = %q, want %q", out.Warnings, want)
		}
	}
}

// A claim whose bead declares no path reads nothing more after it.
func TestClaimAvoidConflictsWithNoPathsReadsNothing(t *testing.T) {
	remote := bareRemote(t)
	bd := newBD()
	bd.add("x-busy").Labels = []string{"touches:*"}
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-busy")
	b := client(t, remote, "B", bd)
	b.env.AvoidConflicts = true
	lists := bd.count("list")
	out := mustClaim(t, b, "x-1")
	if got := overlapWarnings(out.Warnings); len(got) != 0 {
		t.Errorf("warnings = %q", got)
	}
	if bd.count("list") != lists {
		t.Errorf("listed in-progress beads after claiming a bead with no paths")
	}
}

// Two runs racing: B's next ran before A's claim landed, so B's screen
// passed x-2, which overlaps A's x-1. After B's claim the refs are re-read
// and B warns, though its ledger still shows x-1 open.
func TestClaimNextAvoidConflictsWarnsOnARacingClaim(t *testing.T) {
	remote := bareRemote(t)
	bdA, bdB := newBD(), newBD()
	bdA.add("x-1").Labels = []string{"touches:bops/"}
	a, b := client(t, remote, "A", bdA), client(t, remote, "B", bdB)
	claimRows(bdB, []string{"x-2", "bops/x.go"})
	bdB.add("x-1").Labels = []string{"touches:bops/"} // open in B's ledger, not in its ready reply
	b.env.AvoidConflicts = true
	b.git.beforePush = func() { mustClaim(t, a, "x-1") } // A wins x-1 while B claims x-2
	out, err := intent.ClaimNext(bg, b.env)
	if err != nil || out.Outcome != intent.OutcomeClaimed || out.ID != "x-2" {
		t.Fatalf("%+v, %v, want x-2 claimed", out, err)
	}
	want := []string{"claimed x-2, but touches: bops/x.go overlaps bops/ of claimed x-1 (--avoid-conflicts warns, never refuses)"}
	if got := overlapWarnings(out.Warnings); !slices.Equal(got, want) {
		t.Errorf("warnings = %q, want %q", out.Warnings, want)
	}
}

// When the claim refs cannot be fetched after the claim, the check says so
// and uses the last copy; the claim stands.
func TestClaimAvoidConflictsWarnsWhenTheFetchFails(t *testing.T) {
	remote := bareRemote(t)
	bd := newBD()
	bd.add("x-busy").Labels = []string{"touches:bops/"}
	bd.add("x-1").Labels = []string{"touches:bops/x.go"}
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-busy")
	b := client(t, remote, "B", bd)
	b.env.AvoidConflicts = true
	bd.fail = func(args []string) error {
		if args[0] == "update" { // the claim's last remote step is behind it
			b.git.offline = true
		}
		return nil
	}
	out := mustClaim(t, b, "x-1")
	if !strings.Contains(strings.Join(out.Warnings, ";"), "touches overlap check after the claim: claim refs not refreshed") {
		t.Errorf("warnings = %q", out.Warnings)
	}
	if got := overlapWarnings(out.Warnings); len(got) != 1 {
		t.Errorf("overlap warnings = %q, want the ledger's x-busy", got)
	}
}

// next --pending: the beads an orchestrator dispatched but whose claims have
// not landed screen candidates as live claims do, and are not offered.
func TestNextAvoidConflictsPending(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	a := client(t, remote, "A", bd)
	bd.add("x-gone").Labels = []string{"touches:web/"} // in neither list: read with bd show
	bd.ready = touchRows(
		[]string{"x-1", "bops/"},
		[]string{"x-2", "bops/x.go"},
		[]string{"x-3", "docs/"},
		[]string{"x-4", "web/app.ts"},
		[]string{"x-5"},
	)
	out, err := intent.Next(bg, a.env, intent.NextOpts{N: 10, IncludeUnworkable: true, AvoidConflicts: true, Pending: []string{"x-1", "x-gone", "x-nope"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := workable(out); !slices.Equal(got, []string{"x-3", "x-5"}) {
		t.Fatalf("workable = %v, want [x-3 x-5]", got)
	}
	if c := candidate(out, "x-1"); c == nil || !slices.Equal(c.WhyNot, []string{"pending: named in --pending"}) {
		t.Errorf("x-1: %+v", c)
	}
	if c := candidate(out, "x-2"); c == nil || !slices.Equal(c.WhyNot, []string{"touches: bops/x.go overlaps bops/ of pending x-1"}) {
		t.Errorf("x-2: %+v", c)
	}
	if c := candidate(out, "x-4"); c == nil || !slices.Equal(c.WhyNot, []string{"touches: web/app.ts overlaps web/ of pending x-gone"}) {
		t.Errorf("x-4: %+v", c)
	}
	if out.ExcludedCount != 3 {
		t.Errorf("excluded_count = %d, want 3", out.ExcludedCount)
	}
	if !slices.Contains(out.Warnings, "pending x-nope not screened: no bead x-nope") {
		t.Errorf("warnings = %q", out.Warnings)
	}

	// Without --avoid-conflicts --pending is ignored.
	out, err = intent.Next(bg, a.env, intent.NextOpts{N: 10, Pending: []string{"x-1"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := workable(out); len(got) != 5 {
		t.Errorf("workable without --avoid-conflicts = %v", got)
	}
}

// A pending bead claimed since counts once, as the live claim it now is; a
// pending one that covers the whole repo is named in warnings.
func TestNextAvoidConflictsPendingClaimedSinceAndWholeRepo(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-busy").Labels = []string{"touches:bops/"}
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-busy")
	b := client(t, remote, "B", bd)
	bd.ready = touchRows([]string{"x-all", "*"}, []string{"x-1", "bops/x.go"}, []string{"x-2"})
	out, err := intent.Next(bg, b.env, intent.NextOpts{N: 10, IncludeUnworkable: true, AvoidConflicts: true, Pending: []string{"x-busy", "x-all"}})
	if err != nil {
		t.Fatal(err)
	}
	if c := candidate(out, "x-1"); c == nil || !slices.Equal(c.WhyNot, []string{"touches: bops/x.go overlaps bops/ of claimed x-busy"}) {
		t.Errorf("x-1: %+v", c)
	}
	if !slices.Contains(out.Warnings, "touches:* of pending x-all covers the whole repo, so --avoid-conflicts leaves out every candidate that declares touches:") {
		t.Errorf("warnings = %q", out.Warnings)
	}
	if got := workable(out); !slices.Equal(got, []string{"x-2"}) {
		t.Errorf("workable = %v, want [x-2]", got)
	}
}

// A bd that cannot show the pending beads leaves them unscreened, named in
// a warning; next still answers.
func TestNextAvoidConflictsPendingShowFails(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	a := client(t, remote, "A", bd)
	bd.ready = touchRows([]string{"x-1", "bops/"})
	bd.fail = func(args []string) error {
		if args[0] == "show" {
			return fmt.Errorf("show down")
		}
		return nil
	}
	out, err := intent.Next(bg, a.env, intent.NextOpts{N: 10, AvoidConflicts: true, Pending: []string{"x-p", "x-q"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(out.Warnings, "pending x-p, x-q not screened: show down") || !slices.Equal(workable(out), []string{"x-1"}) {
		t.Errorf("%+v", out)
	}
}

// A post-claim read that fails only warns: the claim stands.
func TestClaimAvoidConflictsWarnsWhenAReadFails(t *testing.T) {
	for _, tc := range []struct{ fail, want string }{
		{"show", "touches overlap check after the claim: not run: show down"},
		{"list", "touches overlap check after the claim: in-progress list not read, so only claim refs are seen: list down"},
	} {
		remote := bareRemote(t)
		bd := newBD()
		bd.add("x-1").Labels = []string{"touches:bops/"}
		b := client(t, remote, "B", bd)
		b.env.AvoidConflicts = true
		claimed := false
		bd.fail = func(args []string) error {
			if args[0] == "update" {
				claimed = true
			}
			if claimed && args[0] == tc.fail {
				return fmt.Errorf("%s down", tc.fail)
			}
			return nil
		}
		out := mustClaim(t, b, "x-1")
		if !slices.Contains(out.Warnings, tc.want) {
			t.Errorf("%s: warnings = %q", tc.fail, out.Warnings)
		}
	}
}

// A claim by id that answers held (a rerun after a lost answer) checks too.
func TestClaimAvoidConflictsChecksAHeldRerun(t *testing.T) {
	remote := bareRemote(t)
	bd := newBD()
	bd.add("x-busy").Labels = []string{"touches:bops/"}
	bd.add("x-1").Labels = []string{"touches:bops/x.go"}
	a, b := client(t, remote, "A", bd), client(t, remote, "B", bd)
	mustClaim(t, a, "x-busy")
	mustClaim(t, b, "x-1")
	b.env.AvoidConflicts = true
	out, err := intent.Claim(bg, b.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeHeld {
		t.Fatalf("%+v, %v", out, err)
	}
	if got := overlapWarnings(out.Warnings); len(got) != 1 {
		t.Errorf("warnings = %q, want the overlap with x-busy", out.Warnings)
	}
}

// A claim ref whose name is not a valid bead id never reaches bd.
func TestClaimAvoidConflictsSkipsAnInvalidRefName(t *testing.T) {
	remote := bareRemote(t)
	bd := newBD()
	bd.add("x-busy").Labels = []string{"touches:bops/"}
	bd.add("x-1").Labels = []string{"touches:bops/x.go"}
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-busy")
	// The same held claim commit under a name that is no bead id.
	git(t, remote, "update-ref", "refs/bops/claims/--x", "refs/bops/claims/x-busy")
	b := client(t, remote, "B", bd)
	b.env.AvoidConflicts = true
	mustClaim(t, b, "x-1")
	for _, c := range bd.calls {
		if c[0] == "show" && slices.Contains(c, "--x") {
			t.Fatalf("bd called with a ref name as an argument: %q", c)
		}
	}
}

// Next --pending: an in-progress pending bead is read from the list, a
// closed one screens nothing, and an invalid id is named, never shown.
func TestNextAvoidConflictsPendingFromTheLists(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	a := client(t, remote, "A", bd)
	n := bd.add("x-prog")
	n.Status, n.Labels = "in_progress", []string{"touches:bops/"}
	c := bd.add("x-done")
	c.Status, c.Labels = "closed", []string{"touches:docs/"}
	bd.ready = touchRows([]string{"x-1", "bops/x.go"}, []string{"x-2", "docs/a.md"})
	shows := bd.count("show")
	out, err := intent.Next(bg, a.env, intent.NextOpts{N: 10, IncludeUnworkable: true, AvoidConflicts: true, Pending: []string{"x-prog", "x-done", "-bad"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := workable(out); !slices.Equal(got, []string{"x-2"}) {
		t.Fatalf("workable = %v, want [x-2]", got)
	}
	if c := candidate(out, "x-1"); c == nil || !slices.Equal(c.WhyNot, []string{"touches: bops/x.go overlaps bops/ of pending x-prog"}) {
		t.Errorf("x-1: %+v", c)
	}
	if bd.count("show") != shows+1 {
		t.Errorf("bd show calls = %d, want one for x-done", bd.count("show")-shows)
	}
	if !strings.Contains(strings.Join(out.Warnings, ";"), "not screened: not a valid bead id") {
		t.Errorf("warnings = %q", out.Warnings)
	}
}

// After a claim, a ref-only bead the ledger shows closed is no live claim,
// and a batch bd show that fails (one bead bd cannot find) falls back to one
// show per id, so the others are still screened.
func TestClaimAvoidConflictsRefOnlyClaims(t *testing.T) {
	remote := bareRemote(t)
	bdA, bdB := newBD(), newBD()
	bdA.add("x-done").Labels = []string{"touches:bops/"}
	bdA.add("x-open").Labels = []string{"touches:bops/x.go"}
	bdA.add("x-gone")
	a := client(t, remote, "A", bdA)
	mustClaim(t, a, "x-done")
	mustClaim(t, a, "x-open")
	mustClaim(t, a, "x-gone")
	n := bdB.add("x-done") // closed by hand here; its ref lingers
	n.Status, n.Labels = "closed", []string{"touches:bops/"}
	bdB.add("x-open").Labels = []string{"touches:bops/x.go"} // open here: the ledger lags
	bdB.add("x-1").Labels = []string{"touches:bops/"}
	b := client(t, remote, "B", bdB)
	b.env.AvoidConflicts = true
	bdB.fail = func(args []string) error {
		if args[0] == "show" && len(args) > 3 { // a batch: x-gone is unknown here
			return fmt.Errorf("no issue x-gone")
		}
		if args[0] == "show" && args[1] == "x-gone" {
			return fmt.Errorf("no issues found matching the provided IDs")
		}
		return nil
	}
	out := mustClaim(t, b, "x-1")
	want := []string{"claimed x-1, but touches: bops/ overlaps bops/x.go of claimed x-open (--avoid-conflicts warns, never refuses)"}
	if got := overlapWarnings(out.Warnings); !slices.Equal(got, want) {
		t.Errorf("warnings = %q, want %q", out.Warnings, want)
	}
}

// shortBD answers bd show <short> as bd does, with the bead it resolves to.
type shortBD struct {
	*fakeBD
	short, full string
}

func (b shortBD) Run(ctx context.Context, args ...string) ([]byte, error) {
	if len(args) > 1 && args[0] == "show" && args[1] == b.short {
		args = append([]string{"show", b.full}, args[2:]...)
	}
	return b.fakeBD.Run(ctx, args...)
}

// A short id in --pending (bd resolves one without its prefix) screens and
// leaves out the bead bd names, so it is not offered again.
func TestNextAvoidConflictsPendingShortID(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	a := client(t, remote, "A", bd)
	bd.add("x-10").Labels = []string{"touches:bops/"}
	bd.ready = touchRows([]string{"x-10", "bops/"}, []string{"x-2", "bops/x.go"}, []string{"x-3"})
	a.env.BD = shortBD{bd, "10", "x-10"}
	out, err := intent.Next(bg, a.env, intent.NextOpts{N: 10, IncludeUnworkable: true, AvoidConflicts: true, Pending: []string{"10"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := workable(out); !slices.Equal(got, []string{"x-3"}) {
		t.Fatalf("workable = %v, want [x-3]; warnings %q", got, out.Warnings)
	}
}
