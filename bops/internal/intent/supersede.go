package intent

import (
	"context"
	"fmt"
	"strings"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// supersedeMootReleases is pushLedger's check before it publishes this
// machine's ledger: a release written here that must not reach the remote
// as it stands is superseded first, by a display that shows the live holder
// of the bead's claim ref again (showRefHolder), and the command warns.
// Nothing is reset: the superseding display is one more local write, which
// the push carries with the rest, the release's bops:released comment
// included.
//
// Two kinds of hold in this clone have such a release:
//
//   - a release pending its push (release_pending, any reason), whose ref
//     another run has taken since (claim --force, claim --resume or reap
//     elsewhere), held or landing: its display would be published over that
//     run's. A pending release whose ref is still its own is what this push
//     is for, and is left as it is; so is one whose ref is gone, no one
//     holding the bead.
//   - a release stopped part way: a hold still held here, ledger pending
//     (release writes that before its display, write-ahead), whose bead no
//     longer shows its run label, or shows bops:hold. Its display is two
//     writes (the update, then the bops:released comment), and the release
//     did not happen, so its ref decides what the ledger shows: this run's
//     claim again while the ref is still the hold's, or the run that took it
//     since. Its rerun releases. A hold whose claim display was never
//     written (a claim's whose write failed) looks the same here, and is
//     shown as the claim too, as sync would show it. With the ref gone (a
//     reap, gc or forced release elsewhere) there is no claim to show
//     again, so the release is finished instead: its bops:released comment,
//     recorded on the hold before its display, is written, and the hold
//     dropped (finishPartRelease). A hold with no such record
//     (a bops before it) is published as it stands.
//
// Each such hold is checked against its claim ref read now (mootCheck), and
// one that needs a write is checked again and written under its bead's lock
// (supersedeIfMoot). The push fails instead when such a bead is busy with
// another bops process, when a ref or ledger display cannot be read, or
// when the superseding write fails: the ledger is never published with such
// a release unchecked, and the error names the bead and what clears it.
// Under lock.mode none there is no ref to check against, and nothing is
// done.
//
// The check is as good as the ref read it makes: a claim another machine
// takes between that read and the push still meets this release, as it met
// every release before the check existed, and its holder's next push or
// sync shows its claim again.
func (e *Env) supersedeMootReleases(ctx context.Context) error {
	if e.LockOff || e.Lock == nil {
		return nil
	}
	if e.Store != nil {
		// Another process of this clone may have written a hold since this
		// command read the state file.
		if err := e.Store.Refresh(); err != nil {
			return &lock.Error{Code: lock.CodeJournal, Err: err}
		}
	}
	// A superseding display a failed push left local is checked against its
	// claim ref again first, before any hold below writes a new one.
	if err := e.recheckSuperseded(ctx); err != nil {
		return err
	}
	// A hold whose id fails lock.ValidateID is skipped, with a warning: its
	// ref and bead cannot be read, and nothing settles it but a lead's edit
	// of state.json, so it must not fail every push.
	for _, h := range e.skipInvalidHolds(e.allHolds(), nil, nil) {
		if err := e.supersedeIfMoot(ctx, h); err != nil {
			return err
		}
	}
	return nil
}

// pendingRelease reports whether h is a release written to this machine's
// ledger whose push has not landed.
func pendingRelease(h runstate.Entry) bool { return h.ReleasePending && !h.DeletePending }

// partialRelease reports whether h may be a release stopped part way: a hold
// held here whose ledger display is owed, with no write in flight.
func partialRelease(h runstate.Entry) bool {
	return !h.Given() && h.LedgerPending && !h.Legacy() && h.Intended == "" && h.Phase != runstate.PhasePushing
}

// halfReleased reports whether cur shows a release of run's claim begun: its
// run label gone (a release's update takes it off), or bops:hold, which no
// claim display carries.
func halfReleased(cur *ledger.Issue, run string) bool {
	return !cur.HasLabel("run:"+run) || cur.HasLabel("bops:hold")
}

// clearsPending names what clears a hold whose check failed the push.
func (e *Env) clearsPending(h cloneHold) string {
	if h.entry.Given() {
		return fmt.Sprintf("bops sync from this checkout finishes the release of %s once that works", lock.ShowID(h.id))
	}
	return fmt.Sprintf("bops sync from this checkout shows the claim again once that works, or bops release %s --reason abandoned gives it back (as run %s, or from any worktree of this clone once that run's worktree is gone); if the bead cannot be read at all, bops release %s --reason abandoned --drop-hold drops this machine's hold without reading it, leaving the claim ref and the ledger display as they are", lock.ShowID(h.id), ShowRun(h.run), lock.ShowID(h.id))
}

// mootAction is what supersedeIfMoot writes for a hold: ref's holder's
// display over cur, which shows the hold's release, or, with finish and no
// ref left, the hold's own release finished (finishPartRelease).
type mootAction struct {
	cur    *ledger.Issue
	ref    *lock.Ref
	own    bool // the ref is still the hold's: a release stopped part way
	finish bool // the ref is gone: a release stopped part way, finished (finishPartRelease)
}

// supersedeIfMoot checks h and, when its release must be superseded, does so
// under h's bead lock; a part-way release whose ref is gone is finished
// instead, and its hold dropped. The check is made first without the lock (it only
// reads), so a push never waits on another bead's lock for a hold that
// needs nothing: two processes of this clone, each pushing while holding
// its own bead's lock, never wait on each other. Only a hold that needs a
// write takes its lock, without waiting: a bead another bops process is
// working on then fails the push, naming it. Under the lock the hold is
// read again and checked afresh, so one another process changed meanwhile
// is judged as it now is, never skipped.
func (e *Env) supersedeIfMoot(ctx context.Context, h cloneHold) error {
	act, err := e.mootCheck(ctx, h, e.lockedBeads[h.id])
	if err != nil || act == nil {
		return err
	}
	cmd := e.Command
	if cmd == "" {
		cmd = "push"
	}
	if !e.lockedBeads[h.id] {
		var warnings []string
		unlock, err := e.lockBead(ctx, cmd, h.id, &warnings, 0)
		for _, w := range warnings {
			e.warnTo(nil, w)
		}
		if lock.CodeOf(err) == lock.CodeContention {
			return fmt.Errorf("%s: its release on this machine's ledger must be superseded before the ledger is pushed, and another bops process on this machine is working on the bead, so the ledger is not pushed; retry once that process is done, or %s: %w", lock.ShowID(h.id), e.clearsPending(h), err)
		}
		if err != nil {
			return fmt.Errorf("%s: its bead lock could not be taken to supersede its release on this machine's ledger, so the ledger is not pushed; %s: %w", lock.ShowID(h.id), e.clearsPending(h), err)
		}
		defer unlock()
		fresh, ok := e.cloneHoldOf(h.run, h.id)
		if !ok {
			return nil // settled meanwhile
		}
		if act, err = e.mootCheck(ctx, fresh, false); err != nil || act == nil {
			return err
		}
		h = fresh
	}
	if act.finish {
		if err := e.finishPartRelease(ctx, cmd, h.id, h.run, h.entry); err != nil {
			return fmt.Errorf("%s: a release on this machine's ledger stopped part way and its claim ref is gone, and it could not be finished (its bead read, or its bops:released comment written), so the ledger is not pushed; bops sync from this checkout finishes it once that works: %w", lock.ShowID(h.id), err)
		}
		// Its display is whole and its ref gone: the hold owes nothing, and
		// is dropped, as sync would drop it. Should this push fail, sync's
		// publishes the release, as for any local write.
		if err := e.dropHold(h); err != nil {
			return &lock.Error{Code: lock.CodeJournal, Err: err}
		}
		e.event(cmd, h.id, "ref_check", OutcomeLost, "", nil)
		return nil
	}
	// A display that is another run's claim stays local until a push lands:
	// kept on record so every push until then checks it against the ref again
	// (recheckSuperseded), whatever becomes of this hold. The hold's own
	// claim shown again is not another run's.
	show := e.showRefHolder
	if !act.own {
		show = func(ctx context.Context, cur *ledger.Issue, ref *lock.Ref) (bool, error) {
			return e.writeSupersedingDisplay(ctx, cmd, cur, ref)
		}
	}
	wrote, err := show(ctx, act.cur, act.ref)
	if err != nil {
		return fmt.Errorf("%s: the release on this machine's ledger could not be superseded with its claim ref's holder, so the ledger is not pushed; %s: %w", lock.ShowID(h.id), e.clearsPending(h), err)
	}
	if !wrote {
		return nil
	}
	e.event(cmd, h.id, "release", "superseded", act.ref.SHA, nil)
	if act.own {
		e.warnTo(nil, fmt.Sprintf("%s: this machine's ledger did not show its claim (a release stopped part way, or a claim display not written yet) while its claim ref is still held here, so before this push the ledger shows the claim again (assignee, run label, in progress, no bops:hold); any bops:released comment it wrote stands, but the claim is live; if a release failed, rerun bops release %s", lock.ShowID(h.id), lock.ShowID(h.id)))
	} else {
		e.warnTo(nil, supersededWarning(h.id, act.ref))
	}
	return nil
}

// cloneHoldOf is run's hold of id in this clone as the state file now has
// it.
func (e *Env) cloneHoldOf(run, id string) (cloneHold, bool) {
	if e.Store == nil {
		if run != e.Run.ID {
			return cloneHold{}, false
		}
		entry, ok := e.Run.Held[id]
		return cloneHold{id: id, run: run, entry: entry}, ok
	}
	for _, h := range e.Store.Holds() {
		if h.Run == run && h.ID == id {
			return cloneHold{id: id, run: run, worktree: h.Worktree, name: h.Name, stranded: h.Stranded, entry: h.Entry}, true
		}
	}
	return cloneHold{}, false
}

// mootCheck reads what h's check needs and returns the write it calls for,
// nil when none. It writes nothing. With heldBefore, the command held the
// bead's lock before this push: a pending release of that bead is the one
// the command has just read the ref for, under that lock (release, sync,
// or the next command on the bead settling it), so it is not read again. A read that fails is an error
// naming the bead and what clears it.
func (e *Env) mootCheck(ctx context.Context, h cloneHold, heldBefore bool) (*mootAction, error) {
	pending, partial := pendingRelease(h.entry), partialRelease(h.entry)
	if pending && heldBefore {
		return nil, nil
	}
	if !pending && !partial {
		// A part-way release whose hold has a write in flight (a refresh
		// whose outcome was never read) is finished once its ref is gone, as
		// a drop finishes it; with the ref there, or a bead closed or showing
		// the claim whole (which sync's drop clears), it waits for the
		// command that settles the write, as before.
		if _, ok := partEvent(h.entry); !ok {
			return nil, nil
		}
		cur, err := e.show(ctx, h.id)
		if err != nil {
			if beadMissing(err) {
				return nil, nil
			}
			return nil, fmt.Errorf("%s: its ledger display could not be read to check for a release stopped part way, so the ledger is not pushed; %s: %w", lock.ShowID(h.id), e.clearsPending(h), err)
		}
		if cur.Status == "closed" || !halfReleased(cur, h.run) {
			return nil, nil
		}
		ref, err := e.readRef(ctx, h.id)
		if err != nil {
			return nil, fmt.Errorf("%s: a release on this machine's ledger stopped part way, and its claim ref could not be read to check whether it is gone, so the ledger is not pushed; %s: %w", lock.ShowID(h.id), e.clearsPending(h), err)
		}
		if ref == nil || ref.Run == "" {
			return &mootAction{finish: true}, nil
		}
		return nil, nil
	}
	var cur *ledger.Issue
	if partial {
		// Read here first, so a hold whose display is shown whole costs no
		// ref read.
		var err error
		if cur, err = e.show(ctx, h.id); err != nil {
			if beadMissing(err) {
				return nil, nil
			}
			return nil, fmt.Errorf("%s: its ledger display could not be read to check for a release stopped part way, so the ledger is not pushed; %s: %w", lock.ShowID(h.id), e.clearsPending(h), err)
		}
		if cur.Status == "closed" || !halfReleased(cur, h.run) {
			return nil, nil
		}
	}
	ref, err := e.readRef(ctx, h.id)
	if err != nil {
		return nil, fmt.Errorf("%s: a release on this machine's ledger is not on the remote yet, and its claim ref could not be read to check who holds the bead, so the ledger is not pushed; %s: %w", lock.ShowID(h.id), e.clearsPending(h), err)
	}
	if ref == nil || ref.Run == "" {
		// No one holds the claim: a pending release shows the bead as it
		// is, and a part-way one, with no claim to show again, is finished.
		if _, ok := partEvent(h.entry); partial && ok {
			return &mootAction{finish: true}, nil
		}
		return nil, nil
	}
	own := ref.SHA == h.entry.SHA
	switch {
	case pending && own:
		return nil, nil // still its own: this push publishes it, and its ref goes after
	case partial && own && ref.State != lock.StateHeld:
		return nil, nil // its own landing: a done release's, which settles it
	}
	if cur == nil {
		if cur, err = e.show(ctx, h.id); err != nil {
			if beadMissing(err) {
				return nil, nil
			}
			return nil, fmt.Errorf("%s: its ledger display could not be read to supersede a moot release, so the ledger is not pushed; %s: %w", lock.ShowID(h.id), e.clearsPending(h), err)
		}
	}
	return &mootAction{cur: cur, ref: ref, own: own}, nil
}

// supersededWarning says a release of id on this machine's ledger was
// superseded by the display of ref's holder, which took the ref since. It
// names the ref's generation, not its run or actor: those are free text
// anyone with push access writes, and this warning reaches session-start's
// document too.
func supersededWarning(id string, ref *lock.Ref) string {
	shown := "that claim (its actor as assignee, its run label, in progress, no bops:hold)"
	if ref.State == lock.StateLanding {
		shown = "that run's landing (no assignee, in progress, bops:landing)"
	}
	return fmt.Sprintf("%s: another run took its claim ref (generation %d) while this machine's release of it was not on the remote, so that release is moot: this machine's ledger shows %s again before it is pushed; the release's bops:released comment stands, but that claim is live", lock.ShowID(id), ref.Gen, shown)
}

// supersedeBeforeDrop is the check of a hold about to be dropped because
// another run holds its ref now (ref, at another sha): a release of that
// hold on this machine's ledger, pending its push or stopped part way, is
// what only that hold finds, so its display is superseded by ref's
// holder's first (showRefHolder), with a warning. A hold that is neither,
// or a part-way one whose bead shows its claim whole, is left to be dropped
// as it was. With no ref (ref nil, or naming no run) no one holds the bead:
// a part-way release is finished instead (finishPartRelease), and a pending
// one shows the bead as it is. A failed read or write is an error, and the
// caller keeps the hold for the next command. cmd names the command in the
// event.
func (e *Env) supersedeBeforeDrop(ctx context.Context, cmd, id, run string, h runstate.Entry, ref *lock.Ref) error {
	if e.LockOff || ref != nil && ref.SHA == h.SHA {
		return nil
	}
	if ref == nil || ref.Run == "" {
		if err := e.finishPartRelease(ctx, cmd, id, run, h); err != nil {
			return fmt.Errorf("the claim ref of %s is gone, and a release of it on this machine's ledger stopped part way could not be finished, so the hold is kept: %w", lock.ShowID(id), err)
		}
		return nil
	}
	// Not partialRelease: a hold about to be dropped is judged by what its
	// bead shows, whatever write it had in flight, which no longer matters.
	pending, partial := pendingRelease(h), !h.Given() && h.LedgerPending && !h.Legacy()
	if !pending && !partial {
		return nil
	}
	cur, err := e.show(ctx, id)
	if err != nil {
		if beadMissing(err) {
			return nil
		}
		return fmt.Errorf("another run took the claim ref of %s (generation %d), and the release of it on this machine's ledger could not be read to supersede it, so the hold is kept: %w", lock.ShowID(id), ref.Gen, err)
	}
	if !pending && (cur.Status == "closed" || !halfReleased(cur, run)) {
		return nil
	}
	// The hold is dropped once this returns, and the display written next
	// stays local until a push lands: it is recorded, so a later push
	// checks it against the ref again (recheckSuperseded).
	wrote, err := e.writeSupersedingDisplay(ctx, cmd, cur, ref)
	if err != nil {
		return fmt.Errorf("another run took the claim ref of %s (generation %d), and the release of it on this machine's ledger could not be superseded, so the hold is kept: %w", lock.ShowID(id), ref.Gen, err)
	}
	if wrote {
		e.event(cmd, id, "release", "superseded", ref.SHA, nil)
		e.warnTo(nil, supersededWarning(id, ref))
	}
	return nil
}

// partEvent returns the event line of h's release recorded before its
// display (runstate.Entry.PartRelease), when h may be that release stopped
// part way and the line is one release writes: a bops:released line naming a
// run, a reason other than done and an op, and nothing else.
func partEvent(h runstate.Entry) (string, bool) {
	ev := h.PartRelease()
	if ev == "" || h.Legacy() {
		return "", false
	}
	kind, f := eventFields(ev)
	if kind != evReleased || !validRun(f["run"]) || f["reason"] == "done" || !contains(ReleaseReasons, f["reason"]) || !opIDPattern.MatchString(f["op"]) {
		return "", false
	}
	return ev, releasedEvent(f["run"], f["reason"], f["op"]) == ev
}

// finishPartRelease finishes a release of id stopped part way (its update
// written, its bops:released comment not) whose claim ref is gone: with no
// claim left to show again, the release is the display, so its comment, the
// event line recorded on the hold before its display (partEvent), is written
// on this machine's ledger, with a warning. The release's text, if it had
// any, is not on the hold: a failed release that returned saved it to a file
// it named (saved_to); one killed between its two writes lost it. Nothing is written for a hold with no such record (one from a
// bops before it, which is published as it stands, as before), for a bead
// closed or showing the claim of holder (the hold's run, which may not be
// the releasing run's: a stranded hold released from another worktree)
// whole, for one no longer as the release's update left it (an assignee, or
// a status other than open or blocked: taken since with bd alone), for a hold
// whose claim comment (by its claim id) is not on the bead,
// when the comment follows that claim comment already, or when another claim
// or release does (the bead moved on). A failed read or write is an error.
func (e *Env) finishPartRelease(ctx context.Context, cmd, id, holder string, h runstate.Entry) error {
	ev, ok := partEvent(h)
	if !ok {
		return nil
	}
	cur, err := e.show(ctx, id)
	if err != nil {
		if beadMissing(err) {
			return nil
		}
		return err
	}
	if cur.Status == "closed" || !halfReleased(cur, holder) {
		return nil
	}
	if cur.Assignee != "" || cur.Status != "open" && cur.Status != "blocked" {
		// Not as the release's update left it (no assignee, open or blocked):
		// taken since with bd alone, which writes no claim comment.
		return nil
	}
	if h.Claim == "" {
		return nil // no claim id to find the hold's comment by: as it stands
	}
	comments, err := e.comments(ctx, id)
	if err != nil {
		return err
	}
	// Only what follows the hold's own claim comment (its claim id, as
	// findOp reads it) is this hold's: an earlier hold's release with the
	// same line (a derived op repeats) is not this one, and a claim or
	// release by anyone after it but this one means the bead moved on (a
	// reap, then a claim elsewhere), which this release must not follow.
	claimed := evClaimed + " run=" + holder + " "
	seen, moved := false, false
	for _, c := range comments {
		if strings.HasPrefix(c.Text, claimed) && claimID(c.Text) == h.Claim {
			seen, moved = true, false
			continue
		}
		if k, _ := eventFields(c.Text); !seen || k != evReleased && k != evClaimed {
			continue
		}
		if first, _, _ := strings.Cut(c.Text, "\n"); strings.TrimSpace(first) == ev {
			return nil // written already: only the hold's mark was owed
		}
		moved = true
	}
	if !seen || moved {
		return nil // not this hold's bead to finish: as it stands
	}
	if err := e.addReleasedComment(ctx, id, ev, ""); err != nil {
		return err
	}
	e.event(cmd, id, "release", "finished", h.SHA, nil)
	e.warnTo(nil, fmt.Sprintf("%s: a release of it stopped part way (its update written, its bops:released comment not) and its claim ref is gone, so no claim is left to show again: the release is finished on this machine's ledger, its bops:released comment written now; any release text is not in it (a failed release that returned saved it to the file its saved_to named; one killed part way lost it)", lock.ShowID(id)))
	return nil
}

// showRefHolder writes, over a release on this machine's ledger, what ref's
// holder shows: a held ref's claim (showLiveHolder), or a landing ref's done
// release (showLanding). It reports whether it wrote.
func (e *Env) showRefHolder(ctx context.Context, cur *ledger.Issue, ref *lock.Ref) (bool, error) {
	if ref.State == lock.StateLanding {
		return e.showLanding(ctx, cur)
	}
	return e.showLiveHolder(ctx, cur, ref)
}

// showLiveHolder writes the claim display of ref's holder: its actor as
// assignee, in progress, its run label and no other, and no bops:hold or
// bops:landing (claimLabels). A deferred status, which no release sets, is a
// person's and is kept, as sync keeps it; a blocked one may be the release's
// own, and is not. A ref naming no actor leaves the assignee as it is. Only
// what differs is written, in one update; a closed bead is left as it is.
// It reports whether it wrote.
func (e *Env) showLiveHolder(ctx context.Context, cur *ledger.Issue, ref *lock.Ref) (bool, error) {
	if cur.Status == "closed" {
		return false, nil
	}
	var fields []string
	if ref.Actor != "" && cur.Assignee != ref.Actor {
		fields = append(fields, "--assignee", ref.Actor)
	}
	if cur.Status != "in_progress" && cur.Status != "deferred" {
		fields = append(fields, "--status", "in_progress", "--force")
	}
	labels := claimLabels(cur, ref.Run)
	if len(fields) == 0 && labels.empty() {
		return false, nil
	}
	if _, err := e.update(ctx, cur.ID, append(fields, labels.args()...)...); err != nil {
		return false, err
	}
	return true, nil
}

// showLanding writes the display of the done release whose landing ref is
// ref, as releaseDisplay writes one: no assignee, in progress, bops:landing,
// no run label and no bops:hold. A status a release sets (open, blocked)
// goes back to in progress; a deferred one, which no release sets, is a
// person's and is kept, with no bops:landing, which sweep (in-progress beads
// only) would never take off. A closed bead is left as it is. It reports
// whether it wrote.
func (e *Env) showLanding(ctx context.Context, cur *ledger.Issue) (bool, error) {
	if cur.Status == "closed" {
		return false, nil
	}
	var fields []string
	if cur.Assignee != "" {
		fields = append(fields, "--assignee", "")
	}
	if cur.Status != "in_progress" && cur.Status != "deferred" {
		fields = append(fields, "--status", "in_progress", "--force")
	}
	var labels labelOps
	if !cur.HasLabel("bops:landing") && cur.Status != "deferred" {
		labels.add = []string{"bops:landing"}
	}
	for _, r := range cur.LabelsWithPrefix("run:") {
		labels.remove = append(labels.remove, "run:"+r)
	}
	if cur.HasLabel("bops:hold") {
		labels.remove = append(labels.remove, "bops:hold")
	}
	if len(fields) == 0 && labels.empty() {
		return false, nil
	}
	if _, err := e.update(ctx, cur.ID, append(fields, labels.args()...)...); err != nil {
		return false, err
	}
	return true, nil
}
