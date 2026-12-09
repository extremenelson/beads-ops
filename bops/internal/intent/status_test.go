package intent_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

func statusByID(out *intent.StatusOut) map[string]intent.StatusClaim {
	m := map[string]intent.StatusClaim{}
	for _, c := range out.Claims {
		m[c.ID] = c
	}
	return m
}

func statusIDs(out *intent.StatusOut) []string {
	ids := []string{}
	for _, c := range out.Claims {
		ids = append(ids, c.ID)
	}
	return ids
}

func near(p *int, want int) bool { return p != nil && *p >= want-1 && *p <= want+1 }

// status shows every claim of staleWorld, joined from the refs and the
// ledger, in the state stale would give it, and writes nothing.
func TestStatusListsEveryClaim(t *testing.T) {
	a, bd, _ := staleWorld(t)
	pushBranch(t, a, "work/x-here")
	bd.beads["x-away"].Comments = append(bd.beads["x-away"].Comments, "bops:note run=B\nNEXT: y", "see https://github.com/o/r/pull/7")
	bd.beads["x-away"].CommentTimes = nil
	bd.calls = nil

	out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"x-away", "x-future", "x-hb", "x-here", "x-land", "x-live", "x-orphan", "x-raw", "x-rawnote", "x-young"}
	if got := statusIDs(out); !slices.Equal(got, want) {
		t.Fatalf("claims = %v, want %v", got, want)
	}
	states := map[string]string{"x-away": "stale", "x-future": "unknown", "x-hb": "live", "x-here": "stale", "x-land": "landing",
		"x-live": "live", "x-orphan": "orphan", "x-raw": "stale", "x-rawnote": "live", "x-young": "live"}
	m := statusByID(out)
	for id, st := range states {
		if m[id].State != st {
			t.Errorf("%s: state %q, want %q (%+v)", id, m[id].State, st, m[id])
		}
	}
	if c := m["x-away"]; c.Machine != "far" || c.SameMachine || c.Run != "B" || c.Source != "ref+ledger" || !near(c.IdleMinutes, 180) || c.MR != "https://github.com/o/r/pull/7" {
		t.Errorf("x-away: %+v", c)
	}
	if c := m["x-here"]; c.Machine != "box" || !c.SameMachine || c.Branch != "work/x-here" || c.MR != "" {
		t.Errorf("x-here: %+v", c)
	}
	if c := m["x-land"]; c.MR != "https://github.com/o/r/pull/1" {
		t.Errorf("x-land: mr %q, want the landed ref", c.MR)
	}
	if c := m["x-raw"]; c.Source != "ledger" || c.Machine != "box" || !c.SameMachine || !near(c.AgeMinutes, 180) || !near(c.IdleMinutes, 180) {
		t.Errorf("x-raw: %+v", c)
	}
	if c := m["x-rawnote"]; !near(c.LastNoteMinutes, 10) || c.Machine != "far" || c.SameMachine || !near(c.AgeMinutes, 180) {
		t.Errorf("x-rawnote: %+v", c)
	}
	if c := m["x-land"]; c.LastEventAt == nil {
		t.Errorf("x-land: no last_event_at, want the landing ref's at")
	}
	if c := m["x-future"]; c.IdleMinutes != nil || c.LastEventAt != nil || c.State != intent.StatusUnknown {
		t.Errorf("x-future: %+v, want unknown with no idle time for a ref dated ahead", c)
	}
	if c := m["x-young"]; c.Source != "ref" || c.Run != "C" {
		t.Errorf("x-young: %+v", c)
	}
	if c := m["x-hb"]; c.AgeMinutes != nil || c.LastNoteMinutes != nil || !near(c.IdleMinutes, 5) {
		t.Errorf("x-hb: %+v", c)
	}
	if len(out.Warnings) != 0 {
		t.Errorf("warnings: %v", out.Warnings)
	}
	for _, c := range bd.calls {
		if c[0] != "list" && !(c[0] == "comments" && c[1] != "add") && strings.Join(c, " ") != "federation status --json" &&
			strings.Join(c, " ") != "show x-orphan x-young --json" { // the ref rows' beads, in one call
			t.Errorf("status must only read the ledger, ran bd %v", c)
		}
	}
	if n := bd.count("show"); n != 1 {
		t.Errorf("read the ref rows' beads in %d bd calls, want one", n)
	}
}

