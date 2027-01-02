package intent

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// SessionStartOut is the `session-start` output: one compact document for a
// SessionStart hook. Everything but Prime stays small (under 1 kB on a
// 100-bead ledger); Prime is bd's own minimal text, capped.
type SessionStartOut struct {
	// Mine is what this worktree's run holds: resume these before new work.
	Mine IDList `json:"mine"`
	// LostClaims and StrandedHolds come from the sync (see SyncOut).
	LostClaims IDList `json:"lost_claims"`
	// LostClaimsDetail is sync's, cut to each id and the generation of the
	// ref now holding it: this document goes into an agent's context, and a
	// claim ref's actor and run are free text anyone with push access writes.
	LostClaimsDetail []LostGeneration `json:"lost_claims_detail,omitempty"`
	StrandedHolds    IDList           `json:"stranded_holds"`
	// PendingReleases are removed worktrees' holds already given back, whose
	// ledger push or ref delete is unfinished, or whose ref is a done
	// release's landing it never marked: run bops sync to finish them.
	PendingReleases IDList `json:"pending_releases"`
	// InvalidIDs is sync's: this run's holds whose id is not a valid bead id,
	// skipped with a warning each and left in state.json for a lead to remove.
	InvalidIDs      []InvalidID `json:"invalid_ids"`
	InvalidIDsTotal int         `json:"invalid_ids_total"`
	Deferred        IDList      `json:"deferred"`    // holds the sync left for the next one
	Stale           int         `json:"stale"`       // idle claims and orphans, all machines; a parked claim is not counted (an old ref whose bead was not read is, with a warning)
	ReadyCount      int         `json:"ready_count"` // workable candidates for this run
	// NeedsHuman counts the beads, not closed, that wait on a person: every
	// loop skips them, so nothing else brings them up.
	NeedsHuman int      `json:"needs_human"`
	Synced     bool     `json:"synced"`
	Prime      string   `json:"prime"`
	Warnings   []string `json:"warnings"`
}

// LostGeneration is one of session-start's lost_claims_detail.
type LostGeneration struct {
	ID string `json:"id"`
	// Generation is the gen= of the claim ref now holding the bead; omitted
	// when no ref does or it records none. Display only.
	Generation int `json:"generation,omitempty"`
}

// primeMax caps the prime text, which a PRIME.md override can make any size.
const primeMax = 3000

// primeArgs ask bd for its minimal prime: workflow rules and capped memories,
// without the full command reference (`bd prime` prints that on demand).
var primeArgs = []string{"prime", "--mcp", "--max-memory-chars", "600"}

// DefaultPullReserve is how much of session-start's budget (60 s, Claude
// Code's default hook timeout) its pull leaves for the stale count, the
// workable count and bd prime, so a slow pull still ends with a document
// (bops-9rb).
const DefaultPullReserve = 25 * time.Second

// sessionParkedClock bounds session-start's reads of old refs' beads, which
// keep a parked claim out of its stale count; a ref not read by then is
// counted, with a warning. A bd stopped at the clock may take up to
// bdx.TermGrace more to exit, so the reads take at most about 8 s of the
// DefaultPullReserve.
const sessionParkedClock = 3 * time.Second

// DefaultExtrasClock is what bd prime, the stale count and the workable count
// share after session-start's sync. bd opens an embedded ledger one process
// at a time, so with other agents at work each of them queues, and one such
// wait was measured at 15 s for a read of 0.25 s. They only read, and a queued
// bd stops at once on SIGTERM, so what is not done by then is skipped with a
// warning (bops-ism9).
const DefaultExtrasClock = 5 * time.Second

func (e *Env) extrasClock() time.Duration {
	if e.ExtrasClock > 0 {
		return e.ExtrasClock
	}
	return DefaultExtrasClock
}

func (e *Env) pullReserve() time.Duration {
	if e.PullReserve > 0 {
		return e.PullReserve
	}
	return DefaultPullReserve
}

