package intent

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/bdx"
	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// AutoCommitWarning returns doctor's warning when bd's Dolt auto-commit
// policy on this store is not on, and "" when it is. Every ledger push bops
// makes runs bd dolt commit first, which commits the store's whole working
// set: under batch or off, bd writes on other beads that nobody has committed
// yet, a person's or another process's, and a step of another bops command
// on this store, are committed under an auto-generated message and published
// by any bops write. Under on (bd's default) each bd write commits itself and
// nothing is swept up. bd config get reports the policy bd itself would use,
// from config.yaml or BD_DOLT_AUTO_COMMIT in doctor's environment; a value it
// cannot give is a warning that the check did not run.
func AutoCommitWarning(ctx context.Context, bd bdx.Runner) string {
	w, _ := autoCommitPolicy(ctx, bd)
	return w
}

// autoCommitPolicy is AutoCommitWarning's read: the warning, and whether it
// says the policy is batch or off (not that the check could not run).
func autoCommitPolicy(ctx context.Context, bd bdx.Runner) (warning string, notOn bool) {
	raw, err := bd.Run(ctx, "config", "get", "dolt.auto-commit", "--json")
	if err != nil {
		return "dolt.auto-commit not checked: " + lock.Scrub(err.Error()), false
	}
	var v struct {
		Value *string `json:"value"`
	}
	if json.Unmarshal(ledger.Unwrap(raw), &v) != nil || v.Value == nil {
		return "dolt.auto-commit not checked: bd config get dolt.auto-commit --json printed no value bops could read", false
	}
	switch mode := strings.ToLower(strings.TrimSpace(*v.Value)); mode {
	case "on", "": // "": a bd that reports an unset key as empty, whose default is on
		return "", false
	case "batch", "off":
		return "dolt.auto-commit is " + mode + ", not on: every bops ledger push runs bd dolt commit first, which commits the store's whole working set, " +
			"so bd writes on other beads not yet committed (and a step of another bops command on this store) are published under an auto-generated message; " +
			"bops requires on: `bd config set dolt.auto-commit on`, and unset BD_DOLT_AUTO_COMMIT", true
	default:
		return "dolt.auto-commit not checked: bd reported a policy bops does not know (not on, batch or off)", false
	}
}

// warnAutoCommit runs before a ledger push that will commit: the first time
// in this command, it reads the auto-commit policy through e.BD, so from the
// environment this command's own bd calls, and so its bd dolt commit, run
// in (BD_DOLT_AUTO_COMMIT set only for an agent's calls included, which
// doctor run elsewhere does not see), and passes PushWarn doctor's warning
// when the policy is batch or off. The push goes on either way: a warning,
// not a refusal. A policy bd cannot report is doctor's to say, not every
// push's. With no PushWarn there is no one to tell, so bd is not asked. The
// read is stopped after autoCommitReadTimeout (bdx.Exec then gives bd its
// termination grace), so a bd that hangs costs the push that follows
// seconds, not the command's deadline.
func (e *Env) warnAutoCommit(ctx context.Context) {
	if e.PushWarn == nil || e.autoCommitRead {
		return
	}
	e.autoCommitRead = true
	rctx, cancel := context.WithTimeout(ctx, autoCommitReadTimeout)
	defer cancel()
	if w, notOn := autoCommitPolicy(rctx, e.BD); notOn {
		e.PushWarn(w)
	}
}

// autoCommitReadTimeout bounds warnAutoCommit's bd call.
const autoCommitReadTimeout = 5 * time.Second
