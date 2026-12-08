package intent_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/forge"
	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// searchForge is a fake forge that answers SearchMRs from a map of bead id to
// merge requests, or with err, and logs what it was asked.
type searchForge struct {
	mrs   map[string][]forge.MR
	err   error
	block bool // wait for the context instead of answering
	asked []string
	// later, when set, answers every search after the first.
	later map[string][]forge.MR
	// laterErr, when set, fails every search after the first.
	laterErr error
	// onSearch, when set, runs at the start of each search.
	onSearch func()
	// recent answers RecentMRs, the listing, or recentErr fails it; listed
	// counts the listings. recentLater, when set, answers every listing
	// after the first. The listing runs beside a search, so it touches only
	// these fields.
	recent, recentLater []forge.MR
	recentErr           error
	listed              int
}

func (f *searchForge) Name() string                                   { return "fake" }
func (f *searchForge) IsMerged(context.Context, string) forge.Merged  { return forge.Unknown }
func (f *searchForge) RefSHA(context.Context, string) (string, error) { return "", errors.New("no") }
func (f *searchForge) SearchMRs(ctx context.Context, text string) ([]forge.MR, error) {
	f.asked = append(f.asked, text)
	if f.onSearch != nil {
		f.onSearch()
	}
	if f.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if f.laterErr != nil && len(f.asked) > 1 {
		return nil, f.laterErr
	}
	if f.later != nil && len(f.asked) > 1 {
		return f.later[text], f.err
	}
	return f.mrs[text], f.err
}

func (f *searchForge) RecentMRs(context.Context) ([]forge.MR, error) {
	f.listed++
	if f.recentLater != nil && f.listed > 1 {
		return f.recentLater, f.recentErr
	}
	return f.recent, f.recentErr
}

const forkPR = "https://github.com/someone/fork/pull/9"

func TestReapKeepsAClaimWithAnOpenOrMergedMROnTheForge(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-open", "x-merged", "x-closed", "x-other", "x-idle", "x-odd")
	f := &searchForge{mrs: map[string][]forge.MR{
		// Opened from a fork: no branch on any remote this clone sees.
		"x-open": {{URL: forkPR, Title: "Some work", Branch: "patch/x-open", State: "open"}},
		// Merged with its branch deleted.
		"x-merged": {{URL: "https://github.com/o/r/pull/3", Title: "fix the thing (x-merged)", Branch: "gone", State: "merged"}},
		// A state the code does not know keeps the claim.
		"x-odd": {{URL: "https://github.com/o/r/pull/6", Title: "x-odd", State: "draft"}},
		// Closed without merging is not work.
		"x-closed": {{URL: "https://github.com/o/r/pull/4", Title: "x-closed attempt", Branch: "work/x-closed", State: "closed"}},
		// The search found it only in the body: neither title nor branch names it.
		"x-other": {{URL: "https://github.com/o/r/pull/5", Title: "unrelated x-other2", Branch: "main", State: "open"}},
	}}

	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	kept := keptEvidence(out)
	if kept["x-open"] != "mr "+forkPR+" (open, found on the forge)" {
		t.Errorf("x-open evidence = %q", kept["x-open"])
	}
	if kept["x-merged"] != "mr https://github.com/o/r/pull/3 (merged, found on the forge)"+override("x-merged") {
		t.Errorf("x-merged evidence = %q", kept["x-merged"])
	}
	if kept["x-odd"] != "mr https://github.com/o/r/pull/6 (draft, found on the forge)" {
		t.Errorf("x-odd evidence = %q", kept["x-odd"])
	}
	if got := reapIDs(out.WouldRelease); got != "x-closed,x-idle,x-other" {
		t.Errorf("would_release = %q, want x-closed,x-idle,x-other", got)
	}
	if slices.Contains(out.Warnings, intent.ReapNoForge) {
		t.Errorf("warned of no forge with one: %v", out.Warnings)
	}
	for _, id := range []string{"x-open", "x-merged"} {
		if bdB.wrote(id) {
			t.Errorf("dry run wrote %s", id)
		}
	}
}

