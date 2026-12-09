package intent

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// anyClaimedHere's one pass over the comments answers, for a set of runs,
// whether a bops:claimed comment of any one of them names the machine on its
// first line: "run=<run> " read as a prefix (so run a is named by "run=a b"),
// never a no run, a note, or a run with no space after it.
func TestAnyClaimedHerePerRun(t *testing.T) {
	comments := []bdComment{
		{Text: "bops:note run=R1 machine=box"},
		{Text: "bops:claimed run=R1 actor=a machine=far"},
		{Text: "bops:claimed run=R2 actor=a machine=box\nmachine=elsewhere"},
		{Text: "bops:claimed run=a b actor=a machine=box"},
		{Text: "bops:claimed run=R3x actor=a machine=box"},
		{Text: "bops:claimed run=R4"}, // no space after the run: names none
		{Text: "bops:claimed run=- actor=a machine=box"},
		{Text: "bops:claimed run= actor=a machine=box"},
	}
	// The one machine each run is claimed on; every other run, none. Keep it
	// in step with the comments above: a row added there needs its entry here.
	claimedOn := map[string]string{"R1": "far", "R2": "box", "R3x": "box", "a": "box", "a b": "box"}
	runSets := [][]string{
		nil, {""}, {"R1"}, {"R2"}, {"", "R2"}, {"R1", "R2"}, {"R3"}, {"a"}, {"a b"},
		{"R4"}, {"R1", "a b"}, {"R0", "R9", "R3x"}, {"-"}, {"", "-"}, {"-", "R2"},
	}
	for _, machine := range []string{"box", "far", "elsewhere", ""} {
		for _, runs := range runSets {
			want := false
			for _, r := range runs {
				if machine != "" && claimedOn[r] == machine {
					want = true
				}
			}
			if got := anyClaimedHere(comments, runs, machine); got != want {
				t.Errorf("machine %q, runs %q: anyClaimedHere = %v, want %v", machine, runs, got, want)
			}
		}
	}
}

// With more than 8 runs (where Go's map hashes every key it looks up) and a
// long one, anyClaimedHere still finds the run a comment names, and a comment
// of spaces as long as that run costs about its length, not its square.
func TestAnyClaimedHereManyLabelsAndALongOne(t *testing.T) {
	const n = 1 << 20
	long := strings.Repeat("L", n)
	runs := []string{long}
	for k := range 10 {
		runs = append(runs, "R"+strconv.Itoa(k))
	}
	comments := []bdComment{
		{Text: "bops:claimed run=" + strings.Repeat(" ", n+1)}, // a space at every offset
		{Text: "bops:claimed run=R7 actor=a machine=far"},
		{Text: "bops:claimed run=" + long + " actor=a machine=box"},
	}
	start := time.Now()
	for _, tc := range []struct {
		machine string
		want    bool
	}{{"box", true}, {"far", true}, {"elsewhere", false}} {
		if got := anyClaimedHere(comments, runs, tc.machine); got != tc.want {
			t.Errorf("machine %q: anyClaimedHere = %v, want %v", tc.machine, got, tc.want)
		}
	}
	if d := time.Since(start); d > 5*time.Second { // milliseconds when linear; a square scan takes tens of seconds
		t.Errorf("three calls took %v: the scan is not linear in the comment", d)
	}
	if anyClaimedHere(comments[:2], runs[1:], "box") {
		t.Error("R7 claimed on far, yet read as claimed on box")
	}
}

// An empty or "-" run is no run, so it is never this clone's, even if the
// clone's runs somehow held it, and no bops:claimed comment can name it.
func TestAnyRunMineSkipsNoRun(t *testing.T) {
	mine := map[string]bool{"": true, "-": true, "A": true}
	for _, runs := range [][]string{{""}, {"-"}, {"", "-"}} {
		if anyRunMine(runs, mine) {
			t.Errorf("%q read as this clone's", runs)
		}
		if hasRun(runs) {
			t.Errorf("%q read as holding a run", runs)
		}
	}
	if !anyRunMine([]string{"", "-", "A"}, mine) || !hasRun([]string{"-", "A"}) {
		t.Error("A not read as a run, or not as this clone's")
	}
	comments := []bdComment{{Text: "bops:claimed run=- actor=a machine=box"}}
	if m, at, found := claimedBy(comments, "-"); m != "" || !at.IsZero() || found {
		t.Errorf("claimedBy(-) = %q, %v, %v: a run=- comment gave no run a machine", m, at, found)
	}
	// A claimed_at= before year 1 floors to the zero time, yet the comment was found.
	odd := []bdComment{{Text: "bops:claimed run=RAW actor=a machine=box claimed_at=0000-06-01T00:00:00Z"}}
	if m, at, found := claimedBy(odd, "RAW"); m != "box" || !at.IsZero() || !found {
		t.Errorf("claimedBy(RAW, year 0) = %q, %v, %v: want box, the zero time, found", m, at, found)
	}
}

