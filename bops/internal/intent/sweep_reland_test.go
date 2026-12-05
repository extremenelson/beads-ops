package intent_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// Sweep pulls, closes a merged landing, then pushes; a rejected push pulls
// and tries again. A landing another machine appended between sweep's pull
// and that retry merges in cell by cell under sweep's close, with no
// conflict. So after any retry pull sweep reads each bead it closed again,
// and reopens one landed again to in_progress, keeping the new landing.

const (
	relandRef = "https://github.com/o/r/pull/7"
	relandSHA = "def5678"
)

// appendLanding adds a landed record, as another machine's bops land does.
func appendLanding(t *testing.T, b *bead, ref, sha, run string) {
	t.Helper()
	m := map[string]map[string]any{}
	if err := json.Unmarshal(b.Metadata, &m); err != nil {
		t.Fatal(err)
	}
	landed, _ := m["bops"]["landed"].([]any)
	m["bops"]["landed"] = append(landed, map[string]string{"ref": ref, "sha": sha, "run": run, "at": "t"})
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	b.Metadata = raw
}

// rejectFirstPush rejects bd's first dolt push from now on, as a remote
// another machine pushed to does, and runs merge on the retry pull that
// follows it: what that pull brings in. It returns the index of the first
// call made after it.
func rejectFirstPush(bd *fakeBD, merge func()) int {
	behind, rejected := true, false
	bd.fail = func(args []string) error {
		if behind && args[0] == "dolt" && args[1] == "push" {
			rejected = true
			return errors.New("rejected: non-fast-forward")
		}
		return nil
	}
	bd.onPull = func() {
		if rejected && behind {
			behind = false
			if merge != nil {
				merge()
			}
		}
	}
	return len(bd.calls)
}

func latestLanded(t *testing.T, b *bead) map[string]string {
	t.Helper()
	var m struct {
		Bops struct {
			Landed []map[string]string `json:"landed"`
		} `json:"bops"`
	}
	if err := json.Unmarshal(b.Metadata, &m); err != nil {
		t.Fatal(err)
	}
	l := m.Bops.Landed
	return l[len(l)-1]
}

func hasWarning(ws []string, parts ...string) bool {
	for _, w := range ws {
		ok := true
		for _, p := range parts {
			ok = ok && strings.Contains(w, p)
		}
		if ok {
			return true
		}
	}
	return false
}

func TestSweepReopensABeadLandedAgainDuringItsPush(t *testing.T) {
	a, bd := landed(t)
	rejectFirstPush(bd, func() {
		// Dolt keeps sweep's status=closed and takes the other machine's
		// landed record: different cells, no conflict.
		appendLanding(t, bd.beads["x-1"], relandRef, relandSHA, "B")
	})
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Closed) != 0 || !slices.Equal(out.Pending, []string{"x-1"}) {
		t.Fatalf("closed = %v, pending = %v; want x-1 pending", out.Closed, out.Pending)
	}
	if s := bd.beads["x-1"].Status; s != "in_progress" {
		t.Errorf("status = %s; want in_progress", s)
	}
	if l := latestLanded(t, bd.beads["x-1"]); l["sha"] != relandSHA || l["ref"] != relandRef {
		t.Errorf("latest landed = %v; want the new landing kept", l)
	}
	if !hasWarning(out.Warnings, "x-1", "landed again", relandSHA, relandRef, "reopened it to in_progress") {
		t.Errorf("warnings = %q; want one naming the reopen and the new landing", out.Warnings)
	}
	// sweep took bops:landing off after its close; the reopen puts it back,
	// or a later sweep, finding no landing ref, would never judge it.
	if !slices.Contains(bd.beads["x-1"].Labels, "bops:landing") {
		t.Errorf("labels = %v; want bops:landing back", bd.beads["x-1"].Labels)
	}
	// The reopen is published: a push lands after it.
	if reopen, push := lastIndex(bd.calls, "update x-1 --status in_progress --if-status closed"), lastIndex(bd.calls, "dolt push"); reopen < 0 || push < reopen {
		t.Errorf("calls = %v; want the reopen, then a push", bd.calls)
	}
	// A later sweep judges the new landing: merged, so it closes the bead.
	again, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || !slices.Equal(again.Closed, []string{"x-1"}) || bd.beads["x-1"].Status != "closed" {
		t.Fatalf("second sweep: %+v, %v", again, err)
	}
	if !strings.Contains(strings.Join(bd.calls[lastIndex(bd.calls, "close x-1")], " "), relandRef) {
		t.Errorf("calls = %v; want the close through the new landing", bd.calls)
	}
}

