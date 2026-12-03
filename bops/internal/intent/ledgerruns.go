package intent

import (
	"strings"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// A claim with no claim ref is held on the ledger by its run: labels. It may
// carry several, and bd need not list them in the same order twice, so
// stale, status and reap judge such a claim from all of them, never from the
// first one listed: the run they report, and whether it is this machine's,
// is then the same in any label order.

// ledgerRuns is the one scan of a ledger-only claim's run: labels that the
// run it is reported by, pinned by and taken over by, and whether a run of
// it cannot be pinned, are read from: pin is the newest label that is a bops
// run (see runstate.IsID; such runs sort lexically in time order), else the
// lexically largest label validRun accepts, so a hand-written label such as
// run:zzz beside a bops run does not take its place; largest is the
// lexically largest of all (empty only when every one is), and bad whether
// any fails validRun.
func ledgerRuns(i *ledger.Issue) (pin, largest string, bad bool) {
	var newest string // the newest bops run among the labels
	for _, r := range i.LabelsWithPrefix("run:") {
		largest = max(largest, r)
		switch {
		case !validRun(r):
			bad = true
		case runstate.IsID(r):
			newest = max(newest, r)
		default:
			pin = max(pin, r)
		}
	}
	if newest != "" {
		pin = newest
	}
	return pin, largest, bad
}

// ledgerRun is the run a ledger-only claim is reported, pinned and taken
// over by: its pin, else the lexically largest of its run: labels (claim
// --force accepts any of them, but not an empty one, as the run judged). It
// is "" when the bead has no run: label, or only empty ones.
func ledgerRun(i *ledger.Issue) string {
	pin, largest, _ := ledgerRuns(i)
	if pin != "" {
		return pin
	}
	return largest
}

// anyRunMine reports whether any of runs is one of this clone's (see
// clonesRuns).
func anyRunMine(runs []string, mine map[string]bool) bool {
	for _, r := range runs {
		if !noRun(r) && mine[r] { // no run is anyone's
			return true
		}
	}
	return false
}

// anyClaimedHere reports whether the bops:claimed comment of any run in runs
// (see noRun) names machine, as claimedHere does for one run. It reads each
// comment once, looking a prefix of it up as a run only at the lengths the
// runs have, where a space follows it, so each comment costs at most the
// bytes of the distinct runs, never runs times comments or a label's square.
func anyClaimedHere(comments []bdComment, runs []string, machine string) bool {
	if machine == "" || !hasRun(runs) {
		return false
	}
	set, seen := make(map[string]bool, len(runs)), map[int]bool{}
	var lens []int // the distinct lengths of the runs
	for _, r := range runs {
		if !noRun(r) {
			set[r] = true
			if !seen[len(r)] {
				seen[len(r)] = true
				lens = append(lens, len(r))
			}
		}
	}
	const prefix = "bops:claimed run="
	for _, c := range comments {
		rest, ok := strings.CutPrefix(c.Text, prefix)
		if !ok {
			continue
		}
		named := false
		for _, n := range lens {
			if n < len(rest) && rest[n] == ' ' && set[rest[:n]] {
				named = true
				break
			}
		}
		if !named {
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

// hasRun reports whether runs holds a run (see noRun), the only kind a
// bops:claimed comment can name.
func hasRun(runs []string) bool {
	for _, r := range runs {
		if !noRun(r) {
			return true
		}
	}
	return false
}

// noRun reports whether r names no run: it is empty, or "-", which bops
// never writes and prints for an unknown run. Such a run is nobody's: it is
// never this clone's, and a bops:claimed comment naming it (run=- , run= )
// never makes a claim this machine's or gives it a machine or an age.
func noRun(r string) bool {
	return r == "" || r == "-"
}
