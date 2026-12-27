# Spec: External Shared-Pool Mapping, Unified Single-Container SSH Instance, and Chart Toggle Consistency

Status: Shipped
Type: Feature

## Summary

Extend GPUStack Operator's external device-plugin reuse, Instance SSH runtime, and Helm chart configuration in three coordinated tracks: (1) normalize remaining chart toggle outliers to the `<block>.enabled` object convention without flattening extensible objects; (2) support borrowing external vendor device-plugin sharing (`External` shared pools) under a documented 10-shares-per-card convention for both separate-resource-name plugins (for example NVIDIA `rename: nvidia.com/gpu.shared` and MetaX `metax-tech.com/shared-gpu`) and same-name overcommit plugins (for example NVIDIA time-slicing, Ascend 310B/310P `--shareDevCount=10`, Cambricon `env-share`, and Iluvatar `timeSlicing`); and (3) replace the privileged two-container `sshd` sidecar with a single-container, zero-intrusion static Go `gpustack-sshd` launched inside `main` via `initContainer` staging and `lifecycle.postStart`, making GPU SSH work uniformly across both `Managed` (exclusive, sliced, hardware-partitioned) and `External` (exclusive, including Pattern A coexisting) pools while deprecating `device.gpustack.ai/<mfr>.visibility` for removal after two releases (tracked in [gpustack/gpustack-operator#1043](https://github.com/gpustack/gpustack-operator/issues/1043)).

## Motivation

Three gaps remain after the opt-in `model-transfer` and whole-card `External` allocator work ([2026-12-26-opt-in-model-transfer-and-external-device-plugin.md](./2026-12-26-opt-in-model-transfer-and-external-device-plugin.md)):

1. **Helm chart toggle conventions are inconsistent** ([values.yaml](../deploy/gpustack-operator/chart/values.yaml)):
   - Most toggles already use extensible `<block>.enabled` objects (`deviceManager.hostRootMount.enabled`, `deviceManager.allocator.accelerator.enabled`, `deviceManager.topology.enabled`, `modelTransfer.ascend.hostRoCE.enabled`), which allow adding sub-fields later without breaking scalar-to-object schema changes.
   - Four outliers break that convention: `global.manufacturers.<mfr>.allocatorEnabled` (`*Enabled` suffix that cannot hold future external-mapping sub-fields), `deviceManager.createRuntimeClasses` (flat verb boolean), `deviceManager.mock.omitRuntimeClass` (inverted negative boolean), and the top-level pair `cleanupOnUninstall` / `cleanupDrainBudgetSeconds`.
   - One stale runbook sentence in [vendor-prerequisites.md](../docs/getting-started/vendor-prerequisites.md) still mentions temporarily setting `OnDelete` on `device-manager` `DaemonSet`s even though [daemonset.yaml](../deploy/gpustack-operator/chart/templates/device-manager/daemonset.yaml) hardcodes `RollingUpdate` (`maxUnavailable: 1`).
2. **`External` mode cannot reuse vendor-native shared device-plugin capabilities**:
   - Today `External` mode models 1:1 whole-card `Exclusive` allocations only and caps over-advertised capacities (`capacity > physicalCards`) back to `physicalCards`.
   - Several vendor Kubernetes device plugins natively expose shared GPU/NPU ownership when configured for 10 shares per physical card:
     - **Separate shared resource name (Pattern A)**: NVIDIA `k8s-device-plugin` (`sharing.timeSlicing.resources[].rename: nvidia.com/gpu.shared, replicas: 10`) and MetaX (`mode=shared, shareNum: 10` exposing `metax-tech.com/shared-gpu`). Because the resource name differs from `<base>`, Kueue can account for whole cards (`1.0`) and shared claims (`0.1`) simultaneously in the same cluster and pool.
     - **Same-name overcommit (Pattern B)**: NVIDIA without `rename`, Ascend 310B/310P (`--shareDevCount=10`), Cambricon (`--mode=env-share --virtualization-num=10`), and Iluvatar (`sharing.timeSlicing.replicas=10`). Because `<base>` itself carries 10 shares per card, Kueue maps `<base>` to `0.1` card (`160000` credits) cluster-wide for that manufacturer, making its external nodes shared-only (`EX=0, SH=10*physicalCards`).
3. **Accelerated SSH `Instance`s are rejected on `External` and `Mixed` pools, and `Managed` SSH depends on a privileged sidecar plus `.visibility`**:
   - Today [instance.go](../pkg/worker/controllers/worker/instance.go) deploys an `sshd` sidecar with `CAP_SYS_ADMIN`, `CAP_SYS_PTRACE`, and `shareProcessNamespace: true`. Its `/chroot.sh` uses `nsenter` to enter `main`'s namespaces, but `nsenter` does not change cgroup membership ([2026-07-26-ssh-sidecar-partition-visibility.md](./2026-07-26-ssh-sidecar-partition-visibility.md)).
   - Because device-cgroup permissions belong to `sshd`'s own container cgroup, `sshd` must request `device.gpustack.ai/<mfr>.visibility` from GPUStack's managed allocator. In `External` mode, kubelet invokes the external plugin for `main` concurrently during Pod admission, so `device-manager` cannot know which physical card UUID(s) `main` received at `Allocate` time without violating multi-tenant isolation.
   - Running a static, zero-dependency SSH server directly inside `main`'s own container cgroup solves both `Managed` and `External` modes uniformly: the SSH session inherits `main`'s exact device cgroup (whole card, logical slice, shared card, hardware partition, or external plugin allocation) with zero `CAP_SYS_ADMIN`, zero `CAP_SYS_PTRACE`, zero `shareProcessNamespace`, and zero `.visibility` co-allocation.

### Goals

- **Target users**: Platform operators running GPUStack Operator in either `Managed` or `External` vendor device-plugin mode, and developers using SSH-enabled CPU or GPU `Instance`s across any supported accelerator mode.
- Standardize chart toggle outliers under extensible `<block>.enabled` objects (`global.manufacturers.<mfr>.allocator.enabled`, `deviceManager.runtimeClasses.enabled`, `deviceManager.mock.runtimeClasses.enabled`, and `cleanup.enabled` / `cleanup.drainBudgetSeconds`) while preserving all existing `<block>.enabled` objects untouched.
- Support borrowing external vendor device-plugin sharing via `global.manufacturers.<mfr>.allocator.external.shared` (`enabled`, `resourceName`) under the documented 10-shares-per-card convention (`SharedResourceMaxSize = 10`):
  - Pattern A (distinct `resourceName`, e.g. `nvidia.com/gpu.shared`, `metax-tech.com/shared-gpu`): support node-level exclusive and shared coexistence within the same manufacturer and pool; `PodWebhook` translates `<base>.shared` to `resourceName` on standalone Pods, while `Job`/`Deployment` templates may request `resourceName` directly and pass through Kueue TAS, `WorkloadWebhook`, and Gate 3 cleanly.
  - Pattern B (empty or equal `resourceName`, reusing `<base>`): map `<base>` to `0.1` card (`160000` credits) in Kueue and classify `<base>` as `ResourceFamilyShared` for that manufacturer cluster-wide, treating its external nodes as shared-only (`EX=0`, `SH=10*physicalCards`); standalone Pods using `<base>.shared` translate to `<base>`, while `Job`/`Deployment` templates request `<base>` directly.
