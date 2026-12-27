package intent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/extremenelson/beads-ops/bops/internal/config"
	"github.com/extremenelson/beads-ops/bops/internal/forge"
	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// ReapOpts are the arguments of `reap`.
type ReapOpts struct {
	OlderThan time.Duration // zero means env.StaleAfter; shorter than it is refused
	DryRun    bool
	// Only, when set, limits reap to these bead ids, normally the ones a
	// preview listed under would_release. An entry id@run also pins the
	// holder: the claim is reaped only while that run still holds it. One
	// that is no longer a stale claim, or is held now by another run, is
	// listed under skipped; in a real run, one kept on evidence makes the
	// run negative too.
	Only []string
	// Forge, when it is a forge.Searcher, is asked for open or merged merge
	// requests naming each claim that has no other evidence, and again after
	// its takeover. Nil, or a forge that cannot search (none), skips that and
	// says so in a warning. A run makes one listing of the forge's newest
	// merge requests (RecentMRs), when the first claim reaches the forge,
	// and one search (SearchMRs) for each such claim; a real run lists and
	// searches once more after each takeover; after the first call that
	// fails, none.
	Forge forge.Forge
	// ForgeClock bounds one forge search, and the listing beside it; zero
	// means 20 s.
	ForgeClock time.Duration
}

// ReapKept is a stale claim reap left alone, with what it found.
type ReapKept struct {
	ID string `json:"id"`
	// Run is the claim's run as ReapDone's Run gives it.
	Run      string   `json:"run"`
	Actor    string   `json:"actor"`
	Age      int      `json:"age_minutes"`
	Same     bool     `json:"same_machine"`
	Evidence []string `json:"evidence"`
}

// ReapDone is a stale claim reap released, would release, or could not.
type ReapDone struct {
	ID string `json:"id"`
	// Run is the run --only pinned, else the claim's run as a takeover
	// would take it over (see reportRun): its ref's run, or for a claim
	// with no ref the run: label Only pins (its newest bops run, else the
	// lexically largest shell-safe label; see ledgerRuns), else the
	// lexically largest of its labels, so it is the same whatever order bd
	// lists them in: stale's Run, unless --only pinned another of its
	// labels. Same is stale's SameMachine: for such a claim, whether any of
	// its labels is a run of this clone or has a bops:claimed comment naming
	// this machine.
	Run     string `json:"run"`
	Actor   string `json:"actor"`
	Age     int    `json:"age_minutes"`
	Same    bool   `json:"same_machine"`
	Outcome string `json:"outcome,omitempty"`
	Detail  string `json:"detail,omitempty"`
	SavedTo string `json:"saved_to,omitempty"`
	// Only is the --only entry that names this claim, on would_release:
	// id@run when a run of it can be pinned (see validRun and ledgerRuns), else
	// the bare id.
	// reap never judges a claim whose id is not a valid bead id (see
	// claimSnapshot), so it is empty only as OnlyEntry's fallback.
	Only string `json:"only,omitempty"`
	// UnpinnableRun, on would_release, says a run of the claim cannot be
	// pinned (see validRun), so a person should check its holder first: its
	// ref's run, or for a claim with no ref any of its run: labels, empty and
	// "-" included, whatever order bd lists them in (see unpinnable). Only
	// may still pin another of its labels.
	UnpinnableRun bool `json:"unpinnable_run,omitempty"`
	// Reason, on skipped, says why reap left the claim: ReapNotReached
	// (run reap again), ReapListingFailed (fix the listing, then run reap
	// again), ReapMoved or ReapNotStale (nothing left undone; a
	// moved claim is for a fresh preview to judge).
	Reason string `json:"reason,omitempty"`
}

// The reasons a skipped entry gives. A caller reruns reap for
// ReapNotReached, and for ReapListingFailed once the listing is fixed; the
// others left nothing undone (--only named one
// makes the run negative all the same, since the claim the preview showed
// is gone). A moved claim may still be stale under its new holder, for a
// fresh preview to judge.
const (
	// ReapNotReached is a claim reap did not get to: the command's time ran
	// short, or the deadline cut its evidence read or forge search short.
	// Run reap again.
	ReapNotReached = "not_reached"
	// ReapListingFailed is a claim reap did not get to because a branch
	// listing failed (the run also returns that error): fix what it names
	// before running reap again, or it fails the same way.
	ReapListingFailed = "listing_failed"
	// ReapMoved is a claim that changed since it was judged: its takeover
	// was refused or lost because it was released, taken over or refreshed
	// by someone else, or --only <id>@<run> named a run that no longer
	// holds it.
	ReapMoved = "moved"
	// ReapNotStale is an id --only named that is not a stale claim now.
	ReapNotStale = "not_stale"
)

// ReapOut is the `reap` output.
type ReapOut struct {
	DryRun       bool       `json:"dry_run"`
	Released     []ReapDone `json:"released"`
	WouldRelease []ReapDone `json:"would_release"`
	Failed       []ReapDone `json:"failed"`
	Skipped      []ReapDone `json:"skipped"`
	Kept         []ReapKept `json:"kept"`
	Warnings     []string   `json:"warnings"`
	// InvalidIDs lists the claim refs and in-progress beads reap never
	// judged because their id is not a valid bead id. They never make the
	// run negative.
	InvalidIDs []InvalidID `json:"invalid_ids"`
	// InvalidIDsTotal counts them all; invalid_ids lists up to
	// InvalidIDsMax of each kind.
	InvalidIDsTotal int `json:"invalid_ids_total"`
	// namedKept counts ids --only named that a real run kept on evidence.
	namedKept int
	// moved counts skipped claims --only did not name whose takeover found
	// the claim changed since it was judged (released, taken or refreshed by
	// someone else): nothing was left undone, so they do not make the run
	// negative.
	moved int
	// pending counts releases whose ledger push did not land: their refs
	// stay until a sync from this checkout pushes them.
	pending int
}

// Negative reports a run that left a claim it meant to release.
func (o *ReapOut) Negative() bool {
	return o != nil && (len(o.Failed) > 0 || len(o.Skipped) > o.moved || o.namedKept > 0 || o.pending > 0)
}

// ReapNotSeen is printed by every reap: a worktree on another machine, and
// uncommitted work in it, is invisible from here.
const ReapNotSeen = "worktrees on other machines, and other clones on this one, are not visible from here: a claim made there may hold uncommitted work"

// takeoverClock, recheckClock, forgeClock and releaseClock bound one
// takeover, the evidence read and forge search after it, and its release,
// each on its own clock. reap starts no takeover with less than all of them
// left, so they end inside the command's budget and a claim it took is given
// back. releaseClock is the least the release gets: it ends in a ledger push,
// so it may use whatever the command has left beyond that (pushClock), and the
// claims a slow push leaves no time for are listed as not reached.
const (
	takeoverClock = 90 * time.Second
	recheckClock  = 30 * time.Second // the evidence read between the two
	// forgeClock bounds one forge search, and the listing run beside it. One
	// that does not answer in time keeps the claim.
	forgeClock   = 20 * time.Second
	releaseClock = ledgerPushFloor
	reapReserve  = takeoverClock + recheckClock + forgeClock + releaseClock
)

// ReapNoForge is warned when reap has no forge to search for merge requests.
const ReapNoForge = "no forge to search (forge none, or not inferred from the lock remote): merge requests from forks, or merged with their branch deleted, were not looked for"

// ReapForgeUnanswered is warned once when a forge search fails: every claim
// with no other evidence is then kept.
const ReapForgeUnanswered = "the forge search did not answer, so claims with no other evidence were kept; fix the forge CLI (gh or glab) or its login, or pass --forge none to release without searching"

// ReapForgeCannotSearch is warned, instead of ReapForgeUnanswered, when the
// forge refused to search because the lock remote's URL names no repository
// it can search (none, or for gh a path that is not owner/repo): no CLI was
// run.
const ReapForgeCannotSearch = "the forge cannot search this repository's merge requests (see the evidence of a kept claim), so claims with no other evidence were kept; fix the lock remote's URL, or pass --forge none to release without searching"

// workLabels say a bead's work exists somewhere reap may not see: needs-land
// is how a loop marks work left in a worktree for a person to land, and that
// worktree may be on another machine.
var workLabels = []string{"needs-land"}

// mrPath is the path of a merge request URL after its host: the characters a
// URL may carry here, then the forge's merge request segment and number.
const mrPath = `[^\s)>\]"'\x00-\x1f\x7f]+/(?:pull|pulls|-/merge_requests|pull-requests)/[0-9]+`

// mrURL matches a GitHub pull request or GitLab merge request URL in bead text.
var mrURL = regexp.MustCompile(`https?://` + mrPath)

// mrRef matches what reap counts as a merge request named in bead text, in
// its first group: an mrURL, one without its scheme (github.com/o/r/pull/12),
// "PR #128" or "MR !45", or after a space, bracket, quote or markup a GitLab
// reference (!45, g/p!45). #12, bare or as o/r#12, is not one: it is as often
// an issue. Like a branch, it errs towards a match: a false one only keeps a
// claim.
var mrRef = regexp.MustCompile(`(` + mrURL.String() +
	`|(?i:\b[a-z0-9][a-z0-9-]*(?:\.[a-z0-9-]+)+(?::[0-9]+)?/` + mrPath + `)` +
	`|(?i:\b(?:pull request|merge request|pr|mr)[ \t]*[#!][0-9]+\b)` +
	")|(?:^|[\\s(\\[,;:`\"'*_])((?:[\\w.-]+/[\\w.-]+)?![0-9]+\\b)")

