#!/usr/bin/env bash
#
# CASE 6 — Image mode: the worker installs the bundled chart itself   (MUTATING; run with NO chart release)
#
#   case-6.sh <NS> <TAG>
#
# Goal:        Prove the second install mode. Where no chart deploys the worker, the worker installs
#              the chart packaged into its own image — as the release named below, with itself
#              switched off — and that release carries the applications AND the device-managers.
#              This is the only mode in which the bundled tgz is actually consumed, so it is the one
#              place the version the worker computes is proven to resolve to a file that exists.
# Environment: A reachable cluster where the operator chart is NOT installed — the case AUTO-SKIPS
#              if it is. The two modes are exclusive: both installs render the same chart under the
#              same fullnameOverride, so a worker installing its own release is refused the objects
#              a chart release already owns, and never starts.
#              Needs the TAG image loaded on the cluster's nodes (build-load.sh). No GPU.
# Inputs:      Phase 1 deploys a minimal worker: ServiceAccount + cluster-admin binding + Service +
#              Deployment at THREE replicas, standing in for whatever deploys the worker when this
#              chart does not. cluster-admin is an E2E shortcut, not the chart's fine-grained role.
#              The worker gets NO --disable-applications and NO --enable-applications, which puts
#              it in charge of installing default components — and the install runs before leader
#              election, so all three drive Helm at once. One manufacturer keeps the DaemonSet set
#              small. Nothing else mocked — the chart it installs is the real tgz inside the image.
#              Phase 2 patches the worker Deployment args to append --enable-applications=model-transfer
#              and verifies the release upgrades cleanly to deploy model-transfer.
# Expected:    - Phase 1 (default image mode):
#                * a Helm release gpustack-operator-device-manager reaches "deployed" at revision 1,
#                  with no replica having restarted (three concurrent installers converge on one);
#                * its chart version equals the running binary's version (the tgz resolved);
#                * Kueue, NFD, the CSI drivers and the device-manager and model-manager DaemonSets
#                  all belong to THAT release (Helm's ownership annotation), not to a chart release
#                  and not to releases of their own;
#                * the device-manager and the model-manager run the same image as the worker;
#                * the worker's own Deployment is absent from the release (it is already running);
#                * daemonset/gpustack-operator-model-transfer-<mfr> is ABSENT (opt-in default).
#              - Phase 2 (opt-in model-transfer):
#                * patching deploy args with --enable-applications=model-transfer rolls out cleanly
#                  and advances the Helm release to "deployed" at a higher revision;
#                * daemonset/gpustack-operator-model-transfer-<mfr> exists, belongs to THAT release,
#                  and runs the worker's image in its broker container.
# Cleanup:     A trap deletes the hand-rolled worker and its cluster-admin binding, then runs the
#              shared teardown (which uninstalls that release, its CRDs, finalizers, APIServices and
#              webhooks). A teardown that ends INCOMPLETE fails the case. Idempotent and safe to
#              re-run.
set -uo pipefail

NS="${1:?usage: case-6.sh <NS> <TAG>}"
TAG="${2:?usage: case-6.sh <NS> <TAG>}"
RELEASE=gpustack-operator-device-manager
CHART_RELEASE=gpustack-operator
WORKER=gpustack-e2e-image-mode-worker
MANUFACTURER=nvidia
IMAGE="gpustack/gpustack-operator:${TAG}"
LIB="$(cd "$(dirname "$0")/../../_e2e-lib/scripts" && pwd)"
HELM="$(bash "${LIB}/helm.sh")" || exit 1

FAILS=0
ROWS=()
record() { ROWS+=("$1|$2|$3"); [ "$1" = FAIL ] && FAILS=$((FAILS + 1)); return 0; }

report() {
  echo
  echo "== CASE 6 — Image mode: the worker installs the bundled chart itself =="
  {
    echo "STATUS|CHECK|OBJECT"
    printf '%s\n' "${ROWS[@]}"
  } | column -t -s '|'
}

# The two modes cannot share a cluster: see the Environment note above.
if "$HELM" status "$CHART_RELEASE" -n "$NS" >/dev/null 2>&1; then
  echo "CASE 6 SKIP — chart release ${CHART_RELEASE} is installed; image mode needs a cluster without it"
  echo "            (run this case before the chart install, or after CASE 2's teardown)"
  exit 0
