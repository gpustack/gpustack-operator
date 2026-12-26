#!/usr/bin/env bash
#
# CASE 40 — Resource-pool accelerators and required accelerator IDs on one node: ordinary Pods never
#           take an idle pool card, pool Pods never take another card, and a Pod whose required card
#           is busy stays Pending
#           (MUTATING, self-cleaning; AUTO-SKIPS when Mock Device Manager is not active)
#
#   case-40.sh [NS]
#
# Prerequisites: nodes=1; gpu=nvidia; cluster=any; inputs=E2E_C40_TIMEOUT,E2E_MOCK_IMAGE
# Goal:        Verify the accelerator claim end to end, on a node of three cards whose third card is
#              assigned to a pool through the Devices annotation accelerator.pools:
#                1. two ordinary Pods run on the ordinary cards, and a third stays Pending with only
#                   the pool card idle;
#                2. a Pod claiming the pool runs on the pool card;
#                3. a second one stays Pending while that card is busy, also once an ordinary card is
#                   idle, and runs on the pool card when it frees;
#                4. an ordinary Pod outside Kueue is refused the idle pool card and records none;
#                5. two shared Pods claiming the pool share the pool card;
#                6. outside Kueue, three shared Pods requiring the pool card share it and ordinary
#                   Pods get no share of it; once its ten shares are taken an eleventh Pod stays
#                   Pending with no share free on the node, also while an owner is terminating, and
#                   runs on the card when that owner has ended; with an ordinary card idle it is
#                   refused instead, and a new Pod runs on the card once a share is free;
#                7. with a second mock node whose cards are all free, ordinary exclusive and one-share
#                   Pods run there and not on the node whose only free card belongs to the pool
#                   (SKIPS on one mock node);
#                8. a deleted Devices object is created again with its pool record, no ordinary Pod
#                   gets the pool card meanwhile, a pool Pod still does, and removing the record
#                   releases the card;
#                9. without any pool, a Pod requiring a busy card stays Pending with others idle, and
#                   runs on that card when it frees.
# Environment: Any Kind/k3s cluster running GPUStack Operator with Mock Device Manager enabled
#              (deviceManager.mock.enabled=true) and serving nvidia. AUTO-SKIPS cleanly with a SKIP
#              row and exit 0 when it is not active.
# Inputs:      MOCKED three-card H100 node via ConfigMap hot-reload; REAL Kueue Workloads, kubelet
#              device-plugin calls and CPU Pods in an isolated e2e-c40-<ts> namespace.
# Expected:    Every row PASS.
# Cleanup:     EXIT trap deletes the namespace, restores the Devices annotation and restores the mock
#              ConfigMap.
set -uo pipefail

CASES_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=/dev/null
. "${CASES_DIR}/_rows-lib.sh"
# shellcheck source=/dev/null
. "${CASES_DIR}/_mock-dm-lib.sh"

# shellcheck disable=SC2034 # Read by _rows-lib.sh.
CASE_ID=40
NS="${1:-gpustack-system}"
IMAGE="${E2E_MOCK_IMAGE:-alpine}"
BOUND="${E2E_C40_TIMEOUT:-150}"
# Two of the 30 s Retry periods: long enough for a wrong placement to show.
HOLD=70
TEST_NS="e2e-c40-$(date +%s)-$$"
ALLOCATED="device.gpustack.ai/accelerator.allocated"
POOLS="device.gpustack.ai/accelerator.pools"
POOL="device.gpustack.ai/accelerator.pool"
REQUIRED="device.gpustack.ai/accelerator.required-id"

if ! mock_dm_detect_env "$NS" || ! mock_dm_manufacturer_allowed nvidia; then
  record SKIP "resource-pool accelerators and required IDs" "mock device-manager serving nvidia is not active"
  print_rows
  exit 0
fi

NODE="$MOCK_DM_PRIMARY_NODE"
OTHER_NODE="${MOCK_DM_NODES[1]:-}"
CM_FILE="$(mktemp)"
CM_SAVED=0
ORIG_POOLS=""

# set_pools <json or ""> writes or removes the pool record, retrying while the API is unavailable. It
# writes v1alpha1, which older operator builds accept as well.
set_pools() {
  local value="${POOLS}-" _
  [[ -n "$1" ]] && value="${POOLS}=$1"
  for _ in 1 2 3 4 5; do
    kubectl annotate devices.v1alpha1.worker.gpustack.ai "$NODE" "$value" --overwrite >/dev/null && return 0
    sleep 3
  done
  return 1
}

