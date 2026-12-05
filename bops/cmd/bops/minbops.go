package main

import (
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/extremenelson/beads-ops/bops/internal/config"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/manifest"
)

// gateWarnings are added to this command's document by minBopsGate: a read
// run by a bops older than min_bops still answers, with a warning. run resets
// it for each command.
var gateWarnings []string

// belowMinBops is set by run when minBopsGate let this command through with
// its warning: newEnv then opens run state ReadOnly, so a read or preview by
// a bops older than min_bops leaves the state file byte-identical rather
// than rewrite it without fields this bops does not know. run resets it.
var belowMinBops bool

// runningVersion is this binary's version as `bops version` reports it.
// Tests replace it.
var runningVersion = func() string {
	info, _ := debug.ReadBuildInfo()
	return resolveVersion(version, info)
}

// installHint is the upgrade fix every min_bops message names.
func installHint(min string) string {
	return fmt.Sprintf("upgrade it: go install %s/cmd/bops@v%s (or later)", bopsModule, min)
}

// minBopsGate applies min_bops in .bops.json before a command runs
// (bops-n4r). A write, or a read+sync such as session-start, by a bops older
// than the floor is refused with bops_too_old: an old binary may not honour
// the lock as the ledger expects. A read, or a preview-only command's dry
// run (gateKind), answers with a warning. A bops with
// no version ("dev") cannot be compared, so it runs; doctor says so. A config
// that does not load is left to the command, which reports bad_config.
func minBopsGate(kind string) (warn string, err error) {
	cfg, err := loadConfig()
	if err != nil || cfg.MinBops == "" {
		return "", nil
	}
	running := runningVersion()
	below, known := config.BelowMin(running, cfg.MinBops)
	if !known || !below {
		return "", nil
	}
	msg := fmt.Sprintf("this bops is %s, older than min_bops %s in %s; %s", running, cfg.MinBops, config.RepoFile, installHint(cfg.MinBops))
	if kind == "read" {
		return msg + "; until then this read may not match what the ledger expects, and every write is refused", nil
	}
	return "", &lock.Error{Code: lock.CodeTooOld, Err: errors.New(msg)}
}

// gateKind is the kind minBopsGate applies to this run of c. A preview-only
// command (manifest agents "preview": sweep, reap, gc) run as its dry run
// writes neither the ledger nor a claim ref, and serve-mcp serves it
// read-only, so it is gated as a read: it answers with the warning a read
// gets. The manifest makes such a command's dry-run a bool defaulting to
// true. Every -dry-run or --dry-run in args must say true; any other value,
// one the flag package would reject included, keeps the command's own kind.
// args is scanned whole, past a non-flag argument or "--" and into other
// flags' values, so a run the flag package reads as real is never a read
// (at the cost of refusing a few odd previews, such as --only --dry-run=false).
// --dry-run must stay the only switch from a preview to a real run of such a
// command: another (a flag, an env var, a config key) must be checked here.
func gateKind(c *manifest.Command, args []string) string {
	if !c.PreviewOnly() {
		return c.Kind
	}
	for _, a := range args {
		name, ok := strings.CutPrefix(a, "--")
		if !ok {
			name, ok = strings.CutPrefix(a, "-")
		}
		if !ok {
			continue
		}
		name, val, hasVal := strings.Cut(name, "=")
		if name != "dry-run" {
			continue
		}
		if b, err := strconv.ParseBool(val); hasVal && (err != nil || !b) {
			return c.Kind
		}
	}
	return "read"
}

// minBopsCheck is doctor's bops_version check: a failed check when this bops
// is older than min_bops, a passing one when it meets it, and only a warning
// when it has no version to compare. With no min_bops it adds nothing.
func minBopsCheck(min, running string) (*lock.Check, string) {
	if min == "" {
		return nil, ""
	}
	below, known := config.BelowMin(running, min)
	switch {
	case !known:
		return nil, fmt.Sprintf("min_bops %s is set, but this bops is %q, a build with no version, so it cannot be checked; a release build reports its version", min, running)
	case below:
		return &lock.Check{ID: "bops_version", Status: lock.CheckFail, Code: lock.CodeTooOld,
			Detail: fmt.Sprintf("this bops is %s, older than min_bops %s in %s: every write is refused", running, min, config.RepoFile),
			Next:   installHint(min)}, ""
	}
	return &lock.Check{ID: "bops_version", Status: lock.CheckOK, Detail: fmt.Sprintf("this bops is %s, at least min_bops %s", running, min)}, ""
}