// A claimed_at before year 1 on a run id not shaped as bops writes them
// floors to the zero time. status shows no age for it: not the started_at
// the bead carries, and not a claim two thousand years old (bops-u6i6).
func TestStatusShowsNoAgeForAClaimTimeBeforeYearOne(t *testing.T) {
	for _, stamp := range []string{"0000-06-01T00:00:00Z", "0001-01-01T00:00:00+01:00"} {
		a, bd, now := staleWorld(t)
		raw := bd.beads["x-raw"]
		started := now.Add(-3 * time.Hour)
		raw.Started = &started
		raw.Comments = []string{"bops:claimed run=RAW actor=bob machine=box claimed_at=" + stamp}
		out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		c := statusByID(out)["x-raw"]
		if c.AgeMinutes != nil || c.Machine != "box" {
			t.Errorf("claimed_at=%s: %+v, want no age and the comment's machine", stamp, c)
		}
	}
}

// A ref row shows its claim's generation, which a takeover raises; a
// ledger-only row has none.
func TestStatusShowsTheClaimGeneration(t *testing.T) {
	a, b, bd, _ := pair(t, "x-1")
	bd.add("x-2")
	mustClaim(t, a, "x-1")
	n := bd.beads["x-2"]
	n.Status, n.Assignee, n.Labels = "in_progress", "raw", []string{"run:RAW"}

	gen := func() map[string]int {
		t.Helper()
		out, err := intent.Status(bg, a.env, intent.StatusOpts{})
		if err != nil {
			t.Fatal(err)
		}
		g := map[string]int{}
		for _, c := range out.Claims {
			g[c.ID] = c.Generation
		}
		return g
	}
	if g := gen(); len(g) != 2 || g["x-1"] != 1 || g["x-2"] != 0 {
		t.Fatalf("generations = %v, want x-1 at 1 and the ledger-only x-2 listed with none", g)
	}
	later(b, 3*time.Hour)
	mustForce(t, b, "x-1")
	if g := gen(); g["x-1"] != 2 {
		t.Errorf("generations = %v, want x-1 at 2 after the takeover", g)
	}
}

func TestStatusFilters(t *testing.T) {
	a, _, _ := staleWorld(t)
	for _, tc := range []struct {
		o    intent.StatusOpts
		want []string
	}{
		{intent.StatusOpts{OlderThan: 2 * time.Hour, Stale: true}, []string{"x-away", "x-future", "x-here", "x-orphan", "x-raw"}},
		{intent.StatusOpts{OlderThan: 2 * time.Hour, Mine: true, Stale: true}, []string{"x-future", "x-here", "x-orphan", "x-raw"}}, // C runs on A's machine,
		{intent.StatusOpts{OlderThan: 2 * time.Hour, Mine: true}, []string{"x-future", "x-here", "x-land", "x-live", "x-orphan", "x-raw", "x-young"}},
		{intent.StatusOpts{OlderThan: 4 * time.Hour, Stale: true}, []string{"x-future"}},
	} {
		out, err := intent.Status(bg, a.env, tc.o)
		if err != nil {
			t.Fatal(err)
		}
		if got := statusIDs(out); !slices.Equal(got, tc.want) {
			t.Errorf("%+v: %v, want %v", tc.o, got, tc.want)
		}
	}
}