// This clone's runs never hold no run, so a claim ref or orphan whose run is
// empty or "-" is never read as this clone's through them.
func TestClonesRunsHoldsNoNoRun(t *testing.T) {
	for _, id := range []string{"", "-"} {
		if m := (&Env{Run: &runstate.Run{ID: id}}).clonesRuns(); len(m) != 0 {
			t.Errorf("run %q: clonesRuns = %v", id, m)
		}
	}
	if m := (&Env{Run: &runstate.Run{ID: "A"}}).clonesRuns(); !m["A"] {
		t.Errorf("clonesRuns = %v, want A", m)
	}
}

// idAt is a run id as bops writes it, dated at.
func idAt(at time.Time) string {
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	ms := at.UnixMilli()
	var b [10]byte
	for k := 9; k >= 0; k-- {
		b[k] = alphabet[ms&31]
		ms >>= 5
	}
	return string(b[:]) + "0000000000000000"
}

// A ledger-only claim's pin is the run a bops:claimed comment names, else its
// newest bops run not dated ahead of now beyond skew, else its newest bops
// run, else its largest shell-safe label, in either label order; a forged
// future-dated ULID-shaped label never outranks a bops run that claimed.
func TestLedgerRunsPrefersAClaimedRunThenOneNotFromTheFuture(t *testing.T) {
	now := time.Now().UTC()
	real, older := idAt(now.Add(-time.Hour)), idAt(now.Add(-2*time.Hour))
	ahead := idAt(now.Add(ledgerRunSkew - time.Minute)) // a clock a little ahead
	future := idAt(now.Add(ledgerRunSkew + time.Minute))
	const forged = "7ZZZZZZZZZZZZZZZZZZZZZZZZZ"
	claimed := func(run, rest string, at time.Time) bdComment {
		return bdComment{Text: "bops:claimed run=" + run + rest, CreatedAt: at}
	}
	for _, tc := range []struct {
		name     string
		labels   []string
		comments []bdComment
		pin      string
	}{
		{"forged label beside a bops run", []string{"run:" + forged, "run:" + real}, nil, real},
		{"future label beside a bops run", []string{"run:" + future, "run:" + real}, nil, real},
		{"forged and hand-written labels beside a bops run", []string{"run:" + forged, "run:zzz", "run:" + real}, nil, real},
		{"a clock ahead within skew", []string{"run:" + ahead, "run:" + real}, nil, ahead},
		{"only future runs", []string{"run:" + future, "run:" + forged, "run:zzz"}, nil, forged},
		{"no bops run", []string{"run:abc", "run:zzz"}, nil, "zzz"},
		{"claimed run beside a forged one", []string{"run:" + forged, "run:" + real},
			[]bdComment{claimed(real, " actor=a machine=m", now)}, real},
		{"claimed future run", []string{"run:" + future, "run:" + real},
			[]bdComment{claimed(future, " actor=a machine=m", now)}, future},
		{"claimed older run beside a newer one", []string{"run:" + older, "run:" + real},
			[]bdComment{claimed(older, " actor=a machine=m", now)}, older},
		{"claimed hand-written label", []string{"run:abc", "run:" + real},
			[]bdComment{claimed("abc", " actor=a machine=m", now)}, "abc"},
		{"newest claimed comment", []string{"run:" + older, "run:" + real}, []bdComment{
			claimed(older, " actor=a machine=m", now),
			claimed(real, " actor=a machine=m", now.Add(-time.Minute)),
		}, older},
		{"tied claimed comments", []string{"run:" + older, "run:" + real}, []bdComment{
			claimed(older, " actor=a machine=m", now), claimed(real, " actor=a machine=m", now),
		}, real},
		// The run= field read as such: an added field before or after it, or
		// none after it, still names the run.
		{"claimed with a nonce", []string{"run:" + forged, "run:" + older},
			[]bdComment{claimed(older, " nonce=n1 actor=a machine=m", now)}, older},
		{"claimed with a field first", []string{"run:" + forged, "run:" + older},
			[]bdComment{{Text: "bops:claimed nonce=n1 run=" + older + " actor=a", CreatedAt: now}}, older},
		{"claimed with no other field", []string{"run:" + forged, "run:" + older},
			[]bdComment{claimed(older, "\nmore", now)}, older},
		// Comments that name no label, or no run, or are no claim, do not count.
		{"comment names no label", []string{"run:" + forged, "run:" + real},
			[]bdComment{claimed(older, " actor=a", now)}, real},
		{"a note naming a run", []string{"run:" + forged, "run:" + older, "run:" + real},
			[]bdComment{{Text: "bops:note run=" + older + "\nNEXT: x", CreatedAt: now}}, real},
		{"a claimed prefix of another kind", []string{"run:" + forged, "run:" + older, "run:" + real},
			[]bdComment{{Text: "bops:claimedx run=" + older, CreatedAt: now}}, real},
		{"run= on a later line", []string{"run:" + forged, "run:" + older, "run:" + real},
			[]bdComment{{Text: "bops:claimed actor=a\nrun=" + older, CreatedAt: now}}, real},
		{"claimed unsafe label", []string{"run:a;b", "run:" + real},
			[]bdComment{claimed("a;b", " actor=a", now)}, real},
	} {
		reversed := slices.Clone(tc.labels)
		slices.Reverse(reversed)
		for _, order := range [][]string{tc.labels, reversed} {
			i := &ledger.Issue{ID: "x-1", Labels: order}
			if pin, _, _ := ledgerRuns(i, tc.comments, now); pin != tc.pin {
				t.Errorf("%s %q: pin = %q, want %q", tc.name, order, pin, tc.pin)
			}
			if got := ledgerRun(i, tc.comments, now); got != tc.pin {
				t.Errorf("%s %q: ledgerRun = %q, want %q", tc.name, order, got, tc.pin)
			}
		}
	}
}

