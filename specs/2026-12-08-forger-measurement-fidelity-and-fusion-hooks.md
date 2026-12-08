# Spec: Forger Measurement Fidelity, Engine-Native Baselines, and Serving Fusion Hooks

Status: Shipped
Type: Feature

## Summary

Harden the end-to-end ModelDeploymentForger profiling, verification, and serving-dispatch pipeline in `gpustack-operator` and `engine-sentinel`. This spec resolves two live production bugs (non-GPU CPU trace pollution and hotspot double-counting in `probe.py`, and CUDA-Graph `_GRAPH_REPS` wall-clock skew in `forge_verifier.py`), introduces parent-dictated anti-cheat timing modes (`cold_l2_graph`, `graph`, `eager`) with isolated in-container engine-native baselines and vectorized adversarial correctness checks, adds canonical `fused_add_rmsnorm` and SGLang `activation_quant` hooks with unified multi-family class wrapping and zero-overhead per-instance mismatch bypass, and introduces the variant-discriminated stateful `linear_attention_recurrent` operator family (`gdn`, `kda`, `mamba2`) with chained multi-step state verification.

## Motivation

### Goals

1. **Eliminate probe trace distortion (`probe.py`)**: Filter Chrome trace events by phase (`ph == "X"` or omitted) and GPU execution category (`kernel`, `gpu_kernel`, `hip_kernel`, `gpu_op`, `cuda_graph`, or legacy events omitting `cat`), correlate shapes/dtypes from `cpu_op` -> `cuda_runtime`/`hip_runtime` -> `kernel` events BEFORE discarding `cpu_op` durations, keep `gpu_memcpy`/`gpu_memset` in `total_gpu_us` as `excluded_gpu_us` (never in bottlenecks or hotspots), fix hotspot double-counting, and exclude warmup shapes strictly via explicit warmup tags or `cudaStreamBeginCapture`..`cudaStreamEndCapture` timestamp intervals.
2. **Eliminate verification false negatives, timing spoofing, and fake speedups (`forge_verifier.py`)**:
   - Make timing mode (`cold_l2_graph`, `graph`, `eager`) and `graph_reps` **parent-dictated and mandatory** (never child-chosen), failing closed if the child cannot execute the requested mode; use `graph_reps=1` for `cold_l2_graph` and all mutable/in-place ops, calibrate bounded flush/restore overhead in a separate parent-timed pass, and capture correctness outputs strictly from single-call (`graph_reps=1`) runs.
   - Add empty-graph capture detection (`"graph is empty"` warning + plausibility floor `>= 5%` of non-graph median), storage-overlap-safe output buffer poisoning (never overwriting aliased input tensors), cold-L2 decode flushing (`>= 2x L2`), in-place input restoration with subtracted restore cost, asymmetric amortized `host_bound_ratio` auditing, rotating-pointer (`>= 4` buffers) cache-bust checks, 3x reference self-reproducibility checks, and a vectorized dtype-bounded 10-profile adversarial correctness stress matrix.
   - Probe and benchmark in-container **Engine-Native Baselines** (`vllm._custom_ops`, `sgl_kernel`, `flashinfer`, or `torch.compile(mode="reduce-overhead")`) inside an isolated short-lived subprocess (preventing parent SIGSEGV/OOM and releasing CUDA/Inductor caches before candidate timing), emitting additive snake_case fields on `TracePerformance` (`engine_baseline_latency_ms`, `engine_baseline_speedup_factor`, `engine_baseline_source`, `host_bound_ratio`, `measurement_mode`) and gating promotion on `min(speedup_factor, engine_baseline_speedup_factor) >= minSpeedupRatio` in both Python `forge_verifier` and Go `ValidateEvaluation`.
3. **Eliminate serving mismatch overhead and cover high-value fusion ops (`pkg/modelkernelkey`, `engine-sentinel`)**:
   - Add dedicated canonical `op_family: "fused_add_rmsnorm"` (`(x, residual, weight, eps) -> (out, residual_out)`), decoupled from standalone `rmsnorm` (`(x, weight, eps) -> out`).
   - Refactor `kernel_loader.py` to support unified multi-family wrapping on a single class (`_resolve_op_families_for_class -> tuple[str, ...]`), dispatching `residual is None -> rmsnorm` and `residual is not None -> fused_add_rmsnorm` with `torch.compile(fullgraph=True)` `mutates_args=("residual",)` custom-op schema (`-> Tensor`), fail-closed `_is_gemma_rmsnorm` protection, zero-copy `if residual_out is not residual: residual.copy_(residual_out)`, and signature-aware dynamic introspection (advertising `fused_add_rmsnorm` only on classes accepting `residual`).
   - Hook `sglang.srt.layers.activation` in `engine-sentinel` bootstrap and dynamic runtime introspection (`patch_sglang_activation_module`, keeping `GeluAndMul` isolated from SiLU overrides).
   - Add a Dynamo-safe per-instance dispatch fast path in `kernel_loader.py` that caches permanent incompatibility (e.g., immutable `weight.shape[-1]` mismatch such as QKNorm `head_dim=128` vs `hidden_size=1024`) while preserving `shape_mismatches` counter semantics for compatible instances invoked with mismatched inputs.
4. **Support variant-discriminated stateful linear-attention / SSM kernels (`linear_attention_recurrent`)**:
   - Register canonical `op_family: "linear_attention_recurrent"` with a required canonical allowlisted `variant` enum constant (`"gdn" | "kda" | "mamba2"`) hashed into `SignatureHash16`, per-variant built-in trusted reference callables, per-variant shape/axis extraction and 4D `next_state` `device_aot` output allocation, linear-attention `model_dims` extraction in vLLM/SGLang, and narrowed `"gated"` norm guard (`"gated" in lowered and "norm" in lowered`) so `GatedDeltaNet` classes are discoverable via dynamic introspection.
   - Add chained N-step (`N >= 4`) final-state verification in `forge_verifier.py` (`step[t+1].state_before == step[t].state_after` byte-exact handoff and final-step parity on both `out` and `next_state`).

### Non-Goals