func TestReapKeepsTheClaimWhenTheForgeDoesNotAnswer(t *testing.T) {
	for _, tc := range []struct {
		name string
		f    *searchForge
		want string
		warn bool // the run warns the forge did not answer
	}{
		{"error", &searchForge{err: errors.New("gh: HTTP 502")}, "forge unanswered, so kept: gh: HTTP 502", true},
		{"incomplete", &searchForge{err: forge.ErrIncomplete, mrs: map[string][]forge.MR{
			"x-1": {{URL: "https://github.com/o/r/pull/4", Title: "nothing", Branch: "main", State: "open"}}}},
			"forge unanswered, so kept: " + forge.ErrIncomplete.Error(), false},
		// The command has no deadline: only the forge's own clock stops it.
		{"timeout", &searchForge{block: true}, "forge unanswered, so kept: context deadline exceeded", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, b, bdB := reapWorld(t, "x-1")
			start := time.Now()
			out, err := intent.Reap(bg, b.env, intent.ReapOpts{Forge: tc.f, ForgeClock: 200 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			if time.Since(start) > 10*time.Second {
				t.Errorf("forge search was not bounded: %s", time.Since(start))
			}
			if len(out.Released) != 0 || keptEvidence(out)["x-1"] != tc.want {
				t.Fatalf("want x-1 kept with %q: %+v", tc.want, out)
			}
			if bdB.wrote("x-1") || bdB.beads["x-1"].Assignee != "tester" {
				t.Errorf("claim was touched: %+v", bdB.beads["x-1"])
			}
			if slices.Contains(out.Warnings, intent.ReapForgeUnanswered) != tc.warn {
				t.Errorf("warnings = %v, want the unanswered forge named: %v", out.Warnings, tc.warn)
			}
		})
	}
}

func TestReapReleasesWhenTheForgeFindsNothingAndSaysSo(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-idle", "x-branch")
	pushBranch(t, b, "work/x-branch")
	f := &searchForge{}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if reapIDs(out.Released) != "x-idle" {
		t.Fatalf("%+v", out)
	}
	// A search per claim with no other evidence, before and after its
	// takeover; none for the one a branch keeps.
	if !slices.Equal(f.asked, []string{"x-idle", "x-idle"}) {
		t.Errorf("forge asked about %v, want only x-idle", f.asked)
	}
	if all := strings.Join(bdB.beads["x-idle"].Comments, "\n"); !strings.Contains(all, "nor did the forge find an open or merged merge request") {
		t.Errorf("comments = %v", bdB.beads["x-idle"].Comments)
	}
}

func TestReapWarnsWithoutAForgeToSearch(t *testing.T) {
	_, b, _ := reapWorld(t, "x-1")
	for _, f := range []forge.Forge{nil, mustNone(t)} {
		out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(out.Warnings, intent.ReapNoForge) || reapIDs(out.WouldRelease) != "x-1" {
			t.Errorf("forge %v: %+v", f, out)
		}
	}
}

func mustNone(t *testing.T) forge.Forge {
	t.Helper()
	f, err := forge.Select(bg, "none", "", func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("no remote")
	})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestReapForgeTitleMatching(t *testing.T) {
	for _, tc := range []struct {
		title, id string
		want      bool
	}{
		{"fix: reap asks the forge (bops-260)", "bops-260", true},
		{"BOPS-260: reap", "bops-260", true},
		{"bops-2601 something", "bops-260", false},
		{"issue 260 fixed", "bops-260", false}, // a bare suffix is not enough in prose
		{"abops-260", "bops-260", false},
		// Only the bead's own id: an epic's or sibling's merge request is
		// that bead's work; a child's id carries the bead's.
		{"epic work (bops-260)", "bops-260.2", false},
		{"bops-260.1: sibling", "bops-260.2", false},
		{"bops-260.2.1: grandchild", "bops-260.2", true},
		{"bops-260.21", "bops-260.2", false},
		{"child work (bops-260.2)", "bops-260.2", true},
		{"fix bops-260.2.", "bops-260.2", true},
		{"bops-260.2/bops-260.3", "bops-260.2", true},
	} {
		f := &searchForge{mrs: map[string][]forge.MR{tc.id: {{URL: "https://github.com/o/r/pull/1", Title: tc.title, State: "open"}}}}
		_, b, _ := reapWorld(t, tc.id)
		out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
		if err != nil {
			t.Fatal(err)
		}
		if got := len(out.Kept) == 1; got != tc.want {
			t.Errorf("title %q, id %q: kept = %v, want %v", tc.title, tc.id, got, tc.want)
		}
	}
}

// A merge request opened between the first search and the takeover keeps the
// claim: the forge is asked again under the bead lock.
func TestReapSearchesTheForgeAgainAfterTheTakeover(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1")
	f := &searchForge{later: map[string][]forge.MR{"x-1": {{URL: forkPR, Title: "x-1: work", State: "open"}}}}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Released) != 0 || len(out.Failed) != 1 || out.Failed[0].Outcome != intent.OutcomeHeld ||
		!strings.Contains(out.Failed[0].Detail, "taken over, then found work: mr "+forkPR) {
		t.Fatalf("want the claim held after the takeover: %+v", out)
	}
	if len(f.asked) != 2 {
		t.Errorf("forge asked %d times, want 2", len(f.asked))
	}
	if bdB.beads["x-1"].Status != "in_progress" {
		t.Errorf("ledger = %+v", bdB.beads["x-1"])
	}
}

// A preview with too little time left for a forge search lists the rest
// under skipped rather than keep them on searches the deadline cut short.
func TestReapPreviewStopsSearchingWhenTimeRunsOut(t *testing.T) {
	_, b, _ := reapWorld(t, "x-1", "x-2")
	f := &searchForge{}
	ctx, cancel := context.WithTimeout(bg, 10*time.Second)
	defer cancel()
	out, err := intent.Reap(ctx, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if reapIDs(out.Skipped) != "x-1,x-2" || len(f.asked) != 0 || len(out.WouldRelease) != 0 {
		t.Fatalf("want both skipped unsearched: asked %v, %+v", f.asked, out)
	}
}

// A full page that does contain a match is evidence, not an unanswered forge.
func TestReapKeepsAMatchFromAFullPage(t *testing.T) {
	_, b, _ := reapWorld(t, "x-1")
	f := &searchForge{err: forge.ErrIncomplete, mrs: map[string][]forge.MR{
		"x-1": {{URL: forkPR, Title: "x-1: work", State: "open"}}}}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if keptEvidence(out)["x-1"] != "mr "+forkPR+" (open, found on the forge)" || slices.Contains(out.Warnings, intent.ReapForgeUnanswered) {
		t.Fatalf("%+v", out)
	}
}

// A search that fails after the takeover keeps the claim with this run.
func TestReapHoldsWhenTheForgeFailsAfterTheTakeover(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1")
	f := &searchForge{laterErr: errors.New("gh: HTTP 502")}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Released) != 0 || len(out.Failed) != 1 || out.Failed[0].Outcome != intent.OutcomeHeld ||
		!strings.Contains(out.Failed[0].Detail, "forge unanswered, so kept") || !slices.Contains(out.Warnings, intent.ReapForgeUnanswered) {
		t.Fatalf("%+v", out)
	}
	if bdB.beads["x-1"].Status != "in_progress" {
		t.Errorf("ledger = %+v", bdB.beads["x-1"])
	}
}

