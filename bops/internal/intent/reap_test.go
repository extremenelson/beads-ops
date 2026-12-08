package intent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// reapWorld has A claim each id, then shows B a ledger where those claims are
// A's and three hours old: what B sees of a dead run on another machine.
func reapWorld(t *testing.T, ids ...string) (a, b *rig, bdB *fakeBD) {
	t.Helper()
	remote := bareRemote(t)
	bdA, bdB := newBD(), newBD()
	for _, id := range ids {
		bdA.add(id)
		bdB.add(id)
	}
	a, b = client(t, remote, "A", bdA), client(t, remote, "B", bdB)
	for _, id := range ids {
		mustClaim(t, a, id)
		n := bdB.beads[id]
		n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:A"}
	}
	later(b, 3*time.Hour)
	return a, b, bdB
}

// pushBranch puts a branch with one commit on A's remote.
func pushBranch(t *testing.T, r *rig, name string) {
	t.Helper()
	git(t, r.dir, "-c", "user.name=t", "-c", "user.email=t@invalid", "commit", "-q", "--allow-empty", "-m", "work")
	git(t, r.dir, "push", "-q", "origin", "HEAD:refs/heads/"+name)
}

func reapIDs(ds []intent.ReapDone) string {
	var s []string
	for _, d := range ds {
		s = append(s, d.ID)
	}
	return strings.Join(s, ",")
}

// reapReasons is the reasons of ds, comma-separated.
func reapReasons(ds []intent.ReapDone) string {
	var s []string
	for _, d := range ds {
		s = append(s, d.Reason)
	}
	return strings.Join(s, ",")
}

func TestReapDryRunListsOnlyClaimsWithNoWorkAndWritesNothing(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-idle", "x-branch", "x-mr", "x-land")
	pushBranch(t, a, "fix/some-slug-branch")
	bdB.beads["x-mr"].Comments = []string{"MR: https://gitlab.example.com/g/p/-/merge_requests/12 (abc1234)"}
	// Work left in a worktree on the holder's machine: no branch or MR here.
	bdB.beads["x-land"].Labels = append(bdB.beads["x-land"].Labels, "needs-land")
	bdB.calls = nil

	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := reapIDs(out.WouldRelease); got != "x-idle" || len(out.Released) != 0 || !out.DryRun {
		t.Fatalf("would_release = %q, want x-idle: %+v", got, out)
	}
	kept := map[string]string{}
	for _, k := range out.Kept {
		kept[k.ID] = strings.Join(k.Evidence, ";")
	}
	if !strings.Contains(kept["x-branch"], "branch fix/some-slug-branch (remote origin)") {
		t.Errorf("x-branch evidence = %q", kept["x-branch"])
	}
	if !strings.Contains(kept["x-mr"], "mr https://gitlab.example.com/g/p/-/merge_requests/12") {
		t.Errorf("x-mr evidence = %q", kept["x-mr"])
	}
	if kept["x-land"] != "label needs-land" {
		t.Errorf("x-land evidence = %q", kept["x-land"])
	}
	if out.Warnings[0] != intent.ReapNotSeen {
		t.Errorf("warnings = %v, want the other-machine caveat first", out.Warnings)
	}
	for _, id := range []string{"x-idle", "x-branch", "x-mr", "x-land"} {
		if bdB.wrote(id) {
			t.Errorf("dry run wrote %s: %v", id, bdB.calls)
		}
	}
	if sha := liveSHA(t, a, "x-idle"); sha == "" {
		t.Error("dry run removed the claim ref")
	}
}

func TestReapReleasesAnIdleClaimWithANote(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-idle", "x-branch")
	pushBranch(t, a, "work/x-branch")

	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if reapIDs(out.Released) != "x-idle" || len(out.Failed) != 0 || len(out.Kept) != 1 || out.Kept[0].ID != "x-branch" {
		t.Fatalf("%+v", out)
	}
	n := bdB.beads["x-idle"]
	if n.Status != "open" || n.Assignee != "" {
		t.Errorf("ledger after reap = %+v", n)
	}
	all := strings.Join(n.Comments, "\n")
	if !strings.Contains(all, "takeover=A") || !strings.Contains(all, "Reaped: the claim by tester (run A)") || !strings.Contains(all, "NEXT:") {
		t.Errorf("comments = %v", n.Comments)
	}
	if sha, _, err := b.env.Lock.Live(bg, "x-idle"); err != nil || sha != "" {
		t.Errorf("claim ref after reap = %q, %v; want gone", sha, err)
	}
	if bdB.beads["x-branch"].Assignee != "tester" || bdB.wrote("x-branch") {
		t.Errorf("kept claim was touched: %+v", bdB.beads["x-branch"])
	}
}

func TestReapKeepsAClaimRefreshedSinceStaleReadIt(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1")
	// A notes between B's stale read and B's takeover: claim --force sees the
	// fresh ref and refuses, so reap reports it and writes nothing.
	// A's clock moves with B's, so the note stamps the ref three hours on.
	later(a, 3*time.Hour)
	a.env.Lock.Now = a.env.Now // the ref's at comes from the lock's clock
	b.git.afterSeen = func() {
		if out, err := intent.Note(bg, a.env, "x-1", "still here\n\nNEXT: finish"); err != nil || out.Outcome != "noted" {
			t.Errorf("note: %+v, %v", out, err)
		}
	}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if err != nil {
		t.Fatal(err)
	}
	// The holder came back: nothing failed, so the run is not negative.
	if len(out.Released) != 0 || len(out.Failed) != 0 || len(out.Skipped) != 1 || out.Skipped[0].Outcome != intent.OutcomeRefused ||
		!strings.Contains(out.Skipped[0].Detail, "changed since this run judged it stale") || out.Skipped[0].Reason != intent.ReapMoved || out.Negative() {
		t.Fatalf("want the takeover refused and listed under skipped: %+v", out)
	}
	if bdB.beads["x-1"].Assignee != "tester" || bdB.beads["x-1"].Status != "in_progress" {
		t.Errorf("ledger = %+v", bdB.beads["x-1"])
	}
}

func TestReapReleasesNothingWhenBranchesCannotBeListed(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1")
	b.git.offline = true

	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if err == nil || !strings.Contains(err.Error(), "nothing was released") {
		t.Fatalf("err = %v, out = %+v", err, out)
	}
	if len(out.Released) != 0 || bdB.wrote("x-1") {
		t.Errorf("wrote while blind: %+v %v", out, bdB.calls)
	}
}

func TestReapNeedsTheLock(t *testing.T) {
	_, b, _ := reapWorld(t, "x-1")
	b.env.LockOff = true
	if _, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true}); err == nil {
		t.Fatal("reap ran with the lock off")
	}
}

func TestBranchNamesBead(t *testing.T) {
	for _, tc := range []struct {
		branch, id string
		want       bool
	}{
		{"work/bops-n71", "bops-n71", true},
		{"fix/bead-loop-publish-retry-p5s15", "development-collaboration-p5s15", true},
		{"feat/bead-prep-not-slingable-pass-zzqa16", "development-collaboration-zzqa.16", true},
		{"feat/x-zzqa.16", "development-collaboration-zzqa.16", true},
		{"chore/BOPS-N71-export", "bops-n71", true},
		{"work/bops-n711", "bops-n71", false},
		{"fix/n71-later", "bops-n71", true}, // the suffix as any token
		{"main", "bops-n71", false},
		{"work/abops-n71", "bops-n71", true},    // the suffix as a token: a false match only keeps a claim
		{"work/bops-n71.fix", "bops-n71", true}, // '.' bounds a token
		{"work/bops-n71", "bops-n71.2", true},   // a child's work on its parent's branch
		{"x-det", "x-det", true},                // a worktree directory
		{"wt-sibling", "x-hold", false},
		// A short numeric suffix between dots is a version, not the bead.
		{"dependabot/npm_and_yarn/foo-1.12.0", "bops-12", false},
		{"foo-12.0", "bops-12", true}, // a dot on one side only still counts
		{"fix/12.wip", "bops-12", true},
		{"release-12.1", "bops-12", true},
		{"feat/1.2.wip", "bops-1.2", true}, // a child's dotted part still counts
		{"work/bops-12", "bops-12", true},
		{"fix/12", "bops-12", true}, // bounded otherwise it still counts
		{"12-login", "bops-12", true},
		{"release-12", "bops-12", true}, // indistinguishable from fix-12: kept
		{"work/bops-12.3", "bops-12.3", true},
		{"lib-1.123.0", "bops-123", true}, // three digits count even between dots
		{"v1.a1.0", "bops-a1", true},      // so does a letter
	} {
		if got := intent.BranchNamesBead(tc.branch, tc.id); got != tc.want {
			t.Errorf("BranchNamesBead(%q, %q) = %v, want %v", tc.branch, tc.id, got, tc.want)
		}
	}
}

// commit makes one empty commit in dir.
func commit(t *testing.T, dir string) {
	t.Helper()
	git(t, dir, "-c", "user.name=t", "-c", "user.email=t@invalid", "commit", "-q", "--allow-empty", "-m", "work")
}

func keptEvidence(out *intent.ReapOut) map[string]string {
	m := map[string]string{}
	for _, k := range out.Kept {
		m[k.ID] = strings.Join(k.Evidence, ";")
	}
	return m
}

func TestReapSeesLocalBranchesDetachedWorktreesAndLiveHolds(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-idle", "x-loc", "x-det")
	commit(t, b.dir)
	git(t, b.dir, "branch", "fix/never-pushed-loc")
	git(t, b.dir, "worktree", "add", "-q", "--detach", filepath.Join(filepath.Dir(b.dir), "x-det"))
	// A sibling worktree of B's clone holds x-hold, under a branch and a
	// directory that do not name it: only the clone's hold store knows.
	sib := filepath.Join(filepath.Dir(b.dir), "wt-sibling")
	git(t, b.dir, "worktree", "add", "-q", "-b", "feature/unrelated", sib)
	c := rigAt(t, sib, "C", bdB)
	bdB.add("x-hold")
	mustClaim(t, c, "x-hold") // made now, so three hours old to B
	if err := b.store.Refresh(); err != nil {
		t.Fatal(err)
	}

	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := reapIDs(out.WouldRelease); got != "x-idle" {
		t.Fatalf("would_release = %q, want x-idle: %+v", got, out)
	}
	ev := keptEvidence(out)
	for id, want := range map[string]string{
		"x-loc":  "branch fix/never-pushed-loc (local)",
		"x-det":  "(worktree directory ",
		"x-hold": "hold of run C in live worktree ", // the path may be resolved (/private on macOS)
	} {
		if !strings.Contains(ev[id], want) {
			t.Errorf("%s evidence = %q, want it to contain %q", id, ev[id], want)
		}
	}
}

func TestReapKeepsWorkThatArrivesWithTheTakeoversPull(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1")
	pulls := 0
	bdB.onPull = func() { // the second pull is claim --force's
		if pulls++; pulls == 2 {
			n := bdB.beads["x-1"]
			n.Labels = append(n.Labels, "needs-land")
		}
	}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Released) != 0 || len(out.Failed) != 1 || out.Failed[0].Outcome != intent.OutcomeHeld ||
		!strings.Contains(out.Failed[0].Detail, "found work: label needs-land") ||
		!strings.Contains(out.Failed[0].Detail, "this run now holds x-1") || !out.Negative() {
		t.Fatalf("%+v", out)
	}
	if n := bdB.beads["x-1"]; n.Status != "in_progress" || n.Assignee != "tester" {
		t.Errorf("the taken-over bead must stay held, not go back to the pool: %+v", n)
	}
}