- Changing dense GEMM, cuBLAS/rocBLAS, or collective communication (`all_reduce`, `all_gather`, `all_to_all`) exclusion rules; those remain hard-excluded.
- Adding backward-pass (training) kernel verification or synthesis contracts.
- Hardcoding architecture-specific hookability rules in live engine processes; live serving hook discovery remains governed by dynamic runtime introspection.
- Modifying external kernel-synthesis runner repositories outside `gpustack-operator`; this spec defines the operator, wire contract, verifier, and sentinel side only.
- Shipping proprietary or non-permissively licensed third-party kernel source trees inside `gpustack-operator`.

## Proposal

Upgrade `gpustack-operator` across two coordinated workstreams in one cohesive, backward-compatible spec:

1. **Measurement and Verification Fidelity (Pillar 1)**:
   - Make `probe.py` strictly GPU-execution-aware with `cpu_op -> runtime -> kernel` correlation shape joining, `ph`-aware filtering, hotspot double-count fix, and capture-interval warmup exclusion.
   - Upgrade `forge_verifier.py` and `verifier_families/standard_ops.py` with parent-dictated timing modes (`cold_l2_graph`, `graph`, `eager`), separate overhead calibration, single-call correctness capture, overlap-safe output poisoning, vectorized PyTorch comparators (with `_FakeTensor` fallback), per-workload IPC `.bin` cleanup, dtype-bounded 10-profile adversarial stress checks, 3x reference determinism, isolated engine-native baseline probing, and Go `ValidateEvaluation` enforcement.
2. **High-Value Serving Fusion Hooks & Variant-Discriminated Stateful Linear Attention (Pillar 2)**:
   - Register `fused_add_rmsnorm` and `linear_attention_recurrent` (with allowlisted `variant` constant `"gdn" | "kda" | "mamba2"`) across `pkg/modelkernelkey`, `pkg/modelforger` (including `cmd.go` mock runner), `pkg/modelmanager/ingest`, and `engine-sentinel`.
   - Upgrade `kernel_loader.py` and `__init__.py` with unified multi-family class wrapping (`rmsnorm` + `fused_add_rmsnorm`), Dynamo-safe `mutates_args=("residual",)` custom ops, `sglang.srt.layers.activation`, dynamic linear-attention module targets, narrowed gated-norm filter, and Dynamo-safe per-instance mismatch fast paths.

### User Stories

#### Story 1
As an inference platform operator running SGLang or vLLM under `ModelDeploymentForger`, I want short-window probes to measure only GPU kernel time while preserving correlated `cpu_op` shapes and excluding capture-warmup intervals, so that bottleneck rankings and `gpu_time_share_percent` are accurate.

#### Story 2
As a kernel-forging workflow owner, I want `forge-verifier` to enforce parent-dictated cold-L2 CUDA-Graph timing, anti-cheat checks, adversarial stress inputs, and an isolated in-container engine-native baseline gate, so that fast kernels are never falsely rejected by `_GRAPH_REPS` wall-clock skew and fake speedups over eager PyTorch cannot promote regressions into production.

#### Story 3
As a serving workload owner on vLLM or SGLang, I want `fused_add_rmsnorm` and SGLang `activation_quant` to be cleanly hooked and verified alongside standalone `rmsnorm` with zero-overhead mismatch bypass for QKNorm/non-target layers, so that promoted kernels deliver real end-to-end throughput and TTFT/ITL gains.

#### Story 4
As a model operator deploying hybrid linear-attention models (Qwen3-Next GDN, Kimi Linear KDA, Nemotron Mamba2), I want `ModelDeploymentForger` and `engine-sentinel` to distinguish `gdn`/`kda`/`mamba2` variants cleanly, hook them when supported, and verify chained N-step state propagation, so that stateful kernels can be specialized without silent numerical drift.

### Core Features & Acceptance Criteria

1. **GPU-Only Trace Distillation, Shape Correlation, & Capture-Interval Warmup Filtering (`probe.py`, `pkg/worker/runtimecontrol/probe.go`)**:
   - `_normalize_trace_event` filters Chrome trace `ph` (accepting `"X"` or omitted `ph`; dropping flow/meta/counter `"s"`, `"f"`, `"M"`, `"i"`, `"C"`).
   - GPU execution events are those with `cat` in `{"kernel", "gpu_kernel", "hip_kernel", "gpu_op", "cuda_graph"}` or legacy events omitting `cat`.
   - Before discarding non-GPU durations (`python_function`, `cpu_op`, `user_annotation`, `cuda_runtime`, `hip_runtime`, `cuda_driver`, `ac2g`, `overhead`, `gpu_user_annotation`), `distill_trace_events` builds a correlation map joining `cpu_op` (`args["Input Dims"]`, `args["Input type"]`, `args["External id"]`/`args["correlation"]`) through `cuda_runtime`/`hip_runtime` onto matching GPU `kernel` events so real Kineto traces retain observed tensor shapes without polluting `total_gpu_us` or `cuda_graph_hotspots`. Backward compatibility for synthetic unit-test traces containing only `cat: "cpu_op"` events (zero GPU events in trace) is preserved explicitly or migrated in lockstep tests.
   - `gpu_memcpy` and `gpu_memset` stay accounted in `total_gpu_us` as `excluded_gpu_us` so reported shares are not artificially inflated, while never appearing in `bottlenecks` or `cuda_graph_hotspots`.
   - Fix double-counting in `cuda_graph_hotspots` (`probe.py` when `is_cuda_graph` is true and `eff_input_dims` is empty).
   - Warmup exclusion (`diagnostics.warmup_shapes_excluded` + Go `ProbeDiagnostics.WarmupShapesExcluded`) excludes ONLY events carrying explicit warmup markers (`args.is_warmup` / `is_warmup`) or falling inside `cudaStreamBeginCapture`..`cudaStreamEndCapture` timestamp intervals — never shape-based heuristics that would drop legitimate `num_tokens=1` steady-state decode.
   - Pattern precedence places `fused_add_rmsnorm` patterns (`fused_add_rms_norm`, `fused_add_rmsnorm`, `fusedaddrmsnormkernel`) ahead of both `rmsnorm` (`rms_norm`) and `custom_elementwise_fusion` (`fused_add`).

