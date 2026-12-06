package intent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// TouchesPrefix is the label a bead uses to declare a path it expects to
// change: touches:<repo-relative path>. It is optional and advisory: only
// --avoid-conflicts (next, claim) acts on it, and a bead without one never
// conflicts.
const TouchesPrefix = "touches:"

// touches is the paths a bead declares, as written, without empty ones.
func touches(i *ledger.Issue) []string {
	var out []string
	for _, p := range i.LabelsWithPrefix(TouchesPrefix) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// touchesPitfalls is the bead's touches: labels that never overlap as the
// writer likely meant, each with why: an absolute path (a leading / is
// dropped, a drive letter kept), a ~ path (~ is a directory name here), or a
// near-miss prefix (Touches:, touch:, any case), which declares nothing.
// Paths are compared case-sensitively, as git does, so another case is no
// pitfall: it names another file. A value that covers the whole repo ("/")
// is left to wholeRepoWarnings.
func touchesPitfalls(i *ledger.Issue) []string {
	var out []string
	for _, l := range i.Labels {
		name, v, ok := strings.Cut(l, ":")
		if !ok {
			continue
		}
		if !strings.HasPrefix(l, TouchesPrefix) {
			switch strings.ToLower(strings.TrimSpace(name)) {
			case "touches", "touch":
				out = append(out, l+" (not the touches: prefix, so it declares nothing)")
			}
			continue
		}
		v = strings.ReplaceAll(strings.TrimSpace(v), `\`, "/")
		root := touchRoot(v)
		rel := v // a leading ./ hides nothing: ./~/x is still a ~ path
		for strings.HasPrefix(rel, "./") {
			rel = rel[2:]
		}
		switch {
		case root == ".":
		case strings.HasPrefix(v, "/") || len(v) > 2 && v[1] == ':' && v[2] == '/' && isLetter(v[0]):
			out = append(out, l+" (absolute: paths are repo-relative, so it is read as "+root+")")
		case strings.HasPrefix(rel, "~"):
			out = append(out, l+" (~ is not expanded: paths are repo-relative, so it is read as "+root+")")
		}
	}
	return out
}

func isLetter(b byte) bool { return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' }

// pitfallWarnings warns, for each claim in order with a touches: label
// touchesPitfalls flags, that the screen reads it as written. whose is
// "claimed" or "pending", as in conflict.
func pitfallWarnings(claims []*ledger.Issue, whose string) []string {
	var out []string
	for _, i := range claims {
		if ps := touchesPitfalls(i); len(ps) > 0 {
			out = append(out, fmt.Sprintf("%s %s: W16 %s; --avoid-conflicts reads it as shown", whose, lock.ShowID(i.ID), strings.Join(ps, "; ")))
		}
	}
	return out
}

// touchRoot is the directory or file a declared path covers. A path is
// repo-relative with / separators, compared case-sensitively; a leading ./ or
// / and a trailing / are dropped. A glob covers the directory above its first
// segment holding * ? [ or {, so bops/*.go covers bops and * covers the whole
// repo ("."), as does a path that climbs out of the repo with "..". Widening
// only over-reports. Paths are otherwise taken as written, so two spellings
// of one file (another case, an absolute path) do not overlap.
func touchRoot(p string) string {
	p = strings.ReplaceAll(p, `\`, "/")
	var keep []string
	for _, seg := range strings.Split(p, "/") {
		if strings.ContainsAny(seg, "*?[{") {
			break
		}
		keep = append(keep, seg)
	}
	p = strings.TrimLeft(path.Clean(strings.Join(keep, "/")), "/")
	if p == "" || p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return "."
	}
	return p
}

// touchesOverlap reports whether a and b can name the same file: one covers
// the other, at a path-segment boundary.
func touchesOverlap(a, b string) bool {
	a, b = touchRoot(a), touchRoot(b)
	return a == "." || b == "." || a == b || strings.HasPrefix(b, a+"/") || strings.HasPrefix(a, b+"/")
}

// liveTouches is the declared paths of every live claim: a bead in progress
// with a claim on the ledger (an assignee, a run: label or bops:landing), or
// with a held or landing claim ref. A ref's bead is looked up in the
// in-progress list, then in ready, where a claim the ledger has not caught up
// with still reads open. A bead found in neither declares nothing here.
func liveTouches(inProgress, ready []ledger.Issue, refs map[string]lock.Ref) map[string][]string {
	return touchesOf(liveClaims(inProgress, ready, refs))
}

// touchesOf is the declared paths of each bead that declares any, by id.
func touchesOf(beads []*ledger.Issue) map[string][]string {
	out := map[string][]string{}
	for _, i := range beads {
		if t := touches(i); len(t) > 0 {
			out[i.ID] = t
		}
	}
	return out
}

// liveClaims is the beads liveTouches reads, by id.
func liveClaims(inProgress, ready []ledger.Issue, refs map[string]lock.Ref) []*ledger.Issue {
	byID := map[string]*ledger.Issue{}
	for k := range ready {
		byID[ready[k].ID] = &ready[k]
	}
	live := map[string]*ledger.Issue{}
	for k := range inProgress {
		i := &inProgress[k]
		byID[i.ID] = i
		if i.Assignee != "" || len(i.LabelsWithPrefix("run:")) > 0 || i.HasLabel("bops:landing") {
			live[i.ID] = i
		}
	}
	for id, r := range refs {
		if r.State != lock.StateHeld && r.State != lock.StateLanding {
			continue
		}
		if i := byID[id]; i != nil {
			live[id] = i
		}
	}
	out := make([]*ledger.Issue, 0, len(live))
	for _, id := range slices.Sorted(maps.Keys(live)) {
		out = append(out, live[id])
	}
	return out
}

// staleLive is the claims in live that are stale. A claim with a held ref is
// judged by the ref's age, as claim --force and bops stale judge it; a landing
// ref is waiting on a merge and never stale. A claim with neither is judged on
// the ledger by W06s's rule (no update or heartbeat for the window), unless it
// carries bops:landing. refsRead false means the claim refs could not be read,
// so a claim's ref may be fresh where its ledger lags: nothing is called
// stale. A stale claim still screens: its holder may have work in a worktree
// that nobody has landed.
func staleLive(live map[string][]string, inProgress []ledger.Issue, refs map[string]lock.Ref, refsRead bool, lenv LintEnv) map[string]bool {
	out := map[string]bool{}
	if !refsRead {
		return out
	}
	for id := range live {
		if r, ok := refs[id]; ok && (r.State == lock.StateHeld || r.State == lock.StateLanding) {
			out[id] = r.State == lock.StateHeld && r.Stale(lenv.Now, lenv.StaleAfter)
			continue
		}
		for k := range inProgress {
			if i := &inProgress[k]; i.ID == id {
				out[id] = !i.HasLabel("bops:landing") && isStale(i, lenv)
				break
			}
		}
	}
	return out
}

// wholeRepoWarnings warns, for each bead in live (in order) with a path
// that covers the whole repo, that it screens out every candidate declaring
// touches:, which otherwise reads only as one why_not per candidate. whose is
// "claimed" or "pending", as in conflict. The text does not say whether the
// claim is stale (each why_not does), so it stays the same across the
// repeated next runs of one claim --next.
func wholeRepoWarnings(live map[string][]string, order []string, whose string) []string {
	var out []string
	for _, id := range order {
		for _, p := range live[id] {
			if touchRoot(p) == "." {
				out = append(out, fmt.Sprintf("touches:%s of %s %s covers the whole repo, so --avoid-conflicts leaves out every candidate that declares touches:", p, whose, lock.ShowID(id)))
				break
			}
		}
	}
	return out
}

// staleNote marks a stale claim in a why_not.
func staleNote(stale bool) string {
	if !stale {
		return ""
	}
	return " (stale, still counted; see bops stale)"
}

// conflict names the first bead in order, other than id itself, whose paths
// in live overlap mine, as a why_not "touches: <mine> overlaps <its> of
// <whose> <id>", whose being "claimed" for a live claim, "pending" for a
// bead next --pending names, or "candidate" for an earlier bead in the same
// next answer, followed by staleNote when stale
// names it; "" when none does. Callers pass a fixed order so the answer is
// stable.
func conflict(id string, mine []string, live map[string][]string, order []string, whose string, stale map[string]bool) string {
	for _, other := range order {
		if other == id {
			continue
		}
		for _, a := range mine {
			for _, b := range live[other] {
				if touchesOverlap(a, b) {
					return fmt.Sprintf("touches: %s overlaps %s of %s %s%s", a, b, whose, lock.ShowID(other), staleNote(stale[other]))
				}
			}
		}
	}
	return ""
}

// pendingTouches is the declared paths of the beads next --pending names: an
// orchestrator has dispatched them from an earlier answer, but their claims
// have not landed yet, so they screen candidates as live claims do. named is
// every pending bead by its full id, for next to leave out. A bead already
// in claimed (a live claim since, with paths or none) is left to it, so its
// W16 warning comes once, as the claim's. Each is read from the ready or
// in-progress list next already holds, else with bd show, one per bead so a
// short id (bd resolves one without its prefix) maps to the bead bd names;
// a bead bd cannot show, or an id that is not a valid bead id, is named in a
// warning and screens nothing, and a closed one screens nothing. A bd that
// fails for another reason stops the reads: the rest are named unread, and
// failed is that error, on which next fails closed as it does when it cannot
// read the live claims.
func (e *Env) pendingTouches(ctx context.Context, pending []string, claimed map[string]bool, inProgress, ready []ledger.Issue, warnings *[]string) (out map[string][]string, named map[string]bool, failed error) {
	byID := map[string]*ledger.Issue{}
	for _, l := range [][]ledger.Issue{ready, inProgress} {
		for k := range l {
			byID[l[k].ID] = &l[k]
		}
	}
	out, named = map[string][]string{}, map[string]bool{}
	add := func(i *ledger.Issue) {
		if named[i.ID] { // named twice (an id and its short form): once is enough
			return
		}
		named[i.ID] = true
		if claimed[i.ID] || i.Status == "closed" {
			return
		}
		*warnings = append(*warnings, pitfallWarnings([]*ledger.Issue{i}, "pending")...)
		if t := touches(i); len(t) > 0 {
			out[i.ID] = t
		}
	}
	var bad, unread []string
	for _, id := range pending {
		switch {
		case lock.ValidateID(id) != nil: // bd would read a leading '-' as a flag
			if !slices.Contains(bad, lock.ShowID(id)) {
				bad = append(bad, lock.ShowID(id))
			}
		case byID[id] != nil:
			add(byID[id])
		case named[id] || slices.Contains(unread, id):
		case failed != nil:
			unread = append(unread, id)
		default: // a live claim is read from the lists above, so this one is not
			cur, err := e.show(ctx, id)
			if err != nil {
				if !beadMissing(err) {
					failed = err
				}
				unread = append(unread, id)
				continue
			}
			add(cur)
		}
	}
	if len(bad) > 0 {
		*warnings = append(*warnings, fmt.Sprintf("pending %s not screened: not a valid bead id", strings.Join(bad, ", ")))
	}
	if len(unread) > 0 {
		why := "bd show found none"
		if failed != nil {
			why = lock.Scrub(failed.Error())
		}
		*warnings = append(*warnings, fmt.Sprintf("pending %s not screened: %s", strings.Join(unread, ", "), why))
	}
	return out, named, failed
}

// claimOverlaps is run after this run claims id with --avoid-conflicts: it
// re-reads the claim refs (one fetch) and warns once for each other live
// claim whose touches: paths overlap id's. It never gives the claim back:
// touches: is advisory. The screen before a claim sees only the claims made
// when it ran, so this catches a claim made meanwhile (a race between runs
// that each won a different bead) and a bead claimed by id, which no screen
// saw. A bead that declares no path reads nothing more. A claim pushed after
// this fetch is not seen: the later of two racing claims warns, the earlier
// may not. The reads are advisory and come after the claim is won, so they
// run under overlapClock: a slow remote cuts the check short (a warning says
// so) rather than holding the claim's answer. Unlike next's screen it does
// not fail closed: a read that fails, live claims unread included, warns.
func (e *Env) claimOverlaps(ctx context.Context, id string) []string {
	const prefix = "touches overlap check after the claim: "
	octx, cancel := context.WithTimeout(ctx, overlapClock)
	defer cancel()
	ws := e.overlapReads(octx, id, prefix)
	if ctx.Err() == nil && errors.Is(octx.Err(), context.DeadlineExceeded) {
		ws = append(ws, prefix+"cut short after "+overlapClock.String()+", so it may have missed an overlap")
	}
	return ws
}

// showEach is showMany, falling back to one bd show per id when the batch
// fails, as it does on any one id bd cannot find: a bead that no longer
// exists is left out, and the first other failure stops the reads and is
// returned with what was read.
func (e *Env) showEach(ctx context.Context, ids []string) ([]ledger.Issue, error) {
	issues, err := e.showMany(ctx, ids)
	switch {
	case err == nil:
		return issues, nil
	case beadMissing(err) && len(ids) == 1:
		return nil, nil
	case len(ids) == 1 || ctx.Err() != nil:
		return issues, err
	}
	var out []ledger.Issue
	for _, id := range ids {
		cur, err := e.show(ctx, id)
		if err != nil {
			if beadMissing(err) {
				continue
			}
			return out, err // bd itself is failing: the rest would too
		}
		out = append(out, *cur)
	}
	return out, nil
}

// overlapClock bounds claimOverlaps' reads.
const overlapClock = 10 * time.Second

// overlapReads is claimOverlaps under its clock.
func (e *Env) overlapReads(ctx context.Context, id, prefix string) []string {
	cur, err := e.show(ctx, id)
	if err != nil {
		return []string{prefix + "not run: " + lock.Scrub(err.Error())}
	}
	mine := touches(cur)
	if len(mine) == 0 {
		return nil
	}
	id = cur.ID // a short id names the bead by its full one in refs and lists
	var ws []string
	claims := map[string]lock.Ref{}
	refsRead := false
	if !e.LockOff && e.Lock != nil {
		if err := e.Lock.Fetch(ctx); err != nil {
			ws = append(ws, prefix+"claim refs not refreshed, using the last sync's copy: "+lock.Scrub(err.Error()))
		}
		seen, err := e.Lock.Seen(ctx)
		if err != nil {
			ws = append(ws, prefix+"claim refs not read, so only the ledger's claims are seen: "+lock.Scrub(err.Error()))
		} else {
			refsRead = true
		}
		for _, r := range seen {
			claims[r.ID] = r
		}
	}
	inProgress, err := listInProgress(ctx, e)
	if err != nil && !refsRead {
		// Neither source of live claims read (with the lock off the refs are
		// none): nothing to check against. It warns; the claim stands.
		return append(ws, prefix+"not run: could not read live claims: "+lock.Scrub(err.Error()))
	}
	if err != nil {
		ws = append(ws, prefix+"in-progress list not read, so only claim refs are seen: "+lock.Scrub(err.Error()))
	}
	// A ref whose bead the ledger has not caught up with is not in progress
	// here: read its labels with one bd show.
	have := map[string]bool{}
	for k := range inProgress {
		have[inProgress[k].ID] = true
	}
	var rest []string
	for rid, r := range claims {
		// A ref name comes from the remote: one that is not a valid bead id
		// would reach bd as a flag, and one id bd rejects fails the batch.
		if rid != id && !have[rid] && (r.State == lock.StateHeld || r.State == lock.StateLanding) && lock.ValidateID(rid) == nil {
			rest = append(rest, rid)
		}
	}
	var others []ledger.Issue
	if len(rest) > 0 {
		sort.Strings(rest)
		if others, err = e.showEach(ctx, rest); err != nil {
			ws = append(ws, prefix+"claimed beads "+strings.Join(rest, ", ")+" not all read: "+lock.Scrub(err.Error()))
		}
		// A bead closed while its ref lingers (closed by hand, or waiting on
		// gc) is no live claim, as next sees it.
		others = slices.DeleteFunc(others, func(i ledger.Issue) bool { return i.Status == "closed" })
	}
	live := liveTouches(inProgress, others, claims)
	delete(live, id)
	order := slices.Sorted(maps.Keys(live))
	stale := staleLive(live, inProgress, claims, refsRead, LintEnv{Now: e.now(), StaleAfter: e.staleAfter()})
	for _, other := range order {
		if why := conflict(id, mine, live, []string{other}, "claimed", stale); why != "" {
			ws = append(ws, fmt.Sprintf("claimed %s, but %s (--avoid-conflicts warns, never refuses)", lock.ShowID(id), why))
		}
	}
	return ws
}
