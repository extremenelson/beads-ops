// Package intent implements the commands in commands.json on top of a
// bdx.Runner. Every function is deterministic given the runner's replies,
// so tests drive them with bdx.Fake.
package intent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/bdx"
	"github.com/extremenelson/beads-ops/bops/internal/forge"
	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// Env is everything an intent needs besides its arguments.
type Env struct {
	BD  bdx.Runner
	Run *runstate.Run
	// Store is the clone's hold state across worktrees. Nil means only Run.
	Store HoldStore
	// Lock decides who holds a bead. Next works without it; writes need it.
	// With LockOff its journal still records holds, but no ref is read or
	// written.
	Lock *lock.Lock
	// LockOff is lock.mode none: ownership is decided by the ledger alone
	// (bd update --claim, the assignee and run: label, updated_at), with no
	// git ref and no network for locking. Only for a ledger on one machine.
	LockOff bool
	// BDActor answers the actor bd would resolve now for a write that names
	// none (--actor, BEADS_ACTOR, git user.name, $USER): the assignee of
	// `bd update --claim`. A claim by a run whose actor differs is refused
	// (claimIdentity), so bd never writes an assignee other than the one bops
	// checked and put in the claim ref. Nil, or an empty answer, skips the
	// check.
	BDActor func() string
	Now     func() time.Time
	Sleep   func(time.Duration) // injectable for the sync retry
	// BeadWait is how long a command waits for a bead another bops process on
	// this machine is working on before it answers ref_contention. sync and
	// sweep never wait; they leave such a bead for their next run (bops-yph).
	BeadWait time.Duration
	// PullReserve is how much of session-start's budget its pull must leave
	// for the rest of the document; 0 means DefaultPullReserve (bops-9rb).
	PullReserve time.Duration
	// ExtrasClock bounds what session-start reads after its sync; 0 means
	// DefaultExtrasClock (bops-ism9).
	ExtrasClock time.Duration
	// StaleAfter is how long a claim may go without a heartbeat/update
	// before `next` treats it as stale and `claim --force` may take it
	// (config stale_minutes). Default 2h.
	StaleAfter time.Duration
	// HoldFor is how long bops:hold keeps a bead out of `next` (config
	// hold_minutes). Zero means the 120 minute default.
	HoldFor time.Duration
	// BlockingLabels (config blocking_labels) keep a bead out of `next` (W15)
	// and make a plain claim refuse it.
	BlockingLabels []string
	// Command is the bops command this Env serves, for what it records.
	Command string
	// AvoidConflicts makes claim and claim --next pass next's
	// --avoid-conflicts screen: claim --next's candidates and every
	// next_candidate hint leave out beads whose touches: paths overlap a live
	// claim's, and a claim that succeeds (by id or --next) re-reads the claim
	// refs and warns on any overlap, never refusing.
	AvoidConflicts bool
	// ClaimSeed gives the seed that rotates claim --next's candidates next
	// ranks alike (same priority and started-epic standing), so runs racing
	// for beads start at different ones. Nil
	// means a seed derived from the run id; tests set it to fix the order (a
	// seed of 0 keeps next's order).
	ClaimSeed func() uint64
	// PushWarn, when set, is passed the warning this command's first ledger
	// push finds bd's dolt.auto-commit policy batch or off (warnAutoCommit),
	// for the command's result, and a reopen's warning from a release with
	// no warnings of its own to add it to (warnTo). Nil asks bd nothing.
	PushWarn func(string)
	// autoCommitRead is set once warnAutoCommit has read the policy.
	autoCommitRead bool
	// invalidHoldWarned holds the ids of the holds with an invalid id that
	// sync or the ledger push skipped (skipInvalidHolds), so a command warns
	// about each once however many pushes it makes.
	invalidHoldWarned map[string]bool
	// ledgerConflict is set once a pull in this command stopped on a merge
	// conflict that needs a person: later pulls and pushes return it.
	ledgerConflict error
	// pulls counts the ledger pulls this command made that succeeded, so a
	// caller can tell whether a push's retry merged others' writes in (sweep).
	pulls int
	// lockedBeads are the beads whose lock this command holds now (lockBead),
	// so a ledger push's check of pending releases (supersedeMootReleases)
	// does not wait on a lock this process already holds.
	lockedBeads map[string]bool
	// refCache holds the claim refs one sync has read, by bead, nil when no
	// sync is running: each settled release pushes the ledger, and that push's
	// check of every other pending hold (mootCheck) would otherwise read each
	// of their refs again (bops-h20j). A nil entry is a ref read as absent.
	// readRef fills and reads it; syncHeld drops a hold's entry once it has
	// settled it, since that is what may change the ref.
	refCache map[string]*lock.Ref
	// claimRefRead is renew's one read of its beads' claim refs, taken before
	// any push (bops-d07): checkHold uses a bead's value once, and only where
	// it matches the hold's confirmed sha; any other, and a bead not read, is
	// read again. claimRefErr is that read's failure when the remote is down,
	// which every bead's check then reports in place of its own read.
	claimRefRead map[string]string
	claimRefErr  error
	// supersedeSkipped are the beads whose superseded display record this
	// command's push check skipped, for another process's lock on the bead
	// (recheckOne): their records are kept, not cleared by the push.
	supersedeSkipped map[string]bool
	// reclaimOwed is set by a claim's finish of a stranded done release on a
	// parked bead it is about to reclaim (isReclaim): it adds the needs-human
	// label and returns the warning, for the claim to call if it ends without
	// taking the bead (takeBackReclaim, bops-9xxq).
	reclaimOwed func(ctx context.Context) string
	// resuming is set while claim --resume finishes a stranded release: that
	// claim is not a reclaim (isReclaim).
	resuming bool
}

// HoldStore is the part of the clone's state that spans worktrees.
type HoldStore interface {
	Holds() []runstate.Hold
	// Worktree is the root of the worktree this command runs in.
	Worktree() string
	SetLedgerPending(id string, pending bool) error
	SetReleaseOwed(id, run, op string) error
	// SetLedgerPendingOf, SetReleasePendingOf, SetReleaseOwedOf and DropOf
	// act on one run's hold of a bead only (by run id), leaving another
	// run's of the same bead.
	SetLedgerPendingOf(holder, id string, pending bool) error
	SetReleasePendingOf(holder, id string, pending bool) error
	SetReleaseOwedOf(holder, id, run, op string) error
	DropOf(holder, id string) error
	SetReleaseIntent(id, run, op string) error
	// SetPartReleaseOf is a release other than done's write-ahead.
	SetPartReleaseOf(holder, id, event string) error
	// SetReleaseCommentOwedOf marks a release other than done pending with
	// its bops:released comment still to write, and ClearReleaseCommentOf
	// records that it is written (bops-5l73).
	SetReleaseCommentOwedOf(holder, id, event string) error
	ClearReleaseCommentOf(holder, id string) error
	SetResumeHeld(id, run string) error
	// ClaimNonce is the claim id a claim's bops:claimed comment carries.
	ClaimNonce(id, run string) (string, error)
	Log(ev runstate.Event)
	// LockBead, Refresh and Matches serialize work on one bead among the
	// bops processes sharing this clone (bops-yph).
	LockBead(id string) (func(), error)
	Refresh() error
	Matches(run, id string, expect runstate.Entry) bool
	// PruneBeadLocks removes the lock files of beads no run holds (bops-exb).
	PruneBeadLocks() (int, error)
	// LedgerConflict and SetLedgerConflict read and write the record of a
	// ledger pull that stopped for a person.
	LedgerConflict() (*runstate.LedgerConflict, error)
	SetLedgerConflict(c *runstate.LedgerConflict) error
	// LedgerPullFailure and SetLedgerPullFailure read and write the record
	// of a claim-path pull that failed (status and doctor report it).
	LedgerPullFailure() (*runstate.LedgerPullFailure, error)
	SetLedgerPullFailure(f *runstate.LedgerPullFailure) error
	// SupersededDisplays, SetSupersededDisplay and ClearSupersededDisplay
	// keep the claim displays a failed push left local over a moot release
	// (bops-m2w1).
	SupersededDisplays() ([]runstate.SupersededDisplay, error)
	SupersededDisplay(bead string) (runstate.SupersededDisplay, bool, error)
	SetSupersededDisplay(d runstate.SupersededDisplay) error
	ClearSupersededDisplay(bead string) error
	// OnThisMachine reports whether a ref naming run and machine was
	// written on this machine, by this clone's state (bops-z6k5).
	OnThisMachine(run, machine string) bool
	// Pin makes the journal calls on a bead act on one run's hold of it
	// until the returned function runs, and HolderRun names the run whose
	// hold the journal answers for (bops-1005).
	Pin(run, id string) func()
	HolderRun(id string) string
	// ClearDeletePendingOf clears a delete_pending no release of the hold
	// recorded (runstate.Entry.DeleteOwn), leaving the ref.
	ClearDeletePendingOf(holder, id string) error
	// ClearReleasePendingOf clears a release_pending no release of the hold
	// recorded (runstate.Entry.ReleaseOwn), leaving the ref.
	ClearReleasePendingOf(holder, id string) error
}

// holdBead takes this clone's lock on id for the rest of a command and
// re-reads the state file, so what the command then reads of the bead is
// current and no other bops process on this machine changes it until the
// returned function runs. Every worktree of a clone, and every session in one
// checkout, shares the state file; a session in the main checkout shares the
// /bead-loop orchestrator's run (bops-yph). A held lock is ref_contention.
// Where the state directory's file system has no file locks, the command runs
// unserialized, as bops did before, and warns once.
func (e *Env) holdBead(ctx context.Context, cmd, id string, warnings *[]string) (func(), error) {
	return e.lockBead(ctx, cmd, id, warnings, e.BeadWait)
}

// beadPoll is how often a waiting command tries a busy bead's lock again.
const beadPoll = 200 * time.Millisecond

func (e *Env) lockBead(ctx context.Context, cmd, id string, warnings *[]string, wait time.Duration) (func(), error) {
	if e.Store == nil {
		return func() {}, nil
	}
	start := time.Now() // the real clock: these are durations, not timestamps
	unlock, err := e.Store.LockBead(id)
	for deadline := start.Add(wait); errors.Is(err, runstate.ErrBeadBusy) && time.Now().Before(deadline) && ctx.Err() == nil; {
		e.sleepFor(beadPoll)
		unlock, err = e.Store.LockBead(id)
	}
	held := time.Now()
	waited := held.Sub(start)
	if errors.Is(err, runstate.ErrBeadBusy) {
		if wait > 0 { // sync and sweep, which do not wait, log a deferral instead
			// timeout: the command's own time ran out first, so this wait
			// says less about how long the holder kept the bead than busy.
			outcome := "busy"
			if ctx.Err() != nil {
				outcome = "timeout"
			}
			e.lockEvent(cmd, id, outcome, &waited, nil)
		}
		return nil, lock.BusyError(id)
	}
	if errors.Is(err, runstate.ErrBeadLockUnsupported) {
		if !slices.Contains(*warnings, noBeadLockWarning) {
			*warnings = append(*warnings, noBeadLockWarning)
		}
		if err := e.Store.Refresh(); err != nil {
			return nil, err
		}
		return func() {}, nil // no lock, so nothing to time
	}
	if err != nil {
		return nil, err
	}
	if err := e.Store.Refresh(); err != nil {
		d := time.Since(held)
		e.lockEvent(cmd, id, "refresh_failed", &waited, &d)
		unlock()
		return nil, err
	}
	if e.lockedBeads == nil {
		e.lockedBeads = map[string]bool{}
	}
	e.lockedBeads[id] = true
	return func() {
		delete(e.lockedBeads, id)
		// Logged while still held, so the line precedes the next holder's.
		d := time.Since(held)
		e.lockEvent(cmd, id, "released", &waited, &d)
		unlock()
	}, nil
}

// lockEvent logs how long a command waited for a bead's lock and held it, so
// BeadWait can be sized from what commands really do (bops-7uu).
func (e *Env) lockEvent(cmd, id, outcome string, waited, held *time.Duration) {
	ms := func(d *time.Duration) *int64 {
		if d == nil {
			return nil
		}
		v := d.Milliseconds()
		return &v
	}
	e.Store.Log(runstate.Event{At: e.now(), Run: e.Run.ID, Command: cmd, Bead: id, Step: "bead_lock", Outcome: outcome,
		WaitedMS: ms(waited), HeldMS: ms(held)})
}

// errReleasePush marks a pending release whose ledger push failed.
var errReleasePush = errors.New("ledger push failed")

// errRefUnread marks a pending release whose claim ref could not be read.
var errRefUnread = errors.New("claim ref not read")

// errDoneUnfinished marks a pending release --reason done that could not be
// finished here: its display write or ledger push failed, or its ref could
// not be read. The hold stays given away, with what it owes recorded, and
// note, land and claim --resume go on without it (finishReleaseOrWarn).
var errDoneUnfinished = errors.New("release --reason done not finished")

// finishReleaseOrWarn is finishRelease for note, land and claim --resume.
// Under lock.mode none there is no ref to settle against: a given hold is
// finished here instead (finishGivenOff), its owed display written and the
// hold dropped, and one whose write fails is the ledger_pending warning
// below, its hold kept given, so the bead is not held. Under lock.mode ref, a
// pending release --reason done that cannot be finished is a ledger_pending
// warning, not a failure: the claim ref decides who holds the bead, and the
// next sync finishes the release. Its hold stays given away (Given), so note
// and land treat the bead as released by this run: note answers not held and
// land replays an earlier landing or refuses. With resume, claim --resume
// goes on to take the landing ref back only when the release's display is on
// this machine's ledger already (its push is what is owed), and the caller
// drops the hold (supersedeRelease) once it is about to replace the ref. A
// release whose display is not written yet, whose ref could not be read, or
// whose push met a stuck ledger (ledger_conflict), or whose bead a close
// from another clone may have reached with its cleanup not finished
// (errClosedCleanup: resuming would claim a closed bead and drop the hold
// that retries the cleanup) still fails a resume: the
// resume would supersede that display, and writing it after the resume would
// mark a reworked bead landing again; a resume needs the remote anyway; and
// one on a stuck ledger fails at its pre-check pull before any ref write
// (pullIfStuck), or, for a conflict that first shows after the replace,
// puts the ref back and fails at its pull. Sync and release still fail on
// it, as does any other failure here. It reports whether it warned.
func (e *Env) finishReleaseOrWarn(ctx context.Context, cmd, id string, warnings *[]string, resume bool) (bool, error) {
	if e.LockOff {
		// No ref to settle against: the owed display is a ledger write here,
		// and one that fails leaves the hold given, so the bead is not held.
		h, ok := e.givenHold(id)
		if !ok {
			return false, nil
		}
		_, err := e.finishGivenOff(ctx, cmd, h, "", "", warnings)
		if err == nil || !errors.Is(err, errDoneUnfinished) {
			return false, err
		}
		*warnings = append(*warnings, "ledger_pending: "+lock.Scrub(err.Error())+"; bops sync from this checkout finishes it")
		e.event(cmd, id, "release", "ledger_pending", "", err)
		return true, nil
	}
	_, err := e.finishRelease(ctx, cmd, id, warnings)
	if err == nil {
		return false, nil
	}
	h, ok := e.Lock.Journal.Entry(id)
	// A release other than done that waits only on its ledger push (its
	// display is written, its ref kept: release_pending, no op) is owed the
	// same way: its push failed, or, without resume, the remote is not
	// reachable to read its ref. The next sync finishes it.
	plainOwed := ok && h.ReleasePending && !h.DeletePending && !opIDPattern.MatchString(h.ReleaseOp) &&
		(errors.Is(err, errReleasePush) || !resume && lock.CodeOf(err) == lock.CodeUnreachable)
	if !errors.Is(err, errDoneUnfinished) && !plainOwed {
		return false, err
	}
	if !ok || !h.Given() || (resume && (h.LedgerPending || errors.Is(err, errRefUnread) || errors.Is(err, errClosedCleanup) || isLedgerConflict(err))) {
		return false, err
	}
	next := "bops sync from this checkout finishes it"
	if resume {
		next = "the release is on this machine's ledger and goes out with its next push (bops sync)"
	}
	*warnings = append(*warnings, "ledger_pending: "+lock.Scrub(err.Error())+"; "+next)
	e.event(cmd, id, "release", "ledger_pending", h.SHA, err)
	return true, nil
}

// supersedeRelease drops a given hold of id that a claim --resume is about to
// replace (finishReleaseOrWarn let it go on): the hold the journal's entry of
// id is, and no other run's hold of the bead, so the resume records its own
// claim under this run. The release's
// display is on this machine's ledger and goes out with its next push, even
// if the ref write then fails: nothing then records that push as owed, and
// sync, which always pushes, sends it. The caller holds the bead's lock.
func (e *Env) supersedeRelease(id string) error {
	h, ok := e.Lock.Journal.Entry(id)
	if !ok || !h.Given() {
		return nil
	}
	if err := e.dropJournalHold(id); err != nil {
		return err
	}
	e.event("claim", id, "release", "superseded", h.SHA, nil)
	return nil
}

// holdsHere reports whether this run holds id: a hold in its journal that it
// has not given away. A given hold is a release waiting on its ledger push
// or ref delete, which finishReleaseOrWarn may leave behind.
func (e *Env) holdsHere(id string) bool {
	h, ok := e.Run.Held[id]
	return ok && !h.Given()
}

// finishGivenOff finishes, under lock.mode none, a release of id that
// lock.mode ref left given away in this clone's journal (Given), before
// claim, note, land or release acts on the bead: with the lock off the ledger is
// the only lock, so a release --reason done whose display is still owed
// (ledger_pending) is finished as lock-off sync finishes it
// (writeOwedDoneOff), and the hold dropped. Treating the hold as held
// instead would let a claim answer held and note and land go on, and the
// next sync would then write the old display over the reworked bead. A
// given hold that owes nothing is only dropped. Either way a warning names
// the release finished, and the command then goes on as for a bead this
// run does not hold: a claim claims afresh; a release answers as one that
// found an earlier release unfinished does (releaseSettled: released, a
// replay, from the releasing run's own op, otherwise refused), op and text
// being its own (owedDoneAs uses them only when it is the releasing run's;
// the other callers pass ""). A failed write keeps the hold,
// still owed, and returns an error (errDoneUnfinished). Nothing is pulled
// or pushed here: note stays offline, and the display goes out with the
// next push (a claim's own, or sync's), as any local ledger write does
// under lock.mode none. h is the hold the caller found (cloneHoldFor for
// release, givenHold for the others): that hold is finished and dropped,
// and another run's hold of the same bead in this clone (a live sibling's
// beside a stranded one) is left as it is, unless it is a given one and h's
// display was written (dropGivenBeside). It reports whether it finished
// h, which it does only for a given hold. The caller holds the bead's lock.
func (e *Env) finishGivenOff(ctx context.Context, cmd string, h cloneHold, op, text string, warnings *[]string) (bool, error) {
	if !e.LockOff || e.Lock == nil || h.id == "" || !h.entry.Given() {
		return false, nil
	}
	id := h.id
	shown, unmatched, foreign, err := e.writeOwedDoneOff(ctx, h, op, text)
	if err != nil {
		return false, err
	}
	// A done release given back on a bead a person parked is marked before the
	// holds are dropped, as syncHold does. A kill between the display and the
	// label still loses the label: the retry finds the display written.
	var labelErr error
	// A claim reclaims the bead right after, so it is not marked (bops-9xxq).
	if shown != "" && shown != "in_progress" && shown != "closed" && !e.isReclaim(cmd, shown) {
		labelErr = e.markParkedDone(ctx, id)
	}
	// Another run's given hold goes first: should this stop before h is
	// dropped, h is finished again, its own display found written.
	if shown != "" {
		if _, err := e.dropGivenBeside(h); err != nil {
			return false, &lock.Error{Code: lock.CodeJournal, Err: err}
		}
	}
	if err := e.dropHold(h); err != nil {
		return false, &lock.Error{Code: lock.CodeJournal, Err: err}
	}
	e.event(cmd, id, "release", "finished", h.entry.SHA, nil)
	run, op, _ := e.owedDoneAs(id, h.entry, h.run, op, text) // the release written, as writeOwedDoneOff wrote it
	var w string
	switch {
	case unmatched:
		w = unmatchedWarning(id, run)
	case foreign:
		w = foreignClosedWarning(id, false)
	case shown == "":
		w = fmt.Sprintf("finished the release of %s by run %s that lock.mode ref left pending; the ledger no longer shows its claim (its display written already, or another run's claim shown), so nothing is written, and its hold is dropped", lock.ShowID(id), ShowRun(run))
	case shown == "in_progress":
		w = fmt.Sprintf("finished the release --reason done of %s by run %s (op %s) that lock.mode ref left owing its ledger display: the bead is marked bops:landing for sweep; to rework it, run `bd label remove %s bops:landing` and `bd update %s --status open`, then claim it", lock.ShowID(id), ShowRun(run), op, lock.ShowID(id), lock.ShowID(id))
	case shown == "closed":
		w = fmt.Sprintf("finished the release --reason done of %s by run %s (op %s) that lock.mode ref left owing its ledger display: the bead is closed, so it is given back with no bops:landing and stays closed", lock.ShowID(id), ShowRun(run), op)
	case e.isReclaim(cmd, shown):
		// The claim that finished it claims the bead next: nothing to close by
		// hand, unless that claim ends refused (reclaimOwed, bops-9xxq).
		e.reclaimOwed = func(ctx context.Context) string {
			return parkedGivenOffWarning(id, run, op, shown, e.markParkedDone(ctx, id))
		}
	default: // a status a person set, so shown as any ledger text is
		w = parkedGivenOffWarning(id, run, op, shown, labelErr)
	}
	if w != "" {
		*warnings = append(*warnings, w)
	}
	return true, nil
}

