# Spec: Full Decoupling of `gpustack-operator` and `forgevo` — Single-Version Operator Control Plane & Autonomous `forgevo` Measurement, Verification, and Engine Runtime

Status: Shipped
Type: Feature
Target Repositories: `gpustack/gpustack-operator` (thin control plane & stable wire host), `gpustack/forgevo` (autonomous measurement, verification, and engine runtime owner)
Committed Path: `specs/2027-01-01-forger-operator-forgevo-decoupling.md` (in `gpustack/gpustack-operator`, with matching reference in `gpustack/forgevo`)

## Summary

This specification completely decouples `gpustack-operator` from GPU-architecture and inference-engine churn so that **`gpustack-operator` needs only one stable release** while **`forgevo` autonomously owns 100% of GPU measurement, timing parity, verification, engine probing, and kernel dispatch** across NVIDIA CUDA, AMD ROCm, `vLLM`, `SGLang`, and future accelerators/engines. Today, `gpustack-operator/engine-sentinel` embeds 36,482 lines of top-level Python (+ 4,179 lines of `vllm/` and `sglang/` hooks, including a 12,782-line `forge_verifier.py` and a drifted 3,711-line `dtype_quant_registry.py`), forcing constant `gpustack-operator` releases whenever a CUDA/ROCm driver quirk or `vLLM`/`SGLang` minor version shifts. By staging `forgevo`'s immutable runtime bundle (`forgevo-measure` + `forgevo-verifier` + `forgevo-plugin`) read-only via the existing `stage-engine-plugin` initContainer, `gpustack-operator` becomes a permanently thin, GPU-agnostic and engine-agnostic Kubernetes control plane + isolation shell, reinforced by closed-loop Go controller invariants (`VerificationFailed` feedback, `N = 2` failure circuit breaker, PromQL dashboard contract CI) and `forgevo`-owned `< 3 min`, `$0` LLM Hardware-in-the-Loop (HIL) self-test gates.

---

## Motivation

### Why Coupling Caused Most Failures in Rounds 1–8

Eight rounds of real-hardware end-to-end validation on NVIDIA H200 (`sm_90`, SGLang 1.0.1, `Qwen/Qwen4-35B-A3B-FP8`) and AMD MI300X (`gfx942`, vLLM 0.36.0 `rocm10.1`, `Qwen/Qwen3-30B-A3B`) proved that almost every recurring failure originated from `gpustack-operator` duplicating GPU measurement logic and hardcoding inference-engine internals:

| Hardware Incident | Root Architectural Cause | Eliminated By Decoupling? |
| :--- | :--- | :--- |
| `forge-baseline` `exitCode: 139` (`HSA_STATUS_ERROR_MEMORY_FAULT`) on MI300X (`#1080`) | `gpustack-operator` maintained its own GPU timing harness separate from `forgevo-eval`, with zero real-GPU self-test. | **Yes** — `forgevo` owns one single `forgevo-measure` runtime used by baseline, eval, and verifier + `--selftest`. |
| `PREFLIGHT_RULER_DRIFT` (`15.7–16.7 us` vs `11.1 us`, `3745` vs `4245 GB/s`) (`#1081`, `#189`, `#190`) | `forge-baseline` (in `gpustack-operator`) and `forge-runner` (in `forgevo`) ran two separate implementations of clock wakeup, LLC flush, and calibration anchors. | **Yes** — mathematically impossible when baseline, runner, and verifier execute the exact same `forgevo-measure` bytecode from the same `forgevo` image. |
| `rmsnorm` failed 5 consecutive generations (`Gen-1, 9, 10, 11, 12`) in `forge-verifier` (`#1088`) | `gpustack-operator`'s 12,782-line `forge_verifier.py` ran `gc.collect()` inside `hot_l2_graph` parent wall-clock timing; Go controller blindly retried 5 times without feedback or circuit breaking. | **Yes** — `forgevo-verifier` + `--selftest` catches it in 60s (`$0` LLM), and Go controller's `N = 2` circuit breaker caps wasted generations. |
| `SGLang` omitted `moe_fused_block` (`#1077`); `vLLM 0.36.0` `IrOpPriorityConfig=['native']` yielded 0 live hits (`#1086`) | `gpustack-operator/engine-sentinel` hardcoded 4,179 lines of `vllm/` and `sglang/` hooks directly in the operator image. | **Yes** — `forgevo-plugin` owns 100% of engine probing, FX observation, `IrOp` handling, and dispatch; `gpustack-operator` never changes for a new `vLLM`/`SGLang` release. |
| `dtype_quant_registry.py` drifted by 231 lines (`3,942` lines in `forgevo` vs `3,711` lines in `gpustack-operator`) | Manual cross-repo mirroring instead of single ownership inside `forgevo`. | **Yes** — single copy inside `forgevo-measure`; deleted from `gpustack-operator`. |
| `CanarySLOInconclusive` silent revert (`#1087`) & Grafana Panel 304 blank speedup (`#1078`) | Go controller lacked universal terminal-failure feedback invariants and PromQL-to-exporter CI contract tests. | **Yes** — hardened permanently inside `gpustack-operator`'s Go control plane. |

### Goals

