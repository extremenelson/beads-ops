#!/bin/sh
# The bindings are generated: bindings/claude-code, bindings/codex,
# bindings/clojure and bindings/mcp, and this repo's own installed skills
# (.claude/skills/bops and .agents/skills/bops), must match `bops gen cc`,
# `bops gen codex`, `bops gen clj` and `bops gen mcp` byte for byte.
# Fix, from bops/:
#   go run ./cmd/bops gen cc --out ../bindings/claude-code &&
#   go run ./cmd/bops gen codex --out ../bindings/codex &&
#   go run ./cmd/bops gen clj --out ../bindings/clojure &&
#   go run ./cmd/bops gen mcp --out ../bindings/mcp &&
#   cp ../bindings/claude-code/skills/bops/SKILL.md ../.claude/skills/bops/SKILL.md &&
#   cp ../bindings/codex/skills/bops/SKILL.md ../.agents/skills/bops/SKILL.md
# A binding directory, and an installed skill directory, may hold no file or
# symlink the generator does not write, besides an untracked Finder
# .DS_Store and, in a binding directory only, the hand-written files in
# handwritten() below: `bops gen --out` never deletes, so a file whose surface
# is gone (guard-hooks.json, written only while a command lists
# hook:PreToolUse) would otherwise stay checked in. Delete it. Nor may the
# directory, or any directory above it, be a symlink.
set -euf
# find's output is split on newlines only, unglobbed (set -f), so a name with
# a space or a glob character is read whole.
IFS='
'
root=$(cd "$(dirname "$0")/.." && pwd)
d=$(mktemp -d)
trap 'rm -rf "$d"' EXIT
rc=0
handwritten() { # target, ./path in its binding dir
	case "$1:$2" in
	*:./README.md | cc:./CLAUDE.md.snippet | cc:./settings.json | clj:./bops_test.clj) return 0 ;;
	esac
	return 1
}
stale() { # target, generated dir, checked-in dir (from $root), allow hand-written (y or n)
	hint=
	if [ "$4" = y ]; then hint=', or list it in handwritten()'; fi
	# The listing below runs inside the directory, so it never sees a symlink
	# at the directory itself or at one above it. Check each in turn.
	p=
	rest=$3
	while [ -n "$rest" ]; do
		case $rest in
		*/*) p=$p${rest%%/*} rest=${rest#*/} ;;
		*) p=$p$rest rest= ;;
		esac
		if [ -L "$root/$p" ]; then
			echo "check-bindings: $p: a symlink, which the generator never writes (make it a directory)" >&2
			rc=1
		fi
		p=$p/
	done
	# A find that cannot list the directory fails the check, not skips it.
	if ! (cd "$root/$3" && find . ! -type d ! '(' -type f -name .DS_Store ')') >"$d/list" ||
		! (cd "$root/$3" && find . -name "*$IFS*") >"$d/nl"; then
		echo "check-bindings: $3: cannot list it" >&2
		rc=1
	# A newline would split a name into words that may each pass.
	elif [ -s "$d/nl" ]; then
		echo "check-bindings: $3: holds a name with a newline, which the generator never writes (rename or delete it)" >&2
		rc=1
	fi
	# A .DS_Store is skipped above only because Finder writes one at will. A
	# tracked one is checked in like any other file, and a stale directory
	# that holds only one is otherwise invisible. Only a tree with no .git (a
	# test's copy) skips this; in a checkout, a git that fails fails the check.
	# GIT_LITERAL_PATHSPECS=1 from the caller would read the glob literally,
	# matching nothing.
	if [ -e "$root/.git" ]; then
		if ! (cd "$root" && GIT_LITERAL_PATHSPECS=0 git -c core.quotePath=false ls-files -- ":(glob)$3/**/.DS_Store") >"$d/ds"; then
			echo "check-bindings: $3: cannot list its tracked files" >&2
			rc=1
		fi
		while IFS= read -r f; do
			echo "check-bindings: $f: a tracked .DS_Store (git rm --cached it)" >&2
			rc=1
		done <"$d/ds"
	fi
	sort -o "$d/list" "$d/list"
	while IFS= read -r f; do
		# The generator writes no symlinks; one at a generated name would hide
		# what its target holds from both checks.
		if [ -L "$root/$3/$f" ]; then
			echo "check-bindings: $3/${f#./}: a symlink, which the generator never writes (delete it)" >&2
			rc=1
			continue
		fi
		[ -e "$2/$f" ] && continue
		[ "$4" = y ] && handwritten "$1" "$f" && continue
		echo "check-bindings: $3/${f#./}: not written by bops gen $1 (stale: delete it$hint)" >&2
		rc=1
	done <"$d/list"
}
check() { # target, binding dir, installed skill dir (none for clj and mcp)
	(cd "$root/bops" && go run ./cmd/bops gen "$1" --out "$d/$1" >/dev/null)
	# Written to a file, as in stale(), so a find that fails fails the check.
	if ! (cd "$d/$1" && find . -type f) >"$d/gen"; then
		echo "check-bindings: bops gen $1: cannot list its output" >&2
		rc=1
	fi
	sort -o "$d/gen" "$d/gen"
	while IFS= read -r f; do
		diff -u "$d/$1/$f" "$root/$2/$f" || rc=1
	done <"$d/gen"
	stale "$1" "$d/$1" "$2" y
	if [ -n "${3:-}" ]; then
		diff -u "$d/$1/skills/bops/SKILL.md" "$root/$3/SKILL.md" || rc=1
		stale "$1" "$d/$1/skills/bops" "$3" n
	fi
}
check cc bindings/claude-code .claude/skills/bops
check codex bindings/codex .agents/skills/bops
check clj bindings/clojure
check mcp bindings/mcp
exit $rc
