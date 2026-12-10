package intent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/bdx"
	"github.com/extremenelson/beads-ops/bops/internal/forge"
	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// GCOpts are the arguments of `gc`.
type GCOpts struct {
	DryRun bool
	// Only, when set, limits gc to these bead ids, normally the ones a
	// preview listed under would_delete. One whose ref is no longer garbage is
	// listed under skipped, which makes the run negative.
	Only []string
	// Forge, when it is a forge.Searcher, is asked, as reap asks it, for open
	// or merged merge requests naming the bead of each orphan, or of each
	// closed bead whose ref is newer than its last ledger change, that shows
	// no other work. Nil, or a forge that cannot search, skips that with a
	// warning. A preview lists the forge's newest merge requests once; a real
	// run lists them again with each ref's search under its lock.
	Forge forge.Forge
	// ForgeClock bounds one forge search, and the listing beside it; zero
	// means 20 s.
	ForgeClock time.Duration
	// RefSHAs, when set, limits gc to the claim refs whose name is not a
	// valid bead id and that are at one of these full object names (as
	// invalid_ids lists them): gc deletes only those (why invalid_id), by a
	// lease on the sha, and judges nothing else. Such a ref's name never goes
	// to bd, the forge or a shell. It cannot be combined with Only.
	RefSHAs []string
}

// GCForgeUnanswered is warned once when a forge search fails: every ref it was
// asked about with no other evidence of work is then kept.
const GCForgeUnanswered = "the forge search did not answer, so refs whose beads show no other work were kept; fix the forge CLI (gh or glab) or its login, or pass --forge none to delete without searching"

// GCForgeCannotSearch is warned, instead of GCForgeUnanswered, when the forge
// refused to search because the lock remote's URL names no repository it can
// search (none, or for gh a path that is not owner/repo): no CLI was run.
const GCForgeCannotSearch = "the forge cannot search this repository's merge requests (see the evidence of a kept ref), so refs whose beads show no other work were kept; fix the lock remote's URL, or pass --forge none to delete without searching"

// Why gc would delete a ref.
const (
	GCClosed = "closed" // the bead is closed
	GCOrphan = "orphan" // a held ref with no claim on the ledger, as stale lists it
	// GCReopened is a done release's landing ref whose bead, closed by hand
	// and reopened, is open again without bops:landing: no landing shows it.
	GCReopened = "reopened"
	// GCInvalid is a claim ref whose name is not a valid bead id, which gc
	// deletes only when --ref-sha names its sha.
	GCInvalid = "invalid_id"
	// GCLanded is a done release's bops:landing left on a bead that is no
	// longer in progress (closed by hand, or by another clone's sweep, and
	// maybe reopened): gc takes the label off, and deletes the landing ref
	// when there is one.
	GCLanded = "landed"
)

// labelLanding is the label a done release's display puts on its bead.
const labelLanding = "bops:landing"

// GCRef is a claim ref gc deleted, would delete, kept or could not delete.
type GCRef struct {
	ID          string `json:"id"`
	Run         string `json:"run"`
	Actor       string `json:"actor"`
	State       string `json:"state"`
	Why         string `json:"why,omitempty"`
	AgeMinutes  int    `json:"age_minutes"`
	SameMachine bool   `json:"same_machine"`
	Detail      string `json:"detail,omitempty"`
	// Label is bops:landing when gc takes that label off the bead too (or
	// would). An entry with no State has no claim ref: only the label goes.
	Label string `json:"label,omitempty"`
	// RunLabel is the ref's run: label and Assignee the ref's actor when gc
	// takes them off an orphan's bead that is not in progress (or would): the
	// claim display the dead run left, which would make a plain claim refuse
	// the bead once the ref is gone.
	RunLabel string `json:"run_label,omitempty"`
	Assignee string `json:"assignee,omitempty"`
	// Only is the --only entry naming this ref, set on would_delete entries:
	// the id. It is empty on a --ref-sha entry (why invalid_id), whose SHA
	// names it instead, and otherwise only as OnlyEntry's fallback.
	Only string `json:"only,omitempty"`
	// SHA is the ref's object name on a --ref-sha entry (why invalid_id):
	// the --ref-sha entry naming it, as its id cannot be one. Such an
	// entry's ID is the ref name as lock.ShowID shows it, never raw, as in
	// invalid_ids: the raw name is ref text anyone with push access sets.
	SHA string `json:"sha,omitempty"`
}

// GCOut is the `gc` output.
type GCOut struct {
	DryRun      bool     `json:"dry_run"`
	Deleted     []GCRef  `json:"deleted"`
	WouldDelete []GCRef  `json:"would_delete"`
	Kept        []GCRef  `json:"kept"`
	Failed      []GCRef  `json:"failed"`
	Skipped     []GCRef  `json:"skipped"`
	Warnings    []string `json:"warnings"`
	// InvalidIDs lists the claim refs, and the beads (in progress, or
	// carrying bops:landing), gc never judged because their id is not a
	// valid bead id. They never make the run negative.
	InvalidIDs []InvalidID `json:"invalid_ids"`
	// InvalidIDsTotal counts them all; invalid_ids lists up to
	// InvalidIDsMax of each kind.
	InvalidIDsTotal int `json:"invalid_ids_total"`
	// namedKept counts ids --only named that a real run kept on its re-check.
	namedKept int
}

// Negative reports a run that left a ref it meant to delete.
func (o *GCOut) Negative() bool {
	return o != nil && (len(o.Failed) > 0 || len(o.Skipped) > 0 || o.namedKept > 0)
}

// gcCandidate is a ref and the bead it names, as gc read them.
type gcCandidate struct {
	ref  lock.Ref
	why  string
	note string // what a person should know, such as a bead missing from the ledger
	// work says the ref may be a live claim whose ledger display has not
	// reached this ledger (an orphan, or a closed bead's ref newer than the
	// bead's last ledger change), so reap's work evidence is checked first.
	work bool
	cur  *ledger.Issue // the bead as read; nil when it is not on the ledger
	// unlabel says bops:landing comes off the bead too, once the bead's
	// comments show the done release that wrote it.
	unlabel bool
	// noRef is a bead carrying bops:landing with no claim ref: ref is not a
	// real ref, only the id and the run of its last done release.
	noRef bool
	// runLabel and assignee are the ref's claim display gc takes off an
	// orphan's bead that is not in progress once the ref is deleted (see
	// orphanDisplay): its run: label and, with it, its actor as assignee
	// (never an assignee without that label).
	runLabel, assignee string
	// keptAssignee says the bead carries the ref's actor as assignee
	// without the ref's run: label, which gc keeps (orphanDisplay); the
	// entry's detail says so (gcKeptAssignee).
	keptAssignee bool
}

// gcWork is what gc's work-evidence checks share across refs: the branch
// listing, read once on first need, and reap's forge search.
type gcWork struct {
	branches []workBranch
	listed   bool
	listErr  error
	fs       forgeSearch
	checked  bool // some ref's evidence was read
}

