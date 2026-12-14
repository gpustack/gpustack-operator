# Spec: Intel XPU Whole-Card Integration and Vendor Runtime Auto-Sync

Status: Shipped
Type: Feature

## Summary

Add Phase 1 Intel discrete XPU (for example, Arc Pro B60 / Battlemage) support to `gpustack-operator`, aligned with [`gpustack/runtime` commit `08726e4a`](https://github.com/gpustack/runtime/commit/08726e4a9abdffa5f97f6c026ef6933d6342c864). The operator discovers discrete Intel XPUs through Level Zero Sysman, isolates PCI vendor `8086` matching to display controllers so Intel NICs and integrated GPUs never corrupt CPU-only nodes, allocates whole cards in `Exclusive`, `Shared`, and `Visibility` modes through direct DRM device-node injection, bundles checksummed `amd64` Level Zero runtime libraries in the operator image, and adds a dedicated Loopwright auto-sync domain (`vendor-libs`) to track and verify upstream Intel `.deb`/`.so` releases automatically.

## Motivation

### Goals

- Enable cluster operators to onboard Intel discrete XPU nodes through the standard NFD → Device Manager → `Devices` → `ResourceFlavor` / `ClusterQueue` / `LocalQueue` / `AcceleratorType` / `InstanceType` scheduling chain.
- Let cluster users request `intel.com/gpu` (exclusive or shared) in `Pod`, `Instance`, and `ModelDeployment` workloads (such as vLLM XPU) without installing a vendor container runtime, `RuntimeClass`, CDI generator, or host Level Zero user-space packages.
- Prevent PCI vendor `8086` collisions: CPU-only nodes with Intel NICs (`02xx:8086`) or Intel integrated GPUs (`0300:8086`) must keep `feature.gpustack.ai/acceleratable=false` and must not stall on `device-manager-intel`.
- Report per-card VRAM, compute utilization, temperature, power usage, and Sysman memory health, marking cards with critical/replace memory faults as unhealthy so new workloads avoid them.
- Support Helm chart mode, image mode, CPU-only mock mode (`mockspec`), and documentation with full contract-test parity.
- Automate detection, checksum verification, ELF/soname validation, and Dockerfile `ARG` synchronization for upstream Intel Level Zero `.deb` runtime libraries through Loopwright `.auto-sync/`.

### Non-Goals

- **Logical slicing (`.sliced` / vGPU)**: Deferred to a separate Phase 2 spec covering a dedicated Level Zero `/etc/ld.so.preload` shim (`csrc/intel/xpu-slicing-shim`) and hardware verification.
- **Hardware partitioning (`.partitioned` / SR-IOV VF)**: Not supported in Phase 1; `intel` declares no `partitionKind`.
- **Multi-tile GPUs** (such as Intel Data Center GPU Max): Not supported in Phase 1. Under the default flat Level Zero hierarchy, each tile enumerates as a separate device, matching the scope boundary of [`gpustack/runtime` commit `08726e4a`](https://github.com/gpustack/runtime/commit/08726e4a9abdffa5f97f6c026ef6933d6342c864).
- **Per-process carved-allocation metrics (`AcceleratorProcessDetector`)**: Only consumed for sliced/partitioned allocations; omitted in Phase 1.
- **CDI injection channel (`cdi-annotations`)**: Intel CDI specs mount only `/dev/dri/card*` and `/dev/dri/renderD*` with no driver libraries, and Intel has no `envvar` container runtime fallback. Direct device-node injection covers the same functionality without host CDI setup.
- **Vendor-specific serving extensions**: Disaggregated P/D or EPD KV-transfer connectors, `ModelTransfer` source workers, `ModelForger` kernel forging, and `Scaling` capacity priors for Intel XPU are out of scope for Phase 1.

## Proposal

Introduce `intel` as the tenth known accelerator manufacturer across the operator control plane, per-node `device-manager`, Helm chart, container image build, mock framework, documentation, and Loopwright auto-sync suite. All existing nine manufacturers keep their current NFD labels, RuntimeClasses, and defaults unchanged.

### User Stories

#### Story 1 — Hardware Discovery and Scheduling Chain
As a cluster operator, I want `gpustack-operator` to discover discrete Intel XPUs on Linux nodes and publish their model, VRAM, driver version, PCI/NUMA topology, and health into `Devices`, `AcceleratorType`, `InstanceType`, and Kueue queues, while never misclassifying CPU-only nodes that carry Intel NICs or integrated GPUs, so that Intel XPU pools and CPU pools coexist cleanly in one cluster.

#### Story 2 — Whole-Card Allocation and Inference Workloads
As a cluster user, I want to request `intel.com/gpu` (exclusive or shared) from `Pod`, `Instance`, and `ModelDeployment` workloads without installing an Intel container runtime or CDI generator on the host, with Level Zero device ordering inside the container matching PCI order, so that inference engines such as vLLM run out of the box.

#### Story 3 — Metrics Monitoring and Fault Isolation
As a cluster operator, I want `device-manager` to report per-card VRAM usage, compute utilization, temperature, power usage, and Sysman memory health, and mark cards with critical or replace memory faults as unhealthy, so that broken cards stop receiving new allocations.

#### Story 4 — Packaging, Mock Testing, and Operations Docs
As a contributor and operator, I want Helm chart mode, image mode, CPU mock mode (`mockspec`), and prerequisite docs to support `intel` with full unit and chart contract tests, so that I can validate scheduling without Intel hardware and prepare production nodes from clear instructions.

#### Story 5 — Automated Upstream Runtime Library Sync
As a maintainer, I want Loopwright `.auto-sync/` to track upstream Intel `compute-runtime` (and coupled `gmmlib`) and `level-zero` GitHub releases, download and hash-verify new `amd64` `.deb` packages, validate extracted `.so` sonames/ELF headers, and propose scoped updates to `pack/gpustack-operator/Dockerfile`, so that bundled Intel detection libraries stay current without manual checksum maintenance.

### Core Features & Acceptance Criteria

1. **Manufacturer Identity and Class-Scoped PCI Matching**
   - Register `ManufacturerIntel = "intel"` in [`pkg/nodefeature/knowns.go`](../pkg/nodefeature/knowns.go) with PCI vendor ID `"8086"`, exclusive resource name `"intel.com/gpu"`, no `runtimeName`, and no `partitionKind`.
   - Add `ManufacturerIntel` to `_UnitResourcesPresetManufacturers` in [`pkg/nodefeature/unit_resources_preset.go`](../pkg/nodefeature/unit_resources_preset.go) so package init loads Intel presets cleanly.
   - Support per-manufacturer PCI class prefix restriction in `pkg/nodefeature`: existing nine manufacturers keep the default `["02", "03", "0b", "12"]`, while `intel` restricts to `["03"]` (display controllers: VGA `0300`, 3D `0302`, Display `0380`).
   - Update `gpustack-cpu-info` in [`pkg/worker/kuberess/apps_nfd_node_feature_rule.go`](../pkg/worker/kuberess/apps_nfd_node_feature_rule.go) so:
     - Both `DefaultPciVendorIDs` and `IntelPciVendorID` (read from `nodefeature.GetPciVendorID(nodefeature.ManufacturerIntel)`, never hardcoded) are conditionally guarded in the template so `["intel"]`-only and non-Intel manufacturer subsets render valid `NodeFeatureRule` manifests.
     - Intel devices contribute to `has-acceleratable-devices` only when `class` matches `^03` and `vendor` equals `8086`.
     - Nodes matching `class ^03` and `vendor == 8086` receive `feature.gpustack.ai/pci-intel.present: "true"` (permitted by the existing NFD `labelWhiteList` `^pci-` rule and compatible with bring-your-own NFD without changing `deviceLabelFields`).
     - A CPU-only node with an Intel NIC (`0200:8086`) or Intel NPU (`1200:8086`) and no display-class `8086` device still receives `feature.gpustack.ai/acceleratable: "false"` and never schedules `device-manager-intel`.
   - `deploy/gpustack-operator/chart/templates/device-manager/daemonset.yaml` keys Intel's node selector off `eq $manu "intel"` to match `feature.gpustack.ai/pci-intel.present: "true"`, while keeping `feature.node.kubernetes.io/pci-<pciVendorID>.present: "true"` for the other nine manufacturers.
   - Chart parity tests in [`pkg/worker/kuberess/chart_test.go`](../pkg/worker/kuberess/chart_test.go) pass with `intel` in `global.manufacturers`, `credits.gpustack.ai/intel` in Kueue transformations, `gpustack-operator-device-manager-intel` in `TestChartNodeSelectorRequirementsOutrankTheGlobalOne`, and no `RuntimeClass` created for `intel`.

2. **Level Zero Sysman CGO Binding**
   - Add Level Zero Sysman headers and `config.yaml` under `gen/binding/zes/`, add `zes` to the `c-for-go-c99` runtime list in [`hack/generate.sh`](../hack/generate.sh), and generate `binding/zes/` via `make generate binding`.
   - Include both Linux and Darwin CGO `LDFLAGS` in `gen/binding/zes/config.yaml` so `go test ./binding/zes/...` compiles on macOS as well as Linux.
   - Dynamically load `libze_loader.so.1` via `binding.NewLibrary` using `dl.RTLD_LAZY | dl.RTLD_GLOBAL | dl.RTLD_NODELETE` with no link-time dependency on Level Zero; honor `ZE_LOADER_LIB_PATH` / `LD_LIBRARY_PATH` overrides, and never call `Unload()` after `zesInit()` succeeds (Level Zero has no `zesShutdown()`).
   - Wrap the Sysman APIs required by detection and monitoring: `zesInit`, `zesDriverGet`, `zesDeviceGet`, `zesDeviceGetProperties`, `zesDevicePciGetProperties`, `zesDeviceEnumMemoryModules`, `zesMemoryGetState`, `zesDeviceEnumTemperatureSensors`, `zesTemperatureGetProperties`, `zesTemperatureGetState`, `zesDeviceEnumEngineGroups`, `zesEngineGetProperties`, `zesEngineGetActivity`, `zesDeviceEnumPowerDomains`, `zesPowerGetProperties`, and `zesPowerGetEnergyCounter`.
   - Classify missing library/driver errors via `IsAPIUnavailable()` consistent with other `binding/*` packages.

3. **Intel XPU Detector, Integrated-GPU Handling, and Mixed-Vendor Guard**
   - Implement `pkg/devicemanager/detector/intel/` and register it in [`pkg/devicemanager/detector/detector_linux.go`](../pkg/devicemanager/detector/detector_linux.go).
   - Run PCI pre-check via `binding.GetPCIDevices([]string{"8086"}, []string{"03"})` unless `noPciCheck` is true.
   - Enumerate root Level Zero Sysman devices matching `core.vendorId == 0x8086` and `core.type == ZE_DEVICE_TYPE_GPU`, excluding `ZE_DEVICE_FLAG_SUBDEVICE` (bit `0x2`).
   - Sort root devices by PCI BDF (`domain:bus:device.function`). Exclude `ZE_DEVICE_FLAG_INTEGRATED` (bit `0x1`) from reported accelerators while preserving each discrete card's Level Zero PCI-order ordinal in `Accelerator.Index`.
   - Strip `(R)` and `(TM)` trademarks from Intel product names before setting `DevicesGroup.Name` so `device.NormalizeName` produces clean group IDs matching `unit_resources_preset.yaml`.
   - Format `Accelerator.ID` as `<domain>-<bus>-<device>-<func>-0x<deviceId>` (lowercase, e.g., `0000-03-00-0-0xe211`), matching Intel CDI `machine` naming and `gpustack/runtime`.
   - Read DRM minors (`card<N>`, `renderD<M>`) from `/sys/bus/pci/devices/<bdf>/drm` into `Accelerator.PhysicalIndexes = [cardMinor, renderDMinor]`, and derive PCI topology and NUMA affinity from sysfs (`binding.GetPCIDevices`, `binding.GetNumaNodeByBDF`).
   - Derive `Status.Unhealthy` from worst Sysman memory health across memory modules: `ZES_MEM_HEALTH_CRITICAL` or `ZES_MEM_HEALTH_REPLACE` sets `Unhealthy: true`; unreadable, unknown, OK, or degraded states read healthy.
   - Leave `Status.LogicalSliced` and `Status.PhysicalSliced` zeroed (whole-card only in Phase 1).
   - Monitor metrics via Sysman: VRAM total/used/utilization (MiB), GPU sensor temperature (max of `ZES_TEMP_SENSORS_GPU`, fallback to max of other sensors), and monotonic counter deltas for compute utilization (`ZES_ENGINE_GROUP_ALL`, non-subdevice) and power usage (non-subdevice power domain, microjoules / microseconds → Watts), guarding short poll intervals (`0.05s`) and counter resets/wraps without holding the state lock during any first-sample wait (`0.1s`).
   - Retain per-card unqueryable slots with `Unhealthy: true` when at least one sibling succeeds, matching [`pkg/devicemanager/detector/amd/device.go`](../pkg/devicemanager/detector/amd/device.go).
   - **Integrated-GPU-only and mixed-vendor safeguard**: Add an optional `ConfirmedEmptyDetector` interface (`ConfirmedEmpty() bool`) in [`pkg/device/types.go`](../pkg/device/types.go). When Sysman initializes cleanly on a node with `03xx:8086` PCI devices and enumerates every class-`03` `8086` PCI device as an integrated GPU with zero discrete GPUs, `ConfirmedEmpty()` returns `true` and [`pkg/devicemanager/detector/detector.go`](../pkg/devicemanager/detector/detector.go) clears `holdUntilFirstDetected` on pass 1. When the driver or library is not ready yet (init failure, zero Sysman devices, or any class-`03` `8086` PCI function not accounted for as integrated), `ConfirmedEmpty()` returns `false` and the detector keeps retrying. In `nodeFeatureLabels` and `nodeFeatureAlignment.apply`, enforce a monotonic guard: `feature.gpustack.ai/acceleratable: "false"` must never overwrite `"true"` and must not be written when `len(nodeGroups) > 0` or `aNf.Spec.Labels` already contains any `acceleratable.feature.gpustack.ai/*` key.

4. **Intel XPU Allocator and Preflighter**
   - Implement `pkg/devicemanager/allocator/intel/` and register it in [`pkg/devicemanager/allocator/allocator_linux.go`](../pkg/devicemanager/allocator/allocator_linux.go) and [`pkg/devicemanager/preflight/preflight_linux.go`](../pkg/devicemanager/preflight/preflight_linux.go).
   - Register `Exclusive`, `Shared` (when `!opts.NoShared`), and `Visibility` device-plugin servers. Do not register `Sliced` or `Partitioned` servers.
   - On `GetContainerAllocateResponse`, inject each granted card's `/dev/dri/card<N>` and `/dev/dri/renderD<M>` via `deviceplugin.NewRWDevice`:
     - Fail closed if `len(accels) == 0`, if any card lacks an ID or DRM minor pair, if either host device node is missing, or if two granted cards claim the same DRM path.
     - Inject `ZE_ENABLE_PCI_ID_DEVICE_ORDER=1` unless the container already declares `ZE_ENABLE_PCI_ID_DEVICE_ORDER`.
     - Do not inject host-ordinal `ZE_AFFINITY_MASK` and do not emit CDI annotations.
   - Implement `device.AcceleratorPreflighter` exposing `PreflightResponder(mode)` for simulated injection checks and returning an explanatory `Note` stating no allocation-time driver seam exists in Phase 1.

5. **Operator Image Packaging (`pack/gpustack-operator/Dockerfile`)**
   - Add multi-arch `intel-libs-amd64` and empty `intel-libs-arm64` build stages selected via `FROM intel-libs-${TARGETARCH} AS intel-libs`, parameterized by nine single-line `ARG` pins:
     - `INTEL_COMPUTE_RUNTIME_VERSION`, `INTEL_COMPUTE_RUNTIME_DEB`, and `INTEL_COMPUTE_RUNTIME_SHA256`
     - `INTEL_GMMLIB_VERSION`, `INTEL_GMMLIB_DEB`, and `INTEL_GMMLIB_SHA256`
     - `INTEL_LEVEL_ZERO_VERSION`, `INTEL_LEVEL_ZERO_DEB`, and `INTEL_LEVEL_ZERO_SHA256`
   - Initial pins align with [`gpustack/runtime` commit `08726e4a`](https://github.com/gpustack/runtime/commit/08726e4a9abdffa5f97f6c026ef6933d6342c864): `compute-runtime` `26.40.40196.8` (`libze-intel-gpu1_26.40.40196.8-0_amd64.deb`), `gmmlib` `22.10.2` (`libigdgmm12_22.10.2_amd64.deb`), `level-zero` `1.35.0` (`libze1_1.35.0+u24.04_amd64.deb`).
   - On `amd64`, download with retries, verify all three SHA256 sums strictly (fail build on mismatch), unpack with `dpkg-deb -x`, stage `libze_loader.so*`, `libze_intel_gpu.so*`, and `libigdgmm.so*` (preserving symlinks) into `/out/x86_64-linux-gnu/`, copy `/out/` into `/usr/lib/` of the final `gpustack` stage, run `ldconfig`, and verify with `ldd` that `libze_loader.so.1`, `libze_intel_gpu.so.1`, and `libigdgmm.so.12` have zero unresolved dependencies. Skip graphics compiler packages.
   - On `arm64`, produce an empty `/out/` directory so multi-arch builds succeed without emulation, extra packages, or a stray `/usr/lib/x86_64-linux-gnu/` directory.

6. **Loopwright Auto-Sync (`vendor-libs` Domain)**
   - Add a 7th modular auto-sync domain `vendor-libs` in [`.auto-sync/suite.yaml`](../.auto-sync/suite.yaml) and [`.github/workflows/auto-sync.yml`](../.github/workflows/auto-sync.yml) with:
     - `.auto-sync/vendor-libs-taskpack.yaml` (`loopwright.dev/v1alpha1` `Taskpack`) watching `intel/compute-runtime` and `oneapi-src/level-zero` GitHub releases (`allowPrerelease: false`).
     - `.auto-sync/scripts/preflight-vendor-libs.sh`: queries latest eligible upstream releases, dynamically resolves the `amd64` `.deb` asset URLs and filenames (including the coupled `libigdgmm12_*_amd64.deb` shipped in `intel/compute-runtime` releases and `libze1_*+u24.04_amd64.deb` in `oneapi-src/level-zero`), downloads candidate `.deb` files to `$AUTOSYNC_STAGE_DIR`, computes SHA256 checksums, verifies upstream `.sum` files when present, and checks extracted `.so` artifacts.
     - `.auto-sync/checks/validate_vendor_libs.sh`: enforces shared-file `assert_dockerfile_only_args` on [`pack/gpustack-operator/Dockerfile`](../pack/gpustack-operator/Dockerfile) restricted strictly to `INTEL_(COMPUTE_RUNTIME|GMMLIB|LEVEL_ZERO)_(VERSION|DEB|SHA256)`, validates `.auto-sync/proposals/vendor-libs.json` schema and version/filename/checksum parity, verifies staged `.deb` SHA256 matches, validates extracted soname symlinks (`libze_loader.so.1`, `libze_intel_gpu.so.1`, `libigdgmm.so.12`), `x86-64` ELF headers, and `ldd` closure, and runs isolated `intel-libs` Docker stage verification when Docker is available.
     - `.auto-sync/instructions/vendor-libs.md`, `.auto-sync/proposals/vendor-libs.json`, and `.auto-sync/digests/vendor-libs.lock.json`.
     - Recompute the `.auto-sync/checks` tree digest across all 6 existing `.auto-sync/digests/*.lock.json` files so every domain lockfile stays consistent with the added check script.
   - Extend [`hack/check/autosync-selftest.sh`](../hack/check/autosync-selftest.sh) to cover `vendor-libs` (update `EXPECTED_DOMAINS`, update the domain count checks from `6` to `7`, validate taskpack schema, `suite.yaml` / workflow parity, `shellcheck`, and fast self-test mode).

7. **Mock, Presets, Tests, and Documentation**
   - Add a kebab-case Intel Arc Pro B60 preset at `pkg/devicemanager/mockspec/presets/intel-arc-pro-b60.yaml`, add a whole-card-only expectation flag in [`pkg/devicemanager/mockspec/presets_test.go`](../pkg/devicemanager/mockspec/presets_test.go), and add explicit `INTEL_VISIBLE_DEVICES` mapping in [`pkg/devicemanager/allocator/mock/env.go`](../pkg/devicemanager/allocator/mock/env.go) and [`pkg/devicemanager/allocator/mock/allocator_test.go`](../pkg/devicemanager/allocator/mock/allocator_test.go).
   - Add Intel entries to [`pkg/nodefeature/unit_resources_preset.yaml`](../pkg/nodefeature/unit_resources_preset.yaml) (activating `intel-gaudi2`, `intel-gaudi3`, `intel-max-1100`, `intel-max-1550`, and adding Arc Pro B60 / Battlemage), add an Arc Pro B60 case to [`pkg/worker/controllers/worker/node_flavor_test.go`](../pkg/worker/controllers/worker/node_flavor_test.go), and update [`docs/reference/instance-type-unit-resources.md`](../docs/reference/instance-type-unit-resources.md).
   - Update [`pkg/modelkernelkey/hardware_test.go`](../pkg/modelkernelkey/hardware_test.go) so `"intel"` is no longer used as an "unknown manufacturer" test fixture.
   - Update [`deploy/gpustack-operator/chart/values.yaml`](../deploy/gpustack-operator/chart/values.yaml) and run `make generate chart` to refresh `values.schema.json` and `README.md`.
   - Update documentation: [`docs/getting-started/vendor-prerequisites.md`](../docs/getting-started/vendor-prerequisites.md) (kernel driver `xe`/`i915`, non-root `video`/`render` groups, competing Intel GPU device plugin guidance, no toolkit needed), [`docs/reference/devices-discovery.md`](../docs/reference/devices-discovery.md), [`docs/modules/devices/requests.md`](../docs/modules/devices/requests.md), [`docs/README.md`](../docs/README.md), and [`README.md`](../README.md).

### Notes / Constraints / Caveats

- **Go + CGO `dlopen` only**: The operator binary uses Go CGO bindings (`binding/zes`) that `dlopen` `libze_loader.so.1` at runtime with lazy binding (`-Wl,-z,lazy` via build env, never inside `#cgo LDFLAGS`). No Python runtime or `pyzes` package is added to the operator image.
- **No `RuntimeClass` for Intel**: `global.manufacturers.intel` sets `pciVendorID: "8086"` and `resourceName: "intel.com/gpu"`, omitting `runtimeName`, `runtimeInjectsDriver`, `runtimeInjectsDevices`, and `partitionKind`.
- **Non-root workload containers**: Like AMD, Kubernetes device plugins cannot add supplementary groups; non-root containers accessing `/dev/dri/card*` and `/dev/dri/renderD*` must include the host's `video` and `render` GIDs in `securityContext.supplementalGroups`.
- **Kernel permissions for metrics**: On the Linux `xe` kernel driver, reading engine activity (and VRAM usage on kernels 6.11–6.16) requires `CAP_PERFMON` or `CAP_SYS_ADMIN`. `device-manager` runs privileged, so it satisfies this automatically.
- **Upstream `.deb` filename evolution**: `intel/compute-runtime` release assets bundle `libigdgmm12` at a separate version from `libze-intel-gpu1`, and `oneapi-src/level-zero` appends Ubuntu distro tags (`+u24.04`). The `vendor-libs` preflight script must resolve exact asset names from GitHub release metadata rather than assuming identical version strings.

### Boundaries

- **Always:**
  - Keep the existing nine manufacturers' NFD `pci-<vendor>.present` labels, `RuntimeClass` rules, and chart behavior unchanged.
  - Keep device-node allocation fail-closed on missing DRM minors, missing `/dev/dri/*` nodes, or cross-card DRM minor collisions.
  - Use single-line `ARG` pins with SHA256 verification for every bundled Intel `.deb` package so Loopwright diff guards can verify edits deterministically.
  - Run `make generate binding` (when binding headers/config change), `make generate chart`, `make lint`, `make lint chart`, `make lint docs`, `bash hack/check/autosync-selftest.sh`, and unit tests.
- **Ask first:**
  - Adding Phase 2 logical slicing (`.sliced` Level Zero preload shim) or SR-IOV hardware partitioning (`.partitioned`).
  - Enabling multi-tile Intel GPUs (composite vs. flat Level Zero hierarchy changes).
  - Changing NFD's global `deviceLabelFields` or `deviceClassWhitelist`.
- **Never:**
  - Match PCI classes `02`, `06`, or `12` for Intel vendor `8086` in NFD rules or the Intel detector.
  - Inject host-ordinal `ZE_AFFINITY_MASK` into device-node-isolated workload containers.
  - Create an `intel` `RuntimeClass` in the Helm chart.
  - Bind-mount host `/usr/lib/x86_64-linux-gnu` into `device-manager-intel`.
  - Download `.deb` packages in `pack/gpustack-operator/Dockerfile` without SHA256 verification.

### Risks and Mitigations

- **Intel NIC (`0200:8086`) false positives break CPU-only scheduling** → Restrict Intel matching to PCI class prefix `["03"]` in `pkg/nodefeature`, `gpustack-cpu-info` `NodeFeatureRule`, and `detector/intel`; add unit tests asserting Intel NICs still produce `feature.gpustack.ai/acceleratable=false`.
- **Intel iGPU-only (`0300:8086`) node stalls `device-manager-intel` on `holdUntilFirstDetected`, or corrupts mixed-vendor nodes** → Implement `ConfirmedEmptyDetector` (`ConfirmedEmpty() bool`) in [`pkg/device/types.go`](../pkg/device/types.go) so `holdUntilFirstDetected` clears on pass 1 only when Sysman initialized cleanly with at least one integrated GPU and zero discrete GPUs, and enforce a monotonic guard in `nodeFeatureLabels` / `nodeFeatureAlignment.apply` so `feature.gpustack.ai/acceleratable: "false"` never overwrites `"true"` and is withheld when other manufacturers' groups or `acceleratable.feature.gpustack.ai/*` labels exist.
- **Host-ordinal `ZE_AFFINITY_MASK` hides allocated cards in unprivileged containers** → Inject only granted `/dev/dri/card<N>` and `/dev/dri/renderD<M>` nodes plus `ZE_ENABLE_PCI_ID_DEVICE_ORDER=1`; never inject host-ordinal `ZE_AFFINITY_MASK`.
- **Bundled `compute-runtime` `.deb` becomes stale for newer Intel GPU PCI IDs or breaks on missing runtime `.so` dependencies** → Ship the `vendor-libs` Loopwright auto-sync domain to detect new upstream releases, verify SHA256, extracted `.so` ELF/soname invariants, and `ldd` closure inside `amd64`, and open scoped PRs automatically.
- **Upstream release asset naming shifts (for example `+u24.04` or `-0` revision suffix changes)** → Parameterize `pack/gpustack-operator/Dockerfile` with nine `ARG`s including `INTEL_*_DEB`, resolve asset filenames dynamically from GitHub release API metadata in `preflight-vendor-libs.sh`, and fail closed in `validate_vendor_libs.sh` if expected `.deb` assets or required `.so` sonames are missing.
- **Adding a new `.auto-sync/checks/` script invalidates existing domain lockfiles** → Recompute the `.auto-sync/checks` tree digest across all six existing `.auto-sync/digests/*.lock.json` files alongside the new `vendor-libs.lock.json` and verify with `bash hack/check/autosync-selftest.sh`.
- **Lack of real Intel XPU hardware during CI** → Cover detector logic (PCI filtering, iGPU exclusion + ordinal preservation, product-name normalization, CDI UUID formatting, counter-rate math, health states, unqueryable-card retention, mixed-vendor guard), allocator DRM injection/collisions, NFD rule rendering, chart parity, and `mockspec` E2E with deterministic local and Docker `linux/amd64` CGO tests; document hardware verification steps for Arc Pro B60.

## Design Details

### Commands

Build and test environment: local macOS (`darwin/arm64`, Go 1.27.3) runs cross-platform Go unit tests, Helm chart lint, Markdown docs lint, and Loopwright auto-sync self-tests; local Docker (`linux/amd64`) runs Linux CGO generation (`make generate binding`), Linux-only `detector/intel` and `allocator/intel` unit tests, and `intel-libs` image stage builds.

```bash
# Regenerate CGO bindings on Linux (after editing gen/binding/zes/)
docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm bash -c "make generate binding"

# Regenerate Helm chart schema and README (after editing deploy/gpustack-operator/chart/values.yaml)
make generate chart

# Lint Go, shell, Helm chart, and Markdown docs (run all touched subjects)
make lint
make lint chart
make lint docs

# Validate Loopwright auto-sync suite (including vendor-libs)
bash hack/check/autosync-selftest.sh

# Run targeted local Go unit tests (macOS or Linux)
CGO_ENABLED=1 go test -race ./pkg/nodefeature/... ./pkg/worker/kuberess/... ./pkg/worker/controllers/worker/... ./pkg/devicemanager/... ./pkg/modelkernelkey/... ./binding/zes/...

# Run Linux-only CGO detector, allocator, preflight, and binding tests via Docker (linux/amd64)
docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm \
  bash -c "CGO_ENABLED=1 go test -race ./binding/zes/... ./pkg/devicemanager/detector/... ./pkg/devicemanager/allocator/... ./pkg/devicemanager/preflight/..."

# Run full unit test suite
make test

# Verify intel-libs multi-arch Dockerfile stages and ldd closure
docker build --platform linux/amd64 --target intel-libs -f pack/gpustack-operator/Dockerfile .
docker build --platform linux/arm64 --target intel-libs -f pack/gpustack-operator/Dockerfile .

# Build operator binary and amd64 image
make build
PACKAGE_ARCH=amd64 PACKAGE_TAG=dev make package gpustack-operator
```

### Project Structure

Existing paths modified and proposed new paths (marked **new**):

```text
hack/generate.sh                                          # add zes to c-for-go-c99 binding generator list
gen/binding/zes/                                          # new: Level Zero Sysman headers and c-for-go config.yaml
binding/zes/                                              # new: generated CGO bindings + RTLD_NODELETE dlopen wrapper and unit tests
pkg/device/types.go                                       # add optional ConfirmedEmptyDetector interface
pkg/nodefeature/knowns.go                                 # add ManufacturerIntel, PCI vendor 8086, per-vendor PCI class prefix ["03"], resource intel.com/gpu
pkg/nodefeature/unit_resources_preset.go                  # register ManufacturerIntel in _UnitResourcesPresetManufacturers
pkg/nodefeature/unit_resources_preset.yaml                # activate Intel presets and add Arc Pro B60
pkg/devicemanager/detector/detector_linux.go              # register intel detector
pkg/devicemanager/detector/detector.go                    # handle clean iGPU-only empty detection and monotonic mixed-vendor acceleratable guard
pkg/devicemanager/detector/intel/                         # new: Level Zero Sysman detector, monitor, counter-rate sampler, and unit tests
pkg/devicemanager/allocator/allocator_linux.go            # register intel allocator
pkg/devicemanager/allocator/intel/                        # new: DRM device-node allocator, preflighter, and unit tests
pkg/devicemanager/preflight/preflight_linux.go            # register intel preflighter
pkg/devicemanager/allocator/mock/env.go                   # add explicit INTEL_VISIBLE_DEVICES mapping
pkg/devicemanager/mockspec/presets/intel-arc-pro-b60.yaml # new: Intel Arc Pro B60 whole-card mock preset
pkg/devicemanager/mockspec/presets_test.go                # support whole-card-only preset assertion for Intel
pkg/worker/kuberess/apps_nfd_node_feature_rule.go         # class-scoped intel matcher + feature.gpustack.ai/pci-intel.present label + subset guards
pkg/worker/kuberess/chart_test.go                         # assert chart/nodefeature parity including intel class-scoped selector
pkg/worker/controllers/worker/node_flavor_test.go         # add Arc Pro B60 unit-resource flavor coverage
pkg/modelkernelkey/hardware_test.go                       # replace "intel" unknown-manufacturer fixture
deploy/gpustack-operator/chart/values.yaml                # add global.manufacturers.intel (+ regenerated values.schema.json, README.md)
deploy/gpustack-operator/chart/templates/device-manager/daemonset.yaml  # use feature.gpustack.ai/pci-intel.present for intel
pack/gpustack-operator/Dockerfile                         # add intel-libs-amd64 / intel-libs-arm64 stages with 9 version/deb/SHA256 ARGs + ldd check
.auto-sync/suite.yaml                                     # register vendor-libs domain
.auto-sync/vendor-libs-taskpack.yaml                      # new: Loopwright Taskpack for Intel Level Zero .deb runtime pins
.auto-sync/scripts/preflight-vendor-libs.sh               # new: dynamic release/asset discovery, download, hash & extraction check
.auto-sync/checks/validate_vendor_libs.sh                 # new: Dockerfile 9-ARG diff guard, checksum, ELF/soname & ldd verification gate
.auto-sync/instructions/vendor-libs.md                    # new: domain execution instructions
.auto-sync/proposals/vendor-libs.json                     # new: pinned versions/filenames/checksums proposal artifact
.auto-sync/digests/*.lock.json                            # new vendor-libs.lock.json + recomputed .auto-sync/checks digest across all 6 existing lockfiles
.github/workflows/auto-sync.yml                           # add vendor-libs dispatch option, schedule, and Buildx domain coverage
hack/check/autosync-selftest.sh                           # add vendor-libs static and fast selftest coverage (domain count 6 -> 7)
docs/getting-started/vendor-prerequisites.md              # add Intel XPU prerequisites section
docs/reference/devices-discovery.md                       # document Intel discovery, class scoping, and DRM injection
docs/reference/instance-type-unit-resources.md            # mark Intel presets active and add Arc Pro B60
docs/modules/devices/requests.md                          # list intel.com/gpu whole/shared support
docs/README.md                                            # index spec and verify module routing
README.md                                                 # list Intel XPU support
```

### Code Style

Follow the repository's Go conventions (`snake_case` filenames, explicit error handling, plain concise comments without emoji or task IDs, table-driven tests with fake clients). Match the fail-closed DRM device-node injection pattern established in [`pkg/devicemanager/allocator/amd/deviceplugin.go`](../pkg/devicemanager/allocator/amd/deviceplugin.go):

```go
func appendCardDevices(
	resp *deviceplugin.ContainerAllocateResponse,
	accel *workercore.Accelerator,
	claimed map[string]*workercore.Accelerator,
) error {
	card, render, err := driverMinors(accel)
	if err != nil {
		return err
	}

	for _, path := range []string{cardDevicePath(card), renderDevicePath(render)} {
		if owner, ok := claimed[path]; ok {
			return fmt.Errorf("cards %s and %s both record drm node %q, so neither can be granted",
				owner.ID, accel.ID, path)
		}
		claimed[path] = accel

		pDev := deviceplugin.NewRWDevice(path)
		if pDev == nil {
			return fmt.Errorf("card %s has no device node %q on the host", accel.ID, path)
		}
		resp.Devices = append(resp.Devices, pDev)
	}

	return nil
}
```

### Implementation Plan

Execution is structured into 3 waves and 7 tasks. Tasks within the same wave own disjoint file sets and can run in parallel. Every task leaves all touched packages green on its verification command.

#### Wave 1 — Foundation and Parallel Prerequisites

- [x] **T1: Register Intel manufacturer contract, NFD class scoping, Helm chart, presets, and mock parity**
  - **Blocked by:** none
  - **Gate:** review
  - **Owns:**
    - `pkg/nodefeature/knowns.go`, `pkg/nodefeature/knowns_test.go`
    - `pkg/nodefeature/unit_resources_preset.go`, `pkg/nodefeature/unit_resources_preset.yaml`, `pkg/nodefeature/unit_resources_preset_test.go`
    - `pkg/worker/kuberess/apps_nfd_node_feature_rule.go`, `pkg/worker/kuberess/apps_nfd_node_feature_rule_test.go`, `pkg/worker/kuberess/chart_test.go`
    - `pkg/worker/controllers/worker/node_flavor_test.go`
    - `pkg/modelkernelkey/hardware_test.go`
    - `pkg/devicemanager/allocator/mock/env.go`, `pkg/devicemanager/allocator/mock/allocator_test.go`
    - `pkg/devicemanager/mockspec/presets/intel-arc-pro-b60.yaml`, `pkg/devicemanager/mockspec/presets_test.go`
    - `deploy/gpustack-operator/chart/values.yaml`, `deploy/gpustack-operator/chart/values.schema.json`, `deploy/gpustack-operator/chart/README.md`, `deploy/gpustack-operator/chart/templates/device-manager/daemonset.yaml`
  - **Scope:** Ship the end-to-end control-plane, chart, NFD, and mock tracer bullet as one atomic unit so cross-package `GetKnownAcceleratableManufacturers()` contract tests stay green immediately. Add `ManufacturerIntel` with PCI vendor `8086`, PCI class prefix `["03"]`, and resource `intel.com/gpu`; register Intel in `_UnitResourcesPresetManufacturers` and activate/add Intel unit-resource presets including Arc Pro B60; update `gpustack-cpu-info` with guarded `DefaultPciVendorIDs` and `IntelPciVendorID` rules emitting `feature.gpustack.ai/pci-intel.present: "true"`; update `daemonset.yaml` and `values.yaml` (no `RuntimeClass`) and regenerate chart artifacts; add `intel-arc-pro-b60.yaml` mock preset, whole-card preset test flag, explicit `INTEL_VISIBLE_DEVICES`, and update `hardware_test.go` and `node_flavor_test.go`.
  - **Acceptance:** All existing nine manufacturers keep unchanged NFD rules, chart selectors, and RuntimeClasses; Intel NIC (`0200:8086`) and NPU (`1200:8086`) never match `has-acceleratable-devices`; `intel`-only and non-`intel` subsets render valid `NodeFeatureRule` manifests; `make lint chart` and all touched Go packages pass.
  - **Verify:** `make generate chart && make lint chart && CGO_ENABLED=1 go test -race ./pkg/nodefeature/... ./pkg/worker/kuberess/... ./pkg/worker/controllers/worker/... ./pkg/modelkernelkey/... ./pkg/devicemanager/mockspec/... ./pkg/devicemanager/allocator/mock/...`

- [x] **T2: Generate Level Zero Sysman CGO binding (`gen/binding/zes` and `binding/zes`)**
  - **Blocked by:** none
  - **Owns:**
    - `gen/binding/zes/**`
    - `binding/zes/**`
    - `hack/generate.sh`
  - **Scope:** Add Level Zero Sysman headers and `config.yaml` (with both Linux and Darwin `LDFLAGS`) under `gen/binding/zes/`, add `zes` to the `c-for-go-c99` list in `hack/generate.sh`, generate `binding/zes/` via `make generate binding` on Linux, and implement the `dlopen` wrapper loading `libze_loader.so.1` with `dl.RTLD_LAZY | dl.RTLD_GLOBAL | dl.RTLD_NODELETE` (honoring `ZE_LOADER_LIB_PATH` / `LD_LIBRARY_PATH`, never calling `Unload()` after `zesInit()` succeeds) covering all 16 Sysman APIs and `IsAPIUnavailable()`.
  - **Acceptance:** `binding/zes` compiles with zero link-time Level Zero dependency on both macOS and Linux, exposes all 16 required Sysman functions, and classifies missing library/driver failures via `IsAPIUnavailable()`.
  - **Verify:** `CGO_ENABLED=1 go test -race ./binding/zes/...` and `docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm bash -c "CGO_ENABLED=1 go test -race ./binding/zes/..."`

- [x] **T5: Package checksummed `amd64` Intel Level Zero libraries in operator Dockerfile**
  - **Blocked by:** none
  - **Owns:**
    - `pack/gpustack-operator/Dockerfile`
  - **Scope:** Add the nine single-line `INTEL_{COMPUTE_RUNTIME,GMMLIB,LEVEL_ZERO}_{VERSION,DEB,SHA256}` `ARG` pins aligned with [`gpustack/runtime` commit `08726e4a`](https://github.com/gpustack/runtime/commit/08726e4a9abdffa5f97f6c026ef6933d6342c864), add `intel-libs-amd64` and empty `intel-libs-arm64` stages selected by `FROM intel-libs-${TARGETARCH} AS intel-libs` staging into `/out/x86_64-linux-gnu/`, copy `/out/` into `/usr/lib/` of the final `gpustack` stage, run `ldconfig`, and add an `amd64` `ldd` unresolved-dependency check for `libze_loader.so.1`, `libze_intel_gpu.so.1`, and `libigdgmm.so.12`.
  - **Acceptance:** `intel-libs` builds cleanly for `linux/amd64` (SHA256 verified, soname symlinks preserved, zero unresolved `ldd` dependencies) and produces an empty `/out/` for `linux/arm64`.
  - **Verify:** `docker build --platform linux/amd64 --target intel-libs -f pack/gpustack-operator/Dockerfile . && docker build --platform linux/arm64 --target intel-libs -f pack/gpustack-operator/Dockerfile .`

- **Checkpoint 1:** Confirm T1, T2, and T5 pass all unit tests, `make lint chart`, and Linux Docker checks before starting Wave 2.

#### Wave 2 — Device Manager Implementation and Auto-Sync

- [x] **T3: Implement Intel XPU detector, monitor, and iGPU-only / mixed-vendor safeguard**
  - **Blocked by:** T1, T2
  - **Gate:** review
  - **Owns:**
    - `pkg/device/types.go`
    - `pkg/devicemanager/detector/detector.go`, `pkg/devicemanager/detector/detector_linux.go`, `pkg/devicemanager/detector/detector_test.go`
    - `pkg/devicemanager/detector/intel/**`
  - **Scope:** Implement `pkg/devicemanager/detector/intel/` and register it in `detector_linux.go`: PCI `03` pre-check, root GPU filtering (`0x8086`, `ZE_DEVICE_TYPE_GPU`, skip `SUBDEVICE`), PCI BDF sorting, `INTEGRATED` exclusion while preserving discrete ordinal in `Accelerator.Index`, `(R)`/`(TM)` product-name stripping before `DevicesGroup.Name`, CDI machine UUID, DRM minor reading (`card<N>`, `renderD<M>`), PCI/NUMA topology, worst-case Sysman memory health (`CRITICAL`/`REPLACE` → `Unhealthy: true`), zeroed `LogicalSliced`/`PhysicalSliced`, unqueryable sibling retention, and Sysman metrics monitor (VRAM, GPU temperature with fallback, monotonic counter deltas for compute utilization and power with `0.05s` min interval, wrap/reset guards, and unlocked `0.1s` first-sample wait). Add `ConfirmedEmptyDetector` in `pkg/device/types.go`, clear `holdUntilFirstDetected` on pass 1 only when `ConfirmedEmpty()` is true, and add the monotonic `acceleratable="false"` guard in `nodeFeatureLabels` and `nodeFeatureAlignment.apply` so mixed-vendor nodes never lose `acceleratable="true"`.
  - **Acceptance:** Detector and monitor unit tests pass on both local macOS (cross-platform tests) and Docker `linux/amd64` (full Linux CGO tests), covering iGPU-only pass-1 convergence, driver-not-ready retry preservation, and mixed-vendor Intel iGPU + NVIDIA/AMD non-corruption.
  - **Verify:** `CGO_ENABLED=1 go test -race ./pkg/devicemanager/detector/...` and `docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm bash -c "CGO_ENABLED=1 go test -race ./pkg/devicemanager/detector/..."`

- [x] **T4: Implement Intel XPU allocator and preflighter (DRM device-node injection)**
  - **Blocked by:** T1
  - **Gate:** review
  - **Owns:**
    - `pkg/devicemanager/allocator/allocator_linux.go`
    - `pkg/devicemanager/allocator/intel/**`
    - `pkg/devicemanager/preflight/preflight_linux.go`
  - **Scope:** Implement `pkg/devicemanager/allocator/intel/` and register it in `allocator_linux.go` and `preflight_linux.go`. Serve `Exclusive`, `Shared` (when `!opts.NoShared`), and `Visibility` modes only (no `Sliced` or `Partitioned`). Inject each granted card's `/dev/dri/card<N>` and `/dev/dri/renderD<M>` via `deviceplugin.NewRWDevice`, fail closed on empty grants, missing IDs, missing DRM minors, missing host nodes, or cross-card path collisions, inject `ZE_ENABLE_PCI_ID_DEVICE_ORDER=1` without overwriting container-declared env, and never emit `ZE_AFFINITY_MASK` or CDI annotations. Implement `device.AcceleratorPreflighter` with `PreflightResponder(mode)` and Phase 1 explanatory `Note`.
  - **Acceptance:** Allocator and preflighter unit tests pass on local macOS and Docker `linux/amd64`, verifying fail-closed DRM injection, environment precedence, and absence of `Sliced`/`Partitioned`/CDI/host-ordinal `ZE_AFFINITY_MASK`.
  - **Verify:** `CGO_ENABLED=1 go test -race ./pkg/devicemanager/allocator/... ./pkg/devicemanager/preflight/...` and `docker run --rm --platform linux/amd64 -v "$PWD:/src" -w /src golang:1.27.3-bookworm bash -c "CGO_ENABLED=1 go test -race ./pkg/devicemanager/allocator/... ./pkg/devicemanager/preflight/..."`

- [x] **T6: Add Loopwright `vendor-libs` auto-sync domain, lockfiles, and selftest parity**
  - **Blocked by:** T5
  - **Gate:** review
  - **Owns:**
    - `.auto-sync/suite.yaml`
    - `.auto-sync/vendor-libs-taskpack.yaml`
    - `.auto-sync/scripts/preflight-vendor-libs.sh`
    - `.auto-sync/checks/validate_vendor_libs.sh`
    - `.auto-sync/instructions/vendor-libs.md`
    - `.auto-sync/proposals/vendor-libs.json`
    - `.auto-sync/digests/*.lock.json`
    - `.github/workflows/auto-sync.yml`
    - `hack/check/autosync-selftest.sh`
  - **Scope:** Register the 7th domain `vendor-libs` in `suite.yaml` and `.github/workflows/auto-sync.yml`; create `vendor-libs-taskpack.yaml`, `preflight-vendor-libs.sh`, `validate_vendor_libs.sh` (9-ARG `assert_dockerfile_only_args`, proposal parity, staged `.deb` SHA256, soname symlinks, `x86-64` ELF header, `ldd` closure, optional Docker `intel-libs` check), `instructions/vendor-libs.md`, `proposals/vendor-libs.json`, and `digests/vendor-libs.lock.json`; recompute the `.auto-sync/checks` tree digest across all 6 existing `.auto-sync/digests/*.lock.json` files; update `hack/check/autosync-selftest.sh` (`EXPECTED_DOMAINS` and count `6 -> 7`).
  - **Acceptance:** `bash hack/check/autosync-selftest.sh` passes end-to-end with 7 domains, `shellcheck` passes on all new scripts, and `validate_vendor_libs.sh` rejects out-of-scope Dockerfile diffs.
  - **Verify:** `bash hack/check/autosync-selftest.sh && make lint`

- **Checkpoint 2:** Confirm Wave 2 passes full local `make test`, Docker `linux/amd64` CGO unit tests, `bash hack/check/autosync-selftest.sh`, and `make lint`.

#### Wave 3 — Documentation and Final Verification

- [x] **T7: Update operator documentation, shared index routing, and run full verification**
  - **Blocked by:** T1, T3, T4, T5, T6
  - **Owns:**
    - `docs/getting-started/vendor-prerequisites.md`
    - `docs/reference/devices-discovery.md`
    - `docs/reference/instance-type-unit-resources.md`
    - `docs/modules/devices/requests.md`
    - `docs/README.md`
    - `README.md`
  - **Scope:** Document Intel XPU host prerequisites (`xe`/`i915` kernel driver, `video`/`render` GIDs for non-root containers, disabling competing Intel GPU device plugins, no vendor toolkit required), class-scoped `feature.gpustack.ai/pci-intel.present` discovery, DRM injection, whole/shared `intel.com/gpu` requests, and active Intel unit-resource presets including Arc Pro B60; update `docs/README.md` (including spec routing) and `README.md`; run the complete multi-subject verification gate.
  - **Acceptance:** `make lint`, `make lint chart`, `make lint docs`, `bash hack/check/autosync-selftest.sh`, local `make test`, Docker `linux/amd64` CGO tests, and Docker `intel-libs` builds all exit 0.
  - **Verify:** `make lint && make lint chart && make lint docs && bash hack/check/autosync-selftest.sh && make test`

### Test Plan

#### Prerequisite testing updates

- Update [`pkg/modelkernelkey/hardware_test.go`](../pkg/modelkernelkey/hardware_test.go) so `"intel"` is no longer used as an unknown-manufacturer test fixture.
- Update [`pkg/devicemanager/mockspec/presets_test.go`](../pkg/devicemanager/mockspec/presets_test.go) to support whole-card-only preset verification (asserting `IsLogicallySliceable == false` and `IsPartitioned == false` for `intel-arc-pro-b60`).
- Update [`pkg/worker/kuberess/chart_test.go`](../pkg/worker/kuberess/chart_test.go) to include `gpustack-operator-device-manager-intel` in `TestChartNodeSelectorRequirementsOutrankTheGlobalOne` and assert Intel's `feature.gpustack.ai/pci-intel.present` selector without affecting the other nine manufacturers.
- Update [`hack/check/autosync-selftest.sh`](../hack/check/autosync-selftest.sh) for the 7th `vendor-libs` domain (`EXPECTED_DOMAINS`, count `7`, and digest verification).

#### Unit tests

All Go unit tests follow table-driven structure with fake clients/sysfs/Sysman doubles, deterministic execution, and `-race` enabled:

- **`pkg/nodefeature`** (local macOS & Linux):
  - `ManufacturerIntel` registration, PCI vendor `"8086"`, PCI class prefix `["03"]` (versus default `["02", "03", "0b", "12"]` for the other nine manufacturers), resource name `"intel.com/gpu"`, empty `runtimeName`, empty `partitionKind`.
  - `_UnitResourcesPresetManufacturers` registration and preset resolution for `intel-gaudi2`, `intel-gaudi3`, `intel-max-1100`, `intel-max-1550`, and Arc Pro B60 / Battlemage.
- **`pkg/worker/kuberess` and `pkg/worker/controllers/worker`** (local macOS & Linux):
  - `gpustack-cpu-info` `NodeFeatureRule` generation: Intel NIC (`0200:8086`) and NPU (`1200:8086`) do not trigger `has-acceleratable-devices` or `feature.gpustack.ai/pci-intel.present`; Intel display controller (`0300:8086`, `0380:8086`) sets `feature.gpustack.ai/pci-intel.present: "true"`; `["intel"]`-only and non-`intel` manufacturer subsets render valid manifests.
  - Helm chart parity: `values.yaml` matches `nodefeature.GetKnownAcceleratableManufacturers()`, `device-manager-intel` selects `feature.gpustack.ai/pci-intel.present`, `credits.gpustack.ai/intel` is rendered, and no `RuntimeClass` is created for `intel`.
  - `node_flavor_test.go`: Arc Pro B60 derives expected unit resources and instance flavors.
- **`binding/zes`** (local macOS & Docker `linux/amd64`):
  - Missing `libze_loader.so.1` returns an error classified by `IsAPIUnavailable() == true`.
  - `ZE_LOADER_LIB_PATH` / `LD_LIBRARY_PATH` resolution precedence and `RTLD_NODELETE` lifecycle behavior (no `Unload()` after `zesInit()` succeeds).
- **`pkg/devicemanager/detector` and `pkg/devicemanager/detector/intel`** (Docker `linux/amd64` CGO + cross-platform tests on macOS):
  - PCI `03` pre-check skips NIC/bridge/NPU `8086` devices and respects `noPciCheck`.
  - Root GPU filtering (`vendorId == 0x8086`, `ZE_DEVICE_TYPE_GPU`, skip `SUBDEVICE`), PCI BDF ordering, `INTEGRATED` exclusion while preserving discrete PCI-order ordinal in `Accelerator.Index`.
  - Product-name `(R)`/`(TM)` stripping so `DevicesGroup.Name` normalizes cleanly and matches `PresetUnitResources`.
  - CDI `machine` UUID formatting (`0000-03-00-0-0xe211`), sysfs DRM minor parsing (`card<N>`, `renderD<M>`), and PCI/NUMA topology mapping.
  - Memory health mapping (`CRITICAL` / `REPLACE` → `Unhealthy: true`; OK / degraded / unknown / unreadable → healthy), zeroed `LogicalSliced`/`PhysicalSliced`, and unqueryable sibling retention (`Unhealthy: true`).
  - Metrics monitor: VRAM total/used/utilization, GPU temperature max with fallback, monotonic counter deltas for compute utilization and power usage with `0.05s` min-interval guard, counter reset/wrap protection, and unlocked `0.1s` first-sample wait.
  - iGPU-only and mixed-vendor convergence: clean Sysman init with ≥1 iGPU and 0 discrete GPUs returns `ConfirmedEmpty() == true` and clears `holdUntilFirstDetected` on pass 1; Sysman init failure or zero devices keeps retrying; on a mixed-vendor node (Intel iGPU + NVIDIA/AMD dGPU), `device-manager-intel` never overwrites `feature.gpustack.ai/acceleratable: "true"` with `"false"` and withholds `"false"` when other manufacturers' groups or `acceleratable.feature.gpustack.ai/*` labels exist.
- **`pkg/devicemanager/allocator/intel` and `pkg/devicemanager/preflight`** (Docker `linux/amd64` CGO):
  - Registers `Exclusive`, `Shared` (when `!opts.NoShared`), and `Visibility` servers only; never registers `Sliced` or `Partitioned`.
  - Injects `/dev/dri/card<N>` and `/dev/dri/renderD<M>` via `deviceplugin.NewRWDevice` for single-card and multi-card grants.
  - Fail-closed errors on empty grant, missing card ID, missing DRM minor pair, missing host `/dev/dri/*` node, or cross-card DRM path collision.
  - Sets `ZE_ENABLE_PCI_ID_DEVICE_ORDER=1` when unset, preserves container-declared `ZE_ENABLE_PCI_ID_DEVICE_ORDER`, and never injects `ZE_AFFINITY_MASK` or CDI annotations.
  - `PreflightResponder(mode)` mirrors allocation injection and returns the Phase 1 explanatory `Note`.
- **`pkg/devicemanager/mockspec` and `pkg/devicemanager/allocator/mock`** (local macOS & Linux):
  - `intel-arc-pro-b60` preset builds whole-card groups with valid `PhysicalIndexes` and `feature.gpustack.ai/acceleratable=true`.
  - `VisibleDevicesEnv(nodefeature.ManufacturerIntel)` returns `INTEL_VISIBLE_DEVICES`.
- **`.auto-sync` and `pack/gpustack-operator/Dockerfile`** (local macOS & Docker `linux/amd64`/`linux/arm64`):
  - `bash hack/check/autosync-selftest.sh` validates all 7 domains, taskpack schema, `suite.yaml` / workflow parity, all 7 `.auto-sync/digests/*.lock.json` tree hashes, and `shellcheck`.
  - `validate_vendor_libs.sh` rejects any Dockerfile change outside the 9 allowed `INTEL_*` `ARG` lines, rejects checksum/soname/ELF mismatches, and verifies `ldd` closure.
  - Docker `intel-libs` builds succeed for `linux/amd64` (with `ldd` check passing) and `linux/arm64` (empty `/out/`).

#### Integration tests

- Mock-mode pipeline verification: resolve `intel-arc-pro-b60` through `mockspec` + mock detector/allocator and verify `Devices` → `ResourceFlavor` / `ClusterQueue` / `LocalQueue` / `InstanceType` scheduling chain and `intel.com/gpu` allocation without real hardware.
- Linux container CGO integration: run `make generate binding` and Linux-only detector/allocator/preflight test suites inside a `linux/amd64` Docker container against the exact compiled CGO layer.

#### e2e tests

- Cluster-level Kind / chart / image e2e tests are out of band for local unit runs and run via explicit repository skills when shipping:
  - `gpustack-operator-chart-e2e` (Helm chart rendering, `device-manager-intel` DaemonSet selector, image packaging).
  - `gpustack-operator-e2e` (reconciler and control-plane scheduling chain).
  - `gpustack-operator-xbuild-and-verify` (`pack/gpustack-operator/Dockerfile` cross-arch image build verification).
- **Real hardware validation checklist (Arc Pro B60 / Battlemage, post-merge / lab verification)**:
  - Verify `gpustack-cpu-info` labels an Intel NIC-only node `acceleratable=false` and an Arc Pro B60 node `feature.gpustack.ai/pci-intel.present=true`.
  - Verify `device-manager-intel` discovers all discrete Arc Pro B60 cards without host Level Zero packages installed, excludes any onboard iGPU while preserving discrete ordinals, and populates live VRAM, temperature, utilization, and power metrics.
  - Run an exclusive and shared `intel.com/gpu` Pod (including vLLM XPU) and verify `/dev/dri/card*`, `/dev/dri/renderD*`, and `ZE_ENABLE_PCI_ID_DEVICE_ORDER=1` inside the container.

## Alternatives

1. **Include Intel `.sliced` (Level Zero `/etc/ld.so.preload` shim) in Phase 1**
   - *Why not:* Building and verifying a reliable Level Zero interposition shim (covering `zeMemAlloc*`, VMM, SYCL Unified Runtime `dlsym` paths, immediate command lists, and compute duty-cycle throttling) requires dedicated hardware-in-the-loop verification. Deferring `.sliced` to a Phase 2 spec keeps Phase 1 lean and low-risk while leveraging the operator's native support for whole-card-only manufacturers.
2. **Use Linux `dmem` cgroup (`xe` driver) for `.sliced` VRAM limits**
   - *Why not:* Requires Linux kernel ≥ 6.14, cannot throttle compute, cannot rewrite `zeDeviceGetMemoryProperties` (causing vLLM to allocate KV cache against full card VRAM and OOM), and cannot be written directly from kubelet's Device Plugin `AllocateResponse`.
3. **Change NFD `deviceLabelFields` globally from `["vendor"]` to `["class", "vendor"]`**
   - *Why not:* Renames PCI node labels for all nine existing manufacturers, breaking upgrades and bring-your-own NFD clusters, and forces `nodeAffinity` OR-matching across `0300`/`0302`/`0380`. Using `gpustack-cpu-info` to emit `feature.gpustack.ai/pci-intel.present=true` avoids all upgrade breakage.
4. **Load Level Zero user-space libraries from the host via `/host` or `hostPath`, or extract them from Python wheels**
   - *Why not:* `pyzes` is a pure-Python 53 KB wheel containing no `.so` libraries, and Intel `compute-runtime` GPU user-mode drivers ship only as Linux `.deb`/`.rpm` packages. Loading `/usr/lib64` from non-Ubuntu hosts risks `glibc`/`libstdc++` ABI mismatches and forces host package prerequisites. Bundling checksummed `amd64` `.so` libraries in the operator image keeps hosts driver-only.
5. **Support `GPUSTACK_INTEL_DEVICE_INJECTION_STRATEGY=cdi-annotations` alongside direct DRM node injection**
   - *Why not:* Intel CDI injects only `/dev/dri/card*` and `/dev/dri/renderD*` (identical to direct Device Plugin injection) and Intel has no `envvar` container runtime for `InjectionResolver` fallback. Direct DRM injection provides the exact same isolation with zero host CDI setup.
6. **Fold Intel `.deb` library sync into existing `slicing` or `k8s-deps` auto-sync domains**
   - *Why not:* `slicing` tracks git commits for C preload shims and `k8s-deps` tracks Go Kubernetes/Kueue lockstep modules and CLI binaries. A dedicated `vendor-libs` domain preserves Loopwright's domain isolation and clean Dockerfile `ARG` diff guards.

## Open Questions

None — all Phase 1 scope, PCI class scoping, runtime library bundling, container injection, and auto-sync design decisions are resolved.
