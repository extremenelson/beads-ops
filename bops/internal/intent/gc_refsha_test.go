package intent_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// gcBadRefs pushes claim refs whose names a shell would act on, at the sha of
// x-closed's ref, which a valid ref shares, and one more at x-orphan's.
func gcBadRefs(t *testing.T, a, c *rig) (shared, alone string, names []string) {
	t.Helper()
	shared, alone = liveSHA(t, a, "x-closed"), liveSHA(t, c, "x-orphan")
	names = []string{"x;touch${IFS}pwned", "x$(id)`id`|(y)'z'&"}
	for _, n := range names {
		git(t, a.dir, "push", "-q", "origin", shared+":refs/bops/claims/"+n)
	}
	git(t, c.dir, "push", "-q", "origin", alone+":refs/bops/claims/-x-1")
	return shared, alone, names
}

// gc --ref-sha deletes the claim refs whose name is not a valid bead id at
// that sha, and only those: never a valid ref at the same sha, never by a
// name passed to bd, the forge or a shell. A preview lists them under
// would_delete with the sha that names them; invalid_ids lists each such ref
// with its sha, so a person never types the name.
func TestGCRefSHADeletesOnlyInvalidRefsAtThatSHA(t *testing.T) {
	a, c, g, bd := gcWorld(t)
	shared, alone, names := gcBadRefs(t, a, c)
	plain, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	shaOf := map[string]string{}
	for _, x := range plain.InvalidIDs {
		shaOf[x.ID] = x.SHA
	}
	for _, n := range names {
		if shaOf[lock.ShowID(n)] != shared {
			t.Errorf("%q: invalid_ids sha %q, want %s: %+v", n, shaOf[lock.ShowID(n)], shared, plain.InvalidIDs)
		}
	}
	bd.calls = nil
	pre, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: true, RefSHAs: []string{shared}})
	if err != nil {
		t.Fatal(err)
	}
	if got := gcIDs(pre.WouldDelete); got != strings.Join(sortedCopy(shown(names)), ",") {
		t.Fatalf("would_delete %q, want %v: %+v", got, names, pre)
	}
	for _, x := range pre.WouldDelete {
		if x.SHA != shared || x.Why != intent.GCInvalid || x.Only != "" {
			t.Errorf("entry %+v", x)
		}
	}
	if b, _ := json.Marshal(pre); strings.Contains(string(b), "$(id)") || strings.Contains(string(b), "x;touch") {
		t.Errorf("the JSON result carries a raw ref name: %s", b)
	}
	if len(pre.Kept)+len(pre.Failed)+len(pre.Skipped)+len(pre.Deleted) != 0 || pre.Negative() || len(bd.calls) != 0 {
		t.Errorf("preview judged more than the named refs, or read the ledger: %+v, bd %v", pre, bd.calls)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{RefSHAs: []string{shared}})
	if err != nil {
		t.Fatal(err)
	}
	if gcIDs(out.Deleted) != gcIDs(pre.WouldDelete) || out.Negative() || len(bd.calls) != 0 {
		t.Fatalf("deleted %q: %+v, bd %v", gcIDs(out.Deleted), out, bd.calls)
	}
	left := git(t, a.dir, "ls-remote", "origin", "refs/bops/claims/*")
	for _, n := range names {
		if strings.Contains(left, "refs/bops/claims/"+n+"\n") || strings.HasSuffix(left, "refs/bops/claims/"+n) {
			t.Errorf("%q left on the remote", n)
		}
	}
	for _, id := range []string{"x-closed", "-x-1"} {
		if !strings.Contains(left, "refs/bops/claims/"+id) {
			t.Errorf("%s deleted: --ref-sha touched a ref it did not name", id)
		}
	}
	if len(out.InvalidIDs) != 1 || out.InvalidIDs[0].ID != lock.ShowID("-x-1") || out.InvalidIDs[0].SHA != alone || out.InvalidIDsTotal != 1 {
		t.Errorf("invalid_ids after the delete: %+v (%d)", out.InvalidIDs, out.InvalidIDsTotal)
	}
	// A rerun finds nothing at the sha: a warning, as after a run cut short.
	again, err := intent.GC(bg, g.env, intent.GCOpts{RefSHAs: []string{shared}})
	if err != nil || again.Negative() || len(again.Deleted) != 0 ||
		!slices.ContainsFunc(again.Warnings, func(w string) bool { return strings.Contains(w, shared+": no claim ref") }) {
		t.Errorf("rerun: %+v, %v", again, err)
	}
}