// A held bead a person parked as blocked or deferred still carries its
// claim: its old ref is parked on the board, as stale lists it, not an
// orphan, and --stale keeps it, as stale lists it. The cells match stale's.
// A closed bead's ref is closed, which --stale keeps too: gc deletes it.
func TestStatusShowsAParkedClaimAsParked(t *testing.T) {
	for _, tc := range []struct {
		status, assignee string
		labels           []string
		want             string
	}{
		{"blocked", "tester", []string{"run:C"}, intent.StatusParked},
		{"deferred", "tester", []string{"run:C"}, intent.StatusParked},
		{"blocked", "", []string{"run:C"}, intent.StatusParked}, // by its run label alone
		{"blocked", "tester", nil, intent.StatusOrphan},         // the actor as assignee alone is no parked claim
		{"deferred", "tester", nil, intent.StatusOrphan},
		{"blocked", "someone", []string{"run:Z"}, intent.StatusOrphan},
		{"open", "", nil, intent.StatusOrphan},
		{"open", "tester", []string{"run:C"}, intent.StatusOrphan}, // only blocked or deferred is parked
		{"ready", "", []string{"run:C"}, intent.StatusOrphan},
		{"in_review", "tester", []string{"run:C"}, intent.StatusOrphan},
		{"closed", "tester", []string{"run:C"}, intent.StatusClosed},
		{"closed", "", nil, intent.StatusClosed},
	} {
		a, bd, _ := staleWorld(t)
		n := bd.beads["x-orphan"]
		n.Status, n.Assignee, n.Labels = tc.status, tc.assignee, tc.labels
		out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		if c := statusByID(out)["x-orphan"]; c.State != tc.want || c.Run != "C" || !near(c.IdleMinutes, 180) {
			t.Errorf("%+v: %+v, want %s", tc, c, tc.want)
		}
		if c := statusByID(out)["x-young"]; c.State != intent.StatusLive {
			t.Errorf("%+v: x-young %+v, want live", tc, c)
		}
		if len(out.Warnings) != 0 {
			t.Errorf("%+v: warnings %v", tc, out.Warnings)
		}
		out, err = intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour, Stale: true})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(statusIDs(out), "x-orphan") {
			t.Errorf("%+v: --stale dropped x-orphan: %v", tc, statusIDs(out))
		}
	}
}

// Ref rows' beads status cannot read leave each judged from its ref alone,
// an old held one an orphan, with one warning that says what that may hide;
// beads bd says do not exist are orphans with no warning.
func TestStatusKeepsUnreadBeadsOrphansAndSaysSo(t *testing.T) {
	for _, tc := range []struct {
		err  string
		warn bool
	}{
		{"bd down", true},
		{"bd show x-orphan x-young --json: exit status 1: no issues found matching the provided IDs", false},
	} {
		a, bd, _ := staleWorld(t)
		bd.beads["x-orphan"].Status = "closed" // unread, so judged from the ref alone
		bd.fail = func(args []string) error {
			if args[0] == "show" {
				return errors.New(tc.err)
			}
			return nil
		}
		out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		if c := statusByID(out)["x-orphan"]; c.State != intent.StatusOrphan {
			t.Errorf("%s: %+v, want orphan", tc.err, c)
		}
		n := 0
		for _, w := range out.Warnings {
			if strings.HasPrefix(w, "beads of 2 claim refs not read") && strings.Contains(w, "a closed bead's ref may show as landing or orphan") {
				n++
			}
		}
		if (n == 1) != tc.warn || len(out.Warnings) != n {
			t.Errorf("%s: warnings %q", tc.err, out.Warnings)
		}
	}
}

