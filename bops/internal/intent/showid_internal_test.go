package intent

import (
	"context"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// argvBD records every bd call and answers none.
type argvBD struct{ calls [][]string }

func (b *argvBD) Run(_ context.Context, args ...string) ([]byte, error) {
	b.calls = append(b.calls, args)
	return nil, nil
}

// show and comments refuse an id that is not a valid bead id before bd runs,
// so no caller can hand bd a flag or put the raw id into bd's error.
func TestShowAndCommentsRefuseAnInvalidIDBeforeBD(t *testing.T) {
	for _, id := range []string{"x;$(id)", `a\b`, "-x-1"} {
		bd := &argvBD{}
		e := &Env{BD: bd}
		if _, err := e.show(context.Background(), id); lock.CodeOf(err) != lock.CodeBadID {
			t.Errorf("show(%q) = %v, want bad_id", id, err)
		}
		if _, err := e.comments(context.Background(), id); lock.CodeOf(err) != lock.CodeBadID {
			t.Errorf("comments(%q) = %v, want bad_id", id, err)
		}
		if len(bd.calls) != 0 {
			t.Errorf("%q reached bd: %q", id, bd.calls)
		}
	}
}

// A run or actor a shell would act on shows escaped, with no byte a shell
// acts on, and never parses back as a pinnable run; a plain one shows as is.
func TestShowRunAndActor(t *testing.T) {
	for run, want := range map[string]string{
		"01M8T1H4KYCMNN88N8FJ1CEB1P": "01M8T1H4KYCMNN88N8FJ1CEB1P",
		"run:a.b_c-d":                "run:a.b_c-d",
		"-":                          "-",
		"":                           "",
		"a:$(id)":                    `invalid-run:a\x3a\x24\x28id\x29`,
		"x y`z`":                     `invalid-run:x\x20y\x60z\x60`,
	} {
		if got := ShowRun(run); got != want {
			t.Errorf("ShowRun(%q) = %s, want %s", run, got, want)
		}
	}
	if got := ShowRun(strings.Repeat("a", 129)); validRun(got) || !strings.HasPrefix(got, "invalid-run:") {
		t.Errorf("long run shown as %s", got)
	}
	for actor, want := range map[string]string{
		"Alex Nelson":          "Alex Nelson",
		"José-María_2 a.b@c+d": "José-María_2 a.b@c+d",
		"O'Brien":              `invalid-actor:O\x27Brien`,
		"a;b|c&d$e`f`g\"h\\":   `invalid-actor:a\x3bb\x7cc\x26d\x24e\x60f\x60g\x22h\x5c`,
		"x\u202ey\x1b":         `invalid-actor:x\xe2\x80\xaey\x1b`,
		"alice\u3164":          `invalid-actor:alice\xe3\x85\xa4`,
		"a\ufe0fb":             `invalid-actor:a\xef\xb8\x8fb`,
		"invalid-actor:x":      `invalid-actor:invalid-actor\x3ax`,
		"a;b c":                `invalid-actor:a\x3bb\x20c`,
		" alice":               `invalid-actor:\x20alice`,
		"   ":                  `invalid-actor:\x20\x20\x20`,
		"a  b":                 `invalid-actor:a\x20\x20b`,
		"a\u20dd":              `invalid-actor:a\xe2\x83\x9d`,
		"a\u0301\u0301\u0301":  `invalid-actor:a\xcc\x81\xcc\x81\xcc\x81`,
		"a \u0301b":            `invalid-actor:a\x20\xcc\x81b`,
		"a-\u0301":             `invalid-actor:a-\xcc\x81`,
		"\u0301a":              `invalid-actor:\xcc\x81a`,
		"Nguye\u0302\u0303n":   "Nguye\u0302\u0303n",
		"a\U00016fe4":          `invalid-actor:a\xf0\x96\xbf\xa4`,
	} {
		if got := ShowActor(actor); got != want {
			t.Errorf("ShowActor(%q) = %s, want %s", actor, got, want)
		}
	}
	if a := strings.Repeat("a", 128); ShowActor(a) != a {
		t.Errorf("128-byte actor altered: %s", ShowActor(a))
	}
	if got := ShowActor(strings.Repeat("a", 129)); !strings.HasPrefix(got, "invalid-actor:") || !strings.Contains(got, "...sha256-") {
		t.Errorf("129-byte actor shown as %s", got)
	}
	if got := ShowRun("invalid-run:abc"); got != `invalid-run:invalid-run\x3aabc` {
		t.Errorf("run mimicking the escaped form shown as %s", got)
	}
}

// ShowBranch leaves a plain branch name as it is and escapes one holding a
// character a shell acts on, or that mimics the escaped form.
func TestShowBranch(t *testing.T) {
	for name, want := range map[string]string{
		"work/x-1":           "work/x-1",
		"fix/a_b.c+d@e":      "fix/a_b.c+d@e",
		"":                   "",
		"x-1;$(id)":          `invalid-branch:x-1\x3b\x24\x28id\x29`,
		"x-1`id`|&<>'\"!#*~": `invalid-branch:x-1\x60id\x60\x7c\x26\x3c\x3e\x27\x22\x21\x23\x2a\x7e`,
		"x-1\u202e":          `invalid-branch:x-1\xe2\x80\xae`,
		"invalid-branch:x":   `invalid-branch:invalid-branch\x3ax`,
		"-x":                 "invalid-branch:-x", // read as an option
	} {
		if got := ShowBranch(name); got != want {
			t.Errorf("ShowBranch(%q) = %s, want %s", name, got, want)
		}
	}
	if b := strings.Repeat("a", 128); ShowBranch(b) != b {
		t.Errorf("128-byte branch altered")
	}
	if got := ShowBranch(strings.Repeat("a", 129)); !strings.HasPrefix(got, "invalid-branch:") {
		t.Errorf("129-byte branch shown as %s", got)
	}
	for name, want := range map[string]string{
		"box-1.example_net": "box-1.example_net",
		"":                  "",
		"box;$(id)":         `invalid-machine:box\x3b\x24\x28id\x29`,
		"a/b@c":             `invalid-machine:a\x2fb\x40c`,
		"-box":              "invalid-machine:-box",
	} {
		if got := ShowMachine(name); got != want {
			t.Errorf("ShowMachine(%q) = %s, want %s", name, got, want)
		}
	}
}

// resume's refusals name the ref's actor and run in a form no shell acts on.
func TestResumeRefusalEscapesShellHolder(t *testing.T) {
	for _, tc := range []struct {
		ref  lock.Ref
		want string
	}{
		{lock.Ref{Message: lock.Message{State: lock.StateHeld, Actor: "a;$(id)"}}, `held by invalid-actor:a\x3b\x24\x28id\x29;`},
		{lock.Ref{Message: lock.Message{State: lock.StateLanding, Actor: "a|b"}}, `only invalid-actor:a\x7cb can resume`},
		{lock.Ref{Message: lock.Message{State: lock.StateHeld, Actor: "me", Run: "R`id`"}}, `held by run invalid-run:R\x60id\x60 on a machine`},
		{lock.Ref{Message: lock.Message{State: lock.StateHeld, Actor: "me", Run: "R&x", Machine: "m"}}, `held by run invalid-run:R\x26x on this machine`},
	} {
		if got := resumeRefusal(&tc.ref, "me", "m"); !strings.Contains(got, tc.want) {
			t.Errorf("resumeRefusal(%+v) = %q, want %s", tc.ref, got, tc.want)
		}
	}
}

// claim --resume's put-back warning names the ref's machine, and W06 the
// ledger's assignee and run labels, in a form no shell acts on.
func TestPutBackWarningAndW06EscapeShellText(t *testing.T) {
	if got := heldPutBackWarning("far;$(id)"); !strings.Contains(got, `machine invalid-machine:far\x3b\x24\x28id\x29's hold`) || strings.Contains(got, "$(") {
		t.Errorf("put-back warning = %q", got)
	}
	if got := heldPutBackWarning(""); !strings.Contains(got, "machine -'s hold") {
		t.Errorf("put-back warning, no machine = %q", got)
	}
	r := Lint(&ledger.Issue{ID: "x-1", Status: "open", AcceptanceCriteria: "ac", Assignee: "a;$(id)", Labels: []string{"run:R`id`"}}, LintEnv{})
	var w06 string
	for _, f := range r.Fails {
		if f.ID == "W06" {
			w06 = f.Rule
		}
	}
	if !strings.Contains(w06, `assignee=invalid-actor:a\x3b\x24\x28id\x29 run=invalid-run:R\x60id\x60`) || strings.ContainsAny(w06, "$`") {
		t.Errorf("W06 = %q (fails %+v)", w06, r.Fails)
	}
}
