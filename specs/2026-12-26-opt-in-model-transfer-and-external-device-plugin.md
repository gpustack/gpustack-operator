# Spec: Opt-In Model Transfer and Optional External Vendor Device-Plugin Reuse

Status: Built
Blocked on: Post-implementation remote Linux image packaging, chart test, and tri-profile E2E verification before PR/ship.
Type: Feature

## Summary

Change `model-transfer` to opt-in (`modelTransfer.enabled: false`) out of the box so default installations avoid unused privileged source `DaemonSet`s, multi-gigabyte vendor images, and 10-second `model-manager` reporting overhead. Keep `deviceManager.allocator.accelerator.enabled` (`true`), `deviceManager.allocator.rdma.enabled` (`true`), `csi-driver-nfs` (`true`), `csi-driver-s3` (`true`), and `modelManager` (`true`) enabled by default as opt-out components so GPUStack's managed allocator stays the primary recommended path while existing clusters suffer zero default-flip disruption. Add a first-class opt-out path (`deviceManager.allocator.accelerator.enabled: false` cluster-wide or `global.manufacturers.<mfr>.allocatorEnabled: false` per manufacturer) so clusters that already run vendor Kubernetes device plugins (such as NVIDIA GPU Operator or AMD GPU Operator) can disable GPUStack's accelerator device plugins and run whole-card scheduling end to end without resource collisions. Decouple `ModelExpress` wheel staging from `model-transfer` `DaemonSet`s, fix `model-artifact-remote-delivery-policy` upgrade stickiness, align image mode with chart switches, and adapt the `Devices` ledger, source-side `NodeFeature` gating, Kueue admission checks, webhooks, `ModelDeployment` retirement, and Elastic EP for `External`-mode operation.

## Motivation

Two runtime defaults and missing opt-out seams add unnecessary footprint and adoption friction:

1. **`model-transfer` runs unconditionally on every NVIDIA, AMD, and Ascend node** ([values.yaml](../deploy/gpustack-operator/chart/values.yaml), [model-transfer/daemonset.yaml](../deploy/gpustack-operator/chart/templates/model-transfer/daemonset.yaml)):
   - `modelTransfer.enabled` defaults to `true`, deploying three `OnDelete` `DaemonSet`s that pull multi-gigabyte CUDA, ROCm, and CANN images and run a `privileged: true` Python source worker even when no `ModelPrefetch` sets `spec.source`.
   - When `modelTransfer.enabled` is `true`, `model-manager` mounts `/var/lib/gpustack/model-transfer` and passes `--model-transfer-state-root` ([model-manager/daemonset.yaml](../deploy/gpustack-operator/chart/templates/model-manager/daemonset.yaml)), causing `Reporter.Run` ([report.go](../pkg/modelmanager/report/report.go)) to wake up every 10 seconds instead of every 5 minutes on every node while idle.
   - Flipping `modelTransfer.enabled` from `false` to `true` currently leaves `model-artifact-remote-delivery-policy` stuck at `"Disabled"` in `Secret/gpustack-settings`, because [worker/deployment.yaml](../deploy/gpustack-operator/chart/templates/worker/deployment.yaml) writes `Disabled` when `false` and omits the variable when `true`.
   - `ModelExpress` ([model_deployment_modelexpress.go](../pkg/worker/controllers/worker/model_deployment_modelexpress.go)) mounts `/var/lib/gpustack/operator/lib/model-transfer`, which is currently staged only by `model-transfer`'s `stage-libs` initContainer even though `gpustack-model-transfer` is a zero-dependency pure-Python package ([pyproject.toml](../model-transfer/python/pyproject.toml)).
2. **`device-manager` offers no way to disable accelerator allocation while keeping discovery, topology, metrics, and RDMA allocation active** ([allocator.go](../pkg/devicemanager/allocator/allocator.go), [vendor-prerequisites.md](../docs/getting-started/vendor-prerequisites.md)):
   - `device-manager serve` unconditionally registers kubelet device-plugin servers for `<base>` (for example `nvidia.com/gpu`, `amd.com/gpu`) alongside `.shared`, `.sliced`, `.partitioned`, `.visibility`, and RDMA resources.
   - Clusters that already run a vendor GPU Operator or standalone vendor device plugin suffer kubelet registration collisions unless administrators disable or uninstall the vendor plugin (which is impossible on vendors like MetaX whose operator makes its plugin mandatory) or disable `device-manager` completely.
   - Six hard control-plane and node couplings currently assume GPUStack's allocator writes `Pod.Annotations["device.gpustack.ai/accelerator.allocated"]` and populates `Devices.Status.Groups`:
     1. `verifyKubeletAllocations` ([kubelet_allocations.go](../pkg/deviceplugin/kubelet_allocations.go)) fails on non-GPUStack kubelet device IDs (such as `GPU-<uuid>`) and blocks `Devices.Status.Groups` updates.
     2. `getAcceleratorResources` ([instance_type.go](../pkg/worker/controllers/worker/instance_type.go), [accelerator_type.go](../pkg/worker/controllers/worker/accelerator_type.go)) reads `Devices.Status.Groups` rather than `Spec`; an empty ledger produces `Capacity=0` and causes `InstanceWebhook` and `ModelDeploymentWebhook` to reject all accelerated workloads.
     3. `NodeDevicesAdmissionReconciler` ([node_devices_admission.go](../pkg/worker/controllers/worker/node_devices_admission.go), [node_devices_inflight.go](../pkg/worker/controllers/worker/node_devices_inflight.go)) relies on `AllocatedAcceleratorAnnoKey` to charge running Pods; without it, Workloads loop in `Retry` or miss foreign Pods.
     4. `ModelDeployment` graceful retirement ([model_deployment_retirement_release.go](../pkg/worker/controllers/worker/model_deployment_retirement_release.go)) fails closed in `Draining` when a target Pod lacks `AllocatedAcceleratorAnnoKey`, and compares per-card UUIDs against worker-rebuilt ledgers.
     5. `ModelDeployment` Elastic EP ([model_deployment_elastic_allocation.go](../pkg/worker/controllers/worker/model_deployment_elastic_allocation.go), [model_deployment_elastic_reconcile.go](../pkg/worker/controllers/worker/model_deployment_elastic_reconcile.go)) fails to recognize or delete seated members without `AllocatedAcceleratorAnnoKey`.
     6. SSH-enabled `Instance` Pods ([instance.go](../pkg/worker/controllers/worker/instance.go)) unconditionally request `device.gpustack.ai/<mfr>.visibility` on `sshd` for device-cgroup access ([2026-07-26-ssh-sidecar-partition-visibility.md](./2026-07-26-ssh-sidecar-partition-visibility.md)), leaving them permanently `Pending` without GPUStack's visibility server.

### Goals

- **Target users**: Platform operators who want lean default installs without unused privileged `model-transfer` `DaemonSet`s, and cluster administrators deploying GPUStack Operator onto existing Kubernetes clusters with vendor GPU Operators or device plugins who opt into reusing those external plugins.
- Make `modelTransfer.enabled` default to `false` (opt-in) across chart mode and image mode, removing idle source `DaemonSet`s, TLS objects, CSI `tokenRequests`, and the 10-second `model-manager` report tick by default; require every E2E, benchmark, and chart-E2E case that tests `model-transfer` to enable `modelTransfer.enabled=true` explicitly.
- Make `modelTransfer.enabled: false -> true` take effect in a single `helm upgrade` without manual `Setting` patches, while keeping `ModelExpress` functional out of the box when `modelTransfer.enabled: false`.
- Keep `deviceManager.allocator.accelerator.enabled` (`true`), `deviceManager.allocator.rdma.enabled` (`true`), `csi-driver-nfs` (`true`), `csi-driver-s3` (`true`), and `modelManager` (`true`) enabled by default as opt-out switches, preserving GPUStack's managed allocator as the primary recommended mode and ensuring zero breaking default flips for existing clusters.
- Support opting out of GPUStack accelerator allocation cluster-wide (`deviceManager.allocator.accelerator.enabled: false`) or per manufacturer (`global.manufacturers.<mfr>.allocatorEnabled: false`), independently of RDMA allocation (`deviceManager.allocator.rdma.enabled`), so nodes reuse external vendor device plugins cleanly.
- Support end-to-end whole-card (`Exclusive`) scheduling, capacity accounting, foreign-Pod awareness, `ModelDeployment` lifecycle (create, rollout, graceful retirement, Elastic EP), non-SSH whole-card `Instance`s, `ModelDeploymentForger`, telemetry, and single-node topology in `External` mode.
- Fail closed with actionable errors at admission for capabilities that strictly require GPUStack's managed accelerator allocator (`.shared`, `.sliced*`, `.partitioned*`, and accelerated SSH `Instance`s).
- Support bidirectional `Managed <-> External` transitions via a documented per-node drain-and-switch maintenance procedure, failing closed with actionable diagnostics if switched without draining live GPU Pods.
- Cover all three installation profiles (default install with `modelTransfer.enabled=false` + managed allocator, opt-in `modelTransfer.enabled=true`, and opt-out `deviceManager.allocator.accelerator.enabled=false` external vendor device-plugin reuse) in one install, test, and verification cycle.

### Non-Goals

