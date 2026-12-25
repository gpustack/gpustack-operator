#!/usr/bin/env bash
#
# CASE 39 — Disaggregated tokenization: the Tokenize role admission matrix (TS / TPD / TEPD),
#           the live non-accelerator controller render, router selector hygiene, scaler
#           coexistence, bounded retirement, and the live GPU placeholder gate
#   (MUTATING, self-cleaning: server-side dry-runs plus short-lived live deployments and a
#    ModelDeploymentScaler, and an optional CPU-vendor NodeFeature fixture; all restored or
#    removed by the EXIT trap)
#
#   case-39.sh <NS>
#
# Prerequisites: nodes=1; gpu=none; cluster=any; inputs=E2E_SYSTEM_NS,E2E_MD_INSTANCE_TYPE,E2E_MD_ACCELERATOR_TYPE,E2E_MD_IMAGE,E2E_C39_VENDOR,E2E_C39_SETTLE,E2E_C39_PODS,E2E_C39_ROUTER,E2E_C39_SCALE,E2E_C39_TAKEOVER_IMAGE,E2E_C39_VLLM_IMAGE,E2E_C39_GPU_FREE
# Goal:        Verify the disaggregated-tokenization contract of the Tokenize role kind:
#                1. Admission accepts the shapes that exist (TS behind llm-d-router,
#                   vllm-router, and sgl-router, proving no router-name allowlist; TPD; TEPD
#                   beside encoder stages on a CPU-vendor platform; take-over Tokenize under
#                   SGLang; an independent Tokenize TCP port beside the serving port;
#                   pre-release engineVersion parity on one release line) and refuses the
#                   shapes that do not (standalone Tokenize, no router, a second Tokenize,
#                   accelerator demand, multi-Pod replicas, pause, managed SGLang Tokenize,
#                   engineVersions across release lines, TLS under a managed router, and a
#                   ModelDeploymentScaler naming Tokenize).
#                2. On a live CPU-only controller: Tokenize Pods carry the tokenize role-kind
#                   label, no Kueue queue or router-candidate marker, and a soft Tokenize ->
#                   Router hostname preference at weight 50; the router Deployment carries the
#                   reciprocal preference; the front Service targets the server role and never
#                   Tokenize; a per-role Tokenize Service fronts its own port; vllm-router
#                   selects the server kind and llm-d-router wires the token producer, forwards
#                   prompt token ids, and excludes Tokenize from its endpoint selector; status
#                   orders Tokenize first in roleSummary; scaling Tokenize 2 -> 1 retires
#                   cleanly to one Pod.
#                3. The live GPU TEPD/TPD leg is a documented gate, not a silent pass: it
#                   reports the exact inputs a GPU cluster must supply and SKIPs otherwise.
# Environment: Any cluster with a materialized scheduling chain (run case-1 first) and the
#              ModelDeployment / ModelDeploymentScaler CRDs; jq on PATH. No GPU and no
#              entrance LocalQueue are needed: every live role is CPU-only and take-over, so
#              nothing enters Kueue. TEPD encoder rows use a real AcceleratorType when one
#              reports the target platform and otherwise inject a temporary CPU-vendor
#              NodeFeature + awareness setting, AUTO-SKIPPING if NFD declines the override.
#              Live rows AUTO-SKIP when the take-over image cannot be pulled. The GPU leg
#              AUTO-SKIPS without 3+ free nvidia.com/gpu or E2E_C39_VLLM_IMAGE.
# Inputs:      REAL: CRD schema, validating webhooks, the live controller's rendered
#              Deployments, Services, ConfigMaps, Pods and status, and the scaler webhook.
#              MOCKED (only when no platform AcceleratorType exists): one NodeFeature
#              cpu-model.vendor_id label and the instance-type-aware-cpu-manufacturer setting,
#              both restored by the EXIT trap. Take-over roles run a stock busybox HTTP
#              server standing in for the engine, so no engine image is needed outside the
#              gated GPU leg.
# Expected:    Every accept-row is admitted by schema and webhook, every refuse-row is refused
#              naming its rule, the live CPU render shows the role-kind hygiene, preferences,
#              Services, router wiring and status order above, and scale-down converges to one
#              Tokenize Pod; gated rows report SKIP with their reason rather than a false PASS.
# Cleanup:     EXIT trap deletes the ModelDeploymentScaler and every ModelDeployment created
#              here (their Services, Router objects and Pods are garbage-collected with them),
#              releases the finalizers of any Pods left behind, forces out Kueue Workloads the
#              deployments held, and tears down the CPU-vendor fixture if it was injected.
#              Idempotent, runs on pass and fail, safe to re-run.
set -uo pipefail

CASE_ID=39
export CASE_ID
CASE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# shellcheck source=/dev/null
. "${CASE_DIR}/_rows-lib.sh"
# shellcheck source=/dev/null
. "${CASE_DIR}/_md-lib.sh"
# shellcheck source=/dev/null
. "${CASE_DIR}/_epd-lib.sh"

NS="${1:-}"
if [ -z "$NS" ]; then
  echo "usage: case-39.sh <NS>" >&2
  exit 2
fi

command -v jq >/dev/null 2>&1 || { echo "[case-39] jq is required." >&2; exit 2; }

SYSTEM_NS="${E2E_SYSTEM_NS:-gpustack-system}"
IMAGE="${E2E_MD_IMAGE:-registry.k8s.io/pause:3.10}"
TAKEOVER_IMAGE="${E2E_C39_TAKEOVER_IMAGE:-docker.io/library/busybox:1.36}"
CPU_IMAGE="vllm/vllm-openai-cpu:v0.30.0"
IT="${E2E_MD_ACCELERATOR_TYPE:-${E2E_MD_INSTANCE_TYPE:-}}"

if [ -n "${E2E_C39_VENDOR:-}" ]; then
  VENDOR="$E2E_C39_VENDOR"
