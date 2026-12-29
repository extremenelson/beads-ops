package intent

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// Claim states of `status`.
const (
	StatusLive    = "live"    // held and touched within OlderThan
	StatusStale   = "stale"   // held and idle longer than OlderThan (what stale lists)
	StatusLanding = "landing" // done, waiting on its merge request
	StatusOrphan  = "orphan"  // a held ref older than OlderThan with no claim on the ledger
	StatusParked  = "parked"  // a held ref older than OlderThan whose blocked or deferred bead still carries its run: label
	StatusClosed  = "closed"  // a held or landing ref whose bead is closed, which gc deletes unless it finds work (not a young ref written after the close, as gc keeps it)
	StatusUnknown = "unknown" // staleness could not be judged: an unreadable or future-dated ref, a future ledger time, or unread comments
)

// StatusOpts are the arguments of `status`.
type StatusOpts struct {
	OlderThan time.Duration // idle longer than this is stale; zero means env.StaleAfter
	Mine      bool          // only claims made on this machine
	Stale     bool          // only stale, orphan, parked, closed and unknown claims
}

// StatusClaim is one claim on the board.
type StatusClaim struct {
	ID      string `json:"id"`
	Title   string `json:"title,omitempty"`
	State   string `json:"state"`
	Actor   string `json:"actor"`
	Machine string `json:"machine,omitempty"`
	Run     string `json:"run"`
	// Generation is the gen= of the row's held or landing claim ref (SPEC
	// §3.0), as claim and a lost holder report it; omitted with no such ref
	// or when the ref records none. Display only: it never decides a state.
	Generation int `json:"generation,omitempty"`
	// AgeMinutes is since the run's bops:claimed comment (its claimed_at=
	// when sync wrote it late), else the bead's
	// started_at when the bead's claim is the row's (no ref, or a run: label
	// naming the ref's run); nil when neither is known.
	AgeMinutes *int `json:"age_minutes"`
	// IdleMinutes is since LastEventAt, the age stale measures; both are nil
	// when unknown (an unreadable or future at, or a landing ref with none).
	IdleMinutes *int       `json:"idle_minutes"`
	LastEventAt *time.Time `json:"last_event_at"`
	// LastNoteMinutes is since the newest bops note by Run (by any run when
	// Run is unknown); nil when there is none.
	LastNoteMinutes *int   `json:"last_note_minutes"`
	Branch          string `json:"branch,omitempty"`
	MR              string `json:"mr,omitempty"`
	SameMachine     bool   `json:"same_machine"`
	// Source is where the claim was seen: "ref", "ledger" (no ref) or
	// "ref+ledger".
	Source string `json:"source"`
	// Touches is the paths the bead declares with touches: labels; empty for
	// a ref's bead outside the in-progress list that could not be read.
	Touches []string `json:"touches,omitempty"`
}

// StatusOut is the `status` output.
type StatusOut struct {
	Claims []StatusClaim `json:"claims"`
	// LedgerConflict is this clone's last ledger pull that stopped on a
	// merge conflict needing a person, while no later pull has succeeded;
	// every pull and push from the clone fails until it is resolved.
	LedgerConflict *LedgerConflictReport `json:"ledger_conflict,omitempty"`
	// LedgerPullFailed is this clone's last claim-path ledger pull that
	// failed (other than on a conflict), while no later pull has succeeded.
	LedgerPullFailed *PullFailureReport `json:"ledger_pull_failed,omitempty"`
	// LedgerPublish is, under lock.mode ref, how far the local ledger is
	// from its Dolt remotes: a claim's display is published by the
	// machine's next push, so ahead counts claims other machines cannot see.
	LedgerPublish *LedgerPublish `json:"ledger_publish,omitempty"`
	// ResumeHolds lists this clone's claim --resume holds that failed on
	// ledger_conflict but kept the bead (the claim's held: true), while their
	// display is owed; --mine and --stale do not filter it.
	ResumeHolds []ResumeHold `json:"resume_holds,omitempty"`
	Warnings    []string     `json:"warnings"`
	// InvalidIDs lists the claim refs and in-progress beads left off the
	// board because their id is not a valid bead id, as stale lists them, up
	// to InvalidIDsMax of each kind; --mine and --stale do not filter it. They never
	// change the exit status.
	InvalidIDs []InvalidID `json:"invalid_ids"`
	// InvalidIDsTotal counts them all, listed or not.
	InvalidIDsTotal int `json:"invalid_ids_total"`
}

