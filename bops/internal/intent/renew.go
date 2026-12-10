package intent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// OutcomeRenewed is a renew of one claim that refreshed its ref.
const OutcomeRenewed = "renewed"

// RenewBead is what renew did for one bead.
type RenewBead struct {
	ID      string  `json:"id"`
	Outcome string  `json:"outcome"` // renewed | lost | refused | unreachable | error
	Reason  string  `json:"reason,omitempty"`
	Code    string  `json:"code,omitempty"`
	Holder  *Holder `json:"holder,omitempty"`
	// Next says what to do instead, on a bead refused because the ledger
	// shows it closed.
	Next string `json:"next,omitempty"`
}

// RenewOut is the `renew` output.
type RenewOut struct {
	Beads    []RenewBead `json:"beads"`
	Warnings []string    `json:"warnings"`
}

// Negative reports a bead this run does not hold, or no longer holds.
func (o *RenewOut) Negative() bool {
	if o == nil {
		return false
	}
	for _, b := range o.Beads {
		if negative(b.Outcome) {
			return true
		}
	}
	return false
}

// CodeLegacyHold marks a renew refused because the hold predates the claim
// lock: the bead is still held, but it has no ref to renew.
const CodeLegacyHold = "legacy_hold"

// Renew is a heartbeat for an orchestrator: for each bead it refreshes this
// run's claim ref, as note does, so the claim's age (stale, reap, claim
// --force) starts again, and it writes nothing to the ledger: no comment, no
// bd heartbeat. It must run as the run that claimed (the same checkout and
// BOPS_RUN). A bead this run does not hold, or an invalid id, is refused, and
// one whose ref another run has taken is lost (the hold is dropped), as for
// note. A bead whose ref could not be refreshed (offline, or another bops
// process on this machine kept the bead busy) keeps its hold and makes the
// run an error, so the caller retries; the other beads are still renewed,
// except that once the remote is unreachable, refuses the credentials or
// refuses for a lasting reason, the beads after it are not tried. A lasting
// forge refusal (a disabled or archived repository, an IP allow list) is
// outcome error, code forge_refused, which a caller stops on rather than
// retries. A bead the ledger shows closed (bd close by hand) is refused,
// with next saying what to do: a ref refreshed after the close would look
// to gc like a reopened bead's claim. One ledger read covers every bead
// (closedBeads); a bead whose read fails is a warning and is renewed. With lock.mode
// none there is no ref, a claim ages from the ledger, and renew refuses to
// run.
func Renew(ctx context.Context, env *Env, ids []string) (*RenewOut, error) {
	out := &RenewOut{Beads: []RenewBead{}, Warnings: []string{}}
	if len(ids) == 0 {
		return out, fmt.Errorf("%w: renew needs at least one bead id", ErrPrecondition)
	}
	if env.LockOff || env.Lock == nil {
		return out, fmt.Errorf("%w: renew needs the claim lock (lock.mode is none, so a claim ages from the ledger; bops note refreshes it)", ErrPrecondition)
	}
	var uniq []string
	for _, id := range ids {
		if !slices.Contains(uniq, id) {
			uniq = append(uniq, id)
		}
	}
	closed := env.closedBeads(ctx, uniq, &out.Warnings)
	env.readClaimRefs(ctx, uniq)
	defer func() { env.claimRefRead, env.claimRefErr = nil, nil }()
	var failed []error
	code := ""
	var down *RenewBead // the first bead the remote failed: unreachable, or credentials refused
	for _, id := range uniq {
		var b RenewBead
		switch err := lock.ValidateID(id); {
		case err != nil:
			// One bad id must not stop the heartbeat of the others.
			b = RenewBead{ID: id, Outcome: OutcomeRefused, Reason: lock.Scrub(err.Error()), Code: lock.CodeOf(err)}
		case down != nil:
			// The remote is down: each further bead would wait out its own
			// network timeouts and eat the command's budget for nothing.
			b = RenewBead{ID: id, Outcome: down.Outcome, Code: down.Code,
				Reason: "not tried: the remote failed for " + down.ID}
		default:
			b = env.renewOne(ctx, id, closed[id], &out.Warnings)
			if lock.RemoteDown(b.Code) {
				down = &b
			}
		}
		if b.Outcome == OutcomeUnreachable || b.Outcome == OutcomeError {
			failed = append(failed, fmt.Errorf("%s: %s", lock.ShowID(b.ID), b.Reason))
			code = worseCode(code, b.Code)
		}
		out.Beads = append(out.Beads, b)
	}
	if len(failed) > 0 {
		err := fmt.Errorf("claims not renewed: %w", errors.Join(failed...))
		if code != "" {
			return out, &lock.Error{Code: code, Err: err}
		}
		return out, err
	}
	return out, nil
}

// readClaimRefs reads the claim refs of the beads this run holds with a ref,
// in one ls-remote, so each bead's check before its push (checkHold) does not
// make its own. A read that fails because the remote is down is kept as
// claimRefErr: every bead would meet the same failure, and renew stops at the
// first. Any other failure leaves each bead to read its own.
func (e *Env) readClaimRefs(ctx context.Context, ids []string) {
	e.claimRefRead, e.claimRefErr = nil, nil
	var read []string
	for _, id := range ids {
		if lock.ValidateID(id) != nil {
			continue
		}
		if entry, ok := e.Lock.Journal.Entry(id); ok && !entry.Legacy() {
			read = append(read, id)
		}
	}
	if len(read) == 0 {
		return
	}
	live, err := e.Lock.LiveMany(ctx, read)
	if err != nil {
		if lock.RemoteDown(lock.CodeOf(err)) {
			e.claimRefErr = err
		}
		return
	}
	e.claimRefRead = live
}

