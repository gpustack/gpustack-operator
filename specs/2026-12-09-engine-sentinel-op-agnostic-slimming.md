# Spec: Op-Agnostic `gpustack-engine-sentinel` Slimming (GitHub-Actions Slot Model)

Status: Shipped
Type: Feature

- **Related Specs**: [2026-11-25-model-deployment-forger.md](2026-11-25-model-deployment-forger.md) · [2026-11-30-forger-forgevo-runner-contract.md](2026-11-30-forger-forgevo-runner-contract.md) · [2026-12-08-forger-measurement-fidelity-and-fusion-hooks.md](2026-12-08-forger-measurement-fidelity-and-fusion-hooks.md) · [2026-12-09-forger-engine-plugin-host-loader.md](2026-12-09-forger-engine-plugin-host-loader.md)

## Summary

Converge `gpustack-operator`'s `engine-sentinel` onto a lean, op-agnostic **CI slot harness** modeled like GitHub Actions: `gpustack-operator` owns the fixed infrastructure slots, mandatory inputs, security/anti-cheat guardrails, and fixed wire outputs, while external runners implementing `ForgeEnginePlugin/v1` (`gpustack-forge-engine-plugin/v1`, such as `@gpustack/forgevo`'s `forgevo-plugin`) fill every engine- and operator-specific slot. This spec retires `verifier_families/` (`standard_ops.py`, `moe_gemm.py`), `moe_dispatch.py`, and hardcoded op-family distillation/hook/oracle branches in `probe.py`, `kernel_loader.py`, and `forge_verifier.py`; eliminates the 201M-element MoE verification host OOM (`exit 137`) via seeded GPU-native input regeneration instead of disk tensor IPC; keeps `External` forging as the sole production default (`Mock` strictly scoped to unit/controller tests); and ensures `forgevo-plugin` provides complete single-op (`custom_op`, including `moe_grouped_gemm`) and multi-op (`fx_subgraph`) emission, stock replay, and serving dispatch.

## Motivation

### Goals

1. **Establish the GitHub-Actions Slot Boundary between `gpustack-operator` and `forgevo`**:
   - `gpustack-operator` provides the **fixed slot harness** (mandatory inputs, pluggable execution slots, fixed validated outputs, security & Canary SLO authority):
     - **Control-Plane Slot**: `/gpustack/v1/{live,ready,runtime_config,goodput_window,drain}`, `GoodputObserver`, graceful drain, readiness latch.
     - **Probe Slot (`probe.py`)**: bounded single-flight Kineto/profiler capture window + raw trace collection + runtime environment -> invokes `plugin.discover_and_probe(engine_ctx, budget)` -> enforces collective/dense-GEMM/host-sync exclusion fences and payload caps -> emits fixed `ProbePayload` (`CaptureUnit[]`, bottlenecks, definitions, workloads) to `forge-runner`.
     - **Synthesis Slot (`ForgeSandbox` `forge-runner`)**: PSA-`baseline` GPU sandbox receiving `forge-request.json` + `capture-units/*.json` -> emits fixed `dispatch-manifest.json` + pure-device `.cubin`/`.hsaco` + `launch-table.json` + `campaign-snapshot.tar.zst`.
     - **Verify Slot (`forge_verifier.py`)**: isolated anti-cheat verification shell inside clean `<engine-image>` -> invokes `plugin.build_stock_callable(capture_unit)` + `plugin.generate_inputs(capture_unit, ...)` -> enforces ELF64/launch-table audits, read-only input checks, poisoned multi-buffer CUDA/HIP Graph replay, 100-rep Graph timing + wall-clock lower bounds, generic dtype-aware tensor parity (`tensor_compare.py`) -> emits authoritative `verification-report.json`.
     - **Dispatch Slot (`kernel_loader.py` + `device_launcher.py`)**: loads and SHA-256-verifies `.cubin`/`.hsaco` + `launch-table.json` via `DeviceLauncher` -> invokes `plugin.install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter)` -> aggregates `DispatchStatsHandle` counters into `/gpustack/v1/runtime_config` -> drives Canary `sloGate`.