// ResumeHold is one of status's resume_holds.
type ResumeHold struct {
	ID string `json:"id"`
	// Run is the run of this clone that holds the bead; Resumed is the run
	// whose ref the resume replaced.
	Run     string `json:"run"`
	Resumed string `json:"resumed"`
	// Worktree is the root of the worktree that holds the bead, which Next
	// says to run from.
	Worktree string `json:"worktree"`
	Next     string `json:"next"`
}

// resumeHolds are this clone's holds a claim --resume kept after
// ledger_conflict (runstate.Entry.Resumed), one warning each. A hold whose
// worktree is gone is left to stranded_holds (session-start, sync), and one
// whose ref refs shows landing now, or at another commit than the hold's
// (the put-back landed after all, or the bead was taken), is no claim to
// resume. Nor is one whose ref is missing from refs when fetched says they
// were fetched just now (deleted remotely: reaped, or gc'd).
func (e *Env) resumeHolds(refs map[string]lock.Ref, fetched bool, warnings *[]string) []ResumeHold {
	var out []ResumeHold
	for _, h := range e.holds() {
		if h.Entry.Resumed == "" || !h.Entry.LedgerPending || h.Entry.Given() || h.Stranded {
			continue
		}
		r, ok := refs[h.ID]
		if ok && (r.State == lock.StateLanding || r.SHA != "" && r.SHA != h.Entry.SHA) {
			continue // landed since, or no longer this hold's ref: sync reports it lost
		}
		if !ok && fetched && lock.ValidateID(h.ID) == nil {
			continue // deleted remotely: sync reports it lost
		}
		steps := e.invalidHoldAdvice(h.ID) // no bops command takes such an id
		if lock.ValidateID(h.ID) == nil {
			steps = resumeHoldSteps(lock.ShowID(h.ID))
		}
		out = append(out, ResumeHold{ID: h.ID, Run: h.Run, Resumed: h.Entry.Resumed, Worktree: h.Worktree, Next: steps})
		*warnings = append(*warnings, lock.ShowID(h.ID)+": held by run "+ShowRun(h.Run)+" after a claim --resume that failed on ledger_conflict; "+steps)
	}
	return out
}