fi

# The teardown's verdict is part of this case's. A teardown that ends INCOMPLETE leaves the cluster
# in the state that fails the next install without naming its cause — Kueue CRDs Terminating under
# finalizers nobody clears — so the case exits non-zero and says so last. The case's own verdict is
# kept: an exit status that is already non-zero stays as it was.
cleanup() {
  local rc=$?
  echo "[case-6] removing the hand-rolled worker"
  kubectl -n "$NS" delete deploy,svc,sa "$WORKER" --ignore-not-found >/dev/null 2>&1 || true
  kubectl delete clusterrolebinding "$WORKER" --ignore-not-found >/dev/null 2>&1 || true
  if ! bash "$LIB/teardown.sh" "$NS" "${WORKER}-cert"; then
    echo "CASE 6 FAIL — the teardown did not leave the cluster clean; see [teardown] above"
    [ "$rc" -ne 0 ] || rc=1
  fi
  exit "$rc"
}
trap cleanup EXIT

kubectl create namespace "$NS" >/dev/null 2>&1 || true

echo "== deploying a worker with no chart behind it (image ${IMAGE}) =="
# FOUR DOCUMENTS, AND ALL FOUR ARE READ BACK. `kubectl apply` reports them in ONE stream, so a run
# where the ServiceAccount or the binding was refused and the Deployment was not still reaches the
# rollout check below — which then times out and names the image as the suspect, a diagnosis about
# something that was never wrong.
#
# The gate is the objects' EXISTENCE, not the words the apply printed. Counting ` created` lines
# instead makes the gate depend on how they came to be there: this case's namespace is created with
# `|| true` a few lines above precisely so a crashed run can be re-run, and over a surviving
# namespace apply reports `configured`/`unchanged`. The retrying kubectl shim does the same when an
# apply lands but its response is lost. The output is still captured, because a refusal's text is the
# only diagnosis of why an object is missing.
worker_out="$(kubectl apply -f - 2>&1 <<EOF
apiVersion: v1
kind: ServiceAccount
metadata:
  name: ${WORKER}
  namespace: ${NS}
---
# cluster-admin: an E2E shortcut. The chart grants the worker a fine-grained role; reproducing it
# here would only test the copy. The trap deletes this binding.
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: ${WORKER}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: cluster-admin
subjects:
  - kind: ServiceAccount
    name: ${WORKER}
    namespace: ${NS}
---
# The worker registers its aggregated APIServices against this Service, so it exists for the same
# reason the chart renders one.
apiVersion: v1
kind: Service
metadata:
  name: ${WORKER}
  namespace: ${NS}
spec:
  selector:
    app: ${WORKER}
  ports:
    - name: https
      port: 31443
      targetPort: 31443
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ${WORKER}
  namespace: ${NS}
spec:
  # Three at once, because the install runs in the worker's startup — before leader election
  # gates anything — so every replica drives Helm. One release at one revision, with no
  # replica crash-looping, is the whole assertion. One replica would prove none of it, and a
  # rolling update overlaps two even where the count is one.
  replicas: 3
  selector:
    matchLabels:
      app: ${WORKER}
  template:
    metadata:
      labels:
        app: ${WORKER}
    spec:
      serviceAccountName: ${WORKER}
      containers:
        # Named "main" because that is the container the worker reads its own image from when it
        # composes the device-manager's image.
        - name: main
          image: ${IMAGE}
          imagePullPolicy: IfNotPresent
          args:
            - gpustack-operator
            - worker
            - -v=2
            - --secure-port=31443
            - --manufacturer=${MANUFACTURER}
          env:
            - name: KUBERNETES_POD_IP
              valueFrom:
                fieldRef:
                  fieldPath: status.podIP
            - name: KUBERNETES_POD_NAME
              valueFrom:
                fieldRef:
                  fieldPath: metadata.name
            - name: KUBERNETES_POD_NAMESPACE
              valueFrom:
                fieldRef:
                  fieldPath: metadata.namespace
            - name: KUBERNETES_NODE_NAME
              valueFrom:
                fieldRef:
                  fieldPath: spec.nodeName
            - name: KUBERNETES_SERVICE_NAME
              value: ${WORKER}