2. **Retire ~13,000–18,000 LoC of duplicated op-family code from `gpustack-operator`**:
   - Delete `verifier_families/` (`__init__.py`, `standard_ops.py`, `moe_gemm.py` — 3,743 LoC) and `moe_dispatch.py` (939 LoC).
   - Remove hardcoded op-family distillation from `probe.py`, hardcoded vLLM/SGLang op-family dispatchers from `kernel_loader.py` (lines 2503–4721), and legacy op-family oracle/input-generation paths from `forge_verifier.py`.
   - Zero future operator releases needed when adding new operators (`moe_grouped_gemm`, FP8 quant, MLA, fused subgraphs) or adapting to new `vLLM`/`SGLang` versions.
3. **Eliminate the 201M-element MoE `forge-verifier` host OOM (`exit 137`)**:
   - Real-hardware Case 4 Gen 14 showed `forge-runner` synthesizing a `4.094x` `moe_grouped_gemm` `.cubin` (`142.34 us -> 34.77 us`), which then OOMKilled `forge-verifier` (`exit 137`) because parent/child IPC serialized 8–12 copies of `[128, 768, 2048]` (`~402 MB` each = `>4 GiB`) via `_save_tensor_payload` (`torch.save`).
   - Switch CaptureUnit verification IPC to **seeded GPU-native recipe passing**: parent passes lightweight JSON `(capture_unit, bucket_axes, stress_profile, seed)` (~2 KB) to the isolated child; both child and parent regenerate identical deterministic tensors directly on GPU via `plugin.generate_inputs(..., device=device, seed=seed)` and only serialize compact output tensors (`(M, N)`, ~24 KB) or compact input checksums.
4. **Make `External` forging the clear default; scope `Mock` strictly to tests**:
   - `spec.sandbox.runnerMode` defaults to `External` in CRD schemas, webhooks, and docs.
   - Retain lightweight Go `Mock` unit/controller tests where valuable for K8s state-machine coverage, remove brittle or awkward mock E2E coupling (`case-38.sh` legacy mock-verifier assumptions) in favor of strong Python/Go contract unit tests + real-hardware E2E validation, and document the boundary clearly across `docs/` and `site/`.

### Non-Goals

- Breaking Kubernetes CRD schemas (`ModelDeployment`, `ModelDeploymentForger`, `ModelKernelArtifact`) or removing `ModelDeploymentForgerBinding` annotation compatibility.
- Relaxing any security or anti-cheat guarantee: LLM-synthesized kernels remain pure-device `.cubin`/`.hsaco` + `gpustack-kernel-launch/v1` loaded exclusively through `engine-sentinel`'s `DeviceLauncher`, and `gpustack-operator` remains the sole issuer of `verification-report.json`.
- Adding external Python runtime dependencies (`engine-sentinel/python/pyproject.toml` MUST stay `dependencies = []`).
- Moving HTTP serving control-plane endpoints (`server.py`, `goodput_observer.py`, `drain.py`, `latch.py`, `uvicorn_hook.py`), `device_launcher.py`, or `plugin_host.py` out of `gpustack-operator`.

## Proposal

Deliver the op-agnostic slot architecture across two synchronized worktrees (verified together on real CUDA/ROCm hardware before opening PRs):

1. **Extract Op-Agnostic `tensor_compare.py` & Delete `verifier_families/` (`gpustack-operator`)**:
   - Create `engine-sentinel/python/gpustack_engine_sentinel/tensor_compare.py` (~350 LoC) owning ONLY generic tensor metadata validation, NaN/Inf rejection, integer exact match, vectorized `allclose`, and FP8 (`float8_e4m3fn` / `float8_e4m3fnuz` / `float8_e5m2`) matched-ratio + cosine-similarity comparison. Zero op-family names, zero math formulas, zero input generators.
   - Delete `engine-sentinel/python/gpustack_engine_sentinel/verifier_families/` (`__init__.py`, `standard_ops.py`, `moe_gemm.py`).
