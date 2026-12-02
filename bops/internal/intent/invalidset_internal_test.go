package intent

import (
	"fmt"
	"slices"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// Each kind has its own cap: junk refs past the refs' cap cannot hide the
// beads, a bead whose id a capped ref also names is listed with the beads
// (seen as both), and a second read of the same refs (as gc makes) adds no
// warning and counts no id twice.
func TestInvalidSetCapsEachKindApart(t *testing.T) {
	s := newCappedInvalidSet()
	var warnings []string
	ref := func(k int) string { return fmt.Sprintf("r;%02d", k) }
	for range 2 { // gc reads the refs twice into one set
		for k := range InvalidIDsMax + 3 {
			s.add(&warnings, ref(k), SeenRef)
		}
	}
	shared := ref(InvalidIDsMax + 1) // a ref past the cap that names a bead too
	s.add(&warnings, shared, SeenLedger)
	for k := range InvalidIDsMax + 2 {
		s.add(&warnings, fmt.Sprintf("b;%02d", k), SeenLedger)
	}
	list := s.list()
	if got, want := len(list), 2*InvalidIDsMax; got != want {
		t.Fatalf("listed %d, want %d: %+v", got, want, list)
	}
	// Max+3 refs (the shared id among them, counted once) and Max+2 beads.
	if got, want := s.total(), InvalidIDsMax+3+InvalidIDsMax+2; got != want {
		t.Errorf("total %d, want %d", got, want)
	}
	k := slices.IndexFunc(list, func(i InvalidID) bool { return i.ID == lock.ShowID(shared) })
	if k < 0 || !slices.Equal(list[k].Seen, []string{SeenRef, SeenLedger}) {
		t.Errorf("shared id: %+v", list)
	}
	if slices.ContainsFunc(list, func(i InvalidID) bool { return i.ID == lock.ShowID(ref(InvalidIDsMax)) }) {
		t.Errorf("a ref past the cap that names no bead is listed: %+v", list)
	}
	capped, per := 0, 0
	for _, w := range warnings {
		if w == InvalidIDsCapped {
			capped++
		} else {
			per++
		}
	}
	if capped != 1 || per != len(list) {
		t.Errorf("%d cap warnings and %d per-id warnings for %d listed: %q", capped, per, len(list), warnings)
	}
}

// newInvalidSet, which sweep uses, still lists and warns about every id.
func TestInvalidSetUncappedListsEvery(t *testing.T) {
	s := newInvalidSet()
	var warnings []string
	for k := range InvalidIDsMax + 5 {
		s.add(&warnings, fmt.Sprintf("b;%02d", k), SeenLedger)
	}
	if n := len(s.list()); n != InvalidIDsMax+5 || s.total() != n || len(warnings) != n || slices.Contains(warnings, InvalidIDsCapped) {
		t.Errorf("listed %d, total %d, warnings %q", n, s.total(), warnings)
	}
}
