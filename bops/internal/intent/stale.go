package intent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/bdx"
	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// StaleOpts are the arguments of `stale`.
type StaleOpts struct {
	OlderThan   time.Duration // idle longer than this is stale; zero means env.StaleAfter
	AllMachines bool          // false hides claims made on other machines
	// claimsOnly skips reading the beads of old held refs with no
	// in-progress claim (reap, which judges claims only): those refs are all
	// listed under orphans, none under parked.
	claimsOnly bool
	// readClock, when not zero, bounds those reads on their own clock
	// (session-start, which must leave its budget to next): the refs not
	// read by then are listed under orphans, unread.
	readClock time.Duration
	// synced says the caller's sync has just fetched the claim refs
	// (session-start): the local copy is used without fetching it again.
	synced bool
	// only, when not empty, limits those reads to these ids (gc --only):
	// the other refs are listed under orphans, their beads not read (and
	// not marked unread, which means a read was due).
	only []string
}

// StaleClaim is a claim nobody has touched for longer than OlderThan.
type StaleClaim struct {
	ID string `json:"id"`
	// Run is the claim ref's run, or for a claim with no ref the run its
	// run: labels give (see ledgerRun), whatever order bd lists them in.
	// SameMachine is true when Run, or for a claim with no ref any of its
	// run: labels, is this clone's or was claimed on this machine.
	Run         string    `json:"run"`
	Actor       string    `json:"actor"`
	LastEventAt time.Time `json:"last_event_at"`
	AgeMinutes  int       `json:"age_minutes"`
	SameMachine bool      `json:"same_machine"`
	// Source says where the age came from: "ref" (the claim ref's at, which
	// note refreshes) or "ledger" (a claim with no ref: updated_at,
	// heartbeat_at or the newest bops: comment).
	Source string `json:"source"`
	// issue and comments are what Stale decoded for the claim (comments is
	// nil when it read none), so reap's first evidence read need not read
	// them again.
	issue    *ledger.Issue
	comments []bdComment
	// labels is ledgerRuns for a ledger-only claim, from those comments.
	labels struct {
		pin, largest string
		bad, set     bool
	}
}

// Orphan is a held claim ref with no matching claim on the ledger.
type Orphan struct {
	ID          string    `json:"id"`
	Run         string    `json:"run"`
	Actor       string    `json:"actor"`
	At          time.Time `json:"at"`
	AgeMinutes  int       `json:"age_minutes"`
	SameMachine bool      `json:"same_machine"`
	// Unread is true when its bead could not be read (a warning says why) or
	// was not read before the command's time ran out: it may be a parked
	// claim, so check it before deleting the ref.
	Unread bool `json:"unread"`
}

// Parked is a held claim ref, as old as an orphan, whose bead is outside the
// in-progress list but still carries the ref's run: label: a held bead a
// person parked as blocked or deferred (its actor as assignee alone does not
// count). It is still
// held, released by its holder, so gc keeps its ref (see parkedClaim).
type Parked struct {
	ID          string    `json:"id"`
	Status      string    `json:"status"` // the bead's status: blocked or deferred
	Run         string    `json:"run"`
	Actor       string    `json:"actor"`
	At          time.Time `json:"at"`
	AgeMinutes  int       `json:"age_minutes"`
	SameMachine bool      `json:"same_machine"`
}

// StaleOut is the `stale` output.
type StaleOut struct {
	Stale    []StaleClaim `json:"stale"`
	Orphans  []Orphan     `json:"orphans"`
	Parked   []Parked     `json:"parked"`
	Warnings []string     `json:"warnings"`
	// InvalidIDs lists the claim refs and in-progress beads left out because
	// their id is not a valid bead id, up to InvalidIDsMax of each. They never
	// change the exit status.
	InvalidIDs []InvalidID `json:"invalid_ids"`
	// InvalidIDsTotal counts them all, listed or not.
	InvalidIDsTotal int `json:"invalid_ids_total"`
	invalid         *invalidSet
	// beads is each bead parkedRefs read, by id, with the sha of the ref it
	// was read for, so gc's first judgement of that same ref need not read
	// it again.
	beads map[string]parkedRead
}

// Where an invalid id was seen.
const (
	SeenRef    = "ref"    // a claim ref
	SeenLedger = "ledger" // an in-progress bead
	SeenHold   = "hold"   // a hold in this clone's run state (sync's, skipped)
)

// InvalidID is a claim ref, in-progress bead or run-state hold whose id is not
// a valid bead id, so stale, gc, reap and sweep left it out, and sync skipped
// the hold (see InvalidIDReason).
type InvalidID struct {
	ID   string   `json:"id"`   // as lock.ShowID shows it, never raw
	Seen []string `json:"seen"` // SeenRef, SeenLedger, SeenHold, or several
	// SHA is the claim ref's object name when it was seen as a ref: what
	// bops gc --ref-sha takes to delete it without naming it.
	SHA string `json:"sha,omitempty"`
}