2. **Slim `forge_verifier.py` into an Op-Agnostic Anti-Cheat Shell + Seeded GPU IPC (`gpustack-operator`)**:
   - Remove all legacy op-family oracle builders, synthetic input generators, and `verifier_families` imports.
   - Require an active `LoadedEnginePlugin` (`ForgeEnginePlugin/v1`) and matching `CaptureUnit` (`gpustack-forge-capture/v1`) for every candidate verified in `forge_verifier.py` (failing closed with `ENGINE_PLUGIN_REQUIRED` / `CAPTURE_UNIT_MISSING`).
   - Implement **seeded GPU-native recipe IPC** (`_build_capture_input_recipe` -> child invokes `plugin.generate_inputs(capture_unit, bucket_axes, stress_profile=..., device=device, seed=seed)` directly on GPU) when total input size exceeds a small threshold (e.g., `> 16 MiB`) or for all CaptureUnit checks, eliminating multi-GB CPU/`/tmp` tensor serialization and preventing `exit 137` OOM on 201M-element MoE weights.
   - Verify input immutability without 400 MB CPU clones by computing a fast GPU checksum (e.g., sum/xor-fingerprint over sampled/full tensor bytes on GPU) before and after candidate execution for large tensors (`> 32 MiB`), while keeping exact tensor comparison for small tensors.
   - Preserve 100% of anti-cheat gates: ELF64 `.cubin`/`.hsaco` & `launch-table.json` static audit, `dispatch-manifest.json` SHA-256 verification, isolated child worker with allowlisted scrubbed env + seccomp BPF, poisoned multi-buffer CUDA/HIP Graph replay, non-contiguous strided view parity, 100-rep cached Graph timing + wall-clock lower bound, refined `< 5%` degenerate-graph guard, and authoritative `verification-report.json`.
3. **Slim `probe.py` & `kernel_loader.py` and Delete `moe_dispatch.py` (`gpustack-operator`)**:
   - Delete `engine-sentinel/python/gpustack_engine_sentinel/moe_dispatch.py` and remove its bootstrap call from `__init__.py`.
   - Slim `probe.py`: keep generic probe auth, single-flight lock, `ProbeManager` lifecycle, raw Chrome/Kineto trace file collection (`load_chrome_trace_events`, `select_rank0_trace_file`), SHM/wall-clock caps, `collect_runtime_environment`, `validate_capture_unit`, exclusion fences (`is_excluded_capture_target` / `is_excluded_operator`), and `LoadedEnginePlugin.discover_and_probe(engine_ctx, budget)` delegation. Pass raw trace events + trace file path + model config in `engine_ctx` so the plugin owns 100% of single-op and FX subgraph distillation. Fail closed with `ENGINE_PLUGIN_REQUIRED` when no plugin is staged.
   - Slim `kernel_loader.py`: remove lines 2503–4721 (all legacy hardcoded op-family dispatchers and vLLM/SGLang monkey-patches). Keep manifest validation, `DeviceAotKernelOverride`, `PluginDeviceLauncherAdapter`, `KernelDispatchRegistry`, `install_plugin_dispatch`, and `aggregate_kernel_reports`.
4. **Complete Self-Sufficient Single-Op + FX Support in `forgevo-plugin` (`forgevo` companion worktree)**:
   - Update `forgevo_plugin/engines/vllm.py` and `forgevo_plugin/engines/sglang.py` so `discover_and_probe` distills raw Kineto traces + model config + FX graphs into BOTH:
     - **Single-op `CaptureUnit`s (`kind: "custom_op"`)** for `moe_grouped_gemm`, `rmsnorm`, `fused_add_rmsnorm`, `activation_quant` (`silu_and_mul` / `static_scaled_fp8_quant` / `dynamic_scaled_fp8_quant`), `rope_kv_append`, `paged_attention`, `moe_router_topk`, `moe_permute_unpermute` across `vLLM` (CUDA + ROCm) and `SGLang` (`sgl_kernel`).
     - **Multi-op `CaptureUnit`s (`kind: "fx_subgraph"`)** (`2..5` nodes).
   - Complete `forgevo_plugin/stock_replay.py` so `build_stock_callable` and `generate_inputs` natively support all single-op `custom_op` CaptureUnits (including GPU-native `moe_grouped_gemm` input synthesis & real engine/torch batched replay with zero host OOM, GQA `num_kv_heads_local` RoPE, `sgl_kernel.*`, and `vllm._custom_ops.*`) as well as `fx_subgraph`.
   - Complete `forgevo_plugin/fx_dispatch.py` (and single-op dispatcher) so `install_dispatch` attaches pure-device `DeviceLauncher` bindings for BOTH `fx_subgraph` and single-op `custom_op` (including `moe_grouped_gemm` / `fused_moe`, zero-copy `fused_add_rmsnorm` residual aliasing, GQA fail-closed RoPE guard, `sgl_kernel` hooks) and emits unified `DispatchStatsHandle` counters.
