#!/usr/bin/env bash
#
# CASE 40 — Operator HTTP endpoint authn/authz, audience isolation, loopback guard, and metrics RBAC   (MUTATING, self-cleaning)
#
#   case-40.sh <NS>
#
# Prerequisites: nodes=1; gpu=none; cluster=any; inputs=E2E_C40_PROBE_IMAGE
# Goal:        Verify every in-cluster operator HTTP surface (worker, device-manager, and
#              model-manager) rejects unauthenticated and unauthorized callers, enforces
#              non-API-server token audiences on internal node endpoints, confines debug and
#              Swagger/OpenAPI UI routes to loopback, preserves kube-apiserver OpenAPI
#              aggregation and probes, and accepts the chart's <fullname>-metrics-reader RBAC.
# Environment: Any cluster with the operator running in <NS> plus kubectl, curl, and jq on the
#              runner. No GPU is required: Phase 1 (worker) always runs; Phase 2 (device-manager),
#              Phase 3 (model-manager), and Phase 4 (standalone Prometheus) auto-skip individually
#              when those Pods are absent.
# Inputs:      Creates one temporary probe Pod, two temporary ServiceAccounts (one with no RBAC
#              and one bound to <fullname>-metrics-reader via a temporary ClusterRoleBinding) in
#              the default namespace, and opens a brief local kubectl port-forward to the worker
#              Pod. Reuses the worker Pod's container image (or E2E_C40_PROBE_IMAGE) so no
#              external pull is required. Nothing mocked.
# Expected:    - Worker rejects unauthenticated /metrics, /openapi/v2, /openapi/v3*, /apis*, and
#                traversal paths with 401; rejects invalid Bearer tokens on /metrics and /livez
#                with 401; rejects remote /swagger, /swagger/, /openapi, and /debug/pprof/ (even
#                with spoofed Host) with 404; serves /livez and /readyz with 200; returns 403 for
#                a no-RBAC token on /metrics and 200 for a <fullname>-metrics-reader token;
#                serves kube-apiserver OpenAPI v3 aggregation and localhost port-forward /swagger/,
#                /openapi (merged JSON), and /debug/pprof/ with 200.
#              - Device Manager (when present) enforces 401/403/200 on /metrics, keeps /livez and
#                /readyz at 200, rejects unauthenticated, metrics-reader, and default-audience
#                worker tokens on /monitor/snapshot and /topology/snapshot with 401, rejects
#                unauthorized gpustack-device-manager tokens with 403, admits authorized
#                gpustack-device-manager worker tokens with 200, and answers devices/<node>/topology.
#              - Model Manager (when present) enforces 401/403/200 on /metrics, keeps /livez and
#                /readyz at 200, rejects unauthenticated, metrics-reader, and default-audience
#                worker tokens on /model/downloads with 401, and admits gpustack-model-ingest
#                worker tokens with 200.
#              - Standalone Prometheus (when present) reports health=up for all active operator
#                scrape jobs.
# Cleanup:     EXIT trap deletes the temporary probe Pod, ServiceAccounts, ClusterRoleBinding,
#              and stops any background kubectl port-forward; idempotent on pass and fail.
set -uo pipefail

# shellcheck disable=SC2034 # Read by _rows-lib.sh.
CASE_ID=40
CASE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# shellcheck source=/dev/null
. "${CASE_DIR}/_rows-lib.sh"

NS="${1:?usage: case-40.sh <NS>}"

for bin in kubectl curl jq; do
  command -v "$bin" >/dev/null 2>&1 || { echo "[case-40] ${bin} is required." >&2; exit 2; }
done

SFX="$(date +%s)-$$"
PROBE_NS="default"
PROBE_POD="e2e-c40-probe-${SFX}"
SA_NO_RBAC="e2e-c40-no-rbac-${SFX}"
SA_METRICS="e2e-c40-metrics-${SFX}"
CRB_METRICS="e2e-c40-metrics-reader-${SFX}"
PF_PID=""

# shellcheck disable=SC2317 # Invoked via EXIT trap.
cleanup() {
  if [ -n "$PF_PID" ]; then
    kill "$PF_PID" >/dev/null 2>&1 || true
    wait "$PF_PID" >/dev/null 2>&1 || true
  fi
  kubectl -n "$PROBE_NS" delete pod "$PROBE_POD" --ignore-not-found --wait=false >/dev/null 2>&1 || true
  kubectl -n "$PROBE_NS" delete sa "$SA_NO_RBAC" "$SA_METRICS" --ignore-not-found >/dev/null 2>&1 || true
  kubectl delete clusterrolebinding "$CRB_METRICS" --ignore-not-found >/dev/null 2>&1 || true
}
trap cleanup EXIT

