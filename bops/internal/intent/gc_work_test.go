package intent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/forge"
	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// Before deleting an orphan's ref, or a closed bead's ref newer than the
// bead's last ledger change, gc reads reap's work evidence: such a ref may be
// a live claim whose ledger display never reached this ledger.

func gcKeptDetail(out *intent.GCOut, id string) string {
	if k := slices.IndexFunc(out.Kept, func(x intent.GCRef) bool { return x.ID == id }); k >= 0 {
		return out.Kept[k].Detail
	}
	return ""
}

func TestGCKeepsAnOrphanWhoseBeadHasABranch(t *testing.T) {
	a, c, g, _ := gcWorld(t)
	pushBranch(t, c, "work/x-orphan")
	pushBranch(t, c, "feat/x-gone-wip") // a bead this ledger has not seen
	out, err := intent.GC(bg, g.env, intent.GCOpts{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"x-orphan", "x-gone"} {
		if d := gcKeptDetail(out, id); !strings.Contains(d, "shows work") || !strings.Contains(d, "branch ") || !strings.Contains(d, id) {
			t.Errorf("%s kept detail = %q; out = %+v", id, d, out)
		}
		if liveSHA(t, a, id) == "" {
			t.Errorf("gc deleted %s's ref, whose bead has a branch", id)
		}
	}
	if got := gcIDs(out.Deleted); got != "x-closed,x-landed" {
		t.Errorf("deleted = %q", got)
	}
	if !slices.Contains(out.Warnings, intent.ReapNoForge) {
		t.Errorf("no forge, and no warning saying so: %v", out.Warnings)
	}
}

// An open bead that still carries an old ref's claim (reopened after a plain
// bd close, or set open by hand with the assignee left) is not a parked
// claim: its ref is an orphan, kept only when its work evidence shows.
func TestGCJudgesAnOpenBeadCarryingTheClaimByItsWorkEvidence(t *testing.T) {
	a, c, g, bd := gcWorld(t)
	n := bd.beads["x-orphan"]
	n.Status, n.Assignee, n.Labels = "open", "tester", []string{"run:C"}
	pushBranch(t, c, "work/x-orphan")
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
	if err != nil {
		t.Fatal(err)
	}
	if d := gcKeptDetail(out, "x-orphan"); !strings.Contains(d, "shows work") || strings.Contains(d, "parked") || liveSHA(t, a, "x-orphan") == "" {
		t.Fatalf("kept detail = %q; out = %+v", d, out)
	}
}

func TestGCKeepsAnOrphanLabelledOrWithAnMROnTheBead(t *testing.T) {
	_, _, g, bd := gcWorld(t)
	bd.beads["x-orphan"].Labels = []string{"needs-land"}
	out, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if d := gcKeptDetail(out, "x-orphan"); !strings.Contains(d, "label needs-land") {
		t.Errorf("kept detail = %q", d)
	}
	bd.beads["x-orphan"].Labels = nil
	bd.beads["x-orphan"].Comments = []string{"MR: https://github.com/o/r/pull/7"}
	out, err = intent.GC(bg, g.env, intent.GCOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if d := gcKeptDetail(out, "x-orphan"); !strings.Contains(d, "mr https://github.com/o/r/pull/7") {
		t.Errorf("kept detail = %q", d)
	}
	// Ledger text anyone with write access sets: a merge request named or a
	// ref landed holding shell metacharacters shows escaped.
	bd.beads["x-orphan"].Comments = []string{"MR: https://h/o/r;$x`id`/pull/7"}
	bd.beads["x-orphan"].Metadata = json.RawMessage(`{"bops":{"landed":[{"ref":"note:x|id","sha":"abc","run":"A","at":"t"}]}}`)
	out, err = intent.GC(bg, g.env, intent.GCOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	d := gcKeptDetail(out, "x-orphan")
	for _, want := range []string{`mr invalid-ref:https\x3a//h/o/r\x3b\x24x\x60id\x60/pull/7`, `landed invalid-ref:note\x3ax\x7cid`} {
		if !strings.Contains(d, want) || strings.Contains(d, "`") || strings.Contains(d, "|") {
			t.Errorf("kept detail = %q, want %s", d, want)
		}
	}
}

func TestGCKeepsOrphansWhenTheForgeDoesNotAnswer(t *testing.T) {
	a, _, g, _ := gcWorld(t)
	f := &searchForge{err: errors.New("gh: not logged in")}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"x-orphan", "x-gone"} {
		if d := gcKeptDetail(out, id); !strings.Contains(d, "forge unanswered") {
			t.Errorf("%s kept detail = %q", id, d)
		}
		if liveSHA(t, a, id) == "" {
			t.Errorf("gc deleted %s's ref on an unanswered forge", id)
		}
	}
	if len(f.asked) != 1 {
		t.Errorf("a dead forge is asked once: %v", f.asked)
	}
	if !slices.Contains(out.Warnings, intent.GCForgeUnanswered) {
		t.Errorf("warnings = %v", out.Warnings)
	}
	// The closed beads' refs predate their close: no evidence is read.
	if got := gcIDs(out.Deleted); got != "x-closed,x-landed" {
		t.Errorf("deleted = %q", got)
	}
}

// A forge that refuses to search this repository warns about the remote's
// URL, not the CLI's login.
func TestGCSaysWhenTheForgeCannotSearchTheRepository(t *testing.T) {
	_, _, g, _ := gcWorld(t)
	f := &searchForge{err: fmt.Errorf("%w: no repository", forge.ErrCannotSearch)}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if d := gcKeptDetail(out, "x-orphan"); !strings.Contains(d, "forge cannot search") {
		t.Errorf("kept detail = %q", d)
	}
	if !slices.Contains(out.Warnings, intent.GCForgeCannotSearch) || slices.Contains(out.Warnings, intent.GCForgeUnanswered) {
		t.Errorf("warnings = %v", out.Warnings)
	}
}

func TestGCDeletesAnOrphanWithNoWorkAfterAskingTheForge(t *testing.T) {
	a, _, g, _ := gcWorld(t)
	f := &searchForge{mrs: map[string][]forge.MR{
		"x-orphan": {{URL: "https://github.com/o/r/pull/4", Title: "x-orphan attempt", State: "closed"}},
	}}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if got := gcIDs(out.Deleted); got != "x-closed,x-gone,x-landed,x-orphan" || out.Negative() {
		t.Fatalf("deleted = %q: %+v", got, out)
	}
	for _, id := range []string{"x-orphan", "x-gone"} {
		// A real run asks only under the bead lock: once per ref.
		if n := slices.Index(f.asked, id); n < 0 || slices.Index(f.asked[n+1:], id) >= 0 {
			t.Errorf("forge asked about %s %d times: %v", id, n, f.asked)
		}
		if liveSHA(t, a, id) != "" {
			t.Errorf("%s's ref survived gc", id)
		}
	}
	if slices.Contains(out.Warnings, intent.ReapNoForge) {
		t.Errorf("warned of no forge with one: %v", out.Warnings)
	}
}

// A closed bead's ref newer than the bead's last ledger change may be the
// claim of a reopened bead, however old the ref; one older than the change is
// the leftover of a closed bead, whatever branches it has.
func TestGCChecksWorkOnAClosedBeadWhoseRefIsNewerThanItsLedgerChange(t *testing.T) {
	a, c, g, bd := gcWorld(t)
	bd.beads["x-orphan"].Status = "closed" // Updated stays at the fixture's old date, before the 3h-old ref
	pushBranch(t, c, "work/x-orphan")
	pushBranch(t, c, "work/x-closed") // x-closed was closed after its ref was written
	out, err := intent.GC(bg, g.env, intent.GCOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if d := gcKeptDetail(out, "x-orphan"); !strings.Contains(d, "branch work/x-orphan") {
		t.Errorf("kept detail = %q; out = %+v", d, out)
	}
	if liveSHA(t, a, "x-orphan") == "" {
		t.Error("gc deleted a reopened claim's ref with a branch")
	}
	if !strings.Contains(gcIDs(out.Deleted), "x-closed") {
		t.Errorf("deleted = %q", gcIDs(out.Deleted))
	}

	// With no evidence, the same ref goes, as closed.
	_, _, g2, bd2 := gcWorld(t)
	bd2.beads["x-orphan"].Status = "closed"
	out, err = intent.GC(bg, g2.env, intent.GCOpts{Only: []string{"x-orphan"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Deleted) != 1 || out.Deleted[0].ID != "x-orphan" || out.Deleted[0].Why != intent.GCClosed {
		t.Fatalf("%+v", out)
	}
}

// The evidence is read again under the bead's lock, on a fresh branch listing
// and a fresh forge search: work that appeared since keeps the ref.
func TestGCReChecksWorkUnderTheLock(t *testing.T) {
	for _, tc := range []struct {
		name   string
		branch bool
	}{{"branch", true}, {"forge", false}} {
		t.Run(tc.name, func(t *testing.T) {
			_, c, g, bd := gcWorld(t)
			f := &searchForge{}
			if !tc.branch {
				// A real run's only search is under the lock.
				f.mrs = map[string][]forge.MR{"x-orphan": {{URL: "https://github.com/o/r/pull/8", Title: "x-orphan", State: "open"}}}
			}
			shows := 0
			prev := bd.fail
			bd.fail = func(args []string) error {
				if args[0] == "show" && args[1] == "x-orphan" {
					if shows++; shows == 2 && tc.branch { // the re-read under the lock
						pushBranch(t, c, "work/x-orphan")
					}
				}
				return prev(args)
			}
			out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}, Forge: f})
			if err != nil {
				t.Fatal(err)
			}
			if d := gcKeptDetail(out, "x-orphan"); !strings.Contains(d, "shows work") || len(out.Deleted) != 0 || !out.Negative() {
				t.Fatalf("%+v", out)
			}
			if liveSHA(t, c, "x-orphan") == "" {
				t.Error("gc deleted a ref whose work appeared under the lock")
			}
		})
	}
}

// A branch listing that fails is no verdict: the refs that need one are
// listed under failed, and nothing else is held up.
func TestGCListsAnOrphanAsFailedWhenBranchesCannotBeListed(t *testing.T) {
	a, _, g, _ := gcWorld(t)
	g.env.Lock.Git = &headsFail{Git: g.env.Lock.Git, n: 1}
	out, _ := intent.GC(bg, g.env, intent.GCOpts{})
	if got := gcIDs(out.Failed); got != "x-gone,x-orphan" || !out.Negative() {
		t.Fatalf("failed = %q: %+v", got, out)
	}
	if !strings.Contains(out.Failed[0].Detail, "branches could not be listed") {
		t.Errorf("detail = %q", out.Failed[0].Detail)
	}
	for _, id := range []string{"x-orphan", "x-gone"} {
		if liveSHA(t, a, id) == "" {
			t.Errorf("gc deleted %s's ref unchecked", id)
		}
	}
	if got := gcIDs(out.Deleted); got != "x-closed,x-landed" {
		t.Errorf("deleted = %q", got)
	}

	// Under the lock too: a listing that fails there deletes nothing.
	_, _, g2, _ := gcWorld(t)
	g2.env.Lock.Git = &headsFail{Git: g2.env.Lock.Git, n: 2}
	out, err := intent.GC(bg, g2.env, intent.GCOpts{Only: []string{"x-orphan"}})
	if err == nil || len(out.Deleted) != 0 || gcIDs(out.Failed) != "x-orphan" || !strings.HasPrefix(out.Failed[0].Detail, "re-check: ") {
		t.Fatalf("err = %v, out = %+v", err, out)
	}
}

// A preview with too little time left for a forge search lists the ref under
// failed, not kept on a search the deadline would cut short.
func TestGCPreviewWithNoTimeForTheForgeListsTheRefAsFailed(t *testing.T) {
	_, _, g, _ := gcWorld(t)
	f := &searchForge{block: true}
	ctx, cancel := context.WithTimeout(bg, 5*time.Second)
	defer cancel()
	out, err := intent.GC(ctx, g.env, intent.GCOpts{DryRun: true, Only: []string{"x-orphan"}, Forge: f, ForgeClock: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Failed) != "x-orphan" || !strings.HasPrefix(out.Failed[0].Detail, "not reached") || len(out.Kept)+len(out.WouldDelete)+len(out.Skipped) != 0 {
		t.Fatalf("%+v", out)
	}
	if len(f.asked) != 0 {
		t.Errorf("searched with no time for it: %v", f.asked)
	}
}

// A re-check under the lock that the deadline cuts short deletes nothing and
// is no error: the ref waits for the next run.
func TestGCReCheckCutShortUnderTheLockDeletesNothing(t *testing.T) {
	_, c, g, bd := gcWorld(t)
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	shows := 0
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "show" && args[1] == "x-orphan" {
			if shows++; shows == 2 { // the re-read under the lock
				cancel()
			}
		}
		return prev(args)
	}
	out, err := intent.GC(ctx, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Failed) != "x-orphan" || out.Failed[0].Detail != "re-check: not reached: the command's time ran out; run gc again" || len(out.Deleted)+len(out.Skipped) != 0 {
		t.Fatalf("%+v", out)
	}
	if liveSHA(t, c, "x-orphan") == "" {
		t.Error("gc deleted a ref whose re-check was cut short")
	}
}

// Evidence that cannot be read keeps the ref, as in reap, and says so rather
// than claim the bead shows work.
func TestGCKeepsAnOrphanWhoseEvidenceCannotBeRead(t *testing.T) {
	_, _, g, bd := gcWorld(t)
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "comments" && args[1] == "x-orphan" {
			return errors.New("dolt: database is locked")
		}
		return prev(args)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: true, Only: []string{"x-orphan"}})
	if err != nil {
		t.Fatal(err)
	}
	if d := gcKeptDetail(out, "x-orphan"); !strings.HasPrefix(d, "its work evidence could not be read, so kept: ") || strings.Contains(d, "shows work") {
		t.Fatalf("kept detail = %q: %+v", d, out)
	}
}

