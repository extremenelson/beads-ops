package intent

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

func TestTouchRoot(t *testing.T) {
	for in, want := range map[string]string{
		"bops/intent.go":           "bops/intent.go",
		"./bops/internal/":         "bops/internal",
		"/docs":                    "docs",
		`bops\cmd\main.go`:         "bops/cmd/main.go",
		"bops/internal/*.go":       "bops/internal",
		"bops/**/x.go":             "bops",
		"*":                        ".",
		"a/../b":                   "b",
		"..":                       ".",
		"../other/x":               ".", // out of the repo: everything, not other/x
		"a/../../x":                ".",
		"app/[slug]/page.tsx":      "app",
		"docs/[A-Z]*.md":           "docs",
		"bops/{cmd,internal}/x.go": "bops",
	} {
		if got := touchRoot(in); got != want {
			t.Errorf("touchRoot(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTouchesOverlap(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"bops/internal/intent/intent.go", "bops/internal/intent/intent.go", true},
		{"bops/internal/intent/", "bops/internal/intent/status.go", true},
		{"bops/internal/intent/status.go", "bops/internal", true},
		{"bops/*.go", "bops/cmd/bops/main.go", true},
		{"*", "docs/PROCESS.md", true},
		{"docs/PROCESS.md", "docs/COMMANDS.md", false},
		{"bops/internal/intent", "bops/internal/intents", false}, // a segment boundary, not a string prefix
		{"bops/int", "bops/internal/x.go", false},
		{"docs/", "bops/", false},
	} {
		if got := touchesOverlap(tc.a, tc.b); got != tc.want {
			t.Errorf("touchesOverlap(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
		if got := touchesOverlap(tc.b, tc.a); got != tc.want {
			t.Errorf("touchesOverlap(%q, %q) = %v, want %v (not symmetric)", tc.b, tc.a, got, tc.want)
		}
	}
}

func TestConflictSkipsTheBeadItselfAndIsStable(t *testing.T) {
	live := map[string][]string{"x-1": {"docs/"}, "x-2": {"docs/a.md"}, "x-3": {"bops/"}}
	order := []string{"x-1", "x-2", "x-3"}
	if got := conflict("x-1", []string{"docs/"}, live, order, "claimed", nil); got != "touches: docs/ overlaps docs/a.md of claimed x-2" {
		t.Errorf("conflict = %q", got)
	}
	if got := conflict("x-9", []string{"cmd/"}, live, order, "claimed", nil); got != "" {
		t.Errorf("conflict = %q, want none", got)
	}
	if got := conflict("x-9", nil, live, order, "claimed", nil); got != "" {
		t.Errorf("a bead with no touches conflicts: %q", got)
	}
}

// Only claims count: an in-progress bead nobody holds does not, a landing one
// does, and a ref counts only while held or landing and only with a bead to
// read its labels from.
func TestLiveTouchesOnlyLiveClaims(t *testing.T) {
	inProgress := []ledger.Issue{
		{ID: "x-bare", Labels: []string{"touches:docs/"}},
		{ID: "x-land", Labels: []string{"bops:landing", "touches:bops/"}},
		{ID: "x-run", Labels: []string{"run:R", "touches:cmd/"}},
		{ID: "x-who", Assignee: "a", Labels: []string{"touches:lib/"}},
		{ID: "x-none", Assignee: "a"},
	}
	ready := []ledger.Issue{
		{ID: "x-held", Labels: []string{"touches:web/"}},
		{ID: "x-gone", Labels: []string{"touches:old/"}},
	}
	refs := map[string]lock.Ref{
		"x-held":  {ID: "x-held", Message: lock.Message{State: lock.StateHeld}},
		"x-gone":  {ID: "x-gone", Message: lock.Message{State: ""}},
		"x-ghost": {ID: "x-ghost", Message: lock.Message{State: lock.StateHeld}}, // in neither list
		"x-bare":  {ID: "x-bare", Message: lock.Message{State: lock.StateLanding}},
	}
	got := liveTouches(inProgress, ready, refs)
	want := map[string][]string{"x-land": {"bops/"}, "x-run": {"cmd/"}, "x-who": {"lib/"}, "x-held": {"web/"}, "x-bare": {"docs/"}}
	if len(got) != len(want) {
		t.Fatalf("live = %v, want %v", got, want)
	}
	for id, w := range want {
		if !slices.Equal(got[id], w) {
			t.Errorf("%s: %v, want %v", id, got[id], w)
		}
	}
	if _, ok := liveTouches(inProgress[:1], nil, nil)["x-bare"]; ok {
		t.Error("an in-progress bead with no claim and no ref counts as live")
	}
}

// An empty touches: label declares nothing; it does not cover the repo.
func TestTouchesDropsEmptyLabels(t *testing.T) {
	i := ledger.Issue{Labels: []string{"touches:", "touches:  ", "touches: docs/ ", "needs:gpu"}}
	if got := touches(&i); !slices.Equal(got, []string{"docs/"}) {
		t.Errorf("touches = %v, want [docs/]", got)
	}
}

// A claim is stale by its held ref's age when it has one, a landing ref or a
// ref-less bops:landing claim never, a ledger claim with no ref by W06s's
// rule, and none when the refs could not be read; a stale claim's overlap says
// so and a fresh one's does not.
func TestStaleLive(t *testing.T) {
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	old, recent := now.Add(-3*time.Hour), now.Add(-10*time.Minute)
	lenv := LintEnv{Now: now, StaleAfter: 2 * time.Hour}
	inProgress := []ledger.Issue{
		{ID: "x-oldref", Assignee: "a", UpdatedAt: recent},
		{ID: "x-newref", Assignee: "a", UpdatedAt: old}, // the ref's age wins
		{ID: "x-ledgerold", Assignee: "a", UpdatedAt: old},
		{ID: "x-ledgernew", Assignee: "a", UpdatedAt: recent},
		{ID: "x-landlabel", Labels: []string{"bops:landing"}, UpdatedAt: old},
		{ID: "x-landheld", Labels: []string{"bops:landing"}, UpdatedAt: recent}, // a held ref is judged by its age, as bops stale does
	}
	refs := map[string]lock.Ref{
		"x-oldref":   {ID: "x-oldref", Message: lock.Message{State: lock.StateHeld, At: old}},
		"x-newref":   {ID: "x-newref", Message: lock.Message{State: lock.StateHeld, At: recent}},
		"x-landref":  {ID: "x-landref", Message: lock.Message{State: lock.StateLanding, At: old}},
		"x-future":   {ID: "x-future", Message: lock.Message{State: lock.StateHeld, At: now.Add(time.Hour)}},
		"x-landheld": {ID: "x-landheld", Message: lock.Message{State: lock.StateHeld, At: old}},
	}
	live := map[string][]string{}
	for _, id := range []string{"x-oldref", "x-newref", "x-ledgerold", "x-ledgernew", "x-landlabel", "x-landref", "x-future", "x-landheld"} {
		live[id] = []string{"docs/"}
	}
	if unread := staleLive(live, inProgress, nil, false, lenv); len(unread) != 0 {
		t.Errorf("claim refs unread, yet stale = %v", unread)
	}
	got := staleLive(live, inProgress, refs, true, lenv)
	for id, want := range map[string]bool{"x-oldref": true, "x-newref": false, "x-ledgerold": true, "x-ledgernew": false, "x-landlabel": false, "x-landref": false, "x-future": false, "x-landheld": true} {
		if got[id] != want {
			t.Errorf("%s stale = %v, want %v", id, got[id], want)
		}
	}

	order := []string{"x-ledgerold", "x-newref"}
	if w := conflict("x-9", []string{"docs/a.md"}, live, order, "claimed", got); w != "touches: docs/a.md overlaps docs/ of claimed x-ledgerold (stale, still counted; see bops stale)" {
		t.Errorf("stale conflict = %q", w)
	}
	if w := conflict("x-9", []string{"docs/a.md"}, live, order[1:], "claimed", got); w != "touches: docs/a.md overlaps docs/ of claimed x-newref" {
		t.Errorf("fresh conflict = %q", w)
	}
}

// Every spelling that widens to the whole repo warns, once per claim, and a
// narrower path does not.
func TestWholeRepoWarnings(t *testing.T) {
	live := map[string][]string{
		"x-star":   {"docs/", "*"},
		"x-slash":  {"/"},
		"x-escape": {"../other/x", ".."},
		"x-brace":  {"{bops,docs}/x.go"},
		"x-glob1":  {"[a-z]*/x"},
		"x-narrow": {"bops/*.go", "docs/"},
	}
	order := []string{"x-brace", "x-escape", "x-glob1", "x-narrow", "x-slash", "x-star"}
	got := wholeRepoWarnings(live, order, "claimed")
	want := []string{
		"touches:{bops,docs}/x.go of claimed x-brace covers the whole repo",
		"touches:../other/x of claimed x-escape covers the whole repo",
		"touches:[a-z]*/x of claimed x-glob1 covers the whole repo",
		"touches:/ of claimed x-slash covers the whole repo",
		"touches:* of claimed x-star covers the whole repo",
	}
	if len(got) != len(want) {
		t.Fatalf("warnings = %q", got)
	}
	for k := range want {
		if !strings.HasPrefix(got[k], want[k]) || !strings.HasSuffix(got[k], "leaves out every candidate that declares touches:") {
			t.Errorf("warning %d = %q, want %q...", k, got[k], want[k])
		}
	}
}

// Only spellings that never match as meant are pitfalls: another case is
// another path (paths are case-sensitive, as in git), and "/" is the whole
// repo, which next warns on separately.
func TestTouchesPitfalls(t *testing.T) {
	for label, want := range map[string]string{
		"touches:/abs/x":     "touches:/abs/x (absolute: paths are repo-relative, so it is read as abs/x)",
		`touches:C:\repo\x`:  `touches:C:\repo\x (absolute: paths are repo-relative, so it is read as C:/repo/x)`,
		"touches:~/x":        "touches:~/x (~ is not expanded: paths are repo-relative, so it is read as ~/x)",
		"Touches:docs/":      "Touches:docs/ (not the touches: prefix, so it declares nothing)",
		"touch:docs/":        "touch:docs/ (not the touches: prefix, so it declares nothing)",
		"TOUCH:docs/":        "TOUCH:docs/ (not the touches: prefix, so it declares nothing)",
		"touches:./~/x":      "touches:./~/x (~ is not expanded: paths are repo-relative, so it is read as ~/x)",
		"touched:2026-12-01": "",
		"touches:.//x":       "",
		"touches :docs/":     "touches :docs/ (not the touches: prefix, so it declares nothing)",
		"touches:Docs/X.md":  "",
		"touches:/":          "",
		"touches:./docs/":    "",
		"touches:docs/~x":    "",
		"touchesdocs/":       "",
		"pool:touches":       "",
		"needs:touches:/abs": "",
	} {
		got := touchesPitfalls(&ledger.Issue{Labels: []string{label}})
		if want == "" && len(got) != 0 || want != "" && !slices.Equal(got, []string{want}) {
			t.Errorf("touchesPitfalls(%q) = %q, want %q", label, got, want)
		}
	}
}

// W16 warns on a pitfall and passes otherwise; --strict makes it fail.
func TestLintW16(t *testing.T) {
	i := &ledger.Issue{ID: "x-1", Status: "open", AcceptanceCriteria: "ac", Parent: "x-e", Labels: []string{"touches:docs/", "Touches:bops/", "touches:/etc/x"}}
	r := Lint(i, LintEnv{})
	want := Rule{"W16", "touches: label not matched as written: Touches:bops/ (not the touches: prefix, so it declares nothing); touches:/etc/x (absolute: paths are repo-relative, so it is read as etc/x)"}
	if !r.Workable || !slices.Equal(r.Warns, []Rule{want}) {
		t.Errorf("lint = %+v, want workable with %+v", r, want)
	}
	if r := Lint(i, LintEnv{Strict: true}); r.Workable || !slices.Contains(r.Fails, want) {
		t.Errorf("strict lint = %+v", r)
	}
	i.Labels = []string{"touches:docs/"}
	if r := Lint(i, LintEnv{}); len(r.Warns) != 0 || !slices.Contains(r.Passes, "W16") {
		t.Errorf("clean lint = %+v", r)
	}
}
