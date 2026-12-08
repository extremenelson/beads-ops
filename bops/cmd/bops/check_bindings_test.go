package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestCheckBindingsStale runs scripts/check-bindings.sh on a temp copy of the
// repo's generator, bindings and installed skills (bops-efd). The copy as it
// stands passes, the hand-written files (README.md, CLAUDE.md.snippet,
// settings.json, bops_test.clj) included. Then the guard's hook:PreToolUse
// surface is removed and the cc binding regenerated over the old one, as
// `bops gen cc --out` does: guard-hooks.json is no longer written but stays
// checked in, and the script must fail naming it. A stray file in a binding
// or installed skill directory with no surface behind it fails the same way;
// a .DS_Store does not.
func TestCheckBindingsStale(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("check-bindings.sh is a POSIX sh script")
	}
	root, _, run := checkBindingsCopy(t)

	if out, err := run(); err != nil {
		t.Fatalf("check-bindings.sh on an unchanged copy: %v\n%s", err, out)
	}

	// Finder's .DS_Store, as a regular file, is skipped; any other entry the
	// generator does not write fails: a cc-only hand-written name under codex,
	// a hand-written name or a stale file in an installed skill dir, a
	// dotfile, a name with a space, a name with a newline, a symlink.
	ds := filepath.Join(root, "bindings/claude-code/.DS_Store")
	if err := os.WriteFile(ds, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := run(); err != nil {
		t.Fatalf("check-bindings.sh failed on a .DS_Store: %v\n%s", err, out)
	}
	if err := os.Remove(ds); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path, link, want string
	}{
		{"bindings/codex/settings.json", "", "bindings/codex/settings.json: not written by bops gen codex"},
		{".agents/skills/bops/extra.md", "", ".agents/skills/bops/extra.md: not written by bops gen codex (stale: delete it)"},
		{".claude/skills/bops/README.md", "", ".claude/skills/bops/README.md: not written by bops gen cc"},
		{"bindings/clojure/.hidden.clj", "", "bindings/clojure/.hidden.clj: not written by bops gen clj"},
		{"bindings/mcp/a b.json", "", "bindings/mcp/a b.json: not written by bops gen mcp"},
		{"bindings/mcp/README.md\ntools.json", "", "bindings/mcp: holds a name with a newline"},
		{"bindings/mcp/link.json", "tools.json", "bindings/mcp/link.json: a symlink"},
		{"bindings/mcp/.DS_Store", "tools.json", "bindings/mcp/.DS_Store: a symlink"},
	} {
		p := filepath.Join(root, c.path)
		var err error
		if c.link != "" {
			err = os.Symlink(c.link, p)
		} else {
			err = os.WriteFile(p, []byte("{}\n"), 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
		out, err := run()
		if err == nil || !strings.Contains(out, c.want) {
			t.Errorf("%q: want failure naming it, got %v\n%s", c.path, err, out)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}

	// A directory symlink at a name the generator writes hides whatever the
	// target holds beyond the generated files, so any symlink fails.
	cmds := filepath.Join(root, "bindings/claude-code/commands")
	if err := os.Rename(cmds, cmds+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("commands.real", cmds); err != nil {
		t.Fatal(err)
	}
	if out, err := run(); err == nil || !strings.Contains(out, "bindings/claude-code/commands: a symlink") {
		t.Errorf("directory symlink at a generated name: want failure naming it, got %v\n%s", err, out)
	}
	if err := os.Remove(cmds); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(cmds+".real", cmds); err != nil {
		t.Fatal(err)
	}

	// A symlink at the checked directory itself, or at a directory above it,
	// fails too (bops-y2r9): the script cds into the directory to list it,
	// so the listing alone never sees the link.
	for _, c := range []struct{ dir, want string }{
		{"bindings/mcp", "bindings/mcp: a symlink"},
		{".agents/skills", ".agents/skills: a symlink"},
		{"bindings", "bindings: a symlink"},
	} {
		p := filepath.Join(root, c.dir)
		if err := os.Rename(p, p+".real"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Base(p)+".real", p); err != nil {
			t.Fatal(err)
		}
		out, err := run()
		if err == nil || !strings.Contains(out, c.want) {
			t.Errorf("symlinked %s: want failure naming it, got %v\n%s", c.dir, err, out)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(p+".real", p); err != nil {
			t.Fatal(err)
		}
	}

	// A directory find cannot read fails the check, not skips it (bops-y2r9).
	// Root reads it anyway, so the case means nothing there.
	if os.Geteuid() != 0 {
		locked := filepath.Join(root, "bindings/claude-code/commands")
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(locked, 0o755) })
		out, err := run()
		if err == nil || !strings.Contains(out, "bindings/claude-code: cannot list it") {
			t.Errorf("unreadable bindings/claude-code/commands: want failure naming the dir, got %v\n%s", err, out)
		}
		if err := os.Chmod(locked, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// A find that fails listing the generator's output fails the forward
	// comparison too (bops-y2r9). A shim find fails only on the arguments
	// check() alone uses, and runs the real one otherwise.
	realFind, err := exec.LookPath("find")
	if err != nil {
		t.Fatal(err)
	}
	// The same shim, failing only stale()'s main listing (its second argument
	// is "!") or only its newline scan (its second argument is -name), shows
	// which of the two failed (bops-tikp).
	for _, c := range []struct{ cond, want, notWant string }{
		{`[ "$*" = '. -type f' ]`, "bops gen mcp: cannot list its output", ""},
		{`[ "$2" = '!' ]`, "bindings/mcp: cannot list it\n", "cannot scan it for names with a newline"},
		{`[ "$2" = -name ]`, "bindings/mcp: cannot scan it for names with a newline", "cannot list it\n"},
	} {
		shimDir := t.TempDir()
		shim := "#!/bin/sh\nif " + c.cond + "; then exit 1; fi\nexec '" + realFind + "' \"$@\"\n"
		if err := os.WriteFile(filepath.Join(shimDir, "find"), []byte(shim), 0o755); err != nil {
			t.Fatal(err)
		}
		out, err := run("PATH=" + shimDir + string(os.PathListSeparator) + os.Getenv("PATH"))
		if err == nil || !strings.Contains(out, c.want) || (c.notWant != "" && strings.Contains(out, c.notWant)) {
			t.Errorf("find failing when %s: want failure naming %q and not %q, got %v\n%s", c.cond, c.want, c.notWant, err, out)
		}
	}

	// A stray generated-looking file the generator never writes.
	stray := filepath.Join(root, "bindings/mcp/extra-tools.json")
	if err := os.WriteFile(stray, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := run()
	if err == nil {
		t.Fatalf("check-bindings.sh passed with a stray bindings/mcp/extra-tools.json\n%s", out)
	}
	if !strings.Contains(out, "bindings/mcp/extra-tools.json: not written by bops gen mcp") {
		t.Errorf("output does not name the stray file:\n%s", out)
	}
	if err := os.Remove(stray); err != nil {
		t.Fatal(err)
	}

	// Remove the only hook:PreToolUse surface (the manifest needs a surfaces
	// key, so an empty cc list) and regenerate cc over the checked-in binding,
	// which leaves guard-hooks.json behind.
	mf := filepath.Join(root, "bops/commands.json")
	b, err := os.ReadFile(mf)
	if err != nil {
		t.Fatal(err)
	}
	const surface = `"surfaces": { "cc": ["hook:PreToolUse"] }`
	if bytes.Count(b, []byte(surface)) != 1 {
		t.Fatalf("commands.json: want exactly one %s", surface)
	}
	if err := os.WriteFile(mf, bytes.Replace(b, []byte(surface), []byte(`"surfaces": { "cc": [] }`), 1), 0o644); err != nil {
		t.Fatal(err)
	}
	gen := exec.Command("go", "run", "./cmd/bops", "gen", "cc", "--out", filepath.Join(root, "bindings/claude-code"))
	gen.Dir = filepath.Join(root, "bops")
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("bops gen cc without the surface: %v\n%s", err, out)
	}
	skill, err := os.ReadFile(filepath.Join(root, "bindings/claude-code/skills/bops/SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".claude/skills/bops/SKILL.md"), skill, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = run()
	if err == nil {
		t.Fatalf("check-bindings.sh passed with a stale guard-hooks.json\n%s", out)
	}
	if !strings.Contains(out, "bindings/claude-code/guard-hooks.json: not written by bops gen cc") {
		t.Errorf("output does not name the stale guard-hooks.json:\n%s", out)
	}
	for _, hw := range []string{"README.md", "CLAUDE.md.snippet", "settings.json", "bops_test.clj"} {
		if strings.Contains(out, hw+": not written") {
			t.Errorf("hand-written %s reported as stale:\n%s", hw, out)
		}
	}
}

// TestCheckBindingsTrackedDSStore: a .DS_Store is skipped only while git does
// not track it (bops-y2r9). Committed, it fails, and so does a stale
// subdirectory that holds only a committed .DS_Store, which the listing of
// everything but .DS_Store never sees.
func TestCheckBindingsTrackedDSStore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("check-bindings.sh is a POSIX sh script")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not found")
	}
	root, env, run := checkBindingsCopy(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	// The last four sit directly in an ancestor of a checked directory, which
	// the listing never enters (bops-tikp).
	ds := []string{"bindings/mcp/.DS_Store", "bindings/codex/old/.DS_Store", ".claude/skills/bops/.DS_Store",
		"bindings/.DS_Store", ".claude/.DS_Store", ".claude/skills/.DS_Store", ".agents/.DS_Store"}
	for _, p := range ds {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := run(); err != nil {
		t.Fatalf("check-bindings.sh failed on untracked .DS_Store files: %v\n%s", err, out)
	}
	git(append([]string{"add", "-f", "--"}, ds...)...)
	out, err := run()
	if err == nil {
		t.Fatalf("check-bindings.sh passed with committed .DS_Store files\n%s", out)
	}
	// Each is named once, though bindings and .claude sit above more than
	// one checked directory.
	for _, p := range ds {
		if n := strings.Count(out, p+": a tracked .DS_Store"); n != 1 {
			t.Errorf("output names %s %d times, want 1:\n%s", p, n, out)
		}
	}
	// GIT_LITERAL_PATHSPECS=1 in the caller's environment would read the
	// glob as a literal path that matches nothing, and GIT_GLOB_PATHSPECS=1
	// with GIT_NOGLOB_PATHSPECS=1 would make git refuse to run.
	for _, env := range [][]string{{"GIT_LITERAL_PATHSPECS=1"}, {"GIT_GLOB_PATHSPECS=1", "GIT_NOGLOB_PATHSPECS=1"}} {
		out, err = run(env...)
		if err == nil || !strings.Contains(out, "bindings/mcp/.DS_Store: a tracked .DS_Store") || strings.Contains(out, "cannot list its tracked files") {
			t.Errorf("%v: want failure naming the tracked .DS_Store, got %v\n%s", env, err, out)
		}
	}

	// In a checkout, a git that cannot read the repo fails the check rather
	// than skipping it, as git missing or a safe.directory refusal would.
	git(append([]string{"rm", "-q", "--cached", "--"}, ds...)...)
	if out, err := run(); err != nil {
		t.Fatalf("check-bindings.sh failed once the .DS_Store files were untracked: %v\n%s", err, out)
	}

	// An ancestor is checked non-recursively: a tracked .DS_Store in a
	// directory beside the checked ones, under an ancestor, is not this
	// script's to report (bops-tikp).
	beside := ".claude/other/.DS_Store"
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, beside)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, beside), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-f", "--", beside)
	if out, err := run(); err != nil {
		t.Fatalf("check-bindings.sh failed on a tracked %s beside the checked directories: %v\n%s", beside, err, out)
	}
	git("rm", "-q", "--cached", "--", beside)

	// The repo root holds far more than the bindings, so a tracked .DS_Store
	// there is not this script's to report either.
	if err := os.WriteFile(filepath.Join(root, ".DS_Store"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-f", "--", ".DS_Store")
	if out, err := run(); err != nil {
		t.Fatalf("check-bindings.sh failed on a tracked .DS_Store at the repo root: %v\n%s", err, out)
	}
	git("rm", "-q", "--cached", "--", ".DS_Store")

	// git quotes a path holding a double quote even with core.quotePath
	// off; a tracked .DS_Store under such a directory is still reported.
	quoted := "bindings/mcp/a\"b/.DS_Store"
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, quoted)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, quoted), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-f", "--", quoted)
	out, err = run()
	if err == nil || !strings.Contains(out, `a\"b/.DS_Store": a tracked .DS_Store`) {
		t.Errorf("tracked %s: want failure naming it, got %v\n%s", quoted, err, out)
	}
	git("rm", "-q", "--cached", "--", quoted)

	// A tracked directory named .DS_Store above a checked directory is not a
	// tracked .DS_Store file, and holds nothing the listing sees.
	dsDir := ".agents/.DS_Store"
	if err := os.Remove(filepath.Join(root, dsDir)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, dsDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, dsDir, "x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-f", "--", dsDir+"/x")
	if out, err := run(); err != nil {
		t.Fatalf("check-bindings.sh failed on a tracked directory %s: %v\n%s", dsDir, err, out)
	}
	git("rm", "-q", "--cached", "--", dsDir+"/x")

	// GIT_ICASE_PATHSPECS=1 in the caller's environment would let
	// bindings/.DS_Store match a directory named .ds_store, so a .DS_Store in
	// it, beside the checked directories, would be reported (bops-tikp). The
	// untracked bindings/.DS_Store file goes first: on a case-insensitive
	// file system the two names are one.
	if err := os.Remove(filepath.Join(root, "bindings/.DS_Store")); err != nil {
		t.Fatal(err)
	}
	lower := "bindings/.ds_store/.DS_Store"
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, lower)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, lower), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-f", "--", lower)
	if out, err := run("GIT_ICASE_PATHSPECS=1"); err != nil || strings.Contains(out, "a tracked .DS_Store") {
		t.Errorf("GIT_ICASE_PATHSPECS=1: want %s left alone, got %v\n%s", lower, err, out)
	}
	git("rm", "-q", "--cached", "--", lower)

	out, err = run("GIT_DIR=" + filepath.Join(root, "no-such-git-dir"))
	if err == nil || !strings.Contains(out, "bindings/mcp: cannot list its tracked files") {
		t.Errorf("git failing in a checkout: want failure naming it, got %v\n%s", err, out)
	}
}

// checkBindingsCopy copies the repo's generator, bindings, script and
// installed skills to a temp root, and returns it, the environment to run in
// and a run of check-bindings.sh there. It skips under -short.
func checkBindingsCopy(t *testing.T) (string, []string, func(extra ...string) (string, error)) {
	t.Helper()
	if testing.Short() {
		t.Skip("runs check-bindings.sh, and go run with it, on a copy of the module")
	}
	src, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for _, d := range []string{"bops", "bindings", "scripts", ".claude/skills/bops", ".agents/skills/bops"} {
		if err := copyTree(filepath.Join(src, d), filepath.Join(root, d)); err != nil {
			t.Fatalf("copy %s: %v", d, err)
		}
	}
	// A GIT_DIR or GIT_INDEX_FILE from a hook running this test would point
	// the script's git at the real repo, not the copy.
	env := []string{}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	run := func(extra ...string) (string, error) {
		cmd := exec.Command("sh", filepath.Join(root, "scripts/check-bindings.sh"))
		cmd.Env = append(append([]string{}, env...), extra...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	return root, env, run
}

// copyTree copies a directory as os.CopyFS does, but recreates a symlink as
// a symlink rather than failing on it (bops-y2r9), so a developer's tree with
// one copies and the script, not the copy, reports it. Any other non-regular
// file fails, naming it.
func copyTree(src, dst string) error {
	// A symlink at src itself is recreated at dst, whose parent must exist.
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(p string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dst, rel)
		switch m := e.Type(); {
		case m.IsDir():
			return os.MkdirAll(to, 0o755)
		case m&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(target, to)
		case m.IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			info, err := e.Info()
			if err != nil {
				return err
			}
			return os.WriteFile(to, b, info.Mode().Perm())
		default:
			return fmt.Errorf("%s: not a regular file, directory or symlink", p)
		}
	})
}