find_ready_pod() {
  local selector="$1"
  kubectl -n "$NS" get pods -l "$selector" \
    -o jsonpath='{range .items[*]}{.metadata.name}{" "}{range .status.conditions[?(@.type=="Ready")]}{.status}{end}{"\n"}{end}' 2>/dev/null \
    | awk '$2=="True"{print $1; exit}'
}

expect_http() {
  local check="$1" want="$2" got="$3" target="$4"
  if [ "$got" = "$want" ]; then
    record PASS "$check" "HTTP ${got} (${target})"
  else
    record FAIL "$check" "want HTTP ${want}, got HTTP ${got} (${target})"
  fi
}

probe_code() {
  kubectl -n "$PROBE_NS" exec "$PROBE_POD" -- curl -sk -m 15 -o /dev/null -w '%{http_code}' "$@" 2>/dev/null || printf '000'
}

WORKER_POD="$(find_ready_pod "app.kubernetes.io/component=operator")"
[ -n "$WORKER_POD" ] || WORKER_POD="$(find_ready_pod "app.kubernetes.io/component=worker")"
if [ -z "$WORKER_POD" ]; then
  echo "[case-40] no Ready worker Pod found in namespace ${NS}" >&2
  exit 1
fi

WORKER_IP="$(kubectl -n "$NS" get pod "$WORKER_POD" -o jsonpath='{.status.podIP}')"
WORKER_PORT="$(kubectl -n "$NS" get pod "$WORKER_POD" \
  -o jsonpath='{.spec.containers[0].ports[?(@.name=="https")].containerPort}' 2>/dev/null)"
WORKER_PORT="${WORKER_PORT:-31443}"
WORKER_SA="$(kubectl -n "$NS" get pod "$WORKER_POD" -o jsonpath='{.spec.serviceAccountName}')"
WORKER_SA="${WORKER_SA:-gpustack-operator-worker}"
WORKER_IMAGE="$(kubectl -n "$NS" get pod "$WORKER_POD" -o jsonpath='{.spec.containers[0].image}')"
PROBE_IMAGE="${E2E_C40_PROBE_IMAGE:-$WORKER_IMAGE}"
INSTANCE_NAME="$(kubectl -n "$NS" get pod "$WORKER_POD" -o jsonpath='{.metadata.labels.app\.kubernetes\.io/instance}' 2>/dev/null)"
METRICS_CR="${INSTANCE_NAME:-gpustack-operator}-metrics-reader"

if kubectl get clusterrole "$METRICS_CR" >/dev/null 2>&1; then
  record PASS "shared metrics-reader ClusterRole exists" "clusterrole/${METRICS_CR}"
else
  record FAIL "shared metrics-reader ClusterRole exists" "clusterrole/${METRICS_CR} not found"
fi

# Provision temporary probe ServiceAccounts, ClusterRoleBinding, and Pod in default.
kubectl -n "$PROBE_NS" create sa "$SA_NO_RBAC" >/dev/null
kubectl -n "$PROBE_NS" create sa "$SA_METRICS" >/dev/null
kubectl create clusterrolebinding "$CRB_METRICS" \
  --clusterrole="$METRICS_CR" \
  --serviceaccount="${PROBE_NS}:${SA_METRICS}" >/dev/null

cat <<EOF | kubectl -n "$PROBE_NS" apply -f - >/dev/null
apiVersion: v1
kind: Pod
metadata:
  name: ${PROBE_POD}
  namespace: ${PROBE_NS}
spec:
  serviceAccountName: ${SA_NO_RBAC}
  restartPolicy: Never
  containers:
    - name: probe
      image: ${PROBE_IMAGE}
      imagePullPolicy: IfNotPresent
      command: ["sleep", "600"]
EOF

if ! kubectl -n "$PROBE_NS" wait --for=condition=Ready "pod/${PROBE_POD}" --timeout=90s >/dev/null 2>&1; then
  record FAIL "probe Pod became Ready" "${PROBE_NS}/${PROBE_POD}"
  results "CASE 40 — Operator HTTP endpoint authn/authz, audience isolation, loopback guard, and metrics RBAC"
  exit 1