2. **Parent-Dictated Anti-Cheat Timing, Vectorized Stress Correctness, & Isolated Engine-Native Baseline (`forge_verifier.py`, `verifier_families/standard_ops.py`, `pkg/modelforger/schema.go`)**:
   - **Parent-dictated timing protocol**: The parent explicitly commands the child subprocess with `mode` (`"cold_l2_graph"`, `"graph"`, or `"eager"`) and parent-fixed `graph_reps` (`1` for `"cold_l2_graph"`, `"eager"`, and all mutable/in-place families `fused_add_rmsnorm`, `rope_kv_append`, `linear_attention_recurrent`; fixed `N` e.g. `50` only for pure read-only non-cold-L2 `"graph"` mode). The child MUST NOT choose or inflate `graph_reps`, and MUST fail closed (`GRAPH_CAPTURE_FAILED` / `EMPTY_OR_DEGENERATE_GRAPH`) if it cannot execute the parent-requested graph mode.
   - **Wall-clock reconciliation with overhead calibration**: For `"cold_l2_graph"` and mutable ops, the parent runs a separate `calibrate_overhead` RPC measuring L2-flush + snapshot-restore time (`overhead_ms`) and validates `child_executed_ms = sum(samples) * parent_graph_reps` against `max(0.0, parent_wall_ms - overhead_ms - ipc_allowance_ms)`. Correctness capture (`captured_bench_checks`) ALWAYS runs at `graph_reps=1` so mutable ops never accumulate 100x drift.
   - **Empty-graph guard & overlap-safe output poisoning**: Graph capture intercepts `"graph is empty"` warnings and rejects captured graphs whose median replay is `< 5%` of non-graph device median (`EMPTY_OR_DEGENERATE_GRAPH`). Before correctness and timed replay, only **non-aliased** output buffers (verified by disjoint `(data_ptr, nbytes)` range against every input tensor) are poisoned with finite non-zero/NaN sentinel patterns and verified non-poisoned afterward.
   - **Cold-L2 & in-place restore**: Allocate one reusable L2-flush scratch buffer per device sized to `min(max(2 * l2_cache_bytes, 64 MiB), 256 MiB)` (flushed outside CUDA/HIP event pairs). Mutable ops restore inputs from clean snapshots before each timed iteration and subtract measured restore time (clamped `>= 0`).
   - **Asymmetric amortized `host_bound_ratio` & rotating pointers**: Compute `host_bound_ratio` from amortized replay host enqueue time vs device median (`>= 0.5`). Re-anchor host-bound references on CUDA/HIP Graph replay; report candidate `host_bound_ratio` in `TracePerformance` and fail closed only when graph capture fails and eager host overhead degrades candidate latency. Run a rotating-input-pointer check (`>= 4` distinct input buffer addresses) to catch pointer-keyed JIT recompilation explosions.
   - **Vectorized 10-profile adversarial stress matrix & 3x reference determinism**: Vectorize `compare_family_outputs` using `torch` tensor ops for real `torch.Tensor` inputs (keeping pure-Python fallback only for `_FakeTensor`), and unlink per-workload IPC `.bin` files immediately after each workload verifies. Execute deterministic stress profiles (`base`, `repeat`, `seed1`, `seed2`, `amp_4x`, `tiny_1_16x`, `spikes`, `zero_block`, `const_rows`, `int_edges`) with dtype-bounded amplitudes (preventing `float16` / `float8_e4m3fn` `x.pow(2)` overflow). Apply ULP calibration floor ONLY when caller left default tolerances (never silently relaxing explicit tighter `atol`/`rtol`). Run 3x reference self-reproducibility check failing closed on non-deterministic references.
   - **Isolated Engine-Native Baseline & Go Schema Gate**: Pass `engine` through `_default_live_gpu_executor` -> `_evaluate_entry_with_isolated_candidate` -> `driver_payload`. Resolve and benchmark in-container native engine operators (`vllm._custom_ops`, `sgl_kernel`, `flashinfer`, or `torch.compile(mode="reduce-overhead")`) in an isolated short-lived subprocess before candidate spawn so crashes/OOM fall back cleanly to `engine_baseline_source: "unavailable"` and GPU caches/Inductor pools are released prior to candidate timing. Verify parity of the resolved native operator against the PyTorch reference oracle before using it as a timing gate. Emit additive snake_case millisecond fields in `TracePerformance`: `engine_baseline_latency_ms`, `engine_baseline_speedup_factor`, `engine_baseline_source`, `host_bound_ratio`, `measurement_mode`. Enforce `min(speedup_factor, engine_baseline_speedup_factor) >= minSpeedupRatio` in both Python `forge_verifier.py` and Go `ValidateEvaluation` ([`pkg/modelforger/schema.go`](../pkg/modelforger/schema.go)).

3. **First-Class `fused_add_rmsnorm`, SGLang `activation_quant`, Unified Multi-Family Wrapping, & Fast-Path Dispatch (`pkg/modelkernelkey`, `pkg/modelforger`, `engine-sentinel`)**:
   - Register `OpFamilyFusedAddRMSNorm = "fused_add_rmsnorm"` in [`pkg/modelkernelkey/op_family.go`](../pkg/modelkernelkey/op_family.go), `pkg/modelforger/cmd.go` (mock runner emitting valid `tuple2` `(out, residual_out)` kernels), `probe.py`, `verifier_families/standard_ops.py`, `kernel_loader.py`, and `forge_verifier.py`.
   - Refactor `_resolve_op_family_for_class` -> `_resolve_op_families_for_class(op_cls, explicit_name=...) -> tuple[str, ...]` and `_wrap_class_dispatch_methods` / `_make_forged_method_wrapper` / `_build_core_compiled_dispatcher` so ONE unified wrapper on an `RMSNorm` class dispatches `residual is None -> rmsnorm` and `residual is not None -> fused_add_rmsnorm` (working when either or both families are loaded).
   - Guard `_is_gemma_rmsnorm(instance)` fail-closed on `fused_add_rmsnorm` (preserving zero-centered `(1 + weight)` safety on Gemma2/3, Qwen3.5, and Qwen3-Next).
   - For `torch.compile(fullgraph=True)`, register `fused_add_rmsnorm` custom op with `mutates_args=("residual",)` returning `-> Tensor` (outer dispatcher returns `(out, residual)`), avoiding PyTorch input-output aliasing errors. For eager/device_aot dispatch, support zero-copy in-place `residual` updates (`if residual_out is not residual: residual.copy_(residual_out)`).
   - Dynamic introspection (`discover_runtime_hookable_op_families`) advertises `fused_add_rmsnorm` on an `RMSNorm` class ONLY when its wrappable dispatch method signature accepts a `residual` parameter (keeping `_FakeSGLangRMSNorm.forward_cuda(self, x)` reporting `frozenset({"rmsnorm"})`).
   - Add `sglang.srt.layers.activation` (`patch_sglang_activation_module`, `op_families=("activation_quant",)`) to [`engine-sentinel/python/gpustack_engine_sentinel/__init__.py`](../engine-sentinel/python/gpustack_engine_sentinel/__init__.py) and `kernel_loader.py::_ENGINE_HOOK_MODULE_SPECS`, while guarding `GeluAndMul` from binding SiLU-only `activation_quant` overrides.
   - Per-instance dispatch fast path: cache permanent instance ineligibility ONLY when immutable `instance.weight` shape is incompatible (`id(weight)` unchanged) keyed by `(manifest_digest, has_residual, weight_last_dim)`, NEVER write instance attributes while `_is_torch_compiling()` is True, and keep `shape_mismatches` counter increments accurate when a compatible layer instance receives an unexpected `x.shape[-1]`.