// Reap releases stale claims that hold no work anyone can see from here. The
// evidence of work is a needs-land label, a merge request on the bead (a URL,
// with or without its scheme, or a reference such as PR #128 or !45), a
// hold of a live worktree of this clone, a branch whose name carries the
// bead's id: on the lock remote or origin, local, or checked out (or named by
// the path of a detached worktree) in this clone, or an open or merged merge
// request on the forge whose title or branch carries the id, found by a
// search or by the run's listing of the newest ones. A forge search
// that fails, times out or may have missed some is evidence too. A claim with
// any evidence is kept and listed with what was found, for a person to decide.
//
// The first evidence read of each claim reuses the issue and comments Stale
// decoded. With DryRun false it pulls the ledger first, and for each claim
// lists the branches again, and reads the bead again just before taking it
// over with claim --force (which re-checks under a lease that it is still
// stale), and once more after the takeover's pull. Work that appears then
// keeps the claim with this run, reported under failed, rather than release
// it. A claim is released with reason abandoned.
//
// If the ledger pull or the first branch listing fails, nothing is released
// (a failed first listing lists every picked claim under skipped); a later
// listing failure stops the run and lists the rest under skipped. A
// bead whose evidence cannot be read is kept, unless the command's deadline
// cut the read short: then it and the rest are skipped, to run again. A
// takeover refused because the claim was released, taken over or refreshed
// since it was judged is skipped, and is negative only when --only named it.
// Each skipped entry's Reason says which: not reached, to run again;
// listing failed, to fix the listing and run again; or moved or not stale,
// with nothing left undone.
// Orphan refs (a ref with no claim on the ledger) and
// landing refs are not stale claims and are left alone.
func Reap(ctx context.Context, env *Env, o ReapOpts) (*ReapOut, error) {
	out := &ReapOut{DryRun: o.DryRun, Released: []ReapDone{}, WouldRelease: []ReapDone{},
		Failed: []ReapDone{}, Skipped: []ReapDone{}, Kept: []ReapKept{}, Warnings: []string{ReapNotSeen}, InvalidIDs: []InvalidID{}}
	if env.LockOff || env.Lock == nil {
		return out, fmt.Errorf("%w: reap needs the claim lock (lock.mode is none)", ErrPrecondition)
	}
	if o.OlderThan != 0 && o.OlderThan < env.staleAfter() {
		return out, fmt.Errorf("%w: --older-than %s is shorter than stale_minutes (%s), and claim --force would refuse those claims",
			ErrPrecondition, o.OlderThan, env.staleAfter())
	}
	only, pins, err := parseOnly(o.Only)
	if err != nil {
		return out, err
	}
	if !o.DryRun {
		// reap takes each bead over before releasing it, so it writes this
		// run's id and actor as a claim does.
		if err := env.claimIdentity(); err != nil {
			return out, err
		}
		// The ledger must be the one claims write: one on another repository
		// would judge the claims and their evidence from the wrong beads.
		if err := env.checkRemote(ctx); err != nil {
			return out, err
		}
		if _, err := env.doltPull(ctx); err != nil {
			return out, fmt.Errorf("reap: ledger pull failed, so nothing was released: %w", err)
		}
	}
	st, err := Stale(ctx, env, StaleOpts{OlderThan: o.OlderThan, AllMachines: true, claimsOnly: true}) // reap judges claims only
	if err != nil {
		return out, err
	}
	out.Warnings = append(out.Warnings, st.Warnings...)
	out.InvalidIDs, out.InvalidIDsTotal = st.InvalidIDs, st.InvalidIDsTotal
	if len(only) > 0 {
		var picked []StaleClaim
		for _, id := range only {
			if k := slices.IndexFunc(st.Stale, func(c StaleClaim) bool { return c.ID == id }); k < 0 {
				out.Skipped = append(out.Skipped, ReapDone{ID: id, Detail: "not a stale claim now; run reap --dry-run again", Reason: ReapNotStale})
			} else if pin, ok := pins[id]; ok && !st.Stale[k].heldBy(pin) {
				// Taken over since the preview: not the holder the operator saw.
				s := doneAs(st.Stale[k], nil)
				s.Detail = "held now by run " + orDash(ShowRun(s.Run)) + ", not run " + ShowRun(pin) + " that --only named; run reap --dry-run again"
				s.Reason = ReapMoved
				out.Skipped = append(out.Skipped, s)
			} else {
				c := st.Stale[k]
				if ok {
					c.Run = pin // the takeover re-checks the pinned run, not another label
				}
				picked = append(picked, c)
			}
		}
		st.Stale = picked
	}
	if len(st.Stale) == 0 {
		return out, nil
	}
	fs := forgeSearch{clock: o.ForgeClock}
	fs.s, _ = o.Forge.(forge.Searcher)
	if fs.s == nil {
		out.Warnings = append(out.Warnings, ReapNoForge)
	}
	defer func() {
		if fs.unanswered != nil {
			out.Warnings = append(out.Warnings, fs.warning(ReapForgeUnanswered, ReapForgeCannotSearch))
		}
	}()
	var failures []error
	// skipRestAs lists the claims from k on under skipped, with why and
	// reason.
	skipRestAs := func(k int, why, reason string) {
		for _, rest := range st.Stale[k:] {
			s := doneAs(rest, pins)
			s.Detail, s.Reason = why, reason
			out.Skipped = append(out.Skipped, s)
		}
	}
	// skipRest lists the claims from k on under skipped, not reached, with
	// why.
	skipRest := func(k int, why string) {
		skipRestAs(k, why, ReapNotReached)
	}
	branches, err := env.workBranches(ctx)
	if err != nil {
		// Every picked claim is listed, so an id --only named gets an entry.
		if ctx.Err() != nil {
			skipRest(0, reapNoTime)
		} else {
			skipRestAs(0, "branches could not be listed, so nothing was released; fix what the run's error names, then run reap again", ReapListingFailed)
		}
		return out, fmt.Errorf("reap: cannot list branches, so nothing was released: %w", err)
	}
	for k, c := range st.Stale {
		d := doneAs(c, pins)
		// When the claim was made, read once if a merged merge request
		// asks, and judged by again after the takeover.
		since := mergedSince(env.claimedAt(ctx, c))
		if !o.DryRun && !timeFor(ctx) {
			skipRest(k, reapNoTime)
			break
		}
		if !o.DryRun && k > 0 { // the first claim's listing is fresh
			if branches, err = env.workBranches(ctx); err != nil {
				if ctx.Err() != nil {
					skipRest(k, reapNoTime)
				} else {
					failures = append(failures, fmt.Errorf("reap: cannot list branches, so nothing more was released: %w", err))
					skipRestAs(k, "branches could not be listed again; fix what the run's error names, then run reap again", ReapListingFailed)
				}
				break
			}
		}
		// The issue and comments Stale decoded serve here. A real run
		// reads a claim they show no work for afresh, since Stale's
		// snapshot may be minutes old by now, before the forge is asked
		// and the claim taken over.
		known := c
		if !o.DryRun && known.comments == nil {
			// Stale read none; the fresh read below reads them if the rest
			// shows no work, so reading them here too would double it.
			known.comments = []bdComment{}
		}
		// A read the command's deadline cut short is no evidence of work:
		// the claim and the rest are listed under skipped, to run again.
		ev, cut := env.evidenceOrUnread(ctx, c.ID, &known, branches, true, nil)
		if c.outsideBops() && !slices.Contains(only, c.ID) {
			why := "no claim ref, and no run label bops could have written; its age is from the ledger only"
			if c.Source != "ledger" {
				why = "its claim ref names no run"
			}
			ev = append(ev, "claimed outside bops ("+why+"): name it with --only to release it")
		}
		if len(ev) == 0 && !o.DryRun {
			ev, cut = env.evidenceOrUnread(ctx, c.ID, nil, branches, true, nil)
		}
		if len(ev) == 0 && o.DryRun && !fs.timeFor(ctx) {
			skipRest(k, "not reached: too little of the command's time left for a forge search; run reap again")
			break
		}
		if len(ev) == 0 && !cut { // one forge call, only for a claim it may save
			ev, cut = fs.evidence(ctx, c.ID, since, false)
			ev = withOverride(ev, fs.mergedOnly, c.ID, d.Run)
		}
		if cut {
			skipRest(k, reapNoTime)
			break
		}
		if len(ev) > 0 {
			out.Kept = append(out.Kept, keptAs(c, ev, pins))
			if !o.DryRun && slices.Contains(only, c.ID) {
				out.namedKept++
			}
			continue
		}
		if o.DryRun {
			d.Only, d.UnpinnableRun = OnlyEntry(d.ID, d.Run), c.unpinnable() // d.Run is the pin, if any
			out.WouldRelease = append(out.WouldRelease, d)
			continue
		}
		if !timeFor(ctx) { // the evidence reads may have used the margin
			skipRest(k, reapNoTime)
			break
		}
		// The takeover re-checks, and its note names, the run judged: the
		// one d reports (see reportRun), not a ledger-only claim's first
		// label as bd listed it, maybe empty or another of its runs, so the
		// entry, the re-check and the note agree in any label order. The
		// re-check accepts any of the claim's labels.
		c.Run = d.Run
		if fs.s != nil && fs.unanswered == nil {
			// Resolved now, on the command's clock, not under the bead lock:
			// the search after the takeover judges by the same time.
			since()
		}
		if err := env.reapOne(ctx, c, &d, &out.Warnings, &fs, since); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", lock.ShowID(c.ID), err))
		}
		if d.Reason == ReapMoved {
			// Another reaper, or the holder, got there first: listed, but
			// not a failure unless --only named it.
			out.Skipped = append(out.Skipped, d)
			if !slices.Contains(only, c.ID) {
				out.moved++
			}
			continue
		}
		if d.Outcome == OutcomeReleased {
			if strings.Contains(d.Detail, reapPending) {
				out.pending++
			}
			out.Released = append(out.Released, d)
		} else {
			out.Failed = append(out.Failed, d)
		}
	}
	return out, errors.Join(failures...)
}

