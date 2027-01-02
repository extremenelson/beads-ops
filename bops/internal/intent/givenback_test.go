package intent_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/ledger"
)

func released(reason, op string) string {
	return "bops:released run=01M7AWMGT9QKRY2YVF4YWA0VKZ reason=" + reason + " op=" + op
}

// W17 warns of a bead given back twice without landing. Only scope and
// abandoned releases count, each op once, and a done release starts over.
func TestLintWarnsOfABeadGivenBackRepeatedly(t *testing.T) {
	for _, tc := range []struct {
		name     string
		comments []string
		warns    bool
	}{
		{"none", nil, false},
		{"once", []string{released("scope", "a")}, false},
		{"twice", []string{released("scope", "a"), released("abandoned", "b")}, true},
		{"twice, with text", []string{released("scope", "a") + "\ntoo big", released("scope", "b") + "\nstill too big"}, true},
		{"one release written twice", []string{released("scope", "a"), released("scope", "a")}, false},
		{"waiting, not given back", []string{released("human", "a"), released("blocked", "b"), released("human", "c")}, false},
		{"landed since", []string{released("scope", "a"), released("scope", "b"), released("done", "c"), released("scope", "d")}, false},
		{"only quoted in a note", []string{"bops:note run=R\n" + released("scope", "a"), "see " + released("scope", "b")}, false},
	} {
		i := &ledger.Issue{ID: "x-1", Status: "open", AcceptanceCriteria: "ac", Parent: "x-0", CommentsRead: true}
		for _, c := range tc.comments {
			i.Comments = append(i.Comments, ledger.Comment{Text: c})
		}
		r := intent.Lint(i, intent.LintEnv{})
		warned := slices.ContainsFunc(r.Warns, func(w intent.Rule) bool { return w.ID == "W17" })
		if warned != tc.warns || slices.Contains(r.Passes, "W17") == tc.warns || !r.Workable {
			t.Errorf("%s: warned %v, passes %v, workable %v; want warned %v, and workable either way", tc.name, warned, r.Passes, r.Workable, tc.warns)
		}
	}
	// Without the comments W17 is not judged, so it is not passed either.
	r := intent.Lint(&ledger.Issue{ID: "x-1", Status: "open", AcceptanceCriteria: "ac", CommentCount: 3}, intent.LintEnv{})
	if slices.Contains(r.Passes, "W17") || slices.ContainsFunc(r.Warns, func(w intent.Rule) bool { return w.ID == "W17" }) {
		t.Errorf("W17 judged without comments: %+v", r)
	}
}

// next shows W17 on the candidates it answers with, reading only those that
// have comments, in one call; the bead stays workable, and a failed read is a
// warning.
func TestNextShowsABeadGivenBackRepeatedly(t *testing.T) {
	bd := newBD()
	bd.add("x-1").Comments = []string{released("scope", "a"), released("scope", "b")}
	bd.add("x-2").Comments = []string{released("scope", "a")}
	bd.add("x-3")
	ready := []map[string]any{}
	for _, id := range []string{"x-1", "x-2", "x-3"} {
		n := bd.beads[id]
		n.Status, n.Acceptance = "open", "ac"
		ready = append(ready, bd.issue(id, n))
	}
	bd.ready, _ = json.Marshal(ready)
	a := client(t, bareRemote(t), "A", bd)
	bd.calls = nil
	out, err := intent.Next(bg, a.env, intent.NextOpts{N: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Candidates) != 3 {
		t.Fatalf("%+v", out)
	}
	for _, c := range out.Candidates {
		warned := slices.ContainsFunc(c.Why, func(w string) bool { return strings.HasPrefix(w, "W17 (warn): given back 2 times") })
		if warned != (c.ID == "x-1") || !c.Workable {
			t.Errorf("%s: workable %v, why %q", c.ID, c.Workable, c.Why)
		}
	}
	var shows [][]string
	for _, c := range bd.calls {
		if c[0] == "show" {
			shows = append(shows, c)
		}
	}
	if len(shows) != 1 || slices.Contains(shows[0], "x-3") {
		t.Errorf("want one show, of the beads with comments only; got %q", shows)
	}

	bd.fail = func(args []string) error {
		if args[0] == "show" {
			return errors.New("boom")
		}
		return nil
	}
	out, err = intent.Next(bg, a.env, intent.NextOpts{N: 3})
	if err != nil || len(out.Candidates) != 3 || !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.HasPrefix(w, "W17 not checked") }) {
		t.Errorf("a failed read must only warn: %+v, %v", out, err)
	}
}

// session-start counts the beads that wait on a person, under either spelling
// of the label, closed ones left out.
func TestSessionStartCountsBeadsWaitingOnAPerson(t *testing.T) {
	bd := newBD()
	bd.add("x-1").Labels = []string{"needs-human"}
	bd.add("x-2").Labels = []string{"needs:human"}
	bd.add("x-3").Labels = []string{"needs-human"}
	bd.beads["x-3"].Status = "closed"
	bd.add("x-4")
	a := client(t, bareRemote(t), "A", bd)
	out, err := intent.SessionStart(bg, a.env)
	if err != nil {
		t.Fatal(err)
	}
	if out.NeedsHuman != 2 {
		t.Errorf("needs_human = %d, want 2: %+v", out.NeedsHuman, out)
	}
}
