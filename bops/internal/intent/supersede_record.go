package intent

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// A superseding display (supersedeIfMoot, supersedeBeforeDrop) is a write to
// this machine's ledger that shows another run's claim over a release that
// was moot. It stays local until a push lands, and the hold that led to it
// may be dropped at once, so nothing in the journal owes it a second look:
// were its push to fail and the holder to release, or another run to take the
// ref, before the next push, that push would publish the stale display
// unchecked (ledger_conflict on the assignee, or a stray run: label).
//
// So each such write is recorded in the clone's run state first
// (runstate.SupersededDisplay: the bead and the ref's sha and generation it
// showed), every push checks the records against the claim refs read now
// (recheckSuperseded), correcting a display whose ref has moved on, and the
// record is cleared once a push has landed (clearSuperseded).

// recordSupersededDisplay records, before the write, that this clone's
// ledger is about to show ref's holder over a release of id.
func (e *Env) recordSupersededDisplay(cmd, id string, ref *lock.Ref) error {
	if e.Store == nil {
		return nil
	}
	return e.Store.SetSupersededDisplay(runstate.SupersededDisplay{
		Bead: id, At: time.Now().UTC(), SHA: ref.SHA, Gen: ref.Gen,
		Run: ref.Run, Actor: ref.Actor, State: ref.State, Command: cmd,
	})
}

// writeSupersedingDisplay writes ref's holder's display over cur and keeps it
// on record: the record first, so a write is never unrecorded, and again after
// a write that landed, so a push that took its snapshot between the two (and
// carried neither the record's display nor this write) does not clear a record
// whose display it never published: clearSuperseded only clears a record as
// the snapshot saw it, and the second write changes its time.
func (e *Env) writeSupersedingDisplay(ctx context.Context, cmd string, cur *ledger.Issue, ref *lock.Ref) (bool, error) {
	if err := e.recordSupersededDisplay(cmd, cur.ID, ref); err != nil {
		return false, fmt.Errorf("the display that supersedes a release on this machine's ledger could not be recorded: %w", err)
	}
	wrote, err := e.showRefHolder(ctx, cur, ref)
	if err != nil || !wrote {
		return wrote, err
	}
	if err := e.recordSupersededDisplay(cmd, cur.ID, ref); err != nil {
		return true, fmt.Errorf("the display that supersedes a release on this machine's ledger was written, and its record could not be refreshed: %w", err)
	}
	return true, nil
}

// recheckSuperseded checks every recorded superseding display of this clone
// against its claim ref, read now, before the ledger is pushed. A display
// whose ref is still the one it showed is left. One whose ref has moved on
// is corrected under its bead's lock: to the ref's present holder's display
// (showRefHolder), or, with the ref gone, to the bead unclaimed when the
// ledger still shows the record's claim (a landing is left to sweep). Either
// way the command warns, and the record follows the ref, or is cleared. The
// push fails instead when a ref or display cannot be read, when the write
// fails, or when another bops process holds the bead: the ledger is never
// published with such a display unchecked, and the error says what clears it.
func (e *Env) recheckSuperseded(ctx context.Context) error {
	if e.Store == nil {
		return nil
	}
	e.supersedeSkipped = nil
	recs, err := e.Store.SupersededDisplays()
	if err != nil {
		return &lock.Error{Code: lock.CodeJournal, Err: fmt.Errorf("a record of a claim display this machine wrote cannot be read, so no ledger push from this clone can check it; delete the file it names (it is only a record, and the display it kept is then not re-checked): %w", err)}
	}
	for _, d := range recs {
		if err := e.recheckOne(ctx, d); err != nil {
			return err
		}
	}
	return nil
}

// supersededAdvice names what clears a record whose check failed the push.
func supersededAdvice(id string) string {
	return fmt.Sprintf("a later push or bops sync from this checkout checks it again once that works, or bops release %s --reason abandoned from the run that holds it gives the bead back", lock.ShowID(id))
}