// reapNoTime is the detail of a claim skipped because the command's time ran
// short.
const reapNoTime = "not reached: too little of the command's time left; run reap again"

// heldBy reports whether run holds c: its ref's run, or for a claim with no
// ref any of its run: labels (bd need not list them in the same order twice).
func (c StaleClaim) heldBy(run string) bool {
	return c.Run == run || c.Source == "ledger" && c.issue != nil && c.issue.HasLabel("run:"+run)
}

// outsideBops reports a claim bops did not make: one with a ref that names no
// run (empty, or "-", which bops never writes), or a ledger-only one with no
// pin: none of its run: labels can be pinned (bops writes a ULID run, which
// validRun always accepts). It reads every label, not
// Run, so the outcome does not depend on the order bd lists them in, and it
// counts the same labels the pin does: a claim reap would offer to release
// unnamed always has a pin.
func (c StaleClaim) outsideBops() bool {
	if c.Source != "ledger" || c.issue == nil {
		return noRun(c.Run)
	}
	return c.labelPin() == ""
}

// labelPin is the label a ledger-only claim is pinned by (see ledgerRuns for
// the order: the run a bops:claimed comment names, its newest bops run not
// dated ahead of the clock, its newest bops run, its largest label that can be
// pinned), or "" when it has none, or has a ref.
func (c StaleClaim) labelPin() string {
	pin, _, _ := c.runLabels()
	return pin
}

// unpinnable reports whether a run of c cannot be pinned (see validRun). For
// a claim with a ref it is the ref's run, unless that is empty or "-" (no run
// to pin, as a claim made with plain bd); for one with none, any of its run:
// labels, empty and "-" included, so the answer does not depend on the order
// bd lists them in.
func (c StaleClaim) unpinnable() bool {
	if c.Source != "ledger" || c.issue == nil {
		return !noRun(c.Run) && !validRun(c.Run)
	}
	_, _, bad := c.runLabels()
	return bad
}

// runLabels is ledgerRuns for a ledger-only claim, which labelPin and
// unpinnable read, so both see the labels Stale's Run was chosen from, in
// any order: Stale sets them (c.labels) with Run, once it has read the
// claim's comments. All are zero for a claim with a ref.
func (c StaleClaim) runLabels() (pin, largest string, bad bool) {
	if c.Source != "ledger" || c.issue == nil {
		return "", "", false
	}
	if !c.labels.set { // a claim Stale did not judge: from what it carries
		return ledgerRuns(c.issue, c.comments, time.Now().UTC())
	}
	return c.labels.pin, c.labels.largest, c.labels.bad
}

// parseOnly splits --only entries into bead ids, in order and once each, and
// the runs pinned by id@run entries. An id named twice must name the same
// run, or none both times.
func parseOnly(entries []string) (ids []string, pins map[string]string, err error) {
	return parsePinned(entries, onlyPin{"run", "a run after @ that can be pinned (A-Z a-z 0-9 . _ : -)", validRun})
}

// onlyPin is what an id@pin --only entry pins: reap's run, or sweep's landed
// sha.
type onlyPin struct {
	name, want string // "run"; what a valid one is, for the refusal
	valid      func(string) bool
}

// parsePinned splits --only entries into bead ids, in order and once each,
// and the pins of id@pin entries. An id named twice must name the same pin,
// or none both times.
func parsePinned(entries []string, p onlyPin) (ids []string, pins map[string]string, err error) {
	pins = map[string]string{}
	pinned := map[string]string{} // as given, "" for a bare id
	for _, e := range entries {
		id, pin, hasPin := strings.Cut(e, "@")
		if err := lock.ValidateID(id); err != nil {
			return nil, nil, err
		}
		if hasPin && !p.valid(pin) {
			return nil, nil, &lock.Error{Code: lock.CodeBadID, Err: fmt.Errorf("%q does not name %s; pass the bare id %s instead", e, p.want, lock.ShowID(id))}
		}
		if prev, seen := pinned[id]; seen {
			if prev != pin {
				return nil, nil, fmt.Errorf("%w: --only names %s twice, with different %ss", ErrPrecondition, lock.ShowID(id), p.name)
			}
			continue
		}
		pinned[id] = pin
		ids = append(ids, id)
		if hasPin {
			pins[id] = pin
		}
	}
	return ids, pins, nil
}

// validRun reports whether s can be pinned as id@run in --only: 1 to 128
// of A-Z a-z 0-9 . _ : - (bops runs are ULIDs), and not "-" (what an unknown
// run prints as). A run label is ledger text anyone with write access can
// set, so a run outside that set prints without a pin: a preview never
// offers a pin that a shell would expand, a terminal would alter, or that
// would not parse back as the same single entry.
func validRun(s string) bool {
	return !noRun(s) && len(s) <= 128 && !strings.ContainsFunc(s, notRunRune)
}

func notRunRune(r rune) bool {
	return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == ':' || r == '-')
}

// ShowRun is a ref or ledger run label as a terminal line shows it: the label
// itself when it is in validRun's set (or is "" or "-"), else as
// lock.ShowText shows it, invalid-run: and the label with every byte outside
// A-Z a-z 0-9 . _ - escaped. Nothing in that form is a character a shell
// acts on, and its backslashes keep it from parsing back as a run label. A
// label that already starts invalid- is escaped too (its colon), so no label
// can pass for the escaped form of another, and one starting - (but "-"
// itself) shows as invalid-run:-..., never as an option. Such a run can
// still be pinned: id@-x does not start with -.
func ShowRun(run string) string {
	ok := (noRun(run) || validRun(run) && !strings.HasPrefix(run, "-")) && !strings.HasPrefix(run, "invalid-")
	return lock.ShowText("invalid-run", run, ok, func(r rune) bool { return r != ':' && !notRunRune(r) })
}

// ShowActor is a ref or ledger actor (a BEADS_ACTOR or git user.name) as a
// terminal line shows it: the actor itself when it is plain, else as
// lock.ShowText shows it, invalid-actor: and the actor with every rune but a
// letter, digit or . _ - @ + escaped (a space and a combining mark included).
// Plain is at most 128 bytes of those runes and single spaces, with no space
// at either end, no mark that encloses or follows anything but a letter or
// digit, no more than two marks in a row, no rune Unicode calls default-ignorable (fillers and
// variation selectors show as nothing), and not starting invalid-. So the
// line shows no character a shell acts on and no name that hides, blanks or
// overdraws what is beside it, and not starting -, which a pasted actor would
// read as an option.
func ShowActor(actor string) string {
	return lock.ShowText("invalid-actor", actor, plainActor(actor), func(r rune) bool { return r != ' ' && !unicode.IsMark(r) && actorRune(r) })
}

func plainActor(a string) bool {
	if len(a) > 128 || strings.HasPrefix(a, "invalid-") || strings.HasPrefix(a, "-") || a != strings.TrimSpace(a) || strings.Contains(a, "  ") {
		return false
	}
	marks, base := 0, false // base: the last non-mark was a letter or digit
	for _, r := range a {
		if !actorRune(r) {
			return false
		}
		if !unicode.IsMark(r) {
			marks, base = 0, unicode.IsLetter(r) || unicode.IsDigit(r)
			continue
		}
		if marks++; !base || marks > 2 {
			return false
		}
	}
	return true
}

func actorRune(r rune) bool {
	switch r {
	case ' ', '.', '_', '-', '@', '+':
		return true
	case 0x16FE4: // KHITAN SMALL SCRIPT FILLER, a mark that shows as nothing
		return false
	}
	if unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector, unicode.Me) {
		return false // shows as nothing, or encloses what is beside it
	}
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r)
}

// ShowBranch is a branch name (one listed on a remote anyone with push access
// can name, or one inferred from the ledger) as a terminal line shows it: the
// name itself when it is "" or plain, at most 128 bytes of A-Z a-z 0-9 . _ - /
// + @ not starting - or invalid-, else as lock.ShowText shows it,
// invalid-branch: and the name with every byte outside that set escaped. Git
// takes ; $ ` | & ( ) < > ' " ! # * in a branch name, so a pasted name could
// run a command; one starting - would be read as an option.
func ShowBranch(name string) string {
	return showName("invalid-branch", name, branchRune)
}

// ShowMachine is a claim ref's machine (this host's name as bops writes it,
// but ref text anyone with push access can set) as ShowBranch shows a branch,
// plain with A-Z a-z 0-9 . _ - only, else invalid-machine: and the escaped
// name.
func ShowMachine(name string) string {
	return showName("invalid-machine", name, hostRune)
}

