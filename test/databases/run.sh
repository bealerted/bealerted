#!/usr/bin/env bash
# Runs the tests of ba-incident on real servers, at the same time, in containers that it removes.
# It needs Docker and Go.
#
#   test/databases/run.sh [image]...
set -euo pipefail

[ $# -gt 0 ] || set -- mysql:5.7 mysql:8.4 mariadb:11.8 postgres:18
cd "$(dirname "$0")/.."
WORK=$(mktemp -d)
declare -a containers=() jobs=()
trap 'docker rm -fv "${containers[@]}" >/dev/null 2>&1 || true; rm -rf "$WORK"' EXIT

go test -race -c -o "$WORK/tests" .

check() { # <image> <container>
	local name=MYSQL port=3306 ready="\$(command -v mariadb || command -v mysql) -h127.0.0.1 -ubealerted -pbealerted -e 'SELECT 1' bealerted" address
	case $1 in postgres*) name=POSTGRESQL port=5432 ready="pg_isready -h 127.0.0.1 -U bealerted" ;; esac
	# They start a first time without their network, to create the user.
	for _ in $(seq 120); do
		docker exec "$2" sh -c "$ready" >/dev/null 2>&1 && break
		sleep 1
	done
	address=$(docker port "$2" "$port/tcp" | head -n 1)
	env "BEALERTED_TEST_${name}_ADDRESS=$address" "$WORK/tests" -test.v -test.count=1 -test.run IntegrationIncident
}

for image in "$@"; do
	case $image in
	postgres*) options=(-e POSTGRES_DB=bealerted -e POSTGRES_USER=bealerted -e POSTGRES_PASSWORD=bealerted -p 127.0.0.1::5432) ;;
	*) options=(-e MYSQL_DATABASE=bealerted -e MYSQL_USER=bealerted -e MYSQL_PASSWORD=bealerted -e MYSQL_ROOT_PASSWORD=bealerted -p 127.0.0.1::3306) ;;
	esac
	container=$(docker run -d "${options[@]}" "$image")
	containers+=("$container")
	check "$image" "$container" >"$WORK/$container.log" 2>&1 &
	jobs+=($!)
done

failed=0
for n in "${!jobs[@]}"; do
	log=$WORK/${containers[$n]}.log
	image=${*:n+1:1}
	# Without its address, a test is skipped: this is a failure here.
	if wait "${jobs[$n]}" && grep -q '^    --- PASS: TestIntegrationIncident/' "$log"; then
		echo "ok   $image"
	else
		failed=1
		echo "FAIL $image"
		cat "$log"
	fi
done
exit "$failed"
