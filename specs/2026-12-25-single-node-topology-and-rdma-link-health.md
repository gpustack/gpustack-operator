# Spec: Single-Node Accelerator Topology, Linux RDMA Link-Health Telemetry, Opt-In Controls, and RDMA Dashboard

Status: Building
Type: Feature

## Summary

Align `gpustack-operator` with [gpustack/runtime#72](https://github.com/gpustack/runtime/pull/72) (merge commit `7f3ed676`), [gpustack/gpustack#7593](https://github.com/gpustack/gpustack/pull/7593), and upstream Ascend UB Host RoCE conventions. This feature adds normalized single-node accelerator interconnect topology across all 11 manufacturers with real per-lane remote-endpoint resolution, accurate sysfs PCIe and DCMI V2 UB GPU/NPU-to-RDMA-NIC affinity matrices, read-only Linux RDMA physical port discovery plus 13 canonical link-health and throughput counters exported to Prometheus `/metrics`, a fourth per-module Grafana dashboard (`rdma-observability.json`) with alerting rules, and independent default-on opt-out controls (`--no-accelerator-metrics`, `--no-interface-metrics`, `--no-topology`) so clusters running external exporters or pure device-plugin allocation can disable telemetry collection completely. To avoid etcd write amplification and public `Devices` CRD bloat, RDMA counters export through `device-manager` `/metrics`, while single-node topology is served on demand via `device-manager` HTTPS, local CLI, and a read-only `worker.gpustack.ai/v1` `devices/<node>/topology` subresource.

## Motivation

Distributed inference workloads on Kubernetes frequently experience silent slowdowns or collective timeouts from partial intra-node interconnect failures (such as degraded NVLink/MTLink/ICNLink lanes) or physical InfiniBand/RoCE link degradation (link flaps, PCS symbol errors, and uncorrectable FEC blocks) while host CPU and accelerator metrics appear normal (ref [gpustack/gpustack#6964](https://github.com/gpustack/gpustack/issues/6964), [gpustack/gpustack#7593](https://github.com/gpustack/gpustack/pull/7593)).

On `main` (commit `950a1bf3e`), `gpustack-operator` already exports node-level `gpustack_accelerator_*`, `gpustack_accelerator_partition_*`, and `gpustack_instance_*` Prometheus metrics plus three per-module Grafana dashboards (`forger`, `devices`, `instances`) documented in [docs/operate/observability.md](../docs/operate/observability.md). Four gaps remain:

1. **No single-node accelerator interconnect topology or per-lane link health**: None of the 11 vendor detectors under [pkg/devicemanager/detector](../pkg/devicemanager/detector/) queries pairwise accelerator distances or per-lane link states. Most vendor bindings under [binding](../binding/) already generate the required low-level symbols (NVML, MTML, HGML remote-endpoint queries, AMDSMI/RSMI XGMI, DCMI topology, MXSML MetaXLink, CNDEV MLU-Link, and IXML topology), but none is wired into detection or normalization.
2. **No Linux RDMA link-health, FEC, PCS, or throughput counter telemetry and no RDMA Grafana dashboard**: [pkg/devicemanager/detector/rdma.go](../pkg/devicemanager/detector/rdma.go) reads port operational state, link layer, rate, and netdev bindings for scheduling and allocation, but never reads `hw_counters/`, `counters_ext/`, `counters/`, netdev byte/carrier statistics, or Generic Netlink `ethtool` FEC/PHY statistics. [pkg/devicemanager/exporter/collector.go](../pkg/devicemanager/exporter/collector.go) exports zero RDMA port health metrics, and Grafana ships no `rdma` module dashboard.
3. **Coarse GPU-to-NIC distance and missing Ascend A5 UB affinity**: [binding/helper.go](../binding/helper.go) (`ResolvePCITopology`) stops at the outermost PCI bridge (`pciRootId`), so [pkg/device/topology_distance.go](../pkg/device/topology_distance.go) (`BusDistance`) cannot separate `PHB` from `NODE`. On Ascend A5 (`950`) hosts connecting NPUs to UB-bus Host RoCE DPUs (`hrn5_*` on `/sys/bus/ub/devices`), upstream MindCluster ([Ascend/mind-cluster](https://gitcode.com/Ascend/mind-cluster), commit `a0986a0fc`) and CANN HIXL ([cann/hixl](https://gitcode.com/cann/hixl), commit `2dbd2828`) resolve NPU-to-NIC affinity via `dcmiv2_get_topo_info_by_device_id_and_nic_name` with DCMI V2 `TOPO_TYPE_UB = 8`, whereas [binding/dcmi/const.go](../binding/dcmi/const.go) currently defines V1 `TOPO_TYPE_BUTT = 8`.
4. **No opt-out controls to disable periodic telemetry collection**: `device-manager` unconditionally polls `MonitorAccelerator` (temperature, power, utilization, MIG GPM, per-process slices) and runs the kubelet `Instance` metrics poller on every monitor tick. Operators who already run DCGM Exporter, Mellanox/DPU exporters, or who only want pure accelerator and RDMA device allocation cannot disable periodic accelerator metrics, interface/RDMA counter collection, or topology probing independently.

### Goals

- **Target users**: Cluster operators, SREs diagnosing distributed inference slowdowns, administrators running pure device-plugin allocation or external exporters, and upstream GPUStack server/UI consumers inspecting per-node topology and RDMA link health.
- Provide normalized single-node accelerator interconnect topology (`self`, `fast`, `switch`, `host`, `cross_cpu`, `unknown` tiers; vendor fast-link labels; `crossCpuPairs`; `degradedPairs`; per-device identities and link counts) across all 11 supported manufacturers using real per-lane remote-endpoint queries where available and shared sysfs PCIe fallback elsewhere.
- Compute accurate GPU/NPU-to-RDMA-port affinity matrices without vendor CLI subprocesses: full sysfs PCIe resolution (`PIX`, `PXB`, `PHB`, `NODE`, `SYS`, `UNK`) for PCIe adapters and DCMI V2 `dcmiv2_get_topo_info_by_device_id_and_nic_name` (`UB` / `fast`) for Ascend A5 UB Host RoCE adapters.
- Collect read-only Linux RDMA physical port inventory and 13 canonical link-health and throughput counters for physical PCIe and UB-bus RDMA ports (excluding virtual/software RDMA and SR-IOV VFs), prioritizing 64-bit hardware counters and Generic Netlink `ethtool` over narrow saturating counters, scaling 4-byte IB words, and keeping unsupported or `UINT64_MAX` counters absent (`nil`).
- Expose RDMA port state and counters on `device-manager`'s existing `/metrics` Prometheus endpoint (zero scrape-time I/O; single-exporter election on multi-vendor nodes), ship a fourth per-module Grafana dashboard (`rdma-observability.json`) aligned with [gpustack/gpustack#7593](https://github.com/gpustack/gpustack/pull/7593) plus copy-ready Prometheus alerting rules, and expose single-node topology on demand via `device-manager` HTTPS, local CLI, and a read-only `worker.gpustack.ai/v1` `devices/<node>/topology` subresource without modifying the `Devices` CRD.
- Make periodic accelerator monitoring/metrics, interface/RDMA counter telemetry, and single-node topology collection independently toggleable (defaulting to enabled) via `device-manager` `--no-*` CLI flags and Helm chart `.enabled` values so pure device-allocation deployments pay zero telemetry overhead and external exporters never suffer duplicate scraping.

### Non-Goals

- Adding topology matrices, per-lane link states, or RDMA counters to `Devices.spec` or `Devices.status` ([api/worker/v1alpha1/devices.go](../api/worker/v1alpha1/devices.go) and [api/worker/v1/devices.go](../api/worker/v1/devices.go)).
- Changing `device.BusDistance`, `Devices.spec.interfaces`, or `feature.gpustack.ai/rdma.distance` node label behavior.
- Enabling `hostNetwork: true` on `device-manager` DaemonSet Pods.
- Executing vendor or host CLI subprocesses (`nvidia-smi`, `npu-smi`, `ethtool`, `rdma`, or `hinicadm5`). Card-level proprietary HiNIC5 counters (`hinicadm5 counter`) and RDMA verbs object counts (`rdma resource show` PD/CQ/QP) remain outside this spec and belong to vendor exporters such as MindCluster `dpu-exporter`.
- Modeling on-die Ascend UB/URMA interconnects (`/dev/ummu`, `/dev/uburma`, `topology.fabric`) as Linux RDMA ports.
- Changing Kueue scheduling, `ResourceFlavor` generation, `DevicesRDMASelectionPolicy` semantics, or device-plugin allocation decisions.
- Implementing `worker-gateway` multi-cluster aggregation or custom UI components outside the Helm Grafana dashboard.

## Proposal

Extend `gpustack-operator`'s `device-manager`, `worker` extension API, and Helm observability stack with six composable capabilities that stay strictly read-only, keep the `Devices` CRD untouched, honor independent default-on opt-out controls, and degrade cleanly on non-Linux hosts, older drivers, and restricted containers.

### User Stories

#### Story 1
As a cluster operator or downstream monitoring consumer, I want `gpustack-operator` to detect and expose normalized single-node accelerator interconnect topology using real per-lane remote-endpoint queries across supported vendors (NVLink, MTLink, ICNLink, XGMI, HCCS/UB, MetaXLink, MLU-Link, and PCIe fallback), so that intra-node cross-CPU bottlenecks and degraded high-speed links are accurately identified without false full-mesh assumptions.

#### Story 2
As an operator diagnosing slow or timed-out distributed inference workloads, I want `gpustack-operator` to collect and export read-only per-port Linux InfiniBand and RoCE link states and 13 canonical counters (link drops, PCS symbol errors, distinct FEC corrected bits, corrected blocks, and uncorrectable blocks, port errors, RoCE congestion, and byte throughput), prioritizing 64-bit counters and Generic Netlink `ethtool` and reporting unsupported counters as absent rather than `0`, so that silent link degradation and link flaps remain observable in Prometheus.

#### Story 3
As an operator or topology consumer, I want `gpustack-operator` to compute accurate GPU/NPU-to-RDMA-port affinity matrices (distinguishing `PIX`, `PXB`, `PHB`, `NODE`, `SYS`, `UNK` for PCIe adapters via sysfs, and `UB` for Ascend A5 Host RoCE DPUs via DCMI V2) without spawning vendor CLI subprocesses, so that node-local accelerator-to-NIC locality matches `gpustack-runtime` and Ascend A5 hardware reality.

#### Story 4
As an administrator running mixed-vendor nodes, older drivers, containers without `hostNetwork`, or non-Linux development machines, I want topology and RDMA counter collection to isolate per-lane and per-port failures, preserve `hostNetwork: false` on `device-manager`, and degrade gracefully without affecting existing device discovery, scheduling labels, RDMA allocation, or `Devices` object write stability.

#### Story 5
As a cluster administrator who already runs external GPU or RDMA exporters, or who only needs pure accelerator and RDMA device allocation, I want accelerator monitoring/metrics, interface/RDMA counter telemetry, and single-node topology collection to be independently toggleable (enabled by default, disableable via Helm values and `--no-*` CLI flags), so that `device-manager` avoids duplicate polling and unnecessary driver or netlink work when opted out.

#### Story 6
As an operator using the built-in or external Grafana stack, I want a dedicated RDMA Networking Grafana dashboard and copy-ready Prometheus alerting rules aligned with [gpustack/gpustack#7593](https://github.com/gpustack/gpustack/pull/7593), so that I can inspect per-port link state, link flaps, PCS/FEC error trends, RoCE congestion, and RX/TX throughput out of the box.

### Core Features & Acceptance Criteria

#### F1 — Normalized Single-Node Accelerator Interconnect Topology (11 Vendors)

- Define `TopologyTier` (`self`, `fast`, `switch`, `host`, `cross_cpu`, `unknown`), `DistanceToTopologyTier(TopologyDistance)`, raw per-vendor `DeviceTopologyMatrix`, and `NormalizeTopology(...)` in `pkg/device/`:
  - Matrix axes (`distances[i][j]`, `tiers[i][j]`, `labels[i][j]`, `crossCpuPairs`, `degradedPairs`) use 0-based positions `0..len(devices)-1` indexing into `devices`, while `devices[i].index` records the vendor/inventory index.
  - Per-device entries carry `index`, `bdf` (canonical lowercase `dddd:bb:dd.f` when PCI-backed), `uuid`, `parentUuid` (for partitioned/MIG entries when present), `name`, `cpuAffinity`, `numaAffinity`, `linksCount` (`*uint32`), `linksActiveCount` (`*uint32`), and `degraded` (`bool`).
  - `labels[i][j]` formats `SELF`, vendor fast-link labels (`NV<n>` or `NVLink` for NVIDIA; `HCCS`, `UB`, or `SIO` for Ascend; `XGMI` for AMD and Hygon; `MetaXLink` for MetaX; `MTLink` for MThreads; `ICNLink` for T-Head; `MLULink` for Cambricon), and PCIe labels (`PIX`, `PXB`, `PHB`, `NODE`, `SYS`, `UNK`).
  - `crossCpuPairs` lists unique `[i, j]` (`i < j`) with effective distance `NODE` or `SYS`.
  - `degradedPairs` lists unique `[i, j]` (`i < j`) where at least one endpoint has `degraded == true` and either effective distance is `LINK`, or both endpoints have `linksCount > 0` and at least one has `linksActiveCount == 0` (total link loss forcing PCIe/cross-CPU fallback).
  - Unpopulated off-diagonal `0` entries normalize to `UNK` unless the pair shares the same physical card (`bdf` or `parentUuid`).
- Add an optional companion interface `device.AcceleratorTopologyDetector` alongside `device.Detector` (mirroring `device.AcceleratorProcessDetector`) so detectors that cannot answer degrade cleanly without changing existing fakes or breaking `DetectAccelerator`.
- Export required thin methods in `binding/*/library_device.go` (runtime `dlsym` lookup with graceful unsupported return when a symbol is absent) and implement topology detection across all 11 vendors:
  - **NVIDIA** ([binding/nvml/library_device.go](../binding/nvml/library_device.go), `pkg/devicemanager/detector/nvidia/`): Query per-lane `nvmlDeviceGetNvLinkState`, `nvmlDeviceGetNvLinkRemoteDeviceType`, and `nvmlDeviceGetNvLinkRemotePciInfo_v2` (preferring 32-byte `busId` over legacy 16-byte `busIdLegacy`). Resolve pairwise `LINK` and `peerLinkCounts` symmetrically from direct peer BDF matches, NVSwitch active lanes on both endpoints, or `nvmlDeviceGetP2PStatus(NVML_P2P_CAPS_INDEX_NVLINK)` fallback; fall back to `nvmlDeviceGetTopologyCommonAncestor` when no active NVLink path connects the pair. Isolate per-lane errors and omit link counts if zero lanes could be queried.
  - **MThreads** ([binding/mtml/library_device.go](../binding/mtml/library_device.go), `pkg/devicemanager/detector/mthreads/`): Query `mtmlDeviceGetMtLinkSpec`, `mtmlDeviceGetMtLinkState`, `mtmlDeviceGetMtLinkRemoteDevice` (resolving peer PCI BDF and UUID), `mtmlDeviceCountMtLinkLayouts` fallback, and `mtmlDeviceGetTopologyLevel` PCIe fallback, with per-lane error isolation and handle cleanup.
  - **T-Head** ([binding/hgml/library_device.go](../binding/hgml/library_device.go), `pkg/devicemanager/detector/thead/`): Query `hgmlDeviceGetIcnLinkState`, `hgmlDeviceGetIcnLinkRemoteDeviceType`, `hgmlDeviceGetIcnLinkRemotePciInfo_v2`, and `hgmlDeviceGetTopologyCommonAncestor` PCIe fallback, with per-lane error isolation and total lane-query failure omission.
  - **AMD** ([binding/amdsmi/library_device.go](../binding/amdsmi/library_device.go), [binding/rsmi/library_device.go](../binding/rsmi/library_device.go), `pkg/devicemanager/detector/amd/`): Query pairwise `GetLinkType` (`XGMI` -> `LINK`, PCIe levels mapped to `TopologyDistance`) plus XGMI link status/lane count when exposed by `amdsmi`, falling back to sysfs PCIe distance.
  - **Hygon** ([binding/rsmi/library_device.go](../binding/rsmi/library_device.go), `pkg/devicemanager/detector/hygon/`): Query pairwise `GetLinkType` (`XGMI` -> `LINK`, PCIe levels), falling back to sysfs PCIe distance.
  - **Ascend** ([binding/dcmi/library_device.go](../binding/dcmi/library_device.go), `pkg/devicemanager/detector/ascend/`): On DCMI V1 (`in.dcmi.APIVersion() == dcmi.APIVersionV1`), query pairwise `GetTopoInfo`: map `HCCS` (`3`), `HCCS_SW` (`7`), and `SIO` (`6`) to `LINK`; map `PIX` (`5`), `PXB` (`4`), `PHB` (`2`), `SYS` (`1`) to their `TopologyDistance` values; treat V1 `8` (`TOPO_TYPE_BUTT`) as `UNK` before sysfs PCIe fallback. On DCMI V2 (Ascend A5, `in.dcmi.APIVersion() == dcmi.APIVersionV2`), DCMI V2 exposes no pairwise NPU-to-NPU `GetTopoInfo` symbol; derive pairwise `LINK` (`fast`, label `UB`) when both NPUs share a valid `ub` scale-up fabric domain from [pkg/devicemanager/detector/ascend/fabric.go](../pkg/devicemanager/detector/ascend/fabric.go) (`GetSuperPodInfo` + URMA EIDs), and fall back to sysfs PCIe distance otherwise.
  - **MetaX** ([binding/mxsml/library_device.go](../binding/mxsml/library_device.go), `pkg/devicemanager/detector/metax/`): Query `GetDeviceTopology` and MetaXLink state/remote info when exposed, falling back to sysfs PCIe distance.
  - **Cambricon** ([binding/cndev/library_device.go](../binding/cndev/library_device.go), `pkg/devicemanager/detector/cambricon/`): Query MLU-Link port count/state/remote info when exposed, falling back to sysfs PCIe distance.
  - **Iluvatar** ([binding/ixml/library_device.go](../binding/ixml/library_device.go), `pkg/devicemanager/detector/iluvatar/`): Query `GetTopologyCommonAncestor`, falling back to sysfs PCIe distance.
  - **Intel** and **Denglin** (`pkg/devicemanager/detector/intel/`, `pkg/devicemanager/detector/denglin/`): Compute pairwise topology via the shared sysfs PCIe distance helper.
  - **Mock** (`pkg/devicemanager/detector/mock/`): Support deterministic topology output for CPU-only CI and E2E testing without hardware libraries.
- **Acceptance criteria**:
  - Pair-bridged 4-GPU or 8-GPU hosts report `LINK` only between actually linked peers and `PHB`/`NODE`/`SYS` across unlinked pairs (never stamping full-mesh `LINK`).
  - A 0-active-lane card on an NVSwitch/ICNLink/MTLink host falls back to PCIe distance and appears in `degradedPairs` against linked peers.
  - Partial lane loss (`0 < linksActiveCount < linksCount`) marks the device `degraded: true`, keeps `LINK` with the active lane count (for example `NV12`), and flags affected pairs in `degradedPairs`.
  - Total per-lane query failure omits `linksCount`/`linksActiveCount` (`nil`) and does not falsely mark the device degraded.
  - Ascend DCMI V1 `topo_type == 8` maps to `UNK` before PCIe fallback; Ascend DCMI V2 NPUs sharing a valid `ub` fabric domain map to `LINK` (`fast`, label `UB`).

#### F2 — PCIe BDF Normalization and GPU/NPU-to-RDMA-Port Affinity Matrix

- Add `NormalizePCIBDF(raw string) (string, bool)` accepting 1–8 hex-digit domains, omitted domain (`07:00.0`), omitted function (`0000:07:00`), and mixed case, rejecting out-of-range bus/device/function values, and returning canonical lowercase `dddd:bb:dd.f`.
- Add sysfs PCIe topology distance helpers (`GetPCIDeviceDistance`, `ComputeGPUNICDistances`) in `pkg/device/` (avoiding Go import cycles between `pkg/devicemanager/detector` and vendor subpackages) reading `/sys/bus/pci/devices/<bdf>` inside a symlink-confined `sysfsRoot` parameter with a 64 KiB read cap, without requiring optional `config` files and without spawning CLI subprocesses:
  - Resolve the full symlink chain up to the PCI root-complex directory (`pciDDDD:BB`, single colon) and collect upstream bridges (`switches`, two colons) plus `numa_node` (mapping `-1` and unparseable values to unknown).
  - Return `SELF` (`0`), `PIX` (`10`, shared switch chain with at least one bridge), `PXB` (`20`, shared root complex and overlapping bridge), `PHB` (`30`, shared root complex with no shared bridge), `NODE` (`40`, different root complexes on the same valid NUMA node), `SYS` (`50`, different NUMA nodes or different root complexes without matching NUMA), or `UNK` (`100`, invalid/unresolvable BDF).
  - Keep `Devices.spec` (`pciRootId`, `pciSwitches`) and `device.BusDistance` / `feature.gpustack.ai/rdma.distance` completely unchanged.
- Add Ascend A5 UB NPU-to-NIC affinity via `gen/binding/dcmi/` and `binding/dcmi/`:
  - Add `dcmiv2_get_topo_info_by_device_id_and_nic_name(int dev_id, const char *nic_name, int nic_name_len, int *topo_type)` to both [gen/binding/dcmi/dcmi_interface_api_v2.h](../gen/binding/dcmi/dcmi_interface_api_v2.h) and [gen/binding/dcmi/dcmi_wrapper_api.def](../gen/binding/dcmi/dcmi_wrapper_api.def) with matching parameter names, regenerate `binding/dcmi/` via `make generate dcmi` (keeping [binding/dcmi/wrapper_def_test.go](../binding/dcmi/wrapper_def_test.go) green), and declare DCMI V2 topology constants (`TOPO_TYPE_UB = 8`, `TOPO_TYPE_BUTT_V2 = 9`, `TOPO_TYPE_MAX = 10`) in [binding/dcmi/const_static.go](../binding/dcmi/const_static.go).
  - When computing GPU/NPU-to-RDMA-port affinities for an Ascend V2 device and a UB-bus RDMA port (such as `hrn5_0`), query `GetTopoInfoByNicName(adapterName)`: map `TOPO_TYPE_UB` (`8`) to `TopologyDistanceLink` (`fast`, label `UB`), map standard PCIe/NUMA codes (`PIX`, `PXB`, `PHB`, `SYS`), and map `9`, `10`, or unsupported/error returns to `UNK`.
- **Acceptance criteria**:
  - Fixture tests verify `SELF`, `PIX`, `PXB`, `PHB`, `NODE`, `SYS`, and `UNK` for PCIe pairs, including devices directly attached to a root complex (`PHB`) vs behind one switch (`PIX`) vs across two switches under one root complex (`PXB`).
  - Ascend A5 fixture tests verify `hrn5_*` ports resolve `UB` (`LINK`/`fast`) for affine NPUs and `UNK` when the symbol is absent or returns `9`/`10`.
  - Non-PCI UB ports on non-Ascend nodes resolve to `UNK` without error.

#### F3 — Read-Only Linux RDMA Physical Port Discovery and 13 Canonical Counters (PCIe + UB Host RoCE)

- Add `RDMAPortInfo` (`adapter`, `port`, `bus`, `allocationUnit`, `linkLayer`, `state`, `stateCode`, `physState`, `rateGbps`, `netdev`, `pciBdf`, `numaNode` as `*int32`, `supportedCounters`) and `RDMAPortCounters` (port identity plus 13 nullable `*uint64` counters and `supportedCounters`) in `pkg/device/` and reader implementation in `pkg/devicemanager/detector/` (reusing `sysfsTree` from [pkg/devicemanager/detector/network.go](../pkg/devicemanager/detector/network.go)):
  - Discover physical RDMA adapters under `/sys/class/infiniband/<adapter>/ports/<port>` across all operational states (`UNKNOWN=0`, `DOWN=1`, `INIT=2`, `ARMED=3`, `ACTIVE=4`, `ACTIVE_DEFER=5`), sorted deterministically by `(adapter, port)`.
  - Include physical `pci` adapters (normalized `pciBdf`) and physical `ub` Host RoCE adapters (such as `hrn5_*` whose `device/subsystem` resolves to `ub`, carrying `allocationUnit = <ubID>` and empty `pciBdf`).
  - Exclude virtual/parentless software RDMA adapters (`rxe`, `siw`, no `device` symlink or under `/sys/devices/virtual`) and SR-IOV VFs (`device/physfn` present).
  - Isolate mock mode: when `mockSpecStore != nil`, read mock RDMA ports/counters (or return empty) and never read host `/sys/class/infiniband` or open Generic Netlink sockets.
  - Resolve each port's `netdev` safely across host PF and `ub-host-device-cni` pod-moved layouts: prefer a matching physical PF under `device/net` (`dev_port == port-1` → single-netdev on single-port fallback → `phys_port_name` `p<port-1>`/`p<port>`) so VLAN/bond subinterfaces in GID slot 0 do not shadow PF `carrier_down_count` or `ethtool` FEC stats; when `device/net` is absent (for example after `ub-host-device-cni` moves an `ens*` interface into a Pod netns), fall back to `ports/<P>/gid_attrs/ndevs/*` sorted numerically by GID index while skipping empty or `EINVAL` unused GID slots.
  - Parse `rate` (supporting `Gb/sec`, `Gbps`, `Mb/sec`, `Mbps`, `Tb/sec`) into `*float64` `rateGbps`, and `device/numa_node` into `*int32` (`-1` or invalid -> `nil`).
- Collect all 13 canonical counters strictly read-only with zero CLI subprocesses:
  1. `link_down`: `hw_counters/link_downed` → Ethernet `/sys/class/net/<netdev>/carrier_down_count` → `counters/link_downed`.
  2. `pcs_symbol_errors`: Generic Netlink `ethtool` `ETHTOOL_STATS_ETH_PHY` (`ETHTOOL_A_STATS_ETH_PHY_5_SYM_ERR`) → `hw_counters/{phy_symbol_errors,symbol_error_counter,pcs_symbol_err,symbol_error}` → `counters/symbol_error`.
  3. `fec_corrected_bits`: Generic Netlink `ethtool` `ETHTOOL_A_FEC_STAT_CORR_BITS` → `hw_counters/{rx_corrected_bits,fec_corrected_bits}`.
  4. `fec_corrected_blocks`: Generic Netlink `ethtool` `ETHTOOL_A_FEC_STAT_CORRECTED` → `hw_counters/fec_corrected_blocks`.
  5. `fec_uncorrectable_blocks`: Generic Netlink `ethtool` `ETHTOOL_A_FEC_STAT_UNCORR` → `hw_counters/fec_uncorrectable_blocks`.
  6. `port_rcv_errors`: `hw_counters/port_rcv_errors` → `counters/port_rcv_errors`.
  7. `port_xmit_discards`: `hw_counters/port_xmit_discards` → `counters/port_xmit_discards`.
  8. `excessive_buffer_overrun_errors`: `hw_counters/excessive_buffer_overrun_errors` → `counters/excessive_buffer_overrun_errors`.
  9. `np_cnp_sent`: `hw_counters/np_cnp_sent`.
  10. `rp_cnp_handled`: `hw_counters/rp_cnp_handled`.
  11. `out_of_buffer`: `hw_counters/out_of_buffer`.
  12. `rx_bytes`: 4-byte word counters (`hw_counters/port_rcv_data`, `counters_ext/port_rcv_data_64`, `counters/port_rcv_data`) multiplied by `4` → Ethernet `/sys/class/net/<netdev>/statistics/rx_bytes` (`x1`).
  13. `tx_bytes`: 4-byte word counters (`hw_counters/port_xmit_data`, `counters_ext/port_xmit_data_64`, `counters/port_xmit_data`) multiplied by `4` → Ethernet `/sys/class/net/<netdev>/statistics/tx_bytes` (`x1`).
- Counter validity and netns safety:
  - Map missing files, unreadable files, negative values, unparseable text, `EOPNOTSUPP`, and `UINT64_MAX` (`^uint64(0)`) to `nil` and omit them from `supportedCounters` (never substitute `0`).
  - Never merge `fec_corrected_bits` into `fec_corrected_blocks`.
  - Pure-Go Linux Generic Netlink `ethtool` client (no external library dependency, no CLI):
    - Only query Ethernet (`linkLayer == "Ethernet"`) ports with a non-empty `netdev`.
    - Compare netns identity via `os.SameFile` on `os.Stat("/proc/self/ns/net")` and `os.Stat("/proc/1/ns/net")`.
    - Set bounded `SO_RCVTIMEO` and `SO_SNDTIMEO` (2s) on every raw `AF_NETLINK` socket so a stalled kernel reply never pins a goroutine or OS thread indefinitely.
    - When in the host netns (`SameFile == true`), verify `net.InterfaceByName(netdev).Index` matches `/sys/class/net/<netdev>/ifindex` and query in the current netns.
    - When `/proc/self/ns/net != /proc/1/ns/net` (default `device-manager` DaemonSet with `hostPID: true`, `privileged: true`, `hostNetwork: false`), run a dedicated `runtime.LockOSThread()` goroutine once per poll round (batched across all Ethernet ports): open `/proc/self/ns/net` after locking the OS thread, enter `/proc/1/ns/net` via `unix.Setns`, verify each port's `ifindex` against `/sys/class/net/<netdev>/ifindex` (silently skipping netdevs moved into container netns by `ub-host-device-cni`), create one read-only `AF_NETLINK` `NETLINK_GENERIC` socket bound to the host netns, close both netns fds, and restore the original netns before unlocking (or let the locked OS thread terminate without unlocking if restore fails).
    - If `setns`, `/proc/1/ns/net`, `ifindex` verification, or Generic Netlink fails (non-privileged pod, mock mode, non-Linux), skip `ethtool` cleanly without error or per-tick error log spam.
  - On non-Linux hosts with default paths, return empty slices cleanly.
- **Acceptance criteria**:
  - Fixture tests cover InfiniBand (`x4` word scaling), RoCEv2 Ethernet (`x1` netdev fallback + Generic Netlink TLV encoding/decoding), UB-bus `hrn5_*` (both host-visible netdev and container-moved netdev), SR-IOV VF exclusion, `rxe`/`siw` exclusion, `UINT64_MAX` -> `nil`, and strict separation of the three FEC counters.
  - Netns mismatch and `ifindex` mismatch tests confirm no wrong-interface query occurs and failed `setns` degrades cleanly.

#### F4 — Runtime Exposure: Prometheus `/metrics`, `device-manager` HTTPS/CLI, and `worker.gpustack.ai/v1` `devices/<node>/topology`

- **Prometheus `/metrics` (`pkg/devicemanager/exporter/`)**:
  - Split Prometheus collectors cleanly: register `instanceCollector` only when `--no-accelerator-metrics` is `false` (so `gpustack_instance_metrics_collector_success` never leaks when accelerator metrics are opted out) and register `rdmaCollector` only when `--no-interface-metrics` is `false`.
  - Run the decoupled Ready-Pod election ([pkg/devicemanager/exporter/role.go](../pkg/devicemanager/exporter/role.go)) and background RDMA counter sampling loop in `exporter` *after* `Manager.WaitForReady(ctx)` (guaranteeing the `IndexingPodsByNodeName` informer cache is ready). Non-elected Pods on multi-vendor nodes skip RDMA counter/sysfs/`ethtool`/`setns` sampling completely; the elected Pod stores an atomic in-memory snapshot so `Collect` reads memory only (zero disk, netlink, or RPC I/O during scrapes).
  - Export 15 metric families:
    - `gpustack_rdma_port_info` (Gauge = `1`, labels: `node`, `adapter`, `port`, `link_layer`, `netdev`, `pci_bdf`, `rate_gbps`).
    - `gpustack_rdma_port_state` (Gauge = `0..5`, labels: `node`, `adapter`, `port`, `link_layer`).
    - 13 cumulative counters `gpustack_rdma_<counter>_total` (Counter, labels: `node`, `adapter`, `port`, `link_layer`), emitted only when the counter is non-`nil`.
  - Keep mutable attributes (`netdev`, `pci_bdf`, `rate_gbps`) strictly on `gpustack_rdma_port_info` so link rate flaps or netdev changes never split counter series.
- **`device-manager` HTTPS snapshot & CLI (`pkg/devicemanager/`)**:
  - Cache per-manufacturer normalized single-node topology plus node-level `RDMAPortInfo` and per-manufacturer GPU/NPU-to-RDMA affinity entries (keyed by stable `(adapter, port)` rather than positional array index) in `Detector`, refreshed on every outer detect pass (already bounded to device changes or `detectEveryNMonitorRounds`, off the 15s monitor path, so mid-run NVLink/MTLink/ICNLink lane degradation updates `linksActiveCount` and `degradedPairs`).
  - Register a read-only GET handler `/topology/snapshot` on `device-manager`'s existing secure webhook server (`32443`), inheriting the existing [networkpolicy.yaml](../deploy/gpustack-operator/chart/templates/device-manager/networkpolicy.yaml) ingress boundary.
  - Add a one-shot CLI subcommand `gpustack-operator device-manager topology` (sibling of `detect` and `monitor` in [pkg/devicemanager/cmd.go](../pkg/devicemanager/cmd.go)) that prints normalized single-node topology, RDMA port info/counters, and GPU/NPU-to-RDMA affinities in YAML/JSON.
- **`worker.gpustack.ai/v1` on-demand subresource (`api/worker/v1/`, `pkg/worker/extensionapis/worker/`)**:
  - Add non-CRD `DevicesTopology` runtime object in `api/worker/v1/devices.topology.go` using `go-to-protobuf`-safe wrapper structs (`TopologyDistanceRow{Values []int32}`, `TopologyStringRow{Values []string}`, `TopologyDevicePair{Left, Right int32}`) and fixed-width integers (`int32`, `*int32`, `uint32`, `*uint32`, `uint64`, `*uint64`), and register cluster-scoped read-only subresource `devices/<node>/topology` in [pkg/worker/extensionapis/worker/devices.go](../pkg/worker/extensionapis/worker/devices.go) (`devices.topology.go`).
  - Following the fan-out proxy pattern in [pkg/worker/extensionapis/worker/instance.metrics.go](../pkg/worker/extensionapis/worker/instance.metrics.go), verify the target `Devices` object exists (`404` if absent), deduplicate Ready non-terminating `device-manager` Pods on that node to at most one Pod per `gpustack.ai/manufacturer` (handling rolling-update overlap and `mock`), fetch HTTPS `/topology/snapshot` within a bounded timeout and byte cap, return `503 ServiceUnavailable` if Ready Pods exist on the node but every fetch fails/times out, merge per-manufacturer accelerator topologies (sorted by manufacturer) and per-manufacturer `(adapter, port)`-keyed GPU/NPU-to-RDMA affinities with one deduplicated node-level `rdmaPorts` list, and return `DevicesTopology` without modifying `Devices` `List`/`Watch`.
  - Keep [api/worker/v1alpha1/devices.go](../api/worker/v1alpha1/devices.go) and [api/worker/v1/devices.go](../api/worker/v1/devices.go) CRD schemas unchanged.
- **Acceptance criteria**:
  - Scraping `/metrics` on a node with 0 RDMA ports emits zero `gpustack_rdma_*` series.
  - Scraping `/metrics` on a multi-vendor node with RDMA ports emits each port series exactly once (from the elected exporter Pod only) and omits unsupported counters without emitting `0`.
  - `GET /apis/worker.gpustack.ai/v1/devices/<node>/topology` returns merged single-node topologies, `rdmaPorts`, and GPU/NPU-to-RDMA affinities, and returns `404` for an unknown node without adding payload to `GET /apis/worker.gpustack.ai/v1/devices`.

#### F5 — Independent Default-On Opt-Out Controls for Telemetry and Topology

- Expose three independent boolean opt-out flags on `device-manager serve` (matching the `--no-*` convention in [pkg/devicemanager/detector/option.go](../pkg/devicemanager/detector/option.go) and [pkg/devicemanager/allocator/option.go](../pkg/devicemanager/allocator/option.go)) and corresponding positive Helm chart switches in [deploy/gpustack-operator/chart/values.yaml](../deploy/gpustack-operator/chart/values.yaml) (wired into **both** the hardware and mock DaemonSet branches in [daemonset.yaml](../deploy/gpustack-operator/chart/templates/device-manager/daemonset.yaml) and regenerated into `values.schema.json`), all enabled by default:
  1. **`--no-accelerator-metrics` (default `false`) / `deviceManager.metrics.accelerator.enabled` (default `true`)**:
     - When disabled (`--no-accelerator-metrics`), `Detector.Start` skips periodic `MonitorAccelerator` calls (temperature, power, memory/compute utilization, MIG GPM, and per-process `collectSlices`) and skips the `curDeviceKeys` comparison in the inner monitor loop (tracking an explicit `reportFailed` boolean from `reportDevices` so failed device reports still retry on the next tick instead of stalling for `detectEveryNMonitorRounds`). `exporter` does not run kubelet Pod/Instance usage polling and does not register `instanceCollector`, so `/metrics` omits all `gpustack_accelerator_*`, `gpustack_accelerator_partition_*`, `gpustack_instance_*` (including `gpustack_instance_metrics_collector_*`), and `gpustack_accelerator_process_capability` series.
     - Core `DetectAccelerator` (initial detection + periodic `detectEveryNMonitorRounds` floor re-detect), `NodeFeature`/`Devices` reporting, RDMA interface/link-state checks, and kubelet `Allocator` device plugins remain fully operational. Note: opting out trades 15s unhealthy/hot-unplug latency for the `detectEveryNMonitorRounds` floor.
     - `/monitor/snapshot` stays registered and answers `200` with an empty `Groups: []` envelope.
  2. **`--no-interface-metrics` (default `false`) / `deviceManager.metrics.interface.enabled` (default `true`)**:
     - Covers network interface telemetry (currently physical RDMA InfiniBand, RoCE, and UB Host RoCE port health and 13 canonical counters).
     - When disabled (`--no-interface-metrics`), skips periodic RDMA counter reads (`hw_counters/`, `counters_ext/`, `counters/`, netdev stats, and Generic Netlink `ethtool` / `setns`) and emits zero `gpustack_rdma_*` series on `/metrics`.
     - Interface and RDMA discovery (`DetectInterfaces`, `DetectRDMAInterfaces`), link-state gating (`rdma.capable`, `rdma.count`), `DevicesRDMASelectionPolicy`, and `device.gpustack.ai/rdma*` allocation remain untouched.
  3. **`--no-topology` (default `false`) / `deviceManager.topology.enabled` (default `true`)**:
     - When disabled (`--no-topology`), skips per-vendor `AcceleratorTopologyDetector` queries and GPU/NPU-to-RDMA affinity matrix computation on detect passes; `/topology/snapshot` returns an empty snapshot and `devices/<node>/topology` degrades cleanly with empty topology lists.
- **Acceptance criteria**:
  - When `--no-accelerator-metrics` is set, unit tests prove `MonitorAccelerator`, `MonitorAcceleratorProcesses`, `MonitorAcceleratorPartitions`, and kubelet Instance poller execute zero calls, `/metrics` emits zero accelerator/instance series, and `DetectAccelerator` + `Allocator` continue working normally.
  - When `--no-interface-metrics` is set, unit tests prove zero RDMA counter or Generic Netlink calls execute and `/metrics` emits zero `gpustack_rdma_*` series while RDMA allocation and `rdma.capable` stay active.
  - When `--no-topology` is set, unit tests prove zero `AcceleratorTopologyDetector` or DCMI V2 NIC-affinity calls execute and `/topology/snapshot` returns a valid empty `200` JSON envelope.
  - When all Helm `.enabled` values are `true` (default), `daemonset.yaml` emits none of the `--no-*` flags and enables all existing and new capabilities.

#### F6 — Per-Module RDMA Grafana Dashboard and Prometheus Alerting Rules

- Add a fourth per-module Grafana dashboard following the structure established in [docs/operate/observability.md](../docs/operate/observability.md), [grafana-configmap.yaml](../deploy/gpustack-operator/chart/templates/monitoring/grafana-configmap.yaml), and [grafana-deployment.yaml](../deploy/gpustack-operator/chart/templates/monitoring/grafana-deployment.yaml):
  - Source file: `deploy/gpustack-operator/chart/files/dashboards/rdma-observability.json`.
  - Title: `GPUStack RDMA Networking`; UID: `gpustack-rdma-observability`; folder: `rdma` (`/etc/dashboards/rdma`); ConfigMap suffix: `-dashboards-rdma`; datasource: `uid: prometheus`.
- Align dashboard panels and PromQL queries with [gpustack/gpustack#7593](https://github.com/gpustack/gpustack/pull/7593):
  - Multi-select template variables (`node`, `adapter`, `link_layer`) populated from `gpustack_rdma_port_info`.
  - **Fleet / Node Overview & Port Summary Table**: active/down/degraded port stat panels and a per-port summary table joining `gpustack_rdma_port_state` and windowed counter increases/rates against `topk by (node, adapter, port, link_layer) (1, gpustack_rdma_port_info)` on the exact 4-label immutable key `(node, adapter, port, link_layer)` using `group_left(netdev, pci_bdf, rate_gbps)` (preventing Prometheus many-to-many errors during 1-period `role.go` handovers; displaying node, adapter, port, link layer, netdev, PCI BDF, rate Gbps, current state, windowed link drops, PCS symbol errors, uncorrectable FEC blocks, and RX/TX throughput).
  - **Link Stability & Physical Layer Health**: port state timeline, windowed link-down events (`increase(gpustack_rdma_link_down_total[$__rate_interval])`), PCS symbol errors, and three strictly separate FEC panels/series (`fec_corrected_bits`, `fec_corrected_blocks`, `fec_uncorrectable_blocks`).
  - **RDMA Port Errors & RoCE Congestion**: receive errors (`port_rcv_errors`), transmit discards (`port_xmit_discards`), excessive buffer overrun errors (`excessive_buffer_overrun_errors`), out-of-buffer events (`out_of_buffer`), and RoCE CNP activity (`np_cnp_sent`, `rp_cnp_handled`).
  - **Throughput**: RX and TX bandwidth (`rate(gpustack_rdma_{rx,tx}_bytes_total[$__rate_interval])`, `Bps`).
  - Handle absent/unsupported counters cleanly (empty series rather than synthetic `0`).
- Document copy-ready Prometheus alerting rules aligned with [gpustack/gpustack#7593](https://github.com/gpustack/gpustack/pull/7593) (`GPUStackNodeRDMALinkFlapping` on `increase(gpustack_rdma_link_down_total[15m]) >= 2` and `GPUStackNodeRDMAUncorrectableFEC` on `increase(gpustack_rdma_fec_uncorrectable_blocks_total[5m]) > 0`, joining `topk by (node, adapter, port, link_layer) (1, gpustack_rdma_port_info)` on `(node, adapter, port, link_layer)` via `group_left(netdev, pci_bdf, rate_gbps)`) in [docs/operate/observability.md](../docs/operate/observability.md).
- Update [docs/operate/observability.md](../docs/operate/observability.md), [docs/README.md](../docs/README.md), [docs/reference/rdma-network-topology.md](../docs/reference/rdma-network-topology.md), [docs/modules/rdma/operations.md](../docs/modules/rdma/operations.md), [docs/reference/ascend-a5-matrix.md](../docs/reference/ascend-a5-matrix.md), and [test-standalone-monitoring.sh](../deploy/gpustack-operator/chart/ci/test-standalone-monitoring.sh) to include the fourth dashboard and new metric families.
- **Acceptance criteria**:
  - `helm template` with `observability.standaloneMonitoring.enabled=true` renders the `-dashboards-rdma` ConfigMap and mounts `/etc/dashboards/rdma` in Grafana.
  - `rdma-observability.json` parses cleanly, uses datasource `uid: prometheus`, references only exported `gpustack_rdma_*` metric names, and joins strictly on `(node, adapter, port, link_layer)`.
  - `make lint chart` and `make lint docs` pass.

### Notes / Constraints / Caveats

- **Two distinct UB planes on Ascend A5**: On-die UB/URMA (`/dev/ummu`, `/dev/uburma`, `topology.fabric`) is a scale-up accelerator fabric (visible as `UB` between NPUs in single-node accelerator topology), whereas UB-bus Host RoCE DPUs (`hrn5_*` on `/sys/bus/ub/devices`) are Linux verbs adapters under `/sys/class/infiniband`. Keep the two planes strictly separate.
- **`ub-host-device-cni` netdev movement**: When external `ub-host-device-cni` ([Ascend/mind-cluster](https://gitcode.com/Ascend/mind-cluster), commit `a0986a0fc`) moves an `ens*` interface into a Pod network namespace, `/sys/class/infiniband/hrn5_*/device/net` disappears while `ports/1/gid_attrs/ndevs/0` retains the host interface name. Preferring a host `device/net` PF when present (avoiding VLAN/bond subinterfaces in GID slot 0) and falling back to `gid_attrs/ndevs/*` (skipping `EINVAL`/empty slots) when `device/net` is absent preserves `netdev` metadata while the host-netns `ifindex` check skips netdev/`ethtool` reads silently without failing `/sys/class/infiniband` reads.
- **No CRD writes**: Persisting N×N topology matrices or ticking RDMA counters in `Devices` would bloat cluster-wide `List`/`Watch` caches and cause continuous etcd write amplification. Keeping both off etcd matches [specs/2026-09-02-devices-nic-rdma-topology.md](2026-09-02-devices-nic-rdma-topology.md) and [gpustack/gpustack#7593](https://github.com/gpustack/gpustack/pull/7593).
- **`hostNetwork: false` invariant on `device-manager`**: Multiple per-manufacturer `device-manager` DaemonSets co-locate on mixed-vendor nodes on the same `--secure-port=32443` and rely on [networkpolicy.yaml](../deploy/gpustack-operator/chart/templates/device-manager/networkpolicy.yaml) and per-Pod `podIP` routing. Therefore `device-manager` keeps `hostNetwork: false` and uses scoped `setns(/proc/1/ns/net)` solely for read-only Generic Netlink `ethtool` socket creation.
- **Role election when accelerator metrics are disabled**: On multi-vendor nodes where `deviceManager.metrics.accelerator.enabled=false` (`--no-accelerator-metrics`) and `deviceManager.metrics.interface.enabled=true`, RDMA single-exporter election must still run (reuse the lightweight Ready-Pod election helper from [pkg/devicemanager/exporter/role.go](../pkg/devicemanager/exporter/role.go) after `Manager.WaitForReady(ctx)` without requiring kubelet Instance summary polling). Opt-out flags are expected to be uniform across per-manufacturer DaemonSets on the same node (chart-managed globally via `deviceManager.metrics.*`).
- **Zero CLI subprocesses**: Unlike MindCluster `dpu-exporter` (which invokes `hinicadm5` and `rdma` binaries), `gpustack-operator` uses read-only sysfs, kernel Generic Netlink, and vendor C libraries only.
- **Compatibility with existing RDMA labels**: `device.BusDistance` and `feature.gpustack.ai/rdma.distance` keep their existing behavior; the finer `PHB` and Ascend UB affinity calculations apply to the new single-node topology readout.
- **Cross-platform builds**: All Linux-only syscalls (`unix.Setns`, `AF_NETLINK`, default `/sys` readers) live in `*_linux.go` with `*_other.go` stubs so `go build` and `go test` continue passing on macOS (`darwin/arm64`).

### Boundaries

- **Always:**
  - Keep hardware probing strictly read-only (no `ethtool` writes, no counter resets, no VF creation, no driver mode toggles).
  - Default all three telemetry and topology controls (`accelerator`, `interface`, `topology`) to enabled for backward compatibility while guaranteeing zero background polling when opted out via `--no-*`.
  - Map missing, unreadable, `EOPNOTSUPP`, and `UINT64_MAX` counters to `nil` (omitted from `supportedCounters` and Prometheus) — never `0`.
  - Keep `fec_corrected_bits`, `fec_corrected_blocks`, and `fec_uncorrectable_blocks` distinct.
  - Validate every resolved sysfs path inside the sysfs/host root and cap attribute reads (64 KiB).
  - Keep Prometheus `Collect` memory-only with zero scrape-time I/O and guard node-level RDMA series with single-exporter election.
  - Run `make generate` (for `api/worker/v1` `DevicesTopology`), `make lint`, `make lint chart`, and `make lint docs`.
- **Ask first:**
  - Adding any field to [api/worker/v1alpha1/devices.go](../api/worker/v1alpha1/devices.go) or [api/worker/v1/devices.go](../api/worker/v1/devices.go) (`Devices` CRD).
  - Changing `device-manager` DaemonSet `hostNetwork`, `securityContext`, or hostPath mounts.
  - Invoking any host binary or vendor CLI subprocess (`hinicadm5`, `rdma`, `ethtool`, `nvidia-smi`, `npu-smi`).
  - Changing existing `feature.gpustack.ai/rdma.*` node label semantics or `DevicesRDMASelectionPolicy` behavior.
- **Never:**
  - Write ticking RDMA counters or N×N topology matrices into etcd / `Devices` CRD.
  - Stamp full-mesh `TopologyDistanceLink` across all GPUs whenever any single card reports `linksActiveCount > 0`.
  - Return `0` for an unsupported, unreadable, or `UINT64_MAX` counter.
  - Call `unix.Setns` without `runtime.LockOSThread()`, or unlock an OS thread whose original netns restore failed.
  - Mutate `Devices` `List`/`Watch` responses with topology matrices.

### Risks and Mitigations

- **Disabling accelerator metrics causing a 15s detect-loop storm, stalling `reportDevices` retry, or breaking RDMA single-exporter election** → Track an explicit `reportFailed` boolean in `Detector.Start`; when `--no-accelerator-metrics` is set, skip `MonitorAccelerator`, `collectSlices`, and the `curDeviceKeys` diff while breaking immediately on `unmeasuredByDetect.Len() != 0 || reportFailed`, keeping `MonitorRDMAInterfaces`, `interfacesChanged`, and the `detectEveryNMonitorRounds` floor active. Split `instanceCollector` and `rdmaCollector` registration so self-health gauges never leak, and run decoupled `role.go` election in `exporter` after `Manager.WaitForReady(ctx)`.
- **Thread-pool netns contamination or hung netlink syscall on `setns`** → Set 2s `SO_RCVTIMEO`/`SO_SNDTIMEO` on raw `AF_NETLINK` sockets, batch `setns(/proc/1/ns/net)` once per poll round in a dedicated `runtime.LockOSThread()` goroutine (opening `/proc/self/ns/net` after locking), and if restoring the original netns fails, log an error and return without calling `runtime.UnlockOSThread()` so the Go runtime terminates that OS thread instead of returning it to the pool.
- **DCMI V1 vs V2 enum collision (`8` is `TOPO_TYPE_BUTT` on V1 and `TOPO_TYPE_UB` on V2) and binding drift** → Gate `8 -> UB` decoding strictly on DCMI V2 mode (`in.dcmi.APIVersion() == dcmi.APIVersionV2`), keep `gen/binding/dcmi/` and `binding/dcmi/` synchronized via `make generate dcmi` (enforced by [binding/dcmi/wrapper_def_test.go](../binding/dcmi/wrapper_def_test.go)), and pin both V1 and V2 enum tables in unit tests.
- **Series cardinality churn or PromQL many-to-many join errors on Prometheus `/metrics`** → Key `gpustack_rdma_port_state` and all 13 `gpustack_rdma_<counter>_total` families strictly on immutable `(node, adapter, port, link_layer)`, isolate `netdev`, `pci_bdf`, and `rate_gbps` on `gpustack_rdma_port_info`, and deduplicate the RHS of `group_left` joins in dashboards and alerting rules with `topk by (node, adapter, port, link_layer) (1, gpustack_rdma_port_info)`.
- **Slow or failing vendor topology queries stalling the monitor loop or Prometheus scrapes** → Run topology collection only on outer detect passes (off the 15s monitor path, still refreshing on device changes and `detectEveryNMonitorRounds` so mid-run lane degradation is observed), isolate per-lane and per-pair errors, and serve `/metrics` and `/topology/snapshot` strictly from atomic in-memory snapshots.
- **Protobuf codegen failure on `api/worker/v1/devices.topology.go`** → Model matrix rows and device pairs with protobuf-safe wrapper structs (`TopologyDistanceRow`, `TopologyStringRow`, `TopologyDevicePair`) and fixed-width integers instead of nested slices `[][]T`, fixed arrays `[2]int`, or `*int`.
- **Mixed-length or stale vendor bindings across older drivers** → Use existing dynamic `dlsym` / `l.so.Lookup` wrappers so missing symbols return `ERROR_FUNCTION_NOT_FOUND` and degrade cleanly to PCIe fallback without failing detection.

## Design Details

### Commands

**Build and test environment (confirmed):** Local macOS (`go1.27.3`, `darwin/arm64`) for Go unit tests (with `-race`), `make generate`, `make generate dcmi`, `make generate chart`, `make lint`, `make lint chart`, and `make lint docs`. Linux-only `unix.Setns` / Generic Netlink `ethtool` sockets, hardware vendor libraries, and Kind/cluster E2E run in Linux CI or on Linux hardware nodes.

Run from the repository root:

```bash
# Targeted package tests with race detector (macOS + Linux)
CGO_ENABLED=1 go test -race -count=1 ./binding/... ./pkg/device/... ./pkg/devicemanager/... ./pkg/worker/extensionapis/worker/...

# Regenerate DCMI binding after editing gen/binding/dcmi/
make generate dcmi

# Regenerate API/deepcopy/protobuf/clientset after editing api/worker/v1/
# Note: in a git worktree whose path does not end in /gpustack.ai/gpustack, run via
# a throwaway worktree under $HOME/.gpustack-gen/gpustack.ai/gpustack (see gpustack-operator-generate).
make generate

# Regenerate Helm chart values.schema.json and chart README after editing values.yaml
make generate chart

# Verify chart templates, standalone monitoring dashboards, and --no-* flag rendering
bash deploy/gpustack-operator/chart/ci/test-standalone-monitoring.sh

# Lint Go, Helm chart, and Markdown docs (run make lint before final make generate / make generate chart)
make lint
make lint chart
make lint docs
```

### Project Structure

| Path | Responsibility |
| --- | --- |
| `gen/binding/dcmi/`, `binding/dcmi/` | Add `dcmiv2_get_topo_info_by_device_id_and_nic_name` to `dcmi_interface_api_v2.h` and `dcmi_wrapper_api.def`, regenerate via `make generate dcmi`, and declare V2 `TOPO_TYPE_UB` / `TOPO_TYPE_BUTT_V2` / `TOPO_TYPE_MAX` in `const_static.go`. |
| `binding/{nvml,mtml,hgml,amdsmi,rsmi,mxsml,cndev,ixml}/library_device.go` | Export thin `Device` methods for per-lane remote endpoints and pairwise topology using lazy runtime symbol lookup. |
| `pkg/device/` | `TopologyTier`, `DistanceToTopologyTier`, `NormalizeTopology`, `AcceleratorTopologyDetector`, `NormalizePCIBDF`, symlink-confined `GetPCIDeviceDistance` / `ComputeGPUNICDistances` (`PHB`-aware), `RDMAPortInfo`, `RDMAPortCounters`, and 13 canonical counter constants. |
| `pkg/devicemanager/detector/` | Linux RDMA physical port (`pci` + `ub` `hrn5_*`) and 13-counter reader (reusing `sysfsTree` from `network.go`), pure-Go Generic Netlink `ethtool` with batched locked-thread host-netns `setns`, mock-mode isolation, opt-out guards (`NoAcceleratorMetrics`, `NoInterfaceMetrics`, `NoTopology`), safe `Detector.Start` inner loop (`reportFailed`), and cached outer-pass topology snapshots. |
| `pkg/devicemanager/detector/<vendor>/` | Per-vendor `AcceleratorTopologyDetector` implementations for all 11 vendors (`nvidia`, `mthreads`, `thead`, `amd`, `hygon`, `ascend`, `metax`, `cambricon`, `iluvatar`, `intel`, `denglin`) plus `mock`, and Ascend V2 UB NIC affinity helper. |
| `pkg/devicemanager/exporter/` | Split `instanceCollector` and `rdmaCollector` registration, decoupled Ready-Pod `role.go` election started after `Manager.WaitForReady(ctx)` (skipping RDMA reads on non-elected Pods), and 15 `gpustack_rdma_*` Prometheus metric families. |
| `pkg/devicemanager/{option,config,manager,snapshot,topology_snapshot,cmd}.go` | Wire `--no-accelerator-metrics`, `--no-interface-metrics`, `--no-topology` CLI flags, `/topology/snapshot` HTTPS readout, conditional collector/poller registration, and `device-manager topology` CLI subcommand. |
| `api/worker/v1/devices.topology.go`, `pkg/worker/extensionapis/worker/devices*.go` | Protobuf-safe non-CRD `DevicesTopology` object and cluster-scoped read-only `worker.gpustack.ai/v1` `devices/<node>/topology` subresource proxying and merging node `device-manager` Pods. |
| `deploy/gpustack-operator/chart/` | Add `deviceManager.metrics.{accelerator,interface}.enabled` and `deviceManager.topology.enabled` values/schema/args (both hardware and mock DaemonSets), add `files/dashboards/rdma-observability.json`, wire `-dashboards-rdma` into `grafana-configmap.yaml` and `grafana-deployment.yaml`, and extend `ci/test-standalone-monitoring.sh`. |
| `docs/operate/observability.md`, `docs/reference/rdma-network-topology.md`, `docs/modules/rdma/operations.md`, `docs/reference/ascend-a5-matrix.md`, `docs/README.md` | Document opt-out controls, single-node topology subresource and CLI, `gpustack_rdma_*` Prometheus metrics, 4th RDMA Grafana dashboard, copy-ready Prometheus alerting rules, Ascend A5 UB boundaries, and index this spec in `docs/README.md`. |

### Code Style

Follow repository Go conventions: `snake_case` multi-word filenames, explicit error handling without panics for control flow, reuse helpers under `pkg/utils/`, plain concise comments without decorative symbols, and table-driven unit tests.

Real example from [pkg/device/topology_distance.go](../pkg/device/topology_distance.go):

```go
func (in TopologyDistance) String() string {
	switch in {
	case TopologyDistanceSelf:
		return "SELF"
	case TopologyDistanceLink:
		return "LINK"
	case TopologyDistancePIX:
		return "PIX"
	case TopologyDistancePXB:
		return "PXB"
	case TopologyDistancePHB:
		return "PHB"
	case TopologyDistanceNode:
		return "NODE"
	case TopologyDistanceSys:
		return "SYS"
	default:
		return "UNK"
	}
}
```

### Implementation Plan

Each task is a vertical tracer bullet with disjoint `Owns:` globs so parallel waves can execute concurrently without file conflicts. Checkpoints sit between waves (`T1` -> parallel wave `T2..T5` -> `T6` -> parallel wave `T7..T8` -> `T9`).

- [x] **T1 · Core topology, PCIe distance, and RDMA contracts (`pkg/device`)**
      Blocked by: None
      Owns: `pkg/device/topology_tier.go`, `pkg/device/topology_tier_test.go`, `pkg/device/topology_normalize.go`, `pkg/device/topology_normalize_test.go`, `pkg/device/pci_bdf.go`, `pkg/device/pci_bdf_test.go`, `pkg/device/pci_distance.go`, `pkg/device/pci_distance_linux.go`, `pkg/device/pci_distance_other.go`, `pkg/device/pci_distance_test.go`, `pkg/device/rdma_health.go`, `pkg/device/rdma_health_test.go`, `pkg/device/types.go`
      Gate: review
      Acceptance: `pkg/device` defines `TopologyTier`, `DistanceToTopologyTier`, `DeviceTopologyMatrix`, `NormalizedTopology`, `NormalizeTopology`, optional `AcceleratorTopologyDetector`, `NormalizePCIBDF`, symlink-confined `GetPCIDeviceDistance` / `ComputeGPUNICDistances` (`SELF`/`PIX`/`PXB`/`PHB`/`NODE`/`SYS`/`UNK` without modifying `BusDistance`), `RDMAPortInfo`, `RDMAPortCounters`, and the 13 canonical counter names; table-driven unit tests cover pair-bridged hosts, 0-active-lane NVSwitch degradation, partial-lane degradation, unpopulated `0` off-diagonal normalization, BDF validation, sysfs symlink confinement, and `numa_node = -1`.
      Verify: `CGO_ENABLED=1 go test -race -count=1 ./pkg/device/...`

- [x] **T2 · Linux RDMA physical port/13-counter reader and Generic Netlink `ethtool`**
      Blocked by: T1
      Owns: `pkg/devicemanager/detector/rdma_health.go`, `pkg/devicemanager/detector/rdma_health_linux.go`, `pkg/devicemanager/detector/rdma_health_other.go`, `pkg/devicemanager/detector/rdma_health_test.go`, `pkg/devicemanager/detector/ethtool_netlink.go`, `pkg/devicemanager/detector/ethtool_netlink_linux.go`, `pkg/devicemanager/detector/ethtool_netlink_other.go`, `pkg/devicemanager/detector/ethtool_netlink_test.go`
      Gate: review
      Acceptance: Read-only RDMA reader reuses `sysfsTree`, discovers physical `pci` and `ub` (`hrn5_*`) ports across states `0..5`, excludes virtual/parentless `rxe`/`siw` and SR-IOV VFs (`physfn`), resolves `netdev` preferring host `device/net` PF then falling back to `gid_attrs/ndevs/*` (skipping empty/`EINVAL` slots), scales IB 4-byte word counters (`x4`) vs Ethernet netdev (`x1`), maps missing/unreadable/`EOPNOTSUPP`/`UINT64_MAX` to `nil`, keeps all 3 FEC counters distinct, and implements pure-Go Generic Netlink `ethtool` TLV codec + batched locked-thread `setns(/proc/1/ns/net)` with 2s socket timeouts, `os.SameFile` netns check, and host `ifindex` verification (degrading silently on non-Linux or missing host `ifindex`).
      Verify: `CGO_ENABLED=1 go test -race -count=1 -run 'Test.*(RDMAHealth|RDMAPort|Ethtool|Netlink)' ./pkg/devicemanager/detector/...`

- [x] **T3 · Per-lane topology for NVIDIA, MThreads, and T-Head**
      Blocked by: T1
      Owns: `binding/nvml/library_device.go`, `binding/mtml/library_device.go`, `binding/hgml/library_device.go`, `pkg/devicemanager/detector/nvidia/topology.go`, `pkg/devicemanager/detector/nvidia/topology_test.go`, `pkg/devicemanager/detector/mthreads/topology.go`, `pkg/devicemanager/detector/mthreads/topology_test.go`, `pkg/devicemanager/detector/thead/topology.go`, `pkg/devicemanager/detector/thead/topology_test.go`
      Gate: review
      Acceptance: Thin exported `Device` methods in `binding/{nvml,mtml,hgml}` use lazy symbol lookup; NVIDIA, MThreads, and T-Head implement `device.AcceleratorTopologyDetector` with real per-lane remote-endpoint matching, NVSwitch/P2P/layout fallback, PCIe common-ancestor fallback, per-lane error isolation, and `nil` link counts on total lane-query failure; unit tests verify pair-bridged, NVSwitch 0-active, partial-lane degraded, and symbol-missing cases.
      Verify: `CGO_ENABLED=1 go test -race -count=1 ./binding/nvml/... ./binding/mtml/... ./binding/hgml/... ./pkg/devicemanager/detector/nvidia/... ./pkg/devicemanager/detector/mthreads/... ./pkg/devicemanager/detector/thead/...`

- [x] **T4 · Ascend DCMI V2 UB NIC affinity and topology for Ascend, AMD, and Hygon**
      Blocked by: T1
      Owns: `gen/binding/dcmi/**`, `binding/dcmi/**`, `binding/amdsmi/library_device.go`, `binding/rsmi/library_device.go`, `pkg/devicemanager/detector/ascend/topology.go`, `pkg/devicemanager/detector/ascend/topology_test.go`, `pkg/devicemanager/detector/amd/topology.go`, `pkg/devicemanager/detector/amd/topology_test.go`, `pkg/devicemanager/detector/hygon/topology.go`, `pkg/devicemanager/detector/hygon/topology_test.go`
      Gate: review
      Acceptance: `dcmiv2_get_topo_info_by_device_id_and_nic_name` is added to both `gen/binding/dcmi/dcmi_interface_api_v2.h` and `gen/binding/dcmi/dcmi_wrapper_api.def` and regenerated into `binding/dcmi/` via `make generate dcmi` with `binding/dcmi/wrapper_def_test.go` passing; `binding/dcmi/const_static.go` defines V2 `TOPO_TYPE_UB = 8`, `TOPO_TYPE_BUTT_V2 = 9`, `TOPO_TYPE_MAX = 10`; Ascend implements V1 `GetTopoInfo` (`8 -> UNK`), V2 `ub` fabric pairwise `UB` + `GetTopoInfoByNicName` (`8 -> UB`, `9/10/err -> UNK`), and sysfs PCIe fallback; AMD and Hygon implement `amdsmi`/`rsmi` XGMI + PCIe topology with unit tests.
      Verify: `CGO_ENABLED=1 go test -race -count=1 ./binding/dcmi/... ./binding/amdsmi/... ./binding/rsmi/... ./pkg/devicemanager/detector/ascend/... ./pkg/devicemanager/detector/amd/... ./pkg/devicemanager/detector/hygon/...`

- [x] **T5 · Topology detectors for MetaX, Cambricon, Iluvatar, Intel, Denglin, and Mock**
      Blocked by: T1
      Owns: `binding/mxsml/library_device.go`, `binding/cndev/library_device.go`, `binding/ixml/library_device.go`, `pkg/devicemanager/detector/metax/topology.go`, `pkg/devicemanager/detector/metax/topology_test.go`, `pkg/devicemanager/detector/cambricon/topology.go`, `pkg/devicemanager/detector/cambricon/topology_test.go`, `pkg/devicemanager/detector/iluvatar/topology.go`, `pkg/devicemanager/detector/iluvatar/topology_test.go`, `pkg/devicemanager/detector/intel/topology.go`, `pkg/devicemanager/detector/intel/topology_test.go`, `pkg/devicemanager/detector/denglin/topology.go`, `pkg/devicemanager/detector/denglin/topology_test.go`, `pkg/devicemanager/detector/mock/topology.go`, `pkg/devicemanager/detector/mock/topology_test.go`
      Acceptance: Thin exported `Device` topology helpers are added in `binding/{mxsml,cndev,ixml}`; MetaX, Cambricon, Iluvatar, Intel, Denglin, and Mock implement `device.AcceleratorTopologyDetector` using vendor queries where exposed and `pkg/device` sysfs PCIe distance fallback elsewhere; Mock produces deterministic multi-device topology for CPU-only CI.
      Verify: `CGO_ENABLED=1 go test -race -count=1 ./binding/mxsml/... ./binding/cndev/... ./binding/ixml/... ./pkg/devicemanager/detector/metax/... ./pkg/devicemanager/detector/cambricon/... ./pkg/devicemanager/detector/iluvatar/... ./pkg/devicemanager/detector/intel/... ./pkg/devicemanager/detector/denglin/... ./pkg/devicemanager/detector/mock/...`

- [x] **T6 · `device-manager` opt-out controls, RDMA Prometheus exporter, `/topology/snapshot`, and CLI**
      Blocked by: T2, T3, T4, T5
      Owns: `pkg/devicemanager/option.go`, `pkg/devicemanager/config.go`, `pkg/devicemanager/manager.go`, `pkg/devicemanager/snapshot.go`, `pkg/devicemanager/topology_snapshot.go`, `pkg/devicemanager/topology_snapshot_test.go`, `pkg/devicemanager/cmd.go`, `pkg/devicemanager/detector/option.go`, `pkg/devicemanager/detector/config.go`, `pkg/devicemanager/detector/detector.go`, `pkg/devicemanager/detector/detector_test.go`, `pkg/devicemanager/detector/topology_snapshot.go`, `pkg/devicemanager/detector/topology_snapshot_test.go`, `pkg/devicemanager/exporter/**`
      Gate: review
      Acceptance: `--no-accelerator-metrics`, `--no-interface-metrics`, and `--no-topology` default to `false`; `--no-accelerator-metrics` skips `MonitorAccelerator`, `collectSlices`, `curDeviceKeys` diff (preserving `reportFailed` immediate retry and `detectEveryNMonitorRounds` floor), kubelet polling, and `instanceCollector` registration (zero `gpustack_instance_*`/`gpustack_accelerator_*` leakage); `--no-interface-metrics` skips RDMA counter sampling and `rdmaCollector` registration while keeping RDMA allocation active; decoupled `role.go` election runs after `Manager.WaitForReady(ctx)` and non-elected Pods skip RDMA sampling; elected Pod exports all 15 `gpustack_rdma_*` metric families from memory only; mock mode isolates RDMA counter reads from host `/sys`; outer detect pass refreshes cached per-manufacturer topology and `(adapter, port)`-keyed RDMA affinities served on HTTPS `/topology/snapshot` (`--no-topology` skips queries and returns empty `200`); `gpustack-operator device-manager topology` prints YAML/JSON output.
      Verify: `CGO_ENABLED=1 go test -race -count=1 ./pkg/devicemanager/...`

- [x] **T7 · `worker.gpustack.ai/v1` `devices/<node>/topology` subresource and API codegen**
      Blocked by: T6
      Owns: `api/worker/v1/devices.topology.go`, `api/worker/v1/zz_generated.*.go`, `api/worker/v1/generated.pb.go`, `api/worker/v1/generated.proto`, `pkg/kubeclients/**`, `pkg/worker/extensionapis/worker/devices.go`, `pkg/worker/extensionapis/worker/devices.topology.go`, `pkg/worker/extensionapis/worker/devices.topology_test.go`
      Gate: review
      Acceptance: Non-CRD `DevicesTopology` uses protobuf-safe wrapper structs (`TopologyDistanceRow`, `TopologyStringRow`, `TopologyDevicePair`) and fixed-width ints; `make generate` succeeds cleanly with zero diff on `api/worker/v1alpha1/devices.go` and `api/worker/v1/devices.go`; cluster-scoped `GET /apis/worker.gpustack.ai/v1/devices/<node>/topology` returns `404` for unknown node, deduplicates Ready non-terminating Pods per `gpustack.ai/manufacturer` (including `mock`), bounds timeout and body bytes, returns `503` when Ready Pods exist but every fetch fails, and merges sorted per-manufacturer topologies + `(adapter, port)`-keyed RDMA affinities with one deduplicated `rdmaPorts` list.
      Verify: `CGO_ENABLED=1 go test -race -count=1 ./api/worker/v1/... ./pkg/worker/extensionapis/worker/...`

- [x] **T8 · Helm opt-out values, 4th RDMA Grafana dashboard, and chart tests**
      Blocked by: T6
      Owns: `deploy/gpustack-operator/chart/values.yaml`, `deploy/gpustack-operator/chart/values.schema.json`, `deploy/gpustack-operator/chart/README.md`, `deploy/gpustack-operator/chart/templates/device-manager/daemonset.yaml`, `deploy/gpustack-operator/chart/templates/monitoring/grafana-configmap.yaml`, `deploy/gpustack-operator/chart/templates/monitoring/grafana-deployment.yaml`, `deploy/gpustack-operator/chart/files/dashboards/rdma-observability.json`, `deploy/gpustack-operator/chart/ci/test-standalone-monitoring.sh`
      Gate: review
      Acceptance: `deviceManager.metrics.{accelerator,interface}.enabled` and `deviceManager.topology.enabled` default to `true`, emit exact `--no-*` args in both hardware and mock DaemonSet branches when `false`, and pass `make generate chart`; `files/dashboards/rdma-observability.json` (`GPUStack RDMA Networking`, UID `gpustack-rdma-observability`, `schemaVersion: 39`, `uid: prometheus`) renders into `-dashboards-rdma` mounted at `/etc/dashboards/rdma`, uses `topk by (node, adapter, port, link_layer) (1, gpustack_rdma_port_info)` on `group_left` joins, and passes updated `ci/test-standalone-monitoring.sh` (parsing RDMA metric descriptors) and `make lint chart`.
      Verify: `bash deploy/gpustack-operator/chart/ci/test-standalone-monitoring.sh && make lint chart`

- [ ] **T9 · Documentation, Prometheus alerting rules, shared index, and final lint gate**
      Blocked by: T7, T8
      Owns: `docs/operate/observability.md`, `docs/reference/rdma-network-topology.md`, `docs/modules/rdma/operations.md`, `docs/reference/ascend-a5-matrix.md`, `docs/README.md`, `specs/2026-12-25-single-node-topology-and-rdma-link-health.md`
      Acceptance: Docs cover the 3 opt-out controls, `devices/<node>/topology`, `device-manager topology` CLI, 15 `gpustack_rdma_*` metric families, 4th `rdma` Grafana dashboard, copy-ready Prometheus alerting rules (`GPUStackNodeRDMALinkFlapping`, `GPUStackNodeRDMAUncorrectableFEC` with `topk(...)` RHS), and Ascend A5 UB affinity/counter boundaries; this spec is indexed in `docs/README.md`; all lint and package test gates pass cleanly.
      Verify: `make lint && make lint chart && make lint docs && CGO_ENABLED=1 go test -race -count=1 ./binding/... ./pkg/device/... ./pkg/devicemanager/... ./pkg/worker/extensionapis/worker/...`

### Test Plan
[x] I/we understand the owners of the involved components may require updates to existing tests to make this code solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates
- Extend [deploy/gpustack-operator/chart/ci/test-standalone-monitoring.sh](../deploy/gpustack-operator/chart/ci/test-standalone-monitoring.sh) to parse exported `gpustack_rdma_*` descriptors from the RDMA collector file (adding `_RDMANamespace` to `ns_map`), validate the 4th `-dashboards-rdma` ConfigMap and `/etc/dashboards/rdma` mount, and assert `--no-*` flag rendering across both hardware and mock DaemonSets.
- Preserve [binding/dcmi/wrapper_def_test.go](../binding/dcmi/wrapper_def_test.go) unchanged as the mechanical ABI guard verifying that `gen/binding/dcmi/dcmi_interface_api_v2.h` and `binding/dcmi/dcmi_wrapper_api.def` match parameter-for-parameter.

#### Unit tests
Every added unit of code must have deterministic, table-driven unit-test coverage running cleanly on `darwin/arm64` and `linux/amd64` with `-race`:
- `pkg/device`: `2026-12-25` - `>= 90%` (`NormalizeTopology` for pair-bridged, NVSwitch 0-active, partial-lane degraded, and unpopulated `0` off-diagonal cases; `NormalizePCIBDF` valid/invalid inputs; `GetPCIDeviceDistance` / `ComputeGPUNICDistances` for `SELF`, `PIX`, `PXB`, `PHB`, `NODE`, `SYS`, `UNK`, symlink-escape rejection, and `numa_node = -1`; `RDMAPortInfo` and `RDMAPortCounters` helpers).
- `binding/dcmi` (and `binding/{nvml,mtml,hgml,amdsmi,rsmi,mxsml,cndev,ixml}`): `2026-12-25` - `>= 80%` on new wrapper helpers (`TestWrapperDefCoversV2Header`, `TestWrapperDefParametersMatchV2Header`, `TestWrapperDefCallArgsFollowDeclarationOrder`, `GetTopoInfoByNicName` symbol-present and `ERROR_FUNCTION_NOT_FOUND` degradation).
- `pkg/devicemanager/detector`: `2026-12-25` - `>= 85%` (`Detector.Start` under `--no-accelerator-metrics` proving zero monitor calls, zero round-0 re-detect storm, immediate retry on `reportFailed`, and active RDMA/interface/floor triggers; `--no-topology` proving zero topology queries and valid empty `200` `/topology/snapshot`; RDMA physical port/13-counter fixtures for InfiniBand `x4`, RoCEv2 Ethernet `x1`, UB `hrn5_*`, host PF priority vs `gid_attrs/ndevs` fallback with `EINVAL`/empty slots, `ub-host-device-cni` missing host `ifindex`, SR-IOV VF and `rxe`/`siw` exclusion, `UINT64_MAX` -> `nil`, strict separation of 3 FEC counters, Generic Netlink `ethtool` TLV encode/decode, netns `ifindex` mismatch/`setns` EPERM degradation, and mock-mode host `/sys` isolation).
- `pkg/devicemanager/detector/<vendor>` (all 11 vendors + `mock`): `2026-12-25` - `>= 80%` (per-lane remote-endpoint matching and error isolation for NVIDIA/MThreads/T-Head; Ascend V1 `8 -> UNK` vs V2 `ub` fabric + `GetTopoInfoByNicName` `8 -> UB` and `9/10 -> UNK`; AMD/Hygon XGMI; MetaX/Cambricon/Iluvatar/Intel/Denglin PCIe fallback; Mock deterministic topology).
- `pkg/devicemanager/exporter`: `2026-12-25` - `>= 85%` (all 4 combinations of `--no-accelerator-metrics` x `--no-interface-metrics`, zero leakage of `gpustack_instance_metrics_collector_*` when accelerator metrics are disabled, decoupled `role.go` single-exporter election on multi-vendor nodes, zero RDMA reads on non-elected Pods, 15 `gpustack_rdma_*` metric families, immutable 4-label key vs `port_info` metadata, and `nil` counter omission).
- `pkg/worker/extensionapis/worker`: `2026-12-25` - `>= 85%` (`devices/<node>/topology` cluster-scoped GET: `404` on unknown node, multi-vendor merge with rolling-update duplicate Ready Pod deduplication, `(adapter, port)`-keyed per-manufacturer RDMA affinities with deduplicated `rdmaPorts`, `mock` Pod fallback, partial fetch degradation vs `503` when all Ready Pods fail, response byte cap enforcement, and `api/worker/v1.DevicesTopology` Protobuf round-trip marshal/unmarshal).

#### Integration tests
- Helm chart template and standalone monitoring suite (`bash deploy/gpustack-operator/chart/ci/test-standalone-monitoring.sh` and `make lint chart`): verify default values emit no `--no-*` flags, disabling each of the 3 switches emits the exact `--no-*` flag on both hardware and mock DaemonSets, `rdma-observability.json` passes UID/datasource/metric/PromQL `topk(...)` checks, and `-dashboards-rdma` ConfigMap + `/etc/dashboards/rdma` mount render cleanly.
- Codegen contract check (`make generate` and `make generate dcmi`): verify zero diff on `api/worker/v1alpha1/devices.go` and `api/worker/v1/devices.go` CRDs while `DevicesTopology` deepcopy/protobuf/clientset and `binding/dcmi/dcmi.go` stay clean under `git diff`.
- CLI integration check: invoke `gpustack-operator device-manager topology --mock-devices-file <fixture>` and verify valid YAML/JSON output with deterministic mock topology.

#### e2e tests
- Local `darwin/arm64` runs unit, chart, and codegen integration checks only because Linux `unix.Setns(/proc/1/ns/net)`, `AF_NETLINK` `ethtool`, and vendor GPU/NPU drivers are Linux-only.
- **Kind mock E2E (`gpustack-operator-e2e` on Linux CI)**: deploy chart with mock `device-manager` and `observability.standaloneMonitoring.enabled=true`; verify `kubectl get --raw /apis/worker.gpustack.ai/v1/devices/<node>/topology` returns merged mock topology, Prometheus scrapes `device-manager` `/metrics`, Grafana loads all 4 module folders (`forger`, `devices`, `instances`, `rdma`), and toggling `deviceManager.metrics.{accelerator,interface}.enabled=false` and `deviceManager.topology.enabled=false` stops the corresponding series/snapshots without breaking `Devices` reporting or scheduling.
- **Hardware Linux node verification (manual / nightly hardware CI)**: on a Linux host with physical InfiniBand/RoCE NICs (and an Ascend A5 node with `hrn5_*` + `ub-host-device-cni`), verify `device-manager` running with `hostNetwork: false` reads host-netns Generic Netlink `ethtool` FEC/PHY counters without errors, skips container-moved `ens*` netdevs cleanly while preserving `netdev` metadata, and reports `UB` affinity for `hrn5_*`.

## Alternatives

- **Persist single-node topology and/or RDMA counters in `Devices` CRD (`v1alpha1`/`v1`)**: Rejected because [api/worker/v1/devices.go](../api/worker/v1/devices.go) directly aliases `v1alpha1.Devices`, locking every new field into a public `v1` schema, bloating cluster-wide `List`/`Watch` caches with N×N matrices, and causing continuous etcd writes from ticking counters or link flaps.
- **Single coarse `--no-metrics` flag instead of independent `--no-accelerator-metrics` / `--no-interface-metrics` / `--no-topology` flags**: Rejected because clusters commonly run a specialized RDMA exporter (such as Mellanox or MindCluster `dpu-exporter`) while keeping `device-manager` GPU metrics, or run DCGM Exporter while keeping `device-manager` RDMA link-health metrics.
- **Name the network telemetry flag `--no-rdma-metrics` instead of `--no-interface-metrics`**: Rejected because `gpustack-operator`'s top-level resource vocabulary pairs `accelerator` with `interface` (`Devices.spec.groups[].accelerators` / `Devices.spec.interfaces`, `resources.accelerator` / `resources.interface`); naming it `--no-interface-metrics` avoids flag fragmentation if non-RDMA interface telemetry is added later.
- **Skip Generic Netlink `ethtool` whenever `/proc/self/ns/net != /proc/1/ns/net` (strict `runtime#72` copy)**: Rejected because `device-manager` runs with `hostNetwork: false` by design, which would drop standard 802.3 FEC and ETH_PHY PCS counters on every default Kubernetes deployment for RoCE NICs.
- **Enable `hostNetwork: true` on `device-manager` DaemonSet**: Rejected because mixed-vendor nodes run multiple `device-manager` Pods sharing `--secure-port=32443` (causing host port bind collisions) and rely on Pod `NetworkPolicy` and per-Pod `podIP` routing.
- **Implement only NVIDIA, MThreads, and T-Head vendor topology in phase 1**: Rejected because the other vendor bindings are already generated in [binding](../binding/), and leaving Ascend/AMD/Hygon/MetaX on PCIe fallback would invert high-speed interconnect proximity (`HCCS`/`UB`/`XGMI` misreported as `SYS`).
- **Invoke `hinicadm5` and `rdma` CLI binaries for Huawei UB Host RoCE counters**: Rejected to preserve the zero-CLI-subprocess security and latency boundary; proprietary DPU card counters remain owned by MindCluster `dpu-exporter`.

## Open Questions

None. All scope, API surface, opt-out controls, netns handling, multi-vendor coverage, Prometheus contract, Grafana dashboard, and Ascend UB alignment decisions are resolved above.