else
  VENDOR="Ascend"
  for candidate_vendor in NVIDIA AMD Ascend; do
    if [ -n "$(md_usable_type_for "$(printf '%s' "$candidate_vendor" | tr '[:upper:]' '[:lower:]')" 2>/dev/null || true)" ]; then
      VENDOR="$candidate_vendor"
      break
    fi
  done
fi
PLATFORM="$(printf '%s' "$VENDOR" | tr '[:upper:]' '[:lower:]')"
SETTLE_ROUNDS="${E2E_C39_SETTLE:-60}"
PODS_BOUND="${E2E_C39_PODS:-120}"
ROUTER_BOUND="${E2E_C39_ROUTER:-120}"
SCALE_BOUND="${E2E_C39_SCALE:-360}"
VLLM_IMAGE="${E2E_C39_VLLM_IMAGE:-}"
GPU_FREE_WANT="${E2E_C39_GPU_FREE:-3}"

MD_RES="modeldeployments.v1alpha1.worker.gpustack.ai"
SCALER_RES="modeldeploymentscalers.v1alpha1.worker.gpustack.ai"

MD_PROBE="e2e-c39-probe"
NF="e2e-c39-cpu-vendor"
SFX="$(set +o pipefail; LC_ALL=C tr -dc 'a-z0-9' </dev/urandom 2>/dev/null | head -c 5)"
[ -n "$SFX" ] || SFX="$$$(date +%s)"
MD_TARGET="e2e-c39-target-${SFX}"
MD_TS_VLLM="e2e-c39-ts-vllm-${SFX}"
MD_TS_LLMD="e2e-c39-ts-llmd-${SFX}"
SCALER_NAME="e2e-c39-scaler-${SFX}"

VLLM_VER_LINE="$(md_engine_version_line vLLM "$IMAGE")"
SGLANG_VER_LINE="$(md_engine_version_line SGLang "$IMAGE")"

PICKER_YAML_OK=yes
python3 -c 'import yaml' >/dev/null 2>&1 || PICKER_YAML_OK=no

# The two HTTP commands the take-over roles run. httpd serves /health responses on each role's
# declared port so router health probes pass on both vllm-router and llm-d-router.
T_COMMAND='touch /tmp/health && exec httpd -f -p 8081 -h /tmp'
S_COMMAND='touch /tmp/health && exec httpd -f -p 8000 -h /tmp'

MD_TARGET_MANIFEST="$(cat <<YAML
apiVersion: worker.gpustack.ai/v1alpha1
kind: ModelDeployment
metadata:
  name: ${MD_TARGET}
  namespace: ${NS}
spec:
  engine:
    name: vLLM
    image: ${IMAGE}${VLLM_VER_LINE:+
${VLLM_VER_LINE}}
  model:
    name: Qwen/Qwen2.5-0.5B-Instruct
  router:
    name: vllm-router
  roles:
  - name: tokenize
    kind: Tokenize
    replicas: 1
    image: ${IMAGE}
  - name: server
    kind: Server
    replicas: 1
    image: ${IMAGE}
YAML
)"

cleanup() {
  local md pod
  kubectl -n "$NS" delete "$SCALER_RES" "$SCALER_NAME" \
    --ignore-not-found --wait=false >/dev/null 2>&1 || true
  for md in "$MD_TARGET" "$MD_TS_VLLM" "$MD_TS_LLMD"; do
    kubectl -n "$NS" delete "$MD_RES" "$md" \
      --ignore-not-found --wait=false >/dev/null 2>&1 || true
    md_force_release "$NS" "$md" >/dev/null 2>&1 || true
  done
  for md in "$MD_TARGET" "$MD_TS_VLLM" "$MD_TS_LLMD"; do
    for pod in $(kubectl -n "$NS" get pods \
        -l "app.kubernetes.io/instance=${md}" \
        -o jsonpath='{.items[*].metadata.name}' 2>/dev/null); do
      kubectl -n "$NS" patch pod "$pod" --type=merge \
        -p '{"metadata":{"finalizers":null}}' >/dev/null 2>&1 || true
    done
  done
  epd_teardown_cpu_vendor_fixture "$NS" "$NF" "$SETTLE_ROUNDS" "$SYSTEM_NS" || true
  return 0
}
trap cleanup EXIT

if [ -z "$IT" ]; then
  IT="$(md_usable_instance_type)"
fi
if [ -z "$IT" ]; then
  echo "[case-39] no InstanceType in the cluster; run case-1 first" >&2
  exit 2
fi

# ---------------------------------------------------------------- the manifest and row helpers

# t_manifest prints a ModelDeployment manifest whose roles block is supplied whole. An empty
# router renders no router block, and an empty version line renders no spec.engine.version.
t_manifest() { # <name> <router|''> <engine> <image> <verline> <roles>
  local router_block=""
  if [ -n "$2" ]; then
    router_block="$(printf '  router:\n    name: %s\n' "$2")"
  fi
  cat <<YAML
apiVersion: worker.gpustack.ai/v1alpha1
kind: ModelDeployment
metadata:
  name: ${1}
  namespace: ${NS}
spec:
  engine:
    name: ${3}
    image: ${4}${5:+
${5}}
  model:
    name: Qwen/Qwen2.5-0.5B-Instruct
${router_block}
  roles:
${6}
YAML
}

# t_accept / t_refuse turn one server-side dry run into a row. The manifest arrives as an
# argument; md_dryrun_refuses requires the refusal to carry every fragment given after the
# first, so a row fails when the manifest tripped some other rule than the one named.
t_accept() { # <check> <manifest>
  local text rc=0
  text="$(md_dryrun_accepts < <(printf '%s\n' "$2"))" || rc=1
  if [ "$rc" -eq 0 ]; then
    record PASS "$1" "$text"
  else
    record FAIL "$1" "$text"
  fi
}

