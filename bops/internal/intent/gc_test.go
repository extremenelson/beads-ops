package intent_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/bdx"
	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// gcWorld builds one ledger and remote, with claims made by A and C, and
// returns G, a clone that holds nothing, to run gc from:
//
//	x-closed    A, held ref 30m old, then plain bd close     delete (closed)
//	x-landed    A, landing ref 30m old, then plain bd close  delete (closed)
//	x-orphan    C, ref 3h old, ledger open              delete (orphan)
//	x-gone      C, ref 3h old, bead not on the ledger   delete (orphan)
//	x-live      A, claimed and in progress              untouched
//	x-landing   A, landing ref, still in progress       untouched: sweep's
//	x-young     C, ref now, ledger open                 untouched: maybe pending
//	x-reopened  C, ref now, bead closed before it       kept: a pending claim
func gcWorld(t *testing.T) (a, c, g *rig, bd *fakeBD) {
	t.Helper()
	remote := bareRemote(t)
	bd = newBD()
	now := time.Now().UTC()
	for _, id := range []string{"x-closed", "x-landed", "x-orphan", "x-gone", "x-live", "x-landing", "x-young", "x-reopened"} {
		bd.add(id)
	}
	a = client(t, remote, "A", bd)
	c = client(t, remote, "C", bd)
	g = client(t, remote, "G", bd)
	closeRaw := func(id string) { // what plain `bd close` leaves
		n := bd.beads[id]
		n.Status, n.Updated = "closed", now
	}
	mustClaim(t, a, "x-live")
	a.env.Lock.Now = func() time.Time { return now.Add(-30 * time.Minute) } // worked half an hour, then closed
	mustClaim(t, a, "x-closed")
	closeRaw("x-closed")
	for _, id := range []string{"x-landed", "x-landing"} {
		mustClaim(t, a, id)
		markLanded(bd.beads[id])
		if out, err := intent.Release(bg, a.env, id, "done"); err != nil || out.Outcome != intent.OutcomeReleased {
			t.Fatalf("release done: %+v, %v", out, err)
		}
	}
	closeRaw("x-landed")
	a.env.Lock.Now = nil
	c.env.Lock.Now = func() time.Time { return now.Add(-3 * time.Hour) }
	mustClaim(t, c, "x-orphan")
	mustClaim(t, c, "x-gone")
	c.env.Lock.Now = nil
	mustClaim(t, c, "x-young")
	mustClaim(t, c, "x-reopened")
	for _, id := range []string{"x-orphan", "x-young"} {
		n := bd.beads[id]
		n.Status, n.Assignee, n.Labels = "open", "", nil // the ledger write never landed
	}
	bd.beads["x-reopened"].Status = "closed" // Updated stays at the fixture's old date
	delete(bd.beads, "x-gone")
	bd.fail = func(args []string) error {
		if args[0] == "show" && args[1] == "x-gone" {
			// What bdx returns for bd's --json error on an unknown id.
			return errors.New("bd show x-gone --json: exit status 1: no issues found matching the provided IDs (some IDs may reference deleted/purged records)")
		}
		return nil
	}
	return a, c, g, bd
}

func gcIDs(gs []intent.GCRef) string {
	var s []string
	for _, x := range gs {
		s = append(s, x.ID)
	}
	return strings.Join(s, ",")
}

func TestGCDryRunListsClosedAndOrphanRefsAndWritesNothing(t *testing.T) {
	a, _, g, bd := gcWorld(t)
	bd.calls = nil
	out, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := gcIDs(out.WouldDelete); got != "x-closed,x-gone,x-landed,x-orphan" || len(out.Deleted) != 0 || !out.DryRun || out.Negative() {
		t.Fatalf("would_delete = %q: %+v", got, out)
	}
	why := map[string]string{}
	for _, x := range out.WouldDelete {
		why[x.ID] = x.Why
	}
	if why["x-closed"] != intent.GCClosed || why["x-landed"] != intent.GCClosed || why["x-orphan"] != intent.GCOrphan || why["x-gone"] != intent.GCOrphan {
		t.Errorf("why = %v", why)
	}
	if gcIDs(out.Kept) != "x-reopened" || !strings.Contains(out.Kept[0].Detail, "pending") {
		t.Errorf("kept = %+v", out.Kept)
	}
	for _, c := range bd.calls {
		if c[0] == "dolt" || c[0] == "update" || c[0] == "label" || c[0] == "close" {
			t.Errorf("dry run ran bd %v", c)
		}
	}
	for _, id := range []string{"x-closed", "x-landed", "x-orphan", "x-gone"} {
		if liveSHA(t, a, id) == "" {
			t.Errorf("dry run removed %s's ref", id)
		}
	}
}

