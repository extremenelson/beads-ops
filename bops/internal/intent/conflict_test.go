package intent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// operatorResolution is the error bdx.Exec makes of bd 1.3.4's real stderr
// for a pull that stops for a person (testdata, captured from the
// ledger-contention harness's delete case).
func operatorResolution(t *testing.T) error {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "bd-1.3.4-pull-operator-resolution.stderr"))
	if err != nil {
		t.Fatal(err)
	}
	return errors.New("bd dolt pull: exit status 1: " + strings.TrimSpace(string(b)))
}

// stuckAfter makes every dolt pull after the first n stop for a person, and
// every dolt push fail non-fast-forward once the ledger is stuck, as bd 1.3.4
// does once another machine's delete meets this clone's change of the row.
func stuckAfter(t *testing.T, bd *fakeBD, n int) {
	stop := operatorResolution(t)
	bd.fail = func(args []string) error {
		switch strings.Join(args, " ") {
		case "dolt pull":
			if n > 0 {
				n--
				return nil
			}
			return stop
		case "dolt push":
			return errors.New("bd dolt push: exit status 1: Error: push to origin/main: Error 1105: ! [rejected] main -> main (non-fast-forward)")
		}
		return nil
	}
}

func conflictEvents(t *testing.T) []runstate.Event {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "bops", "*", "events.jsonl"))
	var out []runstate.Event
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var ev runstate.Event
			if json.Unmarshal([]byte(line), &ev) == nil && ev.Step == "ledger_pull" {
				out = append(out, ev)
			}
		}
	}
	return out
}

