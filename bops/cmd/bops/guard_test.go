package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	bops "github.com/extremenelson/beads-ops/bops"
	"github.com/extremenelson/beads-ops/bops/internal/gen"
	"github.com/extremenelson/beads-ops/bops/internal/guard"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/manifest"
)

// ledgerDir is configDir with a .beads directory, so guard treats the
// directory as a beads ledger.
func ledgerDir(t *testing.T, repoJSON string) string {
	t.Helper()
	configDir(t, repoJSON)
	dir, _ := os.Getwd()
	if err := os.Mkdir(filepath.Join(dir, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// otherLedger makes a second ledger directory, with .bops.json set to
// repoJSON.
func otherLedger(t *testing.T, repoJSON string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".bops.json"), []byte(repoJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func payload(t *testing.T, tool, command, cwd string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": tool, "tool_input": map[string]string{"command": command}, "cwd": cwd})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// runGuard runs `bops guard args...` with stdin and returns its exit code,
// stdout and stderr.
func runGuard(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	stdout, _ := os.CreateTemp(t.TempDir(), "out")
	stderr, _ := os.CreateTemp(t.TempDir(), "err")
	code := cmdGuard(m, args, true, strings.NewReader(stdin), false, stdout, stderr)
	return code, string(must(os.ReadFile(stdout.Name()))), string(must(os.ReadFile(stderr.Name())))
}

type denial struct {
	H struct {
		Event    string `json:"hookEventName"`
		Decision string `json:"permissionDecision"`
		Reason   string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

// With the lock on, a raw claim, or a real reap or gc, gets a deny decision
// naming the bops command to use, and exit 0 so Claude Code reads it. No
// reason steers the agent to a takeover (claim --force, a real reap or gc)
// of its own.
func TestGuardHookDeniesRawClaims(t *testing.T) {
	dir := ledgerDir(t, "")
	for cmd, use := range map[string]string{
		"bd update bops-1 --claim": "Use: bops claim <id>; a claim someone else holds, even a stale one, is a person's",
		"bd reclaim":               "Use: bops stale or bops reap (a preview)",
		"bd ready --claim --json":  "bops next, then bops claim <id>",
		// a script fed to a shell on stdin
		"bash <<'EOF'\nbd reclaim\nEOF":              "Use: bops stale or bops reap (a preview)",
		"sh -s <<EOF\nbd update bops-1 --claim\nEOF": "Use: bops claim <id>;",
		// a script another program pipes in, a group reads, or a
		// substitution builds; a quoted word that looks like a redirect; a
		// heredoc in backticks; a trailing command after nested heredocs
		"echo 'bd reclaim' | sh":                                         "Use: bops stale or bops reap (a preview)",
		"printf '%s\\n' 'bd update bops-1 --claim' | bash":               "Use: bops claim <id>;",
		"{ sh; } <<EOF\nbd reclaim\nEOF":                                 "Use: bops stale or bops reap (a preview)",
		"( sh ) <<EOF\nbd reclaim\nEOF":                                  "Use: bops stale or bops reap (a preview)",
		"cat <<EOF | (cd x && sh)\nbd reclaim\nEOF":                      "Use: bops stale or bops reap (a preview)",
		"cat <<EOF | tee /dev/null | sh\nbd reclaim\nEOF":                "Use: bops stale or bops reap (a preview)",
		"bash -c \"$(cat <<'EOF'\nbd reclaim\nEOF\n)\"":                  "Use: bops stale or bops reap (a preview)",
		"sh -c '2>/dev/null bd reclaim'":                                 "Use: bops stale or bops reap (a preview)",
		"x=`cat <<'EOF'\nhi\nEOF`\nbd reclaim":                           "Use: bops stale or bops reap (a preview)",
		nestedHeredocs(20, strings.Repeat("x ", 50000)) + "\nbd reclaim": "Use: bops stale or bops reap (a preview)",
		// a real reap or gc is a person's (PROCESS §12)
		"bops reap --dry-run=false --only b-1@r":   "`bops reap --dry-run=false` is a person's to run, not an agent's",
		"bops gc --dry-run false":                  "`bops gc --dry-run=false` is a person's to run, not an agent's",
		"bash -c 'bops gc --dry-run=0'":            "Use: bops gc (a preview), then hand a person",
		"bash <<'EOF'\nbops reap --dry-run=f\nEOF": "Use: bops reap (a preview), then hand a person",
	} {
		for _, tool := range []string{"Bash", "Monitor"} {
			code, out, _ := runGuard(t, payload(t, tool, cmd, dir), "--hook-json")
			var d denial
			if err := json.Unmarshal([]byte(out), &d); err != nil {
				t.Fatalf("%s %q: %v: %q", tool, cmd, err, out)
			}
			if code != exitVerdict || d.H.Event != "PreToolUse" || d.H.Decision != "deny" || !strings.Contains(d.H.Reason, use) {
				t.Errorf("%s %q: exit %d, %+v; want deny naming %q", tool, cmd, code, d.H, use)
			}
			if strings.Contains(d.H.Reason, "--force") || strings.Contains(d.H.Reason, "then bops reap --dry-run=false") {
				t.Errorf("%s %q: reason %q steers the agent to a takeover", tool, cmd, d.H.Reason)
			}
		}
	}
}

// Anything else prints nothing (never an allow decision, which would skip
// the permission prompt) and exits 0: other commands, other tools, and raw
// claims while lock.mode is none.
func TestGuardHookAllows(t *testing.T) {
	on := ledgerDir(t, "")
	off := otherLedger(t, `{"lock":{"mode":"none"}}`)
	notLedger := t.TempDir()
	for name, in := range map[string]string{
		"bops claim":        payload(t, "Bash", "bops claim bops-1", on),
		"other bd update":   payload(t, "Bash", "bd update bops-1 --status open", on),
		"quoted":            payload(t, "Bash", "git commit -m 'never bd reclaim'", on),
		"no command":        `{"tool_name":"Edit","tool_input":{"file_path":"bd reclaim"},"cwd":"` + on + `"}`,
		"command not text":  `{"tool_name":"Monitor","tool_input":{"command":["bd","reclaim"]},"cwd":"` + on + `"}`,
		"no tool name":      `{"tool_input":{"command":"bd reclaim"},"cwd":"` + on + `"}`,
		"heredoc as data":   payload(t, "Monitor", "cat <<'EOF'\nbd reclaim\nEOF", on),
		"lock off: update":  payload(t, "Bash", "bd update bops-1 --claim", off),
		"lock off: reclaim": payload(t, "Bash", "bd reclaim", off),
		"no .beads":         payload(t, "Bash", "bd reclaim", notLedger),
		"help":              payload(t, "Bash", "bd reclaim --help", on),
		"reap preview":      payload(t, "Bash", "bops reap --only b-1", on),
		"gc preview":        payload(t, "Bash", "bops gc --dry-run=true", on),
		"lock off: reap":    payload(t, "Bash", "bops reap --dry-run=false", off),
	} {
		if code, out, _ := runGuard(t, in, "--hook-json"); code != exitVerdict || out != "" {
			t.Errorf("%s: exit %d, stdout %q; want 0 and nothing", name, code, out)
		}
	}
}

// Whatever stops the guard deciding allows the command: a payload that is
// not JSON, an empty one, a config bops refuses, and bad flags.
func TestGuardHookFailsOpen(t *testing.T) {
	on := ledgerDir(t, "")
	bad := otherLedger(t, `{"lock":{"mode":"bogus"}}`)
	for name, tc := range map[string]struct {
		stdin string
		args  []string
	}{
		"not json":   {"bd reclaim", []string{"--hook-json"}},
		"empty":      {"", []string{"--hook-json"}},
		"bad config": {payload(t, "Bash", "bd reclaim", bad), []string{"--hook-json"}},
		"bad flag":   {payload(t, "Bash", "bd reclaim", on), []string{"--hook-json", "--nope"}},
		"oversized":  {`{"tool_name":"Bash","tool_input":{"command":"bd reclaim` + strings.Repeat(" ", guardMaxInput) + `"}}`, []string{"--hook-json"}},
	} {
		if code, out, _ := runGuard(t, tc.stdin, tc.args...); code != exitVerdict || out != "" {
			t.Errorf("%s: exit %d, stdout %q; want 0 and nothing", name, code, out)
		}
	}
}

// Without --hook-json, guard reads the command as text and answers as a
// read: exit 0 with refused, matched and use; a config it cannot load allows
// with a warning.
func TestGuardPlain(t *testing.T) {
	ledgerDir(t, "")
	code, out, _ := runGuard(t, "bd update x --claim\n")
	var got GuardOut
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %q", err, out)
	}
	if code != exitVerdict || !got.Refused || got.Matched != "bd update --claim" || !strings.HasPrefix(got.Use, "bops claim") {
		t.Fatalf("exit %d: %+v", code, got)
	}

	code, out, _ = runGuard(t, "bd show x")
	got = GuardOut{}
	_ = json.Unmarshal([]byte(out), &got)
	if code != exitVerdict || got.Refused || got.Matched != "" {
		t.Fatalf("exit %d: %+v", code, got)
	}

	if err := os.WriteFile(".bops.json", []byte(`{"lock":{"mode":"bogus"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, _ = runGuard(t, "bd reclaim")
	got = GuardOut{}
	_ = json.Unmarshal([]byte(out), &got)
	if code != exitVerdict || got.Refused || got.Matched != "bd reclaim" || len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "allowed") {
		t.Fatalf("bad config: exit %d: %+v", code, got)
	}

	if code, _, _ := runGuard(t, "", "--hook-json", "--file", "x"); code != exitVerdict {
		t.Errorf("--hook-json with --file: exit %d, want 0 (a hook that cannot run allows)", code)
	}
	if code, _, _ := runGuard(t, "", "--file", filepath.Join(t.TempDir(), "missing")); code != exitUsage {
		t.Errorf("missing --file: exit %d, want usage", code)
	}
}

// The generated hook command, run by a shell as Claude Code runs it: with
// bops on PATH it denies a raw claim; with no bops it exits 0 and prints
// nothing, so the call goes ahead.
func TestGeneratedGuardHook(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	files, err := gen.CC(m)
	if err != nil {
		t.Fatal(err)
	}
	var hookCmd string
	for _, f := range files {
		if f.Path == "guard-hooks.json" {
			var h struct {
				Hooks map[string][]struct {
					Matcher string
					Hooks   []struct{ Command string }
				}
			}
			if err := json.Unmarshal(f.Data, &h); err != nil {
				t.Fatal(err)
			}
			g := h.Hooks["PreToolUse"]
			if len(h.Hooks) != 1 || len(g) != 1 || g[0].Matcher != "Bash|Monitor" || len(g[0].Hooks) != 1 {
				t.Fatalf("guard-hooks.json = %s", f.Data)
			}
			hookCmd = g[0].Hooks[0].Command
		}
	}
	if hookCmd == "" {
		t.Fatal("gen cc wrote no guard-hooks.json")
	}

	binDir := t.TempDir()
	if out, err := exec.Command("go", "build", "-o", filepath.Join(binDir, "bops"), ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	dir := ledgerDir(t, "")
	shellTool := func(path, tool string) (int, string) {
		c := exec.Command("/bin/sh", "-c", hookCmd)
		c.Env = append(os.Environ(), "PATH="+path)
		c.Stdin = strings.NewReader(payload(t, tool, "bd reclaim", dir))
		out, err := c.Output()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return code, string(out)
	}
	for _, tool := range []string{"Bash", "Monitor"} { // every tool the matcher names
		if code, out := shellTool(binDir, tool); code != 0 || !strings.Contains(out, `"permissionDecision":"deny"`) {
			t.Errorf("%s with bops: exit %d, stdout %q; want a deny", tool, code, out)
		}
	}
	if code, out := shellTool(t.TempDir(), "Bash"); code != 0 || out != "" {
		t.Errorf("without bops: exit %d, stdout %q; want 0 and nothing (fail open)", code, out)
	}
}

// With lock.mode none, a raw claim is matched but allowed, and the result
// says why; without .beads it is allowed as not a ledger.
func TestGuardPlainAllowsWithAReason(t *testing.T) {
	ledgerDir(t, `{"lock":{"mode":"none"}}`)
	_, out, _ := runGuard(t, "bd reclaim")
	var got GuardOut
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %q", err, out)
	}
	if got.Refused || got.Matched != "bd reclaim" || len(got.Warnings) != 1 || got.Warnings[0] != lock.OffWarning {
		t.Fatalf("lock off: %+v", got)
	}

	configDir(t, "")
	_, out, _ = runGuard(t, "bd reclaim")
	got = GuardOut{}
	_ = json.Unmarshal([]byte(out), &got)
	if got.Refused || got.Matched != "bd reclaim" || len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "no .beads") {
		t.Fatalf("no .beads: %+v", got)
	}
}

// A linked worktree with no .beads of its own (a gitignored ledger) is still
// guarded when its main checkout has one.
func TestGuardFindsTheLedgerOfALinkedWorktree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	configDir(t, "")
	mainDir, _ := os.Getwd()
	git := func(dir string, args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", dir}, args...)...)
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git(mainDir, "init", "-q")
	git(mainDir, "commit", "-q", "--allow-empty", "-m", "x")
	if err := os.Mkdir(filepath.Join(mainDir, ".beads"), 0o755); err != nil { // untracked, as when gitignored
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "wt")
	git(mainDir, "worktree", "add", "-q", wt)
	code, out, _ := runGuard(t, payload(t, "Bash", "bd reclaim", wt), "--hook-json")
	if code != exitVerdict || !strings.Contains(out, `"deny"`) {
		t.Fatalf("exit %d, stdout %q; want a deny", code, out)
	}
}

// A refused real reap or gc names the command to hand a person as the MCP
// refusal does (gen.RealRun), so gc's hint covers a --ref-sha preview too.
func TestGuardRealRunHintMatchesMCP(t *testing.T) {
	ledgerDir(t, "")
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	for cmd, name := range map[string]string{"bops reap --dry-run=false": "reap", "bops gc --ref-sha abc --dry-run=false": "gc"} {
		_, out, _ := runGuard(t, cmd)
		var got GuardOut
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("%q: %v: %q", cmd, err, out)
		}
		c, _ := m.Lookup(name)
		if !got.Refused || !strings.HasPrefix(got.Use, "bops "+name+" (a preview), then hand a person ") || !strings.HasSuffix(got.Use, gen.RealRun(c)) || !strings.Contains(got.Reason, gen.RealRun(c)) {
			t.Errorf("%q: %+v; want the hint to name %q", cmd, got, gen.RealRun(c))
		}
	}
}

// Under lock.mode none a real reap or gc is allowed (each refuses to run
// without the lock), with a warning that says so rather than the claims one.
func TestGuardLockOffRealRunWarning(t *testing.T) {
	ledgerDir(t, `{"lock":{"mode":"none"}}`)
	_, out, _ := runGuard(t, "bops gc --dry-run=false")
	var got GuardOut
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %q", err, out)
	}
	if got.Refused || got.Matched != "bops gc --dry-run=false" || len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "bops gc refuses to run without the claim lock") {
		t.Fatalf("%+v", got)
	}
}

// An agent's claim --force (an agents "none" argument) is denied in the
// hook with the person-runs-it reason, naming the command a person runs;
// --force=false and claim --resume are allowed.
func TestGuardHookDeniesClaimForce(t *testing.T) {
	dir := ledgerDir(t, "")
	for _, cmd := range []string{"bops claim b-1 --force", "bops claim b-1 --force=true", "bops claim b-1 -force"} {
		code, out, _ := runGuard(t, payload(t, "Bash", cmd, dir), "--hook-json")
		var d denial
		if err := json.Unmarshal([]byte(out), &d); err != nil {
			t.Fatalf("%q: %v: %q", cmd, err, out)
		}
		want := "bops guard: `bops claim --force` is a person's to run, not an agent's: agents never pass --force (PROCESS §12), so this repo refuses it. Use: tell a person; they run bops claim <id> --force."
		if code != exitVerdict || d.H.Decision != "deny" || d.H.Reason != want {
			t.Errorf("%q: exit %d, %+v; want deny %q", cmd, code, d.H, want)
		}
	}
	for _, cmd := range []string{"bops claim b-1 --force=false", "bops claim b-1 --resume", "bops claim b-1"} {
		if code, out, _ := runGuard(t, payload(t, "Bash", cmd, dir), "--hook-json"); code != exitVerdict || out != "" {
			t.Errorf("%q: exit %d, stdout %q; want allowed, printing nothing", cmd, code, out)
		}
	}
}

// A person-only argument is refused under lock.mode none wherever it sits
// on the line, after an allowed raw claim, reap or gc too, and through the
// hook; the allowed one alone is still allowed.
func TestGuardLockOffRefusesPersonOnlyAfterAllowedHit(t *testing.T) {
	off := otherLedger(t, `{"lock":{"mode":"none"}}`)
	for _, cmd := range []string{
		"bops claim b-1 --force",
		"bd update b-1 --claim; bops claim b-1 --force",
		"bops reap --dry-run=false; bops claim b-1 --force",
		"bops claim b-1 --force; bd update b-1 --claim",
	} {
		code, out, _ := runGuard(t, payload(t, "Bash", cmd, off), "--hook-json")
		var d denial
		if err := json.Unmarshal([]byte(out), &d); err != nil {
			t.Fatalf("%q: %v: %q", cmd, err, out)
		}
		if code != exitVerdict || d.H.Decision != "deny" || !strings.Contains(d.H.Reason, "`bops claim --force` is a person's") {
			t.Errorf("%q: exit %d, %+v; want a claim --force denial", cmd, code, d.H)
		}
	}
	for _, cmd := range []string{"bd update b-1 --claim", "bops reap --dry-run=false", "bd update b-1 --claim; bops claim b-1 --force=false"} {
		if code, out, _ := runGuard(t, payload(t, "Bash", cmd, off), "--hook-json"); code != exitVerdict || out != "" {
			t.Errorf("%q: exit %d, stdout %q; want allowed, printing nothing", cmd, code, out)
		}
	}
}

// Under lock.mode none the guard still refuses a person-only argument
// (claim --force), as PROCESS §12 makes a takeover a person's in any mode.
func TestGuardLockOffRefusesPersonOnly(t *testing.T) {
	ledgerDir(t, `{"lock":{"mode":"none"}}`)
	_, out, _ := runGuard(t, "bops claim b-1 --force")
	var got GuardOut
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %q", err, out)
	}
	if !got.Refused || got.Matched != "bops claim --force" || got.Reason == "" || len(got.Warnings) != 0 {
		t.Fatalf("%+v", got)
	}
	_, out, _ = runGuard(t, "bops claim b-1 --force=false")
	got = GuardOut{}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %q", err, out)
	}
	if got.Refused {
		t.Fatalf("--force=false refused: %+v", got)
	}
}

// Under lock.mode none a line the guard cannot read (a fail-closed hit) is
// refused as with the lock on, since it may hide a claim --force; a readable
// raw claim is still allowed.
func TestGuardLockOffRefusesUnreadableLine(t *testing.T) {
	ledgerDir(t, `{"lock":{"mode":"none"}}`)
	for _, cmd := range []string{
		"cat <<$(x)\nbops claim x --force",
		"bd update b-1 --claim; cat <<$(x)\nbops claim x --force",
		"a=(x <<y)\nbops claim x --force",
	} {
		_, out, _ := runGuard(t, cmd)
		var got GuardOut
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("%q: %v: %q", cmd, err, out)
		}
		if !got.Refused || got.Reason == "" {
			t.Errorf("%q: %+v; want refused", cmd, got)
		}
	}
	_, out, _ := runGuard(t, "bd update b-1 --claim")
	var got GuardOut
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %q", err, out)
	}
	if got.Refused {
		t.Fatalf("readable raw claim refused: %+v", got)
	}
}

// guard reads its bops rules from the manifest it is given, the one runIn
// parsed, so an argument marked agents "none" there is refused.
func TestGuardReadsTheGivenManifest(t *testing.T) {
	ledgerDir(t, "")
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	rel, _ := m.Lookup("release")
	rel.Args["wipe"] = manifest.Arg{Type: "bool", Default: false, Agents: "none"}
	got := guardCheck(m, "bops release b-1 --wipe", t.TempDir())
	if got.Matched != "bops release --wipe" {
		t.Fatalf("%+v; want the given manifest's release --wipe found", got)
	}
}

// swapInspect makes guard read commands with inspect until the test ends.
func swapInspect(t *testing.T, inspect func(string) guard.Result) {
	t.Helper()
	old := guardInspect
	guardInspect = func(_ *manifest.Manifest, cmd string) guard.Result { return inspect(cmd) }
	t.Cleanup(func() { guardInspect = old })
}

// A guard bug the check recovered from (one command it panicked on) is a
// warning naming the bug in both modes, and the rest of the line still
// decides: here a later raw claim is refused.
func TestGuardReportsARecoveredBug(t *testing.T) {
	dir := ledgerDir(t, "")
	swapInspect(t, func(cmd string) guard.Result {
		r := guard.Inspect(cmd)
		r.Bugs = append(r.Bugs, guard.Bug{Command: "boom\x1b[2J", Panic: "injected\npanic"})
		return r
	})
	code, out, _ := runGuard(t, "boom; bd reclaim")
	var got GuardOut
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %q", err, out)
	}
	if code != exitVerdict || !got.Refused || got.Matched != "bd reclaim" || len(got.Warnings) != 1 ||
		got.Warnings[0] != guardBugPrefix+"reading `boom?[2J` panicked (injected panic), so that command, and any script it runs, was not checked (the rest of the line was)" {
		t.Fatalf("text: exit %d: %+v", code, got)
	}

	code, out, errOut := runGuard(t, payload(t, "Bash", "boom; bd reclaim", dir), "--hook-json")
	var d denial
	if err := json.Unmarshal([]byte(out), &d); err != nil || code != exitVerdict || d.H.Decision != "deny" {
		t.Fatalf("hook: exit %d, %q: %v", code, out, err)
	}
	if !strings.Contains(errOut, "bops guard: "+guardBugPrefix+"reading `boom?[2J`") {
		t.Errorf("hook stderr %q does not name the bug", errOut)
	}

	code, out, errOut = runGuard(t, payload(t, "Bash", "boom; bd show b-1", dir), "--hook-json")
	if code != exitVerdict || out != "" || !strings.Contains(errOut, guardBugPrefix) {
		t.Errorf("hook, allowed: exit %d, stdout %q, stderr %q; want 0, nothing, the bug", code, out, errOut)
	}
}

// A panic the per-command recovery does not catch allows the command with
// a warning naming the bug: the text path answers instead of crashing, and
// the hook prints no decision.
func TestGuardAnswersAfterAPanic(t *testing.T) {
	dir := ledgerDir(t, "")
	swapInspect(t, func(string) guard.Result { panic("injected") })
	code, out, _ := runGuard(t, "bd reclaim")
	var got GuardOut
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %q", err, out)
	}
	if code != exitVerdict || got.Refused || len(got.Warnings) != 1 || got.Warnings[0] != guardBugPrefix+"the check panicked (injected), so the command is allowed" {
		t.Fatalf("text: exit %d: %+v", code, got)
	}
	code, out, errOut := runGuard(t, payload(t, "Bash", "bd reclaim", dir), "--hook-json")
	if code != exitVerdict || out != "" || !strings.Contains(errOut, guardBugPrefix+"the check panicked") {
		t.Errorf("hook: exit %d, stdout %q, stderr %q; want 0, nothing, the bug", code, out, errOut)
	}
}

// A panic after the match (here a nil manifest, read for a real reap's
// hint) allows the command but keeps what was found, and the bugs before
// it, in the answer.
func TestGuardPanicKeepsTheReport(t *testing.T) {
	dir := ledgerDir(t, "")
	swapInspect(t, func(cmd string) guard.Result {
		r := guard.Inspect(cmd)
		r.Bugs = append(r.Bugs, guard.Bug{Command: "boom", Panic: "first"})
		return r
	})
	out := guardCheck(nil, "bops reap --dry-run=false", dir)
	if out.Refused || out.Use != "" || out.Reason != "" || out.Matched != "bops reap --dry-run=false" || len(out.Warnings) != 2 ||
		!strings.Contains(out.Warnings[0], "`boom` panicked (first)") || !strings.HasPrefix(out.Warnings[1], guardBugPrefix+"the check panicked") {
		t.Fatalf("%+v", out)
	}
}

// In hook mode only a guard bug's warning goes to stderr: an ordinary one
// (lock.mode none) stays quiet. Each step of a bug has its own wording.
func TestGuardHookStderrIsForBugsOnly(t *testing.T) {
	off := otherLedger(t, `{"lock":{"mode":"none"}}`)
	if code, out, errOut := runGuard(t, payload(t, "Bash", "bd reclaim", off), "--hook-json"); code != exitVerdict || out != "" || errOut != "" {
		t.Errorf("lock off: exit %d, stdout %q, stderr %q; want 0 and nothing", code, out, errOut)
	}
	for step, want := range map[string]string{
		guard.StepSplit: "splitting `x` into commands panicked (p), so none of it was checked",
		guard.StepPipe:  "settling the stdin of `x` panicked (p), so a script it reads or hands to the next stage may not have been checked",
		guard.StepWords: "reading `x` panicked (p), so that command, and any script it runs, was not checked",
	} {
		if got := guardBug(&guard.Bug{Command: "x", Step: step, Panic: "p"}, nil); !strings.HasPrefix(got, guardBugPrefix+want) {
			t.Errorf("%s: %q", step, got)
		}
	}
}

// nestedHeredocs nests s in levels substitutions, each a bash heredoc
// whose unquoted body holds the next.
func nestedHeredocs(levels int, s string) string {
	for k := levels; k >= 1; k-- {
		d := fmt.Sprintf("D%d", k)
		s = "$(bash <<" + d + "\n" + s + "\n" + d + "\n)"
	}
	return s
}
