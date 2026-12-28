#!/usr/bin/env bash
# Checks the Debian packages under a real systemd. It installs the packages and removes them:
# run it as root on a machine that can be thrown away, such as a runner of the CI.
#
#   sudo test/systemd/run.sh <package of bealerted> <package of ba-utils>
set -euo pipefail

PACKAGE=$(realpath "${1:?usage: run.sh <bealerted> <ba-utils>}")
UTILS=$(realpath "${2:?usage: run.sh <bealerted> <ba-utils>}")
# shellcheck source=test/lib.sh
. "$(dirname "$0")/../lib.sh"
logs() { journalctl -u bealerted -u ba-dashboard -u ba-display -u ba-incident -u ba-status -u ba-inventory -u ba-action --no-pager -n 100; }
trap 'kill "${RECEIVER:-}" 2>/dev/null || true; rm -rf "$WORK"' EXIT
if [ -e /usr/bin/bealerted ] || [ -e /etc/bealerted ] || [ -e /etc/ba-dashboard ] || [ -e /etc/ba-display ] || [ -e /etc/ba-incident ] || [ -e /etc/ba-status ] || [ -e /etc/ba-inventory ] || [ -e /etc/ba-action ]; then
	echo "bealerted is already installed: use a machine that can be thrown away" >&2
	exit 1
fi

# Check the running service, including the settings inherited from systemd.
check_process() {
	local service=$1 pid=$2
	[ "$(ps -o user= -p "$pid")" = "$service" ] || fail "$service runs as the wrong user"
	grep -q '^CapEff:	0000000000000000$' "/proc/$pid/status" || fail "$service has capabilities"
	grep -q '^NoNewPrivs:	1$' "/proc/$pid/status" || fail "$service lacks NoNewPrivileges"
	grep -q '^Umask:	0077$' "/proc/$pid/status" || fail "$service has the wrong umask"
}

# systemd reads this file as root. It can contain private settings.
check_defaults() {
	[ "$(stat -c '%a %u:%g' /etc/default/bealerted)" = "640 0:0" ] || fail "wrong permissions or owner of /etc/default/bealerted"
}

step "Install"
apt-get install -y "$UTILS"
[ ! -e /usr/bin/bealerted ] || fail "ba-utils needs bealerted"
for service in ba-dashboard ba-display ba-incident ba-status ba-inventory ba-action; do
	id "$service"
	if systemctl is-active --quiet "$service"; then fail "$service starts without a configuration"; fi
done
apt-get install -y "$PACKAGE"
id bealerted
check_defaults
if systemctl is-active --quiet bealerted; then fail "it starts without a configuration"; fi

step "Start"
SOCKET=/run/bealerted/bealerted.sock
configuration before >"$WORK/bealerted.yml"
install -m 0640 -g bealerted "$WORK/bealerted.yml" /etc/bealerted/bealerted.yml
ba-tool check --config /etc/bealerted/bealerted.yml
for file in bash-completion/completions/ba-tool zsh/vendor-completions/_ba-tool fish/vendor_completions.d/ba-tool.fish; do
	[ "$(stat -c '%a %U' "/usr/share/$file")" = "644 root" ] || fail "no completion in /usr/share/$file"
done
echo '# Changed' >>/etc/default/bealerted
receiver
systemctl enable --now bealerted
wait_for "healthy" healthy
silence
send A Muted
wait_for "notification" notified A
pid=$(systemctl show -p MainPID --value bealerted)
check_process bealerted "$pid"
curl -fsS --unix-socket "$SOCKET" http://localhost/-/healthy
[ "$(stat -c '%a %U:%G' "$SOCKET")" = "660 bealerted:bealerted" ] || fail "wrong permissions of the socket"
systemd-analyze security bealerted --no-pager | tail -1

step "Reload"
configuration after >"$WORK/bealerted.yml"
install -m 0640 -g bealerted "$WORK/bealerted.yml" /etc/bealerted/bealerted.yml
systemctl reload bealerted
wait_for "new configuration" reloaded after
[ "$(systemctl show -p MainPID --value bealerted)" = "$pid" ] || fail "it restarted"

