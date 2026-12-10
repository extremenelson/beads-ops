package runstate

import "testing"

// twoHolds is a clone whose runs a and b both hold x-1, a's as ea and b's
// as eb, and a Store m of a third worktree that holds nothing. Worktree a
// sorts first, so a lookup by bead id alone meets a's hold.
func twoHolds(t *testing.T, ea, eb Entry) (m *Store, runA, runB string) {
	t.Helper()
	root, _ := repo(t)
	for _, h := range []struct {
		wt string
		e  Entry
		id *string
	}{{"a", ea, &runA}, {"b", eb, &runB}} {
		w := open(t, worktree(t, root, h.wt), Write)
		w.Run().put("x-1", h.e)
		if err := w.Save(); err != nil {
			t.Fatal(err)
		}
		*h.id = w.Run().ID
		w.Close()
	}
	return open(t, worktree(t, root, "c"), Read), runA, runB
}

// heldBy is each run's hold of x-1 in the clone of s, as the file has it.
func heldBy(t *testing.T, s *Store) map[string]Entry {
	t.Helper()
	if err := s.Refresh(); err != nil {
		t.Fatal(err)
	}
	out := map[string]Entry{}
	for _, h := range s.Holds() {
		out[h.Run] = h.Entry
	}
	return out
}

// While x-1 is pinned to run b, every journal call on it acts on b's hold,
// though a's sorts first; unpinned, they go back to a's (bops-1005).
func TestPinActsOnThePinnedRunsHold(t *testing.T) {
	m, runA, runB := twoHolds(t, Entry{Phase: PhaseHeld, SHA: "aaa"}, Entry{Phase: PhaseHeld, SHA: "bbb"})
	if e, _ := m.Entry("x-1"); e.SHA != "aaa" || m.HolderRun("x-1") != runA {
		t.Fatalf("unpinned: %+v, %s; want a's hold", e, m.HolderRun("x-1"))
	}
	unpin := m.Pin(runB, "x-1")
	if e, _ := m.Entry("x-1"); e.SHA != "bbb" || m.HolderRun("x-1") != runB {
		t.Fatalf("pinned: %+v, %s; want b's hold", e, m.HolderRun("x-1"))
	}
	if err := m.Intend("x-1", "ccc"); err != nil {
		t.Fatal(err)
	}
	if err := m.Confirm("x-1", "ccc"); err != nil {
		t.Fatal(err)
	}
	if err := m.IntendDelete("x-1", "ccc"); err != nil {
		t.Fatal(err)
	}
	h := heldBy(t, m)
	if h[runA] != (Entry{Phase: PhaseHeld, SHA: "aaa"}) {
		t.Errorf("a's hold = %+v; want it untouched", h[runA])
	}
	if b := h[runB]; b.SHA != "ccc" || !b.DeleteOwn(runB) {
		t.Errorf("b's hold = %+v; want it at ccc, its delete recorded as its own", b)
	}
	unpin()
	if e, _ := m.Entry("x-1"); e.SHA != "aaa" {
		t.Errorf("after unpin: %+v; want a's hold again", e)
	}
}

// A delete leased on a sha one run's hold only intends, while another's is
// confirmed there, marks the one confirmed there (bops-1005).
func TestIntendDeleteMarksTheHoldConfirmedAtItsSHA(t *testing.T) {
	m, runA, runB := twoHolds(t, Entry{Phase: PhaseHeld, SHA: "old", Intended: "sss"}, Entry{Phase: PhaseHeld, SHA: "sss"})
	if err := m.IntendDelete("x-1", "sss"); err != nil {
		t.Fatal(err)
	}
	h := heldBy(t, m)
	if h[runA].DeletePending {
		t.Errorf("a's hold = %+v; it only intends sss", h[runA])
	}
	if b := h[runB]; !b.DeletePending || b.DeleteRun != runB || b.DeleteSHA != "sss" {
		t.Errorf("b's hold = %+v; want it marked, recorded at sss", b)
	}
}

// Abandoning a write that lost clears only the hold intending that write,
// never another write journalled on the same hold since (bops-1005).
func TestAbandonAtLeavesAnotherWriteInFlight(t *testing.T) {
	m, runA, runB := twoHolds(t, Entry{Phase: PhaseHeld, SHA: "aaa", Intended: "sib"}, Entry{Phase: PhasePushing, Intended: "bbb"})
	if err := m.AbandonAt("x-1", "mine"); err != nil {
		t.Fatal(err)
	}
	if h := heldBy(t, m); h[runA].Intended != "sib" || h[runB].Intended != "bbb" {
		t.Fatalf("holds = %+v; want both writes in flight kept", h)
	}
	if err := m.AbandonAt("x-1", "bbb"); err != nil {
		t.Fatal(err)
	}
	h := heldBy(t, m)
	if _, ok := h[runB]; ok || h[runA].Intended != "sib" {
		t.Fatalf("holds = %+v; want b's pushing hold gone, a's write kept", h)
	}
	if err := m.AbandonAt("x-1", "sib"); err != nil {
		t.Fatal(err)
	}
	if a := heldBy(t, m)[runA]; a.Intended != "" || a.SHA != "aaa" {
		t.Fatalf("a's hold = %+v; want its write abandoned, at aaa", a)
	}
}