t_refuse() { # <check> <manifest> <want> [fragment...]
  local check="$1" manifest="$2" want="$3" text rc=0
  shift 3
  text="$(md_dryrun_refuses "$want" "$@" < <(printf '%s\n' "$manifest"))" || rc=1
  if [ "$rc" -eq 0 ]; then
    record PASS "$check" "$text"
  else
    record FAIL "$check" "$text"
  fi
}

# t_wait_role_pods polls a role's Pods until WANT of them exist, or an image pull fails, or the
# bound is spent. It prints "<created> <pull>", and returns 0 when created, 2 on a pull failure
# (an environment answer, not a verdict about the operator), 1 on the bound.
t_wait_role_pods() { # <md> <component> <want> <bound>
  local md="$1" comp="$2" want="$3" bound="$4"
  local deadline=$((SECONDS + bound)) created=0 pull=""
  while [ "$SECONDS" -lt "$deadline" ]; do
    created="$(kubectl -n "$NS" get pods \
      -l "app.kubernetes.io/instance=${md},app.kubernetes.io/component=${comp}" \
      -o jsonpath='{.items[*].metadata.name}' 2>/dev/null | wc -w | tr -d ' ')"
    pull="$(kubectl -n "$NS" get pods \
      -l "app.kubernetes.io/instance=${md},app.kubernetes.io/component=${comp}" \
      -o jsonpath='{range .items[*]}{.status.containerStatuses[*].state.waiting.reason}{" "}{end}' \
      2>/dev/null)"
    case "$pull" in
      *ImagePullBackOff* | *ErrImagePull*) printf '0 1\n'; return 2 ;;
    esac
    if [ "${created:-0}" -ge "$want" ]; then
      printf '%s 0\n' "$created"
      return 0
    fi
    sleep 3
  done
  printf '%s 0\n' "${created:-0}"
  return 1
}

# t_role_pods_json prints a role's Pods as JSON.
t_role_pods_json() { # <md> <component>
  kubectl -n "$NS" get pods \
    -l "app.kubernetes.io/instance=${1},app.kubernetes.io/component=${2}" \
    -o json 2>/dev/null
}

# t_wait_role_summary polls status.roleSummary until it matches the wanted letter order.
t_wait_role_summary() { # <md> <regex> <rounds>
  local md="$1" regex="$2" rounds="$3" rs=""
  for _ in $(seq 1 "$rounds"); do
    rs="$(kubectl -n "$NS" get "$MD_RES" "$md" -o jsonpath='{.status.roleSummary}' 2>/dev/null)"
    printf '%s' "$rs" | command grep -Eq "$regex" && return 0
    sleep 5
  done
  return 1
}

# t_wait_router_configmap polls for the router ConfigMap a routed deployment renders.
t_wait_router_configmap() { # <md> <rounds>
  local md="$1" rounds="$2"
  for _ in $(seq 1 "$rounds"); do
    [ -n "$(kubectl -n "$NS" get configmap "${md}-router" \
      -o jsonpath='{.data.epp\.yaml}' 2>/dev/null)" ] && return 0
    sleep 3
  done
  return 1
}

# t_router_args prints every container's command and arguments of a router Deployment, joined
# with spaces, so selector flags and their values can be matched as one string.
t_router_args() { # <md>
  kubectl -n "$NS" get deploy "${1}-router" -o json 2>/dev/null | jq -r \
    '[.spec.template.spec.containers[]? | ((.command // []) + (.args // []))[]] | join(" ")' \
    2>/dev/null
}

# =================================================================================================
# PHASE 1: the live validation target every scaler row reads, created first so the scaler
# webhooks can answer against a stored object. Its roles are managed, so a scaler bounds entry
# for the server is judged on its own merits and a Tokenize entry is judged on the kind alone.
# =================================================================================================

if kubectl apply -f - >/dev/null 2>&1 <<YAML
${MD_TARGET_MANIFEST}
YAML
then
  record PASS "the scaler target deployment with a managed Tokenize role is stored" \
    "${MD_TARGET}"
else
  record FAIL "the scaler target deployment with a managed Tokenize role is stored" \
    "apply of the TS target was refused"
fi

# =================================================================================================
# PHASE 2: the admission matrix — every accept and every refusal, judged server-side
# =================================================================================================

T_CPU="  - name: tokenize
    kind: Tokenize
    replicas: 1
    image: ${IMAGE}"
S_CPU="  - name: server
    kind: Server
    replicas: 1
    image: ${IMAGE}"
