---
name: bops
description: Work a beads issue through the bops loop (next, claim, note, land, release). Use when picking up, resuming, finishing or giving back a bead yourself in a repo that uses bops; not in an agent /bead-loop dispatched.
---

# bops: the work loop for a bead

`bops` wraps `bd` in intent-level commands. Every command prints JSON when piped: read `ok`, `outcome` and `code`.

An agent whose orchestrator claimed for it (`/bead-loop`) follows the orchestrator, not this skill. A repo protocol file (`docs/agent-protocol.md`) wins on branch, worktree, landing and sync.

A claim is a git ref on `origin`, safe across machines; raw `bd update --claim` bypasses it. `claim`, `release` and `land` need the network.

## The loop

1. **Orient.** Run `bd list --status in_progress --json`. Work the bead the person named, else unfinished work first. A bead in your name may be another session's (agents share names): read `bd comments <id>`, or ask. `bops:landing` means waiting on its PR.
2. **Choose.** Run `bops next`. Usually take the first. `W17`: given back repeatedly; read `bd comments <id>` first. `bd show <id>` gives its acceptance criteria.
3. **Make a worktree, then claim inside it.** Your run identity belongs to the worktree. `<id>` is the bead id verbatim, never shortened or slugged: `bops reap` finds work by it.
   ```bash
   bd worktree create .worktrees/<id> --branch work/<id>
   cd .worktrees/<id>
   bops claim <id>
   ```
   If `bd worktree create` refuses, use `git worktree add .worktrees/<id> -b work/<id>`. On `lost` or `refused`, run `git worktree remove .worktrees/<id>` and choose again: `next_candidate` names one. `held`: this run already has it; carry on. Never `--force` a claim: a takeover (only after `stale_minutes` idle, `.bops.json`, default 120) is a person's call.
4. **Work.** Run `bops` from inside the worktree until step 7. Put the bead id in commit titles.
5. **Note your progress.** Run `bops note` at each milestone, **at least once an hour during long turns**, and before you stop. With no note for `stale_minutes`, others count it abandoned. `note` refreshes the claim and works offline:
   ```bash
   bops note <id> <<'EOF'
   Finished the parser. Tests pass.

   NEXT: wire it into cmd/bops and add the failing-input case.
   EOF
   ```
   Write for a stranger. End with a paragraph starting `NEXT:`, `BLOCKER:`, `KEY DECISION:` or `REF:`. Text goes via stdin or `--file`, never an argument.
6. **Open the PR, then record it.** Push your branch, open the PR against the base the person named, else the default branch, then:
   ```bash
   bops land <id> --ref <pr-url> --sha "$(git rev-parse HEAD)" --verify
   ```
   `land` records evidence; it never merges or closes. `--verify` checks the PR is at that commit. Add `--forge github|gitlab` only if `--verify` says no forge is configured. No PR (operator task, ledger-only change)? Use `--forge none --ref <commit-sha>`, or `--ref note:<text> --sha <sha>`; a lead closes it.
7. **Let go, with evidence:** what was done, which checks ran, their results.
   ```bash
   bops release <id> --reason done --file - <<'EOF'
   Added --verbose. go test ./...: all pass.
   EOF
   ```
   Then `git worktree remove .worktrees/<id>` from the main checkout.
8. **Before you stop,** run `bops sync` (main checkout if the worktree is gone).

## Giving a bead back

Run `bops note` saying why, then `bops release <id> --reason <reason>`.

| Reason | When | What happens |
|---|---|---|
| `done` | Work is landed | Stays in progress until its PR merges |
| `blocked` | A dependency stops you | Becomes blocked |
| `scope` | The bead is wrong or too big | Back to the pool after a cooldown |
| `abandoned` | You give up | Same as `scope` |
| `human` | A person must decide | Out of the pool until a person clears `needs-human` |

## Closing

Do not close beads yourself. `bops sweep` previews merged landings (`needs_lead`: for a lead); a person runs `bops sweep --dry-run=false --only <would_close_only>`.