// finishRelease finishes a release of id whose ref delete never completed,
// as sync would, before a command acts on the bead: such a hold was given
// away, and treating it as held would take the bead back (bops-yph). A
// release whose ledger push has not landed (any release but done, reap's
// included) is pushed first, and its
// ref deleted only once the push has. A release --reason done that is still
// pending (its ref is landing) has its display written if owed, then pushed,
// and only its hold dropped: the landing ref stays for sweep. So is one that
// stopped before it marked the hold (markLandingHold). A display still owed
// on a closed bead is written without bops:landing (doneOnClosed). A
// pending hold whose ref is gone and whose bead is closed is dropped, once
// a done release's display still owed is written so. It reports whether it
// removed the hold. Its ref_check lines name cmd, the command that found
// the release unfinished. A done release it finishes on a bead a person
// parked (doneOffProgress) adds a warning to warnings, which may be nil.
// The caller holds the bead's lock.
func (e *Env) finishRelease(ctx context.Context, cmd, id string, warnings *[]string) (bool, error) {
	finished, _, err := e.settleRelease(ctx, cmd, id, warnings)
	return finished, err
}

// readRef is Lock.Read of id's claim ref, answered from the sync's cache
// (refCache) when this sync has read it already. Outside a sync it always
// reads.
func (e *Env) readRef(ctx context.Context, id string) (*lock.Ref, error) {
	if e.refCache != nil {
		if ref, ok := e.refCache[id]; ok {
			return ref, nil
		}
	}
	ref, err := e.Lock.Read(ctx, id)
	if err == nil && e.refCache != nil {
		e.refCache[id] = ref
	}
	return ref, err
}

// settleRelease is finishRelease that also returns, for a pending release
// whose ref another run took meanwhile, that run as the holder: the hold is
// dropped and nothing is pushed or deleted for it.
func (e *Env) settleRelease(ctx context.Context, cmd, id string, warnings *[]string) (bool, *Holder, error) {
	return e.settleReleaseAs(ctx, cmd, id, "", "", warnings)
}

// settleReleaseAs is settleRelease for a release --reason done by this run
// with op and text: a done release whose display is still owed is written
// with them, so that release finds its own record and answers replayed.
// What cmd finds on the ref or ledger (ref_check) is logged under cmd; the
// release's own steps it finishes are logged as release's, and its warnings
// added to warnings (finishDone).
func (e *Env) settleReleaseAs(ctx context.Context, cmd, id, op, text string, warnings *[]string) (bool, *Holder, error) {
	if e.LockOff || e.Lock == nil {
		return false, nil, nil
	}
	h, ok := e.Lock.Journal.Entry(id)
	if !ok {
		return false, nil, nil
	}
	var ref *lock.Ref // the live ref, once read
	read := false
	if !h.Given() {
		var marked, dropped bool
		var err error
		ref, marked, dropped, err = e.markLandingHold(ctx, cmd, id, h)
		if err != nil || dropped {
			return dropped, nil, err
		}
		if !marked {
			return false, nil, nil
		}
		read = true
		if h, ok = e.Lock.Journal.Entry(id); !ok {
			return true, nil, nil
		}
	}
	if h.ReleasePending && !h.DeletePending {
		if !read {
			var err error
			if ref, err = e.readRef(ctx, id); err != nil {
				// Only an unreachable remote, which includes any forge refusal
				// lock reads as passing (a rate limit, a repository read-only
				// for a while), and only while this clone still has the hold's
				// sha as landing: an auth, forge_refused or config error keeps
				// its code and fails the command.
				if lock.CodeOf(err) == lock.CodeUnreachable && e.Lock.LocalState(ctx, h.SHA) == lock.StateLanding {
					err = fmt.Errorf("the release --reason done of %s is not finished: %w: %w: %w", lock.ShowID(id), errRefUnread, errDoneUnfinished, err)
				}
				return false, nil, err
			}
		}
		var cur *ledger.Issue
		if ref == nil {
			var err error
			if cur, err = e.show(ctx, id); err != nil && opIDPattern.MatchString(h.ReleaseOp) && !beadMissing(err) {
				// A done release's hold may still owe a cleanup on a bead
				// closed elsewhere (closedSincePush), which nothing else
				// retries once its landing ref is gone: kept, not lost.
				return false, nil, fmt.Errorf("the release --reason done of %s is not finished: its landing ref is gone and its bead could not be read: %w: %w", lock.ShowID(id), errDoneUnfinished, err)
			} // otherwise a failed read is not closed
		}
		if cur != nil && cur.Status == "closed" {
			holder := e.holdRunOf(id, h)
			foreign := e.foreignClaim(ctx, cur, id, h, "")
			if h.LedgerPending && !foreign && (opIDPattern.MatchString(h.ReleaseOp) || cur.HasLabel("run:"+holder)) {
				// A done release's display still owed, its landing ref
				// deleted by gc or sweep elsewhere: doneOnClosed writes it,
				// as for one whose ref is there. Only a done release records
				// an op; one marked without (an older bops) shows its claim,
				// which a release that was not a done one has taken off.
				// Another run's claim shown (the bead reopened and claimed
				// since) is never overwritten.
				return e.finishDone(ctx, cmd, id, h, cur, op, text, warnings)
			}
			by, _ := e.owedDoneBy(id, h, holder)
			if !h.LedgerPending && !foreign && (cur.HasLabel("bops:landing") || e.unjudged(cur, by)) {
				// The display was written and the bead closed elsewhere,
				// merged in under it, and its cleanup, or its reopen for a
				// landing no sweep judged (unjudgedLanding), has not landed
				// (a failed check after a pulling push): finishDone pushes,
				// checks again and drops the hold.
				return e.finishDone(ctx, cmd, id, h, cur, op, text, warnings)
			}
			// Nothing owed (sweep closed it after the display landed), or
			// another run's claim since: the hold is only dropped, and
			// that run's hold kept. A done release's display still owed
			// (read as above: its op, or its claim shown) is dropped with
			// it, text and all, so that is warned of as finishDone does.
			// A release that was not a done one never owed one; nor can a
			// done release by an older bops, which records no op, be told
			// from it once its claim is off, so that one is not warned of.
			// What a done release owed is not written, but its own
			// leftovers are taken off (takeOwnOffBesideForeign) before the
			// hold, which is what finds them, is dropped.
			owedForeign := h.LedgerPending && foreign && (opIDPattern.MatchString(h.ReleaseOp) || cur.HasLabel("run:"+holder))
			if owedForeign {
				if err := e.takeOwnOffBesideForeign(ctx, id, h, cur, ""); err != nil {
					return false, nil, err
				}
			}
			if err := e.dropEntry(id, h); err != nil {
				return false, nil, err
			}
			if owedForeign {
				e.addWarning(warnings, foreignClosedWarning(id, false))
			}
			if !h.LedgerPending && foreign && opIDPattern.MatchString(h.ReleaseOp) {
				// The display was written here but not pushed: the bead shows
				// the other run's claim now, yet that display stays on this
				// ledger. Only a done release records an op.
				e.addWarning(warnings, foreignClosedWrittenWarning(id))
			}
			e.event(cmd, id, "ref_check", "closed", "", nil)
			return true, nil, nil
		}
		if h.Refreshing && h.Intended != "" && ref != nil && ref.SHA == h.Intended {
			// A refresh of the kept ref (sync's) that landed and stopped before
			// its confirm: settled first, so the ref at the new sha is not
			// read as another run's.
			if _, err := e.Lock.Settle(id, ref.SHA); err != nil {
				return false, nil, err
			}
			if h, ok = e.Lock.Journal.Entry(id); !ok {
				return true, nil, nil
			}
		}
		if ref == nil || ref.SHA != h.SHA {
			// The release is moot, but its display is on this machine's
			// ledger, where any later push would publish it over the new
			// holder's: superseded first, and the hold, which is what finds
			// it, kept if that fails.
			if err := e.supersedeBeforeDrop(ctx, cmd, id, e.holdRun(id), h, ref); err != nil {
				return false, nil, err
			}
			if err := e.dropEntry(id, h); err != nil {
				return false, nil, err
			}
			live := ""
			if ref != nil {
				live = ref.SHA
			}
			e.event(cmd, id, "ref_check", OutcomeLost, live, nil)
			holder := e.holder(ref)
			if holder == nil {
				holder = &Holder{gone: true}
			}
			return true, holder, nil
		}
		if ref.State == lock.StateLanding {
			return e.finishDone(ctx, cmd, id, h, nil, op, text, warnings)
		}
		if e.Store != nil && unrecordedRelease(cloneHold{id: id, run: e.Store.HolderRun(id), entry: h}) {
			run := e.Store.HolderRun(id) // the hold h is, as Journal.Entry found it
			// A release pending on a held ref that no release of this hold
			// recorded (an older bops's mark, perhaps on another run's fresh
			// claim): not finished, the flag cleared and the ref left, as an
			// unrecorded delete_pending is (bops-1005). A done release, which
			// records its op, goes landing and is settled above.
			if err := e.Store.ClearReleasePendingOf(run, id); err != nil {
				return false, nil, &lock.Error{Code: lock.CodeJournal, Err: err}
			}
			e.addWarning(warnings, unrecordedReleaseWarning(id, run))
			e.event(cmd, id, "ledger", "unrecorded", h.SHA, nil)
			return false, nil, nil
		}
		if err := e.writeOwedReleaseComment(ctx, cmd, id, h); err != nil {
			return false, nil, fmt.Errorf("a release of %s is on this machine's ledger but its bops:released comment is not written yet, so its claim ref stays until it is and a ledger push lands: %w: %w", lock.ShowID(id), errReleasePush, err)
		}
		if err := e.pushLedger(ctx); err != nil {
			return false, nil, fmt.Errorf("a release of %s is on this machine's ledger but not on the remote yet, so its claim ref stays until a ledger push lands: %w: %w", lock.ShowID(id), errReleasePush, err)
		}
		e.event("release", id, "ledger", "pushed", h.SHA, nil)
	}
	if h.DeletePending && e.Store != nil && !h.DeleteOwn(e.Store.HolderRun(id)) {
		// No release of this hold recorded the delete (an older bops's
		// mark, perhaps on another run's fresh claim): not finished, the
		// flag cleared and the ref left, as sync does (bops-1005). The
		// command goes on with the hold a claim again.
		run := e.Store.HolderRun(id)
		if err := e.Store.ClearDeletePendingOf(run, id); err != nil {
			return false, nil, &lock.Error{Code: lock.CodeJournal, Err: err}
		}
		e.addWarning(warnings, unrecordedDeleteWarning(id, run))
		e.event(cmd, id, "ref_delete", "unrecorded", h.SHA, nil)
		return false, nil, nil
	}
	if _, err := e.Lock.Delete(ctx, id, h.SHA); err != nil {
		return false, nil, err
	}
	e.event("release", id, "ref_delete", "finished", h.SHA, nil)
	return true, nil, nil
}

// errCommentOwed marks a release whose ledger update landed and whose
// bops:released comment did not (releaseDisplayAs): the release is finished
// with the comment owed (writeOwedReleaseComment), not undone.
var errCommentOwed = errors.New("release comment not written")

// releaseCommentRollsForward is on in production; tests turn it off to build
// the part-way release a kill between the two writes leaves
// (SetReleaseCommentRollForward). The package's TestMain turns it off for the
// whole test binary, so the tests of that state, which production still
// reaches by a kill, fail the comment write to build it; the roll-forward
// tests turn it back on (failReleasedComment).
var releaseCommentRollsForward = true

// writeOwedReleaseComment writes the bops:released comment a release other
// than done still owes (Entry.ReleaseComment: its update landed, its comment
// did not) on this machine's ledger before the release's push, and records it
// written. A comment already on the bead after the hold's own claim comment
// (a write whose record was lost) is not written twice. The release's text,
// if it had any, is not on the hold: the release that returned saved it to
// the file its saved_to named. The caller holds the bead's lock.
func (e *Env) writeOwedReleaseComment(ctx context.Context, cmd, id string, h runstate.Entry) error {
	if e.Store == nil {
		return nil
	}
	run := e.Store.HolderRun(id)
	ev := h.OwedReleaseComment(run)
	if ev == "" {
		return nil
	}
	comments, err := e.comments(ctx, id)
	if err != nil {
		return err
	}
	claimed := evClaimed + " run=" + run + " "
	written, sawClaim := false, false
	for _, c := range comments {
		if h.Claim != "" && strings.HasPrefix(c.Text, claimed) && claimID(c.Text) == h.Claim {
			written, sawClaim = false, true // only what follows the hold's own claim is this release's
			continue
		}
		// Without the hold's claim comment to anchor on, an equal line may be
		// an earlier hold's release: a second comment is harmless, a skipped
		// one is lost for good.
		if first, _, _ := strings.Cut(c.Text, "\n"); sawClaim && strings.TrimSpace(first) == ev {
			written = true
		}
	}
	if !written {
		if err := e.addReleasedComment(ctx, id, ev, ""); err != nil {
			return err
		}
		e.event(cmd, id, "release", "comment_written", h.SHA, nil)
	}
	if err := e.Store.ClearReleaseCommentOf(run, id); err != nil {
		return &lock.Error{Code: lock.CodeJournal, Err: err}
	}
	return nil
}

// markLandingHold finds a release --reason done that stopped after its ref
// went landing and before it marked the hold (SetReleaseOwed): a hold that is
// not given away, whose live ref is landing at the hold's sha. Its display is
// owed, as for one that marked it, so it marks the hold owed (as sync does)
// and settleReleaseAs finishes it. Refreshing the ref instead (note, renew)
// would turn the landing back into a held claim, and sweep would close the
// bead with the claim still shown. A hold whose own commit, or the one it
// was writing, is a held claim here is not read on the remote, so a plain
// claim costs no network; one that is landing, or not readable here, is. A
// hold with another write in flight is left to the caller to settle, unless
// that write is the landing itself (or one whose commit is no longer here to
// tell): one whose push landed and whose reply was lost is settled here, as
// sync settles it, and so is one that never landed over a ref still at the
// hold's own sha, which may be the landing (settled whatever the ref's
// state, as the caller would settle it). Any other outcome of such a
// write, a failed read included (a release offline leaves its landing write
// in flight), is left to the caller, which settles and reports it as before.
// With no store to mark it in, the hold is dropped and sweep closes the
// landing. It returns the ref it read, and whether it marked or dropped the
// hold, and logs the landing it found under cmd. The caller holds the bead's
// lock.
func (e *Env) markLandingHold(ctx context.Context, cmd, id string, h runstate.Entry) (ref *lock.Ref, marked, dropped bool, err error) {
	if h.Legacy() {
		return nil, false, false, nil
	}
	inFlight := h.Intended != "" || h.Phase == runstate.PhasePushing
	if inFlight {
		if h.Intended == "" || e.Lock.LocalState(ctx, h.Intended) == lock.StateHeld {
			// A held write in flight over an unmarked landing (a refresh by a
			// bops before this check, killed as it pushed) that never landed
			// leaves the landing: settle it here, or the caller would.
			if h.SHA == "" || e.Lock.LocalState(ctx, h.SHA) != lock.StateLanding {
				return nil, false, false, nil
			}
		}
		ref, err := e.Lock.Read(ctx, id)
		if err != nil || ref == nil {
			return nil, false, false, nil // the caller settles it
		}
		// A write in flight that landed is adopted; one that never did (its
		// commit perhaps no longer here to tell) is kept, and the ref is
		// still the hold's own, which may be a landing.
		want := lock.Kept
		switch ref.SHA {
		case h.SHA: // a pushing entry has no sha yet, so this one is held
		case h.Intended:
			want = lock.Adopted
		default:
			return nil, false, false, nil // the caller settles it
		}
		if state, err := e.Lock.Settle(id, ref.SHA); err != nil || state != want {
			return nil, false, false, err
		}
		return e.markLanding(ctx, cmd, id, ref)
	}
	if e.Lock.LocalState(ctx, h.SHA) == lock.StateHeld {
		return nil, false, false, nil // the usual case: a plain claim, with no network
	}
	if ref, err = e.readRef(ctx, id); err != nil {
		return nil, false, false, err
	}
	return e.markLanding(ctx, cmd, id, ref)
}

// markLanding is markLandingHold once ref, the live ref, is read and any
// write in flight settled.
func (e *Env) markLanding(ctx context.Context, cmd, id string, ref *lock.Ref) (*lock.Ref, bool, bool, error) {
	live := ""
	if ref != nil {
		live = ref.SHA
	}
	h, ok := e.Lock.Journal.Entry(id)
	if !ok || h.Given() || ref == nil || ref.SHA != h.SHA || ref.State != lock.StateLanding {
		return nil, false, false, nil
	}
	if e.Store == nil {
		if err := e.dropJournalHold(id); err != nil {
			return nil, false, false, err
		}
		e.event(cmd, id, "ref_check", "landing", live, nil)
		return ref, false, true, nil
	}
	run, op := landingReleaser(id, h, ref)
	if err := e.Store.SetReleaseOwed(id, run, op); err != nil {
		return nil, false, false, &lock.Error{Code: lock.CodeJournal, Err: err}
	}
	e.event(cmd, id, "ref_check", "landing", live, nil)
	return ref, true, false, nil
}

// landingReleaser is the run and op a hold whose ref went landing at its sha,
// unmarked, is marked owed with (SetReleaseOwed). The landing commit names
// the run whose release wrote it, which for a stranded hold is not the
// hold's own run: the display is written as that release's, so its repeat
// replays. It is under the op the release recorded before its ref went
// landing (SetReleaseIntent), when that was this run's and this landing
// replaced the sha it was recorded over, or else under the run's plain op;
// "" when the commit names no run fit for an event line. A record with no
// sha, or with the hold's own (nothing replaced it), is another landing's:
// one a bops before release_sha wrote as the same run, over a write-ahead
// whose own landing never landed, which that bops answers for under its
// plain op.
func landingReleaser(id string, h runstate.Entry, ref *lock.Ref) (run, op string) {
	if ref == nil || !opIDPattern.MatchString(ref.Run) {
		return "", ""
	}
	if h.ReleaseRun == ref.Run && opIDPattern.MatchString(h.ReleaseOp) && h.ReleaseSHA != "" && h.ReleaseSHA != h.SHA {
		return h.ReleaseRun, h.ReleaseOp
	}
	plain, err := opID("", "release", id, ref.Run, "done", "")
	if err != nil {
		return "", ""
	}
	return ref.Run, plain
}

