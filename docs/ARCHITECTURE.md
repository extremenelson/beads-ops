# How bops is built, and why

`bops` sits between coding agents and the beads issue tracker. Agents think in intents ("what next", "take it", "record where I am", "give it back", "prove it landed"); `bd` speaks in low-level writes. `bops` turns each intent into one command with a fixed JSON answer and exit code, and it adds the one thing `bd` can't promise yet: a claim that holds across machines.

This page explains the design. For exact behavior, read [SPEC.md](../SPEC.md) (normative) and the [command reference](COMMANDS.md). For the decisions behind it, read [ADR 0001](adr/0001-derived-read-model-not-write-path.md), [ADR 0002](adr/0002-go-reference-implementation.md) and the [claim-lock design](designs/bops-claim-lock-v0.1.0.md).

## The problem

Two failures drove the design.

**Every team rewrites the same wrappers, and the copies drift.** Before `bops`, the readiness filter, the handoff-note format and the "is this bead really workable" rules lived in shell aliases, jq one-liners, a Clojure orchestrator and prompt text. Each copy encoded the rules slightly differently, so an agent in one harness would claim a bead an agent in another harness considered off limits.

**`bd update --claim` holds on one replica only.** In a two-replica test on `bd` 1.3.4, both replicas claimed the same bead. A's push succeeded, B's was rejected; B pulled, Dolt settled the assignee last-write-wins in B's favor, and B pushed. The agent that had been told "claimed" on A had silently lost the bead. Two agents on two machines then worked the same task. When both claims are made in the same second there is no later one to pick, and B's pull stops on a merge conflict instead ([both outcomes, on `bd` 1.3.4 and 1.4.2](research/2026-11-ledger-contention.md#two-raw-claims-of-one-bead-2026-12-29)).

## The approach

### One executable, one manifest

```
  harness bindings              Claude Code skill + hooks, Kestrel (Clojure), Codex, MCP …
  (generated or hand-written)   call the CLI and read its JSON; never re-implement a rule
            │
            ▼
  bops CLI  ── commands.json (embedded) ──► bops gen docs ──► docs/COMMANDS.md
                                          ├► bops gen cc ───► bindings/claude-code
                                          ├► bops gen codex ► bindings/codex
                                          ├► bops gen clj ──► bindings/clojure
                                          └► bops gen mcp ──► bindings/mcp
  cmd/bops     the contract: commands, args, outputs, exit codes
            │
            ▼
  internal/intent      next, claim, note, land, release, sweep, stale, status, sync, lint, gates, deps, session-start, doctor
     │         │              │                 │
     ▼         ▼              ▼                 ▼
  internal/  internal/     internal/          internal/
  bdx        lock          forge              runstate
  bd --json  git refs on   gh / glab:         ~/.local/state/bops/<hash>/
  (all       the remote    "has this PR       run ids, hold journal,
  ledger     (ownership)   merged?"           events.jsonl
  reads and
  writes)
```

[`bops/commands.json`](../bops/commands.json) is the contract: every command, argument, wrapped call and output field. It is compiled into the binary (`go:embed`), printed by `bops manifest`, and rendered to [docs/COMMANDS.md](COMMANDS.md) by `bops gen docs`. CI fails if the rendered file and the manifest disagree, and a golden test pins the generator's output. Bindings are meant to be generated from the same bytes, so a binding and the binary it calls can't disagree about the contract. Five targets exist: `docs`; `cc`, which generates the Claude Code skill, hooks fragment and `/bops-next` command in `bindings/claude-code`; `codex`, the same skill and a Codex hooks fragment in `bindings/codex`; `clj`, a Clojure namespace with one fn per command and a Malli schema per output in `bindings/clojure`; and `mcp`, the tool list `bops serve-mcp` serves, in `bindings/mcp`. CI checks every generated binding the same way. The Kestrel orchestrator's policy (`bindings/kestrel/beads.clj`) stays hand-written and calls the generated namespace. A Hermes generator is planned ([SPEC §8](../SPEC.md#8-harness-bindings-generated)).

Rules live in exactly one place. A binding that needs a fact calls a command that returns it. `next` is the only place ordering lives; `lint` and `next` share the one implementation of the workability rules.

### Packages

Each package owns one outside system, so no other code has to know about it:

| Package | Owns | Depends on |
|---|---|---|
| `cmd/bops` | argument parsing, config loading, exit codes, time budgets per command | everything below |
| `internal/intent` | the commands themselves; deterministic given the `bd` runner's replies | `bdx`, `lock`, `forge`, `ledger`, `runstate` |
| `internal/bdx` | every call to `bd`; a `Runner` interface with a real `Exec` and a test `Fake` | none |
| `internal/ledger` | `bd`'s JSON field names and decoding | none |
| `internal/lock` | the claim ref: refnames, message format, push classification, `doctor` | `runstate` |
| `internal/runstate` | per-machine state that must never reach the ledger | none |
| `internal/forge` | what a pull request is (`github`, `gitlab`, `none`) | none |
| `internal/config` | `.bops.json`, user config, `BOPS_*` env | none |
| `internal/manifest` | parsing and validating `commands.json` | none |
| `internal/gen` | binding generators, pure functions of the manifest | `manifest` |

`bops` uses the Go standard library only, and it shells out to `bd --json` rather than linking the beads library, so its contract can be checked against any `bd` build ([ADR 0002](adr/0002-go-reference-implementation.md)). `bdx.Runner` is the seam for opening the ledger in-process later.

### Where each kind of state lives

| State | Lives in | Written by | Merges across machines? |
|---|---|---|---|
| Issue data (title, status, deps, acceptance) | the Dolt ledger | `bd`, always | yes, through Dolt sync |
| Events (`bops:claimed`, `bops:note`, `bops:landed`, `bops:released`) | bead comments | `bops` via `bd comments add` | yes; two replicas' comments both survive |
| Landed evidence (PR URL, sha) | `metadata.bops` on the bead | `bops land` via `bd update --metadata` | yes |
| Who holds a bead | `refs/bops/claims/<id>` on the git remote | `internal/lock` | n/a: one ref, compare-and-set by git |
| Display of the holder (assignee, `run:`, `bops:landing`) | the ledger | `bops`, best effort after the ref | yes, and `sync` repairs it |
| Run identity, hold journal, event log | `$XDG_STATE_HOME/bops/<repo-hash>/` | `internal/runstate` | never leaves the machine |

`bops` never writes issue data outside `bd`, and never adds tables or files to the ledger ([ADR 0001](adr/0001-derived-read-model-not-write-path.md)). Events go in comments rather than the `notes` field because comments merge across Dolt sync and `notes` conflicts.

### The claim lock

Ownership is one git ref per claimed bead, on the same remote the ledger already syncs through. No server, no new service. Its value is a commit on the empty tree whose message records `run`, `actor`, `machine`, `state` (`held` or `landing`), `gen` (the claim's generation, one more after each takeover), a random `nonce` and `at`.

A claim is a **create-only push**: `git push --force-with-lease=<ref>: <sha>:<ref>`. Git applies a lease atomically on the server, so when two machines push at once, exactly one wins. Measured on GitHub: one winner in 40 of 40 create races and 20 of 20 takeover races.

Every ref write follows one protocol, inside `internal/lock`:

```
  1. journal "about to push sha X for bead B"   (local state file, under a file lock)
  2. git push --force-with-lease …               (network; no file lock held)
  3. classify: success, or re-read the ref with ls-remote
        holds X            → we won (the acknowledgement was just lost)
        holds another sha  → lost
        unchanged          → unreachable, nothing written
  4. record the result in the journal
  5. then, best effort: bd assignee, run: label, bops:claimed comment (local ledger;
        a claim does not push: the machine's next land, release, sync, or a reap
        or sweep that acts, publishes it)
        failure here → ledger_pending: true; the next `bops sync` repairs it
```

The journal entry is written before the push, so a crash or a lost reply is settled at the next `sync` by reading the ref, rather than guessed. **The ref decides; the ledger displays.** No ownership decision reads the assignee or labels, so a stale display can't cause a double claim.

`next` fetches every claim ref into `refs/bops/seen/*` in one round trip and skips the beads another run holds (lint rule W14), because the ledger lags the refs: a bead claimed on another machine reads open here until that ledger push lands and this clone pulls. Offline it warns and uses the last `sync`'s copy. It can still be out of date by the time you claim; `claim` is what decides, and `claim --next` walks on to the next candidate when it loses.

Landing and closing are separate on purpose. `release --reason done` rewrites the ref to `state=landing` instead of deleting it, so nobody else can claim a bead whose PR is still open. Only `sweep` (once the forge says the PR merged) or a human closes it. `sweep` closes on the ledger its own pull left; a landing made elsewhere after that pull can merge in under the close when its push is rejected and retried (Dolt merges the landed record and `status=closed` cell by cell, with no conflict), so after a push that pulled, `sweep` reads each bead it closed again and reopens one whose latest landed record changed to `in_progress`, keeping that landing for a later `sweep` (with `bops:landing` back unless a `run:` label shows it held), with a warning, then pushes again. Before its ledger writes, a done release marks its hold `release_pending` in the journal; a display write or push that fails keeps that hold, so `bops sync` (or the next command on the bead from this clone, or a `sweep` from it) writes and pushes the display, then drops the hold and leaves the landing ref for `sweep`. The mark records the releasing run and its op id (`release_run`, `release_op`), so the display is written as that release even when it was another run's stranded hold. A hold whose live ref is already landing but which was never marked (the release stopped in between) is finished the same way by `sync`, or by the next command on the bead from this clone (which would otherwise refresh it back to `state=held`), or by a `sweep` from it; a hold whose own claim commit is a held one here is not read on the remote for this. It is written as that release: the release records its run and op on the hold before the ref goes landing (write-ahead, the same two fields with nothing marked pending, plus `release_sha`, the hold's sha it was written over), and stops if it cannot; the record is used only for a landing that replaced that sha, and any later confirmed write drops it, so a landing a bops before `release_sha` writes later as the same run (it drops the field) is not taken for an earlier write-ahead whose own landing never landed; a landing with no such record (written by a bops before the write-ahead) is written as the run the landing commit names, under that run's op id of a done release without text. If this clone's ledger shows the bead closed by hand while the display was still owed (`sync` pulls first, so it sees a close made elsewhere), the finish writes the display without `bops:landing` (which `sweep`, reading in-progress beads only, would never take off a closed bead): it clears the assignee and `run:` labels, takes off a `bops:landing` a half-written display left, and adds the `bops:released` comment, so the bead no longer reads as claimed and the releasing run's repeat answers `replayed`; then it pushes and drops the hold, and `gc` deletes the landing ref. A release that writes its display itself goes through the same check before it writes anything else (with the lock off or for a hold claimed with it, as well), whatever its reason and before the land check, so a first release on a bead already closed by hand, with or without a land record, writes the same display, with its text and its own reason, never changes the bead's status (a `scope` release no longer reopens it) and answers `released` with a warning naming the close; its claim ref is deleted, leased on the sha the release just verified, rather than go landing or be left for `gc`, which keeps a closed bead's ref written after its last ledger change (a delete that fails answers `ref_pending` and `bops sync` finishes it). `note` and `renew` refuse a bead the ledger shows closed, so a claim ref is not refreshed past the close either. A pending release finished on a closed bead leaves its landing ref for `gc`, which deletes it: it was written before the display, so it is older than the bead's last ledger change. Every other command reaches a finish or a release without a pull, so a close made in another clone can arrive under a display that carries `bops:landing`: merged in by the display push's own retry pull (Dolt auto-merges the two row edits), or by another process on this clone's ledger. So once a done display's push lands the bead is read again on this clone's ledger (a local read, no pull); a closed one showing no other run's claim gets the same cleanup, minus a second `bops:released` comment, and is pushed again. A cleanup that fails keeps the hold, so the next command or `sync` checks again, even once `gc` has deleted the landing ref (a read of the bead that fails then keeps the hold too), and `claim --resume` refuses while it is owed; a release that keeps no hold only warns. A close pushed from another clone after the display's push landed is merged in by that clone's pull, which no bops command sees; it is not covered here. A done display is written only on an in-progress bead: on one a person set `blocked`, `deferred` or `open` (after the land check), a first release or the finish of an owed display (lock on or off) gives it back as on a closed bead, the `bops:released` comment written and the claim taken off with no `bops:landing` (which `sweep` would never take off) and no status change, its claim ref (or landing ref) deleted rather than left for `gc`, with a warning that `sweep` will not close it, and the `needs-human` label added so the bead leaves every loop's ready list (a failed label write still releases, and the warning says so). Another run's claim shown is left alone. A display write that first sees the bead parked (after the ref went landing) writes the same and leaves the landing ref, which `gc` deletes once it sees that comment.

### Single-machine mode

`lock.mode: none` in the committed `.bops.json` turns the ref off. Claims fall back to `bd update --claim`, which keeps worktrees of one clone apart and nothing more. It exists so a solo repo with no remote can still use the loop. Only the repo file can choose it, so one machine on a shared ledger can't quietly opt out of the lock ([configuration](reference/configuration.md#lockmode)).

## Trade-offs

- **Claims need the network.** `claim`, `release` and `land` refuse with `unreachable` when the remote can't be reached. `note` and the work itself keep going offline. That's the price of a lock that holds across machines.
- **The lock only covers `bops`.** A raw `bd update --claim`, `bd reclaim`, or an older `bops` that predates the lock bypasses it. Every machine on a ledger has to run a lock-aware `bops`. `/bead-loop` claims through `bops claim` when the repo's protocol file sets `**Claim tool:** bops`; with no such line it claims through raw `bd` and is outside the guarantee, so set that line on every `bops` ledger.
- **The actor isn't authenticated.** Anyone with push access can write a claim ref under any name. The actor check on `claim --resume` is a safety rail, not access control. Access control is whoever can push to the remote.
- **The forge must accept custom refs.** A host that rejects pushes under `refs/bops/` gives `lock_unsupported`, and there's no fallback.
- **Two writes per claim.** A ref push, then the ledger display, written to the local ledger only (the machine's next ledger push publishes it). On other machines raw `bd show` and `bd ready` can show a held bead unassigned and ready until then; `bops status` and `doctor` report an unpublished ledger.
- **Shelling out to `bd` costs startup time on every call.** Accepted for v0 so the contract is verifiable against any `bd`; `bdx.Runner` leaves room for an in-process ledger later.
- **The lock is temporary by design.** It's deleted the day `bd` offers a cross-replica compare-and-set.

## Alternatives considered

From the [claim-lock design](designs/bops-claim-lock-v0.1.0.md#approaches-considered):

- **Partition machines by `pool:` label.** Rejected: two machines sharing a pool still race.
- **Reconcile inside `bd`: pull, claim, push, and the loser undoes.** Rejected: the undo is itself a write that can lose to last-write-wins.
- **Wait for a cross-replica compare-and-set in `bd`.** Rejected for v0.1.0 because the loop couldn't wait on upstream's schedule. The lock goes away when that ships.
- **Publish the ledger before `claim` returns.** The first version of the design. Rejected because it needed a five-state recovery table that three review rounds kept finding defects in. Letting the ledger lag behind the ref removed most of those states.

From [ADR 0002](adr/0002-go-reference-implementation.md#options-considered), on where the commands live:

- **A Claude Code plugin only.** Rejected as the home because it locks the semantics into one harness. It survives as a binding generated from the manifest.
- **An MCP server first.** Rejected as the core: 10-50k tokens of tool definitions against about 1-2k for a skill, a 25k-token result cap, and MCP can't serve hooks. It shipped later as one more [binding](../bindings/mcp/README.md).
- **Kestrel-native only, or a fork of `bd` with custom tables.** Rejected: hooks need a zero-daemon binary, and a second write path breaks [ADR 0001](adr/0001-derived-read-model-not-write-path.md).

On language, Go beat TypeScript/Bun (the runner-up), Babashka and POSIX sh: one static binary on every target including Termux, and the same ecosystem as `bd`.

## Related

- [Tutorial: your first bops loop](tutorial-first-loop.md)
- [How to set up the claim lock](howto-claim-lock.md)
- [PROCESS.md §12 recovery runbook](PROCESS.md#12-recovery-runbook-bops-ledgers): what to do when a claim is stuck.
- [`bops/testdata/README.md`](../bops/testdata/README.md): the GitHub race measurements.