// The motivating case: beads closed with plain bd close leave their refs, and
// a real run removes them, after which stale lists no orphans.
func TestGCDeletesRefsOfBeadsClosedWithPlainBdClose(t *testing.T) {
	a, _, g, bd := gcWorld(t)
	bd.calls = nil
	out, err := intent.GC(bg, g.env, intent.GCOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if got := gcIDs(out.Deleted); got != "x-closed,x-gone,x-landed,x-orphan" || len(out.Failed) != 0 || out.Negative() {
		t.Fatalf("deleted = %q: %+v", got, out)
	}
	if bd.count("dolt pull") != 1 {
		t.Errorf("a real run must pull the ledger first: %v", bd.calls)
	}
	for _, id := range []string{"x-closed", "x-landed", "x-orphan", "x-gone"} {
		if liveSHA(t, a, id) != "" {
			t.Errorf("%s's ref survived gc", id)
		}
	}
	for _, id := range []string{"x-live", "x-landing", "x-young", "x-reopened"} {
		if liveSHA(t, a, id) == "" {
			t.Errorf("gc deleted %s's ref", id)
		}
	}
	st, err := intent.Stale(bg, g.env, intent.StaleOpts{AllMachines: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Orphans) != 0 {
		t.Errorf("stale after gc lists orphans: %+v", st.Orphans)
	}
	if bd.beads["x-closed"].Status != "closed" || bd.wrote("x-closed") {
		t.Errorf("gc touched the ledger: %v", bd.calls)
	}
	// A bead missing from the ledger has no claim display to clear.
	for _, d := range out.Deleted {
		if d.ID == "x-gone" && (d.RunLabel != "" || d.Assignee != "") || bd.wrote("x-gone") || bd.count("update") != 0 {
			t.Errorf("gc cleared a display it never read: %+v, calls %v", d, bd.calls)
		}
	}
}

// A ref name may hold what a bead id may not. gc never hands such an id to
// bd or the forge, whose failing calls would copy it raw into their errors,
// and bd would read a leading '-' as a flag; it leaves the ref alone and warns,
// naming it as lock.ShowID does.
func TestGCNeverPassesAnInvalidRefIDToBDOrTheForge(t *testing.T) {
	for _, dry := range []bool{true, false} {
		a, _, g, bd := gcWorld(t)
		refs := []string{"x;$(id)", "-x-1"} // a ref name may not hold a backslash
		for _, name := range refs {
			git(t, a.dir, "push", "-q", "origin", liveSHA(t, a, "x-closed")+":refs/bops/claims/"+name)
			n := bd.add(name)
			n.Status, n.Updated = "closed", time.Now().UTC()
		}
		n := bd.add(`a\b`)
		n.Status, n.Assignee, n.Labels = "in_progress", "someone", []string{"run:RAW"}
		f := badIDBD(bd)
		out, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: dry, Forge: f})
		if err != nil {
			t.Fatalf("dry=%v: %v", dry, err)
		}
		for _, list := range [][]intent.GCRef{out.Deleted, out.WouldDelete, out.Kept, out.Failed, out.Skipped} {
			for _, r := range list {
				if slices.Contains(badIDs, r.ID) || slices.Contains(refs, r.ID) {
					t.Errorf("dry=%v: gc judged %q: %+v", dry, r.ID, r)
				}
			}
		}
		checkNoBadID(t, bd, f, out, out.Warnings, append([]string{`a\b`}, refs...)...)
		checkInvalidIDs(t, fmt.Sprintf("dry=%v", dry), out.InvalidIDs, map[string][]string{
			"x;$(id)": {intent.SeenRef}, "-x-1": {intent.SeenRef}, `a\b`: {intent.SeenLedger}})
		if out.InvalidIDsTotal != 3 {
			t.Errorf("dry=%v: invalid_ids_total %d, want 3", dry, out.InvalidIDsTotal)
		}
		if out.Negative() {
			t.Errorf("dry=%v: invalid ids made gc negative: %+v", dry, out)
		}
		got := git(t, a.dir, "ls-remote", "origin", "refs/bops/claims/*")
		for _, name := range refs {
			if !strings.Contains(got, "refs/bops/claims/"+name) {
				t.Errorf("dry=%v: gc deleted the ref %q", dry, name)
			}
		}
	}
}

// A preview offers each would_delete ref's id as its only entry, and nothing
// for a ref whose name, which anyone with push access to the lock remote can
// write, is not a valid bead id: a person pastes those entries into a shell.
// Such a ref is not judged at all, only warned about.
func TestGCPreviewOffersNoInvalidRefIDAsAnOnlyEntry(t *testing.T) {
	a, _, g, bd := gcWorld(t)
	bad := []string{"x;$(id)", "x|`id`", "x&(id)"}
	for _, id := range bad {
		git(t, a.dir, "push", "-q", "origin", liveSHA(t, a, "x-closed")+":refs/bops/claims/"+id)
		n := bd.add(id)
		n.Status, n.Updated = "closed", time.Now().UTC()
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	only := map[string]string{}
	for _, x := range out.WouldDelete {
		only[x.ID] = x.Only
	}
	for _, id := range bad {
		if _, listed := only[id]; listed || !slices.Contains(out.Warnings, lock.ShowID(id)+": "+intent.InvalidIDReason) {
			t.Errorf("%q: listed %v; want only a warning: %+v", id, listed, out)
		}
	}
	for _, id := range []string{"x-closed", "x-landed", "x-orphan", "x-gone"} {
		if only[id] != id {
			t.Errorf("%s: only %q", id, only[id])
		}
	}
}

// A ref is re-judged under the bead's lock: an orphan claimed meanwhile stays.
func TestGCKeepsARefWhoseBeadWasClaimedSinceItWasRead(t *testing.T) {
	_, c, g, bd := gcWorld(t)
	shows := 0
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "show" && args[1] == "x-orphan" {
			if shows++; shows == 2 { // the re-read under the lock
				n := bd.beads["x-orphan"]
				n.Status, n.Assignee, n.Labels = "in_progress", "tester", []string{"run:C"}
			}
		}
		return prev(args)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Kept) != "x-orphan" || len(out.Deleted) != 0 || !out.Negative() {
		t.Fatalf("%+v", out)
	}
	if liveSHA(t, c, "x-orphan") == "" {
		t.Error("gc deleted a ref claimed since it read it")
	}
}

