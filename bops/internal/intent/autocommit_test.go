package intent_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/bdx"
	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

const autoCommitKey = "config get dolt.auto-commit --json"

// Under batch or off, the bd dolt commit before every ledger push publishes
// other writers' uncommitted work, so doctor warns; under on it says nothing.
// Raw and envelope JSON both carry the value, which bd accepts in any case.
func TestAutoCommitWarning(t *testing.T) {
	for _, tc := range []struct {
		name, out, want string
	}{
		{"on", `{"key":"dolt.auto-commit","location":"config.yaml","schema_version":1,"value":"on"}`, ""},
		{"on, envelope", `{"data":{"key":"dolt.auto-commit","location":"config.yaml","value":"on"},"schema_version":1}`, ""},
		{"on, upper case", `{"key":"dolt.auto-commit","value":"ON"}`, ""},
		{"batch", `{"key":"dolt.auto-commit","location":"config.yaml","schema_version":1,"value":"batch"}`, "dolt.auto-commit is batch, not on: "},
		{"off, envelope", `{"data":{"key":"dolt.auto-commit","location":"env","value":"off"},"schema_version":1}`, "dolt.auto-commit is off, not on: "},
		{"empty: bd's default", `{"key":"dolt.auto-commit","value":""}`, ""},
		{"unknown policy", `{"key":"dolt.auto-commit","value":"sometimes\u001b[31m"}`, "dolt.auto-commit not checked: bd reported a policy"},
		{"no value", `{"key":"dolt.auto-commit"}`, "dolt.auto-commit not checked: "},
		{"value not a string", `{"key":"dolt.auto-commit","value":true}`, "dolt.auto-commit not checked: "},
		{"not JSON", `on`, "dolt.auto-commit not checked: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &bdx.Fake{Responses: map[string][]byte{autoCommitKey: []byte(tc.out)}}
			got := intent.AutoCommitWarning(context.Background(), fake)
			if tc.want == "" && got != "" || tc.want != "" && !strings.HasPrefix(got, tc.want) {
				t.Fatalf("got %q, want prefix %q", got, tc.want)
			}
			if strings.HasPrefix(tc.want, "dolt.auto-commit is") && !strings.Contains(got, "bd config set dolt.auto-commit on") {
				t.Fatalf("warning names no fix: %q", got)
			}
		})
	}
}

// A bd that fails is a not-checked warning, scrubbed: bd's error can quote a
// remote URL with credentials.
func TestAutoCommitWarningWhenBDFails(t *testing.T) {
	got := intent.AutoCommitWarning(context.Background(), failingBD{})
	if !strings.HasPrefix(got, "dolt.auto-commit not checked: ") || strings.Contains(got, "s3cret") {
		t.Fatalf("got %q", got)
	}
}

type failingBD struct{}

func (failingBD) Run(context.Context, ...string) ([]byte, error) {
	return nil, errors.New("bd config get: exit status 1: remote git+https://me:s3cret@example.invalid/r.git")
}
