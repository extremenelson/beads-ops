package intent

import (
	"context"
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