func TestReapEvidenceSources(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-gh", "x-landed", "x-landnote", "x-notes", "x-desc", "x-ac", "x-bare", "x-pr", "x-bang",
		"x-mr", "x-paren", "x-port", "x-repo", "x-none", "x-shurl", "x-shland")
	bdB.beads["x-gh"].Comments = []string{"PR at https://github.com/o/r/pull/7 for review"}
	bdB.beads["x-notes"].Notes = "see https://bitbucket.example.com/p/r/pull-requests/3"
	bdB.beads["x-landed"].Metadata = json.RawMessage(`{"bops":{"landed":[{"ref":"https://github.com/o/r/pull/8","sha":"abc","run":"A","at":"t"}]}}`)
	bdB.beads["x-landnote"].Metadata = json.RawMessage(`{"bops":{"landed":[{"ref":"note:rotated-key","sha":"abc","run":"A","at":"t"}]}}`)
	bdB.beads["x-desc"].Description = "Opened https://gitlab.example.com/g/p/-/merge_requests/9."
	bdB.beads["x-ac"].Acceptance = "Merged as https://github.com/o/r/pull/10"
	// References without a scheme.
	bdB.beads["x-bare"].Notes = "pushed: github.com/o/r/pull/12"
	bdB.beads["x-pr"].Comments = []string{"opened PR #128 upstream"}
	bdB.beads["x-bang"].Comments = []string{"see !45 for the fix"}
	bdB.beads["x-mr"].Comments = []string{"merged as MR !46"}
	bdB.beads["x-paren"].Notes = "landed (!47)"
	bdB.beads["x-port"].Notes = "gitlab.example.com:8443/g/p/-/merge_requests/3"
	bdB.beads["x-repo"].Notes = "opened `g/p!48`"
	// Ledger text anyone with write access sets: a URL or landed ref holding
	// shell metacharacters.
	bdB.beads["x-shurl"].Notes = "see https://github.com/o/r;`id`$x/pull/13"
	bdB.beads["x-shland"].Metadata = json.RawMessage(`{"bops":{"landed":[{"ref":"https://h/o/r/pull/9&id","sha":"abc","run":"A","at":"t"},{"ref":"x;$(id)","sha":"abc","run":"A","at":"t"}]}}`)
	bdB.beads["x-none"].Description = "wow!45 is no reference, nor issue #7 or o/r#8, xpr #5, PR\n#6 or v1.2"
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	ev := keptEvidence(out)
	for id, want := range map[string]string{
		"x-gh":       "mr https://github.com/o/r/pull/7",
		"x-landed":   "mr https://github.com/o/r/pull/8",
		"x-landnote": "landed note:rotated-key", // land --forge none: work, but no merge request
		"x-notes":    "mr https://bitbucket.example.com/p/r/pull-requests/3",
		"x-desc":     "mr https://gitlab.example.com/g/p/-/merge_requests/9",
		"x-ac":       "mr https://github.com/o/r/pull/10",
		// Not an http(s) URL: shown escaped, a GitLab short ref included.
		"x-bare":   "mr invalid-ref:github.com/o/r/pull/12",
		"x-pr":     `mr invalid-ref:PR\x20\x23128`,
		"x-bang":   `mr invalid-ref:\x2145`,
		"x-mr":     `mr invalid-ref:MR\x20\x2146`,
		"x-paren":  `mr invalid-ref:\x2147`,
		"x-port":   `mr invalid-ref:gitlab.example.com\x3a8443/g/p/-/merge_requests/3`,
		"x-repo":   `mr invalid-ref:g/p\x2148`,
		"x-shurl":  `mr invalid-ref:https\x3a//github.com/o/r\x3b\x60id\x60\x24x/pull/13`,
		"x-shland": `landed invalid-ref:x\x3b\x24\x28id\x29;mr invalid-ref:https\x3a//h/o/r/pull/9\x26id`,
	} {
		if ev[id] != want {
			t.Errorf("%s evidence = %q, want %q", id, ev[id], want)
		}
	}
	if reapIDs(out.WouldRelease) != "x-none" {
		t.Fatalf("would_release = %q, want x-none: %+v", reapIDs(out.WouldRelease), out)
	}
}

func TestReapLeavesOrphansAndItsOwnHold(t *testing.T) {
	for _, dry := range []bool{true, false} {
		a, b, bdB := reapWorld(t, "x-orphan")
		// B's ledger shows no claim on x-orphan though A's ref holds it.
		n := bdB.beads["x-orphan"]
		n.Status, n.Assignee, n.Labels = "open", "", nil
		bdB.add("x-own")
		later(b, 0)
		mustClaim(t, b, "x-own")
		later(b, 3*time.Hour)

		out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: dry})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Released) != 0 || len(out.Failed) != 0 || len(out.WouldRelease) != 0 || len(out.Skipped) != 0 {
			t.Fatalf("dry=%v: %+v", dry, out)
		}
		if ev := keptEvidence(out); !strings.Contains(ev["x-own"], "hold of run B") {
			t.Errorf("dry=%v: own hold evidence = %q", dry, ev["x-own"])
		}
		if sha := liveSHA(t, a, "x-orphan"); sha == "" {
			t.Errorf("dry=%v: reap removed an orphan ref", dry)
		}
	}
}

func TestReapReleasesALedgerClaimWithNoRef(t *testing.T) {
	_, b, bdB := reapWorld(t)
	n := bdB.add("x-raw")
	n.Status, n.Assignee, n.Labels = "in_progress", "someone", []string{"run:RAW"}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if reapIDs(out.Released) != "x-raw" || n.Status != "open" || n.Assignee != "" {
		t.Fatalf("%+v; ledger %+v", out, n)
	}
}

// badIDs are ids that fail lock.ValidateID: shell metacharacters, a
// backslash, and a leading '-' that bd would read as a flag.
var badIDs = []string{"x;$(id)", `a\b`, "-x-1"}

// badIDBD makes bd fail, as bdx does with its argv in the error, every call
// naming one of badIDs, and the forge fail every search.
func badIDBD(bd *fakeBD) *searchForge {
	prev := bd.fail
	bd.fail = func(args []string) error {
		for _, a := range args {
			if slices.Contains(badIDs, a) {
				return fmt.Errorf("bd %s: exit status 1: unknown flag", strings.Join(args, " "))
			}
		}
		if prev != nil {
			return prev(args)
		}
		return nil
	}
	return &searchForge{err: errors.New(`gh search prs "x-1": exit status 1`)}
}

// checkNoBadID fails when bd or the forge was handed one of badIDs, or when
// any text out shows one raw; and requires a warning naming each of want as
// lock.ShowID shows it.
func checkNoBadID(t *testing.T, bd *fakeBD, f *searchForge, out any, warnings []string, want ...string) {
	t.Helper()
	for _, c := range bd.calls {
		for _, a := range c {
			if slices.Contains(badIDs, a) {
				t.Errorf("bd was called with an invalid id: %q", c)
			}
		}
	}
	for _, q := range f.asked {
		if slices.Contains(badIDs, q) {
			t.Errorf("the forge was asked about an invalid id: %q", q)
		}
	}
	b, _ := json.Marshal(out)
	for _, raw := range []string{"$(", `a\\b`, `"-x-1"`, "-x-1 "} {
		if strings.Contains(string(b), raw) {
			t.Errorf("output shows %q raw: %s", raw, b)
		}
	}
	for _, id := range want {
		w := lock.ShowID(id) + ": " + intent.InvalidIDReason
		if !slices.Contains(warnings, w) {
			t.Errorf("no warning %q in %q", w, warnings)
		}
	}
}

// checkInvalidIDs requires invalid_ids to be exactly want: each raw id, shown
// as lock.ShowID shows it, with where it was seen, once.
func checkInvalidIDs(t *testing.T, label string, got []intent.InvalidID, want map[string][]string) {
	t.Helper()
	shown := map[string][]string{}
	for raw, seen := range want {
		shown[lock.ShowID(raw)] = seen
	}
	if len(got) != len(shown) {
		t.Errorf("%s: invalid_ids %+v, want %v", label, got, shown)
	}
	for k, g := range got {
		if seen, ok := shown[g.ID]; !ok || !slices.Equal(g.Seen, seen) {
			t.Errorf("%s: invalid_ids[%d] = %+v, want seen %v of %v", label, k, g, seen, shown)
		}
		if k > 0 && got[k-1].ID >= g.ID {
			t.Errorf("%s: invalid_ids not sorted and unique: %+v", label, got)
		}
	}
}

// A ledger claim or claim ref whose id is not a bead id is never passed to bd
// or the forge, so their errors cannot carry it and bd cannot read it as a
// flag; reap leaves it alone and warns, naming it as lock.ShowID does.
func TestReapNeverPassesAnInvalidIDToBDOrTheForge(t *testing.T) {
	for _, dry := range []bool{true, false} {
		a, b, bdB := reapWorld(t, "x-1")
		for _, id := range badIDs {
			n := bdB.add(id)
			n.Status, n.Assignee, n.Labels = "in_progress", "someone", []string{"run:RAW"}
		}
		for _, name := range []string{"y;$(id)", "-y-1"} { // a ref name may not hold a backslash
			git(t, a.dir, "push", "-q", "origin", liveSHA(t, a, "x-1")+":refs/bops/claims/"+name)
		}
		f := badIDBD(bdB)
		out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: dry, Forge: f})
		if err != nil {
			t.Fatalf("dry=%v: %v", dry, err)
		}
		if ev := keptEvidence(out); len(out.Kept) != 1 || !strings.HasPrefix(ev["x-1"], "forge unanswered") {
			t.Errorf("dry=%v: only x-1 should be kept, on the forge: %+v", dry, out)
		}
		if len(out.Released)+len(out.WouldRelease)+len(out.Failed)+len(out.Skipped) != 0 {
			t.Errorf("dry=%v: %+v", dry, out)
		}
		checkNoBadID(t, bdB, f, out, out.Warnings, append([]string{"y;$(id)", "-y-1"}, badIDs...)...)
		checkInvalidIDs(t, fmt.Sprintf("dry=%v", dry), out.InvalidIDs, map[string][]string{
			"y;$(id)": {intent.SeenRef}, "-y-1": {intent.SeenRef},
			"x;$(id)": {intent.SeenLedger}, `a\b`: {intent.SeenLedger}, "-x-1": {intent.SeenLedger}})
		if out.InvalidIDsTotal != 5 {
			t.Errorf("dry=%v: invalid_ids_total %d, want 5", dry, out.InvalidIDsTotal)
		}
		if out.Negative() {
			t.Errorf("dry=%v: invalid ids made reap negative: %+v", dry, out)
		}
		for _, id := range badIDs {
			if n := bdB.beads[id]; n.Assignee != "someone" || n.Status != "in_progress" {
				t.Errorf("dry=%v: reap released %q: %+v", dry, id, n)
			}
		}
	}
}