func diffFixture(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "bd-1.3.4-diff-head-origin.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A pull that stops for a person ends pushLedger's retries at once, with its
// own code, the beads and the runbook, and is recorded for status and doctor.
func TestPushLedgerStopsOnALedgerConflict(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	bd.calls = nil
	bd.diff = diffFixture(t)
	stuckAfter(t, bd, 1) // sync's own pull succeeds; pushLedger's retry pull stops
	a.env.Command = "sync"

	_, err := intent.Sync(bg, a.env, false)
	if lock.CodeOf(err) != lock.CodeLedgerConflict {
		t.Fatalf("err = %v (code %q)", err, lock.CodeOf(err))
	}
	for _, want := range []string{"ct-xmw", "MULTI-DEV-PLAN.md §6", "--strategy theirs", "without its labels and comments", "require operator resolution"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if p, q := bd.count("dolt pull"), bd.count("dolt push"); p != 2 || q != 1 {
		t.Errorf("pulls %d, pushes %d: want 2 and 1 (no retry after the conflict); calls %v", p, q, bd.calls)
	}
	if bd.count("diff HEAD origin/main --json") != 1 {
		t.Errorf("the beads must be read from bd diff against the branch bd named: %v", bd.calls)
	}
	rec, rerr := a.store.LedgerConflict()
	if rerr != nil || rec == nil || !rec.BeadsRead || !slices.Equal(rec.Beads, []string{"ct-xmw"}) || rec.Command != "sync" || rec.Ref != "origin/main" || rec.Run != "A" {
		t.Fatalf("record = %+v, %v", rec, rerr)
	}
	evs := conflictEvents(t)
	if len(evs) != 1 || evs[0].Outcome != "conflict" || evs[0].Code != lock.CodeLedgerConflict || !strings.Contains(evs[0].Detail, "ct-xmw") || evs[0].Command != "sync" {
		t.Errorf("events = %+v", evs)
	}

	// status reports it from the record, and pulls nothing.
	bd.calls = nil
	st, err := intent.Status(bg, a.env, intent.StatusOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if st.LedgerConflict == nil || !slices.Equal(st.LedgerConflict.Beads, []string{"ct-xmw"}) || !strings.Contains(st.LedgerConflict.Next, "MULTI-DEV-PLAN.md §6") {
		t.Fatalf("status ledger_conflict = %+v", st.LedgerConflict)
	}
	if !slices.ContainsFunc(st.Warnings, func(w string) bool { return strings.HasPrefix(w, "ledger stuck: ") && strings.Contains(w, "ct-xmw") }) {
		t.Errorf("warnings = %v", st.Warnings)
	}
	if bd.count("dolt") != 0 {
		t.Errorf("status must not pull or push: %v", bd.calls)
	}

	// Once a person has resolved it, the next command whose pull succeeds
	// clears it.
	bd.fail = nil
	a = rigAt(t, a.dir, "A", bd)
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	if rec, _ := a.store.LedgerConflict(); rec != nil {
		t.Errorf("record kept after a pull succeeded: %+v", rec)
	}
	if evs := conflictEvents(t); len(evs) != 2 || evs[1].Outcome != "resolved" {
		t.Errorf("events = %+v", evs)
	}
	st, _ = intent.Status(bg, a.env, intent.StatusOpts{})
	if st.LedgerConflict != nil {
		t.Errorf("status still reports %+v", st.LedgerConflict)
	}
}

// Once one pull in a command has stopped, later pulls and pushes in that
// command return the same error without calling bd.
func TestALedgerConflictIsNotRetriedWithinTheCommand(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	bd.calls = nil
	stuckAfter(t, bd, 0)

	_, err := intent.Sync(bg, a.env, false)
	if lock.CodeOf(err) != lock.CodeLedgerConflict {
		t.Fatalf("err = %v", err)
	}
	_, err = intent.Sync(bg, a.env, false) // the same Env: the same command
	if lock.CodeOf(err) != lock.CodeLedgerConflict {
		t.Fatalf("second err = %v", err)
	}
	if p, q := bd.count("dolt pull"), bd.count("dolt push"); p != 1 || q != 0 {
		t.Errorf("pulls %d, pushes %d: want 1 and 0; calls %v", p, q, bd.calls)
	}
	// bd diff failed (the fake has none), so the beads are not known, and
	// the report says so rather than naming none.
	rec, _ := a.store.LedgerConflict()
	if rec == nil || rec.BeadsRead || len(rec.Beads) != 0 {
		t.Fatalf("record = %+v", rec)
	}
	if !strings.Contains(err.Error(), "which beads differ from origin/main could not be read") {
		t.Errorf("err = %v", err)
	}
}

// A claim --force whose pull stops reports ledger_conflict, not unreachable.
func TestClaimForceReportsALedgerConflict(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	stuckAfter(t, bd, 0)
	out, err := intent.Claim(bg, a.env, "x-1", true)
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out.Outcome != intent.OutcomeError {
		t.Fatalf("out %+v, err %v", out, err)
	}
}

// A plain claim whose pull stops gives its new ref back and fails with
// ledger_conflict, as claim --force does: the ledger cannot be re-read, so
// nothing is written to it, not even to a bead deleted elsewhere.
func TestClaimOnAStuckLedgerGivesTheRefBack(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	stuckAfter(t, bd, 0)
	out, err := intent.Claim(bg, a.env, "x-1", false)
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || out.Outcome != intent.OutcomeError || out.RefPending {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if !strings.Contains(err.Error(), "MULTI-DEV-PLAN.md §6") {
		t.Errorf("err = %v", err)
	}
	if liveSHA(t, a, "x-1") != "" || bd.wrote("x-1") {
		t.Errorf("the ref must be given back with no ledger write: %v", bd.calls)
	}
	if _, held := a.env.Lock.Journal.Entry("x-1"); held {
		t.Error("the given-back claim is still journalled")
	}
	if rec, _ := a.store.LedgerConflict(); rec == nil {
		t.Error("the conflict was not recorded for status and doctor")
	}
	bd.fail = nil // resolved: the bead is free to claim again (a later command; the stop sticks for this one)
	mustClaim(t, client(t, remote, "B", bd), "x-1")
}

// noPush fails the test on any git push: a claim that must stop before
// its ref push makes none.
type noPush struct {
	lock.Git
	t *testing.T
}

func (n *noPush) Run(ctx context.Context, c lock.Cmd) (lock.Output, error) {
	if c.Args[0] == "push" {
		n.t.Errorf("git %v ran", c.Args)
	}
	return n.Git.Run(ctx, c)
}

// atRemoteCheck sets on at the first git remote get-url, a claim's remote
// check, which comes after its finish of a pending release.
type atRemoteCheck struct {
	lock.Git
	on bool
}

func (a *atRemoteCheck) Run(ctx context.Context, c lock.Cmd) (lock.Output, error) {
	if len(c.Args) >= 2 && c.Args[0] == "remote" && c.Args[1] == "get-url" {
		a.on = true
	}
	return a.Git.Run(ctx, c)
}

// recordStuck records a ledger conflict in r's clone, as an earlier command
// that met one would have.
func recordStuck(t *testing.T, r *rig) {
	t.Helper()
	rec := &runstate.LedgerConflict{At: time.Now().Add(-time.Hour), Command: "sync", Detail: "require operator resolution", Beads: []string{}, RemoteOnly: []string{}, Modified: []string{}}
	if err := r.store.SetLedgerConflict(rec); err != nil {
		t.Fatal(err)
	}
}

// A plain claim on a clone whose conflict record is current pulls first and,
// still stuck, fails with ledger_conflict before pushing any ref: no other
// machine sees a ref it would have to give back.
func TestClaimOnARecordedStuckLedgerPushesNoRef(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	recordStuck(t, a)
	stuckAfter(t, bd, 0)
	a.env.Lock.Git = &noPush{Git: a.git, t: t}
	out, err := intent.Claim(bg, a.env, "x-1", false)
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || out.Outcome != intent.OutcomeError || out.RefPending {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if liveSHA(t, a, "x-1") != "" || bd.wrote("x-1") || bd.count("dolt pull") != 1 {
		t.Errorf("a ref, a ledger write or a second pull: %v", bd.calls)
	}
	if _, held := a.env.Lock.Journal.Entry("x-1"); held {
		t.Error("the refused claim is journalled")
	}
	if rec, _ := a.store.LedgerConflict(); rec == nil {
		t.Error("the record went though the ledger is still stuck")
	}
}

// A record left after a person resolved the conflict with raw bd (not bops
// sync) does not block the claim: the pre-check's pull succeeds, clears the
// record and the claim goes on as usual.
func TestClaimClearsAStaleConflictRecordAndClaims(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	recordStuck(t, a)
	mustClaim(t, a, "x-1")
	if rec, _ := a.store.LedgerConflict(); rec != nil {
		t.Errorf("the stale record stayed: %+v", rec)
	}
	if n := bd.count("dolt pull"); n != 2 {
		t.Errorf("pulls = %d, want the pre-check's and the one after the ref", n)
	}
	if !slices.ContainsFunc(conflictEvents(t), func(ev runstate.Event) bool { return ev.Outcome == "resolved" }) {
		t.Error("no ledger_pull resolved event")
	}
}

// With no record, a plain claim makes no extra pull: the pre-check costs
// nothing on a clone that is not stuck.
func TestClaimWithNoConflictRecordPullsOnce(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	if n := bd.count("dolt pull"); n != 1 {
		t.Errorf("pulls = %d, want 1", n)
	}
}

// A pre-check pull that fails for another reason does not refuse the
// claim: the record may be stale, and the pull after the ref decides as it
// would with no record.
func TestClaimGoesOnWhenThePreCheckPullFailsOtherwise(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	recordStuck(t, a)
	first := true
	bd.fail = func(args []string) error {
		if strings.Join(args, " ") == "dolt pull" && first {
			first = false
			return errors.New("bd dolt pull: exit status 1: Error: fetch: connection refused")
		}
		return nil
	}
	mustClaim(t, a, "x-1")
	if rec, _ := a.store.LedgerConflict(); rec != nil {
		t.Errorf("the record stayed after the second pull succeeded: %+v", rec)
	}
	if f, _ := a.store.LedgerPullFailure(); f != nil {
		t.Errorf("the pre-check's failure was recorded: %+v", f)
	}
}

// stuckClaimWhoseDeleteFails makes a plain claim on a stuck ledger whose
// give-back delete fails, and checks it leaves the ref, says so, and writes
// nothing to the ledger.
func stuckClaimWhoseDeleteFails(t *testing.T) (*fakeBD, *rig) {
	t.Helper()
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	stuckAfter(t, bd, 0)
	a.env.Lock.Git = &deleteFails{Git: a.git}
	out, err := intent.Claim(bg, a.env, "x-1", false)
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || !out.RefPending {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "or bops sync, deletes it") }) {
		t.Errorf("warnings = %v", out.Warnings)
	}
	if liveSHA(t, a, "x-1") == "" || bd.wrote("x-1") {
		t.Fatalf("the ref should stay with no ledger write: %v", bd.calls)
	}
	return bd, a
}

// bops sync deletes the ref left behind once the ledger pulls again.
func TestAStuckClaimsLeftRefGoesAtSyncOnceResolved(t *testing.T) {
	bd, a := stuckClaimWhoseDeleteFails(t)
	bd.fail = nil
	b := rigAt(t, a.dir, "A", bd) // a later command in the same clone
	syncOut, err := intent.Sync(bg, b.env, false)
	if err != nil || len(syncOut.LostClaims) != 0 {
		t.Fatalf("%+v, %v", syncOut, err)
	}
	if liveSHA(t, b, "x-1") != "" {
		t.Error("sync did not finish the delete")
	}
	if _, held := b.env.Lock.Journal.Entry("x-1"); held {
		t.Error("the hold is still journalled")
	}
}

// bops sync deletes the left ref while the ledger is still stuck: a ref
// delete needs only git. It still reports the conflict, and writes nothing
// to the ledger.
func TestAStuckClaimsLeftRefGoesAtSyncWhileStuck(t *testing.T) {
	bd, a := stuckClaimWhoseDeleteFails(t)
	b := rigAt(t, a.dir, "A", bd) // a later command in the same clone, still stuck
	syncOut, err := intent.Sync(bg, b.env, false)
	if lock.CodeOf(err) != lock.CodeLedgerConflict || syncOut == nil || syncOut.Pulled || syncOut.Pushed {
		t.Fatalf("%+v, %v", syncOut, err)
	}
	if liveSHA(t, b, "x-1") != "" {
		t.Error("sync did not finish the delete")
	}
	if _, held := b.env.Lock.Journal.Entry("x-1"); held {
		t.Error("the hold is still journalled")
	}
	if len(syncOut.LostClaims) != 0 || bd.wrote("x-1") {
		t.Errorf("out %+v; ledger calls %v", syncOut, bd.calls)
	}
}

// A delete that fails again on a stuck ledger keeps the hold for the next
// sync and says so beside the conflict.
func TestAStuckClaimsLeftRefStaysWhenSyncsDeleteFailsToo(t *testing.T) {
	bd, a := stuckClaimWhoseDeleteFails(t)
	b := rigAt(t, a.dir, "A", bd)
	b.env.Lock.Git = &deleteFails{Git: b.git}
	syncOut, err := intent.Sync(bg, b.env, false)
	if lock.CodeOf(err) != lock.CodeLedgerConflict || syncOut == nil {
		t.Fatalf("%+v, %v", syncOut, err)
	}
	if !slices.ContainsFunc(syncOut.Warnings, func(w string) bool { return strings.Contains(w, "x-1: ref still not removed") }) {
		t.Errorf("warnings = %v", syncOut.Warnings)
	}
	if liveSHA(t, b, "x-1") == "" {
		t.Fatal("the ref went though its delete failed")
	}
	if e, held := b.env.Lock.Journal.Entry("x-1"); !held || !e.DeletePending {
		t.Errorf("the hold should stay delete-pending: %+v, %t", e, held)
	}
	bd.fail = nil // resolved: the next sync finishes it
	c := rigAt(t, a.dir, "A", bd)
	if _, err := intent.Sync(bg, c.env, false); err != nil {
		t.Fatal(err)
	}
	if liveSHA(t, c, "x-1") != "" {
		t.Error("the next sync did not finish the delete")
	}
}

// A pending delete whose hold has a write in flight, or still owes its
// ledger display, is left on a stuck ledger: settling the first could make
// the hold live again, and the delete would drop the second's display.
func TestASyncOnAStuckLedgerLeavesADeleteItCannotSettleWithoutTheLedger(t *testing.T) {
	for name, mark := range map[string]func(*runstate.Store) error{
		"write in flight": func(s *runstate.Store) error { return s.Intend("x-1", "0000000000000000000000000000000000000001") },
		"display owed":    func(s *runstate.Store) error { return s.SetLedgerPending("x-1", true) },
	} {
		t.Run(name, func(t *testing.T) {
			bd, a := stuckClaimWhoseDeleteFails(t)
			sha := liveSHA(t, a, "x-1")
			if err := mark(a.store); err != nil {
				t.Fatal(err)
			}
			before, _ := a.env.Lock.Journal.Entry("x-1")
			b := rigAt(t, a.dir, "A", bd)
			bd.calls = nil
			if _, err := intent.Sync(bg, b.env, false); lock.CodeOf(err) != lock.CodeLedgerConflict {
				t.Fatalf("err = %v", err)
			}
			if liveSHA(t, b, "x-1") != sha {
				t.Error("the ref was settled without the ledger")
			}
			if e, held := b.env.Lock.Journal.Entry("x-1"); !held || e != before {
				t.Errorf("the hold changed: %+v -> %+v, %t", before, e, held)
			}
			if bd.wrote("x-1") {
				t.Errorf("ledger written: %v", bd.calls)
			}
		})
	}
}

// A release waiting on its ledger push keeps its ref on a stuck ledger: the
// ref goes only once the release is on the remote ledger.
func TestASyncOnAStuckLedgerKeepsAPendingReleasesRef(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	sha := liveSHA(t, a, "x-1")
	stuckAfter(t, bd, 0)
	if err := a.store.SetReleaseOwed("x-1", "", ""); err != nil { // a done release whose ledger push failed
		t.Fatal(err)
	}
	before, _ := a.env.Lock.Journal.Entry("x-1")
	if !before.ReleasePending || before.DeletePending {
		t.Fatalf("setup: %+v", before)
	}
	b := rigAt(t, a.dir, "A", bd)
	if _, err := intent.Sync(bg, b.env, false); lock.CodeOf(err) != lock.CodeLedgerConflict {
		t.Fatalf("err = %v", err)
	}
	if liveSHA(t, b, "x-1") != sha {
		t.Error("the pending release's ref went before its ledger push")
	}
	if e, held := b.env.Lock.Journal.Entry("x-1"); !held || e != before {
		t.Errorf("the hold changed: %+v -> %+v, %t", before, e, held)
	}
}

// session-start settles its own run's pending delete on a stuck ledger and
// shows a delete that fails again, beside the conflict.
func TestSessionStartOnAStuckLedgerSettlesAPendingDelete(t *testing.T) {
	bd, a := stuckClaimWhoseDeleteFails(t)
	b := rigAt(t, a.dir, "A", bd)
	b.env.Run = a.env.Run // the same run: session-start settles only its own holds
	b.env.Lock.Git = &deleteFails{Git: b.git}
	out, err := intent.SessionStart(bg, b.env)
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil {
		t.Fatalf("%+v, %v", out, err)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "x-1: ref still not removed") }) {
		t.Errorf("warnings = %v", out.Warnings)
	}
	b.env.Lock.Git = b.git
	if _, err := intent.SessionStart(bg, b.env); lock.CodeOf(err) != lock.CodeLedgerConflict {
		t.Fatalf("err = %v", err)
	}
	if liveSHA(t, b, "x-1") != "" {
		t.Error("session-start did not finish the delete")
	}
}

// A pull that stops on the conflict inside session-start's reserve leaves
// the delete for later, keeping the reserve for the rest of the document.
func TestSessionStartKeepsItsReserveOverAPendingDelete(t *testing.T) {
	bd, a := stuckClaimWhoseDeleteFails(t)
	b := rigAt(t, a.dir, "A", bd)
	b.env.Run = a.env.Run
	b.env.PullReserve = 2 * time.Second
	stuck := bd.fail
	bd.fail = func(args []string) error {
		if strings.Join(args, " ") == "dolt pull" {
			time.Sleep(1200 * time.Millisecond) // the conflict comes back with under the reserve left
		}
		return stuck(args)
	}
	ctx, cancel := context.WithTimeout(bg, 3*time.Second)
	defer cancel()
	out, err := intent.SessionStart(ctx, b.env)
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || !slices.Equal(out.Deferred, []string{"x-1"}) {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, b, "x-1") == "" {
		t.Error("the delete ran inside the reserve")
	}
}

// A live claim is not touched by a sync whose pull stops: only a delete
// left pending is settled without the ledger.
func TestASyncOnAStuckLedgerLeavesALiveClaim(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	sha := liveSHA(t, a, "x-1")
	stuckAfter(t, bd, 0)
	bd.calls = nil
	syncOut, err := intent.Sync(bg, a.env, false)
	if lock.CodeOf(err) != lock.CodeLedgerConflict || len(syncOut.LostClaims) != 0 {
		t.Fatalf("%+v, %v", syncOut, err)
	}
	if liveSHA(t, a, "x-1") != sha {
		t.Error("the live claim's ref changed")
	}
	if e, held := a.env.Lock.Journal.Entry("x-1"); !held || e.Given() {
		t.Errorf("the live hold changed: %+v, %t", e, held)
	}
	if bd.wrote("x-1") || bd.count("heartbeat") != 0 {
		t.Errorf("a stuck sync wrote to the ledger: %v", bd.calls)
	}
}

// A later claim of the bead from the same clone finishes the delete first,
// with no pull, so the ref goes while the ledger is still stuck.
func TestAStuckClaimsLeftRefGoesAtTheNextClaimOfTheBead(t *testing.T) {
	bd, a := stuckClaimWhoseDeleteFails(t)
	b := rigAt(t, a.dir, "A", bd)
	if _, err := intent.Claim(bg, b.env, "x-1", false); lock.CodeOf(err) != lock.CodeLedgerConflict {
		t.Fatalf("err = %v", err)
	}
	if liveSHA(t, b, "x-1") != "" {
		t.Error("the left ref is still there")
	}
}

// A release of the bead from the same clone finishes the delete too, with
// the ledger still stuck.
func TestAStuckClaimsLeftRefGoesAtARelease(t *testing.T) {
	bd, a := stuckClaimWhoseDeleteFails(t)
	b := rigAt(t, a.dir, "A", bd)
	_, _ = intent.Release(bg, b.env, "x-1", "abandoned")
	if liveSHA(t, b, "x-1") != "" {
		t.Error("the left ref is still there")
	}
}

// The give-back delete has its own clock: a command whose context is gone
// by the time the pull stops still gives the ref back.
func TestClaimOnAStuckLedgerGivesTheRefBackPastTheCommandClock(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	stuckAfter(t, bd, 0)
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	stuck := bd.fail
	bd.fail = func(args []string) error {
		if strings.Join(args, " ") == "dolt pull" {
			cancel()
		}
		return stuck(args)
	}
	out, err := intent.Claim(ctx, a.env, "x-1", false)
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || out.RefPending {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if liveSHA(t, a, "x-1") != "" {
		t.Error("the give-back delete did not outlive the command's clock")
	}
}

// claim --next stops at the first candidate: every claim would meet the
// same stuck ledger.
func TestClaimNextOnAStuckLedgerStops(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	stuckAfter(t, bd, 0)
	out, err := intent.ClaimNext(bg, a.env)
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || out.ID != "x-1" || len(out.Skipped) != 0 {
		t.Fatalf("the walk did not stop at the first candidate: out %+v, err %v", out, err)
	}
	if bd.count("show x-2") != 0 {
		t.Errorf("x-2 was tried: %v", bd.calls)
	}
	if liveSHA(t, a, "x-1") != "" || liveSHA(t, a, "x-2") != "" || bd.wrote("x-1") || bd.wrote("x-2") {
		t.Errorf("a ref or ledger write was left: %v", bd.calls)
	}
}

// Any other pull failure keeps its old handling: no record, and retried.
func TestAnOrdinaryPullFailureIsNotAConflict(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	bd.fail = func(args []string) error {
		if strings.Join(args, " ") == "dolt pull" {
			return errors.New("bd dolt pull: exit status 1: Error: fetch: connection refused")
		}
		return nil
	}
	_, err := intent.Sync(bg, a.env, false)
	if err == nil || lock.CodeOf(err) == lock.CodeLedgerConflict {
		t.Fatalf("err = %v", err)
	}
	if rec, _ := a.store.LedgerConflict(); rec != nil {
		t.Errorf("record = %+v", rec)
	}
}

// A bead deleted here and changed there is named too: it is on the remote
// and not here. A modified bead beside it goes to Modified, not RemoteOnly.
func TestALedgerConflictNamesBeadsOnlyTheRemoteHas(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	a := client(t, remote, "A", bd)
	bd.diff = []byte(`[{"IssueID":"x-7","DiffType":"added"},{"IssueID":"x-8","DiffType":"modified"}]`)
	stuckAfter(t, bd, 0)
	_, err := intent.Sync(bg, a.env, false)
	if lock.CodeOf(err) != lock.CodeLedgerConflict || !strings.Contains(err.Error(), "origin/main has that this clone does not (deleted here, or created there): x-7") {
		t.Fatalf("err = %v", err)
	}
	rec, _ := a.store.LedgerConflict()
	if rec == nil || len(rec.Beads) != 0 || !slices.Equal(rec.RemoteOnly, []string{"x-7"}) || !slices.Equal(rec.Modified, []string{"x-8"}) {
		t.Fatalf("record = %+v", rec)
	}
}

// A bead changed on both sides stops the pull too (bd 1.3.4), and bd diff
// lists it as modified, with no bead only one side has. The record keeps it
// apart from the added and removed lists, and the error and status name it
// as a bead that differs, not as the conflict.
func TestALedgerConflictNamesBeadsBothSidesHaveThatDiffer(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	a := client(t, remote, "A", bd)
	b, err := os.ReadFile(filepath.Join("testdata", "bd-1.3.4-diff-head-origin-modified.json"))
	if err != nil {
		t.Fatal(err)
	}
	bd.diff = b
	stuckAfter(t, bd, 0)
	_, err = intent.Sync(bg, a.env, false)
	const want = "origin/main; beads both have whose rows differ (changed here and not yet pushed, changed there, or both; only a bead changed on both sides can conflict): ct-dz1"
	if lock.CodeOf(err) != lock.CodeLedgerConflict || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "no bead") {
		t.Errorf("a modified bead must not read as no bead: %v", err)
	}
	rec, _ := a.store.LedgerConflict()
	if rec == nil || !rec.BeadsRead || len(rec.Beads) != 0 || len(rec.RemoteOnly) != 0 || !slices.Equal(rec.Modified, []string{"ct-dz1"}) {
		t.Fatalf("record = %+v", rec)
	}
	st, err := intent.Status(bg, a.env, intent.StatusOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if st.LedgerConflict == nil || !slices.Equal(st.LedgerConflict.Modified, []string{"ct-dz1"}) {
		t.Fatalf("status ledger_conflict = %+v", st.LedgerConflict)
	}
	if !slices.ContainsFunc(st.Warnings, func(w string) bool { return strings.HasPrefix(w, "ledger stuck: ") && strings.Contains(w, want) }) {
		t.Errorf("warnings = %v", st.Warnings)
	}
}

// A diff that lists nothing says so, and the lists are named apart.
func TestDescribeLedgerConflictWithNoBeads(t *testing.T) {
	c := &runstate.LedgerConflict{Ref: "origin/main", BeadsRead: true, Detail: "x", Modified: []string{}}
	if got := intent.DescribeLedgerConflict(c); !strings.HasSuffix(got, "; bd lists no bead that differs between this clone and origin/main") {
		t.Errorf("got %q", got)
	}
	c.Beads = []string{"x-1"}
	c.Modified = []string{"x-2"}
	got := intent.DescribeLedgerConflict(c)
	for _, want := range []string{"bd does not name the conflicting bead", "deleted there, or created here and not yet pushed): x-1", "only a bead changed on both sides can conflict): x-2"} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q: %q", want, got)
		}
	}
}

