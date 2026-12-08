package intent_test

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// landedWorld adds to gcWorld beads released done by A, their display
// (bops:landing and the bops:released reason=done comment) on the ledger,
// and then taken out of progress without sweep taking the label off:
//
//	y-reopen   closed by hand and reopened, bops:landing still on it,
//	           landing ref                            delete (landed) + label
//	y-swept    another machine's sweep closed it and deleted its ref, then
//	           this clone's display, pushed late, merged bops:landing back
//	           in: no ref                              label only (landed)
//	y-handed   its display pushed first, then a hand close from another
//	           clone merged under it: landing ref     delete (closed) + label
//
// x-landing, in progress with bops:landing and its landing ref, is sweep's.
func landedWorld(t *testing.T) (a, g *rig, bd *fakeBD) {
	t.Helper()
	a, _, g, bd = gcWorld(t)
	for _, id := range []string{"y-reopen", "y-swept", "y-handed"} {
		bd.add(id)
		if id == "y-handed" { // landed half an hour before the hand close, as x-landed
			a.env.Lock.Now = func() time.Time { return time.Now().UTC().Add(-30 * time.Minute) }
		}
		mustClaim(t, a, id)
		markLanded(bd.beads[id])
		if out, err := intent.Release(bg, a.env, id, "done"); err != nil || out.Outcome != intent.OutcomeReleased {
			t.Fatalf("release done %s: %+v, %v", id, out, err)
		}
		if !slices.Contains(bd.beads[id].Labels, "bops:landing") {
			t.Fatalf("%s: the done display wrote no bops:landing: %v", id, bd.beads[id].Labels)
		}
		a.env.Lock.Now = nil
	}
	for _, n := range bd.beads {
		for len(n.CommentTimes) < len(n.Comments) { // bd stamps each comment
			n.CommentTimes = append(n.CommentTimes, time.Now().UTC())
		}
	}
	bd.beads["y-reopen"].Status = "open" // bd close, then bd reopen
	// The other machine's sweep: ref deleted, bead closed, label off; then
	// the display's merge puts bops:landing back on the closed bead.
	if sha := liveSHA(t, a, "y-swept"); sha == "" {
		t.Fatal("y-swept has no landing ref")
	} else if res, err := a.env.Lock.Delete(bg, "y-swept", sha); err != nil || res == nil {
		t.Fatalf("delete y-swept's ref: %+v, %v", res, err)
	}
	bd.beads["y-swept"].Status = "closed"
	n := bd.beads["y-handed"]
	n.Status, n.Updated = "closed", time.Now().UTC().Add(time.Minute) // the hand close lands after the display
	bd.calls = nil
	return a, g, bd
}

func gcByID(gs []intent.GCRef) map[string]intent.GCRef {
	m := map[string]intent.GCRef{}
	for _, x := range gs {
		m[x.ID] = x
	}
	return m
}

func hasLanding(bd *fakeBD, id string) bool {
	return slices.Contains(bd.beads[id].Labels, "bops:landing")
}

// A done release's bops:landing left on a bead that is no longer in progress
// is listed by the preview, which writes nothing, and taken off by the real
// run with the landing ref, if any; the ledger is pushed once. A landing in
// progress is left for sweep.
func TestGCTakesBopsLandingOffBeadsNoLongerInProgress(t *testing.T) {
	a, g, bd := landedWorld(t)
	bd.calls = nil
	prev, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	would := gcByID(prev.WouldDelete)
	for id, want := range map[string]struct{ why, state string }{
		"y-reopen": {intent.GCLanded, "landing"},
		"y-swept":  {intent.GCLanded, ""},
		"y-handed": {intent.GCClosed, "landing"},
	} {
		x, ok := would[id]
		if !ok || x.Why != want.why || x.State != want.state || x.Label != "bops:landing" || x.Only != id {
			t.Errorf("%s: would_delete entry %+v, want why %s, state %q, label bops:landing", id, x, want.why, want.state)
		}
		if x.Run != "A" {
			t.Errorf("%s: run %q, want A", id, x.Run)
		}
	}
	if _, ok := would["x-landing"]; ok {
		t.Errorf("an in-progress landing was listed: %+v", prev.WouldDelete)
	}
	for _, id := range []string{"y-reopen", "y-swept", "y-handed", "x-landing"} {
		if bd.wrote(id) || !hasLanding(bd, id) {
			t.Errorf("the preview wrote %s: %v", id, bd.calls)
		}
	}
	if bd.count("dolt push") != 0 {
		t.Errorf("the preview pushed the ledger: %v", bd.calls)
	}

	bd.calls = nil
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"y-reopen", "y-swept", "y-handed"}})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Deleted) != "y-handed,y-reopen,y-swept" || out.Negative() {
		t.Fatalf("%+v", out)
	}
	for _, x := range out.Deleted {
		if x.Label != "bops:landing" {
			t.Errorf("%s: deleted entry without its label: %+v", x.ID, x)
		}
	}
	for _, id := range []string{"y-reopen", "y-swept", "y-handed"} {
		if hasLanding(bd, id) {
			t.Errorf("%s kept bops:landing", id)
		}
		if liveSHA(t, a, id) != "" {
			t.Errorf("%s kept its landing ref", id)
		}
	}
	if bd.beads["y-reopen"].Status != "open" || bd.beads["y-swept"].Status != "closed" {
		t.Error("gc changed a bead's status")
	}
	if n := bd.count("dolt push"); n != 1 {
		t.Errorf("ledger pushed %d times, want once: %v", n, bd.calls)
	}

	all, err := intent.GC(bg, g.env, intent.GCOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if liveSHA(t, a, "x-landing") == "" || !hasLanding(bd, "x-landing") {
		t.Errorf("gc touched an in-progress landing: %+v", all)
	}
}