// ShowRef is a landed ref or a merge request named in bead text (ledger text
// anyone with write access sets) as a terminal line shows it: the ref itself
// when it is "", a commit sha or a note: ref as land records them, or an
// http(s) URL whose every character is one RFC 3986 allows but for the quote
// and the ones that run a command when the URL is pasted unquoted: plain is
// A-Z a-z 0-9 and - . _ ~ : / ? # [ ] @ % * + , =, so ; $ & ( ) ! ' ` | < >
// " \ { } ^, whitespace and every control, format or non-ASCII character make
// it escaped. Anything else, a GitLab short ref such as g/p!12 or PR #128
// included, shows as lock.ShowText shows it: invalid-ref: and the ref with
// every byte outside A-Z a-z 0-9 . _ - / written as \xNN.
func ShowRef(ref string) string {
	return lock.ShowText("invalid-ref", ref, plainRef(ref), func(r rune) bool { return r == '/' || hostRune(r) })
}

func plainRef(ref string) bool {
	switch landRefKind(ref) {
	case refCommit, refNote:
		return true
	case refMR:
		return !strings.ContainsFunc(ref, func(r rune) bool { return !refURLRune(r) })
	}
	return ref == ""
}

// refURLRune is a rune ShowRef leaves in a URL: RFC 3986's unreserved and
// gen-delims, %, and the sub-delims * + , = (the others, $ & ' ( ) ; and !,
// substitute, quote, split or expand in a shell).
func refURLRune(r rune) bool {
	return hostRune(r) || strings.ContainsRune("~:/?#[]@%*+,=", r)
}

func showName(kind, name string, safe func(rune) bool) string {
	ok := len(name) <= 128 && !strings.HasPrefix(name, "-") && !strings.HasPrefix(name, "invalid-") && !strings.ContainsFunc(name, func(r rune) bool { return !safe(r) })
	return lock.ShowText(kind, name, ok, safe)
}

func branchRune(r rune) bool { return hostRune(r) || r == '/' || r == '+' || r == '@' }

func hostRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-'
}

// OnlyEntry is the --only entry naming claim id held by run: id@run when run
// can be pinned, else the bare id. For reap a bare id releases whoever holds
// the claim then; gc passes no run and deletes the ref. The id is ledger or
// ref-name text, so one that is not a valid bead id, which --only would
// refuse anyway, gives "": nothing to paste.
func OnlyEntry(id, run string) string {
	if lock.ValidateID(id) != nil {
		return ""
	}
	if validRun(run) {
		return id + "@" + run
	}
	return id
}

func keptAs(c StaleClaim, ev []string, pins map[string]string) ReapKept {
	return ReapKept{ID: c.ID, Run: reportRun(c, pins), Actor: c.Actor, Age: c.AgeMinutes, Same: c.SameMachine, Evidence: ev}
}

func doneAs(c StaleClaim, pins map[string]string) ReapDone {
	return ReapDone{ID: c.ID, Run: reportRun(c, pins), Actor: c.Actor, Age: c.AgeMinutes, Same: c.SameMachine}
}

// reportRun is the run an entry reports c by: the run --only pinned it by
// (pins; Reap checked it still holds c), else Run, which for a ledger-only
// claim is ledgerRun's: the label Only pins (its newest bops run, else the
// lexically largest shell-safe one) and the takeover takes it over by, not
// the first run: label bd happened to list.
func reportRun(c StaleClaim, pins map[string]string) string {
	if pin, ok := pins[c.ID]; ok {
		return pin
	}
	return c.Run
}

// timeFor reports whether ctx leaves room for one more takeover and release.
func timeFor(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	dl, ok := ctx.Deadline()
	return !ok || time.Until(dl) >= reapReserve
}

// forgeSearch is reap's forge search: s, nil when there is no forge to
// search, and whether any search went unanswered.
type forgeSearch struct {
	s     forge.Searcher
	clock time.Duration // zero means forgeClock; never more
	// unanswered is the first search or listing that failed or timed out;
	// later ones are not made, so a dead forge costs one clock, not one per claim.
	unanswered error
	// recent is the forge's listing of its newest merge requests, read once
	// (listed) and matched locally for every claim, so one that names a
	// bead only in its source branch is found; fresh drops it, so the
	// search after a takeover reads it anew.
	recent []forge.MR
	listed bool
	// mergedOnly reports whether the last search's evidence was merged merge
	// requests only: no open one, none in a state this code does not know,
	// and no unanswered search. Only then may --forge none release the claim
	// without dropping live work.
	mergedOnly bool
}

// warning is unanswered's warning: cannot when the forge refused to search
// this repository, else failed.
func (f *forgeSearch) warning(failed, cannot string) string {
	if errors.Is(f.unanswered, forge.ErrCannotSearch) {
		return cannot
	}
	return failed
}

func (f *forgeSearch) clockOr() time.Duration {
	if f.clock <= 0 || f.clock > forgeClock { // the takeover reserve counts forgeClock
		return forgeClock
	}
	return f.clock
}

