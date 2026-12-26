#!/usr/bin/env bash
# Checks the images the way the documentation runs them: without privileges, on a read-only
# system. It needs Docker, curl and python3.
#
#   test/docker/run.sh <image of bealerted> <image of ba-dashboard> <image of ba-display> \
#       <image of ba-incident> <image of ba-status> <image of ba-inventory> <image of ba-action>
set -euo pipefail

IMAGE=${1:?usage: run.sh <bealerted> <ba-dashboard> <ba-display> <ba-incident> <ba-status> <ba-inventory> <ba-action>}
DASHBOARD_IMAGE=${2:?usage: run.sh <bealerted> <ba-dashboard> <ba-display> <ba-incident> <ba-status> <ba-inventory> <ba-action>}
DISPLAY_IMAGE=${3:?usage: run.sh <bealerted> <ba-dashboard> <ba-display> <ba-incident> <ba-status> <ba-inventory> <ba-action>}
INCIDENT_IMAGE=${4:?usage: run.sh <bealerted> <ba-dashboard> <ba-display> <ba-incident> <ba-status> <ba-inventory> <ba-action>}
STATUS_IMAGE=${5:?usage: run.sh <bealerted> <ba-dashboard> <ba-display> <ba-incident> <ba-status> <ba-inventory> <ba-action>}
INVENTORY_IMAGE=${6:?usage: run.sh <bealerted> <ba-dashboard> <ba-display> <ba-incident> <ba-status> <ba-inventory> <ba-action>}
ACTION_IMAGE=${7:?usage: run.sh <bealerted> <ba-dashboard> <ba-display> <ba-incident> <ba-status> <ba-inventory> <ba-action>}
NAME=bealerted-image-test
DASHBOARD_NAME=ba-dashboard-image-test
DISPLAY_NAME=ba-display-image-test
INCIDENT_NAME=ba-incident-image-test
STATUS_NAME=ba-status-image-test
INVENTORY_NAME=ba-inventory-image-test
ACTION_NAME=ba-action-image-test
# shellcheck source=test/lib.sh
. "$(dirname "$0")/../lib.sh"
logs() { docker logs "$NAME"; docker logs "$DASHBOARD_NAME"; docker logs "$DISPLAY_NAME"; docker logs "$INCIDENT_NAME"; docker logs "$STATUS_NAME"; docker logs "$INVENTORY_NAME"; docker logs "$ACTION_NAME"; }
trap 'docker rm -f "$NAME" "$DASHBOARD_NAME" "$DISPLAY_NAME" "$INCIDENT_NAME" "$STATUS_NAME" "$INVENTORY_NAME" "$ACTION_NAME" >/dev/null 2>&1 || true; docker volume rm "$NAME" "$DASHBOARD_NAME" "$INCIDENT_NAME" "$STATUS_NAME" "$ACTION_NAME" >/dev/null 2>&1 || true; docker rmi "$ACTION_NAME" >/dev/null 2>&1 || true; kill "${RECEIVER:-}" 2>/dev/null || true; rm -rf "$WORK"' EXIT

step "Image"
version=$(docker run --rm "$IMAGE" --version)
[ "$version" = "bealerted $(docker image inspect --format '{{index .Config.Labels "org.opencontainers.image.version"}}' "$IMAGE")" ] || fail "the version is $version"
[ "$(docker run --rm --entrypoint ba-tool "$IMAGE" --version)" = "ba-tool ${version#* }" ] || fail "ba-tool has another version"
user=$(docker image inspect --format '{{.Config.User}}' "$IMAGE")
[ "$user" = 65532:65532 ] || fail "the user is $user"
for name in "$DASHBOARD_IMAGE" "$DISPLAY_IMAGE" "$INCIDENT_IMAGE" "$STATUS_IMAGE" "$INVENTORY_IMAGE" "$ACTION_IMAGE"; do
	title=$(docker image inspect --format '{{index .Config.Labels "org.opencontainers.image.title"}}' "$name")
	[ "$(docker run --rm "$name" --version)" = "$title ${version#* }" ] || fail "$name has another version"
	[ "$(docker image inspect --format '{{index .Config.Labels "org.opencontainers.image.version"}} {{.Config.User}}' "$name")" = "${version#* } 65532:65532" ] || fail "wrong version or user of $name"