T_TAKEOVER="  - name: tokenize
    kind: Tokenize
    replicas: 1
    image: ${TAKEOVER_IMAGE}
    command: [\"/bin/sh\", \"-c\", \"${T_COMMAND}\"]"
T_PORTED="  - name: tokenize
    kind: Tokenize
    replicas: 1
    image: ${TAKEOVER_IMAGE}
    command: [\"/bin/sh\", \"-c\", \"${T_COMMAND}\"]
    ports:
      - port: 8081"
T_CUSTOM_VERSIONED="  - name: tokenize
    kind: Tokenize
    replicas: 1
    image: ${CPU_IMAGE}
    engineVersion: \"0.30.0\""
S_VERSIONED="  - name: server
    kind: Server
    replicas: 1
    image: ${IMAGE}
    engineVersion: \"0.30.0rc1\""
S_OTHERLINE="  - name: server
    kind: Server
    replicas: 1
    image: ${IMAGE}
    engineVersion: \"0.34.0\""

# Accepts: the shapes that exist. Tokenize sits FIRST in every roles block, so acceptance is
# never an accident of position.
t_accept "TS with Tokenize first behind llm-d-router is accepted" \
  "$(t_manifest "$MD_PROBE" llm-d-router vLLM "$IMAGE" "$VLLM_VER_LINE" "${T_CPU}
${S_CPU}")"

t_accept "TS with Tokenize first behind vllm-router is accepted" \
  "$(t_manifest "$MD_PROBE" vllm-router vLLM "$IMAGE" "$VLLM_VER_LINE" "${T_CPU}
${S_CPU}")"

t_accept "TS with take-over Tokenize behind sgl-router is accepted" \
  "$(t_manifest "$MD_PROBE" sgl-router SGLang "$IMAGE" "$SGLANG_VER_LINE" "${T_TAKEOVER}
${S_CPU}")"

t_accept "SGLang Tokenize with a take-over command behind llm-d-router is accepted" \
  "$(t_manifest "$MD_PROBE" llm-d-router SGLang "$IMAGE" "$SGLANG_VER_LINE" "${T_TAKEOVER}
${S_CPU}")"

t_accept "TPD with Tokenize first behind llm-d-router is accepted" \
  "$(t_manifest "$MD_PROBE" llm-d-router vLLM "$IMAGE" "$VLLM_VER_LINE" "${T_CPU}
  - name: prefill
    kind: Prefill
    acceleratorType: ${IT}
    replicas: 1
    image: ${IMAGE}
  - name: decode
    kind: Decode
    acceleratorType: ${IT}
    replicas: 1
    image: ${IMAGE}")"

t_accept "an independent Tokenize port beside the server port is accepted" \
  "$(t_manifest "$MD_PROBE" vllm-router vLLM "$IMAGE" "$VLLM_VER_LINE" "${T_PORTED}
${S_CPU}")"

t_accept "pre-release engineVersion parity on one release line is accepted" \
  "$(t_manifest "$MD_PROBE" llm-d-router vLLM "$IMAGE" "" "${T_CUSTOM_VERSIONED}
${S_VERSIONED}")"

# Refuses: each row carries the fragment that names its own rule.
t_refuse "a standalone Tokenize role is refused" \
  "$(t_manifest "$MD_PROBE" llm-d-router vLLM "$IMAGE" "$VLLM_VER_LINE" "${T_CPU}")" \
  "cannot stand alone"

t_refuse "a Tokenize role with no router is refused" \
  "$(t_manifest "$MD_PROBE" "" vLLM "$IMAGE" "$VLLM_VER_LINE" "${T_CPU}
${S_CPU}")" \
  "requires a router"

t_refuse "a second Tokenize role is refused" \
  "$(t_manifest "$MD_PROBE" llm-d-router vLLM "$IMAGE" "$VLLM_VER_LINE" "${T_CPU}
  - name: tokenize-again
    kind: Tokenize
    replicas: 1
    image: ${IMAGE}
${S_CPU}")" \
  'is already declared by role "tokenize"'

t_refuse "an acceleratorType on Tokenize is refused" \
  "$(t_manifest "$MD_PROBE" llm-d-router vLLM "$IMAGE" "$VLLM_VER_LINE" "  - name: tokenize
    kind: Tokenize
    replicas: 1
    acceleratorType: ${IT}
    image: ${IMAGE}
${S_CPU}")" \
  "naming an acceleratorType is refused"

t_refuse "a positive accelerator resource on Tokenize is refused" \
  "$(t_manifest "$MD_PROBE" llm-d-router vLLM "$IMAGE" "$VLLM_VER_LINE" "  - name: tokenize
    kind: Tokenize
    replicas: 1
    image: ${IMAGE}
    resources:
      accelerator: \"1\"
${S_CPU}")" \
  "must not request accelerators"

t_refuse "a fabric interface resource on Tokenize is refused" \
  "$(t_manifest "$MD_PROBE" llm-d-router vLLM "$IMAGE" "$VLLM_VER_LINE" "  - name: tokenize
    kind: Tokenize
    replicas: 1
    image: ${IMAGE}
    resources:
      interface: \"1\"
${S_CPU}")" \
  "must not request fabric interfaces"

t_refuse "a multi-Pod Tokenize replica is refused naming size" \
  "$(t_manifest "$MD_PROBE" llm-d-router vLLM "$IMAGE" "$VLLM_VER_LINE" "  - name: tokenize
    kind: Tokenize
    replicas: 1
    size: 2
    image: ${IMAGE}
${S_CPU}")" \
  "size" "exactly one Pod"

t_refuse "pause on Tokenize is refused" \
  "$(t_manifest "$MD_PROBE" llm-d-router vLLM "$IMAGE" "$VLLM_VER_LINE" "  - name: tokenize
    kind: Tokenize
    replicas: 1
    pause: true
    image: ${IMAGE}
${S_CPU}")" \
  "cannot be paused"

t_refuse "managed SGLang Tokenize is refused naming the take-over tier" \
  "$(t_manifest "$MD_PROBE" llm-d-router SGLang "$IMAGE" "$SGLANG_VER_LINE" "${T_CPU}
${S_CPU}")" \
  'no managed render command for kind "Tokenize"' "command"

t_refuse "engineVersions across release lines are refused" \
  "$(t_manifest "$MD_PROBE" llm-d-router vLLM "$IMAGE" "" "${T_CUSTOM_VERSIONED}
${S_OTHERLINE}")" \
  "must share every managed serving role's"

t_refuse "Tokenize TLS under a managed router is refused" \
  "$(t_manifest "$MD_PROBE" llm-d-router vLLM "$IMAGE" "$VLLM_VER_LINE" "  - name: tokenize
    kind: Tokenize
    replicas: 1
    image: ${IMAGE}
    extraArgs:
      - --ssl-keyfile=/tmp/tls.key
      - --ssl-certfile=/tmp/tls.crt
${S_CPU}")" \
  "plaintext engine endpoints only"

t_refuse "a scaler role bounds entry naming Tokenize is refused" \
  "apiVersion: worker.gpustack.ai/v1alpha1
kind: ModelDeploymentScaler
metadata:
  name: ${SCALER_NAME}
  namespace: ${NS}
spec:
  targetRef:
    name: ${MD_TARGET}
  mode: Active
  algorithm:
    type: Proportional
    proportional:
      metric: RunningRequests
      roleTargets:
        - name: server
          target: \"8\"
  roles:
    - name: tokenize
      minReplicas: 1
      maxReplicas: 2" \
  "cannot be autoscaled"

t_refuse "a scaler ratio naming Tokenize is refused" \
  "apiVersion: worker.gpustack.ai/v1alpha1
kind: ModelDeploymentScaler
metadata:
  name: ${SCALER_NAME}
  namespace: ${NS}
spec:
  targetRef:
    name: ${MD_TARGET}
  mode: Active
  algorithm:
    type: Proportional
    proportional:
      metric: RunningRequests
      roleTargets:
        - name: server
          target: \"8\"
  roles:
    - name: server
      minReplicas: 1
      maxReplicas: 2
  ratios:
    - numeratorRole: tokenize
      denominatorRole: server
      target: \"2\"
      min: \"1\"
      max: \"2\"" \
  "cannot participate in scaler ratios"

t_accept "a scaler naming only the serving role is accepted beside Tokenize" \
  "apiVersion: worker.gpustack.ai/v1alpha1
kind: ModelDeploymentScaler
metadata:
  name: ${SCALER_NAME}
  namespace: ${NS}
spec:
  targetRef:
    name: ${MD_TARGET}
  mode: Active
  algorithm:
    type: Proportional
    proportional:
      metric: RunningRequests
      roleTargets:
        - name: server
          target: \"8\"
  roles:
    - name: server
      minReplicas: 1
      maxReplicas: 2"

# The TEPD accept row needs a platform the encoder matrix admits. A real AcceleratorType
# reporting the vendor is read first; on a CPU-only cluster the CPU-vendor fixture manufactures
# one, and NFD declining the override is a skip, not an argument. The shared encoder claim is an
# ascend requirement; the network-leg platforms mount none.
tepd_roles() { # <type> — the TEPD roles block on one platform
  cat <<ROLES
  - name: tokenize
    kind: Tokenize
    replicas: 1
    image: ${IMAGE}
  - name: encode
    kind: Encode
    acceleratorType: ${1}
    replicas: 1
    image: ${IMAGE}
${EPD_CLAIM_BLOCKS}
  - name: prefill
    kind: Prefill
    acceleratorType: ${1}
    replicas: 1
    image: ${IMAGE}
${EPD_CLAIM_BLOCKS}
  - name: decode
    kind: Decode
    acceleratorType: ${1}
    replicas: 1
    image: ${IMAGE}
ROLES
}

if [ "$PLATFORM" = ascend ]; then
  EPD_CLAIM_BLOCKS="    additionalVolumes:
      - mountPath: /ec-cache
        persistentVolumeClaim:
          claimName: e2e-c39-tepd-claim"
else
  EPD_CLAIM_BLOCKS=""
fi

EPD_IT="$(epd_platform_type "$PLATFORM")"
if [ -z "$EPD_IT" ]; then
  EPD_NODE="$(epd_pick_worker_node)"
  if [ -n "$EPD_NODE" ]; then
    echo "[case-39] injecting CPU vendor '${VENDOR}' on node ${EPD_NODE} for the TEPD row"
    epd_setup_cpu_vendor_fixture "$VENDOR" "$NS" "$NF" "$SETTLE_ROUNDS" "$SYSTEM_NS" "$EPD_NODE"
    EPD_IT="$EPD_FIXTURE_TYPE"
  fi
fi

if [ -n "$EPD_IT" ]; then
  record PASS "an active pool reports the TEPD target platform" \
    "AcceleratorType ${EPD_IT} reports manufacturer '${PLATFORM}'"
  t_accept "TEPD with a CPU-only Tokenize beside the encoder stages is accepted" \
    "$(t_manifest "$MD_PROBE" llm-d-router vLLM "$IMAGE" "$VLLM_VER_LINE" "$(tepd_roles "$EPD_IT")")"
else
  record SKIP "an active pool reports the TEPD target platform" \
    "no AcceleratorType reported '${PLATFORM}' and NFD declined or had no node for the override"
  record SKIP "TEPD with a CPU-only Tokenize beside the encoder stages is accepted" \
    "no '${PLATFORM}' platform was available or derivable"
fi

# Restore the CPU vendor fixture before the live phase, so the live controller sees the normal
# cluster catalog. The EXIT trap runs the same teardown again, which is idempotent.
epd_teardown_cpu_vendor_fixture "$NS" "$NF" "$SETTLE_ROUNDS" "$SYSTEM_NS" || true

# =================================================================================================
# PHASE 3: the live non-accelerator controller — two CPU-only take-over TS deployments, the
# first under vllm-router and the second under llm-d-router, Tokenize listed first
# =================================================================================================

kubectl -n "$NS" apply -f - >/dev/null <<YAML
apiVersion: worker.gpustack.ai/v1alpha1
kind: ModelDeployment
metadata:
  name: ${MD_TS_VLLM}
  namespace: ${NS}
spec:
  engine:
    name: vLLM
    image: ${IMAGE}${VLLM_VER_LINE:+
${VLLM_VER_LINE}}
  model:
    name: Qwen/Qwen2.5-0.5B-Instruct
  router:
    name: vllm-router
  roles:
  - name: tokenize
    kind: Tokenize
    replicas: 2
    image: ${TAKEOVER_IMAGE}
    command: ["/bin/sh", "-c", "${T_COMMAND}"]
    ports:
      - port: 8081
  - name: server
    kind: Server
    replicas: 1
    image: ${TAKEOVER_IMAGE}
    command: ["/bin/sh", "-c", "${S_COMMAND}"]
YAML

kubectl -n "$NS" apply -f - >/dev/null <<YAML
apiVersion: worker.gpustack.ai/v1alpha1
kind: ModelDeployment
metadata:
  name: ${MD_TS_LLMD}
  namespace: ${NS}
spec:
  engine:
    name: vLLM
    image: ${IMAGE}${VLLM_VER_LINE:+
${VLLM_VER_LINE}}
  model:
    name: Qwen/Qwen2.5-0.5B-Instruct
  router:
    name: llm-d-router
  roles:
  - name: tokenize
    kind: Tokenize
    replicas: 2
    image: ${TAKEOVER_IMAGE}
    command: ["/bin/sh", "-c", "${T_COMMAND}"]
    ports:
      - port: 8081
  - name: server
    kind: Server
    replicas: 1
    image: ${TAKEOVER_IMAGE}
    command: ["/bin/sh", "-c", "${S_COMMAND}"]
YAML

t_state="$(t_wait_role_pods "$MD_TS_VLLM" tokenize 2 "$PODS_BOUND")"; t_rc=$?
l_state="$(t_wait_role_pods "$MD_TS_LLMD" tokenize 2 "$PODS_BOUND")"; l_rc=$?

LIVE_PODS=yes
if [ "$t_rc" -eq 2 ] || [ "$l_rc" -eq 2 ]; then
  LIVE_PODS=no
  record SKIP "the live Tokenize Pod rows" \
    "the take-over image could not be pulled: ${TAKEOVER_IMAGE}"
elif [ "$t_rc" -ne 0 ] || [ "$l_rc" -ne 0 ]; then
  LIVE_PODS=no
  record FAIL "the live Tokenize Pod rows" \
    "wanted 2 Tokenize Pods per deployment within ${PODS_BOUND}s, saw ts-vllm=[$t_state] ts-llmd=[$l_state]"
else
  record PASS "the live Tokenize Pod rows" \
    "2 Tokenize Pods rendered per deployment (ts-vllm=[$t_state] ts-llmd=[$l_state])"
fi

if [ "$LIVE_PODS" = yes ]; then
  # The role-kind label names the kind, not the position in spec.roles.
  if t_role_pods_json "$MD_TS_VLLM" tokenize | jq -e '
      (.items | length) >= 1
      and ([.items[].metadata.labels["modeldeployment.gpustack.ai/role-kind"]]
        | all(. == "tokenize"))' >/dev/null 2>&1; then
    record PASS "Tokenize Pods carry the tokenize role-kind label" "${MD_TS_VLLM}"
  else
    record FAIL "Tokenize Pods carry the tokenize role-kind label" \
      "a Tokenize Pod lacks modeldeployment.gpustack.ai/role-kind=tokenize"
  fi

  # No Kueue queue and no router-candidate marker: the role is kube-scheduled and answers
  # nothing, on either router.
  HYGIENE_BAD=""
  for md in "$MD_TS_VLLM" "$MD_TS_LLMD"; do
    if ! t_role_pods_json "$md" tokenize | jq -e '
        (.items | length) >= 1
        and ([.items[].metadata.labels["kueue.x-k8s.io/queue-name"]] | all(. == null))
        and ([.items[] | .metadata.labels | keys[]
          | select(test("router-candidate$"))] | length == 0)' >/dev/null 2>&1; then
      HYGIENE_BAD="${HYGIENE_BAD} ${md}"
    fi
  done
  if [ -z "$HYGIENE_BAD" ]; then
    record PASS "Tokenize Pods carry no queue or router-candidate markers" \
      "checked on ${MD_TS_VLLM} and ${MD_TS_LLMD}"
  else
    record FAIL "Tokenize Pods carry no queue or router-candidate markers" \
      "markers found on:${HYGIENE_BAD}"
  fi

  # The soft preference toward the router Pod: weight 50 on the node hostname, naming the
  # deployment's router labels.
  if t_role_pods_json "$MD_TS_VLLM" tokenize | jq -e --arg md "$MD_TS_VLLM" '
      (.items | length) >= 1
      and ([.items[]
        | (.spec.affinity.podAffinity.preferredDuringSchedulingIgnoredDuringExecution // [])
        | map(select(
            .weight == 50
            and .podAffinityTerm.topologyKey == "kubernetes.io/hostname"
            and .podAffinityTerm.labelSelector.matchLabels["app.kubernetes.io/instance"] == $md
            and .podAffinityTerm.labelSelector.matchLabels["app.kubernetes.io/name"] == "model-deployment"
            and .podAffinityTerm.labelSelector.matchLabels["modeldeployment.gpustack.ai/router"] == "vllm-router"))
        | length > 0]
        | all)' >/dev/null 2>&1; then
    record PASS "Tokenize Pods prefer the router node softly at weight 50" \
      "hostname preference naming router vllm-router on every Tokenize Pod"
  else
    record FAIL "Tokenize Pods prefer the router node softly at weight 50" \
      "the weight-50 Tokenize -> Router term is missing or wrong on a Tokenize Pod"
  fi

  if kubectl -n "$NS" get deploy "${MD_TS_VLLM}-router" -o json 2>/dev/null | jq -e '
      [.spec.template.spec.affinity.podAffinity.preferredDuringSchedulingIgnoredDuringExecution[]
        | select(.weight == 50
          and .podAffinityTerm.topologyKey == "kubernetes.io/hostname"
          and .podAffinityTerm.labelSelector.matchLabels["modeldeployment.gpustack.ai/role-kind"] == "tokenize")]
      | length >= 1' >/dev/null 2>&1; then
    record PASS "the router Deployment prefers Tokenize back at weight 50" \
      "reciprocal hostname preference on deploy/${MD_TS_VLLM}-router"
  else
    record FAIL "the router Deployment prefers Tokenize back at weight 50" \
      "the weight-50 Router -> Tokenize term is missing or wrong on the router Deployment"
  fi

  # The front Service answers requests, so it fronts the server role only.
  FRONT_COMP="$(kubectl -n "$NS" get svc "$MD_TS_VLLM" \
    -o jsonpath='{.spec.selector.app\.kubernetes\.io/component}' 2>/dev/null)"
  if [ "$FRONT_COMP" = "server" ]; then
    record PASS "the front Service targets the server role and never Tokenize" \
      "svc/${MD_TS_VLLM} selects component=server"
  else
    record FAIL "the front Service targets the server role and never Tokenize" \
      "svc/${MD_TS_VLLM} selects component=[${FRONT_COMP:-none}]"
  fi

  # The per-role Service fronts the Tokenize Pods on the port the role declared.
  if kubectl -n "$NS" get svc "${MD_TS_VLLM}-tokenize" -o json 2>/dev/null | jq -e '
      .spec.selector["app.kubernetes.io/component"] == "tokenize"
      and any(.spec.ports[]?; .targetPort == 8081)' >/dev/null 2>&1; then
    record PASS "the Tokenize Service fronts the Tokenize Pods on its own port" \
      "svc/${MD_TS_VLLM}-tokenize targets 8081"
  else
    record FAIL "the Tokenize Service fronts the Tokenize Pods on its own port" \
      "svc/${MD_TS_VLLM}-tokenize missing, or not targeting component=tokenize on 8081"
  fi

  # The undivided answering set names the server kind: generation traffic can never land on a
  # Tokenize Pod even though Tokenize is listed first.
  VR_ARGS="$(t_router_args "$MD_TS_VLLM")"
  VR_OK=yes
  case "$VR_ARGS" in
    *"--selector"*) ;;
    *) VR_OK=no ;;
  esac
  case "$VR_ARGS" in
    *"modeldeployment.gpustack.ai/role-kind=server"*) ;;
    *) VR_OK=no ;;
  esac
  case "$VR_ARGS" in
    *"role-kind=tokenize"*) VR_OK=no ;;
  esac
  if [ "$VR_OK" = yes ]; then
    record PASS "vllm-router selects the server role and never Tokenize" \
      "--selector names role-kind=server on deploy/${MD_TS_VLLM}-router"
  else
    record FAIL "vllm-router selects the server role and never Tokenize" \
      "router args=[${VR_ARGS:0:220}]"
  fi