// IDList is a result's list of bead ids, read from the ledger or from ref
// names, so an entry may fail lock.ValidateID. JSON keeps each entry as it
// is; the text output shows each through lock.ShowID, so the list, which has
// the --only shape, never offers such an id to paste as a bare token.
type IDList []string

// OnlyList is a result's list of --only entries, each a bead id or
// <id>@<sha>. JSON keeps each entry as it is; the text output shows each
// through ShowOnlyEntry.
type OnlyList []string

// ShowOnlyEntry is one OnlyList entry as a terminal shows it: an <id>@<sha>
// entry with a valid id and a lowercase hex sha as it is, anything else
// through lock.ShowID (a valid id is itself, an invalid one escaped). Only an
// OnlyList takes the <id>@<sha> form: in an IDList such an entry is an
// invalid id, shown escaped.
func ShowOnlyEntry(s string) string {
	if id, sha, ok := strings.Cut(s, "@"); ok && lock.ValidateID(id) == nil && hexSHA.MatchString(sha) {
		return s
	}
	return lock.ShowID(s)
}

// InvalidIDsMax is how many invalid ids of each kind (claim refs, in-progress
// beads) invalid_ids lists and warns about, one warning each. Anyone with
// push access can create claim refs, so a junk ref per bead could otherwise
// grow every stale, status, reap and gc output without bound; each kind has
// its own cap so junk refs cannot crowd out the beads. sweep, which reads
// only beads, caps them too, so every invalid_ids reads alike. invalid_ids_total
// still counts them all, and one more warning (InvalidIDsCapped) says the
// list is cut.
const InvalidIDsMax = 20

// InvalidIDsCapped is the warning added when more than InvalidIDsMax ids of
// one kind are invalid. Its counts are InvalidIDsMax (a test holds them equal).
const InvalidIDsCapped = "more than 20 claim refs, or more than 20 in-progress beads, have an invalid id: invalid_ids and these warnings name the first 20 of each kind, and invalid_ids_total counts them all; git ls-remote <lock remote> refs/bops/claims/* lists every claim ref and bd list --status in_progress --limit 0 every in-progress bead"

// invalidSet collects invalid ids once each, keyed by the raw id, and warns
// once for each, listing and warning about the first InvalidIDsMax first seen
// as a ref and the first InvalidIDsMax first seen on the ledger.
type invalidSet struct {
	ids    []InvalidID
	at     map[string]int      // raw id to its index in ids
	past   map[string][]string // raw id past the cap to where it was seen
	listed map[string]int      // listed ids by the kind they were listed under
	capped bool
}

// newCappedInvalidSet lists InvalidIDsMax ids of each kind, as stale, status,
// reap, gc and sweep do. There is no uncapped set: every output that lists
// invalid ids reads data someone else can grow.
func newCappedInvalidSet() *invalidSet {
	return &invalidSet{ids: []InvalidID{}, at: map[string]int{}, past: map[string][]string{}, listed: map[string]int{}}
}

// add records that id, not a valid bead id, was seen where, and warns the
// first time it lists id. An id is listed under the first kind it is seen as
// that has room, so a bead whose id a junk ref past the refs' cap also names
// is still listed with the beads. Past InvalidIDsMax ids of a kind it only counts a new
// one, and warns InvalidIDsCapped once.
func (s *invalidSet) add(warnings *[]string, id, where string) {
	s.addWarned(warnings, id, where, lock.ShowID(id)+": "+InvalidIDReason)
}

// addWarned is add with the warning it gives a newly listed id: warn.
func (s *invalidSet) addWarned(warnings *[]string, id, where, warn string) {
	if k, ok := s.at[id]; ok {
		if !slices.Contains(s.ids[k].Seen, where) {
			s.ids[k].Seen = append(s.ids[k].Seen, where)
		}
		return
	}
	seen := s.past[id]
	if !slices.Contains(seen, where) {
		seen = append(seen, where)
	}
	if s.listed[where] >= InvalidIDsMax {
		s.past[id] = seen
		if !s.capped {
			s.capped = true
			*warnings = append(*warnings, InvalidIDsCapped)
		}
		return
	}
	delete(s.past, id)
	s.listed[where]++
	s.at[id] = len(s.ids)
	s.ids = append(s.ids, InvalidID{ID: lock.ShowID(id), Seen: seen})
	*warnings = append(*warnings, warn)
}

// list is the ids, sorted, for output.
func (s *invalidSet) list() []InvalidID {
	out := slices.Clone(s.ids)
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out
}

