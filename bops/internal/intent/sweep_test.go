package intent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/bdx"
	"github.com/extremenelson/beads-ops/bops/internal/forge"
	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

func landedBead(id, labels, ref string) string {
	return `{"id":"` + id + `","status":"in_progress","labels":` + labels + `,"metadata":{"bops":{"landed":[{"ref":"` + ref + `","sha":"` + sha + `","run":"R","at":"t"}]}},"created_at":"2026-10-01T00:00:00Z","updated_at":"2026-10-01T00:00:00Z"}`
}

const (
	refMerged  = "https://github.com/o/r/pull/1"
	refOpen    = "https://github.com/o/r/pull/2"
	refUnknown = "https://github.com/o/r/pull/9"
)

func sweepFixture() (*bdx.Fake, *fakeForge) {
	list := "[" + strings.Join([]string{
		landedBead("x-merged", `["bops:landing"]`, refMerged),
		landedBead("x-open", `["bops:landing"]`, refOpen),
		landedBead("x-unknown", `["bops:landing"]`, refUnknown),
		landedBead("x-held", `["run:ACTIVE"]`, refMerged),
		`{"id":"x-plain","status":"in_progress","created_at":"2026-10-01T00:00:00Z","updated_at":"2026-10-01T00:00:00Z"}`,
		`{"id":"x-bad","status":"in_progress","metadata":{"bops":"nope"},"created_at":"2026-10-01T00:00:00Z","updated_at":"2026-10-01T00:00:00Z"}`,
	}, ",") + "]"
	responses := map[string][]byte{
		"dolt pull": []byte(``),
		"list --status in_progress --limit 0 --json": []byte(list),
		"show x-merged --json":                       []byte(landedBead("x-merged", `["bops:landing"]`, refMerged)), // the re-read under the bead lock
		"close x-merged --reason merged via https://github.com/o/r/pull/1 (" + sha + ")": []byte(``),
		"dolt commit": []byte(`Nothing to commit.`),
		"dolt push":   []byte(``),
	}
	merged := map[string]forge.Merged{
		refMerged: forge.Yes, refOpen: forge.No, refUnknown: forge.Unknown,
	}
	return &bdx.Fake{Responses: responses}, &fakeForge{merged: merged}
}

// sweepEnv has an empty lock namespace, so these cases exercise the ledger
// branches. The ref branches are in ownership_test.go.
func sweepEnv(t *testing.T, b bdx.Runner) *intent.Env {
	t.Helper()
	remote := bareRemote(t)
	dir := filepath.Join(t.TempDir(), "A")
	git(t, filepath.Dir(dir), "clone", "-q", remote, dir)
	s := openStore(t, dir, "A")
	return &intent.Env{BD: b, Run: s.Run(), Store: s, Sleep: func(time.Duration) {},
		Lock: &lock.Lock{Git: lock.Exec{Dir: dir}, Journal: s, Run: "A", Actor: "tester"}}
}

