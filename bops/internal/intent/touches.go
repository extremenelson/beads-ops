package intent

import (
	"fmt"
	"path"
	"strings"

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
	byID := map[string]*ledger.Issue{}
	for k := range ready {
		byID[ready[k].ID] = &ready[k]
	}
	out := map[string][]string{}
	for k := range inProgress {
		i := &inProgress[k]
		byID[i.ID] = i
		if i.Assignee != "" || len(i.LabelsWithPrefix("run:")) > 0 || i.HasLabel("bops:landing") {
			if t := touches(i); len(t) > 0 {
				out[i.ID] = t
			}
		}
	}
	for id, r := range refs {
		if r.State != lock.StateHeld && r.State != lock.StateLanding {
			continue
		}
		if i := byID[id]; i != nil {
			if t := touches(i); len(t) > 0 {
				out[id] = t
			}
		}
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

// wholeRepoWarnings warns, for each claim in live (in order) with a path
// that covers the whole repo, that it screens out every candidate declaring
// touches:, which otherwise reads only as one why_not per candidate. The
// text does not say whether the claim is stale (each why_not does), so it
// stays the same across the repeated next runs of one claim --next.
func wholeRepoWarnings(live map[string][]string, order []string) []string {
	var out []string
	for _, id := range order {
		for _, p := range live[id] {
			if touchRoot(p) == "." {
				out = append(out, fmt.Sprintf("touches:%s of claimed %s covers the whole repo, so --avoid-conflicts leaves out every candidate that declares touches:", p, id))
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
// <whose> <id>", whose being "claimed" for a live claim or "candidate" for an
// earlier bead in the same next answer, followed by staleNote when stale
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
					return fmt.Sprintf("touches: %s overlaps %s of %s %s%s", a, b, whose, other, staleNote(stale[other]))
				}
			}
		}
	}
	return ""
}