- Replace the two-container `sshd` sidecar with a single-container static Go `gpustack-sshd` staged by an `initContainer` (`stage-ssh-server`) and started inside `main` via `lifecycle.postStart` listening on `:22` with TCP `:22` startup, readiness, and liveness probes, supporting both `Managed` and `External` accelerated SSH `Instance`s and CPU-only SSH `Instance`s.
- Preserve and tighten the SSH runtime security and UX contract: standard CPU/GPU SSH sessions strip `CapEff=0`, `CapBnd=0`, and deny `mknod` (`EPERM`) while tolerating cluster policies that already dropped `CAP_SETPCAP`; RDMA `Instance`s (`spec.resources.interface > 0`) retain `CAP_IPC_LOCK` and `CAP_SYS_RESOURCE` in SSH sessions; `privileged: true` `Instance`s skip `capdrop`; both PTY and non-PTY `"shell"` sessions print the welcome banner and launch the login shell, `"exec"` emits zero banner, SFTP, TCP `-L`, Unix-socket forwarding, hot-reloaded `authorized_keys`, and arbitrary workload images (including empty `spec.command` on long-running images) all work cleanly.
- Deprecate `device.gpustack.ai/<mfr>.visibility` across code, runtime logs, and docs while keeping `device-manager` serving `.visibility` for two releases for pre-upgrade 2/2 Pods, tracked for removal in [gpustack/gpustack-operator#1043](https://github.com/gpustack/gpustack-operator/issues/1043).
- Fix the stale `OnDelete` advice in [vendor-prerequisites.md](../docs/getting-started/vendor-prerequisites.md) alongside the new documentation updates.

### Non-Goals

- Flattening existing `<block>.enabled` objects (`deviceManager.hostRootMount.enabled`, `deviceManager.allocator.accelerator.enabled`, `deviceManager.topology.enabled`, `deviceManager.metrics.*.enabled`, `modelTransfer.hostRootMount.enabled`, `modelTransfer.ascend.hostRoCE.enabled`) into scalar booleans.
- Backward-compatibility shims for renamed chart values (`allocatorEnabled`, `createRuntimeClasses`, `omitRuntimeClass`, `cleanupOnUninstall`, `cleanupDrainBudgetSeconds`).
- Integrating HAMi (`Project-HAMi/hami`) or external `.sliced*` / `.partitioned*` mappings (deferred to a dedicated follow-up spec).
- Configurable per-manufacturer `replicasPerCard` values other than `10` (the 10-shares-per-card convention stays aligned with `nodefeature.SharedResourceMaxSize = 10` and Kueue `160000` credits per share; administrators align vendor plugin replica counts via documentation).
- Transparent `<base>.shared -> <sharedRes>` mutation on higher-level Kubernetes controllers (`Job`, `Deployment`, `StatefulSet`, `JobSet`, `LeaderWorkerSet`) when `sharedRes != <base>.shared`: Kueue TAS evaluates `Workload` pod-set templates before any Pod exists, so higher-level templates must request `<sharedRes>` directly (which `pkg/nodefeature`, Kueue, `WorkloadWebhook`, and Gate 3 accept natively).
- Enforcing cross-card spread on external shared multi-share requests (`> 1`): external vendor plugins may place multiple shared units on the same physical card; this semantic difference is documented explicitly.
- Removing `device.gpustack.ai/<mfr>.visibility` from `device-manager` in this release (kept for two releases for rolling-upgrade compatibility with existing 2/2 SSH `Instance` Pods).
- Replacing `sshd` inside already-running pre-upgrade 2/2 `Instance` Pods without recreating those Pods.

## Proposal

Deliver three cohesive capabilities in one spec and implementation cycle:

1. **Track 1 — Chart Configuration Consistency (Extensible `<block>.enabled` Convention)**:
   - Refactor chart toggle outliers in [values.yaml](../deploy/gpustack-operator/chart/values.yaml), templates, schema, image-mode overlay ([apps_gpustack_operator.go](../pkg/worker/kuberess/apps_gpustack_operator.go)), tests, and docs:
     - `global.manufacturers.<mfr>.allocatorEnabled` → `global.manufacturers.<mfr>.allocator.enabled`
     - `deviceManager.createRuntimeClasses` → `deviceManager.runtimeClasses.enabled`
     - `deviceManager.mock.omitRuntimeClass` → `deviceManager.mock.runtimeClasses.enabled` (default `false`, inverted from `omitRuntimeClass: true`)
     - `cleanupOnUninstall` / `cleanupDrainBudgetSeconds` → `cleanup.enabled` / `cleanup.drainBudgetSeconds`
   - Keep `ledgerReleaseTerminatedPods` and all existing `<block>.enabled` objects unchanged.
2. **Track 2 — External Vendor `.shared` Shared-Pool Mapping (10 Shares / Card)**:
   - Add `global.manufacturers.<mfr>.allocator.external.shared` (`enabled: false`, `resourceName: ""`) with validation independent of `deviceManager.enabled`, and propagate the external shared resource configuration to `worker`, `device-manager`, image-mode overlay, and Kueue `resources.transformations` ([_helpers.tpl](../deploy/gpustack-operator/chart/templates/_helpers.tpl)).
   - Teach [knowns.go](../pkg/nodefeature/knowns.go) to recognize Pattern A custom `sharedRes` and Pattern B `<base>` as `ResourceFamilyShared` so `PodWebhook`, `WorkloadWebhook`, Gate 3 (`NodeDevicesAdmissionReconciler`), and retirement controllers classify shared resources identically with zero deadlocks or validation bypasses.
   - Extend `DevicesGroup` ([devices.go](../api/worker/v1alpha1/devices.go)), source-side `NodeFeature` gating ([detector.go](../pkg/devicemanager/detector/detector.go)), external ledger accounting ([external_ledger.go](../pkg/deviceplugin/external_ledger.go), [kubelet_allocations.go](../pkg/deviceplugin/kubelet_allocations.go), [controller.go](../pkg/deviceplugin/controller.go)), `InstanceType` / `AcceleratorType` capacity views, `NodeFitLabelReconciler`, Gate 3, Retirement/Elastic projections, and all five admission webhooks (`Pod`, `Workload`, `Instance`, `ModelDeployment`, `ModelDeploymentForger`) to support Pattern A and Pattern B external shared pools cleanly.
3. **Track 3 — Unified Single-Container Static SSH `Instance` and `.visibility` Deprecation**:
   - Build a single static `CGO_ENABLED=0` Go binary `gpustack-sshd` under `cmd/gpustack-sshd/` + `pkg/sshserver/` packaged into a minimal `FROM scratch` staging image in [pack/ssh-server/Dockerfile](../pack/ssh-server/Dockerfile).
   - Update `InstanceReconciler` ([instance.go](../pkg/worker/controllers/worker/instance.go)) to drop the `sshd` sidecar container, `ShareProcessNamespace`, `CAP_SYS_ADMIN`, `CAP_SYS_PTRACE`, and `.visibility` requests for newly created SSH `Instance` Pods; instead, stage `gpustack-sshd` and its ephemeral host key via `initContainer` (`stage-ssh-server`, with explicit `Resources` and bounded `emptyDir.SizeLimit`), mount read-only into `main`, launch `gpustack-sshd serve --daemonize` on `:22` via `lifecycle.postStart` with `--workspace` and explicit capability flags (`--keep-caps` for RDMA, `--privileged` for privileged Instances), and attach TCP `:22` `startupProbe`, `readinessProbe`, and `livenessProbe`.
   - Remove the `External`/`Mixed` accelerated SSH rejection from [instance.go](../pkg/worker/webhooks/worker/instance.go), mark `.visibility` deprecated in code/logs/docs while keeping `device-manager` serving it for two releases, and track eventual removal in [gpustack/gpustack-operator#1043](https://github.com/gpustack/gpustack-operator/issues/1043).

### User Stories

#### Story 1
As a cluster administrator configuring GPUStack Operator with Helm, I want every feature toggle in `values.yaml` to follow one consistent `<block>.enabled` convention so that future sub-options fit naturally without awkward `*Enabled` suffixes or inverted `omit*` flags.

#### Story 2
As a cluster administrator running external vendor device plugins configured for 10 shares per accelerator (such as NVIDIA time-slicing or MetaX `mode=shared`), I want GPUStack Operator to map those external shared resources into `.shared` pools with accurate Kueue credits and foreign-Pod accounting so that workloads can share accelerators without installing GPUStack's managed allocator.

#### Story 3
As a developer launching a GPU `Instance` with SSH access on either a `Managed` or an `External` pool, I want SSH to connect directly into my workload environment with exact access to my allocated accelerator(s) (whole card, sliced, or hardware-partitioned) and no extra privileged sidecar container.

#### Story 4
As an operator upgrading an existing cluster, I want pre-existing 2/2 SSH `Instance` Pods that still request `device.gpustack.ai/<mfr>.visibility` to keep working during the deprecation window while newly created `Instance`s use the unified single-container SSH architecture.

### Core Features & Acceptance Criteria

#### F1 — Consistent Chart Toggle Schema (`<block>.enabled`)

- Rename the four toggle outliers in [values.yaml](../deploy/gpustack-operator/chart/values.yaml), templates, schema, image-mode overlay, chart CI, helper scripts (`hack/lib/helm.sh`, `.agents/skills/_e2e-lib/scripts/deploy.sh`), webhook refusal messages ([pod.go](../pkg/worker/webhooks/worker/pod.go)), and Go chart tests ([chart_test.go](../pkg/worker/kuberess/chart_test.go)):
  - `global.manufacturers.<mfr>.allocatorEnabled` → `global.manufacturers.<mfr>.allocator.enabled` (`null` default; inherits `deviceManager.allocator.accelerator.enabled`; strict `kindIs "bool"` or `null` validation preserved).
  - `deviceManager.createRuntimeClasses` → `deviceManager.runtimeClasses.enabled` (`true` default; strict template `kindIs "bool"` check).
  - `deviceManager.mock.omitRuntimeClass` → `deviceManager.mock.runtimeClasses.enabled` (`false` default; strict template `kindIs "bool"` check; when `false` and `deviceManager.mock.enabled` is `true`, skip rendering [runtimeclass.yaml](../deploy/gpustack-operator/chart/templates/device-manager/runtimeclass.yaml) and emit `GPUSTACK_<MFR>_ACCELERATABLE_RUNTIME_NAME=""` on `worker/deployment.yaml` so workloads omit `runtimeClassName`).
  - `cleanupOnUninstall` / `cleanupDrainBudgetSeconds` → `cleanup.enabled` (`false` default; strict template `kindIs "bool"` check) / `cleanup.drainBudgetSeconds` (`210` default, minimum `1`) across [job-pre.yaml](../deploy/gpustack-operator/chart/templates/cleanup/job-pre.yaml), [job-post.yaml](../deploy/gpustack-operator/chart/templates/cleanup/job-post.yaml), `job-pre-kueue.yaml`, `configmap.yaml`, `rbac.yaml`, and `NOTES.txt`.
- Preserve `ledgerReleaseTerminatedPods` and all existing `<block>.enabled` objects unchanged.
- **Acceptance criteria**:
  - `make generate chart`, `make lint chart`, `go test ./pkg/worker/kuberess/...`, and all scripts under `deploy/gpustack-operator/chart/ci/` pass with zero references to the old key names.
  - Non-boolean values passed via `--set-string` (even under `--skip-schema-validation`) to `global.manufacturers.<mfr>.allocator.enabled`, `deviceManager.runtimeClasses.enabled`, `deviceManager.mock.runtimeClasses.enabled`, or `cleanup.enabled` fail chart rendering loudly.

#### F2 — External Vendor `.shared` Shared-Pool Mapping (10 Shares / Card)

- **Chart values, validation, and image-mode propagation** ([values.yaml](../deploy/gpustack-operator/chart/values.yaml), [_helpers.tpl](../deploy/gpustack-operator/chart/templates/_helpers.tpl), [apps_gpustack_operator.go](../pkg/worker/kuberess/apps_gpustack_operator.go)):
  - Extend `global.manufacturers.<mfr>.allocator`:
    ```yaml
    allocator:
      enabled: null
      external:
        shared:
          enabled: false
          resourceName: ""
    ```
  - Validate `external.shared.enabled` in a shared validation template independent of `deviceManager.enabled` (so `deviceManager.enabled=false` with `worker.enabled=true` and `kueue.enabled=true` cannot bypass validation): fail fast when `external.shared.enabled` is `true` while the manufacturer's effective allocator mode is `Managed` (`allocator.enabled == true`, or `allocator.enabled == null` with `deviceManager.allocator.accelerator.enabled == true`), or when `external.shared.enabled` is non-boolean.
  - Propagate per-manufacturer external shared settings to `worker` and `device-manager` via `GPUSTACK_<MFR>_EXTERNAL_SHARED_ENABLED=true` and `GPUSTACK_<MFR>_EXTERNAL_SHARED_RESOURCE_NAME=<name>`, and mirror those variables into `global.manufacturers.<mfr>.allocator.external.shared` inside image-mode `apps_gpustack_operator.go`.
- **Kueue `resources.transformations`** ([_helpers.tpl](../deploy/gpustack-operator/chart/templates/_helpers.tpl)):
  - Pattern A (`external.shared.enabled: true` and `sharedRes != ""` and `sharedRes != base`): keep `<base>` → `1600000` credits and `<base>.shared` → `160000` credits; if `sharedRes != <base>.shared` (for example `metax-tech.com/shared-gpu`), also emit `<sharedRes>` → `160000` credits.
  - Pattern B (`external.shared.enabled: true` and `sharedRes == ""` or `sharedRes == base`): emit `<base>` → `160000` credits (`1/10` card) instead of `1600000`, so Kueue charges `0.1` card per external share for both translated Pods and native/foreign Pods.
- **Unified resource-family algebra in `pkg/nodefeature`** ([knowns.go](../pkg/nodefeature/knowns.go)):
  - Parse `GPUSTACK_<MFR>_EXTERNAL_SHARED_ENABLED` and `GPUSTACK_<MFR>_EXTERNAL_SHARED_RESOURCE_NAME`.
  - Expose `IsExternalSharedEnabled(mfr)`, `IsExternalSharedPatternB(mfr)`, `GetExternalSharedResourceName(mfr)`, and `BaseResourceOf(name)`:
    - Pattern A custom `sharedRes` (e.g. `metax-tech.com/shared-gpu`) resolves in `ResourceFamilyOf` as `ResourceFamilyShared` with base `<base>`.
    - Pattern B `<base>` (when `IsExternalSharedPatternB(mfr)` is true) resolves in `ResourceFamilyOf` as `ResourceFamilyShared` with base `<base>`.
  - Route `PodWebhook` (`acceleratorBaseOf`, `validatePodAcceleratorRequest`), `WorkloadWebhook`, Gate 3 (`parseFamilyDemands`, `isCardKey`), and retirement (`acceleratorResourceManufacturer`) through these shared `pkg/nodefeature` helpers so Pattern A custom `sharedRes` and Pattern B `<base>` never bypass normative Pod rules or deadlock Gate 3.
- **Node classification, `NodeFeature` gating, kubelet verification, and multi-share ledger** ([devices.go](../api/worker/v1alpha1/devices.go), [detector.go](../pkg/devicemanager/detector/detector.go), [controller.go](../pkg/deviceplugin/controller.go), [external_ledger.go](../pkg/deviceplugin/external_ledger.go), [kubelet_allocations.go](../pkg/deviceplugin/kubelet_allocations.go)):
  - Add optional `ExternalResourceMode` (`""` / `"Exclusive"` / `"Shared"`, protobuf tag 13) on `v1alpha1.DevicesGroup` (empty treated as `Exclusive` for backward compatibility).
  - Pattern A node detection (consistently checking `Status.Capacity` across both `detector.go` and `desiredExternalConditions` to eliminate grace-period split-brain):
    - `capacity[base] > 0` and `capacity[sharedRes] == 0` → External `Exclusive` (`EX = min(cap, physicalCards)`, `SH = 0`).
    - `capacity[sharedRes] > 0` and `capacity[base] == 0` → External `Shared` (`EX = 0`, `SH = min(cap, 10*physicalCards)`).
    - Both `capacity[base] > 0` and `capacity[sharedRes] > 0` on the same node → fail closed with `ExternalResourceReady=False` (`AmbiguousExternalResources`) and withhold `acceleratable.feature.gpustack.ai/<mfr>-<id>*` labels.
    - Neither advertised (`0` on both) → withhold `acceleratable.feature.gpustack.ai/<mfr>-<id>*` labels and emit `ExternalResourceReady=False`.
  - Pattern B node detection:
    - `capacity[base] > 0` → External `Shared` (`EX = 0`, `SH = min(cap, 10*physicalCards)`).
    - `capacity < 10*physicalCards` → emit `ExternalCapacityDegraded=True` (`PartialExternalSharedCapacity`) and reserve the missing share deficit as unavailable (`Remaining` reduced accordingly).
    - `capacity > 10*physicalCards` → emit `ExternalCapacityWarning=True` (`ExternalSharedCapacityOverAdvertised`) and cap usable shares at `10*physicalCards`.
  - Multi-share external ledger & kubelet verification:
    - Extend `externalCardSlot` to track `occupiedShares` (`0..10`), normalize vendor time-slicing device IDs (`strings.Cut(id, "::")`) in Pass 1 UUID attribution, and pack remaining shares deterministically across healthy cards in Pass 2 (`160000` units per share, honoring `GPUSTACK_LEDGER_RELEASE_TERMINATED_PODS`).
    - Update `verifyExternalKubeletContainer` to permit containers holding a configured external `sharedRes` (including `nvidia.com/gpu.shared`) when none of their kubelet device IDs parse as GPUStack 3-segment `ResourceToken`s, while still returning `DrainRequired` for un-drained Managed `.shared` Pods carrying GPUStack tokens; update Managed-side `verifyKubeletAllocations` to also flag lingering custom `sharedRes` Pods during External→Managed switches.
    - Include configured `sharedRes` in `knownExternalAcceleratorResources` (`nodeExternalCapacityChanged` on both `Capacity` and `Allocatable`, `podLedgerEventPredicate`, `podUpdateChangesLedger`).
- **Control-plane pools, fit labels, Gate 3, Retirement/Elastic, and webhooks** ([instance_type.go](../pkg/worker/controllers/worker/instance_type.go), [accelerator_type.go](../pkg/worker/controllers/worker/accelerator_type.go), [node_fit_label.go](../pkg/worker/controllers/worker/node_fit_label.go), [node_devices_admission.go](../pkg/worker/controllers/worker/node_devices_admission.go), [pod.go](../pkg/worker/webhooks/worker/pod.go)):
  - `InstanceType` and `AcceleratorType`: aggregate External `Exclusive` groups into `EX` (never `SH`) and External `Shared` groups into `SH` (never `EX`), counting `rem / sharedUnit` whenever `Mode == None || Mode == Shared` (handling degraded partial cards) and computing `ormShared = max(ormShared, nodeShared)` on External `Shared` nodes.
  - `NodeFitLabelReconciler`: on External `Shared` groups, emit total free shares (`sum(card.freeShares())`) into `fit.feature.gpustack.ai/<aKey>.shared-free-cards` so `WorkloadWebhook` and Kueue TAS route multi-share requests (`qty > physicalCards` up to `10 * physicalCards`) onto External `Shared` nodes and skip External `Exclusive` nodes.
  - Gate 3 (`NodeDevicesAdmissionReconciler` + `node_devices_inflight.go`): allow `Exclusive` only on External `Exclusive` cards and `Shared` only on External `Shared` cards; in `fitSharedDemand`, judge External `Shared` nodes by total free shares (`sum(freeShares) >= need.cards`) while keeping distinct-card checking on Managed nodes; include external `sharedRes` in `externalBaseResourceSet` / `podCharged` so bound External `Shared` Pods are never double-counted in `inflightDemands`.
  - Retirement & Elastic EP (`model_deployment_retirement_release.go`, `model_deployment_elastic_allocation.go`): include `group.ExternalResourceMode` in `devicesInventoryProjection` and check both `<base>` and `sharedRes` in `sameNodeExternalCapacity`.
  - Webhooks (`PodWebhook`, `WorkloadWebhook`, `InstanceWebhook`, `ModelDeploymentWebhook`, `ModelDeploymentForgerWebhook`):
    - `PodWebhook.Default`: rewrite `<base>.shared: k` → `<sharedRes>: k` on standalone Pods when `sharedRes != <base>.shared`; skip distinct-card `pinSharedCardCount` on External `Shared` pools.
    - Higher-level Kueue workloads (`Job`, `Deployment`, `StatefulSet`, etc.) targeting Pattern A custom `sharedRes` or Pattern B `<base>` specify `<sharedRes>` directly in their Pod template and pass natively through `WorkloadWebhook`, Kueue TAS, and Gate 3.
    - Allow `.shared` / `<sharedRes>` requests against `External` pools with `SH > 0`; reject `.shared` on External `Exclusive`-only pools (`SH == 0`).
    - Reject whole-card `Exclusive` CRD requests (`Instance`, `ModelDeployment`, and `ModelDeploymentForger` including nil/whole-card `sandbox.resources`) against External `Shared`-only pools (`EX == 0 && SH > 0`) with an actionable error.
    - Continue rejecting `.sliced*` and `.partitioned*` on `External` pools.
- **Acceptance criteria**:
  - Pattern A (e.g., NVIDIA `nvidia.com/gpu.shared` or MetaX `metax-tech.com/shared-gpu`): a 2-node pool with Node A advertising `<base>=8` and Node B advertising `<sharedRes>=80` reports `EX=8, SH=80`, routes whole-card Pods exclusively to Node A, routes `.shared` Pods (and `Job`s using `<sharedRes>`) exclusively to Node B with zero Gate 3 double-counting and zero `DrainRequired` false positives, accounts for foreign shared Pods, and fails closed on an ambiguous node advertising both resources.
  - Pattern B (`resourceName: ""` reusing `<base>`): an 8-card node advertising `<base>=80` reports `EX=0, SH=80, SH.OnceMaxRequest=80`, charges `160000` credits/share in Kueue, classifies `<base>` as `ResourceFamilyShared` without Gate 3 deadlock, translates standalone `<base>.shared: k` → `<base>: k`, admits `k=2` on a 1-card 10-share node, caps `capacity > 80` with `ExternalCapacityWarning`, degrades `capacity < 80` with `ExternalCapacityDegraded`, and rejects whole-card Exclusive CRD submissions across `Instance`, `ModelDeployment`, and `ModelDeploymentForger` webhooks.

#### F3 — Unified Single-Container Static SSH Server (`gpustack-sshd`)

- Implement a standalone, zero-CGO static Go binary `cmd/gpustack-sshd/` + `pkg/sshserver/` packaged into a minimal `FROM scratch` staging image in [pack/ssh-server/Dockerfile](../pack/ssh-server/Dockerfile) (`linux/amd64` and `linux/arm64`):
  - **Stage mode (`gpustack-sshd stage --dest /var/run/gpustack/ssh`)**: atomically copies itself (`0555`) and generates an ephemeral Ed25519 host key (`0600`) inside the Pod-private `emptyDir`.
  - **Daemonize mode (`gpustack-sshd serve --daemonize --listen :22 --host-key /var/run/gpustack/ssh/host_key --authorized-keys /var/run/sshd-authorized-keys/authorized_keys --workspace <mount>`)**: spawns the detached daemon (`Setsid: true`) with child FDs `0/1/2` explicitly rebound to `/dev/null` (preventing containerd CRI `ExecSync` pipe hangs), waits on a private bounded readiness pipe until `:22` is bound and listening, closes the pipe, and exits `0` promptly (< 1s) or non-zero with a clear error if `:22` fails to bind.
  - **SSH protocol and runtime contract**:
    - Public-key authentication only for user `root`, hot-reading `/var/run/sshd-authorized-keys/authorized_keys` by path on every connection (surviving Kubernetes Secret atomic symlink swaps; falling back to `SSH_PUBLIC_KEY` env only when the file does not exist).
    - `"shell"` sessions (both PTY with `"pty-req"` and non-PTY heredoc sessions like `ssh host <<'CMDS'`): print the welcome banner (reading container cgroup/OS/workspace stats without `nsenter`, emitting ANSI clear only when a PTY is active) and launch the detected login shell (`/bin/bash`, `/usr/bin/bash`, `/bin/zsh`, `/usr/bin/zsh`, fallback `/bin/sh`) with `-l`; handle `"pty-req"`, `"window-change"` (`TIOCSWINSZ`), `"env"`, and `"signal"` (to `-pgid`).
    - Non-interactive `"exec"` (`ssh host '<cmd>'`, `scp -O`, `rsync`, VS Code Remote-SSH bootstrap): run `$TARGET_SHELL -c "<cmd>"` with **zero banner output**, drain stdout and stderr completely before sending `"exit-status"`, and close child stdin on SSH channel `EOF`. On shell-less/distroless images where no shell exists, return a clear stderr error and non-zero exit status while keeping SFTP and forwarding operational.
    - Embedded SFTP subsystem (`sftp`, `scp`, `sshfs`) reusing `github.com/pkg/sftp` inside the confined session with no external `sftp-server` binary required in the user image.
    - Local TCP forwarding (`direct-tcpip`, `ssh -L`) and Unix-domain socket forwarding (`direct-streamlocal@openssh.com`).
    - TCP probe hygiene: enforce a bounded SSH handshake deadline and suppress bare-EOF handshake errors from kubelet TCP `:22` probes so logs stay clean and no goroutines/FDs leak.
    - Environment sanitation: filter `KUBE*`, `SSH_*`, and `*_POD_*` while preserving workload, user-defined (`MASTER_ADDR`, `MASTER_PORT`, `VLLM_HOST`, etc.), and accelerator variables (`NVIDIA_VISIBLE_DEVICES`, `CUDA_*`, `LD_PRELOAD`, `PATH`, etc.).
    - Per-session capability confinement:
      - Default (standard non-privileged non-RDMA `Instance`s): re-exec through `gpustack-sshd capdrop` clearing supplementary groups, inheritable/ambient/effective/permitted sets (`CapEff=0000000000000000`), and dropping bounding bits (`CapBnd=0000000000000000`) — checking `/proc/self/status` `CapBnd` first so clusters that already stripped `CAP_SETPCAP` (e.g. `restricted` PSA) do not fail closed with `EPERM`, while `mknod` returns `EPERM`.
      - RDMA `Instance`s (`spec.resources.interface > 0`): `InstanceReconciler` passes `--keep-caps IPC_LOCK,SYS_RESOURCE` so RDMA memory registration works over SSH while all other capabilities remain dropped.
      - Privileged `Instance`s (`spec.privileged: true`): `InstanceReconciler` passes `--privileged` to skip `capdrop`, honoring the user's explicit privileged request inside SSH sessions.
- Update `InstanceReconciler` ([instance.go](../pkg/worker/controllers/worker/instance.go)):
  - When `needSSHD` is true:
    - Do **not** render the `sshd` sidecar container, do **not** set `ShareProcessNamespace: true`, and do **not** request `device.gpustack.ai/<mfr>.visibility`.
    - Add `initContainer` `stage-ssh-server` (using `redirectedImage(ctx, settings.InstanceSSHServerImage.ShouldValue(ctx))`) with explicit `Resources` (`requests == limits`: `cpu: 10m`, `memory: 16Mi`, preserving `Guaranteed` QoS) writing into a bounded `emptyDir` (`ssh-server`, `SizeLimit: 64Mi`).
    - Mount `ssh-server` read-only at `/var/run/gpustack/ssh` and `sshd-authorized-keys` read-only at `/var/run/sshd-authorized-keys` into `main`.
    - Add `lifecycle.postStart.exec` on `main` running `/var/run/gpustack/ssh/gpustack-sshd serve --daemonize --workspace <inst.Spec.VolumeMount> ...`, plus TCP `:22` `startupProbe`, `readinessProbe`, and `livenessProbe` on `main`.
    - Preserve `main`'s `Command`, `Args`, and existing `SecurityContext` (`RunAsUser: 0`, no `CAP_SYS_ADMIN` or `CAP_SYS_PTRACE`).
  - Bump default `InstanceSSHServerImage` in [value.go](../pkg/worker/settings/value.go) to `gpustack/ssh-server:v2.0.0`.
- Update `InstanceWebhook` ([instance.go](../pkg/worker/webhooks/worker/instance.go)):
  - Remove the `External`/`Mixed` accelerated SSH refusal introduced in PR #1042 so SSH `Instance`s work on `External`, `Mixed`, and `Managed` pools alike whenever the requested accelerator family (`Exclusive`, `Sliced`, `Partitioned`) is supported by the pool.
- **Acceptance criteria**:
  - Go unit tests in `pkg/sshserver/` and `cmd/gpustack-sshd/` plus [pack/ssh-server/test.sh](../pack/ssh-server/test.sh) pass across PTY `"shell"`, non-PTY heredoc `"shell"`, zero-banner `"exec"` (full stdout/stderr drain + stdin EOF), SFTP, TCP `-L`, Unix-socket streamlocal, `authorized_keys` atomic symlink hot-reload, `--daemonize` stdio EOF, TCP probe silence, `CapEff=0`/`CapBnd=0`/`mknod EPERM`, `CAP_SETPCAP`-absent compatibility, `--keep-caps IPC_LOCK,SYS_RESOURCE`, and `--privileged`.
  - Newly created SSH `Instance` Pods have `1` regular container (`main`), `1` initContainer (`stage-ssh-server` with explicit `Resources` & bounded `emptyDir.SizeLimit`), `shareProcessNamespace: nil`, zero `CAP_SYS_ADMIN`/`CAP_SYS_PTRACE`, and zero `device.gpustack.ai/*.visibility` resource requests.
  - [case-7.sh](../.agents/skills/gpustack-operator-e2e/cases/case-7.sh) passes across CPU-only, Managed Exclusive, Managed 60% Sliced, Managed MIG Partitioned, External Whole-Card (including Pattern A coexisting) pools, and an `Instance` with empty `spec.command` on a long-running default-entrypoint image.

#### F4 — `.visibility` Deprecation, Tracking Issue `#1043`, and Docs Alignment

- Mark `device.gpustack.ai/<mfr>.visibility` deprecated across [knowns.go](../pkg/nodefeature/knowns.go), [server.go](../pkg/deviceplugin/server.go) (`allocateVisibility` emits a deprecation warning log referencing `#1043` when invoked by a legacy Pod), [instance.go](../pkg/worker/controllers/worker/instance.go), and documentation ([vendor-prerequisites.md](../docs/getting-started/vendor-prerequisites.md), [docs/README.md](../docs/README.md)).
- Keep `device-manager` registering and serving `device.gpustack.ai/<mfr>.visibility` in `Managed` mode for **two releases** so pre-upgrade 2/2 SSH `Instance` Pods continue functioning across upgrades.
- Track full removal after two releases in [gpustack/gpustack-operator#1043](https://github.com/gpustack/gpustack-operator/issues/1043) (covering `DeviceAllocationModeVisibility`, `allocateVisibility`, `PhysicalSlicedResponder` visibility methods, `preflight.capSidecarVisibility`, and `pkg/kubemetrics/accelerator.go`, while preserving/renaming `VisibilityResourceNamePrefix` shared with `pkg/nodefeature/rdma.go`).
- Fold the pending `vendor-prerequisites.md` fix into this change: remove the inaccurate `OnDelete` instruction for `device-manager` `DaemonSet`s and state clearly that `device-manager` hardcodes `RollingUpdate` (`maxUnavailable: 1`), so operators must cordon and drain all nodes of a switched manufacturer before `helm upgrade`.
- Document the `instance-ssh-server-image` `v2.0.0` upgrade requirement for clusters that persisted a custom `v1.x` override in `Secret/gpustack-settings`.
- **Acceptance criteria**:
  - Legacy 2/2 SSH `Instance` Pods requesting `device.gpustack.ai/<mfr>.visibility` continue passing `allocateVisibility` unit tests with a deprecation warning referencing `#1043`.
  - `make lint docs`, `make lint chart`, `make lint`, and `make lint agents-shell` pass with zero errors.

### Notes / Constraints / Caveats

- **Device Manager role in `External` mode**: `Detector`, single-node topology, metrics exporter, `stage-libs`, RDMA allocator (when `deviceManager.allocator.rdma.enabled: true`), and `DevicesReconciler` remain active. Only vendor accelerator device-plugin registration (`Allocator`) is disabled (`--no-accelerator-allocator`); external capacity gating and occupancy accounting run against the external plugin's advertised resources (`<base>` and/or `external.shared.resourceName`).
- **10-shares-per-card convention**: `nodefeature.SharedResourceMaxSize = 10` (`160000` credits per share) stays fixed. Operators enabling `external.shared.enabled: true` must configure their vendor plugin for 10 shares per physical card (for example NVIDIA `replicas: 10`, MetaX `shareNum: 10`, Ascend `--shareDevCount=10`, Cambricon `--virtualization-num=10`, Iluvatar `timeSlicing.replicas: 10`). Lower counts trigger `ExternalCapacityDegraded`; higher counts are capped at `10 * physicalCards` with `ExternalCapacityWarning`.
- **Chart breaking renames (explicitly approved)**: `allocatorEnabled`, `createRuntimeClasses`, `omitRuntimeClass`, `cleanupOnUninstall`, and `cleanupDrainBudgetSeconds` are renamed cleanly without legacy alias shims; all existing `<block>.enabled` objects stay intact to preserve future extensibility.
- **Single-container SSH process boundary**: Because `gpustack-sshd` runs inside `main` (`RunAsUser: 0`), a root user inside the container can terminate the `gpustack-sshd` daemon; the TCP `:22` `livenessProbe` detects loss of SSH and restarts `main` to restore access. Non-SSH `Instance` Pods carry no `:22` probes and no `stage-ssh-server` initContainer.
- **Upgrade note for persisted `instance-ssh-server-image`**: Existing clusters that persisted a custom `v1.x` `instance-ssh-server-image` Setting must update it to `v2.0.0` before creating new SSH `Instance`s after upgrading the operator.
- **Kubernetes & repo conventions**: Public APIs stay under `worker.gpustack.ai/v1`; controller storage uses `v1alpha1`; never hand-edit generated files (`zz_generated.*`, protobuf, CRDs, `values.schema.json`, chart `README.md`).

### Boundaries

- **Always:**
  - Keep all existing `<block>.enabled` objects intact; apply the `<block>.enabled` pattern to the renamed chart toggles.
  - Enforce `CapEff=0`, `CapBnd=0`, and `mknod` denial (`EPERM`) in standard CPU/GPU `gpustack-sshd` user sessions (interactive, `exec`, and SFTP), while honoring explicit `--keep-caps IPC_LOCK,SYS_RESOURCE` on RDMA Instances and `--privileged` on privileged Instances.
  - Keep `device-manager` serving `device.gpustack.ai/<mfr>.visibility` during the two-release deprecation window.
  - Run `make generate`, `make generate chart`, `make lint`, `make lint chart`, `make lint docs`, and `make lint agents-shell`.
- **Ask first:**
  - Before removing `device.gpustack.ai/<mfr>.visibility` earlier than the two-release deprecation window.
  - Before introducing HAMi or external `.sliced*`/`.partitioned*` mappings into this spec.
  - Before changing `nodefeature.SharedResourceMaxSize` away from `10`.
- **Never:**
  - Mount host `/sys/fs/cgroup` or grant cluster-wide/node-wide GPU device cgroups to a sidecar to work around `External` SSH visibility.
  - Allow Pattern B (`resourceName == ""` or `== base`) external shared mode to coexist with whole-card `Exclusive` accounting on the same manufacturer in the same cluster (Kueue transforms `<base>` with one multiplier).
  - Allow an External node that simultaneously advertises both `<base> > 0` and `<sharedRes> > 0` to schedule workloads without failing closed.
  - Hand-edit generated Go, protobuf, CRD, `values.schema.json`, or chart `README.md` files.

### Risks and Mitigations

- **Pattern B Gate 3 deadlock or Pattern A custom `sharedRes` validation bypass** → Classify Pattern A custom `sharedRes` and Pattern B `<base>` natively in `pkg/nodefeature` (`ResourceFamilyOf`, `BaseResourceOf`) so `PodWebhook`, `WorkloadWebhook`, Gate 3, and retirement controllers share one source of truth.
- **Pattern A `nvidia.com/gpu.shared` Pods misflagged as un-drained Managed Pods in `kubelet_allocations.go`** → Distinguish external shared device IDs (`GPU-uuid::0`) from GPUStack 3-segment `ResourceToken`s (`ParseResourceToken(id) != nil`) inside `verifyExternalKubeletContainer`, while catching lingering custom `sharedRes` Pods during External→Managed switches.
- **Go `gpustack-sshd` protocol or CRI `postStart` regressions (non-PTY heredoc `"shell"`, `ExecSync` pipe hang, stdout/stderr truncation, TCP probe spam)** → Rebind daemon FDs `0/1/2` to `/dev/null` with a private bind-readiness pipe; handle both PTY and non-PTY `"shell"` requests with banner; drain stdout/stderr before `"exit-status"`; enforce handshake deadlines and quiet bare-EOF probe closes; gate with Go unit tests, [pack/ssh-server/test.sh](../pack/ssh-server/test.sh), and [case-7.sh](../.agents/skills/gpustack-operator-e2e/cases/case-7.sh).
- **`lifecycle.postStart` fails if workload image already binds port `22`, or `livenessProbe` restarts `main` during slow startup** → Guard with TCP `:22` `startupProbe` ahead of `livenessProbe`, fail fast with a clear stderr message on bind failure, and document that SSH-enabled workload images must not bind `:22`.
- **Persisted `v1.x` `instance-ssh-server-image` override breaks new SSH `Instance`s after upgrade** → Document the `v2.0.0` image update requirement prominently in release notes and docs.
- **Pre-upgrade 2/2 SSH `Instance` Pods fail to restart after operator upgrade** → Retain `device.gpustack.ai/<mfr>.visibility` serving in `device-manager` for two releases (tracked in `#1043`).
- **Chart value renames break existing CI/E2E invocations** → Audit and update every Helm invocation across `deploy/gpustack-operator/chart/ci/`, `hack/lib/helm.sh`, `.agents/skills/`, `pkg/worker/kuberess/`, `pkg/worker/webhooks/worker/pod.go`, and `docs/` in the same change.

## Design Details

### Commands

**Pinned build & test environment**:
- **Local workstation (`darwin/arm64`)**: code/chart generation, Go unit tests, Linux cross-compilation of `cmd/gpustack-sshd`, and all lint targets (`make lint`, `make lint chart`, `make lint docs`, `make lint agents-shell`).
- **Container contract test (`pack/ssh-server/test.sh`)**: requires a running Docker daemon (local Docker Desktop/OrbStack when started, or remote Linux Docker builder during image packaging).
- **Live cluster E2E (`case-7.sh`, Pattern A/B external shared verification)**: scheduled after implementation on a target cluster with external vendor device plugin(s).

```bash
# Code & chart generation (local)
make generate
make generate chart

# Targeted unit tests (local)
go test -v ./cmd/gpustack-sshd/... ./pkg/sshserver/...
go test -v ./api/... ./pkg/nodefeature/...
go test -v ./pkg/worker/kuberess/...
go test -v ./pkg/devicemanager/detector/... ./pkg/deviceplugin/...
go test -v ./pkg/worker/controllers/worker/... ./pkg/worker/webhooks/worker/... ./pkg/worker/settings/...

# Full unit suite & static linux cross-compile check (local)
RACE=false make test
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags='-s -w' -o /tmp/gpustack-sshd-amd64 ./cmd/gpustack-sshd
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags='-s -w' -o /tmp/gpustack-sshd-arm64 ./cmd/gpustack-sshd

# Linters & chart CI scripts (local)
make lint
make lint chart
make lint docs
make lint agents-shell
bash deploy/gpustack-operator/chart/ci/test-model-transfer.sh

# Static SSH server image build & contract test (requires active Docker daemon)
PACKAGE_ARCH=amd64 PACKAGE_TAG=dev make package ssh-server
bash pack/ssh-server/test.sh gpustack/ssh-server:dev
```

### Project Structure

- `cmd/gpustack-sshd/` & `pkg/sshserver/` — `CGO_ENABLED=0` static Go SSH server binary (`stage`, `serve --daemonize`, `capdrop` helper, PTY + non-PTY shell, exec, embedded SFTP, TCP/streamlocal forwarding, banner, env sanitization, unit tests).
- `pack/ssh-server/` — `FROM scratch` multi-stage `Dockerfile` building `cmd/gpustack-sshd` and updated `test.sh` contract harness.
- `api/worker/v1alpha1/` & `api/worker/v1/` & `pkg/kubeclients/` — additive `ExternalResourceMode` field on `DevicesGroup` and regenerated CRD/protobuf/OpenAPI/applyconfiguration artifacts.
- `pkg/nodefeature/` — external shared resource-name registration, Pattern A/B `ResourceFamilyOf`/`BaseResourceOf` helpers, and `.visibility` deprecation markers.
- `deploy/gpustack-operator/chart/` & `pkg/worker/kuberess/` & `hack/lib/helm.sh` — `<block>.enabled` chart toggle renames, `allocator.external.shared.{enabled,resourceName}`, independent validation template, Kueue Pattern A/B credit transformations, image-mode overlay propagation, chart CI, and Go chart tests.
- `pkg/devicemanager/detector/` & `pkg/deviceplugin/` — Pattern A/B external shared node classification, `Status.Capacity` ambiguity agreement, multi-share `externalCardSlot` + `::<replica>` normalization, `kubelet_allocations.go` external shared allowance vs token `DrainRequired`, Node/Pod watch predicates, and `.visibility` deprecation warning log.
- `pkg/worker/controllers/worker/` & `pkg/worker/settings/` — `InstanceType`/`AcceleratorType` external shared aggregation (including partial degraded cards & `ormShared`), `NodeFitLabelReconciler` total free shares, Gate 3 `fitSharedDemand` + `podCharged`, retirement/elastic inventory projection, `InstanceReconciler` unified single-container static SSH rendering, and `InstanceSSHServerImage` default bump.
- `pkg/worker/webhooks/worker/` — `PodWebhook` `<base>.shared -> <sharedRes>` translation + 8-rule validation on custom `sharedRes` & Pattern B `<base>`, `WorkloadWebhook` shared fit alignment, `InstanceWebhook` unified SSH allowance + `EX == 0` rejection, `ModelDeploymentWebhook` & `ModelDeploymentForgerWebhook` `EX == 0` rejection, and updated `rdma_hostpid_pipeline_test.go`.
- `docs/` & `.agents/skills/` — updated prerequisites (including `RollingUpdate` drain fix), chart/install/migration docs, `docs/README.md`, deploy scripts, and `case-7.sh`.

### Code Style

Follow repository Go and Kubernetes conventions (`snake_case` filenames, reuse `pkg/utils/` helpers, table-driven tests, additive `v1alpha1` schema fields, level-based idempotent reconciliation):

```go
// GetExternalSharedResourceName returns the external shared extended resource name configured
// for manufacturer when external sharing is enabled. An empty override selects Pattern B
// (reusing the manufacturer's base resource name as a 10-shares-per-card overcommit key);
// a distinct name selects Pattern A (coexisting dedicated shared resource).
func GetExternalSharedResourceName(manufacturer string) core.ResourceName {
	if !IsExternalSharedEnabled(manufacturer) {
		return ""
	}
	if res := _ManufacturerExternalSharedResourceNameMap[manufacturer]; res != "" {
		return res
	}
	return _ManufacturerAcceleratableResourceNameMap[manufacturer]
}
```

### Implementation Plan

- [x] **T1 · Static Go `gpustack-sshd` binary & `FROM scratch` `pack/ssh-server` image (PoC)**
      Blocked by: None
      Owns: `cmd/gpustack-sshd/**`, `pkg/sshserver/**`, `pack/ssh-server/**`, `go.mod`, `go.sum`
      Gate: review
      Acceptance: `CGO_ENABLED=0` static Go binary `gpustack-sshd` implements `stage` (atomic binary copy `0555` + ephemeral Ed25519 host key `0600`), `serve --daemonize` (rebinds child FDs `0/1/2` to `/dev/null` and waits on a private readiness pipe for `:22` bind), PTY and non-PTY `"shell"` with welcome banner (`--workspace` stats, ANSI clear only on PTY), zero-banner `"exec"` (draining stdout/stderr before `"exit-status"` and closing child stdin on channel EOF), embedded SFTP (`github.com/pkg/sftp`), TCP `-L` (`direct-tcpip`) and Unix-socket (`direct-streamlocal@openssh.com`) forwarding, atomic symlink-safe `authorized_keys` hot-reload, narrow env filter (`KUBE*`/`SSH_*`/`*_POD_*`), bounded TCP handshake deadline with quiet bare-EOF probe handling, and `capdrop` (`CapEff=0`/`CapBnd=0`/`mknod EPERM`, `CAP_SETPCAP`-safe bitmask check, `--keep-caps IPC_LOCK,SYS_RESOURCE`, `--privileged`); `pack/ssh-server/Dockerfile` builds a minimal `FROM scratch` staging image and `pack/ssh-server/test.sh` validates the complete contract.
      Verify: `go test -v ./cmd/gpustack-sshd/... ./pkg/sshserver/... && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/gpustack-sshd && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./cmd/gpustack-sshd`

- [x] **T3 · Additive `DevicesGroup` schema, `pkg/nodefeature` external shared algebra & `.visibility` deprecation markers**
      Blocked by: None
      Owns: `api/worker/v1alpha1/**`, `api/worker/v1/**`, `api/worker/zz_generated.*`, `pkg/kubeclients/**`, `pkg/nodefeature/**`
      Gate: review
      Acceptance: Optional `ExternalResourceMode` (`""`/`"Exclusive"`/`"Shared"`, protobuf tag 13) is added to `v1alpha1.DevicesGroup` and regenerated cleanly across `v1`, protobuf, CRDs, OpenAPI, and applyconfigurations; `pkg/nodefeature` parses `GPUSTACK_<MFR>_EXTERNAL_SHARED_ENABLED` and `GPUSTACK_<MFR>_EXTERNAL_SHARED_RESOURCE_NAME`, classifies Pattern A custom `sharedRes` and Pattern B `<base>` as `ResourceFamilyShared` in `ResourceFamilyOf`/`BaseResourceOf`, and exposes `IsExternalSharedEnabled`/`IsExternalSharedPatternB`/`GetExternalSharedResourceName`; `.visibility` helpers carry deprecation markers referencing `#1043` while preserving `VisibilityResourceNamePrefix` for RDMA.
      Verify: `make generate && go test -v ./api/... ./pkg/nodefeature/...`

- [x] **T2 · Chart `<block>.enabled` toggle renames, external shared Helm values, Kueue transformations & image-mode overlay**
      Blocked by: T3
      Owns: `deploy/gpustack-operator/chart/**`, `pkg/worker/kuberess/**`, `hack/lib/helm.sh`
      Gate: review
      Acceptance: Chart renames `allocatorEnabled` → `allocator.enabled`, `createRuntimeClasses` → `runtimeClasses.enabled`, `mock.omitRuntimeClass` → `mock.runtimeClasses.enabled` (`false` default), and `cleanupOnUninstall`/`cleanupDrainBudgetSeconds` → `cleanup.enabled`/`cleanup.drainBudgetSeconds` with strict template-level `kindIs "bool"` checks; adds `global.manufacturers.<mfr>.allocator.external.shared.{enabled,resourceName}` validated independent of `deviceManager.enabled` (rejecting Managed + `external.shared.enabled=true`); renders Pattern A (`<sharedRes> -> 160000`) and Pattern B (`<base> -> 160000`) Kueue credit transformations; propagates external shared env vars in `worker`, `device-manager`, and image-mode `apps_gpustack_operator.go`; `make generate chart`, `make lint chart`, chart CI scripts, and `pkg/worker/kuberess` tests pass with zero old key references.
      Verify: `make generate chart && make lint chart && bash deploy/gpustack-operator/chart/ci/test-model-transfer.sh && go test -v ./pkg/worker/kuberess/...`

- [x] **T4 · Node-side External Shared detection, ambiguity fail-closed, multi-share ledger & `.visibility` deprecation warning**
      Blocked by: T3
      Owns: `pkg/devicemanager/detector/**`, `pkg/deviceplugin/**`
      Gate: review
      Acceptance: Pattern A/B node classification in `detector.go` and `desiredExternalConditions` agrees on `Status.Capacity` and fails closed with `ExternalResourceReady=False` (`AmbiguousExternalResources`) when both `<base>` and `<sharedRes>` are advertised; `external_ledger.go` tracks `0..10` shares/card with `::<replica>` UUID normalization plus `PartialExternalSharedCapacity` and `ExternalSharedCapacityOverAdvertised` conditions; `kubelet_allocations.go` allows external `sharedRes` (including `nvidia.com/gpu.shared`) when device IDs are not GPUStack 3-segment `ResourceToken`s while still triggering `DrainRequired` on un-drained Managed `.shared` tokens and lingering custom `sharedRes` Pods during External→Managed transitions; `controller.go` watches both `<base>` and `sharedRes` on Node (`Capacity` & `Allocatable`) and Pod predicates; `allocateVisibility` logs a deprecation warning referencing `#1043`.
      Verify: `go test -v ./pkg/devicemanager/detector/... ./pkg/deviceplugin/...`

- [x] **T5 · Control-plane pools (`InstanceType`/`AcceleratorType`), `NodeFitLabel`, Gate 3 & Retirement/Elastic projection**
      Blocked by: T3
      Owns: `pkg/worker/controllers/worker/{instance_type,accelerator_type,node_fit_label,node_devices_admission,node_devices_inflight,model_deployment_retirement_release,model_deployment_elastic_allocation}*.go`
      Gate: review
      Acceptance: `InstanceType` and `AcceleratorType` aggregate External `Exclusive` groups into `EX` only and External `Shared` groups (including partial degraded `Mode=None` cards) into `SH` only with `ormShared = max(ormShared, nodeShared)`; `NodeFitLabelReconciler` publishes total free shares for External `Shared` groups; Gate 3 `fitSharedDemand` admits multi-share demands (`qty >= 1`) against total free shares on External `Shared` nodes while preserving distinct-card semantics on Managed nodes; `podCharged` accounts for Pattern A/B bound External `Shared` Pods with zero double-counting in `inflightDemands`; `devicesInventoryProjection` and `sameNodeExternalCapacity` include `ExternalResourceMode` and `sharedRes`.
      Verify: `go test -v ./pkg/worker/controllers/worker -run 'Test.*(InstanceType|AcceleratorType|FitLabel|NodeDevices|Inflight|Retirement|Elastic)'`

- [x] **T6 · Admission webhooks (`Pod`, `Workload`, `Instance`, `ModelDeployment`, `ModelDeploymentForger`) for External Shared & unified SSH**
      Blocked by: T3
      Owns: `pkg/worker/webhooks/worker/{pod,workload,instance,model_deployment,model_deployment_forger}*.go`
      Gate: review
      Acceptance: `PodWebhook.Default` translates standalone `<base>.shared: k` → `<sharedRes>: k` when `sharedRes != <base>.shared` and skips distinct-card `pinSharedCardCount` on External `Shared` pools; `PodWebhook.ValidateCreate` enforces all 8 normative rules on Pattern A custom `sharedRes` and Pattern B `<base>`, allows `.shared` when `SH > 0`, and updates `externalAllocatorModeRejectionMessage` to reference `allocator.enabled`; `InstanceWebhook`, `ModelDeploymentWebhook`, and `ModelDeploymentForgerWebhook` reject whole-card Exclusive submissions on External `Shared`-only pools (`EX == 0 && SH > 0`) with actionable errors; `InstanceWebhook` removes the `External`/`Mixed` accelerated SSH refusal while keeping family validation intact.
      Verify: `go test -v ./pkg/worker/webhooks/worker/...`

- [x] **T7 · `InstanceReconciler` unified single-container static SSH rendering & `InstanceSSHServerImage` default update**
      Blocked by: T1
      Owns: `pkg/worker/controllers/worker/instance.go`, `pkg/worker/controllers/worker/instance_test.go`, `pkg/worker/settings/value*.go`, `pkg/worker/webhooks/worker/rdma_hostpid_pipeline_test.go`
      Gate: review
      Acceptance: SSH-enabled `Instance` Pods render `1` regular container (`main`) + `stage-ssh-server` `initContainer` (`Resources` `cpu: 10m, memory: 16Mi`, `emptyDir.SizeLimit: 64Mi`), read-only `/var/run/gpustack/ssh`, `lifecycle.postStart` invoking `gpustack-sshd serve --daemonize --workspace <inst.Spec.VolumeMount>` (with `--keep-caps IPC_LOCK,SYS_RESOURCE` when RDMA is requested and `--privileged` when `inst.Spec.Privileged` is true), TCP `:22` `startupProbe`/`readinessProbe`/`livenessProbe`, zero `sshd` sidecar, zero `ShareProcessNamespace`, zero `CAP_SYS_ADMIN`/`CAP_SYS_PTRACE`, and zero `.visibility` requests; `InstanceSSHServerImage` default is updated to `gpustack/ssh-server:v2.0.0`; `instance_test.go` and `rdma_hostpid_pipeline_test.go` pass.
      Verify: `go test -v ./pkg/worker/controllers/worker -run 'Test.*Instance'`, `go test -v ./pkg/worker/settings/...`, `go test -v ./pkg/worker/webhooks/worker -run 'TestRDMAAndHostPIDWebhookControllerPipeline'`

- [x] **T8 · Documentation, `docs/README.md` index & E2E/CI skill updates**
      Blocked by: T2, T4, T5, T6, T7
      Owns: `docs/**`, `.agents/skills/**`
      Acceptance: Folds the pending `RollingUpdate` drain runbook correction into `docs/getting-started/vendor-prerequisites.md`, documents Pattern A/B external `.shared` (10-shares-per-card convention, `Job`/`Deployment` direct `<sharedRes>` contract, multi-share non-spread semantics), updates all renamed chart keys across `docs/` and `.agents/skills/`, documents `.visibility` deprecation + `#1043` + `instance-ssh-server-image` `v2.0.0` upgrade requirement, indexes this spec in `docs/README.md`, and updates `.agents/skills/gpustack-operator-e2e/cases/case-7.sh` for 1/1 single-container SSH + External GPU SSH + PTY/non-PTY/SFTP/streamlocal/empty `spec.command`.
      Verify: `make lint docs && make lint agents-shell`

- [x] **T9 · Full regeneration drift check, unit suite & multi-target lint checkpoint**
      Blocked by: T8
      Owns: None
      Acceptance: Re-running `make generate` and `make generate chart` leaves zero unexpected diff; `rg` confirms zero remaining runtime/doc/script references to renamed keys (`allocatorEnabled`, `createRuntimeClasses`, `omitRuntimeClass`, `cleanupOnUninstall`, `cleanupDrainBudgetSeconds`) outside historical specs; `RACE=false make test`, `make lint`, `make lint chart`, `make lint docs`, and `make lint agents-shell` all pass.
      Verify: `make generate && make generate chart && RACE=false make test && make lint && make lint chart && make lint docs && make lint agents-shell`

### Test Plan

[ ] I/we understand the owners of the involved components may require updates to existing tests to make this
code solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates
- Update existing unit tests asserting the legacy 2/2 `sshd` sidecar, `ShareProcessNamespace: true`, or `.visibility` sidecar requests (`pkg/worker/controllers/worker/instance_test.go`, `pkg/worker/webhooks/worker/rdma_hostpid_pipeline_test.go`, `pkg/worker/webhooks/worker/instance_test.go`).
- Update chart tests, CI scripts, and E2E scripts referencing the renamed chart keys (`pkg/worker/kuberess/chart_test.go`, `deploy/gpustack-operator/chart/ci/test-model-transfer.sh`, `hack/lib/helm.sh`, `.agents/skills/_e2e-lib/scripts/deploy.sh`).
- Update `pack/ssh-server/test.sh` and `.agents/skills/gpustack-operator-e2e/cases/case-7.sh` for single-container `gpustack-sshd` (`1/1` Running + `stage-ssh-server` initContainer).

#### Unit tests
- `pkg/sshserver` & `cmd/gpustack-sshd`: `2026-12-27` - target `>= 80%` — PTY & non-PTY heredoc `"shell"` banner/clear behavior; zero-banner `"exec"` with stdout/stderr drain and stdin EOF; embedded SFTP round-trip; TCP `-L` and Unix-socket streamlocal forwarding; `--daemonize` stdio EOF & bind-failure exit; kubelet TCP `:22` probe deadline & log quietness; atomic symlink `authorized_keys` hot-reload; `capdrop` (`CapEff=0`/`CapBnd=0`/`mknod EPERM`, `CAP_SETPCAP`-absent safety, `--keep-caps IPC_LOCK,SYS_RESOURCE`, `--privileged`); shell-less/distroless fallback.
- `pkg/nodefeature`: `2026-12-27` - target `>= 85%` — Pattern A custom `sharedRes` and Pattern B `<base>` `ResourceFamilyOf`/`BaseResourceOf`/`GetExternalSharedResourceName` resolution; `.visibility` deprecation helpers keep `VisibilityResourceNamePrefix` intact for RDMA.
- `pkg/worker/kuberess`: `2026-12-27` - target `>= 80%` — all four renamed chart toggles (`kindIs "bool"` failures under `--skip-schema-validation`), `external.shared.enabled=true` rejected under `Managed` even when `deviceManager.enabled=false`, Kueue Pattern A/B credit transformations, and image-mode `apps_gpustack_operator.go` external shared propagation.
- `pkg/devicemanager/detector` & `pkg/deviceplugin`: `2026-12-27` - target `>= 80%` — Pattern A/B node classification, `Status.Capacity` ambiguity agreement (`AmbiguousExternalResources`) during kubelet 5m grace period, multi-share `externalCardSlot` (`0..10`) + `::<replica>` UUID normalization, `PartialExternalSharedCapacity` & `ExternalSharedCapacityOverAdvertised`, `verifyExternalKubeletContainer` permitting external `nvidia.com/gpu.shared` while flagging GPUStack 3-segment tokens (`DrainRequired`), Managed-side drain detection for custom `sharedRes`, Node/Pod predicates covering `sharedRes`, and `.visibility` deprecation warning log.
- `pkg/worker/controllers/worker`: `2026-12-27` - target `>= 85%` on changed files — `InstanceType`/`AcceleratorType` External Exclusive + External Shared coexistence, degraded `Mode=None` card share counting & `SH.OnceMaxRequest`, `NodeFitLabel` total free shares, Gate 3 Pattern B end-to-end admission & multi-share `qty > physicalCards` fit on 1-card External Shared node, `podCharged` zero double-counting for Pattern A/B shared Pods, `devicesInventoryProjection`/`sameNodeExternalCapacity` mode/resource checks, and `InstanceReconciler` 1/1 single-container SSH rendering (including `stage-ssh-server` `Resources`, `emptyDir.SizeLimit`, `--workspace`, `--keep-caps`, `--privileged`, TCP `:22` probes).
- `pkg/worker/webhooks/worker`: `2026-12-27` - target `>= 90%` on changed files — `PodWebhook.Default` `<base>.shared -> <sharedRes>` translation + skip `.count` pin on External Shared; `ValidateCreate` enforcing all 8 normative rules on custom `sharedRes` & Pattern B `<base>`; `Instance`/`ModelDeployment`/`ModelDeploymentForger` whole-card rejection on `EX == 0 && SH > 0`; `InstanceWebhook` allowing accelerated SSH on `External`/`Mixed`/`Managed` pools; `externalAllocatorModeRejectionMessage` referencing `allocator.enabled`.

#### Integration tests
- **Container contract test (`pack/ssh-server/test.sh`)**: against built `gpustack/ssh-server:dev` staged into real `ubuntu:24.04`, `alpine` (BusyBox-only), and distroless containers, verify real OpenSSH client (`ssh`, `ssh -tt`, `ssh -T <<'CMDS'`, `sftp`, `scp -O`, `rsync`, `ssh -L`, streamlocal Unix socket), `authorized_keys` atomic symlink swap, `CapEff=0`/`CapBnd=0`/`mknod EPERM`, and `--daemonize` containerd-style stdio pipe closure.
- **Webhook-to-Gate-3 pipeline tests (Go fake client)**: end-to-end Pattern B (`PodWebhook.Default` → `ValidateCreate` → `WorkloadWebhook` → Gate 3 `fitSharedDemand`) and Pattern A custom `sharedRes` (`metax-tech.com/shared-gpu`) pipelines, plus RDMA + SSH `InstanceReconciler` → `PodWebhook` pipeline.

#### e2e tests
- **Pattern A External Shared E2E**: 2-node pool (Node A advertising `<base>=8`, Node B advertising `nvidia.com/gpu.shared=80` or custom `<sharedRes>=80`) + third ambiguous node; verify `EX=8, SH=80`, whole-card Pods land on Node A, standalone `.shared` Pods and `batch/v1 Job`s using `<sharedRes>` land on Node B, foreign non-Kueue shared Pods deduct `SH.Remaining`, and the ambiguous node fails closed with `AmbiguousExternalResources`.
- **Pattern B External Shared E2E**: node advertising `<base>=80` (8 physical cards × 10 NVIDIA time-slicing / vendor overcommit), plus degraded (`<base>=8`) and over-advertised (`<base>=160`) transitions; verify Kueue `160000` credits/share, multi-share request (`qty > physicalCards`), `ExternalCapacityDegraded`/`ExternalCapacityWarning`, and whole-card Exclusive CRD rejections.
- **Unified Single-Container SSH E2E (`case-7.sh`)**: verify `1/1` Running + `stage-ssh-server` initContainer + zero `.visibility` across CPU, Managed Exclusive, Managed 60% Sliced, Managed MIG Partitioned, External Whole-Card (including Pattern A coexisting) GPU pools, RDMA SSH (`IPC_LOCK`/`SYS_RESOURCE`), `authorized_keys` Secret rotation, and empty `spec.command` on a long-running default-entrypoint image; verify pre-upgrade 2/2 `.visibility` Pods continue working during the deprecation window.

## Alternatives

- **Flatten `<block>.enabled` toggles into scalar booleans (`mountHostRoot`, `detectTopology`)**: Rejected because adding future sub-options (for example custom host-root path rules or topology scan intervals) would force breaking scalar-to-object schema changes in `values.yaml`.
- **Bundle musl dynamic loader + upstream OpenSSH `10.3` inside `emptyDir` instead of static Go `gpustack-sshd`**: Rejected because OpenSSH `10.3` mandates privilege separation requiring an `sshd` user entry in the target container's `/etc/passwd` and `/var/empty`, which fails across arbitrary user images (Ubuntu, PyTorch, Alpine, Distroless) without mutating the workload rootfs.
- **Use a PID 1 supervisor wrapper for `main` when `spec.command` is set and `postStart` when empty**: Rejected because maintaining two divergent process-launch paths doubles test and failure-mode complexity and alters PID 1 signal/exit semantics; `lifecycle.postStart` + TCP `:22` probes works uniformly whether `spec.command` is set or omitted.
- **Keep unconditional `CapEff=0, CapBnd=0` `capdrop` on RDMA and `privileged: true` SSH `Instance`s**: Rejected because stripping `IPC_LOCK`/`SYS_RESOURCE` breaks RDMA verbs/NCCL debugging inside SSH sessions and contradicts explicit `spec.privileged: true`; scoping `--keep-caps` and `--privileged` strictly to those flags preserves full `CapEff=0, CapBnd=0, mknod EPERM` confinement on all standard Instances.
- **Keep the `sshd` sidecar and mount host `/sys/fs/cgroup` to move SSH shells into `main`'s cgroup**: Rejected because exposing host cgroup hierarchies inside workload Pods breaks container isolation boundaries.
- **Simulate exclusive whole-card requests on Pattern B same-name overcommit plugins by multiplying requests by `10`**: Rejected because kubelet does not guarantee that 10 virtual time-sliced tokens land on the same physical card, causing severe multi-card fragmentation.

## Open Questions

None — all design forks (chart toggle scope, Pattern A/B external shared semantics including Kueue `Job`/`Deployment` contract, multi-share allowance with total-share fit, `postStart` + `:22` static Go `gpustack-sshd` with RDMA/privileged capability policy, and two-release `.visibility` deprecation tracked in `#1043`) are resolved.
