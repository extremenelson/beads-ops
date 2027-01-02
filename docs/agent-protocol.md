# Agent protocol: beads-ops

Shared conventions: `docs/team-workflow/reference-agent-dispatch.md` in the
development-collaboration repo, format `v:2` of its `reference-protocol-file.md`. Follow
them; this file adds only what is ours. The day-to-day loop for this repo is the `bops`
skill (`.claude/skills/bops/SKILL.md`) and [PROCESS.md](PROCESS.md).

- **Gate:** from `bops/`: `test -z "$(gofmt -l .)"`, `go vet ./...`, `bash ../scripts/test-bops.sh`
  (every package's tests, uncached, with `bops/internal/intent` split across processes; it
  fails if any listed test reports no result),
  `go run ./cmd/bops gen docs | diff - ../docs/COMMANDS.md` and
  `sh ../scripts/check-bindings.sh`. The two-replica suite (`BOPS_INTEGRATION=1`, a pinned
  `bd`) runs in CI. A docs-only change needs only the last two.
- **Isolation:** branch `work/<id>`, under `/bead-loop` and by hand alike. Stale-check
  match: `^refs/heads/work/<id>$`. No per-worktree setup. Under `/bead-loop` the loop
  gives each agent its worktree and claims for it from the main checkout; the agent never
  calls `bops`. By hand, `bd worktree create .worktrees/<id> --branch work/<id>`, then
  `bops claim` from inside it, because a bops claim belongs to the worktree that made it.
- **Landing path:** a branch and a GitHub pull request that a human merges; no auto-merge,
  and the loop arms none on GitHub. The landing skill is `/land-mr`, which stops at the
  open pull request.
  For `/land-mr`: **Target branch:** `main`.
  **Commit subject:** ends with the bead ID in parentheses; a ledger export commit names
  the beads it follows instead.
  **Open the MR with:** a push, `git push -u origin HEAD`, then `gh pr create --base main`.
  **MR body:** the bead ID, what changed and why, and the gate commands that ran with their
  result.
  **Pre-push audit:** none. The gate is the check before commit. CI reports its
  checks on every pull request, but runs the suites only when one touches a path the
  suites depend on: `bops/`, `SPEC.md`, the bindings, the installed skills, their scripts,
  the workflows, `docs/COMMANDS.md` and a few more (the `changes` job in
  `.github/workflows/bops.yml` has the list). On any other docs-only pull request the
  checks pass without testing anything, so the gate is its only real check.
- **Host:** github. Origin is `github.com/extremenelson/beads-ops`.
- **Carve-outs:** changes to the contract (`SPEC.md`, `bops/commands.json`), CI
  (`.github/`), agent instructions (`AGENTS.md`, `CLAUDE.md`, `.claude/`, `.agents/`) and
  this file. Every pull request here waits for a human merge anyway.
- **Carve-outs block dispatch:** yes.
- **Blocking labels:** none.
- **Max agents:** none.
- **Loop auto-merge:** none.
- **Claim tool:** bops
  This ledger's claims go through `bops claim`; raw
  `bd update --claim` bypasses the claim lock and is never used here (PROCESS §12).
- **GitLab issue sync:** not configured.
- **Close contract:** do not close the bead at hand-off. Under `/bead-loop` the orchestrator
  then runs `bops land <id> --ref <pr-url> --sha <sha> --verify`, which records the pull
  request on the bead, and `bops release <id> --reason done`, which leaves it landing; work
  landed by hand runs the same two commands. After a human merges, only a person closes
  it: they preview `bops sweep` and run `bops sweep --dry-run=false --only <would_close_only entries>`,
  which closes it once the forge reports the pull request merged, and then commit the
  ledger export (PROCESS §8). After a change to `bops/` merges, rebuild the installed
  binary with `(cd bops && go install ./cmd/bops)`; `bops doctor` warns when it is older. `/bead-loop --cleanup` does not close beads here: it closes
  with plain `bd close`, which leaves the bead's claim ref behind (PROCESS §12).
  Epics and beads with no pull request are closed by a lead with
  `bd close <id> --reason "…"`; `bops sweep` lists a released one under
  `needs_lead`, not `pending`, so do not wait on those.