// The delete carries a lease on the sha gc read, so a ref re-taken meanwhile
// is left with its new holder.
func TestGCLeavesARefRetakenMeanwhile(t *testing.T) {
	_, c, g, _ := gcWorld(t)
	var taken string
	g.git.beforePush = func() {
		takeOver(t, c, "x-orphan")
		taken = liveSHA(t, c, "x-orphan")
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Failed) != "x-orphan" || !strings.Contains(out.Failed[0].Detail, "changed since gc read it") || !out.Negative() {
		t.Fatalf("%+v", out)
	}
	if got := liveSHA(t, c, "x-orphan"); got == "" || got != taken {
		t.Errorf("ref = %q, want the new holder's %q", got, taken)
	}
}

// A closed bead this clone still holds is the holder's to release.
func TestGCKeepsARefThisCloneHolds(t *testing.T) {
	a, _, _, _ := gcWorld(t)
	out, err := intent.GC(bg, a.env, intent.GCOpts{Only: []string{"x-closed"}})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Kept) != "x-closed" || !strings.Contains(out.Kept[0].Detail, "held by run A") || !out.Negative() {
		t.Fatalf("%+v", out)
	}
	if liveSHA(t, a, "x-closed") == "" {
		t.Error("gc deleted a ref this clone holds")
	}
}

func TestGCOnlySkipsIDsThatAreNotGarbage(t *testing.T) {
	a, _, g, _ := gcWorld(t)
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-live", "x-none", "x-closed"}})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Deleted) != "x-closed" || gcIDs(out.Skipped) != "x-live" || !out.Negative() {
		t.Fatalf("%+v", out)
	}
	if liveSHA(t, a, "x-live") == "" || liveSHA(t, a, "x-orphan") == "" {
		t.Error("gc deleted a ref --only did not name")
	}
	if _, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"bad/id"}}); err == nil {
		t.Error("an invalid --only id was accepted")
	}
}

func TestGCDeletesNothingWhenThePullFailsOrTheLockIsOff(t *testing.T) {
	a, _, g, bd := gcWorld(t)
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "pull" {
			return errors.New("pull failed")
		}
		return prev(args)
	}
	if _, err := intent.GC(bg, g.env, intent.GCOpts{}); err == nil || !strings.Contains(err.Error(), "nothing was deleted") {
		t.Errorf("pull failure: err = %v", err)
	}
	bd.fail = prev
	g.git.offline = true
	if _, err := intent.GC(bg, g.env, intent.GCOpts{}); err == nil || !strings.Contains(err.Error(), "nothing was deleted") {
		t.Errorf("fetch failure: err = %v", err)
	}
	g.git.offline = false
	if liveSHA(t, a, "x-orphan") == "" || liveSHA(t, a, "x-closed") == "" {
		t.Error("a failed run deleted a ref")
	}
	g.env.LockOff = true
	if _, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: true}); !errors.Is(err, intent.ErrPrecondition) {
		t.Errorf("lock off: err = %v", err)
	}
}

// Only bd's own wording means a bead is missing: an error that merely says
// "not found", such as bd missing from PATH, leaves the ref, unjudged.
func TestGCKeepsAnOrphanWhoseBeadCannotBeRead(t *testing.T) {
	_, _, g, bd := gcWorld(t)
	for _, failure := range []error{bdx.ErrNotFound, errors.New("bd show x-gone --json: exit status 1: database not found")} {
		bd.fail = func(args []string) error {
			if args[0] == "show" && args[1] == "x-gone" {
				return failure
			}
			return nil
		}
		out, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: true})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(gcIDs(out.WouldDelete), "x-gone") {
			t.Errorf("%v: x-gone listed for deletion: %+v", failure, out.WouldDelete)
		}
		k := slices.IndexFunc(out.Failed, func(x intent.GCRef) bool { return x.ID == "x-gone" })
		if k < 0 || !strings.HasPrefix(out.Failed[k].Detail, "unread: ") || !out.Negative() {
			t.Errorf("%v: failed = %+v, want x-gone failed as unread, and a negative run", failure, out.Failed)
		}
	}
}

// The re-read under the lock guards closed beads too: one reopened meanwhile
// keeps its ref, and one that cannot be read again is not deleted.
func TestGCReReadsAClosedBeadUnderTheLock(t *testing.T) {
	a, _, g, bd := gcWorld(t)
	shows := map[string]int{}
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "show" {
			shows[args[1]]++
			if shows[args[1]] == 2 { // the re-read under the lock
				switch args[1] {
				case "x-closed":
					bd.beads["x-closed"].Status = "open" // reopened, not claimed
				case "x-landed":
					return errors.New("bd show x-landed --json: exit status 1: database is locked")
				}
			}
		}
		return prev(args)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-closed", "x-landed"}})
	if err == nil || !strings.Contains(err.Error(), "x-landed") {
		t.Errorf("err = %v, want the x-landed re-read failure", err)
	}
	if gcIDs(out.Kept) != "x-closed" || out.Kept[0].Detail != "changed since gc read it: now open" {
		t.Errorf("kept = %+v", out.Kept)
	}
	if gcIDs(out.Failed) != "x-landed" || !strings.HasPrefix(out.Failed[0].Detail, "re-read: ") || len(out.Deleted) != 0 {
		t.Errorf("failed = %+v, deleted = %+v", out.Failed, out.Deleted)
	}
	for _, id := range []string{"x-closed", "x-landed"} {
		if liveSHA(t, a, id) == "" {
			t.Errorf("gc deleted %s's ref", id)
		}
	}
}