// A bead closed by hand and reopened, bops:landing still on it, with no done
// release by its ref's run since the ref was written keeps both: its
// landing's ledger write may be pending.
func TestGCKeepsALabelledReopenedBeadWithNoDoneReleaseByItsRun(t *testing.T) {
	for _, status := range []string{"", "blocked", "deferred"} {
		a, g, bd := landedWorld(t)
		n := bd.beads["y-reopen"]
		if status != "" {
			n.Status = status // parked with the label on it
		}
		for k := range n.Comments {
			n.Comments[k] = strings.Replace(n.Comments[k], "run=A ", "run=OTHER ", 1)
		}
		out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"y-reopen"}})
		if err != nil || gcIDs(out.Kept) != "y-reopen" || len(out.Deleted) != 0 || !strings.Contains(out.Kept[0].Detail, "ledger write may be pending") {
			t.Fatalf("%q: %+v, %v", status, out, err)
		}
		if liveSHA(t, a, "y-reopen") == "" || !hasLanding(bd, "y-reopen") || bd.wrote("y-reopen") {
			t.Errorf("%q: gc deleted the ref or took the label off", status)
		}
	}
}

// A closed bead's landing ref goes as before, but its bops:landing stays when
// no done release by the ref's run shows the label is that landing's.
func TestGCLeavesBopsLandingOnAClosedBeadWithNoDoneReleaseByItsRun(t *testing.T) {
	a, g, bd := landedWorld(t)
	n := bd.beads["y-handed"]
	for k := range n.Comments {
		n.Comments[k] = strings.Replace(n.Comments[k], "reason=done", "reason=abandoned", 1)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"y-handed"}})
	if err != nil || gcIDs(out.Deleted) != "y-handed" || out.Deleted[0].Label != "" || !strings.Contains(out.Deleted[0].Detail, "bops:landing stays") {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "y-handed") != "" || !hasLanding(bd, "y-handed") || bd.count("dolt push") != 0 {
		t.Errorf("ref kept, or label taken off, or ledger pushed: %v", bd.calls)
	}
}

// A bead with bops:landing and no ref whose last bops release is not a done
// one is listed under kept, and its label left; named, the real run is
// negative.
func TestGCKeepsBopsLandingWhenTheLastReleaseIsNotDone(t *testing.T) {
	_, g, bd := landedWorld(t)
	n := bd.beads["y-swept"]
	n.Comments = append(n.Comments, "bops:released run=A reason=human op=01M8Z0VPTGYXX7GJRK95AMGAK1")
	n.CommentTimes = append(n.CommentTimes, time.Now().UTC())
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"y-swept"}})
	if err != nil || gcIDs(out.Kept) != "y-swept" || !out.Negative() || !strings.Contains(out.Kept[0].Detail, "not --reason done") {
		t.Fatalf("%+v, %v", out, err)
	}
	if !hasLanding(bd, "y-swept") || bd.wrote("y-swept") {
		t.Error("gc took the label off")
	}
}

