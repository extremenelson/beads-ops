package gen_test

import (
	"encoding/json"
	"strings"
	"testing"

	bops "github.com/extremenelson/beads-ops/bops"
	"github.com/extremenelson/beads-ops/bops/internal/config"
	"github.com/extremenelson/beads-ops/bops/internal/gen"
	"github.com/extremenelson/beads-ops/bops/internal/manifest"
)

func ccFiles(t *testing.T, m *manifest.Manifest) map[string]string {
	t.Helper()
	files, err := gen.CC(m)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range files {
		out[f.Path] = string(f.Data)
	}
	return out
}

func embedded(t *testing.T) *manifest.Manifest {
	t.Helper()
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// The skill is the hand-written preamble, frontmatter first so Claude Code
// can load it, then a reference row for each command whose surfaces.cc
// lists "skill", and nothing else.
func TestCCSkillReferencesTheSkillCommands(t *testing.T) {
	m := embedded(t)
	skill := ccFiles(t, m)["skills/bops/SKILL.md"]
	if !strings.HasPrefix(skill, "---\nname: bops\ndescription: ") {
		t.Fatalf("SKILL.md does not open with its frontmatter:\n%.80s", skill)
	}
	ref := skill[strings.Index(skill, "## Command reference (contract 1)"):]
	for _, c := range m.Commands {
		row := "| `bops " + c.Name
		want := false
		for _, s := range c.Surfaces["cc"].([]any) {
			want = want || s == "skill"
		}
		if got := strings.Contains(ref, row+" ") || strings.Contains(ref, row+"`"); got != want {
			t.Errorf("bops %s: in reference = %v, want %v", c.Name, got, want)
		}
	}
	for _, want := range []string{
		"| `bops claim [<id>] [--avoid-conflicts] [--next] [--resume]` | write |",
		"| `bops note <id> [--op-id] [--file <path>]` | write |",
		"| `bops release <id> [--drop-hold] [--op-id] --reason <reason> [--file <path>\\|-]` | write |",
		"| `bops land <id> [--forge] [--op-id] --ref <ref> [--sha] [--verify]` | write |",
		"**3** negative verdict on a write",
	} {
		if !strings.Contains(ref, want) {
			t.Errorf("reference lacks %q", want)
		}
	}
}

// A preview-only command is listed with the kind preview and no --dry-run,
// and the preamble says a real run is a person's; claim lists no --force.
func TestSkillListsReapGCAndSweepAsPreviewOnly(t *testing.T) {
	for name, files := range map[string]func(*manifest.Manifest) ([]gen.File, error){"cc": gen.CC, "codex": gen.Codex} {
		fs, err := files(embedded(t))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range fs {
			if f.Path != "skills/bops/SKILL.md" {
				continue
			}
			s := string(f.Data)
			for _, want := range []string{
				"| `bops reap [--forge] [--older-than] [--only]` | preview |",
				"| `bops gc [--forge] [--only] [--ref-sha]` | preview |",
				"| `bops sweep [--forge] [--only]` | preview |",
				"a person runs `bops sweep --dry-run=false --only <would_close_only>`.",
				"| `bops claim [<id>] [--avoid-conflicts] [--next] [--resume]` | write |",
				"Never `--force` a claim: a takeover",
				"Only a person acts (`--dry-run=false --only`, each entry's `only`)",
			} {
				if !strings.Contains(s, want) {
					t.Errorf("%s: SKILL.md lacks %q", name, want)
				}
			}
		}
	}
}

// SPEC §8 caps the skill at 2k tokens; chars/4 is the usual estimate.
func TestCCSkillUnderTwoThousandTokens(t *testing.T) {
	skill := ccFiles(t, embedded(t))["skills/bops/SKILL.md"]
	if n := len(skill) / 4; n >= 2000 {
		t.Fatalf("SKILL.md is about %d tokens (%d bytes); the cap is 2000", n, len(skill))
	}
}

// The hooks fragment carries the SessionStart hook alone, through
// --hook-json so Claude Code injects the document.
func TestCCHooksAreSessionStartOnly(t *testing.T) {
	var h struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct{ Type, Command string }
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(ccFiles(t, embedded(t))["hooks.json"]), &h); err != nil {
		t.Fatal(err)
	}
	if len(h.Hooks) != 1 || len(h.Hooks["SessionStart"]) != 1 {
		t.Fatalf("hooks = %+v, want one SessionStart group", h.Hooks)
	}
	g := h.Hooks["SessionStart"][0]
	if g.Matcher != "" || len(g.Hooks) != 1 || g.Hooks[0].Type != "command" || g.Hooks[0].Command != "bops session-start --hook-json || true" {
		t.Fatalf("SessionStart group = %+v", g)
	}
}

