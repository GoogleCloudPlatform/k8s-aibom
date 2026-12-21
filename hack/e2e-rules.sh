#!/usr/bin/env bash
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Per-model recording rules against a real Prometheus (issue #448).
#
# The rules, the chart's PrometheusRule and the attribution dashboard
# (Design 011) have promtool unit tests (make test-rules), but those feed
# hand-written series. This check runs them in Prometheus next to scraped
# series: the controller's aibom_pod_info through the chart's
# ServiceMonitor, and cAdvisor through the kubelet, so a defect in how
# the series arrive (the honorLabels rename fixed in #445) fails here.
#
#   1. Install the Prometheus Operator with one Prometheus that scrapes
#      the kubelet (cAdvisor) and selects every ServiceMonitor and
#      PrometheusRule. No Grafana, Alertmanager, node-exporter or
#      kube-state-metrics.
#   2. Turn on the chart's metrics, ServiceMonitor and PrometheusRule.
#   3. Run one small Deployment the controller attributes with a model
#      (a pod-template annotation), on a CPU-only node.
#   4. Assert, through the Prometheus API:
#      - aibom_pod_info carries the workload's namespace and pod, and no
#        exported_namespace / exported_pod;
#      - every rule in the aibom-attribution group is healthy;
#      - the CPU, memory, pods and workloads rules return a series for
#        the fixture's model;
#      - every dashboard panel expression evaluates without error
#        (values are not asserted). The GPU rules and panels have no
#        DCGM series here; they only have to evaluate.
#
# Requirements: kubectl, helm, curl and jq on PATH, cwd = repo root, the
# chart installed as release k8s-aibom in k8s-aibom-system and Available
# (the e2e job's end state).
set -euo pipefail

NS_SYS=k8s-aibom-system
NS_MON=monitoring
NS=rules-e2e
RELEASE=k8s-aibom
CHART=./charts/k8s-aibom
DASHBOARD=./charts/k8s-aibom/files/aibom-attribution-dashboard.json
MODEL=rules-e2e/tiny-model
# Same chart the manual end-to-end check on #445 used.
KPS_VERSION=94.3.0
PROM_PORT=19090
PROM="http://127.0.0.1:${PROM_PORT}"

log()  { echo ">>> $(date -u +%H:%M:%S) $*"; }
diag() {
  kubectl -n "$NS_SYS" logs deploy/$RELEASE --tail=40 >&2 || true
  curl -fsS "$PROM/api/v1/rules?type=record" >&2 2>/dev/null || true
  echo >&2
  curl -fsS "$PROM/api/v1/targets?state=active" \
    | jq -c '.data.activeTargets[] | {job: .labels.job, health, lastError}' >&2 2>/dev/null || true
}
fail() { echo "FAIL: $*" >&2; diag; exit 1; }

# wait_for <seconds> <description> <command...>: polls every 5s.
wait_for() {
  local t=$1 desc=$2; shift 2
  local deadline=$((SECONDS + t))
  while [ "$SECONDS" -lt "$deadline" ]; do
    if "$@" >/dev/null 2>&1; then log "ok: $desc"; return 0; fi
    sleep 5
  done
  fail "timeout after ${t}s waiting for: $desc"
}

# query <promql>: prints the API response of an instant query; fails on
# an HTTP error or a status other than success.
query() {
  curl -fsS -G "$PROM/api/v1/query" --data-urlencode "query=$1" \
    | jq -e 'select(.status == "success")'
}

# ---------------------------------------------------------------------------
log "1. Prometheus Operator (kube-prometheus-stack ${KPS_VERSION}), Prometheus + kubelet only"
# ---------------------------------------------------------------------------
helm repo add prometheus-community https://prometheus-community.github.io/helm-charts >/dev/null
helm repo update prometheus-community >/dev/null
helm upgrade --install kps prometheus-community/kube-prometheus-stack \
  --version "$KPS_VERSION" --namespace "$NS_MON" --create-namespace \
  --wait --timeout 5m -f - >/dev/null <<'EOF'
fullnameOverride: kps
defaultRules: {create: false}
alertmanager: {enabled: false}
grafana: {enabled: false}
nodeExporter: {enabled: false}
kubeStateMetrics: {enabled: false}
kubeApiServer: {enabled: false}
kubeControllerManager: {enabled: false}
kubeScheduler: {enabled: false}
kubeProxy: {enabled: false}
kubeEtcd: {enabled: false}
coreDns: {enabled: false}
kubeDns: {enabled: false}
kubelet:
  enabled: true
  serviceMonitor:
    kubelet: false
    probes: false
    resource: false
    cAdvisor: true
prometheus:
  prometheusSpec:
    scrapeInterval: 15s
    evaluationInterval: 15s
    serviceMonitorSelectorNilUsesHelmValues: false
    podMonitorSelectorNilUsesHelmValues: false
    ruleSelectorNilUsesHelmValues: false
    probeSelectorNilUsesHelmValues: false
EOF
# The operator creates the Prometheus StatefulSet after the release is
# installed, so helm --wait does not cover it.
prometheus_ready() {
  kubectl -n "$NS_MON" wait pod -l app.kubernetes.io/name=prometheus \
    --for=condition=Ready --timeout=5s
}
wait_for 240 "Prometheus pod Ready" prometheus_ready

# ---------------------------------------------------------------------------
log "2. chart metrics, ServiceMonitor and PrometheusRule on"
# ---------------------------------------------------------------------------
helm upgrade "$RELEASE" "$CHART" --namespace "$NS_SYS" --reuse-values \
  --set metrics.enabled=true \
  --set metrics.serviceMonitor.enabled=true \
  --set metrics.rules.enabled=true \
  --wait --timeout 2m >/dev/null
kubectl -n "$NS_SYS" get servicemonitor,prometheusrule -o name

# ---------------------------------------------------------------------------
log "3. fixture workload attributed with model $MODEL"
# ---------------------------------------------------------------------------
kubectl create ns "$NS" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl label ns "$NS" aibom.k8saibom.dev/enabled=true --overwrite >/dev/null
kubectl -n "$NS" apply -f - >/dev/null <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: tiny-model
spec:
  replicas: 1
  selector: {matchLabels: {app: tiny-model}}
  template:
    metadata:
      labels: {app: tiny-model}
      annotations:
        model.k8saibom.dev/name: ${MODEL}
    spec:
      containers:
        - name: server
          image: registry.k8s.io/pause:3.10
          resources:
            requests: {cpu: 10m, memory: 16Mi}
EOF
kubectl -n "$NS" rollout status deploy/tiny-model --timeout=120s >/dev/null
POD=$(kubectl -n "$NS" get pods -l app=tiny-model -o jsonpath='{.items[0].metadata.name}')
log "fixture pod: $POD"

# ---------------------------------------------------------------------------
log "4. assertions through the Prometheus API"
# ---------------------------------------------------------------------------
kubectl -n "$NS_MON" port-forward svc/kps-prometheus "${PROM_PORT}:9090" >/dev/null 2>&1 &
PF_PID=$!
trap 'kill $PF_PID 2>/dev/null || true' EXIT
wait_for 60 "Prometheus API reachable" curl -fsS "$PROM/-/ready"

# aibom_pod_info for the fixture, stored with the workload's own labels.
pod_info_present() {
  query "aibom_pod_info{namespace=\"$NS\",pod=\"$POD\",model=\"$MODEL\"}" \
    | jq -e '.data.result | length >= 1'
}
wait_for 240 "aibom_pod_info{namespace=$NS,pod=$POD,model=$MODEL}" pod_info_present
query 'count(aibom_pod_info{exported_namespace!=""} or aibom_pod_info{exported_pod!=""})' \
  | jq -e '.data.result | length == 0' >/dev/null \
  || fail "aibom_pod_info carries exported_namespace / exported_pod (ServiceMonitor honorLabels)"
log "ok: no exported_namespace / exported_pod on aibom_pod_info"

# Every rule in the group has been evaluated and is healthy.
rules_healthy() {
  curl -fsS "$PROM/api/v1/rules?type=record" | jq -e '
    [.data.groups[] | select(.name == "aibom-attribution") | .rules[]] as $r
    | ($r | length) > 0 and all($r[]; .health == "ok")'
}
wait_for 180 "every aibom-attribution rule health=ok" rules_healthy
curl -fsS "$PROM/api/v1/rules?type=record" \
  | jq -r '.data.groups[] | select(.name == "aibom-attribution") | .rules[] | "    \(.health)  \(.name)"'

# The CPU, memory, pods and workloads rules return a series for the
# fixture's model. rate(...[2m]) needs two cAdvisor samples first.
for rule in aibom:model_cpu_cores:rate2m aibom:model_memory_working_set_bytes \
            aibom:model_pods aibom:model_workloads; do
  has_series() {
    query "${rule}{model=\"$MODEL\"}" | jq -e '.data.result | length >= 1'
  }
  wait_for 240 "$rule returns a series for $MODEL" has_series
done

# Every dashboard panel expression evaluates without error. Values are
# not asserted: the GPU panels have no DCGM series in Kind.
n=0
while IFS= read -r expr; do
  n=$((n + 1))
  query "$expr" >/dev/null || fail "dashboard expression did not evaluate: $expr"
done < <(jq -r '.. | objects | select(has("targets")) | .targets[] | .expr // empty' "$DASHBOARD")
[ "$n" -gt 0 ] || fail "no panel expressions found in $DASHBOARD"
log "ok: $n dashboard expressions evaluate"

log "per-model recording rules: all checks passed"
