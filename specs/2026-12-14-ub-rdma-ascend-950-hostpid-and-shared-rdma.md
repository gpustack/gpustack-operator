# Spec: UB-Bus RDMA DPU Management, Ascend 950 Host PID Support, and Unified Shared RDMA Alignment

Status: Shipped
Type: Feature

- **Related Specs**: [2026-09-20-rdma-extended-resource.md](2026-09-20-rdma-extended-resource.md) · [2026-09-22-fabric-interface-count.md](2026-09-22-fabric-interface-count.md) · [2026-10-30-rdma-network-selection.md](2026-10-30-rdma-network-selection.md) · [2026-11-19-model-deployment-ascend-a5-comm-res.md](2026-11-19-model-deployment-ascend-a5-comm-res.md) · [2026-11-20-ascend-a5-kvcache-modeltransfer-and-dram-normalization.md](2026-11-20-ascend-a5-kvcache-modeltransfer-and-dram-normalization.md)

## Summary

Extend `gpustack-operator` across three coordinated areas for Ascend Atlas A5 (`950PR` / `950DT`, `Family == "950"`) and RDMA workloads.
First, complete UB-bus Host RoCE DPU (such as Huawei HiNIC5 `hrn5_*` on `/sys/bus/ub/devices`) management under `device.gpustack.ai/rdma*` by recognizing the UB bus in verbs discovery, keying whole-function and SR-IOV VF RDMA tokens on stable HCA names (`<hca>:<hca>:<index>`), and mounting host user-space verbs provider libraries read-only via `pkg/utils/hostfs` during `Allocate`.
Second, add a tri-state `hostPID` field on `ModelDeploymentRole` (aligned with [gpustack/runtime#60](https://github.com/gpustack/runtime/pull/60)) that defaults to `true` for Ascend A5 `vLLM` roles so `vllm-ascend` CPU binding can locate and pin host `uvb_poll_window_thread` threads.
Third, align Kubernetes RDMA resource and capability injection with [gpustack/runtime#57](https://github.com/gpustack/runtime/pull/57): switch multi-interface RDMA grants in `ModelDeployment` and `KVCacheBackend` to `device.gpustack.ai/rdma.shared` paired with a new `feature.gpustack.ai/rdma.count` node-affinity pin (rendered directly on non-Kueue workloads such as `KVCacheBackend` DaemonSets and CPU-only `ModelDeployment` roles, and injected by `PodWebhook` on Kueue-queued Pods), allow `resources.interface` on `ModelDeployment` single-Pod `Server` and `command` take-over roles as well as `Instance`, and automatically inject `IPC_LOCK` and `SYS_RESOURCE` in `PodWebhook` for non-privileged queued containers requesting `device.gpustack.ai/rdma*`.

## Motivation

Three operational gaps prevent Ascend A5 Host RoCE, Ascend A5 `vLLM` CPU binding, and multi-interface shared RDMA workloads from working consistently across `gpustack-operator` and `gpustack/runtime`:

1. **Incomplete UB-bus RDMA DPU support and unstable token identity under netns moves**:
   - Ascend A5 hosts expose two distinct UnifiedBus (UB) planes:
     - **On-die UB / URMA scale-up interconnect** (`/dev/ummu`, `/dev/uburma`, DCMI EIDs and SuperPod topology): managed alongside NPU allocation (`ASCEND_VISIBLE_DEVICES`) and recorded in `Devices.spec.groups[].accelerators[].topology.fabric` (`kind: ub`). It exposes no `/sys/class/infiniband` entries and is not a Linux verbs RDMA resource.
     - **UB-bus Host RoCE DPU NICs** (such as Huawei HiNIC5 `hrn5_0..15`, netdevs `ens0f0..ens3f3`, hardware ID `0xcc08:0x8200` on `/sys/bus/ub/devices/<ubID>`): standard Linux `infiniband`/`uverbs` RoCEv2 devices whose parent bus is `ub` instead of `pci`.
   - In upstream MindCluster (`https://gitcode.com/Ascend/mind-cluster`, commit `ea269d56e`), `k8s-rdma-shared-dev-plugin` advertises UB-bus RDMA DPUs as `huawei.com/ub_rdma` and relies on `ascend-docker-runtime` (via `ASCEND_RDMA_DEVICES` and `rdma_devices.conf` -> `rdma_driver.list`) to mount user-space `hrn5` verbs libraries (`/etc/libibverbs.d/hrn5.driver`, `/usr/lib64/libibverbs/libhrn5-rdmav34.so`, `/usr/lib64/libhrn5-rdmav34.so`, `/usr/lib64/libhrn5.so*`, `/usr/lib64/libibv_extend.so*`, `/usr/lib64/libc_sec.so`).
   - In `gpustack-operator`:
     - [pkg/devicemanager/detector/network.go](../pkg/devicemanager/detector/network.go) already detects `bus: "ub"` via `busFromSubsystem` and associates `<device>/infiniband/hrn5_*`, while [pkg/devicemanager/detector/rdma.go](../pkg/devicemanager/detector/rdma.go) only inspects `classifyBus == "pci"` and leaves `AllocationUnit` empty for UB-bus HCAs.
     - [pkg/deviceplugin/rdma_allocate.go](../pkg/deviceplugin/rdma_allocate.go) injects `/dev/infiniband/uverbsN`, `rdma_cm`, `NCCL_IB_HCA`, `GPUSTACK_RDMA_DEVICES`, and `/usr/local/Ascend/driver`, but mounts no user-space `hrn5` verbs provider libraries. Delegating via `ASCEND_RDMA_DEVICES` is fragile because `ascend-docker-runtime` fails container creation when any listed HCA misses `rdma_devices.conf` (for example `mlx5_*`), ignores `ASCEND_RDMA_DEVICES` in CDI mode, and does not run for Pods without `runtimeClassName: ascend` (such as `KVCacheBackend`).
     - [pkg/deviceplugin/rdma_endpoint.go](../pkg/deviceplugin/rdma_endpoint.go) keys whole-function RDMA tokens on `iface.Name` (`ens0f0:ens0f0:0000`, using the `:` delimiter from [pkg/deviceplugin/resource.go](../pkg/deviceplugin/resource.go)), while [pkg/deviceplugin/rdma_selection.go](../pkg/deviceplugin/rdma_selection.go) synthesizes netdev-free HCAs under `dev.Name` (`hrn5_0:hrn5_0:0000`) and synthesizes netdev-free SR-IOV PFs using `dev.ParentPciBusID` (whose colons break `ParseResourceToken`). If a user pairs a bare Pod with external `ub-host-device-cni` and Multus (static NAD `"device": "ens0f0"` mode), moving `ens0f0` into the Pod netns removes `/sys/class/net/ens0f0` from the host and flips the advertised token ID from `ens0f0:ens0f0:0000` to `hrn5_0:hrn5_0:0000`, stranding kubelet checkpoints and permitting double-allocation of exclusive RDMA devices.

2. **Missing host PID namespace support for Ascend 950 `vLLM` CPU binding**:
   - In upstream `vllm-ascend` (`https://github.com/vllm-project/vllm-ascend`, commit `60c8f2848`, `vllm_ascend/cpu_binding.py` and `docs/source/developer_guide/Design_Documents/cpu_binding.md`), CPU binding is enabled by default from v0.18.0rc1 on ARM servers.
   - Only Ascend 950PR and 950DT (A5, `Family == "950"`) run `ps -Te` to locate and pin host `uvb_poll_window_thread` threads, which requires visibility into the host PID namespace (`spec.hostPID: true`). Ascend 910B (A2) and 910C (A3) do not require `hostPID`.
   - [gpustack/runtime#60](https://github.com/gpustack/runtime/pull/60) (referencing [gpustack/gpustack#7120](https://github.com/gpustack/gpustack/issues/7120)) introduced a tri-state `host_pid: bool | None` option that defaults to `true` on Ascend A5 workloads while allowing explicit `false` opt-out.
   - `gpustack-operator` currently never sets `Pod.Spec.HostPID` on any workload in `pkg/worker/`.

3. **Divergence from unified shared RDMA and `IPC_LOCK` injection ([gpustack/runtime#57](https://github.com/gpustack/runtime/pull/57))**:
   - [specs/2026-09-22-fabric-interface-count.md](2026-09-22-fabric-interface-count.md) routed RDMA interface counts above `1` to exclusive `device.gpustack.ai/rdma` only because `rdmaServer` lacked `GetPreferredAllocation` at that time.
   - `rdmaServer` ([pkg/deviceplugin/rdma_server.go](../pkg/deviceplugin/rdma_server.go)) now interleaves shared tokens in outer-round order and implements `GetPreferredAllocation` to spread multi-token `device.gpustack.ai/rdma.shared` requests across distinct HCAs first.
   - [gpustack/runtime#57](https://github.com/gpustack/runtime/pull/57) relies on `device.gpustack.ai/rdma.shared` for multi-HCA non-privileged containers together with `IPC_LOCK`.
   - Meanwhile, in `gpustack-operator`:
     - `ModelDeployment` and `KVCacheBackend` still switch `interface > 1` / `fabricInterfaceCount > 1` to exclusive `device.gpustack.ai/rdma`, preventing concurrent Pods from sharing HCAs on multi-NIC nodes.
     - `ModelDeployment` rejects `resources.interface > 0` on single-Pod `Server` roles (without `KVCache` or remote delivery) and on `command` take-over roles.
     - `Instance` ([api/worker/v1alpha1/instance.go](../api/worker/v1alpha1/instance.go)) has no RDMA interface request or `IPC_LOCK` / `SYS_RESOURCE` injection.
     - `PodWebhook` ([pkg/worker/webhooks/worker/pod.go](../pkg/worker/webhooks/worker/pod.go)) neither pins `rdma.shared` multi-HCA requests to nodes with enough HCAs nor adds `IPC_LOCK` / `SYS_RESOURCE` for non-privileged queued containers requesting `device.gpustack.ai/rdma*`.

### Goals

- **Target users**: cluster administrators operating Ascend A5 (`950PR`/`950DT`) and RDMA-equipped clusters, workload owners deploying `ModelDeployment`, `KVCacheBackend`, `Instance`, or Kueue-queued `Pod`s over shared RDMA, and users running external `ub-host-device-cni` + Multus in static NAD mode on bare `Pod`s.
- Keep on-die UB/URMA (`/dev/ummu`, `/dev/uburma`, `topology.fabric`) strictly separate from `device.gpustack.ai/rdma*`.
- Discover UB-bus Host RoCE DPU devices cleanly in [pkg/devicemanager/detector/rdma.go](../pkg/devicemanager/detector/rdma.go), anchor whole-function and SR-IOV VF RDMA token IDs on stable HCA names (`<hca>:<hca>:<index>`) deduplicated per HCA, and mount host user-space `hrn5` verbs provider libraries read-only via `pkg/utils/hostfs` at `Allocate` time when granted HCAs match UB RDMA DPU hardware.
- Add tri-state `hostPID *bool` on `ModelDeploymentRole` (auto-defaulting to `true` when `AcceleratorType.Status.Detail.Manufacturer == "ascend" && Family == "950" && Engine == "vLLM"`, overridable with `true` or `false`, mutable on update with effective `hostPID` binding-hash tracking and `modelDeploymentRenderVersion` bumped to `8`).
- Unify RDMA multi-interface grants in `ModelDeployment` and `KVCacheBackend` onto `device.gpustack.ai/rdma.shared`, add `feature.gpustack.ai/rdma.count` node labeling (unioning netdev-backed and netdev-free HCAs) plus count-pinning in `PodWebhook`, `KVCacheBackend`, and CPU-only `ModelDeployment`, allow `resources.interface > 0` on `ModelDeployment` single-Pod `Server` and `command` take-over roles without accidentally activating Ascend Host RoCE KV synthesis, add `resources.interface` to `Instance`, and auto-inject `IPC_LOCK` and `SYS_RESOURCE` in `PodWebhook` for non-privileged queued containers requesting `device.gpustack.ai/rdma*`.
- Update operator documentation and reference pages to match the new contracts.

### Non-Goals

- Modeling on-die Ascend UB/URMA interconnect (`/dev/ummu`, `/dev/uburma`, DCMI EIDs) as `device.gpustack.ai/rdma*`.
- Bundling, deploying, or invoking `ub-host-device-cni`, Multus CNI, or `NetworkAttachmentDefinition` objects inside `gpustack-operator`, or supporting Multus dynamic `capabilities.deviceID: true` mode.
- Widening `PodWebhook`'s `objectSelector` beyond Kueue-queued Pods (`kueue.x-k8s.io/queue-name`) to cluster-wide bare Pods.
- Exposing custom Pod `annotations` or custom `capabilities` passthrough on `ModelDeployment` or `Instance` CRDs.
- Adding `hostPID` to `Instance` (whose Pods use `ShareProcessNamespace: true` for the `sshd` sidecar, which Kubernetes forbids combining with `hostPID: true`).
- Preserving legacy pre-change RDMA token IDs (`<netdev>:<netdev>:<index>`) or exclusive-at-`>1` `FabricDeviceResource` behavior (confirmed unused in production; no live-upgrade compatibility shim is required).
- Injecting `ASCEND_RDMA_DEVICES` to delegate RDMA mounting to `ascend-docker-runtime`.
- Querying DCMI `GetTopoInfoByDeviceIDAndNicName` for UB NPU-NIC bus distance (UB devices without PCI coordinates continue to report `UNK` in `BusDistance` and rely on sysfs `numa_node` for kubelet `TopologyManager` hints).

## Proposal

Handle UB-bus Host RoCE DPUs as first-class Linux verbs devices under `device.gpustack.ai/rdma*` without adding CNI coupling, expose hardware-aware `hostPID` on `ModelDeploymentRole` for Ascend A5 `vLLM`, and unify shared RDMA allocation, `rdma.count` placement pinning, and `IPC_LOCK` / `SYS_RESOURCE` capability injection across `ModelDeployment`, `KVCacheBackend`, `Instance`, and Kueue-queued `Pod`s.

### User Stories

#### Story 1
As a cluster administrator operating Ascend A5 hosts with UB-bus Host RoCE DPU NICs (such as `hrn5_*`), I want `device-manager` to discover those NICs under `device.gpustack.ai/rdma*` with stable HCA-keyed token IDs and mount the required host user-space verbs libraries read-only during `Allocate`, so that containers use Host RoCE without deploying `k8s-rdma-shared-dev-plugin` and bare Pods using external `ub-host-device-cni` in static NAD mode never suffer token ID flips.

#### Story 2
As a user deploying `vLLM` `ModelDeployment` workloads on Ascend 950PR/950DT (A5), I want the operator to enable `spec.hostPID: true` automatically while letting me explicitly set `hostPID: false` in restricted namespaces (or `hostPID: true` on custom roles), so that `vllm-ascend` CPU binding pins host `uvb_poll_window_thread` threads out of the box without affecting Ascend A2/A3, SGLang, or non-Ascend pools.

#### Story 3
As a user running RDMA-backed workloads across `ModelDeployment`, `KVCacheBackend`, `Instance`, and Kueue-queued `Pod`s, I want multi-interface RDMA requests to use `device.gpustack.ai/rdma.shared` with node HCA-count placement guarantees and automatic `IPC_LOCK` / `SYS_RESOURCE` injection for non-privileged containers, so that concurrent workloads share host HCAs safely and match `gpustack/runtime#57`.

### Core Features & Acceptance Criteria

1. **UB-Bus RDMA Discovery and HCA-Keyed Stable Token Identity**:
   - In [pkg/devicemanager/detector/rdma.go](../pkg/devicemanager/detector/rdma.go), update `readRDMAParent` to determine the parent bus via `busFromSubsystem` (falling back to `classifyBus`, matching [pkg/devicemanager/detector/network.go](../pkg/devicemanager/detector/network.go)) while still checking `!virtual` from `classifyBus(resolved)` so `/sys/devices/virtual` never populates `AllocationUnit`.
     - When the resolved parent is non-virtual on `pci`, keep `PciBusID = filepath.Base(rel)` and `AllocationUnit = dev.PciBusID`.
     - When the resolved parent is non-virtual on `ub`, leave `PciBusID` empty and set `AllocationUnit = filepath.Base(rel)` (the UB bus device ID, e.g., `"00015"`).
     - Update [pkg/device/rdma.go](../pkg/device/rdma.go) doc comments for `AllocationUnit`.
   - In [pkg/deviceplugin/rdma_endpoint.go](../pkg/deviceplugin/rdma_endpoint.go), [pkg/deviceplugin/rdma_selection.go](../pkg/deviceplugin/rdma_selection.go), [pkg/deviceplugin/rdma_server.go](../pkg/deviceplugin/rdma_server.go), and [pkg/deviceplugin/rdma_allocate.go](../pkg/deviceplugin/rdma_allocate.go):
     - Key whole-function (`Exclusive` and `Shared`) RDMA endpoints on `iface.RDMADevice` (`Resource{Group: iface.RDMADevice, Device: iface.RDMADevice}`, producing colon-delimited token IDs such as `hrn5_0:hrn5_0:0000` and `mlx5_0:mlx5_0:0000`).
     - Key `Partitioned` (SR-IOV VF) endpoints on `vf.RDMADevice` (`Resource{Group: vf.RDMADevice, Device: vf.RDMADevice}`), preventing both PF-netdev movement flips and colon-in-PCI-address `ParseResourceToken` failures when a PF has no host netdev.
     - Centralize per-HCA deduplication in one snapshot helper shared by `getListAndWatchResponse`, `eligibleRDMAEndpoints`, and `grantedEndpoint`, merging link health deterministically (`OK > Unverified/nil > Failed`) so multiple netdevs bound to one HCA produce one endpoint and moving a netdev out of the host netns (e.g., via external `ub-host-device-cni` static NAD mode) preserves the exact advertised token ID without flipping or double-allocating.
   - Keep on-die UB/URMA (`/dev/ummu`, `/dev/uburma`, `topology.fabric`) untouched and excluded from `device.gpustack.ai/rdma*`.

2. **Host-Root Read-Only User-Space Verbs Driver Injection for UB RDMA DPUs (`Scheme A`)**:
   - In [pkg/devicemanager/allocator/rdma/deviceplugin.go](../pkg/devicemanager/allocator/rdma/deviceplugin.go), open one shared `*hostfs.ReadOnlyHostFS` from `opts.HostRoot` using `hostfs.OpenHostRoot`, pass it into each `rdmaServer`, and close it in `aggregated.Stop()` **after** `in.lifecycle.Stop()` finishes so no in-flight `Allocate` RPC races with close. Keep allocation functional when `HostRoot` is empty or unavailable (`deviceManager.hostRootMount.enabled: false`).
   - In [pkg/deviceplugin/rdma_allocate.go](../pkg/deviceplugin/rdma_allocate.go) and a dedicated helper `pkg/deviceplugin/rdma_ub_driver.go`, after resolving granted HCAs and injecting `/dev/infiniband/uverbsN`, `/dev/infiniband/rdma_cm`, `NCCL_IB_HCA`, `GPUSTACK_RDMA_DEVICES`, and `/usr/local/Ascend/driver` (on Ascend nodes):
     - Inspect each granted HCA's parent hardware identity (`vendor`, `device`, and optional `class_code`) under `<rdmaSysfsRoot>/class/infiniband/<hca>/device/` using `resolveInside`, normalizing hex values numerically (trim whitespace, optional `0x`, case-insensitive).
     - Match granted HCAs against host RDMA driver configuration read via `ReadOnlyHostFS` (`/usr/local/Ascend/Ascend-Docker-Runtime/rdma_devices.conf` or `/etc/ascend-docker-runtime.d/rdma_devices.conf`, and its referenced `<collection>.list` files, enforcing regular non-symlink config files via `ReadRegularFile` and strict path containment with no wildcards or `..`).
     - When host `rdma_devices.conf` is absent, unreadable, or defines no matching rule for `(vendor, device)`, fall back per device to the built-in Huawei UB RDMA DPU rule (`vendor == 0xcc08`, `device == 0x8200`) mapping to the standard `hrn5` provider paths (`/etc/libibverbs.d/hrn5.driver`, `/usr/lib64/libibverbs/libhrn5-rdmav34.so`, `/usr/lib64/libhrn5-rdmav34.so`, `/usr/lib64/libhrn5.so`, `/usr/lib64/libhrn5.so.1`, `/usr/lib64/libibv_extend.so`, `/usr/lib64/libibv_extend.so.4`, `/usr/lib64/libibv_extend.so.4.2.0`, `/usr/lib64/libc_sec.so`). Host config rules win whenever they match.
     - Enforce that every candidate target path is absolute and canonical (no `..`, no wildcards, within allowed driver prefixes `/lib/`, `/lib64/`, `/usr/lib/`, `/usr/lib64/`, `/usr/local/lib/`, `/usr/local/lib64/`, `/etc/libibverbs.d/`, `/usr/local/Ascend/`, `/etc/ascend-docker-runtime.d/`) and resolves via `hostFS.StatResolved` (following symlinks such as `libhrn5.so -> libhrn5.so.1` strictly inside the host root and allowed prefixes) to a regular file, then append a deduplicated read-only `&deviceplugin.Mount{HostPath: p, ContainerPath: p, ReadOnly: true}` (never overwriting or duplicating an existing mount path).
     - Skip absent host paths and absent `hostFS` with a diagnostic log without failing allocation; emit zero `hrn5` mounts when granted HCAs do not match (such as Mellanox `mlx5_*`).
     - Never set `ASCEND_RDMA_DEVICES` in `ContainerAllocateResponse.Envs`.

3. **Tri-State `hostPID` Support on `ModelDeploymentRole` (Aligned with `gpustack/runtime#60`)**:
   - Add optional `HostPID *bool` (`json:"hostPID,omitempty" protobuf:"varint,26,opt,name=hostPID"`) to `ModelDeploymentRole` in [api/worker/v1alpha1/model_deployment.go](../api/worker/v1alpha1/model_deployment.go) (with OpenAPI-safe doc comments passing `hack/check/api-descriptions.sh`) and regenerate API artifacts (`make generate`).
   - Effective `hostPID` resolution in [pkg/worker/controllers/worker/model_deployment_render.go](../pkg/worker/controllers/worker/model_deployment_render.go):
     - If `role.HostPID != nil`, set `pod.Spec.HostPID = *role.HostPID`.
     - If `role.HostPID == nil`, set `pod.Spec.HostPID = true` if and only if `len(role.Command) == 0`, `in.AcceleratorType != nil`, `strings.EqualFold(strings.TrimSpace(in.AcceleratorType.Status.Detail.Manufacturer), nodefeature.ManufacturerAscend)`, `strings.TrimSpace(in.AcceleratorType.Status.Detail.Family) == nodefeature.AcceleratorFamilyAscend950`, and `md.Spec.Engine.Name == workercore.ModelDeploymentEngineVLLM`; otherwise leave `pod.Spec.HostPID = false`.
   - Admission and mutability in [pkg/worker/webhooks/worker/model_deployment.go](../pkg/worker/webhooks/worker/model_deployment.go):
     - Do not gate `hostPID` on `instance-privileged-allowed` (Kubernetes Pod Security Admission governs namespace boundaries, matching `gpustack/runtime#60`).
     - Allow `role.HostPID` edits on `ModelDeployment` updates; changing effective `hostPID` updates `pod-spec-hash` and triggers rolling replacement of that role's Pods.
   - Pod spec hash and render version:
     - Clear `canonicalRole.HostPID = nil` in `modelDeploymentSpecHashWithRouter` and hash `EffectiveHostPID bool` (`json:"effectiveHostPID,omitempty"`) in `modelDeploymentBindingHash`. This guarantees that no-op explicit overrides (`hostPID: false` on non-A5, `hostPID: true` on A5 `vLLM`) do not churn hashes, non-A5 / A2 / A3 / CPU-only / SGLang hashes remain unchanged, and Elastic-EP `--num-gpus=0` head Pods keep `HostPID: false` with stable hashes.
     - Bump `modelDeploymentRenderVersion` from `7` to `8` (per the render-version contract in [model_deployment_render.go](../pkg/worker/controllers/worker/model_deployment_render.go)), update `TestModelDeploymentPodSpecHash_CoversEverySpecField`, and refresh the four `atlas-950` golden-render fixtures.

4. **Shared Multi-Interface RDMA and `feature.gpustack.ai/rdma.count` Placement Pinning**:
   - In [pkg/nodefeature/rdma.go](../pkg/nodefeature/rdma.go):
     - Add `NodeRDMACountLabelKey = RDMAFeatureLabelPrefix + "count"` (`feature.gpustack.ai/rdma.count`).
     - Count distinct usable whole-function RDMA HCAs across the union of `interfaces` and `devices` (excluding SR-IOV-partitioned PFs and VFs, `Owner == External` devices, and `Failed` links; deduplicated by HCA name) so netdev-free IB HCAs and HCAs whose netdev moved into a Pod netns via `ub-host-device-cni` are counted accurately. Publish `feature.gpustack.ai/rdma.count=<N>` when `N > 0` (omitting at `0` so `removeUnreported` cleans stale labels).
   - In [pkg/worker/kvcache/mooncake/member_workload.go](../pkg/worker/kvcache/mooncake/member_workload.go):
     - Update `FabricDeviceResource("rdma", width)` to return `device.gpustack.ai/rdma.shared` for every positive `width` (`width >= 1`), instead of switching `width > 1` to exclusive `device.gpustack.ai/rdma`.
     - Keep EFA (`vpc.amazonaws.com/efa`) unchanged.
     - In `RenderMemberDaemonSet`, when `FabricDeviceResource` renders `device.gpustack.ai/rdma.shared` with `interfaceCount >= 2`, directly inject `feature.gpustack.ai/rdma.count > interfaceCount-1` into the DaemonSet Pod template's required `NodeAffinity` (since `KVCacheBackend` DaemonSet Pods carry no `kueue.x-k8s.io/queue-name` label and bypass `PodWebhook`).
   - In [pkg/worker/controllers/worker/model_deployment_fabric.go](../pkg/worker/controllers/worker/model_deployment_fabric.go), [pkg/worker/controllers/worker/model_deployment.go](../pkg/worker/controllers/worker/model_deployment.go), [pkg/worker/controllers/worker/model_deployment_render.go](../pkg/worker/controllers/worker/model_deployment_render.go), and [pkg/worker/webhooks/worker/model_deployment.go](../pkg/worker/webhooks/worker/model_deployment.go):
     - Keep `modelDeploymentAscendKVDirectProtocol` scoped strictly to KV/collective Host RoCE (`KVCache`, symmetric P/D, multi-Pod `Server`) so single-Pod Ascend A5 `Server` and `command` take-over roles never accidentally flip `ascendHostRoCE` or emit `/etc/hixlep`.
     - Allow `roles[].resources.interface > 0` on `ModelDeployment` single-Pod `Server` roles (any engine, accelerated or CPU-only) and `command` take-over roles (accelerated or CPU-only), resolving `"rdma"` — or `"efa"` on non-Ascend when `awsEFAEnabled` — to grant `device.gpustack.ai/rdma.shared` + `IPC_LOCK` + `SYS_RESOURCE`.
     - Always look up `AcceleratorType` in `validateModelDeploymentInterfaceRequests` whenever `role.AcceleratorType != ""` (including custom-engine take-over roles) so Ascend take-over roles never fall into `"efa"` when `awsEFAEnabled` is true, and keep `modelDeploymentDirectLegProbe` / `modelDeploymentRoleInterfaceInputsChanged` in lockstep.
     - For CPU-only `ModelDeployment` roles (which carry no `kueue.x-k8s.io/queue-name` label) requesting `device.gpustack.ai/rdma.shared >= 2`, inject `feature.gpustack.ai/rdma.count > N-1` directly during Pod template rendering.
     - Preserve Ascend A5 P/D symmetric-pair enforcement (`ModelDeploymentAscendA5AsymmetricPair`), `RoleEncode` exclusions, and `SGLang` `/etc/hixlep` exclusions; take-over `command` roles remain `unmanaged: true` with no operator CLI/env or `/etc/hixlep` synthesis.

5. **`Instance` RDMA Interface Request and Capability Injection**:
   - Add optional `Interface *resource.Quantity` (`json:"interface,omitempty" protobuf:"bytes,8,opt,name=interface"`) to `InstanceResources` in [api/worker/v1alpha1/instance.go](../api/worker/v1alpha1/instance.go) (with OpenAPI-safe doc comments) and regenerate API artifacts (`make generate`).
   - Validate `Instance.Spec.Resources.Interface` in [pkg/worker/webhooks/worker/instance.go](../pkg/worker/webhooks/worker/instance.go):
     - When set, must be a non-negative whole integer (`>= 0`, where `0` requests no RDMA interfaces — matching `ModelDeploymentRoleResources.Interface` validation).
     - Validate unconditionally on `ValidateCreate` (even when `inst.Spec.Stop == true`) and on `starting` in `ValidateUpdate`; keep it subject to `Instance.Spec.Resources` mutability (immutable while running, editable while stopped).
     - Allow on both accelerated and CPU-only (`!instType.Spec.Acceleratable`) `InstanceType`s.
   - Render in [pkg/worker/controllers/worker/instance.go](../pkg/worker/controllers/worker/instance.go):
     - When `inst.Spec.Resources != nil && inst.Spec.Resources.Interface != nil && inst.Spec.Resources.Interface.Sign() > 0`:
       - Add `device.gpustack.ai/rdma.shared: <Interface>` to the `main` container's `Resources.Requests` and `Resources.Limits`.
       - When `!inst.Spec.Privileged`, add `Capabilities.Add: ["IPC_LOCK", "SYS_RESOURCE"]` on the `main` container while preserving `RunAsUser: 0`.
       - Never add RDMA requests or capabilities to the `sshd` sidecar.

6. **`PodWebhook` Unified RDMA Capability Injection and Multi-HCA Count Pinning**:
   - In [pkg/worker/webhooks/worker/pod.go](../pkg/worker/webhooks/worker/pod.go) (`PodWebhook.Default`, scoped to Kueue-queued Pods matching `kueue.x-k8s.io/queue-name`):
     - **Capability injection**: For every init container, native sidecar, and app container that requests a positive quantity (`q.Sign() > 0` in `Requests` or `Limits`) of any of the exact three keys returned by `nodefeature.GetRDMAResourceName` (`device.gpustack.ai/rdma`, `device.gpustack.ai/rdma.shared`, `device.gpustack.ai/rdma.partitioned`) and is not `Privileged == true`:
       - Normalize existing `Capabilities.Drop` and `Capabilities.Add` (case-insensitive, stripping optional `CAP_` prefix, including `CAP_ALL` / `all`).
       - If `"ALL"` is not in `Drop`, append `"IPC_LOCK"` (unless already in `Add` or `Drop`) and `"SYS_RESOURCE"` (unless already in `Add` or `Drop`) to `SecurityContext.Capabilities.Add`, preserving existing `Privileged` and `AllowPrivilegeEscalation` values.
     - **Shared RDMA HCA-count pinning**: Mirror `pinSharedCardCount` without calling `frontingPool` (so CPU-only queues work with zero extra API reads): compute the maximum positive `device.gpustack.ai/rdma.shared` quantity across all containers (`containerResource`, covering Requests and Limits). When that maximum `N >= 2`, inject a required `NodeAffinity` expression `feature.gpustack.ai/rdma.count > N-1` into every `NodeSelectorTerm` (creating one if empty, deduplicating if already present).

7. **Documentation and Index Updates**:
   - Update [docs/reference/rdma-network-topology.md](../docs/reference/rdma-network-topology.md), [docs/modules/rdma/operations.md](../docs/modules/rdma/operations.md), [docs/reference/ascend-a5-matrix.md](../docs/reference/ascend-a5-matrix.md), [docs/modules/model-deployment/configuration.md](../docs/modules/model-deployment/configuration.md), and [docs/modules/instances/configuration.md](../docs/modules/instances/configuration.md) (and [docs/README.md](../docs/README.md) if routing changes) to document:
     - UB-bus RDMA DPU discovery, colon-delimited HCA-keyed token IDs (`<hca>:<hca>:<index>`), read-only host verbs driver injection, and the external `ub-host-device-cni` static-NAD compatibility boundary (including `hostNetwork` vs `ib_core.netns_mode`).
     - `ModelDeploymentRole.hostPID` tri-state semantics, Ascend A5 `vLLM` default, and Pod Security Standards impact.
     - Shared multi-interface RDMA (`device.gpustack.ai/rdma.shared`), `feature.gpustack.ai/rdma.count` pinning (including the Kueue `ResourceFlavor` vs `kube-scheduler` boundary and `PodWebhook` queue-label scope), `Instance` `resources.interface`, and `PodWebhook` automatic `IPC_LOCK` + `SYS_RESOURCE` injection.

### Notes / Constraints / Caveats

- **Two distinct UB planes**: Never conflate on-die UB/URMA (`topology.fabric`, `/dev/ummu`, `/dev/uburma`) with UB-bus Host RoCE DPU NICs (`/sys/bus/ub/devices`, `/sys/class/infiniband/hrn5_*`). Only the latter enters `/sys/class/infiniband` and `device.gpustack.ai/rdma*`.
- **Host network vs container netns (`ub-host-device-cni` boundary)**:
  - Without CNI netdev passthrough, non-`hostNetwork` Pods can only use RoCE via out-of-band QP exchange over `libibverbs` when the kernel keeps `ib_core.netns_mode=1` (shared mode). Workloads that rely on `rdma_cm` address resolution or container-visible `ens*` IP addresses require either `hostNetwork: true` or external `ub-host-device-cni` + Multus.
  - External `ub-host-device-cni` + Multus in static NAD mode (`"device": "ens0f0"`) works on bare Pods without operator CNI code once whole-function tokens are HCA-keyed (`hrn5_0:hrn5_0:0000`). Dynamic Multus `capabilities.deviceID: true` mode remains unsupported because `ub-host-device-cni` expects a raw UB bus ID (such as `00015`).
- **`PodWebhook` scope vs non-Kueue workloads**: `PodWebhook` selects only Pods carrying `kueue.x-k8s.io/queue-name`. `KVCacheBackend` DaemonSet Pods and CPU-only `ModelDeployment` Pods therefore render their own `feature.gpustack.ai/rdma.count > N-1` `NodeAffinity` (and already render `IPC_LOCK`/`SYS_RESOURCE`), while bare non-queued Pods manage their own capabilities and affinity.
- **`rdma.count` vs Kueue `ResourceFlavor` and `DevicesRDMASelectionPolicy`**:
  - `feature.gpustack.ai/rdma.count` reflects usable whole-function RDMA HCAs published by the detector pass (union of `interfaces` and `devices`). If a `DevicesRDMASelectionPolicy` later excludes HCAs on a node, `rdmaServer` marks excluded tokens `Unhealthy` as before.
  - RDMA labels are intentionally omitted from `ResourceFlavor.Spec.NodeLabels` (Kueue caps `NodeLabels` at 8 keys). `feature.gpustack.ai/rdma.count` is therefore enforced by `kube-scheduler` (and DaemonSet scheduling), not Kueue flavor assignment: on a pool mixing 1-HCA and 4-HCA nodes under one GPU flavor, Kueue may admit a Workload while only 1-HCA nodes have free GPUs, leaving the Pod `Pending` in `kube-scheduler` until a 4-HCA node opens up.
- **Kubernetes `RLIMIT_MEMLOCK` vs Docker/Podman `ulimits`**: Unlike Docker/Podman in [gpustack/runtime#57](https://github.com/gpustack/runtime/pull/57), Kubernetes `PodSpec` has no `ulimits` field. Injecting `SYS_RESOURCE` alongside `IPC_LOCK` lets non-privileged containers raise `RLIMIT_MEMLOCK` above containerd's default 64 KiB cap, matching existing `ModelDeployment` and `KVCacheBackend` behavior.
- **Pod Security Standards**: Enabling `hostPID: true` (including the Ascend A5 `vLLM` default) or adding `IPC_LOCK` / `SYS_RESOURCE` fails admission in namespaces enforcing Kubernetes `baseline` or `restricted` Pod Security Standards. Users in those namespaces can set `hostPID: false` explicitly on `ModelDeploymentRole`.
- **No legacy upgrade compatibility required**: Because these Ascend A5 / multi-interface RDMA paths have no active production consumers yet, HCA-keyed RDMA token IDs and unified `device.gpustack.ai/rdma.shared` grants do not carry legacy dual-format shims.

### Boundaries

- **Always:**
  - Keep on-die UB/URMA out of `device.gpustack.ai/rdma*`.
  - Keep `hostfs.ReadOnlyHostFS` strictly read-only, close it after `lifecycle.Stop()`, and never fail RDMA `Allocate` when optional host `hrn5` libraries or `/host` are absent.
  - Keep `hostPID` auto-derivation scoped strictly to `Manufacturer == "ascend" && Family == "950" && Engine == "vLLM"` when `role.HostPID == nil`.
  - Respect explicit `Capabilities.Drop` (`IPC_LOCK`, `SYS_RESOURCE`, or `ALL`) and `Privileged == true` in `PodWebhook`.
  - Run `make lint`, regenerate API artifacts after linting if API/webhook sources changed (`make generate` via the `$HOME/.gpustack-gen/gpustack.ai/gpustack` worktree recipe), and run `make lint docs`.
- **Ask first:**
  - Adding any CNI plugin, Multus integration, or Pod annotation passthrough to `ModelDeployment` or `Instance`.
  - Widening `PodWebhook`'s `objectSelector` beyond `kueue.x-k8s.io/queue-name`.
  - Adding `hostPID` to `Instance` or changing `Instance`'s `ShareProcessNamespace: true` contract.
  - Changing `device-manager` DaemonSet mounts beyond the existing read-only `/host` mount.
- **Never:**
  - Emit `ASCEND_RDMA_DEVICES` from `rdma_allocate.go`.
  - Inject `hrn5` user-space libraries for non-matching HCAs (such as `mlx5_*`).
  - Set both `HostPID: true` and `ShareProcessNamespace: true` on any Pod.
  - Reference off-repo local filesystem paths in committed specs, code comments, or docs.

### Risks and Mitigations

- **Host `rdma_driver.list` symlinks (e.g. `libhrn5.so -> libhrn5.so.1`) rejected by strict non-symlink `Lstat`, or malformed config pointing at `/dev`/`/proc`/`/sys` or directories** → Read `rdma_devices.conf` and `<collection>.list` with `ReadRegularFile` (strict non-symlink), reject non-canonical paths / wildcards / `/dev`, `/proc`, `/sys`, validate each target via `hostFS.Stat` (resolving symlinks inside `/host`) as a regular file, and mount native paths read-only.
- **Concurrent `Allocate` racing with `hostFS.Close()` during `device-manager` shutdown** → Open one shared `*hostfs.ReadOnlyHostFS` in `allocator/rdma` `aggregated` and close it in `aggregated.Stop()` strictly after `lifecycle.Stop()` returns.
- **Ascend A5 `vLLM` Pods rejected in `baseline`/`restricted` PSS namespaces when `hostPID` defaults to `true`** → Expose tri-state `hostPID *bool` on `ModelDeploymentRole` so users can set `hostPID: false`, and document the PSS behavior clearly.
- **Multi-interface `device.gpustack.ai/rdma.shared: N` Pods landing on nodes with fewer than `N` HCAs and deduplicating silently (including non-Kueue `KVCacheBackend` DaemonSets and CPU-only `ModelDeployment`s)** → Publish `feature.gpustack.ai/rdma.count` across `interfaces ∪ devices`, pin `feature.gpustack.ai/rdma.count > N-1` in `PodWebhook.Default` for queued Pods, and render the same affinity directly in `RenderMemberDaemonSet` and CPU-only `ModelDeployment` templates.
- **Rollout lag before `device-manager` publishes `feature.gpustack.ai/rdma.count`** → Upgrade `device-manager` before scheduling `rdma.shared >= 2` Pods so NFD populates `feature.gpustack.ai/rdma.count` on nodes first; document the ordering in RDMA operations docs.
- **`PodWebhook` breaking Pods that deliberately drop capabilities** → Inspect `Capabilities.Drop` (normalized for case and `CAP_` prefix, including `ALL`/`CAP_ALL`) before adding `IPC_LOCK` or `SYS_RESOURCE`, skipping any dropped capability or `ALL`.
- **Two netdevs sharing one HCA producing duplicate endpoints, or SR-IOV PF netdev removal emitting colon-bearing PCI IDs** → Key both whole-function and VF endpoints on `RDMADevice` (`<hca>:<hca>:<index>`) and centralize deduplication in one snapshot helper with deterministic link-health precedence (`OK > Unverified/nil > Failed`).

## Design Details

### Commands

- **Environment**: local macOS `arm64` workspace (`go1.27.3`, verified by read-only smoke test `CGO_ENABLED=1 go test -race -count=1 ./pkg/nodefeature/...`). Do **not** set `GODEBUG=gotypesalias=0` (removed in Go 1.27).
- **API code generation in a git worktree**: `gen/api/main.go` requires the real working directory path to end in `/gpustack.ai/gpustack`. When working from a git worktree, run `make generate` from a throwaway worktree at `$HOME/.gpustack-gen/gpustack.ai/gpustack` against the worktree's commit SHA (per the `gpustack-operator-generate` skill) and copy regenerated files back. Because `make lint` rewrites Go imports/formatting, re-run `make generate` after `make lint` whenever `api/` or `pkg/*/webhooks/` changed.

Run from the repository root:

```bash
# Targeted package unit tests with race detector
CGO_ENABLED=1 go test -race ./pkg/devicemanager/detector/... ./pkg/devicemanager/allocator/rdma/... ./pkg/devicemanager/allocator/mock/... ./pkg/deviceplugin/... ./pkg/nodefeature/...
CGO_ENABLED=1 go test -race ./pkg/worker/kvcache/mooncake/... ./pkg/worker/controllers/worker/... ./pkg/worker/webhooks/worker/...
CGO_ENABLED=1 go test -race ./api/...

# API description lint, Go lint, and docs/spec lint
bash hack/check/api-descriptions.sh
make lint
make lint docs
```

### Project Structure

| Area | Responsibility |
| --- | --- |
| `pkg/devicemanager/detector/rdma.go`, `pkg/device/rdma.go` | Recognize `ub` bus via `busFromSubsystem` with `!virtual` guard and populate `AllocationUnit` for UB-bus verbs devices. |
| `pkg/deviceplugin/rdma_endpoint.go`, `rdma_selection.go`, `rdma_server.go`, `rdma_allocate.go` | Key whole-function and SR-IOV VF endpoints stably on `RDMADevice` (`<hca>:<hca>:<index>`), centralize per-HCA deduplication, and preserve stable token IDs when a netdev leaves the host netns. |
| `pkg/devicemanager/allocator/rdma/deviceplugin.go`, `pkg/deviceplugin/rdma_ub_driver.go`, `rdma_allocate.go` | Open one shared `ReadOnlyHostFS` (closed after `lifecycle.Stop()`), parse host `rdma_devices.conf` / `<collection>.list` with per-device `0xcc08:0x8200` fallback, and mount verified canonical regular-file `hrn5` libraries read-only. |
| `pkg/nodefeature/rdma.go` | Define and compute `feature.gpustack.ai/rdma.count` across the union of `interfaces` and `devices`. |
| `api/worker/v1alpha1/model_deployment.go`, `api/worker/v1alpha1/instance.go` (+ generated `api/` & `pkg/kubeclients/`) | Add `ModelDeploymentRole.HostPID *bool` (tag `26`) and `InstanceResources.Interface *resource.Quantity` (tag `8`); refresh stale `ModelDeploymentRoleResources.Interface` doc comment. |
| `pkg/worker/kvcache/mooncake/member_workload.go` | Map all positive RDMA widths in `FabricDeviceResource` to `device.gpustack.ai/rdma.shared` and render `feature.gpustack.ai/rdma.count > N-1` in `RenderMemberDaemonSet` when `width >= 2`. |
| `pkg/worker/controllers/worker/model_deployment_fabric.go`, `model_deployment.go`, `model_deployment_render.go`, `instance.go` | Resolve tri-state `hostPID` (defaulting `true` on A5 `vLLM`), hash `EffectiveHostPID` in `modelDeploymentBindingHash`, bump `modelDeploymentRenderVersion` to `8`, allow `resources.interface` on single-Pod `Server` / `command` take-over / CPU-only roles without flipping Host RoCE, and render `Instance` `resources.interface` (`rdma.shared` + `IPC_LOCK`/`SYS_RESOURCE` on `main` only). |
| `pkg/worker/webhooks/worker/model_deployment.go`, `instance.go`, `pod.go` | Validate `hostPID` and `Instance.Spec.Resources.Interface` (`>= 0` whole integer, even on stopped create), keep `ModelDeployment` interface rejudge/validation aligned, and add `PodWebhook` RDMA capability injection + `rdma.count` pinning. |
| `docs/reference/`, `docs/modules/` | Document UB RDMA DPU support, colon-delimited HCA-keyed IDs, external `ub-host-device-cni` boundary, Ascend A5 `hostPID`, shared multi-interface RDMA, `rdma.count` (and Kueue/`PodWebhook` scope), `Instance` RDMA, and `PodWebhook` injection. |

### Code Style

Follow repository Go conventions (`snake_case` filenames, explicit error handling, short plain comments without decorative symbols or Go-internal terms in API descriptions, and table-driven tests):

```go
// effectiveModelDeploymentHostPID resolves whether a role Pod joins the host PID namespace.
// An explicit role.HostPID wins; unset enables hostPID only for Ascend A5 (950) vLLM roles
// so vllm-ascend CPU binding can locate and pin host uvb_poll_window_thread threads.
func effectiveModelDeploymentHostPID(
	engine string,
	role *workercore.ModelDeploymentRole,
	accType *worker.AcceleratorType,
) bool {
	if role != nil && role.HostPID != nil {
		return *role.HostPID
	}
	if accType == nil || engine != workercore.ModelDeploymentEngineVLLM {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(accType.Status.Detail.Manufacturer), nodefeature.ManufacturerAscend) &&
		strings.TrimSpace(accType.Status.Detail.Family) == nodefeature.AcceleratorFamilyAscend950
}
```

### Implementation Plan

Four dependency waves with disjoint `Owns:` sets enable parallel execution in Wave 1 (`T1`, `T2`, `T4`, `T5`) and Wave 2 (`T3`, `T6`, `T7`, `T9`):

- [x] **T1 · UB-bus RDMA detector discovery**
      Blocked by: None
      Owns: `pkg/devicemanager/detector/rdma.go`, `pkg/devicemanager/detector/rdma_test.go`, `pkg/device/rdma.go`
      Acceptance: `readRDMAParent` resolves bus via `busFromSubsystem` (falling back to `classifyBus`) while enforcing `!virtual`; PCI parents keep `PciBusID` and `AllocationUnit`, UB parents leave `PciBusID` empty and set `AllocationUnit` to the UB bus device ID, virtual devices leave both empty; `pkg/device/rdma.go` documents UB `AllocationUnit`; table-driven unit tests cover PCI, UB, virtual, and `RDMASnapshotRevision` updates.
      Verify: `CGO_ENABLED=1 go test -race ./pkg/devicemanager/detector/... ./pkg/device/...`

- [x] **T2 · HCA-keyed RDMA token identity and deduplication**
      Blocked by: None
      Owns: `pkg/deviceplugin/rdma_endpoint.go`, `pkg/deviceplugin/rdma_endpoint_test.go`, `pkg/deviceplugin/rdma_selection.go`, `pkg/deviceplugin/rdma_selection_test.go`, `pkg/deviceplugin/rdma_selection_observer_test.go`, `pkg/deviceplugin/rdma_server.go`, `pkg/deviceplugin/rdma_server_test.go`, `pkg/deviceplugin/rdma_transition_listwatch_test.go`, `pkg/deviceplugin/rdma_transition_serving_test.go`, `pkg/deviceplugin/rdma_allocate.go`, `pkg/deviceplugin/rdma_allocate_test.go`, `pkg/devicemanager/allocator/mock/rdma_test.go`
      Gate: review
      Acceptance: Whole-function (`Exclusive`/`Shared`) and SR-IOV VF (`Partitioned`) endpoints key on `Resource{Group: rdmadev, Device: rdmadev}` producing `<hca>:<hca>:<index>` tokens; a single snapshot deduplication helper merges multi-netdev HCAs deterministically (`OK > Unverified/nil > Failed`); removing a netdev from `Devices.spec.interfaces` while the HCA remains in `inv.Devices` preserves the identical token ID across `ListAndWatch`, `GetPreferredAllocation`, and `Allocate`; netdev-free SR-IOV VFs round-trip `ParseResourceToken` cleanly; all RDMA plugin and mock allocator tests pass.
      Verify: `CGO_ENABLED=1 go test -race ./pkg/deviceplugin/... ./pkg/devicemanager/allocator/mock/...`

- [x] **T4 · `feature.gpustack.ai/rdma.count` node feature label**
      Blocked by: None
      Owns: `pkg/nodefeature/rdma.go`, `pkg/nodefeature/rdma_test.go`, `pkg/devicemanager/detector/node_feature_sync_test.go`
      Gate: review
      Acceptance: `NodeRDMACountLabelKey` (`feature.gpustack.ai/rdma.count`) counts distinct usable whole-function RDMA HCAs across the union of `interfaces` and `devices`, excluding SR-IOV-partitioned PFs/VFs, `External` devices, and `Failed` links; omitted when count is `0` and stale values are removed by `removeUnreported` under `RDMAFeatureLabelPrefix`.
      Verify: `CGO_ENABLED=1 go test -race ./pkg/nodefeature/... ./pkg/devicemanager/detector/...`

- [x] **T5 · API schema and codegen for `ModelDeploymentRole.HostPID` and `InstanceResources.Interface`**
      Blocked by: None
      Owns: `api/worker/v1alpha1/model_deployment.go`, `api/worker/v1alpha1/instance.go`, `api/**/zz_generated.*`, `api/**/generated.*`, `pkg/kubeclients/**`, `pkg/worker/webhooks/worker/zz_generated.webhooks.go`
      Gate: review
      Acceptance: `ModelDeploymentRole.HostPID *bool` (tag `26`) and `InstanceResources.Interface *resource.Quantity` (tag `8`) are added with OpenAPI-safe doc comments; stale `ModelDeploymentRoleResources.Interface` exclusive-at-`>1` comment is updated; `make generate` (via `$HOME/.gpustack-gen/gpustack.ai/gpustack` worktree recipe) regenerates deepcopy, CRD, conversion, protobuf, OpenAPI, and client artifacts cleanly; `hack/check/api-descriptions.sh` and `go test ./api/...` pass.
      Verify: `bash hack/check/api-descriptions.sh && CGO_ENABLED=1 go test -race ./api/...`

- [x] **T3 · UB RDMA DPU hostfs read-only driver injection**
      Blocked by: T2
      Owns: `pkg/devicemanager/allocator/rdma/**`, `pkg/deviceplugin/rdma_ub_driver.go`, `pkg/deviceplugin/rdma_ub_driver_test.go`, `pkg/deviceplugin/rdma_allocate.go`, `pkg/deviceplugin/rdma_allocate_test.go`, `pkg/deviceplugin/rdma_server.go`
      Gate: review
      Acceptance: `allocator/rdma` opens one shared `*hostfs.ReadOnlyHostFS` from `opts.HostRoot` and closes it in `aggregated.Stop()` strictly after `lifecycle.Stop()`; `rdma_ub_driver.go` reads HCA `vendor`/`device`/`class_code` via `resolveInside` with hex normalization, parses host `rdma_devices.conf` (under `/usr/local/Ascend/Ascend-Docker-Runtime` or `/etc/ascend-docker-runtime.d`) and `<collection>.list` via `ReadRegularFile`, falls back per `(vendor, device)` to built-in `0xcc08:0x8200` `hrn5` library paths, validates canonical regular-file targets (both lexical and symlink-resolved via `hostFS.StatResolved`, rejecting `/dev`, `/proc`, `/sys`, wildcards, and non-regular files), appends deduplicated read-only mounts, skips missing host paths or nil `hostFS` without failing `Allocate`, mounts zero `hrn5` files for non-matching HCAs (`mlx5_*`), and never sets `ASCEND_RDMA_DEVICES`.
      Verify: `CGO_ENABLED=1 go test -race ./pkg/devicemanager/allocator/rdma/... ./pkg/deviceplugin/...`

- [x] **T6 · `PodWebhook` unified RDMA capability injection and `rdma.count` pinning**
      Blocked by: T4
      Owns: `pkg/worker/webhooks/worker/pod.go`, `pkg/worker/webhooks/worker/pod_test.go`
      Gate: review
      Acceptance: `PodWebhook.Default` injects `IPC_LOCK` and `SYS_RESOURCE` on every non-privileged init container, native sidecar, and app container requesting a positive quantity (in Requests or Limits) of any exact `nodefeature.GetRDMAResourceName` key, respecting normalized `Capabilities.Drop` (`IPC_LOCK`, `SYS_RESOURCE`, `ALL`/`CAP_ALL`) and deduplicating existing `Add`; when max positive `device.gpustack.ai/rdma.shared` across containers is `N >= 2`, `pinSharedRDMACount` injects `feature.gpustack.ai/rdma.count > N-1` into every `NodeSelectorTerm` without calling `frontingPool`.
      Verify: `CGO_ENABLED=1 go test -race ./pkg/worker/webhooks/worker/...`

- [x] **T7 · Unified shared RDMA in `KVCacheBackend` and `ModelDeployment` interface relaxation**
      Blocked by: T4
      Owns: `pkg/worker/kvcache/mooncake/member_workload.go`, `pkg/worker/kvcache/mooncake/member_workload_test.go`, `pkg/worker/controllers/worker/kv_cache_backend_test.go`, `pkg/worker/controllers/worker/model_deployment_fabric.go`, `pkg/worker/controllers/worker/model_deployment.go`, `pkg/worker/controllers/worker/model_deployment_render.go`, `pkg/worker/controllers/worker/model_deployment_render_test.go`, `pkg/worker/controllers/worker/model_deployment_connector_test.go`, `pkg/worker/webhooks/worker/model_deployment.go`, `pkg/worker/webhooks/worker/model_deployment_test.go`
      Gate: review
      Acceptance: `FabricDeviceResource("rdma", width)` returns `device.gpustack.ai/rdma.shared` for all `width >= 1` while leaving EFA unchanged; `RenderMemberDaemonSet` and CPU-only `ModelDeployment` rendering inject `feature.gpustack.ai/rdma.count > N-1` when requesting `rdma.shared >= 2`; `ModelDeployment` allows `resources.interface > 0` on single-Pod `Server` (any engine, accelerated or CPU-only) and `command` take-over roles without flipping `modelDeploymentAscendHostRoCE` / `/etc/hixlep`, while preserving `RoleEncode` and Ascend A5 asymmetric P/D rejections; webhook lookup loads `AcceleratorType` whenever `role.AcceleratorType != ""` and keeps update rejudge logic in lockstep.
      Verify: `CGO_ENABLED=1 go test -race ./pkg/worker/kvcache/mooncake/... ./pkg/worker/controllers/worker/... ./pkg/worker/webhooks/worker/...`

- [x] **T9 · `Instance` `resources.interface` validation and rendering**
      Blocked by: T5
      Owns: `pkg/worker/controllers/worker/instance.go`, `pkg/worker/controllers/worker/instance_test.go`, `pkg/worker/webhooks/worker/instance.go`, `pkg/worker/webhooks/worker/instance_test.go`
      Gate: review
      Acceptance: `InstanceWebhook` validates `Spec.Resources.Interface` as a non-negative whole integer unconditionally on create (including `Stop: true`) and on start in `ValidateUpdate`, allows CPU-only `InstanceType`s, and keeps it immutable while running; `InstanceReconciler` renders `device.gpustack.ai/rdma.shared` (Requests & Limits) and non-privileged `IPC_LOCK` + `SYS_RESOURCE` on `main` only (preserving `RunAsUser: 0`, `ShareProcessNamespace: true`, `HostPID: false`) and leaves `sshd` untouched.
      Verify: `CGO_ENABLED=1 go test -race ./pkg/worker/controllers/worker/... ./pkg/worker/webhooks/worker/...`

- [x] **T8 · `ModelDeploymentRole.HostPID` rendering, binding hash, and render version bump**
      Blocked by: T5, T7
      Owns: `pkg/worker/controllers/worker/model_deployment_render.go`, `pkg/worker/controllers/worker/model_deployment_render_test.go`, `pkg/worker/controllers/worker/model_deployment_legacy_render_test.go`, `pkg/worker/controllers/worker/model_deployment_kernel_test.go`, `pkg/worker/controllers/worker/model_deployment_golden_yaml_test.go`, `pkg/worker/controllers/worker/testdata/golden-render/**`, `pkg/worker/webhooks/worker/model_deployment.go`, `pkg/worker/webhooks/worker/model_deployment_test.go`
      Gate: review
      Acceptance: `effectiveModelDeploymentHostPID` defaults `true` strictly for Ascend `950` `vLLM` when `role.HostPID == nil` and honors explicit `true`/`false` everywhere; `role.HostPID` is mutable on update and not gated on `instance-privileged-allowed`; `canonicalRole.HostPID` is cleared in `modelDeploymentSpecHashWithRouter` while `EffectiveHostPID` (`omitempty`) is hashed in `modelDeploymentBindingHash` (keeping non-A5 digests, no-op overrides, and Elastic-EP `--num-gpus=0` head Pods stable); `modelDeploymentRenderVersion` is bumped from `7` to `8`; `TestModelDeploymentPodSpecHash_CoversEverySpecField` and all golden fixtures pass.
      Verify: `CGO_ENABLED=1 go test -race ./pkg/worker/controllers/worker/... ./pkg/worker/webhooks/worker/...`

- [x] **T10 · Documentation updates and full post-lint verification**
      Blocked by: T1, T3, T6, T8, T9
      Owns: `docs/reference/rdma-network-topology.md`, `docs/modules/rdma/operations.md`, `docs/reference/ascend-a5-matrix.md`, `docs/modules/model-deployment/configuration.md`, `docs/modules/instances/configuration.md`, `docs/README.md`
      Acceptance: All five operator/reference guides document UB-bus RDMA DPU support, colon-delimited HCA-keyed token IDs, read-only host verbs driver injection, external `ub-host-device-cni` static-NAD boundary, `ModelDeploymentRole.hostPID` (default, opt-out, PSS), shared multi-interface RDMA, `feature.gpustack.ai/rdma.count` (including Kueue vs `kube-scheduler` and `PodWebhook` scope), `Instance` `resources.interface`, and `PodWebhook` capability injection; `make lint`, post-lint `make generate` parity check (if lint touched API/webhook sources), full affected package `-race` tests, and `make lint docs` all exit 0.
      Verify: `make lint && make lint docs && CGO_ENABLED=1 go test -race ./api/... ./pkg/device/... ./pkg/nodefeature/... ./pkg/devicemanager/detector/... ./pkg/devicemanager/allocator/rdma/... ./pkg/devicemanager/allocator/mock/... ./pkg/deviceplugin/... ./pkg/worker/kvcache/mooncake/... ./pkg/worker/controllers/worker/... ./pkg/worker/webhooks/worker/...`

### Test Plan
[x] I/we understand the owners of the involved components may require updates to existing tests to make this
code solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates
- Update existing RDMA token ID string assertions from `<netdev>:<netdev>:<index>` to `<hca>:<hca>:<index>` (and SR-IOV VF tokens to `<vf_hca>:<vf_hca>:<index>`) across `pkg/deviceplugin/rdma_endpoint_test.go`, `rdma_server_test.go`, `rdma_allocate_test.go`, `rdma_selection_observer_test.go`, `rdma_transition_listwatch_test.go`, `rdma_transition_serving_test.go`, and `pkg/devicemanager/allocator/mock/rdma_test.go`.
- Update multi-interface RDMA expectations from exclusive `device.gpustack.ai/rdma` to `device.gpustack.ai/rdma.shared` in `pkg/worker/kvcache/mooncake/member_workload_test.go`, `pkg/worker/controllers/worker/model_deployment_render_test.go`, `model_deployment_connector_test.go`, and `kv_cache_backend_test.go`.
- Update `TestModelDeploymentPodSpecHash_CoversEverySpecField`, `modelDeploymentRenderVersion` (`7` -> `8`) assertions (`model_deployment_legacy_render_test.go`, `model_deployment_kernel_test.go`, `model_deployment_render_test.go`), and the four `atlas-950` fixtures in `pkg/worker/controllers/worker/testdata/golden-render/`.

#### Unit tests
All unit tests run locally with `CGO_ENABLED=1 go test -race`:
- `pkg/devicemanager/detector`: `2026-12-14` - target `>= 85%` on modified `rdma.go` (PCI/UB/virtual `readRDMAParent`, `RDMASnapshotRevision` sensitivity, `node_feature_sync_test.go` stale `rdma.count` removal).
- `pkg/deviceplugin` & `pkg/devicemanager/allocator/rdma`: `2026-12-14` - target `>= 85%` on modified `rdma_*.go` (HCA-keyed whole-function & VF token IDs, multi-netdev deduplication with `OK > Unverified/nil > Failed`, netdev-removal stability across `ListAndWatch`/`GetPreferredAllocation`/`Allocate`, SR-IOV VF PCI-colon regression, host `rdma_devices.conf`/`.list` parsing with symlink/wildcard/escape rejection, `hostFS.Stat` symlink-to-regular-file resolution, per-device `0xcc08:0x8200` fallback, mixed `hrn5`+`mlx5` node isolation, missing `/host` graceful degradation, zero `ASCEND_RDMA_DEVICES`, race-free `Stop()`).
- `pkg/nodefeature`: `2026-12-14` - target `>= 90%` on `rdma.go` (`rdma.count` union of `interfaces` and `devices`, per-HCA dedup, excluding SR-IOV PFs/VFs, `External`, and `Failed`, omitted at `0`).
- `pkg/worker/kvcache/mooncake`: `2026-12-14` - target `>= 85%` on `member_workload.go` (`FabricDeviceResource("rdma", 1..N)` returning `rdma.shared`, EFA unchanged, `RenderMemberDaemonSet` injecting `feature.gpustack.ai/rdma.count > N-1` for `width >= 2`).
- `pkg/worker/controllers/worker`: `2026-12-14` - target `>= 80%` on modified `model_deployment_*.go` and `instance.go` (`effectiveModelDeploymentHostPID` full matrix, binding-hash stability for no-op overrides and Elastic-EP head Pod, single-Pod `Server` / `command` take-over / CPU-only `resources.interface` without accidental `AscendHostRoCE` or `/etc/hixlep`, `Instance` `main` `rdma.shared` + capabilities with `sshd` isolation).
- `pkg/worker/webhooks/worker`: `2026-12-14` - target `>= 85%` on modified `pod.go`, `model_deployment.go`, and `instance.go` (`PodWebhook` capability injection across init/sidecar/app containers, Requests vs Limits, `"0"`, `Privileged`, `Drop` normalization with `CAP_`/`ALL`, `pinSharedRDMACount` max-across-containers without `frontingPool`; `ModelDeployment` `hostPID` mutability & interface validation/rejudge parity; `Instance` `Interface` create/stopped-create/running-update/start validation including CPU-only `InstanceType`).

#### Integration tests
- `pkg/devicemanager/mock_integration_test.go`: verify end-to-end mock detector -> `NodeFeature` (`feature.gpustack.ai/rdma.count`) -> `rdmaServer` HCA-keyed token advertisement and `Allocate` response.
- Fake-client webhook + controller pipeline tests in `pkg/worker/controllers/worker` and `pkg/worker/webhooks/worker` exercising create -> mutate (`PodWebhook.Default`) -> validate -> reconcile for `ModelDeployment` (Ascend A5 `vLLM` `hostPID`, single-Pod `Server` / take-over `resources.interface`), `Instance` (`resources.interface`), and `KVCacheBackend` (`fabricInterfaceCount >= 2`).

#### e2e tests
- Kind + mock `device-manager` heterogeneous RDMA scheduling test (`gpustack-operator-e2e` / `gpustack-operator-e2e-chaos`): cluster with 1-HCA and 4-HCA mock nodes verifying queued `ModelDeployment`, `Instance`, and `Pod` requesting `device.gpustack.ai/rdma.shared: 2` schedule onto the 4-HCA node with two distinct HCAs in `GPUSTACK_RDMA_DEVICES`/`NCCL_IB_HCA`, allow concurrent Pods to share HCAs, and keep `KVCacheBackend` DaemonSet Pods with `fabricInterfaceCount: 2` off the 1-HCA node.
- Pod Security Standards boundary test in Kind: namespace enforcing `baseline`/`restricted` PSS rejects Ascend A5 `vLLM` `ModelDeployment` with unset `hostPID` at Pod creation and admits explicit `hostPID: false`.
- Physical hardware verification (out of CI scope; requires an Ascend Atlas A5 `950PR`/`950DT` host with HiNIC5 `hrn5_*` DPUs and `vllm-ascend >= v0.18.0rc1`): confirm read-only `hrn5` library mounts inside a non-`ascend-docker-runtime` container, `vllm-ascend` `uvb_poll_window_thread` CPU binding under default `hostPID: true`, and bare-Pod stability under external `ub-host-device-cni` static NAD mode.

## Alternatives

- **Delegate UB RDMA DPU mounting to `ascend-docker-runtime` via `ASCEND_RDMA_DEVICES`**: Rejected. `ascend-docker-runtime` fails container creation if any HCA in `ASCEND_RDMA_DEVICES` is absent from `rdma_devices.conf` (breaking mixed Mellanox/Huawei nodes), ignores the variable in CDI mode, and does not run for Pods without `runtimeClassName: ascend` (such as `KVCacheBackend`). Reading host config via `pkg/utils/hostfs` and mounting matched provider files read-only works uniformly across runtimes and Pod types.
- **Integrate `ub-host-device-cni` / Multus into `gpustack-operator`**: Rejected. `ub-host-device-cni` moves physical NICs out of the host netns (breaking `device.gpustack.ai/rdma.shared` sharing) and requires Multus, per-NIC `NetworkAttachmentDefinition` objects, `SYS_ADMIN`/`NET_ADMIN`, and manual in-container policy routing. Anchoring whole-function RDMA tokens on HCA names lets bare-Pod users run external `ub-host-device-cni` in static NAD mode without adding CNI coupling to the operator.
- **Widen `PodWebhook`'s `objectSelector` to intercept all Pods cluster-wide**: Rejected. Intercepting every Pod in the cluster widens webhook blast radius and latency to unrelated system workloads. Rendering `feature.gpustack.ai/rdma.count > N-1` directly in `KVCacheBackend` (`RenderMemberDaemonSet`) and CPU-only `ModelDeployment` templates closes the non-Kueue gap with zero cluster-wide webhook impact.
- **Opt-in-only `hostPID: false` default on Ascend A5 `vLLM`**: Rejected. Diverges from [gpustack/runtime#60](https://github.com/gpustack/runtime/pull/60) and leaves default `vllm-ascend` (`enable_cpu_binding=True`) silently unable to bind `uvb_poll_window_thread` unless every user manually sets `hostPID: true`. Tri-state `hostPID *bool` preserves out-of-the-box A5 behavior while keeping explicit `false` opt-out available for restricted PSS namespaces.
- **Keep `FabricDeviceResource` switching `interface > 1` to exclusive `device.gpustack.ai/rdma`**: Rejected. That workaround predated `rdmaServer.GetPreferredAllocation`, conflicts with [gpustack/runtime#57](https://github.com/gpustack/runtime/pull/57), and prevents concurrent multi-NIC Pods from sharing HCAs. Using `device.gpustack.ai/rdma.shared` plus `feature.gpustack.ai/rdma.count` pinning preserves distinct-HCA guarantees without sacrificing sharing density.
- **Add boolean `rdma: bool` instead of `resources.interface` on `Instance`**: Rejected. Unlike `gpustack/runtime`'s single-node deployer, `InstanceReconciler` renders Pods before scheduling and does not know the target node's HCA count. `InstanceResources.Interface` matches `ModelDeploymentRoleResources.Interface` and composes cleanly with `rdma.shared` and `rdma.count` pinning.

## Open Questions

None.
