#!/bin/sh
# Assemble the changelog fragments into CHANGELOG.md (bops-8b9p).
#
#   scripts/changelog-assemble.sh [root]
#
# A change adds changelog.d/<bead-id>.md holding its entry exactly as it should
# read in CHANGELOG.md (a '- Fix: ...' bullet), and edits nothing else, so two
# open pull requests never conflict on CHANGELOG.md. This script runs at
# release time, before CONTRIBUTING.md's rename of '## Unreleased': it appends
# every fragment, sorted by file name, after the entries already in the
# '## Unreleased' section, then deletes the fragments.
#
# Idempotent: with no fragment (or no changelog.d/) it changes nothing. It
# refuses, changing nothing, when CHANGELOG.md has no '## Unreleased' section.
# changelog.d/README.md is not a fragment, and an empty file is skipped and kept
# with a warning. Refused, changing nothing: a name that is not <bead-id>.md or
# <bead-id>-<suffix>.md (a second entry from one bead), a fragment with CRLF line
# endings, a fragment with a line starting '#' (a heading would split the
# section), and a CHANGELOG.md with two '## Unreleased' sections.
# [root] defaults to the repo root.
set -eu
LC_ALL=C
export LC_ALL

root=${1:-$(cd "$(dirname "$0")/.." && pwd)}
cl=$root/CHANGELOG.md
dir=$root/changelog.d

[ -d "$dir" ] || exit 0
set --
for f in "$dir"/*.md; do
  [ -f "$f" ] || continue
  [ "${f##*/}" = README.md ] && continue
  # <bead-id>.md, or <bead-id>-<suffix>.md for a second entry from one bead.
  if ! printf '%s\n' "${f##*/}" | grep -Eq '^[a-z][a-z0-9]*-[a-z0-9]+(\.[a-z0-9]+)*(-[a-z0-9]+)*\.md$'; then
    echo "changelog-assemble: $f is not named <bead-id>.md or <bead-id>-<suffix>.md; nothing changed" >&2
    exit 1
  fi
  if grep -q "$(printf '\r')" "$f"; then
    echo "changelog-assemble: $f has CRLF line endings; use LF; nothing changed" >&2
    exit 1
  fi
  if ! grep -q '[^[:space:]]' "$f"; then
    echo "changelog-assemble: $f is empty; skipped and kept" >&2
    continue
  fi
  # A heading line would split the Unreleased section and cut the release notes.
  if grep -q '^#' "$f"; then
    echo "changelog-assemble: $f has a line starting with '#'; nothing changed" >&2
    exit 1
  fi
  set -- "$@" "$f"
done
[ $# -gt 0 ] || exit 0

if [ ! -f "$cl" ] || ! grep -Eq '^## Unreleased( |$)' "$cl"; then
  echo "changelog-assemble: $cl has no '## Unreleased' section; fragments kept" >&2
  exit 1
fi
if [ "$(grep -Ec '^## Unreleased( |$)' "$cl")" -gt 1 ]; then
  echo "changelog-assemble: $cl has more than one '## Unreleased' section; fragments kept" >&2
  exit 1
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# The fragments in the order the glob gave (sorted), each without leading or
# trailing blank lines and ending in a newline.
awk '
FNR == 1 { pend = 0; started = 0 }
/^[ \t\r]*$/ { if (started) pend++; next }
{ for (; pend > 0; pend--) print ""; started = 1; print }
' "$@" >"$work/frag"

# Put them after the last entry of the first '## Unreleased' section, one blank
# line from it and one from the next heading.
awk -v frag="$work/frag" '
function emit(   l) {
  print ""
  while ((getline l < frag) > 0) print l
  close(frag)
  done = 1
}
insec && /^## / { emit(); print ""; print; insec = 0; next }
insec && /^[ \t\r]*$/ { pend++; next }
insec { for (; pend > 0; pend--) print ""; print; next }
{ print }
!done && /^## Unreleased([ ]|$)/ { insec = 1; pend = 0 }
END { if (insec && !done) emit() }
' "$cl" >"$work/new"

# Replace the file in one rename, so a failed write leaves CHANGELOG.md whole.
cp "$work/new" "$cl.assemble.$$"
mv "$cl.assemble.$$" "$cl"
rm -f -- "$@"
