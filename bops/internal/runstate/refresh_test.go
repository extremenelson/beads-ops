package runstate

import "testing"

// pendingHold returns a store holding x-1 at aaa, given away as kind says: a
// release pending its ledger push, or a delete pending.
func pendingHold(t *testing.T, kind string) *Store {
	t.Helper()
	root, _ := repo(t)
	s := open(t, root, Read)
	if err := s.Confirm("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	switch kind {
	case "release":
		if err := s.SetReleasePending("x-1", true); err != nil {
			t.Fatal(err)
		}
	case "delete":
		if err := s.IntendDelete("x-1", "aaa"); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// A refresh of a given hold's ref, once confirmed, keeps the hold given away
// and moves its records to the new sha (bops-7dvh).
func TestConfirmOfARefreshKeepsAGivenHoldAndMovesItsRecords(t *testing.T) {
	for _, kind := range []string{"release", "delete"} {
		t.Run(kind, func(t *testing.T) {
			s := pendingHold(t, kind)
			if err := s.IntendRefresh("x-1", "bbb"); err != nil {
				t.Fatal(err)
			}
			if e, _ := s.Entry("x-1"); !e.Refreshing || e.Intended != "bbb" {
				t.Fatalf("in flight: %+v", e)
			}
			if err := s.Confirm("x-1", "bbb"); err != nil {
				t.Fatal(err)
			}
			e, ok := s.Entry("x-1")
			if !ok || e.SHA != "bbb" || e.Intended != "" || e.Refreshing || !e.Given() {
				t.Fatalf("after confirm: %+v, %v", e, ok)
			}
			if kind == "release" && (!e.ReleasePending || e.ReleaseSHA != "bbb") {
				t.Errorf("release record = %+v; want pending at bbb", e)
			}
			if kind == "delete" && (!e.DeletePending || e.DeleteSHA != "bbb") {
				t.Errorf("delete record = %+v; want pending at bbb", e)
			}
		})
	}
}

// A refresh that did not land (the ref still at the old sha) is abandoned:
// the hold stays given away at the old sha, with nothing in flight.
func TestAbandonOfARefreshKeepsAGivenHoldAtItsSha(t *testing.T) {
	for _, kind := range []string{"release", "delete"} {
		t.Run(kind, func(t *testing.T) {
			s := pendingHold(t, kind)
			if err := s.IntendRefresh("x-1", "bbb"); err != nil {
				t.Fatal(err)
			}
			if err := s.AbandonAt("x-1", "bbb"); err != nil {
				t.Fatal(err)
			}
			e, ok := s.Entry("x-1")
			if !ok || e.SHA != "aaa" || e.Intended != "" || e.Refreshing || !e.Given() {
				t.Fatalf("after abandon: %+v, %v", e, ok)
			}
		})
	}
}

// A plain write over a refresh in flight is not a refresh: it clears the mark.
func TestIntendOverARefreshClearsTheMark(t *testing.T) {
	for _, kind := range []string{"release", "delete"} {
		t.Run(kind, func(t *testing.T) {
			s := pendingHold(t, kind)
			if err := s.IntendRefresh("x-1", "bbb"); err != nil {
				t.Fatal(err)
			}
			if err := s.Intend("x-1", "ccc"); err != nil {
				t.Fatal(err)
			}
			if e, _ := s.Entry("x-1"); e.Refreshing || e.Intended != "ccc" {
				t.Fatalf("after intend: %+v", e)
			}
		})
	}
}

// A hold that is not given away takes IntendRefresh as an ordinary write: it
// is not marked refreshing, and its confirm is a claim's.
func TestIntendRefreshOnAHoldNotGivenIsOrdinary(t *testing.T) {
	s := pendingHold(t, "")
	if err := s.IntendRefresh("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-1"); e.Refreshing {
		t.Fatalf("a live hold marked refreshing: %+v", e)
	}
	if err := s.Confirm("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.Entry("x-1"); e.SHA != "bbb" || e.Given() || e.Refreshing {
		t.Fatalf("after confirm: %+v", e)
	}
}
