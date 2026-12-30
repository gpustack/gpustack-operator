#!/usr/bin/env bash

# Static render tests for the model-transfer source runtime. Like
# test-topograph.sh, this never touches a cluster: everything is `helm
# template` plus assertions on the output, so the whole suite runs offline.

set -o errexit
set -o nounset
set -o pipefail

chart_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
helm_bin="${HELM_BIN:-helm}"

kube_version="1.31.0"
image_nvidia="registry.example/model-transfer:v1-cuda12"
image_ascend="registry.example/model-transfer:v1-cann9"
budget_bytes=4294967296

function render() {
  "${helm_bin}" template gpustack-operator "${chart_dir}" --kube-version "${kube_version}" "$@"
}

function expect_failure() {
  local name="$1" expected="$2"
  shift 2

  local output
  if output="$(render "$@" 2>&1)"; then
    echo "${name}: expected render failure" >&2
    return 1
  fi
  if ! grep -Fq "${expected}" <<<"${output}"; then
    echo "${name}: unexpected render failure: ${output}" >&2
    return 1
  fi
}

# assert_order fails when the first pattern's first match does not precede the
# second's, which is how the env and args layering below is checked: layering
# is exactly an order claim, and "appears somewhere" would not prove it.
function assert_order() {
  local name="$1" first="$2" second="$3" rendered="$4"

  local first_line second_line
  first_line="$(grep -n -F -m1 -e "${first}" <<<"${rendered}" | cut -d: -f1)"
  second_line="$(grep -n -F -m1 -e "${second}" <<<"${rendered}" | cut -d: -f1)"
  if [[ -z "${first_line}" || -z "${second_line}" ]]; then
    echo "${name}: expected both '${first}' and '${second}' to render" >&2
    return 1
  fi
  if [[ "${first_line}" -ge "${second_line}" ]]; then
    echo "${name}: '${first}' must precede '${second}'" >&2
    return 1
  fi
}

