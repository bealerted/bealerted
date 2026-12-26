#!/bin/sh
# Prints the pattern of a part of the tests, for "go test -run": "make test SHARD=2/4" runs the
# second quarter. Each test is in one part.
#
#   test/shard.sh <part>/<parts>
set -eu

part=${1%/*} parts=${1#*/}
[ "$part" -ge 1 ] && [ "$part" -le "$parts" ] || { echo "invalid part: $1" >&2; exit 2; }
grep -hoE '^func (Test|Example|Fuzz)[A-Za-z0-9_]*' "$(dirname "$0")"/*_test.go | sed 's/^func //' | LC_ALL=C sort |
	awk -v part="$part" -v parts="$parts" 'NR % parts == part % parts { printf "%s%s", found++ ? "|" : "^(", $0 } END { print ")$" }'
