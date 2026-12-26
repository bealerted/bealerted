#!/bin/sh
# Prints the notes of a version, from CHANGELOG.md. It fails if there are none.
#
#   packaging/notes.sh <version>
set -eu

version=${1:?usage: notes.sh <version>}
notes=$(awk -v version="$version" '/^## /{found = $2 == version; next} found' "$(dirname "$0")/../CHANGELOG.md")
[ -n "$notes" ] || { echo "CHANGELOG.md has no notes for $version" >&2; exit 1; }
printf '%s\n' "$notes" | sed '/./,$!d'