# Read document identities rather than counting repeated kind strings: duplicate
# root keys in one document can otherwise hide a lost vendor resource.
function assert_vendor_documents() {
  local kind="$1" rendered="$2" suffix="${3:-}"
  awk -v wanted="${kind}" -v suffix="${suffix}" '
    function finish() {
      if (kinds > 1) { print "duplicate kind keys in a YAML document" > "/dev/stderr"; bad = 1 }
      if (kind == wanted) {
        if (seen[name]++) { print "duplicate resource identity" > "/dev/stderr"; bad = 1 }
        count++
      }
      kind = name = ""; kinds = metadata = 0
    }
    /^---[[:space:]]*$/ { finish(); next }
    /^kind:/ { kinds++; kind = $2 }
    /^metadata:/ { metadata = 1; next }
    /^[^[:space:]#]/ { metadata = 0 }
    metadata && /^  name:/ { name = $2 }
    END {
      finish()
      if (bad || count != 2 ||
          !seen["gpustack-operator-model-transfer-ascend" suffix] ||
          !seen["gpustack-operator-model-transfer-nvidia" suffix]) {
        print "expected separate, uniquely named vendor " wanted " documents" > "/dev/stderr"
        exit 1
      }
    }
  ' <<<"${rendered}"
}

enabled=(--set modelTransfer.images.amd=null --set modelTransfer.enabled=true --set "modelTransfer.source.maxMemoryBytes=${budget_bytes}" --set "modelTransfer.images.nvidia=${image_nvidia}" --set "modelTransfer.images.ascend=${image_ascend}")

# Opt-in by default (`modelTransfer.enabled: false`): default render omits all
# model-transfer resources, omits --model-transfer-state-root / /var/lib/gpustack/model-transfer
# from model-manager, omits requiresRepublish/tokenRequests from CSIDriver, and
# declares GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY=Disabled on the worker.
disabled="$(render)"
if grep -q 'model-transfer' <<<"${disabled}"; then
  echo 'default: model-transfer resources rendered when disabled by default' >&2
  exit 1
fi
csi_default="$(render --show-only templates/model-manager/csidriver.yaml)"
if grep -qE 'requiresRepublish|tokenRequests|gpustack-model-transfer' <<<"${csi_default}"; then
  echo 'default: CSIDriver must omit requiresRepublish and tokenRequests when modelTransfer.enabled=false' >&2
  exit 1
fi
worker_default="$(render --show-only templates/worker/deployment.yaml)"
if ! grep -Fq 'name: GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY' <<<"${worker_default}" \
  || ! grep -Fq 'value: "Disabled"' <<<"${worker_default}"; then
  echo 'default: must render GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY=Disabled on the worker' >&2
  exit 1
fi
worker_disabled_with_policy="$(render --set modelTransfer.enabled=false --set modelTransfer.policy=Require --show-only templates/worker/deployment.yaml)"
if ! grep -Fq 'name: GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY' <<<"${worker_disabled_with_policy}" \
  || ! grep -Fq 'value: "Disabled"' <<<"${worker_disabled_with_policy}"; then
  echo 'enabled=false: must render GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY=Disabled even when policy=Require' >&2
  exit 1
fi

# modelTransfer.policy matrix when modelTransfer.enabled=true:
# default -> Prefer, Require -> Require, "" -> omitted (admin-owned Setting).
worker_enabled_default_policy="$(render --set modelTransfer.enabled=true --show-only templates/worker/deployment.yaml)"
if ! grep -Fq 'name: GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY' <<<"${worker_enabled_default_policy}" \
  || ! grep -Fq 'value: "Prefer"' <<<"${worker_enabled_default_policy}"; then
  echo 'enabled=true default policy: must render GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY=Prefer on the worker' >&2
  exit 1
fi
worker_enabled_require_policy="$(render --set modelTransfer.enabled=true --set modelTransfer.policy=Require --show-only templates/worker/deployment.yaml)"
if ! grep -Fq 'name: GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY' <<<"${worker_enabled_require_policy}" \
  || ! grep -Fq 'value: "Require"' <<<"${worker_enabled_require_policy}"; then
  echo 'enabled=true policy=Require: must render GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY=Require on the worker' >&2
  exit 1
fi
worker_enabled_empty_policy="$(render --set modelTransfer.enabled=true --set modelTransfer.policy= --show-only templates/worker/deployment.yaml)"
if grep -q 'GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY' <<<"${worker_enabled_empty_policy}"; then
  echo 'enabled=true policy="": must omit GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY on the worker' >&2
  exit 1
fi
expect_failure invalid-policy-enum \
  'value must be one of' \
  --set modelTransfer.enabled=true --set modelTransfer.policy=Disabled

# When enabled with defaults, all three source fleets render.
default_fleets="$(render --set modelTransfer.enabled=true --show-only templates/model-transfer/daemonset.yaml)"
if [[ "$(grep -c '^kind: DaemonSet$' <<<"${default_fleets}")" -ne 3 ]]; then
  echo 'defaults: expected AMD, Ascend and NVIDIA source DaemonSets' >&2
  exit 1
fi
for manufacturer in amd ascend nvidia; do
  if ! grep -q "^  name: gpustack-operator-model-transfer-${manufacturer}$" <<<"${default_fleets}"; then
    echo "defaults: missing ${manufacturer} source DaemonSet" >&2
    exit 1
  fi
done
amd_doc="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-amd$/{on=1} on' <<<"${default_fleets}")"
expected_amd_image="$(awk '
  /^  images:$/ { in_images=1; next }
  in_images && /^    amd:/ {
    val=$0
    sub(/^    amd:[[:space:]]*/, "", val)
    sub(/[[:space:]]*#.*/, "", val)
    gsub(/^["\047]|["\047]$/, "", val)
    print val
    exit
  }
  in_images && /^  [a-zA-Z0-9_-]+:/ { in_images=0 }
' "${chart_dir}/values.yaml")"
if [[ -z "${expected_amd_image}" ]] \
  || ! grep -Fq "image: \"${expected_amd_image}\"" <<<"${amd_doc}" \
  || ! grep -q '^            - name: AMD_VISIBLE_DEVICES$' <<<"${amd_doc}"; then
  echo 'amd: the default fleet must use the published ROCm image and AMD device environment' >&2
  exit 1
fi

# One DaemonSet per named manufacturer, each with exactly the two containers:
# the operator image runs the broker, the named vendor image runs the source
# module.
daemonsets="$(render "${enabled[@]}" --show-only templates/model-transfer/daemonset.yaml)"
assert_vendor_documents DaemonSet "${daemonsets}"
if [[ "$(grep -c '^kind: DaemonSet$' <<<"${daemonsets}")" -ne 2 ]]; then
  echo "enabled: expected 2 source DaemonSets" >&2
  exit 1
fi
# When deviceManager.enabled=true (default), device-manager's stage-libs is the sole host
# writer under .copy-dir.lock, so model-transfer omits stage-libs and gpustack-lib-dir.
if grep -q 'stage-libs' <<<"${daemonsets}" \
  || grep -q 'gpustack-lib-dir' <<<"${daemonsets}"; then
  echo 'enabled with deviceManager: model-transfer must omit stage-libs and gpustack-lib-dir' >&2
  exit 1
fi
# When deviceManager.enabled=false, model-transfer falls back to staging the wheel from
# $brokerImage (operator image), never the vendor source image.
fallback_daemonsets="$(render "${enabled[@]}" --set deviceManager.enabled=false --show-only templates/model-transfer/daemonset.yaml)"
if [[ "$(grep -c '^        - name: stage-libs$' <<<"${fallback_daemonsets}")" -ne 2 ]] \
  || [[ "$(grep -c '^            - /etc/gpustack/lib/model-transfer$' <<<"${fallback_daemonsets}")" -ne 2 ]] \
  || [[ "$(grep -c '^            path: /var/lib/gpustack/operator/lib/model-transfer$' <<<"${fallback_daemonsets}")" -ne 2 ]]; then
  echo 'fallback stage-libs: when deviceManager.enabled=false, each source DaemonSet must stage the model-transfer wheel' >&2
  exit 1
fi
for fallback_vendor in nvidia ascend; do
  fallback_doc="$(awk -v name="gpustack-operator-model-transfer-${fallback_vendor}" '$0 ~ ("^  name: " name "$"){on=1} /^---$/{on=0} on' <<<"${fallback_daemonsets}")"
  fallback_init="$(sed -n '/^      initContainers:/,/^      containers:/p' <<<"${fallback_doc}")"
  if ! grep -q 'image: "gpustack/gpustack-operator:' <<<"${fallback_init}" \
    || grep -Fq 'registry.example/model-transfer' <<<"${fallback_init}"; then
    echo "fallback stage-libs (${fallback_vendor}): must use operator broker image, not vendor source image" >&2
    exit 1
  fi
done
if [[ "$(grep -c '^        - name: broker$' <<<"${daemonsets}")" -ne 2 ]] \
  || [[ "$(grep -c '^        - name: worker$' <<<"${daemonsets}")" -ne 2 ]]; then
  echo 'enabled: each source DaemonSet must carry exactly a broker and a worker container' >&2
  exit 1
fi
if [[ "$(grep -c '^            - python3$' <<<"${daemonsets}")" -ne 2 ]] \
  || [[ "$(grep -c '^            - gpustack_model_transfer.source$' <<<"${daemonsets}")" -ne 2 ]]; then
  echo 'enabled: the worker container must run python3 -m gpustack_model_transfer.source' >&2
  exit 1
fi

# Both vendors use privileged workers with host /dev and /sys and run under
# their vendor RuntimeClass; Ascend also mounts driver and DCMI libraries
# separately from the image's CANN toolkit. The cache is writable for
# the broker and read-only for the worker; the ledger and the bootstrap file
# have exactly one writer each.
nvidia_doc="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-nvidia$/{on=1} on' <<<"${daemonsets}")"
ascend_doc="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-ascend$/{on=1} on' <<<"${daemonsets}")"

if ! grep -q '^      runtimeClassName: nvidia$' <<<"${nvidia_doc}"; then
  echo 'nvidia: the source Pod must run under the nvidia RuntimeClass' >&2
  exit 1
fi
if ! grep -q '^      runtimeClassName: ascend$' <<<"${ascend_doc}"; then
  echo 'ascend: the source Pod must run under the ascend RuntimeClass' >&2
  exit 1
fi
if grep -q 'ASCEND_VISIBLE_DEVICES' <<<"${ascend_doc}"; then
  echo 'ascend: model-transfer must not set ASCEND_VISIBLE_DEVICES so ascend-docker-runtime stays a pass-through' >&2
  exit 1
fi
for vendor_doc in "${nvidia_doc}" "${ascend_doc}"; do
  if ! grep -q '^            privileged: true$' <<<"${vendor_doc}"; then
    echo 'source worker: privileged device access is required for both vendors' >&2
    exit 1
  fi
  for host_path in 'path: /dev' 'path: /sys'; do
    if [[ "$(grep -cF "${host_path}" <<<"${vendor_doc}")" -ne 1 ]]; then
      echo "source worker: expected exactly one ${host_path} mount" >&2
      exit 1
    fi
  done
done
# Kubernetes expands the Pod UID when starting the container.
# shellcheck disable=SC2016
if [[ "$(grep -cF -- '--worker-id=$(KUBERNETES_POD_UID)' <<<"${daemonsets}")" -ne 2 ]]; then
  echo 'source worker: broker identity must bind to the actual Pod UID' >&2
  exit 1
fi
for host_path in '/usr/local/Ascend/driver' '/usr/local/dcmi'; do
  if ! grep -qF "path: ${host_path}" <<<"${ascend_doc}"; then
    echo "ascend: expected the host ${host_path} mount" >&2
    exit 1
  fi
done
if grep -q 'mountPath: /usr/local/Ascend$' <<<"${ascend_doc}"; then
  echo 'ascend: the whole host Ascend tree must not shadow the image CANN' >&2
  exit 1
fi

if [[ "$(grep -c 'path: /var/lib/gpustack/model-transfer/nvidia$' <<<"${nvidia_doc}")" -ne 1 ]] \
  || [[ "$(grep -c 'path: /var/lib/gpustack/model-transfer/ascend$' <<<"${ascend_doc}")" -ne 1 ]]; then
  echo 'enabled: each vendor needs its own durable ledger root' >&2
  exit 1
fi
if grep -q '/var/lib/gpustack/model-transfer' <<<"$(grep -A3 '^        - name: worker$' <<<"${nvidia_doc}")"; then
  echo 'worker: the broker ledger is not the worker business' >&2
  exit 1
fi

cache_mounts="$(grep -A2 '^            - name: cache$' <<<"${nvidia_doc}")"
if [[ "$(grep -c 'mountPath: /var/lib/gpustack/models$' <<<"${cache_mounts}")" -ne 2 ]] \
  || [[ "$(grep -c 'readOnly: true$' <<<"${cache_mounts}")" -ne 1 ]]; then
  echo 'cache: the broker writes it and the worker reads it read-only, once each' >&2
  exit 1
fi

# The loopback control wire and the TLS-only session listener, on Pod
# networking: no hostNetwork anywhere, and the TLS pair passed unconditionally.
if grep -q 'hostNetwork' <<<"${daemonsets}"; then
  echo 'enabled: source Pods use Pod networking, not the host network' >&2
  exit 1
fi
if [[ "$(grep -c '^            - --control-addr=127.0.0.1:9250$' <<<"${daemonsets}")" -ne 2 ]] \
  || [[ "$(grep -c '^            - --session-addr=:9251$' <<<"${daemonsets}")" -ne 2 ]] \
  || [[ "$(grep -c '^            - --session-tls-cert=' <<<"${daemonsets}")" -ne 2 ]]; then
  echo 'enabled: every broker needs its control, session and TLS arguments' >&2
  exit 1
fi

# The broker's memory window and session cap follow the source configuration:
# the ceiling on both of its own flags, the floor and the session cap passed
# through.
for arg in '--physical-bytes=4294967296' '--max-memory-bytes=4294967296' '--min-memory-bytes=1073741824' '--max-sessions=64'; do
  if [[ "$(grep -c -- "${arg}\$" <<<"${daemonsets}")" -ne 2 ]]; then
    echo "enabled: every broker needs ${arg}" >&2
    exit 1
  fi
done

# By default workerResources is empty and no resources block is rendered on the
# worker container; the configured ceiling and floor reach the worker as its own
# window policy.
for vendor_doc in "${nvidia_doc}" "${ascend_doc}"; do
  worker_block="$(sed -n '/^        - name: worker$/,/^      volumes:/p' <<<"${vendor_doc}")"
  if grep -q '^          resources:$' <<<"${worker_block}"; then
    echo 'source worker: an empty workerResources must render no resources block' >&2
    exit 1
  fi
  if ! grep -q '^            - name: GPUSTACK_MODEL_TRANSFER_SOURCE_MAX_MEMORY_BYTES$' <<<"${worker_block}" \
    || ! grep -q '^              value: "4294967296"$' <<<"${worker_block}"; then
    echo 'source worker: the ceiling must reach the worker as its window policy' >&2
    exit 1
  fi
  if ! grep -q '^            - name: GPUSTACK_MODEL_TRANSFER_SOURCE_MIN_MEMORY_BYTES$' <<<"${worker_block}" \
    || ! grep -q '^              value: "1073741824"$' <<<"${worker_block}"; then
    echo 'source worker: the floor must reach the worker as its window policy' >&2
    exit 1
  fi
done

# An explicit workerResources renders as given, requests and limits included.
explicit="$(render "${enabled[@]}" \
  --set 'modelTransfer.workerResources.requests.cpu=250m' \
  --set 'modelTransfer.workerResources.requests.memory=1Gi' \
  --set 'modelTransfer.workerResources.limits.memory=16Gi' \
  --show-only templates/model-transfer/daemonset.yaml)"
nvidia_explicit="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-nvidia$/{on=1} on' <<<"${explicit}")"
worker_explicit="$(sed -n '/^        - name: worker$/,/^      volumes:/p' <<<"${nvidia_explicit}")"
if ! grep -q '^              memory: 16Gi$' <<<"${worker_explicit}" \
  || ! grep -q '^              memory: 1Gi$' <<<"${worker_explicit}"; then
  echo 'worker resources: an explicit map is used as given, requests included' >&2
  exit 1
fi

# A zero ceiling follows the node's RAM: the broker derives the ceiling at
# start, the floor and session cap pass through at their defaults, and the
# worker renders no resources block at all.
zero="$(render --set modelTransfer.images.amd=null --set modelTransfer.enabled=true \
  --set "modelTransfer.images.nvidia=${image_nvidia}" \
  --set "modelTransfer.images.ascend=${image_ascend}" \
  --show-only templates/model-transfer/daemonset.yaml)"
if [[ "$(grep -c -- '--physical-bytes=0$' <<<"${zero}")" -ne 2 ]] \
  || [[ "$(grep -c '^            - --min-memory-bytes=1073741824$' <<<"${zero}")" -ne 2 ]] \
  || [[ "$(grep -c '^            - --max-sessions=64$' <<<"${zero}")" -ne 2 ]]; then
  echo 'zero ceiling: the broker must receive the follow-the-node figure' >&2
  exit 1
fi
nvidia_zero="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-nvidia$/{on=1} on' <<<"${zero}")"
worker_zero="$(sed -n '/^        - name: worker$/,/^      volumes:/p' <<<"${nvidia_zero}")"
if grep -q '^          resources:$' <<<"${worker_zero}"; then
  echo 'zero ceiling: the worker must render no resources block at all' >&2
  exit 1
fi

# A tuned source block passes every figure through.
tuned="$(render "${enabled[@]}" \
  --set modelTransfer.source.minMemoryBytes=2147483648 \
  --set modelTransfer.source.maxSessions=32 \
  --set modelTransfer.source.maxMemoryBytes=8589934592 \
  --show-only templates/model-transfer/daemonset.yaml)"
if [[ "$(grep -c '^            - --physical-bytes=8589934592$' <<<"${tuned}")" -ne 2 ]] \
  || [[ "$(grep -c '^            - --min-memory-bytes=2147483648$' <<<"${tuned}")" -ne 2 ]] \
  || [[ "$(grep -c '^            - --max-sessions=32$' <<<"${tuned}")" -ne 2 ]]; then
  echo 'tuned source: the broker must receive every configured figure' >&2
  exit 1
fi
nvidia_tuned="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-nvidia$/{on=1} on' <<<"${tuned}")"
worker_tuned="$(sed -n '/^        - name: worker$/,/^      volumes:/p' <<<"${nvidia_tuned}")"
if ! grep -q '^              value: "8589934592"$' <<<"${worker_tuned}" \
  || ! grep -q '^              value: "2147483648"$' <<<"${worker_tuned}"; then
  echo 'tuned source: the window policy must follow' >&2
  exit 1
fi

# The mandatory PCI selector outranks a conflicting global and component entry,
# and both extra entries still land.
placement="$(render "${enabled[@]}" \
  --set-string 'global.nodeSelector.feature\.node\.kubernetes\.io/pci-10de\.present=false' \
  --set-string 'modelTransfer.nodeSelector.feature\.node\.kubernetes\.io/pci-10de\.present=false' \
  --set 'modelTransfer.nodeSelector.zone=team-a' \
  --set 'global.nodeSelector.tier=edge' \
  --show-only templates/model-transfer/daemonset.yaml)"
if ! grep -Fq 'feature.node.kubernetes.io/pci-10de.present: "true"' <<<"${placement}"; then
  echo 'placement: the PCI label is a requirement no override may invert' >&2
  exit 1
fi
if ! grep -Fq 'zone: team-a' <<<"${placement}" || ! grep -Fq 'tier: edge' <<<"${placement}"; then
  echo 'placement: the component and global selectors must merge under it' >&2
  exit 1
fi

# Env layering on both containers (user env before the managed identity), the
# bootstrap credential handed to the worker, and the extra broker arguments
# appended after the chart's own. The ordering claims are scoped to one
# container each: a whole-document match would prove nothing about which
# container carries what.
layered="$(render "${enabled[@]}" \
  --set 'modelTransfer.env.HTTP_PROXY=http://proxy:8080' \
  --set 'modelTransfer.extraArgs[0]=--max-generations=4' \
  --show-only templates/model-transfer/daemonset.yaml)"
ascend_doc="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-ascend$/{on=1} on' <<<"${layered}")"
broker_block="$(sed -n '/^        - name: broker$/,/^        - name: worker$/p' <<<"${ascend_doc}")"
worker_block="$(sed -n '/^        - name: worker$/,$p' <<<"${ascend_doc}")"
assert_order 'broker env' 'name: HTTP_PROXY' 'name: KUBERNETES_POD_UID' "${broker_block}"
assert_order 'worker env' 'name: HTTP_PROXY' 'name: KUBERNETES_POD_UID' "${worker_block}"
vendor_env="$(render "${enabled[@]}" \
  --set 'modelTransfer.env.NVIDIA_VISIBLE_DEVICES=none' \
  --show-only templates/model-transfer/daemonset.yaml)"
nvidia_env="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-nvidia$/{on=1} on' <<<"${vendor_env}")"
nvidia_worker="$(sed -n '/^        - name: worker$/,$p' <<<"${nvidia_env}")"
assert_order 'managed vendor env' 'value: "none"' 'value: "all"' "${nvidia_worker}"
assert_order 'worker identity' 'name: KUBERNETES_NODE_NAME' 'name: GPUSTACK_MODEL_TRANSFER_BROKER_ADDRESS' "${worker_block}"
assert_order 'worker contract' 'name: GPUSTACK_MODEL_TRANSFER_BOOTSTRAP_FILE' 'name: GPUSTACK_MODEL_TRANSFER_VENDOR_SCOPE' "${worker_block}"
if [[ "$(grep -c '^            - name: HTTP_PROXY$' <<<"${layered}")" -ne 4 ]]; then
  echo 'env: the user env must reach both containers of both vendors' >&2
  exit 1
fi
assert_order 'broker args' '--session-tls-key=' '--max-generations=4' "${broker_block}"
if [[ "$(grep -c '^    type: OnDelete$' <<<"${layered}")" -ne 2 ]]; then
  echo 'source workers require acknowledged drain before replacement' >&2
  exit 1
fi
if [[ "$(grep -c 'fieldPath: status.podIP' <<<"${layered}")" -ne 4 ]]; then
  echo 'every broker and worker needs its managed Pod address' >&2
  exit 1
fi

# Release, namespace and image overrides: both the broker and the vendor source
# references follow the global image settings.
overridden="$(render --namespace ops-ns --set namespaceOverride=real-ops \
  "${enabled[@]}" \
  --set global.imageRegistry=reg.local --set global.imageNamespace=mirror --set global.imagePullPolicy=Always \
  --show-only templates/model-transfer/daemonset.yaml)"
if ! grep -Fq 'namespace: real-ops' <<<"${overridden}"; then
  echo 'overrides: the namespace override must reach the source DaemonSets' >&2
  exit 1
fi
if ! grep -Eq '^          image: "reg\.local/mirror/gpustack-operator:' <<<"${overridden}"; then
  echo 'overrides: the broker image must follow the global image settings' >&2
  exit 1
fi
if [[ "$(grep -cF 'image: "reg.local/mirror/model-transfer:v1-cuda12"' <<<"${overridden}")" -ne 1 ]] \
  || [[ "$(grep -cF 'image: "reg.local/mirror/model-transfer:v1-cann9"' <<<"${overridden}")" -ne 1 ]]; then
  echo 'overrides: vendor image references must follow the global registry and namespace settings on worker' >&2
  exit 1
fi
if [[ "$(grep -c '^          imagePullPolicy: Always$' <<<"${overridden}")" -ne 4 ]]; then
  echo 'overrides: the global pull policy reaches every broker and worker container' >&2
  exit 1
fi

overridden_fallback="$(render --namespace ops-ns --set namespaceOverride=real-ops \
  "${enabled[@]}" \
  --set deviceManager.enabled=false \
  --set global.imageRegistry=reg.local --set global.imageNamespace=mirror --set global.imagePullPolicy=Always \
  --show-only templates/model-transfer/daemonset.yaml)"
if [[ "$(grep -cE '^          image: "reg\.local/mirror/gpustack-operator:' <<<"${overridden_fallback}")" -ne 4 ]] \
  || [[ "$(grep -c '^          imagePullPolicy: Always$' <<<"${overridden_fallback}")" -ne 6 ]]; then
  echo 'overrides (fallback stage-libs): broker image and pull policy must reach stage-libs, broker, and worker' >&2
  exit 1
fi

digest_ref="registry.example:5000/custom/model-transfer@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
overridden_digest="$(render \
  --set modelTransfer.enabled=true \
  --set modelTransfer.images.amd=null \
  --set modelTransfer.images.ascend=null \
  --set "modelTransfer.images.nvidia=${digest_ref}" \
  --set global.imageRegistry=reg.local:5000 \
  --set global.imageNamespace=mirror \
  --show-only templates/model-transfer/daemonset.yaml)"
if [[ "$(grep -cF 'image: "reg.local:5000/mirror/model-transfer@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"' <<<"${overridden_digest}")" -ne 1 ]]; then
  echo 'overrides: digest-pinned vendor image with registry port must rewrite registry and namespace while keeping digest' >&2
  exit 1
fi

pull_secrets="$(render "${enabled[@]}" --set global.imagePullSecrets[0].name=mirror-pull-secret --show-only templates/model-transfer/daemonset.yaml)"
if [[ "$(grep -c '^      imagePullSecrets:$' <<<"${pull_secrets}")" -ne 2 ]] \
  || [[ "$(grep -c '^        - name: mirror-pull-secret$' <<<"${pull_secrets}")" -ne 2 ]]; then
  echo 'pull secrets: every source DaemonSet carries the global secret' >&2
  exit 1
fi

# The memory figures may be zero — the follow-the-node answer — or any byte
# count; the only failures are a negative figure and one that is not a byte
# count at all, plus a worker limit the cluster cannot schedule. A string
# lands on the schema's integer check before the template sees it.
expect_failure negative-budget \
  'is negative' \
  --set modelTransfer.enabled=true --set modelTransfer.source.maxMemoryBytes=-4 \
  --set modelTransfer.images.nvidia="${image_nvidia}"
expect_failure unparseable-budget \
  'got string, want integer' \
  --set modelTransfer.enabled=true --set modelTransfer.source.maxMemoryBytes=huge \
  --set modelTransfer.images.nvidia="${image_nvidia}"
expect_failure suffixed-budget-without-schema \
  'is not a plain byte count' \
  --skip-schema-validation \
  --set modelTransfer.enabled=true --set modelTransfer.source.maxMemoryBytes=16Gi \
  --set modelTransfer.images.nvidia="${image_nvidia}"
expect_failure suffixed-minimum-without-schema \
  'is not a plain byte count' \
  --skip-schema-validation \
  --set modelTransfer.enabled=true --set modelTransfer.source.minMemoryBytes=2Gi \
  --set modelTransfer.images.nvidia="${image_nvidia}"
expect_failure negative-source-block \
  'is negative' \
  --set modelTransfer.enabled=true --set modelTransfer.source.minMemoryBytes=-1073741824 \
  --set modelTransfer.images.nvidia="${image_nvidia}"
expect_failure unparseable-limit \
  'is not a plain Kubernetes memory quantity' \
  --set modelTransfer.enabled=true --set modelTransfer.source.maxMemoryBytes="${budget_bytes}" \
  --set modelTransfer.images.nvidia="${image_nvidia}" \
  --set modelTransfer.workerResources.limits.memory=huge
expect_failure bad-sessions \
  'got string, want integer' \
  --set modelTransfer.enabled=true --set modelTransfer.source.maxSessions=many \
  --set modelTransfer.images.nvidia="${image_nvidia}"
expect_failure unknown-manufacturer \
  'which global.manufacturers does not carry' \
  --set modelTransfer.enabled=true \
  --set modelTransfer.images.noknown=vendor/image:v1
expect_failure unsupported-manufacturer \
  'only amd, ascend, and nvidia are supported by model-transfer' \
  --set modelTransfer.enabled=true \
  --set modelTransfer.images.hygon=vendor/image:v1

# Trust is always provisioned. Without cert-manager the chart renders the pair
# itself, with the public half beside it; with cert-manager it renders the
# Certificate instead and the Secret is cert-manager's.
tls_fallback="$(render "${enabled[@]}" --show-only templates/model-transfer/tls.yaml)"
assert_vendor_documents Secret "${tls_fallback}" -cert
if [[ "$(grep -c '^kind: Secret$' <<<"${tls_fallback}")" -ne 2 ]] \
  || [[ "$(grep -c '^type: kubernetes.io/tls$' <<<"${tls_fallback}")" -ne 2 ]] \
  || [[ "$(grep -c '^  ca.crt:' <<<"${tls_fallback}")" -ne 2 ]]; then
  echo 'tls: each vendor needs a serving Secret carrying its trust anchor' >&2
  exit 1
fi
tls_certmanager="$(render "${enabled[@]}" --set global.certmanager.enabled=true --show-only templates/model-transfer/tls.yaml)"
assert_vendor_documents Certificate "${tls_certmanager}" -cert
tls_external="$(render "${enabled[@]}" --set global.certmanager.enabled=true \
  --set global.certmanager.issuer.name=cluster-ca --show-only templates/model-transfer/tls.yaml)"
assert_vendor_documents Certificate "${tls_external}" -cert
for tls_managed in "${tls_certmanager}" "${tls_external}"; do
  if [[ "$(grep -c '^  secretTemplate:$' <<<"${tls_managed}")" -ne 2 ]] \
    || [[ "$(grep -c '^      app.kubernetes.io/component: model-transfer$' <<<"${tls_managed}")" -ne 2 ]]; then
    echo 'tls: cert-manager Secrets must carry the component label used by discovery watches' >&2
    exit 1
  fi
done
if [[ "$(grep -c '^kind: Issuer$' <<<"${tls_certmanager}")" -ne 2 ]] \
  || [[ "$(grep -c '^kind: Certificate$' <<<"${tls_certmanager}")" -ne 2 ]] \
  || [[ "$(grep -c '^kind: Secret$' <<<"${tls_certmanager}")" -ne 0 ]]; then
  echo 'tls: with cert-manager on, the Certificate replaces the chart Secret' >&2
  exit 1
fi
if [[ "$(grep -cF '*.' <<<"${tls_certmanager}")" -eq 0 ]] \
  || ! grep -q 'svc.cluster.local' <<<"${tls_certmanager}"; then
  echo 'tls: the certificate must name the headless Service and its Pod wildcard' >&2
  exit 1
fi

# One headless Service per manufacturer, so an engine picks an exact endpoint
# and verifies it by the Service name the certificate was issued for.
assert_vendor_documents Service "$(render "${enabled[@]}" --show-only templates/model-transfer/service.yaml)"
services="$(render "${enabled[@]}" --show-only templates/model-transfer/service.yaml)"
if [[ "$(grep -c '^kind: Service$' <<<"${services}")" -ne 2 ]] \
  || [[ "$(grep -c '^  clusterIP: None$' <<<"${services}")" -ne 2 ]] \
  || [[ "$(grep -c '^      port: 9251$' <<<"${services}")" -ne 2 ]]; then
  echo 'services: each vendor needs its headless Service on the session port' >&2
  exit 1
fi

# The identity is what a broker runs under, and no more: TokenReview, the read
# surface, the one Binding write, and the authority ConfigMaps scoped to the
# operator namespace. No Secret, no configmap outside it.
rbac="$(render "${enabled[@]}" --show-only templates/model-transfer/serviceaccount.yaml)"
for resource in 'tokenreviews' '"pods", "nodes"' '"settings"' 'modelprefetches' 'modelstorebindings' '"configmaps"' 'acceleratortypes'; do
  if ! grep -qF "${resource}" <<<"${rbac}"; then
    echo "rbac: expected ${resource} in the source identity" >&2
    exit 1
  fi
done
accel_rules="$(sed -n '/acceleratortypes/,/verbs:/p' <<<"${rbac}")"
for verb in '"get"' '"list"' '"watch"'; do
  if ! grep -qF "${verb}" <<<"${accel_rules}"; then
    echo "rbac: acceleratortypes missing ${verb} permission" >&2
    exit 1
  fi
done
if grep -Eiq 'resources: \["secrets"\]|resources: \["secrets",|^\s+- secrets$' <<<"${rbac}"; then
  echo 'rbac: the source identity must not read Secrets' >&2
  exit 1
fi
authority_rules="$(sed -n '/resources: \["configmaps"\]/,/verbs:/p' <<<"${rbac}")"
if ! grep -q '"delete"' <<<"${authority_rules}"; then
  echo "rbac: source broker lacks authority ConfigMap delete permission" >&2
  exit 1
fi

binding_rules="$(sed -n '/modelstorebindings/,/verbs:/p' <<<"${rbac}")"
for verb in '"get"' '"list"' '"watch"' '"patch"' '"update"'; do
  if ! grep -qF "${verb}" <<<"${binding_rules}"; then
    echo "rbac: the Binding write set is incomplete, missing ${verb}" >&2
    exit 1
  fi
done

# The model-manager reads the vendors' ledgers read-only, only while the
# feature is on.
manager_on="$(render "${enabled[@]}" --show-only templates/model-manager/daemonset.yaml)"
if ! grep -q -- '--model-transfer-state-root=/var/lib/gpustack/model-transfer' <<<"${manager_on}" \
  || ! grep -q '^        - name: model-transfer-state$' <<<"${manager_on}"; then
  echo 'handoff: the model-manager must read the ledger parent read-only' >&2
  exit 1
fi
csi_on="$(render "${enabled[@]}" --show-only templates/model-manager/csidriver.yaml)"
if ! grep -q 'requiresRepublish: true' <<<"${csi_on}" \
  || ! grep -q 'audience: gpustack-model-transfer' <<<"${csi_on}"; then
  echo 'handoff: CSIDriver must enable requiresRepublish and tokenRequests when modelTransfer.enabled=true' >&2
  exit 1
fi
manager_off="$(render --set modelTransfer.enabled=false --show-only templates/model-manager/daemonset.yaml)"
if grep -q 'model-transfer' <<<"${manager_off}"; then
  echo 'handoff: with the feature off, the model-manager renders untouched' >&2
  exit 1
fi

# Deterministic config-hash and opt-in Ascend Host RoCE wiring.
function extract_config_hash() {
  local doc="$1"
  awk '/model-transfer\.gpustack\.ai\/config-hash:/ { gsub(/"/, "", $2); print $2; exit }' <<<"${doc}"
}

default_amd_doc="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-amd$/{on=1} on' <<<"${default_fleets}")"
default_ascend_doc="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-ascend$/{on=1} on' <<<"${default_fleets}")"
default_nvidia_doc="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-nvidia$/{on=1} on' <<<"${default_fleets}")"

default_amd_hash="$(extract_config_hash "${default_amd_doc}")"
default_ascend_hash="$(extract_config_hash "${default_ascend_doc}")"
default_nvidia_hash="$(extract_config_hash "${default_nvidia_doc}")"
for vendor_hash in "${default_amd_hash}" "${default_ascend_hash}" "${default_nvidia_hash}"; do
  if [[ ! "${vendor_hash}" =~ ^[0-9a-f]{64}$ ]]; then
    echo "config-hash: expected 64-hex sha256 config-hash on every default source DaemonSet, got '${vendor_hash}'" >&2
    exit 1
  fi
done
if grep -qE 'hostNetwork|host-root-dir|/host|ascend-hixlep|/etc/hixlep|ASCEND_GLOBAL_RESOURCE_CONFIG|unix:///run/model-transfer-sockets/|control-sockets|GPUSTACK_MODEL_TRANSFER_WORKER_ADDRESS|--worker-addr=' <<<"${default_fleets}"; then
  echo 'hostRoCE default: disabled by default must omit hostNetwork, /host, /etc/hixlep, ASCEND_GLOBAL_RESOURCE_CONFIG, and UDS control wiring' >&2
  exit 1
fi

host_roce_on="$(render --set modelTransfer.enabled=true --set modelTransfer.ascend.hostRoCE.enabled=true --show-only templates/model-transfer/daemonset.yaml)"
roce_amd_doc="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-amd$/{on=1} on' <<<"${host_roce_on}")"
roce_ascend_doc="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-ascend$/{on=1} on' <<<"${host_roce_on}")"
roce_nvidia_doc="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-nvidia$/{on=1} on' <<<"${host_roce_on}")"

# AMD and NVIDIA stay completely isolated when Ascend Host RoCE is enabled.
for other_doc in "${roce_amd_doc}" "${roce_nvidia_doc}"; do
  if grep -qE 'hostNetwork|dnsPolicy|host-root-dir|/host|ascend-hixlep|/etc/hixlep|ASCEND_GLOBAL_RESOURCE_CONFIG|unix:///run/model-transfer-sockets/|control-sockets|GPUSTACK_MODEL_TRANSFER_WORKER_ADDRESS|--worker-addr=' <<<"${other_doc}"; then
    echo 'hostRoCE isolation: non-ascend source DaemonSets must stay unaffected' >&2
    exit 1
  fi
  if ! grep -q '^            - --control-addr=127\.0\.0\.1:9250$' <<<"${other_doc}" \
    || ! grep -q '^              value: 127\.0\.0\.1:9250$' <<<"${other_doc}"; then
    echo 'hostRoCE isolation: non-ascend source DaemonSets must keep loopback 127.0.0.1:9250' >&2
    exit 1
  fi
done
if [[ "$(extract_config_hash "${roce_amd_doc}")" != "${default_amd_hash}" ]] \
  || [[ "$(extract_config_hash "${roce_nvidia_doc}")" != "${default_nvidia_hash}" ]]; then
  echo 'hostRoCE isolation: non-ascend config-hash must not change' >&2
  exit 1
fi

roce_ascend_hash="$(extract_config_hash "${roce_ascend_doc}")"
if [[ ! "${roce_ascend_hash}" =~ ^[0-9a-f]{64}$ ]] || [[ "${roce_ascend_hash}" == "${default_ascend_hash}" ]]; then
  echo 'hostRoCE enabled: ascend config-hash must change from disabled default' >&2
  exit 1
fi
if ! grep -q '^      hostNetwork: true$' <<<"${roce_ascend_doc}" \
  || ! grep -q '^      dnsPolicy: ClusterFirstWithHostNet$' <<<"${roce_ascend_doc}"; then
  echo 'hostRoCE enabled: ascend source Pod must set hostNetwork and ClusterFirstWithHostNet' >&2
  exit 1
fi
if grep -qE 'ascend-hixlep|/etc/hixlep' <<<"${roce_ascend_doc}"; then
  echo 'hostRoCE enabled: ascend source Pod must not declare mandatory /etc/hixlep hostPath mount' >&2
  exit 1
fi

roce_ascend_broker="$(sed -n '/^        - name: broker$/,/^        - name: worker$/p' <<<"${roce_ascend_doc}")"
roce_ascend_worker="$(sed -n '/^        - name: worker$/,/^      volumes:/p' <<<"${roce_ascend_doc}")"
roce_ascend_volumes="$(sed -n '/^      volumes:/,$p' <<<"${roce_ascend_doc}")"
if grep -qE 'host-root-dir|/host|ascend-hixlep|/etc/hixlep|ASCEND_GLOBAL_RESOURCE_CONFIG' <<<"${roce_ascend_broker}"; then
  echo 'hostRoCE enabled: broker must not receive /host mount or default ASCEND_GLOBAL_RESOURCE_CONFIG' >&2
  exit 1
fi
if ! grep -q '^            - --control-addr=unix:///run/model-transfer-sockets/control\.sock$' <<<"${roce_ascend_broker}" \
  || ! grep -q '^            - --worker-addr=unix:///run/model-transfer-sockets/worker\.sock$' <<<"${roce_ascend_broker}" \
  || grep -q -- '--control-addr=127\.0\.0\.1:9250' <<<"${roce_ascend_broker}"; then
  echo 'hostRoCE enabled: ascend broker must bind and dial Unix-domain control sockets under /run/model-transfer-sockets' >&2
  exit 1
fi
if [[ "$(grep -c '^            - name: GPUSTACK_MODEL_TRANSFER_BROKER_ADDRESS$' <<<"${roce_ascend_worker}")" -ne 1 ]] \
  || ! grep -q '^              value: unix:///run/model-transfer-sockets/control\.sock$' <<<"${roce_ascend_worker}" \
  || [[ "$(grep -c '^            - name: GPUSTACK_MODEL_TRANSFER_WORKER_ADDRESS$' <<<"${roce_ascend_worker}")" -ne 1 ]] \
  || ! grep -q '^              value: unix:///run/model-transfer-sockets/worker\.sock$' <<<"${roce_ascend_worker}"; then
  echo 'hostRoCE enabled: ascend worker must configure UDS broker and worker addresses without duplicates' >&2
  exit 1
fi
roce_bootstrap_mount="$(grep -A2 '^            - name: bootstrap$' <<<"${roce_ascend_worker}")"
if ! grep -q '^              readOnly: true$' <<<"${roce_bootstrap_mount}"; then
  echo 'hostRoCE enabled: ascend worker must keep /run/model-transfer bootstrap volume readOnly: true' >&2
  exit 1
fi
roce_sockets_worker_mount="$(grep -A2 '^            - name: control-sockets$' <<<"${roce_ascend_worker}")"
roce_sockets_broker_mount="$(grep -A2 '^            - name: control-sockets$' <<<"${roce_ascend_broker}")"
if ! grep -q '^              mountPath: /run/model-transfer-sockets$' <<<"${roce_sockets_worker_mount}" \
  || grep -q 'readOnly: true' <<<"${roce_sockets_worker_mount}" \
  || ! grep -q '^              mountPath: /run/model-transfer-sockets$' <<<"${roce_sockets_broker_mount}"; then
  echo 'hostRoCE enabled: broker and worker must mount dedicated writable control-sockets volume at /run/model-transfer-sockets' >&2
  exit 1
fi
if ! grep -q '^            - name: host-root-dir$' <<<"${roce_ascend_worker}" \
  || ! grep -q '^              mountPath: /host$' <<<"${roce_ascend_worker}"; then
  echo 'hostRoCE enabled: ascend worker must mount host-root-dir at /host' >&2
  exit 1
fi
host_root_mount_block="$(grep -A2 '^            - name: host-root-dir$' <<<"${roce_ascend_worker}")"
if ! grep -q '^              readOnly: true$' <<<"${host_root_mount_block}"; then
  echo 'hostRoCE enabled: /host mount on worker must be readOnly: true' >&2
  exit 1
fi
host_root_vol_block="$(grep -A3 '^        - name: host-root-dir$' <<<"${roce_ascend_volumes}")"
if ! grep -q '^            path: /$' <<<"${host_root_vol_block}" \
  || ! grep -q '^            type: Directory$' <<<"${host_root_vol_block}" \
  || grep -q 'DirectoryOrCreate' <<<"${host_root_vol_block}"; then
  echo 'hostRoCE enabled: host-root-dir volume must be hostPath "/" type Directory (never DirectoryOrCreate)' >&2
  exit 1
fi
if [[ "$(grep -c '^            - name: ASCEND_GLOBAL_RESOURCE_CONFIG$' <<<"${roce_ascend_worker}")" -ne 1 ]] \
  || ! grep -Fq '{"comm_resource_config.protocol_desc":["roce:host"]}' <<<"${roce_ascend_worker}" \
  || grep -q 'local_comm_res_path' <<<"${roce_ascend_worker}" \
  || grep -q 'ASCEND_LOCAL_COMM_RES' <<<"${roce_ascend_worker}"; then
  echo 'hostRoCE enabled: ascend worker must emit default flat-key ASCEND_GLOBAL_RESOURCE_CONFIG without local_comm_res_path once and leave ASCEND_LOCAL_COMM_RES unset' >&2
  exit 1
fi

# Disabling hostRootMount omits /host on ascend worker while keeping CANN 9.3 auto-generation env and updates config-hash.
host_roce_no_host_root="$(render --set modelTransfer.enabled=true --set modelTransfer.ascend.hostRoCE.enabled=true --set modelTransfer.hostRootMount.enabled=false --show-only templates/model-transfer/daemonset.yaml)"
no_host_root_amd_doc="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-amd$/{on=1} on' <<<"${host_roce_no_host_root}")"
no_host_root_ascend_doc="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-ascend$/{on=1} on' <<<"${host_roce_no_host_root}")"
no_host_root_nvidia_doc="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-nvidia$/{on=1} on' <<<"${host_roce_no_host_root}")"
if grep -qE 'host-root-dir|/host|ascend-hixlep|/etc/hixlep' <<<"${no_host_root_ascend_doc}"; then
  echo 'hostRoCE hostRootMount=false: ascend DaemonSet must omit /host and /etc/hixlep mounts' >&2
  exit 1
fi
no_host_root_ascend_worker="$(sed -n '/^        - name: worker$/,/^      volumes:/p' <<<"${no_host_root_ascend_doc}")"
if [[ "$(grep -c '^            - name: ASCEND_GLOBAL_RESOURCE_CONFIG$' <<<"${no_host_root_ascend_worker}")" -ne 1 ]] \
  || ! grep -Fq '{"comm_resource_config.protocol_desc":["roce:host"]}' <<<"${no_host_root_ascend_worker}"; then
  echo 'hostRoCE hostRootMount=false: ascend worker must still emit default CANN 9.3 ASCEND_GLOBAL_RESOURCE_CONFIG' >&2
  exit 1
fi
no_host_root_ascend_hash="$(extract_config_hash "${no_host_root_ascend_doc}")"
if [[ ! "${no_host_root_ascend_hash}" =~ ^[0-9a-f]{64}$ ]] \
  || [[ "${no_host_root_ascend_hash}" == "${roce_ascend_hash}" ]] \
  || [[ "${no_host_root_ascend_hash}" == "${default_ascend_hash}" ]]; then
  echo 'hostRoCE hostRootMount=false: config-hash must differ from both hostRootMount=true and hostRoCE=false' >&2
  exit 1
fi
if [[ "$(extract_config_hash "${no_host_root_amd_doc}")" != "${default_amd_hash}" ]] \
  || [[ "$(extract_config_hash "${no_host_root_nvidia_doc}")" != "${default_nvidia_hash}" ]]; then
  echo 'hostRoCE hostRootMount=false: non-ascend config-hash must stay unchanged' >&2
  exit 1
fi

# A null/omitted hostRootMount.enabled under --skip-schema-validation must still default to true.
null_host_root="$(render --skip-schema-validation --set modelTransfer.enabled=true --set modelTransfer.ascend.hostRoCE.enabled=true --set modelTransfer.hostRootMount.enabled=null --show-only templates/model-transfer/daemonset.yaml)"
null_host_root_ascend_doc="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-ascend$/{on=1} on' <<<"${null_host_root}")"
if [[ "$(extract_config_hash "${null_host_root_ascend_doc}")" != "${roce_ascend_hash}" ]]; then
  echo 'hostRoCE hostRootMount=null: must default to true and match default hostRoCE config-hash' >&2
  exit 1
fi

# User override of ASCEND_GLOBAL_RESOURCE_CONFIG must suppress the default and never duplicate.
host_roce_override="$(render --values - --show-only templates/model-transfer/daemonset.yaml <<'EOF'
modelTransfer:
  enabled: true
  ascend:
    hostRoCE:
      enabled: true
  env:
    ASCEND_GLOBAL_RESOURCE_CONFIG: '{"comm_resource_config.protocol_desc":["roce:host"],"local_comm_res_path":"/etc/hixlep/custom.json"}'
EOF
)"
override_ascend_doc="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-ascend$/{on=1} on' <<<"${host_roce_override}")"
override_ascend_worker="$(sed -n '/^        - name: worker$/,/^      volumes:/p' <<<"${override_ascend_doc}")"
override_ascend_hash="$(extract_config_hash "${override_ascend_doc}")"
if [[ "$(grep -c '^            - name: ASCEND_GLOBAL_RESOURCE_CONFIG$' <<<"${override_ascend_worker}")" -ne 1 ]] \
  || ! grep -Fq '/etc/hixlep/custom.json' <<<"${override_ascend_worker}"; then
  echo 'hostRoCE override: user ASCEND_GLOBAL_RESOURCE_CONFIG must replace default without duplicates' >&2
  exit 1
fi
if [[ "${override_ascend_hash}" == "${roce_ascend_hash}" ]] || [[ "${override_ascend_hash}" == "${default_ascend_hash}" ]]; then
  echo 'hostRoCE override: config-hash must reflect env override' >&2
  exit 1
fi

# User modelTransfer.env entries for chart-managed control addresses must be filtered out so
# worker env never duplicates GPUSTACK_MODEL_TRANSFER_BROKER_ADDRESS (always) or
# GPUSTACK_MODEL_TRANSFER_WORKER_ADDRESS (in Host RoCE mode) and config-hash stays on effective env.
host_roce_worker_addr_shadow="$(render --values - --show-only templates/model-transfer/daemonset.yaml <<'EOF'
modelTransfer:
  enabled: true
  ascend:
    hostRoCE:
      enabled: true
  env:
    GPUSTACK_MODEL_TRANSFER_BROKER_ADDRESS: '127.0.0.1:8888'
    GPUSTACK_MODEL_TRANSFER_WORKER_ADDRESS: '127.0.0.1:9999'
EOF
)"
shadow_ascend_doc="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-ascend$/{on=1} on' <<<"${host_roce_worker_addr_shadow}")"
shadow_ascend_worker="$(sed -n '/^        - name: worker$/,/^      volumes:/p' <<<"${shadow_ascend_doc}")"
shadow_ascend_hash="$(extract_config_hash "${shadow_ascend_doc}")"
if [[ "$(grep -c '^            - name: GPUSTACK_MODEL_TRANSFER_BROKER_ADDRESS$' <<<"${shadow_ascend_worker}")" -ne 1 ]] \
  || grep -Fq '127.0.0.1:8888' <<<"${shadow_ascend_worker}" \
  || ! grep -q '^              value: unix:///run/model-transfer-sockets/control\.sock$' <<<"${shadow_ascend_worker}" \
  || [[ "$(grep -c '^            - name: GPUSTACK_MODEL_TRANSFER_WORKER_ADDRESS$' <<<"${shadow_ascend_worker}")" -ne 1 ]] \
  || grep -Fq '127.0.0.1:9999' <<<"${shadow_ascend_worker}" \
  || ! grep -q '^              value: unix:///run/model-transfer-sockets/worker\.sock$' <<<"${shadow_ascend_worker}"; then
  echo 'hostRoCE control address filter: managed broker and worker addresses must appear once with user overrides stripped' >&2
  exit 1
fi
if [[ "${shadow_ascend_hash}" != "${roce_ascend_hash}" ]]; then
  echo 'hostRoCE control address filter: shadowed user broker/worker addresses must not alter effective config-hash' >&2
  exit 1
fi

# Changing broker session policy (source.maxSessions) or container resource requirements must move
# config-hash so OnDelete rolls the Pod.
low_sessions="$(render --set modelTransfer.enabled=true --set modelTransfer.source.maxSessions=3 --show-only templates/model-transfer/daemonset.yaml)"
low_sessions_ascend="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-ascend$/{on=1} on' <<<"${low_sessions}")"
if [[ "$(extract_config_hash "${low_sessions_ascend}")" == "${default_ascend_hash}" ]]; then
  echo 'config-hash: changing modelTransfer.source.maxSessions must change config-hash' >&2
  exit 1
fi
worker_res_2g="$(render --set modelTransfer.enabled=true --set modelTransfer.ascend.hostRoCE.enabled=true --set modelTransfer.workerResources.limits.memory=2Gi --show-only templates/model-transfer/daemonset.yaml)"
worker_res_4g="$(render --set modelTransfer.enabled=true --set modelTransfer.ascend.hostRoCE.enabled=true --set modelTransfer.workerResources.limits.memory=4Gi --show-only templates/model-transfer/daemonset.yaml)"
worker_res_2g_ascend="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-ascend$/{on=1} on' <<<"${worker_res_2g}")"
worker_res_4g_ascend="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-ascend$/{on=1} on' <<<"${worker_res_4g}")"
if [[ "$(extract_config_hash "${worker_res_2g_ascend}")" == "$(extract_config_hash "${worker_res_4g_ascend}")" ]]; then
  echo 'config-hash: changing modelTransfer.workerResources must change config-hash' >&2
  exit 1
fi
alt_cache_root="$(render --set modelTransfer.enabled=true --set modelManager.rootPath=/var/lib/gpustack/models-alt --show-only templates/model-transfer/daemonset.yaml)"
alt_cache_ascend="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-ascend$/{on=1} on' <<<"${alt_cache_root}")"
if [[ "$(extract_config_hash "${alt_cache_ascend}")" == "${default_ascend_hash}" ]]; then
  echo 'config-hash: changing modelManager.rootPath must change config-hash' >&2
  exit 1
fi
alt_runtime="$(render --set modelTransfer.enabled=true --set global.manufacturers.nvidia.runtimeName=nvidia-alt --show-only templates/model-transfer/daemonset.yaml)"
alt_runtime_nvidia="$(awk '/^---$/{on=0} /^  name: gpustack-operator-model-transfer-nvidia$/{on=1} on' <<<"${alt_runtime}")"
if [[ "$(extract_config_hash "${alt_runtime_nvidia}")" == "${default_nvidia_hash}" ]]; then
  echo 'config-hash: changing manufacturer runtimeName must change config-hash' >&2
  exit 1
fi

expect_failure invalid-host-roce-type \
  'got string, want boolean' \
  --set-string modelTransfer.ascend.hostRoCE.enabled=yes

expect_failure invalid-host-root-mount-type \
  'got string, want boolean' \
  --set-string modelTransfer.hostRootMount.enabled=yes

# Device Manager allocator controls, mixed per-manufacturer overrides, mock stage-libs,
# and multi-vendor manufacturer.env propagation.
dm_default="$(render --show-only templates/device-manager/daemonset.yaml)"
if grep -qE -- '--no-accelerator-allocator|--no-rdma-allocator' <<<"${dm_default}"; then
  echo 'device-manager default: must not emit --no-accelerator-allocator or --no-rdma-allocator' >&2
  exit 1
fi
dm_nvidia_default="$(awk '/^---$/{on=0} /^  name: gpustack-operator-device-manager-nvidia$/{on=1} on' <<<"${dm_default}")"
if ! grep -q '^            - name: GPUSTACK_ASCEND_ACCELERATABLE_RESOURCE_NAME$' <<<"${dm_nvidia_default}"; then
  echo 'device-manager multi-vendor env: every DaemonSet must carry all enabled manufacturers env' >&2
  exit 1
fi

dm_acc_off="$(render --set deviceManager.allocator.accelerator.enabled=false --show-only templates/device-manager/daemonset.yaml)"
dm_count="$(grep -c '^kind: DaemonSet$' <<<"${dm_acc_off}")"
if [[ "$(grep -c '^            - --no-accelerator-allocator$' <<<"${dm_acc_off}")" -ne "${dm_count}" ]] \
  || grep -q -- '--no-rdma-allocator' <<<"${dm_acc_off}"; then
  echo 'device-manager accelerator=false: every DaemonSet must emit --no-accelerator-allocator without --no-rdma-allocator' >&2
  exit 1
fi
if [[ "$(grep -c '^        - name: stage-libs$' <<<"${dm_acc_off}")" -ne "${dm_count}" ]] \
  || [[ "$(grep -c '^            - name: kubelet-pod-resources-dir$' <<<"${dm_acc_off}")" -ne "${dm_count}" ]]; then
  echo 'device-manager accelerator=false: stage-libs and pod-resources mount must stay active' >&2
  exit 1
fi

dm_rdma_off="$(render --set deviceManager.allocator.rdma.enabled=false --show-only templates/device-manager/daemonset.yaml)"
if [[ "$(grep -c '^            - --no-rdma-allocator$' <<<"${dm_rdma_off}")" -ne "${dm_count}" ]] \
  || grep -q -- '--no-accelerator-allocator' <<<"${dm_rdma_off}"; then
  echo 'device-manager rdma=false: every DaemonSet must emit --no-rdma-allocator without --no-accelerator-allocator' >&2
  exit 1
fi

dm_mixed="$(render \
  --set deviceManager.allocator.accelerator.enabled=true \
  --set global.manufacturers.nvidia.allocator.enabled=false \
  --set global.manufacturers.hygon.allocator.enabled=true \
  --set global.manufacturers.amd.allocator.enabled=null \
  --show-only templates/device-manager/daemonset.yaml)"
dm_mixed_nvidia="$(awk '/^---$/{on=0} /^  name: gpustack-operator-device-manager-nvidia$/{on=1} on' <<<"${dm_mixed}")"
dm_mixed_hygon="$(awk '/^---$/{on=0} /^  name: gpustack-operator-device-manager-hygon$/{on=1} on' <<<"${dm_mixed}")"
dm_mixed_amd="$(awk '/^---$/{on=0} /^  name: gpustack-operator-device-manager-amd$/{on=1} on' <<<"${dm_mixed}")"
if ! grep -q '^            - --manufacturer=nvidia$' <<<"${dm_mixed_nvidia}" \
  || ! grep -q '^            - --manufacturer=hygon$' <<<"${dm_mixed_hygon}" \
  || ! grep -q '^            - --manufacturer=amd$' <<<"${dm_mixed_amd}" \
  || ! grep -q '^            - --no-accelerator-allocator$' <<<"${dm_mixed_nvidia}" \
  || grep -q -- '--no-accelerator-allocator' <<<"${dm_mixed_hygon}" \
  || grep -q -- '--no-accelerator-allocator' <<<"${dm_mixed_amd}"; then
  echo 'device-manager mixed matrix: per-manufacturer allocator.enabled override mismatch' >&2
  exit 1
fi

expect_failure \
  'device-manager: non-boolean string allocator.enabled' \
  'global.manufacturers.nvidia.allocator.enabled must be a boolean or null' \
  --skip-schema-validation --set-string global.manufacturers.nvidia.allocator.enabled=false --show-only templates/device-manager/daemonset.yaml
expect_failure \
  'device-manager: non-boolean string allocator.accelerator.enabled' \
  'deviceManager.allocator.accelerator.enabled must be a boolean' \
  --skip-schema-validation --set-string deviceManager.allocator.accelerator.enabled=false --show-only templates/device-manager/daemonset.yaml
expect_failure \
  'device-manager: non-boolean string allocator.rdma.enabled' \
  'deviceManager.allocator.rdma.enabled must be a boolean' \
  --skip-schema-validation --set-string deviceManager.allocator.rdma.enabled=false --show-only templates/device-manager/daemonset.yaml
expect_failure \
  'device-manager: non-boolean string runtimeClasses.enabled' \
  'deviceManager.runtimeClasses.enabled must be a boolean' \
  --skip-schema-validation --set-string deviceManager.runtimeClasses.enabled=false
expect_failure \
  'device-manager: non-boolean string mock.runtimeClasses.enabled' \
  'deviceManager.mock.runtimeClasses.enabled must be a boolean' \
  --skip-schema-validation --set-string deviceManager.mock.runtimeClasses.enabled=true
expect_failure \
  'cleanup: non-boolean string cleanup.enabled' \
  'cleanup.enabled must be a boolean' \
  --skip-schema-validation --set-string cleanup.enabled=true
expect_failure \
  'external.shared: non-boolean string enabled' \
  'global.manufacturers.nvidia.allocator.external.shared.enabled must be a boolean' \
  --skip-schema-validation --set-string global.manufacturers.nvidia.allocator.external.shared.enabled=true
expect_failure \
  'external.shared: Managed mode with external.shared.enabled=true fails even when deviceManager.enabled=false' \
  'global.manufacturers.nvidia.allocator.external.shared.enabled=true requires external allocator mode' \
  --set deviceManager.enabled=false --set global.manufacturers.nvidia.allocator.external.shared.enabled=true

dm_mock="$(render --set deviceManager.mock.enabled=true --set deviceManager.mock.configMapName=mock-devices \
  --set deviceManager.allocator.accelerator.enabled=false \
  --set deviceManager.allocator.rdma.enabled=false \
  --show-only templates/device-manager/daemonset.yaml)"
if ! grep -q '^        - name: stage-libs$' <<<"${dm_mock}" \
  || ! grep -q '^            - /etc/gpustack/lib$' <<<"${dm_mock}" \
  || ! grep -q '^            path: /var/lib/gpustack/operator/lib$' <<<"${dm_mock}" \
  || ! grep -q '^            - --no-accelerator-allocator$' <<<"${dm_mock}" \
  || ! grep -q '^            - --no-rdma-allocator$' <<<"${dm_mock}"; then
  echo 'device-manager mock: must carry stage-libs and honor cluster-wide allocator flags' >&2
  exit 1
fi

echo 'model-transfer: all static renders pass'
