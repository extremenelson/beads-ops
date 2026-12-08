#!/usr/bin/env bash
# Exercise bd-lint-claim.sh against a stub bd emitting upstream's documented JSON shapes.
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
TMP=$(mktemp -d); cp "$HERE/bd-stub" "$TMP/bd"; chmod +x "$TMP/bd"
export PATH="$TMP:$PATH"
L="$HERE/../bd-lint-claim.sh"
rc=0
"$L" bd-good --actor alex --machine debian-box >/dev/null; [ $? -eq 0 ] || { echo "FAIL: bd-good should be workable"; rc=1; }
"$L" bd-bad  --actor alex --machine debian-box >/dev/null; [ $? -eq 1 ] || { echo "FAIL: bd-bad should not be workable"; rc=1; }
n=$("$L" bd-bad --actor alex --json | jq '.fails|length'); [ "$n" = 5 ] || { echo "FAIL: expected 5 fails on bd-bad, got $n"; rc=1; }
# Row 8 flags needs-human and, during the transition, the legacy needs:human.
row8() { "$L" "$1" --actor alex --machine debian-box --json | jq -r '[.fails[] | select(startswith("8 "))] | length'; }
[ "$(row8 bd-good)" = 0 ] || { echo "FAIL: bd-good should pass row 8"; rc=1; }
[ "$(row8 bd-bad)" = 1 ] || { echo "FAIL: row 8 should flag needs-human on bd-bad"; rc=1; }
[ "$(row8 bd-legacy)" = 1 ] || { echo "FAIL: row 8 should flag the legacy needs:human on bd-legacy"; rc=1; }
n=$("$L" bd-legacy --actor alex --machine debian-box --json | jq '.fails|length'); [ "$n" = 1 ] || { echo "FAIL: bd-legacy should fail only row 8, got $n fails"; rc=1; }

# The workable line names the claim command the ledger takes: bops claim where
# bops is on PATH and the repo's .bops.json leaves the claim lock on, the plain
# bd claim otherwise. Each case runs in its own directory; outside a git repo the
# script reads that directory's .bops.json, inside one the repo root's.
for t in jq bash git; do ln -s "$(command -v "$t")" "$TMP/$t"; done   # keep them when PATH loses bops's directory
NOBOPS="$TMP"; IFS=:; for d in $PATH; do [ "$d" = "$TMP" ] || [ -x "$d/bops" ] || NOBOPS="$NOBOPS:$d"; done; unset IFS
WITHBOPS="$TMP/withbops"; mkdir -p "$WITHBOPS"; printf '#!/bin/sh\nexit 0\n' >"$WITHBOPS/bops"; chmod +x "$WITHBOPS/bops"
mkdir -p "$TMP/plain" "$TMP/lockoff" "$TMP/badcfg" "$TMP/repo/sub"; printf '{"lock":{"mode":"none"}}\n' >"$TMP/lockoff/.bops.json"
printf '{"lock":\n' >"$TMP/badcfg/.bops.json"
# A git repo whose root turns the lock off, run from a subdirectory: the root's file counts.
git init -q "$TMP/repo"; cp "$TMP/lockoff/.bops.json" "$TMP/repo/.bops.json"
workable() { (cd "$TMP/$2" && PATH="$1" "$L" bd-good --actor alex --machine debian-box --no-sync | grep '^-- workable'); }
line=$(workable "$WITHBOPS:$NOBOPS" plain)
[ "$line" = "-- workable: bops claim bd-good" ] || { echo "FAIL: on a bops ledger the workable line should be bops claim, got: $line"; rc=1; }
line=$(workable "$NOBOPS" plain)
[ "$line" = "-- workable: bd update bd-good --claim" ] || { echo "FAIL: without bops the workable line should be bd update --claim, got: $line"; rc=1; }
line=$(workable "$WITHBOPS:$NOBOPS" lockoff)
[ "$line" = "-- workable: bd update bd-good --claim" ] || { echo "FAIL: with lock.mode none the workable line should be bd update --claim, got: $line"; rc=1; }
line=$(workable "$WITHBOPS:$NOBOPS" repo/sub)
[ "$line" = "-- workable: bd update bd-good --claim" ] || { echo "FAIL: a subdirectory should read the repo root's .bops.json, got: $line"; rc=1; }
line=$(workable "$WITHBOPS:$NOBOPS" badcfg)
[ "$line" = "-- workable: bd update bd-good --claim" ] || { echo "FAIL: a .bops.json bops cannot load should give bd update --claim, got: $line"; rc=1; }
# --json is the same shape and content with or without bops.
j1=$(cd "$TMP/plain" && PATH="$WITHBOPS:$NOBOPS" "$L" bd-good --actor alex --machine debian-box --no-sync --json)
j2=$(cd "$TMP/plain" && PATH="$NOBOPS" "$L" bd-good --actor alex --machine debian-box --no-sync --json)
[ -n "$j1" ] && [ "$j1" = "$j2" ] || { echo "FAIL: --json output should not depend on bops"; rc=1; }
[ "$(printf '%s' "$j1" | jq -c 'keys')" = '["fails","id","passes","warns","workable"]' ] || { echo "FAIL: --json keys changed: $j1"; rc=1; }

[ $rc -eq 0 ] && echo "ok: lint stub tests pass"
rm -rf "$TMP"; exit $rc