// Naming a kept ref in a real run is a run that left what it meant to delete.
func TestGCOnlyNamingAKeptRefIsNegative(t *testing.T) {
	_, _, g, _ := gcWorld(t)
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-reopened"}})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Kept) != "x-reopened" || !out.Negative() {
		t.Fatalf("%+v", out)
	}
	if out, _ := intent.GC(bg, g.env, intent.GCOpts{DryRun: true, Only: []string{"x-reopened"}}); out.Negative() {
		t.Errorf("a preview is never negative for a kept ref: %+v", out)
	}
}

// An id with no ref at all, as on a rerun after a cut-short run, is done.
func TestGCOnlyAnAbsentRefIsNotNegative(t *testing.T) {
	_, _, g, _ := gcWorld(t)
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-none"}})
	if err != nil || out.Negative() || len(out.Skipped) != 0 || !slices.Contains(out.Warnings, "x-none: no claim ref and nothing gc takes off, so nothing to delete") {
		t.Fatalf("%+v, %v", out, err)
	}
}

// A held bead a person parked (blocked or deferred) is still held: gc keeps
// its ref, as stale lists it under parked. One showing another claim, or an
// open bead still carrying the ref's claim, is an orphan gc deletes.
func TestGCKeepsTheRefOfAParkedClaim(t *testing.T) {
	for _, tc := range []struct {
		status, assignee string
		labels           []string
		kept             bool
	}{
		{"blocked", "tester", []string{"run:C"}, true},
		{"deferred", "tester", []string{"run:C"}, true},
		{"blocked", "", []string{"run:C"}, true},
		{"blocked", "tester", nil, false}, // the actor as assignee alone: an orphan, judged on its work evidence
		{"deferred", "tester", nil, false},
		{"blocked", "someone", []string{"run:Z"}, false},
		{"open", "tester", []string{"run:C"}, false}, // only blocked or deferred is parked
		{"open", "tester", nil, false},
		{"ready", "", []string{"run:C"}, false},
		{"in_review", "tester", []string{"run:C"}, false}, // a status bd lets a team define
	} {
		_, c, g, bd := gcWorld(t)
		n := bd.beads["x-orphan"]
		n.Status, n.Assignee, n.Labels = tc.status, tc.assignee, tc.labels
		out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
		if err != nil {
			t.Fatal(err)
		}
		if tc.kept {
			if gcIDs(out.Kept) != "x-orphan" || !strings.Contains(out.Kept[0].Detail, "parked claim") || len(out.Deleted) != 0 {
				t.Errorf("%+v: %+v", tc, out)
			}
			if liveSHA(t, c, "x-orphan") == "" {
				t.Errorf("%+v: gc deleted a parked claim's ref", tc)
			}
		} else if gcIDs(out.Deleted) != "x-orphan" {
			t.Errorf("%+v: want the orphan deleted: %+v", tc, out)
		}
	}
}

// A bead set open from parked within stale_minutes, still carrying an old
// ref's claim, is kept: the ref is old by design, and its holder's sync may
// yet show the bead in progress. Once the bead has been quiet that long, the
// ref is an orphan gc deletes when no work shows.
func TestGCKeepsARefWhoseBeadLeftParkedWithinStaleMinutes(t *testing.T) {
	_, c, g, bd := gcWorld(t)
	n := bd.beads["x-orphan"]
	n.Status, n.Assignee, n.Labels, n.Updated = "open", "tester", []string{"run:C"}, time.Now().UTC().Add(-10*time.Minute)
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Kept) != "x-orphan" || !strings.Contains(out.Kept[0].Detail, "changed within stale_minutes") || liveSHA(t, c, "x-orphan") == "" {
		t.Fatalf("%+v", out)
	}
	for _, at := range []time.Time{{}, time.Now().UTC().Add(time.Hour)} { // unreadable, or ahead of this clock
		n.Updated = at
		if out, err = intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}}); err != nil || gcIDs(out.Kept) != "x-orphan" || !strings.Contains(out.Kept[0].Detail, "check it by hand") {
			t.Fatalf("updated %v: %+v, %v", at, out, err)
		}
	}
	// stale_minutes (120) and 10 minutes ago: inside the 15 minutes of skew.
	n.Updated = time.Now().UTC().Add(-130 * time.Minute)
	if out, err = intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}, DryRun: true}); err != nil || gcIDs(out.Kept) != "x-orphan" || !strings.Contains(out.Kept[0].Detail, "changed within stale_minutes") {
		t.Fatalf("within the skew: %+v, %v", out, err)
	}
	n.Updated = time.Now().UTC().Add(-3 * time.Hour)
	if out, err = intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}}); err != nil || gcIDs(out.Deleted) != "x-orphan" {
		t.Fatalf("%+v, %v", out, err)
	}
}

// An orphan is re-judged under the bead's lock: one whose bead a holder has
// since parked with the ref's claim (a claim's ledger write that arrived
// late, then a block) is kept as a parked claim, not deleted.
func TestGCKeepsAnOrphanParkedSinceItWasRead(t *testing.T) {
	_, c, g, bd := gcWorld(t)
	shows := 0
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "show" && args[1] == "x-orphan" {
			if shows++; shows == 2 { // the re-read under the lock
				n := bd.beads["x-orphan"]
				n.Status, n.Assignee, n.Labels = "blocked", "tester", []string{"run:C"}
			}
		}
		return prev(args)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Kept) != "x-orphan" || !strings.Contains(out.Kept[0].Detail, "parked claim") || liveSHA(t, c, "x-orphan") == "" {
		t.Fatalf("%+v", out)
	}
}