// After one search goes unanswered, the rest are not made: a dead forge
// costs one clock, not one per claim.
func TestReapAsksADeadForgeOnce(t *testing.T) {
	_, b, _ := reapWorld(t, "x-1", "x-2")
	f := &searchForge{err: errors.New("exec: gh: not found")}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.asked) != 1 || len(out.Kept) != 2 || !strings.Contains(keptEvidence(out)["x-2"], "an earlier search failed: exec: gh: not found") {
		t.Fatalf("asked %v: %+v", f.asked, out)
	}
}

// With no forge to wait on, a preview's deadline skips nothing, and a claim
// local evidence keeps is listed as kept, not skipped.
func TestReapPreviewTimeGateOnlyGuardsSearches(t *testing.T) {
	a, b, _ := reapWorld(t, "x-1", "x-2")
	pushBranch(t, a, "work/x-1")
	ctx, cancel := context.WithTimeout(bg, 10*time.Second)
	defer cancel()
	out, err := intent.Reap(ctx, b.env, intent.ReapOpts{DryRun: true})
	if err != nil || reapIDs(out.WouldRelease) != "x-2" || len(out.Skipped) != 0 {
		t.Fatalf("no forge: err = %v, %+v", err, out)
	}
	out, err = intent.Reap(ctx, b.env, intent.ReapOpts{DryRun: true, Forge: &searchForge{}})
	if err != nil || len(out.Kept) != 1 || out.Kept[0].ID != "x-1" || reapIDs(out.Skipped) != "x-2" {
		t.Fatalf("forge: err = %v, %+v", err, out)
	}
}

// The merge request's author is shown in the evidence when the forge gives
// one: anyone can name a bead in a merge request's title.
func TestReapShowsTheMRAuthor(t *testing.T) {
	_, b, _ := reapWorld(t, "x-1", "x-2")
	f := &searchForge{mrs: map[string][]forge.MR{
		"x-1": {{URL: forkPR, Title: "x-1: work", State: "open", Author: "someone"}},
		"x-2": {{URL: "https://github.com/o/r/pull/4", Title: "x-2", State: "merged"}},
	}}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	ev := keptEvidence(out)
	if ev["x-1"] != "mr "+forkPR+" (open, found on the forge, author someone)" ||
		ev["x-2"] != "mr https://github.com/o/r/pull/4 (merged, found on the forge)"+override("x-2") {
		t.Fatalf("evidence = %q", ev)
	}
}

// A merge request URL the forge gives is text whoever opened it shaped: one
// holding shell metacharacters shows escaped in the evidence.
func TestReapEscapesAForgeMRURL(t *testing.T) {
	_, b, _ := reapWorld(t, "x-1")
	f := &searchForge{mrs: map[string][]forge.MR{
		"x-1": {{URL: "https://h/o/r;`id`|x/pull/5", Title: "x-1", State: "open"}},
	}}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if ev := keptEvidence(out)["x-1"]; ev != `mr invalid-ref:https\x3a//h/o/r\x3b\x60id\x60\x7cx/pull/5 (open, found on the forge)` {
		t.Fatalf("evidence = %q", ev)
	}
	// One with no usable URL says so plainly, not as an escaped ref.
	f.mrs["x-1"][0].URL = "not a url"
	if out, err = intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f}); err != nil {
		t.Fatal(err)
	}
	if ev := keptEvidence(out)["x-1"]; ev != "mr (no usable URL) (open, found on the forge)" {
		t.Fatalf("evidence = %q", ev)
	}
}

// A forge that refuses to search this repository (no owner/repo for gh) keeps
// the claim with a warning naming the remote's URL, not the CLI's login.
func TestReapSaysWhenTheForgeCannotSearchTheRepository(t *testing.T) {
	_, b, _ := reapWorld(t, "x-1", "x-2")
	f := &searchForge{err: fmt.Errorf("%w: the lock remote's URL path o/r/x on github.com is not owner/repo, which gh needs", forge.ErrCannotSearch)}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	ev := keptEvidence(out)
	if len(out.Kept) != 2 || !strings.HasPrefix(ev["x-1"], "forge cannot search, so kept: ") || !strings.Contains(ev["x-1"], "not owner/repo") ||
		!strings.HasPrefix(ev["x-2"], "forge cannot search, so kept: an earlier search was refused") {
		t.Fatalf("%+v", out)
	}
	if !slices.Contains(out.Warnings, intent.ReapForgeCannotSearch) || slices.Contains(out.Warnings, intent.ReapForgeUnanswered) {
		t.Errorf("warnings = %v", out.Warnings)
	}
}

// override is the evidence a merged merge request that keeps id's claim adds.
func override(id string) string {
	return ";if a merged merge request above finished this claim's work, a person releases it with bops reap --dry-run=false --forge none --only " + id + "@A"
}