5. **Default `External` Forging, Test Hardening, & Docs (`gpustack-operator`)**:
   - Confirm `External` is the default everywhere in CRD/webhooks/docs; keep Go unit/controller mock tests lightweight and isolated to tests.
   - Audit `.agents/skills/gpustack-operator-e2e/cases/case-38.sh`: remove or replace any legacy non-plugin mock/stub verification path that contradicts the op-agnostic plugin-only architecture, strengthen Python/Go unit tests for `ForgeEnginePlugin/v1` contract flexibility, and document the GitHub-Actions slot model in `docs/modules/model-deployment/forger.md` and `docs/reference/model-deployment-forger-internals.md`.

### User Stories

#### Story 1
As a `gpustack-operator` maintainer, I want `engine-sentinel` to act strictly as an op-agnostic CI slot harness (providing mandatory inputs, pluggable plugin slots, security/anti-cheat enforcement, and fixed wire outputs) with zero `verifier_families/` math oracles and zero hardcoded engine monkey-patches, so that `forgevo` can evolve single-op and fused kernels independently without requiring `gpustack-operator` changes.

#### Story 2
As a `ModelDeploymentForger` user running large MoE FP8 models (`Qwen3-30B-A3B-FP8`, 201M expert weight elements), I want `forge-verifier` to validate `moe_grouped_gemm` and `fx_subgraph` candidates using GPU-native seeded input regeneration without serializing multi-GB tensors to `/tmp` or hitting `exit 137` OOM, so that `4x` MoE and `3x` FX kernels verify and promote cleanly into live serving.

#### Story 3
As an external runner author building a `ForgeEnginePlugin/v1` implementation (like `forgevo-plugin`), I want clear, well-tested plugin interface unit tests and documentation explaining every slot's inputs, outputs, and invariants, so I can build or upgrade custom engine adapters without relying on fragile mock E2E scripts.

### Core Features & Acceptance Criteria

1. **Deleted Legacy Modules**:
   - `engine-sentinel/python/gpustack_engine_sentinel/verifier_families/` removed (`git status` shows deleted).
   - `engine-sentinel/python/gpustack_engine_sentinel/moe_dispatch.py` removed.
   - Zero references to `verifier_families` or `moe_dispatch` remain in `engine-sentinel/python/`.
2. **Op-Agnostic `tensor_compare.py` & Slimmed `forge_verifier.py` / `probe.py` / `kernel_loader.py`**:
   - Total lines across `engine-sentinel/python/gpustack_engine_sentinel/*.py` reduced from `28,312` LoC to `<= 12,000` LoC (targeting `~9,000–11,000` LoC with `device_launcher.py` 3,209 + control plane 3,417 + `plugin_host.py` 1,193 + slimmed `forge_verifier.py`/`probe.py`/`kernel_loader.py`/`tensor_compare.py`).
   - `forge_verifier.py` fails closed with `ENGINE_PLUGIN_REQUIRED` / `CAPTURE_UNIT_MISSING` when plugin or CaptureUnit is absent, preserves all anti-cheat checks, and verifies 201M-element MoE CaptureUnits in `< 512 MiB` host RAM using seeded GPU input regeneration (zero `exit 137` OOM).
   - `engine-sentinel/python/pyproject.toml` remains `dependencies = []`.
3. **Complete Single-Op + FX `forgevo-plugin` Coverage**:
   - `forgevo-plugin` emits `kind: custom_op` CaptureUnits (including `moe_grouped_gemm`, `rmsnorm`, `fused_add_rmsnorm`, `activation_quant`, `rope_kv_append`, `paged_attention`) + `kind: fx_subgraph` CaptureUnits from raw Kineto traces + model config on `vLLM` (CUDA/ROCm) and `SGLang`, replays stock ops on GPU, and dispatches verified `.cubin`/`.hsaco` binaries through `DeviceLauncher`.
   - `forgevo` passes `make build`, `make lint`, and `make test` (`>= 95%` Python branch/line coverage).
