# Spec: Op-Agnostic Forger Probe Enrichment, Real FX Graph Export, Per-Bucket True Engine Baselines, and ModelProfile

Status: Built
Blocked on: live-hardware E2E verification with companion `forgevo` Route 2 updates across vLLM (CUDA/ROCm) and SGLang.
Type: Feature

- **Related Specs**: [2026-11-25-model-deployment-forger.md](2026-11-25-model-deployment-forger.md) · [2026-11-30-forger-forgevo-runner-contract.md](2026-11-30-forger-forgevo-runner-contract.md) · [2026-12-08-forger-measurement-fidelity-and-fusion-hooks.md](2026-12-08-forger-measurement-fidelity-and-fusion-hooks.md) · [2026-12-09-forger-engine-plugin-host-loader.md](2026-12-09-forger-engine-plugin-host-loader.md) · [2026-12-09-engine-sentinel-op-agnostic-slimming.md](2026-12-09-engine-sentinel-op-agnostic-slimming.md)

## Summary

Close five upstream probe, wire-contract, sandbox-baseline, and verification-honesty gaps in `gpustack-operator` while strictly preserving the op-agnostic, model-agnostic, architecture-agnostic, and open-dtype `ForgeEnginePlugin/v1` slot boundary established by [2026-12-09-engine-sentinel-op-agnostic-slimming.md](2026-12-09-engine-sentinel-op-agnostic-slimming.md). This spec enriches `raw_model_metadata` with tensor dtypes, bounded nested `quantization_config`, `model_class`, and SGLang GPU-side `live_modules`; adds a passive, non-mutating `fx_observer.py` that exports bounded, privacy-stripped `torch.compile` FX graph snapshots into `raw_probe["fx_graphs"]`; introduces a **hybrid per-bucket true-engine baseline architecture** combining live Kineto per-bucket latencies (`ForgeRequest.BucketBaselineLatenciesUs`) with a short, isolated, fail-open pre-runner clean-engine `forge-baseline` initContainer in `ForgeSandbox`; plumbs an additive `ModelProfile` (including step GPU-time breakdown) from `ProbePayload` into `ForgeRequest`; enforces a fail-closed `baselineSource` honesty gate (`engine_native` vs `pytorch_fallback`) across `forge-verifier`, `pkg/modelforger`, and `pkg/modelmanager/ingest`; and unifies Go/Python operator exclusion rules so precision-agnostic grouped MoE and block-scaled GEMMs (FP8, MXFP8, NVFP4, MXFP4, INT4) admit cleanly through `CaptureUnit` without adding dtype-specific Go `OpFamily` enums.

## Motivation

Real-hardware E2E evolution runs across four serving configurations — NVIDIA `sm_89` (48 GiB GPU) with `vLLM 0.34.0` and `SGLang 1.0.0`, and AMD `gfx1101` (16 GiB GPU) with `vLLM 0.33.0`, covering dense BF16 (`Qwen3-4B`, `Qwen3-8B`) and sparse MoE FP8 (`Qwen3-30B-A3B-FP8`) — confirmed that the safety closed loop (`ForgeEnginePlugin/v1`, zero-OOM GPU verification, CUDA/HIP Graph replay, and Canary `sloGate` rollback) operates reliably. However, end-to-end serving `tps_out` deltas landed at `-0.59%` to `-0.89%` across all four runs.