func TestCCEmitsBopsNextCommand(t *testing.T) {
	cmd, ok := ccFiles(t, embedded(t))["commands/bops-next.md"]
	if !ok || !strings.HasPrefix(cmd, "---\ndescription: ") || !strings.Contains(cmd, "bops next --json") {
		t.Fatalf("commands/bops-next.md = %q", cmd)
	}
}

// A hook the binding cannot honour is a generator error, not a silent drop.
func TestCCRefusesHooksItCannotGenerate(t *testing.T) {
	for name, cmd := range map[string]string{
		"stop event":   `{"name":"sync","intent":"x","kind":"write","output":{},"surfaces":{"cc":["skill","hook:Stop"]}}`,
		"no hook-json": `{"name":"next","intent":"x","kind":"read","output":{},"surfaces":{"cc":["hook:SessionStart"]}}`,
		"bad surface":  `{"name":"next","intent":"x","kind":"read","output":{},"surfaces":{"cc":["slash"]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			m, err := manifest.Parse([]byte(`{"contract":1,"commands":[` + cmd + `]}`))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := gen.CC(m); err == nil {
				t.Fatal("gen cc succeeded")
			}
		})
	}
}

func codexFiles(t *testing.T) map[string]string {
	t.Helper()
	files, err := gen.Codex(embedded(t))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range files {
		out[f.Path] = string(f.Data)
	}
	return out
}

// Codex gets the same prose as Claude Code (SPEC §8); only the reference,
// built from surfaces.codex, and the generator's name differ.
func TestCodexSkillSharesThePreamble(t *testing.T) {
	m := embedded(t)
	cc := ccFiles(t, m)["skills/bops/SKILL.md"]
	cx := codexFiles(t)["skills/bops/SKILL.md"]
	head := func(s string) string { return s[:strings.Index(s, "## Command reference")] }
	if head(cc) != head(cx) {
		t.Fatal("the Codex skill's prose differs from the Claude Code skill's")
	}
	ref := cx[strings.Index(cx, "## Command reference (contract 1)"):]
	if !strings.Contains(ref, "Generated by `bops gen codex`.") {
		t.Error("reference does not name bops gen codex")
	}
	for _, c := range m.Commands {
		want := false
		if l, ok := c.Surfaces["codex"].([]any); ok {
			for _, s := range l {
				want = want || s == "skill"
			}
		}
		row := "| `bops " + c.Name
		if got := strings.Contains(ref, row+" ") || strings.Contains(ref, row+"`"); got != want {
			t.Errorf("bops %s: in reference = %v, want %v", c.Name, got, want)
		}
	}
	if n := len(cx) / 4; n >= 2000 {
		t.Errorf("SKILL.md is about %d tokens; the cap is 2000", n)
	}
}

// The Codex fragment uses upstream bd's Codex hook shape: SessionStart on
// startup|resume|clear, with a statusMessage. No slash command is emitted.
func TestCodexHooksAndFiles(t *testing.T) {
	files := codexFiles(t)
	if len(files) != 2 {
		t.Fatalf("files = %d, want SKILL.md and hooks.json", len(files))
	}
	var h struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type, Command string
				StatusMessage string `json:"statusMessage"`
			}
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(files["hooks.json"]), &h); err != nil {
		t.Fatal(err)
	}
	if len(h.Hooks) != 1 || len(h.Hooks["SessionStart"]) != 1 {
		t.Fatalf("hooks = %+v, want one SessionStart group", h.Hooks)
	}
	g := h.Hooks["SessionStart"][0]
	if g.Matcher != "startup|resume|clear" || len(g.Hooks) != 1 ||
		g.Hooks[0].Command != "bops session-start --hook-json || true" || g.Hooks[0].StatusMessage == "" {
		t.Fatalf("SessionStart group = %+v", g)
	}
	if strings.Contains(ccFiles(t, embedded(t))["hooks.json"], "statusMessage") {
		t.Error("the Claude Code fragment gained a statusMessage")
	}
}

