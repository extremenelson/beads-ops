package intent

import (
	"context"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
)

// claimedAfter decides whether a run: label is another run's claim: only a
// claim dated after the hold's counts as newer, to the second, and where it
// cannot tell it says yes (bops-x9m6).
func TestClaimedAfterEdges(t *testing.T) {
	since := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	claim := func(run string, at time.Time) ledger.Comment {
		return ledger.Comment{Text: "bops:claimed run=" + run + " actor=a machine=m claim=0a0b0c0d0e0f", CreatedAt: at.Format(time.RFC3339Nano)}
	}
	cases := []struct {
		name     string
		comments []ledger.Comment
		since    time.Time
		want     bool
	}{
		{"claim at the hold's claim time", []ledger.Comment{claim("B", since)}, since, false},
		{"claim later in the same second", []ledger.Comment{claim("B", since.Add(900*time.Millisecond))}, since, false},
		{"claim a second after", []ledger.Comment{claim("B", since.Add(time.Second))}, since, true},
		{"claim a second before", []ledger.Comment{claim("B", since.Add(-time.Second))}, since, false},
		{"hold with no claim time", []ledger.Comment{claim("B", since.Add(-time.Hour))}, time.Time{}, true},
		{"no claim comment for the run", []ledger.Comment{claim("C", since.Add(-time.Hour))}, since, true},
		{"claim with no time", []ledger.Comment{{Text: claim("B", since).Text}}, since, true},
		{"untimed claim behind an older timed one", []ledger.Comment{claim("B", since.Add(-time.Hour)), {Text: claim("B", since).Text}}, since, true},
		{"older claim then newer claim of the run", []ledger.Comment{claim("B", since.Add(-time.Hour)), claim("B", since.Add(time.Minute))}, since, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cur := &ledger.Issue{ID: "x-1", Comments: c.comments, CommentsRead: true}
			if got := (&Env{}).claimedAfter(context.Background(), cur, "B", c.since); got != c.want {
				t.Errorf("claimedAfter = %v; want %v", got, c.want)
			}
		})
	}
}