// An id --only named that gc lists under failed is not listed under skipped
// too.
func TestGCOnlyListsAFailedRefOnce(t *testing.T) {
	_, _, g, _ := gcWorld(t)
	g.env.Lock.Git = &headsFail{Git: g.env.Lock.Git, n: 1}
	out, _ := intent.GC(bg, g.env, intent.GCOpts{DryRun: true, Only: []string{"x-orphan"}})
	if gcIDs(out.Failed) != "x-orphan" || len(out.Skipped) != 0 {
		t.Fatalf("%+v", out)
	}
}

// gc reads reap's forge evidence, the listing included: a merge request that
// names the bead only in its branch keeps the ref. A preview lists once; a
// real run lists again under each ref's lock, so one opened since counts.
func TestGCKeepsARefNamedOnlyInAnMRsBranch(t *testing.T) {
	a, _, g, _ := gcWorld(t)
	gone := forge.MR{URL: forkPR, Title: "some work", Branch: "work/x-gone", State: "open"}
	f := &searchForge{recent: []forge.MR{gone}}
	out, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if d := gcKeptDetail(out, "x-gone"); !strings.Contains(d, "mr "+forkPR) || f.listed != 1 {
		t.Fatalf("x-gone kept detail = %q, %d listings: %+v", d, f.listed, out)
	}
	f = &searchForge{recent: []forge.MR{gone}}
	out, err = intent.GC(bg, g.env, intent.GCOpts{Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if d := gcKeptDetail(out, "x-gone"); !strings.Contains(d, "mr "+forkPR) || liveSHA(t, a, "x-gone") == "" {
		t.Fatalf("x-gone kept detail = %q: %+v", d, out)
	}
	if f.listed != len(f.asked) {
		t.Errorf("a real run lists with each search: %d listings, searches %v", f.listed, f.asked)
	}
}

// A listing that fails keeps the ref, as a failed search does.
func TestGCKeepsRefsWhenTheListingFails(t *testing.T) {
	a, _, g, _ := gcWorld(t)
	f := &searchForge{recentErr: errors.New("gh: HTTP 502")}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if d := gcKeptDetail(out, "x-orphan") + gcKeptDetail(out, "x-gone"); !strings.Contains(d, "forge unanswered") || !strings.Contains(d, "forge listing: gh: HTTP 502") {
		t.Errorf("kept details = %q", d)
	}
	if liveSHA(t, a, "x-orphan") == "" || liveSHA(t, a, "x-gone") == "" || !slices.Contains(out.Warnings, intent.GCForgeUnanswered) {
		t.Errorf("refs or warning: %+v", out)
	}
}

// closedWithPastWork makes x-orphan a closed bead whose 3h-old ref is newer
// than its last ledger change (closed), so gc reads its work evidence, and
// gives it only the evidence its own landing left before the close: a needs-
// land label, a landed ref, the merge request in its notes and in a comment
// made before the close, its branch at the landed commit, and on the forge
// the merge request that merged it (a few minutes after the close, as a forge
// whose clock runs ahead may stamp it).
func closedWithPastWork(t *testing.T) (c, g *rig, bd *fakeBD, f *searchForge, closed time.Time) {
	t.Helper()
	_, c, g, bd = gcWorld(t)
	n := bd.beads["x-orphan"]
	closed = n.Updated
	pushBranch(t, c, "work/x-orphan")
	n.Status, n.Labels = "closed", []string{"needs-land"}
	landAs(t, bd, git(t, c.dir, "rev-parse", "HEAD"), "C")
	n.Notes = "MR: https://github.com/o/r/pull/3"
	n.Comments = []string{"landed in PR #3"}
	n.CommentTimes = []time.Time{closed.Add(-time.Hour)}
	f = &searchForge{mrs: map[string][]forge.MR{"x-orphan": {{URL: "https://github.com/o/r/pull/3", Title: "x-orphan: the work", State: "merged", MergedAt: closed.Add(5 * time.Minute)}}}}
	return c, g, bd, f, closed
}

// landAs records on x-orphan one landing of sha by run, as bops land does.
func landAs(t *testing.T, bd *fakeBD, sha, run string) {
	t.Helper()
	bd.beads["x-orphan"].Metadata = json.RawMessage(`{"bops":{"landed":[{"ref":"https://github.com/o/r/pull/3","sha":"` + sha + `","run":"` + run + `","at":"t"}]}}`)
}

// A closed bead's own landing stays on the ledger and the forge for good: it
// is no sign that the ref is a reopened claim, so it does not keep the ref.
func TestGCDeletesAClosedBeadsRefWhoseOnlyWorkPredatesItsClose(t *testing.T) {
	for _, tc := range []struct {
		name  string
		add   func(t *testing.T, c *rig, bd *fakeBD, f *searchForge)
		fetch bool                       // gc's clone has fetched origin since the landing
		after func(t *testing.T, c *rig) // runs after the fetch
	}{
		{name: "full landed sha"},
		{name: "landed branch fetched into the clone", fetch: true},
		// Landed twice, by another run and then the ref's: the first
		// landing's branch is the bead's past too.
		{name: "an earlier run's landing", add: func(t *testing.T, c *rig, bd *fakeBD, _ *searchForge) {
			sha := git(t, c.dir, "rev-parse", "HEAD")
			bd.beads["x-orphan"].Metadata = json.RawMessage(`{"bops":{"landed":[{"ref":"https://github.com/o/r/pull/2","sha":"` + sha + `","run":"R1","at":"t"},{"ref":"https://github.com/o/r/pull/3","sha":"0123456789abcdef","run":"C","at":"t"}]}}`)
		}},
		// A later follow-up or revert may name the bead in its title.
		{name: "a later merge request naming it only in its title", add: func(_ *testing.T, _ *rig, _ *fakeBD, f *searchForge) {
			f.mrs["x-orphan"] = append(f.mrs["x-orphan"], forge.MR{URL: "https://github.com/o/r/pull/7", Title: "revert x-orphan", Branch: "revert-7", State: "merged", MergedAt: time.Now()})
		}},
		// A review fix pushed after land, fetched here, then the branch
		// deleted on the forge: origin, listed live, is the truth.
		{name: "a fetched branch since deleted", fetch: true, add: func(t *testing.T, c *rig, _ *fakeBD, _ *searchForge) {
			pushBranch(t, c, "work/x-orphan")
		}, after: func(t *testing.T, c *rig) {
			git(t, c.dir, "push", "-q", "origin", ":refs/heads/work/x-orphan")
		}},
		{name: "a child's merge request", add: func(_ *testing.T, _ *rig, _ *fakeBD, f *searchForge) {
			f.mrs["x-orphan"] = append(f.mrs["x-orphan"], forge.MR{URL: "https://github.com/o/r/pull/6", Title: "x-orphan.1: a child", Branch: "work/x-orphan.1", State: "open"})
		}},
		{name: "abbreviated landed sha", add: func(t *testing.T, c *rig, bd *fakeBD, _ *searchForge) {
			landAs(t, bd, strings.ToUpper(git(t, c.dir, "rev-parse", "HEAD")[:7]), "C")
		}},
		// An epic's branch, or one naming the id's suffix alone, is not
		// this bead's own work.
		{name: "branch not naming the whole id", add: func(t *testing.T, c *rig, _ *fakeBD, f *searchForge) {
			pushBranch(t, c, "fix/orphan")
			f.mrs["x-orphan"] = append(f.mrs["x-orphan"], forge.MR{URL: "https://github.com/o/r/pull/5", Title: "fix", Branch: "fix/orphan", State: "open"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, g, bd, f, _ := closedWithPastWork(t)
			if tc.add != nil {
				tc.add(t, c, bd, f)
			}
			if tc.fetch {
				git(t, g.dir, "fetch", "-q", "origin")
			}
			if tc.after != nil {
				tc.after(t, c)
			}
			out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}, Forge: f})
			if err != nil {
				t.Fatal(err)
			}
			if len(out.Deleted) != 1 || out.Deleted[0].ID != "x-orphan" || out.Deleted[0].Why != intent.GCClosed || out.Negative() {
				t.Fatalf("%+v", out)
			}
			if !slices.Contains(f.asked, "x-orphan") {
				t.Errorf("the forge was not asked: %v", f.asked)
			}
			if liveSHA(t, c, "x-orphan") != "" {
				t.Error("the ref survived gc")
			}
		})
	}
}

// Work that may be newer than the close still keeps a closed bead's ref: it
// may be a reopened bead's claim whose ledger write has not arrived.
func TestGCKeepsAClosedBeadsRefWithWorkSinceItsClose(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		add        func(t *testing.T, c *rig, bd *fakeBD, f *searchForge, closed time.Time)
		inG        func(t *testing.T, g *rig) // runs in gc's clone
		holder     bool                       // gc runs from the clone that holds the ref
	}{
		// Another remote may have moved on since its last fetch.
		{name: "a fork's last fetch at the landed commit", want: "remote fork (last fetch)", inG: func(t *testing.T, g *rig) {
			git(t, g.dir, "remote", "add", "fork", git(t, g.dir, "remote", "get-url", "origin"))
			git(t, g.dir, "fetch", "-q", "fork")
		}},
		// A worktree may hold uncommitted work on any commit.
		{name: "a worktree on the landed branch", want: "worktree ", inG: func(t *testing.T, g *rig) {
			git(t, g.dir, "fetch", "-q", "origin", "work/x-orphan:work/x-orphan")
			git(t, g.dir, "worktree", "add", "-q", t.TempDir()+"/wt", "work/x-orphan")
		}},
		{name: "open merge request", want: "pull/4 (open", add: func(_ *testing.T, _ *rig, _ *fakeBD, f *searchForge, _ time.Time) {
			f.mrs["x-orphan"] = append(f.mrs["x-orphan"], forge.MR{URL: "https://github.com/o/r/pull/4", Title: "x-orphan again", State: "open"})
		}},
		{name: "merged after the close", want: "pull/4 (merged", add: func(_ *testing.T, _ *rig, _ *fakeBD, f *searchForge, closed time.Time) {
			f.mrs["x-orphan"] = append(f.mrs["x-orphan"], forge.MR{URL: "https://github.com/o/r/pull/4", Title: "again", Branch: "fix/x-orphan", State: "merged", MergedAt: closed.Add(time.Hour)})
		}},
		{name: "merge time unknown", want: "pull/4 (merged", add: func(_ *testing.T, _ *rig, _ *fakeBD, f *searchForge, _ time.Time) {
			f.mrs["x-orphan"] = append(f.mrs["x-orphan"], forge.MR{URL: "https://github.com/o/r/pull/4", Title: "again", Branch: "fix/x-orphan", State: "merged"})
		}},
		{name: "new branch", want: "branch fix/x-orphan", add: func(t *testing.T, c *rig, _ *fakeBD, _ *searchForge, _ time.Time) {
			pushBranch(t, c, "fix/x-orphan")
		}},
		{name: "landed branch moved on", want: "branch work/x-orphan", add: func(t *testing.T, c *rig, _ *fakeBD, _ *searchForge, _ time.Time) {
			pushBranch(t, c, "work/x-orphan")
		}},
		{name: "comment since the close", want: `mr invalid-ref:PR\x20\x234`, add: func(_ *testing.T, _ *rig, bd *fakeBD, _ *searchForge, closed time.Time) {
			n := bd.beads["x-orphan"]
			n.Comments, n.CommentTimes = append(n.Comments, "reopened: PR #4"), append(n.CommentTimes, closed.Add(time.Hour))
		}},
		{name: "comment of unknown time", want: `mr invalid-ref:PR\x20\x234`, add: func(_ *testing.T, _ *rig, bd *fakeBD, _ *searchForge, _ time.Time) {
			n := bd.beads["x-orphan"]
			n.Comments, n.CommentTimes = []string{"reopened: PR #4"}, nil
		}},
		{name: "live hold", want: "held by run C", holder: true},
		// Another run on the landed commit may be a reopened bead's claim.
		{name: "another run's landed commit", want: "branch work/x-orphan", add: func(t *testing.T, c *rig, bd *fakeBD, _ *searchForge, _ time.Time) {
			landAs(t, bd, git(t, c.dir, "rev-parse", "HEAD"), "other-run")
		}},
		{name: "landed sha too short to match", want: "branch work/x-orphan", add: func(t *testing.T, c *rig, bd *fakeBD, _ *searchForge, _ time.Time) {
			landAs(t, bd, git(t, c.dir, "rev-parse", "HEAD")[:6], "C")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, g, bd, f, closed := closedWithPastWork(t)
			if tc.add != nil {
				tc.add(t, c, bd, f, closed)
			}
			if tc.inG != nil {
				tc.inG(t, g)
			}
			env := g.env
			if tc.holder {
				env = c.env
			}
			out, err := intent.GC(bg, env, intent.GCOpts{Only: []string{"x-orphan"}, Forge: f})
			if err != nil {
				t.Fatal(err)
			}
			if d := gcKeptDetail(out, "x-orphan"); !strings.Contains(d, tc.want) || len(out.Deleted) != 0 {
				t.Fatalf("kept detail = %q, want %q: %+v", d, tc.want, out)
			}
			if d := gcKeptDetail(out, "x-orphan"); strings.Contains(d, "pull/3") || strings.Contains(d, "needs-land") {
				t.Errorf("the closed bead's own landing is listed as work: %q", d)
			}
			if liveSHA(t, c, "x-orphan") == "" {
				t.Error("gc deleted a ref with work since the close")
			}
		})
	}
}
