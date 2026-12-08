package main

import (
	"bytes"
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
	if testing.Short() {
		t.Skip("runs check-bindings.sh, and go run with it, on a copy of the module")
	}
	src, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for _, d := range []string{"bops", "bindings", "scripts", ".claude/skills/bops", ".agents/skills/bops"} {
		if err := os.CopyFS(filepath.Join(root, d), os.DirFS(filepath.Join(src, d))); err != nil {
			t.Fatalf("copy %s: %v", d, err)
		}
	}
	run := func() (string, error) {
		out, err := exec.Command("sh", filepath.Join(root, "scripts/check-bindings.sh")).CombinedOutput()
		return string(out), err
	}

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
