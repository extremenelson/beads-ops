package intent_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/bdx"
	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// staleWorld builds one ledger seen from clone A, with claims on A, on a
// second machine B, and with no ref at all:
//
//	x-live     A, ref now                    not stale
//	x-here     A, ref 3h old                 stale, same machine
//	x-away     B (machine "far"), ref 3h     stale, other machine
//	x-land     A, landing ref 3h old         waiting on a PR: neither
//	x-future   A, ref dated 3h ahead         never stale
//	x-raw      no ref, updated 3h ago,       stale from the ledger; same
//	           claimed comment machine=box   machine through the comment
//	x-rawnote  no ref, old update, bops:     fresh: the comment counts
//	           note 10 minutes ago
//	x-hb       no ref, old update,           fresh: the heartbeat counts
//	           heartbeat 5 minutes ago
//	x-orphan   C, ref 3h old, ledger open    orphan
//	x-young    C, ref now, ledger open       not reported: probably pending
func staleWorld(t *testing.T) (a *rig, bd *fakeBD, now time.Time) {
	t.Helper()
	remote := bareRemote(t)
	bd = newBD()
	now = time.Now().UTC()
	old := now.Add(-3 * time.Hour)
	for _, id := range []string{"x-live", "x-here", "x-away", "x-land", "x-future", "x-orphan", "x-young"} {
		bd.add(id)
	}
	a = client(t, remote, "A", bd)
	b := client(t, remote, "B", bd)
	c := client(t, remote, "C", bd)
	w, err := runstate.Open(b.dir, runstate.Write) // B is another machine
	if err != nil {
		t.Fatal(err)
	}
	w.Run().Machine = "far"
	if err := w.Save(); err != nil {
		t.Fatal(err)
	}
	w.Close() // B's store rereads it before each write
	// B's refs name its machine, as a real run's would.
	b.env.Lock.Machine = "far"
	at := func(r *rig, when time.Time) { r.env.Lock.Now = func() time.Time { return when } }

	mustClaim(t, a, "x-live")
	at(a, old)
	mustClaim(t, a, "x-here")
	mustClaim(t, a, "x-land")
	markLanded(a.bd.beads["x-land"])
	if out, err := intent.Release(bg, a.env, "x-land", "done"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release done: %+v, %v", out, err)
	}
	land := bd.beads["x-land"] // done keeps it in progress until sweep; display not yet cleared
	land.Status, land.Assignee, land.Labels = "in_progress", "tester", []string{"run:A", "bops:landing"}
	at(a, now.Add(3*time.Hour))
	mustClaim(t, a, "x-future")
	at(b, old)
	mustClaim(t, b, "x-away")
	at(c, old)
	mustClaim(t, c, "x-orphan")
	at(c, now)
	mustClaim(t, c, "x-young")
	for _, id := range []string{"x-orphan", "x-young"} {
		n := bd.beads[id]
		n.Status, n.Assignee, n.Labels = "open", "", nil // the ledger write never landed
	}
	for _, id := range []string{"x-live", "x-here", "x-away", "x-future"} {
		bd.beads[id].Updated = old // the ref, not updated_at, must decide
	}

	raw := bd.add("x-raw")
	raw.Status, raw.Assignee, raw.Labels, raw.Updated = "in_progress", "bob", []string{"run:RAW"}, old
	raw.Comments = []string{"bops:claimed run=RAW actor=bob machine=box"}
	raw.CommentTimes = []time.Time{old}
	note := bd.add("x-rawnote")
	note.Status, note.Assignee, note.Labels, note.Updated = "in_progress", "bob", []string{"run:RAW2"}, old
	note.Comments = []string{"bops:claimed run=RAW2 actor=bob machine=far", "bops:note run=RAW2\nNEXT: x"}
	note.CommentTimes = []time.Time{old, now.Add(-10 * time.Minute)}
	hb := bd.add("x-hb")
	hb.Status, hb.Assignee, hb.Updated = "in_progress", "carol", old
	beat := now.Add(-5 * time.Minute)
	hb.Heartbeat = &beat

	a.env.Now = func() time.Time { return now }
	return a, bd, now
}