4. **Unit Tests, Mock Alignment, & Documentation**:
   - `gpustack-operator` passes `ruff check`, `ruff format --check`, full `engine-sentinel/python` `pytest` suite (with strengthened plugin-contract flexibility tests), and Go unit tests (`pkg/modelkernelkey`, `pkg/modelforger`, `pkg/modelmanager/ingest`, `pkg/worker/runtimecontrol`, `pkg/worker/controllers/worker`).
   - `docs/modules/model-deployment/forger.md` and `docs/reference/model-deployment-forger-internals.md` document the GitHub-Actions slot model, `External`-by-default forging, and test-only `Mock` scope; `case-38.sh` aligned or stripped of stale non-plugin verifier assumptions.
5. **Real-Hardware E2E Qualification Before PR**:
   - Deploy locally built slimmed `gpustack-operator` + updated `forgevo` images onto dual-node K3s (`k3s-192-168-50-17`) and complete real-hardware E2E + `5 x 60s` uncontended benchmarks on Case 4 (`Qwen3-30B-A3B-FP8` MoE — verifying `moe_grouped_gemm` + `fx_subgraph` pass `forge-verifier` with zero OOM), Case 1 (`vLLM Qwen3-8B`), and Case 2 (`SGLang Qwen3-8B`).

### Notes / Constraints / Caveats

- **Runner-Agnostic Naming**: Keep all `gpustack-operator` identifiers neutral (`ForgeEnginePlugin`, `CaptureUnit`, `GPUSTACK_FORGE_ENGINE_PLUGIN_DIR`).
- **DCO Sign-Off**: Every commit in both repos MUST carry `Signed-off-by:` (`git commit -s`).
- **Worktree Isolation**: Never edit `main` directly in either repo.

### Boundaries

- **Always:** Keep `DeviceLauncher`, `plugin_host.py`, anti-cheat Graph/wall-clock verification, `verification-report.json` authority, and `/gpustack/v1/*` control plane in `gpustack-operator`; run full unit tests + real-hardware E2E before opening PRs.
- **Ask first:** Any breaking CRD field removal (`api/worker/v1alpha1/*.go`) or breaking change to the 4 `ForgeEnginePlugin/v1` method signatures.
- **Never:** Trust `forge-runner` to issue `verification-report.json`; add external runtime deps to `engine-sentinel/python/pyproject.toml`; push directly to `main` or omit DCO sign-off.

### Risks and Mitigations

- **Legacy runner images without `ForgeEnginePlugin/v1`** → Explicit fail-closed `ENGINE_PLUGIN_REQUIRED` diagnostic + documented breaking transition in `release-note`.
- **Raw trace handoff between `probe.py` and `forgevo-plugin`** → Keep `backend` (Kineto profiler + raw trace path + model config) cleanly passed in `engine_ctx` so `forgevo-plugin` works with both live serving engines and offline unit-test mocks without requiring `probe.py` to know any operator family.
- **Large test-file refactor in `engine-sentinel/python/tests/`** → Delete strictly op-family-oracle test files (`test_moe_gemm.py`, `test_forge_verifier_standard_ops.py`, `test_vllm_hooks.py`), trim op-family-specific assertions from `test_probe_and_distillation.py`/`test_kernel_loader.py`/`test_forge_verifier.py`, and add rich op-agnostic contract tests covering `tensor_compare`, seeded GPU IPC, `plugin_host`, `probe`, `kernel_loader`, and `forge_verifier`.

## Design Details

### Commands

```bash
# gpustack-operator Python lint, format, unit tests & LoC check
cd engine-sentinel/python
ruff check gpustack_engine_sentinel tests
ruff format --check gpustack_engine_sentinel tests
uv run --with pytest --with pytest-cov pytest -q
wc -l gpustack_engine_sentinel/*.py

# gpustack-operator Go unit tests
go test ./pkg/modelkernelkey/... ./pkg/modelforger/... ./pkg/modelmanager/ingest/... ./pkg/worker/runtimecontrol/... ./pkg/worker/controllers/worker/...

# forgevo build, lint, test
cd /path/to/forgevo-worktree
make build && make lint && make test
```