// listing returns the branches, listing them on first call.
func (w *gcWork) listing(ctx context.Context, e *Env) ([]workBranch, error) {
	if !w.listed {
		w.branches, w.listErr = e.workBranches(ctx)
		w.listed = w.listErr == nil || ctx.Err() == nil // a listing the deadline cut is not cached
	}
	return w.branches, w.listErr
}

// GC deletes claim refs nothing needs: the ref of every closed bead, and every
// orphan `stale --all-machines` lists (a held ref, older than stale_minutes,
// whose bead shows no claim by that run or actor; a bead missing from the
// ledger counts). Landing refs of beads still in progress are sweep's, and are
// left alone, as is every ref whose bead is in progress with a matching
// claim, or blocked or deferred with the ref's run: label (a parked claim,
// see parkedClaim). An open bead that still carries an old ref's claim, or a
// blocked or deferred one carrying only the ref's actor as assignee, is not
// parked: its ref is an orphan, kept while the bead changed within stale_minutes (its holder's
// sync may yet show it in progress) or its updated_at is unreadable or
// ahead of this clock.
//
// A landing ref whose bead is neither closed nor in progress (closed by hand
// and reopened, say) and carries no bops:landing is deleted too (why
// reopened), once the bead's comments show the ref's run's release --reason
// done: no landing shows it any more, and the bead's next claim would meet
// it. Without that comment the landing's ledger write may be pending, and
// the ref is kept.
//
// A done release's bops:landing on a bead that is not in progress (closed,
// open, blocked, deferred) is a landing no sweep will finish, as sweep reads
// in-progress beads only: gc takes the label off (why landed, or closed for
// a closed bead's landing ref; label bops:landing) and deletes the landing
// ref, once the bead's comments show the ref's run's release --reason done,
// written no earlier than the ref less gcSkew. Without that comment the
// ref and the label stay (a closed bead's ref goes, as any closed bead's,
// with the label left). A bead with the label and no claim ref (another
// clone's sweep deleted it) loses the label when its last bops:released
// comment is a release --reason done (gcLabelled). The labels come off this
// clone's ledger, which the real run then pushes once. An in-progress
// landing is sweep's.
//
// A ref whose name is not a valid bead id is never judged: it is left alone,
// with a warning, listed under invalid_ids, and its id is never passed to bd
// or the forge.
//
// A closed bead's ref is kept while it is younger than stale_minutes and was
// written after the bead's last ledger change: that is a claim of a reopened
// bead whose ledger write is still pending, and the ref is the claim.
//
// Before an orphan's ref, or a closed bead's ref written after the bead's last
// ledger change, is deleted, gc reads reap's work evidence for the bead (a
// needs-land label, a merge request on the bead, a live hold of this clone, a
// branch naming the bead, and, when none of those shows, the forge), since
// the ref may be a live claim whose ledger display never reached this ledger.
// For a closed bead only what may be newer than that change counts (see
// gcCheckWork): its own landing, which stays for good, does not.
// A ref whose bead shows work is kept, listed with the evidence. As in reap, a
// forge search that fails or does not answer counts as evidence, and a read
// that fails keeps the ref; a branch listing that fails lists the ref under
// failed. The real run reads the evidence again under the bead's lock, with
// a fresh branch listing, before the delete.
//
// An orphan's bead that is not in progress may still carry the dead run's
// claim display (its run: label, its actor as assignee), which would make a
// plain claim refuse it once the ref is gone and which no listing shows. Once
// the ref is deleted, gc takes that run: label off and, with it, clears the
// assignee when it is the ref's actor, under the bead's lock after reading
// the bead again (gcUnclaim); a bead claimed meanwhile, or assigned to
// someone else, keeps it, and so does a bead carrying the ref's actor as
// assignee without the run: label (a hand assignment, as far as gc can
// tell). The preview lists both (run_label, assignee), and the real run
// pushes the ledger once, as for bops:landing.
//
// With DryRun false it pulls the ledger first and refetches the refs, deleting
// nothing if either fails. Each ref is then deleted under the bead's lock,
// after re-reading the bead and this clone's holds, with a lease on the sha gc
// read, so a ref someone re-took since is left alone (listed under failed). A
// ref whose bead changed so it is no longer garbage, or that a hold of this
// clone still names, is listed under kept.
func GC(ctx context.Context, env *Env, o GCOpts) (*GCOut, error) {
	out := &GCOut{DryRun: o.DryRun, Deleted: []GCRef{}, WouldDelete: []GCRef{}, Kept: []GCRef{},
		Failed: []GCRef{}, Skipped: []GCRef{}, Warnings: []string{}, InvalidIDs: []InvalidID{}}
	if env.LockOff || env.Lock == nil {
		return out, fmt.Errorf("%w: gc needs the claim lock (lock.mode is none)", ErrPrecondition)
	}
	if len(o.RefSHAs) > 0 {
		return gcInvalidRefs(ctx, env, o, out)
	}
	var only []string
	for _, id := range o.Only {
		if err := lock.ValidateID(id); err != nil {
			return out, err
		}
		if !slices.Contains(only, id) {
			only = append(only, id)
		}
	}
	if !o.DryRun {
		// The ledger must be the one claims write: a Dolt remote on another
		// repository would show live claims as missing or closed.
		if err := env.checkRemote(ctx); err != nil {
			return out, err
		}
		if _, err := env.doltPull(ctx); err != nil {
			return out, fmt.Errorf("gc: ledger pull failed, so nothing was deleted: %w", err)
		}
		if err := env.Lock.Fetch(ctx); err != nil {
			if lock.CodeOf(err) == lock.CodeCollision {
				// A full run judges every claim from its message, which the
				// extra name of a pair cannot give: nothing is deleted, but
				// --ref-sha, which reads no ledger, still works.
				return out, fmt.Errorf("gc: claim refs could not be fetched, so nothing was deleted (gc --ref-sha <sha>, with the shas gc --dry-run lists under invalid_ids, still deletes an invalid-name ref): %w", err)
			}
			return out, fmt.Errorf("gc: claim refs could not be fetched, so nothing was deleted: %w", err)
		}
	}
	st, err := Stale(ctx, env, StaleOpts{AllMachines: true, only: only}) // reads only the beads gc will judge
	if err != nil {
		return out, err
	}
	out.Warnings = append(out.Warnings, st.Warnings...)
	seen, err := env.Lock.Seen(ctx)
	if err != nil {
		return out, err
	}
	seen = validRefs(seen, &out.Warnings, st.invalid) // never judged: gcJudge and the forge would be handed its id
	out.InvalidIDs, out.InvalidIDsTotal = st.invalid.list(), st.invalid.total()
	w := &gcWork{fs: forgeSearch{clock: o.ForgeClock}}
	w.fs.s, _ = o.Forge.(forge.Searcher)
	defer func() {
		if w.checked && w.fs.s == nil {
			out.Warnings = append(out.Warnings, ReapNoForge)
		}
		if w.fs.unanswered != nil {
			out.Warnings = append(out.Warnings, w.fs.warning(GCForgeUnanswered, GCForgeCannotSearch))
		}
	}()
	orphans := map[string]bool{} // gcVerdict keeps a parked one, saying why
	for _, r := range st.Orphans {
		orphans[r.ID] = true
	}
	for _, r := range st.Parked {
		orphans[r.ID] = true
	}
	var cands []gcCandidate
	for _, r := range seen {
		if len(only) > 0 && !slices.Contains(only, r.ID) {
			continue
		}
		if ctx.Err() != nil { // a read that ran out of time is no verdict
			out.Failed = append(out.Failed, env.gcRef(nil, r, gcNoTime))
			continue
		}
		var read *ledger.Issue
		if b, ok := st.beads[r.ID]; ok && b.sha == r.SHA { // the ref stale judged, not one written since
			read = b.issue
		}
		c, keep := env.gcJudge(ctx, r, orphans[r.ID], read)
		if c != nil && c.work && keep == "" {
			var unread string
			// A real run searches the forge only under the bead lock, where
			// it reads the evidence again anyway: one search per ref.
			keep, unread = env.gcCheckWork(ctx, c, w, o.DryRun)
			if unread != "" {
				out.Failed = append(out.Failed, env.gcRef(c, r, unread))
				continue
			}
		}
		switch {
		case ctx.Err() != nil && c == nil:
			out.Failed = append(out.Failed, env.gcRef(nil, r, gcNoTime))
		case strings.HasPrefix(keep, gcUnread):
			out.Failed = append(out.Failed, env.gcRef(nil, r, keep)) // never judged, so never quietly kept
		case keep != "":
			out.Kept = append(out.Kept, env.gcRef(c, r, keep))
			if slices.Contains(only, r.ID) && !o.DryRun {
				out.namedKept++
			}
		case c != nil:
			cands = append(cands, *c)
		}
	}
	cands = append(cands, env.gcLabelled(ctx, seen, only, o.DryRun, st.invalid, out)...)
	out.InvalidIDs, out.InvalidIDsTotal = st.invalid.list(), st.invalid.total()
	for _, id := range only {
		named := func(g GCRef) bool { return g.ID == id }
		if !slices.ContainsFunc(seen, func(r lock.Ref) bool { return r.ID == id }) &&
			!slices.ContainsFunc(cands, func(c gcCandidate) bool { return c.ref.ID == id }) &&
			!slices.ContainsFunc(out.Kept, named) && !slices.ContainsFunc(out.Failed, named) {
			// Already gone, as after a rerun of a run that was cut short:
			// what was asked for holds, so the run is not negative.
			out.Warnings = append(out.Warnings, lock.ShowID(id)+": no claim ref and nothing gc takes off, so nothing to delete")
			continue
		}
		if !slices.ContainsFunc(cands, func(c gcCandidate) bool { return c.ref.ID == id }) && !slices.ContainsFunc(out.Kept, named) &&
			!slices.ContainsFunc(out.Failed, named) { // already listed, with why
			out.Skipped = append(out.Skipped, GCRef{ID: id, Detail: "not a ref gc deletes now; run gc --dry-run again"})
		}
	}
	sort.Slice(cands, func(a, b int) bool { return cands[a].ref.ID < cands[b].ref.ID })
	var failures []error
	for k, c := range cands {
		g := env.gcRef(&c, c.ref, c.note)
		if o.DryRun {
			g.RunLabel, g.Assignee = c.runLabel, c.assignee
			if c.keptAssignee {
				g.Detail = withDetail(g.Detail, gcKeptAssignee(g.ID))
			}
			g.Only = OnlyEntry(g.ID, "")
			out.WouldDelete = append(out.WouldDelete, g)
			continue
		}
		if ctx.Err() != nil {
			for _, rest := range cands[k:] {
				s := env.gcRef(&rest, rest.ref, gcNoTime)
				out.Failed = append(out.Failed, s)
			}
			break
		}
		res, err := env.gcOne(ctx, c, &g, &out.Warnings, w)
		switch {
		case err != nil:
			if lock.CodeOf(err) != lock.CodeContention { // a busy bead waits for the next gc
				failures = append(failures, fmt.Errorf("%s: %w", lock.ShowID(c.ref.ID), err))
			}
			out.Failed = append(out.Failed, g)
		case res == gcKept:
			out.Kept = append(out.Kept, g)
			if slices.Contains(only, c.ref.ID) {
				out.namedKept++
			}
		case res == gcLost:
			out.Failed = append(out.Failed, g)
		default:
			out.Deleted = append(out.Deleted, g)
		}
	}
	if !o.DryRun && slices.ContainsFunc(out.Deleted, func(g GCRef) bool { return g.Label != "" || g.RunLabel != "" || g.Assignee != "" }) {
		// On its own clock, as the deletes: the labels are off already.
		pctx, pcancel := context.WithTimeout(context.WithoutCancel(ctx), gcDeleteClock)
		err := env.pushLedger(pctx)
		pcancel()
		if err != nil {
			failures = append(failures, fmt.Errorf("the labels and assignees gc took off are off on this machine's ledger only, as the ledger push failed (bops sync pushes it): %w", err))
		}
	}
	sort.Slice(out.Kept, func(a, b int) bool { return out.Kept[a].ID < out.Kept[b].ID })
	return out, errors.Join(failures...)
}