// gc reads an orphan's bead once to judge it, the read stale made, and again
// under the bead's lock before deleting; a preview reads it once.
func TestGCReadsAnOrphansBeadOnceBeforeTheLock(t *testing.T) {
	for _, dry := range []bool{true, false} {
		_, _, g, bd := gcWorld(t)
		bd.calls = nil
		if _, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: dry, Only: []string{"x-orphan"}}); err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, c := range bd.calls {
			if c[0] == "show" && c[1] == "x-orphan" {
				n++
			}
		}
		if want := map[bool]int{true: 1, false: 2}[dry]; n != want {
			t.Errorf("dry run %v: x-orphan read %d times, want %d", dry, n, want)
		}
	}
}

// An old ref whose bead is in progress under another run's claim is an
// orphan stale never reads: gc reads it itself, and deletes the ref.
func TestGCDeletesAnOrphanWhoseBeadIsInProgressUnderAnotherClaim(t *testing.T) {
	_, c, g, bd := gcWorld(t)
	n := bd.beads["x-orphan"]
	n.Status, n.Assignee, n.Labels = "in_progress", "someone", []string{"run:Z"}
	bd.calls = nil
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Deleted) != "x-orphan" || liveSHA(t, c, "x-orphan") != "" {
		t.Fatalf("%+v", out)
	}
	// The other claim's display stays.
	if d := out.Deleted[0]; d.RunLabel != "" || d.Assignee != "" || n.Assignee != "someone" || !slices.Equal(n.Labels, []string{"run:Z"}) || bd.count("update") != 0 {
		t.Errorf("deleted %+v, bead %+v, calls %v", d, n, bd.calls)
	}
}

// A deadline that cuts short stale's read of an orphan's bead deletes
// nothing: the run stops (here at its next read of the refs) with the ref
// unjudged.
func TestGCDeletesNothingWhenTheDeadlineCutsStalesReadShort(t *testing.T) {
	_, c, g, bd := gcWorld(t)
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "show" && args[1] == "x-orphan" {
			cancel()
			return context.Canceled
		}
		return prev(args)
	}
	out, err := intent.GC(ctx, g.env, intent.GCOpts{})
	if err == nil && len(out.Deleted) != 0 {
		t.Fatalf("%+v", out)
	}
	if liveSHA(t, c, "x-orphan") == "" {
		t.Error("gc deleted a ref after its run was cut short")
	}
}

// Clocks differ between machines: a fresh ref a little older than the close
// may still be a claim of the reopened bead, so it waits for stale_minutes.
func TestGCAllowsForClockSkewOnAClosedBead(t *testing.T) {
	_, _, g, bd := gcWorld(t)
	bd.beads["x-reopened"].Updated = time.Now().UTC().Add(5 * time.Minute) // the closer's clock runs ahead
	out, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: true, Only: []string{"x-reopened"}})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Kept) != "x-reopened" || len(out.WouldDelete) != 0 {
		t.Fatalf("%+v", out)
	}
}

// A missing bead frees only an orphan's ref: a fresh claim whose bead this
// ledger has not seen yet keeps it.
func TestGCKeepsAYoungRefWhoseBeadIsMissing(t *testing.T) {
	a, _, g, bd := gcWorld(t)
	delete(bd.beads, "x-young")
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "show" && args[1] == "x-young" {
			return errors.New("bd show x-young --json: exit status 1: no issues found matching the provided IDs")
		}
		return prev(args)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{})
	if err != nil {
		t.Fatal(err)
	}
	k := slices.IndexFunc(out.Kept, func(x intent.GCRef) bool { return x.ID == "x-young" })
	if k < 0 || !strings.Contains(out.Kept[k].Detail, "not an orphan stale lists") {
		t.Fatalf("kept = %+v", out.Kept)
	}
	if liveSHA(t, a, "x-young") == "" {
		t.Error("gc deleted a young ref whose bead is missing")
	}
}

