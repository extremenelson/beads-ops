package intent_test

import (
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// A run whose id or actor starts with '-' takes no bead: claim, claim
// --force, claim --next, claim --resume and reap all fail with bad_config,
// naming it escaped, before any ref or ledger write.
func TestClaimRefusesARunOrActorStartingWithDash(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		set        func(r *rig)
	}{
		{"actor", "invalid-actor:-x", func(r *rig) { r.env.Run.Actor, r.env.Lock.Actor = "-x", "-x" }},
		{"ledger actor", "invalid-actor:-x", func(r *rig) { r.env.Run.Actor = "-x" }},
		{"spaced actor", `invalid-actor:\x20-x`, func(r *rig) { r.env.Run.Actor, r.env.Lock.Actor = " -x", " -x" }},
		{"run", "invalid-run:-R", func(r *rig) { r.env.Run.ID, r.env.Lock.Run = "-R", "-R" }},
		{"ref actor", "invalid-actor:-x", func(r *rig) { r.env.Lock.Actor = "-x" }},
		{"ref run", "invalid-run:-R", func(r *rig) { r.env.Lock.Run = "-R" }},
		{"spaced run", `invalid-run:\x20-R`, func(r *rig) { r.env.Run.ID, r.env.Lock.Run = " -R", " -R" }},
	} {
		for _, op := range []struct {
			name string
			do   func(r *rig) error
		}{
			{"claim", func(r *rig) error { _, err := intent.Claim(bg, r.env, "x-1", false); return err }},
			{"claim --force", func(r *rig) error { _, err := intent.Claim(bg, r.env, "x-1", true); return err }},
			{"claim --next", func(r *rig) error { _, err := intent.ClaimNext(bg, r.env); return err }},
			{"claim --resume", func(r *rig) error { _, err := intent.ClaimResume(bg, r.env, "x-1"); return err }},
			{"reap", func(r *rig) error { _, err := intent.Reap(bg, r.env, intent.ReapOpts{}); return err }},
		} {
			t.Run(tc.name+"/"+op.name, func(t *testing.T) {
				remote, bd := bareRemote(t), newBD()
				bd.add("x-1")
				a := client(t, remote, "A", bd)
				tc.set(a)
				bd.calls = nil
				err := op.do(a)
				if lock.CodeOf(err) != lock.CodeBadConfig || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "starts with '-'") {
					t.Fatalf("err = %v, want bad_config naming %s", err, tc.want)
				}
				if sha, _, err := a.env.Lock.Live(bg, "x-1"); err != nil || sha != "" {
					t.Errorf("claim ref = %q, %v; want none", sha, err)
				}
				if bd.wrote("x-1") {
					t.Errorf("ledger written: %v", bd.calls)
				}
			})
		}
	}
}

// claim --resume of a landing bead whose ref names a dash actor stays
// refused (bops-w8jq, the owner's option b), and the refusal names the manual
// route: remove bops:landing by hand and reopen the bead, then claim it.
func TestResumeRefusalUnderADashActorNamesTheManualRoute(t *testing.T) {
	for _, name := range []string{"run actor", "ref actor"} {
		t.Run(name, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			if name == "run actor" {
				a.env.Run.Actor, a.env.Lock.Actor = "-x", "-x"
			} else {
				a.env.Lock.Actor = "-x"
			}
			_, err := intent.ClaimResume(bg, a.env, "x-1")
			if lock.CodeOf(err) != lock.CodeBadConfig || err == nil {
				t.Fatalf("err = %v, want bad_config", err)
			}
			for _, want := range []string{"claim --resume", "bd label remove x-1 bops:landing", "bd update x-1 --status open", "bops gc --dry-run=false --only x-1"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want it to name %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "<id>") {
				t.Errorf("err = %v, want the real bead id, not a placeholder", err)
			}
			// The route belongs to claim --resume alone: the other takers keep the short refusal.
			for name, do := range map[string]func() error{
				"claim":        func() error { _, err := intent.Claim(bg, a.env, "x-1", false); return err },
				"claim --next": func() error { _, err := intent.ClaimNext(bg, a.env); return err },
				"reap":         func() error { _, err := intent.Reap(bg, a.env, intent.ReapOpts{}); return err },
			} {
				err := do()
				if lock.CodeOf(err) != lock.CodeBadConfig || err == nil || strings.Contains(err.Error(), "bops:landing") || strings.Contains(err.Error(), "bops gc") {
					t.Errorf("%s: err = %v, want bad_config with no manual-route hint", name, err)
				}
			}
		})
	}
}