// Two invalid ids that share their first 128 bytes, which is all ShowID
// shows of them, are still two warnings and two invalid_ids entries; and
// every id is listed and warned about once up to InvalidIDsMax.
func TestStaleListsInvalidIDsSharingAShownPrefixApart(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1")
	long := strings.Repeat(";", 130)
	raw := []string{long + "a", long + "b"}
	for k := range intent.InvalidIDsMax - 2 {
		raw = append(raw, fmt.Sprintf("bad;%d", k))
	}
	want := map[string][]string{}
	for _, id := range raw {
		n := bdB.add(id)
		n.Status, n.Assignee = "in_progress", "someone"
		want[id] = []string{intent.SeenLedger}
	}
	st, err := intent.Stale(bg, b.env, intent.StaleOpts{AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	checkInvalidIDs(t, "stale", st.InvalidIDs, want)
	n := 0
	for _, w := range st.Warnings {
		if strings.HasSuffix(w, intent.InvalidIDReason) {
			n++
		}
	}
	if n != len(raw) {
		t.Errorf("%d invalid-id warnings, want %d: %q", n, len(raw), st.Warnings)
	}
	if st.InvalidIDsTotal != len(raw) || slices.Contains(st.Warnings, intent.InvalidIDsCapped) {
		t.Errorf("at the cap: invalid_ids_total %d, want %d, and no cap warning: %q", st.InvalidIDsTotal, len(raw), st.Warnings)
	}
}

// Past InvalidIDsMax invalid claim refs, stale, status, reap and gc each list
// and warn about the first InvalidIDsMax refs (in name order) and still every
// invalid bead, so junk refs cannot crowd the beads out; they warn once that
// the list is cut, and count every id, each once, in invalid_ids_total; none
// of it changes the exit status.
func TestInvalidIDsAreCappedButCounted(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1")
	push := []string{"push", "-q", "origin"}
	listed := map[string][]string{}
	var refs []string
	for k := range intent.InvalidIDsMax + 2 {
		name := fmt.Sprintf("bad;%02d", k)
		refs = append(refs, name)
		push = append(push, liveSHA(t, a, "x-1")+":refs/bops/claims/"+name)
		if k < intent.InvalidIDsMax {
			listed[name] = []string{intent.SeenRef}
		}
	}
	git(t, a.dir, push...)
	for _, id := range badIDs { // seen after every ref, but under the beads' own cap
		n := bdB.add(id)
		n.Status, n.Assignee = "in_progress", "someone"
		listed[id] = []string{intent.SeenLedger}
	}
	if strings.Count(intent.InvalidIDsCapped, fmt.Sprintf(" %d ", intent.InvalidIDsMax)) != 3 {
		t.Errorf("InvalidIDsCapped %q does not name InvalidIDsMax %d", intent.InvalidIDsCapped, intent.InvalidIDsMax)
	}
	total := len(refs) + len(badIDs)
	check := func(label string, ids []intent.InvalidID, n int, warnings []string) {
		t.Helper()
		checkInvalidIDs(t, label, ids, listed)
		if n != total {
			t.Errorf("%s: invalid_ids_total %d, want %d", label, n, total)
		}
		var warned []string
		capped := 0
		for _, w := range warnings {
			if id, ok := strings.CutSuffix(w, ": "+intent.InvalidIDReason); ok {
				warned = append(warned, id)
			}
			if w == intent.InvalidIDsCapped {
				capped++
			}
		}
		var want []string
		for _, id := range ids {
			want = append(want, id.ID)
		}
		slices.Sort(warned)
		if !slices.Equal(warned, want) || capped != 1 {
			t.Errorf("%s: want one warning per listed id and one cap warning; got %d cap warnings and %q", label, capped, warnings)
		}
	}
	st, err := intent.Stale(bg, b.env, intent.StaleOpts{AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	check("stale", st.InvalidIDs, st.InvalidIDsTotal, st.Warnings)
	for _, o := range []intent.StatusOpts{{}, {Mine: true, Stale: true}} {
		so, err := intent.Status(bg, b.env, o)
		if err != nil {
			t.Fatal(err)
		}
		check(fmt.Sprintf("status %+v", o), so.InvalidIDs, so.InvalidIDsTotal, so.Warnings)
	}
	ro, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: badIDBD(bdB)})
	if err != nil {
		t.Fatal(err)
	}
	check("reap", ro.InvalidIDs, ro.InvalidIDsTotal, ro.Warnings)
	if ro.Negative() {
		t.Errorf("reap: invalid ids made the run negative: %+v", ro)
	}
	// gc reads the refs a second time into the same set: still one warning
	// per id, one cap warning and each id counted once.
	gco, err := intent.GC(bg, b.env, intent.GCOpts{DryRun: true, Forge: badIDBD(bdB)})
	if err != nil {
		t.Fatal(err)
	}
	check("gc", gco.InvalidIDs, gco.InvalidIDsTotal, gco.Warnings)
	if gco.Negative() {
		t.Errorf("gc: invalid ids made the run negative: %+v", gco)
	}
}

// stale and status read the same snapshot: neither reads comments for an
// invalid id, and both warn.
func TestStaleAndStatusNeverPassAnInvalidIDToBD(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1")
	for _, id := range badIDs {
		n := bdB.add(id)
		n.Status, n.Assignee, n.Labels = "in_progress", "someone", []string{"run:RAW"}
	}
	for _, name := range []string{"-y-1", "-x-1"} { // -x-1 is a ledger claim too
		git(t, a.dir, "push", "-q", "origin", liveSHA(t, a, "x-1")+":refs/bops/claims/"+name)
	}
	f := badIDBD(bdB)
	st, err := intent.Stale(bg, b.env, intent.StaleOpts{AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := slices.Index(st.Warnings, lock.ShowID("-x-1")+": "+intent.InvalidIDReason); n < 0 ||
		slices.Contains(st.Warnings[n+1:], st.Warnings[n]) {
		t.Errorf("want one warning for -x-1, as ref and ledger claim: %q", st.Warnings)
	}
	if len(st.Stale) != 1 || st.Stale[0].ID != "x-1" || len(st.Orphans) != 0 {
		t.Errorf("stale: %+v", st)
	}
	checkNoBadID(t, bdB, f, st, st.Warnings, append([]string{"-y-1"}, badIDs...)...)
	checkInvalidIDs(t, "stale", st.InvalidIDs, map[string][]string{
		"-y-1": {intent.SeenRef}, "-x-1": {intent.SeenRef, intent.SeenLedger},
		"x;$(id)": {intent.SeenLedger}, `a\b`: {intent.SeenLedger}})
	bdB.calls = nil
	so, err := intent.Status(bg, b.env, intent.StatusOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(so.Claims) != 1 || so.Claims[0].ID != "x-1" {
		t.Errorf("status: %+v", so.Claims)
	}
	checkNoBadID(t, bdB, f, so, so.Warnings, append([]string{"-y-1"}, badIDs...)...)
	checkInvalidIDs(t, "status", so.InvalidIDs, map[string][]string{
		"-y-1": {intent.SeenRef}, "-x-1": {intent.SeenRef, intent.SeenLedger},
		"x;$(id)": {intent.SeenLedger}, `a\b`: {intent.SeenLedger}})
	if st.InvalidIDsTotal != 4 || so.InvalidIDsTotal != 4 {
		t.Errorf("invalid_ids_total: stale %d, status %d, want 4", st.InvalidIDsTotal, so.InvalidIDsTotal)
	}
}

// A ledger claim (no ref) pins by its run label, and is matched by any of its
// run labels, whatever order bd lists them in.
func TestReapOnlyPinsALedgerClaim(t *testing.T) {
	_, b, bdB := reapWorld(t)
	n := bdB.add("x-raw")
	n.Status, n.Assignee, n.Labels = "in_progress", "someone", []string{"run:OLD", "run:RAW"}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{Only: []string{"x-raw@RAW"}})
	if err != nil {
		t.Fatal(err)
	}
	if reapIDs(out.Released) != "x-raw" || n.Status != "open" || n.Assignee != "" {
		t.Fatalf("%+v; ledger %+v", out, n)
	}
}

func TestReapRefusesAWindowShorterThanStaleMinutes(t *testing.T) {
	_, b, _ := reapWorld(t, "x-1")
	if _, err := intent.Reap(bg, b.env, intent.ReapOpts{OlderThan: 30 * time.Minute}); !errors.Is(err, intent.ErrPrecondition) {
		t.Fatalf("err = %v, want a precondition refusal", err)
	}
}

func TestReapStartsNoTakeoverWithoutTimeForTheRelease(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1", "x-2")
	ctx, cancel := context.WithTimeout(bg, 30*time.Second)
	defer cancel()
	out, err := intent.Reap(ctx, b.env, intent.ReapOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Skipped) != 2 || reapReasons(out.Skipped) != "not_reached,not_reached" || len(out.Released) != 0 || !out.Negative() || bdB.wrote("x-1") || bdB.wrote("x-2") {
		t.Fatalf("%+v", out)
	}
}

func TestReapOnlyActsOnTheNamedClaims(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-a", "x-b")
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{Only: []string{"x-a", "x-gone"}})
	if err != nil {
		t.Fatal(err)
	}
	if reapIDs(out.Released) != "x-a" || len(out.Skipped) != 1 || out.Skipped[0].ID != "x-gone" || out.Skipped[0].Reason != intent.ReapNotStale || bdB.wrote("x-b") {
		t.Fatalf("%+v", out)
	}
	// reason is in the JSON of a skipped entry only.
	if raw, _ := json.Marshal(out.Skipped[0]); !strings.Contains(string(raw), `"reason":"not_stale"`) {
		t.Errorf("skipped JSON = %s", raw)
	}
	if raw, _ := json.Marshal(out.Released[0]); strings.Contains(string(raw), `"reason"`) {
		t.Errorf("released JSON = %s", raw)
	}
	if _, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Only: []string{"bad id"}}); err == nil {
		t.Error("a malformed id was accepted")
	}
}

// A claim taken over between the preview and the real run is not the holder
// the operator saw: --only id@run skips it, while a bare id reaps it as before.
func TestReapOnlyPinsTheRunThePreviewShowed(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-pinned", "x-moved", "x-bare")
	prev, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true})
	if err != nil || reapIDs(prev.WouldRelease) != "x-bare,x-moved,x-pinned" || prev.WouldRelease[0].Run != "A" {
		t.Fatalf("preview: %v, %+v", err, prev)
	}
	// Someone force-took x-moved and x-bare since, then went idle too. A
	// ledger-only claim stands in for the new holder: its run label is the run.
	for _, id := range []string{"x-moved", "x-bare"} {
		git(t, b.dir, "push", "-q", "origin", ":refs/bops/claims/"+id)
		bdB.beads[id].Labels = []string{"run:C"}
	}
	// The new holder's run is ledger text: shown escaped when a shell would act on it.
	bdB.beads["x-moved"].Labels = []string{"run:C;$(id)"}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{Only: []string{"x-pinned@A", "x-moved@A", "x-bare"}})
	if err != nil {
		t.Fatal(err)
	}
	if reapIDs(out.Released) != "x-pinned,x-bare" || reapIDs(out.Skipped) != "x-moved" || !out.Negative() {
		t.Fatalf("%+v", out)
	}
	if d := out.Skipped[0]; d.Run != "C;$(id)" || d.Reason != intent.ReapMoved || !strings.Contains(d.Detail, `held now by run invalid-run:C\x3b\x24\x28id\x29, not run A`) {
		t.Errorf("skipped = %+v", d)
	}
	if n := bdB.beads["x-moved"]; n.Assignee != "tester" || n.Status != "in_progress" || bdB.wrote("x-moved") {
		t.Errorf("a claim of another run was touched: %+v", n)
	}
}

// A run label is ledger text anyone with write access can set, so the
// preview offers id@run (as only) for a shell-safe run alone: a run with
// shell metacharacters, and a claim with no run at all, get the bare id.
func TestReapPreviewPinsOnlyShellSafeRuns(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-safe", "x-meta", "x-none")
	for id, labels := range map[string][]string{"x-meta": {"run:A;rm${IFS}-rf`id`|$(x)"}, "x-none": nil} {
		git(t, b.dir, "push", "-q", "origin", ":refs/bops/claims/"+id)
		bdB.beads[id].Labels = labels
	}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Only: []string{"x-safe", "x-meta", "x-none"}})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"x-safe": "x-safe@A", "x-meta": "x-meta", "x-none": "x-none"}
	if len(out.WouldRelease) != len(want) {
		t.Fatalf("would_release = %+v", out.WouldRelease)
	}
	for _, d := range out.WouldRelease {
		if d.ID == "x-meta" && !strings.HasPrefix(d.Run, "A;") {
			t.Errorf("x-meta run = %q: the unsafe-run path was not exercised", d.Run)
		}
		if d.Only != want[d.ID] {
			t.Errorf("%s (run %q): only = %q, want %q", d.ID, d.Run, d.Only, want[d.ID])
		}
	}
	for _, run := range []string{"01M8G1K10KYXH1EB0J8MTVJ295", "a.b_c:d-e"} {
		if got := intent.OnlyEntry("x-1", run); got != "x-1@"+run {
			t.Errorf("OnlyEntry(%q) = %q", run, got)
		}
	}
	for _, id := range []string{"x;id", "$(id)", "x 1"} {
		if got := intent.OnlyEntry(id, "A"); got != "" {
			t.Errorf("OnlyEntry(%q, A) = %q, want nothing to paste", id, got)
		}
	}
	for _, run := range []string{"", "-", "A;id", "$(id)", "A|B", "`id`", "${IFS}", "A'B", "A B", "A,B", "A@B", "A/B", "A\u00e9", strings.Repeat("a", 129)} {
		if got := intent.OnlyEntry("x-1", run); got != "x-1" {
			t.Errorf("OnlyEntry(%q) = %q, want the bare id", run, got)
		}
	}
}

