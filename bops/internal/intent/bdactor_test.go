package intent_test

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// bd writes its own actor as the assignee of a `bd update --claim`, so a claim
// whose run actor differs from the one bd would resolve now is refused with
// bad_config naming both and how to fix it, before any ref or ledger write.
// Claim, release and heartbeat keep bd's own resolution: only taking a bead is
// refused.
func TestClaimRefusesWhenBDWouldWriteAnotherActor(t *testing.T) {
	for _, mode := range []string{"lock on", "lock off"} {
		for _, op := range []struct {
			name string
			do   func(env *intent.Env) error
		}{
			{"claim", func(env *intent.Env) error { _, err := intent.Claim(bg, env, "x-1", false); return err }},
			{"claim --force", func(env *intent.Env) error { _, err := intent.Claim(bg, env, "x-1", true); return err }},
			{"claim --next", func(env *intent.Env) error { _, err := intent.ClaimNext(bg, env); return err }},
		} {
			t.Run(mode+"/"+op.name, func(t *testing.T) {
				bd := newBD()
				bd.add("x-1")
				env, calls := bdActorEnv(t, mode, bd)
				env.BDActor = func() string { return "someone-else" }
				err := op.do(env)
				if lock.CodeOf(err) != lock.CodeBadConfig {
					t.Fatalf("err = %v, want bad_config", err)
				}
				for _, want := range []string{"someone-else", "tester", "BEADS_ACTOR", "git user.name"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("err = %v; want it to name %q", err, want)
					}
				}
				if bd.wrote("x-1") {
					t.Errorf("ledger written: %v", *calls())
				}
			})
		}
	}
}

// With the actors equal the claim goes through, lock on and off.
func TestClaimGoesThroughWhenBDResolvesTheRunsActor(t *testing.T) {
	for _, mode := range []string{"lock on", "lock off"} {
		t.Run(mode, func(t *testing.T) {
			bd := newBD()
			bd.add("x-1")
			env, _ := bdActorEnv(t, mode, bd)
			env.BDActor = func() string { return "tester" }
			out, err := intent.Claim(bg, env, "x-1", false)
			if err != nil || out.Outcome != intent.OutcomeClaimed {
				t.Fatalf("claim: %+v, %v", out, err)
			}
			if got := bd.beads["x-1"].Assignee; got != "tester" {
				t.Errorf("assignee = %q, want tester", got)
			}
		})
	}
}

// The case the bead names: BEADS_ACTOR unset and git user.name changed after
// the run was created. The run keeps its stored actor, bd would now write the
// new name, so the claim is refused and the ledger and ref cannot disagree.
func TestClaimRefusesAfterGitUserNameChangesWithBEADSActorUnset(t *testing.T) {
	for _, mode := range []string{"lock on", "lock off"} {
		t.Run(mode, func(t *testing.T) {
			bd := newBD()
			bd.add("x-1")
			remote := bareRemote(t)
			var env *intent.Env
			var dir string
			if mode == "lock on" {
				r := client(t, remote, "A", bd)
				env, dir = r.env, r.dir
			} else {
				r := lockOffRig(t, "A", bd)
				env = r.env
				dir = r.store.Worktree()
			}
			git(t, dir, "config", "user.name", "tester")
			t.Chdir(dir)
			t.Setenv("BEADS_ACTOR", "")
			env.BDActor = runstate.BDActor
			if _, err := intent.Claim(bg, env, "x-1", false); err != nil {
				t.Fatalf("claim with an unchanged git user.name: %v", err)
			}
			if _, err := intent.Release(bg, env, "x-1", "scope"); err != nil {
				t.Fatalf("release: %v", err)
			}
			git(t, dir, "config", "user.name", "-x")
			_, err := intent.Claim(bg, env, "x-1", false)
			if lock.CodeOf(err) != lock.CodeBadConfig || !strings.Contains(err.Error(), "invalid-actor:-x") {
				t.Fatalf("claim after the rename = %v, want bad_config naming the -x actor", err)
			}
			if b := bd.beads["x-1"]; b.Assignee != "" {
				t.Errorf("assignee = %q after a refused claim", b.Assignee)
			}
			// Release and heartbeat keep bd's own resolution: a hold made
			// before the rename is still released and renewed.
			git(t, dir, "config", "user.name", "tester")
			if _, err := intent.Claim(bg, env, "x-1", false); err != nil {
				t.Fatalf("claim: %v", err)
			}
			git(t, dir, "config", "user.name", "-x")
			if mode == "lock on" {
				if out, err := intent.Renew(bg, env, []string{"x-1"}); err != nil || len(out.Beads) != 1 {
					t.Fatalf("renew after the rename: %+v, %v", out, err)
				}
			}
			if out, err := intent.Release(bg, env, "x-1", "scope"); err != nil || out.Outcome != intent.OutcomeReleased {
				t.Fatalf("release after the rename: %+v, %v", out, err)
			}
		})
	}
}

