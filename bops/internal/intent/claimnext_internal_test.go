package intent

import (
	"slices"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// spread rotates each tier of equal priority by the seed and never puts a
// lower-priority bead before a higher one; skipped and unworkable beads are
// left out.
func TestSpreadRotatesWithinEachPriority(t *testing.T) {
	cs := []Candidate{
		{ID: "a", Priority: 1, Workable: true},
		{ID: "b", Priority: 1, Workable: true},
		{ID: "c", Priority: 1, Workable: true},
		{ID: "d", Priority: 2, Workable: true},
		{ID: "e", Priority: 2, Workable: true},
		{ID: "f", Priority: 3, Workable: false},
	}
	for _, tc := range []struct {
		seed uint64
		skip []string
		want []string
	}{
		{0, nil, []string{"a", "b", "c", "d", "e"}},
		{1, nil, []string{"b", "c", "a", "e", "d"}},
		{2, nil, []string{"c", "a", "b", "d", "e"}},
		{4, nil, []string{"b", "c", "a", "d", "e"}},
		{1, []string{"a"}, []string{"c", "b", "e", "d"}},
		{1, []string{"a", "b", "c"}, []string{"e", "d"}},
	} {
		skip := map[string]bool{}
		for _, id := range tc.skip {
			skip[id] = true
		}
		if got := spread(cs, skip, tc.seed); !slices.Equal(got, tc.want) {
			t.Errorf("seed %d skip %v: %v, want %v", tc.seed, tc.skip, got, tc.want)
		}
	}
	// A bead whose epic has work in progress stays ahead of its priority's
	// other beads: next ranks it first, and the rotation stays inside each part.
	started := []Candidate{
		{ID: "s1", Priority: 2, Workable: true, active: true},
		{ID: "s2", Priority: 2, Workable: true, active: true},
		{ID: "n1", Priority: 2, Workable: true},
		{ID: "n2", Priority: 2, Workable: true},
		{ID: "n3", Priority: 2, Workable: true},
	}
	if got, want := spread(started, nil, 1), []string{"s2", "s1", "n2", "n3", "n1"}; !slices.Equal(got, want) {
		t.Errorf("started epic: %v, want %v", got, want)
	}
	if got := spread(nil, nil, 7); len(got) != 0 {
		t.Errorf("empty: %v", got)
	}
}

// Without ClaimSeed the seed comes from the run id: the same for a run,
// different between runs.
func TestClaimSeedIsPerRun(t *testing.T) {
	seed := func(run string) uint64 { return (&Env{Run: &runstate.Run{ID: run}}).claimSeed() }
	a, b := "01KA0000000000000000000000", "01KA0000000000000000000001"
	if seed(a) != seed(a) || seed(a) == seed(b) {
		t.Errorf("seeds %d %d %d", seed(a), seed(a), seed(b))
	}
	fixed := &Env{Run: &runstate.Run{ID: a}, ClaimSeed: func() uint64 { return 3 }}
	if fixed.claimSeed() != 3 {
		t.Errorf("ClaimSeed not used: %d", fixed.claimSeed())
	}
}