else
  record SKIP "Tokenize Pods carry the tokenize role-kind label" "live Pods were not created"
  record SKIP "Tokenize Pods carry no queue or router-candidate markers" "live Pods were not created"
  record SKIP "Tokenize Pods prefer the router node softly at weight 50" "live Pods were not created"
  record SKIP "the router Deployment prefers Tokenize back at weight 50" "live Pods were not created"
  record SKIP "the front Service targets the server role and never Tokenize" "live Pods were not created"
  record SKIP "the Tokenize Service fronts the Tokenize Pods on its own port" "live Pods were not created"
  record SKIP "vllm-router selects the server role and never Tokenize" "live Pods were not created"
fi

if t_wait_role_summary "$MD_TS_VLLM" '^[0-9]+R[0-9]+T[0-9]+S$' 24; then
  record PASS "roleSummary orders Tokenize first" \
    "$(kubectl -n "$NS" get "$MD_RES" "$MD_TS_VLLM" \
      -o jsonpath='{.status.roleSummary}' 2>/dev/null)"
else
  if [ "$LIVE_PODS" = yes ]; then
    record FAIL "roleSummary orders Tokenize first" \
      "wanted N-R N-T N-S, got '$(kubectl -n "$NS" get "$MD_RES" "$MD_TS_VLLM" \
        -o jsonpath='{.status.roleSummary}' 2>/dev/null)'"
  else
    record SKIP "roleSummary orders Tokenize first" "live Pods were not created"
  fi