// claimedAt gives id's claim, by run A, a bops:claimed comment written at at.
func claimedAt(bd *fakeBD, id string, at time.Time) {
	n := bd.beads[id]
	n.Comments = append(n.Comments, "bops:claimed run=A actor=tester machine=box")
	for len(n.CommentTimes) < len(n.Comments)-1 {
		n.CommentTimes = append(n.CommentTimes, time.Time{})
	}
	n.CommentTimes = append(n.CommentTimes, at)
}

// A merged merge request counts only when it merged after the claim was made
// (less ten minutes of clock skew): one merged before is an earlier claim's
// work, as on a reopened bead or an epic whose child merged, and would keep
// the claim for good. With no time for either, it still counts.
func TestReapCountsAMergedMROnlyWhenItMergedAfterTheClaim(t *testing.T) {
	ids := []string{"x-before", "x-child", "x-after", "x-skew", "x-unmerged-time", "x-unclaimed-time", "x-started", "x-first", "x-open"}
	_, b, bdB := reapWorld(t, ids...)
	claim := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	for _, id := range ids {
		if id != "x-unclaimed-time" && id != "x-started" {
			claimedAt(bdB, id, claim)
		}
	}
	// A claim taken twice by the same run is as old as its first claim.
	claimedAt(bdB, "x-first", claim.Add(3*time.Hour))
	// No bops:claimed comment: started_at, which a takeover or display write
	// rewrites, does not stand in for one, so the merge still counts.
	started := claim
	bdB.beads["x-started"].Started = &started
	// Another run's claim says nothing of this one.
	bdB.beads["x-unclaimed-time"].Comments = []string{"bops:claimed run=Z actor=tester machine=box"}
	bdB.beads["x-unclaimed-time"].CommentTimes = []time.Time{claim}
	mr := func(n int, title string, merged time.Time) forge.MR {
		return forge.MR{URL: fmt.Sprintf("https://github.com/o/r/pull/%d", n), Title: title, State: "merged", MergedAt: merged}
	}
	f := &searchForge{mrs: map[string][]forge.MR{
		"x-before":         {mr(1, "x-before", claim.Add(-time.Hour))},
		"x-child":          {mr(2, "x-child.1: part", claim.Add(-24*time.Hour))},
		"x-after":          {mr(3, "x-after", claim.Add(time.Hour))},
		"x-skew":           {mr(4, "x-skew", claim.Add(-5*time.Minute))},
		"x-unmerged-time":  {mr(5, "x-unmerged-time", time.Time{})},
		"x-unclaimed-time": {mr(6, "x-unclaimed-time", claim.Add(-time.Hour))},
		"x-started":        {mr(7, "x-started", claim.Add(-time.Hour))},
		"x-first":          {mr(8, "x-first", claim.Add(time.Hour))},
		// An open one counts whenever it was opened.
		"x-open": {{URL: forkPR, Title: "x-open", State: "open"}, mr(9, "x-open", claim.Add(-time.Hour))},
	}}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if got := reapIDs(out.WouldRelease); got != "x-before,x-child" {
		t.Errorf("would_release = %q, want x-before,x-child", got)
	}
	kept := keptEvidence(out)
	for id, n := range map[string]int{"x-after": 3, "x-skew": 4, "x-unmerged-time": 5, "x-unclaimed-time": 6, "x-started": 7, "x-first": 8} {
		if want := fmt.Sprintf("mr https://github.com/o/r/pull/%d (merged, found on the forge)", n) + override(id); kept[id] != want {
			t.Errorf("%s evidence = %q, want %q", id, kept[id], want)
		}
	}
	if kept["x-open"] != "mr "+forkPR+" (open, found on the forge)" {
		t.Errorf("x-open evidence = %q", kept["x-open"])
	}

	// The real run releases the one merged before its claim, and keeps the
	// one merged after.
	out, err = intent.Reap(bg, b.env, intent.ReapOpts{Forge: f, Only: []string{"x-before", "x-after"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := reapIDs(out.Released); got != "x-before" || keptEvidence(out)["x-after"] == "" {
		t.Fatalf("released = %q, want x-before, x-after kept: %+v", got, out)
	}
	if bdB.beads["x-before"].Status == "in_progress" || bdB.beads["x-after"].Status != "in_progress" {
		t.Errorf("ledger: x-before %+v, x-after %+v", bdB.beads["x-before"], bdB.beads["x-after"])
	}
}

// After the takeover the forge is asked against the claim reap judged, not
// its own takeover: a merge request merged since that claim was made keeps
// it, and one merged before does not.
func TestReapJudgesTheMergeAfterTheTakeoverAgainstTheOldClaim(t *testing.T) {
	for _, tc := range []struct {
		name   string
		merged time.Duration // after the claim
		held   bool
	}{{"after", time.Hour, true}, {"before", -time.Hour, false}} {
		t.Run(tc.name, func(t *testing.T) {
			_, b, bdB := reapWorld(t, "x-1")
			claim := time.Now().UTC().Add(-2 * time.Hour)
			claimedAt(bdB, "x-1", claim)
			f := &searchForge{later: map[string][]forge.MR{"x-1": {{URL: "https://github.com/o/r/pull/3", Title: "x-1", State: "merged", MergedAt: claim.Add(tc.merged)}}}}
			out, err := intent.Reap(bg, b.env, intent.ReapOpts{Forge: f})
			if err != nil {
				t.Fatal(err)
			}
			if len(f.asked) != 2 {
				t.Errorf("forge asked %d times, want 2", len(f.asked))
			}
			if !tc.held {
				if reapIDs(out.Released) != "x-1" {
					t.Fatalf("want x-1 released: %+v", out)
				}
				return
			}
			if len(out.Released) != 0 || len(out.Failed) != 1 || out.Failed[0].Outcome != intent.OutcomeHeld ||
				!strings.Contains(out.Failed[0].Detail, "taken over, then found work: mr https://github.com/o/r/pull/3 (merged") {
				t.Fatalf("want the claim held after the takeover: %+v", out)
			}
		})
	}
}

// The override is offered only when the forge found merged merge requests and
// nothing else: --forge none would drop an open one, live work, too.
func TestReapOffersNoOverrideBesideAnOpenMR(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1", "x-2")
	claim := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	claimedAt(bdB, "x-1", claim)
	claimedAt(bdB, "x-2", claim)
	merged := forge.MR{URL: "https://github.com/o/r/pull/3", Title: "x-1", State: "merged", MergedAt: claim.Add(time.Hour)}
	odd := forge.MR{URL: "https://github.com/o/r/pull/5", Title: "x-2", State: "draft"}
	f := &searchForge{mrs: map[string][]forge.MR{
		"x-1": {merged, {URL: forkPR, Title: "x-1 again", State: "open"}},
		"x-2": {{URL: "https://github.com/o/r/pull/4", Title: "x-2", State: "merged", MergedAt: claim.Add(time.Hour)}, odd},
	}}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	for id, ev := range keptEvidence(out) {
		if strings.Contains(ev, "--forge none") {
			t.Errorf("%s offered --forge none beside live work: %q", id, ev)
		}
	}
	if len(out.Kept) != 2 {
		t.Fatalf("want both kept: %+v", out)
	}
}

// A claim with no ref is held by any of its run: labels, so its time is the
// earliest bops:claimed comment of any of them, not only its reported run's.
func TestReapTimesALedgerClaimByAllItsRuns(t *testing.T) {
	const older, newer = "01M8A00000000000000000000Z", "01M8G1K10KYXH1EB0J8MTVJ295"
	_, b, bdB := reapWorld(t)
	n := bdB.add("x-raw")
	n.Status, n.Assignee, n.Labels = "in_progress", "someone", []string{"run:" + older, "run:" + newer}
	claim := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	n.Comments = []string{"bops:claimed run=" + older + " actor=someone machine=box", "bops:claimed run=" + newer + " actor=someone machine=box"}
	n.CommentTimes = []time.Time{claim, claim.Add(3 * time.Hour)}
	f := &searchForge{mrs: map[string][]forge.MR{"x-raw": {{URL: "https://github.com/o/r/pull/3", Title: "x-raw", State: "merged", MergedAt: claim.Add(time.Hour)}}}}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	want := "mr https://github.com/o/r/pull/3 (merged, found on the forge)" + strings.Replace(override("x-raw"), "@A", "@"+newer, 1)
	if got := keptEvidence(out)["x-raw"]; got != want {
		t.Fatalf("x-raw evidence = %q, want %q: %+v", got, want, out)
	}
}

// A run that claims a bead again after its own release writes no second
// bops:claimed comment, so its claim is timed from that release: a merge
// before it was the earlier claim's work.
func TestReapTimesARunsReclaimFromItsRelease(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1", "x-2")
	first := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	released := first.Add(48 * time.Hour)
	for _, id := range []string{"x-1", "x-2"} {
		n := bdB.beads[id]
		n.Comments = []string{"bops:claimed run=A actor=tester machine=box", "bops:released run=A reason=abandoned op=o1"}
		n.CommentTimes = []time.Time{first, released}
	}
	mr := func(id string, merged time.Time) []forge.MR {
		return []forge.MR{{URL: "https://github.com/o/r/pull/3", Title: id, State: "merged", MergedAt: merged}}
	}
	f := &searchForge{mrs: map[string][]forge.MR{
		"x-1": mr("x-1", first.Add(time.Hour)),    // the first claim's merge
		"x-2": mr("x-2", released.Add(time.Hour)), // since the claim again
	}}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if got := reapIDs(out.WouldRelease); got != "x-1" || keptEvidence(out)["x-2"] == "" {
		t.Fatalf("would_release = %q, want x-1, x-2 kept: %+v", got, out)
	}
}

// No override after a search that hit its limit (it may have missed an open
// merge request), nor for a run that cannot be pinned.
func TestReapOffersNoOverrideWithoutACompleteSearchOrAPin(t *testing.T) {
	claim := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	merged := func(id string) []forge.MR {
		return []forge.MR{{URL: "https://github.com/o/r/pull/3", Title: id, State: "merged", MergedAt: claim.Add(time.Hour)}}
	}
	t.Run("incomplete", func(t *testing.T) {
		_, b, bdB := reapWorld(t, "x-1")
		claimedAt(bdB, "x-1", claim)
		f := &searchForge{mrs: map[string][]forge.MR{"x-1": merged("x-1")}, err: forge.ErrIncomplete}
		out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
		if err != nil {
			t.Fatal(err)
		}
		if ev := keptEvidence(out)["x-1"]; ev != "mr https://github.com/o/r/pull/3 (merged, found on the forge)" {
			t.Fatalf("x-1 evidence = %q", ev)
		}
	})
	t.Run("unpinnable", func(t *testing.T) {
		_, b, bdB := reapWorld(t)
		n := bdB.add("x-raw")
		n.Status, n.Assignee, n.Labels = "in_progress", "someone", []string{"run:A;$(id)"}
		n.Comments = []string{"bops:claimed run=A;$(id) actor=someone machine=box"}
		n.CommentTimes = []time.Time{claim}
		f := &searchForge{mrs: map[string][]forge.MR{"x-raw": merged("x-raw")}}
		out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f, Only: []string{"x-raw"}})
		if err != nil {
			t.Fatal(err)
		}
		if ev := keptEvidence(out)["x-raw"]; ev != "mr https://github.com/o/r/pull/3 (merged, found on the forge)" {
			t.Fatalf("x-raw evidence = %q: %+v", ev, out)
		}
	})
}

// A release --reason done writes its comment before it clears the claim, so
// one stopped part way leaves the claim with a release newer than it: that
// release is no floor, and the landing's own merge still keeps the claim.
func TestReapTakesNoFloorFromADoneRelease(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1")
	claim := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	n := bdB.beads["x-1"]
	n.Comments = []string{"bops:claimed run=A actor=tester machine=box", "bops:released run=A reason=done op=o1"}
	n.CommentTimes = []time.Time{claim, claim.Add(2 * time.Hour)}
	f := &searchForge{mrs: map[string][]forge.MR{"x-1": {{URL: "https://github.com/o/r/pull/3", Title: "x-1", State: "merged", MergedAt: claim.Add(time.Hour)}}}}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.WouldRelease) != 0 || keptEvidence(out)["x-1"] == "" {
		t.Fatalf("want x-1 kept on its landing's merge: %+v", out)
	}
}