### Project Structure

```text
engine-sentinel/python/gpustack_engine_sentinel/
  __init__.py               # Thin bootstrap (no moe_dispatch import)
  server.py                 # HTTP control plane (/gpustack/v1/*)
  protocol.py               # Shared constants, schema versions, error codes
  goodput_observer.py       # Live TTFT/ITL/Goodput sliding-window telemetry
  drain.py                  # Graceful replica drain coordinator
  latch.py                  # One-shot readiness / failure latch
  uvicorn_hook.py           # ASGI server wrapper for engine control plane
  forge_step.py             # Bounded step-wrapper termination log emitter
  device_launcher.py        # Pure-device .cubin/.hsaco loader & launch-table validator
  plugin_host.py            # Pure-stdlib SHA-256-verified ForgeEnginePlugin/v1 loader
  tensor_compare.py         # NEW (~350 LoC): op-agnostic shape/dtype/NaN/allclose/FP8 comparator
  forge_verifier.py         # SLIMMED: op-agnostic anti-cheat CaptureUnit verifier + seeded GPU IPC
  probe.py                  # SLIMMED: bounded Kineto trace collector + plugin.discover_and_probe host
  kernel_loader.py          # SLIMMED: manifest/DeviceLauncher + plugin.install_dispatch host
  # DELETED:
  # - verifier_families/ (__init__.py, standard_ops.py, moe_gemm.py)  [-3,743 LoC]
  # - moe_dispatch.py                                                  [-939 LoC]
```

### Code Style

Pure stdlib at import time, explicit type annotations (`from __future__ import annotations`), Ruff-clean, fail-closed error codes (`ENGINE_PLUGIN_REQUIRED`, `CAPTURE_UNIT_MISSING`).

### Implementation Plan

- [x] **Task 1 — Extract `tensor_compare.py` and delete `verifier_families/` + `moe_dispatch.py`** (`gpustack-operator`):
  - Create `tensor_compare.py` with generic dtype canonicalization, shape/dtype metadata checks, NaN/Inf rejection, exact int comparison, vectorized `allclose`, and FP8 matched-ratio + cosine comparison.
  - Delete `verifier_families/` and `moe_dispatch.py`; remove all layer/op bootstrap hooks from `__init__.py`.
- [x] **Task 2 — Slim `probe.py` into a generic Kineto trace & `ForgeEnginePlugin/v1` probe host** (`gpustack-operator`):
  - Keep auth, single-flight locking, `ProbeManager`, raw Chrome trace loading/cleanup, SHM/wall-clock caps, runtime environment probe, `validate_capture_unit` (accepting single-op `custom_op` with canonical `opFamily` keys such as `moe_grouped_gemm`/`rmsnorm`), and exclusion fences (`is_excluded_operator`, `is_excluded_capture_target`).
  - Pass raw backend/trace context in `engine_ctx` to `plugin.discover_and_probe(engine_ctx, budget)` and validate returned `CaptureUnit[]` + `bottlenecks` fail-closed. Return `503 engine_plugin_required` when no plugin is staged.
- [x] **Task 3 — Slim `kernel_loader.py` into a `DeviceLauncher` + `ForgeEnginePlugin/v1` dispatch host** (`gpustack-operator`):
  - Remove hardcoded op-family dispatchers and vLLM/SGLang monkey-patches (lines 2503–4721).
  - Keep `dispatch-manifest.json` verification, `DeviceAotKernelOverride`, `PluginDeviceLauncherAdapter`, `KernelDispatchRegistry`, `install_plugin_dispatch`, `aggregate_kernel_reports`, and automatic `GPUModelRunner.load_model` / `ModelRunner.load_model` plugin lifecycle hooks.