func TestSweepDryRunWritesNothing(t *testing.T) {
	b, f := sweepFixture()
	out, err := intent.Sweep(context.Background(), sweepEnv(t, b), f, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(out.WouldClose, ",") != "x-merged" || len(out.Closed) != 0 || !out.DryRun {
		t.Fatalf("%+v", out)
	}
	if len(b.Calls) != 1 || b.Calls[0][0] != "list" {
		t.Errorf("dry run must only read; calls = %v", b.Calls)
	}
}

func TestSweepClosesOnlyMergedAndSortsTheRest(t *testing.T) {
	b, f := sweepFixture()
	out, err := intent.Sweep(context.Background(), sweepEnv(t, b), f, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(out.Closed, ",") != "x-merged" {
		t.Errorf("closed = %v", out.Closed)
	}
	if strings.Join(out.Pending, ",") != "x-open,x-held" {
		t.Errorf("pending = %v", out.Pending)
	}
	if strings.Join(out.Unknown, ",") != "x-unknown,x-bad" {
		t.Errorf("unknown = %v", out.Unknown)
	}
	if last := b.Calls[len(b.Calls)-1]; last[0] != "dolt" {
		t.Errorf("last call = %v", last)
	}
}

// SPEC §3.1: bops:landing displays a landing ref, so sweep removes it once
// the bead is closed and the ref is gone (bops-oy9.4).
func TestSweepRemovesTheLandingLabelAfterClosing(t *testing.T) {
	b, f := sweepFixture()
	b.Responses["label remove x-merged bops:landing"] = []byte(``)
	out, err := intent.Sweep(context.Background(), sweepEnv(t, b), f, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.Closed, []string{"x-merged"}) || len(out.Warnings) != 0 {
		t.Fatalf("%+v", out)
	}
	closeAt, removeAt := -1, -1
	for i, c := range b.Calls {
		switch strings.Join(c, " ") {
		case "close x-merged --reason merged via https://github.com/o/r/pull/1 (" + sha + ")":
			closeAt = i
		case "label remove x-merged bops:landing":
			removeAt = i
		}
	}
	if closeAt < 0 || removeAt < 0 || removeAt < closeAt {
		t.Errorf("want bd close, then bd label remove bops:landing; calls = %v", b.Calls)
	}
}

// The close is what matters: a label that will not come off is a warning,
// and the bead still counts as closed.
func TestSweepWarnsWhenTheLandingLabelStays(t *testing.T) {
	b, f := sweepFixture() // no response for the label removal: bd fails it
	out, err := intent.Sweep(context.Background(), sweepEnv(t, b), f, false)
	if err != nil {
		t.Fatalf("a label removal failure must not fail the sweep: %v", err)
	}
	if !slices.Equal(out.Closed, []string{"x-merged"}) {
		t.Errorf("closed = %v", out.Closed)
	}
	if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "x-merged") || !strings.Contains(out.Warnings[0], "bd label remove x-merged bops:landing") {
		t.Errorf("warnings = %q, want one naming the bead and the command to rerun", out.Warnings)
	}
}

// A dry run never touches labels.
func TestSweepDryRunLeavesTheLandingLabel(t *testing.T) {
	b, f := sweepFixture()
	if _, err := intent.Sweep(context.Background(), sweepEnv(t, b), f, true); err != nil {
		t.Fatal(err)
	}
	for _, c := range b.Calls {
		if c[0] == "label" {
			t.Errorf("dry run wrote a label: %v", c)
		}
	}
}

func TestSweepUsesTheLatestLanding(t *testing.T) {
	list := `[{"id":"x-1","status":"in_progress","metadata":{"bops":{"landed":[{"ref":"` + refMerged + `","sha":"` + sha + `"},{"ref":"` + refOpen + `","sha":"` + sha + `"}]}},"created_at":"2026-10-01T00:00:00Z","updated_at":"2026-10-01T00:00:00Z"}]`
	b := &bdx.Fake{Responses: map[string][]byte{"dolt pull": []byte(``), "list --status in_progress --limit 0 --json": []byte(list)}}
	_, f := sweepFixture()
	out, err := intent.Sweep(context.Background(), sweepEnv(t, b), f, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.Pending, []string{"x-1"}) || len(out.Closed) != 0 {
		t.Errorf("%+v", out)
	}
}

func TestSweepContinuesPastACloseFailure(t *testing.T) {
	list := "[" + landedBead("x-a", `["bops:landing"]`, refMerged) + "," + landedBead("x-b", `["bops:landing"]`, refMerged) + "]"
	b := &bdx.Fake{Responses: map[string][]byte{
		"dolt pull": []byte(``),
		"list --status in_progress --limit 0 --json": []byte(list),
		"show x-a --json": []byte(landedBead("x-a", `["bops:landing"]`, refMerged)), // the re-reads under the bead lock
		"show x-b --json": []byte(landedBead("x-b", `["bops:landing"]`, refMerged)),
		"close x-b --reason merged via https://github.com/o/r/pull/1 (" + sha + ")": []byte(``),
		"dolt commit": []byte(`Nothing to commit.`),
		"dolt push":   []byte(``),
	}}
	_, f := sweepFixture()
	out, err := intent.Sweep(context.Background(), sweepEnv(t, b), f, false)
	if err == nil {
		t.Error("the close failure must be reported")
	}
	if strings.Join(out.Closed, ",") != "x-b" || strings.Join(out.Unknown, ",") != "x-a" {
		t.Errorf("%+v", out)
	}
}

func TestSweepNothingToCloseDoesNotPush(t *testing.T) {
	b := &bdx.Fake{Responses: map[string][]byte{"dolt pull": []byte(``), "list --status in_progress --limit 0 --json": []byte(`[]`)}}
	if _, err := intent.Sweep(context.Background(), sweepEnv(t, b), &fakeForge{}, false); err != nil {
		t.Fatal(err)
	}
	// The Dolt remote list is read before the pull (lock.mode ref names a
	// missing one); beyond it, only the pull and the list.
	calls := slices.DeleteFunc(slices.Clone(b.Calls), func(c []string) bool { return strings.Join(c, " ") == "dolt remote list --json" })
	if len(calls) != 2 {
		t.Errorf("calls = %v", b.Calls)
	}
}

func TestLiveSweep(t *testing.T) {
	env, create := liveLedger(t)
	ctx := context.Background()
	id := create("sweep target")
	if _, err := intent.Claim(ctx, env, id, false); err != nil {
		t.Fatal(err)
	}
	if _, err := intent.Land(ctx, env, id, intent.LandOpts{Ref: refMerged, SHA: sha}); err != nil {
		t.Fatalf("land: %v", err)
	}

	f := &fakeForge{merged: map[string]forge.Merged{refMerged: forge.Yes}}
	out, err := intent.Sweep(ctx, env, f, false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(out.Pending, id) {
		t.Fatalf("a bead still held by its run must stay pending: %+v", out)
	}

	if _, err := intent.Release(ctx, env, id, "done"); err != nil {
		t.Fatal(err)
	}
	dry, err := intent.Sweep(ctx, env, f, true)
	if err != nil || !slices.Contains(dry.WouldClose, id) {
		t.Fatalf("dry run: %+v, %v", dry, err)
	}
	if got := liveShow(t, env, id); got.Status != "in_progress" || !got.HasLabel("bops:landing") {
		t.Errorf("after the dry run: status %s, labels %v; want in_progress with bops:landing", got.Status, got.Labels)
	}
	out, err = intent.Sweep(ctx, env, f, false)
	if err != nil || !slices.Contains(out.Closed, id) || len(out.Warnings) != 0 {
		t.Fatalf("sweep: %+v, %v", out, err)
	}
	if got := liveShow(t, env, id); got.Status != "closed" || got.HasLabel("bops:landing") {
		t.Errorf("status %s, labels %v; want closed without bops:landing", got.Status, got.Labels)
	}
}

// A landing with no landed record has no PR to check. Sweep reports it under
// unknown instead of skipping it, so it cannot sit unseen; an in-progress bead
// that is not landing stays out of the report.
func TestSweepReportsALandingWithNoLandRecord(t *testing.T) {
	list := `[{"id":"x-orphan","status":"in_progress","labels":["bops:landing"],"created_at":"2026-10-01T00:00:00Z","updated_at":"2026-10-01T00:00:00Z"},` +
		`{"id":"x-working","status":"in_progress","labels":["run:A"],"created_at":"2026-10-01T00:00:00Z","updated_at":"2026-10-01T00:00:00Z"}]`
	b := &bdx.Fake{Responses: map[string][]byte{"list --status in_progress --limit 0 --json": []byte(list)}}
	out, err := intent.Sweep(context.Background(), sweepEnv(t, b), &fakeForge{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(out.Unknown, ",") != "x-orphan" || len(out.Pending) != 0 || len(out.WouldClose) != 0 {
		t.Fatalf("%+v", out)
	}
}

// A merge request that changed after bops land still closes its bead, with a
// warning naming both commits, previewed or real. One that merged at the
// landed commit (the landed sha may be abbreviated), or whose head the forge
// does not give as a commit id, warns of nothing.
func TestSweepWarnsWhenTheMergeRequestMovedAfterLanding(t *testing.T) {
	const moved = "fedcba9876543210fedcba9876543210fedcba98"
	for _, tc := range []struct {
		name, head string
		warns      bool
	}{
		{"moved", moved, true},
		{"landed commit, abbreviated", sha + "0000000000000000000000000000000000", false},
		{"landed commit", sha, false},
		{"no head", "", false},
		{"head not a commit id", "$(id)", false},
	} {
		for _, dry := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s dry=%v", tc.name, dry), func(t *testing.T) {
				b, f := sweepFixture()
				f.head = tc.head
				out, err := intent.Sweep(context.Background(), sweepEnv(t, b), f, dry)
				if err != nil {
					t.Fatal(err)
				}
				done := out.Closed
				if dry {
					done = out.WouldClose
				}
				if !slices.Equal(done, []string{"x-merged"}) {
					t.Fatalf("the bead must close either way: %+v", out)
				}
				var got []string
				for _, w := range out.Warnings {
					if strings.Contains(w, "changed after bops land") {
						got = append(got, w)
					}
				}
				if !tc.warns {
					if len(got) != 0 {
						t.Errorf("unwanted warning: %q", got)
					}
					return
				}
				if len(got) != 1 || !strings.HasPrefix(got[0], "x-merged: ") || !strings.Contains(got[0], moved) || !strings.Contains(got[0], sha) {
					t.Errorf("want one warning naming x-merged and both commits, got %q", got)
				}
			})
		}
	}
}

// refForge answers every ref merged and records the refs it was asked about.
type refForge struct{ asked []string }

func (f *refForge) Name() string { return "fake" }
func (f *refForge) IsMerged(_ context.Context, ref string) (forge.Merged, string) {
	f.asked = append(f.asked, ref)
	return forge.Yes, prSHA
}
func (f *refForge) RefSHA(context.Context, string) (string, error) { return prSHA, nil }

// A landing bead whose id is not a valid bead id (made outside bops, by an
// explicit --id or an import) is left out of sweep with a warning and listed
// under invalid_ids, with the lock on and off, previewed or real: its id never
// reaches bd or the forge, and it neither fails the run nor stops the valid
// landing beside it from closing.
func TestSweepSkipsALandingWithAnInvalidID(t *testing.T) {
	const badRef = "https://github.com/o/r/pull/66"
	for _, lockOff := range []bool{false, true} {
		for _, dry := range []bool{true, false} {
			label := fmt.Sprintf("lockOff=%v dry=%v", lockOff, dry)
			var env *intent.Env
			var bd *fakeBD
			if lockOff {
				bd = newBD()
				bd.add("x-1")
				r := lockOffRig(t, "A", bd)
				if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
					t.Fatalf("%s: claim: %+v, %v", label, out, err)
				}
				if out, err := intent.Land(bg, r.env, "x-1", intent.LandOpts{Ref: prRef, SHA: prSHA}); err != nil || out.Outcome != intent.OutcomeLanded {
					t.Fatalf("%s: land: %+v, %v", label, out, err)
				}
				if out, err := intent.Release(bg, r.env, "x-1", "done"); err != nil || out.Outcome != intent.OutcomeReleased {
					t.Fatalf("%s: release: %+v, %v", label, out, err)
				}
				env = r.env
			} else {
				var a *rig
				a, bd = landed(t)
				env = a.env
			}
			// One merged landing, one whose landed record will not parse, one
			// labelled bops:landing with no record, and one not a landing at all.
			landedMeta := json.RawMessage(`{"bops":{"landed":[{"ref":"` + badRef + `","sha":"` + prSHA + `","run":"R","at":"t"}]}}`)
			metas := []json.RawMessage{landedMeta, json.RawMessage(`{"bops":"nope"}`), nil}
			for k, id := range badIDs {
				n := bd.add(id)
				n.Status, n.Labels, n.Metadata = "in_progress", []string{"bops:landing"}, metas[k]
			}
			plain := bd.add("q;plain")
			plain.Status, plain.Labels = "in_progress", []string{"run:Q"}
			sf := badIDBD(bd)
			f := &refForge{}

			out, err := intent.Sweep(bg, env, f, dry)
			if err != nil {
				t.Fatalf("%s: an invalid id failed the sweep: %v", label, err)
			}
			done := out.Closed
			if dry {
				done = out.WouldClose
			}
			if !slices.Equal(done, []string{"x-1"}) || len(out.Pending)+len(out.Unknown) != 0 {
				t.Errorf("%s: %+v", label, out)
			}
			if slices.Contains(f.asked, badRef) {
				t.Errorf("%s: the forge was asked about an invalid id's landing: %q", label, f.asked)
			}
			checkNoBadID(t, bd, sf, out, out.Warnings, badIDs...)
			checkInvalidIDs(t, label, out.InvalidIDs, map[string][]string{
				"x;$(id)": {intent.SeenLedger}, `a\b`: {intent.SeenLedger}, "-x-1": {intent.SeenLedger}})
			if out.InvalidIDsTotal != len(badIDs) || slices.Contains(out.Warnings, intent.InvalidIDsCapped) {
				t.Errorf("%s: under the cap: invalid_ids_total %d, want %d, and no cap warning: %q", label, out.InvalidIDsTotal, len(badIDs), out.Warnings)
			}
			for _, id := range badIDs {
				if n := bd.beads[id]; n.Status != "in_progress" || !slices.Contains(n.Labels, "bops:landing") {
					t.Errorf("%s: sweep changed %q: %+v", label, id, n)
				}
			}
			for _, w := range out.Warnings {
				if strings.Contains(w, `invalid-id:q`) {
					t.Errorf("%s: warned about a bead that is not a landing: %q", label, w)
				}
			}
			if lockOff {
				saysLockOff(t, out.Warnings)
			}
		}
	}
}

