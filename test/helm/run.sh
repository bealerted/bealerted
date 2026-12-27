#!/usr/bin/env bash
# Installs the chart with all the programs in a real Kubernetes, in a namespace that refuses what is
# not restricted. It needs Docker, kind, kubectl, helm, curl and jq.
#
#   make image && test/helm/run.sh
set -euo pipefail

CHART=$(cd "$(dirname "$0")/../../charts/bealerted" && pwd)
CLUSTER=bealerted-chart-test
PROGRAMS=(bealerted ba-dashboard ba-display ba-incident ba-status ba-inventory ba-action)
# shellcheck source=test/lib.sh
. "$(dirname "$0")/../lib.sh"
export KUBECONFIG=$WORK/kubeconfig
k() { kubectl -n alerts "$@"; }
logs() {
	[ -e "$KUBECONFIG" ] || return 0
	k get pods,pvc -o wide
	k get events --sort-by=.lastTimestamp | tail -30
	for pod in $(k get pods -o name); do echo "-- $pod" && k logs "$pod" --tail 20; done
}
trap 'kind delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true; rm -rf "$WORK"' EXIT

# get <program> <path> [pod] asks a program, through the API of Kubernetes.
get() {
	local port
	port=$(k get service "$(name "$1")" -o jsonpath='{.spec.ports[0].port}')
	if [ -n "${3:-}" ]; then
		kubectl get --raw "/api/v1/namespaces/alerts/pods/$3:$port/proxy$2"
	else
		kubectl get --raw "/api/v1/namespaces/alerts/services/$(name "$1"):http/proxy$2"
	fi
}
name() { if [ "$1" = bealerted ]; then echo main; else echo "main-$1"; fi; }
has() { grep -qF "$1" <<<"$(get "${@:2}")"; } # <text> <program> <path> [pod]
peer_up() { grep -qE '^bealerted_cluster_peer_up\{.*\} 1$' <<<"$(get bealerted /metrics "$1")"; } # <pod>
stopped() { k get pods | grep -E "^main-[01] .*(Error|CrashLoopBackOff)"; }
received() { grep -qx "FileRule firing" <<<"$(k logs server)"; }
slowly() { # <description> <command>... as wait_for, for what takes longer
	local what=$1
	shift
	for _ in $(seq 60); do
		if "$@" >/dev/null 2>&1; then
			echo "ok: $what"
			return 0
		fi
		sleep 2
	done
	fail "timeout: $what"
}
upgrade() { # [option]...
	helm upgrade --install main "$CHART" --namespace alerts --values "$WORK/values.yaml" --set image.registry=docker.io/library,image.tag=dev,image.pullPolicy=Never "$@" >/dev/null || fail "helm"
}

step "Chart"
helm lint --strict "$CHART" --values "$(dirname "$0")/values.yaml"
message=$(helm template main "$CHART" 2>&1) && fail "installed without configuration"
grep -qF "bealerted.config is required" <<<"$message" || fail "without configuration: $message"
echo "ok: the configuration is required"
if helm template main "$CHART" --values "$(dirname "$0")/values.yaml" --set bealerted.replica=2 >/dev/null 2>&1; then fail "an unknown setting is accepted"; fi
echo "ok: an unknown setting is refused"

step "Cluster"
kind create cluster --name "$CLUSTER" --wait 2m --quiet
# Enough for the test, without a risk for the machine.
docker update --memory 3g --memory-swap 3g "$CLUSTER-control-plane" >/dev/null
images=()
for program in "${PROGRAMS[@]}"; do images+=("$program:dev"); done
kind load docker-image --name "$CLUSTER" "${images[@]}"
kubectl create namespace alerts
kubectl label namespace alerts pod-security.kubernetes.io/enforce=restricted >/dev/null
kubectl apply -f - >/dev/null <<'DEFINITION'
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata: {name: prometheusrules.monitoring.coreos.com}
spec:
  group: monitoring.coreos.com
  names: {kind: PrometheusRule, plural: prometheusrules, singular: prometheusrule, listKind: PrometheusRuleList}
  scope: Namespaced
  versions:
    - {name: v1, served: true, storage: true, schema: {openAPIV3Schema: {type: object, x-kubernetes-preserve-unknown-fields: true}}}
DEFINITION
kubectl wait --for=condition=Established crd/prometheusrules.monitoring.coreos.com --timeout 30s >/dev/null
k create secret generic cluster --from-literal=token=0123456789abcdef >/dev/null
k create secret generic passwords --from-literal=server=secret >/dev/null

