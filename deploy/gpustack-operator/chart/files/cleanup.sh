#!/usr/bin/env bash
#
# Remove the leftovers that `helm uninstall gpustack-operator` does NOT clean up by
# itself:
#   - the releases installed outside the operator chart — the one the worker installs
#     from inside its own image, and the per-application releases earlier versions
#     installed before Kueue / Node Feature Discovery / the CSI drivers became
#     subcharts of the operator chart (a compatibility pass: a chart-mode uninstall
#     has already taken those workloads down with the release);
#   - the CRDs this release installed (gpustack, and Kueue when one of this operator's releases
#     in this namespace installed it);
#   - the gpustack-cpu-info NodeFeatureRule the worker applies at boot, which no release owns;
#   - the NodeFeatures the worker and the device-managers report, and the labels the worker
#     writes on Nodes directly (the topology profile and the fit labels);
#   - the finalizers that pin objects once their controllers are gone
#     (Kueue's `kueue.x-k8s.io/resource-in-use`, the operator's
#     `gpustack.ai/controlled` on Instances AND InstanceTypes);
#   - the aggregated APIServices and admission webhooks the worker registers;
#   - the orphaned cluster-scoped objects a release whose record died with the namespace
#     leaves behind (ClusterRoles/Bindings, CSIDrivers, Kueue's kube-system RoleBinding) —
#     their stale meta.helm.sh/release-name annotations make a later reinstall fail on
#     "invalid ownership metadata";
#   - the objects a failed migration hook leaves behind, including a cluster-admin
#     ClusterRoleBinding.
#
# Used in two places, both reusing this one file as the single source of truth:
#   - the gpustack-operator-e2e / gpustack-operator-chart-e2e skills run it on the
#     host against the active kube context;
#   - the chart's gated post-delete hook Job (cleanupOnUninstall=true) runs it
#     in-cluster with the operator image (which bundles kubectl + helm).
#
# Idempotent and safe to re-run. It NEVER deletes namespaces, and touches only the gpustack CRDs plus
# the Kueue ones THIS operator's releases installed — a Kueue the cluster already had is left alone,
# as are the user's own resources. NFD's CRDs are left in place entirely; see owned_crds for why.
set -uo pipefail

NS="${1:-${GPUSTACK_NAMESPACE:-gpustack-system}}"
# The Helm release this install belongs to, used to tell a subchart's Kueue/NFD CRDs from a
# standalone one's. Defaults to the conventional name for the same reason $2 does: the e2e skills run
# this script on a host with no release to ask.
RELEASE="${3:-gpustack-operator}"
# The Helm releases that may own a Kueue this operator installed: the chart release itself, the
# release the worker installs from inside the operator image, and the standalone Kueue release
# earlier versions installed. Kept byte-identical to the same line in migrate-pre.sh, and
# `make lint chart` fails when the two differ: one script deciding a Kueue is ours while the other
# does not is how an image-mode teardown stranded its CRDs.
KUEUE_RELEASES="${RELEASE},gpustack-operator-device-manager,gpustack-kueue"
echo "[cleanup] namespace=${NS} release=${RELEASE}"

# 0. Preflight. Every sweep below swallows errors by design, so against a wrong or absent
#    context the script would print "done" having deleted nothing — or worse, sweep a cluster
#    the caller never meant to touch (the patterns are broad by assumption). Refuse to run
#    blind, and name the context so a surprise is visible before anything is deleted.
#    The check carries NO --request-timeout. That flag, like --server or --token, changes the
#    client configuration, and kubectl then stops falling back to the in-cluster one: inside the
#    hook Pod it would dial localhost:8080 and fail every time. timeout(1) bounds it instead,
#    where there is one.
healthz=(kubectl get --raw=/healthz)
if command -v timeout >/dev/null 2>&1; then
  healthz=(timeout 10 "${healthz[@]}")
