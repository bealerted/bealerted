# shellcheck shell=bash
# Common to the tests of the image and of the packages.
API=http://127.0.0.1:18880
HOOK=18881
WORK=$(mktemp -d)

step() { printf '\n=== %s\n' "$*"; }
fail() {
	printf 'FAIL: %s\n' "$*" >&2
	logs >&2 || true
	exit 1
}
wait_for() { # <description> <command>...
	local what=$1
	shift
	for _ in $(seq 50); do
		if "$@" >/dev/null 2>&1; then
			echo "ok: $what"
			return 0
		fi
		sleep 0.2
	done
	fail "timeout: $what"
}
healthy() { curl -fsS --max-time 5 "$API/-/healthy"; }
# send <name>... sends alerts.
send() {
	local list
	list=$(printf '{"labels":{"alertname":"%s"}},' "$@")
	curl -fsS --max-time 5 -H 'Content-Type: application/json' -d "[${list%,}]" "$API/api/v2/alerts" >/dev/null
}
silence() {
	curl -fsS --max-time 5 -H 'Content-Type: application/json' "$API/api/v2/silences" -d '{
		"matchers": [{"name": "alertname", "value": "Muted", "isRegex": false}],
		"startsAt": "2020-01-01T00:00:00Z", "endsAt": "2100-01-01T00:00:00Z", "createdBy": "test", "comment": "test"}'
	echo
}
silenced() { curl -fsS --max-time 5 "$API/api/v2/silences" | grep -q '"state":"active"'; }
notified() { grep -qx "$1 firing" "$WORK/notified"; }
# notifications <count> checks how many were received.
notifications() {
	local count
	count=$(wc -l <"$WORK/notified")
	[ "$count" = "$1" ] || fail "$count notifications, want $1: $(cat "$WORK/notified")"
	echo "ok: $1 notifications"
}
receiver() { # starts the server that receives the notifications
	python3 "$(dirname "${BASH_SOURCE[0]}")/webhook.py" $HOOK >"$WORK/notified" &
	# shellcheck disable=SC2034 # The scripts stop it.
	RECEIVER=$!
}
routing() { # <name of a second receiver>
	printf 'route: {receiver: test, group_by: [alertname], group_wait: 0s, group_interval: 1s}\nreceivers: [{name: test, webhook_configs: [{url: "http://127.0.0.1:%s"}]}, {name: %s}]\n' "$HOOK" "$1"
}
configuration() { # the same, for the configuration of bealerted
	printf 'web: {listen: "127.0.0.1:18880"%s}\n' "${SOCKET:+, socket: $SOCKET}"
	routing "$1"
}
reloaded() { curl -fsS --max-time 5 "$API/api/v2/receivers" | grep -q "\"$1\""; }
# ba-dashboard
DASHBOARD=http://127.0.0.1:18882
dashboard_configuration() { # <name of the server> <address>
	printf 'servers: [{name: %s, url: "%s"}]\nrefresh_interval: 1s\nweb: {listen: "127.0.0.1:18882"%s}\n' "$1" "$2" "${DASHBOARD_SOCKET:+, socket: $DASHBOARD_SOCKET}"
}
page() { curl -fsS --max-time 5 "$DASHBOARD/api/ba-dashboard/v1/alerts"; }
shows() { grep -qF "$1" <<<"$(page)"; }
# ba-incident
INCIDENT=http://127.0.0.1:18884
incident_configuration() { # <name of the server> <address> <directory of the backups>
	printf 'servers: [{name: %s, url: "%s"}]\nrefresh_interval: 1s\nbackups: {directory: "%s"}\nweb: {listen: "127.0.0.1:18884"%s}\n' "$1" "$2" "$3" "${INCIDENT_SOCKET:+, socket: $INCIDENT_SOCKET}"
}
incident_api() { # <path> [body]
	curl -fsS --max-time 5 ${2:+-H 'Content-Type: application/json' -d "$2"} "$INCIDENT/api/ba-incident/v1/$1"
}
incident_shows() { grep -qF "$2" <<<"$(incident_api "$1")"; }
two_backups() { [ "$(find "$1" -name 'ba-incident-*' | wc -l)" = 2 ]; } # <directory>
# ba-status
STATUS=http://127.0.0.1:18885
status_configuration() { # <name of the server> <address>
	# The password is "secret".
	# shellcheck disable=SC2016 # The hash is not a variable.
	printf 'servers: [{name: %s, url: "%s"}]\nrefresh_interval: 1s\nproducts: [{name: shop, title: Shop, delay: 0s, degraded: [{matchers: [alertname="Muted"]}]}]\naccounts: {users: [{name: alice, password_hash: "%s", role: editor}]}\nweb: {listen: "127.0.0.1:18885"%s}\n' "$1" "$2" '$2a$04$IwwoRcRrdjLo4uzPm5QdUepZ/2lkeugRH2mmcbLCGVLUPWK..gMau' "${STATUS_SOCKET:+, socket: $STATUS_SOCKET}"
}
status_shows() { grep -qF "$1" <<<"$(curl -fsS --max-time 5 "$STATUS/api/ba-status/v1/status")"; }
status_correct() { # <state>
	curl -fsS --max-time 5 -u alice:secret -X PUT -d "{\"state\":\"$1\"}" "$STATUS/api/ba-status/v1/corrections/shop"
}
# ba-inventory
INVENTORY=http://127.0.0.1:18886
inventory_configuration() { # <address of bealerted> <the same one for its version>
	# The receiver answers the latest version.
	printf 'services: [{name: bealerted, title: Here, version: {url: "%s/api/v2/status", json: versionInfo.goVersion}, latest: {url: "http://127.0.0.1:%s/"}}]\nservers: [{name: main, url: "%s"}]\nreport: {schedule: "@yearly", receiver: test}\nrefresh_interval: 1s\nweb: {listen: "127.0.0.1:18886"%s}\n' "$2" "$HOOK" "$1" "${INVENTORY_SOCKET:+, socket: $INVENTORY_SOCKET}"
}
inventory_shows() { grep -qF "$1" <<<"$(curl -fsS --max-time 5 "$INVENTORY/api/ba-inventory/v1/services")"; }
# ba-action
ACTION=http://127.0.0.1:18887
action_configuration() { # <address of bealerted> <actions>
	printf 'servers: [{name: main, url: "%s"}]\nrefresh_interval: 1s\nalerts: {level: none}\nactions:\n%s\n' "$1" "$2"
	printf 'web: {listen: "127.0.0.1:18887"%s}\n' "${ACTION_SOCKET:+, socket: $ACTION_SOCKET}"
}
slow_script() { # It must not be stopped in the middle, nor run twice.
	printf '#!/bin/sh\necho start >>/var/lib/ba-action/slow\nsleep 5\necho end >>/var/lib/ba-action/slow\n'
}
action() { # <name> <title> <command>
	printf '  - {name: %s, title: %s, when: [{matchers: [alertname=Muted], muted: true}], command: [%s]}\n' "$1" "$2" "$3"
}
action_shows() { grep -qF "$1" <<<"$(curl -fsS --max-time 5 "$ACTION/api/ba-action/v1/actions")"; }
action_result() { # <name> <result of its last run>
	[ "$(curl -fsS --max-time 5 "$ACTION/api/ba-action/v1/actions" | jq -r --arg name "$1" '.actions[] | select(.name == $name) | .history[0].result')" = "$2" ]
}
# ba-display
DISPLAY_URL=http://127.0.0.1:18883
display_configuration() { # <name of the server> <address>
	printf 'servers: [{name: %s, url: "%s"}]\nrefresh_interval: 1s\nscreens: [{name: main}]\nimages: [{name: all, label: state}]\nweb: {listen: "127.0.0.1:18883"%s}\n' "$1" "$2" "${DISPLAY_SOCKET:+, socket: $DISPLAY_SOCKET}"
}
screen() { curl -fsS --max-time 5 "$DISPLAY_URL/api/ba-display/v1/screens/main"; }
screen_shows() { grep -qF "$1" <<<"$(screen)"; }
image_shows() { grep -qF "<title>$1</title>" <<<"$(curl -fsS --max-time 5 "$DISPLAY_URL/ba-display/images/all.svg")"; }