- [x] **Task 4 — Slim `forge_verifier.py` into an op-agnostic anti-cheat shell with seeded GPU-native IPC** (`gpustack-operator`):
  - Remove legacy op-family oracle/input branches, engine-native baseline probing, and `verifier_families` imports.
  - Route all candidate verification strictly through `LoadedEnginePlugin` (`build_stock_callable` + `generate_inputs`) and `CaptureUnit`, using ~2 KB JSON seeded GPU-native recipes across parent/child IPC (`>= 16 MiB` threshold) + bounded child VRAM buffering (`> 64 MiB`) so large 201M-element MoE weights never OOM host RAM or `/tmp` (`exit 137`).
  - Keep all anti-cheat gates (ELF64/launch-table audit, checksums, scrubbed env, seccomp BPF, poisoned multi-buffer CUDA/HIP Graph replay, non-contiguous strided view parity, cached Graph timing + wall-clock lower bound, `verification-report.json`).
- [x] **Task 5 — Complete 100% op-agnostic sentinel cut, Python/Go unit tests, and Operator Docs** (`gpustack-operator`):
  - Delete ALL op-family lists/patterns/distillation/config-key guessing (`OP_MOE_GROUPED_GEMM`, `OP_FP8_BLOCK_SCALED_GEMM`, `GROUPED_GEMM_OP_FAMILIES`, `M2_OP_FAMILIES`, `ALLOWED_OP_FAMILIES`, `_OP_FAMILY_PATTERNS`, `_MOE_GROUPED_GEMM_PATTERNS`, `distill_trace_events`, `_extract_*_model_dims`) from `engine-sentinel/python/`.
  - Replace with op-agnostic raw trace aggregation (`summarize_raw_trace_events` / `summarize_raw_probe_directory`) + raw model metadata (`collect_raw_model_metadata`), open safe-slug `LocalKernelKey` validation (`^[a-z][a-z0-9_]{1,63}$`), hard security exclusions (collectives, host-sync, dense BLAS), open architecture policy, and open DType comparison in `tensor_compare.py` (including NVFP4/MXFP8/packed byte-exact fallback).
  - Align Go `pkg/modelkernelkey/op_family.go` (plugin-mode open safe slugs + open arch) & `pkg/modelforger/schema.go`; pass Go unit tests (`modelkernelkey`, `modelforger`, `ingest`, `runtimecontrol`) and full Python `pytest` (`179 passed`) + Ruff check/format.
  - Update `docs/modules/model-deployment/forger.md` and `docs/reference/model-deployment-forger-internals.md` documenting the GitHub-Actions slot model, `External`-by-default forging, and test-only `Mock` scope.
- [x] **Task 6 — Move trace distillation & complete single-op (`custom_op`) + `fx_subgraph` self-sufficiency in `forgevo-plugin`** (`forgevo`):
  - Add `forgevo_plugin/trace_distill.py` owning 100% of Kineto classification (aligned with real vLLM/SGLang ops across Qwen, DeepSeek, GLM, Kimi, MiniMax), model-agnostic live `nn.Module` weight-shape truth + multi-family `hf_config` fallback, and FlashInfer-Trace distillation from raw op-agnostic sentinel probes.
  - Emit real vLLM/SGLang single-op `kind: custom_op` targets (`torch.ops.vllm.fused_experts`, `sglang::fused_moe_kernel`, `torch.ops._moe_C.topk_softmax`/`grouped_topk`, `torch.ops.sgl_kernel.*`, etc.) + `fx_subgraph` CaptureUnits in `forgevo_plugin/engines/{vllm,sglang}.py`.
  - Complete GPU-native `build_stock_callable` + deterministic seeded `generate_inputs` in `forgevo_plugin/stock_replay.py` and live vLLM/SGLang serving-Pod dispatch hooks in `forgevo_plugin/runtime_hooks.py` + `fx_dispatch.py`.
  - Verify `forgevo` Ruff + full `pytest` suite (`205 passed, 3 skipped`, `96.53%` branch coverage >= 95%) and `plugin export` (`11` files).
