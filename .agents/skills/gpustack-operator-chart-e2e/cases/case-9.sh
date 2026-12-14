#!/usr/bin/env bash
#
# CASE 9 — The bundled CSI drivers coexist with default upstream installs   (MUTATING)
#
#   case-9.sh <NS>
#
# Goal:        The chart's claim that each bundled CSI driver's name makes it coexist with a
#              cluster's own install of the same upstream chart holds under a real default
#              install of both upstream charts. The node pods run host-networked on the same
#              nodes, so the drivers may share neither a health port nor a kubelet plugin
#              socket — sharing either crash-loops whichever driver starts second.
# Environment: A reachable cluster with the chart installed under the release name below and
#              both bundled CSI drivers enabled — the case AUTO-SKIPS when either release
#              CSIDriver object is absent. Outbound network: the upstream chart archives and
#              their registry images are pulled during the case. No GPU.
# Inputs:      The upstream csi-driver-nfs chart 4.13.4 and csi-s3 chart 0.43.7, from the same
#              immutable pins `hack/deps.sh` vendors, each installed the way a user would —
#              drivers nfs.csi.k8s.io and ru.yandex.s3.csi, health ports 29653/29652/19809 and
#              29663/19819, kubelet socket directories csi-nfsplugin and ru.yandex.s3.csi, all
#              at upstream defaults. ONE override: the s3 image, pinned to the release's own
#              mirror of the same version, because the published 0.43.7 archive references
#              tag "0.43.7" while the published tag is "v0.43.7" (the git source already says
#              v0.43.7 — the archive is stale), so a default install ImagePullBackOffs before
#              any coexistence question; the mirror also keeps the pull inside the release's
#              mirrored image set. The override touches nothing the case asserts. Nothing
#              mocked: real Helm releases, real DaemonSets, real kubelet registrations.
# Expected:    - both upstream releases install into their own namespace without object
#                collisions;
#              - the node DaemonSets roll out in BOTH namespaces — the crash-loop a shared
#                port or socket path causes shows up here, as a rollout that never finishes;
#              - the NFS controller Deployment rolls out in the upstream namespace (the S3
#                controller takes no host network, so there is nothing to collide);
#              - four CSIDriver objects exist: nfs.csi.k8s.io, ru.yandex.s3.csi,
#                nfs.csi.gpustack.ai, s3.csi.gpustack.ai;
#              - at least one CSINode lists all four drivers — the kubelet reached all four
#                plugin sockets on that node.
# Cleanup:     The trap uninstalls both upstream releases, deletes their namespace, and removes
#              the downloaded archives. It touches nothing of the operator release. Idempotent.
set -uo pipefail

NS="${1:?usage: case-9.sh <NS>}"
RELEASE=gpustack-operator
UPSTREAM_NS="${NS}-upstream-csi"
# The same immutable pins chart_staging() in hack/deps.sh vendors; the case installs each the
# way a user would. Fields, split on "|": chart name | archive URL | upstream driver name |
# upstream node DaemonSet | extra helm --set args (empty for none).
UPSTREAM=(
  "csi-driver-nfs|https://raw.githubusercontent.com/kubernetes-csi/csi-driver-nfs/v4.13.4/charts/v4.13.4/csi-driver-nfs-4.13.4.tgz|nfs.csi.k8s.io|csi-nfs-node|"
  "csi-driver-s3|https://thxcode.github.io/k8s-csi-s3/charts/csi-s3-0.43.7.tgz|ru.yandex.s3.csi|csi-s3-node|images.s3=docker.io/gpustack/mirrored-csi-s3-driver:v0.43.7"
)
BUNDLED_DRIVERS=(nfs.csi.gpustack.ai s3.csi.gpustack.ai)
ALL_DRIVERS=(nfs.csi.k8s.io ru.yandex.s3.csi nfs.csi.gpustack.ai s3.csi.gpustack.ai)
LIB="$(cd "$(dirname "$0")/../../_e2e-lib/scripts" && pwd)"
HELM="$(bash "${LIB}/helm.sh")" || exit 1

FAILS=0
ROWS=()
record() { ROWS+=("$1|$2|$3"); [ "$1" = FAIL ] && FAILS=$((FAILS + 1)); return 0; }

report() {
  echo
  echo "== CASE 9 — The bundled CSI drivers coexist with default upstream installs =="
  {
    echo "STATUS|CHECK|OBJECT"
    printf '%s\n' "${ROWS[@]}"
  } | column -t -s '|'
}

# One archive per UPSTREAM entry, kept parallel by index — bash 3.2 has no associative arrays.
ARCHIVES=()

cleanup() {
  # A failed `helm install` can leave a release record behind in the failed state; uninstall
  # it whenever the record exists, not only after a completed install.
  local i chart
  for i in "${!UPSTREAM[@]}"; do
    IFS='|' read -r chart _url _driver _node <<<"${UPSTREAM[$i]}"
    if "$HELM" list -n "$UPSTREAM_NS" -q 2>/dev/null | grep -qFx "upstream-${chart}"; then
      "$HELM" uninstall "upstream-${chart}" -n "$UPSTREAM_NS" --timeout 5m >/dev/null 2>&1 \
        || echo "[case-9] uninstall of upstream ${chart} failed — inspect: ${HELM} status upstream-${chart} -n ${UPSTREAM_NS}"
    fi
  done
  kubectl delete namespace "$UPSTREAM_NS" --ignore-not-found >/dev/null 2>&1 || true
  rm -f ${ARCHIVES[@]+"${ARCHIVES[@]}"}
}
trap cleanup EXIT

