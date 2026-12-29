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
	Synced          bool        `json:"synced"`
	Prime           string      `json:"prime"`
	Warnings        []string    `json:"warnings"`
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
// DefaultPullReserve that next and bd prime share.
const sessionParkedClock = 3 * time.Second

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
// document; a failed sync makes the result ok:false.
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

	// A count: the old refs' beads are read in a few batched calls, under
	// a short clock so next and bd prime keep most of the reserve, and a
	// parked claim is not counted.
	if st, err := Stale(ctx, env, StaleOpts{AllMachines: true, readClock: sessionParkedClock, synced: syncErr == nil}); err != nil {
		warn("stale", err)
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

	if n, err := Next(ctx, env, NextOpts{N: 1 << 20, Local: syncErr == nil, unordered: true}); err != nil { // a sync that worked just fetched the refs
		warn("next", err)
	} else {
		for _, c := range n.Candidates {
			if c.Workable {
				out.ReadyCount++
			}
		}
	}

	if raw, err := env.BD.Run(ctx, primeArgs...); err != nil {
		warn("bd prime", err)
	} else {
		out.Prime = capText(strings.TrimSpace(string(raw)), primeMax)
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