// The skill names no fixed staleness time, since a repo may set
// stale_minutes, and says it is not for an agent whose orchestrator claims
// for it (bops-c0p).
func TestSkillNamesNoFixedStalenessTime(t *testing.T) {
	skill := ccFiles(t, embedded(t))["skills/bops/SKILL.md"]
	for _, bad := range []string{"120 minutes", "two hours", "2 hours"} {
		if strings.Contains(skill, bad) {
			t.Errorf("SKILL.md says %q; it must name stale_minutes instead", bad)
		}
	}
	for _, want := range []string{"`stale_minutes`", "default 120", "/bead-loop", "docs/agent-protocol.md"} {
		if !strings.Contains(skill, want) {
			t.Errorf("SKILL.md lacks %q", want)
		}
	}
}

// A repo's branch_pattern replaces work/<id> in both skills' worktree
// commands, and the default leaves the skill as it was (bops-onn).
func TestSkillNamesTheRepoBranchPattern(t *testing.T) {
	m := embedded(t)
	def := ccFiles(t, m)["skills/bops/SKILL.md"]
	if strings.Contains(def, "{branch}") || !strings.Contains(def, "--branch work/<id>") || !strings.Contains(def, "-b work/<id>") {
		t.Fatal("the default skill must name work/<id> in both worktree commands")
	}
	if config.DefaultBranchPattern != "work/<id>" {
		t.Fatalf("gen's default branch has drifted from config's %q", config.DefaultBranchPattern)
	}
	const p = "feat/<slug>-<id>"
	for name, g := range map[string]func(*manifest.Manifest, gen.Options) ([]gen.File, error){"cc": gen.CCWith, "codex": gen.CodexWith} {
		files, err := g(m, gen.Options{Branch: p})
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if f.Path != "skills/bops/SKILL.md" {
				continue
			}
			s := string(f.Data)
			if strings.Contains(s, "work/<id>") || !strings.Contains(s, "--branch "+p) || !strings.Contains(s, "-b "+p) {
				t.Errorf("%s: skill does not name %s in place of work/<id>", name, p)
			}
		}
	}
}

// A pattern of the longest length branch_pattern allows keeps the skill under
// its cap.
func TestSkillUnderTheCapWithTheLongestBranchPattern(t *testing.T) {
	files, err := gen.CCWith(embedded(t), gen.Options{Branch: strings.Repeat("a", 35) + "/<id>"})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.Path == "skills/bops/SKILL.md" {
			if n := len(f.Data) / 4; n >= 2000 {
				t.Fatalf("SKILL.md is about %d tokens (%d bytes) with a 40-character branch; the cap is 2000", n, len(f.Data))
			}
		}
	}
}

// The PreToolUse guard is opt-in: it goes to guard-hooks.json, never to the
// hooks.json every bops repo merges, and only Claude Code takes one.
func TestCCGuardHookIsOptIn(t *testing.T) {
	files := ccFiles(t, embedded(t))
	if strings.Contains(files["hooks.json"], "PreToolUse") {
		t.Fatal("hooks.json carries a PreToolUse hook")
	}
	var h struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct{ Type, Command string }
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(files["guard-hooks.json"]), &h); err != nil {
		t.Fatal(err)
	}
	g := h.Hooks["PreToolUse"]
	if len(h.Hooks) != 1 || len(g) != 1 || g[0].Matcher != "Bash|Monitor" || len(g[0].Hooks) != 1 || g[0].Hooks[0].Command != "bops guard --hook-json || true" {
		t.Fatalf("guard-hooks.json hooks = %+v", h.Hooks)
	}

	m, err := manifest.Parse([]byte(`{"contract":1,"commands":[{"name":"next","intent":"x","kind":"read","output":{},"surfaces":{"cc":["skill"],"codex":["skill"]}},{"name":"guard","intent":"x","kind":"read","args":{"hook-json":{"type":"bool","default":false}},"output":{},"surfaces":{"codex":["hook:PreToolUse"]}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gen.Codex(m); err == nil {
		t.Fatal("gen codex generated a PreToolUse hook")
	}
	files2, err := gen.CC(m)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files2 {
		if f.Path == "guard-hooks.json" {
			t.Fatal("gen cc wrote guard-hooks.json with no command asking for one")
		}
	}
}