// The ids are ledger text: one that is not a bead id is quoted, a kind of
// row bd 1.3.4 does not have still counts as a bead that differs, a repeated
// row is named once, and a long list is cut short in the text but kept whole
// in the record.
func TestALedgerConflictCleansAndCapsTheDiffBeads(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	a := client(t, remote, "A", bd)
	rows := []string{`{"IssueID":"bad\u001b[31m","DiffType":"modified"}`, `{"IssueID":"x-9","DiffType":"renamed"}`, `{"IssueID":"x-9","DiffType":"modified"}`}
	for i := 0; i < 25; i++ {
		rows = append(rows, fmt.Sprintf(`{"IssueID":"m-%02d","DiffType":"modified"}`, i))
	}
	bd.diff = []byte("[" + strings.Join(rows, ",") + "]")
	stuckAfter(t, bd, 0)
	_, err := intent.Sync(bg, a.env, false)
	if lock.CodeOf(err) != lock.CodeLedgerConflict {
		t.Fatalf("err = %v", err)
	}
	if strings.ContainsRune(err.Error(), 0x1b) || !strings.Contains(err.Error(), `invalid-id:bad\x1b\x5b31m, m-00`) {
		t.Errorf("an invalid id must reach the error in a form nothing pastes as an id: %q", err)
	}
	if !strings.Contains(err.Error(), "m-18 and 7 more") || strings.Contains(err.Error(), "m-19") {
		t.Errorf("list not cut at 20: %v", err)
	}
	rec, _ := a.store.LedgerConflict()
	if rec == nil || len(rec.Modified) != 27 || rec.Modified[0] != "bad\x1b[31m" || rec.Modified[26] != "x-9" {
		t.Fatalf("record = %+v", rec)
	}
}