func staleIDs(cs []intent.StaleClaim) []string {
	ids := []string{}
	for _, c := range cs {
		ids = append(ids, c.ID)
	}
	return ids
}

func TestStaleListsIdleClaimsWithTheirMachine(t *testing.T) {
	a, bd, _ := staleWorld(t)
	bd.calls = nil

	out, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := staleIDs(out.Stale), []string{"x-away", "x-here", "x-raw"}; !slices.Equal(got, want) {
		t.Fatalf("stale = %v, want %v (%+v)", got, want, out)
	}
	want := map[string]struct {
		same   bool
		source string
		run    string
	}{"x-away": {false, "ref", "B"}, "x-here": {true, "ref", "A"}, "x-raw": {true, "ledger", "run:RAW"}}
	for _, c := range out.Stale {
		w := want[c.ID]
		if c.SameMachine != w.same || c.Source != w.source || c.AgeMinutes < 179 || c.AgeMinutes > 181 {
			t.Errorf("%s: %+v, want same_machine=%v source=%s age 180", c.ID, c, w.same, w.source)
		}
		if strings.TrimPrefix(w.run, "run:") != strings.TrimPrefix(c.Run, "run:") {
			t.Errorf("%s: run %q, want %q", c.ID, c.Run, w.run)
		}
	}
	if len(out.Orphans) != 1 || out.Orphans[0].ID != "x-orphan" || out.Orphans[0].Run != "C" || out.Orphans[0].SameMachine {
		t.Errorf("orphans = %+v, want only x-orphan held by C on another machine", out.Orphans)
	}
	if len(out.Warnings) != 0 {
		t.Errorf("warnings: %v", out.Warnings)
	}
	for _, c := range bd.calls {
		// show only for the orphan, to see whether its bead is a parked claim.
		if c[0] != "list" && !(c[0] == "comments" && c[1] != "add") && strings.Join(c, " ") != "show x-orphan --json" {
			t.Errorf("stale must only read the ledger, ran bd %v", c)
		}
	}
}

// A held bead a person parked as blocked or deferred keeps its claim (its
// run: label) and its ref, so its old ref is listed under parked, not
// under orphans, matching gc, which keeps it. A bead outside the in-progress
// list without the ref's claim (x-orphan as staleWorld leaves it) or with
// another run's claim, or a closed one, is still an orphan.
func TestStaleListsAParkedClaimAsParkedNotAnOrphan(t *testing.T) {
	for _, tc := range []struct {
		status, assignee string
		labels           []string
		parked           bool
	}{
		{"blocked", "tester", []string{"run:C"}, true},
		{"deferred", "tester", []string{"run:C"}, true},
		{"blocked", "", []string{"run:C"}, true}, // by its run label alone
		{"blocked", "tester", nil, false},        // the actor as assignee alone is no parked claim
		{"deferred", "tester", nil, false},
		{"blocked", "someone", []string{"run:Z"}, false}, // another claim's display
		{"closed", "tester", []string{"run:C"}, false},   // gc deletes a closed bead's ref
		{"open", "", nil, false},
		{"open", "tester", []string{"run:C"}, false}, // only blocked or deferred is parked
		{"in_review", "tester", []string{"run:C"}, false},
		{"ready", "", []string{"run:C"}, false},
	} {
		a, bd, _ := staleWorld(t)
		n := bd.beads["x-orphan"]
		n.Status, n.Assignee, n.Labels = tc.status, tc.assignee, tc.labels
		out, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
		if err != nil {
			t.Fatal(err)
		}
		orphan := slices.ContainsFunc(out.Orphans, func(o intent.Orphan) bool { return o.ID == "x-orphan" })
		parked := slices.ContainsFunc(out.Parked, func(p intent.Parked) bool { return p.ID == "x-orphan" })
		if parked != tc.parked || orphan == tc.parked {
			t.Errorf("%+v: orphans %+v, parked %+v", tc, out.Orphans, out.Parked)
		}
		if tc.parked && (out.Parked[0].Status != tc.status || out.Parked[0].Run != "C" || out.Parked[0].AgeMinutes < 179) {
			t.Errorf("%+v: parked %+v", tc, out.Parked[0])
		}
		if len(out.Warnings) != 0 {
			t.Errorf("%+v: warnings %v", tc, out.Warnings)
		}
		if got := staleIDs(out.Stale); !slices.Equal(got, []string{"x-away", "x-here", "x-raw"}) {
			t.Errorf("%+v: stale = %v, want it unchanged", tc, got)
		}
	}
}

