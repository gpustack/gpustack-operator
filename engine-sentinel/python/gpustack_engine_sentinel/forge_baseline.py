"""Fail-open pre-runner clean-engine per-bucket baseline generator for ForgeSandbox.

Pure standard library at module import time. Executes inside the clean serving-engine
image before forge-runner using the same cold_l2_graph timing driver as forge_verifier,
writes gpustack-forge-baseline/v1 atomically to GPUSTACK_FORGE_BASELINE_FILE, cleans its
isolated /tmp/forge-baseline-* compiler caches before exit, and always exits 0 so
partial or degraded calibration never blocks forge-runner.
"""

from __future__ import annotations

import argparse
import contextlib
import gc
import json
import math
import os
import shutil
import statistics
import sys
import time
from pathlib import Path
from typing import Any

from gpustack_engine_sentinel import forge_verifier as fv
from gpustack_engine_sentinel.plugin_host import LoadedEnginePlugin, load_engine_plugin
from gpustack_engine_sentinel.probe import parse_local_kernel_key
from gpustack_engine_sentinel.protocol import (
    AMORTIZED_HOT_GRAPH_REPS,
    DEFAULT_FORGE_BASELINE_FILE,
    DEFAULT_FORGE_BASELINE_TIMEOUT_SECONDS,
    ENV_FORGE_BASELINE_FILE,
    ENV_FORGE_BASELINE_TIMEOUT_SECONDS,
    FORGE_BASELINE_SCHEMA_VERSION,
    MEASUREMENT_CONTRACT_VERSION,
    is_hot_l2_eligible,
)
from gpustack_engine_sentinel.tensor_compare import resolve_verifier_device

DEFAULT_BASELINE_WARMUP_ITERS = 10
DEFAULT_BASELINE_BENCH_ITERS = 30
MIN_BASELINE_TIMEOUT_SECONDS = 5.0
MAX_BASELINE_TIMEOUT_SECONDS = 300.0
MIN_PER_KEY_BASELINE_SLICE_SECONDS = 25.0
BASELINE_SCRATCH_DIRS: tuple[str, ...] = (
    "/tmp/forge-baseline-triton",
    "/tmp/forge-baseline-inductor",
    "/tmp/forge-baseline-cache",
)


def canonical_bucket_key(axes: dict[str, Any]) -> str:
    """Format a workload axes dict as sorted 'axis=val,axis2=val2' matching Go CanonicalBucketKey."""
    if not isinstance(axes, dict) or not axes:
        return "default"
    parts: list[str] = []
    for key in sorted(axes):
        name = str(key).strip()
        if not name:
            continue
        val = axes[key]
        if isinstance(val, bool) or not isinstance(val, int):
            continue
        parts.append(f"{name}={val}")
    return ",".join(parts) if parts else "default"


def _resolve_timeout_seconds(override: float | None = None) -> float:
    raw_val: Any = override
    if raw_val is None:
        env_raw = os.environ.get(ENV_FORGE_BASELINE_TIMEOUT_SECONDS, "").strip()
        if env_raw:
            try:
                raw_val = float(env_raw)
            except ValueError:
                raw_val = DEFAULT_FORGE_BASELINE_TIMEOUT_SECONDS
        else:
            raw_val = DEFAULT_FORGE_BASELINE_TIMEOUT_SECONDS
    try:
        parsed = float(raw_val)
    except (TypeError, ValueError):
        parsed = DEFAULT_FORGE_BASELINE_TIMEOUT_SECONDS
    if not math.isfinite(parsed):
        parsed = DEFAULT_FORGE_BASELINE_TIMEOUT_SECONDS
    return max(MIN_BASELINE_TIMEOUT_SECONDS, min(MAX_BASELINE_TIMEOUT_SECONDS, parsed))


def _compute_key_deadline(now: float, deadline: float, remaining_keys: int) -> float:
    """Return a fair per-key deadline so one slow key cannot starve later keys."""
    if remaining_keys <= 1:
        return deadline
    remaining = max(0.0, deadline - now)
    fair_share = remaining / remaining_keys
    # Preserve a 25s cold-JIT floor when budget allows, capped at half the remaining
    # time so one slow key cannot exhaust 100% of the session budget.
    slice_budget = max(
        fair_share,
        min(remaining * 0.5, MIN_PER_KEY_BASELINE_SLICE_SECONDS),
    )
    return min(deadline, now + slice_budget)