EOF
)"
# Split with parameter expansion rather than `set --`, which would clobber the script's own
# positional parameters. Nothing reads them after this point today, so the difference is a footgun
# rather than a bug -- but it is one a later wrapper passing arguments would step on silently.
worker_missing=""
for spec in "serviceaccount ${NS}" "service ${NS}" "deployment ${NS}" "clusterrolebinding -"; do
  spec_kind="${spec%% *}"
  spec_ns="${spec##* }"
  if [ "$spec_ns" = "-" ]; then
    kubectl get "$spec_kind" "$WORKER" -o name >/dev/null 2>&1 \
      || worker_missing="${worker_missing} ${spec_kind}/${WORKER}"
  else
    kubectl -n "$spec_ns" get "$spec_kind" "$WORKER" -o name >/dev/null 2>&1 \
      || worker_missing="${worker_missing} ${spec_ns}/${spec_kind}/${WORKER}"
  fi
done
if [ -n "$worker_missing" ]; then
  record FAIL "the hand-rolled worker exists" \
    "absent after the apply:${worker_missing} — so the rollout below has no subject. The apply said: \
$(printf '%s' "${worker_out:-<no output at all>}" | tr '\n' ' ' | cut -c1-220)"
  report
  exit 1
fi

if ! kubectl -n "$NS" rollout status "deploy/${WORKER}" --timeout=300s >/dev/null 2>&1; then
  record FAIL "worker rollout" "deploy/${WORKER} not Available — is ${IMAGE} loaded on the nodes?"
  report
  exit 1
fi
record PASS "worker rollout" "deploy/${WORKER} Available"

# The install happens during the worker's startup, before it serves anything, and it waits for the
# applications to become Ready, so poll the release generously.
deployed=""
for _ in $(seq 1 120); do
  if "$HELM" status "$RELEASE" -n "$NS" -o json 2>/dev/null | grep -q '"status":"deployed"'; then
    deployed=1
    break
  fi
  sleep 5
done
if [ -n "$deployed" ]; then
  record PASS "worker installed the bundled chart" "release ${RELEASE} deployed"
else
  st=$("$HELM" status "$RELEASE" -n "$NS" -o json 2>/dev/null | grep -o '"status":"[a-z]*"' | head -1)
  record FAIL "worker installed the bundled chart" "release ${RELEASE} ${st:-absent} after 600s"
  report
  # The install runs inside the worker's startup, so its failure is only in the worker's log — and
  # the trap below is about to delete the pod. Print it here or it is gone.
  echo
  echo "-- worker log (the install runs during startup; the trap deletes this pod next) --"
  kubectl -n "$NS" logs "deploy/${WORKER}" --tail=30 2>&1 | tail -30
  kubectl -n "$NS" logs "deploy/${WORKER}" --previous --tail=30 2>/dev/null | tail -30
  exit 1
fi

# The version the worker computed resolved to a tgz that exists: the release's chart version is that
# same number. This is the assertion CASE 1 can only make indirectly, by comparing file names.
ver=$(kubectl -n "$NS" exec "deploy/${WORKER}" -- gpustack-operator --version 2>/dev/null \
        | awk '{for (i=1;i<NF;i++) if ($i=="version") print $(i+1)}')
ver=${ver#v}
[[ "$ver" =~ ^[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.-]+)?$ ]] || ver=0.0.0
chart=$("$HELM" list -n "$NS" -f "^${RELEASE}\$" -o json 2>/dev/null \
          | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d[0]["chart"] if d else "")' 2>/dev/null)
