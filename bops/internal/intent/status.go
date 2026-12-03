package intent

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// Claim states of `status`.
const (
	StatusLive    = "live"    // held and touched within OlderThan
	StatusStale   = "stale"   // held and idle longer than OlderThan (what stale lists)
	StatusLanding = "landing" // done, waiting on its merge request
	StatusOrphan  = "orphan"  // a held ref older than OlderThan with no claim on the ledger
	StatusParked  = "parked"  // a held ref older than OlderThan whose blocked or deferred bead still carries its claim
	StatusUnknown = "unknown" // staleness could not be judged: an unreadable ref, or unread comments
)

// StatusOpts are the arguments of `status`.
type StatusOpts struct {
	OlderThan time.Duration // idle longer than this is stale; zero means env.StaleAfter
	Mine      bool          // only claims made on this machine
	Stale     bool          // only stale, orphan, parked and unknown claims
}

// StatusClaim is one claim on the board.
type StatusClaim struct {
	ID      string `json:"id"`
	Title   string `json:"title,omitempty"`
	State   string `json:"state"`
	Actor   string `json:"actor"`
	Machine string `json:"machine,omitempty"`
	Run     string `json:"run"`
	// AgeMinutes is since the run's bops:claimed comment, else the bead's
	// started_at; nil when neither is known.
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
	// a ref's bead outside the in-progress list.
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
	Next    string `json:"next"`
}