fi
if ! "${healthz[@]}" >/dev/null 2>&1; then
  echo "[cleanup] FATAL: cannot reach the API server of the current kubectl context" \
    "($(kubectl config current-context 2>/dev/null || echo 'none set')) — fix KUBECONFIG/context and re-run" >&2
  exit 1
fi
echo "[cleanup] context=$(kubectl config current-context 2>/dev/null || echo unknown)"

# 1. Uninstall the releases the operator chart does not own. gpustack-operator-device-manager is
#    the release the worker installs from the chart bundled into its own image (image mode, and the
#    device-manager-only install earlier versions did); the four gpustack-<application> names are
#    the pre-subchart per-application releases. Any of them may be absent — the helm status guard
#    skips those — and after a chart-mode uninstall all of them usually are.
if command -v helm >/dev/null 2>&1; then
  for r in gpustack-operator-device-manager gpustack-csi-driver-nfs gpustack-csi-driver-s3 gpustack-node-feature-discovery gpustack-kueue; do
    if helm status "${r}" -n "${NS}" >/dev/null 2>&1; then
      echo "[cleanup] helm uninstall ${r}"
      helm uninstall "${r}" -n "${NS}" --wait --timeout 120s 2>/dev/null \
        || helm uninstall "${r}" -n "${NS}" 2>/dev/null || true
    fi
  done
fi

# 2. Delete the aggregated APIServices and admission webhooks these releases registered, BEFORE
#    stripping finalizers or deleting CRDs. Once the workloads are gone their backing Services are
#    unreachable, so a finalizer-clearing patch (an update) would be rejected by a still-registered
#    validating webhook (failurePolicy: Fail) and hang; and leaving the aggregated
#    worker.gpustack.ai/v1 proxy registered makes an unversioned `kubectl get instancetypes`
#    resolve to it and fail, silently skipping the strip below.
#
#    Name patterns only NOMINATE: an external Kueue/NFD install is a supported configuration
#    (docs/operate/migration/bundled-subcharts.md) whose objects match the same names, so a candidate is
#    deleted only once the namespace of the Service it points at confirms it belongs to THIS
#    install. That confirmation is also version-blind — Helm's ownership annotations would do
#    for the chart-installed objects, but the worker registers its own at runtime and those
#    carry none.
for r in mutatingwebhookconfigurations validatingwebhookconfigurations; do
  kubectl get "${r}" -o name 2>/dev/null \
    | grep -Ei 'gpustack|kueue|nfd' \
    | while read -r obj; do
        kubectl get "${obj}" -o jsonpath='{.webhooks[*].clientConfig.service.namespace}' 2>/dev/null \
          | grep -qw "${NS}" || continue
        kubectl delete "${obj}" --ignore-not-found 2>/dev/null || true
      done
done
#    An APIService gives itself away by the namespace of the Service it proxies to — the
#    operator's aggregated APIs and Kueue's visibility pair included, whatever version
#    registered them. Plain xargs, no -I{}: the jsonpath emits the names as ONE
#    space-separated line, which -I{} would pass as a single, invalid name.
kubectl get apiservices \
  -o jsonpath='{.items[?(@.spec.service.namespace=="'"${NS}"'")].metadata.name}' 2>/dev/null \
  | xargs -r kubectl delete apiservice --ignore-not-found 2>/dev/null || true