// finishDone finishes a release --reason done whose ledger writes did not all
// land: it writes the release display if that is still owed, pushes, and
// drops the hold. The landing ref stays for sweep, except on a parked bead
// already given back (givenBackParked, below). The display is the
// release's that marked the hold (its run; a hold marked without one is its
// own run's). A repeat by that run writes it with its own op and text;
// anyone else writes it without text (the first run saved that to a file),
// under the op the release recorded, or else the op id of a release without
// text. A display still owed on a bead this clone's ledger shows closed
// meanwhile is written by doneOnClosed, without bops:landing (one a
// half-written display left is taken off), unless that closed bead shows
// another run's claim (foreignClaim), which is left alone: doneBesideForeign
// takes only this run's own leftovers off, deletes the landing ref and drops
// the hold, with a warning through warnings, and what the command found is
// logged under cmd. A display already written is pushed as before. cur is
// the bead as the caller read it, or nil.
//
// This clone's ledger may not have the close yet: no command but sync pulls
// before it gets here, and the push's retry pull, or another process on
// this clone's ledger, may merge it in under the display. So once the push
// lands, a display written with bops:landing is checked again
// (closedSincePush): one local read, no pull. A failed check keeps the
// hold, so the next command checks again. A display given back on a parked
// bead instead (doneOffProgress) warns through warnings, which may be nil.
//
// A hold with no ledger_pending whose bead is parked and already given back
// (givenBackParked: a process was killed between doneOffProgress's give-back
// and its push) is finished by doneOffProgressAs with no second give-back:
// the ledger is pushed, the landing ref deleted and the warning said, rather
// than the ref left. A failed read of the bead keeps the hold.
func (e *Env) finishDone(ctx context.Context, cmd, id string, h runstate.Entry, cur *ledger.Issue, op, text string, warnings *[]string) (bool, *Holder, error) {
	closed := false
	run, dop, dtext := e.owedDoneAs(id, h, "", op, text)
	if h.LedgerPending {
		if cur == nil {
			var err error
			if cur, err = e.show(ctx, id); err != nil {
				return false, nil, fmt.Errorf("the release --reason done of %s is not on the ledger yet: %w: %w", lock.ShowID(id), errDoneUnfinished, err)
			}
		}
		if cur.Status == "closed" && e.foreignClaim(ctx, cur, id, h, run) {
			// Another run's claim shown (the bead reopened and claimed
			// since, closed again) is never overwritten. Reached with the
			// landing ref standing (settleReleaseAs drops a hold whose ref
			// went before it gets here).
			return e.doneBesideForeign(ctx, cmd, id, h, cur, run, warnings)
		}
		var err error
		if closed, err = e.doneOnClosed(ctx, id, h, cur, run, dop, dtext); err != nil {
			return false, nil, err
		}
		if !closed && cur.Status != "in_progress" {
			return e.doneOffProgress(ctx, cmd, id, h, cur, run, dop, dtext, op != "" && run == e.Run.ID, warnings)
		}
		if !closed {
			if err := e.writeOwedDone(ctx, id, h, op, text); err != nil {
				return false, nil, err
			}
		}
	}
	if !h.LedgerPending {
		// A process killed between doneOffProgress's give-back and its push
		// leaves the hold with no ledger_pending and no delete intent, the
		// bead parked and given back (no claim shown, no bops:landing), the
		// ref landing. Finish it as doneOffProgress would, with no second
		// give-back, so the ref is deleted and the warning said. A caller's
		// cur is a closed bead it just read, which this never matches. A
		// failed read keeps the hold (the next command reads again) rather
		// than push and drop it, which would leave that ref; a bead gone
		// from the ledger (bd's no-issue error, or an empty answer) is not
		// one to read, so no read could ever free the hold.
		c := cur
		if c == nil {
			var err error
			if c, err = e.show(ctx, id); err != nil && !beadMissing(err) && !strings.Contains(err.Error(), "no issue returned") {
				return false, nil, fmt.Errorf("the release --reason done of %s is not finished: its bead could not be read: %w: %w", lock.ShowID(id), errDoneUnfinished, err)
			}
		}
		if c != nil && givenBackParked(c) {
			return e.doneOffProgressAs(ctx, cmd, id, h, c, run, dop, dtext, op != "" && run == e.Run.ID, warnings, true)
		}
	}
	if err := e.pushLedger(ctx); err != nil {
		err = fmt.Errorf("the release --reason done of %s is on this machine's ledger but not on the remote yet: %w: %w: %w", lock.ShowID(id), errReleasePush, errDoneUnfinished, err)
		if !closed && !h.LedgerPending {
			// A display written earlier on a bead this ledger now shows
			// closed still owes its cleanup, or its reopen for a landing
			// no sweep judged: say so, so claim --resume does not take the
			// bead over and drop this hold.
			if c, rerr := e.show(ctx, id); rerr == nil && c.Status == "closed" && (c.HasLabel("bops:landing") || e.unjudged(c, run)) {
				err = fmt.Errorf("%w: %w", errClosedCleanup, err)
			}
		}
		return false, nil, err
	}
	if !closed {
		if err := e.closedSincePush(ctx, id, h, run, nil); err != nil {
			return false, nil, err
		}
	}
	if err := e.dropJournalHold(id); err != nil {
		return false, nil, err
	}
	e.event("release", id, "done", "finished", h.SHA, nil)
	return true, nil, nil
}

// doneBesideForeign finishes a release --reason done whose display is still
// owed on a closed bead that shows another run's claim (foreignClaim), its
// landing ref standing: the display is not written, with a warning, and the
// claim is left as it is, but the hold's own leftovers are taken off the
// bead and pushed (takeOwnOffBesideForeign), and then the landing ref is
// deleted, leased on the hold's sha, as doneOffProgress does for a parked
// bead, which drops the hold, instead of left for gc to keep until
// stale_minutes. A failed write or push is an error that keeps the hold, still
// owed; a failed delete one that keeps it marked delete pending, so the next
// command or sync deletes the ref. A ref another run took meanwhile returns
// that run as the holder, with the hold dropped and no warning.
func (e *Env) doneBesideForeign(ctx context.Context, cmd, id string, h runstate.Entry, cur *ledger.Issue, run string, warnings *[]string) (bool, *Holder, error) {
	if err := e.takeOwnOffBesideForeign(ctx, id, h, cur, run); err != nil {
		return false, nil, err
	}
	res, err := e.Lock.Delete(ctx, id, h.SHA)
	if err != nil {
		return false, nil, fmt.Errorf("the release --reason done of %s found the bead closed and showing another run's claim, so did not write its display, and its landing ref is not deleted yet (bops sync deletes it): %w: %w", lock.ShowID(id), errDoneUnfinished, err)
	}
	if res.Outcome == lock.Lost {
		e.event("release", id, "ref_delete", OutcomeLost, h.SHA, nil)
		holder := e.holder(res.Holder)
		if holder == nil {
			holder = &Holder{gone: true}
		}
		return true, holder, nil
	}
	e.addWarning(warnings, foreignClosedWarning(id, true))
	e.event(cmd, id, "ref_check", "closed", h.SHA, nil)
	return true, nil, nil
}

// doneOffProgress finishes a release --reason done whose display is still
// owed on a bead a person moved off in_progress meanwhile, to blocked,
// deferred or open (cur, read under the bead's lock): a done display is
// written only on an in_progress bead, since bops:landing on any other is a
// label sweep, reading in-progress beads only, never takes off. The hold is
// given back as on a closed bead (giveBackShown): the bops:released comment,
// as the release that marked the hold (run, op, text), and the claim taken
// off, with no bops:landing and no status change; another run's claim shown
// is left alone. Once that is pushed the landing ref is deleted, leased on
// the hold's sha, which drops the hold: no landing shows it any more. A
// failed write is an error that keeps the hold, still owed; a failed push
// or delete is an error that keeps it marked delete pending, so the next
// command or sync deletes the ref (and sync pushes the ledger). A ref
// another run took meanwhile returns that run as the holder. Once the bead
// is given back, the command that finished the release warns, as a first
// release --reason done of a parked bead does (parkedDoneWarning), that
// sweep will not close it: on success and on a failed push or delete, which
// only the ref's cleanup retries; not when another run's claim is shown or
// the ref is that run's, whose own landing decides the bead, nor when the
// push merged in a close made elsewhere meanwhile. own is whether the
// command is that release's own repeat, which the warning names as this
// release. doneOffProgressAs is the same with the give-back optional.
func (e *Env) doneOffProgress(ctx context.Context, cmd, id string, h runstate.Entry, cur *ledger.Issue, run, op, text string, own bool, warnings *[]string) (bool, *Holder, error) {
	return e.doneOffProgressAs(ctx, cmd, id, h, cur, run, op, text, own, warnings, false)
}

// givenBackParked reports whether cur is a bead a person parked (not in
// progress, not closed) that a give-back already left with no claim shown and
// no bops:landing.
func givenBackParked(cur *ledger.Issue) bool {
	return cur.Status != "in_progress" && cur.Status != "closed" && cur.Assignee == "" &&
		!cur.HasLabel(labelLanding) && len(cur.LabelsWithPrefix("run:")) == 0
}

// doneOffProgressAs is doneOffProgress that, with given set, skips the
// give-back: the bead was given back already, by a process killed before its
// push, and only the delete and the warning are owed.
func (e *Env) doneOffProgressAs(ctx context.Context, cmd, id string, h runstate.Entry, cur *ledger.Issue, run, op, text string, own bool, warnings *[]string, given bool) (bool, *Holder, error) {
	warn, armed := func() {}, false
	by := settledDoneBy(run)
	if own {
		by = "this release --reason done"
	}
	var labelErr error
	if !e.foreignClaim(ctx, cur, id, h, run) {
		if !given {
			if err := e.giveBackShown(ctx, id, h, "", cur, run, "done", op, text, true); err != nil {
				return false, nil, err
			}
		}
		// A claim reclaims the bead right after: no warning that a person
		// closes it, and no needs-human label, which would refuse the claim
		// or leave the reworked bead blocked (bops-9xxq).
		// Where that claim ends refused, reclaimOwed adds both after all.
		if e.isReclaim(cmd, cur.Status) {
			status := cur.Status
			e.reclaimOwed = func(ctx context.Context) string {
				return parkedDoneWarning(id, status, by, e.markParkedDone(ctx, id))
			}
		} else {
			labelErr = e.markParkedDone(ctx, id)
			warn, armed = func() { e.addWarning(warnings, parkedDoneWarning(id, cur.Status, by, labelErr)) }, true
		}
	} else if e.Store != nil {
		if err := e.Store.SetLedgerPending(id, false); err != nil {
			return false, nil, &lock.Error{Code: lock.CodeJournal, Err: err}
		}
	}
	if err := e.pushLedger(ctx); err != nil {
		// Marked delete pending, so a retry deletes the landing ref rather
		// than finish it as a landing (finishDone would leave it); the
		// give-back on this machine's ledger goes out with the next push.
		if jerr := e.Lock.Journal.IntendDelete(id, h.SHA); jerr != nil {
			return false, nil, &lock.Error{Code: lock.CodeJournal, Err: jerr}
		}
		warn()
		return false, nil, fmt.Errorf("the release --reason done of %s found the bead %s and gave it back on this machine's ledger, which is not on the remote yet; its landing ref is deleted by the next command or bops sync: %w: %w: %w", lock.ShowID(id), lock.Scrub(cur.Status), errReleasePush, errDoneUnfinished, err)
	}
	if armed {
		// The push's pull may have merged in a status change made elsewhere.
		// A failed read keeps the warning, naming the status read before.
		if now, err := e.show(ctx, id); err == nil {
			switch {
			case now.Status == "closed":
				// A close: no one need close it by hand.
				warn = func() {}
			case now.Status == "in_progress":
				// Back in progress: sweep reads it again, and the needs-human
				// label would leave the rework blocked, so it comes off.
				warn = func() {}
				if labelErr == nil && !cur.HasLabel(LabelNeedsHuman) && now.HasLabel(LabelNeedsHuman) {
					if _, err := e.BD.Run(ctx, "label", "remove", id, LabelNeedsHuman); err != nil {
						e.addWarning(warnings, lock.ShowID(id)+" is back in progress on the ledger, but removing the "+LabelNeedsHuman+" label failed, so remove it by hand: "+lock.Scrub(err.Error()))
					} else if err := e.pushLedger(ctx); err != nil {
						e.addWarning(warnings, lock.ShowID(id)+" is back in progress on the ledger and the "+LabelNeedsHuman+" label came off on this machine's ledger, but the push of that failed, so it is not on the remote yet; the next bops command that pushes the ledger, or bops sync, publishes it: "+lock.Scrub(err.Error()))
						e.event("release", id, "label_remove", "push_pending", "", err)
					}
				}
			case now.Status != cur.Status:
				// Another status merged in: name that one.
				status := now.Status
				warn = func() { e.addWarning(warnings, parkedDoneWarning(id, status, by, labelErr)) }
			}
		}
	}
	res, err := e.Lock.Delete(ctx, id, h.SHA)
	if err != nil {
		warn()
		return false, nil, fmt.Errorf("the release --reason done of %s found the bead %s, so gave it back with no bops:landing, and its landing ref is not deleted yet (bops sync deletes it): %w: %w", lock.ShowID(id), lock.Scrub(cur.Status), errDoneUnfinished, err)
	}
	if res.Outcome == lock.Lost {
		e.event("release", id, "ref_delete", OutcomeLost, h.SHA, nil)
		holder := e.holder(res.Holder)
		if holder == nil {
			holder = &Holder{gone: true}
		}
		return true, holder, nil
	}
	warn()
	e.event("release", id, "done", "not_in_progress", h.SHA, nil)
	return true, nil, nil
}

// parkedDoneWarning is the warning that a release --reason done given back
// on a bead a person set status (blocked, deferred or open) leaves it for a
// person to close: by names the release ("this release --reason done", or
// settledDoneBy's). Sweep reads in-progress beads only.
//
// labelErr is the result of marking the bead (markParkedDone): nil says the
// needs-human label was added, so the bead is out of every loop's ready list
// and sits for a person; an error says it was not, so nothing else marks it.
func parkedDoneWarning(id, status, by string, labelErr error) string {
	w := lock.ShowID(id) + " was set " + lock.Scrub(status) + " on the ledger before " + by + ", " + parkedDoneMarker + " (" + parkedDoneAdviceFor(status) + ")"
	return w + needsHumanSaid(labelErr)
}

// parkedGivenOffWarning is the lock.mode none warning (finishGivenOff) that a
// done release was given back on a bead a person parked, with its status.
func parkedGivenOffWarning(id, run, op, status string, labelErr error) string {
	return fmt.Sprintf("finished the release --reason done of %s by run %s (op %s) that lock.mode ref left owing its ledger display: the bead is %s, %s; %s", lock.ShowID(id), ShowRun(run), op, lock.Scrub(status), parkedGivenOffMarker, parkedDoneAdviceFor(status)) + needsHumanSaid(labelErr)
}

// parkedDoneMarker and parkedGivenOffMarker are the clauses the two parked-done
// warnings carry, which sweep reads to take such a warning back when it lists
// the bead pending.
const (
	parkedDoneMarker     = "so it got no bops:landing"
	parkedGivenOffMarker = "so it is given back with no bops:landing"
)

// takeBackReclaim finishes what a reclaiming claim left owing when it ended
// without taking the bead (refused, lost, failed): the needs-human label and
// the warning a person needs, as if the claim had not been a reclaim. It
// clears the debt either way. The caller holds the bead's lock.
func (e *Env) takeBackReclaim(ctx context.Context, taken bool, warnings *[]string) {
	owed := e.reclaimOwed
	e.reclaimOwed = nil
	if owed != nil && !taken {
		e.addWarning(warnings, owed(ctx))
	}
}

// isReclaim reports whether cmd is a claim of a bead with status that it can
// take (open or ready, as notClaimable allows): it finishes an earlier release
// of the bead and then claims the bead itself, so a warning that a person must
// close the bead, and the needs-human label that marks it, would be stale. A
// claim of a bead in any other parked status is refused after it finishes the
// release, so the bead still waits for a person and is warned and marked.
func (e *Env) isReclaim(cmd, status string) bool {
	return !e.resuming && (cmd == "claim" || cmd == "claim --force") && (status == "open" || status == "ready")
}

// dropParkedDoneWarnings removes from ws[from:] the parked-done warnings
// (parkedDoneMarker), those a command added before sweep found the bead
// pending: sweep closes it on a later pass, or a person's rework decides it.
func dropParkedDoneWarnings(ws *[]string, from int) {
	if from > len(*ws) {
		return
	}
	kept := (*ws)[:from]
	for _, w := range (*ws)[from:] {
		if !strings.Contains(w, parkedDoneMarker) && !strings.Contains(w, parkedGivenOffMarker) {
			kept = append(kept, w)
		}
	}
	*ws = kept
}

// parkedDoneAdviceFor is the advice for a done release given back on a bead
// with status: close-by-hand for the statuses a person sets by hand (blocked,
// deferred, open), and only what sweep does for any other status, which is
// not known to be one a person closes by hand.
func parkedDoneAdviceFor(status string) string {
	switch status {
	case "blocked", "deferred", "open":
		return parkedDoneAdvice
	}
	return parkedDoneNeutral
}

// parkedDoneNeutral is the advice for a status that is not blocked, deferred,
// open, in_progress or closed (a custom status).
const parkedDoneNeutral = "sweep reads in-progress beads only, so it will not close the bead when its merge request merges"

// needsHumanSaid is the clause that ends a parked-done warning: whether the
// needs-human label was added (labelErr nil) or why it was not.
func needsHumanSaid(labelErr error) string {
	if labelErr != nil {
		return "; adding the " + LabelNeedsHuman + " label failed, so nothing on the bead marks it for a person: " + lock.Scrub(labelErr.Error())
	}
	return "; the " + LabelNeedsHuman + " label was added, which takes it out of every loop's ready list"
}

// markParkedDone adds the needs-human label to id, a bead a release --reason
// done was given back on while parked, so that the bead leaves every loop's
// ready list and a person closes it after its merge request merges (bops-p79b).
// It is written on this machine's ledger before the push that publishes the
// give-back. A failure is returned for parkedDoneWarning to say: the release
// goes on.
func (e *Env) markParkedDone(ctx context.Context, id string) error {
	_, err := e.BD.Run(ctx, "label", "add", id, LabelNeedsHuman)
	if err != nil {
		e.event("release", id, "label_add", "failed", "", err)
	}
	return err
}

// parkedDoneAdvice is why a done release given back on a parked bead is a
// person's to close, and what they do.
const parkedDoneAdvice = "sweep reads in-progress beads only, so it will not be closed when its merge request merges: close it by hand once it does"

// settledDoneBy names, for parkedDoneWarning, an earlier release --reason
// done by run that a later command finished (doneOffProgress).
func settledDoneBy(run string) string {
	if run == "" {
		return "an earlier release --reason done, which this command finished"
	}
	return "the release --reason done by run " + ShowRun(run) + ", which this command finished"
}

// foreignClosedWarning is the warning that a done release's owed display was
// not written because the bead, closed, shows another run's claim
// (finishDone with the landing ref standing, ref; settleReleaseAs with it
// gone): its text, if any, is not on the ledger.
func foreignClosedWarning(id string, ref bool) string {
	w := lock.ShowID(id) + " is closed and shows another run's claim (reopened and claimed since), so the owed release --reason done display was not written and its hold is dropped, and what it left of its own on the bead is taken off"
	if ref {
		w += "; its landing ref is deleted"
	}
	return w
}

// foreignClosedWrittenWarning is the warning that a done release's display,
// written on this machine's ledger but not pushed, is left there while its
// landing ref is gone and the bead, closed, shows another run's claim: the
// hold is dropped, and nothing here supersedes the display.
func foreignClosedWrittenWarning(id string) string {
	return lock.ShowID(id) + " is closed and shows another run's claim (reopened and claimed since), and the release --reason done display written on this machine's ledger may not have been pushed (a hold with no display owed does not say whether it was): its hold is dropped, but a display left unpushed stays on this machine's ledger, where a later ledger push may publish it over that run's state"
}

