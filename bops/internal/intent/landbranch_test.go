package intent_test

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

const landedSHA = "abc1234"

// headGit answers git symbolic-ref HEAD with refs/heads/<branch> (nothing,
// exit 1, on a detached HEAD: branch "") or err, git rev-parse HEAD with
// head, and origin/HEAD with def. It answers for-each-ref on the branch with
// its push destination (push, a remote-tracking ref on pushRemote, origin by
// default) and upstream (the tracking ref of merge on upRemote, origin by
// default; merge is its %(upstream:remoteref)), after a line for another
// ref that must be ignored; and for-each-ref --contains <head> with the
// tracking refs asked for, or none when unpushed.
// It refuses anything else.
type headGit struct {
	branch, head, def string // def: the remote's default branch, origin/HEAD
	push, pushRemote  string // %(push) and its remote, "" for none
	merge, upRemote   string // branch.<name>.merge and .remote, "" for none
	unpushed          bool   // no tracking ref holds HEAD
	err               error
}

func orOrigin(remote string) string {
	if remote == "" {
		return "origin"
	}
	return remote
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
	case slices.Equal(c.Args, []string{"for-each-ref", "--format=%(refname)%09%(push:remotename)%09%(push)%09%(push:remoteref)%09%(upstream:remotename)%09%(upstream)%09%(upstream:remoteref)", "refs/heads/" + g.branch}):
		pushRemote, upRemote, upstream := "", "", ""
		if g.push != "" {
			pushRemote = orOrigin(g.pushRemote)
		}
		if g.merge != "" {
			upRemote = orOrigin(g.upRemote)
			name, _ := strings.CutPrefix(g.merge, "refs/heads/")
			upstream = "refs/remotes/" + upRemote + "/" + name
		}
		other := "refs/heads/" + g.branch + "-other\torigin\trefs/remotes/origin/x-1\t\torigin\trefs/remotes/origin/x-1\trefs/heads/x-1\n"
		return lock.Output{Stdout: other + strings.Join([]string{"refs/heads/" + g.branch, pushRemote, g.push, "", upRemote, upstream, g.merge}, "\t") + "\n"}, nil
	case len(c.Args) > 4 && slices.Equal(c.Args[:4], []string{"for-each-ref", "--contains", g.head, "--format=%(refname)"}):
		if g.unpushed {
			return lock.Output{}, nil
		}
		return lock.Output{Stdout: strings.Join(c.Args[4:], "\n") + "\n"}, nil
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
		{"shell text, shown escaped", "x-1", "work/a;$(id)", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := noteEnv(nil)
			env.Lock.Git = onLanded(tc.branch)
			check(t, env, tc.id, tc.branch, tc.warn)
		})
	}
}

// A branch pushed under another name is judged by that name too: its push
// destination or its upstream carrying the id keeps the warning away, and an
// upstream that is the base branch (a worktree branched from origin/main)
// neither warns for a branch that carries the id nor saves one that does not.
func TestWarnBranchReadsThePushedName(t *testing.T) {
	for _, tc := range []struct {
		name string
		git  headGit
		warn bool
		lock string // the lock remote, origin when ""
	}{
		{"carries the id, upstream the base branch", headGit{branch: "work/x-1", merge: "refs/heads/main"}, false, ""},
		{"slugged, upstream the base branch", headGit{branch: "work/login", merge: "refs/heads/main"}, true, ""},
		{"upstream carries the id", headGit{branch: "work/login", merge: "refs/heads/feat/x-1"}, false, ""},
		{"push destination carries the id", headGit{branch: "work/login", push: "refs/remotes/origin/feat/login-x-1"}, false, ""},
		{"neither carries the id", headGit{branch: "work/login", push: "refs/remotes/origin/feat/login", merge: "refs/heads/feat/login"}, true, ""},
		{"upstream not a branch", headGit{branch: "work/login", merge: "refs/tags/x-1"}, true, ""},
		{"push destination on a fork remote", headGit{branch: "work/login", push: "refs/remotes/fork/x-1", pushRemote: "fork"}, true, ""},
		{"upstream on a fork remote", headGit{branch: "work/login", merge: "refs/heads/feat/x-1", upRemote: "fork"}, true, ""},
		{"upstream a local branch", headGit{branch: "work/login", merge: "refs/heads/feat/x-1", upRemote: "."}, true, ""},
		{"carrying names never pushed", headGit{branch: "work/login", push: "refs/remotes/origin/x-1", merge: "refs/heads/feat/x-1", unpushed: true}, true, ""},
		{"push destination on the lock remote", headGit{branch: "work/login", push: "refs/remotes/upstream/feat/x-1", pushRemote: "upstream"}, false, "upstream"},
		{"upstream on the lock remote", headGit{branch: "work/login", merge: "refs/heads/feat/x-1", upRemote: "upstream"}, false, "upstream"},
		{"upstream on origin beside another lock remote", headGit{branch: "work/login", merge: "refs/heads/feat/x-1"}, false, "upstream"},
		{"upstream on a third remote", headGit{branch: "work/login", merge: "refs/heads/feat/x-1", upRemote: "fork"}, true, "upstream"},
		{"push destination outside the remote-tracking prefix", headGit{branch: "work/login", push: "refs/mirror/x-1"}, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := noteEnv(nil)
			g := tc.git
			g.head = landedSHA + "def5678"
			env.Lock.Git, env.Lock.Remote = &g, tc.lock
			check(t, env, "x-1", g.branch, tc.warn)
		})
	}
}