// Status lists every claim, from the claim refs and the ledger joined, with
// its holder, machine, run, ages, branch and merge request. It never writes.
//
// A bead is on the board when it has a claim ref or is in progress on the
// ledger with an assignee, a run: label or bops:landing. The ref, when there
// is one, decides the state: landing for a landing ref; unknown for a ref
// whose state is unreadable (never stale, as for stale and claim --force);
// for a held ref, unknown when its at is unreadable or in the future (never
// stale either), else stale when its at is older than OlderThan and orphan when
// its bead has no claim by the ref's run or actor (a younger one is live,
// usually a claim whose ledger write is pending). A bead with no ref is
// landing with bops:landing, else aged from the ledger as stale ages it,
// unknown when its ledger time is in the future, and unknown when that age is
// past OlderThan but its comments could not be read. The beads of refs
// outside the in-progress list are read showBatch to a bd call (refBeads): a
// closed bead's ref is closed, and a held ref that would be an orphan is
// parked when its blocked or deferred bead still carries the ref's run:
// label, as stale lists it (parkedClaim); such a row takes its title and
// touches from that bead, and a parked or closed one its merge request. A bead not read leaves its ref
// judged from the ref alone. Unlike stale, a mismatched stale
// ref is one orphan row, not also a stale one, and same_machine also counts
// the ref's machine. Branch and MR are inferred as claim --force's previous
// infers them; the forge is not asked, a branch listing that fails leaves
// out only its own names, and only local listings run under lock.mode none
// or when the claim ref fetch failed (statusBranches). Comments are read in
// turn until the command's deadline, which a warning reports. A failed read
// beyond the refs and the bead list leaves fields empty and adds a warning.
// A ledger pull this clone recorded as
// stuck on a merge conflict is reported in ledger_conflict and a warning.
// A ref or bead whose id is not a valid bead id is left off the board, with a
// warning, and listed under invalid_ids as stale lists it. A claim --resume
// that failed on ledger_conflict but kept the bead is listed in resume_holds.
func Status(ctx context.Context, env *Env, o StatusOpts) (*StatusOut, error) {
	if o.OlderThan == 0 {
		o.OlderThan = env.staleAfter()
	}
	out := &StatusOut{Claims: []StatusClaim{}, Warnings: []string{}, InvalidIDs: []InvalidID{}}
	out.LedgerConflict = env.ledgerConflictReport(&out.Warnings) // read from the record: status pulls nothing
	out.LedgerPullFailed = env.pullFailureReport(&out.Warnings)
	machineFileWarning(&out.Warnings)
	invalid := newCappedInvalidSet()
	refs, issues, fetched, err := env.claimSnapshot(ctx, &out.Warnings, invalid, false)
	if err != nil {
		return nil, err
	}
	out.ResumeHolds = env.resumeHolds(refs, fetched, &out.Warnings)
	out.InvalidIDs, out.InvalidIDsTotal = invalid.list(), invalid.total()
	out.LedgerPublish = env.ledgerPublish(ctx, fetched, &out.Warnings) // fetches the Dolt remote; merges nothing
	now := env.now()
	cutoff := now.Add(-o.OlderThan)
	mine := env.clonesRuns()
	machine := ""
	if env.Run != nil {
		machine = env.Run.Machine
	}

	// The branches are listed while the beads and comments are read, so a
	// remote slow to answer ls-remote does not spend the budget before them.
	// Every path below reaches waitBranches: add no early return before it.
	waitBranches := env.statusBranches(ctx, fetched)
	minutes := func(at time.Time) *int {
		if at.IsZero() || at.After(now) {
			return nil
		}
		m := int(now.Sub(at).Minutes())
		return &m
	}

	// byID is every in-progress bead, for a ref row's title and notes; only
	// one with a claim on the ledger is on the board without a ref.
	byID := map[string]*ledger.Issue{}
	ids := map[string]bool{}
	for k := range issues {
		i := &issues[k]
		byID[i.ID] = i
		if i.Assignee != "" || len(i.LabelsWithPrefix("run:")) > 0 || i.HasLabel("bops:landing") {
			ids[i.ID] = true
		}
	}
	for id, r := range refs {
		if r.State == lock.StateHeld || r.State == lock.StateLanding {
			ids[id] = true
		}
	}

	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.Strings(sorted) // warnings name beads in a stable order

	// The beads of ref rows outside the in-progress list, read showBatch to
	// a bd call, so a closed bead's ref is closed and a parked claim parked. Under
	// --mine too: another machine's ref can still be this machine's by a
	// bops:claimed comment, and the call costs no more for it.
	var refOnly []string
	for _, id := range sorted {
		if r, ok := refs[id]; ok && byID[id] == nil && (r.State == lock.StateHeld || r.State == lock.StateLanding) {
			refOnly = append(refOnly, id)
		}
	}
	refBeads := env.refBeads(ctx, refOnly, &out.Warnings)

	var rows []statusRow
	for _, id := range sorted {
		w := statusRow{i: byID[id], bead: refBeads[id], gcCutoff: now.Add(-env.staleAfter())}
		if w.i == nil && w.bead != nil && w.bead.Status == "in_progress" {
			w.i, w.bead = w.bead, nil // claimed since the bead list: judged as in progress
		}
		w.r, w.refPresent = refs[id]
		w.hasRef = w.refPresent && (w.r.State == lock.StateHeld || w.r.State == lock.StateLanding)
		c := StatusClaim{ID: id, Source: "ledger"}
		if i := w.i; i != nil {
			c.Title, c.Actor, c.Touches = i.Title, i.Assignee, touches(i)
			c.Run = ledgerRun(i, nil, now) // as stale and reap report it, in any label order; set again with the comments below
		} else if b := w.bead; b != nil {
			c.Title, c.Touches = b.Title, touches(b)
		}
		if w.refPresent {
			c.Source = "ref+ledger"
			if w.i == nil {
				c.Source = "ref"
			}
		}
		if w.hasRef {
			c.Run, c.Actor, c.Machine, c.Generation = w.r.Run, w.r.Actor, w.r.Machine, w.r.Gen
		}
		w.c = c
		// --stale needs no comments to drop a claim that is fresh without them.
		if o.Stale {
			if st, _ := w.judge(nil, false, now, cutoff); st == StatusLive || st == StatusLanding { // unknown stays: it may be stale
				continue
			}
		}
		rows = append(rows, w)
	}

	need := make([]string, len(rows))
	for k := range rows {
		need[k] = rows[k].c.ID
	}
	comments := env.statusComments(ctx, need)
	failed := []string{}
	badLanded := 0 // beads whose landed metadata did not decode: the first warns
	for _, w := range rows {
		c, i, r := w.c, w.i, w.r
		cs, read := comments.got[c.ID]
		if err, bad := comments.failed[c.ID]; bad {
			if len(failed) == 0 {
				out.Warnings = append(out.Warnings, "comments not read for "+lock.ShowID(c.ID)+": "+lock.Scrub(err.Error()))
			}
			failed = append(failed, c.ID)
		}
		if !w.hasRef && i != nil && len(i.LabelsWithPrefix("run:")) > 0 {
			c.Run = ledgerRun(i, cs, now) // with a bops:claimed comment's run first, as stale and reap
		}
		state, lastEvent := w.judge(cs, read, now, cutoff)
		c.State = state
		if !lastEvent.IsZero() {
			c.LastEventAt = &lastEvent
		}
		c.IdleMinutes = minutes(lastEvent)

		claimedMachine, claimedAt, claimFound := claimedBy(cs, c.Run)
		if c.Machine == "" {
			c.Machine = claimedMachine
		}
		// started_at is the ledger claim's, so it ages only a row of that
		// claim: no ref, or a ref whose run the bead's run: labels name.
		ledgerClaim := i
		if ledgerClaim == nil {
			ledgerClaim = w.bead
		}
		switch {
		case claimFound && claimedAt.IsZero():
			// a claim time that floored to the zero time (a claimed_at= before
			// year 1) has no age: neither started_at's nor two thousand years
		case claimFound:
			c.AgeMinutes = minutes(claimedAt)
		case ledgerClaim != nil && ledgerClaim.StartedAt != nil && (!w.hasRef || ledgerClaim.HasLabel("run:"+r.Run)):
			c.AgeMinutes = minutes(*ledgerClaim.StartedAt)
		}
		c.LastNoteMinutes = minutes(lastNoteAt(cs, c.Run))
		// With no ref, any of the claim's run: labels decides, as in stale.
		judged := []string{c.Run}
		if !w.hasRef && i != nil {
			judged = i.LabelsWithPrefix("run:")
		}
		c.SameMachine = anyRunMine(judged, mine) || (machine != "" && c.Machine == machine) ||
			runstate.IsThisMachine(c.Machine) || claimedOnThisMachine(cs, judged, machine)

		if o.Mine && !c.SameMachine {
			continue
		}
		if o.Stale && c.State != StatusStale && c.State != StatusOrphan && c.State != StatusParked && c.State != StatusClosed && c.State != StatusUnknown {
			continue
		}
		var landed []ledger.Landed
		notes := ""
		b := i
		if b == nil && (c.State == StatusParked || c.State == StatusClosed) {
			b = w.bead // the claim's own bead; an orphan's may carry an earlier claim's MR
		}
		if b != nil {
			notes = b.Notes
			var err error
			if landed, err = b.Landed(); err != nil {
				if badLanded++; badLanded == 1 {
					out.Warnings = append(out.Warnings, "landed metadata not read for "+lock.ShowID(c.ID)+": "+lock.Scrub(err.Error()))
				}
			}
		}
		c.MR = newestMR(landed, notes, cs)
		out.Claims = append(out.Claims, c)
	}
	if len(failed) > 1 {
		out.Warnings = append(out.Warnings, "comments not read for "+strconv.Itoa(len(failed)-1)+" more beads: their age, last note and machine may be missing")
	}
	if badLanded > 1 {
		out.Warnings = append(out.Warnings, "landed metadata not read for "+strconv.Itoa(badLanded-1)+" more beads: their merge request may be missing")
	}
	if comments.cut > 0 {
		out.Warnings = append(out.Warnings, "the command's time ran out before "+strconv.Itoa(comments.cut)+" beads' comments were read: their age, last note and machine may be missing, and a claim with no ref may show unknown")
	}
	branches, branchWarnings := waitBranches()
	out.Warnings = append(out.Warnings, branchWarnings...)
	for k := range out.Claims {
		out.Claims[k].Branch = pickBranch(branches, out.Claims[k].ID, "")
	}
	sort.Slice(out.Claims, func(a, b int) bool { return out.Claims[a].ID < out.Claims[b].ID })
	return out, nil
}