// A closed bead's ref, held or landing, is closed, with the bead's title,
// as is the ref of a bead closed with a plain bd close after its landing;
// --stale keeps it. As gc keeps them, a young ref written after the bead's
// last ledger change (a reopened bead's claim whose ledger write may be
// pending) is live, and one dated ahead is unknown.
func TestStatusShowsAClosedBeadsRefAsClosed(t *testing.T) {
	a, bd, now := staleWorld(t)
	land := bd.beads["x-land"] // landing ref; then closed by hand
	land.Status, land.Labels, land.Title = "closed", nil, "landed work"
	orphan := bd.beads["x-orphan"] // an old held ref
	orphan.Status, orphan.Assignee, orphan.Labels = "closed", "tester", []string{"run:C"}
	young := bd.beads["x-young"] // a fresh held ref, newer than the close
	young.Status, young.Updated = "closed", now.Add(-3*time.Hour)
	future := bd.beads["x-future"] // a ref dated ahead
	future.Status, future.Assignee, future.Labels = "closed", "", nil
	bd.calls = nil
	out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	m := statusByID(out)
	if c := m["x-land"]; c.State != intent.StatusClosed || c.Source != "ref" || c.Title != "landed work" || c.LastEventAt == nil {
		t.Errorf("x-land: %+v, want closed", c)
	}
	if c := m["x-orphan"]; c.State != intent.StatusClosed {
		t.Errorf("x-orphan: %+v, want closed", c)
	}
	if c := m["x-young"]; c.State != intent.StatusLive {
		t.Errorf("x-young: %+v, want live: gc keeps it as a claim whose ledger write may be pending", c)
	}
	if c := m["x-future"]; c.State != intent.StatusUnknown || c.LastEventAt != nil || c.IdleMinutes != nil {
		t.Errorf("x-future: %+v, want unknown with no last event", c)
	}
	if n := bd.count("show"); n != 1 || len(out.Warnings) != 0 {
		t.Errorf("%d bd show calls, want one; warnings %q", n, out.Warnings)
	}
	out, err = intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour, Stale: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := statusIDs(out); !slices.Contains(got, "x-land") || !slices.Contains(got, "x-orphan") || slices.Contains(got, "x-young") {
		t.Errorf("--stale = %v, want the closed beads' refs, not the live one", got)
	}
	// The window is gc's stale_minutes, whatever --older-than says.
	out, err = intent.Status(bg, a.env, intent.StatusOpts{OlderThan: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if c := statusByID(out)["x-young"]; c.State != intent.StatusLive {
		t.Errorf("--older-than 1m: x-young %+v, want live, as gc keeps it", c)
	}
}

// When the one call fails, as one id bd rejects fails it for all, each bead
// is read alone, and only the beads still not read are judged from the ref.
func TestStatusReadsRefBeadsAloneWhenTheBatchFails(t *testing.T) {
	a, bd, _ := staleWorld(t)
	bd.beads["x-orphan"].Status = "closed"
	bd.fail = func(args []string) error {
		if args[0] == "show" && (len(args) > 3 || args[1] == "x-young") {
			return errors.New("bd: bad id")
		}
		return nil
	}
	out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if c := statusByID(out)["x-orphan"]; c.State != intent.StatusClosed {
		t.Errorf("x-orphan: %+v, want closed from its own read", c)
	}
	if len(out.Warnings) != 1 || !strings.HasPrefix(out.Warnings[0], "beads of 1 claim refs not read") {
		t.Errorf("warnings %q, want one for x-young alone", out.Warnings)
	}
}

// Once the command's time has run out, no more comments are read, and the
// board says so rather than leaving the rows' cells silently empty.
func TestStatusSaysWhenTheBudgetCutTheCommentsShort(t *testing.T) {
	a, bd, _ := staleWorld(t)
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	bd.calls = nil
	bd.fail = func(args []string) error {
		if args[0] == "comments" {
			cancel()
			return context.Canceled
		}
		return nil
	}
	out, err := intent.Status(ctx, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if n := bd.count("comments"); n != 1 {
		t.Errorf("%d comment reads, want one (the read the deadline stopped) and none after it", n)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool {
		return strings.HasPrefix(w, "the command's time ran out before 10 beads' comments were read")
	}) || slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.HasPrefix(w, "comments not read") }) {
		t.Errorf("warnings %q", out.Warnings)
	}
	if c := statusByID(out)["x-raw"]; c.State != intent.StatusUnknown {
		t.Errorf("x-raw: %+v, want unknown without its comments", c)
	}
}

// A failed bead list is a failed run; failed comment and remote reads only
// thin the board, with a warning.
func TestStatusFailures(t *testing.T) {
	a, bd, _ := staleWorld(t)
	bd.fail = func(args []string) error {
		if args[0] == "list" {
			return errors.New("bd down")
		}
		return nil
	}
	if _, err := intent.Status(bg, a.env, intent.StatusOpts{}); err == nil {
		t.Fatal("a failed bead list must fail status")
	}

	bd.fail = func(args []string) error {
		if args[0] == "comments" {
			return errors.New("no comments")
		}
		return nil
	}
	a.git.offline = true
	out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Claims) != 10 {
		t.Errorf("claims = %v, want all 10 from the last sync's refs", statusIDs(out))
	}
	if c := statusByID(out)["x-raw"]; c.AgeMinutes != nil || c.Machine != "" {
		t.Errorf("x-raw without comments: %+v", c)
	}
	if len(out.Warnings) != 5 || !slices.Contains(out.Warnings, "remote branches not read: the lock remote did not answer the fetch") {
		t.Errorf("warnings = %q, want the fetch, the publication not read, first comments, the rest and remote branches", out.Warnings)
	}
}

