# Spec: Kunlunxin, Biren, and Enflame Device Manager Integration

Status: Building
Blocked on: Implementation of T1 through T8 and verification via local lint, Linux amd64 CGO unit tests, and chart/mock e2e checks before promoting Status to Shipped.
Type: Feature

## Summary

Add Kunlunxin XPU, Biren GPU, and Enflame GCU as the twelfth, thirteenth, and fourteenth known accelerator manufacturers in `gpustack-operator`. Each manufacturer integrates end to end across Node Feature Discovery (NFD), generated CGO `dlopen` bindings (`binding/xpuml`, `binding/brml`, `binding/efml`), per-node `device-manager` detection, metrics monitoring aligned with the shared Prometheus exporter, whole-card and shared allocation (`Exclusive`, `Shared`, `Visibility`), external device-plugin reuse (`External` mode with optional Pattern A/B shared mapping), high-signal read-only `preflight` checks for future hardware validation, Helm chart packaging, CPU mock presets, and operator documentation. Because none of the three accelerators is available in CI hardware today, Phase 1 delivers verified whole-card and shared contracts while leaving lean, targeted `preflight` probes to validate real-hardware behavior and Phase 2 slicing or partitioning readiness when machines arrive.

## Motivation

### Goals

- Onboard Linux nodes carrying Kunlunxin XPUs (P800 PCIe, P800 OAM, P800 Pro, and P900 OAM), Biren GPUs (BR104 / BR100 series), and Enflame GCUs (S60 / S60G / T20 / i20 / GCU200–400 series) through the standard NFD → Device Manager → `Devices` → `ResourceFlavor` / `ClusterQueue` / `LocalQueue` / `AcceleratorType` / `InstanceType` scheduling chain.
- Support both GPUStack-managed whole-card and shared allocations (`Exclusive`, `Shared`, and legacy `Visibility`) and `External` mode reuse of vendor device plugins (`xpu-device-plugin`, Biren `k8s-device-plugin`, and Enflame `gcushare` / whole-card plugins) with Pattern A/B external shared mapping.
- Align card-level telemetry (memory total/used/utilization, compute utilization, temperature, power draw, health) and supported per-process telemetry (`AcceleratorProcessDetector`) with [`pkg/devicemanager/exporter/collector.go`](../pkg/devicemanager/exporter/collector.go) so node metrics, `Instance` metrics, and the Devices Grafana dashboard work uniformly across all fourteen manufacturers.
- Generalize NFD class-scoped PCI matching from Intel to handle Kunlunxin's dual PCI vendor IDs (`1d22`, `2057`) and PCI class `0780` without letting non-accelerator `0780` devices (such as Intel Management Engine) or Baidu `1d22` NICs trigger `feature.gpustack.ai/acceleratable=true`.
- Keep container-runtime requirements explicit and fail-fast: Enflame uses `RuntimeClass` `enflame` (`runtimeInjectsDriver: true`, `runtimeInjectsDevices: true`) with clear operator guidance to install and configure `enflame-container-toolkit`; Kunlunxin and Biren inject host `/dev` nodes directly and require no `RuntimeClass`.
- Provide focused, read-only `AcceleratorPreflighter` checks and simulated `PreflightResponder` checks for all three manufacturers so operators can validate host assumptions and Phase 2 slicing/partitioning readiness with a single `device-manager preflight` pass on real hardware.
- Maintain full parity across Helm chart mode, image mode, CPU-only mock presets (`mockspec`), unit-resource presets, and operator documentation.

### Non-Goals

- **Phase 1 logical slicing (`.sliced`)**: Deferred to Phase 2.
  - **Biren**: Neither the official Biren plugin nor HAMi provides a compute/memory soft-slicing API.
  - **Enflame**: Legacy environment-variable soft-slicing (`ENFLAME_CONTAINER_SUB_CARD`, `ENFLAME_CONTAINER_USABLE_PROCESSOR`, `ENFLAME_CONTAINER_USABLE_GLOBAL_MEM`) was removed from the main allocation path in Enflame `gcushare` v3.6.5 in favor of Dynamic Resource Slicing (DRS). Advertising `.sliced` without hardware confirmation risks silent isolation failure.
  - **Kunlunxin**: `xpuml.h` exposes cXPU APIs (`xpumlDeviceCreateCxpuInstance`, `xpumlDeviceSetCxpuInstanceCoreLimit`, `xpumlDeviceSetCxpuInstanceMemoryLimit`), but the container-side binding protocol for `instanceId` (`XPUML_CXPU_INST_ID_LEN = 12`) and `CXPU_*` variables is unverified on hardware. Phase 1 probes cXPU readiness in `preflight` only.
- **Phase 1 hardware partitioning (`.partitioned`)**: Deferred; none of the three manufacturers registers a `partitionKind` in Phase 1.
  - **Biren SVI and Kata virtualization**: Biren SVI / SR-IOV virtualization is primarily tied to Kata / VFIO container allocation and host-static whole-card splitting (`brmlDeviceSetSVIMode`). Cross-vendor Kata / SVI / SR-IOV allocation is out of scope for this spec and will be designed uniformly across manufacturers later; Phase 1 targets whole-card `runc` Biren GPUs only and adds no SVI sub-instance enumeration or SVI preflight alignment.
  - **Enflame DRS**: Public `efml.h` exposes read-only DRS/MIG mode queries (`efmlDeviceGetDrsMode`, `efmlDeviceGetMigMode`) with no C create/destroy API; official `gcushare` executes `efsmi --drs --create-instance` via shell. Phase 2 will evaluate DRS once hardware and C-library/CLI policy are verified.
  - **Kunlunxin SR-IOV VF**: P800 OAM SR-IOV splits a physical function via host sysfs `sriov_numvfs` (2 or 4 VFs), which is a host-pool operation rather than per-Pod Allocate-time carving.
- **Bundling vendor `.so` libraries in the operator image**: All three vendors load their management library from the host (`hostPath` mount for Kunlunxin and Biren; `enflame` container runtime injection for Enflame). No `vendor-libs` Dockerfile stage or Loopwright auto-sync domain is added.
- **Executing vendor CLIs (`xpu-smi`, `brsmi`, `efsmi`) during detection or monitoring**: Detection and monitoring use CGO `dlopen` bindings only, matching every other binding-based manufacturer in this repository.
- **Multi-node collective transport or serving-engine extensions**: Kunlunxin XDR (`/dev/xdrdrv`) and BKCL multi-node env wiring, vendor-specific KV-transfer connectors, `ModelTransfer` source workers, `ModelForger` kernel forging, and `Scaling` capacity priors are out of scope for Phase 1.
- **CDI injection channel (`cdi-annotations`)**: None of the three manufacturers enables CDI allocation in Phase 1. Direct device-node injection covers Kunlunxin and Biren, and `ENFLAME_VISIBLE_DEVICES` covers Enflame.

## Proposal

Introduce `biren`, `enflame`, and `kunlunxin` across `pkg/nodefeature`, `binding/{brml,efml,xpuml}`, `pkg/devicemanager/{detector,allocator,preflight,mockspec}`, `pkg/worker/kuberess`, the Helm chart, and operator documentation. Keep all eleven existing manufacturers' NFD rules, node selectors, RuntimeClasses, and defaults unchanged.

### User Stories

#### Story 1 — Hardware Discovery and Scheduling Chain
As a cluster operator, I want `gpustack-operator` to discover Kunlunxin, Biren, and Enflame accelerators on Linux nodes and publish their model, VRAM, driver version, PCI/NUMA topology, and health into `Devices`, `AcceleratorType`, `InstanceType`, and Kueue queues, so that all three hardware pools coexist cleanly with existing vendors and CPU-only nodes.

#### Story 2 — Exclusive and Shared Allocation
As a cluster user, I want to request `kunlunxin.com/xpu`, `birentech.com/gpu`, or `enflame.com/gcu` (in exclusive or shared mode) from `Pod`, `Instance`, and `ModelDeployment` workloads without manually wiring host device paths, so that training and inference containers launch reliably on granted cards.

#### Story 3 — Aligned Metrics Exporter and Health Isolation
As a cluster operator, I want `device-manager` to collect per-card memory usage, compute utilization, temperature, power draw, health state, and supported per-process usage for all three vendors and publish them through the existing Prometheus exporter and Grafana dashboards, so that I monitor node and `Instance` accelerator usage uniformly and isolate faulty cards.

#### Story 4 — External Device-Plugin Reuse
As a cluster operator running vendor device plugins (`xpu-device-plugin`, Biren `k8s-device-plugin`, or Enflame `gcushare`), I want to disable GPUStack's managed allocator per manufacturer (`global.manufacturers.<mfr>.allocator.enabled=false`) and optionally map external shared pools, so that I reuse the vendor plugin while keeping GPUStack discovery, metrics, topology, and scheduling active.

#### Story 5 — Chart Installation, RuntimeClass Guidance, Preflight, and Docs
As an operator and contributor, I want Helm chart values, `RuntimeClass` rendering, `mockspec` presets, focused `preflight` checks, and vendor prerequisite docs to cover all three manufacturers, so that I know when to install a vendor container runtime (Enflame), validate real nodes on first bring-up with `device-manager preflight`, and test scheduling without hardware.

### Core Features & Acceptance Criteria

#### 1. Manufacturer Identity, Multi-Vendor NFD Scoping, and Helm Chart Parity

- Register three new manufacturers in [`pkg/nodefeature/knowns.go`](../pkg/nodefeature/knowns.go) with standard `GPUSTACK_<MANUFACTURER>_*` environment overrides:

| Manufacturer | Constant | PCI Vendor ID(s) | PCI Class Prefixes | Resource Name | Runtime Name | `runtimeInjectsDriver` | `runtimeInjectsDevices` | Partition Kind |
|---|---|---|---|---|---|---|---|---|
| `biren` | `ManufacturerBiren` | `"1ee0"` | default (`02,03,0b,12`) | `birentech.com/gpu` | `""` | `false` | `false` | `""` |
| `enflame` | `ManufacturerEnflame` | `"1e36"` | default (`02,03,0b,12`) | `enflame.com/gcu` | `"enflame"` | `true` | `true` | `""` |
| `kunlunxin` | `ManufacturerKunlunxin` | `"1d22,2057"` | scoped (`0780,03,0b,12`) | `kunlunxin.com/xpu` | `""` | `false` | `false` | `""` |