// check runs the branch check on a landing of id and wants a warning or
// none.
func check(t *testing.T, env *intent.Env, id, branch string, warn bool) {
	t.Helper()
	out := landedOut(id)
	intent.WarnBranch(context.Background(), env, id, out)
	if out.Outcome != intent.OutcomeLanded {
		t.Fatalf("outcome changed to %s", out.Outcome)
	}
	if !warn {
		if len(out.Warnings) != 0 || out.Next != "" {
			t.Fatalf("warned for %s: %+v", branch, out)
		}
		return
	}
	if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "branch "+intent.ShowBranch(branch)+" does not carry "+id) || strings.Contains(out.Warnings[0], "$(") || !strings.Contains(out.Warnings[0], "bops reap") {
		t.Errorf("warnings = %q", out.Warnings)
	}
	if !strings.Contains(out.Next, "keep the bead id "+id+" verbatim in the branch name") {
		t.Errorf("next = %q", out.Next)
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

// Against a real git and a scratch remote: the names git records for a push
// are read as the fake gives them. A worktree branched from origin/main
// tracks main and does not warn; a branch pushed with -u, or by a push
// refspec, under a name carrying the id does not warn; one pushed under a
// name that does not, or with no -u (which records nothing), or tracking a
// name carrying the id that does not hold its work, or a local branch,
// warns.
func TestWarnBranchReadsARealPushedName(t *testing.T) {
	remote := bareRemote(t)
	dir := filepath.Join(t.TempDir(), "clone")
	git(t, filepath.Dir(dir), "clone", "-q", remote, dir)
	commit := func(dir string) {
		git(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "work")
	}
	commit(dir)
	git(t, dir, "push", "-q", "origin", "HEAD:main")
	git(t, dir, "fetch", "-q", "origin")
	git(t, dir, "remote", "set-head", "origin", "main")

	for _, tc := range []struct {
		name, branch string
		setup        func(t *testing.T, dir string)
		warn         bool
	}{
		{"a worktree carrying the id, tracking main", "work/x-1", nil, false},
		{"a slugged worktree tracking main", "work/login", nil, true},
		{"pushed with -u under a name carrying the id", "work/fix", func(t *testing.T, dir string) {
			git(t, dir, "push", "-q", "-u", "origin", "HEAD:feat/x-1")
		}, false},
		{"pushed by a push refspec to a name carrying the id", "work/refspec", func(t *testing.T, dir string) {
			git(t, dir, "config", "remote.origin.push", "refs/heads/work/refspec:refs/heads/feat/refspec-x-1")
			t.Cleanup(func() { git(t, dir, "config", "--unset-all", "remote.origin.push") })
			git(t, dir, "push", "-q", "origin")
		}, false},
		{"pushed with -u under a name not carrying the id", "work/other", func(t *testing.T, dir string) {
			git(t, dir, "push", "-q", "-u", "origin", "HEAD:feat/other")
		}, true},
		{"pushed with no -u, which git does not record", "work/bare", func(t *testing.T, dir string) {
			git(t, dir, "push", "-q", "origin", "HEAD:feat/bare-x-1")
		}, true},
		{"tracking a name carrying the id that holds none of this work", "work/peer", func(t *testing.T, dir string) {
			git(t, dir, "push", "-q", "origin", "origin/main:refs/heads/feat/peer-x-1")
			git(t, dir, "fetch", "-q", "origin")
			git(t, dir, "branch", "-q", "--set-upstream-to", "origin/feat/peer-x-1")
		}, true},
		{"tracking a local branch carrying the id", "work/local", func(t *testing.T, dir string) {
			git(t, dir, "branch", "-q", "feat/local-x-1")
			git(t, dir, "branch", "-q", "--set-upstream-to", "feat/local-x-1")
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wt := filepath.Join(t.TempDir(), "wt")
			git(t, dir, "worktree", "add", "-q", "-b", tc.branch, wt, "origin/main")
			commit(wt)
			if tc.setup != nil {
				tc.setup(t, wt)
			}
			env := noteEnv(nil)
			env.Lock.Git = lock.Exec{Dir: wt}
			out := landedOut("x-1")
			out.Landed.SHA = git(t, wt, "rev-parse", "HEAD")
			intent.WarnBranch(context.Background(), env, "x-1", out)
			if got := len(out.Warnings) != 0; got != tc.warn {
				t.Fatalf("warned = %v, want %v: %+v", got, tc.warn, out)
			}
		})
	}
}