# 3. Strip the finalizers that pin objects once their controllers are gone. Kueue pins
#    workloads/flavors/queues/checks with kueue.x-k8s.io/resource-in-use and the operator pins
#    Instances/InstanceTypes with gpustack.ai/controlled; with the controllers uninstalled these
#    never clear on their own. A CRD delete only completes once every CR of that kind is finalized,
#    so a single strip that races the delete — or is skipped by a transient discovery error while
#    the aggregated APIs drain — leaves a CR Terminating and hangs the CRD delete (most often the
#    ClusterQueue). Strip up front, then (step 4) re-strip while the CRDs drain.
#
#    The kinds are DISCOVERED from the CRDs matching the groups this release owns, not listed: a
#    list has to be edited every time a kind is added, and the one time it is forgotten the symptom
#    is an uninstall that hangs on a CRD nobody thought about.
#
#    Each is addressed as plural.VERSION.group rather than plural.group, and the version is the
#    CRD's own STORAGE version. With the worker gone the aggregated worker.gpustack.ai/v1 proxy is
#    unreachable, so an unversioned name resolves to it and silently returns nothing — which is why
#    the version is read off the CRD and put back into the name. Kueue's and NFD's kinds have no
#    aggregated proxy and are unharmed by the same treatment.
#
#    owned_crds is the one place ownership is decided, and step 4 deletes from it too — so a kind
#    can only be stripped here if it would also be deleted there.
#
#    A GROUP is not ownership. The gpustack groups are ours however they were installed, but Kueue
#    and NFD are SUBCHARTS: the CRDs this release installed carry its Helm ownership, while a Kueue
#    or NFD the cluster already had carries another release's or none at all. Matching the group
#    alone reached both — an uninstall would strip every finalizer in those groups and then delete
#    the CRDs, taking a working external installation down with it.
#
#    BOTH Helm ownership annotations, because either alone is satisfied by somebody else's release:
#    a standalone Kueue installed into this same namespace carries the same release-namespace, and a
#    release of the same name elsewhere carries the same release-name. The namespace must be this
#    one and the name one of KUEUE_RELEASES, which is the only thing that authorises deleting a CRD.
#
#    The name is a SET and not $RELEASE alone because step 1 has just uninstalled the other two.
#    Their Kueue templates its CRDs, so that uninstall removes the controller and the CRDs in one
#    pass while every ClusterQueue, ResourceFlavor, Topology and AdmissionCheck still carries
#    kueue.x-k8s.io/resource-in-use. Only this step can release them, and matching $RELEASE alone
#    skipped it on every image-mode and v0.5.x teardown, leaving the Kueue CRDs Terminating.
#
#    NFD IS DELIBERATELY ABSENT, and its CRDs are left in place. Its subchart ships them under
#    crds/, which Helm installs verbatim and never annotates — so there is no ownership to read and
#    no way to tell this install's from one the cluster already had. Deleting them on that basis
#    would be a guess with a cluster-wide blast radius. Nothing hangs as a result: NFD's CRs carry no
#    finalizer of ours, which is why the enumeration this function replaced never listed them either.
#    An operator removing NFD entirely removes its chart, which is where that decision belongs.
owned_crds() {
  kubectl get crd \
    -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.names.plural}.{.spec.versions[?(@.storage==true)].name}.{.spec.group}{" "}{.metadata.annotations.meta\.helm\.sh/release-namespace}{" "}{.metadata.annotations.meta\.helm\.sh/release-name}{"\n"}{end}' \
    2>/dev/null \
    | while read -r crd res owner_ns owner_name; do
        case "${crd}" in
          *.gpustack.ai) ;;
          *.kueue.x-k8s.io)
            [ "${owner_ns}" = "${NS}" ] && [ -n "${owner_name}" ] || continue
            case ",${KUEUE_RELEASES}," in
              *",${owner_name},"*) ;;
              *) continue ;;
            esac ;;
          *) continue ;;
        esac
        echo "${crd} ${res}"
      done
}

strip_gpustack_finalizers() {
  owned_crds | while read -r _ res; do
    # -o name drops the namespace, so `kubectl patch` on its output runs against whatever namespace
    # is current and silently misses every namespaced object — which is the hang this function
    # exists to prevent. The namespace is read out alongside the name and passed back explicitly.
    #
    # Separated by "/", which neither a namespace nor a name may contain, and NOT by a space: a
    # cluster-scoped object has an empty namespace, so a space-separated line starts with a blank
    # field that `read` folds away — putting the NAME in the namespace variable and dropping the
    # object. KVCacheBackend is cluster-scoped, so that is the very kind this would have missed.
    kubectl get "${res}" -A \
      -o jsonpath='{range .items[*]}{.metadata.namespace}{"/"}{.metadata.name}{"\n"}{end}' 2>/dev/null \
      | while IFS='/' read -r ns name; do
          [ -n "${name}" ] || continue
          kubectl patch "${res}" "${name}" ${ns:+-n "${ns}"} \
            --type=merge -p '{"metadata":{"finalizers":[]}}' 2>/dev/null || true
        done
    done
}