// gcInvalidRefs is GC with RefSHAs: it deletes the claim refs whose name is
// not a valid bead id at those shas, after the same ledger-free part of a
// real run's refresh (the ref fetch), each by a lease on its sha. The real
// run deletes the invalid refs at the sha as its fetch finds them, which may
// differ from what the preview, read from the last fetch, listed: every one
// is such a ref, which no bops run holds. A sha at
// no such ref is a warning, as after a rerun, naming a valid bead id's ref at
// it, which --ref-sha never deletes. invalid_ids lists the invalid refs left
// once it is done.
func gcInvalidRefs(ctx context.Context, env *Env, o GCOpts, out *GCOut) (*GCOut, error) {
	if len(o.Only) > 0 {
		return out, fmt.Errorf("%w: --ref-sha and --only cannot be combined", ErrPrecondition)
	}
	var shas []string
	for _, sha := range o.RefSHAs {
		if !lock.FullSHA(sha) {
			return out, &lock.Error{Code: lock.CodeBadID, Err: fmt.Errorf("--ref-sha %s is not a full object name in lowercase hex", lock.ShowID(sha))}
		}
		if !slices.Contains(shas, sha) {
			shas = append(shas, sha)
		}
	}
	var members []lock.Ref
	if !o.DryRun {
		var err error
		// Claim ref names that differ only in case, which this clone's refs
		// cannot all hold, are listed from the remote instead (bops-tmon):
		// the delete is a leased push and needs no local copy.
		if members, err = env.fetchClaimsSplit(ctx, &out.Warnings); err != nil {
			return out, fmt.Errorf("gc: claim refs could not be fetched, so nothing was deleted: %w", err)
		}
	}
	seen, err := env.Lock.Seen(ctx)
	if err != nil {
		return out, err
	}
	if !o.DryRun {
		// The remote's own list decides which refs exist and at which sha:
		// after a case collision the local copy may hold one of a pair under
		// the other's name (see withRemoteList). A list that fails leaves the
		// fetched copy, with a warning, and the delete's lease settles the rest.
		if listed, lerr := env.Lock.Listed(ctx); lerr != nil {
			out.Warnings = append(out.Warnings, "the remote's list of claim refs could not be read, so the fetched local copy is used as it is: "+lock.Scrub(lerr.Error()))
		} else {
			seen, _ = withRemoteList(seen, listed)
			if len(members) == 0 {
				if c := lock.Colliding(listed); len(c) > 0 {
					out.Warnings = append(out.Warnings, collisionWarning(c))
				}
			}
		}
	}
	gone := map[string]bool{} // ref names, unique on the remote
	var failures []error
	down := false // the remote failed every request: start no more deletes
	for _, sha := range shas {
		var hits []lock.Ref
		valid := ""
		for _, r := range seen {
			switch {
			case r.SHA != sha:
			case lock.ValidateID(r.ID) == nil:
				valid = r.ID
			default:
				hits = append(hits, r)
			}
		}
		if len(hits) == 0 {
			w := "--ref-sha " + sha + ": no claim ref whose name is not a valid bead id is at this sha, so nothing to delete"
			if o.DryRun {
				w += " (as of the last fetch of the claim refs; the real run fetches first)"
			}
			if valid != "" {
				w += "; the claim ref of " + valid + " is, and --ref-sha never deletes a valid bead id's ref (gc --only judges it)"
			}
			out.Warnings = append(out.Warnings, w)
			continue
		}
		sort.Slice(hits, func(a, b int) bool { return hits[a].ID < hits[b].ID })
		for _, r := range hits {
			g := env.gcRef(&gcCandidate{why: GCInvalid}, r, "")
			g.ID, g.SHA = lock.ShowID(r.ID), sha
			if o.DryRun {
				out.WouldDelete = append(out.WouldDelete, g)
				continue
			}
			if down {
				g.Detail = "not reached: the lock remote is unreachable or refused this machine; run gc again once it answers"
				out.Failed = append(out.Failed, g)
				continue
			}
			if ctx.Err() != nil { // each delete runs on its own clock: stop starting them
				g.Detail = gcNoTime
				out.Failed = append(out.Failed, g)
				continue
			}
			dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), gcDeleteClock)
			res, err := env.Lock.DeleteInvalid(dctx, r.ID, sha)
			dcancel()
			switch {
			case err != nil:
				g.Detail = "delete: " + lock.Scrub(err.Error())
				env.event("gc", lock.ShowID(r.ID), "ref_delete", OutcomeUnreachable, sha, err)
				failures = append(failures, fmt.Errorf("%s: %w", lock.ShowID(r.ID), err))
				out.Failed = append(out.Failed, g)
				down = lock.RemoteDown(lock.CodeOf(err))
			case res.Outcome != lock.Gone:
				g.Detail = "the ref moved to another sha since gc read it; run gc --dry-run again"
				env.event("gc", lock.ShowID(r.ID), "ref_delete", OutcomeLost, sha, nil)
				out.Failed = append(out.Failed, g)
			default:
				out.Warnings = append(out.Warnings, prefixed(lock.ShowID(r.ID), res.Warnings)...)
				env.event("gc", lock.ShowID(r.ID), "ref_delete", "deleted", sha, nil)
				out.Deleted = append(out.Deleted, g)
				gone[r.ID] = true
			}
		}
	}
	left := slices.DeleteFunc(slices.Clone(seen), func(r lock.Ref) bool { return gone[r.ID] })
	invalid := newCappedInvalidSet()
	validRefs(left, &out.Warnings, invalid)
	out.InvalidIDs, out.InvalidIDsTotal = invalid.list(), invalid.total()
	return out, errors.Join(failures...)
}