- **Multi-vendor PCI support in [`pkg/nodefeature/knowns.go`](../pkg/nodefeature/knowns.go)**:
  - Keep `GetPciVendorID(manufacturer)` backward compatible (returning the raw configured string) and add `GetPciVendorIDs(manufacturer) []string` (splitting comma-separated vendor IDs, trimming whitespace, deduplicating, preserving deterministic order).
  - Update `GetAcceleratablePciVendorIDs()` to return all individual vendor IDs across known manufacturers.
  - Add helpers `GetNfdPciClassWhitelist() []string` (union of `DefaultPciClassPrefixes` and per-manufacturer scoped class prefixes, deduplicated and sorted) and `RequiresScopedPciPresenceLabel(manufacturer) bool` (returning `true` whenever a manufacturer has non-default class prefixes OR multiple PCI vendor IDs — `intel` and `kunlunxin`).
- **NFD PCI class whitelist and `gpustack-cpu-info` (`ScopedRules`)**:
  - Add `"0780"` (exact 4-hex-digit subclass prefix for PCI "Other communication controller") to `node-feature-discovery.worker.config.sources.pci.deviceClassWhitelist` in [`deploy/gpustack-operator/chart/values.yaml`](../deploy/gpustack-operator/chart/values.yaml), and update [`pkg/worker/kuberess/chart_test.go`](../pkg/worker/kuberess/chart_test.go) to enforce parity against `nodefeature.GetNfdPciClassWhitelist()`.
  - Do **not** add `"0780"` or `"07"` to `DefaultPciClassPrefixes` (`["02", "03", "0b", "12"]`). Only Kunlunxin matches `^0780`, so Intel Management Engine (`0780:8086`) and other non-Kunlunxin `0780` devices never match `has-acceleratable-devices` and never corrupt CPU-only nodes.
  - Generalize `scopedPciRule` in [`pkg/worker/kuberess/apps_nfd_node_feature_rule.go`](../pkg/worker/kuberess/apps_nfd_node_feature_rule.go) from `VendorID string` to `VendorIDs []string`. For `kunlunxin`, render a scoped rule matching `class InRegexp ["^0780", "^03", "^0b", "^12"]` and `vendor In ["1d22", "2057"]`, emitting `feature.gpustack.ai/pci-kunlunxin.present: "true"` and `has-acceleratable-devices: "true"`. Keep `1d22` NICs (`class 02`) excluded.
  - `biren` (`1ee0`) and `enflame` (`1e36`) flow through `DefaultPciVendorIDs` and use standard `feature.node.kubernetes.io/pci-1ee0.present: "true"` and `feature.node.kubernetes.io/pci-1e36.present: "true"` selectors.
- **Helm chart [`deploy/gpustack-operator/chart/values.yaml`](../deploy/gpustack-operator/chart/values.yaml) and [`daemonset.yaml`](../deploy/gpustack-operator/chart/templates/device-manager/daemonset.yaml)**:
  - Add `global.manufacturers.biren`, `global.manufacturers.enflame`, and `global.manufacturers.kunlunxin` with full `allocator` (`enabled: null`, `external.shared.enabled: false`, `external.shared.resourceName: ""`) blocks.
  - Render `RuntimeClass` `enflame` (handler `enflame`) via [`runtimeclass.yaml`](../deploy/gpustack-operator/chart/templates/device-manager/runtimeclass.yaml). Do **not** render `RuntimeClass` objects for `biren` or `kunlunxin`.
  - In [`daemonset.yaml`](../deploy/gpustack-operator/chart/templates/device-manager/daemonset.yaml):
    - Select `feature.gpustack.ai/pci-<manu>.present: "true"` whenever `or (eq $manu "intel") (eq $manu "kunlunxin") (contains "," ($identity.pciVendorID | toString))` so overriding any vendor's `pciVendorID` to comma-separated IDs never generates an invalid Kubernetes label key. Key `TestChartDeviceManagerPlacementSelectors` in [`pkg/worker/kuberess/chart_test.go`](../pkg/worker/kuberess/chart_test.go) off `nodefeature.RequiresScopedPciPresenceLabel(manu)`.
    - For `enflame`: attach `runtimeClassName: enflame` (via `runtimeInjectsDriver: true`) and set `ENFLAME_VISIBLE_DEVICES=all` and `ENFLAME_DRIVER_CAPABILITIES=utility` (overridable by `deviceManager.env`, matching NVIDIA/Denglin precedence) so `enflame-container-toolkit` injects `libefml.so` and devices without hostPath library mounts.
    - For `kunlunxin`: mount host `/usr/local/xpu` read-only (`DirectoryOrCreate`) at `/usr/local/xpu`.
    - For `biren`: mount host `/usr/local/birensupa` read-only (`DirectoryOrCreate`) at `/usr/local/birensupa`. Never bind-mount host `/usr/lib` onto container `/usr/lib`.
  - Regenerate `values.schema.json` and chart `README.md` via `make generate chart`, and update [`pkg/worker/kuberess/chart_test.go`](../pkg/worker/kuberess/chart_test.go) for 14-manufacturer parity and manufacturer-subset rendering.

#### 2. Generated CGO `dlopen` Bindings (`binding/xpuml`, `binding/brml`, `binding/efml`)

Generate all three bindings through `gen/binding/<lib>/` and [`hack/generate.sh`](../hack/generate.sh) (adding `brml`, `efml`, and `xpuml` to the `c-for-go-c99` branch so C99 types such as `bool` and `<stdint.h>` parse cleanly) using [`binding/dl`](../binding/dl/dl.go) for runtime `dlopen` with zero link-time vendor dependencies, Linux and Darwin CGO `LDFLAGS`, `IsAPIUnavailable()` error classification, and compiled fake-library unit tests on Linux `amd64`:

- **`binding/xpuml` (Kunlunxin, `libxpuml.so.1`)**:
  - Sourced from Kunlunxin XRE 5.0.21.47 `include/xpu/xpuml.h`.
  - Search order: `XPUML_LIB_PATH` override, `/usr/local/xpu/so/libxpuml.so.1`, `/usr/local/xpu/lib64/libxpuml.so.1`, `libxpuml.so.1`, `libxpuml.so`, and `/host/usr/lib/...` fallback.
  - Bound symbols: `xpumlInit`, `xpumlShutdown`, `xpumlErrorString`, `xpumlSystemGetDriverVersion`, `xpumlDeviceGetCount`, `xpumlDeviceGetHandleByIndex`, `xpumlDeviceGetName`, `xpumlDeviceGetUUID`, `xpumlDeviceGetMinorNumber`, `xpumlDeviceGetPciInfo`, `xpumlDeviceGetMemoryInfo` (128-byte `xpumlMemory_t` with `totalGlobalMemory`/`usedGlobalMemory`), `xpumlDeviceGetUtilizationRates` (128-byte `xpumlUtilization_t` with `xpu`/`memory`), `xpumlDeviceGetTemperature`, `xpumlDeviceGetPowerUsage`, `xpumlDeviceGetState`, `xpumlDeviceGetTotalEccErrors`, `xpumlDeviceGetComputeRunningProcesses` (128-byte `xpumlProcessInfo_t` with `pid`/`usedGlobalMemory`/`root_ns_pid`), `xpumlDeviceGetHostVxpuMode`, `xpumlDeviceGetCxpuMaxInstanceCount`, `xpumlDeviceGetCxpuCoreInfo`, and `xpumlDeviceGetCxpuMemoryInfo`.