// SessionStart pulls (never pushes), settles only this run's holds,
// then reports what this run holds, how
// many claims look stale, how much is workable, and bd's prime. A failed
// step is a warning and the rest still runs, so a hook always gets a
// document; a failed sync makes the result ok:false. What follows the sync
// shares extrasClock; prime goes first, as the one an agent can least do
// without.
func SessionStart(ctx context.Context, env *Env) (*SessionStartOut, error) {
	out := &SessionStartOut{Mine: []string{}, LostClaims: []string{}, StrandedHolds: []string{}, PendingReleases: []string{}, InvalidIDs: []InvalidID{}, Deferred: []string{}, Warnings: []string{}}
	warn := func(what string, err error) {
		out.Warnings = append(out.Warnings, what+": "+firstLine(lock.Scrub(err.Error())))
	}

	if env.LockOff { // said here too, because a failed sync drops its warnings
		out.Warnings = append(out.Warnings, lock.OffWarning)
	}
	var syncErr error
	if s, err := syncAs(ctx, env, syncOpts{noPush: true, name: "session-start", ownOnly: true, pullReserve: env.pullReserve()}); err != nil {
		syncErr = errors.New("sync failed; the facts below are from this machine's last copy: " + firstLine(lock.Scrub(err.Error())))
		if code := lock.CodeOf(err); code != "" { // e.g. remote_mismatch with no Dolt remote
			syncErr = &lock.Error{Code: code, Err: syncErr}
		}
		if s != nil { // what it still settled, such as a pending ref delete on a stuck ledger
			out.Deferred, out.StrandedHolds = s.Deferred, s.StrandedHolds
			out.InvalidIDs, out.InvalidIDsTotal = s.InvalidIDs, s.InvalidIDsTotal
			out.PendingReleases = append(out.PendingReleases, s.pendingReleases...)
			for _, w := range s.Warnings {
				if w != lock.OffWarning {
					out.Warnings = append(out.Warnings, w)
				}
			}
		}
	} else {
		out.Synced = true
		out.LostClaims, out.StrandedHolds, out.Deferred = s.LostClaims, s.StrandedHolds, s.Deferred
		out.InvalidIDs, out.InvalidIDsTotal = s.InvalidIDs, s.InvalidIDsTotal
		for _, l := range s.LostClaimsDetail {
			g := LostGeneration{ID: l.ID}
			if l.Holder != nil {
				g.Generation = l.Holder.Generation
			}
			out.LostClaimsDetail = append(out.LostClaimsDetail, g)
		}
		out.PendingReleases = append(out.PendingReleases, s.pendingReleases...)
		for _, w := range s.Warnings {
			if w != lock.OffWarning {
				out.Warnings = append(out.Warnings, w)
			}
		}
	}

	syncListed := out.InvalidIDsTotal
	var fallbackWarnings []string // in the order of the ids, not of the map
	for id, h := range env.Run.Held {
		// A release waiting on its push or ref delete is not a claim, and a
		// hold whose id fails lock.ValidateID is not one to work: sync skipped
		// it, warned and listed it under invalid_ids.
		if lock.ValidateID(id) != nil {
			// A sync that failed before it read the holds listed none: do it
			// here, once. One that listed any is trusted, cap and all.
			shown := lock.ShowID(id)
			if syncListed == 0 && !slices.ContainsFunc(out.InvalidIDs, func(x InvalidID) bool { return x.ID == shown }) {
				out.InvalidIDsTotal++
				if len(out.InvalidIDs) < InvalidIDsMax {
					out.InvalidIDs = append(out.InvalidIDs, InvalidID{ID: shown, Seen: []string{SeenHold}})
				}
				fallbackWarnings = append(fallbackWarnings, env.invalidHoldSkipped(id))
				env.markInvalidHoldWarned(id)
			}
			continue
		}
		if !h.Given() {
			out.Mine = append(out.Mine, id)
		}
	}
	sort.Strings(fallbackWarnings) // each starts with its id as lock.ShowID shows it
	out.Warnings = append(out.Warnings, fallbackWarnings...)
	sort.Slice(out.InvalidIDs, func(a, b int) bool { return out.InvalidIDs[a].ID < out.InvalidIDs[b].ID })
	sort.Strings(out.Mine)

	rest, cancel := context.WithTimeout(ctx, env.extrasClock())
	defer cancel()
	// late says a step was stopped by that clock, and not by the command's own
	// end: a warning says so, since the 0 it leaves is not a count.
	late := func(what, instead string) bool {
		if rest.Err() == nil || ctx.Err() != nil {
			return false
		}
		out.Warnings = append(out.Warnings, what+": skipped, not done within the "+env.extrasClock().String()+" session-start gives its reads after the sync (other bd commands may be using the ledger); "+instead)
		return true
	}

	if raw, err := env.BD.Run(rest, primeArgs...); err == nil {
		out.Prime = capText(strings.TrimSpace(string(raw)), primeMax)
	} else if !late("bd prime", "run bd prime for its rules") {
		warn("bd prime", err)
	}

	// A count: the old refs' beads are read in a few batched calls, under
	// a short clock so next keeps some of the time, and a parked claim is not
	// counted.
	if st, err := Stale(rest, env, StaleOpts{AllMachines: true, readClock: sessionParkedClock, synced: syncErr == nil}); err != nil {
		if !late("stale", "its 0 is not a count: run bops stale") {
			warn("stale", err)
		}
	} else {
		out.Stale = len(st.Stale) + len(st.Orphans)
		unread := 0
		for _, o := range st.Orphans {
			if o.Unread {
				unread++
			}
		}
		if unread > 0 {
			why := "bops stale says why"
			for _, w := range st.Warnings {
				if strings.Contains(w, "parked (blocked or deferred) claim") { // the first read failure, or the time running out
					why = firstLine(w)
					break
				}
			}
			out.Warnings = append(out.Warnings, "stale: the count includes "+strconv.Itoa(unread)+" old claim refs whose beads were not read, so some may be parked claims: "+why)
		}
	}

	n, err := Next(rest, env, NextOpts{N: 1 << 20, Local: syncErr == nil, unordered: true, noHistory: true}) // a sync that worked just fetched the refs
	switch {
	case late("next", "ready_count's 0 is not a count: run bops next"): // even with an answer: the clock may have cut off its read of the claim refs
	case err != nil:
		warn("next", err)
	default:
		for _, c := range n.Candidates {
			if c.Workable {
				out.ReadyCount++
			}
		}
	}

	raw, err := env.BD.Run(rest, "list", "--label-any", LabelNeedsHuman+","+LegacyLabelNeedsHuman, "--limit", "0", "--json")
	waiting, derr := []ledger.Issue(nil), error(nil)
	if err == nil {
		waiting, derr = ledger.DecodeIssues(raw)
	}
	switch {
	case err != nil && late("needs_human", "its 0 is not a count: run bd list --label-any "+LabelNeedsHuman+","+LegacyLabelNeedsHuman):
	case err != nil:
		warn("needs_human", err)
	case derr != nil:
		warn("needs_human", derr)
	default:
		out.NeedsHuman = len(waiting)
	}

	return out, syncErr
}

func capText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n… (cut at " + strconv.Itoa(max) + " bytes; run `bd prime` for the rest)"
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