chart=${chart#gpustack-operator-}
if [ -n "$chart" ] && [ "$ver" = "$chart" ]; then
  record PASS "installed chart version == binary" "$chart"
else
  record FAIL "installed chart version == binary" \
    "binary [$ver] != installed chart [${chart:-none}] — the bundled tgz name and the computed version disagree"
fi

# Everything the release brought belongs to the release, and the worker and opt-in model-transfer
# are absent by default.
for entry in \
  "deploy/kueue-controller-manager|required" \
  "deploy/node-feature-discovery-master|required" \
  "daemonset/node-feature-discovery-worker|required" \
  "deploy/csi-nfs-controller|required" \
  "deploy/csi-s3-controller|required" \
  "daemonset/gpustack-operator-device-manager-${MANUFACTURER}|required" \
  "daemonset/gpustack-operator-model-manager|required"; do
  obj="${entry%|*}"
  if ! kubectl -n "$NS" get "$obj" >/dev/null 2>&1; then
    record FAIL "in the worker's own release" "$obj missing"
    continue
  fi
  # Helm's own ownership annotation, not app.kubernetes.io/instance: Helm stamps the annotation on
  # everything it manages, while the label is up to each chart (csi-driver-s3 omits it).
  owner=$(kubectl -n "$NS" get "$obj" -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-name}' 2>/dev/null)
  if [ "$owner" = "$RELEASE" ]; then
    record PASS "in the worker's own release" "$obj"
  else
    record FAIL "in the worker's own release" "$obj owner=[${owner:-none}], wanted ${RELEASE}"
  fi
done

if kubectl -n "$NS" get "daemonset/gpustack-operator-model-transfer-${MANUFACTURER}" >/dev/null 2>&1; then
  record FAIL "model-transfer absent by default" \
    "daemonset/gpustack-operator-model-transfer-${MANUFACTURER} exists — opt-in default violated"
else
  record PASS "model-transfer absent by default" \
    "daemonset/gpustack-operator-model-transfer-${MANUFACTURER} absent"
fi

if kubectl -n "$NS" get deploy/gpustack-operator-worker >/dev/null 2>&1; then
  record FAIL "release deploys no worker" "deploy/gpustack-operator-worker exists — worker.enabled was not forced off"
else
  record PASS "release deploys no worker" "none, as the overlay forces"
fi

# A device-manager that runs a different build than the worker managing it is the drift this reuse
# exists to prevent.
dm_img=$(kubectl -n "$NS" get "daemonset/gpustack-operator-device-manager-${MANUFACTURER}" \
           -o jsonpath='{.spec.template.spec.containers[0].image}' 2>/dev/null)
if [ "$dm_img" = "$IMAGE" ]; then
  record PASS "device-manager image == worker image" "$dm_img"
else
  record FAIL "device-manager image == worker image" "device-manager [${dm_img:-none}] != worker [${IMAGE}]"
fi
mm_img=$(kubectl -n "$NS" get daemonset/gpustack-operator-model-manager \
           -o jsonpath='{.spec.template.spec.containers[0].image}' 2>/dev/null)
if [ "$mm_img" = "$IMAGE" ]; then
  record PASS "model-manager image == worker image" "$mm_img"
else
  record FAIL "model-manager image == worker image" "model-manager [${mm_img:-none}] != worker [${IMAGE}]"
fi

# And it stayed one release: no per-application releases came back alongside it.
legacy=$("$HELM" list -n "$NS" -q 2>/dev/null \
  | grep -E '^gpustack-(kueue|node-feature-discovery|csi-driver-nfs|csi-driver-s3)$' | tr '\n' ' ')
if [ -z "$legacy" ]; then
  record PASS "no per-application releases" "none"
else
  record FAIL "no per-application releases" "$legacy"
fi

# Three replicas installed concurrently and left ONE revision. A second revision means a replica
# upgraded what another had just installed; more than one release row means two of them each
# created their own.
rows=$("$HELM" list -n "$NS" -f "^${RELEASE}\$" -o json 2>/dev/null \
         | python3 -c 'import json,sys; d=json.load(sys.stdin); print(len(d), d[0]["revision"] if d else "-")' 2>/dev/null)
case "$rows" in
  "1 1") record PASS "one release at one revision" "${RELEASE} revision 1" ;;
  "")    record FAIL "one release at one revision" "${RELEASE} unreadable" ;;
  *)     record FAIL "one release at one revision" "${rows% *} release(s), revision ${rows#* } — replicas raced" ;;
esac

# No replica crash-looped on the way there. A losing replica must converge on the winner's
# release, not fail its startup: a worker whose Prepare fails restarts, and two of them taking
# turns failing is what leaves the applications never installed.
pods=$(kubectl -n "$NS" get pods -l "app=${WORKER}" \
         -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.status.phase}{" "}{.status.containerStatuses[*].restartCount}{"\n"}{end}' 2>/dev/null)