// total is how many distinct invalid ids were seen, listed or not.
func (s *invalidSet) total() int { return len(s.at) + len(s.past) }

// Stale lists claims idle for longer than o.OlderThan, and held refs whose
// bead shows no claim on the ledger. It reads the live refs when it can and
// the copy from the last sync when it cannot, and it never writes.
//
// Age comes from the claim ref's `at` when there is a ref, because that is
// what claim --force measures and note refreshes. A claim with no ref (raw
// bd, or made before the lock) is aged from the latest of updated_at,
// heartbeat_at and its newest bops: comment. A landing ref is waiting on a
// PR and is neither stale nor an orphan. A ref whose `at` is unreadable or in
// the future is never stale, matching claim --force. The beads of the old
// held refs with no in-progress claim are read with bd show, showBatch to a
// call (parkedRefs): one whose blocked or deferred bead still carries the
// ref's run: label is listed under parked, not orphans, as gc keeps it; one
// whose bead is open, say, or carries only the ref's actor as assignee, is
// an orphan, and one whose bead was not read an orphan marked unread. A ref
// whose bead is in progress is never read: it is not parked.
//
// A claim or ref whose id is not a valid bead id is left out, with a warning,
// and listed under invalid_ids (see claimSnapshot and InvalidIDsMax): no
// comments are read for it.
func Stale(ctx context.Context, env *Env, o StaleOpts) (*StaleOut, error) {
	if o.OlderThan == 0 {
		o.OlderThan = env.staleAfter()
	}
	out := &StaleOut{Stale: []StaleClaim{}, Orphans: []Orphan{}, Parked: []Parked{}, Warnings: []string{}, invalid: newCappedInvalidSet()}
	machineFileWarning(&out.Warnings)
	refs, issues, _, err := env.claimSnapshot(ctx, &out.Warnings, out.invalid, o.synced)
	if err != nil {
		return nil, err
	}
	out.InvalidIDs, out.InvalidIDsTotal = out.invalid.list(), out.invalid.total()

	now := env.now()
	mine := env.clonesRuns()
	cutoff := now.Add(-o.OlderThan)
	claimed := map[string]*ledger.Issue{}

	for k := range issues {
		i := &issues[k]
		runs := i.LabelsWithPrefix("run:")
		if i.Assignee == "" && len(runs) == 0 {
			continue // no claim on the ledger; a held ref here is an orphan, below
		}
		claimed[i.ID] = i
		c := StaleClaim{ID: i.ID, Actor: i.Assignee, issue: i}
		if len(runs) > 0 {
			c.Run = ledgerRun(i, nil, now) // the same in any label order; a ledger-only claim's is set again below, with its comments
		}
		var comments []bdComment
		if r, ok := refs[i.ID]; ok {
			if r.State != lock.StateHeld || r.At.IsZero() {
				continue // a future at is newer than the cutoff, so never stale either
			}
			c.Run, c.Actor, c.LastEventAt, c.Source = r.Run, r.Actor, r.At, "ref"
		} else {
			c.LastEventAt, c.Source = ledgerActivity(i, nil), "ledger"
			if c.LastEventAt.After(cutoff) {
				continue // already fresh; a comment can only make it fresher
			}
			if comments, err = env.comments(ctx, i.ID); err != nil {
				return nil, err
			}
			c.LastEventAt = ledgerActivity(i, comments)
			if len(runs) > 0 {
				// With the comments read, the run a bops:claimed comment
				// names comes first (see ledgerRuns).
				c.labels.pin, c.labels.largest, c.labels.bad = ledgerRuns(i, comments, now)
				c.labels.set = true
				c.Run = ledgerRun(i, comments, now)
			}
		}
		if c.LastEventAt.After(cutoff) {
			continue
		}
		c.AgeMinutes = int(now.Sub(c.LastEventAt).Minutes())
		// A claim with a ref is judged by its ref's run; one with none by
		// every run: label, so the answer does not depend on which bd
		// lists first.
		judged := []string{c.Run}
		if c.Source == "ledger" {
			judged = runs
		}
		c.SameMachine = anyRunMine(judged, mine)
		if !c.SameMachine && hasRun(judged) {
			if comments == nil {
				if comments, err = env.comments(ctx, i.ID); err != nil {
					return nil, err
				}
			}
			c.SameMachine = claimedOnThisMachine(comments, judged, env.Run.Machine)
		}
		if c.SameMachine || o.AllMachines {
			c.comments = comments
			out.Stale = append(out.Stale, c)
		}
	}

	inProgress := make(map[string]bool, len(issues))
	for _, i := range issues {
		inProgress[i.ID] = true
	}
	ids := make([]string, 0, len(refs))
	for id := range refs {
		ids = append(ids, id)
	}
	sort.Strings(ids) // beads are read, and warned about, in a stable order
	type oldRef struct {
		r      lock.Ref
		orphan Orphan
		read   bool // its bead is read, to tell a parked claim from an orphan
	}
	var old []oldRef
	var toRead []lock.Ref
	for _, id := range ids {
		r := refs[id]
		if r.State != lock.StateHeld || r.At.IsZero() || r.At.After(cutoff) {
			continue // a young orphan is usually a claim whose ledger write is still pending
		}
		if i := claimed[r.ID]; i != nil && holdsClaim(i, r) {
			continue
		}
		orphan := Orphan{ID: r.ID, Run: r.Run, Actor: r.Actor, At: r.At,
			AgeMinutes: int(now.Sub(r.At).Minutes()), SameMachine: mine[r.Run]}
		if !orphan.SameMachine && !o.AllMachines {
			continue
		}
		read := !o.claimsOnly && !inProgress[r.ID] && (len(o.only) == 0 || slices.Contains(o.only, r.ID))
		if read {
			toRead = append(toRead, r)
		}
		old = append(old, oldRef{r: r, orphan: orphan, read: read})
	}
	readCtx := ctx
	if o.readClock > 0 {
		var cancel context.CancelFunc
		readCtx, cancel = context.WithTimeout(ctx, o.readClock)
		defer cancel()
	}
	reads := env.parkedRefs(readCtx, toRead)
	for _, k := range old {
		if k.read {
			if status := reads.status[k.r.ID]; status != "" {
				out.Parked = append(out.Parked, Parked{ID: k.r.ID, Status: status, Run: k.r.Run, Actor: k.r.Actor, At: k.r.At,
					AgeMinutes: k.orphan.AgeMinutes, SameMachine: k.orphan.SameMachine})
				continue
			}
			k.orphan.Unread = reads.unread[k.r.ID]
		}
		out.Orphans = append(out.Orphans, k.orphan)
	}
	reads.warn(&out.Warnings)
	out.beads = reads.beads
	sort.Slice(out.Stale, func(a, b int) bool { return out.Stale[a].ID < out.Stale[b].ID })
	return out, nil
}