// A record an older bops wrote has no modified list: status reports [] and
// not null, and the text does not claim no bead differs.
func TestAnOlderLedgerConflictRecordReadsModifiedAsEmpty(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	a := client(t, remote, "A", bd)
	stuckAfter(t, bd, 0)
	bd.diff = []byte(`[{"IssueID":"x-1","DiffType":"removed"}]`)
	if _, err := intent.Sync(bg, a.env, false); lock.CodeOf(err) != lock.CodeLedgerConflict {
		t.Fatalf("err = %v", err)
	}
	files, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "bops", "*", "ledger-conflict.json"))
	if len(files) != 1 {
		t.Fatalf("records = %v", files)
	}
	var m map[string]any
	b, _ := os.ReadFile(files[0])
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "modified")
	b, _ = json.Marshal(m)
	if err := os.WriteFile(files[0], b, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := intent.Status(bg, a.env, intent.StatusOpts{})
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(st.LedgerConflict)
	if !strings.Contains(string(out), `"modified":[]`) || !strings.Contains(string(out), `"beads":["x-1"]`) {
		t.Errorf("ledger_conflict = %s", out)
	}
	// An older record of a both-sides conflict lists nothing; the text must
	// not say bd lists no bead that differs.
	rec, _ := a.store.LedgerConflict()
	rec.Beads = []string{}
	if got := intent.DescribeLedgerConflict(rec); !strings.HasSuffix(got, "bd lists no bead that only one of this clone and origin/main has (beads both have that differ were not recorded)") {
		t.Errorf("got %q", got)
	}
}

// A pull that succeeds clears only a record older than its own start: a
// newer one is another process's conflict met after this pull began.
func TestASucceedingPullKeepsANewerRecord(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	a := client(t, remote, "A", bd)
	newer := &runstate.LedgerConflict{At: time.Now().Add(time.Hour), Detail: "d", Beads: []string{}}
	if err := a.store.SetLedgerConflict(newer); err != nil {
		t.Fatal(err)
	}
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	if rec, _ := a.store.LedgerConflict(); rec == nil {
		t.Fatal("a record newer than the pull was cleared")
	}
}

// An unreadable record is a warning in status, and a pull that succeeds
// removes it.
func TestAnUnreadableRecordWarnsAndIsClearedByAPull(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	a := client(t, remote, "A", bd)
	files, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "bops", "*", "state.json"))
	if len(files) != 1 {
		t.Fatalf("state files %v", files)
	}
	path := filepath.Join(filepath.Dir(files[0]), "ledger-conflict.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := intent.Status(bg, a.env, intent.StatusOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if st.LedgerConflict != nil || !slices.ContainsFunc(st.Warnings, func(w string) bool { return strings.HasPrefix(w, "ledger conflict record not read: ") }) {
		t.Fatalf("status = %+v", st)
	}
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("unreadable record kept after a pull succeeded: %v", err)
	}
}