// A parked claim from another machine is hidden with --all-machines=false,
// as an orphan is, and its bead is not read.
func TestStaleThisMachineOnlyHidesAnotherMachinesParkedClaim(t *testing.T) {
	a, bd, _ := staleWorld(t)
	n := bd.beads["x-orphan"]
	n.Status, n.Assignee, n.Labels = "blocked", "tester", []string{"run:C"}
	bd.calls = nil
	out, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Parked) != 0 || len(out.Orphans) != 0 || bd.count("show") != 0 {
		t.Errorf("parked %+v, orphans %+v, show calls %d", out.Parked, out.Orphans, bd.count("show"))
	}
}

// Many unread beads warn once, with a count, as status's comment reads do,
// in id order; once the command's deadline has passed no more beads are
// read, and the refs left are orphans under one warning that says so.
func TestStaleUnreadBeadsWarnOnceAndADeadlineFails(t *testing.T) {
	a, bd, _ := staleWorld(t)
	here := bd.beads["x-here"]
	here.Status, here.Assignee, here.Labels = "open", "", nil // x-here's old ref is an orphan too
	bd.fail = func(args []string) error {
		if args[0] == "show" {
			return errors.New("bd down")
		}
		return nil
	}
	out, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Orphans) != 2 || len(out.Warnings) != 2 || !strings.HasPrefix(out.Warnings[0], "x-here: bead not read") ||
		!strings.HasPrefix(out.Warnings[1], "beads not read for 1 more orphans") {
		t.Errorf("orphans %+v, warnings %q", out.Orphans, out.Warnings)
	}

	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	bd.fail = func(args []string) error {
		if args[0] == "show" {
			cancel()
			return context.Canceled
		}
		return nil
	}
	bd.calls = nil
	out, err = intent.Stale(ctx, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Orphans) != 2 || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "time ran out before 2 orphans' beads were read") ||
		bd.count("show") != 1 {
		t.Errorf("orphans %+v, warnings %q, show calls %d", out.Orphans, out.Warnings, bd.count("show"))
	}
}

// A held ref whose bead is in progress, claimed by another run, is an
// orphan stale need not read: an in-progress bead is never parked.
func TestStaleDoesNotReadAnInProgressBead(t *testing.T) {
	a, bd, _ := staleWorld(t)
	n := bd.beads["x-orphan"]
	n.Status, n.Assignee, n.Labels = "in_progress", "someone", []string{"run:Z"}
	bd.calls = nil
	out, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Orphans) != 1 || out.Orphans[0].ID != "x-orphan" || bd.count("show") != 0 {
		t.Errorf("orphans %+v, show calls %d", out.Orphans, bd.count("show"))
	}
}