// readRecordedRef reads id's claim ref for a recorded display's check, naming
// the bead and what clears it when the read fails.
func (e *Env) readRecordedRef(ctx context.Context, id string) (*lock.Ref, error) {
	ref, err := e.Lock.Read(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("%s: a claim display this machine wrote over a release is not on the remote yet, and its claim ref could not be read to check who holds the bead, so the ledger is not pushed; %s: %w", lock.ShowID(id), supersededAdvice(id), err)
	}
	return ref, nil
}

func (e *Env) recheckOne(ctx context.Context, d runstate.SupersededDisplay) error {
	if err := lock.ValidateID(d.Bead); err != nil {
		// Nothing can read its ref or bead: dropped rather than fail every push.
		e.warnTo(nil, fmt.Sprintf("a superseded display record names %s, which is not a bead id: dropped", lock.ShowID(d.Bead)))
		return e.Store.ClearSupersededDisplay(d.Bead)
	}
	ref, err := e.readRecordedRef(ctx, d.Bead)
	if err != nil {
		return err
	}
	if ref != nil && ref.Run != "" && ref.SHA == d.SHA {
		return nil // still the holder it showed
	}
	cmd := e.Command
	if cmd == "" {
		cmd = "push"
	}
	if !e.lockedBeads[d.Bead] {
		var warnings []string
		unlock, err := e.lockBead(ctx, cmd, d.Bead, &warnings, 0)
		for _, w := range warnings {
			e.warnTo(nil, w)
		}
		if lock.CodeOf(err) == lock.CodeContention {
			// Another bops process is working on this bead, which is not what
			// this push is for: its display is checked by the next push, and
			// this one leaves the record, never clears it.
			if e.supersedeSkipped == nil {
				e.supersedeSkipped = map[string]bool{}
			}
			e.supersedeSkipped[d.Bead] = true
			e.warnTo(nil, fmt.Sprintf("%s: a claim display this machine wrote over a release could not be checked, because another bops process on this machine is working on the bead; its record is kept and the next push checks it", lock.ShowID(d.Bead)))
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: its bead lock could not be taken to check a claim display this machine wrote over a release, so the ledger is not pushed; %s: %w", lock.ShowID(d.Bead), supersededAdvice(d.Bead), err)
		}
		defer unlock()
		// Under the lock the record and the ref are read again and judged as
		// they now are.
		fresh, ok, err := e.Store.SupersededDisplay(d.Bead)
		if err != nil {
			return &lock.Error{Code: lock.CodeJournal, Err: err}
		}
		if !ok {
			return nil // settled meanwhile
		}
		d = fresh
		if ref, err = e.readRecordedRef(ctx, d.Bead); err != nil {
			return err
		}
		if ref != nil && ref.Run != "" && ref.SHA == d.SHA {
			return nil
		}
	}
	if ref == nil || ref.Run == "" {
		// No ref on this read. One read that finds none is not the holder
		// having released (a read racing a ref swap, a mirror behind): the
		// display is taken down only when a read made now, after the first,
		// finds none too; if it finds the ref again, that is judged below.
		if ref, err = e.readRecordedRef(ctx, d.Bead); err != nil {
			return err
		}
		if ref != nil && ref.Run != "" && ref.SHA == d.SHA {
			return nil
		}
	}
	cur, err := e.show(ctx, d.Bead)
	if err != nil {
		if beadMissing(err) {
			return e.Store.ClearSupersededDisplay(d.Bead)
		}
		return fmt.Errorf("%s: its ledger display could not be read to check a claim display this machine wrote over a release, so the ledger is not pushed; %s: %w", lock.ShowID(d.Bead), supersededAdvice(d.Bead), err)
	}
	if cur.Status == "closed" {
		return e.Store.ClearSupersededDisplay(d.Bead)
	}
	if ref != nil && ref.Run != "" {
		// Another run holds the bead now: its display, and the record follows.
		wrote, err := e.writeSupersedingDisplay(ctx, cmd, cur, ref)
		if err != nil {
			return fmt.Errorf("%s: a claim display this machine wrote over a release could not be corrected to its claim ref's present holder, so the ledger is not pushed; %s: %w", lock.ShowID(d.Bead), supersededAdvice(d.Bead), err)
		}
		if wrote {
			e.event(cmd, d.Bead, "superseded_display", "corrected", ref.SHA, nil)
			e.warnTo(nil, fmt.Sprintf("%s: a claim display this machine wrote over a release, not on the remote yet, showed a holder whose claim ref has since moved to another run (generation %d), so before this push the ledger shows that run's claim instead", lock.ShowID(d.Bead), ref.Gen))
		}
		return nil
	}
	// No one holds the bead now: the holder the display showed released, or
	// the ref was reaped or deleted, elsewhere. Its own display, and its
	// release, are on the remote or on their way; this ledger must not
	// publish the claim over them.
	if !shownAsRecorded(cur, d) {
		return e.Store.ClearSupersededDisplay(d.Bead) // changed since: nothing of the record's left to correct
	}
	if d.State == lock.StateLanding {
		// A landing bead with no ref is sweep's crash-recovery case, not a
		// claim display to take down.
		e.warnTo(nil, fmt.Sprintf("%s: a landing display this machine wrote over a release, not on the remote yet, showed a run whose claim ref is gone; it is left as it is for bops sweep", lock.ShowID(d.Bead)))
		return e.Store.ClearSupersededDisplay(d.Bead)
	}
	var labels labelOps
	for _, l := range cur.LabelsWithPrefix("run:") {
		labels.remove = append(labels.remove, "run:"+l)
	}
	if _, err := e.update(ctx, d.Bead, append([]string{"--assignee", "", "--status", "open"}, labels.args()...)...); err != nil {
		return fmt.Errorf("%s: a claim display this machine wrote over a release could not be corrected now that its claim ref is gone, so the ledger is not pushed; %s: %w", lock.ShowID(d.Bead), supersededAdvice(d.Bead), err)
	}
	e.event(cmd, d.Bead, "superseded_display", "corrected", d.SHA, nil)
	e.warnTo(nil, fmt.Sprintf("%s: a claim display this machine wrote over a release, not on the remote yet, showed a holder whose claim ref is gone, so before this push the ledger shows the bead unclaimed (open, no assignee, no run label); that holder's own release, if it set another status, reaches this ledger with the next pull", lock.ShowID(d.Bead)))
	return e.Store.ClearSupersededDisplay(d.Bead)
}