// droppedForeignWritten reports whether warnings say a done release's
// display, written here and maybe not pushed, was left beside another run's
// claim on the closed bead (foreignClosedWrittenWarning).
func droppedForeignWritten(warnings []string, id string) bool {
	return slices.Contains(warnings, foreignClosedWrittenWarning(id))
}

// droppedForeign reports whether warnings say a done release's owed display
// of id was dropped beside another run's claim on the closed bead
// (foreignClosedWarning), with its landing ref standing or gone.
func droppedForeign(warnings []string, id string) bool {
	return slices.Contains(warnings, foreignClosedWarning(id, true)) || slices.Contains(warnings, foreignClosedWarning(id, false))
}

// addWarning is warnTo that leaves out a warning warnings already has.
func (e *Env) addWarning(warnings *[]string, w string) {
	if warnings == nil || !slices.Contains(*warnings, w) {
		e.warnTo(warnings, w)
	}
}

// doneOnClosed is the one place that decides what a release --reason done
// whose display is still owed gets on a bead this clone's ledger shows
// closed (bd close by hand, its landing ref still there), whether finishDone
// finishes it or the release reaches its display directly (releaseLocked,
// with the lock on or off). It writes the display as run's release under op,
// with text, minus bops:landing: the assignee and run: labels cleared and
// the bops:released comment added, so the bead no longer reads as claimed
// and the releasing run's repeat replays. A bops:landing a half-written
// display left is taken off, as sweep does after its close: sweep, reading
// in-progress beads only, would never take it off a closed bead. It clears
// ledger_pending and pushes nothing, nor drops the hold: the caller does
// both. A bead a sweep elsewhere closed on an earlier landing than run's
// latest (unjudgedLanding) is reopened instead (reopenUnjudged), and the
// caller writes the display as on a bead in progress. It reports whether
// the bead was closed, and so written here. A
// failed ledger read or write is an error, and the hold stays for a retry.
// cur is the bead as the caller read it under the bead's lock (the land
// check's read), or nil to read it here: one read decides both, so a second
// read that fails cannot let a closed bead get the display.
func (e *Env) doneOnClosed(ctx context.Context, id string, h runstate.Entry, cur *ledger.Issue, run, op, text string) (bool, error) {
	return e.doneOnClosedAs(ctx, id, h, cur, run, op, text, true)
}

// doneOnClosedAs is doneOnClosed that, with comment false, leaves out the
// bops:released comment: closedSincePush's cleanup, of a display already
// written whole, comment and all, before the close reached this clone.
func (e *Env) doneOnClosedAs(ctx context.Context, id string, h runstate.Entry, cur *ledger.Issue, run, op, text string, comment bool) (bool, error) {
	if cur == nil {
		var err error
		if cur, err = e.show(ctx, id); err != nil {
			return false, fmt.Errorf("the release --reason done of %s is not on the ledger yet: %w: %w", lock.ShowID(id), errDoneUnfinished, err)
		}
	}
	if cur.Status != "closed" {
		return false, nil
	}
	if comment && !e.foreignClaim(ctx, cur, id, h, run) {
		// A sweep elsewhere closed it on an earlier landing, merged in
		// before this display: reopened, it gets the display as usual.
		reopened, err := e.reopenUnjudged(ctx, id, cur, run, nil)
		if err != nil {
			return false, fmt.Errorf("the release --reason done of %s is not on the ledger yet: %w: %w", lock.ShowID(id), errDoneUnfinished, err)
		}
		if reopened || cur.Status != "closed" {
			return false, nil
		}
	}
	return true, e.giveBackShown(ctx, id, h, "", cur, run, "done", op, text, comment)
}

// giveBackShown is the ledger write of a release on a bead not in progress
// (closed, or set blocked, deferred or open by a person): the bops:released
// comment, as run's release with reason under op, with text (left out
// without comment), then the assignee and every run: label cleared and a
// half-written bops:landing taken off, with no status change and no label
// added. It clears ledger_pending, on holder's hold of id when holder (a
// run id) is set and on whichever run's otherwise, and pushes nothing, nor
// drops the hold. A failed write is an error (errDoneUnfinished for a done
// release).
func (e *Env) giveBackShown(ctx context.Context, id string, h runstate.Entry, holder string, cur *ledger.Issue, run, reason, op, text string, comment bool) error {
	var labels labelOps
	for _, r := range cur.LabelsWithPrefix("run:") {
		labels.remove = append(labels.remove, "run:"+r)
	}
	if cur.HasLabel("bops:landing") {
		labels.remove = append(labels.remove, "bops:landing")
	}
	// The comment first: one stopped part way still shows the claim, which
	// a finish (owesDoneOff with the lock off) reads as owed, at worst
	// writing the comment twice; the other order would leave a closed bead
	// showing nothing to tell a display owed from one never started.
	if comment {
		if err := e.addReleasedComment(ctx, id, releasedEvent(run, reason, op), text); err != nil {
			return fmt.Errorf("the release --reason %s of %s is not on the ledger yet: %w: %w", reason, lock.ShowID(id), unfinished(reason), err)
		}
	}
	update := append([]string{"update", id, "--assignee", ""}, labels.args()...)
	if _, err := e.BD.Run(ctx, update...); err != nil {
		return fmt.Errorf("the release --reason %s of %s is not on the ledger yet: %w: %w", reason, lock.ShowID(id), unfinished(reason), err)
	}
	if e.Store != nil {
		if err := e.Store.SetLedgerPendingOf(holder, id, false); err != nil {
			return &lock.Error{Code: lock.CodeJournal, Err: err}
		}
	}
	e.event("release", id, "ledger", cur.Status, h.SHA, nil)
	return nil
}

// errReleaseUnfinished is errDoneUnfinished for a release of another
// reason, which no command finishes later: it is not read as an owed done
// display.
var errReleaseUnfinished = errors.New("release not finished")

// unfinished is the sentinel a failed release write of reason wraps.
func unfinished(reason string) error {
	if reason == "done" {
		return errDoneUnfinished
	}
	return errReleaseUnfinished
}

// foreignClaim reports whether cur shows another run's claim: a run: label of
// a run other than the hold's own (holdRunOf), the release's that marked it
// (ReleaseRun) and run (when given), whose claim is newer than h's. The bead
// was then reopened and claimed since, and a done release's cleanup on a
// closed bead never touches that claim. A label whose newest bops:claimed
// comment is not newer than the hold's claim (claimedAfter) is a leftover (a
// lock-off or never-cleaned claim), not a claim: it never suppresses the
// display for good.
func (e *Env) foreignClaim(ctx context.Context, cur *ledger.Issue, id string, h runstate.Entry, run string) bool {
	return e.foreignClaimBy(ctx, cur, e.holdRunOf(id, h), h, run)
}

// foreignClaimBy is foreignClaim for the hold h of holder's run, which a
// caller that has the hold's run (cloneHold) gives rather than have it
// looked up.
func (e *Env) foreignClaimBy(ctx context.Context, cur *ledger.Issue, holder string, h runstate.Entry, run string) bool {
	since := h.ClaimTime()
	return slices.ContainsFunc(cur.LabelsWithPrefix("run:"), func(r string) bool {
		return r != holder && r != h.ReleaseRun && (run == "" || r != run) && e.claimedAfter(ctx, cur, r, since)
	})
}

// claimedAfter reports whether run's claim on cur may be newer than since,
// the time of a hold's claim: the newest bops:claimed comment naming run
// (its claimed_at= when sync wrote it late, else its creation, to the second)
// is after since. It says yes whenever it cannot tell: a hold with no claim
// time, comments that cannot be read, no such comment, or one with no time. A
// claim that may be newer is never overwritten.
func (e *Env) claimedAfter(ctx context.Context, cur *ledger.Issue, run string, since time.Time) bool {
	if since.IsZero() {
		return true
	}
	comments, ok := e.claimComments(ctx, cur)
	if !ok {
		return true
	}
	var newest time.Time
	found := false
	for _, c := range comments {
		if kind, f := eventFields(c.Text); kind == evClaimed && f["run"] == run {
			t := commentClaimTime(c)
			if t.IsZero() {
				return true // a comment of that run with no time hides behind none
			}
			if !found || t.After(newest) {
				newest, found = t, true
			}
		}
	}
	return !found || newest.Truncate(time.Second).After(since)
}

// claimComments is cur's comments, from the show when it read them all
// (CommentsRead), else read here; false when that read fails.
func (e *Env) claimComments(ctx context.Context, cur *ledger.Issue) ([]bdComment, bool) {
	if !cur.CommentsRead {
		cs, err := e.comments(ctx, cur.ID)
		return cs, err == nil
	}
	out := make([]bdComment, 0, len(cur.Comments))
	for _, c := range cur.Comments {
		at, _ := time.Parse(time.RFC3339Nano, c.CreatedAt) // one that does not parse is zero: no time
		out = append(out, bdComment{Text: c.Text, CreatedAt: at})
	}
	return out, true
}

// takeOwnOffBesideForeign is the narrowed give-back of a done release's owed
// display on a closed bead that shows another run's claim (foreignClaim): the
// display is not written, and the claim is left as it is, assignee and run:
// label both, but what this run left there is taken off, and the ledger
// pushed so that goes out: its own run: label (the hold's, the release's, or
// run's) and a bops:landing of its own landing (a half-written display's),
// never another run's. The bops:released comment is not written, nor taken
// back if a half-written display left it. A failed write or push is an error
// that keeps the hold, still owed, which the next command does again.
func (e *Env) takeOwnOffBesideForeign(ctx context.Context, id string, h runstate.Entry, cur *ledger.Issue, run string) error {
	if err := e.takeOwnLabelsOff(ctx, id, h, cur, run); err != nil {
		return err
	}
	if err := e.pushLedger(ctx); err != nil {
		return fmt.Errorf("the release --reason done of %s found the bead closed and showing another run's claim, and took its own leftovers off on this machine's ledger, which is not on the remote yet: %w: %w: %w", lock.ShowID(id), errReleasePush, errDoneUnfinished, err)
	}
	return nil
}

// takeOwnLabelsOff is takeOwnOffBesideForeign's local write, with no push:
// lock.mode none pushes nothing here (finishGivenOff).
func (e *Env) takeOwnLabelsOff(ctx context.Context, id string, h runstate.Entry, cur *ledger.Issue, run string) error {
	holder := e.holdRunOf(id, h)
	own := func(r string) bool { return r != "" && (r == holder || r == h.ReleaseRun || r == run) }
	var labels labelOps
	for _, r := range cur.LabelsWithPrefix("run:") {
		if own(r) {
			labels.remove = append(labels.remove, "run:"+r)
		}
	}
	if cur.HasLabel("bops:landing") {
		if landed, err := cur.Landed(); err == nil && len(landed) > 0 && own(landed[len(landed)-1].Run) {
			labels.remove = append(labels.remove, "bops:landing")
		}
	}
	if !labels.empty() {
		if _, err := e.BD.Run(ctx, append([]string{"update", id}, labels.args()...)...); err != nil {
			return fmt.Errorf("the release --reason done of %s found the bead closed and showing another run's claim, and its own leftovers are not off the ledger yet: %w: %w", lock.ShowID(id), errDoneUnfinished, err)
		}
	}
	return nil
}

// holdRunOf is the run whose hold h is: this run's when its journal holds h
// for id, else the run of this clone whose hold of id is h (a stranded one
// before a live one), else holdRun's. holdRun alone is the first hold of id
// in the clone, so a legacy hold (no ReleaseRun) beside a live sibling's
// would read its own run: label as another run's.
func (e *Env) holdRunOf(id string, h runstate.Entry) string {
	if e.Run != nil && e.Run.ID != "" {
		if mine, ok := e.Run.Held[id]; ok && mine == h {
			return e.Run.ID
		}
	}
	found := ""
	for _, x := range e.holds() {
		if x.ID == id && x.Entry == h {
			if x.Stranded {
				return x.Run
			}
			if found == "" {
				found = x.Run
			}
		}
	}
	if found != "" {
		return found
	}
	return e.holdRun(id)
}

// errClosedCleanup marks a done release whose display is pushed but whose
// check for a close another clone pushed meanwhile, or the cleanup that
// check found owed, did not finish: the display itself is not owed.
var errClosedCleanup = errors.New("close-elsewhere cleanup not finished")

// closedSincePush checks a done release's display, written with
// bops:landing on a bead this clone's ledger showed in progress, once it is
// pushed: the push's retry pull, or another process on this clone's ledger,
// may have merged in a close made in another clone (bd close by hand),
// leaving bops:landing on a closed bead,
// which sweep, reading in-progress beads only, would never take off. A
// close that is a sweep's of an earlier landing than run's latest (one
// that took bops:landing off, merged in under that landing) is not cleaned
// up but reopened (reopenReleased), keeping bops:landing for a later sweep
// to judge that landing, with a warning to warnings (nil: the command's
// document). On any other closed bead with bops:landing, doneOnClosed takes
// bops:landing (and any run label of run's) off
// and clears the assignee, without a second bops:released comment, and the
// ledger is pushed again. Another run's claim shown (the bead reopened and
// claimed since) is left, as is a bead bd says does not exist. A failed
// read, write or push is an error (errClosedCleanup): finishDone and
// releaseDone keep the hold, its display written, so the next command or
// sync checks again; a release that keeps no hold (releaseDisplayAs) only
// warns.
func (e *Env) closedSincePush(ctx context.Context, id string, h runstate.Entry, run string, warnings *[]string) error {
	cur, err := e.show(ctx, id)
	if err != nil {
		if beadMissing(err) {
			return nil
		}
		return fmt.Errorf("the release --reason done of %s is pushed, but its bead could not be read again to check for a close another clone pushed meanwhile: %w: %w: %w", lock.ShowID(id), errClosedCleanup, errDoneUnfinished, err)
	}
	if cur.Status != "closed" || e.foreignClaim(ctx, cur, id, h, run) {
		return nil
	}
	if l, ok := e.unjudgedLanding(cur, run); ok {
		return e.reopenReleased(ctx, id, cur, l, warnings)
	}
	if !cur.HasLabel("bops:landing") {
		return nil
	}
	if _, err := e.doneOnClosedAs(ctx, id, h, cur, run, "", "", false); err != nil {
		return fmt.Errorf("the release --reason done of %s met a close another clone pushed, and its cleanup is not on the ledger yet: %w: %w: %w", lock.ShowID(id), errClosedCleanup, errDoneUnfinished, err)
	}
	if err := e.pushLedger(ctx); err != nil {
		return fmt.Errorf("the release --reason done of %s met a close another clone pushed, and its cleanup is on this machine's ledger but not on the remote yet: %w: %w: %w: %w", lock.ShowID(id), errClosedCleanup, errReleasePush, errDoneUnfinished, err)
	}
	return nil
}

// unjudgedLanding returns cur's latest landed record when it is run's (the
// landing a done release of run gives back) and cur, closed, carries
// sweep's close of an earlier landing (sweptOnEarlier): a sweep elsewhere
// closed the bead, and took bops:landing off, before this landing reached
// that clone, and a pull merged the close in under it, so no one judged it.
func (e *Env) unjudgedLanding(cur *ledger.Issue, run string) (ledger.Landed, bool) {
	landed, err := cur.Landed()
	if err != nil || len(landed) == 0 {
		return ledger.Landed{}, false
	}
	l := landed[len(landed)-1]
	return l, run != "" && l.Run == run && sweptOnEarlier(cur, l)
}

// reopenReleased is closedSincePush's answer to a closed bead whose latest
// landing l, given back by a done release, no sweep judged
// (unjudgedLanding): instead of the close's cleanup, the bead goes back to
// in_progress with bops:landing (reopenLanding), as the done display left
// it, with a warning (to warnings, or nil for the command's own document),
// and the ledger is pushed again, re-checked as land's push is. A bead
// moved off closed meanwhile is left. A failed reopen or push is an error
// (errClosedCleanup), and the hold that retries it is kept.
func (e *Env) reopenReleased(ctx context.Context, id string, cur *ledger.Issue, l ledger.Landed, warnings *[]string) error {
	reopened, err := e.reopenUnjudged(ctx, id, cur, l.Run, warnings)
	if err != nil {
		return fmt.Errorf("the release --reason done of %s: %w: %w: %w", lock.ShowID(id), errClosedCleanup, errDoneUnfinished, err)
	}
	if !reopened {
		return nil
	}
	recheck := func() bool {
		c, err := e.show(ctx, id)
		if err != nil {
			return false
		}
		again, err := e.reopenUnjudged(ctx, id, c, l.Run, warnings)
		return err == nil && again
	}
	if err := e.pushRechecking(ctx, recheck); err != nil {
		return fmt.Errorf("the release --reason done of %s reopened its bead after a sweep close of an earlier landing, and the reopen is on this machine's ledger but not on the remote yet: %w: %w: %w: %w", lock.ShowID(id), errClosedCleanup, errReleasePush, errDoneUnfinished, err)
	}
	return nil
}

// unjudged reports whether cur shows a landing of run's no sweep judged
// (unjudgedLanding).
func (e *Env) unjudged(cur *ledger.Issue, run string) bool {
	_, ok := e.unjudgedLanding(cur, run)
	return ok
}

// reopenUnjudged reopens cur, a bead read closed, when its latest landing
// is run's and no sweep judged it (unjudgedLanding): back to in_progress
// with bops:landing (reopenLanding), cur's status updated to match, a
// warning to warnings (nil: the command's document) and the event logged.
// It pushes nothing. It reports whether it reopened the bead; one moved off
// closed meanwhile is not, and is left, cur read again so the caller acts
// on it as it is now. A failed reopen is an error naming the command to
// run.
func (e *Env) reopenUnjudged(ctx context.Context, id string, cur *ledger.Issue, run string, warnings *[]string) (bool, error) {
	l, ok := e.unjudgedLanding(cur, run)
	if !ok {
		return false, nil
	}
	moved, err := e.reopenLanding(ctx, id, cur, false)
	if err != nil {
		return false, fmt.Errorf("a sweep elsewhere closed %s on an earlier landing, merged in under this run's landing, and the bead could not be reopened for it (run bd update %s --status in_progress --add-label bops:landing): %w", lock.ShowID(id), lock.ShowID(id), err)
	}
	if moved {
		// Moved off closed since the read: the caller goes on from the
		// bead as it is now.
		c, err := e.show(ctx, id)
		if err != nil {
			return false, fmt.Errorf("%s moved off closed while it was being reopened, and could not be read again: %w", lock.ShowID(id), err)
		}
		*cur = *c
		return false, nil
	}
	cur.Status = "in_progress"
	if !cur.HasLabel("bops:landing") {
		cur.Labels = append(cur.Labels, "bops:landing")
	}
	e.event("release", id, "reopen", "reopened", "", nil)
	e.warnTo(warnings, lock.ShowID(id)+": a sweep elsewhere closed it on an earlier landing before this run's landing ("+showSHA(l.SHA)+" via "+ShowRef(l.Ref)+") reached it, and a pull merged that close in under that landing, so the release reopened it to in_progress with bops:landing, keeping that landing for a later sweep to judge")
	return true, nil
}

// warnTo adds w to warnings, or with nil passes it to PushWarn for the
// command's document: a release finished by another command (finishDone)
// has no warnings of its own.
func (e *Env) warnTo(warnings *[]string, w string) {
	switch {
	case warnings != nil:
		*warnings = append(*warnings, w)
	case e.PushWarn != nil:
		e.PushWarn(w)
	}
}

// writeOwedDone is finishDone's display write: it writes the display a
// release --reason done still owes on this machine's ledger, as the release
// that marked the hold (see finishDone for whose run, op and text), and
// clears ledger_pending. It pushes nothing.
func (e *Env) writeOwedDone(ctx context.Context, id string, h runstate.Entry, op, text string) error {
	return e.writeOwedDoneAs(ctx, id, h, "", op, text)
}