// A record that cannot be written still leaves the command its code and
// runbook, and says the record is missing.
func TestAConflictThatCannotBeRecordedSaysSo(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	a := client(t, remote, "A", bd)
	a.env.Store = unwritableConflict{a.store}
	stuckAfter(t, bd, 0)
	_, err := intent.Sync(bg, a.env, false)
	if lock.CodeOf(err) != lock.CodeLedgerConflict || !strings.Contains(err.Error(), "not recorded for status and doctor: disk full") || !strings.Contains(err.Error(), "MULTI-DEV-PLAN.md §6") {
		t.Fatalf("err = %v", err)
	}
	if evs := conflictEvents(t); len(evs) != 1 || !strings.Contains(evs[0].Detail, "not recorded") {
		t.Errorf("events = %+v", evs)
	}
}

type unwritableConflict struct{ *runstate.Store }

func (unwritableConflict) SetLedgerConflict(*runstate.LedgerConflict) error {
	return errors.New("disk full")
}

// A release whose push meets a stuck ledger warns with the conflict's code
// and runbook, not a bare push failure.
func TestReleaseOnAStuckLedgerSaysAPersonMustResolveIt(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	stuckAfter(t, bd, 0)
	out, err := intent.Release(bg, a.env, "x-1", "scope")
	if err != nil || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool {
		return strings.Contains(w, lock.CodeLedgerConflict) && strings.Contains(w, "MULTI-DEV-PLAN.md §6")
	}) {
		t.Errorf("warnings = %v", out.Warnings)
	}
}

// resumeOnAStuckLedger lands x-1 as run A, then has B resume it with the
// ledger stuck from B's pull on. It returns the landing ref's value.
func resumeOnAStuckLedger(t *testing.T) (a, b *rig, bd *fakeBD, landing string) {
	t.Helper()
	remote := bareRemote(t)
	bd = newBD()
	bd.add("x-1")
	a = client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	landAndFinish(t, a, "x-1")
	landing = liveSHA(t, a, "x-1")
	b = client(t, remote, "B", bd)
	stuckAfter(t, bd, 0)
	bd.calls = nil
	return a, b, bd, landing
}

// claim --resume whose pull stops on ledger_conflict puts the landing ref
// back as it was and fails with that code, writing nothing to the ledger.
func TestClaimResumeOnAStuckLedgerPutsTheLandingRefBack(t *testing.T) {
	_, b, bd, landing := resumeOnAStuckLedger(t)
	out, err := intent.ClaimResume(bg, b.env, "x-1")
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || out.Outcome != intent.OutcomeError || out.LedgerPending || out.RefPending || out.Held || out.Next != "" {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if liveSHA(t, b, "x-1") != landing {
		t.Fatal("the landing ref was not put back")
	}
	if ref, err := b.env.Lock.Read(bg, "x-1"); err != nil || ref.State != lock.StateLanding || ref.Run != "A" {
		t.Errorf("ref = %+v, %v", ref, err)
	}
	if bd.wrote("x-1") {
		t.Errorf("the ledger was written: %v", bd.calls)
	}
	if _, held := b.env.Lock.Journal.Entry("x-1"); held {
		t.Error("the resume is still journalled")
	}
	if slices.ContainsFunc(out.Warnings, isHeldPutBack) {
		t.Errorf("a landing put-back warns of a dropped hold: %v", out.Warnings)
	}
	bd.fail = nil // resolved: a later resume takes it
	c := rigAt(t, b.dir, "B", bd)
	if out, err := intent.ClaimResume(bg, c.env, "x-1"); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("resume once resolved: %+v, %v", out, err)
	}
}

