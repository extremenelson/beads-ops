# Multi-machine reference

The limits, publishing rules and settings behind a `bops` ledger that several agents or machines share. The day-to-day rules are in [PROCESS §8](../PROCESS.md#8-multi-machine-and-offline). To choose a topology and roll it out, see the [multi-developer plan](../MULTI-DEV-PLAN.md).

- [Supported concurrency](#supported-concurrency)
- [When claims reach the remote](#when-claims-reach-the-remote)
- [The claim lock](#the-claim-lock)
- [Renewing claims from an orchestrator](#renewing-claims-from-an-orchestrator)
- [One machine, no lock](#one-machine-no-lock)
- [Dolt auto-commit](#dolt-auto-commit)
- [Runs, worktrees and actors](#runs-worktrees-and-actors)
- [Avoiding file conflicts with `touches:`](#avoiding-file-conflicts-with-touches)

## Supported concurrency

These limits were measured on [a local remote](../research/2026-11-ledger-contention.md#re-measured-with-claims-that-do-not-push-2026-11-27) and on [two real machines over GitHub](../research/2026-11-ledger-contention.md#two-real-machines-over-github-2027-01-02):

| Remote | Limit |
|---|---|
| Fast | At most 4 agents per machine, and at most 8 concurrent writers in total (2 machines x 4 agents) |
| Hosted | At most 2 `/bead-loop` machines of 4 agents each |

**How sure the hosted limit is.** With a Mac and a Linux host of 4 agents each on GitHub, 2 of 80 land and release pushes failed after their tries (2.5%), and nothing was lost. That is one run on one network. An emulated slow link (400 ms per git call) had 13% fail, past the switch condition below, so on a slow or distant remote count your own failures before adding the second machine. At 12 writers more than 1 land or release push in 10 failed even on a fast remote.

**Within these limits, expect:**

- claims of 5 to 10 s at the median, and up to about a minute for the slowest;
- lands and releases of 5 to 40 s at the median. On GitHub with two full machines, a third of lands took a minute or more, and the slowest 2.5 minutes;
- the odd land or release whose push fails after its tries (`landed locally; push failed`, or `ledger_pending` on a release). The next push or `bops sync` publishes it;
- the rare `database is locked` failure. A claim that fails on one leaves the bead free to claim again. A `release` that answers `error` leaves the bead held, so run it again.

One known bug remains: a `release --reason done` whose display write fails is not repaired, and the ledger can go on showing the bead held.

### When to switch to a central server

Move to one ([MULTI-DEV-PLAN §1](../MULTI-DEV-PLAN.md#measured-limits)) above these limits, or when more than 1 ledger push in 10 that carries a write fails after its tries. Every push logs one `ledger_push` line with its command, outcome and tries. This counts `failed` against `pushed`:

```bash
cat events.jsonl.1 events.jsonl 2>/dev/null | jq -r 'select(.step=="ledger_push" and .command!="sync" and .tries>0) | .outcome' | sort | uniq -c
```

- It covers `land`, `release`, `sweep` and `reap`. It leaves out `sync`, whose pushes often carry nothing, and pushes a stuck ledger stopped before any try.
- A failed line's `detail` tells a rejected push or the command budget from an unreachable remote.
- A land or release that failed on the local store before pushing logs no `ledger_push` line, so count those exits too.

## When claims reach the remote

Under `lock.mode ref`, a claim writes its display to this machine's ledger and does not push it. The next command from this machine that pushes publishes it: `land`, `release`, `bops sync`, or a `reap` or `sweep` that releases or closes something.

Until then, on another machine:

- raw `bd ready` and `bd list` can show a held bead as ready;
- `bops stale`, `reap` and `status` do not see the claim.

So claiming with raw `bd` on another machine is not supported on a `bops` ledger. Claim through `bops`, whose `next` reads the claim refs, and install `bops guard`, which blocks a raw `bd update --claim`.

`bops status` and `bops doctor` say when this machine's ledger has something unpushed or unpulled:

| Warning | Means | Cleared by |
|---|---|---|
| `ledger unpublished` | It has commits the remote lacks | `bops sync`, when the remote answers |
| `ledger diverged` | It has commits the remote lacks, and the remote has commits it lacks | `bops sync`, when the remote answers |
| `ledger not pulled` | A claim's pull failed | `bops sync`, once a pull succeeds and the bead shows no other run's claim and is not closed; or releasing the claim |

## The claim lock

The lock is one git ref per bead, `refs/bops/claims/<id>`, on the lock remote (`lock.remote`, default `origin`). That must be the same repository as `refs/dolt/data`. `bops claim` refuses if the remote is missing or is not the Dolt remote, and `bops doctor` checks it.

Claim, release, land and sweep need the network. `note` works offline and refreshes the lock when it can.

`bops sync`:

- fetches every claim ref;
- finishes the deletes and ref writes that failed in any worktree of the clone;
- repairs the assignee display of this worktree's claims from them, never changing a `blocked` or `deferred` status a person set;
- reports `lost_claims` (someone took a bead from you) and `stranded_holds` (a worktree that no longer exists).

## Renewing claims from an orchestrator

`bops renew <id> [<id>...]` refreshes the claim ref of each bead this run holds: its `at`, the age `stale`, `reap` and `claim --force` read. It writes nothing to the ledger, neither a comment nor a `bd heartbeat`.

- **Run it as the run that claimed:** from the checkout that claimed, with the same `BOPS_RUN`. An orchestrator that claims for its agents, such as `/bead-loop`, renews from the main checkout. An agent that claimed in its worktree renews there.
- **Call it on a fixed cadence** well inside `stale_minutes`: every few minutes, not every second, since each renew pushes a new commit.
- **Only while the agent working the bead is alive.** A renewed claim never goes stale for `reap` to find.

Each bead gets its own outcome:

| Outcome | Exit | Means |
|---|---|---|
| `renewed` | 0 | The ref was refreshed |
| `refused` | 3 | Not held by this run; an invalid id; `legacy_hold`, a hold from before the lock with no ref; or a bead the ledger shows closed, whose `next` says to stop work and release it |
| `lost` | 3 | Another run's ref now. The hold is dropped |
| `unreachable`, `error` | 1 | The ref was not refreshed and the hold is kept. Retry |
| `error` with code `forge_refused` | 1 | A disabled or archived repository, or an IP allow list. No retry clears it: stop and report it |

- `note` refuses a closed bead too, so no claim ref is refreshed past a `bd close`.
- Once the remote is unreachable, refuses the credentials or is `forge_refused`, the beads after it are not tried.
- A run with both kinds of failure exits 1, so on any non-zero exit read `beads[].outcome`.
- `renew` needs the claim lock. It refuses under `lock.mode none`, where a claim ages from the ledger and `note` refreshes it.

## One machine, no lock

A ledger only ever used on one machine, with or without a remote, may set `{"lock": {"mode": "none"}}` in the committed `.bops.json`. Ownership is then the ledger alone, which separates the worktrees of that machine and nothing more. `claim --resume` is refused, `bops doctor` skips its checks, and the lock remote is not used ([SPEC §3.0](../../SPEC.md#30-the-claim-lock-ownership)).

Never set it anywhere else. A per-user file or `BOPS_LOCK_MODE` that turns the lock off is refused, because one machine of a shared ledger without the lock silently takes beads others hold.

### Switching modes

Release everything before switching. A `release --reason done` whose ledger display was still owed is finished under `none` by whichever comes first:

- the first `bops sync` whose pull succeeds. One whose pull fails warns for each such bead whose display this machine's ledger shows owed. The warning names the `bops release <id> --reason done` that finishes it locally now, as that earlier release;
- a `claim` (`--force` and `--resume` too), `note` or `land` of that bead. It warns `finished the release ...`. A plain or `--force` claim then claims afresh. `--resume` is then refused, as it always is under `none`. `note` and `land` find the bead not held.

A claim the ledger still shows is marked done only when its newest `bops:claimed` comment carries the hold's claim id. Otherwise nothing is written, the hold is dropped with a warning, and the claim stays until its holder releases it or it goes stale. That happens for another clone's claim under the same run, or a hold or claim from a bops before claim ids.

## Dolt auto-commit

`bops` requires bd's `dolt.auto-commit` policy to be `on`, bd's default, on every clone of a `bops` ledger.

**Why.** Every ledger push `bops` makes runs `bd dolt commit` first, which commits the store's whole working set. That covers `land`, `release`, `sync`, `sweep`, `reap`, a claim under `lock.mode none`, and a pending release another command finishes. Under `batch` or `off`, it would commit bd writes nobody has committed yet, under an auto-generated message, and publish them: a person's or another process's on other beads, or a step of another `bops` command on the store.

**Fix it** with `bd config set dolt.auto-commit on` and by unsetting `BD_DOLT_AUTO_COMMIT`.

**Who warns:**

- `bops doctor`, when the policy is not `on`. It reads `bd config get dolt.auto-commit`, so `config.yaml` and `BD_DOLT_AUTO_COMMIT` in its environment.
- Each pushing command above, in its own `warnings`, when the policy its `bd` calls run under is `batch` or `off`. It reads that once per command from its own environment, so an agent that sets `BD_DOLT_AUTO_COMMIT` only for its own calls sees it on every write. The push still goes ahead.

**What doctor cannot see:** any environment but its own. That is a single `bd --dolt-auto-commit batch` call, a `bd serve` on the store, or another process that sets `BD_DOLT_AUTO_COMMIT` only for itself. Commit such work with `bd dolt commit` before the next `bops` write.

## Runs, worktrees and actors

**Runs.** Each worktree is its own `bops` run, so two agents on one clone cannot both hold a bead. Sessions in one worktree share its run unless they set `BOPS_RUN=<name>`, which gives them a named run of their own there. An orchestrator that claims from the main checkout, such as `/bead-loop`, sets it on every `bops` call. A session a person starts in that checkout then neither heartbeats nor repairs the orchestrator's claims, and cannot release them.

**Actors that start with `-`.** A handle may not start with `-`, because a pasted one reads as an option.

- `claim` in every form, and a real `reap`, refuse with `bad_config` while the actor (`BEADS_ACTOR`, else git `user.name`) or the run's id starts with one, after any leading whitespace. They refuse before writing anything.
- A hold already taken is still released, landed, renewed, synced and reaped as any other, and stays pinnable as `<id>@<run>`. Those commands write the actor set now, whatever it is.
- A rerun of `claim` on such a hold under such an actor answers `bad_config`, not `held`.

## Avoiding file conflicts with `touches:`

A bead may declare the repo-relative paths it expects to change, one label each:

```bash
bd label add <id> touches:bops/internal/intent/
```

It is advisory only. Nothing stops a claim or an edit, and a bead that declares nothing never conflicts. Use it when parallel agents keep colliding on the same files; skip it otherwise.

### Writing a path

- Paths are case-sensitive, as in git, even on a file system that ignores case. Write them as `git ls-files` prints them.
- A directory covers everything under it.
- A glob covers the directory above its first wildcard: `bops/*.go` covers `bops/`, and `*` the whole repo.
- Paths are taken as written. `touches:/abs/path` (read as `abs/path`) and `touches:~/x` never overlap as you meant. A near-miss prefix such as `Touches:` or `touch:` declares nothing. `bops lint` warns on these (W16), and `next --avoid-conflicts` warns when a claimed or pending bead carries one.

### What `--avoid-conflicts` screens

| Command | Does |
|---|---|
| `bops next --avoid-conflicts` | Leaves out a candidate whose paths overlap those of a claimed bead, yours included, naming the overlap in `why_not`. Also leaves out a later candidate that overlaps an earlier one in the same answer, so slots filled from one answer do not collide |
| `bops claim --next --avoid-conflicts` | Skips candidates that overlap a claimed bead |
| `--avoid-conflicts` on any claim | Screens its `next_candidate` hint the same way |

`next` and `bops status` show each bead's `touches`.

**Dispatching by id.** An orchestrator that dispatches from an earlier answer passes those beads to the next `next` as `--pending <id>,<id>` until they are claimed. Their paths then screen candidates as a claim's do, and they are not offered again.

**After a claim.** When any claim with `--avoid-conflicts` succeeds (`claim <id>` or `claim --next`), bops re-reads the claim refs and adds a warning for each other live claim the bead overlaps. So a claim by id gets screened, and a run that raced another to overlapping beads hears of it. It warns, never refuses: decide whether to coordinate, narrow the work, or release.

### When the claims cannot be read

The screen before a claim fails closed. It cannot run when `bd list --status in_progress` fails, the claim refs cannot be fetched or read, or `bd show` fails on a `--pending` bead. Then:

- `next --avoid-conflicts` marks every candidate unworkable and warns;
- `claim --next` takes nothing;
- a `next_candidate` hint names none.

Each of these answers `screen_down: true`, so an orchestrator retries rather than reading an empty answer as a drained queue. Fix the read and run it again.

The check after a claim only warns. When it cannot read the claims it says it did not run, and the claim stands.

### Limits

- **Each screen reads a snapshot.** Of two runs claiming overlapping beads at the same moment, only the later check may warn. A dispatched bead you leave out of `--pending` is not seen until it is claimed.
- **A claim that covers the whole repo** leaves out every candidate that declares a path, so `next` warns when one is live. That is `*`, `/`, `.`, a `..` escape, a wildcard in the first segment, or any path that resolves to the repo root. Narrow the label if that was not meant.
- **A stale claim still screens,** since its holder may have work nobody has landed. Its `why_not` ends `(stale, still counted; see bops stale)`. `bops stale` and `bops reap` judge it as they judge any claim, which can differ at the edges, since they also count its notes.