// bd need not list a ledger-only claim's labels in a stable order: the
// preview pins its newest bops run (else the lexically largest shell-safe
// label) in either order, a real run with that pin releases the claim, and
// the same pin refuses the claim once another run has taken it.
func TestReapPreviewPinsALedgerClaimByItsSafeRunInEitherOrder(t *testing.T) {
	const unsafe, safe = "run:A;$(id)", "run:01M8G1K10KYXH1EB0J8MTVJ295"
	for _, labels := range [][]string{{unsafe, safe}, {safe, unsafe}, {unsafe, "run:01M8A00000000000000000000Z", safe}, {safe, "run:01M8A00000000000000000000Z", unsafe}, {"run:01M8A00000000000000000000Z", safe}, {"run:01M8A00000000000000000000Z", unsafe, safe}} {
		_, b, bdB := reapWorld(t)
		n := bdB.add("x-raw")
		n.Status, n.Assignee, n.Labels = "in_progress", "someone", slices.Clone(labels)
		prev, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true})
		if err != nil || len(prev.WouldRelease) != 1 {
			t.Fatalf("%v: preview %v, %+v", labels, err, prev)
		}
		want := "x-raw@" + strings.TrimPrefix(safe, "run:")
		if got := prev.WouldRelease[0].Only; got != want {
			t.Fatalf("%v: only = %q, want %q", labels, got, want)
		}
		// bd lists the labels the other way round on the real run.
		n.Labels = slices.Clone(labels)
		slices.Reverse(n.Labels)
		out, err := intent.Reap(bg, b.env, intent.ReapOpts{Only: []string{want}})
		if err != nil || reapIDs(out.Released) != "x-raw" || n.Status != "open" || n.Assignee != "" {
			t.Fatalf("%v: %v, %+v; ledger %+v", labels, err, out, n)
		}
	}
	_, b, bdB := reapWorld(t)
	n := bdB.add("x-raw")
	n.Status, n.Assignee, n.Labels = "in_progress", "someone", []string{unsafe, safe}
	prev, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true})
	if err != nil || len(prev.WouldRelease) != 1 {
		t.Fatalf("preview %v, %+v", err, prev)
	}
	n.Labels = []string{unsafe, "run:C"} // taken over since the preview
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{Only: []string{prev.WouldRelease[0].Only}})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Released) != 0 || reapIDs(out.Skipped) != "x-raw" || !out.Negative() || bdB.wrote("x-raw") {
		t.Fatalf("a changed claim was released: %+v", out)
	}
}

// unpinnable_run says a run of a ledger-only claim cannot be pinned from all
// of its run: labels, so a preview carries it (in JSON, and so on the
// terminal line) whichever order bd lists a safe and an unsafe, "-" or empty
// label in, and leaves it off a claim whose labels can all be pinned.
func TestReapPreviewFlagsAnUnpinnableRunLabelInEitherOrder(t *testing.T) {
	const safe = "run:01M8G1K10KYXH1EB0J8MTVJ295"
	for _, tc := range []struct {
		labels []string
		want   bool
	}{
		{[]string{"run:A;$(id)", safe}, true},
		{[]string{"run:-", safe}, true},
		{[]string{"run:", safe}, true},
		{[]string{safe, "run:01M8A00000000000000000000Z"}, false},
		{[]string{safe}, false},
	} {
		for _, reversed := range []bool{false, true} {
			labels := slices.Clone(tc.labels)
			if reversed {
				slices.Reverse(labels)
			}
			_, b, bdB := reapWorld(t)
			n := bdB.add("x-raw")
			n.Status, n.Assignee, n.Labels = "in_progress", "someone", labels
			prev, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true})
			if err != nil || len(prev.WouldRelease) != 1 {
				t.Fatalf("%v: preview %v, %+v", labels, err, prev)
			}
			d := prev.WouldRelease[0]
			if d.UnpinnableRun != tc.want || d.Only != "x-raw@"+strings.TrimPrefix(safe, "run:") {
				t.Errorf("%v: unpinnable_run = %v, only = %q; want %v", labels, d.UnpinnableRun, d.Only, tc.want)
			}
			raw, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(raw), `"unpinnable_run":true`); got != tc.want {
				t.Errorf("%v: JSON %s", labels, raw)
			}
		}
	}
}

func TestReapOnlyRejectsBadPins(t *testing.T) {
	_, b, _ := reapWorld(t, "x-1")
	for _, only := range [][]string{{"x-1@"}, {"x-1@A B"}, {"x-1@A@B"}, {"x-1@-"}, {"x-1@A\u200b"}, {"x-1@A;id"}, {"x-1@$(id)"}, {"x-1@A|B"}, {"x-1@`id`"}, {"x-1@${IFS}"}, {"x-1@A'B"}, {"@A"}, {"x-1@A", "x-1@B"}, {"x-1", "x-1@A"}, {"invalid-id:x\\x3bid"}, {"invalid-id:a", "x-1"}, {"invalid-id:xx3bid"}} {
		if _, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Only: only}); err == nil {
			t.Errorf("--only %q was accepted", only)
		}
	}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Only: []string{"x-1@A", "x-1@A"}})
	if err != nil || reapIDs(out.WouldRelease) != "x-1" {
		t.Fatalf("the same pin twice: %v, %+v", err, out)
	}
}

// The takeover itself re-checks the run, on the read its lease is taken on:
// a claim another run took between stale's read and the takeover is refused,
// pinned or not, whether the new holder has a ref or only the ledger shows it.
// It is listed under skipped, and makes the run negative only when named.
func TestReapTakeoverRefusesAClaimAnotherRunTook(t *testing.T) {
	for _, viaRef := range []bool{false, true} {
		for _, only := range [][]string{nil, {"x-1"}, {"x-1@A"}} {
			_, b, bdB := reapWorld(t, "x-1")
			b.git.afterSeen = func() {
				git(t, b.dir, "push", "-q", "origin", ":refs/bops/claims/x-1")
				bdB.beads["x-1"].Labels = []string{"run:C"}
				if viaRef { // run C claims on its own clock, three hours behind B's: stale to B
					bdC := newBD()
					bdC.add("x-1")
					mustClaim(t, client(t, strings.TrimSpace(git(t, b.dir, "remote", "get-url", "origin")), "C", bdC), "x-1")
				}
			}
			out, err := intent.Reap(bg, b.env, intent.ReapOpts{Only: only})
			if err != nil {
				t.Fatal(err)
			}
			if len(out.Released) != 0 || len(out.Failed) != 0 || len(out.Skipped) != 1 || out.Skipped[0].Outcome != intent.OutcomeRefused ||
				!strings.Contains(out.Skipped[0].Detail, "held now by run C, not run A") || out.Skipped[0].Reason != intent.ReapMoved || out.Negative() != (only != nil) {
				t.Fatalf("ref %v, --only %q: %+v", viaRef, only, out)
			}
			if n := bdB.beads["x-1"]; n.Assignee != "tester" || n.Status != "in_progress" || bdB.wrote("x-1") {
				t.Errorf("ref %v, --only %q: ledger = %+v", viaRef, only, n)
			}
			if viaRef {
				if ref, err := b.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.Run != "C" {
					t.Errorf("--only %q: ref after reap = %+v, %v; want run C's", only, ref, err)
				}
			}
		}
	}
}

// headsFail fails the nth and later `git ls-remote --heads` calls, the
// branch listing, and passes every other git call through.
type headsFail struct {
	lock.Git
	n, calls int
	onFail   func() // called before each failure, if set
}

func (g *headsFail) Run(ctx context.Context, c lock.Cmd) (lock.Output, error) {
	if len(c.Args) > 1 && c.Args[0] == "ls-remote" && c.Args[1] == "--heads" {
		if g.calls++; g.calls >= g.n {
			if g.onFail != nil {
				g.onFail()
			}
			return lock.Output{Stderr: "fatal: unable to access remote"}, errors.New("exit status 128")
		}
	}
	return g.Git.Run(ctx, c)
}

func TestReapReleasesNothingWhenThePullFails(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1")
	bdB.fail = func(a []string) error {
		if a[0] == "dolt" && a[1] == "pull" {
			return errors.New("remote down")
		}
		return nil
	}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if err == nil || !strings.Contains(err.Error(), "ledger pull failed") || len(out.Released) != 0 || bdB.wrote("x-1") {
		t.Fatalf("err = %v, out = %+v", err, out)
	}
}

// A preview reads the comments stale did not, such as a claim of this clone's
// own run; one it cannot read keeps the claim too.
func TestReapPreviewKeepsABeadWhoseEvidenceCannotBeRead(t *testing.T) {
	_, b, bdB := reapWorld(t)
	bdB.add("x-own")
	later(b, 0)
	mustClaim(t, b, "x-own")
	later(b, 3*time.Hour)
	bdB.fail = func(a []string) error {
		if a[0] == "comments" && a[1] == "x-own" {
			return errors.New("dolt: database is locked")
		}
		return nil
	}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if ev := keptEvidence(out)["x-own"]; !strings.HasPrefix(ev, "unread: ") || len(out.WouldRelease) != 0 || len(out.Skipped) != 0 {
		t.Fatalf("evidence %q: %+v", ev, out)
	}
}

// A read the command's deadline cuts short is not evidence: the claim and
// the rest are listed under skipped, to run again, not kept as unread.
func TestReapSkipsWhatTheDeadlineCutShort(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1", "x-2")
	ctx, cancel := context.WithTimeout(bg, time.Hour)
	defer cancel()
	listed := false
	bdB.fail = func(a []string) error {
		if a[0] == "list" {
			listed = true
		} else if listed && a[0] == "show" && a[1] == "x-1" { // the read just before the takeover
			cancel()
			return context.DeadlineExceeded
		}
		return nil
	}
	out, err := intent.Reap(ctx, b.env, intent.ReapOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Kept) != 0 || reapIDs(out.Skipped) != "x-1,x-2" || reapReasons(out.Skipped) != "not_reached,not_reached" || !out.Negative() ||
		!strings.Contains(out.Skipped[0].Detail, "run reap again") || bdB.wrote("x-1") {
		t.Fatalf("%+v", out)
	}
}

// So is a preview's forge search cut short by the command's deadline; the
// forge is not called unanswered for it.
func TestReapPreviewSkipsASearchTheDeadlineCutShort(t *testing.T) {
	_, b, _ := reapWorld(t, "x-1", "x-2")
	ctx, cancel := context.WithTimeout(bg, time.Hour)
	defer cancel()
	f := &searchForge{block: true, onSearch: cancel} // the deadline falls during the first search
	out, err := intent.Reap(ctx, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Kept) != 0 || reapIDs(out.Skipped) != "x-1,x-2" || slices.Contains(out.Warnings, intent.ReapForgeUnanswered) ||
		out.Skipped[0].Detail != "not reached: too little of the command's time left; run reap again" || reapReasons(out.Skipped) != "not_reached,not_reached" || len(f.asked) != 1 {
		t.Fatalf("%+v (asked %v)", out, f.asked)
	}
}

// Two reapers racing: the loser's takeover finds the claim already released
// (or taken). Nothing was left undone, so it is listed under skipped and the
// run is not negative, unless --only named the claim.
func TestReapLosingARaceToAnotherReaperIsNotAFailure(t *testing.T) {
	for _, only := range [][]string{nil, {"x-1"}} {
		_, b, bdB := reapWorld(t, "x-1")
		pulls := 0
		bdB.onPull = func() { // the other reaper's release lands with the takeover's pull
			if pulls++; pulls == 2 {
				git(t, b.dir, "push", "-q", "origin", ":refs/bops/claims/x-1")
				n := bdB.beads["x-1"]
				n.Status, n.Assignee, n.Labels = "open", "", []string{"bops:hold"}
			}
		}
		out, err := intent.Reap(bg, b.env, intent.ReapOpts{Only: only})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Failed) != 0 || len(out.Released) != 0 || len(out.Skipped) != 1 ||
			!strings.Contains(out.Skipped[0].Detail, "nothing to take over") || out.Skipped[0].Reason != intent.ReapMoved || out.Negative() != (only != nil) {
			t.Fatalf("--only %q: %+v", only, out)
		}
	}
}

// A ledger claim (no ref) touched between stale's read and the takeover is
// no longer stale: skipped, not a failure. One whose time is unreadable or in
// the future is refused as before, and is a failure.
func TestReapLedgerClaimRefreshedBeforeTheTakeover(t *testing.T) {
	for _, tc := range []struct {
		name    string
		updated func(now time.Time) time.Time
		moved   bool
	}{
		{"refreshed", func(now time.Time) time.Time { return now.Add(-time.Minute) }, true},
		{"future", func(now time.Time) time.Time { return now.Add(time.Hour) }, false},
	} {
		_, b, bdB := reapWorld(t)
		n := bdB.add("x-raw")
		n.Status, n.Assignee, n.Labels = "in_progress", "someone", []string{"run:RAW"}
		pulls := 0
		bdB.onPull = func() { // the takeover's pull brings the touch
			if pulls++; pulls == 2 {
				n.Updated = tc.updated(b.env.Now())
			}
		}
		out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
		if err != nil {
			t.Fatal(err)
		}
		if tc.moved && (len(out.Skipped) != 1 || out.Skipped[0].Reason != intent.ReapMoved || len(out.Failed) != 0 || out.Negative()) ||
			!tc.moved && (len(out.Failed) != 1 || out.Failed[0].Reason != "" || len(out.Skipped) != 0 || !out.Negative()) {
			t.Fatalf("%s: %+v", tc.name, out)
		}
		if n.Status != "in_progress" || n.Assignee != "someone" {
			t.Errorf("%s: ledger = %+v", tc.name, n)
		}
	}
}

