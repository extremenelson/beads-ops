package intent

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/extremenelson/beads-ops/bops/internal/bdx"
	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// ledgerCommitLimit is the commit count past which PROCESS §8 says to squash
// the ledger's history: a push is estimated to reach 60 s there (bops-ghcs).
const ledgerCommitLimit = 2000

// LedgerCommitsWarning returns doctor's warning when this clone's ledger holds
// more than ledgerCommitLimit Dolt commits, and "" when it does not. Every bd
// write is a commit, and pushes slow down as they pile up. The squash is a
// lead's, by hand, with every clone taking part, so bops only points at the
// steps. bd flatten --dry-run counts the commits and changes nothing. A count
// bd cannot give is a warning that says so, never a small ledger; a ledger has
// at least its initial commit, so a count below 1 is not a count.
func LedgerCommitsWarning(ctx context.Context, bd bdx.Runner) string {
	raw, err := bd.Run(ctx, "flatten", "--dry-run", "--json")
	if err != nil {
		return "ledger commit count unknown: " + lock.Scrub(err.Error())
	}
	var v struct {
		Count *int `json:"commit_count"`
	}
	if json.Unmarshal(ledger.Unwrap(raw), &v) != nil || v.Count == nil || *v.Count < 1 {
		return "ledger commit count unknown: bd flatten --dry-run --json printed no count bops could read"
	}
	if *v.Count <= ledgerCommitLimit {
		return ""
	}
	return fmt.Sprintf("ledger has %d Dolt commits, more than %d: every bd write adds one, and pushes slow down as they grow; a lead squashes the history by the steps in PROCESS §8 (docs/PROCESS.md in beads-ops), with every clone taking part: never run bd flatten --force on its own", *v.Count, ledgerCommitLimit)
}
