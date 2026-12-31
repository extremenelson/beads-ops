package intent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/extremenelson/beads-ops/bops/internal/bdx"
	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// The git ref decides who holds a bead. The ledger is a display that catches
// up, so its writes here are best effort. See
// docs/designs/bops-claim-lock-v0.1.0.md.

// Outcomes of a write that uses the lock.
const (
	OutcomeClaimed     = "claimed"
	OutcomeHeld        = "held"
	OutcomeReleased    = "released"
	OutcomeLost        = "lost"
	OutcomeRefused     = "refused"
	OutcomeUnreachable = "unreachable"
	OutcomeError       = "error"
)

// eventDeferred is an events.jsonl outcome only: sync or sweep left a bead
// for the process working on it, or for a later run to read again (bops-yph).
const eventDeferred = "deferred"

const maxPushTries = 5

const (
	retryAdvice       = "retry after 30 seconds, at most 3 times, then stop and report it"
	waitAdvice        = "the remote asked to wait: retry after retry_after seconds, doubling the wait each time to at most 900, at most 3 times, then stop and report it"
	contentionAdvice  = "a git or bops process on this clone is updating this bead or its refs; retry in a few seconds, at most 3 times, then stop and report it"
	sideEffectsAdvice = "no ledger writes were made; if the ref was written, the local journal records it and the next claim or sync settles it"
)

// Holder says who has a bead, for an agent that lost it.
type Holder struct {
	Actor      string `json:"actor"`
	Run        string `json:"run"`
	AgeMinutes int    `json:"age_minutes"`
	// Generation is the holder's claim generation from its ref (SPEC §3.0),
	// normally higher than the caller's when a takeover superseded it; it is
	// display, never compared to decide ownership. Omitted when unrecorded,
	// as on a ref from an older bops or a ledger holder.
	Generation int `json:"generation,omitempty"`
	// gone marks a lost claim whose ref no longer exists (settleReleaseAs,
	// doneOffProgress): there is no holder to name.
	gone bool
}

func negative(outcome string) bool { return outcome == OutcomeLost || outcome == OutcomeRefused }

func (e *Env) holder(r *lock.Ref) *Holder {
	if r == nil {
		return nil
	}
	h := &Holder{Actor: r.Actor, Run: r.Run, Generation: r.Gen}
	if !r.At.IsZero() && e.now().After(r.At) {
		h.AgeMinutes = int(e.now().Sub(r.At).Minutes())
	}
	return h
}

func (e *Env) event(cmd, id, step, outcome, sha string, err error) {
	if e.Store == nil {
		return
	}
	ev := runstate.Event{At: e.now(), Run: e.Run.ID, Command: cmd, Bead: id, Step: step, Outcome: outcome, SHA: sha}
	if err != nil {
		ev.Code, ev.Detail = lock.CodeOf(err), lock.Scrub(err.Error())
	}
	e.Store.Log(ev)
}

func (e *Env) setLedgerPending(id string, pending bool) {
	if e.Store != nil {
		_ = e.Store.SetLedgerPending(id, pending) // the next sync compares anyway
	}
}

// checkRemote refuses a lock that would live apart from the ledger. A ledger
// with no Dolt remote is the degenerate case: the lock would have no ledger
// beside it at all. A list that fails or does not parse is not compared, and
// the ledger reports its own failure later.
func (e *Env) checkRemote(ctx context.Context) error {
	url, err := e.Lock.RemoteURL(ctx)
	if err != nil {
		return err
	}
	if err := e.Lock.CheckPushURLs(ctx); err != nil {
		return err // several push URLs are several arbiters for one claim (bops-azhj)
	}
	return ledgerBeside(ctx, e.BD, e.Lock.RemoteName(), url).err()
}

// The fixes for a lock remote with no ledger beside it.
const (
	noDoltRemoteFix   = "add a Dolt remote on the same repository (`bd dolt remote add origin git+<that URL>`, e.g. git+https://… or git+ssh://…), or for a single-machine repo set lock.mode to none in .bops.json ({\"lock\": {\"mode\": \"none\"}})"
	otherDoltRepoFix  = "point it at the ledger's repository or set lock.remote"
	doltRemoteCheckID = "dolt_remote"
)

// besideResult is how the Dolt remote list compares with the lock remote.
// cause is empty when a Dolt remote matches; read is false when the list
// failed or did not parse, so nothing was compared.
type besideResult struct {
	read, matched bool
	cause, fix    string
}

func (b besideResult) err() error {
	if b.cause == "" {
		return nil
	}
	return &lock.Error{Code: lock.CodeRemoteMismatch, Err: errors.New(b.cause + "; " + b.fix)}
}

type doltRemote struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// doltRemotes reads bd's Dolt remote list. ok is false when the list fails or
// does not parse.
func doltRemotes(ctx context.Context, bd bdx.Runner) (remotes []doltRemote, ok bool) {
	raw, err := bd.Run(ctx, "dolt", "remote", "list", "--json")
	if err != nil {
		return nil, false
	}
	if err := json.Unmarshal(raw, &remotes); err != nil {
		return nil, false
	}
	return remotes, true
}

// ledgerBeside compares the Dolt remote list with the lock remote at url.
func ledgerBeside(ctx context.Context, bd bdx.Runner, name, url string) besideResult {
	remotes, ok := doltRemotes(ctx, bd)
	if !ok {
		return besideResult{} // cannot compare, and the ledger has its own failure to report
	}
	return compareRemotes(remotes, name, url)
}

func compareRemotes(remotes []doltRemote, name, url string) besideResult {
	if len(remotes) == 0 {
		return besideResult{read: true, cause: fmt.Sprintf("lock remote %s (%s) has no ledger beside it: there is no Dolt remote, so the lock would not be shared with the ledger", name, url), fix: noDoltRemoteFix}
	}
	for _, r := range remotes {
		if lock.SameRemote(url, r.URL) {
			return besideResult{read: true, matched: true}
		}
	}
	return besideResult{read: true, cause: fmt.Sprintf("lock remote %s (%s) is not the Dolt remote %s, so the lock would not be shared with the ledger", name, url, remotes[0].URL), fix: otherDoltRepoFix}
}

// noLedgerRemote is the remote_mismatch error for lock.mode ref with no Dolt
// remote at all, or nil. Sync and sweep return it instead of bd's "no remote"
// pull failure; land and release, which have already done their work, turn
// it into a warning. A Dolt remote on another repository is checkRemote's and
// doctor's concern: the ledger still publishes there.
func (e *Env) noLedgerRemote(ctx context.Context) error {
	if e.LockOff || e.Lock == nil {
		return nil
	}
	remotes, ok := doltRemotes(ctx, e.BD)
	if !ok || len(remotes) > 0 {
		return nil
	}
	url, err := e.Lock.RemoteURL(ctx)
	if err != nil {
		return nil // the lock's own steps report a missing lock remote
	}
	return compareRemotes(remotes, e.Lock.RemoteName(), url).err()
}

// noLedgerRemoteWarning says a write was kept on this machine because the
// lock.mode ref ledger has no Dolt remote, or is "" when it has one.
func (e *Env) noLedgerRemoteWarning(ctx context.Context) string {
	if err := e.noLedgerRemote(ctx); err != nil {
		return noDoltRemoteWarning + ": " + lock.Scrub(err.Error())
	}
	return ""
}

// DoltRemoteCheck is doctor's dolt_remote check under lock.mode ref: the
// ledger's Dolt remote must be on the lock remote's repository. It fails with
// remote_mismatch when there is no Dolt remote or none matches, and is skipped
// when the lock remote is missing or the list cannot be read.
func DoltRemoteCheck(ctx context.Context, bd bdx.Runner, l *lock.Lock) lock.Check {
	url, err := l.RemoteURL(ctx)
	if err != nil {
		return lock.Check{ID: doltRemoteCheckID, Status: lock.CheckSkip, Detail: "not run: an earlier check failed"}
	}
	b := ledgerBeside(ctx, bd, l.RemoteName(), url)
	switch {
	case !b.read:
		return lock.Check{ID: doltRemoteCheckID, Status: lock.CheckSkip, Detail: "not run: `bd dolt remote list --json` failed or did not parse, so the Dolt remote was not compared"}
	case b.matched:
		return lock.Check{ID: doltRemoteCheckID, Status: lock.CheckOK, Detail: "a Dolt remote is on the same repository as " + l.RemoteName()}
	}
	return lock.Check{ID: doltRemoteCheckID, Status: lock.CheckFail, Code: lock.CodeRemoteMismatch, Detail: lock.Scrub(b.cause), Next: b.fix}
}

// show reads bead id. An id that is not a valid bead id is refused before bd
// is run: bd would read a leading '-' as a flag, and its error would carry
// the id raw.
func (e *Env) show(ctx context.Context, id string) (*ledger.Issue, error) {
	if err := lock.ValidateID(id); err != nil {
		return nil, err
	}
	raw, err := e.BD.Run(ctx, "show", id, "--json")
	if err != nil {
		return nil, err
	}
	return ledger.DecodeIssue(raw)
}

// notClaimable returns why a plain claim must refuse this bead, or "". A set
// assignee refuses even with no ref, because a raw bd assignment has no ref.
func (e *Env) notClaimable(ctx context.Context, cur *ledger.Issue) string {
	if cur.Assignee != "" {
		return fmt.Sprintf("assigned to %s; if that claim is abandoned, use claim --force after it goes stale", ShowActor(cur.Assignee))
	}
	if runs := cur.LabelsWithPrefix("run:"); len(runs) > 0 {
		// The run stale and reap report it by, the same in any label order.
		return fmt.Sprintf("carries run:%s; if that claim is abandoned, use claim --force after it goes stale", ShowRun(e.ledgerRunRead(ctx, cur)))
	}
	if cur.Status != "open" && cur.Status != "ready" {
		return "status is " + cur.Status
	}
	if l := blockingLabel(cur, e.BlockingLabels); l != "" {
		return "labelled " + l + ", which this repo's blocking_labels keep out of the pool; a person removes the label to release it"
	}
	if on := e.openBlockers(ctx, cur); len(on) > 0 {
		return "blocked until these close: " + strings.Join(on, ", ")
	}
	return ""
}

// claimBlockers are the dependency types whose open target makes bd 1.5
// refuse to claim a bead. bd ready serves a bead with only an open waits-for
// or parent-child dependency, and bd lets it be claimed.
var claimBlockers = map[string]bool{"blocks": true, "conditional-blocks": true}

// openBlockers lists what keeps bd from letting cur, as bd show gave it, be
// claimed: its own open dependencies, gates among them (bops-rbsj). Without
// this check the claim ref was taken and only the ledger write refused (bd
// 1.5), or neither (bd 1.3.4). A pinned bead blocks nothing, as in bd ready.
// A child of a blocked epic is not listed: bd ready leaves it out, but bd
// lets a person claim it.
//
// bd show counts an external: dependency without listing it, so only then is
// bd blocked asked; if it does not answer, the claim goes on, and bd's own
// refusal of the ledger write shows as ledger_pending.
func (e *Env) openBlockers(ctx context.Context, cur *ledger.Issue) []string {
	var on []string
	for _, d := range cur.Dependencies {
		if !claimBlockers[d.DependencyType] || d.Status == "" || d.Status == "closed" || d.Status == "pinned" {
			continue
		}
		what := lock.ShowID(d.ID)
		if d.IssueType == "gate" {
			what += " (gate)"
		}
		on = append(on, what)
	}
	if cur.DependencyCount <= len(cur.Dependencies) {
		return on
	}
	raw, err := e.BD.Run(ctx, "blocked", "--json")
	if err != nil {
		return on
	}
	blocked, err := ledger.DecodeIssues(raw)
	if err != nil {
		return on
	}
	for _, b := range blocked {
		if b.ID != cur.ID {
			continue
		}
		for _, id := range b.BlockedBy {
			if strings.HasPrefix(id, "external:") {
				on = append(on, strconv.Quote(id)) // not a bead id; quoted, as another clone wrote it
			}
		}
	}
	return on
}

// ledgerHolder says who the ledger shows holding cur when that is not this
// run, or a stranded run of this clone whose hold this run may finish. It is
// nil when the bead looks like this run's. With the lock off it is the only
// ownership check: a run: label decides, and the assignee only when there is
// no run: label, because bd's actor can be spelled differently from bops's.
// That assignee is this run's if it is the actor of this run or of a
// stranded run of this clone holding the bead, whose hold this run may be
// releasing (bops-0xta).
func (e *Env) ledgerHolder(cur *ledger.Issue) *Holder {
	mine, actors := e.ownRuns(cur.ID)
	runs := cur.LabelsWithPrefix("run:")
	for _, r := range runs {
		if !mine[r] {
			return &Holder{Actor: cur.Assignee, Run: r}
		}
	}
	if len(runs) == 0 && cur.Assignee != "" && !actors[cur.Assignee] {
		return &Holder{Actor: cur.Assignee}
	}
	return nil
}

// ownRuns are the runs whose claim of id this run may treat as its own (it
// and every stranded run of this clone holding id) and their actors.
func (e *Env) ownRuns(id string) (runs, actors map[string]bool) {
	runs, actors = map[string]bool{e.Run.ID: true}, map[string]bool{}
	if e.Run.Actor != "" {
		actors[e.Run.Actor] = true
	}
	if e.Store != nil {
		for _, h := range e.Store.Holds() {
			if h.ID == id && h.Stranded {
				runs[h.Run] = true
				if h.Actor != "" {
					actors[h.Actor] = true
				}
			}
		}
	}
	return runs, actors
}

// legacyLedgerHolder is ledgerHolder for the release of hold, a legacy hold
// (no ref): the ledger is its only claim. A bead still showing the hold's
// own run: label beside another run's is the hold's only when the hold's
// run's newest bops:claimed comment is newer than that run's (or that run
// has none while the hold's run has one): an older label is a leftover,
// which must not make a legitimate release come back lost and leave the
// bead in progress with no hold. A bead no longer showing
// the hold's run is another's, as ledgerHolder finds it. Comments that
// cannot be read fail the release, writing nothing and keeping the hold, so
// a transient read failure neither writes over a claim unchecked nor drops
// a legitimate release's hold; a retry decides (bops-0xta).
func (e *Env) legacyLedgerHolder(ctx context.Context, cur *ledger.Issue, hold cloneHold) (*Holder, error) {
	holder := e.ledgerHolder(cur)
	if holder == nil || holder.Run == "" || hold.run == "" || !cur.HasLabel("run:"+hold.run) {
		return holder, nil
	}
	comments, err := e.comments(ctx, cur.ID)
	if err != nil {
		return nil, fmt.Errorf("reading the comments of %s, to tell run %s's claim from a leftover label, failed; nothing was written and the hold is kept, so retry the release: %w", lock.ShowID(cur.ID), ShowRun(holder.Run), err)
	}
	runs := cur.LabelsWithPrefix("run:")
	at := claimedRuns(comments, runs)
	mine, _ := e.ownRuns(cur.ID)
	for _, r := range runs {
		// Only a label the hold's own newer claim shows to be a leftover is
		// passed over: one with no bops:claimed comment to compare (a claim
		// whose comment has not landed, or a bops that writes none), or one
		// as new as the hold's, may be a live claim.
		if !mine[r] && r != hold.run && !at[hold.run].After(at[r]) {
			return &Holder{Actor: cur.Assignee, Run: r}, nil
		}
	}
	return nil, nil
}

// pushLedger publishes local Dolt commits. Every bead shares one Dolt ref, so
// ordinary work on other beads, on this machine or another, rejects a push
// until it pulls first. Every command that publishes the ledger goes through
// here, so none gives up on the first non-fast-forward (bops-bze).
//
// Each try commits the working set before it pushes. On bd 1.3.4 a pull that
// auto-merges a same-row edit leaves the other side's unioned labels and
// comments uncommitted, and bd vc status does not show them, so a push
// straight after it publishes a merge commit without them. bd dolt commit
// exits 0 with "Nothing to commit." when the working set is clean; a commit
// that fails is that try's error, and that try pushes nothing. A retry pulls
// first only when the try before it reached its push or failed at its pull:
// after a failed commit nothing was pushed, so there is no rejection to
// resolve, and the retry goes straight back to the commit rather than ask
// for a pull over the same dirty working set. A retry after a pull that
// failed without a merge conflict commits before it pulls again, on any bd
// version. bd 1.3.4's pull commits the working set itself before it merges
// (measured under each dolt.auto-commit policy, see
// docs/research/2026-11-ledger-contention.md), so there that commit prints
// "Nothing to commit." or does the pull's commit early; but a bd whose pull
// stopped doing so could refuse every retry's pull over a dirty working set
// that only a commit clears. A failed commit there is that try's error,
// naming the pull's failure too, and the next try commits before its pull
// again. The commit after a pull that went through still runs: an
// auto-merge leaves rows uncommitted.
//
// A pull that stops on a merge conflict needing a person ends the retries at
// once, and a later pushLedger in the same command returns that error
// without calling bd: no retry can succeed until a person resolves it.
//
// Every call logs one ledger_push line to events.jsonl with its outcome
// (pushed or failed) and the number of tries it made. Since a claim no
// longer pushes, these lines from land, release and sweep are what measure
// push contention (MULTI-DEV-PLAN §1's switch condition).
//
// A push that will commit (no ledger conflict recorded) first has
// warnAutoCommit read bd's auto-commit policy, once per command, and then
// supersedeMootReleases check every release of this clone that is pending
// its push, or stopped part way, against its claim ref: one whose ref
// another run holds, or one stopped part way, is superseded by the live
// holder's claim display first, and a check that cannot be made fails the
// push.
func (e *Env) pushLedger(ctx context.Context) error {
	var carried []runstate.SupersededDisplay
	if e.ledgerConflict == nil {
		e.warnAutoCommit(ctx)
		// A release written here that is moot or stopped part way is
		// superseded before anything is published, never pushed as it is.
		if err := e.supersedeMootReleases(ctx); err != nil {
			e.pushEvent(0, err)
			return err
		}
		// The superseding displays this push carries, checked above: cleared
		// once it lands, and only those.
		// Only when the check ran: under lock.mode none, or with no lock, the
		// records were not checked, so this push does not clear them.
		if !e.LockOff && e.Lock != nil {
			carried = e.supersededSnapshot()
		}
	}
	tries := 0
	err := e.pushLedgerTries(ctx, &tries)
	e.pushEvent(tries, err)
	if err == nil {
		e.clearSuperseded(carried)
	}
	return err
}

// ledgerPushFloor is the least time a detached step that ends in a ledger
// push gets, however little of the command's own is left.
const ledgerPushFloor = 60 * time.Second

// pushClock is the clock of a detached step that ends in a ledger push: until
// the command's own deadline, or floor from now when that is later. One push to
// a slow or distant remote can take minutes (bops-kthx), so the step may use
// what the command has left, yet the command ends no later than on a fixed
// clock of floor. ctx's cancellation does not reach the step; one that came
// before it (a signal) leaves it floor alone.
func pushClock(ctx context.Context, floor time.Duration) (context.Context, context.CancelFunc) {
	until := time.Now().Add(floor)
	if dl, ok := ctx.Deadline(); ok && ctx.Err() == nil && dl.After(until) {
		until = dl
	}
	return context.WithDeadline(context.WithoutCancel(ctx), until)
}

