#!/usr/bin/env bash
# Reproduce, in scratch repositories only, why refs/dolt/data stays large after
# a flatten and a forced push, and test three ways to make it small again.
# Results: 2026-12-ledger-remote-size.md.
#
# usage: bash 2026-12-ledger-remote-size.sh <empty-workdir> [reset|swap|delete]
#   reset   bd dolt remote reset-data, the built-in command (default)
#   swap    push the ledger to a second, empty bare repository, then replace
#           the ref on the first with one leased git push
#   delete  delete the ref, then push the ledger again
#
# Every remote is a bare repository inside <workdir>; the script stops if bd
# reports any other. Needs bd, git, jq and python3.
set -euo pipefail
D=${1:?usage: $0 <empty-workdir> [reset|swap|delete]}; MODE=${2:-reset}
case $MODE in reset|swap|delete) ;; *) echo "unknown mode $MODE" >&2; exit 2;; esac
mkdir -p "$D"; D=$(cd "$D" && pwd -P)
[ -z "$(ls -A "$D")" ] || { echo "$D is not empty" >&2; exit 2; }
unset BEADS_DIR BEADS_DB
export BD_NON_INTERACTIVE=1 BEADS_ACTOR=tester GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GIT_DEFAULT_HASH=sha1
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.invalid GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.invalid
REF=refs/dolt/data
cd "$D"

commits() { (cd "$1" && bd flatten --dry-run --json | jq .commit_count); }
beads()   { (cd "$1" && bd list --all --limit 0 --json | jq -c 'map([.id,.title,.description])|sort' | git hash-object --stdin); }
only_scratch() { (cd "$1" && bd dolt remote list --json | jq -e --arg d "$D/" 'tostring | (contains($d)) and (contains("github")|not)' >/dev/null) || { echo "ABORT: $1 has a remote outside $D" >&2; exit 9; }; }
# state <label> <bare repo>: files in the ref's tree, how many the manifest
# names, and their bytes
state() {
  python3 - "$1" "$2" "$REF" <<'PY'
import subprocess, sys
label, repo, ref = sys.argv[1:]
g = lambda *a: subprocess.check_output(["git", "--git-dir", repo, *a], text=True)
f = g("show", ref + ":manifest").split(":")
named = set(f[5::2])
size = refd = other = 0
files = set()
for line in g("ls-tree", "-r", "-l", ref).splitlines():
    meta, path = line.split("\t")
    if path == "manifest": continue
    n = int(meta.split()[3]); base = path.split("/")[0].removesuffix(".darc")
    files.add(base); size += n
    if base not in named: other += n
print(f"{label:<46} files={len(files):<3} unreferenced_bytes={other:<4} tree_bytes={size}")
PY
}
write() { # write <clone> <n>: n rewrites of random text, so old versions are real bytes
  (cd "$1" && for _ in $(seq "$2"); do
     python3 -c 'import os,base64;print(base64.b64encode(os.urandom(45000)).decode())' > "$D/text"
     bd update "$ID" --body-file "$D/text" >/dev/null; done)
}

git init -q --bare origin.git
git clone -q "file://$D/origin.git" A 2>/dev/null
cd A; git commit -q --allow-empty -m init; git push -q origin HEAD
bd init -p tst --skip-agents --skip-hooks -q </dev/null >"$D/init.log" 2>&1
cd ..; only_scratch A
ID=$(cd A && bd create "kept" --json | jq -r .id)
for _ in 1 2 3; do write A 12; (cd A && bd dolt push >/dev/null 2>&1); done
state "before flatten ($(commits A) commits)" origin.git

(cd A && bd flatten --force >/dev/null && bd dolt push --force >/dev/null 2>&1)
state "after flatten + forced push ($(commits A) commits)" origin.git

git clone -q "file://$D/origin.git" B 2>/dev/null
(cd B && bd bootstrap --yes >/dev/null 2>&1); chmod 700 B/.beads; only_scratch B
echo "a new clone's ledger, before: $(du -sk B/.beads/embeddeddolt | cut -f1) KB"
# A bops claim ref lives on the same remote, and must survive.
git --git-dir=origin.git update-ref refs/bops/claims/tst-x refs/heads/"$(git -C A branch --show-current)"
WANT=$(beads A); OLD=$(git --git-dir=origin.git rev-parse $REF)

if [ "$MODE" = reset ]; then
  (cd A && bd dolt remote reset-data origin --yes >"$D/reset.log" 2>&1) || { cat "$D/reset.log"; exit 1; }
  echo "refs left on the remote: $(git --git-dir=origin.git for-each-ref --format="%(refname)" | tr "\n" " ")"
elif [ "$MODE" = swap ]; then
  git init -q --bare slim.git; git --git-dir=slim.git fetch -q "file://$D/origin.git" "HEAD:refs/heads/seed"
  (cd A && bd dolt remote add slim "git+file://$D/slim.git" >/dev/null 2>&1; bd dolt push --remote slim >/dev/null 2>&1)
  state "the second repository" slim.git
  swap() { git --git-dir=slim.git push -q --force-with-lease=$REF:"$OLD" "file://$D/origin.git" $REF:$REF 2>"$D/swap.err"; }
  # A write that lands between the copy and the swap must stop the swap.
  (cd B && bd create "raced the swap" >/dev/null && bd dolt push >/dev/null)
  if swap; then echo "FAIL: the swap overwrote B's push"; exit 1; fi
  echo "a push that raced the swap: refused ($(grep -o 'stale info' "$D/swap.err" | head -1))"
  OLD=$(git --git-dir=origin.git rev-parse $REF)
  (cd A && bd dolt pull >/dev/null && bd dolt push --remote slim >/dev/null 2>&1)
  WANT=$(beads A); swap
  (cd A && bd dolt remote remove slim >/dev/null 2>&1)
else
  git --git-dir=origin.git update-ref -d $REF "$OLD"
  (cd A && bd dolt push >/dev/null 2>&1)
fi
[ "$(beads A)" = "$WANT" ] || { echo "FAIL: A's beads changed"; exit 1; }
state "after $MODE" origin.git

echo "== A and B carry on without re-bootstrapping"
(cd B && bd create "from B" >/dev/null && bd dolt pull >/dev/null && bd dolt push >/dev/null); state "after B pulls, writes and pushes" origin.git
(cd A && bd dolt pull >/dev/null && bd create "from A" >/dev/null && bd dolt push >/dev/null); state "after A pulls, writes and pushes" origin.git
(cd B && bd dolt pull >/dev/null)
git clone -q "file://$D/origin.git" C 2>/dev/null; (cd C && bd bootstrap --yes >/dev/null 2>&1); chmod 700 C/.beads
echo "a new clone's ledger, after: $(du -sk C/.beads/embeddeddolt | cut -f1) KB"
[ "$(beads A)" = "$(beads B)" ] && [ "$(beads A)" = "$(beads C)" ] && echo "beads: A, B and the new clone agree"
echo "commits: A=$(commits A) B=$(commits B) C=$(commits C)"
