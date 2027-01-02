# Claim recovery reference

The exact rules behind `stale`, `status`, `reap`, `gc`, `claim --force`, `claim --resume` and the repairs `sync`, `sweep`, `land` and `release` make.

To fix a stuck claim, start with the [recovery runbook](../PROCESS.md#12-recovery-runbook-bops-ledgers) (PROCESS §12). It gives the steps. Come here when a command's answer needs explaining. Flags, outcomes and output fields are in the [command reference](../COMMANDS.md).

- [What counts as stuck](#what-counts-as-stuck): orphan, parked, how a claim is aged, which run it names
- [The status board](#the-status-board)
- [What these views trust](#what-these-views-trust)
- [What agents may run](#what-agents-may-run)
- [What a takeover returns](#what-a-takeover-returns)
- [How reap judges a claim](#how-reap-judges-a-claim): the evidence that keeps one, forge searches, merge times
- [Releasing claims with reap](#releasing-claims-with-reap): pins, skipped claims, what the real run checks
- [How gc judges a ref](#how-gc-judges-a-ref): closed beads, orphans, landings, the real run
- [Ids and names that are not safe to paste](#ids-and-names-that-are-not-safe-to-paste)
- [Machine identity](#machine-identity)
- [Reruns and operation ids](#reruns-and-operation-ids)
- [Releases that did not finish](#releases-that-did-not-finish)
- [Ledger conflicts](#ledger-conflicts)
- [Beads closed, parked or reopened under a claim](#beads-closed-parked-or-reopened-under-a-claim)

## What counts as stuck

`bops stale` lists claims idle longer than `--older-than` (default 2h), with their actor, age and `same_machine`. It also lists claim refs that have no matching claim on the ledger. `stale`, `status` and `gc` share one rule for telling these apart.

### Orphan or parked

- **Orphan** (`orphans`): a held claim ref, over the same age, whose bead shows no claim on the ledger. `bops gc` deletes the ref if the bead shows no work.
- **Parked** (`parked`, with the bead's `status`): the bead is `blocked` or `deferred` and still carries the ref's `run:` label, because a person parked a held bead. It is still held. Its holder releases it, and `bops gc` keeps it.

Only `blocked` and `deferred` count as parked, because those are the statuses `bops sync` leaves as a person set them. Only the `run:` label counts as the claim. The ref's actor as assignee alone may be a hand assignment, not the run that wrote the ref, so that bead's ref is an orphan like any other.

A bead in any other status that still carries the claim is an orphan too: `open` after a plain `bd close` and reopen, set `open` by hand with the assignee left, or in a custom status a team defines.

Neither `stale` nor `gc` ages a parked claim out. If its holder is gone, ask them, or the bead's owner, to release it. When they cannot, a lead clears it ([who may take over what](../PROCESS.md#12-recovery-runbook-bops-ledgers)).

### How a claim is aged

- Age comes from the claim ref, which `note` and `renew` refresh.
- A claim with no ref is aged from the ledger.
- Offline, `stale` uses the refs from the last `sync` and says so in `warnings`.
- `--all-machines=false` keeps to this machine.

### Which run a claim names

A claim with a ref names the ref's run. A claim with no ref can carry several `run:` labels. `stale`, `status` and `reap` then report the first of these that exists, whatever order `bd` lists the labels in:

1. The shell-safe label that a `bops:claimed` comment names (the newest such comment's).
2. The newest label that is a bops run (a ULID, as bops writes it) dated no more than 15 minutes ahead of this machine's clock.
3. The newest bops run.
4. The lexically largest shell-safe label.
5. The largest label.

So a hand-written label such as `run:zzz`, or a ULID-shaped one dated in the future such as `run:7ZZZZZZZZZZZZZZZZZZZZZZZZZ`, does not displace a real bops run.

Such a claim is `same_machine` when any of its labels is a run of this clone, or has a `bops:claimed` comment naming this machine.

A run that is empty or `-` names no run, since bops never writes either. It is never a run of this clone, no `bops:claimed` comment makes it `same_machine`, and `bops status` takes no machine or age from one.

### Beads that could not be read

- `stale` and `status` read the beads behind refs 100 to a `bd show`, so many leftover refs of closed beads do not outrun the command's budget.
- A bead that cannot be read, or is not read before the command's time runs out, leaves its ref under `orphans` with `unread` true and a warning that it may be parked.
- `session-start`'s `stale` count reads these beads too, under a 3-second clock (a `bd` stopped at it may take 5 seconds more to exit). It leaves a parked claim out. A ref whose bead it did not read is counted, with a warning.

## The status board

`bops status` shows every claim on every machine, joined from the claim refs and the ledger, one row per bead. It writes nothing. At a terminal it prints a table, with `*` marking this machine; piped, it prints JSON.

| `state` | Means |
|---|---|
| `live` | Held and recently refreshed. Also a held ref of a closed bead that is younger than `stale_minutes` and was written after the bead's last ledger change, allowing 15 minutes for clock skew |
| `stale` | Idle past the window, as `stale` judges it |
| `landing` | Released as `done`, bead not closed yet. The ref decides, over the `bops:landing` label. Also a landing ref of a closed bead that is that recent |
| `orphan`, `parked` | As [above](#orphan-or-parked). An `orphan` row may still be one `gc` keeps: see its `kept` detail |
| `closed` | A held or landing ref whose bead is closed. `bops gc` deletes it unless it finds work |
| `unknown` | It cannot be judged (below) |

A claim is `unknown` when:

- the ref's `at` is unreadable or in the future (`gc` keeps a closed bead's ref like that);
- the ref's state is unreadable;
- it has no ref and its ledger time is in the future;
- it has no ref and its comments could not be read.

**Times.** `age_minutes` counts from the run's `bops:claimed` comment. `idle_minutes` is the age `stale` measures. `last_note_minutes` counts from the newest `bops note` by the claim's run, or by any run when the claim's run is unknown.

**Branch and merge request.** `branch` and `mr` appear when they can be inferred, the way [a takeover's `previous`](#what-a-takeover-returns) infers them. The forge is not asked. A row for a ref outside the in-progress list takes its title and touches from its bead. A parked or closed row takes its `mr` from there too; an orphan's does not, since its bead may carry an earlier claim's.

**Filters.** `--mine` keeps to claims made on this machine. `--stale` keeps to stale, orphan, parked, closed and `unknown` claims. `--older-than` sets the window as for `stale`.

**When a read fails:**

- A comment read that fails leaves its fields empty, with a warning. Once the command's time runs out it reads no more comments and says how many it left.
- A branch listing that fails leaves out only its own names, with a warning.
- Under `lock.mode none`, or when the claim-ref fetch failed, only local branches, last-fetch remote branches and worktrees are listed.
- A batch of 100 beads that fails is read one bead at a time. If that fails too, each is judged from its ref alone, with a warning.

## What these views trust

Anyone who can write to the ledger is trusted, and so is anyone who can push claim refs to the lock remote. Neither is authenticated ([SPEC §3.0](../../SPEC.md#30-the-claim-lock-ownership)).

### `same_machine` is display only

`stale` and `status` count a claim as this machine's when either is true:

- one of its runs (for a claim with no ref, any of its `run:` labels) is a run of this clone;
- a `bops:claimed` comment for one of them names this machine.

`status` also does so when the claim's ref names this machine. `reap` reports `same_machine` as `stale` does. `gc`'s comes from this clone's runs alone. `status` takes `age_minutes`, and `machine` when the ref names none, from the run's newest `bops:claimed` comment.

So anyone with ledger write access can add such a comment, or a `run:` label, and make another person's claim show as this machine's. That affects:

- `same_machine` on `stale`'s claims, and so `stale --all-machines=false` (its orphans and parked refs are marked by this clone's runs alone);
- `status --mine`;
- `reap`'s output, in its preview and in a real run's lines.

No write uses `same_machine`, or the machine a `bops:claimed` comment names, to decide anything. The claim ref says who holds a claim. For a claim with no ref, the ledger's `run:` labels and assignee do. `reap`, `gc` and `next` judge every machine's claims.

`bops reap --dry-run=false` without `--only` releases every stale claim made through bops that shows no work, whatever its `same_machine`. (A claim made outside bops is kept until `--only` names it.) So release a claim by naming it, with `--only <id>@<run>` from the preview, after checking its holder's actor and run.

### Comments as evidence

Some writes do read comments, and a ledger writer can sway them:

- `reap` keeps a claim for a merge request that a comment links. For a merged merge request, it times the claim from its run's `bops:claimed` and `bops:released` comments.
- A claim with no ref is aged from its comments as well as the ledger.
- `gc` deletes a landing ref, and takes `bops:landing` off, on the word of a `bops:released reason=done` comment ([the exact rule](#landing-refs)).

### Claim refs

`gc` and `reap` act on the actor and run a ref names:

- `gc` deletes the ref. On a bead not in progress that carries that run's `run:` label, it takes the label off and clears that actor as assignee.
- `reap` takes over and releases that run.

So anyone with push access to the lock remote can write a ref that points them at someone else's claim display.

## What agents may run

Every takeover is a person's decision. An autonomous loop never forces, resumes or deletes a claim.

| Command | Generated skills | MCP tools |
|---|---|---|
| `claim --force` | Not listed | `claim` does not take it, and refuses `force: true` |
| Real runs of `reap`, `gc`, `sweep` | Listed as `preview`; the agent is told to leave the real run to a person | Served read-only without `--enable-writes`; refuse `dry-run: false` |

`sweep`'s real run closes beads. It belongs to a person, or to a scheduled job or orchestrator at the CLI.

The skills are instructions, not enforcement: an agent with a shell can still type any of these commands.

### What the Claude Code guard refuses

The opt-in [`guard-hooks.json`](../../bindings/claude-code/guard-hooks.json) hook runs `bops guard`, which refuses:

- **While the claim lock is on:** raw claims, and `bops reap` or `bops gc` with `--dry-run=false`, `--dry-run false`, `=0`, `=f` or any other `--dry-run` value that is not true. It names this rule and the preview to run instead.
- **In any lock mode:** every argument the manifest marks `agents: none`, with the reason and the command to hand a person. Today that is `claim --force`; one marked later is covered without a guard change. Any spelling that sets it counts: `--force`, `--force=true`, `-force`, quoted, `$'--force'`, or a value that is not false.
- **In any lock mode:** a line it cannot read, which may hide such an argument.

It allows `--force=false`. It allows `claim --resume`, because `bops` itself refuses resuming another actor's landing. It allows `sweep`, because its real run may be a scheduled job's or orchestrator's.

It is a reminder for an agent that forgot, not a sandbox. It does not expand variables, aliases or brace lists, or read script files or programs that run `bops` themselves (the Clojure binding), so a real run or `--force` spelled through one is not seen.

### What an agent hands over

An agent that finds claims to release, refs to delete or beads to close gives a person the command to run at the CLI, built from the preview:

| To | Command | `<only>` from |
|---|---|---|
| Release claims | `bops reap --dry-run=false --only <only>,<only>` | each `would_release` entry's `only` |
| Delete refs | `bops gc --dry-run=false --only <only>,<only>` | each `would_delete` entry's `only` |
| Close landed beads | `bops sweep --dry-run=false --only <only>,<only>` | `would_close_only` |

Use the entry's `only` as it is. Do not build `<id>@<run>` from the `run` field: a run label is ledger text anyone with write access can set, so `only` pins a run only when it is shell-safe and is the bare id otherwise.

### What a sweep pin covers

The real `sweep` pulls the ledger first and re-checks each named bead, its PR's merge state included. So it closes only what the person approved.

- Each `would_close_only` entry is `<id>@<sha>`, the latest landed sha the preview judged. Each names a valid bead id; sweep lists any other under `invalid_ids`.
- A named bead no longer closable is listed under `pending`, and one it cannot judge under `unknown`. Either exits 3.
- A bead resumed and landed again since the preview (another machine's PR, say, merged by then) is listed under `pending` with a warning. It is not closed through a landing the person never saw.
- The pin names the commit, so the same sha landed again under another ref still matches.
- The pin does not cover the PR itself, which can change after `bops land`. When it merged at a commit other than the landed sha, `sweep` warns with both commits, in the preview and the real run, and still closes the bead. Check that what was added was reviewed. A rebase of the PR's branch gives the same warning.
- An entry is the bare id, with a warning, when that landed sha is not a lowercase hex commit id (it is ledger text). A bare id names the bead, not its landing, and closes it once its latest landing has merged.

## What a takeover returns

`claim --force` answers with `previous`:

| Field | Holds |
|---|---|
| holder | the old actor, run and minutes idle |
| `last_note` | the `NEXT:` or `BLOCKER:` paragraph (else the last paragraph) of the old run's newest `bops note`, or of the newest note by any run when it wrote none |
| `note_run` | the run that note's header names |
| `branch` | a branch whose name carries the whole bead id (not a child's `<id>.N`), one on a remote first |
| `mr` | the newest landed ref, else the newest merge request URL in the bead's comments or notes |

Your current checkout's branch counts only once it is on a remote. A fresh branch you made in another worktree is not told apart.

Read these beside the bead text, not instead of it. `branch` and `mr` are inferred, and all of it is ledger text anyone who can comment on the bead can write.

Each field is read best effort, once the takeover is done and the bead lock let go:

- One that cannot be read is empty, with a warning.
- No branch is looked up under `lock.mode none`.
- A branch listing that fails (an unreachable remote, say) is a warning naming it. `branch` then comes from the listings that answered: the other remote, local branches, and remote-tracking ones as of the last fetch.

At a terminal they print as `previous_*` lines, with `previous_note_run` only when the note is not the old run's.

### What the old holder sees

- Its next `bops sync` or `session-start` lists the bead in `lost_claims` and drops it. `lost_claims_detail` gives the new claim's `holder` and `generation` (`session-start` gives its `generation` only).
- Its next `note`, `land` or `release` returns `lost` and writes nothing. A refused note's text is kept at `saved_to`.
- `holder` in that answer carries the new claim's `generation`. It is normally higher than the one the old claim answered, and is omitted when an older bops wrote it. `outcome` decides, not the number.

`bops status` shows each claim ref's `generation` too.

## How reap judges a claim

`bops reap` checks each claim `bops stale --all-machines` lists for work. It keeps a claim that shows any of the following, and lists what it found:

- **A `needs-land` label.** Work was left in a worktree, possibly on the holder's machine.
- **A merge request on the bead**, or a landed ref ([what counts](#merge-requests-on-the-bead)).
- **A hold of a live worktree** of this clone.
- **A branch or worktree directory** whose name carries the bead id ([matching](#branch-names)).
- **A merge request on the forge**, for a claim with nothing above ([the search](#merge-requests-on-the-forge)).
- **No bops run at all.** A claim made with plain `bd` is aged from the ledger only, so it is kept unless `--only` names it. It has no claim ref and no shell-safe `run:` label: none, or only empty, `-` or other unsafe ones. A claim whose ref names no run (none, or `-`) is kept the same way, though aged from its ref.

It cannot see worktrees on other machines, or in other clones on this one. Work left uncommitted there is not evidence, so check the holder's machine first if you can.

### Merge requests on the bead

These count, in the bead's notes, description, acceptance criteria or comments:

- a merge request URL, with or without its scheme (`github.com/o/r/pull/12`);
- `PR #128`, `MR !45`, `pull request #128` or `merge request !45`;
- a GitLab `!45` or `g/p!45`, at the start or after a space, punctuation, a quote or markdown markup.

`#128`, bare or as `o/r#128`, does not count: it is as often an issue.

### Branch names

A branch counts when it is on the lock remote, on `origin`, local, or checked out in a worktree of this clone. A worktree directory counts too, since a detached worktree has only its directory. Branches on other remotes, such as a fork, count as of their last fetch.

The name must carry the whole id, its part after the prefix, or a parent's. A part after the prefix that has no letter and is under three digits does not count with a dot on both sides:

| Bead | Matches | Does not match |
|---|---|---|
| `bops-12` | `fix/12`, `fix/12.wip`, `release-12` | the version in `foo-1.12.0` |
| `bops-12.3` | `feat/12.3.wip` | |

So keep the bead id verbatim in a branch name, never shortened or slugged. `bops land` warns, and its `next` says so, when neither of these names carries the id as reap reads it:

- the checked-out branch that holds the landed commit;
- a name it was pushed under, on the lock remote or `origin`, that holds the commit. That is its push destination, or the upstream `git push -u` sets.

A worktree tracking `main` is judged by its local name. This is a warning only: the landed ref is evidence from then on.

### Merge requests on the forge

An open or merged merge request counts when its title or source branch carries the bead id. A branch may carry a parent's id, as above. A title counts only with the bead's own id (or a child's, which carries it), so an epic's or sibling's merge request does not keep a child's claim.

**Two lookups run side by side, on the same 20 s clock:**

- **The search** (`gh pr list --search`, or the GitLab merge requests API, in the lock remote's repository) matches titles and descriptions. It finds a merge request opened from a fork, or merged with its branch deleted before `bops land` recorded it, when its title or description names the bead.
- **The listing** is the forge's 100 newest merge requests: `gh pr list` without a search, newest created first, or GitLab's API by last update. They are matched here by branch and title. A merge request that names the bead only in its source branch is found only while it is among those 100. The listing is not held to GitHub's search rate limit or delayed by its indexing.

**Calls per run:** one listing, read when the first claim reaches the forge, and one search for each claim nothing else keeps. After each takeover the real run lists and searches once more. After the first call that fails or times out, it makes none.

**Which forge:** `--forge`, else the `forge` key, else the one inferred from the lock remote, as for `sweep`. With no forge nothing is searched, and a warning says so.

**Host aliases.** For every command that picks a forge (`sweep`, `land --verify`, `reap`, `gc`), an ssh remote's host alias is first resolved to its real host with `ssh -G`.

- That covers `git@github-work:o/r.git`, and `github-work:o/r.git` with no user, as git reads an scp-style remote: no slash before the first colon, and more than a drive letter before it.
- github.com and gitlab.com are taken as they are. `ssh.github.com` and `altssh.gitlab.com` map back to them.
- The resolved host picks the forge. If resolving fails, the alias does.

**When the forge gives no clear answer,** the claim is kept:

| Kept as | Because | Then |
|---|---|---|
| `forge cannot search` | The lock remote's URL cannot be searched (for GitHub, a path that is not `owner/repo`) | A warning says to fix the URL, not the CLI's login |
| `forge unanswered` | A search failed or took over 20 s | The run searches no more, keeps every later claim with no other evidence, and warns |
| `forge unanswered` | A search returned a full page of 100 without a match | No warning; later claims are still searched |
| an error starting `forge listing:` | The listing failed | As for a failed search |

Without a working `gh` or `glab`, pass `--forge none` to release on the other evidence alone.

The evidence names the merge request's author when the forge gives one, because anyone who can open a merge request can name a bead in its title.

### When a merged merge request counts

A merge request merged before the claim was made is an earlier claim's work: a bead reopened after its merge request merged, or an epic whose child's merged. Counting it would keep the claim for good. So a merged one counts only when one of these holds:

- it merged after the claim was made, less 10 minutes for clock skew;
- the forge gives no merge time;
- the claim's time cannot be found.

One that counts keeps the claim on every run, until a person releases it.

A claim kept only by merged merge requests on the forge also lists the command that releases it anyway, once a person judges that merge finished its work: `bops reap --dry-run=false --forge none --only <id>@<run>`. It is not offered in three cases, where you check the forge and the holder by hand:

- beside an open merge request, which `--forge none` would drop too;
- after a search that hit its limit and may have missed one;
- for a run that cannot be pinned.

### How a claim's time is found

The time of a claim comes from the comments of its run:

- **Normally:** the earliest `bops:claimed` comment since that run's last `bops:released` one, else that release, since a run claiming again writes no second comment.
- **Releases that do not count:** a `reason=done` release, whose comment is written before it clears the claim, so one stopped part way would postdate a live claim; and a `bops:released` comment without the `op=` bops writes.
- **A claim with no ref:** the earliest over its `run:` labels, or unknown if any of them is.
- **Never `started_at`,** which a takeover or display write rewrites.

**A `claim --resume` by a new run** has a comment carrying `resumed=<run>`. Its time is the earliest of its own claim and the resumed run's, timed the same way and followed down a chain of resumes. A resumed run is timed only by its `bops:claimed` and `bops:released` comments written before the comment naming it:

- They count by when they were written. A `claimed_at` there is not read.
- A resumed run with none adds nothing.
- Its claimed comments count up to 10 minutes after the naming comment, for clock skew between the machines, since a resume moves a hold to another machine.

**Forged comments.** `resumed=` and these comments are ledger text anyone can write.

- A forged one reaches back no further than the forger's own comments. One naming a run that did hold the bead can keep a claim on that run's merge.
- The 10 minutes let a forged naming comment also keep honest claims written within 10 minutes after it. A forged chain reaches 10 minutes further at each hop.
- Either way, a forgery only ever keeps claims, never releases one.

**A repaired claim.** When a claim's ledger write failed, a later `bops sync` writes its `bops:claimed` comment with `claimed_at=<RFC3339>`. That is the claim's own time: the earlier of this clone's journal stamp and the claim ref's `at` (its latest refresh's). So it is timed from the claim, not the repair.

- A `claimed_at` is ignored when it is not the line's last field, is later than its comment's own time, or is the zero time.
- None counts before the run's last release, or before the run's start: its id's time, less 10 minutes, for a run id as `bops` writes them. Anyone can write a comment, so an earlier one proves nothing.

**One limit.** A hold with no journal stamp (claimed by a bops before this, or left stale by one) is timed from the ref's latest refresh. A merge between the claim and that refresh is still taken for an earlier claim's.

## Releasing claims with reap

Claims with no evidence are listed under `would_release`, each with `same_machine`. Releasing them is a takeover: it follows the same policy, and each released bead carries `bops:hold` for its cooling-off and a note naming the old holder.

### Pinning the holder

Each entry's `only` (at a terminal, the `would_release=` list and the entry's own line) is `<id>@<run>`. Pass that form. A claim someone else took over since the preview, and left idle, is then listed under `skipped` rather than released. A bare id releases whoever holds the claim then. An empty `--only` is refused rather than read as every claim.

Only a shell-safe run is pinned: A-Z, a-z, 0-9 and `.` `_` `:` `-`. bops runs are ULIDs. This way a run label someone wrote with `;`, `$` or backticks is never pasted into your shell.

| The claim's run | `only` | Terminal line ends |
|---|---|---|
| Shell-safe | `<id>@<run>` | |
| Not shell-safe, or none (empty or `-`, as a claim made with plain `bd`) | bare id | `run not pinnable, check its holder first` |
| No ref, and one of several `run:` labels is not shell-safe, empty or `-` | `<id>@<run>` of a safe label | `another run label not pinnable, check its holder first` |

The JSON entry carries `unpinnable_run: true` for a claim with a ref when its run is there but not shell-safe, and for one with no ref when any `run:` label is not shell-safe, empty or `-`. Check the holder before passing its bare id.

A claim with no ref and no shell-safe `run:` label is listed only when `--only` names it.

**Several `run:` labels.** The pin is the run [`bops stale` gives the claim](#which-run-a-claim-names), so `only` stays the same from one preview to the next.

- The `run` field of each entry, in `would_release` and `kept`, gives that run too. With none to pin, it is the lexically largest label.
- The real run takes the claim over by that run and names it in its note.
- The real run accepts a pin to any of the claim's labels, and takes such a claim over by a label in any order, never an empty one listed first.

### What the real run does

1. It refuses a Dolt remote on another repository than the lock remote's, as `claim` does.
2. It pulls the ledger and lists the branches. If either fails, nothing is released.
3. For each claim, it reads the evidence again before the `claim --force`, and once more after it, searching the forge again. Work that appears then keeps the claim with your run, listed under `failed` with what to run once you decide.
4. It releases the claim. The takeover and release of each claim run under one bead lock, so a `bops sync` in this clone cannot act between them.
5. It deletes the claim ref only once the release's ledger push has landed.

If that push fails, the release is reported with `(pending: run bops sync from this checkout)`, the run exits 3 and the ref stays. No machine then sees the ref gone while the remote ledger still shows the old holder. The next `bops sync` (not `--no-push`), or any command on the bead from this clone, pushes and then deletes it.

At a terminal the run prints why each claim was kept, and what to do about each one it could not finish.

### Skipped claims

At a terminal the line reads `skipped <id> (<reason>): ...`.

| `reason` | Means | Do |
|---|---|---|
| `not_reached` | Time ran out, or the deadline cut an evidence read or forge search short, for this claim and the rest after it. They are listed as skipped, not kept as unread | Run `reap` again |
| `listing_failed` | A branch listing failed; the run reports that error too. A failed first listing lists every claim it would have judged, so each `--only` id gets an entry. A later one stops the run and lists the rest | Fix what the error names, or a rerun fails the same way |
| `moved` | Released, taken over (by another `reap` racing this one, say) or refreshed since it was judged, or held now by another run than `--only <id>@<run>` named | Nothing was left undone. It may still be stale under its new holder: judge it in a fresh preview |
| `not_stale` | An `--only` id that is not a stale claim now | Nothing was left undone |

A `moved` or `not_stale` claim makes the run exit 3 only when `--only` named it.

## How gc judges a ref

A bead closed with `bd close` instead of `bops sweep` keeps its claim ref, held or landing, on the remote. `bops gc` previews every ref it would delete: the ref of each closed bead, and each orphan `bops stale --all-machines` lists. A bead missing from the ledger counts.

**It never deletes:**

- a ref whose bead is in progress with a claim by that run or actor;
- a ref whose bead is parked `blocked` or `deferred` with that run's `run:` label. It is held, and is listed under `kept`;
- a landing ref of a bead in progress, which is `sweep`'s.

From another machine only remote branches and the forge are visible. A claim that pushed no branch, and neither noted nor renewed within `stale_minutes`, can still be deleted, as `reap` would release it.

### Orphans

Before deleting an orphan's ref, gc reads the bead's work evidence [as `reap` does](#how-reap-judges-a-claim): a `needs-land` label, a merge request on the bead, a live hold of this clone, a branch naming the bead and, when none of those shows, an open or merged merge request the forge finds (`--forge`, default `auto`). A ref whose bead shows work is listed under `kept`, with what was found.

A bead in another status that still carries the ref's claim (`open`, say), or a blocked or deferred one carrying only the ref's actor as assignee, is not parked, so its ref is an orphan. It is kept while the bead changed within `stale_minutes`, plus 15 minutes for clock skew. A parked bead set `open`, for example, may yet be shown in progress again by the holder's `bops sync`. gc also keeps one whose `updated_at` is unreadable or ahead of this clock, for you to check by hand.

### Clearing the leftover claim display

When gc deletes the ref of a bead that is not in progress, it also takes the ref's `run:` label off the bead. With the label, it clears the assignee when that is the ref's actor. A plain claim then no longer refuses the bead. The entry lists both as `run_label` and `assignee`, in the preview too.

- gc does this under the bead's lock, reading the bead again just before. A bead claimed meanwhile, or assigned to someone else, keeps its display.
- A bead with the ref's actor as assignee but not the ref's `run:` label keeps that assignee. It may be a hand assignment: a person who assigned a blocked bead to themselves while an old ref of theirs lingered. gc deletes the ref, leaves the bead as it is and says so in the entry's `detail`. Nothing lists the bead afterwards. If it is a leftover claim, clear it with `bd update <id> --assignee ''`.
- If the clear fails, the entry is under `failed`, with the ref already gone. Clear them by hand with `bd update <id> --assignee '' --remove-label run:<run>`.

### Closed beads

A closed bead's ref is deleted, unless it may be the claim of a reopened bead whose ledger write has not arrived. Two checks look for that.

**1. Recent refs.** A ref younger than `stale_minutes`, and written later than 15 minutes before the bead's last ledger change, is kept. The claiming machine's clock may differ.

**2. Newer work.** For a ref written after the bead's last ledger change, however old, gc reads the work evidence. Only work that may be newer than that change counts:

- a live hold;
- a worktree of this clone, which may hold uncommitted work;
- a branch carrying the bead's own id, not an epic's, whose branch is its other children's work ([exception below](#landed-branches));
- a comment naming a merge request, created since that change or at an unknown time;
- on the forge, an open merge request whose source branch carries the bead's own id or whose title names it (not a child's id);
- on the forge, a merged one from such a branch, merged more than 10 minutes after that change or with no merge time. The 10 minutes allow for a forge clock ahead of the closer's. A title alone does not count here, since a later follow-up or revert may name the bead.

The bead's own landing stays on the ledger and the forge for good: its labels, landed refs, the merge requests in its text, the merge that closed it, and its branch left at the landed commit. All of it was written by that change, so it is no sign of a reopened claim and does not keep the ref.

A closed bead whose `updated_at` cannot be read is judged on all its evidence, as an orphan is.

#### Landed branches

A branch does not count when it points at a commit the bead's `bops land` recorded, and the ref's run is one that landed the bead. For a ref of a run that never landed it, such a branch still counts: it may be a reopened bead's claim, resuming on a landed commit.

#### Limits

These keep a ref that is really garbage. Delete the merged branch and the worktree, or [the ref by hand](../PROCESS.md#12-recovery-runbook-bops-ledgers), once you have checked it.

- A bead closed by hand before its merge request merged is kept while that merged one is listed.
- A landed branch pushed to after `bops land` recorded it (a review fix, the forge's update from the default branch) keeps the ref until the branch is deleted.
- A branch still checked out in a worktree, or a worktree directory named after the bead, keeps it until removed.
- Another remote's branch counts as of its last fetch, whatever commit it was on. The lock remote's and origin's are judged by their commit, and their last fetch of a branch since deleted there does not count.

One case goes the other way, and deletes a live claim's ref, as reap would release such a claim. All of these must hold:

- the same run that landed the bead reopened and claimed it again (a long-lived `BOPS_RUN`);
- its ledger write has not reached this clone;
- it pushed no new commit and opened no merge request;
- it made no note or renew within `stale_minutes`.

### Landing refs

These rules turn on a **done release comment**: the ref's run's `bops:released ... reason=done` comment, with the `op=` bops writes. One without `op=` (typed by hand, or written by bops v0.5.1 or earlier, before op ids) does not count.

**The bead is neither closed nor in progress.** No `sweep` reads it, since `sweep` reads in-progress beads only, and the bead's next claim would meet the ref.

| The bead | Comment | gc does |
|---|---|---|
| Has no `bops:landing` (closed by hand and reopened, say) | A done release, written no earlier than the ref less 15 minutes of clock skew | Deletes the ref; `why` is `reopened` |
| Has `bops:landing` (released before the hand close, so the label stayed through the reopen, or parked `blocked` or `deferred`) | The same | Deletes the ref and takes the label off; `why` is `landed`, `label` is `bops:landing` |
| Either | None that counts | Keeps the ref, under `kept`: its landing's ledger write may not have reached this ledger |
| Either | Cannot be read | Lists it under `failed` |

To land a parked bead again after that, claim it afresh.

gc does not read these beads' work evidence. A merged or open merge request would keep the ref for good, and once the ref is gone the holder reworks an open PR with a plain claim rather than `claim --resume`.

**The bead is closed.** Its landing ref is deleted as any closed bead's. `bops:landing` can end up on a closed bead in two ways: a hand close pushed after the release's display, which Dolt merges under it, or a display pushed late, after another machine's `sweep` closed the bead and deleted its ref. gc takes the label off with the ref (`label` is `bops:landing`) when either of these holds, and otherwise leaves it, as the entry's detail says:

- the comments show the ref's run's done release, as above;
- the bead's last `bops:released` comment, from any run, is a `reason=done` one that has its `op=` and names a run.

**The bead has no claim ref at all.** One that is not in progress and carries `bops:landing` is listed with `why` `landed` and no `state`. gc takes the label off when the bead's last `bops:released` comment is such a `reason=done` one, and lists it under `kept` otherwise.

### When gc cannot tell

- A forge search that fails, does not answer, or returns a full page of 100 without a match keeps the ref (`forge unanswered`). So does evidence that cannot be read.
- A search that fails or does not answer also warns, naming `--forge none`, and stops the run's later searches. A full page does neither.
- A branch listing that fails lists the ref under `failed`.
- A ref whose bead cannot be read, for any reason but bd's `no issues found`, is left and listed under `failed` as `unread`.

### What gc's real run does

1. It refuses a Dolt remote on another repository than the lock remote's.
2. It pulls the ledger and fetches the refs. If either fails, it deletes nothing.
3. Under each bead's lock, it reads again: the bead and its comments, this clone's holds and, where it applies, the work evidence on a fresh branch listing. For a bead with no ref, it checks the remote for one written since.
4. It keeps a ref that is no longer garbage, whose bead shows work, or that a hold here names. These are listed under `kept`.
5. It deletes the rest, each with a lease on the sha it read. A ref re-taken meanwhile is left alone and listed under `failed`.

The real run asks the forge only in step 3: one search per ref, with a fresh listing of the forge's newest merge requests beside it, as `reap` does after a takeover. A preview lists once per run.

The only ledger writes gc makes are removing `bops:landing` and clearing an orphan bead's leftover claim display. It pushes them once, after the deletes. A push that fails is the run's error, and `bops sync` publishes it.

Afterwards `bops stale` lists no orphans but those gc kept (work shown, or a bead changed within `stale_minutes`), each under `kept` with why.

### Refs whose name is not a bead id

A ref name may hold what a bead id may not (`;`, `$`, backticks). gc never judges such a ref or offers its name to paste. It warns, naming it [escaped](#ids-and-names-that-are-not-safe-to-paste), and lists it under `invalid_ids` with its `sha`. At a terminal, an `invalid ref` line gives the sha.

A lead deletes it by that sha, never by its name:

- `bops gc --ref-sha <sha>` previews the claim refs at that sha whose name is not a valid bead id. `why` is `invalid_id`, and `would_delete` lists the sha.
- Adding `--dry-run=false` deletes them as its fresh fetch finds them, each with a lease on the sha. One that moved since is left alone and listed under `failed`, as is one a server hook refuses, with git's reason.

It reads no ledger and judges nothing else. A valid bead id's ref at the same sha is never touched. Never type or paste such a ref's name into a shell, quoted or not.

## Ids and names that are not safe to paste

Anyone with push or ledger access can write a bead id, run, actor or branch name that a shell would act on. bops prints unsafe text escaped, in the forms below.

### Invalid bead ids

A claim, claim ref or landing bead whose id is not a valid bead id is never judged. `stale`, `status`, `reap`, `gc` and `sweep` leave it out and warn `<id>: not a valid bead id, ...` instead. So it never reaches `bd`, which would read a leading `-` as a flag, or the forge, whose failing call would copy it raw into its error.

The id is shown as `invalid-id:` and the id, with each byte outside A-Z, a-z, 0-9 and `.` `_` `-` written as `\xNN`. It is cut after 128 bytes, then `...sha256-` and 32 hex digits of the whole id, so two long ids still show apart. That form holds nothing a shell (fish included) expands, splits or redirects. Every id list, line and error these commands print shows such an id that way, and `--only` refuses it.

The same five commands list each one in their JSON:

- `invalid_ids`: the `id` in that form, and `seen` (`ref`, `ledger` or both). `sweep` lists in-progress beads only, as `ledger`.
- `invalid_ids_total`: how many there are.

A script or loop should read those fields, since such an id never changes the exit status.

Anyone with push access can create claim refs, so the list and the per-id warnings stop at the first 20 claim refs and the first 20 beads, with one more warning saying so. Each kind is capped apart, so junk refs cannot crowd out the beads. `sweep` reads beads only, and stops at 20 too. `invalid_ids_total` still counts every one.

A lead removes such a ref by hand ([how](#refs-whose-name-is-not-a-bead-id)).

### Runs, actors, branches, machines and refs

| Text | Printed as it is when | Else |
|---|---|---|
| Run | Only A-Z, a-z, 0-9 and `.` `_` `:` `-` | `invalid-run:`, with each byte outside A-Z, a-z, 0-9 and `.` `_` `-` as `\xNN` |
| Actor | At most 128 bytes of letters, digits, combining marks, single inner spaces and `.` `_` `-` `@` `+` | `invalid-actor:`, with each rune but a letter, digit or `.` `_` `-` `@` `+` as `\xNN` per byte |
| Branch | At most 128 bytes of A-Z, a-z, 0-9 and `.` `_` `-` `/` `+` `@` | `invalid-branch:`, with each other byte as `\xNN` |
| Machine | Only A-Z, a-z, 0-9 and `.` `_` `-` | `invalid-machine:`, the same way |
| Merge request or landed ref | A commit sha or `note:` ref as `land` records them, or a plain http(s) URL (below) | `invalid-ref:`, with each byte outside A-Z, a-z, 0-9 and `.` `_` `-` `/` as `\xNN` |

- **Leading text.** A run, actor or branch that itself starts `invalid-` is escaped too. So is one that starts `-`, which a pasted one would turn into an option: `invalid-run:-...`. A run of just `-`, which means none, is not.
- **Combining marks** in an actor: at most two in a row, each after a letter or digit, none enclosing, and no default-ignorable filler.
- **Branches** need this because git takes `;`, `$`, backticks and quotes in a branch name, and anyone with push access names one.

**A plain URL** has only A-Z, a-z, 0-9 and `-` `.` `_` `~` `:` `/` `?` `#` `[` `]` `@` `%` `*` `+` `,` `=`. Those are RFC 3986's characters without the quote and the `;` `$` `&` `(` `)` `!` a shell acts on. An ordinary GitHub or GitLab merge request URL prints unchanged; one whose query string holds `&` does not. A reference that is not an http(s) URL does not either: the GitLab short ref `g/p!12` prints `invalid-ref:g/p\x2112`, and `PR #128` or a URL with no scheme likewise. The JSON's structured `mr` fields keep the ref as recorded.

### Where this applies

- **Runs and actors**
  - `gc`: detail lines, and the `held by run` keep reason.
  - `reap`: the actor on `would release` lines, the run in the `held now by run` skip detail, the end of the `takeover:` failure detail (`held by <actor> (run <run>)`), and the `hold of run` item of kept evidence.
  - `claim` and `claim --force`: the holder and run in a refusal reason (`assigned to`, `held by`, `held now by run`, and `claim --resume`'s), and the `previous_holder` and `previous_note_run` lines.
  - `next`: the `W14: claimed by` reason, and the `assignee=` and `run=` of the W06 rule.
  - `status`: the HOLDER and RUN cells.
- **Branches:** `status`'s BRANCH cell, `claim --force`'s `previous_branch`, a `branch` item of `reap`'s kept evidence and `gc`'s detail, and `land`'s warning that a branch does not carry the bead id.
- **Machines:** `status`'s MACHINE cell, and the claim ref's machine in `claim --resume`'s put-back warning.
- **Merge requests and landed refs:** `status`'s MR cell, `claim --force`'s `previous_mr`, an `mr` or `landed` item of `reap`'s kept evidence and `gc`'s detail, warnings and errors from `sweep`, `release` and `land` that name a landed ref, and the close reason `sweep` writes.

## Machine identity

A run's machine name is `BOPS_MACHINE`, else a machine id bops makes once. The id is in `machine.json` in bops's state directory, shared by every clone on the host. A machine renamed since then (macOS adds `-2`, `-3` to its name after a clash on the network) so keeps one name for all its clones (bops-3y72).

Runs, claim refs and `bops:claimed` comments written before the id carry the hostname. `machine.json` also records each hostname bops has seen the host under, keeping the 16 newest. Those still count as this machine's, so an old hold is not taken for another machine's.

**What `claim --resume` treats as this machine.** It refuses a held ref when any of these is true (bops-z6k5):

- the ref's machine is the id, `BOPS_MACHINE`, the current hostname or a recorded one;
- the ref's run is one of this clone's runs;
- the ref's machine is a name any run of this clone was recorded under, since the clone's run state is on this host whatever the names say.

**A hostname bops never saw** on this host, from a rename made while bops did not run and before the id existed, is not known. If you resume between clones then, set `BOPS_MACHINE` to the old name once.

**If `machine.json` is unreadable or holds no id,** `machine=` is the hostname, and `status`, `stale` and `claim --resume` warn, naming the file. Restore it, or remove it so bops makes a new id. Claims written under the old id then read as another machine's.

**Two limits are kept on purpose:**

- `BOPS_MACHINE` sets what is written but does not isolate. The id and the hostnames still count as this machine's.
- The id belongs to the state directory, not the host. A home directory shared, synced or copied to another host (NFS, a baked image, a cloned VM) gives both hosts one id, so each reads the other's claims as its own. Give each host its own `BOPS_MACHINE` or `XDG_STATE_HOME` then.

**A ref naming another run is never yours.** Whatever the sha says, `sync`, `renew`, `note`, `land` and `release` never refresh or take over a held claim ref whose `run=` names another run than the hold's, or the command's own. The hold is reported lost (`lost_claims`, or outcome `lost`) and dropped, and the ref is left to the run it names.

### A hold this clone has no record of

`sync` can warn `<id>: held by run <run> on this machine, and this clone's run state has no record of it`. The claim ref (state held, naming this machine) and the ledger (`in_progress`, that run's `run:` label) both show a claim, but no run in this clone's `state.json` holds the bead. So `land` and `release` refuse it ("not held by this run"), and `stranded_holds` names nothing.

It is either another clone's live hold on this machine, since a ref names no clone, or a hold whose record was lost. Only a full `bops sync` looks for this; `session-start` does not. The steps are in the [runbook](../PROCESS.md#12-recovery-runbook-bops-ledgers).

Concurrent bops processes of one clone do not cause it by overwriting each other. Every command's state write takes the clone's lock and re-reads `state.json` under it (`TestConcurrentSavesNeverDropAnotherRunsHold`). A lock file older than 5 minutes is broken as abandoned, which no command's write comes near.

## Reruns and operation ids

`note`, `land` and `release` put an operation id on their event comment: `--op-id`, else one derived from the command, bead, run and content. A rerun that finds it writes nothing and answers the earlier outcome with `replayed: true`. That is why a rerun is safe when an answer was lost.

**Which comment counts.** Only the same run's, and only one listed after the hold's `bops:claimed` comment and not from that comment's second. (Each new claim writes its own, with its claim id.) So these are no replay:

- an earlier hold's note, release or landing with the same text;
- a write that near the claim, or made before the claim's comment was written.

Their rerun writes again while the bead is held, and answers `refused` once it is not. Check the bead before redoing a `land` or `release` refused that way.

**What a replay still does:**

- `note` refreshes the claim, and answers `refused` or `lost` once the bead is no longer held.
- `release` replays only once the hold is gone and with the same reason; or, for a reason other than `done`, while its own ledger push is still pending (`ref_pending`). One still held runs in full, so after a release whose local ledger write failed, which keeps the claim, a rerun may write a second `bops:released` comment.
- `release` and `land` push the ledger again.

To write the same note twice on purpose, pass distinct `--op-id`s.

## Releases that did not finish

### `ledger_pending` and `ref_pending`

The local ledger write (a claim), or the ledger push or ref delete (a release), failed after the ref decided. `bops sync` finishes it.

**A claim** is valid meanwhile, unless it answered `refused` or failed with `code: ledger_conflict`. Then it gave the bead back, and only the ref's delete is pending. `bops sync` finishes that even on a stuck ledger, still failing with `ledger_conflict`. So does the next claim or release of the bead from this checkout.

**A release for any reason but `done`:**

- If its ledger push fails, it answers `released` with `ledger_pending` and `ref_pending`, and keeps its claim ref. No other machine then meets a remote ledger showing the claim with no ref. `bops sync`, or the next command on the bead from this clone, pushes the ledger, then deletes the ref.
- If its local ledger write fails, it is not a release. It keeps the claim and fails, and its text goes to `saved_to`.

**A `release --reason done`** keeps its hold, release pending, until `bops sync` (or the next command on the bead from this clone) has written its display and pushed it. A display written then carries no release text, which went to `saved_to`. When that finish fails:

- `note`, `land` and `claim --resume` warn `ledger_pending:` and go on, treating the bead as released. `note` and a new `land` answer `refused` (not held) until a `claim --resume`, which takes the bead back once the display is written locally.
- `sync` and `release` fail until it lands.

### A push that stops on an unchecked release

Before every ledger push, bops re-checks each release in this clone that is not on the remote yet (pending its push, or stopped part way) against its claim ref.

- **Another run's ref holds the bead, or a release that stopped part way still has its ref:** the release is superseded with the ref holder's display first.
- **One stopped part way whose ref is gone** is finished instead: its `bops:released` comment is written, with a warning. Its text, if any, is in the file the failed release's `saved_to` named, unless that release was killed part way, which loses it.
- **A check it cannot make** fails the push. The release is never published unchecked, so the command's own write stays local (`ledger_pending`).

The error then says `claim ref could not be read`, `ledger display could not be read`, `could not be superseded`, `could not be finished` or `another bops process on this machine is working on it`. Fix what it names, then run `bops sync` from this checkout. Once the ref and the bead read again, it finishes or supersedes the release and pushes.

- A release stopped part way whose claim is still this run's can instead be given back with `bops release <id> --reason abandoned` from that run.
- A bead busy with another bops process clears when that process ends.
- The claim shown again keeps a `deferred` status but not `blocked` (a release can set that), so re-park a claimed bead a person had blocked.
- A superseded release keeps its `bops:released` comment on the ledger; nothing is reset. The warning says so, and the claim the display shows is live.

### A done release owed on a bead someone else claimed

The bead was reopened, claimed by another run and closed again before the done release's display reached the ledger.

**What counts as another run's claim:** a `run:` label whose newest `bops:claimed` comment is newer than this hold's own claim. A leftover label whose claim is older (a lock-off or never-cleaned claim) is not one, so the display is written over it as on any closed bead. When bops cannot tell, the label counts as a claim: the hold's claim time is unknown, the comments cannot be read, or there is no `bops:claimed` comment or time for that run.

**Where another run's claim stands,** the display and the `bops:released` comment are not written. The claim, its assignee and its `run:` label are left as they are. The command (`sync`, or a `release` that finishes it) then:

1. Takes off only what this run left: its own `run:` label, and a `bops:landing` of its own landing, which a half-written display may have left. A `bops:landing` of another run's landing is never taken off.
2. Pushes the ledger.
3. Deletes the landing ref if it still stands, leased on the hold's sha, as for a bead a person parked. It does not leave it for `gc`, which would keep it until `stale_minutes`.
4. Drops the hold, with a warning that the display was not written.

A failed write or push keeps the hold, still owed. A failed delete keeps it marked delete pending. Either way the next command or `bops sync` finishes it.

A hold's own run is the run whose hold it is, not the first hold of the bead in the clone. So a hold with no recorded release run (a legacy one), beside a live sibling's, does not read its own `run:` label as another run's claim.

## Ledger conflicts

`code: ledger_conflict` means a ledger pull stopped on a merge conflict bd leaves for a person. On bd 1.3.4 that is a bead deleted on another machine while this clone changed its row, or a bead changed on both. Every pull and push from this clone fails until it is resolved, so the command stops retrying at once.

`bops status` (`ledger_conflict`, and a `ledger stuck:` warning) and `bops doctor` (a failed `ledger_conflict` check) report it until a pull succeeds. They list the beads that differ from the remote: those only this clone has, those only the remote has, and those both have with different rows. bd names none of them as the conflict.

### What each claim does when it meets one

| Command | Under `lock.mode ref` | Under `lock.mode none` |
|---|---|---|
| `claim`, `claim --next` | If the clone already records the conflict, it pulls first and, if the conflict is still there, fails, pushing no ref. If it meets the conflict after its ref push, it gives back the ref it just created | Fails before `bd update --claim` |
| `claim --force` | Fails on its pull, before any ref write | Fails before its forced `bd update` |
| `claim --resume` | Runs the same pre-check, and if still stuck fails with the ref as it was. If it meets the conflict after replacing the ref, it pushes back the landing (or held) ref it replaced and writes nothing to the ledger | Refused in this mode |

A pull that succeeds clears the record, so a conflict resolved with raw `bd` never blocks a claim.

### Choosing a side

A person resolves it on that clone with the [exit-2 runbook](../MULTI-DEV-PLAN.md#exit-2-runbook-merge-conflict).

| The conflict | `bd dolt pull --strategy theirs` | `--strategy ours` |
|---|---|---|
| A bead deleted elsewhere, changed here | Keeps the delete. It can fail with a foreign key error | Brings the bead back without its labels and comments. Then `bd delete <id> --force` if the delete stands |
| A bead changed on both | Keeps the remote's values where both changed it | Keeps this clone's values |

For a bead changed on both, save the side you drop first: `bd show <id> --json` here before `theirs`, or on the clone that made the remote's change before `ours`. Then run `bd dolt commit` and `bops sync`.

### A resume that met a conflict

**It failed with `held: true`.** The `claim --resume` could not put back the ref it replaced. Despite exit 1 it holds the bead (`bops status` lists it under `resume_holds`), and its `next` says what to do. Either:

- resolve the conflict, then run `bops claim --resume <id>` and `bops sync`. That writes its display with `resumed=<run>` or, if the put-back did land after all, reports the hold lost. Then carry on with the rework or land again; or
- run `bops release <id> --reason <r>` to give it back.

**It put back your own hold from another machine.** It also warns that the other machine's journal may have dropped that hold (no pending flag is set). If a command there checked the hold while the resume's ref stood, it saw the hold displaced and let it go, and the ref put back is held by no run. Any of `session-start`, `sync`, `note`, `renew` (an orchestrator's heartbeat, say), `land`, `release` or a `claim` of the bead does that check.

Once the conflict is resolved, run `bops claim --resume` again from the machine that ran the resume. The machine named in the ref cannot resume its own ref, and may no longer hold it. Otherwise the ref holds the bead until it goes stale and `claim --force` or `reap` takes it.

## Beads closed, parked or reopened under a claim

### A held bead a person closed or parked

The holder releases it as usual.

**Closed with `bd close`.** Any `bops release` reason works, with or without a land record. The claim comes off (assignee and `run:` label) with the `bops:released` comment. The bead stays closed, with no status change and no `bops:landing` or `bops:hold`. Its claim ref is deleted, and the answer is `released` with a warning naming the close.

**Set `blocked`, `deferred` or `open`.** `release --reason done`, once landed, gives it back the same way with no `bops:landing`. `sweep` reads in-progress beads only, so it would never take that label off, and it will not close the bead either: a person closes it once its merge request merges.

That release also adds the `needs-human` label, so the bead leaves every loop's ready list until a person closes it. A failed label write still releases, and the warning says the bead was not marked.

A done release that stopped before its ledger display, on a bead parked after it, is given back the same way by whichever command finishes it (`note`, `renew`, `claim`, `land`, `release`, `sync` or `sweep`), with the same warning.

### A landing with no PR

A bead landed with `--forge none` and a commit or `note:` ref ([PROCESS §2.5](../PROCESS.md#25-close)) has nothing to merge. Once it is released `done`, `sweep` lists it under `needs_lead`, not `pending`, with a warning, and never closes it. While it is held, or claimed again since, it stays under `pending` with a warning, as it is being worked on. A caller that waits for merges polls `pending` and hands each `needs_lead` id to a lead.

### A bead `sweep` reopened

`sweep` closes what the ledger it pulled first shows. Another machine can land the bead again after that pull. If `sweep`'s push is then rejected, the retry pull merges the new landed record in under the close with no conflict.

So after any push that pulled, `sweep` reads each bead it closed again. One whose latest landed record is not the one it closed on goes back to `in_progress`, keeping the new landing, with `bops:landing` put back unless a `run:` label shows it held. It is listed under `pending`, with a warning naming that landing, or under `needs_lead` when that landing has no PR and no `run:` label shows it held. A bead `--only` named exits 3. Nothing more is needed: a later `sweep` judges the new landing.

A bead `sweep` could not check (busy with another `bops` process on this machine, or unreadable) or could not reopen stays closed and is listed under `unknown`. If bd would not reopen it, the warning names the `bd update <id> --status in_progress` to run. Otherwise check its latest landed record with `bd show <id>`.

### A bead `land` or `release` reopened

This is the mirror case. A `sweep` elsewhere closes the bead on an earlier landing, taking `bops:landing` off, and pushes first. This clone's `land` or `release --reason done` push is then rejected, and its retry pull merges that close in under the newer landing.

- **`land`** reads the bead again after a push that pulled. One now closed, whose latest landed record is the one it just wrote, goes back to `in_progress` with a warning. Any close counts: a sweep of an earlier landing, or one by hand, made before this landing reached the remote. It adds `bops:landing` only when no `run:` label shows a claim.
- **`release --reason done`** reads it again after its push too. A closed bead whose close reason is a `sweep`'s for another landing than this run's latest goes back to `in_progress` with `bops:landing` and a warning. A close by hand, or a `sweep`'s of this very landing, stays closed and only loses `bops:landing`.

A done release reopens such a bead the same way when the close reached this clone before it (another process's pull), or when it finishes a display still owed.

Nothing more is needed: a later `sweep` judges the landing. If bd would not reopen it, the warning names the `bd update <id> --status in_progress` to run. A done release then keeps its hold, and the next command or `bops sync` tries again.

### A landing whose ref actor starts with `-`

`claim --resume` cannot take it back. bops refuses any run whose actor starts with `-` (`bad_config`, before the ref is read), and under another actor the actor-match rule refuses it. Such a ref was made before bops refused dash actors, or by a `land` or refresh run after `BEADS_ACTOR` was changed to a dash name.

The way out is by hand, and `claim --resume`'s refusal names it with the bead's id: remove `bops:landing`, reopen the bead, then let `bops gc` delete the leftover ref. The commands are in the [runbook](../PROCESS.md#12-recovery-runbook-bops-ledgers). gc deletes the ref when the bead is not in progress, carries no `bops:landing`, and has the ref's run's `release --reason done` comment. A plain claim meets that ref until then. Where gc keeps it (an older landing with no such comment), confirm by hand and delete it as for an orphan ref.
