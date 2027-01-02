package intent

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// maxNextClaims bounds how many candidates claim --next tries. Each lost try
// costs a push, and next has already dropped the beads whose refs are held,
// so more than a few losses in a row means something else is wrong.
const maxNextClaims = 5

// nextBeadWait is how long claim --next waits for a bead another bops process
// on this machine is working on before it moves on: there are other
// candidates, so a long wait only spends the budget.
const nextBeadWait = 2 * time.Second

// nextClaimReserve is the budget a candidate after the first must have left:
// a winning claim still pushes, pulls, writes the ledger and pushes again, and
// one cut short leaves ledger_pending behind.
const nextClaimReserve = 30 * time.Second

// allCandidates asks next for every candidate.
const allCandidates = 1 << 20

// ClaimSkip is one candidate claim --next tried and did not get.
type ClaimSkip struct {
	ID      string  `json:"id"`
	Outcome string  `json:"outcome"`
	Holder  *Holder `json:"holder,omitempty"`
	Reason  string  `json:"reason,omitempty"`
	Code    string  `json:"code,omitempty"`
	// RefPending: a claim given back after the pull left its ref; sync deletes it.
	RefPending bool `json:"ref_pending,omitempty"`
}

// ClaimNext claims a workable bead from next's list. Priority order is kept,
// but each run of candidates next ranks alike (spread) is rotated by a
// per-run seed, so runs racing for beads start at different ones rather than all
// at next's first. A candidate lost or refused, busy in another bops process
// here (ref_contention), or gone from the ledger is listed in skipped and the
// next one is tried, up to maxNextClaims and while nextClaimReserve of the
// budget is left (checked before every try, the first included). A lost race
// means the list is stale, so next is run again (a fresh fetch of the claim
// refs) before the next try, while twice nextClaimReserve is left. An unreachable remote, refused credentials or
// any other failure stops the walk, since the next candidate would meet it
// too. A run that already holds a bead is refused before anything is tried.
//
//	next --> claim c1 --skip--> claim c2 ... --> claimed | held
//	  |          |   \--lost--> next again --> claim c2'
//	  |          |                          \--> refused (tries or budget spent; next_candidate)
//	refused    error (stops)
//	(none workable)
func ClaimNext(ctx context.Context, env *Env) (*ClaimOut, error) {
	if err := env.claimIdentity(); err != nil {
		return (&ClaimOut{Run: env.Run.ID, Warnings: []string{}}).fail(err)
	}
	// A retry whose first reply was lost must not take a second bead, and a
	// run shared with an orchestrator must not be handed a bead another agent
	// works: a run that already holds any bead is refused, naming them.
	held := make([]string, 0, len(env.Run.Held))
	badHolds := []string{} // a hold whose id fails lock.ValidateID is skipped, as sync skips it
	var badIDs []string
	for id, h := range env.Run.Held {
		switch {
		case h.Given(): // released, waiting on its push or ref delete
		case lock.ValidateID(id) != nil:
			badHolds = append(badHolds, env.invalidHoldSkipped(id))
			badIDs = append(badIDs, id)
		default:
			held = append(held, id)
		}
	}
	slices.Sort(badHolds)
	// The warning is marked as given, so a push this command makes does not
	// repeat it, only once it is in a result that is returned: a failed next
	// returns no warnings, and the push, if any, then still warns.
	markWarned := func() {
		for _, id := range badIDs {
			env.markInvalidHoldWarned(id)
		}
	}
	if len(held) > 0 {
		markWarned()
		slices.Sort(held)
		return &ClaimOut{Run: env.Run.ID, Outcome: OutcomeRefused, Warnings: badHolds,
			Reason: "this run already holds " + strings.Join(held, ", ") + ": work or release it, or claim by id"}, nil
	}
	n, err := Next(ctx, env, env.claimNextOpts(allCandidates))
	if err != nil {
		return nil, err
	}
	markWarned()
	seed := env.claimSeed()
	seen := map[string]bool{}  // every workable bead next has listed
	tried := map[string]bool{} // every candidate tried
	var queue []string         // the candidates left to try, in order
	load := func(n *NextOut) {
		for _, c := range n.Candidates {
			if c.Workable {
				seen[c.ID] = true
			}
		}
		queue = spread(n.Candidates, tried, seed)
	}
	load(n)
	if env.BeadWait > nextBeadWait {
		saved := env.BeadWait
		env.BeadWait = nextBeadWait
		defer func() { env.BeadWait = saved }()
	}
	warnings := append(slices.Clone(badHolds), n.Warnings...)
	addWarnings := func(ws []string) {
		for _, w := range ws {
			if !slices.Contains(warnings, w) {
				warnings = append(warnings, w)
			}
		}
	}
	// refresh re-runs next after a lost race: the claim refs have moved
	// since the list was made, and walking it would lose again to every
	// bead taken meanwhile. It needs twice the reserve left and runs under a
	// deadline that keeps the reserve back, so a slow or hanging remote
	// cannot spend what a claim from the old list still needs (that claim
	// then meets the remote and says unreachable). The old list is kept when
	// next cannot answer, runs out of time, or could not read the claim refs
	// (its list would then screen out no claimed bead). With
	// --avoid-conflicts, a refresh that ran and could not read the live
	// claims, failed or ran out of time stops the walk instead (screenDown):
	// the old list does not screen the bead just lost, and the screen fails
	// closed. A refresh skipped for want of budget still walks the old list.
	screenDown := n.ScreenDown
	refresh := func() {
		dl, ok := ctx.Deadline()
		if ok && time.Until(dl) < 2*nextClaimReserve {
			return
		}
		rctx := ctx
		if ok {
			var cancel context.CancelFunc
			rctx, cancel = context.WithDeadline(ctx, dl.Add(-nextClaimReserve))
			defer cancel()
		}
		n, err := Next(rctx, env, env.claimNextOpts(allCandidates))
		if err == nil && rctx.Err() != nil {
			err = rctx.Err()
		}
		// A cancelled command is an error, not a verdict: the walk's next
		// claim meets it.
		if env.AvoidConflicts && ctx.Err() == nil && (err != nil || n.ScreenDown) {
			if err != nil {
				addWarnings([]string{"candidates not refreshed after a lost race: " + lock.Scrub(err.Error())})
			} else {
				addWarnings(n.Warnings)
			}
			screenDown, queue = true, nil
			return
		}
		if err == nil {
			for _, w := range n.Warnings {
				if strings.HasPrefix(w, warnClaimsUnread) {
					err = errors.New(w)
				}
			}
		}
		if err != nil {
			addWarnings([]string{"candidates not refreshed after a lost race: " + lock.Scrub(err.Error())})
			return
		}
		addWarnings(n.Warnings)
		load(n)
	}
	skipped := []ClaimSkip{}
	finish := func(out *ClaimOut) *ClaimOut {
		out.Warnings = warnings
		if len(skipped) > 0 {
			out.Skipped = skipped
		}
		return out
	}
	var lastErr error // a candidate's own failure
	// bdFailing: every try failed in bd, so bd is failing, not the candidates;
	// that is exit 1, not a verdict.
	bdFailing := func() bool {
		return lastErr != nil && !slices.ContainsFunc(skipped, func(s ClaimSkip) bool { return s.Outcome != OutcomeError || s.Code == lock.CodeContention })
	}
	for len(queue) > 0 {
		id := queue[0]
		stop := ""
		if len(tried) == maxNextClaims {
			stop = fmt.Sprintf("stopped after %d tries", maxNextClaims)
		} else if dl, ok := ctx.Deadline(); ok && time.Until(dl) < nextClaimReserve {
			stop = "stopped: too little of the command's budget left for a claim"
		}
		if stop != "" {
			if bdFailing() {
				return nil, lastErr
			}
			return finish(&ClaimOut{Run: env.Run.ID, Outcome: OutcomeRefused, Reason: stop + seenCount(len(seen)), NextCandidate: id}), nil
		}
		queue = queue[1:]
		tried[id] = true
		out, err := claimOne(ctx, env, id, false)
		code := lock.CodeOf(err)
		switch {
		case out == nil && !lock.RemoteDown(code):
			// The candidate itself failed (gone from the ledger, a bad id).
			skipped = append(skipped, ClaimSkip{ID: id, Outcome: OutcomeError, Reason: lock.Scrub(err.Error()), Code: code})
			lastErr = err
			continue
		case out == nil:
			return nil, err
		}
		addWarnings(out.Warnings)
		if code == lock.CodeContention {
			skipped = append(skipped, ClaimSkip{ID: id, Outcome: out.Outcome, Reason: lock.Scrub(err.Error()), Code: code})
			continue
		}
		if err != nil || !out.Negative() {
			if err == nil && (out.Outcome == OutcomeClaimed || out.Outcome == OutcomeHeld) && env.AvoidConflicts {
				// The list was screened when next ran; a run racing this
				// one may have won an overlapping bead since.
				addWarnings(env.claimOverlaps(ctx, id))
			}
			return finish(out), err
		}
		skipped = append(skipped, ClaimSkip{ID: id, Outcome: out.Outcome, Holder: out.Holder, Reason: out.Reason, RefPending: out.RefPending})
		if out.Outcome == OutcomeLost && len(tried) < maxNextClaims {
			refresh() // none after the last try: the walk stops there
		}
	}
	if bdFailing() {
		return nil, lastErr
	}
	out := &ClaimOut{Run: env.Run.ID, Outcome: OutcomeRefused}
	switch {
	case screenDown:
		out.ScreenDown = true
		out.Reason = "no candidate tried: --avoid-conflicts could not read live claims, so it fails closed (see warnings)"
		if len(tried) > 0 {
			out.Reason = fmt.Sprintf("stopped after %d tries: --avoid-conflicts could not read live claims on the refresh, so it fails closed (see warnings)", len(tried))
		}
	case len(seen) == 0:
		out.Reason = "no workable bead: next lists none"
	case len(tried) == len(seen):
		out.Reason = fmt.Sprintf("no free bead: all %d workable candidates were skipped", len(seen))
	default:
		out.Reason = fmt.Sprintf("no free bead: skipped %d of the %d workable beads seen; next no longer lists the rest as workable", len(tried), len(seen))
	}
	if env.AvoidConflicts && !screenDown && (len(seen) == 0 || len(tried) < len(seen)) {
		out.Reason += avoidConflictsHint
	}
	return finish(out), nil
}