fi

# The llm-d-router leg: the token producer dials the Tokenize Service, the forwarded ids leave
# caller-supplied ones untrusted, and the endpoint pool excludes Tokenize Pods.
if t_wait_router_configmap "$MD_TS_LLMD" "$((ROUTER_BOUND / 3))"; then
  EPP_RAW="$(kubectl -n "$NS" get configmap "${MD_TS_LLMD}-router" \
    -o jsonpath='{.data.epp\.yaml}' 2>/dev/null)"
  SEL_RAW="$(kubectl -n "$NS" get configmap "${MD_TS_LLMD}-router" \
    -o jsonpath='{.data.endpoint-selector}' 2>/dev/null)"
  WANT_URL="http://${MD_TS_LLMD}-tokenize.${NS}.svc:8081"

  if [ "$PICKER_YAML_OK" = yes ]; then
    EPP_DOC="$(printf '%s' "$EPP_RAW" | python3 -c '
import json, sys, yaml
d = yaml.safe_load(sys.stdin.read())
print(json.dumps(d if d else {}))' 2>/dev/null)"
    PRODUCER_URL="$(printf '%s' "$EPP_DOC" | jq -r \
      '[.plugins[]? | select(.type == "token-producer") | .parameters.vllm.url] | first // empty')"
    TRUST="$(printf '%s' "$EPP_DOC" | jq -r \
      '[.plugins[]? | select(.type == "forward-prompt-token-ids")][0].parameters.trustCallerTokenIDs // ""')"
    FWD_PRESENT="$(printf '%s' "$EPP_DOC" | jq -r \
      '[.plugins[]? | select(.type == "forward-prompt-token-ids")] | length' 2>/dev/null)"
    FWD_PRESENT="${FWD_PRESENT:-0}"
    if [ "$PRODUCER_URL" = "$WANT_URL" ] && [ "$FWD_PRESENT" -ge 1 ] && [ "$TRUST" = "false" ]; then
      record PASS "llm-d-router wires the token producer and forwards prompt token ids" \
        "parsed epp.yaml: token-producer -> ${PRODUCER_URL}, trustCallerTokenIDs=${TRUST}"
    else
      record FAIL "llm-d-router wires the token producer and forwards prompt token ids" \
        "parsed epp.yaml: url=[${PRODUCER_URL}] want=[${WANT_URL}] plugins=${FWD_PRESENT} trust=[${TRUST}]"
    fi
  else
    EPP_OK=yes
    case "$EPP_RAW" in
      *"token-producer"*) ;;
      *) EPP_OK=no ;;
    esac
    case "$EPP_RAW" in
      *"forward-prompt-token-ids"*) ;;
      *) EPP_OK=no ;;
    esac
    case "$EPP_RAW" in
      *"${MD_TS_LLMD}-tokenize.${NS}.svc:8081"*) ;;
      *) EPP_OK=no ;;
    esac
    if [ "$EPP_OK" = yes ]; then
      record PASS "llm-d-router wires the token producer and forwards prompt token ids" \
        "epp.yaml names the producer, the Tokenize Service URL, and id forwarding (raw match; pyyaml absent)"
    else
      record FAIL "llm-d-router wires the token producer and forwards prompt token ids" \
        "epp.yaml lacks a producer, the Tokenize URL, or id forwarding (raw match; pyyaml absent)"
    fi
  fi

  case "$SEL_RAW" in
    *"modeldeployment.gpustack.ai/role-kind!=tokenize"*)
      record PASS "llm-d-router endpoint selector excludes Tokenize" \
        "endpoint-selector carries role-kind!=tokenize"
      ;;
    *)
      record FAIL "llm-d-router endpoint selector excludes Tokenize" \
        "endpoint-selector=[${SEL_RAW:-none}]"
      ;;
  esac
