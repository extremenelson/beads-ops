// Command bops is the intent-level command layer for beads. See SPEC.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"

	bops "github.com/extremenelson/beads-ops/bops"
	"github.com/extremenelson/beads-ops/bops/internal/bdx"
	"github.com/extremenelson/beads-ops/bops/internal/gen"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/manifest"
)

// version is set by -ldflags "-X main.version=..."; "dev" otherwise.
var version = "dev"

const (
	exitVerdict = 0
	exitCantRun = 1
	exitUsage   = 2
	// exitNegative means bops ran and the answer was no: the bead is someone
	// else's or a precondition failed. `bops claim x && work` must not proceed.
	exitNegative = 3
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "guard" {
		// A hook on every Bash and Monitor call: local, fails open, nothing to stop
		// gently, so a signal ends it at once as before.
		os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
	}
	ctx, stop := interruptible(os.Stderr)
	code := runIn(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// interruptible returns a context the first SIGINT, SIGTERM or SIGHUP cancels. Every
// git and bd call runs under it through proc.Stop, so it gets SIGTERM and can
// clean up (git removes the ref *.lock files it holds) rather than run on
// orphaned, past the deadline that died with bops. The command then reports
// what it got done. A section that finishes a write once started runs
// detached from this context, under its own deadline.
//
// It is signal.NotifyContext with one change: the signals' default action
// is restored before the context is cancelled, not after, so a second
// signal, however soon, ends bops at once.
//
// SIGHUP, a closed terminal, differs twice. A repeat of it does not end bops:
// the kernel and the shell can each send one, and nobody is there to mean
// the second. And where bops starts with it ignored (nohup) it stays ignored.
// SIGQUIT is left to Go, whose stack dump is what it is for: it and SIGKILL
// end bops at once, and the calls it had running, in groups of their own, go
// on without it (bops-9xny).
func interruptible(stderr *os.File) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	if !signal.Ignored(syscall.SIGHUP) {
		// Nothing reads hup: while it is registered, a SIGHUP after sig is
		// stopped is dropped rather than given its default action.
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		signal.Notify(sig, syscall.SIGHUP)
	}
	go func() {
		select {
		case <-sig:
			signal.Stop(sig)
			if isTerminal(stderr) {
				fmt.Fprintln(stderr, "bops: stopping; interrupt again to end it at once")
			}
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, func() { signal.Stop(sig); cancel() }
}

// run runs one command with no signal handling, as tests call it.
func run(args []string, stdout, stderr *os.File) int {
	return runIn(context.Background(), args, stdout, stderr)
}

// runIn runs one command under root, which a signal cancels.
func runIn(root context.Context, args []string, stdout, stderr *os.File) int {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		fmt.Fprintln(stderr, "bops: embedded manifest invalid:", errLine(err))
		return exitCantRun
	}
	if len(args) == 0 {
		usage(stderr, m)
		return exitUsage
	}
	name, rest := args[0], args[1:]
	wantJSON := !isTerminal(stdout)
	for _, a := range rest {
		if a == "--json" {
			wantJSON = true
		}
	}
	ctx, cancel := context.WithTimeout(root, budget(name))
	defer cancel()
	gateWarnings, pushWarnings, belowMinBops = nil, nil, false
	signalled = root
	commandName = name
	if name == "guard" { // a hook on every Bash and Monitor call: no gate, no network, fails open
		return cmdGuard(m, rest, wantJSON, os.Stdin, isTerminal(os.Stdin), stdout, stderr)
	}
	if c, ok := m.Lookup(name); ok && name != "doctor" {
		if warn, err := minBopsGate(gateKind(c, rest)); err != nil {
			if name == "session-start" && slices.Contains(rest, "--hook-json") {
				return emitHook(m, name, "SessionStart", nil, err, stdout, stderr)
			}
			return emit(m, name, wantJSON, nil, err, stdout, stderr)
		} else if warn != "" {
			gateWarnings, belowMinBops = []string{warn}, true
			if !wantJSON {
				fmt.Fprintln(stderr, "warning:", oneLine(warn))
			}
		}
	}

	switch name {
	case "version", "manifest":
		for _, a := range rest {
			if a != "--json" {
				fmt.Fprintf(stderr, "usage: bops %s [--json]\n", name)
				return exitUsage
			}
		}
	}
	switch name {
	case "version":
		return cmdVersion(ctx, m, wantJSON, stdout, stderr)
	case "manifest":
		stdout.Write(bops.ManifestJSON)
		return exitVerdict
	case "gen":
		return cmdGen(m, rest, stdout, stderr)
	case "serve-mcp":
		return cmdServeMCP(root, m, rest, os.Stdin, stdout, stderr)
	case "help", "-h", "--help":
		usage(stdout, m)
		return exitVerdict
	case "next":
		return cmdNext(ctx, m, rest, wantJSON, stdout, stderr)
	case "claim":
		return cmdClaim(ctx, m, rest, wantJSON, stdout, stderr)
	case "land":
		return cmdLand(ctx, m, rest, wantJSON, stdout, stderr)
	case "sweep":
		return cmdSweep(ctx, m, rest, wantJSON, stdout, stderr)
	case "note":
		return cmdNote(ctx, m, rest, wantJSON, stdout, stderr)
	case "renew":
		return cmdRenew(ctx, m, rest, wantJSON, stdout, stderr)
	case "release":
		return cmdRelease(ctx, m, rest, wantJSON, stdout, stderr)
	case "sync":
		return cmdSync(ctx, m, rest, wantJSON, stdout, stderr)
	case "lint":
		return cmdLint(ctx, m, rest, wantJSON, stdout, stderr)
	case "stale":
		return cmdStale(ctx, m, rest, wantJSON, stdout, stderr)
	case "status":
		return cmdStatus(ctx, m, rest, wantJSON, stdout, stderr)
	case "reap":
		return cmdReap(ctx, m, rest, wantJSON, stdout, stderr)
	case "gc":
		return cmdGC(ctx, m, rest, wantJSON, stdout, stderr)
	case "session-start":
		return cmdSessionStart(ctx, m, rest, wantJSON, stdout, stderr)
	case "doctor":
		return cmdDoctor(ctx, m, rest, wantJSON, stdout, stderr)
	case "gates":
		return cmdGates(ctx, m, rest, wantJSON, stdout, stderr)
	case "deps":
		return cmdDeps(ctx, m, rest, wantJSON, stdout, stderr)
	case "history":
		return cmdHistory(ctx, m, rest, wantJSON, stdout, stderr)
	}
	if _, ok := m.Lookup(name); ok {
		fmt.Fprintf(stderr, "bops %s: specified in contract %d but not yet implemented (did NOT run)\n", name, m.Contract)
		return exitCantRun
	}
	fmt.Fprintf(stderr, "bops: unknown command %q\n", name)
	usage(stderr, m)
	return exitUsage
}

// budget bounds a whole command. Each git and bd call has its own, shorter
// limit, so a command that uses the network has room to finish. Cancelling a
// push partway would leave its outcome unknown. A command that ends in a dolt
// push gets the top tier: on a slow or distant Dolt remote one push can take
// well over a minute, and cutting it off leaves the ledger unpushed (and sync,
// its recovery path, would cut off too). note and renew are in that tier for
// the same reason at one remove: neither pushes for its own sake, but either
// settles a release left pending if it finds one, and that settle pushes.
// A command that cannot push stays short, so a hook like session-start still
// fails fast.
//
// The top tier is room, not a promise the push finishes. gc's push and reap's
// release run detached, until this budget's end or 60s from their start,
// whichever is later (intent.pushClock). reap starts no takeover with less than
// reapReserve left, the sum of its four clocks, so that sum has to stay inside
// reap's own 5m: today it is 200s.
func budget(name string) time.Duration {
	switch name {
	case "sweep": // one forge call per landed bead
		return 5 * time.Minute
	case "reap": // a takeover and a release per stale claim
		return 5 * time.Minute
	case "gc": // per orphan or reopened closed bead: a branch listing and a forge search, and the delete
		return 5 * time.Minute
	case "sync", "claim", "release", "land": // each ends in a dolt push; sync is also the recovery path for one left pending
		return 5 * time.Minute
	case "note", "renew": // neither pushes for its own sake, but either settles a release left pending, and that settle pushes
		return 5 * time.Minute
	case "session-start", "doctor", "status": // doctor and status only read; session-start syncs with noPush, so it cannot push either, and as a hook it should fail fast
		return time.Minute
	}
	return 30 * time.Second
}

// isTerminal reports whether f is a character device (stdlib-only; SPEC §11a).
func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func usage(w *os.File, m *manifest.Manifest) {
	fmt.Fprintf(w, "usage: bops <command> [flags]   (contract %d)\n\ncommands:\n", m.Contract)
	for _, c := range m.Commands {
		fmt.Fprintf(w, "  %-14s %s\n", c.Name, c.Intent)
	}
	fmt.Fprintf(w, "  %-14s %s\n  %-14s %s\n", "manifest", "print the embedded commands.json", "gen <target>", "render a binding with [--out <dir>] ("+strings.Join(gen.Targets(), ", ")+"; mcp takes --enable-writes)")
	fmt.Fprintf(w, "  %-14s %s\n", "serve-mcp", "serve the MCP tools on stdio, read-only unless --enable-writes")
}

type versionOut struct {
	Contract int    `json:"contract"`
	Command  string `json:"command"`
	OK       bool   `json:"ok"`
	Bops     string `json:"bops"`
	Bd       string `json:"bd"`
	Backend  string `json:"backend"`
	// Revision, Modified and RevisionTime name the commit this binary was built
	// from (and its commit time), when the go command recorded one (bops-y8x).
	Revision     string `json:"revision"`
	Modified     bool   `json:"modified"`
	RevisionTime string `json:"revision_time"`
	Warning      string `json:"warning,omitempty"`
}

// resolveVersion prefers a version stamped by ldflags, then the module
// version `go install` records, then "dev".
func resolveVersion(stamped string, info *debug.BuildInfo) string {
	if stamped != "dev" || info == nil || info.Main.Version == "" || info.Main.Version == "(devel)" {
		return stamped
	}
	return info.Main.Version
}

func cmdVersion(ctx context.Context, m *manifest.Manifest, asJSON bool, stdout, stderr *os.File) int {
	info, _ := debug.ReadBuildInfo()
	b := vcsOf(info)
	out := versionOut{Contract: m.Contract, Command: "version", OK: true, Bops: resolveVersion(version, info), Revision: b.Revision, Modified: b.Modified, RevisionTime: b.Time}
	v, err := bdx.DetectVersion(ctx, bdx.Exec{})
	switch {
	case errors.Is(err, bdx.ErrNotFound):
		out.Bd, out.Warning = "", "bd not found on PATH"
	case err != nil:
		out.Bd, out.Warning = "", lock.Scrub(err.Error())
	default:
		out.Bd, out.Backend = v.Version, v.Backend
		if !strings.HasPrefix(strings.TrimPrefix(v.Version, "v"), "1.") {
			out.Warning = "bd " + v.Version + " is outside the tested range (>= 1.3)"
		}
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
	} else {
		line := textLine // bd and backend are bd's own output: one line each
		fmt.Fprintf(stdout, "bops=%s\ncontract=%d\nbd=%s\nbackend=%s\nrevision=%s\nmodified=%t\nrevision_time=%s\n", line(out.Bops), out.Contract, line(out.Bd), line(out.Backend), line(out.Revision), out.Modified, line(out.RevisionTime))
		if out.Warning != "" {
			fmt.Fprintln(stderr, "warning:", oneLine(out.Warning))
		}
	}
	return exitVerdict
}

func cmdGen(m *manifest.Manifest, rest []string, stdout, stderr *os.File) int {
	if len(rest) == 0 || rest[0] == "--list" {
		fmt.Fprintln(stdout, strings.Join(gen.Targets(), "\n"))
		return exitVerdict
	}
	target, out, writes := rest[0], "", false
	for args := rest[1:]; len(args) > 0; args = args[1:] {
		switch a := args[0]; {
		case a == "--out" && len(args) > 1:
			out, args = args[1], args[1:]
		case strings.HasPrefix(a, "--out="):
			out = strings.TrimPrefix(a, "--out=")
		case a == "--enable-writes" && target == "mcp":
			writes = true
		default:
			fmt.Fprintln(stderr, "usage: bops gen <target> [--out <dir>]   (mcp also takes --enable-writes)")
			return exitUsage
		}
	}
	g, ok := gen.Lookup(target)
	if writes {
		g = func(m *manifest.Manifest) ([]gen.File, error) { return gen.MCP(m, true) }
	}
	if !ok {
		fmt.Fprintf(stderr, "bops gen: unknown target %q (have: %s)\n", target, strings.Join(gen.Targets(), ", "))
		return exitUsage
	}
	// The agent skills name the repo's branch_pattern, read from the
	// .bops.json of the repo gen runs in (bops-onn).
	if target == "cc" || target == "codex" {
		cfg, err := loadConfig()
		if err != nil {
			fmt.Fprintln(stderr, "bops gen:", errLine(err))
			return exitCantRun
		}
		o := gen.Options{Branch: cfg.BranchPattern}
		if target == "cc" {
			g = func(m *manifest.Manifest) ([]gen.File, error) { return gen.CCWith(m, o) }
		} else {
			g = func(m *manifest.Manifest) ([]gen.File, error) { return gen.CodexWith(m, o) }
		}
	}
	files, err := g(m)
	if err != nil {
		fmt.Fprintln(stderr, "bops gen:", errLine(err))
		return exitCantRun
	}
	if out == "" {
		if len(files) != 1 {
			fmt.Fprintf(stderr, "bops gen %s: writes %d files; pass --out <dir>\n", target, len(files))
			return exitUsage
		}
		stdout.Write(files[0].Data)
		return exitVerdict
	}
	for _, f := range files {
		p := filepath.Join(out, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			fmt.Fprintln(stderr, "bops gen:", errLine(err))
			return exitCantRun
		}
		if err := os.WriteFile(p, f.Data, 0o644); err != nil {
			fmt.Fprintln(stderr, "bops gen:", errLine(err))
			return exitCantRun
		}
		fmt.Fprintln(stdout, p)
	}
	return exitVerdict
}
