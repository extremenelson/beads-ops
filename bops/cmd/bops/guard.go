package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/gen"
	"github.com/extremenelson/beads-ops/bops/internal/guard"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/manifest"
)

// GuardOut is the `guard` output: whether the command holds a raw bd claim
// that the claim lock refuses, or a real reap or gc or a person-only
// argument (claim --force), a person's to run.
type GuardOut struct {
	Refused  bool     `json:"refused"`
	Matched  string   `json:"matched"`
	Use      string   `json:"use"`
	Reason   string   `json:"reason"`
	Warnings []string `json:"warnings"`
}

// guardMaxInput caps what guard reads; a hook payload past it is allowed.
const guardMaxInput = 1 << 20

// hookPayload is the part of Claude Code's PreToolUse input guard reads.
type hookPayload struct {
	ToolName  string `json:"tool_name"`
	ToolInput struct {
		Command string `json:"command"`
	} `json:"tool_input"`
	Cwd string `json:"cwd"`
}

// cmdGuard checks a shell command for bd update --claim, bd ready --claim,
// bd reclaim, bops reap or gc --dry-run=false and an argument the manifest
// leaves to a person (claim --force). It reads the command as
// text, or with --hook-json Claude Code's PreToolUse payload, and refuses
// the first three while the repo's claim lock is on (reap and gc need it on
// anyway), and the person-only argument in any lock mode.
// It fails open: whatever stops it from deciding (unreadable input or
// config) allows the command. A bug in the guard (a panic) fails open for
// the least it can: one simple command it panics on counts as no hit and
// the rest of the line is still checked, and a panic anywhere else allows
// the command; either way, in both modes, it answers with a warning naming
// the bug. With --hook-json it always exits 0 and prints a deny decision
// only when it refuses; an allowed command prints nothing on stdout, so
// Claude Code's own permission prompt still applies, and the warnings go to
// stderr.
func cmdGuard(m *manifest.Manifest, args []string, asJSON bool, stdin io.Reader, stdinTTY bool, stdout, stderr *os.File) (code int) {
	fs := newFlagSet("guard", stderr)
	file := fs.String("file", "", "read the command from this file instead of stdin")
	hook := fs.Bool("hook-json", false, "read Claude Code's PreToolUse payload and answer as its hook")
	fs.Bool("json", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || (*hook && *file != "") {
		fmt.Fprintln(stderr, "usage: bops guard [--file <path>] | bops guard --hook-json   (command, or the hook payload, from stdin)")
		if *hook {
			return exitVerdict // a hook that cannot run allows
		}
		return exitUsage
	}
	if *hook {
		defer func() { // fail open, even on a bug guardCheck does not catch
			if r := recover(); r != nil {
				fmt.Fprintln(stderr, "bops guard:", oneLine(guardBug(nil, r)))
				code = exitVerdict
			}
		}()
		cmd, cwd, ok := readHookPayload(stdin)
		if !ok {
			return exitVerdict
		}
		out := guardCheck(m, cmd, cwd)
		for _, w := range out.Warnings {
			if strings.HasPrefix(w, guardBugPrefix) { // the hook shows stderr only in verbose mode
				fmt.Fprintln(stderr, "bops guard:", oneLine(w))
			}
		}
		if out.Refused {
			_ = json.NewEncoder(stdout).Encode(map[string]any{"hookSpecificOutput": map[string]any{
				"hookEventName":            "PreToolUse",
				"permissionDecision":       "deny",
				"permissionDecisionReason": out.Reason,
			}})
		}
		return exitVerdict
	}

	var r io.Reader = stdin
	if *file != "" && *file != "-" {
		f, err := os.Open(*file)
		if err != nil {
			fmt.Fprintln(stderr, "bops guard:", errLine(err))
			return exitUsage
		}
		defer f.Close()
		r = f
	} else if *file == "" && stdinTTY {
		fmt.Fprintln(stderr, "bops guard: give the command on stdin or with --file")
		return exitUsage
	}
	b, err := io.ReadAll(io.LimitReader(r, guardMaxInput+1))
	if err != nil {
		return emit(m, "guard", asJSON, nil, err, stdout, stderr)
	}
	if len(b) > guardMaxInput {
		out := &GuardOut{Warnings: []string{"command longer than 1 MiB: not checked, allowed"}}
		return emit(m, "guard", asJSON, out, nil, stdout, stderr)
	}
	wd, _ := os.Getwd()
	return emit(m, "guard", asJSON, guardCheck(m, string(b), wd), nil, stdout, stderr)
}

// readHookPayload returns the shell command and directory of a PreToolUse
// payload, or false for anything else. Any tool whose input has a string
// command counts (Bash, Monitor): the hook's matcher picks the tools.
func readHookPayload(r io.Reader) (cmd, cwd string, ok bool) {
	b, err := io.ReadAll(io.LimitReader(r, guardMaxInput+1))
	if err != nil || len(b) > guardMaxInput {
		return "", "", false
	}
	var p hookPayload
	if json.Unmarshal(b, &p) != nil || p.ToolName == "" || p.ToolInput.Command == "" {
		return "", "", false
	}
	if p.Cwd == "" {
		p.Cwd, _ = os.Getwd()
	}
	return p.ToolInput.Command, p.Cwd, true
}

// guardGitWait bounds the one git call guard makes, so a stuck git cannot
// hold up the agent's shell call; past it, guard uses dir as the root.
const guardGitWait = 2 * time.Second

// guardRoot is worktreeRoot with a time limit. It also returns the main
// checkout of a linked worktree (the parent of git's common dir), where bd
// finds the ledger when the worktree has no .beads of its own; that is root
// itself in a main checkout or outside git.
func guardRoot(dir string) (root, main string) {
	ctx, cancel := context.WithTimeout(context.Background(), guardGitWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel", "--git-common-dir")
	cmd.WaitDelay = guardGitWait // a child holding stdout cannot outlast the kill
	out, err := cmd.Output()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if err != nil || len(lines) != 2 || lines[0] == "" {
		return dir, dir
	}
	root, common := lines[0], lines[1]
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	return root, filepath.Dir(common)
}

func hasBeads(dir string) bool {
	fi, err := os.Stat(filepath.Join(dir, ".beads"))
	return err == nil && fi.IsDir()
}

// guardInspect is guard.InspectManifest; a test swaps in one that panics.
var guardInspect = guard.InspectManifest

// guardBugPrefix starts the warning for a bug in the guard.
const guardBugPrefix = "guard bug (please report it): "

// guardBug is the warning for a panic the guard recovered from, b, or for
// one, v, it caught outside the per-command recovery (b nil).
func guardBug(b *guard.Bug, v any) string {
	switch {
	case b == nil:
		return guardBugPrefix + "the check panicked (" + textLine(fmt.Sprint(v)) + "), so the command is allowed"
	case b.Step == guard.StepSplit:
		return guardBugPrefix + "splitting `" + textLine(b.Command) + "` into commands panicked (" + textLine(b.Panic) + "), so none of it was checked"
	case b.Step == guard.StepPipe:
		return guardBugPrefix + "settling the stdin of `" + textLine(b.Command) + "` panicked (" + textLine(b.Panic) + "), so a script it reads or hands to the next stage may not have been checked (its words and the rest of the line were)"
	}
	return guardBugPrefix + "reading `" + textLine(b.Command) + "` panicked (" + textLine(b.Panic) + "), so that command, and any script it runs, was not checked (the rest of the line was)"
}

// guardCheck refuses a person-only argument in cmd in any beads ledger (the
// worktree holding dir, or its main checkout, has .beads), whatever
// lock.mode is, and a raw claim or a real reap or gc when the claim lock is
// on. Anything else allows: no .beads (not a ledger, so bd would not claim
// here and reap and gc fail anyway), lock.mode none for a raw claim, reap or
// gc (reap and gc refuse to run there), or a config it cannot load, each
// with a warning. A guard bug it recovered from is a warning too;
// a panic outside the per-command recovery allows the command.
func guardCheck(m *manifest.Manifest, cmd, dir string) (out *GuardOut) {
	out = &GuardOut{Warnings: []string{}}
	defer func() { // allow, keeping what was found for the report
		if r := recover(); r != nil {
			out.Refused, out.Use, out.Reason = false, "", ""
			out.Warnings = append(out.Warnings, guardBug(nil, r))
		}
	}()
	res := guardInspect(m, cmd)
	for i := range res.Bugs {
		out.Warnings = append(out.Warnings, guardBug(&res.Bugs[i], nil))
	}
	if !res.Found {
		return out
	}
	hit := res.Hit
	out.Matched = hit.Matched
	root, main := guardRoot(dir)
	if !hasBeads(root) && !hasBeads(main) {
		out.Warnings = append(out.Warnings, "no .beads directory in "+root+": not a beads ledger, so the command is allowed")
		return out
	}
	cfg, err := configAt(root)
	if err != nil {
		var le *lock.Error
		if errors.As(err, &le) {
			err = le.Err
		}
		out.Warnings = append(out.Warnings, "config not loaded, so the command is allowed: "+strings.SplitN(lock.Scrub(err.Error()), "\n", 2)[0])
		return out
	}
	// A person-only argument is refused whatever lock.mode is: a takeover is
	// a person's under every mode (PROCESS §12).
	if cfg.LockOff() && hit.Arg == "" && !hit.FailClosed() {
		// The line's first hit is a lock-gated one, allowed here; a person-only
		// argument or a part the guard cannot read, later on it, is still refused.
		p := guard.InspectPersonOnly(m, cmd)
		for i := range p.Bugs { // the commands after the first hit are read only here
			if w := guardBug(&p.Bugs[i], nil); !slices.Contains(out.Warnings, w) {
				out.Warnings = append(out.Warnings, w)
			}
		}
		if p.Found && (p.Hit.Arg != "" || p.Hit.FailClosed()) {
			hit = p.Hit
			out.Matched = hit.Matched
		}
	}
	if cfg.LockOff() && hit.Arg == "" && !hit.FailClosed() {
		if hit.Preview != "" {
			out.Warnings = append(out.Warnings, "lock.mode is none, so the command is allowed: bops "+hit.Preview+" refuses to run without the claim lock")
		} else {
			out.Warnings = append(out.Warnings, lock.OffWarning)
		}
		return out
	}
	out.Refused = true
	out.Use = hit.Use
	if hit.Preview != "" { // the command to hand a person, as the MCP refusal names it
		if c, ok := m.Lookup(hit.Preview); ok {
			out.Use = fmt.Sprintf("bops %s (a preview), then hand a person %s", c.Name, gen.RealRun(c))
		}
	}
	out.Reason = fmt.Sprintf("bops guard: `%s` %s, so this repo refuses it. Use: %s.", hit.Matched, hit.Why, out.Use)
	return out
}