4. **Variant-Discriminated `linear_attention_recurrent` & Chained N-Step State Verification**:
   - Register `OpFamilyLinearAttentionRecurrent = "linear_attention_recurrent"` in [`pkg/modelkernelkey/op_family.go`](../pkg/modelkernelkey/op_family.go), `pkg/modelforger/cmd.go`, `probe.py`, `verifier_families/standard_ops.py`, `kernel_loader.py`, and `forge_verifier.py`.
   - Extend `_sanitize_constants` (`probe.py`) and `canonicalizeConstants` (`pkg/modelkernelkey/local_kernel_key.go`) to accept allowlisted enum string constant `variant` in `{"gdn", "kda", "mamba2"}` (required for `linear_attention_recurrent`, hashed into `SignatureHash16` so variants never collide).
   - Provide distinct built-in trusted reference callables in `_OP_REFERENCES_BY_VARIANT` (`("linear_attention_recurrent", "gdn"|"kda"|"mamba2")`), per-variant shape/axis extraction (`const_axes` including `num_heads_local`, `head_dim`, `state_dim`), and explicit 4D `next_state` allocation in `_allocate_device_aot_output` (`kernel_loader.py`).
   - Extract linear-attention model dims (`linear_num_value_heads`, `linear_key_head_dim`, `linear_value_head_dim`, `ssm_state_size`) in `sglang/hooks.py` and `vllm/utility.py`.
   - Narrow `kernel_loader.py` gated-norm exclusion from `if "gated" in lowered:` to `if "gated" in lowered and "norm" in lowered:` so `GatedDeltaNet` / `GatedDeltaRule` classes are not blocked, and add lazy linear-attention module hook targets (vLLM & SGLang GDN/KDA/Mamba2 modules) to `__init__.py::_HOOK_TARGETS` and `kernel_loader.py::_ENGINE_HOOK_MODULE_SPECS` (keeping `test_engine_hook_module_specs_match_m1_bootstrap_targets` 1:1 green; dynamic introspection reports `no-production-hook` when an image lacks wrappable classes).
   - Implement chained N-step (`N >= 4`) state verification in `forge_verifier.py`, verifying byte-exact state handoff `step[t+1].state_before == step[t].state_after` and final-step numerical parity on both `out` and `next_state`.

### Notes / Constraints / Caveats

- **Wire Compatibility & Rolling Upgrades**: All additions to `verification-report.json` (`gpustack-forge-verification/v1`), `dispatch-manifest.json`, and `flashinfer-trace/v1` are strictly additive (`omitempty` in Go, optional keys in Python). During rolling cluster upgrades, upgrade the `gpustack-operator-model-manager` DaemonSet BEFORE `gpustack-operator-worker` and `engine-sentinel` so ingest (`pkg/modelmanager/ingest/ingest.go`) recognizes the new `fused_add_rmsnorm` and `linear_attention_recurrent` canonical op families prior to receiving artifacts using them.
- **No Heavy Top-Level Imports**: `engine-sentinel` top-level imports remain pure Python standard library; `torch`, `triton`, `flashinfer`, `sgl_kernel`, and `vllm` are imported lazily inside worker/executor functions only.
- **SGLang Multiprocess Boundary**: SGLang HTTP frontend processes must remain `torch`-free; worker-relayed `runtime_hookable_op_families` over `get_internal_state` covers `sglang.srt.layers.activation` and linear-attention modules automatically.
- **Repo Hygiene**: Maintain strict naming boundaries in `gpustack-operator` (no external runner brand strings, no private host IPs, no consumer GPU names, no local-only scratch links inside committed files).
- **Anti-Over-Blocking Policy**: Keep every new check calibrated to avoid false positives:
  - Engine-native baseline unavailability, unsupported op/dtype, or native-probe failure MUST fall back cleanly to the PyTorch reference oracle (`engine_baseline_source: "unavailable"`) and NEVER reject a valid candidate solely because no native baseline was resolved.
  - `host_bound_ratio` is purely diagnostic on successful CUDA/HIP Graph captures; it NEVER rejects microsecond kernels under graph replay, and only gates when graph capture failed AND eager host overhead caused regression.
  - The 10-profile stress matrix MUST clamp amplitudes safely to each dtype's representable/non-overflow range (e.g. `float16`, `bfloat16`, `fp8`) so valid kernels never fail due to synthetic overflow in the reference or candidate.
  - `probe.py` warmup exclusion MUST NEVER drop legitimate steady-state decode batches (including `num_tokens=1`) or unrecognized GPU execution categories.
  - Dynamic introspection MUST remain permissive for any newly added engine module exposing a wrappable class and narrow exclusions strictly to mathematically incompatible subclasses (such as zero-centered `(1 + weight)` norms on `fused_add_rmsnorm` and `GeluAndMul` on SiLU-only overrides).
- **Test Environment**: Local macOS Go `1.27+` (`go test`, `go vet`) + `engine-sentinel/python/.venv/bin/pytest` + `ruff check/format` for unit and integration tests; live CUDA/ROCm GPU verification runs on Kubernetes GPU nodes after PR merge/image build.