// While x-1 is pinned, abandoning a write acts on the pinned run's hold
// only: another run's write of that sha is not the pinned hold's to clear.
func TestAbandonAtStaysOnThePinnedRunsHold(t *testing.T) {
	m, runA, runB := twoHolds(t, Entry{Phase: PhaseHeld, SHA: "aaa", Intended: "sib"}, Entry{Phase: PhaseHeld, SHA: "bbb"})
	unpin := m.Pin(runB, "x-1")
	if err := m.AbandonAt("x-1", "sib"); err != nil {
		t.Fatal(err)
	}
	if h := heldBy(t, m); h[runA].Intended != "sib" || h[runB].SHA != "bbb" {
		t.Fatalf("holds = %+v; want a's write kept while b is pinned", h)
	}
	unpin()
	if err := m.AbandonAt("x-1", "sib"); err != nil {
		t.Fatal(err)
	}
	if a := heldBy(t, m)[runA]; a.Intended != "" {
		t.Fatalf("a's hold = %+v; want its write abandoned once unpinned", a)
	}
}

// A release other than done records the hold's own run and sha with
// release_pending, on the pinned run's hold; the record is the hold's own
// only there, and clearing an unrecorded one takes the record with the flag.
func TestReleasePendingRecordIsTheHoldsOwn(t *testing.T) {
	m, runA, runB := twoHolds(t, Entry{Phase: PhaseHeld, SHA: "aaa"}, Entry{Phase: PhaseHeld, SHA: "bbb"})
	unpin := m.Pin(runB, "x-1")
	if err := m.SetReleasePendingOf("", "x-1", true); err != nil {
		t.Fatal(err)
	}
	unpin()
	h := heldBy(t, m)
	if h[runA].ReleasePending {
		t.Errorf("a's hold = %+v; want it unmarked", h[runA])
	}
	b := h[runB]
	if !b.ReleaseOwn(runB) || b.ReleaseRun != runB || b.ReleaseSHA != "bbb" || b.ReleaseOp != "" {
		t.Fatalf("b's hold = %+v; want release pending recorded as b's at bbb", b)
	}
	if b.ReleaseOwn(runA) {
		t.Error("b's record is not a's")
	}
	if (Entry{ReleasePending: true, SHA: "ccc", ReleaseRun: runB, ReleaseSHA: "bbb"}).ReleaseOwn(runB) {
		t.Error("a record at another sha is stale")
	}
	if err := m.ClearReleasePendingOf(runB, "x-1"); err != nil {
		t.Fatal(err)
	}
	if b := heldBy(t, m)[runB]; b.ReleasePending || b.ReleaseRun != "" || b.ReleaseSHA != "" || !b.LedgerPending {
		t.Errorf("b's hold = %+v; want the flag and its record cleared, the claim's display owed again", b)
	}
}

// A delete record is the hold's own only at the sha it was made at: a
// confirmed write clears it with delete_pending, and a record a bops that
// does not know it keeps past a later write is stale.
func TestDeleteRecordIsTiedToTheHoldsSHA(t *testing.T) {
	if (Entry{DeletePending: true, SHA: "aaa"}).DeleteOwn("r") {
		t.Error("an unrecorded delete is not the hold's own")
	}
	if (Entry{DeletePending: true, SHA: "bbb", DeleteRun: "r", DeleteSHA: "aaa"}).DeleteOwn("r") {
		t.Error("a record at another sha is stale")
	}
	if (Entry{DeletePending: true, SHA: "aaa", DeleteRun: "q", DeleteSHA: "aaa"}).DeleteOwn("r") {
		t.Error("a record naming another run is not this hold's")
	}
	m, runA, _ := twoHolds(t, Entry{Phase: PhaseHeld, SHA: "aaa"}, Entry{Phase: PhaseHeld, SHA: "bbb"})
	if err := m.IntendDelete("x-1", "aaa"); err != nil {
		t.Fatal(err)
	}
	defer m.Pin(runA, "x-1")()
	if err := m.Confirm("x-1", "ddd"); err != nil {
		t.Fatal(err)
	}
	if a := heldBy(t, m)[runA]; a.DeletePending || a.DeleteRun != "" || a.DeleteSHA != "" {
		t.Errorf("a's hold = %+v; want the delete and its record cleared", a)
	}
}