// ledgerRunRead takes the comments a show already read, by the created_at
// the show printed, with no bd call (the Env here has no bd): the newer
// claimed comment wins whatever order the show lists them in.
func TestLedgerRunReadUsesTheShowsComments(t *testing.T) {
	now := time.Now().UTC()
	older, real := idAt(now.Add(-2*time.Hour)), idAt(now.Add(-time.Hour))
	const forged = "7ZZZZZZZZZZZZZZZZZZZZZZZZZ"
	e := &Env{Now: func() time.Time { return now }}
	for _, tc := range []struct {
		comments []string
		want     string
	}{
		{nil, real},
		{[]string{"bops:claimed run=" + older + " actor=a"}, older},
		{[]string{"bops:claimed run=" + real + " actor=a", "bops:claimed run=" + older + " nonce=n actor=a"}, older},
		{[]string{"bops:claimed run=" + older + " actor=a", "bops:claimed run=" + real + " actor=a"}, real},
		// Listed newest first: the times, not the order, decide (by order
		// the later-listed older would win).
		{[]string{"bops:claimed run=" + real + " actor=a", "bops:claimed run=" + older + " actor=a", "first"}, real},
	} {
		cur := &ledger.Issue{ID: "x-1", Labels: []string{"run:" + forged, "run:" + older, "run:" + real}, CommentsRead: true}
		for k, c := range tc.comments {
			at := now.Add(time.Duration(k) * time.Minute)
			if tc.comments[len(tc.comments)-1] == "first" {
				at = now.Add(-time.Duration(k) * time.Minute)
			}
			cur.Comments = append(cur.Comments, ledger.Comment{Text: c, CreatedAt: at.Format(time.RFC3339)})
		}
		if got := e.ledgerRunRead(t.Context(), cur); got != tc.want {
			t.Errorf("%q: ledgerRunRead = %q, want %q", tc.comments, got, tc.want)
		}
	}
}

// A ledger-only StaleClaim that Stale did not judge still pins by its labels
// and comments, not as a claim outside bops.
func TestRunLabelsWithoutStalesJudgement(t *testing.T) {
	real := idAt(time.Now().Add(-time.Hour))
	c := StaleClaim{Source: "ledger", issue: &ledger.Issue{ID: "x-1", Labels: []string{"run:7ZZZZZZZZZZZZZZZZZZZZZZZZZ", "run:" + real}}}
	if pin := c.labelPin(); pin != real || c.outsideBops() {
		t.Errorf("pin = %q, outsideBops = %v; want %s and false", pin, c.outsideBops(), real)
	}
}
