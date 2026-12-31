// Package gen renders harness bindings from the manifest.
//
// Every generator is a pure function of the manifest (and, for prose, the
// templates embedded beside it) so bindings can be golden-tested (SPEC.md
// §9). cc and codex also take Options, the repo's branch_pattern, which
// cmd/bops reads from .bops.json; the registry renders them with none. Five targets are registered: docs (docs/COMMANDS.md), cc (the Claude
// Code skill, hooks fragment and /bops-next command), codex (the same skill
// and a Codex hooks fragment), clj (a Clojure namespace with Malli schemas)
// and mcp (the tools/list result `bops serve-mcp` serves; `bops gen mcp
// --enable-writes` adds the write tools; the preview-only ones are always
// there, read-only). Hermes, which SPEC §8 also plans,
// is not registered yet, and `bops gen hermes` exits 2 as an unknown target.
package gen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/extremenelson/beads-ops/bops/internal/manifest"
)

// File is one generated file, at a slash-separated path relative to the
// directory the binding is installed into.
type File struct {
	Path string
	Data []byte
}

// Generator renders one target as one or more files.
type Generator func(m *manifest.Manifest) ([]File, error)

var registry = map[string]Generator{
	"docs": func(m *manifest.Manifest) ([]File, error) {
		b, err := Docs(m)
		if err != nil {
			return nil, err
		}
		return []File{{Path: "COMMANDS.md", Data: b}}, nil
	},
	"cc":    CC,
	"clj":   Clj,
	"codex": Codex,
	"mcp":   func(m *manifest.Manifest) ([]File, error) { return MCP(m, false) },
}