// gcResult is what gcOne did with one ref.
type gcResult int

const (
	gcDeleted gcResult = iota
	gcKept             // the re-check found it is no longer garbage
	gcLost             // not deleted, and not judged garbage now: the ref changed since gc read it, or the re-check could not finish
)

func (e *Env) gcRef(c *gcCandidate, r lock.Ref, detail string) GCRef {
	g := GCRef{ID: r.ID, Run: r.Run, Actor: r.Actor, State: r.State, Detail: detail,
		SameMachine: e.clonesRuns()[r.Run]}
	if c != nil {
		g.Why = c.why
		if c.unlabel {
			g.Label = labelLanding
		}
		if c.noRef {
			g.State = ""
		}
	}
	if !r.At.IsZero() {
		g.AgeMinutes = int(e.now().Sub(r.At).Minutes())
	}
	return g
}

// gcDeleteClock bounds one leased ref delete, after the re-check under the
// bead lock.
const gcDeleteClock = 60 * time.Second

// gcNoTime is the detail of a ref the command's time ran out before judging.
const gcNoTime = "not reached: the command's time ran out; run gc again"

// gcCheckWork reads reap's work evidence for c's bead, as reap reads it. It
// returns why to keep the ref when the bead shows work, or, when the evidence
// could not be judged (no branch listing, or the deadline cut a read short),
// why it is listed under failed instead; both are empty when the ref may go.
// The forge is asked only when nothing else shows work, and only when forge
// is set: a real run's first read leaves it to the re-check under the lock. A
// preview with too little time left for a forge search lists the ref under
// failed rather than keep it on a search the deadline cut short. An evidence
// read that fails keeps the ref, as in reap, saying so.
//
// For a closed bead only evidence that may be newer than its close counts
// (workEvidence's past, from the bead's last ledger change): a live hold, a
// branch carrying the bead's own id that does not point at a commit the
// ref's run landed, a comment created since, and on the forge an open merge
// request or one merged more than claimSkew after that change, its branch
// carrying the bead's own id or its title naming it. The closed bead's own landing (its landed
// refs, merge requests named on it, the merge that closed it, its branch
// left at the landed commit) stays on the ledger and the forge for good, and
// would keep the ref on every run.
func (e *Env) gcCheckWork(ctx context.Context, c *gcCandidate, w *gcWork, forge bool) (keep, unread string) {
	branches, err := w.listing(ctx, e)
	if err != nil {
		if ctx.Err() != nil {
			return "", gcNoTime
		}
		return "", gcUnread + "branches could not be listed, so its work could not be checked: " + lock.Scrub(err.Error())
	}
	w.checked = true
	known := &StaleClaim{issue: c.cur}
	if c.cur == nil { // not on the ledger: only holds, branches and the forge can show work
		known.issue, known.comments = &ledger.Issue{ID: c.ref.ID}, []bdComment{}
	}
	var past *closedFloor
	var since func() time.Time
	if c.why == GCClosed && c.cur != nil && !c.cur.UpdatedAt.IsZero() {
		past = &closedFloor{after: c.cur.UpdatedAt, run: c.ref.Run}
		// The merge that closed the bead may be stamped a little after the
		// close by a forge whose clock runs ahead: only a later one counts.
		since = func() time.Time { return past.after.Add(claimSkew) }
	}
	ev, cut := e.evidenceOrUnread(ctx, c.ref.ID, known, branches, true, past)
	if len(ev) == 0 && !cut && forge {
		if !w.fs.timeFor(ctx) {
			return "", gcNoTime
		}
		ev, cut = w.fs.evidence(ctx, c.ref.ID, since, past != nil)
	}
	switch {
	case cut:
		return "", gcNoTime
	case len(ev) == 1 && strings.HasPrefix(ev[0], gcUnread):
		return "its work evidence could not be read, so kept: " + strings.TrimPrefix(ev[0], gcUnread), ""
	case len(ev) > 0:
		return "the bead shows work, so the ref may be a claim whose ledger write has not arrived: " + strings.Join(ev, "; "), ""
	}
	return "", ""
}

