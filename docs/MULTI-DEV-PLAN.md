# Beads for Multiple Developers × Multiple Machines — Rollout Plan

**Status:** v0.2 (2026-11-20: on a `bops` ledger, claims, notes, closing, pools and session start go through `bops`; raw `bd` paths are marked "without `bops`") — v0.1 grounded in upstream docs at gastownhall/beads commit `cbfdafc` (2026-11-01): `sync-concepts.md`, `sync-setup.md`, `architecture/dolt.md`, `protected-branches.md`, `git-integration.md`, `configuration.md`, CLI reference for `bd sync` / `bd reclaim` / `bd heartbeat`.
**Companion:** `PROCESS.md` (operating process). This document covers topology, rollout, and operations; `PROCESS.md` covers how people and agents use the graph day to day.
**Scope:** N developers (humans + their agents), each on 2–4 machines, one project, one shared issue graph. Machines are sometimes offline. Everyone already shares a git remote.

---

## 1. The decision

**Recommendation: hub-and-spoke on the existing git remote. Embedded Dolt on every clone. `bd sync` at session boundaries. No new infrastructure.**

Why this beats the alternatives:

- Dolt stores issue history under `refs/dolt/data` on the same git remote the code uses. There is nothing new to host, secure, back up, or keep awake. Offline work is native: every clone is a full replica.
- Hash IDs (`bd-a1b2`) mean concurrent creates on different machines never collide. Dolt merges at the cell level, so two people only conflict when they edit the *same field of the same issue* — which the claim discipline in `PROCESS.md` makes rare.
- `bd sync` (new in the 0.60 line) is the whole multi-machine loop in one command with machine-readable exit codes: pull → positive conflict detection → recompute `is_blocked` → push with bounded retries. It never auto-resolves anything it can't settle convergently; it exits 2 and waits for a human. That is exactly the safety property you want when agents are the ones running it.
- Embedded mode needs no `dolt` binary on the machine and has zero ops surface. `/bead-loop` does put up to 4 concurrent writers on one machine's store; on bd 1.3.4 they mostly queue for it rather than fail (see the limits below), so that alone does not call for server mode.

### Measured limits