done

step "Start"
mkdir "$WORK/config"
chmod 0755 "$WORK" "$WORK/config"
configuration before >"$WORK/config/bealerted.yml"
chmod 0644 "$WORK/config/bealerted.yml"
docker run --rm -v "$WORK/config:/etc/bealerted:ro" --entrypoint ba-tool "$IMAGE" check --config /etc/bealerted/bealerted.yml
receiver
docker run -d --name "$NAME" --network host --read-only --cap-drop ALL --security-opt no-new-privileges \
	-v "$WORK/config:/etc/bealerted:ro" -v "$NAME:/var/lib/bealerted" \
	"$IMAGE" run --config /etc/bealerted/bealerted.yml >/dev/null
wait_for "healthy" healthy
silence
send A Muted
wait_for "notification" notified A

step "Restart"
docker restart -t 60 "$NAME" >/dev/null
wait_for "healthy" healthy
wait_for "the silence remains" silenced
sleep 2
notifications 1

step "Reload"
configuration after >"$WORK/config/new"
chmod 0644 "$WORK/config/new"
mv "$WORK/config/new" "$WORK/config/bealerted.yml"
docker kill -s HUP "$NAME" >/dev/null
wait_for "new configuration" reloaded after

step "ba-dashboard"
mkdir "$WORK/dashboard"
chmod 0755 "$WORK/dashboard"
dashboard_configuration here "http://127.0.0.1:18880" >"$WORK/dashboard/ba-dashboard.yml"
chmod 0644 "$WORK/dashboard/ba-dashboard.yml"
docker run -d --name "$DASHBOARD_NAME" --network host --read-only --cap-drop ALL --security-opt no-new-privileges \
	-v "$WORK/dashboard:/etc/ba-dashboard:ro" -v "$DASHBOARD_NAME:/var/lib/ba-dashboard" "$DASHBOARD_IMAGE" >/dev/null
wait_for "the alert is on the page" shows '"alertname":"Muted"'
dashboard_configuration renamed "http://127.0.0.1:18880" >"$WORK/dashboard/new"
chmod 0644 "$WORK/dashboard/new"
mv "$WORK/dashboard/new" "$WORK/dashboard/ba-dashboard.yml"
docker kill -s HUP "$DASHBOARD_NAME" >/dev/null
wait_for "new configuration of ba-dashboard" shows '"renamed"'
if docker logs "$DASHBOARD_NAME" 2>&1 | grep "in memory only"; then fail "ba-dashboard cannot write its audit log"; fi

step "ba-display"
mkdir "$WORK/display"
chmod 0755 "$WORK/display"
display_configuration here "http://127.0.0.1:18880" >"$WORK/display/ba-display.yml"
chmod 0644 "$WORK/display/ba-display.yml"
docker run -d --name "$DISPLAY_NAME" --network host --read-only --cap-drop ALL --security-opt no-new-privileges \
	-v "$WORK/display:/etc/ba-display:ro" "$DISPLAY_IMAGE" >/dev/null
wait_for "the muted alert is counted" screen_shows '"muted":1'
image_shows "state: 1 alert" || fail "wrong image" # The other one is not muted.
display_configuration renamed "http://127.0.0.1:18880" >"$WORK/display/new"
chmod 0644 "$WORK/display/new"
mv "$WORK/display/new" "$WORK/display/ba-display.yml"
docker kill -s HUP "$DISPLAY_NAME" >/dev/null
wait_for "new configuration of ba-display" screen_shows '"renamed"'

