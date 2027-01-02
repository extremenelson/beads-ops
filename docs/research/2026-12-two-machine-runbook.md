# Runbook: ledger contention on two real machines over a hosted remote

Every contention number so far came from one Mac with a local bare remote,
plus a fixed delay per git call to stand in for a slower link
([results](2026-11-ledger-contention.md#re-measured-with-claims-that-do-not-push-2026-11-27)).
This runbook measures the same loop on two real machines, a Mac and a Linux
host, pushing to a private scratch repository on GitHub. Its numbers decide
the hosted-remote limit in MULTI-DEV-PLAN §1 and PROCESS §8.

It was run on 2027-01-02, with a Windows PC under WSL 2 as the Linux host:
[results](2026-11-ledger-contention.md#two-real-machines-over-github-2027-01-02).

**Never point the harness at a real project.** It writes `refs/dolt/data`
and `refs/bops/claims/*` to the remote. Each shape gets its own new, empty,
private scratch repository, which you delete afterwards. `seed` refuses a
repository with any refs, and `run` refuses a ledger that `seed` did not
make.

## What runs

| Shape | Machines × agents × loops | Mac | Linux | Scratch repo | Beads |
|---|---|---|---|---|---|
| A | 1 × 4 × 5 | machine 0, 4 agents | idle | `bops-lc-1x4` | 20 |
| B | 2 × 4 × 5 | machine 0, 4 agents | machine 1, 4 agents | `bops-lc-2x4` | 40 |
| C | 2 × 2 × 5 | machine 0, 2 agents | machine 1, 2 agents | `bops-lc-2x2` | 20 |

Shape A is the one-machine baseline on the real remote. Shape B is the run
the limit depends on. Shape C shows whether two smaller machines stay inside
the switch condition. Each shape seeds its own repository, so every run
starts from a fresh ledger, as the earlier runs did. Expect about 5 to 15
minutes per shape.

Every run stays isolated, as before. `XDG_STATE_HOME`, `XDG_CONFIG_HOME` and
`TMPDIR` point into the run's work directory, and every `BEADS_*`, `BD_*` and
`BOPS_*` variable is unset, so your real `~/.local/state/bops` and bd config
are never touched. Your `~/.gitconfig` and `~/.ssh` still apply. Because
`XDG_CONFIG_HOME` is moved, a credential helper set in `~/.config/git/config`
or by `gh` under `~/.config/gh` is not seen. **Use SSH URLs**
(`git@github.com:...`), which only need your SSH agent or key.

## 0. Once, on both machines: tools

Both machines must run the same harness and the same bops, built from one
commit. On the Mac, other sessions may reinstall `bops` while you measure, so
build a private copy for the run on both machines.

```sh
# The beads-ops checkout (clone it first on Linux if it has none).
cd ~/work/repos/personal/beads-ops   # Linux: wherever the checkout lives
git fetch origin
git checkout --detach origin/main     # or the PR branch until it merges
git rev-parse --short HEAD            # must print the same on both machines

mkdir -p ~/lc/tools
(cd bops && go build -o ~/lc/tools/bops ./cmd/bops)   # Go 1.24 or newer
export PATH=~/lc/tools:$PATH          # in every shell used below
H=$PWD/docs/research/2026-11-ledger-contention.sh
```

The brief says `go install ./cmd/bops`. That also works, but it replaces the
`bops` on your PATH, so the build above is safer while other sessions run.

**Linux only: the same bd as the Mac (1.5.0 here), jq, perl.** The Mac already has them.

```sh
# Pick amd64 or arm64 to match `uname -m` (x86_64 = amd64, aarch64 = arm64).
cd /tmp && gh release download v1.5.0 -R gastownhall/beads \
  -p 'beads_1.5.0_linux_amd64.tar.gz' -p checksums.txt
grep linux_amd64 checksums.txt | sha256sum -c -
tar -xzf beads_1.5.0_linux_amd64.tar.gz bd && mv bd ~/lc/tools/
bd version                             # bd version 1.5.0
sudo apt-get install -y jq perl git   # or your distro's equivalent
```

If you have no `gh` on Linux, download the same asset from
<https://github.com/gastownhall/beads/releases/tag/v1.5.0>.

**Clocks.** Agents start on a shared wall-clock minute, so both clocks must
agree to within a second. On Linux, `timedatectl` should show
`System clock synchronized: yes`. The harness's `preflight` (step 2) measures
each machine against `pool.ntp.org` and fails above 1 s. If UDP port 123 is
blocked, set `MEASURE_NTP` to an NTP server you can reach.

**SSH to GitHub from both:** `ssh -T git@github.com` greets you by your login.

**If connections hang on port 22,** as they did from WSL on one network when
several opened at once, use GitHub's SSH on port 443 in every shell on that
machine. The repository URLs stay the same:

```sh
export GIT_SSH_COMMAND="ssh -o BatchMode=yes -p 443 -o HostName=ssh.github.com -o HostKeyAlias=github.com"
```

If git's default object format is sha256 on either machine, also
`export GIT_DEFAULT_HASH=sha1`.

## 1. Mac: create the scratch repositories (owner)

```sh
OWNER=$(gh api user -q .login)
for s in 1x4 2x4 2x2; do
  gh repo create "$OWNER/bops-lc-$s" --private \
    --description "Throwaway: bops ledger contention measurement. Delete after use."
done
```

Do not add a README, licence or .gitignore: the repository must have no refs.

## 2. Each shape

Run these steps for B and C. Shape A is the same with the Linux steps left
out (see the end of this section). Set the shape's variables in every shell,
on both machines:

```sh
S=2x4; AGENTS=4; LOOPS=5; BEADS=40             # shape B
# S=2x2; AGENTS=2; LOOPS=5; BEADS=20           # shape C
URL=git@github.com:OWNER/bops-lc-$S.git        # OWNER = your GitHub login
```

**2a. Mac: preflight and seed.** The work directory must be new.

```sh
bash $H preflight ~/lc/$S-mac $URL     # remote empty; clock within 1 s
bash $H seed      ~/lc/$S-mac $URL $BEADS
```

**2b. Linux: preflight.**

```sh
bash $H preflight ~/lc/$S-linux $URL   # remote holds a ledger; clock within 1 s
```

Both preflights must exit 0. They print the bops revision; it must match
across the two machines.

**2c. Agree a start.** Pick a UTC minute at least 3 minutes ahead, which
leaves time for each machine to clone and bootstrap first. `date -u +%H:%M`
shows the time now. Say it is `14:05`:

```sh
# Mac:
bash $H run ~/lc/$S-mac   $URL 0 1 $AGENTS $LOOPS 14:05 | tee ~/lc/$S-mac.out
# Linux:
bash $H run ~/lc/$S-linux $URL 1 1 $AGENTS $LOOPS 14:05 | tee ~/lc/$S-linux.out
```

The third argument is the machine number: the Mac is 0 and Linux is 1, so
each works its own beads. Each machine prints `starting in Ns`, waits, runs,
and then prints its own report. If either prints
`warning: start time passed`, its agents started late and the shape is not
valid. Delete and re-create that repository (steps 4 and 1), then run the
shape again with a later start.

**2d. Linux: pack the results and copy them to the Mac.**

```sh
bash $H pack ~/lc/$S-linux ~/lc/$S-linux.tgz   # a few hundred KB; no clones
```

Copy `~/lc/$S-linux.tgz` to the Mac as `~/lc/packs/$S-linux.tgz`, for
example `scp linuxhost:lc/$S-linux.tgz ~/lc/packs/` (run `mkdir -p ~/lc/packs`
first), or use `tailscale file cp`, a USB stick, or anything else that moves
a file. Keep the pack outside the work directories.

**2e. Mac: verify and report, while the repository still exists.**

```sh
bash $H verify ~/lc/$S-mac $URL ~/lc/packs/$S-linux.tgz | tee ~/lc/$S-verify.txt
bash $H report ~/lc/$S-mac ~/lc/packs/$S-linux.tgz     > ~/lc/$S-report.txt
bash $H pack   ~/lc/$S-mac ~/lc/packs/$S-mac.tgz
```

`verify` makes a fresh clone of the scratch repository and checks every
bead either machine worked for its note, its landed record and its release.
`report` merges both machines' results into one set of tables. A pack is
unpacked beside itself, in `<pack>.d`.

**Shape A (1 × 4, Mac only):** with `S=1x4; AGENTS=4; LOOPS=5; BEADS=20`, run
2a, then the Mac line of 2c (you may leave out the start time), then
`verify ~/lc/1x4-mac $URL`, `report ~/lc/1x4-mac` and `pack` as in 2e.

## 3. Hand the results back

Leave `~/lc/packs/` (the `*-mac.tgz` and `*-linux.tgz` files) and the
`~/lc/*-verify.txt`, `*-report.txt` and `*.out` files on the Mac. Then tell
the agent the shapes are done. The agent writes the dated section of the
research note from them and revises MULTI-DEV-PLAN §1 and PROCESS §8. The
packs are enough to re-make every report. Only `verify` needs the remote,
and you ran it in 2e.

## 4. Delete the scratch repositories

Delete them once every shape's `verify` has run:

```sh
gh auth refresh -h github.com -s delete_repo   # once, if gh lacks the scope
OWNER=$(gh api user -q .login)
for s in 1x4 2x4 2x2; do gh repo delete "$OWNER/bops-lc-$s" --yes; done
gh repo list "$OWNER" --limit 200 | grep bops-lc- || echo "all deleted"
```

Then remove the local work directories, which hold the clones: on Linux
`rm -rf ~/lc`, and on the Mac `rm -rf ~/lc/*-mac` once the agent has the
packs. bd and Dolt also queue usage events under `~/.beads` and `~/.dolt` on
both machines. The harness does not isolate those, and they are harmless.

## Testing the split locally

The split mode was tested on one Mac, with two work directories standing in
for two machines against a local bare repository:

```sh
git init -q --bare /tmp/sim/origin.git
bash $H seed /tmp/sim/A /tmp/sim/origin.git 8
start=$(( $(date +%s) + 40 ))
bash $H run /tmp/sim/A /tmp/sim/origin.git 0 1 2 2 $start &
bash $H run /tmp/sim/B /tmp/sim/origin.git 1 1 2 2 $start; wait
bash $H pack /tmp/sim/B /tmp/sim-packs/B.tgz
bash $H verify /tmp/sim/A /tmp/sim/origin.git /tmp/sim-packs/B.tgz
bash $H report /tmp/sim/A /tmp/sim-packs/B.tgz
```

Both halves started on the agreed second (`0 s late`). `verify` found all 8
beads, with no write lost and none still assigned. `report` merged both
machines' results: 8 of 8 claims, notes, lands and releases ok, and each
machine's final status clean. 17 of 37 `bd dolt push` calls were rejected
and retried, and none gave up. The Linux pack in the test was 12 KB.