// Stale and gc read the refs apart: a claim that replaced an orphan's ref in
// between is fresh, and gc must not take it for the orphan stale judged.
func TestGCLeavesAClaimThatReplacedAnOrphanAfterStaleRead(t *testing.T) {
	_, c, g, _ := gcWorld(t)
	var fresh string
	g.git.afterSeen = func() { // after stale's read of the refs
		takeOver(t, c, "x-orphan") // dated now
		fresh = liveSHA(t, c, "x-orphan")
		if err := g.env.Lock.Fetch(bg); err != nil {
			t.Fatal(err)
		}
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(gcIDs(out.Deleted), "x-orphan") {
		t.Fatalf("deleted the fresh claim: %+v", out)
	}
	if got := liveSHA(t, c, "x-orphan"); got != fresh {
		t.Errorf("ref = %q, want the fresh claim %q", got, fresh)
	}
}

// A preview already lists what this clone holds under kept, so its
// would_delete is what a real run deletes.
func TestGCPreviewKeepsARefThisCloneHolds(t *testing.T) {
	a, _, _, _ := gcWorld(t)
	out, err := intent.GC(bg, a.env, intent.GCOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(gcIDs(out.WouldDelete), "x-closed") {
		t.Errorf("would_delete lists a ref this clone holds: %+v", out.WouldDelete)
	}
	k := slices.IndexFunc(out.Kept, func(x intent.GCRef) bool { return x.ID == "x-closed" })
	if k < 0 || !strings.Contains(out.Kept[k].Detail, "held by run A") {
		t.Errorf("kept = %+v", out.Kept)
	}
}

// gc's keep reason for a ref this clone holds names the holding run in a
// form no shell acts on.
func TestGCKeepReasonEscapesAHoldRun(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-closed")
	a := client(t, remote, "A;id", bd)
	now := time.Now().UTC()
	a.env.Lock.Now = func() time.Time { return now.Add(-30 * time.Minute) }
	mustClaim(t, a, "x-closed")
	n := bd.beads["x-closed"]
	n.Status, n.Updated = "closed", now
	out, err := intent.GC(bg, a.env, intent.GCOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	k := slices.IndexFunc(out.Kept, func(x intent.GCRef) bool { return x.ID == "x-closed" })
	if k < 0 || !strings.Contains(out.Kept[k].Detail, `held by run invalid-run:A\x3bid of this clone`) || strings.Contains(out.Kept[k].Detail, "A;id") {
		t.Errorf("kept = %+v", out.Kept)
	}
}

// A bead another bops process here is working on waits for the next gc: the
// run is negative, not an error, and the ref stays.
func TestGCLeavesABusyBeadForTheNextRun(t *testing.T) {
	a, _, g, _ := gcWorld(t)
	unlock, err := g.store.LockBead("x-orphan")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
	if err != nil {
		t.Fatalf("a busy bead is not an error: %v", err)
	}
	if gcIDs(out.Failed) != "x-orphan" || !out.Negative() {
		t.Fatalf("%+v", out)
	}
	if liveSHA(t, a, "x-orphan") == "" {
		t.Error("gc deleted a busy bead's ref")
	}
}

// Out of time while judging, the rest is not reached, never quietly kept.
func TestGCOutOfTimeListsTheRestAsFailed(t *testing.T) {
	_, _, g, bd := gcWorld(t)
	ctx, cancel := context.WithCancel(bg)
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "show" && args[1] == "x-closed" {
			cancel() // the budget ends during the first bead's read
		}
		return prev(args)
	}
	out, err := intent.GC(ctx, g.env, intent.GCOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Failed) == 0 || !out.Negative() || !strings.Contains(out.Failed[0].Detail, "not reached") {
		t.Fatalf("%+v", out)
	}
}

// Claims write the ledger beside the lock remote; a Dolt remote on another
// repository is another ledger, where live claims look missing or closed.
func TestGCRefusesALedgerOnAnotherRepository(t *testing.T) {
	a, _, g, bd := gcWorld(t)
	bd.remotes = `[{"name":"origin","url":"git+https://example.invalid/other/repo.git"}]`
	bd.calls = nil
	if _, err := intent.GC(bg, g.env, intent.GCOpts{}); err == nil {
		t.Fatal("gc ran against a ledger on another repository")
	}
	if bd.count("dolt pull") != 0 || liveSHA(t, a, "x-orphan") == "" || liveSHA(t, a, "x-closed") == "" {
		t.Errorf("gc pulled or deleted: %v", bd.calls)
	}
}

// A read cut off by the end of the command's time is not a verdict either.
func TestGCAReadCutOffByTheBudgetIsFailed(t *testing.T) {
	_, _, g, bd := gcWorld(t)
	ctx, cancel := context.WithCancel(bg)
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "show" && args[1] == "x-young" { // the last ref
			cancel()
			return context.Canceled
		}
		return prev(args)
	}
	out, err := intent.GC(ctx, g.env, intent.GCOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	k := slices.IndexFunc(out.Failed, func(x intent.GCRef) bool { return x.ID == "x-young" })
	if k < 0 || !strings.Contains(out.Failed[k].Detail, "not reached") || !out.Negative() {
		t.Fatalf("%+v", out)
	}
}

// gc --only reads the beads of the refs it names, not every orphan's.
func TestGCOnlyReadsOnlyTheNamedBeads(t *testing.T) {
	_, _, g, bd := gcWorld(t)
	bd.calls = nil
	if _, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: true, Only: []string{"x-closed"}}); err != nil {
		t.Fatal(err)
	}
	if n := bd.count("show x-orphan"); n != 0 {
		t.Errorf("x-orphan read %d times by gc --only x-closed", n)
	}
}

// gcBead is the fixture bead id as gc's fake ledger holds it.
func gcBead(bd *fakeBD, id string) (status, assignee string, labels []string) {
	n := bd.beads[id]
	return n.Status, n.Assignee, n.Labels
}

