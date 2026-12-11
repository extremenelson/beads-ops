package intent_test

import (
	"os"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// BOPS_RUN names the run a command acts as (bops-4ez). A test run under an
// orchestrator that sets it would otherwise put every test in a named run.
func TestMain(m *testing.M) {
	_ = os.Unsetenv("BOPS_RUN")
	// The part-way release tests build their state with a failing comment;
	// the roll-forward tests (releasecommentowed_test.go) turn it back on.
	intent.SetReleaseCommentRollForward(false)
	os.Exit(m.Run())
}