## When something goes wrong

- **`refused`, `not held by this run`:** wrong directory (check `pwd` first), or another run owns the bead.
- **`release --reason done` is `refused` with `no land record`:** rerun `bops land` (no PR: step 6), then release again; you still hold the bead.
- **`lost`:** another run holds it now; `holder` says who. Stop and tell the person. A refused note's text is at `saved_to`.
- **`sync` lists `lost_claims`:** taken over; stop work on them.
- **`unreachable`, `git_auth`:** follow `retry` (`retry_after`: seconds to wait), or run the credential command in `error`. **`forge_refused`:** stop; report the forge's reason.
- **`could not save run state`, `state lock`:** another `bops` process is busy; retry once.
- **`ref_contention`:** another `bops` process here has the bead briefly. Rerun after a few seconds, at most 3 times; a refused note's text is at `saved_to`.
- **A write failed or lost its answer:** rerun it unchanged; if it landed, it answers `replayed: true`.
- **`ledger_pending: true`:** you still own the bead. Run `bops sync`; report it if that does not clear it.
- **Moving machines:** after `bops note` and a branch push, the person runs `bops claim --resume <id>` in the new machine's worktree; never in an autonomous loop.
- **A reviewer asks for changes after `release --reason done`:** run `bops claim --resume <id>` (lander only) in a worktree, then step 4. Exit 1 with `held: true`: follow `next`.
- **`stranded_holds`:** a removed worktree's hold; if abandoned, run `bops release <id> --reason abandoned` from any worktree of this clone. **`pending_releases`:** given back, not yet pushed or deleted; run `bops sync`.
- **A bead looks abandoned:** `bops stale` lists idle claims, orphan/parked refs; `bops reap` previews workless claims, `bops gc` refs to delete. Only a person acts (`--dry-run=false --only`, each entry's `only`) or `claim --force`: tell them. See PROCESS §12.

## Command reference (contract 1)

Generated by `bops gen cc`. If `bops version` reports a contract other than 1, stop and tell the person: this skill does not match the binary.

Exit codes: **0** done, or a read's verdict; **1** could not run: remote or ledger unreachable, precondition unverifiable, bd error; **2** usage; **3** negative verdict on a write: lost or refused, ok:false.

| Command | Kind | Intent |
|---|---|---|
| `bops next [--avoid-conflicts] [--caps] [--include-unworkable] [--n] [--pending] [--pool]` | read | What should I work on? |
| `bops claim [<id>] [--avoid-conflicts] [--next] [--resume]` | write | Take this bead for this run |
| `bops note <id> [--op-id] [--file <path>]` | write | Record where I am, keep the claim |
| `bops renew <id>...` | write | Heartbeat my claims, no comment |
| `bops release <id> [--drop-hold] [--op-id] --reason <reason> [--file <path>\|-]` | write | Give the claim back |
| `bops land <id> [--forge] [--op-id] --ref <ref> [--sha] [--verify]` | write | Record that work reached its destination |
| `bops sweep [--forge] [--only]` | preview | Close landed beads whose refs are merged |
| `bops stale [--all-machines] [--older-than]` | read | Claims nobody is working |
| `bops status [--mine] [--older-than] [--stale]` | read | Every claim on every machine |
| `bops reap [--forge] [--older-than] [--only]` | preview | Release stale claims that hold no work |
| `bops gc [--forge] [--only] [--ref-sha]` | preview | Delete claim refs nothing needs |
| `bops lint <id> [--strict]` | read | Is this bead workable? |
| `bops sync [--no-push]` | write | Pull, heartbeat, push — with the one retry |
| `bops doctor` | read | Can the claim lock work against its remote (lock.remote, default origin)? |
| `bops gates <id>` | read | What is blocking this bead's path? |
| `bops deps <id> [--engine] [--path] [--transitive]` | read | Blockers, dependents, longest path |
| `bops version` | read | Report bops, contract, and detected bd |