// A bead stale cannot read stays an orphan, with a warning that it may be a
// parked claim; one bd says does not exist is an orphan with no warning.
func TestStaleKeepsAnUnreadBeadAnOrphanAndSaysSo(t *testing.T) {
	for _, tc := range []struct {
		err  string
		warn bool
	}{
		{"bd down", true},
		{"bd show x-orphan --json: exit status 1: no issues found matching the provided IDs", false},
	} {
		a, bd, _ := staleWorld(t)
		bd.fail = func(args []string) error {
			if args[0] == "show" && args[1] == "x-orphan" {
				return errors.New(tc.err)
			}
			return nil
		}
		out, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Orphans) != 1 || out.Orphans[0].ID != "x-orphan" || len(out.Parked) != 0 {
			t.Errorf("%s: orphans %+v, parked %+v", tc.err, out.Orphans, out.Parked)
		}
		warned := len(out.Warnings) == 1 && strings.Contains(out.Warnings[0], "x-orphan: bead not read, so this orphan may be a parked")
		if warned != tc.warn {
			t.Errorf("%s: warnings %q", tc.err, out.Warnings)
		}
	}
}

func TestStaleThisMachineOnly(t *testing.T) {
	a, _, _ := staleWorld(t)
	out, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := staleIDs(out.Stale), []string{"x-here", "x-raw"}; !slices.Equal(got, want) {
		t.Errorf("stale = %v, want %v", got, want)
	}
	if len(out.Orphans) != 0 {
		t.Errorf("another machine's orphan shown: %+v", out.Orphans)
	}
}

func TestStaleThreshold(t *testing.T) {
	a, _, _ := staleWorld(t)
	out, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 4 * time.Hour, AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Stale) != 0 || len(out.Orphans) != 0 {
		t.Errorf("nothing is 4h old: %+v", out)
	}
}

// With no --older-than, the window is the configured stale_minutes.
func TestStaleDefaultsToTheConfiguredWindow(t *testing.T) {
	a, _, _ := staleWorld(t)
	a.env.StaleAfter = 4 * time.Hour
	out, err := intent.Stale(bg, a.env, intent.StaleOpts{AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Stale) != 0 || len(out.Orphans) != 0 {
		t.Errorf("stale_minutes=240 but 3h-old claims were reported: %+v", out)
	}
}

func TestStaleOfflineUsesTheLastSyncAndSaysSo(t *testing.T) {
	a, _, _ := staleWorld(t)
	remote := strings.TrimSpace(git(t, a.dir, "remote", "get-url", "origin"))
	if err := os.Rename(remote, remote+".away"); err != nil {
		t.Fatal(err)
	}
	out, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "as of the last sync") {
		t.Errorf("warnings = %v", out.Warnings)
	}
	// A's own claims were recorded locally when it won them.
	if ids := staleIDs(out.Stale); !slices.Contains(ids, "x-here") {
		t.Errorf("stale = %v, want x-here from the local copy", ids)
	}
}

