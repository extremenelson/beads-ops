#!/usr/bin/env bash
# Run the bops Go tests, with internal/intent split across processes.
#
#   scripts/test-bops.sh [-v] [package...]     (packages as go test takes them,
#                                               from bops/; default ./...)
#
# internal/intent holds most of the suite's run time and its tests run one at
# a time: many use t.Setenv, which t.Parallel forbids. So this builds its test
# binary once and runs it in several processes, each with its own share of the
# tests. The other packages go to one ordinary go test beside them.
#
# No test may be lost to the split: every test the binary lists must report
# exactly one result, or the run fails.
#
# BOPS_TEST_SHARDS sets the process count. Default: a quarter of the CPUs, at
# least 2 and at most 4, so that several agents testing at once still fit.
# -v prints a result line per test. Exit 0: all passed. 1: a failure, or a
# test with no result. 2: usage or setup error.
set -uo pipefail
export LC_ALL=C
cd "$(dirname "$0")/../bops" || exit 2

verbose=
if [ "${1:-}" = -v ]; then verbose=-v; shift; fi
[ $# -gt 0 ] || set -- ./...

shards=${BOPS_TEST_SHARDS:-}
if [ -z "$shards" ]; then
  cpus=$(getconf _NPROCESSORS_ONLN 2>/dev/null) || cpus=
  case "$cpus" in '' | *[!0-9]*) cpus=1 ;; esac
  shards=$((cpus / 4))
  ((shards < 2)) && shards=2
  ((shards > 4)) && shards=4
fi
case "$shards" in
  [1-9] | [1-9][0-9]) ;;
  *) echo "test-bops: BOPS_TEST_SHARDS must be 1 to 99, not '$shards'" >&2; exit 2 ;;
esac

listed=$(go list "$@") || exit 2
[ -n "$listed" ] || { echo "test-bops: no packages match: $*" >&2; exit 2; }
rest=() intent=
while IFS= read -r p; do
  case "$p" in
    */internal/intent) intent=$p ;;
    *) rest+=("$p") ;;
  esac
done <<<"$listed"

work=$(mktemp -d) || exit 2
pids=()
# shellcheck disable=SC2329 # run by the trap below
cleanup() {
  for p in ${pids[@]+"${pids[@]}"}; do kill "$p" 2>/dev/null; done
  rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

rc=0 n=0
if [ -n "$intent" ]; then
  go test -c -o "$work/intent.test" "$intent" || exit 1
  # The binary runs from the package's directory, as go test runs it.
  (cd internal/intent && "$work/intent.test" -test.list '.*') >"$work/list" || exit 1
  grep -E '^(Test|Example|Fuzz)' "$work/list" | sort >"$work/want"
  n=$(grep -c . "$work/want")
  ((n > 0)) || { echo "test-bops: $intent lists no tests" >&2; exit 1; }
  ((shards > n)) && shards=$n
  start=$SECONDS
  for ((i = 0; i < shards; i++)); do
    # Round-robin, so neighbours that are slow together are spread out.
    names=$(awk -v i="$i" -v s="$shards" 'NR % s == i' "$work/want" | paste -sd'|' -)
    (cd internal/intent && exec "$work/intent.test" -test.v -test.count=1 -test.timeout=40m \
      -test.run "^($names)\$") >"$work/shard.$i" 2>&1 &
    pids+=($!)
  done
fi

if ((${#rest[@]})); then
  go test -count=1 -timeout 40m $verbose "${rest[@]}" || rc=1
fi

if [ -n "$intent" ]; then
  for ((i = 0; i < shards; i++)); do
    wait "${pids[$i]}"
    src=$?
    [ -n "$verbose" ] && grep -E '^--- (PASS|FAIL|SKIP): ' "$work/shard.$i"
    ((src)) || continue
    rc=1
    echo "test-bops: $intent process $((i + 1)) of $shards failed (exit $src):"
    # Each top-level test's block, printed only if it failed or never ended.
    awk '
      function flush() { if (block != "" && (bad || !done)) printf "%s", block; block = ""; bad = done = 0 }
      /^=== RUN +[^\/]+$/ { flush() }
      { block = block $0 "\n" }
      /^--- (PASS|SKIP): / { done = 1 }
      /^ *--- FAIL: |^panic: / { bad = 1 }
      END { flush() }
    ' "$work/shard.$i"
  done
  pids=()
  sed -nE 's/^--- (PASS|FAIL|SKIP): ([^ ]+) \(.*/\2/p' "$work"/shard.* | sort >"$work/got"
  if ! diff "$work/want" "$work/got" >"$work/diff"; then
    rc=1
    echo "test-bops: tests listed (<) and tests that reported a result (>) differ:"
    cat "$work/diff"
  fi
  verdict=ok
  ((rc)) && verdict='done (this run failed)'
  echo "$verdict $intent: $(grep -c . "$work/got") of $n tests reported, $shards processes, $((SECONDS - start))s"
fi
exit "$rc"