### Boundaries

- **Always:**
  - Keep every wire-schema addition backward-compatible and additive (`omitempty` + optional JSON fields).
  - Keep `engine-sentinel` top-level imports stdlib-only and enforce `test_engine_hook_module_specs_match_m1_bootstrap_targets` 1:1 parity between `__init__.py::_HOOK_TARGETS` and `kernel_loader.py::_ENGINE_HOOK_MODULE_SPECS`.
  - Keep every `git commit` signed-off (`git commit -s`) with single-scope conventional commit messages.
  - Pair every bug fix, anti-cheat rule, and new op family with focused Go and Python unit tests (including negative/fail-closed cases).
- **Ask first:**
  - Before making any breaking change to `LocalKernelKey` format, `gpustack-forge-verification/v1` required fields, or CRD `api/worker/v1alpha1` types that require `make generate`.
  - Before adding any new third-party dependency to `engine-sentinel` or Go `go.mod`.
  - Before mutating live cluster workloads outside local unit/integration verification.
- **Never:**
  - Never allow the untrusted candidate child subprocess to pick or report its own `graph_reps` multiplier.
  - Never poison aliased output buffers that overlap input tensor storage.
  - Never write instance attributes on `nn.Module` layers while `_is_torch_compiling()` is True.
  - Never treat eager PyTorch speedup alone as passing when a verified engine-native baseline is faster than the candidate.

### Risks and Mitigations

- **Child subprocess timing spoof via `graph_reps` → Mitigation**: Parent dictates `mode` and `graph_reps`; child fails closed on capture failure; correctness capture always runs at `graph_reps=1`; flush/restore overhead is calibrated separately.
- **Output buffer poisoning corrupting aliased inputs (`residual`, `state`, `q`/`k`) → Mitigation**: Check `(data_ptr, nbytes)` disjointness against all inputs before poisoning any output buffer; add dedicated `aliasOf` poisoning test.
- **Engine-native baseline crash/OOM/ABI mismatch inside verifier → Mitigation**: Run engine-native baseline resolution and benchmarking in an isolated short-lived subprocess and release CUDA/Inductor caches before candidate spawn; fall back cleanly to `engine_baseline_source: "unavailable"` on any import/crash/parity mismatch.
- **300s verifier timeout or `/tmp` exhaustion from 10-profile stress matrix + IPC files → Mitigation**: Vectorize `compare_family_outputs` on `torch.Tensor`, unlink per-workload IPC `.bin` files immediately, cap stress-profile tensor dimensions and run full 10-profile suite on the first 2 workloads + core profiles on remaining workloads, and reuse a single bounded L2-flush scratch buffer (`<= 256 MiB`).
- **Rolling-upgrade rejection of new op families at ingest → Mitigation**: Document upgrade order (`model-manager` DaemonSet before `worker`/`engine-sentinel`) and gate new op families on `OpCapabilities` / dynamic hook discovery.
- **`RMSNorm` dual-family wrapping breaking `GemmaRMSNorm` or `torch.compile(fullgraph=True)` → Mitigation**: Single unified multi-family wrapper per class, fail-closed `_is_gemma_rmsnorm` guard on `fused_add_rmsnorm`, and `mutates_args=("residual",)` `-> Tensor` custom op schema.

## Design Details

### Commands

Execution environment: **local** (developer workstation checkout on branch `feat/forger-fidelity-fusion`; live GPU e2e deferred to Kubernetes GPU nodes post-merge).

- **Go unit tests (forger / key / ingest / worker)**:
  ```sh
  go test ./pkg/modelkernelkey/... ./pkg/modelforger/... ./pkg/modelstore/... ./pkg/modelmanager/ingest/... ./pkg/worker/controllers/worker/...
  ```
- **Go static checks**:
  ```sh
  go vet ./pkg/modelkernelkey/... ./pkg/modelforger/... ./pkg/modelmanager/ingest/... ./pkg/worker/controllers/worker/...
  ```
- **Python lint & formatting (`engine-sentinel`)**:
  ```sh
  ruff check engine-sentinel/python/gpustack_engine_sentinel/ engine-sentinel/python/tests/
  ruff format --check engine-sentinel/python/gpustack_engine_sentinel/ engine-sentinel/python/tests/
  ```
- **Python unit tests (`engine-sentinel`)**:
  ```sh
  PYTHONPATH=engine-sentinel/python engine-sentinel/python/.venv/bin/pytest engine-sentinel/python/tests/
  ```
- **Verify zero accidental CRD/API drift**:
  ```sh
  git diff --stat api/ config/
  ```

### Project Structure

- [`pkg/modelkernelkey/`](../pkg/modelkernelkey/): Canonical `LocalKernelKey` builder/parser, `OpFamily` allowlist (`op_family.go`), and allowlisted string enum constant canonicalization (`local_kernel_key.go`).
- [`pkg/modelforger/`](../pkg/modelforger/): Wire schemas (`schema.go`: `TracePerformance`, `VerificationEntryReport`, `ValidateEvaluation`), mock runner (`cmd.go`), and sandbox spec (`sandbox.go`).
- [`pkg/worker/runtimecontrol/`](../pkg/worker/runtimecontrol/): Probe wire types (`probe.go`: `ProbeDiagnostics.WarmupShapesExcluded`).
- [`pkg/modelmanager/ingest/`](../pkg/modelmanager/ingest/): Node-local verification report validation, checksum audit, and cumulative kernel tree merge (`ingest.go`, `merge.go`).
- [`pkg/worker/controllers/worker/`](../pkg/worker/controllers/worker/): `ModelDeploymentForger` controller phases, bottleneck selection, and promotion/SLO gates.
- [`engine-sentinel/python/gpustack_engine_sentinel/`](../engine-sentinel/python/gpustack_engine_sentinel/):
  - `__init__.py`: Zero-intrusion lazy import hook targets (`_HOOK_TARGETS`) and post-import dispatchers.
  - `probe.py`: Chrome trace `ph`/GPU-category filtering, `cpu_op -> kernel` shape correlation, capture-interval warmup exclusion, and FlashInfer Trace distillation.
  - `verifier_families/standard_ops.py`: M1 operator-family specs, vectorized PyTorch comparator, dtype-bounded 10-profile stress input generator, and dynamic hook capability lookup.
  - `forge_verifier.py`: Isolated subprocess verifier, parent-dictated timing modes (`cold_l2_graph`, `graph`, `eager`), overhead calibration, overlap-safe output poisoning, isolated engine-native baseline resolver, rotating-pointer checks, 3x reference determinism, and chained N-step state verification.
  - `kernel_loader.py`: Unified multi-family class wrapping (`_resolve_op_families_for_class`), `fused_add_rmsnorm` + `linear_attention_recurrent` adapters and `device_aot` 4D `next_state` allocation, `sglang.srt.layers.activation`, narrowed gated-norm filter, dynamic hook introspection, and Dynamo-safe per-instance fast-path cache.
  - `sglang/hooks.py` & `vllm/utility.py`: Linear-attention `model_dims` extraction and worker-to-frontend state relay.
