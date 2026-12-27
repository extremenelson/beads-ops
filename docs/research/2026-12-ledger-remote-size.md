# Why the ledger on GitHub stays large after a squash

> **Measured 2026-12-27** on one Mac (Darwin 27.3, Apple silicon), bd 1.4.2
> (Homebrew), embedded Dolt, with local bare git repositories as remotes
> (bops-lmw1). Nothing here was run against GitHub: the real `refs/dolt/data`
> was only read, and tested as a scratch copy. Re-check on a newer bd.

## Question

The 2026-12-16 flatten shrank the local ledger to about 6 MB, but
`refs/dolt/data` on GitHub still held 62 MB ten days later. What keeps the old
data there, and what removes it safely?

## Answer

- **The remote's manifest still names every old table file.** A push, forced or
  not, uploads the chunks the remote lacks as new table files and adds them to
  the manifest. Nothing is taken out, so the old files are current data as far
  as Dolt and git can tell. Neither git's garbage collection nor `dolt gc` on a
  clone can drop them.
- **`bd dolt remote reset-data origin` removes them.** It is bd's own command
  for this: it deletes `refs/dolt/data` and rebuilds it from the local ledger.
  On a scratch copy of our real ref, the stored size went from 65.7 MB to
  1.8 MB, and all 383 beads exported identically before and after.
- **It has not been run on the real remote.** That is a lead's decision; see
  [Running it on the real remote](#running-it-on-the-real-remote).

The bd project documents the same cause and command in its
[History Bloat](https://beads.gascity.com/recovery/history-squash.md) guide
(read 2026-12-27).

## What the real ref holds

Read 2026-12-27 from the local transfer cache, at commit `8d9548f`:

| | |
|---|---|
| Table files in the tree | 20, all named by the manifest |
| Tree size | 126.5 MB |
| Stored size in git, whole ref | 65.7 MB |
| In the 3 oldest table files | 125.8 MB of the tree |

Those three files were already there in the oldest commit the ref still has
(2026-12-25). Everything pushed since adds up to 0.7 MB.

The old data costs something beyond GitHub's storage. A new clone's
`bd bootstrap` copies it all:

| New clone, from a scratch copy of the ref | As it is | After the reset |
|---|---|---|
| Tree size | 126.5 MB | 2.0 MB |
| Stored size in git | 65.7 MB | 1.8 MB |
| Ledger on disk after `bd bootstrap` | 182 MB | 5 MB |
| `bd bootstrap`, local remote | 5.6 s | 1.3 s |

## Reproduction

[`2026-12-ledger-remote-size.sh`](2026-12-ledger-remote-size.sh) builds a small
ledger in a scratch directory, rewrites one bead with random text 36 times,
flattens, force-pushes, then clears the remote. Each run takes about 45 s:

```bash
bash docs/research/2026-12-ledger-remote-size.sh "$(mktemp -d)"          # reset-data
bash docs/research/2026-12-ledger-remote-size.sh "$(mktemp -d)" swap     # by hand, see below
bash docs/research/2026-12-ledger-remote-size.sh "$(mktemp -d)" delete   # by hand, see below
```

| Remote's tree | Table files | Bytes |
|---|---|---|
| Before the flatten, 121 commits | 6 | 2,854,912 |
| After flatten and forced push, 2 commits | 8 | 2,855,937 |
| After `reset-data` | 2 | 96,177 |
| After two clones each wrote and pushed again | 6 | 104,872 |

The flatten and forced push made the remote slightly larger. After the reset, a
second clone that already had the squashed history kept working without being
replaced: it pulled, wrote and pushed, a third clone bootstrapped, and all
three held the same beads. bd's guide says every other clone must re-clone. That
is already required after a squash, and still applies to any clone that holds
the old history: its next sync puts the old data back
([PROCESS §8](../PROCESS.md#8-multi-machine-and-offline)).

## Other ways tried

Both end at the same size as `reset-data`.

- **`swap`:** push the ledger to a second, empty repository, then replace
  `refs/dolt/data` with one `git push --force-with-lease`. The remote is never
  without its data, and a push from another machine in between makes the swap
  fail instead of being lost (tested). It takes more steps.
- **`delete`:** delete the ref by hand, then push. This is what `reset-data`
  does on an embedded ledger, and bd's guide warns against doing it by hand
  through a Dolt server.

## Running it on the real remote

On an embedded ledger, which is what this repo uses, `reset-data` deletes the
remote's data first and then pushes. Until that push finishes, the remote has no
ledger, and anything another machine pushed that this clone has not pulled is
lost. So:

1. Stop every writer on every machine, and run `bops sync` on each clone.
2. On one clone, run `bops sync` again, then keep a copy of the current ref so
   that it can be put back:
   ```bash
   git fetch origin refs/dolt/data:refs/backup/dolt-data
   ```
3. Run `bd dolt remote reset-data origin`, which asks for confirmation. If it
   stops partway, run it again, or restore the copy with
   `git push --force origin refs/backup/dolt-data:refs/dolt/data`.
4. Check that `bops doctor` passes and that `bd bootstrap` in a new clone gives
   the same beads. Then delete the copy with
   `git update-ref -d refs/backup/dolt-data`.

Claim refs (`refs/bops/`) and code branches are left alone (checked in scratch). After any later
squash, step 3 does the job once the forced push in PROCESS §8 step 3 is done.

## Not tested

- Any of this against GitHub. The restore in step 3 was rehearsed on the scratch
  copy only: it brought back the same commit, and a new clone bootstrapped from it.
- bd 1.3.4, or a ledger behind a Dolt server.
- When GitHub frees the old objects. New clones stop downloading them as soon as
  no ref reaches them.

## The local transfer cache

Each clone keeps its own git copy of the remote under
`.dolt/git-remote-cache`, 168 MB in ours. In a scratch clone, moving it away was
harmless: the next `bd dolt pull` built it again and the push after it worked.
It came back at almost the same size, because the remote was still large, so
clear it only after the remote is reset, and with no `bd` or `bops` running.
