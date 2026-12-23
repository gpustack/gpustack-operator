# Spec: Denglin GPU Whole-Card Support via DLML Detection and dlrt Runtime-Class Allocation

Status: Shipped
Type: Feature

## Summary

Add Denglin KS-series co-processors as the eleventh known accelerator manufacturer in `gpustack-operator`. Align the integration with [`gpustack/runtime` PR #56](https://github.com/gpustack/runtime/pull/56) (commit `c8d5c89`), [PR #66](https://github.com/gpustack/runtime/pull/66) (commit `fbfbce4`, Docker `dlrt` deployer), [PR #67](https://github.com/gpustack/runtime/pull/67) (commit `e273a2e`, DLML detector), [gpustack/gpustack issue #7066](https://github.com/gpustack/gpustack/issues/7066), and the vendor's [hardware-tested reply](https://github.com/gpustack/gpustack/issues/7066#issuecomment-7833444622). Denglin's `libdlml.so` management library exposes an NVML-compatible ABI whose symbol subset `pydlml` discloses. Detection therefore follows the binding-vendor pattern: sysfs supplies presence, BDF, and PCI/NUMA topology, while a generated CGO binding to `libdlml.so` supplies identity, capacity, physical minors, and live usage. The `device-manager-denglin` DaemonSet receives `libdlml.so` through `runtimeInjectsDriver` under RuntimeClass `dlrt` with `DENGLIN_DEVICES=all`. Allocation stays whole-card only: the allocator writes granted physical minors into `DENGLIN_DEVICES`, and `dlrt` injects the device nodes. The operator never executes `dlsmi`.

## Motivation

### Goals

- Onboard Denglin KS-series (for example KS38) Linux nodes through the standard NFD → Device Manager → `Devices` → `ResourceFlavor` / `ClusterQueue` / `LocalQueue` / `AcceleratorType` / `InstanceType` chain. Read `libdlml.so` through `runtimeInjectsDriver` with `DENGLIN_DEVICES=all`, with no Denglin `hostPath` mount and no driver files bundled into the operator image.
- Let cluster users request `denglinai.com/gpu` (exclusive or shared) from `Pod`, `Instance`, and `ModelDeployment` workloads. The allocator passes physical device minors in `DENGLIN_DEVICES`, and the host's `dlrt` runtime exposes only the granted cards.
- Publish only sourced facts. Identity, capacity, physical minor, and usage come from `libdlml.so`. Presence and PCI/NUMA topology come from sysfs. Health stays fail-open, matching `gpustack/runtime` PR #67.
- Keep physical-minor semantics consistent across detection and allocation. The detector records each card's DLML physical minor in `Accelerator.PhysicalIndexes` (`[]uint32{minor}`), and the allocator reads `PhysicalIndexes[0]` to emit `DENGLIN_DEVICES` in grant order.
- Support Helm chart mode, CPU-only mock mode (`mockspec`), and operator documentation with full contract-test parity so scheduling validates without Denglin hardware.

### Non-Goals

- **No `dlsmi` execution.** `gpustack/runtime` dropped `dlsmi` in PR #67. `dlsmi` is not self-contained (it fails with `"Failed to load ml library"` without `libdlml.so`).
- **No logical slicing (`.sliced`) and no hardware partitioning (`.partitioned`).** Denglin registers no `partitionKind`. This matches the initial whole-device scope in issue #7066.
- **No direct device-node injection, no CDI channel, and no driver bundling.** `runtimeInjectsDevices` leaves `/dev` injection to `dlrt`. `runtimeInjectsDriver` delivers `libdlml.so` to `device-manager-denglin`, so no `vendor-libs` auto-sync domain applies.
- **No mandatory optional-metric queries.** Temperature and power usage publish only when DLML answers. Failed or absent symbols report zero and log once.
- **No vLLM runner images and no model catalog entries.** The `dl` backend and inference images belong to `gpustack/gpustack` (issue #7066 step 3), not to this operator.
- **No `CUDA_VISIBLE_DEVICES` injection in Phase 1.** In PR #66, the Docker deployer adds `CUDA_VISIBLE_DEVICES` only for privileged workloads while `dlrt` handles normal containers via `DENGLIN_DEVICES`. Whether the Kubernetes allocator should also set `CUDA_VISIBLE_DEVICES` stays Open Question 2.

## Proposal

Introduce `denglin` as the eleventh known accelerator manufacturer across `pkg/nodefeature`, `binding/dlml`, `pkg/devicemanager`, the Helm chart, `mockspec`, and documentation. All ten existing manufacturers keep their NFD rules, RuntimeClasses, node selectors, and defaults unchanged.

### User Stories

#### Story 1 — Discovery and the scheduling chain
As a cluster operator, I want `gpustack-operator` to discover Denglin co-processors on Linux nodes — presence and topology from sysfs, identity and metrics from `libdlml.so` reached through `dlrt` — and publish them into `Devices`, `AcceleratorType`, `InstanceType`, and Kueue queues, so that Denglin pools and CPU pools coexist cleanly with no Denglin files mounted or bundled.

#### Story 2 — Whole-card allocation through `dlrt`
As a cluster user, I want to request `denglinai.com/gpu` in `Pod`, `Instance`, and `ModelDeployment` workloads, so that the host's `dlrt` OCI runtime exposes only the granted cards — named by non-contiguous physical minors in `DENGLIN_DEVICES` — without a Denglin-specific Kubernetes device plugin or CDI generator.

#### Story 3 — Sourced monitoring
As a cluster operator, I want Denglin monitoring to publish only facts it can source — DLML memory usage and core utilization, optional temperature and power usage when DLML answers, and fail-open health — so that I never see fabricated metrics or lose working cards over an optional-metric error.

#### Story 4 — Hardware-less validation and operations docs
As a contributor and operator, I want Helm chart mode, CPU mock mode (`denglin-ks38.yaml` preset), and prerequisite docs to support Denglin with full contract-test parity, so that I can validate scheduling without Denglin hardware and prepare production nodes from explicit setup steps.

### Core Features & Acceptance Criteria

1. **Manufacturer identity and standard PCI matching**
   - Register `ManufacturerDenglin = "denglin"` in [`pkg/nodefeature/knowns.go`](../pkg/nodefeature/knowns.go) with PCI vendor ID `"1e27"`, acceleratable resource name `"denglinai.com/gpu"` (reflecting the device type like every other operator manufacturer — `nvidia.com/gpu`, `amd.com/gpu`, `iluvatar.com/gpu`, `intel.com/gpu` — rather than `gpustack/runtime`'s normalized `<vendor>/devices` key), `runtimeName` set to `"dlrt"` (vendor-confirmed Docker handler backed by `/usr/local/bin/dlgpu_runtime`), and no `partitionKind`. Keep the standard `GPUSTACK_DENGLIN_*` environment overrides.
   - PCI vendor ID standing: the [PCI SIG member registry](https://pcisig.com/membership/member-companies) assigns `0x1E27` to Shanghai Denglin Technologies Co., Ltd. Community `pci.ids` does not carry `1e27` yet; sysfs matching compares raw vendor bytes and does not consult `pci.ids`.
   - Use the default PCI class prefixes (`02`, `03`, `0b`, `12`) with no per-vendor class restriction. Vendor `1e27` is Denglin-exclusive, so Intel-style class scoping and `ConfirmedEmptyDetector` are unnecessary. (`gpustack/runtime` matches `0x0b` alone; keeping the operator's broader default avoids missing future Denglin PCI classes.)
   - Add `ManufacturerDenglin` to `_UnitResourcesPresetManufacturers` in [`pkg/nodefeature/unit_resources_preset.go`](../pkg/nodefeature/unit_resources_preset.go) and add a `denglin` family in [`pkg/nodefeature/unit_resources_preset.yaml`](../pkg/nodefeature/unit_resources_preset.yaml): `ks38` → family `denglin-ks38`, tier `medium` (32 GiB VRAM). Because token matching splits on spaces and hyphens, prefix `ks38` matches `"KS38"`, `"Denglin KS38"`, `"KS38 QUAD-0"`, and `"KS38 QUAD-1"`.
   - Keep [`pkg/worker/kuberess/apps_nfd_node_feature_rule.go`](../pkg/worker/kuberess/apps_nfd_node_feature_rule.go) unchanged. Denglin flows through the default vendor list, and `device-manager-denglin` uses node selector `feature.node.kubernetes.io/pci-1e27.present: "true"`.
   - Add `global.manufacturers.denglin` to [`deploy/gpustack-operator/chart/values.yaml`](../deploy/gpustack-operator/chart/values.yaml) with `pciVendorID: "1e27"`, `resourceName: denglinai.com/gpu`, `runtimeName: dlrt`, `runtimeInjectsDriver: true`, and `runtimeInjectsDevices: true`. Regenerate `values.schema.json` and the chart README. [`runtimeclass.yaml`](../deploy/gpustack-operator/chart/templates/device-manager/runtimeclass.yaml) renders RuntimeClass `dlrt` with `handler: dlrt`. `device-manager-denglin` attaches `runtimeClassName: dlrt`, sets `DENGLIN_DEVICES=all` so DLRT injects DLML and every manageable device, and uses no Denglin `hostPath` mount.
   - Chart parity tests in [`pkg/worker/kuberess/chart_test.go`](../pkg/worker/kuberess/chart_test.go) pass with `denglin` present and across manufacturer subsets. They assert the standard NFD selector, RuntimeClass `dlrt`, `device-manager-denglin` under `dlrt` with `DENGLIN_DEVICES=all`, no Denglin `hostPath` mount, and no partition family.

2. **DLML binding and detector**
   - Generate CGO binding `binding/dlml` from `gen/binding/dlml` (`make generate dlml`) using the 13 NVML-ABI symbols consumed by this operator, as disclosed by `gpustack/runtime` PR #67's `pydlml`:
     `nvmlInit_v2`, `nvmlShutdown`, `nvmlSystemGetDriverVersion`, `nvmlDeviceGetCount_v2`, `nvmlDeviceGetHandleByIndex_v2`, `nvmlDeviceGetName`, `nvmlDeviceGetUUID`, `nvmlDeviceGetPciInfo_v3`, `nvmlDeviceGetMinorNumber`, `nvmlDeviceGetMemoryInfo`, `nvmlDeviceGetUtilizationRates`, `nvmlDeviceGetTemperature`, `nvmlDeviceGetPowerUsage`.
     (`nvmlDeviceGetPowerManagementDefaultLimit` is omitted because `DevicesGroup` and `AcceleratorMetrics` carry no power-limit capacity field.)
   - Load `libdlml.so` via [`binding/dl`](../binding/dl/dl.go), the shared `dlopen` loader used by all vendor bindings.
   - Implement `pkg/devicemanager/detector/denglin/` and register it in [`pkg/devicemanager/detector/detector_linux.go`](../pkg/devicemanager/detector/detector_linux.go). Run the sysfs PCI pre-check via `binding.GetPCIDevices([]string{_PciVendor}, nil)`; `noPciCheck` bypasses it as for other vendors. If `nvmlInit_v2` fails with driver/library unavailable, log and return no devices.
   - Join DLML devices with sysfs PCI records by normalized BDF (`0000:bb:dd.f`, lowercase). Log and skip any DLML device with no matching sysfs entry when `!noPciCheck`.
   - Set `Accelerator.ID` to the DLML UUID (`nvmlDeviceGetUUID`), matching [`pkg/devicemanager/detector/nvidia/device.go`](../pkg/devicemanager/detector/nvidia/device.go) and `gpustack/runtime`'s `Device.uuid`. Group devices by `(name, memory)` with `device.ConstructGroupID(Manufacturer, name, memory)`.
   - Read `DevicesGroup.Name`, `DevicesGroup.Memory` (in MiB via `device.ConvertBytesToMiB`), and `DevicesGroup.DriverVersion` from DLML at runtime. Normalize each DLML device name by trimming whitespace, stripping a trailing `-{digits}` chip index suffix (`-[0-9]+$`), and stripping a trailing multi-chip board token (`DUAL` / `QUAD`) whenever a non-empty prefix remains (so `"KS38 QUAD-0"` through `"KS38 QUAD-3"`, `"KS38 QUAD"`, `"KS38 DUAL-0"`, and `"KS38-0"` all normalize to `"KS38"`, while `"QUAD-0"` stays `"QUAD"` and `"-0"` is never emptied). Use no static SKU table and no generic-name fallback. Skip and log any card with an empty name, empty UUID, or non-positive memory total.
   - Isolate per-card unqueryable DLML errors (`GPU_IS_LOST`, `RESET_REQUIRED`, `INSUFFICIENT_POWER`, `IRQ_ISSUE`, `UNKNOWN`), following the NVIDIA detector's `handleCardQueryError` pattern. Return a hard error on duplicate UUIDs or duplicate physical minors, mirroring `gpustack/runtime` PR #67.
   - Order enumerated cards deterministically by normalized BDF. Assign 0-based logical `Accelerator.Index` (satisfying `api/worker/v1alpha1/devices.go` and `deviceplugin.AllocatedAccelerators`) and store the DLML physical minor (`nvmlDeviceGetMinorNumber`) in `Accelerator.PhysicalIndexes = []uint32{minor}`. Skip a card whose minor query fails with an unqueryable error; fail the pass on a driver-wide error.
   - Keep health fail-open: set `Status.Unhealthy = false`, matching PR #67.
   - Build topology through `device.ConstructTopology(pciBusId, pciDev.Root, pciDev.Class, pciDev.Switches)`, which populates PCI bus/root/class, NUMA affinity (`binding.GetNumaNodeByBDF`), and CPU affinity (`binding.MapNumaNodeStrToCPUAffinity`). Publish no device-to-device distance matrix.

3. **Sourced monitor pass**
   - `MonitorAccelerator` emits one `device.AcceleratorMetrics` row per card keyed by DLML UUID:
     - `Memory` and `MemoryUsage` (MiB) from `nvmlDeviceGetMemoryInfo`.
     - `CoresUtilization` from `nvmlDeviceGetUtilizationRates` (`gpu`).
     - `MemoryUtilization` derived from `MemoryUsage` and `Memory`.
     - `Temperature` (`nvmlDeviceGetTemperature` with `NVML_TEMPERATURE_GPU`) and `PowerUsage` (milliwatts converted to Watts from `nvmlDeviceGetPowerUsage`) are probe-guarded: if the symbol is absent or returns a DLML error, report `0` and log once.
     - `Unhealthy` stays `false`.
   - Do not implement `AcceleratorProcessDetector` or `AcceleratorPartitionDetector`.

4. **Env-only allocator and preflighter**
   - Implement `pkg/devicemanager/allocator/denglin/` and register it in [`pkg/devicemanager/allocator/allocator_linux.go`](../pkg/devicemanager/allocator/allocator_linux.go) and [`pkg/devicemanager/preflight/preflight_linux.go`](../pkg/devicemanager/preflight/preflight_linux.go).
   - Serve `Exclusive`, `Shared` (when `!opts.NoShared`), and `Visibility`. Register no `Sliced` and no `Partitioned` server.
   - Do **not** wire `deviceplugin.InjectionResolver` with an empty `CDIKind` (empty `CDIKind` would emit malformed `=<id>` CDI strings if CDI or `auto` strategy were configured). Emit the environment response directly, matching [`pkg/devicemanager/allocator/iluvatar/deviceplugin.go`](../pkg/devicemanager/allocator/iluvatar/deviceplugin.go) and [`pkg/devicemanager/allocator/ascend/deviceplugin.go`](../pkg/devicemanager/allocator/ascend/deviceplugin.go):
     ```go
     Envs: map[string]string{"DENGLIN_DEVICES": strings.Join(minors, ",")}
     ```
   - Read each granted card's physical minor from `accel.PhysicalIndexes[0]`, in the order returned by `deviceplugin.AllocatedAccelerators`. Non-contiguous minors (for example `9,11`) are valid and tested.
   - Fail closed with an error if the allocated accelerator list is empty, if any card has an empty `PhysicalIndexes` slice, or if two granted cards carry the same physical minor. Never inject device nodes, CDI annotations, driver mounts, or `CUDA_VISIBLE_DEVICES`.
   - Implement `NewPreflighter` in `pkg/devicemanager/allocator/denglin/` satisfying both `device.AcceleratorPreflighter` and `deviceplugin.AcceleratorInjectionPreflighter`:
     - `PreflightResponder(mode)` serves `Exclusive`, `Shared`, and `Visibility` via `newServer` inside `deviceplugin.NewPreflightRedirect()`. It rejects `Sliced`, `Partitioned`, and `None` with an error, a nil responder, and untouched redirect globals (matching [`pkg/devicemanager/allocator/intel/preflight.go`](../pkg/devicemanager/allocator/intel/preflight.go)).
     - `PreflightAccelerator` returns a Note-only `PreflightGroup` with no per-card checks (matching [`pkg/devicemanager/allocator/iluvatar/preflight.go`](../pkg/devicemanager/allocator/iluvatar/preflight.go)). The Note states that Denglin does not support logical slicing or hardware partitioning and that `dlrt` owns device injection from `DENGLIN_DEVICES` without an allocation-time driver call.

5. **Mock, presets, tests, and documentation**
   - Add `pkg/devicemanager/mockspec/presets/denglin-ks38.yaml` (`manufacturer: denglin`, group name `KS38`, memory `32768`, two whole-card accelerators with 0-based `index`, non-empty `physicalIndexes`, BDF/NUMA topology, and zero usage rows).
   - Add the whole-card-only expectation to [`pkg/devicemanager/mockspec/presets_test.go`](../pkg/devicemanager/mockspec/presets_test.go).
   - Add `nodefeature.ManufacturerDenglin: "DENGLIN_DEVICES"` to [`pkg/devicemanager/allocator/mock/env.go`](../pkg/devicemanager/allocator/mock/env.go) and cover it in [`pkg/devicemanager/allocator/mock/allocator_test.go`](../pkg/devicemanager/allocator/mock/allocator_test.go). Note: the mock allocator injects `AllocatedAcceleratorIDs` (mock card IDs) into `DENGLIN_DEVICES` with zero host devices and mounts, matching every other mock manufacturer.
   - Add KS38 coverage to [`pkg/worker/controllers/worker/node_flavor_test.go`](../pkg/worker/controllers/worker/node_flavor_test.go), [`pkg/nodefeature/knowns_test.go`](../pkg/nodefeature/knowns_test.go), [`pkg/nodefeature/unit_resources_preset_test.go`](../pkg/nodefeature/unit_resources_preset_test.go), and [`pkg/modelkernelkey/hardware_test.go`](../pkg/modelkernelkey/hardware_test.go).
   - Update [`docs/getting-started/vendor-prerequisites.md`](../docs/getting-started/vendor-prerequisites.md), [`docs/reference/devices-discovery.md`](../docs/reference/devices-discovery.md), [`docs/reference/instance-type-unit-resources.md`](../docs/reference/instance-type-unit-resources.md), [`docs/modules/devices/requests.md`](../docs/modules/devices/requests.md), [`docs/README.md`](../docs/README.md), and [`README.md`](../README.md). Run `make lint docs`.

### Notes / Constraints / Caveats

- **Vendor contract evidence.**
  - `gpustack/runtime` PR #56 (`c8d5c89`) recorded a 32-card KS38 host, hybrid NVIDIA+Denglin hosts, sysfs BDF NUMA node 0, fail-open health, whole-card allocation, and the `detect_output_denglin_ks38.json` sample (`"KS38 QUAD-0"` and `"KS38 QUAD-1"`, indexes 8, 9, 12).
  - `gpustack/runtime` PR #66 (`fbfbce4`) mapped its normalized runtime resource key (`denglinai.com/devices`) to Docker runtime `dlrt`, `DENGLIN_DEVICES` (plus `CUDA_VISIBLE_DEVICES` for privileged workloads), rejected empty CDI kinds, and verified on hardware that selecting minors `10,12` exposes container-local indexes `0,1` with physical minors `10,12`. (As with every other manufacturer, `gpustack-operator` advertises the device-specific Kubernetes resource `denglinai.com/gpu` rather than the runtime's normalized `*/devices` key.)
  - `gpustack/runtime` PR #67 (`e273a2e`) replaced `dlsmi` with `pydlml` (`libdlml.so`), assigned `Device.index` from `nvmlDeviceGetMinorNumber`, kept fail-open health, and verified physical minors `8,10` and `9,11` on driver `2.5.47` inside `gpustack/gpustack:main` under `--runtime=dlrt`.
  - The Dec 18 vendor reply on [issue #7066](https://github.com/gpustack/gpustack/issues/7066#issuecomment-7833444622) confirmed that `--runtime=dlrt` with `DENGLIN_DEVICES` injects `libdlml.so` under `/usr/lib` and `/usr/lib64` and selected device nodes with no manual mounts.
  - The Dec 23 [hardware validation](https://github.com/gpustack/gpustack/issues/7066#issuecomment-7977201581) found that DLRT does not inject DLML or devices when no selection variable is present. With `DENGLIN_DEVICES=all`, preflight detected `KS38 x32`, and detect returned one 32-device `KS38` group with physical minors 0–31. `DL_DEVICES=all` also triggers injection, but the operator keeps `DENGLIN_DEVICES` for parity with its allocator and `gpustack/runtime`.
- **Multi-chip naming (`KS38 QUAD-0`..`KS38 QUAD-3`).** Vendor confirmation in [issue #7066](https://github.com/gpustack/gpustack/issues/7066#issuecomment-7906545639) established that `KS38 QUAD` is a quad-chip board (8 boards × 4 independent 32 GiB chips, compute cap 7.0, same PCI device/subsystem IDs, validated on TP8×PP3 vLLM across all four suffixes) and recommended normalizing all four variants to common accelerator name `KS38`. Phase 1 strips trailing `-{digits}` and `DUAL`/`QUAD` tokens so all chips share one `"KS38"` group while `DeviceTopology` carries sysfs `PciSwitches`/`PciRootID`/`NumaAffinity`. The Dec 23 detect output confirmed that each board's four chips have distinct first switches and share the next board-level switch, so no additional `board_id` field is needed for Phase 1 board grouping.
- **Identifier parity.** `Accelerator.ID` is the DLML UUID (`GPU-…`), matching `gpustack/runtime`'s `Device.uuid`. Physical minors live in `Accelerator.PhysicalIndexes[0]`, matching `gpustack/runtime`'s `Device.index` and `DENGLIN_DEVICES`.
- **`dlrt` is a host prerequisite for both detection and workloads.** The chart renders RuntimeClass `dlrt`; it does not install `dlrt`. It sets `DENGLIN_DEVICES=all` on `device-manager-denglin`, while workload grants carry only the selected physical minors. If containerd on a Denglin node lacks the `dlrt` handler, `device-manager-denglin` and workloads fail loudly at Pod creation.
- **`pci.ids` lag.** `lspci` without `-n` shows an unknown vendor for `1e27` until `pci.ids` adds it. Detection is unaffected because sysfs checks raw bytes and DLML reports device names.

### Boundaries

- **Always:**
  - Keep all ten existing manufacturers' NFD rules, node selectors, RuntimeClasses, and defaults unchanged.
  - Keep health fail-open and publish only sourced figures from sysfs and DLML.
  - Store DLML physical minors in `Accelerator.PhysicalIndexes` and keep `Accelerator.Index` as a 0-based logical index.
  - Keep Denglin on the standard NFD label path and standard DaemonSet node selector.
  - Run `make generate dlml`, `make generate chart`, all matching lint targets (`make lint`, `make lint chart`, `make lint docs`), and unit tests on touched packages.
- **Ask first:**
  - Adding `board_id`, original DLML name, or chip-suffix fields to `api/worker/v1alpha1` `DeviceTopology` (real detect output already confirms that sysfs `PciSwitches` groups chips per board).
  - Injecting `CUDA_VISIBLE_DEVICES` alongside `DENGLIN_DEVICES` in the allocator (Open Question 2).
  - Gating temperature and power queries behind a default-off switch if hardware tests show latency.
  - Changing NFD's global `deviceLabelFields` or `deviceClassWhitelist`.
- **Never:**
  - Execute `dlsmi` or any host vendor CLI from `device-manager`.
  - Pass an empty `CDIKind` to `deviceplugin.InjectionResolver`.
  - Guess or hardcode a Denglin `/dev/...` path; `dlrt` owns device-node injection.
  - Bundle Denglin driver artifacts in the operator image or add a `vendor-libs` auto-sync domain.
  - Register a `partitionKind` for Denglin or serve `.sliced` / `.partitioned` resources.

### Risks and Mitigations

- **containerd `dlrt` registration remains unverified** → Docker registration is confirmed as `dlrt` (`/usr/local/bin/dlgpu_runtime`), and Docker hardware validation confirmed that `DENGLIN_DEVICES=all` is required for DLML injection. The chart now supplies that variable. Containerd/Kubernetes handler registration and Device Manager startup still require a real cluster check; a different handler name is a `values.yaml` override. Open Question 1 tracks the remaining cluster validation.
- **Multi-chip `KS38 QUAD-0`..`KS38 QUAD-3` names split one host into multiple pools** → Vendor confirmed in [issue #7066](https://github.com/gpustack/gpustack/issues/7066#issuecomment-7906545639) that all four chips share one `KS38` pool; Phase 1 strips trailing `-{digits}` and `DUAL`/`QUAD` suffixes so all chips normalize to `"KS38"` (`denglin-ks38` preset tier).
- **Detection depends on `dlrt` handler availability** → `runtimeInjectsDriver` causes `device-manager-denglin` to fail at Pod creation when `dlrt` is absent, matching NVIDIA and Moore Threads. Document containerd setup and self-checks in `vendor-prerequisites.md`.
- **DLML ABI drift** → `binding/dlml` pins the 13 disclosed NVML-subset symbols; a renamed or removed symbol fails explicitly at `dlsym`. Fake-library CGO tests pin the struct layout and return handling.
- **Driver present but DLML unusable** → `nvmlInit_v2` failure logs an error and reports no devices. The node keeps its NFD label and publishes no capacity instead of fabricating a card.
- **Optional metrics misbehave on real hardware** → Temperature and power usage are probe-guarded with zero-and-log-once fallback. If hardware testing measures latency, gate them behind a switch (Ask first).
- **Ten-vendor contract-test regressions** → Re-run `knowns`, `unit_resources_preset`, `chart_test`, `apps_gpustack_operator_test`, `node_flavor_test`, `mockspec`, `allocator/mock`, and `modelkernelkey` across all eleven manufacturers and subsets.
- **Hybrid NVIDIA+Denglin hosts** → Each detector matches its exclusive PCI vendor ID (`10de` vs `1e27`) and loads its own shared library (`libnvidia-ml.so.1` vs `libdlml.so`).

## Design Details

### Commands

Pinned build and test environments:
- **Local (macOS, `darwin/arm64`)**: `make generate chart`, `make lint`, `make lint chart`, `make lint docs`, and non-Linux/host Go unit tests (`pkg/nodefeature`, `pkg/worker/kuberess`, `pkg/worker/controllers/worker`, `pkg/devicemanager/mockspec`, `pkg/devicemanager/allocator/mock`, `pkg/modelkernelkey`).
- **Docker (`linux/amd64`, `golang:1.27.3-bookworm`)**: `make generate dlml` (if host lacks Linux cgo headers) and Linux-only CGO binding, detector, allocator, and preflight tests.

```bash
# Generate the DLML binding from gen/binding/dlml
make generate dlml

# Regenerate Helm chart schema and README after editing deploy/gpustack-operator/chart/values.yaml
make generate chart

# Lint Go, Helm chart, and Markdown docs (run each touched subject's target)
make lint
make lint chart
make lint docs

# Targeted local Go unit tests
CGO_ENABLED=1 go test -race -count=1 \
  ./pkg/nodefeature/... \
  ./pkg/worker/kuberess/... \
  ./pkg/worker/controllers/worker/... \
  ./pkg/devicemanager/... \
  ./pkg/modelkernelkey/...

# Linux-only CGO binding, detector, allocator, and preflight tests via Docker (linux/amd64)
docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm \
  bash -c "CGO_ENABLED=1 go test -race -count=1 ./binding/dlml/... ./pkg/devicemanager/detector/... ./pkg/devicemanager/allocator/... ./pkg/devicemanager/preflight/..."

# Full unit suite
make test
```

Explicit-only validation hooks to offer at build time (per `AGENTS.md`):
- `gpustack-operator-chart-e2e` for the chart row, RuntimeClass `dlrt`, and DaemonSet rendering.
- `gpustack-operator-e2e-chaos` for the mock `denglin-ks38` preset, scheduling, and multi-node scale verification.
- `gpustack-operator-e2e` is not triggered (no reconcile, webhook, or extension-apiserver changes).

### Project Structure

Existing paths modified and proposed new paths (marked **new**):

```text
gen/binding/dlml/                                        # new: c-for-go config + minimal NVML-subset header (13 symbols)
binding/dlml/                                            # new: generated CGO binding + dlopen wrapper for libdlml.so via binding/dl
pkg/nodefeature/knowns.go                                # add ManufacturerDenglin, vendor 1e27, resource denglinai.com/gpu, runtimeName dlrt
pkg/nodefeature/knowns_test.go                           # denglin identity coverage
pkg/nodefeature/unit_resources_preset.go                 # register ManufacturerDenglin in _UnitResourcesPresetManufacturers
pkg/nodefeature/unit_resources_preset.yaml               # add denglin family with ks38 prefix (tier medium)
pkg/nodefeature/unit_resources_preset_test.go            # ks38 preset lookup coverage (including QUAD-0/1 names)
pkg/devicemanager/detector/detector_linux.go             # register denglin detector
pkg/devicemanager/detector/denglin/                      # new: sysfs pre-check + DLML detector, monitor, testdata/fake_dlml.c, unit tests
pkg/devicemanager/allocator/allocator_linux.go           # register denglin allocator
pkg/devicemanager/allocator/denglin/                     # new: env-only allocator (DENGLIN_DEVICES) + preflighter + unit tests
pkg/devicemanager/preflight/preflight_linux.go           # register denglin preflighter
pkg/devicemanager/allocator/mock/env.go                  # map ManufacturerDenglin -> DENGLIN_DEVICES
pkg/devicemanager/allocator/mock/allocator_test.go       # assert DENGLIN_DEVICES mapping in mock allocator tests
pkg/devicemanager/mockspec/presets/denglin-ks38.yaml     # new: KS38 whole-card mock preset
pkg/devicemanager/mockspec/presets_test.go               # add denglin-ks38 whole-card-only expectation
pkg/modelkernelkey/hardware_test.go                      # add denglin-ks38 family normalization case
pkg/worker/kuberess/chart_test.go                        # denglin parity: NFD selector, RuntimeClass dlrt, under-class manager, no hostPath, subsets
pkg/worker/controllers/worker/node_flavor_test.go        # KS38 unit-resource flavor coverage
deploy/gpustack-operator/chart/values.yaml               # add global.manufacturers.denglin (+ regenerated values.schema.json, README.md)
docs/getting-started/vendor-prerequisites.md             # driver suite, dlrt handler registration, sysfs + DLML self-checks
docs/reference/devices-discovery.md                      # DLML identity/metrics, PhysicalIndexes minor semantics, UUID parity, fail-open health
docs/reference/instance-type-unit-resources.md           # ks38 entry and rationale
docs/modules/devices/preflight.md                        # Denglin preflight command and check coverage
docs/modules/devices/requests.md                         # denglinai.com/gpu exclusive/shared support
docs/README.md                                           # vendor list routing
README.md                                                # list Denglin support
```

### Code Style

Follow the repository's Go conventions: `snake_case` filenames, explicit error handling, plain short comments without decorative symbols or spec task IDs, and table-driven tests.

The env-only allocator emits `DENGLIN_DEVICES` directly from each card's `PhysicalIndexes[0]` (mirroring [`pkg/devicemanager/allocator/iluvatar/deviceplugin.go`](../pkg/devicemanager/allocator/iluvatar/deviceplugin.go) and [`pkg/devicemanager/allocator/ascend/deviceplugin.go`](../pkg/devicemanager/allocator/ascend/deviceplugin.go)), without `deviceplugin.InjectionResolver`:

```go
func visibleDevices(accels []deviceplugin.AllocatedAccelerator) (string, error) {
	if len(accels) == 0 {
		return "", errors.New("no allocated denglin accelerator found")
	}
	seen := make(map[uint32]string, len(accels))
	minors := make([]string, 0, len(accels))
	for i := range accels {
		accel := accels[i].Accel
		if len(accel.PhysicalIndexes) == 0 {
			return "", fmt.Errorf("denglin accelerator %q carries no physical minor index", accel.ID)
		}
		minor := accel.PhysicalIndexes[0]
		if owner, dup := seen[minor]; dup {
			return "", fmt.Errorf("denglin accelerators %q and %q share physical minor %d", owner, accel.ID, minor)
		}
		seen[minor] = accel.ID
		minors = append(minors, strconv.FormatUint(uint64(minor), 10))
	}
	return strings.Join(minors, ","), nil
}
```

Detector unit tests follow the binding-vendor pattern: compile `testdata/fake_dlml.c` at test time into a temporary `libdlml.so`, script per-call DLML answers, and assert Go behavior across healthy, unqueryable, duplicate, and absent-symbol paths.

### Implementation Plan

- [x] **T1 · Add DLML binding generator config and generated `binding/dlml` package**
      Blocked by: None
      Owns: `gen/binding/dlml/**`, `binding/dlml/**`
      Gate: review
      Acceptance: `gen/binding/dlml` declares the minimal NVML-subset header covering the 13 consumed DLML symbols (`nvmlInit_v2`, `nvmlShutdown`, `nvmlSystemGetDriverVersion`, `nvmlDeviceGetCount_v2`, `nvmlDeviceGetHandleByIndex_v2`, `nvmlDeviceGetName`, `nvmlDeviceGetUUID`, `nvmlDeviceGetPciInfo_v3`, `nvmlDeviceGetMinorNumber`, `nvmlDeviceGetMemoryInfo`, `nvmlDeviceGetUtilizationRates`, `nvmlDeviceGetTemperature`, `nvmlDeviceGetPowerUsage`) and `config.yaml`; `make generate dlml` produces clean `binding/dlml` loading `libdlml.so` through `binding/dl`; binding unit tests pass against a compiled fake `libdlml.so` on Linux (`CGO_ENABLED=1`) including absent-symbol handling.
      Verify: `make generate dlml && make lint && docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm bash -c "CGO_ENABLED=1 go test -race -count=1 ./binding/dlml/..."`

- [x] **T2 · Register Denglin manufacturer, DLML detector, Helm chart row, and mock preset**
      Blocked by: T1
      Owns: `pkg/nodefeature/knowns.go`, `pkg/nodefeature/knowns_test.go`, `pkg/nodefeature/unit_resources_preset.go`, `pkg/nodefeature/unit_resources_preset.yaml`, `pkg/nodefeature/unit_resources_preset_test.go`, `pkg/devicemanager/detector/detector_linux.go`, `pkg/devicemanager/detector/denglin/**`, `deploy/gpustack-operator/chart/values.yaml`, `deploy/gpustack-operator/chart/values.schema.json`, `deploy/gpustack-operator/chart/README.md`, `pkg/worker/kuberess/chart_test.go`, `pkg/worker/controllers/worker/node_flavor_test.go`, `pkg/devicemanager/mockspec/presets/denglin-ks38.yaml`, `pkg/devicemanager/mockspec/presets_test.go`, `pkg/devicemanager/allocator/mock/env.go`, `pkg/devicemanager/allocator/mock/allocator_test.go`, `pkg/modelkernelkey/hardware_test.go`
      Gate: review
      Acceptance: Atomic landing keeps all five all-known-manufacturer guard suites (`detector_test.go`, `chart_test.go`, `unit_resources_preset_test.go`, `presets_test.go`, `mock/allocator_test.go`) green at eleven manufacturers. `knowns.go` registers `denglin` (vendor `1e27`, resource `denglinai.com/gpu`, runtimeName `dlrt`, no `partitionKind`); `unit_resources_preset.yaml` maps `ks38` to `denglin-ks38` (tier `medium`, matching `KS38`, `Denglin KS38`, `KS38 QUAD`, and `KS38 QUAD-0..3`). `detector/denglin` joins sysfs PCI records with DLML by normalized BDF, normalizes DLML device names by trimming whitespace and stripping trailing `-{digits}` and `DUAL`/`QUAD` suffixes (keeping non-empty prefixes so `KS38 QUAD-0`..`KS38 QUAD-3` group as `KS38`), sets `ID` to DLML UUID, sorts by BDF with 0-based `Index` and `PhysicalIndexes: []uint32{minor}`, constructs topology via `device.ConstructTopology`, retains cached cards as unhealthy and reports faults on partial unqueryable errors, rejects duplicate UUIDs or minors, keeps health fail-open, and logs optional temperature/power errors at `V(3)` in `MonitorAccelerator`. `values.yaml` adds `global.manufacturers.denglin` (`runtimeInjectsDriver: true`, `runtimeInjectsDevices: true`) and regenerated schema/README; chart parity tests assert RuntimeClass `dlrt`, under-class `device-manager-denglin`, standard NFD selector, and no Denglin `hostPath` mount. `denglin-ks38.yaml` preset and `mock/env.go` (`DENGLIN_DEVICES`) pass all mock tests.
      Verify: `make generate chart && make lint && make lint chart && CGO_ENABLED=1 go test -race -count=1 ./pkg/nodefeature/... ./pkg/worker/kuberess/... ./pkg/worker/controllers/worker/... ./pkg/devicemanager/mockspec/... ./pkg/devicemanager/allocator/mock/... ./pkg/modelkernelkey/... && docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm bash -c "CGO_ENABLED=1 go test -race -count=1 ./pkg/devicemanager/detector/..."`

- [x] **T3 · Implement env-only Denglin allocator and preflighter**
      Blocked by: T2
      Owns: `pkg/devicemanager/allocator/allocator_linux.go`, `pkg/devicemanager/allocator/denglin/**`, `pkg/devicemanager/preflight/preflight_linux.go`
      Gate: review
      Acceptance: `allocator/denglin` registers `Exclusive`, optional `Shared`, and `Visibility` servers (no `Sliced`, no `Partitioned`), directly emitting `DENGLIN_DEVICES` with comma-joined `PhysicalIndexes[0]` values in `AllocatedAccelerators` order (including non-contiguous `9,11`), with no `InjectionResolver`, no CDI annotation, no device nodes, no mounts, and no `CUDA_VISIBLE_DEVICES`. Fails closed on empty grant, missing `PhysicalIndexes`, or duplicate physical minor. `NewPreflighter` implements `device.AcceleratorPreflighter` and `deviceplugin.AcceleratorInjectionPreflighter`: `PreflightResponder` serves `Exclusive`, `Shared`, and `Visibility` via `newServer` inside `NewPreflightRedirect()` and rejects `Sliced`, `Partitioned`, and `None` with an error, nil responder, and untouched globals; `PreflightAccelerator` returns a Note-only group stating both the slicing/partitioning exclusion and the `dlrt` env-only seam.
      Verify: `make lint && docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm bash -c "CGO_ENABLED=1 go test -race -count=1 ./pkg/devicemanager/allocator/... ./pkg/devicemanager/preflight/..."`

- [x] **T4 · Update Denglin operator documentation and index**
      Blocked by: T2, T3
      Owns: `docs/getting-started/vendor-prerequisites.md`, `docs/reference/devices-discovery.md`, `docs/reference/instance-type-unit-resources.md`, `docs/modules/devices/preflight.md`, `docs/modules/devices/requests.md`, `docs/README.md`, `README.md`
      Acceptance: `vendor-prerequisites.md` documents the Denglin host driver, containerd `dlrt` handler registration (required for both `device-manager-denglin` and workloads), the sysfs check (`grep -l 0x1e27 /sys/bus/pci/devices/*/vendor | wc -l`), and a DLML sanity check inside a `dlrt` pod. `devices-discovery.md` documents DLML identity/metrics, `PhysicalIndexes` minor semantics, UUID parity with `gpustack/runtime`, and fail-open health. `instance-type-unit-resources.md` documents `ks38` (tier `medium`). `preflight.md` documents `device-manager preflight --manufacturer=denglin` under `--runtime dlrt` with `DENGLIN_DEVICES=all` and its detection-only check tier. `requests.md` documents `denglinai.com/gpu` exclusive and shared modes. `docs/README.md` keeps the Denglin spec and vendor routing in sync, and `README.md` lists Denglin accurately. `make lint docs` passes with zero errors.
      Verify: `make lint docs`

### Test Plan

[x] I/we understand the owners of the involved components may require updates to existing tests to make this code solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates

None. Existing all-known-manufacturer guard tests in `pkg/devicemanager/detector/detector_test.go`, `pkg/worker/kuberess/chart_test.go`, `pkg/worker/kuberess/apps_gpustack_operator_test.go`, `pkg/nodefeature/unit_resources_preset_test.go`, `pkg/devicemanager/mockspec/presets_test.go`, and `pkg/devicemanager/allocator/mock/allocator_test.go` are updated in place under T2 so the tree stays green at every commit.

#### Unit tests

- `binding/dlml`: `2026-12-21` - target `>= 80%` (Linux Docker `CGO_ENABLED=1 -race`), covering `dlopen` loading via fake `libdlml.so`, all 13 bound symbols, missing-library error, missing-symbol error, and struct layout decoding (`PciInfo`, `Memory`, `Utilization`).
- `pkg/devicemanager/detector/denglin`: `2026-12-21` - target `>= 85%` (Linux Docker `CGO_ENABLED=1 -race` with compiled `testdata/fake_dlml.c`), covering:
  - Happy path: two KS38 cards (`"KS38 QUAD-0"` and `"KS38 QUAD-1"`) normalize trailing `-{digits}` and `QUAD` suffixes into one `"KS38"` group, sorted by BDF with 0-based `Index`, DLML UUID `ID`, `PhysicalIndexes: []uint32{minor}`, `ConstructGroupID`, `ConstructTopology`, and fail-open `Unhealthy: false`.
  - Name normalization boundaries: `"KS38 QUAD-0"`..`"KS38 QUAD-3"`, `"KS38 QUAD"`, `"KS38 DUAL-0"`, and `"KS38-0"` → `"KS38"`; `"KS38"` and `"KS38-PRO"` unchanged; `"QUAD-0"` → `"QUAD"`; and `"-0"` preserved rather than emptied.
  - Per-card unqueryable errors (`GPU_IS_LOST`, `RESET_REQUIRED`, `INSUFFICIENT_POWER`, `IRQ_ISSUE`, `UNKNOWN`) skip only the failing card.
  - Invalid identity (empty name, empty UUID, zero memory total) skips the card and logs.
  - Duplicate UUID or duplicate physical minor returns a hard error.
  - Monitor pass: `Memory`, `MemoryUsage`, `MemoryUtilization`, and `CoresUtilization` match scripted DLML returns; `Temperature` and `PowerUsage` (mW → W) publish when scripted and fall back to zero-and-log-once on missing symbol or error.
  - `nvmlInit_v2` unavailable returns empty with no panic; empty sysfs PCI pre-check short-circuits without calling DLML unless `noPciCheck` is set.
- `pkg/devicemanager/allocator/denglin`: `2026-12-21` - target `>= 85%` (Linux Docker `CGO_ENABLED=1 -race`), covering:
  - Grant-order comma join of `PhysicalIndexes[0]` into `DENGLIN_DEVICES`, including non-contiguous minors (`9,11`) staying within `gpustack/runtime`'s `_visible_device_indexes` plain-decimal grammar.
  - `Exclusive`, `Shared`, and `Visibility` modes emit `DENGLIN_DEVICES` only (no CDI annotations, no device nodes, no mounts, no `CUDA_VISIBLE_DEVICES`).
  - Fail-closed errors on empty grant, card with empty `PhysicalIndexes`, or duplicate physical minor.
  - Preflight parity: `PreflightResponder` matches production `GetContainerAllocateResponse` for `Exclusive`, `Shared`, and `Visibility`; rejects `Sliced`, `Partitioned`, and `None` with nil responder and untouched redirect globals; restores redirected host paths; `PreflightAccelerator` emits Note-only group naming both the slicing exclusion and `dlrt` seam.
- `pkg/nodefeature`, `pkg/worker/kuberess`, `pkg/worker/controllers/worker`, `pkg/devicemanager/mockspec`, `pkg/devicemanager/allocator/mock`, `pkg/modelkernelkey`: `2026-12-21` - target `>= 80%` (local host `CGO_ENABLED=1 -race`), covering the eleven-manufacturer registry, `ks38` preset matching (`KS38`, `Denglin KS38`, `KS38 QUAD-0/1`), chart RuntimeClass `dlrt` / under-class DaemonSet with `DENGLIN_DEVICES=all` / absent `hostPath` / subset rendering, KS38 `node_flavor_test.go` tier `medium`, `denglin-ks38.yaml` whole-card-only preset, `DENGLIN_DEVICES` mock env mapping, and `denglin-ks38` hardware normalization.

#### Integration tests

- Chart rendering and schema validation (`make generate chart`, `make lint chart`, and `pkg/worker/kuberess/chart_test.go`) confirming the Helm template renders valid manifests across full and subset manufacturer configurations.
- Linux Docker CGO suite verifying `binding/dlml`, `detector/denglin`, `allocator/denglin`, and `preflight` registration end-to-end against fake `libdlml.so`.
- Hardware validation checklist (vendor session, not automated CI): register `dlrt` in containerd, verify `device-manager-denglin` starts under `dlrt` with the chart-managed `DENGLIN_DEVICES=all` and loads `libdlml.so`, confirm `PhysicalIndexes` matches `dlsmi -q` Minor Number, round-trip a non-contiguous `DENGLIN_DEVICES` pod grant, and record KS58 VRAM capacity for a follow-up preset. Docker preflight and detect completed on Dec 23; the remaining items require a Kubernetes node.

#### e2e tests

- Explicit-only gates offered after build per `AGENTS.md` (not auto-run during unit builds):
  - `gpustack-operator-chart-e2e` after T2 to verify chart installation, RuntimeClass `dlrt`, and DaemonSet fan-out.
  - `gpustack-operator-e2e-chaos` after T3 to verify mock `denglin-ks38` scheduling, gating, and multi-node scale.
- `gpustack-operator-e2e` is not needed because this change modifies no reconciler, admission webhook, or extension-apiserver code.

## Alternatives

- **sysfs-only detection with a static SKU table.** Rejected. It cannot source live usage metrics, requires a static device-ID table that breaks on new SKUs, and cannot read DLML physical minors for `DENGLIN_DEVICES`.
- **Execute `dlsmi` from `device-manager`.** Rejected. `dlsmi` requires `libdlml.so` anyway, CSV parsing required repeated hardening in PR #56, and `gpustack/runtime` removed it in PR #67.
- **Reuse `deviceplugin.InjectionResolver` with an empty `CDIKind`.** Rejected. `InjectionResolver` does not reject empty `CDIKind` under `cdi-annotations` or `auto` strategies, risking malformed `=<minor>` CDI requests (the exact defect PR #66 fixed in `gpustack/runtime`). Direct env-only emission matches `iluvatar` and `ascend`.
- **Store physical minors only in `Accelerator.Index`.** Rejected. `Accelerator.Index` is a `uint32` logical index per `api/worker/v1alpha1/devices.go` and `mockspec/presets_test.go`, and cannot distinguish minor `0` from an unset value. `PhysicalIndexes` carries vendor physical minors across `nvidia` and `ascend` and fails closed cleanly when empty.
- **Direct device-node injection (Intel DRM pattern) or driver bundling (`vendor-libs`).** Rejected. Denglin's `/dev` node contract is undocumented publicly and owned by `dlrt`; `libdlml.so` arrives via `runtimeInjectsDriver`, so bundling is unnecessary.

## Open Questions

1. **containerd/Kubernetes `dlrt` handler registration and manager startup.** Docker registers `dlrt` (`/usr/local/bin/dlgpu_runtime`) and requires an explicit device selection for DLML injection. The chart now sets `DENGLIN_DEVICES=all` for the Device Manager. Confirm on a Kubernetes node that containerd registers handler `dlrt` (a mismatch is a `values.yaml` override) and that `device-manager-denglin` starts and detects every device under its RuntimeClass.
2. **`CUDA_VISIBLE_DEVICES` injection.** PR #66's Docker deployer sets `CUDA_VISIBLE_DEVICES` alongside `DENGLIN_DEVICES` only for privileged containers; normal workloads rely on `dlrt` + `DENGLIN_DEVICES`. Confirm with the vendor whether Kubernetes workloads ever require the allocator to set `CUDA_VISIBLE_DEVICES`. Phase 1 emits `DENGLIN_DEVICES` only.
3. **KS58 preset tier.** Add a `denglin-ks58` entry to `unit_resources_preset.yaml` once KS58 VRAM capacity is confirmed during hardware validation; Phase 1 ships `ks38` on tier `medium`.

**Resolved during planning and hardware validation (2026-12-18 to 2026-12-23), with evidence:**
- **Device Manager DLRT selection.** The Dec 23 [Docker hardware validation](https://github.com/gpustack/gpustack/issues/7066#issuecomment-7977201581) showed that no DLML or devices are injected without a selection variable, while `DENGLIN_DEVICES=all` exposes all 32 devices and produces successful preflight and detect results. The chart supplies this setting to `device-manager-denglin`; containerd startup remains Open Question 1.
- **Per-board topology metadata.** The same detect output showed that each KS38 QUAD board's four chips have different first `PciSwitches` entries and share the next board-level switch across all eight boards. Existing sysfs topology therefore supports nearest-common-switch board grouping without adding `board_id`, raw-name, or chip-suffix fields in Phase 1.
- **Multi-chip KS38 naming (`KS38 QUAD-0`..`KS38 QUAD-3`).** Vendor confirmed in [issue #7066](https://github.com/gpustack/gpustack/issues/7066#issuecomment-7906545639) that `KS38 QUAD` is a quad-chip board (4 independent 32 GiB chips per board, compute cap 7.0, validated with TP8×PP3 vLLM across all four suffixes) and recommended `KS38` as the common operator accelerator name. Implemented by stripping trailing `-{digits}` and `DUAL`/`QUAD` suffixes in `detector/denglin`.
- **Physical minor source.** DLML `nvmlDeviceGetMinorNumber` supplies the physical minor carried in `DENGLIN_DEVICES`, vendor-confirmed in [issue #7066](https://github.com/gpustack/gpustack/issues/7066#issuecomment-7833444622) and implemented in PR #66 / PR #67.
- **Metrics source.** `libdlml.so` exposes the NVML-compatible ABI disclosed by `pydlml` (PR #67). Monitoring is sourced from Phase 1 without `dlsmi`.
- **No SKU table for identity.** DLML reports name and memory at runtime; cards with invalid identity are skipped, matching PR #67.
- **Docker `dlrt` handler name.** Confirmed as `dlrt` on hardware in PR #66 and [issue #7066](https://github.com/gpustack/gpustack/issues/7066#issuecomment-7833444622); containerd/Kubernetes confirmation remains in Open Question 1.
