package intent_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// shownAtPush records, at each `bd dolt push` that lands, how bd's ledger
// shows id; pushes fail while *down is set.
func shownAtPush(bd *fakeBD, id string, down *bool, fail func(args []string) error) *[]bead {
	var at []bead
	bd.fail = func(args []string) error {
		if fail != nil {
			if err := fail(args); err != nil {
				return err
			}
		}
		if args[0] == "dolt" && args[1] == "push" {
			if *down {
				return errors.New("remote down")
			}
			n := *bd.beads[id]
			n.Labels = slices.Clone(n.Labels)
			at = append(at, n)
		}
		return nil
	}
	return &at
}

// showsClaim fails t unless n shows actor's run holding the bead.
func showsClaim(t *testing.T, what string, n bead, actor, run string) {
	t.Helper()
	if n.Assignee != actor || n.Status != "in_progress" || !slices.Contains(n.Labels, "run:"+run) || slices.Contains(n.Labels, "bops:hold") {
		t.Errorf("%s: ledger shows %+v, want run %s's claim (assignee %s, in progress, no bops:hold)", what, n, run, actor)
	}
	for _, l := range n.Labels {
		if strings.HasPrefix(l, "run:") && l != "run:"+run {
			t.Errorf("%s: ledger keeps %s beside run:%s", what, l, run)
		}
	}
}

func warned(ws []string, s string) bool {
	return slices.ContainsFunc(ws, func(w string) bool { return strings.Contains(w, s) })
}

// pendingThenTakenOver leaves A's release of x-1 pending its push, and has B,
// on another machine, take the claim ref meanwhile.
func pendingThenTakenOver(t *testing.T) (a *rig, bdA *fakeBD, down *bool, at *[]bead, warnings *[]string) {
	t.Helper()
	remote := bareRemote(t)
	bdA = newBD()
	bdA.add("x-1")
	bdA.add("x-2")
	a = client(t, remote, "A", bdA)
	var ws []string
	a.env.PushWarn = func(w string) { ws = append(ws, w) }
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	d := true
	at = shownAtPush(bdA, "x-1", &d, nil)
	if out, err := intent.Release(bg, a.env, "x-1", "scope"); err != nil || !out.RefPending {
		t.Fatalf("release: %+v, %v", out, err)
	}
	bdB := newBD()
	bdB.add("x-1")
	b := client(t, remote, "B", bdB)
	b.env.Lock.Actor = "bob"
	takeOver(t, b, "x-1")
	*at = nil
	return a, bdA, &d, at, &ws
}