# shellcheck disable=SC2317 # Invoked via EXIT trap.
cleanup() {
  kubectl -n "$TEST_NS" delete pods --all --force --grace-period=0 --ignore-not-found >/dev/null 2>&1 || true
  kubectl delete namespace "$TEST_NS" --ignore-not-found --wait=false >/dev/null 2>&1 || true
  if [[ "$CM_SAVED" -eq 1 ]]; then
    set_pools "$ORIG_POOLS" || true
    mock_dm_restore_cm "$NS" "$MOCK_DM_CM" "$CM_FILE" || true
  fi
  rm -f "$CM_FILE"
}
trap cleanup EXIT

if ! mock_dm_snapshot_cm "$NS" "$MOCK_DM_CM" "$CM_FILE"; then
  echo "[case-40] FATAL: cannot snapshot ConfigMap ${NS}/${MOCK_DM_CM}" >&2
  exit 1
fi
ORIG_POOLS="$(kubectl get devices.worker.gpustack.ai "$NODE" -o json 2>/dev/null \
  | jq -r --arg k "$POOLS" '.metadata.annotations[$k] // ""')"
CM_SAVED=1

mock_dm_apply_spec "$NS" "$MOCK_DM_CM" "$MOCK_DM_KEY" "$(
  printf 'default:\n  groups: []\nnodes:\n'
  for n in "$NODE" ${OTHER_NODE:+"$OTHER_NODE"}; do
    printf '  "%s":\n    preset: nvidia-h100\n    count: 3\n' "$n"
  done
)"
[[ -z "$OTHER_NODE" ]] || mock_dm_wait_node_allocatable "$OTHER_NODE" '."nvidia.com/gpu" == "3"' "$BOUND"
mock_dm_wait_devices "$NS" "$NODE" '([.spec.groups[] | select(.manufacturer == "nvidia") | .accelerators[]] | length) == 3' "$BOUND"
mock_dm_wait_node_allocatable "$NODE" '."nvidia.com/gpu" == "3"' "$BOUND"

CARDS=()
while IFS= read -r id; do CARDS+=("$id"); done < <(kubectl get devices.worker.gpustack.ai "$NODE" -o json \
  | jq -r '.spec.groups[] | select(.manufacturer == "nvidia") | .accelerators[].id')
GROUP="$(kubectl get devices.worker.gpustack.ai "$NODE" -o json | jq -r '[.spec.groups[] | select(.manufacturer == "nvidia") | .id][0]')"
POOL_CARD="${CARDS[2]:-}"
ARCH="$(kubectl get node "$NODE" -o jsonpath='{.metadata.labels.kubernetes\.io/arch}')"