- [`engine-sentinel/python/tests/`](../engine-sentinel/python/tests/): Focused unit and hardening tests (`test_forger_hardening.py`, `test_forge_verifier.py`, `test_forge_verifier_standard_ops.py`, `test_probe_and_distillation.py`, `test_engine_probes_and_kernel_loader.py`, `test_dispatch_stats.py`, `test_moe_gemm.py`).

### Code Style

Follow existing Go (`pkg/modelkernelkey`, `pkg/modelforger`) and Python (`engine-sentinel`: `from __future__ import annotations`, strict typing, Ruff-clean, stdlib-only top-level imports) conventions. Representative pattern from [`engine-sentinel/python/gpustack_engine_sentinel/verifier_families/standard_ops.py`](../engine-sentinel/python/gpustack_engine_sentinel/verifier_families/standard_ops.py):

```python
@dataclass(frozen=True)
class FamilyVerificationSpec:
    """Verification rules for one single-GPU operator family."""

    op_family: str
    return_container: str = "any"  # "tensor" | "tuple2" | "any"
    min_matched_ratio: float = 1.0
    min_cosine_similarity: float | None = None
    tie_aware_topk: bool = False
    sampling_distribution_check: bool = False
    default_hook_status: str = HOOK_STATUS_SERVING_HOOKED
```

### Implementation Plan

- [x] **T1 · Canonical OpFamilies (`fused_add_rmsnorm`, `linear_attention_recurrent` + `variant`), Wire Schema, & Mock Runner (Go)**
      Blocked by: None
      Owns: `pkg/modelkernelkey/**`, `pkg/modelforger/**`, `pkg/worker/runtimecontrol/probe.go`
      Gate: review
      Acceptance: `OpFamilyFusedAddRMSNorm` and `OpFamilyLinearAttentionRecurrent` are registered in `pkg/modelkernelkey`; `canonicalizeConstants` accepts allowlisted enum constant `variant` (`"gdn"|"kda"|"mamba2"`) and hashes it into `SignatureHash16`; `TracePerformance` carries additive `engine_baseline_latency_ms`, `engine_baseline_speedup_factor`, `engine_baseline_source`, `host_bound_ratio`, `measurement_mode` fields and `ValidateEvaluation` enforces `engine_baseline_speedup_factor >= thresholds.MinSpeedupRatio` when present; `ProbeDiagnostics` adds `WarmupShapesExcluded`; `cmd.go` mock runner emits valid `tuple2` kernels for both new families; existing golden v1/v2 fixtures pass untouched.
      Verify: `go test ./pkg/modelkernelkey/... ./pkg/modelforger/... ./pkg/worker/runtimecontrol/... ./pkg/modelmanager/ingest/... ./pkg/worker/controllers/worker/... && go vet ./pkg/modelkernelkey/... ./pkg/modelforger/... ./pkg/worker/runtimecontrol/...`

- [x] **T2 · GPU-Only Trace Distillation, Shape Correlation, Capture-Interval Warmup Exclusion, & New Op Classification (`probe.py`, `vllm/utility.py`, `sglang/hooks.py`)**
      Blocked by: T1
      Owns: `engine-sentinel/python/gpustack_engine_sentinel/probe.py`, `engine-sentinel/python/gpustack_engine_sentinel/vllm/utility.py`, `engine-sentinel/python/gpustack_engine_sentinel/sglang/hooks.py`, `engine-sentinel/python/tests/test_probe_and_distillation.py`, `engine-sentinel/python/tests/test_moe_gemm.py`
      Acceptance: `_normalize_trace_event` filters `ph` (`"X"` or omitted) and GPU execution categories while correlating `cpu_op` `Input Dims`/`Input type` onto `kernel` events before dropping `cpu_op` durations; `gpu_memcpy`/`gpu_memset` stay in `total_gpu_us` as `excluded_gpu_us`; hotspot double-counting is eliminated; `warmup_shapes_excluded` excludes only explicit warmup markers or `cudaStreamBeginCapture..EndCapture` intervals; `fused_add_rms_norm` classifies as `fused_add_rmsnorm` ahead of `rmsnorm` and `custom_elementwise_fusion`; `gdn`/`kda`/`mamba2` kernels classify as `linear_attention_recurrent` with hashed `variant` constant, per-variant built-in references, and extracted linear-attention `model_dims`; zero `.py(...)` entries ever appear in `cuda_graph_hotspots`.
      Verify: `PYTHONPATH=engine-sentinel/python engine-sentinel/python/.venv/bin/pytest engine-sentinel/python/tests/test_probe_and_distillation.py engine-sentinel/python/tests/test_moe_gemm.py && ruff check engine-sentinel/python/gpustack_engine_sentinel/probe.py engine-sentinel/python/gpustack_engine_sentinel/vllm/utility.py engine-sentinel/python/gpustack_engine_sentinel/sglang/hooks.py`

- [x] **T3 · Vectorized M1 Comparator, Dtype-Bounded 10-Profile Stress Inputs, & New Family Verification Specs (`verifier_families/standard_ops.py`)**
      Blocked by: T1
      Owns: `engine-sentinel/python/gpustack_engine_sentinel/verifier_families/standard_ops.py`, `engine-sentinel/python/tests/test_forge_verifier_standard_ops.py`
      Acceptance: `fused_add_rmsnorm` (`tuple2`) and `linear_attention_recurrent` (`tuple2`) specs are registered in `standard_ops.py`; `compare_family_outputs` uses vectorized `torch` ops for `torch.Tensor` inputs while retaining `_FakeTensor` fallback; deterministic 10-profile adversarial stress input generator bounds amplitudes safely for `float16` and FP8 dtypes without relaxing explicit tighter caller tolerances.
      Verify: `PYTHONPATH=engine-sentinel/python engine-sentinel/python/.venv/bin/pytest engine-sentinel/python/tests/test_forge_verifier_standard_ops.py && ruff check engine-sentinel/python/gpustack_engine_sentinel/verifier_families/standard_ops.py`