// gcJudge decides what gc does with ref r. It returns a candidate to delete,
// or a reason to keep r that a person should see, or neither for a ref that
// is simply in use (a claim, or a landing waiting on sweep). orphan says
// stale listed r as an orphan or as parked; read is the bead stale read to
// tell which, or nil, so it is not read twice.
func (e *Env) gcJudge(ctx context.Context, r lock.Ref, orphan bool, read *ledger.Issue) (*gcCandidate, string) {
	// Stale judged the ref it read; the one read here may be newer. Only an
	// old held ref can be an orphan, so a fresh claim is never taken for one.
	orphan = orphan && e.oldHeld(r)
	if why := e.heldHere(r.ID); why != "" {
		return nil, why
	}
	cur, err := read, error(nil)
	if cur == nil {
		cur, err = e.show(ctx, r.ID)
	}
	switch {
	case err != nil && orphan && beadMissing(err):
		return &gcCandidate{ref: r, why: GCOrphan, note: "bead not on the ledger", work: true}, ""
	case err != nil && beadMissing(err):
		return nil, "bead not on the ledger, and the ref is not an orphan stale lists (a landing ref, or younger than stale_minutes)"
	case err != nil:
		return nil, gcUnread + lock.Scrub(err.Error())
	}
	c, keep := e.gcVerdict(cur, r, orphan)
	if c != nil && (c.why == GCReopened || c.why == GCLanded || c.unlabel) {
		keep, err := e.gcDoneShown(ctx, r)
		switch {
		case c.why == GCClosed && (err != nil || keep != ""):
			// The closed bead's ref goes all the same; the label only by
			// the rule for a bead with no ref, as the next gc would judge it.
			c.unlabel, c.note = e.gcClosedLabel(ctx, cur, err)
		case err != nil:
			return nil, gcUnread + lock.Scrub(err.Error())
		case keep != "":
			return nil, keep
		}
	}
	return c, keep
}

// gcClosedLabel decides bops:landing on a closed bead whose landing ref gc
// deletes though the comments do not show the ref's run's done release (or
// could not be read: err): the label comes off when the bead's last
// bops:released is a done one, as gcLabelled judges a bead with the label
// and no ref, which the bead is once the ref is gone. Otherwise it stays,
// and the note says why; a closed bead's label is never a live landing, so
// neither keeps the ref.
func (e *Env) gcClosedLabel(ctx context.Context, cur *ledger.Issue, err error) (bool, string) {
	if err == nil {
		var keep string
		if _, keep, err = e.gcLastDone(ctx, cur); err == nil && keep == "" {
			return true, ""
		}
	}
	if err != nil {
		return false, "bops:landing stays on the bead: its comments could not be read: " + lock.Scrub(err.Error())
	}
	return false, "bops:landing stays on the bead: its comments show no release --reason done by the ref's run (with an op=) since the ref was written, and its last release is not a done one with an op="
}

// gcUnread begins the detail of a ref whose bead could not be read.
const gcUnread = "unread: "

// oldHeld reports whether r is held and older than stale_minutes, as stale
// requires of an orphan.
func (e *Env) oldHeld(r lock.Ref) bool {
	return r.State == lock.StateHeld && !r.At.IsZero() && !r.At.After(e.now().Add(-e.staleAfter()))
}

// heldHere says which run of this clone holds id, or "".
func (e *Env) heldHere(id string) string {
	for _, h := range e.holds() {
		if h.ID == id {
			return "held by run " + orDash(ShowRun(h.Run)) + " of this clone: release it or run bops sync from that checkout"
		}
	}
	return ""
}

// gcSkew allows for clocks that differ between the machine that claimed and
// the one that closed: a closed bead's young ref within this of its last
// ledger change is kept, as a claim may be.
const gcSkew = 15 * time.Minute

// gcVerdict is gcJudge's rule for a bead it could read.
func (e *Env) gcVerdict(cur *ledger.Issue, r lock.Ref, orphan bool) (*gcCandidate, string) {
	if cur.Status == "closed" {
		cutoff := e.now().Add(-e.staleAfter())
		switch {
		case r.At.IsZero():
			return nil, "the bead is closed, but the ref's at is unreadable; check it by hand (PROCESS.md, an orphan ref)"
		case r.At.After(cutoff) && r.At.After(cur.UpdatedAt.Add(-gcSkew)):
			return nil, "the bead is closed, but the ref was written after its last ledger change: a claim whose ledger write may be pending"
		}
		// A ref newer than the bead's last ledger change may be the claim of
		// a reopened bead whose ledger write has not arrived, however old.
		// No skew margin here: a closed bead's landing leaves evidence (its
		// MR, its branch) for good, so a ref written shortly before a plain
		// bd close would be kept for ever; the young-ref rule above covers
		// skew while the ref is younger than stale_minutes.
		return &gcCandidate{ref: r, why: GCClosed, work: r.At.After(cur.UpdatedAt), cur: cur,
			unlabel: r.State == lock.StateLanding && cur.HasLabel(labelLanding)}, ""
	}
	if r.State == lock.StateLanding && cur.Status != "in_progress" {
		if cur.HasLabel(labelLanding) {
			// Closed by hand and reopened with the label on it, or parked:
			// no sweep reads it, so the label and the ref go once
			// gcDoneShown finds the done release that wrote the label.
			return &gcCandidate{ref: r, why: GCLanded, cur: cur, unlabel: true}, ""
		}
		// Reopened after a hand close: the release display was written
		// without bops:landing, or someone took it off. gcDoneShown checks
		// that display is there before the ref goes.
		return &gcCandidate{ref: r, why: GCReopened, cur: cur}, ""
	}
	if !orphan {
		return nil, ""
	}
	switch {
	case parkedClaim(cur, r):
		return nil, "the bead is " + cur.Status + " but still carries this ref's run label: a parked claim, released by its holder"
	case cur.Status == "in_progress" && holdsClaim(cur, r):
		return nil, "" // claimed since stale read the ledger
	case holdsClaim(cur, r) && (cur.UpdatedAt.IsZero() || cur.UpdatedAt.After(e.now().Add(gcSkew))):
		return nil, "the bead is " + cur.Status + " and still carries this ref's claim (its run label or assignee), but its updated_at is unreadable or ahead of this clock; check it by hand (PROCESS.md, an orphan ref)"
	case holdsClaim(cur, r) && cur.UpdatedAt.After(e.now().Add(-e.staleAfter()-gcSkew)):
		// Not parked, but changed within stale_minutes (a parked bead set
		// open, say): the ref is old by design, so its age says nothing, and
		// its holder's sync may yet show the bead in progress again. gcSkew
		// allows for a holder whose clock runs behind.
		return nil, "the bead is " + cur.Status + " and still carries this ref's claim (its run label or assignee), and changed within stale_minutes: its holder's sync may show it in progress again; gc judges it once the bead has been quiet that long"
	}
	c := &gcCandidate{ref: r, why: GCOrphan, work: true, cur: cur}
	c.runLabel, c.assignee = orphanDisplay(cur, r)
	c.keptAssignee = keepsAssignee(cur, r)
	return c, ""
}

