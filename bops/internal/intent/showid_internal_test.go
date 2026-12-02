package intent

import (
	"context"
	"strings"
	"testing"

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