// A reopen leaves bops:landing off a bead a run: label shows held: its
// landing is not released yet, and its release labels it.
func TestSweepReopenLeavesTheLandingLabelOffAHeldBead(t *testing.T) {
	a, bd := landed(t)
	rejectFirstPush(bd, func() {
		appendLanding(t, bd.beads["x-1"], relandRef, relandSHA, "B")
		bd.beads["x-1"].Labels = append(bd.beads["x-1"].Labels, "run:B")
	})
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || !slices.Equal(out.Pending, []string{"x-1"}) || bd.beads["x-1"].Status != "in_progress" {
		t.Fatalf("%+v, %v", out, err)
	}
	if slices.Contains(bd.beads["x-1"].Labels, "bops:landing") {
		t.Errorf("labels = %v; want no bops:landing on a held bead", bd.beads["x-1"].Labels)
	}
	if !hasWarning(out.Warnings, "x-1", "reopened it", "once that run releases it") {
		t.Errorf("warnings = %q; want one saying the hold's release comes first", out.Warnings)
	}
}

// Sweep never waits for a bead: one another bops process on this machine
// holds when the push has pulled is not checked, and a run that named it is
// negative, since it may have landed again.
func TestSweepOnlyBusyBeadAfterAPullIsUnknown(t *testing.T) {
	a, bd := landed(t)
	var unlock func()
	rejectFirstPush(bd, func() {
		appendLanding(t, bd.beads["x-1"], relandRef, relandSHA, "B")
		u, err := openStore(t, a.dir, "A").LockBead("x-1")
		if err != nil {
			t.Fatal(err)
		}
		unlock = u
	})
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	out, err := intent.SweepOnly(bg, a.env, mergedForge{}, false, []string{"x-1"})
	if err != nil || len(out.Closed) != 0 || !slices.Equal(out.Unknown, []string{"x-1"}) || !out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.beads["x-1"].Status != "closed" || bd.count("update x-1 --status in_progress") != 0 {
		t.Errorf("status %s; want no reopen without the bead lock", bd.beads["x-1"].Status)
	}
	if !hasWarning(out.Warnings, "x-1", "could not be checked", "bd show x-1") {
		t.Errorf("warnings = %q", out.Warnings)
	}
}

// Only the bead landed again is reopened; each push that pulls is checked,
// the reopen's own push included.
func TestSweepReopensOnlyTheRelandedBeadsAcrossRounds(t *testing.T) {
	for _, both := range []bool{false, true} {
		remote, bd := bareRemote(t), newBD()
		bd.add("x-1")
		bd.add("x-2")
		a := client(t, remote, "A", bd)
		for _, id := range []string{"x-1", "x-2"} {
			mustClaim(t, a, id)
			landAndFinish(t, a, id)
		}
		round, rejected := 0, false
		bd.fail = func(args []string) error {
			// The first push, and with both the push after x-1's reopen.
			again := round == 1 && both && bd.beads["x-1"].Status == "in_progress"
			if args[0] == "dolt" && args[1] == "push" && !rejected && (round == 0 || again) {
				rejected = true
				return errors.New("rejected: non-fast-forward")
			}
			return nil
		}
		bd.onPull = func() {
			if !rejected {
				return // sweep's own pull
			}
			rejected = false
			round++
			switch round {
			case 1:
				appendLanding(t, bd.beads["x-1"], relandRef, relandSHA, "B")
			case 2: // the reopen's push was rejected too
				appendLanding(t, bd.beads["x-2"], relandRef, relandSHA, "B")
			}
		}
		out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
		if err != nil {
			t.Fatal(err)
		}
		want, closed := []string{"x-1", "x-2"}, []string{}
		if !both {
			want, closed = []string{"x-1"}, []string{"x-2"}
		}
		if !slices.Equal(out.Pending, want) || !slices.Equal(out.Closed, closed) {
			t.Errorf("both=%v: pending %v closed %v; want %v and %v", both, out.Pending, out.Closed, want, closed)
		}
		if bd.beads["x-1"].Status != "in_progress" || (bd.beads["x-2"].Status == "closed") == both {
			t.Errorf("both=%v: x-1 %s, x-2 %s", both, bd.beads["x-1"].Status, bd.beads["x-2"].Status)
		}
		if push, reopen := lastIndex(bd.calls, "dolt push"), lastIndex(bd.calls, "update x-"); push < reopen {
			t.Errorf("both=%v: calls = %v; want a push after the last reopen", both, bd.calls)
		}
	}
}