if ! "$HELM" status "$RELEASE" -n "$NS" >/dev/null 2>&1; then
  echo "CASE 9 SKIP — release ${RELEASE} not installed in ${NS}"
  exit 0
fi
for driver in "${BUNDLED_DRIVERS[@]}"; do
  if ! kubectl get csidriver "$driver" >/dev/null 2>&1; then
    echo "CASE 9 SKIP — release ${RELEASE} carries no ${driver}; the bundled CSI drivers are not both enabled"
    exit 0
  fi
done

# The bundled drivers' own rollout is half the contract — installing upstream beside a broken
# bundle would pass the wrong half of the test.
for entry in "${UPSTREAM[@]}"; do
  IFS='|' read -r _chart _url _driver node _sets <<<"$entry"
  if kubectl -n "$NS" rollout status "daemonset/${node}" --timeout=300s >/dev/null 2>&1; then
    record PASS "bundled node plugin rolls out" "daemonset/${node} in ${NS}"
  else
    record FAIL "bundled node plugin rolls out" "daemonset/${node} did not roll out in ${NS}"
  fi
done

echo "== downloading the upstream charts =="
for i in "${!UPSTREAM[@]}"; do
  IFS='|' read -r chart url _driver _node <<<"${UPSTREAM[$i]}"
  ARCHIVES[$i]="$(mktemp "${TMPDIR:-/tmp}/gpustack-e2e-upstream-${chart}.XXXXXX")"
  if ! curl -sSfL --retry 3 --retry-all-errors --retry-delay 3 -o "${ARCHIVES[$i]}" "$url"; then
    echo "CASE 9 SKIP — could not download the upstream ${chart} chart (offline?); coexistence needs the real defaults"
    exit 0
  fi
done

echo "== kubectl create namespace ${UPSTREAM_NS} =="
if ! kubectl create namespace "$UPSTREAM_NS" >/dev/null 2>&1; then
  kubectl get namespace "$UPSTREAM_NS" >/dev/null 2>&1 || {
    record FAIL "upstream namespace created" "${UPSTREAM_NS}"
    report
    exit 1
  }
fi

# 1. A default upstream install, exactly as a user would run it — no value overrides.
# 2. Both node plugins on the same nodes: a shared health port or socket path crash-loops the
#    upstream pods on every node the bundled one already covers, and this rollout never ends.
#    The NFS controller also binds host ports wherever the scheduler lands it.
for i in "${!UPSTREAM[@]}"; do
  IFS='|' read -r chart _url driver node sets <<<"${UPSTREAM[$i]}"
  release="upstream-${chart}"

  extra_sets=()
  [ -n "$sets" ] && extra_sets=(--set "$sets")
  echo "== helm install ${release} (upstream ${chart}, default values${extra_sets:+ + ${sets}}) =="
  if ! "$HELM" install "$release" "${ARCHIVES[$i]}" -n "$UPSTREAM_NS" ${extra_sets[@]+"${extra_sets[@]}"} --timeout 10m; then
    record FAIL "upstream release installed" "helm install of ${release} failed — an object collision is a coexistence bug"
    report
    exit 1
  fi
  record PASS "upstream release installed" "${release} in ${UPSTREAM_NS} (driver ${driver})"

  if kubectl -n "$UPSTREAM_NS" rollout status "daemonset/${node}" --timeout=300s >/dev/null 2>&1; then
    record PASS "upstream node plugin rolls out" "daemonset/${node} in ${UPSTREAM_NS}"
  else
    record FAIL "upstream node plugin rolls out" \
      "daemonset/${node} in ${UPSTREAM_NS} — check its pods for a health-port or csi.sock bind failure"
  fi

  if [ "$chart" = "csi-driver-nfs" ]; then
    if kubectl -n "$UPSTREAM_NS" rollout status deployment/csi-nfs-controller --timeout=300s >/dev/null 2>&1; then
      record PASS "upstream controller rolls out" "deployment/csi-nfs-controller in ${UPSTREAM_NS}"
    else
      record FAIL "upstream controller rolls out" "deployment/csi-nfs-controller in ${UPSTREAM_NS}"
    fi
  fi

  if kubectl get csidriver "$driver" >/dev/null 2>&1; then
    record PASS "CSIDriver exists" "$driver"
  else
    record FAIL "CSIDriver exists" "$driver"
  fi
done
for driver in "${BUNDLED_DRIVERS[@]}"; do
  if kubectl get csidriver "$driver" >/dev/null 2>&1; then
    record PASS "CSIDriver exists" "$driver"
  else
    record FAIL "CSIDriver exists" "$driver"
  fi
done

# 3. At least one node's CSINode carries ALL FOUR drivers — the kubelet registered each
#    through its own socket, which is the resource the bundled drivers no longer share.
all_registered=""
for _ in $(seq 1 12); do
  for node in $(kubectl get csinode -o name 2>/dev/null | cut -d/ -f2); do
    drivers="$(kubectl get csinode "$node" -o jsonpath='{.spec.drivers[*].name}' 2>/dev/null)"
    found=1
    for driver in "${ALL_DRIVERS[@]}"; do
      printf '%s' "$drivers" | grep -q "$driver" || { found=0; break; }
    done
    if [ "$found" -eq 1 ]; then
      all_registered="$node"
      break
    fi
  done
  [ -n "$all_registered" ] && break
  sleep 5
done
if [ -n "$all_registered" ]; then
  record PASS "one node registers all four drivers" "csinode/${all_registered}"
else
  record FAIL "one node registers all four drivers" \
    "no CSINode lists ${ALL_DRIVERS[*]}"
fi

report

if [ "$FAILS" -ne 0 ]; then
  echo
  echo "CASE 9 FAILED — ${FAILS} check(s) above."
  exit 1
fi
