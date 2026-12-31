# Beads Operating Process

**Status:** v0.4 draft (v0.4: roles for more than one human in §1, takeover policy in §12; v0.2: §3.6 workability table, §3.7 pre-claim lint; v0.3: the `bops` claim lock in §1, §2.2, §3.7, §8, §9.3 and the recovery runbook in §12) — opinionated process layer over the upstream beads skill (gastownhall/beads, plugin v1.3.2 / skill v0.60.0, 2026-11-01).
**Scope:** one or more humans (developers, at least one of them a lead, §1) + their agents (Claude Code, Hermes, Kestrel) sharing one issue graph per repo, each human on several machines that are sometimes offline. A solo repo is the case of one developer who is also the lead.
**Relationship to upstream:** this document does not replace `bd prime` or the skill's `resources/`. It fixes the decisions upstream leaves open. Where upstream and this file disagree on *mechanics*, upstream wins (it tracks the binary). Where they disagree on *policy*, this file wins.

**Which ledger do you have?** Steps differ, and each section says which it means:

- **A `bops` ledger** is claimed through [`bops`](https://github.com/extremenelson/beads-ops/blob/main/README.md#install), so a claim holds across machines. This is the default here. Use `bops claim`, `note`, `release` and `sync`, never raw `bd update --claim`, `bd close` or `bd reclaim`, except where a step tells a lead to.
- **A ledger without `bops`** uses `bd` alone, and a claim holds on one machine only.

**Before you start**, install `bd` 1.3 or later and, for a `bops` ledger, `bops`; the [quickstart](https://github.com/extremenelson/beads-ops/blob/main/README.md#quickstart-one-developer-one-repo) sets up a repo.

**Words used below.** *Landing*: released as `done`, with its pull request not merged yet. *Orphan*: a claim ref whose bead shows no claim on the ledger. *Parked*: a bead someone set to `blocked` or `deferred` while a run still holds its claim. *`/bead-loop`*: the maintainer's Claude Code skill that runs several agents on one ledger; it is not part of this repo and you don't need it. *Protocol file*: the repo's settings for that skill (`docs/agent-protocol.md`). [`SPEC.md`](https://github.com/extremenelson/beads-ops/blob/main/SPEC.md) defines the rest.

---

## 0. The three invariants

Everything else in this document is derived from these.

1. **The graph is the plan.** No markdown TODO lists, no `PLAN.md`, no `MEMORY.md`. If it is work, it is a bead. If it is a durable project fact, it is `bd remember`. If it is neither, it belongs in the conversation and is allowed to die with it.
2. **Notes are written for a reader with zero context.** Every `in_progress` bead carries a note that a fresh agent — or a person after two weeks — can resume from without the conversation. This is the only thing that makes compaction, crashes, and machine-hopping survivable.
3. **`blocks` means *cannot proceed*, nothing softer.** Only `blocks` affects `bd ready`. Everything that is sequencing preference, context, or provenance uses `related`, `parent-child`, or `discovered-from`. An over-constrained graph collapses `bd ready` to one item and kills parallelism — which is the whole point of having more than one agent.

---

## 1. Roles

| Actor | Owns | Never does |
|---|---|---|
| **Lead (human)** | `bd init`, epic-level goals, priority (P0–P1), resolving `human` gates, deciding what gets distilled into a formula, `bd dolt push` policy, the team's `bd` and `bops` versions, taking over another person's landing or deleting an orphan claim ref (§12) | Hand-edit `.beads/`; create P2–P4 tasks that agents could file themselves |
| **Developer (human)** | Their own claims and their agents' work; reviewing and merging PRs; `bops claim --resume` of their own beads; `bops claim --force` of a stale claim after trying to reach its holder (§12) | Hand-edit `.beads/`; set P0/P1 or close an epic unless also a lead; act as another person's actor |
| **Agent (any harness)** | Decomposition below the epic, claiming, notes, discovered-from filing, finishing with evidence (`bops land`, then `bops release --reason done`; without `bops`, `bd close` with a reason), `bd gate check` at session start | `bd init`; change P0/P1 priority; close an epic; resolve a `human` gate; delete beads; run `bd dolt push --force` |
| **Autonomous loop** (task-agent, Kestrel worker) | `bops next` → `bops claim` → execute → `bops land` → `bops release` → repeat (without `bops`: `bd ready --claim` → execute → `bd close`) | Pick up anything with label `needs-human`; create epics; work when `bd blocked` shows a `human` gate on the current epic |

`bd ready --claim` and `bd update --claim` compare and set on one replica only: two machines can both claim one bead, and Dolt's last-write-wins settles it later without telling the loser (or, when both claims were made in the same second, the second machine's pull stops on a merge conflict). `bops claim` closes that gap with a git ref per bead (§2.2). The guarantee covers only claims made through `bops`. The Kestrel binding claims through `bops claim`. `/bead-loop` claims through `bops claim` when the repo's protocol file sets `**Claim tool:** bops`; with no such line it claims through raw `bd` and is outside the guarantee, so set that line on every `bops` ledger.

**Who the leads are** is written in the repo's `AGENTS.md` (a `Leads:` line naming their actor handles), so agents and people read it from the same place. A team has at least one lead; in a solo repo the one developer is the lead.

**Actor handles.** Each person has one `BEADS_ACTOR` handle, the same on every machine they use (the forge handle is the obvious choice), agreed when the ledger is set up ([MULTI-DEV-PLAN Phase 0](https://github.com/extremenelson/beads-ops/blob/main/docs/MULTI-DEV-PLAN.md#phase-0--decide-and-document-1-hour-one-person)). Their agents claim under that handle; the claim ref's `run` and `machine` tell their sessions apart. The handle is what `claim --resume` checks, so a person who uses two spellings on two machines cannot move a bead between them. A harness that runs under its own actor (Kestrel's `kestrel@<host>`, §9.3) is its own owner for these checks. A handle may not start with `-` (a pasted one reads as an option): `claim` in every form and a real `reap` refuse with `bad_config` while the actor (`BEADS_ACTOR`, else git `user.name`) or the run's id does (after any leading whitespace), before writing anything. A hold already taken is still released, landed, renewed, synced and reaped as any other (those write the actor set now, whatever it is), and stays pinnable as `<id>@<run>`; a rerun of `claim` on it under such an actor answers `bad_config`, not `held`.

The split is deliberate: humans set direction and approve, agents do decomposition and bookkeeping. Agents filing their own follow-ups is what makes the system cheaper than a human-maintained tracker; agents re-prioritizing is what makes it drift.

---

## 2. Session protocol (every harness, every session)

### 2.1 Start

```bash
bd prime                              # workflow rules + bd remember facts (hooks do this in Claude Code / Codex)
bd gate check                         # resolve elapsed timers, merged PRs, green CI
bd list --status in_progress --json   # what was I (or another agent) in the middle of?
bd ready --json                       # current ready front
```

On a `bops` ledger, `bops session-start` does the pull and the reports in one call, and is what the Claude Code hook runs as `bops session-start --hook-json`, which wraps the document in the hook envelope Claude Code injects ([`hooks.json`](https://github.com/extremenelson/beads-ops/blob/main/bindings/claude-code/hooks.json)): `mine` (what this worktree holds), `lost_claims`, `stranded_holds`, `pending_releases` (a removed worktree's release whose ledger push or ref delete is unfinished: run `bops sync`), the `stale` count, `ready_count` and bd's minimal prime. It does not run `bd gate check`, so run that yourself when the ledger uses gates (§6). A failed sync still prints the document, with `ok:false`.

Then **report before acting**: "N in progress (ids), M ready. Last note on `<id>`: NEXT = …. Continue with that?" In an unattended run, skip the question, pick the highest-priority `in_progress` item assigned to this actor, else the highest-priority `ready` item, and say which you chose in your first line of output.

Rule: **in_progress beats ready.** Finish or hand off before claiming new work. Two half-done beads are worth less than one closed one.

### 2.2 Claim

```bash
bd show <id> --long                   # read description, design, acceptance, notes, deps
bops claim <id>                       # the lock: one git ref per bead, then assignee + in_progress
bops claim --next                     # or: claim a free bead from next (order rotated per run), moving on if one is lost
```

Never start editing files before the claim lands. In a multi-agent setup the claim *is* the lock, and on a `bops` ledger the lock is the claim ref, not the assignee. Act on the exit code:

| Exit | `outcome` | Do |
|---|---|---|
| 0 | `claimed`, `held` | Work. The claim's display is on this machine's ledger and reaches the remote with its next push (land, release, sync); `ledger_pending: true` means even the local write did not complete, and `bops sync` finishes it |
| 3 | `lost`, `refused` | Do not work. Pick another bead; `holder` or `reason` says why, and `next_candidate` names one to try |
| 1 | `unreachable` and the rest | Stop. Rerun when the remote is reachable; the result's `side_effects` says what may have been written |

Claiming needs the network: the lock lives on the remote. Notes work offline (§8). The exception is a ledger used on one machine with `lock.mode: none` in `.bops.json` (§8): claims then go through `bd update --claim` with no ref and no network, and every result warns `lock.mode is none`. A ledger without `bops` keeps `bd update <id> --claim`, with the one-replica limit above.

### 2.3 Work

- Decompose the acceptance criteria into the harness's ephemeral list (TodoWrite in Claude Code, Hermes's task list, Kestrel's step vector). That list is disposable.
- At each **milestone** (not each keystroke) write a handoff note (§4). Milestone = a test passes, a decision is made, a blocker appears, you are about to stop.
- Discovered work → file it immediately (§5), link `discovered-from`, decide blocker-or-defer, move on. Do not carry discoveries in your head.

### 2.4 Stop (planned or not)

Before the session ends, or any time the context window is getting heavy:

**On a `bops` ledger:**

```bash
bops note <id> <<'EOF'
<handoff note, §4 format>
EOF
bops sync                             # if you are online
```

| You are stopping because | Do |
|---|---|
| The work is complete | §2.5 |
| The work is unfinished and you will be back | The note and sync above. The bead stays yours |
| Something blocks you | `bops note`, then `bops release <id> --reason blocked` |
| A person must decide | `bops note`, then `bops release <id> --reason human` |
| The bead is wrong or too big, or you give up | `bops note`, then `bops release <id> --reason scope` (or `abandoned`) |

Do not set the status with `bd update --status blocked` here: it leaves your claim on the bead, which is then parked until you, or a lead, release it (§12).

**Without `bops`:**

```bash
bd update <id> --append-notes "<handoff note, §4 format>"
bd sync                               # if a remote is configured and you are online
```

Work complete → §2.5. Unfinished → leave `in_progress`, note written. Blocked → `bd update <id> --status blocked --append-notes "BLOCKER: …"`.

### 2.5 Close

Closing is a claim that acceptance criteria are met. Before you finish:

- [ ] every acceptance criterion is verifiably true (tests, output, link)
- [ ] follow-ups are filed and linked (`discovered-from`)
- [ ] RESOLUTION note written if the outcome differed from the design
- [ ] finish, as below, citing what was done and how it was verified
- [ ] `bd ready --json` — report what just became unblocked

**On a `bops` ledger** an agent never runs `bd close`: it leaves the claim ref on the remote (§12). It finishes with `bops`, and the close follows the merge:

```bash
bops land <id> --ref <pr-url> --sha "$(git rev-parse HEAD)" --verify
bops release <id> --reason done --file - <<'EOF'
<what was done, how verified>
EOF
```

`release --reason` takes only `done`, `blocked`, `scope`, `abandoned` or `human`, so the verification goes in the release's `--file` text (on its `bops:released` comment) or a `bops note`, and in the PR. After the PR merges, preview `bops sweep`, then a person (or a scheduled job) runs `bops sweep --dry-run=false --only <would_close_only>`: each entry is `<id>@<landed sha>`, so the real run closes only the landing the preview showed (`--only` also takes a bare id). It closes the bead with the reason `merged via <pr-url> (<sha>)` and deletes its ref.

**No PR** (an operator task, a ledger-only change): land with `--forge none` and a ref that is not a merge request, then release `done` as above:

```bash
bops land <id> --forge none --ref <commit-sha> --verify       # a pushed commit, recorded as its full id; --verify finds it on a lock remote branch
bops land <id> --forge none --ref note:<text> --sha "$(git rev-parse HEAD)"   # nothing to point at; <text> is letters, digits and ._:/#-, no spaces or //
```

`--verify` on a note checks nothing, and says so. `sweep` never closes such a bead: once it is released `done` it lists it under `needs_lead`, not `pending`, with a warning, so a loop that polls `pending` for merges does not wait on it (while it is held, or claimed again since, it stays under `pending` with a warning). A lead reads the verification and closes it with `bd close <id> --reason "<verified by …>"`. `release --reason done` clears the assignee, so this normally works as is. Add `--force` only if bd refuses because the bead still names another assignee (`cannot close: assignee is X, actor is Y`), since `--force` also skips bd's other checks. Once the landing ref is `stale_minutes` old, `bops gc` deletes it (preview, then `--dry-run=false --only <id>`), since `bd close` leaves it on the remote.

**On a ledger without `bops`:** `bd close <id> --reason "<what was done, how verified, PR/commit ref>"`.

On a ledger without `bops`, agents close tasks and features; on a `bops` ledger, `bops sweep` or a lead closes them. **Only a lead closes epics**, after confirming the parent outcome — not merely that all children are closed.

---

## 3. Issue quality

### 3.1 Fields and what goes in them

| Field | Content | Stability |
|---|---|---|
| **Title** | Specific, verb-first, searchable. `Fix: refresh token expires before rotation` not `Auth bug` | Fixed |
| **Description** | Problem, context, *why it matters*. Written for someone who doesn't know the codebase | Fixed |
| `--design` | HOW: approach, architecture, trade-offs, rejected alternatives | May change during work |
| `--acceptance` | WHAT must be true when done. Outcome-focused, each item a yes/no check | Stable across sessions |
| `--notes` / `--append-notes` | Handoff state (§4), implementation guide, RESOLUTION | Evolves |

**The acceptance test:** if the solution were rewritten with a completely different approach, would every acceptance criterion still apply? If not, it's design, not acceptance.

### 3.2 Size

A task should be closeable in **one focused agent session (≤ ~2 hours of agent work, ≤ one context window)**. If you can't see the end from the start, it's an epic or needs a spike first.

- 1 unit of work → `task` / `bug` / `chore`
- 2–4 related units with a shared outcome → `feature` with `parent-child` tasks
- 5+ units or spans sessions by design → `epic`

### 3.3 When an agent asks before filing

Create directly: clear bug, obvious follow-up, scoped tech debt, a dependency you just hit.
Ask first: fuzzy knowledge work, unclear intent, multiple valid approaches, anything that would change priority of existing P0/P1 work.

### 3.4 Priority (fixed meaning)

| P | Meaning | Who sets |
|---|---|---|
| 0 | Production down / data at risk / blocks everything | Lead |
| 1 | Blocks the current epic's ready front | Lead (agent may propose in notes) |
| 2 | Default for planned work | Agent |
| 3 | Nice to have, no deadline | Agent |
| 4 | Backlog / someday | Agent |

Discovered bugs default to P2 unless they block the current work, in which case the agent sets P1 **and says so in the note**.

### 3.5 Labels (small, fixed vocabulary)

`needs-human` · `spike` · `template` (reserved by bd for protos) · `security` · `cost` · `infra` · `needs:<capability>` and `pool:<name>` on a `bops` ledger ([which machine or loop may take a bead](https://github.com/extremenelson/beads-ops/blob/main/docs/reference/configuration.md#pool-and-caps)) · `<machine-name>` without `bops` (work that must run on a specific box, e.g. `gpu-3090`)

`bops` also writes labels of its own, `bops:*` and `run:*`. Leave those alone.

Anything else needs a one-line justification in `bd remember`.

`needs-human` is spelt with a hyphen everywhere. Early `bops` builds wrote `needs:human` on `release --reason human`; `bops` and `scripts/bd-lint-claim.sh` still read that spelling as `needs-human` (SPEC §3.1). To relabel a ledger's old beads, once per ledger:

```bash
bd list --all --label needs:human -n 0 --json | jq -r '.[].id' | while read -r id; do
  bd label add "$id" needs-human && bd label remove "$id" needs:human
done
```

**Optional: `touches:<path>`.** A bead may declare the repo-relative paths it expects to change, one label each (`bd label add <id> touches:bops/internal/intent/`). Paths are case-sensitive, as in git, even on a file system that ignores case: write them as `git ls-files` prints them. They are taken as written, so `touches:/abs/path` (read as `abs/path`), `touches:~/x` and a near-miss prefix such as `Touches:` or `touch:` (which declares nothing) never overlap as you meant: `bops lint` warns on them (W16), and `next --avoid-conflicts` warns when a claimed or pending bead carries one. A directory covers everything under it; a glob covers the directory above its first wildcard (`bops/*.go` covers `bops/`, `*` the whole repo). `bops next --avoid-conflicts` then leaves out a candidate whose paths overlap those of a claimed bead, yours included, naming the overlap in `why_not`; `next` and `bops status` show each bead's `touches`. It also leaves out a later candidate whose paths overlap an earlier one's in the same answer, so slots filled from one answer do not collide. `bops claim --next --avoid-conflicts` skips candidates that overlap a claimed bead, and `--avoid-conflicts` on any claim screens its `next_candidate` hint the same way. An orchestrator that dispatches by id from an earlier answer passes those beads to the next `next` as `--pending <id>,<id>` until they are claimed: their paths then screen candidates as a claim's do, and they are not offered again. After any claim with `--avoid-conflicts` succeeds (`claim <id>` or `claim --next`), bops re-reads the claim refs and adds a warning for each other live claim the claimed bead overlaps, so a claim by id gets screened and a run that raced another to overlapping beads hears of it. It warns, never refuses: decide whether to coordinate, narrow the work, or release. The screen before a claim fails closed: when `next --avoid-conflicts` cannot read the live claims (`bd list --status in_progress` fails, the claim refs cannot be fetched or read, or `bd show` fails on a `--pending` bead) it marks every candidate unworkable and warns, `claim --next` takes nothing, and a `next_candidate` hint names none; `next`, `claim --next` and a claim whose hint names none for that reason then answer `screen_down: true`, so an orchestrator retries rather than reading an empty answer as a drained queue. Fix the read and run it again. The check after a claim only warns, so when it cannot read them it says it did not run and the claim stands. Limits: each screen reads a snapshot, so of two runs claiming overlapping beads at the same moment only the later check may warn, and a dispatched bead you leave out of `--pending` is not seen until it is claimed. A claim whose paths cover the whole repo (`*`, `/`, `.`, a `..` escape, a wildcard in the first segment, or any path that resolves to the repo root) leaves out every candidate that declares a path, so `next` warns when one is live; narrow the label if that was not meant. A stale claim still screens, since its holder may have work nobody has landed: its `why_not` ends `(stale, still counted; see bops stale)`, and `bops stale` and `bops reap` judge it as they judge any claim, which can differ at the edges (they also count its notes). It is advisory only: nothing stops a claim or an edit, and a bead that declares nothing never conflicts. Use it when parallel agents keep colliding on the same files; skip it otherwise.

### 3.6 Workability — what must be true before a bead is claimed

"Workable" has two layers here. (`bops` uses the word more narrowly: ready, and passing its lint rules W01–W16, which cover the rows below that a program can check.) **Mechanical** is what `bd ready` computes; bd enforces it. **Executable** is whether a cold agent can finish the bead without rediscovering context; nothing enforces it except this section and the pre-claim lint (§3.7).

**A. Mechanical — enforced by `bd ready`**

| # | Requirement | Why it matters |
|---|---|---|
| 1 | Status is `open` | `ready` means claimable now. `in_progress` under a dead agent is invisible until it is taken over: on a `bops` ledger with `bops claim --force` after 120 minutes (§12), elsewhere with `bd reclaim`. |
| 2 | No open `blocks` dependency | Only `blocks` affects readiness; this is what makes the graph the plan. |
| 3 | No unsatisfied `external:` dependency | Hidden until the other project `bd ship`s the capability. |
| 4 | No open gate on it | Irreversible steps wait for approval/CI. |
| 5 | Unassigned, or assigned to a listed claim pool | `--claim` refuses another real actor's bead (anti-steal). |
| 6 | Not deferred past now | `--defer-until` parks without lying about status. |
| 7 | `is_blocked` flag is current | Denormalized; stale on an unsynced replica. `bd sync` recomputes it. |
| 8 | Not labeled `needs-human` (or the legacy `needs:human`, §3.5) *(policy)* | Autonomous loops must skip these. |

**B. Executable — what a cold agent needs**

| # | Requirement | Why it matters |
|---|---|---|
| 9 | Specific, verb-first title | Title is all that shows in `bd ready`; vague titles force a `bd show` per candidate. |
| 10 | Description states problem, context, *why* | Zero-context reader must know what's wrong and what it affects. |
| 11 | Acceptance criteria: outcome-focused, each verifiable yes/no | Definition of done that survives a change of approach. Test: rewrite the solution differently — do the criteria still apply? |
| 12 | Design kept out of acceptance | Design may change mid-work; acceptance must not. |
| 13 | Scope ≤ one agent session | Otherwise half-finished at compaction; split into epic or spike first. |
| 14 | Correct type and priority | `ready` sorts by priority; loops pick top-first. |
| 15 | If resumed: handoff note with a one-step `NEXT` | Only memory across compaction and machines. `bops note` warns when the note doesn't end with one. |
| 16 | If non-obvious technical work: implementation guide | Unfamiliar APIs/formats cost a session to rediscover. Skip for obvious work. |
| 17 | Provenance linked (`discovered-from` / `parent-child`) | Says why this exists and whether it still matters. |
| 18 | Dependencies point dependent → prerequisite | Validate with `bd blocked`; phase-named beads are the usual cause of inversion. |
| 19 | Labels carry execution constraints (machine, `security`, `spike`) | A 3090-bound bead is not workable on the laptop. |
| 20 | Parent epic still wanted | Children stay mechanically ready after an epic is abandoned; weekly review closes dead epics. |
| 21 | Replica synced (`bd sync` → 0 recently) | Workable is a property of the hub, not your disk. |

### 3.7 Pre-claim lint

**On a `bops` ledger**, `bops next` offers only beads that are ready and pass the lint. Before you claim one that `next` did not offer, check it:

```bash
bops lint <id>                        # claim only if workable is true
```

`bops lint` reads the bead and its gates, not its dependencies, so a bead that another open bead blocks can still answer `workable: true`. `bops claim` refuses that bead and names what blocks it; `bops` v0.7.2 and earlier take it, so there check `bd show <id>` first. The rules are [SPEC §6](https://github.com/extremenelson/beads-ops/blob/main/SPEC.md#6-lint-rules-workability). It exits 0 either way, so read `workable`, not the exit code.

**Without `bops`**, `scripts/bd-lint-claim.sh <id>` (ships in the beads-ops repo) checks rows 1–8 (via `bd ready` membership and `bd show`), 9–12, 14–15, 19 and 21 mechanically, and prints warnings for the judgment rows (13, 16, 17, 20). Row 18 is yours to check with `bd blocked`. Exit 0 = claim; 1 = fix the bead first; 2 = tool/shape error. Wire it in front of every claim:

```bash
alias bdclaim='f(){ scripts/bd-lint-claim.sh "$1" && bd update "$1" --claim; }; f'
```

---

## 4. Handoff notes

Notes are the memory. Keep to one format so that any harness can parse it:

```
COMPLETED: <specific accomplishments — what works now, not "made progress">
IN PROGRESS: <exact current state; which part is half-done>
BLOCKER: <what, who, since when>                           (only if there is one)
KEY DECISION: <choice + rationale + what was rejected>     (optional)
REF: <paths, PR, URL, bead ids>                            (optional)

NEXT: <one concrete step a stranger could execute>
```

The blank line before `NEXT:` matters. `bops note` looks at the last paragraph and warns (W09) unless it starts with `NEXT:`, `BLOCKER:`, `KEY DECISION:` or `REF:`.

| | Write it with | Stored in |
|---|---|---|
| `bops` ledger | `bops note <id>`, text on stdin or `--file` | a comment, so notes from two machines both survive a sync; read them with `bd comments <id>` |
| Without `bops` | `bd update <id> --append-notes "…"` | the bead's `notes` field, which conflicts when two machines write it |

Rules:

- **Current state, not a diary.** Each handoff note describes the state *now*. Earlier notes stay on the bead, but the latest must stand alone.
- **NEXT is one step.** "Continue implementation" is a failed note. "Add rate limit (5/15min) to `POST /refresh`, then run `make test-auth`" is a passing one.
- **Decisions get rationale.** The rejected alternative is more valuable to a future reader than the chosen one.
- For complex technical work (unfamiliar API, specific output format, "occult" behavior) add an **IMPLEMENTATION GUIDE** block: working code that was actually run, a sample of the real response shape, an example of the desired output. Skip this for anything a competent engineer would figure out in five minutes.

**For a harness that parses notes:** match lines on `^(COMPLETED|IN PROGRESS|NEXT|BLOCKER|KEY DECISION|REF):\s*(.+)` in the latest note: the newest `bops:note` comment on a `bops` ledger, or the end of the `notes` field without it. Treat a missing `NEXT` as an error at resume time.

---

## 5. Decomposition and dependencies

### 5.1 Walk backward, name by WHAT

Plan epics as **ready fronts**, not phases. Start at the deliverable and ask "what does this need?" until you hit things that need nothing.

```
"Integration tests green"      needs  "Streaming", "Header"
"Streaming", "Header"          need   "Message rendering"
"Message rendering"            needs  "Buffer layout"   ← ready front 1
```

Encode each "X needs Y" literally: `bd dep add X Y`. Direction mnemonic: **dependent first, prerequisite second**. Never name beads "Phase 1 / Phase 2" — temporal names invert dependencies in people's heads and in agents' outputs.

Validate with `bd blocked`: every item must be blocked *by its prerequisite*, never by its dependent. If `setup` is blocked by `integration`, the edge is backwards.

### 5.2 Dependency type decision

```
Does A prevent B from starting?            → blocks        (affects bd ready)
Is B a planned sub-part of A?              → parent-child  (structure only)
Was B found while working on A?            → discovered-from (provenance only)
Otherwise connected?                       → related
```

`blocks` + `parent-child` together is the normal shape of an ordered epic: parent-child for structure, blocks between children for order. Use `blocks` only for real technical prerequisites. If two children *could* proceed in either order, do not link them — let `bd ready` offer both.

### 5.3 Standard shapes

- **Foundation fan-out:** one bead blocks N — maximizes the next ready front. Prefer this over chains.
- **Diamond:** setup → {A, B} → verify. The canonical "parallel then merge".
- **Parallel research → decision:** N spikes block one `decision` bead; decision bead's note records the choice and rejected options; implementation beads are `discovered-from` the decision.
- **Spike:** time-boxed, `spike` label, findings in `--design`, follow-ups filed `discovered-from`, closed with a recommendation. A spike never ships code.

### 5.4 Hierarchy depth

Max three levels: epic → feature → task. Beads supports deeper hierarchical ids (`bd-a3f8.1.1`), but a fourth level is a smell that the epic is actually a program and should be two epics.

---

## 6. Gates

Gates are ephemeral wisps that hold a bead blocked until a condition is met. Use them instead of an agent polling or inventing a "waiting" bead.

| Situation | Gate |
|---|---|
| Needs a lead's sign-off (deploy, spend, external comms, anything irreversible) | `bd gate create --type human --blocks <id> --reason "…"` |
| Waiting on GitHub Actions | `--type gh:run --await-id <run-id>` |
| Waiting on PR merge | `--type gh:pr --await-id <pr#>` |
| Propagation / cool-down | `--type timer --timeout 15m` |
| Waiting on another local bead that isn't a `blocks` relationship | `--type bead --await-id <id>` |

Policy:

- **Any irreversible or money-spending step gets a `human` gate** and the `needs-human` label on the gated bead. Autonomous loops skip `needs-human` work entirely.
- Run `bd gate check` at every session start (§2.1). On a `bops` ledger the session-start hook doesn't do it for you. Only `timer`, `gh:*`, and `bead` gates auto-resolve; `human` gates resolve only via `bd gate resolve`.
- `--timeout` is only enforced on `timer` gates. Do not rely on it to expire a human gate — if one sits for more than a week, the next agent that sees it reports it rather than working around it.
- When a `gh:*` gate escalates (failed CI, PR closed unmerged) the agent does **not** resolve it; it files a bug `discovered-from` the gated bead, writes a BLOCKER note, and stops.

---

## 7. Molecules, wisps, and when to template

| Work | Form | End state |
|---|---|---|
| Feature, bug, spec — anything someone will look at later | **mol** (`bd mol pour` / regular beads) | closed: on a `bops` ledger by the `bops` finish (§2.5), else `bd close` |
| Grooming, review pass, health check, agent coordination scratch | **wisp** (`bd mol wisp <proto>`) | `squash` if there were findings, `burn` if not |
| Repeatable workflow (release, onboarding, FinOps quick-scan, Debian migration of one host) | **proto / formula** | spawn per run |

Decision test for wisp vs mol: *will anyone reference this in two weeks?* No → wisp.

**Distill, don't pre-design.** Run a workflow as an ad-hoc epic twice. If the second run has the same shape as the first, `bd mol distill <epic> --as "<Name>" --var <k>=<v>` and commit the formula. Writing a formula before the second run is speculative and usually wrong.

Formulas live in `.beads/formulas/*.formula.toml`, with `[[steps]]` carrying `id`, `title`, `needs = [...]`, and a `description` that is itself the agent prompt for that step. Variables are `{{var}}`. The upstream release formula (`vendor/beads-skill/_upstream-extras/beads-release.formula.toml`) is the best worked example: gate-aware, phase split, prompt-quality step descriptions.

Candidate first formulas for this setup: `mol-debian-host-migration` (per-host Arch→Trixie runbook), `mol-quick-scan` (FinOps assessment), `mol-weekly-review` (triage, priorities, stale close).

---

## 8. Multi-machine and offline

Beads is Dolt-backed; `.beads/issues.jsonl` is an export for viewers, not the source of truth.

- **Embedded mode (default)** on every machine: `.beads/embeddeddolt/`. Right choice for one human + sequential agents per box, and for up to 4 concurrent agents (`/bead-loop`) on one machine: bd mostly queues them on the store rather than failing, at the cost of latency (claim p50 ~5 s instead of ~2 s).
- **Supported concurrency** (bops ledgers, [measured](https://github.com/extremenelson/beads-ops/blob/main/docs/research/2026-11-ledger-contention.md#re-measured-with-claims-that-do-not-push-2026-11-27) with claims that do not push): **at most 4 agents per machine, and at most 8 concurrent writers in total on a fast remote** (2 machines x 4 agents). **On a hosted remote, run one `/bead-loop` machine** plus occasional single sessions elsewhere: with 400 ms per git call, 8 writers kept claims fast (p50 9 s) but 13% of land and release pushes failed after their tries (15% counting releases that failed before pushing), at or over the switch condition on a small sample; a two-machine run on a real network has not been made. Within these limits expect claims of a few seconds (p95 under 30 s on a fast remote, about 40 s with 400 ms of latency), lands and releases of 5 to 30 s at the median with a few reaching the 60 s budget, the odd land or release whose push fails after its tries (`landed locally; push failed`, or `ledger_pending` on a release: the next push or `bops sync` publishes it), and the rare `database is locked` failure. A claim that fails on one leaves the bead free to claim again; a `release` that answers `error` leaves the bead held, so run it again. One known bug remains: a `release --reason done` whose display write fails is not repaired, and the ledger can go on showing the bead held. At 12 writers more than 1 land or release push in 10 failed. Above these limits, or when more than 1 ledger push in 10 that carries a write fails after its tries (every push logs one `ledger_push` line with its command, outcome and tries; `cat events.jsonl.1 events.jsonl 2>/dev/null | jq -r 'select(.step=="ledger_push" and .command!="sync" and .tries>0) | .outcome' | sort | uniq -c` counts `failed` against `pushed` for `land`, `release`, `sweep` and `reap`, leaving out `sync`, whose pushes often carry nothing, and pushes a stuck ledger stopped before any try; a failed line's `detail` tells a rejected push or the command budget from an unreachable remote; a land or release that failed on the local store before pushing logs no `ledger_push` line, so count those exits too), move to a central server ([MULTI-DEV-PLAN §1](https://github.com/extremenelson/beads-ops/blob/main/docs/MULTI-DEV-PLAN.md#measured-limits)).
- **Claims are published late.** Under `lock.mode ref` a claim writes its display to this machine's ledger and does not push it; the next `land`, `release`, `bops sync`, or `reap` or `sweep` that releases or closes something, from this machine publishes it. Until then raw `bd ready` and `bd list` on another machine can show a held bead as ready, and that machine's `bops stale`, `reap` and `status` do not see the claim. Raw-`bd` claiming on another machine is not supported on a `bops` ledger: claim through `bops` (`bops next` reads the claim refs), and install `bops guard`, which blocks a raw `bd update --claim`. `bops status` and `bops doctor` say when this machine's ledger has commits the remote lacks (`ledger unpublished`), has diverged, or a claim's pull failed (`ledger not pulled`); `bops sync` clears the first two when the remote answers, and the third once a pull succeeds and the bead shows no other run's claim and is not closed (or the claim is released). Before taking a machine offline or ending a loop, run `bops sync`.
- **Sync** at session start and end, when online: `bops sync` on a `bops` ledger (`bops session-start` does the first one), `bd sync` without `bops`. The remote is `refs/dolt/data` on the git remote — no extra service. Dolt does cell-level merge; hash ids (`bd-a1b2`) make concurrent creates collision-free.
- **Offline** is fully supported: everything in §2 works without network. The only thing deferred is sync. Note in the handoff when you were offline (`REF: offline, not pushed`) so the next session pulls before claiming.
- **Server mode** (`bd init --server`, external `dolt sql-server`): a per-machine server if a machine's agents routinely fail on `database is locked` (rare with 4 agents on bd 1.3.4); a central server when the supported concurrency above is exceeded. Hermes + Kestrel on one box, each in its own session, is still sequential enough for embedded.
- **Per-machine work:** on a `bops` ledger, label it `needs:<capability>` (`needs:gpu`) and list what each machine offers in `caps`; `bops next` does the filtering ([configuration](https://github.com/extremenelson/beads-ops/blob/main/docs/reference/configuration.md#pool-and-caps)). Without `bops`, label it by machine (`gpu-3090`, `debian-box`), and have loops filter `bd ready --json` by their own label plus unlabeled work.
- **Worktrees:** `bd worktree create .worktrees/<name> --branch feature/<name>` shares the repo's `.beads/` automatically; one worktree per concurrently active agent. `bd where` when anything looks wrong. Each worktree is its own `bops` run, so two agents on one clone cannot both hold a bead. Sessions in one worktree share its run unless they set `BOPS_RUN=<name>`, which gives them a named run of their own there: an orchestrator that claims from the main checkout, such as `/bead-loop`, sets it on every `bops` call, so a session a person starts in that checkout neither heartbeats nor repairs the orchestrator's claims, and cannot release them.
- **The claim lock** (`bops` ledgers) is `refs/bops/claims/<id>` on the lock remote (`lock.remote`, default `origin`), which must be the same repository as `refs/dolt/data`; `bops claim` refuses if that remote is missing or is not the Dolt remote, and `bops doctor` checks it. Claim, release, land and sweep need the network. `note` works offline and refreshes the lock when it can. **Orchestrator heartbeat:** `bops renew <id> [<id>...]` refreshes the claim ref (its `at`, the age `stale`, `reap` and `claim --force` read) of each bead this run holds, and writes nothing to the ledger: no comment, no `bd heartbeat`. Run it as the run that claimed: from the checkout that claimed, with the same `BOPS_RUN` (an orchestrator that claims for its agents, such as `/bead-loop`, renews from the main checkout; an agent that claimed in its worktree renews there). Call it on a fixed cadence well inside `stale_minutes` (every few minutes, not every second: each renew pushes a new commit), and only while the agent working the bead is alive, since a renewed claim never goes stale for `reap` to find. Each bead gets its own outcome: `renewed`; `refused` (not held by this run, an invalid id, `legacy_hold`, a hold from before the lock with no ref, or a bead the ledger shows closed, whose `next` says to stop work and release it; `note` refuses such a bead too, so no claim ref is refreshed past a `bd close`) or `lost` (another run's ref now; the hold is dropped), which exit 3; `unreachable` or `error` (the ref was not refreshed, the hold is kept), which exit 1 for a retry, except `error` with code `forge_refused` (a disabled or archived repository, an IP allow list), which no retry clears: stop and report it; once the remote is unreachable, refuses the credentials or is `forge_refused`, the beads after it are not tried. A run with both exits 1, so on any non-zero exit read `beads[].outcome`. It needs the claim lock, so it refuses under `lock.mode none`, where a claim ages from the ledger and `note` refreshes it. `bops sync` fetches every claim ref, finishes the deletes and ref writes that failed in any worktree of the clone, repairs the assignee display of this worktree's claims from them (never changing a `blocked` or `deferred` status a person set), and reports `lost_claims` (someone took a bead from you) and `stranded_holds` (a worktree that no longer exists).
- **One machine, no lock:** a ledger only ever used on one machine (with or without a remote) may set `{"lock": {"mode": "none"}}` in the committed `.bops.json`. Ownership is then the ledger alone, which separates the worktrees of that machine and nothing more; `claim --resume` is refused and `bops doctor` skips its checks (SPEC §3.0). Never set it anywhere else: a per-user file or `BOPS_LOCK_MODE` that turns the lock off is refused, because one machine of a shared ledger without the lock silently takes beads others hold. Release everything before switching modes; a `release --reason done` whose ledger display was still owed is written by the first `bops sync` under `none` whose pull succeeds (one whose pull fails warns for each such bead whose display this machine's ledger shows owed, naming the `bops release <id> --reason done` that finishes it locally now, as that earlier release), or first by a `claim` (`--force` and `--resume` too), `note` or `land` of that bead, which warns `finished the release ...` and then claims afresh (note and land find the bead not held). A claim the ledger still shows is marked done only when its newest `bops:claimed` comment carries the hold's claim id; otherwise (another clone's claim under the same run, or a hold or claim from a bops before claim ids) nothing is written, the hold is dropped with a warning, and the claim stays until its holder releases it or it goes stale. The lock remote is not used under `none`.
- **Keep bd's auto-commit on:** `bops` requires bd's Dolt auto-commit policy `dolt.auto-commit` to be `on`, bd's default, on every clone of a `bops` ledger. Every ledger push `bops` makes (`land`, `release`, `sync`, `sweep`, `reap`, a claim under `lock.mode none`, and a pending release another command finishes) runs `bd dolt commit` first, which commits the store's whole working set. Under `batch` or `off`, bd writes nobody has committed yet, a person's or another process's on other beads, or a step of another `bops` command on the store, are committed under an auto-generated message and published with it. `bops doctor` warns when the policy is not `on` (it reads `bd config get dolt.auto-commit`, so `config.yaml` and `BD_DOLT_AUTO_COMMIT` in its environment); fix it with `bd config set dolt.auto-commit on` and by unsetting `BD_DOLT_AUTO_COMMIT`. Each of those pushing commands also adds that warning to its own `warnings` when the policy its `bd` calls run under is `batch` or `off`, read once per command from its own environment, so an agent that sets `BD_DOLT_AUTO_COMMIT` only for its own calls sees it on every write; the push still goes ahead. Doctor sees only the policy of its own environment: a single `bd --dolt-auto-commit batch` call, a `bd serve` on the store, or another process that sets `BD_DOLT_AUTO_COMMIT` only for itself is not seen, so commit such work with `bd dolt commit` before the next `bops` write.
- **Upgrades:** every machine on a ledger runs a `bops` that knows the lock before anyone claims with it; an older binary ignores the lock. Once every machine has upgraded, raise `min_bops` in `.bops.json` to that release: an older `bops` then refuses every write with `bops_too_old` instead of relying on everyone remembering ([configuration](https://github.com/extremenelson/beads-ops/blob/main/docs/reference/configuration.md#min_bops)). Do not run `bd reclaim` on a `bops` ledger, by hand or on a timer: it ignores the lock.
- **Local record:** each clone keeps `$XDG_STATE_HOME/bops/<hash>/events.jsonl` (default `~/.local/state/bops/…`), one line per step and outcome. Read it first when an outcome needs explaining.

**Committing the export.** On bd 1.3.4, `.beads/issues.jsonl` on disk can be behind the ledger, and the pre-commit hook does not fix the commit. Auto-export runs at most once per 60 s, so a claim made right after another write is not in the file. Plain `bd export` prints to stdout. The hook rewrites the file after `git add` without staging it. To commit a current export:

1. Run `bd export -o .beads/issues.jsonl`. `-o` is required.
2. Run `git add .beads/issues.jsonl && git commit`, with no bd write between the two steps. Use a plain commit, not `-a` or `-- <paths>`.
3. Run `git status --short -- .beads/issues.jsonl`. It must print nothing. If it shows ` M`, export again and run `git add .beads/issues.jsonl && git commit --amend --no-edit`.

From a linked worktree, run step 1 from the worktree root. The hook there also rewrites the main checkout's `.beads/issues.jsonl`. That file is only an export, so ignore the change or discard it. Root cause and reproduction: [research/2026-11-beads-hook-export-skew.md](https://github.com/extremenelson/beads-ops/blob/main/docs/research/2026-11-beads-hook-export-skew.md) (bops-7fw).

**Squashing the ledger's history.** Every bd write is a Dolt commit, so history only grows, and pushes slow down with it: this repo's ledger took 162 s to push at 5,830 commits and 9 s after a flatten (bops-ghcs). Squash it by hand once it passes about 2,000 commits, where a push is estimated to reach 60 s. Never put `bd flatten`, `bd compact` or `bd gc` on a timer: a squash is safe only when every clone takes part. A clone that still has the old history merges it back on its next `bd dolt pull`, with no error, and its next push restores it on the remote. A clone with unpushed writes can instead fail to pull or push at all (both measured on bd 1.4.2). Batching commits is not a way out, since `bops` needs auto-commit `on` (above).

`bd flatten --dry-run` prints the commit count and changes nothing; `bops doctor` reads it and warns above 2,000. A lead runs the squash:

1. **Stop every writer** on every machine: loops, agent sessions and timers. Nothing writes to the ledger until step 5.
2. **Publish every clone.** On each one run `bops sync` (without `bops`: `bd dolt pull`, then `bd dolt push`) and check that it succeeded. A write left unpushed here is lost in step 4.
3. **Squash from one clone.** The push must be forced, because the remote still has the old history, and it overwrites anything another machine pushed after the pull:
   ```bash
   bd dolt pull && bd flatten --force && bd dolt push --force
   ```
   This cannot be undone. Beads, comments and claim refs are kept; only the ledger's commit history goes.
4. **Replace the ledger on every other clone**, from its main checkout, before anything else there runs `bd` or `bops`. Do not pull instead:
   ```bash
   mv .beads/embeddeddolt ../beads-ledger-before-squash
   bd bootstrap --yes
   ```
   A clone you cannot reach now needs this before its next sync.
5. **Check, then resume.** `bd flatten --dry-run` shows a handful of commits on every clone. If the count jumps back later, a clone was missed: replace that clone's ledger, then squash again. Delete the moved folders once every clone looks right.

Never `export BEADS_DIR` globally — it overrides every project's own `.beads/`. Use it per-command for the user-level `~/.beads` only.

---

## 9. Harness bindings

The process above is harness-neutral. This section is what each one needs so the agent actually follows it.

### 9.1 Claude Code

Install upstream, then layer policy on top.

```bash
bd init                      # per repo; writes AGENTS.md section + .claude/settings.json hooks
# or, in an existing project:
bd setup claude              # idempotent; --global for ~/.claude
```

What the plugin gives you (`plugins/beads/.claude-plugin/plugin.json`): `SessionStart` and `PreCompact` hooks that run `bd prime`, the `beads` skill, 29 `/bd-*` slash commands, and `task-agent`. Upstream deliberately does **not** run `bd gate check` or `bd list --status in_progress` in hooks. Add them.

**`.claude/settings.json` (project):** on a `bops` ledger, follow [Using bops](https://github.com/extremenelson/beads-ops/blob/main/bindings/claude-code/README.md#using-bops), which also installs the skill. Without `bops`, merge [`bindings/claude-code/settings.json`](https://github.com/extremenelson/beads-ops/blob/main/bindings/claude-code/settings.json), which adds sync, `bd gate check` and the `in_progress` report to the upstream hooks. On a `bops` ledger, merge [`hooks.json`](https://github.com/extremenelson/beads-ops/blob/main/bindings/claude-code/hooks.json), which `bops gen cc` generates, in its place. To have Claude Code refuse raw claims, also merge [`guard-hooks.json`](https://github.com/extremenelson/beads-ops/blob/main/bindings/claude-code/guard-hooks.json): a `PreToolUse` hook on the Bash and Monitor tools that runs `bops guard --hook-json` and denies `bd update --claim`, `bd ready --claim` and `bd reclaim`, a real `bops reap` or `bops gc` (`--dry-run=false`, a person's: §12) and `bops claim --force` (a person's: §12), the first ones while the claim lock is on and `--force` in any lock mode, naming the `bops` command to run instead. It is opt-in, and it fails open: when `bops` is missing or cannot decide, the command runs.

**`CLAUDE.md` addition:** append [`bindings/claude-code/CLAUDE.md.snippet`](https://github.com/extremenelson/beads-ops/blob/main/bindings/claude-code/CLAUDE.md.snippet). It carries the process rules, the `bops lint` claim rule and the `bops` session protocol, so it is for a `bops` ledger.

Install steps are in [`bindings/claude-code/README.md`](https://github.com/extremenelson/beads-ops/blob/main/bindings/claude-code/README.md).

**Compaction:** the upstream `PreCompact` hook re-injects `bd prime` but cannot save your notes for you. Add a habit (or a `UserPromptSubmit` hook that checks context size) to write a handoff note when the conversation gets long. The Codex plugin's `PostCompact` + `UserPromptSubmit` refresh marker is the pattern to copy if you want it automated in Claude Code — not provided upstream for Claude.

**Autonomous:** `/bd-ready` → pick → `claude -p "$(bd show <id> --json | jq …)"` in a worktree, or use the plugin's `task-agent`. Filter out `needs-human` before dispatch.

### 9.2 Hermes

Hermes consumes `AGENTS.md`, so the baseline is the upstream `bd init` section plus the same policy block as §9.1's `CLAUDE.md` (Hermes should read `AGENTS.md` — don't duplicate into a Hermes-specific file).

Hooks: wire whatever Hermes's session-start mechanism is to run `bops session-start; bd gate check` (without `bops`: `bd prime && bd gate check && bd list --status in_progress --json`). If Hermes has no hook surface, make it the first line of every Hermes system prompt that touches a repo with `.beads/`. **Verify this against your Hermes config** — I have not checked Hermes's hook model and am not asserting it has one.

Skill: copy `vendor/beads-skill/skills/beads/` from the beads-ops repo into Hermes's skill directory as-is. It reads `SKILL.md` → `resources/*.md` on demand, which is exactly the progressive-disclosure shape Hermes wants.

### 9.3 Kestrel (Clojure)

Kestrel should treat `bd --json` as its persistence API and never touch `.beads/` directly. A Babashka skill wrapping the CLI is ~100 lines; the value is in the schemas and the resume contract, not the plumbing.

The skill lives at `bindings/kestrel/beads.clj` (draft; see `bindings/kestrel/README.md` for what still needs verifying against a live `bd`). Summary of its surface:

| Function | Contract point |
|---|---|
| `session-start` | §2.1 — sync, gate check, in_progress beats ready, needs-human/machine filter, throws on missing `NEXT` |
| `claim!` | §2.2 — runs `bd-lint-claim.sh --json` first; refuses on fail. Claims with `bops claim`, so it holds the `bops` lock; returns `:claimed`, `:held`, `:lost` (with `:holder`) or `:refused` (with `:reason`), and throws with the stable `code` when `bops` could not run |
| `handoff!` | §4 — Malli-validated note |
| `discovered!`, `block!`, `gate-human!` | §5, §6 — `block!` and `gate-human!` give the claim back with `bops release` (reason `blocked`, `human`), then write the BLOCKER note or the human gate with `bd` |
| `close!` | §2.5 — refuses epics; `bops land` then `bops release --reason done`; does not close: `bops sweep` closes after the merge |
| `sync!` | §8 — `bops sync`; offline returns a map |

Integration points in Kestrel:

- An Integrant component `:kestrel/beads` holding `{:actor "kestrel@<host>" :machine-label "<host>"}`; `session-start` runs in the component's init and its result seeds the first agent prompt.
- The core.async work loop is `ready → claim! → run steps → handoff! at each step boundary → close!`. A step boundary that would do something irreversible calls `gate-human!` and parks the channel.
- `handoff!` on every `:step/complete` event is cheap and is what makes a Kestrel crash recoverable: the next `session-start` finds the bead `in_progress` with a valid `NEXT`.
- Kestrel's SQLite stays for *its own* run-time state (channel offsets, tool-call logs). Anything a human or another agent needs to see goes to beads. Don't mirror.

---

## 10. Anti-patterns this process exists to prevent

| Smell | What it means | Fix |
|---|---|---|
| `bd ready` shows one item in a 20-bead epic | `blocks` used for preferences | Audit with `bd blocked`; downgrade to `related` |
| Notes say "made progress, more to do" | Note written for self-with-context | Rewrite in §4 format; fail resume if no NEXT |
| Agent closes an epic | Agent conflated "children closed" with "outcome achieved" | Only a lead closes epics |
| `PLAN.md` or `TODO.md` appears in the repo | Someone bypassed the graph | Convert to beads, delete file, `bd remember "no markdown plans"` |
| Formula written before the workflow has run twice | Speculative templating | Run ad-hoc, then `bd mol distill` |
| Three beads `in_progress` for one actor | Context-hopping | Finish or hand off; in_progress beats ready |
| `export BEADS_DIR` in a shell profile | Every project now shares one DB | Per-command only |
| Agent resolves a `human` gate | Policy breach | Agents never resolve human gates; label `needs-human` |
| Phase-1/Phase-2 bead names | Inverted deps incoming | Rename by WHAT, re-walk backward |

---

## 11. What's deliberately not decided yet

- **Hermes hook mechanism.** §9.2 is conditional on how Hermes actually loads context. Confirm before relying on it.
- **Kestrel skill** is a draft. It needs to run against the installed `bd` once, with the `--json` shapes checked for `ready`, `list`, `show`, and `create`, and its `claim!` run once through a live `bops claim`.
- **Cross-repo capabilities** (`bd ship`, `external:` deps). Not needed until work in one repo depends on work in another. This process has no rules for it yet.
- **Compaction automation in Claude Code.** Upstream re-primes on `PreCompact` but does not write notes. Whether to automate the handoff note or keep it a discipline is open; try the discipline first.

---

## 12. Recovery runbook (`bops` ledgers)

The commands below say `origin`; if `lock.remote` (SPEC §10) names another remote, use that name instead. Every procedure here was run once against two clones of a scratch ledger and real `bd` 1.3.4 on 2026-11-10. The two-machine run for `bops/v0.1.0` repeats them across machines. The claim ref is ownership and the ledger is its display (§2.2), so most stuck states are fixed by reading the ref and then running one `bops` command.

**Read a claim.** Who holds a bead, in what state, since when:

```bash
git fetch origin "+refs/bops/claims/<id>:refs/bops/seen/<id>"
git log -1 --format=%B refs/bops/seen/<id>     # run=, actor=, state=held|landing, at=
```

`bops sync` fetches every claim ref the same way. The clone's own record of what it did is `~/.local/state/bops/*/events.jsonl`.

**List what is stuck.** `bops stale` lists claims idle longer than `--older-than` (default 2h) with their actor, age and `same_machine`, and `orphans`: held claim refs, over the same age, whose bead shows no claim on the ledger (`bops gc` deletes those whose bead shows no work). Such a ref whose bead is `blocked` or `deferred` but still carries the ref's `run:` label (a held bead a person parked) is listed under `parked`, with the bead's `status`, not under `orphans`: it is still held, released by its holder, and `bops gc` keeps it. Only those two statuses count as parked, the ones `bops sync` leaves as a person set them, and only the `run:` label counts as the claim: the ref's actor as assignee alone may be a hand assignment, not the run that wrote the ref, so such a bead's ref is an orphan like any other, which `bops gc` judges on its work evidence. `stale`, `status` and `gc` share the one rule. A bead in any other status that still carries the claim (`open` after a plain `bd close` and reopen, or set `open` by hand with the assignee left, or a custom status a team defines) is an orphan: `bops gc` deletes its ref unless the bead shows work, or the bead changed within `stale_minutes` (a parked bead set `open`, say, which the holder's `bops sync` may yet show in progress again; 15 minutes more allow for clock skew), which gc lists under `kept` until the bead has been quiet that long, as it keeps one whose `updated_at` is unreadable or ahead of this clock, to check by hand. When `bops gc` deletes the ref of a bead that is not in progress, it also takes the ref's `run:` label off the bead and, with it, clears the assignee when it is the ref's actor, so a plain claim no longer refuses it; the entry lists them as `run_label` and `assignee`, in the preview too. It does so under the bead's lock, reading the bead again just before: a bead claimed meanwhile, or assigned to someone else, keeps its display. A bead carrying the ref's actor as assignee but not the ref's `run:` label keeps that assignee too: it may be a hand assignment (a person who assigned a blocked bead to themselves while an old ref of theirs lingered), so gc deletes the ref, leaves the bead as it is and says so in the entry's `detail` (nothing lists the bead afterwards); if it is a leftover claim, clear it with `bd update <id> --assignee ''`. If the clear of `run_label` and `assignee` fails, the entry is under `failed`, the ref already gone: clear them by hand with `bd update <id> --assignee '' --remove-label run:<run>`. Neither `stale` nor `gc` ages a parked claim out: if its holder is gone, ask them, or the bead's owner, to release it; when they cannot, a lead clears it (§12, who may take over what). `stale` and `status` read these beads 100 to a `bd show`, so many leftover refs of closed beads do not outrun the command's budget, and a `status` row for such a ref takes its title and touches from its bead, and a parked or closed one its merge request; `session-start`'s `stale` count reads them too, under a 3-second clock (a `bd` stopped at it may take 5 seconds more to exit), and leaves a parked claim out; a ref whose bead it did not read is counted, with a warning. A bead that cannot be read, or is not read before the command's time runs out, leaves its ref under `orphans` with `unread` true and a warning that it may be parked. Age comes from the claim ref, which `note` and `renew` refresh; a claim with no ref is aged from the ledger. A claim with no ref but several `run:` labels gives as its `run` the shell-safe one a `bops:claimed` comment names (the newest such comment's), else the newest of them that is a bops run (a ULID, as bops writes it) dated no more than 15 minutes ahead of this machine's clock, else the newest bops run, else the lexically largest shell-safe one, else the largest of them, and is `same_machine` when any of them is a run of this clone or has a `bops:claimed` comment naming this machine, whatever order `bd` lists them in; `bops status` and `bops reap` report it the same way. A run that is empty or `-` (bops never writes either) names no run: it is never a run of this clone, no `bops:claimed` comment makes it `same_machine`, and `bops status` takes no machine or age from one. `--all-machines=false` keeps to this machine. Offline, it uses the refs from the last `sync` and says so in `warnings`.

**See who holds what.** `bops status` is the board: every claim on every machine, joined from the claim refs and the ledger, one row per bead with its `state` (`live`, `stale`, `landing`, `orphan` or `parked` as `stale` judges them, the ref deciding over the `bops:landing` label; `closed` for a held or landing ref whose bead is closed, which `bops gc` deletes unless it finds work (a ref younger than `stale_minutes` written after the bead's last ledger change is `live`, or `landing` for a landing ref, and one with an unreadable or future `at` `unknown`, as `gc` keeps them); `unknown` when it cannot be judged: a ref whose state or `at` is unreadable or whose `at` is in the future, a claim with no ref whose ledger time is in the future, or one whose comments could not be read), holder, machine, run, `age_minutes` (since the run's `bops:claimed` comment), `idle_minutes` (the age `stale` measures), `last_note_minutes`, and the `branch` and `mr` when they can be inferred (as `claim --force`'s `previous` infers them; the forge is not asked). At a terminal it prints a table, `*` marking this machine; piped, JSON. `--mine` keeps to claims made on this machine, `--stale` to stale, orphan, parked, closed and `unknown` claims, and `--older-than` sets the window as for `stale`. It writes nothing; a comment read that fails leaves its fields empty with a warning, and once the command's time runs out it reads no more comments and says how many it left. A branch listing that fails leaves out only its own names, with a warning; under `lock.mode none`, or when the claim-ref fetch failed, it lists only local branches, last-fetch remote branches and worktrees. The beads of refs outside the in-progress list are read 100 to a `bd show` call (a batch that fails is read one bead at a time), and such a row takes its title and touches from its bead, and a parked or closed row its `mr` (an orphan's bead may carry an earlier claim's): a closed bead's ref is `closed`, and one that would be an orphan is `parked` when its `blocked` or `deferred` bead still carries the ref's `run:` label (the actor as assignee alone leaves it an `orphan`), as `stale` lists it (an `orphan` row may still be one `gc` keeps: see its `kept` detail); if that read fails, each is judged from its ref alone, with a warning.

**What these views trust.** Anyone who can write to the ledger is trusted, and so is anyone who can push claim refs to the lock remote; neither is authenticated (SPEC §3.0). `same_machine` is display and preview only. `stale` and `status` count a claim as this machine's when one of its runs (for a claim with no ref, any of its `run:` labels) is a run of this clone, or a `bops:claimed` comment for one of them names this machine, and `status` also when its ref names this machine; `status` takes `age_minutes`, and `machine` when the ref names none, from the run's newest `bops:claimed` comment, and `reap` reports `same_machine` as `stale` does (`gc`'s comes from this clone's runs alone). So anyone with ledger write access can add such a comment, or a `run:` label, and make another person's claim show as this machine's: in the `same_machine` of `stale`'s claims, and so in `stale --all-machines=false` (its orphans and parked refs are marked by this clone's runs alone), in `status --mine` and in `reap`'s output, its preview and a real run's lines. No write uses `same_machine`, or the machine a `bops:claimed` comment names, to decide anything: the claim ref (for a claim with no ref, the ledger's `run:` labels and assignee) says who holds a claim, and `reap`, `gc` and `next` judge every machine's claims. `bops reap --dry-run=false` without `--only` releases every stale claim made through bops that shows no work, whatever its `same_machine` (a claim made outside bops is kept until `--only` names it), so release a claim by naming it with `--only <id>@<run>` from the preview after checking its holder's actor and run, not `same_machine`. Some writes do read comments as evidence, and a ledger writer can sway them too: `reap` keeps a claim for a merge request a comment links, and times the claim, for a merged merge request, from its run's `bops:claimed` and `bops:released` comments; a claim with no ref is aged from its comments as well as the ledger; and `gc` deletes a landing ref whose bead is closed, or is not in progress and shows its run's `bops:released reason=done` comment written as bops writes it (with an `op=`), and takes `bops:landing` off on that comment or, for a closed bead or one with no ref, when the bead's latest `bops:released` comment written as bops writes it (with an `op=`), from any run, is a done one that names a run. Claim refs are trusted the same way: `gc` and `reap` act on the actor and run a ref names (`gc` deletes the ref and, on a bead not in progress that carries that run's `run:` label, takes the label off and clears that actor as assignee; `reap` takes over and releases that run), so anyone with push access to the lock remote can write a ref that points them at someone else's claim display.

| Symptom | Cause | Do |
|---|---|---|
| `claim` exits 3 with `lost` | Another run holds the bead | Nothing to fix. Pick another bead; `holder` says who |
| `claim` exits 3 with `refused` | A precondition failed: assigned, held, landing, or not open | Pick another bead. If the reason says the holder is gone, see the stale rows below |
| exit 1, `outcome: unreachable` | The remote could not be reached | Follow `retry` (30 s, or `retry_after` seconds, doubling to at most 900, when the forge asked to wait; at most 3 times), then rerun the same command. A rerun settles anything half done; the claim comes back `claimed` or `held` |
| exit 1, `code: forge_refused` | The forge refused for a reason, named in the error, that lasts until a person acts: a disabled or archived repository, an IP allow list (over HTTPS, a server hook's rejection, or over ssh the server's reason just before git's `fatal: Could not read from remote repository.`) | Do not retry. Stop and report the reason; a person reconnects from an allowed network or points the lock remote at a writable repository, then reruns the command |
| `note`, `land` or `release` failed (busy bead, rejected push, timeout) or its answer was lost | The write may or may not have landed | Rerun the same command with the same text; do not read the bead first. Each carries an operation id (`--op-id`, else derived from the command, bead, run and content) on its event comment, and a rerun that finds it writes nothing and answers the earlier outcome with `replayed: true`. Only the same run's comment counts, and only one listed after the hold's `bops:claimed` comment (each new claim writes its own, with its claim id) and not from that comment's second: an earlier hold's note, release or landing with the same text is no replay, and a write so near the claim, or made before the claim's comment was written, is no replay either: its rerun writes again while the bead is held, and answers `refused` once it is not, so check the bead before redoing a `land` or `release` refused that way. A replayed `note` still refreshes the claim, and answers `refused` or `lost` once the bead is no longer held; a `release` replays only once the hold is gone and with the same reason, or, other than `done`, while its own ledger push is still pending (`ref_pending`), and one still held runs in full (a release whose local ledger write failed keeps the claim, so its rerun may write a second `bops:released` comment); a replayed `release` or `land` pushes the ledger again. To write the same note twice on purpose, pass distinct `--op-id`s |
| `ledger_pending: true` or `ref_pending: true` | The local ledger write (a claim) or the ledger push or ref delete (a release) failed after the ref decided | `bops sync` until both are gone. The claim is valid meanwhile, unless the claim answered `refused` or failed with `code: ledger_conflict`: then it gave the bead back and only the ref's delete is pending (`bops sync` finishes it even on a stuck ledger, still failing with `ledger_conflict`, as does the next claim or release of the bead from this checkout). A `claim --resume` that failed with `ledger_conflict` and `held: true` could not put the ref it replaced back: despite exit 1 it holds the bead (`bops status` lists it under `resume_holds`), and its `next` says what to do: once the conflict is resolved, `bops claim --resume <id>` and `bops sync`, which writes its display with `resumed=<run>` (or, if the put-back did land after all, reports the hold lost), then carry on with the rework or land again; or `bops release <id> --reason <r>` to give it back. A release of any other reason whose ledger push fails answers `released` with `ledger_pending` and `ref_pending`, and keeps its claim ref, release pending, so no other machine meets a remote ledger showing the claim with no ref: `bops sync` (or the next command on the bead from this clone) pushes the ledger, then deletes the ref; one whose local ledger write fails is not a release, keeps the claim, and fails, its text going to `saved_to`. A `release --reason done` keeps its hold, release pending, until `bops sync` (or the next command on the bead from this clone) has written its display and pushed it; a display written then carries no release text, which went to `saved_to`. When that finish fails, `note`, `land` and `claim --resume` warn `ledger_pending:` and go on, treating the bead as released: `note` and a new `land` answer `refused` (not held) until a `claim --resume`, which takes the bead back once the display is written locally; `sync` and `release` fail until it lands |
| A ledger push fails naming a bead whose release could not be checked (`claim ref could not be read`, `ledger display could not be read`, `could not be superseded`, `could not be finished`, `another bops process on this machine is working on it`) | Before every ledger push, bops re-checks each release in this clone that is not on the remote yet (pending its push, or stopped part way) against its claim ref, and supersedes one another run's ref holds, or one stopped part way, with the ref holder's display first; one stopped part way whose ref is gone is finished instead (its `bops:released` comment written, with a warning; its text, if any, is in the file the failed release's `saved_to` named, unless that release was killed part way, which loses it); a check it cannot make fails the push, never publishing the release unchecked, so the command's own write stays local (`ledger_pending`) | Fix what the error names, then `bops sync` from this checkout: once the ref and the bead read again it finishes or supersedes the release and pushes. A release stopped part way whose claim is still this run's can instead be given back with `bops release <id> --reason abandoned` from that run; a bead busy with another bops process clears when that process ends. The claim shown again keeps a `deferred` status but not `blocked` (a release can set that), so re-park a claimed bead a person had blocked. A superseded release keeps its `bops:released` comment on the ledger (nothing is reset); the warning says so, and the claim the display shows is live |
| `bops sync` keeps failing to push the ledger | Dolt push rejected or locked | `bd dolt commit`, `bd dolt pull`, `bd dolt commit` again, then `bd dolt push`, and read the error. A pull that merged an edit to the same bead can leave rows uncommitted that `bd vc status` does not show, and an interrupted command can leave them behind; "Nothing to commit." is fine. An exit 2 merge conflict is [MULTI-DEV-PLAN §6](https://github.com/extremenelson/beads-ops/blob/main/docs/MULTI-DEV-PLAN.md) |
| `code: no_origin` | No git remote has the lock remote's name (`lock.remote`, default `origin`) | `git remote -v`; add the remote, or set `lock.remote` in `.bops.json` (or `BOPS_LOCK_REMOTE`) to the remote beside the ledger |
| `code: remote_mismatch` | The lock remote is not the Dolt remote, or there is no Dolt remote (from `claim`, `sync`, `session-start`, `sweep`, or `bops doctor`'s `dolt_remote` check; `land` and `release` warn `no Dolt remote: ledger not published` instead) | Compare `git remote get-url <lock.remote>` with `bd dolt remote list`, and point that remote (or `lock.remote`) at the ledger's repository; with no Dolt remote, add one on that repository (`bd dolt remote add origin git+<url>`), or set `lock.mode: none` in `.bops.json` for a single-machine ledger |
| `code: ledger_conflict` | A ledger pull stopped on a merge conflict bd leaves for a person: on bd 1.3.4, a bead deleted on another machine while this clone changed its row, or a bead changed on both. Every pull and push from this clone fails until it is resolved, so the command stops retrying at once; under `lock.mode ref` a plain `bops claim` (or `--next`) on a clone that already records it pulls before pushing its ref, and fails with it, pushing no ref, if it is still there (a pull that succeeds clears the record, so a conflict resolved with raw `bd` never blocks a claim); a plain `bops claim` (or `--next`) that meets it after its ref push gives back the claim ref it just created; a `claim --force` meets it on its pull before any ref write; and a `claim --resume` runs the same pre-check before replacing the ref (still stuck, it fails with the ref as it was), and one that meets it after the replace pushes back the landing (or held) ref it replaced, writing nothing to the ledger; under `lock.mode none` a plain claim fails before `bd update --claim`, and a `claim --force` before its forced `bd update`; `bops status` (`ledger_conflict`, and a `ledger stuck:` warning) and `bops doctor` (a failed `ledger_conflict` check) report it, with the beads that differ from the remote (only this clone has, only the remote has, or both have with different rows: bd names none as the conflict), until a pull succeeds | A person resolves it on that clone with the exit-2 runbook ([MULTI-DEV-PLAN §6](https://github.com/extremenelson/beads-ops/blob/main/docs/MULTI-DEV-PLAN.md#exit-2-runbook-merge-conflict)): `bd dolt pull --strategy theirs` keeps the delete (it can fail with a foreign key error), `--strategy ours` brings the bead back without its labels and comments (then `bd delete <id> --force` if the delete stands); for a bead changed on both sides, `theirs` keeps the remote's values where both changed it and `ours` this clone's, so save the side you drop first (`bd show <id> --json` here before `theirs`, or on the clone that made the remote's change before `ours`); then `bd dolt commit` and `bops sync`. A `claim --resume` that put back your own hold from another machine also warns that the other machine's journal may have dropped that hold (no pending flag is set): if a command there (`session-start`, `sync`, `note`, `renew`, `land`, `release`, or a `claim` of the bead, such as an orchestrator's heartbeat `renew`) checked the hold while the resume's ref stood, it saw the hold displaced and let it go, and the ref put back is held by no run. Once the conflict is resolved, run `bops claim --resume` again from the machine that ran the resume (the machine named in the ref cannot resume its own ref, and may no longer hold it); otherwise the ref holds the bead until it goes stale and `claim --force` or `reap` takes it |
| `code: lock_unsupported` | The forge rejects pushes to `refs/bops/*`, or the lock remote has more than one push URL (the error names them; `claim` and `bops doctor`'s `push` check refuse it) | Check the forge's ref rules or protections; there is no fallback. For several push URLs, leave one (`git remote get-url --push --all <lock.remote>` lists them) |
| `code: state_write_failed` | The state directory is not writable | Fix permissions on `~/.local/state/bops/`. Nothing was pushed: the journal is written before the ref |
| `code: hold_not_recorded`, error names a sha | The ref was won but the state file was not written | Fix the state directory, then remove the ref as an orphan (below), using that sha |

**Who may take over what.** Every takeover is a person's decision; an autonomous loop never forces, resumes or deletes a claim. So `claim --force` is a person's, at the CLI: the generated skills do not list it and the MCP `claim` tool does not take it (it refuses `force: true`). Agents only preview `reap` and `gc`, and `sweep`, whose real run closes beads (a person's, or a scheduled job's or orchestrator's at the CLI): the generated skills list them as `preview` and tell the agent to leave the real run to a person, and the MCP tools, served read-only without `--enable-writes`, refuse `dry-run: false`. The skills are instructions, not enforcement: an agent with a shell can still type any of these commands. In Claude Code, the opt-in [`guard-hooks.json`](https://github.com/extremenelson/beads-ops/blob/main/bindings/claude-code/guard-hooks.json) hook (§9.1) enforces it for `reap`, `gc` and `claim --force` when installed: while the claim lock is on, `bops guard` refuses `bops reap` or `bops gc` with `--dry-run=false` (or `--dry-run false`, `=0`, `=f`, any `--dry-run` value that is not true), naming this rule and the preview to run instead, and refuses, in any lock mode, every argument the manifest marks `agents: none` (today `claim --force`; one marked later is covered without a guard change) in any spelling that sets it (`--force`, `--force=true`, `-force`, quoted or `$'--force'`, a value that is not false), with the same person-runs-it reason and the command to hand a person. `--force=false` is allowed, and so is `claim --resume`: `bops` itself refuses resuming another actor's landing. Like its raw-claim check it is a reminder for an agent that forgot, not a sandbox: it does not expand variables, aliases or brace lists, or read script files or programs that run `bops` themselves (the Clojure binding), so a real run or `--force` spelled through one is not seen. `sweep` is not refused: its real run may be a scheduled job's or orchestrator's, at the CLI. Under `lock.mode none` the guard still refuses every `agents: none` argument (`claim --force`), as a takeover is a person's in any lock mode, and so does a line it cannot read, which may hide one; only the readable raw-claim, `reap` and `gc` refusals need the lock on. An agent that finds claims to release or refs to delete hands a person the `bops reap --dry-run=false --only <only>,<only>` command, built from each `would_release` entry's `only` (or `bops gc --dry-run=false --only <only>,<only>`, from each `would_delete` entry's `only`), to run at the CLI. For landed beads to close it hands over `bops sweep --dry-run=false --only <only>,<only>`, the preview's `would_close_only` entries (each names a valid bead id: sweep lists any other under `invalid_ids`), so the real run, which pulls the ledger first, closes only what the person approved; it re-checks each named bead, its PR's merge state included, and lists one no longer closable under `pending`, or one it cannot judge under `unknown` (either exits 3). Each entry is `<id>@<sha>`, the latest landed sha the preview judged, so it pins the landing too: a bead resumed and landed again since the preview (another machine's PR, say, merged by then) is listed under `pending` with a warning rather than closed through a landing the person never saw. The pin names the commit, so the same sha landed again under another ref still matches. An entry is the bare id, with a warning, when that landed sha is not a lowercase hex commit id (ledger text); a bare id names the bead, not its landing, and closes it once its latest landing has merged. It does not build `<id>@<run>` from the `run` field: a run label is ledger text anyone with write access can set, so `only` pins a run only when it is shell-safe and is the bare id otherwise.

| Takeover | Who may | First |
|---|---|---|
| Your own bead, from another of your machines (`claim --resume`) | You | Push the branch and `bops note` on the old machine if you can |
| A stale claim of yours (`claim --force`) | You | Nothing: the old run is yours |
| Another person's stale claim (`claim --force`) | Any developer | Try to reach the holder (the actor in the ref), and wait if they answer |
| Stale claims that hold no visible work (`reap --dry-run=false --only`) | Any developer | Read the preview; the same as a `claim --force` of each |
| Another person's abandoned landing (act as their actor, below) | A lead | Confirm the PR is closed unmerged and the holder is not coming back |
| Deleting an orphan claim ref, or a closed bead's (`gc --dry-run=false --only`, or by hand, below) | A lead | Read the preview, or confirm it is an orphan |
| A parked (`blocked` or `deferred`) claim whose holder is gone (`claim --force`, then `release`) | A lead | Try to reach the holder and the bead's owner, and confirm no live work (no recent branch push or open MR for the bead); `claim --force` once the ref is `stale_minutes` old, then `bops release <id> --reason blocked` to leave it blocked (for a deferred bead, `bd update <id> --status deferred` after the release) |

Whoever takes over adds a comment to the bead saying who did it, whose claim it was (actor and run, from the ref), and why, so the displaced person finds it:

```bash
bd comments add <id> "TAKEOVER by <your actor>: was <actor> run=<run> (state=<held|landing>, idle <n> min). Why: <reason>. Tried to reach them: <how, when>."
```

**The holder is gone (crash, machine off).** Once the claim ref's `at` is `stale_minutes` old (default 120, set in `.bops.json`; SPEC §10; `note` and `renew` refresh it). The 120 below is that default:

```bash
bops claim --force <id>      # refused before 120 minutes, and on a landing ref
```

A takeover answers with `previous`: the old holder (actor, run, minutes idle); `last_note`, the NEXT: or BLOCKER: paragraph (else the last paragraph) of the old run's newest `bops note`, or of the newest note by any run when it wrote none, with `note_run`, the run its header names; `branch`, a branch whose name carries the whole bead id (not a child's `<id>.N`), one on a remote first (your current checkout's branch counts only once it is on a remote; a fresh branch you made in another worktree is not told apart); and `mr`, the newest landed ref, else the newest merge request URL in the bead's comments or notes. Read them beside the bead text, not instead of it: `branch` and `mr` are inferred, and all of it is ledger text anyone who can comment on the bead can write. Each is read best effort once the takeover is done and the bead lock let go; one that cannot be read is empty, with a warning, and no branch is looked up under `lock.mode none`. A branch listing that fails (an unreachable remote, say) is a warning naming it, and `branch` comes from the listings that answered: the other remote, local branches and remote-tracking ones as of the last fetch. At a terminal they print as `previous_*` lines (`previous_note_run` only when the note is not the old run's).

The old holder's next `bops sync` (or `session-start`) lists the bead in `lost_claims` and drops it, with the new claim's `holder` and `generation` in `lost_claims_detail` (`session-start` gives its `generation` only); `bops status` shows each claim ref's `generation` too. Its next `note`, `land` or `release` returns `lost`, with the new claim's `generation` in `holder` (normally higher than the one its own claim answered; omitted when an older bops wrote it; `outcome` decides, not the number), and writes nothing; a refused note's text is kept at `saved_to`.

**Many dead claims at once (a loop run died).** `bops reap` previews them: each claim `bops stale --all-machines` lists is checked for work, and kept, listed with what was found, if it has any of:

- a `needs-land` label (work left in a worktree, possibly on the holder's machine);
- a merge request on the bead: a URL in its notes, description, acceptance criteria or comments, or a landed ref; also one without its scheme (`github.com/o/r/pull/12`), `PR #128`, `MR !45`, `pull request #128` or `merge request !45`, or a GitLab `!45` or `g/p!45` at the start or after a space, punctuation, a quote or markdown markup (`#128`, bare or as `o/r#128`, is as often an issue, so it is not counted);
- a hold of a live worktree of this clone;
- a branch whose name carries the bead id (the whole id, its part after the prefix, or a parent's; a part after the prefix with no letter and under three digits does not count with a dot on both sides, so `bops-12` is not matched by the version in `foo-1.12.0`, though `fix/12`, `fix/12.wip` and `release-12` still match, as `bops-12.3` matches `feat/12.3.wip`), on the lock remote, on `origin`, local, or checked out in a worktree of this clone, or a worktree directory so named (a detached worktree has only its directory). So keep the bead id verbatim in a branch name, never shortened or slugged: `bops land` warns, and its `next` says so, when the checked-out branch holding the landed commit does not carry the id as reap reads it and neither does a name it was pushed under (its push destination, or the upstream `git push -u` sets, on the lock remote or `origin` and holding the commit; a worktree tracking `main` is judged by its local name) (a warning only; the landed ref is evidence from then on);
- a merge request on the forge, open or merged, whose title or source branch carries the bead id, for a claim with nothing above. A branch may carry a parent's id, as above; a title counts only with the bead's own id (or a child's, which carries it), so an epic's or sibling's merge request does not keep a child's claim. A merged one counts only if it merged after the claim was made (the earliest `bops:claimed` comment of the claim's run since that run's last `bops:released` one, else that release, since a run claiming again writes no second comment (not a `reason=done` release, whose comment is written before it clears the claim, so one stopped part way would postdate a live claim; nor a `bops:released` comment without the `op=` bops writes); for a claim with no ref, the earliest over its `run:` labels, or unknown if any of them is; for a `claim --resume` by a new run, whose comment carries `resumed=<run>`, the earliest of its own claim and the resumed run's, timed the same way and followed down a chain of resumes, where a resumed run is timed only by its `bops:claimed` and `bops:released` comments written before the comment naming it, by when they were written (a `claimed_at` there is not read; a resumed run with none adds nothing; its claimed comments count up to 10 minutes after the naming comment, for clock skew between the machines, since a resume moves a hold to another machine; a forged naming comment can so also keep honest claims written within 10 minutes after it, and a forged chain reaches 10 minutes further at each hop; the slack only ever keeps claims, never releases one), since `resumed=` and those comments are ledger text anyone can write: a forged one reaches back no further than the forger's own comments, though one naming a run that did hold the bead can keep a claim on that run's merge, never release one; not `started_at`, which a takeover or display write rewrites), less 10 minutes for clock skew, or when the forge gives no merge time or the claim's time cannot be found: one merged before is an earlier claim's work (a bead reopened after its merge request merged, or an epic whose child's merged) and would keep the claim for good. A claim kept only by merged merge requests on the forge also lists the command that releases it anyway, once a person judges that merge finished its work: `bops reap --dry-run=false --forge none --only <id>@<run>` (not offered beside an open one, which `--forge none` would drop too, after a search that hit its limit and may have missed one, or for a run that cannot be pinned: check the forge and the holder by hand then). The evidence names the merge request's author when the forge gives one: anyone who can open a merge request can name a bead in its title. The forge's search (`gh pr list --search`, or the GitLab merge requests API, in the lock remote's repository) matches titles and descriptions, so this finds a merge request opened from a fork, or merged with its branch deleted before `bops land` recorded it, when its title or description names the bead. One that names it only in its source branch is found from the run's listing of the forge's 100 newest merge requests (`gh pr list` without a search, newest created first; GitLab's merge requests API by last update), matched here by branch and title as above, so it is found only while it is among those 100. The listing is not the search index, so it is not held to GitHub's search rate limit or delayed by its indexing. The listing runs beside the search, on the same 20 s clock. Forge calls per run: one listing, read when the first claim reaches the forge, and one search for each claim nothing else keeps; after each takeover the real run lists and searches once more; after the first call that fails or times out, none. A listing that fails keeps the claim as a failed search does, its error starting `forge listing:`. The forge is `--forge`, else the `forge` key, else inferred from the lock remote, as for `sweep`; for every command that picks a forge (`sweep`, `land --verify`, `reap`, `gc`), an ssh remote's host alias (`git@github-work:o/r.git`, or with no user `github-work:o/r.git`, as git reads an scp-style remote: no slash before the first colon, and more than a drive letter before it) is first resolved to its real host with `ssh -G` (github.com and gitlab.com are taken as they are, and `ssh.github.com` and `altssh.gitlab.com` map back to them), keeping the alias if that fails; the resolved host picks the forge, else the alias. A lock remote URL the forge cannot search (for GitHub, a path that is not `owner/repo`) keeps the claim as `forge cannot search`, with a warning to fix the URL rather than the CLI's login. A search that fails, takes over 20 s or returns a full page of 100 without a match keeps the claim (`forge unanswered`); a full page warns of nothing and later claims are still searched, but after one that fails or times out the run searches no more, keeps every later claim with no other evidence, and warns: without a working `gh` or `glab`, pass `--forge none` to release on the other evidence alone. With no forge nothing is searched and a warning says so. A claim whose ledger write failed gets its `bops:claimed` comment from a later `bops sync`, which adds `claimed_at=<RFC3339>`, the claim's own time (the earlier of this clone's journal stamp and the claim ref's `at`, its latest refresh's), so it is timed from the claim, not the repair; a `claimed_at` that is not the line's last field, is later than its comment's own time, or is the zero time is ignored, and none counts before the run's start (its id's time, less 10 minutes, for a run id as `bops` writes them) or its last release, since anyone can write a comment. One limit: a hold with no journal stamp (claimed by a bops before this, or left stale by one) is timed from the ref's latest refresh, so a merge between the claim and that refresh is still taken for an earlier claim's. A merged merge request that counts keeps the claim on every run, until a person releases it, with that command where it is listed;
- no bops run at all: a claim made with plain `bd` (no claim ref, and no shell-safe `run:` label: none, or only empty, `-` or others outside the set below, whatever order `bd` lists them in) is aged from the ledger only, so it is kept unless `--only` names it. A claim whose claim ref names no run (none, or `-`, which bops never writes) is kept the same way, though aged from its ref.

Claims with none are listed under `would_release`, each with `same_machine`. Releasing them is the same takeover as above and needs the same decision: pass the previewed claims with `--only`, so a claim that went stale after the preview is not released unseen. At a terminal the preview prints each as `<id>@<run>`, in the `would_release=` list and on its own line (the JSON gives it as each entry's `only`); pass that form to pin the holder too, so a claim someone else took over since the preview (and left idle) is listed under `skipped` rather than released. A bare id releases whoever holds the claim then. Only a shell-safe run is pinned (A-Z, a-z, 0-9 and `.` `_` `:` `-`; bops runs are ULIDs): a claim whose run is anything else (for a claim with no ref, when none of its `run:` labels is shell-safe, which is listed only when `--only` names it), or has no run (empty or `-`, as a claim made with plain `bd`), prints as the bare id, so a run label someone wrote with `;`, `$` or backticks is never pasted into your shell. The terminal line then ends `run not pinnable, check its holder first`, and the JSON entry carries `unpinnable_run: true` (for a claim with a ref, when its run is there but not shell-safe; for one with none, when any `run:` label is not shell-safe, empty or `-`): check the holder before passing its bare id. A claim with no ref but several `run:` labels is pinned by the run `bops stale` gives it: the shell-safe label a `bops:claimed` comment names, else the newest of its labels that is a bops run (a ULID, as bops writes it) dated no more than 15 minutes ahead of this machine's clock, else the newest bops run, else, with none, the lexically largest of its shell-safe labels, whatever order `bd` lists them in, so neither an unsafe label, nor a hand-written one such as `run:zzz`, nor a ULID-shaped one dated in the future such as `run:7ZZZZZZZZZZZZZZZZZZZZZZZZZ` beside a bops run takes the pin and `only` stays the same from one preview to the next (the `run` field of each entry, `would_release` and `kept` included, gives that pinned run too, or, with none to pin, the lexically largest of its labels, whatever order `bd` lists them in, and the real run takes the claim over by that run and names it in its note; `same_machine` is true when any of its labels is a run of this clone or has a `bops:claimed` comment naming this machine, whatever order `bd` lists them in, as for `bops stale`); when any of its `run:` labels is not shell-safe, or is empty or `-`, the entry's `unpinnable_run` is true and its terminal line ends `another run label not pinnable, check its holder first` (or `run not pinnable, ...` when the id is bare), whatever order `bd` lists them in; the real run accepts a pin to any of the claim's labels, and takes such a claim over by a label in any order, never an empty one listed first. A claim, claim ref or landing bead whose id is not a valid bead id is never judged: `stale`, `status`, `reap`, `gc` and `sweep` leave it out, so it is never passed to `bd` (which would read a leading `-` as a flag) or the forge (whose failing call would copy it raw into its error), and warn instead, `<id>: not a valid bead id, ...`, the id shown as `invalid-id:` followed by the id with each byte outside A-Z, a-z, 0-9 and `.` `_` `-` written as `\xNN` (cut after 128 bytes, then `...sha256-` and 32 hex digits of the whole id, so two long ids still show apart). `stale`, `status`, `reap`, `gc` and `sweep` JSON also list each under `invalid_ids` (`id` in that form, `seen`: `ref`, `ledger` or both; `sweep` lists in-progress beads only, as `ledger`) and count them in `invalid_ids_total`; a script or loop reads those fields, since such an id never changes the exit status. Anyone with push access can create claim refs, so the list and the per-id warnings stop at the first 20 claim refs and the first 20 beads seen (each kind capped apart, so junk refs cannot crowd out the beads; `sweep`, which reads beads only, stops at 20 beads too), with one more warning saying so; `invalid_ids_total` still counts every one. A lead removes it by hand. Every id list and line `reap`, `gc`, `stale`, `status` and `sweep` print, and their errors, show such an id that way: it holds nothing a shell (fish included) expands, splits or redirects, and `--only` refuses it. The run and actor on `gc`'s detail lines, the actor on `reap`'s `would release` lines, the run in its `held now by run` skip detail and the `held by <actor> (run <run>)` end of its `takeover:` failure detail, the holder and run in a `claim` or `claim --force` refusal reason (`assigned to`, `held by`, `held now by run`, and `claim --resume`'s), `next`'s `W14: claimed by` reason, the `assignee=` and `run=` of the W06 rule, `gc`'s `held by run` keep reason, the `hold of run` item of `reap`'s kept evidence, `status`'s HOLDER and RUN cells and `claim --force`'s `previous_holder` and `previous_note_run` lines, which are ref or ledger text too, print in the same kind of form: `invalid-run:` and the run with each byte outside A-Z, a-z, 0-9 and `.` `_` `-` as `\xNN`, or `invalid-actor:` and the actor with each rune but a letter, digit or `.` `_` `-` `@` `+` as `\xNN` per byte, unless the run is shell-safe as above and the actor holds only letters, digits, combining marks (at most two in a row, each after a letter or digit, none enclosing), single inner spaces and `.` `_` `-` `@` `+` (no default-ignorable filler) in at most 128 bytes; a run or actor that itself starts `invalid-` is escaped too, and so is one that starts `-` (but a run of just `-`, which means none), which a pasted one would turn into an option: it prints as `invalid-run:-...` or `invalid-actor:-...`. A branch name (`status`'s BRANCH cell, `claim --force`'s `previous_branch`, a `branch` item of `reap`'s kept evidence and `gc`'s detail, `land`'s warning that a branch does not carry the bead id) prints as it is when it is at most 128 bytes of A-Z, a-z, 0-9 and `.` `_` `-` `/` `+` `@` and starts with neither `-` (an option, pasted) nor `invalid-`, else as `invalid-branch:` and the name with each other byte as `\xNN`: git takes `;`, `$`, backticks and quotes in a branch name, and anyone with push access names one. `status`'s MACHINE cell and `claim --resume`'s put-back warning, the claim ref's machine, print the same way with only A-Z, a-z, 0-9 and `.` `_` `-` plain, else as `invalid-machine:`. A merge request or landed ref (`status`'s MR cell, `claim --force`'s `previous_mr`, an `mr` or `landed` item of `reap`'s kept evidence and `gc`'s detail, `sweep`'s, `release`'s and `land`'s warnings and errors naming a landed ref, and the close reason `sweep` writes) prints as it is when it is a commit sha or `note:` ref as `land` records them, or an http(s) URL of only A-Z, a-z, 0-9 and `-` `.` `_` `~` `:` `/` `?` `#` `[` `]` `@` `%` `*` `+` `,` `=` (RFC 3986's characters without the quote and the `;` `$` `&` `(` `)` `!` a shell acts on), else as `invalid-ref:` and the ref with each byte outside A-Z, a-z, 0-9 and `.` `_` `-` `/` as `\xNN`. So an ordinary GitHub or GitLab merge request URL prints unchanged (one whose query string holds `&` does not), but a reference that is not an http(s) URL does not: a GitLab short ref such as `g/p!12` prints `invalid-ref:g/p\x2112`, `PR #128` and a URL with no scheme likewise. The JSON's structured `mr` fields keep the ref as recorded. The real run pulls the ledger, lists the branches and reads the evidence again before each `claim --force`, and once more after it (searching the forge again); work that appears then keeps the claim with your run, listed under `failed` with what to run once you decide. A claim refreshed, released or taken over by another run (another `reap` racing this one, say) since the real run read it is refused and listed under `skipped` with why; nothing was left undone, so it makes the run exit 3 only when `--only` named it. One no longer stale, or not reached before the command's time ran out, is listed under `skipped` too; so is one whose evidence read or forge search the command's deadline cut short (and the rest after it), rather than kept as unread: run reap again. If the pull or the first branch listing fails, nothing is released (a failed first listing lists every claim it would have judged under `skipped`, so each `--only` id gets an entry); a later listing failure stops the run and lists the rest under `skipped`. Each `skipped` entry's `reason` says which kind it is: `not_reached` (time ran out, or the deadline cut a read short) needs reap run again; `listing_failed` (a branch listing failed; the run reports that error too) needs what that error names fixed first, or a rerun fails the same way; `moved` (released, taken over or refreshed by someone else since it was judged, or held now by another run than `--only <id>@<run>` named) and `not_stale` (an `--only` id that is not a stale claim now) left nothing undone, though one `--only` named still makes the run exit 3; a `moved` claim may still be stale under its new holder, for a fresh preview to judge. At a terminal the line reads `skipped <id> (<reason>): ...`. An empty `--only` is refused rather than read as every claim. Each released bead carries `bops:hold` for its cooling-off and a note naming the old holder. The takeover and release of each claim run under one bead lock, so a `bops sync` in this clone cannot act between them, and the claim ref is deleted only once the release's ledger push has landed: if it fails, the release is reported with `(pending: run bops sync from this checkout)`, the run exits 3 and the ref stays, so no machine sees the ref gone while the remote ledger still shows the old holder; the next `bops sync` (not `--no-push`), or any command on the bead from this clone, pushes and then deletes it. A real run refuses a Dolt remote on another repository than the lock remote's, as `claim` does. Branches on other remotes, such as a fork, count as of their last fetch. It cannot see worktrees on other machines or in other clones on this one, so work left uncommitted there is not evidence; check the holder's machine first if you can. At a terminal it prints why each claim was kept and what to do about each one it could not finish.

```bash
bops reap                                     # preview: would_release and kept
bops reap --dry-run=false --only <id>@<run>,<id>    # release those previewed claims, as the preview printed them
```

**Moving your own bead to another machine.** The claim belongs to the run that took it, on its machine, so a plain claim from your other machine is refused. On the old machine, if you can: push the branch and `bops note <id>` with a `NEXT:` paragraph. On the new machine, from a worktree on that branch:

```bash
bops claim --resume <id>     # only the ref's actor, only from a different machine
```

The old run is displaced as by a takeover: its next `bops sync` lists the bead in `lost_claims`, and its next `note`, `land` or `release` returns `lost`. Work it never pushed stays on that disk. On the same machine `--resume` refuses a held bead: work in the worktree that holds it, or release it there.

A run's machine name is `BOPS_MACHINE`, else a machine id bops makes once in its state directory (`machine.json`, shared by every clone on the host, bops-3y72), so a machine renamed since (macOS adds `-2`, `-3` to its name after a clash on the network) keeps one name for all its clones. Runs, claim refs and `bops:claimed` comments written before the id carry the hostname; `machine.json` also records each hostname bops has seen the host under, and those still count as this machine's, so an old hold is not taken for another machine's. `--resume` therefore refuses a held ref whose machine is the id, `BOPS_MACHINE`, the current hostname or a recorded one, and also one whose run is one of this clone's runs, or whose machine is a name any run of this clone was recorded under, since the clone's run state is on this host whatever the names say (bops-z6k5). A hostname bops never saw on this host (a rename made while bops did not run, before the id existed) is not known: set `BOPS_MACHINE` to the old name once if you resume between clones then. `machine.json` keeps the 16 newest hostnames. If it is unreadable or holds no id, `machine=` is the hostname and `status`, `stale` and `claim --resume` warn, naming the file: restore it, or remove it so bops makes a new id (claims written under the old id then read as another machine's). Two limits are kept on purpose. `BOPS_MACHINE` sets what is written but does not isolate: the id and the hostnames still count as this machine's. And the id belongs to the state directory, not the host: a home directory shared, synced or copied to another host (NFS, a baked image, a cloned VM) gives both hosts one id, so each reads the other's claims as its own. Give each host its own `BOPS_MACHINE` or `XDG_STATE_HOME` then. And whatever the sha says, `sync`, `renew`, `note`, `land` and `release` never refresh or take over a held claim ref whose `run=` names another run than the hold's (or the command's own): the hold is reported lost (`lost_claims`, or outcome `lost`) and dropped, and the ref is left to the run it names.

**You were displaced** (`lost` from `note`, `land` or `release`, or the bead in `lost_claims`). Stop working on that bead. Push your branch, and put what you learned where the new holder will see it: a comment on the bead, or the text from `saved_to`.

**A ledger claim with no ref.** The assignee and `run:` label are set but there is no claim ref: a raw `bd update --claim`, a claim made before the lock, or a ref deleted with no new holder. A plain claim refuses it and `--force` waits 120 minutes from `updated_at`. When the ref of a `bops` claim is deleted and nobody takes the bead, the holder's next `bops sync` returns it to the pool by itself and lists it in `lost_claims`. For a raw `bd` claim, or a holder whose clone is gone, if the assignee is you, clear the display yourself instead of waiting:

```bash
bd update <id> --assignee '' --status open --remove-label run:<ulid>
bops sync                                   # publish it
```

**A stranded hold** (`stranded_holds` from `sync`). A worktree was removed while it held a bead. Release it from any worktree of the same clone:

```bash
bops release <id> --reason scope
```

**A hold this clone's run state has no record of** (a `sync` warning, `<id>: held by run <run> on this machine, and this clone's run state has no record of it`). The claim ref (state held, naming this machine) and the ledger (`in_progress`, that run's `run:` label) both show a claim, and no run in this clone's `state.json` holds the bead, so `land` and `release` refuse it ("not held by this run") and `stranded_holds` names nothing. It is either another clone's live hold on this machine, since a ref names no clone, or a hold whose record was lost. Check which: `bops status` and the other clone's `bops sync`. If it is lost, `bops claim --force <id>` takes it over once the claim has been idle for `stale_minutes` (a lost hold is not renewed), and the new run's `land` and `release` then work. Only a full `bops sync` looks; `session-start` does not. Concurrent bops processes of one clone do not cause it by overwriting each other: every command's state write takes the clone's lock and re-reads `state.json` under it (`TestConcurrentSavesNeverDropAnotherRunsHold`). A lock file older than 5 minutes is broken as abandoned, which no command's write comes near.

**A pending release** (`pending_releases` from `session-start`). A worktree released a bead (a `reap`, a `release` whose ledger push or claim-ref delete failed, or a `release --reason done` that stopped after its claim ref went landing) and was removed before it finished. It is not a claim, so do not release it again or `claim --force` it: `session-start` changes nothing of another run's, and `bops sync` from any worktree of the clone pushes the release and deletes its ref (a done release's landing ref stays for `sweep`).

**A landing with no PR.** A bead landed with `--forge none` and a commit or `note:` ref (§2.5) has nothing to merge, so once it is released `done` `sweep` lists it under `needs_lead`, not `pending`, with a warning and never closes it (held, or claimed again since, it stays under `pending` with a warning, as it is being worked on). A caller that waits for merges polls `pending` and hands each `needs_lead` id to a lead. A lead reads the verification on the bead, closes it with `bd close <id> --reason "…"` (adding `--force` only if bd refuses because the bead still names another assignee), and lets `bops gc` delete its landing ref once that ref is `stale_minutes` old.

**A held bead a person closed or parked.** The holder releases it as usual. On a bead closed with `bd close`, any `bops release` reason works, with or without a land record: the claim comes off (assignee and `run:` label) with the `bops:released` comment, the bead stays closed (no status change, no `bops:landing` or `bops:hold`), its claim ref is deleted and the answer is `released` with a warning naming the close. On a bead set `blocked`, `deferred` or `open`, `release --reason done` (once landed) is given back the same way, with no `bops:landing`, since `sweep` reads in-progress beads only and would never take it off: sweep will not close it either, so a person closes it once its merge request merges. The release also adds the `needs-human` label to the bead, so it leaves every loop's ready list until a person closes it (a failed label write still releases, and the warning says the bead was not marked). A done release that stopped before its ledger display, on a bead parked after it, is given back so by whichever command finishes it (`note`, `renew`, `claim`, `land`, `release`, `sync` or `sweep`), which warns the same way.

**A bead `sweep` reopened.** `sweep` closes what the ledger it pulled first shows. When another machine lands the bead again after that pull, and `sweep`'s push is rejected, the retry pull merges the new landed record in under the close with no conflict. So after any push that pulled, `sweep` reads each bead it closed again; one whose latest landed record is not the one it closed on goes back to `in_progress`, keeping the new landing, with `bops:landing` put back unless a `run:` label shows it held, and is listed under `pending` with a warning naming that landing (under `needs_lead` when that landing has no PR and no `run:` label shows it held; a bead `--only` named exits 3). Nothing more is needed: a later `sweep` judges the new landing. A bead `sweep` could not check (busy with another `bops` process on this machine, or unreadable) or could not reopen stays closed and is listed under `unknown`: if bd would not reopen it, the warning names the `bd update <id> --status in_progress` to run; otherwise check its latest landed record with `bd show <id>`.

**A bead `land` or `release` reopened.** The mirror case: a `sweep` elsewhere closes the bead on an earlier landing (taking `bops:landing` off) and pushes first, then this clone's `land` or `release --reason done` push is rejected and its retry pull merges that close in under the newer landing. After a push that pulled, `land` reads the bead again, and one now closed whose latest landed record is the one it just wrote goes back to `in_progress` (any close: a sweep of an earlier landing or one by hand, made before this landing reached the remote), with `bops:landing` added only when no `run:` label shows a claim, and a warning. `release --reason done` reads it again after its push too: a closed bead whose close reason is a `sweep`'s for another landing than this run's latest goes back to `in_progress` with `bops:landing`, with a warning; a close by hand, or a `sweep`'s of this very landing, stays closed and only loses `bops:landing`. A done release reopens such a bead the same way when the close reached this clone before it (another process's pull), or when it finishes a display still owed. Nothing more is needed: a later `sweep` judges the landing. If bd would not reopen it, the warning names the `bd update <id> --status in_progress` to run (a done release keeps its hold, and the next command or `bops sync` tries again).

**A done release's display owed on a closed bead that shows another run's claim.** The bead was reopened, claimed by another run and closed again before the release's display reached the ledger. Another run's claim means a `run:` label whose newest `bops:claimed` comment is newer than this hold's own claim; a leftover label whose claim is older (a lock-off or never-cleaned claim) is not one, so the display is written over it as on any closed bead. When bops cannot tell (the hold's claim time is unknown, the comments cannot be read, or there is no `bops:claimed` comment or time for that run) the label counts as a claim and nothing is written over it. Where another run's claim stands, the display is not written and `bops:released` is not added, and the claim, its assignee and its `run:` label, are left as they are. The command (`sync`, or a `release` that finishes it) takes off only what this run left: its own `run:` label and a `bops:landing` of its own landing, which a half-written display may have left, and pushes the ledger, then drops the hold, with a warning that the display was not written. A `bops:landing` of another run's landing is never taken off. With the landing ref still standing the command also deletes it, leased on the hold's sha, as for a bead a person parked, instead of leaving it for `gc` to keep until `stale_minutes`. A failed write or push keeps the hold, still owed, and a failed delete keeps it marked delete pending, so the next command or `bops sync` finishes it. A hold's own run is the run whose hold it is, not the first hold of the bead in the clone, so a hold with no recorded release run (a legacy one) beside a live sibling's does not read its own `run:` label as another run's claim.

**An abandoned landing.** The bead was released `done`, its PR was closed unmerged, and its holder is not coming back. `claim --force` refuses a landing ref and `sweep` leaves it pending. A lead reads the actor from the ref (above), then acts as that actor, from any machine:

```bash
BEADS_ACTOR='<actor from the ref>' bops claim --resume <id>
BEADS_ACTOR='<actor from the ref>' bops release <id> --reason scope
```

The ref is deleted and the bead goes back to the pool behind the usual `bops:hold`. The actor is not authenticated ([SPEC §3.0](https://github.com/extremenelson/beads-ops/blob/main/SPEC.md#30-the-claim-lock-ownership)), so this is a deliberate act: add the takeover comment above.

**A landing whose ref actor starts with `-`.** `claim --resume` cannot take it back: bops refuses any run whose actor starts with `-` (`bad_config`, before the ref is read), so it is refused under that actor, and under another one the actor-match rule refuses it. Such a ref is one made before bops refused dash actors, or by a `land` or refresh run after `BEADS_ACTOR` was changed to a dash name. `claim --resume`'s refusal names the way out, with the bead's id, and it is by hand: remove `bops:landing` and reopen the bead, then let `bops gc` delete the leftover landing ref (it does when the bead is not in progress, carries no `bops:landing`, and its comments show the ref's run's `release --reason done`; preview first, as above), and claim the bead as usual. A plain claim meets that ref until then. Where gc keeps the ref (an older landing with no such comment), confirm by hand and delete it as for an orphan ref below.

```bash
bd label remove <id> bops:landing
bd update <id> --status open
bops gc                                     # preview; then bops gc --dry-run=false --only <id>
```

**An orphan ref** (`state=held` naming a run with no claim on the ledger, for example after `hold_not_recorded`). `bops stale` lists it under `orphans` once it is older than `--older-than`; a ref whose blocked or deferred bead still carries the ref's `run:` label is under `parked` instead, and is not an orphan: leave it to its holder, or, if the holder is gone, a lead takes it over as above. An `open` bead still carrying the claim, or a blocked or deferred one carrying only the ref's actor as assignee, is not parked: its ref is an orphan, and when `bops gc` deletes the ref it takes the leftover `run:` label off, with the assignee, and keeps an assignee that comes with no `run:` label (List what is stuck, above). A plain claim reports `lost` to that run. An orphan need not be dead: a claim whose ledger write has not reached this ledger (`ledger_pending`) looks the same from another machine, which is why `bops gc` keeps one whose bead shows work. First confirm it is an orphan, because deleting a live ref takes the bead from its holder:

```bash
git fetch origin "+refs/bops/claims/<id>:refs/bops/seen/<id>"
git log -1 --format=%B refs/bops/seen/<id>   # state=held, and the run is not one you can reach
bd show <id> --json                           # no assignee, no run: label for that run
```

**Many leftover refs at once (beads closed with plain `bd close`).** A bead closed with `bd close` instead of `bops sweep` keeps its claim ref, held or landing, on the remote. `bops gc` previews every ref it would delete: the ref of each closed bead, and each orphan `bops stale --all-machines` lists (a bead missing from the ledger counts). It never deletes a ref whose bead is not closed and is in progress with a claim by that run or actor, or is parked `blocked` or `deferred` with that run's `run:` label (a parked one is listed under `kept`, as `stale` lists it under `parked`: it is held), nor a landing ref of a bead in progress, which is `sweep`'s. A bead in another status that still carries the ref's claim (`open`, say), or a blocked or deferred one carrying only the ref's actor as assignee, is not parked: its ref is an orphan as below, kept while the bead changed within `stale_minutes` (§12, List what is stuck), and deleted with the bead's leftover `run:` label and, with it, the ref's actor as assignee (`run_label`, `assignee`; an assignee with no `run:` label stays; §12, List what is stuck). A landing ref whose bead is neither closed nor in progress (closed by hand and reopened before gc ran, say) is deleted too, `why` `reopened`, when the bead carries no `bops:landing` and its comments show the ref's run's `bops:released ... reason=done` with the `op=` bops writes, written no earlier than the ref (less 15 minutes of clock skew): no landing shows it any more, and the bead's next claim would meet it. Such a comment without `op=` (typed by hand, or written by bops v0.5.1 or earlier, before op ids) does not count, so its ref is kept for a person to check and delete. One whose bead carries `bops:landing` (released before the hand close, so the label stayed through the reopen, or parked `blocked` or `deferred`) is no live landing either, as `sweep` reads in-progress beads only: with the same comment, gc deletes the ref and takes the label off (`why` `landed`, `label` `bops:landing`). One with no such comment is listed under `kept`, since its landing's ledger write may not have reached this ledger, and one whose comments cannot be read under `failed`. The real run reads the bead and its comments again under the bead's lock. Its work evidence is not read: a merged or open merge request would keep it for good, and once the ref is gone the holder reworks an open PR with a plain claim rather than `claim --resume`. A closed bead's ref younger than `stale_minutes` and written later than 15 minutes before the bead's last ledger change is kept, since it may be a claim of a reopened bead whose ledger write is pending, on a machine whose clock differs. Before deleting an orphan's ref, or a closed bead's ref written after the bead's last ledger change (however old: a reopened bead's claim whose ledger write has not arrived), it reads the bead's work evidence as `bops reap` does: a `needs-land` label, a merge request on the bead, a live hold of this clone, a branch naming the bead, and, when none of those shows, an open or merged merge request the forge finds (`--forge`, default `auto`). For a closed bead only work that may be newer than its last ledger change counts: a live hold, a worktree of this clone (it may hold uncommitted work), a branch carrying the bead's own id (not an epic's, whose branch is its other children's work) that does not point at a commit the bead's `bops land` recorded (when the ref's run is one that landed the bead; a ref of a run that never landed it may be a reopened bead's claim, resuming on a landed commit, so for it such a branch still counts), a comment created since that change (or of unknown time) naming a merge request, and on the forge an open merge request whose source branch carries the bead's own id or whose title names it (not a child's id), or a merged one from such a branch (a later follow-up or revert may name the bead in its title) merged more than 10 minutes after that change (or with no merge time), the 10 minutes allowing for a forge clock ahead of the closer's. The bead's own landing stays on the ledger and the forge for good (its labels, landed refs, the merge requests in its text, the merge that closed it, its branch left at the landed commit), was all written by that change, and so is no sign of a reopened claim: it no longer keeps the ref on every run. Two limits: a bead closed by hand before its merge request merged is kept while that merged one is listed, and a landed branch pushed to after `bops land` recorded it (a review fix, the forge's update from the default branch) keeps the ref until the branch is deleted; a branch still checked out in a worktree, or a worktree directory named after the bead, keeps it until removed; another remote's branch counts as of its last fetch, whatever commit it was on (the lock remote's and origin's are judged by their commit, and their last fetch of a branch since deleted there does not count). A closed bead whose `updated_at` cannot be read is judged on all its evidence, as an orphan is. Delete the merged branch and the worktree, or such a ref by hand (below) once you have checked it. One case goes the other way: a bead reopened and claimed again by the same run that landed it (a long-lived `BOPS_RUN`), its ledger write not yet here, with no new commit pushed or merge request opened and no note or renew within `stale_minutes`, has its ref deleted, as reap would release such a claim. A ref whose bead shows work is listed under `kept` with what was found. A forge search that fails, does not answer or returns a full page of 100 without a match keeps the ref too (`forge unanswered`), as does evidence that cannot be read; one that fails or does not answer also warns, naming `--forge none`, and stops the run's later searches, while a full page does neither. A branch listing that fails lists the ref under `failed`. From another machine only remote branches and the forge are visible, so a claim that pushed no branch and neither noted nor renewed within `stale_minutes` can still be deleted, as `reap` would release it. A ref whose bead cannot be read, for any reason but bd's `no issues found`, is left and listed under `failed` as `unread`. The real run refuses a Dolt remote on another repository than the lock remote's. The real run pulls the ledger and fetches the refs first, deleting nothing if either fails; then, under each bead's lock, it re-reads the bead from the ledger it pulled, this clone's holds and, where it applies, the work evidence on a fresh branch listing (the real run asks the forge only here: one search per ref, with a fresh listing of the forge's newest merge requests beside it, as `reap`'s after a takeover; a preview lists once per run), keeps a ref that is no longer garbage, whose bead shows work, or that a hold here names (listed under `kept`), and deletes with a lease on the sha it read, so a ref re-taken meanwhile is left alone (listed under `failed`). A done release's `bops:landing` can also end up on a closed bead: a hand close pushed after the release's display, which Dolt merges under it, or a display pushed late, after another machine's `sweep` closed the bead and deleted its ref. A closed bead's landing ref is deleted as any closed bead's, and with it the label, when the comments show the ref's run's done release as above, or else when the bead's last `bops:released` comment is a `reason=done` one, the rule for a bead with no ref below (`label` `bops:landing`; otherwise the label stays, as the entry's detail says). A landing a person parks `blocked` or `deferred` is cleaned up the same way, as no `sweep` reads it: to land it again, claim it afresh. A bead that is not in progress, carries `bops:landing` and has no claim ref at all is listed with `why` `landed` and no `state`: gc takes the label off when its last `bops:released` comment is a `reason=done` one, and lists it under `kept` otherwise. Under the bead's lock the real run reads the bead and its comments again, and for a bead with no ref checks the remote for one written since. The only ledger writes gc makes are that label removal and an orphan bead's leftover claim display (above), pushed once after the deletes; a push that fails is the run's error, and `bops sync` publishes it. Afterwards `bops stale` lists no orphans but those gc kept (work shown, or a bead changed within `stale_minutes`), each under `kept` with why. A ref name may hold what a bead id may not (`;`, `$`, backticks): gc never judges such a ref or offers its name to paste: it warns, naming it escaped as `reap` does (above), and lists it under `invalid_ids` with its `sha` (the JSON field; at a terminal, an `invalid ref` line gives it). A lead deletes it by that sha, never its name: `bops gc --ref-sha <sha>` previews the claim refs at that sha whose name is not a valid bead id (`why` `invalid_id`, `would_delete` listing the sha), and `--dry-run=false` deletes them as its fresh fetch finds them, each with a lease on the sha, so one that moved since is left alone (listed under `failed`, as is one a server hook refuses, with git's reason). It reads no ledger and judges nothing else, and a valid bead id's ref at the same sha is never touched. Never type or paste such a ref's name into a shell, quoted or not.

```bash
bops gc                                     # preview: would_delete and kept
bops gc --dry-run=false --only <id>,<id>    # delete those previewed refs, as the preview printed them
bops gc --ref-sha <sha>                     # preview deleting a claim ref whose name is not a bead id
```

For a single orphan, either wait 120 minutes and `bops claim --force <id>`, or delete it now with a lease on the sha you read, so a ref that changed in the meantime is left alone:

```bash
git push --no-verify --force-with-lease=refs/bops/claims/<id>:$(git rev-parse refs/bops/seen/<id>) origin :refs/bops/claims/<id>
```

Never delete or rewrite a claim ref with `-f`: it cancels the lease.

**Never on a `bops` ledger:** `bd reclaim` (by hand or on a timer) and `bd update --claim`, which both ignore the lock; and an older `bops` on any machine. In Claude Code, the opt-in [`guard-hooks.json`](https://github.com/extremenelson/beads-ops/blob/main/bindings/claude-code/guard-hooks.json) hook refuses the first two (and `bd ready --claim`, and an agent's real `bops reap` or `bops gc` or `bops claim --force`) before they run, so the rule does not rest on the agent remembering it (§9.1).

---

*Sources: upstream `plugins/beads/skills/beads/SKILL.md` and `resources/{WORKFLOWS,RESUMABILITY,ISSUE_CREATION,DEPENDENCIES,MOLECULES,CHEMISTRY_PATTERNS,ASYNC_GATES,AGENTS,WORKTREES,PATTERNS,INTEGRATION_PATTERNS}.md`, `.claude-plugin/plugin.json`, `.codex-plugin/hooks/hooks.json`, `.beads/formulas/beads-release.formula.toml`, `docs/getting-started/ide-setup.md`, README at commit cbfdafc (2026-11-01). Policy decisions are mine and marked as such by being here rather than there.*
