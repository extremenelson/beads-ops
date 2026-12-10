package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// assembleFixture makes a scratch repo root with a CHANGELOG.md and the given
// changelog.d fragments (name to text), and returns the root.
func assembleFixture(t *testing.T, changelog string, frags map[string]string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("changelog-assemble.sh is a POSIX sh script")
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "CHANGELOG.md"), []byte(changelog), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "changelog.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range frags {
		if err := os.WriteFile(filepath.Join(root, "changelog.d", name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func runAssemble(t *testing.T, root string) string {
	t.Helper()
	script, _ := filepath.Abs("../../../scripts/changelog-assemble.sh")
	out, err := exec.Command("sh", script, root).CombinedOutput()
	if err != nil {
		t.Fatalf("changelog-assemble.sh: %v\n%s", err, out)
	}
	return string(out)
}

func readChangelog(t *testing.T, root string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const assembleBase = `# Changelog

## Unreleased (contract 1)

- Fix: an existing entry.

- Docs: another existing entry.

## bops 0.5.0 (contract 1) — 2026-11-01

- Fix: shipped.
`

// TestChangelogAssembleAppendsFragmentsInNameOrderAndDeletesThem: fragments go
// after the existing '## Unreleased' entries, sorted by file name, before the
// next section; the fragment files are removed; and every fragment's text is
// in the assembled file (bops-8b9p).
func TestChangelogAssembleAppendsFragmentsInNameOrderAndDeletesThem(t *testing.T) {
	frags := map[string]string{
		"bops-b2.md": "- Docs: second by name.\n",
		"bops-a1.md": "- Fix: first by name, two lines\n  continued here.\n\n\n",
		"bops-c3.md": "- Change: third, no trailing newline.",
	}
	root := assembleFixture(t, assembleBase, frags)
	runAssemble(t, root)

	want := `# Changelog

## Unreleased (contract 1)

- Fix: an existing entry.

- Docs: another existing entry.

- Fix: first by name, two lines
  continued here.
- Docs: second by name.
- Change: third, no trailing newline.

## bops 0.5.0 (contract 1) — 2026-11-01

- Fix: shipped.
`
	if got := readChangelog(t, root); got != want {
		t.Errorf("CHANGELOG.md =\n%s\nwant\n%s", got, want)
	}
	for name, text := range frags {
		if !strings.Contains(readChangelog(t, root), strings.TrimSpace(text)) {
			t.Errorf("assembled file lacks the text of %s", name)
		}
		if _, err := os.Stat(filepath.Join(root, "changelog.d", name)); !os.IsNotExist(err) {
			t.Errorf("%s was not deleted (stat err %v)", name, err)
		}
	}
}

// TestChangelogAssembleWithNoFragmentsChangesNothing: idempotent, so a second
// run after an assemble, or a run on an empty changelog.d, leaves the bytes alone.
func TestChangelogAssembleWithNoFragmentsChangesNothing(t *testing.T) {
	root := assembleFixture(t, assembleBase, map[string]string{"bops-a1.md": "- Fix: one.\n"})
	runAssemble(t, root)
	first := readChangelog(t, root)
	runAssemble(t, root)
	if second := readChangelog(t, root); second != first {
		t.Errorf("second run changed the file:\n%s\nwas\n%s", second, first)
	}

	// No changelog.d directory at all is also a no-op.
	root2 := assembleFixture(t, assembleBase, nil)
	if err := os.Remove(filepath.Join(root2, "changelog.d")); err != nil {
		t.Fatal(err)
	}
	runAssemble(t, root2)
	if got := readChangelog(t, root2); got != assembleBase {
		t.Errorf("no changelog.d changed the file:\n%s", got)
	}
}

// TestChangelogAssembleIntoAnEmptyUnreleasedSection: a heading with no entries
// gets the fragments under it, and an Unreleased section last in the file works.
func TestChangelogAssembleIntoAnEmptyUnreleasedSection(t *testing.T) {
	root := assembleFixture(t, "# Changelog\n\n## Unreleased (contract 1)\n\n## bops 0.5.0 — 2026-11-01\n\n- Fix: shipped.\n",
		map[string]string{"bops-a1.md": "- Fix: one.\n"})
	runAssemble(t, root)
	want := "# Changelog\n\n## Unreleased (contract 1)\n\n- Fix: one.\n\n## bops 0.5.0 — 2026-11-01\n\n- Fix: shipped.\n"
	if got := readChangelog(t, root); got != want {
		t.Errorf("CHANGELOG.md =\n%s\nwant\n%s", got, want)
	}

	root2 := assembleFixture(t, "# Changelog\n\n## Unreleased\n\n- Fix: old.\n",
		map[string]string{"bops-a1.md": "- Fix: one.\n"})
	runAssemble(t, root2)
	if got, want := readChangelog(t, root2), "# Changelog\n\n## Unreleased\n\n- Fix: old.\n\n- Fix: one.\n"; got != want {
		t.Errorf("CHANGELOG.md =\n%s\nwant\n%s", got, want)
	}
}

// TestChangelogAssembleRefusesWithoutAnUnreleasedSection: fragments are kept,
// and the changelog is untouched, when there is no section to put them in.
func TestChangelogAssembleRefusesWithoutAnUnreleasedSection(t *testing.T) {
	const base = "# Changelog\n\n## bops 0.5.0 — 2026-11-01\n\n- Fix: shipped.\n"
	root := assembleFixture(t, base, map[string]string{"bops-a1.md": "- Fix: one.\n"})
	script, _ := filepath.Abs("../../../scripts/changelog-assemble.sh")
	if out, err := exec.Command("sh", script, root).CombinedOutput(); err == nil {
		t.Fatalf("want a non-zero exit, got success:\n%s", out)
	}
	if got := readChangelog(t, root); got != base {
		t.Errorf("CHANGELOG.md changed:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(root, "changelog.d", "bops-a1.md")); err != nil {
		t.Errorf("fragment was not kept: %v", err)
	}
}

// TestChangelogAssembleSkipsReadmeAndEmptyFragments: README.md and an empty
// file are not assembled and not deleted, and the empty one adds no blank line.
func TestChangelogAssembleSkipsReadmeAndEmptyFragments(t *testing.T) {
	root := assembleFixture(t, assembleBase, map[string]string{
		"README.md":  "How to add a fragment.\n",
		"bops-a1.md": "- Fix: one.\n",
		"bops-b2.md": "\n  \n",
	})
	runAssemble(t, root)
	got := readChangelog(t, root)
	if strings.Contains(got, "How to add") {
		t.Errorf("README.md was assembled:\n%s", got)
	}
	if strings.Contains(got, "\n\n\n") {
		t.Errorf("a stray blank line:\n%s", got)
	}
	for _, name := range []string{"README.md", "bops-b2.md"} {
		if _, err := os.Stat(filepath.Join(root, "changelog.d", name)); err != nil {
			t.Errorf("%s was not kept: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "changelog.d", "bops-a1.md")); !os.IsNotExist(err) {
		t.Errorf("bops-a1.md was not deleted (stat err %v)", err)
	}
}

// TestChangelogAssembleRefusesWhatItWouldMisread: a fragment not named for a
// bead, a CRLF fragment and a changelog with two '## Unreleased' sections are
// each refused with a message, and nothing changes.
func TestChangelogAssembleRefusesWhatItWouldMisread(t *testing.T) {
	two := assembleBase + "\n## Unreleased (contract 2)\n\n- Fix: again.\n"
	cases := []struct {
		name, changelog, file, text, msg string
	}{
		{"name", assembleBase, "TEMPLATE.md", "- Fix: one.\n", "not named <bead-id>"},
		{"lowercase readme", assembleBase, "readme.md", "- Fix: one.\n", "not named <bead-id>"},
		{"no hyphen", assembleBase, "bops.md", "- Fix: one.\n", "not named <bead-id>"},
		{"crlf", assembleBase, "bops-a1.md", "- Fix: one.\r\n", "CRLF"},
		{"two sections", two, "bops-a1.md", "- Fix: one.\n", "more than one"},
	}
	script, _ := filepath.Abs("../../../scripts/changelog-assemble.sh")
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := assembleFixture(t, c.changelog, map[string]string{c.file: c.text})
			out, err := exec.Command("sh", script, root).CombinedOutput()
			if err == nil {
				t.Fatalf("want a non-zero exit, got success:\n%s", out)
			}
			if !strings.Contains(string(out), c.msg) {
				t.Errorf("message %q lacks %q", out, c.msg)
			}
			if got := readChangelog(t, root); got != c.changelog {
				t.Errorf("CHANGELOG.md changed:\n%s", got)
			}
			if _, err := os.Stat(filepath.Join(root, "changelog.d", c.file)); err != nil {
				t.Errorf("fragment was not kept: %v", err)
			}
		})
	}
}

// TestChangelogAssembleTakesASuffixedBeadName: a second entry from one bead,
// <bead-id>-2.md or <bead-id>-<word>.md, and a dotted id, sort by file name
// byte by byte ('-' sorts before '.', so a suffixed name precedes <bead-id>.md).
func TestChangelogAssembleTakesASuffixedBeadName(t *testing.T) {
	root := assembleFixture(t, "# Changelog\n\n## Unreleased\n\n## bops 0.5.0\n", map[string]string{
		"bops-8b9p-docs.md": "- Docs: c.\n",
		"bops-8b9p.md":      "- Fix: a.\n",
		"bops-8b9p-2.md":    "- Fix: b.\n",
		"bops-ss6.14.md":    "- Fix: d.\n",
	})
	runAssemble(t, root)
	want := "# Changelog\n\n## Unreleased\n\n- Fix: b.\n- Docs: c.\n- Fix: a.\n- Fix: d.\n\n## bops 0.5.0\n"
	if got := readChangelog(t, root); got != want {
		t.Errorf("CHANGELOG.md =\n%s\nwant\n%s", got, want)
	}
}

// TestChangelogAssembleRefusesAFragmentWithAHeading: a '## ' line would split
// the Unreleased section; nothing changes and every fragment is kept.
func TestChangelogAssembleRefusesAFragmentWithAHeading(t *testing.T) {
	root := assembleFixture(t, assembleBase, map[string]string{
		"bops-a1.md": "- Fix: one.\n",
		"bops-b2.md": "- Fix: two.\n## bops 9.9.9\n",
	})
	script, _ := filepath.Abs("../../../scripts/changelog-assemble.sh")
	if out, err := exec.Command("sh", script, root).CombinedOutput(); err == nil {
		t.Fatalf("want a non-zero exit, got success:\n%s", out)
	}
	if got := readChangelog(t, root); got != assembleBase {
		t.Errorf("CHANGELOG.md changed:\n%s", got)
	}
	for _, name := range []string{"bops-a1.md", "bops-b2.md"} {
		if _, err := os.Stat(filepath.Join(root, "changelog.d", name)); err != nil {
			t.Errorf("%s was not kept: %v", name, err)
		}
	}
}