// Under lock.mode none every claim comes from the ledger, and the branch
// from this clone's local branches, with no remote asked.
func TestStatusLockOff(t *testing.T) {
	a, _, _ := staleWorld(t)
	a.env.LockOff = true
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@invalid", "commit", "-q", "--allow-empty", "-m", "work")
	git(t, a.dir, "branch", "work/x-raw")
	a.git.lsRemote = true // a remote asked would add a warning
	out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range out.Claims {
		want := ""
		if c.ID == "x-raw" {
			want = "work/x-raw"
		}
		if c.Source != "ledger" || c.Branch != want {
			t.Errorf("%s: %+v, want ledger only, branch %q", c.ID, c, want)
		}
	}
	if slices.Contains(statusIDs(out), "x-orphan") || len(out.Warnings) != 1 {
		t.Errorf("claims %v, warnings %v", statusIDs(out), out.Warnings)
	}
}

// pushRefMessage writes a claim ref with the given message straight to the
// remote, as a broken or hostile writer could.
func pushRefMessage(t *testing.T, r *rig, id, msg string) {
	t.Helper()
	tree := git(t, r.dir, "hash-object", "-w", "-t", "tree", "--stdin")
	commit := git(t, r.dir, "-c", "user.name=x", "-c", "user.email=x@example.invalid", "commit-tree", tree, "-m", msg)
	git(t, r.dir, "push", "-q", "-f", "origin", commit+":refs/bops/claims/"+id)
}

// What stale never calls stale, status does not either: a ref whose state is
// unreadable, and a ledger claim whose comments, which may hold a newer bops:
// event, could not be read. Both are unknown, and --stale leaves them out.
func TestStatusNeverGuessesStale(t *testing.T) {
	a, bd, _ := staleWorld(t)
	odd := bd.add("x-odd")
	odd.Status, odd.Assignee, odd.Labels, odd.Updated = "in_progress", "bob", []string{"run:OLD"}, time.Now().UTC().Add(-3*time.Hour)
	pushRefMessage(t, a, "x-odd", "run=OLD\nactor=bob\nstate=weird\nat=2020-01-01T00:00:00Z")

	out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if c := statusByID(out)["x-odd"]; c.State != intent.StatusUnknown || c.Source != "ref+ledger" || c.IdleMinutes != nil {
		t.Errorf("unreadable ref: %+v, want unknown", c)
	}
	st, _ := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
	if slices.Contains(staleIDs(st.Stale), "x-odd") {
		t.Fatal("fixture: stale must not list x-odd either")
	}

	bd.fail = func(args []string) error {
		if args[0] == "comments" && (args[1] == "x-raw" || args[1] == "x-rawnote") {
			return errors.New("no comments")
		}
		return nil
	}
	out, err = intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	m := statusByID(out)
	for _, id := range []string{"x-raw", "x-rawnote"} { // x-rawnote is fresh only through its note
		if m[id].State != intent.StatusUnknown {
			t.Errorf("%s without comments: %q, want unknown", id, m[id].State)
		}
	}
	if m["x-here"].State != intent.StatusStale {
		t.Errorf("x-here: %q, a ref's age needs no comments", m["x-here"].State)
	}
	out, _ = intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour, Stale: true})
	if got := statusIDs(out); !slices.Equal(got, []string{"x-away", "x-future", "x-here", "x-odd", "x-orphan", "x-raw", "x-rawnote"}) {
		t.Errorf("--stale = %v, want the unknown rows kept: they may be stale", got)
	}
}

// A ref decides over the bops:landing label: a held stale ref on a labelled
// bead is stale or an orphan, as stale says. With no ref, the label is
// landing (lock.mode none).
func TestStatusRefBeatsTheLandingLabel(t *testing.T) {
	a, bd, _ := staleWorld(t)
	bd.beads["x-here"].Labels = append(bd.beads["x-here"].Labels, "bops:landing")
	out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if c := statusByID(out)["x-here"]; c.State != intent.StatusStale {
		t.Errorf("held stale ref with the label: %q, want stale", c.State)
	}
}

// Under lock.mode none every state comes from the ledger.
func TestStatusLockOffStates(t *testing.T) {
	a, _, _ := staleWorld(t)
	a.env.LockOff = true
	out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	m := statusByID(out)
	for id, want := range map[string]string{"x-land": "landing", "x-raw": "stale", "x-hb": "live", "x-rawnote": "live", "x-here": "stale"} {
		if m[id].State != want {
			t.Errorf("%s: %q, want %q", id, m[id].State, want)
		}
	}
}