From [research/2026-11-ledger-contention.md](research/2026-11-ledger-contention.md#re-measured-with-claims-that-do-not-push-2026-11-27), re-measured 2026-11-27 on bops `391afd1`, where a claim writes its display locally and does not push it (`lock.mode ref`): agents looping claim, note, land and release on one Mac, each "machine" a separate clone with its own embedded store, against a local remote, some runs with 400 ms added to every git network call.

- **Agents per machine: at most 4** (more were not measured). At 1 machine x 4 agents on a fast remote nothing failed and no push was rejected; every bd call still queues on the one store, so claim p50 is 5 s and p95 29 s (one agent alone: 2 s). With 400 ms of latency the same 4 agents had 1 `database is locked by another dolt process` error in 453 bd calls, and 2 lands of 20 failed while waiting for the store: one's push hit the 60 s budget (a later push carried the record), and one wrote its record but lost its `bops:landed` comment to a lock error.
- **Total concurrent writers: at most 8** (2 machines x 4 agents), **on a fast remote**. There claim p50 is 5 s and p95 25 s, no claim came back `ledger_pending`, and 2 of 128 land and release pushes failed after their tries, although 47% of push attempts are still rejected non-fast-forward and retried. At 12 writers 12% and at 16 writers 18% of land and release pushes failed after their tries, past the switch condition; claims stayed fast there (p50 7 and 8 s).
- **On a hosted remote: at most two machines of 4 agents each.** Measured 2027-01-02 on a Mac and a Linux host (WSL 2) over GitHub, with bd 1.5.0 and bops v0.7.4 ([results](research/2026-11-ledger-contention.md#two-real-machines-over-github-2027-01-02)): 2 of 80 land and release pushes failed after their tries (2.5%), nothing was lost, and claim p50 was 10 s and p95 30 s. Lands are slow at full load: p50 39 s, and 14 of 40 took a minute or more. It is one run on one network, so count your own failed pushes (below). An earlier emulation, 400 ms added to every git call on one Mac, had 13% fail.
- A claim's display reaches the remote with the next ledger push from any agent on its machine; in the measured loop, where every agent lands seconds after it claims, that was p95 21 s and max 25 s at 2 x 4, and each machine's final `bops status` showed nothing left unpublished. A real agent's display waits until that machine next lands, releases or runs `bops sync`.
- 3 developers x 3 machines x 4 agents (~36 writers) is far past what works on option 1.

**Switch condition.** Move off option 1 (to option 3) when any of these holds: more than 8 writers will run at once, or more than two `/bead-loop` machines on a hosted remote (more were not measured there; single sessions elsewhere do not count); more than 1 ledger push in 10 that carries a write fails after its tries; or the median claim takes more than 30 s. Under `lock.mode ref` a claim does not push the ledger (its display rides on the machine's next push), so the claim's `pending` count measures only local write failures, and push contention shows in the pushes that remain: in the re-measurement it is those, not claims, that cross the line first. Each machine's `$XDG_STATE_HOME/bops/<hash>/events.jsonl` logs one `ledger_push` line per push, with its command, outcome and `tries`: `cat events.jsonl.1 events.jsonl 2>/dev/null | jq -r 'select(.step=="ledger_push" and .command!="sync" and .tries>0) | .outcome' | sort | uniq -c` counts `pushed` against `failed` for `land`, `release`, `sweep` and `reap` (`sync`'s pushes often carry nothing, and `tries` 0 is a push a ledger stuck on a conflict stopped before it tried), and `jq -r 'select(.step=="ledger_push") | "\(.command) \(.outcome) \(.tries) \(.detail // "")"'` shows each push; a failed line's `detail` tells a rejected push or the command budget from an unreachable remote. A land or release that fails on the local store before it pushes (a `database is locked` error) logs no `ledger_push` line, so also count the `land` exits of 1 and the `release` answers of `error` or `ledger_pending` that have no failed `ledger_push` line of their own; in the re-measurement those were 0 to 2 per run.

### Ranked alternatives and when to switch

| # | Option | Pick it instead when |
|---|---|---|
| 2 | **Shared Dolt server per developer machine** (`bd init --server` or `dolt.shared-server: true`), still syncing to git origin | A developer runs Hermes + Kestrel + Claude Code *simultaneously* on one box and hits `database is locked`. Switch that machine only; the remote model is unchanged. bd 1.3.4 mostly queues 4 `/bead-loop` agents rather than failing them (a few `database is locked` errors under latency), so this buys local latency, not cross-machine headroom; it was not measured. |
| 3 | **Central team Dolt server** (`dolt sql-server` on a VPS/LAN host, every clone in server mode pointing at it; or the experimental `beads-team-server`) | You need sub-second visibility of each other's claims (true real-time dispatch across people), or the switch condition under [Measured limits](#measured-limits) holds: more than 8 concurrent writers (more than one `/bead-loop` machine on a hosted remote), or more than 1 ledger push in 10 that carries a write failed after its tries. Cost: a service to run, TLS, credentials file, no offline writes. |
| 4 | **DoltHub / S3 remote** instead of git origin | The git host blocks custom refs or you want issue history separate from code access control (e.g., contractors see issues but not source). |
| 5 | **Federation** (`bd federation add-peer`, peer-to-peer towns) | Two *independent* projects with their own graphs need to exchange issues. Not for one project. Criss-cross merges can conflict under Dolt 2.6; avoid unless the organizational boundary is real. |

Don't pick 3 pre-emptively "for scale." Option 1 degrades gracefully: under bops, ownership stayed correct at 16 writers and only the ledger lagged: land and release pushes that fail after their tries, carried by a later push or `bops sync`. That lag, not a broken claim, is the signal to move.

---

## 2. Architecture

```
                       git remote (GitHub/GitLab)
                 ┌──────────────────────────────────────┐
                 │  refs/heads/*      ← code, PRs        │
                 │  refs/dolt/data    ← issue graph      │
                 └───────▲──────────────────▲────────────┘
                         │ bd sync          │ bd sync
          ┌──────────────┴──────┐    ┌──────┴───────────────┐
          │ Dev A                │    │ Dev B                │
          │  laptop   .beads/    │    │  desktop  .beads/    │
          │  desktop  .beads/    │    │  server   .beads/    │
          │  (each: embedded     │    │  (each: embedded     │
          │   Dolt, full replica)│    │   Dolt, full replica)│
          └──────────────────────┘    └──────────────────────┘
```

Properties:

- **Source of truth** is the Dolt history at `refs/dolt/data`. `.beads/issues.jsonl` is an export for viewers only; never `bd import` it as sync.
- **Committed to git:** `.beads/.gitignore`, `.beads/metadata.json`, `.beads/config.yaml` (carries `sync.remote`), `.beads/formulas/*.toml`, `AGENTS.md`, `.claude/settings.json`, `docs/PROCESS.md`.
- **Never committed:** `.beads/embeddeddolt/` (or `.beads/dolt/`), `.beads/push-state.json` (per-machine), `.beads-wisp/`.
- **Locks:** on a `bops` ledger the cross-developer lock is `bops claim`: one git ref per bead, `refs/bops/claims/<id>`, beside `refs/dolt/data` on the same remote, written with a create-only or leased push so exactly one machine wins ([SPEC §3.0](../SPEC.md#30-the-claim-lock-ownership)). `bd update <id> --claim` compares and sets on one replica only: two machines can both claim, and at the next sync last-write-wins settles it with the loser not told, or a same-second tie stops the pull (§6). Without `bops`, that claim and its lease (`bd heartbeat`, `bd reclaim`) are the lock, with that limit.
- **Identity:** `BEADS_ACTOR` resolves per machine from `git config user.name` by default. Pin it explicitly (§4.2) so the audit trail reads the same from every machine a person owns.

---

## 3. Prerequisites and pins

| Item | Requirement | Why |
|---|---|---|
| `bd` | ≥ 1.3 (CI tests 1.3.4 and 1.5.1), one version per shared ledger | What `bops` is verified against (README); `bd sync` exists; schema compatibility |
| `bops` (a `bops` ledger) | The same release on every machine, installed before anyone claims | An older `bops` ignores the claim lock or refuses newer state files (PROCESS §8 Upgrades) |
| `dolt` CLI | **Not required** for embedded mode. If anyone goes to option 2/3: pin **2.6.0** exactly, never `releases/latest` | 2.3.x has a `DOLT_RESET('--hard')` regression that breaks `bd dolt pull`'s rollback; `latest` can resolve backwards |
| git remote | SSH preferred: `git+ssh://git@host/org/repo.git` | HTTPS works but credential handling via `DOLT_REMOTE_*` is clumsier |
| Cloud-synced filesystems | `.beads/` must **not** live in Dropbox/OneDrive/iCloud-synced paths | Dolt file locks + sync clients = `disk I/O error (522)` |
| Version policy | One person owns the `bd` version bump; everyone upgrades within a week | Schema-ahead databases refuse older binaries (§7) |

---

## 4. Rollout phases

### Phase 0 — Decide and document (1 hour, one person)

1. Confirm the git host preserves custom refs: `git ls-remote origin | grep -c dolt` after the first push should return 1. GitHub and GitLab do; some mirrors and read-only proxies don't.
2. Agree the team `bd` version. Record it in `AGENTS.md`.
3. Agree actor handles (`BEADS_ACTOR` = GitHub handle is the obvious choice), one per person and the same on every machine they use, and name the leads on a `Leads:` line in `AGENTS.md` ([PROCESS §1](PROCESS.md#1-roles)).
4. Agree on the `.gitignore`/commit policy in §2.
5. On a `bops` ledger: agree the team `bops` release, and commit `.bops.json` with any shared settings (`stale_minutes`, `blocking_labels`) so every machine measures the same ([configuration](reference/configuration.md)).

6. Copy `PROCESS.md` into the repo's `docs/`, from a clone of beads-ops beside it: `git clone https://github.com/extremenelson/beads-ops ../beads-ops`. Phase 1 uses that clone too.

Exit: `PROCESS.md` committed under `docs/`, and these decisions in `AGENTS.md`.

### Phase 1 — Seed the hub (30 minutes, repo owner, from the machine with the authoritative graph)

```bash
cd repo
bd version                                  # ≥ 1.3
bd init                                     # or verify existing: bd dolt remote list
bd dolt remote list                         # expect: origin <git url>
# if missing (project initialized by an older bd):
bd export -o .beads/issues.pre-remote.jsonl # audit snapshot
bd dolt remote add origin git+ssh://git@github.com/org/repo.git
bd dolt push
git ls-remote origin | grep dolt            # <hash> refs/dolt/data

bd hooks install --beads                    # thin shims; safe with lefthook/husky via --chain
bd setup claude                             # project .claude/settings.json + CLAUDE.md section
# bops ledger: install the team's bops release (bops/README.md#install), check that the claim lock
# can work against origin, then install the skill, the policy text and the session-start hook
# (bindings/claude-code/README.md#using-bops):
bops doctor                                 # exit 0 = yes
cat ../beads-ops/bindings/claude-code/CLAUDE.md.snippet >> CLAUDE.md
bops gen cc --out .claude                   # then merge .claude/hooks.json into .claude/settings.json and delete it
git add .beads/.gitignore .beads/metadata.json .beads/config.yaml .gitignore AGENTS.md CLAUDE.md .claude docs/PROCESS.md
git add .bops.json                          # bops ledger, if Phase 0 created one
git commit -m "beads: enable Dolt sync via refs/dolt/data"
git push
```

If the project previously used the removed `sync.branch` / `beads-sync` workflow: `bd config set sync.branch ""`, remove `.git/beads-worktrees`, `git worktree prune`, archive the old branch.

Exit: `refs/dolt/data` exists on origin; `config.yaml` with `sync.remote` is committed.

### Phase 2 — Onboard every developer and every machine (15 minutes per machine)

Per machine runbook (make this a formula later — `mol-onboard-machine`):

```bash
# 1. identity (shell profile)
export BEADS_ACTOR="<github-handle>"

# 2. clone and bootstrap
git clone git@github.com:org/repo.git && cd repo
bd version                                  # matches team pin
bd bootstrap                                # clones refs/dolt/data, wires origin as Dolt remote
bd list | head                              # issues visible
bd vc status                                # clean working set

# 3. agent harness
bd setup claude                             # idempotent; adds hooks for this clone
#    (Hermes / Kestrel: AGENTS.md already carries the section; see PROCESS.md §9)
#    bops ledger: install the team's bops (bops/README.md#install), then
bops version                                # the team's release, contract 1
bops doctor                                 # exit 0: the claim lock works from this machine
#    bd setup can re-add its own SessionStart bd prime hook; bops session-start replaces it (Phase 3a)

# 4. prove the loop
bd sync; echo "exit=$?"                     # expect 0 (bops ledger: bops sync, expect ok:true)
```

If `bd bootstrap` fails, the manual path is in upstream `sync-setup.md` (init → `bd dolt stop` → remove empty db → `dolt clone` → `bd dolt start` → `bd migrate --yes`). It requires the `dolt` CLI; prefer fixing bootstrap. If it answers `No active beads workspace found` in a fresh clone of a repo that has a ledger, its lookup of the remote may have failed or passed its 10 s limit, which it does not say. Run `git ls-remote origin refs/dolt/data`: a line of output means the ledger is there, so run `bd bootstrap` again. If that command hangs, try [GitHub's SSH on port 443](https://docs.github.com/en/authentication/troubleshooting-ssh/using-ssh-over-the-https-port).

Exit per machine: `bd sync` returns 0 and `bd list` matches another machine.

### Phase 3 — Make sync automatic (1 hour, one person; then it's config)

`bd sync` is idempotent and safe to run often. Three triggers:

**(a) Agent session boundaries** — in `.claude/settings.json` (and the equivalent for Hermes/Kestrel per `PROCESS.md` §9).

On a `bops` ledger, use the generated [`bindings/claude-code/hooks.json`](../bindings/claude-code/hooks.json): one SessionStart hook, `bops session-start --hook-json || true`, which pulls, reports what this worktree holds, lost and stranded claims and the workable count, and replaces bd's own SessionStart `bd prime` hook (remove that one if `bd setup claude` installed it). There is deliberately no Stop hook: Stop fires after every reply and a full sync takes about 3 s, so the skill has the agent run `bops sync` before it stops. There is no PreCompact hook either; SessionStart runs again after compaction ([bindings/claude-code/README.md](../bindings/claude-code/README.md)). `bops session-start` does not run `bd gate check`; run it by hand or in the harness when gates are in use.

On a ledger without `bops`:

```json
{
  "hooks": {
    "SessionStart": [{ "matcher": "", "hooks": [
      { "type": "command", "command": "bd sync --json >/dev/null 2>&1; bd prime" },
      { "type": "command", "command": "bd gate check 2>/dev/null || true" },
      { "type": "command", "command": "bd list --status in_progress --json 2>/dev/null || true" }
    ]}],
    "Stop": [{ "matcher": "", "hooks": [
      { "type": "command", "command": "bd sync --json >/dev/null 2>&1 || true" }
    ]}],
    "PreCompact": [{ "matcher": "", "hooks": [
      { "type": "command", "command": "bd prime" }
    ]}]
  }
}
```

`Stop` fires after every reply, not once per session, so this costs one `bd sync` per turn; use `SessionEnd` instead if you only want it at exit ([bindings/claude-code/README.md](../bindings/claude-code/README.md)).

**(b) Git edges** — `bd hooks install --beads` already wires `pre-commit` (JSONL export when `export.auto`), `post-merge`, `post-checkout`, `pre-push`. Add a chained `pre-push` that runs `bd sync`, so a code push publishes issue state too:

```bash
# .beads/hooks/pre-push (bd hooks run pre-push is already there; chain this)
bd sync --json >/dev/null || echo "warning: bd sync failed (exit $?); this push goes ahead, but issue state is not published" >&2
```

This warns and lets the push through. To stop the push instead, add `exit 1` after the message.

**(c) Timer on always-on machines** (a home server, any dev box that stays up) — a user-level systemd timer every 15 minutes:

```ini
# ~/.config/systemd/user/beads-sync@.service
[Unit]
Description=bd sync for %I
[Service]
Type=oneshot
WorkingDirectory=%h/src/%i
ExecStart=/usr/local/bin/bd sync --json
SuccessExitStatus=0 3
# exit 2 (conflict) and 4 (stuck working set) stay failures → visible in `systemctl --user --failed`

# ~/.config/systemd/user/beads-sync@.timer
[Unit]
Description=bd sync timer for %I
[Timer]
OnBootSec=2m
OnUnitActiveSec=15m
RandomizedDelaySec=2m
[Install]
WantedBy=timers.target
```

```bash
systemctl --user enable --now beads-sync@repo.timer
```

Exit 3 (push race / another writer busy) is treated as success here because the next tick retries. Exit 2 and 4 need a human (§6).

The timer runs `bd sync` on a `bops` ledger too: it moves the ledger, and the claim refs live on the remote, so nothing about ownership depends on it. Never add `bd reclaim` to it on a `bops` ledger ([scripts/systemd/README.md](../scripts/systemd/README.md)).

Exit criterion: a change made on machine A appears on machine B within one timer tick without anyone typing `bd`.

### Phase 4 — Team conventions (committed to `AGENTS.md`, enforced by habit)

- **Claim before edit, one claim per actor per session.** The claim is the lock: `bops claim <id>`, which needs the network. A claim exits 3 when someone else has it; pick another bead. `bops claim --force` takes over a claim idle for 120 minutes, and the rest of recovery is [PROCESS §12](PROCESS.md#12-recovery-runbook-bops-ledgers). Without `bops`: `bd ready --claim` only takes unassigned issues, `--claim` on someone else's in_progress refuses (anti-steal), and `--force` is for abandoned claims only.
- **Pools for dispatch.** On a `bops` ledger, a lead labels the work `pool:<name>` (`bd label add <id> pool:night-crew`), and each run that serves the pool sets `pool` (`BOPS_POOL=night-crew`, or `pool` in the user file); `bops next` then offers only that pool's beads, a run with no pool serves only unlabelled beads, and the claim still goes through `bops claim` ([configuration](reference/configuration.md#pool-and-caps)). Without `bops`: a lead pre-assigns issues to a pool alias and lists it, `bd config set claim.pools "core-crew,night-crew"`, and anyone can `bd update <id> --claim` a pool-assigned issue; nobody can steal a person's. Never use `bd update --claim` on a `bops` ledger: it bypasses the lock (PROCESS §12).
- **Keep long work visibly alive.** On a `bops` ledger, `bops note` at each milestone refreshes the claim ref, which is what `--force` measures; do not run `bd reclaim` at all, because it ignores the lock and would hand out beads someone still holds. Without `bops`, loops call `bd heartbeat <id>` faster than the lease TTL, and one always-on machine runs `bd reclaim --older-than 2h` on the sync timer.
- **Upgrade together.** Every machine runs a `bops` that knows the lock before anyone claims with it; an older binary ignores the lock.
- **Per-machine work gets a label.** On a `bops` ledger it is `needs:<cap>` (`needs:gpu`, `needs:macos`), matched against each machine's `caps` (`BOPS_CAPS`, or the user file), and `bops next` filters on it. Without `bops`, a machine label (`gpu-3090`, `mac-arm`, `debian-box`), and machine-bound agents filter `bd ready` by their label plus unlabeled.
- **Priority and epic ownership** per `PROCESS.md` §1: only leads set P0/P1 and close epics. Who may take over another person's claim or landing is PROCESS §12.
- **Notes are the handoff**, including handoff to *another person's* machine. The [PROCESS §4](PROCESS.md#4-handoff-notes) format is the contract. On a `bops` ledger write them with `bops note`, which stores a comment (comments from two replicas both survive a merge; the `notes` field conflicts, §6) and refreshes the claim.
- **Closing.** On a `bops` ledger agents never `bd close`: `bops land` records the PR, `bops release --reason done` leaves the bead landing, and `bops sweep --dry-run=false` (a person or a scheduled job) closes it once the PR merges. A bead with no PR is landed with `bops land --forge none` and released the same way, and then a lead closes it with `bd close <id> --reason "…"` ([PROCESS §2.5](PROCESS.md#25-close)). A lead closes epics too. Without `bops`, agents close tasks with `bd close --reason` per PROCESS §2.5.

### Phase 5 — Pilot, then expand (2 weeks)

Week 1: two developers, all their machines, one epic. Measure: `bd sync` exit-code distribution (from the timer journal), number of manual conflict resolutions, time-to-visibility A→B.
Week 2: whole team.

Go/no-go to expand: zero exit-4s, ≤1 exit-2 per developer-week, no one has typed `bd import`.

---

## 5. Day-to-day protocol (the human version of PROCESS.md §2)

On a `bops` ledger:

```
start of session   bops session-start (the hook runs it) → bops next → bops claim <id>
during             bops note <id> at each milestone (text on stdin); bd create ... --deps discovered-from:<id>
switching machine  git push; bops note <id> (NEXT: …); bops sync;
                   then on the other machine bops claim --resume <id>                    ← non-negotiable
work landed        git push; open the PR; bops land <id> --ref <pr-url> --sha <sha> --verify;
                   bops release <id> --reason done; bops sync   (sweep closes it after the merge)
end of session     unfinished: bops note <id> (NEXT: …); bops sync
                   giving it back: bops note, then bops release <id> --reason blocked|scope|abandoned|human
offline            work and bops note as normal (note works offline, with a warning);
                   claim, land and release need the network; bops sync when back.
                   The claim goes stale after stale_minutes with no online note.
```

Without `bops`:

```
start of session   bd sync → bd ready → bd update <id> --claim
during             bd update <id> --append-notes "...", bd create ... --deps discovered-from:<id>
switching machine  bd update <id> --append-notes "<handoff>"; bd sync                    ← non-negotiable
end of session     finished: bd close <id> --reason "..."; bd sync
                   unfinished: bd update <id> --append-notes "<handoff>"; bd sync   (it stays in_progress)
offline            work normally; bd sync when back (note "REF: offline, unsynced" in the handoff)
```

The single rule that prevents 90% of multi-machine pain: **sync before you stand up from a machine.** Unpushed Dolt commits and unpushed branches exist only on that disk.

---

## 6. Conflicts and recovery

### What conflicts, what doesn't

| Situation | Result |
|---|---|
| Two people create issues offline | Never conflicts (hash IDs) |
| Two people edit different fields of one issue | Cell-level merge, no conflict |
| Two people claim the same issue with `bd`, on two replicas | Claims made in different seconds: no conflict, last-write-wins settles `assignee` at the next sync, and the losing agent is not told. Claims made in the same second: the second clone's pull stops on a merge conflict (**exit 1** from `bd dolt pull`) and it cannot push until a person resolves it ([measured on bd 1.3.4 and 1.4.2](research/2026-11-ledger-contention.md#two-raw-claims-of-one-bead-2026-12-29)). This is why `bops claim` exists; with it, one claim wins and the other exits 3 |
| Two people append notes to one issue offline | Same cell → **exit 2** (last-write-wins is applied only where the pull can settle convergently; notes on the same issue generally can't). `bops note` writes a comment instead, and comments from two replicas both survive |
| Dependency edges added on two replicas | Merged; `bd sync` recomputes `is_blocked` so `bd ready` isn't stale |
| Machine-local metadata (`push-state.json`) | Never in the database; never conflicts |

The claim discipline exists to make the exit-2 row above rare and the silent claim row impossible: if you hold the claim, nobody else should be writing to that bead.

### Exit-2 runbook (merge conflict)

```bash
bd sync --json                     # confirms exit 2, says whether merge is aborted or live
bd show <id> --json > keep.json    # save the side you are about to drop (see below)
bd dolt pull --strategy ours       # keep this clone's values where both changed; or: theirs
bd dolt commit                     # "Nothing to commit." is fine
bd sync                            # re-run; expect 0 (bops ledger: bops sync)
```

`--strategy` works on the embedded database this plan uses. In server mode, use `bd conflicts list`, then `bd conflicts resolve`. Tried on 2026-12-31 with `bd` 1.5.0, on two clones that had each edited one bead's notes: `ours` kept this clone's text and dropped the other clone's.

Policy: whoever owns the *claim* on the conflicting bead resolves it; their copy of notes wins (`ours` from their machine). Record the resolution in the bead's notes.

A bead deleted on one machine while another holds it and has changed its row, or a bead whose row both changed (two clones editing its title or notes), stops the holder's `bd dolt pull` with `merge conflicts in issues require operator resolution; merge aborted and working set restored` (measured on bd 1.3.4: [same-row pulls](research/2026-11-ledger-contention.md#same-row-pulls-on-an-unpushed-claim-display-2026-11-27)). The merge is aborted, so there is no conflict table to inspect, and every later pull and push from that clone fails the same way. `bops` reports it as `code: ledger_conflict`, stops retrying, and `bops status` and `bops doctor` show it until a pull succeeds, with the beads that differ from the remote: those only one side has (the clone, or the remote) and those both have with different rows. bd names none of them as the conflict, so they are candidates; a bead changed on one side only merges cleanly. Ask whoever deleted or changed the bead on the other side which change stands. `bd dolt pull --strategy theirs` keeps the remote's side (a delete made there stays), but on bd 1.3.4 it can instead fail with a foreign key error; `bd dolt pull --strategy ours` keeps this clone's and brings a bead deleted there back without its labels and comments, after which `bd delete <id> --force` deletes it again if the delete stands. For a bead changed on both sides, `theirs` keeps the remote's values where both changed it and `ours` this clone's (checked on bd 1.3.4), so save the side you drop first (`bd show <id> --json` here before `theirs`, or on the clone that made the remote's change before `ours`). Either strategy leaves tables uncommitted: run `bd dolt commit`, then `bops sync`.

### Exit-4 runbook (stuck dirty working set)

Something left uncommitted edits in the local Dolt working set and they aren't clearing. `bd vc status` shows them. If they're legitimate, run `bd dolt commit`, then `bd sync`. If they're junk, start from a fresh copy as in the next section: `bd` has no command that discards them on an embedded database.

### Machine lost / database corrupt

Stop every `bd` and `bops` process in the clone first, then:

```bash
git ls-remote origin refs/dolt/data              # must print a line: the hub has a copy
mv .beads/embeddeddolt ../embeddeddolt.broken    # local replica only; keep it until the new one checks out
bd bootstrap                                     # re-clone from refs/dolt/data
bd list | head
```

Anything unsynced on that machine is gone. This is why §5's rule exists.

### Hub lost (git remote rewritten, `refs/dolt/data` deleted)

Any clone that synced recently is a full replica: `git update-ref -d refs/dolt/data` on the remote side is irrelevant to it. From the most recent clone: `bd dolt push`. If the push says "no common ancestor", clear the stale ref first (`git update-ref -d refs/dolt/data` locally) and push again.

### Hard rules

- Never run raw `dolt` commands while `bd` has the database open.
- Never delete files inside `.dolt/`/`embeddeddolt/` (including `noms/LOCK`) by hand. A lock is released when the `bd` process holding it exits, so find and stop that process.
- Never `bd import issues.jsonl` as a sync shortcut — upsert-only, resurrects deleted/pruned beads.
- Never `export BEADS_DIR` globally.

---

## 7. Upgrades and schema migrations

Upgrading `bd` is the one operation that is genuinely multi-machine-sensitive. A database migrated by a newer binary refuses older binaries (`schema version mismatch`). Procedure, from upstream's upgrade guide:

1. **Everyone syncs, and pushes** (`bd sync` → 0 on every machine; `bops sync` on a ledger `bops` claims on). Announce a freeze window.
2. **One designated clone** (the upgrade owner): `bd export --all -o backup.jsonl`, install the new `bd`, `bd info --whats-new`, `bd migrate schema`, `bd hooks install`, `bd dolt push`. The migration is one-way.
3. **Everyone else:** install the new `bd`, then `bd dolt pull`. Do not run `bd migrate schema`: the pull brings the migrated ledger.
4. **A clone with work it had not pushed** pulls with the *old* `bd` first (`bd dolt pull`), then installs the new one. The new `bd` refuses to pull, write or push there ("the remote is already migrated"), and `bd bootstrap` does nothing, since a database exists. If the new one is already installed, run the old release's binary once for that pull.
5. An old `bd` pulls a migrated ledger without a warning and from then on cannot open it, so a machine that syncs on a timer needs the new `bd` soon after step 2. To read meanwhile, use `BD_IGNORE_SCHEMA_SKEW=1`, and do not write.

Tried on 2026-12-30 with `bd` 1.4.2 and 1.5.1 (schema v74 to v75), on copies of this repo's 391-issue ledger with a local remote: the issues exported the same before and after, step 4 kept the unpushed issue, and two clones that each migrated before either pushed still merged. Other versions, a server-mode ledger, and conflicting edits made during an upgrade were not tried.

Put the team pin in `AGENTS.md` and have the SessionStart hook compare `bd version` against it — a one-line shell check that prints a warning is enough.

---

## 8. Operations

| Cadence | Who | What |
|---|---|---|
| Every 15 min (timer, always-on boxes) | automatic | `bd sync`; `bd reclaim --older-than 2h` only on a ledger without `bops` |
| Daily | automatic | `bd backup sync` to a NAS/S3 path registered with `bd backup init` (full Dolt backup, unlike JSONL) |
| Weekly | lead | `bd stats`; review exit-2/4 journal; `bd mol wisp gc --closed --force` |
| Monthly | lead | `bd prune --older-than 90d --dry-run` → `--force`; squash the history if `bops doctor` warns of more than 2,000 commits (or `bd flatten --dry-run` shows it), only by the steps in [PROCESS §8](PROCESS.md#8-multi-machine-and-offline) |
| Per release | upgrade owner | §7 |

Observability: the systemd journal for the timer is the metric source. `journalctl --user -u 'beads-sync@*' | grep -c 'exit=2'` is your conflict rate.

---

## 9. Failure modes this plan is designed around

| Failure | Consequence | Mitigation |
|---|---|---|
| Developer forgets to sync before switching machines | Stale `bd ready`; without `bops`, duplicate claims | Pre-push chain + timer + §5 rule; without `bops`, a Stop hook. On a `bops` ledger the claim ref already prevents a duplicate claim, and `bops claim --resume` moves the bead to the new machine even if the old one is off (its unpushed work stays there) |
| Two agents on one box write concurrently | `database is locked` | Switch that box to shared-server mode (option 2); nothing else changes |
| Schema upgraded on one machine, others lag | Older binaries refuse the db | §7 freeze window; version pin check in SessionStart |
| Someone commits `.beads/embeddeddolt/` | Repo bloat, merge chaos | Add `.beads/embeddeddolt/` to `.gitignore`; `git rm --cached -r .beads/embeddeddolt` |
| Git host drops `refs/dolt/data` | Hub gone | Any recent clone is a full replica; re-push |
| `.beads/` on a cloud-synced folder | I/O 522 errors, corruption | Prerequisite check (§3) |
| Crashed agent holds a claim forever | Work blocked for the team | `bops` ledger: `bops claim --force` after 120 idle minutes (PROCESS §12). Without `bops`: lease + `bd heartbeat` + timer-driven `bd reclaim` |
| Two machines claim one bead | Both agents work it; one loses silently at sync | `bops claim`; raw `bd` claims bypass it, and so does `/bead-loop` unless the protocol file sets `**Claim tool:** bops` |
| Exit-3 storms (push races) | Nothing lost, but sync stalls | Raise `--attempts`; if chronic with many writers, move to option 3 |

---

## 10. Open items

- **Lease TTL default and `bd heartbeat` cadence** — not pinned down in the docs I read; confirm with `bd heartbeat --help` and `bd reclaim --help` on the installed version before setting the timer's `--older-than`. Applies only to ledgers without `bops`; `bops` ledgers do not run `bd reclaim`.
- **`bd init --team` wizard** — exists; I haven't run it and don't know what it configures beyond the defaults. Try it on a scratch repo before recommending it over the explicit Phase 1 steps.
- **Hermes/Kestrel hook surfaces** — same caveat as `PROCESS.md` §11.
- **Whether to turn on `versioned-history.enabled`** — gives `bd versions <id>` snapshots per change; useful for audit with multiple people, costs storage. Decide after the pilot.

---

*Sources: upstream docs/core-concepts/sync-concepts.md, docs/getting-started/sync-setup.md, docs/architecture/dolt.md, docs/reference/{protected-branches,git-integration,configuration,troubleshooting}.md, docs/CLI_REFERENCE.md (`bd sync`, `bd reclaim`, `bd heartbeat`, `bd init`), README upgrade section — gastownhall/beads @ cbfdafc.*