# 4. Delete the CRDs this release owns (gpustack, and Kueue when ours) and drain them. Kick it off
#    non-blocking, then keep stripping finalizers so any CR the delete just marked Terminating is
#    released and the CRD drains instead of hanging.
strip_gpustack_finalizers
owned_crds | while read -r crd _; do
  kubectl delete crd "${crd}" --ignore-not-found --wait=false 2>/dev/null || true
done
for _ in $(seq 1 20); do
  [ -z "$(owned_crds)" ] && break
  strip_gpustack_finalizers
  sleep 3
done

# 5. Delete the Secrets the worker provisions at runtime — its cert-manager webhook serving cert and
#    the delegated editable-settings store (gpustack-settings, a fixed name set in code). The cert
#    Secret is named "<worker-fullname>-cert", release-dependent via the chart fullname; the post-delete
#    hook passes the resolved name as $2, falling back to the conventional gpustack-operator-worker-cert.
#    Neither Secret is helm-owned (cert-manager and the worker create them), so `helm uninstall` leaves
#    them behind. Kueue's three are on the list for the same reason and carry fixed names, the subchart
#    being pinned to a "kueue" prefix; they exist only where cert-manager issued them, since a
#    self-managing Kueue has Helm own the one Secret and `helm uninstall` already took it.
#    Delete by exact name, never a label sweep, so a co-located standalone GPUStack app's
#    own Secrets are untouched.
worker_cert_secret="${2:-gpustack-operator-worker-cert}"
fullname_prefix="${worker_cert_secret%-worker-cert}"
if [ "${fullname_prefix}" = "${worker_cert_secret}" ] || [ -z "${fullname_prefix}" ]; then
  fullname_prefix="gpustack-operator"
fi
for s in "${worker_cert_secret}" gpustack-settings \
  kueue-webhook-server-cert kueue-metrics-server-cert kueue-visibility-server-cert \
  "${fullname_prefix}-model-transfer-amd-cert" \
  "${fullname_prefix}-model-transfer-ascend-cert" \
  "${fullname_prefix}-model-transfer-nvidia-cert" \
  gpustack-operator-model-transfer-amd-cert \
  gpustack-operator-model-transfer-ascend-cert \
  gpustack-operator-model-transfer-nvidia-cert; do
  kubectl -n "${NS}" delete secret "${s}" --ignore-not-found 2>/dev/null || true
done

# 6. Delete the Leases the worker holds at runtime — the lock that serializes the application
#    install across replicas, and the control-plane leader election. Both are created by the
#    worker rather than by the chart, so `helm uninstall` leaves them, and this script never
#    deletes the namespace that would take them with it.
for l in applications.worker.gpustack.ai worker.gpustack.ai; do
  kubectl -n "${NS}" delete lease "${l}" --ignore-not-found 2>/dev/null || true
done

# 7. Delete what a FAILED migration hook leaves behind. Helm removes its hook objects once they
#    succeed, but not when they fail — deliberately, so the logs survive — and among them is a
#    ClusterRoleBinding to cluster-admin. Selected by our own label and then by name, so this
#    never touches the cleanup hook's own ServiceAccount and binding, which it is running as.
for r in jobs configmaps serviceaccounts; do
  kubectl -n "${NS}" get "${r}" -l app.kubernetes.io/part-of=gpustack-operator -o name 2>/dev/null \
    | grep -E 'migrate' \
    | xargs -r -I{} kubectl -n "${NS}" delete {} --ignore-not-found 2>/dev/null || true
done
kubectl get clusterrolebindings -l app.kubernetes.io/part-of=gpustack-operator -o name 2>/dev/null \
  | grep -E 'migrate' \
  | xargs -r -I{} kubectl delete {} --ignore-not-found 2>/dev/null || true