step "ba-dashboard"
DASHBOARD_SOCKET=/run/ba-dashboard/ba-dashboard.sock
dashboard_configuration here "unix://$SOCKET" >"$WORK/ba-dashboard.yml"
install -m 0640 -g ba-dashboard "$WORK/ba-dashboard.yml" /etc/ba-dashboard/ba-dashboard.yml
usermod -aG bealerted ba-dashboard # For the socket of bealerted.
systemctl enable --now ba-dashboard
wait_for "the alert is on the page" shows '"alertname":"Muted"'
dashboard=$(systemctl show -p MainPID --value ba-dashboard)
check_process ba-dashboard "$dashboard"
curl -fsS --unix-socket "$DASHBOARD_SOCKET" http://localhost/-/healthy
systemd-analyze security ba-dashboard --no-pager | tail -1
sed -i 's/name: here/name: renamed/' /etc/ba-dashboard/ba-dashboard.yml
systemctl reload ba-dashboard
wait_for "new configuration of ba-dashboard" shows '"renamed"'
[ "$(systemctl show -p MainPID --value ba-dashboard)" = "$dashboard" ] || fail "ba-dashboard restarted"
if journalctl -u ba-dashboard --no-pager | grep "in memory only"; then fail "ba-dashboard cannot write its audit log"; fi
[ "$(stat -c '%a %U:%G' /var/lib/ba-dashboard)" = "700 ba-dashboard:ba-dashboard" ] || fail "wrong permissions of the storage of ba-dashboard"

step "ba-display"
DISPLAY_SOCKET=/run/ba-display/ba-display.sock
display_configuration here "unix://$SOCKET" >"$WORK/ba-display.yml"
install -m 0640 -g ba-display "$WORK/ba-display.yml" /etc/ba-display/ba-display.yml
usermod -aG bealerted ba-display # For the socket of bealerted.
systemctl enable --now ba-display
wait_for "the muted alert is counted" screen_shows '"muted":1'
image_shows "state: 1 alert" || fail "wrong image" # The other one is not muted.
display=$(systemctl show -p MainPID --value ba-display)
check_process ba-display "$display"
curl -fsS --unix-socket "$DISPLAY_SOCKET" http://localhost/-/healthy
systemd-analyze security ba-display --no-pager | tail -1
sed -i 's/name: here/name: renamed/' /etc/ba-display/ba-display.yml
systemctl reload ba-display
wait_for "new configuration of ba-display" screen_shows '"renamed"'
[ "$(systemctl show -p MainPID --value ba-display)" = "$display" ] || fail "ba-display restarted"

step "ba-incident"
INCIDENT_SOCKET=/run/ba-incident/ba-incident.sock
install -d -o ba-incident -g ba-incident -m 0700 /var/backups/ba-incident
incident_configuration here "unix://$SOCKET" /var/backups/ba-incident >"$WORK/ba-incident.yml"
install -m 0640 -g ba-incident "$WORK/ba-incident.yml" /etc/ba-incident/ba-incident.yml
usermod -aG bealerted ba-incident # For the socket of bealerted.
systemctl enable --now ba-incident
wait_for "ba-incident has the alert" incident_shows alerts '"alertname":"Muted"'
incident_api incidents '{"title":"First","author":"test"}' >/dev/null
incident=$(systemctl show -p MainPID --value ba-incident)
check_process ba-incident "$incident"
curl -fsS --unix-socket "$INCIDENT_SOCKET" http://localhost/-/healthy
[ "$(stat -c '%a %U:%G' /var/lib/ba-incident /var/lib/ba-incident/ba-incident.db | tr '\n' ' ')" = "700 ba-incident:ba-incident 600 ba-incident:ba-incident " ] || fail "wrong permissions of the database"
sleep 1 # Another name for the second backup.
incident_api backups '{"author":"test"}' >/dev/null
wait_for "two backups" two_backups /var/backups/ba-incident
systemd-analyze security ba-incident --no-pager | tail -1
sed -i 's/name: here/name: renamed/' /etc/ba-incident/ba-incident.yml
systemctl reload ba-incident
wait_for "new configuration of ba-incident" incident_shows alerts '"renamed"'
[ "$(systemctl show -p MainPID --value ba-incident)" = "$incident" ] || fail "ba-incident restarted"

