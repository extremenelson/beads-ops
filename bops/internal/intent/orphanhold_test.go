package intent_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// orphanWarning is the sync warning naming id as a hold on this machine whose
// claim ref and ledger display agree and which this clone's run state does not
// have, or "".
func orphanWarning(out *intent.SyncOut, id string) string {
	for _, w := range out.Warnings {
		if strings.HasPrefix(w, id+": ") && strings.Contains(w, "no record") {
			return w
		}
	}
	return ""
}

// A hold the claim ref and the ledger both name for a run on this machine, with
// nothing for it in this clone's run state, is reported by sync: the state a
// lost update to state.json leaves (bops-3x8l), in which land, release and
// claim --resume all refuse and stranded_holds names nothing.
func TestSyncReportsAHoldOfThisMachineThatRunStateLost(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	if err := a.store.Drop("x-1"); err != nil { // the hold state.json lost
		t.Fatal(err)
	}
	if err := a.store.Refresh(); err != nil {
		t.Fatal(err)
	}
	if _, held := a.env.Run.Held["x-1"]; held {
		t.Fatal("A still journals the hold")
	}

	out, err := intent.Sync(bg, a.env, true)
	if err != nil {
		t.Fatal(err)
	}
	w := orphanWarning(out, "x-1")
	if w == "" {
		t.Fatalf("sync warnings %q; want one naming x-1 as a hold run state has no record of", out.Warnings)
	}
	for _, want := range []string{"run A", "claim --force"} {
		if !strings.Contains(w, want) {
			t.Errorf("warning %q does not say %q", w, want)
		}
	}
	if ref, _ := a.env.Lock.Read(bg, "x-1"); ref == nil || ref.Run != "A" {
		t.Errorf("ref = %+v; sync only reports, so it stays A's", ref)
	}
}

// A sibling worktree of the clone claims a bead after this run opened its run
// state: the hold is in state.json by the time the check runs, so it is not
// reported, though this run's view of the file was read before it.
func TestSyncDoesNotReportASiblingsHoldTakenAfterItOpenedRunState(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	n := rigAt(t, wt, "N", bd)
	mustClaim(t, n, "x-2") // after A's store was read

	out, err := intent.Sync(bg, a.env, true)
	if err != nil {
		t.Fatal(err)
	}
	if w := orphanWarning(out, "x-2"); w != "" {
		t.Errorf("sync warned of a sibling's live hold: %q", w)
	}
}

// A hold run state has is never reported, nor is a claim of another machine,
// nor a bead the ledger does not show claimed by that run.
func TestSyncDoesNotReportHoldsThatAreNotOrphans(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-mine")
	bd.add("x-far")
	bd.add("x-open")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-mine")

	bdFar := newBD()
	bdFar.add("x-far")
	far := clientOn(t, remote, "F", bdFar, "far-machine")
	mustClaim(t, far, "x-far")

	// A claim on this machine whose display the ledger does not show.
	t.Setenv("BOPS_MACHINE", "") // clientOn named another machine; G is on A's
	gone := client(t, remote, "G", newBD())
	gone.bd.add("x-open")
	mustClaim(t, gone, "x-open")
	if err := gone.store.Drop("x-open"); err != nil {
		t.Fatal(err)
	}
	bd.beads["x-open"].Status, bd.beads["x-open"].Labels = "open", nil

	// Each case passes on the one condition it names: the ref is there, held.
	for id, machine := range map[string]string{"x-far": "far-machine", "x-open": "box"} {
		if ref, _ := a.env.Lock.Read(bg, id); ref == nil || ref.State != lock.StateHeld || ref.Machine != machine {
			t.Fatalf("ref of %s = %+v; want held on %s", id, ref, machine)
		}
	}

	out, err := intent.Sync(bg, a.env, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"x-mine", "x-far", "x-open"} {
		if w := orphanWarning(out, id); w != "" {
			t.Errorf("sync warned of %s: %q", id, w)
		}
	}
}
