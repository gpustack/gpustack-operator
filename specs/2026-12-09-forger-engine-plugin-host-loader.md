# Spec: ModelDeploymentForger ForgeEnginePlugin/v1 Host Loader and CaptureUnit Passthrough

Status: Building
Blocked on: Implementation of tasks T4-T5 on branch forge-engine-plugin-host-loader prior to shipping.
Type: Feature

- **Related Specs**: [2026-11-25-model-deployment-forger.md](2026-11-25-model-deployment-forger.md) · [2026-11-30-forger-forgevo-runner-contract.md](2026-11-30-forger-forgevo-runner-contract.md) · [2026-12-08-forger-measurement-fidelity-and-fusion-hooks.md](2026-12-08-forger-measurement-fidelity-and-fusion-hooks.md)

## Summary

Introduce a thin, versioned, runner-agnostic `ForgeEnginePlugin/v1` (`gpustack-forge-engine-plugin/v1`) host loader in `gpustack-engine-sentinel` and additive `CaptureUnit` (`gpustack-forge-capture/v1`) + `custom_op` / `fx_subgraph` contract passthrough across `gpustack-operator` (`pkg/modelkernelkey`, `pkg/modelforger`, `pkg/modelmanager/ingest`, `pkg/worker/runtimecontrol`, `pkg/worker/settings`, and `pkg/worker/controllers/worker`). External sandbox runner images may optionally ship a SHA-256-verified read-only engine-plugin bundle staged by a PSA-`baseline`, zero-GPU `stage-engine-plugin` initContainer into both `forge-verifier` and bound `ModelDeployment` serving Pods. When staged and verified, `engine-sentinel` delegates engine-specific probing (`discover_and_probe`), GPU stock-op/subgraph oracle replay (`build_stock_callable`), GPU-native input synthesis (`generate_inputs`), and pure-device `.cubin`/`.hsaco` runtime dispatch (`install_dispatch`) to the plugin while preserving `gpustack-operator` as the sole authority for Kubernetes lifecycle, PSA isolation, `device_launcher`, anti-cheat verification (`verification-report.json`), Canary SLO gates, and automatic fallback when no plugin is present.

## Motivation

### Goals

1. **Decouple engine/model adaptation velocity from `gpustack-operator` control-plane releases**:
   - Today, every new serving-engine version, tensor layout dimension (e.g., GQA `num_kv_heads_local`), MoE family, or multi-op fusion pattern requires synchronized changes across `engine-sentinel` (`probe.py`, `forge_verifier.py`, `kernel_loader.py`, `verifier_families/`), `pkg/modelkernelkey`, `pkg/modelforger`, `pkg/modelmanager/ingest`, and the external sandbox runner.
   - Expose a frozen 4-method `ForgeEnginePlugin/v1` host interface (`discover_and_probe`, `build_stock_callable`, `generate_inputs`, `install_dispatch`) in `gpustack-engine-sentinel` so engine-specific adaptation lives inside the runner image's immutable plugin bundle while `gpustack-operator` stays thin, stable, and runner-agnostic.
2. **Support unified `CaptureUnit` (`custom_op` and `fx_subgraph`) end-to-end without three-way drift**:
   - Admit `OpFamilyCustomOp = "custom_op"` and `OpFamilyFXSubgraph = "fx_subgraph"` across `pkg/modelkernelkey`, `pkg/modelforger`, `pkg/modelmanager/ingest`, and `engine-sentinel`, carrying live-captured `CaptureUnit` descriptors (`gpustack-forge-capture/v1`) from `/gpustack/v1/probe` through `forge-request.json` (`captureUnits` / `capture-units/*.json`) to `forge-runner` and `forge-verifier`, and preserving optional `irHash16` on `DispatchManifestEntry`.
   - Keep hard exclusion fences for multi-GPU collectives (`nccl`, `rccl`, `hccl`, `all_reduce`, `all_to_all`, `all_gather`, `reduce_scatter`), regular dense GEMMs (`aten.mm`, `addmm`, `bmm`, `cublas`, `rocblas`), and host-sync ops strictly enforced fail-closed in Go and Python.
3. **Preserve `forge-verifier` independence, pure-device production dispatch, and zero-regression fallback**:
   - `forge-verifier` remains the sole producer of `verification-report.json`, enforcing parent-dictated timing, ELF64/launch-table audits, and anti-cheat checks even when delegating stock-op oracle replay and GPU input synthesis to a verified plugin.
   - Refine `forge_verifier.py`'s `< 5%` `EMPTY_OR_DEGENERATE_GRAPH` guard so fast microsecond native device kernels (`graph_median_us >= 1.0 us`) evaluated against Python-host-bound eager baselines (`host_bound_ratio >= 0.8`) are not false-rejected, while truly empty graphs (`< 0.25 us` or `"graph is empty"` warning) still fail closed.
   - Serving Pods without a staged plugin (or with `GPUSTACK_FORGER_ENABLE_ENGINE_PLUGIN=false`) continue executing existing built-in `engine-sentinel` probe, verifier, and `kernel_loader` paths with zero behavioral change and zero rollout churn on unbound `ModelDeployment`s.

### Non-Goals

