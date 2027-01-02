package intent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// histBD is a ledger of comments only: it answers the three reads history
// makes and fails the test on any other call.
type histBD struct {
	t     *testing.T
	beads map[string][][2]string // id -> created_at, text
	calls [][]string
	fail  func(args []string) error
	short string // a bead whose comments show leaves out
}

func (b *histBD) Run(_ context.Context, args ...string) ([]byte, error) {
	b.calls = append(b.calls, args)
	if b.fail != nil {
		if err := b.fail(args); err != nil {
			return nil, err
		}
	}
	comments := func(id string) []map[string]string {
		out := []map[string]string{}
		for _, c := range b.beads[id] {
			out = append(out, map[string]string{"created_at": c[0], "text": c[1]})
		}
		return out
	}
	switch args[0] {
	case "comments":
		if len(args) == 3 && args[2] == "--json" {
			return json.Marshal(comments(args[1]))
		}
	case "list":
		out := []map[string]any{}
		for id, c := range b.beads {
			out = append(out, map[string]any{"id": id, "comment_count": len(c)})
		}
		return json.Marshal(out)
	case "show":
		out := []map[string]any{}
		for _, id := range args[1:] {
			if c, ok := b.beads[id]; ok {
				i := map[string]any{"id": id, "comment_count": len(c)}
				if id != b.short {
					i["comments"] = comments(id)
				}
				out = append(out, i)
			}
		}
		return json.Marshal(out)
	}
	b.t.Errorf("history ran bd %q", args)
	return nil, errors.New("unexpected")
}

const (
	histRun  = "01MBBRNYTP31CW772PYE75QMFP" // born 2027-01-02T17:55Z
	histRun2 = "R-2"
)

var histNow = time.Date(2027, 1, 3, 12, 0, 0, 0, time.UTC)