// A release pending its push whose ref another run took meanwhile is moot:
// an unrelated push from this clone first shows the live holder's claim
// again on this machine's ledger, and warns, rather than publish the
// release over that claim.
func TestPushSupersedesAPendingReleaseWhoseRefWasTakenOver(t *testing.T) {
	a, _, down, at, warnings := pendingThenTakenOver(t)
	*down = false
	if out, err := intent.Release(bg, a.env, "x-2", "blocked"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if len(*at) == 0 {
		t.Fatal("nothing pushed")
	}
	showsClaim(t, "at the first push", (*at)[0], "bob", "B")
	if !warned(*warnings, "x-1: another run took its claim ref") {
		t.Errorf("warnings = %q", *warnings)
	}
	// The hold is left to the next command on the bead, which finds it lost.
	s, err := intent.Sync(bg, a.env, false)
	if err != nil || len(s.LostClaims) != 1 || s.LostClaims[0] != "x-1" {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("moot hold kept")
	}
	if liveSHA(t, a, "x-1") == "" {
		t.Error("the new holder's ref was deleted")
	}
}

// The next command on the bead, here sync, drops the moot hold only once it
// has superseded its release on this machine's ledger: nothing is left to
// find it, and the push after must not publish it.
func TestSettlingAMootPendingReleaseSupersedesItFirst(t *testing.T) {
	a, bdA, down, at, warnings := pendingThenTakenOver(t)
	*down = false
	s, err := intent.Sync(bg, a.env, false)
	if err != nil || len(s.LostClaims) != 1 {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	if len(*at) == 0 {
		t.Fatal("sync pushed nothing")
	}
	showsClaim(t, "at sync's push", (*at)[0], "bob", "B")
	showsClaim(t, "after", *bdA.beads["x-1"], "bob", "B")
	if !warned(*warnings, "x-1: another run took its claim ref") {
		t.Errorf("warnings = %q", *warnings)
	}
}

// A superseding write that fails keeps the moot hold, so the next command
// finds it again, and fails the push that would publish the release.
func TestAMootReleaseThatCannotBeSupersededIsNotPushed(t *testing.T) {
	a, bdA, down, at, _ := pendingThenTakenOver(t)
	*down = false
	at = shownAtPush(bdA, "x-1", down, func(args []string) error {
		if args[0] == "update" && args[1] == "x-1" {
			return errors.New("dolt: database is locked")
		}
		return nil
	})
	if _, err := intent.Sync(bg, a.env, false); err == nil {
		t.Fatal("sync answered ok with the moot release unsuperseded")
	}
	if len(*at) != 0 {
		t.Fatalf("pushed %+v", *at)
	}
	if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending {
		t.Fatalf("journal = %+v, %v; want the moot hold kept", e, ok)
	}
}

// A release whose display write fails after its first write (the update
// landed, the comment did not) did not happen: the claim and its ref stay.
// The next push from this clone, on any bead, shows the claim again first
// rather than publish half a release while the ref is held; the rerun
// releases.
func TestPushRollsAPartReleaseForwardToTheClaim(t *testing.T) {
	for _, reason := range []string{"scope", "blocked", "human", "abandoned"} {
		t.Run(reason, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			bd.add("x-2")
			a := client(t, remote, "A", bd)
			var ws []string
			a.env.PushWarn = func(w string) { ws = append(ws, w) }
			mustClaim(t, a, "x-1")
			mustClaim(t, a, "x-2")
			down := false
			writeAhead := false
			at := shownAtPush(bd, "x-1", &down, func(args []string) error {
				if args[0] == "comments" && args[1] == "add" && args[2] == "x-1" {
					e, _ := a.store.Entry("x-1")
					writeAhead = e.LedgerPending
					return errors.New("dolt: database is locked")
				}
				return nil
			})
			if out, err := intent.Release(bg, a.env, "x-1", reason); err == nil {
				t.Fatalf("release: %+v, %v", out, err)
			}
			if !writeAhead {
				t.Error("the hold was not ledger pending before the release's display writes")
			}
			if n := bd.beads["x-1"]; slices.Contains(n.Labels, "run:A") {
				t.Fatalf("the update did not land: %+v", n)
			}
			if out, err := intent.Release(bg, a.env, "x-2", "scope"); err != nil || out.Outcome != intent.OutcomeReleased {
				t.Fatalf("release x-2: %+v, %v", out, err)
			}
			if len(*at) == 0 {
				t.Fatal("nothing pushed")
			}
			showsClaim(t, "at the push", (*at)[0], "tester", "A")
			if !warned(ws, "x-1: this machine's ledger did not show its claim") {
				t.Errorf("warnings = %q", ws)
			}
			bd.fail = nil
			out, err := intent.Release(bg, a.env, "x-1", reason)
			if err != nil || out.Outcome != intent.OutcomeReleased || out.RefPending || liveSHA(t, a, "x-1") != "" {
				t.Fatalf("rerun: %+v, %v", out, err)
			}
			if _, ok := a.store.Entry("x-1"); ok {
				t.Error("hold kept after the release")
			}
		})
	}
}

// A release stopped part way whose ref another run then took is superseded
// by that run's claim, as a moot pending release is.
func TestPushSupersedesAPartReleaseWithTheNewHolder(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	var ws []string
	a.env.PushWarn = func(w string) { ws = append(ws, w) }
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	down := false
	at := shownAtPush(bd, "x-1", &down, func(args []string) error {
		if args[0] == "comments" && args[1] == "add" && args[2] == "x-1" {
			return errors.New("dolt: database is locked")
		}
		return nil
	})
	if _, err := intent.Release(bg, a.env, "x-1", "scope"); err == nil {
		t.Fatal("release answered ok")
	}
	bdB := newBD()
	bdB.add("x-1")
	b := client(t, remote, "B", bdB)
	b.env.Lock.Actor = "bob"
	takeOver(t, b, "x-1")
	if out, err := intent.Release(bg, a.env, "x-2", "scope"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if len(*at) == 0 {
		t.Fatal("nothing pushed")
	}
	showsClaim(t, "at the push", (*at)[0], "bob", "B")
	if !warned(ws, "x-1: another run took its claim ref") {
		t.Errorf("warnings = %q", ws)
	}
}

// Sync's repair of a release stopped part way shows the claim in progress
// again, not the status the release gave the bead back with.
func TestSyncRepairsAPartBlockedReleaseToInProgress(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	down := false
	at := shownAtPush(bd, "x-1", &down, func(args []string) error {
		if args[0] == "comments" && args[1] == "add" && args[2] == "x-1" {
			return errors.New("dolt: database is locked")
		}
		return nil
	})
	if _, err := intent.Release(bg, a.env, "x-1", "blocked"); err == nil {
		t.Fatal("release answered ok")
	}
	if bd.beads["x-1"].Status != "blocked" {
		t.Fatalf("the update did not land: %+v", bd.beads["x-1"])
	}
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	if len(*at) == 0 {
		t.Fatal("sync pushed nothing")
	}
	showsClaim(t, "at sync's push", (*at)[0], "tester", "A")
}

// A release whose display is written whole clears the write-ahead: its
// pending hold is no claim whose display is owed.
func TestAWholeReleaseLeavesNoLedgerPending(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	rejectPushes(bd, 100)
	if out, err := intent.Release(bg, a.env, "x-1", "scope"); err != nil || !out.RefPending {
		t.Fatalf("%+v, %v", out, err)
	}
	if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending || e.LedgerPending {
		t.Fatalf("journal = %+v, %v", e, ok)
	}
}

// partThenTakenOver leaves A's release of x-1 stopped part way (its comment
// write failed) and has B, on another machine, take the claim ref.
func partThenTakenOver(t *testing.T) (a, b *rig, bd *fakeBD, at *[]bead, ws *[]string) {
	t.Helper()
	remote := bareRemote(t)
	bd = newBD()
	bd.add("x-1")
	bd.add("x-2")
	a = client(t, remote, "A", bd)
	var warnings []string
	a.env.PushWarn = func(w string) { warnings = append(warnings, w) }
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	down := false
	failComment := true
	at = shownAtPush(bd, "x-1", &down, func(args []string) error {
		if failComment && args[0] == "comments" && args[1] == "add" && args[2] == "x-1" {
			return errors.New("dolt: database is locked")
		}
		return nil
	})
	if _, err := intent.Release(bg, a.env, "x-1", "scope"); err == nil {
		t.Fatal("release answered ok")
	}
	failComment = false
	bdB := newBD()
	bdB.add("x-1")
	b = client(t, remote, "B", bdB)
	b.env.Lock.Actor = "bob"
	takeOver(t, b, "x-1")
	return a, b, bd, at, &warnings
}

// Sync finds a part-way release's hold lost to another run: it supersedes
// that release with the new holder's claim before it drops the hold, so its
// own push does not publish the half release.
func TestSyncSupersedesALostPartReleaseBeforeDroppingIt(t *testing.T) {
	a, _, bd, at, ws := partThenTakenOver(t)
	s, err := intent.Sync(bg, a.env, false)
	if err != nil || len(s.LostClaims) != 1 {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	if len(*at) == 0 {
		t.Fatal("sync pushed nothing")
	}
	showsClaim(t, "at sync's push", (*at)[0], "bob", "B")
	showsClaim(t, "after", *bd.beads["x-1"], "bob", "B")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("lost hold kept")
	}
	if !warned(*ws, "x-1: another run took its claim ref") {
		t.Errorf("warnings = %q", *ws)
	}
}

// The advised rerun of a part-way release whose ref another run took answers
// lost, and supersedes the half release before it drops the hold.
func TestRerunOfALostPartReleaseSupersedesIt(t *testing.T) {
	a, _, bd, at, _ := partThenTakenOver(t)
	out, err := intent.Release(bg, a.env, "x-1", "scope")
	if err != nil || out.Outcome != intent.OutcomeLost {
		t.Fatalf("rerun: %+v, %v", out, err)
	}
	showsClaim(t, "after the rerun", *bd.beads["x-1"], "bob", "B")
	if out, err := intent.Release(bg, a.env, "x-2", "scope"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if len(*at) == 0 {
		t.Fatal("nothing pushed")
	}
	showsClaim(t, "at the push", (*at)[0], "bob", "B")
}

// A pending release whose ref another run took and then moved to landing (a
// release --reason done of its own) is superseded by that landing's display.
func TestPushSupersedesAPendingReleaseWithAnotherRunsLanding(t *testing.T) {
	remote := bareRemote(t)
	bd := newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	var ws []string
	a.env.PushWarn = func(w string) { ws = append(ws, w) }
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	down := true
	at := shownAtPush(bd, "x-1", &down, nil)
	if out, err := intent.Release(bg, a.env, "x-1", "scope"); err != nil || !out.RefPending {
		t.Fatalf("release: %+v, %v", out, err)
	}
	b := client(t, remote, "B", newBD())
	b.env.Lock.Actor = "bob"
	takeOver(t, b, "x-1")
	if res, err := b.env.Lock.Replace(bg, "x-1", liveSHA(t, b, "x-1"), lock.StateLanding); err != nil || res.Outcome != lock.Owned {
		t.Fatalf("landing: %+v, %v", res, err)
	}
	down = false
	if out, err := intent.Release(bg, a.env, "x-2", "scope"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if len(*at) == 0 {
		t.Fatal("nothing pushed")
	}
	n := (*at)[0]
	if n.Assignee != "" || n.Status != "in_progress" || !slices.Contains(n.Labels, "bops:landing") || slices.Contains(n.Labels, "bops:hold") || slices.ContainsFunc(n.Labels, func(l string) bool { return strings.HasPrefix(l, "run:") }) {
		t.Errorf("at the push: %+v, want run B's landing", n)
	}
	if !warned(ws, "that run's landing") {
		t.Errorf("warnings = %q", ws)
	}
}

// A bead another bops process on this machine is working on cannot be
// checked: the push fails, naming it, rather than publish its release
// unchecked.
func TestPushFailsWhileABeadWithAMootReleaseIsBusy(t *testing.T) {
	a, _, down, at, _ := pendingThenTakenOver(t)
	*down = false
	unlock, err := a.store.LockBead("x-1") // another process's lock, as the file lock sees it
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	out, err := intent.Release(bg, a.env, "x-2", "scope")
	if err != nil || !out.LedgerPending || !warned(out.Warnings, "x-1: its release on this machine's ledger must be superseded before the ledger is pushed, and another bops process") {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if len(*at) != 0 {
		t.Fatalf("pushed %+v", *at)
	}
}

// A part-way release whose claim ref cannot be read fails the push, and the
// error names the bead and what clears it.
func TestPushFailsWhenAPartReleasesRefCannotBeRead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	down := false
	failComment := true
	at := shownAtPush(bd, "x-1", &down, func(args []string) error {
		if args[0] == "comments" && args[1] == "add" {
			switch {
			case failComment && args[2] == "x-1":
				return errors.New("dolt: database is locked")
			case args[2] == "x-2":
				a.git.failReads = 1 // the next ref read is the push check's of x-1
			}
		}
		return nil
	})
	if _, err := intent.Release(bg, a.env, "x-1", "scope"); err == nil {
		t.Fatal("release answered ok")
	}
	failComment = false
	out, err := intent.Release(bg, a.env, "x-2", "scope")
	if err != nil || !out.LedgerPending || !warned(out.Warnings, "bops release x-1 --reason abandoned") {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if len(*at) != 0 {
		t.Fatalf("pushed %+v", *at)
	}
}

// A deferred status, which no release sets, is a person's: the push check
// shows the claim again but keeps it.
func TestPushKeepsADeferredStatusOnAPartRelease(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	down := false
	at := shownAtPush(bd, "x-1", &down, func(args []string) error {
		if args[0] == "comments" && args[1] == "add" && args[2] == "x-1" {
			return errors.New("dolt: database is locked")
		}
		return nil
	})
	if _, err := intent.Release(bg, a.env, "x-1", "scope"); err == nil {
		t.Fatal("release answered ok")
	}
	bd.beads["x-1"].Status = "deferred"
	if out, err := intent.Release(bg, a.env, "x-2", "scope"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if len(*at) == 0 {
		t.Fatal("nothing pushed")
	}
	n := (*at)[0]
	if n.Status != "deferred" || !slices.Contains(n.Labels, "run:A") || slices.Contains(n.Labels, "bops:hold") || n.Assignee != "tester" {
		t.Errorf("at the push: %+v, want the claim shown, still deferred", n)
	}
}

// failUpdate makes `bd update x-1` fail from now on, beside shownAtPush's
// recording, and returns the new record of pushes.
func failUpdate(bd *fakeBD) *[]bead {
	down := false
	return shownAtPush(bd, "x-1", &down, func(args []string) error {
		if args[0] == "update" && args[1] == "x-1" {
			return errors.New("dolt: database is locked")
		}
		return nil
	})
}

// Sync keeps a lost part-way release's hold when it cannot supersede it, so
// the next command finds it again, and does not push it.
func TestSyncKeepsALostPartReleaseItCannotSupersede(t *testing.T) {
	a, _, bd, _, _ := partThenTakenOver(t)
	at := failUpdate(bd)
	s, _ := intent.Sync(bg, a.env, false)
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Fatal("hold dropped with its release unsuperseded")
	}
	if !warned(s.Warnings, "x-1: another run took the claim ref of x-1") {
		t.Errorf("warnings = %q", s.Warnings)
	}
	if len(*at) != 0 {
		t.Fatalf("pushed %+v", *at)
	}
}

// A rerun release that finds its ref taken but cannot supersede its part-way
// release fails and keeps the hold.
func TestRerunKeepsALostPartReleaseItCannotSupersede(t *testing.T) {
	a, _, bd, _, _ := partThenTakenOver(t)
	failUpdate(bd)
	if out, err := intent.Release(bg, a.env, "x-1", "scope"); err == nil {
		t.Fatalf("rerun answered %+v", out)
	}
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Fatal("hold dropped with its release unsuperseded")
	}
}

// A pending release's repeat that finds its ref taken answers lost, the new
// holder's claim shown first.
func TestRerunOfAMootPendingReleaseSupersedesIt(t *testing.T) {
	a, bd, down, _, _ := pendingThenTakenOver(t)
	*down = false
	out, err := intent.Release(bg, a.env, "x-1", "scope")
	if err != nil || out.Outcome != intent.OutcomeLost {
		t.Fatalf("rerun: %+v, %v", out, err)
	}
	showsClaim(t, "after", *bd.beads["x-1"], "bob", "B")
}

// landedByB has B move the claim ref it took of x-1 to landing.
func landedByB(t *testing.T, b *rig) {
	t.Helper()
	if res, err := b.env.Lock.Replace(bg, "x-1", liveSHA(t, b, "x-1"), lock.StateLanding); err != nil || res.Outcome != lock.Owned {
		t.Fatalf("landing: %+v, %v", res, err)
	}
}

func showsLanding(t *testing.T, what string, n bead) {
	t.Helper()
	if n.Assignee != "" || n.Status != "in_progress" || !slices.Contains(n.Labels, "bops:landing") || slices.Contains(n.Labels, "bops:hold") || slices.ContainsFunc(n.Labels, func(l string) bool { return strings.HasPrefix(l, "run:") }) {
		t.Errorf("%s: %+v, want another run's landing", what, n)
	}
}

// A part-way release whose ref another run took and moved to landing is
// superseded by that landing's display at the next push.
func TestPushSupersedesAPartReleaseWithAnotherRunsLanding(t *testing.T) {
	a, b, _, at, _ := partThenTakenOver(t)
	landedByB(t, b)
	if out, err := intent.Release(bg, a.env, "x-2", "scope"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if len(*at) == 0 {
		t.Fatal("nothing pushed")
	}
	showsLanding(t, "at the push", (*at)[0])
}

// Sync settling a pending release whose ref another run moved to landing
// shows that landing before it drops the hold.
func TestSyncSupersedesAPendingReleaseWithAnotherRunsLanding(t *testing.T) {
	remote := bareRemote(t)
	bd := newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	down := true
	at := shownAtPush(bd, "x-1", &down, nil)
	if out, err := intent.Release(bg, a.env, "x-1", "scope"); err != nil || !out.RefPending {
		t.Fatalf("release: %+v, %v", out, err)
	}
	b := client(t, remote, "B", newBD())
	takeOver(t, b, "x-1")
	landedByB(t, b)
	down = false
	if s, err := intent.Sync(bg, a.env, false); err != nil || len(s.LostClaims) != 1 {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	if len(*at) == 0 {
		t.Fatal("sync pushed nothing")
	}
	showsLanding(t, "at sync's push", (*at)[0])
}

// A pending release whose ref is gone (no one holds the bead) is published as
// it stands: it shows the bead as it is.
func TestPushPublishesAPendingReleaseWhoseRefIsGone(t *testing.T) {
	a, bd, down, at, ws := pendingThenTakenOver(t)
	git(t, a.dir, "push", "-q", "origin", ":refs/bops/claims/x-1") // gone elsewhere
	if liveSHA(t, a, "x-1") != "" {
		t.Fatal("ref still there")
	}
	*down = false
	before := bd.count("update x-1")
	if out, err := intent.Release(bg, a.env, "x-2", "scope"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if len(*at) == 0 {
		t.Fatal("nothing pushed")
	}
	if n := (*at)[0]; n.Assignee != "" || !slices.Contains(n.Labels, "bops:hold") {
		t.Errorf("at the push: %+v, want the release as written", n)
	}
	if warned(*ws, "x-1:") || bd.count("update x-1") != before {
		t.Errorf("warnings %q, x-1 written %d times", *ws, bd.count("update x-1")-before)
	}
}

// A hold whose claim display is owed but shown whole needs nothing: no write,
// no warning.
func TestPushLeavesAWholeClaimDisplayAlone(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	var ws []string
	a.env.PushWarn = func(w string) { ws = append(ws, w) }
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	if err := a.store.SetLedgerPending("x-1", true); err != nil {
		t.Fatal(err)
	}
	before := bd.count("update x-1")
	if out, err := intent.Release(bg, a.env, "x-2", "scope"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if bd.count("update x-1") != before || warned(ws, "x-1:") {
		t.Errorf("x-1 written (%d updates) or warned: %q", bd.count("update x-1")-before, ws)
	}
}

// A part-way release whose bead cannot be read fails the push, naming it.
func TestPushFailsWhenAPartReleasesBeadCannotBeRead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	down := false
	failComment, failShow := true, false
	at := shownAtPush(bd, "x-1", &down, func(args []string) error {
		switch {
		case failComment && args[0] == "comments" && args[1] == "add" && args[2] == "x-1":
			return errors.New("dolt: database is locked")
		case args[0] == "comments" && args[1] == "add" && args[2] == "x-2":
			failShow = true // the push check's read of x-1 comes next
		case failShow && args[0] == "show" && args[1] == "x-1":
			return errors.New("dolt: database is locked")
		}
		return nil
	})
	if _, err := intent.Release(bg, a.env, "x-1", "scope"); err == nil {
		t.Fatal("release answered ok")
	}
	failComment = false
	out, err := intent.Release(bg, a.env, "x-2", "scope")
	if err != nil || !out.LedgerPending || !warned(out.Warnings, "x-1: its ledger display could not be read") {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if len(*at) != 0 {
		t.Fatalf("pushed %+v", *at)
	}
}

// A pending release still its own, on a bead another process of this clone
// is working on (its own push under way), needs no write: an unrelated push
// does not wait for that bead's lock, so two processes each pushing while
// holding their own bead's lock never wait on each other.
func TestPushDoesNotWaitOnABusyBeadWhoseReleaseIsItsOwn(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	down := true
	at := shownAtPush(bd, "x-2", &down, nil)
	if out, err := intent.Release(bg, a.env, "x-1", "scope"); err != nil || !out.RefPending {
		t.Fatalf("release x-1: %+v, %v", out, err)
	}
	down = false
	unlock, err := a.store.LockBead("x-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if out, err := intent.Release(bg, a.env, "x-2", "scope"); err != nil || out.Outcome != intent.OutcomeReleased || out.LedgerPending {
		t.Fatalf("release x-2: %+v, %v", out, err)
	}
	if len(*at) == 0 {
		t.Fatal("nothing pushed")
	}
}

// A command on the bead itself (land, holding its lock) pushes with that
// bead's part-way release superseded first, not stopped by its own lock.
func TestLandOnAPartReleasedBeadSupersedesItUnderItsOwnLock(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	down := false
	failComment := true
	at := shownAtPush(bd, "x-1", &down, func(args []string) error {
		if failComment && args[0] == "comments" && args[1] == "add" && args[2] == "x-1" && strings.HasPrefix(args[3], "bops:released") {
			return errors.New("dolt: database is locked")
		}
		return nil
	})
	if _, err := intent.Release(bg, a.env, "x-1", "scope"); err == nil {
		t.Fatal("release answered ok")
	}
	failComment = false
	if _, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: "https://github.com/o/r/pull/1", SHA: "abc1234"}); err != nil {
		t.Fatal(err)
	}
	if len(*at) == 0 {
		t.Fatal("land pushed nothing")
	}
	showsClaim(t, "at land's push", (*at)[0], "tester", "A")
}

// note and land on a bead whose part-way release lost its ref answer lost,
// and supersede the half release before the hold goes: the next push shows
// the new holder's claim.
func TestNoteAndLandOnALostPartReleaseSupersedeIt(t *testing.T) {
	for _, cmd := range []string{"note", "land"} {
		t.Run(cmd, func(t *testing.T) {
			a, _, bd, at, _ := partThenTakenOver(t)
			switch cmd {
			case "note":
				if out, err := intent.Note(bg, a.env, "x-1", "progress"); err != nil || out.Outcome != intent.OutcomeLost {
					t.Fatalf("note: %+v, %v", out, err)
				}
			case "land":
				if out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: "https://github.com/o/r/pull/1", SHA: "abc1234"}); err != nil || out.Outcome != intent.OutcomeLost {
					t.Fatalf("land: %+v, %v", out, err)
				}
			}
			if _, ok := a.store.Entry("x-1"); ok {
				t.Error("lost hold kept")
			}
			showsClaim(t, "after "+cmd, *bd.beads["x-1"], "bob", "B")
			if out, err := intent.Release(bg, a.env, "x-2", "scope"); err != nil || out.Outcome != intent.OutcomeReleased {
				t.Fatalf("release x-2: %+v, %v", out, err)
			}
			if len(*at) == 0 {
				t.Fatal("nothing pushed")
			}
			showsClaim(t, "at the push", (*at)[len(*at)-1], "bob", "B")
		})
	}
}

// A repeat claim of a bead whose part-way release lost its ref supersedes the
// half release before it drops the hold.
func TestRepeatClaimOfALostPartReleaseSupersedesIt(t *testing.T) {
	a, _, bd, _, _ := partThenTakenOver(t)
	if _, err := intent.Claim(bg, a.env, "x-1", false); err != nil {
		t.Fatal(err)
	}
	showsClaim(t, "after the claim", *bd.beads["x-1"], "bob", "B")
}