// A claim with no ref but several run: labels is this machine's when any of
// them is, by this clone's state or its bops:claimed comment, in either
// order bd lists them; stale, status and reap report it by the same run, in
// either order, and agree on same_machine.
func TestStaleJudgesSameMachineFromAnyRunLabelInEitherOrder(t *testing.T) {
	for _, tc := range []struct {
		name     string
		labels   []string
		comments []string
		same     bool
		run      string // the run all three report
	}{
		{"this clone's run", []string{"run:A", "run:ZZZ"}, nil, true, "ZZZ"},
		// The run a bops:claimed comment names is the run, before the
		// lexically larger label.
		{"claimed on this machine", []string{"run:RAW", "run:ZZZ"}, []string{"bops:claimed run=RAW actor=bob machine=box"}, true, "RAW"},
		{"claimed elsewhere", []string{"run:FAR", "run:ZZZ"}, []string{"bops:claimed run=FAR actor=bob machine=far"}, false, "FAR"},
		{"empty label beside this clone's run", []string{"run:", "run:A"}, nil, true, "A"},
		// The largest label is not shell-safe: the pin, not it, is the run.
		{"unsafe largest label", []string{"run:A", "run:a;b"}, nil, true, "A"},
		// A note by the run not reported: last_note_minutes must not follow
		// the label bd lists first.
		{"note by another label", []string{"run:FAR", "run:ZZZ"}, []string{"bops:claimed run=ZZZ actor=bob machine=box", "bops:note run=FAR\nNEXT: x"}, true, "ZZZ"},
		// A bops run (a ULID, which starts with a digit) outranks a
		// letter-leading label lexically larger than it, and the newest of
		// two bops runs is the run; with no bops run, the largest label is.
		{"bops run beside a hand-written label", []string{"run:01M8G1K10KYXH1EB0J8MTVJ295", "run:zzz"}, nil, false, "01M8G1K10KYXH1EB0J8MTVJ295"},
		{"newest of two bops runs", []string{"run:01M8G1K10KYXH1EB0J8MTVJ295", "run:Z", "run:01M8A00000000000000000000Z"}, nil, false, "01M8G1K10KYXH1EB0J8MTVJ295"},
		{"no bops run", []string{"run:abc", "run:zzz"}, nil, false, "zzz"},
		// Lowercase or a first digit above 7 is not as bops writes a run.
		{"not as bops writes a run", []string{"run:01m8g1k10kyxh1eb0j8mtvj295", "run:81M8G1K10KYXH1EB0J8MTVJ295", "run:Z"}, nil, false, "Z"},
	} {
		reversed := slices.Clone(tc.labels)
		slices.Reverse(reversed)
		var notes []*int // status's last_note_minutes, per order
		for _, order := range [][]string{tc.labels, reversed} {
			a, bd, now := staleWorld(t)
			old := now.Add(-3 * time.Hour)
			n := bd.add("x-multi")
			n.Status, n.Assignee, n.Labels, n.Updated = "in_progress", "bob", slices.Clone(order), old
			n.Comments = slices.Clone(tc.comments)
			for range tc.comments {
				n.CommentTimes = append(n.CommentTimes, old)
			}
			wantRun := tc.run

			out, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(staleIDs(out.Stale), "x-multi"); got != tc.same {
				t.Errorf("%s %q: listed without --all-machines = %v, want %v", tc.name, order, got, tc.same)
			}
			all, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range all.Stale {
				if c.ID == "x-multi" && (c.SameMachine != tc.same || c.Run != wantRun) {
					t.Errorf("%s %q: stale %+v, want same_machine=%v run=%s", tc.name, order, c, tc.same, wantRun)
				}
			}

			st, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			c := statusByID(st)["x-multi"]
			if c.SameMachine != tc.same || c.Run != wantRun {
				t.Errorf("%s %q: status %+v, want same_machine=%v run=%s", tc.name, order, c, tc.same, wantRun)
			}
			notes = append(notes, c.LastNoteMinutes)

			rp, err := intent.Reap(bg, a.env, intent.ReapOpts{DryRun: true, OlderThan: 2 * time.Hour})
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, d := range rp.WouldRelease {
				if d.ID == "x-multi" {
					found = true
					if d.Same != tc.same || d.Run != wantRun {
						t.Errorf("%s %q: reap %+v, want same_machine=%v run=%s", tc.name, order, d, tc.same, wantRun)
					}
				}
			}
			if !found {
				t.Errorf("%s %q: reap preview did not offer x-multi: %+v", tc.name, order, rp)
			}
		}
		if (notes[0] == nil) != (notes[1] == nil) || notes[0] != nil && *notes[0] != *notes[1] {
			t.Errorf("%s: status last_note_minutes differs between label orders: %v, %v", tc.name, notes[0], notes[1])
		}
	}
}

