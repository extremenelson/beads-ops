# How to set up the claim lock

Get `bops claim` to guarantee that only one agent, on any machine, holds a bead at a time, and confirm it with `bops doctor` before the first claim.

`bops` keeps ownership in one git ref per claimed bead, `refs/bops/claims/<id>`, on your git remote. A claim is a create-only push, so of two machines racing for one bead exactly one push succeeds. The ledger's assignee and `run:` label only display what the ref decided. [ARCHITECTURE.md](ARCHITECTURE.md#the-claim-lock) explains why; [SPEC §3.0](../SPEC.md#30-the-claim-lock-ownership) is the definition.

## Pick a mode first

| Your setup | Mode | Do this |
|---|---|---|
| More than one machine (or developer) shares the ledger | `ref` (the default) | Steps 1-4 below |
| One machine only, with or without a remote | `none` | [Single-machine ledger](#single-machine-ledger-lockmode-none) |

`lock.mode: none` only keeps worktrees of one clone apart. If a second machine might ever claim beads on this ledger, use `ref`.

## Prerequisites

- `bops` installed on **every** machine that will claim, from the same release. An older `bops`, or a raw `bd update --claim`, doesn't see the lock and can take a bead someone holds.
- `bd` 1.3 or later, the same version on every machine.
- A git remote that accepts pushes to custom refs under `refs/bops/` with `--force-with-lease`. GitHub has been measured. A forge that rejects them shows up as `lock_unsupported` in step 3.
- Push access to that remote from every machine.
- Exactly one push URL on the lock remote. A remote whose `remote.<name>.pushurl` is set more than once (or, with no pushurl, whose `url` is) makes one `git push` go to each URL in turn, which would be several arbiters for one claim, so `bops doctor` fails it and `claim` refuses it with `lock_unsupported`, naming the URLs. `git remote get-url --push --all <remote>` lists them.

## 1. Point the ledger at the same repository as the lock

The lock remote (`origin` unless you set [`lock.remote`](reference/configuration.md#lockremote)) must be the repository the Dolt ledger syncs with. Check both:

```bash
git remote get-url origin
bd dolt remote list
```

If `bd dolt remote list` shows nothing, add the Dolt remote on the same repository:

```bash
bd dolt remote add origin <the URL git printed>
```

`bd` stores it with a `git+` prefix (`git+https://…`, `git+ssh://…`, `git+file://…`). That's expected.

If your shared remote isn't called `origin`, tell `bops` in the committed `.bops.json`:

```json
{ "lock": { "remote": "upstream" } }
```

## 2. Publish the ledger

The other machines need the ledger before they can claim from it:

```bash
bd dolt push
```

On each other machine, clone the repo and run `bd bootstrap` ([MULTI-DEV-PLAN Phase 2](MULTI-DEV-PLAN.md#phase-2--onboard-every-developer-and-every-machine-15-minutes-per-machine)).

## 3. Run `bops doctor` on every machine

```bash
bops doctor
```

`doctor` runs the first five checks below in order, and adds the last two only when they apply. It writes nothing to the ledger, and its one write to the remote is a probe ref that it deletes again.

| Check | What it proves |
|---|---|
| `origin` | the lock remote exists in this clone |
| `fetch` | this machine can read `refs/bops/claims/*` from it |
| `push` | the remote has one push URL (more than one fails with `lock_unsupported`, `detail` naming each) and accepts a push from this account (dry run, so it does not cover the ref rules or hooks only a real push meets) |
| `lock` | a create-only push to `refs/bops/doctor/<nonce>` succeeds and a second one is refused, which is the property the lock depends on |
| `dolt_remote` | a Dolt remote points at the same repository |
| `ledger_conflict` | listed only when it fails: this clone's last ledger pull stopped on a merge conflict that needs a person, and no pull has succeeded since (read from the record the command that met it left; doctor does not pull) |
| `bops_version` | listed only when `.bops.json` sets [`min_bops`](reference/configuration.md#min_bops): this `bops` is new enough |

A healthy run (`--json`, trimmed):

```json
{
  "ok": true,
  "failed": [],
  "checks": [
    { "id": "origin", "status": "ok", "detail": "origin is git@github.com:you/repo.git" },
    { "id": "fetch", "status": "ok", "detail": "read refs under refs/bops/claims/ from origin" },
    { "id": "push", "status": "ok", "detail": "origin accepts a push from this account (dry run, nothing written)" },
    { "id": "lock", "status": "ok", "detail": "wrote and deleted the probe ref refs/bops/doctor/1c4a781864c6 on origin: a create-only push succeeded and a second one was refused" },
    { "id": "dolt_remote", "status": "ok", "detail": "a Dolt remote is on the same repository as origin" }
  ]
}
```

Warnings do not change the exit code. One to act on before the first claim: `dolt.auto-commit is batch, not on` (or `off`). Every ledger push `bops` makes commits the store's whole Dolt working set first, so under that policy other bd writes not yet committed are published with it; run `bd config set dolt.auto-commit on` and unset `BD_DOLT_AUTO_COMMIT` ([PROCESS §8](PROCESS.md#8-multi-machine-and-offline)).

Exit 0 means the lock will work from this machine. Any failure exits 1, and the failing check carries a `code` and a `next` line with the fix. Later checks are `skip` when an earlier one fails.

## 4. Prove the lock with two clones

File a test bead on machine A and sync both machines, so that both ledgers have it:

```bash
# machine A
bd create "Test the claim lock" -t task -p 4 --acceptance "one claim wins"
bops sync
# machine B
bops sync
```

Without that sync, machine B's claim fails with `no issues found` and exits 1. Now claim the bead from both, using the id `bd create` printed (`shr-d10` here). One wins:

```bash
# machine A
bops claim shr-d10 --json | jq '{outcome, ok}'
```

```json
{ "outcome": "claimed", "ok": true }
```

```bash
# machine B
bops claim shr-d10 --json; echo "exit=$?"
```

```json
{
  "command": "claim",
  "contract": 1,
  "id": "shr-d10",
  "ok": false,
  "outcome": "lost",
  "holder": { "actor": "alice", "age_minutes": 0, "run": "01M7AWP55YNR97RWZJ0TB1XQDK" },
  "run": "01M7AWP88BXMHA61GAF5EH0V83"
}
exit=3
```

Read the ref itself to see who holds the bead:

```bash
git fetch origin "+refs/bops/claims/shr-d10:refs/bops/seen/shr-d10"
git log -1 --format=%B refs/bops/seen/shr-d10
```

```
run=01M7AWP55YNR97RWZJ0TB1XQDK
actor=alice
machine=laptop
state=held
gen=1
nonce=28d281cb2d746f70b5c63f8c7cc0134a
at=2026-11-13T16:43:38Z
```

In zsh, write `${ID}` rather than `$ID` before a `:` in that refspec: zsh reads `$ID:r` as a filename modifier.

Then, on machine A, give the bead back and delete it: `bops release shr-d10 --reason scope`, `bd delete shr-d10 --force`, `bops sync`.

## Single-machine ledger (`lock.mode: none`)

Add this to the committed `.bops.json`:

```json
{ "lock": { "mode": "none" } }
```

Then:

```bash
bops doctor --json | jq '[.checks[] | {id, status}]'
```

```json
[
  { "id": "origin", "status": "skip" },
  { "id": "fetch", "status": "skip" },
  { "id": "push", "status": "skip" },
  { "id": "lock", "status": "skip" },
  { "id": "dolt_remote", "status": "skip" }
]
```

Every check is skipped, naming `lock.mode`, and `doctor` exits 0. Every other command adds the warning `lock.mode is none: claims are decided by this machine's ledger alone, …`. With no Dolt remote, `claim`, `release`, `land`, `sweep`, `sync` and `session-start` skip publishing and warn `no Dolt remote: ledger not published` instead of failing.

Only `.bops.json` can set `none`. A user config file or `BOPS_LOCK_MODE=none` is rejected unless the repo file already says `none` ([why](reference/configuration.md#lockmode)).

## Verification

- `bops doctor` exits 0 on every machine that will claim.
- A claim from a second clone of a bead that's already held returns `outcome: lost` and exits 3.
- `git ls-remote origin 'refs/bops/claims/*'` lists one ref per bead currently held or landing.

## Troubleshooting

These are the failures `doctor` reports, with the `next` text it prints. Stuck claims after setup (a crashed holder, an orphan ref, a stranded hold) are in the [PROCESS.md §12 recovery runbook](PROCESS.md#12-recovery-runbook-bops-ledgers).

| Failing check, `code` | Cause | Fix |
|---|---|---|
| `origin`, `no_origin` | No git remote has the lock remote's name | `git remote add origin <url>`, or set `lock.remote` (or `BOPS_LOCK_REMOTE`) to the remote beside the Dolt ledger |
| `fetch` or `push`, `git_auth` | The remote refused this machine's credentials, or refused this user access (a gitolite `DENIED`, or a project GitLab says it cannot find) | Fix SSH keys or the credential helper, get this user access to the repository (read access for `fetch`, write access for `push`), correct a misspelled repository path in the remote's URL (for `push`, each of its push URLs, which `git remote get-url --push --all origin` lists), or, behind a GitLab IP restriction, connect from an allowed network; `git ls-remote origin` (for `fetch`) or `git push --dry-run origin HEAD` should work without a prompt. For `push`, at a push URL that `detail` also names as refusing the probe ref, act on the reason `detail` gives, checking that URL with `git ls-remote <url> <probe ref>` (the ref `next` names) |
| `lock`, `git_auth` | The `push` check's dry run passed, but the probe's real push was refused: the credentials stopped working in between (expired, revoked, or a flaky credential helper), or the remote checks write access only on a real push, which a dry run does not make. A hook refusing `refs/bops/*` for this user reads as `lock_unsupported` | Fix the credentials or get this user write access to the repository, then rerun `bops doctor` |
| `fetch`, `push` or `lock`, `unreachable` | Network or host down, or the forge refused for a passing reason, named in `detail` (for `lock`, also a server hook's rejection naming one): a rate limit, a maintenance window, or a temporarily read-only repository or GitLab instance (all but the first refuse only pushes); for `push`, also a push URL that refused the probe ref in the dry run, which `detail` names with git's reason | Retry once you can reach the remote; for a named refusal, wait it out and rerun `bops doctor`; for a push URL that refused the probe ref, act on the reason `detail` gives, checking that URL with `git ls-remote <url> <probe ref>` (the ref `next` names) |
| `fetch`, `push` or `lock`, `forge_refused` | The forge refused for a reason, named in `detail`, that lasts until a person acts: a disabled repository or an IP allow list, and for `push` and `lock` also an archived one; `lock` includes a server hook's rejection naming such a reason | Do not retry: connect from a network the IP allow list permits, or point `origin` at a repository that is not disabled (or archived). For `push`, at a push URL that `detail` also names as refusing the probe ref, act on the reason `detail` gives, checking that URL with `git ls-remote <url> <probe ref>` (the ref `next` names) |
| `lock`, `lock_unsupported` | The forge rejects pushes to `refs/bops/*` | Check branch/ref protection rules on the forge. There's no fallback |
| `push`, `lock_unsupported` | The lock remote has more than one push URL (`detail` names them), so a claim would have several arbiters. `claim` refuses the same remote | Leave one: `git remote get-url --push --all <remote>` lists them, `git remote set-url --delete --push <remote> <url>` removes one (with no pushurl set, the extra `url` values are the push URLs), then rerun `bops doctor` |
| `dolt_remote`, `remote_mismatch` | No Dolt remote, or it points at a different repository | `bd dolt remote add origin git+<the lock remote's URL>`, or set `lock.mode: none` in `.bops.json` for a one-machine repo |
| `ledger_conflict` | A bead was deleted on another machine while this clone changed it, or both changed it, so every pull and push from this clone fails | Follow `next`: the exit-2 runbook in [MULTI-DEV-PLAN §6](MULTI-DEV-PLAN.md#exit-2-runbook-merge-conflict). `--strategy theirs` keeps the delete, `--strategy ours` brings the bead back without its labels and comments; for a bead changed on both sides, `theirs` keeps the remote's values where both changed it and `ours` this clone's, so save the side you drop first (`bd show <id> --json` here before `theirs`, or on the clone that made the remote's change before `ours`); `bd dolt commit`, then `bops sync` clears the check |
| `bops_version` fails, `code: bops_too_old` | This `bops` is older than `min_bops` in `.bops.json` | Run the `go install` command in `next` ([min_bops](reference/configuration.md#min_bops)) |
| Exit 1 before any check runs, `code: bad_config` | A bad `.bops.json`, user config or `BOPS_*` value | Fix the named file or variable ([validation](reference/configuration.md#validation)) |

Never run `bd reclaim` (by hand or on a timer) on a ledger that uses the lock. It ignores claim refs and would hand out beads someone still holds. For Claude Code agents, merge [`guard-hooks.json`](../bindings/claude-code/guard-hooks.json) into `.claude/settings.json`: `bops guard` then refuses `bd reclaim`, `bd update --claim` and `bd ready --claim`, an agent's real `bops reap` or `bops gc` (`--dry-run=false`) and an agent's `bops claim --force`, each a person's decision, before they run ([command reference](COMMANDS.md#bops-guard)).

## Related

- [Configuration reference](reference/configuration.md): `lock.mode`, `lock.remote`, `stale_minutes`.
- [Command reference: `bops doctor`](COMMANDS.md#bops-doctor).
- [MULTI-DEV-PLAN.md](MULTI-DEV-PLAN.md): the full multi-machine rollout this step belongs to.