// parkedRead is a bead parkedRefs read and the sha of the ref it judged.
type parkedRead struct {
	sha   string
	issue *ledger.Issue
}

// parkedReads is what parkedRefs read: the beads, the status of each
// parked claim among them, the reads that failed, which warn once, as
// status's failed comment reads do, and the reads the command's deadline
// stopped, which warn once more.
type parkedReads struct {
	beads   map[string]parkedRead
	status  map[string]string // a parked claim's bead status, by id
	unread  map[string]bool   // beads not read, failed or stopped: each may be a parked claim
	failed  int
	first   string // the first failure's warning
	timeout int    // reads not made: the command's deadline had passed
}

// parkedRefs reads the beads of refs, old held refs with no in-progress
// claim by their run or actor, in a bounded number of bd calls (readBeads),
// and records each that is a parked claim (see parkedClaim). A bead bd says
// does not exist leaves its ref an orphan. One that cannot be read, for any
// other reason, leaves it an orphan marked unread, counted in one warning
// that says it may be a parked claim, so a lead checks before deleting it.
// Once the deadline has passed no more beads are read: the refs left are
// orphans marked unread, counted in one warning that says so, and the
// command still answers, as it did before it read beads, rather than fail
// outright.
func (e *Env) parkedRefs(ctx context.Context, refs []lock.Ref) *parkedReads {
	p := &parkedReads{beads: map[string]parkedRead{}, status: map[string]string{}, unread: map[string]bool{}}
	ids := make([]string, len(refs))
	for k, r := range refs {
		ids[k] = r.ID
	}
	got := e.readBeads(ctx, ids)
	for _, r := range refs {
		if err, bad := got.failed[r.ID]; bad {
			if p.failed++; p.failed == 1 {
				p.first = r.ID + ": bead not read, so this orphan may be a parked (blocked or deferred) claim: " + lock.Scrub(err.Error())
			}
			p.unread[r.ID] = true
			continue
		}
		if got.cut[r.ID] {
			p.timeout++
			p.unread[r.ID] = true
			continue
		}
		cur := got.issues[r.ID]
		if cur == nil {
			continue // not on the ledger: an orphan
		}
		p.beads[r.ID] = parkedRead{sha: r.SHA, issue: cur}
		if parkedClaim(cur, r) {
			p.status[r.ID] = cur.Status
		}
	}
	return p
}

// showBatch is the most beads one bd show reads (readBeads), so many old
// refs are read in a few calls, each with a bounded command line.
const showBatch = 100

// beadReads is what readBeads read: each bead found, each read that failed
// for any reason but bd's no issues found, and each the deadline stopped.
type beadReads struct {
	issues map[string]*ledger.Issue
	failed map[string]error
	cut    map[string]bool
}