// writeOwedDoneAs is writeOwedDone for a hold held by holder, the run whose
// release it is when none was recorded; "" looks it up (holdRun). It clears
// ledger_pending on holder's hold of id when holder is set, and on whichever
// run's otherwise.
func (e *Env) writeOwedDoneAs(ctx context.Context, id string, h runstate.Entry, holder, op, text string) error {
	run, op, text := e.owedDoneAs(id, h, holder, op, text)
	if err := e.releaseDisplayAs(ctx, id, run, "done", text, op, false); err != nil {
		return fmt.Errorf("the release --reason done of %s is not on the ledger yet: %w: %w", lock.ShowID(id), errDoneUnfinished, err)
	}
	if e.Store != nil {
		if err := e.Store.SetLedgerPendingOf(holder, id, false); err != nil {
			return &lock.Error{Code: lock.CodeJournal, Err: err}
		}
	}
	e.event("release", id, "ledger", "written", h.SHA, nil)
	return nil
}

// owedDoneAs is the run, op and text h's owed display is written with (see
// finishDone): this run's op and text when the release is this run's and
// op is given, or else the op owedDoneBy finds and no text.
func (e *Env) owedDoneAs(id string, h runstate.Entry, holder, op, text string) (string, string, string) {
	run, owed := e.owedDoneBy(id, h, holder)
	if op == "" || run != e.Run.ID {
		op, text = owed, ""
	}
	return run, op, text
}

// owedDoneBy is the run whose release --reason done h's owed display is
// written as, and the op it is written under when that run's own op is not
// at hand: the ones the release recorded, or else the hold's own run (holder,
// or when that is "" the one holdRun finds) and the op id of a release
// without text.
func (e *Env) owedDoneBy(id string, h runstate.Entry, holder string) (run, op string) {
	run, op = h.ReleaseRun, h.ReleaseOp
	if !opIDPattern.MatchString(run) || !opIDPattern.MatchString(op) {
		run, op = holder, "" // none recorded, or not fit for an event line
		if run == "" {
			run = e.holdRunOf(id, h)
		}
	}
	if op == "" {
		op, _ = opID("", "release", id, run, "done", "") // no given op, so no error
	}
	return run, op
}

// holdRun is the run in this clone holding id, this run when none does.
func (e *Env) holdRun(id string) string {
	for _, h := range e.holds() {
		if h.ID == id {
			return h.Run
		}
	}
	return e.Run.ID
}

func (e *Env) sleepFor(d time.Duration) {
	if e.Sleep != nil {
		e.Sleep(d)
		return
	}
	time.Sleep(d)
}

// sleepCtx waits d like sleepFor but ends early when ctx is done, and reports
// whether ctx was still live afterwards. An injected Sleep runs to its end;
// the answer is read from ctx once it returns.
func (e *Env) sleepCtx(ctx context.Context, d time.Duration) bool {
	if e.Sleep != nil {
		e.Sleep(d)
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return ctx.Err() == nil
	}
}

// holds is every hold of this clone, as the state file read last has them.
func (e *Env) holds() []runstate.Hold {
	if e.Store == nil {
		return nil
	}
	return e.Store.Holds()
}

// noBeadLockWarning is holdBead's warning where file locks are missing.
const noBeadLockWarning = "bead lock unavailable: the bops state directory's file system has no file locks, so two bops processes on this machine could work on one bead at once"

func (e *Env) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now().UTC()
}

func (e *Env) staleAfter() time.Duration {
	if e.StaleAfter == 0 {
		return 2 * time.Hour
	}
	return e.StaleAfter
}

func (e *Env) caps() map[string]bool {
	m := map[string]bool{}
	for _, c := range e.Run.Caps {
		m[c] = true
	}
	return m
}

// ErrPrecondition means a write refused to run because it could not
// verify its precondition (exit 1, fail closed).
var ErrPrecondition = errors.New("precondition not met")

// ---------------------------------------------------------------- next

// Candidate is one `next` result.
type Candidate struct {
	ID             string   `json:"id"`
	Title          string   `json:"title"`
	Priority       int      `json:"priority"`
	Type           string   `json:"type"`
	Workable       bool     `json:"workable"`
	Why            []string `json:"why"`
	WhyNot         []string `json:"why_not"`
	BlockedByGates []string `json:"blocked_by_gates"`
	Parent         string   `json:"parent,omitempty"`
	// Touches is the paths the bead declares with touches: labels.
	Touches []string `json:"touches,omitempty"`
	// active: the bead's parent has work in progress, which next orders
	// first within a priority; claim --next rotates only among beads that
	// agree on it and on priority.
	active bool
	// commented: the bead has comments, so W17 has something to read.
	commented bool
}

// NextOut is the `next` output.
type NextOut struct {
	Candidates     []Candidate `json:"candidates"`
	ExcludedCount  int         `json:"excluded_count"`
	LedgerRevision string      `json:"ledger_revision"`
	Warnings       []string    `json:"warnings,omitempty"`
	// ScreenDown: --avoid-conflicts could not read the live claims (or,
	// under lock.mode ref, fetch the claim refs), so every
	// candidate is unworkable (whyScreenDown). A caller tells a transient
	// read failure from an empty queue by it, and retries.
	ScreenDown bool `json:"screen_down,omitempty"`
}

// NextOpts are the `next` arguments.
type NextOpts struct {
	N                 int
	IncludeUnworkable bool
	// Local skips refreshing the claim refs from the lock remote, for a caller
	// that has just fetched them (session-start, after its sync).
	Local bool
	// AvoidConflicts excludes a candidate whose touches: paths overlap a
	// live claim's, or an earlier workable candidate's in this answer
	// (advisory; a bead that declares none never conflicts).
	AvoidConflicts bool
	// Pending names beads an orchestrator has dispatched but whose claims
	// have not landed: with AvoidConflicts their touches: paths screen
	// candidates as a live claim's do ("pending" in why_not), and they are
	// not offered themselves.
	Pending []string
	// claimsOnly limits AvoidConflicts to live claims, for claim's callers:
	// they take one bead, so candidates do not screen each other.
	claimsOnly bool
	// unordered skips the in-progress list, which without AvoidConflicts only
	// orders candidates, for a caller that just counts them (session-start).
	unordered bool
	// noHistory skips reading the answered candidates' comments for W17, for
	// a caller that does not show the candidates.
	noHistory bool
}

// warnClaimsUnread opens next's warning that it could not read the claim
// refs, so W14 screened nothing.
const warnClaimsUnread = "could not read local claims: "

// warnScreenDown opens next's warning that --avoid-conflicts could not read
// the live claims (the in-progress list, or the claim refs under lock.mode
// ref), and whyScreenDown is the why_not it then gives every candidate: the
// screen fails closed rather than pass beads it could not check.
const (
	warnScreenDown = "--avoid-conflicts could not read live claims, so no candidate is workable: "
	whyScreenDown  = "screen: --avoid-conflicts could not read live claims (fails closed; see warnings)"
)

// A claim-ref fetch that met ref_contention (another git process on this
// clone, a worktree of it, held a ref's lock, the packed-refs lock or the
// reftable stack's) is retried up to fetchContentionRetries times, each after
// a wait drawn at random from fetchContentionWaitMin to fetchContentionWaitMax
// (SPEC.md §5). The jitter keeps fetches that collided from retrying in step
// and colliding again; a stale lock file, left by a git that died, is met on
// every try. Either way the screen then fails closed.
const (
	fetchContentionRetries = 2
	fetchContentionWaitMin = 250 * time.Millisecond
	fetchContentionWaitMax = 750 * time.Millisecond
)

// fetchContentionWait is one retry's wait, in [fetchContentionWaitMin,
// fetchContentionWaitMax].
func fetchContentionWait() time.Duration {
	return fetchContentionWaitMin + rand.N(fetchContentionWaitMax-fetchContentionWaitMin+1)
}

// fetchClaims refreshes the local copy of the claim refs, retrying a fetch
// that met another git process's lock on this clone's ref store
// (ref_contention) up to fetchContentionRetries times, so parallel runs
// racing for beads do not fail the --avoid-conflicts screen closed on each
// other. The waits go through Env.Sleep, so tests need not sleep, and end
// early, with no further fetch, when ctx is done.
func (e *Env) fetchClaims(ctx context.Context) error {
	err := e.Lock.Fetch(ctx)
	for try := 0; try < fetchContentionRetries && lock.CodeOf(err) == lock.CodeContention && ctx.Err() == nil; try++ {
		// The time left must cover every wait still to come, at its longest;
		// it reserves nothing for the fetches themselves.
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < time.Duration(fetchContentionRetries-try)*fetchContentionWaitMax {
			return err
		}
		if !e.sleepCtx(ctx, fetchContentionWait()) {
			return err // cancelled mid-wait: no further fetch, the screen fails closed
		}
		err = e.Lock.Fetch(ctx)
	}
	return err
}

// Next implements SPEC.md §5: filter `bd ready` through Lint and the claim
// refs (W14), then order.
func Next(ctx context.Context, env *Env, o NextOpts) (*NextOut, error) {
	if o.N <= 0 {
		o.N = 3
	}
	raw, err := env.BD.Run(ctx, "ready", "--limit", "0", "--json")
	if err != nil {
		return nil, err
	}
	ready, err := ledger.DecodeIssues(raw)
	if err != nil {
		return nil, err
	}
	// Parents with an in-progress sibling come first in the ordering.
	var inProgress []ledger.Issue
	var listErr error
	if !o.unordered || o.AvoidConflicts {
		inProgress, listErr = listInProgress(ctx, env)
	}
	activeParents := map[string]bool{}
	for _, i := range inProgress {
		if i.Parent != "" {
			activeParents[i.Parent] = true
		}
	}
	lenv := LintEnv{Pool: env.Run.Pool, Caps: env.caps(), Now: env.now(), StaleAfter: env.staleAfter(), HoldFor: env.HoldFor, BlockingLabels: env.BlockingLabels}
	out := &NextOut{Candidates: []Candidate{}}
	if listErr != nil { // next still answers: without the list it loses the ordering step, and the conflict screen fails closed
		out.Warnings = append(out.Warnings, "ordering ignores work in progress: "+lock.Scrub(listErr.Error()))
		if o.AvoidConflicts {
			out.Warnings = append(out.Warnings, warnScreenDown+"in-progress list: "+lock.Scrub(listErr.Error()))
			out.ScreenDown = true
		}
	}
	// bd ready never returns a bead behind an open gate, so W05 can only
	// explain one that next looks up itself: with --include-unworkable, the
	// beads open gates alone hold back. They were never in bd ready, so they
	// do not count in excluded_count.
	gated := map[string]bool{}
	if o.IncludeUnworkable {
		beads, gates, err := gatedBeads(ctx, env)
		if err != nil {
			out.Warnings = append(out.Warnings, "gated beads not listed: "+lock.Scrub(err.Error()))
		}
		lenv.OpenGates = gates
		for _, b := range beads {
			gated[b.ID] = true
		}
		ready = append(ready, beads...)
	}
	claims := map[string]lock.Ref{}
	refsRead := true // false when the claim refs could not be read: no claim is called stale
	if env.LockOff {
		out.Warnings = append(out.Warnings, lock.OffWarning)
	} else if env.Lock != nil {
		// The ledger lags the refs: a bead another machine has claimed reads
		// open here until its ledger push lands and this clone pulls. One
		// fetch brings every claim ref, with its holder, so W14 skips it.
		// With --avoid-conflicts a failed fetch fails the screen closed: the
		// last sync's copy misses claims made on other machines since, so
		// it could pass a candidate that overlaps one. Local (session-start,
		// after a sync that worked) skips the fetch on purpose.
		if !o.Local {
			if err := env.fetchClaims(ctx); err != nil {
				if o.AvoidConflicts {
					out.Warnings = append(out.Warnings, warnScreenDown+"claim refs not refreshed: "+lock.Scrub(err.Error()))
					out.ScreenDown = true
				} else {
					out.Warnings = append(out.Warnings, "claim refs not refreshed, W14 uses the last sync's copy: "+lock.Scrub(err.Error()))
				}
			}
		}
		seen, err := env.Lock.Seen(ctx)
		if err != nil {
			out.Warnings = append(out.Warnings, warnClaimsUnread+lock.Scrub(err.Error()))
			refsRead = false
			if o.AvoidConflicts {
				out.Warnings = append(out.Warnings, warnScreenDown+"claim refs: "+lock.Scrub(err.Error()))
				out.ScreenDown = true
			}
		}
		for _, r := range seen {
			claims[r.ID] = r
		}
	}
	var live map[string][]string
	var liveOrder []string
	var liveStale map[string]bool
	var claimedIDs map[string]bool // every live claim, paths declared or not
	if o.AvoidConflicts {
		claimed := liveClaims(inProgress, ready, claims)
		live = touchesOf(claimed)
		claimedIDs = map[string]bool{}
		for _, i := range claimed {
			claimedIDs[i.ID] = true
		}
		out.Warnings = append(out.Warnings, pitfallWarnings(claimed, "claimed")...)
		for id := range live {
			liveOrder = append(liveOrder, id)
		}
		sort.Strings(liveOrder)
		liveStale = staleLive(live, inProgress, claims, refsRead, lenv)
		out.Warnings = append(out.Warnings, wholeRepoWarnings(live, liveOrder, "claimed")...)
	}
	var pending map[string][]string
	var pendingOrder []string
	var pendingNamed map[string]bool
	if o.AvoidConflicts && len(o.Pending) > 0 {
		var failed error
		pending, pendingNamed, failed = env.pendingTouches(ctx, o.Pending, claimedIDs, inProgress, ready, &out.Warnings)
		if failed != nil {
			out.Warnings = append(out.Warnings, warnScreenDown+"pending beads: "+lock.Scrub(failed.Error()))
			out.ScreenDown = true
		}
		pendingOrder = slices.Sorted(maps.Keys(pending))
		out.Warnings = append(out.Warnings, wholeRepoWarnings(pending, pendingOrder, "pending")...)
	}
	type scored struct {
		c Candidate
		i ledger.Issue
	}
	var all []scored
	for _, i := range ready {
		if i.IssueType == "epic" {
			out.ExcludedCount++
			if !o.IncludeUnworkable {
				continue
			}
		}
		lr := Lint(&i, lenv)
		c := Candidate{ID: i.ID, Title: i.Title, Priority: i.Priority, Type: i.IssueType, Workable: lr.Workable,
			Why: lr.Passes, WhyNot: []string{}, BlockedByGates: []string{}, Parent: i.Parent, Touches: touches(&i),
			active: activeParents[i.Parent], commented: i.CommentCount > 0}
		if i.IssueType == "epic" {
			c.Workable = false
			c.WhyNot = append(c.WhyNot, "epic: agents work leaves, not epics")
		}
		for _, f := range lr.Fails {
			c.WhyNot = append(c.WhyNot, f.ID+": "+f.Rule)
			if f.ID == "W05" {
				c.BlockedByGates = lenv.OpenGates[i.ID]
			}
		}
		for _, w := range lr.Warns {
			c.Why = append(c.Why, w.ID+" (warn): "+w.Rule)
		}
		if r, ok := claims[i.ID]; ok && r.Run != env.Run.ID {
			c.Workable = false
			c.WhyNot = append(c.WhyNot, fmt.Sprintf("W14: claimed by %s", orDash(ShowActor(r.Actor))))
		}
		if pendingNamed[i.ID] {
			c.Workable = false
			c.WhyNot = append(c.WhyNot, "pending: named in --pending")
		}
		if out.ScreenDown {
			c.Workable = false
			c.WhyNot = append(c.WhyNot, whyScreenDown)
		} else if o.AvoidConflicts && len(c.Touches) > 0 {
			if why := conflict(i.ID, c.Touches, live, liveOrder, "claimed", liveStale); why != "" {
				c.Workable = false
				c.WhyNot = append(c.WhyNot, why)
			} else if why := conflict(i.ID, c.Touches, pending, pendingOrder, "pending", nil); why != "" {
				c.Workable = false
				c.WhyNot = append(c.WhyNot, why)
			}
		}
		if !c.Workable {
			if i.IssueType != "epic" && !gated[i.ID] {
				out.ExcludedCount++
			}
			if !o.IncludeUnworkable {
				continue
			}
		}
		all = append(all, scored{c, i})
	}
	// claim --next's spread reads tiers from this order: keep workable,
	// priority and the started-epic key first, and in that order.
	order := func(a, b int) bool {
		x, y := all[a], all[b]
		if x.c.Workable != y.c.Workable {
			return x.c.Workable
		}
		if x.i.Priority != y.i.Priority {
			return x.i.Priority < y.i.Priority
		}
		xa, ya := activeParents[x.i.Parent], activeParents[y.i.Parent]
		if xa != ya {
			return xa
		}
		if !x.i.CreatedAt.Equal(y.i.CreatedAt) {
			return x.i.CreatedAt.Before(y.i.CreatedAt)
		}
		return x.i.ID < y.i.ID
	}
	sort.SliceStable(all, order)
	// Candidates in one answer screen each other: an orchestrator may fill
	// several slots from it. Walking in order, a workable candidate whose
	// paths overlap an earlier one still workable is not, until the answer
	// holds N workable ones; beads after those are not in it.
	if o.AvoidConflicts && !o.claimsOnly {
		earlier := map[string][]string{}
		var earlierOrder []string
		shown, dropped := 0, false
		for k := range all {
			c := &all[k].c
			if !c.Workable {
				break // workable ones sort first
			}
			if shown == o.N {
				break
			}
			if why := conflict(c.ID, c.Touches, earlier, earlierOrder, "candidate", nil); why != "" {
				c.Workable = false
				c.WhyNot = append(c.WhyNot, why)
				out.ExcludedCount++
				dropped = true
				continue
			}
			shown++
			if len(c.Touches) > 0 {
				earlier[c.ID] = c.Touches
				earlierOrder = append(earlierOrder, c.ID)
			}
		}
		if dropped {
			if o.IncludeUnworkable {
				sort.SliceStable(all, order)
			} else {
				all = slices.DeleteFunc(all, func(s scored) bool { return !s.c.Workable })
			}
		}
	}
	for k, s := range all {
		if k >= o.N {
			break
		}
		out.Candidates = append(out.Candidates, s.c)
	}
	if !o.noHistory {
		env.warnGivenBack(ctx, out)
	}
	// A command cancelled or out of time is an error, not a screen to
	// retry: the read that failed closed most likely met the deadline.
	if out.ScreenDown && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return out, nil
}

// givenBackBatch is how many candidates one comments read asks for.
const givenBackBatch = 50

// warnGivenBack adds W17 to the why of each candidate given back too often.
// It reads the comments of the candidates in the answer only, in one bd show
// for a normal answer, as no list carries them. It only warns, so a read that
// fails is a warning too and the answer stands.
func (e *Env) warnGivenBack(ctx context.Context, out *NextOut) {
	at := map[string]int{}
	var ids []string
	for k, c := range out.Candidates {
		if c.commented && lock.ValidateID(c.ID) == nil {
			at[c.ID] = k
			ids = append(ids, c.ID)
		}
	}
	for batch := range slices.Chunk(ids, givenBackBatch) {
		raw, err := e.BD.Run(ctx, append(append([]string{"show"}, batch...), "--json", "--include-comments")...)
		var beads []ledger.Issue
		if err == nil {
			beads, err = ledger.DecodeIssues(raw)
		}
		if err != nil {
			out.Warnings = append(out.Warnings, "W17 not checked, the candidates' comments could not be read: "+lock.Scrub(err.Error()))
			return
		}
		for _, b := range beads {
			if w := givenBackWarning(b.Comments); w != "" {
				if k, ok := at[b.ID]; ok {
					out.Candidates[k].Why = append(out.Candidates[k].Why, "W17 (warn): "+w)
				}
			}
		}
	}
}

// listInProgress is every in-progress bead: their parents order next, and
// their touches: paths screen conflicts.
func listInProgress(ctx context.Context, env *Env) ([]ledger.Issue, error) {
	raw, err := env.BD.Run(ctx, "list", "--status", "in_progress", "--limit", "0", "--json")
	if err != nil {
		return nil, err
	}
	return ledger.DecodeIssues(raw)
}