// keepsAssignee reports whether cur, an orphan's bead that is not in
// progress, carries ref r's actor as assignee that gc keeps, as the bead
// has no run: label of r's run (orphanDisplay).
func keepsAssignee(cur *ledger.Issue, r lock.Ref) bool {
	_, assignee := orphanDisplay(cur, r)
	return cur != nil && cur.Status != "in_progress" && assignee == "" && r.Actor != "" && cur.Assignee == r.Actor
}

// gcKeptAssignee is the detail of an entry whose bead keeps the ref's actor
// as assignee: gc deletes the ref, and nothing lists the bead afterwards, so
// a person decides whether it is a hand assignment or a leftover claim.
func gcKeptAssignee(id string) string {
	return "the bead keeps its assignee, the ref's actor, as no run: label on it names the ref's run: it may be a hand assignment; if it is a leftover claim and the bead is still not in progress, clear it with bd update " + lock.ShowID(id) + " --assignee '' (PROCESS.md, List what is stuck)"
}

// withDetail adds more to an entry's detail.
func withDetail(detail, more string) string {
	if detail == "" {
		return more
	}
	return detail + "; " + more
}

// orphanDisplay returns what of ref r's claim display gc takes off cur, an
// orphan's bead, with the ref: r's run: label, and r's actor as assignee
// only when the bead carries that label too, since once r is gone nothing
// holds the bead for that run and a plain claim would refuse it. r's actor
// as assignee without the label is not shown to be the run's claim: it may
// be a hand assignment (a person who assigned a blocked bead to themselves
// while an old ref of theirs lingers), so it stays. A bead in progress is
// left alone (its display, if it matched r, would have kept the ref), and so
// is an assignee who is someone else.
func orphanDisplay(cur *ledger.Issue, r lock.Ref) (runLabel, assignee string) {
	if cur == nil || cur.Status == "in_progress" || r.Run == "" || !cur.HasLabel("run:"+r.Run) {
		return "", ""
	}
	runLabel = "run:" + r.Run
	if r.Actor != "" && cur.Assignee == r.Actor {
		assignee = r.Actor
	}
	return runLabel, assignee
}

// gcDoneShown reads the comments of the bead of r, a landing ref gcVerdict
// judged reopened, and returns why to keep r unless they show the
// bops:released reason=done of r's run, written no earlier than r (less
// gcSkew): the display its landing wrote, which a hand close and reopen
// leaves. An older one is an earlier landing's by the same run. Without it,
// the landing's ledger write may not have reached this ledger (the bead
// reads open as its claim never did), and the ref may be live.
//
// Only a release as bops writes it, with its op=, counts, as for gcLastDone
// and runClaimedAt: a bare comment, typed by hand, would delete a reopened or
// parked bead's landing ref and take bops:landing off. This checks the form,
// not who wrote it: ledger writers are trusted (SPEC §3.0). bops before op ids
// (v0.5.1 and earlier) wrote its done release without one, so such a
// landing's ref is kept as unshown, for a person to check and delete by hand.
func (e *Env) gcDoneShown(ctx context.Context, r lock.Ref) (string, error) {
	cs, err := e.comments(ctx, r.ID)
	if err != nil {
		return "", err
	}
	for _, c := range cs {
		// Written after the ref went landing, so one older than the ref (less
		// skew) is an earlier landing's by the same run, not this one's.
		if c.CreatedAt.IsZero() || r.At.IsZero() || c.CreatedAt.Before(r.At.Add(-gcSkew)) {
			continue
		}
		if k, f := eventFields(c.Text); k == evReleased && f["reason"] == "done" && f["op"] != "" && r.Run != "" && f["run"] == r.Run {
			return "", nil
		}
	}
	return "the bead is not in progress, but shows no release --reason done by the ref's run (with an op=) since the ref was written: a landing whose ledger write may be pending, or one by a bops before op ids; check it by hand (PROCESS.md, an orphan ref)", nil
}

// holdsClaim reports whether cur carries ref r's claim: r's run: label, or
// r's actor as its assignee.
func holdsClaim(cur *ledger.Issue, r lock.Ref) bool {
	return (r.Run != "" && cur.HasLabel("run:"+r.Run)) || (cur.Assignee != "" && cur.Assignee == r.Actor)
}

// parkedStatus reports whether status is one a person parks a held bead
// in: blocked or deferred. sync's display repair leaves such a status as it
// is, and parkedClaim counts only these.
func parkedStatus(status string) bool {
	return status == "blocked" || status == "deferred"
}

// parkedClaim reports whether cur, blocked or deferred, still carries ref
// r's run: label: a held bead a person parked. It is still held, released by
// its holder, though it is outside the in-progress list stale and status read
// claims from. gc keeps its ref, and stale and status list it as parked, not
// as an orphan, by this one rule. Only the run: label counts: the ref's actor
// as assignee alone does not show that the run that wrote the ref still
// holds the bead, so such a bead is an orphan like one in any other status
// (open, say, after a plain bd close and reopen), which gc deletes only after
// its work-evidence checks, keeping that assignee (orphanDisplay).
func parkedClaim(cur *ledger.Issue, r lock.Ref) bool {
	return parkedStatus(cur.Status) && r.Run != "" && cur.HasLabel("run:"+r.Run)
}

// bdNoIssue is bd's --json error for an id with no bead (bd 1.3.x and the
// 2.0 envelope alike); bdx puts it in the error text.
const bdNoIssue = "no issues found matching the provided IDs"

// beadMissing reports whether a bd show error says the bead does not exist.
// Only bd's own wording counts: bd missing from PATH, or a database or remote
// "not found", must never pass for a missing bead and free its ref.
func beadMissing(err error) bool {
	return !errors.Is(err, bdx.ErrNotFound) && strings.Contains(err.Error(), bdNoIssue)
}