- [x] **T4 · Unified Multi-Family Wrapping, `fused_add_rmsnorm`, SGLang `activation_quant`, Linear-Attention Hooks, & Fast-Path Dispatch (`__init__.py`, `kernel_loader.py`)**
      Blocked by: T2, T3
      Owns: `engine-sentinel/python/gpustack_engine_sentinel/__init__.py`, `engine-sentinel/python/gpustack_engine_sentinel/kernel_loader.py`, `engine-sentinel/python/tests/test_engine_probes_and_kernel_loader.py`, `engine-sentinel/python/tests/test_dispatch_stats.py`
      Gate: review
      Acceptance: `_resolve_op_families_for_class` + unified wrapper dispatches `residual is None -> rmsnorm` and `residual is not None -> fused_add_rmsnorm` on the same `RMSNorm` class (including `fused_add_rmsnorm`-only artifacts), registers `mutates_args=("residual",)` `-> Tensor` custom op for `torch.compile(fullgraph=True)`, guards `_is_gemma_rmsnorm` fail-closed, uses zero-copy `if residual_out is not residual: residual.copy_(residual_out)`, and advertises `fused_add_rmsnorm` in dynamic introspection only when signature accepts `residual`; `sglang.srt.layers.activation` is hooked (with `GeluAndMul` isolated from SiLU); `"gated"` norm filter is narrowed so `GatedDeltaNet` is discoverable; `_allocate_device_aot_output` allocates 4D `next_state` for `linear_attention_recurrent`; Dynamo-safe per-instance fast path bypasses immutable-incompatible layers while preserving `shape_mismatches` counter semantics; `test_engine_hook_module_specs_match_m1_bootstrap_targets` stays green.
      Verify: `PYTHONPATH=engine-sentinel/python engine-sentinel/python/.venv/bin/pytest engine-sentinel/python/tests/test_engine_probes_and_kernel_loader.py engine-sentinel/python/tests/test_dispatch_stats.py && ruff check engine-sentinel/python/gpustack_engine_sentinel/__init__.py engine-sentinel/python/gpustack_engine_sentinel/kernel_loader.py`

- [x] **T5 · Parent-Dictated Timing Fidelity, Anti-Cheat Guards, Isolated Engine-Native Baseline, & Chained N-Step State Verification (`forge_verifier.py`)**
      Blocked by: T2, T3, T4
      Owns: `engine-sentinel/python/gpustack_engine_sentinel/forge_verifier.py`, `engine-sentinel/python/tests/test_forge_verifier.py`, `engine-sentinel/python/tests/test_forger_hardening.py`
      Gate: review
      Acceptance: Parent dictates mandatory timing `mode` (`cold_l2_graph`, `graph`, `eager`) and `graph_reps` (`1` for `cold_l2_graph`, `eager`, and mutable ops); child fails closed on capture failure; overhead calibration reconciles L2-flush + restore against `parent_wall_ms`; single-call (`graph_reps=1`) correctness capture avoids 100x mutable drift; empty-graph guard (`"graph is empty"` + `< 5%` floor) rejects degenerate graphs; output poisoning skips aliased inputs via storage-overlap check; rotating-pointer check (`>= 4` buffers), 3x reference determinism, vectorized 10-profile stress matrix, per-workload IPC `.bin` cleanup, and chained N-step (`N >= 4`) state verification pass; isolated short-lived subprocess resolves and benchmarks engine-native baselines, emitting additive `TracePerformance` fields and gating on `min(speedup_factor, engine_baseline_speedup_factor) >= minSpeedupRatio` with graceful fallback to `engine_baseline_source: "unavailable"` on crash/mismatch.
      Verify: `PYTHONPATH=engine-sentinel/python engine-sentinel/python/.venv/bin/pytest engine-sentinel/python/tests/test_forge_verifier.py engine-sentinel/python/tests/test_forger_hardening.py && ruff check engine-sentinel/python/gpustack_engine_sentinel/forge_verifier.py`

- [x] **T6 · Full Cross-Package Regression, Format/Lint, & Repo Hygiene Verification**
      Blocked by: T1, T2, T3, T4, T5
      Owns: `specs/2026-12-08-forger-measurement-fidelity-and-fusion-hooks.md` (status updates only)
      Acceptance: All Go tests (`modelkernelkey`, `modelforger`, `modelstore`, `ingest`, `worker`, `runtimecontrol`), `go vet`, Ruff check/format, and entire `engine-sentinel` pytest suite pass with zero regressions and zero forbidden strings/paths in `git diff`.
      Verify: `go test ./pkg/modelkernelkey/... ./pkg/modelforger/... ./pkg/modelstore/... ./pkg/modelmanager/ingest/... ./pkg/worker/runtimecontrol/... ./pkg/worker/controllers/worker/... && go vet ./pkg/modelkernelkey/... ./pkg/modelforger/... ./pkg/modelmanager/ingest/... ./pkg/worker/runtimecontrol/... ./pkg/worker/controllers/worker/... && ruff check engine-sentinel/python/gpustack_engine_sentinel/ engine-sentinel/python/tests/ && ruff format --check engine-sentinel/python/gpustack_engine_sentinel/ engine-sentinel/python/tests/ && PYTHONPATH=engine-sentinel/python engine-sentinel/python/.venv/bin/pytest engine-sentinel/python/tests/`

### Test Plan

[x] I/we understand the owners of the involved components may require updates to existing tests to make this code solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates
- Update `pkg/modelkernelkey/op_family_test.go` allowlist count assertion (`13 -> 15`) to include `fused_add_rmsnorm` and `linear_attention_recurrent`.
- Update existing `probe.py` test assertions in `engine-sentinel/python/tests/test_probe_and_distillation.py` and `test_engine_probes_and_kernel_loader.py` where `fused_add_rms_norm` previously mapped to `rmsnorm` (now mapped to dedicated `fused_add_rmsnorm`), and preserve or align `test_moe_gemm.py` synthetic `cpu_op`-only trace fixture behavior explicitly.