// A named bead sweep reopened is not the close the person asked for.
func TestSweepOnlyReopenedBeadIsNegative(t *testing.T) {
	a, bd := landed(t)
	rejectFirstPush(bd, func() { appendLanding(t, bd.beads["x-1"], relandRef, relandSHA, "B") })
	out, err := intent.SweepOnly(bg, a.env, mergedForge{}, false, []string{"x-1@" + prSHA})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Negative() || bd.beads["x-1"].Status != "in_progress" {
		t.Fatalf("%+v, status %s; want a negative run and the bead reopened", out, bd.beads["x-1"].Status)
	}
}

// A retry pull that brings in no new landing leaves the close alone.
func TestSweepKeepsTheCloseWhenTheRetryPullBringsNoLanding(t *testing.T) {
	a, bd := landed(t)
	start := rejectFirstPush(bd, nil)
	pushes := bd.count("dolt push")
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || !slices.Equal(out.Closed, []string{"x-1"}) || len(out.Warnings) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.beads["x-1"].Status != "closed" || bd.count("update x-1 --status in_progress") != 0 {
		t.Errorf("status %s, calls %v; want the bead left closed", bd.beads["x-1"].Status, bd.calls[start:])
	}
	if n := bd.count("dolt push") - pushes; n != 2 {
		t.Errorf("calls = %v; want the rejected push and its retry only", bd.calls[start:])
	}
}

// A push that lands first try pulled nothing in, so nothing is read again.
func TestSweepWithoutARetryPullReadsNothingAgain(t *testing.T) {
	a, bd := landed(t)
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || !slices.Equal(out.Closed, []string{"x-1"}) {
		t.Fatalf("%+v, %v", out, err)
	}
	if push, show := lastIndex(bd.calls, "dolt push"), lastIndex(bd.calls, "show"); show > push {
		t.Errorf("calls = %v; want no read after the push", bd.calls)
	}
}

// A bead bd will not reopen stays closed, listed under unknown rather than
// closed, with the command to reopen it.
func TestSweepWarnsWhenItCannotReopen(t *testing.T) {
	a, bd := landed(t)
	rejectFirstPush(bd, func() { appendLanding(t, bd.beads["x-1"], relandRef, relandSHA, "B") })
	reject := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "update" && slices.Contains(args, "--if-status") {
			return errors.New("bd: database is read-only at https://user:hunter2@example.com/db")
		}
		return reject(args)
	}
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Closed) != 0 || !slices.Equal(out.Unknown, []string{"x-1"}) || bd.beads["x-1"].Status != "closed" {
		t.Fatalf("%+v, status %s", out, bd.beads["x-1"].Status)
	}
	if !hasWarning(out.Warnings, "x-1", "could not reopen", "bd update x-1 --status in_progress") {
		t.Errorf("warnings = %q", out.Warnings)
	}
	if strings.Contains(strings.Join(out.Warnings, "\n"), "hunter2") {
		t.Errorf("warnings = %q; want the credential scrubbed", out.Warnings)
	}
}

// A bead that cannot be read again stays closed, listed under unknown, with
// a warning to check it.
func TestSweepWarnsWhenItCannotReadAClosedBeadAgain(t *testing.T) {
	a, bd := landed(t)
	pushed := false
	rejectFirstPush(bd, func() { pushed = true })
	reject := bd.fail
	bd.fail = func(args []string) error {
		if pushed && args[0] == "show" {
			return errors.New("bd: no database")
		}
		return reject(args)
	}
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || len(out.Closed) != 0 || !slices.Equal(out.Unknown, []string{"x-1"}) {
		t.Fatalf("%+v, %v", out, err)
	}
	if !hasWarning(out.Warnings, "x-1", "could not be read again", "bd show x-1") {
		t.Errorf("warnings = %q", out.Warnings)
	}
}