kubectl create namespace "$TEST_NS" >/dev/null
LQ=""
for _ in $(seq 1 40); do
  # Matched on the group alone: a node without accelerator PCI devices is labelled not acceleratable,
  # which discover_node_pool takes for no pool.
  LQ="$(kubectl get instancetypes.worker.gpustack.ai -o json 2>/dev/null | jq -r --arg g "-${GROUP}" --arg arch "$ARCH" '
    [.items[] | select(.spec.acceleratable and ((.spec.acceleratorGroup // "") | endswith($g))
      and .metadata.labels["kubernetes.io/arch"] == $arch) | .status.entrance // empty][0] // ""')"
  [[ -n "$LQ" ]] && kubectl -n "$TEST_NS" get localqueue.kueue.x-k8s.io "$LQ" >/dev/null 2>&1 && break
  sleep 3
done
if [[ "${#CARDS[@]}" -ne 3 || -z "$LQ" ]]; then
  record FAIL "three mock cards behind a LocalQueue" "cards=${#CARDS[@]} localQueue=${LQ:-none}"
  results
  exit 1
fi

# submit <name> <queue or ""> <resource> [annotation=value ...] pins the Pod to NODE, or to no node
# with ANY_NODE=any. Its process ignores SIGTERM, so GRACE=<seconds> is how long it stays terminating.
submit() {
  local name="$1" queue="$2" resource="$3" annotations='{}' kv
  shift 3
  for kv in "$@"; do
    annotations="$(jq -c --arg k "${kv%%=*}" --arg v "${kv#*=}" '. + {($k): $v}' <<<"$annotations")"
  done
  jq -cn --arg name "$name" --arg ns "$TEST_NS" --arg q "$queue" --arg res "$resource" \
    --arg node "${ANY_NODE:-$NODE}" --argjson grace "${GRACE:-0}" --arg img "$IMAGE" --argjson ann "$annotations" '{
      apiVersion: "v1", kind: "Pod",
      metadata: {name: $name, namespace: $ns, annotations: $ann,
        labels: (if $q == "" then {} else {"kueue.x-k8s.io/queue-name": $q} end)},
      spec: {restartPolicy: "Never", terminationGracePeriodSeconds: $grace,
        nodeSelector: (if $node == "any" then {} else {"kubernetes.io/hostname": $node} end),
        containers: [{name: "main", image: $img, command: ["sleep", "86400"],
          resources: {limits: {($res): "1"}, requests: {($res): "1"}}}]}}' | kubectl apply -f - >/dev/null
}
remove() { kubectl -n "$TEST_NS" delete pod "$@" --wait=true >/dev/null; }
phase() { kubectl -n "$TEST_NS" get pod "$1" -o jsonpath='{.status.phase}' 2>/dev/null; }
node_of() { kubectl -n "$TEST_NS" get pod "$1" -o jsonpath='{.spec.nodeName}' 2>/dev/null; }
card() {
  kubectl -n "$TEST_NS" get pod "$1" -o json 2>/dev/null \
    | jq -r --arg k "$ALLOCATED" '(.metadata.annotations[$k] // "{}") | fromjson | [.[].devices.groups[].accelerators[].id] | join(",")'
}
runs() {
  local i
  for ((i = 0; i < BOUND; i += 2)); do
    [[ "$(phase "$1")" == "Running" ]] && return 0
    sleep 2
  done
  return 1
}
# holds <name> <seconds> reports whether the Pod stays Pending and unbound for the whole window.
holds() {
  local i
  for ((i = 0; i < $2; i += 5)); do
    [[ "$(kubectl -n "$TEST_NS" get pod "$1" -o jsonpath='{.status.phase}/{.spec.nodeName}' 2>/dev/null)" == "Pending/" ]] || return 1
    sleep 5
  done
}
verdict() {
  kubectl -n "$TEST_NS" get workloads.kueue.x-k8s.io -o json 2>/dev/null | jq -r --arg p "$1" '
    [.items[] | select(any(.metadata.ownerReferences[]?; .name == $p))
      | (.status.conditions[]? | select(.type == "QuotaReserved" or .type == "Evicted") | "\(.type)=\(.status)/\(.reason): \(.message)")] | join(" | ")' | cut -c1-420
}
# check <condition exit status> <row> <detail>
check() { if [[ "$1" -eq 0 ]]; then record PASS "$2" "$3"; else record FAIL "$2" "$3"; fi; }

EX="nvidia.com/gpu"
if ! set_pools "$(jq -cn --arg id "$POOL_CARD" '{($id): "case-40"}')"; then
  record FAIL "pool record written on Devices" "${NODE}"
  results
  exit 1
fi

submit o1 "$LQ" "$EX"
submit o2 "$LQ" "$EX"
runs o1 && runs o2 && [[ "$(card o1)" != *"$POOL_CARD"* && "$(card o2)" != *"$POOL_CARD"* ]]
check $? "ordinary Pods run on the ordinary cards" "o1=$(card o1) o2=$(card o2)"

submit o3 "$LQ" "$EX"
holds o3 "$HOLD"
check $? "ordinary Pod stays Pending with only the pool card idle" "phase=$(phase o3); $(verdict o3)"

if [[ -n "$OTHER_NODE" ]]; then
  # NODE has one free card, the pool's, so placement by summed capacity prefers it for both.
  ANY_NODE=any submit m1 "$LQ" "$EX"
  runs m1 && [[ "$(node_of m1)" == "$OTHER_NODE" ]]
  check $? "ordinary exclusive Pod skips the node with only a pool card free" "node=$(node_of m1); $(verdict m1)"
  ANY_NODE=any submit m2 "$LQ" "${EX}.shared"
  runs m2 && [[ "$(node_of m2)" == "$OTHER_NODE" ]]
  check $? "ordinary one-share Pod skips the node with only a pool card free" "node=$(node_of m2); $(verdict m2)"
  remove m1 m2
else
  record SKIP "ordinary Pods skip a node with only a pool card free" "one mock node"
fi

submit p1 "$LQ" "$EX" "${POOL}=case-40" "${REQUIRED}=${POOL_CARD}"
runs p1 && [[ "$(card p1)" == "$POOL_CARD" ]]
check $? "pool Pod runs on the pool card" "p1=$(card p1)"

submit p2 "$LQ" "$EX" "${POOL}=case-40" "${REQUIRED}=${POOL_CARD}"
remove o1
runs o3
remove o2
holds p2 "$HOLD"
check $? "pool Pod stays Pending while its card is busy and an ordinary card is idle" "phase=$(phase p2); $(verdict p2)"

remove p1
runs p2 && [[ "$(card p2)" == "$POOL_CARD" ]]
check $? "pool Pod runs on the pool card once it frees" "p2=$(card p2)"

submit o4 "$LQ" "$EX"
runs o4
remove p2
submit raw "" "$EX"
for ((i = 0; i < BOUND; i += 2)); do [[ "$(phase raw)" == "Failed" ]] && break; sleep 2; done
refused_without_card() { [[ "$(phase "$1")" == "Failed" && -z "$(card "$1")" ]]; }
refused_without_card raw
check $? "ordinary Pod outside Kueue is refused the idle pool card" \
  "phase=$(phase raw) reason=$(kubectl -n "$TEST_NS" get pod raw -o jsonpath='{.status.reason}: {.status.message}' | cut -c1-300)"
remove raw

submit s1 "$LQ" "${EX}.shared" "${POOL}=case-40"
submit s2 "$LQ" "${EX}.shared" "${POOL}=case-40"
runs s1 && runs s2 && [[ "$(card s1)" == "$POOL_CARD" && "$(card s2)" == "$POOL_CARD" ]]
check $? "shared pool Pods share the pool card" "s1=$(card s1) s2=$(card s2)"
remove s1 s2

# The ordinary cards are busy, so the only shares on the node are the ten of the pool card. These Pods
# stay outside Kueue, as those of a namespace it does not manage do.
submit_raw() { submit "$1" "" "${EX}.shared" "${POOL}=case-40" "${REQUIRED}=${POOL_CARD}"; }
# on_pool_card <name ...> reports whether every named Pod runs on the pool card.
on_pool_card() {
  local name
  for name in "$@"; do runs "$name" && [[ "$(card "$name")" == "$POOL_CARD" ]] || return 1; done
}
ends_failed() {
  local i
  for ((i = 0; i < BOUND; i += 2)); do [[ "$(phase "$1")" == "Failed" ]] && return 0; sleep 2; done
  return 1
}
# never_runs <name> <seconds> passes for a Pod left Pending and for one refused: kubelet does the latter
# until the node reports that the card's whole-card token is gone.
never_runs() {
  local i
  for ((i = 0; i < $2; i += 2)); do [[ "$(phase "$1")" == "Running" ]] && return 1; sleep 2; done
}
message() { kubectl -n "$TEST_NS" get pod "$1" -o json 2>/dev/null \
  | jq -r '[.status.reason, .status.message, (.status.conditions[]? | select(.type == "PodScheduled") | .message)]
      | map(select(. != null)) | join(": ")' | cut -c1-300; }

for i in 1 2 3; do submit_raw "t${i}"; done
on_pool_card t1 t2 t3
check $? "three shared Pods outside Kueue share the required pool card" "t1=$(card t1) t2=$(card t2) t3=$(card t3)"
submit raw-shared "" "${EX}.shared"
ends_failed raw-shared && refused_without_card raw-shared
check $? "ordinary shared Pod is refused a pool card with free shares" "phase=$(phase raw-shared) $(message raw-shared)"
submit raw-whole "" "$EX"
never_runs raw-whole 20 && [[ -z "$(card raw-whole)" ]]
check $? "ordinary exclusive Pod gets no pool card that is shared" "phase=$(phase raw-whole) $(message raw-whole)"
remove raw-shared raw-whole

for i in 4 5 6 7 8 9; do submit_raw "t${i}"; done
GRACE=25 submit_raw t10
on_pool_card t1 t2 t3 t4 t5 t6 t7 t8 t9 t10
check $? "ten shared Pods share the pool card" "t10=$(card t10)"
submit_raw t11
holds t11 20
check $? "eleventh shared Pod stays Pending with no share left on the node" "phase=$(phase t11) $(message t11)"

kubectl -n "$TEST_NS" delete pod t10 --wait=false >/dev/null
WAITED=0
EARLY=""
for ((i = 0; i < BOUND; i++)); do
  # The waiting Pod is read first: placed then with the owner still running now is a share given twice.
  STATE="$(kubectl -n "$TEST_NS" get pod t11 -o jsonpath='{.status.phase}/{.spec.nodeName}')"
  [[ "$(phase t10)" == "Running" ]] || break
  if [[ "$STATE" == "Pending/" ]]; then WAITED=$((WAITED + 1)); else EARLY="$STATE"; fi
  sleep 1
done
[[ "$WAITED" -gt 0 && -z "$EARLY" ]] && on_pool_card t11
check $? "it waits for a terminating owner and then runs on the pool card" "waited=${WAITED} early=${EARLY:-none} t11=$(card t11)"

# With an ordinary card idle the node has shares left, so the scheduler places the Pod there and only
# the device plugin can tell that none of them is of the required card.
remove o4
submit_raw t12
ends_failed t12 && refused_without_card t12
check $? "with an ordinary card idle a Pod beyond the ten shares is refused" "phase=$(phase t12) $(message t12)"
remove t1 t12
submit_raw t13
on_pool_card t13
check $? "a new Pod runs on the pool card once a share is free" "t13=$(card t13)"
kubectl -n "$TEST_NS" delete pod t2 t3 t4 t5 t6 t7 t8 t9 t11 t13 --wait=true >/dev/null

# The ordinary cards are busy, so the pool card is the only one a request can get.
submit o5 "$LQ" "$EX"
runs o5
LAST_KNOWN="device.gpustack.ai/accelerator.pools-last-known"
last_known() { kubectl get node "$NODE" -o json 2>/dev/null | jq -r --arg k "$LAST_KNOWN" '.metadata.annotations[$k] // ""'; }
for ((i = 0; i < 30; i += 2)); do [[ "$(last_known)" == *"$POOL_CARD"* ]] && break; sleep 2; done
OLD_UID="$(kubectl get devices.v1alpha1.worker.gpustack.ai "$NODE" -o jsonpath='{.metadata.uid}')"
kubectl delete devices.v1alpha1.worker.gpustack.ai "$NODE" --wait=true >/dev/null
# The device manager creates it again on its next detection, which a restart brings forward.
kubectl -n "$NS" delete pod -l app.kubernetes.io/component=device-manager,gpustack.ai/manufacturer=mock \
  --field-selector "spec.nodeName=${NODE}" --wait=false >/dev/null
submit g1 "$LQ" "$EX"
RAW=0
NEW_UID=""
for ((i = 0; i < BOUND; i += 2)); do
  RAW=$((RAW + 1))
  submit "g-raw-${RAW}" "" "$EX"
  NEW_UID="$(kubectl get devices.v1alpha1.worker.gpustack.ai "$NODE" -o jsonpath='{.metadata.uid}' 2>/dev/null)"
  [[ -n "$NEW_UID" && "$NEW_UID" != "$OLD_UID" ]] && break
  sleep 2
done
for _ in 1 2 3 4 5; do
  RAW=$((RAW + 1))
  submit "g-raw-${RAW}" "" "$EX"
  sleep 2
done
GAP_CARDS="$(for ((i = 1; i <= RAW; i++)); do card "g-raw-${i}"; done; card g1)"
recreated_without_loss() { [[ -n "$NEW_UID" && "$NEW_UID" != "$OLD_UID" && "$GAP_CARDS" != *"$POOL_CARD"* ]]; }
recreated_without_loss
check $? "ordinary Pods get no pool card while Devices is created again" "asked=$((RAW + 1)) cards=${GAP_CARDS//$'\n'/,}"
record_now() { kubectl get devices.v1alpha1.worker.gpustack.ai "$NODE" -o json | jq -r --arg k "$POOLS" '.metadata.annotations[$k] // ""'; }
record_now | grep -qF "$POOL_CARD"
check $? "Devices is created again with its pool record" "record=$(record_now)"
submit g2 "$LQ" "$EX" "${POOL}=case-40" "${REQUIRED}=${POOL_CARD}"
runs g2 && [[ "$(card g2)" == "$POOL_CARD" ]]
check $? "pool Pod still runs on the pool card" "g2=$(card g2)"
remove g2
set_pools ""
runs g1 && [[ "$(card g1)" == "$POOL_CARD" && -z "$(last_known)" ]]
check $? "removing the record releases the card and its copy on the Node" "g1=$(card g1) copy=$(last_known)"
remove g1 o5
kubectl -n "$TEST_NS" delete pod --field-selector status.phase=Failed --wait=true >/dev/null

HELD_CARD="$(card o3)"
submit r1 "$LQ" "$EX" "${REQUIRED}=${HELD_CARD}"
holds r1 "$HOLD"
check $? "Pod requiring a busy card stays Pending with other cards idle" "phase=$(phase r1); $(verdict r1)"
remove o3
runs r1 && [[ "$(card r1)" == "$HELD_CARD" ]]
check $? "Pod requiring a card runs on it once it frees" "r1=$(card r1) want=${HELD_CARD}"

results
