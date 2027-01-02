package intent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// The window and limit of a ledger-wide history when none is given.
const (
	HistorySince = 24 * time.Hour
	HistoryLimit = 50
)

// HistoryOpts selects what `bops history` lists.
type HistoryOpts struct {
	ID    string        // one bead; "" for the whole ledger
	Since time.Duration // events no older than this; 0 for any age
	Limit int           // at most this many, the newest; 0 for all
}

// Event is one event comment (SPEC §3.2) on a bead. Everything but ID is
// ledger text anyone with write access can set.
type Event struct {
	ID    string    `json:"id"`
	At    time.Time `json:"at"`
	Event string    `json:"event"` // claimed, note, landed or released
	Run   string    `json:"run"`
	// Actor and Machine are on a claim only: no other event records them.
	Actor   string `json:"actor,omitempty"`
	Machine string `json:"machine,omitempty"`
	// Takeover and Resumed are the run a claim took the bead over from.
	Takeover string `json:"takeover,omitempty"`
	Resumed  string `json:"resumed,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Ref      string `json:"ref,omitempty"`
	SHA      string `json:"sha,omitempty"`
	// RecordedAt is when the comment was written, for a claim a later sync
	// recorded; At is then the claim's own time.
	RecordedAt *time.Time `json:"recorded_at,omitempty"`
}

// HistoryOut is the result of `bops history [<id>]`.
type HistoryOut struct {
	Events []Event `json:"events"`
	// Omitted counts the events in the window the limit left out.
	Omitted  int      `json:"omitted"`
	Warnings []string `json:"warnings"`
}

// History lists the events the ledger's comments record: one bead's in time
// order, or the whole ledger's newest first. It reads nothing but the local
// ledger, and writes nothing.
func History(ctx context.Context, env *Env, o HistoryOpts) (*HistoryOut, error) {
	out := &HistoryOut{Events: []Event{}, Warnings: []string{}}
	if o.ID != "" {
		comments, err := env.comments(ctx, o.ID)
		if err != nil {
			return nil, err
		}
		out.add(o.ID, comments)
	} else if err := env.ledgerHistory(ctx, out); err != nil {
		return nil, err
	}
	if o.Since > 0 {
		from := env.now().Add(-o.Since)
		out.Events = slices.DeleteFunc(out.Events, func(e Event) bool { return e.At.Before(from) })
	}
	// Stable: events of one second keep the order bd lists them in.
	slices.SortStableFunc(out.Events, func(a, b Event) int { return a.At.Compare(b.At) })
	if o.Limit > 0 && len(out.Events) > o.Limit {
		out.Omitted = len(out.Events) - o.Limit
		out.Events = out.Events[out.Omitted:]
	}
	if o.ID == "" {
		slices.Reverse(out.Events)
	}
	return out, nil
}

// ledgerHistory adds every bead's events. A comment does not change its
// bead's updated_at, so no bead with comments can be passed over as old: all
// of them are read, showBatch to a bd show. A batch that fails is a warning,
// unless none was read.
func (e *Env) ledgerHistory(ctx context.Context, out *HistoryOut) error {
	raw, err := e.BD.Run(ctx, "list", "--all", "--limit", "0", "--json")
	if err != nil {
		return err
	}
	beads, err := ledger.DecodeIssues(raw)
	if err != nil {
		return err
	}
	var ids []string
	for _, b := range beads {
		if b.CommentCount > 0 && lock.ValidateID(b.ID) == nil {
			ids = append(ids, b.ID)
		}
	}
	slices.Sort(ids) // so events of one second come in one order on every machine
	unread, read := 0, false
	var failed error
	for batch := range slices.Chunk(ids, showBatch) {
		raw, err := e.BD.Run(ctx, append(append([]string{"show"}, batch...), "--json", "--include-comments")...)
		var got []ledger.Issue
		if err == nil {
			got, err = ledger.DecodeIssues(raw)
		}
		if err != nil {
			failed = err
			unread += len(batch)
			continue
		}
		read = true
		whole := 0
		for _, b := range got {
			if len(b.Comments) >= b.CommentCount {
				whole++
			}
			comments := make([]bdComment, 0, len(b.Comments))
			for _, c := range b.Comments {
				at, _ := time.Parse(time.RFC3339, c.CreatedAt) // zero: add skips it
				comments = append(comments, bdComment{Text: c.Text, CreatedAt: at})
			}
			out.add(b.ID, comments)
		}
		unread += max(0, len(batch)-whole)
	}
	if failed != nil && !read {
		return failed
	}
	if unread > 0 {
		why := "bd did not list all their comments"
		if failed != nil {
			why = lock.Scrub(failed.Error())
		}
		out.Warnings = append(out.Warnings, fmt.Sprintf("history is incomplete: the comments of %d of %d beads were not read: %s", unread, len(ids), why))
	}
	return nil
}

// add appends the events among a bead's comments; any other comment is
// skipped.
func (o *HistoryOut) add(id string, comments []bdComment) {
	for _, c := range comments {
		if ev, ok := parseEvent(c); ok {
			ev.ID = id
			o.Events = append(o.Events, ev)
		}
	}
}

// parseEvent reads c as an event comment. Comments are text anyone can write,
// so one that lacks what its kind always carries (a run, a release's known
// reason, a land's ref) or has no time is no event, never a guess at one.
func parseEvent(c bdComment) (Event, bool) {
	kind, f := eventFields(c.Text)
	ev := Event{At: c.CreatedAt.UTC(), Event: strings.TrimPrefix(kind, "bops:"), Run: f["run"]}
	if c.CreatedAt.IsZero() || !validRun(ev.Run) {
		return ev, false
	}
	line, _, _ := strings.Cut(c.Text, "\n")
	switch kind {
	case evClaimed:
		// The actor is free text, spaces and key=value words included, so it
		// is what stands between actor= and the last machine=, and only the
		// fields after that are the claim's.
		_, rest, ok := strings.Cut(line, " actor=")
		at := strings.LastIndex(rest, " machine=")
		if !ok || at < 0 {
			return ev, false
		}
		ev.Actor = strings.TrimSpace(rest[:at])
		_, tail := eventFields("x" + rest[at:])
		ev.Machine, ev.Takeover, ev.Resumed = tail["machine"], tail["takeover"], tail["resumed"]
		if at := flooredClaimTime(c, claimFloor(ev.Run, time.Time{})).UTC(); !at.Equal(ev.At) {
			recorded := ev.At
			ev.At, ev.RecordedAt = at, &recorded
		}
	case evNote:
	case evLanded:
		if ev.Ref, ev.SHA = f["ref"], f["sha"]; ev.Ref == "" {
			return ev, false
		}
	case evReleased:
		if ev.Reason = f["reason"]; !slices.Contains(ReleaseReasons, ev.Reason) {
			return ev, false
		}
	default:
		return ev, false
	}
	return ev, true
}