// Targets lists registered generator names.
func Targets() []string {
	out := make([]string, 0, len(registry))
	for k := range registry {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Lookup returns a generator by name.
func Lookup(name string) (Generator, bool) {
	g, ok := registry[name]
	return g, ok
}

// argCell renders how the command line takes an argument, by the rule in
// manifest.Arg.Flag: the id as a positional, text typed stdin|file through
// --file (optional text, stdin|file?, reads stdin only when asked with
// --file -; required text reads stdin when --file is absent), everything
// else as a flag of its own name.
func argCell(name string, a manifest.Arg) string {
	text := strings.HasPrefix(a.Type, "stdin|file")
	switch f := a.Flag(name); {
	case f == "":
		return "`<" + name + ">` (positional)"
	case text && strings.HasSuffix(a.Type, "?"):
		return "`--" + f + " <path>` \\| `--" + f + " -`"
	case text:
		return "`--" + f + " <path>`"
	default:
		return "`--" + f + "`"
	}
}

// docsCommon renders what every command shares: the kinds, the JSON switch
// and envelope, and how a flag's value is read.
func docsCommon(b *bytes.Buffer, m *manifest.Manifest) {
	b.WriteString("Kinds: **read** changes no bead and no claim (it may fetch, and `doctor` writes and deletes one probe ref on the remote); **write** can change a bead, a claim or both (`sweep`, `reap` and `gc` only preview unless given `--dry-run=false`); **read+sync** pulls the ledger and refreshes this run's claims, then reports.\n\n")
	flags := make([]string, 0, len(m.Common.Flags))
	for k := range m.Common.Flags {
		flags = append(flags, k)
	}
	sort.Strings(flags)
	for _, k := range flags {
		fmt.Fprintf(b, "Every command takes `--%s`: %s\n\n", k, m.Common.Flags[k].Doc)
	}
	b.WriteString("Give each flag once: a repeated flag replaces the earlier value, so `--only a --only b` acts on `b` alone. A `string[]` flag, and `--only`, takes a comma-separated list.\n\n")
	env := make([]string, 0, len(m.Common.Envelope))
	for k := range m.Common.Envelope {
		env = append(env, k)
	}
	sort.Strings(env)
	b.WriteString("Every JSON result also carries these fields, which the Output blocks below leave out: ")
	for i, k := range env {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(b, "`%s` (%s)", k, m.Common.Envelope[k])
	}
	b.WriteString(". A type ending in `?` may be absent. `error` says what went wrong and `code` is its stable name ([SPEC §4](../SPEC.md#4-command-manifest)).\n\n")
}

// outcomeList renders a command's outcomes with their exit codes, by exit
// code and then name.
func outcomeList(outcomes map[string]int) string {
	names := make([]string, 0, len(outcomes))
	for k := range outcomes {
		names = append(names, k)
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := names[i], names[j]
		if outcomes[a] != outcomes[b] {
			return outcomes[a] < outcomes[b]
		}
		return a < b
	})
	for i, k := range names {
		names[i] = fmt.Sprintf("`%s` (exit %d)", k, outcomes[k])
	}
	return strings.Join(names, ", ")
}

// Docs renders docs/COMMANDS.md.
func Docs(m *manifest.Manifest) ([]byte, error) {
	var b bytes.Buffer
	fmt.Fprintf(&b, "# bops commands (contract %d)\n\n", m.Contract)
	b.WriteString("Generated from `bops/commands.json` by `bops gen docs`. Do not edit by hand.\n\n")
	b.WriteString("Exit codes: ")
	keys := make([]string, 0, len(m.Common.Exit))
	for k := range m.Common.Exit {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		if i > 0 {
			b.WriteString("; ")
		}
		fmt.Fprintf(&b, "**%s** = %s", k, m.Common.Exit[k])
	}
	b.WriteString(".\n\n")
	docsCommon(&b, m)

	b.WriteString("| Command | Intent | Kind |\n|---|---|---|\n")
	for _, c := range m.Commands {
		fmt.Fprintf(&b, "| `%s` | %s | %s |\n", c.Name, c.Intent, c.Kind)
	}
	b.WriteString("\n")
	b.WriteString("Three more commands serve bindings and are not in the manifest: `bops manifest` prints `commands.json`; `bops gen <target> [--out <dir>]` renders a binding (`cc`, `clj`, `codex`, `docs` or `mcp`, which also takes `--enable-writes`); `bops serve-mcp [--enable-writes]` serves the MCP tools on stdio.\n\n")

	for _, c := range m.Commands {
		fmt.Fprintf(&b, "## `bops %s`\n\n", c.Name)
		if c.Intent != "" {
			fmt.Fprintf(&b, "%s\n\n", c.Intent)
		}
		if len(c.Args) > 0 {
			b.WriteString("| Arg | Type | Default | Doc |\n|---|---|---|---|\n")
			for _, an := range c.ArgNames() {
				a := c.Args[an]
				typ := strings.ReplaceAll(a.Type, "|", "\\|")
				if a.Type == "enum" {
					typ = "enum: " + strings.Join(a.Values, " \\| ")
				}
				def := ""
				if a.Default != nil {
					def = fmt.Sprintf("`%v`", a.Default)
				}
				fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", argCell(an, a), typ, def, a.Doc)
			}
			b.WriteString("\n")
		}
		if c.PreviewOnly() {
			b.WriteString("Agents: preview only. The MCP tool is served read-only, without `--enable-writes`, and refuses `dry-run: false`; the generated skills tell the agent to leave the real run to a person (instructions only: an agent with a shell can still type it). `--dry-run=false` runs at the CLI, decided by a person (or a job a person scheduled).\n\n")
		}
		for _, an := range c.ArgNames() {
			if c.Args[an].PersonOnly() {
				fmt.Fprintf(&b, "Agents: `--%s` is a person's, at the CLI. The MCP tool does not take it and refuses `%s: true`, and the generated skills do not list it. In Claude Code the opt-in guard hook refuses an agent's `--%s` (any value but false), whatever lock.mode is; elsewhere an agent with a shell can still type it.\n\n", an, an, an)
			}
		}
		if len(c.Preconditions) > 0 {
			b.WriteString("Preconditions: " + strings.Join(c.Preconditions, "; ") + ".\n\n")
		}
		if len(c.Never) > 0 {
			b.WriteString("Never: " + strings.Join(c.Never, ", ") + ".\n\n")
		}
		if len(c.Effects) > 0 {
			ek := make([]string, 0, len(c.Effects))
			for k := range c.Effects {
				ek = append(ek, k)
			}
			sort.Strings(ek)
			b.WriteString("Effects by reason: ")
			for i, k := range ek {
				if i > 0 {
					b.WriteString("; ")
				}
				fmt.Fprintf(&b, "`%s` → %s", k, c.Effects[k])
			}
			b.WriteString(".\n\n")
		}
		if c.Retry != nil {
			fmt.Fprintf(&b, "Retry: on %s, %d time(s), after %d ms.\n\n", c.Retry.On, c.Retry.Times, c.Retry.AfterMS)
		}
		if len(c.Wraps) > 0 {
			b.WriteString("Wraps: `" + strings.Join(c.Wraps, "`, `") + "`.\n\n")
		}
		if len(c.Outcomes) > 0 {
			b.WriteString("Outcomes: " + outcomeList(c.Outcomes) + ".\n\n")
		}
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, c.Output, "", "  "); err != nil {
			return nil, fmt.Errorf("gen docs: %s output: %w", c.Name, err)
		}
		b.WriteString("Output:\n\n```json\n")
		b.Write(pretty.Bytes())
		b.WriteString("\n```\n\n")
	}
	return b.Bytes(), nil
}