// A sync repair of a claim whose display stayed pending must not leave the
// choice of assignee to bd when the actor bd would resolve has drifted since:
// it names the run's actor, the claim ref's.
func TestSyncRepairNamesTheRunsActorWhenBDsHasDrifted(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	a := client(t, remote, "A", bd)
	bd.fail = func(args []string) error {
		if args[0] == "update" {
			return errors.New("database is locked")
		}
		return nil
	}
	out, err := intent.Claim(bg, a.env, "x-1", false)
	if err != nil || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	bd.fail = nil
	bd.actor = "drifted" // what a bare `bd update --claim` would now write
	a.env.BDActor = func() string { return "drifted" }
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	if n.Assignee != "tester" || n.Status != "in_progress" {
		t.Errorf("assignee %q, status %q after the repair; want tester, in_progress", n.Assignee, n.Status)
	}
}

// Against a real bd (BOPS_INTEGRATION=1): with BEADS_ACTOR unset and git
// user.name changed after the run was created, the claim is refused and bd
// writes no assignee; with the name restored the ledger assignee equals the
// run's actor, which is the claim ref's.
func TestLiveClaimRefusedWhenBDWouldResolveAnotherActor(t *testing.T) {
	env, create := liveLedger(t) // chdirs into the repo, git user.name = itActor
	env.BDActor = runstate.BDActor
	t.Setenv("BEADS_ACTOR", "")
	id := create("actor drift")
	cfg := func(name string) {
		t.Helper()
		if out, err := exec.Command("git", "config", "user.name", name).CombinedOutput(); err != nil {
			t.Fatalf("git config: %v\n%s", err, out)
		}
	}
	cfg("-x")
	_, err := intent.Claim(bg, env, id, false)
	if lock.CodeOf(err) != lock.CodeBadConfig {
		t.Fatalf("claim = %v, want bad_config", err)
	}
	if got := liveShow(t, env, id); got.Assignee != "" || got.Status != "open" {
		t.Errorf("bead after a refused claim = %q %q; want unassigned, open", got.Assignee, got.Status)
	}
	cfg(itActor)
	if _, err := intent.Claim(bg, env, id, false); err != nil {
		t.Fatalf("claim with the name restored: %v", err)
	}
	if got := liveShow(t, env, id); got.Assignee != itActor || got.Assignee != env.Run.Actor || got.Assignee != env.Lock.Actor {
		t.Errorf("assignee = %q, run actor %q, ref actor %q; want all equal", got.Assignee, env.Run.Actor, env.Lock.Actor)
	}
}

// Against a real bd (BOPS_INTEGRATION=1): the explicit write display() makes
// when bd's own actor has drifted takes an unassigned open bead, and, with no
// --force, refuses one another actor took meanwhile.
func TestLiveExplicitDisplayWriteTakesOnlyAnUnassignedBead(t *testing.T) {
	env, create := liveLedger(t)
	id := create("explicit display")
	if _, err := env.BD.Run(bg, "update", id, "--assignee", itActor, "--status", "in_progress"); err != nil {
		t.Fatalf("explicit write on an unassigned open bead: %v", err)
	}
	if got := liveShow(t, env, id); got.Assignee != itActor || got.Status != "in_progress" {
		t.Errorf("bead = %q %q; want %s in_progress", got.Assignee, got.Status, itActor)
	}
	other := create("taken meanwhile")
	if _, err := env.BD.Run(bg, "update", other, "--assignee", "someone-else", "--status", "in_progress"); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if _, err := env.BD.Run(bg, "update", other, "--assignee", itActor, "--status", "in_progress"); err == nil {
		if got := liveShow(t, env, other); got.Assignee != "someone-else" {
			t.Errorf("a write without --force replaced the assignee: now %q", got.Assignee)
		}
	}
}

// bdActorEnv builds a fake-bd env on the lock mode, run actor "tester".
func bdActorEnv(t *testing.T, mode string, bd *fakeBD) (*intent.Env, func() *[][]string) {
	t.Helper()
	calls := func() *[][]string { return &bd.calls }
	if mode == "lock off" {
		return lockOffRig(t, "A", bd).env, calls
	}
	return client(t, bareRemote(t), "A", bd).env, calls
}
