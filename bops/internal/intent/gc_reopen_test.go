package intent_test

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// reopenWorld adds to gcWorld landing refs of beads released done and then
// left neither closed nor in progress:
//
//	x-reopen    done release shown, then closed by hand and reopened
//	            without bops:landing                          delete (reopened)
//	x-blocked   the same, then parked blocked                 delete (reopened)
//	x-labelled  reopened, bops:landing still on it            delete (landed),
//	            bops:landing taken off
//	x-unshown   no bops:released by the ref's run on it       kept: maybe pending
func reopenWorld(t *testing.T) (a, g *rig, bd *fakeBD) {
	t.Helper()
	a, _, g, bd = gcWorld(t)
	for _, id := range []string{"x-reopen", "x-blocked", "x-labelled", "x-unshown"} {
		bd.add(id)
		mustClaim(t, a, id)
		markLanded(bd.beads[id])
		if out, err := intent.Release(bg, a.env, id, "done"); err != nil || out.Outcome != intent.OutcomeReleased {
			t.Fatalf("release done %s: %+v, %v", id, out, err)
		}
		n := bd.beads[id]
		n.Status = "open" // bd close, then bd reopen
		if id != "x-labelled" {
			n.Labels = slices.DeleteFunc(n.Labels, func(l string) bool { return l == "bops:landing" })
		}
	}
	for _, n := range bd.beads {
		for len(n.CommentTimes) < len(n.Comments) { // bd stamps each comment
			n.CommentTimes = append(n.CommentTimes, time.Now().UTC())
		}
	}
	bd.beads["x-blocked"].Status = "blocked"
	bd.beads["x-unshown"].Comments = nil
	return a, g, bd
}

func TestGCDeletesTheLandingRefOfABeadReopenedAfterAHandClose(t *testing.T) {
	a, g, bd := reopenWorld(t)
	prev, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	why := map[string]string{}
	for _, x := range prev.WouldDelete {
		why[x.ID] = x.Why
	}
	if why["x-reopen"] != intent.GCReopened || why["x-blocked"] != intent.GCReopened || why["x-labelled"] != intent.GCLanded || why["x-unshown"] != "" {
		t.Fatalf("would_delete = %+v", prev.WouldDelete)
	}
	kept := map[string]string{}
	for _, x := range prev.Kept {
		kept[x.ID] = x.Detail
	}
	if !strings.Contains(kept["x-unshown"], "ledger write may be pending") {
		t.Errorf("x-unshown kept = %q: %+v", kept["x-unshown"], prev.Kept)
	}
	for _, id := range []string{"x-reopen", "x-blocked"} {
		if liveSHA(t, a, id) == "" {
			t.Fatalf("the preview deleted %s's ref", id)
		}
	}
	bd.calls = nil
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-reopen", "x-blocked"}})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Deleted) != "x-blocked,x-reopen" || out.Negative() {
		t.Fatalf("%+v", out)
	}
	for _, id := range []string{"x-reopen", "x-blocked"} {
		if liveSHA(t, a, id) != "" {
			t.Errorf("%s's ref survived gc", id)
		}
		if bd.wrote(id) {
			t.Errorf("gc wrote the ledger: %v", bd.calls)
		}
	}
	all, err := intent.GC(bg, g.env, intent.GCOpts{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"x-unshown", "x-landing"} {
		if liveSHA(t, a, id) == "" {
			t.Errorf("gc deleted %s's ref: %+v", id, all)
		}
	}
	if liveSHA(t, a, "x-labelled") != "" || slices.Contains(bd.beads["x-labelled"].Labels, "bops:landing") {
		t.Errorf("x-labelled kept its ref or bops:landing: %+v", all)
	}
	if !strings.Contains(gcIDs(all.Kept), "x-unshown") {
		t.Errorf("kept = %+v", all.Kept)
	}
}

// The real run re-reads the bead under its lock: a landing in progress again
// since the preview (resumed) is sweep's, and kept.
func TestGCReChecksAReopenedBeadUnderTheLock(t *testing.T) {
	a, g, bd := reopenWorld(t)
	shows := 0
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "show" && args[1] == "x-reopen" {
			if shows++; shows == 2 {
				n := bd.beads["x-reopen"]
				n.Status, n.Labels = "in_progress", append(n.Labels, "bops:landing")
			}
		}
		return prev(args)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-reopen"}})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Kept) != "x-reopen" || len(out.Deleted) != 0 || !out.Negative() {
		t.Fatalf("%+v", out)
	}
	if liveSHA(t, a, "x-reopen") == "" {
		t.Error("gc deleted a live landing's ref")
	}
}

// Comments that cannot be read leave the ref, listed under failed, in the
// preview and, read again under the lock, in the real run.
func TestGCKeepsAReopenedBeadsRefWhenItsCommentsCannotBeRead(t *testing.T) {
	for _, underLock := range []bool{false, true} {
		a, g, bd := reopenWorld(t)
		reads := 0
		prev := bd.fail
		bd.fail = func(args []string) error {
			if args[0] == "comments" && args[1] == "x-reopen" {
				if reads++; !underLock || reads == 2 {
					return errors.New("bd comments: database locked")
				}
			}
			return prev(args)
		}
		out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-reopen"}})
		if gcIDs(out.Failed) != "x-reopen" || len(out.Deleted) != 0 || !out.Negative() {
			t.Fatalf("underLock=%v: %+v, %v", underLock, out, err)
		}
		if underLock && err == nil {
			t.Errorf("a failed re-read under the lock is no error")
		}
		if liveSHA(t, a, "x-reopen") == "" {
			t.Errorf("underLock=%v: gc deleted the ref", underLock)
		}
	}
}