- [x] **Task 7 — Real-Hardware E2E Qualification (Case 4 -> Case 1 -> Case 2) & PR Submission**:
  - Built local test images (`gpustack-operator:e2e-slim-v1` + `forgevo:e2e-plugin-single-op-cuda12.9`), deployed to `k3s-192-168-50-17`, and verified real-hardware E2E on Case 4 (`Qwen3-30B-A3B-FP8` MoE — `moe_grouped_gemm` + `rmsnorm` verified with zero OOM and promoted Gen 32, `22,516/22,516` live `device_aot` dispatch hits), Case 1 (`vLLM 0.34.0` `Qwen3-8B` — `rmsnorm` Gen 3 promoted, `20,300/20,300` live `device_aot` hits), and Case 2 (`SGLang 1.0.0` `Qwen3-8B` — `fused_add_rmsnorm` Gen 1 one-shot promoted, `19,115/19,115` live `device_aot` hits, Gen 2 `rope_kv_append` safely rolled back by Canary `sloGate`).
  - Opened DCO-signed PRs in both `gpustack-operator` and `forgevo` and aligned Case Study docs.

### Test Plan

- **Unit Tests (`gpustack-operator` Python)**:
  - `test_tensor_compare.py`: shape/dtype mismatch rejection, NaN/Inf rejection, int exact parity, BF16/FP16/FP32 vectorized `allclose`, FP8 (`e4m3fn`/`e4m3fnuz`/`e5m2`) matched-ratio + cosine checks.
  - `test_plugin_host.py` & `test_plugin_delegation.py`: plugin loading, SHA-256 tamper rejection, symlink/ELF rejection, flexible mock plugin implementations for all 4 slots (`discover_and_probe`, `build_stock_callable`, `generate_inputs`, `install_dispatch`), `ENGINE_PLUGIN_REQUIRED` fail-closed diagnostics.
  - `test_forge_verifier.py` & `test_forge_verifier_device_aot.py`: CaptureUnit verification end-to-end, seeded GPU-native IPC path (asserting large input tensors are NOT serialized to disk), ELF64/launch-table static audits, poisoned multi-buffer CUDA/HIP Graph replay, non-contiguous strided view parity, 100-rep cached Graph timing + wall-clock lower bound, anti-cheat rejections.
  - `test_probe_and_distillation.py` & `test_kernel_loader.py` & `test_device_launcher.py`: raw trace handoff to plugin, exclusion fence enforcement on plugin output, `DeviceLauncher` pure-device loading, `DispatchStatsHandle` aggregation.
- **Unit Tests (`gpustack-operator` Go)**:
  - `go test ./pkg/modelkernelkey/... ./pkg/modelforger/... ./pkg/modelmanager/ingest/... ./pkg/worker/runtimecontrol/... ./pkg/worker/controllers/worker/...`
- **Unit Tests (`forgevo`)**:
  - `make build && make lint && make test` (`>= 95%` branch/line coverage across `forgevo_eval` and `forgevo_plugin`, covering single-op `custom_op` distillation, `moe_grouped_gemm` GPU replay/synthesis, `sgl_kernel` adapter, and `install_dispatch`).
- **Real-Hardware E2E (`k3s-192-168-50-17`)**:
  - Case 4 (`sm_89` + `vLLM 0.34.0` + `Qwen/Qwen3-30B-A3B-FP8` MoE): `moe_grouped_gemm` + `fx_subgraph` pass slimmed `forge-verifier` (zero OOM!) -> Canary `sloGate` promotion -> `5 x 60s` uncontended benchmark.
  - Case 1 (`sm_89` + `vLLM 0.34.0` + `Qwen/Qwen3-8B` BF16): single-op + FX CaptureUnit synthesis -> verification -> Canary -> `5 x 60s` benchmark.
  - Case 2 (`sm_89` + `SGLang 1.0.0` + `Qwen/Qwen3-8B` BF16): SGLang plugin CaptureUnit synthesis + native `cuda_cpp_ptx` escalation -> verification -> `5 x 60s` benchmark.

## Alternatives

1. **Keep `verifier_families/` and legacy op hooks as a fallback alongside `ForgeEnginePlugin/v1`**:
   - Rejected: leaves ~20K LoC of duplicated op-specific math oracles and monkey-patches in `gpustack-operator`, directly causing recurring cross-repo breakages (such as #945 and Gen-14 OOM).
2. **Move `forge-verifier` execution out of `gpustack-operator` into `forgevo`**:
   - Rejected: violates the trust boundary — `gpustack-operator` must remain the independent verifier and sole issuer of `verification-report.json`.

## Open Questions

None — ready for implementation.