- Changing default enabled values for `deviceManager.allocator.accelerator.enabled`, `deviceManager.allocator.rdma.enabled`, `csi-driver-nfs`, `csi-driver-s3`, or `modelManager` (all five remain opt-out `enabled: true`).
- Zero-downtime live hot-swap between `Managed` and `External` on a node that still hosts running GPU Pods (kubelet does not transfer live device leases between plugins; switching requires node cordon and GPU Pod drain).
- Supporting logical slicing (`.sliced*`), shared oversubscription (`.shared`), dynamic Allocate-time hardware partitioning (`.partitioned*`), `preferred-id`/`preferred-index` card pinning, or Ascend A5 conditional host mounts in `External` mode.
- Supporting SSH-enabled accelerated `Instance`s on `External` or `Mixed` pools (rejected at admission because `sshd` requires narrow device-cgroup visibility from GPUStack's managed allocator).
- Supporting multiple external extended resource names for the same manufacturer within one cluster (for example mixed `huawei.com/Ascend910` and `huawei.com/Ascend310P`, or mixed `gpu.intel.com/i915` and `gpu.intel.com/xe`). Homogeneous Ascend or Intel clusters continue using the existing `global.manufacturers.<mfr>.resourceName` override ([knowns.go](../pkg/nodefeature/knowns.go)).
- Supporting vendor-side time-slicing or vendor-managed MIG profiles (`nvidia.com/mig-*`) as GPUStack slicing or partitioning pools; `External` mode models 1:1 whole-card allocations only.
- Implementing Dynamic Resource Allocation (DRA) drivers or modifying `worker-gateway` fleet aggregation semantics.

## Proposal

Deliver both tracks in one cohesive change set so a single release and verification pass validates default lightweight installs, opt-in `model-transfer` activation, and opt-out external device-plugin reuse together.

1. **Track 1 — Opt-In `model-transfer` with Clean Enablement and `ModelExpress` Decoupling**:
   - Switch `modelTransfer.enabled` default to `false` in the Helm chart and align image mode (`--enable-applications=model-transfer`) so `model-transfer` is opt-in across both install paths.
   - Introduce `modelTransfer.policy` (default `"Prefer"`, `""` hands ownership back to the runtime `Setting`) so upgrading `modelTransfer.enabled` from `false` to `true` re-asserts `Prefer` (or `Require`) automatically; align image-mode `worker` default policy to `"Disabled"` when `model-transfer` is not enabled unless explicitly overridden by env.
   - Build the zero-dependency pure-Python `gpustack_model_transfer` wheel inside `pack/gpustack-operator/Dockerfile` alongside `engine-sentinel`, stage it atomically with stale-wheel pruning through `device-manager`'s `stage-libs` initContainer (including `device-manager-mock`), and restrict `model-transfer`'s `stage-libs` to fallback-only (`not .Values.deviceManager.enabled`) using `$brokerImage`, eliminating both `ModelExpress` coupling and dual-writer version races.
   - Update all chart CI and E2E suites covering `model-transfer` to enable `modelTransfer.enabled=true` explicitly.
2. **Track 2 — Opt-Out `device-manager` Accelerator Allocation and External Vendor Device-Plugin Reuse**:
   - Decouple accelerator allocation from RDMA allocation in `device-manager` CLI flags (`--no-accelerator-allocator`, `--no-rdma-allocator`), Helm values (`deviceManager.allocator.accelerator.enabled: true`, `deviceManager.allocator.rdma.enabled: true`, nullable `global.manufacturers.<mfr>.allocatorEnabled`), and image-mode worker flags (`--disable-accelerator-allocator`, `--disable-rdma-allocator`).
   - Add additive optional `AllocatorMode` (`""`/`"Managed"`/`"External"`, empty treated as `Managed`) on `v1alpha1.DevicesGroup` (inherited by `v1.Devices`, merged per manufacturer in `alignDeviceGroups`, and included in `devicesInventoryProjection`) and additive optional `AllocatorMode` (`""`/`"Managed"`/`"External"`/`"Mixed"`) on `v1alpha1.InstanceTypeAcceleratorDetail` (shared by `InstanceType`, `AcceleratorType`, and `PodWebhook.frontingPool`).
   - Gate `External`-mode nodes with `Node.status.capacity[<base>] == 0` at the source (`detector.reportDevices` → `NodeFeature` + `Devices.Labels`), keeping `Devices.Spec.Groups` and `feature.gpustack.ai/acceleratable=true` intact while withholding and pruning `acceleratable.feature.gpustack.ai/<mfr>-<id>*` until `<base>` appears; wake `Detector` and `DevicesReconciler` immediately via a local `core.Node` `Status.Capacity` watch so `NodeQueueReconciler.validateTASFlavors` quota conservation and immutable `ResourceFlavor.Spec.NodeLabels` stay 100% intact.
   - Synthesize whole-card `Exclusive` occupancy in `Devices.Status.Groups` from active non-terminal bound Pods requesting `<base>` (UUID-matched when available on-node, deterministic index-ordered fallback otherwise), merge `External*` conditions by `type` under optimistic lock without clobbering `RDMASelectionResolved`, adapt Gate 3 (`NodeDevicesAdmissionReconciler`), `NodeFitLabelReconciler`, all four webhooks (`PodWebhook`, `InstanceWebhook`, `ModelDeploymentWebhook`, `ModelDeploymentForgerWebhook`), and verify `ModelDeployment` retirement and Elastic EP on `External` groups via per-`(node, manufacturer, groupID)` aggregate whole-card occupancy counts.

### User Stories

#### Story 1
As a cluster administrator, I want heavy optional modules like `model-transfer` to be opt-in (disabled by default) and enabled only when needed, so that fresh installations minimize node footprint, image pulls, privileged containers, and background reporting overhead.

#### Story 2
As a cluster administrator deploying GPUStack Operator onto an existing cluster that already runs vendor GPU Operators or device plugins (such as NVIDIA or AMD), I want to opt out of GPUStack's accelerator allocator (`deviceManager.allocator.accelerator.enabled=false` or per-manufacturer override) while keeping GPUStack's hardware discovery, topology, metrics, and RDMA allocation active, so that whole-card workloads schedule cleanly through the existing vendor device plugin without plugin collisions.

#### Story 3
As a cluster operator operating or evolving a cluster, I want GPUStack's managed allocator to remain the default on fresh installs and upgrades without breaking existing clusters, I want switching `model-transfer` from disabled to enabled to succeed in a single `helm upgrade` without stuck runtime `Setting`s, and I want a clear drain-and-switch procedure to move nodes safely between `External` and `Managed` allocation modes in either direction.

### Core Features & Acceptance Criteria

#### F1 — Opt-In `model-transfer`, Image-Mode Parity, and Explicit E2E Enablement

- Set `modelTransfer.enabled: false` by default in [values.yaml](../deploy/gpustack-operator/chart/values.yaml), while keeping `csi-driver-nfs.enabled: true`, `csi-driver-s3.enabled: true`, and `modelManager.enabled: true` as opt-out defaults.
- Add `modelTransfer.policy` (default `"Prefer"`, accepted values `""`, `"Prefer"`, `"Require"`) in `values.yaml` and `values.schema.json`:
  - If `modelTransfer.enabled` is `false`, the chart renders `GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY=Disabled` on the worker.
  - If `modelTransfer.enabled` is `true` and `modelTransfer.policy` is non-empty, the chart renders `GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY=<policy>` on the worker.
  - If `modelTransfer.enabled` is `true` and `modelTransfer.policy` is `""`, the chart omits the variable so the runtime `Setting` remains administrator-owned.
- Align image mode ([apps.go](../pkg/worker/kuberess/apps.go), [apps_gpustack_operator.go](../pkg/worker/kuberess/apps_gpustack_operator.go), [worker/option.go](../pkg/worker/option.go)):
  - Add `--enable-applications` for opt-in applications (starting with `model-transfer`) while preserving `--disable-applications` (including `*`) for opt-out applications.
  - If `--enable-applications` does not include `model-transfer`, image mode installs the bundled chart with `modelTransfer.enabled=false` and defaults `ModelArtifactRemoteDeliveryPolicy` to `"Disabled"` unless `GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY` is explicitly set in the worker environment.
  - If an application appears in both `--enable-applications` and `--disable-applications` (excluding `*`), validation fails explicitly.
- Update [model_prefetch.go](../pkg/worker/controllers/worker/model_prefetch.go) `SourceWorkerImageMissing` message to state that operators must enable `modelTransfer.enabled=true` (and configure `modelTransfer.images`).
- Update all chart CI and E2E cases exercising `model-transfer` (including [test-model-transfer.sh](../deploy/gpustack-operator/chart/ci/test-model-transfer.sh) and [case-6.sh](../.agents/skills/gpustack-operator-chart-e2e/cases/case-6.sh)) to assert default absence and pass `modelTransfer.enabled=true` (or `--enable-applications=model-transfer`) explicitly where `model-transfer` is tested.
- **Acceptance criteria**:
  - A default `helm template` and `helm install` render zero `model-transfer` `DaemonSet`s, `Service`s, TLS `Secret`s/`Certificate`s, or RBAC resources, omit `--model-transfer-state-root` and `/var/lib/gpustack/model-transfer` from `model-manager`, omit `requiresRepublish`/`tokenRequests` from `CSIDriver/model.csi.gpustack.ai`, and leave `model-manager`'s idle report interval at `5m`.
  - Upgrading a default release with `--set modelTransfer.enabled=true` deploys the `model-transfer` runtime and updates `Setting/model-artifact-remote-delivery-policy` from `Disabled` to `Prefer` on worker start without manual patching.
  - When `modelTransfer.enabled` is `false`, creating a `ModelPrefetch` with `spec.source: {}` still completes disk warm-up and reports `SourceReady=False` with an actionable reason naming `modelTransfer.enabled=true`; disaggregated `Tokenize` roles continue serving from local node caches and clearly surface unavailable remote metadata when a node lacks a local cache.

#### F2 — Decouple `ModelExpress` Wheel Staging from `model-transfer` `DaemonSet`s

- Build the zero-dependency pure-Python `gpustack-model-transfer` wheel from [model-transfer/python](../model-transfer/python/pyproject.toml) during the `gpustack-operator` image build ([Dockerfile](../pack/gpustack-operator/Dockerfile)), version-locked to `GPUSTACK_GIT_VERSION`, and place it under `/etc/gpustack/lib/model-transfer` (parallel to `engine-sentinel`).
- Extend [copy-dir.sh](../pack/gpustack-operator/rootfs/usr/bin/copy-dir.sh) to prune stale regular files under `<dst>/model-transfer` atomically under `flock` when `<src>/model-transfer` is present (mirroring `engine-sentinel`), so operator upgrades never accumulate multiple versioned `.whl` files while leaving sibling directories untouched.
- Stage `/etc/gpustack/lib` onto host `/var/lib/gpustack/operator/lib` through `device-manager`'s `stage-libs` initContainer on both real per-vendor DaemonSets and `device-manager-mock` ([device-manager/daemonset.yaml](../deploy/gpustack-operator/chart/templates/device-manager/daemonset.yaml)).
- Guard `model-transfer`'s `stage-libs` initContainer ([model-transfer/daemonset.yaml](../deploy/gpustack-operator/chart/templates/model-transfer/daemonset.yaml)) to render only when `not .Values.deviceManager.enabled`, using `$brokerImage` (`gpustack-operator`) rather than vendor `$image`, so `device-manager` is the sole host writer whenever enabled and vendor images never race or downgrade the staged wheel.
- **Acceptance criteria**:
  - With `modelTransfer.enabled: false` and `deviceManager.enabled: true` (including `deviceManager.mock.enabled: true`), `/var/lib/gpustack/operator/lib/model-transfer` on GPU nodes contains the versioned `gpustack_model_transfer` wheel after `device-manager` starts.
  - Upgrading the wheel version removes the previous `.whl` atomically without touching `engine-sentinel` or vendor slicing libraries.
  - A `ModelDeployment` using `--load-format=modelexpress` with a Hugging Face `ModelArtifact` renders and installs the wheel offline when `modelTransfer.enabled` is `false`.

#### F3 — Split and Opt-Out `device-manager` Allocator Controls

- Add two independent CLI flags to `device-manager serve` ([devicemanager/option.go](../pkg/devicemanager/option.go), [allocator/option.go](../pkg/devicemanager/allocator/option.go)):
  - `--no-accelerator-allocator`: disables vendor accelerator device-plugin servers (`<base>`, `.shared`, `.sliced`, `.partitioned`, `.visibility`) and stateful partition/subdevice reclaim loops.
  - `--no-rdma-allocator`: disables node-level RDMA device-plugin servers (`device.gpustack.ai/rdma`, `.shared`, `.partitioned`) and switches `RDMASelectionObserver` to a no-op while leaving `feature.gpustack.ai/rdma.*` discovery labels informational.
- Relax `--kube-socket` existence validation in `allocator.Options.Validate` when both `--no-accelerator-allocator` and `--no-rdma-allocator` are true, so pure discovery/metrics/topology deployments do not require a kubelet device-plugin socket.
- Expose matching Helm chart controls in [values.yaml](../deploy/gpustack-operator/chart/values.yaml) and [device-manager/daemonset.yaml](../deploy/gpustack-operator/chart/templates/device-manager/daemonset.yaml):
  - `deviceManager.allocator.accelerator.enabled: true` (cluster-wide opt-out default; GPUStack managed allocator stays primary).
  - `deviceManager.allocator.rdma.enabled: true` (opt-out default, independent of accelerator allocation).
  - Optional per-manufacturer override under `global.manufacturers.<mfr>.allocatorEnabled` (nullable boolean: `null`/omitted inherits `deviceManager.allocator.accelerator.enabled`; `false` forces external plugin reuse for that vendor; `true` forces GPUStack managed allocation for that vendor).
  - Ensure `deviceManager.mock.enabled: true` honors the cluster-wide `deviceManager.allocator.accelerator.enabled` and `deviceManager.allocator.rdma.enabled` flags so CPU-only CI can exercise both `Managed` and `External` modes.
- Expose cluster-wide image-mode opt-out flags on `gpustack-operator worker` (`--disable-accelerator-allocator`, `--disable-rdma-allocator`) propagated into `gpustackOperatorChartTemplate` ([apps_gpustack_operator.go](../pkg/worker/kuberess/apps_gpustack_operator.go)).
- Keep `stage-libs` initContainer active even when `--no-accelerator-allocator` is set so `engine-sentinel` and the `gpustack_model_transfer` wheel remain staged on nodes.
- Keep `deviceManager.createRuntimeClasses: true` non-destructive for pre-existing vendor `RuntimeClass`es (already guarded by Helm ownership lookup).
- **Acceptance criteria**:
  - With default values (`deviceManager.allocator.accelerator.enabled: true`, `deviceManager.allocator.rdma.enabled: true`), `device-manager` preserves 100% of existing managed accelerator and RDMA allocation behavior.
  - With `deviceManager.allocator.accelerator.enabled: false` and `deviceManager.allocator.rdma.enabled: true`, `device-manager` registers zero vendor accelerator device-plugin sockets (no `<mfr>.*.sock`), still registers RDMA sockets (`rdma.*.sock`), and passes startup/readiness probes alongside an active external vendor device plugin (such as `nvidia-device-plugin`).
  - Setting `global.manufacturers.nvidia.allocatorEnabled: false` and `global.manufacturers.hygon.allocatorEnabled: true` runs NVIDIA in `External` mode and Hygon in `Managed` mode on the same cluster.
  - Setting both `deviceManager.allocator.accelerator.enabled: false` and `deviceManager.allocator.rdma.enabled: false` allows `device-manager` to run discovery, topology, and metrics with zero kubelet device-plugin registrations and no `--kube-socket` requirement.

#### F4 — Explicit Allocation Ownership Schema, Source-Side `NodeFeature` Gating, and External Whole-Card `Devices` Ledger

- Add optional `DeviceAllocatorMode` (`""` / `"Managed"` / `"External"`, protobuf tag 12) on `v1alpha1.DevicesGroup` ([api/worker/v1alpha1/devices.go](../api/worker/v1alpha1/devices.go), automatically inherited by `v1.Devices`):
  - Empty `""` is treated as `Managed` for rolling-upgrade backward compatibility.
  - `Detector` ([detector.go](../pkg/devicemanager/detector/detector.go)) stamps `External` when `--no-accelerator-allocator` is active and `Managed` otherwise; `alignDeviceGroups` merges groups per manufacturer so mixed-vendor DaemonSets on one node never clobber each other's ownership mode.
- Gate `External`-mode nodes with missing external capacity at the **source of the scheduling chain** (`detector.reportDevices` + `nodeFeatureAlignment.apply`) to preserve `NodeQueueReconciler.validateTASFlavors` quota conservation ([node_queue.go](../pkg/worker/controllers/worker/node_queue.go)) and immutable `ResourceFlavor.Spec.NodeLabels` ([node_flavor.go](../pkg/worker/controllers/worker/node_flavor.go)):
  - When a manufacturer group is `External` and `Node.status.capacity[<base>] <= 0`:
    1. Keep recording the physical hardware in `Devices.Spec.Groups` (so discovery, topology, metrics, and `Devices.Status.Conditions` remain observable) and keep publishing `feature.gpustack.ai/acceleratable=true` (so `NodeFeatureReconciler` never misclassifies the GPU node as `cpu-only`).
    2. Withhold `acceleratable.feature.gpustack.ai/<mfr>-<id>*` from `NodeFeature` and `Devices.Labels`, and prune stale `acceleratable.feature.gpustack.ai/<mfr>*` keys owned by `d.manufacturers` in `nodeFeatureAlignment.apply`.
  - When `0 < Node.status.capacity[<base>] < physicalCards` (partial external exposure): keep `.count = physicalCards` in `NodeFeature` so a single dropped card does not trigger `ClusterQueue` `HoldAndDrain` flavor migration, while marking the `(physicalCards - capacity)` excess cards unavailable (`Remaining = 0`) in `Devices.Status.Groups` and recording `ExternalCapacityDegraded` in `Devices.Status.Conditions`.
  - When `Node.status.capacity[<base>] > physicalCards` (for example vendor time-slicing): cap whole-card accounting and `.count` at `physicalCards` and record `ExternalCapacityWarning` in `Devices.Status.Conditions`.
- Update `DevicesReconciler` ([controller.go](../pkg/deviceplugin/controller.go)) and `verifyKubeletAllocations` ([kubelet_allocations.go](../pkg/deviceplugin/kubelet_allocations.go)):
  - Watch the local `core.Node` object (predicated on `Status.Capacity` changes for known `<base>` resources) and fire an `OnExternalCapacityChanged` callback waking `Detector` immediately so installing or starting an external vendor plugin converges in seconds without waiting for the periodic detect floor.
  - Widen the Pod watch predicate (`Create`, `Delete`, `podUpdateChangesLedger`) to include any bound Pod on the node requesting a known `<base>` resource (including `DeletionTimestamp` changes and transitions into `Succeeded`/`Failed`).
  - In `verifyKubeletAllocations`: skip GPUStack 3-segment token parsing and `AllocatedAcceleratorAnnoKey` checks for `External` manufacturers; in pure `External` mode, degrade gracefully to index-ordered count charging if kubelet `PodResources` is unavailable; in `Managed` mode, fail closed with an actionable error naming any pre-existing external-plugin Pods that must be drained before managed allocation resumes.
  - Merge `ExternalResourceReady`, `ExternalCapacityDegraded`, and `ExternalCapacityWarning` into `Devices.Status.Conditions` strictly by owned condition `type` under optimistic lock retry, preserving `RDMASelectionResolved` and sibling manufacturers' conditions.
- Extend `BuildDesiredStatus` and `BuildDesiredStatusStrict` with optional `Node.status.capacity` and kubelet `PodResources` inputs:
  - For `External`-mode groups, charge active non-terminal bound Pods requesting `<base>` (including foreign non-Kueue Pods) as whole-card `Exclusive` allocations (`Remaining = 0`), matching hardware UUIDs from kubelet `PodResources` when available on-node and falling back to deterministic index-ordered count charging otherwise.
  - Honor `GPUSTACK_LEDGER_RELEASE_TERMINATED_PODS` consistently for `Succeeded`/`Failed` Pods.
- **Acceptance criteria**:
  - On an `External`-mode node with 4 GPUs where a foreign non-Kueue Pod holds 1 GPU, `Devices.Status.Groups` reports 1 card `Exclusive` (`Remaining=0`) and 3 cards free (`Remaining=1600000`), with zero `verifyKubeletAllocations` errors.
  - On a 2-node `External`-mode pool where node A advertises `nvidia.com/gpu=4` and node B has no vendor plugin (`nvidia.com/gpu=0`), `ClusterQueue` stays `TopologyReady=True` (zero `NonConservedQuota` errors), nominal quota is `4 × M`, `InstanceType`/`AcceleratorType` reports `Capacity=4`, and node B's `Devices` surfaces `ExternalResourceReady=False` naming `nvidia.com/gpu`.
  - Installing the vendor device plugin on node B causes `NodeFeature`, `ResourceFlavor`, `ClusterQueue` (`8 × M`), and `Devices` status to converge automatically with zero restarts.

#### F5 — Control-Plane Pools, Gate 3 Admission, Fit Labels, and Webhooks in `External` / `Mixed` Modes

- **`InstanceType` and `AcceleratorType` status** ([api/worker/v1alpha1/instance_type.go](../api/worker/v1alpha1/instance_type.go), [instance_type.go](../pkg/worker/controllers/worker/instance_type.go), [accelerator_type.go](../pkg/worker/controllers/worker/accelerator_type.go)):
  - Add optional `AllocatorMode` (`""` / `"Managed"` / `"External"` / `"Mixed"`, protobuf tag 8) to `v1alpha1.InstanceTypeAcceleratorDetail` (shared by `InstanceType.Status.Detail`, `AcceleratorType.Status.Detail`, and `PodWebhook.frontingPool`, without altering `workergateway` resource-view mirrors).
  - For `External`-mode groups, compute `EX` (`Capacity`, `Remaining`, `OnceMaxRequest`) from the external whole-card ledger; exclude `External` groups from `SH`, `SL`, `PT`, and `poolAcceleratorSlicedDetail`.
- **Gate 3 (`gpustack-node-devices` AdmissionCheck) and `NodeFitLabelReconciler`** ([node_devices_admission.go](../pkg/worker/controllers/worker/node_devices_admission.go), [node_devices_inflight.go](../pkg/worker/controllers/worker/node_devices_inflight.go), [node_fit_label.go](../pkg/worker/controllers/worker/node_fit_label.go)):
  - Capture `Node.status.capacity` on `scopedDevices` in `candidateDevices` and pass it into `BuildDesiredStatus` inside `chargeLedgers`.
  - Gate `cardLedger.servesFamily` on `!c.external` for non-exclusive families (`.shared`, `.sliced`, `.partitioned`), preventing Gate 3 from admitting non-exclusive demands onto `External` nodes during mixed-mode skew and automatically preventing `NodeFitLabelReconciler` (`fitLabelsOf`) from emitting sliced/shared fit labels for `External` groups.
  - Evaluate `podCharged` per container and per manufacturer ownership; for bound Pods targeting `External` groups, treat both active and terminal (`Succeeded`/`Failed`) bound Pods as charged so `inflightDemands` never double-counts a finished Pod of an active multi-Pod Workload.
- **Admission webhooks** ([pod.go](../pkg/worker/webhooks/worker/pod.go), [instance.go](../pkg/worker/webhooks/worker/instance.go), [model_deployment.go](../pkg/worker/webhooks/worker/model_deployment.go), [model_deployment_forger.go](../pkg/worker/webhooks/worker/model_deployment_forger.go)):
  - `PodWebhook.ValidateCreate`: look up `frontingPool` for all `.shared` (including `.shared: 1`), `.sliced*` (including `.sliced.memory-percentage`), and `.partitioned*` requests; return retryable errors when `!detail.AcceleratorReady()` and reject with an actionable Forbidden error naming GPUStack accelerator allocation when the pool is `External`.
  - `ModelDeploymentWebhook` and `ModelDeploymentForgerWebhook`: reject `.sliced*` and `.partitioned*` requests against `External` pools with an actionable opt-in error message while keeping `!detail.AcceleratorReady()` retryable.
  - `InstanceWebhook`: reject `Create` and `Start`-from-`Stopped` when `instType.Spec.Acceleratable`, `sshPublicKey` is set (`Name != ""`), `accelerator > 0` (or `nil`, matching `Default`), and the pool's `AllocatorMode` is `External` or `Mixed` (rejecting on `Mixed` prevents Kueue TAS livelock because `.visibility` is not Kueue-transformed). Allow CPU-only SSH `Instance`s, `accelerator: 0` SSH `Instance`s, non-SSH whole-card `Instance`s, and `Stop`/`Delete` of pre-existing `Instance`s.
- **Acceptance criteria**:
  - Whole-card `Pod`s, non-SSH `Instance`s, `ModelDeployment`s, and `ModelDeploymentForger` `ForgeSandbox`es admit, schedule via Kueue, run via the external vendor device plugin, and update `EX` `Remaining` accurately.
  - Submitting `.sliced*`, `.shared` (including `.shared: 1`), or `.partitioned*` workloads against an `External` pool is rejected at admission across all four webhooks with an actionable message.
  - Submitting an accelerated `Instance` with `spec.sshPublicKey` against an `External` or `Mixed` pool is rejected by `InstanceWebhook`; CPU-only SSH, `accelerator: 0` SSH, and non-SSH accelerated `Instance`s succeed.
  - When a foreign non-Kueue Pod occupies cards on an `External` node, `gpustack-node-devices` accounts for it and withholds over-admission with `Retry` instead of stranding Pods in `Pending`.

#### F6 — `ModelDeployment` Graceful Retirement and Elastic EP Adaptation in `External` Mode

- **Inventory bookend** ([model_deployment_retirement_release.go](../pkg/worker/controllers/worker/model_deployment_retirement_release.go)):
  - Include `group.AllocatorMode` in `devicesInventoryProjection` so a mid-operation `Managed <-> External` mode change fails closed safely.
- **Graceful retirement** ([model_deployment_retirement_release.go](../pkg/worker/controllers/worker/model_deployment_retirement_release.go)):
  - Record per-member and per-node allocation ownership (`Managed` vs `External`) and `<base>` whole-card request count on `modelDeploymentRetirementRelease`; do not fail closed on absent `AllocatedAcceleratorAnnoKey` for `External`-mode members.
  - Pass `Node.status.capacity` into `BuildDesiredStatusStrict` during capture and settling.
  - For `External`-mode groups, judge ledger agreement in `Settling` by comparing **per-`(node, manufacturer)` aggregate whole-card occupancy counts** (`publishedOccupied == rebuiltOccupied` and `publishedFree == rebuiltFree` across all `External` groups of that manufacturer on the node) alongside Pod absence and Kueue `Workload` removal, eliminating permanent mismatch when `device-manager` attributes specific UUIDs while worker rebuilds by index order across one shared `<base>` resource.
  - Keep strict `AllocatedAcceleratorAnnoKey` + card-for-card `releaseCardsAgree` verification unchanged on `Managed`-mode nodes.
- **Elastic EP** ([model_deployment_elastic_allocation.go](../pkg/worker/controllers/worker/model_deployment_elastic_allocation.go), [model_deployment_elastic_reconcile.go](../pkg/worker/controllers/worker/model_deployment_elastic_reconcile.go)):
  - When evaluating seated members on `External`-mode nodes, validate whole-card membership from the `main` container's `<base>` exclusive request matching the expected TP count, bound/running Pod state, Kueue `Workload` ownership, and aggregate external ledger agreement rather than requiring `AllocatedAcceleratorAnnoKey`.
  - Update `elasticSameRuntime` and `elasticDeleteCaptured` in [model_deployment_elastic_reconcile.go](../pkg/worker/controllers/worker/model_deployment_elastic_reconcile.go) so `External`-mode captured members compare their ownership/request claim cleanly instead of failing on `member.Claim == pod.Annotations[AllocatedAcceleratorAnnoKey]`.
  - Keep strict card-identity verification unchanged on `Managed`-mode nodes.
- **Soft degradation of per-Instance GPU metrics**:
  - On `External`-mode nodes, `Instance.Status.Allocations` and per-Instance GPU metrics degrade cleanly (empty unless UUID attribution is matched), while node-level `gpustack_accelerator_*`, `gpustack_rdma_*`, `devices/<node>/topology`, and Instance CPU/RAM/storage metrics continue functioning without errors.
- **Acceptance criteria**:
  - A `ModelDeployment` running on an `External`-mode pool scales up, rolls out, and scales down cleanly through `Draining -> Deleting -> Settling -> Completed` even when `device-manager` UUID placement differs from index order.
  - An Elastic EP `ModelDeployment` on an `External`-mode pool observes seated members and completes expand/shrink transitions cleanly through capture and deletion without failing on missing allocation annotations.
  - `Managed`-mode nodes retain strict `AllocatedAcceleratorAnnoKey` and card-for-card verification with zero regressions.

#### F7 — Documentation, Schema Regeneration, E2E Skill Alignment, and Tri-Profile Verification

- Regenerate API/deepcopy/protobuf/CRD artifacts (`make generate`) and Helm chart schema/docs (`make generate chart`).
- Update guides, shared routing index, and E2E/review skills ([docs/README.md](../docs/README.md), [vendor-prerequisites.md](../docs/getting-started/vendor-prerequisites.md), [installation-modes.md](../docs/operate/installation-modes.md), [remote.md](../docs/modules/model-delivery/remote.md), [settings.md](../docs/reference/settings.md), [NOTES.txt](../deploy/gpustack-operator/chart/templates/NOTES.txt), [case-6.sh](../.agents/skills/gpustack-operator-chart-e2e/cases/case-6.sh), [gpustack-operator-code-review/SKILL.md](../.agents/skills/gpustack-operator-code-review/SKILL.md)) with:
  - Opt-in `modelTransfer.enabled: false` default, `modelTransfer.policy`, and `ModelExpress` wheel decoupling.
  - Opt-out `deviceManager.allocator.accelerator.enabled: true` default, external vendor plugin reuse (`false` / per-manufacturer `allocatorEnabled`), Ascend/Intel single-resource-name override (`global.manufacturers.<mfr>.resourceName`), and the heterogeneous multi-resource-name non-goal boundary.
  - Standard per-node drain-and-switch runbook for bidirectional `Managed <-> External` mode transitions (`cordon` -> drain live GPU Pods -> switch plugin/flag -> `uncordon`).
- **Acceptance criteria**:
  - `make lint`, `make lint chart`, `make lint docs`, `make lint agents-shell`, and `RACE=false make test` pass with zero errors.
  - End-to-end verification covers all three profiles: (1) default install (`modelTransfer.enabled=false`, `managed` allocator, `ModelExpress` offline wheel staging), (2) opt-in `modelTransfer.enabled=true` upgrade (`Setting` transition `Disabled -> Prefer`, all `model-transfer` E2E/chart-E2E cases), and (3) opt-out `deviceManager.allocator.accelerator.enabled=false` reusing an external vendor device plugin (whole-card `Pod`, foreign-Pod accounting, `ModelDeployment` deploy/scale-down/rollout/Elastic EP, webhook refusals, single-node external plugin removal/reinstall convergence, and drained `External <-> Managed` switch).

### Notes / Constraints / Caveats

- **Upgrade compatibility**: Keeping `deviceManager.allocator.accelerator.enabled: true` as the default means existing clusters upgrading with default values keep GPUStack's managed allocator with zero surprise eviction. Existing clusters that rely on `model-transfer` must pass `--set modelTransfer.enabled=true` on upgrade (documented in migration docs and `NOTES.txt`).
- **Bidirectional mode switching (`Managed <-> External`)**: Same-node, same-manufacturer `Managed` and `External` plugins are mutually exclusive at runtime because kubelet permits only one device plugin per extended resource name. Switching modes in either direction is supported as a per-node maintenance workflow (`kubectl cordon`, drain running GPU Pods, start/stop external plugin and flip the chart value, `kubectl uncordon`). Switching without draining fails closed safely (`verifyKubeletAllocations` names un-drained external Pods when entering `Managed`; retirement/Elastic EP bookends hold on inventory mode change).
- **Mixed-mode rollout skew**: While a pool has both `Managed` and `External` nodes (`Status.Detail.AllocatorMode == "Mixed"`), `SH`/`SL`/`PT`/`SlicedDetail` and fit labels include `Managed` nodes only, Gate 3 rejects non-exclusive demands placed on `External` nodes, and `InstanceWebhook` rejects accelerated SSH `Instance`s until every node in the pool is `Managed` (preventing Kueue TAS livelock on `.visibility`).
- **Per-manufacturer single resource name**: External plugins for NVIDIA, AMD, Cambricon, Denglin, Hygon, Iluvatar, MetaX, MThreads, and T-Head match default `global.manufacturers.<mfr>.resourceName`. External plugins for Ascend (`huawei.com/Ascend910`, `huawei.com/Ascend310P`) and Intel (`gpu.intel.com/i915`, `gpu.intel.com/xe`) work on homogeneous clusters by overriding `global.manufacturers.<mfr>.resourceName`.
- **Kubernetes conventions**: Public APIs live under `worker.gpustack.ai/v1`; controller storage lives under `v1alpha1`. Never hand-edit `zz_generated.*`, `values.schema.json`, or chart `README.md`.
- **Host staging boundary**: `stage-libs` on `device-manager` stages logical-slicing shims, `engine-sentinel`, and the zero-dependency `gpustack_model_transfer` wheel under `flock` with stale-file pruning on `engine-sentinel` and `model-transfer`.

### Boundaries

- **Always:**
  - Keep `deviceManager.allocator.accelerator.enabled`, `deviceManager.allocator.rdma.enabled`, `csi-driver-nfs.enabled`, `csi-driver-s3.enabled`, and `modelManager.enabled` set to `true` (opt-out) by default, and `modelTransfer.enabled` set to `false` (opt-in) by default.
  - Keep `Managed` mode 100% backward compatible in allocation, slicing, sharing, MIG, SSH visibility, retirement, and Elastic EP behavior.
  - Fail closed with clear, actionable error messages when a user requests a `Managed`-only capability (`.shared`, `.sliced*`, `.partitioned*`, or accelerated SSH `Instance`) on an `External`-mode pool, or when switching into `Managed` mode with un-drained external-plugin Pods.
  - Run `make generate`, `make generate chart`, `make lint`, `make lint chart`, `make lint docs`, and `make lint agents-shell` after edits.
- **Ask first:**
  - Before making breaking changes to public `worker.gpustack.ai/v1` API schemas or removing existing CLI flags/Helm values.
  - Before adding vendor-specific kubelet `DeviceID` parsers for external plugins beyond standard hardware UUID matching (`Accelerator.ID`).
  - Before changing any default enabled switch beyond `modelTransfer.enabled: false`.
- **Never:**
  - Silently omit `device.gpustack.ai/<mfr>.visibility` from an accelerated SSH `Instance` `sshd` container and let the Pod start without device-cgroup access.
  - Register a GPUStack kubelet device-plugin socket for any manufacturer running with `--no-accelerator-allocator`.
  - Advertise phantom Kueue quota from an `External`-mode node whose `Node.status.capacity[<base>]` is `0`, or break `NodeQueueReconciler.validateTASFlavors` quota conservation.
  - Hand-edit generated Go files, protobuf files, CRDs, `values.schema.json`, or chart `README.md`.

### Risks and Mitigations

- **Existing clusters relying on `model-transfer` lose remote source workers on `helm upgrade` without `--set modelTransfer.enabled=true`** → Document the explicit `--set modelTransfer.enabled=true` upgrade flag in release notes, `NOTES.txt`, and `remote.md`; keep `ModelExpress` functional via `device-manager` wheel staging and keep `ModelPrefetch` disk warm-up unaffected.
- **Operator switches `External -> Managed` without draining pre-existing external-plugin GPU Pods** → `verifyKubeletAllocations` fails closed with an actionable error listing the un-drained Pod(s) so GPUStack never double-allocates a busy card; document the standard `cordon -> drain -> switch -> uncordon` procedure.
- **External vendor plugin runs time-slicing (`Node.status.capacity[<base>] > physicalCards`) or partial exposure (`0 < capacity < physicalCards`)** → Cap whole-card accounting at `physicalCards` and emit `ExternalCapacityWarning` when over-advertised; keep `.count = physicalCards` to avoid `ClusterQueue` `HoldAndDrain` churn and mark excess cards `Remaining=0` with `ExternalCapacityDegraded` when partially exposed.
- **Wheel version skew or lock race between `device-manager` and `model-transfer` over `/var/lib/gpustack/operator/lib/model-transfer`** → Make `device-manager` `stage-libs` the sole writer when `deviceManager.enabled=true`, add `flock`-guarded stale-wheel pruning to `pack/gpustack-operator/rootfs/usr/bin/copy-dir.sh`, and restrict `model-transfer` `stage-libs` to fallback-only (`not .Values.deviceManager.enabled`) using `$brokerImage`.
- **UUID-vs-index ledger disagreement between on-node `DevicesReconciler` and worker `BuildDesiredStatusStrict` in Retirement / Elastic EP** → Compare per-`(node, manufacturer, groupID)` aggregate whole-card occupied/free counts on `External` groups rather than per-card UUID identity, while preserving strict card-for-card verification on `Managed` groups.
- **Race between Pod scheduling and `DevicesReconciler` external ledger rebuild under concurrent Kueue admissions** → Pass `Node.status.capacity` into `BuildDesiredStatus` inside `NodeDevicesAdmissionReconciler.chargeLedgers` and keep bound terminated `External` Pods returning `podCharged=true`, matching `Managed` mode's inflight concurrency guarantees.
- **Container `RuntimeClassName` mismatch with external vendor plugin (for example CDI-only NVIDIA GPU Operator without an `nvidia` `RuntimeClass`)** → Existing worker logic ([instance.go](../pkg/worker/controllers/worker/instance.go), `getModelDeploymentRuntimeClassName`) already attaches `RuntimeClassName` only when the `RuntimeClass` object exists in the cluster, and `deviceManager.createRuntimeClasses` can be set to `false` when the vendor operator manages runtimes via CDI.

## Design Details

### Commands

**Local development environment (macOS `darwin/arm64`, Go 1.27.3, Helm 4.3.1 — no local Docker daemon or live K8s cluster):**

```bash
# Regenerate API types, deepcopy, CRDs, protobuf, webhooks (run after api/ edits)
make generate

# Regenerate Helm chart README.md and values.schema.json (run after values.yaml edits)
make generate chart

# Build gpustack-operator and gpustack-forge-step binaries locally
make build

# Run targeted package unit tests (fast inner loop)
go test -count=1 ./api/worker/... ./pkg/deviceplugin/... ./pkg/devicemanager/...
go test -count=1 ./pkg/system/... ./pkg/worker ./pkg/worker/kuberess/... ./pkg/modelmanager/...
go test -count=1 ./pkg/worker/controllers/worker/... ./pkg/worker/webhooks/worker/...

# Run full unit test suite (use RACE=false to match CI)
RACE=false make test

# Run copy-dir.sh wheel staging & pruning tests
bash pack/gpustack-operator/test-copy-dir.sh

# Run all relevant linters (Go, chart static renders & lint, docs/specs, .agents shell)
make lint
make lint chart
make lint docs
make lint agents-shell
```

**Post-implementation remote Linux build host & Kubernetes test cluster (provisioned after local implementation completes):**

```bash
# Build operator container image with gpustack_model_transfer wheel staged (Linux buildx)
PACKAGE_ARCH=amd64 PACKAGE_TAG=dev make package gpustack-operator

# Run chart install test against active remote kubeconfig cluster
CHART_TEST_IMAGE_REPOSITORY=gpustack/gpustack-operator CHART_TEST_IMAGE_TAG=dev make test chart
```

### Project Structure

```text
api/worker/v1alpha1/                # DevicesGroup.AllocatorMode, InstanceTypeAcceleratorDetail.AllocatorMode, External* conditions
api/worker/v1/                      # Public v1.Devices / v1.InstanceType / v1.AcceleratorType generated bindings & tests
pack/gpustack-operator/             # Dockerfile pure-Python gpustack_model_transfer wheel build, copy-dir.sh pruning + test
pkg/system/                         # Control-plane EnableApplications / allocator opt-out flags storage
pkg/worker/                         # worker CLI flags (--enable-applications, --disable-accelerator-allocator, --disable-rdma-allocator)
pkg/worker/kuberess/                # Image-mode chart overlay & default ModelArtifactRemoteDeliveryPolicy alignment
pkg/deviceplugin/                   # External whole-card ledger, Node capacity watch, kubelet verification guard, Conditions merge
pkg/devicemanager/                  # --no-accelerator-allocator / --no-rdma-allocator, detector AllocatorMode & NodeFeature gating
pkg/worker/controllers/worker/      # InstanceType, AcceleratorType, Gate 3 admission/inflight, NodeFitLabel, ModelPrefetch,
                                    # ModelDeployment retirement & Elastic EP (allocation + reconcile)
pkg/worker/webhooks/worker/         # PodWebhook, InstanceWebhook, ModelDeploymentWebhook, ModelDeploymentForgerWebhook gates
deploy/gpustack-operator/chart/     # Helm values, schema, README, worker/device-manager/model-transfer templates, NOTES.txt, ci/
docs/                               # README.md module index, vendor-prerequisites, installation-modes, remote, settings
.agents/skills/                     # chart-e2e case-6.sh opt-in alignment, code-review SKILL.md wheel staging note
```

### Code Style

Real snippet from [pkg/devicemanager/allocator/option.go](../pkg/devicemanager/allocator/option.go) showing the existing opt-out flag pattern:

```go
// Control.
fs.BoolVar(&o.NoShared, "no-shared", o.NoShared,
	"whether to disable creating shared devices.")
fs.BoolVar(&o.NoSliced, "no-sliced", o.NoSliced,
	"whether to disable creating sliced devices.")
fs.BoolVar(&o.NoPartitioned, "no-partitioned", o.NoPartitioned,
	"whether to disable creating hardware-partitioned devices.")
```

Key repository conventions:
- Use `snake_case` for multi-word Go filenames; reuse helpers under `pkg/utils/` (`json`, `mapx`, `slicex`, `osx`, `waitx`, `ctrlclix`).
- Keep Go comments plain and short without emoji, decorative symbols, or spec task IDs.
- Write API doc comments describing cluster-facing field semantics (not Go types or implementation details) to satisfy `hack/check/api-descriptions.sh`.
- Write table-driven unit tests with controller-runtime fake clients registering matching field indexers (`WithIndex`).
- Run `make lint` before regenerating code/chart artifacts (`make generate`, `make generate chart`) because `make lint` auto-formats imports.

### Implementation Plan

Execution waves (all parallel tasks own strictly disjoint paths):
- **Wave 1**: `T1`, `T2`, `T3` (3 parallel)
- **Wave 2**: `T5` (after `T1`)
- **Wave 3**: `T4`, `T6`, `T7` (3 parallel after `T1`, `T5`)
- **Wave 4**: `T8` (after `T2`, `T3`, `T4`; overlaps with `T6`, `T7`)
- **Wave 5**: `T9` (final docs, skill alignment, and local verification checkpoint after `T6`, `T7`, `T8`)

- [x] **T1 · API schema and codegen for allocation ownership**
      Blocked by: None
      Owns: `api/worker/v1alpha1/devices.go`, `api/worker/v1alpha1/devices_test.go`, `api/worker/v1alpha1/instance_type.go`, `api/worker/v1alpha1/instance_type_test.go`, `api/worker/v1alpha1/zz_generated.*`, `api/worker/v1alpha1/generated.*`, `api/worker/v1/devices_test.go`, `api/worker/v1/zz_generated.*`, `api/worker/v1/generated.*`, `api/worker/zz_generated.openapi.go`, `pkg/kubeclients/applyconfiguration/worker/v1alpha1/{devicesgroup,devicesstatus,instancetypeacceleratordetail,instancetypedetail}.go`
      Gate: review
      Acceptance: `v1alpha1.DevicesGroup` carries optional `AllocatorMode` (`""`/`"Managed"`/`"External"`, protobuf tag 12, empty defaults to `Managed`, exposed on `v1.Devices`) and `v1alpha1.InstanceTypeAcceleratorDetail` carries optional `AllocatorMode` (`""`/`"Managed"`/`"External"`/`"Mixed"`, protobuf tag 8); condition constants (`ExternalResourceReady`, `ExternalCapacityDegraded`, `ExternalCapacityWarning`) are defined; `make generate` produces clean generated code and passes `hack/check/api-descriptions.sh`; unit tests cover zero-value backward compatibility and `v1` projection.
      Verify: `make generate && go test -count=1 ./api/worker/... && bash hack/check/api-descriptions.sh .`

- [x] **T2 · ModelExpress wheel packaging and atomic stage-libs pruning**
      Blocked by: None
      Owns: `pack/gpustack-operator/Dockerfile`, `pack/gpustack-operator/rootfs/usr/bin/copy-dir.sh`, `pack/gpustack-operator/test-copy-dir.sh`
      Gate: review
      Acceptance: `pack/gpustack-operator/Dockerfile` builds the zero-dependency pure-Python `gpustack_model_transfer` wheel version-locked to `GPUSTACK_GIT_VERSION` and places it under `/etc/gpustack/lib/model-transfer`; `copy-dir.sh` prunes stale regular files under `<dst>/model-transfer` atomically under `flock` when `<src>/model-transfer` is present without touching `engine-sentinel` or vendor slicing libs; shell tests prove idempotency, stale-wheel pruning across version bumps, and sibling preservation.
      Verify: `bash pack/gpustack-operator/test-copy-dir.sh`

- [x] **T3 · Image-mode opt-in model-transfer, allocator opt-out flags, and ModelPrefetch message**
      Blocked by: None
      Owns: `pkg/system/control.go`, `pkg/system/control_test.go`, `pkg/setting/{types,types_test,kuberes}.go`, `pkg/worker/settings/{kuberes,kuberes_test,value}.go`, `pkg/worker/option.go`, `pkg/worker/option_test.go`, `pkg/worker/kuberess/apps.go`, `pkg/worker/kuberess/apps_test.go`, `pkg/worker/kuberess/apps_gpustack_operator.go`, `pkg/worker/kuberess/apps_gpustack_operator_test.go`, `pkg/worker/controllers/worker/model_prefetch.go`, `pkg/worker/controllers/worker/model_prefetch_test.go`
      Gate: review
      Acceptance: `worker` adds `--enable-applications` (opt-in `model-transfer`, conflict with `--disable-applications` fails validation), defaults `ModelArtifactRemoteDeliveryPolicy` to `Disabled` in image mode when `model-transfer` is not enabled (unless `GPUSTACK_MODEL_ARTIFACT_REMOTE_DELIVERY_POLICY` is explicitly set), adds `--disable-accelerator-allocator` and `--disable-rdma-allocator` propagated into `gpustackOperatorChartTemplate`, and updates `ModelPrefetch` `SourceWorkerImageMissing` to mention enabling `modelTransfer.enabled=true`; table-driven unit tests cover flags, conflicts, policy defaulting, and rendered overlay values.
      Verify: `go test -count=1 ./pkg/system/... ./pkg/setting/... ./pkg/worker ./pkg/worker/settings/... ./pkg/worker/kuberess/... ./pkg/worker/controllers/worker/...`

- [x] **T5 · External whole-card Devices ledger, Node watch, kubelet guard, and Conditions merge**
      Blocked by: T1
      Owns: `pkg/deviceplugin/**`
      Gate: review
      Acceptance: `BuildDesiredStatus` and `BuildDesiredStatusStrict` accept optional `Node.status.capacity` and kubelet `PodResources` inputs so `External` groups synthesize whole-card `Exclusive` occupancy for all bound non-terminal `<base>` Pods (UUID-matched when available, deterministic index-order fallback otherwise; honoring `GPUSTACK_LEDGER_RELEASE_TERMINATED_PODS`), mark cards unavailable when `capacity[<base>] == 0` or partially reduced (`0 < capacity < physicalCards`), and cap at `physicalCards` when over-advertised; `verifyKubeletAllocations` skips `External` manufacturers, falls back on kubelet errors in pure `External` mode, and names un-drained external Pods when entering `Managed` mode; `DevicesReconciler` watches local `core.Node` `Status.Capacity` (firing `OnExternalCapacityChanged`), widens Pod predicates for bound `<base>` Pods, and merges `External*` conditions by `type` under optimistic lock without clobbering `RDMASelectionResolved`; `RDMASelectionObserver` supports a disabled no-op mode; `Managed` behavior and strict-vs-ordinary lockstep tests stay green.
      Verify: `go test -count=1 ./pkg/deviceplugin/...`

- [x] **T4 · Split device-manager allocator flags, source-side NodeFeature gating, and capacity wake**
      Blocked by: T1, T5
      Owns: `pkg/devicemanager/**`
      Gate: review
      Acceptance: `device-manager serve` adds `--no-accelerator-allocator` and `--no-rdma-allocator`, skips vendor accelerator device-plugin servers and reclaim loops when `--no-accelerator-allocator` is set, skips RDMA device-plugin server and disables `RDMASelectionObserver` when `--no-rdma-allocator` is set (keeping `feature.gpustack.ai/rdma.*` discovery labels informational), and relaxes `--kube-socket` validation when both are set; `Detector` stamps per-manufacturer `AllocatorMode` on `DevicesGroup` (preserved across multi-vendor merges in `alignDeviceGroups`), withholds and prunes `acceleratable.feature.gpustack.ai/<mfr>-<id>*` in `NodeFeature` and `Devices.Labels` while keeping `Devices.Spec.Groups` and `feature.gpustack.ai/acceleratable=true` when `External` and `Node.status.capacity[<base>] <= 0` (keeping `.count = physicalCards` when `capacity > 0`), and wakes immediately on `DevicesReconciler.OnExternalCapacityChanged`.
      Verify: `go test -count=1 ./pkg/devicemanager/...`

- [x] **T6 · Control-plane pool status, Gate 3 admission, fit labels, and admission webhooks**
      Blocked by: T1, T5
      Owns: `pkg/worker/controllers/worker/{instance_type,instance_type_test,accelerator_type,accelerator_type_test,node_devices_admission,node_devices_admission_test,node_devices_inflight,node_devices_inflight_test,node_fit_label,node_fit_label_test}.go`, `pkg/worker/webhooks/worker/{pod,pod_test,instance,instance_test,model_deployment,model_deployment_test,model_deployment_forger,model_deployment_forger_test}.go`
      Gate: review
      Acceptance: `InstanceType` and `AcceleratorType` populate `Status.Detail.AllocatorMode` (`Managed`/`External`/`Mixed`) and exclude `External` groups from `SH`/`SL`/`PT` and `SlicedDetail`; Gate 3 passes `Node.status.capacity` into `BuildDesiredStatus`, guards `cardLedger.servesFamily` on `!c.external` for non-exclusive families (also excluding `External` groups from `NodeFitLabelReconciler`), and evaluates `podCharged` per container/manufacturer while keeping bound terminated `External` Pods charged; `PodWebhook` (including `.shared: 1` and `.sliced.memory-percentage`), `ModelDeploymentWebhook`, and `ModelDeploymentForgerWebhook` reject non-exclusive modes on `External` pools with actionable opt-in errors while keeping not-ready retryable; `InstanceWebhook` rejects Create and Start-from-Stopped for accelerated `Instance`s with `accelerator > 0` (or `nil`) and `sshPublicKey` on `External` and `Mixed` pools while allowing CPU-only SSH, `accelerator: 0` SSH, non-SSH accelerated, and Stop/Delete.
      Verify: `go test -count=1 ./pkg/worker/controllers/worker/... ./pkg/worker/webhooks/worker/...`

- [x] **T7 · ModelDeployment graceful retirement and Elastic EP external-mode aggregate verification**
      Blocked by: T1, T5
      Owns: `pkg/worker/controllers/worker/{model_deployment_retirement_release,model_deployment_retirement_release_test,model_deployment_elastic_allocation,model_deployment_elastic_allocation_test,model_deployment_elastic_reconcile,model_deployment_elastic_reconcile_test}.go`
      Gate: review
      Acceptance: `devicesInventoryProjection` includes `group.AllocatorMode`; retirement capture/validation/settling and Elastic EP observation/capture/deletion (`elasticSameRuntime`, `elasticDeleteCaptured`) record per-member and per-node allocation ownership plus `<base>` card counts, pass `Node.status.capacity` into `BuildDesiredStatusStrict`, and verify `External` groups by per-`(node, manufacturer)` aggregate whole-card occupied/free counts so UUID-vs-index divergence between `device-manager` and `worker` never stalls transitions; `Managed` strict card-identity verification remains unchanged and tested.
      Verify: `go test -count=1 ./pkg/worker/controllers/worker/...`

- [x] **T8 · Helm chart defaults, policy switch, allocator toggles, schema regen, and chart CI tests**
      Blocked by: T2, T3, T4
      Owns: `deploy/gpustack-operator/chart/{values.yaml,values.schema.json,README.md,README.md.gotmpl,templates/**,ci/**}`, `pkg/modelmanager/chart_render_test.go`, `pkg/worker/kuberess/chart_test.go`
      Gate: review
      Acceptance: `values.yaml` defaults `modelTransfer.enabled: false`, adds `modelTransfer.policy: "Prefer"` (with `""` releasing runtime `Setting` ownership), keeps `csi-driver-nfs`/`csi-driver-s3`/`modelManager` default `true`, adds `deviceManager.allocator.accelerator.enabled: true`, `deviceManager.allocator.rdma.enabled: true`, and nullable `global.manufacturers.<mfr>.allocatorEnabled`; `device-manager` (including `device-manager-mock`) stages `/var/lib/gpustack/operator/lib` via `stage-libs` and renders `--no-accelerator-allocator`/`--no-rdma-allocator`; `model-transfer/daemonset.yaml` runs `stage-libs` only when `not .Values.deviceManager.enabled` using `$brokerImage`; `NOTES.txt` documents opt-in `model-transfer` and `Managed <-> External` drain-and-switch; `make generate chart` updates `values.schema.json` and chart `README.md`; `test-model-transfer.sh`, `chart_render_test.go`, and `chart_test.go` cover default and opt-in/opt-out combinations.
      Verify: `make generate chart && make lint chart && go test -count=1 ./pkg/modelmanager/... ./pkg/worker/kuberess/...`

- [x] **T9 · Docs, module index, E2E skill alignment, and local verification checkpoint**
      Blocked by: T6, T7, T8
      Owns: `docs/**`, `.agents/skills/gpustack-operator-chart-e2e/cases/case-6.sh`, `.agents/skills/gpustack-operator-code-review/SKILL.md`
      Acceptance: `docs/README.md` indexes `specs/2026-12-26-opt-in-model-transfer-and-external-device-plugin.md`; `vendor-prerequisites.md`, `installation-modes.md`, `remote.md`, and `settings.md` document opt-in `model-transfer`, opt-out external device-plugin reuse, Ascend/Intel single-resource-name override, and bidirectional `Managed <-> External` drain-and-switch migration; `chart-e2e/cases/case-6.sh` asserts default `model-transfer` absence and explicitly enables `--enable-applications=model-transfer` for the `model-transfer` leg; `gpustack-operator-code-review/SKILL.md` reflects `gpustack-operator` staging the `model-transfer` wheel; all local lint and unit test gates pass.
      Verify: `make lint && make lint chart && make lint docs && make lint agents-shell && RACE=false make test`

### Test Plan

[x] I/we understand the owners of the involved components may require updates to existing tests to make this code solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates

- Update existing static render and chart assertions that assumed `modelTransfer.enabled=true` by default: [test-model-transfer.sh](../deploy/gpustack-operator/chart/ci/test-model-transfer.sh), `pkg/modelmanager/chart_render_test.go`, and `pkg/worker/kuberess/chart_test.go`.
- Update [case-6.sh](../.agents/skills/gpustack-operator-chart-e2e/cases/case-6.sh) so the default image-mode leg asserts `model-transfer` is absent and the `model-transfer` verification leg explicitly passes `--enable-applications=model-transfer`.
- Ensure every remote E2E and benchmark run covering `model-transfer` explicitly enables `modelTransfer.enabled=true` during Helm installation or upgrade.

#### Unit tests

Every added or modified Go package carries table-driven unit tests using controller-runtime fake clients (with matching `WithIndex` field indexers). Target coverage for new and modified code paths (`>= 80%` on added logic; actual percentages recorded when implementation completes):

- `api/worker/v1alpha1` & `api/worker/v1`: `2026-12-26` — target `>= 85%` on added helpers (`IsExternalAllocator`, empty-to-`Managed` backward compatibility, `v1.Devices` and `InstanceTypeAcceleratorDetail` round-trip).
- `pkg/deviceplugin`: `2026-12-26` — target `>= 85%` on external whole-card ledger synthesis (foreign + Kueue `<base>` Pods, UUID match vs index-order fallback, `capacity=0` / partial capacity / time-slicing over-advertisement, `GPUSTACK_LEDGER_RELEASE_TERMINATED_PODS`), `verifyKubeletAllocations` mixed-vendor & un-drained Pod errors, `Devices.Status.Conditions` merge preserving `RDMASelectionResolved`, and `Node`/Pod watch predicates.
- `pkg/devicemanager` (`allocator/`, `detector/`): `2026-12-26` — target `>= 85%` on `--no-accelerator-allocator`, `--no-rdma-allocator`, `--kube-socket` relaxation, `alignDeviceGroups` multi-vendor mode preservation, source-side `NodeFeature` withholding and stale-key pruning, and `OnExternalCapacityChanged` wake handling.
- `pkg/system`, `pkg/worker`, `pkg/worker/kuberess`: `2026-12-26` — target `>= 85%` on `--enable-applications`, conflict rejection with `--disable-applications`, image-mode `ModelArtifactRemoteDeliveryPolicy` default alignment, and `--disable-accelerator-allocator` / `--disable-rdma-allocator` chart overlay generation.
- `pkg/worker/controllers/worker`: `2026-12-26` — target `>= 85%` on `InstanceType`/`AcceleratorType` `AllocatorMode` & zeroed `SH`/`SL`/`PT`, Gate 3 `chargeLedgers` (`Node.status.capacity`), `cardLedger.servesFamily` external guard, `NodeFitLabelReconciler` exclusion, terminated-Pod `podCharged` inflight guard, `ModelPrefetch` message, and `ModelDeployment` Retirement + Elastic EP aggregate whole-card verification (including UUID-vs-index divergence and `elasticDeleteCaptured`).
- `pkg/worker/webhooks/worker`: `2026-12-26` — target `>= 85%` on `PodWebhook` (`.shared: 1`, `.shared: 2`, `.sliced.memory-percentage`, `.sliced.memory-mib`, `.partitioned`), `InstanceWebhook` (`Create` and `Start` SSH rejection on `External`/`Mixed` pools, `accelerator: 0` SSH allowed, CPU-only SSH allowed, non-SSH allowed, `Stop`/`Delete` allowed), `ModelDeploymentWebhook`, and `ModelDeploymentForgerWebhook`.
- `pack/gpustack-operator/test-copy-dir.sh`: `2026-12-26` — 100% pass on `flock` atomic staging, stale `gpustack_model_transfer-*.whl` pruning across version bumps, and `engine-sentinel` / vendor slicing library preservation.

#### Integration tests

- **Helm render & schema matrix** (`make lint chart`, `pkg/modelmanager/chart_render_test.go`, `pkg/worker/kuberess/chart_test.go`): verify default (`modelTransfer.enabled=false`, `deviceManager.allocator.accelerator.enabled=true`), opt-in `modelTransfer.enabled=true` across `policy="Prefer"`, `"Require"`, `""`, opt-out `deviceManager.allocator.accelerator.enabled=false`, per-manufacturer `global.manufacturers.<mfr>.allocatorEnabled` mixed matrix, `deviceManager.mock.enabled=true` `stage-libs` wiring, and `model-transfer` fallback `stage-libs` when `deviceManager.enabled=false`.
- **Multi-controller TAS conservation integration (fake client)**: wire `Detector` source-side `NodeFeature` gating -> `NodeFlavorReconciler` -> `NodeQueueReconciler.validateTASFlavors` on a 2-node `External` pool where node A advertises `nvidia.com/gpu=4` and node B advertises `0`, proving `ClusterQueue` stays `TopologyReady=True` with quota `4 × M` (zero `NonConservedQuota`), then flip node B to `4` and verify automatic convergence to `8 × M`.

#### e2e tests

Executed on the remote Linux build host and Kubernetes test cluster provisioned after implementation (covering all three profiles in one install/test cycle):

1. **Profile 1 — Default installation (`modelTransfer.enabled=false`, `managed` allocator)**:
   - Install with default Helm values; verify zero `model-transfer` `DaemonSet`s/`Service`s/TLS/RBAC objects, no CSI `tokenRequests`, 5-minute `model-manager` idle report cadence, and `gpustack_model_transfer` wheel staged at `/var/lib/gpustack/operator/lib/model-transfer` by `device-manager`.
   - Deploy a `--load-format=modelexpress` `ModelDeployment` and verify offline wheel bootstrap succeeds without `model-transfer`.
   - Verify `Managed`-mode whole-card, `.sliced`, `.shared`, `.partitioned`, and SSH GPU `Instance` workflows pass with zero regressions.
2. **Profile 2 — Opt-in `model-transfer` (`modelTransfer.enabled=true`)**:
   - Run `helm upgrade --set modelTransfer.enabled=true` on the default release; verify `Setting/model-artifact-remote-delivery-policy` transitions `Disabled -> Prefer` automatically, `model-transfer` source DaemonSets start cleanly with no wheel-staging conflict, and all `model-transfer` E2E / `chart-e2e` (`case-6.sh` with `--enable-applications=model-transfer`) cases pass.
3. **Profile 3 — Opt-out external vendor device-plugin reuse (`deviceManager.allocator.accelerator.enabled=false`)**:
   - Deploy onto a cluster running an active external vendor device plugin (e.g. `nvidia-device-plugin`) with `--set deviceManager.allocator.accelerator.enabled=false`: verify zero `<mfr>.*.sock` registrations, active RDMA sockets (`rdma.*.sock`), and healthy `device-manager` probes.
   - Start a foreign non-Kueue GPU Pod and verify `Devices.Status.Groups`, `InstanceType`/`AcceleratorType` `EX` remaining, and Gate 3 `Retry` prevent over-admission.
   - Deploy a whole-card `ModelDeployment`, scale up, roll out, scale down through `Draining -> Deleting -> Settling -> Completed`, and exercise Elastic EP resize where supported.
   - Verify admission rejections for `.sliced*`, `.shared`, `.partitioned*`, and accelerated SSH `Instance`s, while CPU-only SSH and non-SSH accelerated `Instance`s succeed.
   - Remove the external vendor plugin from one node (`capacity=0`) while another node keeps it, verify `ClusterQueue` stays `TopologyReady=True` with reduced quota and `ExternalResourceReady=False` on the affected node's `Devices`, then reinstall the plugin and verify zero-restart convergence.
   - Perform a drained node switch (`External -> Managed` via `cordon` -> drain GPU Pods -> stop external plugin -> enable managed allocator -> `uncordon`) and verify strict managed allocation and SSH GPU `Instance` support restore cleanly.

## Alternatives

1. **Default `deviceManager.allocator.accelerator.enabled` to `false` (opt-in)**: Rejected because GPUStack's managed accelerator allocator is the primary recommended default (unlocking slicing, sharing, MIG, and SSH GPU Instances out of the box), and keeping it opt-out (`true`) avoids unintended `managed -> external` default flips and `HoldAndDrain` evictions on existing clusters during `helm upgrade`.
2. **Gate zero-capacity `External` nodes inside `NodeFlavorReconciler` / `NodeQueueReconciler` instead of at `NodeFeature`**: Rejected because `NodeQueueReconciler.validateTASFlavors` enforces strict quota conservation against `ResourceFlavor.Spec.NodeLabels` (which are immutable) and `PoolFlavorSelector`; worker-side filtering either triggers `NonConservedQuota` or allows Kueue TAS to schedule Pods onto zero-capacity nodes, and duplicates capacity checks across five controllers.
3. **Support live hot-swap between `Managed` and `External` without draining running GPU Pods**: Rejected because kubelet does not transfer live device leases between device plugins and vendor kubelet `DeviceID` formats are non-standard across 11 vendors; attempting live hot-swap risks double-allocating busy physical cards and leaving orphaned MIG/stateful slices. Bidirectional switching is instead supported cleanly via standard per-node `cordon` and GPU Pod drain.
4. **Make `csi-driver-nfs`, `csi-driver-s3`, or `modelManager` opt-in**: Rejected because both CSI drivers are already shipped as default-enabled storage components and `modelManager` underpins node weight delivery, `ModelPrefetch`, and `ModelDeploymentForger`.
5. **Bypass `Devices.Status.Groups` and `gpustack-node-devices` in `External` mode (rely on Kueue quota alone)**: Rejected because shared clusters running vendor device plugins commonly host non-Kueue GPU Pods; bypassing the ledger blinds GPUStack to foreign Pods, causes over-admission into `Pending`, and forks five controllers into parallel code paths.
6. **Keep `device.gpustack.ai/<mfr>.visibility` running in `External` mode by reverse-engineering vendor kubelet `DeviceID`s for SSH `Instance`s**: Rejected because it forces kubelet device-plugin registration even when allocation is disabled and creates high maintenance cost across 11 external vendor plugins whose private ID formats and CDI paths vary; rejecting accelerated SSH `Instance`s at `InstanceWebhook` with a clear opt-in hint is safer and cleaner.
7. **Support multiple external resource names per manufacturer in one cluster (Ascend `Ascend910`/`Ascend310P`, Intel `i915`/`xe`) in this spec**: Rejected because Kueue `resources.transformations` and `pkg/nodefeature` assume one resource name per manufacturer; reusing `global.manufacturers.<mfr>.resourceName` keeps this spec bounded and verifiable in one pass.
8. **Split `model-transfer` opt-in and `device-manager` external plugin reuse into two separate specs**: Rejected by user preference so both tracks land, install, test, and verify together in one unified cycle.

## Open Questions

None.