// ---------------------------------------------------------------- note

// NoteOut is the `note` output.
type NoteOut struct {
	ID        string   `json:"id"`
	Outcome   string   `json:"outcome"`
	CommentID string   `json:"comment_id,omitempty"`
	Warnings  []string `json:"warnings"`
	Holder    *Holder  `json:"holder,omitempty"`
	Reason    string   `json:"reason,omitempty"`
	SavedTo   string   `json:"saved_to,omitempty"` // where a refused note's text went
	OpID      string   `json:"op_id,omitempty"`
	Replayed  bool     `json:"replayed,omitempty"` // op_id was already recorded; nothing written
	// Next says what to do instead, on a note refused because the ledger
	// shows the bead closed.
	Next string `json:"next,omitempty"`
}

// Negative reports a run that worked and an answer of no.
func (o *NoteOut) Negative() bool { return o != nil && negative(o.Outcome) }

// OutcomeNoted and OutcomeLanded are the successes of note and land.
const (
	OutcomeNoted  = "noted"
	OutcomeLanded = "landed"
)

// noteEndings are the prefixes a note's last paragraph should start with,
// so a fresh agent can resume from it (W09).
var noteEndings = []string{"NEXT:", "BLOCKER:", "KEY DECISION:", "REF:"}

// Note records where this run has got to and keeps the claim. The text goes
// to bd through a private file, never as a command-line argument.
func Note(ctx context.Context, env *Env, id, text string) (*NoteOut, error) {
	return NoteOp(ctx, env, id, text, "")
}

// NoteOp is Note with an operation id (see opid.go); "" derives one from the
// run and text. A note whose op id this run already recorded on the bead
// writes no comment and sets replayed: while this run holds the bead it still
// refreshes the claim and heartbeats (noted); otherwise it answers refused or
// lost.
func NoteOp(ctx context.Context, env *Env, id, text, op string) (*NoteOut, error) {
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("%w: note text is empty", ErrPrecondition)
	}
	if err := lock.ValidateID(id); err != nil {
		return nil, err
	}
	op, err := opID(op, "note", id, env.Run.ID, text)
	if err != nil {
		return nil, err
	}
	out := &NoteOut{ID: id, Warnings: []string{}, OpID: op}
	// While another process works on the bead, this run cannot tell whether
	// it still holds it, so the note waits; its text is kept at saved_to.
	unlock, err := env.holdBead(ctx, "note", id, &out.Warnings)
	if err != nil {
		return out.refuse(OutcomeError, lock.Scrub(err.Error()), nil, text), err
	}
	defer unlock()
	// A repeat finds its comment before the hold check: the hold may have
	// gone since the note landed. The answer is then refused or lost, as
	// for any note, with replayed set: the text is on the bead already.
	rec, err := env.findOp(ctx, id, evNote, op)
	if err != nil {
		out.Warnings = append(out.Warnings, "earlier notes not checked for op "+op+": "+lock.Scrub(err.Error()))
	}
	if _, err := env.finishReleaseOrWarn(ctx, "note", id, &out.Warnings, false); err != nil {
		return out.refuse(OutcomeError, lock.Scrub(err.Error()), nil, text), err
	}
	held := env.holdsHere(id)
	if rec != nil {
		out.Outcome, out.Replayed, out.CommentID = OutcomeNoted, true, string(rec.comment.ID)
		out.Warnings = append(out.Warnings, replayNote(op))
		if !held {
			out.Outcome, out.Reason = OutcomeRefused, id+" is not held by this run"
			return out, nil
		}
	} else if !held {
		return out.refuse(OutcomeRefused, id+" is not held by this run", nil, text), nil
	}
	// A bead closed by hand is not kept: a claim ref refreshed after the
	// close is newer than the bead's last ledger change, which gc reads as
	// a reopened bead's claim. A failed read is a warning, as a note must
	// still work when it can.
	if cur, err := env.show(ctx, id); err != nil {
		out.Warnings = append(out.Warnings, "ledger status not checked: "+lock.Scrub(err.Error()))
	} else if cur.Status == "closed" {
		out.Next = closedNext(cur)
		env.event("note", id, "ledger_check", "closed", "", nil)
		if out.Replayed {
			out.Outcome, out.Reason = OutcomeRefused, closedReason(id)
			return out, nil
		}
		return out.refuse(OutcomeRefused, closedReason(id), nil, text), nil
	}
	// A network failure is only a warning, because a note must work offline.
	// A replay still keeps the claim alive, as a note does; it writes no comment.
	switch r := env.refreshRef(ctx, "note", id, OutcomeNoted, &out.Warnings); r.outcome {
	case refreshLost:
		if out.Replayed {
			out.Outcome, out.Holder, out.Reason = OutcomeLost, r.holder, id+" is no longer held by this run"
			return out, nil
		}
		out.refuse(OutcomeLost, id+" is no longer held by this run", r.holder, text)
		return out, nil
	case refreshFailed:
		out.Warnings = append(out.Warnings, "claim not refreshed: "+lock.Scrub(r.err.Error()))
	}
	if out.Replayed {
		if _, err := env.BD.Run(ctx, "heartbeat", id); err != nil {
			out.Warnings = append(out.Warnings, "heartbeat failed: "+lock.Scrub(err.Error()))
		}
		return out, nil
	}
	path, cleanup, err := writeTemp(notePrefix + env.Run.ID + " op=" + op + "\n" + text)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	added, err := env.BD.Run(ctx, "comments", "add", id, "-f", path, "--json")
	if err != nil {
		return nil, err
	}
	out.Outcome = OutcomeNoted
	if out.CommentID, err = ledger.DecodeCommentID(added); err != nil {
		out.Warnings = append(out.Warnings, "note saved, but its comment id is unknown: "+lock.Scrub(err.Error()))
	}
	if !endsWithHandoff(text) {
		out.Warnings = append(out.Warnings, "W09: last paragraph should start with "+strings.Join(noteEndings, " "))
	}
	// The comment is already saved, so a lost lease is reported, not fatal.
	if _, err := env.BD.Run(ctx, "heartbeat", id); err != nil {
		out.Warnings = append(out.Warnings, "heartbeat failed: "+lock.Scrub(err.Error()))
	}
	return out, nil
}

// closedReason is why note and renew refuse a bead the ledger shows closed.
func closedReason(id string) string {
	return id + " is closed on the ledger (bd close), so its claim is not refreshed"
}

// closedNext is what a run holding a bead the ledger shows closed does next:
// a release of a closed bead, of any reason and with or without a land
// record, deletes its claim ref and leaves the bead closed
// (releasedNotInProgress).
func closedNext(cur *ledger.Issue) string {
	return "the bead was closed: stop work on it and run bops release " + lock.ShowID(cur.ID) + " --reason done, which gives it back, leaves it closed and deletes its claim ref"
}

// refuse records why a note was not applied and keeps its text, so the work
// it describes is not lost with the claim.
func (o *NoteOut) refuse(outcome, why string, holder *Holder, text string) *NoteOut {
	o.Outcome, o.Reason, o.Holder = outcome, why, holder
	o.SavedTo = saveText("note", text, &o.Warnings)
	return o
}

// saveText writes the text of a command that did not run to a private temp
// file and returns its path, so text from stdin is not lost; a failure is a
// warning and an empty path.
func saveText(what, text string, warnings *[]string) string {
	f, err := os.CreateTemp("", "bops-"+what+"-*") // created mode 0600
	if err != nil {
		*warnings = append(*warnings, what+" text could not be saved: "+lock.Scrub(err.Error()))
		return ""
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		*warnings = append(*warnings, what+" text could not be saved: "+lock.Scrub(err.Error()))
		return ""
	}
	return f.Name()
}

// lockHeld takes id's bead lock for the rest of a command (see holdBead),
// finishes a release whose ref delete never completed, and reports whether
// this run holds the bead. Unless it returns held and no error, it has let
// the lock go already; otherwise the caller runs unlock when done.
func (e *Env) lockHeld(ctx context.Context, cmd, id string, warnings *[]string) (unlock func(), held bool, err error) {
	unlock, err = e.holdBead(ctx, cmd, id, warnings)
	if err != nil {
		return nil, false, err
	}
	if _, err := e.finishRelease(ctx, cmd, id, warnings); err != nil {
		unlock()
		return nil, false, err
	}
	if _, held := e.Run.Held[id]; !held {
		unlock()
		return nil, false, nil
	}
	return unlock, true, nil
}

// What refreshRef did to a claim's ref.
const (
	refreshDone   = "refreshed" // replaced; its at is now
	refreshLost   = "lost"      // the ref is another run's now; the hold is dropped
	refreshFailed = "failed"    // not replaced (err says why); the hold is kept
	refreshNoRef  = "no_ref"    // lock.mode none: there is no ref
	refreshLegacy = "legacy"    // a hold taken before the lock, with no ref
)

// refreshResult is what refreshRef found.
type refreshResult struct {
	outcome string
	holder  *Holder // who holds the bead now, when lost
	err     error   // why the ref was not replaced, when failed
}

// refreshRef replaces this run's claim ref with a new commit, leasing on the
// sha it holds, so the ref's at (the claim's age for stale, reap and claim
// --force) shows activity (D27). It writes nothing to the ledger. A ref that
// is another run's now drops the hold. The caller holds the bead's lock and
// has checked that this run holds the bead (note inline, renew through
// lockHeld). note and renew share it; done is the outcome the event log records for a refresh.
func (e *Env) refreshRef(ctx context.Context, cmd, id, done string, warnings *[]string) refreshResult {
	if e.LockOff || e.Lock == nil {
		return refreshResult{outcome: refreshNoRef}
	}
	entry, owned, err := e.checkHold(ctx, id)
	if err != nil {
		return refreshResult{outcome: refreshFailed, err: err}
	}
	lost := func(holder *Holder) refreshResult {
		e.event(cmd, id, "ref_refresh", OutcomeLost, "", nil)
		return refreshResult{outcome: refreshLost, holder: holder}
	}
	if !owned {
		holder, err := e.dropLost(ctx, id, entry)
		if err != nil {
			*warnings = append(*warnings, lock.Scrub(err.Error()))
		}
		return lost(holder)
	}
	if entry.Legacy() {
		return refreshResult{outcome: refreshLegacy}
	}
	// A landing is never refreshed back into a held claim. markLandingHold
	// finishes such a hold before this, unless it could not read the ref; the
	// commit is checked here, with no network, for that case.
	if e.Lock.LocalState(ctx, entry.SHA) == lock.StateLanding {
		e.event(cmd, id, "ref_refresh", "landing", entry.SHA, nil)
		return refreshResult{outcome: refreshFailed, err: fmt.Errorf("the claim ref of %s is landing, so it is not refreshed; bops sync finishes its release --reason done", lock.ShowID(id))}
	}
	res, err := e.Lock.Replace(ctx, id, entry.SHA, lock.StateHeld)
	if err != nil {
		e.event(cmd, id, "ref_refresh", "pending", entry.SHA, err)
		return refreshResult{outcome: refreshFailed, err: err}
	}
	*warnings = append(*warnings, prefixed(lock.ShowID(id), res.Warnings)...)
	if res.Outcome == lock.Lost {
		// A release of this hold stopped part way may be on this machine's
		// ledger, which only the hold finds: superseded by the new holder's
		// display before the hold goes (with no holder, finished), or the
		// hold kept for the next command.
		// No holder is a gone ref or one that could not be read: read it
		// again, so a part-way release is finished only when it is gone.
		ref := res.Holder
		if ref == nil && entry.LedgerPending {
			if ref, err = e.Lock.Read(ctx, id); err != nil {
				*warnings = append(*warnings, fmt.Sprintf("%s: its claim ref could not be read to check a release of it on this machine's ledger, so the hold is kept: %s", lock.ShowID(id), lock.Scrub(err.Error())))
				return lost(nil)
			}
		}
		if err := e.supersedeBeforeDrop(ctx, cmd, id, e.holdRun(id), entry, ref); err != nil {
			*warnings = append(*warnings, lock.Scrub(err.Error()))
			return lost(e.holder(ref))
		}
		// Its write was abandoned (Replace's Lost): the hold is at its sha.
		if err := e.Lock.Journal.DropAt(id, entry.SHA); err != nil {
			*warnings = append(*warnings, lock.Scrub(err.Error()))
		}
		return lost(e.holder(ref))
	}
	e.event(cmd, id, "ref_refresh", done, res.SHA, nil)
	return refreshResult{outcome: refreshDone}
}

// writeTemp puts text for bd in a private file, so it stays off the command line.
func writeTemp(body string) (path string, cleanup func(), err error) {
	f, err := os.CreateTemp("", "bops-*") // created mode 0600
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { _ = os.Remove(f.Name()) }
	_, err = f.WriteString(body)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		cleanup()
		return "", nil, err
	}
	return f.Name(), cleanup, nil
}