// A claim with no ref whose run: labels include one of unknown time is not
// timed by the rest: that run may have claimed first, so the merge counts.
// And a release comment without the op bops writes sets no floor.
func TestReapTimesConservatively(t *testing.T) {
	const older, newer = "01M8A00000000000000000000Z", "01M8G1K10KYXH1EB0J8MTVJ295"
	_, b, bdB := reapWorld(t, "x-bare")
	claim := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	n := bdB.add("x-raw")
	n.Status, n.Assignee, n.Labels = "in_progress", "someone", []string{"run:" + older, "run:" + newer}
	n.Comments = []string{"bops:claimed run=" + newer + " actor=someone machine=box"}
	n.CommentTimes = []time.Time{claim.Add(3 * time.Hour)}
	bare := bdB.beads["x-bare"]
	bare.Comments = []string{"bops:claimed run=A actor=tester machine=box", "bops:released run=A reason=abandoned"}
	bare.CommentTimes = []time.Time{claim, claim.Add(2 * time.Hour)}
	mr := func(id string) []forge.MR {
		return []forge.MR{{URL: "https://github.com/o/r/pull/3", Title: id, State: "merged", MergedAt: claim.Add(time.Hour)}}
	}
	f := &searchForge{mrs: map[string][]forge.MR{"x-raw": mr("x-raw"), "x-bare": mr("x-bare")}}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.WouldRelease) != 0 || keptEvidence(out)["x-raw"] == "" || keptEvidence(out)["x-bare"] == "" {
		t.Fatalf("want both kept on the merge: %+v", out)
	}
}

