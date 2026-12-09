package intent

import (
	"context"
	"fmt"
	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// A resume chain that loops (resumed= is ledger text anyone can write) ends:
// each run is timed once per cutoff, and the earliest claim among them wins.
func TestResumedClaimedAtEndsALoop(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	comments := []bdComment{
		{Text: "bops:claimed run=R0 actor=a machine=box resumed=R1", CreatedAt: at},
		{Text: "bops:claimed run=R1 actor=a machine=far resumed=R0", CreatedAt: at.Add(time.Hour)},
		{Text: "bops:claimed run=R1 actor=a machine=far resumed=R1", CreatedAt: at.Add(2 * time.Hour)},
	}
	if got := resumedClaimedAt(comments, "R1"); !got.Equal(at) {
		t.Errorf("resumedClaimedAt = %v, want %v", got, at)
	}
	if got, resumed := runClaimedAt(comments, "R1"); !got.Equal(at.Add(time.Hour)) || len(resumed) != 1 || resumed[0].run != "R0" {
		t.Errorf("runClaimedAt = %v, %+v, want its own claim only and R0 (never itself)", got, resumed)
	}
	// A resumed run with no claim of its own on the bead adds nothing: the
	// claim is timed as if it named none, not as unknown.
	ghost := []bdComment{{Text: "bops:claimed run=R1 actor=a machine=far resumed=R9", CreatedAt: at}}
	if got := resumedClaimedAt(ghost, "R1"); !got.Equal(at) {
		t.Errorf("resumedClaimedAt with an unknown resumed run = %v, want %v", got, at)
	}
	// A forged chain reaches back no further than its own comments: a
	// claimed comment of the named run counts only if written before the
	// comment naming it, and by its created_at, not its claimed_at=.
	forged := []bdComment{
		{Text: "bops:claimed run=R1 actor=a machine=far", CreatedAt: at},
		{Text: "bops:claimed run=zz actor=a machine=far claimed_at=1970-01-02T00:00:00Z", CreatedAt: at.Add(time.Hour)},
		{Text: "bops:claimed run=R1 actor=a machine=far resumed=zz", CreatedAt: at.Add(2 * time.Hour)},
		{Text: "bops:claimed run=R1 actor=a machine=far resumed=yy", CreatedAt: at.Add(3 * time.Hour)},
		{Text: "bops:claimed run=yy actor=a machine=far", CreatedAt: at.Add(4 * time.Hour)},
	}
	if got := resumedClaimedAt(forged, "R1"); !got.Equal(at) {
		t.Errorf("resumedClaimedAt with a forged chain = %v, want %v", got, at)
	}
	// A release of the resumed run written after the resume does not hide
	// the claim it had then.
	late := []bdComment{
		{Text: "bops:claimed run=R0 actor=a machine=box", CreatedAt: at},
		{Text: "bops:claimed run=R1 actor=a machine=far resumed=R0", CreatedAt: at.Add(3 * time.Hour)},
		{Text: "bops:released run=R0 reason=abandoned op=o1", CreatedAt: at.Add(4 * time.Hour)},
	}
	if got := resumedClaimedAt(late, "R1"); !got.Equal(at) {
		t.Errorf("resumedClaimedAt after a later release of the resumed run = %v, want %v", got, at)
	}
}

// A resumed run's releases count only before the claim time of the comment
// naming it (commentClaimTime, floored), not that comment's created_at: sync
// may write it late, repairing a resume whose ledger write failed, and a
// release of the resumed run between the resume and the repair does not hide
// the claim it had when it was resumed.
func TestResumedClaimedAtCutsOffAtTheResumesClaimTime(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	resume := at.Add(3 * time.Hour)
	repaired := []bdComment{
		{Text: "bops:claimed run=R0 actor=a machine=box", CreatedAt: at},
		{Text: "bops:released run=R0 reason=abandoned op=o1", CreatedAt: resume.Add(time.Hour)},
		{Text: "bops:claimed run=R1 actor=a machine=far resumed=R0 claimed_at=" + resume.Format(time.RFC3339), CreatedAt: resume.Add(2 * time.Hour)},
	}
	if got := resumedClaimedAt(repaired, "R1"); !got.Equal(at) {
		t.Errorf("resumedClaimedAt after a late repair = %v, want %v", got, at)
	}
}

// Two windows (bops-lik6): a resumed run's claimed comments count up to the
// created_at of the comment naming it, as before bops-34eh, and its releases
// only before that comment's claim time. At depth 2, a claimed comment that
// sync repaired late, written between the naming comment's claim time (x) and
// its created_at (y), is still kept.
func TestResumedClaimedAtCountsClaimsToTheNamingCommentsCreatedAt(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	h := func(n int) time.Time { return at.Add(time.Duration(n) * time.Hour) }
	comments := []bdComment{
		// R0's claim, repaired late at h(5) with its real time h(1).
		{Text: "bops:claimed run=R0 actor=a machine=box claimed_at=" + h(1).Format(time.RFC3339), CreatedAt: h(5)},
		// R1 resumed R0 at x=h(4), and sync wrote that comment at y=h(6).
		{Text: "bops:claimed run=R1 actor=a machine=box resumed=R0 claimed_at=" + h(4).Format(time.RFC3339), CreatedAt: h(6)},
		{Text: "bops:claimed run=R2 actor=a machine=far resumed=R1", CreatedAt: h(8)},
	}
	// R0's comment is timed by its created_at in a walk, h(5): earlier than
	// R1's own time h(6), so the claim is kept from h(5), not h(6).
	if got := resumedClaimedAt(comments, "R2"); !got.Equal(h(5)) {
		t.Errorf("resumedClaimedAt = %v, want the repaired claim %v (written after the claim time h(4), by the created_at h(6))", got, h(5))
	}
	// A release of R0 written between the claim time and the created_at does
	// not count: it may have come after the resume.
	released := []bdComment{
		{Text: "bops:claimed run=R0 actor=a machine=box", CreatedAt: h(1)},
		{Text: "bops:released run=R0 reason=abandoned op=o1", CreatedAt: h(5)},
		{Text: "bops:claimed run=R1 actor=a machine=box resumed=R0 claimed_at=" + h(4).Format(time.RFC3339), CreatedAt: h(6)},
	}
	if got := resumedClaimedAt(released, "R1"); !got.Equal(h(1)) {
		t.Errorf("resumedClaimedAt with a release between the claim time and created_at = %v, want %v", got, h(1))
	}
}

// A resume moves a hold to another machine, whose clock may run behind the old
// one's (bops-hqxc). The resumed run's claimed comments count up to claimSkew
// after the comment naming it, so a resuming clock 5 minutes behind does not
// hide the claim the old run had: R0's own comment, naming R00, is stamped
// after R1's resume, yet R00's claim is still reached. Past claimSkew it is
// not, so a forged chain reaches 10 minutes further and no more. The release
// window takes no slack.
func TestResumedClaimedAtAllowsClockSkewOnTheClaimWindow(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	h := func(n int) time.Time { return at.Add(time.Duration(n) * time.Hour) }
	chain := func(behind time.Duration) []bdComment {
		return []bdComment{
			{Text: "bops:claimed run=R00 actor=a machine=box", CreatedAt: h(1)},
			{Text: "bops:claimed run=R0 actor=a machine=box resumed=R00", CreatedAt: h(4)},
			// R1 resumed R0 right after, on a machine whose clock is behind.
			{Text: "bops:claimed run=R1 actor=a machine=far resumed=R0", CreatedAt: h(4).Add(-behind)},
		}
	}
	if got := resumedClaimedAt(chain(5*time.Minute), "R1"); !got.Equal(h(1)) {
		t.Errorf("resumedClaimedAt with a resuming clock 5 minutes behind = %v, want %v", got, h(1))
	}
	if got := resumedClaimedAt(chain(claimSkew), "R1"); !got.Equal(h(1)) {
		t.Errorf("resumedClaimedAt with a resuming clock claimSkew behind = %v, want %v", got, h(1))
	}
	own := h(4).Add(-claimSkew - time.Minute)
	if got := resumedClaimedAt(chain(claimSkew+time.Minute), "R1"); !got.Equal(own) {
		t.Errorf("resumedClaimedAt with a resuming clock past claimSkew behind = %v, want its own %v", got, own)
	}
	// A release of the resumed run written within the slack after the resume
	// is not counted, as before: releases take no slack.
	released := []bdComment{
		{Text: "bops:claimed run=R0 actor=a machine=box", CreatedAt: h(1)},
		{Text: "bops:claimed run=R1 actor=a machine=far resumed=R0", CreatedAt: h(4)},
		{Text: "bops:released run=R0 reason=abandoned op=o1", CreatedAt: h(4).Add(5 * time.Minute)},
	}
	if got := resumedClaimedAt(released, "R1"); !got.Equal(h(1)) {
		t.Errorf("resumedClaimedAt with a release within the slack = %v, want %v", got, h(1))
	}
}

// The slack ends exactly claimSkew after the naming comment (bops-hqxc): a
// claimed comment of the resumed run written then counts, one a second later
// does not.
func TestResumedClaimedAtSlackBoundary(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	h := func(n int) time.Time { return at.Add(time.Duration(n) * time.Hour) }
	chain := func(after time.Duration) []bdComment {
		return []bdComment{
			{Text: "bops:claimed run=R00 actor=a machine=box", CreatedAt: h(1)},
			{Text: "bops:claimed run=R0 actor=a machine=box resumed=R00", CreatedAt: h(4).Add(after)},
			{Text: "bops:claimed run=R1 actor=a machine=far resumed=R0", CreatedAt: h(4)},
		}
	}
	if got := resumedClaimedAt(chain(claimSkew), "R1"); !got.Equal(h(1)) {
		t.Errorf("a claim exactly claimSkew after the resume: resumedClaimedAt = %v, want %v (kept)", got, h(1))
	}
	if got := resumedClaimedAt(chain(claimSkew+time.Second), "R1"); !got.Equal(h(4)) {
		t.Errorf("a claim a second past claimSkew: resumedClaimedAt = %v, want its own %v (not kept)", got, h(4))
	}
}

// A two-hop chain: R0's claim naming R00 is written within the slack, so R00
// is timed again from that later reference, whose release window is wider and
// counts a release of R00 the strict reference does not. That later
// reference's time must not replace the strict one (bops-hqxc).
func TestResumedClaimedAtSlackReferenceDoesNotReleaseAKeptClaim(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	h := func(n int) time.Time { return at.Add(time.Duration(n) * time.Hour) }
	comments := []bdComment{
		{Text: "bops:claimed run=R00 actor=a machine=box", CreatedAt: h(0)},
		// R0 resumed R00 at h(3), inside the strict window of R1's resume.
		{Text: "bops:claimed run=R0 actor=a machine=box resumed=R00", CreatedAt: h(3)},
		// R00 released after that resume, before the slack's second reference.
		{Text: "bops:released run=R00 reason=abandoned op=o1", CreatedAt: h(4).Add(2 * time.Minute)},
		// R0 names R00 again, within the slack after R1's resume.
		{Text: "bops:claimed run=R0 actor=a machine=box resumed=R00", CreatedAt: h(4).Add(5 * time.Minute)},
		{Text: "bops:claimed run=R1 actor=a machine=far resumed=R0", CreatedAt: h(4)},
	}
	if got := resumedClaimedAt(comments, "R1"); !got.Equal(h(0)) {
		t.Errorf("resumedClaimedAt = %v, want R00's claim %v: a slack reference must not release it", got, h(0))
	}
}

// The slack only adds claims: a resumed run with no claim in the strict window
// is timed by its last release there, and a claim found only in the slack
// (later than that release) never replaces it (bops-hqxc).
func TestResumedClaimedAtSlackNeverMovesTheTimeLater(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	h := func(n int) time.Time { return at.Add(time.Duration(n) * time.Hour) }
	comments := []bdComment{
		{Text: "bops:claimed run=R0 actor=a machine=box", CreatedAt: h(1)},
		{Text: "bops:released run=R0 reason=abandoned op=o1", CreatedAt: h(2)},
		{Text: "bops:claimed run=R1 actor=a machine=far resumed=R0", CreatedAt: h(4)},
		// R0 claimed again within the slack after the resume.
		{Text: "bops:claimed run=R0 actor=a machine=box", CreatedAt: h(4).Add(5 * time.Minute)},
	}
	if got := resumedClaimedAt(comments, "R1"); !got.Equal(h(2)) {
		t.Errorf("resumedClaimedAt = %v, want the strict window's release time %v", got, h(2))
	}
}

// Two references to one run with the same claim time but different
// created_at are two cutoffs (bops-lik6): the wider claim window can find a
// claim the narrower one misses, so each is walked, and each spends a place
// in the walk's budget. Dropping created_at from the walk's key would merge
// them into one and fit both in a budget of one.
func TestResumedClaimedAtKeysCutoffsByTheirCreatedAt(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	h := func(n int) time.Time { return at.Add(time.Duration(n) * time.Hour) }
	stamp := h(4).Format(time.RFC3339)
	comments := []bdComment{
		{Text: "bops:claimed run=R0 actor=a machine=box", CreatedAt: h(1)},
		{Text: "bops:claimed run=R2 actor=a machine=far resumed=R0 claimed_at=" + stamp, CreatedAt: h(8)},
		{Text: "bops:claimed run=R2 actor=a machine=far resumed=R0 claimed_at=" + stamp, CreatedAt: h(9)},
	}
	if got := resumedClaimedAtWithin(comments, "R2", 1); !got.IsZero() {
		t.Errorf("resumedClaimedAtWithin with a budget of 1 = %v, want zero: two cutoffs differing only by created_at are two walks", got)
	}
	if got := resumedClaimedAtWithin(comments, "R2", 2); !got.Equal(h(1)) {
		t.Errorf("resumedClaimedAtWithin with a budget of 2 = %v, want R0's claim %v", got, h(1))
	}
}

// A run named twice, whose first reference gives no time (its window holds
// none of its comments), is still timed from a later, wider one.
func TestResumedClaimedAtRetriesARunNamedTwice(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	h := func(n int) time.Time { return at.Add(time.Duration(n) * time.Hour) }
	comments := []bdComment{
		{Text: "bops:claimed run=R0 actor=a machine=box", CreatedAt: h(3)},
		// RA's claim names R0 with a claimed_at before R0's claim: no time.
		{Text: "bops:claimed run=RA actor=a machine=box resumed=R0 claimed_at=" + h(2).Format(time.RFC3339), CreatedAt: h(8)},
		// RB's names it with a window that holds R0's claim.
		{Text: "bops:claimed run=RB actor=a machine=box resumed=R0", CreatedAt: h(7)},
		{Text: "bops:claimed run=R1 actor=a machine=far resumed=RA", CreatedAt: h(9)},
		{Text: "bops:claimed run=R1 actor=a machine=far resumed=RB", CreatedAt: h(10)},
	}
	if got := resumedClaimedAt(comments, "R1"); !got.Equal(h(3)) {
		t.Errorf("resumedClaimedAt = %v, want R0's claim %v", got, h(3))
	}
}

// bd stores created_at to the second, so a claim of the resumed run written
// in the same second as the comment naming it counts, as may the runs it
// names in turn. A release in that second does not: it may have come after.
func TestResumedClaimedAtCountsAClaimInTheSameSecond(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	resume := at.Add(3 * time.Hour)
	comments := []bdComment{
		{Text: "bops:claimed run=RZ actor=a machine=box", CreatedAt: at},
		{Text: "bops:claimed run=R0 actor=a machine=box resumed=RZ", CreatedAt: resume},
		{Text: "bops:claimed run=R1 actor=a machine=far resumed=R0", CreatedAt: resume},
	}
	if got := resumedClaimedAt(comments, "R1"); !got.Equal(at) {
		t.Errorf("resumedClaimedAt with a claim in the resume's second = %v, want %v", got, at)
	}
	released := []bdComment{
		{Text: "bops:claimed run=R0 actor=a machine=box", CreatedAt: at},
		{Text: "bops:released run=R0 reason=abandoned op=o1", CreatedAt: resume},
		{Text: "bops:claimed run=R1 actor=a machine=far resumed=R0", CreatedAt: resume},
	}
	if got := resumedClaimedAt(released, "R1"); !got.Equal(at) {
		t.Errorf("resumedClaimedAt with a release in the resume's second = %v, want %v", got, at)
	}
	// A claimed_at= with a fraction of a second (bops writes none) is cut to
	// its second, so the release in that second still does not count.
	fraction := []bdComment{
		{Text: "bops:claimed run=R0 actor=a machine=box", CreatedAt: at},
		{Text: "bops:released run=R0 reason=abandoned op=o1", CreatedAt: resume},
		{Text: "bops:claimed run=R1 actor=a machine=far resumed=R0 claimed_at=" + resume.Add(time.Second/2).Format(time.RFC3339Nano), CreatedAt: resume.Add(time.Hour)},
	}
	if got := resumedClaimedAt(fraction, "R1"); !got.Equal(at) {
		t.Errorf("resumedClaimedAt with a fractional claimed_at = %v, want %v", got, at)
	}
	// A created_at with a fraction (bd writes none) is read to its second
	// too: a claim at S.3 under a cutoff at S.7 counts.
	sub := []bdComment{
		{Text: "bops:claimed run=RZ actor=a machine=box", CreatedAt: at},
		{Text: "bops:claimed run=R0 actor=a machine=box resumed=RZ", CreatedAt: resume.Add(300 * time.Millisecond)},
		{Text: "bops:claimed run=R1 actor=a machine=far resumed=R0", CreatedAt: resume.Add(700 * time.Millisecond)},
	}
	if got := resumedClaimedAt(sub, "R1"); !got.Equal(at) {
		t.Errorf("resumedClaimedAt with a fractional created_at = %v, want %v", got, at)
	}
}

// A cutoff in the first second of year 1 is still a cutoff, not none: cut
// to its second it is the zero time, which runClaim must not read as no
// cutoff at all.
func TestResumedClaimedAtKeepsAYearOneCutoff(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	h := func(n int) time.Time { return at.Add(time.Duration(n) * time.Hour) }
	comments := []bdComment{
		{Text: "bops:claimed run=X actor=a machine=box resumed=Y claimed_at=0001-01-01T00:00:00.5Z", CreatedAt: h(4)},
		{Text: "bops:claimed run=Y actor=a machine=box claimed_at=" + h(1).Format(time.RFC3339), CreatedAt: h(5)},
		{Text: "bops:claimed run=A actor=a machine=far resumed=X", CreatedAt: h(6)},
	}
	if got := resumedClaimedAt(comments, "A"); !got.Equal(h(4)) {
		t.Errorf("resumedClaimedAt = %v, want X's claim %v (Y's comment is after the cutoff)", got, h(4))
	}
}

// A cutoff that floors to exactly the zero time is still a cutoff: a run id
// not shaped as bops writes them, with no counted release, has a zero floor,
// so a claimed_at= before year 1 on its claimed comment is moved up to the
// zero time itself, and the run it names is timed by none of its comments
// written after that.
func TestResumedClaimedAtKeepsAZeroCutoff(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	h := func(n int) time.Time { return at.Add(time.Duration(n) * time.Hour) }
	for _, stamp := range []string{"0000-06-01T00:00:00Z", "0001-01-01T00:00:00+01:00"} {
		comments := []bdComment{
			{Text: "bops:claimed run=X actor=a machine=box resumed=Y claimed_at=" + stamp, CreatedAt: h(4)},
			{Text: "bops:claimed run=Y actor=a machine=box claimed_at=" + h(1).Format(time.RFC3339), CreatedAt: h(5)},
			{Text: "bops:claimed run=A actor=a machine=far resumed=X", CreatedAt: h(6)},
		}
		if got := resumedClaimedAt(comments, "A"); !got.Equal(h(4)) {
			t.Errorf("claimed_at=%s: resumedClaimedAt = %v, want X's claim %v (Y's comment is after the cutoff)", stamp, got, h(4))
		}
	}
}

// The resume's cutoff is its claim time floored as runClaimedAt floors it:
// a claimed_at= before the naming run's own last release is moved up to
// that release.
func TestResumedClaimedAtFloorsTheResumesClaimTime(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	h := func(n int) time.Time { return at.Add(time.Duration(n) * time.Hour) }
	comments := []bdComment{
		{Text: "bops:claimed run=R0 actor=a machine=box", CreatedAt: h(2)},
		{Text: "bops:released run=R1 reason=abandoned op=o1", CreatedAt: h(5)},
		{Text: "bops:claimed run=R1 actor=a machine=far resumed=R0 claimed_at=" + h(1).Format(time.RFC3339), CreatedAt: h(6)},
	}
	if got := resumedClaimedAt(comments, "R1"); !got.Equal(h(2)) {
		t.Errorf("resumedClaimedAt = %v, want R0's claim %v (cutoff floored to R1's release)", got, h(2))
	}
}

// Two cutoffs that differ by a whole wrap of UnixNano (2^64 ns, about 585
// years) are still two cutoffs: a forged claimed_at= that far back does not
// hide a real reference to the same run.
func TestResumedClaimedAtKeysCutoffsByTheirTime(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	h := func(n int) time.Time { return at.Add(time.Duration(n) * time.Hour) }
	wrapped := h(3).Add(-time.Duration(1 << 62)).Add(-time.Duration(1 << 62)).Add(-time.Duration(1 << 62)).Add(-time.Duration(1 << 62))
	comments := []bdComment{
		{Text: "bops:claimed run=Y actor=a machine=box", CreatedAt: h(1)},
		{Text: "bops:claimed run=Z actor=a machine=box resumed=Y", CreatedAt: h(3)},
		{Text: "bops:claimed run=X actor=a machine=box resumed=Y claimed_at=" + wrapped.Format(time.RFC3339Nano), CreatedAt: h(4)},
		{Text: "bops:claimed run=A actor=a machine=far resumed=X", CreatedAt: h(5)},
		{Text: "bops:claimed run=A actor=a machine=far resumed=Z", CreatedAt: h(6)},
	}
	if got := resumedClaimedAt(comments, "A"); !got.Equal(h(1)) {
		t.Errorf("resumedClaimedAt = %v, want Y's claim %v", got, h(1))
	}
}

// The walk is bounded: past its budget of runs timed it stops and the time
// is unknown (zero), which keeps the claim.
func TestResumedClaimedAtStopsPastItsBudget(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	comments := []bdComment{
		{Text: "bops:claimed run=R0 actor=a machine=box", CreatedAt: at},
		{Text: "bops:claimed run=R1 actor=a machine=box resumed=R0", CreatedAt: at.Add(time.Hour)},
		{Text: "bops:claimed run=R2 actor=a machine=far resumed=R1", CreatedAt: at.Add(2 * time.Hour)},
	}
	if got := resumedClaimedAtWithin(comments, "R2", 2); !got.Equal(at) {
		t.Errorf("within budget: %v, want %v", got, at)
	}
	if got := resumedClaimedAtWithin(comments, "R2", 1); !got.IsZero() {
		t.Errorf("past the budget: %v, want zero", got)
	}
}

// A bead with a long run of resume comments does not stall the walk: a chain
// longer than resumeWalkBudget keeps the claim (zero), one within it is timed.
func TestResumedClaimedAtIsBoundedByAConstantBudget(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	chain := func(n int) []bdComment {
		comments := []bdComment{{Text: "bops:claimed run=R0 actor=a machine=box", CreatedAt: at}}
		for i := 1; i <= n; i++ {
			comments = append(comments, bdComment{
				Text:      fmt.Sprintf("bops:claimed run=R%d actor=a machine=box resumed=R%d", i, i-1),
				CreatedAt: at.Add(time.Duration(i) * time.Hour),
			})
		}
		return comments
	}
	if got := resumedClaimedAt(chain(resumeWalkBudget), fmt.Sprintf("R%d", resumeWalkBudget)); !got.Equal(at) {
		t.Errorf("chain at the budget: %v, want %v", got, at)
	}
	long := resumeWalkBudget + 1
	for _, n := range []int{long, 2 * long, 10 * long} {
		if got := resumedClaimedAt(chain(n), fmt.Sprintf("R%d", n)); !got.IsZero() {
			t.Errorf("chain of %d past the budget: %v, want zero", n, got)
		}
	}
}

// A ledger-source claim walks once per run: label, so the labels are bounded
// by the same budget: past it the time is unknown (zero), which keeps the claim.
func TestClaimedAtBoundsTheRunLabels(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var comments []bdComment
	var labels []string
	for i := 0; i <= resumeWalkBudget; i++ {
		run := fmt.Sprintf("L%d", i)
		labels = append(labels, "run:"+run)
		comments = append(comments, bdComment{Text: "bops:claimed run=" + run + " actor=a machine=box", CreatedAt: at})
	}
	claim := func(n int) time.Time {
		c := StaleClaim{ID: "x-1", Run: "L0", Source: "ledger", comments: comments, issue: &ledger.Issue{ID: "x-1", Labels: labels[:n]}}
		return (&Env{}).claimedAt(context.Background(), c)()
	}
	if got := claim(resumeWalkBudget); !got.Equal(at) {
		t.Errorf("labels at the budget: %v, want %v", got, at)
	}
	if got := claim(resumeWalkBudget + 1); !got.IsZero() {
		t.Errorf("labels past the budget: %v, want zero", got)
	}
}

// Every reader of bops:claimed comments reads one carrying claim=<id> as it
// reads one without: its run, machine and time.
func TestClaimedCommentReadersParseTheClaimID(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	comments := []bdComment{
		{Text: "bops:claimed run=R1 actor=a machine=box claim=0123456789ab", CreatedAt: at},
		{Text: "bops:claimed run=R1 actor=a machine=far claim=ba9876543210 takeover=R0", CreatedAt: at.Add(time.Hour)},
	}
	if m, when, _ := claimedBy(comments, "R1"); m != "far" || !when.Equal(at.Add(time.Hour)) {
		t.Errorf("claimedBy = %q, %v", m, when)
	}
	if !anyClaimedHere(comments, []string{"R1"}, "box") || !anyClaimedHere(comments, []string{"R1"}, "far") || anyClaimedHere(comments, []string{"R1"}, "elsewhere") {
		t.Error("claimed here misread a comment with a claim id")
	}
	if got := resumedClaimedAt(comments, "R1"); !got.Equal(at) {
		t.Errorf("runClaimedAt = %v", got)
	}
	if id := claimID(comments[1].Text); id != "ba9876543210" {
		t.Errorf("claimID = %q", id)
	}
	if id := claimID("bops:note run=R1 op=x\nclaim=0123456789ab"); id != "" {
		t.Errorf("claimID of a note = %q", id)
	}
	if id := claimID("bops:claimed run=R1 actor=a claim=ffffffffffff b machine=box claim=0123456789ab"); id != "0123456789ab" {
		t.Errorf("claimID took the actor's text: %q", id)
	}
	if id := claimID("bops:claimed run=R1 actor=a machine=box\nclaim=0123456789ab"); id != "" {
		t.Errorf("claimID read past the first line: %q", id)
	}
}

// Only the newest bops:claimed comment counts, and a hold or comment with
// no id never matches.
func TestClaimMatchesTheNewestClaimedComment(t *testing.T) {
	own := "bops:claimed run=A actor=a machine=box claim=aaaaaaaaaaaa"
	for _, tc := range []struct {
		texts []string
		nonce string
		want  bool
	}{
		{[]string{own}, "aaaaaaaaaaaa", true},
		{[]string{own, "bops:note run=A op=x\nwork"}, "aaaaaaaaaaaa", true},
		{[]string{own, "bops:claimed run=A actor=a machine=two claim=bbbbbbbbbbbb"}, "aaaaaaaaaaaa", false},
		{[]string{own, "bops:claimed run=A actor=a machine=two"}, "aaaaaaaaaaaa", false},
		{[]string{"bops:claimed run=A actor=a machine=box"}, "", false},
		{[]string{own}, "", false},
		{nil, "aaaaaaaaaaaa", false},
	} {
		if got := claimMatches(tc.texts, tc.nonce); got != tc.want {
			t.Errorf("claimMatches(%q, %q) = %v", tc.texts, tc.nonce, got)
		}
	}
}

// A claimed comment sync wrote late ends with claimed_at=, after the fields
// the claim's own comment writes, so every reader of those fields reads them
// as before: run, machine, claim id and the first word of each field.
func TestClaimedCommentReadersParseAClaimedAtField(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	text := "bops:claimed run=R1 actor=a machine=box claim=0123456789ab resumed=R0 claimed_at=2026-11-30T21:00:00Z"
	comments := []bdComment{{Text: text, CreatedAt: at}}
	if id := claimID(text); id != "0123456789ab" {
		t.Errorf("claimID = %q", id)
	}
	if m, when, _ := claimedBy(comments, "R1"); m != "box" || !when.Equal(at.Add(-3*time.Hour)) {
		t.Errorf("claimedBy = %q, %v; want the claimed_at", m, when)
	}
	if !anyClaimedHere(comments, []string{"R1"}, "box") {
		t.Error("claimed here misread a comment with claimed_at")
	}
	if !claimMatches([]string{text}, "0123456789ab") {
		t.Error("claimMatches misread a comment with claimed_at")
	}
	if k, f := eventFields(text); k != evClaimed || f["run"] != "R1" || f["machine"] != "box" || f["claim"] != "0123456789ab" || f["resumed"] != "R0" {
		t.Errorf("eventFields = %q, %v", k, f)
	}
	if got := resumedClaimedAt(comments, "R1"); !got.Equal(at.Add(-3 * time.Hour)) {
		t.Errorf("runClaimedAt = %v, want the claimed_at", got)
	}
}

// claimed_at is ledger text anyone can write, so it can only move a claim
// earlier than the comment recording it: one later than the comment's
// created_at (so one in the future of a comment written now), unreadable or
// not the line's last field (actor= is free text) is ignored for
// created_at, and none moves the claim before the run's last release or the
// run's own start.
func TestRunClaimedAtTrustsClaimedAtOnlyBeforeItsComment(t *testing.T) {
	made := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	future := time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339)
	for _, tc := range []struct {
		name, fields string
		want         time.Time
	}{
		{"earlier", " claimed_at=2026-12-01T10:00:00Z", made.Add(-2 * time.Hour)},
		{"offset", " claimed_at=2026-12-01T11:00:00+01:00", made.Add(-2 * time.Hour)},
		{"same", " claimed_at=2026-12-01T12:00:00Z", made},
		{"later", " claimed_at=2026-12-01T13:00:00Z", made},
		{"in the future of a comment written now", " claimed_at=" + future, made},
		{"not the last field", " claimed_at=2026-12-01T10:00:00Z extra=1", made},
		{"unreadable", " claimed_at=yesterday", made},
		{"empty", " claimed_at=", made},
		{"last counts", " claimed_at=2026-12-01T13:00:00Z claimed_at=2026-12-01T11:00:00Z", made.Add(-time.Hour)},
		{"actor text first", " claimed_at=2026-11-01T00:00:00Z machine=box claimed_at=2026-12-01T13:00:00Z", made},
		{"next line", "\nclaimed_at=2026-12-01T10:00:00Z", made},
	} {
		c := bdComment{Text: "bops:claimed run=R1 actor=a machine=box" + tc.fields, CreatedAt: made}
		if got := resumedClaimedAt([]bdComment{c}, "R1"); !got.Equal(tc.want) {
			t.Errorf("%s: runClaimedAt = %v, want %v", tc.name, got, tc.want)
		}
	}
	// A comment written after the run's last release counts, but its
	// claimed_at no earlier than that release; one written before it does
	// not count.
	released := bdComment{Text: "bops:released run=R1 op=o1 reason=stale", CreatedAt: made.Add(-time.Hour)}
	old := bdComment{Text: "bops:claimed run=R1 actor=a machine=box", CreatedAt: made.Add(-4 * time.Hour)}
	late := bdComment{Text: "bops:claimed run=R1 actor=a machine=box claimed_at=2026-12-01T10:00:00Z", CreatedAt: made}
	if got := resumedClaimedAt([]bdComment{old, released, late}, "R1"); !got.Equal(made.Add(-time.Hour)) {
		t.Errorf("after a release: runClaimedAt = %v, want the release", got)
	}
	// Nor before the run began, less claimSkew: a run id carries its start.
	run := runstate.NewID()
	born, _ := runstate.IDTime(run)
	c := bdComment{Text: "bops:claimed run=" + run + " actor=a machine=box claimed_at=2000-01-01T00:00:01Z", CreatedAt: born.Add(time.Hour)}
	if got := resumedClaimedAt([]bdComment{c}, run); !got.Equal(born.Add(-claimSkew)) {
		t.Errorf("before the run: runClaimedAt = %v, want %v", got, born.Add(-claimSkew))
	}
	c.Text = "bops:claimed run=" + run + " actor=a machine=box claimed_at=" + born.Add(-time.Minute).UTC().Format(time.RFC3339)
	if got := resumedClaimedAt([]bdComment{c}, run); !got.Equal(born.Add(-time.Minute).Truncate(time.Second)) {
		t.Errorf("within claimSkew of the run's start: runClaimedAt = %v", got)
	}
	// A comment itself written before the floor (a clock behind the run's)
	// is timed by its created_at, not moved past it.
	early := bdComment{Text: "bops:claimed run=" + run + " actor=a machine=box claimed_at=2000-01-01T00:00:01Z", CreatedAt: born.Add(-claimSkew - time.Minute)}
	if got := resumedClaimedAt([]bdComment{early}, run); !got.Equal(early.CreatedAt) {
		t.Errorf("a comment before the floor: runClaimedAt = %v, want its created_at", got)
	}
	// status's age takes the same run-start floor.
	if _, when, _ := claimedBy([]bdComment{c}, run); !when.Equal(born.Add(-time.Minute).Truncate(time.Second)) {
		t.Errorf("claimedBy within claimSkew = %v", when)
	}
	c.Text = "bops:claimed run=" + run + " actor=a machine=box claimed_at=1970-01-02T00:00:00Z"
	if _, when, _ := claimedBy([]bdComment{c}, run); !when.Equal(born.Add(-claimSkew)) {
		t.Errorf("claimedBy before the run = %v, want %v", when, born.Add(-claimSkew))
	}
}

