package intent_test

import (
	"context"
	"encoding/json"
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

// refForge answers every ref merged and records the refs it was asked about.
type refForge struct{ asked []string }

func (f *refForge) Name() string { return "fake" }
func (f *refForge) IsMerged(_ context.Context, ref string) forge.Merged {
	f.asked = append(f.asked, ref)
	return forge.Yes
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