// readBeads reads the beads of ids, valid bead ids, showBatch to a bd show.
// bd answers several ids with the beads that exist, and fails with its no
// issues found only when none does, so a bead missing from an answer is not
// on the ledger, unless the answer names a bead not asked for, or one twice,
// when those it left out are not read. A batch that fails otherwise (one id
// bd rejects fails it for all) is read again one bead at a time, as renew's
// closedBeads does, unless bd is not on PATH, and until bd fails
// fallbackStreak such reads in a row.
// Once ctx is done no read starts, and the ids left, with those of a call
// the deadline stopped, are cut.
func (e *Env) readBeads(ctx context.Context, ids []string) beadReads {
	out := beadReads{issues: map[string]*ledger.Issue{}, failed: map[string]error{}, cut: map[string]bool{}}
	// keep stores the answered beads of those asked, and returns why the
	// answer cannot be trusted to leave out only beads not on the ledger:
	// an id not asked in this call (an alias, say), none, or one given
	// twice, so that one answered bead may stand for an id it left out.
	keep := func(issues []ledger.Issue, asked []string) error {
		var odd error
		seen := map[string]bool{}
		for k := range issues {
			id := issues[k].ID
			switch {
			case !slices.Contains(asked, id):
				odd = fmt.Errorf("bd show answered for %s, not asked for", lock.ShowID(id))
			case seen[id]:
				odd = fmt.Errorf("bd show answered for %s twice", lock.ShowID(id))
			default:
				seen[id] = true
				out.issues[id] = &issues[k]
			}
		}
		return odd
	}
	cut := func(ids []string) {
		for _, id := range ids {
			out.cut[id] = true
		}
	}
	fail := func(ids []string, err error) {
		for _, id := range ids {
			if out.issues[id] == nil {
				out.failed[id] = err
			}
		}
	}
	var broken error // set once reads alone have failed fallbackStreak in a row
	for start := 0; start < len(ids); start += showBatch {
		batch := ids[start:min(start+showBatch, len(ids))]
		if ctx.Err() != nil {
			cut(batch)
			continue
		}
		issues, err := e.showMany(ctx, batch)
		switch {
		case err == nil:
			if odd := keep(issues, batch); odd != nil {
				fail(batch, odd) // those it left out are not read, not missing
			}
			continue
		case beadMissing(err): // none of them exists
			continue
		case ctx.Err() != nil:
			cut(batch)
			continue
		case len(batch) == 1 || errors.Is(err, bdx.ErrNotFound): // no id of it would read either
			fail(batch, err)
			continue
		}
		// One id bd rejects fails the batch for all, so each is read alone;
		// but after fallbackStreak failures in a row (whatever their text:
		// bd's errors name the id), bd is failing whatever it is asked, and
		// neither the rest of this batch nor a later failed batch is read
		// one bead at a time.
		if broken != nil {
			fail(batch, err)
			continue
		}
		streak := 0
		for k, id := range batch {
			if ctx.Err() != nil {
				out.cut[id] = true
				continue
			}
			cur, err := e.show(ctx, id)
			switch {
			case err == nil:
				streak = 0
				if odd := keep([]ledger.Issue{*cur}, []string{id}); odd != nil {
					out.failed[id] = odd
				}
			case ctx.Err() != nil:
				out.cut[id] = true
			case beadMissing(err):
				streak = 0
			default:
				out.failed[id] = err
				if streak++; streak >= fallbackStreak {
					broken = err
					fail(batch[k+1:], err)
				}
			}
			if broken != nil {
				break
			}
		}
	}
	return out
}

// fallbackStreak is how many reads in a row of a failed batch, one bead at a
// time, may fail before readBeads reads no more batches one bead at a time.
const fallbackStreak = 3

// warn adds p's warnings: the first failed read, and a count of the rest.
func (p *parkedReads) warn(warnings *[]string) {
	if p.failed > 0 {
		*warnings = append(*warnings, p.first)
	}
	if p.failed > 1 {
		*warnings = append(*warnings, "beads not read for "+strconv.Itoa(p.failed-1)+" more orphans: each may be a parked (blocked or deferred) claim")
	}
	if p.timeout > 0 {
		*warnings = append(*warnings, "the bead reads' time ran out before "+strconv.Itoa(p.timeout)+" orphans' beads were read: each may be a parked (blocked or deferred) claim; run it again before deleting any")
	}
}