// avoidConflictsHint ends a claim --next refusal that the conflict screen may
// explain: with a large enough --n, next names each overlap in why_not.
const avoidConflictsHint = " (--avoid-conflicts may have left some out: bops next --avoid-conflicts --include-unworkable, with --n above the ready count, says why)"

// seenCount ends a refusal that stopped early with how many workable beads
// next listed across the walk, so a caller can tell a crowded queue from an
// empty one.
func seenCount(n int) string {
	if n == 1 {
		return " (1 workable bead seen)"
	}
	return fmt.Sprintf(" (%d workable beads seen)", n)
}

// claimSeed is ClaimSeed's, or one derived from the run id: fixed for a
// run, different between runs.
func (e *Env) claimSeed() uint64 {
	if e.ClaimSeed != nil {
		return e.ClaimSeed()
	}
	h := fnv.New64a()
	h.Write([]byte(e.Run.ID))
	return h.Sum64()
}

// spread is claim --next's order for next's workable candidates not in skip.
// A tier is a run of candidates with the same priority and the same answer to
// whether their parent has work in progress, next's first two sort keys.
// Tiers keep next's order between them, and each tier is rotated to start at
// seed modulo its size, so runs with different seeds start at different beads
// while no lower-priority bead, nor one outside a started epic, comes first.
// Within a tier, next's oldest-first order is what the rotation gives up.
func spread(cs []Candidate, skip map[string]bool, seed uint64) []string {
	var ws []Candidate
	for _, c := range cs {
		if c.Workable && !skip[c.ID] {
			ws = append(ws, c)
		}
	}
	out := make([]string, 0, len(ws))
	for i := 0; i < len(ws); {
		j := i + 1
		for j < len(ws) && ws[j].Priority == ws[i].Priority && ws[j].active == ws[i].active {
			j++
		}
		k := i + int(seed%uint64(j-i))
		for _, c := range ws[k:j] {
			out = append(out, c.ID)
		}
		for _, c := range ws[i:k] {
			out = append(out, c.ID)
		}
		i = j
	}
	return out
}

