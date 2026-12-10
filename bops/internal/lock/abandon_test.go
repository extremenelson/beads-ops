package lock

import (
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// atJournal is a memJournal that abandons a write by its sha, as
// runstate.Store does, and records which form each abandon took.
type atJournal struct {
	*memJournal
	at    []string
	plain int
}

func (j *atJournal) AbandonAt(id, sha string) error {
	j.at = append(j.at, sha)
	return j.memJournal.Abandon(id)
}

func (j *atJournal) Abandon(id string) error {
	j.plain++
	return j.memJournal.Abandon(id)
}

// Settle abandons a write that did not land by its own sha, through
// AbandonAt where the journal has it, so a sibling's write journalled on
// the same hold since is not cleared; a journal without it is given
// Abandon (bops-1005).
func TestSettleAbandonsTheWriteBySHA(t *testing.T) {
	const intended = "0123456789abcdef0123456789abcdef01234567"
	s := client(t, bare(t), "A")
	sha := acquire(t, s, "x-1")
	for _, tc := range []struct {
		name  string
		entry runstate.Entry
		live  string
		want  Reconcile
	}{
		{"pushing", runstate.Entry{Phase: runstate.PhasePushing, Intended: intended}, "", Discarded},
		{"kept", runstate.Entry{Phase: runstate.PhaseHeld, SHA: sha, Intended: intended}, sha, Kept},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := &atJournal{memJournal: newJournal()}
			j.entries["x-1"] = tc.entry
			l := *s.lock
			l.Journal = j
			if got, err := l.Settle("x-1", tc.live); err != nil || got != tc.want {
				t.Fatalf("settle = %s, %v; want %s", got, err, tc.want)
			}
			if len(j.at) != 1 || j.at[0] != intended || j.plain != 0 {
				t.Errorf("AbandonAt %q, Abandon %d times; want AbandonAt of %s only", j.at, j.plain, intended)
			}
		})
	}
	t.Run("no AbandonAt", func(t *testing.T) {
		j := newJournal()
		j.entries["x-1"] = runstate.Entry{Phase: runstate.PhaseHeld, SHA: sha, Intended: intended}
		l := *s.lock
		l.Journal = j
		if got, err := l.Settle("x-1", sha); err != nil || got != Kept {
			t.Fatalf("settle = %s, %v; want kept", got, err)
		}
		if e := j.entries["x-1"]; e.Intended != "" || e.SHA != sha {
			t.Errorf("hold = %+v; want its write abandoned through Abandon", e)
		}
	})
}