fi

TOK_NO_RBAC="$(kubectl -n "$PROBE_NS" create token "$SA_NO_RBAC")"
TOK_NO_RBAC_DM="$(kubectl -n "$PROBE_NS" create token "$SA_NO_RBAC" --audience=gpustack-device-manager)"
TOK_METRICS="$(kubectl -n "$PROBE_NS" create token "$SA_METRICS")"
TOK_WORKER_DEFAULT="$(kubectl -n "$NS" create token "$WORKER_SA")"
TOK_WORKER_DM="$(kubectl -n "$NS" create token "$WORKER_SA" --audience=gpustack-device-manager)"
TOK_WORKER_INGEST="$(kubectl -n "$NS" create token "$WORKER_SA" --audience=gpustack-model-ingest)"

# ===================================================================================================
# Phase 1 — Worker HTTP endpoint authn/authz, path normalization, aggregation, and loopback guard
# ===================================================================================================
WORKER_URL="https://${WORKER_IP}:${WORKER_PORT}"

expect_http "worker /metrics rejects unauthenticated" 401 \
  "$(probe_code "${WORKER_URL}/metrics")" "/metrics"
expect_http "worker /openapi/v2 rejects unauthenticated" 401 \
  "$(probe_code "${WORKER_URL}/openapi/v2")" "/openapi/v2"
expect_http "worker /openapi/v3 rejects unauthenticated" 401 \
  "$(probe_code "${WORKER_URL}/openapi/v3")" "/openapi/v3"
expect_http "worker /openapi/v3/apis/worker.gpustack.ai/v1 rejects unauthenticated" 401 \
  "$(probe_code "${WORKER_URL}/openapi/v3/apis/worker.gpustack.ai/v1")" "/openapi/v3/apis/worker.gpustack.ai/v1"
expect_http "worker /apis rejects unauthenticated" 401 \
  "$(probe_code "${WORKER_URL}/apis")" "/apis"
expect_http "worker /apis/worker.gpustack.ai/v1 rejects unauthenticated" 401 \
  "$(probe_code "${WORKER_URL}/apis/worker.gpustack.ai/v1")" "/apis/worker.gpustack.ai/v1"
expect_http "worker rejects traversal /swagger/../metrics unauthenticated" 401 \
  "$(probe_code --path-as-is "${WORKER_URL}/swagger/../metrics")" "/swagger/../metrics"
expect_http "worker rejects double-slash //metrics unauthenticated" 401 \
  "$(probe_code --path-as-is "${WORKER_URL}//metrics")" "//metrics"
expect_http "worker rejects invalid Bearer token on /metrics" 401 \
  "$(probe_code -H "Authorization: Bearer invalid-token" "${WORKER_URL}/metrics")" "/metrics"
expect_http "worker rejects invalid Bearer token on /livez" 401 \
  "$(probe_code -H "Authorization: Bearer invalid-token" "${WORKER_URL}/livez")" "/livez"

expect_http "worker /swagger blocks remote peer" 404 \
  "$(probe_code "${WORKER_URL}/swagger")" "/swagger"
expect_http "worker /swagger/ blocks remote peer with spoofed Host" 404 \
  "$(probe_code -H "Host: 127.0.0.1:${WORKER_PORT}" "${WORKER_URL}/swagger/")" "/swagger/"
expect_http "worker /openapi blocks remote peer with spoofed Host" 404 \
  "$(probe_code -H "Host: 127.0.0.1:${WORKER_PORT}" "${WORKER_URL}/openapi")" "/openapi"
expect_http "worker /debug/pprof/ blocks remote peer with spoofed Host" 404 \
  "$(probe_code -H "Host: 127.0.0.1:${WORKER_PORT}" "${WORKER_URL}/debug/pprof/")" "/debug/pprof/"

expect_http "worker /livez answers unauthenticated probe" 200 \
  "$(probe_code "${WORKER_URL}/livez")" "/livez"
expect_http "worker /readyz answers unauthenticated probe" 200 \
  "$(probe_code "${WORKER_URL}/readyz")" "/readyz"
expect_http "worker /metrics denies unauthorized token" 403 \
  "$(probe_code -H "Authorization: Bearer ${TOK_NO_RBAC}" "${WORKER_URL}/metrics")" "/metrics"