// claimNextOpts is how claim's callers ask next for n candidates: with
// AvoidConflicts, screened against live claims only, since a claim takes one
// bead and candidates need not screen each other.
func (e *Env) claimNextOpts(n int) NextOpts {
	return NextOpts{N: n, AvoidConflicts: e.AvoidConflicts, claimsOnly: true, noHistory: true}
}

// nextCandidate is the first workable bead next offers that is not in skip,
// or "" when there is none or next cannot answer (a warning says why). Next's
// own warnings, such as a failed fetch, are passed on. screenDown is next's
// screen_down: with --avoid-conflicts the screen failed closed, so none is
// named.
func (e *Env) nextCandidate(ctx context.Context, skip map[string]bool, warnings *[]string) (id string, screenDown bool) {
	n, err := Next(ctx, e, e.claimNextOpts(len(skip)+1))
	if err != nil {
		*warnings = append(*warnings, "next candidate not found: "+lock.Scrub(err.Error()))
		return "", false
	}
	for _, w := range n.Warnings {
		if !slices.Contains(*warnings, w) {
			*warnings = append(*warnings, w)
		}
	}
	for _, c := range n.Candidates {
		if c.Workable && !skip[c.ID] {
			return c.ID, false
		}
	}
	return "", n.ScreenDown
}
