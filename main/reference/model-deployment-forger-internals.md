# Model Deployment Forger Internals

Evidence: contract. Exact contracts for `LocalKernelKey`, FlashInfer Trace schemas,
`ForgeSandbox` Pod rendering, `gpustack-engine-sentinel` `/gpustack/v1/probe` and kernel loading,
`/ingest/v1/trees` security, runner exit codes, campaign state ingest ordering, registry export
pipelines, SLO canary gating, store-local CSI isolation, pin union, conditions, and metrics.

## Contents

- [LocalKernelKey contract](#localkernelkey-contract)
- [FlashInfer Trace and manifests](#flashinfer-trace-and-manifests)
- [Runner exit codes](#runner-exit-codes)
- [Sentinel probe and loader](#sentinel-probe-and-loader)
- [Local emptyDir ingestion](#local-emptydir-ingestion)
- [State ingest ordering](#state-ingest-ordering)
- [Registry export pipeline](#registry-export-pipeline)
- [SLO canary and reopen](#slo-canary-and-reopen)
- [Content-class CSI isolation](#content-class-csi-isolation)
- [Kernel source export](#kernel-source-export)
- [Single-writer pin union](#single-writer-pin-union)
- [Bindings and metrics](#bindings-and-metrics)

## LocalKernelKey contract

`pkg/modelkernelkey` identifies single-GPU operator specializations in canonical 6-segment form:

```text
<engine>/<engineVersion>/<manufacturer>/<arch>/<opFamily>/<signatureHash16>
```

### Canonical signature hash

- **`signatureHash16`**: First 16 lowercase hex characters (64 bits) of SHA-256 over compact,
  sorted-key JSON of `{constAxes, constants, inputDtypes, outputDtypes}` with HTML escaping
  disabled.
- **`constAxes` vs dynamic `var` axes**: `FilterConstAxes` hashes only static per-rank
  compile-time dimensions (after *tensor parallelism (TP)* and *expert parallelism (EP)* sharding)
  and strips dynamic runtime axes (`batch`, `batch_size`, `bs`, `context_len`, `kv_len`,
  `max_num_tokens`, `max_seq_len`, `num_decode_tokens`, `num_prefill_tokens`, `num_requests`,
  `num_seqs`, `num_tokens`, `q_len`, `seq_len`, `seq_length`, `sequence_length`, `token_count`,
  `total_tokens`).
- **Segment normalization**: `engine` is lowercase (`vllm`, `sglang`); `engineVersion` strips build
  metadata (`+cu128`, `+rocm6.3`, git/dirty suffixes) and collapses patch/micro/post releases to
  canonical `major.minor` (`0.8.5` and `0.8.6` → `0.8`) while keeping pre-release tags (`0.9rc1`,
  `0.9-rc.1`, `0.9.dev0`, `0.9a1`, `0.9b2`) isolated; `manufacturer` and `arch` match
  `pkg/nodefeature` labels (for example, `nvidia/sm_90a`, `amd/gfx942`, `ascend/910b`).

### Allowed and excluded operators

| Category | Members |
|---|---|
| Unconditional `OpFamily` | `rmsnorm`, `layernorm`, `rope_kv_append`, `activation_quant`, `moe_router_topk`, `moe_permute_unpermute`, `paged_attention`, `ragged_prefill_attention`, `mla_local`, `speculative_verify`, `sampling_logits`, `custom_elementwise_fusion`, `moe_grouped_gemm` |
| Capture-unit `OpFamily` | `custom_op`, `fx_subgraph` (`2..12` nodes; admitted when `AllowCaptureUnits` is set and an active verified `ForgeEnginePlugin/v1` bundle is staged; fails closed otherwise) |
| Capability-gated `OpFamily` | `fp8_block_scaled_gemm` (requires explicit `OpCapabilities` advertisement via `FP8BlockScaledGEMM: true`, `AllowCaptureUnits: true`, or `OpHooks["fp8_block_scaled_gemm"]` in `serving_hooked`/`true`/`enabled`, and valid manufacturer/arch coordinates; fails closed otherwise) |
| Precision-agnostic grouped & block-scaled GEMM | Grouped/MoE targets (`grouped`, `moe`, `expert`, `experts`, such as `vllm::cutlass_fp4_moe_mm`, `sgl_kernel::fp8_blockwise_scaled_grouped_mm`, `mxfp4_grouped_gemm`) and plugin-mode block-scaled targets (`block_scaled`, `blockwise`, `subchannel`, `deep_gemm`, `mxfp8`, `mxfp4`, `nvfp4`, `fp4` when `AllowCaptureUnits` is set) admit under `moe_grouped_gemm` / `custom_op` / `fx_subgraph` with zero dtype-specific Go `OpFamily` enums |
| Excluded collectives | `nccl*`, `rccl*`, `hccl*`, `nvshmem*`, `rocshmem*`, `msccl*`, `c10d::`, `dist::`, `all_reduce`, `all_gather`, `reduce_scatter`, `all_to_all`, `fused_all_reduce*` |
| Excluded block-scaled GEMM | `deep_gemm*`, `fp8_blockwise_gemm`, `mxfp8_gemm`, `nvfp4_gemm`, `fp4_gemm`, `cutlass_block_scaled_gemm`, `block_scaled_gemm` when `AllowCaptureUnits` is false (plus ungated `fp8_block_scaled_gemm`) |
| Excluded dense GEMM | `cublas*`, `hipblas*`, `rocblas*`, `cutlass::gemm`, `cutlass_gemm`, `aten::mm`/`aten.mm`, `aten::addmm`/`aten.addmm`, `aten::bmm`/`aten.bmm`, `aten::matmul`/`aten.matmul`, `aten::linear`/`aten.linear`, `nn.linear`, bare `gemm`/`matmul`/`bmm`/`addmm`/`mm`/`linear`, and unqualified `mm`/`gemm` targets |
| Excluded host-sync | `cudaStreamSynchronize`, `cudaDeviceSynchronize`, `hipStreamSynchronize`, `hipDeviceSynchronize`, `torch.cuda.synchronize`, `aten::item`, `aten::nonzero`, `aten::tolist`, `aten::numpy`, `aten::cpu`, `cudaMemcpy`, `hipMemcpy`, `d2h`/`h2d` transfers |

Go (`ClassifyOpWithCapabilities`) and Python (`probe.py:is_excluded_operator`) share one 4-step
precedence order: collectives → host-sync → vendor dense BLAS and standard unscaled dense ops →
generic GEMM/MM tokens with structural grouped/MoE or plugin-mode block-scaled qualification.
Hybrid symbols such as `alltoall_moe_grouped_gemm` or `cublas_moe_gemm` always fail closed.

## FlashInfer Trace and manifests

`ForgeSandbox` mounts input files read-only at `/var/run/gpustack/forge/input/` (from an
owner-referenced `ConfigMap` capped at `512 KiB`) and stages outputs in `forge-output` at
`/var/run/gpustack/forge/output/`.

### Input and Trace schemas

| File | Schema | Contents |
|---|---|---|
| `forge-request.json` | `gpustack-forge-request/v1` | `engine`, `engineVersion`, `manufacturer`, `architecture`, `targetKernelKeys` (ordered op-agnostic candidate pool), optional `maxKernelsPerGeneration` (`1..16`, active per-generation output cap enforced fail-closed by `forge-verifier`), `baselineLatenciesUs`, optional `bucketBaselineLatenciesUs` (`key -> canonicalBucket -> us`), `perKernelTimeoutSeconds`, `wallTimeBudgetSeconds`, `minSpeedupRatio` (default `1.05`, min `1.01`), `atol` (`1e-2`), `rtol` (`1e-2`), and optional `modelProfile` (`<= 4 KiB`), `captureUnits`, `topology`, `slo`, `trafficSnapshot`, `engineImage`, `previousStateAttestation`, `cumulativeUsage`. |
| `definitions/<op>.json` | `flashinfer-trace/v1` `Definition` | `name`, `op_type`, `local_kernel_key`, `axes` (`const`/`var`), `inputs`, `outputs`, `reference` PyTorch specification. |
| `workloads/<op>.jsonl` | `flashinfer-trace/v1` `Workload` | `uuid`, `definition`, `local_kernel_key`, `axes` (concrete `var` values), `inputs` (synthetic descriptors; never raw prompt tokens), `observed_duration_us`, `call_count`. |
| `capture-units/<id>.json` | `gpustack-forge-capture/v1` `CaptureUnit` | Optional live-captured `custom_op` (`targetOp`, `callSignature`) or `fx_subgraph` (`2..12` `nodes`, `eliminatedIntermediateBytes`, `irHash16`) descriptor projected within the `512 KiB` `ConfigMap` budget. |
| `engine-baselines.json` | `gpustack-forge-baseline/v1` | Written by pre-runner `initContainer: forge-baseline` into `/var/run/gpustack/forge/baseline/` (`16 MiB` `emptyDir`, `RO` in `forge-runner`, unmounted in `forge-verifier`) with per-bucket `cold_l2_graph` latencies and `baselineSource`. |

### Runner budget

The operator halves `spec.sandbox.activeDeadlineSeconds` and gives the runner at most that half.
The other half stays reserved for `forge-verifier` (up to `300` seconds per candidate subprocess),
`forge-hold` (up to `600` seconds), the ingest call (`120` seconds), and Kueue queueing time.

```text
runnerBudget = DeriveRunnerWallTimeBudgetSeconds(deadlineSeconds)
maxByBudget = max(1, runnerBudget / 60)
effectiveMaxKernels = min(len(keys), min(maxKernelsPerGeneration, 16), maxByBudget)
poolCap = min(len(keys), min(16, max(effectiveMaxKernels, 8)))
perKernelTimeoutSeconds = runnerBudget / effectiveMaxKernels   (0 when effectiveMaxKernels == 0)
```

- `keys` are the probe-selected eligible kernel keys sorted by descending GPU time share (op-agnostic).
- `effectiveForgeSchedule` forwards `targetKernelKeys = keys[:poolCap]` (up to 8 by default, or up to 16 when `effectiveMaxKernels > 8`) and sets `maxKernelsPerGeneration = effectiveMaxKernels`.
- `perKernelTimeoutSeconds` divides `runnerBudget` strictly by `effectiveMaxKernels`, so fallback candidates never dilute per-kernel wall-time budgets (`effectiveMaxKernels × perKernelTimeoutSeconds <= runnerBudget`).
- Both Go and Python `forge-verifier` paths enforce fail-closed that `dispatch-manifest.json` emits at most `maxKernelsPerGeneration` entries.
- Keys trimmed beyond `poolCap` emit `ForgeKeysTrimmed`; a verifier overrun ends the generation as `SandboxTimeout`.

### Output manifest and report

`initContainer: forge-runner` writes `solutions/<id>.json` (`Solution`), `kernels/<id>/*`,
`traces/<id>.json` (`Trace`), and `dispatch-manifest.json` (`gpustack-forge-dispatch/v1`):

```json
{
  "schemaVersion": "gpustack-forge-dispatch/v1",
  "compatibility": {
    "engine": "vLLM",
    "engineVersion": "0.8.5",
    "manufacturer": "nvidia",
    "architecture": "sm_90a"
  },
  "entries": [
    {
      "localKernelKey": "vllm/0.8/nvidia/sm_90a/rmsnorm/0123456789abcdef",
      "definition": "rmsnorm_d4096",
      "solutionPath": "solutions/rmsnorm_v1.json",
      "solutionSha256": "sha256:...",
      "libraryPath": "kernels/rmsnorm_v1/kernel.py",
      "librarySha256": "sha256:...",
      "entrypoint": "run",
      "tracePath": "traces/rmsnorm_v1.json",
      "traceSha256": "sha256:...",
      "baselineLatencyUs": 100.0,
      "forgedLatencyUs": 80.0,
      "speedupRatio": 1.25
    }
  ]
}
```

After `forge-runner` exits `0`, `initContainer: forge-verifier` mounts `forge-output` and
`forge-engine-plugin` read-only and writes `forge-verified/verification-report.json`
(`gpustack-forge-verification/v1`, `16 MiB` `emptyDir`).

The verifier asserts `overallStatus: "PASSED"` (`failedCount == 0` and `passedCount > 0`),
`evaluation.status == "PASSED"`, element-wise `allclose` within `atol` and `rtol`
(`allclose_passed: true`), and `speedup_factor >= minSpeedupRatio`. Manifest entries accept an
optional `irHash16` (`^[a-f0-9]{16}$`).

Its degenerate-graph check permits real microsecond device kernels (`graph_median_us >= 1.0 us`)
against Python-host-bound eager baselines (`eager_host_bound_ratio >= 0.8`), while failing closed
on `< 0.25 us` or a `"graph is empty"` warning.

### Sandbox container pipeline

`ForgeSandbox` runs sequential init containers before `forge-hold` (up to six containers in
`External` mode when both `stateOutput.enabled` and `forger-enable-engine-plugin` are `true`, or
three in `Mock` mode):

1. **`initContainer: forge-stage-tools`** (`External` mode when `stateOutput.enabled=true`):
   Copies the static `/usr/bin/gpustack-forge-step` binary (`0755`) into a read-only `16 MiB`
   `forge-tools` `emptyDir` mounted on `forge-runner` and `forge-verifier`.
2. **`initContainer: stage-engine-plugin`** (`External` mode when `forger-enable-engine-plugin` is
   `true`): Zero-GPU PSA-`baseline` container running `sandbox.runner.image` that copies
   `GPUSTACK_FORGE_ENGINE_PLUGIN_SOURCE` (default `/opt/gpustack/engine-plugin`) into a `32 MiB`
   `forge-engine-plugin` `emptyDir` when `forge-engine-plugin.yaml` exists, or exits `0` cleanly.
   Mounted **`readOnly: true`** at `/var/run/gpustack/forge/plugin` in `forge-baseline`,
   `forge-runner`, and `forge-verifier`.
3. **`initContainer: forge-baseline`** (`External` mode, plugin enabled): Mounts
   `forge-engine-plugin` read-only and runs `python3 -m forgevo_verifier baseline` inside
   `spec.EngineImage` to write `engine-baselines.json` (`gpustack-forge-baseline/v1`, `16 MiB`
   `emptyDir`). Caps runtime at `min(180, max(30, activeDeadlineSeconds/10))`, cleans
   `/tmp/forge-baseline-*`, and exits `0` fail-open on partial calibration.
4. **`initContainer: forge-runner`**: Mounts `forge-engine-plugin` read-only and reads
   `forge-request.json`, `definitions/*.json`, `workloads/*.jsonl`, optional
   `capture-units/*.json`, and read-only
   `GPUSTACK_FORGE_BASELINE_FILE=/var/run/gpustack/forge/baseline/engine-baselines.json`, writing
   outputs into `forge-output`.
5. **`initContainer: forge-verifier`**: Mounts `forge-output` and `forge-engine-plugin` read-only
   (never `forge-baseline`), sets `GPUSTACK_FORGE_REQUIRE_ENGINE_NATIVE_BASELINE=1`, and runs
   `python3 -m forgevo_verifier verify` inside `spec.EngineImage`. Audits checksums, measures
   baselines and candidates via `forgevo_measure`, rejects `pytorch_fallback` baselines, enforces
   *`minSpeedupRatio`* and numerical tolerances, and writes `verification-report.json`.
6. **`forge-hold` main container**: Runs `gpustack-operator model-forger hold` so the `Pod` stays
   `Running` after all init containers exit `0` while the seed `Node`'s `model-manager` ingests
   `forge-output` from kubelet's `emptyDir`.

### Sandbox pod contract

`pkg/modelforger.BuildSandboxPod` and `ModelDeploymentForgerWebhook` enforce the PodSpec-style
`spec.sandbox` contract:

| Surface | Fields and bounds | Rendering and isolation |
|---|---|---|
| Pod envelope | `priorityClassName`, `activeDeadlineSeconds` (`60..14400`, default `3600`), `outputSizeLimit` (`64Mi..16Gi`, default `2Gi`), `imagePullSecrets` (`<= 32` DNS-1123 subdomain names, unique) | PSA `baseline`-hardened (`Privileged: false`, `ReadOnlyRootFilesystem: true`, `AllowPrivilegeEscalation: false`, `Capabilities.Drop: ["ALL"]`, `SeccompProfile: RuntimeDefault`; `RunAsUser`/`RunAsNonRoot`/`FSGroup` intentionally unset so stock verifier and GPU/ROCm images use their default `USER`). Bounded writable `/tmp` `emptyDir` (`2Gi`), no Docker socket, and TCP `9095` `metrics` port on `forge-runner`. `imagePullSecrets` merges target `role.imagePullSecrets` before `sandbox.imagePullSecrets` (deduplicated in order). |
| Network isolation | Opt-in `network-isolation-pod-cidrs` `Setting` (`worker.networkIsolationPodCIDRs`) | When set, `NetworkIsolationReconciler` renders `gpustack-forger-sandbox-isolation` in every non-reserved namespace: ingress TCP `9095` from operator namespace only; egress to operator-namespace broker ports (`8080`, `443`, `8443`), `0.0.0.0/0` excluding configured pod CIDRs, and port-scoped DNS (`53/UDP`, `53/TCP`). Pod CIDRs alone do not exclude node IPs, service CIDRs, or `169.254.169.254/32`. |
| `runnerMode` & `runner` | `External` (default; requires `runner != nil` in `Shadow`/`Active`, optional in `ObserveOnly`; `runner.image` `<= 512` chars matching `forger-allowed-runner-image-prefixes`) or `Mock` (rejects non-nil `runner`, running `model-forger mock` and `model-forger verify`); `imagePullPolicy`; `command` & `args` (`<= 64` entries, `<= 4096` bytes each, no NUL `\x00`) | `runner.{imagePullPolicy,command,args,env,envFrom}` applies strictly to `initContainer: forge-runner` and is never exposed to `forge-stage-tools`, `forge-verifier`, or `forge-hold`. `TerminationMessagePolicy: FallbackToLogsOnError` runs on `forge-runner` and `forge-verifier`, parsed via `LastNonEmptyLine`. |
| `executionMode` | `BrokeredIsolatedWorker` (default), `BrokeredTemplateParameterized`, `DevOnly` | Operator derives promotion eligibility from admission policy and realized sandbox `Pod` spec, blocking `Active` promotion on `DevOnly` or `Unverified` sandboxes (`UnverifiedRunnerPromotionBlocked`) regardless of runner output claims. |
| `runner.env` & `runner.envFrom` | `env` (`<= 64` unique valid names `<= 256` chars; mutually exclusive `value` vs `valueFrom.{configMapKeyRef,secretKeyRef}`, no downward API); `envFrom` (`<= 16` entries, one of `configMapRef`/`secretRef`, optional `prefix`) | Case-insensitive `GPUSTACK_FORGE_*` names and `envFrom[].prefix` values are rejected at admission and stripped defensively in `BuildSandboxPod`. Operator always sets `GPUSTACK_FORGE_INPUT_DIR`, `GPUSTACK_FORGE_OUTPUT_DIR`, `GPUSTACK_FORGE_STATE_DIR`, `GPUSTACK_FORGE_PREVIOUS_STATE_DIR`, `GPUSTACK_FORGE_ENGINE_IMAGE`, and `GPUSTACK_FORGE_KB_DIR` in `Env` (empty when unmounted/unset) so they override `EnvFrom`. |
| `stateOutput` & step wrapper | `stateOutput.enabled` (default `false`), `stateOutput.sizeLimit` (`64Mi..1Gi`, default `256Mi`); requires non-empty `runner.command` when `enabled=true` in `External` mode | Mounts `forge-state` writable at `/var/run/gpustack/forge/state` on `forge-runner` only. Adds `forge-step` `emptyDir` (`1Mi`) plus (in `External` mode) a `16Mi` `forge-tools` `emptyDir` carrying the static `gpustack-forge-step` binary mounted read-only on `forge-runner` and `forge-verifier` (`Mock` mode invokes `/usr/bin/gpustack-forge-step` directly from the operator image). `gpustack-forge-step` (`pkg/modelforger/step`) forwards POSIX signals to the child process group (`-pgid`), reaps PID 1 orphans, bounds post-exit pipe draining, writes `0644` `runner-exit-code` and `gpustack-step-v1` `/dev/termination-log`, and exits `0` to kubelet so `forge-hold` stays alive across non-zero exits until state ingest finishes. Note: distroless runner images require `forger-enable-engine-plugin=false` because `stage-engine-plugin` still uses `/bin/sh`. |
| `registryExport` | `registryExport.profile` (DNS-1123 label; optional, no default) | Admission validates syntax only; publishing passes the profile id to `/ingest/v1/trees` and resolves it from the seed node's `NodeModelStore.spec.registryExport`. |
| Host & accelerator `resources` | Positive `cpu`, `ram`, `localStorage` (`ephemeral-storage`); `acceleratorSlicedMemoryPercentage` (`0..100`), `acceleratorSlicedCoresPercentage` (`0..100`, requires `memory > 0`), `acceleratorPartitionedProfile` (`<= 64` chars, mutually exclusive with slicing) | Applied to sequential `initContainer`s `forge-runner` and `forge-verifier` (effective `Pod` request of `1` unit): `Exclusive` whole-card default (`<vendor>/<dev>: 1`), `Partitioned` (`.partitioned: 1` + `.partitioned.<kind>-<profile>: 1`), or `Sliced` (`.sliced: 1` + `.sliced.memory-percentage` + `.sliced.cores-percentage`). |

### Knowledge pack contract

`spec.sandbox.knowledgePacks[]` mounts up to `16` read-only packs into `initContainer: forge-runner`
at `/var/run/gpustack/forge/kb/<name>` and sets `GPUSTACK_FORGE_KB_DIR=/var/run/gpustack/forge/kb`.
Packs never mount on `forge-stage-tools`, `forge-verifier`, or `forge-hold`.

| Source field | Contract | Failure or hold |
|---|---|---|
| `source.artifactRef` | Same-namespace resolved hub `ModelArtifact` (`HuggingFace` or `ModelScope` only), mounted read-only via `model.csi.gpustack.ai`. | Non-hub `ModelArtifact`s fail admission; unresolved or unready node caches hold launch with `Blocked=True` (`KnowledgePackNotReady`). |
| `source.image` | Digest-pinned OCI image (`repo@sha256:<64hex>`) mounted via Kubernetes `ImageVolume`, matching `forger-allowed-knowledge-pack-image-prefixes` when configured. | Clusters or candidate `Node`s below Kubernetes `1.35` / containerd `2.1` fail admission or hold launch with `Blocked=True` (`UnsupportedKnowledgePackSource`). |

Resolved knowledge-pack digests feed the runner fingerprint alongside `spec.sandbox.runner`, so a
pack digest change reopens previously covered `LocalKernelKey` entries.

## Runner exit codes

`model_deployment_forger_phases.go` maps a terminated `forge-runner` to an outcome in
`reconcileSandboxRole`. The guide's [Sandbox runner](../docs/modules/model-deployment/forger/index.md#sandbox-runner)
summarizes operator handling; exact transitions:

| Exit signal | Generation outcome | Condition and recovery |
|---|---|---|
| `0` | Proceeds to `forge-verifier` | At least one kernel emitted and checked by runner. |
| Any non-zero with `/dev/termination-log` prefix `BUDGET_EXHAUSTED` | `Skipped` (`BudgetExhausted`) | Sets `Blocked=True` (`BudgetExhausted`); pauses launches until `spec.sandbox` fingerprint changes. |
| `1` (without `BUDGET_EXHAUSTED`) | `Skipped` (`RunnerNoKernel`) | Finished search with nothing to verify; waits for probe cooldown. |
| `2` (invalid input) or `3` (vendor mismatch) | `RunnerFailed` | Sets `RunnerMisconfigured=True` (`RunnerMisconfigured`); pauses launches until runner fingerprint changes (`RunnerReconfigured`). |
| Any other non-zero exit | `RunnerFailed` | Treated as transient runner fault; retries on ordinary cooldown. |

The runner fingerprint is a 16-hex-character SHA-256 over the effective runner spec (`runnerMode`,
`image`, `executionMode`, `command`, `args`, each `env` name/value/source, `envFrom`, and resolved
`knowledgePacks[]` digests). A `secretKeyRef` contributes its reference name and key, never the
`Secret` value, so token rotation does not trigger unnecessary re-forging.

Storing the fingerprint at the front of the `RunnerMisconfigured` message
(`runner <fingerprint> exited with code ...`, termination reason trimmed to `512` chars) survives
worker restarts without an extra CRD field. Unparseable messages release the hold
(`RunnerReconfigured`). The hold runs at both `reconcileIdleRole` and `launchForgeSandbox`.

## Sentinel probe and loader

### Probe HTTP wire contract

`gpustack-engine-sentinel` serves `/gpustack/v1/probe` (`5 s` worker client timeout per call):

| Method | Purpose | Guardrails and codes |
|---|---|---|
| `POST /gpustack/v1/probe` | Arm a probe (`expected_boot_id`; `steps` in `[3, 5]`, default `4`) | `400 invalid_argument`, `409 boot_id_mismatch`, `409 probe_in_progress`, `409 role_paused`, `429 probe_cooldown` (`GPUSTACK_PROBE_MIN_COOLDOWN_SECONDS`, default `60`), `422 unsupported_engine_version` |
| `GET /gpustack/v1/probe` | Read state and distilled `Definition` + `Workload` JSON (`<= 512 KiB`) | Strips dense/block-scaled GEMM and collectives; zero prompt/tensor values |
| `DELETE /gpustack/v1/probe` | Abort active probe and purge staging directory | Restores rank-0 probe hooks and immediately unlinks `/dev/shm/gpustack-probe/<probe_id>/` |

### Staging and engine hooks

- **`/dev/shm` budget**: Temporary traces stage under `/dev/shm/gpustack-probe/<probe_id>/` with a
  wall-clock cap of `15 s` and byte cap `min(64 MiB, 5% of shmSize)`. All ranks unlink raw traces
  in a `finally` block; only the API-server latch sweeps orphaned directories older than `60 s`.
- **Engine dispatch**: vLLM dispatches rank-0 plugin probe RPCs via
  `collective_rpc(..., unique_reply_rank=0)` (returning `422 unsupported_engine_version` if absent).
  All profiler trace capture, model-metadata extraction, and FX-graph observation run inside the
  `:ro`-mounted `forgevo_plugin` bundle rather than `engine-sentinel`.
- **SGLang runtime control**: SGLang hooks manage live runtime-config updates, readiness, and
  per-rank kernel status reporting via `get_internal_state`, delegating probe and kernel dispatch
  to the `:ro`-mounted plugin bundle.
- **Startup kernel dispatch**: When `GPUSTACK_KERNEL_ARTIFACT_DIR=/var/lib/gpustack/kernels` and
  `GPUSTACK_FORGE_ENGINE_PLUGIN_DIR` are set, `plugin_host.py` lazily delegates `load_model` hooks
  to the verified plugin without mutating `VLLM_PLUGINS` or `argv`. Each rank reports
  `loaded_kernel_keys`, `dispatch_manifest_digest`, and optional `kernel_load_error`
  (`unsupported_kernel_artifact`) on `/gpustack/v1/runtime_config` and `/gpustack/v1/ready`.
- **Compile-cache isolation**: `ModelDeployment` folds `KernelManifestDigest` into
  `ModelDeploymentCompileCacheInput` to isolate compiled-graph leaves (`VLLM_CACHE_ROOT`,
  `SGLANG_CACHE_DIR`, `TORCHINDUCTOR_CACHE_DIR`) while preserving weights and JIT caches under
  `<model-identity>`.

### Engine plugin host

`gpustack-engine-sentinel` (`plugin_host.py`) is an op-agnostic CI slot harness that loads a
runner-provided `ForgeEnginePlugin/v1` bundle from `GPUSTACK_FORGE_ENGINE_PLUGIN_DIR` (default
`/var/run/gpustack/forge/plugin`) using pure Python stdlib only. All operator-family math oracles,
synthetic input generators, and engine-specific layer hooks live inside the staged plugin:

- **Fail-closed bundle audit**: Returns `None` when unset or missing `forge-engine-plugin.yaml`.
  When present, parses JSON or indented YAML, requires `gpustack-forge-engine-plugin/v1` and all
  four methods (`discover_and_probe`, `build_stock_callable`, `generate_inputs`,
  `install_dispatch`), verifies SHA-256 digests (`spec.checksums` / `checksums.sha256`) under
  `python/`, and rejects symlinks, traversal, ELF magic, forbidden extensions, and unlisted files.
- **Probe and control delegation**: `probe.py` and `server.py` delegate `/gpustack/v1/probe`,
  `/gpustack/v1/apply-artifact`, `/gpustack/v1/revert-artifact`, and `/gpustack/v1/diagnostics`
  through `plugin_host.py` to the `:ro`-mounted plugin, returning clean unsupported/no-op responses
  when no plugin is mounted while keeping pause, readiness, drain, and Goodput endpoints active.
- **Verifier delegation**: `forge-baseline` and `forge-verifier` execute `forgevo_verifier` and
  `forgevo_measure` directly from the `:ro`-mounted `forge-engine-plugin` bundle, keeping
  `verification-report.json` (`gpustack-forge-verification/v1`) and `engine-baselines.json`
  (`gpustack-forge-baseline/v1`) schemas intact.
- **Baseline honesty gate**: `forgevo_verifier` and `model-manager` ingest reject
  `pytorch_fallback` baselines (`PYTORCH_FALLBACK_BASELINE_REJECTED`). Production External
  sandboxes set `GPUSTACK_FORGE_REQUIRE_ENGINE_NATIVE_BASELINE=1`, requiring explicit
  `__gpustack_baseline_source__ == "engine_native"`.
- **Serving-Pod dispatch**: `plugin_host.py` (installed lazily via `__init__.py` bootstrap) wraps
  worker `load_model` to delegate `install_dispatch` to the verified plugin and aggregates per-rank
  dispatch counters into `/gpustack/v1/runtime_config`. Bound non-`takeOver` serving `Pod`s stage
  the plugin via `stage-engine-plugin` when `forger-binding` sets `enginePluginImage` and plugin
  staging is on.

## Local emptyDir ingestion

`model-manager` serves `POST /ingest/v1/trees` on its HTTPS secure port (`32444`), accepting
`kind: "kernel"` (default) or `kind: "forgeState"` with strict JSON decoding (`DisallowUnknownFields`):

1. **Projected token and TLS verification**: The worker dials the seed `Node`'s `model-manager`
   `Pod` IP with a projected `ServiceAccount` token (`gpustack-model-ingest` audience, `3600 s`
   TTL) and verifies TLS against `model-manager`'s `ca.crt` and `Service` `ServerName`.
   `model-manager` validates the token via `TokenReview` against
   `system:serviceaccount:<ns>:<--ingest-service-account>`.
2. **Live ownership and split init barrier**: Via `APIReader`, `model-manager` verifies
   `activeSandbox.podUID == req.PodUID`, node identity (`d.NodeID`), controller `ownerReference`
   matching the forger UID, and the kind-specific init barrier. `Kernel` requires both
   `forge-runner` and `forge-verifier` terminated with exit `0`; `ForgeState` requires
   `sandbox.stateOutput.enabled == true` and `forge-runner` terminated with any exit code.
3. **Tree validation**: `model-manager` reads
   `<kubeletDir>/pods/<podUID>/volumes/kubernetes.io~empty-dir/` (`forge-verified` + `forge-output`
   for `Kernel`, `forge-state` for `ForgeState`), walks files via `os.OpenRoot` with
   `O_NOFOLLOW|O_NONBLOCK` and `Nlink == 1`, and enforces caps (`MaxFiles = 1024`, depth `<= 16`,
   path `<= 256`, `Kernel` `<= spec.sandbox.outputSizeLimit`, `ForgeState` `<= stateOutput.sizeLimit`).
4. **Streaming copy and publish**: `model-manager` reserves capacity with `gc.Collector.Reserve`,
   streams files in `64 KiB` chunks into `<root>/partial/` while hashing in one pass, validates
   `dispatch-manifest.json` (`Kernel`) or every member against `snapshot-manifest.json`
   (`ForgeState`), fsyncs `manifest.json` (`0600`), publishes
   `store.Marker{Source: "Forge", Kind: "Kernel" | "ForgeState"}`, and flushes `NodeModelStore.status`.

Published kernel bundles create immutable `ModelKernelArtifact` (`<forger>-<role>-gen-<N>`)
objects backed by `spec.source.nodeStore`, stamped with `forger.gpustack.ai/topology-digest` and
`forger.gpustack.ai/engine-image-digest` alongside `verified-execution-mode` and
`target-deployment`. Only the operator worker can create `nodeStore` artifacts, binary bundles
never use `ConfigMap`s or `Secret`s, and original artifacts never re-point away from `nodeStore`.

Quarantine (`status.quarantined: true`) persists across `ModelDeploymentForger` recreation and
sets `status.quarantineSeverity` (`Hard` vs `Soft`; legacy objects infer from `quarantineReason`,
failing closed to `Hard`). Quarantined artifacts never auto-promote or newly mount: `Soft`
(`CanarySLORegression`, crash-free `RolloutTimeout`) allows explicit `promoteArtifact`, while
`Hard` faults (`KernelLoadError`, `KernelNotDispatched`, `CanaryPodCrash`, etc.) are refused.

## State ingest ordering

The campaign state dies with the sandbox's `emptyDir`, so `publishForgeState` runs above every
cleanup branch in `reconcileSandboxRole`: a settled ingest precedes timeout, runner-exit,
verifier-failure, and `Pod`-failure cleanup, whatever the kernel verdict will be.

An open ingest keeps the sandbox untouched and retries up to `10` minutes past the `Pod` deadline.
The guide's [Campaign state](../docs/modules/model-deployment/forger/index.md#campaign-state)
summarizes operator behavior.

`status.roles[].forgeStateRef` is the durable resume marker written before cleanup proceeds.
Retries are idempotent by digest: `AlreadyExists` with matching forger UID, role, generation, and
digest adopts the artifact, while mismatched content records `ArtifactNameConflict`. User-initiated
aborts (`suspend`, replaced target, forger deletion, role removal, switch to `ObserveOnly`) skip
state ingest intentionally so resumed generations do not collide on generation numbers.

`ModelDeploymentForgerStateArtifact` (`mdfsa`) objects are created only by the operator worker
identity with an immutable `spec` and `spec.source.nodeStore` as their sole source. Each carries
`forgerRef`, role, generation, and engine/hardware compatibility (never kernel keys, and never
bindable as `roles[].kernelArtifactRef`).

The node plugin reads `mdfsa` objects via `ClusterRole` `get`, `list`, and `watch`. Each state
artifact prunes with that generation's kernel artifact unless referenced by `forgeStateRef`.

The next sandbox mounts the referenced `mdfsa` read-only at `/var/run/gpustack/forge/previous-state`
via `model.csi.gpustack.ai` and sets `GPUSTACK_FORGE_PREVIOUS_STATE_DIR` when every hardware-matching
`Node` reports the digest `Ready` in `NodeModelStore.status.models[]` or enables Peer Sync.

If unready candidate `Node`s disable Peer Sync while `seedNode` still reports `Ready`, the
controller still mounts `previous-state` and pins the `Pod` to `seedNode` via
`kubernetes.io/hostname`. Otherwise the mount is withheld (`[previousState=Unavailable ...]`).

### Snapshot manifest schema

`ForgeState` trees carry `snapshot-manifest.json` (`<= 4 MiB`, `MaxFiles = 1024`; pack multi-file
campaign snapshots into one deterministic archive). The manifest lists every other regular
single-link member exactly once and never itself; an empty `entries` list is a valid cold state.

| Field | Value |
|---|---|
| `schemaVersion` | `gpustack-forge-snapshot/v1` |
| `entries[].path` | Member path relative to `GPUSTACK_FORGE_STATE_DIR` |
| `entries[].size` | Member size in bytes |
| `entries[].digest` | `sha256:` plus 64 lowercase hex characters |

The pre-scan hashes `snapshot-manifest.json` to name the cache reservation, and staging verifies
every copied member against it; any unlisted, changed, or missing member refuses the whole tree.

### State attestation and clauses

At ingest time, the worker writes an immutable `worker.gpustack.ai/forger-state-attestation`
annotation on the `mdfsa` with `manifestDigest`, `producerPodUID`, `verifiedExecutionMode`,
`sloFingerprint`, `topologyDigest`, `activePackSetDigests`, and `engineImageDigest`, and passes it
into the next `forge-request.json` as `previousStateAttestation`.

Generation messages carry at most one `previousState` clause and one `forgeState` clause (held in
worker memory until the terminal record; `forgeStateRef` and Events survive worker restarts):

| Clause | Meaning |
|---|---|
| `[previousState=ColdStart]` | Generation has *`sandbox.stateOutput`* enabled with no previous state to mount |
| `[previousState=Unavailable reason=<r>]` | Next sandbox could not mount the previous state across candidate `Node`s |
| `[forgeState=ForgeStatePublished artifact=<name>]` | State tree was ingested and published as `mdfsa` |
| `[forgeState=ForgeStateSkipped reason=<r>]` | State ingest was skipped or refused (`reason=IngestTimeout last=<r>` on timeout) |
| `[registryExport=<reason> profile=<p>]` | Export profile resolution or queue refusal (generation still succeeds) |

## Registry export pipeline

Administrators configure `ModelStore.spec.registryExport.profiles[]` (at most `8` profiles with
unique IDs) on the public `worker.gpustack.ai/v1` API, and `NodeModelStoreReconciler` renders
matching profiles onto each matched `Node`'s `NodeModelStore.spec.registryExport`. The guide's
[Registry export](../docs/modules/model-deployment/forger/index.md#registry-export) covers
operator setup.

The ingest queues the push after local publish and answers immediately so a slow registry never
blocks a generation. Only an unactionable profile-read error answers `503` for worker retry; every
other refusal still publishes locally and returns a closed reason.

By default, `model-manager` has zero `Secret` `get` permissions. Listing `Secret` names in
`modelManager.registryExport.secretNames` scopes an operator-namespace `Role` via `resourceNames`.
Each push credential `Secret` key stores `username:password`; credentials never cross the ingest
channel or appear in logs.

The durable queue `ledger/exports/queue.json` rewrites atomically under a lock before ingest
answers and shields `Pending` trees from `gc.Collector`. At `256` records, the ledger evicts its
oldest finished entry or refuses with `RegistryExportQueueFull` if all `256` entries are `Pending`.

Each export builds a deterministic OCI 1.1 image (one gzip-compressed tar layer, minimal config,
tagged with the tree's digest hex) with manifest annotations `ai.gpustack.manifest.digest`,
`ai.gpustack.manifest.kind`, `ai.gpustack.namespace`, `ai.gpustack.forger`, `ai.gpustack.role`,
`ai.gpustack.generation`, and `org.opencontainers.image.created`.

The push client (`go-containerregistry/pkg/v1/remote`) never skips TLS verification (omitting
`caBundleConfigMap` trusts only the system root CA pool), enforces `https`-only transport (at most
`5` redirects, never `http`), uses `model-artifact-https-proxy` and `model-artifact-no-proxy`, and
sends credentials only to the configured registry host and `allowedAuthHosts`. Before retrying
(`5` attempts at `1 m`, `5 m`, `15 m`, `1 h`, `1 h`), the client reconciles via digest `HEAD`.

### Export profile rules

| Field | Rules |
|---|---|
| `id` | DNS-1123 label; named by *`spec.sandbox.registryExport.profile`* |
| `endpoint` | Plain `https` host; no path, userinfo, query, or non-HTTPS scheme |
| `repositoryPrefix` | Placeholders `{namespace}`, `{forger}`, `{role}`, `{generation}` only |
| `credentialSecretRef` | `name` and `key` of a `Secret` in the operator namespace (`username:password`) |
| `caBundleConfigMap` | Optional `ConfigMap` key holding PEM certificates trusted beside the system root CA pool |
| `allowedAuthHosts` | Optional list (at most `8`) of plain `https` `host[:port]` entries for Bearer realms |

### Export status schema

`NodeModelStore.status.registryExports[]` records up to `256` entries (one per digest per
repository); `ModelDeploymentForger` and `ModelKernelArtifact` store no export fields, and `reason`
names no tenant and no credential (full errors stay in the node plugin log):

| Field | Value |
|---|---|
| `digest` | Manifest digest of the published tree |
| `kind` | `Kernel` or `ForgeState` |
| `profile` | Export profile id |
| `repository` | Resolved OCI repository name |
| `state` | `Pending`, `Pushed`, or `Failed` |
| `reason` | On `Failed`: `InvalidRequest`, `AccessDenied`, `RegistryUnavailable`, `RegistryExportUnavailable`, or `SourceUnavailable` (queue-only refusals `RegistryExportQueueFull` and `RegistryExportDisabled` appear only in generation messages) |
| `pushedAt` | Timestamp when the registry first held the digest |

## SLO canary and reopen

### Goodput window and metrics

`gpustack-engine-sentinel` (`GoodputObserver`, `MAX_RETAINED_RECORDS = 16384`) wraps ASGI calls on
`/v1/completions`, `/v1/chat/completions`, `/v1/responses`, and `/generate` without storing prompt
text. It records Unix timestamps, monotonic *TTFT*, per-request SSE *TPOT* as *ITL* (when
`generation_tokens >= 2` across >= 2 timed SSE chunks), and tail-8 KiB `usage` token counts
(falling back to non-`[DONE]` SSE frames).

Client cancellations (`499` or `http.disconnect`) are excluded from `total_completed`;
`client_cancel_rate > 0.20` sets `inconclusive_reason: "high_client_cancellation_rate"`. Over
window duration `W` seconds (`z = 1.959963984540054`), `GET /gpustack/v1/goodput_window` computes:

- **Joint compliance (`n_good`, `G`)**: A `2xx` completion increments `n_good` and
  `G = sum(g_i)` (`sum_good_generation_tokens`) only when `TTFT <= ttftTargetMilliseconds` (if
  set) and `ITL <= itlTargetMilliseconds` (if set and `g_i >= 2`).
- **Request Goodput**: `n_good / W`, with Poisson 95% lower bound
  `max(0, n_good + 0.5*z^2 - z*sqrt(n_good + 0.25*z^2)) / W`.
- **Token Goodput**: `G / W`, with log-normal variance 95% lower bound
  `G * exp(-z * sqrt(sum(g_i^2)) / G) / W` (`0` when `G == 0`).
- **Tail latency**: Empirical quantile `q` (`latencyQuantile`, default `0.95`) over `TTFT` and
  `ITL`, with order-statistic 95% upper bound
  `sorted[min(n-1, max(0, ceil(n*q + z*sqrt(n*q*(1-q))) - 1))]`.
- **Error rate**: `k / n` over `5xx`/`408`/`504`/timeouts with Wilson 95% upper bound
  `(p + z^2/(2n) + z*sqrt((p*(1-p) + z^2/(4n))/n)) / (1 + z^2/n)` (zero-error windows never fail
  on small-sample Wilson bounds alone).
- **Cohort comparability**: `isl_quantiles` and `osl_quantiles` (`p50`/`p90`/`p95`/`p99`) compare
  input and output token distributions between baseline and canary slots.

`spec.roles[].slo` accepts five `metric` enum values (`Goodput`, `GenerationTokensPerSecond`,
`PromptTokensPerSecond`, `TotalTokensPerSecond`, `RequestsPerSecond`). All five validate at
admission, enter `sloFingerprint`, and pass to `forge-request.json`, while local controller checks
(`goodputWindowMeetsExplicitSLO`) evaluate `/gpustack/v1/goodput_window` by populated target field:

| SLO field | Default / range | Local controller check |
|---|---|---|
| `scope`, `windowSeconds` | `Role` (`Role`/`Deployment`), `60` (`10..3600`) | Sets query window and whether replica-count edits preserve `sloFingerprint` |
| `metric` | `Goodput` (5 enum values) | Passed to `forge-request.json` and `sloFingerprint`; local gate always reads Goodput window |
| `targetRequestsPerSecond` | Optional (`> 0`) | Requires `goodput_requests_per_second_ci_low >= target` |
| `targetGenerationTokensPerSecond` | Optional (`> 0`) | Requires `goodput_generation_tokens_per_second_ci_low >= target` |
| `targetPromptTokensPerSecond` | Optional (`> 0`) | Passed to `forge-request.json` and `sloFingerprint` only (no prompt-rate field in window) |
| `ttftTargetMilliseconds` | Optional (`> 0`) | Defines per-request compliance and requires `ttft_milliseconds_ci_high <= target` |
| `itlTargetMilliseconds` | Optional (`> 0`) | Defines per-request compliance (`g_i >= 2`) and requires `itl_milliseconds_ci_high <= target` |
| `latencyQuantile`, `maxErrorRate` | `0.95` (`(0,1]`), `0.01` (`[0,1]`) | Sets latency quantile and requires `error_ci_high <= maxErrorRate` when errors occur |
| `targetImprovementPercent` | Optional (`(0, 100]`) | Ignored when any explicit absolute throughput target is set; otherwise calibrates an Amdahl-clamped target (`baseline * (1 + clamp(desired, min(0.01, S/(2-S)), S/(2-S)))`) once per `binding.term` into `status.roles[].sloState.calibratedTarget` |

### Warmup and auto SLO

- **Post-ready warmup guard**: Whenever an effective observation window `W` is configured via
  `spec.roles[].slo`, an inherited `ModelDeploymentScaler`, or `sloGate.enabled`, the controller
  and `ModelDeploymentForgerPoller` require `now - PodReady.LastTransitionTime >= W` before
  reading `/gpustack/v1/goodput_window` for baseline seeding, deficit checks, calibration, or
  `SLOGapUnreachableByKernel`. Post-promotion baseline capture defers until the new `Pod` warms up.
- **Single-pass pinned calibration**: When `targetImprovementPercent` is set without an explicit
  absolute throughput target, the first post-warmup probe derives a target from the steady-state
  baseline and probed non-overlapped share `S` (preferring `nonOverlappedShareInterval[1]`,
  falling back to summed bottleneck shares), clamps gain to `S / (2 - S)` (strictly below the
  `1 / (1 - S)` ceiling checked by `kernelAmdahlGapUnreachable`), and pins it in
  `status.roles[].sloState.calibratedTarget` with `bindingTerm`.
- **Stability and export**: Normal traffic drift within the same `binding.term` never moves the
  pinned target; a `binding.term` change (for example suspend and resume) resets and recalibrates
  cleanly. `resolveForgeSLOContextForRole` overlays the pinned target into `forge-request.json`
  and `sloFingerprint`, and `ModelDeploymentForgerCollector` emits it on
  `gpustack_forger_slo_target` while always letting explicit `spec.roles[].slo` targets win.
- **Engine plugin backoff**: When `/gpustack/v1/probe` returns `503 engine_plugin_required`, the
  controller sets `Blocked=True` (`EnginePluginRequired`), emits one transition warning Event, and
  backs off to `probe.cooldownSeconds` in non-mutating modes (`ObserveOnly`, `Shadow`) without
  mutating the target `ModelDeployment`.

### Canary SLO gate

Configure per-role targets under `spec.roles[].slo` (`scope` default `Role`, `metric` default
`Goodput`, `windowSeconds` `10..3600` default `60`, plus optional `targetGenerationTokensPerSecond`,
`ttftTargetMilliseconds`, `itlTargetMilliseconds`) or inherit targets from a bound
`ModelDeploymentScaler`. Enable `spec.rollout.sloGate` to hold replacement slot 1 before slot 2:

| Field | Bounds and default | Behavior |
|---|---|---|
| `enabled` | `bool` | Holds replacement slot 1 for Goodput and dispatch verification before advancing slot 2. |
| `observationWindowSeconds` | `10..3600` (default `60`) | Window duration sampled from `/gpustack/v1/goodput_window`. |
| `minSamples` | `1..1000000` (default `30`) | Minimum completed requests required in one comparable window. |
| `maxGoodputRegressionPercent` | Decimal `0..100` (default `2`) | Maximum tolerated relative Goodput point-estimate drop against baseline cohort on targeted throughput axes (both RPS and GenTPS when neither throughput target is explicitly set). |
| `requireKernelDispatchHits` | `bool` (default `true`) | Requires positive worker-rank forged kernel dispatch hits (including `CUDAGraph` replay hits). |
| `maxInconclusiveWindows` | `1..32` (default `3`) | Caps non-comparable or low-sample windows before reverting slot 1 without quarantine. |
| `maxReopenAttempts` | `0..32` (default `3`) | Caps covered-key reopen passes within `reopenWindowSeconds`. |
| `reopenWindowSeconds` | `60..604800` (default `86400`) | Rolling window for `reopenAttempts`. |

Only a `Pass` verdict advances replacement slot 2. A `Fail` verdict (`CanarySLORegression`,
`KernelNotDispatched`, or `KernelLoadError`) or candidate Pod crash (`CanaryPodCrash`) reverts
`kernelArtifactRef` and sets `status.quarantined: true` with `status.quarantineSeverity` (`Soft`
for `CanarySLORegression` and crash-free `RolloutTimeout`; `Hard` for all other reasons).

Exceeding `maxInconclusiveWindows` reverts slot 1 without quarantining the artifact. Active
`PhasePromoting` re-promotions always execute the full Canary SLO and dispatch-hit gate and never
re-bill original ForgeSandbox LLM usage.

### Explicit artifact re-promotion

`spec.roles[].promoteArtifact` (`name`, optional `requestID` defaulting to `name`) edge-triggers
explicit promotion of an existing verified `ModelKernelArtifact` against
`status.roles[].lastPromoteRequest` (`Promoting`, `Succeeded`, `RolledBack`, `Rejected`):

- **Admission guard**: `ModelDeploymentForgerWebhook` validates syntax on create/update and rejects
  newly added or changed requests pointing to a `Hard`-quarantined artifact (`Forbidden`), while
  leaving unchanged requests untouched so `suspend` and `mode` edits remain valid.
  `ModelKernelArtifactWebhook` restricts all `forger.gpustack.ai/*` annotations to the worker
  identity on create and update.
- **Controller preflight**: In `Idle`, pending requests bypass probe cooldown,
  `RunnerMisconfigured`, and `BudgetExhausted` holds. Preflight requires `mode: Active`, a
  `nodeStore` artifact owned by this forger (`forgerRef.name`), non-`Hard` severity, explicit
  eligible `verifiedExecutionMode`, `target-deployment` match, `Resolved=True`, and `Pinned=True`.
- **Residency and compatibility**: Preflight waits on `Pinned=True` (bounded by
  `failureTimeoutSeconds` → `PinTimeout`), then checks ready `NodeModelStore` residency, consumer
  Peer Sync, `spec.compatibility`, replica-agnostic kernel `topology-digest`, and
  `engine-image-digest`.
- **Promotion transition**: Passing preflight clears `Soft` quarantine (restored if commit fails),
  persists `Phase=Promoting`, `ActiveGeneration`, and `LastPromoteRequest=Promoting` before
  committing `kernelArtifactRef`, preserves `previousKernelArtifact`, and bills ForgeSandbox LLM
  usage only when `parseForgerArtifactGeneration == gen`.

### Covered key reopen

Each role persists `status.roles[].sloState` (`sloFingerprint`, `promotedGoodputBaseline`,
`reopenAttempts`, `lastReopenTime`, and optional `calibratedTarget`):

- **`sloFingerprint`**: Hashes only normalized SLO targets and declared-topology fields
  (`roles[].parallelism.declared`, `modes`, `loadBalance`), preventing live throughput or latency
  jitter from triggering probe churn during cooldown.
- **Reopen triggers and caps**: Changing `sloFingerprint` or observing two consecutive
  Goodput-deficit windows reopens covered `LocalKernelKey` entries within `maxReopenAttempts` per
  `reopenWindowSeconds`. Meeting the serving SLO on steady-state traffic, changing topology, or
  expiring `reopenWindowSeconds` resets `reopenAttempts` to `0`; sub-target promotions preserve
  `reopenAttempts` so repeated marginal rollouts terminate deterministically at
  `ReopenBudgetExhausted`.
- **Verification circuit breaker**: On `VerificationFailed`, the controller parses failed
  `(localKernelKey, failureClass)` entries into `LastPostDeployFeedback` (`failedOps`) and
  increments `status.roles[].consecutiveOpFailures` (`maxItems: 32`), scoped to operator and
  forgevo image digests. Reaching `spec.rollout.maxConsecutiveOpFailures` (default `2`, `1..16`)
  emits `KernelOpCircuitBroken` and adds the key to `excludedKernelKeys` until a digest changes.
- **Skip and deferral guards**: When total non-overlapped kernel share cannot close the Goodput
  gap, the pass records `Skipped` (`SLOGapUnreachableByKernel`). When total share can close the gap
  but unforged keys alone cannot during the first deficit window (`DeficitWindows == 1`), the pass
  defers (`AwaitingSustainedSLODeficit`, staying `Idle` without burning a generation) so the second
  deficit window reopens covered keys directly; exhausting the reopen budget records
  `ReopenBudgetExhausted`.

## Content-class CSI isolation

| Surface | Mechanism | Enforcement |
|---|---|---|
| Store marker (`store.Marker`) | `Kind: "Kernel"`, `"ForgeState"`, vs `""` / `"Model"` | Preserved in `<root>/published/<hex>` and `peer.Listing.Kind` across `/peer/v1/trees/{hex}` |
| CSI `volumeAttributes` | `artifactKind: "ModelKernelArtifact"`, `"ModelDeploymentForgerStateArtifact"`, or `"ModelArtifact"` | `ResolveArtifactKind` routes lookup by kind |
| `authorizeKernelMount` | Informer lookup in `csi.storage.k8s.io/pod.namespace` | Requires matching `UID`, `nodeStore` or `huggingFace` source, `Resolved=True`, `status.quarantined == false`, and `manifestDigest` |
| `authorizeStateMount` | Informer lookup in `csi.storage.k8s.io/pod.namespace` | Requires matching `UID`, `nodeStore` source, `Resolved=True`, and `manifestDigest` |
| `authorizeMarkerKind` | Reads `Store.ReadMarker(hex)` before bind mount | Enforces 1:1 class match (`Kernel` ↔ `ModelKernelArtifact`, `ForgeState` ↔ `ModelDeploymentForgerStateArtifact`, `""`/`Model` ↔ `ModelArtifact`), refusing mismatches with `PermissionDenied` |

## Kernel source export

`ModelKernelArtifact` exposes the read-only `source` subresource
(`GET /apis/worker.gpustack.ai/v1/namespaces/<ns>/modelkernelartifacts/<name>/source`,
`pkg/worker/extensionapis/worker/model_kernel_artifact.source.go`), backed by
`POST /model/v1/kernel-sources` on `model-manager`'s secure port (`pkg/modelmanager/kernel_sources.go`).

- **Self-contained kernel trees**: `dispatch-manifest.json` entries optionally declare
  `sourcePath` (`^(?:inherited/[0-9a-f]{8}/)?sources/[A-Za-z0-9][A-Za-z0-9._-]{0,127}\.(?:cu|hip|py)$`)
  and `sourceSha256` covered by top-level `checksums`. `forgevo_verifier` partial-pass filtering
  and `ingest/merge.go` cumulative base-tree merging preserve `sourcePath`/`sourceSha256` 1:1,
  and `extractSourceSHA256ByKey` prefers `sourceSha256` over `solutionSha256` on `device_aot`.
- **Fail-closed plugin boundary**: `POST /model/v1/kernel-sources` requires `gpustack-model-ingest`
  `TokenReview` authentication, enforces `Marker.Kind == "Kernel"` (or `"ForgeState"` in fallback
  mode; `"Model"` returns `403`), opens files with `O_NOFOLLOW` and `Nlink == 1`, verifies SHA-256
  against both `manifest.json` and `dispatch-manifest.json`, rejects ELF magic and NUL bytes, and
  caps files at `1 MiB`, metadata at `4 MiB`, output at `16 MiB`, streams at `8`, and timeouts at
  `15 s` (plugin) / `20 s` (worker).
- **Legacy `ForgeState` fallback**: Pre-embedded `Kernel` trees return HTTP `404`
  (`LegacySourcesMissing`) with verified `dispatch-manifest.json`, optional `LICENSE`, and
  per-entry digests without touching `kernels/*`. The worker locates the lowest resolved
  `ModelDeploymentForgerStateArtifact` (`generation >= mkaGen`) and extracts only allowlisted CAS
  blobs or `recordedDeviceBinarySha256`-bound `verified-incumbents.json` sources from `campaign-snapshot.tar.zst`.

## Single-writer pin union

`ModelPrefetchReconciler` (`pkg/worker/controllers/worker/node_model_store_pins.go`) is the sole
writer of `NodeModelStore.spec.pinned`, watching `ModelPrefetch`, `ModelKernelArtifact`,
`ModelDeploymentForgerStateArtifact`, `ModelDeploymentForger`, and `ModelDeployment`. For each
`Node`, it computes the sorted, deduplicated union across three voices under the `256`-entry cap:

1. **Priority 1 (`ModelTransfer`)**: Admitted `ModelTransfer` source-generation digests reported on
   the `Node`.
2. **Priority 2 (`ModelKernelArtifact` and `ModelDeploymentForgerStateArtifact`)**: Non-deleting
   `nodeStore` kernel digests on `seedNode` (released on `Hard` quarantine; kept on `Soft` only
   while a live owning forger exists within `rollout.maxRetainedGenerations`), live serving and
   rollback `previousKernelArtifact` `Pod` `Node`s, and each live forger's `forgeStateRef`
   `seedNode`.
3. **Priority 3 (`ModelPrefetch`)**: Live `spec.retention.pinned` entries under `allowPinned: true`.

Each `Node` caps independently at `256` entries (`1 > 2 > 3`, lexicographic tie-break). Cap
saturation sets `Pinned=False` (`PinnedCapacityExceeded`) on excess `ModelKernelArtifact`s and
emits `PinnedCapacityExceeded` warning Events without blocking other `Node`s.

## Bindings and metrics

### Target annotations

- **`modeldeployment.gpustack.ai/forger-binding`**: `{forgerName, forgerUID, term,
  enginePluginImage?, enginePluginImagePullPolicy?}` single-writer lease fencing
  `spec.roles[*].kernelArtifactRef`, orthogonal to `scaler-binding`, and carrying optional external
  runner image coordinates for serving-Pod `stage-engine-plugin` injection.
- **`modeldeployment.gpustack.ai/forger-decision`**: `{decisionID, term, kernelArtifacts}`
  committed decision ledger for controller restart recovery.
- **`modeldeployment.gpustack.ai/forger-window`**: `{role, phase, ownerUID, term, startedAt,
  expiresAt}` TTL-bounded window written during `Probing` and `Promoting` so
  `ModelDeploymentScaler` holds voluntary scale-downs without blocking emergency scale-ups.

### Conditions and events

| Resource and condition | Healthy | Transient hold | Persistent hold |
|---|---|---|---|
| `mdf` `Bound` | `True` (`Bound`) | — | `False` (`TargetNotFound`, `AlreadyBound`, `TargetReplaced`, `InvalidBinding`) |
| `mdf` `Active` | `True` (`Active`) | `False` (`ShadowMode`, `ObserveOnlyMode`) | `False` (`Suspended`) |
| `mdf` `Blocked` | `False` (`NoBlock`) | `True` (`RolePaused`, `RuntimeControlUnsynced`, `RetirementInProgress`, `SandboxQuotaPending`, `KnowledgePackNotReady`, `EnginePluginRequired`) | `True` (`BudgetExhausted`, `UnverifiedRunnerPromotionBlocked`, `PinnedCapacityExceeded`, `PeerSyncDisabled`, `UnsupportedKnowledgePackSource`) |
| `mdf` `Ready` | `True` (`Idle`, `RollbackCompleted`) | `False` (`InProgress`) | `False` (`Degraded`) |
| `mdf` `RunnerMisconfigured` | `False` (or absent) | — | `True` (`RunnerMisconfigured` after `RunnerFailed` on exit `2`/`3`; cleared as `RunnerReconfigured`) |
| `mkart` / `mdfsa` | `Resolved=True`, `Degraded=False`, `Pinned=True` | `Resolved=False` (`Resolving`) | `Resolved=False` (`SourceLost`, `DigestMismatch`), `Pinned=False` (`PinnedCapacityExceeded`), `mkart` `status.quarantined: true` |

Lifecycle Events emitted on `ModelDeploymentForger`: `ProbeCompleted`, `NoEligibleBottlenecks`,
`ForgeKeysTrimmed`, `SandboxCreated`, `ForgeStatePublished`, `KernelArtifactCreated`,
`ArtifactPublished`, `QuarantineCleared`, `RepromotionStarted`, `RepromotionSucceeded` (no-op when
already active), `RepromotionRejected`, `PromotionStarted`, `GenerationPromoted`, and
`GenerationRolledBack`. `Quarantined` and `QuarantineCleared` are emitted on `ModelKernelArtifact`.

### Worker Prometheus metrics

- **Lifecycle counters and histograms**: `gpustack_forger_probes_total{engine,result}`,
  `gpustack_forger_probe_duration_seconds{engine}`, `gpustack_forger_sandbox_runs_total{mode,result}`,
  `gpustack_forger_promotions_total{outcome}`, `gpustack_forger_rollbacks_total{reason}`,
  `gpustack_forger_repromotions_total{result}`, and
  `gpustack_forger_canary_slo_verdicts_total{verdict}`.
- **Dispatch and usage counters**: `gpustack_forger_kernel_dispatch_hits_total{mode}`,
  `gpustack_forger_kernel_artifact_format_dispatch_hits_total{artifact_format}`,
  `gpustack_forger_kernel_compile_bypasses_total`, `gpustack_forger_llm_tokens_total{model,type}`
  (`input`, `output`, `reasoning`, `cached`, `total`), `gpustack_forger_llm_cost_microusd_total{model}`,
  and `gpustack_forger_wall_time_seconds_total{phase}`.
- **Live leader-gated gauges**: Registered by `ModelDeploymentForgerCollector` and emitted only on
  the elected worker leader (`isLeader == true`, zero HTTP I/O in `Collect()`). All live series use
  `forger_namespace` (leaving `honor_labels: false` safe) and closed label allowlists (`op_family`
  clamped to the 20 canonical families else `other`; `artifact_format` clamped to `python_source`,
  `device_aot`, or `other`):
  - Identity and phase: `gpustack_forger_role_info`, `gpustack_forger_cold_start`,
    `gpustack_forger_role_phase`, `gpustack_forger_sandbox_runner_phase`,
    `gpustack_forger_active_generation`, `gpustack_forger_sandbox_generation`,
    `gpustack_forger_sandbox_max_generations`.
  - Tokens, budgets, and timing: deployment-wide `gpustack_forger_cumulative_tokens{forger_namespace,forger,target,type}`
    and `gpustack_forger_cumulative_cost_microusd{forger_namespace,forger,target}` (no `role` label;
    etcd `status.usage` plus unbilled active sandbox deltas deduped by `PodUID` and
    `activeGeneration`), `gpustack_forger_live_tokens`, `gpustack_forger_token_budget`,
    `gpustack_forger_live_cost_microusd`, `gpustack_forger_phase_duration_seconds`,
    `gpustack_forger_wall_time_budget_seconds`.
  - Kernels, dispatch, SLO, and alerts: `gpustack_forger_kernel_share_ratio`,
    `gpustack_forger_kernel_best_speedup`, `gpustack_forger_candidates_evaluated`,
    `gpustack_forger_candidates_passed`, `gpustack_forger_serving_dispatch_hits`,
    `gpustack_forger_serving_dispatch_fallbacks`, `gpustack_forger_slo_target`,
    `gpustack_forger_slo_observed`, `gpustack_forger_slo_promoted_baseline`,
    `gpustack_forger_slo_met`, `gpustack_forger_slo_deficit_windows`,
    `gpustack_forger_amdahl_optimizable_share_ratio`, and
    `gpustack_forger_attention{...,severity,code}`.

### Usage billing wire contract

`status.roles[].generations` is capped at `maxItems=1` (latest-only), carrying
`generations[0].usage` while `status.usage` idempotently accumulates totals across generations and
passes `cumulativeUsage` into `forge-request.json`.

External runners emit non-negative JSON totals in `$GPUSTACK_FORGE_OUTPUT_DIR/usage-summary.json`
or a top-level `"usage"` object in `$GPUSTACK_FORGE_STATE_DIR/snapshot-manifest.json` (which takes
precedence during state ingest). Absent or malformed usage files fail open:

| Field | Type / bounds | Notes |
|---|---|---|
| `tokenBudget`, `wallTimeBudgetMs` | Non-negative `int64` | Per-generation budgets enforced by the runner |
| `inputTokens`, `outputTokens`, `reasoningTokens`, `totalTokens` | Non-negative `int64` | If `totalTokens` is `0`, `inputTokens + outputTokens` is computed with int64 saturation |
| `cachedTokens` | Optional non-negative `int64` | Omitted when unknown; explicit `0` serializes as `0` |
| `modelCalls`, `costMicrousd` | Non-negative `int64` | Total LLM invocations and estimated cost in micro-USD (`1e-6` USD) |
| `wallTimeMs`, `llmDurationMs`, `evalDurationMs`, `decisionDurationMs` | Non-negative `int64` | End-to-end and phase durations in milliseconds |
| `completeness` | `"complete"` or `"partial"` | Case-insensitive; `"partial"` propagates into cumulative `status.usage` |
| `byModel` | Array or map by model name | Holds `model`, token counts (including optional `cachedTokens`), `modelCalls`, `costMicrousd`, `durationMs`; names truncate on UTF-8 rune boundaries to `<= 256` bytes and `> 16` models fold into `"other"` |

### Live sandbox metrics contract

Every worker replica runs `ModelDeploymentForgerPoller` (`NeedLeaderElection() == false`) to scrape
active `Phase == Forging` `ForgeSandbox` `Pod`s from informer caches (`concurrency <= 8`, `1.5 s`
per-Pod timeout, `1 MiB` body cap, redirects disabled, `15 s` default period), own per-role
`datax.RingBuffer` queues (`cap = 256`), and publish immutable `ForgerLiveRound` snapshots through
`datax.Snapshot`.

`GET /apis/worker.gpustack.ai/v1/namespaces/<ns>/modeldeploymentforgers/<name>/metrics` combines
persisted `status.usage`, `modelName`, `mode`, `suspend`, `conditions`, `sloSpec`, `sloState`,
`observedBottlenecks`, `activeKernelArtifact`, `previousKernelArtifact`, `kernelDispatchByFormat`,
`canaryProgress`, `attention`, and `history[]` (`historySource: "ring_buffer"`) with the poller's
warm `liveSandbox` snapshot.

When the snapshot is missing or stale, the handler falls back to a bounded direct scrape. Untrusted
`:9095` strings are re-sanitized to single-line `<= 160` characters with control characters and ANSI
escapes removed, and slices are capped (`16` packs, `32` kernels, `20` events):

| JSON field | Type | Mapped field |
|---|---|---|
| `active` | `bool` (default `true`) | `liveSandbox.active` |
| `runnerPhase` (or `phase`) | `string` | `liveSandbox.runnerPhase` |
| `generation`, `maxGenerations` | `int64` | `liveSandbox.generation`, `liveSandbox.maxGenerations` |
| `activeKernelKey` | `string` | `liveSandbox.activeKernelKey` |
| `candidatesEvaluated`, `candidatesPassed` | `int64` | `liveSandbox.candidatesEvaluated`, `liveSandbox.candidatesPassed` |
| `bestSpeedupByKey` | `map<string, number\|string>` | `liveSandbox.bestSpeedupByKey` |
| `decision` (`{mode,calls,fallbacks,lastAction}`) or flat `decision*` | object or scalars | `liveSandbox.decision*` |
| `usage` | Usage object (with optional `cachedTokens`) | `liveSandbox.usage` |
| `startedAt`, `updatedAt` | RFC3339 string or Unix ms/s | `liveSandbox.startedAt`, `liveSandbox.updatedAt` |
| `target` | `{engine,engineVersion,manufacturer,gpuArch,modelClass,role}` | `liveSandbox.target` |
| `coldStart` | Optional `bool` | `liveSandbox.coldStart` |
| `kbPacks`, `kbPacksTruncated` | `<= 16` `{name,version,origin}`, `bool` | `liveSandbox.kbPacks`, `liveSandbox.kbPacksTruncated` |
| `budget` | `{maxTotalTokens?,priorTotalTokens,remainingTotalTokens?}` | `liveSandbox.budget` |
| `slo` | Targets, observed metrics, `amdahlFeasible`, `optimizableShareRatio` | `liveSandbox.slo` |
| `targetKernels` | `<= 32` entries (`dslTier` clamped to `DSL_TIER_IDS` else `""`) | `liveSandbox.targetKernels` |
| `recentEvents` | `<= 20` chronological entries (sanitized `reason <= 160` chars) | `liveSandbox.recentEvents` |

---

**See also** — [Model Deployment Forger](../docs/modules/model-deployment/forger/index.md) (operator configuration and troubleshooting) · [Node Model Store](model-delivery-node-store.md) (`NodeModelStore` contract, CSI mounts, and collection) · [Model Deployment Status](model-deployment-status.md) (`KernelsReady` condition and `forger-binding` annotations) · [Model Deployment Internals](model-deployment-internals.md) (compile-cache keys and admission refusals)