step "ba-incident"
mkdir "$WORK/incident" "$WORK/backups"
chmod 0755 "$WORK/incident"
chmod 0777 "$WORK/backups" # The user of the image is not the one of this script.
incident_configuration here "http://127.0.0.1:18880" /var/backups/ba-incident >"$WORK/incident/ba-incident.yml"
chmod 0644 "$WORK/incident/ba-incident.yml"
incident_options=(--network host --read-only --cap-drop ALL --security-opt no-new-privileges
	-v "$WORK/incident:/etc/ba-incident:ro" -v "$INCIDENT_NAME:/var/lib/ba-incident" -v "$WORK/backups:/var/backups/ba-incident")
docker run -d --name "$INCIDENT_NAME" "${incident_options[@]}" "$INCIDENT_IMAGE" >/dev/null
wait_for "ba-incident has the alert" incident_shows alerts '"alertname":"Muted"'
incident_api incidents '{"title":"First","author":"test"}' >/dev/null
sleep 1 # Another name for the second backup.
incident_api backups '{"author":"test"}' >/dev/null
wait_for "two backups" two_backups "$WORK/backups"
incident_configuration renamed "http://127.0.0.1:18880" /var/backups/ba-incident >"$WORK/incident/new"
chmod 0644 "$WORK/incident/new"
mv "$WORK/incident/new" "$WORK/incident/ba-incident.yml"
docker kill -s HUP "$INCIDENT_NAME" >/dev/null
wait_for "new configuration of ba-incident" incident_shows alerts '"renamed"'
docker restart -t 60 "$INCIDENT_NAME" >/dev/null
wait_for "ba-incident keeps its incidents" incident_shows incidents '"title":"First"'

step "Restore a backup of ba-incident, as in the documentation"
docker stop -t 60 "$INCIDENT_NAME" >/dev/null
echo 'database: {path: /var/lib/ba-incident/restored.db}' >>"$WORK/incident/ba-incident.yml"
backup=$(docker run --rm "${incident_options[@]}" "$INCIDENT_IMAGE" backups --config /etc/ba-incident/ba-incident.yml | awk 'NR == 1 { print $2 }')
docker run --rm "${incident_options[@]}" "$INCIDENT_IMAGE" restore --config /etc/ba-incident/ba-incident.yml "$backup"
docker start "$INCIDENT_NAME" >/dev/null
wait_for "the incident is back" incident_shows incidents '"title":"First"'

step "ba-status"
mkdir "$WORK/status"
chmod 0755 "$WORK/status"
status_configuration here "http://127.0.0.1:18880" >"$WORK/status/ba-status.yml"
chmod 0644 "$WORK/status/ba-status.yml"
docker run -d --name "$STATUS_NAME" --network host --read-only --cap-drop ALL --security-opt no-new-privileges \
	-v "$WORK/status:/etc/ba-status:ro" -v "$STATUS_NAME:/var/lib/ba-status" "$STATUS_IMAGE" >/dev/null
wait_for "the product is degraded" status_shows '"state":"degraded"'
status_correct unavailable
sed 's/title: Shop/title: Renamed/' "$WORK/status/ba-status.yml" >"$WORK/status/new"
chmod 0644 "$WORK/status/new"
mv "$WORK/status/new" "$WORK/status/ba-status.yml"
docker kill -s HUP "$STATUS_NAME" >/dev/null
wait_for "new configuration of ba-status" status_shows '"title":"Renamed"'
docker restart -t 60 "$STATUS_NAME" >/dev/null
wait_for "ba-status keeps its corrections" status_shows '"state":"unavailable"'

step "ba-inventory"
mkdir "$WORK/inventory"
chmod 0755 "$WORK/inventory"
inventory_configuration "$API" "$API" >"$WORK/inventory/ba-inventory.yml"
chmod 0644 "$WORK/inventory/ba-inventory.yml"
docker run -d --name "$INVENTORY_NAME" --network host --read-only --cap-drop ALL --security-opt no-new-privileges \
	-v "$WORK/inventory:/etc/ba-inventory:ro" "$INVENTORY_IMAGE" >/dev/null