// timeFor reports whether a preview has time for one more forge search. One
// that has not lists the rest under skipped, rather than keep them on
// searches the deadline cut short. With no forge there is nothing to wait on.
func (f *forgeSearch) timeFor(ctx context.Context) bool {
	if f.s == nil || f.unanswered != nil { // no search will be made
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	dl, ok := ctx.Deadline()
	return !ok || time.Until(dl) >= f.clockOr()
}

// fresh makes the next evidence read the forge's listing again.
func (f *forgeSearch) fresh() { f.recent, f.listed = nil, false }

// listing starts the forge's listing, unless one since fresh is at hand,
// beside the caller's search on the same clock, so neither waits on the
// other; wait returns it. A failed listing is not kept: the caller's
// unanswered stops the run's later calls.
func (f *forgeSearch) listing(ctx context.Context) (wait func() ([]forge.MR, error)) {
	if f.listed {
		return func() ([]forge.MR, error) { return f.recent, nil }
	}
	done := make(chan struct{})
	var recent []forge.MR
	var err error
	go func() {
		defer close(done)
		recent, err = f.s.RecentMRs(ctx)
	}()
	return func() ([]forge.MR, error) {
		<-done
		if err != nil {
			return nil, fmt.Errorf("forge listing: %w", err)
		}
		f.recent, f.listed = recent, true
		return recent, nil
	}
}

// evidence asks the forge for merge requests naming id, by a search and by
// the run's one listing of its newest merge requests (listing), and lists
// the ones not closed unmerged whose title or source branch carries it. With since
// set, a merged one counts only if it merged no earlier than since's answer
// (for reap, mergedSince of the claim; for gc, claimSkew after a closed
// bead's last ledger change): one merged before is an earlier claim's work, as on a reopened
// bead or an epic whose child merged, and would keep the claim for good.
// Either time unknown counts it. The forge's
// search matches titles and descriptions, so one that names id only in its
// branch is found only by the listing: if it is among the newest
// forge.SearchLimit. Both calls run at once on one clock. A search or listing that
// fails or times out, or a search that hit its result limit, without such a
// match is evidence too: an unanswered forge keeps the
// claim. With no forge it finds nothing. cut is a search that failed because
// ctx itself ended: no answer, and no reason to doubt the forge. With exact
// (gc, for a closed bead), a source branch or title counts only if it
// carries id itself (namesWholeID): not a parent's id, as an epic's merge
// requests are its other children's work, nor a child's, as a child's merge
// request is not a closed epic's own; and a merged one only by its branch,
// as a later follow-up's title may name the bead. Each would keep the ref
// for good.
func (f *forgeSearch) evidence(ctx context.Context, id string, since func() time.Time, exact bool) (ev []string, cut bool) {
	f.mergedOnly = false
	if f.s == nil {
		return nil, false
	}
	if f.unanswered != nil {
		earlier := "an earlier search failed: "
		if errors.Is(f.unanswered, forge.ErrCannotSearch) {
			earlier = "an earlier search was refused: "
		}
		return []string{unansweredAs(f.unanswered) + earlier + lock.Scrub(f.unanswered.Error())}, false
	}
	fctx, cancel := context.WithTimeout(ctx, f.clockOr())
	defer cancel()
	wait := f.listing(fctx)
	mrs, err := f.s.SearchMRs(fctx, id)
	recent, lerr := wait()
	if err == nil || errors.Is(err, forge.ErrIncomplete) {
		mrs = append(slices.Clip(mrs), recent...)
		if lerr != nil {
			err = lerr
		}
	}
	if err != nil && !errors.Is(err, forge.ErrIncomplete) && ctx.Err() == nil {
		// Even beside a match: later claims would ask a dead forge again.
		f.unanswered = err
	}
	merged := 0
	for _, m := range mrs {
		// Closed unmerged is the one state that is not work; one this code
		// does not know keeps the claim.
		if m.State == "closed" {
			continue
		}
		branch, title := BranchNamesBead(m.Branch, id), titleNamesBead(m.Title, id)
		if exact {
			branch, title = namesWholeID(m.Branch, id), titleNamesOwn(m.Title, id)
		}
		if !branch && !title || exact && m.State == "merged" && !branch {
			// A merged one a closed bead's title names alone may be a
			// later follow-up or revert: it would keep the ref for good.
			continue
		}
		if m.State == "merged" && since != nil {
			if at := since(); !at.IsZero() && !m.MergedAt.IsZero() && m.MergedAt.Before(at) {
				continue
			}
		}
		shown := "(no usable URL)"
		if u := mrURL.FindString(m.URL); u != "" {
			shown = ShowRef(u)
		}
		// The author is the forge's: anyone who can open a merge request
		// can name a bead in its title.
		by := ""
		if m.Author != "" {
			by = ", author " + lock.Scrub(m.Author)
		}
		ev = append(ev, "mr "+shown+" ("+m.State+", found on the forge"+by+")")
		if m.State == "merged" {
			merged++
		}
	}
	if len(ev) == 0 && err != nil {
		if ctx.Err() != nil {
			return nil, true
		}
		return []string{unansweredAs(err) + lock.Scrub(err.Error())}, false
	}
	f.mergedOnly = len(ev) > 0 && merged == len(ev) && err == nil
	if err != nil && !errors.Is(err, forge.ErrIncomplete) {
		// A listing that failed beside a match: say why no override is offered.
		ev = append(ev, unansweredAs(err)+lock.Scrub(err.Error()))
	}
	slices.Sort(ev)
	return slices.Compact(ev), false
}

// claimSkew is how much earlier than its claim a merge request may have
// merged and still count: the claim's time is the claimer's clock, the
// merge's the forge's.
const claimSkew = 10 * time.Minute

// mergedSince is the earliest merge that counts as the work of a claim made
// at claimed's answer: claimSkew before it, or zero (any) when that is
// unknown.
func mergedSince(claimed func() time.Time) func() time.Time {
	return func() time.Time {
		at := claimed()
		if at.IsZero() {
			return at
		}
		return at.Add(-claimSkew)
	}
}

// withOverride adds to ev, the forge's evidence, how a person releases the
// claim anyway when that evidence is merged merge requests only (mergedOnly):
// a merge may have finished the claim's work. With an open one too, or after
// a search that hit its limit and may have missed one, --forge none would
// drop live work, so nothing is added; nor without a run to pin the holder
// by, or an id OnlyEntry cannot name.
func withOverride(ev []string, mergedOnly bool, id, run string) []string {
	if !mergedOnly || !validRun(run) || OnlyEntry(id, run) == "" {
		return ev // a bare id would release whoever holds the claim by then
	}
	only := OnlyEntry(id, run)
	return append(ev, "if a merged merge request above finished this claim's work, a person releases it with bops reap --dry-run=false --forge none --only "+only)
}

// claimedAt returns, once asked, when the claim c was made: resumedClaimedAt
// of its run (its own claim, or a claim it resumed), or for a claim with no
// ref the earliest of any of its run: labels
// (any of them holds it, see heldBy), zero if any of those is unknown; zero
// when there is none,
// or the comments cannot be read, which counts the merge. The earliest
// claimed comment, not the newest as claimedBy takes, so a later one (a
// re-claim, or one anyone can add) can only move the claim earlier and keep
// more. A claimed comment sync wrote late, repairing a claim whose ledger
// write failed, is timed by the claimed_at= it carries (runClaimedAt). The bead's
// started_at is not used: a takeover or display write rewrites it, so it can
// be later than the claim. c.comments, when not nil, are the bead's comments
// already read. It reads them at most once, on its own clock, and only if
// asked: a merged merge request is the only evidence that needs it. ctx is
// the first caller's: Reap's, or reapOne's recheck clock after the takeover.
func (e *Env) claimedAt(ctx context.Context, c StaleClaim) func() time.Time {
	var at time.Time
	done := false
	return func() time.Time {
		if done {
			return at
		}
		done = true
		comments := c.comments
		if comments == nil {
			// The caller's clock bounds it: a read cut short counts the merge.
			rctx, cancel := context.WithTimeout(ctx, recheckClock)
			defer cancel()
			var err error
			if comments, err = e.comments(rctx, c.ID); err != nil {
				return at
			}
		}
		runs := []string{c.Run}
		if c.Source == "ledger" && c.issue != nil {
			runs = c.issue.LabelsWithPrefix("run:")
		}
		if len(runs) > resumeWalkBudget {
			// Labels are ledger text too: each is a walk of its own.
			return time.Time{}
		}
		for _, run := range runs {
			t := resumedClaimedAt(comments, run)
			if t.IsZero() {
				return time.Time{} // a run of unknown time may be the earliest
			}
			if at.IsZero() || t.Before(at) {
				at = t
			}
		}
		return at
	}
}

// runClaimedAt is when run's current claim was made, from comments: its
// earliest bops:claimed comment since its last bops:released one. A run that
// claims again after its own release wrote no second claimed comment before
// claim ids (addClaimComment kept the first), so with none since, the
// release is the claim's lower bound: the claim came after it. Zero when
// neither shows.
// Only a release whose ledger update came before its comment counts: a
// release --reason done writes its comment first (finishDone), so one
// stopped part way leaves the claim it released on the bead, its comment
// newer than the claim, and the comment alone does not say which path wrote
// it. A done release is so never a floor, which errs towards keeping.
//
// A claimed comment sync wrote late carries the claim's own time
// (claimed_at=, claimedAtExtra), which counts in place of its created_at
// (commentClaimTime), though never before the run began or its last
// release; which comments count is still judged by created_at, when the
// comment was written.
//
// It also returns the runs those counted claimed comments name as
// resumed=<run>, each with the claim time of the comment naming it
// (resumeRef, resumedClaimedAt).
func runClaimedAt(comments []bdComment, run string) (time.Time, []resumeRef) {
	return runClaim(comments, run, false, time.Time{}, time.Time{})
}

// resumeRef is a run a bops:claimed comment names as resumed=<run>, and
// that comment's two cutoffs for it (bops-lik6): at is its claim time
// (commentClaimTime, floored as runClaimedAt floors it), the resume's own
// time even when sync wrote the comment later, before which the named run's
// releases count; created is its created_at, up to which the named run's
// claims count.
type resumeRef struct {
	run     string
	at      time.Time
	created time.Time
}

// runClaim is runClaimedAt, or when bounded, run's claim as it stood at the
// resume: only comments written by then count, with two windows. A claimed
// comment counts up to claimBefore, and a release only before releaseBefore,
// that comment's claim time (at most its created_at). A caller timing a
// resumed run passes the naming comment's created_at plus claimSkew for
// claimBefore (the slack for the writing machines' clocks, bops-hqxc), and
// the bare created_at for the strict window it also times
// (resumedClaimedAtWithin). Each claimed comment's own time is its created_at alone,
// not its claimed_at= (resumedClaimedAt), though its claimed_at= (floored) is
// still the release cutoff, and its created_at the claim cutoff, for the run
// it names in turn (resumeRef). The wider window for claims never loses a
// claim a sync repair wrote late. bd stores created_at to the second, so the
// cutoffs and each created_at are read to their second (a claimed_at= may
// carry a fraction), a claimed comment written in claimBefore's second
// counts, and a release only if written before releaseBefore: of the two,
// keeping the claim is the safe way to err. bounded, not a zero cutoff, says
// there is one: a cutoff that is, or cuts to, the zero time is still one (a
// claimed_at= before year 1 on a run with no floor is floored to exactly
// zero).
func runClaim(comments []bdComment, run string, bounded bool, claimBefore, releaseBefore time.Time) (time.Time, []resumeRef) {
	if noRun(run) {
		return time.Time{}, nil
	}
	claimBefore = claimBefore.Truncate(time.Second)
	releaseBefore = releaseBefore.Truncate(time.Second)
	releaseCounts := func(cm bdComment) bool { return !bounded || cm.CreatedAt.Truncate(time.Second).Before(releaseBefore) }
	claimCounts := func(cm bdComment) bool { return !bounded || !cm.CreatedAt.Truncate(time.Second).After(claimBefore) }
	prefix := "bops:claimed run=" + run + " "
	var released time.Time
	for _, cm := range comments {
		// Only a release as bops writes it (with its op): a bare one moves
		// the floor later, and so drops merges, on anyone's say.
		if k, f := eventFields(cm.Text); k == evReleased && f["run"] == run && f["op"] != "" && f["reason"] != "" && f["reason"] != "done" && cm.CreatedAt.After(released) && releaseCounts(cm) {
			released = cm.CreatedAt
		}
	}
	// No claim of run is older than the run itself (its id's time, less
	// claimSkew) or than its last release: a claimed_at before either is
	// moved up to it, so a forged one cannot reach a merge of an earlier
	// run's or an earlier claim's.
	floor := claimFloor(run, released)
	var at time.Time
	var resumed []resumeRef
	for _, cm := range comments {
		if strings.HasPrefix(cm.Text, prefix) && !cm.CreatedAt.IsZero() && !cm.CreatedAt.Before(released) && claimCounts(cm) {
			claimed := flooredClaimTime(cm, floor)
			t := cm.CreatedAt
			if !bounded {
				t = claimed
			}
			if !t.IsZero() && (at.IsZero() || t.Before(at)) {
				at = t
			}
			if _, f := eventFields(cm.Text); !noRun(f["resumed"]) && f["resumed"] != run {
				resumed = append(resumed, resumeRef{f["resumed"], claimed, cm.CreatedAt})
			}
		}
	}
	if at.IsZero() {
		return released, resumed
	}
	return at, resumed
}

// resumedClaimedAt is when run's claim was made, counting the claims it
// resumed: a claim --resume by a new run writes its own bops:claimed comment
// at the resume, carrying resumed=<old run>, but the work it holds began with
// that run's claim. So the earliest of runClaimedAt of run and of each run
// its counted claimed comments name as resumed, followed down a chain of
// resumes. Zero when run's own time is unknown.
//
// resumed= is ledger text anyone can write, and so is a claimed comment of
// the run it names, claimed_at= included. So a resumed run is timed only by
// runClaim as it stood at the resume, in two windows (bops-lik6): from the
// created_at of its claimed comments written by the created_at of the comment
// that names it, and of its released comments written before that comment's
// claim time (commentClaimTime, floored as runClaimedAt floors it, so a
// release written after a resume that sync repaired late is not counted).
// created_at is the writing machine's clock, not comment text, but whoever
// can push the ledger can backdate it: a forged chain then reaches back as
// far as a backdated comment, and no further than the forger's own
// comments. That can only keep claims, never release one. A later release
// of the resumed run does not hide the claim it had when it was resumed. A
// resumed run with no such comment adds nothing, so the claim is timed as
// if it named none.
//
// The claim window allows claimSkew of slack (bops-hqxc): a resume moves a
// hold to another machine, whose created_at clock may run behind the old
// one's, so the resumed run's claimed comments count up to claimSkew after
// the naming comment's created_at, at each hop of a chain. A forged chain so
// reaches claimSkew further per hop, which still only keeps claims. The release window takes no slack.
// A claimed comment of the resumed run that sync repaired
// late is timed by the repair, its claimed_at= unread for its own time,
// though its claim time is the release cutoff for the run that comment names
// in turn.
//
// A run named more than once is timed once for each cutoff: one reference
// that finds nothing does not hide another with a wider window. Distinct
// cutoffs are ledger text too, so the walk times at most resumeWalkBudget
// runs, whatever the bead's comment count; past that the time is unknown
// (zero), which keeps the claim.
func resumedClaimedAt(comments []bdComment, run string) time.Time {
	return resumedClaimedAtWithin(comments, run, resumeWalkBudget)
}

// resumeWalkBudget is how many resumed runs (one per run and cutoff)
// resumedClaimedAt times. Real resume chains are short; a constant, not the
// comment count, keeps a bead with tens of thousands of comments from making
// the walk quadratic.
const resumeWalkBudget = 64

// resumedClaimedAtWithin is resumedClaimedAt timing at most budget resumed
// runs (one per run and cutoff), zero past it. A reference is checked when
// it is queued, so the queue holds at most budget of them.
func resumedClaimedAtWithin(comments []bdComment, run string, budget int) time.Time {
	at, refs := runClaimedAt(comments, run)
	if at.IsZero() {
		return at
	}
	// Keyed by the cutoff's second, as runClaim reads it, and by Unix
	// seconds, not UnixNano, which wraps every 2^64 ns: a claimed_at= can
	// name any year.
	type cut struct {
		run          string
		sec, created int64
	}
	seen := map[cut]bool{}
	var todo []resumeRef
	queue := func(refs []resumeRef) bool {
		for _, ref := range refs {
			key := cut{ref.run, ref.at.Truncate(time.Second).Unix(), ref.created.Truncate(time.Second).Unix()}
			if ref.run == run || seen[key] {
				continue
			}
			if len(seen) >= budget {
				return false
			}
			seen[key] = true
			todo = append(todo, ref)
		}
		return true
	}
	if !queue(refs) {
		return time.Time{}
	}
	for len(todo) > 0 {
		ref := todo[0]
		todo = todo[1:]
		t, resumed := runClaim(comments, ref.run, true, ref.created.Add(claimSkew), ref.at)
		// The slack only adds claims: the strict window's time, when earlier
		// (its last release, where it counted no claim), still counts.
		if strict, _ := runClaim(comments, ref.run, true, ref.created, ref.at); !strict.IsZero() && (t.IsZero() || strict.Before(t)) {
			t = strict
		}
		if t.IsZero() {
			continue
		}
		if t.Before(at) {
			at = t
		}
		if !queue(resumed) {
			return time.Time{}
		}
	}
	return at
}

// claimFloor is the earliest a claim of run can have been made: its last
// release (zero for none), or the run's own start, its id's time less
// claimSkew, when that is later. A run id not shaped as bops writes them
// gives no start.
func claimFloor(run string, released time.Time) time.Time {
	if born, ok := runstate.IDTime(run); ok && born.Add(-claimSkew).After(released) {
		return born.Add(-claimSkew)
	}
	return released
}

// flooredClaimTime is commentClaimTime of cm, moved up to floor (but never
// past cm's own created_at), so a claimed_at anyone can write never times a
// claim before its run began or its last release.
func flooredClaimTime(cm bdComment, floor time.Time) time.Time {
	t := commentClaimTime(cm)
	if t.Before(floor) {
		t = floor
		if cm.CreatedAt.Before(t) {
			t = cm.CreatedAt
		}
	}
	return t
}

// claimedAtKey is the bops:claimed field that carries a claim's own time
// when sync wrote its comment late (claimedAtExtra).
const claimedAtKey = "claimed_at="

// commentClaimTime is when the claim cm records was made: the claimed_at=
// that ends its first line (claimedAtExtra writes it last; one earlier on
// the line may be actor= text, which is free) when that reads as RFC3339,
// is not the zero time (which callers read as no time) and is not after
// cm's created_at, else its created_at. The field is ledger text anyone can
// write, so it may only move the claim earlier than the comment that
// records it: one later than created_at is ignored, which also rules out
// one in the future of a comment whose created_at is not.
func commentClaimTime(cm bdComment) time.Time {
	first, _, _ := strings.Cut(cm.Text, "\n")
	fields := strings.Fields(first)
	if len(fields) == 0 {
		return cm.CreatedAt
	}
	stamp, ok := strings.CutPrefix(fields[len(fields)-1], claimedAtKey)
	if !ok || stamp == "" {
		return cm.CreatedAt
	}
	t, err := time.Parse(time.RFC3339, stamp)
	if err != nil || t.IsZero() || t.After(cm.CreatedAt) {
		return cm.CreatedAt
	}
	return t.UTC()
}

// unansweredAs is the start of the evidence a search that found nothing
// because of err leaves.
func unansweredAs(err error) string {
	if errors.Is(err, forge.ErrCannotSearch) {
		return "forge cannot search, so kept: "
	}
	return "forge unanswered, so kept: "
}

// titleNamesBead reports whether a merge request title carries id itself,
// whole and bounded by the ends or by a character that is not a letter or
// digit, so a child's id (x-7.2.1) carries it too. Unlike a branch, a title
// does not name a bead by its epic's or a sibling's id (x-7, x-7.1 for
// x-7.2): that is the other bead's merge request. A bare suffix ("260") is
// not enough either: prose is full of numbers.
func titleNamesBead(title, id string) bool {
	t, i := strings.ToLower(title), strings.ToLower(id)
	for from := 0; ; {
		k := strings.Index(t[from:], i)
		if k < 0 {
			return false
		}
		k += from
		if !alnumAt(t, k-1) && !alnumAt(t, k+len(i)) {
			return true
		}
		from = k + 1
	}
}

// titleNamesOwn is titleNamesBead without a child's id: id followed by a dot
// and a digit (x-7.1 for x-7) does not count.
func titleNamesOwn(title, id string) bool {
	t, i := strings.ToLower(title), strings.ToLower(id)
	for from := 0; ; {
		k := strings.Index(t[from:], i)
		if k < 0 {
			return false
		}
		k += from
		end := k + len(i)
		child := end+1 < len(t) && t[end] == '.' && t[end+1] >= '0' && t[end+1] <= '9'
		if !alnumAt(t, k-1) && !alnumAt(t, end) && !child {
			return true
		}
		from = k + 1
	}
}

// alnumAt reports whether s has an ASCII letter or digit at k.
func alnumAt(s string, k int) bool {
	if k < 0 || k >= len(s) {
		return false
	}
	c := s[k]
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// evidenceOrUnread is workEvidence with a read failure as evidence, so a bead
// that cannot be read is kept. known, when set, supplies the issue and the
// comments Stale already decoded; what it lacks is read fresh. cut reports a
// read that failed once ctx had ended: the deadline, not the ledger, stopped
// it, so the caller can say to run again rather than keep the claim.
func (e *Env) evidenceOrUnread(ctx context.Context, id string, known *StaleClaim, branches []workBranch, ownHold bool, past *closedFloor) (ev []string, cut bool) {
	var cur *ledger.Issue
	var comments []bdComment
	if known != nil {
		cur, comments = known.issue, known.comments
	}
	ev, err := e.workEvidence(ctx, id, cur, comments, branches, ownHold, past)
	if err != nil {
		return []string{"unread: " + lock.Scrub(err.Error())}, ctx.Err() != nil
	}
	return ev, false
}

// reapOne takes c over and gives it back. claim --force refuses a claim that
// was refreshed since stale read it, so a holder that came back keeps it. The
// evidence is read once more after the takeover, whose pull may bring work
// another machine recorded; if any appears, this run keeps the claim and says
// so. The takeover and release run on their own clock, which Reap checked was
// there, so the command's deadline cannot cut them apart.
//
// All three steps run under one hold of the bead's lock, so no sync or other
// bops process in this clone acts on the claim between them. The release
// deletes the claim ref only once its ledger push has landed; if the push
// fails the ref stays, marked release pending, and the next sync (or command
// on the bead) from this clone pushes and then deletes it. So no machine sees
// the ref gone while the remote ledger still shows the old holder.
func (e *Env) reapOne(ctx context.Context, c StaleClaim, d *ReapDone, warnings *[]string, fs *forgeSearch, since func() time.Time) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), takeoverClock)
	defer cancel()
	warn := func(ws []string) {
		for _, w := range ws {
			*warnings = append(*warnings, lock.ShowID(c.ID)+": "+w)
		}
	}
	// held is the instruction for a claim this run may now hold; it is given
	// only when this run's state records the hold.
	held := func() string {
		if e.Run == nil {
			return ""
		}
		if _, ok := e.Run.Held[c.ID]; !ok { // this run's own journal, not a stranded hold
			return ""
		}
		return "; this run now holds " + lock.ShowID(c.ID) + "; once decided, run `bops release " + lock.ShowID(c.ID) + " --reason abandoned` from this checkout"
	}
	var lockWarnings []string
	unlock, err := e.holdBead(rctx, "reap", c.ID, &lockWarnings)
	warn(lockWarnings)
	if err != nil {
		d.Outcome, d.Detail = OutcomeError, "takeover: "+lock.Scrub(err.Error())
		return err
	}
	defer unlock()
	// Reap reads the evidence itself once the takeover is done, so it
	// takes over through claimLocked, which leaves the handoff unread.
	// The takeover is refused if another run holds the claim by now, so
	// reap never takes over a holder it did not judge.
	cl, err := claimLocked(rctx, e, c.ID, true, &c.Run, &ClaimOut{ID: c.ID, Run: e.Run.ID, Warnings: []string{}})
	if cl != nil {
		warn(cl.Warnings)
	}
	if err != nil {
		d.Outcome, d.Detail = OutcomeError, "takeover: "+lock.Scrub(err.Error())+held()
		return err
	}
	if cl.Outcome != OutcomeClaimed {
		why := cl.Reason
		if cl.Holder != nil {
			why = strings.TrimSpace(why + " held by " + orDash(ShowActor(cl.Holder.Actor)) + " (run " + orDash(ShowRun(cl.Holder.Run)) + ")")
		}
		d.Outcome, d.Detail = cl.Outcome, "takeover: "+why
		if cl.moved {
			d.Reason = ReapMoved
			d.Detail += "; the claim changed since this run judged it stale (released, taken over or refreshed), so it was left alone; run reap --dry-run to judge it again"
		}
		return nil
	}
	pending := cl.LedgerPending || cl.RefPending
	cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), recheckClock)
	defer ccancel()
	branches, err := e.workBranches(cctx)
	if err != nil {
		d.Outcome, d.Detail = OutcomeHeld, "taken over, but branches could not be listed again: "+lock.Scrub(err.Error())+held()
		return err
	}
	// Here a read cut short by its clock keeps the claim held: the
	// takeover is done, so the run cannot just skip it.
	ev, _ := e.evidenceOrUnread(cctx, c.ID, nil, branches, false, nil)
	if len(ev) == 0 {
		// Under the bead lock, on its own clock: a merge request opened
		// since the first search keeps the claim too.
		// The claim judged is c's, not this run's takeover of it: since
		// is the earliest merge the first search counted. The listing is
		// read again too: it may be minutes old.
		fs.fresh()
		ev, _ = fs.evidence(context.WithoutCancel(ctx), c.ID, since, false)
	}
	if len(ev) > 0 {
		d.Outcome, d.Detail = OutcomeHeld, "taken over, then found work: "+strings.Join(ev, "; ")+held()
		return nil
	}
	searched := ""
	if fs.s != nil {
		searched = ", nor did the forge find an open or merged merge request naming it"
	}
	note := fmt.Sprintf("Reaped: the claim by %s (run %s) was idle %d minutes, and no needs-land label, merge request, branch or worktree of this clone carried its work%s.\n\n"+
		"NEXT: pick it up again from the bead once its bops:hold cooling-off ends; anything left in a worktree on the holder's machine is not on the remote.",
		orDash(ShowActor(c.Actor)), orDash(ShowRun(c.Run)), c.AgeMinutes, searched)
	relctx, relcancel := pushClock(ctx, releaseClock)
	defer relcancel()
	rel, err := releaseUnderLock(relctx, e, c.ID, "abandoned", note)
	if rel != nil {
		warn(rel.Warnings)
		d.Outcome, d.Detail, d.SavedTo = rel.Outcome, rel.Detail, rel.SavedTo
		if rel.Outcome == OutcomeReleased {
			// The release's own push carries the takeover's commit too, so
			// only the release decides whether anything still waits.
			pending = rel.LedgerPending || rel.RefPending
		} else {
			pending = pending || rel.LedgerPending || rel.RefPending
		}
	}
	if pending {
		d.Detail = strings.TrimSpace(d.Detail + " " + reapPending)
	}
	if err != nil || d.Outcome != OutcomeReleased {
		if d.Outcome == "" {
			d.Outcome = OutcomeError
		}
		if err != nil {
			d.Detail = strings.TrimSpace(d.Detail + " release: " + lock.Scrub(err.Error()))
		}
		d.Detail = strings.TrimPrefix(strings.TrimSpace(d.Detail+held()), "; ")
	}
	return err
}