// gcOne deletes c's ref under the bead's lock, after reading the bead, this
// clone's holds and, where gcVerdict asks for it, the bead's work evidence
// again, on a fresh branch listing. It reports kept when the re-check found
// the ref is no longer garbage, with why in g.Detail.
func (e *Env) gcOne(ctx context.Context, c gcCandidate, g *GCRef, warnings *[]string, w *gcWork) (gcResult, error) {
	id := c.ref.ID
	unlock, err := e.lockBead(ctx, "gc", id, warnings, 0) // a busy bead waits for the next gc
	if err != nil {
		g.Detail = lock.Scrub(err.Error())
		if lock.CodeOf(err) == lock.CodeContention {
			e.event("gc", id, "bead_lock", eventDeferred, "", nil)
		}
		return gcLost, err
	}
	defer unlock()
	if why := e.heldHere(id); why != "" {
		g.Detail = why
		return gcKept, nil
	}
	if c.noRef {
		return e.gcUnlabelOne(ctx, c, g)
	}
	cur, err := e.show(ctx, id)
	again := &gcCandidate{ref: c.ref, why: GCOrphan, work: true} // still missing, still an orphan
	switch {
	case err != nil && c.why == GCOrphan && beadMissing(err):
	case err != nil:
		g.Detail = "re-read: " + lock.Scrub(err.Error())
		return gcLost, err
	default:
		var keep string
		if again, keep = e.gcVerdict(cur, c.ref, c.why == GCOrphan); again == nil {
			if keep == "" {
				keep = "changed since gc read it: now " + cur.Status
				if cur.Status == "in_progress" {
					keep += ", claimed by this ref's run or actor"
				}
			}
			g.Detail = keep
			e.event("gc", id, "ledger_changed", eventDeferred, c.ref.SHA, nil)
			return gcKept, nil
		}
		// A closed bead reopened since is deleted as reopened; the label is
		// set once it is off.
		g.Why, g.Label = again.why, ""
		if again.why == GCReopened || again.why == GCLanded || again.unlabel {
			keep, err := e.gcDoneShown(ctx, c.ref)
			switch {
			case again.why == GCClosed && (err != nil || keep != ""):
				again.unlabel, g.Detail = e.gcClosedLabel(ctx, cur, err)
			case err != nil:
				g.Detail = "re-read: " + lock.Scrub(err.Error())
				return gcLost, err
			case keep != "":
				g.Detail = keep
				e.event("gc", id, "ledger_changed", eventDeferred, c.ref.SHA, nil)
				return gcKept, nil
			}
		}
	}
	if again.work {
		// The branches, and the forge's newest merge requests, are listed
		// afresh: one pushed or opened since the first read keeps the ref.
		w.listed = false
		w.fs.fresh()
		keep, unread := e.gcCheckWork(ctx, again, w, true)
		switch {
		case unread != "":
			g.Detail = "re-check: " + unread
			if strings.HasPrefix(unread, gcUnread) {
				return gcLost, errors.New(unread)
			}
			return gcLost, nil
		case keep != "":
			g.Detail = keep
			e.event("gc", id, "work_evidence", eventDeferred, c.ref.SHA, nil)
			return gcKept, nil
		}
	}
	// The delete runs on its own clock: the re-check may have used what was
	// left of the command's, and a push cut partway leaves its outcome unknown.
	dctx, dcancel := context.WithTimeout(context.WithoutCancel(ctx), gcDeleteClock)
	defer dcancel()
	res, err := e.Lock.Delete(dctx, id, c.ref.SHA)
	if err != nil {
		g.Detail = "delete: " + lock.Scrub(err.Error())
		e.event("gc", id, "ref_delete", OutcomeUnreachable, c.ref.SHA, err)
		return gcLost, err
	}
	*warnings = append(*warnings, prefixed(lock.ShowID(id), res.Warnings)...)
	if res.Outcome != lock.Gone {
		g.Detail = "the ref changed since gc read it; run gc --dry-run again"
		e.event("gc", id, "ref_delete", OutcomeLost, c.ref.SHA, nil)
		return gcLost, nil
	}
	e.event("gc", id, "ref_delete", "deleted", c.ref.SHA, nil)
	if again.unlabel {
		if err := e.gcUnlabel(dctx, id, c.ref.SHA); err != nil { // the ref is gone: finish on the delete's clock
			g.Detail = "the ref is deleted, but bops:landing stayed on the bead; run gc again: " + lock.Scrub(err.Error())
			return gcLost, err
		}
		g.Label = labelLanding
	}
	kept := again.keptAssignee
	if again.runLabel != "" || again.assignee != "" {
		run, who, keeps, err := e.gcUnclaim(dctx, id, c.ref)
		// keeps: the run: label came off since the read under the lock.
		kept = kept || keeps
		if err != nil && run == "" && who == "" { // the read failed: name what the read under the lock found
			run, who = again.runLabel, again.assignee
		}
		g.RunLabel, g.Assignee = run, who
		if err != nil {
			// The ref is gone, so no later gc finds the bead: the entry names
			// what stayed (run_label, assignee) for a person to clear.
			g.Detail = "the ref is deleted, but the claim display its run_label and assignee name stayed on the bead, and no later gc will find it: take them off by hand with bd update (PROCESS.md, List what is stuck): " + lock.Scrub(err.Error())
			return gcLost, err
		}
	}
	if kept {
		g.Detail = withDetail(g.Detail, gcKeptAssignee(id))
	}
	return gcDeleted, nil
}

// gcUnclaim takes the claim display of ref r, whose orphan ref gc deleted,
// off its bead on this machine's ledger: r's run: label and, with it, the
// assignee when it is r's actor (orphanDisplay). Still under the bead's
// lock, it reads the bead once more first, since the re-check and the delete
// take time and a plain bd claim takes no bops lock: a bead claimed
// meanwhile (in progress), assigned to someone else, or whose run: label
// came off meanwhile keeps its display, and a bead deleted since needs
// nothing. It returns what it took off, and kept when its read finds the
// ref's actor as an assignee gc keeps (keepsAssignee); when the write fails,
// what it meant to; when the read fails, nothing, and gcOne names what its
// own read under the lock found. GC pushes the ledger once its deletes are
// done. A plain bd claim between that read and the write, by the same actor
// on this clone, would lose its assignee (not its run: label): a window of
// one bd call, accepted as gc's lease does not cover the ledger.
// So would one on another machine whose ledger write meets gc's ledger push
// (Dolt merges cell by cell: in_progress, with gc's empty assignee), which
// is why only a bead still carrying the ref's run: label is touched.
func (e *Env) gcUnclaim(ctx context.Context, id string, r lock.Ref) (runLabel, assignee string, kept bool, err error) {
	cur, err := e.show(ctx, id)
	switch {
	case err != nil && beadMissing(err): // deleted since: nothing left to clear
		e.event("gc", id, "unclaim", eventDeferred, r.SHA, nil)
		return "", "", false, nil
	case err != nil:
		return "", "", false, err
	}
	runLabel, assignee = orphanDisplay(cur, r)
	if runLabel == "" && assignee == "" {
		e.event("gc", id, "unclaim", eventDeferred, r.SHA, nil)
		return "", "", keepsAssignee(cur, r), nil
	}
	args := []string{"update", id}
	if assignee != "" {
		args = append(args, "--assignee", "")
	}
	if runLabel != "" {
		args = append(args, "--remove-label", csvField(runLabel))
	}
	if _, err := e.BD.Run(ctx, args...); err != nil {
		e.event("gc", id, "unclaim", "failed", r.SHA, err)
		return runLabel, assignee, false, err
	}
	e.event("gc", id, "unclaim", "cleared", r.SHA, nil)
	return runLabel, assignee, false, nil
}