// The real run re-checks under the bead lock: a claim ref written since, the
// bead back in progress, or the label gone keeps it; unreadable comments list
// it under failed with an error.
func TestGCReChecksALabelOnlyBeadUnderTheLock(t *testing.T) {
	for _, change := range []string{"ref", "in_progress", "unlabelled", "comments"} {
		a, g, bd := landedWorld(t)
		comments, shows := 0, 0
		prev := bd.fail
		bd.fail = func(args []string) error {
			if args[0] == "show" && args[1] == "y-swept" {
				if shows++; shows == 1 { // the re-read under the lock
					switch change {
					case "in_progress":
						bd.beads["y-swept"].Status = "in_progress"
					case "unlabelled":
						n := bd.beads["y-swept"]
						n.Labels = slices.DeleteFunc(n.Labels, func(l string) bool { return l == "bops:landing" })
					}
				}
			}
			if args[0] == "comments" && args[1] == "y-swept" {
				if comments++; comments == 2 {
					switch change {
					case "comments":
						return errors.New("bd comments: database locked")
					}
				}
			}
			return prev(args)
		}
		if change == "ref" {
			// Another clone writes a claim ref for the bead between the
			// first read and the re-check under the lock.
			bd.fail = func(args []string) error {
				if args[0] == "comments" && args[1] == "y-swept" {
					if comments++; comments == 2 {
						if _, err := a.env.Lock.Acquire(bg, "y-swept"); err != nil {
							t.Fatalf("acquire: %v", err)
						}
					}
				}
				return prev(args)
			}
		}
		out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"y-swept"}})
		switch change {
		case "comments":
			if err == nil || gcIDs(out.Failed) != "y-swept" || !out.Negative() {
				t.Errorf("%s: %+v, %v", change, out, err)
			}
		case "in_progress", "unlabelled":
			// The bead re-read under the lock is no longer one gc touches.
			if err != nil || gcIDs(out.Kept) != "y-swept" || !out.Negative() {
				t.Errorf("%s: %+v, %v", change, out, err)
			}
		case "ref":
			if err != nil || gcIDs(out.Kept) != "y-swept" || !strings.Contains(out.Kept[0].Detail, "claim ref") {
				t.Errorf("%s: %+v, %v", change, out, err)
			}
		}
		if len(out.Deleted) != 0 || bd.count("label remove y-swept") != 0 || bd.count("dolt push") != 0 {
			t.Errorf("%s: gc took the label off: %+v, %v", change, out, bd.calls)
		}
	}
}

// A label remove that fails after the ref is deleted lists the bead under
// failed, with an error; the next gc finds the label with no ref and takes it
// off.
func TestGCLabelRemoveFailureIsRetriedByTheNextRun(t *testing.T) {
	a, g, bd := landedWorld(t)
	prev := bd.fail
	fail := true
	bd.fail = func(args []string) error {
		if fail && args[0] == "label" && args[1] == "remove" && args[2] == "y-handed" {
			return errors.New("bd label: database locked")
		}
		return prev(args)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"y-handed"}})
	if err == nil || gcIDs(out.Failed) != "y-handed" || !strings.Contains(out.Failed[0].Detail, "bops:landing stayed") {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "y-handed") != "" || !hasLanding(bd, "y-handed") {
		t.Fatal("want the ref deleted and the label left")
	}
	fail = false
	again, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"y-handed"}})
	if err != nil || gcIDs(again.Deleted) != "y-handed" || again.Deleted[0].State != "" || hasLanding(bd, "y-handed") {
		t.Fatalf("%+v, %v", again, err)
	}
}

// A ledger push that fails after the label came off is the run's error, for
// bops sync to publish.
func TestGCReportsAFailedLedgerPushAfterTakingTheLabelOff(t *testing.T) {
	_, g, bd := landedWorld(t)
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "push" {
			return errors.New("dolt push: remote unreachable")
		}
		return prev(args)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"y-swept"}})
	if err == nil || !strings.Contains(err.Error(), "bops sync pushes it") || gcIDs(out.Deleted) != "y-swept" {
		t.Fatalf("%+v, %v", out, err)
	}
}

// A landing a person parked (blocked or deferred) is no sweep's either: its
// ref and bops:landing go once its run's done release shows.
func TestGCCleansAParkedLanding(t *testing.T) {
	for _, status := range []string{"blocked", "deferred"} {
		a, g, bd := landedWorld(t)
		bd.beads["y-reopen"].Status = status
		out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"y-reopen"}})
		if err != nil || gcIDs(out.Deleted) != "y-reopen" || out.Deleted[0].Why != intent.GCLanded || out.Deleted[0].Label != "bops:landing" {
			t.Fatalf("%s: %+v, %v", status, out, err)
		}
		if liveSHA(t, a, "y-reopen") != "" || hasLanding(bd, "y-reopen") || bd.beads["y-reopen"].Status != status {
			t.Errorf("%s: ref or label left, or status changed", status)
		}
	}
}