// A claim --resume by a new run is a new claim, written at the resume with
// resumed=<old run>, but its work began with the resumed run's claim: it is
// timed from the earliest of the two (and down a chain of resumes), so a merge
// between the original claim and the resume keeps it. Without resumed=, or
// naming a run with no claim on the bead (text anyone can write), the same
// merge is an earlier claim's work.
func TestReapTimesAResumedClaimFromTheResumedRunsClaim(t *testing.T) {
	ids := []string{"x-resumed", "x-chain", "x-repaired", "x-unknown", "x-plain", "x-after-release"}
	kept := ids[:3]
	_, b, bdB := reapWorld(t, ids...)
	first := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	resume := first.Add(3 * time.Hour)
	set := func(id string, comments []string, times []time.Time) {
		bdB.beads[id].Comments, bdB.beads[id].CommentTimes = comments, times
	}
	set("x-resumed", []string{"bops:claimed run=Z actor=tester machine=far", "bops:claimed run=A actor=tester machine=box resumed=Z"}, []time.Time{first, resume})
	set("x-chain", []string{"bops:claimed run=Y actor=tester machine=far", "bops:claimed run=Z actor=tester machine=mid resumed=Y", "bops:claimed run=A actor=tester machine=box resumed=Z"},
		[]time.Time{first, first.Add(2 * time.Hour), resume})
	// The resume's ledger write failed and sync wrote its comment later, with
	// claimed_at= the resume's time: a release of Z between the resume and the
	// repair is not counted, as it came after the resume.
	set("x-repaired", []string{"bops:claimed run=Z actor=tester machine=far", "bops:released run=Z reason=abandoned op=o1", "bops:claimed run=A actor=tester machine=box resumed=Z claimed_at=" + resume.Format(time.RFC3339)},
		[]time.Time{first, resume.Add(time.Hour), resume.Add(2 * time.Hour)})
	set("x-unknown", []string{"bops:claimed run=A actor=tester machine=box resumed=Q"}, []time.Time{resume})
	set("x-plain", []string{"bops:claimed run=Z actor=tester machine=far", "bops:claimed run=A actor=tester machine=box"}, []time.Time{first, resume})
	// The resumed run's own release floors its claim, as runClaimedAt does.
	set("x-after-release", []string{"bops:claimed run=Z actor=tester machine=far", "bops:released run=Z reason=abandoned op=o1", "bops:claimed run=A actor=tester machine=box resumed=Z"},
		[]time.Time{first, first.Add(2 * time.Hour), resume})
	f := &searchForge{mrs: map[string][]forge.MR{}}
	for k, id := range ids {
		f.mrs[id] = []forge.MR{{URL: fmt.Sprintf("https://github.com/o/r/pull/%d", k+1), Title: id, State: "merged", MergedAt: first.Add(time.Hour)}}
	}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if got := reapIDs(out.WouldRelease); got != "x-after-release,x-plain,x-unknown" {
		t.Errorf("would_release = %q, want x-after-release,x-plain,x-unknown: %+v", got, out)
	}
	ev := keptEvidence(out)
	for k, id := range kept {
		if want := fmt.Sprintf("mr https://github.com/o/r/pull/%d (merged, found on the forge)", k+1) + override(id); ev[id] != want {
			t.Errorf("%s evidence = %q, want %q", id, ev[id], want)
		}
	}
}

