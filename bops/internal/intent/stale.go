package intent

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// StaleOpts are the arguments of `stale`.
type StaleOpts struct {
	OlderThan   time.Duration // idle longer than this is stale; zero means env.StaleAfter
	AllMachines bool          // false hides claims made on other machines
}

// StaleClaim is a claim nobody has touched for longer than OlderThan.
type StaleClaim struct {
	ID          string    `json:"id"`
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
}

// Orphan is a held claim ref with no matching claim on the ledger.
type Orphan struct {
	ID          string    `json:"id"`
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
	Warnings []string     `json:"warnings"`
	// InvalidIDs lists the claim refs and in-progress beads left out because
	// their id is not a valid bead id. They never change the exit status.
	InvalidIDs []InvalidID `json:"invalid_ids"`
	invalid    *invalidSet
}

// Where an invalid id was seen.
const (
	SeenRef    = "ref"    // a claim ref
	SeenLedger = "ledger" // an in-progress bead
)

// InvalidID is a claim ref or in-progress bead whose id is not a valid bead
// id, so stale, gc, reap and sweep left it out (see InvalidIDReason).
type InvalidID struct {
	ID   string   `json:"id"`   // as lock.ShowID shows it, never raw
	Seen []string `json:"seen"` // SeenRef, SeenLedger or both
}

// invalidSet collects invalid ids once each, keyed by the raw id, and warns
// once for each.
type invalidSet struct {
	ids []InvalidID
	at  map[string]int // raw id to its index in ids
}

func newInvalidSet() *invalidSet { return &invalidSet{ids: []InvalidID{}, at: map[string]int{}} }

// add records that id, not a valid bead id, was seen where, and warns the
// first time it sees id.
func (s *invalidSet) add(warnings *[]string, id, where string) {
	if k, ok := s.at[id]; ok {
		if !slices.Contains(s.ids[k].Seen, where) {
			s.ids[k].Seen = append(s.ids[k].Seen, where)
		}
		return
	}
	s.at[id] = len(s.ids)
	s.ids = append(s.ids, InvalidID{ID: lock.ShowID(id), Seen: []string{where}})
	*warnings = append(*warnings, lock.ShowID(id)+": "+InvalidIDReason)
}

// list is the ids, sorted, for output.
func (s *invalidSet) list() []InvalidID {
	out := slices.Clone(s.ids)
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out
}

// Stale lists claims idle for longer than o.OlderThan, and held refs whose
// bead shows no claim on the ledger. It reads the live refs when it can and
// the copy from the last sync when it cannot, and it never writes.
//
// Age comes from the claim ref's `at` when there is a ref, because that is
// what claim --force measures and note refreshes. A claim with no ref (raw
// bd, or made before the lock) is aged from the latest of updated_at,
// heartbeat_at and its newest bops: comment. A landing ref is waiting on a
// PR and is neither stale nor an orphan. A ref whose `at` is unreadable or in
// the future is never stale, matching claim --force.
//
// A claim or ref whose id is not a valid bead id is left out, with a warning,
// and listed under invalid_ids (see claimSnapshot): no comments are read for
// it.
func Stale(ctx context.Context, env *Env, o StaleOpts) (*StaleOut, error) {
	if o.OlderThan == 0 {
		o.OlderThan = env.staleAfter()
	}
	out := &StaleOut{Stale: []StaleClaim{}, Orphans: []Orphan{}, Warnings: []string{}, invalid: newInvalidSet()}
	refs, issues, _, err := env.claimSnapshot(ctx, &out.Warnings, out.invalid)
	if err != nil {
		return nil, err
	}
	out.InvalidIDs = out.invalid.list()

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
			c.Run = runs[0]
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
		}
		if c.LastEventAt.After(cutoff) {
			continue
		}
		c.AgeMinutes = int(now.Sub(c.LastEventAt).Minutes())
		c.SameMachine = mine[c.Run]
		if !c.SameMachine && c.Run != "" {
			if comments == nil {
				if comments, err = env.comments(ctx, i.ID); err != nil {
					return nil, err
				}
			}
			c.SameMachine = claimedHere(comments, c.Run, env.Run.Machine)
		}
		if c.SameMachine || o.AllMachines {
			c.comments = comments
			out.Stale = append(out.Stale, c)
		}
	}

	for _, r := range refs {
		if r.State != lock.StateHeld || r.At.IsZero() || r.At.After(cutoff) {
			continue // a young orphan is usually a claim whose ledger write is still pending
		}
		if i := claimed[r.ID]; i != nil && (i.HasLabel("run:"+r.Run) || i.Assignee == r.Actor) {
			continue
		}
		orphan := Orphan{ID: r.ID, Run: r.Run, Actor: r.Actor, At: r.At,
			AgeMinutes: int(now.Sub(r.At).Minutes()), SameMachine: mine[r.Run]}
		if orphan.SameMachine || o.AllMachines {
			out.Orphans = append(out.Orphans, orphan)
		}
	}
	sort.Slice(out.Stale, func(a, b int) bool { return out.Stale[a].ID < out.Stale[b].ID })
	sort.Slice(out.Orphans, func(a, b int) bool { return out.Orphans[a].ID < out.Orphans[b].ID })
	return out, nil
}