// claimedBy is the machine and time of run's newest bops:claimed comment
// (the claim's, from a claimed_at= a late repair wrote, never before the
// run began: flooredClaimTime);
// none for no run (see noRun). found says a claimed comment was read, apart
// from at: a claimed_at= before year 1 floors at to the zero time, which is
// no age, not a missing claim.
func claimedBy(comments []bdComment, run string) (machine string, at time.Time, found bool) {
	if noRun(run) {
		return "", time.Time{}, false
	}
	prefix := "bops:claimed run=" + run + " "
	var newest time.Time
	for _, c := range comments {
		if !strings.HasPrefix(c.Text, prefix) {
			continue
		}
		if !newest.IsZero() && c.CreatedAt.Before(newest) {
			continue
		}
		found = true
		newest, at, machine = c.CreatedAt, flooredClaimTime(c, claimFloor(run, time.Time{})), ""
		for _, f := range strings.Fields(strings.SplitN(c.Text, "\n", 2)[0]) {
			if v, ok := strings.CutPrefix(f, "machine="); ok {
				machine = v
			}
		}
	}
	return machine, at, found
}

// lastNoteAt is when the newest bops note by run was written, or by any run
// when run names none (see noRun).
func lastNoteAt(comments []bdComment, run string) time.Time {
	var at time.Time
	for _, c := range comments {
		if strings.HasPrefix(c.Text, notePrefix) && (noRun(run) || noteRun(c.Text) == run) && c.CreatedAt.After(at) {
			at = c.CreatedAt
		}
	}
	return at
}