// A done release by the ref's run older than the ref is an earlier landing's
// (the run resumed and landed again, its ledger write pending): it does not
// show this landing, so the ref is kept.
func TestGCKeepsAReopenedBeadsRefWhoseDoneReleaseIsOlderThanIt(t *testing.T) {
	a, g, bd := reopenWorld(t)
	n := bd.beads["x-reopen"]
	for k := range n.CommentTimes {
		n.CommentTimes[k] = time.Now().UTC().Add(-2 * time.Hour)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-reopen"}})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Kept) != "x-reopen" || len(out.Deleted) != 0 || !strings.Contains(out.Kept[0].Detail, "since the ref was written") {
		t.Fatalf("%+v", out)
	}
	if liveSHA(t, a, "x-reopen") == "" {
		t.Error("gc deleted a landing an old done release vouched for")
	}
}

// A ref judged closed that the re-check under the lock finds reopened is
// deleted, and reported, as reopened.
func TestGCReportsAClosedRefReopenedSinceAsReopened(t *testing.T) {
	_, g, bd := reopenWorld(t)
	n := bd.beads["x-reopen"]
	n.Status, n.Updated = "closed", time.Now().UTC().Add(time.Hour) // closed after the landing
	shows := 0
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "show" && args[1] == "x-reopen" {
			if shows++; shows == 2 {
				n.Status = "open"
			}
		}
		return prev(args)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-reopen"}})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Deleted) != "x-reopen" || out.Deleted[0].Why != intent.GCReopened {
		t.Fatalf("%+v", out)
	}
}

// Only the ref's own run's done release shows its landing: another run's, or
// a release for another reason, keeps the ref.
func TestGCKeepsAReopenedBeadsRefWithNoDoneReleaseByItsRun(t *testing.T) {
	for _, id := range []string{"x-reopen", "x-blocked"} {
		for _, swap := range [][2]string{{"run=A ", "run=OTHER "}, {"reason=done", "reason=abandoned"}} {
			a, g, bd := reopenWorld(t)
			n := bd.beads[id]
			for k := range n.Comments {
				n.Comments[k] = strings.Replace(n.Comments[k], swap[0], swap[1], 1)
			}
			out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{id}})
			if err != nil || gcIDs(out.Kept) != id || len(out.Deleted) != 0 || !strings.Contains(out.Kept[0].Detail, "ledger write may be pending") {
				t.Fatalf("%s %v: %+v, %v", id, swap, out, err)
			}
			if liveSHA(t, a, id) == "" {
				t.Errorf("%s %v: gc deleted the ref", id, swap)
			}
		}
	}
}

// stripOp drops op= from each bops:released comment of n, as a hand-typed
// comment, or one by a bops before op ids, reads.
func stripOp(n *bead) {
	for k, c := range n.Comments {
		if strings.HasPrefix(c, "bops:released ") {
			n.Comments[k] = regexp.MustCompile(` op=\S+`).ReplaceAllString(c, "")
		}
	}
}

// A done release comment without op= (hand-typed, or by a bops before op ids)
// does not show the landing, as for gcLastDone: a reopened or parked bead's
// ref is kept, and a labelled one's bops:landing stays.
func TestGCKeepsAReopenedBeadsRefWhoseDoneReleaseHasNoOp(t *testing.T) {
	for _, tc := range [][2]string{{"x-reopen", ""}, {"x-blocked", ""}, {"x-labelled", ""}, {"x-labelled", "blocked"}, {"x-labelled", "deferred"}} {
		id := tc[0]
		a, g, bd := reopenWorld(t)
		if tc[1] != "" {
			bd.beads[id].Status = tc[1] // parked with the label on it
		}
		stripOp(bd.beads[id])
		bd.calls = nil // the setup's release wrote it
		out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{id}})
		if err != nil || gcIDs(out.Kept) != id || len(out.Deleted) != 0 || !strings.Contains(out.Kept[0].Detail, "before op ids") {
			t.Fatalf("%v: %+v, %v", tc, out, err)
		}
		if liveSHA(t, a, id) == "" || bd.wrote(id) || (id == "x-labelled" && !slices.Contains(bd.beads[id].Labels, "bops:landing")) {
			t.Errorf("%v: gc deleted the ref or wrote the bead", tc)
		}
	}
}

// The comments are read again under the lock: a done release gone since the
// preview read keeps the ref.
func TestGCReChecksAReopenedBeadsCommentsUnderTheLock(t *testing.T) {
	a, g, bd := reopenWorld(t)
	reads := 0
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "comments" && args[1] == "x-reopen" {
			if reads++; reads == 2 {
				bd.beads["x-reopen"].Comments = nil
			}
		}
		return prev(args)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"x-reopen"}})
	if err != nil || gcIDs(out.Kept) != "x-reopen" || len(out.Deleted) != 0 || reads != 2 {
		t.Fatalf("reads=%d: %+v, %v", reads, out, err)
	}
	if liveSHA(t, a, "x-reopen") == "" {
		t.Error("gc deleted the ref")
	}
}