// A merge request that names the bead only in its source branch (from a fork,
// or merged with its branch deleted) is not found by the forge's search of
// titles and descriptions, but by the run's listing of its newest merge
// requests, matched here: it keeps the claim.
func TestReapKeepsAClaimNamedOnlyInAnMRsBranch(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-fork", "x-gone", "x-closed", "x-idle")
	claim := time.Now().UTC().Add(-3 * time.Hour)
	claimedAt(bdB, "x-gone", claim)
	f := &searchForge{recent: []forge.MR{
		{URL: forkPR, Title: "Some work", Branch: "work/x-fork", State: "open"},
		{URL: "https://github.com/o/r/pull/3", Title: "fix the thing", Branch: "fix/x-gone", State: "merged", MergedAt: claim.Add(time.Hour)},
		{URL: "https://github.com/o/r/pull/4", Title: "an attempt", Branch: "work/x-closed", State: "closed"},
		{URL: "https://github.com/o/r/pull/5", Title: "unrelated", Branch: "main", State: "open"},
	}}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	kept := keptEvidence(out)
	if kept["x-fork"] != "mr "+forkPR+" (open, found on the forge)" {
		t.Errorf("x-fork evidence = %q", kept["x-fork"])
	}
	if kept["x-gone"] != "mr https://github.com/o/r/pull/3 (merged, found on the forge)"+override("x-gone") {
		t.Errorf("x-gone evidence = %q", kept["x-gone"])
	}
	if got := reapIDs(out.WouldRelease); got != "x-closed,x-idle" {
		t.Errorf("would_release = %q, want x-closed,x-idle", got)
	}

	// The real run keeps it too.
	out, err = intent.Reap(bg, b.env, intent.ReapOpts{Forge: f, Only: []string{"x-fork"}})
	if err != nil || !out.Negative() || keptEvidence(out)["x-fork"] == "" || len(out.Released) != 0 || bdB.wrote("x-fork") {
		t.Fatalf("real run: err = %v, %+v", err, out)
	}
}

// The forge calls a run makes: one listing, read on the first claim that
// reaches the forge and matched for every later one, plus a search per such
// claim; after each takeover one more of each. A claim other evidence keeps,
// or a run with none to search, asks nothing.
func TestReapForgeCallsPerRun(t *testing.T) {
	a, b, _ := reapWorld(t, "x-1", "x-2", "x-3", "x-branch")
	pushBranch(t, a, "work/x-branch")
	f := &searchForge{}
	if _, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f}); err != nil {
		t.Fatal(err)
	}
	if len(f.asked) != 3 || f.listed != 1 {
		t.Errorf("preview: %d searches %v, %d listings; want 3 and 1", len(f.asked), f.asked, f.listed)
	}

	f = &searchForge{}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{Forge: f, Only: []string{"x-1", "x-2"}})
	if err != nil || reapIDs(out.Released) != "x-1,x-2" {
		t.Fatalf("err = %v, %+v", err, out)
	}
	// 2 searches and 1 listing before, then 1 of each after each takeover.
	if len(f.asked) != 4 || f.listed != 3 {
		t.Errorf("real run: %d searches %v, %d listings; want 4 and 3", len(f.asked), f.asked, f.listed)
	}

	f = &searchForge{}
	if _, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f, Only: []string{"x-branch"}}); err != nil {
		t.Fatal(err)
	}
	if len(f.asked) != 0 || f.listed != 0 {
		t.Errorf("a claim a branch keeps: %d searches, %d listings", len(f.asked), f.listed)
	}
}

// A listing that fails keeps the claim, as a failed search does, and the run
// asks the forge no more.
func TestReapKeepsTheClaimWhenTheListingFails(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1", "x-2")
	f := &searchForge{recentErr: errors.New("gh: HTTP 502")}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	ev := keptEvidence(out)
	if len(out.Released) != 0 || ev["x-1"] != "forge unanswered, so kept: forge listing: gh: HTTP 502" ||
		!strings.Contains(ev["x-2"], "an earlier search failed: forge listing: gh: HTTP 502") || !slices.Contains(out.Warnings, intent.ReapForgeUnanswered) {
		t.Fatalf("%+v", out)
	}
	if len(f.asked) != 1 || f.listed != 1 || bdB.wrote("x-1") {
		t.Errorf("asked %v, listed %d", f.asked, f.listed)
	}
}

