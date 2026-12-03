package intent_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

const landedSHA = "abc1234"

// headGit answers git symbolic-ref HEAD with refs/heads/<branch> (nothing,
// exit 1, on a detached HEAD: branch "") or err, git rev-parse HEAD with
// head, and origin/HEAD with def; it refuses anything else.
type headGit struct {
	branch, head, def string // def: the remote's default branch, origin/HEAD
	err               error
}

func (g *headGit) Run(_ context.Context, c lock.Cmd) (lock.Output, error) {
	switch {
	case slices.Equal(c.Args, []string{"symbolic-ref", "--quiet", "HEAD"}):
		if g.branch == "" {
			return lock.Output{}, errors.New("exit status 1")
		}
		return lock.Output{Stdout: "refs/heads/" + g.branch + "\n"}, g.err
	case slices.Equal(c.Args, []string{"rev-parse", "--verify", "--quiet", "HEAD"}):
		return lock.Output{Stdout: g.head + "\n"}, nil
	case slices.Equal(c.Args, []string{"symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"}):
		if g.def == "" {
			return lock.Output{}, errors.New("exit status 1")
		}
		return lock.Output{Stdout: "origin/" + g.def + "\n"}, nil
	}
	return lock.Output{}, errors.New("unexpected git call")
}

// onLanded is a checkout on branch whose HEAD is the landed commit.
func onLanded(branch string) *headGit {
	return &headGit{branch: branch, head: landedSHA + "def5678"}
}

// A landing from a branch that does not carry the bead id as bops reap reads
// it is a warning, and next says to keep the id verbatim; one that carries
// it, its parent's, or its suffix as reap reads it is not. It never changes
// the outcome.
func TestWarnBranchFlagsABranchReapCannotSee(t *testing.T) {
	for _, tc := range []struct {
		name, id, branch string
		warn             bool
	}{
		{"verbatim", "x-1", "work/x-1", false},
		{"the suffix alone, as reap reads it", "x-abc", "fix/abc-login", false},
		{"a child on its epic's branch", "x-1.2", "work/x-1", false},
		{"slugged", "x-1", "work/login-fix", true},
		{"shortened", "x-abc", "work/x-ab", true},
		{"run together with the slug", "x-1", "feat/loginx1", true},
		{"a name beginning heads/", "x-1", "heads/login", true},
		{"not the remote's default branch", "x-1", "trunk-2", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := noteEnv(nil)
			env.Lock.Git = onLanded(tc.branch)
			out := landedOut(tc.id)
			intent.WarnBranch(context.Background(), env, tc.id, out)
			if out.Outcome != intent.OutcomeLanded {
				t.Fatalf("outcome changed to %s", out.Outcome)
			}
			if !tc.warn {
				if len(out.Warnings) != 0 || out.Next != "" {
					t.Fatalf("warned for %s: %+v", tc.branch, out)
				}
				return
			}
			if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "branch "+tc.branch+" does not carry "+tc.id) || !strings.Contains(out.Warnings[0], "bops reap") {
				t.Errorf("warnings = %q", out.Warnings)
			}
			if !strings.Contains(out.Next, "keep the bead id "+tc.id+" verbatim in the branch name") {
				t.Errorf("next = %q", out.Next)
			}
		})
	}
}

func landedOut(id string) *intent.LandOut {
	out := &intent.LandOut{ID: id, Outcome: intent.OutcomeLanded}
	out.Landed.SHA = landedSHA
	return out
}

// Only a new landing on the branch whose HEAD is the landed commit is
// checked: a land run from another checkout, a replay, a detached HEAD, a
// failed git or no git checks nothing.
func TestWarnBranchChecksOnlyANewLandingFromItsBranch(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		outcome  string
		replayed bool
		git      lock.Git
	}{
		{"refused", intent.OutcomeRefused, false, onLanded("work/slug")},
		{"lost", intent.OutcomeLost, false, onLanded("work/slug")},
		{"replayed", intent.OutcomeLanded, true, onLanded("work/slug")},
		{"from another checkout, its HEAD another commit", intent.OutcomeLanded, false, &headGit{branch: "main", head: "fff9999"}},
		{"main, holding the landed commit", intent.OutcomeLanded, false, onLanded("main")},
		{"master, holding the landed commit", intent.OutcomeLanded, false, onLanded("master")},
		{"the remote's default branch", intent.OutcomeLanded, false, &headGit{branch: "trunk", head: landedSHA, def: "trunk"}},
		{"detached HEAD", intent.OutcomeLanded, false, &headGit{head: landedSHA}},
		{"git fails with output", intent.OutcomeLanded, false, &headGit{branch: "work/slug", head: landedSHA, err: errors.New("exit status 128")}},
		{"no git", intent.OutcomeLanded, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := noteEnv(nil)
			env.Lock.Git = tc.git
			out := landedOut("x-1")
			out.Outcome, out.Replayed = tc.outcome, tc.replayed
			intent.WarnBranch(ctx, env, "x-1", out)
			if len(out.Warnings) != 0 || out.Next != "" {
				t.Fatalf("%+v", out)
			}
		})
	}
	intent.WarnBranch(ctx, noteEnv(nil), "x-1", nil) // a failed land has no output
}

// The check runs after a real landing and keeps it: the landing is recorded,
// with the warning beside it.
func TestLandThenWarnBranch(t *testing.T) {
	r := landRunner(heldWith(`{}`))
	env := noteEnv(r)
	out, err := intent.Land(context.Background(), env, "x-1", intent.LandOpts{Ref: prURL, SHA: sha})
	if err != nil {
		t.Fatal(err)
	}
	env.Lock.Git = &headGit{branch: "feat/login", head: sha + "0000"}
	intent.WarnBranch(context.Background(), env, "x-1", out)
	if out.Outcome != intent.OutcomeLanded || out.Landed.Ref != prURL || r.metadata == "" {
		t.Fatalf("landing not kept: %+v", out)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.HasPrefix(w, "branch feat/login does not carry x-1") }) || out.Next == "" {
		t.Errorf("no branch warning: %+v", out)
	}
}
