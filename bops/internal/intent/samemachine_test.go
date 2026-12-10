package intent_test

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// renamedHost sets a clone up as bops-z6k5 found it: run A, made while the
// machine was named old, claims x-1 in the main checkout; the machine is
// then renamed (macOS's -2/-3 suffix after a name clash), and a worktree of
// the same clone gets run N, recorded under the new name.
func renamedHost(t *testing.T) (a, n *rig) {
	t.Helper()
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	t.Setenv("BOPS_MACHINE", "Alexs-MacBook-Pro.local")
	a = client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	t.Setenv("BOPS_MACHINE", "Alexs-MacBook-Pro-3.local")
	n = rigAt(t, wt, "N", bd)
	if a.env.Run.Machine == n.env.Run.Machine {
		t.Fatalf("both runs recorded machine %q; want the rename between them", a.env.Run.Machine)
	}
	return a, n
}

// A claim ref written under the hostname, before the machine id, is still this
// machine's after the hostname changes, to a second clone on the host: its
// state has no run recorded under the old name, so only the host's own names
// (bops-3y72) tell claim --resume the ref is local.
func TestResumeFromAnotherCloneAfterAHostnameChangeIsRefused(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	old := runstate.OSHostname
	t.Cleanup(func() { runstate.OSHostname = old })
	runstate.OSHostname = func() (string, error) { return "Alexs-MacBook-Pro.local", nil }
	t.Setenv("BOPS_MACHINE", "")
	runstate.MachineID() // the host's names are recorded, as the first bops command does

	t.Setenv("BOPS_MACHINE", "Alexs-MacBook-Pro.local") // a bops before the id wrote the hostname
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")

	t.Setenv("BOPS_MACHINE", "")
	runstate.OSHostname = func() (string, error) { return "Alexs-MacBook-Pro-3.local", nil }
	b := client(t, remote, "B", bd) // another clone: its state knows nothing of run A
	b.env.Run.Machine = runstate.MachineID()
	b.env.Lock.Machine = b.env.Run.Machine
	if b.env.Run.Machine == "Alexs-MacBook-Pro-3.local" || b.env.Run.Machine == "Alexs-MacBook-Pro.local" {
		t.Fatalf("machine = %q; want the id", b.env.Run.Machine)
	}

	out, err := intent.ClaimResume(bg, b.env, "x-1")
	if err != nil || out.Outcome != intent.OutcomeRefused || out.Holder == nil || out.Holder.Run != "A" {
		t.Fatalf("resume = %+v, %v; want refused, held by A on this machine", out, err)
	}
	if ref, _ := a.env.Lock.Read(bg, "x-1"); ref == nil || ref.Run != "A" {
		t.Errorf("ref moved: %+v", ref)
	}
}

// A hostname change does not make a worktree of the same clone another
// machine: claim --resume of a bead a run of this clone holds is refused,
// whatever machine name each run was recorded under.
func TestResumeAfterAHostnameChangeIsRefusedOnTheSameMachine(t *testing.T) {
	a, n := renamedHost(t)
	out, err := intent.ClaimResume(bg, n.env, "x-1")
	if err != nil || out.Outcome != intent.OutcomeRefused || out.Holder == nil || out.Holder.Run != "A" {
		t.Fatalf("resume = %+v, %v; want refused, held by A", out, err)
	}
	if ref, _ := a.env.Lock.Read(bg, "x-1"); ref == nil || ref.Run != "A" {
		t.Errorf("ref moved: %+v", ref)
	}
}

// writtenBesideTheHold has run N of the clone write x-1's ref over A's hold,
// as the resume bops-z6k5 reports did: the ref names N, and A's journal
// entry is at that sha (the write was journalled on the hold the clone
// had, A's). It returns the sha.
func writtenBesideTheHold(t *testing.T, a, n *rig) string {
	t.Helper()
	res, err := n.env.Lock.Replace(bg, "x-1", liveSHA(t, a, "x-1"), lock.StateHeld)
	if err != nil || res.Outcome != lock.Owned {
		t.Fatalf("replace: %+v, %v", res, err)
	}
	if err := a.store.Refresh(); err != nil {
		t.Fatal(err)
	}
	if e, ok := a.env.Run.Held["x-1"]; !ok || e.SHA != res.SHA {
		t.Fatalf("A's hold = %+v, %v; want it at N's write %s", e, ok, res.SHA)
	}
	return res.SHA
}

// sync and renew never refresh or take over a ref whose run= is another
// run's, though its sha is the one the hold has: the hold is lost, and the
// ref keeps naming the run that wrote it.
func TestSyncAndRenewDoNotAdoptAnotherRunsRefAtTheHoldsSHA(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, a *rig)
	}{
		{"renew", func(t *testing.T, a *rig) {
			out, err := intent.Renew(bg, a.env, []string{"x-1"})
			if err != nil || len(out.Beads) != 1 || out.Beads[0].Outcome != intent.OutcomeLost ||
				out.Beads[0].Holder == nil || out.Beads[0].Holder.Run != "N" {
				t.Fatalf("renew = %+v, %v; want x-1 lost to N", out, err)
			}
		}},
		{"sync", func(t *testing.T, a *rig) {
			out, err := intent.Sync(bg, a.env, true)
			if err != nil || !slices.Contains(out.LostClaims, "x-1") {
				t.Fatalf("sync = %+v, %v; want x-1 lost", out, err)
			}
			if d := out.LostClaimsDetail; len(d) != 1 || d[0].Holder == nil || d[0].Holder.Run != "N" {
				t.Errorf("lost detail = %+v; want held by N", d)
			}
		}},
		{"note", func(t *testing.T, a *rig) {
			out, err := intent.Note(bg, a.env, "x-1", "progress")
			if err != nil || out.Outcome != intent.OutcomeLost {
				t.Fatalf("note = %+v, %v; want lost", out, err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, n := renamedHost(t)
			sha := writtenBesideTheHold(t, a, n)
			tc.run(t, a)
			if ref, _ := a.env.Lock.Read(bg, "x-1"); ref == nil || ref.Run != "N" || ref.SHA != sha {
				t.Errorf("ref = %+v; want N's write %s left as it was", ref, sha)
			}
			if _, held := a.env.Run.Held["x-1"]; held {
				t.Error("A still journals the hold")
			}
			// A second pass is no different: nothing took the ref back.
			if out, err := intent.Renew(bg, a.env, []string{"x-1"}); err != nil || len(out.Beads) != 1 || out.Beads[0].Outcome == intent.OutcomeRenewed {
				t.Errorf("renew after = %+v, %v", out, err)
			}
			if ref, _ := a.env.Lock.Read(bg, "x-1"); ref == nil || ref.Run != "N" || ref.SHA != sha {
				t.Errorf("ref after = %+v; want N's write %s", ref, sha)
			}
		})
	}
}