// A listing that fails beside a match the search found still stops the
// run's later forge calls, and offers no override: the claim may have more.
func TestReapStopsAskingAfterAFailedListingBesideAMatch(t *testing.T) {
	_, b, _ := reapWorld(t, "x-1", "x-2")
	f := &searchForge{recentErr: errors.New("gh: HTTP 502"), mrs: map[string][]forge.MR{
		"x-1": {{URL: "https://github.com/o/r/pull/3", Title: "x-1", State: "merged"}}}}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	ev := keptEvidence(out)
	if ev["x-1"] != "forge unanswered, so kept: forge listing: gh: HTTP 502;mr https://github.com/o/r/pull/3 (merged, found on the forge)" || !strings.Contains(ev["x-2"], "an earlier search failed") {
		t.Fatalf("%+v", out)
	}
	if len(f.asked) != 1 || f.listed != 1 {
		t.Errorf("asked %v, listed %d", f.asked, f.listed)
	}
}

// A merge request opened from a fork between the first listing and the
// takeover, named only in its branch, keeps the claim: the listing is read
// again under the bead lock.
func TestReapListsAgainAfterTheTakeover(t *testing.T) {
	_, b, bdB := reapWorld(t, "x-1")
	f := &searchForge{recentLater: []forge.MR{{URL: forkPR, Title: "work", Branch: "x-1-fix", State: "open"}}}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Failed) != 1 || out.Failed[0].Outcome != intent.OutcomeHeld || !strings.Contains(out.Failed[0].Detail, "taken over, then found work: mr "+forkPR) {
		t.Fatalf("want the claim held after the takeover: %+v", out)
	}
	if bdB.beads["x-1"].Status != "in_progress" {
		t.Errorf("ledger = %+v", bdB.beads["x-1"])
	}
}

// The listing holds other beads' merge requests too: one whose branch or
// title names a neighbouring id (x-10 for x-1, the sibling x-5.3 for x-5.2)
// is not this claim's work.
func TestReapIgnoresAnotherBeadsMRInTheListing(t *testing.T) {
	_, b, _ := reapWorld(t, "x-1", "x-5.2")
	f := &searchForge{recent: []forge.MR{
		{URL: "https://github.com/o/r/pull/7", Title: "x-10 work", Branch: "work/x-10", State: "open"},
		{URL: "https://github.com/o/r/pull/8", Title: "x-5.3: sibling", Branch: "feature-x", State: "open"},
	}}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil || reapIDs(out.WouldRelease) != "x-1,x-5.2" {
		t.Fatalf("err = %v, %+v", err, out)
	}
}

// A claim whose bops:claimed comment sync wrote late, repairing a failed
// ledger write, is timed by the claim, not the repair: the comment carries
// claimed_at=, the hold's own time, so a merge between the claim and the
// repair keeps the claim. Without the field the same merge would read as an
// earlier claim's work and the claim would be released.
func TestReapTimesALateRepairedClaimFromTheClaim(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	a := client(t, remote, "A", bd)
	claim := time.Now().UTC().Truncate(time.Second)
	a.store.Now = func() time.Time { return claim }
	broken := true
	bd.fail = func(args []string) error {
		if broken && args[0] == "comments" && len(args) > 1 && args[1] == "add" {
			return errors.New("bd comments add: boom")
		}
		return nil
	}
	if out, err := intent.Claim(bg, a.env, "x-1", false); err != nil || !out.LedgerPending {
		t.Fatalf("claim: %+v, %v", out, err)
	}
	broken = false
	a.store.Now = func() time.Time { return claim.Add(2 * time.Hour) } // no new stamp from the repair
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	e, _ := a.store.Entry("x-1")
	want := fmt.Sprintf("bops:claimed run=A actor=tester machine=%s claim=%s claimed_at=%s", a.store.Run().Machine, e.Claim, claim.Format(time.RFC3339))
	if len(n.Comments) != 1 || n.Comments[0] != want {
		t.Fatalf("repair comment = %q, want %q", n.Comments, want)
	}
	// The hold's ops still scope to the repaired comment: a repeated note
	// replays.
	text := "work\n\nNEXT: more"
	for i, replay := range []bool{false, true} {
		if out, err := intent.Note(bg, a.env, "x-1", text); err != nil || out.Replayed != replay {
			t.Fatalf("note %d: %+v, %v", i, out, err)
		}
	}
	n.CommentTimes = []time.Time{claim.Add(2 * time.Hour)} // the repair's time; the notes' are unknown

	b := client(t, remote, "B", bd)
	later(b, 5*time.Hour)
	f := &searchForge{mrs: map[string][]forge.MR{"x-1": {{URL: "https://github.com/o/r/pull/3", Title: "x-1", State: "merged", MergedAt: claim.Add(time.Hour)}}}}
	out, err := intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.WouldRelease) != 0 || keptEvidence(out)["x-1"] != "mr https://github.com/o/r/pull/3 (merged, found on the forge)"+override("x-1") {
		t.Fatalf("a merge between the claim and its repair should keep it: %+v", out)
	}

	// The same comment with no claimed_at is timed by the repair.
	n.Comments[0] = strings.TrimSuffix(n.Comments[0], " claimed_at="+claim.Format(time.RFC3339))
	f.asked = nil
	if out, err = intent.Reap(bg, b.env, intent.ReapOpts{DryRun: true, Forge: f}); err != nil || reapIDs(out.WouldRelease) != "x-1" {
		t.Fatalf("without claimed_at: %+v, %v", out, err)
	}
}
