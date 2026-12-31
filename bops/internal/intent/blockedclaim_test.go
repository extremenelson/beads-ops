package intent_test

import (
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

func dep(id, status, depType, issueType string) map[string]string {
	return map[string]string{"id": id, "status": status, "dependency_type": depType, "issue_type": issueType}
}

// A claim of a bead that one of its own open dependencies blocks is refused
// before any ref is pushed, naming the blockers (bops-rbsj). What bd ready
// serves is claimed.
func TestClaimRefusesABeadAnOpenDependencyBlocks(t *testing.T) {
	const external = `[{"id":"x-2","blocked_by":["external:other:cap"]},{"id":"x-1","blocked_by":["external:other:cap"]}]`
	for _, tc := range []struct {
		name     string
		deps     []map[string]string
		unlisted int
		blocked  string
		why      string // "" is claimed
	}{
		{name: "open", deps: []map[string]string{dep("x-7", "open", "blocks", "task")}, why: "x-7"},
		{name: "in progress", deps: []map[string]string{dep("x-7", "in_progress", "blocks", "task")}, why: "x-7"},
		{name: "deferred", deps: []map[string]string{dep("x-7", "deferred", "blocks", "task")}, why: "x-7"},
		{name: "conditional", deps: []map[string]string{dep("x-7", "open", "conditional-blocks", "task")}, why: "x-7"},
		{name: "gate", deps: []map[string]string{dep("x-7", "open", "blocks", "gate")}, why: "x-7 (gate)"},
		{name: "names only the open ones", deps: []map[string]string{dep("x-6", "closed", "blocks", "task"), dep("x-7", "open", "blocks", "task"), dep("x-8", "open", "blocks", "task")}, why: "blocked until these close: x-7, x-8"},
		{name: "external", unlisted: 1, blocked: external, why: `"external:other:cap"`},
		{name: "closed", deps: []map[string]string{dep("x-7", "closed", "blocks", "task")}},
		{name: "pinned", deps: []map[string]string{dep("x-7", "pinned", "blocks", "task")}},
		{name: "other edges", deps: []map[string]string{dep("x-5", "open", "parent-child", "epic"), dep("x-6", "open", "discovered-from", "task"), dep("x-7", "open", "waits-for", "task")}},
		{name: "unlisted but not blocking", unlisted: 1, blocked: `[]`},
		{name: "bd blocked fails", unlisted: 1},
	} {
		for _, off := range []bool{false, true} {
			name := tc.name
			if off {
				name += ", lock off"
			}
			t.Run(name, func(t *testing.T) {
				bd := newBD()
				bd.add("x-1")
				bd.beads["x-1"].Deps, bd.beads["x-1"].UnlistedDeps = tc.deps, tc.unlisted
				if tc.blocked != "" {
					bd.blocked = []byte(tc.blocked)
				}
				var env *intent.Env
				var a *rig
				if off {
					env = lockOffRig(t, "A", bd).env
				} else {
					a = client(t, bareRemote(t), "A", bd)
					env = a.env
				}
				out, err := intent.Claim(bg, env, "x-1", false)
				if err != nil {
					t.Fatal(err)
				}
				if tc.why == "" {
					if out.Outcome != intent.OutcomeClaimed || out.LedgerPending {
						t.Fatalf("claim = %+v, want claimed", out)
					}
					if tc.unlisted == 0 && bd.count("blocked") != 0 {
						t.Error("asked bd blocked though bd show listed every dependency")
					}
					return
				}
				if out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, tc.why) || strings.Contains(out.Reason, "x-6") {
					t.Fatalf("claim = %+v, want refused naming %s", out, tc.why)
				}
				if b := bd.beads["x-1"]; b.Assignee != "" || b.Status != "open" || len(b.Labels) != 0 {
					t.Errorf("a refused claim wrote the ledger: %+v", b)
				}
				if a != nil && liveSHA(t, a, "x-1") != "" {
					t.Error("a refused claim left a claim ref")
				}
			})
		}
	}
}

// A blocker this clone learns of only from the pull after the ref push gives
// the ref back.
func TestClaimGivesBackABeadThePullShowsBlocked(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	bd.onPull = func() { bd.beads["x-1"].Deps = []map[string]string{dep("x-7", "open", "blocks", "task")} }
	out, err := intent.Claim(bg, a.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "x-7") || liveSHA(t, a, "x-1") != "" {
		t.Fatalf("claim = %+v, %v, ref %q; want refused and no ref", out, err, liveSHA(t, a, "x-1"))
	}
}

// A run keeps a bead that became blocked after it claimed it.
func TestABeadBlockedAfterItsClaimStaysHeld(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	bd.beads["x-1"].Deps = []map[string]string{dep("x-7", "open", "blocks", "task")}
	if out, err := intent.Claim(bg, a.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeHeld {
		t.Fatalf("claim = %+v, %v; want held", out, err)
	}
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 || bd.beads["x-1"].Status != "in_progress" {
		t.Fatalf("sync = %+v, %v; bead %+v", out, err, bd.beads["x-1"])
	}
}