// A held bead resumed from another machine goes back to the run that held
// it, whose journal still matches the ref.
func TestClaimResumeOnAStuckLedgerPutsAHeldRefBack(t *testing.T) {
	a, b, _ := reapWorld(t, "x-1")
	b.env.Lock.Machine = "far"
	mustForce(t, b, "x-1")
	held := liveSHA(t, b, "x-1")
	stuckAfter(t, a.bd, 0)
	a.bd.calls = nil
	out, err := intent.ClaimResume(bg, a.env, "x-1")
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || out.Outcome != intent.OutcomeError {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if liveSHA(t, a, "x-1") != held || a.bd.wrote("x-1") {
		t.Fatalf("the ref was not put back, or the ledger was written: %v", a.bd.calls)
	}
	if e, ok := b.env.Lock.Journal.Entry("x-1"); !ok || e.SHA != held {
		t.Errorf("B's hold = %+v, %t", e, ok)
	}
	if _, ok := a.env.Lock.Journal.Entry("x-1"); ok {
		t.Error("A still journals the resume")
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool { return isHeldPutBack(w) && strings.Contains(w, `machine far's hold`) }) {
		t.Errorf("no warning that far's hold may be gone: %v", out.Warnings)
	}
}

// A held ref whose put-back fails stays this run's, so it gets no such warning.
func TestClaimResumeWhoseHeldPutBackFailsDoesNotWarnOfADroppedHold(t *testing.T) {
	a, b, _ := reapWorld(t, "x-1")
	b.env.Lock.Machine = "far"
	mustForce(t, b, "x-1")
	held := liveSHA(t, b, "x-1")
	stuckAfter(t, a.bd, 0)
	a.env.Lock.Git = &pushOf{Git: a.git, sha: held}
	out, err := intent.ClaimResume(bg, a.env, "x-1")
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || !out.LedgerPending {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if slices.ContainsFunc(out.Warnings, isHeldPutBack) {
		t.Errorf("a put-back that failed warns of a dropped hold: %v", out.Warnings)
	}
}

// isHeldPutBack matches the warning a held put-back gives.
func isHeldPutBack(w string) bool {
	return strings.Contains(w, "its journal may have dropped it") && strings.Contains(w, "run bops claim --resume again from this machine")
}

// The window the warning names: the holder settles while the resume's ref
// stands, so it drops its hold, and the ref put back belongs to no journal.
// Resuming again once the conflict is resolved takes the bead back.
func TestClaimResumeOnAStuckLedgerWarnsWhenTheHolderSettlesMeanwhile(t *testing.T) {
	a, b, _ := reapWorld(t, "x-1")
	b.env.Lock.Machine = "far"
	mustForce(t, b, "x-1")
	held := liveSHA(t, b, "x-1")
	stuckAfter(t, a.bd, 0)
	stuck := a.bd.fail
	a.bd.fail = func(args []string) error {
		if strings.Join(args, " ") == "dolt pull" {
			if _, err := intent.Sync(bg, b.env, true); err != nil { // far settles mid-pull
				t.Errorf("far's sync: %v", err)
			}
		}
		return stuck(args)
	}
	out, err := intent.ClaimResume(bg, a.env, "x-1")
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || out.Outcome != intent.OutcomeError {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if liveSHA(t, a, "x-1") != held {
		t.Fatal("the held ref was not put back")
	}
	if _, ok := b.env.Lock.Journal.Entry("x-1"); ok {
		t.Fatal("far still journals its hold; the window was not driven")
	}
	if _, ok := a.env.Lock.Journal.Entry("x-1"); ok {
		t.Error("A journals the resume it gave back")
	}
	if !slices.ContainsFunc(out.Warnings, isHeldPutBack) {
		t.Errorf("no warning that far's hold may be gone: %v", out.Warnings)
	}
	a.bd.fail = nil // resolved: resuming again recovers the orphaned ref
	c := rigAt(t, a.dir, "A", a.bd)
	c.env.Lock.Machine = a.env.Lock.Machine
	out, err = intent.ClaimResume(bg, c.env, "x-1")
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("resume once resolved: %+v, %v", out, err)
	}
	if e, ok := c.env.Lock.Journal.Entry("x-1"); !ok || e.SHA != liveSHA(t, c, "x-1") {
		t.Errorf("the second resume's hold = %+v, %t", e, ok)
	}
}

// claim --resume on a clone whose conflict record is current pulls first
// and, still stuck, fails with ledger_conflict before replacing the ref: the
// landing ref is never displaced, so there is nothing to put back.
func TestClaimResumeOnARecordedStuckLedgerReplacesNoRef(t *testing.T) {
	_, b, bd, landing := resumeOnAStuckLedger(t)
	recordStuck(t, b)
	b.env.Lock.Git = &noPush{Git: b.git, t: t}
	out, err := intent.ClaimResume(bg, b.env, "x-1")
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || out.Outcome != intent.OutcomeError || out.LedgerPending || out.RefPending || out.Held || out.Next != "" {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if liveSHA(t, b, "x-1") != landing || bd.wrote("x-1") || bd.count("dolt pull") != 1 {
		t.Errorf("the ref moved, the ledger was written or a second pull ran: %v", bd.calls)
	}
	if _, held := b.env.Lock.Journal.Entry("x-1"); held {
		t.Error("the refused resume is journalled")
	}
	if slices.ContainsFunc(out.Warnings, isHeldPutBack) {
		t.Errorf("a resume that replaced nothing warns of a put-back: %v", out.Warnings)
	}
	if rec, _ := b.store.LedgerConflict(); rec == nil {
		t.Error("the record went though the ledger is still stuck")
	}
	// Logged as every pull_check event is, under claim.
	if evs := eventsAt(t, "pull_check"); len(evs) != 1 || evs[0].Command != "claim" || evs[0].Code != lock.CodeLedgerConflict {
		t.Errorf("pull_check events = %+v", evs)
	}
}

// The same for another machine's hold: it stays that machine's, untouched,
// so its journal cannot drop it in a window the resume opened.
func TestClaimResumeOnARecordedStuckLedgerLeavesAHeldRef(t *testing.T) {
	a, b, _ := reapWorld(t, "x-1")
	b.env.Lock.Machine = "far"
	mustForce(t, b, "x-1")
	held := liveSHA(t, b, "x-1")
	recordStuck(t, a)
	stuckAfter(t, a.bd, 0)
	a.bd.calls = nil
	a.env.Lock.Git = &noPush{Git: a.git, t: t}
	out, err := intent.ClaimResume(bg, a.env, "x-1")
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || out.Outcome != intent.OutcomeError {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if liveSHA(t, a, "x-1") != held || a.bd.wrote("x-1") {
		t.Fatalf("the held ref moved, or the ledger was written: %v", a.bd.calls)
	}
	if e, ok := b.env.Lock.Journal.Entry("x-1"); !ok || e.SHA != held {
		t.Errorf("far's hold = %+v, %t", e, ok)
	}
	if slices.ContainsFunc(out.Warnings, isHeldPutBack) {
		t.Errorf("a resume that replaced nothing warns of a dropped hold: %v", out.Warnings)
	}
}

// A record left after a person resolved the conflict with raw bd does not
// block a resume: the pre-check's pull clears it and the resume goes on.
func TestClaimResumeClearsAStaleConflictRecordAndResumes(t *testing.T) {
	_, b, bd, _ := resumeOnAStuckLedger(t)
	bd.fail = nil // resolved with raw bd; the record stayed
	recordStuck(t, b)
	out, err := intent.ClaimResume(bg, b.env, "x-1")
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if rec, _ := b.store.LedgerConflict(); rec != nil {
		t.Errorf("the stale record stayed: %+v", rec)
	}
	if n := bd.count("dolt pull"); n != 2 {
		t.Errorf("pulls = %d, want the pre-check's and the one after the ref", n)
	}
	if e, ok := b.env.Lock.Journal.Entry("x-1"); !ok || e.SHA != liveSHA(t, b, "x-1") {
		t.Errorf("the resume's hold = %+v, %t", e, ok)
	}
}

// A stale record does not block a resume of another machine's hold either:
// the pre-check clears it and the hold moves to this machine.
func TestClaimResumeOfAHeldRefClearsAStaleConflictRecord(t *testing.T) {
	a, b, _ := reapWorld(t, "x-1")
	b.env.Lock.Machine = "far"
	mustForce(t, b, "x-1")
	recordStuck(t, a)
	a.bd.calls = nil
	out, err := intent.ClaimResume(bg, a.env, "x-1")
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if rec, _ := a.store.LedgerConflict(); rec != nil {
		t.Errorf("the stale record stayed: %+v", rec)
	}
	if n := a.bd.count("dolt pull"); n != 2 {
		t.Errorf("pulls = %d, want the pre-check's and the one after the ref", n)
	}
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref.Machine != a.env.Lock.Machine || ref.Run != a.env.Run.ID {
		t.Errorf("ref = %+v, %v; want this machine's hold", ref, err)
	}
}

// Over a pending release, a stale record is cleared and the resume goes on
// to supersede the release, as it would with no record.
func TestClaimResumeOverAPendingReleaseClearsAStaleConflictRecord(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	donePushFails(t, a, bd)
	r := rigAt(t, a.dir, "A", bd)
	recordStuck(t, r)
	// Pulls fail as an unreachable remote does until the resume's own remote
	// check, so the release's retry leaves the record; the pre-check's pull
	// then succeeds.
	armed, pulls := &atRemoteCheck{Git: r.git}, 0
	bd.fail = func(args []string) error {
		switch strings.Join(args, " ") {
		case "dolt push":
			return errors.New("remote down")
		case "dolt pull":
			if !armed.on {
				return errors.New("bd dolt pull: exit status 1: Error: fetch: connection refused")
			}
			pulls++
		}
		return nil
	}
	r.env.Lock.Git = armed
	out, err := intent.ClaimResume(bg, r.env, "x-1")
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if pulls != 2 {
		t.Errorf("pulls after the release = %d, want the pre-check's and the one after the ref", pulls)
	}
	if rec, _ := r.store.LedgerConflict(); rec != nil {
		t.Errorf("the stale record stayed: %+v", rec)
	}
	if e, ok := r.store.Entry("x-1"); !ok || e.Given() || e.ReleasePending {
		t.Errorf("journal = %+v, %v; want the resume's own claim", e, ok)
	}
	if ref, err := r.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateHeld {
		t.Errorf("ref = %+v, %v; want a held claim", ref, err)
	}
}

// With no record, a resume makes no extra pull.
func TestClaimResumeWithNoConflictRecordPullsOnce(t *testing.T) {
	_, b, bd, _ := resumeOnAStuckLedger(t)
	bd.fail = nil
	if out, err := intent.ClaimResume(bg, b.env, "x-1"); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if n := bd.count("dolt pull"); n != 1 {
		t.Errorf("pulls = %d, want 1", n)
	}
}

// A resume the pre-check stops leaves a pending release as it was: the
// check runs before the release is superseded, so the given hold stays for
// sync to finish.
func TestClaimResumeStoppedByThePreCheckKeepsAPendingRelease(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	donePushFails(t, a, bd)
	r := rigAt(t, a.dir, "A", bd)
	recordStuck(t, r)
	// The release's retry fails as an unreachable remote does, so the resume
	// would supersede the release and the record stays; from the resume's
	// own remote check on, a pull (the pre-check's) is still stuck.
	stop, pulls := operatorResolution(t), 0
	armed := &atRemoteCheck{Git: &noPush{Git: r.git, t: t}}
	bd.fail = func(args []string) error {
		switch strings.Join(args, " ") {
		case "dolt push":
			return errors.New("remote down")
		case "dolt pull":
			if !armed.on {
				return errors.New("bd dolt pull: exit status 1: Error: fetch: connection refused")
			}
			pulls++
			return stop
		}
		return nil
	}
	r.env.Lock.Git = armed
	out, err := intent.ClaimResume(bg, r.env, "x-1")
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || out.Outcome != intent.OutcomeError || pulls != 1 {
		t.Fatalf("out %+v, err %v, pulls after the release %d", out, err, pulls)
	}
	if e, ok := r.store.Entry("x-1"); !ok || !e.ReleasePending || !e.Given() {
		t.Errorf("journal = %+v, %v; want the release still pending", e, ok)
	}
	stillLanding(t, r)
}

// pushOf fails every push of one commit, as an unreachable remote would.
type pushOf struct {
	lock.Git
	sha string
}

func (p *pushOf) Run(ctx context.Context, c lock.Cmd) (lock.Output, error) {
	if c.Args[0] == "push" && strings.HasPrefix(c.Args[len(c.Args)-1], p.sha+":") {
		return lock.Output{Stderr: "fatal: unable to access remote"}, errors.New("exit status 128")
	}
	return p.Git.Run(ctx, c)
}

// A put-back that fails leaves this run holding the resumed bead with its
// display owed, and says so: the failure (exit 1, ledger_conflict) carries
// held and a next naming release and claim --resume, status lists the hold,
// and once the conflict is resolved bops sync writes the display with the
// resume's resumed=<run> comment.
func TestClaimResumeWhosePutBackFailsKeepsTheHoldPending(t *testing.T) {
	_, b, bd, landing := resumeOnAStuckLedger(t)
	b.env.Lock.Git = &pushOf{Git: b.git, sha: landing}
	out, err := intent.ClaimResume(bg, b.env, "x-1")
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || out.Outcome != intent.OutcomeError || !out.LedgerPending || out.Generation == 0 || out.ClaimedAt.IsZero() {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if !out.Held || !strings.Contains(out.Next, "bops release x-1 --reason") || !strings.Contains(out.Next, "bops claim --resume x-1") {
		t.Errorf("held %t, next %q", out.Held, out.Next)
	}
	st, err := intent.Status(bg, b.env, intent.StatusOpts{Stale: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(st.ResumeHolds) != 1 || st.ResumeHolds[0].ID != "x-1" || st.ResumeHolds[0].Run != "B" || st.ResumeHolds[0].Resumed != "A" ||
		!strings.HasSuffix(out.Next, st.ResumeHolds[0].Next) || !strings.Contains(st.ResumeHolds[0].Next, "bops release x-1 --reason") {
		t.Errorf("resume_holds = %+v", st.ResumeHolds)
	}
	if !slices.ContainsFunc(st.Warnings, func(w string) bool { return strings.HasPrefix(w, "x-1: held by run B after a claim --resume") }) {
		t.Errorf("status warnings = %v", st.Warnings)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "once the conflict is resolved, bops sync writes it") }) {
		t.Errorf("warnings = %v", out.Warnings)
	}
	resumed := liveSHA(t, b, "x-1")
	if resumed == landing || bd.wrote("x-1") {
		t.Fatalf("the ref should stay resumed with no ledger write: %v", bd.calls)
	}
	if e, ok := b.env.Lock.Journal.Entry("x-1"); !ok || e.SHA != resumed || !e.LedgerPending {
		t.Fatalf("hold = %+v, %t", e, ok)
	}
	bd.fail = nil
	c := rigAt(t, b.dir, "B", bd)
	if _, err := intent.Sync(bg, c.env, false); err != nil {
		t.Fatal(err)
	}
	n := bd.beads["x-1"]
	if n.Status != "in_progress" || !slices.Contains(n.Labels, "run:B") || slices.Contains(n.Labels, "bops:landing") {
		t.Errorf("sync did not write the resumed display: %+v", n)
	}
	if !slices.ContainsFunc(n.Comments, func(c string) bool {
		return strings.HasPrefix(c, "bops:claimed run=B ") && strings.Contains(c, " resumed=A claimed_at=")
	}) {
		t.Errorf("the display sync wrote lacks resumed=A: %q", n.Comments)
	}
	if e, ok := c.env.Lock.Journal.Entry("x-1"); !ok || e.LedgerPending || e.Resumed != "" {
		t.Errorf("hold after sync = %+v, %t", e, ok)
	}
	if st, err := intent.Status(bg, c.env, intent.StatusOpts{}); err != nil || len(st.ResumeHolds) != 0 {
		t.Errorf("resume_holds after sync = %+v, %v", st, err)
	}
}

// The steps next names work: a renew while the conflict stands keeps the
// hold listed, and once it is resolved claim --resume answers held and sync
// writes the display with resumed=A.
func TestClaimResumeWhosePutBackFailsIsFinishedAsNextSays(t *testing.T) {
	_, b, bd, landing := resumeOnAStuckLedger(t)
	b.env.Lock.Git = &pushOf{Git: b.git, sha: landing}
	if out, err := intent.ClaimResume(bg, b.env, "x-1"); lock.CodeOf(err) != lock.CodeLedgerConflict || !out.Held {
		t.Fatalf("out %+v, err %v", out, err)
	}
	b.env.Lock.Git = b.git
	if out, err := intent.Renew(bg, b.env, []string{"x-1"}); err != nil || len(out.Beads) != 1 || out.Beads[0].Outcome != "renewed" {
		t.Fatalf("renew: %+v, %v", out, err)
	}
	if e, ok := b.env.Lock.Journal.Entry("x-1"); !ok || e.Resumed != "A" || !e.LedgerPending {
		t.Fatalf("hold after renew = %+v, %t", e, ok)
	}
	if st, err := intent.Status(bg, b.env, intent.StatusOpts{}); err != nil || len(st.ResumeHolds) != 1 {
		t.Fatalf("resume_holds after renew = %+v, %v", st, err)
	}
	bd.fail = nil
	c := rigAt(t, b.dir, "B", bd)
	if out, err := intent.ClaimResume(bg, c.env, "x-1"); err != nil || out.Outcome != intent.OutcomeHeld || !out.LedgerPending {
		t.Fatalf("claim --resume once resolved: %+v, %v", out, err)
	}
	if _, err := intent.Sync(bg, c.env, false); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(bd.beads["x-1"].Comments, func(s string) bool {
		return strings.HasPrefix(s, "bops:claimed run=B ") && strings.Contains(s, " resumed=A claimed_at=")
	}) {
		t.Errorf("comments = %q", bd.beads["x-1"].Comments)
	}
	if st, err := intent.Status(bg, c.env, intent.StatusOpts{}); err != nil || len(st.ResumeHolds) != 0 {
		t.Errorf("resume_holds after sync = %+v, %v", st, err)
	}
}

// A resume hold whose ref another run took since is lost, not listed.
func TestStatusLeavesOutAResumeHoldWhoseRefMoved(t *testing.T) {
	a, b, _, landing := resumeOnAStuckLedger(t)
	b.env.Lock.Git = &pushOf{Git: b.git, sha: landing}
	if out, err := intent.ClaimResume(bg, b.env, "x-1"); lock.CodeOf(err) != lock.CodeLedgerConflict || !out.Held {
		t.Fatalf("out %+v, err %v", out, err)
	}
	b.env.Lock.Git = b.git
	takeOver(t, a, "x-1")
	if st, err := intent.Status(bg, b.env, intent.StatusOpts{}); err != nil || len(st.ResumeHolds) != 0 {
		t.Errorf("resume_holds = %+v, %v", st, err)
	}
}

// failResume is a store that cannot mark a hold as a resume.
type failResume struct{ intent.HoldStore }

func (failResume) SetResumeHeld(string, string) error { return errors.New("disk full") }

// A hold that cannot be marked as a resume still owes its display: the
// claim says held and warns, and sync writes the display without resumed=.
func TestClaimResumeWhoseResumeMarkFailsStillOwesTheDisplay(t *testing.T) {
	_, b, bd, landing := resumeOnAStuckLedger(t)
	b.env.Lock.Git = &pushOf{Git: b.git, sha: landing}
	b.env.Store = failResume{b.env.Store}
	out, err := intent.ClaimResume(bg, b.env, "x-1")
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || !out.Held || out.Next == "" {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.HasPrefix(w, "hold not marked as a resume") }) {
		t.Errorf("warnings = %v", out.Warnings)
	}
	if e, ok := b.env.Lock.Journal.Entry("x-1"); !ok || !e.LedgerPending || e.Resumed != "" {
		t.Fatalf("hold = %+v, %t", e, ok)
	}
	bd.fail = nil
	c := rigAt(t, b.dir, "B", bd)
	if _, err := intent.Sync(bg, c.env, false); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(bd.beads["x-1"].Comments, func(t string) bool {
		return strings.HasPrefix(t, "bops:claimed run=B actor=tester machine="+c.env.Run.Machine+" claim=") && !strings.Contains(t, "resumed=")
	}) {
		t.Errorf("comments = %q", bd.beads["x-1"].Comments)
	}
}

// noEntryResume is a store that holds no entry for the bead by the time
// the hold is marked as a resume, so neither that mark nor its
// ledger_pending fallback lands.
type noEntryResume struct{ intent.HoldStore }

func (s noEntryResume) SetResumeHeld(id, run string) error {
	if err := s.HoldStore.DropOf("", id); err != nil {
		return err
	}
	return s.HoldStore.SetResumeHeld(id, run)
}

// A resume hold that no journal entry holds is finished by nothing on this
// clone: the claim says so and gives the claim --force advice, not a promise
// that sync finishes it.
func TestClaimResumeWithNoJournalEntryDoesNotPromiseSync(t *testing.T) {
	a, b, bd, landing := resumeOnAStuckLedger(t)
	b.env.Lock.Git = &pushOf{Git: b.git, sha: landing}
	b.env.Store = noEntryResume{b.env.Store}
	out, err := intent.ClaimResume(bg, b.env, "x-1")
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || !out.Held || out.LedgerPending {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if _, ok := b.env.Lock.Journal.Entry("x-1"); ok {
		t.Fatal("the test store left a journal entry")
	}
	if strings.Contains(out.Next, "bops sync") || !strings.Contains(out.Next, "bops claim --force x-1") {
		t.Errorf("next = %q", out.Next)
	}
	for _, w := range out.Warnings {
		if strings.Contains(w, "bops sync writes it") {
			t.Errorf("warning promises sync finishes the hold: %q", w)
		}
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool {
		return strings.HasPrefix(w, "hold not journaled") && strings.Contains(w, "no hold of x-1")
	}) {
		t.Errorf("warnings = %v", out.Warnings)
	}
	// What next names: once the ref is stale, claim --force takes it.
	b.env.Lock.Git, bd.fail = b.git, nil
	later(a, 3*time.Hour)
	mustForce(t, a, "x-1")
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.Run != "A" {
		t.Errorf("ref after force = %+v, %v; want A's", ref, err)
	}
}

// failMarks is a store whose writes fail while the hold stays journaled.
type failMarks struct{ intent.HoldStore }

func (failMarks) SetResumeHeld(string, string) error { return errors.New("disk full") }
func (failMarks) SetLedgerPending(string, bool) error {
	return errors.New("pending write failed")
}

// A failed write is not a missing entry: the hold is still journaled, so
// the claim keeps the usual next, without ledger_pending, and warns that
// neither mark landed, rather than sending the bead to claim --force.
func TestClaimResumeWhosePendingMarkFailsKeepsTheJournaledHold(t *testing.T) {
	_, b, bd, landing := resumeOnAStuckLedger(t)
	b.env.Lock.Git = &pushOf{Git: b.git, sha: landing}
	store := b.env.Store
	b.env.Store = failMarks{store}
	out, err := intent.ClaimResume(bg, b.env, "x-1")
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || !out.Held || out.LedgerPending {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if _, ok := b.env.Lock.Journal.Entry("x-1"); !ok {
		t.Fatal("the hold is not journaled")
	}
	if strings.Contains(out.Next, "claim --force") {
		t.Errorf("next = %q", out.Next)
	}
	if !slices.ContainsFunc(out.Warnings, func(w string) bool {
		return strings.HasPrefix(w, "hold neither marked as a resume nor as owing its display") && strings.Contains(w, "pending write failed")
	}) {
		t.Errorf("warnings = %v", out.Warnings)
	}
	b.env.Store, b.env.Lock.Git, bd.fail = store, b.git, nil
	if rel, err := intent.Release(bg, b.env, "x-1", "scope"); err != nil || rel.Outcome != intent.OutcomeReleased {
		t.Fatalf("release: %+v, %v", rel, err)
	}
}

// A held ref's put-back that fails is marked held too, and a release gives
// the hold back once the conflict is resolved.
func TestClaimResumeWhoseHeldPutBackFailsIsHeldUntilReleased(t *testing.T) {
	a, b, _ := reapWorld(t, "x-1")
	b.env.Lock.Machine = "far"
	mustForce(t, b, "x-1")
	stuckAfter(t, a.bd, 0)
	a.env.Lock.Git = &pushOf{Git: a.git, sha: liveSHA(t, b, "x-1")}
	out, err := intent.ClaimResume(bg, a.env, "x-1")
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || !out.Held || out.Next == "" {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if e, ok := a.env.Lock.Journal.Entry("x-1"); !ok || e.Resumed != "B" || !e.LedgerPending {
		t.Fatalf("hold = %+v, %t", e, ok)
	}
	a.bd.fail = nil
	if rel, err := intent.Release(bg, a.env, "x-1", "scope"); err != nil || rel.Outcome != intent.OutcomeReleased {
		t.Fatalf("release: %+v, %v", rel, err)
	}
	if st, err := intent.Status(bg, a.env, intent.StatusOpts{}); err != nil || len(st.ResumeHolds) != 0 {
		t.Errorf("resume_holds after release = %+v, %v", st, err)
	}
}

// A ref another run moved while the resume pulled is left to it: the
// put-back's lease fails, the resume names the holder and drops its hold.
func TestClaimResumeOnAStuckLedgerLeavesARefMovedMeanwhile(t *testing.T) {
	a, b, bd, _ := resumeOnAStuckLedger(t)
	stuck := bd.fail
	bd.fail = func(args []string) error {
		if strings.Join(args, " ") == "dolt pull" {
			takeOver(t, a, "x-1") // A takes the ref back while B pulls
		}
		return stuck(args)
	}
	out, err := intent.ClaimResume(bg, b.env, "x-1")
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || out.Holder == nil || out.LedgerPending {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref.Run != "A" || ref.State != lock.StateHeld {
		t.Errorf("ref = %+v, %v; want A's takeover", ref, err)
	}
	if _, held := b.env.Lock.Journal.Entry("x-1"); held {
		t.Error("B still journals the resume")
	}
	if bd.wrote("x-1") {
		t.Errorf("the ledger was written: %v", bd.calls)
	}
}

// The put-back has its own clock, as the plain claim's give-back does.
func TestClaimResumePutsTheRefBackPastTheCommandClock(t *testing.T) {
	_, b, bd, landing := resumeOnAStuckLedger(t)
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	stuck := bd.fail
	bd.fail = func(args []string) error {
		if strings.Join(args, " ") == "dolt pull" {
			cancel()
		}
		return stuck(args)
	}
	if _, err := intent.ClaimResume(ctx, b.env, "x-1"); lock.CodeOf(err) != lock.CodeLedgerConflict {
		t.Fatalf("err = %v", err)
	}
	if liveSHA(t, b, "x-1") != landing {
		t.Error("the put-back did not outlive the command's clock")
	}
}

// Under lock.mode none a plain claim on a stuck ledger fails with
// ledger_conflict before bd update --claim, and pushes nothing.
func TestLockOffClaimOnAStuckLedgerFailsBeforeClaiming(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	bd.remotes = `[{"name":"origin","url":"git+file:///nowhere"}]`
	r := lockOffRig(t, "A", bd)
	stuckAfter(t, bd, 0)
	out, err := intent.Claim(bg, r.env, "x-1", false)
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || out.Outcome != intent.OutcomeError {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if bd.wrote("x-1") || bd.count("update x-1 --claim") != 0 || bd.count("dolt push") != 0 {
		t.Errorf("calls = %v", bd.calls)
	}
	if _, held := r.store.Entry("x-1"); held {
		t.Error("the failed claim is journalled")
	}
	if rec, _ := r.store.LedgerConflict(); rec == nil {
		t.Error("the conflict was not recorded for status and doctor")
	}
}

// Under lock.mode none claim --force on a stuck ledger fails with
// ledger_conflict before its forced bd update, and pushes nothing, as the
// plain lock-off claim and claim --force under lock.mode ref do.
func TestLockOffForceOnAStuckLedgerFailsBeforeTakingOver(t *testing.T) {
	bd := newBD()
	n := bd.add("x-1")
	n.Assignee, n.Status, n.Labels = "other", "in_progress", []string{"run:B"}
	n.Updated = time.Now().Add(-3 * time.Hour)
	bd.remotes = `[{"name":"origin","url":"git+file:///nowhere"}]`
	r := lockOffRig(t, "A", bd)
	stuckAfter(t, bd, 0)
	out, err := intent.Claim(bg, r.env, "x-1", true)
	if lock.CodeOf(err) != lock.CodeLedgerConflict || out == nil || out.Outcome != intent.OutcomeError {
		t.Fatalf("out %+v, err %v", out, err)
	}
	if bd.wrote("x-1") || bd.count("update x-1") != 0 || bd.count("dolt push") != 0 {
		t.Errorf("calls = %v", bd.calls)
	}
	if b := bd.beads["x-1"]; b.Assignee != "other" || !slices.Contains(b.Labels, "run:B") {
		t.Errorf("ledger = %+v", b)
	}
	if _, held := r.store.Entry("x-1"); held {
		t.Error("the failed takeover is journalled")
	}
	if rec, _ := r.store.LedgerConflict(); rec == nil {
		t.Error("the conflict was not recorded for status and doctor")
	}
}