// A claim whose run is "-" (which bops never writes) names no run, by its ref
// or by its only run: label, just as an empty one does: a bops:claimed
// comment for run=- naming this machine makes it neither stale's nor
// status's same_machine, and gives status no machine or age; its last note
// is the newest by any run.
func TestStaleAndStatusNeverMatchADashRunToAComment(t *testing.T) {
	for _, tc := range []struct {
		name, ref string
		labels    []string
		run       string
	}{
		{"ref run -", "run=-\n", nil, "-"},
		{"label run:-", "", []string{"run:-"}, "-"},
		{"empty label", "", []string{"run:"}, ""},
	} {
		a, bd, now := staleWorld(t)
		old := now.Add(-3 * time.Hour)
		n := bd.add("x-dash")
		n.Status, n.Assignee, n.Labels, n.Updated = "in_progress", "someone", tc.labels, old
		n.Comments = []string{"bops:claimed run=" + tc.run + " actor=someone machine=box", "bops:note run=OTHER\nNEXT: x"}
		n.CommentTimes = []time.Time{old, old}
		if tc.ref != "" {
			pushRefMessage(t, a, "x-dash", tc.ref+"actor=someone\nstate=held\nat="+old.Format(time.RFC3339))
		}

		out, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(staleIDs(out.Stale), "x-dash") {
			t.Errorf("%s: listed as this machine's: %+v", tc.name, out.Stale)
		}
		all, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, c := range all.Stale {
			if c.ID == "x-dash" {
				found = true
				if c.SameMachine || c.Run != tc.run {
					t.Errorf("%s: stale %+v, want same_machine=false run=%q", tc.name, c, tc.run)
				}
			}
		}
		if !found {
			t.Errorf("%s: not stale: %+v", tc.name, all)
		}

		st, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		c, ok := statusByID(st)["x-dash"]
		if !ok || c.SameMachine || c.Machine != "" || c.AgeMinutes != nil || c.Run != tc.run {
			t.Errorf("%s: status %+v, want same_machine=false, no machine or age, run=%q", tc.name, c, tc.run)
		}
		if c.LastNoteMinutes == nil { // no run: the newest note by any run, as for an empty one
			t.Errorf("%s: status gives no last note", tc.name)
		}
		mine, err := intent.Status(bg, a.env, intent.StatusOpts{OlderThan: 2 * time.Hour, Mine: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := statusByID(mine)["x-dash"]; ok {
			t.Errorf("%s: status --mine lists it", tc.name)
		}
	}
}

// leftoverRefs adds n old held refs, copies of x-orphan's (run C), named
// a-000 on, so they sort before it, each of a bead closed with a plain bd
// close that kept its run: label: the many leftover refs a plain bd close
// leaves. x-orphan is parked: blocked, with its ref's run: label.
func leftoverRefs(t *testing.T, a *rig, bd *fakeBD, n int) {
	t.Helper()
	sha := liveSHA(t, a, "x-orphan")
	git(t, a.dir, "fetch", "-q", "origin", "refs/bops/claims/x-orphan") // C's claim commit, for the push
	push := []string{"push", "-q", "origin"}
	for k := range n {
		id := fmt.Sprintf("a-%03d", k)
		b := bd.add(id)
		b.Status, b.Assignee, b.Labels = "closed", "tester", []string{"run:C"}
		push = append(push, sha+":refs/bops/claims/"+id)
	}
	git(t, a.dir, push...)
	p := bd.beads["x-orphan"]
	p.Status, p.Assignee, p.Labels, p.Title = "blocked", "tester", []string{"run:C", "touches:bops/x.go"}, "parked work"
	p.Notes = "review: https://github.com/o/r/pull/9"
}

// slowShow makes each bd show take d, as a real bd does, so reading the
// beads one call each would outrun a command budget the batched reads fit.
func slowShow(bd *fakeBD, d time.Duration) {
	bd.fail = func(args []string) error {
		if args[0] == "show" {
			time.Sleep(d)
		}
		return nil
	}
}

// With many leftover refs of closed beads ahead of it in id order, stale
// still reads a parked claim's bead within its budget: the beads are read
// showBatch to a bd call, not one call each.
func TestStaleReadsManyLeftoverRefsInFewCalls(t *testing.T) {
	a, bd, _ := staleWorld(t)
	const n = 250
	leftoverRefs(t, a, bd, n)
	slowShow(bd, 50*time.Millisecond) // one call each: 12.5 s
	ctx, cancel := context.WithTimeout(bg, 3*time.Second)
	defer cancel()
	bd.calls = nil
	out, err := intent.Stale(ctx, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Parked) != 1 || out.Parked[0].ID != "x-orphan" || out.Parked[0].Status != "blocked" {
		t.Errorf("parked %+v, want x-orphan", out.Parked)
	}
	if len(out.Orphans) != n || len(out.Warnings) != 0 {
		t.Errorf("%d orphans, want %d; warnings %q", len(out.Orphans), n, out.Warnings)
	}
	if k := slices.IndexFunc(out.Orphans, func(o intent.Orphan) bool { return o.Unread }); k >= 0 {
		t.Errorf("%s marked unread, though its bead was read", out.Orphans[k].ID)
	}
	if got := bd.count("show"); got != 3 { // 251 beads, 100 to a call
		t.Errorf("%d bd show calls, want 3", got)
	}
}

// An orphan whose bead was not read, as its read failed or the command's
// time ran out, is marked unread for scripts, beside the warning; one bd
// says does not exist, or whose bead was read, is not.
func TestStaleMarksUnreadOrphans(t *testing.T) {
	a, bd, _ := staleWorld(t)
	here := bd.beads["x-here"]
	here.Status, here.Assignee, here.Labels = "open", "", nil // a second old orphan
	for _, tc := range []struct {
		name   string
		fail   func(args []string) error
		unread bool
	}{
		{"read", nil, false},
		{"failed", func(args []string) error {
			if args[0] == "show" {
				return errors.New("bd down")
			}
			return nil
		}, true},
		{"missing", func(args []string) error {
			if args[0] == "show" {
				return errors.New("no issues found matching the provided IDs")
			}
			return nil
		}, false},
	} {
		bd.fail = tc.fail
		out, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Orphans) != 2 {
			t.Fatalf("%s: orphans %+v", tc.name, out.Orphans)
		}
		for _, o := range out.Orphans {
			if o.Unread != tc.unread {
				t.Errorf("%s: %+v, want unread %v", tc.name, o, tc.unread)
			}
		}
	}

	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	bd.fail = func(args []string) error {
		if args[0] == "show" {
			cancel() // the command's time runs out during the read
			return context.Canceled
		}
		return nil
	}
	out, err := intent.Stale(ctx, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Orphans) != 2 {
		t.Fatalf("out of time: orphans %+v", out.Orphans)
	}
	for _, o := range out.Orphans {
		if !o.Unread {
			t.Errorf("out of time: %+v, want unread", o)
		}
	}
}

// A bead bd answers for under another id (an alias, say) leaves the ref it
// was asked for unread, not missing; and when bd is not on PATH the batch
// is not read again one id at a time.
func TestStaleReadsAnAliasAnswerAsUnread(t *testing.T) {
	a, bd, _ := staleWorld(t)
	here := bd.beads["x-here"]
	here.Status, here.Assignee, here.Labels = "open", "", nil                               // a second old orphan
	bd.beads["x-orphan"].Status, bd.beads["x-orphan"].Labels = "blocked", []string{"run:C"} // parked, so missing it would hide a claim
	bd.add("x-alias").Status = "open"
	bd.aliases = map[string]string{"x-orphan": "x-alias"} // bd answers x-alias for x-orphan
	out, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range out.Orphans {
		if want := o.ID == "x-orphan"; o.Unread != want {
			t.Errorf("%+v: unread %v, want %v", o, o.Unread, want)
		}
	}
	if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "x-orphan: bead not read") {
		t.Errorf("warnings %q", out.Warnings)
	}

	// An answer for a bead asked for under another id too (x-here, twice).
	bd.aliases = map[string]string{"x-orphan": "x-here"}
	out, err = intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range out.Orphans {
		if want := o.ID == "x-orphan"; o.Unread != want {
			t.Errorf("twice: %+v: unread %v, want %v", o, o.Unread, want)
		}
	}

	bd.aliases = nil
	bd.fail = func(args []string) error {
		if args[0] == "show" {
			return bdx.ErrNotFound
		}
		return nil
	}
	bd.calls = nil
	out, err = intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := bd.count("show"); n != 1 || len(out.Orphans) != 2 || !out.Orphans[0].Unread || !out.Orphans[1].Unread {
		t.Errorf("bd not on PATH: %d show calls, want 1; orphans %+v", n, out.Orphans)
	}
}