def _configure_isolated_scratch_dirs(
    scratch_dirs: tuple[str, ...] = BASELINE_SCRATCH_DIRS,
) -> dict[str, str | None]:
    saved_env: dict[str, str | None] = {}
    env_keys = ("TRITON_CACHE_DIR", "TORCHINDUCTOR_CACHE_DIR", "XDG_CACHE_HOME")
    if len(scratch_dirs) >= 3:
        for idx, env_key in enumerate(env_keys):
            saved_env[env_key] = os.environ.get(env_key)
            os.environ[env_key] = scratch_dirs[idx]
    for path_str in scratch_dirs:
        with contextlib.suppress(OSError):
            os.makedirs(path_str, exist_ok=True)
    return saved_env


def _restore_scratch_env(saved_env: dict[str, str | None]) -> None:
    for env_key, prev_val in saved_env.items():
        if prev_val is None:
            os.environ.pop(env_key, None)
        else:
            os.environ[env_key] = prev_val


def _cleanup_isolated_scratch_dirs(
    scratch_dirs: tuple[str, ...] = BASELINE_SCRATCH_DIRS,
) -> None:
    for path_str in scratch_dirs:
        with contextlib.suppress(OSError):
            shutil.rmtree(path_str, ignore_errors=True)


def _write_baseline_atomic(dest: Path, payload: dict[str, Any]) -> None:
    dest.parent.mkdir(parents=True, exist_ok=True)
    tmp = dest.parent / f".{dest.name}.tmp.{os.getpid()}"
    encoded = (
        json.dumps(
            fv._sanitize_json_value(payload),
            indent=2,
            sort_keys=True,
            allow_nan=False,
        )
        + "\n"
    )
    tmp.write_text(encoded, encoding="utf-8")
    os.replace(tmp, dest)


def _select_workloads_for_key(
    key: str,
    capture_unit: dict[str, Any],
    workloads_by_def: dict[str, list[dict[str, Any]]],
    definitions: dict[str, dict[str, Any]],
) -> list[dict[str, Any]]:
    candidates: list[dict[str, Any]] = []
    if key in workloads_by_def:
        candidates.extend(workloads_by_def[key])
    else:
        for def_name, def_obj in definitions.items():
            if str(def_obj.get("local_kernel_key") or "").strip() == key:
                candidates.extend(workloads_by_def.get(def_name, []))
    if not candidates:
        cu_def = str(capture_unit.get("definition") or "").strip()
        if cu_def and cu_def in workloads_by_def:
            candidates.extend(workloads_by_def[cu_def])

    deduped: list[dict[str, Any]] = []
    seen_buckets: set[str] = set()
    for wl in candidates:
        raw_axes = wl.get("axes")
        axes = dict(raw_axes) if isinstance(raw_axes, dict) else {}
        bkey = canonical_bucket_key(axes)
        if bkey in seen_buckets:
            continue
        seen_buckets.add(bkey)
        deduped.append({"axes": axes, "bucket_key": bkey})
    if not deduped:
        deduped.append({"axes": {}, "bucket_key": "default"})
    return deduped