// fetchClaimsSplit is Lock.Fetch with a fallback for claim ref names that differ
// only in letter case, which a case-insensitive filesystem cannot hold side by
// side (bops-tmon). The fetch then leaves the extra name of each such group
// out and the remote's own list (ls-remote, which needs no local copy) names
// them: members is every ref of those groups, with name and sha only. A
// warning says so. Any other failure is returned as Fetch's.
func (e *Env) fetchClaimsSplit(ctx context.Context, warnings *[]string) (members []lock.Ref, err error) {
	err = e.Lock.Fetch(ctx)
	if lock.CodeOf(err) != lock.CodeCollision {
		return nil, err
	}
	members, perr := e.Lock.FetchPartial(ctx)
	if perr != nil {
		return nil, fmt.Errorf("%w; fetching the other claim refs failed too: %v", err, lock.Scrub(perr.Error()))
	}
	*warnings = append(*warnings, collisionWarning(members))
	return members, nil
}

func collisionWarning(members []lock.Ref) string {
	return lock.CollisionText(members...) + ": the extra name of each pair is read from the remote's list (name and sha only) and every other claim ref is fetched as usual; delete an invalid one with bops gc --ref-sha <its sha> (invalid_ids lists the sha)"
}

// withRemoteList is seen made to agree with listed, the remote's own list: a
// local copy whose name and sha are listed keeps its message, one that is not
// goes (on a filesystem that folds case, git leaves one of a colliding pair
// under the other's name, at the other's sha, and exits 0 on every fetch after
// the first), and a listed ref with no such copy is added with name and sha
// only. unread is those added.
func withRemoteList(seen, listed []lock.Ref) (merged []lock.Ref, unread map[string]bool) {
	unread = map[string]bool{}
	key := func(r lock.Ref) string { return r.ID + "\x00" + r.SHA } // an id holds no NUL
	listedKeys, kept := map[string]bool{}, map[string]bool{}
	for _, m := range listed {
		listedKeys[key(m)] = true
	}
	for _, r := range seen {
		if listedKeys[key(r)] {
			merged = append(merged, r)
			kept[key(r)] = true
		}
	}
	for _, m := range listed {
		if !kept[key(m)] {
			merged = append(merged, m)
			unread[m.ID] = true
		}
	}
	return merged, unread
}

// withMembers is seen with the members of the colliding groups fetchClaimsSplit
// returned as the remote lists them: a local copy of a member whose name and
// sha match keeps its message, one that matches no member (a copy under
// another case, as a case-insensitive filesystem names it, or an older sha)
// goes, and a member with no local copy is added with name and sha only.
// unread is the members that have no message.
func withMembers(seen, members []lock.Ref) (merged []lock.Ref, unread map[string]bool) {
	if len(members) == 0 {
		return seen, nil
	}
	folds := map[string]bool{}
	for _, m := range members {
		folds[strings.ToLower(m.ID)] = true
	}
	var inGroups, others []lock.Ref
	for _, r := range seen {
		if folds[strings.ToLower(r.ID)] {
			inGroups = append(inGroups, r)
		} else {
			others = append(others, r)
		}
	}
	merged, unread = withRemoteList(inGroups, members)
	return append(others, merged...), unread
}

// caseGroups is the listed refs, the remote's own list, whose names differ
// only in letter case from another name in listed or in seen, the local copy.
// On a case-insensitive filesystem a fetch of such a pair can exit 0 with one
// missing locally or stored under the other's name at the other's sha
// (measured on macOS, git 2.98.0), so only the remote's list tells which is
// which. Every other ref is left to the fetch: a claim renewed between the
// fetch and the list has a new sha there and is not misplaced.
func caseGroups(seen, listed []lock.Ref) []lock.Ref {
	names := map[string]map[string]bool{}
	for _, r := range slices.Concat(seen, listed) {
		k := strings.ToLower(r.ID)
		if names[k] == nil {
			names[k] = map[string]bool{}
		}
		names[k][r.ID] = true
	}
	var members []lock.Ref
	for _, r := range listed {
		if len(names[strings.ToLower(r.ID)]) > 1 {
			members = append(members, r)
		}
	}
	return members
}

