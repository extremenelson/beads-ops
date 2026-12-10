package intent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// A claim with no claim ref is held on the ledger by its run: labels. It may
// carry several, and bd need not list them in the same order twice, so
// stale, status and reap judge such a claim from all of them, never from the
// first one listed: the run they report, and whether it is this machine's,
// is then the same in any label order.

// ledgerRunSkew is how far ahead of this machine's clock a bops run's time
// may be and still count as a run made on a clock near right: the machine
// that claimed may run a little ahead, as gcSkew allows.
const ledgerRunSkew = gcSkew

// ledgerRuns is the one scan of a ledger-only claim's run: labels that the
// run it is reported by, pinned by and taken over by, and whether a run of
// it cannot be pinned, are read from. Of the labels validRun accepts, pin is
// the one a bops:claimed comment names (the run of the newest such comment,
// the lexically largest on a tie); else, with none named, the newest bops
// run (see runstate.IsID; such runs sort lexically in time order) whose time
// is not ahead of now by more than ledgerRunSkew; else the newest bops run;
// else the lexically largest label. So neither a hand-written label such as
// run:zzz nor a ULID-shaped one dated in the future (run:7ZZZ..., or a run
// from a clock far ahead) takes the place of the bops run that claimed.
// largest is the lexically largest of all the labels (empty only when every
// one is), and bad whether any fails validRun. comments are the bead's (nil
// when not read: the comment rule is then skipped); only their
// bops:claimed lines are read, by their run= field, whatever other fields
// they carry.
func ledgerRuns(i *ledger.Issue, comments []bdComment, now time.Time) (pin, largest string, bad bool) {
	labels := i.LabelsWithPrefix("run:")
	var named, current, newest string // see above
	var namedAt time.Time
	claimed := claimedRuns(comments, labels)
	for _, r := range labels {
		largest = max(largest, r)
		if !validRun(r) {
			bad = true
			continue
		}
		if at, ok := claimed[r]; ok && (named == "" || at.After(namedAt) || at.Equal(namedAt) && r > named) {
			named, namedAt = r, at
		}
		if t, ok := runstate.IDTime(r); ok {
			newest = max(newest, r)
			if !t.After(now.Add(ledgerRunSkew)) {
				current = max(current, r)
			}
		} else {
			pin = max(pin, r)
		}
	}
	switch {
	case named != "":
		pin = named
	case current != "":
		pin = current
	case newest != "":
		pin = newest
	}
	return pin, largest, bad
}

// claimedRuns maps each of runs that a bops:claimed comment names to when its
// newest such comment was written. A comment's run is its run= field, read
// as eventFields reads it, so a comment with fields added or reordered still
// names its run.
func claimedRuns(comments []bdComment, runs []string) map[string]time.Time {
	if len(comments) == 0 || len(runs) < 2 {
		return nil // one label is the pin whatever names it
	}
	want := make(map[string]bool, len(runs))
	for _, r := range runs {
		want[r] = true
	}
	out := map[string]time.Time{}
	for _, c := range comments {
		if !strings.HasPrefix(c.Text, evClaimed+" ") {
			continue
		}
		kind, f := eventFields(c.Text)
		r, ok := f["run"]
		if kind != evClaimed || !ok || noRun(r) || !want[r] {
			continue
		}
		if at, seen := out[r]; !seen || c.CreatedAt.After(at) {
			out[r] = c.CreatedAt
		}
	}
	return out
}

// ledgerRun is the run a ledger-only claim is reported, pinned and taken
// over by (see ledgerRuns): its pin, else the lexically largest of its run:
// labels (claim --force accepts any of them, but not an empty one, as the
// run judged). It is "" when the bead has no run: label, or only empty ones.
func ledgerRun(i *ledger.Issue, comments []bdComment, now time.Time) string {
	pin, largest, _ := ledgerRuns(i, comments, now)
	if pin != "" {
		return pin
	}
	return largest
}

// ledgerRunRead is ledgerRun for cur on this clock, reading its comments only
// when they can change the answer: when more than one of its run: labels can
// be pinned. Comments the show already read (CommentsRead) serve, with the
// created_at it printed (a time that does not parse is zero, which ties);
// else they are read. A read that fails leaves the comment rule out, so the
// run is the one the labels alone give.
func (e *Env) ledgerRunRead(ctx context.Context, cur *ledger.Issue) string {
	var comments []bdComment
	n := 0
	for _, r := range cur.LabelsWithPrefix("run:") {
		if validRun(r) {
			n++
		}
	}
	switch {
	case n < 2:
	case cur.CommentsRead:
		for _, c := range cur.Comments {
			at, _ := time.Parse(time.RFC3339Nano, c.CreatedAt)
			comments = append(comments, bdComment{Text: c.Text, CreatedAt: at})
		}
	default:
		comments, _ = e.comments(ctx, cur.ID) // only the run's choice rests on it; see above
	}
	return ledgerRun(cur, comments, e.now())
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

// machineFileWarning adds a warning when the machine file cannot be used
// (runstate.MachineFileProblem). The message names the file, quoted, and the
// fix; it holds no bead id, so none needs lock.ShowID.
func machineFileWarning(warnings *[]string) {
	if path, err := runstate.MachineFileProblem(); err != nil {
		*warnings = append(*warnings, lock.Scrub(fmt.Sprintf("machine file %q cannot be used (%v), so machine= is the hostname and claims written under its id read as another machine's; fix: restore it from a copy, or remove it so bops makes a new id (claims written under the old one then read as another machine's)", path, err)))
	}
}

// claimedOnThisMachine is anyClaimedHere for every name this machine has
// (runstate.MachineNames: its id and its hostnames, so a comment written
// before the machine id or before a hostname change still counts), and for
// the run's recorded machine, which may be none of them (bops-3y72).
func claimedOnThisMachine(comments []bdComment, runs []string, recorded string) bool {
	if !hasRun(runs) {
		return false
	}
	names := runstate.MachineNames()
	if recorded != "" && !slices.Contains(names, recorded) {
		names = append(names, recorded)
	}
	for _, n := range names {
		if anyClaimedHere(comments, runs, n) {
			return true
		}
	}
	return false
}

// anyClaimedHere reports whether the bops:claimed comment of any run in runs
// (see noRun) names machine on its first line; it covers runs whose
// worktree, and so whose state, is gone. It reads each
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
