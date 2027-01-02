# bops commands (contract 1)

Generated from `bops/commands.json` by `bops gen docs`. Do not edit by hand.

Exit codes: **0** = done, or a read's verdict; **1** = could not run: remote or ledger unreachable, precondition unverifiable, bd error; **2** = usage; **3** = negative verdict on a write: lost or refused, ok:false.

Kinds: **read** changes no bead and no claim (it may fetch, and `doctor` writes and deletes one probe ref on the remote); **write** can change a bead, a claim or both (`sweep`, `reap` and `gc` only preview unless given `--dry-run=false`); **read+sync** pulls the ledger and refreshes this run's claims, then reports.

Every command takes `--json`: Emit one JSON document on stdout. Default when stdout is not a TTY.

Give each flag once: a repeated flag replaces the earlier value, so `--only a --only b` acts on `b` alone. A `string[]` flag, and `--only`, takes a comma-separated list.

Every JSON result also carries these fields, which the Output blocks below leave out: `code` (string?), `command` (string), `contract` (int), `error` (string?), `ok` (bool). A type ending in `?` may be absent. `error` says what went wrong and `code` is its stable name ([SPEC §4](../SPEC.md#4-command-manifest)).

| Command | Intent | Kind |
|---|---|---|
| `next` | What should I work on? | read |
| `claim` | Take this bead for this run | write |
| `note` | Record where I am, keep the claim | write |
| `renew` | Heartbeat my claims, no comment | write |
| `release` | Give the claim back | write |
| `land` | Record that work reached its destination | write |
| `sweep` | Close landed beads whose refs are merged | write |
| `stale` | Claims nobody is working | read |
| `status` | Every claim on every machine | read |
| `reap` | Release stale claims that hold no work | write |
| `gc` | Delete claim refs nothing needs | write |
| `lint` | Is this bead workable? | read |
| `sync` | Pull, heartbeat, push — with the one retry | write |
| `session-start` | Orient a fresh agent session | read+sync |
| `guard` | Refuse a raw bd claim, a real reap or gc, or claim --force before it runs | read |
| `doctor` | Can the claim lock work against its remote (lock.remote, default origin)? | read |
| `gates` | What is blocking this bead's path? | read |
| `deps` | Blockers, dependents, longest path | read |
| `history` | What happened to this bead, or lately on the ledger? | read |
| `version` | Report bops, contract, and detected bd | read |

Three more commands serve bindings and are not in the manifest: `bops manifest` prints `commands.json`; `bops gen <target> [--out <dir>]` renders a binding (`cc`, `clj`, `codex`, `docs` or `mcp`, which also takes `--enable-writes`); `bops serve-mcp [--enable-writes]` serves the MCP tools on stdio.

## `bops next`

What should I work on?

| Arg | Type | Default | Doc |
|---|---|---|---|
| `--avoid-conflicts` | bool | `false` | Also exclude candidates whose touches:<path> labels overlap a live claim's, or an earlier workable candidate's in this answer (advisory; a bead with none never conflicts). Fails closed: when the live claims cannot be read, or (lock.mode ref) the claim refs cannot be fetched, no candidate is workable (why_not and a warning say so) and screen_down is true. |
| `--caps` | string[]? |  | Capabilities this run offers; beads with unmet needs:<cap> are excluded. |
| `--include-unworkable` | bool | `false` | Also return excluded candidates with why_not, and the beads open gates alone keep out of bd ready (W05, blocked_by_gates; not in excluded_count). |
| `--n` | int | `3` |  |
| `--pending` | string[]? |  | With --avoid-conflicts: beads dispatched from an earlier answer whose claims have not landed yet. Their touches:<path> labels screen candidates as a live claim's do (why_not names them pending), and they are not offered themselves. A short id counts as the bead bd resolves it to; an empty list means none. One bd cannot show, or not a valid bead id, is named in warnings and screens nothing; a closed one screens nothing. A bd show that fails otherwise fails the screen closed. |
| `--pool` | string? |  | Serve only beads labelled pool:<pool>. |

Wraps: `bd ready --json`, `bd list --status in_progress --json`, `git fetch refs/bops/claims/* (one round trip, so W14 sees claims the ledger has not caught up with; on failure a warning and the last sync's copy; with --avoid-conflicts the screen fails closed)`, `with --include-unworkable: bd gate list --limit 0 --json, bd blocked --json, bd show <id> --json (each bead open gates alone hold back)`, `with --pending: bd show <id> --json for each pending bead in neither list`, `bd show <id>... --json --include-comments (the candidates in the answer that have comments, 50 to a call, for W17; a failure is a warning)`.

Output:

```json
{
  "candidates": [
    {
      "id": "string",
      "title": "string",
      "priority": "int",
      "type": "string",
      "workable": "bool",
      "why": "string[]",
      "why_not": "string[]",
      "blocked_by_gates": "string[]",
      "parent": "string?",
      "touches": "string[]?"
    }
  ],
  "excluded_count": "int",
  "ledger_revision": "string",
  "warnings": "string[]?",
  "screen_down": "bool? (--avoid-conflicts failed closed: a read to retry, not an empty queue)"
}
```

## `bops claim`

Take this bead for this run

| Arg | Type | Default | Doc |
|---|---|---|---|
| `--avoid-conflicts` | bool | `false` | Screen the candidates --next tries, and the next_candidate hint, as next --avoid-conflicts does against live claims, failing closed as it does (--next then takes nothing; the hint names none). Once a claim (by <id> or --next) succeeds, or a claim by <id> answers held, re-read the claim refs (reads bounded to 10 seconds) and add a warning for each other live claim whose touches:<path> labels overlap the bead's; the claim is never refused or given back for it (touches: is advisory), and a check that can read no live claims warns that it did not run. Not with --resume. |
| `--force` | bool | `false` | Take over a claim idle for stale_minutes (default 120), or an orphan. Refused on a landing bead. On success, previous names the last holder, its last note's NEXT/BLOCKER paragraph (note_run), branch and MR, all inferred ledger text. |
| `<id>` (positional) | string? |  | The bead to claim. Required unless --next. |
| `--next` | bool | `false` | No id: claim a workable bead in next's order, beads it ranks alike rotated per run, trying the next on lost (re-running next), refused, ref_contention or a bead bd cannot show (at most 5 tries, while 30s of budget is left; skipped lists them). Refused, naming them, when the run already holds a bead. |
| `--resume` | bool | `false` | Take back a landing bead for PR rework, or your own held bead from another machine. Only the ref's actor can. |

Agents: `--force` is a person's, at the CLI. The MCP tool does not take it and refuses `force: true`, and the generated skills do not list it. In Claude Code the opt-in guard hook refuses an agent's `--force` (any value but false), whatever lock.mode is; elsewhere an agent with a shell can still type it.

Preconditions: an id, or --next and no id (--next takes neither --force nor --resume, and is refused while the run holds any bead); --avoid-conflicts not with --resume; neither the actor (BEADS_ACTOR, else the one stored for the run: the BEADS_ACTOR an earlier command of the run ran under, or git user.name or the OS user when the run began) nor the run id starts with -, after any leading whitespace (bad_config, nothing written, even on a bead this run already holds; an existing hold is still released); assignee is empty OR --force; status in (open, ready); no run: label; no open dependency blocks the bead: blocks or conditional-blocks, gates and external: ones included (--force and --resume skip it, and a bead this run already holds answers held); no label listed in blocking_labels (config; --force skips it, and a bead this run already holds answers held); the lock remote (lock.remote, default origin) matches the Dolt remote (lock.mode ref); no other bops process on this machine is working on the bead (waits up to 10 seconds, then ref_contention); --resume: the claim ref's actor is this run's, and its state is landing, or held with a machine= that is not this machine (a held ref with no machine= is refused).

Wraps: `with --next: next's reads, then the steps below per candidate (bead wait 2 seconds)`, `with --avoid-conflicts, after a claim succeeds: bd show <id> --json, and when the bead declares touches:, git fetch refs/bops/claims/*, bd list --status in_progress --json and bd show <ids> --json for claimed beads not in progress here`, `plain claim or --resume under lock.mode ref, only when this clone records a ledger conflict: bd dolt pull before the ref push (--resume: before the ref replace); one that stops on ledger_conflict again fails with that code, writing no ref, and one that succeeds clears the record`, `bd blocked --json (only when bd show counts a dependency it does not list, such as an external: one)`, `git push refs/bops/claims/<id> (create-only)`, `bd dolt pull`, `bd show <id> --json --include-comments after the pull (the bops:claimed duplicate check; bd comments <id> --json instead when the pull failed or bd left comments out)`, `a refused plain claim, or --force, of a ledger-only claim with more than one shell-safe run: label: bd comments <id> --json (the run a bops:claimed comment names comes first; a failed read falls back to the labels)`, `bd update <id> --claim --add-label run:<ulid> --remove-label <other run:*, bops:hold, bops:landing> --json (one write; its output is the readback)`, `bd comments add <id>`, `no ledger push under lock.mode ref (claim, --force and --resume): the display rides on this machine's next push (land, release, sync, or a reap or sweep that acts); ledger_pending means the local write did not complete; a failed pull is a ledger_pull event and a record status and doctor report; one that stops on ledger_conflict deletes the new ref (--resume: pushes back the ref it replaced, or if that push fails keeps the hold, held, its display with resumed=<run> owed to sync) and fails with that code, writing nothing`, `lock.mode none only: a plain claim (or --force) whose pull stops on ledger_conflict fails with that code before its bd update; bd dolt commit, then bd dolt push (up to 5 tries; a retry after a rejected push or a failed pull runs bd dolt pull first, and after a failed pull bd dolt commit before that pull)`.

Outcomes: `claimed` (exit 0), `held` (exit 0), `error` (exit 1), `unreachable` (exit 1), `lost` (exit 3), `refused` (exit 3).

Output:

```json
{
  "id": "string",
  "run": "string",
  "outcome": "string",
  "claimed_at": "string?",
  "generation": "int?",
  "readback_ok": "bool?",
  "ledger_pending": "bool?",
  "ref_pending": "bool?",
  "holder": "object?",
  "reason": "string?",
  "age_minutes": "int?",
  "stale_minutes": "int?",
  "retry": "string?",
  "retry_after": "int? (unreachable, rate-limited: seconds to wait before the first retry, from a Retry-After or a rate limit's documented default)",
  "side_effects": "string?",
  "next_candidate": "string?",
  "skipped": "object[]?",
  "previous": "object?",
  "held": "bool? (--resume failed with ledger_conflict, exit 1, but holds the bead: the ref it replaced could not be put back; see next, and status resume_holds)",
  "next": "string?",
  "warnings": "string[]?",
  "screen_down": "bool? (--avoid-conflicts failed closed, as next's screen_down: claim --next refused for it, or a lost or refused claim's next_candidate names none for it)"
}
```

## `bops note`

Record where I am, keep the claim

| Arg | Type | Default | Doc |
|---|---|---|---|
| `<id>` (positional) | string |  |  |
| `--op-id` | string? |  | Names this write (op=<id> on its event comment). Running the same op again (same run) writes nothing and answers with replayed:true, so a write that hit a busy bead, a rejected push, a timeout or a lost answer is simply re-run. Default: derived from command, bead, run and content. |
| `--file <path>` | stdin\|file |  | Never on the command line. |

Preconditions: this run holds the bead and its ref still matches; the ledger does not show the bead closed (refused, next says what to do; a failed read is a warning); no other bops process on this machine is working on the bead (waits up to 10 seconds, then ref_contention).

Wraps: `bd comments <id> --json (op id check)`, `bd show <id> --json (closed check)`, `git push refs/bops/claims/<id> (lease; a network failure is a warning)`, `bd comments add <id> -f <file>`, `bd heartbeat <id>`.

Outcomes: `noted` (exit 0), `lost` (exit 3), `refused` (exit 3).

Output:

```json
{
  "id": "string",
  "outcome": "string",
  "comment_id": "string?",
  "warnings": "string[]",
  "holder": "object?",
  "reason": "string?",
  "saved_to": "string?",
  "op_id": "string?",
  "replayed": "bool?",
  "next": "string?"
}
```

## `bops renew`

Heartbeat my claims, no comment

| Arg | Type | Default | Doc |
|---|---|---|---|
| `<id>` (positional) | string? |  | One bead to renew, the contract-1 form, kept for MCP and Clojure callers that send it. Give exactly one of id and ids, never both and never neither (a usage error for the MCP tool and the Clojure fn); the command line takes the ids as positional words either way. |
| `<ids>` (positional) | string[]? |  | The beads to renew, one or more, each with its own outcome; on the command line, positional and space-separated. Exactly one of id and ids. Run as the run that claimed (the same checkout and BOPS_RUN). On any non-zero exit, read beads[].outcome: a run with a bead not refreshed exits 1 even when another is lost. |

Preconditions: the claim lock is on (lock.mode is not none); this run holds the bead and its ref still matches (an invalid id is refused, code bad_id); the refs of all the beads are read in one ls-remote before the first push, and a bead whose ref is not as this run left it is read again; an id listed twice is renewed once; the hold has a claim ref: one taken before the claim lock is refused, code legacy_hold; the ledger does not show the bead closed (refused, next says what to do; one read for every bead, and a failed read is a warning); no other bops process on this machine is working on the bead (waits up to 10 seconds, then ref_contention).

Never: write the ledger (no comment, no bd heartbeat).

Wraps: `bd show <id>... --json (closed check, one read; each bead alone if that read fails)`, `git ls-remote <lock remote> refs/bops/claims/<id>... (one read for every bead held with a ref, before the first push)`, `git push refs/bops/claims/<id> (lease), per bead; after an unreachable, git_auth or forge_refused failure the rest are not tried`, `git push (lease): delete the ref of a release whose delete never finished, as note does`.

Outcomes: `renewed` (exit 0), `error` (exit 1), `unreachable` (exit 1), `lost` (exit 3), `refused` (exit 3).

Output:

```json
{
  "beads": [
    {
      "id": "string",
      "outcome": "renewed|lost|refused|unreachable|error",
      "reason": "string?",
      "code": "string?",
      "holder": "object?",
      "next": "string?"
    }
  ],
  "warnings": "string[]"
}
```

## `bops release`

Give the claim back

| Arg | Type | Default | Doc |
|---|---|---|---|
| `--drop-hold` | bool | `false` | The way out when a pending or part-way hold's bead cannot be read, so release cannot give it back: forget this run's hold (or a stranded worktree's of this clone) without reading the bead or its claim ref. Only with --reason abandoned, and with no --file or --op-id. It leaves undone the claim ref on the lock remote (not deleted) and the bead's ledger display (not corrected); the bead shows as claimed until claim --force takes it once it is stale, or reap releases it. |
| `<id>` (positional) | string |  |  |
| `--op-id` | string? |  | As for note. Replays only once this run no longer holds the bead, with the same reason, and pushes the ledger again; a release still held runs in full. |
| `--reason` | enum: done \| blocked \| scope \| abandoned \| human |  |  |
| `--file <path>` \| `--file -` | stdin\|file? |  | Optional. Read only when asked: --file <path>, or --file - for stdin. Never on the command line. Recorded below the event line of the release's bops:released comment; a lost or refused release writes none of it. |

Preconditions: this run holds the bead and its ref still matches; --drop-hold: reason abandoned only, no --file or --op-id (usage or precondition error, nothing written); only this run's hold (or a stranded one's) is needed; the bead and its ref are not read and neither the ref, the ledger nor the lock remote is written; refused when this run holds no such bead, or when its release is already given (it owes a ref delete or display; bops sync finishes it); done: the bead has a landed record (bops land first); else refused, before the ref or the ledger changes; a bead closed on the ledger: any reason skips the land check; the claim comes off with the released comment, no status change and no reason label; the ref is deleted, with a warning (done, on a bead a sweep closed on an earlier landing than this run's latest: released as on a bead in progress, then reopened to in_progress after its push, with a warning); done on a bead neither in progress nor closed: the same, after the land check (no bops:landing); refused while this claim's own ledger display is pending (bops sync first); not done, with a claim ref and a ledger remote: a ledger read or write that fails is no release (error; the claim and ref stay, ledger pending); a push that fails keeps the ref, release pending, until sync or the next command on the bead pushes, then deletes it (released, ledger_pending and ref_pending); no other bops process on this machine is working on the bead (waits up to 10 seconds, then ref_contention).

Effects by reason: `abandoned` → +bops:hold; `blocked` → status→blocked; `done` → none; await land/sweep; `human` → +needs-human; `scope` → +bops:hold.

Wraps: `bd comments <id> --json (op id check, when not held)`, `git fetch refs/bops/claims/<id>`, `bd show <id> --json (status; done: the landed record)`, `git push (lease): state=landing on done, delete otherwise, once the ledger push lands`, `bd update <id> --assignee '' [--status open|blocked] --remove-label run:* --add-label <bops:landing|bops:hold|needs-human> (one write)`, `bd comments add <id> <event> (no text), or bd comments add <id> -f <file> (event line, then the --file text)`, `bd dolt commit, then bd dolt push (up to 5 tries; a retry after a rejected push or a failed pull runs bd dolt pull first, and after a failed pull bd dolt commit before that pull)`, `done, after the push: bd show <id> --json; a bead now closed by a sweep of an earlier landing (its close reason names another landing than this run's latest) gets bd update <id> --status in_progress --if-status closed [--add-label bops:landing], with a warning, and the ledger is pushed again; any other close keeps the close and takes bops:landing off`.

Outcomes: `released` (exit 0), `error` (exit 1), `unreachable` (exit 1), `lost` (exit 3), `refused` (exit 3).

Output:

```json
{
  "id": "string",
  "reason": "string",
  "outcome": "string",
  "ledger_pending": "bool?",
  "ref_pending": "bool?",
  "holder": "object?",
  "detail": "string?",
  "saved_to": "string?",
  "warnings": "string[]?",
  "op_id": "string?",
  "replayed": "bool?"
}
```

## `bops land`

Record that work reached its destination

| Arg | Type | Default | Doc |
|---|---|---|---|
| `--forge` | enum: auto \| github \| gitlab \| none | `auto` | The forge --verify asks; none, given here, also takes a commit or note: ref. |
| `<id>` (positional) | string |  |  |
| `--op-id` | string? |  | As for note. A repeat of the newest landing's ref and sha adds no record (an older one is appended again, so the newest landing decides); the op id also answers one retried after the release. A replay pushes the ledger again. |
| `--ref` | string |  | The merge request's http(s) URL. With --forge none, for work with no merge request, also a commit sha, recorded as the full id it names in this clone, or note:<text> (letters, digits and ._:/#-, no //), which sweep never closes: a lead closes it with bd close (--force only if bd refuses because it still names another assignee), and bops gc removes the landing ref. |
| `--sha` | string? |  | The commit the work landed as. Required, except for a commit ref, whose commit it defaults to and must name. |
| `--verify` | bool | `false` | Check the ref first: the merge request is at sha on the forge; a commit ref is on a branch of the lock remote, after a pruning fetch made before the bead lock; a note checks nothing, with a warning. |

Preconditions: this run holds the bead and its ref still matches; a ref that is not an http(s) URL: --forge none given; no other bops process on this machine is working on the bead (waits up to 10 seconds, then ref_contention).

Never: merge, push a branch, close.

Wraps: `a commit ref, before the bead lock: git fetch --prune <lock.remote> (with --verify), git rev-parse --verify <ref>^{commit}, git for-each-ref --contains <sha> refs/remotes/<lock.remote>/ (with --verify)`, `bd comments <id> --json (op id check, when not held or a repeat)`, `bd update <id> --metadata @<file> (merge bops.landed)`, `bd comments add <id>`, `bd dolt commit, then bd dolt push (up to 5 tries; a retry after a rejected push or a failed pull runs bd dolt pull first, and after a failed pull bd dolt commit before that pull)`, `after a push that pulled: bd show <id> --json; a bead now closed whose latest landed record is this landing (a close pushed elsewhere first, merged in under it; a repeat of this run's landing too) gets bd update <id> --status in_progress --if-status closed [--add-label bops:landing, when no run: label shows a claim], with a warning, and the ledger is pushed again`, `after a new landing that ran to completion: git symbolic-ref --quiet HEAD, then git rev-parse --verify --quiet HEAD and git symbolic-ref --quiet --short refs/remotes/<lock.remote>/HEAD, git for-each-ref refs/heads/<branch> (its %(push) and %(upstream), with their remotes and remote refs) and git for-each-ref --contains <HEAD sha> <tracking refs> (the branch check, only when HEAD is the landed sha and the branch is not main, master or the remote default; never refuses)`.

Outcomes: `landed` (exit 0), `error` (exit 1), `unreachable` (exit 1), `lost` (exit 3), `refused` (exit 3).

Output:

```json
{
  "id": "string",
  "outcome": "string",
  "landed": {
    "ref": "string",
    "sha": "string",
    "run": "string",
    "at": "string"
  },
  "holder": "object?",
  "reason": "string?",
  "warnings": "string[]?",
  "op_id": "string?",
  "replayed": "bool?",
  "next": "string? (after a new landing from a checked-out branch whose HEAD is the landed sha and whose name, push destination (%(push)) and upstream (branch.<name>.merge) none carry the bead id (a pushed name counts only on the lock remote or origin, with its tracking ref holding HEAD) as bops reap reads it: keep the bead id verbatim in the branch name; a warning too, never a refusal; a replay, another checkout, the default branch, a detached HEAD or a failed git checks nothing)"
}
```

## `bops sweep`

Close landed beads whose refs are merged

| Arg | Type | Default | Doc |
|---|---|---|---|
| `--dry-run` | bool | `true` |  |
| `--forge` | enum: auto \| github \| gitlab \| none | `auto` |  |
| `--only` | string? |  | Comma-separated entries, normally a preview's would_close_only entries (an id that is not a valid bead id is listed under invalid_ids, never there): close these only, after the same checks, merge state included, at real-run time. An entry <id>@<sha> pins the landing: the bead closes only while sha, compared exactly as the preview listed it, is its latest landed sha, and one landed again since with another sha is listed under pending with a warning (the pin names the commit, so the same sha landed again under another ref still matches). A malformed sha after @ (not 7 to 64 lowercase hex digits) is refused with code bad_id, and one id named with two different pins, or with a pin and bare, is refused as a precondition, both before anything runs. A bare id names the bead, not its landing: one landed again since closes when its latest landing has merged. One no longer closable is listed under pending (with a warning when it is no longer an in-progress landing), under needs_lead when its latest landing has no merge request, or under unknown when its state cannot be judged (a warning when it cannot be read); a real run that leaves a named bead under any of them exits 3. One closed already is a warning only (sweep pushes only what it closes; bops sync pushes a close an earlier run could not); an empty list is a usage error. |

Agents: preview only. The MCP tool is served read-only, without `--enable-writes`, and refuses `dry-run: false`; the generated skills tell the agent to leave the real run to a person (instructions only: an agent with a shell can still type it). `--dry-run=false` runs at the CLI, decided by a person (or a job a person scheduled).

Never: close a bead --only did not name, when it is given, close a bead through a landing other than the one its --only <id>@<sha> entry pinned (it is listed under pending), skip a bops:landing bead with no landed record (it is listed under unknown, or under invalid_ids when its id is not a valid bead id), wait for a bead another bops process on this machine is working on (it is listed under unknown), close a bead that changed since sweep read it: re-held, resumed or given back (it is listed under pending), leave closed a bead landed again elsewhere while sweep pushed its close: after a push that pulled first, each bead sweep closed is read again, and one whose latest landed record is not the one it closed on is reopened to in_progress, keeping that landing for a later sweep, and listed under pending with a warning (under needs_lead when that landing is a commit or note: ref and no run: label shows the bead held); one it cannot check (busy, unreadable) or reopen stays closed and is listed under unknown with a warning (a named one exits 3 either way), close a bead whose latest landed ref is a commit or note: ref (land --forge none), or ask the forge about it: it is listed under needs_lead with a warning, for a lead's bd close, or under pending with a warning while it is held or claimed again.

Wraps: `bd dolt pull`, `bd list --status in_progress --limit 0 --json`, `forge.is_merged(ref)`, `git fetch --prune refs/bops/claims/*`, `bd show <id> --json (under the bead lock; and a bead --only named that is not an in-progress landing)`, `git push (lease): delete the ref`, `bd close <id> --reason 'merged via <ref> (<sha>)'`, `bd label remove <id> bops:landing (after the close; a failure is a warning)`, `bd dolt commit, then bd dolt push (up to 5 tries; a retry after a rejected push or a failed pull runs bd dolt pull first, and after a failed pull bd dolt commit before that pull)`, `bd show <id> --json, then bd update <id> --status in_progress --if-status closed [--add-label bops:landing] (after a push that pulled, for each bead sweep closed, under the bead lock: reopens one landed again elsewhere, the label back unless a run: label shows it held, then pushes again)`.

Output:

```json
{
  "dry_run": "bool",
  "closed": "string[]",
  "would_close": "string[]",
  "would_close_only": "string[] (the --only entry for each would_close id, in order: <id>@<latest landed sha>, or the bare id when that sha is not a lowercase hex commit id)",
  "pending": "string[] (landings left this run: merge request not merged yet, with no warning, or the bead changed since sweep read it, with a warning saying how)",
  "needs_lead": "string[] (released landings no merge request will merge: latest landed ref a commit or note: (land --forge none), judged released as a merged landing is, by its claim ref (the landed run's landing ref) or, with no ref, the bops:landing label; a lead closes each with bd close, so do not poll them. One held, or claimed again since it landed, is under pending with a warning)",
  "unknown": "string[]",
  "warnings": "string[]? (among others: a merge request that merged at a commit other than the landed sha, naming both; its bead closes all the same)",
  "invalid_ids": [
    {
      "id": "string (invalid-id: and the id, unsafe bytes as \\xNN; past 128 bytes cut, then ...sha256- and 32 hex digits; never changes the exit status; the first 20 beads seen, one warning each)",
      "seen": "string[] (ledger: an in-progress bead)"
    }
  ],
  "invalid_ids_total": "int (every invalid id, listed or not; past 20, one more warning says the list is cut)"
}
```

## `bops stale`

Claims nobody is working

| Arg | Type | Default | Doc |
|---|---|---|---|
| `--all-machines` | bool | `true` | false hides claims, orphans and parked refs from other machines. |
| `--older-than` | duration | `stale_minutes` | Idle longer than this is stale; defaults to the stale_minutes config (120). Age is from the claim ref's at, which note refreshes; a claim with no ref uses updated_at, heartbeat_at and its newest bops: comment. |

Wraps: `git fetch --prune refs/bops/claims/* (the last sync's copy if offline, with a warning)`, `git ls-remote <lock remote> refs/bops/claims/* (after that fetch: the remote's own names and shas, which decide for names that differ only in letter case; a list that fails is a warning)`, `bd list --status in_progress --limit 0 --json`, `bd comments <id> --json`, `bd show <id>... --json (100 ids to a call: the old held refs with no in-progress claim, parked or orphan; a batch that fails is read one id at a time)`.

Output:

```json
{
  "stale": [
    {
      "id": "string",
      "run": "string",
      "actor": "string",
      "last_event_at": "string",
      "age_minutes": "int",
      "same_machine": "bool",
      "source": "ref|ledger"
    }
  ],
  "orphans": [
    {
      "id": "string",
      "run": "string",
      "actor": "string",
      "at": "string",
      "age_minutes": "int",
      "same_machine": "bool",
      "unread": "bool (its bead was not read, a warning says why: it may be a parked claim)"
    }
  ],
  "parked": [
    {
      "id": "string",
      "status": "string (the bead's: blocked or deferred)",
      "run": "string",
      "actor": "string",
      "at": "string",
      "age_minutes": "int",
      "same_machine": "bool"
    }
  ],
  "warnings": "string[]",
  "invalid_ids": [
    {
      "id": "string (invalid-id: and the id, unsafe bytes as \\xNN; past 128 bytes cut, then ...sha256- and 32 hex digits; never changes the exit status; the first 20 claim refs and the first 20 beads seen, one warning each)",
      "seen": "string[] (ref: a claim ref; ledger: an in-progress bead)",
      "sha": "string? (a claim ref's sha: what gc --ref-sha takes to delete it)"
    }
  ],
  "invalid_ids_total": "int (every invalid id, listed or not; past 20 of either kind, one more warning says the list is cut)"
}
```

## `bops status`

Every claim on every machine

| Arg | Type | Default | Doc |
|---|---|---|---|
| `--mine` | bool | `false` | Only claims made on this machine (same_machine: a run of this clone, or a ref or bops:claimed comment naming this machine). |
| `--older-than` | duration | `stale_minutes` | Idle longer than this is stale, as for stale. |
| `--stale` | bool | `false` | Only stale, orphan, parked, closed and unknown claims (unknown: staleness could not be judged, so it may be stale; closed: a closed bead's leftover ref, which gc deletes unless it finds work; a ref younger than stale_minutes written after the close shows live, or landing, as gc keeps it). A held ref that is stale and does not match its ledger claim is one orphan row, where stale lists it under both. |

Never: write the ledger or a ref, call a claim stale when stale would not: a ref whose state or at is unreadable or whose at is in the future, or a no-ref claim whose comments could not be read, is unknown, ask the forge: branch and mr are inferred from branch names and the ledger, as claim --force's previous infers them.

Wraps: `git fetch --prune refs/bops/claims/* (the last sync's copy if offline, with a warning)`, `git ls-remote <lock remote> refs/bops/claims/* (after that fetch: the remote's own names and shas, which decide for names that differ only in letter case; a list that fails is a warning)`, `bd list --status in_progress --limit 0 --json`, `bd comments <id> --json`, `bd show <id>... --json (100 ids to a call, for every held or landing ref with no in-progress bead: closed, parked or as its ref shows; a batch that fails is read one id at a time)`, `git ls-remote --heads <lock remote> (and origin; lock.mode ref after a claim-ref fetch and list that worked)`, `git for-each-ref refs/heads refs/remotes, git worktree list --porcelain (also under lock.mode none and offline)`, `ledger-conflict.json in this clone's state directory (read only: the record a command's stopped ledger pull left)`, `ledger-pull-failed.json in this clone's state directory (read only: a claim's failed ledger pull)`, `state.json in this clone's state directory (read only: resume_holds)`, `bd federation status --json, lock.mode ref only (fetches each Dolt remote, merges nothing): commits the local ledger has that the remote lacks`.

Output:

```json
{
  "claims": [
    {
      "id": "string",
      "title": "string?",
      "state": "live|stale|landing|orphan|parked|closed|unknown",
      "actor": "string",
      "machine": "string?",
      "run": "string",
      "generation": "int? (the held or landing claim ref's gen=: display only, never decides a state; omitted when the ref records none)",
      "age_minutes": "int?",
      "idle_minutes": "int?",
      "last_event_at": "string?",
      "last_note_minutes": "int?",
      "branch": "string?",
      "mr": "string?",
      "same_machine": "bool",
      "source": "ref|ledger|ref+ledger",
      "touches": "string[]?"
    }
  ],
  "ledger_conflict": "object? (this clone's last ledger pull stopped on a merge conflict needing a person, and no pull has succeeded since: at, command, ref, beads (this clone has, the remote does not), remote_only (the remote has, this clone does not), modified (both have, rows differ: changed on either side or both), beads_read, detail, next)",
  "ledger_pull_failed": "object? (this clone's last claim-path ledger pull failed, and no pull has succeeded since: at, command, run, bead, detail, next)",
  "ledger_publish": "object? (lock.mode ref, after a claim-ref fetch and list that worked: uncommitted, remotes [{name, ahead, behind, fetched, fetch_error?}], only Dolt remotes on the lock remote's repository; ahead is local commits, such as claim displays, the remote lacks; -1 is unknown (no tracking branch); fetched false: counts as of the last pull or fetch)",
  "resume_holds": "object[]? (this clone's claim --resume holds kept after ledger_conflict (held), display owed: id, run, resumed, worktree, next)",
  "warnings": "string[]",
  "invalid_ids": [
    {
      "id": "string (invalid-id: and the id, unsafe bytes as \\xNN; past 128 bytes cut, then ...sha256- and 32 hex digits; never changes the exit status; the first 20 claim refs and the first 20 beads seen, one warning each)",
      "seen": "string[] (ref: a claim ref; ledger: an in-progress bead)",
      "sha": "string? (a claim ref's sha: what gc --ref-sha takes to delete it)"
    }
  ],
  "invalid_ids_total": "int (every invalid id, listed or not; past 20 of either kind, one more warning says the list is cut)"
}
```

## `bops reap`

Release stale claims that hold no work

| Arg | Type | Default | Doc |
|---|---|---|---|
| `--dry-run` | bool | `true` |  |
| `--forge` | enum: auto \| github \| gitlab \| none | `auto` | Forge searched for open or merged merge requests naming each claim with no other evidence; none searches nothing, with a warning. |
| `--older-than` | duration | `stale_minutes` | Idle longer than this is stale, as for stale; shorter than stale_minutes is refused. |
| `--only` | string? |  | Comma-separated bead ids, normally the ones a preview listed under would_release: act on these only. <id>@<run> also pins the holder the preview showed: a claim held now by another run is listed under skipped, not released. Each would_release entry's only is the entry to pass: <id>@<run>, or the bare id when no run of it can be pinned (empty, - or outside A-Z a-z 0-9 . _ : -); none when the id is not a valid bead id. One that is no longer a stale claim is listed under skipped; an empty list is a usage error. A claim made outside bops (no ref and no shell-safe run label, or a ref naming no run) is released only when named here. |

Agents: preview only. The MCP tool is served read-only, without `--enable-writes`, and refuses `dry-run: false`; the generated skills tell the agent to leave the real run to a person (instructions only: an agent with a shell can still type it). `--dry-run=false` runs at the CLI, decided by a person (or a job a person scheduled).

Preconditions: the claim lock is on (lock.mode is not none); a Dolt remote on the lock remote's repository (not with --dry-run); --older-than, when given, is at least stale_minutes; neither the actor nor the run id starts with -, after any leading whitespace (not with --dry-run; bad_config).

Never: release a claim labelled needs-land, with a merge request on the bead (a URL, with or without its scheme, or PR #N, MR !N or !N), held by a live worktree of this clone, or whose bead id is carried by a branch name (lock remote, origin, local, or a worktree's branch or directory; a short number after the id's prefix with a dot on both sides is taken for a version, not the id) or by the title (its own id, not a parent's or sibling's) or branch of a merge request, not closed unmerged, that the forge's search of titles and descriptions finds (a merged one only if it merged after the claim was made, less 10 minutes of clock skew, or either time is unknown); it is listed under kept with what was found, and, when only merged merge requests keep it after a complete search and its run can be pinned, the --forge none --only <id>@<run> command that releases it anyway, release a claim when the forge search fails, takes longer than 20 s, or returns a full page (100) without a match; it is kept as forge unanswered (a failed or timed-out search also warns, naming --forge none; a full page does not, as later searches are still made), or as forge cannot search, warning to fix the lock remote's URL, when it names no repository the forge can search (for gh, a path that is not owner/repo), release a claim whose merge request the forge finds after its takeover (the search runs again under the bead lock; this run keeps it, listed under failed with outcome held), release anything when the ledger pull or the first branch listing fails (a failed first listing lists every claim picked under skipped); a later listing failure stops the run, listing the rest under skipped (reason listing_failed, or not_reached when the deadline cut it short), release a claim made outside bops (no ref and no shell-safe run label, or a ref that names no run: empty or -) unless --only names it, release a claim whose evidence appears after its takeover (this run keeps it, listed under failed with outcome held), start a takeover with less than 200 s of the command's time left (90 s for it, 30 s for the evidence re-read, 20 s for the forge search after it, 60 s for its release, each on its own clock; the rest are listed under skipped), release a claim refreshed since stale read it (claim --force re-checks under a lease), report as failed a claim released, taken over or refreshed by someone else since it was judged (listed under skipped with reason moved; the run is negative only when --only named it), keep a claim because the command's deadline cut its evidence read or forge search short (it and the rest are listed under skipped, to run again), release a claim another run holds than the one stale read, or than --only <id>@<run> named (claim --force re-checks the run on the read its lease is taken on), touch an orphan ref (a ref with no claim on the ledger), let another bops process in this clone, sync included, act on a claim between its takeover and its release (one bead lock covers both), delete a released claim's ref before its ledger push lands (until then the ref stays, release pending, and the next sync or command on the bead pushes, then deletes it).

Wraps: `bd dolt pull (not with --dry-run)`, `stale --all-machines`, `git remote (when the lock remote is not origin)`, `git ls-remote --heads <lock remote> (and origin, when it exists)`, `git for-each-ref refs/heads refs/remotes (local branches, and other remotes as of their last fetch)`, `git worktree list --porcelain`, `bd show <id> --json`, `bd comments <id> --json`, `forge search for <id> in titles and descriptions (gh pr list --search, or the GitLab merge requests API), for a claim with no other evidence, before and after its takeover`, `forge listing of the newest 100 merge requests (gh pr list, or the GitLab merge requests API by update), matched by branch and title: once per run, and again after each takeover`, `claim <id> --force`, `release <id> --reason abandoned (with a note)`.

Output:

```json
{
  "dry_run": "bool",
  "released": [
    {
      "id": "string",
      "run": "string",
      "actor": "string",
      "age_minutes": "int",
      "same_machine": "bool",
      "outcome": "string?",
      "detail": "string?",
      "saved_to": "string?"
    }
  ],
  "would_release": [
    {
      "id": "string",
      "run": "string",
      "actor": "string",
      "age_minutes": "int",
      "same_machine": "bool",
      "outcome": "string?",
      "detail": "string?",
      "saved_to": "string?",
      "only": "string?",
      "unpinnable_run": "bool? (true when a run of the claim cannot be pinned: its ref's run, or for a claim with no ref any run: label, empty or - included, in any order; check its holder first)"
    }
  ],
  "failed": [
    {
      "id": "string",
      "run": "string",
      "actor": "string",
      "age_minutes": "int",
      "same_machine": "bool",
      "outcome": "string?",
      "detail": "string?",
      "saved_to": "string?"
    }
  ],
  "skipped": [
    {
      "id": "string",
      "run": "string",
      "actor": "string",
      "age_minutes": "int",
      "same_machine": "bool",
      "outcome": "string?",
      "detail": "string?",
      "saved_to": "string?",
      "reason": "not_reached|listing_failed|moved|not_stale? (absent from bops before this field; not_reached: not got to, as the command's time ran short or the deadline cut a read short; run reap again. listing_failed: not got to, as a branch listing failed (the first lists every claim picked); fix what the run's error names, then run reap again. moved: the claim changed since it was judged, released, taken over or refreshed by someone else, or held now by another run than --only <id>@<run> named; nothing left undone, though the claim may still be stale under its new holder: preview again to judge it. not_stale: --only named an id that is not a stale claim now; nothing to do. moved or not_stale on an id --only named still makes the run exit 3)"
    }
  ],
  "kept": [
    {
      "id": "string",
      "run": "string",
      "actor": "string",
      "age_minutes": "int",
      "same_machine": "bool",
      "evidence": "string[]"
    }
  ],
  "warnings": "string[]",
  "invalid_ids": [
    {
      "id": "string (invalid-id: and the id, unsafe bytes as \\xNN; past 128 bytes cut, then ...sha256- and 32 hex digits; never changes the exit status; the first 20 claim refs and the first 20 beads seen, one warning each)",
      "seen": "string[] (ref: a claim ref; ledger: an in-progress bead)",
      "sha": "string? (a claim ref's sha: what gc --ref-sha takes to delete it)"
    }
  ],
  "invalid_ids_total": "int (every invalid id, listed or not; past 20 of either kind, one more warning says the list is cut)"
}
```

## `bops gc`

Delete claim refs nothing needs

| Arg | Type | Default | Doc |
|---|---|---|---|
| `--dry-run` | bool | `true` |  |
| `--forge` | enum: auto \| github \| gitlab \| none | `auto` | Forge searched, as reap searches it, for open or merged merge requests naming the bead of an orphan, or of a closed bead whose ref is newer than its last ledger change, that shows no other work; none searches nothing, with a warning. |
| `--only` | string? |  | Comma-separated bead ids, normally the ones a preview listed under would_delete: act on these only. Each would_delete entry's only is the entry to pass; none when the id, read from a ref name, is not a valid bead id. One whose ref is no longer one gc deletes is listed under skipped; one with no ref and nothing gc takes off is a warning (failed when the beads carrying bops:landing could not be listed); an empty list is a usage error. |
| `--ref-sha` | string? |  | Comma-separated full shas, as invalid_ids lists them: delete only the claim refs at these whose name is not a valid bead id (why invalid_id), each by a lease on its sha, judging nothing else and reading no ledger. Such a ref's name is never passed to bd, the forge or a shell, and a valid bead id's ref at the same sha is never touched; a sha at no such ref is a warning. A preview's would_delete lists each entry's sha, its id in the invalid-id: form, never raw; the real run deletes such refs at the sha as the remote lists them (git ls-remote after its fetch), so claim refs whose names differ only in letter case, which a case-insensitive filesystem cannot all hold locally, do not hide one: a warning names the collision. A remote that refuses the delete (a hook, a protected-ref rule) lists it under failed with git's reason. Not with --only; not a full lowercase sha, or an empty list, is a usage error. |

Agents: preview only. The MCP tool is served read-only, without `--enable-writes`, and refuses `dry-run: false`; the generated skills tell the agent to leave the real run to a person (instructions only: an agent with a shell can still type it). `--dry-run=false` runs at the CLI, decided by a person (or a job a person scheduled).

Preconditions: the claim lock is on (lock.mode is not none); a Dolt remote on the lock remote's repository (not with --dry-run or --ref-sha).

Never: delete the ref of an orphan, or of a closed bead whose ref is newer than its last ledger change, when the bead shows work as reap reads it (needs-land, a merge request on the bead, a live hold of this clone, a branch naming the bead, or a merge request the forge finds; for a closed bead only what may be newer than that change: a hold, a branch carrying its own id not at a commit the bead landed (when the ref's run is one that landed it), a comment made since, or on the forge an open merge request by its own id or one merged over 10 minutes after the change from a branch carrying its own id, so its own landing, which stays for good, keeps nothing); it is listed under kept with what was found, and the check is repeated under the bead lock on a fresh branch listing before the delete (a real run asks the forge only then, once per ref), delete such a ref when the forge search fails, takes longer than 20 s, or returns a full page without a match (kept as forge unanswered; a failed or timed-out search also warns, naming --forge none, a full page does not; a lock remote URL naming no repository the forge can search is kept as forge cannot search, warning to fix the URL), when its evidence cannot be read (kept, saying so), or when the branches cannot be listed (listed under failed), delete a ref whose bead is not closed and is in progress with a claim by the ref's run or actor, or parked blocked or deferred with the ref's run: label (the actor as assignee alone is no parked claim; a parked one is listed under kept), or the orphan ref of a bead in another status that carries the run's label or the actor as assignee and changed within stale_minutes (plus 15 minutes of skew) or whose updated_at is unreadable or ahead of this clock (listed under kept), or a landing ref of a bead in progress (sweep's), delete the landing ref of a bead neither closed nor in progress and without bops:landing (closed by hand and reopened: why reopened) unless the bead's comments show the ref's run's release --reason done, written no earlier than the ref less 15 minutes; one without it is listed under kept, as its landing's ledger write may be pending, and one whose comments cannot be read under failed, take bops:landing off a bead in progress (sweep's), or off one that is not unless its comments show the release --reason done that wrote it: with a landing ref, the ref's run's, written no earlier than the ref less 15 minutes (why landed, or closed for a closed bead; without it the ref and the label are kept, but a closed bead's ref is deleted all the same, its label taken off only when the bead's last bops:released is a done one, as for no claim ref); with no claim ref, the bead's last bops:released (why landed, state empty; one whose last is another reason is listed under kept), delete an orphan younger than stale_minutes, or a closed bead's ref younger than stale_minutes written later than 15 minutes before the bead's last ledger change (a claim whose ledger write may be pending, allowing for clock skew); the latter is listed under kept, delete anything when the ledger pull or the ref fetch fails, except by --ref-sha when the fetch failed on a collision: claim ref names that differ only in letter case (a case-insensitive filesystem) which the clone's refs cannot all hold; the full run then deletes nothing, its error naming the collision and --ref-sha, and --ref-sha, stale and status fetch every other claim ref, read the rest from git ls-remote by name and sha and warn naming the collision, delete a ref a hold of this clone names, or whose bead changed since gc read it (re-read from the ledger as pulled, under the bead lock; listed under kept), delete a ref re-taken since gc read it (the delete leases the sha it read; listed under failed), delete a claim ref whose name is not a valid bead id but by --ref-sha naming its sha (otherwise it is only listed under invalid_ids, with its sha), or a valid bead id's ref by --ref-sha, wait for a bead another bops process on this machine is working on (listed under failed), delete or keep a ref whose bead could not be read, or that the command's time ran out before judging (listed under failed), write the ledger but to take bops:landing off, re-checked under the bead lock (bead, comments and, with no ref, the claim ref on the remote), or, once an orphan's ref is deleted, to take the ref's run: label off its bead and, with it, clear an assignee equal to the ref's actor (an assignee without that label stays, as it may be a hand assignment, and the entry's detail says so), only while the bead, read again under the bead lock, is not in progress (one claimed meanwhile, or assigned to someone else, keeps its display; a write that fails lists it under failed); pushed once after the deletes (a failed push is the run's error; bops sync publishes it).

Wraps: `bd dolt pull (not with --dry-run)`, `git fetch --prune refs/bops/claims/* (not with --dry-run; stale's copy otherwise)`, `stale --all-machines`, `bd show <id> --json (each ref's bead; again under the bead lock)`, `bd comments <id> --json (a reopened bead's landing ref, or a bead with bops:landing: the done release; again under the bead lock)`, `bd list --label bops:landing --all --limit 0 --json (beads carrying the label with no claim ref)`, `git ls-remote (a bead with bops:landing and no claim ref: none written since, under the bead lock)`, `git ls-remote --heads, git for-each-ref, git worktree list --porcelain and bd comments <id> --json (reap's work evidence, for an orphan or a closed bead whose ref is newer than its last ledger change; again under the bead lock)`, `forge search for <id> in titles and descriptions, as reap's, for such a ref with no other evidence (a preview before judging it; a real run under the bead lock only)`, `forge listing of the newest 100 merge requests, as reap's, beside such a search: once per preview; in a real run, with each search under the bead lock`, `git push (lease): delete the ref`, `git fetch --prune refs/bops/claims/* then git ls-remote refs/bops/claims/* (the remote's own names and shas, which decide) then git push (lease on the sha) per ref (--ref-sha, not with --dry-run; nothing else); after a collision the fetch is repeated with a negative refspec (^refs/bops/claims/<name>) for each extra name of a pair`, `bd label remove <id> bops:landing; bd update <id> --assignee '' --remove-label run:<run> (an orphan's bead, after bd show <id> --json under the bead lock); bd dolt commit; bd dolt push (once, after the deletes)`.

Output:

```json
{
  "dry_run": "bool",
  "deleted": [
    {
      "id": "string",
      "run": "string",
      "actor": "string",
      "state": "held|landing (empty when there is no claim ref: only bops:landing comes off)",
      "why": "closed|orphan|reopened|landed|invalid_id?",
      "age_minutes": "int",
      "same_machine": "bool",
      "detail": "string?",
      "label": "string? (bops:landing when gc takes that label off the bead too)",
      "run_label": "string? (the ref's run: label, when gc takes it off an orphan's bead that is not in progress)",
      "assignee": "string? (the ref's actor, when gc clears it as an orphan's bead's assignee, with its run_label)",
      "sha": "string? (the ref's sha, on a --ref-sha entry (why invalid_id): the --ref-sha entry naming it)"
    }
  ],
  "would_delete": [
    {
      "id": "string",
      "run": "string",
      "actor": "string",
      "state": "held|landing (empty when there is no claim ref: only bops:landing comes off)",
      "why": "closed|orphan|reopened|landed|invalid_id?",
      "age_minutes": "int",
      "same_machine": "bool",
      "detail": "string?",
      "label": "string? (bops:landing when gc takes that label off the bead too)",
      "run_label": "string? (the ref's run: label, when gc takes it off an orphan's bead that is not in progress)",
      "assignee": "string? (the ref's actor, when gc clears it as an orphan's bead's assignee, with its run_label)",
      "only": "string?",
      "sha": "string? (the ref's sha, on a --ref-sha entry (why invalid_id): the --ref-sha entry naming it)"
    }
  ],
  "kept": [
    {
      "id": "string",
      "run": "string",
      "actor": "string",
      "state": "held|landing (empty when there is no claim ref: only bops:landing comes off)",
      "why": "closed|orphan|reopened|landed|invalid_id?",
      "age_minutes": "int",
      "same_machine": "bool",
      "detail": "string?",
      "label": "string? (bops:landing when gc takes that label off the bead too)",
      "run_label": "string? (the ref's run: label, when gc takes it off an orphan's bead that is not in progress)",
      "assignee": "string? (the ref's actor, when gc clears it as an orphan's bead's assignee, with its run_label)",
      "sha": "string? (the ref's sha, on a --ref-sha entry (why invalid_id): the --ref-sha entry naming it)"
    }
  ],
  "failed": [
    {
      "id": "string",
      "run": "string",
      "actor": "string",
      "state": "held|landing (empty when there is no claim ref: only bops:landing comes off)",
      "why": "closed|orphan|reopened|landed|invalid_id?",
      "age_minutes": "int",
      "same_machine": "bool",
      "detail": "string?",
      "label": "string? (bops:landing when gc takes that label off the bead too)",
      "run_label": "string? (the ref's run: label, when gc takes it off an orphan's bead that is not in progress)",
      "assignee": "string? (the ref's actor, when gc clears it as an orphan's bead's assignee, with its run_label)",
      "sha": "string? (the ref's sha, on a --ref-sha entry (why invalid_id): the --ref-sha entry naming it)"
    }
  ],
  "skipped": [
    {
      "id": "string",
      "run": "string",
      "actor": "string",
      "state": "held|landing (empty when there is no claim ref: only bops:landing comes off)",
      "why": "closed|orphan|reopened|landed|invalid_id?",
      "age_minutes": "int",
      "same_machine": "bool",
      "detail": "string?",
      "label": "string? (bops:landing when gc takes that label off the bead too)",
      "run_label": "string? (the ref's run: label, when gc takes it off an orphan's bead that is not in progress)",
      "assignee": "string? (the ref's actor, when gc clears it as an orphan's bead's assignee, with its run_label)",
      "sha": "string? (the ref's sha, on a --ref-sha entry (why invalid_id): the --ref-sha entry naming it)"
    }
  ],
  "warnings": "string[]",
  "invalid_ids": [
    {
      "id": "string (invalid-id: and the id, unsafe bytes as \\xNN; past 128 bytes cut, then ...sha256- and 32 hex digits; never changes the exit status; the first 20 claim refs and the first 20 beads seen, one warning each)",
      "seen": "string[] (ref: a claim ref; ledger: an in-progress bead, or one carrying bops:landing)",
      "sha": "string? (a claim ref's sha: what --ref-sha takes to delete it)"
    }
  ],
  "invalid_ids_total": "int (every invalid id, listed or not; past 20 of either kind, one more warning says the list is cut)"
}
```

## `bops lint`

Is this bead workable?

| Arg | Type | Default | Doc |
|---|---|---|---|
| `<id>` (positional) | string |  |  |
| `--strict` | bool | `false` |  |

Never: check dependencies: a bead another open bead blocks can still answer workable: true (next leaves it out, and claim refuses it).

Wraps: `bd show <id> --json --include-comments`, `bd gate list <id> --json`.

Output:

```json
{
  "id": "string",
  "workable": "bool",
  "fails": [
    {
      "id": "string",
      "rule": "string"
    }
  ],
  "warns": [
    {
      "id": "string",
      "rule": "string"
    }
  ],
  "passes": "string[]"
}
```

## `bops sync`

Pull, heartbeat, push — with the one retry

| Arg | Type | Default | Doc |
|---|---|---|---|
| `--no-push` | bool | `false` |  |

Retry: on dolt lock, 1 time(s), after 5000 ms.

Wraps: `git fetch --prune refs/bops/claims/*`, `bd dolt pull`, `bd federation status --json (only when the Dolt remote holds no ledger: did this clone ever fetch one from it?)`, `bd update <id> --assignee <actor> --status in_progress --force, or --assignee alone on a blocked or deferred bead, with --add-label/--remove-label for the run: and hold labels, in one write (this run's live claims whose display differs)`, `bd heartbeat <id> (this run's live claims only; another run's are settled against their refs but not re-displayed or heartbeat)`, `bd update <id> --assignee '' --status open --remove-label run:<ulid> (this run's claim whose ref is gone and that nobody took)`, `bd dolt commit, then bd dolt push (up to 5 tries; a retry after a rejected push or a failed pull runs bd dolt pull first, and after a failed pull bd dolt commit before that pull)`.

Output:

```json
{
  "pulled": "bool",
  "pushed": "bool",
  "revision": "string",
  "unpublished": "int",
  "stranded_holds": "string[]",
  "lost_claims": "string[]",
  "lost_claims_detail": "object[]? (one per lost_claims id: id, holder? {actor, run, age_minutes, generation?} from the claim ref now holding it, absent when no ref does; display only; omitted when nothing was lost)",
  "deferred": "string[]",
  "warnings": "string[]?",
  "invalid_ids": [
    {
      "id": "string (invalid-id: and the id, unsafe bytes as \\xNN; past 128 bytes cut, then ...sha256- and 32 hex digits; never changes the exit status; the first 20 holds seen, one warning each)",
      "seen": "string[] (hold: a hold in this clone's run state, skipped by sync and the ledger push and left in state.json for a lead to remove)"
    }
  ],
  "invalid_ids_total": "int (every invalid id, listed or not; past 20, one more warning says the list is cut)"
}
```

## `bops session-start`

Orient a fresh agent session

| Arg | Type | Default | Doc |
|---|---|---|---|
| `--hook-json` | bool | `false` | Print the document as Claude Code SessionStart hook output ({hookSpecificOutput:{hookEventName,additionalContext}}) and always exit 0, so the harness injects it. In that context an id that is not a valid bead id shows as invalid-id: and the id, unsafe bytes as \xNN, as the terminal output shows it; --json keeps it as it is. |

Wraps: `sync --no-push, for this run's holds only (another run's stranded hold is listed, under pending_releases when it was given back and waits on its push or ref delete; nothing else of another run's is touched); its bd dolt pull ends 25 s before the 60 s budget, so the rest still reports`, `then these, which share a 5 s clock after the sync (each one not done by then is skipped, and a warning names it and, for a count, says its 0 is not one)`, `bd prime --mcp --max-memory-chars 600 (capped at 3000 bytes)`, `stale (stale_minutes; count, all machines; the old refs' beads read 100 to a bd show under a 3 s clock, so a parked claim is not counted)`, `next (count of workable)`, `bd list --label-any needs-human,needs:human --limit 0 --json (count of the beads, not closed, that wait on a person)`.

Output:

```json
{
  "mine": "string[]",
  "lost_claims": "string[]",
  "lost_claims_detail": "object[]? (one per lost_claims id: id, generation? of the claim ref now holding it; sync's detail without the ref's free-text actor and run; display only; omitted when nothing was lost)",
  "stranded_holds": "string[]",
  "pending_releases": "string[]",
  "invalid_ids": [
    {
      "id": "string (invalid-id: and the id, unsafe bytes as \\xNN; past 128 bytes cut, then ...sha256- and 32 hex digits; never changes the exit status; this run's holds, the first 20 seen, one warning each)",
      "seen": "string[] (hold: a hold in this clone's run state, skipped and left in state.json for a lead to remove)"
    }
  ],
  "invalid_ids_total": "int (every invalid id, listed or not; past 20, one more warning says the list is cut)",
  "deferred": "string[]",
  "stale": "int",
  "ready_count": "int",
  "needs_human": "int (beads, not closed, labelled needs-human: they wait on a person, and every loop skips them)",
  "synced": "bool",
  "prime": "string",
  "warnings": "string[]"
}
```

## `bops guard`

Refuse a raw bd claim, a real reap or gc, or claim --force before it runs

| Arg | Type | Default | Doc |
|---|---|---|---|
| `--file <path>` | stdin\|file |  | The shell command to check. Without --hook-json only. |
| `--hook-json` | bool | `false` | Read Claude Code's PreToolUse payload ({tool_name, tool_input:{command}, cwd}) on stdin instead (any tool whose input has a string command: the generated hook matches Bash|Monitor), and always exit 0: a refusal prints {hookSpecificOutput:{hookEventName:PreToolUse, permissionDecision:deny, permissionDecisionReason}}, anything else prints nothing, so the harness's own permission rules still apply. |

Preconditions: refuses only in a worktree with a .beads directory, or whose main checkout has one (the worktree holding the payload cwd, else the current directory), and, for a raw bd claim or a real reap or gc, whose claim lock is on (lock.mode is not none; reap and gc refuse to run without it anyway); an argument this manifest marks agents none (claim --force) is refused whatever lock.mode is (a takeover is a person's, PROCESS §12), and so is a line it cannot read (a fail-closed refusal), which may hide one; every other case allows.

Never: run bd or touch the network: its one subprocess is git rev-parse --show-toplevel --git-common-dir, to find the worktree and its main checkout, cut off after 2 s (then the directory itself is used), refuse when it cannot decide (unreadable input or config allows the command, with a warning: it fails open; a bug in the guard, a panic, counts as no hit for the one simple command it panicked on and any script read through it (sh -c, eval, a shell's heredoc; a panic settling its stdin loses only the script a cat, tee, echo or printf hands the next stage, or a group hands its commands), the rest of the line still checked (a panic splitting the line into commands skips it all), or allows the command when it comes elsewhere, each with a warning naming the bug, on stderr with --hook-json), print an allow decision, which would skip the harness's permission prompt.

Wraps: `finds bd update ... --claim, bd ready ... --claim and bd reclaim, and bops reap or bops gc (also as go run of a bops package, ., or .go files, after any go -C <dir>) with a --dry-run that is not true (--dry-run=false, =0, =f, any value strconv.ParseBool does not read as true, an unexpanded variable included, or --dry-run followed by a false word; the last --dry-run wins; a real run is a person's, PROCESS §12), and any argument this manifest marks agents none (claim --force) set by a value strconv.ParseBool does not read as false (--force, --force=true, -force, --force=$F, --force followed by any word; the last wins, so --force=false is allowed; a takeover is a person's, PROCESS §12), in each simple command (after ;, &&, ||, |, subshells, command substitution, also inside double quotes, leading assignments and wrappers such as env, timeout and stdbuf, sh -c and eval, { } groups, and the script a shell with no -c reads on stdin from a heredoc or here-string, a group's redirect or pipe, or a plain cat or tee, echo or printf before it in a pipe: bash <<EOF, sh -s <<EOF, { sh; } <<EOF, cat <<EOF | tee log | sh, echo ... | sh, sudo -s <<EOF; a double-quoted substitution of one of those stands for its output, so bash -c "$(cat <<'EOF' ...)" is read), skipping quoted text (a quoted word that looks like a redirect is a word), comments, other heredoc bodies (but not the command substitutions of an unquoted one), shifts inside (( )), --help calls and a preview; $'...' and $"..." quoting are decoded as bash does (a NUL ends $'...', though zsh's eval keeps what follows); variables (except a command name a variable builds, read with the value a straight-line assignment gave it and refused on a line with a bd or bops word where unknown, and $1 and $@ in the string of an sh -c from the words after it), aliases, brace expansion, sourced scripts, script files, a program that runs bops itself (the Clojure binding), the output of any other program, a group or function, or an unquoted substitution, and the stdin of a loop or an if or case body are not read; a script a shell reads from a file descriptor other than stdin (sh <&3, sh </dev/fd/3) or from a path the guard cannot expand that may be stdin or a descriptor is refused, and xargs -I reads its quotes, backslashes, -0 and -d; reading is budgeted at 16 runes per input byte, each nesting level below the command line's own scripts and substitutions with its own share; past a level's share, its further reads are allowed unread`.

Output:

```json
{
  "refused": "bool",
  "matched": "string (what was found: bd update --claim, bd ready --claim, bd reclaim, bops reap --dry-run=false, bops gc --dry-run=false or bops claim --force; empty when none)",
  "use": "string (the bops command to run instead; empty unless refused)",
  "reason": "string (the refusal the agent sees; empty unless refused)",
  "warnings": "string[]"
}
```

## `bops doctor`

Can the claim lock work against its remote (lock.remote, default origin)?

Never: write a claim ref or the ledger, leave its probe ref behind silently (a failed delete is a warning naming the command).

Wraps: `origin: git remote get-url <lock.remote>`, `fetch: git ls-remote <lock.remote> refs/bops/claims/*`, `push: git push --dry-run (create-only) refs/bops/doctor/<nonce>`, `lock: git push (create-only) refs/bops/doctor/<nonce>, then a second create-only push that must be refused`, `git push (lease): delete the probe ref`, `dolt_remote: bd dolt remote list --json (a Dolt remote on the lock remote's repository, else remote_mismatch)`, `auto_commit: bd config get dolt.auto-commit --json: a policy other than on (batch or off) is a warning, since every ledger push runs bd dolt commit, which publishes the store's whole working set, and a value bd cannot give is a not-checked warning, neither a failed check`, `ledger_commits: bd flatten --dry-run --json, which only counts: more than 2000 Dolt commits is a warning naming the count and the squash steps in PROCESS §8, and a count bd cannot give is an unknown-count warning, neither a failed check; doctor never squashes`, `blocking_labels: bd list --all --include-gates --limit 0 --json, once, when blocking_labels are set: a label no bead carries, matched exactly, is a warning, and a list bd cannot give is a not-checked warning, neither a failed check`, `git log -1 -- bops/ and git merge-base --is-ancestor, only in bops's own source checkout: a binary built before the last bops/ commit is a warning, not a failed check`, `bops_version: only when .bops.json sets min_bops: this bops older than it fails (bops_too_old), and a build with no version is a warning`, `ledger_conflict: only when this clone's state directory records a ledger pull that stopped on a merge conflict needing a person (read, never pulled): fails with ledger_conflict, the beads and the runbook in next`, `ledger-pull-failed.json in the state directory (read only): a claim's failed ledger pull is a warning`, `bd federation status --json, lock.mode ref only and only after the remote checks pass (fetches each Dolt remote; only one on the lock remote's repository counts): a ledger ahead of (unpublished), diverged from, uncommitted against, or not countable against it is a warning, saying whether the counts are from now or the last fetch`.

Output:

```json
{
  "remote": "string",
  "probe_ref": "string",
  "checks": [
    {
      "id": "origin|fetch|push|lock|dolt_remote|bops_version|ledger_conflict",
      "status": "ok|fail|skip",
      "detail": "string",
      "code": "string?",
      "next": "string?"
    }
  ],
  "failed": "string[] (any entry: exit 1, code from the first failure)",
  "warnings": "string[]"
}
```

## `bops gates`

What is blocking this bead's path?

| Arg | Type | Default | Doc |
|---|---|---|---|
| `<id>` (positional) | string |  |  |

Wraps: `bd gate list <id> --all --json (satisfied: the gate is closed)`, `bd dep list <id> --json (blocking_deps: open blocks-type deps that are not gates; parent-child is not one)`.

Output:

```json
{
  "gates": [
    {
      "id": "string",
      "type": "string",
      "on": "string",
      "satisfied": "bool"
    }
  ],
  "blocking_deps": "string[]"
}
```

## `bops deps`

Blockers, dependents, longest path

| Arg | Type | Default | Doc |
|---|---|---|---|
| `--engine` | enum: bd \| cte \| graph | `bd` |  |
| `<id>` (positional) | string |  |  |
| `--path` | bool | `false` |  |
| `--transitive` | bool | `false` |  |

Wraps: `bd list --all --include-gates --limit 0 --json (engine=bd: one call; the graph is the beads not closed, joined by blocks, conditional-blocks and waits-for edges; parent-child is not one; a blocker the list hides counts as open)`, `depth and critical_path: the longest chain of open beads ending at <id>, by Kahn's algorithm in Go; a cycle among the beads <id> waits on exits 1 naming it`, `bd sql --json <recursive CTE> (engine=cte: needs bd in server mode and exits 1 on an embedded ledger; one query for the closure and the longest chain to each bead, and a second only to name a cycle; Go walks the chain with engine=bd's tie-break, so the answer is engine=bd's)`, `engine=graph: reserved, exits 1 as not implemented`.

Output:

```json
{
  "blocks": "string[]",
  "blocked_by": "string[]",
  "critical_path": "string[]?",
  "depth": "int"
}
```

## `bops history`

What happened to this bead, or lately on the ledger?

| Arg | Type | Default | Doc |
|---|---|---|---|
| `<id>` (positional) | string? |  | List this bead's events, oldest first. Without it: the whole ledger's, newest first. |
| `--limit` | int? |  | At most this many events, the newest in the window; 0 is all. Default 50 without an id, all with one. |
| `--since` | duration? |  | Only events no older than this, such as 72h. Default 24h without an id, any age with one; 0 is any age. |

Never: write the ledger, a ref or run state, fetch or pull: it shows what this clone's ledger holds, so run sync first for other machines' events, read events.jsonl, which never leaves its machine.

Wraps: `with an id: bd comments <id> --json`, `without one: bd list --all --limit 0 --json, then bd show <id>... --json --include-comments for every bead with comments, 100 to a call (a comment does not change its bead's updated_at, so none can be skipped as old); a call that fails is a warning, unless all do`.

Output:

```json
{
  "events": [
    {
      "id": "string",
      "at": "string (when it happened: the comment's created_at, or a late-recorded claim's own claimed_at)",
      "event": "claimed|note|landed|released",
      "run": "string",
      "actor": "string? (claimed only)",
      "machine": "string? (claimed only)",
      "takeover": "string? (claimed: the run it was taken over from)",
      "resumed": "string? (claimed: the run it was resumed from)",
      "reason": "string? (released)",
      "ref": "string? (landed)",
      "sha": "string? (landed)",
      "recorded_at": "string? (claimed: when a later sync recorded it, if not at the time)"
    }
  ],
  "omitted": "int (events in the window that limit left out)",
  "warnings": "string[]"
}
```

## `bops version`

Report bops, contract, and detected bd

Wraps: `bd version --json`.

Output:

```json
{
  "bops": "string",
  "contract": "int",
  "bd": "string",
  "backend": "string",
  "revision": "string (the commit this binary was built from; empty when the go command recorded none)",
  "modified": "bool (built from a tree with uncommitted changes)",
  "revision_time": "string (that commit's time, RFC 3339; empty with no revision)"
}
```