// A bead the merge left in progress already is not reopened, only reported.
func TestSweepLeavesARelandedBeadNoLongerClosed(t *testing.T) {
	a, bd := landed(t)
	start := rejectFirstPush(bd, func() {
		appendLanding(t, bd.beads["x-1"], relandRef, relandSHA, "B")
		bd.beads["x-1"].Status = "blocked"
	})
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || len(out.Closed) != 0 || !slices.Equal(out.Pending, []string{"x-1"}) {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.count("update x-1 --status in_progress") != 0 || bd.beads["x-1"].Status != "blocked" {
		t.Errorf("calls = %v; want no reopen", bd.calls[start:])
	}
	if !hasWarning(out.Warnings, "x-1", "landed again", "blocked now") {
		t.Errorf("warnings = %q", out.Warnings)
	}
}

// A push that never lands still re-checks what its retry pulls merged in:
// the reopen stays on this machine's ledger for bops sync to push.
func TestSweepReopensLocallyWhenThePushFails(t *testing.T) {
	a, bd := landed(t)
	merged := false
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "push" {
			return errors.New("rejected: non-fast-forward")
		}
		return nil
	}
	bd.onPull = func() {
		if !merged && bd.beads["x-1"].Status == "closed" {
			merged = true
			appendLanding(t, bd.beads["x-1"], relandRef, relandSHA, "B")
		}
	}
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err == nil || !strings.Contains(err.Error(), "push failed") {
		t.Fatalf("err = %v; want the push failure", err)
	}
	if bd.beads["x-1"].Status != "in_progress" || !slices.Equal(out.Pending, []string{"x-1"}) || len(out.Closed) != 0 {
		t.Errorf("%+v, status %s", out, bd.beads["x-1"].Status)
	}
}

// The run: label of the landing sweep closed is not a claim: the reopen
// still puts bops:landing back.
func TestSweepReopenIgnoresTheClosedLandingsOwnRunLabel(t *testing.T) {
	a, bd := landed(t)
	rejectFirstPush(bd, func() {
		appendLanding(t, bd.beads["x-1"], relandRef, relandSHA, "B")
		bd.beads["x-1"].Labels = append(bd.beads["x-1"].Labels, "run:"+a.env.Run.ID)
	})
	if _, err := intent.Sweep(bg, a.env, mergedForge{}, false); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(bd.beads["x-1"].Labels, "bops:landing") {
		t.Errorf("labels = %v; want bops:landing back", bd.beads["x-1"].Labels)
	}
}

// A bead moved off closed between the re-read and the reopen is left as it
// is, with no advice to reopen it.
func TestSweepLeavesABeadMovedOffClosedBeforeTheReopen(t *testing.T) {
	a, bd := landed(t)
	rejectFirstPush(bd, func() { appendLanding(t, bd.beads["x-1"], relandRef, relandSHA, "B") })
	reject := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "update" && slices.Contains(args, "--if-status") {
			bd.beads["x-1"].Status = "blocked" // a person, between show and update
			return nil                         // bd's own --if-status check refuses it
		}
		return reject(args)
	}
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || len(out.Closed) != 0 || !slices.Equal(out.Pending, []string{"x-1"}) || bd.beads["x-1"].Status != "blocked" {
		t.Fatalf("%+v, %v, status %s", out, err, bd.beads["x-1"].Status)
	}
	if !hasWarning(out.Warnings, "x-1", "no longer closed") || hasWarning(out.Warnings, "bd update x-1") {
		t.Errorf("warnings = %q", out.Warnings)
	}
}

