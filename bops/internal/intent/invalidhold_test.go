package intent_test

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// invalidHoldKinds are the holds a ledger push or a sync would otherwise try
// to settle: a release pending its push, a done release given away that owes
// its ledger display, and a release stopped part way.
var invalidHoldKinds = []struct {
	name string
	mark func(t *testing.T, r *rig)
}{
	{"pending", func(t *testing.T, r *rig) {
		t.Helper()
		if err := r.store.SetReleasePending(badID, true); err != nil {
			t.Fatal(err)
		}
	}},
	{"given", func(t *testing.T, r *rig) {
		t.Helper()
		if err := r.store.SetReleaseOwed(badID, "", ""); err != nil {
			t.Fatal(err)
		}
	}},
	{"part-released", func(t *testing.T, r *rig) {
		t.Helper()
		if err := r.store.SetLedgerPending(badID, true); err != nil {
			t.Fatal(err)
		}
	}},
}

// invalidHoldRig is a clone that holds x-1 and, in its run state, a hold of
// badID, which fails lock.ValidateID (state.json written by hand or
// corrupted), marked as kind says.
func invalidHoldRig(t *testing.T, mark func(t *testing.T, r *rig)) (*rig, *[]string) {
	t.Helper()
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	var pushed []string
	a.env.PushWarn = func(w string) { pushed = append(pushed, w) }
	mustClaim(t, a, "x-1")
	if err := a.store.Confirm(badID, "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	mark(t, a)
	return a, &pushed
}

// named counts the warnings that name badID in lock.ShowID's form, and fails
// t for one that prints it raw.
func named(t *testing.T, warnings []string) int {
	t.Helper()
	shown := lock.ShowID(badID)
	n := 0
	for _, w := range warnings {
		if strings.Contains(w, badID) || strings.Contains(w, "touch pwned") {
			t.Errorf("warning prints the id raw: %q", w)
		}
		n += strings.Count(w, shown)
	}
	return n
}

// A hold whose id fails lock.ValidateID can never be settled, so the ledger
// push skips it: land's push succeeds, and warns once, naming the id in
// lock.ShowID's form. The hold stays in the run state for a lead to remove.
func TestLedgerPushSkipsAnInvalidHold(t *testing.T) {
	for _, k := range invalidHoldKinds {
		t.Run(k.name, func(t *testing.T) {
			a, pushed := invalidHoldRig(t, k.mark)
			opts := intent.LandOpts{Ref: "https://github.com/o/r/pull/1", SHA: "abc1234"}
			out, err := intent.Land(bg, a.env, "x-1", opts)
			if err != nil || out.Outcome != intent.OutcomeLanded {
				t.Fatalf("land: %+v, %v; want landed with the ledger pushed", out, err)
			}
			if n := named(t, append(slices.Clone(out.Warnings), *pushed...)); n != 1 {
				t.Errorf("the id is named %d times in %q and %q, want once", n, out.Warnings, *pushed)
			}
			if !slices.ContainsFunc(*pushed, func(w string) bool {
				return strings.Contains(w, lock.ShowID(badID)+": ") && strings.Contains(w, intent.InvalidIDReason)
			}) {
				t.Errorf("push warnings = %q, want the id with InvalidIDReason", *pushed)
			}
			if !slices.ContainsFunc(a.store.Holds(), func(h runstate.Hold) bool { return h.ID == badID }) {
				t.Errorf("the hold left state.json: %+v", a.store.Holds())
			}
		})
	}
}

// sync skips the same hold: it pushes, lists the id once under invalid_ids,
// warns once, and leaves the hold where it is.
func TestSyncSkipsAnInvalidHold(t *testing.T) {
	for _, k := range invalidHoldKinds {
		t.Run(k.name, func(t *testing.T) {
			a, pushed := invalidHoldRig(t, k.mark)
			shown := lock.ShowID(badID)
			for i := 0; i < 2; i++ { // every sync lists it again, each warning once
				out, err := intent.Sync(bg, a.env, false)
				if err != nil || !out.Pushed {
					t.Fatalf("sync %d: %+v, %v; want the ledger pushed", i, out, err)
				}
				if n := named(t, append(slices.Clone(out.Warnings), *pushed...)); n != 1 {
					t.Errorf("sync %d names the id %d times in %q and %q, want once", i, n, out.Warnings, *pushed)
				}
				if len(out.InvalidIDs) != 1 || out.InvalidIDs[0].ID != shown || !slices.Equal(out.InvalidIDs[0].Seen, []string{intent.SeenHold}) || out.InvalidIDsTotal != 1 {
					t.Errorf("sync %d: invalid_ids = %+v (total %d), want %s seen as a hold", i, out.InvalidIDs, out.InvalidIDsTotal, shown)
				}
				for _, w := range out.Warnings {
					if strings.Contains(w, "retries it") || strings.Contains(w, "bops release invalid-id") {
						t.Errorf("sync %d: warning advises a retry or a release that cannot settle the id: %q", i, w)
					}
				}
				*pushed = nil
			}
			if !slices.ContainsFunc(a.store.Holds(), func(h runstate.Hold) bool { return h.ID == badID }) {
				t.Errorf("the hold left state.json: %+v", a.store.Holds())
			}
		})
	}
}

// land's push, replayed, still succeeds beside the invalid hold; the first
// names the id once in lock.ShowID's form, and the replay at most once.
func TestLandWarningShowsAnInvalidHoldID(t *testing.T) {
	a, pushed := invalidHoldRig(t, invalidHoldKinds[0].mark)
	opts := intent.LandOpts{Ref: "https://github.com/o/r/pull/1", SHA: "abc1234"}
	for i := 0; i < 2; i++ {
		*pushed = nil
		out, err := intent.Land(bg, a.env, "x-1", opts)
		if err != nil || (i == 0 && out.Outcome != intent.OutcomeLanded) || (i == 1 && !out.Replayed) {
			t.Fatalf("land %d: %+v, %v", i, out, err)
		}
		if n := named(t, append(slices.Clone(out.Warnings), *pushed...)); n > 1 {
			t.Errorf("land %d names the id %d times, want at most once: %q %q", i, n, out.Warnings, *pushed)
		}
		if i == 0 && named(t, *pushed) != 1 {
			t.Errorf("land 0: push warnings = %q, want the id once", *pushed)
		}
	}
}

// A valid hold beside an invalid one is still settled: sync pushes the valid
// hold's pending release and drops it, skips the invalid hold, and warns once.
func TestSyncSettlesAValidHoldBesideAnInvalidOne(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	down := true
	shownAtPush(bd, "x-2", &down, nil)
	if out, err := intent.Release(bg, a.env, "x-2", "scope"); err != nil || !out.RefPending {
		t.Fatalf("release: %+v, %v", out, err)
	}
	if err := a.store.Confirm(badID, "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	if err := a.store.SetReleasePending(badID, true); err != nil {
		t.Fatal(err)
	}
	down = false
	out, err := intent.Sync(bg, a.env, false)
	if err != nil || !out.Pushed {
		t.Fatalf("sync: %+v, %v", out, err)
	}
	if n := named(t, out.Warnings); n != 1 {
		t.Errorf("the id is named %d times in %q, want once", n, out.Warnings)
	}
	var ids []string
	for _, h := range a.store.Holds() {
		ids = append(ids, h.ID)
	}
	if slices.Contains(ids, "x-2") || !slices.Contains(ids, badID) {
		t.Errorf("holds after sync = %q, want x-2 settled and dropped, the invalid hold kept", ids)
	}
}

// claim --next does not count an invalid hold of its own run as a bead the run
// holds: it claims the next bead, and warns once, naming the id in
// lock.ShowID's form.
func TestClaimNextSkipsAnInvalidHold(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.ready = readyRows("x-1")
	a := client(t, remote, "A", bd)
	var pushed []string
	a.env.PushWarn = func(w string) { pushed = append(pushed, w) }
	if err := a.store.Confirm(badID, "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	out, err := intent.ClaimNext(bg, a.env)
	if err != nil || out.Outcome != intent.OutcomeClaimed || out.ID != "x-1" {
		t.Fatalf("claim --next: %+v, %v; want x-1 claimed", out, err)
	}
	if n := named(t, append(slices.Clone(out.Warnings), pushed...)); n != 1 {
		t.Errorf("the id is named %d times in %q and %q, want once", n, out.Warnings, pushed)
	}
}

// A valid hold still refuses claim --next, naming only the valid one; the
// invalid hold is warned about once and never named in the reason.
func TestClaimNextRefusalIgnoresAnInvalidHold(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	bd.ready = readyRows("x-2")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	if err := a.store.Confirm(badID, "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	out, err := intent.ClaimNext(bg, a.env)
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "x-1") {
		t.Fatalf("claim --next: %+v, %v; want refused for x-1", out, err)
	}
	if named(t, []string{out.Reason}) != 0 || named(t, out.Warnings) != 1 {
		t.Errorf("reason %q, warnings %q; want the id once, in the warnings only", out.Reason, out.Warnings)
	}
}

// session-start leaves an invalid hold out of mine and lists it under
// invalid_ids, with one warning naming the id in lock.ShowID's form.
func TestSessionStartListsAnInvalidHold(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	if err := a.store.Confirm(badID, "0123456789abcdef0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	failed := false
	for pass := 0; pass < 2; pass++ {
		if pass == 1 { // the same, with a sync that fails before it reads the holds
			failed = true
			if err := os.Rename(remote, remote+".away"); err != nil {
				t.Fatal(err)
			}
		}
		checkSessionStartInvalidHold(t, a, failed)
	}
}

// With a sync that failed before it read the holds, session-start lists the
// invalid holds itself, and warns in the order of their ids, not of the map.
func TestSessionStartFallbackWarnsInIDOrder(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	ids := []string{"bad one", "bad two", "bad three", "bad four", "bad five"}
	for _, id := range ids {
		if err := a.store.Confirm(id, "0123456789abcdef0123456789abcdef01234567"); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(remote, remote+".away"); err != nil {
		t.Fatal(err)
	}
	for run := 0; run < 10; run++ {
		out, err := intent.SessionStart(bg, a.env)
		if err == nil {
			t.Fatal("want a failed sync")
		}
		if len(out.InvalidIDs) != len(ids) || out.InvalidIDsTotal != len(ids) {
			t.Fatalf("invalid_ids = %+v (total %d), want %d", out.InvalidIDs, out.InvalidIDsTotal, len(ids))
		}
		if !slices.IsSortedFunc(out.Warnings, strings.Compare) {
			t.Fatalf("warnings are not in order: %q", out.Warnings)
		}
	}
}

func checkSessionStartInvalidHold(t *testing.T, a *rig, failed bool) {
	t.Helper()
	out, err := intent.SessionStart(bg, a.env)
	if (err != nil) != failed {
		t.Fatalf("err = %v, want failure %v", err, failed)
	}
	if !slices.Equal(out.Mine, []string{"x-1"}) {
		t.Errorf("mine = %q, want only x-1", out.Mine)
	}
	if len(out.InvalidIDs) != 1 || out.InvalidIDs[0].ID != lock.ShowID(badID) || out.InvalidIDsTotal != 1 {
		t.Errorf("invalid_ids = %+v (total %d)", out.InvalidIDs, out.InvalidIDsTotal)
	}
	if n := named(t, out.Warnings); n != 1 {
		t.Errorf("the id is named %d times in %q, want once", n, out.Warnings)
	}
}