// releaseUnderLock is ReleaseWithText under a bead lock the caller holds.
// As any release of a reason but done, it keeps the claim ref until the
// release's ledger push lands.
func releaseUnderLock(ctx context.Context, e *Env, id, reason, text string) (*ReleaseOut, error) {
	out, err := newRelease(e, id, reason, text, "")
	if err != nil {
		return nil, err
	}
	out, err = releaseLocked(ctx, e, out, text)
	out.keepText(text)
	return out, err
}

// reapPending marks a release, or takeover, whose ledger or ref write waits on
// a sync from this checkout.
const reapPending = "(pending: run bops sync from this checkout)"

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// deletedThere ends the where of a last-fetch branch its remote, listed
// live, no longer has: deleted there since the fetch.
const deletedThere = " (last fetch, deleted there since)"

// workBranch is a name that may carry a bead id, and where it was seen.
// sha is the commit a branch points at: none for a worktree's entries, nor
// for the last fetch of a remote not listed live (listWorkBranches).
type workBranch struct{ name, where, sha string }

// workBranches lists branch names on the lock remote and on origin, this
// clone's local branches, and for each worktree of this clone its branch and
// its directory name (a detached worktree has only the latter). It stops at
// the first listing that fails: reap and gc must not take a partial
// list as complete.
func (e *Env) workBranches(ctx context.Context) ([]workBranch, error) {
	out, errs := e.listWorkBranches(ctx, false, true)
	if len(errs) > 0 {
		return nil, errs[0]
	}
	return out, nil
}