// A closed bead's landing ref whose run shows no done release still loses
// bops:landing in the same run when the bead's last release is a done one
// (another run's), as the no-ref rule would take it off at the next gc.
func TestGCTakesBopsLandingOffAClosedBeadByItsLastDoneRelease(t *testing.T) {
	_, g, bd := landedWorld(t)
	n := bd.beads["y-handed"]
	for k := range n.Comments {
		n.Comments[k] = strings.Replace(n.Comments[k], "run=A ", "run=OTHER ", 1)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"y-handed"}})
	if err != nil || gcIDs(out.Deleted) != "y-handed" || out.Deleted[0].Label != "bops:landing" || hasLanding(bd, "y-handed") {
		t.Fatalf("%+v, %v", out, err)
	}
}

// A closed bead's done release without op= does not show its landing: the
// ref goes, as for any closed bead, and bops:landing stays.
func TestGCLeavesBopsLandingOnAClosedBeadWhoseDoneReleaseHasNoOp(t *testing.T) {
	a, g, bd := landedWorld(t)
	stripOp(bd.beads["y-handed"])
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"y-handed"}})
	if err != nil || gcIDs(out.Deleted) != "y-handed" || out.Deleted[0].Label != "" || !strings.Contains(out.Deleted[0].Detail, "bops:landing stays") {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "y-handed") != "" || !hasLanding(bd, "y-handed") {
		t.Error("ref kept, or label taken off")
	}
}

// Comments that cannot be read do not hold up a closed bead's ref: it goes,
// and bops:landing stays, saying why.
func TestGCDeletesAClosedBeadsRefWhenItsCommentsCannotBeRead(t *testing.T) {
	a, g, bd := landedWorld(t)
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "comments" && args[1] == "y-handed" {
			return errors.New("bd comments: database locked")
		}
		return prev(args)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"y-handed"}})
	if err != nil || gcIDs(out.Deleted) != "y-handed" || out.Deleted[0].Label != "" || !strings.Contains(out.Deleted[0].Detail, "could not be read") {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "y-handed") != "" || !hasLanding(bd, "y-handed") {
		t.Error("want the ref deleted and the label left")
	}
}

// The last release is the newest by created_at, not by list order: a done
// release listed after a newer human one does not take the label off.
func TestGCJudgesTheLastReleaseByTime(t *testing.T) {
	_, g, bd := landedWorld(t)
	n := bd.beads["y-swept"]
	// Listed first, but newer than the done release.
	n.Comments = append([]string{"bops:released run=A reason=human op=01M8Z0VPTGYXX7GJRK95AMGAK1"}, n.Comments...)
	n.CommentTimes = append([]time.Time{time.Now().UTC().Add(time.Hour)}, n.CommentTimes...)
	out, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: true, Only: []string{"y-swept"}})
	if err != nil || gcIDs(out.Kept) != "y-swept" || len(out.WouldDelete) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
}

// A listing of the labelled beads that fails is a warning: the refs are
// judged and deleted all the same, and no label comes off.
func TestGCLabelListingFailureIsAWarning(t *testing.T) {
	a, g, bd := landedWorld(t)
	prev := bd.fail
	bd.fail = func(args []string) error {
		if args[0] == "list" && slices.Contains(args, "--label") {
			return errors.New("bd list: database locked")
		}
		return prev(args)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{Only: []string{"y-reopen", "y-swept"}})
	if err != nil || gcIDs(out.Deleted) != "y-reopen" || !hasLanding(bd, "y-swept") ||
		!slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "could not be listed") }) {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "y-reopen") != "" {
		t.Error("y-reopen's ref survived")
	}
	// A bead --only names with no ref is not judged, so it is failed, not
	// passed over as nothing to do.
	if gcIDs(out.Failed) != "y-swept" || !out.Negative() {
		t.Errorf("failed = %+v", out.Failed)
	}
}

// A bead with bops:landing and no ref that a hold of this clone names is
// that hold's to finish: kept, and a named real run is negative.
func TestGCKeepsALabelOnlyBeadThisCloneHolds(t *testing.T) {
	a, _, bd := landedWorld(t)
	bd.add("y-held")
	mustClaim(t, a, "y-held")
	n := bd.beads["y-held"]
	n.Status, n.Labels = "closed", append(n.Labels, "bops:landing")
	n.Comments = append(n.Comments, "bops:released run=A reason=done op=01M8Z0VPTGYXX7GJRK95AMGAK2")
	n.CommentTimes = append(n.CommentTimes, time.Now().UTC())
	git(t, a.dir, "push", "-q", "origin", ":refs/bops/claims/y-held") // the ref gone, the hold left
	out, err := intent.GC(bg, a.env, intent.GCOpts{Only: []string{"y-held"}})
	if err != nil || gcIDs(out.Kept) != "y-held" || !strings.Contains(out.Kept[0].Detail, "held by run A") || !out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	if !hasLanding(bd, "y-held") {
		t.Error("gc took the label off a bead this clone holds")
	}
}