// Age and machine come from the run's newest claimed comment; a bad landed
// record names its bead and the MR falls back to the comments.
func TestStatusNewestClaimAndBadLandedRecord(t *testing.T) {
	a, bd, now := staleWorld(t)
	raw := bd.beads["x-raw"]
	raw.Comments = []string{"bops:claimed run=RAW actor=bob machine=far", "bops:claimed run=RAW actor=bob machine=box", "PR https://github.com/o/r/pull/3"}
	raw.CommentTimes = []time.Time{now.Add(-5 * time.Hour), now.Add(-3 * time.Hour), now.Add(-3 * time.Hour)}
	raw.Metadata = []byte(`{"bops":{"landed":"nope"}}`)
	out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	c := statusByID(out)["x-raw"]
	if c.Machine != "box" || !near(c.AgeMinutes, 180) || c.MR != "https://github.com/o/r/pull/3" {
		t.Errorf("x-raw: %+v", c)
	}
	if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "landed metadata not read for x-raw") {
		t.Errorf("warnings = %q", out.Warnings)
	}
}

// --stale reads no comments for a claim its ref already shows fresh.
func TestStatusStaleSkipsCommentsOfFreshRefs(t *testing.T) {
	a, bd, _ := staleWorld(t)
	bd.calls = nil
	if _, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour, Stale: true}); err != nil {
		t.Fatal(err)
	}
	for _, c := range bd.calls {
		if c[0] == "comments" && slices.Contains([]string{"x-live", "x-young", "x-land", "x-hb"}, c[1]) {
			t.Errorf("read comments of fresh %s", c[1])
		}
	}
}

// A held ref on an in-progress bead with no ledger claim still shows the
// bead's title; a ref with an unreadable at is unknown.
func TestStatusRefRowKeepsTheTitleAndUnreadableAtIsUnknown(t *testing.T) {
	a, bd, _ := staleWorld(t)
	n := bd.add("x-bare")
	n.Status = "in_progress"
	pushRefMessage(t, a, "x-bare", "run=Z\nactor=z\nstate=held\nat=yesterday")
	out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if c := statusByID(out)["x-bare"]; c.Source != "ref+ledger" || c.State != intent.StatusUnknown || c.Run != "Z" {
		t.Errorf("x-bare: %+v", c)
	}
}

// --mine reads another machine's ref's bead in the same one call (the row
// may still be this machine's by a bops:claimed comment) and drops its row;
// the full board shows it parked.
func TestStatusMineReadsRefBeadsInOneCall(t *testing.T) {
	a, bd, _ := staleWorld(t)
	n := bd.beads["x-away"] // held by B, on machine "far"
	n.Status = "blocked"    // keeps B's claim
	for _, mineOnly := range []bool{true, false} {
		bd.calls = nil
		out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour, Mine: mineOnly})
		if err != nil {
			t.Fatal(err)
		}
		c, listed := statusByID(out)["x-away"]
		if reads := bd.count("show"); reads != 1 {
			t.Errorf("mine %v: %d bd show calls, want one", mineOnly, reads)
		}
		if mineOnly && listed {
			t.Errorf("--mine listed x-away: %+v", c)
		}
		if !mineOnly && c.State != intent.StatusParked {
			t.Errorf("x-away: %+v, want parked", c)
		}
	}
}

// A landing ref whose bead was closed soon after the landing shows landing,
// not live, while gc keeps it; a ref-only bead claimed since the bead list
// is judged as in progress, not as an orphan.
func TestStatusALandingClosedSoonAfterAndABeadClaimedSince(t *testing.T) {
	a, bd, now := staleWorld(t)
	land := bd.beads["x-land"]
	land.Status, land.Labels, land.Updated = "closed", nil, now.Add(-3*time.Hour)
	a.env.StaleAfter = 4 * time.Hour // the landing ref, 3h old, is young to gc
	orphan := bd.beads["x-orphan"]
	bd.fail = func(args []string) error {
		if args[0] == "show" { // C's claim reaches the ledger after the list
			orphan.Status, orphan.Assignee, orphan.Labels = "in_progress", "tester", []string{"run:C"}
		}
		return nil
	}
	out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	m := statusByID(out)
	if c := m["x-land"]; c.State != intent.StatusLanding {
		t.Errorf("x-land: %+v, want landing", c)
	}
	if c := m["x-orphan"]; c.State != intent.StatusStale || c.Source != "ref+ledger" {
		t.Errorf("x-orphan: %+v, want stale, its claim read", c)
	}
}