// claimedBy picks the newest comment by created_at, then reports its claim
// time: a newest comment whose claimed_at is earlier than an older one's
// created_at is still the one taken.
func TestClaimedByPicksTheNewestCommentByCreatedAt(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	comments := []bdComment{
		{Text: "bops:claimed run=R1 actor=a machine=far claimed_at=2026-12-01T08:00:00Z", CreatedAt: at.Add(time.Hour)},
		{Text: "bops:claimed run=R1 actor=a machine=box", CreatedAt: at},
	}
	if m, when, _ := claimedBy(comments, "R1"); m != "far" || !when.Equal(at.Add(-2*time.Hour)) {
		t.Errorf("claimedBy = %q, %v; want far at its claimed_at", m, when)
	}
}

// The claimed_at a repair writes is the earlier of the hold's stamp and the
// claim ref's at (while that is not in the future), else whichever is known,
// else none.
func TestClaimedAtExtraTakesTheEarlierOfStampAndRef(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	stamped := runstate.Entry{Phase: runstate.PhaseHeld, SHA: "aaa", ClaimedSHA: "aaa", ClaimedAt: "2026-12-01T09:00:00Z"}
	late := runstate.Entry{Phase: runstate.PhaseHeld, SHA: "aaa", ClaimedSHA: "aaa", ClaimedAt: "2026-12-01T11:30:00Z"}
	stale := runstate.Entry{Phase: runstate.PhaseHeld, SHA: "bbb", ClaimedSHA: "aaa", ClaimedAt: "2026-12-01T09:00:00Z"}
	ref := &lock.Ref{SHA: "aaa", Message: lock.Message{At: now.Add(-time.Hour)}}
	ahead := &lock.Ref{SHA: "aaa", Message: lock.Message{At: now.Add(time.Hour)}}
	for _, tc := range []struct {
		name string
		h    runstate.Entry
		ref  *lock.Ref
		want string
	}{
		{"stamp", stamped, ref, " claimed_at=2026-12-01T09:00:00Z"},
		{"stamp later than the ref", late, ref, " claimed_at=2026-12-01T11:00:00Z"},
		{"stamp, ref ahead", late, ahead, " claimed_at=2026-12-01T11:30:00Z"},
		{"stamp, no ref", late, nil, " claimed_at=2026-12-01T11:30:00Z"},
		{"ref", stale, ref, " claimed_at=2026-12-01T11:00:00Z"},
		{"ref ahead", stale, ahead, ""},
		{"no ref", stale, nil, ""},
		{"ref with no time", stale, &lock.Ref{SHA: "aaa"}, ""},
	} {
		if got := claimedAtExtra(tc.h, tc.ref, now); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A forged claimed_at of the zero time, which reads as no time at all, is
// ignored, so it cannot reset the earliest claim found so far and move the
// claim later.
func TestRunClaimedAtIgnoresAZeroClaimedAt(t *testing.T) {
	t1 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	comments := []bdComment{
		{Text: "bops:claimed run=R1 actor=a machine=box", CreatedAt: t1},
		{Text: "bops:claimed run=R1 actor=a machine=box claimed_at=0001-01-01T00:00:00Z", CreatedAt: t1.Add(time.Hour)},
		{Text: "bops:claimed run=R1 actor=a machine=box", CreatedAt: t1.Add(2 * time.Hour)},
	}
	if got := resumedClaimedAt(comments, "R1"); !got.Equal(t1) {
		t.Errorf("runClaimedAt = %v, want %v", got, t1)
	}
	if _, when, _ := claimedBy(comments[1:2], "R1"); !when.Equal(t1.Add(time.Hour)) {
		t.Errorf("claimedBy = %v, want the comment's created_at", when)
	}
}