expect_http "worker /metrics admits metrics-reader token" 200 \
  "$(probe_code -H "Authorization: Bearer ${TOK_METRICS}" "${WORKER_URL}/metrics")" "/metrics"

if kubectl get --raw "/openapi/v3/apis/worker.gpustack.ai/v1" 2>/dev/null | jq -e '.paths | length > 0' >/dev/null 2>&1; then
  record PASS "kube-apiserver OpenAPI v3 aggregation succeeds" "/openapi/v3/apis/worker.gpustack.ai/v1"
else
  record FAIL "kube-apiserver OpenAPI v3 aggregation succeeds" "/openapi/v3/apis/worker.gpustack.ai/v1"
fi

# Loopback access over kubectl port-forward (ephemeral local port).
PF_LOG="$(mktemp)"
kubectl -n "$NS" port-forward "pod/${WORKER_POD}" ":${WORKER_PORT}" >"$PF_LOG" 2>&1 &
PF_PID=$!
PF_PORT=""
for _ in $(seq 1 20); do
  PF_PORT="$(sed -n 's/.*127\.0\.0\.1:\([0-9]*\) ->.*/\1/p' "$PF_LOG" | head -n 1)"
  [ -n "$PF_PORT" ] && break
  sleep 0.5
done
rm -f "$PF_LOG"

if [ -n "$PF_PORT" ]; then
  expect_http "worker loopback port-forward serves /swagger/" 200 \
    "$(curl -sk -m 10 -o /dev/null -w '%{http_code}' "https://127.0.0.1:${PF_PORT}/swagger/")" "127.0.0.1:${PF_PORT}/swagger/"
  expect_http "worker loopback port-forward serves localhost /openapi" 200 \
    "$(curl -sk -m 10 -o /dev/null -w '%{http_code}' "https://localhost:${PF_PORT}/openapi")" "localhost:${PF_PORT}/openapi"
  if curl -sk -m 10 "https://localhost:${PF_PORT}/openapi" 2>/dev/null \
    | jq -e '.components.securitySchemes.BearerAuth and (.paths | length > 0)' >/dev/null 2>&1; then
    record PASS "worker loopback /openapi serves merged in-process OpenAPI v3 JSON" "localhost:${PF_PORT}/openapi"
  else
    record FAIL "worker loopback /openapi serves merged in-process OpenAPI v3 JSON" "invalid or empty OpenAPI payload"
  fi
  expect_http "worker loopback port-forward serves /debug/pprof/" 200 \
    "$(curl -sk -m 10 -o /dev/null -w '%{http_code}' "https://127.0.0.1:${PF_PORT}/debug/pprof/")" "127.0.0.1:${PF_PORT}/debug/pprof/"
else
  record FAIL "kubectl port-forward to worker established" "pod/${WORKER_POD}:${WORKER_PORT}"
fi
if [ -n "$PF_PID" ]; then
  kill "$PF_PID" >/dev/null 2>&1 || true
  wait "$PF_PID" >/dev/null 2>&1 || true
  PF_PID=""
fi