- Implementing runner-side LLM synthesis, prompt routing, FX graph rewriting templates, or vendor-specific engine adapters inside `gpustack-operator`; those live inside external runner images implementing `ForgeEnginePlugin/v1`.
- Adding any new third-party Python dependencies to `engine-sentinel` (`engine-sentinel/python/pyproject.toml` MUST remain `dependencies = []`, pure Python standard library at top level).
- Modifying `ModelDeployment` or `ModelDeploymentForger` CRD Go API fields that require breaking schema migrations; serving-Pod plugin staging metadata travels additively inside the existing `ModelDeploymentForgerBinding` annotation JSON (`modeldeployment.gpustack.ai/forger-binding`).
- Relaxing production security invariants: serving Pods never execute untrusted arbitrary Python kernel code (plugin `install_dispatch` binds verified `device_aot` `.cubin`/`.hsaco` artifacts through `engine-sentinel`'s `DeviceLauncher` with automatic stock fallback), and `forge-runner` never writes `verification-report.json`.

## Proposal

Deliver a clean, strictly additive, backward-compatible host-loader stack across Go and Python in 5 cohesive layers:

1. **Additive Wire Contracts (`pkg/modelkernelkey`, `pkg/modelforger`, `pkg/modelmanager/ingest`, `pkg/worker/runtimecontrol`, `engine-sentinel/.../protocol.py`)**:
   - Add `OpFamilyCustomOp = "custom_op"` and `OpFamilyFXSubgraph = "fx_subgraph"` to `pkg/modelkernelkey/op_family.go` (admitted when `AllowCaptureUnits` is set or in verified capture-backed artifacts, keeping standard 14 + 2 MoE/FP8 families intact and collectives/dense-GEMMs/host-sync fail-closed).
   - Add `CaptureUnitSchemaVersion = "gpustack-forge-capture/v1"`, `ForgeEnginePluginProtocolVersion = "gpustack-forge-engine-plugin/v1"`, `ForgeRequest.CaptureUnits []json.RawMessage`, `InputConfigMapSpec.CaptureUnits []json.RawMessage` (projected to `capture-units/<safeId>.json` within the `MaxInputConfigMapBytes` budget), and `DispatchManifestEntry.IRHash16 string` (`^[a-f0-9]{16}$` when non-empty) across `pkg/modelforger/schema.go`, `pkg/modelforger/sandbox.go`, and `pkg/modelmanager/ingest/{ingest,merge}.go`.
   - Add `ProbePayload.CaptureUnits []json.RawMessage` and `ProbeDiagnostics.{EnginePluginActive,EnginePluginProtocolVersion}` in `pkg/worker/runtimecontrol/probe.go` and plumb matched `CaptureUnits` from probe responses into `BuildInputConfigMap` in `pkg/worker/controllers/worker/model_deployment_forger_phases.go`.
2. **Pure-Stdlib `ForgeEnginePlugin/v1` Host Loader (`engine-sentinel/python/gpustack_engine_sentinel/plugin_host.py`)**:
   - Read plugin bundle root from `GPUSTACK_FORGE_ENGINE_PLUGIN_DIR` (default unset; standard Pod mount `/var/run/gpustack/forge/plugin`).
   - Return `None` cleanly when the env var is unset or the directory is absent/empty (allowing graceful built-in fallback when a runner image does not ship a plugin).
   - When `forge-engine-plugin.yaml` is present, fail closed on any integrity or schema error:
     - Parse YAML/JSON with a bounded pure-stdlib parser (zero external deps, rejecting `__proto__`/control characters/oversized files).
     - Validate `apiVersion` (`^[a-z0-9.-]+/v1(?:alpha1|beta1)?$`), `kind == "ForgeEnginePlugin"`, `spec.protocolVersion == "gpustack-forge-engine-plugin/v1"`, safe dotted `spec.entrypoint`, required `spec.methods` (`discover_and_probe`, `build_stock_callable`, `generate_inputs`, `install_dispatch`), and `spec.checksums` / `checksums.sha256`.
     - Walk `<plugin_dir>/python` with `os.lstat` rejecting any symlink, path traversal, ELF binary (`\x7fELF`), `.so`, `.db`, `.sqlite`, `.cubin`, `.hsaco`, `.pyc`, or unlisted/mismatched-SHA256 file.
     - Import `spec.entrypoint` from `<plugin_dir>/python` and validate all 4 required callables exist, returning an immutable `LoadedEnginePlugin` descriptor.
3. **Sentinel Delegation Hooks (`probe.py`, `forge_verifier.py`, `kernel_loader.py`, `server.py`)**:
   - **`probe.py`**: When `LoadedEnginePlugin` is active, invoke `plugin.discover_and_probe(engine_ctx, budget)` inside the bounded probe window, validate returned `CaptureUnit` records fail-closed against collective/dense-GEMM/host-sync/node-count (`2..5`) rules, emit `capture_units` + `diagnostics.engine_plugin_active = True` in `/gpustack/v1/probe`, and fall back cleanly to built-in distillation when no plugin is staged.
   - **`forge_verifier.py`**: When a `CaptureUnit` exists for the candidate `localKernelKey` (from `forge-request.json` `captureUnits` or `capture-units/*.json`) and `LoadedEnginePlugin` is active, resolve `stock_callable = plugin.build_stock_callable(capture_unit)` and `inputs = plugin.generate_inputs(capture_unit, bucket_axes, stress_profile=..., device=..., seed=...)` inside the verifier's isolated evaluation flow while retaining `forge-verifier`'s ELF64/launch-table audit, parent-dictated timing, and `verification-report.json` authority. Also refine the `< 5%` `EMPTY_OR_DEGENERATE_GRAPH` check so real microsecond device kernels (`graph_median_us >= 1.0 us`) against Python-host-bound eager baselines (`host_bound_ratio >= 0.8`) are not false-rejected.
   - **`kernel_loader.py`**: When `LoadedEnginePlugin` is active and `dispatch-manifest.json` contains `custom_op`/`fx_subgraph` entries (or plugin-handled entries), invoke `plugin.install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter)` passing `engine-sentinel`'s own verified `DeviceLauncher` backend, and merge the returned `DispatchStatsHandle` counters into `/gpustack/v1/runtime_config` `kernel_dispatch_stats` so Canary `KernelNotDispatched` and SLO gates remain unified.
4. **Control-Plane Staging & Kill-Switch (`pkg/worker/settings/value.go`, `pkg/modelforger/sandbox.go`, `pkg/worker/controllers/worker/model_deployment_forger.go`, `model_deployment_kernel.go`, `model_deployment_render.go`)**:
   - Add editable setting `ForgerEnableEnginePlugin` (`GPUSTACK_FORGER_ENABLE_ENGINE_PLUGIN`, default `"true"`).
   - Stage `/var/run/gpustack/forge/plugin` (`emptyDir`, `32 MiB`, `ReadOnly: true` on consumer) via a zero-GPU, PSA-`baseline`, `readOnlyRootFilesystem: true`, `Capabilities.Drop: ["ALL"]` initContainer `stage-engine-plugin` running the runner image with neutral source resolution:
     `src="${GPUSTACK_FORGE_ENGINE_PLUGIN_SOURCE:-/opt/gpustack/engine-plugin}"; if [ -f "$src/forge-engine-plugin.yaml" ]; then cp -R "$src/." /var/run/gpustack/forge/plugin/; fi`
   - Wire `stage-engine-plugin` into:
     1. `ForgeSandbox` (`pkg/modelforger/sandbox.go`, `External` mode when `EnableEnginePlugin` is true) so `forge-verifier` mounts `/var/run/gpustack/forge/plugin` read-only with `GPUSTACK_FORGE_ENGINE_PLUGIN_DIR=/var/run/gpustack/forge/plugin`.
     2. Bound `ModelDeployment` serving Pods (`model_deployment_forger.go` -> `ModelDeploymentForgerBinding.EnginePluginImage` / `EnginePluginImagePullPolicy` -> `model_deployment_kernel.go` / `model_deployment_render.go`), strictly gated on non-`takeOver`, `engine-sentinel` enabled, and `ForgerEnableEnginePlugin == true`, so unbound `ModelDeployment`s experience zero Pod template changes.

### User Stories

#### Story 1
As an operator maintainer of `gpustack-operator`, I want `engine-sentinel` to load a SHA-256-verified `ForgeEnginePlugin/v1` bundle staged from the sandbox runner image rather than embedding ever-growing vLLM/SGLang version- and model-specific hooks inside `gpustack-operator`, so that engine upgrades and new operator fusions ship via runner image updates without operator releases.

#### Story 2
As a `ModelDeploymentForger` user running MoE or microsecond-bound decode workloads, I want `probe`, `forge-verifier`, and serving-Pod `kernel_loader` to pass through unified `CaptureUnit` (`custom_op` and `fx_subgraph`) descriptors and delegate stock-op replay and FX pattern-replacement dispatch through `ForgeEnginePlugin/v1`, while keeping `forge-verifier` anti-cheat verification, pure-device `.cubin`/`.hsaco` safety, and Canary SLO rollback fully enforced by the operator.

#### Story 3
As a cluster administrator upgrading `gpustack-operator`, I want existing `ModelDeployment`s, Mock sandboxes, and runner images that do not ship a `ForgeEnginePlugin/v1` bundle to keep running identically with zero rollout churn and an instant `GPUSTACK_FORGER_ENABLE_ENGINE_PLUGIN=false` emergency kill-switch.

### Core Features & Acceptance Criteria

#### 1. `LocalKernelKey`, `CaptureUnit`, & `DispatchManifest` Additive Contracts
- `pkg/modelkernelkey/op_family.go`:
  - Define `OpFamilyCustomOp = "custom_op"` and `OpFamilyFXSubgraph = "fx_subgraph"`.
  - Add `AllowCaptureUnits bool` on `OpCapabilities` (or opt-in validation helper `IsAllowedOpFamilyWithCapabilities` / `ParseLocalKernelKeyWithCapabilities`) so `custom_op` and `fx_subgraph` keys are admitted strictly when `AllowCaptureUnits` is true, while legacy default callers continue admitting only the existing families and hard-excluding collectives and dense GEMMs.
- `pkg/modelforger/schema.go` & `pkg/modelforger/sandbox.go`:
  - Add `CaptureUnitSchemaVersion = "gpustack-forge-capture/v1"` and `ForgeEnginePluginProtocolVersion = "gpustack-forge-engine-plugin/v1"`.
  - Add `CaptureUnits []json.RawMessage` (`json:"captureUnits,omitempty"`) to `ForgeRequest` and `InputConfigMapSpec`; validate each `CaptureUnit` JSON object (`schemaVersion == "gpustack-forge-capture/v1"`, `captureId`, `kind` in `{"custom_op","fx_subgraph"}`, matching `localKernelKey`, bounded node count `2..5` for `fx_subgraph`, fail-closed exclusion of collective/dense-GEMM/host-sync targets).
  - Project external `capture-units/<safeId>.json` entries in `BuildInputConfigMap` and `ConfigMapVolumeItems` while enforcing `MaxInputConfigMapBytes`.
  - Add additive `IRHash16 string` (`json:"irHash16,omitempty"`) to `DispatchManifestEntry` validated as 16 lowercase hex chars when non-empty across `pkg/modelforger/schema.go`, `pkg/modelmanager/ingest/ingest.go`, and `pkg/modelmanager/ingest/merge.go`.
- `pkg/worker/runtimecontrol/probe.go` & `pkg/worker/controllers/worker/model_deployment_forger_phases.go`:
  - Add `CaptureUnits []json.RawMessage` to `ProbePayload` and `EnginePluginActive bool` / `EnginePluginProtocolVersion string` to `ProbeDiagnostics`.
  - Filter probed `CaptureUnits` to the selected `forgeKeys` and pass them into `ForgeRequest.CaptureUnits` / `BuildInputConfigMap` when launching `ForgeSandbox`.

#### 2. Pure-Stdlib `ForgeEnginePlugin/v1` Host Loader (`plugin_host.py`)
- New module `engine-sentinel/python/gpustack_engine_sentinel/plugin_host.py` with pure-stdlib imports only.
- Constants in `protocol.py`:
  - `ENV_FORGE_ENGINE_PLUGIN_DIR = "GPUSTACK_FORGE_ENGINE_PLUGIN_DIR"`
  - `DEFAULT_FORGE_ENGINE_PLUGIN_DIR = "/var/run/gpustack/forge/plugin"`
  - `FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION = "gpustack-forge-engine-plugin/v1"`
  - `CAPTURE_UNIT_SCHEMA_VERSION = "gpustack-forge-capture/v1"`
  - `REQUIRED_ENGINE_PLUGIN_METHODS = ("discover_and_probe", "build_stock_callable", "generate_inputs", "install_dispatch")`
- `load_engine_plugin(plugin_dir=None, *, env=None) -> LoadedEnginePlugin | None`:
  - Returns `None` when `GPUSTACK_FORGE_ENGINE_PLUGIN_DIR` is unset/empty OR the directory does not exist OR contains no `forge-engine-plugin.yaml`.
  - Raises typed `EnginePluginLoadError` (fail-closed) when `forge-engine-plugin.yaml` is present but fails schema validation, protocol version check, method signature presence, checksum verification (`spec.checksums` and/or `checksums.sha256`), symlink/traversal rejection, or forbidden binary/extension rejection (`\x7fELF`, `.so`, `.db`, `.sqlite`, `.cubin`, `.hsaco`, `.pyc`).
  - Validates every file under `<plugin_dir>/python` is accounted for in the checksum manifest (no unverified extra files dropped into the directory).

#### 3. Sentinel Delegation in `probe.py`, `forge_verifier.py`, & `kernel_loader.py`
- **`probe.py`**:
  - When `load_engine_plugin()` returns an active plugin, call `plugin.discover_and_probe(engine_ctx, budget)` within the probe wall-clock/SHM caps, filter/validate emitted `CaptureUnit` objects fail-closed against excluded collectives/dense-GEMMs/host-sync ops, merge them into `ProbePayload` (`capture_units`, `bottlenecks`, `capabilities`), and set `diagnostics["engine_plugin_active"] = True` and `diagnostics["engine_plugin_protocol_version"] = "gpustack-forge-engine-plugin/v1"`.
  - When `load_engine_plugin()` returns `None`, execute existing built-in distillation unchanged.
  - When `load_engine_plugin()` raises `EnginePluginLoadError`, fail closed with structured diagnostic error (never silently loading a tampered plugin).
- **`forge_verifier.py`**:
  - Load optional `CaptureUnit` descriptors from `forge-request.json` (`captureUnits`) and `$GPUSTACK_FORGE_INPUT_DIR/capture-units/*.json` indexed by `localKernelKey`.
  - For candidates backed by a `CaptureUnit` (`custom_op` or `fx_subgraph`): require an active verified `LoadedEnginePlugin`, resolve `stock_callable = plugin.build_stock_callable(capture_unit)` and `inputs = plugin.generate_inputs(capture_unit, bucket_axes, stress_profile=..., device=..., seed=...)`, and run `forge-verifier`'s existing anti-cheat timing, ELF64/launch-table audit, and `verification-report.json` pipeline against that stock-replay oracle and baseline.
  - Refine the `< 5%` `EMPTY_OR_DEGENERATE_GRAPH` check: allow real microsecond device kernels (`graph_median_us >= 1.0`) when eager replay is Python-host-bound (`eager_host_bound_ratio >= 0.8`), while continuing to reject truly empty/no-op graphs (`graph_median_us < 0.25` or `"graph is empty"` warning).
- **`kernel_loader.py`**:
  - Accept `custom_op` and `fx_subgraph` entries (and optional `irHash16`) in `dispatch-manifest.json` when an active verified `LoadedEnginePlugin` is loaded.
  - Delegate `install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter)` to the plugin, passing a safe `DeviceLauncher` adapter backed strictly by `engine-sentinel`'s verified `.cubin`/`.hsaco` loader (zero arbitrary untrusted Python execution).
  - Merge plugin `DispatchStatsHandle` counters (`applicable_invocations` / `applicableInvocations`, `forged_executions` / `forgedExecutions`, `fallback_executions` / `fallbackExecutions`, `shape_mismatches` / `shapeMismatches`) into `kernel_dispatch_stats` served by `/gpustack/v1/runtime_config`.

#### 4. Operator Pod Staging & Kill-Switch
- `pkg/worker/settings/value.go`: add editable setting `ForgerEnableEnginePlugin` (`forger-enable-engine-plugin`, env `GPUSTACK_FORGER_ENABLE_ENGINE_PLUGIN`, default `"true"`, mirroring `ForgerEnableDeviceAotArtifacts`).
- `pkg/modelforger/sandbox.go`:
  - Add `EnginePluginVolumeName = "forge-engine-plugin"`, `EnginePluginMountPath = "/var/run/gpustack/forge/plugin"`, `StageEnginePluginContainerName = "stage-engine-plugin"`, `EnvForgeEnginePluginDir = "GPUSTACK_FORGE_ENGINE_PLUGIN_DIR"`, `EnvForgeEnginePluginSource = "GPUSTACK_FORGE_ENGINE_PLUGIN_SOURCE"`, `DefaultEnginePluginSourceDir = "/opt/gpustack/engine-plugin"`.
  - Add `EnableEnginePlugin *bool` to `SandboxPodSpec` (nil defaults to `true`).
  - In `External` mode when enabled: add bounded `32 MiB` `emptyDir` volume, PSA-`baseline` zero-GPU `stage-engine-plugin` initContainer running `spec.SandboxSpec.Runner.Image` before `forge-verifier`, and read-only mount + `GPUSTACK_FORGE_ENGINE_PLUGIN_DIR=/var/run/gpustack/forge/plugin` on `forge-verifier`.
- `api/worker/v1alpha1/model_deployment_forger.go` & `pkg/worker/controllers/worker/{model_deployment_forger.go,model_deployment_forger_binding.go,model_deployment_kernel.go,model_deployment_render.go}`:
  - Add optional `EnginePluginImage string` (`json:"enginePluginImage,omitempty"`) and `EnginePluginImagePullPolicy core.PullPolicy` (`json:"enginePluginImagePullPolicy,omitempty"`) to `ModelDeploymentForgerBinding` (annotation JSON; zero CRD migration).
  - Populate them from `mdf.Spec.Sandbox.Runner.Image` / `ImagePullPolicy` when `mdf` binds a target `ModelDeployment` in `External` mode (and refresh if `Runner.Image` changes while bound).
  - In `model_deployment_kernel.go` & `model_deployment_render.go`: when the target `ModelDeployment` carries a non-empty `EnginePluginImage` in its `forger-binding` annotation, `ForgerEnableEnginePlugin` is true, `engine-sentinel` is enabled, and `!takeOver`, render the `stage-engine-plugin` initContainer (zero-GPU, PSA-`baseline`, `readOnlyRootFilesystem: true`, `Capabilities.Drop: ["ALL"]`) + `32 MiB` `emptyDir` read-only mount + `GPUSTACK_FORGE_ENGINE_PLUGIN_DIR=/var/run/gpustack/forge/plugin` on the main serving container, and include `EnginePluginImage` in the role's pod-template spec hash so updating the runner image rolls the plugin cleanly while unbound deployments stay untouched.

### Notes / Constraints / Caveats

- **Runner-Agnostic Naming Hygiene**: `gpustack-operator` MUST NOT hardcode external runner product names in Go/Python code, env var names, or container scripts. Use strictly neutral names (`GPUSTACK_FORGE_ENGINE_PLUGIN_DIR`, `GPUSTACK_FORGE_ENGINE_PLUGIN_SOURCE`, `/opt/gpustack/engine-plugin`, `gpustack-forge-engine-plugin/v1`, `gpustack-forge-capture/v1`).
- **Zero New Python Dependencies**: `engine-sentinel/python/pyproject.toml` MUST keep `dependencies = []`; `plugin_host.py` uses pure stdlib only (no `PyYAML`, no `torch` at import time).
- **Rolling Upgrade Safety**: All additions to `ForgeRequest`, `DispatchManifestEntry`, `ProbePayload`, `ProbeDiagnostics`, and `ModelDeploymentForgerBinding` are strictly additive (`omitempty` in Go, optional keys in Python). Upgrade `gpustack-operator-model-manager` before `gpustack-operator-worker` when enabling `custom_op` / `fx_subgraph` ingestion.
- **No Unintended Rollout Churn**: `ModelDeployment`s without a `forger-binding` annotation (or bound to a `Mock` forger, or when `GPUSTACK_FORGER_ENABLE_ENGINE_PLUGIN=false`) MUST produce byte-identical rendered Pod specs.
- **Go & Python Conventions**: Follow `AGENTS.md` — `snake_case` multi-word Go filenames, signed-off commits (`git commit -s`), table-driven Go tests, Ruff-clean Python (`make lint python`), and `make lint docs` when touching docs.

### Boundaries

- **Always:**
  - Validate plugin manifests and SHA-256 checksums fail-closed before importing any file from `GPUSTACK_FORGE_ENGINE_PLUGIN_DIR`.
  - Keep `stage-engine-plugin` initContainers zero-GPU, `readOnlyRootFilesystem: true`, `allowPrivilegeEscalation: false`, `Capabilities.Drop: ["ALL"]`, and bounded `emptyDir` (`32 MiB`).
  - Keep `forge-verifier` as the sole producer of `verification-report.json` and `DeviceLauncher` as the sole production kernel execution backend.
  - Run `go test`, `engine-sentinel` pytest, `make lint python`, `make lint`, and `make lint docs` as applicable.
- **Ask first:**
  - Any breaking change to `api/worker/v1` or `api/worker/v1alpha1` CRD schemas requiring `make generate` beyond additive annotation structs.
  - Adding any runtime dependency to `engine-sentinel/python/pyproject.toml`.
- **Never:**
  - Hardcode external runner product brand strings, private IPs, or host-local scratch paths in `gpustack-operator`.
  - Allow `plugin_host.py` to load symlinks, ELF binaries, `.so`/`.db`/`.sqlite`/`.pyc` files, or files missing from the verified checksum manifest.
  - Modify files in external repositories from inside this worktree.

### Risks and Mitigations

- **Incompatible or missing plugin inside an older runner image** → Mitigation: `stage-engine-plugin` checks `[ -f "$src/forge-engine-plugin.yaml" ]` and exits `0` leaving the staging dir empty when absent; `load_engine_plugin()` returns `None` cleanly and falls back to built-in `engine-sentinel` logic.
- **Tampered or corrupt plugin bundle on staging volume** → Mitigation: fail-closed `EnginePluginLoadError` rejects mismatched SHA-256, unlisted files, symlinks, ELF magic, invalid protocol version, or missing frozen methods before any Python `import` executes.
- **Serving Pod rollout churn on existing `ModelDeployment`s** → Mitigation: `stage-engine-plugin` is rendered ONLY when a `ModelDeployment` carries a `forger-binding` annotation with non-empty `enginePluginImage` and `ForgerEnableEnginePlugin` is true; unbound deployments remain untouched.
- **YAML edge cases in pure-stdlib manifest parsing** → Mitigation: support both JSON and the deterministic flat/nested mapping + list + quoted/unquoted scalar YAML emitted by `ForgeEnginePlugin/v1` manifests, reject tabs/anchors/tags fail-closed, and test both JSON and real exported YAML manifests thoroughly.

## Design Details

### Commands

All development and verification commands run from the repository root:

```sh
# Go unit tests for touched packages
go test ./pkg/modelkernelkey/... ./pkg/modelforger/... ./pkg/modelmanager/ingest/... ./pkg/worker/runtimecontrol/... ./pkg/worker/settings/... ./pkg/worker/controllers/worker/...

# Engine-sentinel Python tests and lint
(cd engine-sentinel/python && uv run pytest)
make lint python

# Go & docs lint
make lint
make lint docs
```

### Project Structure

```text
api/worker/v1alpha1/
  model_deployment_forger.go              # Additive EnginePluginImage & PullPolicy on ModelDeploymentForgerBinding
pkg/modelkernelkey/
  op_family.go                            # OpFamilyCustomOp, OpFamilyFXSubgraph, AllowCaptureUnits capability
  local_kernel_key.go                     # Capability-aware parsing for capture-unit op families
pkg/modelforger/
  schema.go                               # CaptureUnitSchemaVersion, ForgeRequest.CaptureUnits, DispatchManifestEntry.IRHash16
  sandbox.go                              # capture-units ConfigMap projection + stage-engine-plugin initContainer in ForgeSandbox
pkg/modelmanager/ingest/
  ingest.go                               # Preserve & validate irHash16 and capture-backed op families during ingestion
  merge.go                                # Preserve irHash16 across cumulative dispatch-manifest merges
pkg/worker/runtimecontrol/
  probe.go                                # ProbePayload.CaptureUnits + ProbeDiagnostics plugin metadata
pkg/worker/settings/
  value.go                                # ForgerEnableEnginePlugin editable setting (default "true")
pkg/worker/controllers/worker/
  model_deployment_forger.go              # Populate/refresh EnginePluginImage on forger-binding annotation
  model_deployment_forger_phases.go       # Plumb probed CaptureUnits into ForgeRequest & InputConfigMap
  model_deployment_kernel.go              # Serving-Pod stage-engine-plugin render helper + spec-hash plumbing
  model_deployment_render.go              # Inject stage-engine-plugin volume/initContainer/env when bound & enabled
engine-sentinel/python/gpustack_engine_sentinel/
  protocol.py                             # Plugin env/version constants & typed EnginePluginLoadError
  plugin_host.py                          # NEW: pure-stdlib ForgeEnginePlugin/v1 manifest, SHA-256, and loader
  probe.py                                # Plugin discover_and_probe delegation + CaptureUnit exclusion fence
  forge_verifier.py                       # Plugin build_stock_callable/generate_inputs delegation + degenerate-graph guard fix
  kernel_loader.py                        # Plugin install_dispatch delegation with DeviceLauncher + telemetry merge
engine-sentinel/python/tests/
  test_plugin_host.py                     # NEW: manifest, YAML/JSON, SHA-256, symlink/ELF/traversal fail-closed tests
  test_plugin_delegation.py               # NEW: probe, verifier, kernel_loader end-to-end plugin delegation tests
```

### Code Style

- **Go**: `snake_case` multi-word filenames, explicit error wrapping, plain concise comments (no emoji or spec task IDs in comments), table-driven tests with declarative cases.
- **Python**: `from __future__ import annotations`, pure stdlib at module top level (`dependencies = []`), Ruff-clean (`ruff check` + `ruff format --check`), fail-closed validation with explicit error codes.

Representative pure-stdlib host loader interface in `engine-sentinel/python/gpustack_engine_sentinel/plugin_host.py`:

```python
from __future__ import annotations

from collections.abc import Callable, Mapping
from dataclasses import dataclass
from pathlib import Path
from typing import Any


@dataclass(frozen=True)
class LoadedEnginePlugin:
    plugin_dir: Path
    protocol_version: str
    entrypoint: str
    manifest: dict[str, Any]
    discover_and_probe: Callable[[Any, dict[str, Any]], dict[str, Any]]
    build_stock_callable: Callable[..., Callable[..., Any]]
    generate_inputs: Callable[..., tuple[tuple[Any, ...], dict[str, Any]]]
    install_dispatch: Callable[[Any, dict[str, Any], Any], dict[str, Any]]


def load_engine_plugin(
    plugin_dir: str | Path | None = None,
    *,
    env: Mapping[str, str] | None = None,
) -> LoadedEnginePlugin | None:
    """Validate forge-engine-plugin.yaml + SHA-256 checksums fail-closed and return the plugin."""
    ...
```

### Implementation Plan

Ordered as a dependency-aware DAG with disjoint `Owns:` globs (`T2` || `T3` can proceed in parallel after `T1`, and `T4` || `T5` can proceed in parallel after their respective predecessors). Every commit MUST be signed-off (`git commit -s`) and leave its tests green.

- [x] **T1 · Additive Go Contracts (`modelkernelkey`, `modelforger`, `ingest`, `runtimecontrol`)**
      Blocked by: None
      Owns: `pkg/modelkernelkey/op_family.go`, `pkg/modelkernelkey/op_family_test.go`, `pkg/modelkernelkey/local_kernel_key.go`, `pkg/modelkernelkey/local_kernel_key_test.go`, `pkg/modelforger/schema.go`, `pkg/modelforger/schema_test.go`, `pkg/modelmanager/ingest/ingest.go`, `pkg/modelmanager/ingest/ingest_test.go`, `pkg/modelmanager/ingest/merge.go`, `pkg/modelmanager/ingest/merge_test.go`, `pkg/worker/runtimecontrol/probe.go`, `pkg/worker/runtimecontrol/probe_test.go`
      Gate: review
      Acceptance: `OpFamilyCustomOp` (`custom_op`) and `OpFamilyFXSubgraph` (`fx_subgraph`) validate cleanly under `AllowCaptureUnits` while collectives/dense-GEMMs/host-sync remain fail-closed; `ForgeRequest.CaptureUnits`, `DispatchManifestEntry.IRHash16`, and `ProbePayload.CaptureUnits` / `ProbeDiagnostics.{EnginePluginActive,EnginePluginProtocolVersion}` round-trip cleanly with full backward compatibility; `ingest` and `merge` validate and preserve `irHash16` and capture-backed entries.
      Verify: `go test ./pkg/modelkernelkey/... ./pkg/modelforger/... ./pkg/modelmanager/ingest/... ./pkg/worker/runtimecontrol/...`

- [x] **T2 · Pure-Stdlib `ForgeEnginePlugin/v1` Host Loader in `engine-sentinel`**
      Blocked by: None
      Owns: `engine-sentinel/python/gpustack_engine_sentinel/protocol.py`, `engine-sentinel/python/gpustack_engine_sentinel/plugin_host.py`, `engine-sentinel/python/tests/test_plugin_host.py`
      Gate: review
      Acceptance: `plugin_host.py` has zero non-stdlib imports; returns `None` cleanly when `GPUSTACK_FORGE_ENGINE_PLUGIN_DIR` is unset/empty or lacks `forge-engine-plugin.yaml`; parses both JSON and real exported YAML `forge-engine-plugin.yaml` manifests; verifies `protocolVersion == "gpustack-forge-engine-plugin/v1"`, all 4 frozen methods, and every file's SHA-256 digest under `python/`; rejects symlinks, path traversal, ELF magic, `.so`/`.db`/`.sqlite`/`.cubin`/`.hsaco`/`.pyc`, unlisted files, and digest mismatches fail-closed with `EnginePluginLoadError`.
      Verify: `(cd engine-sentinel/python && uv run pytest tests/test_plugin_host.py) && make lint python`

- [x] **T3 · `ForgerEnableEnginePlugin` Setting, `ForgeSandbox` Staging, & Serving-Pod Binding/Render Wiring**
      Blocked by: T1
      Owns: `api/worker/v1alpha1/model_deployment_forger.go`, `pkg/worker/settings/value.go`, `pkg/worker/settings/value_test.go`, `pkg/modelforger/sandbox.go`, `pkg/modelforger/sandbox_test.go`, `pkg/worker/controllers/worker/model_deployment_forger.go`, `pkg/worker/controllers/worker/model_deployment_forger_binding.go`, `pkg/worker/controllers/worker/model_deployment_forger_phases.go`, `pkg/worker/controllers/worker/model_deployment_kernel.go`, `pkg/worker/controllers/worker/model_deployment_render.go`, `pkg/worker/controllers/worker/model_deployment_forger_test.go`, `pkg/worker/controllers/worker/model_deployment_kernel_test.go`, `pkg/worker/controllers/worker/model_deployment_render_test.go`
      Acceptance: `ForgerEnableEnginePlugin` (`GPUSTACK_FORGER_ENABLE_ENGINE_PLUGIN`, default `"true"`) is registered and editable; `BuildInputConfigMap` projects `CaptureUnits` cleanly within `MaxInputConfigMapBytes`; `ForgeSandbox` (`External` mode when enabled) adds zero-GPU PSA-`baseline` `stage-engine-plugin` initContainer + `32 MiB` `emptyDir` read-only mount + `GPUSTACK_FORGE_ENGINE_PLUGIN_DIR` on `forge-verifier`; `ModelDeploymentForger` populates `EnginePluginImage` / `EnginePluginImagePullPolicy` on `forger-binding` and `ModelDeployment` renders `stage-engine-plugin` only for bound non-`takeOver` sentinel-enabled Pods (zero diff on unbound Pods); `model_deployment_forger_phases.go` plumbs probed `CaptureUnits` into `ForgeRequest`.
      Verify: `go test ./pkg/modelforger/... ./pkg/worker/settings/... ./pkg/worker/controllers/worker/...`

- [ ] **T4 · `engine-sentinel` Delegation in `probe.py`, `forge_verifier.py`, & `kernel_loader.py` + Degenerate-Graph Guard Fix**
      Blocked by: T2
      Owns: `engine-sentinel/python/gpustack_engine_sentinel/probe.py`, `engine-sentinel/python/gpustack_engine_sentinel/forge_verifier.py`, `engine-sentinel/python/gpustack_engine_sentinel/kernel_loader.py`, `engine-sentinel/python/tests/test_plugin_delegation.py`, `engine-sentinel/python/tests/test_forge_verifier.py`
      Acceptance: `probe.py` delegates to `plugin.discover_and_probe` when loaded, enforces fail-closed collective/dense-GEMM/host-sync/node-count (`2..5`) checks on returned `CaptureUnit`s, and falls back cleanly when `load_engine_plugin()` is `None`; `forge_verifier.py` delegates `CaptureUnit`-backed candidates to `plugin.build_stock_callable` and `plugin.generate_inputs` while keeping `forge-verifier` as sole `verification-report.json` authority, and fixes the `< 5%` `EMPTY_OR_DEGENERATE_GRAPH` guard for fast real device kernels (`>= 1.0 us`) vs host-bound eager baselines (`host_bound_ratio >= 0.8`); `kernel_loader.py` delegates `install_dispatch` with a verified `DeviceLauncher` adapter and merges plugin stats into `/gpustack/v1/runtime_config`.
      Verify: `(cd engine-sentinel/python && uv run pytest) && make lint python`

- [ ] **T5 · End-to-End Cross-Layer Verification, Docs Sync, & PR Readiness**
      Blocked by: T3, T4
      Owns: `docs/modules/model-deployment/`, `docs/README.md`, `specs/2026-12-09-forger-engine-plugin-host-loader.md`
      Acceptance: Document the `ForgeEnginePlugin/v1` host-loader contract, `GPUSTACK_FORGER_ENABLE_ENGINE_PLUGIN` setting, `GPUSTACK_FORGE_ENGINE_PLUGIN_DIR` / `GPUSTACK_FORGE_ENGINE_PLUGIN_SOURCE` env contract, and `CaptureUnit` passthrough in operator docs (keeping `docs/README.md` in sync); run full Go test suite on all touched packages, full `engine-sentinel` pytest suite, `make lint`, `make lint python`, and `make lint docs` with zero errors; flip spec `Status: Built`.
      Verify: `go test ./pkg/modelkernelkey/... ./pkg/modelforger/... ./pkg/modelmanager/ingest/... ./pkg/worker/runtimecontrol/... ./pkg/worker/settings/... ./pkg/worker/controllers/worker/... && (cd engine-sentinel/python && uv run pytest) && make lint && make lint python && make lint docs`

### Test Plan

[ ] I/we understand the owners of the involved components may require updates to existing tests to make this code solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates
- Preserve all existing `281+` `engine-sentinel` pytest cases and all Go `modelkernelkey`/`modelforger`/`ingest`/`worker` table-driven tests unchanged for legacy non-plugin flows so backward compatibility is proven continuously.

#### Unit tests
- `pkg/modelkernelkey` (`op_family_test.go`, `local_kernel_key_test.go`): `2026-12-09` — table-driven tests for `custom_op` and `fx_subgraph` acceptance under `AllowCaptureUnits`, rejection when disabled, and fail-closed rejection of collectives/dense GEMMs.
- `pkg/modelforger` (`schema_test.go`, `sandbox_test.go`): `2026-12-09` — `ForgeRequest.CaptureUnits` validation, `capture-units/*.json` ConfigMap projection + byte-budget enforcement, `DispatchManifestEntry.IRHash16` validation, and `stage-engine-plugin` initContainer + PSA `baseline` + `GPUSTACK_FORGE_ENGINE_PLUGIN_DIR` rendering (enabled vs disabled vs Mock mode).
- `pkg/modelmanager/ingest` (`ingest_test.go`, `merge_test.go`): `2026-12-09` — ingestion and cumulative merge of `custom_op`/`fx_subgraph` dispatch manifests with `irHash16` and fail-closed rejection of malformed `irHash16`.
- `pkg/worker/settings` & `pkg/worker/controllers/worker` (`value_test.go`, `model_deployment_forger_test.go`, `model_deployment_kernel_test.go`, `model_deployment_render_test.go`): `2026-12-09` — `ForgerEnableEnginePlugin` setting default/kill-switch, `forger-binding` `EnginePluginImage` propagation, serving-Pod `stage-engine-plugin` injection (zero diff on unbound Pods), and probed `CaptureUnits` passthrough to `ForgeRequest`.
- `engine-sentinel/python/tests/test_plugin_host.py`: `2026-12-09` — pure-stdlib YAML + JSON manifest parsing, valid plugin load, empty/missing directory fallback (`None`), and fail-closed rejection of bad protocol version, missing method, SHA-256 mismatch, unlisted file, symlink, `..` traversal, ELF magic, `.so`/`.db`/`.pyc`.
- `engine-sentinel/python/tests/test_plugin_delegation.py` & `test_forge_verifier.py`: `2026-12-09` — mock `ForgeEnginePlugin/v1` exercising `discover_and_probe`, `build_stock_callable`, `generate_inputs`, and `install_dispatch` (including `DeviceLauncher` binding, stock fallback, and `kernel_dispatch_stats` aggregation), plus degenerate-graph guard tests for fast microsecond native kernels vs empty graphs.

#### Integration tests
- Full `engine-sentinel` delegation slice in `test_plugin_delegation.py`: stage a realistic on-disk `ForgeEnginePlugin/v1` bundle with `forge-engine-plugin.yaml` + `checksums.sha256` -> run `/gpustack/v1/probe` -> emit `CaptureUnit` (`fx_subgraph`) -> run `forge_verifier` with `forge-request.json` -> verify `verification-report.json` PASSED -> run `kernel_loader` `install_dispatch` -> assert `/gpustack/v1/runtime_config` reports positive `forged_executions` and zero `fallback_executions`.
- Full Go controller reconciliation slice in `model_deployment_forger_test.go`: mock sentinel `/gpustack/v1/probe` returning `capture_units` -> assert `ForgeSandbox` input ConfigMap contains `captureUnits` and Pod mounts `stage-engine-plugin` -> assert bound `ModelDeployment` renders `stage-engine-plugin` while unbound `ModelDeployment` is unchanged.

#### e2e tests
- Offline CI gates (`go test`, `uv run pytest`, `make lint`, `make lint python`, `make lint docs`) pass with zero warnings/errors.
- Live GPU cluster certification (post-merge alongside runner image carrying `ForgeEnginePlugin/v1` at `GPUSTACK_FORGE_ENGINE_PLUGIN_SOURCE`): deploy `ModelDeploymentForger` against vLLM/SGLang on CUDA and ROCm nodes, verify `stage-engine-plugin` populates `/var/run/gpustack/forge/plugin`, `probe` emits live `fx_subgraph` `CaptureUnit`s, `forge-verifier` verifies via stock-op replay, and serving Pods dispatch fused `.cubin`/`.hsaco` kernels with positive hits and zero fallbacks.

## Alternatives

1. **Mount a separate dedicated OCI plugin image via a new CRD field `spec.sandbox.enginePlugin.image`**:
   - Deferred: requires a new CRD schema field, `make generate` / Helm CRD bump, and dual image-version coordination by users. Staging from `spec.sandbox.runner.image` guarantees the engine plugin version and the sandbox synthesis runner are always 1:1 lockstep with zero extra user configuration, while `GPUSTACK_FORGE_ENGINE_PLUGIN_SOURCE` keeps the staging contract runner-agnostic.
2. **Import the plugin directly from the runner image by running `forge-verifier` inside the runner image instead of the serving engine image**:
   - Rejected: `forge-verifier` MUST run inside the target serving `EngineImage` so its CUDA/ROCm driver, PyTorch, Triton, vLLM, and SGLang ABI matches production serving Pods 1:1. Copying only the pure-Python `ForgeEnginePlugin/v1` bundle via a zero-GPU initContainer preserves serving-engine ABI fidelity.
3. **Allow plugins to supply arbitrary Python kernel callables directly into serving Pods without `DeviceLauncher`**:
   - Rejected: violates `gpustack-operator`'s core production safety boundary (no untrusted dynamic Python execution or runtime compiler toolchains in serving Pods). `install_dispatch` binds verified pure-device `.cubin`/`.hsaco` artifacts through `engine-sentinel`'s `DeviceLauncher` with automatic stock fallback.

## Open Questions

1. **Serving-Pod Plugin Image Digest Pinning**: Should `ModelDeploymentForger` pin `ModelDeploymentForgerBinding.EnginePluginImage` to the resolved `@sha256:...` digest once the first `ForgeSandbox` runner Pod reports its `ContainerStatus.ImageID`, or pass `spec.sandbox.runner.image` directly? Passing `spec.sandbox.runner.image` initially (and optionally pinning if already digest-pinned) avoids delaying the first serving-Pod probe on a cold cluster; revisit if strict air-gapped digest enforcement is requested.