func history(t *testing.T, bd *histBD, o intent.HistoryOpts) *intent.HistoryOut {
	t.Helper()
	bd.t = t
	out, err := intent.History(bg, &intent.Env{BD: bd, Now: func() time.Time { return histNow }}, o)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func brief(out *intent.HistoryOut) string {
	var s []string
	for _, e := range out.Events {
		s = append(s, fmt.Sprintf("%s %s %s", e.At.Format("15:04:05"), e.ID, e.Event))
	}
	return strings.Join(s, "; ")
}

// One bead's events come in time order with the fields each kind records, and
// any comment that is not a whole event is skipped.
func TestHistoryOfABead(t *testing.T) {
	bd := &histBD{beads: map[string][][2]string{"x-1": {
		{"2027-01-02T18:00:00Z", "bops:claimed run=" + histRun + " actor=Al machine=fake takeover=forged Nelson machine=mac claim=0123456789ab takeover=R-0"},
		{"2027-01-02T18:01:00Z", "bops:note run=" + histRun + " op=d-1\nbops:released run=R reason=done op=x"},
		{"2027-01-02T18:02:00Z", "bops:landed run=" + histRun + " ref=https://h/p/1 sha=abc op=d-2"},
		{"2027-01-02T18:03:00Z", "bops:released run=" + histRun + " reason=done op=d-3\nchecked"},
		{"2027-01-02T18:04:00Z", "bops:released run=" + histRun2 + " reason=scope"}, // before op ids
		// not events:
		{"2027-01-02T18:05:00Z", "a person's comment"},
		{"2027-01-02T18:05:00Z", ""},
		{"2027-01-02T18:05:00Z", "see bops:note run=" + histRun + " op=d-1"},
		{"2027-01-02T18:05:00Z", "bops:note"},
		{"2027-01-02T18:05:00Z", "bops:note run=- op=d-1"},
		{"2027-01-02T18:05:00Z", "bops:note run=$(rm) op=d-1"},
		{"2027-01-02T18:05:00Z", "bops:noted run=" + histRun},
		{"2027-01-02T18:05:00Z", "bops:heartbeat run=" + histRun},
		{"2027-01-02T18:05:00Z", "bops:claimed run=" + histRun},
		{"2027-01-02T18:05:00Z", "bops:landed run=" + histRun + " sha=abc"},
		{"2027-01-02T18:05:00Z", "bops:released run=" + histRun + " reason=whatever op=d-4"},
		{"0001-01-01T00:00:00Z", "bops:note run=" + histRun + " op=d-5"},
	}}}
	out := history(t, bd, intent.HistoryOpts{ID: "x-1"})
	at := func(m int) time.Time { return time.Date(2027, 1, 2, 18, m, 0, 0, time.UTC) }
	want := []intent.Event{
		{ID: "x-1", At: at(0), Event: "claimed", Run: histRun, Actor: "Al machine=fake takeover=forged Nelson", Machine: "mac", Takeover: "R-0"},
		{ID: "x-1", At: at(1), Event: "note", Run: histRun},
		{ID: "x-1", At: at(2), Event: "landed", Run: histRun, Ref: "https://h/p/1", SHA: "abc"},
		{ID: "x-1", At: at(3), Event: "released", Run: histRun, Reason: "done"},
		{ID: "x-1", At: at(4), Event: "released", Run: histRun2, Reason: "scope"},
	}
	if !slices.Equal(out.Events, want) || out.Omitted != 0 || len(out.Warnings) != 0 {
		t.Errorf("got  %+v\nwant %+v", out, want)
	}
	if len(bd.calls) != 1 {
		t.Errorf("calls = %q, want one bd comments", bd.calls)
	}
}

// A claim a later sync recorded is placed at its own time, which the line's
// last field gives, but never before its run began or after the comment.
func TestHistoryTimesARepairedClaim(t *testing.T) {
	claim := func(run, tail string) [2]string {
		return [2]string{"2027-01-02T19:00:00Z", "bops:claimed run=" + run + " actor=A machine=m " + tail}
	}
	for _, tc := range []struct {
		name string
		c    [2]string
		at   string
		late bool
	}{
		{"repaired", claim(histRun2, "claim=0123456789ab claimed_at=2027-01-02T18:30:00Z"), "18:30:00", true},
		{"not last", claim(histRun2, "claimed_at=2027-01-02T18:30:00Z claim=0123456789ab"), "19:00:00", false},
		{"after the comment", claim(histRun2, "claimed_at=2027-01-02T19:30:00Z"), "19:00:00", false},
		{"before the run", claim(histRun, "claimed_at=2020-01-01T00:00:00Z"), "17:45", true},
	} {
		bd := &histBD{beads: map[string][][2]string{"x-1": {{"2027-01-02T18:40:00Z", "bops:note run=" + histRun2 + " op=d-1"}, tc.c}}}
		out := history(t, bd, intent.HistoryOpts{ID: "x-1"})
		k := slices.IndexFunc(out.Events, func(e intent.Event) bool { return e.Event == "claimed" })
		if k < 0 || !strings.HasPrefix(out.Events[k].At.Format("15:04:05"), tc.at) || (out.Events[k].RecordedAt != nil) != tc.late {
			t.Errorf("%s: %+v, want at %s, recorded late %v", tc.name, out.Events, tc.at, tc.late)
		}
		if late := k == 0; late != tc.late {
			t.Errorf("%s: %s, want the claim in its own time's place", tc.name, brief(out))
		}
	}
}

// Without an id: every commented bead's events, newest first, within the
// window, the newest kept when the limit cuts.
func TestHistoryOfTheLedger(t *testing.T) {
	n := func(at, op string) [2]string { return [2]string{at, "bops:note run=" + histRun2 + " op=" + op} }
	bd := &histBD{beads: map[string][][2]string{
		"x-1": {n("2027-01-01T00:00:00Z", "old"), n("2027-01-03T10:00:00Z", "b")},
		"x-2": {n("2027-01-03T09:00:00Z", "a"), n("2027-01-03T11:00:00Z", "c")},
		"x-3": {{"2027-01-03T11:30:00Z", "hello"}},
		"x-4": nil,
	}}
	out := history(t, bd, intent.HistoryOpts{Since: 24 * time.Hour})
	if got, want := brief(out), "11:00:00 x-2 note; 10:00:00 x-1 note; 09:00:00 x-2 note"; got != want || out.Omitted != 0 {
		t.Errorf("got %q, omitted %d; want %q", got, out.Omitted, want)
	}
	for _, c := range bd.calls {
		if c[0] == "show" && slices.Contains(c, "x-4") {
			t.Errorf("read a bead with no comments: %q", c)
		}
	}
	out = history(t, bd, intent.HistoryOpts{Limit: 2})
	if got, want := brief(out), "11:00:00 x-2 note; 10:00:00 x-1 note"; got != want || out.Omitted != 2 {
		t.Errorf("limit 2: got %q, omitted %d; want %q, 2", got, out.Omitted, want)
	}
}

// Events that could not be read are said to be missing, never left out
// quietly; with nothing read at all, history fails.
func TestHistorySaysWhatItCouldNotRead(t *testing.T) {
	bd := &histBD{beads: map[string][][2]string{}}
	for k := range 150 { // two bd show calls
		bd.beads[fmt.Sprintf("x-%03d", k)] = [][2]string{{"2027-01-03T10:00:00Z", "bops:note run=R op=d"}}
	}
	bd.fail = func(args []string) error {
		if args[0] == "show" && slices.Contains(args, "x-000") {
			return errors.New("boom")
		}
		return nil
	}
	out := history(t, bd, intent.HistoryOpts{})
	if len(out.Events) != 50 || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "100 of 150 beads were not read: boom") {
		t.Errorf("%d events, warnings %q", len(out.Events), out.Warnings)
	}

	bd.fail, bd.short = nil, "x-007"
	if out = history(t, bd, intent.HistoryOpts{}); len(out.Events) != 149 || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "1 of 150") {
		t.Errorf("%d events, warnings %q, want x-007 reported", len(out.Events), out.Warnings)
	}

	bd.fail = func(args []string) error {
		if args[0] == "show" {
			return errors.New("boom")
		}
		return nil
	}
	if out, err := intent.History(bg, &intent.Env{BD: bd}, intent.HistoryOpts{}); err == nil {
		t.Errorf("nothing was read, yet: %+v", out)
	}
}