// resumeHolds are this clone's holds a claim --resume kept after
// ledger_conflict (runstate.Entry.Resumed), one warning each. A hold whose
// worktree is gone is left to stranded_holds (session-start, sync), and one
// whose ref refs shows landing now, or at another commit than the hold's
// (the put-back landed after all, or the bead was taken), is no claim to
// resume.
func (e *Env) resumeHolds(refs map[string]lock.Ref, warnings *[]string) []ResumeHold {
	var out []ResumeHold
	for _, h := range e.holds() {
		if h.Entry.Resumed == "" || !h.Entry.LedgerPending || h.Entry.Given() || h.Stranded {
			continue
		}
		if r, ok := refs[h.ID]; ok && (r.State == lock.StateLanding || r.SHA != "" && r.SHA != h.Entry.SHA) {
			continue // landed since, or no longer this hold's ref: sync reports it lost
		}
		steps := resumeHoldSteps(h.ID)
		out = append(out, ResumeHold{ID: h.ID, Run: h.Run, Resumed: h.Entry.Resumed, Next: steps})
		*warnings = append(*warnings, lock.ShowID(h.ID)+": held by run "+h.Run+" after a claim --resume that failed on ledger_conflict; "+steps)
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
// landing with bops:landing, else aged from the ledger as stale ages it, and
// unknown when that age is past OlderThan but its comments could not be read.
// A ref's bead outside the in-progress list (closed, blocked, deferred) is
// judged from the ref alone, except that a held ref that would be an orphan
// is read with bd show, and is parked when its bead still carries the ref's
// claim, as stale lists it (see parkedRef). Unlike stale, a mismatched stale ref is one
// orphan row, not also a stale one, and same_machine also counts the ref's
// machine. Branch and MR are inferred as claim --force's previous infers
// them; the forge is not asked, and branches are not listed when the claim
// ref fetch failed. A failed read beyond the refs and the bead list leaves
// fields empty and adds a warning. A ledger pull this clone recorded as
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
	invalid := newCappedInvalidSet()
	refs, issues, fetched, err := env.claimSnapshot(ctx, &out.Warnings, invalid)
	if err != nil {
		return nil, err
	}
	out.ResumeHolds = env.resumeHolds(refs, &out.Warnings)
	out.InvalidIDs, out.InvalidIDsTotal = invalid.list(), invalid.total()
	out.LedgerPublish = env.ledgerPublish(ctx, fetched, &out.Warnings) // fetches the Dolt remote; merges nothing
	now := env.now()
	cutoff := now.Add(-o.OlderThan)
	mine := env.clonesRuns()
	machine := ""
	if env.Run != nil {
		machine = env.Run.Machine
	}

	var branches []workBranch
	switch {
	case env.LockOff || env.Lock == nil:
	case !fetched: // the remotes will not answer ls-remote either; do not spend the budget waiting
		out.Warnings = append(out.Warnings, "branches not read: the lock remote did not answer the fetch")
	default:
		if branches, err = env.workBranches(ctx); err != nil {
			out.Warnings = append(out.Warnings, "branches not read: "+lock.Scrub(err.Error()))
		}
	}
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

	commentsFailed := 0
	reads := &parkedReads{}
	for _, id := range sorted {
		i := byID[id]
		r, refPresent := refs[id]
		hasRef := refPresent && (r.State == lock.StateHeld || r.State == lock.StateLanding)
		c := StatusClaim{ID: id, Source: "ledger"}
		if i != nil {
			c.Title, c.Actor, c.Touches = i.Title, i.Assignee, touches(i)
			c.Run = ledgerRun(i) // as stale and reap report it, in any label order
		}
		if refPresent {
			c.Source = "ref+ledger"
			if i == nil {
				c.Source = "ref"
			}
		}
		if hasRef {
			c.Run, c.Actor, c.Machine = r.Run, r.Actor, r.Machine
		}

		// A held ref with no in-progress bead is parked rather than an
		// orphan when its bead still carries the claim, as stale judges it.
		parked := false
		// --mine drops another machine's ref unread: its ref names its machine.
		otherMachine := o.Mine && r.Machine != "" && r.Machine != machine && !mine[r.Run]
		if i == nil && hasRef && !otherMachine && r.State == lock.StateHeld && !r.At.IsZero() && !r.Anomalous(now) && !r.At.After(cutoff) {
			parked = env.parkedRef(ctx, r, reads) != ""
		}

		// The state, judged as stale judges it. A ref, when there is one,
		// decides; the bops:landing label only for a bead with no ref.
		var lastEvent time.Time // zero while unknown
		judge := func(comments []bdComment, commentsOK bool) string {
			lastEvent = time.Time{}
			switch {
			case hasRef && r.State == lock.StateLanding:
				lastEvent = r.At
				return StatusLanding
			case !refPresent && i != nil && i.HasLabel("bops:landing"):
				lastEvent = ledgerActivity(i, comments)
				return StatusLanding
			case refPresent && !hasRef:
				return StatusUnknown // an unreadable ref is never stale, and claim --force refuses it
			case hasRef && (r.At.IsZero() || r.Anomalous(now)):
				return StatusUnknown // an unreadable or future at is never stale, and claim --force refuses it
			case hasRef:
				lastEvent = r.At
				stale := !r.At.After(cutoff)
				if i == nil || !(i.HasLabel("run:"+r.Run) || i.Assignee == r.Actor) {
					switch {
					case parked:
						return StatusParked
					case stale:
						return StatusOrphan
					}
					return StatusLive // probably a claim whose ledger write is pending
				}
				if stale {
					return StatusStale
				}
				return StatusLive
			}
			lastEvent = ledgerActivity(i, comments)
			switch {
			case lastEvent.After(cutoff):
				return StatusLive // a comment can only make it fresher
			case !commentsOK:
				return StatusUnknown // a bops: comment we could not read may be newer
			}
			return StatusStale
		}
		// --stale needs no comments to drop a claim that is fresh without them.
		if o.Stale {
			if st := judge(nil, false); st == StatusLive || st == StatusLanding { // unknown stays: it may be stale
				continue
			}
		}
		var comments []bdComment
		commentsOK := true
		if cs, err := env.comments(ctx, id); err != nil {
			commentsOK = false
			commentsFailed++
			if commentsFailed == 1 {
				out.Warnings = append(out.Warnings, "comments not read for "+id+": "+lock.Scrub(err.Error()))
			}
		} else {
			comments = cs
		}
		c.State = judge(comments, commentsOK)
		if !lastEvent.IsZero() {
			c.LastEventAt = &lastEvent
		}
		c.IdleMinutes = minutes(lastEvent)

		claimedMachine, claimedAt := claimedBy(comments, c.Run)
		if c.Machine == "" {
			c.Machine = claimedMachine
		}
		switch {
		case !claimedAt.IsZero():
			c.AgeMinutes = minutes(claimedAt)
		case i != nil && i.StartedAt != nil:
			c.AgeMinutes = minutes(*i.StartedAt)
		}
		c.LastNoteMinutes = minutes(lastNoteAt(comments, c.Run))
		// With no ref, any of the claim's run: labels decides, as in stale.
		judged := []string{c.Run}
		if !hasRef && i != nil {
			judged = i.LabelsWithPrefix("run:")
		}
		c.SameMachine = anyRunMine(judged, mine) || (machine != "" && c.Machine == machine) ||
			anyClaimedHere(comments, judged, machine)

		if o.Mine && !c.SameMachine {
			continue
		}
		if o.Stale && c.State != StatusStale && c.State != StatusOrphan && c.State != StatusParked && c.State != StatusUnknown {
			continue
		}
		var landed []ledger.Landed
		notes := ""
		if i != nil {
			notes = i.Notes
			if landed, err = i.Landed(); err != nil {
				out.Warnings = append(out.Warnings, "landed metadata not read for "+id+": "+lock.Scrub(err.Error()))
			}
		}
		c.MR = newestMR(landed, notes, comments)
		c.Branch = pickBranch(branches, id, "")
		out.Claims = append(out.Claims, c)
	}
	reads.warn(&out.Warnings)
	if commentsFailed > 1 {
		out.Warnings = append(out.Warnings, "comments not read for "+strconv.Itoa(commentsFailed-1)+" more beads: their age, last note and machine may be missing")
	}
	sort.Slice(out.Claims, func(a, b int) bool { return out.Claims[a].ID < out.Claims[b].ID })
	return out, nil
}

// claimedBy is the machine and time of run's newest bops:claimed comment;
// none for no run (see noRun).
func claimedBy(comments []bdComment, run string) (machine string, at time.Time) {
	if noRun(run) {
		return "", time.Time{}
	}
	prefix := "bops:claimed run=" + run + " "
	for _, c := range comments {
		if !strings.HasPrefix(c.Text, prefix) {
			continue
		}
		if !at.IsZero() && c.CreatedAt.Before(at) {
			continue
		}
		at, machine = c.CreatedAt, ""
		for _, f := range strings.Fields(strings.SplitN(c.Text, "\n", 2)[0]) {
			if v, ok := strings.CutPrefix(f, "machine="); ok {
				machine = v
			}
		}
	}
	return machine, at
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