// Past InvalidIDsMax in-progress landings with an invalid id, sweep lists and
// warns about InvalidIDsMax of them, as stale, status, reap and gc do, warns
// once that the list is cut, and counts every one in invalid_ids_total; it
// still closes the valid merged landing and none of it fails the run.
func TestSweepCapsInvalidIDsButCountsThem(t *testing.T) {
	for _, dry := range []bool{true, false} {
		label := fmt.Sprintf("dry=%v", dry)
		a, bd := landed(t)
		const n = intent.InvalidIDsMax + 2
		for k := range n {
			b := bd.add(fmt.Sprintf("bad;%02d", k))
			b.Status, b.Labels = "in_progress", []string{"bops:landing"}
		}
		out, err := intent.Sweep(bg, a.env, &refForge{}, dry)
		if err != nil {
			t.Fatalf("%s: invalid ids failed the sweep: %v", label, err)
		}
		done := out.Closed
		if dry {
			done = out.WouldClose
		}
		if !slices.Equal(done, []string{"x-1"}) || out.Negative() {
			t.Errorf("%s: %+v", label, out)
		}
		if len(out.InvalidIDs) != intent.InvalidIDsMax || out.InvalidIDsTotal != n {
			t.Errorf("%s: listed %d, total %d; want %d and %d", label, len(out.InvalidIDs), out.InvalidIDsTotal, intent.InvalidIDsMax, n)
		}
		var warned, want []string
		capped := 0
		for _, w := range out.Warnings {
			if id, ok := strings.CutSuffix(w, ": "+intent.InvalidIDReason); ok {
				warned = append(warned, id)
			}
			if w == intent.InvalidIDsCapped {
				capped++
			}
		}
		for _, id := range out.InvalidIDs {
			if !slices.Equal(id.Seen, []string{intent.SeenLedger}) {
				t.Errorf("%s: %+v not seen on the ledger only", label, id)
			}
			want = append(want, id.ID)
		}
		slices.Sort(warned)
		if !slices.Equal(warned, want) || capped != 1 {
			t.Errorf("%s: want one warning per listed id and one cap warning; got %d cap warnings and %q", label, capped, out.Warnings)
		}
	}
}