// A sha naming only a valid bead's ref deletes nothing, with a warning
// naming it: --only and gc's judgement are that ref's. A sha that is not a
// full lowercase object name, or --ref-sha beside --only, is refused before
// anything is read.
func TestGCRefSHARefusesValidRefsAndBadSelectors(t *testing.T) {
	a, _, g, _ := gcWorld(t)
	live := liveSHA(t, a, "x-live")
	if err := g.env.Lock.Fetch(bg); err != nil { // a preview reads the last fetch
		t.Fatal(err)
	}
	pre, err := intent.GC(bg, g.env, intent.GCOpts{DryRun: true, RefSHAs: []string{live}})
	if err != nil || len(pre.WouldDelete) != 0 || pre.Negative() ||
		!slices.ContainsFunc(pre.Warnings, func(w string) bool { return strings.Contains(w, "the claim ref of x-live is") }) {
		t.Fatalf("preview: %+v, %v", pre, err)
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{RefSHAs: []string{live}})
	if err != nil || out.Negative() || len(out.Deleted)+len(out.Failed) != 0 ||
		!slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "the claim ref of x-live is") }) {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "x-live") != live {
		t.Error("gc --ref-sha deleted a valid ref")
	}
	for _, o := range []intent.GCOpts{
		{RefSHAs: []string{live[:12]}},
		{RefSHAs: []string{strings.ToUpper(live)}},
		{RefSHAs: []string{"$(id)"}},
		{RefSHAs: []string{live}, Only: []string{"x-closed"}},
	} {
		_, err := intent.GC(bg, g.env, o)
		if err == nil || (lock.CodeOf(err) != lock.CodeBadID && !errors.Is(err, intent.ErrPrecondition)) {
			t.Errorf("%+v: %v", o, err)
		}
		if err != nil && strings.Contains(err.Error(), "$(id)") {
			t.Errorf("error repeats the raw selector: %v", err)
		}
	}
}

// shown is each name as lock.ShowID shows it, as gc lists a --ref-sha entry.
func shown(names []string) []string {
	out := make([]string, len(names))
	for k, n := range names {
		out[k] = lock.ShowID(n)
	}
	return out
}

func sortedCopy(s []string) []string {
	c := slices.Clone(s)
	slices.Sort(c)
	return c
}

// The delete leases the sha gc read: a ref moved since is left alone, listed
// under failed, and the run is negative.
func TestGCRefSHALeavesARefMovedSinceItWasRead(t *testing.T) {
	a, c, g, _ := gcWorld(t)
	shared, alone, names := gcBadRefs(t, a, c)
	g.git.beforePush = func() {
		git(t, c.dir, "push", "-q", "-f", "origin", alone+":refs/bops/claims/"+names[0])
	}
	out, err := intent.GC(bg, g.env, intent.GCOpts{RefSHAs: []string{shared}})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Negative() || gcIDs(out.Failed) != lock.ShowID(names[0]) || gcIDs(out.Deleted) != lock.ShowID(names[1]) {
		t.Fatalf("%+v", out)
	}
	if got := git(t, a.dir, "ls-remote", "origin", "refs/bops/claims/"+names[0]); !strings.HasPrefix(got, alone) {
		t.Errorf("moved ref = %q, want it at %s", got, alone)
	}
}

// A real run whose ref fetch fails deletes nothing; a delete the remote does
// not answer is listed under failed with an error naming git's reason, never
// as a ref that moved, and the name stays escaped in it (a hook's refusal:
// lock's TestDeleteInvalidReportsAHookRejection); once the remote is down, the
// rest are not started.
func TestGCRefSHAFailuresDeleteNothingAndSaySo(t *testing.T) {
	a, c, g, _ := gcWorld(t)
	shared, _, names := gcBadRefs(t, a, c)
	g.git.offline = true
	if _, err := intent.GC(bg, g.env, intent.GCOpts{RefSHAs: []string{shared}}); err == nil || !strings.Contains(err.Error(), "nothing was deleted") {
		t.Fatalf("fetch failed: %v", err)
	}
	g.git.offline = false
	g.git.beforePush = func() { g.git.offline = true }
	out, err := intent.GC(bg, g.env, intent.GCOpts{RefSHAs: []string{shared}})
	if err == nil || !out.Negative() || len(out.Failed) != len(names) || len(out.Deleted) != 0 {
		t.Fatalf("unreachable push: %+v, %v", out, err)
	}
	// The first delete meets the dead remote; the rest are not started.
	if !strings.HasPrefix(out.Failed[0].Detail, "delete: ") || !strings.HasPrefix(out.Failed[1].Detail, "not reached") ||
		strings.Contains(out.Failed[0].Detail+err.Error(), "$(id)") {
		t.Errorf("failed %+v, err %v", out.Failed, err)
	}
	left := git(t, a.dir, "ls-remote", "origin", "refs/bops/claims/*")
	for _, n := range names {
		if !strings.Contains(left, "refs/bops/claims/"+n) {
			t.Errorf("%q deleted though every push failed", n)
		}
	}
}

// Each delete runs on its own clock, so once the command's time runs out gc
// starts no more of them: the rest are listed under failed, not reached.
func TestGCRefSHAStopsWhenTheCommandsTimeRunsOut(t *testing.T) {
	a, c, g, _ := gcWorld(t)
	shared, _, names := gcBadRefs(t, a, c)
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	g.git.beforePush = cancel // the first delete still runs, on its own clock
	out, err := intent.GC(ctx, g.env, intent.GCOpts{RefSHAs: []string{shared}})
	if err != nil || len(out.Deleted) != 1 || len(out.Failed) != len(names)-1 || !out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	if !strings.Contains(out.Failed[0].Detail, "time ran out") {
		t.Errorf("failed detail %q", out.Failed[0].Detail)
	}
}