// claimSnapshot fetches the claim refs (keeping the last sync's copy, with a
// warning, when the fetch fails), checks them against the remote's own list
// (caseGroups) and reads every in-progress bead. refs is
// empty under lock.mode none, which adds its warning. A ref or bead whose id
// is not a valid bead id is left out of both, recorded in invalid (which
// warns once per id, up to InvalidIDsMax of each kind), so nothing built on
// the snapshot passes it to bd or the forge. fetched is false when the fetch
// or that list failed, or neither was tried. With synced, the caller has just
// fetched the refs: they are not fetched again, and the remote's list is read
// while bd lists the beads.
func (e *Env) claimSnapshot(ctx context.Context, warnings *[]string, invalid *invalidSet, synced bool) (refs map[string]lock.Ref, issues []ledger.Issue, fetched bool, err error) {
	refs = map[string]lock.Ref{}
	inProgress := sync.OnceValues(func() ([]byte, error) {
		return e.BD.Run(ctx, "list", "--status", "in_progress", "--limit", "0", "--json")
	})
	if e.LockOff {
		*warnings = append(*warnings, lock.OffWarning) // every claim ages from the ledger
	} else if e.Lock != nil {
		remoteList := func() ([]lock.Ref, error) { return e.Lock.Listed(ctx) }
		var members []lock.Ref
		var err error
		if synced {
			var listed []lock.Ref
			var lerr error
			done := make(chan struct{})
			go func() {
				defer close(done)
				listed, lerr = e.Lock.Listed(ctx)
			}()
			_, _ = inProgress() // its result, error included, is read below
			<-done
			remoteList = func() ([]lock.Ref, error) { return listed, lerr }
		} else {
			members, err = e.fetchClaimsSplit(ctx, warnings)
		}
		if err != nil {
			*warnings = append(*warnings, "claim refs are as of the last sync: "+lock.Scrub(err.Error()))
		} else {
			fetched = true
		}
		seen, serr := e.Lock.Seen(ctx)
		if serr != nil {
			return nil, nil, false, serr
		}
		// A fetch that worked can still have put one claim's sha under
		// another's name (see caseGroups), so it is checked every time. One
		// that failed is not: the remote would not answer, or members is
		// already its list.
		silent := err == nil && len(members) == 0
		if silent {
			listed, lerr := remoteList()
			if lerr != nil {
				fetched = false // the remote stopped answering
				*warnings = append(*warnings, "the remote's list of claim refs could not be read, so the fetched local copy is used as it is; where claim ref names differ only in letter case it may show one claim as another: "+lock.Scrub(lerr.Error()))
			}
			members = caseGroups(seen, listed)
		}
		seen, unread := withMembers(seen, members)
		if c := lock.Colliding(members); silent && len(unread) > 0 && len(c) > 0 {
			*warnings = append(*warnings, collisionWarning(c))
		}
		for _, r := range validRefs(seen, warnings, invalid) {
			if unread[r.ID] {
				// A valid id with no message: its state cannot be read here. It
				// stays in refs as a held claim stamped now, so no judgment
				// falls back to the ledger alone and lists a live claim as
				// stale or an orphan.
				*warnings = append(*warnings, lock.ShowID(r.ID)+": its claim ref is one of a pair whose names differ only in letter case and has no local copy here, so its state is unknown here and it is treated as live")
				r.Message = lock.Message{State: lock.StateHeld, At: e.now()}
				fetched = false
			}
			refs[r.ID] = r
		}
	}
	raw, err := inProgress()
	if err != nil {
		return nil, nil, false, err
	}
	if issues, err = ledger.DecodeIssues(raw); err != nil {
		return nil, nil, false, err
	}
	valid := issues[:0]
	for _, i := range issues {
		if lock.ValidateID(i.ID) != nil {
			invalid.add(warnings, i.ID, SeenLedger)
			continue
		}
		valid = append(valid, i)
	}
	return refs, valid, fetched, nil
}

// InvalidIDReason is why a claim ref, or an in-progress bead, whose id is
// not a valid bead id is left out of what stale, status, reap, gc and sweep
// judge.
// Its id is ref-name or ledger text: passed to bd it may read as a flag, and
// a failing bd or forge call copies it, raw, into its error.
const InvalidIDReason = "not a valid bead id, so bops neither passes it to bd or the forge nor acts on it by name; a lead removes it by hand or, for a claim ref, with bops gc --ref-sha <its sha> (in --json, invalid_ids' sha)"

// invalidHoldAdvice is the advice for a hold whose id fails lock.ValidateID
// (run state written by hand or corrupted) in place of a bops command naming
// it, which would refuse that id: the hold is an entry of this clone's
// state.json, named by its path when a store is open.
func (e *Env) invalidHoldAdvice(id string) string {
	return "its id " + lock.ShowID(id) + " is " + InvalidIDReason + "; the hold itself is an entry of " + e.stateFileWhere() + ", which a lead edits by hand while no bops command runs"
}

// stateFileWhere names this clone's state.json, by its path when a store is
// open.
func (e *Env) stateFileWhere() string {
	where := "this clone's run state (state.json in its bops state directory, under $XDG_STATE_HOME or ~/.local/state)"
	if d, ok := e.Store.(interface{ Dir() string }); ok && e.Store != nil {
		where = shellPath(filepath.Join(d.Dir(), "state.json"))
	}
	return where
}

// invalidHoldSkipped is the one warning for a hold of this clone's run state
// whose id fails lock.ValidateID, which sync and the ledger push skip: the
// id in lock.ShowID's form once, why it is not acted on, and where the hold
// stays for a lead to remove.
func (e *Env) invalidHoldSkipped(id string) string {
	return lock.ShowID(id) + ": " + InvalidIDReason + "; this hold of " + e.stateFileWhere() + " is skipped by bops sync and the ledger push, and stays there for a lead to remove by hand while no bops command runs"
}