A root-cause audit of `gpustack-operator` (post-#947/#948) exposed five upstream probe and wire-contract gaps that starve external runners of the ground truth required to synthesize genuinely faster multi-op FX fusions and quantized MoE kernels:

1. **`collect_raw_model_metadata()` drops tensor dtypes, nested `quantization_config`, and SGLang GPU modules**:
   - `engine-sentinel/python/gpustack_engine_sentinel/probe.py` (`_extract_primitive_mapping` and `collect_raw_model_metadata`) records only `weight_shapes` and positive-int `attrs` on `live_modules`, omits `weight_dtypes`, omits registered buffers (`_buffers`, where quantization scales often live), and drops dict-valued `hf_config.quantization_config` (losing `quant_method`, `weight_block_size`, `fmt`, `group_size`, and `activation_scheme`).
   - `engine-sentinel/python/gpustack_engine_sentinel/sglang/hooks.py` (`_extract_sglang_raw_metadata`) reads only `TokenizerManager`'s `model_config` and `server_args`, omitting GPU-side `model_runner.model` (`live_modules` and `model_class`).
2. **Zero real `torch.compile` FX graph topology reaches `plugin.discover_and_probe`**:
   - `/gpustack/v1/probe` runs in the CPU API-server process, while compiled `fx.GraphModule` artifacts live in GPU worker / scheduler processes and are often compiled during startup before any probe request arrives.
   - `vllm/utility.py` (`_finalize_worker_probe`) and `sglang/hooks.py` (`collect_probe`) return only flat Kineto kernel timing summaries and `raw_model_metadata`. External plugins must therefore guess hardcoded 2-node fusion pairs and miss real 2–5 node opportunities (such as QK-Norm + RoPE + KV Cache Append, or SiluAndMul + Dynamic FP8/NVFP4 Quant) or mismatch live compiled graphs.
3. **Single scalar average `baselineLatenciesUs` and engine-free runner measurement distortion**:
   - `ForgeRequest.BaselineLatenciesUs` (`pkg/modelforger/schema.go`) carries one scalar float per key (`GPUTimeUs / CallCount`), conflating launch-bound decode (`num_tokens=1`) with bandwidth-bound prefill (`num_tokens=512`).
   - `forge-runner` executes inside an engine-free runner image and evaluates candidates against slow PyTorch Eager (`15–20 us`), misreporting `2.5x–6x` speedups for kernels that are `0.99x–1.01x` against native `vllm._custom_ops` or `sgl_kernel` (`1.6–3.9 us`).
   - Live Kineto traces also suffer `0.5–2.0 us` profiler overhead and warm-L2 differences compared to `forge-verifier`'s `cold_l2_graph` timing mode, and a 3–5 step probe often hits only one token bucket.
4. **`ForgeRequest` carries no model-level structural context (`ModelProfile`)**:
   - `ForgeRequest` (`pkg/modelforger/schema.go`) does not tell the runner whether the model is dense or sparse MoE (`isMoE`, `modelClass`, `numLayers`, `numExperts`, `topK`, `quantization`) or how step GPU time splits across dense GEMM, attention, MoE, elementwise, communication, and other work.
5. **Unchecked `pytorch_fallback` baselines and dtype-coupled GEMM exclusions**:
   - `forge_verifier.py` hardcodes `"engine_baseline_source": "plugin_stock_replay"` even when `plugin.build_stock_callable(capture_unit)` fell back internally to PyTorch Eager.
   - `pkg/modelkernelkey/op_family.go` (`matchBlockScaledGEMMExclusion`, `matchDenseGEMMExclusion`), `pkg/modelforger/schema.go` (`ValidateCaptureUnit`, `validateCaptureUnitNode`), and `probe.py` (`is_excluded_operator`) false-reject precision-agnostic grouped/block-scaled MoE targets (such as `vllm::cutlass_fp4_moe_mm`, `sgl_kernel::fp8_blockwise_scaled_grouped_mm`, `nvfp4_grouped_gemm`, `mxfp4_grouped_gemm`).
   - `pkg/modelkernelkey/local_kernel_key.go` (`canonicalizeConstants`) restricts any constant named `"variant"` globally to `{"gdn", "kda", "mamba2"}`, breaking Go/Python `ComputeSignatureHash` parity for `custom_op` and grouped GEMM keys.

### Goals

1. **Preserve the `#947`/`#948` op-agnostic slot boundary**: keep zero operator-family heuristics, zero model-architecture config guesses, zero hardcoded engine version branches, and zero third-party Python dependencies (`dependencies = []`) in `engine-sentinel`.
2. **Deliver complete GPU-side metadata and real FX graph topology to `plugin.discover_and_probe`**: expose tensor dtypes, bounded nested `quantization_config`, `model_class`, SGLang GPU `live_modules`, and deduplicated, privacy-stripped `raw_probe["fx_graphs"]` from both vLLM and SGLang rank-0 workers without bloating `/gpustack/v1/runtime_config`.
3. **Provide apples-to-apples per-bucket true engine baselines to `forge-runner`**: implement a hybrid baseline model combining live Kineto per-bucket latencies (`ForgeRequest.BucketBaselineLatenciesUs` + `StageBucketRows`) with a fast, isolated, fail-open pre-runner clean-engine `forge-baseline` initContainer writing `engine-baselines.json` using the same `cold_l2_graph` timer as `forge-verifier`.
4. **Deliver validated `ModelProfile` and step breakdown in `ProbePayload` and `ForgeRequest`**: pass bounded, additive model-level structural context and step GPU-time breakdown within the `512 KiB` probe and ConfigMap budgets.
5. **Enforce baseline honesty and precision-agnostic GEMM admission fail-closed**: reject `pytorch_fallback` baselines across `forge-verifier`, `pkg/modelforger`, and `pkg/modelmanager/ingest`, and unify Go/Python 4-step operator exclusion rules so FP8, MXFP8, NVFP4, MXFP4, and INT4 grouped/block-scaled GEMMs admit cleanly with zero new Go `OpFamily` enums.

### Non-Goals

- Implementing LLM kernel synthesis, FX pattern matching, or engine-specific stock-op replay inside `gpustack-operator`; those belong to external `ForgeEnginePlugin/v1` bundles and runners (Route 2 in `forgevo`).
- Mutating live `torch.compile` / `fx.GraphModule` graphs during probing or `fx_observer.py` capture.
- Breaking Kubernetes CRD schemas (`api/worker/v1` or `api/worker/v1alpha1`) or altering the 4-method `ForgeEnginePlugin/v1` method signatures (`discover_and_probe`, `build_stock_callable`, `generate_inputs`, `install_dispatch`).
- Allowing `forge-runner` to write `engine-baselines.json` or allowing `forge-verifier` to skip independent stock baseline measurement.
- Adding third-party runtime dependencies to `engine-sentinel/python/pyproject.toml` (`dependencies = []` remains mandatory).
- Relaxing hard exclusions on multi-GPU collectives, host-sync ops, or regular dense BLAS GEMMs (`cublas`, `rocblas`, `hipblas`, `aten::mm`, `aten::addmm`, `aten::bmm`, `aten::matmul`, `aten::linear`, `nn.Linear`).

## Proposal

Deliver five strictly additive, backward-compatible upgrades across `engine-sentinel/python` and Go (`pkg/modelkernelkey`, `pkg/modelforger`, `pkg/modelmanager/ingest`, `pkg/worker/runtimecontrol`, `pkg/worker/controllers/worker`):

1. **Richer Op-Agnostic `raw_model_metadata` (vLLM + SGLang GPU Rank 0)**:
   - Upgrade `_extract_primitive_mapping()` and `collect_raw_model_metadata()` in `probe.py` to capture bounded depth-2 dicts (`quantization_config`, `rope_scaling`, `text_config`), bounded homogeneous primitive lists (`weight_block_size`, `architectures`), `model_class`, PP-aware `num_hidden_layers`, and per-module `weight_dtypes` across `__dict__`, `_parameters`, and `_buffers`.
   - Add an on-demand rank-0 `gpustack_engine_sentinel_probe_snapshot` handler in `sglang/hooks.py` that writes GPU-side `raw_model_metadata` and `fx_graphs` into a validated `/dev/shm` probe sidecar file strictly during `collect_probe()`, adding zero bytes to `get_internal_state()` or `/gpustack/v1/runtime_config`.
2. **Passive, Non-Mutating `fx_observer.py` for Real `torch.compile` FX Graphs**:
   - Add `engine-sentinel/python/gpustack_engine_sentinel/fx_observer.py` (pure stdlib at import time), activated lazily from `patch_vllm_gpu_model_runner_module` and `patch_sglang_model_runner_module` in GPU worker processes.
   - Observe `torch._inductor.compile_fx.compile_fx` (and custom callable `torch.compile` backends) passively without mutating graphs or retaining tensor/module references, deduplicating structurally identical graphs by `graph_hash16` with `repeat_count`, stripping all tensor values and Python code, and enforcing strict count and byte caps (`MAX_FX_GRAPHS = 16`, `MAX_FX_NODES_PER_GRAPH = 128`, `MAX_FX_GRAPHS_BYTES = 128 KiB`).
   - Provide a probe-time fallback walk of live `torch.fx.GraphModule` submodules on rank 0 when the compile-time buffer is empty.
3. **Hybrid Per-Bucket True Engine Baselines (`BucketBaselineLatenciesUs` + `forge-baseline` InitContainer)**:
   - Add `BucketBaselineLatenciesUs map[string]map[string]float64` (`json:"bucketBaselineLatenciesUs,omitempty"`) to `ForgeRequest`, populated from live probe per-bucket latencies while preserving scalar `BaselineLatenciesUs` and `TrafficSnapshot.StageBucketRows`.
   - In `BuildSandboxPod` (`pkg/modelforger/sandbox.go`) for `External` mode when `EnableEnginePlugin` is true, move `forge-stage-sentinel` and `stage-engine-plugin` ahead of `forge-runner` and insert a bounded, GPU-attached `forge-baseline` initContainer running `spec.EngineImage` (`python3 -m gpustack_engine_sentinel.forge_baseline`) immediately before `forge-runner`.
   - `forge-baseline` shares `forge_verifier.py`'s `cold_l2_graph` timing driver, measures `plugin.build_stock_callable(cu)` over every workload bucket in `workloads/*.jsonl` within a strict wall-clock cap, writes `gpustack-forge-baseline/v1` to `/var/run/gpustack/forge/baseline/engine-baselines.json` (`16 MiB` `emptyDir`, mounted `ReadOnly: true` in `forge-runner`, **unmounted** in `forge-verifier`), and exits `0` fail-open on partial/timeout degradation.
4. **Validated `ModelProfile` & `stepBreakdown` (`ProbePayload` -> `ForgeRequest`)**:
   - Let `plugin.discover_and_probe` emit an optional `model_profile` object (`<= 4 KiB`), sanitized and passed through by `probe.py`, unmarshaled into `ProbePayload.ModelProfile`, and validated in `ForgeRequest.ModelProfile`.
   - Reorder `_enforce_payload_budget()` and `BuildInputConfigMap()` eviction priorities so raw inputs (`fx_graphs`, `raw_events`, `raw_model_metadata`) drop first while `ModelProfile`, `BucketBaselineLatenciesUs`, and selected `CaptureUnits` are retained.
5. **`forge-verifier` Baseline Honesty Gate & Precision-Agnostic GEMM Admission**:
   - Standardize optional callable attribution attributes (`__gpustack_baseline_source__`, `__gpustack_baseline_detail__`) on `plugin.build_stock_callable(capture_unit)` with zero signature breakage.
   - Reject `"pytorch_fallback"` unconditionally in `forge_verifier.py` (`PYTORCH_FALLBACK_BASELINE_REJECTED`), `ValidateEvaluation`, and `model-manager` `readAndValidateVerificationReport`; enforce `GPUSTACK_FORGE_REQUIRE_ENGINE_NATIVE_BASELINE=1` on `forge-verifier` and `forge-baseline` in External+plugin mode so unattributed callables also fail closed in production.
   - Replace divergent Go/Python GEMM exclusion rules with one identical 4-step precedence classifier (collectives -> host-sync -> vendor dense BLAS / unscaled dense ops -> generic GEMM/MM with structural grouped/MoE and block-scaled qualifiers), pass target capabilities into `ValidateCaptureUnit` and `validateCaptureUnitNode`, and scope `linear_attention_recurrent` `"variant"` validation to that op family only.

### User Stories

#### Story 1
As an external `ForgeEnginePlugin/v1` author, I want `raw_probe` from both vLLM and SGLang rank-0 GPU workers to include tensor `weight_dtypes`, nested `quantization_config`, GPU-side `live_modules`, and real deduplicated `torch.compile` FX graphs (`fx_graphs`), so that `discover_and_probe` emits accurate multi-op `fx_subgraph` and precision-agnostic quantized MoE `CaptureUnit`s without guessing hardcoded pairs.

#### Story 2
As a `ModelDeploymentForger` operator running dense BF16 or sparse MoE FP8/FP4 workloads, I want `forge-runner` to receive both live per-bucket traffic weights (`BucketBaselineLatenciesUs` / `StageBucketRows`) and exact `cold_l2_graph` engine-native baselines across every token bucket (`engine-baselines.json`), plus `ModelProfile` step breakdowns, so that evolution optimizes against the real serving roofline instead of slow PyTorch Eager surrogates.

#### Story 3
As a cluster security and reliability owner, I want `forge-verifier` and `model-manager` to reject any candidate whose verification baseline fell back to pure PyTorch Eager (`PYTORCH_FALLBACK_BASELINE_REJECTED`), while keeping `forge-verifier` fully isolated from `forge-baseline` outputs and keeping multi-GPU collectives, host-sync, and regular dense BLAS GEMMs strictly excluded across Go and Python.

### Core Features & Acceptance Criteria

#### 1. Enriched `raw_model_metadata` (`probe.py` & `sglang/hooks.py`)
- `_extract_primitive_mapping(obj, *, max_keys=256, max_depth=2, max_list_len=16, max_str_len=256)` in `engine-sentinel/python/gpustack_engine_sentinel/probe.py`:
  - Accepts primitive scalars (`bool`, `int`, finite `float`, bounded `str` truncated to `max_str_len`).
  - Recursively extracts nested `Mapping` or `.to_dict()` objects up to `max_depth = 2` (capped at `64` keys per nested dict), automatically preserving `quantization_config`, `rope_scaling`, `text_config`, and `text_config.quantization_config` without hardcoding vendor key names.
  - Accepts homogeneous primitive lists/tuples (`len <= max_list_len`) of `int` (excluding `bool`), finite `float`, or bounded `str` (`<= 128` chars), automatically preserving `weight_block_size: [128, 128]`, `architectures`, and `modules_to_not_convert`.
- `collect_raw_model_metadata(...)`:
  - Emits `"model_class": type(model).__name__[:128]` when `model is not None`.
  - Extracts `num_hidden_layers` from `hf_config` or `model_config.get_num_layers(parallel_config)` multiplied by `pp_size` (default `1`, NEVER multiplied by `tp_size`).
  - Iterates `mod.__dict__`, `mod._parameters`, and `mod._buffers` on `model.named_modules()` (capped at `256` unique module signatures), emitting `"weight_dtypes": dict[str, str]` (normalized via `str(dtype).removeprefix("torch.")`) alongside `"weight_shapes": dict[str, list[int]]` and `"attrs": dict[str, int]`.
  - Includes `weight_dtypes` in the deduplication signature `sig` so identically shaped modules with different precisions (for example BF16 vs `float8_e4m3fn`) are not collapsed.
- SGLang GPU-side collection (`engine-sentinel/python/gpustack_engine_sentinel/sglang/hooks.py`):
  - Register `_UpdateHandler` key `PROBE_SNAPSHOT_BUNDLE_KEY = "gpustack_engine_sentinel_probe_snapshot"` in `patch_sglang_internal_state_module`.
  - `get_internal_state()` remains completely unchanged (zero `live_modules` or `fx_graphs` payload added to `/gpustack/v1/runtime_config`).
  - Inside `SGLangSentinelBackend.collect_probe()`, after the rank-0 Kineto trace is ready and before `purge_probe_dir(output_dir)`, invoke `set_internal_state(SetInternalStateReq(server_args={PROBE_SNAPSHOT_BUNDLE_KEY: {"probe_id": probe_id}}))` (best-effort with bounded timeout; degrades cleanly when `set_internal_state` is absent).
  - Inside the SGLang `Scheduler` subprocess, only primary rank 0 (`tp_rank == 0 and dp_rank == 0 and pp_rank == 0`) executes the handler; non-zero ranks return `{}` immediately.
  - **Path-traversal invariant**: Rank 0 validates `probe_id` via `uuid.UUID(probe_id)`, resolves `target_dir = Path(os.environ.get(ENV_PROBE_SHM_DIR, DEFAULT_PROBE_SHM_DIR)).resolve() / str(parsed_uuid)`, verifies with `os.lstat` that `target_dir` is a non-symlink directory owned by `os.getuid()` with mode `0o700`, and atomically writes `rank0_worker_snapshot.json` (`{"raw_model_metadata": ..., "fx_graphs": ...}`) respecting `max_shm_bytes`.
  - `collect_probe()` merges GPU-side `raw_model_metadata` (`live_modules`, `model_class`, `model_config`, `hf_config`) and `fx_graphs` into `raw_probe` before purging `output_dir`.

#### 2. Real `torch.compile` FX Graph Snapshot Export (`fx_observer.py`, `vllm/utility.py`, `sglang/hooks.py`)
- New pure-stdlib-at-import module `engine-sentinel/python/gpustack_engine_sentinel/fx_observer.py`:
  - Installed lazily by `patch_vllm_gpu_model_runner_module` and `patch_sglang_model_runner_module` (`kernel_loader.py`) in GPU worker processes when `GPUSTACK_ENGINE_SENTINEL_ENABLE=1`.
  - Primary path: passively wraps `torch._inductor.compile_fx.compile_fx` (and custom callable `torch.compile` backends) to serialize `gm.graph.nodes` into pure-JSON dicts before delegating untouched to the original compiler.
  - Fallback path: when the compile-time buffer is empty at probe collection, `collect_fx_graph_snapshots(model=model)` walks `model.named_modules()` once on rank 0 for `isinstance(mod, torch.fx.GraphModule)`.
  - Hard invariants:
    - Never mutates `gm`, `gm.graph`, or `example_inputs`.
    - Never retains references to `gm`, `Node`, `FakeTensor`, or tensor storage after serialization.
    - All observer logic runs inside defensive exception handling so observer failures never break model compilation or serving.
  - Deduplicates graphs by `graph_hash16` (first 16 lowercase hex chars of SHA-256 over canonical `(op, normalized_target, dtype, ndim)` sequence), incrementing `repeat_count` on duplicates.
  - Wire schema for each entry in `raw_probe["fx_graphs"]`:
    ```json
    {
      "graph_id": "fx_0",
      "graph_hash16": "a1b2c3d4e5f60718",
      "source": "inductor_compile_fx",
      "repeat_count": 36,
      "num_nodes": 42,
      "truncated": false,
      "nodes": [
        {
          "name": "rms_norm_1",
          "op": "call_function",
          "target": "torch.ops._C.rms_norm.default",
          "args": [{"node": "hidden_states"}, {"node": "weight"}, 1e-6],
          "kwargs": {},
          "tensor_meta": {"shape": ["s0", 4096], "dtype": "bfloat16", "contiguous": true}
        }
      ]
    }
    ```
  - Allowed `source` values: `"inductor_compile_fx"`, `"torch_compile_backend"`, `"live_graph_module"`.
  - Privacy and security stripping: zero tensor data, zero parameter weights, zero prompt tokens, zero `gm.code` source dumps, zero stack traces, and zero arbitrary `repr()`. `args`/`kwargs` admit only `{"node": "<name>"}` references, primitive scalars (`bool`, `int`, finite `float`, `None`, bounded `str` `<= 128` chars for ops such as `einsum`), normalized `torch.dtype`/`torch.memory_format` strings, and `<= 8`-element primitive lists; all other objects serialize as `"<opaque>"`.
  - Hard caps: `MAX_FX_GRAPHS = 16`, `MAX_FX_NODES_PER_GRAPH = 128`, `MAX_FX_ARGS_PER_NODE = 12`, `MAX_FX_STR_LEN = 128`, `MAX_FX_GRAPHS_BYTES = 128 * 1024` (`128 KiB`).
  - vLLM transport: `_finalize_worker_probe()` in `vllm/utility.py` attaches `"fx_graphs": collect_fx_graph_snapshots(model=model)` into `session.payload` (`raw_probe`), returned only on `probe_collect`.
  - `raw_probe["fx_graphs"]` is an in-process input to `plugin.discover_and_probe(engine_ctx, budget)` and is NOT emitted onto the HTTP `/gpustack/v1/probe` response. `_enforce_payload_budget()` evicts `fx_graphs`, `raw_events`, and `raw_model_metadata` first as defense-in-depth.

#### 3. Hybrid Per-Bucket True Engine Baselines (`ForgeRequest` + `forge-baseline` InitContainer)
- **Kineto Per-Bucket Wire Contract (Additive)**:
  - `pkg/modelforger/schema.go`: add `BucketBaselineLatenciesUs map[string]map[string]float64` (`json:"bucketBaselineLatenciesUs,omitempty"`) to `ForgeRequest`, mapping `localKernelKey -> canonicalBucketKey -> kinetoUsPerCall` (where `canonicalBucketKey` is sorted `axis=value` pairs joined by `,`, such as `"num_tokens=128"`, bounded to `<= 64` buckets per key, finite `>= 0`).
  - `pkg/worker/runtimecontrol/probe.go`: preserve `ProbeWorkload` observed durations and `ProbeWindowMetrics.StageBucketRows`; populate `ForgeRequest.BucketBaselineLatenciesUs` in `launchForgeSandbox` from selected workloads (`observed_duration_us / max(1, call_count)`) and `StageBucketRows` (`StockLatencyUs`).
  - Keep scalar `ForgeRequest.BaselineLatenciesUs` unchanged for backward compatibility.
- **Pre-Runner Clean-Engine `forge-baseline` InitContainer (`pkg/modelforger/sandbox.go` + `forge_baseline.py`)**:
  - New constants in `pkg/modelforger/sandbox.go`:
    - `BaselineContainerName = "forge-baseline"`
    - `BaselineVolumeName = "forge-baseline"` (`emptyDir`, `SizeLimit: 16Mi`)
    - `BaselineMountPath = "/var/run/gpustack/forge/baseline"`
    - `BaselineFileName = "engine-baselines.json"`
    - `BaselineSchemaVersion = "gpustack-forge-baseline/v1"`
    - `EnvForgeBaselineFile = "GPUSTACK_FORGE_BASELINE_FILE"`
    - `EnvForgeBaselineTimeoutSeconds = "GPUSTACK_FORGE_BASELINE_TIMEOUT_SECONDS"`
  - InitContainer sequence in `BuildSandboxPod`:
    - **`Mock` mode**: unchanged (`[forge-runner, forge-verifier]`).
    - **`External` mode (`EnableEnginePlugin == false`)**: unchanged (`[forge-runner, forge-stage-sentinel, forge-verifier]`).
    - **`External` mode (`EnableEnginePlugin == true`)**:
      1. `forge-stage-sentinel` (`operatorImage`, zero GPU)
      2. `stage-engine-plugin` (`runner.Image`, zero GPU)
      3. `forge-baseline` (`spec.EngineImage`, GPU, `python3 -m gpustack_engine_sentinel.forge_baseline`, PSA-`baseline`, `readOnlyRootFilesystem: true`, `Capabilities.Drop: ["ALL"]`)
      4. `forge-runner` (`runner.Image`, GPU, mounts `forge-baseline` **`ReadOnly: true`**, receives `GPUSTACK_FORGE_BASELINE_FILE=/var/run/gpustack/forge/baseline/engine-baselines.json`)
      5. `forge-verifier` (`spec.EngineImage`, GPU, **DOES NOT MOUNT `forge-baseline`**)
  - Strict isolation invariants:
    - `forge-baseline` mounts ONLY `forge-input` (`RO`), `forge-sentinel` (`RO`), `forge-engine-plugin` (`RO`), `forge-baseline` (`RW`), and `tmp` (`RW`). It MUST NOT mount `forge-output`, `forge-verified`, `forge-state`, `forge-previous-state`, or `forge-kb-*`.
    - `forge-baseline` scopes compiler caches to `/tmp/forge-baseline-{triton,inductor,cache}` and deletes them in a `finally` block before exit.
    - `forge-baseline` enforces an internal wall-clock budget `GPUSTACK_FORGE_BASELINE_TIMEOUT_SECONDS = min(60, max(15, activeDeadlineSeconds // 20))`.
    - `forge-baseline` is strictly **fail-open (`exit 0`)**: any per-key failure, missing native op, or timeout is recorded in `engine-baselines.json` with `"status": "degraded"` / `"failed"` and error details, never blocking `forge-runner` and requiring zero changes to `forge_step.py`.
    - `forge-verifier` never reads `engine-baselines.json` and always independently re-measures stock latency during verification.
  - Shared `cold_l2_graph` timing driver: extract the trusted parent timing helper (`_select_parent_timing_policy`, `_allocate_l2_flush_buffer`, `_make_call_timer`) so `forge_baseline.py` and `forge_verifier.py` execute the exact same measurement methodology (`3` warmup + `10` bench x `50` graph reps, or mutable single-rep mode) over every workload bucket in `workloads/*.jsonl` (both live observed buckets and plugin-emitted representative coverage buckets).
  - Exact `gpustack-forge-baseline/v1` output schema (`engine-baselines.json`):
    ```json
    {
      "schemaVersion": "gpustack-forge-baseline/v1",
      "status": "ok",
      "timingMode": "cold_l2_graph",
      "wallClockSeconds": 6.42,
      "entries": [
        {
          "localKernelKey": "vllm/0.34/nvidia/sm_89/rmsnorm/0123456789abcdef",
          "captureId": "cap_rmsnorm_4096",
          "status": "ok",
          "baselineSource": "engine_native",
          "baselineDetail": "vllm._custom_ops.rms_norm",
          "buckets": [
            {
              "bucketKey": "num_tokens=1",
              "axes": {"num_tokens": 1},
              "latencyUs": 1.84,
              "hostBoundRatio": 0.12
            }
          ]
        }
      ]
    }
    ```
  - Runner precedence order: (1) `engine-baselines.json` entry with `status == "ok"` and `baselineSource == "engine_native"` for microbenchmark speedup gating; (2) `TrafficSnapshot.StageBucketRows` and `ForgeRequest.BucketBaselineLatenciesUs` for live `CallsPerStep` Amdahl weights and fallback observed latency; (3) `ForgeRequest.BaselineLatenciesUs` scalar fallback.

#### 4. `ModelProfile` & Step Breakdown (`ProbePayload` -> `ForgeRequest`)
- Emitted optionally by `plugin.discover_and_probe` as `model_profile` (bounded `<= 4 KiB`), validated and sanitized op-agnostically by `probe.py:_finalize_plugin_probe_result`, unmarshaled into `ProbePayload.ModelProfile` (`pkg/worker/runtimecontrol/probe.go`), and copied into `ForgeRequest.ModelProfile` (`pkg/modelforger/schema.go`) in `launchForgeSandbox`.
- Additive JSON / Go schema:
  - `ForgeModelProfile` (`json:"modelProfile,omitempty"` in `ForgeRequest`; `ProbeModelProfile` `json:"model_profile,omitempty"` in `ProbePayload`):
    - `modelClass` (`string`, `<= 128` chars)
    - `isMoE` (`bool`)
    - `activationDtype` (`string`, `<= 32` chars)
    - `numLayers`, `hiddenSize`, `intermediateSize`, `moeIntermediateSize`, `numAttentionHeads`, `numKvHeads`, `headDim`, `numExperts`, `numSharedExperts`, `topK`, `tpSize`, `epSize` (`int`, `>= 0`)
    - `quantization` (`*ForgeModelQuantization`, `omitempty`): `method` (`string`, `<= 64`), `weightDtype` (`string`, `<= 32`), `activationDtype` (`string`, `<= 32`), `activationScheme` (`string`, `<= 32`), `weightBlockSize` (`[]int`, `<= 4` positive ints), `groupSize` (`int`, `>= 0`)
    - `stepBreakdown` (`*ForgeStepBreakdown`, `omitempty`): `denseGemmUs`, `attentionUs`, `moeUs`, `elementwiseUs`, `communicationUs`, `otherUs`, `totalGpuTimeUs` (`float64`, all finite `>= 0`).
- Validation in `ValidateForgeRequest`: reject non-finite or negative floats, negative ints, oversized strings, `len(weightBlockSize) > 4`, or serialized `ModelProfile` exceeding `4096` bytes.
- Updated `512 KiB` eviction priority:
  - **`_enforce_payload_budget()` (`probe.py`)**: (1) `fx_graphs`, `raw_events`, `raw_model_metadata`; (2) tail `definitions` beyond `16` + orphaned workloads/bottlenecks; (3) excess workloads per definition (retaining `>= 1`); (4) `diagnostics.cuda_graph_hotspots`; (5) `window_metrics.stock_spans`, then `stage_bucket_rows`; (6) tail `definitions` / `capture_units` down to `1`; (7) `capabilities`, `window_metrics`, and `model_profile` only as last resort.
  - **`BuildInputConfigMap()` (`pkg/modelforger/sandbox.go`)**: (1) excess `workloads/*.jsonl` lines via `evictNextWorkload` (retaining `>= 1` per definition); (2) `TrafficSnapshot.StockSpans`, then `TrafficSnapshot.StageBucketRows`; (3) `BucketBaselineLatenciesUs` entries not matching retained workloads; (4) retain `ModelProfile` (`<= 4 KiB`), `BaselineLatenciesUs`, and selected `CaptureUnits`.

#### 5. `forge-verifier` Baseline Honesty Gate & Precision-Agnostic GEMM Admission
- **Zero-Signature-Breakage Baseline Attribution (`ForgeEnginePlugin/v1`)**:
  - `plugin.build_stock_callable(capture_unit) -> Callable[..., Any]` keeps its frozen signature.
  - Returned callables attest their baseline provenance via optional attributes:
    - `__gpustack_baseline_source__`: `"engine_native"` or `"pytorch_fallback"`
    - `__gpustack_baseline_detail__`: optional bounded string (`<= 256` chars) naming the bound native op or fallback reason.
  - `fx_subgraph` classification rule:
    - `"engine_native"` holds iff every constituent compute op binds to its real engine custom op (`vllm._custom_ops.*`, `torch.ops.vllm.*`, `sgl_kernel.*`, `flashinfer.*`) **OR**, for Inductor-captured ATen subgraphs (`source == "inductor_compile_fx"`), replays the subgraph `fx.GraphModule` compiled with `torch.compile(..., backend="inductor")`.
    - Any decomposed pure-PyTorch eager surrogate MUST attest `"pytorch_fallback"`.
- **Two-Tier Fail-Closed Gate**:
  - `forge_verifier.py` resolves `baseline_source` from `getattr(ref_fn, "__gpustack_baseline_source__", None)`:
    - `"engine_native"` -> accepted and recorded as `performance.engine_baseline_source = "engine_native"`.
    - `"pytorch_fallback"` -> **rejected unconditionally** before child benchmarking with reason `PYTORCH_FALLBACK_BASELINE_REJECTED: stock baseline for <key> used pytorch_fallback (<detail>); engine_native baseline is required`.
    - `None` (unattributed) -> resolves to `"plugin_stock_replay"`; accepted in offline unit tests unless `GPUSTACK_FORGE_REQUIRE_ENGINE_NATIVE_BASELINE=1` (or `--require-engine-native-baseline`) is set, in which case it is **also rejected** with `PYTORCH_FALLBACK_BASELINE_REJECTED`.
    - Any other value -> rejected fail-closed as invalid `baseline_source`.
  - `BuildSandboxPod` injects `GPUSTACK_FORGE_REQUIRE_ENGINE_NATIVE_BASELINE=1` on both `forge-verifier` and `forge-baseline` in `External` mode when `EnableEnginePlugin` is true.
  - Defense-in-depth in Go: `ValidateEvaluation` (`pkg/modelforger/schema.go`) and `readAndValidateVerificationReport` (`pkg/modelmanager/ingest/ingest.go`) unconditionally reject `engine_baseline_source == "pytorch_fallback"` and any non-empty value outside `{"engine_native", "plugin_stock_replay"}`.
- **Unified 4-Step Fail-Closed Operator Exclusion Rule (Go & Python Parity, Zero Enum Churn)**:
  - Both `pkg/modelkernelkey/op_family.go` (`ClassifyOpWithCapabilities`) and `probe.py` (`is_excluded_operator`) evaluate normalized lowercase names (tokenized on non-`[a-z0-9]`) in strict 4-step order:
    1. **Multi-GPU collectives (unconditional reject)**: `nccl`, `rccl`, `hccl`, `nvshmem`, `rocshmem`, `msccl`, `c10d::`, `dist::`, `all_reduce`, `allreduce`, `all_gather`, `allgather`, `reduce_scatter`, `reducescatter`, `all_to_all`, `alltoall`, `fused_all_reduce`.
    2. **Host-sync and host-transfer ops (unconditional reject)**: `item`, `nonzero`, `aten::item`, `aten::_local_scalar_dense`, `aten::nonzero`, `aten::tolist`, `aten::numpy`, `aten::cpu`, `cudamemcpy`, `hipmemcpy`, `*.synchronize`, `*_synchronize`, `memcpy_d2h`, `memcpy_h2d`, `host_sync`, `cpu_sync`, tokens `d2h`/`h2d`/`dtoh`/`htod`.
    3. **Vendor dense BLAS and standard unscaled dense GEMMs (unconditional reject)**: `cublas`, `hipblas`, `rocblas`, `cutlass::gemm`, `cutlass_gemm`, `aten::mm`/`aten.mm`/`torch.mm`, `aten::addmm`/`aten.addmm`/`torch.addmm`, `aten::bmm`/`aten.bmm`/`torch.bmm`, `aten::baddbmm`/`aten.baddbmm`/`torch.baddbmm`, `aten::matmul`/`aten.matmul`/`torch.matmul`, `aten::linear`/`aten.linear`/`nn.linear`/`torch.nn.functional.linear`, and bare exact names (`gemm`, `sgemm`, `hgemm`, `bgemm`, `igemm`, `dgemm`, `matmul`, `bmm`, `addmm`, `baddbmm`, `mm`, `linear`).
    4. **Generic GEMM/MM tokens with structural grouped or block-scaled qualification**: when tokens contain any of `{"gemm", "sgemm", "hgemm", "bgemm", "igemm", "dgemm", "matmul", "bmm", "addmm", "mm"}` (or substring `"gemm"`/`"matmul"`/`"addmm"`):
       - **Grouped/MoE qualifier** (tokens intersect `{"grouped", "moe", "expert", "experts"}`): **allowed** across all precisions (for example `moe_grouped_gemm`, `vllm::cutlass_fp4_moe_mm`, `sgl_kernel::fp8_blockwise_scaled_grouped_mm`, `mxfp4_grouped_gemm`, `int4_grouped_mm`).
       - **Block-scaled qualifier** (name contains `"block_scaled"`, `"blockwise"`, `"subchannel"`, `"deep_gemm"`, `"deepgemm"`, or tokens intersect `{"mxfp8", "mxfp4", "nvfp4", "fp4"}`): **allowed when `caps.AllowsCaptureUnits()`** (and in Python plugin mode; canonical `fp8_block_scaled_gemm` also remains admitted under `caps.AllowsFP8BlockScaledGEMM()`); excluded as `OpCategoryExcludedBlockScaledGEMM` when capture-unit capability is absent.
       - **Otherwise (unqualified dense GEMM)**: **hard-excluded** as `OpCategoryExcludedDenseGEMM`.
  - Companion plumbing fixes:
    - `pkg/modelforger/schema.go`: pass `effCaps` (with `AllowCaptureUnits: true`) into `modelkernelkey.IsExcludedWithCapabilities` inside `ValidateCaptureUnit` and `validateCaptureUnitNode` instead of calling zero-cap `IsExcluded`.
    - `pkg/worker/controllers/worker/model_deployment_forger_phases.go`: allow `FP8BlockScaledGEMM` in `Active` mode when `allowCaptureUnits` is true and arch coordinates are valid, delegating serving-hook gating to `hookCapabilities`.
    - `pkg/modelkernelkey/local_kernel_key.go`: move `linear_attention_recurrent` `"variant"` allowlist enforcement (`gdn`, `kda`, `mamba2`) into op-family-scoped validation inside `BuildWithCapabilities` and `LocalKernelKey.ValidateWithCapabilities`, keeping `canonicalizeConstants` and `ComputeSignatureHash` 100% op-agnostic to match `probe.py:compute_signature_hash16`.
  - Precision-agnostic keying convention: zero new dtype-specific Go `OpFamily` constants are added; precisions (BF16, FP8, MXFP8, NVFP4, MXFP4, INT4) and scale block sizes travel in `CaptureUnit` tensor specs and `LocalKernelKey` `inputDtypes` / `outputDtypes` / `constants` (`signatureHash16`).

### Cross-Repo Contract Handoff (Route 2 — `forgevo`)

Once `gpustack-operator` ships this spec, the companion `forgevo` repository (`forgevo-plugin` + `forge-runner`) consumes the new contracts with zero further operator changes:

| Surface | `gpustack-operator` Provides | `forgevo` (Route 2) Consumes & Attests |
| --- | --- | --- |
| `raw_probe["raw_model_metadata"]` | `model_class`, PP-correct `num_hidden_layers`, depth-2 `quantization_config` (with `weight_block_size` lists), `live_modules[].weight_dtypes` (params + buffers), and SGLang GPU-side `live_modules`. | `forgevo-plugin` `discover_and_probe` classifies BF16 vs FP8 vs NVFP4/MXFP4 weights and MoE architecture without hardcoded model-family lookups; emits `model_profile` + `stepBreakdown` in probe response. |
| `raw_probe["fx_graphs"]` | Bounded (`<= 16` graphs, `<= 128` nodes, `<= 128 KiB`), structurally deduplicated, privacy-stripped `torch.compile` / `fx.GraphModule` snapshots from vLLM and SGLang rank-0 workers. | `forgevo-plugin` mines real 2–5 node fusion candidates from observed graphs (such as QK-Norm+RoPE+KV Append, RMSNorm+FP8/FP4 Quant, SiluAndMul+Quant) and emits `fx_subgraph` `CaptureUnit`s matching the exact live graph topology and `irHash16`. |
| `ProbePayload.Workloads` & `ForgeRequest.BucketBaselineLatenciesUs` | Accepts observed workloads (`call_count > 0`) plus representative coverage workloads (`call_count == 0`); plumbs `BucketBaselineLatenciesUs` and `StageBucketRows` into `forge-request.json`. | `forgevo-plugin` emits both observed traffic buckets and standard shape-bucket coverage points (`num_tokens` sweep); `forge-runner` uses `StageBucketRows` / `BucketBaselineLatenciesUs` for live Amdahl step weights. |
| `GPUSTACK_FORGE_BASELINE_FILE` (`engine-baselines.json`) | Mounted `ReadOnly: true` at `/var/run/gpustack/forge/baseline/engine-baselines.json` in `forge-runner` with `gpustack-forge-baseline/v1` `cold_l2_graph` latencies per `(localKernelKey, bucketKey)`. | `forge-runner` loads `engine-baselines.json` first for candidate speedup gating (`engine_native` buckets), eliminating the PyTorch Eager (`15–20 us`) vs native engine (`1.6–3.9 us`) illusion during evolution. |
| `ForgeRequest.ModelProfile` | Validated additive `modelProfile` (`isMoE`, `numLayers`, `numExperts`, `topK`, `quantization`, `stepBreakdown`) in `forge-request.json`. | `forge-runner` prioritizes high-Amdahl-share operators, tailors prompt templates for MoE/FP8/FP4 memory layouts, and skips low-leverage targets. |
| `plugin.build_stock_callable(cu)` | `forge-verifier` and `forge-baseline` inspect `__gpustack_baseline_source__` and `__gpustack_baseline_detail__` and reject `"pytorch_fallback"` (and unattributed callables when `GPUSTACK_FORGE_REQUIRE_ENGINE_NATIVE_BASELINE=1`). | `forgevo-plugin` `stock_replay.py` sets `__gpustack_baseline_source__ = "engine_native"` on native engine / Inductor-compiled FX callables and `"pytorch_fallback"` whenever a pure-PyTorch eager fallback is used. |
| Precision-agnostic `CaptureUnit` admission | Go and Python 4-step classifier admits grouped MoE and block-scaled GEMMs (`vllm::cutlass_fp4_moe_mm`, `sgl_kernel::fp8_blockwise_scaled_grouped_mm`, `mxfp4_grouped_gemm`) under `moe_grouped_gemm` / `custom_op` / `fx_subgraph`. | `forgevo-plugin` emits FP8, MXFP8, NVFP4, and MXFP4 `CaptureUnit`s using `inputDtypes`/`outputDtypes`/constants without requesting Go `OpFamily` enum additions. |

### Notes / Constraints / Caveats

- **Runner-Agnostic Naming**: Never embed external runner product names in Go/Python code, env var names, or container names. Keep all names neutral (`forge-baseline`, `GPUSTACK_FORGE_BASELINE_FILE`, `gpustack-forge-baseline/v1`, `__gpustack_baseline_source__`).
- **Pure-Stdlib Import Constraint**: `engine-sentinel/python/pyproject.toml` MUST keep `dependencies = []`; `fx_observer.py` and `forge_baseline.py` MUST import only standard library modules at module import time and import `torch` lazily.
- **Rolling Upgrade Safety**: All additions to `ProbePayload`, `ForgeRequest`, `VerificationEntryReport`, and `ForgeSandbox` are strictly additive (`omitempty` in Go, optional keys in Python). Upgrade `gpustack-operator-model-manager` alongside or before `gpustack-operator-worker` so `ingest` enforces the `engine_baseline_source` rejection check consistently.
- **InitContainer Index Independence**: Existing Go unit tests in `pkg/modelforger/sandbox_test.go` that index `pod.Spec.InitContainers[0]` assuming `forge-runner` is first in `External` mode must switch to name-based lookup (`forge-runner`, `forge-baseline`, `forge-verifier`) when `forge-stage-sentinel`, `stage-engine-plugin`, and `forge-baseline` precede `forge-runner`.
- **DCO Sign-Off & Linting**: Every commit carries `Signed-off-by:` (`git commit -s`). Changes touching Go, Python, and Markdown must pass `make lint`, `make lint python`, and `make lint docs`.

### Boundaries

- **Always:**
  - Keep `forge-baseline` read-only in `forge-runner` and unmounted in `forge-verifier`.
  - Keep `forge-verifier` as the sole independent issuer of `verification-report.json`.
  - Keep `fx_observer.py` strictly non-mutating and zero-reference-retaining.
  - Validate SGLang `/dev/shm` probe snapshot paths via `uuid.UUID`, `os.lstat`, `0o700`, and UID ownership checks.
  - Enforce Go and Python parity on the 4-step exclusion classifier and `ComputeSignatureHash`.
- **Ask first:**
  - Any breaking change to `api/worker/v1` or `api/worker/v1alpha1` CRD Go types.
  - Any change to the 4 `ForgeEnginePlugin/v1` method signatures.
  - Any proposal to make `forge-baseline` fail-closed (aborting the sandbox Pod before `forge-runner` runs).
- **Never:**
  - Put `live_modules` or `fx_graphs` inside SGLang `get_internal_state()` / `/gpustack/v1/runtime_config`.
  - Allow `forge-verifier` to read `engine-baselines.json` or accept `"pytorch_fallback"` baselines.
  - Dump raw tensor values, model weights, prompt tokens, or `gm.code` into `raw_probe["fx_graphs"]`.
  - Add dtype-specific Go `OpFamily` enums (such as `nvfp4_moe_gemm` or `mxfp4_block_scaled_gemm`) to `pkg/modelkernelkey/op_family.go`.

### Risks and Mitigations

- **Compile-time hook incompatibility with future PyTorch/vLLM/SGLang releases** → Wrap `torch._inductor.compile_fx.compile_fx` and `torch.compile` inside isolated `try/except` guards with probe-time `torch.fx.GraphModule` walk fallback; observer errors never fail model loading or compilation.
- **Extra `forge-baseline` GPU initContainer overhead or OOM on huge MoE weights** → `forge-baseline` loads zero checkpoint weights (only imports engine custom-op extensions), uses seeded GPU-native input generation, shares the `spec.EngineImage` already cached on the node for `forge-verifier`, cleans `/tmp/forge-baseline-*` before exit, enforces `<= 60s` internal timeout, and exits `0` fail-open if degraded.
- **`/tmp/triton` cache ABI pollution between `forge-baseline` (engine image) and `forge-runner` (runner image)** → Scope `forge-baseline` caches strictly to `/tmp/forge-baseline-{triton,inductor,cache}` and delete them before container exit.
- **Unattributed mock plugins failing offline unit tests under the honesty gate** → Unconditionally reject explicit `"pytorch_fallback"`, while gating unattributed `"plugin_stock_replay"` behind `GPUSTACK_FORGE_REQUIRE_ENGINE_NATIVE_BASELINE=1` (injected on production External sandboxes by `BuildSandboxPod`).
- **Relaxing GEMM exclusions accidentally admitting dense BLAS GEMMs** → Keep strict 4-step precedence where collectives, host-sync, vendor BLAS (`cublas`/`rocblas`/`hipblas`), and standard unscaled dense ops (`aten::mm`, `addmm`, `bmm`, `matmul`, `linear`, `cutlass::gemm`) are rejected unconditionally before grouped/block-scaled qualifiers are evaluated.

## Design Details

### Commands

```bash
# Python lint, format, and unit tests
make lint python
cd engine-sentinel/python && uv run --with pytest --with pytest-cov pytest -q

# Go unit tests across touched packages
go test ./pkg/modelkernelkey/... ./pkg/modelforger/... ./pkg/modelmanager/ingest/... ./pkg/worker/runtimecontrol/... ./pkg/worker/controllers/worker/...

# Go, shell, and documentation gates
make lint
make lint docs
```

### Project Structure

```text
engine-sentinel/python/gpustack_engine_sentinel/
  protocol.py               # Baseline constants, schema versions, error codes
  probe.py                  # Enriched collect_raw_model_metadata, 4-step exclusions, model_profile passthrough, eviction order
  fx_observer.py            # NEW: pure-stdlib-at-import passive torch.compile / fx.GraphModule observer & privacy serializer
  forge_baseline.py         # NEW: fail-open pre-runner clean-engine cold_l2_graph baseline generator
  forge_verifier.py         # Shared cold_l2_graph timing helper + baselineSource honesty gate (PYTORCH_FALLBACK_BASELINE_REJECTED)
  kernel_loader.py          # Activate fx_observer lazily in vLLM/SGLang GPU model runner lifecycle hooks
  vllm/utility.py           # Attach collect_fx_graph_snapshots(model=model) in _finalize_worker_probe
  sglang/hooks.py           # On-demand rank-0 probe_snapshot /dev/shm sidecar in collect_probe (zero get_internal_state bloat)

pkg/modelkernelkey/
  op_family.go              # Unified 4-step collective / host-sync / dense-BLAS / grouped & block-scaled GEMM classifier
  local_kernel_key.go       # Op-scoped linear_attention_recurrent "variant" validation; op-agnostic ComputeSignatureHash

pkg/modelforger/
  schema.go                 # ForgeRequest.{BucketBaselineLatenciesUs,ModelProfile}, capability-aware ValidateCaptureUnit, baselineSource check in ValidateEvaluation
  sandbox.go                # Pre-runner forge-baseline initContainer, forge-baseline volume (RO in runner, absent in verifier), ConfigMap eviction order

pkg/modelmanager/ingest/
  ingest.go                 # Defense-in-depth rejection of pytorch_fallback and invalid engine_baseline_source in readAndValidateVerificationReport

pkg/worker/runtimecontrol/
  probe.go                  # Additive ProbePayload.ModelProfile (ProbeModelProfile, ProbeModelQuantization, ProbeStepBreakdown)

pkg/worker/controllers/worker/
  model_deployment_forger_phases.go  # Plumb ModelProfile & BucketBaselineLatenciesUs in launchForgeSandbox; plugin-aware Active-mode capability
```

### Code Style

Follow `AGENTS.md`: `snake_case` multi-word Go filenames, table-driven Go tests, pure-stdlib top-level Python imports with `from __future__ import annotations`, Ruff-clean formatting, explicit error handling, and short plain comments without emoji or task IDs.

```go
// BucketBaselineLatenciesUs carries optional per-(localKernelKey, canonicalBucketKey)
// observed engine latencies in microseconds (for example "num_tokens=128" -> 4.2).
BucketBaselineLatenciesUs map[string]map[string]float64 `json:"bucketBaselineLatenciesUs,omitempty"`
// ModelProfile carries optional bounded model architecture and step-time breakdown context.
ModelProfile *ForgeModelProfile `json:"modelProfile,omitempty"`
```

### Implementation Plan

- [x] **Task 1 — Unified 4-step precision-agnostic GEMM admission & Go/Python key parity** (`pkg/modelkernelkey`, `pkg/modelforger/schema.go`, `pkg/worker/controllers/worker/model_deployment_forger_phases.go`, `probe.py`):
  - Implement identical 4-step exclusion precedence in `pkg/modelkernelkey/op_family.go` and `engine-sentinel/python/gpustack_engine_sentinel/probe.py`.
  - Pass capability-aware `OpCapabilities` (`AllowCaptureUnits: true`) into `IsExcludedWithCapabilities` in `ValidateCaptureUnit` and `validateCaptureUnitNode`.
  - Scope `"variant"` allowlist validation in `pkg/modelkernelkey/local_kernel_key.go` strictly to `OpFamilyLinearAttentionRecurrent` and keep `ComputeSignatureHash` op-agnostic (updating the legacy `ComputeSignatureHash(variant=...)` assertion in `local_kernel_key_test.go`).
  - Update `model_deployment_forger_phases.go` so `Active` mode does not hard-block capability-gated block-scaled GEMMs when `allowCaptureUnits` is true.
- [x] **Task 2 — Enriched `raw_model_metadata` & SGLang GPU-side rank-0 snapshot** (`probe.py`, `sglang/hooks.py`):
  - Extend `_extract_primitive_mapping()` to depth-2 dicts and bounded homogeneous primitive lists (`<= 16` items).
  - Add `model_class`, PP-aware `num_hidden_layers`, `_buffers` inspection, and `weight_dtypes` (included in `sig`) to `collect_raw_model_metadata()`.
  - Register `gpustack_engine_sentinel_probe_snapshot` in `sglang/hooks.py` with rank-0 gating and `uuid.UUID`/`lstat`/`0o700`/UID validation, invoked only inside `collect_probe()`.
- [x] **Task 3 — Passive `fx_observer.py` & worker-side `fx_graphs` export** (`fx_observer.py`, `kernel_loader.py`, `vllm/utility.py`, `sglang/hooks.py`, `probe.py`):
  - Implement `fx_observer.py` with compile-time ring buffer, `graph_hash16` structural dedup, strict privacy stripping, hard count/byte caps, and probe-time `torch.fx.GraphModule` fallback walk.
  - Activate lazily from `patch_vllm_gpu_model_runner_module` and `patch_sglang_model_runner_module`.
  - Attach `fx_graphs` in `vllm/utility.py:_finalize_worker_probe` and SGLang `rank0_worker_snapshot.json`; move raw fields (`fx_graphs`, `raw_events`, `raw_model_metadata`) to the front of `_enforce_payload_budget()` eviction.
- [x] **Task 4 — `ModelProfile` & `BucketBaselineLatenciesUs` wire passthrough** (`probe.py`, `pkg/worker/runtimecontrol/probe.go`, `pkg/modelforger/schema.go`, `pkg/modelforger/sandbox.go`, `pkg/worker/controllers/worker/model_deployment_forger_phases.go`):
  - Add bounded `model_profile` sanitization in `probe.py:_finalize_plugin_probe_result`.
  - Add `ProbeModelProfile`, `ForgeModelProfile`, and `ForgeRequest.BucketBaselineLatenciesUs` with strict validation bounds (`<= 4 KiB` profile, finite non-negative floats, `<= 64` buckets/key).
  - Plumb `ModelProfile` and `BucketBaselineLatenciesUs` in `launchForgeSandbox` and update `BuildInputConfigMap` eviction priority.
- [x] **Task 5 — Pre-runner clean-engine `forge-baseline` initContainer & `baselineSource` honesty gate** (`forge_verifier.py`, `forge_baseline.py`, `protocol.py`, `pkg/modelforger/sandbox.go`, `pkg/modelforger/schema.go`, `pkg/modelmanager/ingest/ingest.go`):
  - Extract shared `cold_l2_graph` timing driver from `forge_verifier.py` and implement fail-open `forge_baseline.py` writing `gpustack-forge-baseline/v1` to `GPUSTACK_FORGE_BASELINE_FILE` with `/tmp/forge-baseline-*` cleanup and wall-clock budget.
  - Update `BuildSandboxPod` (`External` + `EnableEnginePlugin`) to sequence `forge-stage-sentinel` -> `stage-engine-plugin` -> `forge-baseline` -> `forge-runner` (`forge-baseline` `RO`) -> `forge-verifier` (`forge-baseline` unmounted), injecting `GPUSTACK_FORGE_REQUIRE_ENGINE_NATIVE_BASELINE=1` on `forge-baseline` and `forge-verifier`.
  - Implement `__gpustack_baseline_source__` honesty gate (`PYTORCH_FALLBACK_BASELINE_REJECTED`) in `forge_verifier.py`, `ValidateEvaluation`, and `ingest.go:readAndValidateVerificationReport`.
  - Update `pkg/modelforger/sandbox_test.go` External-mode container lookups from index `[0]` to name-based assertions.
- [ ] **Task 6 — Documentation alignment & live-hardware E2E qualification**:
  - Updated `docs/modules/model-deployment/forger.md` and `docs/reference/model-deployment-forger-internals.md` to document `fx_graphs`, `ModelProfile`, `forge-baseline` (`engine-baselines.json`), `baselineSource` enforcement, and precision-agnostic GEMM admission.
  - Live-hardware E2E qualification with companion `forgevo` Route 2 updates on real CUDA (`sm_89` vLLM + SGLang, dense BF16 + sparse MoE FP8) and ROCm (`gfx1101` vLLM) hardware is deferred pending companion `forgevo` image build and cluster run (Blocked by: companion `forgevo` Route 2 build and live cluster run).

### Test Plan

- **Python Unit Tests (`engine-sentinel/python/tests/`)**:
  - `test_probe_and_distillation.py`: `collect_raw_model_metadata` (`weight_dtypes`, `_buffers`, depth-2 `quantization_config`, `weight_block_size` lists, `model_class`, PP-scaled `num_hidden_layers`); `model_profile` sanitization and `4 KiB` cap; `_enforce_payload_budget` evicting `fx_graphs`/`raw_events`/`raw_model_metadata` before distilled definitions and `model_profile`; 4-step exclusion parity matrix (admitting `vllm::cutlass_fp4_moe_mm`, `sgl_kernel::fp8_blockwise_scaled_grouped_mm`, `mxfp4_grouped_gemm`; rejecting `nccl_cutlass_fp4_moe_mm`, `cublasLtMatmul`, `aten::mm`, `aten::item`, `custom_mm`).
  - `test_fx_observer.py` (new): passive `compile_fx` and `torch.compile` backend wrapping, non-mutation assertion, weakref garbage-collection check proving zero tensor/GraphModule retention, `graph_hash16` deduplication + `repeat_count`, privacy stripping (zero tensor data/`gm.code`/arbitrary `repr`), hard node/graph/byte caps, and probe-time `torch.fx.GraphModule` walk fallback.
  - `test_sglang_hooks.py`: rank-0 `gpustack_engine_sentinel_probe_snapshot` sidecar write and merge in `collect_probe`, non-zero rank no-op, path-traversal/symlink/UUID rejection, zero bloat in `get_internal_state()`, and graceful degradation when `set_internal_state` is absent.
  - `test_forge_baseline.py` (new): `gpustack-forge-baseline/v1` schema output across multiple buckets, `baselineSource` recording (`engine_native` vs `pytorch_fallback`), wall-clock timeout fail-open (`exit 0` with `status: degraded`), `/tmp/forge-baseline-*` cleanup, and zero crash when plugin or op fails.
  - `test_forge_verifier.py`: unconditional rejection of `__gpustack_baseline_source__ == "pytorch_fallback"` (`PYTORCH_FALLBACK_BASELINE_REJECTED`), `GPUSTACK_FORGE_REQUIRE_ENGINE_NATIVE_BASELINE=1` rejecting unattributed callables while allowing explicit `"engine_native"`, and backward compatibility of unattributed mock plugins when the env var is unset.
- **Go Unit Tests**:
  - `pkg/modelkernelkey`: table-driven tests for 4-step exclusion parity (collectives, host-sync, dense BLAS, grouped MoE across BF16/FP8/MXFP8/NVFP4/MXFP4/INT4, capability-gated vs zero-cap block-scaled GEMMs) and op-agnostic `ComputeSignatureHash` with arbitrary `"variant"` values outside `linear_attention_recurrent`.
  - `pkg/modelforger`: `ValidateCaptureUnit` admitting FP8/NVFP4/MXFP4 grouped/block-scaled `targetOp` and FX nodes while rejecting collectives/dense BLAS; `ValidateForgeRequest` bounds on `ModelProfile` and `BucketBaselineLatenciesUs`; `ValidateEvaluation` rejecting `pytorch_fallback` and unknown `engine_baseline_source`; `BuildInputConfigMap` eviction order; `BuildSandboxPod` asserting External+plugin initContainer order, `forge-baseline` `RO` mount in `forge-runner`, absence of `forge-baseline` mount in `forge-verifier`, `GPUSTACK_FORGE_REQUIRE_ENGINE_NATIVE_BASELINE=1`, and unchanged Mock mode.
  - `pkg/modelmanager/ingest`: `readAndValidateVerificationReport` rejecting `engine_baseline_source == "pytorch_fallback"` and unknown non-empty values while admitting `"engine_native"`, `"plugin_stock_replay"`, and empty (Mock) values.
  - `pkg/worker/runtimecontrol` & `pkg/worker/controllers/worker`: `ProbePayload.ModelProfile` unmarshaling and `launchForgeSandbox` plumbing of `ModelProfile` and `BucketBaselineLatenciesUs`.
- **Real-Hardware E2E Qualification (with Route 2 `forgevo`)**:
  - Dense BF16 on NVIDIA `sm_89` (`vLLM` and `SGLang`) and AMD `gfx1101` (`vLLM`): verify `raw_probe["fx_graphs"]` captures real compiled subgraphs, `forge-baseline` finishes in `< 15s` with `engine_native` latencies per bucket, `forge-verifier` enforces `engine_native` honesty, and promoted kernels achieve positive end-to-end `tps_out` delta under uncontended benchmarking.
  - Sparse MoE FP8 (`Qwen3-30B-A3B-FP8`) on NVIDIA `sm_89`: verify `weight_dtypes`, nested `quantization_config`, `ModelProfile.isMoE`, and precision-agnostic `moe_grouped_gemm` + `fx_subgraph` flow end-to-end with zero OOM and zero false rejections.

## Alternatives

1. **Kineto per-bucket aggregation only (no pre-runner `forge-baseline` initContainer)**:
   - Rejected: live Kineto timings include CUPTI/roctracer overhead and warm-L2 effects that skew `1.6–3.9 us` kernels by `20%–50%` relative to `forge-verifier`'s `cold_l2_graph` gate, and 3–5 step probes frequently miss unobserved token buckets.
2. **Pre-runner `forge-baseline` only (no Kineto per-bucket `BucketBaselineLatenciesUs`)**:
   - Rejected: isolated microbenchmarks lack live serving traffic weights (`CallsPerStep` per bucket) needed for Amdahl multi-bucket objective weighting, and provide no fallback when `forge-baseline` is skipped or partially degraded.
3. **Exporting SGLang GPU `live_modules` and `fx_graphs` through `SchedulerInternalStateController.get_internal_state()`**:
   - Rejected: `/gpustack/v1/runtime_config` and `/gpustack/v1/ready` poll `get_internal_state()` continuously; embedding tens of KiB of module metadata and FX graphs on every poll would degrade control-plane latency and memory.
4. **Adding dtype-specific Go `OpFamily` enums (`nvfp4_moe_gemm`, `mxfp4_block_scaled_gemm`, etc.)**:
   - Rejected: reintroduces endless operator-release coupling for every new quantization format and directly violates `#947`'s op-agnostic and open-dtype architecture.

## Open Questions

None — all five architectural boundaries, trust invariants, and wire contracts are resolved and ready for phased implementation.
