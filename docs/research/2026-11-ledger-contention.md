# Ledger contention: several agents per machine, several machines, one remote

> **Measured 2026-11-27** on one Mac (Darwin 27.2, Apple silicon, 18 cores),
> bd 1.3.4 (Homebrew), bops built from `648d9a2` (main), embedded Dolt, a
> local bare git repository as the remote. Every "machine" below is a separate
> clone with its own Dolt store and bops state **on that one Mac**. No real
> second machine and no real network were in the loop. Re-measure on a newer
> bd or after a change to how bops pushes the ledger.
>
> **Re-measured 2026-11-27** after claims stopped pushing the ledger:
> [Re-measured with claims that do not push](#re-measured-with-claims-that-do-not-push-2026-11-27)
> has the same tables side by side. The limits in this first section are
> superseded by that one.
>
> **Measured 2027-01-02 on two real machines over GitHub:**
> [Two real machines over GitHub](#two-real-machines-over-github-2027-01-02)
> sets the hosted-remote limit, which that section left open.

## Question

[MULTI-DEV-PLAN §1](../MULTI-DEV-PLAN.md#1-the-decision) assumed no
concurrent writers on one machine and put the move to a central server at
"more than ~8 active writers". `/bead-loop` runs up to 4 agents on one
machine against one embedded Dolt store, and every claim, land and release
pulls and pushes the single `refs/dolt/data` ref. How do claim latency, ledger
push retries and failures, and database-lock errors behave at 1, 2, 3 and 4
machines of 4 agents each? What limits do the numbers support?

## Answer

- **One machine, 4 agents: works, but every bd call queues.** On a local
  remote, in 32 loops no command failed, no ledger push was rejected and bd
  returned no lock error. One store runs one bd call at a time, so claim p50
  went from 3.8 s (one agent) to 12 s and p95 to 45 s. With 400 ms added to
  every git network call, the same 4 agents saw 4 `database is locked by
  another dolt process` errors in 503 bd calls, and 1 claim in 20 failed on
  one (cleanly: before taking the claim ref, so the bead stayed free).
- **Across machines the shared Dolt ref is the bottleneck.** At 2 machines x
  4 agents (8 writers) 44% of `bd dolt push` attempts were rejected
  non-fast-forward; at 3 x 4, 60%; at 4 x 4, 68%. bops's five tries absorb
  most of it at 8 writers, but commands run into bops's 60 s command budget:
  claim p95 is the budget from 8 writers up.
- **No claim was lost or taken twice**, at any size: the claim ref decides
  ownership, and a claim whose ledger push did not finish answers `claimed`
  with `ledger_pending`. What degrades is the ledger: 6% of claims at 8
  writers, 19% at 12 and 34% at 16 came back `ledger_pending`.
- **Almost every pending write reached the remote later**, carried by the
  next push or `bops sync`, except one case: a `release --reason done` whose
  bd writes the budget stopped leaves the ledger showing the bead held, and
  nothing repairs it (1 of 64 releases at 2 x 4, 2 of 80 at 4 x 4, 1 of
  19 at 1 x 4 with latency and 5 of 39 at 2 x 4 with latency). Filed as a bug.
- **Latency multiplies all of it.** With 400 ms per git network call, 2 x 4
  nearly doubled claim p50 (18 s to 35 s), left 25% of claims
  `ledger_pending`, and raised lock errors from 6 to 22.

**Supported limits (from these numbers):** up to **4 agents per machine**
(more were not measured), and up to **8 concurrent writers in total on a
fast remote**, expecting claims of tens of seconds and some `ledger_pending`
that a later push or `bops sync` finishes. On a hosted remote with real
latency the numbers support **one machine of 4 agents**, plus occasional
single sessions elsewhere: at 8 writers with 400 ms of latency a quarter of
claims came back `ledger_pending`, past the switch condition in
MULTI-DEV-PLAN §1. Above 8
writers embedded Dolt on a git remote is past its limit on any remote. The
36 writers of 3 developers x 3 machines x 4 agents is far beyond what was
measured to work. What a real network does to two real machines is **not
measured**; the script below runs it.

## Results

Each agent loops over beads of its own: `bops claim`, `bops note`,
`bops land --forge none` (no `--verify`) and `bops release --reason done`
(or `abandoned` when the land failed), then `bops sync` when its loop ends.
"Writers" is machines x agents.

| Run (machines x agents x loops, delay) | Writers | Claim p50 | p95 | max | Claims failed | Claims `ledger_pending` | Lands not published at once | Releases `ledger_pending` |
|---|---|---|---|---|---|---|---|---|
| 1 x 1 x 8, 0 ms (baseline) | 1 | 3.8 s | 3.9 s | 3.9 s | 0/8 | 0/8 | 0/8 | 0/8 |
| 1 x 4 x 8, 0 ms | 4 | 12.0 s | 44.9 s | 45.4 s | 0/32 | 0/32 | 0/32 | 0/32 |
| 1 x 4 x 5, 400 ms | 4 | 24.0 s | 61.4 s | 65.0 s | 1/20 | 2/20 | 1/19 | 1/19 |
| **2 x 4 x 8, 0 ms** | **8** | **18.2 s** | **60.0 s** | **67.0 s** | **0/64** | **4/64** | **3/64** | **1/64** |
| 2 x 4 x 5, 400 ms | 8 | 35.1 s | 65.0 s | 68.5 s | 1/40 | 10/40 | 7/39 | 11/39 |
| 3 x 4 x 6, 0 ms | 12 | 27.3 s | 65.0 s | 69.6 s | 0/72 | 14/72 | 5/72 | 9/72 |
| 4 x 4 x 5, 0 ms | 16 | 35.2 s | 65.1 s | 69.6 s | 0/80 | 27/80 | 12/80 | 20/80 |

A claim past 60 s is the budget plus bops's own cleanup. Both failed claims
were a `bd show` that hit `database is locked by another dolt process`, was
retried once by bops and timed out at the budget, before the claim ref was
written: the bead stayed free, and an agent would claim it again. "Lands not
published at once" are `bops land` exits of 1: all but two "landed locally;
push failed" after five rejected pushes or the budget (a later push carried
the record), and two (one at 4 x 4, one at 1 x 4 with latency) stopped by
the budget before the record was written, after which the harness released
the bead `abandoned`. Notes hit the budget twice: 1 of 80 at 4 x 4 and 1 of
39 at 2 x 4 with latency. `ref_pending` came up once (a release at
4 x 4).

### Ledger pushes

`bd dolt push` calls by claim, land and release together. A command's
retries are its pushes minus one. "Five tries" is a command that used all of
bops's tries; "gave up" is one whose last push failed, either five
rejections or the budget stopping it.

| Run | Pushes | Rejected non-fast-forward | Commands retried | Five tries | Gave up |
|---|---|---|---|---|---|
| 1 x 4 x 8, 0 ms | 96 | 0 (0%) | 0/96 | 0 | 0 |
| 1 x 4 x 5, 400 ms | 55 | 0 (0%) | 0/55 | 0 | 1 (a lock error) |
| 2 x 4 x 8, 0 ms | 335 | 148 (44%) | 103/189 (54%) | 4 | 4 (2%) |
| 2 x 4 x 5, 400 ms | 179 | 85 (47%) | 46/105 (44%) | 3 | 14 (13%) |
| 3 x 4 x 6, 0 ms | 496 | 300 (60%) | 152/213 (71%) | 20 | 24 (11%) |
| 4 x 4 x 5, 0 ms | 600 | 410 (68%) | 182/230 (79%) | 33 | 45 (20%) |

Every rejected push was `! [rejected] main -> main (non-fast-forward)`: the
remote had moved. On one machine no push was ever rejected, because the
store serializes a pull and its push against the other local agents.

### Database-lock errors on one store

bd 1.3.4 mostly waits for its store rather than failing, so most contention
shows as wait: at 1 x 4 single `bd show` and `bd label add` calls took up to
tens of seconds, against well under a second alone. But it does fail
sometimes, with `failed to open database: ... the database is locked by
another dolt process`, exit 1:

| Run | bd calls | Lock errors | Took |
|---|---|---|---|
| 1 x 1 and 1 x 4, 0 ms | 1,055 | 0 | |
| 1 x 4 x 5, 400 ms | 503 | 4 | 2 to 59 s |
| 2 x 4 x 8, 0 ms | 1,978 | 6 | 0.3 to 35 s |
| 3 x 4 x 6, 0 ms | 2,482 | 13 | 0.3 to 42 s |
| 2 x 4 x 5, 400 ms | 1,154 | 22 | 0.2 to 57 s |
| 4 x 4 x 5, 0 ms | 2,834 | 22 | 0.2 to 59 s |

They hit every kind of call (pull, push, show, update, label, comments,
heartbeat), some at once and some after waiting most of the budget. bops
retries a lock error once after 5 s; two claims still failed at the budget
(above). Lock errors grow with how long
bd calls hold the store, so with machines and with latency, not only with
agents on the machine.

### Where a claim's time goes

Mean seconds per claim; "other bd" is every bd call except pull and push
(update, label, comments, show, remote list), most of it waiting for the
store. The rest is bops itself and its claim-ref git calls.

| Run | Claim | in `bd dolt pull` | in `bd dolt push` | other bd |
|---|---|---|---|---|
| 1 x 1, 0 ms | 3.8 | 0.5 | 1.1 | 2.0 |
| 1 x 4, 0 ms | 14.8 | 1.4 | 3.6 | 9.5 |
| 1 x 4, 400 ms | 28.4 | 3.5 | 7.6 | 16.4 |
| 2 x 4, 0 ms | 22.1 | 3.8 | 3.8 | 13.5 |
| 3 x 4, 0 ms | 30.9 | 7.8 | 5.4 | 15.4 |
| 4 x 4, 0 ms | 39.5 | 10.6 | 8.0 | 17.7 |
| 2 x 4, 400 ms | 38.2 | 7.4 | 6.7 | 21.4 |

One uncontended claim makes 10 bd calls and 11 git network round trips
(the create-only ref push, plus Dolt's own fetches, `ls-remote` and pushes
inside `bd dolt pull` and `bd dolt push`); land makes 9 and release 11, all
in sequence. On a remote where each round trip costs a second (an SSH
handshake to a hosted forge), an uncontended claim alone would take 10 s or
more. That was not measured.

## For the push-contention design

The design that answers this section: [ledger push contention](../designs/ledger-push-contention.md).
Its go/no-go measurement is [Same-row pulls on an unpushed claim display](#same-row-pulls-on-an-unpushed-claim-display-2026-11-27) below.

What a structural fix has to beat, from the numbers above:

1. **The ref push race scales with machines, not agents.** One machine of 4
   agents had no rejected push; a second machine took the rejection rate to
   44%, and each further one added 8 to 16 points. A design that leaves one
   shared ref written by every command keeps this curve.
2. **The 60 s budget, not the five tries, is what fails first.** At 8
   writers 4 of 189 commands used all five tries, while 7 claims, lands and
   releases hit the budget. Retries inside a contended store are slow
   because each one pulls, and a pull waits for the store like any other
   call.
3. **One machine's store serializes its agents, and sometimes fails them.**
   About three quarters of a claim's time at 1 x 4 (15 s, against 3.8 s
   alone) is waiting for the other local agents, independent of the network, and slow calls turn into `database is locked`
   errors that cost a retry or a claim. Fewer bd calls per command (batching
   the label, comment and update into one commit) cuts this directly; a
   per-machine Dolt server (option 2 of the plan) was not measured.
4. **Ownership never broke.** The claim ref kept every claim correct at 16
   writers. Leaning on it further (the ledger as a lagging display) is
   sound so long as every pending display write is retried: today a
   `release --reason done` one is not.
5. **Latency is the multiplier.** Each command makes ~10 serial git round
   trips; anything that removes round trips from the claim path helps at
   every size.

## Method

[`2026-11-ledger-contention.sh`](2026-11-ledger-contention.sh) reproduces it.
On one host:

```sh
bash docs/research/2026-11-ledger-contention.sh   # usage
bash docs/research/2026-11-ledger-contention.sh local /tmp/lc-2x4 2 4 8
MEASURE_DELAY_MS=400 bash docs/research/2026-11-ledger-contention.sh local /tmp/lc-2x4-d400 2 4 5
```

`local <workdir> <machines> <agents> <loops>` builds everything inside a new
work directory (it refuses one inside a git work tree or holding files it did
not make): a bare git repository as the remote, a seed clone that runs
`bd init` and creates machines x agents x loops beads titled
`contention NNNN` and pushes them, then one clone per machine (`git clone`
and `bd bootstrap`, so its own Dolt store). `XDG_STATE_HOME`,
`XDG_CONFIG_HOME` and `TMPDIR` point inside the work directory (one state
directory per machine) and every `BEADS_*`, `BD_*` and `BOPS_*` variable is
unset, so the run never touches the real `~/.local/state/bops` or a
configured bd server. (bd and Dolt still queue their usage events under
`~/.beads` and `~/.dolt`.) Interrupting the script stops its agents and their bops
commands; a bd call already started may still finish. Every agent of a machine runs in that machine's
checkout with its own `BOPS_RUN`, as `/bead-loop` claims from the main
checkout; each machine has its own `BOPS_MACHINE` and `BEADS_ACTOR`. All
agents start at once; each works its own beads in turn, then runs
`bops sync`, as a session end would.

Wrappers named `bd` and `git` sit first on `PATH`. The `bd` wrapper runs bd
as a child, passes on the SIGTERM bops sends when a command's budget runs
out, and logs every call with the bops command that made it, its time, exit,
and whether its output carried a database-lock error or a rejected push. The
`git` wrapper counts fetch, push and `ls-remote` (bops's claim-ref traffic
and the git calls Dolt makes inside `bd dolt pull` and `bd dolt push`) and,
with `MEASURE_DELAY_MS`, sleeps that long before each one, then execs git.
Because Dolt runs git while bd holds the store, the delay lands inside the
store lock as a slow link would. It is a fixed delay per call, not bandwidth
or jitter.

After the run, a fresh clone checks every claimed bead for its note comment
(when `note` reported `noted`), its landed record (when `land` reported
`landed`) and its `bops:released` comment (when `release` reported
`released`). Results: `<workdir>/m<N>/results.tsv` (one row per bops
command), `<workdir>/calls.tsv` (one row per bd call and git network call),
`<workdir>/verify.tsv`, each command's JSON under `<workdir>/m<N>/runs/`, and
setup output in `<workdir>/setup.log`.
`report <workdir>...` prints the tables.

A first pass with an earlier version of the wrapper gave the same latencies
and rejection rates within a few points, but its wrapper did not pass on
bops's SIGTERM: a bd call the budget stopped kept running unlogged, so that
pass reported no lock errors. Only the second pass's numbers are above.

### Two real machines

The run that matters most here, two real machines over a real network, is
the one this measurement could not make. To make it:

1. Create an **empty scratch repository** both machines can push to (a
   private throwaway repository on the forge, or a bare repository on one
   machine reached over SSH from the other). Never a real project: the run
   writes `refs/dolt/data` and `refs/bops/claims/*`. `seed` refuses a
   repository with any ref, and `run` refuses a ledger `seed` did not make.
2. On one machine: `bash 2026-11-ledger-contention.sh seed /tmp/lc <url> 40`
   (machines x agents x loops beads; 2 x 4 x 5 = 40).
3. Pick a start a minute or two ahead, `start=$(( $(date +%s) + 120 ))`, and
   on each machine, with the same agents, loops and start:
   - machine A: `bash 2026-11-ledger-contention.sh run /tmp/lc <url> 0 1 4 5 $start`
   - machine B: `bash 2026-11-ledger-contention.sh run /tmp/lc <url> 1 1 4 5 $start`

   The third argument numbers the machine, so each works its own beads.
   The start can also be a UTC time of day, `HH:MM`, which reads the same
   on both machines whatever their time zones. Clocks must agree to a second
   or so (NTP). `preflight <workdir> <url>` checks the tools, that the remote
   is reachable under the script's isolated config, and the clock against an
   NTP server.
4. When both have finished, on machine B run
   `bash 2026-11-ledger-contention.sh pack /tmp/lc /tmp/lc-b.tgz` (results
   only, no clones) and copy the file to machine A. Then on A run
   `bash 2026-11-ledger-contention.sh verify /tmp/lc <url> /tmp/lc-b.tgz` and
   `bash 2026-11-ledger-contention.sh report /tmp/lc /tmp/lc-b.tgz`. Both also
   take B's work directory itself, copied whole.

The [two-machine runbook](2026-12-two-machine-runbook.md) has the full
procedure for a Mac and a Linux host on GitHub, shape by shape.

A machine can also stand in for several: `run ... 0 2 4 5 $start` runs
machines 0 and 1 on one host.

## Limits

- **No real network, no real second machine.** The remote was a local file
  path; every "machine" shared one Mac's CPU and disk. Real remotes are
  slower; the 400 ms runs show the direction, not the size, of the effect. A
  real two-machine run needs the procedure above.
- **One host for up to 16 agents.** At 4 x 4, 16 agents and their bd and git
  processes ran on 18 cores; some of the latency there is CPU, not ledger.
  The wrappers add a shell and two `perl` starts per bd call, about 0.3 to 0.5 s of a 3.8 s uncontended claim.
- **Small samples:** 20 to 80 loops per run, one run per shape. Rates near
  5% are uncertain by several points; the 0 lock errors at 1 x 4 without
  delay do not mean they cannot happen there.
- **A stopped bd may outlive its budget.** bops gives bd 5 s after SIGTERM
  and then kills; the wrapper passes on the SIGTERM, but the kill lands on
  the wrapper, not bd. A bd that ignores SIGTERM for 5 s then keeps running
  unlogged, holding the store (its lock errors count against other calls)
  and possibly finishing a push bops already reported pending. How often
  that happened is not known; bd mostly exited on SIGTERM in these runs.
- **Your git config applies.** The harness does not isolate global git
  config (credentials, hooks, `url.*.insteadOf`), so a real-remote run uses
  your credentials and your hooks.
- **Embedded mode only.** Server mode (a per-machine `dolt sql-server` or a
  central one) was not measured; that it removes the ref race is an
  expectation from its design, not a measurement.
- **Each agent works its own beads.** Two agents racing for one bead
  (`claim --next` on a shared queue) were not measured; the claim ref decides
  those, and earlier tests cover it.
- **Not a full agent.** Real agents spend minutes between claim and land,
  so their commands overlap less than this loop's back-to-back ones; the
  ledger work per bead is the same, but the rate is far higher here. The
  numbers are a stress bound per writer, not a forecast of a working day.
- bd 1.3.4 and bops `648d9a2` only.

## Same-row pulls on an unpushed claim display (2026-11-27)

> **Measured 2026-11-27** on the same Mac, bd 1.3.4 (Homebrew, embedded
> Dolt), a local bare git repository as the remote, two clones of it. The
> Dolt CLI 2.7.7 only read copies of a store. The first eight cases ran four
> times with the same outcome in every row; `takeover-multi`, `park`,
> `delete` and `delete-today` were added after review and ran once or twice.

### Question

The [push-contention design](../designs/ledger-push-contention.md) stops
`claim` from pushing its ledger display, so the display stays unpushed for a
whole claim-to-land session. Another machine that edits the same bead row in
that window meets it at the claiming machine's next `bd dolt pull`. What does
that pull do for each edit that can happen: which cell values survive, which
side wins, does it stop for a person, and does the push after it succeed?

### Answer

- **No edit of a live bead stopped.** A takeover, a person's title,
  priority or notes edit, parking it `blocked`, label changes, a `sweep`
  close, a comment and an abandoned takeover: in each A's `bd dolt pull`
  exited 0 and the `bd dolt push` after it exited 0. A claim display writes
  `assignee`, `status`, `started_at`, `updated_at`, labels and a comment,
  never `notes`, so the same-cell `notes` stop in
  [MULTI-DEV-PLAN §6](../MULTI-DEV-PLAN.md#6-conflicts-and-recovery)
  cannot come from it. (`note`'s `bd heartbeat` writes `heartbeat_at` to the
  `leases` table, which Dolt ignores, so it is never pushed or merged.)
- **Deleting the held bead stops the pull, and the design makes that more
  likely.** A person's `bd delete` of the bead meets the claim display's row
  change as a modify/delete conflict: `bd dolt pull` exits 1 ("merge
  conflicts in issues require operator resolution; merge aborted"), and
  every later pull and push from that clone fails the same way, so the
  machine publishes nothing, for any bead, until a person resolves it.
  Today's flow can stop the same way (`delete-today`: the display pushed at
  once, then the holder writes the row again before any pull reaches its
  clone), but today any pull in between (every `claim`, `sweep`, `reap`,
  `sync` and `session-start` pulls) fast-forwards the delete into the
  holder's clone instead, and only that bead's `land` or `release` fails
  (not measured). Under the design the display stays unpushed, so the first
  such pull stops. `--strategy theirs` kept the delete in `delete-today` but
  failed with an error in `delete`; `--strategy ours` brought the bead back,
  without its labels and comments in `delete-today` and without the seeded
  label in `delete`; both left tables uncommitted, so a person resolving
  with a strategy meets the commit gap below too. No resolution can be read
  from the ref: the ref says the bead is held, the person meant to delete
  it.
- **bd settles the issue row field by field.** A field only one side changed
  takes that side's value. A field both sides changed is settled
  last-write-wins by time: the side with the newer `updated_at` wins, either
  way round (in `takeover-first` the claim display was newer and won). When
  the two times are equal, to the second, the pull stops instead
  ([below](#two-raw-claims-of-one-bead-2026-12-29)). bd
  says which fields it settled in a `Notice: auto-merged issue <id>; ...`
  line on the pull. Labels and comments are unioned, and a label removed on
  one side stays removed.
- **But bd 1.3.4 leaves the union uncommitted.** When the issue row needed
  settling **and** the other side had added labels or comments (the
  takeover cases; the person and close cases settled row fields too, but B
  added no labels or comments there, and nothing was left), the other side's new labels and
  comments were in A's merged view but only in its **working set**: the
  merge commit, the one A's push publishes, does not have them. So after A's
  push the remote shows B's takeover labels and comments as gone, and B's own
  next pull removes them from B's ledger too. They come back only when A
  next commits (a pull that merges something new did it in every run, and
  in one hand check so did a bd write to another bead) and pushes that. A store lost before then loses them for good. `bd vc status`
  does not show the uncommitted tables (the Dolt CLI's `dolt status` on a
  copy of the store does), and `bd sql` does not run in embedded mode.
- **`bd dolt commit` straight after the pull closes the gap.** With it, the
  remote after A's push showed exactly A's merged view in every case that did not stop. When
  the pull left nothing uncommitted it printed `Nothing to commit.` and
  exited 0, so it is safe to run before every push. Before every push, not
  only after bops's own pulls: on a machine of several agents, another
  agent's first push try (which does not pull) can land between one agent's
  pull and its commit, and a budget SIGTERM can stop a command between the
  two.
- **The abandoned takeover leaves a mixed row.** After A's pull the bead
  shows `in_progress` (only A changed `status`: B's release put it back to
  the base value `open`), no assignee (B's release was newer), labels
  `run:<A's run>` and `bops:hold`, `updated_at` from **B's release**, and
  B's `bops:released` as the newest `bops:` comment. So `stale` lists it
  (it is `in_progress`) and ages it from the takeover's release, not from the
  original claim, and `notClaimable` refuses it until `reap` releases it.

### Results

Clone A wrote a claim display (one `bd update --assignee devA --status
in_progress --force --add-label run:runA`, then a `bops:claimed` comment) and
did not push; 1.2 s later clone B made the edit and pushed it. "A's merged
view" is what A's ledger shows after its pull; "remote" is what a pull on B
shows after A's push. Every pull and push below exited 0 in every run, except in the two delete
cases.

| Case: B's edit | bd settled last-write-wins | A's merged view | Remote after A's push, no commit | Remote after A's push, with `bd dolt commit` |
|---|---|---|---|---|
| control: B edits another bead | nothing | A's display | as A's view | as A's view |
| takeover: `--assignee devB --status in_progress --force --add-label run:runB`, `bops:claimed` comment | assignee, updated_at, started_at (B newer) | assignee devB, `in_progress`, `run:runA` and `run:runB`, both comments | assignee devB, **`run:runA` only, A's comment only** | as A's view |
| person: `--title`, `--priority 1`, `--notes` | updated_at | A's display plus B's title, priority and notes | as A's view | as A's view |
| labels: add `area:new`, remove `area:seed` | nothing | `area:new`, `run:runA`; `area:seed` gone | as A's view | as A's view |
| close: `bd close --reason "merged via ..."`, as sweep does | status, updated_at, closed_at, close_reason (B newer) | `closed`, but assignee devA and `run:runA` stay | as A's view | as A's view |
| comment: a person's comment | nothing | both comments | as A's view | as A's view |
| takeover, then release `--reason abandoned` (assignee cleared, status open, `run:runB` removed, `bops:hold` added, `bops:released` comment) | assignee, updated_at, started_at (B newer) | `in_progress`, no assignee, `run:runA` and `bops:hold`, 3 comments, newest `bops:released`, updated_at of B's release | `in_progress`, no assignee, **`run:runA` only, A's comment only**, updated_at of B's release | as A's view |
| takeover-first: B's takeover pushed before A writes its display | assignee, updated_at, started_at (**A newer**) | assignee devA, `run:runA` and `run:runB`, both comments | assignee devA, **`run:runA` only, A's comment only** | as A's view |
| takeover-multi: as takeover, but both sides write today's display (`bd update --claim`, then `bd label add` and the comment; B sees the bead open, as a real `claim --force` there would), and A a `bd heartbeat` as `note` does | assignee, updated_at, started_at (B newer) | as takeover | as takeover | as A's view |
| park: `bd update --status blocked` | status, updated_at (B newer) | assignee devA, `blocked`, `run:runA` | as A's view | as A's view |
| delete: `bd delete --force` | **stops: exit 1, merge aborted; A's push then fails, and so does every later pull and push** | A's display, unmerged | the bead stays deleted | stops the same way |
| delete-today: A's display pushed at once and B has it; B deletes; A writes the row again (`--notes`; land's record is a `--metadata` update of the same row) | **stops the same way** | as delete | as delete | not run |

In the bold cells the missing rows came back once A wrote again and pushed;
in the "A pull again" step a merging pull committed them too. The
uncommitted tables after A's plain pull (no `--strategy`) were `comments`
and `labels`, both `modified` (never `conflict`), in exactly the four
takeover cases and none elsewhere. `takeover-multi` shows the outcome does not depend on the claim
display being one `bd update`: today's multi-commit display behaves the
same.

What each row means for an unpushed claim display:

- **Takeover.** The right holder wins the assignee, because a takeover comes
  after the claim it takes over (the claim ref must be stale first), so long
  as the machines' clocks agree. `takeover-first` shows the rule is by time,
  not by side: a claiming machine whose clock runs ahead by more than the
  gap would win the assignee back for a holder the ref has replaced. The ref
  still decides ownership; the display would name the wrong holder until the
  new holder's next display write or release. Ties within `updated_at`'s
  one-second resolution were not measured. The old run's `run:` label stays
  beside the new one until the new holder's `release` (which removes every
  `run:` label) or a display write of its run.
- **Person's edit and labels.** Merged cleanly: the person's fields and the
  claim display both stand.
- **Close.** The close wins, and the claim's assignee and `run:` label stay
  on the closed bead. Only a bead reopened, claimed on one machine and
  closed on another inside the window gets here. `display` skips closed
  beads, but the holder's own `release` clears the assignee and `run:`
  label (its display does not skip closed beads; `--reason done` also adds
  `bops:landing` to the closed bead).
- **Park.** The person's `blocked` wins and the claim's assignee and `run:`
  label stay, which is what a person parking a held bead gets today; `sync`
  keeps a parked status when it repairs a display.
- **Delete.** See the Answer: a stop today's flow can also hit, which the
  design makes more likely.
- **Comment.** Both stand, committed.
- **Abandoned takeover (the ghost display).** `reap` (which looks at every
  machine's claims) lists it, aged from the takeover's release, and releases
  it unless its evidence rules find work by the dead run (a pushed branch or
  an open merge request); then it stays `in_progress` for a person, as an
  idle claim does today. Plain `stale` shows it only on the dead holder's
  machine unless asked for all machines.

### Verdict for the design

**Go, with one named resolution:** bops runs `bd dolt commit` before every
`bd dolt push` it makes (so after every pull, too), so an auto-merged pull
publishes what it merged. That is a bops fix, not a resolution from the
ref. The one stop measured, a person deleting a bead an agent holds,
cannot be resolved from the ref, and the design makes it more likely (any
pull on the holder's machine during the session meets it, not only the
holder's next row write). It is not counted as a likely case: on a bops
ledger a person deletes a held bead only by mistake, and it can stop
today's flow too. Because it stops every push from that machine, it must be
reported with its runbook (step 4 makes a failed pull an event `status` and
`doctor` report). A team that deletes held beads routinely should take
that as the no-go and move to server mode. The commit gap
exists today too, whenever a push retry's pull auto-merges a same-row edit,
and a person's raw `bd dolt push` after such a pull still publishes the
incomplete merge; the design only makes the window longer. bd should commit its union itself (an upstream
report is worth filing); while bops supports bd 1.3.4, the commit stays in
bops.

### Method

[`2026-11-ledger-contention.sh`](2026-11-ledger-contention.sh) `pulls`:

```sh
bash docs/research/2026-11-ledger-contention.sh pulls /tmp/pulls              # every case
MEASURE_COMMIT=1 bash docs/research/2026-11-ledger-contention.sh pulls /tmp/pulls-c   # and each with bd dolt commit
bash docs/research/2026-11-ledger-contention.sh pulls /tmp/pulls-t takeover   # one case
```

It isolates bd and bops state as `local` does. It seeds one bare remote with
two beads, each labelled `area:seed`, then gives each case its own copy of
that remote and two new clones (`git clone`, `bd bootstrap`) with their own
`BEADS_ACTOR`. No bops runs: A and B make the bd calls bops makes, with the
claim display in the single `bd update` the design proposes (in
`takeover-multi`, the separate calls bops makes today). After A's pull
and push it reads the remote from B, then B writes another bead and pushes, A
pulls again, writes another bead and pushes, and B reads the remote once
more. A case whose pull exits non-zero would run again from the start with
`--strategy ours` and with `--strategy theirs`; only the delete cases did. Each step's row
(exit, the tables a copy of the store shows uncommitted, the bead's
assignee, status, labels, title, priority, notes, updated_at, closed_at,
comment count and newest `bops:` comment, and bd's output) goes to
`<workdir>/pulls.tsv`.

### Limits

- bd 1.3.4 embedded only; a newer bd may commit its union itself or settle
  differently. Re-run `pulls` before relying on this on another bd.
- One host, a local remote, B's edit 1.2 s after A's write. Clock skew
  between real machines was not measured; settling by time assumes clocks
  agree.
- One edit per case, on one bead. Two edits of the same bead by B in one
  window, a three-way meeting, dependency or parent edits and a `deferred`
  park were not run.
- bops was not in the loop: what `claim`, `land`, `release` and `sweep` do
  with a merged row is read from their code, not measured.
- The per-run `pulls.tsv` files are not committed; `pulls` reproduces them
  in about five minutes with `MEASURE_COMMIT=1`.

## Re-measured with claims that do not push (2026-11-27)

> **Measured 2026-11-27** on the same Mac (Darwin 27.2, Apple silicon, 18
> cores), bd 1.3.4, bops built from `391afd1` (main), with the same harness
> and the same shapes as above (its report sections extended; see Method). That build has every step of the
> [push-contention design](../designs/ledger-push-contention.md): one
> `bd update` per display, `bd dolt commit` before every push, `gc`'s
> evidence checks, and, under `lock.mode ref`, a claim that writes its
> display locally and does not push it. Same caveats as above: every
> "machine" is a clone on one Mac, the remote is a local bare repository, and
> no real second machine or real network was in the loop.

### Question

The design expected fewer rejected pushes, no claim hitting the budget on a
push, and less queueing on the store, since a claim no longer pushes and
each display is one `bd update`. That was an estimate. How far did it move
the numbers, and what limits do they now support?

### Answer

- **Claims got fast and stopped going pending.** Claim p50 at 2 x 4 fell
  from 18.2 s to 5.1 s and p95 from the 60 s budget to 25 s; no claim came
  back `ledger_pending` (was 4 of 64). At 4 x 4 claim p50 fell from 35 s to
  8 s and pending claims from 27 of 80 to 1. An uncontended claim makes 6 bd
  calls and 3 git network round trips, against 10 and 11.
- **Per bead, 2 pushes instead of 3, but the ones left race as hard as
  before.** At 2 x 4, 47% of `bd dolt push` attempts were still rejected
  non-fast-forward (was 44%); at 3 x 4, 60%; at 4 x 4, 65%. Lands and
  releases now take all of it, and above 8 writers more of them fail:
  lands not published at once went from 12 to 18 of 80 at 4 x 4.
- **On a fast remote, 8 writers stay well inside the switch condition; 12
  are past it.** At 2 x 4, 2 of 128 land and release pushes failed after
  their tries (`events.jsonl`); at 3 x 4, 17 of 144 (12%); at 4 x 4, 28 of
  158 (18%). The switch condition is more than 1 in 10. One run per shape,
  on one Mac against a local bare repository, so "fast remote" here is the
  fastest one possible.
- **On a slow link, claims pass but pushes do not.** At 2 x 4 with 400 ms
  per git call, claim p50 is 8.8 s (was 35 s) and 1 claim in 40 came back
  `ledger_pending` (was 10 in 40): inside the design's test (p50 under
  30 s, at most 1 claim in 10 pending). But 10 of 78 land and release pushes
  failed after their tries (13%), and 6 of 40 releases came back
  `ledger_pending`. Counting the 2 releases that failed on the store before
  they pushed, as the switch condition says to, it is 12 of 80 (15%); one
  of the 10 was a push the budget stopped after it may have reached the
  remote. Either way it is at or over the switch condition, on a small
  sample.
- **A claim's display reaches the remote within seconds in this loop:**
  p50 9 s and p95 21 s at 2 x 4, p95 53 s at 4 x 4, by the first push
  from the machine that committed after the claim. That is because each
  agent lands seconds after it claims, and it is a timing match, not a read
  of the remote. A real agent
  works minutes between claim and land, and its display waits for the next
  push from any agent on its machine.
- **Ownership still never broke.** One lost display is the known bug: a
  `release --reason done` whose display write hit a lock error at 2 x 4
  with 400 ms was never repaired (1 of 40; filed from the first run, still
  open). Two lands (one at 1 x 4 with latency, one at 4 x 4) wrote their
  landed record but lost their `bops:landed` comment to a lock error;
  `verify` reads the record, not that comment, so it does not count them.

**Supported limits (from these numbers):** unchanged in size, better in
quality. Up to **4 agents per machine** and **8 concurrent writers on a fast
remote**, now with claims of a few seconds (p95 under 30 s) and almost no
pending writes. On a hosted remote with real latency still **one machine of
4 agents** plus occasional single sessions elsewhere (claim p95 39 s at
1 x 4 with 400 ms): two loop machines with 400 ms per call meet the claim
test but are at or over the switch condition on a small sample (13% of
pushes, 15% counting the releases that failed before pushing). A run on two real machines decides that; it was **not
measured**. Above 8 writers the land and release pushes fail more than 1 in
10, so server mode stays the switch.

### Results

Old numbers are from the first run above (bops `648d9a2`, every claim
pushing); new are bops `391afd1`. Same loop: claim, note, land
`--forge none`, release `--reason done`, then `bops sync`.

| Run (machines x agents x loops, delay) | Writers | Claim p50 old / new | p95 old / new | max old / new | Claims failed | Claims `ledger_pending` old / new | Lands not published at once old / new | Releases `ledger_pending` old / new |
|---|---|---|---|---|---|---|---|---|
| 1 x 1 x 8, 0 ms | 1 | 3.8 / 1.9 s | 3.9 / 2.1 s | 3.9 / 2.1 s | 0/8 / 0/8 | 0/8 / 0/8 | 0/8 / 0/8 | 0/8 / 0/8 |
| 1 x 4 x 8, 0 ms | 4 | 12.0 / 4.7 s | 44.9 / 29.0 s | 45.4 / 34.7 s | 0/32 / 0/32 | 0/32 / 0/32 | 0/32 / 0/32 | 0/32 / 0/32 |
| 1 x 4 x 5, 400 ms | 4 | 24.0 / 5.2 s | 61.4 / 39.0 s | 65.0 / 60.1 s | 1/20 / 0/20 | 2/20 / 1/20 | 1/19 / 2/20 | 1/19 / 0/20 |
| **2 x 4 x 8, 0 ms** | **8** | **18.2 / 5.1 s** | **60.0 / 25.0 s** | **67.0 / 51.7 s** | **0/64 / 0/64** | **4/64 / 0/64** | **3/64 / 2/64** | **1/64 / 0/64** |
| 2 x 4 x 5, 400 ms | 8 | 35.1 / 8.8 s | 65.0 / 40.8 s | 68.5 / 65.0 s | 1/40 / 0/40 | 10/40 / 1/40 | 7/39 / 5/40 | 11/39 / 6/40 |
| 3 x 4 x 6, 0 ms | 12 | 27.3 / 6.7 s | 65.0 / 35.0 s | 69.6 / 54.2 s | 0/72 / 0/72 | 14/72 / 0/72 | 5/72 / 8/72 | 9/72 / 9/72 |
| 4 x 4 x 5, 0 ms | 16 | 35.2 / 8.1 s | 65.1 / 33.0 s | 69.6 / 60.1 s | 0/80 / 0/80 | 27/80 / 1/80 | 12/80 / 18/80 | 20/80 / 11/80 |

The three new pending claims (one each at 1 x 4 with latency, 2 x 4 with
latency and 4 x 4) are local write failures, which is all `ledger_pending`
on a claim now means: a display write (the `bops:claimed` comment, in the
one checked) waited for the store until the budget stopped it. The claim
held; `bops sync` wrote it. "Lands not
published at once" are `bops land` exits of 1: all but two "landed
locally; push failed" (five rejections or the budget; a later push carried
the record). Two, one at 1 x 4 with latency and one at 4 x 4, wrote their
record and then hit `database is locked` on the `bops:landed` comment. Releases that failed
outright (one each at 2 x 4 with latency and 4 x 4, `error` on a
`bd show` lock error) left the bead held, as they should: the claim ref and
the display both still show the holder, and the agent must run the release
again (the harness does not, so `verify` counts them as still assigned).

### Ledger pushes

`bd dolt push` calls by land and release (a claim makes none now; the old
counts include claims). "Commands retried" and "five tries" are from the
wrapper's calls; "failed after tries" is from bops's own `ledger_push` lines
in each machine's `events.jsonl` (land and release, every one with `tries`
above 0), the count the switch condition reads. The two sources differ
by a few per run at higher load: a push the budget stopped is a failed
`ledger_push` line even when the wrapper saw `bd dolt push` exit 0 a moment
later (the [limit](#limits) on a stopped bd); a `bd dolt commit` the budget
stopped before any push is a failed `ledger_push` line with no push call
(1 land and 1 release at 3 x 4, 1 land and 2 releases at 4 x 4); and a land or release
that failed before its push (a lock error on a comment, update or show: 1 at
1 x 4 with latency, 2 at 2 x 4 with latency, 2 at 4 x 4) logs no
`ledger_push` line at all, so it is in neither count.

| Run | Pushes old / new | Rejected non-fast-forward old / new | Commands retried old / new | Five tries old / new | Failed after tries (new) |
|---|---|---|---|---|---|
| 1 x 4 x 8, 0 ms | 96 / 64 | 0 / 0 | 0/96 / 0/64 | 0 / 0 | 0/64 |
| 1 x 4 x 5, 400 ms | 55 / 39 | 0 / 0 | 0/55 / 0/39 | 0 / 0 | 1/39 |
| 2 x 4 x 8, 0 ms | 335 / 239 | 148 (44%) / 113 (47%) | 103/189 / 73/128 | 4 / 3 | 2/128 (2%) |
| 2 x 4 x 5, 400 ms | 179 / 138 | 85 (47%) / 66 (48%) | 46/105 / 43/78 | 3 / 1 | 10/78 (13%) |
| 3 x 4 x 6, 0 ms | 496 / 329 | 300 (60%) / 199 (60%) | 152/213 / 108/142 | 20 / 8 | 17/144 (12%) |
| 4 x 4 x 5, 0 ms | 600 / 383 | 410 (68%) / 249 (65%) | 182/230 / 118/155 | 33 / 24 | 28/158 (18%) |

Per land or release, the tries in `events.jsonl` at 4 x 4: 40 took one try,
91 took two to four and 27 took all five. Most failed pushes ran into the
60 s budget, in the pull before a retry, the push, or the `bd dolt commit`
before it; a rejected push ended 1 at 2 x 4, 1 at 2 x 4 with latency, 4 at
3 x 4 and 16 of the 28 at 4 x 4. No claim-path pull failed, except one at 2 x 4 with
latency (`ledger_pull` `failed`, a lock error), which the next pull cleared
(`recovered`). `bops sync` at each agent's end pushed cleanly every time.

### Database-lock errors on one store

| Run | bd calls old / new | Lock errors old / new |
|---|---|---|
| 1 x 1 and 1 x 4, 0 ms | 1,055 / 900 | 0 / 0 |
| 1 x 4 x 5, 400 ms | 503 / 453 | 4 / 1 |
| 2 x 4 x 8, 0 ms | 1,978 / 1,786 | 6 / 1 |
| 3 x 4 x 6, 0 ms | 2,482 / 2,209 | 13 / 7 |
| 2 x 4 x 5, 400 ms | 1,154 / 1,094 | 22 / 11 |
| 4 x 4 x 5, 0 ms | 2,834 / 2,510 | 22 / 9 |

bd calls fell by 5 to 15%, although a `bd dolt commit` now comes before every
push (the final `bops status` per machine is left out), and lock errors fell
by about half or more.
bops's own bead lock (`bead_lock` `waited_ms`) never waited more than 5 ms:
the queueing is in the store, not in bops.

### Where a claim's time goes

Mean seconds per claim, old / new.

| Run | Claim | in `bd dolt pull` | in `bd dolt push` | other bd |
|---|---|---|---|---|
| 1 x 1, 0 ms | 3.8 / 1.9 | 0.5 / 0.4 | 1.1 / 0 | 2.0 / 1.3 |
| 1 x 4, 0 ms | 14.8 / 8.1 | 1.4 / 3.1 | 3.6 / 0 | 9.5 / 4.8 |
| 1 x 4, 400 ms | 28.4 / 11.4 | 3.5 / 4.3 | 7.6 / 0 | 16.4 / 6.4 |
| 2 x 4, 0 ms | 22.1 / 8.0 | 3.8 / 1.9 | 3.8 / 0 | 13.5 / 5.8 |
| 3 x 4, 0 ms | 30.9 / 11.2 | 7.8 / 2.8 | 5.4 / 0 | 15.4 / 8.1 |
| 4 x 4, 0 ms | 39.5 / 12.8 | 10.6 / 4.0 | 8.0 / 0 | 17.7 / 8.5 |
| 2 x 4, 400 ms | 38.2 / 12.9 | 7.4 / 4.6 | 6.7 / 0 | 21.4 / 7.6 |

A claim's time is now its one pull and the store queue. Land and release
took the cost instead: at 4 x 4 a land averaged 31 s (6.5 s pulling, 9.4 s
pushing) and a release 25 s. Uncontended, land makes 6 bd calls and 9 git
round trips, release 7 and 11.

### How long a claim's display takes to reach the remote

From the claim's end to the end of the first successful `bd dolt push` from
the same machine whose `bd dolt commit` (bops commits before every push try)
started after the claim ended (any agent, any command). A push that started
earlier may have carried it too, so this is an upper bound. It is a timing
match, not a read of the remote: `verify` does not read the claim display.
The three claims that came back `ledger_pending` are not timed; their
display was written later by `bops sync`.

| Run | Claims timed | p50 | p95 | max | No later push |
|---|---|---|---|---|---|
| 1 x 1, 0 ms | 8 | 3.1 s | 3.2 s | 3.2 s | 0 |
| 1 x 4, 0 ms | 32 | 5.2 s | 9.6 s | 9.7 s | 0 |
| 1 x 4, 400 ms | 19 | 8.3 s | 18.4 s | 18.4 s | 0 |
| 2 x 4, 0 ms | 64 | 9.2 s | 20.8 s | 25.2 s | 0 |
| 2 x 4, 400 ms | 39 | 15.5 s | 37.8 s | 41.0 s | 0 |
| 3 x 4, 0 ms | 72 | 11.5 s | 27.7 s | 70.3 s | 0 |
| 4 x 4, 0 ms | 79 | 13.5 s | 52.6 s | 87.2 s | 0 |

In this loop the next push is almost always the claiming agent's own land,
a note's length after the claim. With real agents the delay is the time to
the next land, release or `bops sync` from any agent on that machine:
minutes when a loop is busy, and indefinitely when the machine is the only
one working and nothing else lands. "No later push" is 0 by construction
here, since every agent ends with `bops sync`. What shows that nothing was
stranded is each machine's final `bops status` (after every agent's `sync`):
`ledger_publish` with 0 uncommitted rows and 0 commits ahead of the remote,
and no `ledger_pull_failed`, on every machine of every run.

### Verdict for the design

The design's estimate held for the claim and not for the ledger as a
whole. Taking the claim's push away removed the claim from the race: claims
are fast, almost never pending, and never at the budget on a push. But the
land and release pushes left race exactly as hard as every push did before,
so the writer count at which more than 1 push in 10 fails did not move: it
is between 8 and 12 on a fast remote, and about 8 on a 400 ms link. The
design's own test (2 x 4 with 400 ms: claim p50 under 30 s, at most 1 claim
in 10 pending) passes, so server mode is not needed for claims; it stays the
switch for writer counts past 8, and for two loop machines on a slow remote
if a real two-machine run shows more than 1 push in 10 failing.

### Method

As [above](#method), with the harness's new report sections: the claim
display delay, a summary of each machine's `events.jsonl` (`ledger_push`
outcomes and tries by command, `ledger_pull` and the claim's `ledger` step,
`bead_lock` waits), and each machine's `bops status --json` after every
agent's `sync`. The status calls are left out of the bd call counts. The
runs above were made before the harness also recorded the status call's
exit (`status.exit`) and printed status warnings and conflicts; their
reports were re-made with the final harness from the same workdirs, and
every `status.json` had no warnings and no conflict. Each run in its own new scratch directory, one after
another, on the installed bops (`bops version` revision `391afd1`, not
modified):

```sh
bash docs/research/2026-11-ledger-contention.sh local <dir>/lc-1x1 1 1 8
bash docs/research/2026-11-ledger-contention.sh local <dir>/lc-1x4 1 4 8
MEASURE_DELAY_MS=400 bash docs/research/2026-11-ledger-contention.sh local <dir>/lc-1x4-d400 1 4 5
bash docs/research/2026-11-ledger-contention.sh local <dir>/lc-2x4 2 4 8
MEASURE_DELAY_MS=400 bash docs/research/2026-11-ledger-contention.sh local <dir>/lc-2x4-d400 2 4 5
bash docs/research/2026-11-ledger-contention.sh local <dir>/lc-3x4 3 4 6
bash docs/research/2026-11-ledger-contention.sh local <dir>/lc-4x4 4 4 5
```

Wall times: 65 s, 230 s, 296 s, 408 s, 496 s, 447 s and 462 s.

### Limits

All the [limits above](#limits) apply, and:

- **One run per shape, again.** 40 to 80 loops per run; the 13% at 2 x 4
  with 400 ms is 10 of 78, uncertain by several points either way.
- **The display delay is a property of the loop.** This loop lands seconds
  after it claims; real agents do not, so their displays wait longer. What
  the numbers show is that no display from a completed local write was
  stranded, not how long other machines see a held bead as free in
  practice.
- **The switch metric misses pre-push failures.** A land or release that
  fails on the store before its push logs no `ledger_push` line; those grow
  with load, so at high load the push ratio undercounts what went
  unpublished.
- bd 1.3.4 and bops `391afd1` only.

## Pulls over an uncommitted working set (2026-12-04)

> **Measured 2026-12-04** on the same Mac, bd 1.3.4 (Homebrew, embedded
> Dolt), a local bare git repository as the remote, two clones of it. The
> Dolt CLI 2.7.8 only read copies of a store. Every case ran under
> `dolt.auto-commit` on (three times: twice by hand, once with the
> harness), batch and off, with the same exits each time.

### Question

`pushLedger` commits the working set at the start of each try, after that
try's pull. A try whose pull fails without a merge conflict leaves the next
try to pull again before it reaches that commit. If `bd dolt pull` refused to
merge over an uncommitted working set (the rows an auto-merged pull leaves,
[above](#same-row-pulls-on-an-unpushed-claim-display-2026-11-27), or that an
interrupted command left behind), every remaining try would fail at that same
pull and never reach the commit that would clear it. Does it?

### Answer

- **No: bd 1.3.4's pull commits the working set itself before it merges.**
  In every case A's `bd dolt pull` left nothing uncommitted, and A's Dolt
  log showed a `bd: commit pending changes by beads` commit under the merge
  (or as the head when the pull stopped). An uncommitted `issues`, `labels`
  or `comments` table did not make a pull fail, whether the remote edit was
  to another bead, to the same row, to the same bead's labels or comments,
  or absent. The auto-commit policy the pull ran under (on, batch or off)
  changed nothing: under batch and off, the policies in which bd writes
  leave rows uncommitted and so the ones that matter here, the pull
  committed them the same way, and so it did with `off` set by
  `bd config set dolt.auto-commit off` in A's clone (three cases, by hand)
  rather than by the environment. The rejected push before each pull left
  the rows uncommitted in every case, so the commit was the pull's. For
  the auto-merge leftovers in particular, the same-row measurement above
  already saw it: there, A's next merging pull committed them.
- **The only failed pull was a same-cell conflict, and committing first
  would not have changed it.** When B edited the very cell A had left
  uncommitted (`notes`), the pull exited 1 with `merge conflicts in issues
  require operator resolution; merge aborted and working set restored`:
  bops reads that as `ledger_conflict` and stops retrying. The pull had
  already committed A's rows, so a `bd dolt commit` before it would have
  met the same conflict; a committed same-cell edit stops the same way
  ([MULTI-DEV-PLAN §6](../MULTI-DEV-PLAN.md#6-conflicts-and-recovery)).
- **So on bd 1.3.4 `pushLedger` needed no commit before a retry's pull.**
  A pull that fails for another reason (a remote that cannot be reached, a
  store held by another process) does not fail because of the working set,
  and the next pull clears that set when it succeeds; the commit after it
  then prints `Nothing to commit.`. A newer bd that stops committing inside
  its pull would change this, so `pushLedger` now commits before the pull
  that follows a failed pull on any bd version
  ([design, step 1a](../designs/ledger-push-contention.md)); on bd 1.3.4
  that commit only does the pull's commit early. Re-run `dirty` (its log
  row shows the pull's commit) under each policy to see whether another
  bd's pull still commits.
- **The pull's commit sweeps up the whole working set.** It commits every
  uncommitted row in the store, another process's included, under bd's
  generic message, even when the merge then stops on a conflict
  (`notes-samecell`). That is the same sweep as the `bd dolt commit` bops
  runs before each push, which `doctor` already warns of under batch or
  off; it adds no new exposure, but under those policies any bops pull,
  claim-path pulls included, can publish another process's writes at the
  next push.

### Results

A wrote with `BD_DOLT_AUTO_COMMIT=off`, leaving the table shown
uncommitted, and did not push; 1.2 s later B made its edit and pushed. A
then ran `bd dolt push` (rejected, except in `notes-none`), `bd dolt pull`,
`bd dolt commit` and `bd dolt push`, each under the policy measured, and B
pulled to read the remote. The table is the same under on, batch and off.

| Case: A's uncommitted write - B's edit | A uncommitted after its push, before its pull | A pull | A uncommitted after pull | Commit | A push | Remote |
|---|---|---|---|---|---|---|
| notes - none | `issues` | 0 | none | Nothing to commit. | 0 | A's notes |
| notes - title of another bead | `issues` | 0 | none | Nothing to commit. | 0 | both edits |
| notes - title of the same bead | `issues` | 0 (auto-merged) | none | Nothing to commit. | 0 | both edits |
| notes - notes of the same bead | `issues` | **1: merge conflict, aborted** | none (A's notes committed) | Nothing to commit. | 1 (rejected) | B's notes |
| comment - comment on another bead | `comments` | 0 | none | Nothing to commit. | 0 | both comments |
| comment - comment on the same bead | `comments` | 0 | none | Nothing to commit. | 0 | both comments |
| label - label on the same bead | `labels` | 0 | none | Nothing to commit. | 0 | both labels |
| label - title of another bead | `labels` | 0 | none | Nothing to commit. | 0 | both edits |

### Method

[`2026-11-ledger-contention.sh`](2026-11-ledger-contention.sh) `dirty`:

```sh
bash docs/research/2026-11-ledger-contention.sh dirty /tmp/dirty                  # every case, policy on
MEASURE_POLICY=off bash docs/research/2026-11-ledger-contention.sh dirty /tmp/dirty-off   # A's calls under off (or batch)
bash docs/research/2026-11-ledger-contention.sh dirty /tmp/dirty-s notes-samecell  # one case
```

### Limits

- bd 1.3.4 only, one host, a local remote. A pull that fails for a reason
  other than a conflict (an unreachable remote, a held store) was not
  provoked: what matters is that the working set is not a reason, and that
  is what was measured.
- The uncommitted rows were made with `BD_DOLT_AUTO_COMMIT=off`, not by
  killing a command or by an auto-merged pull. An auto-merged pull leaves
  `labels` and `comments` modified (never `conflict`, above), which the
  `label-*` and `comment-*` cases match, and the same-row measurement saw a
  merging pull commit those leftovers; a command killed in the middle of a
  multi-table write or of a merge was not measured. A store left mid-merge
  could make every retry's pull fail for a reason no pull clears; that is
  the same on every bops build and was not tried here. It was tried
  later: [Pulls killed part way](#pulls-killed-part-way-2026-12-08) found
  no kill that left the store mid-merge.
- Only the `issues`, `labels` and `comments` tables were left uncommitted;
  dependencies, events and config were not.

## Pulls killed part way (2026-12-08)

> **Measured 2026-12-08** on the same Mac, bd 1.3.4 (Homebrew, embedded
> Dolt), a local bare git repository as the remote, two clones of it per
> case. A's edit and the killed pull ran under bd's default auto-commit
> policy (the script unsets every `BD_*` variable and sets none for them);
> A's later pull, commit and push ran with `dolt.auto-commit` on. The Dolt
> CLI 2.7.8 only read copies of a store (bops-ube2). Re-run the same day
> with a script that records whether each signal found bd and the real
> time from bd's start to the kill (bops-qy2c); the Answer and Results
> are from that run.

### Question

A `bd dolt pull` that bops runs is cut off when the context it passes to
`bdx.Exec.Run` ends: a command's budget, session-start's pull reserve, or a
signal to bops. bdx then sends bd SIGTERM and, after `bdx.TermGrace` (5 s),
SIGKILL. (`withLockRetry` adds no deadline of its own.) `pushLedgerTries`
does not retry a pull cut off that way: with the context done, it stops
its loop and returns the error. The next pull is a later command's, such as
the next `pushLedger`, `bops sync` or a session-start pull. If a pull cut
off in its merge left the store mid-merge, every one of those pulls could
fail for a reason that is not a merge conflict, and no command would push.
What does a killed pull leave, and does the next `bd dolt pull` go through?

### Answer

- **No kill left the store mid-merge, and every next pull went through.**
  In 24 cases, a SIGTERM or SIGKILL was sent from 63 ms to 1.32 s into a
  pull that had to merge (A and B had each committed an edit to a
  different bead). In 16 `kill` found bd's process; in the other 8 bd had
  already exited, so the signal was only sent. After every one, a copy of
  A's store read `is_merging` 0 in `dolt_merge_status` and nothing in
  `dolt_status`; A's next `bd dolt pull` exited 0, `bd dolt commit`
  printed `Nothing to commit.`, A's push went through and B read A's note
  from the remote.
- **A SIGKILL leaves the store either before the merge or after it, never
  between.** Killed up to 353 ms in (on the second run; 261 ms on the
  first), A's head was still its own `bd: update` commit; from 363 ms (418
  ms on the first run) it was the `Merge branch 'origin/main' into main`
  commit, even where bd was still running and died with 137 (up to 441
  ms). Kills 10 to 37 ms apart over 283-441 ms, 10 ms apart across the
  change (353 and 363 ms), found no third state. The merge and its commit
  land together.
- **In these runs a SIGTERM stopped bd only while it opened the store.**
  At 70 ms the pull exited 1 with `failed to open database: ... context
  canceled` and the store was as before. At 165, 267 and 418 ms `kill`
  found bd, which ran on to `Pull complete.` and exited 0. `kill` also
  finds a bd that has exited but is not yet reaped, so only the 165 ms
  case shows a SIGTERM not stopping a pull bd had started: the SIGKILL at
  167 ms died with 137 and left A's own commit. At 267 ms the nearest
  later SIGKILL that left A's own commit is run 2's at 283 ms, another
  run (run 1's at 261 ms is nearer but earlier); at
  418 ms the SIGKILL found the merge already committed. At 619 ms and
  later bd had exited before the signal. These pulls finished well inside
  the 5 s grace before the SIGKILL; a slow pull, the kind a deadline cuts
  off, was not measured. bops still counts it as failed: Go's `os/exec`
  returns the context's error once its cancel (bdx's SIGTERM) has been
  sent, even when bd then exits 0 (read in Go 1.27.4's `exec.go`,
  `watchCtx`, not measured). So the merge commit is in the store, but
  `pushLedger` logs `ledger_push` failed and the commit waits for the next
  command's push.
- **Session-start reports such a pull as one that did not finish.** When
  its pull reserve ends the pull, `pull` in
  `bops/internal/intent/ownership.go` wraps the context's error as ``bd
  dolt pull did not finish in the <n>s session-start gives it; run `bops
  sync`, which allows 2 minutes``, and session-start returns `ok: false`
  with `sync failed; the facts below are from this machine's last copy`,
  even where bd went on to merge and exit 0, so the store already holds
  the remote's changes. `doltPull` clears a recorded claim-path pull
  failure (`ledger_pull_failed` in `bops status`) only on a pull that
  returns no error, and then not always: `clearPullFailure`
  (`bops/internal/intent/publish.go`) keeps the record when the bead is
  still held and was closed or claimed by another run, or `bd show` of it
  fails, or when the record is of a later pull. So an earlier record stays until
  a later pull succeeds, such as the `bops sync` the message names, and
  a pull with no error is necessary to clear it, not sufficient. Read in
  the code, not measured. Telling this case apart (bd exited 0 after the SIGTERM)
  would be a code change with its own test; none was made.
- **The store's lock files are not a sign of a stuck store.**
  `.beads/embeddeddolt.gate.lock`, `.dolt/noms/LOCK` and the git remote
  cache's `init.lock` and `.dolt-gc.lock` were there after every kill and
  after every clean pull alike, and none stopped the next pull: they are
  held as locks while a process runs, not left as markers.
- **So, as measured, `pushLedger` needs no recovery for a killed pull on
  bd 1.3.4.** The later command's commit and pull find a store that is
  either still behind (and merges as any pull does) or already merged (and
  pulls nothing). The acceptance's "if the next pull fails" did not arise,
  so no code changed. A bd whose pull left a merge open, or a larger merge
  that a kill can land inside (Limits), would change this: nothing in
  `pushLedger` detects an open merge, so re-run `killpull` on a new bd.

### Results

`kill.tsv`, per case: A's push before the pull was rejected
(non-fast-forward) in all 24. "Killed at" is the real time from just
before bd started to just before the kill, read on each side with the
script's `now()` (the wall clock; the script now reads the monotonic
`mono()`, tried on one case only, KILL asked at 150 ms, killed at 168 ms,
and the table below was not re-run), with the delay asked for in
brackets; it ran 11 to 23 ms
past the delay asked, time the old "Killed at" left out (the sleeping
perl's start-up among it). "Found" is whether `kill` found bd's process,
which it does for a bd that has exited but is not yet reaped too.
"Head after the kill" is A's newest Dolt commit, from a copy of its
store. Every case then read `is_merging` 0 and nothing uncommitted, A's
next pull, commit and push exited 0 (the commit with `Nothing to
commit.`), and B's pull read A's note.

| Run | Signal | Killed at, ms (asked) | Found | Killed pull exit | Head after the kill |
|---|---|---|---|---|---|
| 1 | TERM | 70 (50) | found bd | 1 (`context canceled` opening the store) | A's own commit |
| 1 | TERM | 165 (150), 267 (250), 418 (400) | found bd | 0 (`Pull complete.`) | merge |
| 1 | TERM | 619 (600), 916 (900), 1316 (1300) | finished before the signal | 0 (`Pull complete.`) | merge |
| 1 | KILL | 63 (50), 167 (150), 261 (250) | found bd | 137 | A's own commit |
| 1 | KILL | 418 (400) | found bd | 137 | merge |
| 1 | KILL | 614 (600), 911 (900), 1319 (1300) | finished before the signal | 0 | merge |
| 2 | KILL | 283 (270), 307 (290), 321 (310), 353 (330) | found bd | 137 | A's own commit |
| 2 | KILL | 363 (350), 381 (370), 404 (390), 441 (420) | found bd | 137 | merge |
| 2 | KILL | 468 (450), 521 (500) | finished before the signal | 0 | merge |

### Method

[`2026-11-ledger-contention.sh`](2026-11-ledger-contention.sh) `killpull`:

```sh
bash docs/research/2026-11-ledger-contention.sh killpull /tmp/kill1     # TERM and KILL, 50-1300 ms
MEASURE_KILL_SIGS=KILL MEASURE_KILL_MS="0270 290 310 330 350
370 390 420 450 500" \
  bash docs/research/2026-11-ledger-contention.sh killpull /tmp/kill2
```

The second run's list spans two lines and starts with `0270`, which runs
as 270, to check the script reads every line and compares delays as
numbers. `kill.tsv` shows only the normalised 270, so that the input was
`0270` is not checkable from the results, only from the command above.
The killed pull runs the real bd, not the script's shim, so the
signal reaches bd itself. Each case starts from its own copy of the seeded
remote. The script refuses a list set empty, a signal or a delay named
twice (`50 050` included) and a value that is not TERM, KILL or a whole
number, before it seeds anything.

### Limits

- bd 1.3.4 only, one host, a local remote, a two-bead ledger: the merge
  took tens of milliseconds. A larger merge, or one over a slow link, has
  a longer window, and no kill landed inside it with kills 10 ms apart
  across the change. A signal `kill` found bd for may still have arrived
  after bd's work was done, or after bd exited and before the shell
  reaped it; the script does not tell those apart.
  Why no kill was seen part way was not read from Dolt's source: that the
  merge and its commit land together is what the results show, not a
  guarantee.
- Only a clean merge was killed. A pull that would stop on a merge
  conflict aborts its merge itself (above), and was not killed.
- The killed pull ran under bd's default auto-commit policy, which was not
  set or read; A's edit was committed before the pull.
- Only SIGTERM and SIGKILL sent to bd's own pid were tried. bdx does not
  give bd its own process group, so a Ctrl-C at a terminal, or a group
  kill, reaches bd at the same moment bops cancels; and a second Ctrl-C
  makes bops exit without the SIGKILL. Neither was measured, nor what a
  kill does to git processes bd has started.

## Two raw claims of one bead (2026-12-29)

### Question

Two clones each run `bd update <id> --claim` on the same bead before either
syncs. What happens at the sync, does it depend on how close together the
claims are, and does bd 1.4.2 differ from 1.3.4?

### Answer

Both claims exit 0, on both versions. What follows depends on the claims'
`updated_at`, which bd showed in whole seconds:

- **Different seconds: the later claim wins and no command reports a lost
  claim.** The second clone's first push is rejected. Its pull exits 0 and
  prints `Notice: auto-merged issue <id>; assignee, updated_at, started_at
  settled last-write-wins (the older side's edit was superseded)`, and its next
  push succeeds. The notice does not say who lost. When the first clone made
  the older claim, its assignee changes at its next pull.
- **The same second: the pull stops.** `bd dolt pull` in the second clone
  exits 1 with `merge conflicts in issues require operator resolution; merge
  aborted and working set restored`, and its next push fails too. Each clone
  still shows its own claimant.

The versions did not differ in any case.

### Results

Three trials of each case on each version, each with fresh clones; every trial
of a case gave the same result.

| Claims | `updated_at` | Clone B's pull | B's next push | Assignee after |
|---|---|---|---|---|
| A, then B 2 s later | B newer | exit 0 | exit 0 | B in both clones |
| B, then A 2 s later | A newer | exit 0 | exit 0 | A in both clones |
| A and B started together | equal | **exit 1, merge aborted** | **exit 1** | A in A's clone, B in B's |

### Method

For each trial: a bare git remote; clone A runs `bd init`, creates one bead and
pushes; clone B runs `bd bootstrap`. Both claim, with their own `BEADS_ACTOR`,
in the order the table gives. Then A runs `bd dolt push`; B runs `bd dolt
push`, `bd dolt pull` and `bd dolt push`; and A runs `bd dolt pull`. The
assignee and `updated_at` come from `bd show --json`.

### Limits

- One Mac, embedded mode, a local bare remote, one bead per ledger. Server
  mode was not tried.
- In every trial started together the two times were equal. Two claims started
  together that fall either side of a second boundary should settle as
  different seconds do; that was not seen.
- That the equal time causes the stop is inferred: it was equal in every
  trial that stopped and different in every one that did not. bd's source was
  not read.
- Only raw claims were tried, not `bops` writes in the same second.

## Two real machines over GitHub (2027-01-02)

> **Measured 2027-01-02** on a Mac (Darwin 27.3, Apple silicon) and a Windows
> PC running Linux under WSL 2 (x86_64), each with bd 1.5.0 and bops v0.7.4
> (`602793d`), against private scratch repositories on GitHub. Same harness and
> loop as above.

### Question

With 400 ms added to every git call, two clones of 4 agents on one Mac were at
or over the switch condition (13% of pushes failed after their tries). Do two
real machines on a real hosted remote do better or worse?

### Answer

- **Two machines of 4 agents stayed inside the switch condition.** 2 of 80 land
  and release pushes (2.5%) failed after five tries, one on each machine; the
  condition is more than 1 in 10. Later pushes carried both records. Median
  claim 9.7 s, against the condition's 30 s.
- **Nothing was lost.** `verify` found every note, landed record and release
  for all 80 beads of the three runs, and no bead still assigned. No claim or
  release came back `ledger_pending`, and no command hit a database-lock error.
- **The cost is waiting.** At 2 x 4, 14 of 40 lands and 6 of 40 releases took
  60 s or more, and the slowest land took 151 s.
- **The race is as hard as before:** 46% of land and release push attempts were
  rejected at 2 x 4 and 44% at 2 x 2. The retries absorbed it.

**Supported limit on a hosted remote (from these numbers):** two machines of 4
agents each, the same 8 writers as on a fast remote. It rests on one run per
shape on one network, so count failed pushes on your own ledger.

### Results

| Run (machines x agents x loops) | Wall | Claim p50 / p95 / max | Note p50 / p95 / max | Land p50 / p95 / max | Release p50 / p95 / max |
|---|---|---|---|---|---|
| 1 x 4 x 5, Mac only | 478 s | 6.2 / 52.3 / 63.4 s | 13.7 / 42.2 / 48.7 s | 24.9 / 51.5 / 69.9 s | 25.4 / 49.6 / 53.8 s |
| **2 x 4 x 5** | 747 s | 9.7 / 30.3 / 49.7 s | 17.9 / 71.4 / 135.9 s | 38.9 / 121.6 / 151.0 s | 33.2 / 87.8 / 108.3 s |
| 2 x 2 x 5 | 408 s | 5.9 / 14.9 / 16.8 s | 4.8 / 29.2 / 49.3 s | 26.1 / 57.6 / 65.6 s | 24.9 / 35.8 / 41.8 s |

Every claim, note and release exited 0. Two lands at 2 x 4 exited 1, `landed
locally; push failed`.

| Run | Land and release pushes | Retried | Failed after their tries | Push attempts, rejected | Claim display to remote p50 / p95 / max |
|---|---|---|---|---|---|
| 1 x 4 x 5 | 40 | 0 | 0 | 40, 0 | 12.8 / 27.3 / 29.4 s |
| **2 x 4 x 5** | 80 | 39 | **2** | 144, 66 | 20.7 / 61.9 / 65.1 s |
| 2 x 2 x 5 | 40 | 23 | 0 | 72, 32 | 21.1 / 43.8 / 47.1 s |

At 2 x 4 the machines fared alike: claim p50 8.7 s on the Mac and 10.9 s on
WSL, land p50 38.6 and 38.9 s.

### Method

The [two-machine runbook](2026-12-two-machine-runbook.md): one freshly seeded
private repository per shape, both halves started on the same second (0 s late
on each), then `verify` and `report` over both machines' packs. Clocks were
within 0.03 s of `pool.ntp.org`. One `git ls-remote` took about 0.6 s from
either machine. The Mac used SSH on port 22 and WSL used port 443, for the
reason below.

**A first 2 x 4 attempt was discarded.** From WSL's network, new SSH connections
to GitHub on port 22 hung when several opened close together: the first four
lookups took under a second, and the next hung for 20 s. `bd bootstrap` allows
its lookup of `refs/dolt/data` 10 s and hides why it failed, so setup stopped
with `No active beads workspace found`. Over port 443 (`ssh.github.com`), 40 of
40 lookups, four at a time, took 0.5 s. What limited port 22 was not found. The
harness now retries that setup step, and the repository was replaced.

### Limits

- **One run per shape, one network, one morning.** 2 failures in 80
  could be a true rate anywhere from under 1% to about 9%, and pushes that race
  each other are not independent, so the range is wider than that.
- **bd and bops changed since the 400 ms runs** (1.3.4 and `391afd1` then), so
  the gap between 13% and 2.5% is not all down to the network.
- **Not a full agent.** As above, this loop runs its commands back to back.
  Real agents overlap less.
- More than two machines, and more than 8 writers, were not measured on a
  hosted remote.