func (e *Env) pushLedgerTries(ctx context.Context, tries *int) error {
	if e.ledgerConflict != nil {
		return e.ledgerConflict
	}
	var err error
	pull := false         // the first try publishes what the command's own pull left
	commitFirst := false  // the last try's pull failed: commit before pulling again
	var pullFailure error // that pull's error
	for try := 0; try < maxPushTries; try++ {
		*tries = try + 1
		if try > 0 {
			e.sleepFor(time.Duration(try) * 500 * time.Millisecond)
		}
		if pull {
			if commitFirst {
				if _, commitErr := withLockRetry(ctx, e, "dolt", "commit"); commitErr != nil {
					// Keep the pull's failure too: it is why this commit ran.
					err = fmt.Errorf("commit the ledger's working set before pulling it again: %w (after the pull failed: %w)", commitErr, pullFailure)
					if ctx.Err() != nil {
						break
					}
					continue
				}
			}
			if _, pullErr := e.doltPull(ctx); pullErr != nil {
				err = pullErr
				if ctx.Err() != nil || isLedgerConflict(pullErr) {
					break
				}
				commitFirst, pullFailure = true, pullErr
				continue
			}
			commitFirst = false
		}
		if _, commitErr := withLockRetry(ctx, e, "dolt", "commit"); commitErr != nil {
			err = fmt.Errorf("commit the ledger's working set before pushing it: %w", commitErr)
			pull = false // nothing was pushed, so nothing was rejected
			if ctx.Err() != nil {
				break
			}
			continue
		}
		pull = true
		if _, err = withLockRetry(ctx, e, "dolt", "push"); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return err
}

// noDoltRemoteWarning says a write was kept on this machine because the
// ledger has no Dolt remote to publish to.
const noDoltRemoteWarning = "no Dolt remote: ledger not published"

// unpublished reports a ledger with nowhere to publish: lock.mode none and bd
// lists no Dolt remote. Such a ledger is whole on this machine, so a command
// skips its pull and push and says so in warnings. bd 1.3.4 fails `dolt pull`
// with no remote ("Error 1105: no remote") and skips `dolt push` silently.
//
// It asks for the remote list rather than reading a pull's error. Under
// lock.mode ref it is always false, because there the ledger must be shared
// with the lock; and a list that fails or does not parse counts as a remote,
// so the pull and push run and fail as they always did.
func (e *Env) unpublished(ctx context.Context) bool {
	if !e.LockOff {
		return false
	}
	remotes, ok := doltRemotes(ctx, e.BD)
	return ok && len(remotes) == 0
}

// display makes the ledger show that actor's run holds the bead, writing only
// what differs, so a retry adds no duplicate comment and repeats no claim.
// With keepParked (sync's repair) a blocked or deferred status is left as
// is; a claim always shows the bead in progress. extra is appended to the
// bops:claimed comment (resumedExtra).
//
// The assignee, status and label changes are one `bd update`, so one wait
// for the store and one Dolt commit. It returns the bead as that update
// left it (cur when nothing differed, or nil when bd's output did not
// decode), for the claim's readback.
func (e *Env) display(ctx context.Context, cur *ledger.Issue, actor, run string, comment, keepParked bool, extra string) (*ledger.Issue, error) {
	id := cur.ID
	if cur.Status == "closed" {
		return cur, nil
	}
	var fields []string
	switch {
	case cur.Assignee == "" && (cur.Status == "open" || cur.Status == "ready") && !e.bdActorDiffers(actor):
		fields = []string{"--claim"}
	case cur.Assignee == "" && (cur.Status == "open" || cur.Status == "ready"):
		// bd's actor has drifted from this actor, so a bare --claim would write
		// the wrong one. Without --force, bd refuses an assignee another actor
		// took since cur was read, as --claim does.
		fields = []string{"--assignee", actor, "--status", "in_progress"}
	case keepParked && parkedStatus(cur.Status):
		// A person parked a held bead after the claim; sync repairs who holds
		// it, never its status (bops-yr2).
		if cur.Assignee != actor {
			fields = []string{"--assignee", actor}
		}
	case cur.Assignee != actor || cur.Status != "in_progress":
		fields = []string{"--assignee", actor, "--status", "in_progress", "--force"}
	}
	after := cur
	if labels := claimLabels(cur, run); len(fields) > 0 || !labels.empty() {
		var err error
		if after, err = e.update(ctx, id, append(fields, labels.args()...)...); err != nil {
			return nil, err
		}
	}
	if !comment {
		return after, nil
	}
	return after, e.addClaimComment(ctx, cur, actor, run, extra)
}

// bdActorDiffers reports that a bare `bd update --claim` would now write an
// assignee other than actor: bd resolves its own actor, and a repair of an
// earlier claim (sync) can run after the environment drifted. display then
// names actor itself.
func (e *Env) bdActorDiffers(actor string) bool {
	if e.BDActor == nil {
		return false
	}
	got := e.BDActor()
	return got != "" && got != actor
}

// resumedExtra is the claim comment's resumed=<run> for a hold a claim
// --resume kept after ledger_conflict (Entry.Resumed), as ClaimResume's own
// display writes it; "" for any other hold.
func resumedExtra(h runstate.Entry) string {
	if h.Resumed == "" {
		return ""
	}
	return " resumed=" + h.Resumed
}

// claimedAtExtra is the claimed_at=<RFC3339> a claim comment sync writes
// late, repairing the display a claim owes, carries: the claim's own time,
// which the comment's created_at (the repair's) is not, so reap times the
// claim from it (runClaimedAt). The earlier of the hold's stamp
// (Entry.ClaimTime) and the claim ref's at: the ref's is its latest write's
// (a refresh rewrites it), so no earlier than the claim and no later than
// the repair, and it bounds a stamp that came out late. A ref at later than
// now is not used. Nothing when neither is known. It goes last, after the
// fields the claim's own comment writes, so their readers see the same
// fields in the same order.
func claimedAtExtra(h runstate.Entry, ref *lock.Ref, now time.Time) string {
	at := h.ClaimTime()
	if ref != nil && !ref.At.IsZero() && !ref.At.After(now) && (at.IsZero() || ref.At.Before(at)) {
		at = ref.At
	}
	if at.IsZero() {
		return ""
	}
	return " " + claimedAtKey + at.UTC().Format(time.RFC3339)
}

// shellWords joins args for a command a person pastes. Labels come from the
// shared ledger and may hold anything, so an arg that is not plainly safe is
// single-quoted.
func shellWords(args []string) string {
	out := make([]string, len(args))
	for i, a := range args {
		if a == "" || strings.ContainsFunc(a, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_.:/=@+", r))
		}) {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		out[i] = a
	}
	return strings.Join(out, " ")
}

// labelOps are the labels one `bd update` adds and removes.
type labelOps struct{ add, remove []string }

func (l labelOps) empty() bool { return len(l.add) == 0 && len(l.remove) == 0 }

func (l labelOps) args() []string {
	var args []string
	for _, a := range l.add {
		args = append(args, "--add-label", csvField(a))
	}
	for _, r := range l.remove {
		args = append(args, "--remove-label", csvField(r))
	}
	return args
}

// csvField quotes a label for bd's --add-label and --remove-label, which
// read their value as a CSV record: a bare `"` makes bd refuse the whole
// update, a comma splits the value and outer spaces are trimmed. `bd label`
// takes a label as it is, so a stale run: label with a quote in it must not
// stop every later write to its bead.
func csvField(l string) string {
	if !strings.ContainsAny(l, "\",\r\n") && strings.TrimSpace(l) == l {
		return l
	}
	return `"` + strings.ReplaceAll(l, `"`, `""`) + `"`
}

// inverse undoes l on the bead it was computed from.
func (l labelOps) inverse() labelOps { return labelOps{add: l.remove, remove: l.add} }

// claimLabels are the label changes that make cur show run holding it: its
// run: label, no other run's, and no bops:hold or bops:landing.
func claimLabels(cur *ledger.Issue, run string) labelOps {
	var l labelOps
	if !cur.HasLabel("run:" + run) {
		l.add = append(l.add, "run:"+run)
	}
	for _, r := range cur.LabelsWithPrefix("run:") {
		if r != run {
			l.remove = append(l.remove, "run:"+r)
		}
	}
	for _, x := range []string{"bops:hold", "bops:landing"} {
		if cur.HasLabel(x) {
			l.remove = append(l.remove, x)
		}
	}
	return l
}

// update runs one `bd update id args... --json` and returns the bead as bd
// printed it after the write, or nil when that output does not decode (an
// older bd, or a fake), so a caller that needs the bead reads it again.
func (e *Env) update(ctx context.Context, id string, args ...string) (*ledger.Issue, error) {
	raw, err := e.BD.Run(ctx, append(append([]string{"update", id}, args...), "--json")...)
	if err != nil {
		return nil, err
	}
	if got, decErr := ledger.DecodeIssue(raw); decErr == nil && got != nil && got.ID == id {
		return got, nil
	}
	return nil, nil
}

// readback is the bead as a display write left it: after when update could
// decode it, otherwise a fresh show.
func (e *Env) readback(ctx context.Context, id string, after *ledger.Issue) (*ledger.Issue, error) {
	if after != nil {
		return after, nil
	}
	return e.show(ctx, id)
}

// showWithComments is show plus the bead's comments, which spares a claim
// the separate comments read its duplicate check would make. CommentsRead
// stays false when bd left comments out (comments_omitted, or fewer listed
// than comment_count), so that check reads them after all.
func (e *Env) showWithComments(ctx context.Context, id string) (*ledger.Issue, error) {
	if err := lock.ValidateID(id); err != nil { // as show: bd would read a leading '-' as a flag
		return nil, err
	}
	raw, err := e.BD.Run(ctx, "show", id, "--json", "--include-comments")
	if err != nil {
		return nil, err
	}
	cur, err := ledger.DecodeIssue(raw)
	if err != nil {
		return nil, err
	}
	var omitted []struct {
		Omitted json.RawMessage `json:"comments_omitted"`
	}
	if json.Unmarshal(ledger.Unwrap(raw), &omitted) == nil && len(omitted) == 1 && len(cur.Comments) >= cur.CommentCount {
		switch strings.TrimSpace(string(omitted[0].Omitted)) {
		case "", "null", "false", "0":
			cur.CommentsRead = true
		}
	}
	return cur, nil
}

// addClaimComment writes run's bops:claimed comment unless cur already has
// one, so a retry adds no second. When this clone holds the bead for run, the
// comment carries the hold's claim id (claim=<id>, Entry.Claim) and only one
// carrying that id counts as written: a claim after an earlier one of the
// same run writes its own, which is what a lock-off owed done display is
// matched against (claimMatches). It reads the comments only when cur was
// shown without them.
func (e *Env) addClaimComment(ctx context.Context, cur *ledger.Issue, actor, run, extra string) error {
	id := cur.ID
	var nonce string
	if e.Store != nil {
		var err error
		if nonce, err = e.Store.ClaimNonce(id, run); err != nil {
			return &lock.Error{Code: lock.CodeJournal, Err: err}
		}
	}
	var texts []string
	if cur.CommentsRead {
		for _, c := range cur.Comments {
			texts = append(texts, c.Text)
		}
	} else {
		raw, err := e.BD.Run(ctx, "comments", id, "--json")
		if err != nil {
			return err
		}
		var comments []ledger.Comment
		if err := json.Unmarshal(raw, &comments); err != nil {
			return err
		}
		for _, c := range comments {
			texts = append(texts, c.Text)
		}
	}
	prefix := "bops:claimed run=" + run + " "
	for _, t := range texts {
		if strings.HasPrefix(t, prefix) && (nonce == "" || claimID(t) == nonce) {
			return nil
		}
	}
	if nonce != "" {
		extra = " claim=" + nonce + extra
	}
	_, err := e.BD.Run(ctx, "comments", "add", id, fmt.Sprintf("bops:claimed run=%s actor=%s machine=%s%s", run, actor, e.Run.Machine, extra))
	return err
}

// claimID is the claim=<id> of a bops:claimed comment's first line; "" for
// none (a comment bops wrote before claim ids, or any other comment). The
// last such field counts: actor= comes before it and is free text.
func claimID(text string) string {
	if !strings.HasPrefix(text, evClaimed+" ") {
		return ""
	}
	first, _, _ := strings.Cut(text, "\n")
	id := ""
	for _, f := range strings.Fields(first) {
		if v, ok := strings.CutPrefix(f, "claim="); ok {
			id = v
		}
	}
	return id
}

// claimMatches reports whether the newest bops:claimed comment among texts
// (in the order bd lists them, oldest first) carries the claim id nonce:
// whether the claim the ledger shows last is the one that hold made. Never
// for a hold with no id (a bops before claim ids recorded none) or a newest
// comment with none: a claim bops cannot match is never marked done. Limits:
// bd orders comments by their creation time, which is each machine's own
// clock, so a clock far behind can list another clone's newer claim first;
// and a run state copied while it holds the bead copies the claim id too.
func claimMatches(texts []string, nonce string) bool {
	if nonce == "" {
		return false
	}
	for k := len(texts) - 1; k >= 0; k-- {
		if strings.HasPrefix(texts[k], evClaimed+" ") {
			return claimID(texts[k]) == nonce
		}
	}
	return false
}

// --------------------------------------------------------------- claim

// ClaimOut is the `claim` output.
type ClaimOut struct {
	ID        string    `json:"id"`
	Run       string    `json:"run"`
	Outcome   string    `json:"outcome"`
	ClaimedAt time.Time `json:"claimed_at,omitzero"`
	// Generation is the claimed ref's generation (SPEC §3.0); omitted when
	// unrecorded or when no ref was written (lock.mode none).
	Generation    int     `json:"generation,omitempty"`
	ReadbackOK    bool    `json:"readback_ok,omitempty"`
	LedgerPending bool    `json:"ledger_pending,omitempty"`
	RefPending    bool    `json:"ref_pending,omitempty"`
	Holder        *Holder `json:"holder,omitempty"`
	Reason        string  `json:"reason,omitempty"`
	AgeMinutes    int     `json:"age_minutes,omitempty"`
	StaleMinutes  int     `json:"stale_minutes,omitempty"`
	Retry         string  `json:"retry,omitempty"`
	// RetryAfter is, on unreachable, the seconds to wait before the retry
	// Retry advises: the lock remote's Retry-After, or a rate limit's
	// documented default; omitted when the remote named neither.
	RetryAfter  int    `json:"retry_after,omitempty"`
	SideEffects string `json:"side_effects,omitempty"`
	// NextCandidate is, on lost or refused, the bead `next` would offer now.
	NextCandidate string `json:"next_candidate,omitempty"`
	// Skipped lists, for claim --next, the candidates lost or refused first.
	Skipped []ClaimSkip `json:"skipped,omitempty"`
	// Previous is, on a claim --force that took the bead, where the last
	// attempt stopped: its holder, last note, branch and merge request.
	Previous *Previous `json:"previous,omitempty"`
	// Held is, on a claim --resume that failed with ledger_conflict (exit 1),
	// that this run holds the bead all the same: the ref it replaced could
	// not be put back. Next says what to do with the hold; status lists it
	// under resume_holds until its display is written or it is released.
	Held     bool     `json:"held,omitempty"`
	Next     string   `json:"next,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
	// ScreenDown is, with --avoid-conflicts, that the screen failed closed
	// (next's screen_down): a claim --next refused for it, or a lost or
	// refused claim whose next_candidate hint names none for it. The empty
	// answer is then a read failure to retry, not an empty queue.
	ScreenDown bool `json:"screen_down,omitempty"`
	// handoff is what a takeover read of the bead, for Claim to fill
	// Previous from once the bead lock is let go.
	handoff *handoffSrc
	// moved is a claim --force refused or lost because the claim is no
	// longer the stale one it set out to take: gone, landing, refreshed, or
	// held by another run. reap lists those as skipped, not failed.
	moved bool
}

// Negative reports a run that worked and an answer of no.
func (o *ClaimOut) Negative() bool { return o != nil && negative(o.Outcome) }

func (o *ClaimOut) fail(err error) (*ClaimOut, error) {
	o.Outcome = OutcomeError
	switch lock.CodeOf(err) {
	case lock.CodeUnreachable, lock.CodeAuth:
		o.Outcome, o.Retry, o.SideEffects = OutcomeUnreachable, retryAdvice, sideEffectsAdvice
		if o.RetryAfter = lock.RetryAfterOf(err); o.RetryAfter > 0 {
			o.Retry = waitAdvice
		}
	case lock.CodeForgeRefused:
		o.SideEffects = sideEffectsAdvice // no retry: it lasts until a person acts
	case lock.CodeContention:
		o.Retry = contentionAdvice
	}
	return o, err
}

// Claim takes a bead for this run. Creating the ref decides who owns it, and
// the ledger only catches up afterward:
//
//	bead lock --> already held? --> stuck? pull --> bd show --> create ref --> pull --> local ledger writes
//	    |             |                  |              |            |            |            |
//	ref_contention   held          ledger_conflict   refused      lost, no     refused or   claimed,
//	                               (no ref pushed)                ledger       ledger_      ledger_pending
//	                                                              write        conflict,
//	                                                                           ref deleted
//
// The first pull runs only when this clone has a ledger conflict recorded
// (pullIfStuck): it stops the claim before its ref push while the ledger is
// still stuck, and clears a record a person's raw-bd resolution left behind.
// Under lock.mode ref nothing is pushed: the display rides on this
// machine's next ledger push (publishClaim). A failed pull is a warning,
// an event and a record status and doctor report (claimPull); a pull that
// stops on ledger_conflict gives the ref back and fails with that code
// (giveBackStuck).
//
// Every path, --force included, starts by taking the bead's lock (bops-yph).
// A lost or refused claim names the bead `next` would offer instead. With
// AvoidConflicts, a claim that succeeds warns on each live claim whose
// touches: paths overlap the bead's (claimOverlaps); it is never refused.
func Claim(ctx context.Context, env *Env, id string, force bool) (*ClaimOut, error) {
	out, err := claimOne(ctx, env, id, force)
	if err == nil && out != nil && out.Negative() {
		out.NextCandidate, out.ScreenDown = env.nextCandidate(ctx, map[string]bool{id: true}, &out.Warnings)
	}
	if out != nil && out.handoff != nil {
		// After the bead lock is let go, and bounded by handoffClock within
		// the command's own deadline: the reads are advisory and must not
		// hold the bead or the claim's answer long.
		hctx, cancel := context.WithTimeout(ctx, handoffClock)
		env.fillPrevious(hctx, out.handoff.cur, out.handoff.prev, &out.Warnings)
		cancel()
		out.Previous, out.handoff = out.handoff.prev, nil
	}
	// held: a rerun after a lost answer, which checks again.
	if err == nil && out != nil && (out.Outcome == OutcomeClaimed || out.Outcome == OutcomeHeld) && env.AvoidConflicts {
		out.Warnings = append(out.Warnings, env.claimOverlaps(ctx, id)...)
	}
	return out, err
}

// claimIdentity refuses a claim, takeover or resume by a run whose id or
// actor starts with '-': bops writes both into the claim ref, the ledger's
// assignee, run: label and bops:claimed comment, and one pasted from there
// into a command line would read as an option. bops never makes such a run
// id (NewID's first character is 0-7, a BOPS_RUN name starts with a letter
// or digit), so only a hand-edited state file names one; the actor is
// BEADS_ACTOR, else the run's stored one: the BEADS_ACTOR an earlier command
// of the run ran under (runstate saves the override), or git user.name or
// the OS user when it began. A hold such a run already has is still
// released, landed and reaped as any other: only taking a bead is refused.
// That includes claim --resume of a landing bead whose ref names such an
// actor (bops-w8jq, option b): it stays refused, and the refusal names the
// manual route, which PROCESS §12 also gives. Only ClaimResume asks for that
// hint, by passing the validated bead id to claimIdentityFor.
func (e *Env) claimIdentity() error { return e.claimIdentityFor("") }

func (e *Env) claimIdentityFor(resumeID string) error {
	var run, actor []string // the ledger's, then the claim ref's
	if e.Run != nil {
		run, actor = append(run, e.Run.ID), append(actor, e.Run.Actor)
	}
	if e.Lock != nil {
		run, actor = append(run, e.Lock.Run), append(actor, e.Lock.Actor)
	}
	dash := func(s string) bool { return strings.HasPrefix(strings.TrimLeftFunc(s, unicode.IsSpace), "-") } // " -x" too: a reader that trims it gets -x
	for _, r := range run {
		if dash(r) {
			return &lock.Error{Code: lock.CodeBadConfig, Err: fmt.Errorf("this run's id %s starts with '-', which a command line reads as an option, so it takes no bead: bops never writes such an id; release or land what the run holds, then remove the run from the clone's run state file", ShowRun(r))}
		}
	}
	for _, a := range actor {
		if dash(a) {
			msg := fmt.Sprintf("the actor %s (BEADS_ACTOR, else the one stored for the run: the BEADS_ACTOR an earlier command of the run ran under, or git user.name or the OS user when it began) starts with '-', which a command line reads as an option, so this run takes no bead: set BEADS_ACTOR to a name that does not", ShowActor(a))
			if resumeID != "" {
				msg += fmt.Sprintf("; a landing bead whose claim ref names such an actor cannot be taken back with claim --resume under that actor or another, so to rework %[1]s run `bd label remove %[1]s bops:landing` and `bd update %[1]s --status open` by hand, then run `bops gc --dry-run=false --only %[1]s` to delete the leftover landing ref (gc keeps it unless the bead's comments show that run's release --reason done; then see PROCESS.md section 12, an orphan ref), then claim it", resumeID)
			}
			return &lock.Error{Code: lock.CodeBadConfig, Err: errors.New(msg)}
		}
	}
	// bd writes its own actor as the assignee of the claim's display write, so
	// a run whose actor is not the one bd would resolve now would leave the
	// ledger naming one actor and the claim ref and comment another.
	if e.BDActor != nil && e.Run != nil {
		if got := e.BDActor(); got != "" && got != e.Run.Actor {
			return &lock.Error{Code: lock.CodeBadConfig, Err: fmt.Errorf("this run's actor is %s, but bd would now write %s as the assignee (--actor, BEADS_ACTOR, git user.name, then $USER), so the ledger and the claim ref would name different actors and this run takes no bead: set BEADS_ACTOR to %s, or restore git user.name or $USER to it, and run the command again", ShowActor(e.Run.Actor), ShowActor(got), ShowActor(e.Run.Actor))}
		}
	}
	return nil
}

func claimOne(ctx context.Context, env *Env, id string, force bool) (*ClaimOut, error) {
	if err := lock.ValidateID(id); err != nil {
		return nil, err
	}
	out := &ClaimOut{ID: id, Run: env.Run.ID, Warnings: []string{}}
	if err := env.claimIdentity(); err != nil { // before the bead lock, so it neither waits nor logs one
		return out.fail(err)
	}
	name := "claim"
	if force {
		name = "claim --force"
	}
	unlock, err := env.holdBead(ctx, name, id, &out.Warnings)
	if err != nil {
		return out.fail(err)
	}
	defer unlock()
	return claimLocked(ctx, env, id, force, nil, out)
}

// claimLocked is claimOne once the bead's lock is held. A claim that finished
// a stranded done release on a parked bead it meant to reclaim, and then did
// not take the bead, still owes that bead the needs-human label and the
// warning (takeBackReclaim, bops-9xxq).
func claimLocked(ctx context.Context, env *Env, id string, force bool, from *string, out *ClaimOut) (*ClaimOut, error) {
	env.reclaimOwed = nil
	res, err := claimLockedBody(ctx, env, id, force, from, out)
	taken := err == nil && res != nil && (res.Outcome == OutcomeClaimed || res.Outcome == OutcomeHeld || res.Outcome == OutcomeLost) // lost: another run took the bead for rework
	into := res
	if into == nil {
		into = out
	}
	env.takeBackReclaim(ctx, taken, &into.Warnings)
	return res, err
}

func claimLockedBody(ctx context.Context, env *Env, id string, force bool, from *string, out *ClaimOut) (*ClaimOut, error) {
	if err := env.claimIdentity(); err != nil {
		return out.fail(err)
	}
	name := "claim"
	if force {
		name = "claim --force"
	}
	if env.LockOff && env.Lock != nil {
		if h, ok := env.givenHold(id); ok {
			if _, err := env.finishGivenOff(ctx, name, h, "", "", &out.Warnings); err != nil {
				return out.fail(err)
			}
		}
	}
	if _, err := env.finishRelease(ctx, "claim", id, &out.Warnings); err != nil {
		return out.fail(err)
	}
	if force {
		forced, err := claimForce(ctx, env, id, from)
		if forced == nil {
			return out.fail(err)
		}
		forced.Warnings = append(out.Warnings, forced.Warnings...)
		return forced, err
	}
	if env.LockOff {
		return claimLedger(ctx, env, id, out)
	}
	if err := env.checkRemote(ctx); err != nil {
		return out.fail(err)
	}
	if done, err := env.alreadyHeld(ctx, id, out); done || err != nil {
		return out, err
	}
	if err := env.pullIfStuck(ctx, "claim", id); err != nil {
		return out.fail(err)
	}
	cur, err := env.show(ctx, id)
	if err != nil {
		return nil, err
	}
	if why := env.notClaimable(ctx, cur); why != "" {
		// Only a bead the ledger shows claimed and in progress may have its
		// own ref adopted: a closed or label-blocked one is not work to resume.
		claimed := cur.Status == "in_progress" && (cur.Assignee != "" || len(cur.LabelsWithPrefix("run:")) > 0)
		return env.refuseOrLose(ctx, id, why, claimed, out), nil
	}
	res, err := env.Lock.Acquire(ctx, id)
	if err != nil {
		env.event("claim", id, "ref_create", OutcomeUnreachable, "", err)
		return out.fail(err)
	}
	out.Warnings = append(out.Warnings, res.Warnings...)
	if res.Outcome == lock.Lost {
		if res.Holder != nil && res.Holder.Run == env.Run.ID {
			// Two commands in one worktree raced, or the run dropped its hold
			// (release --drop-hold) and left the ref.
			out.Outcome = OutcomeHeld
			if err := env.adoptOwnRef(id, res.Holder, &out.Warnings); err != nil {
				return out.fail(err)
			}
			env.event("claim", id, "ref_create", OutcomeHeld, res.Holder.SHA, nil)
			return out, nil
		}
		out.Outcome, out.Holder = OutcomeLost, env.holder(res.Holder)
		env.event("claim", id, "ref_create", OutcomeLost, "", nil)
		return out, nil
	}
	env.event("claim", id, "ref_create", OutcomeClaimed, res.SHA, nil)

	if pullErr := env.claimPull(ctx, "claim", id, true); isLedgerConflict(pullErr) {
		return env.giveBackStuck(ctx, id, res.SHA, pullErr, out)
	} else if pullErr != nil {
		out.Warnings = append(out.Warnings, "ledger not pulled: "+lock.Scrub(pullErr.Error()))
	} else if fresh, showErr := env.showWithComments(ctx, id); showErr != nil {
		out.Warnings = append(out.Warnings, "ledger not re-read after the pull: "+lock.Scrub(showErr.Error()))
	} else {
		if why := env.notClaimable(ctx, fresh); why != "" {
			return env.giveBack(ctx, id, res.SHA, why, out)
		}
		cur = fresh
	}

	out.Outcome, out.ClaimedAt, out.Generation = OutcomeClaimed, env.now(), res.Gen
	if err := env.publishClaim(ctx, cur, "", out); err != nil {
		out.LedgerPending = true
		out.Warnings = append(out.Warnings, "ledger display pending: "+lock.Scrub(err.Error()))
		env.setLedgerPending(id, true)
		env.event("claim", id, "ledger", "pending", res.SHA, err)
		return out, nil
	}
	env.event("claim", id, "ledger", "written", res.SHA, nil)
	return out, nil
}

// claimLedger is a plain claim with the lock off (lock.mode none). bd's own
// compare-and-set on `update --claim` decides. That holds on one replica, so
// it separates the worktrees of one machine and nothing more:
//
//	already held? --> pull (best effort) --> bd show --> bd update --claim --> journal --> labels, comment, push
//	    |                   |                   |               |
//	    held          ledger_conflict        refused          lost (someone else's assignee)
//
// A pull that stops on ledger_conflict fails the claim with that code before
// anything is written; any other failed pull is a warning.
// With no Dolt remote there is nothing to pull or push: both are skipped
// with the warning every other command gives (SPEC §3.0).
func claimLedger(ctx context.Context, env *Env, id string, out *ClaimOut) (*ClaimOut, error) {
	out.Warnings = append(out.Warnings, lock.OffWarning)
	if done, err := env.alreadyHeld(ctx, id, out); done || err != nil {
		return out, err
	}
	publish, pullErr := env.pullUnlessUnpublished(ctx, "claim", out)
	if pullErr != nil {
		// A stuck ledger takes no claim: bd update --claim would write to a
		// bead perhaps deleted elsewhere, and the push after it would fail.
		env.event("claim", id, "pull_check", OutcomeError, "", pullErr)
		return out.fail(pullErr)
	}
	cur, err := env.showWithComments(ctx, id)
	if err != nil {
		return nil, err
	}
	if why := env.notClaimable(ctx, cur); why != "" {
		out.Outcome, out.Reason = OutcomeRefused, why
		env.event("claim", id, "precondition", OutcomeRefused, "", nil)
		return out, nil
	}
	// The labels ride on the compare-and-set: bd writes them only if the
	// claim wins.
	labels := claimLabels(cur, env.Run.ID)
	after, err := env.update(ctx, id, append([]string{"--claim"}, labels.args()...)...)
	if err != nil {
		if fresh, showErr := env.show(ctx, id); showErr == nil && fresh.Assignee != "" {
			out.Outcome, out.Holder = OutcomeLost, &Holder{Actor: fresh.Assignee}
			if h := env.ledgerHolder(fresh); h != nil {
				out.Holder = h
			}
			env.event("claim", id, "ledger_claim", OutcomeLost, "", nil)
			return out, nil
		}
		env.event("claim", id, "ledger_claim", OutcomeError, "", err)
		return out.fail(err)
	}
	return env.takeLedger(ctx, cur, after, labels, "", publish, out)
}

// pullUnlessUnpublished is a lock-off claim's best-effort pull. It reports
// whether the ledger has a Dolt remote to publish to; when it has none, the
// pull is skipped and the claim says the ledger was not published. A pull
// that stops on ledger_conflict is returned for the caller to decide; any
// other failure is a warning.
func (e *Env) pullUnlessUnpublished(ctx context.Context, cmd string, out *ClaimOut) (bool, error) {
	if e.unpublished(ctx) {
		out.Warnings = append(out.Warnings, noDoltRemoteWarning)
		return false, nil
	}
	err := e.claimPull(ctx, cmd, out.ID, true)
	if isLedgerConflict(err) {
		return true, err
	} else if err != nil {
		out.Warnings = append(out.Warnings, "ledger not pulled: "+lock.Scrub(err.Error()))
	}
	return true, nil
}

// takeLedger journals a hold the ledger has just given this run, then writes
// the rest of the display. cur is the bead before the deciding write, after
// that write's output (nil when it did not decode) and labels the label
// changes that rode on it. With the lock off nothing repairs the display
// later, so a failure after the claim is a warning, not ledger_pending.
// publish false (no Dolt remote) skips the push.
func (e *Env) takeLedger(ctx context.Context, cur, after *ledger.Issue, labels labelOps, extra string, publish bool, out *ClaimOut) (*ClaimOut, error) {
	id := cur.ID
	if err := e.Lock.Journal.Confirm(id, ""); err != nil { // no sha: a hold with no ref
		undo := append([]string{"update", id, "--assignee", "", "--status", "open"}, labels.inverse().args()...)
		if _, undoErr := e.BD.Run(ctx, undo...); undoErr != nil {
			out.Warnings = append(out.Warnings, "the ledger still shows this claim; clear it with `bd "+shellWords(undo)+"`: "+lock.Scrub(undoErr.Error()))
		}
		return out.fail(&lock.Error{Code: lock.CodeHoldNotRecorded, Err: err})
	}
	out.Outcome, out.ClaimedAt = OutcomeClaimed, e.now()
	e.event("claim", id, "ledger_claim", OutcomeClaimed, "", nil)
	got, err := e.readback(ctx, id, after)
	if err == nil && (got.Assignee != e.Run.Actor || got.Status != "in_progress" || !claimLabels(got, e.Run.ID).empty()) {
		// The deciding write should have left the whole display; repair
		// what it did not.
		var repaired *ledger.Issue
		if repaired, err = e.display(ctx, got, e.Run.Actor, e.Run.ID, false, false, ""); err == nil {
			got, err = e.readback(ctx, id, repaired)
		}
	}
	if err == nil {
		err = e.addClaimComment(ctx, cur, e.Run.Actor, e.Run.ID, extra)
	}
	if err == nil {
		out.ReadbackOK = got.Assignee != "" && got.HasLabel("run:"+e.Run.ID)
	}
	if err != nil {
		out.Warnings = append(out.Warnings, "ledger display incomplete: "+lock.Scrub(err.Error()))
	}
	if !publish {
		return out, nil
	}
	if err := e.pushLedger(ctx); err != nil {
		out.Warnings = append(out.Warnings, "ledger not pushed: "+lock.Scrub(err.Error()))
	}
	return out, nil
}

// refuseOrLose explains a bead the ledger says is taken. Worktrees of one clone
// share a ledger, so a racing command can see the winner's assignee before the
// ref would have told it. If a live claim exists, the ref gives the real answer.
func (e *Env) refuseOrLose(ctx context.Context, id, why string, adopt bool, out *ClaimOut) *ClaimOut {
	if ref, err := e.Lock.Read(ctx, id); err == nil && ref != nil && ref.State == lock.StateHeld {
		if ref.Run == e.Run.ID {
			out.Outcome = OutcomeHeld
			if adopt {
				if err := e.adoptOwnRef(id, ref, &out.Warnings); err != nil {
					_, _ = out.fail(err)
					e.event("claim", id, "precondition", out.Outcome, ref.SHA, err)
					return out
				}
			}
		} else {
			out.Outcome, out.Holder = OutcomeLost, e.holder(ref)
		}
		e.event("claim", id, "precondition", out.Outcome, ref.SHA, nil)
		return out
	}
	out.Outcome, out.Reason = OutcomeRefused, why
	e.event("claim", id, "precondition", OutcomeRefused, "", nil)
	return out
}

// alreadyHeld handles a repeat claim, including one whose first attempt never
// got its reply.
func (e *Env) alreadyHeld(ctx context.Context, id string, out *ClaimOut) (bool, error) {
	entry, ok := e.Run.Held[id]
	if !ok || entry.Given() { // a given hold is no claim (finishReleaseOrWarn, finishGivenOff)
		return false, nil
	}
	if e.LockOff { // no ref to settle against: the journal is the answer
		out.Outcome, out.LedgerPending = OutcomeHeld, entry.LedgerPending
		return true, nil
	}
	live, _, err := e.Lock.Live(ctx, id)
	if err != nil {
		_, err = out.fail(err)
		return true, err
	}
	state, err := e.Lock.Settle(id, live)
	if err != nil {
		_, err = out.fail(err)
		return true, err
	}
	switch state {
	case lock.Discarded:
		return false, nil
	case lock.Displaced:
		if entry.LedgerPending {
			// A release of this hold stopped part way may be on this
			// machine's ledger, which only the hold finds: superseded by the
			// new holder's display before the hold goes, or with the ref
			// gone finished, or the hold kept.
			ref, err := e.Lock.Read(ctx, id)
			if err == nil {
				err = e.supersedeBeforeDrop(ctx, "claim", id, e.Run.ID, entry, ref)
			}
			if err != nil {
				_, err = out.fail(err)
				return true, err
			}
		}
		if err := e.dropEntry(id, entry); err != nil {
			_, err = out.fail(err)
			return true, err
		}
		return false, nil
	case lock.Adopted:
		if entry.Phase == runstate.PhasePushing { // its ledger writes never ran
			entry.LedgerPending = true
			e.setLedgerPending(id, true)
		}
	}
	out.Outcome, out.LedgerPending = OutcomeHeld, entry.LedgerPending
	return true, nil
}

// giveBack undoes a claim on a bead the pull showed was taken or changed.
func (e *Env) giveBack(ctx context.Context, id, sha, why string, out *ClaimOut) (*ClaimOut, error) {
	out.Outcome, out.Reason = OutcomeRefused, why
	if _, err := e.Lock.Delete(ctx, id, sha); err != nil {
		out.RefPending = true
		out.Warnings = append(out.Warnings, "ref not removed yet, sync will retry: "+lock.Scrub(err.Error()))
	}
	e.event("claim", id, "pull_check", OutcomeRefused, sha, nil)
	return out, nil
}

// pullIfStuck is a plain claim's and claim --resume's pre-check of a stuck
// ledger, run before the claim ref is pushed or replaced. With no conflict
// recorded for this clone it does nothing. With one recorded it pulls
// first: a pull that stops on ledger_conflict again is returned, so the
// claim fails with that code before any ref is written for another machine
// to see (a resume displaces no landing ref or hold to put back); one that
// succeeds clears the record (doltPull), so a record left after a person
// resolved the conflict with raw bd costs one pull and never blocks a
// claim. Any other failure, or a record that cannot be read, lets the
// claim go on as it would without a record: its pull after the ref decides.
func (e *Env) pullIfStuck(ctx context.Context, cmd, id string) error {
	if e.Store == nil {
		return nil
	}
	if c, err := e.Store.LedgerConflict(); err != nil || c == nil {
		return nil
	}
	// record false: a failure here is only logged; the pull after the ref
	// records one for status and doctor if it fails too.
	err := e.claimPull(ctx, cmd, id, false)
	if !isLedgerConflict(err) {
		return nil
	}
	// Under "claim", as every pull_check event, resume's included: cmd names
	// the command only in the ledger_pull event.
	e.event("claim", id, "pull_check", OutcomeError, "", err)
	return err
}

// giveBackClock bounds giveBackStuck's ref delete, one git push.
const giveBackClock = 15 * time.Second

// giveBackStuck deletes a new claim ref whose pull stopped on
// ledger_conflict and fails with that code, as claim --force does. The
// ledger cannot be re-read, and a display written now (perhaps to the very
// bead deleted elsewhere) would add local changes for the person resolving
// it to sort out, so nothing is written to the ledger. The delete gets its
// own clock: recording the conflict can use up the command's. A delete
// left behind is finished by the next claim or release of the bead from
// this checkout, or by bops sync, which settles it even on a stuck ledger.
func (e *Env) giveBackStuck(ctx context.Context, id, sha string, pullErr error, out *ClaimOut) (*ClaimOut, error) {
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), giveBackClock)
	defer cancel()
	if _, err := e.Lock.Delete(dctx, id, sha); err != nil {
		out.RefPending = true
		e.event("claim", id, "ref_delete", "pending", sha, err)
		out.Warnings = append(out.Warnings, "claim ref not removed: it holds the bead until the next claim or release of it from this checkout, or bops sync, deletes it (a ref delete needs no ledger pull): "+lock.Scrub(err.Error()))
	}
	e.event("claim", id, "pull_check", OutcomeError, sha, pullErr)
	return out.fail(pullErr)
}

// restoreStuck puts back the ref claim --resume replaced when the pull
// after it stops on ledger_conflict, and fails with that code. The resume
// cannot simply give its ref back as giveBackStuck does: that would delete
// a landing ref sweep still needs, or another machine's hold. So the
// previous commit is pushed back as it was, leased on the one the resume
// wrote, under the bead's lock and with its own clock. Nothing is written
// to the ledger. If the push fails, this run keeps the resumed hold with its
// display owed (ledger_pending, with the claim's generation and time), and
// says so beside the failure (held, next); the hold's journal entry keeps
// the replaced ref's run, for the display's resumed= and status's
// resume_holds: once
// a person resolves the conflict, bops sync writes that display, and the run
// carries on with the rework, or lands again, or releases. If the push's
// outcome is unknown and it did land, that sync reports the hold lost.
//
// A held ref put back names a run on another machine. If that machine
// settled its hold while the resume's ref stood (a session-start, sync,
// note, renew, land, release or claim of the bead), it has dropped the
// hold, and the ref put back is held by no journal until it goes stale and
// claim --force (or reap) takes it, or its actor resumes it again from
// another machine. The resumer cannot see that journal, so it keeps the
// put-back and says so in a warning (heldPutBackWarning).
//
// If this clone's journal holds no entry of the bead (SetResumeHeld fails
// with runstate.ErrNoHold, where the ledger_pending fallback would be a
// no-op too), nothing here finishes the hold: the claim answers without
// ledger_pending and its next names claim --force (unjournaledResumeNext),
// not sync. If the entry is there but neither write lands, the claim warns
// that sync writes no claim comment for it.
func (e *Env) restoreStuck(ctx context.Context, id string, prevRef *lock.Ref, resumed *lock.Result, pullErr error, out *ClaimOut) (*ClaimOut, error) {
	prev := prevRef.SHA
	sha := resumed.SHA
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), giveBackClock)
	defer cancel()
	res, err := e.Lock.Restore(rctx, id, prev, sha)
	switch {
	case err != nil:
		unjournaled := false
		out.LedgerPending, out.ClaimedAt, out.Generation = true, e.now(), resumed.Gen
		out.Held, out.Next = true, resumeHeldNext(lock.ShowID(id))
		if e.Store != nil {
			if markErr := e.Store.SetResumeHeld(id, prevRef.Run); markErr != nil {
				switch {
				case errors.Is(markErr, runstate.ErrNoHold):
					// No entry to mark owed either: nothing on this clone
					// finishes the hold, so sync is not promised.
					unjournaled = true
					out.LedgerPending, out.Next = false, unjournaledResumeNext(lock.ShowID(id))
					out.Warnings = append(out.Warnings, "hold not journaled: this clone has no entry for the bead, so no bops command here writes its display or gives it back: "+lock.Scrub(markErr.Error()))
				default:
					// The display is owed still, only without resumed=, if
					// the fallback lands.
					if pendErr := e.Store.SetLedgerPending(id, true); pendErr != nil {
						out.LedgerPending = false
						out.Warnings = append(out.Warnings, "hold neither marked as a resume nor as owing its display: bops status will not list it under resume_holds, and bops sync repairs its display without the bops:claimed comment: "+lock.Scrub(markErr.Error())+"; "+lock.Scrub(pendErr.Error()))
					} else {
						out.Warnings = append(out.Warnings, "hold not marked as a resume: bops status will not list it under resume_holds, and the display sync writes lacks resumed=: "+lock.Scrub(markErr.Error()))
					}
				}
			}
		}
		if unjournaled {
			e.event("claim", id, "ref_restore", "unjournaled", sha, err)
			out.Warnings = append(out.Warnings, "claim ref not put back as it was: it names this run, which holds the bead in no journal, its ledger display not written: "+lock.Scrub(err.Error()))
			break
		}
		e.event("claim", id, "ref_restore", "pending", sha, err)
		out.Warnings = append(out.Warnings, "claim ref not put back as it was: this run holds the bead, its ledger display not written; once the conflict is resolved, bops sync writes it (or, if the put-back did land after all, reports the hold lost), then carry on with the rework, or land or release the bead again: "+lock.Scrub(err.Error()))
	case res.Outcome == lock.Lost:
		out.Holder = e.holder(res.Holder)
		e.event("claim", id, "ref_restore", OutcomeLost, sha, nil)
		out.Warnings = append(out.Warnings, res.Warnings...)
		if res.Holder == nil {
			out.Warnings = append(out.Warnings, "claim ref deleted while this resume pulled, so the ref it replaced could not be put back; if it was a landing ref, see the recovery section of PROCESS")
		}
	default:
		e.event("claim", id, "ref_restore", "restored", prev, nil)
		out.Warnings = append(out.Warnings, res.Warnings...)
		if prevRef.State == lock.StateHeld {
			out.Warnings = append(out.Warnings, heldPutBackWarning(prevRef.Machine))
		}
	}
	e.event("claim", id, "pull_check", OutcomeError, sha, pullErr)
	return out.fail(pullErr)
}

// unjournaledResumeNext is the next step of a claim --resume that failed
// on ledger_conflict whose put-back failed too, and whose hold this clone
// could not journal: no sync, claim --resume or release here finishes it.
// The put-back may have landed after all, so the ref may be the replaced
// one again, held by its own run.
func unjournaledResumeNext(id string) string {
	return "the claim ref of " + id + " may name this run, but this clone holds it in no journal, so no bops command here writes its display or gives it back (if the put-back landed after all, the ref is the replaced one again); once the ledger conflict is resolved and the ref is stale, a person runs bops claim --force " + id + " to take it (an agent stops here and reports)"
}

// resumeHeldNext is the next step of a claim --resume that failed on
// ledger_conflict but holds the bead (ClaimOut.Held): the exit code says
// failure, so a caller keying on it must not walk away from the hold.
func resumeHeldNext(id string) string {
	return "this run holds " + id + " though the claim failed: " + resumeHoldSteps(id)
}

// resumeHoldSteps are what to do with such a hold, for claim and status.
// claim --resume answers held while the hold stands, and resumes afresh if
// the put-back landed after all.
func resumeHoldSteps(id string) string {
	return "from the worktree that holds it, once the ledger conflict is resolved, run bops claim --resume " + id + " and bops sync to write its display and carry on, or bops release " + id + " --reason <reason> to give it back"
}

// heldPutBackWarning says a held ref put back may belong to no journal: the
// machine that held it drops its hold if a command there checked it while
// the resume's ref stood, and only a fresh resume from another machine takes
// the bead back. resumeRefusal only lets a held ref with a machine name
// through; the name is ref text anyone with push access can write, so it is
// shown as ShowMachine shows it.
func heldPutBackWarning(machine string) string {
	return fmt.Sprintf("claim ref put back to machine %s's hold: if a bops command there checked that hold while this resume's ref stood (session-start, sync, note, renew, land, release or a claim of the bead), its journal may have dropped it, leaving the bead held by no run; once the conflict is resolved, run bops claim --resume again from this machine to take it", orDash(ShowMachine(machine)))
}

// publishClaim writes the claim's display (one update, whose output is the
// readback) and its comment to the local ledger. It does not push: under
// lock.mode ref the claim ref decides, and the display rides on this
// machine's next ledger push (a land, release, sync without --no-push, or a
// reap or sweep that acts), so claims from different machines no longer reject each
// other's pushes (docs/designs/ledger-push-contention.md). An error means the
// local write did not complete.
func (e *Env) publishClaim(ctx context.Context, cur *ledger.Issue, extra string, out *ClaimOut) error {
	after, err := e.display(ctx, cur, e.Run.Actor, e.Run.ID, false, false, "")
	if err != nil {
		return err
	}
	if err := e.addClaimComment(ctx, cur, e.Run.Actor, e.Run.ID, extra); err != nil {
		return err
	}
	if got, err := e.readback(ctx, cur.ID, after); err == nil {
		out.ReadbackOK = got.Assignee != "" && got.HasLabel("run:"+e.Run.ID)
	}
	if !out.ReadbackOK {
		return errors.New("readback did not show the assignee and run label")
	}
	return nil
}

// checkHold settles any unfinished ref write and reports whether this run
// still owns the bead. A legacy hold has no ref to compare. A hold not
// owned is returned as it was read before it was settled (dropLost).
func (e *Env) checkHold(ctx context.Context, id string) (runstate.Entry, bool, error) {
	entry, ok := e.Lock.Journal.Entry(id)
	if !ok {
		return entry, false, nil
	}
	if entry.Legacy() {
		return entry, true, nil
	}
	var live string
	if hint, ok := e.claimRefRead[id]; ok && hint == entry.SHA && entry.Intended == "" && entry.Phase == runstate.PhaseHeld {
		// A steady hold whose ref still stood where this run left it when the
		// batch read it: nothing to settle, and a push since by someone else is
		// caught by the leased write. Used once.
		delete(e.claimRefRead, id)
		live = hint
	} else {
		if e.claimRefErr != nil {
			return entry, false, e.claimRefErr
		}
		var err error
		if live, _, err = e.Lock.Live(ctx, id); err != nil {
			return entry, false, err
		}
	}
	state, err := e.Lock.Settle(id, live)
	if err != nil {
		return entry, false, err
	}
	if state == lock.Displaced || state == lock.Discarded {
		return entry, false, nil
	}
	entry, ok = e.Lock.Journal.Entry(id)
	return entry, ok, nil
}

// dropLost forgets entry, a hold checkHold found gone (as it read it before
// settling it), and says who has the bead now. A release of the hold on
// this machine's ledger, pending its push or stopped part way, is
// superseded by the new holder's display first (supersedeBeforeDrop), or
// with the ref gone a part-way one finished, since only the hold finds it;
// when that cannot be done, or the ref cannot be
// read to do it, the hold is kept and the error returned, for the next
// command to try again. The journal is not read again here: a hold settling
// discarded is gone, and the hold it would find instead is another run's.
func (e *Env) dropLost(ctx context.Context, id string, entry runstate.Entry) (*Holder, error) {
	ref, err := e.Lock.Read(ctx, id)
	switch {
	case err == nil:
		if err := e.supersedeBeforeDrop(ctx, e.cmdName(), id, e.holdRun(id), entry, ref); err != nil {
			return e.holder(ref), err
		}
	case pendingRelease(entry) || entry.LedgerPending && !entry.Given():
		return nil, fmt.Errorf("%s is no longer held by this run, but its claim ref could not be read to supersede a release of it on this machine's ledger, so the hold is kept: %w", lock.ShowID(id), err)
	default:
		ref = nil // the holder is a courtesy
	}
	if err := e.dropEntry(id, entry); err != nil {
		return nil, err
	}
	return e.holder(ref), nil
}

// cmdName names the command for an event, "bops" when the Env names none.
func (e *Env) cmdName() string {
	if e.Command == "" {
		return "bops"
	}
	return e.Command
}

func (e *Env) refuseStale(out *ClaimOut, why string, age time.Duration) (*ClaimOut, error) {
	out.Outcome, out.Reason = OutcomeRefused, why
	out.AgeMinutes, out.StaleMinutes = int(age.Minutes()), int(e.staleAfter().Minutes())
	e.event("claim", out.ID, "force_check", OutcomeRefused, "", nil)
	return out, nil
}

// claimForce is the single recovery path for an expired claim or an orphan. It
// replaces the ref with a lease on the value it just read, so of two takeovers
// exactly one wins. A landing bead is refused: its work is done. from, when
// set, is the run the caller judged the claim by (reap): a claim held now by
// any other run is refused, read on the same read the lease is taken on.
func claimForce(ctx context.Context, env *Env, id string, from *string) (*ClaimOut, error) {
	if err := lock.ValidateID(id); err != nil {
		return nil, err
	}
	out := &ClaimOut{ID: id, Run: env.Run.ID, Warnings: []string{}}
	if env.LockOff {
		out.Warnings = append(out.Warnings, lock.OffWarning)
	} else if err := env.checkRemote(ctx); err != nil {
		return out.fail(err)
	}
	if done, err := env.alreadyHeld(ctx, id, out); done || err != nil {
		return out, err
	}
	var ref *lock.Ref // with the lock off there is never a ref: the ledger branch below decides
	publish := true
	if env.LockOff {
		var pullErr error
		if publish, pullErr = env.pullUnlessUnpublished(ctx, "claim --force", out); pullErr != nil {
			// A stuck ledger takes no forced write, as a plain lock-off claim
			// takes no claim: the push after it would fail.
			env.event("claim", id, "pull_check", OutcomeError, "", pullErr)
			return out.fail(pullErr)
		}
	} else if err := env.claimPull(ctx, "claim --force", id, false); err != nil {
		if isLedgerConflict(err) {
			return out.fail(err) // its own code and runbook, not unreachable
		}
		return out.fail(&lock.Error{Code: lock.CodeUnreachable, Err: err})
	}
	if !env.LockOff {
		var err error
		if ref, err = env.Lock.Read(ctx, id); err != nil {
			return out.fail(err)
		}
	}
	cur, err := env.show(ctx, id)
	if err != nil {
		return nil, err
	}
	now, window := env.now(), env.staleAfter()
	expected, previous := "", ""
	prev := &Previous{}
	if ref != nil {
		expected, previous = ref.SHA, ref.Run
		age := now.Sub(ref.At)
		prev.Actor, prev.Run, prev.AgeMinutes = ref.Actor, ref.Run, max(0, int(age.Minutes()))
		switch {
		case ref.State == lock.StateLanding:
			out.moved = true
			return env.refuseStale(out, "its work has landed and is waiting on the PR; use claim --resume as the holder, or see the recovery section of PROCESS", age)
		case ref.Anomalous(now):
			return env.refuseStale(out, fmt.Sprintf("the claim's time %s is ahead of this machine's clock; check both clocks", ref.At.Format(time.RFC3339)), 0)
		case !ref.Stale(now, window):
			out.moved = true
			return env.refuseStale(out, fmt.Sprintf("held by %s and not stale; a person can wait or ask the holder to release it", orDash(ShowActor(ref.Actor))), age)
		}
	} else {
		runs := cur.LabelsWithPrefix("run:")
		if cur.Assignee == "" && len(runs) == 0 {
			out.Outcome, out.Reason, out.moved = OutcomeRefused, "nothing to take over; use a plain claim", true
			return out, nil
		}
		if from != nil && *from != "" && cur.HasLabel("run:"+*from) {
			// The run judged still holds the claim and is the takeover's
			// (below): its comments, read only to choose the run, are not.
			previous = *from
		} else {
			previous = env.ledgerRunRead(ctx, cur) // as stale and reap report it, in any label order
		}
		age := now.Sub(cur.UpdatedAt)
		prev.Actor, prev.Run, prev.AgeMinutes = cur.Assignee, previous, max(0, int(age.Minutes()))
		if cur.UpdatedAt.IsZero() || cur.UpdatedAt.After(now) || age <= window {
			out.moved = !cur.UpdatedAt.IsZero() && !cur.UpdatedAt.After(now) // refreshed, not unreadable
			return env.refuseStale(out, fmt.Sprintf("assigned to %s with recent activity; a person can wait or ask them to release it", orDash(ShowActor(cur.Assignee))), age)
		}
	}
	// A ledger claim may carry more than one run: label (one written by an
	// older bops, whose relabel was not atomic, or a merged pull's union),
	// and bd need not list them in the same order twice, so there
	// the run judged need only be one of them.
	if from != nil && previous != *from && (ref != nil || *from == "" || !cur.HasLabel("run:"+*from)) {
		out.moved = true
		return env.refuseStale(out, fmt.Sprintf("held now by run %s, not run %s that was judged stale", orDash(ShowRun(previous)), orDash(ShowRun(*from))),
			time.Duration(prev.AgeMinutes)*time.Minute)
	}
	if from != nil {
		// The takeover is of the run judged, which the check above found
		// holds the claim, so its note and handoff name that run.
		previous, prev.Run = *from, *from
	}
	if env.LockOff {
		// The forced write is the takeover. Unlike a lease, it does not stop
		// a second takeover racing this one.
		labels := claimLabels(cur, env.Run.ID)
		after, err := env.update(ctx, id, append([]string{"--assignee", env.Run.Actor, "--status", "in_progress", "--force"}, labels.args()...)...)
		if err != nil {
			env.event("claim", id, "ledger_takeover", OutcomeError, "", err)
			return out.fail(err)
		}
		out, err := env.takeLedger(ctx, cur, after, labels, " takeover="+ShowRun(previous), publish, out)
		if err == nil && out.Outcome == OutcomeClaimed {
			out.handoff = &handoffSrc{cur, prev}
		}
		return out, err
	}
	res, err := env.Lock.Replace(ctx, id, expected, lock.StateHeld)
	if err != nil {
		env.event("claim", id, "ref_replace", OutcomeUnreachable, "", err)
		return out.fail(err)
	}
	out.Warnings = append(out.Warnings, res.Warnings...)
	if res.Outcome == lock.Lost {
		out.Outcome, out.Holder, out.moved = OutcomeLost, env.holder(res.Holder), true
		env.event("claim", id, "ref_replace", OutcomeLost, "", nil)
		return out, nil
	}
	env.event("claim", id, "ref_replace", OutcomeClaimed, res.SHA, nil)
	out.Outcome, out.ClaimedAt, out.Generation = OutcomeClaimed, now, res.Gen
	env.finishTakeover(ctx, cur, res.SHA, " takeover="+ShowRun(previous), out)
	out.handoff = &handoffSrc{cur, prev}
	return out, nil
}

// ClaimResume takes back a landing bead for PR rework (D25), or the caller's
// own held bead from another machine (bops-xwr; resumeRefusal has the rule).
// The ref's state, actor and machine decide, not the ledger's labels, and the
// lease separates two machines sharing one actor name.
// On a clone that records a ledger conflict, the resume pulls before it
// replaces the ref (pullIfStuck): a pull that stops on ledger_conflict again
// fails with that code before any ref write, so no landing ref or other
// machine's hold is displaced and put back. A pull after the ref write that
// stops on ledger_conflict, a conflict that first shows there, puts the ref
// back as it was and fails with that code, writing nothing (restoreStuck).
func ClaimResume(ctx context.Context, env *Env, id string) (*ClaimOut, error) {
	if err := lock.ValidateID(id); err != nil {
		return nil, err
	}
	out := &ClaimOut{ID: id, Run: env.Run.ID, Warnings: []string{}}
	machineFileWarning(&out.Warnings)
	if err := env.claimIdentityFor(id); err != nil {
		return out.fail(err)
	}
	unlock, err := env.holdBead(ctx, "claim --resume", id, &out.Warnings)
	if err != nil {
		return out.fail(err)
	}
	defer unlock()
	// A resume never reclaims a parked bead the way a claim does (isReclaim),
	// so it warns and marks as any other command (bops-9xxq).
	env.resuming = true
	supersede, err := env.finishReleaseOrWarn(ctx, "claim", id, &out.Warnings, true)
	env.resuming = false
	if err != nil {
		return out.fail(err)
	}
	if env.LockOff {
		// SPEC decides a resume by the ref's state and actor; with no ref
		// that rule is not defined yet, so this refuses rather than guess.
		out.Outcome, out.Reason = OutcomeRefused, "claim --resume needs the claim ref, and lock.mode is none; to rework a landing bead, run `bd label remove "+id+" bops:landing` and `bd update "+id+" --status open`, then claim it"
		out.Warnings = append(out.Warnings, lock.OffWarning)
		env.event("claim", id, "resume_check", OutcomeRefused, "", nil)
		return out, nil
	}
	if err := env.checkRemote(ctx); err != nil {
		return out.fail(err)
	}
	if done, err := env.alreadyHeld(ctx, id, out); done || err != nil {
		return out, err
	}
	ref, err := env.Lock.Read(ctx, id)
	if err != nil {
		return out.fail(err)
	}
	refuse := func(why string) (*ClaimOut, error) {
		out.Outcome, out.Reason = OutcomeRefused, why
		env.event("claim", id, "resume_check", OutcomeRefused, "", nil)
		return out, nil
	}
	if ref == nil {
		return refuse("no claim exists for this bead, so there is nothing to resume; a merged bead is closed by sweep")
	}
	if why := resumeRefusal(ref, env.Run.Actor, env.resumeMachine(ref)); why != "" {
		out.Holder = env.holder(ref)
		return refuse(why)
	}
	// Before the replace, and before a pending release is superseded: a
	// resume this stops must leave both as they were.
	if err := env.pullIfStuck(ctx, "claim --resume", id); err != nil {
		return out.fail(err)
	}
	if supersede {
		if err := env.supersedeRelease(id); err != nil {
			return out.fail(err)
		}
	}
	res, err := env.Lock.Replace(ctx, id, ref.SHA, lock.StateHeld)
	if err != nil {
		env.event("claim", id, "ref_replace", OutcomeUnreachable, "", err)
		return out.fail(err)
	}
	out.Warnings = append(out.Warnings, res.Warnings...)
	if res.Outcome == lock.Lost {
		out.Outcome, out.Holder = OutcomeLost, env.holder(res.Holder)
		env.event("claim", id, "ref_replace", OutcomeLost, "", nil)
		return out, nil
	}
	env.event("claim", id, "ref_replace", OutcomeClaimed, res.SHA, nil)
	if err := env.claimPull(ctx, "claim --resume", id, true); isLedgerConflict(err) {
		return env.restoreStuck(ctx, id, ref, res, err, out)
	} else if err != nil {
		out.Warnings = append(out.Warnings, "ledger not pulled: "+lock.Scrub(err.Error()))
	}
	out.Outcome, out.ClaimedAt, out.Generation = OutcomeClaimed, env.now(), res.Gen
	cur, err := env.show(ctx, id)
	if err != nil {
		out.LedgerPending = true
		out.Warnings = append(out.Warnings, "ledger display pending: "+lock.Scrub(err.Error()))
		env.setLedgerPending(id, true)
		return out, nil
	}
	env.finishTakeover(ctx, cur, res.SHA, " resumed="+ref.Run, out)
	return out, nil
}

// resumeMachine is the machine name claim --resume compares ref's with: the
// ref's own when this clone's state shows the ref written on this machine
// (its run is one of this clone's, or its machine one a run of this clone
// was recorded under), so a hostname change between two runs of one clone
// does not read as two machines (bops-z6k5); else this run's.
func (e *Env) resumeMachine(ref *lock.Ref) string {
	if e.Store != nil && ref.Machine != "" && e.Store.OnThisMachine(ref.Run, ref.Machine) {
		return ref.Machine
	}
	return e.Run.Machine
}

// resumeRefusal says why claim --resume may not take ref, or "" if it may.
// Only the ref's actor resumes. A landing bead resumes from any machine, for
// PR rework. A held bead resumes only from another machine than the one that
// holds it, so a person can carry their own work from laptop to desktop
// (bops-xwr): worktrees of one machine share the actor, and must not take
// beads from each other, and a dead worktree's hold is a stranded hold. A held
// ref with no machine key was written by a bops before bops-xwr and is refused
// rather than guessed at.
func resumeRefusal(ref *lock.Ref, actor, machine string) string {
	switch {
	case ref.State != lock.StateLanding && ref.State != lock.StateHeld:
		return "the claim ref's state is unreadable; read it (PROCESS §12) before acting"
	case ref.Actor != actor:
		if ref.State == lock.StateHeld {
			return fmt.Sprintf("held by %s; only that actor can resume it, from another machine", orDash(ShowActor(ref.Actor)))
		}
		return fmt.Sprintf("only %s can resume this bead", orDash(ShowActor(ref.Actor)))
	case ref.State == lock.StateLanding:
		return ""
	case ref.Machine == "":
		return "held by run " + orDash(ShowRun(ref.Run)) + " on a machine its claim ref does not name (written by an older bops); release it on that machine, or wait and use claim --force"
	case ref.Machine == machine:
		return "held by run " + orDash(ShowRun(ref.Run)) + " on this machine; resume moves a bead between machines. Work in that worktree, or release it from there (a removed worktree's hold is listed under stranded_holds by bops sync)"
	}
	return ""
}

// finishTakeover updates the display after the ref has changed hands.
func (e *Env) finishTakeover(ctx context.Context, cur *ledger.Issue, sha, extra string, out *ClaimOut) {
	if err := e.publishClaim(ctx, cur, extra, out); err != nil {
		out.LedgerPending = true
		out.Warnings = append(out.Warnings, "ledger display pending: "+lock.Scrub(err.Error()))
		e.setLedgerPending(cur.ID, true)
		e.event("claim", cur.ID, "ledger", "pending", sha, err)
		return
	}
	e.event("claim", cur.ID, "ledger", "written", sha, nil)
}

// ------------------------------------------------------------- release

// ReleaseReasons are the allowed `--reason` values.
var ReleaseReasons = []string{"done", "blocked", "scope", "abandoned", "human"}

// ReleaseOut is the `release` output.
type ReleaseOut struct {
	ID            string   `json:"id"`
	Reason        string   `json:"reason"`
	Outcome       string   `json:"outcome"`
	LedgerPending bool     `json:"ledger_pending,omitempty"`
	RefPending    bool     `json:"ref_pending,omitempty"`
	Holder        *Holder  `json:"holder,omitempty"`
	Detail        string   `json:"detail,omitempty"`
	SavedTo       string   `json:"saved_to,omitempty"` // where the text of a release that did not run went
	Warnings      []string `json:"warnings,omitempty"`
	OpID          string   `json:"op_id,omitempty"`
	Replayed      bool     `json:"replayed,omitempty"` // op_id was already recorded; nothing written
	// committed is set once the release, its text included, is written to
	// the local ledger, where the next push publishes it.
	committed bool
	// textMissing is set when a replay's record lacks the text this run
	// passed, so keepText saves it.
	textMissing bool
}

// Negative reports a run that worked and an answer of no.
func (o *ReleaseOut) Negative() bool { return o != nil && negative(o.Outcome) }

func (o *ReleaseOut) fail(err error) (*ReleaseOut, error) {
	o.Outcome = OutcomeError
	if c := lock.CodeOf(err); c == lock.CodeUnreachable || c == lock.CodeAuth {
		o.Outcome = OutcomeUnreachable
	}
	return o, err
}

// cloneHoldFor finds a hold this run may act on, with the run that has it,
// so what is then done to it (finishGivenOff, dropHold) is done to that
// hold and no other run's: its own, or one stranded by a removed worktree
// of this clone, a given one before one that is not (the release lock.mode
// ref left owing, which a release finishes first). A live sibling
// worktree's hold is not one.
func (e *Env) cloneHoldFor(id string) (cloneHold, bool) {
	if h, ok := e.Run.Held[id]; ok {
		return cloneHold{id: id, run: e.Run.ID, entry: h}, true
	}
	if e.Store == nil {
		return cloneHold{}, false
	}
	var found cloneHold
	for _, h := range e.Store.Holds() {
		if h.ID != id || !h.Stranded {
			continue
		}
		c := cloneHold{id: h.ID, run: h.Run, worktree: h.Worktree, name: h.Name, stranded: true, entry: h.Entry}
		if h.Entry.Given() {
			return c, true
		}
		if found.id == "" {
			found = c
		}
	}
	return found, found.id != ""
}

// givenHold finds the hold of id lock.mode ref left given away in this
// clone, which claim, note and land finish first (finishReleaseOrWarn): this
// run's when it holds id, given or not; otherwise a given one of another
// run, a stranded worktree's before a live one's. A live run's hold that is
// not given is never it: that run still holds the bead.
func (e *Env) givenHold(id string) (cloneHold, bool) {
	if h, ok := e.Run.Held[id]; ok {
		return cloneHold{id: id, run: e.Run.ID, entry: h}, h.Given()
	}
	if e.Store == nil {
		return cloneHold{}, false
	}
	var live cloneHold
	for _, h := range e.Store.Holds() {
		if h.ID != id || !h.Entry.Given() {
			continue
		}
		c := cloneHold{id: h.ID, run: h.Run, worktree: h.Worktree, name: h.Name, stranded: h.Stranded, entry: h.Entry}
		if h.Stranded {
			return c, true
		}
		if live.id == "" {
			live = c
		}
	}
	return live, live.id != ""
}

// dropEntry forgets the hold of id that entry is, and no other run's hold
// of it (DropAt on the value its write in flight intends, else the one it
// confirmed): a sibling run's fresh hold of the sha that displaced it is
// kept. No entry (the zero Entry) drops nothing; a legacy hold, with no
// sha, is every run's, as Drop.
func (e *Env) dropEntry(id string, entry runstate.Entry) error {
	if entry == (runstate.Entry{}) {
		return nil
	}
	sha := entry.Intended
	if sha == "" {
		sha = entry.SHA
	}
	if sha == "" { // a legacy hold: the journal's hold of id only, not every run's
		return e.dropJournalHold(id)
	}
	return e.Lock.Journal.DropAt(id, sha)
}

// dropJournalHold forgets the hold of id the journal answers for
// (Journal.Entry: the pinned run's while a command acts on a hold it found,
// Pin), and no other run's hold of it. With no store, every run's, as Drop.
func (e *Env) dropJournalHold(id string) error {
	if e.Store != nil {
		if run := e.Store.HolderRun(id); run != "" {
			return e.Store.DropOf(run, id)
		}
		return nil
	}
	return e.Lock.Journal.Drop(id)
}

// adoptOwnRef journals the hold of this run's own claim ref (ref), which the
// journal lost: a hold dropped by release --drop-hold leaves the ref, and a
// claim that then loses the push to it must take the ref back, or no sync
// heartbeats it and it goes stale under live work (bops-3cue). It writes the
// write-ahead and its confirm, as a claim that won would have. A ref that is
// not in state held, or a run that already journals a hold of id, adopts
// nothing.
func (e *Env) adoptOwnRef(id string, ref *lock.Ref, warnings *[]string) error {
	if ref == nil || ref.State != lock.StateHeld || ref.SHA == "" || e.Lock == nil || e.Lock.Journal == nil {
		return nil
	}
	if _, held := e.Run.Held[id]; held {
		return nil
	}
	if ref.Run != e.Run.ID || ref.Machine != "" && e.Lock.Machine != "" && ref.Machine != e.Lock.Machine {
		return nil // not this run's own ref on this machine: never adopt it
	}
	// Another run of this clone may hold the bead too (a stranded worktree's):
	// the journal would act on that hold, so act on this run's.
	defer e.pin(e.Run.ID, id)()
	// Read again under the pin: a command that raced this one may have
	// journaled (or be giving back) a hold since e.Run was read, and writing
	// over it would drop what it owes.
	if _, held := e.Lock.Journal.Entry(id); held {
		return nil
	}
	if err := e.Lock.Journal.Intend(id, ref.SHA); err != nil {
		return &lock.Error{Code: lock.CodeJournal, Err: err}
	}
	if err := e.Lock.Journal.Confirm(id, ref.SHA); err != nil {
		return &lock.Error{Code: lock.CodeHoldNotRecorded, SHA: ref.SHA, Err: err}
	}
	*warnings = append(*warnings, fmt.Sprintf("%s: its claim ref on the lock remote was already this run's, so the claim adopted it and recorded the hold; the ledger display is as it was", lock.ShowID(id)))
	return nil
}

// dropHold forgets h's hold, of its own run only: another run of this clone
// holding the same bead (a live sibling beside a stranded hold) keeps its.
func (e *Env) dropHold(h cloneHold) error {
	if e.Store != nil {
		return e.Store.DropOf(h.run, h.id)
	}
	return e.Lock.Journal.Drop(h.id)
}

// pin makes every journal call on id act on run's hold of it (runstate's
// Pin) until the returned function is called: a command acting on a hold it
// found (cloneHoldFor, a sync's hold) settles and writes that hold, not
// whichever run's hold of the bead the journal would find first
// (bops-1005). The caller holds the bead's lock.
func (e *Env) pin(run, id string) func() {
	if e.Store == nil {
		return func() {}
	}
	return e.Store.Pin(run, id)
}

// dropGivenBeside forgets, once h's owed done display is written over the
// claim h made, every other run's given hold of the same bead in this
// clone: that claim was h's, so another release of it owes nothing, and
// finishing one would write a second done display over h's. A hold that is
// not given (a live sibling's claim) is kept. Under lock.mode none only.
// It returns the runs whose holds it dropped.
func (e *Env) dropGivenBeside(h cloneHold) ([]string, error) {
	if e.Store == nil {
		return nil, nil
	}
	var dropped []string
	for _, o := range e.Store.Holds() {
		if o.ID == h.id && o.Run != h.run && o.Entry.Given() {
			if err := e.Store.DropOf(o.Run, o.ID); err != nil {
				return dropped, err
			}
			dropped = append(dropped, o.Run)
		}
	}
	return dropped, nil
}

// Release gives a claim back with a classified reason. Only the holder can.
// The ref is checked first, so a displaced holder writes nothing to the ledger.
func Release(ctx context.Context, env *Env, id, reason string) (*ReleaseOut, error) {
	return ReleaseWithText(ctx, env, id, reason, "")
}

// ReleaseWithText is Release with optional free text. A non-empty text goes
// into the release's one bops:released comment, below the event line, through
// a private file; it is written only when the release is, so a lost or refused
// release writes none of it.
func ReleaseWithText(ctx context.Context, env *Env, id, reason, text string) (*ReleaseOut, error) {
	return ReleaseOp(ctx, env, id, reason, text, "")
}

// ReleaseOp is ReleaseWithText with an operation id (see opid.go); "" derives
// one from the run, reason and text. When this run no longer holds the bead
// and its bops:released comment carries the op id, that release landed: it
// writes nothing and answers released with replayed set. While the hold
// remains, the release runs in full, since a release that stopped part way
// must finish (sync would otherwise keep a claim given back on the ledger).
func ReleaseOp(ctx context.Context, env *Env, id, reason, text, op string) (*ReleaseOut, error) {
	out, err := releaseWithText(ctx, env, id, reason, text, op)
	out.keepText(text)
	return out, err
}

// ReleaseDropHold is release --drop-hold: the way out of a hold whose bead
// cannot be read, which a release cannot give back (it reads the bead).
// It forgets this run's hold of id in this clone (or a stranded worktree's,
// as release finds it) and nothing else: it reads neither the bead nor its
// claim ref, deletes no ref and writes no display. It takes reason abandoned
// and no text, the rest of release needing the bead, and says in a warning
// what it left undone: the claim ref on the lock remote and the ledger
// display, which a later claim --force once the claim is stale, or reap,
// settles.
func ReleaseDropHold(ctx context.Context, env *Env, id, reason, text string) (*ReleaseOut, error) {
	if reason != "abandoned" {
		return nil, fmt.Errorf("%w: --drop-hold takes --reason abandoned only; any other release needs the bead", ErrPrecondition)
	}
	if text != "" {
		return nil, fmt.Errorf("%w: --drop-hold writes no release comment, so it takes no --file", ErrPrecondition)
	}
	out, err := newRelease(env, id, reason, text, "") // no op id: nothing here is replayed
	if err != nil {
		return nil, err
	}
	unlock, err := env.holdBead(ctx, "release", id, &out.Warnings)
	if err != nil {
		return out.fail(err)
	}
	defer unlock()
	hold, ok := env.cloneHoldFor(id)
	if !ok {
		out.Outcome, out.Detail = OutcomeRefused, "this run does not hold "+id+"; nothing to drop"
		return out, nil
	}
	if hold.stranded {
		// Several stranded runs of this clone hold the bead: which owns the
		// live ref is not known here, and dropping the wrong one leaves the
		// right one to heartbeat a claim nobody works, so none is dropped.
		var runs []string
		for _, h := range env.Store.Holds() {
			if h.ID == id && h.Stranded {
				at := "worktree " + orDash(h.Worktree)
				if h.Name != "" {
					at += ", BOPS_RUN=" + h.Name
				}
				runs = append(runs, fmt.Sprintf("%s (%s)", ShowRun(h.Run), at))
			}
		}
		if len(runs) > 1 {
			out.Outcome, out.Detail = OutcomeRefused, "more than one stranded run of this clone holds "+id+": "+strings.Join(runs, ", ")+"; --drop-hold will not choose which to drop, so recreate the worktree of the one to drop at its listed path (git worktree add) and run it from there, which drops that run's own hold and no other"
			return out, nil
		}
	}
	if hold.entry.Given() {
		// A release that owes its ref delete or done display: dropping the
		// hold would lose what it owes, and bops sync finishes it.
		out.Outcome, out.Detail = OutcomeRefused, "this run's release of "+id+" is already given and owes its ledger display or ref delete; bops sync finishes it, and --drop-hold would lose what it owes"
		return out, nil
	}
	if err := env.dropHold(hold); err != nil {
		return out.fail(err)
	}
	out.Outcome = OutcomeReleased
	out.Warnings = append(out.Warnings, fmt.Sprintf("%s: this machine's hold of run %s (worktree %s) was dropped without reading the bead (--drop-hold); not done: its claim ref (%s%s), if one was pushed, is not deleted on the lock remote and its ledger display (assignee, run label, any half-written release) is not corrected, so the bead still shows as claimed until `bops claim --force %s` takes it once it is stale (a ref in state landing is refused by claim --force: reap or a lead settles it); a plain claim of this run finds its own ref, if one is left, and adopts it", lock.ShowID(id), ShowRun(hold.run), orDash(hold.worktree), lock.ClaimsRoot, lock.ShowID(id), lock.ShowID(id)))
	env.event("release", id, "drop_hold", OutcomeReleased, hold.entry.SHA, nil)
	return out, nil
}

// keepText saves text from stdin, which must outlive a release that did not
// run, or whose ledger write did not (sync settles the claim but never the
// comment).
func (o *ReleaseOut) keepText(text string) {
	if o != nil && text != "" && !o.committed && (o.Outcome != OutcomeReleased || o.LedgerPending || o.textMissing) {
		o.SavedTo = saveText("release", text, &o.Warnings)
	}
}

func releaseWithText(ctx context.Context, env *Env, id, reason, text, op string) (*ReleaseOut, error) {
	out, err := newRelease(env, id, reason, text, op)
	if err != nil {
		return nil, err
	}
	unlock, err := env.holdBead(ctx, "release", id, &out.Warnings)
	if err != nil {
		return out.fail(err)
	}
	defer unlock()
	return releaseLocked(ctx, env, out, text)
}

// newRelease checks a release's arguments and derives its op id.
func newRelease(env *Env, id, reason, text, op string) (*ReleaseOut, error) {
	if !contains(ReleaseReasons, reason) {
		return nil, fmt.Errorf("release: reason must be one of %s", strings.Join(ReleaseReasons, "|"))
	}
	if text != "" && strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("%w: release text is empty", ErrPrecondition)
	}
	if err := lock.ValidateID(id); err != nil {
		return nil, err
	}
	op, err := opID(op, "release", id, env.Run.ID, reason, text)
	if err != nil {
		return nil, err
	}
	return &ReleaseOut{ID: id, Reason: reason, Warnings: []string{}, OpID: op}, nil
}

// releaseLocked is a release once the bead's lock is held. A release of a
// reason other than done, with a ledger remote and a claim ref, keeps that
// ref, marked release pending in the journal, until its ledger push lands
// (finishRelease: sync, or the next command on the bead), so no other
// machine meets a remote ledger showing the claim with no ref; a local
// ledger write that fails keeps the claim, ledger pending, and is an error.
// A done release keeps its ref as a landing (releaseDone). Otherwise (no
// ledger remote, no ref, lock.mode none) the ref, if any, is deleted and
// sync pushes the ledger later.
func releaseLocked(ctx context.Context, env *Env, out *ReleaseOut, text string) (*ReleaseOut, error) {
	id, reason, op := out.ID, out.Reason, out.OpID
	sop, stext := "", ""
	if reason == "done" {
		sop, stext = op, text
	}
	// The release settles the hold it found (a stranded given one before a
	// live sibling's, cloneHoldFor), not whichever run's hold of the bead the
	// journal would meet first.
	unpin := func() {}
	if h, ok := env.cloneHoldFor(id); ok {
		unpin = env.pin(h.run, id)
	}
	finished, lost, err := env.settleReleaseAs(ctx, "release", id, sop, stext, &out.Warnings)
	unpin()
	if err != nil {
		if env.replayPendingRelease(ctx, out, text, err) {
			return out, nil
		}
		return out.fail(err)
	}
	if h, ok := env.cloneHoldFor(id); ok && h.entry.Given() && env.LockOff && env.Lock != nil {
		out.Warnings = append(out.Warnings, lock.OffWarning)
		// A release lock.mode ref left unfinished is finished as that
		// release, as under the lock (settleReleaseAs, with this release's
		// op and text when it is the releasing run's): its owed display
		// written over the claim its hold made only (finishGivenOff), and a
		// write that fails keeps the hold. Writing this release's own
		// display regardless would skip that check, and drop the hold even
		// when the write failed. It is the hold found here that is
		// finished, not another run's of the same bead.
		acted, err := env.finishGivenOff(ctx, "release", h, sop, stext, &out.Warnings)
		if err != nil {
			return out.fail(err)
		}
		finished = finished || acted
	}
	if env.releaseSettled(ctx, out, text, finished, lost) {
		return out, nil
	}
	hold, ok := env.cloneHoldFor(id)
	entry := hold.entry
	if !ok {
		if env.replayRelease(ctx, id, op, text, out) {
			return out, nil
		}
		if env.replayFinishedDone(ctx, id, text, op, out) {
			return out, nil
		}
		out.Outcome, out.Detail = OutcomeRefused, "this run does not hold "+id+"; claim --force is how a bead changes hands"
		return out, nil
	}
	// From here every journal call on id acts on the hold found, a stranded
	// worktree's included, never a live sibling's hold of the same bead.
	defer env.pin(hold.run, id)()
	sha := entry.SHA
	publish := true
	var cur *ledger.Issue // the land check's read, which the closed check reuses
	if env.LockOff {
		out.Warnings = append(out.Warnings, lock.OffWarning)
		var err error
		if cur, err = env.show(ctx, id); err != nil {
			return out.fail(err)
		}
		if holder := env.ledgerHolder(cur); holder != nil {
			if err := env.dropHold(hold); err != nil { // that hold, not a live sibling's of the bead
				return out.fail(err)
			}
			out.Outcome, out.Holder = OutcomeLost, holder
			env.event("release", id, "ledger_check", OutcomeLost, "", nil)
			return out, nil
		}
		if done, err := env.releaseByLedgerStatus(ctx, out, text, cur, ""); done || err != nil {
			return out, err
		}
		if env.unpublished(ctx) {
			publish = false
			out.Warnings = append(out.Warnings, noDoltRemoteWarning)
		}
	} else {
		if entry.Legacy() { // no ref to verify; check the ledger alone
			var err error
			if cur, err = env.show(ctx, id); err != nil && reason == "done" {
				return out.fail(err)
			} // for another reason a failed read is not closed, and releaseDisplay warns (a legacy hold has no ref to keep)
			if cur != nil {
				// With no ref, the ledger is the claim: one another run shows
				// (a live sibling's, of the same bead) is not this hold's to
				// release. The hold is lost and dropped, as under lock.mode
				// off, and nothing is written over that claim (bops-1005).
				// A leftover label beside the hold's own is not such a
				// claim (legacyLedgerHolder, bops-0xta).
				holder, err := env.legacyLedgerHolder(ctx, cur, hold)
				if err != nil {
					return out.fail(err)
				}
				if holder != nil {
					if err := env.dropHold(hold); err != nil {
						return out.fail(err)
					}
					out.Outcome, out.Holder = OutcomeLost, holder
					env.event("release", id, "ledger_check", OutcomeLost, "", nil)
					return out, nil
				}
				if done, err := env.releaseByLedgerStatus(ctx, out, text, cur, ""); done || err != nil {
					return out, err
				}
			}
		}
		if !entry.Legacy() {
			var done bool
			var err error
			if sha, done, err = env.verifyHold(ctx, id, reason, text, hold, out); done || err != nil {
				return out, err
			}
		}
		// The bead is still given back; only its ledger stays on this machine.
		if w := env.noLedgerRemoteWarning(ctx); w != "" {
			publish = false
			out.Warnings = append(out.Warnings, w)
		}
	}
	if publish && !env.LockOff && !entry.Legacy() && reason != "done" && env.Store != nil {
		// Write-ahead: the display is two writes, the update and then the
		// comment. One that stops between them leaves the hold held and
		// ledger pending, so the next ledger push from this clone shows the
		// claim again first (supersedeMootReleases) rather than publish half
		// a release while the ref is held; SetReleasePendingOf clears it.
		// The release's event line goes with it, so one whose ref is then
		// gone, with no claim to show again, is finished instead
		// (finishPartRelease).
		if err := env.Store.SetPartReleaseOf(hold.run, id, releasedEvent(env.Run.ID, reason, op)); err != nil {
			return out.fail(&lock.Error{Code: lock.CodeJournal, Err: err})
		}
		displayErr := env.releaseDisplay(ctx, id, reason, text, op, false)
		owed := errors.Is(displayErr, errCommentOwed) && releaseCommentRollsForward
		if displayErr != nil && !owed {
			// Not released: the claim stands, and sync shows it again.
			env.setLedgerPending(id, true)
			env.event("release", id, "ledger", OutcomeError, sha, displayErr)
			return out.fail(displayErr)
		}
		if owed {
			// The update landed and the comment did not: the release stands
			// (a redisplayed claim would be a held bead still blocked or
			// needing a human), and the comment is owed, written by the next
			// push of it. Nothing is pushed here; the hold keeps the ref.
			if err := env.Store.SetReleaseCommentOwedOf(hold.run, id, releasedEvent(env.Run.ID, reason, op)); err != nil {
				env.setLedgerPending(id, true)
				return out.fail(&lock.Error{Code: lock.CodeJournal, Err: err})
			}
			out.Outcome, out.LedgerPending, out.RefPending = OutcomeReleased, true, true
			out.Warnings = append(out.Warnings, "ledger comment pending: the release's update is written but its bops:released comment is not, so the claim ref stays until bops sync from this checkout writes the comment, pushes the ledger and deletes it: "+lock.Scrub(displayErr.Error()))
			env.event("release", id, "ledger", "pending", sha, displayErr)
			return out, nil
		}
		// Write-ahead: a process killed during the push leaves the hold
		// marked, so sync finishes the release rather than show the claim
		// again and heartbeat it.
		if err := env.Store.SetReleasePendingOf(hold.run, id, true); err != nil {
			env.setLedgerPending(id, true)
			return out.fail(&lock.Error{Code: lock.CodeJournal, Err: err})
		}
		out.committed = true // the text is in the local ledger; the push carries it
		if err := env.pushLedger(ctx); err != nil {
			out.Outcome, out.LedgerPending, out.RefPending = OutcomeReleased, true, true
			out.Warnings = append(out.Warnings, releasePushPending(err))
			env.event("release", id, "ledger", "pending", sha, err)
			return out, nil
		}
	} else if reason == "done" && publish && !env.LockOff && !entry.Legacy() && env.Store != nil {
		if pending := env.releaseDone(ctx, out, sha, text); pending != nil {
			return pending, nil
		}
	} else if err := env.releaseDisplay(ctx, id, reason, text, op, publish); err != nil {
		out.LedgerPending = true
		w := "ledger display pending: "
		if errors.Is(err, errClosedCleanup) {
			w = "ledger cleanup pending: the display is published, but a close another clone pushed meanwhile may have left bops:landing on the bead, or, a sweep's of an earlier landing, left this landing unjudged (reopen it with bd update <id> --status in_progress --add-label bops:landing); check the bead: "
		}
		out.Warnings = append(out.Warnings, w+lock.Scrub(err.Error()))
		env.event("release", id, "ledger", "pending", sha, err)
	} else if env.Store != nil {
		// The release's display is written, the claim's with it: nothing is
		// owed, so the hold dropped next records no unwritten claim, which
		// would make a rerun of this release refused, not replayed (bops-k84i).
		_ = env.Store.SetLedgerPendingOf(hold.run, id, false)
	}
	out.Outcome = OutcomeReleased
	if entry.Legacy() || reason == "done" || env.LockOff {
		if env.LockOff && reason == "done" && !out.LedgerPending {
			// Its done display is written over the claim the hold made:
			// another run's given hold of the bead owes nothing.
			if _, err := env.dropGivenBeside(hold); err != nil {
				return out.fail(&lock.Error{Code: lock.CodeJournal, Err: err})
			}
		}
		// That hold, not a live sibling's of the bead.
		if err := env.dropHold(hold); err != nil {
			return out.fail(err)
		}
		env.event("release", id, "done", OutcomeReleased, sha, nil)
		return out, nil
	}
	res, err := env.Lock.Delete(ctx, id, sha)
	if err != nil {
		out.RefPending = true
		out.Warnings = append(out.Warnings, "ref not removed yet, sync will retry: "+lock.Scrub(err.Error()))
		env.event("release", id, "ref_delete", "pending", sha, err)
		return out, nil
	}
	if res.Outcome == lock.Lost {
		out.Outcome, out.Holder = OutcomeLost, env.holder(res.Holder)
	}
	env.event("release", id, "ref_delete", out.Outcome, sha, nil)
	return out, nil
}

// releasePushPending is the warning of a release whose ledger push failed
// and whose claim ref stays, release pending, until a push lands.
func releasePushPending(err error) string {
	if isLedgerConflict(err) {
		// bops sync fails the same way until a person resolves it.
		return "ledger push pending: the claim ref stays until it lands, and the ledger is stuck until a person resolves it; after that bops sync from this checkout pushes it and then deletes the ref: " + lock.Scrub(err.Error())
	}
	return "ledger push pending: the claim ref stays until it lands; bops sync from this checkout pushes it and then deletes the ref: " + lock.Scrub(err.Error())
}

// replayPendingRelease answers a repeat of a release, other than done, that
// is still pending because its ledger push fails again (err, from
// settleReleaseAs, or a ref read that cannot reach the remote) on this
// run's own hold. The pending release is this
// run's latest bops:released
// comment on this machine's ledger, written before its hold was marked: when
// that comment carries the repeat's op and reason, only its push is owed, so
// the repeat answers released, replayed, with the claim ref still pending,
// rather than fail. An earlier comment with the same op (an earlier hold's
// release, the op being derived from run, reason and text) never stands in.
// Text the recorded release lacks is saved, as replayRelease saves it. It
// reports whether it answered.
func (e *Env) replayPendingRelease(ctx context.Context, out *ReleaseOut, text string, err error) bool {
	pushOwed := errors.Is(err, errReleasePush) || lock.CodeOf(err) == lock.CodeUnreachable // offline, the ref read fails before the push
	if out.Reason == "done" || !pushOwed || errors.Is(err, errDoneUnfinished) {
		return false
	}
	if h, ok := e.Run.Held[out.ID]; !ok || !h.ReleasePending { // another run's pending hold of the bead in this clone
		return false
	}
	comments, cerr := e.comments(ctx, out.ID)
	if cerr != nil {
		out.Warnings = append(out.Warnings, "earlier releases not checked for op "+out.OpID+": "+lock.Scrub(cerr.Error()))
		return false
	}
	var last *recordedOp
	for _, c := range comments {
		if k, f := eventFields(c.Text); k == evReleased && f["run"] == e.Run.ID {
			last = &recordedOp{comment: c, fields: f}
		}
	}
	if last == nil || last.fields["op"] != out.OpID || last.fields["reason"] != out.Reason {
		return false
	}
	out.Outcome, out.Replayed, out.Detail = OutcomeReleased, true, replayNote(out.OpID)
	out.LedgerPending, out.RefPending = true, true
	if !out.markTextMissing(text, last.comment.Text) {
		out.committed = true
	}
	out.Warnings = append(out.Warnings, releasePushPending(err))
	e.event("release", out.ID, "op", "replayed", "", nil)
	return true
}

// releaseByLedgerStatus is the release's check of the bead's ledger status,
// cur, read under the bead's lock before the ref or the ledger changes. A
// release of any reason on a closed bead is given back there, with no land
// check: the bead stays closed; but a done release on one a sweep closed on
// an earlier landing than this run's goes on, and is reopened after its
// push (closedSincePush). A done release then meets the land check
// (refuseUnlanded), and one on a bead a person set blocked, deferred or
// open is given back the same way: a done display, with bops:landing, is
// written only on an in_progress bead (releasedNotInProgress). sha is the
// ref verifyHold found still this run's, or "" with no ref. It reports
// whether the release ended there.
func (e *Env) releaseByLedgerStatus(ctx context.Context, out *ReleaseOut, text string, cur *ledger.Issue, sha string) (bool, error) {
	if done, err := e.releasedNotInProgress(ctx, out, text, cur, sha, true); done || err != nil {
		return true, err
	}
	if refused, err := e.refuseUnlanded(cur, out.ID, out.Reason, sha, out); refused || err != nil {
		return true, err
	}
	if refused := e.refuseUndisplayed(out, cur, sha); refused {
		return true, nil
	}
	return e.releasedNotInProgress(ctx, out, text, cur, sha, false)
}

// refuseUndisplayed refuses a done release of a bead not in progress whose
// hold's own claim display never reached this ledger (ledger_pending, a
// claim whose display write failed): the bead reads open because the claim
// was never shown, not because a person parked it, and giving it back would
// hand a bead with an open merge request to the next claim. bops sync
// writes the display; the release is then retried. Nothing is changed.
func (e *Env) refuseUndisplayed(out *ReleaseOut, cur *ledger.Issue, sha string) bool {
	if out.Reason != "done" || cur == nil || cur.Status == "in_progress" || cur.Status == "closed" {
		return false
	}
	h, ok := e.Lock.Journal.Entry(out.ID)
	if !ok || !h.LedgerPending || h.Given() {
		return false
	}
	out.Outcome = OutcomeRefused
	out.Detail = out.ID + " reads " + cur.Status + " because this claim's ledger display is not written yet: run bops sync from this checkout, then release again"
	e.event("release", out.ID, "ledger_check", OutcomeRefused, sha, nil)
	return true
}

// dropOrDelete ends a release given back without its usual display: with
// sha, the ref still this run's, that ref is deleted, leased on sha (a
// failed delete keeps the hold marked delete pending and sets ref_pending,
// as releaseLocked does; a ref another run took meanwhile answers lost);
// with no sha the hold is dropped.
func (e *Env) dropOrDelete(ctx context.Context, out *ReleaseOut, sha string) error {
	if sha == "" {
		if err := e.dropJournalHold(out.ID); err != nil {
			_, err = out.fail(err)
			return err
		}
		return nil
	}
	res, err := e.Lock.Delete(ctx, out.ID, sha)
	switch {
	case err != nil:
		out.RefPending = true
		w := "claim ref not removed yet, bops sync from this checkout deletes it: " + lock.Scrub(err.Error())
		if !slices.Contains(out.Warnings, w) {
			out.Warnings = append(out.Warnings, w)
		}
		e.event("release", out.ID, "ref_delete", "pending", sha, err)
	case res.Outcome == lock.Lost:
		out.Outcome, out.Holder = OutcomeLost, e.holder(res.Holder)
		out.Detail = "another run took the claim ref of " + out.ID + " meanwhile"
		e.event("release", out.ID, "ref_delete", OutcomeLost, sha, nil)
	default:
		out.Detail += ", and its claim ref deleted"
		e.event("release", out.ID, "ref_delete", OutcomeReleased, sha, nil)
	}
	return nil
}

// releasedNotInProgress gives back the hold of a release of a bead this
// clone's ledger shows not in progress, before anything else is written:
// one of any reason on a closed bead (bd close by hand, with or without a
// land record), or with closedOnly false a done one on a bead a person set
// blocked, deferred or open. giveBackShown writes the release's comment,
// under its reason, as this run's release under out's op and with text, so
// a repeat replays, and clears the assignee and run labels (a half-written
// bops:landing taken off too). No status change and no label of the
// release's reason (bops:landing, bops:hold or needs-human) is written:
// bops:landing on a bead not in progress is a label sweep, reading
// in-progress beads only, would never take off, and a closed bead stays
// closed. cur is the bead as read under the bead's lock. The ref, or the
// hold with no sha, goes as dropOrDelete says: a claim ref renewed after a
// close is newer than the bead's last ledger change, and gc keeps such a
// ref for good once the bead shows work, so it is deleted rather than left
// for gc. The ledger is then pushed; a failed push sets ledger_pending with
// a warning (bops sync publishes it). It answers released, with a warning
// naming the status. A failed write fails the release and keeps the hold,
// so its repeat writes it. It reports whether the release ended there.
func (e *Env) releasedNotInProgress(ctx context.Context, out *ReleaseOut, text string, cur *ledger.Issue, sha string, closedOnly bool) (bool, error) {
	if cur == nil || cur.Status == "in_progress" {
		return false, nil
	}
	if cur.Status != "closed" && (closedOnly || out.Reason != "done") {
		return false, nil
	}
	h, ok := e.Lock.Journal.Entry(out.ID)
	if !ok {
		return false, nil
	}
	if out.Reason == "done" && cur.Status == "closed" && !e.foreignClaim(ctx, cur, out.ID, h, e.Run.ID) && e.unjudged(cur, e.Run.ID) {
		// A sweep elsewhere closed it on an earlier landing, merged in
		// under this run's landing before the release.
		switch {
		case e.LockOff || h.Legacy():
			// No ref to write first: reopened here, and released as on a
			// bead in progress; the release's push publishes the reopen.
			reopened, err := e.reopenUnjudged(ctx, out.ID, cur, e.Run.ID, &out.Warnings)
			if err != nil {
				_, err = out.fail(err)
				return true, err
			}
			if reopened || cur.Status != "closed" {
				return false, nil
			}
		case e.Store != nil && !e.unpublished(ctx) && e.noLedgerRemoteWarning(ctx) == "":
			// Not given back: the release goes on (its ref goes landing
			// first, and the hold is kept until its push lands), and the
			// check after its push (closedSincePush) reopens the bead.
			return false, nil
		} // a ledger no other clone shares: given back as before
	}
	if err := e.giveBackShown(ctx, out.ID, h, "", cur, e.Run.ID, out.Reason, out.OpID, text, true); err != nil {
		_, err = out.fail(err)
		return true, err
	}
	out.committed = true // the text is in the local ledger
	warn := func(w string) {
		if !slices.Contains(out.Warnings, w) { // releaseLocked may have said it already
			out.Warnings = append(out.Warnings, w)
		}
	}
	out.Outcome = OutcomeReleased
	if cur.Status == "closed" {
		out.Detail = out.ID + " is closed on the ledger, so the release left it closed: its claim taken off, with no bops:landing and no status change"
		warn(lock.ShowID(out.ID) + " was closed on the ledger (bd close) before this release --reason " + out.Reason + "; it stays closed")
	} else {
		out.Detail = out.ID + " is " + lock.Scrub(cur.Status) + " on the ledger, not in progress, so its claim was taken off with no bops:landing and no status change"
		warn(parkedDoneWarning(out.ID, cur.Status, "this release --reason done", e.markParkedDone(ctx, out.ID)))
	}
	if err := e.dropOrDelete(ctx, out, sha); err != nil {
		return true, err
	}
	switch w := e.noLedgerRemoteWarning(ctx); {
	case e.unpublished(ctx):
		warn(noDoltRemoteWarning)
	case w != "":
		warn(w)
	default:
		if err := e.pushLedger(ctx); err != nil {
			// The hold is gone, so no command finishes it: sync's push does.
			out.LedgerPending = true
			w := "ledger push pending: bops sync from this checkout pushes it: "
			if isLedgerConflict(err) {
				w = "ledger push pending: the ledger is stuck until a person resolves it; after that bops sync from this checkout pushes it: "
			}
			warn(w + lock.Scrub(err.Error()))
			e.event("release", out.ID, "ledger", "pending", h.SHA, err)
		}
	}
	e.event("release", out.ID, "done", cur.Status, h.SHA, nil)
	return true, nil
}

// releaseDone writes a done release's ledger display and pushes it, with the
// hold marked release pending first (display owed until the local writes
// land). A write or push that fails keeps the hold, so bops sync, or the
// next bops command on the bead from this clone, finishes it (finishDone)
// rather than leave the ledger showing a claim. It returns out when the
// release ends there, still pending; nil when the ledger is written and
// pushed, or when the hold could not be marked and the release took the
// unrecorded path (write and push, a warning if that fails); the caller then
// drops the hold.
func (e *Env) releaseDone(ctx context.Context, out *ReleaseOut, sha, text string) *ReleaseOut {
	id := out.ID
	if err := e.Store.SetReleaseOwed(id, e.Run.ID, out.OpID); err != nil {
		// Nothing would finish it: write it as before, and say so if it fails.
		if err := e.releaseDisplay(ctx, id, out.Reason, text, out.OpID, true); err != nil {
			out.LedgerPending = true
			w := "ledger display pending, and not recorded for bops sync to finish: "
			if errors.Is(err, errClosedCleanup) {
				w = "ledger cleanup pending: the display is published, but a close another clone pushed meanwhile may have left bops:landing on the bead, or, a sweep's of an earlier landing, left this landing unjudged (reopen it with bd update <id> --status in_progress --add-label bops:landing); check the bead: "
			}
			out.Warnings = append(out.Warnings, w+lock.Scrub(err.Error()))
			e.event("release", id, "ledger", "pending", sha, err)
		}
		return nil
	}
	out.Outcome = OutcomeReleased
	if err := e.releaseDisplay(ctx, id, out.Reason, text, out.OpID, false); err != nil {
		out.LedgerPending = true
		out.Warnings = append(out.Warnings, "ledger display pending: bops sync from this checkout writes and pushes it (without the release text): "+lock.Scrub(err.Error()))
		e.event("release", id, "ledger", "pending", sha, err)
		return out
	}
	out.committed = true // the text is in the local ledger; the push carries it
	if err := e.Store.SetLedgerPending(id, false); err != nil {
		// sync writes the display again: a second bops:released comment.
		out.Warnings = append(out.Warnings, "state not updated: "+lock.Scrub(err.Error()))
	}
	if err := e.pushLedger(ctx); err != nil {
		out.LedgerPending = true
		w := "ledger push pending: bops sync from this checkout pushes it: "
		if isLedgerConflict(err) {
			w = "ledger push pending: the ledger is stuck until a person resolves it; after that bops sync from this checkout pushes it: "
		}
		out.Warnings = append(out.Warnings, w+lock.Scrub(err.Error()))
		e.event("release", id, "ledger", "pending", sha, err)
		return out
	}
	if h, ok := e.Lock.Journal.Entry(id); ok {
		// The bead was read in progress before the push; a close another
		// clone pushed, merged in by its retry pull or by another process
		// on this ledger, would leave bops:landing on it, or, a sweep's of
		// an earlier landing, leave this landing unjudged.
		if err := e.closedSincePush(ctx, id, h, e.Run.ID, &out.Warnings); err != nil {
			out.LedgerPending = true
			out.Warnings = append(out.Warnings, "ledger cleanup pending: the display is published, but whether another clone closed the bead meanwhile is not settled; bops sync from this checkout checks again: it takes bops:landing off a bead closed by hand, or reopens one a sweep closed on an earlier landing: "+lock.Scrub(err.Error()))
			e.event("release", id, "ledger", "pending", sha, err)
			return out
		}
	}
	return nil
}

// replayRelease reports whether id carries the bops:released comment of op,
// and if so fills out as that release's answer. A failed read is a warning;
// the caller then answers as it would have without op ids. A record without
// the text this repeat passes (another command finished the release, or an
// --op-id was reused) is a warning, and the text is saved to a file.
func (e *Env) replayRelease(ctx context.Context, id, op, text string, out *ReleaseOut) bool {
	rec, err := e.findOp(ctx, id, evReleased, op)
	if err != nil {
		out.Warnings = append(out.Warnings, "earlier releases not checked for op "+op+": "+lock.Scrub(err.Error()))
		return false
	}
	if rec == nil {
		return false
	}
	if rec.fields["reason"] != out.Reason {
		// The same op id with another reason is not this release.
		out.Warnings = append(out.Warnings, "op "+op+" was recorded with reason "+rec.fields["reason"]+", not "+out.Reason)
		return false
	}
	out.Outcome, out.Replayed, out.Detail = OutcomeReleased, true, replayNote(op)
	out.markTextMissing(text, rec.comment.Text)
	e.event("release", id, "op", "replayed", "", nil)
	// The first run's ledger push may have failed: publish again.
	e.republish(ctx, &out.Warnings)
	return true
}

// markTextMissing marks a replay whose text the recorded release, comment,
// was written without: that text is not on the ledger, so it is saved
// (keepText). It reports whether it marked it.
func (o *ReleaseOut) markTextMissing(text, comment string) bool {
	if text == "" || strings.Contains(strings.TrimSpace(comment), "\n") {
		return false
	}
	o.textMissing = true
	o.Warnings = append(o.Warnings, "recorded earlier without this text, which is not on the ledger; it is saved to a file (saved_to)")
	return true
}

// replayFinishedDone is replayRelease for a done release with text or an op
// id of its own that sync, sweep or another command finished from a hold
// marked without the release's op (by sync, or by a bops before it recorded
// one): that wrote the display under the op of this run's done release
// without text. Its text went to saved_to when the first run stopped.
func (e *Env) replayFinishedDone(ctx context.Context, id, text, op string, out *ReleaseOut) bool {
	if out.Reason != "done" {
		return false
	}
	plain, err := opID("", "release", id, e.Run.ID, "done", "")
	if err != nil || plain == op {
		return false
	}
	saved := out.Warnings
	if !e.replayRelease(ctx, id, plain, text, out) {
		out.Warnings = saved
		return false
	}
	return true
}

// refuseUnlanded refuses a done release of a bead with no landed record. Such
// a landing has no PR for sweep to check, stale treats landing as waiting and
// next excludes it, so nothing would report it again. It runs before the ref
// or the ledger changes, and keeps the hold so the run can land and retry.
func (e *Env) refuseUnlanded(cur *ledger.Issue, id, reason, sha string, out *ReleaseOut) (bool, error) {
	if reason != "done" {
		return false, nil
	}
	landed, err := cur.Landed()
	if err != nil {
		_, err = out.fail(err)
		return true, err
	}
	if len(landed) > 0 {
		return false, nil
	}
	out.Outcome = OutcomeRefused
	out.Detail = id + " has no land record: run `bops land " + id + " --ref <pr-url> --sha <sha>` first (with no PR, `--forge none --ref <commit-sha>|note:<text>`), or give it back with --reason scope"
	e.event("release", id, "land_check", OutcomeRefused, sha, nil)
	return true, nil
}

// releaseSettled is the release's answer once settleReleaseAs has finished
// an earlier release of the bead (finished) or found its ref another run's
// (lost): lost, a replay of this release, or refused. An earlier done
// release whose owed display was dropped beside another run's claim on the
// closed bead (droppedForeign) is refused saying so, as its warning does,
// since it was never finished. It reports whether the release ends there.
func (e *Env) releaseSettled(ctx context.Context, out *ReleaseOut, text string, finished bool, lost *Holder) bool {
	id, op := out.ID, out.OpID
	if lost != nil {
		out.Outcome, out.Holder = OutcomeLost, lost
		return true
	}
	if !finished {
		return false
	}
	if e.replayRelease(ctx, id, op, text, out) || e.replayFinishedDone(ctx, id, text, op, out) {
		return true
	}
	if droppedForeign(out.Warnings, id) {
		out.Outcome, out.Detail = OutcomeRefused, "an earlier release --reason done of "+id+" had not finished, and its display was not written: the bead is closed and shows another run's claim, and this run no longer holds it"
		return true
	}
	if droppedForeignWritten(out.Warnings, id) {
		out.Outcome, out.Detail = OutcomeRefused, "an earlier release --reason done of "+id+" had not finished: its display was written on this machine's ledger and may not have been pushed, the bead is closed and shows another run's claim, and this run no longer holds it"
		return true
	}
	out.Outcome, out.Detail = OutcomeRefused, "an earlier release of "+id+" had not finished; that is done now, and this run no longer holds it"
	return true
}

// finishFoundLanding is verifyHold's handling of a live ref that is landing
// at the hold's sha once settled: a release --reason done that stopped before
// it marked the hold, whose landing write was still in flight when
// markLandingHold could not read the ref. It is finished as markLandingHold
// would have finished it (marked owed, then finishDone with the ref already
// read, which writes and pushes its display and leaves the landing ref for
// sweep, or for a bead parked meanwhile deletes it), and never given back
// under this release's reason. With no store the hold is
// dropped and sweep closes the landing. A hold markLanding leaves unmarked
// (none after a settle that kept it this run's) is refused, the ref kept.
func (e *Env) finishFoundLanding(ctx context.Context, id, reason, text string, ref *lock.Ref, out *ReleaseOut) error {
	_, marked, dropped, err := e.markLanding(ctx, "release", id, ref)
	if err != nil {
		_, err = out.fail(err)
		return err
	}
	if dropped {
		out.Outcome, out.Detail = OutcomeRefused, "the claim ref of "+id+" is an earlier release --reason done's landing; this run no longer holds it, and sweep closes the bead once its merge request merges"
		return nil
	}
	finished, lost := false, (*Holder)(nil)
	if marked {
		sop, stext := "", ""
		if reason == "done" {
			sop, stext = out.OpID, text
		}
		if h, ok := e.Lock.Journal.Entry(id); !ok {
			finished = true
		} else if finished, lost, err = e.finishDone(ctx, "release", id, h, nil, sop, stext, &out.Warnings); err != nil {
			_, err = out.fail(err)
			return err
		}
	}
	if !e.releaseSettled(ctx, out, text, finished, lost) {
		out.Outcome, out.Detail = OutcomeRefused, "the claim ref of "+id+" is landing (a release --reason done not finished): bops sync from this checkout finishes it"
	}
	return nil
}

// verifyHold confirms the ref is still this run's, and for a done release
// marks it landing before any ledger write. A done release of a bead this
// clone's ledger shows closed ends here instead, the ref deleted rather than
// made landing (releasedNotInProgress): a landing ref written after the close
// would look to gc like a reopened bead's claim, and be kept. A ref already
// landing at the hold's sha (a done release that stopped before marking it,
// unseen by markLandingHold) is finished as that release, whatever this
// one's reason, and never given back under this one (finishFoundLanding).
// It returns the ref's sha. hold is the hold the release found
// (cloneHoldFor), which the caller has pinned: the settle, and every write
// after it, are that hold's, never a live sibling's hold of the bead.
func (e *Env) verifyHold(ctx context.Context, id, reason, text string, hold cloneHold, out *ReleaseOut) (string, bool, error) {
	entry := hold.entry
	ref, err := e.Lock.Read(ctx, id)
	if err != nil {
		_, err = out.fail(err)
		return "", true, err
	}
	live := ""
	if ref != nil {
		live = ref.SHA
	}
	state, err := e.Lock.Settle(id, live)
	if err != nil {
		_, err = out.fail(err)
		return "", true, err
	}
	if state == lock.Displaced || state == lock.Discarded {
		// A release of this hold stopped part way (this one's rerun) is on
		// this machine's ledger, which only this hold finds: superseded by
		// the new holder's display before the hold goes, or with the ref
		// gone finished.
		if err := e.supersedeBeforeDrop(ctx, "release", id, hold.run, entry, ref); err != nil {
			_, err = out.fail(err)
			return "", true, err
		}
		if err := e.dropEntry(id, entry); err != nil {
			_, err = out.fail(err)
			return "", true, err
		}
		out.Outcome, out.Holder = OutcomeLost, e.holder(ref)
		e.event("release", id, "ref_check", OutcomeLost, live, nil)
		return "", true, nil
	}
	if ref != nil && ref.State == lock.StateLanding {
		// The ref went landing under this hold (a done release that stopped
		// before marking it, which markLandingHold could not read): finish
		// that release, whatever this one's reason, rather than give the
		// landed bead back and delete its landing ref.
		return "", true, e.finishFoundLanding(ctx, id, reason, text, ref, out)
	}
	// Still this run's: a release of a closed bead, or a done one with
	// nothing landed or on a bead not in progress, ends before the ref
	// becomes landing, so a displaced holder hears lost, not this.
	cur, err := e.show(ctx, id)
	if err != nil {
		if reason != "done" {
			return live, false, nil // not read closed; releaseDisplay's read fails too, and the release with it (the claim kept, ledger pending)
		}
		_, err = out.fail(err)
		return "", true, err
	}
	if done, err := e.releaseByLedgerStatus(ctx, out, text, cur, live); done || err != nil {
		return "", true, err
	}
	if reason != "done" {
		return live, false, nil
	}
	if e.Store != nil {
		// Write-ahead: a release killed once its ref is landing and before
		// it marks the hold owed is still finished as this release, with its
		// op, rather than as the hold's own run's. One that cannot record it
		// stops here, with nothing changed: going on could leave an earlier
		// attempt's op on the hold, which would then be finished as that.
		if err := e.Store.SetReleaseIntent(id, e.Run.ID, out.OpID); err != nil {
			_, err = out.fail(&lock.Error{Code: lock.CodeJournal, Err: err})
			return "", true, err
		}
	}
	res, err := e.Lock.Replace(ctx, id, live, lock.StateLanding)
	if err != nil {
		_, err = out.fail(err)
		return "", true, err
	}
	out.Warnings = append(out.Warnings, res.Warnings...)
	if res.Outcome == lock.Lost {
		// This run's hold, at live; another run's fresh hold of the sha
		// that beat the lease is kept.
		if err := e.Lock.Journal.DropAt(id, live); err != nil {
			_, err = out.fail(err)
			return "", true, err
		}
		out.Outcome, out.Holder = OutcomeLost, e.holder(res.Holder)
		return "", true, nil
	}
	return res.SHA, false, nil
}

// releaseDisplay writes what `release` shows on the ledger. A done bead stays
// in_progress until sweep closes it; every other reason returns it to a status
// bd ready understands. A non-empty text follows the event line in the same
// comment. It pushes only when publish is set.
func (e *Env) releaseDisplay(ctx context.Context, id, reason, text, op string, publish bool) error {
	return e.releaseDisplayAs(ctx, id, e.Run.ID, reason, text, op, publish)
}

// releaseDisplayAs is releaseDisplay for a release by run.
func (e *Env) releaseDisplayAs(ctx context.Context, id, run, reason, text, op string, publish bool) error {
	cur, err := e.show(ctx, id)
	if err != nil {
		return err
	}
	// One update: the assignee, status and labels change together.
	update := []string{"update", id, "--assignee", ""}
	switch {
	case cur.Status == "closed": // a release never changes a closed bead's status
	case reason == "blocked":
		update = append(update, "--status", "blocked")
	case reason == "human" || reason == "scope" || reason == "abandoned":
		update = append(update, "--status", "open")
	}
	var labels labelOps
	if label := map[string]string{"human": LabelNeedsHuman, "scope": "bops:hold", "abandoned": "bops:hold", "done": "bops:landing"}[reason]; label != "" {
		labels.add = []string{label}
	}
	switch {
	case cur.Status == "closed":
		// Closed since the caller's closed check (a close this read is the
		// first to see): no label of the reason, and bops:landing on a
		// closed bead is never taken off.
		labels.add = nil
		if cur.HasLabel("bops:landing") {
			labels.remove = append(labels.remove, "bops:landing")
		}
	case reason == "done" && cur.Status != "in_progress":
		// Moved off in_progress since the caller's check: no bops:landing,
		// which sweep (in-progress beads only) would never take off. The
		// rest is written, as releasedNotInProgress gives it back; the
		// landing ref stays, and gc deletes it once it sees this release's
		// comment on a bead with no bops:landing. needs-human goes in the
		// same update, as markParkedDone adds it on the other give-backs of a
		// parked bead (bops-p79b).
		labels.add = []string{LabelNeedsHuman}
	}
	for _, r := range cur.LabelsWithPrefix("run:") {
		labels.remove = append(labels.remove, "run:"+r)
	}
	if _, err := e.BD.Run(ctx, append(update, labels.args()...)...); err != nil {
		return err
	}
	// Always written, even when an earlier comment carries op: that may be
	// an earlier hold's release by this run, whose record must not stand in
	// for this one. A release that stopped part way may so write it twice.
	if err := e.addReleasedComment(ctx, id, releasedEvent(run, reason, op), text); err != nil {
		// The update landed: the bead is released on this ledger, and only
		// the comment is owed (errCommentOwed). The caller finishes the
		// release and leaves the comment to the next bops sync.
		return fmt.Errorf("%w: %w", errCommentOwed, err)
	}
	if !publish {
		return nil
	}
	if err := e.pushLedger(ctx); err != nil || reason != "done" {
		return err
	}
	// A done release that publishes here keeps no hold to finish it (the
	// lock is off, or the hold was never marked), so a close another clone
	// pushed, merged in under the display, is checked for now.
	var h runstate.Entry
	if e.Lock != nil && e.Lock.Journal != nil {
		h, _ = e.Lock.Journal.Entry(id)
	}
	return e.closedSincePush(ctx, id, h, run, nil)
}

// releasedEvent is the event line of run's release with reason and op.
func releasedEvent(run, reason, op string) string {
	return fmt.Sprintf("%s run=%s reason=%s op=%s", evReleased, run, reason, op)
}

// addReleasedComment writes the release event. The fixed-vocabulary line
// alone may be an argument (SPEC §1.7); with text it goes through a file.
func (e *Env) addReleasedComment(ctx context.Context, id, ev, text string) error {
	if text == "" {
		_, err := e.BD.Run(ctx, "comments", "add", id, ev)
		return err
	}
	path, cleanup, err := writeTemp(ev + "\n" + text)
	if err != nil {
		return err
	}
	defer cleanup()
	_, err = e.BD.Run(ctx, "comments", "add", id, "-f", path)
	return err
}

// ---------------------------------------------------------------- sync

// LostClaim is one of sync's lost_claims_detail.
type LostClaim struct {
	ID string `json:"id"`
	// Holder is who holds the bead now, from its claim ref, with the ref's
	// generation, as a lost note, land or release reports it; nil when the
	// ref is gone.
	Holder *Holder `json:"holder,omitempty"`
}

// lost reports id in lost_claims, and in lost_claims_detail with holder.
func (o *SyncOut) lost(id string, holder *Holder) {
	if slices.Contains(o.LostClaims, id) { // two holds of one bead, both lost: named once
		return
	}
	o.LostClaims = append(o.LostClaims, id)
	o.LostClaimsDetail = append(o.LostClaimsDetail, LostClaim{ID: id, Holder: holder})
}

// SyncOut is the `sync` output.
type SyncOut struct {
	Pulled      bool   `json:"pulled"`
	Pushed      bool   `json:"pushed"`
	Revision    string `json:"revision"`
	Unpublished int    `json:"unpublished"`
	// StrandedHolds are beads held by a worktree that no longer exists. They
	// are released from any worktree of this clone, or wait for claim --force.
	StrandedHolds IDList `json:"stranded_holds"`
	// LostClaims are beads this clone thought it held and no longer does.
	LostClaims IDList `json:"lost_claims"`
	// LostClaimsDetail has one entry per LostClaims id, in the same order,
	// with the claim ref that superseded the hold as Holder (nil when no ref
	// holds the bead). Display only; omitted when nothing was lost.
	LostClaimsDetail []LostClaim `json:"lost_claims_detail,omitempty"`
	// Deferred are holds this sync left unchecked: another bops process on
	// this machine was working on them, or they changed while it ran. The
	// next sync checks them (bops-yph).
	Deferred IDList `json:"deferred"`
	// InvalidIDs lists the holds of this clone's run state whose id is not a
	// valid bead id, up to InvalidIDsMax, seen as SeenHold: sync skipped them
	// with a warning each and left them in state.json for a lead to remove.
	// They never change the exit status.
	InvalidIDs []InvalidID `json:"invalid_ids"`
	// InvalidIDsTotal counts them all, listed or not.
	InvalidIDsTotal int `json:"invalid_ids_total"`
	// pushFailed is set once a pending release's ledger push failed in this
	// sync, so the rest are not retried against a remote that just refused.
	pushFailed bool
	// pendingReleases are another run's stranded holds that were given back
	// and wait only on their ledger push or ref delete, or whose ref is
	// landing at their sha (listStranded). Only an ownOnly sync leaves them,
	// for session-start to list: a full sync finishes them.
	pendingReleases []string
	// droppedBeside names (run, bead) holds this sync dropped as owing
	// nothing (dropGivenBeside), so they are not then deferred as changed.
	droppedBeside map[string]bool
	Warnings      []string `json:"warnings,omitempty"`
}

type cloneHold struct {
	id       string
	run      string
	worktree string // the holding worktree's root; empty for this run's own
	name     string // the holding run's BOPS_RUN name; "" for a worktree's own
	stranded bool
	entry    runstate.Entry
}

// clearOwnDisplay returns a bead to the pool when this clone's claim ref is
// gone and nobody took it: otherwise the ledger keeps showing a claim nobody
// holds, which a plain claim refuses and --force waits stale_minutes on. It
// acts only on a bead still in progress under this run's label. Another
// run's claim repairs the display itself; a landing bead with no ref is
// sweep's crash-recovery case; a closed bead is done. It logs under name,
// the command running it (sync or session-start).
func (e *Env) clearOwnDisplay(ctx context.Context, name string, h cloneHold) error {
	cur, err := e.show(ctx, h.id)
	if err != nil {
		return err
	}
	if h.run == "" || cur.Status != "in_progress" || !cur.HasLabel("run:"+h.run) || cur.HasLabel("bops:landing") {
		return nil
	}
	if _, err := e.BD.Run(ctx, "update", h.id, "--assignee", "", "--status", "open", "--remove-label", "run:"+h.run); err != nil {
		return err
	}
	e.event(name, h.id, "display_cleared", OutcomeLost, "", nil)
	return nil
}

// allHolds lists every hold in this clone, this worktree's first: one per
// (run, bead), so two runs holding one bead (a stranded worktree's beside a
// live sibling's) are both listed, and what is done to each (syncHeld,
// writeOwedDoneOff, dropHold) touches that run's hold only (bops-njg0).
func (e *Env) allHolds() []cloneHold {
	holds := []cloneHold{}
	for _, id := range e.Run.HeldIDs() {
		holds = append(holds, cloneHold{id: id, run: e.Run.ID, entry: e.Run.Held[id]})
	}
	if e.Store == nil {
		return holds
	}
	for _, h := range e.Store.Holds() {
		if h.Run == e.Run.ID {
			continue // listed above
		}
		holds = append(holds, cloneHold{id: h.ID, run: h.Run, worktree: h.Worktree, name: h.Name, stranded: h.Stranded, entry: h.Entry})
	}
	return holds
}

// addID appends id to ids unless it is there: a sync's list of beads names
// each once, though two holds of one bead are listed.
func addID[S ~[]string](ids S, id string) S {
	if slices.Contains(ids, id) {
		return ids
	}
	return append(ids, id)
}

// Sync reads the claims, pulls, settles every hold in this clone against its
// ref, repairs the ledger display of this run's holds, and pushes. Another
// run's live hold is checked but not re-displayed or heartbeat: its own run
// does that, and a heartbeat from here would hide that run dying (bops-yr2).
func Sync(ctx context.Context, env *Env, noPush bool) (*SyncOut, error) {
	return syncAs(ctx, env, syncOpts{noPush: noPush, name: "sync"})
}

// syncOpts shape one sync. name is the command its bead-lock lines carry, so
// session-start's are told apart from sync's (bops-7uu). With ownOnly it
// settles only this run's holds and writes nothing for any other's, only
// listing a stranded one: session-start runs on every session start in any
// checkout, so it must not touch work another run owns (bops-yr2). A
// pullReserve above 0 ends the pull that long before ctx's deadline, so the
// caller has time left to report (bops-9rb).
type syncOpts struct {
	noPush      bool
	name        string
	ownOnly     bool
	pullReserve time.Duration
}

func syncAs(ctx context.Context, env *Env, o syncOpts) (*SyncOut, error) {
	noPush, name, ownOnly := o.noPush, o.name, o.ownOnly
	out := &SyncOut{StrandedHolds: []string{}, LostClaims: []string{}, Deferred: []string{}}
	// Each pending hold's ref is read at most once per sync, not again by every
	// push of a settled release (refCache, bops-h20j).
	env.refCache = map[string]*lock.Ref{}
	defer func() { env.refCache = nil }()
	// The holds are read before the refs, so each hold's entry is no newer
	// than the ref it is checked against (bops-yph).
	// A hold whose id fails lock.ValidateID is skipped, warned about once and
	// listed under invalid_ids: no sync settles it, and it stays in state.json
	// for a lead to remove.
	invalid := newCappedInvalidSet()
	defer func() { out.InvalidIDs, out.InvalidIDsTotal = invalid.list(), invalid.total() }()
	all := env.allHolds()
	holds := env.skipInvalidHolds(all, &out.Warnings, invalid)
	var stranded []cloneHold // another run's, listed once the refs are read
	settled := holds         // what a failed pull warns about: the holds whose owed display this sync, or for session-start a later bops sync, writes
	if ownOnly {
		mine := holds[:0:0]
		settled = nil
		for _, h := range holds {
			switch {
			case h.run == env.Run.ID:
				mine = append(mine, h)
				settled = append(settled, h)
			case h.stranded && !env.LockOff && env.Lock != nil && unrecordedRelease(h):
				// Marked released with no record of a release of that hold:
				// bops sync keeps it as a claim, its ref left (bops-0xta),
				// unless its ref is landing (listStranded). With no claim
				// ref (lock.mode none) there is no ref to keep, and the
				// release is settled against the ledger as before.
				out.Warnings = append(out.Warnings, unrecordedReleaseWarning(h.id, h.run))
				stranded = append(stranded, h)
			case h.stranded && h.entry.Given(): // a release, not a claim: bops sync finishes it
				out.pendingReleases = addID(out.pendingReleases, h.id)
				settled = append(settled, h)
			case h.stranded:
				stranded = append(stranded, h)
			}
		}
		holds = mine
	}
	refs := map[string]lock.Ref{}
	// On every return, against whatever refs were read by then: none when
	// the lock is off or the fetch failed.
	defer listStranded(stranded, refs, out)
	if env.LockOff {
		out.Warnings = append(out.Warnings, lock.OffWarning)
	} else {
		if err := env.Lock.Fetch(ctx); err != nil {
			return out, err
		}
		seen, err := env.Lock.Seen(ctx)
		if err != nil {
			return out, err
		}
		for _, r := range seen {
			refs[r.ID] = r
		}
		if err := env.noLedgerRemote(ctx); err != nil {
			return out, err // the cause, not bd's "no remote" from the pull
		}
	}
	publish := !env.unpublished(ctx) // pulled and pushed stay false when it is not
	pullStart := env.now()
	if !publish {
		out.Warnings = append(out.Warnings, noDoltRemoteWarning)
	} else if first, err := env.pullOrFirst(ctx, o.pullReserve); err != nil {
		// A ref delete needs only git, so on a clone stuck on ledger_conflict
		// a hold given back with its delete unfinished is settled anyway: its
		// ref would otherwise hold the bead for every machine until a person
		// resolves the conflict. Any other pull failure (a slow or
		// unreachable remote) would most likely fail the delete too.
		if isLedgerConflict(err) {
			env.settleDeletes(ctx, name, holds, refs, o.pullReserve, out)
		}
		if env.LockOff {
			env.warnOwedDoneOff(ctx, settled, o.pullReserve, out)
		}
		return out, err
	} else if first {
		env.clearPullFailure(ctx, pullStart) // there was no ledger to re-check a claim against
		if noPush {
			out.Warnings = append(out.Warnings, emptyRemoteWarning)
		}
	} else {
		out.Pulled = true
	}
	for _, h := range holds {
		env.syncHeld(ctx, name, h, refs, !noPush && publish, out)
	}
	if !ownOnly && publish {
		// The holds this sync began with, and the file as it is now: a sibling
		// worktree may have claimed since this Store read it, and a hold this
		// sync dropped as lost is reported as lost, not again as an orphan.
		seen := all
		if env.Store != nil && env.Store.Refresh() == nil {
			seen = append(slices.Clone(all), env.allHolds()...)
		}
		env.warnOrphanHolds(ctx, seen, refs, out)
	}
	env.pruneBeadLocks(name)
	if noPush || !publish {
		return out, nil
	}
	if err := env.pushLedger(ctx); err != nil {
		return out, err
	}
	out.Pushed = true
	if out.pushFailed {
		// That push carried the releases an earlier one could not: their
		// refs go now, not at the next sync.
		out.pushFailed = false
		for _, h := range env.skipInvalidHolds(env.allHolds(), &out.Warnings, invalid) {
			if h.entry.ReleasePending && !h.entry.DeletePending && (!ownOnly || h.run == env.Run.ID) {
				env.syncHeld(ctx, name, h, refs, true, out)
			}
		}
	}
	return out, nil
}

// listStranded lists another run's stranded holds for an ownOnly sync,
// writing nothing. One whose ref is landing at the hold's sha, or at the
// write it had in flight, is a release --reason done that stopped before it
// marked the hold: a full sync marks it owed (SetReleaseOwed) and finishes
// it, so it is a pending release, not a stranded claim. Without refs (the
// lock is off, or the fetch failed) every one is listed as stranded.
func listStranded(holds []cloneHold, refs map[string]lock.Ref, out *SyncOut) {
	for _, h := range holds {
		ref, ok := refs[h.id]
		if ok && ref.State == lock.StateLanding && !h.entry.Legacy() && (ref.SHA == h.entry.SHA || ref.SHA == h.entry.Intended) {
			out.pendingReleases = addID(out.pendingReleases, h.id)
		} else {
			out.StrandedHolds = addID(out.StrandedHolds, h.id)
		}
	}
}

// orphanHoldsMax bounds how many claim refs warnOrphanHolds reads the ledger
// for in one sync, so a clone beside many others on one machine does not spend
// its budget on them.
const orphanHoldsMax = 20

// warnOrphanHolds warns of each bead that a claim ref naming this machine, in
// state held, and the ledger both show held by a run, and that none of this
// clone's run state holds (holds is every hold it had when the sync began):
// the state a lost write to state.json leaves, in which land, release and
// claim --resume refuse the hold and no stranded_holds entry names it
// (bops-3x8l). It writes nothing. The ref carries no clone, so another clone
// of this machine's live hold reads the same; the warning says so. A hold the
// clone has, a landing ref (sweep's), a claim of another machine and a bead
// whose ledger display is not that run's are left out, and so is one whose
// ledger cannot be read. A takeover once the claim has been idle for
// stale_minutes is claim --force's, which needs no new route.
func (e *Env) warnOrphanHolds(ctx context.Context, holds []cloneHold, refs map[string]lock.Ref, out *SyncOut) {
	have := map[string]bool{}
	for _, h := range holds {
		have[h.id] = true
	}
	ids := make([]string, 0, len(refs))
	for id, r := range refs {
		if have[id] || r.State != lock.StateHeld || r.Run == "" || lock.ValidateID(id) != nil || !e.refOnThisMachine(r) {
			continue
		}
		ids = append(ids, id)
	}
	slices.Sort(ids)
	read, failed := 0, 0
	defer func() {
		if failed > 0 {
			out.Warnings = append(out.Warnings, fmt.Sprintf("%d ledger reads failed, so the check for holds this clone's run state has no record of is incomplete", failed))
		}
	}()
	for _, id := range ids {
		if read == orphanHoldsMax {
			out.Warnings = append(out.Warnings, fmt.Sprintf("%d more claim refs of this machine have no hold in this clone's run state and were not read against the ledger (the first %d, in id order, were); bops status lists every claim", len(ids)-read, orphanHoldsMax))
			return
		}
		read++
		r := refs[id]
		cur, err := e.show(ctx, id)
		if err != nil {
			failed++
			continue
		}
		if cur.Status != "in_progress" || !cur.HasLabel("run:"+r.Run) || cur.HasLabel("bops:landing") {
			continue
		}
		out.Warnings = append(out.Warnings, fmt.Sprintf("%s: held by run %s on this machine, and this clone's run state has no record of it (the claim ref and the ledger both show the hold); if it is another clone's it is live there, and if it is this clone's its record was lost, so land and release refuse it here: bops claim --force %s takes it over once it has been idle for stale_minutes", lock.ShowID(id), orDash(ShowRun(r.Run)), lock.ShowID(id)))
	}
}

// refOnThisMachine reports whether a claim ref was written on this machine, as
// this clone's run state shows it (Store.OnThisMachine), or by the machine's
// own names when it has no state to ask.
func (e *Env) refOnThisMachine(r lock.Ref) bool {
	if e.Store != nil {
		return e.Store.OnThisMachine(r.Run, r.Machine)
	}
	return runstate.IsThisMachine(r.Machine)
}

// settleDeletes finishes the ref delete of each hold given back with its
// delete pending, and leaves every other hold alone: it is what sync can
// still do when the ledger cannot be pulled. A hold with a write in flight
// is left, as settling it could make it live again and owe a ledger display,
// and so is one whose ledger display is still owed, which the delete would
// drop with the hold. The deletes stop reserve before ctx's deadline, so
// session-start keeps the time it reserved for the rest of its document.
func (e *Env) settleDeletes(ctx context.Context, name string, holds []cloneHold, refs map[string]lock.Ref, reserve time.Duration, out *SyncOut) {
	var due []cloneHold
	for _, h := range holds {
		if h.entry.DeletePending && !h.entry.LedgerPending && h.entry.Intended == "" && h.entry.Phase != runstate.PhasePushing {
			due = append(due, h)
		}
	}
	if dl, ok := ctx.Deadline(); ok && reserve > 0 {
		if time.Until(dl) <= reserve {
			for _, h := range due {
				out.Deferred = addID(out.Deferred, h.id) // its ref delete waits for the next sync
			}
			return
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, dl.Add(-reserve))
		defer cancel()
	}
	for _, h := range due {
		e.syncHeld(ctx, name, h, refs, false, out)
	}
}

// warnOwedDoneOff warns, under lock.mode none, for each given hold whose
// release --reason done still owes its ledger display (writeOwedDoneOff)
// when sync's pull failed. Sync writes that display only after a successful
// pull, so its write is not made over a ledger this clone has not caught up
// with, but with the lock off the ledger is the only lock, and until it is
// written the ledger keeps showing the dead claim: each warning names the
// bead and the bops release that finishes it without waiting. Only a
// display this machine's ledger shows owed (owesDoneOff, read locally) is
// warned about: a release that was not a done one has the same journal
// flags, and a claim shown that the hold did not make (unmatched) must not
// be marked done. A bead that cannot be read, or not before half of reserve
// is left of ctx's time (session-start keeps the reserve to report, as
// settleDeletes does; its pull already stopped at the whole of it), is named
// without that advice, and without calling the release a done one: only the
// ledger tells a done release from another. Nothing is written or dropped here, and the
// holds are as sync read them, with no bead lock: the advised release takes
// the lock and reads the ledger again (finishGivenOff), so a warning for a
// hold another process finished meanwhile misleads no write.
func (e *Env) warnOwedDoneOff(ctx context.Context, holds []cloneHold, reserve time.Duration, out *SyncOut) {
	if dl, ok := ctx.Deadline(); ok && reserve > 0 {
		// Half the reserve: a pull that ran out of time ended at the whole
		// one, and these reads are local.
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, dl.Add(-reserve/2))
		defer cancel()
	}
	for _, h := range holds {
		if !h.entry.LedgerPending || !h.entry.ReleasePending || h.entry.DeletePending {
			continue
		}
		run, _ := e.owedDoneBy(h.id, h.entry, h.run)
		owes, err := owedNone, ctx.Err()
		var cur *ledger.Issue
		if err == nil {
			if cur, err = e.showWithComments(ctx, h.id); err != nil && beadMissing(err) {
				continue
			}
		}
		if err == nil {
			owes, err = e.owesDoneOff(ctx, cur, h)
		}
		switch {
		case err != nil:
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s: the release of %s by run %s that lock.mode ref left given away may still owe its ledger display (a release --reason done does), and sync writes that only after a successful pull; this machine's ledger could not be read to tell: %s; the next bops sync whose pull succeeds writes it if it is owed", lock.ShowID(h.id), lock.ShowID(h.id), ShowRun(run), lock.Scrub(err.Error())))
		case owes == owedDisplay:
			out.Warnings = append(out.Warnings, fmt.Sprintf("%s: the release --reason done of %s by run %s that lock.mode ref left owing its ledger display is not written: sync writes it only after a successful pull, so the ledger still shows the claim; %s", lock.ShowID(h.id), lock.ShowID(h.id), ShowRun(run), e.retryAdvice(h, "the next bops sync whose pull succeeds writes it")))
		}
	}
}

// pull runs bd dolt pull, ending it reserve before ctx's deadline when
// reserve is set. A pull cut off that way says so and names bops sync, whose
// budget is longer, rather than bd's bare "signal: terminated".
func pull(ctx context.Context, env *Env, reserve time.Duration) ([]byte, error) {
	dl, ok := ctx.Deadline()
	if reserve <= 0 || !ok {
		return env.doltPull(ctx)
	}
	given := time.Until(dl.Add(-reserve)).Round(time.Second)
	pctx, cancel := context.WithDeadline(ctx, dl.Add(-reserve))
	defer cancel()
	b, err := env.doltPull(pctx)
	if err != nil && pctx.Err() != nil && ctx.Err() == nil && !isLedgerConflict(err) {
		return b, fmt.Errorf("bd dolt pull did not finish in the %s session-start gives it; run `bops sync`, which allows 2 minutes: %w", given, err)
	}
	return b, err
}

// pruneBeadLocks removes the lock files of beads no run in this clone holds,
// so the state directory does not keep one per bead ever touched (bops-exb).
// It is housekeeping: it never waits, and a failure costs only disk space.
func (e *Env) pruneBeadLocks(cmd string) {
	if e.Store == nil {
		return
	}
	n, err := e.Store.PruneBeadLocks()
	if err != nil || n > 0 {
		ev := runstate.Event{At: e.now(), Run: e.Run.ID, Command: cmd, Step: "bead_locks_pruned", Outcome: "pruned", Detail: fmt.Sprintf("%d files", n)}
		if err != nil {
			ev.Outcome, ev.Code, ev.Detail = OutcomeError, lock.CodeOf(err), fmt.Sprintf("%d files; %s", n, lock.Scrub(err.Error()))
		}
		e.Store.Log(ev)
	}
}

// syncHeld settles one hold while holding the bead's lock, so no other bops
// process sharing this clone changes it meanwhile. A hold another process is
// working on, or one whose entry changed since this sync read the holds (so
// the refs fetched after may predate it), is left for the next sync
// (bops-yph).
func (e *Env) syncHeld(ctx context.Context, name string, h cloneHold, refs map[string]lock.Ref, push bool, out *SyncOut) {
	// Settling h may change its ref, and a hold left deferred is one another
	// process is working on: on every way out, a later check reads it fresh.
	defer delete(e.refCache, h.id)
	unlock, err := e.lockBead(ctx, name, h.id, &out.Warnings, 0)
	if lock.CodeOf(err) == lock.CodeContention {
		out.Deferred = addID(out.Deferred, h.id)
		e.event(name, h.id, "bead_lock", eventDeferred, "", nil)
		return
	}
	if err != nil {
		out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": "+lock.Scrub(err.Error()))
		return
	}
	defer unlock()
	if e.Store != nil {
		if !e.Store.Matches(h.run, h.id, h.entry) {
			if out.droppedBeside[h.run+" "+h.id] {
				return // this sync dropped it, its release owing nothing (dropGivenBeside)
			}
			out.Deferred = addID(out.Deferred, h.id)
			e.event(name, h.id, "entry_changed", eventDeferred, "", nil)
			return
		}
	}
	// Settled and written as h's hold, not whichever run's hold of the bead
	// the journal would find first (a live sibling's beside a stranded one).
	defer e.pin(h.run, h.id)()
	if e.syncHold(ctx, name, h, refs, push, out) {
		// Under the lock, so a bead released meanwhile is not heartbeat.
		_, _ = e.BD.Run(ctx, "heartbeat", h.id) // best effort; the ref decides ownership
	}
}

// refreshPendingRef heartbeats the claim ref a release pending its ledger
// push keeps (as sync heartbeats a live claim's), so a long ledger outage
// does not leave it stale for another machine's reap to take over and mark
// abandoned. Only the hold's own release is refreshed: a ref still held at
// the hold's sha, with a release of this hold recorded (ReleaseOwn). Best
// effort, as a live claim's heartbeat is: a failure is logged, and the ref
// left as it was. The caller holds the bead's lock.
func (e *Env) refreshPendingRef(ctx context.Context, name string, h cloneHold, ref lock.Ref, found bool) {
	cur, ok := e.Lock.Journal.Entry(h.id)
	// Only this run's own hold: the refreshed ref names the refreshing run.
	if e.Store == nil || !found || h.run != e.Run.ID || !ok || !cur.ReleasePending || cur.DeletePending || cur.SHA == "" || ref.SHA != cur.SHA || ref.State != lock.StateHeld || !cur.ReleaseOwn(h.run) {
		return
	}
	res, err := e.Lock.Refresh(ctx, h.id, cur.SHA)
	switch {
	case err != nil:
		e.event(name, h.id, "ref_refresh", "pending", cur.SHA, err)
	case res.Outcome == lock.Lost:
		e.event(name, h.id, "ref_refresh", OutcomeLost, "", nil)
	default:
		e.event(name, h.id, "ref_refresh", "refreshed", res.SHA, nil)
	}
}

// releaseAdvice is the clause naming the bops release that finishes h, a
// given hold of a done release sync keeps. A release refuses a live hold of
// another run, so the advice runs as the holding run: under its BOPS_RUN
// name, or with BOPS_RUN cleared for a worktree's own run when this sync
// runs under a name it may have inherited or the release runs in another
// worktree, and in its worktree if that is not this one. A stranded hold's release runs from any worktree of this
// clone, as any run.
func (e *Env) releaseAdvice(h cloneHold) string {
	cmd := "bops release " + lock.ShowID(h.id) + " --reason done"
	if h.stranded && h.run != e.Run.ID {
		return "or " + cmd + ", run from any worktree of this clone, gives it back"
	}
	name, here := h.name, h.run == e.Run.ID || h.worktree == "" || e.Store != nil && h.worktree == e.Store.Worktree()
	if h.run == e.Run.ID {
		name = e.Run.Name
	}
	switch {
	case name != "":
		cmd = "BOPS_RUN=" + name + " " + cmd
	case e.Run.Name != "" || !here: // a shell elsewhere may have a name exported
		cmd = "BOPS_RUN= " + cmd
	}
	if here {
		return "or " + cmd + " gives it back"
	}
	return "or " + cmd + ", run in the worktree " + shellPath(h.worktree) + ", gives it back"
}

// retryAdvice is what a warning about given hold h says comes next: retry
// and releaseAdvice's command. A hold whose id fails lock.ValidateID never
// reaches it: sync skips such a hold (skipInvalidHolds).
func (e *Env) retryAdvice(h cloneHold, retry string) string {
	return retry + ", " + e.releaseAdvice(h)
}

// writeOwedDoneOff writes, under lock.mode none, the display a release
// --reason done made under lock.mode ref still owes (ledger_pending), before
// sync drops its given hold: with the lock off the ledger is the only lock,
// and without that display it would keep showing the claim. It is owed while
// the bead is in progress and the ledger shows the hold's claim and no
// other run's (its run label, the only one), or shows the display only part
// written (bops:landing, no run label, and no bops:released comment of that
// release; written again, its update changes nothing). A bead closed by
// hand, reopened or parked (blocked, deferred or open) that shows the same
// owes it too, and giveBackShown writes it without bops:landing (taking off
// a half-written one) or a status change, as a release on such a bead does
// with the lock on: bops:landing on a bead not in progress is a label sweep,
// reading in-progress beads only, would never take off. A bead bd says does
// not exist owes nothing, and another run's claim is never overwritten.
// A release that was not a done one (its display written, its ledger_pending
// left from its claim) shows neither, so it is not mistaken for one. A
// claim still shown is the hold's own only while the bead's newest
// bops:claimed comment carries the hold's claim id (claimMatches): the same
// run's label can be another clone's claim (its state copied, run id and
// all), and a display written over that would mark live work done. One that
// does not carry it, a hold with no id (taken by a bops before claim ids)
// or a newest comment with none is unmatched: nothing is written, the
// caller drops the hold with a warning (unmatchedWarning), and the claim
// shown is left to its holder or to stale and reap. Writing
// it is finishDone's display write, as the release that marked the hold; the
// sync's own push, when it makes one, carries it. It returns the status the
// display was written on ("" when none was owed or the claim was
// unmatched, or dropped as foreign). foreign is true when the bead is closed
// and shows another run's claim made since (owedForeign): the display is not
// written, the hold's own run: and bops:landing labels are taken off locally
// with no push (the next push carries it), and the caller warns with
// foreignClosedWarning. A failure returns an error, and the caller keeps the
// hold for the next sync. op and text are a release's own, as finishDone takes them
// (owedDoneAs): used only when that release is the releasing run's; ""
// otherwise.
func (e *Env) writeOwedDoneOff(ctx context.Context, h cloneHold, op, text string) (shown string, unmatched, foreign bool, err error) {
	if !h.entry.LedgerPending || !h.entry.ReleasePending || h.entry.DeletePending {
		return "", false, false, nil
	}
	cur, err := e.showWithComments(ctx, h.id)
	if err != nil {
		if beadMissing(err) {
			e.event("release", h.id, "ledger_check", "not_owed", h.entry.SHA, nil)
			return "", false, false, nil
		}
		return "", false, false, fmt.Errorf("the release --reason done of %s is not on the ledger yet: %w: %w", lock.ShowID(h.id), errDoneUnfinished, err)
	}
	owes, err := e.owesDoneOff(ctx, cur, h)
	if err != nil {
		return "", false, false, fmt.Errorf("the release --reason done of %s is not on the ledger yet: %w: %w", lock.ShowID(h.id), errDoneUnfinished, err)
	}
	switch owes {
	case owedNone:
		e.event("release", h.id, "ledger_check", "not_owed", h.entry.SHA, nil)
		return "", false, false, nil
	case owedUnmatched:
		e.event("release", h.id, "ledger_check", "claim_unmatched", h.entry.SHA, nil)
		return "", true, false, nil
	case owedForeign:
		// The display is dropped, text and all, as the lock path drops it
		// (finishDone): its own leftovers are taken off, with no push.
		e.event("release", h.id, "ledger_check", "foreign_closed", h.entry.SHA, nil)
		if err := e.takeOwnLabelsOff(ctx, h.id, h.entry, cur, ""); err != nil {
			return "", false, false, err
		}
		return "", false, true, nil
	}
	given := op
	run, op, text := e.owedDoneAs(h.id, h.entry, h.run, op, text)
	if given != "" && op != h.entry.ReleaseOp && e.Store != nil {
		// Write-ahead: the display goes under this release's own op, so the
		// hold records it first, and a check after a crash in between finds
		// the display written whole rather than write it again (owesDoneOff).
		if err := e.Store.SetReleaseOwedOf(h.run, h.id, run, op); err != nil {
			return "", false, false, fmt.Errorf("the release --reason done of %s is not on the ledger yet: %w: %w", lock.ShowID(h.id), errDoneUnfinished, &lock.Error{Code: lock.CodeJournal, Err: err})
		}
		h.entry.ReleaseRun, h.entry.ReleaseOp = run, op
	}
	if cur.Status == "closed" && !e.foreignClaimBy(ctx, cur, h.run, h.entry, run) {
		// A sweep elsewhere closed it on an earlier landing: reopened, it
		// gets the display as on a bead in progress.
		if _, err := e.reopenUnjudged(ctx, h.id, cur, run, nil); err != nil {
			return "", false, false, fmt.Errorf("the release --reason done of %s is not on the ledger yet: %w: %w", lock.ShowID(h.id), errDoneUnfinished, err)
		}
	}
	if cur.Status != "in_progress" {
		return cur.Status, false, false, e.giveBackShown(ctx, h.id, h.entry, h.run, cur, run, "done", op, text, true)
	}
	return cur.Status, false, false, e.writeOwedDoneAs(ctx, h.id, h.entry, h.run, op, text)
}

// unmatchedWarning says a given hold's owed done display was not written
// because the claim the ledger shows is not the one the hold made
// (writeOwedDoneOff), and how to give that claim back if it is the
// release's after all.
func unmatchedWarning(id, run string) string {
	w := fmt.Sprintf("the release --reason done of %s by run %s that lock.mode ref left owing its ledger display was not written: the bead's newest bops:claimed comment does not carry the claim id this clone's hold recorded (another clone's claim under the same run, or a claim bops made before claim ids), so its hold is dropped and the claim shown is left alone", lock.ShowID(id), ShowRun(run))
	return w + "; if no one is working on it, `bops claim --force " + lock.ShowID(id) + "` takes it once it is stale" // reached only after e.show, which refuses an invalid id
}

// unrecordedDeleteWarning is the warning for run's hold of id marked
// delete_pending with no record of a release of that hold asking for the
// delete (Entry.DeleteOwn): a state file an older bops wrote, which marked
// whichever run's hold of the bead it found, a live claim perhaps. The ref
// is left and the flag cleared, so the hold is a claim again (bops-1005).
func unrecordedDeleteWarning(id, run string) string {
	return fmt.Sprintf("%s: run %s's hold was marked delete_pending by an older bops, with no record of a release of that hold, so it may be another claim's: its claim ref is left and the hold kept as a claim; if no one is working on it, release it with bops release %s --reason abandoned from that run's worktree, or from any worktree of this clone if that one was removed", lock.ShowID(id), ShowRun(run), lock.ShowID(id))
}

// unrecordedRelease reports whether h is marked release_pending (and not
// delete_pending) with no record of a release of that hold: not its own
// (Entry.ReleaseOwn) and no done release's op. Settle refuses such a release
// on a held ref at the hold's sha (settleReleaseAs), so it is listed and
// warned of as a claim, never as a release sync will finish (bops-0xta).
func unrecordedRelease(h cloneHold) bool {
	e := h.entry
	// A legacy hold (no sha) has no ref for settle to keep: its release is
	// settled against the ledger, never refused here.
	return e.ReleasePending && !e.DeletePending && e.SHA != "" && !e.ReleaseOwn(h.run) && !opIDPattern.MatchString(e.ReleaseOp)
}

// unrecordedReleaseWarning is the warning for run's hold of id marked
// release_pending, on a held ref, with no record of a release of that hold
// (Entry.ReleaseOwn): a state file an older bops wrote, which marked
// whichever run's hold of the bead it found. Settle and sync leave the ref
// and clear the flag, so the hold is a claim again (bops-1005);
// session-start, which writes nothing for another run's hold, only warns
// and lists it as stranded, leaving the clear to bops sync (bops-0xta).
func unrecordedReleaseWarning(id, run string) string {
	return fmt.Sprintf("%s: run %s's hold was marked release_pending by an older bops, with no record of a release of that hold, so it may be another claim's: its claim ref is left and the hold kept as a claim; if no one is working on it, release it with bops release %s --reason abandoned from that run's worktree, or from any worktree of this clone if that one was removed", lock.ShowID(id), ShowRun(run), lock.ShowID(id))
}

// owed is what owesDoneOff finds a given hold owes.
type owed int

const (
	owedNone      owed = iota // nothing: another run's claim shown, or the display written whole
	owedDisplay               // its display, over the hold's own claim or the part written
	owedUnmatched             // nothing: the claim shown is not the one the hold made
	owedForeign               // its display, dropped: the bead is closed and shows another run's claim made since
)

// owesDoneOff is writeOwedDoneOff's reading of the ledger. It reads the
// comments only when cur was shown without them.
func (e *Env) owesDoneOff(ctx context.Context, cur *ledger.Issue, h cloneHold) (owed, error) {
	if h.run == "" {
		return owedNone, nil
	}
	runs := cur.LabelsWithPrefix("run:")
	other := slices.ContainsFunc(runs, func(r string) bool { return r != h.run })
	if len(runs) == 0 && !cur.HasLabel("bops:landing") {
		return owedNone, nil // giveBackShown writes its comment first, so leaves the claim shown
	}
	if other && cur.Status != "closed" {
		return owedNone, nil // another run's claim, or one bops cannot tell from it
	}
	var texts []string
	if cur.CommentsRead {
		for _, c := range cur.Comments {
			texts = append(texts, c.Text)
		}
	} else {
		comments, err := e.comments(ctx, h.id)
		if err != nil {
			return owedNone, err
		}
		for _, c := range comments {
			texts = append(texts, c.Text)
		}
	}
	if other {
		// Closed, showing another run's label. A done display still owed and
		// dropped beside a claim made since (foreignClaimBy) is told from one
		// written whole (its bops:released comment), as the lock path does
		// (finishDone, foreignClosedWarning, bops-wl34); a non-done release
		// (no op, no label of its own) never owed one.
		run, op := e.owedDoneBy(h.id, h.entry, h.run)
		ev := fmt.Sprintf("%s run=%s reason=done op=%s", evReleased, run, op)
		for _, t := range texts {
			if first, _, _ := strings.Cut(t, "\n"); first == ev {
				return owedNone, nil // written whole
			}
		}
		if (opIDPattern.MatchString(h.entry.ReleaseOp) || cur.HasLabel("run:"+h.run)) && e.foreignClaimBy(ctx, cur, h.run, h.entry, run) {
			return owedForeign, nil
		}
		return owedNone, nil
	}
	if len(runs) > 0 { // the claim is still shown: owed only over the hold's own
		if !claimMatches(texts, h.entry.Claim) {
			return owedUnmatched, nil
		}
		return owedDisplay, nil
	}
	run, op := e.owedDoneBy(h.id, h.entry, h.run)
	ev := fmt.Sprintf("%s run=%s reason=done op=%s", evReleased, run, op)
	for _, t := range texts {
		if first, _, _ := strings.Cut(t, "\n"); first == ev {
			return owedNone, nil // written whole
		}
	}
	return owedDisplay, nil // the update landed and the comment did not
}

// syncHold settles one hold and reports whether it is still live here. The
// order matters: an unfinished write or delete must be settled before an
// absent ref can be read as a lost claim. A release waiting on its ledger
// push is pushed, and its ref deleted, only when push is set. What it finds
// on the ref (ref_check) is logged under name, sync or session-start.
func (e *Env) syncHold(ctx context.Context, name string, h cloneHold, refs map[string]lock.Ref, push bool, out *SyncOut) bool {
	mine := h.run == e.Run.ID // only this run's live holds are re-displayed and heartbeat (bops-yr2)
	if e.LockOff {            // no ref to settle against, so no hold is lost here
		if h.entry.Given() { // released under the lock, which is off now: only an owed display is left
			shown, unmatched, foreign, err := e.writeOwedDoneOff(ctx, h, "", "")
			if err != nil {
				out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": "+lock.Scrub(err.Error())+"; "+e.retryAdvice(h, "the next bops sync retries it"))
				return false // kept, so that sync retries the display
			}
			if foreign {
				e.addWarning(&out.Warnings, foreignClosedWarning(h.id, false))
			}
			if unmatched {
				run, _ := e.owedDoneBy(h.id, h.entry, h.run)
				out.Warnings = append(out.Warnings, unmatchedWarning(h.id, run))
			}
			if shown != "" && shown != "in_progress" && shown != "closed" {
				// Given back on a bead a person parked, as finishGivenOff
				// warns: sweep will not close it. Said once, since a retry
				// finds the display written and shows nothing.
				run, _ := e.owedDoneBy(h.id, h.entry, h.run)
				e.addWarning(&out.Warnings, parkedDoneWarning(h.id, shown, settledDoneBy(run), e.markParkedDone(ctx, h.id)))
			}
			if shown != "" { // before h's own drop, as finishGivenOff does
				dropped, err := e.dropGivenBeside(h)
				for _, run := range dropped {
					if out.droppedBeside == nil {
						out.droppedBeside = map[string]bool{}
					}
					out.droppedBeside[run+" "+h.id] = true
				}
				if err != nil {
					out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": "+lock.Scrub(err.Error())+"; the next bops sync retries it")
					return false // h kept: the next sync finds its display written and drops the rest
				}
			}
			if err := e.dropHold(h); err != nil {
				out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": "+lock.Scrub(err.Error()))
			}
			return false
		}
		if h.stranded {
			out.StrandedHolds = addID(out.StrandedHolds, h.id)
			return false
		}
		return mine
	}
	ref, found := refs[h.id]
	live := ""
	if found {
		live = ref.SHA
	}
	underLock := false // live read again under the bead lock, not from the fetch
	if h.entry.Intended != "" || h.entry.Phase == runstate.PhasePushing {
		// The refs were fetched before this bead's lock, while its writer
		// may still have been pushing; a writer that died since freed the
		// lock with its push landed. Settle against the ref as it is now.
		underLock = true
		now, err := e.Lock.Read(ctx, h.id)
		if err != nil {
			out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": "+lock.Scrub(err.Error()))
			return false
		}
		ref, found, live = lock.Ref{}, now != nil, ""
		if found {
			ref, live = *now, now.SHA
		}
		state, err := e.Lock.Settle(h.id, live)
		if err != nil {
			out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": "+lock.Scrub(err.Error()))
			return false
		}
		if state == lock.Discarded {
			return false
		}
		if state == lock.Adopted && ref.State == lock.StateLanding && e.Store == nil {
			// A release --reason done that pushed its landing and died before
			// dropping the hold, with no store to record its owed display:
			// drop the hold, and sweep closes the landing. With a store, the
			// block below marks the display owed and finishes it instead.
			if err := e.dropJournalHold(h.id); err != nil {
				out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": "+lock.Scrub(err.Error()))
			}
			e.event(name, h.id, "ref_check", "landing", live, nil)
			return false
		}
		h.entry, _ = e.Lock.Journal.Entry(h.id)
	}
	if found && live == h.entry.SHA && ref.State == lock.StateLanding && !h.entry.Given() && !h.entry.Legacy() && e.Store != nil {
		// A release --reason done that stopped after its ref went landing and
		// before it marked the hold: its display is owed, as for one that
		// marked it. Re-displaying the claim would undo the landing.
		run, op := landingReleaser(h.id, h.entry, &ref)
		if err := e.Store.SetReleaseOwed(h.id, run, op); err != nil {
			out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": "+lock.Scrub(err.Error()))
			return false
		}
		h.entry, _ = e.Lock.Journal.Entry(h.id)
		e.event(name, h.id, "ref_check", "landing", live, nil)
	}
	if h.entry.ReleasePending && !h.entry.DeletePending {
		if !push || out.pushFailed {
			why := "run bops sync without --no-push to push it" // a ref lock always has a Dolt remote to push to
			if out.pushFailed {
				why = "the ledger push failed earlier in this sync; retry once the remote is reachable"
			}
			if found && ref.State == lock.StateLanding {
				out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": its release --reason done is not on the remote ledger yet; "+why)
			} else if e.Store != nil && found && live == h.entry.SHA && unrecordedRelease(h) {
				// Not this hold's release, so not one the push would finish:
				// settleReleaseAs's refusal, made here too (it is local), so
				// the warning says what happens (bops-0xta).
				if err := e.Store.ClearReleasePendingOf(h.run, h.id); err != nil {
					out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": "+lock.Scrub(err.Error()))
				} else {
					out.Warnings = append(out.Warnings, unrecordedReleaseWarning(h.id, h.run))
					e.event(name, h.id, "ledger", "unrecorded", h.entry.SHA, nil)
				}
			} else {
				out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": released on this machine's ledger only, so its claim ref stays; "+why)
				e.refreshPendingRef(ctx, name, h, ref, found)
			}
			return false
		}
		_, lost, err := e.settleRelease(ctx, name, h.id, &out.Warnings)
		if err != nil {
			out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": "+lock.Scrub(err.Error()))
			out.pushFailed = errors.Is(err, errReleasePush)
			if out.pushFailed {
				e.refreshPendingRef(ctx, name, h, ref, found)
			}
		}
		if lost != nil {
			if lost.gone {
				lost = nil // the ref is gone: no one holds the bead
			}
			out.lost(h.id, lost)
		}
		return false
	}
	if h.entry.DeletePending {
		if e.Store != nil && !h.entry.DeleteOwn(h.run) {
			// No release of this hold recorded the delete: an older bops
			// marked it, perhaps on another run's fresh claim. Not deleted:
			// the hold is a claim again, and a person releases a dead one.
			if err := e.Store.ClearDeletePendingOf(h.run, h.id); err != nil {
				out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": "+lock.Scrub(err.Error()))
				return false
			}
			out.Warnings = append(out.Warnings, unrecordedDeleteWarning(h.id, h.run))
			e.event(name, h.id, "ref_delete", "unrecorded", h.entry.SHA, nil)
			if h.entry, _ = e.Lock.Journal.Entry(h.id); h.entry.Given() {
				return false // its release pending, which the next sync settles
			}
		} else {
			res, err := e.Lock.Delete(ctx, h.id, h.entry.SHA)
			if err != nil {
				out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": ref still not removed: "+lock.Scrub(err.Error()))
			} else if res.Outcome == lock.Gone {
				// The ref is gone: the hold goes too, though a write it had in
				// flight kept Delete's DropAt from dropping it (that write
				// cannot land on a ref no longer there to lease on).
				if err := e.dropHold(h); err != nil {
					out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": "+lock.Scrub(err.Error()))
				}
			}
			return false
		}
	}
	if h.stranded {
		out.StrandedHolds = addID(out.StrandedHolds, h.id)
		return false
	}
	if h.entry.Legacy() {
		return mine
	}
	// A held ref at the hold's sha that names another run is that run's claim,
	// not the hold's: a write by a run of this clone that held no entry of the
	// bead is journalled on the hold another run has (bops-z6k5). The hold is
	// lost, as when the sha differs, and the ref is left to the run it names.
	// One naming this sync's own run is its write over a stranded hold, which
	// it finishes from here; a landing ref is a done release, settled above.
	foreign := found && !h.entry.Given() && ref.State == lock.StateHeld && ref.Run != "" && ref.Run != h.run && ref.Run != e.Run.ID
	if live != h.entry.SHA || foreign {
		var now *Holder
		var refp *lock.Ref
		if found {
			now, refp = e.holder(&ref), &ref
		} else if h.entry.LedgerPending && !underLock {
			// Not in the fetch, taken before the bead lock: read it again,
			// so a part-way release is finished only when it is gone (a ref
			// read under the lock above is not read twice).
			r, err := e.Lock.Read(ctx, h.id)
			if err != nil {
				out.Warnings = append(out.Warnings, fmt.Sprintf("%s: its claim ref could not be read to check a release of it on this machine's ledger, so the hold is kept: %s", lock.ShowID(h.id), lock.Scrub(err.Error())))
				return false
			}
			if r != nil && r.SHA == h.entry.SHA {
				return false // still the hold's own (missed by the fetch only): kept, for the next sync
			}
			if r != nil {
				// Another run holds it: found after all, so the drop below
				// does not clear the display as if the ref were gone.
				ref, found, live = *r, true, r.SHA
				now, refp = e.holder(&ref), &ref
			}
		}
		// A release of this hold stopped part way is on this machine's
		// ledger, which only this hold finds: superseded by the new holder's
		// display before the hold goes, or with the ref gone finished, or the
		// hold kept.
		if err := e.supersedeBeforeDrop(ctx, name, h.id, h.run, h.entry, refp); err != nil {
			out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": "+lock.Scrub(err.Error()))
			return false
		}
		out.lost(h.id, now)
		e.event(name, h.id, "ref_check", OutcomeLost, live, nil)
		// h only: another run's hold of the bead (a live sibling's, of the
		// sha that displaced h) is kept.
		if err := e.dropHold(h); err != nil {
			out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": "+lock.Scrub(err.Error()))
		}
		if !found {
			if err := e.clearOwnDisplay(ctx, name, h); err != nil {
				out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": claim display not cleared: "+lock.Scrub(err.Error()))
			}
		}
		return false
	}
	if !mine {
		return false // live, and its own run's sync repairs its display
	}
	show := e.show
	if h.entry.LedgerPending { // the repair may owe the claim comment
		show = e.showWithComments
	}
	cur, err := show(ctx, h.id)
	if err == nil {
		// A release stopped part way (halfReleased) set the status it gave
		// the bead back with: the claim shows in progress again, not parked.
		// A deferred status, which no release sets, is a person's, kept.
		keepParked := !(h.entry.LedgerPending && halfReleased(cur, ref.Run)) || cur.Status == "deferred"
		_, err = e.display(ctx, cur, ref.Actor, ref.Run, h.entry.LedgerPending, keepParked, resumedExtra(h.entry)+claimedAtExtra(h.entry, &ref, e.now()))
	}
	if err != nil {
		out.Warnings = append(out.Warnings, lock.ShowID(h.id)+": ledger display pending: "+lock.Scrub(err.Error()))
		e.setLedgerPending(h.id, true)
		return true
	}
	if h.entry.LedgerPending {
		e.setLedgerPending(h.id, false)
	}
	return true
}