step "ba-status"
STATUS_SOCKET=/run/ba-status/ba-status.sock
status_configuration here "unix://$SOCKET" >"$WORK/ba-status.yml"
install -m 0640 -g ba-status "$WORK/ba-status.yml" /etc/ba-status/ba-status.yml
usermod -aG bealerted ba-status # For the socket of bealerted.
systemctl enable --now ba-status
wait_for "the product is degraded, even if the alert is muted" status_shows '"state":"degraded"'
status_correct unavailable
wait_for "the correction is on the page" status_shows '"state":"unavailable"'
status=$(systemctl show -p MainPID --value ba-status)
check_process ba-status "$status"
curl -fsS --unix-socket "$STATUS_SOCKET" http://localhost/-/healthy
[ "$(stat -c '%a %U:%G' /var/lib/ba-status /var/lib/ba-status/corrections.json | tr '\n' ' ')" = "700 ba-status:ba-status 600 ba-status:ba-status " ] || fail "wrong permissions of the storage"
systemd-analyze security ba-status --no-pager | tail -1
sed -i 's/title: Shop/title: Renamed/' /etc/ba-status/ba-status.yml
systemctl reload ba-status
wait_for "new configuration of ba-status" status_shows '"title":"Renamed"'
[ "$(systemctl show -p MainPID --value ba-status)" = "$status" ] || fail "ba-status restarted"

step "ba-inventory"
INVENTORY_SOCKET=/run/ba-inventory/ba-inventory.sock
inventory_configuration "unix://$SOCKET" "$API" >"$WORK/ba-inventory.yml"
install -m 0640 -g ba-inventory "$WORK/ba-inventory.yml" /etc/ba-inventory/ba-inventory.yml
usermod -aG bealerted ba-inventory # For the socket of bealerted.
systemctl enable --now ba-inventory
wait_for "the update is on the page" inventory_shows '"size":"major"'
wait_for "the alert of the update" notified ServiceUpdateAvailable
inventory=$(systemctl show -p MainPID --value ba-inventory)
check_process ba-inventory "$inventory"
curl -fsS --unix-socket "$INVENTORY_SOCKET" http://localhost/-/healthy
wait_for "the state of the report" test -e /var/lib/ba-inventory/report.json
[ "$(stat -c '%a %U:%G' /var/lib/ba-inventory /var/lib/ba-inventory/report.json | tr '\n' ' ')" = "700 ba-inventory:ba-inventory 600 ba-inventory:ba-inventory " ] || fail "wrong permissions of the storage"
systemd-analyze security ba-inventory --no-pager | tail -1
sed -i 's/title: Here/title: Renamed/' /etc/ba-inventory/ba-inventory.yml
systemctl reload ba-inventory
wait_for "new configuration of ba-inventory" inventory_shows '"title":"Renamed"'
[ "$(systemctl show -p MainPID --value ba-inventory)" = "$inventory" ] || fail "ba-inventory restarted"

step "ba-action"
ACTION_SOCKET=/run/ba-action/ba-action.sock
# The rule of the documentation lets it restart one service, and nothing else.
printf '[Service]\nExecStart=/usr/bin/sleep infinity\n' | tee /run/systemd/system/worker.service >/run/systemd/system/other.service
install -d /etc/polkit-1/rules.d
awk '/^```js$/ { inside = 1; next } /^```$/ { inside = 0 } inside' "$(dirname "$0")/../../README.md" >/etc/polkit-1/rules.d/50-ba-action.rules
grep -q '"worker.service"' /etc/polkit-1/rules.d/50-ba-action.rules || fail "the rule is not in the README"
systemctl daemon-reload
systemctl start worker other
worker=$(systemctl show -p MainPID --value worker)
other=$(systemctl show -p MainPID --value other)
slow_script >/usr/local/bin/ba-action-slow
chmod 0755 /usr/local/bin/ba-action-slow
actions=$(
	action slow Here /usr/local/bin/ba-action-slow
	action restart Restart '/usr/bin/systemctl, restart, worker.service'
	action forbidden Forbidden '/usr/bin/systemctl, --no-ask-password, restart, other.service'
	action sudo Sudo '/usr/bin/sudo, -n, /usr/bin/true'
)
action_configuration "unix://$SOCKET" "$actions" >"$WORK/ba-action.yml"
install -m 0640 -g ba-action "$WORK/ba-action.yml" /etc/ba-action/ba-action.yml
usermod -aG bealerted ba-action # For the socket of bealerted.
systemctl enable --now ba-action
wait_for "the slow command runs" test -s /var/lib/ba-action/slow
systemctl stop ba-action # It waits for the command.
[ "$(tr '\n' ' ' </var/lib/ba-action/slow)" = "start end " ] || fail "the command was stopped in the middle"
systemctl start ba-action
wait_for "the runs are kept" action_result slow success
wait_for "the service is restarted" action_result restart success
[ "$(systemctl show -p MainPID --value worker)" != "$worker" ] || fail "worker is not restarted"
wait_for "another service is refused" action_result forbidden failed
[ "$(systemctl show -p MainPID --value other)" = "$other" ] || fail "other is restarted"
wait_for "sudo is refused" action_result sudo failed
action=$(systemctl show -p MainPID --value ba-action)
check_process ba-action "$action"
curl -fsS --unix-socket "$ACTION_SOCKET" http://localhost/-/healthy
[ "$(stat -c '%a %U:%G' /var/lib/ba-action /var/lib/ba-action/actions.json | tr '\n' ' ')" = "700 ba-action:ba-action 600 ba-action:ba-action " ] || fail "wrong permissions of the storage"
systemd-analyze security ba-action --no-pager | tail -1
sed -i 's/title: Here/title: Renamed/' /etc/ba-action/ba-action.yml
systemctl reload ba-action
wait_for "new configuration of ba-action" action_shows '"title":"Renamed"'
[ "$(systemctl show -p MainPID --value ba-action)" = "$action" ] || fail "ba-action restarted"