// A push whose later retry pull stops on a merge conflict re-checks
// nothing: the ledger is mid-merge until a person resolves it.
func TestSweepRechecksNothingOnALedgerConflict(t *testing.T) {
	a, bd := landed(t)
	pulls, pushed := 0, false
	bd.fail = func(args []string) error {
		switch {
		case args[0] == "dolt" && args[1] == "push":
			pushed = true
			return errors.New("rejected: non-fast-forward")
		case args[0] == "dolt" && args[1] == "pull" && pushed:
			pulls++
			if pulls == 2 {
				return errors.New("merge conflicts that require operator resolution")
			}
			appendLanding(t, bd.beads["x-1"], relandRef, relandSHA, "B")
		}
		return nil
	}
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err == nil || !strings.Contains(err.Error(), "operator resolution") {
		t.Fatalf("err = %v; want the conflict", err)
	}
	if bd.count("update x-1 --status in_progress") != 0 || bd.beads["x-1"].Status != "closed" || !slices.Equal(out.Closed, []string{"x-1"}) {
		t.Errorf("%+v, status %s; want no re-check", out, bd.beads["x-1"].Status)
	}
}

// A bead landed again with no merge request (a commit or note: ref) while
// sweep's push retried is listed under needs_lead, not pending, while it is a
// landing: one sweep reopened, or one the merge left in progress labelled
// bops:landing. No merge request will merge it, and a later sweep lists it
// there too. One in progress without the label (claimed again) or in another
// status (blocked, say) is no landing now and stays pending; a merge request
// landing stays pending as before.
func TestSweepRelandedNoMergeRequestLandingNeedsALead(t *testing.T) {
	for _, ref := range []string{"note:rotated-key", "0123456789abcdef0123456789abcdef01234567", relandRef} {
		for _, status := range []string{"closed", "in_progress+label", "in_progress", "blocked"} {
			a, bd := landed(t)
			rejectFirstPush(bd, func() {
				appendLanding(t, bd.beads["x-1"], ref, relandSHA, "B")
				switch status {
				case "in_progress+label":
					bd.beads["x-1"].Status = "in_progress"
					bd.beads["x-1"].Labels = append(bd.beads["x-1"].Labels, "bops:landing")
				case "in_progress", "blocked":
					bd.beads["x-1"].Status = status
				}
			})
			out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
			if err != nil || len(out.Closed) != 0 {
				t.Fatalf("%s %s: %+v, %v", ref, status, out, err)
			}
			lead := ref != relandRef && (status == "closed" || status == "in_progress+label")
			want, other := out.Pending, out.NeedsLead
			if lead {
				want, other = out.NeedsLead, out.Pending
			}
			if !slices.Equal(want, []string{"x-1"}) || len(other) != 0 {
				t.Errorf("%s %s: pending %v, needs_lead %v", ref, status, out.Pending, out.NeedsLead)
			}
			if lead && !hasWarning(out.Warnings, "x-1 landed with no merge request", "a lead closes it with bd close") {
				t.Errorf("%s %s: warnings %q lack the lead's close", ref, status, out.Warnings)
			}
			if reopens := bd.count("update x-1 --status in_progress"); (reopens == 1) != (status == "closed") {
				t.Errorf("%s %s: %d reopens", ref, status, reopens)
			}
			if !lead {
				continue
			}
			again, err := intent.Sweep(bg, a.env, mergedForge{}, true)
			if err != nil || !slices.Equal(again.NeedsLead, []string{"x-1"}) || len(again.Pending) != 0 {
				t.Fatalf("%s %s: second sweep: %+v, %v", ref, status, again, err)
			}
		}
	}
}

// A bead held again by another run when sweep reopens it (its run: label
// shows the claim, so bops:landing is not put back) is being worked on: with
// a no merge request landing it is listed under pending, not needs_lead.
func TestSweepReopenedHeldNoMergeRequestLandingIsPending(t *testing.T) {
	a, bd := landed(t)
	rejectFirstPush(bd, func() {
		appendLanding(t, bd.beads["x-1"], "note:rotated-key", relandSHA, "B")
		bd.beads["x-1"].Labels = append(bd.beads["x-1"].Labels, "run:B")
	})
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || !slices.Equal(out.Pending, []string{"x-1"}) || len(out.NeedsLead) != 0 || bd.beads["x-1"].Status != "in_progress" {
		t.Fatalf("%+v, %v, status %s", out, err, bd.beads["x-1"].Status)
	}
}
