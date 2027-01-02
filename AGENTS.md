# Agent instructions

This repo builds `bops`, a command-line tool on top of `bd` ([beads](https://github.com/gastownhall/beads)), and tracks its own work with both.

## Tasks

- Track all work in beads: no TodoWrite, and no markdown TODO or plan files. Keep lasting project facts with `bd remember`.
- **Claim, finish and sync with `bops`, never raw `bd`.** `bd update --claim`, `bd close` and `bd dolt push` bypass the claim lock, whatever `bd prime` or the `beads` skill says.

```bash
bops next             # Find available work
bd show <id>          # View issue details
bops claim <id>       # Claim work, from inside the bead's worktree
bops note <id>        # Record progress and the next step (text on stdin)
bops land <id> --ref <pr-url> --sha <sha> --verify   # Record the pull request
bops release <id> --reason done --file -             # Give it back, with what was checked on stdin
bops sync             # Sync the ledger with the remote
```

The `bops` skill has the full loop. [docs/agent-protocol.md](docs/agent-protocol.md) has this repo's branch, gate and landing rules, and [docs/PROCESS.md](docs/PROCESS.md) the policy.

The ledger is a local Dolt database, synced through `refs/dolt/data` on the git remote. `.beads/issues.jsonl` is a passive export: never `bd import` it to sync.

## Authority

- Do not commit, push or open a pull request without clear authority from the current request. Instructions from the user or an orchestrator come first.
- A person merges every pull request.
- When you stop, file beads for what is left, say what changed, what you checked and what you did not, and give the next command. If a sync or push is blocked, stop and report the exact command and error.

## Shell

Use flags that cannot prompt (`cp -f`, `mv -f`, `rm -f`, `ssh -o BatchMode=yes`): an alias with `-i` hangs an agent.

## Roles

Leads: Alex Nelson

Leads are the `BEADS_ACTOR` handles that set P0/P1, close epics, resolve `human` gates and take over another person's landing ([docs/PROCESS.md](docs/PROCESS.md) §1, §12).

<!-- Hand-written. `bd init` and `bd setup codex` add sections that say to claim with raw bd: remove them again. -->