func TestReapKeepsABeadWhoseEvidenceCannotBeRead(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1")
	bdB.fail = func(a []string) error {
		if a[0] == "show" && a[1] == "x-1" { // stale reads the list, not show
			return errors.New("dolt: database is locked")
		}
		return nil
	}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if err != nil {
		t.Fatal(err)
	}
	ev := keptEvidence(out)
	if !strings.HasPrefix(ev["x-1"], "unread: ") || len(out.Released) != 0 || bdB.wrote("x-1") {
		t.Fatalf("%+v", out)
	}
}

// reads counts the bd show and bd comments (not comments add) calls on id.
func reads(bd *fakeBD, id string) (show, comments int) {
	for _, c := range bd.calls {
		switch {
		case c[0] == "show" && c[1] == id:
			show++
		case c[0] == "comments" && c[1] == id:
			comments++
		}
	}
	return show, comments
}

func TestReapReusesTheIssueAndCommentsStaleRead(t *testing.T) {
	for _, dry := range []bool{true, false} {
		a, b, bdB := reapWorld(t, "x-1", "x-2")
		pushBranch(t, a, "work/x-1")
		bdB.beads["x-2"].Labels = append(bdB.beads["x-2"].Labels, "needs-land")
		bdB.calls = nil
		out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: dry})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Kept) != 2 {
			t.Fatalf("dry=%v: %+v", dry, out)
		}
		for _, id := range []string{"x-1", "x-2"} {
			// stale reads the list and, for a claim from another machine,
			// its comments once; the evidence read reuses both.
			if show, comments := reads(bdB, id); show != 0 || comments != 1 {
				t.Errorf("dry=%v %s: %d show and %d comments calls, want 0 and 1", dry, id, show, comments)
			}
		}
	}
}

func TestReapReadsNoCommentsForAClaimItsOwnHoldKeeps(t *testing.T) {
	// A claim of this clone's run: stale reads no comments for it, and its
	// live hold keeps it without them.
	_, b, bdB := reapWorld(t)
	bdB.add("x-own")
	later(b, 0)
	mustClaim(t, b, "x-own")
	later(b, 3*time.Hour)
	bdB.calls = nil
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(keptEvidence(out)["x-own"], "hold of run B") {
		t.Fatalf("%+v", out)
	}
	if show, comments := reads(bdB, "x-own"); show != 0 || comments != 0 {
		t.Errorf("x-own: %d show and %d comments calls, want none", show, comments)
	}
}

func TestReapReadsTheBeadAfreshJustBeforeATakeover(t *testing.T) {
	// Work recorded after stale read the ledger, as another process in this
	// clone might: only bd show sees it, and it keeps the claim untaken.
	_, b, bdB := reapWorld(t, "x-1")
	listed := false
	bdB.fail = func(a []string) error {
		if a[0] == "list" {
			listed = true
		} else if listed && a[0] == "comments" && a[1] == "x-1" {
			n := bdB.beads["x-1"]
			n.Notes = "MR: https://gitlab.example.com/g/p/-/merge_requests/7"
		}
		return nil
	}
	bdB.calls = nil
	f := &searchForge{}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(keptEvidence(out)["x-1"], "merge_requests/7") || len(out.Released)+len(out.Failed) != 0 {
		t.Fatalf("%+v", out)
	}
	if len(f.asked) != 0 {
		t.Errorf("asked the forge %v for a claim the fresh read keeps", f.asked)
	}
	if bdB.wrote("x-1") {
		t.Errorf("took x-1 over though a fresh read showed its work: %v", bdB.calls)
	}
	if show, _ := reads(bdB, "x-1"); show != 1 {
		t.Errorf("x-1: %d show calls, want the one fresh read before the takeover", show)
	}
}

func TestReapListsBranchesAgainBeforeEachTakeover(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1", "x-2")
	pulls := 0
	bdB.onPull = func() { // the second pull is the first takeover's
		if pulls++; pulls == 2 {
			pushBranch(t, a, "work/x-2")
		}
	}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if reapIDs(out.Released) != "x-1" || !strings.Contains(keptEvidence(out)["x-2"], "branch work/x-2") {
		t.Fatalf("%+v", out)
	}
}

func TestReapStopsWhenALaterBranchListingFails(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1", "x-2", "x-3")
	// 1: before the loop, 2: after x-1's takeover, 3: before x-2's.
	b.env.Lock.Git = &headsFail{Git: b.env.Lock.Git, n: 3}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if err == nil || !strings.Contains(err.Error(), "nothing more was released") {
		t.Fatalf("err = %v", err)
	}
	if reapIDs(out.Released) != "x-1" || reapIDs(out.Skipped) != "x-2,x-3" || reapReasons(out.Skipped) != "listing_failed,listing_failed" || bdB.wrote("x-2") || bdB.wrote("x-3") ||
		!strings.Contains(out.Skipped[0].Detail, "branches could not be listed again") {
		t.Fatalf("%+v", out)
	}
}

// A first branch listing that fails releases nothing and lists every picked
// claim under skipped, listing_failed, so an id --only named gets an entry;
// one --only named that is not stale keeps its own reason.
func TestReapListsEveryClaimWhenTheFirstBranchListingFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		o    intent.ReapOpts
		want string
	}{
		{"preview", intent.ReapOpts{DryRun: true}, "x-1,x-2"},
		{"real run", intent.ReapOpts{}, "x-1,x-2"},
		{"--only", intent.ReapOpts{Only: []string{"x-2", "x-none"}}, "x-none,x-2"},
	} {
		_, b, bdB := reapWorld(t, "x-1", "x-2")
		b.env.Lock.Git = &headsFail{Git: b.env.Lock.Git, n: 1}
		out, err := intent.Reap(bg, b.env, tc.o)
		if err == nil || !strings.Contains(err.Error(), "nothing was released") {
			t.Fatalf("%s: err = %v", tc.name, err)
		}
		reasons := "listing_failed,listing_failed"
		if tc.o.Only != nil {
			reasons = "not_stale,listing_failed"
		}
		if reapIDs(out.Skipped) != tc.want || reapReasons(out.Skipped) != reasons || len(out.Released)+len(out.WouldRelease)+len(out.Kept) != 0 ||
			!out.Negative() || bdB.wrote("x-1") || bdB.wrote("x-2") || !strings.Contains(out.Skipped[len(out.Skipped)-1].Detail, "branches could not be listed") {
			t.Fatalf("%s: %+v", tc.name, out)
		}
	}
}

// One the command's deadline cut short is not reached, as for a later one.
func TestReapSkipsWhenTheDeadlineCutsTheFirstBranchListing(t *testing.T) {
	_, b, _ := reapWorld(t, "x-1", "x-2")
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	b.env.Lock.Git = &headsFail{Git: b.env.Lock.Git, n: 1, onFail: cancel}
	out, err := intent.Reap(ctx, b.env, intent.ReapOpts{DryRun: true})
	if err == nil || reapIDs(out.Skipped) != "x-1,x-2" || reapReasons(out.Skipped) != "not_reached,not_reached" {
		t.Fatalf("err = %v, out = %+v", err, out)
	}
}

func TestReapSaysWhenItHoldsAClaimItCouldNotFinish(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1")
	b.env.Lock.Git = &headsFail{Git: b.env.Lock.Git, n: 2} // the listing after the takeover
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if err == nil || len(out.Failed) != 1 || out.Failed[0].Outcome != intent.OutcomeHeld ||
		!strings.Contains(out.Failed[0].Detail, "this run now holds x-1") || !out.Negative() {
		t.Fatalf("err = %v, out = %+v", err, out)
	}
	if n := bdB.beads["x-1"]; n.Status != "in_progress" {
		t.Errorf("the bead must stay held, not go back to the pool: %+v", n)
	}
}

func TestReapKeepsAClaimMadeOutsideBopsUnlessNamed(t *testing.T) {
	_, b, bdB := reapWorld(t)
	n := bdB.add("x-plain")
	n.Status, n.Assignee = "in_progress", "someone" // no run label, no ref
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(keptEvidence(out)["x-plain"], "claimed outside bops (no claim ref") || len(out.WouldRelease) != 0 {
		t.Fatalf("%+v", out)
	}
	out, err = intent.Reap(bg, b.env, intent.ReapOpts{}) // a real run, not named
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(keptEvidence(out)["x-plain"], "claimed outside bops") || len(out.Released)+len(out.Failed) != 0 ||
		out.Negative() || bdB.wrote("x-plain") {
		t.Fatalf("real run, not named: %+v", out)
	}
	out, err = intent.Reap(bg, b.env, intent.ReapOpts{Only: []string{"x-plain", "x-plain"}})
	if err != nil {
		t.Fatal(err)
	}
	if reapIDs(out.Released) != "x-plain" || len(out.Failed) != 0 || len(out.Skipped) != 0 {
		t.Fatalf("named, and named twice: %+v", out)
	}
}

// Whether a ledger-only claim was made outside bops is read from all of its
// run: labels, not the first bd lists: a claim with an empty run: label
// beside a bops run gets the same outcome in either order, and one with no
// label bops could have written (empty, "-", or not shell-safe) is kept
// unless named, in either order too.
func TestReapJudgesOutsideBopsFromAnyRunLabelInEitherOrder(t *testing.T) {
	const bopsRun = "run:01M8G1K10KYXH1EB0J8MTVJ295"
	for _, labels := range [][]string{{"run:", bopsRun}, {"run:-", bopsRun}} {
		for _, order := range [][]string{labels, {labels[1], labels[0]}} {
			_, b, bdB := reapWorld(t)
			n := bdB.add("x-raw")
			n.Status, n.Assignee, n.Labels = "in_progress", "someone", slices.Clone(order)
			for _, only := range [][]string{nil, {"x-raw"}} {
				out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Only: only})
				if err != nil || len(out.Kept) != 0 || len(out.WouldRelease) != 1 {
					t.Fatalf("%q, --only %q: %v, %+v", order, only, err, out)
				}
				if got, want := out.WouldRelease[0].Only, "x-raw@"+strings.TrimPrefix(bopsRun, "run:"); got != want {
					t.Errorf("%q, --only %q: only = %q, want %q", order, only, got, want)
				}
			}
		}
	}
	for _, labels := range [][]string{{"run:"}, {"run:-"}, {"run:A;$(id)"}, {"run:", "run:-"}, {"run:-", "run:"}, {"run:", "run:A B"}, {"run:A B", "run:"}} {
		_, b, bdB := reapWorld(t)
		n := bdB.add("x-raw")
		n.Status, n.Assignee, n.Labels = "in_progress", "someone", slices.Clone(labels)
		out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true})
		if err != nil || len(out.WouldRelease) != 0 || !strings.Contains(keptEvidence(out)["x-raw"], "claimed outside bops") {
			t.Fatalf("%q: %v, %+v", labels, err, out)
		}
		out, err = intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Only: []string{"x-raw"}})
		if err != nil || reapIDs(out.WouldRelease) != "x-raw" || out.WouldRelease[0].Only != "x-raw" || !out.WouldRelease[0].UnpinnableRun {
			t.Fatalf("%q, named: %v, %+v", labels, err, out)
		}
	}
}