1. **One stable `gpustack-operator` version**: `gpustack-operator` contains zero CUDA/ROCm GPU-timing code, zero `vLLM`/`SGLang` op-lowering logic, and zero `forgevo` wheel-version pins. Adding NVIDIA `sm_120a`, AMD `gfx950`, `vLLM 0.37`, or `SGLang 1.2` requires **zero `gpustack-operator` code changes or releases**.
2. **100% autonomous `forgevo` measurement, verification, and engine runtime**: `forgevo` owns `forgevo-measure` (timing, clock wakeup, LLC flush, calibration anchors, dtype/quant registry), `forgevo-verifier` (baseline capture, seccomp candidate verification, admissibility gate, `--selftest`), and `forgevo-plugin` (engine probing, FX observation, dispatch, real-engine parity smoke) — all running from the **single `forgevo` image** declared in `spec.sandbox.runner.image`.
3. **Zero security regression**: Preserve the exact trust boundary between immutable image code and untrusted LLM-generated kernels by staging `/opt/gpustack/forge-runtime` from the admin-pinned `forgevo` image **before** `forge-runner` runs and mounting it **read-only (`:ro`)** into `forge-baseline`, `forge-runner`, `forge-verifier`, and live serving pods.
4. **Hardened Go control plane & `< 3 min` `$0` LLM HIL gates**: Close `VerificationFailed` feedback loops, enforce an `N = 2` consecutive-failure circuit breaker, lock Grafana PromQL-to-exporter parity in CI, and require `forgevo`'s real-GPU `--selftest` before any multi-hour LLM E2E run.

### Non-Goals

- Maintaining cross-version compatibility layers or wheel-pin upgrade matrices between old `gpustack-operator` measurement code and new `forgevo` images (the goal is clean, total decoupling via a single stable wire ABI, not a dual-maintenance compatibility matrix).
- Moving non-Forger `engine-sentinel` serving controls (ASGI pause gate, readiness latch, PreStop drain, Goodput HTTP/Prometheus observer) out of `gpustack-operator`.
- Changing Kubernetes Pod Security Admission (`baseline` + `readOnlyRootFilesystem: true`) or weakening seccomp isolation of untrusted LLM kernels.

---

## Core Architectural Principle: The Stable Wire Boundary

```mermaid
flowchart LR
    subgraph OP["gpustack-operator (ONE Stable Release — GPU & Engine Agnostic)"]
        CTRL["Go Controller\n(CRDs, Canary SLO, Circuit Breaker N=2,\nVerificationFailed/Inconclusive Feedback,\nPromQL-verified Grafana Metrics)"]
        POD["ForgeSandbox Pod Builder\n(PSA baseline, readOnlyRootFilesystem,\n:ro staging mounts, timeouts, netpol)"]
        SENT["Thin engine-sentinel Host\n(ASGI pause, readiness, PreStop drain,\nGoodput observer, generic plugin exec)"]
    end

    subgraph WIRE["Stable Wire ABI v1 (JSON Schemas + Read-Only Volume Mounts)"]
        W1["/var/run/gpustack/forge/plugin (:ro)\nstaged by stage-engine-plugin from forgevo image"]
        W2["JSON Wire Contracts\nForgeRequest · engine-baselines.json\ndispatch-manifest.json · verification-report.json"]
        W3["ForgeEnginePlugin/v1 + ForgeRuntime/v1\nCLI & Python Entrypoints"]
    end

    subgraph FG["forgevo Image (Per-Arch / Per-Engine Autonomous Releases)"]
        MEAS["forgevo-measure\n(CUDA & ROCm timing, clock wakeup,\nLLC flush, anchors, dtype_quant_registry)"]
        VER["forgevo-verifier\n(baseline, seccomp candidate verifier,\nadmissibility, --selftest)"]
        PLG["forgevo-plugin\n(vLLM/SGLang/future probe hooks,\nFX observer, IrOp/FP8 dispatch, parity_smoke)"]
        EVO["forgevo TS Runtime + forgevo-eval\n(Evolution planner, FLOOR, KBPack)"]
    end

    CTRL --> POD
    POD --> W1
    W1 -->|"Immutable :ro mount\n(before forge-runner runs)"| W3
    SENT --> W3
    W3 --> PLG
    W3 --> VER
    VER --> MEAS
    PLG --> MEAS
    EVO --> MEAS
    W2 <--> CTRL
```

### Trust-Boundary Proof (Why Staging `forgevo-verifier` from `forgevo` Image Is 100% Secure)