else
  record SKIP "llm-d-router wires the token producer and forwards prompt token ids" \
    "configmap/${MD_TS_LLMD}-router never rendered epp.yaml within ${ROUTER_BOUND}s"
  record SKIP "llm-d-router endpoint selector excludes Tokenize" \
    "configmap/${MD_TS_LLMD}-router never rendered within ${ROUTER_BOUND}s"
fi

# Bounded retirement: scaling Tokenize 2 -> 1 converges to exactly one Tokenize Pod, through the
# withdraw-and-settle window rather than an immediate delete.
SCALE_PATCH="$(kubectl -n "$NS" patch "$MD_RES" "$MD_TS_VLLM" --type=json \
  -p '[{"op":"replace","path":"/spec/roles/0/replicas","value":1}]' 2>&1 | tr '\n' ' ')"
if [ "$LIVE_PODS" != yes ]; then
  record SKIP "scaling Tokenize 2 to 1 retires cleanly to one Pod" "live Pods were not created"
else
  CONVERGED=no
  deadline=$((SECONDS + SCALE_BOUND))
  while [ "$SECONDS" -lt "$deadline" ]; do
    count="$(kubectl -n "$NS" get pods \
      -l "app.kubernetes.io/instance=${MD_TS_VLLM},app.kubernetes.io/component=tokenize" \
      -o jsonpath='{.items[*].metadata.name}' 2>/dev/null | wc -w | tr -d ' ')"
    if [ "${count:-0}" -eq 1 ]; then
      sleep 6
      count="$(kubectl -n "$NS" get pods \
        -l "app.kubernetes.io/instance=${MD_TS_VLLM},app.kubernetes.io/component=tokenize" \
        -o jsonpath='{.items[*].metadata.name}' 2>/dev/null | wc -w | tr -d ' ')"
      [ "${count:-0}" -eq 1 ] && { CONVERGED=yes; break; }
    fi
    sleep 3
  done
  if [ "$CONVERGED" = yes ]; then
    record PASS "scaling Tokenize 2 to 1 retires cleanly to one Pod" \
      "exactly one Tokenize Pod remains after the bounded retirement window"
  else
    record FAIL "scaling Tokenize 2 to 1 retires cleanly to one Pod" \
      "${count:-0} Tokenize Pod(s) after ${SCALE_BOUND}s; patch: ${SCALE_PATCH:0:160}"
  fi