// With many leftover refs of closed beads ahead of it, status still finds a
// parked claim within its bead reads' clock, reading the beads showBatch to
// a bd call, and the parked row carries its bead's title, touches and the
// merge request its notes name, as a closed bead's row does.
func TestStatusReadsManyLeftoverRefsInFewCallsAndFillsParkedRows(t *testing.T) {
	a, bd, _ := staleWorld(t)
	const n = 250
	leftoverRefs(t, a, bd, n)
	bd.beads["a-249"].Notes = "landed in https://github.com/o/r/pull/10"
	slowShow(bd, 50*time.Millisecond) // one call each: 12.5 s, past the reads' 10 s clock
	bd.calls = nil
	out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	m := statusByID(out)
	c := m["x-orphan"]
	if c.State != intent.StatusParked || c.Title != "parked work" || !slices.Equal(c.Touches, []string{"bops/x.go"}) ||
		c.MR != "https://github.com/o/r/pull/9" {
		t.Errorf("x-orphan: %+v, want parked with its bead's title, touches and MR", c)
	}
	if c := m["a-249"]; c.State != intent.StatusClosed || c.MR != "https://github.com/o/r/pull/10" {
		t.Errorf("a-249: %+v, want closed with its bead's MR", c)
	}
	if got := bd.count("show"); got != 3 { // 252 beads (x-young too), 100 to a call
		t.Errorf("%d bd show calls, want 3", got)
	}
	for _, w := range out.Warnings {
		if strings.Contains(w, "not read") {
			t.Errorf("warning %q", w)
		}
	}
}

// When the time runs out during the ref rows' bead reads, the beads not
// read leave their refs judged from the ref alone, under one warning.
func TestStatusJudgesRefsAloneWhenTheBeadReadsAreCut(t *testing.T) {
	a, bd, _ := staleWorld(t)
	bd.beads["x-orphan"].Status = "closed" // unread, so judged from the ref alone
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	bd.fail = func(args []string) error {
		if args[0] == "show" {
			cancel()
			return context.Canceled
		}
		return nil
	}
	out, err := intent.Status(ctx, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if c := statusByID(out)["x-orphan"]; c.State != intent.StatusOrphan {
		t.Errorf("x-orphan: %+v, want orphan", c)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.HasPrefix(w, "beads of 2 claim refs not read") }) {
		t.Errorf("warnings %q", out.Warnings)
	}
}

// A ref row's bead that bd answers under another id is not read, so its ref
// is judged alone, with the warning, not taken as missing.
func TestStatusTakesAnAliasAnswerAsUnread(t *testing.T) {
	a, bd, _ := staleWorld(t)
	n := bd.beads["x-orphan"]
	n.Status, n.Labels = "blocked", []string{"run:C"} // parked, were it read
	bd.add("x-alias").Status = "open"
	bd.aliases = map[string]string{"x-orphan": "x-alias"}
	out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if c := statusByID(out)["x-orphan"]; c.State != intent.StatusOrphan {
		t.Errorf("x-orphan: %+v, want orphan", c)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool {
		return strings.HasPrefix(w, "beads of 1 claim refs not read") && strings.Contains(w, "not asked for")
	}) {
		t.Errorf("warnings %q", out.Warnings)
	}
}

// An orphan row shows no merge request from its bead, which may be an
// earlier claim's; and landed metadata that does not decode warns once,
// with a count of the rest.
func TestStatusOrphanRowsTakeNoMRAndBadLandedWarnsOnce(t *testing.T) {
	a, bd, _ := staleWorld(t)
	bd.beads["x-orphan"].Notes = "earlier: https://github.com/o/r/pull/3" // open, so an orphan
	out, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if c := statusByID(out)["x-orphan"]; c.State != intent.StatusOrphan || c.MR != "" {
		t.Errorf("x-orphan: %+v, want an orphan with no MR", c)
	}
	for _, id := range []string{"x-here", "x-away"} {
		bd.beads[id].Metadata = json.RawMessage(`{"bops":{"landed":"not a list"}}`)
	}
	out, err = intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	first := slices.IndexFunc(out.Warnings, func(w string) bool { return strings.HasPrefix(w, "landed metadata not read for x-away") })
	more := slices.Contains(out.Warnings, "landed metadata not read for 1 more beads: their merge request may be missing")
	if first < 0 || !more {
		t.Errorf("warnings %q", out.Warnings)
	}
}