// shownAsRecorded reports whether cur still shows the claim d recorded: in
// progress, under d's run label (or d's landing display), which is what the
// superseding write left.
func shownAsRecorded(cur *ledger.Issue, d runstate.SupersededDisplay) bool {
	if cur.Status != "in_progress" {
		return false
	}
	if d.State == lock.StateLanding {
		return cur.HasLabel("bops:landing")
	}
	return d.Run != "" && cur.HasLabel("run:"+d.Run) && !cur.HasLabel("bops:landing")
}

// supersededSnapshot is every record this clone holds now, taken before a
// push, so clearSuperseded clears only what that push carried.
func (e *Env) supersededSnapshot() []runstate.SupersededDisplay {
	if e.Store == nil {
		return nil
	}
	recs, err := e.Store.SupersededDisplays()
	if err != nil {
		return nil // the check read it first and failed the push; nothing to clear
	}
	// A record the check skipped (its bead busy) was not checked: it stays.
	return slices.DeleteFunc(recs, func(d runstate.SupersededDisplay) bool { return e.supersedeSkipped[d.Bead] })
}

// clearSuperseded clears the records in snap once a push has landed, each
// only if it is still the record the push carried: one written meanwhile, by
// another process of the clone, is not in the push and stays. A failed clear
// only warns, since the push has landed: the record is checked again by the
// next push, and cleared by the one after.
func (e *Env) clearSuperseded(snap []runstate.SupersededDisplay) {
	for _, d := range snap {
		cur, ok, err := e.Store.SupersededDisplay(d.Bead)
		if err == nil && ok && cur.At.Equal(d.At) && cur.SHA == d.SHA {
			err = e.Store.ClearSupersededDisplay(d.Bead)
		}
		if err != nil {
			e.warnTo(nil, fmt.Sprintf("%s: the ledger was pushed, but its record of a claim display it superseded could not be cleared: %s", lock.ShowID(d.Bead), lock.Scrub(err.Error())))
		}
	}
}