// When gc deletes an orphan ref on a bead that is not in progress, it takes
// the dead run's claim display off too: the ref's run: label and, with it,
// the assignee when it is the ref's actor, so a plain claim no longer refuses
// the bead. The preview lists both and writes nothing; the real run pushes
// the ledger once. Another person's assignee, and other labels, stay, and so
// does the ref's actor as assignee without the run: label: a hand
// assignment, as far as gc can tell.
func TestGCClearsTheClaimDisplayOfAnOrphansBead(t *testing.T) {
	for _, tc := range []struct {
		status, assignee   string
		labels             []string
		wantRun, wantActor string
		leftAssignee       string
		leftLabels         []string
	}{
		{"open", "tester", []string{"run:C", "keep"}, "run:C", "tester", "", []string{"keep"}},
		{"blocked", "tester", nil, "", "", "tester", nil}, // the actor as assignee alone: not parked, and kept
		{"deferred", "tester", nil, "", "", "tester", nil},
		{"open", "tester", []string{"keep"}, "", "", "tester", []string{"keep"}},
		{"open", "tester", []string{"run:Z"}, "", "", "tester", []string{"run:Z"}}, // another run's label
		{"in_review", "", []string{"run:C"}, "run:C", "", "", nil},
		{"open", "someone", []string{"run:C"}, "run:C", "", "someone", nil},
		{"open", "someone", []string{"run:Z"}, "", "", "someone", []string{"run:Z"}},
	} {
		_, c, g, bd := gcWorld(t)
		n := bd.beads["x-orphan"]
		n.Status, n.Assignee, n.Labels = tc.status, tc.assignee, tc.labels
		bd.calls = nil
		out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}, DryRun: true})
		if err != nil || gcIDs(out.WouldDelete) != "x-orphan" {
			t.Fatalf("%+v: preview %+v, %v", tc, out, err)
		}
		w := out.WouldDelete[0]
		if w.RunLabel != tc.wantRun || w.Assignee != tc.wantActor {
			t.Errorf("%+v: preview lists run_label %q assignee %q", tc, w.RunLabel, w.Assignee)
		}
		if bd.count("update") != 0 || bd.count("dolt push") != 0 {
			t.Errorf("%+v: the preview wrote: %v", tc, bd.calls)
		}
		out, err = intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
		if err != nil || gcIDs(out.Deleted) != "x-orphan" || liveSHA(t, c, "x-orphan") != "" {
			t.Fatalf("%+v: %+v, %v", tc, out, err)
		}
		if d := out.Deleted[0]; d.RunLabel != tc.wantRun || d.Assignee != tc.wantActor {
			t.Errorf("%+v: deleted lists run_label %q assignee %q", tc, d.RunLabel, d.Assignee)
		}
		// A kept assignee that is the ref's actor is named in the detail,
		// as nothing lists the bead once its ref is gone.
		kept := tc.leftAssignee == "tester"
		for _, e := range []intent.GCRef{w, out.Deleted[0]} {
			if strings.Contains(e.Detail, "keeps its assignee") != kept || kept && !strings.Contains(e.Detail, "bd update x-orphan --assignee ''") {
				t.Errorf("%+v: detail %q", tc, e.Detail)
			}
		}
		status, assignee, labels := gcBead(bd, "x-orphan")
		if status != tc.status || assignee != tc.leftAssignee || !slices.Equal(labels, tc.leftLabels) {
			t.Errorf("%+v: bead left %s %q %v", tc, status, assignee, labels)
		}
		cleared := tc.wantRun != "" || tc.wantActor != ""
		if push := bd.count("dolt push"); push != map[bool]int{true: 1, false: 0}[cleared] {
			t.Errorf("%+v: %d ledger pushes", tc, push)
		}
		if !cleared && bd.count("update") != 0 {
			t.Errorf("%+v: wrote a bead with nothing to clear: %v", tc, bd.calls)
		}
	}
}

// A bead reclaimed while gc re-checked and deleted the ref (a plain bd
// claim takes no bops lock) keeps its new claim's display: gc reads the bead
// again just before clearing anything.
func TestGCLeavesTheDisplayOfABeadReclaimedMeanwhile(t *testing.T) {
	for _, reclaim := range []struct{ status, assignee, label, wantRun string }{
		{"in_progress", "tester", "run:D", ""}, // the same person, by a new run
		{"in_progress", "someone", "run:C", ""},
		{"open", "someone", "run:C", "run:C"}, // assigned to someone else: only the dead run's label goes
	} {
		_, c, g, bd := gcWorld(t)
		n := bd.beads["x-orphan"]
		n.Status, n.Assignee, n.Labels = "open", "tester", []string{"run:C"}
		shows := 0
		prev := bd.fail
		bd.fail = func(args []string) error {
			if args[0] == "show" && args[1] == "x-orphan" {
				if shows++; shows == 3 { // the read before the clear, after the delete
					n.Status, n.Assignee, n.Labels = reclaim.status, reclaim.assignee, []string{reclaim.label}
				}
			}
			return prev(args)
		}
		bd.calls = nil
		out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
		if err != nil || gcIDs(out.Deleted) != "x-orphan" || liveSHA(t, c, "x-orphan") != "" || shows != 3 {
			t.Fatalf("%+v: %+v, %v (shows %d)", reclaim, out, err, shows)
		}
		if d := out.Deleted[0]; d.RunLabel != reclaim.wantRun || d.Assignee != "" {
			t.Errorf("%+v: lists %+v", reclaim, d)
		}
		left := []string{reclaim.label}
		if reclaim.wantRun != "" {
			left = nil
		}
		if n.Status != reclaim.status || n.Assignee != reclaim.assignee || !slices.Equal(n.Labels, left) || (reclaim.wantRun == "") != (bd.count("update") == 0) {
			t.Errorf("%+v: the new claim's display changed: %+v, calls %v", reclaim, n, bd.calls)
		}
	}
}

// A clear that fails leaves the ref deleted and lists the bead under failed,
// with how to clear it by hand, and the run is an error.
func TestGCListsAFailedClearUnderFailed(t *testing.T) {
	_, c, g, bd := gcWorld(t)
	n := bd.beads["x-orphan"]
	n.Status, n.Assignee, n.Labels = "open", "tester", []string{"run:C"}
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "update" && args[1] == "x-orphan" {
			return errors.New("update: database is locked")
		}
		return prev(args)
	}
	bd.calls = nil
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
	if err == nil || gcIDs(out.Failed) != "x-orphan" || !strings.Contains(out.Failed[0].Detail, "stayed on the bead") || liveSHA(t, c, "x-orphan") != "" || !out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	if f := out.Failed[0]; f.RunLabel != "run:C" || f.Assignee != "tester" {
		t.Errorf("failed entry does not name what stayed: %+v", f)
	}
	if n.Assignee != "tester" || bd.count("dolt push") != 0 {
		t.Errorf("bead %+v, calls %v", n, bd.calls)
	}
}

