#!/usr/bin/env bash
# Used by go test -exec, in "make test". Separate processes isolate tests that reload
# programs with SIGHUP, change the working directory or set environment variables.
set -euo pipefail

# Leave other packages and their test arguments alone.
if [[ $PWD != "$(dirname "$0")" ]]; then
    exec "$@"
fi

# The tests are already chosen.
for argument in "$@"; do
    case $argument in -test.run=* | -test.list=* | -test.bench=*) exec "$@" ;; esac
done

# Go has already built the race-enabled binary. Split only top-level names,
# including examples and the seed corpus of fuzz tests. Subtests stay together.
names=$("$1" -test.list '^(Test|Example|Fuzz)')
groups=("" "" "" "")
i=0
while IFS= read -r name; do
    # Fall back to the full suite if the list contains unexpected output.
    if [[ ! $name =~ ^(Test|Example|Fuzz)[[:alnum:]_]*$ ]]; then
        exec "$@"
    fi
    groups[i]+="${groups[i]:+|}$name"
    i=$(( (i + 1) % ${#groups[@]} ))
done <<< "$names"

pids=()
for group in "${groups[@]}"; do
    if [[ -n $group ]]; then
        "$@" -test.run "^($group)$" &
        pids+=("$!")
    fi
done

# Wait for every group and propagate failures even if the last group passes.
status=0
for pid in "${pids[@]}"; do
    wait "$pid" || status=1
done
exit "$status"