# 8. Sweep orphaned cluster-scoped objects whose release record is already gone (it lives in the
#    namespace, so a namespace deletion kills the record but not these): ClusterRoles and
#    ClusterRoleBindings of the runtime releases and their subchart components, the CSI drivers'
#    CSIDriver objects, and the one RoleBinding Kueue's visibility server plants in kube-system.
#    Their stale meta.helm.sh/release-name annotations otherwise fail a later REINSTALL with
#    "invalid ownership metadata", and no adoption re-fires for them (TakeOwnership gates on the
#    legacy release records, which are exactly what is gone). The pattern is wider than step 2's:
#    node-feature-discovery carries no "nfd" substring and the CSI RBAC is named after the driver.
#    The "-cleanup" exclusion keeps the post-delete hook's own ClusterRoleBinding
#    ("<release>-cleanup", cluster-admin) out of the sweep: deleting it mid-run would revoke the
#    permissions every later delete in this script needs, and its lifecycle is the chart's, not
#    this script's.
#    The name pattern only nominates: a co-located standalone Kueue/NFD/CSI install in another
#    namespace matches it too, so a candidate is deleted only when Helm's ownership annotation
#    points its release at THIS namespace — everything the sweep targets is Helm-owned.
#
#    AN OBJECT WITH NO OWNERSHIP ANNOTATION AT ALL is the case that annotation test silently let
#    through, and it is the one that blocks a reinstall hardest: helm refuses to adopt an existing
#    object that carries no meta.helm.sh/release-name, so the install fails on "invalid ownership
#    metadata" naming a key that is missing rather than wrong. Measured: two Kueue ClusterRoles
#    (kueue-batch-admin-role, kueue-batch-user-role) survived a teardown without those annotations
#    and failed three consecutive installs until they were deleted by hand.
#
#    Such an object falls back to its LABELS, which Helm does not write and therefore does not
#    remove: app.kubernetes.io/managed-by=Helm plus an app.kubernetes.io/instance naming this
#    release. The fallback applies only when the annotation is ABSENT; an annotation pointing
#    somewhere else is still an answer, and still means no.
#
#    THOSE LABELS CANNOT TELL TWO NAMESPACES APART, and nothing in Helm's label set can: it carries
#    the release NAME and never its namespace, while a release name is unique per namespace rather
#    than per cluster. So a second install of this same chart under the same name in another
#    namespace stamps a byte-identical pair, and no additional label fixes that - part-of, name and
#    version are constants of the chart, not of the install.
#
#    The question is therefore put to helm, once, before the sweep: does a LIVE release of this name
#    exist in ANOTHER namespace? Only such a release can own the byte-identical labels the fallback
#    would otherwise misread, and only that is a reason to switch it off.
#
#    Both halves of that question are load-bearing, and dropping either one disables the fallback
#    exactly where it is needed most:
#      - LIVE. Helm keeps history records for uninstalled and superseded releases, so `--all` counts
#        releases that own nothing. A dead record cannot carry a label on a live ClusterRole.
#      - ANOTHER NAMESPACE. A failed install leaves a record in THIS namespace, and a failed install
#        is the ordinary way these annotation-less leftovers appear in the first place - so matching
#        this namespace's own record would let the failure that created the mess prevent its cleanup.
#
#    A QUESTION THAT COULD NOT BE ASKED IS NOT A NO. No helm binary, or a helm that errors, both
#    leave the fallback OFF: the guard's whole purpose is to withhold a delete when ownership is
#    uncertain, and "the query failed" is the most uncertain answer there is. Note that the failure
#    has to be captured separately - a pipeline's status is its LAST command's, so piping helm into
#    awk would report awk's success over helm's failure, and empty input makes awk agree.
foreign_release_holds_this_name="" # non-empty disables the label fallback
if ! command -v helm >/dev/null 2>&1; then
  foreign_release_holds_this_name="yes"