// A read before the clear that fails leaves the display, listed under
// failed with what the read under the lock found on the bead.
func TestGCListsAClearWhoseReadFailedUnderFailed(t *testing.T) {
	_, c, g, bd := gcWorld(t)
	n := bd.beads["x-orphan"]
	n.Status, n.Assignee, n.Labels = "open", "tester", []string{"run:C"}
	shows := 0
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "show" && args[1] == "x-orphan" {
			if shows++; shows == 3 { // the read before the clear, after the delete
				return errors.New("show: database is locked")
			}
		}
		return prev(args)
	}
	bd.calls = nil
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
	if err == nil || gcIDs(out.Failed) != "x-orphan" || liveSHA(t, c, "x-orphan") != "" || shows != 3 {
		t.Fatalf("%+v, %v (shows %d)", out, err, shows)
	}
	if f := out.Failed[0]; f.RunLabel != "run:C" || f.Assignee != "tester" || !strings.Contains(f.Detail, "stayed on the bead") {
		t.Errorf("failed entry does not name what stayed: %+v", f)
	}
	if n.Assignee != "tester" || bd.count("update") != 0 || bd.count("dolt push") != 0 {
		t.Errorf("bead %+v, calls %v", n, bd.calls)
	}
}

// A bead whose run: label came off between gc's verdict and the clear,
// leaving the ref's actor as assignee (a hand assignment made meanwhile),
// keeps that assignee, and the entry's detail names it: gc reads the bead
// again under its lock, and gcUnclaim once more, and clears nothing.
func TestGCKeepsAHandAssignmentMadeMeanwhile(t *testing.T) {
	// The label comes off before the read under the bead's lock (show 2,
	// so gcUnclaim never runs), or before gcUnclaim's own read (show 3).
	for _, at := range []int{2, 3} {
		_, c, g, bd := gcWorld(t)
		n := bd.beads["x-orphan"]
		n.Status, n.Assignee, n.Labels = "open", "tester", []string{"run:C"}
		shows := 0
		prev := bd.fail
		bd.fail = func(args []string) error {
			if args[0] == "show" && args[1] == "x-orphan" {
				if shows++; shows == at {
					n.Labels = nil
				}
			}
			return prev(args)
		}
		bd.calls = nil
		out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
		if err != nil || gcIDs(out.Deleted) != "x-orphan" || liveSHA(t, c, "x-orphan") != "" || shows != at {
			t.Fatalf("at %d: %+v, %v (shows %d)", at, out, err, shows)
		}
		if d := out.Deleted[0]; d.RunLabel != "" || d.Assignee != "" || !strings.Contains(d.Detail, "keeps its assignee") || !strings.Contains(d.Detail, "bd update x-orphan --assignee ''") {
			t.Errorf("at %d: deleted %+v", at, d)
		}
		if n.Assignee != "tester" || bd.count("update") != 0 || bd.count("dolt push") != 0 {
			t.Errorf("at %d: bead %+v, calls %v", at, n, bd.calls)
		}
	}
}

// A bead deleted between the read under the lock and the clear needs
// nothing: the ref is deleted and the run is not an error.
func TestGCClearsNothingOnABeadDeletedMeanwhile(t *testing.T) {
	_, c, g, bd := gcWorld(t)
	n := bd.beads["x-orphan"]
	n.Status, n.Assignee, n.Labels = "open", "tester", []string{"run:C"}
	shows := 0
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "show" && args[1] == "x-orphan" {
			if shows++; shows == 3 {
				return errors.New("bd show x-orphan --json: exit status 1: no issues found matching the provided IDs")
			}
		}
		return prev(args)
	}
	bd.calls = nil
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
	if err != nil || gcIDs(out.Deleted) != "x-orphan" || liveSHA(t, c, "x-orphan") != "" || shows != 3 {
		t.Fatalf("%+v, %v (shows %d)", out, err, shows)
	}
	if d := out.Deleted[0]; d.RunLabel != "" || d.Assignee != "" || bd.count("update") != 0 || bd.count("dolt push") != 0 {
		t.Errorf("deleted %+v, calls %v", d, bd.calls)
	}
}

// The clear is pushed once after the deletes; a push that fails is the run's
// error, the ref deleted and the clear listed, for bops sync to publish.
func TestGCReportsAFailedPushOfAClear(t *testing.T) {
	_, c, g, bd := gcWorld(t)
	n := bd.beads["x-orphan"]
	n.Status, n.Assignee, n.Labels = "open", "tester", []string{"run:C"}
	prev := bd.fail
	bd.fail = func(args []string) error {
		if len(args) > 1 && args[0] == "dolt" && args[1] == "push" {
			return errors.New("dolt push: remote unreachable")
		}
		return prev(args)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
	if err == nil || !strings.Contains(err.Error(), "ledger push failed") || gcIDs(out.Deleted) != "x-orphan" || liveSHA(t, c, "x-orphan") != "" {
		t.Fatalf("%+v, %v", out, err)
	}
	if d := out.Deleted[0]; d.RunLabel != "run:C" || d.Assignee != "tester" || n.Assignee != "" {
		t.Errorf("deleted %+v, bead %+v", d, n)
	}
}