// A ledger-only claim's run, in would_release and in kept, is the run its
// only pins (or, with none to pin, the largest of its labels), not the first
// run: label bd lists: an empty or "-" label beside a bops run reports the
// bops run in either order, with only pinning that same run.
func TestReapReportsALedgerClaimsRunAsItsPinInEitherOrder(t *testing.T) {
	const ulid = "01M8G1K10KYXH1EB0J8MTVJ295"
	for _, tc := range []struct {
		labels []string
		only   []string
		run    string
	}{
		{[]string{"run:", "run:" + ulid}, nil, ulid},
		{[]string{"run:-", "run:" + ulid}, nil, ulid},
		{[]string{"run:", "run:A;$(id)", "run:" + ulid}, nil, ulid},
		{[]string{"run:", "run:-"}, []string{"x-raw"}, "-"},
		// A bops run outranks a letter-leading label, and the newest of two
		// bops runs is the pin; with no bops run, the largest safe label is.
		{[]string{"run:zzz", "run:" + ulid}, nil, ulid},
		{[]string{"run:zzz", "run:01M8A00000000000000000000Z", "run:" + ulid}, nil, ulid},
		{[]string{"run:abc", "run:zzz"}, nil, "zzz"},
	} {
		reversed := slices.Clone(tc.labels)
		slices.Reverse(reversed)
		for _, order := range [][]string{tc.labels, reversed} {
			for _, kept := range []bool{false, true} {
				_, b, bdB := reapWorld(t)
				n := bdB.add("x-raw")
				n.Status, n.Assignee, n.Labels = "in_progress", "someone", slices.Clone(order)
				if kept {
					n.Labels = append(n.Labels, "needs-land")
				}
				out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Only: tc.only})
				if err != nil {
					t.Fatal(err)
				}
				var run string
				switch {
				case kept && len(out.Kept) == 1 && len(out.WouldRelease) == 0:
					run = out.Kept[0].Run
				case !kept && len(out.WouldRelease) == 1 && len(out.Kept) == 0:
					run = out.WouldRelease[0].Run
					if want := intent.OnlyEntry("x-raw", tc.run); out.WouldRelease[0].Only != want {
						t.Errorf("%q: only = %q, want %q", order, out.WouldRelease[0].Only, want)
					}
				default:
					t.Fatalf("%q, kept %v: %+v", order, kept, out)
				}
				if run != tc.run {
					t.Errorf("%q, kept %v: run = %q, want %q", order, kept, run, tc.run)
				}
			}
		}
	}
}

// A preview --only pins by an older run of the claim reports that run, as
// its run and its only, not the newest label.
func TestReapReportsTheRunOnlyPinned(t *testing.T) {
	const older, newer = "01M8A00000000000000000000Z", "01M8G1K10KYXH1EB0J8MTVJ295"
	_, b, bdB := reapWorld(t)
	n := bdB.add("x-raw")
	n.Status, n.Assignee, n.Labels = "in_progress", "someone", []string{"run:" + newer, "run:" + older}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Only: []string{"x-raw@" + older}})
	if err != nil || len(out.WouldRelease) != 1 {
		t.Fatalf("%v, %+v", err, out)
	}
	if d := out.WouldRelease[0]; d.Run != older || d.Only != "x-raw@"+older {
		t.Fatalf("run = %q, only = %q; want the pinned %s", d.Run, d.Only, older)
	}
	// The real run takes it over by that run too, and reports it.
	out, err = intent.Reap(bg, b.env, intent.ReapOpts{Only: []string{"x-raw@" + older}})
	if err != nil || reapIDs(out.Released) != "x-raw" || out.Released[0].Run != older || n.Status != "open" {
		t.Fatalf("real run: %v, %+v; ledger %+v", err, out, n)
	}
}

// A real run with no pin takes a ledger-only claim with two bops runs over
// by the run its entry reports, the newest, and names that run in its note,
// whichever bd lists first.
func TestReapRealRunTakesOverByTheRunItReports(t *testing.T) {
	const older, newer = "01M8A00000000000000000000Z", "01M8G1K10KYXH1EB0J8MTVJ295"
	for _, labels := range [][]string{{"run:" + older, "run:" + newer}, {"run:" + newer, "run:" + older}} {
		_, b, bdB := reapWorld(t)
		n := bdB.add("x-raw")
		n.Status, n.Assignee, n.Labels = "in_progress", "someone", slices.Clone(labels)
		out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
		if err != nil || reapIDs(out.Released) != "x-raw" || out.Released[0].Run != newer || n.Status != "open" {
			t.Fatalf("%q: %v, %+v; ledger %+v", labels, err, out, n)
		}
		if !slices.ContainsFunc(n.Comments, func(c string) bool { return strings.Contains(c, "(run "+newer+")") }) ||
			slices.ContainsFunc(n.Comments, func(c string) bool { return strings.Contains(c, "(run "+older+")") }) {
			t.Errorf("%q: the note does not name run %s: %q", labels, newer, n.Comments)
		}
	}
}

// A claim held now by another run than --only pinned is skipped as moved,
// reporting its holder the same way in either label order.
func TestReapMovedReportsTheHolderInEitherOrder(t *testing.T) {
	const ulid = "01M8G1K10KYXH1EB0J8MTVJ295"
	for _, tc := range []struct {
		labels []string
		holder string
	}{
		{[]string{"run:", "run:-"}, "-"},
		{[]string{"run:-", "run:"}, "-"},
		// A bops run beside a hand-written label is the holder; with none,
		// the largest shell-safe label is.
		{[]string{"run:zzz", "run:" + ulid}, ulid},
		{[]string{"run:" + ulid, "run:zzz"}, ulid},
		{[]string{"run:abc", "run:zzz"}, "zzz"},
		{[]string{"run:zzz", "run:abc"}, "zzz"},
	} {
		_, b, bdB := reapWorld(t)
		n := bdB.add("x-raw")
		n.Status, n.Assignee, n.Labels = "in_progress", "someone", slices.Clone(tc.labels)
		out, err := intent.Reap(bg, b.env, intent.ReapOpts{Only: []string{"x-raw@A"}})
		if err != nil || len(out.Skipped) != 1 || out.Skipped[0].Reason != intent.ReapMoved || out.Skipped[0].Run != tc.holder ||
			!strings.Contains(out.Skipped[0].Detail, "held now by run "+tc.holder) || bdB.wrote("x-raw") || n.Assignee != "someone" {
			t.Fatalf("%q: %v, %+v", tc.labels, err, out)
		}
	}
}

// A real run takes over such a claim by a label bd lists in any order, not
// the empty label it listed first when stale read it: the takeover's re-read
// lists the labels the other way round, and the claim is still released,
// named or not, and reported by the run taken over. One with no bops run is
// released only when named, also in either order.
func TestReapReleasesAClaimWithAnEmptyRunLabelListedFirst(t *testing.T) {
	const ulid = "01M8G1K10KYXH1EB0J8MTVJ295"
	for _, tc := range []struct {
		labels []string
		only   []string
		run    string
	}{
		{[]string{"run:", "run:" + ulid}, nil, ulid},
		{[]string{"run:" + ulid, "run:"}, nil, ulid},
		{[]string{"run:", "run:" + ulid}, []string{"x-raw"}, ulid},
		{[]string{"run:" + ulid, "run:"}, []string{"x-raw"}, ulid},
		{[]string{"run:", "run:" + ulid}, []string{"x-raw@" + ulid}, ulid},
		{[]string{"run:", "run:-"}, []string{"x-raw"}, "-"},
		{[]string{"run:-", "run:"}, []string{"x-raw"}, "-"},
		// A real run takes over by the bops run, not a letter-leading label.
		{[]string{"run:zzz", "run:" + ulid}, nil, ulid},
		{[]string{"run:" + ulid, "run:zzz"}, nil, ulid},
		{[]string{"run:zzz", "run:" + ulid}, []string{"x-raw"}, ulid},
		// An --only pin to either label takes over by that label.
		{[]string{"run:zzz", "run:" + ulid}, []string{"x-raw@zzz"}, "zzz"},
		{[]string{"run:zzz", "run:" + ulid}, []string{"x-raw@" + ulid}, ulid},
	} {
		_, b, bdB := reapWorld(t)
		n := bdB.add("x-raw")
		n.Status, n.Assignee, n.Labels = "in_progress", "someone", slices.Clone(tc.labels)
		pulls := 0
		bdB.onPull = func() { // the second pull is claim --force's
			if pulls++; pulls == 2 {
				slices.Reverse(n.Labels)
			}
		}
		out, err := intent.Reap(bg, b.env, intent.ReapOpts{Only: tc.only})
		if err != nil || reapIDs(out.Released) != "x-raw" || out.Released[0].Run != tc.run || n.Status != "open" || n.Assignee != "" {
			t.Fatalf("%q, --only %q: %v, %+v; ledger %+v", tc.labels, tc.only, err, out, n)
		}
		if all := strings.Join(n.Comments, "\n"); tc.run != "-" && (!strings.Contains(all, "(run "+tc.run+")") || !strings.Contains(all, "takeover="+tc.run+"\n") && !strings.HasSuffix(all, "takeover="+tc.run)) {
			t.Errorf("%q, --only %q: release note or takeover does not name run %s: %v", tc.labels, tc.only, tc.run, n.Comments)
		}
	}
}

// A claim whose only run: label is not shell-safe, released by its bare id,
// is taken over with that run written escaped in takeover=, so the label
// cannot add a field to the takeover's bops:claimed line.
func TestReapWritesAnUnsafeTakeoverRunEscaped(t *testing.T) {
	_, b, bdB := reapWorld(t)
	n := bdB.add("x-raw")
	n.Status, n.Assignee, n.Labels = "in_progress", "someone", []string{"run:x machine=far"}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{Only: []string{"x-raw"}})
	if err != nil || reapIDs(out.Released) != "x-raw" {
		t.Fatalf("%v, %+v", err, out)
	}
	for _, c := range n.Comments {
		first := strings.SplitN(c, "\n", 2)[0]
		if strings.HasPrefix(first, "bops:claimed ") {
			if strings.Count(first, "machine=") != 1 || !strings.Contains(first, "takeover=invalid-run:") {
				t.Errorf("claimed line = %q", first)
			}
			return
		}
	}
	t.Errorf("no bops:claimed comment: %v", n.Comments)
}

// A real run keeps a claim with no run label bops could have written unless
// it is named, and an --only pin it does not carry skips it.
func TestReapRealRunKeepsAClaimWithNoBopsRunLabel(t *testing.T) {
	for _, labels := range [][]string{nil, {"run:-"}, {"run:A;$(id)"}, {"run:", "run:-"}} {
		for _, only := range [][]string{nil, {"x-raw@A"}} {
			_, b, bdB := reapWorld(t)
			n := bdB.add("x-raw")
			n.Status, n.Assignee, n.Labels = "in_progress", "someone", slices.Clone(labels)
			out, err := intent.Reap(bg, b.env, intent.ReapOpts{Only: only})
			if err != nil || bdB.wrote("x-raw") || len(out.Released) != 0 {
				t.Fatalf("%q, --only %q: %v, %+v", labels, only, err, out)
			}
			if only == nil && !strings.Contains(keptEvidence(out)["x-raw"], "claimed outside bops") {
				t.Errorf("%q: not kept as outside bops: %+v", labels, out)
			}
			if only != nil && (reapIDs(out.Skipped) != "x-raw" || !out.Negative()) {
				t.Errorf("%q, --only %q: not skipped: %+v", labels, only, out)
			}
		}
	}
}

// A claim whose ref names no run (none, or "-", which bops never writes) is
// outside bops too, and says so, not that it has no ref.
func TestReapKeepsAClaimWhoseRefNamesNoRun(t *testing.T) {
	for _, run := range []string{"", "run=-\n"} {
		_, b, bdB := reapWorld(t)
		n := bdB.add("x-ref")
		n.Status, n.Assignee = "in_progress", "someone"
		pushRefMessage(t, b, "x-ref", run+"actor=someone\nstate=held\nat=2020-01-01T00:00:00Z")
		out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true})
		if ev := keptEvidence(out)["x-ref"]; err != nil || len(out.WouldRelease) != 0 || !strings.Contains(ev, "claimed outside bops (its claim ref names no run)") {
			t.Fatalf("%q: %v, %+v", run, err, out)
		}
		out, err = intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Only: []string{"x-ref"}})
		if err != nil || reapIDs(out.WouldRelease) != "x-ref" || out.WouldRelease[0].Only != "x-ref" || out.WouldRelease[0].UnpinnableRun {
			t.Fatalf("%q, named: %v, %+v", run, err, out)
		}
		// A real run without --only releases nothing.
		out, err = intent.Reap(bg, b.env, intent.ReapOpts{})
		if err != nil || bdB.wrote("x-ref") || len(out.Released) != 0 {
			t.Fatalf("%q, real: %v, %+v", run, err, out)
		}
		// A real run that names it releases it.
		out, err = intent.Reap(bg, b.env, intent.ReapOpts{Only: []string{"x-ref"}})
		if err != nil || reapIDs(out.Released) != "x-ref" {
			t.Fatalf("%q, real named: %v, %+v", run, err, out)
		}
	}
	_, b, bdB := reapWorld(t)
	n := bdB.add("x-ref")
	n.Status, n.Assignee = "in_progress", "someone"
	// A ref whose run is there but not shell-safe is offered bare and flagged.
	pushRefMessage(t, b, "x-ref", "run=A;$(id)\nactor=someone\nstate=held\nat=2020-01-01T00:00:00Z")
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Only: []string{"x-ref"}})
	if err != nil || reapIDs(out.WouldRelease) != "x-ref" || out.WouldRelease[0].Only != "x-ref" || !out.WouldRelease[0].UnpinnableRun {
		t.Fatalf("unsafe ref run: %v, %+v", err, out)
	}
}