k create configmap server --from-file="$(dirname "$0")/server.py" >/dev/null
k apply -f - >/dev/null <<'SERVER'
apiVersion: v1
kind: Service
metadata: {name: server}
spec: {selector: {app: server}, ports: [{port: 8080}]}
---
apiVersion: v1
kind: Pod
metadata: {name: server, labels: {app: server}}
spec:
  securityContext: {runAsNonRoot: true, runAsUser: 65532, seccompProfile: {type: RuntimeDefault}}
  containers:
    - name: server
      image: docker.io/library/python:3.14-alpine
      command: [python3, /server/server.py]
      readinessProbe: {tcpSocket: {port: 8080}}
      securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
      volumeMounts: [{name: server, mountPath: /server}]
  volumes: [{name: server, configMap: {name: server}}]
SERVER
k wait --for=condition=Ready pod/server --timeout 2m >/dev/null || fail "no server"

step "Install"
cp "$(dirname "$0")/values.yaml" "$WORK/values.yaml"
upgrade --wait --timeout 5m
for program in "${PROGRAMS[@]}"; do
	version=$(docker run --rm "$program:dev" --version)
	has "version=\"${version#* }\"" "$program" /metrics || fail "$program does not answer"
	echo "ok: $program answers"
done

slowly "the variables are given" has "From the environment" ba-inventory /api/ba-inventory/v1/services

step "Rules of Kubernetes, and a cluster"
k apply -f - >/dev/null <<'RULE'
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata: {name: shop}
spec: {groups: [{name: shop, rules: [{alert: FromKubernetes, expr: vector(1)}]}]}
RULE
slowly "the rule is read" has kubernetes/alerts/shop bealerted /api/v1/rules
for pod in main-0 main-1; do
	slowly "$pod has the other one" peer_up "$pod"
	has "rule file" bealerted /api/v1/rules "$pod" || fail "$pod does not have the file of rules"
done
slowly "ba-dashboard reads bealerted" has FileRule ba-dashboard /api/ba-dashboard/v1/alerts
slowly "ba-incident reads bealerted" has FileRule ba-incident /api/ba-incident/v1/alerts

slowly "a notification arrives" received
sleep 10
[ "$(k logs server | grep -c '^FileRule firing$')" = 1 ] || fail "not one notification: $(k logs server)"
echo "ok: two instances notify once"

step "The state survives"
k create -f - >/dev/null <<'JOB'
apiVersion: batch/v1
kind: Job
metadata: {name: silence}
spec:
  backoffLimit: 0
  template:
    spec:
      restartPolicy: Never
      securityContext: {runAsNonRoot: true, seccompProfile: {type: RuntimeDefault}}
      containers:
        - name: tool
          image: docker.io/library/bealerted:dev
          imagePullPolicy: Never
          command: [ba-tool, add-silence, --url=http://main:8880, --comment=kept, alertname=Quiet]
          securityContext: {allowPrivilegeEscalation: false, capabilities: {drop: [ALL]}}
JOB
k wait --for=condition=Complete job/silence --timeout 60s >/dev/null || fail "no silence"
for pod in main-0 main-1; do slowly "$pod has the silence" has kept bealerted /api/v2/silences "$pod"; done

step "Upgrade"
before=$(k get pod main-0 -o jsonpath='{.metadata.uid}')
other=$(k get pod main-ba-status-0 -o jsonpath='{.metadata.uid}')
sed -i 's/receiver: team/receiver: renamed/; s/name: team/name: renamed/' "$WORK/values.yaml"
upgrade --wait --timeout 5m
slowly "the new configuration is used" has renamed bealerted /api/v2/receivers
[ "$(k get pod main-0 -o jsonpath='{.metadata.uid}')" != "$before" ] || fail "the pod did not change"
[ "$(k get pod main-ba-status-0 -o jsonpath='{.metadata.uid}')" = "$other" ] || fail "a program restarts for the configuration of another one"
for pod in main-0 main-1; do has kept bealerted /api/v2/silences "$pod" || fail "$pod lost the silence"; done
echo "ok: the silence remains, and only what changed restarts"
if k get pods -o jsonpath='{range .items[*]}{range .status.containerStatuses[*]}{.restartCount}{"\n"}{end}{end}' | grep -v '^0$'; then fail "a container restarted"; fi
echo "ok: no container restarted"

step "A mistake in the configuration"
cp "$WORK/values.yaml" "$WORK/right.yaml"
sed -i 's/evaluation_interval: 1s/evaluation_interval: often/' "$WORK/values.yaml"
upgrade
slowly "a pod does not start" stopped
has kept bealerted /api/v2/silences || fail "no instance remains"
echo "ok: the other instance still answers"
cp "$WORK/right.yaml" "$WORK/values.yaml"
upgrade --wait --timeout 5m
has kept bealerted /api/v2/silences main-0 || fail "main-0 lost the silence"
has kept bealerted /api/v2/silences main-1 || fail "main-1 lost the silence"
echo "ok: another upgrade repairs it"

step "Uninstall"
helm uninstall main --namespace alerts --wait >/dev/null
[ "$(k get pvc -o name | wc -l)" -gt 0 ] || fail "the volumes are lost"
echo "ok: the volumes remain"