// A hold whose ref names a run or actor starting with '-', made before bops
// refused them, is still released, landed (then done) and renewed by its
// own run.
func TestAHoldWithADashRunOrActorStillMoves(t *testing.T) {
	for _, who := range []struct {
		name string
		set  func(r *rig)
	}{
		{"actor", func(r *rig) { r.env.Run.Actor, r.env.Lock.Actor = "-x", "-x" }},
		{"run", func(r *rig) {
			r.env.Run.ID, r.env.Lock.Run = "-R", "-R"
			n := r.bd.beads["x-1"]
			n.Labels = []string{"run:-R"}
		}},
	} {
		for _, op := range []string{"release", "land", "renew"} {
			t.Run(who.name+"/"+op, func(t *testing.T) {
				remote, bd := bareRemote(t), newBD()
				bd.add("x-1")
				a := client(t, remote, "A", bd)
				mustClaim(t, a, "x-1")
				who.set(a)
				takeOver(t, a, "x-1") // the ref now names the dash run or actor
				before := liveSHA(t, a, "x-1")
				switch op {
				case "release":
					out, err := intent.Release(bg, a.env, "x-1", "scope")
					if err != nil || out.Outcome != intent.OutcomeReleased {
						t.Fatalf("release: %+v, %v", out, err)
					}
					if sha := liveSHA(t, a, "x-1"); sha != "" {
						t.Errorf("claim ref after release = %q; want gone", sha)
					}
				case "land":
					out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: prRef, SHA: prSHA})
					if err != nil || out.Outcome != intent.OutcomeLanded {
						t.Fatalf("land: %+v, %v", out, err)
					}
					rel, err := intent.Release(bg, a.env, "x-1", "done")
					if err != nil || rel.Outcome != intent.OutcomeReleased {
						t.Fatalf("release --reason done after land: %+v, %v", rel, err)
					}
				case "renew":
					out, err := intent.Renew(bg, a.env, []string{"x-1"})
					if err != nil || len(out.Beads) != 1 || out.Beads[0].Outcome != intent.OutcomeRenewed {
						t.Fatalf("renew: %+v, %v", out, err)
					}
					if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateHeld || ref.SHA == before {
						t.Errorf("claim ref after renew = %+v, %v; want held anew", ref, err)
					}
				}
			})
		}
	}
}

// Another run reaps such a hold, pinned as id@run; a reap preview by a dash
// run still runs, as it writes nothing.
func TestAHoldWithADashRunIsReapedAndADashRunCanPreview(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1")
	dash := &lock.Lock{Git: a.git, Journal: newMemJournal(), Run: "-R", Actor: "-x", Machine: "box"}
	if res, err := dash.Replace(bg, "x-1", liveSHA(t, a, "x-1"), lock.StateHeld); err != nil || res.Outcome != lock.Owned {
		t.Fatalf("dash takeover: %+v, %v", res, err)
	}
	n := bdB.beads["x-1"]
	n.Assignee, n.Labels = "-x", []string{"run:-R"}
	b.env.Run.ID, b.env.Lock.Run = "-P", "-P"
	if out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true}); err != nil || len(out.WouldRelease) != 1 || out.WouldRelease[0].Only != "x-1@-R" {
		t.Fatalf("dry-run reap by a dash run: %+v, %v", out, err)
	}
	b.env.Run.ID, b.env.Lock.Run = "B", "B"
	// A pin that names another run is skipped, the pin shown escaped too.
	if out, err := intent.Reap(bg, b.env, intent.ReapOpts{Only: []string{"x-1@-Z"}}); err != nil || len(out.Skipped) != 1 ||
		!strings.Contains(out.Skipped[0].Detail, "held now by run invalid-run:-R, not run invalid-run:-Z that --only named") {
		t.Fatalf("reap with a stale dash pin: %+v, %v", out, err)
	}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{Only: []string{"x-1@-R"}})
	if err != nil || reapIDs(out.Released) != "x-1" || len(out.Failed) != 0 {
		t.Fatalf("reap: %+v, %v", out, err)
	}
	if sha, _, err := b.env.Lock.Live(bg, "x-1"); err != nil || sha != "" {
		t.Errorf("claim ref after reap = %q, %v; want gone", sha, err)
	}
	all := strings.Join(bdB.beads["x-1"].Comments, "\n")
	if !strings.Contains(all, "Reaped: the claim by invalid-actor:-x (run invalid-run:-R)") {
		t.Errorf("reap note = %v; want the dash actor and run escaped", bdB.beads["x-1"].Comments)
	}
}

// A plain claim refuses a dash actor before taking the bead's lock: on a
// busy bead it answers bad_config at once, not ref_contention after a wait.
func TestClaimRefusesADashActorBeforeTheBeadLock(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	unlock, err := openStore(t, a.dir, "A").LockBead("x-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	a.env.BeadWait = time.Minute
	a.env.Run.Actor, a.env.Lock.Actor = "-x", "-x"
	start := time.Now()
	for _, force := range []bool{false, true} {
		if _, err := intent.Claim(bg, a.env, "x-1", force); lock.CodeOf(err) != lock.CodeBadConfig {
			t.Errorf("claim (force %v) = %v, want bad_config", force, err)
		}
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("refusal waited %v for the bead lock", d)
	}
}

// A rerun of claim on a bead this run already holds, after the actor was
// changed to one starting '-', answers bad_config, not held, and leaves the
// hold as it was.
func TestReclaimByTheHolderUnderADashActorIsBadConfig(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	before := liveSHA(t, a, "x-1")
	a.env.Run.Actor, a.env.Lock.Actor = "-x", "-x"
	bd.calls = nil
	if _, err := intent.Claim(bg, a.env, "x-1", false); lock.CodeOf(err) != lock.CodeBadConfig {
		t.Fatalf("reclaim = %v, want bad_config", err)
	}
	if got := liveSHA(t, a, "x-1"); got != before {
		t.Errorf("claim ref moved: %s -> %s", before, got)
	}
	if bd.wrote("x-1") {
		t.Errorf("ledger written: %v", bd.calls)
	}
}