func TestReapSeesBranchesOnTheLockRemoteOriginAndForks(t *testing.T) {
	a, b, _ := reapWorld(t, "x-org", "x-fork", "x-idle")
	// The claim refs stay where they are, now under the name lockr; origin is
	// a separate repository holding the work, and a fork was fetched once.
	git(t, b.dir, "remote", "rename", "origin", "lockr")
	b.env.Lock.Remote = "lockr"
	code := bareRemote(t)
	git(t, b.dir, "remote", "add", "origin", code)
	commit(t, a.dir)
	git(t, a.dir, "push", "-q", code, "HEAD:refs/heads/work/x-org")
	fork := bareRemote(t)
	git(t, a.dir, "push", "-q", fork, "HEAD:refs/heads/feat/x-fork")
	git(t, b.dir, "remote", "add", "fork", fork)
	git(t, b.dir, "fetch", "-q", "fork")

	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	ev := keptEvidence(out)
	if !strings.Contains(ev["x-org"], "branch work/x-org (remote origin)") ||
		!strings.Contains(ev["x-fork"], "branch feat/x-fork (remote fork (last fetch))") ||
		reapIDs(out.WouldRelease) != "x-idle" {
		t.Fatalf("evidence = %v (%+v)", ev, out)
	}
}

// A branch name is remote text anyone with push access sets: reap's kept
// evidence shows one holding shell metacharacters escaped.
func TestReapKeptEvidenceEscapesABranchName(t *testing.T) {
	a, b, _ := reapWorld(t, "x-sh")
	pushBranch(t, a, "x-sh/;$(id)")
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if ev := keptEvidence(out)["x-sh"]; !strings.Contains(ev, `branch invalid-branch:x-sh/\x3b\x24\x28id\x29 (remote origin)`) || strings.Contains(ev, "$(") {
		t.Fatalf("evidence = %q (%+v)", ev, out)
	}
}

// A live hold's run in reap's kept evidence prints in a form no shell acts on.
func TestReapKeptEvidenceEscapesAHoldRun(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-own")
	b := client(t, remote, "B;id", bd)
	later(b, 0)
	mustClaim(t, b, "x-own")
	later(b, 3*time.Hour)
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if ev := keptEvidence(out)["x-own"]; !strings.Contains(ev, `hold of run invalid-run:B\x3bid in live worktree`) || strings.Contains(ev, "run B;id") {
		t.Fatalf("evidence = %q (%+v)", ev, out)
	}
}

func TestReapPreviewIgnoresTheTimeBudget(t *testing.T) {
	_, b, _ := reapWorld(t, "x-1", "x-2")
	ctx, cancel := context.WithTimeout(bg, 30*time.Second)
	defer cancel()
	out, err := intent.Reap(ctx, b.env, intent.ReapOpts{DryRun: true})
	if err != nil || reapIDs(out.WouldRelease) != "x-1,x-2" || len(out.Skipped) != 0 || out.Negative() {
		t.Fatalf("err = %v, out = %+v", err, out)
	}
}

func TestReapIsNegativeWhenANamedClaimIsKept(t *testing.T) {
	a, b, _ := reapWorld(t, "x-1")
	pushBranch(t, a, "work/x-1") // work appeared after the preview
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{Only: []string{"x-1"}})
	if err != nil || len(out.Released) != 0 || len(out.Kept) != 1 || !out.Negative() {
		t.Fatalf("err = %v, out = %+v", err, out)
	}
}

func TestReapPreviewOfNamedClaims(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-work")
	pushBranch(t, a, "work/x-work")
	n := bdB.add("x-plain")
	n.Status, n.Assignee = "in_progress", "someone" // outside bops
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Only: []string{"x-work", "x-plain", "x-gone"}})
	if err != nil {
		t.Fatal(err)
	}
	// A preview reports; naming lifts the outside-bops keep, but a kept
	// claim with work does not make a preview negative. A missing id does.
	if reapIDs(out.WouldRelease) != "x-plain" || len(out.Kept) != 1 || out.Kept[0].ID != "x-work" ||
		reapIDs(out.Skipped) != "x-gone" || !out.Negative() || bdB.wrote("x-plain") {
		t.Fatalf("%+v", out)
	}
}

// pushFails makes every `bd dolt push` fail while *down is set, and records
// whether the claim ref was still there each time a push landed.
func pushFails(t *testing.T, bd *fakeBD, a *rig, id string, down *bool, refAtPush *[]string) {
	t.Helper()
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "push" {
			if *down {
				return errors.New("remote down")
			}
			*refAtPush = append(*refAtPush, liveSHA(t, a, id))
		}
		return nil
	}
}

// A reap whose takeover and release pushes both fail must not leave the ref
// gone while the remote ledger still shows the old holder: the ref stays,
// release pending, until a sync's push lands, and only then goes.
func TestReapKeepsTheRefUntilTheReleasePushLands(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1")
	down := true
	var refAtPush []string
	pushFails(t, bdB, a, "x-1", &down, &refAtPush)

	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if reapIDs(out.Released) != "x-1" || !strings.Contains(out.Released[0].Detail, "pending: run bops sync") || !out.Negative() ||
		out.Released[0].SavedTo != "" { // the note is in the local ledger; the push carries it
		t.Fatalf("%+v", out)
	}
	if bdB.count("dolt push") != 5 { // the release's five tries; the takeover pushes nothing
		t.Fatalf("pushes = %d, want the release's five tries", bdB.count("dolt push"))
	}
	sha := liveSHA(t, a, "x-1")
	if sha == "" {
		t.Fatal("the claim ref was deleted while the remote ledger may still show the old holder")
	}
	if e, ok := b.store.Entry("x-1"); !ok || !e.ReleasePending || e.SHA != sha {
		t.Fatalf("journal = %+v, %v; want release pending on the live ref", e, ok)
	}
	if n := bdB.beads["x-1"]; n.Status != "open" || n.Assignee != "" {
		t.Errorf("local ledger = %+v, want released", n)
	}

	// A sync that cannot push, or is told not to, keeps the ref too.
	if _, err := intent.Sync(bg, b.env, false); err == nil {
		t.Fatal("sync pushed through a down remote")
	}
	s, err := intent.Sync(bg, b.env, true)
	if err != nil || liveSHA(t, a, "x-1") == "" || len(s.LostClaims) != 0 {
		t.Fatalf("sync --no-push: %+v, %v; ref %q", s, err, liveSHA(t, a, "x-1"))
	}

	down = false
	s, err = intent.Sync(bg, b.env, false)
	if err != nil || len(s.LostClaims) != 0 {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	if liveSHA(t, a, "x-1") != "" {
		t.Error("sync pushed the release but left the claim ref")
	}
	if len(refAtPush) == 0 || refAtPush[0] == "" {
		t.Errorf("ref at the first push that landed = %q, want it still there", refAtPush)
	}
	if _, ok := b.store.Entry("x-1"); ok {
		t.Error("hold kept after the release finished")
	}
	if n := bdB.beads["x-1"]; n.Status != "open" || n.Assignee != "" || slices.Contains(n.Labels, "run:B") {
		t.Errorf("sync showed the released claim again: %+v", n)
	}
}

// Another command on the bead finishes the pending release first, as sync does.
func TestReapPendingReleaseIsFinishedByTheNextCommandOnTheBead(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1")
	down := true
	var refAtPush []string
	pushFails(t, bdB, a, "x-1", &down, &refAtPush)
	if out, err := intent.Reap(bg, b.env, intent.ReapOpts{}); err != nil || len(out.Released) != 1 {
		t.Fatalf("%+v, %v", out, err)
	}
	if out, err := intent.Release(bg, b.env, "x-1", "abandoned"); err == nil || out.Outcome != intent.OutcomeError || liveSHA(t, a, "x-1") == "" {
		t.Fatalf("release with the remote down: %+v, %v", out, err)
	}
	down = false
	out, err := intent.Release(bg, b.env, "x-1", "abandoned")
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Detail, "had not finished") {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "x-1") != "" || len(refAtPush) == 0 || refAtPush[0] == "" {
		t.Errorf("ref %q; ref at push %q", liveSHA(t, a, "x-1"), refAtPush)
	}
}

// A release whose local ledger write fails has not happened: reap keeps the
// claim and says so, and the ref stays with it.
func TestReapKeepsTheClaimWhenTheReleaseCannotWriteTheLedger(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1")
	bdB.fail = func(args []string) error {
		if args[0] == "comments" && args[1] == "add" && args[2] == "x-1" && slices.Contains(args, "-f") {
			return errors.New("dolt: database is locked")
		}
		return nil
	}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if err == nil || len(out.Failed) != 1 || !strings.Contains(out.Failed[0].Detail, "this run now holds x-1") || out.Failed[0].SavedTo == "" {
		t.Fatalf("err = %v, out = %+v", err, out)
	}
	if liveSHA(t, a, "x-1") == "" {
		t.Fatal("ref deleted by a release that did not happen")
	}
	if e, ok := b.store.Entry("x-1"); !ok || e.ReleasePending || !e.LedgerPending {
		t.Fatalf("journal = %+v, %v; want the claim kept, ledger pending", e, ok)
	}
}

// Takeover, evidence re-read and release run under one hold of the bead's
// lock: no sync or other bops process in the clone can act between them.
func TestReapHoldsTheBeadLockFromTakeoverToRelease(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1")
	var free []string
	bdB.fail = func(args []string) error {
		n := bdB.beads["x-1"]
		if !slices.Contains(n.Labels, "run:B") && !strings.Contains(strings.Join(n.Comments, "\n"), "run=B reason=abandoned") {
			return nil // before the takeover's display, or after the release's
		}
		if unlock, err := b.store.LockBead("x-1"); err == nil {
			unlock()
			free = append(free, strings.Join(args, " "))
		}
		return nil
	}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if err != nil || reapIDs(out.Released) != "x-1" {
		t.Fatalf("%+v, %v", out, err)
	}
	if len(free) > 0 {
		t.Errorf("bead lock free between takeover and release, at: %v", free)
	}
}

// reap judges claims from the ledger claims write: a Dolt remote on another
// repository is refused before the pull, as claim refuses it.
func TestReapRefusesALedgerOnAnotherRepository(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1")
	bdB.remotes = `[{"name":"origin","url":"git+https://example.invalid/other/repo.git"}]`
	bdB.calls = nil
	if _, err := intent.Reap(bg, b.env, intent.ReapOpts{}); err == nil {
		t.Fatal("reap ran against a ledger on another repository")
	}
	if bdB.count("dolt pull") != 0 || bdB.wrote("x-1") || liveSHA(t, a, "x-1") == "" {
		t.Errorf("reap pulled or wrote: %v", bdB.calls)
	}
}

// When the pushes land, the release's push still comes before the ref delete.
func TestReapPushesTheReleaseBeforeDeletingTheRef(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1")
	down := false
	var refAtPush []string
	pushFails(t, bdB, a, "x-1", &down, &refAtPush)
	inner := bdB.fail
	marked := false // the release's push runs with release_pending already written
	bdB.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "push" && strings.Contains(strings.Join(bdB.beads["x-1"].Comments, "\n"), "reason=abandoned") {
			e, _ := b.store.Entry("x-1")
			marked = e.ReleasePending
		}
		return inner(args)
	}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{})
	if !marked {
		t.Error("release_pending not written before the release's push: a crash during it would leave a live claim")
	}
	if err != nil || reapIDs(out.Released) != "x-1" || strings.Contains(out.Released[0].Detail, "pending") || out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	// The takeover writes its display locally and pushes nothing; the
	// release's push carries both.
	if len(refAtPush) != 1 || slices.Contains(refAtPush, "") {
		t.Fatalf("ref at each push = %q, want one push, the release's, with the ref live", refAtPush)
	}
	if liveSHA(t, a, "x-1") != "" {
		t.Error("ref left after a release whose push landed")
	}
}