// sweepOnlyFixture is sweepFixture with a second merged landing, x-merged2,
// that a person's --only did not name.
func sweepOnlyFixture() (*bdx.Fake, *fakeForge) {
	b, f := sweepFixture()
	list := strings.TrimSuffix(string(b.Responses["list --status in_progress --limit 0 --json"]), "]")
	b.Responses["list --status in_progress --limit 0 --json"] = []byte(list + "," + landedBead("x-merged2", `["bops:landing"]`, refMerged) + "]")
	b.Responses["label remove x-merged bops:landing"] = []byte(``)
	b.Responses["show x-merged2 --json"] = []byte(landedBead("x-merged2", `["bops:landing"]`, refMerged))
	b.Responses["close x-merged2 --reason merged via "+refMerged+" ("+sha+")"] = []byte(``)
	b.Responses["label remove x-merged2 bops:landing"] = []byte(``)
	return b, f
}

func closeCalls(b *bdx.Fake) []string {
	var ids []string
	for _, c := range b.Calls {
		if c[0] == "close" {
			ids = append(ids, c[1])
		}
	}
	return ids
}

// --only limits a preview and a real run to the named beads: a merged
// landing it does not name is neither listed nor closed, and the forge is
// asked only about named beads.
func TestSweepOnlyClosesTheNamedBeadsOnly(t *testing.T) {
	for _, dry := range []bool{true, false} {
		b, f := sweepOnlyFixture()
		out, err := intent.SweepOnly(context.Background(), sweepEnv(t, b), f, dry, []string{"x-merged", "x-merged"})
		if err != nil {
			t.Fatalf("dry=%v: %v", dry, err)
		}
		done := out.Closed
		if dry {
			done = out.WouldClose
		}
		if !slices.Equal(done, []string{"x-merged"}) || len(out.Pending)+len(out.Unknown)+len(out.Warnings) != 0 || out.Negative() {
			t.Errorf("dry=%v: %+v", dry, out)
		}
		if got := closeCalls(b); !dry && !slices.Equal(got, []string{"x-merged"}) {
			t.Errorf("closed %v, want x-merged only", got)
		}
		if f.calls != 1 {
			t.Errorf("dry=%v: forge asked %d times, want once (x-merged only)", dry, f.calls)
		}
	}
}