// someWorkBranches is workBranches for a reader that can use a partial list:
// a listing that fails does not stop the others, and it returns what they
// found with an error for each one that failed. The local listings run
// first, so a remote that hangs until ctx's deadline cannot cut them.
func (e *Env) someWorkBranches(ctx context.Context) ([]workBranch, []error) {
	return e.listWorkBranches(ctx, true, true)
}

// localWorkBranches is someWorkBranches without the remote listings, for a
// reader that must not use the network (lock.mode none) or whose remotes did
// not answer: this clone's branches, its last fetch of other remotes, and its
// worktrees.
func (e *Env) localWorkBranches(ctx context.Context) ([]workBranch, []error) {
	return e.listWorkBranches(ctx, true, false)
}

// listWorkBranches runs the remote listings, then the local ones, stopping at
// the first that fails; with partial, it runs the local ones first, asks the
// remotes at once and does not stop. Remote names come first in its list
// either way. A partial listing without withRemotes skips the remotes.
func (e *Env) listWorkBranches(ctx context.Context, partial, withRemotes bool) ([]workBranch, []error) {
	var remote, local []workBranch
	var errs []error
	live := map[string]bool{}  // remotes whose ls-remote answered
	heads := map[string]bool{} // remote NUL branch, as ls-remote listed it
	var fetched []int          // local's last-fetch entries
	listRemotes := func() bool {
		remotes := []string{e.Lock.RemoteName()}
		if remotes[0] != "origin" {
			res, err := e.Lock.Git.Run(ctx, lock.Cmd{Args: []string{"remote"}})
			if err != nil {
				errs = append(errs, fmt.Errorf("git remote: %w", err))
				if !partial {
					return false
				}
			} else if slices.Contains(strings.Fields(res.Stdout), "origin") {
				remotes = append(remotes, "origin")
			}
		}
		type answer struct {
			res lock.Output
			err error
		}
		answers := make([]answer, len(remotes))
		ask := func(k int) {
			res, err := e.Lock.Git.Run(ctx, lock.Cmd{Args: []string{"ls-remote", "--heads", remotes[k]}})
			answers[k] = answer{res, err}
		}
		if partial {
			// Each remote is asked at once, so one that hangs until ctx's
			// deadline does not keep the other from answering.
			var wg sync.WaitGroup
			for k := range remotes {
				wg.Add(1)
				go func() {
					defer wg.Done()
					ask(k)
				}()
			}
			wg.Wait()
		}
		for k, r := range remotes {
			if !partial {
				ask(k) // in turn, so the first failure stops the rest
			}
			res, err := answers[k].res, answers[k].err
			if err != nil {
				errs = append(errs, fmt.Errorf("git ls-remote --heads %s: %w", r, err))
				if !partial {
					return false
				}
				continue
			}
			live[r] = true
			for _, line := range strings.Split(res.Stdout, "\n") {
				if f := strings.Fields(line); len(f) == 2 {
					heads[r+"\x00"+strings.TrimPrefix(f[1], "refs/heads/")] = true
					remote = append(remote, workBranch{strings.TrimPrefix(f[1], "refs/heads/"), "remote " + r, f[0]})
				}
			}
		}
		return true
	}
	listLocal := func() bool {
		res, err := e.Lock.Git.Run(ctx, lock.Cmd{Args: []string{"for-each-ref", "--format=%(objectname) %(refname)", "refs/heads", "refs/remotes"}})
		if err != nil {
			errs = append(errs, fmt.Errorf("git for-each-ref: %w", err))
			if !partial {
				return false
			}
		} else {
			for _, line := range strings.Split(res.Stdout, "\n") {
				sha, ref, ok := strings.Cut(strings.TrimSpace(line), " ")
				if !ok {
					continue
				}
				if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
					local = append(local, workBranch{name, "local", sha})
				} else if rest, ok := strings.CutPrefix(ref, "refs/remotes/"); ok {
					// Other remotes, such as a fork, as of their last fetch.
					if r, name, ok := strings.Cut(rest, "/"); ok && name != "HEAD" {
						local = append(local, workBranch{name, "remote " + r + " (last fetch)", sha})
						fetched = append(fetched, len(local)-1)
					}
				}
			}
		}
		res, err = e.Lock.Git.Run(ctx, lock.Cmd{Args: []string{"worktree", "list", "--porcelain"}})
		if err != nil {
			errs = append(errs, fmt.Errorf("git worktree list: %w", err))
			return false
		}
		path := ""
		for _, line := range strings.Split(res.Stdout, "\n") {
			switch {
			case strings.HasPrefix(line, "worktree "):
				path = strings.TrimPrefix(line, "worktree ")
				local = append(local, workBranch{filepath.Base(path), "worktree directory " + path, ""})
			case strings.HasPrefix(line, "branch "):
				// No sha: a worktree may hold uncommitted work on any commit.
				local = append(local, workBranch{strings.TrimPrefix(line, "branch refs/heads/"), "worktree " + path, ""})
			}
		}
		return true
	}
	if partial {
		listLocal()
		if withRemotes {
			listRemotes()
		}
	} else if listRemotes() {
		listLocal()
	}
	// A last fetch of a remote listed live is behind that listing, so its
	// sha can only be older work, and one of a branch that listing lacks was
	// deleted there since; another remote's may have moved on since, so it
	// carries none.
	for _, k := range fetched {
		r := strings.TrimSuffix(strings.TrimPrefix(local[k].where, "remote "), " (last fetch)")
		switch {
		case !live[r]:
			local[k].sha = ""
		case !heads[r+"\x00"+local[k].name]:
			local[k].where = "remote " + r + deletedThere
		}
	}
	return append(remote, local...), errs
}