// skipInvalidHolds returns holds without the ones whose id fails
// lock.ValidateID (run state written by hand or corrupted): no bops command
// takes such an id, so no sync or ledger push can settle the hold, and
// keeping it would fail every push and warn on every sync. Each is skipped
// with one warning, the hold itself left in state.json. With an invalid set
// (sync) it is listed there, under invalid_ids, and warned about in warnings
// once per sync; without one (the ledger push) it is warned about through
// PushWarn, once per command, and not at all when a sync of this command
// warned already.
func (e *Env) skipInvalidHolds(holds []cloneHold, warnings *[]string, invalid *invalidSet) []cloneHold {
	valid := make([]cloneHold, 0, len(holds))
	for _, h := range holds {
		if lock.ValidateID(h.id) == nil {
			valid = append(valid, h)
			continue
		}
		warn := e.invalidHoldSkipped(h.id)
		switch {
		case invalid != nil:
			invalid.addWarned(warnings, h.id, SeenHold, warn)
		case !e.invalidHoldWarned[h.id]:
			if e.PushWarn == nil {
				// No one to tell on this path (the CLI always sets PushWarn):
				// leave it unwarned, so a sync, which has warnings, still can.
				continue
			}
			e.warnTo(warnings, warn)
		}
		e.markInvalidHoldWarned(h.id)
	}
	return valid
}

// markInvalidHoldWarned records that this command warned about the skipped
// hold id, so a ledger push it makes does not warn again.
func (e *Env) markInvalidHoldWarned(id string) {
	if e.invalidHoldWarned == nil {
		e.invalidHoldWarned = map[string]bool{}
	}
	e.invalidHoldWarned[id] = true
}

// shellPath is a path as advice to paste shows it: in double quotes when
// nothing in it acts there, else in single quotes, each ' as '\”. A
// worktree path is run state text, so it may hold $ or a backtick.
func shellPath(p string) string {
	if !strings.ContainsAny(p, "$`\\\"!") {
		return `"` + p + `"`
	}
	return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
}

// validRefs returns the refs in seen whose id is a valid bead id, and records
// the rest in invalid, which warns once for each, shown as lock.ShowID shows
// it. Every Lock.Seen consumer that passes a ref's id to bd or the forge
// reads the refs through it.
func validRefs(seen []lock.Ref, warnings *[]string, invalid *invalidSet) []lock.Ref {
	valid := make([]lock.Ref, 0, len(seen))
	for _, r := range seen {
		if lock.ValidateID(r.ID) != nil {
			invalid.add(warnings, r.ID, SeenRef)
			if k, ok := invalid.at[r.ID]; ok && lock.FullSHA(r.SHA) {
				invalid.ids[k].SHA = r.SHA
			}
			continue
		}
		valid = append(valid, r)
	}
	return valid
}

// ledgerActivity is the last sign of life of a claim with no ref: the latest
// of updated_at, heartbeat_at and its newest bops: comment.
func ledgerActivity(i *ledger.Issue, comments []bdComment) time.Time {
	at := i.UpdatedAt
	if i.HeartbeatAt != nil && i.HeartbeatAt.After(at) {
		at = *i.HeartbeatAt
	}
	for _, cm := range comments {
		if strings.HasPrefix(cm.Text, "bops:") && cm.CreatedAt.After(at) {
			at = cm.CreatedAt
		}
	}
	return at
}

type bdComment struct {
	ID        flexID    `json:"id"`
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"created_at"`
}

// flexID is a comment id bd prints as a string or a number.
type flexID string

func (f *flexID) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		*f = flexID(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*f = flexID(n.String())
	return nil
}

// comments reads bead id's comments, refusing an invalid id as show does.
func (e *Env) comments(ctx context.Context, id string) ([]bdComment, error) {
	if err := lock.ValidateID(id); err != nil {
		return nil, err
	}
	raw, err := e.BD.Run(ctx, "comments", id, "--json")
	if err != nil {
		return nil, err
	}
	out := []bdComment{}
	if err := json.Unmarshal(ledger.Unwrap(raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// clonesRuns is every run id in this clone's state, including runs of
// worktrees that are gone but still hold something. It never holds no run
// (see noRun), so a ref or label naming none is never this clone's.
func (e *Env) clonesRuns() map[string]bool {
	m := map[string]bool{}
	add := func(r string) {
		if !noRun(r) {
			m[r] = true
		}
	}
	if e.Run != nil {
		add(e.Run.ID)
	}
	if e.Store != nil {
		for _, h := range e.Store.Holds() {
			add(h.Run)
		}
	}
	return m
}
