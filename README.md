# beads-ops

[![CI](https://github.com/extremenelson/beads-ops/actions/workflows/bops.yml/badge.svg?branch=main)](https://github.com/extremenelson/beads-ops/actions/workflows/bops.yml?query=branch%3Amain)
[![Release](https://img.shields.io/github/v/release/extremenelson/beads-ops)](https://github.com/extremenelson/beads-ops/releases/latest)
[![License: MIT](https://img.shields.io/github/license/extremenelson/beads-ops)](LICENSE)

**Run several coding agents on one [beads](https://github.com/gastownhall/beads) issue list without two of them doing the same work.**

Beads gives agents a shared to-do list that syncs through git. But `bd update --claim` only checks the copy on its own machine, so two machines can both claim the same issue (a "bead") and both be told it worked. When they sync, the later claim usually replaces the earlier one, and no command tells the first agent it lost. `bops` is a small command-line tool on top of `bd`. It takes each claim through your git remote, so one agent gets the bead and the other is told right away, with another bead to try:

![Two terminals, alice on a laptop and bob on a server, run bops claim on the same bead at the same moment. One prints outcome=claimed and exits 0. The other prints outcome=lost, names the next free bead and exits 3, then claims that bead.](docs/assets/claim-race.svg)

It covers the rest of an agent's working day too:

- **Pick work that's ready.** `bops next` lists beads that nothing blocks and that say what "done" means.
- **Pick up where another agent stopped.** `bops note` records progress and the next step on the bead, and warns when the next step is missing.
- **Close work only when it has merged.** `bops land` records the pull request, and `bops sweep` closes the bead after GitHub or GitLab says it merged.
- **Find abandoned work.** `bops stale` lists claims that have gone quiet, and `bops reap` gives back the ones with no work in them.

Every command prints JSON when piped and answers with its exit code, so any agent that can run a shell command can use it. Claude Code is the best-tested; [other harnesses](bindings/README.md) are at different stages.

## Install

You need `git`, [`bd`](https://github.com/gastownhall/beads) 1.3 or later, and Go:

```bash
go install github.com/extremenelson/beads-ops/bops/cmd/bops@v0.7.4
```

No Go? Download a [release binary](bops/README.md#install) for Linux, macOS, Windows or Termux. Then take the [ten-minute tutorial](docs/tutorial-first-loop.md) on a scratch ledger, or go to the [quickstart](#quickstart-one-developer-one-repo) to set up a real repo.

**Status: early.** `bops` v0.7.4 is the latest release. Its output format, contract 1, has been frozen since v0.1.0 (2026-11-12); the process docs are still drafts. The maintainer uses it daily with Claude Code. The bindings for Hermes, another agent harness, and Kestrel, the maintainer's Clojure orchestrator, are drafts. CI tests `bd` 1.3.4 and 1.5.1; pin one `bd` version per shared ledger. Field names and `bd` behaviors are verified against upstream at the commit pinned in [`vendor/beads-skill/SOURCE.md`](vendor/beads-skill/SOURCE.md).

## Quickstart (one developer, one repo)

You need a repo with a git `origin` you can push to, plus the tools under [Install](#install) and `jq`. These steps were run as written with `bd` 1.5.0 and Claude Code's settings files; for another harness, replace step 3 with its [binding](bindings/README.md).

```bash
# 1. set up the ledger
cd your-project
bd init                                   # also installs bd's agent files and its Claude Code hook
bd dolt remote list                       # must show origin, on the same repository as git's origin
bops doctor                               # can the claim lock work against origin? exit 0 = yes
#    one machine, no shared remote: echo '{"lock":{"mode":"none"}}' > .bops.json

# 2. adopt the process
git clone https://github.com/extremenelson/beads-ops ../beads-ops
mkdir -p docs
cp ../beads-ops/docs/PROCESS.md docs/
cat ../beads-ops/bindings/claude-code/CLAUDE.md.snippet >> CLAUDE.md

# 3. install the bops skill, the /bops-next command and the session-start hook
bops gen cc --out .claude
jq -s '.[0] * .[1] | del(._comment)' .claude/settings.json .claude/hooks.json > .claude/settings.tmp
mv .claude/settings.tmp .claude/settings.json
rm .claude/hooks.json .claude/guard-hooks.json
git add .claude CLAUDE.md docs/PROCESS.md
if [ -f .bops.json ]; then git add .bops.json; fi
git commit -m "Adopt bops"
git push origin HEAD                      # or push a branch and open a pull request
bops sync                                 # publish the ledger; run it again to pull and push later
```

The `jq` line replaces every `SessionStart` hook in `.claude/settings.json`, which is how `bd`'s own hook makes way for `bops session-start`. If you have other `SessionStart` hooks, merge by hand. To also refuse raw `bd` claims, merge `guard-hooks.json` instead of deleting it ([how](bindings/claude-code/README.md#using-bops)).

Then the loop, from inside the repo. `bd-a1b2` stands for an id that `bops next` prints:

```bash
bd create "Add a --verbose flag" -t task -p 2 --acceptance "--verbose prints each step"
bops next                                 # ranked, workable candidates
bops claim bd-a1b2 && echo mine           # exit 0 claimed or held; exit 3 lost or refused: pick another
echo "NEXT: write the parser test" | bops note bd-a1b2
bops land bd-a1b2 --ref <pr-url> --sha <sha>   # record where the work went; never merges
echo "Added --verbose; tests pass" | bops release bd-a1b2 --reason done --file -   # or blocked|scope|abandoned|human
bops sweep                                # preview: which landed beads have a merged PR
bops sweep --dry-run=false --only <would_close_only>   # you, not an agent: close those
```

New to `bops`? The [tutorial](docs/tutorial-first-loop.md) walks this loop on a scratch ledger with real output at every step.

`bops claim` takes a bead through a git ref on your remote (`refs/bops/claims/<id>`), so two machines can never both hold it. `bd update --claim` cannot promise that across machines. Claims made with raw `bd` bypass the lock. The Kestrel binding claims through `bops claim`. Docs here also mention `/bead-loop`, the maintainer's Claude Code skill that runs several agents on one ledger; it isn't part of this repo, and `bops` doesn't need it. If you do use it, set `**Claim tool:** bops` in the repo's protocol file, or it claims through raw `bd`. When something gets stuck, [`PROCESS.md` §12](docs/PROCESS.md#12-recovery-runbook-bops-ledgers) is the runbook.

For a team on many machines, follow [`docs/MULTI-DEV-PLAN.md`](docs/MULTI-DEV-PLAN.md) phases 0–5.

## What's here

`bops` is one part of this repo: an operating layer for beads, for teams running multiple developers, machines and coding agents on one issue graph. Beads deliberately stops at the mechanics (`bd ready`, `bd prime`, Dolt sync) and leaves the *policy* open: who closes epics, what a handoff note must contain, when a bead is actually workable, how sync runs on a laptop that's sometimes offline. This repo fills that gap with opinionated, tested defaults you can adopt wholesale or cherry-pick.

| Path | What it is |
|---|---|
| [`SPEC.md`](SPEC.md) | **`bops` contract 1** — the intent-level command layer over `bd`: glossary, ledger state conventions, the claim lock, command manifest, outcomes and exit codes, `next` ordering, lint rules, forge adapter, generated bindings |
| [`bops/`](bops/) | Go reference implementation of `SPEC.md`: `session-start next claim note renew release land sweep sync status stale reap gc lint gates deps doctor guard version`, plus `serve-mcp` for MCP clients and `gen` for bindings; `bops/commands.json` is the manifest every binding is generated from; [`docs/COMMANDS.md`](docs/COMMANDS.md) is its generated reference |
| [`docs/`](docs/README.md) | **Start here.** Index of everything below, plus a [tutorial](docs/tutorial-first-loop.md) (one bead through the loop in ten minutes), [how to set up the claim lock](docs/howto-claim-lock.md), the [configuration reference](docs/reference/configuration.md) and the [architecture](docs/ARCHITECTURE.md) |
| [`docs/adr/`](docs/adr/) | Architecture decisions with ranked options and switching conditions: [0001](docs/adr/0001-derived-read-model-not-write-path.md) derived read model, never a write path; [0002](docs/adr/0002-go-reference-implementation.md) manifest-driven CLI, Go reference implementation |
| [`docs/plan/`](docs/plan/) | One file per milestone; [`v0.1.0.md`](docs/plan/v0.1.0.md) is the epic + 14 tasks that [`scripts/plan/v0.1.0-beads.sh`](scripts/plan/v0.1.0-beads.sh) creates in the ledger |
| [`docs/research/`](docs/research/) | Dated research snapshots behind the ADRs; each carries a "status as of" header |
| [`docs/PROCESS.md`](docs/PROCESS.md) | The operating process: invariants, roles, session protocol, handoff-note contract, decomposition rules, gates, formulas, offline/multi-machine rules, a 21-row **workability checklist** for beads, and a **recovery runbook** for stuck claims |
| [`docs/MULTI-DEV-PLAN.md`](docs/MULTI-DEV-PLAN.md) | Topology decision (hub-and-spoke on your git remote, embedded Dolt, `bd sync`) with ranked alternatives and exact switching conditions; rollout in six phases (0–5); conflict and recovery runbooks; upgrade procedure |
| [`scripts/bd-lint-claim.sh`](scripts/bd-lint-claim.sh) | Pre-claim lint for ledgers without `bops` (`bops lint` replaces it). Exit 0 = workable, 1 = fix the bead, 2 = tool error. `--json` for agents |
| [`scripts/systemd/`](scripts/systemd/) | `beads-sync@.timer` for always-on machines, keyed on `bd sync` exit codes. No `bd reclaim` on a `bops` ledger |
| [`bindings/`](bindings/) | How each agent harness meets the process. [`claude-code/`](bindings/claude-code/) is the reference; [`hermes/`](bindings/hermes/) and [`kestrel/`](bindings/kestrel/) are the maintainer's stack. The [binding contract](bindings/README.md) is small — add yours |
| [`formulas/`](formulas/) | Distilled `bd` formulas (`*.formula.toml`) for repeatable workflows. Empty until a workflow has run twice |
| [`vendor/beads-skill/`](vendor/beads-skill/) | Upstream's `plugins/beads` tree, pinned. Theirs, not ours; refreshed by copy |

## The three invariants

Everything in `PROCESS.md` derives from these:

1. **The graph is the plan.** No markdown TODO lists. Work is a bead; durable facts are `bd remember`; everything else may die with the conversation.
2. **Notes are written for a reader with zero context.** Every `in_progress` bead carries a [handoff note](docs/PROCESS.md#4-handoff-notes) that ends with the next step, so a fresh agent — on any machine, after compaction — can resume.
3. **`blocks` means *cannot proceed*.** Only `blocks` affects `bd ready`. Preferences, context, and provenance use the other three edge types, or parallelism dies.

## Relationship to upstream

- Mechanics come from `bd prime` and upstream's skill; this repo never duplicates the CLI reference. Where upstream and `PROCESS.md` disagree on *how a command works*, upstream wins. Where they disagree on *policy*, this repo is making a deliberate choice and says so.
- Upstream's skill tree is vendored under `vendor/` with its commit pinned so the line between theirs and ours stays visible. Refresh: re-clone upstream, copy `plugins/beads/`, update `SOURCE.md`.
- Pieces that prove general (the lint, the sync timer) are candidates to contribute upstream.

## Contributing

Bindings for other harnesses (Aider, Cursor, Codex, OpenCode, Gemini CLI…) are the most useful contribution — see [`bindings/README.md`](bindings/README.md) for the four-point contract. Process changes should come with the failure they prevent. [`CONTRIBUTING.md`](CONTRIBUTING.md) walks through a first pull request, and the [code of conduct](CODE_OF_CONDUCT.md) applies everywhere in this project.

Found a vulnerability? Report it privately: [`SECURITY.md`](SECURITY.md).

## License and attribution

MIT © Alex Nelson. Developed and maintained with support from [ArchWise](https://archwise.cloud) — solution architecture for mid-market teams adopting agentic development. Upstream beads is MIT © Steve Yegge; see [`THIRD_PARTY_NOTICES.md`](THIRD_PARTY_NOTICES.md).
