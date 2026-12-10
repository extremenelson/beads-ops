package runstate

import (
	"fmt"
	"sync"
	"testing"
)

// Several bops processes of one clone, each in its own worktree, write run
// state at once: a loop's agents and the orchestrator's land and release
// (bops-3x8l). Every write takes the clone's lock and re-reads the file
// under it, so no process's save can drop another run's hold. Each goroutine
// here is a Store of its own, as a process is: they share only the files.
func TestConcurrentSavesNeverDropAnotherRunsHold(t *testing.T) {
	root, _ := repo(t)
	const workers, beads = 4, 12
	dirs := []string{root}
	for i := 1; i < workers; i++ {
		dirs = append(dirs, worktree(t, root, fmt.Sprintf("wt%d", i)))
	}
	var wg sync.WaitGroup
	runs := make([]string, workers)
	for w := range dirs {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			// Each process opens its own view first, as a command does, and
			// keeps it while the others write.
			s, err := Open(dirs[w], Read)
			if err != nil {
				t.Error(err)
				return
			}
			runs[w] = s.Run().ID
			for b := 0; b < beads; b++ {
				id := fmt.Sprintf("bd-w%d-b%d", w, b)
				sha := fmt.Sprintf("sha-%d-%d", w, b)
				if err := s.Intend(id, sha); err != nil {
					t.Error(err)
					return
				}
				if err := s.Confirm(id, sha); err != nil {
					t.Error(err)
					return
				}
				if err := s.SetLedgerPending(id, b%2 == 0); err != nil {
					t.Error(err)
					return
				}
				// A bead of its own that it lands and gives up, as the
				// orchestrator's land and release do beside the agents.
				gone := id + "-gone"
				if err := s.Intend(gone, "g"+sha); err != nil {
					t.Error(err)
					return
				}
				if err := s.Drop(gone); err != nil {
					t.Error(err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	final := open(t, root, Read)
	for w := range dirs {
		var held *Run
		for _, r := range final.st.Runs {
			if r.ID == runs[w] {
				held = r
			}
		}
		if held == nil {
			t.Fatalf("worktree %d: its run %s is gone from the state file", w, runs[w])
		}
		for b := 0; b < beads; b++ {
			id := fmt.Sprintf("bd-w%d-b%d", w, b)
			e, ok := held.Held[id]
			if !ok {
				t.Errorf("run %s lost its hold of %s: a concurrent save dropped it", runs[w], id)
				continue
			}
			if e.SHA != fmt.Sprintf("sha-%d-%d", w, b) || e.Phase != PhaseHeld {
				t.Errorf("hold of %s = %+v; want it confirmed at its sha", id, e)
			}
		}
	}
}

// A process that opened its view before another run took a hold, and writes
// afterwards, leaves that hold in the file: the write re-reads under the lock
// and does not write the stale view back.
func TestSaveFromAStaleViewKeepsAHoldAnotherRunTookSince(t *testing.T) {
	root, _ := repo(t)
	wt := worktree(t, root, "wt")
	old := open(t, root, Read) // its view has no hold
	if err := old.Intend("bd-own", "o1"); err != nil {
		t.Fatal(err)
	}
	if err := old.Confirm("bd-own", "o1"); err != nil {
		t.Fatal(err)
	}
	other := open(t, wt, Read)
	if err := other.Intend("bd-other", "x1"); err != nil {
		t.Fatal(err)
	}
	if err := other.Confirm("bd-other", "x1"); err != nil {
		t.Fatal(err)
	}
	// old's view still has no sight of bd-other; each of these writes the file.
	if err := old.SetLedgerPending("bd-own", true); err != nil {
		t.Fatal(err)
	}
	if err := old.Drop("bd-nothing"); err != nil {
		t.Fatal(err)
	}
	if err := old.DropOf(old.Run().ID, "bd-nothing"); err != nil {
		t.Fatal(err)
	}
	fresh := open(t, wt, Read)
	if e, ok := fresh.Run().Held["bd-other"]; !ok || e.SHA != "x1" {
		t.Errorf("the other run's hold = %+v, %v; want it kept at x1", e, ok)
	}
	if _, ok := fresh.st.Runs[old.key].Held["bd-own"]; !ok {
		t.Error("the writing run lost its own hold")
	}
}