def _measure_single_key(
    *,
    torch_mod: Any,
    device: str,
    plugin: LoadedEnginePlugin,
    key: str,
    capture_unit: dict[str, Any],
    workloads: list[dict[str, Any]],
    warmup_iters: int,
    bench_iters: int,
    deadline_monotonic: float,
    require_engine_native: bool = False,
    session_deadline_monotonic: float | None = None,
    remaining_keys: int = 1,
    is_first_key: bool = False,
    shared_l2_flush_buf: Any | None = None,
    shared_hot_lead_holder: list[Any] | None = None,
    llc_capacity_bytes: int | None = None,
) -> tuple[dict[str, Any], str]:
    parsed_key = parse_local_kernel_key(key, allow_capture_units=True)
    op_family = parsed_key["op_family"]
    capture_id = str(capture_unit.get("captureId") or "")

    ref_fn = plugin.build_stock_callable(capture_unit)
    if not callable(ref_fn):
        raise TypeError("plugin.build_stock_callable must return a callable")
    # Recompute per-key slice after build_stock_callable so one-time engine cold-import
    # latency is amortized across the session budget instead of starving key 0.
    post_import_now: float | None = None
    key_deadline_cap: float | None = None
    if session_deadline_monotonic is not None:
        post_import_now = time.monotonic()
        deadline_monotonic = _compute_key_deadline(
            post_import_now, session_deadline_monotonic, remaining_keys
        )
        if remaining_keys > 1:
            post_import_rem = max(0.0, session_deadline_monotonic - post_import_now)
            key_deadline_cap = min(
                session_deadline_monotonic,
                post_import_now + post_import_rem * 0.5,
            )
        else:
            key_deadline_cap = session_deadline_monotonic
    baseline_source, baseline_detail = fv.resolve_callable_baseline_source(ref_fn)
    try:
        fv.enforce_baseline_honesty(
            key,
            baseline_source,
            baseline_detail,
            require_engine_native=require_engine_native,
        )
    except ValueError as exc:
        rejected: dict[str, Any] = {
            "localKernelKey": key,
            "captureId": capture_id,
            "status": "failed",
            "baselineSource": baseline_source,
            "error": str(exc)[:256],
            "buckets": [],
        }
        if baseline_detail:
            rejected["baselineDetail"] = baseline_detail
        return rejected, ""

    cuda_mod = getattr(torch_mod, "cuda", None)
    has_cuda_graph = (
        cuda_mod is not None
        and callable(getattr(cuda_mod, "CUDAGraph", None))
        and callable(getattr(cuda_mod, "graph", None))
    )
    cu_mutable = bool(
        capture_unit.get("mutable") or capture_unit.get("has_in_place_mutation")
    )
    timing_mode, graph_reps, is_mutable = fv._select_parent_timing_policy(
        device=device,
        has_cuda_graph=has_cuda_graph,
        op_family=op_family,
    )
    is_mutable = is_mutable or cu_mutable
    if is_mutable:
        graph_reps = 1

    l2_flush_buf = (
        shared_l2_flush_buf
        if shared_l2_flush_buf is not None
        else (
            fv._allocate_l2_flush_buffer(torch_mod, device)
            if timing_mode == fv.TIMING_MODE_COLD_L2_GRAPH
            else None
        )
    )
    eff_llc_bytes = (
        int(llc_capacity_bytes)
        if llc_capacity_bytes is not None and int(llc_capacity_bytes) > 0
        else fv._resolve_device_llc_and_flush_bytes(torch_mod, device)[0]
    )
    hot_lead_holder = (
        shared_hot_lead_holder if shared_hot_lead_holder is not None else [None]
    )

    bucket_results: list[dict[str, Any]] = []
    entry_degraded = False
    for idx, wl in enumerate(workloads):
        if idx == 0 and is_first_key and key_deadline_cap is not None:
            bucket_deadline = max(deadline_monotonic, key_deadline_cap)
        else:
            bucket_deadline = deadline_monotonic
        if time.monotonic() >= bucket_deadline:
            entry_degraded = True
            bucket_results.append(
                {
                    "bucketKey": wl["bucket_key"],
                    "axes": wl["axes"],
                    "error": "baseline_timeout",
                }
            )
            continue
        # Construct timer per bucket so CUDA/HIP graph_cache does not hoard N_buckets input clones in VRAM.
        time_call: Any = None
        hot_timer: Any = None
        raw_inputs: Any = None
        args: Any = None
        try:
            time_call = fv._make_call_timer(
                torch_mod,
                device,
                mode=timing_mode,
                graph_reps=graph_reps,
                mutable=is_mutable,
                l2_flush_buf=l2_flush_buf,
                fail_closed_graph=False,
                check_empty_graph=False,
            )
            raw_inputs = plugin.generate_inputs(
                capture_unit,
                wl["axes"],
                stress_profile="normal",
                device=device,
                seed=1337 + idx,
            )
            args = fv._normalize_plugin_generated_inputs(raw_inputs, capture_unit)
            timed_out = False
            for _ in range(max(1, warmup_iters)):
                if time.monotonic() >= bucket_deadline:
                    timed_out = True
                    break
                if is_mutable:
                    warm_args = fv._clone_tensors(torch_mod, args)
                    ref_fn(*warm_args)
                    del warm_args
                else:
                    ref_fn(*args)
            samples_ms: list[float] = []
            host_samples_ms: list[float] = []
            last_out: Any = None
            if not timed_out:
                for _ in range(max(1, bench_iters)):
                    if time.monotonic() >= bucket_deadline:
                        timed_out = True
                        break
                    call_args = (
                        fv._clone_tensors(torch_mod, args) if is_mutable else args
                    )
                    ms, last_out = time_call(ref_fn, call_args)
                    samples_ms.append(float(ms))
                    host_samples_ms.append(
                        float(getattr(time_call, "last_host_enqueue_ms", 0.0))
                    )
            if hasattr(time_call, "clear_cache"):
                time_call.clear_cache()
            time_call = None
            if timed_out or not samples_ms:
                entry_degraded = True
                bucket_results.append(
                    {
                        "bucketKey": wl["bucket_key"],
                        "axes": wl["axes"],
                        "error": "baseline_timeout",
                    }
                )
                continue
            med_ms = float(statistics.median(samples_ms))
            bucket_entry: dict[str, Any] = {
                "bucketKey": wl["bucket_key"],
                "axes": wl["axes"],
                "latencyUs": round(med_ms * 1000.0, 4),
            }
            if device == "cuda" and host_samples_ms and med_ms > 0.0:
                med_host_ms = float(statistics.median(host_samples_ms))
                bucket_entry["hostBoundRatio"] = round(
                    med_host_ms / max(med_ms, 1e-9), 4
                )

            # Dual-regime Hot-L2 measurement on eligible buckets per contract v1.
            # Best-effort enrichment: any failure must preserve the measured cold-L2 entry.
            if (
                device == "cuda"
                and has_cuda_graph
                and timing_mode == fv.TIMING_MODE_COLD_L2_GRAPH
                and not is_mutable
            ):
                bucket_entry["effectiveRegime"] = "cold_l2"
                try:
                    w_bytes, w_static = (
                        fv._estimate_tensor_working_set_and_static_bytes(
                            args, output=last_out, capture_unit=capture_unit
                        )
                    )
                    if (
                        w_bytes > 0
                        and is_hot_l2_eligible(
                            working_set_bytes=w_bytes,
                            static_weight_bytes=w_static,
                            llc_capacity_bytes=eff_llc_bytes,
                            has_mutable_inputs=False,
                        )
                        and time.monotonic() < bucket_deadline
                    ):
                        if hot_lead_holder[0] is None:
                            hot_lead_holder[0] = fv._allocate_hot_l2_lead_buffer(
                                torch_mod, device
                            )
                        hot_timer = fv._make_call_timer(
                            torch_mod,
                            device,
                            mode=fv.TIMING_MODE_HOT_L2_GRAPH,
                            graph_reps=AMORTIZED_HOT_GRAPH_REPS,
                            mutable=False,
                            hot_lead_buf=hot_lead_holder[0],
                            fail_closed_graph=False,
                            check_empty_graph=False,
                        )
                        hot_samples_ms: list[float] = []
                        for _ in range(max(1, bench_iters)):
                            if time.monotonic() >= bucket_deadline:
                                break
                            hms, _ = hot_timer(ref_fn, args)
                            hot_samples_ms.append(float(hms))
                        if hasattr(hot_timer, "clear_cache"):
                            hot_timer.clear_cache()
                        hot_timer = None
                        if hot_samples_ms:
                            hot_med_ms = float(statistics.median(hot_samples_ms))
                            bucket_entry["hotL2LatencyUs"] = round(
                                hot_med_ms * 1000.0, 4
                            )
                            bucket_entry["effectiveRegime"] = "dual_cold_hot_l2"
                except Exception as exc:
                    if hot_timer is not None and hasattr(hot_timer, "clear_cache"):
                        with contextlib.suppress(Exception):
                            hot_timer.clear_cache()
                    hot_timer = None
                    bucket_entry["effectiveRegime"] = "cold_l2"
                    bucket_entry["hotL2Error"] = str(exc)[:128]
                    fv.LOGGER.debug(
                        "Hot-L2 enrichment failed for bucket %s: %s",
                        bucket_entry["bucketKey"],
                        exc,
                    )

            bucket_results.append(bucket_entry)
            # Recompute the remaining-bucket slice after a successful bucket 0 so
            # one-time cold JIT compilation does not snap buckets 1..N-1 back to an
            # already-expired initial deadline, while staying within key_deadline_cap.
            if (
                idx == 0
                and len(workloads) > 1
                and session_deadline_monotonic is not None
                and key_deadline_cap is not None
            ):
                post_bucket0_now = time.monotonic()
                if is_first_key or post_bucket0_now >= deadline_monotonic:
                    refreshed_deadline = _compute_key_deadline(
                        post_bucket0_now, session_deadline_monotonic, remaining_keys
                    )
                    deadline_monotonic = max(
                        deadline_monotonic,
                        min(key_deadline_cap, refreshed_deadline),
                    )
        except Exception as exc:
            entry_degraded = True
            bucket_results.append(
                {
                    "bucketKey": wl["bucket_key"],
                    "axes": wl["axes"],
                    "error": str(exc)[:256],
                }
            )
        finally:
            for t in (time_call, hot_timer):
                if t is not None and hasattr(t, "clear_cache"):
                    with contextlib.suppress(Exception):
                        t.clear_cache()
            del time_call, hot_timer, args, raw_inputs
            gc.collect()

    entry: dict[str, Any] = {
        "localKernelKey": key,
        "captureId": capture_id,
        "status": "degraded" if entry_degraded else "ok",
        "baselineSource": baseline_source,
        "buckets": bucket_results,
    }
    if baseline_detail:
        entry["baselineDetail"] = baseline_detail
    return entry, timing_mode