step "Upgrade"
apt-get install -y --reinstall "$PACKAGE" "$UTILS"
check_defaults
wait_for "healthy" healthy
[ "$(systemctl show -p MainPID --value bealerted)" != "$pid" ] || fail "the old version still runs"
grep -q '^# Changed$' /etc/default/bealerted || fail "the settings are lost"
wait_for "the silence remains" silenced
wait_for "ba-dashboard still answers" shows '"renamed"'
[ "$(systemctl show -p MainPID --value ba-dashboard)" != "$dashboard" ] || fail "the old version of ba-dashboard still runs"
wait_for "ba-display still answers" screen_shows '"renamed"'
[ "$(systemctl show -p MainPID --value ba-display)" != "$display" ] || fail "the old version of ba-display still runs"
wait_for "ba-incident keeps its incidents" incident_shows incidents '"title":"First"'
[ "$(systemctl show -p MainPID --value ba-incident)" != "$incident" ] || fail "the old version of ba-incident still runs"
wait_for "ba-status keeps its corrections" status_shows '"state":"unavailable"'
[ "$(systemctl show -p MainPID --value ba-status)" != "$status" ] || fail "the old version of ba-status still runs"
wait_for "ba-inventory still answers" inventory_shows '"size":"major"'
[ "$(systemctl show -p MainPID --value ba-inventory)" != "$inventory" ] || fail "the old version of ba-inventory still runs"
wait_for "ba-action keeps its runs" action_result slow success
[ "$(systemctl show -p MainPID --value ba-action)" != "$action" ] || fail "the old version of ba-action still runs"
sleep 3
[ "$(grep -c start /var/lib/ba-action/slow)" = 1 ] || fail "an action ran again after a restart"
notifications 2 # The first alert, and the one of ba-inventory.

step "Restore a backup of ba-incident, as in the documentation"
systemctl stop ba-incident
rm /var/lib/ba-incident/ba-incident.db*
backup=$(sudo -u ba-incident ba-incident backups --config /etc/ba-incident/ba-incident.yml | awk 'NR == 1 { print $2 }')
sudo -u ba-incident ba-incident restore --config /etc/ba-incident/ba-incident.yml "$backup"
systemctl start ba-incident
wait_for "the incident is back" incident_shows incidents '"title":"First"'

step "Remove"
apt-get remove -y ba-utils
for service in ba-dashboard ba-display ba-incident ba-status ba-inventory ba-action; do
	if systemctl is-active --quiet "$service"; then fail "$service still runs"; fi
	if systemctl is-enabled --quiet "$service" 2>/dev/null; then fail "$service is still enabled"; fi
	[ -e "/etc/$service/$service.yml" ] || fail "the configuration of $service is lost"
done
healthy || fail "bealerted needs ba-utils"
apt-get remove -y bealerted
if systemctl is-active --quiet bealerted; then fail "it still runs"; fi
[ -e /var/lib/bealerted/data/silences.json ] && [ -e /var/lib/ba-incident/ba-incident.db ] && [ -e /var/lib/ba-status/corrections.json ] && [ -e /var/lib/ba-inventory/report.json ] && [ -e /var/lib/ba-action/actions.json ] || fail "the state is lost"
echo "ok: the packages work"