// The preview showed a bead as closable; by the real run its PR is no longer
// merged (reverted, reopened), so the real run re-checks it, leaves it under
// pending and is negative.
func TestSweepOnlyRechecksMergeStateAtRealRunTime(t *testing.T) {
	b, f := sweepOnlyFixture()
	env := sweepEnv(t, b)
	dry, err := intent.SweepOnly(context.Background(), env, f, true, []string{"x-merged"})
	if err != nil || !slices.Equal(dry.WouldClose, []string{"x-merged"}) {
		t.Fatalf("preview: %+v, %v", dry, err)
	}
	f.merged[refMerged] = forge.No
	out, err := intent.SweepOnly(context.Background(), env, f, false, []string{"x-merged"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Closed) != 0 || !slices.Equal(out.Pending, []string{"x-merged"}) || !out.Negative() {
		t.Errorf("%+v (negative %v)", out, out.Negative())
	}
	if got := closeCalls(b); len(got) != 0 {
		t.Errorf("closed %v", got)
	}
}

// A named bead that is no longer a closable landing is listed under pending
// with a warning, and a real run is then negative; one closed already (a
// rerun) is a warning only; the rest still closes.
func TestSweepOnlyNamedBeadNoLongerClosable(t *testing.T) {
	for _, dry := range []bool{true, false} {
		b, f := sweepOnlyFixture()
		b.Responses["show x-gone --json"] = []byte(`{"id":"x-gone","status":"in_progress","labels":["run:B"],"created_at":"2026-10-01T00:00:00Z","updated_at":"2026-10-01T00:00:00Z"}`)
		b.Responses["show x-done --json"] = []byte(`{"id":"x-done","status":"closed","created_at":"2026-10-01T00:00:00Z","updated_at":"2026-10-01T00:00:00Z"}`)
		// x-open's PR is not merged; x-missing cannot be read.
		out, err := intent.SweepOnly(context.Background(), sweepEnv(t, b), f, dry, []string{"x-open", "x-gone", "x-done", "x-missing", "x-merged"})
		if err != nil {
			t.Fatalf("dry=%v: %v", dry, err)
		}
		done := out.Closed
		if dry {
			done = out.WouldClose
		}
		if !slices.Equal(done, []string{"x-merged"}) {
			t.Errorf("dry=%v: closed %v", dry, done)
		}
		if !slices.Equal(out.Pending, []string{"x-open", "x-gone"}) || !slices.Equal(out.Unknown, []string{"x-missing"}) {
			t.Errorf("dry=%v: pending %v, unknown %v", dry, out.Pending, out.Unknown)
		}
		if out.Negative() == dry {
			t.Errorf("dry=%v: negative %v; want negative only for a real run", dry, out.Negative())
		}
		w := strings.Join(out.Warnings, "\n")
		for _, want := range []string{"x-gone: not a landed bead in progress", "x-done: closed already", "x-missing: could not be read"} {
			if !strings.Contains(w, want) {
				t.Errorf("dry=%v: warnings lack %q: %q", dry, want, out.Warnings)
			}
		}
		if strings.Contains(w, "x-open") {
			t.Errorf("dry=%v: an unmerged named landing warned: %q", dry, out.Warnings)
		}
	}
}

// A real run whose named beads all closed is not negative even when other
// landings are pending: they were not asked for.
func TestSweepOnlyIgnoresUnnamedPendingForTheVerdict(t *testing.T) {
	b, f := sweepOnlyFixture()
	out, err := intent.SweepOnly(context.Background(), sweepEnv(t, b), f, false, []string{"x-merged2"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.Closed, []string{"x-merged2"}) || len(out.Pending) != 0 || out.Negative() {
		t.Errorf("%+v", out)
	}
}

// An empty list never widens into every landing, and an id that is not a
// valid bead id is refused before bd is asked anything.
func TestSweepOnlyRefusesAnEmptyListAndAnInvalidID(t *testing.T) {
	for _, only := range [][]string{{}, {"x;$(id)"}, {"x-merged", "-x"}} {
		b, f := sweepOnlyFixture()
		out, err := intent.SweepOnly(context.Background(), sweepEnv(t, b), f, false, only)
		if err == nil {
			t.Errorf("only %q: no error: %+v", only, out)
		}
		if len(b.Calls) != 0 || f.calls != 0 {
			t.Errorf("only %q: bd calls %v, forge calls %d", only, b.Calls, f.calls)
		}
	}
}

// With the claim lock on, --only takes the named landing through the same
// lease-guarded ref delete and close, leaving another merged landing's ref
// and bead alone; rerun once it is closed, it is a warning, not negative.
func TestSweepOnlyWithTheLock(t *testing.T) {
	a, bd := landed(t)
	bd.add("x-2")
	mustClaim(t, a, "x-2")
	landAndFinish(t, a, "x-2")
	out, err := intent.SweepOnly(bg, a.env, mergedForge{}, false, []string{"x-2"})
	if err != nil || !slices.Equal(out.Closed, []string{"x-2"}) || out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "x-2") != "" || bd.beads["x-2"].Status != "closed" {
		t.Errorf("x-2: ref=%q status=%s", liveSHA(t, a, "x-2"), bd.beads["x-2"].Status)
	}
	if liveSHA(t, a, "x-1") == "" || bd.beads["x-1"].Status == "closed" {
		t.Errorf("x-1 was not named but changed: ref=%q status=%s", liveSHA(t, a, "x-1"), bd.beads["x-1"].Status)
	}
	again, err := intent.SweepOnly(bg, a.env, mergedForge{}, false, []string{"x-2"})
	if err != nil || len(again.Closed)+len(again.Pending) != 0 || again.Negative() || !strings.Contains(strings.Join(again.Warnings, "\n"), "x-2: closed already") {
		t.Errorf("rerun: %+v, %v", again, err)
	}
}

// A named bead the forge cannot judge stays under unknown, and a real run
// that leaves it there is negative.
func TestSweepOnlyNamedUnknownIsNegative(t *testing.T) {
	b, f := sweepOnlyFixture()
	f.merged[refMerged] = forge.Unknown
	out, err := intent.SweepOnly(context.Background(), sweepEnv(t, b), f, false, []string{"x-merged"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.Unknown, []string{"x-merged"}) || len(out.Closed) != 0 || !out.Negative() {
		t.Errorf("%+v (negative %v)", out, out.Negative())
	}
}

// bd show answering with another bead (a resolved prefix) is never that
// bead's verdict: the named id is listed under unknown, not closed already.
func TestSweepOnlyIgnoresAShowOfAnotherBead(t *testing.T) {
	b, f := sweepOnlyFixture()
	b.Responses["show x-6 --json"] = []byte(`{"id":"x-65","status":"closed","created_at":"2026-10-01T00:00:00Z","updated_at":"2026-10-01T00:00:00Z"}`)
	out, err := intent.SweepOnly(context.Background(), sweepEnv(t, b), f, false, []string{"x-6"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.Unknown, []string{"x-6"}) || !out.Negative() || strings.Contains(strings.Join(out.Warnings, "\n"), "closed already") {
		t.Errorf("%+v", out)
	}
}

// A rerun that finds a named bead closed already closes nothing, so it pushes
// nothing (that would publish the rest of the local ledger) and names bops
// sync for a close an earlier run could not push.
func TestSweepOnlyClosedAlreadyPushesNothing(t *testing.T) {
	b, f := sweepOnlyFixture()
	b.Responses["show x-done --json"] = []byte(`{"id":"x-done","status":"closed","created_at":"2026-10-01T00:00:00Z","updated_at":"2026-10-01T00:00:00Z"}`)
	out, err := intent.SweepOnly(context.Background(), sweepEnv(t, b), f, false, []string{"x-done"})
	if err != nil || out.Negative() || len(out.Pending)+len(out.Closed) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	for _, c := range b.Calls {
		if c[0] == "dolt" && (c[1] == "commit" || c[1] == "push") {
			t.Errorf("a run that closed nothing called %v", c)
		}
	}
	if !strings.Contains(strings.Join(out.Warnings, "\n"), "x-done: closed already, so nothing to close (if an earlier sweep's push failed, bops sync pushes it)") {
		t.Errorf("warnings = %q", out.Warnings)
	}
}

// The claim refs fetched but could not be read: a merged named bead is not
// closed and is listed under unknown, so the failed run still accounts for it.
func TestSweepOnlySeenFailureLeavesNamedUnknown(t *testing.T) {
	a, bd := landed(t)
	a.git.seenFail = true
	out, err := intent.SweepOnly(bg, a.env, mergedForge{}, false, []string{"x-1"})
	if err == nil || !slices.Equal(out.Unknown, []string{"x-1"}) || len(out.Closed) != 0 {
		t.Errorf("%+v, %v", out, err)
	}
	if bd.beads["x-1"].Status == "closed" {
		t.Error("closed on a failed ref read")
	}
}

// A preview lists, beside each would_close id, the --only entry that pins the
// landing it judged: <id>@<latest landed sha>, or the bare id when that sha is
// not a lowercase hex commit id (ledger text, never offered to a shell).
func TestSweepPreviewPinsTheLandingItShowed(t *testing.T) {
	b, f := sweepOnlyFixture()
	list := strings.TrimSuffix(string(b.Responses["list --status in_progress --limit 0 --json"]), "]")
	odd := strings.Replace(landedBead("x-odd", `["bops:landing"]`, refMerged), `"sha":"`+sha+`"`, `"sha":"$(id)"`, 1)
	b.Responses["list --status in_progress --limit 0 --json"] = []byte(list + "," + odd + "]")
	out, err := intent.SweepOnly(context.Background(), sweepEnv(t, b), f, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.WouldClose, []string{"x-merged", "x-merged2", "x-odd"}) ||
		!slices.Equal(out.WouldCloseOnly, []string{"x-merged@" + sha, "x-merged2@" + sha, "x-odd"}) {
		t.Errorf("would_close %v, would_close_only %v", out.WouldClose, out.WouldCloseOnly)
	}
	if want := "x-odd: its latest landed sha is not a hex commit id, so its would_close_only entry is the bare id and does not pin the landing"; !slices.Contains(out.Warnings, want) {
		t.Errorf("warnings %q, want %q", out.Warnings, want)
	}
	j, _ := json.Marshal(&intent.SweepOut{})
	if !strings.Contains(string(j), `"would_close_only":null`) {
		t.Fatalf("json = %s", j)
	}
	real, err := intent.SweepOnly(context.Background(), sweepEnv(t, b), f, false, []string{"x-merged2"})
	if err != nil {
		t.Fatal(err)
	}
	if j, _ := json.Marshal(real); !strings.Contains(string(j), `"would_close_only":[]`) {
		t.Errorf("a real run's would_close_only is not an empty list: %s", j)
	}
}

// --only <id>@<sha> closes the bead while sha is still its latest landed sha,
// in a preview and a real run alike.
func TestSweepOnlyPinnedLandingCloses(t *testing.T) {
	for _, dry := range []bool{true, false} {
		b, f := sweepOnlyFixture()
		out, err := intent.SweepOnly(context.Background(), sweepEnv(t, b), f, dry, []string{"x-merged@" + sha, "x-merged@" + sha})
		if err != nil {
			t.Fatalf("dry=%v: %v", dry, err)
		}
		done := out.Closed
		if dry {
			done = out.WouldClose
		}
		if !slices.Equal(done, []string{"x-merged"}) || len(out.Pending)+len(out.Unknown)+len(out.Warnings) != 0 || out.Negative() {
			t.Errorf("dry=%v: %+v", dry, out)
		}
	}
}

// A bead landed again since the preview pinned it is listed under pending
// with a warning, not closed, even with its new landing merged, and a real
// run is negative; the forge is not asked about it. The bare id still closes
// it, as before.
func TestSweepOnlyPinnedBeadLandedAgainIsPending(t *testing.T) {
	const newSHA = "def5678"
	for _, dry := range []bool{true, false} {
		b, f := sweepOnlyFixture()
		again := strings.Replace(landedBead("x-merged", `["bops:landing"]`, refMerged), `"sha":"`+sha+`"`, `"sha":"`+newSHA+`"`, 1)
		list := strings.Replace(string(b.Responses["list --status in_progress --limit 0 --json"]), landedBead("x-merged", `["bops:landing"]`, refMerged), again, 1)
		b.Responses["list --status in_progress --limit 0 --json"] = []byte(list)
		out, err := intent.SweepOnly(context.Background(), sweepEnv(t, b), f, dry, []string{"x-merged@" + sha, "x-merged2@" + sha})
		if err != nil {
			t.Fatalf("dry=%v: %v", dry, err)
		}
		done := out.Closed
		if dry {
			done = out.WouldClose
		}
		if !slices.Equal(done, []string{"x-merged2"}) || !slices.Equal(out.Pending, []string{"x-merged"}) || out.Negative() == dry {
			t.Errorf("dry=%v: %+v (negative %v)", dry, out, out.Negative())
		}
		if got := closeCalls(b); !dry && !slices.Equal(got, []string{"x-merged2"}) {
			t.Errorf("closed %v", got)
		}
		if f.calls != 1 {
			t.Errorf("dry=%v: forge asked %d times, want once (x-merged2 only)", dry, f.calls)
		}
		want := "x-merged: latest landed sha " + newSHA + " is not " + sha + " that --only named, so sweep does not close it; run sweep --dry-run again"
		if !slices.Contains(out.Warnings, want) {
			t.Errorf("dry=%v: warnings %q, want %q", dry, out.Warnings, want)
		}
	}
	b, f := sweepOnlyFixture()
	b.Responses["show x-merged --json"] = []byte(strings.Replace(landedBead("x-merged", `["bops:landing"]`, refMerged), `"sha":"`+sha+`"`, `"sha":"`+newSHA+`"`, 1))
	b.Responses["list --status in_progress --limit 0 --json"] = []byte("[" + string(b.Responses["show x-merged --json"]) + "]")
	b.Responses["close x-merged --reason merged via "+refMerged+" ("+newSHA+")"] = []byte(``)
	out, err := intent.SweepOnly(context.Background(), sweepEnv(t, b), f, false, []string{"x-merged"})
	if err != nil || !slices.Equal(out.Closed, []string{"x-merged"}) {
		t.Errorf("bare id: %+v, %v", out, err)
	}
}

// A malformed pin, or one id named with two different pins (or with a pin
// and bare), is refused before bd or the forge is asked anything.
func TestSweepOnlyRefusesABadPin(t *testing.T) {
	for _, c := range []struct {
		only         []string
		precondition bool // else bad_id
	}{
		{[]string{"x-merged@"}, false}, {[]string{"x-merged@ABC1234"}, false}, {[]string{"x-merged@abc"}, false}, {[]string{"x-merged@$(id)"}, false}, {[]string{"@" + sha}, false},
		{[]string{"x-merged@" + sha, "x-merged@def5678"}, true}, {[]string{"x-merged@" + sha, "x-merged"}, true},
	} {
		only := c.only
		b, f := sweepOnlyFixture()
		out, err := intent.SweepOnly(context.Background(), sweepEnv(t, b), f, false, only)
		if c.precondition && !errors.Is(err, intent.ErrPrecondition) || !c.precondition && lock.CodeOf(err) != lock.CodeBadID {
			t.Errorf("only %q: err %v (code %q), want precondition %v: %+v", only, err, lock.CodeOf(err), c.precondition, out)
		}
		if len(b.Calls) != 0 || f.calls != 0 {
			t.Errorf("only %q: bd calls %v, forge calls %d", only, b.Calls, f.calls)
		}
	}
}

// A pinned bead landed again with a sha that is not a hex commit id (ledger
// text) is pending, and its warning never shows that text.
func TestSweepOnlyPinMismatchHidesANonHexSHA(t *testing.T) {
	b, f := sweepOnlyFixture()
	odd := strings.Replace(landedBead("x-merged", `["bops:landing"]`, refMerged), `"sha":"`+sha+`"`, `"sha":"$(id)"`, 1)
	list := strings.Replace(string(b.Responses["list --status in_progress --limit 0 --json"]), landedBead("x-merged", `["bops:landing"]`, refMerged), odd, 1)
	b.Responses["list --status in_progress --limit 0 --json"] = []byte(list)
	out, err := intent.SweepOnly(context.Background(), sweepEnv(t, b), f, true, []string{"x-merged@" + sha})
	if err != nil || !slices.Equal(out.Pending, []string{"x-merged"}) || len(out.WouldClose) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	w := strings.Join(out.Warnings, "\n")
	if strings.Contains(w, "$(id)") || !strings.Contains(w, "x-merged: latest landed sha (not a hex commit id) is not "+sha) {
		t.Errorf("warnings = %q", out.Warnings)
	}
}

// A pinned bead closed already is a warning only, which says the pin was not
// checked: another sweep may have closed it through another landing.
func TestSweepOnlyPinnedClosedAlreadySaysThePinWasNotChecked(t *testing.T) {
	b, f := sweepOnlyFixture()
	b.Responses["show x-done --json"] = []byte(`{"id":"x-done","status":"closed","created_at":"2026-10-01T00:00:00Z","updated_at":"2026-10-01T00:00:00Z"}`)
	out, err := intent.SweepOnly(context.Background(), sweepEnv(t, b), f, false, []string{"x-done@" + sha})
	if err != nil || out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	if want := "x-done: closed already, so nothing to close (if an earlier sweep's push failed, bops sync pushes it); whether it closed through landed sha " + sha + " was not checked"; !slices.Contains(out.Warnings, want) {
		t.Errorf("warnings %q, want %q", out.Warnings, want)
	}
}

// A landing with no merge request (land --forge none) is listed under
// needs_lead with a warning, never under pending (which a caller polls for
// merges) and never asked of the forge; a ref of no kind land writes (a hand
// edit, say) is unknown, as the forge would answer, not taken for one.
func TestSweepNeverAsksTheForgeAboutALandingWithNoMergeRequest(t *testing.T) {
	list := "[" + landedBead("x-note", `["bops:landing"]`, "note:rotated-key") + "," +
		landedBead("x-commit", `["bops:landing"]`, "0123456789abcdef0123456789abcdef01234567") + "," +
		landedBead("x-odd", `["bops:landing"]`, "pr one") + "]"
	b := &bdx.Fake{Responses: map[string][]byte{"list --status in_progress --limit 0 --json": []byte(list)}}
	f := &fakeForge{merged: map[string]forge.Merged{}}
	out, err := intent.Sweep(context.Background(), sweepEnv(t, b), f, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(out.NeedsLead, ",") != "x-note,x-commit" || len(out.Pending) != 0 || strings.Join(out.Unknown, ",") != "x-odd" || len(out.WouldClose) != 0 {
		t.Fatalf("%+v", out)
	}
	if f.calls != 1 {
		t.Errorf("forge calls = %d, want 1 (x-odd only)", f.calls)
	}
	if w := strings.Join(out.Warnings, ";"); strings.Count(w, "a lead closes it with bd close, then bops gc") != 2 {
		t.Errorf("warnings = %v", out.Warnings)
	}
}

// needs_lead sits beside pending, not in it: with an unmerged PR landing and
// a merged one in the same run, pending holds the unmerged PR only, and the
// JSON carries needs_lead as a list even when it is empty.
func TestSweepNeedsLeadIsApartFromPending(t *testing.T) {
	b, f := sweepFixture()
	const listCmd = "list --status in_progress --limit 0 --json"
	b.Responses[listCmd] = []byte(strings.TrimSuffix(string(b.Responses[listCmd]), "]") + "," + landedBead("x-note", `["bops:landing"]`, "note:rotated-key") + "]")
	out, err := intent.Sweep(context.Background(), sweepEnv(t, b), f, true)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.Pending, []string{"x-open", "x-held"}) || !slices.Equal(out.NeedsLead, []string{"x-note"}) || !slices.Equal(out.WouldClose, []string{"x-merged"}) {
		t.Fatalf("%+v", out)
	}
	b2, f2 := sweepFixture()
	empty, err := intent.Sweep(context.Background(), sweepEnv(t, b2), f2, true)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(empty)
	if !strings.Contains(string(raw), `"needs_lead":[]`) {
		t.Errorf("needs_lead not an empty list: %s", raw)
	}
}

// A bead --only named whose latest landing has no merge request is listed
// under needs_lead, never closed, and leaves a real run negative, as an
// unclosed named bead under pending does; the forge is never asked about it.
func TestSweepOnlyNamedNeedsLeadIsNegative(t *testing.T) {
	for _, ref := range []string{"0123456789abcdef0123456789abcdef01234567", "note:rotated-key"} {
		for _, dry := range []bool{true, false} {
			b := &bdx.Fake{Responses: map[string][]byte{
				"dolt pull": []byte(``),
				"list --status in_progress --limit 0 --json": []byte("[" + landedBead("x-1", `["bops:landing"]`, ref) + "]"),
			}}
			f := &fakeForge{merged: map[string]forge.Merged{}}
			out, err := intent.SweepOnly(context.Background(), sweepEnv(t, b), f, dry, []string{"x-1"})
			if err != nil {
				t.Fatalf("%s dry=%v: %v", ref, dry, err)
			}
			if !slices.Equal(out.NeedsLead, []string{"x-1"}) || len(out.Pending)+len(out.Unknown)+len(out.Closed)+len(out.WouldClose) != 0 {
				t.Errorf("%s dry=%v: %+v", ref, dry, out)
			}
			if out.Negative() == dry {
				t.Errorf("%s dry=%v: negative %v; want negative only for a real run", ref, dry, out.Negative())
			}
			if f.calls != 0 || len(closeCalls(b)) != 0 {
				t.Errorf("%s dry=%v: forge calls %d, closes %v", ref, dry, f.calls, closeCalls(b))
			}
		}
	}
}

// A no merge request landing that is not labelled bops:landing (held before
// its release, or claimed again since it landed) is being worked on: it is
// listed under pending with a warning, never under needs_lead for a lead to
// close.
func TestSweepNoMergeRequestLandingStillHeldIsPending(t *testing.T) {
	list := "[" + landedBead("x-held", `["run:ACTIVE"]`, "note:rotated-key") + "]"
	b := &bdx.Fake{Responses: map[string][]byte{"list --status in_progress --limit 0 --json": []byte(list)}}
	f := &fakeForge{merged: map[string]forge.Merged{}}
	out, err := intent.Sweep(context.Background(), sweepEnv(t, b), f, true)
	if err != nil || !slices.Equal(out.Pending, []string{"x-held"}) || len(out.NeedsLead) != 0 || f.calls != 0 {
		t.Fatalf("%+v, %v (forge calls %d)", out, err, f.calls)
	}
	if w := strings.Join(out.Warnings, ";"); !strings.Contains(w, "x-held landed with no merge request") || !strings.Contains(w, "is held, or claimed again since") {
		t.Errorf("warnings = %q", out.Warnings)
	}
}