def run_forge_baseline(
    *,
    input_dir: Path | str = fv.DEFAULT_INPUT_DIR,
    output_path: Path | str | None = None,
    timeout_seconds: float | None = None,
    warmup_iters: int = DEFAULT_BASELINE_WARMUP_ITERS,
    bench_iters: int = DEFAULT_BASELINE_BENCH_ITERS,
    plugin: LoadedEnginePlugin | None = None,
    torch_mod: Any = None,
    scratch_dirs: tuple[str, ...] = BASELINE_SCRATCH_DIRS,
    require_engine_native_baseline: bool | None = None,
) -> dict[str, Any]:
    """Measure clean-engine per-bucket baselines fail-open and write gpustack-forge-baseline/v1."""
    fv.configure_rocm_no_intercept_env()
    started = time.monotonic()
    eff_timeout = _resolve_timeout_seconds(timeout_seconds)
    deadline = started + eff_timeout
    eff_require_native = fv._resolve_require_engine_native_baseline(
        require_engine_native_baseline
    )
    dest = Path(
        str(
            output_path
            if output_path is not None
            else (
                os.environ.get(ENV_FORGE_BASELINE_FILE, "").strip()
                or DEFAULT_FORGE_BASELINE_FILE
            )
        )
    )
    in_root = Path(input_dir)
    saved_env = _configure_isolated_scratch_dirs(scratch_dirs)

    report: dict[str, Any] = {
        "schemaVersion": FORGE_BASELINE_SCHEMA_VERSION,
        "measurementContractVersion": MEASUREMENT_CONTRACT_VERSION,
        "status": "ok",
        "timingMode": "unknown",
        "wallClockSeconds": 0.0,
        "entries": [],
    }
    affinity_res: dict[str, Any] = {"applied": False}
    try:
        forge_request = fv._load_forge_request(in_root)
        target_keys = [
            str(k).strip()
            for k in (forge_request.get("targetKernelKeys") or [])
            if str(k).strip()
        ]
        definitions = fv._load_definitions(in_root)
        workloads_by_def = fv._load_workloads(in_root)
        capture_units = fv._load_capture_units(in_root, forge_request)

        active_plugin = plugin if plugin is not None else load_engine_plugin()
        if active_plugin is None:
            report["status"] = "degraded"
            report["error"] = "ENGINE_PLUGIN_REQUIRED: no ForgeEnginePlugin/v1 staged"
            return report

        if torch_mod is None:
            import torch as _torch

            tmod: Any = _torch
        else:
            tmod = torch_mod
        device = resolve_verifier_device(tmod)

        session_l2_flush_buf: Any | None = None
        session_hot_lead_holder: list[Any] = [None]
        llc_capacity_bytes: int | None = None
        if device == "cuda":
            affinity_res = fv.apply_gpu_local_cpu_affinity(
                device_index=fv._resolve_active_cuda_device_index(tmod)
            )
            llc_capacity_bytes, l2_flush_bytes = fv._resolve_device_llc_and_flush_bytes(
                tmod, device
            )
            report["llcCapacityBytes"] = llc_capacity_bytes
            report["l2FlushBytes"] = l2_flush_bytes

        if target_keys and any(key in capture_units for key in target_keys):
            fv.run_gpu_clock_wakeup(
                tmod,
                device=device,
                deadline_monotonic=deadline,
            )
            cuda_mod = getattr(tmod, "cuda", None)
            has_cuda_graph = (
                device == "cuda"
                and cuda_mod is not None
                and callable(getattr(cuda_mod, "CUDAGraph", None))
                and callable(getattr(cuda_mod, "graph", None))
            )
            if has_cuda_graph:
                session_l2_flush_buf = fv._allocate_l2_flush_buffer(tmod, device)
            if device == "cuda":
                anchor = fv.measure_calibration_anchor(
                    tmod,
                    device=device,
                    l2_flush_buf=session_l2_flush_buf,
                    deadline_monotonic=deadline,
                )
                if anchor.get("status") == "ok":
                    report["calibrationAnchor"] = anchor

        any_failed = False
        entries: list[dict[str, Any]] = []
        observed_mode = ""
        for idx, key in enumerate(target_keys):
            now = time.monotonic()
            if now >= deadline:
                any_failed = True
                entries.append(
                    {
                        "localKernelKey": key,
                        "status": "failed",
                        "error": f"forge-baseline exceeded {eff_timeout:.1f}s timeout",
                        "buckets": [],
                    }
                )
                continue
            cu = capture_units.get(key)
            if cu is None:
                any_failed = True
                entries.append(
                    {
                        "localKernelKey": key,
                        "status": "failed",
                        "error": "CAPTURE_UNIT_MISSING",
                        "buckets": [],
                    }
                )
                continue
            wls = _select_workloads_for_key(key, cu, workloads_by_def, definitions)
            remaining_keys = sum(1 for k in target_keys[idx:] if k in capture_units)
            key_deadline = _compute_key_deadline(now, deadline, remaining_keys)
            try:
                entry, tmode = _measure_single_key(
                    torch_mod=tmod,
                    device=device,
                    plugin=active_plugin,
                    key=key,
                    capture_unit=cu,
                    workloads=wls,
                    warmup_iters=warmup_iters,
                    bench_iters=bench_iters,
                    deadline_monotonic=key_deadline,
                    require_engine_native=eff_require_native,
                    session_deadline_monotonic=deadline,
                    remaining_keys=remaining_keys,
                    is_first_key=(idx == 0),
                    shared_l2_flush_buf=session_l2_flush_buf,
                    shared_hot_lead_holder=session_hot_lead_holder,
                    llc_capacity_bytes=llc_capacity_bytes,
                )
                if not observed_mode:
                    observed_mode = tmode
                if entry.get("status") != "ok":
                    any_failed = True
                entries.append(entry)
            except Exception as exc:
                any_failed = True
                entries.append(
                    {
                        "localKernelKey": key,
                        "captureId": str(cu.get("captureId") or ""),
                        "status": "failed",
                        "error": str(exc)[:256],
                        "buckets": [],
                    }
                )

        report["timingMode"] = observed_mode or "unknown"
        report["entries"] = entries
        if any_failed or not entries:
            report["status"] = "degraded"
    except Exception as exc:
        report["status"] = "degraded"
        report["error"] = str(exc)[:256]
    finally:
        prev_cpus = affinity_res.get("previous_cpus")
        if (
            affinity_res.get("applied")
            and isinstance(prev_cpus, list)
            and prev_cpus
            and hasattr(os, "sched_setaffinity")
        ):
            with contextlib.suppress(OSError, ValueError):
                os.sched_setaffinity(0, set(prev_cpus))
        report["wallClockSeconds"] = round(max(0.0, time.monotonic() - started), 4)
        with contextlib.suppress(OSError):
            _write_baseline_atomic(dest, report)
        _cleanup_isolated_scratch_dirs(scratch_dirs)
        _restore_scratch_env(saved_env)

    return report


def main(argv: list[str] | None = None) -> int:
    fv.configure_rocm_no_intercept_env()
    parser = argparse.ArgumentParser(
        description="Measure clean-engine per-bucket baseline latencies for ForgeSandbox."
    )
    parser.add_argument("--input-dir", default=fv.DEFAULT_INPUT_DIR)
    parser.add_argument("--output-path", default=None)
    parser.add_argument("--timeout-seconds", type=float, default=None)
    parser.add_argument(
        "--warmup-iters", type=int, default=DEFAULT_BASELINE_WARMUP_ITERS
    )
    parser.add_argument("--bench-iters", type=int, default=DEFAULT_BASELINE_BENCH_ITERS)
    args = parser.parse_args(argv)
    run_forge_baseline(
        input_dir=args.input_dir,
        output_path=args.output_path,
        timeout_seconds=args.timeout_seconds,
        warmup_iters=args.warmup_iters,
        bench_iters=args.bench_iters,
    )
    # Fail-open by design: forge-baseline is a calibration hint for forge-runner,
    # whereas forge-verifier remains the sole fail-closed verification authority.
    return 0


if __name__ == "__main__":
    sys.exit(main())