// gcUnlabel takes bops:landing off bead id on this machine's ledger; GC
// pushes the ledger once its deletes are done.
func (e *Env) gcUnlabel(ctx context.Context, id, sha string) error {
	if _, err := e.BD.Run(ctx, "label", "remove", id, labelLanding); err != nil {
		e.event("gc", id, "label_remove", "failed", sha, err)
		return err
	}
	e.event("gc", id, "label_remove", "removed", sha, nil)
	return nil
}

// gcLabelled finds the beads gc's ref pass never sees: not in progress,
// carrying bops:landing, with no claim ref (seen, as gc read the refs). A
// sweep on another machine closed the bead and deleted its ref, and then a
// done release's display, written here before the close but pushed after it,
// merged bops:landing back in; or a hand close merged under a pushed display
// and the closed bead's ref is gone since. No sweep reads such a bead, as it
// is not in progress. One whose last bops:released comment is a release
// --reason done is a candidate to take the label off (why landed, no state);
// one whose last is not, or that has none, is listed under kept, and one
// whose comments cannot be read under failed. A bead a hold of this clone
// names is kept: that release is still this clone's to finish. The listing
// is bd list --label bops:landing --all; a listing that fails is a warning,
// and the refs are judged all the same.
func (e *Env) gcLabelled(ctx context.Context, seen []lock.Ref, only []string, dryRun bool, invalid *invalidSet, out *GCOut) []gcCandidate {
	raw, err := e.BD.Run(ctx, "list", "--label", labelLanding, "--all", "--limit", "0", "--json")
	var issues []ledger.Issue
	if err == nil {
		issues, err = ledger.DecodeIssues(raw)
	}
	if err != nil {
		why := "beads carrying bops:landing could not be listed, so none had it taken off: " + lock.Scrub(err.Error())
		out.Warnings = append(out.Warnings, why)
		for _, id := range only { // named, and maybe such a bead: not judged, so never quietly done
			if !slices.ContainsFunc(seen, func(r lock.Ref) bool { return r.ID == id }) {
				out.Failed = append(out.Failed, GCRef{ID: id, Detail: why})
			}
		}
		return nil
	}
	var cands []gcCandidate
	for k := range issues {
		cur := &issues[k]
		if cur.Status == "in_progress" || !cur.HasLabel(labelLanding) ||
			slices.ContainsFunc(seen, func(r lock.Ref) bool { return r.ID == cur.ID }) ||
			(len(only) > 0 && !slices.Contains(only, cur.ID)) {
			continue
		}
		if lock.ValidateID(cur.ID) != nil {
			invalid.add(&out.Warnings, cur.ID, SeenLedger)
			continue
		}
		ref := lock.Ref{ID: cur.ID}
		c := gcCandidate{ref: ref, why: GCLanded, cur: cur, unlabel: true, noRef: true}
		keep := e.heldHere(cur.ID)
		if keep == "" {
			if ctx.Err() != nil {
				out.Failed = append(out.Failed, e.gcRef(&c, ref, gcNoTime))
				continue
			}
			var run string
			run, keep, err = e.gcLastDone(ctx, cur)
			if err != nil {
				out.Failed = append(out.Failed, e.gcRef(&c, ref, gcUnread+lock.Scrub(err.Error())))
				continue
			}
			c.ref.Run = run
		}
		if keep != "" {
			out.Kept = append(out.Kept, e.gcRef(&c, c.ref, keep))
			if slices.Contains(only, cur.ID) && !dryRun {
				out.namedKept++
			}
			continue
		}
		cands = append(cands, c)
	}
	return cands
}

// gcLastDone reads cur's comments and returns the run of its last
// bops:released comment when that is a release --reason done, the release
// whose display wrote bops:landing, or else why gc leaves the label.
func (e *Env) gcLastDone(ctx context.Context, cur *ledger.Issue) (run, keep string, err error) {
	cs, err := e.comments(ctx, cur.ID)
	if err != nil {
		return "", "", err
	}
	reason, at := "", time.Time{}
	for _, c := range cs {
		// The newest by created_at: a Dolt merge of several clones' comments
		// need not list them in time order. Equal times keep list order.
		if k, f := eventFields(c.Text); k == evReleased && f["op"] != "" && !c.CreatedAt.Before(at) {
			run, reason, at = f["run"], f["reason"], c.CreatedAt
		}
	}
	if reason == "done" && run != "" {
		return run, "", nil
	}
	return "", "the bead is " + cur.Status + " and carries bops:landing with no claim ref, but its last bops release is not --reason done, so gc leaves the label; take it off by hand (bd label remove) once no landing is pending", nil
}

// gcUnlabelOne is gcOne for a bead carrying bops:landing with no claim ref:
// under the bead's lock it reads the bead and its comments again, and the
// claim ref from the remote, and takes the label off only while the bead is
// still not in progress, still carries it, its last bops release is still a
// release --reason done, and still no claim ref names it.
func (e *Env) gcUnlabelOne(ctx context.Context, c gcCandidate, g *GCRef) (gcResult, error) {
	id := c.ref.ID
	g.Label = ""
	cur, err := e.show(ctx, id)
	if err != nil {
		g.Detail = "re-read: " + lock.Scrub(err.Error())
		return gcLost, err
	}
	if cur.Status == "in_progress" || !cur.HasLabel(labelLanding) {
		g.Detail = "changed since gc read it: now " + cur.Status
		if !cur.HasLabel(labelLanding) {
			g.Detail += ", without bops:landing"
		}
		e.event("gc", id, "ledger_changed", eventDeferred, "", nil)
		return gcKept, nil
	}
	run, keep, err := e.gcLastDone(ctx, cur)
	switch {
	case err != nil:
		g.Detail = "re-read: " + lock.Scrub(err.Error())
		return gcLost, err
	case keep != "":
		g.Detail = keep
		e.event("gc", id, "ledger_changed", eventDeferred, "", nil)
		return gcKept, nil
	}
	g.Run = run
	if _, found, err := e.Lock.Live(ctx, id); err != nil {
		g.Detail = "re-read the claim ref: " + lock.Scrub(err.Error())
		return gcLost, err
	} else if found {
		g.Detail = "a claim ref names the bead since gc read the refs; run gc --dry-run again"
		e.event("gc", id, "ref_changed", eventDeferred, "", nil)
		return gcKept, nil
	}
	if err := e.gcUnlabel(ctx, id, ""); err != nil {
		g.Detail = "label remove: " + lock.Scrub(err.Error())
		return gcLost, err
	}
	g.Label = labelLanding
	return gcDeleted, nil
}

func prefixed(id string, ws []string) []string {
	out := make([]string, 0, len(ws))
	for _, w := range ws {
		out = append(out, id+": "+w)
	}
	return out
}