func endsWithHandoff(text string) bool {
	paragraphs := strings.Split(strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n")), "\n\n")
	last := strings.TrimSpace(paragraphs[len(paragraphs)-1])
	for _, prefix := range noteEndings {
		if strings.HasPrefix(last, prefix) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------- land

// contractVersion is recorded in metadata.bops (SPEC §3.3).
const contractVersion = 1

var hexSHA = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// showSHA is a landed sha, which is ledger text, as a line shows it: itself
// when it is a lowercase hex commit id, else a placeholder.
func showSHA(sha string) string {
	if hexSHA.MatchString(sha) {
		return sha
	}
	return "(not a hex commit id)"
}

// LandOut is the `land` output.
type LandOut struct {
	ID       string        `json:"id"`
	Outcome  string        `json:"outcome"`
	Landed   ledger.Landed `json:"landed,omitzero"`
	Holder   *Holder       `json:"holder,omitempty"`
	Reason   string        `json:"reason,omitempty"`
	Warnings []string      `json:"warnings,omitempty"`
	OpID     string        `json:"op_id,omitempty"`
	Replayed bool          `json:"replayed,omitempty"` // this landing was already recorded; nothing written
	// Next, set by WarnBranch, says to keep the bead id verbatim in the
	// branch name.
	Next string `json:"next,omitempty"`
}

// Negative reports a run that worked and an answer of no.
func (o *LandOut) Negative() bool { return o != nil && negative(o.Outcome) }

// LandOpts are the `land` arguments. Verify is nil unless the caller asked
// for --verify, so land touches a forge only on request.
type LandOpts struct {
	Ref, SHA string
	Verify   forge.Forge
	// NoForge is an explicit --forge none: Ref may then be a commit sha or
	// note:<text>, for work finished with no merge request. SHA defaults to
	// a commit ref.
	NoForge bool
	// OpID names the operation (see opid.go); "" derives it from the run,
	// ref and sha.
	OpID string
}

// Land records evidence that work reached its destination. It never merges,
// pushes a branch, or closes the bead.
func Land(ctx context.Context, env *Env, id string, o LandOpts) (*LandOut, error) {
	kind := landRefKind(o.Ref)
	switch {
	case kind == "":
		return nil, fmt.Errorf("%w: ref %s is not an http(s) URL, a commit sha or note:<text> (letters, digits and ._:/#-, no spaces or //)", ErrPrecondition, ShowRef(o.Ref))
	case kind == refMR && shellActiveRef(o.Ref):
		return nil, fmt.Errorf("%w: ref %s holds a shell-active character (a semicolon, dollar sign, parenthesis, exclamation mark, quote, backtick and the like), which would be stored in the ledger as it is, so use the merge request's plain URL (& and = are allowed)", ErrPrecondition, ShowRef(o.Ref))
	case kind != refMR && !o.NoForge:
		return nil, fmt.Errorf("%w: ref %s is not an http(s) URL; a commit or note: ref, for work with no merge request, needs --forge none", ErrPrecondition, ShowRef(o.Ref))
	case kind == refNote && o.SHA == "":
		return nil, fmt.Errorf("%w: a note: ref needs --sha, the commit the work was verified at", ErrPrecondition)
	}
	if (kind != refCommit || o.SHA != "") && !hexSHA.MatchString(o.SHA) {
		return nil, fmt.Errorf("%w: sha %q is not a lowercase hex commit id", ErrPrecondition, o.SHA)
	}
	if err := lock.ValidateID(id); err != nil {
		return nil, err
	}
	if kind == refCommit {
		// A commit ref is recorded as the full id it names in this clone, so a
		// ticket number or a typo is refused, before the bead lock is taken.
		full, err := env.commitRef(ctx, o.Ref, o.SHA, o.Verify != nil)
		if err != nil {
			return nil, err
		}
		o.Ref, o.SHA = full, full
	}
	op, err := opID(o.OpID, "land", id, env.Run.ID, o.Ref, o.SHA)
	if err != nil {
		return nil, err
	}
	warnings := []string{}
	unlock, err := env.holdBead(ctx, "land", id, &warnings)
	if err != nil {
		return &LandOut{ID: id, Outcome: OutcomeError, OpID: op}, err
	}
	defer unlock()
	if _, err := env.finishReleaseOrWarn(ctx, "land", id, &warnings, false); err != nil {
		return &LandOut{ID: id, Outcome: OutcomeError, Warnings: warnings, OpID: op}, err
	}
	if !env.holdsHere(id) {
		// A landing retried after the release that followed it.
		if rec, err := env.findOp(ctx, id, evLanded, op); err != nil {
			warnings = append(warnings, "earlier landings not checked for op "+op+": "+lock.Scrub(err.Error()))
		} else if rec != nil && (rec.fields["ref"] != o.Ref || rec.fields["sha"] != o.SHA) {
			warnings = append(warnings, "op "+op+" was recorded for another ref or sha")
		} else if rec != nil {
			// The answer is the landed record itself, not the comment's copy.
			if l, err := env.landedRecord(ctx, id, rec.fields["ref"], rec.fields["sha"]); err != nil {
				warnings = append(warnings, "earlier landing not confirmed: "+lock.Scrub(err.Error()))
			} else if l != nil {
				out := &LandOut{ID: id, Outcome: OutcomeLanded, Landed: *l, OpID: op, Replayed: true,
					Warnings: append(warnings, replayNote(op))}
				env.republish(ctx, &out.Warnings)
				return out, nil
			}
		}
		return &LandOut{ID: id, Outcome: OutcomeRefused, Reason: id + " is not held by this run", Warnings: warnings, OpID: op}, nil
	}
	if env.LockOff {
		warnings = append(warnings, lock.OffWarning)
	} else {
		entry, owned, err := env.checkHold(ctx, id)
		if err != nil {
			outcome := OutcomeUnreachable
			if lock.CodeOf(err) == lock.CodeForgeRefused {
				outcome = OutcomeError // lasts until a person acts: no retry
			}
			return &LandOut{ID: id, Outcome: outcome, OpID: op}, err
		}
		if !owned {
			holder, err := env.dropLost(ctx, id, entry)
			if err != nil {
				return nil, err
			}
			env.event("land", id, "ref_check", OutcomeLost, "", nil)
			return &LandOut{ID: id, Outcome: OutcomeLost, Holder: holder, Reason: id + " is no longer held by this run", Warnings: warnings, OpID: op}, nil
		}
	}
	cur, err := env.show(ctx, id)
	if err != nil {
		return nil, err
	}
	if env.LockOff {
		if holder := env.ledgerHolder(cur); holder != nil {
			if err := env.dropJournalHold(id); err != nil {
				return nil, err
			}
			env.event("land", id, "ledger_check", OutcomeLost, "", nil)
			return &LandOut{ID: id, Outcome: OutcomeLost, Holder: holder, Reason: id + " is no longer held by this run", Warnings: warnings, OpID: op}, nil
		}
	}
	switch {
	case o.Verify == nil, kind == refCommit: // a commit was verified before the lock
	case kind == refNote:
		warnings = append(warnings, "--verify checked nothing: a note: ref names no commit or merge request")
	default:
		head, err := o.Verify.RefSHA(ctx, o.Ref)
		if err != nil {
			return nil, fmt.Errorf("could not verify %s: %w", ShowRef(o.Ref), err)
		}
		if !strings.HasPrefix(head, o.SHA) {
			return nil, fmt.Errorf("%w: %s is at %s, not %s", ErrPrecondition, ShowRef(o.Ref), head, o.SHA)
		}
	}
	entry := ledger.Landed{Ref: o.Ref, SHA: o.SHA, Run: env.Run.ID, At: env.now().Format(time.RFC3339)}
	merged, existing, err := ledger.MergeLanded(cur, entry, contractVersion)
	if err != nil {
		return nil, err
	}
	if existing != nil { // a repeat of the same landing adds no record
		out := &LandOut{ID: id, Outcome: OutcomeLanded, Landed: *existing, OpID: op, Replayed: true,
			Warnings: append(warnings, "this ref and sha are already landed; this is that landing")}
		// This run's landing whose event comment failed gets it now, so a
		// retry after the release can still find it.
		if existing.Run == env.Run.ID {
			if recorded, err := env.landedEvent(ctx, id, o.Ref, o.SHA); err != nil {
				out.Warnings = append(out.Warnings, "landing event not checked: "+lock.Scrub(err.Error()))
			} else if !recorded {
				ev := fmt.Sprintf("%s run=%s ref=%s sha=%s op=%s", evLanded, env.Run.ID, o.Ref, o.SHA, op)
				if _, err := env.BD.Run(ctx, "comments", "add", id, ev); err != nil {
					out.Warnings = append(out.Warnings, "landing event still not recorded: "+lock.Scrub(err.Error()))
				}
			}
		}
		// The first run's push may have failed: publish again, and for
		// this run's own landing re-check after a push that pulled, as a
		// new landing's push is.
		var recheck func() bool
		if existing.Run == env.Run.ID {
			l := *existing
			recheck = func() bool { return env.reopenLanded(ctx, id, l, &out.Warnings) }
		}
		env.republishRechecking(ctx, &out.Warnings, recheck)
		return out, nil
	}
	path, cleanup, err := writeTemp(string(merged))
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if _, err := env.BD.Run(ctx, "update", id, "--metadata", "@"+path); err != nil {
		return nil, err
	}
	out := &LandOut{ID: id, Outcome: OutcomeLanded, Landed: entry, Warnings: warnings, OpID: op}
	ev := fmt.Sprintf("%s run=%s ref=%s sha=%s op=%s", evLanded, env.Run.ID, o.Ref, o.SHA, op)
	if _, err := env.BD.Run(ctx, "comments", "add", id, ev); err != nil {
		return out, fmt.Errorf("landed but could not record event: %w", err)
	}
	if env.unpublished(ctx) {
		out.Warnings = append(out.Warnings, noDoltRemoteWarning)
		return out, nil
	}
	// bd's push "succeeds" with no remote, so say the landing stayed here.
	if w := env.noLedgerRemoteWarning(ctx); w != "" {
		out.Warnings = append(out.Warnings, w)
		return out, nil
	}
	// A push that pulled may have merged in a close pushed elsewhere first
	// (a sweep on an earlier landing, or by hand) under this landing, which
	// nobody judged: reopenLanded reopens it.
	if err := env.pushRechecking(ctx, func() bool { return env.reopenLanded(ctx, id, entry, &out.Warnings) }); err != nil {
		return out, fmt.Errorf("landed locally; push failed: %w", err)
	}
	return out, nil
}

// reopenLanded reads id again after land's push pulled the ledger, and
// reports whether it reopened it. A bead now closed whose latest landed
// record is still entry, the one this land wrote, was closed elsewhere
// before entry reached the remote (a sweep on an earlier landing, or by
// hand), and the pull merged that close in under entry cell by cell, so no
// one judged it: it goes back to in_progress (reopenLanding), with a
// warning, for the release and a later sweep to judge entry. bops:landing
// is added only when no run: label shows a claim (this run's normally does:
// its release labels it). A close whose reason is sweep's for entry itself
// judged it, and is left. A failed read or reopen is a warning naming what
// to run; nothing more is written.
func (e *Env) reopenLanded(ctx context.Context, id string, entry ledger.Landed, warnings *[]string) bool {
	check := "run bd show " + lock.ShowID(id) + " and, if it is closed with this landing last, bd update " + lock.ShowID(id) + " --status in_progress (with --add-label bops:landing unless a run: label shows a claim)"
	cur, err := e.show(ctx, id)
	var landed []ledger.Landed
	if err == nil {
		landed, err = cur.Landed()
	}
	if err != nil {
		*warnings = append(*warnings, lock.ShowID(id)+": landed, but could not be read again after the push pulled the ledger, to check for a close merged in under this landing: "+check+": "+lock.Scrub(err.Error()))
		e.event("land", id, "reopen_check", OutcomeError, "", err)
		return false
	}
	if cur.Status != "closed" || len(landed) == 0 || landed[len(landed)-1] != entry || sweptOn(cur.CloseReason, entry) {
		return false
	}
	held := len(cur.LabelsWithPrefix("run:")) > 0
	moved, err := e.reopenLanding(ctx, id, cur, held)
	if moved {
		return false // no longer closed: whoever moved it decides
	}
	closed := lock.ShowID(id) + ": closed elsewhere (by a sweep on an earlier landing, or by hand) before this landing reached the remote, and the push's pull merged that close in under it"
	if err != nil {
		*warnings = append(*warnings, closed+"; land could not reopen it: "+check+": "+lock.Scrub(err.Error()))
		e.event("land", id, "reopen", OutcomeError, "", err)
		return false
	}
	*warnings = append(*warnings, closed+", so land reopened it to in_progress, keeping this landing for release --reason done and a later sweep to judge")
	e.event("land", id, "reopen", "reopened", "", nil)
	return true
}

// The kinds of landed ref. Every landing before --forge none took others
// is a merge request URL.
const (
	refMR     = "mr"
	refCommit = "commit"
	refNote   = "note"
)

// shellActiveRef reports a merge request ref holding a character ShowRef would
// escape other than & (decided 2026-12-08, bops-ma7p): ; $ ( ) ! ' " \ | < >
// a backtick and the like substitute, quote or split in a shell that expands
// the stored value. It reads ShowRef's own allowlist, so the two cannot drift.
// & and = stay, so a URL with a query string lands; ShowRef still escapes the &
// wherever it prints one.
func shellActiveRef(ref string) bool {
	return strings.ContainsFunc(ref, func(r rune) bool { return r != '&' && !refURLRune(r) })
}

var noteRef = regexp.MustCompile(`^note:[A-Za-z0-9][A-Za-z0-9._:/#-]{0,199}$`)

// landRefKind is the kind of ref, or "" when land takes none. A note's text
// goes on the event line (SPEC §3.2), so it holds no spaces or quotes, and no
// "//", so it never reads as a merge request URL to reap's evidence scan.
func landRefKind(ref string) string {
	if u, err := url.Parse(ref); err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && !strings.ContainsAny(ref, " \t\r\n") {
		return refMR
	}
	if hexSHA.MatchString(ref) {
		return refCommit
	}
	if noteRef.MatchString(ref) && !strings.Contains(ref, "//") {
		return refNote
	}
	return ""
}

// commitRef resolves a commit ref, and sha when given, to the full id of a
// commit in this clone; both must name the same one. With verify, a pruning
// fetch of the lock remote comes first (before the bead lock: it may be
// slow), and the commit must then be on one of the remote's branches, so a
// branch deleted there no longer counts.
func (e *Env) commitRef(ctx context.Context, ref, sha string, verify bool) (string, error) {
	if e.Lock == nil || e.Lock.Git == nil {
		return "", fmt.Errorf("%w: no git repository to resolve commit %s in", ErrPrecondition, ShowRef(ref))
	}
	remote := e.Lock.RemoteName()
	git := func(args ...string) (string, error) {
		res, err := e.Lock.Git.Run(ctx, lock.Cmd{Args: args})
		return strings.TrimSpace(res.Stdout), err
	}
	// A hex string that is also a branch or tag name resolves to that ref's
	// commit, so the id it gives must start with the hex given.
	resolve := func(s string) string {
		full, err := git("rev-parse", "--verify", "--quiet", s+"^{commit}")
		if err != nil || !strings.HasPrefix(full, s) {
			return ""
		}
		return full
	}
	if verify {
		if _, err := git("fetch", "--quiet", "--prune", "--no-tags", remote); err != nil {
			return "", fmt.Errorf("could not verify %s: %w", ShowRef(ref), err)
		}
	}
	full := resolve(ref)
	if full == "" {
		return "", fmt.Errorf("%w: %s names no commit in this clone (fetch it first)", ErrPrecondition, ShowRef(ref))
	}
	if sha != "" && sha != ref && resolve(sha) != full {
		return "", fmt.Errorf("%w: sha %q is not the commit ref %s", ErrPrecondition, sha, ShowRef(ref))
	}
	if !verify {
		return full, nil
	}
	on, err := git("for-each-ref", "--contains", full, "--count=1", "--format=%(refname)", "refs/remotes/"+remote+"/")
	if err != nil {
		return "", fmt.Errorf("could not verify %s: %w", ShowRef(ref), err)
	}
	if on == "" {
		return "", fmt.Errorf("%w: commit %s is on no branch of %s: push it first", ErrPrecondition, ShowRef(ref), remote)
	}
	return full, nil
}

// republish pushes the ledger again for a replayed write, whose first run may
// have stopped before its push or had it rejected. The write itself is
// recorded, so every failure is a warning: a replay never fails, offline or
// not, and `bops sync` publishes later.
func (e *Env) republish(ctx context.Context, warnings *[]string) {
	e.republishRechecking(ctx, warnings, nil)
}

// republishRechecking is republish whose push, given recheck, re-checks
// after a push that pulled (pushRechecking).
func (e *Env) republishRechecking(ctx context.Context, warnings *[]string, recheck func() bool) {
	if e.unpublished(ctx) {
		*warnings = append(*warnings, noDoltRemoteWarning)
		return
	}
	if w := e.noLedgerRemoteWarning(ctx); w != "" {
		*warnings = append(*warnings, w)
		return
	}
	push := func() error { return e.pushLedger(ctx) }
	if recheck != nil {
		push = func() error { return e.pushRechecking(ctx, recheck) }
	}
	if err := push(); err != nil {
		*warnings = append(*warnings, "recorded locally, ledger not published (run bops sync): "+lock.Scrub(err.Error()))
	}
}

// landedEvent reports whether id has this run's bops:landed comment for ref
// and sha, whatever op id it carries.
func (e *Env) landedEvent(ctx context.Context, id, ref, sha string) (bool, error) {
	comments, err := e.comments(ctx, id)
	if err != nil {
		return false, err
	}
	for _, c := range comments {
		if k, f := eventFields(c.Text); k == evLanded && f["run"] == e.Run.ID && f["ref"] == ref && f["sha"] == sha {
			return true, nil
		}
	}
	return false, nil
}

// landedRecord is id's landed entry for ref and sha by this run, or nil.
func (e *Env) landedRecord(ctx context.Context, id, ref, sha string) (*ledger.Landed, error) {
	cur, err := e.show(ctx, id)
	if err != nil {
		return nil, err
	}
	landed, err := cur.Landed()
	if err != nil {
		return nil, err
	}
	for k := len(landed) - 1; k >= 0; k-- { // newest first: a ref may be landed again
		if l := landed[k]; l.Ref == ref && l.SHA == sha && l.Run == e.Run.ID {
			return &l, nil
		}
	}
	return nil, nil
}

// --------------------------------------------------------------- sweep

// SweepOut is the `sweep` output.
type SweepOut struct {
	DryRun     bool   `json:"dry_run"`
	Closed     IDList `json:"closed"`
	WouldClose IDList `json:"would_close"`
	// WouldCloseOnly is the --only entry for each would_close id, in the same
	// order: id@sha, the latest landed sha the preview judged, so a real run
	// closes the bead only through that landing; the bare id when that sha is
	// not a lowercase hex commit id (ledger text, so not offered to a shell).
	WouldCloseOnly OnlyList `json:"would_close_only"`
	// Pending lists landings sweep leaves this run: the merge request has not
	// merged yet (no warning), or the bead changed since it was read (a
	// warning says how; one that is no longer a landing stays until it is).
	Pending IDList `json:"pending"`
	// NeedsLead lists landings no merge request will merge (land --forge
	// none: the latest landed ref is a commit or note: ref) that are
	// released (the landed run's landing ref, or with no ref the
	// bops:landing label). Sweep never closes them and a lead does, so a
	// caller polling Pending for merges does not wait on them. One held, or
	// claimed again since it landed, is under Pending with a warning.
	NeedsLead IDList   `json:"needs_lead"`
	Unknown   IDList   `json:"unknown"`
	Warnings  []string `json:"warnings,omitempty"`
	// InvalidIDs lists the in-progress beads left out because their id is not
	// a valid bead id, up to InvalidIDsMax of them, as stale, status, reap and
	// gc do. They never change the exit status.
	InvalidIDs []InvalidID `json:"invalid_ids"`
	// InvalidIDsTotal counts them all, listed or not.
	InvalidIDsTotal int `json:"invalid_ids_total"`
	// namedLeft counts ids --only named that a real run did not close.
	namedLeft int
}

// Negative reports a real run that left a bead --only named unclosed.
func (o *SweepOut) Negative() bool { return o != nil && o.namedLeft > 0 }

type sweepCandidate struct {
	issue *ledger.Issue
	last  ledger.Landed
	head  string // the commit the merge request merged at, "" when unknown
}

// movedWarning says that the merge request merged at a commit other than the
// landed one, "" when it did not or that cannot be told. land --verify
// compares the two when it records the landing, and a merge request can still
// change after it. The bead closes all the same: its work has merged, and
// only a person can say whether what was added was reviewed.
func (c sweepCandidate) movedWarning() string {
	if !hexSHA.MatchString(c.last.SHA) || !hexSHA.MatchString(c.head) || strings.HasPrefix(c.head, c.last.SHA) {
		return ""
	}
	return fmt.Sprintf("%s: %s merged at %s, not at the landed sha %s: it changed after bops land (commits pushed, or its branch rebased), so check that what merged was reviewed", lock.ShowID(c.issue.ID), ShowRef(c.last.Ref), c.head, c.last.SHA)
}

// Sweep closes beads whose latest landed ref has merged and deletes their
// locks. It never deletes a lock it did not just read:
//
//	pull --> list --> merged? --> fetch refs --> delete with a lease --> close
//
// The delete comes first on purpose. Its lease is the one point that decides
// between a sweep and a resume. Once it wins no resume can succeed, and closing
// first could leave a closed bead with a live holder.
//
// An in-progress bead sweep would judge (labelled bops:landing, or with a
// landed record, parseable or not) whose id is not a valid bead id is left out, with a warning,
// and listed under invalid_ids (the first InvalidIDsMax, all counted in
// invalid_ids_total): its id is never passed to bd or the forge, and it never
// fails the run.
func Sweep(ctx context.Context, env *Env, f forge.Forge, dryRun bool) (*SweepOut, error) {
	return SweepOnly(ctx, env, f, dryRun, nil)
}

// SweepOnly is Sweep limited to the bead ids in only, normally the
// would_close_only entries a preview listed, so a person's real run closes
// what they approved and nothing it found since; nil means every landing. An
// entry is an id, or id@sha to pin the landing too: the bead closes only while
// sha is its latest landed sha. A named bead gets every check an unnamed one
// does, again at real-run time (the pull, the forge's merge state, the re-read
// under the bead lock). One landed again since its pin, or that is not an
// in-progress landing any more, is listed under pending with a warning,
// unless it is closed already (a warning only); one whose latest landing has
// no merge request is listed under needs_lead. A real run that leaves a named
// bead under pending, needs_lead or unknown is negative.
func SweepOnly(ctx context.Context, env *Env, f forge.Forge, dryRun bool, only []string) (*SweepOut, error) {
	out := &SweepOut{DryRun: dryRun, Closed: []string{}, WouldClose: []string{}, WouldCloseOnly: []string{}, Pending: []string{}, NeedsLead: []string{}, Unknown: []string{}, InvalidIDs: []InvalidID{}}
	named, pins, err := parsePinned(only, onlyPin{"sha", "a landed sha after @ (7 to 64 lowercase hex digits)", hexSHA.MatchString})
	if err != nil {
		return out, err
	}
	if only != nil && len(named) == 0 {
		// An empty list must not widen into every landing.
		return out, fmt.Errorf("%w: --only names no bead ids", ErrPrecondition)
	}
	publish := !dryRun
	if publish && env.unpublished(ctx) {
		publish = false
		out.Warnings = append(out.Warnings, noDoltRemoteWarning)
	}
	if publish {
		if err := env.noLedgerRemote(ctx); err != nil {
			return out, err // the cause, not bd's "no remote" from the pull
		}
		if _, err := env.doltPull(ctx); err != nil {
			return out, err
		}
	}
	raw, err := env.BD.Run(ctx, "list", "--status", "in_progress", "--limit", "0", "--json")
	if err != nil {
		return nil, err
	}
	issues, err := ledger.DecodeIssues(raw)
	if err != nil {
		return nil, err
	}
	merged, noMR := []sweepCandidate{}, []sweepCandidate{}
	invalid := newCappedInvalidSet()
	found := map[string]bool{} // named ids among the landings listed
	for k := range issues {
		i := &issues[k]
		if named != nil && !slices.Contains(named, i.ID) {
			continue // not named: an invalid id never is, as named ids are valid
		}
		landed, err := i.Landed()
		if err == nil && len(landed) == 0 && !i.HasLabel("bops:landing") {
			continue // not a landing
		}
		found[i.ID] = true
		if lock.ValidateID(i.ID) != nil {
			invalid.add(&out.Warnings, i.ID, SeenLedger)
			continue
		}
		if err != nil {
			out.Unknown = append(out.Unknown, i.ID)
			continue
		}
		if len(landed) == 0 {
			// A landing with nothing landed has no PR to check; report it rather
			// than skip it, or nothing would (stale and next leave landings out).
			out.Unknown = append(out.Unknown, i.ID)
			continue
		}
		last := landed[len(landed)-1]
		if pin, ok := pins[i.ID]; ok && last.SHA != pin {
			// Landed again since the preview: not the landing the person saw.
			out.Pending = append(out.Pending, i.ID)
			out.Warnings = append(out.Warnings, lock.ShowID(i.ID)+": latest landed sha "+showSHA(last.SHA)+" is not "+pin+" that --only named, so sweep does not close it; run sweep --dry-run again")
			continue
		}
		if noMergeRequest(last.Ref) {
			// No merge request will ever merge: a lead closes it, once it
			// is released (sorted below, from its claim ref).
			noMR = append(noMR, sweepCandidate{issue: i, last: last})
			continue
		}
		m, head := f.IsMerged(ctx, last.Ref)
		switch m {
		case forge.No:
			out.Pending = append(out.Pending, i.ID)
		case forge.Unknown:
			out.Unknown = append(out.Unknown, i.ID)
		case forge.Yes:
			merged = append(merged, sweepCandidate{issue: i, last: last, head: head})
		}
	}
	out.InvalidIDs, out.InvalidIDsTotal = invalid.list(), invalid.total()
	if env.LockOff {
		out.Warnings = append(out.Warnings, lock.OffWarning)
	}
	for _, id := range named {
		if !found[id] {
			env.sweepGone(ctx, id, pins[id], out)
		}
	}
	if !dryRun {
		defer func() { // after sweepOne has sorted every named bead
			for _, id := range named {
				if slices.Contains(out.Pending, id) || slices.Contains(out.NeedsLead, id) || slices.Contains(out.Unknown, id) {
					out.namedLeft++
				}
			}
		}()
	}
	if len(merged)+len(noMR) == 0 {
		return out, nil
	}
	refs := map[string]lock.Ref{} // with the lock off, every bead takes the no-ref path
	if !env.LockOff {
		err := env.Lock.Fetch(ctx)
		var seen []lock.Ref
		if err == nil {
			seen, err = env.Lock.Seen(ctx)
		}
		if err != nil {
			for _, c := range merged {
				out.Unknown = append(out.Unknown, c.issue.ID)
			}
			for _, c := range noMR {
				out.Unknown = append(out.Unknown, c.issue.ID)
			}
			return out, err
		}
		for _, r := range seen {
			refs[r.ID] = r // looked up only by a candidate's id, which is valid
		}
	}
	for _, c := range noMR {
		sortNoMergeRequest(c, refs, out)
	}
	var failures []error
	for _, c := range merged {
		if err := env.sweepOne(ctx, c, refs, dryRun, out); err != nil {
			failures = append(failures, err)
		}
	}
	if len(out.Closed) > 0 && publish {
		if err := env.pushSwept(ctx, merged, out); err != nil {
			failures = append(failures, fmt.Errorf("closed locally (and reopened any bead its warnings name); push failed (bops sync pushes it): %w", err))
		}
	}
	return out, errors.Join(failures...)
}

// pushSwept pushes sweep's closes. A push that pulled first (a retry after a
// rejected push) may have merged in a landing another machine appended to a
// bead after sweep's own pull: Dolt merges that landed record and sweep's
// status=closed cell by cell, with no conflict, leaving a closed bead whose
// latest landing nobody judged. So after any such pull every bead sweep
// closed is read again (reopenRelanded), and one reopened is pushed again,
// until a push pulls nothing or reopens nothing; each round reopens a bead
// or ends, so it ends. A failed push still re-checks what its pulls merged,
// and returns its error: bops sync pushes the reopen with the close. One
// that stopped on a merge conflict re-checks nothing: the ledger is
// mid-merge, and a person resolves it first.
func (e *Env) pushSwept(ctx context.Context, merged []sweepCandidate, out *SweepOut) error {
	return e.pushRechecking(ctx, func() bool { return e.reopenRelanded(ctx, merged, out) })
}

// pushRechecking pushes the ledger, and after a push that pulled (e.pulls
// moved: a retry merged others' writes in) runs recheck, which reads again
// what this command wrote and reports whether it wrote anything more (a
// reopen); if it did, it pushes again, until a push pulls nothing or a
// recheck writes nothing. A failed push still runs recheck on what its pulls
// merged, then returns its error: bops sync pushes what recheck wrote. One
// that stopped on a merge conflict runs nothing: the ledger is mid-merge,
// and a person resolves it first.
func (e *Env) pushRechecking(ctx context.Context, recheck func() bool) error {
	for {
		pulls := e.pulls
		err := e.pushLedger(ctx)
		if e.pulls == pulls || isLedgerConflict(err) || !recheck() || err != nil {
			return err
		}
	}
}

// sweepCloseReason is the close reason sweep gives a bead it closes on
// landing l, which names the landing it judged. bd show prints it, so the
// ref is in ShowRef's form and a sha that is not hex is escaped the same way
// (invalid-sha:), so two landings still give two reasons.
func sweepCloseReason(l ledger.Landed) string {
	sha := lock.ShowText("invalid-sha", l.SHA, hexSHA.MatchString(l.SHA), hostRune)
	return fmt.Sprintf("%s%s (%s)", sweptPrefix, ShowRef(l.Ref), sha)
}

// sweptOn reports whether close reason r is the one sweep gives a bead it
// closes on landing l: as sweepCloseReason writes it, or with the ref and
// sha as they are, as an older bops wrote it (the two differ only for a ref
// ShowRef escapes or a sha that is not hex).
func sweptOn(r string, l ledger.Landed) bool {
	return r == sweepCloseReason(l) || r == fmt.Sprintf("%s%s (%s)", sweptPrefix, l.Ref, l.SHA)
}

// sweptPrefix begins every close reason sweep writes (sweepCloseReason).
const sweptPrefix = "merged via "

// sweptOnEarlier reports whether cur, closed, carries sweep's close reason
// for a landing other than l: a sweep closed it on an earlier landing, and
// l, merged in under that close, was never judged. A close by hand (any
// other reason, or none) is not.
func sweptOnEarlier(cur *ledger.Issue, l ledger.Landed) bool {
	r := cur.CloseReason
	return cur.Status == "closed" && strings.HasPrefix(r, sweptPrefix) && strings.HasSuffix(r, ")") && !sweptOn(r, l)
}

// reopenLanding moves cur, a bead read closed, back to in_progress with bd
// update --if-status closed (which also clears closed_at), keeping its
// latest landing for a later sweep to judge. It adds bops:landing unless the
// bead carries it or held (a run: label shows a live claim, whose release
// labels it): without it a later sweep, with no landing ref to find under
// lock.mode none, would never judge the landing. moved reports a bead
// someone moved off closed since the read, which bd leaves as it is.
func (e *Env) reopenLanding(ctx context.Context, id string, cur *ledger.Issue, held bool) (moved bool, err error) {
	args := []string{"update", id, "--status", "in_progress", "--if-status", "closed"}
	if !cur.HasLabel("bops:landing") && !held {
		args = append(args, "--add-label", "bops:landing")
	}
	if _, err := e.BD.Run(ctx, args...); err != nil {
		if strings.Contains(err.Error(), "status mismatch") {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

// reopenRelanded reads again each bead sweep closed (merged, listed under
// out.Closed), under the bead's lock, and reports whether it reopened any.
// One whose latest landed record is no longer the one sweep closed it on was
// landed again elsewhere: a closed one goes back to in_progress, keeping
// that landing for a later sweep to judge (bd update --if-status closed,
// which also clears closed_at), and moves from closed to pending, with a
// warning. sweep took bops:landing off after its close, and the merge keeps
// that removal when the other machine's release left the label as it was,
// so the reopen puts it back unless a run: label shows a live claim (a hold
// whose landing is not released yet, which its release labels); without it
// a later sweep, with no landing ref to find under lock.mode none, would
// never judge the landing. A bead not closed any more is moved the same
// way, with a warning only. One that is busy (sweep never waits for a
// bead), cannot be read, or that bd fails to reopen stays closed but moves
// from closed to unknown, with a warning naming what to check or run, so
// the run does not report it closed (and a named one exits 3).
func (e *Env) reopenRelanded(ctx context.Context, merged []sweepCandidate, out *SweepOut) bool {
	reopened := false
	for _, c := range merged {
		if slices.Contains(out.Closed, c.issue.ID) && e.reopenOne(ctx, c, out) {
			reopened = true
		}
	}
	return reopened
}

// reopenOne is reopenRelanded for one bead sweep closed.
func (e *Env) reopenOne(ctx context.Context, c sweepCandidate, out *SweepOut) bool {
	id := c.issue.ID
	unknown := func(w string, err error) bool {
		e.event("sweep", id, "reopen_check", OutcomeError, "", err)
		out.Warnings = append(out.Warnings, w)
		out.Closed = slices.DeleteFunc(out.Closed, func(s string) bool { return s == id })
		out.Unknown = append(out.Unknown, id)
		return false
	}
	unlock, err := e.lockBead(ctx, "sweep", id, &out.Warnings, 0)
	if err != nil {
		return unknown(lock.ShowID(id)+": closed, but could not be checked after the push pulled the ledger, for a landing made elsewhere meanwhile: run bd show "+lock.ShowID(id)+" and reopen it if it landed again: "+lock.Scrub(err.Error()), err)
	}
	defer unlock()
	cur, err := e.show(ctx, id)
	var landed []ledger.Landed
	if err == nil {
		landed, err = cur.Landed()
	}
	if err != nil {
		return unknown(lock.ShowID(id)+": closed, but could not be read again after the push pulled the ledger, to check for a landing made elsewhere meanwhile: run bd show "+lock.ShowID(id)+" and reopen it if it landed again: "+lock.Scrub(err.Error()), err)
	}
	if len(landed) == 0 || landed[len(landed)-1] == c.last {
		return false // still the landing sweep closed on
	}
	last := landed[len(landed)-1]
	again := "landed again elsewhere (latest landed sha " + showSHA(last.SHA) + " via " + ShowRef(last.Ref) + ") after sweep closed it"
	reopened := false
	landing := false // a landing now, not held or claimed again
	// A claim shown by another run than the one whose landing sweep
	// closed: that landing's own run: label may still be on the bead.
	held := slices.ContainsFunc(cur.LabelsWithPrefix("run:"), func(r string) bool { return r != c.last.Run })
	if cur.Status == "closed" {
		if moved, err := e.reopenLanding(ctx, id, cur, held); moved {
			// --if-status: someone moved it off closed since the read.
			out.Warnings = append(out.Warnings, lock.ShowID(id)+": "+again+", and it is no longer closed, so sweep leaves it")
			out.Closed = slices.DeleteFunc(out.Closed, func(s string) bool { return s == id })
			out.Pending = append(out.Pending, id)
			return false
		} else if err != nil {
			return unknown(lock.ShowID(id)+": "+again+", and sweep could not reopen it: run `bd update "+lock.ShowID(id)+" --status in_progress --add-label bops:landing` (without --add-label if a run: label shows a claim): "+lock.Scrub(err.Error()), err)
		}
		reopened, landing = true, !held
		w := lock.ShowID(id) + ": " + again + ", so sweep reopened it to in_progress, keeping that landing for a later sweep to judge"
		if held {
			w = lock.ShowID(id) + ": " + again + ", so sweep reopened it to in_progress, keeping that landing; a run: label shows it held, so a later sweep judges it once that run releases it"
		}
		out.Warnings = append(out.Warnings, w)
		e.event("sweep", id, "reopen", "reopened", "", nil)
	} else {
		out.Warnings = append(out.Warnings, lock.ShowID(id)+": "+again+", and it is "+lock.Scrub(cur.Status)+" now, so sweep leaves it")
		landing = cur.Status == "in_progress" && cur.HasLabel("bops:landing") && !held
	}
	out.Closed = slices.DeleteFunc(out.Closed, func(s string) bool { return s == id })
	if landing && noMergeRequest(last.Ref) {
		// Landed again with no merge request: a later sweep would list it
		// under needs_lead too, so a caller polling pending never waits on it.
		out.NeedsLead = append(out.NeedsLead, id)
		out.Warnings = append(out.Warnings, needsLeadWarning(id, last.Ref))
		return reopened
	}
	out.Pending = append(out.Pending, id)
	return reopened
}

// sortNoMergeRequest lists a landing no merge request will merge under
// needs_lead while it is released, judged as sweepOne judges a merged one:
// its claim ref the landing ref of the run that landed it, or, with no ref,
// labelled bops:landing. Otherwise (held before its release, resumed or
// claimed again since) it is being worked on, and is listed under pending.
func sortNoMergeRequest(c sweepCandidate, refs map[string]lock.Ref, out *SweepOut) {
	id := c.issue.ID
	ref, found := refs[id]
	if found && ref.State == lock.StateLanding && ref.Run == c.last.Run || !found && c.issue.HasLabel("bops:landing") {
		out.NeedsLead = append(out.NeedsLead, id)
		out.Warnings = append(out.Warnings, needsLeadWarning(id, c.last.Ref))
		return
	}
	out.Pending = append(out.Pending, id)
	out.Warnings = append(out.Warnings, lock.ShowID(id)+" landed with no merge request ("+ShowRef(c.last.Ref)+") but is held, or claimed again since, so sweep leaves it; once it is released done, a lead closes it")
}

// needsLeadWarning is the warning for a landing sweep lists under needs_lead.
func needsLeadWarning(id, ref string) string {
	return lock.ShowID(id) + " landed with no merge request (" + ShowRef(ref) + "): sweep never closes it; a lead closes it with bd close, then bops gc deletes its ref"
}

// noMergeRequest reports a landed ref no merge request will ever merge: a
// commit or note: ref, as land --forge none records.
func noMergeRequest(ref string) bool {
	k := landRefKind(ref)
	return k == refCommit || k == refNote
}

// sweepGone sorts a bead --only named, pinned to landed sha pin if not "",
// that is not an in-progress landing:
// closed already (a rerun of a run cut short), what was asked for holds and it
// is a warning only; unreadable, under unknown; otherwise under pending. Sweep pushes only
// what it closed itself, so a close an earlier run could not push is left to
// bops sync, which the warning names: pushing here would publish whatever else
// the local ledger holds, from a run that closed nothing.
func (e *Env) sweepGone(ctx context.Context, id, pin string, out *SweepOut) {
	cur, err := e.show(ctx, id)
	if err == nil && cur.ID != id {
		err = fmt.Errorf("bd show returned %s", lock.ShowID(cur.ID)) // not the bead named: never its verdict
	}
	if err == nil && cur.Status == "closed" {
		w := lock.ShowID(id) + ": closed already, so nothing to close (if an earlier sweep's push failed, bops sync pushes it)"
		if pin != "" { // it may have closed through another landing
			w += "; whether it closed through landed sha " + pin + " was not checked"
		}
		out.Warnings = append(out.Warnings, w)
		return
	}
	if err != nil { // no verdict on it: unknown, as sweepOne lists a bead it cannot re-read
		out.Unknown = append(out.Unknown, id)
		out.Warnings = append(out.Warnings, lock.ShowID(id)+": could not be read, so sweep does not close it: "+lock.Scrub(err.Error()))
		return
	}
	out.Pending = append(out.Pending, id)
	out.Warnings = append(out.Warnings, lock.ShowID(id)+": not a landed bead in progress, so sweep does not close it; run sweep --dry-run again")
}

// stillLanding re-reads c's bead and reports whether it is still the landing
// sweep found: in progress, with the same last landed record, and labelled
// bops:landing unless its landing ref was found.
func (e *Env) stillLanding(ctx context.Context, c sweepCandidate, refFound bool) (bool, error) {
	cur, err := e.show(ctx, c.issue.ID)
	if err != nil {
		return false, err
	}
	landed, err := cur.Landed()
	if err != nil {
		return false, err
	}
	return cur.Status == "in_progress" && len(landed) > 0 && landed[len(landed)-1] == c.last &&
		(refFound || cur.HasLabel("bops:landing")), nil
}

func (e *Env) sweepOne(ctx context.Context, c sweepCandidate, refs map[string]lock.Ref, dryRun bool, out *SweepOut) error {
	id := c.issue.ID
	ref, found := refs[id]
	switch {
	case !found && !c.issue.HasLabel("bops:landing"):
		out.Pending = append(out.Pending, id)
		return nil
	case found && (ref.State != lock.StateLanding || ref.Run != c.last.Run):
		out.Pending = append(out.Pending, id) // resumed, or reclaimed since it landed
		return nil
	}
	if dryRun {
		out.WouldClose = append(out.WouldClose, id)
		entry := id
		if hexSHA.MatchString(c.last.SHA) {
			entry += "@" + c.last.SHA
		} else {
			out.Warnings = append(out.Warnings, lock.ShowID(id)+": its latest landed sha is not a hex commit id, so its would_close_only entry is the bare id and does not pin the landing")
		}
		out.WouldCloseOnly = append(out.WouldCloseOnly, entry)
		if w := c.movedWarning(); w != "" {
			out.Warnings = append(out.Warnings, w)
		}
		return nil
	}
	unlock, err := e.lockBead(ctx, "sweep", id, &out.Warnings, 0) // a busy bead waits for the next sweep
	if err != nil {
		out.Unknown = append(out.Unknown, id)
		if lock.CodeOf(err) == lock.CodeContention {
			out.Warnings = append(out.Warnings, lock.ShowID(id)+": "+lock.Scrub(err.Error()))
			e.event("sweep", id, "bead_lock", eventDeferred, "", nil)
			return nil
		}
		return err
	}
	defer unlock()
	// A done release of this clone still owing its display or push finishes
	// first, so the bead is not closed with its claim still shown.
	// A parked-done warning it adds is taken back where the bead is listed
	// pending: the bead is not sweep's to close this pass (bops-9xxq).
	mark := len(out.Warnings)
	if _, err := e.finishRelease(ctx, "sweep", id, &out.Warnings); err != nil {
		dropParkedDoneWarnings(&out.Warnings, mark)
		out.Pending = append(out.Pending, id)
		out.Warnings = append(out.Warnings, lock.ShowID(id)+": "+lock.Scrub(err.Error()))
		e.event("sweep", id, "release", eventDeferred, "", err)
		return nil
	}
	// The refs were read before this lock was taken. A bead another session
	// of this clone resumed or re-claimed since holds it at another ref: its
	// hold stands, and sweep leaves it (bops-yph). So does a hold with a
	// write in flight that finishRelease left unsettled (its read of the ref
	// failed, say): the write may yet land over the landing ref, or be the
	// landing itself, its push landed and its reply lost. Only that case
	// warns, since its hold did not change and nothing else names why; it
	// wins over another hold of the bead, so the step does not depend on
	// the order the holds are listed in.
	want := ""
	if found {
		want = ref.SHA
	}
	step, inFlight := "", ""
	for _, h := range e.holds() {
		switch {
		case h.ID != id:
		case want != "" && h.Entry.Intended != "" && (h.Entry.SHA == want || h.Entry.Intended == want):
			if inFlight == "" { // the first, so the warning names one write
				step, inFlight = "write_in_flight", h.Entry.Intended
			}
		case (h.Entry.SHA != want || h.Entry.Intended != "") && step == "":
			step = "hold_changed" // with no landing ref, a write in flight is not the landing's
		}
	}
	if step != "" {
		dropParkedDoneWarnings(&out.Warnings, mark)
		out.Pending = append(out.Pending, id)
		if inFlight != "" {
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s: its hold has a write in flight (to %s) that sweep could not settle, so sweep does not close it; bops sync settles it once the remote is reachable, and a later sweep then closes the landing", lock.ShowID(id), lock.Scrub(inFlight)))
		}
		e.event("sweep", id, step, eventDeferred, want, nil)
		return nil
	}
	// The ledger was read before the lock too: a bead resumed and given back
	// since is no longer this landing, though it has no hold or ref left.
	if still, err := e.stillLanding(ctx, c, found); err != nil {
		out.Unknown = append(out.Unknown, id)
		return err
	} else if !still {
		dropParkedDoneWarnings(&out.Warnings, mark)
		out.Pending = append(out.Pending, id)
		e.event("sweep", id, "ledger_changed", eventDeferred, want, nil)
		return nil
	}
	if found {
		res, err := e.Lock.Delete(ctx, id, ref.SHA)
		if err != nil {
			out.Unknown = append(out.Unknown, id)
			e.event("sweep", id, "ref_delete", OutcomeUnreachable, ref.SHA, err)
			return err
		}
		if res.Outcome != lock.Gone {
			out.Pending = append(out.Pending, id)
			e.event("sweep", id, "ref_delete", OutcomeLost, ref.SHA, nil)
			return nil
		}
		e.event("sweep", id, "ref_delete", "deleted", ref.SHA, nil)
	}
	if _, err := e.BD.Run(ctx, "close", id, "--reason", sweepCloseReason(c.last)); err != nil {
		out.Unknown = append(out.Unknown, id) // a later sweep finds no ref and closes it
		return err
	}
	out.Closed = append(out.Closed, id)
	e.event("sweep", id, "close", "closed", "", nil)
	if w := c.movedWarning(); w != "" {
		out.Warnings = append(out.Warnings, w)
	}
	// bops:landing displays the landing ref, which is gone now (SPEC §3.1).
	// The close is the outcome that matters, so a label that stays is a
	// warning with the command that removes it, never an unclosed bead.
	if c.issue.HasLabel("bops:landing") {
		if _, err := e.BD.Run(ctx, "label", "remove", id, "bops:landing"); err != nil {
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s closed, but its bops:landing label stayed: run `bd label remove %s bops:landing`: %s", lock.ShowID(id), lock.ShowID(id), lock.Scrub(err.Error())))
		}
	}
	return nil
}

func withLockRetry(ctx context.Context, env *Env, args ...string) ([]byte, error) {
	b, err := env.BD.Run(ctx, args...)
	if err != nil && isLockError(err) {
		env.sleepFor(5 * time.Second)
		return env.BD.Run(ctx, args...)
	}
	return b, err
}

// lockErrors are the contention messages in the bd 1.3.4 binary. Matching the
// bare word "lock" also matched "blocked" and "clock".
var lockErrors = []string{
	"database is locked",
	"locked by another dolt process",
	"lock already held by another process",
	"lock timeout exceeded",
}

func isLockError(err error) bool {
	s := strings.ToLower(err.Error())
	for _, m := range lockErrors {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}