// Once the time runs out between batches, the later batches are not read:
// their refs are orphans marked unread, a parked claim among them too.
func TestStaleCutsLaterBatchesWhenTimeRunsOut(t *testing.T) {
	a, bd, _ := staleWorld(t)
	leftoverRefs(t, a, bd, 250)
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	bd.fail = func(args []string) error {
		if args[0] == "show" {
			cancel() // after this, the first, batch is answered
		}
		return nil
	}
	bd.calls = nil
	out, err := intent.Stale(ctx, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	unread := 0
	for _, o := range out.Orphans {
		if o.Unread {
			unread++
		}
	}
	if n := bd.count("show"); n != 1 || len(out.Parked) != 0 || unread != 151 {
		t.Errorf("%d show calls, want 1; parked %+v; %d unread, want 151 (x-orphan's among them)", n, out.Parked, unread)
	}
}

// A batch read again one bead at a time stops once bd fails three reads in
// a row the same way: it fails whatever it is asked, and reading the rest
// would spend the command's time for nothing.
func TestStaleStopsReadingAFailedBatchAloneWhenBdKeepsFailing(t *testing.T) {
	a, bd, _ := staleWorld(t)
	leftoverRefs(t, a, bd, 250)
	bd.fail = func(args []string) error {
		if args[0] == "show" { // as bdx words it: the args, so each id's text differs
			return fmt.Errorf("bd %s: exit status 1: database locked", strings.Join(args, " "))
		}
		return nil
	}
	bd.calls = nil
	out, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	if n := bd.count("show"); n != 3+3 { // three batches, three reads alone in the first only
		t.Errorf("%d show calls, want 6", n)
	}
	if k := slices.IndexFunc(out.Orphans, func(o intent.Orphan) bool { return !o.Unread }); len(out.Orphans) != 251 || k >= 0 {
		t.Errorf("%d orphans, first not unread at %d", len(out.Orphans), k)
	}
}

// A bead answered under an id another batch asks for still counts as odd in
// the batch that did not ask for it, and three failures in a row at the end
// of a batch still stop the later batches being read one bead at a time.
func TestStaleJudgesEachAnswerByItsOwnBatch(t *testing.T) {
	a, bd, _ := staleWorld(t)
	leftoverRefs(t, a, bd, 250) // a-000..a-249, then x-orphan, in the third batch
	bd.aliases = map[string]string{"a-000": "x-orphan"}
	out, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	if k := slices.IndexFunc(out.Orphans, func(o intent.Orphan) bool { return o.ID == "a-000" }); k < 0 || !out.Orphans[k].Unread {
		t.Errorf("a-000 answered as x-orphan in the first batch: want an unread orphan, got %+v", out.Orphans)
	}

	bd.aliases = nil
	bd.fail = func(args []string) error {
		// The batches fail; alone, only the first batch's last three fail.
		if args[0] == "show" && (len(args) > 3 || slices.Contains([]string{"a-097", "a-098", "a-099"}, args[1])) {
			return fmt.Errorf("bd %s: exit status 1: database locked", strings.Join(args, " "))
		}
		return nil
	}
	bd.calls = nil
	if _, err := intent.Stale(bg, a.env, intent.StaleOpts{OlderThan: 2 * time.Hour, AllMachines: true}); err != nil {
		t.Fatal(err)
	}
	if n := bd.count("show"); n != 3+100 { // three batches; the first read alone, tripping at its end
		t.Errorf("%d show calls, want 103", n)
	}
}
