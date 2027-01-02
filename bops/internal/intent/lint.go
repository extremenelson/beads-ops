package intent

import (
	"fmt"
	"strings"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
)

// Rule is one workability rule result (SPEC.md §6).
type Rule struct {
	ID   string `json:"id"`
	Rule string `json:"rule"`
}

// LintResult is the verdict for one bead.
type LintResult struct {
	ID       string   `json:"id"`
	Workable bool     `json:"workable"`
	Fails    []Rule   `json:"fails"`
	Warns    []Rule   `json:"warns"`
	Passes   []string `json:"passes"`
}

// LintEnv is what the rules need beyond the bead itself.
type LintEnv struct {
	Pool        string
	Caps        map[string]bool
	Now         time.Time
	StaleAfter  time.Duration // a run: label with no heartbeat for this long is stale
	HoldFor     time.Duration // how long bops:hold cools off; zero means defaultHold
	MaxBodySize int
	Strict      bool
	// BlockingLabels are the repo's labels that take a bead out of the pool
	// (config blocking_labels, W15).
	BlockingLabels []string
	// OpenGates maps bead id -> ids of unsatisfied gates (nil when unknown).
	OpenGates map[string][]string
}

// LabelNeedsHuman takes a bead out of every autonomous loop until a person
// removes it (SPEC.md §2, PROCESS.md row 8). bops writes only this spelling.
const LabelNeedsHuman = "needs-human"

// LegacyLabelNeedsHuman is the spelling bops wrote before bops-cgw. Every
// read treats it as LabelNeedsHuman, so beads released --reason human under
// the old spelling stay out of the pool. Drop it, and its checks in
// needsHuman and unmetCaps, once no ledger carries it (PROCESS.md has the
// relabel command).
const LegacyLabelNeedsHuman = "needs:human"

// needsHuman reports either spelling of the needs-human label.
func needsHuman(i *ledger.Issue) bool {
	return i.HasLabel(LabelNeedsHuman) || i.HasLabel(LegacyLabelNeedsHuman)
}

const (
	defaultMaxBody = 8 * 1024
	defaultHold    = 120 * time.Minute // SPEC §3.1 hold_minutes default
)

// Lint evaluates the rules of SPEC §6 that one bead can answer. W09 is a
// warning from note, W14 is next's, and W10 and W11 are not implemented. W17
// is judged only when the bead was read with its comments (CommentsRead).
func Lint(i *ledger.Issue, env LintEnv) LintResult {
	r := LintResult{ID: i.ID, Fails: []Rule{}, Warns: []Rule{}, Passes: []string{}}
	fail := func(id, msg string) { r.Fails = append(r.Fails, Rule{id, msg}) }
	warn := func(id, msg string) {
		if env.Strict {
			r.Fails = append(r.Fails, Rule{id, msg})
		} else {
			r.Warns = append(r.Warns, Rule{id, msg})
		}
	}
	pass := func(id string) { r.Passes = append(r.Passes, id) }

	if strings.TrimSpace(i.AcceptanceCriteria) == "" {
		fail("W01", "no acceptance criteria")
	} else {
		pass("W01")
	}
	switch i.Status {
	case "open", "ready":
		pass("W02")
	default:
		fail("W02", "status "+i.Status+" does not permit work")
	}
	if needsHuman(i) {
		fail("W03", "labelled "+LabelNeedsHuman)
	} else {
		pass("W03")
	}
	if unmet := unmetCaps(i, env.Caps); len(unmet) > 0 {
		fail("W04", "needs capabilities this run lacks: "+strings.Join(unmet, ","))
	} else {
		pass("W04")
	}
	if g := env.OpenGates[i.ID]; len(g) > 0 {
		fail("W05", "open gates: "+strings.Join(showIDs(g), ","))
	} else {
		pass("W05")
	}
	if runs := i.LabelsWithPrefix("run:"); len(runs) > 0 || i.Assignee != "" {
		if isStale(i, env) {
			warn("W06s", "claimed by a stale run ("+describeClaim(i)+")")
		} else {
			fail("W06", "claimed by a live run ("+describeClaim(i)+")")
		}
	} else {
		pass("W06")
	}
	if i.Parent == "" && i.IssueType != "epic" {
		warn("W07", "no parent epic")
	} else {
		pass("W07")
	}
	max := env.MaxBodySize
	if max == 0 {
		max = defaultMaxBody
	}
	if n := len(i.Description); n > max {
		warn("W08", fmt.Sprintf("body is %d bytes (> %d)", n, max))
	} else {
		pass("W08")
	}
	// W09 (NEXT: paragraph) and W10 (duplicate title) need comments / the
	// full list and are evaluated by callers that have them; W11 by bd.
	if i.HasLabel("bops:hold") && holdActive(i, env) {
		fail("W12", "labelled bops:hold (cooling off)")
	} else {
		pass("W12")
	}
	// A run serves exactly one pool; unlabelled beads are the default pool.
	if env.Pool != "" {
		pools := i.LabelsWithPrefix("pool:")
		if !contains(pools, env.Pool) {
			fail("W13", "not in pool "+env.Pool+" (bead pools: "+strings.Join(pools, ",")+")")
		} else {
			pass("W13")
		}
	} else if pools := i.LabelsWithPrefix("pool:"); len(pools) > 0 {
		fail("W13", "bead is in pool "+strings.Join(pools, ",")+"; this run serves the default pool")
	} else {
		pass("W13")
	}
	if l := blockingLabel(i, env.BlockingLabels); l != "" {
		fail("W15", "labelled "+l+", a blocking label (config blocking_labels)")
	} else {
		pass("W15")
	}
	if ps := touchesPitfalls(i); len(ps) > 0 {
		warn("W16", "touches: label not matched as written: "+strings.Join(ps, "; "))
	} else {
		pass("W16")
	}
	if i.CommentsRead {
		if w := givenBackWarning(i.Comments); w != "" {
			warn("W17", w)
		} else {
			pass("W17")
		}
	}
	r.Workable = len(r.Fails) == 0
	return r
}

