package intent

import (
	"context"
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
// detached HEAD or a failed git checks nothing either. A branch pushed under another name than its local
// one is not seen.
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
	if head := git("rev-parse", "--verify", "--quiet", "HEAD"); head == "" || !strings.HasPrefix(head, out.Landed.SHA) {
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
	out.Warnings = append(out.Warnings, "branch "+branch+" does not carry "+id+": bops reap finds a claim's pushed work by the bead id in its branch name, so it may not see this branch's work until it lands")
	out.Next = "keep the bead id " + id + " verbatim in the branch name, never shortened or slugged, so bops reap can see the work before it lands; this landing stands"
}