// claimSnapshot fetches the claim refs (keeping the last sync's copy, with a
// warning, when the fetch fails) and reads every in-progress bead. refs is
// empty under lock.mode none, which adds its warning. A ref or bead whose id
// is not a valid bead id is left out of both, recorded in invalid (which
// warns once per id), so nothing built on the snapshot passes it to bd or the
// forge. fetched is false when the fetch failed or was not tried.
func (e *Env) claimSnapshot(ctx context.Context, warnings *[]string, invalid *invalidSet) (refs map[string]lock.Ref, issues []ledger.Issue, fetched bool, err error) {
	refs = map[string]lock.Ref{}
	if e.LockOff {
		*warnings = append(*warnings, lock.OffWarning) // every claim ages from the ledger
	} else if e.Lock != nil {
		if err := e.Lock.Fetch(ctx); err != nil {
			*warnings = append(*warnings, "claim refs are as of the last sync: "+lock.Scrub(err.Error()))
		} else {
			fetched = true
		}
		seen, err := e.Lock.Seen(ctx)
		if err != nil {
			return nil, nil, false, err
		}
		for _, r := range validRefs(seen, warnings, invalid) {
			refs[r.ID] = r
		}
	}
	raw, err := e.BD.Run(ctx, "list", "--status", "in_progress", "--limit", "0", "--json")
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
const InvalidIDReason = "not a valid bead id, so bops neither passes it to bd or the forge nor acts on it; a lead removes it by hand"

// validRefs returns the refs in seen whose id is a valid bead id, and records
// the rest in invalid, which warns once for each, shown as lock.ShowID shows
// it. Every Lock.Seen consumer that passes a ref's id to bd or the forge
// reads the refs through it.
func validRefs(seen []lock.Ref, warnings *[]string, invalid *invalidSet) []lock.Ref {
	valid := make([]lock.Ref, 0, len(seen))
	for _, r := range seen {
		if lock.ValidateID(r.ID) != nil {
			invalid.add(warnings, r.ID, SeenRef)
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
// worktrees that are gone but still hold something.
func (e *Env) clonesRuns() map[string]bool {
	m := map[string]bool{}
	if e.Run != nil {
		m[e.Run.ID] = true
	}
	if e.Store != nil {
		for _, h := range e.Store.Holds() {
			m[h.Run] = true
		}
	}
	return m
}

// claimedHere reports whether run's bops:claimed comment names this
// machine. It covers runs whose worktree, and so whose state, is gone.
func claimedHere(comments []bdComment, run, machine string) bool {
	if machine == "" {
		return false
	}
	prefix := "bops:claimed run=" + run + " "
	for _, c := range comments {
		if !strings.HasPrefix(c.Text, prefix) {
			continue
		}
		for _, f := range strings.Fields(strings.SplitN(c.Text, "\n", 2)[0]) {
			if f == "machine="+machine {
				return true
			}
		}
	}
	return false
}