// givenBackMax is how many times a bead may go back to the pool before W17
// asks whether the bead itself is wrong.
const givenBackMax = 2

// givenBackWarning is W17's message for a bead with these comments, "" when
// it has not been given back givenBackMax times. It counts the releases for
// scope or abandoned (a reap's included) since the last done one: a human or
// blocked release waits for something else, and work that landed shows the
// bead could be done. An op id counts once, so a release whose comment was
// written twice is one.
func givenBackWarning(comments []ledger.Comment) string {
	ops, n, last := map[string]bool{}, 0, ""
	for _, c := range comments {
		kind, f := eventFields(c.Text)
		if kind != evReleased {
			continue
		}
		switch r := f["reason"]; r {
		case "done":
			clear(ops)
			n, last = 0, ""
		case "scope", "abandoned":
			if op := f["op"]; op != "" {
				if ops[op] {
					continue
				}
				ops[op] = true
			}
			n, last = n+1, r
		}
	}
	if n < givenBackMax {
		return ""
	}
	return fmt.Sprintf("given back %d times without landing (last: %s): read why in bd comments, and fix or split the bead before another run tries", n, last)
}

// blockingLabel is the first of blocking that the bead carries, or "".
func blockingLabel(i *ledger.Issue, blocking []string) string {
	for _, l := range blocking {
		if i.HasLabel(l) {
			return l
		}
	}
	return ""
}

func unmetCaps(i *ledger.Issue, have map[string]bool) []string {
	var out []string
	for _, c := range i.LabelsWithPrefix("needs:") {
		if "needs:"+c == LegacyLabelNeedsHuman { // W03's, not a capability
			continue
		}
		if !have[c] {
			out = append(out, c)
		}
	}
	return out
}

// holdActive reports whether a bops:hold label is still cooling off. A label
// has no timestamp of its own, so the window runs from the bead's updated_at;
// a later write extends the hold, and a bead with no timestamp stays held.
func holdActive(i *ledger.Issue, env LintEnv) bool {
	hold := env.HoldFor
	if hold == 0 {
		hold = defaultHold
	}
	return i.UpdatedAt.IsZero() || env.Now.Sub(i.UpdatedAt) < hold
}

func isStale(i *ledger.Issue, env LintEnv) bool {
	if env.StaleAfter == 0 {
		return false
	}
	last := i.UpdatedAt
	if i.HeartbeatAt != nil && i.HeartbeatAt.After(last) {
		last = *i.HeartbeatAt
	}
	if i.LeaseExpiresAt != nil && i.LeaseExpiresAt.Before(env.Now) && env.Now.Sub(last) > env.StaleAfter {
		return true
	}
	return env.Now.Sub(last) > env.StaleAfter
}

func describeClaim(i *ledger.Issue) string {
	parts := []string{}
	if i.Assignee != "" {
		parts = append(parts, "assignee="+ShowActor(i.Assignee))
	}
	for _, r := range i.LabelsWithPrefix("run:") {
		parts = append(parts, "run="+orDash(ShowRun(r)))
	}
	return strings.Join(parts, " ")
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}