// statusRow is one bead on the board while status judges it.
type statusRow struct {
	c StatusClaim
	i *ledger.Issue // the bead, when it is in progress
	// bead is a ref row's bead outside the in-progress list, as refBeads read
	// it; nil when it is in progress, missing or not read.
	bead       *ledger.Issue
	r          lock.Ref
	refPresent bool
	hasRef     bool // a held or landing ref
	// gcCutoff is now less stale_minutes, the window gc keeps a closed
	// bead's young ref by, whatever --older-than says.
	gcCutoff time.Time
}

// judge is the row's state, as stale judges it, and its last sign of life
// (zero while unknown). A ref, when there is one, decides; the bops:landing
// label only for a bead with no ref.
func (w *statusRow) judge(comments []bdComment, commentsOK bool, now, cutoff time.Time) (string, time.Time) {
	i, r := w.i, w.r
	switch {
	case w.hasRef && w.bead != nil && w.bead.Status == "closed":
		// As gc judges a closed bead's ref (gcVerdict): one whose at is
		// unreadable is checked by hand, and a young one written after the
		// bead's last ledger change may be a reopened bead's claim whose
		// ledger write is pending. Only the rest are gc's to delete.
		switch {
		case r.At.IsZero() || r.Anomalous(now):
			return StatusUnknown, time.Time{}
		case r.At.After(w.gcCutoff) && r.At.After(w.bead.UpdatedAt.Add(-gcSkew)):
			if r.State == lock.StateLanding {
				return StatusLanding, r.At // a landing closed soon after: no claim, but gc keeps its ref
			}
			return StatusLive, r.At
		}
		return StatusClosed, r.At // gc deletes it, unless it finds work (a reopened bead's claim)
	case w.hasRef && r.State == lock.StateLanding:
		return StatusLanding, r.At
	case !w.refPresent && i != nil && i.HasLabel("bops:landing"):
		return StatusLanding, ledgerActivity(i, comments)
	case w.refPresent && !w.hasRef:
		return StatusUnknown, time.Time{} // an unreadable ref is never stale, and claim --force refuses it
	case w.hasRef && (r.At.IsZero() || r.Anomalous(now)):
		return StatusUnknown, time.Time{} // an unreadable or future at is never stale, and claim --force refuses it
	case w.hasRef:
		stale := !r.At.After(cutoff)
		if i == nil || !holdsClaim(i, r) {
			switch {
			case stale && w.bead != nil && parkedClaim(w.bead, r): // a held bead a person parked, as stale lists it
				return StatusParked, r.At
			case stale:
				return StatusOrphan, r.At
			}
			return StatusLive, r.At // probably a claim whose ledger write is pending
		}
		if stale {
			return StatusStale, r.At
		}
		return StatusLive, r.At
	}
	last := ledgerActivity(i, comments)
	switch {
	case (lock.Message{At: last}).Anomalous(now):
		return StatusUnknown, time.Time{} // a ledger time ahead of this clock, as for a ref's at
	case last.After(cutoff):
		return StatusLive, last // a comment can only make it fresher
	case !commentsOK:
		return StatusUnknown, last // a bops: comment we could not read may be newer
	}
	return StatusStale, last
}