# ===================================================================================================
# Phase 2 — Device Manager /metrics and audience-bound /monitor/snapshot + /topology/snapshot
# ===================================================================================================
DM_POD="$(find_ready_pod "app.kubernetes.io/component=device-manager")"
if [ -n "$DM_POD" ]; then
  DM_PORT="$(kubectl -n "$NS" get pod "$DM_POD" \
    -o jsonpath='{.spec.containers[0].ports[?(@.name=="https")].containerPort}' 2>/dev/null)"
  DM_PORT="${DM_PORT:-32443}"
  DM_NODE="$(kubectl -n "$NS" get pod "$DM_POD" -o jsonpath='{.spec.nodeName}')"
  dm_code() {
    kubectl -n "$NS" exec "$DM_POD" -- curl -sk -m 15 -o /dev/null -w '%{http_code}' "$@" 2>/dev/null || printf '000'
  }
  DM_URL="https://127.0.0.1:${DM_PORT}"

  expect_http "device-manager /metrics rejects unauthenticated" 401 "$(dm_code "${DM_URL}/metrics")" "${DM_POD}/metrics"
  expect_http "device-manager /metrics denies unauthorized token" 403 \
    "$(dm_code -H "Authorization: Bearer ${TOK_NO_RBAC}" "${DM_URL}/metrics")" "${DM_POD}/metrics"
  expect_http "device-manager /metrics admits metrics-reader token" 200 \
    "$(dm_code -H "Authorization: Bearer ${TOK_METRICS}" "${DM_URL}/metrics")" "${DM_POD}/metrics"
  expect_http "device-manager /livez answers unauthenticated probe" 200 "$(dm_code "${DM_URL}/livez")" "${DM_POD}/livez"
  expect_http "device-manager /readyz answers unauthenticated probe" 200 "$(dm_code "${DM_URL}/readyz")" "${DM_POD}/readyz"

  expect_http "device-manager /monitor/snapshot rejects unauthenticated" 401 \
    "$(dm_code "${DM_URL}/monitor/snapshot")" "${DM_POD}/monitor/snapshot"
  expect_http "device-manager /topology/snapshot rejects unauthenticated" 401 \
    "$(dm_code "${DM_URL}/topology/snapshot")" "${DM_POD}/topology/snapshot"
  expect_http "device-manager /monitor/snapshot rejects metrics-reader token" 401 \
    "$(dm_code -H "Authorization: Bearer ${TOK_METRICS}" "${DM_URL}/monitor/snapshot")" "${DM_POD}/monitor/snapshot"
  expect_http "device-manager /monitor/snapshot rejects default-audience worker token" 401 \
    "$(dm_code -H "Authorization: Bearer ${TOK_WORKER_DEFAULT}" "${DM_URL}/monitor/snapshot")" "${DM_POD}/monitor/snapshot"
  expect_http "device-manager /topology/snapshot rejects default-audience worker token" 401 \
    "$(dm_code -H "Authorization: Bearer ${TOK_WORKER_DEFAULT}" "${DM_URL}/topology/snapshot")" "${DM_POD}/topology/snapshot"
  expect_http "device-manager /monitor/snapshot denies unauthorized dm-audience token" 403 \
    "$(dm_code -H "Authorization: Bearer ${TOK_NO_RBAC_DM}" "${DM_URL}/monitor/snapshot")" "${DM_POD}/monitor/snapshot"
  expect_http "device-manager /monitor/snapshot admits worker dm-audience token" 200 \
    "$(dm_code -H "Authorization: Bearer ${TOK_WORKER_DM}" "${DM_URL}/monitor/snapshot")" "${DM_POD}/monitor/snapshot"
  expect_http "device-manager /topology/snapshot admits worker dm-audience token" 200 \
    "$(dm_code -H "Authorization: Bearer ${TOK_WORKER_DM}" "${DM_URL}/topology/snapshot")" "${DM_POD}/topology/snapshot"

  if [ -n "$DM_NODE" ] && kubectl get --raw "/apis/worker.gpustack.ai/v1/devices/${DM_NODE}/topology" 2>/dev/null | jq -e . >/dev/null 2>&1; then
    record PASS "worker devices/topology subresource succeeds via projected token" "devices/${DM_NODE}/topology"
  else
    record FAIL "worker devices/topology subresource succeeds via projected token" "devices/${DM_NODE}/topology"
  fi
else
  record SKIP "device-manager endpoint auth matrix" "no Ready device-manager Pod in ${NS}"
fi

# ===================================================================================================
# Phase 3 — Model Manager /metrics and ingest-audience /model/downloads
# ===================================================================================================
MM_POD="$(find_ready_pod "app.kubernetes.io/component=model-manager")"
if [ -n "$MM_POD" ]; then
  MM_PORT="$(kubectl -n "$NS" get pod "$MM_POD" \
    -o jsonpath='{.spec.containers[?(@.name=="main")].ports[?(@.name=="https")].containerPort}' 2>/dev/null)"
  MM_PORT="${MM_PORT:-32444}"
  mm_code() {
    kubectl -n "$NS" exec "$MM_POD" -c main -- curl -sk -m 15 -o /dev/null -w '%{http_code}' "$@" 2>/dev/null || printf '000'
  }
  MM_URL="https://127.0.0.1:${MM_PORT}"

  expect_http "model-manager /metrics rejects unauthenticated" 401 "$(mm_code "${MM_URL}/metrics")" "${MM_POD}/metrics"
  expect_http "model-manager /metrics denies unauthorized token" 403 \
    "$(mm_code -H "Authorization: Bearer ${TOK_NO_RBAC}" "${MM_URL}/metrics")" "${MM_POD}/metrics"
  expect_http "model-manager /metrics admits metrics-reader token" 200 \
    "$(mm_code -H "Authorization: Bearer ${TOK_METRICS}" "${MM_URL}/metrics")" "${MM_POD}/metrics"
  expect_http "model-manager /livez answers unauthenticated probe" 200 "$(mm_code "${MM_URL}/livez")" "${MM_POD}/livez"
  expect_http "model-manager /readyz answers unauthenticated probe" 200 "$(mm_code "${MM_URL}/readyz")" "${MM_POD}/readyz"

  expect_http "model-manager /model/downloads rejects unauthenticated" 401 \
    "$(mm_code "${MM_URL}/model/downloads")" "${MM_POD}/model/downloads"
  expect_http "model-manager /model/downloads rejects metrics-reader token" 401 \
    "$(mm_code -H "Authorization: Bearer ${TOK_METRICS}" "${MM_URL}/model/downloads")" "${MM_POD}/model/downloads"
  expect_http "model-manager /model/downloads rejects default-audience worker token" 401 \
    "$(mm_code -H "Authorization: Bearer ${TOK_WORKER_DEFAULT}" "${MM_URL}/model/downloads")" "${MM_POD}/model/downloads"
  expect_http "model-manager /model/downloads admits worker ingest-audience token" 200 \
    "$(mm_code -H "Authorization: Bearer ${TOK_WORKER_INGEST}" "${MM_URL}/model/downloads")" "${MM_POD}/model/downloads"