fi

# =================================================================================================
# PHASE 4: the live GPU TEPD/TPD gate — a placeholder that names its inputs and never pretends
# to have run. A cluster that cannot supply them reads SKIP, and so does one that can: the live
# serving assertions belong to the follow-up run on the remote GPU cluster.
# =================================================================================================

GPU_FREE_HAVE="$(kubectl get nodes -o json 2>/dev/null | python3 -c '
import json, sys
total = 0
try:
    doc = json.load(sys.stdin)
except Exception:
    doc = {}
for n in doc.get("items", []):
    cs = n.get("status", {}).get("conditions", [])
    if not any(c.get("type") == "Ready" and c.get("status") == "True" for c in cs):
        continue
    q = str(n.get("status", {}).get("allocatable", {}).get("nvidia.com/gpu", "0"))
    try:
        total += int(float(q))
    except ValueError:
        pass
print(total)' 2>/dev/null)"
[ -n "$GPU_FREE_HAVE" ] || GPU_FREE_HAVE=0

GPU_DOC="inputs: E2E_C39_VLLM_IMAGE (a pullable vLLM serving image), >= ${GPU_FREE_WANT} free nvidia.com/gpu for the 1R1T1E1P1D / 1R1T1P1D shapes, and an nvidia AcceleratorType with an entrance LocalQueue in <NS>"
if [ "${GPU_FREE_HAVE:-0}" -ge "$GPU_FREE_WANT" ] && [ -n "$VLLM_IMAGE" ]; then
  record SKIP "the live GPU TEPD/TPD leg" \
    "this machine supplied the inputs (gpu=${GPU_FREE_HAVE}, image set), and the live serving assertions are executed by the follow-up remote-cluster run; ${GPU_DOC}"
else
  record SKIP "the live GPU TEPD/TPD leg" \
    "gated: free nvidia.com/gpu=${GPU_FREE_HAVE} (want >= ${GPU_FREE_WANT}), E2E_C39_VLLM_IMAGE $([ -n "$VLLM_IMAGE" ] && echo set || echo unset); ${GPU_DOC}"
fi

results