// A hold released but waiting on its push is no claim of the run's: not
// listed as mine, and no reason for claim --next to refuse.
func TestAPendingReleaseIsNotAClaimOfTheRun(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1")
	down := true
	var refAtPush []string
	pushFails(t, bdB, a, "x-1", &down, &refAtPush)
	if out, err := intent.Reap(bg, b.env, intent.ReapOpts{}); err != nil || len(out.Released) != 1 {
		t.Fatalf("%+v, %v", out, err)
	}
	ss, err := intent.SessionStart(bg, b.env)
	if err != nil || slices.Contains(ss.Mine, "x-1") {
		t.Fatalf("session-start: mine = %v, %v", ss.Mine, err)
	}
	cn, err := intent.ClaimNext(bg, b.env)
	if cn != nil && strings.Contains(cn.Reason, "already holds") {
		t.Fatalf("claim --next refused for a released bead: %+v, %v", cn, err)
	}
}

// A pending release whose ref another machine took over meanwhile is that
// machine's claim now: finishing it drops the hold and pushes nothing.
func TestAPendingReleaseTakenOverIsDroppedNotPushed(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1")
	down := true
	var refAtPush []string
	pushFails(t, bdB, a, "x-1", &down, &refAtPush)
	if out, err := intent.Reap(bg, b.env, intent.ReapOpts{}); err != nil || len(out.Released) != 1 {
		t.Fatalf("%+v, %v", out, err)
	}
	takeOver(t, a, "x-1")
	newSHA := liveSHA(t, a, "x-1")
	down = false
	bdB.calls = nil
	if _, err := intent.Sync(bg, b.env, true); err != nil { // --no-push: pushes nothing itself
		t.Fatal(err)
	}
	if rel, err := intent.Release(bg, b.env, "x-1", "abandoned"); err != nil || rel.Outcome != intent.OutcomeLost {
		t.Fatalf("release: %+v, %v; want lost", rel, err)
	}
	if bdB.count("dolt push") != 0 {
		t.Errorf("pushed a moot release over the new holder's claim: %v", bdB.calls)
	}
	if liveSHA(t, a, "x-1") != newSHA {
		t.Error("the new holder's ref was touched")
	}
	if _, ok := b.store.Entry("x-1"); ok {
		t.Error("hold kept after its ref was taken over")
	}
}

// The command that finds such a release lost logs the ref_check as its
// own, not as the release's.
func TestAPendingReleaseTakenOverIsLoggedLostByTheCommandThatFoundIt(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1")
	down := true
	var refAtPush []string
	pushFails(t, bdB, a, "x-1", &down, &refAtPush)
	if out, err := intent.Reap(bg, b.env, intent.ReapOpts{}); err != nil || len(out.Released) != 1 {
		t.Fatalf("%+v, %v", out, err)
	}
	takeOver(t, a, "x-1")
	down = false
	if _, err := intent.Note(bg, b.env, "x-1", "late\n\nNEXT: none"); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, ev := range eventsAt(t, "ref_check") {
		if ev.Outcome == intent.OutcomeLost {
			got = append(got, ev.Command)
		}
	}
	if !slices.Contains(got, "note") || slices.Contains(got, "release") {
		t.Errorf("ref_check lost logged by %q; want note", got)
	}
	for _, ev := range eventsAt(t, "ref_check") {
		if ev.Command == "note" && ev.Outcome == intent.OutcomeLost && ev.SHA != liveSHA(t, a, "x-1") {
			t.Errorf("lost line sha = %q; want the live ref's", ev.SHA)
		}
	}
}

// One failed push in a sync is not retried for every other pending release.
func TestSyncTriesOnePendingReleasePushPerRun(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1", "x-2")
	down := true
	var refAtPush []string
	pushFails(t, bdB, a, "x-1", &down, &refAtPush)
	if out, err := intent.Reap(bg, b.env, intent.ReapOpts{}); err != nil || len(out.Released) != 2 {
		t.Fatalf("%+v, %v", out, err)
	}
	bdB.calls = nil
	s, err := intent.Sync(bg, b.env, false)
	if err == nil {
		t.Fatal("sync pushed through a down remote")
	}
	// One pending release's push (5 tries) and sync's own (5 tries); the
	// second pending release is not tried, only warned about.
	if pushes := bdB.count("dolt push"); pushes != 10 || liveSHA(t, a, "x-1") == "" || liveSHA(t, a, "x-2") == "" {
		t.Fatalf("pushes %d, refs %q %q", pushes, liveSHA(t, a, "x-1"), liveSHA(t, a, "x-2"))
	}
	if !strings.Contains(strings.Join(s.Warnings, "\n"), "failed earlier in this sync") {
		t.Errorf("warnings = %v", s.Warnings)
	}
}

// reap judges claims only: it never reads the bead of an old held ref with
// no in-progress claim, as stale does to tell a parked claim from an orphan.
func TestReapDoesNotReadTheBeadsOfOrphanRefs(t *testing.T) {
	a, bd, _ := staleWorld(t)
	bd.calls = nil
	if _, err := intent.Reap(bg, a.env, intent.ReapOpts{DryRun: true}); err != nil {
		t.Fatal(err)
	}
	for _, c := range bd.calls {
		if c[0] == "show" && c[1] == "x-orphan" {
			t.Fatalf("reap read the orphan's bead: %v", bd.calls)
		}
	}
}

// runIDAt is a run id as bops writes it, dated at.
func runIDAt(at time.Time) string {
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	ms := at.UnixMilli()
	var b [10]byte
	for k := 9; k >= 0; k-- {
		b[k] = alphabet[ms&31]
		ms >>= 5
	}
	return string(b[:]) + "0000000000000000"
}

// A ledger-only claim with a real bops run and a ULID-shaped label dated in
// the future (a hand-written run:7ZZZ..., or a clock far ahead) is reported,
// pinned and taken over by the real run in either label order: by stale,
// status and reap, in reap's only, in the takeover= and release note of a
// real reap, and in claim --force's takeover= and a plain claim's refusal.
// A bops:claimed comment naming a run outranks both, even an older run, with
// a field added to the comment or not.
func TestALedgerClaimIsJudgedByItsRealRunNotAFutureDatedLabel(t *testing.T) {
	now := time.Now().UTC()
	real, older := runIDAt(now.Add(-4*time.Hour)), runIDAt(now.Add(-5*time.Hour))
	future := runIDAt(now.Add(10 * time.Hour)) // ahead of every clock below by more than the skew
	const forged = "7ZZZZZZZZZZZZZZZZZZZZZZZZZ"
	for _, tc := range []struct {
		name     string
		labels   []string
		comments []string
		run      string
	}{
		{"forged label", []string{"run:" + forged, "run:" + real}, nil, real},
		{"clock far ahead", []string{"run:" + future, "run:" + real}, nil, real},
		{"claimed real run", []string{"run:" + forged, "run:" + real}, []string{"bops:claimed run=" + real + " actor=someone machine=far"}, real},
		{"claimed older run", []string{"run:" + forged, "run:" + real, "run:" + older}, []string{"bops:claimed run=" + older + " actor=someone machine=far"}, older},
		{"claimed with a nonce", []string{"run:" + forged, "run:" + real, "run:" + older}, []string{"bops:claimed run=" + older + " nonce=n1 actor=someone machine=far"}, older},
	} {
		reversed := slices.Clone(tc.labels)
		slices.Reverse(reversed)
		for _, order := range [][]string{tc.labels, reversed} {
			setup := func(n *bead) {
				old := now.Add(-3 * time.Hour)
				n.Status, n.Assignee, n.Labels, n.Updated = "in_progress", "someone", slices.Clone(order), old
				n.Comments = slices.Clone(tc.comments)
				n.CommentTimes = nil
				for range tc.comments {
					n.CommentTimes = append(n.CommentTimes, old)
				}
			}
			_, b, bdB := reapWorld(t)
			n := bdB.add("x-raw")
			setup(n)

			st, err := intent.Stale(bg, b.env, intent.StaleOpts{AllMachines: true})
			if err != nil || len(st.Stale) != 1 || st.Stale[0].Run != tc.run {
				t.Errorf("%s %q: stale %v, %+v; want run %s", tc.name, order, err, st, tc.run)
			}
			ss, err := intent.Status(bg, b.env, intent.StatusOpts{})
			if c := statusByID(ss)["x-raw"]; err != nil || c.Run != tc.run {
				t.Errorf("%s %q: status %v, %+v; want run %s", tc.name, order, err, c, tc.run)
			}
			rp, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true})
			if err != nil || len(rp.WouldRelease) != 1 || rp.WouldRelease[0].Run != tc.run || rp.WouldRelease[0].Only != intent.OnlyEntry("x-raw", tc.run) {
				t.Errorf("%s %q: reap preview %v, %+v; want run and only by %s", tc.name, order, err, rp, tc.run)
			}
			rp, err = intent.Reap(bg, b.env, intent.ReapOpts{})
			if err != nil || reapIDs(rp.Released) != "x-raw" || rp.Released[0].Run != tc.run || n.Status != "open" {
				t.Fatalf("%s %q: reap %v, %+v; ledger %+v", tc.name, order, err, rp, n)
			}
			if all := strings.Join(n.Comments, "\n"); !strings.Contains(all, "(run "+tc.run+")") || !strings.Contains(all, "takeover="+tc.run) ||
				strings.Contains(all, "takeover="+forged) || strings.Contains(all, "takeover="+future) {
				t.Errorf("%s %q: release note or takeover does not name run %s: %q", tc.name, order, tc.run, n.Comments)
			}

			// claim --force and a plain claim's refusal name the same run.
			_, c, _, bdC := pair(t, "x-1")
			m := bdC.beads["x-1"]
			setup(m)
			m.Assignee = "" // a refusal names the run only with no assignee
			out, err := intent.Claim(bg, c.env, "x-1", false)
			if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "carries run:"+tc.run+";") {
				t.Errorf("%s %q: plain claim %v, %+v; want a refusal naming run %s", tc.name, order, err, out, tc.run)
			}
			m.Assignee = "someone"
			if p := mustForce(t, c, "x-1").Previous; p == nil || p.Run != tc.run {
				t.Errorf("%s %q: claim --force previous = %+v, want run %s", tc.name, order, p, tc.run)
			}
			if all := strings.Join(m.Comments, "\n"); !strings.Contains(all, "takeover="+tc.run) {
				t.Errorf("%s %q: claim --force takeover does not name run %s: %q", tc.name, order, tc.run, m.Comments)
			}
		}
	}
}

// When the bead's comments cannot be read to choose its run, claim --force still takes a
// ledger-only claim over by the run its labels alone give, the real bops run
// and not a future-dated label, though a comment names an older run.
func TestForceFallsBackToTheLabelsWhenCommentsCannotBeRead(t *testing.T) {
	now := time.Now().UTC()
	real, older := runIDAt(now.Add(-4*time.Hour)), runIDAt(now.Add(-5*time.Hour))
	_, c, _, bd := pair(t, "x-1")
	n := bd.beads["x-1"]
	n.Assignee, n.Status, n.Updated = "someone", "in_progress", now.Add(-3*time.Hour)
	n.Labels = []string{"run:7ZZZZZZZZZZZZZZZZZZZZZZZZZ", "run:" + older, "run:" + real}
	n.Comments, n.CommentTimes = []string{"bops:claimed run=" + older + " actor=someone machine=far"}, []time.Time{now.Add(-3 * time.Hour)}
	read := 0
	bd.fail = func(args []string) error {
		// The first read chooses the run; later ones (the claim's duplicate
		// check) succeed, so the takeover's comment is written.
		if len(args) > 1 && args[0] == "comments" && args[1] == "x-1" && (len(args) == 2 || args[2] == "--json") {
			if read++; read == 1 {
				return errors.New("comments unreadable")
			}
		}
		return nil
	}
	if p := mustForce(t, c, "x-1").Previous; p == nil || p.Run != real {
		t.Fatalf("previous = %+v, want run %s", p, real)
	}
	if read == 0 {
		t.Fatal("claim --force never tried to read the comments")
	}
	if all := strings.Join(n.Comments, "\n"); !strings.Contains(all, "takeover="+real) {
		t.Errorf("takeover does not name run %s: %q", real, n.Comments)
	}
}