// refBeads reads the beads of ids, ref rows with no in-progress bead, in a
// bounded number of bd calls (readBeads, showBatch to a call), so status
// judges each from its bead's status. A bead missing from an answer is not
// on the ledger, and its ref is judged from the ref alone. The reads share
// their own clock (closedCheckClock), so a bd that hangs cannot use the
// comments' budget. A bead not read leaves its ref judged from the ref
// alone, with one warning for them all.
func (e *Env) refBeads(ctx context.Context, ids []string, warnings *[]string) map[string]*ledger.Issue {
	if len(ids) == 0 {
		return map[string]*ledger.Issue{}
	}
	ctx, cancel := context.WithTimeout(ctx, closedCheckClock)
	defer cancel()
	got := e.readBeads(ctx, ids)
	unread := len(got.failed) + len(got.cut)
	if unread > 0 {
		var why []string
		for _, id := range ids {
			if err, bad := got.failed[id]; bad {
				why = append(why, lock.Scrub(err.Error()))
				break
			}
		}
		if len(got.cut) > 0 {
			why = append(why, strconv.Itoa(len(got.cut))+" not read before the time for reading them ran out")
		}
		*warnings = append(*warnings, "beads of "+strconv.Itoa(unread)+" claim refs not read, so each is judged from its ref alone: a closed bead's ref may show as landing or orphan, and a parked (blocked or deferred) claim as orphan: "+strings.Join(why, "; "))
	}
	return got.issues
}

// commentReads is what statusComments read: each bead's comments, each
// failed read, and how many reads the command's deadline stopped.
type commentReads struct {
	got    map[string][]bdComment
	failed map[string]error
	cut    int
}

// statusComments reads the comments of ids in turn: an embedded Dolt ledger
// serves one bd at a time, so reading them at once is no faster. Once ctx is
// done no more reads start: those, and one the deadline stopped mid-way, are
// counted in cut rather than failed, so the board can say its time ran out.
func (e *Env) statusComments(ctx context.Context, ids []string) commentReads {
	out := commentReads{got: map[string][]bdComment{}, failed: map[string]error{}}
	for _, id := range ids {
		if ctx.Err() != nil {
			out.cut++
			continue
		}
		cs, err := e.comments(ctx, id)
		switch {
		case err == nil:
			out.got[id] = cs
		case ctx.Err() != nil:
			out.cut++
		default:
			out.failed[id] = err
		}
	}
	return out
}

// statusBranches starts status's branch listing and returns a wait for it,
// with a warning for each listing that failed. A failed listing leaves out
// only its own names. The local listings need no network, so they run under
// lock.mode none, and when the claim-ref fetch failed, whose remotes are not
// asked, as they would not answer ls-remote either.
func (e *Env) statusBranches(ctx context.Context, fetched bool) func() ([]workBranch, []string) {
	if e.Lock == nil {
		return func() ([]workBranch, []string) { return nil, nil }
	}
	var branches []workBranch
	var warnings []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		var errs []error
		switch {
		case e.LockOff:
			branches, errs = e.localWorkBranches(ctx)
		case !fetched:
			warnings = append(warnings, "remote branches not read: the lock remote did not answer the fetch")
			branches, errs = e.localWorkBranches(ctx)
		default:
			branches, errs = e.someWorkBranches(ctx)
		}
		for _, err := range errs {
			warnings = append(warnings, "branches not read: "+lock.Scrub(err.Error()))
		}
	}()
	return func() ([]workBranch, []string) {
		<-done
		return branches, warnings
	}
}