#### Unit tests
- `pkg/modelkernelkey`: `2026-12-08` - `>= 90%` (validating `fused_add_rmsnorm`, `linear_attention_recurrent`, allowlisted `variant` enum hashing & collision isolation, exclusion rules)
- `pkg/modelforger`: `2026-12-08` - `>= 85%` (validating additive `TracePerformance` engine-baseline fields, `ValidateEvaluation` enforcing `engine_baseline_speedup_factor >= minSpeedupRatio`, golden v1/v2 backward compatibility, `cmd.go` mock runner `tuple2` generation)
- `pkg/worker/runtimecontrol`: `2026-12-08` - `>= 85%` (validating `ProbeDiagnostics.WarmupShapesExcluded` JSON round-trip)
- `engine-sentinel/python/gpustack_engine_sentinel`: `2026-12-08` - `>= 90%` across modified modules, covering all 10 adversarial scenarios:
  1. Anti-cheat `graph_reps` spoof rejection (malicious child failing graph capture or reporting fake `graph_reps`/`samples`).
  2. Cold-L2 + in-place restore parity & parent wall-clock overhead calibration on fast (~2 us) `fused_add_rmsnorm` and `rope_kv_append`, plus `EMPTY_OR_DEGENERATE_GRAPH` rejection.
  3. Aliased-output poisoning safety (`aliasOf: 1` for `fused_add_rmsnorm`, `aliasOf: 3` for `linear_attention_recurrent`): non-aliased `out` poisoned and verified, aliased inputs untouched before replay.
  4. Engine-native baseline gate & crash isolation (3x over eager PyTorch but 0.9x vs engine-native -> `FAILED` in both Python and Go; native import/SIGSEGV/mismatch -> fallback `engine_baseline_source: "unavailable"`).
  5. Chained N-step (`N >= 4`) state-truncation defeat (`step[t+1].state_before == step[t].state_after` byte-exact handoff + final parity; zero key collision across `gdn`/`kda`/`mamba2`).
  6. Real Kineto Chrome trace distillation (10,000+ `python_function`/`cpu_op`/`cuda_runtime`/`ac2g`/`ph:"s"/"f"` + CUDA `kernel` / ROCm `gpu_op`/`hip_kernel` + `cuda_graph` legacy fixture -> zero `.py(...)` hotspots, no double-counting, `cpu_op` shape correlation, `fused_add_rms_norm -> fused_add_rmsnorm`, capture-interval warmup exclusion preserving steady-state `num_tokens=1`).
  7. `RMSNorm` dual-family + `torch.compile(fullgraph=True)` + Gemma/Qwen3-Next guard + Dynamo-safe fast-path cache (`residual=None` vs `residual!=None`, `fused_add_rmsnorm`-only artifact, `mutates_args=("residual",)` zero graph breaks, QKNorm `head_dim=128` fast-path vs `RMSNorm(64)` called with `x128` mismatch accounting).
  8. SGLang `activation_quant` + linear-attention introspection & multiprocess boundary (`test_engine_hook_module_specs_match_m1_bootstrap_targets` green, `GatedDeltaNet` discoverable, `_FakeSGLangRMSNorm` without `residual` does not advertise `fused_add_rmsnorm`, `GeluAndMul` isolated from SiLU, SGLang HTTP frontend stays `torch`-free).
  9. Vectorized stress-matrix budget & FP16/FP8 bounds (`2048x4096` + `float16`/`float8_e4m3fn` `spikes` without `x.pow(2)` overflow, never silently relaxing explicit tighter `atol=1e-5`).
  10. Go schema, mock runner, & ingest compatibility tests (golden fixtures + `ValidateVerificationReport` + `cmd.go` mock `tuple2`).

#### Integration tests
- Subprocess-isolated `forge_verifier` end-to-end tests exercising parent-child RPC framing (`calibrate_overhead`, `bench`, `save_captured`), isolated engine-native baseline subprocess crash fallback, and Go `pkg/modelmanager/ingest` verification-report admission with additive `TracePerformance` fields.

#### e2e tests
- Deferred to post-merge live Kubernetes GPU verification (CUDA vLLM + SGLang and ROCm vLLM) coordinated with the companion external sandbox runner once `gpustack-operator` merges and publishes updated operator/sentinel images: verify real SGLang & vLLM probe GPU-share accuracy, zero `_GRAPH_REPS` false rejections, real engine-native baseline gating, and Stock vs Forged A/B throughput/TTFT/ITL improvement on `fused_add_rmsnorm`.

## Alternatives

1. **Allow child subprocess to report `graph_reps` dynamically**:
   - *Rejected after adversarial review*: Opens a 100x+ timing-spoofing vector for untrusted `python_source` candidates and conflicts with cold-L2 flushing and in-place restore. Parent-dictated mandatory modes eliminate the spoof vector cleanly.
2. **Collapse GDN, KDA, and Mamba2 into a single un-discriminated `linear_attention_recurrent` family**:
   - *Rejected after adversarial review*: Incompatible tensor ABIs and math break trusted reference resolution and cause `LocalKernelKey` collisions. Requiring an allowlisted hashed `variant` enum constant (`"gdn" | "kda" | "mamba2"`) preserves a single canonical `OpFamily` while guaranteeing collision-free keys and exact per-variant references.
3. **Overload `rmsnorm` with optional `residual` instead of adding `fused_add_rmsnorm`**:
   - *Rejected*: Mixes 1-tensor and 2-tensor return ABIs and causes key collisions between standalone norms and residual-fused layer norms.
4. **Run engine-native baseline directly inside the trusted parent process**:
   - *Rejected after adversarial review*: Exposes the verifier parent to C++ SIGSEGV/OOM and leaves Inductor/CUDA allocator caches warm before candidate timing. Isolating native baseline probing into a short-lived subprocess protects parent stability and timing cleanliness.

## Open Questions

None. All 12 adversarial design review findings (3 CRITICAL, 4 HIGH, 4 MEDIUM, 1 LOW) have been reconciled into the specification, Implementation Plan, and Test Plan above.