running=$(printf '%s\n' "$pods" | grep -c ' Running ' || true)
restarted=$(printf '%s\n' "$pods" | awk '$3 > 0 {printf "%s(%s restarts) ", $1, $3}')
if [ "$running" -eq 3 ] && [ -z "$restarted" ]; then
  record PASS "every replica converged" "3 Running, no restarts"
else
  record FAIL "every replica converged" "${running} Running; ${restarted:-no restarts}"
fi

echo
echo "== Phase 2: opt-in model-transfer via --enable-applications=model-transfer =="
if ! kubectl -n "$NS" patch deploy "$WORKER" --type=json \
  -p='[{"op":"add","path":"/spec/template/spec/containers/0/args/-","value":"--enable-applications=model-transfer"}]' >/dev/null 2>&1; then
  record FAIL "patch worker with --enable-applications=model-transfer" "kubectl patch failed"
else
  record PASS "patch worker with --enable-applications=model-transfer" "deploy/${WORKER}"
  if ! kubectl -n "$NS" rollout status "deploy/${WORKER}" --timeout=300s >/dev/null 2>&1; then
    record FAIL "opt-in worker rollout" "deploy/${WORKER} not Available"
  else
    record PASS "opt-in worker rollout" "deploy/${WORKER} Available"
  fi

  opt_in_deployed=""
  opt_in_rev=""
  for _ in $(seq 1 120); do
    rel_info=$("$HELM" list -n "$NS" -f "^${RELEASE}\$" -o json 2>/dev/null \
                 | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d[0]["status"], d[0]["revision"]) if d else print("")' 2>/dev/null \
                 || true)
    rel_status="${rel_info%% *}"
    rel_rev="${rel_info#* }"
    if [ "$rel_status" = "deployed" ] && [ -n "$rel_rev" ] && [ "$rel_rev" -gt 1 ] 2>/dev/null; then
      opt_in_deployed=1
      opt_in_rev="$rel_rev"
      break
    fi
    sleep 5
  done
  if [ -n "$opt_in_deployed" ]; then
    record PASS "opt-in release upgraded" "release ${RELEASE} deployed at revision ${opt_in_rev}"
  else
    st=$("$HELM" status "$RELEASE" -n "$NS" -o json 2>/dev/null | grep -o '"status":"[a-z]*"' | head -1)
    record FAIL "opt-in release upgraded" "release ${RELEASE} ${st:-absent} (revision did not advance to deployed)"
    echo
    echo "-- worker log (opt-in upgrade runs during startup) --"
    kubectl -n "$NS" logs "deploy/${WORKER}" --tail=30 2>&1 | tail -30
    kubectl -n "$NS" logs "deploy/${WORKER}" --previous --tail=30 2>/dev/null | tail -30
  fi

  mt_obj="daemonset/gpustack-operator-model-transfer-${MANUFACTURER}"
  if ! kubectl -n "$NS" get "$mt_obj" >/dev/null 2>&1; then
    record FAIL "model-transfer opt-in deployed" "$mt_obj missing"
  else
    mt_owner=$(kubectl -n "$NS" get "$mt_obj" -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-name}' 2>/dev/null)
    if [ "$mt_owner" = "$RELEASE" ]; then
      record PASS "model-transfer opt-in owned by release" "$mt_obj"
    else
      record FAIL "model-transfer opt-in owned by release" "$mt_obj owner=[${mt_owner:-none}], wanted ${RELEASE}"
    fi
    mt_img=$(kubectl -n "$NS" get "$mt_obj" \
               -o jsonpath='{.spec.template.spec.containers[?(@.name=="broker")].image}' 2>/dev/null)
    if [ "$mt_img" = "$IMAGE" ]; then
      record PASS "model-transfer broker image == worker image" "$mt_img"
    else
      record FAIL "model-transfer broker image == worker image" "model-transfer broker [${mt_img:-none}] != worker [${IMAGE}]"
    fi
  fi
fi

report

if [ "$FAILS" -ne 0 ]; then
  echo
  echo "FAILED ${FAILS} check(s). Diagnose:"
  echo "  kubectl -n ${NS} logs deploy/${WORKER} --tail=200   # the install runs during startup"
  echo "  ${HELM} list -n ${NS}"
  exit 1
fi
echo "CASE 6 PASS"
