package intent

import (
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// The op recorded ahead is used only when it is the landing run's own and the
// landing replaced the sha it was recorded over: one left by another run's
// attempt, or with no sha (dropped by a bops before it), falls back to the
// landing run's plain op.
func TestLandingReleaser(t *testing.T) {
	plainB, _ := opID("", "release", "x-1", "B", "done", "")
	for _, c := range []struct {
		name    string
		h       runstate.Entry
		ref     *lock.Ref
		run, op string
	}{
		{"recorded", runstate.Entry{SHA: "l1", ReleaseRun: "B", ReleaseOp: "op-7", ReleaseSHA: "s0"}, &lock.Ref{Message: lock.Message{Run: "B"}}, "B", "op-7"},
		{"another run's record", runstate.Entry{SHA: "l1", ReleaseRun: "A", ReleaseOp: "op-7", ReleaseSHA: "s0"}, &lock.Ref{Message: lock.Message{Run: "B"}}, "B", plainB},
		{"no sha recorded", runstate.Entry{SHA: "l1", ReleaseRun: "B", ReleaseOp: "op-7"}, &lock.Ref{Message: lock.Message{Run: "B"}}, "B", plainB},
		{"its sha not replaced", runstate.Entry{SHA: "s0", ReleaseRun: "B", ReleaseOp: "op-7", ReleaseSHA: "s0"}, &lock.Ref{Message: lock.Message{Run: "B"}}, "B", plainB},
		{"none recorded", runstate.Entry{}, &lock.Ref{Message: lock.Message{Run: "B"}}, "B", plainB},
		{"no run named", runstate.Entry{ReleaseRun: "B", ReleaseOp: "op-7"}, &lock.Ref{}, "", ""},
		{"no ref", runstate.Entry{}, nil, "", ""},
	} {
		if run, op := landingReleaser("x-1", c.h, c.ref); run != c.run || op != c.op {
			t.Errorf("%s: %q %q, want %q %q", c.name, run, op, c.run, c.op)
		}
	}
}