else
  record SKIP "model-manager endpoint auth matrix" "no Ready model-manager Pod in ${NS}"
fi

# ===================================================================================================
# Phase 4 — Standalone Prometheus Bearer scrape health (when enabled)
# ===================================================================================================
PROM_POD="$(find_ready_pod "app.kubernetes.io/component=prometheus")"
if [ -n "$PROM_POD" ]; then
  PROM_IP="$(kubectl -n "$NS" get pod "$PROM_POD" -o jsonpath='{.status.podIP}')"
  expected_jobs=("gpustack-operator-worker")
  [ -n "$DM_POD" ] && expected_jobs+=("gpustack-operator-device-manager")
  [ -n "$MM_POD" ] && expected_jobs+=("gpustack-operator-model-manager")

  TARGETS_JSON=""
  for _ in $(seq 1 20); do
    TARGETS_JSON="$(kubectl -n "$PROBE_NS" exec "$PROBE_POD" -- curl -s -m 10 "http://${PROM_IP}:9090/api/v1/targets" 2>/dev/null || true)"
    all_up=1
    for job in "${expected_jobs[@]}"; do
      tot="$(printf '%s' "$TARGETS_JSON" | jq -r --arg j "$job" '[.data.activeTargets[] | select(.labels.job==$j)] | length' 2>/dev/null || echo 0)"
      bad="$(printf '%s' "$TARGETS_JSON" | jq -r --arg j "$job" '[.data.activeTargets[] | select(.labels.job==$j and .health!="up")] | length' 2>/dev/null || echo 1)"
      if [ "$tot" -eq 0 ] || [ "$bad" -ne 0 ]; then
        all_up=0
        break
      fi
    done
    [ "$all_up" -eq 1 ] && break
    sleep 3
  done

  for job in "${expected_jobs[@]}"; do
    tot="$(printf '%s' "$TARGETS_JSON" | jq -r --arg j "$job" '[.data.activeTargets[] | select(.labels.job==$j)] | length' 2>/dev/null || echo 0)"
    bad="$(printf '%s' "$TARGETS_JSON" | jq -r --arg j "$job" '[.data.activeTargets[] | select(.labels.job==$j and .health!="up")] | length' 2>/dev/null || echo 1)"
    if [ "$tot" -gt 0 ] && [ "$bad" -eq 0 ]; then
      record PASS "standalone Prometheus scrapes ${job} with Bearer auth" "${tot}/${tot} targets UP"
    else
      err_msg="$(printf '%s' "$TARGETS_JSON" | jq -r --arg j "$job" '[.data.activeTargets[] | select(.labels.job==$j and .health!="up") | .lastError] | join("; ")' 2>/dev/null || true)"
      record FAIL "standalone Prometheus scrapes ${job} with Bearer auth" "total=${tot} non-up=${bad} ${err_msg}"
    fi
  done
else
  record SKIP "standalone Prometheus Bearer scrape health" "no Ready prometheus Pod in ${NS}"
fi

results "CASE 40 — Operator HTTP endpoint authn/authz, audience isolation, loopback guard, and metrics RBAC"