else
  # --filter takes a REGEX, and a release name may legally carry regex metacharacters: Helm accepts
  # DNS-1123 subdomains, so a dot is valid in one and would match any character here.
  release_re="$(printf '%s' "${RELEASE}" | sed 's/[][\\.*^$(){}?+|/]/\\&/g')"
  if ! helm_releases="$(helm list --all-namespaces --deployed --failed --pending \
      --filter "^${release_re}\$" 2>/dev/null)"; then
    foreign_release_holds_this_name="yes"
    echo "[cleanup] helm could not be queried; annotation-less leftovers left alone"
  # Read from the table rather than -q, because -q prints names without the namespace that the
  # second half of the question needs. NR>1 skips the header; a name and a namespace contain no
  # spaces, so positional fields are exact here.
  elif printf '%s\n' "${helm_releases}" \
      | awk -v ns="${NS}" 'NR > 1 && $2 != ns { found = 1 } END { exit !found }'; then
    foreign_release_holds_this_name="yes"
    echo "[cleanup] a live release named ${RELEASE} exists in another namespace;" \
      "annotation-less leftovers left alone"
  fi
fi

orphan_sweep() {
  local kind="$1"
  kubectl get "${kind}" -o name 2>/dev/null \
    | grep -Ei 'gpustack|kueue|nfd|node-feature|csi-nfs|csi-s3' \
    | grep -vE -- '-cleanup$' \
    | while read -r obj; do
        # One read for all three fields rather than one per field. A sweep over three kinds on a
        # large cluster issues one of these per candidate, and the fallback path needed two more.
        # Joined on "|", which none of a namespace, a release name or "Helm" can contain.
        meta="$(kubectl get "${obj}" -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-namespace}{"|"}{.metadata.labels.app\.kubernetes\.io/managed-by}{"|"}{.metadata.labels.app\.kubernetes\.io/instance}' 2>/dev/null)"
        owner_ns="${meta%%|*}"
        instance="${meta##*|}"
        managed_by="${meta#*|}"
        managed_by="${managed_by%%|*}"
        if [ -n "${owner_ns}" ]; then
          [ "${owner_ns}" = "${NS}" ] || continue
        else
          [ -z "${foreign_release_holds_this_name}" ] || continue
          [ "${managed_by}" = "Helm" ] && [ "${instance}" = "${RELEASE}" ] || continue
        fi
        echo "[cleanup] delete orphaned ${obj}"
        kubectl delete "${obj}" --ignore-not-found 2>/dev/null || true
      done
}
for r in clusterrole clusterrolebinding csidriver; do
  orphan_sweep "${r}"
done
#    Kueue's visibility RoleBinding in kube-system gets the same ownership guard.
if [ "$(kubectl -n kube-system get rolebinding kueue-visibility-server-auth-reader \
      -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-namespace}' 2>/dev/null)" = "${NS}" ]; then
  kubectl -n kube-system delete rolebinding kueue-visibility-server-auth-reader --ignore-not-found 2>/dev/null || true
fi

# 9. Delete the gpustack-cpu-info NodeFeatureRule. The worker applies it at boot in both install
#    modes, and no release owns it, so neither `helm uninstall` nor the NFD CRDs' survival (see
#    owned_crds) ever removes it. Left behind, it keeps an external NFD labelling nodes for an
#    operator that is gone, and it fails the install of any earlier version whose NFD release
#    rendered the same rule, on "exists and cannot be imported".
#
#    The fixed name only nominates; the part-of label is what confirms it. The worker puts that label
#    on the rule, and so did the per-application NFD release of v0.5.x. A rule of that name without
#    the label is somebody else's. Only this one rule is deleted: NFD itself and every other rule
#    are left alone. Pass -n "${NS}" so this reaches the rule both when the CRD is cluster-scoped
#    (kubectl ignores -n) and when a cluster's NFD scopes NodeFeatureRule per namespace.
if [ "$(kubectl -n "${NS}" get nodefeaturerules.nfd.k8s-sigs.io gpustack-cpu-info \
      -o jsonpath='{.metadata.labels.app\.kubernetes\.io/part-of}' 2>/dev/null)" = "gpustack-operator" ]; then
  kubectl -n "${NS}" delete nodefeaturerules.nfd.k8s-sigs.io gpustack-cpu-info --ignore-not-found 2>/dev/null || true
