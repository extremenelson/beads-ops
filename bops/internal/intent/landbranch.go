package intent

import (
	"context"
	"slices"
	"strings"

	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// WarnBranch is land's branch check, run after a new landing: when this
// checkout's branch does not carry id as BranchNamesBead reads it, it adds a
// warning, and next says to keep the bead id verbatim in the branch name.
// bops reap finds a claim's pushed work by its branch name, and the agent
// fills branch_pattern's <id> itself, so a shortened or slugged id leaves
// work reap may not see until it lands (a merge request title naming the
// bead still counts). It never refuses: the landing stands, and its landed
// ref is reap's evidence from now on.
//
// Only the branch whose HEAD is the landed sha is checked, so a land run from
// another checkout (the main one, say) checks nothing rather than judge a
// branch that holds other work, and so does the default branch. A replay, a
// detached HEAD or a failed git checks nothing either.
//
// A branch pushed under another name is judged by that name too: the
// warning comes only when neither the local name nor a name it was pushed
// under carries the id. Those names are the branch's push destination
// (%(push), when push.default or a push refspec gives one) and its upstream
// (branch.<name>.merge, which git push -u records), each counted only when
// it is on the lock remote or origin (the remotes reap asks) and its
// remote-tracking ref holds HEAD, so a configured name never pushed, a
// remote branch deleted and pruned, a fork remote or a local upstream
// (remote ".") does not count. A worktree branched from origin/main tracks
// main, which never carries the id, so its local name decides. Nothing goes
// online: a remote branch deleted on the forge but not yet pruned here
// still counts, and so does one sent through a remote whose pushurl names
// another repository. A one-off push to another name with no -u (git push
// origin HEAD:feat/x) records nothing and is not seen. A name carrying a
// parent's id counts, as it does for reap.
func WarnBranch(ctx context.Context, env *Env, id string, out *LandOut) {
	if out == nil || out.Outcome != OutcomeLanded || out.Replayed || out.Landed.SHA == "" || env == nil || env.Lock == nil || env.Lock.Git == nil {
		return
	}
	git := func(args ...string) string {
		res, err := env.Lock.Git.Run(ctx, lock.Cmd{Args: args})
		if err != nil {
			return ""
		}
		return strings.TrimSpace(res.Stdout)
	}
	// The full ref, not --short, which can answer heads/<name> when a tag
	// shares the name.
	branch, ok := strings.CutPrefix(git("symbolic-ref", "--quiet", "HEAD"), "refs/heads/")
	if !ok || branch == "" || BranchNamesBead(branch, id) {
		return
	}
	head := git("rev-parse", "--verify", "--quiet", "HEAD")
	if head == "" || !strings.HasPrefix(head, out.Landed.SHA) {
		return
	}
	// The default branch is never a bead's work branch: a land run from the
	// main checkout once main holds the landed commit (merged, or a branch
	// made on it) checks nothing.
	remote := env.Lock.RemoteName()
	def, _ := strings.CutPrefix(git("symbolic-ref", "--quiet", "--short", "refs/remotes/"+remote+"/HEAD"), remote+"/")
	if branch == "main" || branch == "master" || branch == def {
		return
	}
	if slices.ContainsFunc(pushedNames(git, branch, remote, head), func(name string) bool { return BranchNamesBead(name, id) }) {
		return
	}
	out.Warnings = append(out.Warnings, "branch "+ShowBranch(branch)+" does not carry "+lock.ShowID(id)+", nor does its push destination or upstream: bops reap finds a claim's pushed work by the bead id in its branch name, so it may not see this branch's work until it lands")
	out.Next = "keep the bead id " + lock.ShowID(id) + " verbatim in the branch name, never shortened or slugged, so bops reap can see the work before it lands; this landing stands"
}

// pushedNames returns the names branch was pushed under that reap can see:
// its push destination (%(push), read as %(push:remoteref) when git gives
// it, else without the remote-tracking prefix) and its upstream
// (branch.<name>.merge as %(upstream:remoteref), without refs/heads/), each
// only when its remote is lockRemote or origin and its remote-tracking ref
// holds head (the sha HEAD named when checked). Either may be missing, and
// a failed git (one too old for these atoms, say) gives none, so the check
// errs towards a warning.
func pushedNames(git func(...string) string, branch, lockRemote, head string) []string {
	// Fields are tab-separated: git refuses control characters in a ref
	// name. for-each-ref matches a pattern as a prefix at a /, so only the
	// exact ref's line is read.
	const fields = 7
	var f []string
	for line := range strings.SplitSeq(git("for-each-ref", "--format=%(refname)%09%(push:remotename)%09%(push)%09%(push:remoteref)%09%(upstream:remotename)%09%(upstream)%09%(upstream:remoteref)", "refs/heads/"+branch), "\n") {
		if g := strings.Split(line, "\t"); g[0] == "refs/heads/"+branch {
			f = append(g, make([]string, fields)...)[:fields] // the trim may drop trailing empty fields
			break
		}
	}
	if f == nil {
		return nil
	}
	seen := func(remote string) bool { return remote != "" && (remote == lockRemote || remote == "origin") }
	type pushed struct{ name, tracking string }
	var cands []pushed
	if seen(f[1]) && f[2] != "" {
		name, ok := strings.CutPrefix(f[3], "refs/heads/")
		if !ok {
			name, ok = strings.CutPrefix(f[2], "refs/remotes/"+f[1]+"/")
		}
		if ok && name != "" {
			cands = append(cands, pushed{name, f[2]})
		}
	}
	if seen(f[4]) && f[5] != "" {
		if name, ok := strings.CutPrefix(f[6], "refs/heads/"); ok && name != "" {
			cands = append(cands, pushed{name, f[5]})
		}
	}
	if len(cands) == 0 {
		return nil
	}
	// One call answers which tracking refs exist and hold the commit HEAD
	// named when it was checked, not HEAD again: a commit made meanwhile
	// would move it.
	args := []string{"for-each-ref", "--contains", head, "--format=%(refname)"}
	for _, c := range cands {
		args = append(args, c.tracking)
	}
	holds := strings.Split(git(args...), "\n")
	var names []string
	for _, c := range cands {
		if slices.Contains(holds, c.tracking) {
			names = append(names, c.name)
		}
	}
	return names
}