1. **Trusted input**: `spec.sandbox.runner.image` (`gpustack/forgevo:<digest-or-pinned-tag>`) is an admin-configured, immutable container image with `readOnlyRootFilesystem: true`.
2. **Untrusted input**: Runtime artifacts written by the LLM inside `forge-runner` to `/var/run/gpustack/forge/output` (`dispatch-manifest.json`, `.cubin`/`.hsaco`, `kernel.py`).
3. **Enforcement**:
   - `stage-engine-plugin` (InitContainer #1, runs **before** `forge-runner`) copies `/opt/gpustack/engine-plugin` (containing `forgevo_plugin`, `forgevo_measure`, and `forgevo_verifier`) into the `forge-engine-plugin` `emptyDir`.
   - `forge-baseline` (InitContainer #2), `forge-runner` (InitContainer #3), and `forge-verifier` (InitContainer #4) ALL mount `forge-engine-plugin` with **`readOnly: true`**. `forge-runner` can **never** mutate verifier or measurement code.
   - `forge-verifier` executes the immutable `:ro` `forgevo_verifier` inside the serving engine container and spawns a seccomp-sandboxed child process to evaluate untrusted `/forge-output` candidates, writing only `verification-report.json` to `/forge-verified`.
   - `gpustack-operator` Go controller parses `verification-report.json`, verifies manifest checksums, enforces schema limits, and promotes or rejects without ever needing GPU/engine code inside the operator binary or image.

---

## Proposal

### User Stories

#### Story 1 — Operator Maintainer (Freeze `gpustack-operator` Against Engine/GPU Churn)
As a `gpustack-operator` maintainer, I want `gpustack-operator` to delegate baseline capture, candidate verification, engine probing, and kernel dispatch to the `:ro`-staged `forgevo` bundle over a tiny stable wire ABI, so that supporting new NVIDIA/AMD GPUs or new `vLLM`/`SGLang` versions never requires patching or re-releasing `gpustack-operator`.

#### Story 2 — `forgevo` Engineer (100% Self-Contained Measurement & Engine Freedom)
As a `forgevo` engineer, I want `forgevo` to own `forgevo-measure`, `forgevo-verifier`, and `forgevo-plugin` in one repository and one image — free to optimize separately for NVIDIA CUDA and AMD ROCm without cross-repo wheel pinning or compatibility shims — so that `forge-baseline`, `forge-runner`, `forge-verifier`, and live serving execute identical measurement/dispatch code with zero drift.

#### Story 3 — E2E Engineer (`< 3 min`, `$0` LLM Pre-Flight Gate)
As an E2E engineer, I want `forgevo`'s built-in `--selftest` (`<= 90s`, `$0` LLM) and zero-weight `parity_smoke` (`<= 180s`, `$0` LLM) to verify real CUDA/ROCm GPU timing, anti-cheating checks, and offline-vs-live engine dispatch parity before launching a multi-hour LLM forging campaign.

#### Story 4 — Platform Operator (Closed-Loop Controller & Observability Guarantees)
As a platform operator, I want `gpustack-operator`'s Go controller to feed `VerificationFailed` diagnostics into the next generation, circuit-break any `(localKernelKey, failureClass)` after `N = 2` consecutive identical failures, and enforce Grafana PromQL-to-exporter contract parity in CI.

---

### Core Features & Acceptance Criteria

#### Pillar 1: `gpustack-operator` Thin Stable Wire Host & Go Control-Plane Hardening (Done Once, Stays Stable)

1. **Feature 1A — Thin `ForgeRuntime/v1` Delegation in `ForgeSandbox` (`pkg/modelforger/sandbox.go`)**
   - Update `stage-engine-plugin` (already running from `spec.sandbox.runner.image`) to stage the complete pure-Python runtime directory (`/opt/gpustack/engine-plugin`, containing `forgevo_measure`, `forgevo_verifier`, and `forgevo_plugin`) into `forge-engine-plugin` (mounted `readOnly: true` in `forge-baseline`, `forge-runner`, `forge-verifier`, and serving pods).
   - Update `forge-baseline` and `forge-verifier` container commands in `pkg/modelforger/sandbox.go` to invoke the `:ro`-staged `forgevo` entrypoint (`python3 -m forgevo_verifier baseline ...` / `python3 -m forgevo_verifier verify ...`) via `PYTHONPATH=/var/run/gpustack/forge/plugin`.
   - Keep `gpustack-operator` validation strictly at the stable JSON wire boundary (`engine-baselines.json` schema `gpustack-forge-baseline/v1`, `dispatch-manifest.json` v2 checksums, `verification-report.json` pass/fail/speedup/failed-reason payload).
   - **Acceptance Criteria (1A)**:
     - `forge-baseline` and `forge-verifier` execute 100% from the `:ro`-mounted `forgevo` bundle; `forge-runner` has `readOnly: true` on `forge-engine-plugin` (verified by Go unit tests on generated `PodSpec`).
     - `gpustack-operator` builds and passes tests with **zero** dependency on `forgevo` wheel versions or GPU-specific measurement constants.

2. **Feature 1B — Thin `engine-sentinel` Host (`engine-sentinel/python/`)**
   - Retain in `gpustack-operator/engine-sentinel` ONLY generic, engine/GPU-agnostic serving control:
     - ASGI pause gate, readiness latch, PreStop drain, Goodput observer (`server.py`, `goodput_observer.py`).
     - Generic plugin host (`plugin_host.py`) that loads `/opt/gpustack/engine-plugin` (`ForgeEnginePlugin/v1`) and forwards `/probe`, `/apply-artifact`, `/revert-artifact`, and `/diagnostics` requests directly to `forgevo-plugin` (returning clean no-op/unsupported status if no `forgevo` plugin is mounted).
   - Delete all duplicated Forger measurement, verification, dtype-registry, and engine-op-hook code from `gpustack-operator/engine-sentinel` (`forge_verifier.py` 12,782 lines, `forge_baseline.py`, `dtype_quant_registry.py`, Forger-specific `vllm/` & `sglang/` op hooks, `fx_observer.py`, `probe.py` kernel-capture logic) once Pillar 2 lands in `forgevo` and `sandbox.go` switches over.
   - **Acceptance Criteria (1B)**:
     - `gpustack-operator/engine-sentinel` shrinks from >40,000 lines to a lean `< 6,000`-line generic serving/plugin host with zero `torch.cuda`/HIP/Inductor/vLLM-IrOp/SGLang-MoE op logic.
     - Non-Forger `ModelDeployment` features (pause/resume, drain, readiness, Goodput) continue passing 100% without any `forgevo` image present.

3. **Feature 1C — Go Controller Closed-Loop Invariants (`VerificationFailed` Feedback + `N = 2` Circuit Breaker + PromQL CI Gate)**
   - **PromQL ↔ Exporter Contract CI Gate**: Deterministic Go test (`model_deployment_forger_dashboard_contract_test.go`) parsing `deploy/gpustack-operator/chart/files/dashboards/forger-live-observability.json` and asserting 100% of `gpustack_forger_*` metrics and label matchers exist in registered Prometheus collectors (guards `#1078`).
   - **`VerificationFailed` Structured Feedback**: Persist structured verifier failures (`localKernelKey`, `opFamily`, `normalizedFailureClass`, truncated reason) into `LastPostDeployFeedback` and inject into Gen N+1 `ForgeRequest`.
   - **`N = 2` Consecutive-Failure Circuit Breaker**: Track consecutive identical `(localKernelKey, normalizedFailureClass)` failures per role (max 32 entries, scoped to `(operatorImageDigest, forgevoImageDigest)`). At `>= maxConsecutiveOpFailures` (default `2`), emit `KernelOpCircuitBroken` Event and inject `localKernelKey` into `ForgeRequest.excludedKernelKeys`; auto-clear when image digests change.
   - **Acceptance Criteria (1C)**:
     - Replaying 5 identical `rmsnorm` `VerificationFailed` generations trips `KernelOpCircuitBroken` after failure #2 and excludes `rmsnorm` in Gen-3+.
     - Renaming or dropping any metric/label used in `forger-live-observability.json` fails `go test` in `< 5s`.
     - All CRD changes are strictly additive and pass `make generate` + `API/verify-generated`.

#### Pillar 2: Autonomous `forgevo` Measurement, Verification & Engine Runtime (100% Owned in `gpustack/forgevo`)

1. **Feature 2A — `python/forgevo-measure/` (Unified Internal Measurement & Dtype Core)**
   - Single pure-Python package inside `gpustack/forgevo` (`dependencies = []`, stdlib + runtime `torch`) with clean platform-specific sub-modules (`cuda.py`, `rocm.py`, `common.py`) so NVIDIA CUDA and AMD ROCm can each be tuned freely without cross-contamination:
     - `measurement_contract.py` (`MEASUREMENT_CONTRACT_V1_SHA256`, timing modes, LLC flush bounds, anchor constants).
     - `timing_harness.py` (`cold_l2_graph`, `hot_l2_graph`, `graph`, `eager` timers; stream sync `wait_stream(default_stream)`; ROCm graph capture fallback; `uint8` `ones` LLC flush).
     - `clock_wakeup.py` & `calibration_anchor.py` (single implementation used by baseline, eval_worker, and verifier — **ruler drift structurally impossible**).
     - `dtype_quant_registry.py` (single canonical registry replacing duplicate copies in `forgevo-eval` and `forgevo-plugin`).
   - **Acceptance Criteria (2A)**:
     - `forgevo-eval`, `forgevo-verifier`, and `forgevo-plugin` all import exclusively from `forgevo_measure`; `>= 95%` branch/line coverage; `14+6` Cython lock preserved.

2. **Feature 2B — `python/forgevo-verifier/` (Modular Baseline, Seccomp Verifier & `--selftest`)**
   - Clean, modular package inside `gpustack/forgevo` (each module `<= 1,500` lines, replacing the old 12,782-line monolith):
     - `baseline.py` (`python3 -m forgevo_verifier baseline` — clean-engine `engine-baselines.json` + calibration anchor).
     - `child_rpc.py` (seccomp-isolated worker subprocess, JSON-line RPC with pure wall-clock bracket and post-response `clear_timers`).
     - `correctness.py` (numerical tolerances, guard canaries, rotating-pointer aliasing).
     - `admissibility.py` (probed traffic-mass coverage conservation + `verify_dispatch_admissibility` dry-run).
     - `runner.py` (`python3 -m forgevo_verifier verify` — emits wire-compatible `verification-report.json`).
     - `selftest.py` (`python3 -m forgevo_verifier selftest --require-gpu --json` — **5-case real-GPU synthetic matrix**: ultra-fast non-mutable `~2–5 us` in `cold_l2_graph` + `hot_l2_graph`, medium GEMM, mutable in-place, 4 adversarial cheaters, and baseline-vs-eval cross-process ruler parity check; runs in `<= 90s`, `$0` LLM).
   - **Acceptance Criteria (2B)**:
     - `selftest` exits `0` in `<= 90s` (`$0` LLM) on real CUDA (`sm_90`) and ROCm (`gfx942`) GPUs, and fails closed if any positive kernel fails or any cheater passes.
     - `baseline` and `verify` emit byte-for-byte schema-valid `gpustack-forge-baseline/v1` and `verification-report.json` accepted by `gpustack-operator`.

3. **Feature 2C — Autonomous `python/forgevo-plugin/` (100% Engine Probing, FX Observation, Dispatch & `parity_smoke`)**
   - Absorbs all engine-specific probing (`CaptureUnit` recording, `fx_graphs` post-grad capture, `compilation_config` export), `vLLM` (`0.36+` `IrOpPriorityConfig` / `vllm.ir.op.IrOpInplace` handling), `SGLang` (`1.0+` FP8 MoE & `moe_fused_block`), and kernel loading/dispatch (`device_aot` / `python_source`) into `forgevo-plugin` — staged from `pack/forgevo/Dockerfile` into `/opt/gpustack/engine-plugin`.
   - Provides `python3 -m forgevo_plugin.parity_smoke --engine {vllm|sglang} --require-gpu --json` (`<= 180s`, `$0` LLM, `--load-format dummy` zero weight download) asserting:
     $$\text{admissible\_offline}(op) = \text{True} \iff \Delta \text{applicable\_invocations}(op) > 0$$
     for every captured `opFamily`.
   - **Acceptance Criteria (2C)**:
     - Upgrading `vLLM` or `SGLang` or adding a new engine adapter requires changes **only inside `gpustack/forgevo`**; `gpustack-operator` stays untouched.
     - `parity_smoke` catches offline-vs-live split-brain (e.g., `vLLM 0.36` `IrOp` native lowering) in `< 3 min` with `$0` LLM spend.

---

### Notes / Constraints / Caveats

- **Golden Rules 1–3**: Preserve all proven hardware invariants during migration (`wait_stream(default_stream)` `#1080`, `512 MiB` `uint8` `ones` LLC flush & warmup discard `#1081`, post-response `clear_timers` & `hot_l2_graph` overhead calibration `#1088`, closed-loop admissibility `#1086`/`#194`, `CanarySLOInconclusive` feedback `#1087`).
- **Clean Cutover (No Legacy Dual-Version Matrix)**: Because the explicit goal is clean decoupling rather than supporting cross-version legacy shims, once `forgevo-verifier` + `forgevo-plugin` bundle staging is wired in `gpustack-operator`, remove the legacy duplicated `forge_verifier.py` / `forge_baseline.py` / `dtype_quant_registry.py` code from `gpustack-operator` cleanly in the Contract task (`T7`) instead of maintaining two measurement engines in parallel.
- **Staging & Security**: `pack/forgevo/Dockerfile` stages pure-Python `forgevo_measure`, `forgevo_verifier`, and `forgevo_plugin` unpacked into `/opt/gpustack/engine-plugin` (zero pip installs at Pod startup; PSA `baseline` + `readOnlyRootFilesystem: true` + `/tmp`-only caches).

### Boundaries

- **Always:** Keep `gpustack-operator` strictly GPU-agnostic and engine-agnostic; keep `forgevo` balanced across NVIDIA CUDA and AMD ROCm and across `vLLM` and `SGLang`; keep CRD changes additive with `make generate` verified; gate cloud E2E behind `selftest` (`$0` LLM); sign every commit with DCO (`git commit -s`).
- **Ask first:** Before breaking wire JSON schemas (`gpustack-forge-baseline/v1`, `gpustack-forge-dispatch/v2`, `verification-report.json`, `ForgeEnginePlugin/v1`) or changing cloud GPU E2E budget ceilings.
- **Never:** Re-introduce CUDA/ROCm timing logic or `vLLM`/`SGLang` op-lowering hooks into `gpustack-operator`; weaken seccomp or anti-cheating verifier gates; mount `forge-engine-plugin` writable inside `forge-runner` or `forge-verifier`.

### Risks and Mitigations

- **Risk**: Security regression if `forge-runner` could overwrite `forgevo_verifier` before `forge-verifier` runs -> **Mitigation**: `stage-engine-plugin` runs strictly before `forge-runner`, and `forge-engine-plugin` is mounted `readOnly: true` in `forge-baseline`, `forge-runner`, and `forge-verifier` (asserted by Go unit test on `BuildSandboxPod`).
- **Risk**: Staging `forgevo_measure` + `forgevo_verifier` + `forgevo_plugin` bloats the `emptyDir` or breaks `readOnlyRootFilesystem: true` -> **Mitigation**: All three are pure Python (`< 10 MiB` total unpacked), write bytecode only to `/tmp` (or run with `PYTHONDONTWRITEBYTECODE=1`), and require zero native `.so` compilation at stage time.
- **Risk**: Waiting for full decoupling before running Round 9 MI300X delays AMD `SLO: MET` -> **Mitigation**: Execute **T1 (`selftest`) + T2 (PromQL CI)** immediately (fast, standalone), allowing Round 9 MI300X to proceed as soon as desired while the full decoupling (`T4–T8`) lands cleanly right after (or run Round 9 directly on the decoupled stack if preferred).

---

## Design Details

### Build & Test Environment

- **Local Development & CI**: Local macOS/Linux checkouts of `gpustack/gpustack-operator` (`go`, `uv`, `ruff`, `pytest`) and `gpustack/forgevo` (`node`, `pnpm`, `.venv/bin/pytest`, `ruff`, `hugo`), plus GitHub Actions PR runners (`ubuntu-24.04`, `ubuntu-24.04-arm`).
- **Hardware-in-the-Loop (HIL)**: On-demand single-GPU CUDA (`sm_90`) and ROCm (`gfx942`) containers (`$0` LLM spend).

### Commands

In `gpustack/gpustack-operator`:
```bash
make generate
make lint
go test -v ./api/worker/... ./pkg/modelforger/... ./pkg/worker/controllers/worker/...
(cd engine-sentinel/python && uv run ruff check && uv run ruff format --check && uv run pytest -q)
```

In `gpustack/forgevo`:
```bash
make build
make lint
make test
make site check
make package -- --dry-run

# Layer-2.5 Zero-LLM Real-GPU Gates (inside CUDA or ROCm container with 1 GPU, $0 LLM)
python3 -m forgevo_verifier selftest --require-gpu --json
python3 -m forgevo_plugin.parity_smoke --engine vllm --require-gpu --json
```

### Project Structure

- `gpustack/gpustack-operator` (Single Stable Version):
  - `pkg/modelforger/sandbox.go` (mounts `:ro` `forge-engine-plugin` from `forgevo` image and invokes `forgevo_verifier` `baseline`/`verify` entrypoints)
  - `pkg/modelforger/schema.go` (stable JSON wire validation: `ForgeRequest`, `engine-baselines.json`, `dispatch-manifest.json`, `verification-report.json`)
  - `api/worker/v1alpha1/model_deployment_forger.go` (additive `VerificationFailed` feedback & `N = 2` circuit-breaker fields)
  - `pkg/worker/controllers/worker/model_deployment_forger_{phases,slo,metrics}.go`, `model_deployment_kernel.go`, `model_deployment_forger_dashboard_contract_test.go`
  - `engine-sentinel/python/gpustack_engine_sentinel/` (lean generic host: `server.py`, `goodput_observer.py`, `plugin_host.py`, `protocol.py` — Forger measurement/verifier/engine-op monolith deleted in T7)
- `gpustack/forgevo` (Autonomous Per-Arch / Per-Engine Runtime):
  - `python/forgevo-measure/` (`measurement_contract.py`, `timing_harness.py`, `cuda.py`, `rocm.py`, `clock_wakeup.py`, `calibration_anchor.py`, `dtype_quant_registry.py`)
  - `python/forgevo-verifier/` (`__main__.py`, `baseline.py`, `child_rpc.py`, `correctness.py`, `admissibility.py`, `runner.py`, `selftest.py`)
  - `python/forgevo-plugin/` (complete engine probing, FX observation, `vLLM`/`SGLang` adapters & `IrOp` dispatch, `kernel_loader.py`, `device_launcher.py`, `parity_smoke.py`)
  - `python/forgevo-eval/` (imports `forgevo_measure` directly — zero duplicate timing/dtype code)
  - `pack/forgevo/Dockerfile` (packages `forgevo_measure` + `forgevo_verifier` + `forgevo_plugin` cleanly into `/opt/gpustack/engine-plugin`)

### Code Style

Follow strict Python typing (`from __future__ import annotations`, keyword-only arguments, fail-closed `RuntimeError` prefixes, `ruff` formatting, `>= 95%` coverage in `forgevo`) and Go controller-runtime additive schema conventions (`+k8s:validation:maxItems`, explicit protobuf tags, table-driven unit tests).

```python
# Stable ForgeRuntime/v1 CLI invocation staged :ro from the forgevo image:
#   PYTHONPATH=/var/run/gpustack/forge/plugin python3 -m forgevo_verifier baseline ...
#   PYTHONPATH=/var/run/gpustack/forge/plugin python3 -m forgevo_verifier verify ...
#   PYTHONPATH=/var/run/gpustack/forge/plugin python3 -m forgevo_verifier selftest --require-gpu --json
```

### Implementation Plan

> Prerequisite (Phase 0, in flight): `gpustack/gpustack-operator#1086` (merged), `#1087` (merged), `#1088` (`hot_l2_graph` wall-clock fix), and `gpustack/forgevo#194` (`PR-FG-1`).

#### Phase 1 — Go Control-Plane Hardening (Independent, Parallel-Ready in `gpustack-operator`)

- [x] **T1 - Add Grafana PromQL-to-Exporter dashboard contract CI gate**
      Blocked by: None
      Owns: `gpustack-operator:pkg/worker/controllers/worker/model_deployment_forger_dashboard_contract_test.go`
      Acceptance: Parses `deploy/gpustack-operator/chart/files/dashboards/forger-live-observability.json`, extracts every `gpustack_forger_*` metric and label matcher (including Panel 304), asserts 100% presence against registered Prometheus collectors, and includes a negative drift test failing with panel ID and missing symbol.
      Verify: `go test -v -run TestForgerDashboardPromQLContract ./pkg/worker/controllers/worker/... && make lint`

- [x] **T2 - Add `VerificationFailed` structured feedback and `N = 2` `(localKernelKey, failureClass)` circuit breaker**
      Blocked by: None
      Owns: `gpustack-operator:api/worker/v1alpha1/model_deployment_forger.go`, `gpustack-operator:api/worker/**`, `gpustack-operator:pkg/modelforger/schema.go`, `gpustack-operator:pkg/modelforger/schema_test.go`, `gpustack-operator:pkg/worker/controllers/worker/model_deployment_forger_phases.go`, `gpustack-operator:pkg/worker/controllers/worker/model_deployment_forger_slo.go`, `gpustack-operator:pkg/worker/controllers/worker/model_deployment_kernel.go`, `gpustack-operator:pkg/worker/controllers/worker/model_deployment_forger_circuit_breaker_test.go`
      Gate: review
      Acceptance: Additive CRD fields (`maxConsecutiveOpFailures` default `2`, `consecutiveOpFailures` max 32 entries, `VerificationFailed` verdict in `LastPostDeployFeedback`, `excludedKernelKeys` in `ForgeRequest`); replaying 5 identical `rmsnorm` `VerificationFailed` generations trips `KernelOpCircuitBroken` after failure #2 and excludes `rmsnorm` in Gen-3+; changing image digests auto-resets circuit breaker; `make generate` produces zero diff.
      Verify: `make generate && make lint && go test -v ./api/worker/... ./pkg/modelforger/... ./pkg/worker/controllers/worker/...`

#### Phase 2 — Autonomous `forgevo` Measurement, Verification & Engine Runtime (All inside `gpustack/forgevo`)

- [ ] **T3 - Create `python/forgevo-measure/` with independent CUDA/ROCm modules and unify `forgevo-eval` & `forgevo-plugin`**
      Status note: routed to `gpustack/forgevo`.
      Blocked by: None (rebase on `forgevo#194`)
      Owns: `forgevo:python/forgevo-measure/**`, `forgevo:python/forgevo-eval/**`, `forgevo:python/forgevo-plugin/forgevo_plugin/dtype_quant_registry.py`, `forgevo:tests/python/measure/**`, `forgevo:Makefile`
      Gate: review
      Acceptance: Pure-Python `forgevo-measure` (`cuda.py`, `rocm.py`, `timing_harness.py`, `clock_wakeup.py`, `calibration_anchor.py`, `measurement_contract.py`, canonical `dtype_quant_registry.py`) replaces all duplicated timing/anchor/dtype code across `forgevo-eval` and `forgevo-plugin`; `MEASUREMENT_CONTRACT_V1_SHA256`, `14+6` Cython lock, and `>= 95%` branch/line coverage remain 100% green.
      Verify: `make build && make lint && make test`

- [ ] **T4 - Create modular `python/forgevo-verifier/` (`baseline`, `verify`, and 5-case real-GPU `selftest`)**
      Status note: routed to `gpustack/forgevo`.
      Blocked by: T3
      Owns: `forgevo:python/forgevo-verifier/**`, `forgevo:tests/python/verifier/**`, `forgevo:pack/forgevo/Dockerfile`
      Gate: review
      Acceptance: Modular `forgevo_verifier` (`baseline.py`, `child_rpc.py`, `correctness.py`, `admissibility.py`, `runner.py`, `selftest.py`, each `<= 1,500` lines) uses `forgevo_measure` directly, includes `#1080`/`#1081`/`#1086`/`#1088` invariants, emits wire-valid `gpustack-forge-baseline/v1` and `verification-report.json`, provides `python3 -m forgevo_verifier selftest --require-gpu --json` (5-case positive + 4 adversarial cheaters), and is staged into `/opt/gpustack/engine-plugin` in `pack/forgevo/Dockerfile`; `>= 95%` coverage.
      Verify: `make lint && make test python && make package -- --dry-run`

- [ ] **T5 - Consolidate 100% of engine probing, FX observation, `vLLM`/`SGLang` dispatch, and `parity_smoke` inside `python/forgevo-plugin/`**
      Status note: routed to `gpustack/forgevo`.
      Blocked by: T3
      Owns: `forgevo:python/forgevo-plugin/**`, `forgevo:tests/python/plugin/**`
      Gate: review
      Acceptance: `forgevo-plugin` autonomously owns probe capture (`CaptureUnit`, post-grad `fx_graphs`, `compilation_config`), `kernel_loader`, `device_launcher`, `vLLM` (including `0.36` `IrOp` handling) and `SGLang` hooks/dispatch, plus `python3 -m forgevo_plugin.parity_smoke --engine {vllm|sglang} --require-gpu --json` asserting offline admissibility == live `applicable_invocations > 0`; `>= 95%` coverage.
      Verify: `make lint && make test python`

#### Phase 3 — Thin Wire Cutover & Monolith Removal in `gpustack-operator` (Freeze Operator to One Stable Version)

- [x] **T6 - Switch `ForgeSandbox` (`sandbox.go`) and `engine-sentinel` (`plugin_host.py`) to delegate 100% to `:ro`-staged `forgevo` runtime**
      Blocked by: T4, T5
      Owns: `gpustack-operator:pkg/modelforger/sandbox.go`, `gpustack-operator:pkg/modelforger/sandbox_test.go`, `gpustack-operator:engine-sentinel/python/gpustack_engine_sentinel/{plugin_host.py,server.py,protocol.py}`, `gpustack-operator:engine-sentinel/python/tests/test_plugin_host.py`
      Gate: review
      Acceptance: `stage-engine-plugin` stages `/opt/gpustack/engine-plugin` from `spec.sandbox.runner.image` and mounts it `readOnly: true` in `forge-baseline`, `forge-runner`, `forge-verifier`, and serving pods; `forge-baseline` and `forge-verifier` invoke `python3 -m forgevo_verifier {baseline|verify}`; `engine-sentinel` delegates `/probe`, `/apply-artifact`, `/revert-artifact`, and `/diagnostics` to `forgevo_plugin` over `ForgeEnginePlugin/v1`; unit tests assert `:ro` mount security invariant.
      Verify: `go test -v ./pkg/modelforger/... && (cd engine-sentinel/python && uv run pytest -q tests/test_plugin_host.py) && make lint`

- [x] **T7 - Contract: Remove legacy duplicated Forger measurement, verifier, dtype-registry, and engine-op code from `gpustack-operator/engine-sentinel`**
      Blocked by: T6
      Owns: `gpustack-operator:engine-sentinel/python/gpustack_engine_sentinel/**`, `gpustack-operator:engine-sentinel/python/tests/**`, `gpustack-operator:docs/reference/model-deployment-forger-internals.md`
      Gate: review
      Acceptance: Delete duplicated `forge_verifier.py` (12,782 lines), `forge_baseline.py`, `dtype_quant_registry.py`, and Forger-only `vllm/`/`sglang/` op hooks from `gpustack-operator/engine-sentinel`; keep ONLY lean serving lifecycle controls (ASGI pause gate, readiness latch, PreStop drain, Goodput observer, generic `ForgeEnginePlugin/v1` host); all remaining `gpustack-operator` Go + Python tests, `make lint`, and `Docs/check` pass cleanly.
      Verify: `make lint && go test ./pkg/modelforger/... ./pkg/worker/controllers/worker/... && (cd engine-sentinel/python && uv run ruff check && uv run pytest -q)`

- [ ] **T8 - Wire mandatory Layer-2.5 `selftest` & `parity_smoke` gates into `forgevo-e2e` and operations docs**
      Status note: routed to `gpustack/forgevo`.
      Blocked by: T4, T5, T6
      Owns: `forgevo:.agents/skills/forgevo-e2e/SKILL.md`, `forgevo:docs/operations/**`, `forgevo:docs/reference/architecture.md`, `forgevo:docs/README.md`
      Acceptance: `forgevo-e2e` runs `python3 -m forgevo_verifier selftest --require-gpu --json` (`<= 90s`, `$0` LLM) before enabling `Active` forging; architecture & operations docs reflect the decoupled single-version operator boundary; `make lint docs && make site check` pass cleanly.
      Verify: `make lint docs && make site check`

---

### Test Plan

[x] I/we understand the owners of the involved components may require updates to existing tests to make this code solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates
- Merge in-flight Phase 0 PRs (`forgevo#194` and `gpustack-operator#1088`) before starting T3/T4 so all latest admissibility and `hot_l2_graph` invariants carry straight into `forgevo-measure` and `forgevo-verifier`.
- Keep CPU mock unit tests tagged `OFFLINE_SIMULATION_ONLY` and separate from `--require-gpu` hardware certification runs.

#### Unit tests
- `gpustack-operator:pkg/worker/controllers/worker/model_deployment_forger_dashboard_contract_test.go`: `2027-01-01` - `100%` of `gpustack_forger_*` metrics & labels in `forger-live-observability.json` verified + negative drift test (T1).
- `gpustack-operator:pkg/worker/controllers/worker/model_deployment_forger_circuit_breaker_test.go`: `2027-01-01` - full state-machine coverage of `VerificationFailed` feedback, `N = 2` circuit breaker, 5-gen Round 8A replay guard, and digest reset (T2).
- `forgevo:tests/python/measure/`: `2027-01-01` - `>= 95%` branch/line coverage across CUDA/ROCm timing harnesses, clock wakeup, anchors, and canonical `dtype_quant_registry` (T3).
- `forgevo:tests/python/verifier/`: `2027-01-01` - `>= 95%` branch/line coverage of `baseline`, `child_rpc`, `correctness`, `admissibility`, `runner`, and `selftest` (positive + 4 adversarial cheaters) (T4).
- `forgevo:tests/python/plugin/`: `2027-01-01` - `>= 95%` branch/line coverage of autonomous probe, FX observer, `vLLM` (`0.36` `IrOp`) & `SGLang` dispatch, and `parity_smoke` mismatch detection (T5).
- `gpustack-operator:pkg/modelforger/sandbox_test.go` & `engine-sentinel/python/tests/test_plugin_host.py`: `2027-01-01` - verifies `readOnly: true` mount of `forge-engine-plugin` in `forge-baseline`/`forge-runner`/`forge-verifier`, wire schema enforcement, and standalone non-Forger fallback (T6, T7).

#### Integration tests
- Cross-repo golden wire fixtures (`forgevo` `tests/ts/contracts/measurement-contract-conformance.test.ts` + `gpustack-operator` `pkg/modelforger/golden_output_fixture_test.go`) confirming byte-compatible `engine-baselines.json`, `dispatch-manifest.json`, and `verification-report.json` with zero Python/measurement code shared between repos.
- Full CI suites on both repos (`gpustack-operator`: `make generate`, `make lint`, `Test/unit` amd64+arm64, `Test/engine-sentinel-python`, `CI/wheel`, `CI/image`; `forgevo`: `make build`, `make lint`, `make test`, `make site check`, `CI/image-{cuda,rocm,kb}`).

#### e2e tests
- **Layer-2.5 Real-GPU `forgevo_verifier selftest` (`<= 90s`, `$0` LLM)**: Executed on real NVIDIA CUDA (`sm_90`) and AMD ROCm (`gfx942`) containers; must pass all 5 cases (positive + 4 cheaters) before forging.
- **Layer-2.5 Real-Engine `forgevo_plugin.parity_smoke` (`<= 180s`, `$0` LLM)**: Executed on `gpustack/runner:rocm10.1-vllm0.36.0` and `gpustack/runner:cuda*-sglang1.0.1` with dummy weights; must prove zero offline-vs-live dispatch split-brain.
- **Full Cloud GPU E2E Certification (AMD MI300X `vLLM 0.36.0` + NVIDIA H200 `SGLang 1.0.1`)**: Executed with the single stable `gpustack-operator` image paired with per-arch `forgevo` images (`-rocm10.1` / `-cuda*`), verifying `SLO: MET`, Step 3 zero-restart `ObserveOnly` candidate `verify-suite`, archival, and verified `status: "terminated"` teardown.

---

## Alternatives

1. **Publish a shared `forgevo-measure` wheel and pin its version inside `gpustack-operator`**
   - *Rejected*: Still forces a `gpustack-operator` rebuild and release every time CUDA/ROCm timing or dtype metadata changes, violating the core goal of a single stable `gpustack-operator` release.
2. **Keep `forge-verifier` and `vllm/`/`sglang/` hooks inside `gpustack-operator` and only split `forge_verifier.py` into smaller files**
   - *Rejected*: Improves readability only while keeping `gpustack-operator` permanently coupled to every `vLLM`, `SGLang`, `CUDA`, and `ROCm` update.
3. **Run `forge-verifier` inside the `forge-runner` container without staging**
   - *Rejected*: Violates clean-engine verification isolation (the verifier must run inside the serving engine container so reference baselines and live kernel loading use the exact serving runtime libraries, while keeping `/var/run/gpustack/forge/plugin` read-only and separate from untrusted `/forge-output`).

---

## Open Questions

None — architectural goal ("single stable `gpustack-operator`, 100% autonomous `forgevo` measurement/verification/engine runtime, no cross-version compatibility layer") and control-plane invariants (`N = 2` circuit breaker, PromQL CI gate) are locked.
