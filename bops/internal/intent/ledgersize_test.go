package intent_test

import (
	"context"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/bdx"
	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// Past 2,000 commits doctor names the count and the squash steps; at or below
// it says nothing; a count bd does not give is unknown, not zero (bops-gqgy).
func TestLedgerCommitsWarning(t *testing.T) {
	const unknown = "ledger commit count unknown: "
	for _, tc := range []struct{ name, out, want string }{
		{"small", `{"commit_count":39,"dry_run":true,"schema_version":1,"would_flatten":true}`, ""},
		{"at the limit", `{"commit_count":2000,"dry_run":true}`, ""},
		{"above", `{"commit_count":2001,"dry_run":true}`, "ledger has 2001 Dolt commits, more than 2000: "},
		{"above, envelope", `{"data":{"commit_count":5830,"dry_run":true},"schema_version":1}`, "ledger has 5830 Dolt commits, more than 2000: "},
		{"no count", `{"dry_run":true}`, unknown},
		{"null", `{"commit_count":null}`, unknown},
		{"zero", `{"commit_count":0}`, unknown},
		{"not a number", `{"commit_count":"many"}`, unknown},
		{"not JSON", `39 commits`, unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &bdx.Fake{Responses: map[string][]byte{"flatten --dry-run --json": []byte(tc.out)}}
			got := intent.LedgerCommitsWarning(context.Background(), fake)
			if tc.want == "" && got != "" || !strings.HasPrefix(got, tc.want) {
				t.Fatalf("got %q, want prefix %q", got, tc.want)
			}
			if strings.HasPrefix(tc.want, "ledger has") && !strings.Contains(got, "PROCESS §8") {
				t.Fatalf("warning does not point at the steps: %q", got)
			}
		})
	}
}

// A bd that fails is an unknown count, scrubbed of credentials.
func TestLedgerCommitsWarningWhenBDFails(t *testing.T) {
	got := intent.LedgerCommitsWarning(context.Background(), failingBD{})
	if !strings.HasPrefix(got, "ledger commit count unknown: ") || strings.Contains(got, "s3cret") {
		t.Fatalf("got %q", got)
	}
}