wait_for "the update is on the page" inventory_shows '"size":"major"'
wait_for "the alert of the update" notified ServiceUpdateAvailable
sed 's/title: Here/title: Renamed/' "$WORK/inventory/ba-inventory.yml" >"$WORK/inventory/new"
chmod 0644 "$WORK/inventory/new"
mv "$WORK/inventory/new" "$WORK/inventory/ba-inventory.yml"
docker kill -s HUP "$INVENTORY_NAME" >/dev/null
wait_for "new configuration of ba-inventory" inventory_shows '"title":"Renamed"'

step "ba-action"
mkdir "$WORK/action" "$WORK/own"
chmod 0755 "$WORK/action"
hook=$(printf '  - {name: hook, title: Hook, when: [{matchers: [alertname=Muted], muted: true}], request: {url: "http://127.0.0.1:%s/", body: %s}}' "$HOOK" "'{\"alerts\": [{\"labels\": {\"alertname\": \"FromAction\"}, \"status\": \"firing\"}]}'")
action_configuration "$API" "$hook" >"$WORK/action/ba-action.yml"
chmod 0644 "$WORK/action/ba-action.yml"
action_options=(-d --name "$ACTION_NAME" --init --network host --read-only --cap-drop ALL --security-opt no-new-privileges
	-v "$WORK/action:/etc/ba-action:ro" -v "$ACTION_NAME:/var/lib/ba-action")
docker run "${action_options[@]}" "$ACTION_IMAGE" >/dev/null
wait_for "the request is sent" notified FromAction
wait_for "its result is on the page" action_result hook success
docker rm -f "$ACTION_NAME" >/dev/null
# With a command, in an image that is built as in the documentation.
awk '/^```dockerfile$/ { inside = 1; next } /^```$/ { inside = 0 } inside' "$(dirname "$0")/../../README.md" |
	sed "s|ghcr.io/bealerted/ba-action:latest|$ACTION_IMAGE|" >"$WORK/own/Dockerfile"
grep -q "from=$ACTION_IMAGE" "$WORK/own/Dockerfile" || fail "the Dockerfile is not in the README"
slow_script >"$WORK/own/restart-worker"
docker buildx build --builder default -q -t "$ACTION_NAME" "$WORK/own" >/dev/null # This builder knows the image to test.
action_configuration "$API" "$hook"$'\n'"$(action slow Here /usr/local/bin/restart-worker)" >"$WORK/action/ba-action.yml"
docker run "${action_options[@]}" "$ACTION_NAME" >/dev/null
wait_for "the slow command runs" docker exec "$ACTION_NAME" test -s /var/lib/ba-action/slow
docker stop -t 60 "$ACTION_NAME" >/dev/null # It waits for the command.
docker start "$ACTION_NAME" >/dev/null
wait_for "the runs are kept" action_result slow success
sed 's/title: Here/title: Renamed/' "$WORK/action/ba-action.yml" >"$WORK/action/new"
chmod 0644 "$WORK/action/new"
mv "$WORK/action/new" "$WORK/action/ba-action.yml"
docker kill -s HUP "$ACTION_NAME" >/dev/null
wait_for "new configuration of ba-action" action_shows '"title":"Renamed"'
[ "$(docker exec "$ACTION_NAME" cat /var/lib/ba-action/slow | tr '\n' ' ')" = "start end " ] || fail "the command was stopped in the middle, or ran again"

step "Stop"
for name in "$ACTION_NAME" "$INVENTORY_NAME" "$STATUS_NAME" "$INCIDENT_NAME" "$DISPLAY_NAME" "$DASHBOARD_NAME" "$NAME"; do
	docker stop -t 60 "$name" >/dev/null
	code=$(docker inspect --format '{{.State.ExitCode}}' "$name")
	[ "$code" = 0 ] || fail "exit code $code of $name"
done
echo "ok: the images work"