// worseCode picks the code a caller should act on first: a forge refusal no
// retry fixes, then credentials, then the network, then whatever came first.
func worseCode(have, next string) string {
	rank := func(c string) int {
		switch c {
		case lock.CodeForgeRefused:
			return 4
		case lock.CodeAuth:
			return 3
		case lock.CodeUnreachable:
			return 2
		case "":
			return 0
		}
		return 1
	}
	if rank(next) > rank(have) {
		return next
	}
	return have
}

// closedBeads reads the beads of ids in one bd call and returns those the
// ledger shows closed. Invalid ids are left out; bd leaves out ids with no
// bead. If that read fails for another reason (one id bd rejects fails it
// for all), each bead is read alone, so one cannot hide another's close. A
// bead whose read fails is a warning and is not refused: renew is a
// heartbeat, so it fails open. The reads share their own clock
// (closedCheckClock), so a bd that hangs cannot eat the budget the ref
// pushes need; one that runs out of it is a warning, with no per-bead reads.
func (e *Env) closedBeads(ctx context.Context, ids []string, warnings *[]string) map[string]*ledger.Issue {
	var valid []string
	for _, id := range ids {
		if lock.ValidateID(id) == nil { // a leading '-' would be a flag
			valid = append(valid, id)
		}
	}
	if len(valid) == 0 {
		return nil
	}
	closed := map[string]*ledger.Issue{}
	keep := func(issues ...ledger.Issue) {
		for i := range issues {
			if issues[i].Status == "closed" {
				closed[issues[i].ID] = &issues[i]
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, closedCheckClock)
	defer cancel()
	issues, err := e.showMany(ctx, valid)
	switch {
	case err == nil:
		keep(issues...)
	case beadMissing(err): // none of them exists: renewOne refuses each
	case len(valid) == 1 || ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded):
		*warnings = append(*warnings, "ledger status not checked: "+lock.Scrub(err.Error()))
	default:
		for _, id := range valid {
			cur, err := e.show(ctx, id)
			if err != nil {
				if !beadMissing(err) {
					*warnings = append(*warnings, "ledger status of "+lock.ShowID(id)+" not checked: "+lock.Scrub(err.Error()))
				}
				continue
			}
			keep(*cur)
		}
	}
	return closed
}

// closedCheckClock bounds renew's ledger reads (closedBeads).
const closedCheckClock = 10 * time.Second

// showMany is show for several beads in one bd call. A bd that answers one
// bead with a bare object, as show accepts, is read too.
func (e *Env) showMany(ctx context.Context, ids []string) ([]ledger.Issue, error) {
	raw, err := e.BD.Run(ctx, append(append([]string{"show"}, ids...), "--json")...)
	if err != nil {
		return nil, err
	}
	issues, err := ledger.DecodeIssues(raw)
	if err != nil && len(ids) == 1 {
		cur, oneErr := ledger.DecodeIssue(raw)
		if oneErr != nil {
			return nil, err
		}
		return []ledger.Issue{*cur}, nil
	}
	return issues, err
}

// renewOne renews one bead under its lock. closed is the bead when the
// ledger shows it closed, or nil.
func (e *Env) renewOne(ctx context.Context, id string, closed *ledger.Issue, warnings *[]string) RenewBead {
	b := RenewBead{ID: id}
	fail := func(err error) RenewBead {
		b.Outcome, b.Reason, b.Code = OutcomeError, lock.Scrub(err.Error()), lock.CodeOf(err)
		if b.Code == lock.CodeUnreachable {
			b.Outcome = OutcomeUnreachable
		}
		return b
	}
	if err := ctx.Err(); err != nil {
		return fail(fmt.Errorf("not reached: the command's time ran out: %w", err))
	}
	unlock, held, err := e.lockHeld(ctx, "renew", id, warnings)
	if err != nil {
		return fail(err)
	}
	if !held {
		b.Outcome, b.Reason = OutcomeRefused, id+" is not held by this run"
		return b
	}
	defer unlock()
	if closed != nil {
		e.event("renew", id, "ledger_check", "closed", "", nil)
		b.Outcome, b.Reason, b.Next = OutcomeRefused, closedReason(id), closedNext(closed)
		return b
	}
	switch r := e.refreshRef(ctx, "renew", id, OutcomeRenewed, warnings); r.outcome {
	case refreshDone:
		b.Outcome = OutcomeRenewed
	case refreshLost:
		b.Outcome, b.Reason, b.Holder = OutcomeLost, id+" is no longer held by this run", r.holder
	case refreshFailed:
		return fail(r.err)
	case refreshLegacy:
		b.Outcome, b.Reason, b.Code = OutcomeRefused, id+" was claimed before the claim lock, so it has no ref to renew; bops note keeps it", CodeLegacyHold
	default: // refreshNoRef: Renew refuses lock.mode none before this
		b.Outcome, b.Reason = OutcomeRefused, id+" has no claim ref (lock.mode is none)"
	}
	return b
}
