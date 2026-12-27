#!/usr/bin/env bash
# Checks that the RPM packages install on Fedora, in a container. It needs Docker.
#
#   test/rpm/run.sh <directory of the packages>
set -euo pipefail

DIST=$(realpath "${1:?usage: run.sh <directory>}")
docker run --rm -v "$DIST:/dist:ro" fedora:43 sh -euc '
	dnf install -y /dist/*."$(uname -m)".rpm
	if [ "$(stat -c "%a %u:%g" /etc/default/bealerted)" != "640 0:0" ]; then
		echo "wrong permissions or owner of /etc/default/bealerted" >&2
		exit 1
	fi
	for program in bealerted ba-tool ba-dashboard ba-display ba-incident ba-status ba-inventory ba-action; do
		"$program" version
		[ "$program" = ba-tool ] || id "$program"
	done'