fi

# 10. Take this operator's labels off the Nodes. They come two ways, and each needs its own step.
#
#    Through NFD: the worker and every device-manager report a NodeFeature per Node, and each
#    TopologySource one per Node it covers. NFD turns those into the feature.gpustack.ai,
#    general./acceleratable.feature.gpustack.ai, gpustack.ai/managed and topology.gpustack.ai labels.
#    Their owner is the Node, so nothing garbage-collects them, and the namespace outlives the
#    release. An NFD that stays installed keeps applying them for an operator that is gone. The
#    bundled NFD's own post-delete prune takes the labels off, but the NodeFeatures survive it and
#    are applied again, stale, by the next install. Deleting them lets a running NFD withdraw what
#    it wrote. Selected ONLY by the markers this operator puts on them, never by name, so a
#    NodeFeature a user or another operator keeps in this namespace is left alone.
for sel in app.kubernetes.io/part-of=gpustack-operator-worker \
  app.kubernetes.io/part-of=gpustack-operator-device-manager topology.gpustack.ai/source-uid; do
  kubectl -n "${NS}" delete nodefeatures.nfd.k8s-sigs.io -l "${sel}" --ignore-not-found 2>/dev/null || true
done
#    Directly: the worker writes topology.gpustack.ai/profile on every Node and the fit labels
#    on every managed one, sliced-max-free-units.fit.gpustack.ai/<accelerator> and
#    shared-free-cards.fit.gpustack.ai/<accelerator>, and on a node with resource-pool cards
#    pooled-node-{exclusive,shared}-free-cards.fit.gpustack.ai/<accelerator>, plus
#    model.csi.gpustack.ai/registered while
#    kubelet lists the model-manager CSI driver. Only the worker removes them. NFD has no record
#    of these labels, so neither its prune nor the step above reaches them. The fit labels are
#    matched by those prefixes, as the worker's own IsFitLabelKey matches them, and not by the
#    whole fit.gpustack.ai domain, so a label some other tool put there is not taken for ours.
#    Removed by key, and only these keys: the rest of the gpustack.ai domains may carry labels an
#    administrator set, gpustack.ai/managed under manual node management and the
#    topology.gpustack.ai levels a TopologySource reads in nodeLabels mode, and those stay.
#    One kubectl call per Node, however many of its keys match.
kubectl get nodes \
  -o go-template='{{range .items}}{{$n := .metadata.name}}{{range $k, $v := .metadata.labels}}{{$n}} {{$k}}{{"\n"}}{{end}}{{end}}' \
  2>/dev/null \
  | awk '$2 == "topology.gpustack.ai/profile" || $2 == "model.csi.gpustack.ai/registered" || $2 ~ /^(sliced-max-free-units|shared-free-cards|pooled-node-exclusive-free-cards|pooled-node-shared-free-cards)\.fit\.gpustack\.ai\// { keys[$1] = keys[$1] " " $2 "-" }
         END { for (n in keys) print n keys[n] }' \
  | while read -r node keys; do
      echo "[cleanup] node ${node}: kubectl label ${keys}"
      # shellcheck disable=SC2086 # keys is a space-separated list of "<key>-" removal arguments
      kubectl label node "${node}" ${keys} >/dev/null 2>&1 || true
    done
#    The worker also keeps one annotation, the copy of the node's resource-pool record that a
#    Devices object is created again from. Left behind, it would bring a stale record into the
#    next install. Removing a key a Node does not carry changes nothing.
kubectl annotate nodes --all device.gpustack.ai/accelerator.pools-last-known- >/dev/null 2>&1 || true

echo "[cleanup] done"