// workEvidence lists what suggests id's work exists: a work label, a merge
// request on the bead (a landed ref, or an mrRef in its notes, description,
// acceptance criteria or comments), a hold of a
// live worktree of this clone, or a name in branches that carries the id.
// ownHold counts this run's own hold too; after reap's own takeover it must
// not, since that hold is the takeover. A nil cur or comments is read from
// bd; a non-nil one is used as given.
//
// With past set (gc, for a closed bead), only what may be newer than
// past.after, the bead's last ledger change, counts: the bead as read (its
// labels, landed refs, notes, description and acceptance criteria) was all
// written by then, so it is the closed bead's past work, and so is a comment
// created no later. A branch counts only if it carries id itself
// (namesWholeID: an epic's branch is its other children's work) and does not
// point at a commit the bead landed, when past.run is among its landing runs
// (landedAt), nor is a last fetch of a branch deleted on its remote since
// (deletedThere). A comment of unknown time, a hold, a worktree (which may hold
// uncommitted work) and any other branch still count.
func (e *Env) workEvidence(ctx context.Context, id string, cur *ledger.Issue, comments []bdComment, branches []workBranch, ownHold bool, past *closedFloor) ([]string, error) {
	var err error
	if cur == nil {
		if cur, err = e.show(ctx, id); err != nil {
			return nil, err
		}
	}
	var ev []string
	for _, l := range workLabels {
		if cur.HasLabel(l) && past == nil {
			ev = append(ev, "label "+l)
		}
	}
	landed, err := cur.Landed()
	if err != nil {
		return nil, err
	}
	for _, l := range landed {
		switch {
		case past != nil:
		case landRefKind(l.Ref) == refMR:
			ev = append(ev, "mr "+ShowRef(l.Ref))
		default:
			ev = append(ev, "landed "+ShowRef(l.Ref))
		}
	}
	if comments == nil {
		if comments, err = e.comments(ctx, id); err != nil {
			return nil, err
		}
	}
	var texts []string
	if past == nil {
		texts = []string{cur.Notes, cur.Description, cur.AcceptanceCriteria}
	}
	for _, c := range comments {
		if past == nil || c.CreatedAt.IsZero() || c.CreatedAt.After(past.after) {
			texts = append(texts, c.Text)
		}
	}
	for _, t := range texts {
		for _, m := range mrRef.FindAllStringSubmatch(t, -1) {
			ev = append(ev, "mr "+ShowRef(m[1]+m[2])) // one group matched
		}
	}
	if e.Store != nil {
		for _, h := range e.Store.Holds() {
			if h.ID == id && !h.Stranded && (ownHold || e.Run == nil || h.Run != e.Run.ID) {

				ev = append(ev, "hold of run "+orDash(ShowRun(h.Run))+" in live worktree "+h.Worktree)
			}
		}
	}
	for _, b := range branches {
		if past != nil && strings.HasSuffix(b.where, deletedThere) {
			continue
		}
		switch {
		case past == nil && BranchNamesBead(b.name, id):
		case past != nil && namesWholeID(b.name, id) && !landedAt(landed, b.sha, past.run):
		default:
			continue
		}
		ev = append(ev, "branch "+ShowBranch(b.name)+" ("+b.where+")")
	}
	slices.Sort(ev)
	return slices.Compact(ev), nil
}

// closedFloor is how gc reads a closed bead's work evidence (workEvidence's
// past): after is the bead's last ledger change, run the ref's run.
type closedFloor struct {
	after time.Time
	run   string
}

// landedAt reports whether sha, a branch's commit, is a landing of landed
// that is past work for a ref of run: a recorded sha of at least 7
// characters that is sha or a prefix of it (bops land records a full or
// abbreviated sha), on a bead run itself landed. A run that never landed the
// bead holds a newer claim (a reopened bead's), whose work may resume on a
// landed commit, so none counts as past for it.
func landedAt(landed []ledger.Landed, sha, run string) bool {
	if sha == "" || run == "" || !slices.ContainsFunc(landed, func(l ledger.Landed) bool { return l.Run == run }) {
		return false
	}
	for _, l := range landed {
		if len(l.SHA) >= 7 && strings.HasPrefix(strings.ToLower(sha), strings.ToLower(l.SHA)) {
			return true
		}
	}
	return false
}

// BranchNamesBead reports whether a branch or directory name carries a bead
// id, or the id of one of its parents (a child's work may sit on its epic's
// branch): the whole id, or its part after the prefix with or without dots,
// as a token bounded by the ends or one of / - _ . It errs towards a match: a
// false match keeps a claim, a missed one could release work. A short number
// after the prefix (the 12 of bops-12) with a '.' on both sides does not count
// alone: that is a version (foo-1.12.0), and would keep its claim forever.
// Bounded otherwise (fix/12, 12-login, release-12, fix/12.wip) it still
// counts, and so does a child's dotted part (12.3).
func BranchNamesBead(branch, id string) bool {
	b := strings.ToLower(branch)
	for i := strings.ToLower(id); i != ""; {
		if tokenIn(b, i) {
			return true
		}
		if k := strings.LastIndex(i, "-"); k >= 0 && k < len(i)-1 {
			suffix := i[k+1:]
			version := !suffixAlone(suffix) && !strings.Contains(suffix, ".")
			if tokenBy(b, suffix, version) || tokenBy(b, strings.ReplaceAll(suffix, ".", ""), version) {
				return true
			}
		}
		dot := strings.LastIndex(i, ".")
		if dot <= strings.LastIndex(i, "-") {
			break
		}
		i = i[:dot] // the parent
	}
	return false
}

// suffixAlone reports whether an id's part after its prefix is distinctive
// enough to name the bead even between dots: it has a letter, or a run of
// three digits.
func suffixAlone(s string) bool {
	run := 0
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z':
			return true
		case c >= '0' && c <= '9':
			if run++; run >= 3 {
				return true
			}
		default:
			run = 0
		}
	}
	return false
}

// tokenBy is tokenIn, but with notVersion an occurrence with a '.' on both
// sides does not count.
func tokenBy(s, tok string, notVersion bool) bool {
	for from := 0; ; {
		k := strings.Index(s[from:], tok)
		if k < 0 {
			return false
		}
		k += from
		end := k + len(tok)
		if config.Bounded(s, k, end) && !(notVersion && k > 0 && end < len(s) && s[k-1] == '.' && s[end] == '.') {
			return true
		}
		from = k + 1
	}
}

// tokenIn reports whether tok occurs in s bounded by the start, the end or
// one of config.IDBounds on each side. branch_pattern must carry <id> so
// bounded, so a branch it names is found here.
func tokenIn(s, tok string) bool {
	for from := 0; ; {
		k := strings.Index(s[from:], tok)
		if k < 0 {
			return false
		}
		k += from
		if config.Bounded(s, k, k+len(tok)) {
			return true
		}
		from = k + 1
	}
}