- **`binding/brml` (Biren, `libbiren-ml.so.1`)**:
  - Sourced from Biren open-source `go-brml` `brml/brml.h` ([BirenTechnology/go-brml](https://gitcode.com/BirenTechnology/go-brml)).
  - Search order: `BRML_LIB_PATH` override, `/usr/local/birensupa/driver/biren-smi/lib/libbiren-ml.so.1`, `libbiren-ml.so.1`, `libbiren-ml.so`, and `/host/usr/lib/libbiren-ml.so.1` fallback.
  - Bound symbols: `brmlInit`, `brmlShutdown`, `brmlErrorString`, `brmlSystemGetDriverVersion`, `brmlDeviceGetCount`, `brmlDeviceGetHandleByIndex`, `brmlDeviceGetGpuInfo`, `brmlDeviceGetUUID`, `brmlDeviceGetPciInfo`, `brmlDeviceGetNodeId`, `brmlDeviceGetMinorNumber`, `brmlDeviceGetMemoryInfo`, `brmlDeviceGetUtilizationRates`, `brmlDeviceGetTemperature`, `brmlDeviceGetPowerUsage`, `brmlDeviceGetHealthStatus`, `brmlDeviceGetComputeRunningProcessesV2` (with `brmlDeviceGetComputeRunningProcesses` fallback), and `brmlDeviceGetProcessUtilization`.
- **`binding/efml` (Enflame, `libefml.so`)**:
  - Sourced from Enflame open-source `gcu-exporter` `vendor/go-eflib/efml/efml.h` ([EnflameTechnology/gcu-exporter](https://gitcode.com/EnflameTechnology/gcu-exporter)). Configure `gen/binding/efml/config.yaml` `PtrTips`, `MemTips`, and `Rules` to match both `^Efml` and `^efml` symbol prefixes.
  - Search order: `EFML_LIB_PATH` override, `libefml.so.1`, `libefml.so.2`, `libefml.so`, `/usr/lib/x86_64-linux-gnu/libefml.so.1`, `/usr/lib/aarch64-linux-gnu/libefml.so.1`, `/usr/lib/libefml.so.1`, `/usr/lib64/libefml.so.1`, `/usr/lib/x86_64-linux-gnu/libefml.so`, `/usr/lib/aarch64-linux-gnu/libefml.so`, `/usr/lib/libefml.so`, `/usr/lib64/libefml.so`, `/usr/lib/libefml-arm.so`, and `/usr/local/efsmi/libefml.so`. Ordering `"libefml.so.1"` before `"libefml.so"` prevents [`binding.GetLibFromPaths`](../binding/helper.go) Loop 2 from falling back to an unversioned `-devel` symlink on runtime-only nodes.
  - Bound symbols covering the native `Efml*` index API (`EfmlInit`, `EfmlShutdown`, `EfmlErrorString`, `EfmlGetDriverVer`, `EfmlGetDriverAccessPoint`, `EfmlGetDevCount`, `EfmlGetDevInfo`, `EfmlGetDevSKU`, `EfmlGetDevUuid`, `EfmlGetDevLogicId`, `EfmlGetDevMem`, `EfmlGetDevDtuUsage`, `EfmlGetDevTempV2`, `EfmlGetDevPwr`, `EfmlGetDevHealth`, `EfmlGetDevIsHealth`, `EfmlGetDevEccStatus`, `EfmlGetEccStatus`, `EfmlGetProcessInfo`, `EfmlGetGcuVirtStatus`) plus optional probe-guarded NVML-style symbols (`efmlInit_v2`, `efmlDeviceGetHandleByIndex_v2`, `efmlDeviceGetDrsMode`, `efmlDeviceGetMigMode`) for preflight DRS/MIG detection.

#### 3. Detectors and Aligned Metrics Monitoring

Implement `pkg/devicemanager/detector/{kunlunxin,biren,enflame}/` and register all three in [`pkg/devicemanager/detector/detector_linux.go`](../pkg/devicemanager/detector/detector_linux.go). All three detectors share these repository invariants:
- Read configured PCI vendor IDs via `nodefeature.GetPciVendorIDs(Manufacturer)` (stripping any optional `${class}_` prefix) and class prefixes via `nodefeature.GetPciClassPrefixes(Manufacturer)` through an injectable `getPCIDevices` hook rather than hardcoding literals.
- Follow the `intel`/`amd` `classifyInitOrCountError(..., noPciCheck, len(pciDevs))` contract: return `(nil, nil)` on `IsAPIUnavailable()` only when `noPciCheck || len(pciDevs) == 0`; when `!noPciCheck && len(pciDevs) > 0`, return an error so `preflight` fails on broken nodes and `detector.go` preserves `lastDetected`.
- Call `device.SetGroupSlicedDetails(grpList)` before returning detected groups, and populate [`device.AcceleratorMetrics`](../pkg/device/types.go) so [`pkg/devicemanager/exporter/collector.go`](../pkg/devicemanager/exporter/collector.go) publishes `gpustack_accelerator_*` and `gpustack_instance_accelerator_*` metrics with zero exporter-core changes.
- Implement `device.AcceleratorProcessDetector` cleanly (enforcing `deviceIDs` filtering, byte units, and `nil` on driver sentinels). In Phase 1, whole-card `Instance` metrics come from `MonitorAccelerator` (`detector/slice.go` invokes `AcceleratorProcessDetector` only for `.sliced` / `.partitioned` cards), so these implementations prepare Phase 2 process attribution with full unit-test coverage.

- **Kunlunxin detector (`pkg/devicemanager/detector/kunlunxin/`)**:
  - Run sysfs PCI pre-check via injectable `getPCIDevices` using configured Kunlunxin vendor IDs (`1d22`, `2057`) and class prefixes (`0780`, `03`, `0b`, `12`) unless `noPciCheck` is true.
  - Enumerate cards via `xpumlDeviceGetCount` / `xpumlDeviceGetHandleByIndex`, strip any leading `"Kunlunxin "`, `"XPU "`, or `"XPU-"` prefix from `xpumlDeviceGetName` before `device.NormalizeName` (so `"XPU P800"` resolves to `p800`), join each card to sysfs by normalized BDF (from `xpumlDeviceGetPciInfo`, with sysfs `/sys/bus/pci/devices/<bdf>/kunlun/xpu<minor>/dev` cross-check), and sort deterministically by BDF.
  - Set `Accelerator.ID` to `xpumlDeviceGetUUID`, logical `Accelerator.Index` to 0-based sorted position, and `Accelerator.PhysicalIndexes = []uint32{minor}` from `xpumlDeviceGetMinorNumber` (rejecting duplicate UUIDs, duplicate minors, or minor >= 255 since minor 255 belongs to `/dev/xpuctrl`).
  - Implement `device.ConfirmedEmptyDetector` (matching [`pkg/devicemanager/detector/intel/device.go`](../pkg/devicemanager/detector/intel/device.go)) and handle SR-IOV safely: if a physical function reports `sriov_numvfs > 0` in sysfs (host pre-split into VFs), exclude that split PF from allocatable whole cards so workloads never claim a PF serving VFs; when every PF on a node is split with zero allocatable VFs, report confirmed empty so `holdUntilFirstDetected` never wedges `device-manager-kunlunxin`.
  - Health derivation: mark `Unhealthy: true` when `xpumlDeviceGetState` reports an error state (for example state `207`/error), when volatile uncorrectable DRAM ECC errors are positive, or when a card exhibits the P800 idle sensor-fault signature (zero memory used, zero processes, unreadable temperature, and pinned 100% utilization). Probe-guard optional queries and retain unqueryable sibling slots as unhealthy when at least one sibling succeeds.
  - Monitor pass (`MonitorAccelerator`): report `Memory`, `MemoryUsage` (from `xpumlMemory_t` global memory converted to MiB), `MemoryUtilization`, `CoresUtilization` (`xpumlUtilization_t.xpu`), `Temperature` (Celsius, probe-guarded), `PowerUsage` (Watts, probe-guarded; normalize milliwatts vs watts carefully per `xpuml.h` units), and `Unhealthy`.
  - Implement `device.AcceleratorProcessDetector` via `xpumlDeviceGetComputeRunningProcesses` using `root_ns_pid` (falling back to `pid` when `root_ns_pid == 0`) for host-PID accuracy and `usedGlobalMemory` for process VRAM, returning `CoresReason: AcceleratorProcessReasonUnsupported`.
- **Biren detector (`pkg/devicemanager/detector/biren/`)**:
  - Run sysfs PCI pre-check via injectable `getPCIDevices` using configured Biren vendor IDs (`1ee0`) and class prefixes (`nil` → defaults) unless `noPciCheck` is true.
  - Enumerate physical whole-card devices via `brmlDeviceGetCount` / `brmlDeviceGetHandleByIndex`, recording `brmlDeviceGetUUID`, `brmlDeviceGetGpuInfo` (`name`, stripping any leading `"Birentech "` or `"Biren "` prefix before `device.NormalizeName` because [`device.NormalizeName`](../pkg/device/helper.go) strips prefixes without a word-boundary check and would otherwise truncate `"Birentech BR104"` to `"tech-br104"`), `brmlDeviceGetMemoryInfo`, `brmlDeviceGetPciInfo`, and `brmlDeviceGetNodeId` in `Accelerator.PhysicalIndexes = []uint32{nodeId}` (mapping directly to `/dev/biren/card_<nodeId>`). Do not enumerate SVI sub-instances in Phase 1.
  - Order deterministically by BDF with 0-based logical `Index`, rejecting duplicate UUIDs or duplicate `nodeId` values.
  - Health derivation: map `brmlDeviceGetHealthStatus` (`BRML_HEALTH_STATUS_CRITICAL_WARNING` or `BRML_HEALTH_STATUS_ERROR` → `Unhealthy: true`; `OK`/`WARNING` or unsupported → `Unhealthy: false`).
  - Monitor pass (`MonitorAccelerator`): report `Memory`, `MemoryUsage` (MiB), `MemoryUtilization`, `CoresUtilization` (`brmlUtilization_t.gpu`), `Temperature` (`BRML_TEMPERATURE_GPU`), `PowerUsage` (convert milliwatts to Watts), and `Unhealthy`.
  - Implement `device.AcceleratorProcessDetector` via `brmlDeviceGetComputeRunningProcessesV2` (reporting host PID and `usedGpuMemory`; `CoresReason: AcceleratorProcessReasonUnsupported` because `brmlProcessUtilizationSample_t` exposes only `memUtil`, not compute utilization).
- **Enflame detector (`pkg/devicemanager/detector/enflame/`)**:
  - Run sysfs PCI pre-check via injectable `getPCIDevices` using configured Enflame vendor IDs (`1e36`) and class prefixes (`nil` → defaults) unless `noPciCheck` is true.
  - Enumerate devices via `EfmlInit(false)` / `EfmlGetDevCount`, reading `EfmlGetDevInfo` (BDF and logic ID), `EfmlGetDevSKU` (model name, trimming whitespace and any leading `"Enflame "` prefix so `device.NormalizeName` matches presets), `EfmlGetDevUuid` (formatted `"GCU-" + uuid` when not already prefixed, matching `go-eflib`), physical minor from sysfs via `EfmlGetDriverAccessPoint` + BDF + `EfmlGetDevLogicId` (falling back to `Logic_id` when sysfs `/dev` entry is absent, stored in `Accelerator.PhysicalIndexes = []uint32{minor}`), `EfmlGetDriverVer`, and `EfmlGetDevMem` (`Total_size` in bytes, `Used` in MiB).
  - Join to sysfs by normalized BDF for `device.ConstructTopology` (PCI root/class/switches, NUMA affinity, CPU affinity) and sort deterministically by BDF with 0-based logical `Index`, rejecting duplicate UUIDs or duplicate physical minors.
  - Health derivation: map `EfmlGetDevHealth` (`health == false` → `Unhealthy: true`); if `EfmlGetDevHealth` returns `EFML_ERROR_NOT_SUPPORTED`, fall back to `EfmlGetDevEccStatus` double-bit error check or fail open with a once-logged warning.
  - Monitor pass (`MonitorAccelerator`): report `Memory` and `MemoryUsage` (converting `efmlDevMemInfo_t` bytes/MiB per `efml.h` contract), `MemoryUtilization`, `CoresUtilization` (`EfmlGetDevDtuUsage`), `Temperature` (`EfmlGetDevTempV2.cur_asic_temp`, probe-guarded), `PowerUsage` (`EfmlGetDevPowerInfo.cur_pwr_consumption` in Watts, probe-guarded), and `Unhealthy`.
  - Implement `device.AcceleratorProcessDetector` via `EfmlGetProcessInfo` (host PID and per-process GCU memory; probe-guarded with explicit `AcceleratorProcessReasonUnsupported` when absent).

#### 4. Allocators (`Exclusive`, `Shared`, `Visibility`) and External Mode Reuse

Implement `pkg/devicemanager/allocator/{kunlunxin,biren,enflame}/` and register all three in [`pkg/devicemanager/allocator/allocator_linux.go`](../pkg/devicemanager/allocator/allocator_linux.go). Each allocator registers `Exclusive`, `Shared` (when `!opts.NoShared`), and `Visibility` device-plugin servers, registers **no** `Sliced` and **no** `Partitioned` servers, and enforces the strict fail-closed guard from [`pkg/devicemanager/allocator/denglin/deviceplugin.go`](../pkg/devicemanager/allocator/denglin/deviceplugin.go) (`devs == nil`, nil-safe `ctr`, and `len(accelerators) != len(allocated)`):

- **Kunlunxin allocator (`pkg/devicemanager/allocator/kunlunxin/`)**:
  - Inject each granted card's `/dev/xpu<minor>` (from `accel.PhysicalIndexes[0]`) plus shared host control node `/dev/xpuctrl` via `deviceplugin.NewRWDevice`.
  - Fail closed if `len(accels) == 0`, if any card has empty `PhysicalIndexes` or minor >= 255, if two granted cards claim the same minor, or if `/dev/xpu<minor>` or `/dev/xpuctrl` is missing on the host.
  - Emit compact container-local ordinals `0,1,...,N-1` in `XPU_VISIBLE_DEVICES` (matching direct device-node isolation where only the `N` granted `/dev/xpu*` nodes exist inside the container). Do not emit CDI annotations or overwrite user-declared `CUDA_VISIBLE_DEVICES`.
- **Biren allocator (`pkg/devicemanager/allocator/biren/`)**:
  - Inject each granted card's `/dev/biren/card_<nodeId>` (from `accel.PhysicalIndexes[0]`) via `deviceplugin.NewRWDevice`.
  - Fail closed if `len(accels) == 0`, if any card has empty `PhysicalIndexes`, if two granted cards share a `nodeId`, or if `/dev/biren/card_<nodeId>` is missing on the host.
  - Emit `BR_PHY_CARDS=card_<nodeId1>,card_<nodeId2>,...` in grant order, matching Biren's official `k8s-device-plugin`. Do not emit CDI annotations or mount host `/usr/lib` into workload containers.
- **Enflame allocator (`pkg/devicemanager/allocator/enflame/`)**:
  - Emit environment-only response directly (without `deviceplugin.InjectionResolver` and without CDI annotations, matching [`pkg/devicemanager/allocator/denglin/deviceplugin.go`](../pkg/devicemanager/allocator/denglin/deviceplugin.go)):
    ```go
    Envs: map[string]string{"ENFLAME_VISIBLE_DEVICES": strings.Join(minors, ",")}
    ```
  - Read each granted card's physical minor from `accel.PhysicalIndexes[0]` in `AllocatedAccelerators` order. Fail closed on empty grants, missing `PhysicalIndexes`, or duplicate physical minors. Rely on the host `enflame` container runtime (`RuntimeClass` `enflame`) to inject `/dev/gcu*`, `/dev/gcuctl`, and runtime libraries.
- **External device-plugin mode**:
  - All three manufacturers inherit GPUStack's existing `External` mode infrastructure (`deviceManager.allocator.accelerator.enabled`, per-manufacturer `global.manufacturers.<mfr>.allocator.enabled`, and `allocator.external.shared.{enabled,resourceName}`).
  - Add contract tests verifying External Whole and External Shared (Pattern A such as `enflame.com/shared-gcu` and Pattern B same-name overcommit such as `kunlunxin.com/xpu` with `--enable-xpushare=true` or `birentech.com/gpu`) for `biren`, `enflame`, and `kunlunxin`, including `Devices` external-mode gating and admission checks.

#### 5. Lean, Hardware-Ready Preflight Verification

Implement `NewPreflighter` in each of `pkg/devicemanager/allocator/{kunlunxin,biren,enflame}/` and register all three in [`pkg/devicemanager/preflight/preflight_linux.go`](../pkg/devicemanager/preflight/preflight_linux.go), satisfying both `device.AcceleratorPreflighter` and `deviceplugin.AcceleratorInjectionPreflighter`:

- **`PreflightResponder(mode)` and whole-card simulation**: Serve `Exclusive`, `Shared`, and `Visibility` through `deviceplugin.NewPreflightRedirect()` and reject `Sliced`, `Partitioned`, and `None` with a nil responder, error, and untouched redirect globals (matching [`pkg/devicemanager/allocator/denglin/preflight.go`](../pkg/devicemanager/allocator/denglin/preflight.go)). Because [`pkg/devicemanager/preflight/measure.go`](../pkg/devicemanager/preflight/measure.go) and [`pkg/devicemanager/preflight/manage.go`](../pkg/devicemanager/preflight/manage.go) skip accelerators with `LogicalSliced.Count == 0 && PhysicalSliced.Count == 0`, each manufacturer's `PreflightAccelerator` explicitly drives `p.PreflightResponder` to emit simulated `device-injection` (`exclusive`, `shared`) and `sidecar-visibility` (`visibility`) rows (following [`pkg/devicemanager/allocator/intel/preflight.go`](../pkg/devicemanager/allocator/intel/preflight.go)) and sets `PreflightGroup.Note` explaining that Phase 1 does not support logical slicing or hardware partitioning.
- **Focused, high-signal read-only `PreflightAccelerator` checks** (every `PreflightCheck.Mode` carries one `device.PreflightModeOf(...)` value; no speculative writes, no noisy dumps):
  - **Kunlunxin** (3 host/driver checks + 3 simulated responder checks per card):
    1. `control-device` (`mode: exclusive`): Verify `/dev/xpuctrl` is a character device whose major:minor matches `/sys/class/kunlun/xpuctrl/dev` (minor `255`).
    2. `cxpu-capability` (`mode: sliced`, informational/read-only): Query `xpumlDeviceGetCxpuMaxInstanceCount`, `xpumlDeviceGetCxpuCoreInfo`, and `xpumlDeviceGetCxpuMemoryInfo`; report `not-declared` when unsupported or `ok` with max instances/cores/memory in `Detail` to establish Phase 2 `.sliced` readiness.
    3. `sriov-vxpu-mode` (`mode: exclusive`): Query `xpumlDeviceGetHostVxpuMode` and read sysfs `sriov_numvfs` / `sriov_totalvfs`; report whether the card is a whole PF or SR-IOV split.
    4. Simulated `device-injection` (`exclusive`, `shared`) and `sidecar-visibility` (`visibility`) via `PreflightResponder`.
  - **Biren** (1 host check + 3 simulated responder checks per card):
    1. `device-node` (`mode: exclusive`): Verify `/dev/biren/card_<nodeId>` exists as a character device on the host.
    2. Simulated `device-injection` (`exclusive`, `shared`) and `sidecar-visibility` (`visibility`) via `PreflightResponder`.
  - **Enflame** (2 host/driver checks + 3 simulated responder checks per card):
    1. `container-runtime` (`mode: exclusive`): Open `opts.HostRoot` through [`pkg/utils/hostfs.OpenHostRoot`](../pkg/utils/hostfs/host_fs.go) (closing it cleanly so symlinks cannot escape into the container filesystem) to read `/etc/topscloud/topscloud.json` and report configured `utilityBins`/`utilityLibs`/`mainDevice`. When `opts.HostRoot == ""`, return `device.PreflightStateUnavailable` (matching [`pkg/devicemanager/allocator/ascend/rank_table.go`](../pkg/devicemanager/allocator/ascend/rank_table.go)) with a clear reason stating that no host root was mounted.
    2. `virt-drs-mode` (`mode: partitioned`, informational/read-only): Query `EfmlGetGcuVirtStatus` and probe-guarded `efmlDeviceGetDrsMode` / `efmlDeviceGetMigMode` (safely initializing `efmlInit_v2` if needed, and **never** calling `EfmlShutdown()` inside `PreflightAccelerator` because detector and preflighter share one OS process); report current virtualization/DRS mode (`HOST`, `DRS`, `SRIOV_PF`, `SRIOV_VF`) to establish Phase 2 DRS readiness.
    3. Simulated `device-injection` (`exclusive`, `shared`) and `sidecar-visibility` (`visibility`) via `PreflightResponder`.

#### 6. Presets, Mock Mode, Tests, and Documentation

- **Unit-resource presets** ([`pkg/nodefeature/unit_resources_preset.go`](../pkg/nodefeature/unit_resources_preset.go), [`pkg/nodefeature/unit_resources_preset.yaml`](../pkg/nodefeature/unit_resources_preset.yaml), [`docs/reference/instance-type-unit-resources.md`](../docs/reference/instance-type-unit-resources.md)):
  - Register `ManufacturerBiren`, `ManufacturerEnflame`, and `ManufacturerKunlunxin` in `_UnitResourcesPresetManufacturers`.
  - Add initial product families:
    - `kunlunxin`: `p800` → `kunlunxin-p800` (tier `large`, 96 GiB VRAM; covers `"P800 PCIe"`, `"P800 OAM"`, `"P800 Pro"`), `p900` → `kunlunxin-p900` (tier `large`), `r200` → `kunlunxin-r200` (tier `medium`), `r300` → `kunlunxin-r300` (tier `medium`).
    - `biren`: `br104` → `biren-br104` (tier `medium`, 32 GiB VRAM), `br100` → `biren-br100` (tier `large`, 64 GiB VRAM).
    - `enflame`: `s60` → `enflame-s60` (tier `medium`, 48 GiB VRAM; also add `s60g` → `enflame-s60g` tier `medium`), `t20` → `enflame-t20` (tier `medium`), `i20` → `enflame-i20` (tier `medium`).
- **Mock presets and allocator mapping**:
  - Add whole-card-only presets under `pkg/devicemanager/mockspec/presets/`: `kunlunxin-p800.yaml`, `biren-br104.yaml`, and `enflame-s60.yaml`.
  - Update [`pkg/devicemanager/mockspec/presets_test.go`](../pkg/devicemanager/mockspec/presets_test.go) for all three presets.
  - Map `ManufacturerBiren: "BR_PHY_CARDS"`, `ManufacturerEnflame: "ENFLAME_VISIBLE_DEVICES"`, and `ManufacturerKunlunxin: "XPU_VISIBLE_DEVICES"` in [`pkg/devicemanager/allocator/mock/env.go`](../pkg/devicemanager/allocator/mock/env.go) and cover them in [`pkg/devicemanager/allocator/mock/allocator_test.go`](../pkg/devicemanager/allocator/mock/allocator_test.go).
- **Documentation**:
  - [`docs/getting-started/vendor-prerequisites.md`](../docs/getting-started/vendor-prerequisites.md): Add Kunlunxin, Biren, and Enflame sections and update the Container Toolkit Requirements table.
    - **Enflame section** must prominently warn operators to install the Enflame driver and `enflame-container-toolkit` and register handler `enflame` in containerd (required for both `device-manager-enflame` and workloads), provide `lspci` + `docker run --runtime enflame` self-checks, and explain how to stop competing `gcushare` / Enflame plugins or opt into External mode.
    - **Kunlunxin section** must document XRE installation (`/usr/local/xpu`), `0780` bring-your-own-NFD whitelist requirement, `/dev/xpu*` + `/dev/xpuctrl` udev permissions (`0666`), and `xpu-device-plugin` coexistence / External mode.
    - **Biren section** must document Biren driver + BRML (`libbiren-ml.so.1`) installation, `/dev/biren/card_*` nodes, whole-card `runc` scope, and `k8s-device-plugin` coexistence / External mode.
  - Update [`docs/operate/external-device-plugins.md`](../docs/operate/external-device-plugins.md) (including External → Managed node-drain guidance when switching away from `enflame.com/shared-gcu` hyphenated `gcushare` device IDs), [`docs/modules/devices/requests.md`](../docs/modules/devices/requests.md), [`docs/modules/devices/preflight.md`](../docs/modules/devices/preflight.md), [`docs/reference/devices-discovery.md`](../docs/reference/devices-discovery.md), [`docs/reference/instance-type-unit-resources.md`](../docs/reference/instance-type-unit-resources.md), [`docs/README.md`](../docs/README.md), and [`README.md`](../README.md).

### Notes / Constraints / Caveats

- **Vendor contract evidence**:
  - **Kunlunxin**: XRE 5.0.21.47 ([Tencent Cloud P800 deployment guide](https://cloud.tencent.com/document/product/1397/127039)) confirms driver `kunlun.ko` PCI table entries under both `0x1d22` (`3685`–`3690`) and `0x2057` (`3686`–`3694`, `1100`), PCI class `0x078000` on P800 PCIe/OAM, udev rule `KERNEL=="xpu*",MODE="0666"`, `/dev/xpu<minor>` + `/dev/xpuctrl` (minor 255), `/usr/local/xpu/so/libxpuml.so.1`, and `xpuml.h` structs (`xpumlMemory_t` 128 bytes, `xpumlUtilization_t` 128 bytes, `xpumlProcessInfo_t` 128 bytes with `root_ns_pid`, plus cXPU/vXPU APIs). [HAMi](https://github.com/Project-HAMi/HAMi) and Kunlunxin `xpu-device-plugin` confirm resource key `kunlunxin.com/xpu` and `/usr/local/xpu` mount.
  - **Biren**: [BirenTechnology/go-brml](https://gitcode.com/BirenTechnology/go-brml) confirms `libbiren-ml.so.1` and `brml.h` symbols (including `brmlDeviceGetHealthStatus`, `brmlDeviceGetComputeRunningProcessesV2`, and `brmlDeviceGetNodeId`). [BirenTechnology/k8s-device-plugin](https://gitcode.com/BirenTechnology/k8s-device-plugin) and [Project-HAMi/biren-device-plugin](https://github.com/Project-HAMi/biren-device-plugin) confirm PCI vendor `1ee0`, resource key `birentech.com/gpu`, `/dev/biren/card_<nodeId>` direct injection, and the `BR_PHY_CARDS` env var.
  - **Enflame**: [EnflameTechnology/gcu-exporter](https://gitcode.com/EnflameTechnology/gcu-exporter) (`vendor/go-eflib/efml/efml.h`) and [EnflameTechnology/nvtop](https://gitcode.com/EnflameTechnology/nvtop) confirm `libefml.so` (dual `Efml*` and NVML-style `efmlDeviceGet*` symbols). [EnflameTechnology/gcushare](https://gitcode.com/EnflameTechnology/gcushare) (`v3.6.5`) and [HAMi](https://github.com/Project-HAMi/HAMi) confirm PCI vendor `1e36`, resource keys `enflame.com/gcu` (whole) and `enflame.com/shared-gcu` / `enflame.com/drs-gcu` (external sharing/DRS), `ENFLAME_VISIBLE_DEVICES`, `ENFLAME_DRIVER_CAPABILITIES=utility`, `/etc/topscloud/topscloud.json` (`utilityBins: ["efsmi"]`, `utilityLibs: ["libefml.so"]`, `mainDevice: ["/dev/gcu"]`, `driverDevice: ["/dev/gcuctl"]`), and Enflame Container Toolkit (`RuntimeClass` `enflame`) injection.
- **No real hardware in CI**: All three bindings, detectors, allocators, and preflighters must compile and pass deterministic Linux `amd64` CGO unit tests against compiled fake `.so` libraries (`testdata/fake_{xpuml,brml,efml}.c`) and synthetic sysfs/`/dev` fixtures. Hardware bring-up uses `device-manager preflight` to align any unit, field, or runtime-handler nuances.
- **Exporter unit normalization**: Verify native units against header definitions and fake-library tests during implementation — specifically `xpumlDeviceGetPowerUsage` (milliwatts → Watts), `brmlDeviceGetPowerUsage` (milliwatts → Watts), `EfmlGetDevPowerInfo.cur_pwr_consumption` (Watts), and `efmlDevMemInfo_t` (`mem_total_size` / `mem_used` byte vs MiB units).

### Boundaries

- **Always:**
  - Keep all eleven existing manufacturers' NFD rules, node selectors, RuntimeClasses, and defaults unchanged.
  - Keep `"0780"` scoped exclusively to Kunlunxin in `gpustack-cpu-info`; never add `"0780"` or `"07"` to `DefaultPciClassPrefixes`.
  - Keep all allocators fail-closed on empty grants, missing `PhysicalIndexes`, duplicate physical IDs, or (for direct-`/dev` vendors) missing host character device nodes.
  - Gate host-root filesystem reads in `preflight` on `opts.HostRoot != ""` so empty host roots never silently inspect the container's own `/etc`.
  - Run `make generate <binding>` (for `xpuml`, `brml`, `efml`), `make generate chart`, `make lint`, `make lint chart`, `make lint docs`, and both local and Linux `amd64` CGO unit tests.
- **Ask first:**
  - Enabling Phase 2 `.sliced` (Kunlunxin cXPU) or `.partitioned` (Enflame DRS) or permitting CLI execution (`efsmi`) inside `device-manager`.
  - Adding Kata / VFIO / Biren SVI virtualization support (deferred to a unified cross-vendor effort).
  - Injecting Kunlunxin `CUDA_VISIBLE_DEVICES` or `/dev/xdrdrv` unconditionally on single-node workloads.
  - Changing NFD's global `deviceLabelFields`.
- **Never:**
  - Execute `xpu-smi`, `brsmi`, or `efsmi` during detection or monitoring passes.
  - Bind-mount host `/usr/lib` onto container `/usr/lib` in any `device-manager` DaemonSet.
  - Create `RuntimeClass` objects for `biren` or `kunlunxin` in the Helm chart.
  - Pass an empty `CDIKind` to `deviceplugin.InjectionResolver`.
  - Bundle vendor `.so` binaries in `pack/gpustack-operator/Dockerfile`.

### Risks and Mitigations

- **No physical Kunlunxin, Biren, or Enflame hardware during Phase 1 implementation** → Build compiled fake-`.so` CGO unit tests (`fake_xpuml.c`, `fake_brml.c`, `fake_efml.c`) pinned to the official vendor headers, and ship lean, targeted `preflight` probes (`control-device`, `cxpu-capability`, `sriov-vxpu-mode`, `device-node`, `container-runtime`, `virt-drs-mode`) so first-node bring-up verifies every assumption immediately.
- **Adding `"0780"` to NFD `deviceClassWhitelist` could leak non-Kunlunxin `0780` devices (such as Intel Management Engine `0780:8086`) into `acceleratable=true`** → Never add `"0780"` to `DefaultPciClassPrefixes`; keep `"0780"` strictly inside Kunlunxin's scoped `NodeFeatureRule` (`vendor In ["1d22", "2057"]`), and add unit tests asserting `0780:8086` and `0200:1d22` still yield `feature.gpustack.ai/acceleratable=false`.
- **Enflame containerd handler name or runtime-injected `libefml.so` path varies across TopsRider releases** → Default `runtimeName: enflame` with `runtimeInjectsDriver: true` and `runtimeInjectsDevices: true` (matching `NVIDIA`, `Moore Threads`, and `Denglin`), search standard `libefml.so` paths + `EFML_LIB_PATH` override in `binding/efml`, document handler registration + `values.yaml` override in `vendor-prerequisites.md`, and verify `/etc/topscloud/topscloud.json` in `preflight`.
- **Biren `libbiren-ml.so.1` installation path differs between `/usr/local/birensupa/driver/biren-smi/lib` and `/usr/lib` across driver versions** → Mount `/usr/local/birensupa` read-only and fall back to `/host/usr/lib/libbiren-ml.so.1` (when `hostRootMount` is enabled and `DT_NEEDED` dependencies resolve compatibly) plus `BRML_LIB_PATH` override, without ever shadowing container `/usr/lib`.
- **Kunlunxin `xpuml.h` / Enflame `efml.h` power or memory unit discrepancies on real firmware** → Isolate unit conversion helpers with unit tests and record exact hardware verification items in Open Questions for first real-node `preflight` + `monitor` capture.
- **Fourteen-manufacturer guard-test regressions across existing suites** → Update all all-known-manufacturer contract suites (`knowns_test.go`, `unit_resources_preset_test.go`, `chart_test.go`, `apps_nfd_node_feature_rule_test.go`, `apps_gpustack_operator_test.go`, `detector_test.go`, `allocator_test.go`, `presets_test.go`, `mock/allocator_test.go`, `node_flavor_test.go`, `hardware_test.go`) atomically per vertical tracer bullet and verify full-set and subset manufacturer configurations on both macOS and Linux `amd64`.

## Design Details

### Commands

Pinned build and test environments (aligned with `go.mod` Go `1.27.3`):
- **Local (`darwin/arm64`)**: `make generate chart`, `make lint`, `make lint chart`, `make lint docs`, and cross-platform Go unit tests.
- **Linux `amd64` Docker (`golang:1.27.3-bookworm`)**: `make generate xpuml`, `make generate brml`, `make generate efml`, and Linux-only CGO binding, detector, allocator, and preflight tests.

```bash
# Generate CGO bindings on Linux amd64 (after adding gen/binding/{xpuml,brml,efml}/)
docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm \
  bash -c "make generate xpuml && make generate brml && make generate efml"

# Regenerate Helm chart schema and README (after editing deploy/gpustack-operator/chart/values.yaml)
make generate chart

# Lint Go, Helm chart, and Markdown docs (run every touched subject)
make lint
make lint chart
make lint docs

# Run targeted cross-platform unit tests
CGO_ENABLED=1 go test -race -count=1 \
  ./pkg/nodefeature/... \
  ./pkg/worker/kuberess/... \
  ./pkg/worker/controllers/worker/... \
  ./pkg/devicemanager/... \
  ./pkg/modelkernelkey/...

# Run Linux-only CGO binding, detector, allocator, and preflight tests via Docker (linux/amd64)
docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm \
  bash -c "CGO_ENABLED=1 go test -race -count=1 ./binding/xpuml/... ./binding/brml/... ./binding/efml/... ./pkg/devicemanager/detector/... ./pkg/devicemanager/allocator/... ./pkg/devicemanager/preflight/..."

# Run full unit test suite
make test
```

### Project Structure

Existing committed paths modified and proposed new paths (marked **new**):

```text
hack/generate.sh                                          # register brml, efml, xpuml in c-for-go-c99 generation
gen/binding/xpuml/                                        # new: Kunlunxin xpuml.h subset + c-for-go config.yaml
gen/binding/brml/                                         # new: Biren brml.h subset + c-for-go config.yaml
gen/binding/efml/                                         # new: Enflame efml.h subset + c-for-go config.yaml
binding/xpuml/                                            # new: generated CGO binding + dlopen wrapper + fake_xpuml.c tests
binding/brml/                                             # new: generated CGO binding + dlopen wrapper + fake_brml.c tests
binding/efml/                                             # new: generated CGO binding + dlopen wrapper + fake_efml.c tests
pkg/nodefeature/knowns.go                                 # add ManufacturerBiren, ManufacturerEnflame, ManufacturerKunlunxin, GetPciVendorIDs, GetNfdPciClassWhitelist, RequiresScopedPciPresenceLabel
pkg/nodefeature/unit_resources_preset.go                  # register biren, enflame, kunlunxin in _UnitResourcesPresetManufacturers
pkg/nodefeature/unit_resources_preset.yaml                # add kunlunxin (p800, p900, r200, r300), biren (br104, br100), enflame (s60, s60g, t20, i20) presets
pkg/worker/kuberess/apps_nfd_node_feature_rule.go         # generalize scopedPciRule to VendorIDs []string; emit feature.gpustack.ai/pci-kunlunxin.present
pkg/worker/kuberess/chart_test.go                         # 14-manufacturer parity, 0780 whitelist parity, Enflame RuntimeClass, Kunlunxin scoped selector
pkg/worker/kuberess/apps_gpustack_operator_test.go        # verify global.manufacturers parity across all 14 manufacturers
pkg/worker/controllers/worker/node_flavor_test.go         # add Kunlunxin P800, Biren BR104, Enflame S60 flavor coverage
pkg/modelkernelkey/hardware_test.go                       # add Kunlunxin/Biren/Enflame hardware normalization coverage
pkg/devicemanager/detector/detector_linux.go              # register kunlunxin, biren, enflame detectors
pkg/devicemanager/detector/kunlunxin/                     # new: XPUML detector, monitor, process detector, SR-IOV/fault handling, fake_xpuml.c tests
pkg/devicemanager/detector/biren/                         # new: BRML whole-card detector, monitor, process detector, fake_brml.c tests
pkg/devicemanager/detector/enflame/                       # new: EFML detector, monitor, process detector, fake_efml.c tests
pkg/devicemanager/allocator/allocator_linux.go            # register kunlunxin, biren, enflame allocators
pkg/devicemanager/allocator/kunlunxin/                    # new: /dev/xpu<N> + /dev/xpuctrl + XPU_VISIBLE_DEVICES allocator & preflighter
pkg/devicemanager/allocator/biren/                        # new: /dev/biren/card_<N> + BR_PHY_CARDS allocator & preflighter
pkg/devicemanager/allocator/enflame/                      # new: ENFLAME_VISIBLE_DEVICES env-only allocator & preflighter
pkg/devicemanager/preflight/preflight_linux.go            # register kunlunxin, biren, enflame preflighters
pkg/devicemanager/allocator/mock/env.go                   # map biren -> BR_PHY_CARDS, enflame -> ENFLAME_VISIBLE_DEVICES, kunlunxin -> XPU_VISIBLE_DEVICES
pkg/devicemanager/allocator/mock/allocator_test.go        # cover new mock env mappings
pkg/devicemanager/mockspec/presets/kunlunxin-p800.yaml    # new: Kunlunxin P800 whole-card mock preset
pkg/devicemanager/mockspec/presets/biren-br104.yaml       # new: Biren BR104 whole-card mock preset
pkg/devicemanager/mockspec/presets/enflame-s60.yaml       # new: Enflame S60 whole-card mock preset
pkg/devicemanager/mockspec/presets_test.go                # assert whole-card-only presets for kunlunxin, biren, enflame
deploy/gpustack-operator/chart/values.yaml                # add biren/enflame/kunlunxin rows + NFD "0780" class (+ regenerated schema/README)
deploy/gpustack-operator/chart/templates/device-manager/daemonset.yaml  # scoped selector for kunlunxin, Enflame utility envs, Kunlunxin/Biren hostPath mounts
docs/getting-started/vendor-prerequisites.md              # add Kunlunxin, Biren, Enflame setup & RuntimeClass/toolkit guidance
docs/operate/external-device-plugins.md                   # document external plugin keys and Pattern A/B examples for new vendors
docs/modules/devices/requests.md                          # list kunlunxin.com/xpu, birentech.com/gpu, enflame.com/gcu
docs/modules/devices/preflight.md                         # document preflight commands and hardware-verification checks for all three vendors
docs/reference/devices-discovery.md                       # document XPUML/BRML/EFML discovery, dual-vendor 0780 scoping, and injection contracts
docs/reference/instance-type-unit-resources.md            # document new Kunlunxin, Biren, and Enflame presets
docs/README.md                                            # index this spec and keep module routing in sync
README.md                                                 # list Kunlunxin, Biren, and Enflame support
```

### Code Style

Follow the repository's Go conventions (`snake_case` filenames, explicit error handling, plain concise comments without decorative symbols or task IDs, table-driven unit tests with fake libraries and fake clients). All three allocators follow the strict fail-closed request validation in [`pkg/devicemanager/allocator/denglin/deviceplugin.go`](../pkg/devicemanager/allocator/denglin/deviceplugin.go) (`devs == nil`, nil-safe `ctr`, and `len(accelerators) != len(allocated)`), and all three preflighters follow the whole-card responder simulation pattern in [`pkg/devicemanager/allocator/intel/preflight.go`](../pkg/devicemanager/allocator/intel/preflight.go):

```go
func visibleDevices(accels []deviceplugin.AllocatedAccelerator) (string, error) {
	if len(accels) == 0 {
		return "", errors.New("no allocated enflame accelerator found")
	}
	seen := make(map[uint32]string, len(accels))
	minors := make([]string, 0, len(accels))
	for i := range accels {
		accel := accels[i].Accel
		if len(accel.PhysicalIndexes) == 0 {
			return "", fmt.Errorf("enflame accelerator %q carries no physical minor index", accel.ID)
		}
		minor := accel.PhysicalIndexes[0]
		if owner, dup := seen[minor]; dup {
			return "", fmt.Errorf("enflame accelerators %q and %q share physical minor %d", owner, accel.ID, minor)
		}
		seen[minor] = accel.ID
		minors = append(minors, strconv.FormatUint(uint64(minor), 10))
	}
	return strings.Join(minors, ","), nil
}
```

### Implementation Plan

Wave 1 prefactors shared multi-vendor PCI scoping, the Helm scoped-selector template, and the C99 binding generator list. Wave 2 fans out all three CGO bindings concurrently (`T2`, `T3`, `T4` own disjoint trees). Waves 3–5 land one vertical tracer bullet per manufacturer (`T5` Biren → `T6` Enflame → `T7` Kunlunxin) so every intermediate commit keeps all cross-platform and Linux-only all-manufacturer guard tests green. Wave 6 updates operator documentation and runs full multi-subject verification.

- [x] **T1 · Prefactor multi-vendor PCI scoping, NFD rule, chart selector, and C99 generator**
      Blocked by: None
      Owns: `hack/generate.sh`, `pkg/nodefeature/knowns.go`, `pkg/nodefeature/knowns_test.go`, `pkg/worker/kuberess/apps_nfd_node_feature_rule.go`, `pkg/worker/kuberess/apps_nfd_node_feature_rule_test.go`, `deploy/gpustack-operator/chart/templates/device-manager/daemonset.yaml`, `pkg/worker/kuberess/chart_test.go`
      Gate: review
      Acceptance: `hack/generate.sh` routes `brml`, `efml`, and `xpuml` to `c-for-go-c99`. `pkg/nodefeature/knowns.go` exports `GetPciVendorIDs`, `GetNfdPciClassWhitelist`, and `RequiresScopedPciPresenceLabel`, while `GetAcceleratablePciVendorIDs` splits comma-separated vendor IDs. `scopedPciRule` accepts `VendorIDs []string`. `daemonset.yaml` uses the generic scoped-selector condition (`or (eq $manu "intel") (eq $manu "kunlunxin") (contains "," ($identity.pciVendorID | toString))`). `chart_test.go` validates NFD whitelist parity via `GetNfdPciClassWhitelist()` and placement selectors via `RequiresScopedPciPresenceLabel(manu)`. All eleven existing manufacturers remain unchanged and green.
      Verify: `CGO_ENABLED=1 go test -race -count=1 ./pkg/nodefeature/... ./pkg/worker/kuberess/... && make lint && make lint chart`

- [x] **T2 · Generate Kunlunxin XPUML CGO binding (`binding/xpuml`)**
      Blocked by: T1
      Owns: `gen/binding/xpuml/**`, `binding/xpuml/**`
      Gate: review
      Acceptance: `gen/binding/xpuml/` holds the Kunlunxin XRE 5.0.21.47 `xpuml.h` subset and `config.yaml`, and `make generate xpuml` generates clean CGO code under `binding/xpuml/`. The wrapper implements `dlopen` search (`XPUML_LIB_PATH`, `/usr/local/xpu/so/libxpuml.so.1`, `/usr/local/xpu/lib64/libxpuml.so.1`, `libxpuml.so.1`, `libxpuml.so`, `/host/usr/lib/...`), `IsAPIUnavailable()`, 128-byte struct layout assertions, cXPU/vXPU probe helpers, and compiled Linux `fake_xpuml.c` unit tests.
      Verify: `docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm bash -c "make generate xpuml && CGO_ENABLED=1 go test -race -count=1 ./binding/xpuml/..." && make lint`

- [x] **T3 · Generate Biren BRML CGO binding (`binding/brml`)**
      Blocked by: T1
      Owns: `gen/binding/brml/**`, `binding/brml/**`
      Gate: review
      Acceptance: `gen/binding/brml/` holds the `go-brml` `brml.h` subset and `config.yaml`, and `make generate brml` generates clean CGO code under `binding/brml/`. The wrapper implements `dlopen` search (`BRML_LIB_PATH`, `/usr/local/birensupa/driver/biren-smi/lib/libbiren-ml.so.1`, `libbiren-ml.so.1`, `libbiren-ml.so`, `/host/usr/lib/libbiren-ml.so.1`), `IsAPIUnavailable()`, health and V2 process queries (with V1 fallback), and compiled Linux `fake_brml.c` unit tests.
      Verify: `docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm bash -c "make generate brml && CGO_ENABLED=1 go test -race -count=1 ./binding/brml/..." && make lint`

- [x] **T4 · Generate Enflame EFML CGO binding (`binding/efml`)**
      Blocked by: T1
      Owns: `gen/binding/efml/**`, `binding/efml/**`
      Gate: review
      Acceptance: `gen/binding/efml/` holds the `gcu-exporter` `efml.h` subset and `config.yaml` with `PtrTips`, `MemTips`, and `Rules` matching both `^Efml` and `^efml`, and `make generate efml` generates clean CGO code under `binding/efml/`. The wrapper implements `dlopen` search (`EFML_LIB_PATH`, `libefml.so.1` ahead of `libefml.so`, plus x86_64/arm64 multiarch paths), `IsAPIUnavailable()`, probe-guarded DRS/MIG helpers, and compiled Linux `fake_efml.c` unit tests.
      Verify: `docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm bash -c "make generate efml && CGO_ENABLED=1 go test -race -count=1 ./binding/efml/..." && make lint`

- [x] **T5 · Biren vertical tracer bullet (detector, allocator, preflight, preset, chart, tests)**
      Blocked by: T3
      Owns: `pkg/devicemanager/detector/biren/**`, `pkg/devicemanager/allocator/biren/**`, `pkg/devicemanager/mockspec/presets/biren-br104.yaml`, and Biren registrations in `pkg/nodefeature/knowns.go`, `pkg/nodefeature/knowns_test.go`, `pkg/nodefeature/unit_resources_preset.go`, `pkg/nodefeature/unit_resources_preset.yaml`, `pkg/nodefeature/unit_resources_preset_test.go`, `pkg/devicemanager/detector/detector_linux.go`, `pkg/devicemanager/detector/external_gating_test.go`, `pkg/devicemanager/allocator/allocator_linux.go`, `pkg/devicemanager/allocator/mock/env.go`, `pkg/devicemanager/allocator/mock/allocator_test.go`, `pkg/devicemanager/preflight/preflight_linux.go`, `pkg/devicemanager/mockspec/presets_test.go`, `deploy/gpustack-operator/chart/values.yaml`, `deploy/gpustack-operator/chart/values.schema.json`, `deploy/gpustack-operator/chart/README.md`, `deploy/gpustack-operator/chart/templates/device-manager/daemonset.yaml`, `pkg/worker/kuberess/chart_test.go`, `pkg/worker/kuberess/apps_nfd_node_feature_rule_test.go`, `pkg/worker/kuberess/apps_gpustack_operator_test.go`, `pkg/worker/controllers/worker/node_flavor_test.go`, `pkg/modelkernelkey/hardware_test.go`
      Gate: review
      Acceptance: Biren is registered end to end as the 12th manufacturer with all 12-manufacturer guard tests green on macOS and Linux `amd64`. Detector strips `"Birentech "` / `"Biren "` before `device.NormalizeName`, calls `device.SetGroupSlicedDetails`, classifies `IsAPIUnavailable()` via `classifyInitOrCountError`, monitors metrics, and implements `AcceleratorProcessDetector`. Allocator injects `/dev/biren/card_<nodeId>` and `BR_PHY_CARDS` fail-closed. Preflighter runs `device-node` plus simulated `Exclusive`/`Shared`/`Visibility` responder checks with `PreflightGroup.Note`. Chart mounts `/usr/local/birensupa` read-only with no `RuntimeClass`. External Whole and Shared (Pattern B) contracts, `br104`/`br100` unit presets, and `biren-br104` mock preset pass tests.
      Verify: `make generate chart && make lint && make lint chart && CGO_ENABLED=1 go test -race -count=1 ./pkg/nodefeature/... ./pkg/worker/kuberess/... ./pkg/worker/controllers/worker/... ./pkg/devicemanager/... ./pkg/modelkernelkey/... && docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm bash -c "CGO_ENABLED=1 go test -race -count=1 ./pkg/devicemanager/detector/... ./pkg/devicemanager/allocator/... ./pkg/devicemanager/preflight/..."`

- [x] **T6 · Enflame vertical tracer bullet (detector, allocator, preflight, RuntimeClass, preset, chart, tests)**
      Blocked by: T4, T5
      Owns: `pkg/devicemanager/detector/enflame/**`, `pkg/devicemanager/allocator/enflame/**`, `pkg/devicemanager/mockspec/presets/enflame-s60.yaml`, and Enflame registrations in the shared registry, chart, preset, mock, and guard-test files listed under `T5`
      Gate: review
      Acceptance: Enflame is registered end to end as the 13th manufacturer with all 13-manufacturer guard tests green on macOS and Linux `amd64`. Detector reads `Efml*`, normalizes `"GCU-" + uuid`, classifies `IsAPIUnavailable()` via `classifyInitOrCountError`, calls `device.SetGroupSlicedDetails`, monitors metrics, and implements `AcceleratorProcessDetector`. Allocator emits env-only `ENFLAME_VISIBLE_DEVICES` fail-closed. Preflighter reads `/etc/topscloud/topscloud.json` via `hostfs.OpenHostRoot` (returning `PreflightStateUnavailable` when `HostRoot == ""`), checks read-only `virt-drs-mode` without calling `EfmlShutdown()`, and runs simulated `Exclusive`/`Shared`/`Visibility` responder checks with `PreflightGroup.Note`. Chart renders `RuntimeClass` `enflame` and sets `ENFLAME_VISIBLE_DEVICES=all` + `ENFLAME_DRIVER_CAPABILITIES=utility`. External Shared Pattern A (`enflame.com/shared-gcu`), `s60`/`s60g`/`t20`/`i20` unit presets, and `enflame-s60` mock preset pass tests.
      Verify: `make generate chart && make lint && make lint chart && CGO_ENABLED=1 go test -race -count=1 ./pkg/nodefeature/... ./pkg/worker/kuberess/... ./pkg/worker/controllers/worker/... ./pkg/devicemanager/... ./pkg/modelkernelkey/... && docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm bash -c "CGO_ENABLED=1 go test -race -count=1 ./pkg/devicemanager/detector/... ./pkg/devicemanager/allocator/... ./pkg/devicemanager/preflight/..."`

- [x] **T7 · Kunlunxin vertical tracer bullet (dual-vendor 0780 NFD, detector, allocator, preflight, preset, chart, tests)**
      Blocked by: T2, T6
      Owns: `pkg/devicemanager/detector/kunlunxin/**`, `pkg/devicemanager/allocator/kunlunxin/**`, `pkg/devicemanager/mockspec/presets/kunlunxin-p800.yaml`, and Kunlunxin registrations (including NFD `"0780"` whitelist) in the shared registry, chart, preset, mock, and guard-test files listed under `T5`
      Gate: review
      Acceptance: Kunlunxin is registered end to end as the 14th manufacturer with all 14-manufacturer guard tests green on macOS and Linux `amd64`. NFD whitelist includes `"0780"` while `DefaultPciClassPrefixes` excludes `"0780"`, and unit tests confirm `0780:8086` and `0200:1d22` stay `feature.gpustack.ai/acceleratable=false` while `0780:1d22` and `0780:2057` emit `feature.gpustack.ai/pci-kunlunxin.present=true`. Detector strips `"Kunlunxin "` / `"XPU "` / `"XPU-"`, implements `ConfirmedEmptyDetector`, excludes split SR-IOV PFs, handles P800 idle sensor faults, classifies `IsAPIUnavailable()`, monitors metrics, and implements `AcceleratorProcessDetector` with `root_ns_pid`. Allocator injects `/dev/xpu<minor>` + `/dev/xpuctrl` + compact `XPU_VISIBLE_DEVICES=0..N-1` fail-closed. Preflighter runs `control-device`, `cxpu-capability`, `sriov-vxpu-mode`, and simulated responder checks with `PreflightGroup.Note`. Chart mounts `/usr/local/xpu` read-only with no `RuntimeClass`. External Shared (Pattern B), `p800`/`p900`/`r200`/`r300` unit presets, and `kunlunxin-p800` mock preset pass tests.
      Verify: `make generate chart && make lint && make lint chart && CGO_ENABLED=1 go test -race -count=1 ./pkg/nodefeature/... ./pkg/worker/kuberess/... ./pkg/worker/controllers/worker/... ./pkg/devicemanager/... ./pkg/modelkernelkey/... && docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm bash -c "CGO_ENABLED=1 go test -race -count=1 ./pkg/devicemanager/detector/... ./pkg/devicemanager/allocator/... ./pkg/devicemanager/preflight/..."`

- [ ] **T8 · Update operator documentation and run full multi-subject verification**
      Blocked by: T7
      Owns: `docs/getting-started/vendor-prerequisites.md`, `docs/operate/external-device-plugins.md`, `docs/modules/devices/requests.md`, `docs/modules/devices/preflight.md`, `docs/reference/devices-discovery.md`, `docs/reference/instance-type-unit-resources.md`, `docs/README.md`, `README.md`
      Acceptance: All eight documentation files reflect the 14-manufacturer matrix, Enflame `enflame-container-toolkit` + `RuntimeClass` `enflame` setup warning, Kunlunxin BYO-NFD `"0780"` whitelist and udev rules, Biren BRML path and whole-card `runc` scope, External mode Pattern A/B examples (including `enflame.com/shared-gcu` External → Managed drain guidance), preflight check definitions, and updated `docs/README.md` routing. All lint subjects and unit suites pass cleanly.
      Verify: `make lint && make lint chart && make lint docs && make test && docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm bash -c "CGO_ENABLED=1 go test -race -count=1 ./binding/xpuml/... ./binding/brml/... ./binding/efml/... ./pkg/devicemanager/detector/... ./pkg/devicemanager/allocator/... ./pkg/devicemanager/preflight/..."`

### Test Plan

[ ] I/we understand the owners of the involved components may require updates to existing tests to make this
code solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates

- Migrate NFD PCI class whitelist parity assertions in [`pkg/worker/kuberess/chart_test.go`](../pkg/worker/kuberess/chart_test.go) to compare chart values against `nodefeature.GetNfdPciClassWhitelist()` (`T1`).
- Migrate `TestChartDeviceManagerPlacementSelectors` in [`pkg/worker/kuberess/chart_test.go`](../pkg/worker/kuberess/chart_test.go) to key scoped presence labels off `nodefeature.RequiresScopedPciPresenceLabel(manu)` (`T1`).
- Extend [`pkg/worker/kuberess/apps_nfd_node_feature_rule_test.go`](../pkg/worker/kuberess/apps_nfd_node_feature_rule_test.go) to cover multi-vendor `ScopedRules` (`VendorIDs []string`) and negative fixtures asserting `0780:8086` and `0200:1d22` remain `feature.gpustack.ai/acceleratable=false` (`T1`, `T7`).

#### Unit tests

Every added package must ship deterministic table-driven unit tests with fake libraries or synthetic fixtures. Coverage percentages are recorded when each implementation task lands:

- `binding/xpuml`: pending implementation — Linux `amd64` CGO tests against compiled `testdata/fake_xpuml.c` covering `dlopen` search/override, `IsAPIUnavailable()`, 128-byte struct sizes, memory/utilization/power/temperature/ECC/state/process queries, and cXPU/vXPU probes.
- `binding/brml`: pending implementation — Linux `amd64` CGO tests against compiled `testdata/fake_brml.c` covering `dlopen` search/override, `IsAPIUnavailable()`, GPU info, `nodeId`, health states, and V2/V1 process queries.
- `binding/efml`: pending implementation — Linux `amd64` CGO tests against compiled `testdata/fake_efml.c` covering `dlopen` `.so.1`-first search, `IsAPIUnavailable()`, `Efml*` queries, and probe-guarded `efmlDeviceGetDrsMode`/`efmlDeviceGetMigMode`.
- `pkg/nodefeature`: pending implementation — `knowns_test.go` (14 manufacturers, `GetPciVendorIDs`, `GetNfdPciClassWhitelist`, `RequiresScopedPciPresenceLabel`, env overrides, external shared Pattern A/B) and `unit_resources_preset_test.go` (`kunlunxin-p800`/`p900`/`r200`/`r300`, `biren-br104`/`br100`, `enflame-s60`/`s60g`/`t20`/`i20`).
- `pkg/devicemanager/detector/kunlunxin`: pending implementation — dual-vendor PCI pre-check, `classifyInitOrCountError`, `ConfirmedEmptyDetector` on all-split SR-IOV PFs, minor >= 255 and duplicate rejection, P800 idle sensor-fault health guard, `MonitorAccelerator`, and `AcceleratorProcessDetector` (`root_ns_pid` fallback and `deviceIDs` filtering).
- `pkg/devicemanager/detector/biren`: pending implementation — PCI pre-check, `classifyInitOrCountError`, `"Birentech "` / `"Biren "` normalization, duplicate `nodeId`/UUID rejection, health mapping, `MonitorAccelerator`, and `AcceleratorProcessDetector`.
- `pkg/devicemanager/detector/enflame`: pending implementation — PCI pre-check, `classifyInitOrCountError`, `"GCU-"` UUID normalization, health + ECC fallback, `MonitorAccelerator`, and `AcceleratorProcessDetector`.
- `pkg/devicemanager/allocator/kunlunxin`: pending implementation — `/dev/xpu<minor>` + `/dev/xpuctrl` + compact `XPU_VISIBLE_DEVICES` injection, fail-closed partial-grant / duplicate-minor / minor >= 255 / missing-node checks, `PreflightResponder` (rejecting `Sliced`/`Partitioned`/`None`), and `PreflightAccelerator` (`control-device`, `cxpu-capability`, `sriov-vxpu-mode`, simulated injection and sidecar visibility).
- `pkg/devicemanager/allocator/biren`: pending implementation — `/dev/biren/card_<nodeId>` + `BR_PHY_CARDS` injection, fail-closed checks, `PreflightResponder`, and `PreflightAccelerator` (`device-node`, simulated injection and sidecar visibility).
- `pkg/devicemanager/allocator/enflame`: pending implementation — env-only `ENFLAME_VISIBLE_DEVICES` injection, fail-closed checks, `PreflightResponder`, and `PreflightAccelerator` (`container-runtime` via `hostfs.OpenHostRoot` including empty `HostRoot` → `PreflightStateUnavailable` and symlink escape guard, `virt-drs-mode` without `EfmlShutdown()`, simulated injection and sidecar visibility).
- `pkg/devicemanager/detector`, `pkg/devicemanager/allocator`, `pkg/devicemanager/allocator/mock`, `pkg/devicemanager/mockspec`, `pkg/worker/kuberess`, `pkg/worker/controllers/worker`, `pkg/modelkernelkey`: pending implementation — update all 14-manufacturer guard suites (`detector_test.go`, `external_gating_test.go`, `allocator_test.go`, `mock/allocator_test.go`, `presets_test.go`, `chart_test.go`, `apps_nfd_node_feature_rule_test.go`, `apps_gpustack_operator_test.go`, `node_flavor_test.go`, `hardware_test.go`).

#### Integration tests

- Helm chart full-set and manufacturer-subset rendering tests verifying `RuntimeClass` `enflame` (and absence for `biren`/`kunlunxin`), `device-manager-{kunlunxin,biren,enflame}` placement selectors, hostPath mounts (`/usr/local/xpu`, `/usr/local/birensupa`), and Enflame utility env overrides (`pkg/worker/kuberess/chart_test.go`, `apps_gpustack_operator_test.go`).
- `gpustack-cpu-info` `NodeFeatureRule` rendering and label-scoping verification for dual-vendor Kunlunxin `0780` vs default-class Biren `1ee0` and Enflame `1e36` (`pkg/worker/kuberess/apps_nfd_node_feature_rule_test.go`).
- External mode (`Devices` gating and External Shared Pattern A/B) verification for `biren`, `enflame` (`enflame.com/shared-gcu`), and `kunlunxin` (`pkg/devicemanager/detector/external_gating_test.go`).
- Mock-mode allocator and worker flavor/queue reconciliation for `kunlunxin-p800`, `biren-br104`, and `enflame-s60` (`pkg/devicemanager/allocator/allocator_test.go`, `pkg/worker/controllers/worker/node_flavor_test.go`).

#### e2e tests

- **Chart and in-cluster Kind e2e (`gpustack-operator-chart-e2e`)**: Install the rendered chart into a Kind cluster, confirm `gpustack-cpu-info` `NodeFeatureRule` applies cleanly, confirm `RuntimeClass` `enflame` renders while `biren`/`kunlunxin` render none, and confirm DaemonSet node selectors match expected NFD labels.
- **CPU-only mock scheduling and fault-injection e2e (`gpustack-operator-e2e-chaos`)**: Run mock `device-manager` with `kunlunxin-p800`, `biren-br104`, and `enflame-s60` presets to verify `Devices` → `ResourceFlavor` → `ClusterQueue` → `LocalQueue` → `InstanceType` materialization, exclusive/shared scheduling, and fault-injection isolation without physical hardware.
- **Real-hardware bring-up (deferred until nodes are available)**: Run `gpustack-operator device-manager preflight` on physical Kunlunxin, Biren, and Enflame nodes to verify all four Open Questions before enabling Phase 2 `.sliced` or `.partitioned`.

## Alternatives

- **Split into three independent per-vendor specs.** Rejected. All three vendors touch the same shared operator contracts (`pkg/nodefeature/knowns.go`, `unit_resources_preset.yaml`, `chart/values.yaml`, `daemonset.yaml`, `chart_test.go`, and public docs). One unified spec keeps External mode, exporter alignment, preflight structure, and NFD scoping consistent while allowing per-vendor parallel implementation waves in `my-plan`.
- **Single PCI vendor ID (`1d22` or `2057`) for Kunlunxin.** Rejected. Kunlunxin's official kernel PCI table lists both `1d22` (P800 OAM and earlier P800 PCIe) and `2057` (P800 PCIe, P800 Pro OAM, and P900 OAM). A single vendor ID cannot cover heterogeneous Kunlunxin nodes under one DaemonSet.
- **Mount host `/usr/local/efsmi` + `/usr/lib/libefml.so` for `device-manager-enflame` instead of `runtimeInjectsDriver: true`.** Rejected. Enflame workloads already require `RuntimeClass` `enflame` (`runtimeInjectsDevices: true`). Running `device-manager-enflame` under the same `RuntimeClass` with `ENFLAME_VISIBLE_DEVICES=all` and `ENFLAME_DRIVER_CAPABILITIES=utility` fails fast when containerd lacks the `enflame` handler, avoids x86/arm64 library-path divergence, and matches NVIDIA, Moore Threads, and Denglin.
- **Use `xpu-smi -q -x` CLI parsing for Kunlunxin detection instead of `binding/xpuml`.** Rejected. `gpustack-operator` avoids shelling out to vendor CLIs for detection and monitoring, and XRE 5.0.21.47 supplies the official `xpuml.h` header and `libxpuml.so.1` shared library.
- **Ship Enflame legacy env-based `.sliced` or DRS `.partitioned` in Phase 1.** Rejected. Enflame `gcushare` v3.6.5 dropped legacy `ENFLAME_CONTAINER_SUB_CARD` isolation from its main allocation path, while DRS creation relies on `efsmi` CLI rather than a public C API in `efml.h`. Deferring to Phase 2 with read-only `virt-drs-mode` preflight checks avoids unverified runtime isolation claims.
- **Include Biren SVI / Kata virtualization support in Phase 1.** Rejected. Biren SVI is coupled to Kata / VFIO virtualization and host-static splitting, and other manufacturers do not have Kata allocation wired yet. Deferring SVI avoids piecemeal virtualization work and keeps cross-vendor Kata support unified later.

## Open Questions

All items below are intentionally tracked for first real-hardware `device-manager preflight` and bring-up alignment:

1. **Kunlunxin `XPU_VISIBLE_DEVICES` and `CUDA_VISIBLE_DEVICES` semantics inside containers**: Phase 1 injects granted `/dev/xpu<minor>` + `/dev/xpuctrl` and sets compact `XPU_VISIBLE_DEVICES=0,1,...,N-1`. Confirm on a real P800 node whether inference containers (such as `vllm-kunlun` or `xtrtllm`) also require `CUDA_VISIBLE_DEVICES` or tolerate omitting it, and whether `xpumlDeviceGetPowerUsage` returns milliwatts or watts across XRE 5.x releases.
2. **Kunlunxin Phase 2 cXPU container-binding protocol**: Confirm via `preflight` (`cxpu-capability`) and hardware testing how a container binds to a cXPU `instanceId` (`XPUML_CXPU_INST_ID_LEN = 12`) — containerd cgroup ID vs `CXPU_VISIBLE_DEVICES` / `CXPU_CONTAINER_*` env vars — before enabling `.sliced`.
3. **Biren `libbiren-ml.so.1` default host path and optional DRI node**: Confirm on a real Biren host whether `libbiren-ml.so.1` lives under `/usr/local/birensupa/driver/biren-smi/lib` or `/usr/lib`, and whether `/dev/dri/renderD128` is ever needed for compute-only workloads.
4. **Enflame containerd handler name, `efmlDevMemInfo_t` units, and Phase 2 DRS**: Confirm on a real Enflame TopsRider node that containerd registers handler `enflame` and injects `libefml.so` under `ENFLAME_VISIBLE_DEVICES=all` + `ENFLAME_DRIVER_CAPABILITIES=utility`, confirm whether `efmlDevMemInfo_t.mem_total_size` and `mem_used` report bytes or MiB on current drivers, and inspect `virt-drs-mode` preflight output to scope Phase 2 DRS `.partitioned`.
