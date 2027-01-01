"""EngineCore multi-rank utility RPC for vLLM online scheduler controls."""

from __future__ import annotations

import logging
import uuid
from dataclasses import dataclass, field
from typing import Any

from gpustack_engine_sentinel.plugin_host import (
    aggregate_kernel_reports,
    get_process_kernel_report,
    get_process_worker_boot_id,
    set_process_worker_identity,
)
from gpustack_engine_sentinel.protocol import (
    FIELD_CACHE_AWARE_THRESHOLD,
    FIELD_CACHE_AWARE_WINDOW,
    FIELD_LONG_PREFILL_TOKEN_THRESHOLD,
    FIELD_MAX_ACTIVE_REQUESTS,
    FIELD_MAX_ASYNC_KV_LOADS_PER_STEP,
    FIELD_MAX_BATCHED_TOKENS,
    FIELD_MAX_INFLIGHT_KV_LOADS,
    VLLM_ALL_FIELDS,
    InvalidRequestError,
    parse_decimal_float,
    parse_strict_int,
)

LOGGER = logging.getLogger(__name__)
UTILITY_METHOD_NAME = "gpustack_engine_sentinel_rpc"
_SENTINEL = object()


@dataclass
class _VLLMRankState:
    boot_id: str = field(default_factory=lambda: str(uuid.uuid4()))
    membership_epoch: int = 1
    last_dp_size: int | None = None
    applied_digest: str = ""
    boot_defaults: dict[str, Any] = field(default_factory=dict)


def _is_fcfs_policy(scheduler: Any, scheduler_config: Any) -> bool:
    sched_policy = getattr(scheduler, "policy", None)
    if sched_policy is not None:
        val = getattr(sched_policy, "value", sched_policy)
        return str(val).lower().endswith("fcfs")
    cfg_policy = getattr(scheduler_config, "policy", "fcfs")
    return str(cfg_policy).lower() == "fcfs"


def _probe_vllm_capabilities(
    scheduler: Any, scheduler_config: Any
) -> tuple[list[str], list[str]]:
    supported: list[str] = []
    unsupported: list[str] = []

    if (
        scheduler is not None
        and hasattr(scheduler, "max_num_active_reqs")
        and hasattr(scheduler, "max_num_running_reqs")
    ):
        supported.append(FIELD_MAX_ACTIVE_REQUESTS)
    else:
        unsupported.append(FIELD_MAX_ACTIVE_REQUESTS)

    chunked_enabled = (
        getattr(scheduler_config, "enable_chunked_prefill", True) is not False
    )
    if (
        scheduler is not None
        and hasattr(scheduler, "max_num_scheduled_tokens")
        and chunked_enabled
    ):
        supported.append(FIELD_MAX_BATCHED_TOKENS)
    else:
        unsupported.append(FIELD_MAX_BATCHED_TOKENS)

    if (
        scheduler_config is not None
        and hasattr(scheduler_config, "long_prefill_token_threshold")
        and not bool(getattr(scheduler, "is_encoder_decoder", False))
    ):
        supported.append(FIELD_LONG_PREFILL_TOKEN_THRESHOLD)
    else:
        unsupported.append(FIELD_LONG_PREFILL_TOKEN_THRESHOLD)

    prefix_caching = bool(
        getattr(getattr(scheduler, "cache_config", None), "enable_prefix_caching", True)
    )
    fcfs = _is_fcfs_policy(scheduler, scheduler_config)

    if (
        scheduler is not None
        and scheduler_config is not None
        and hasattr(scheduler, "cache_aware_window")
        and hasattr(scheduler_config, "cache_aware_admission_window")
        and prefix_caching
        and fcfs
    ):
        supported.append(FIELD_CACHE_AWARE_WINDOW)
    else:
        unsupported.append(FIELD_CACHE_AWARE_WINDOW)

    if (
        scheduler is not None
        and scheduler_config is not None
        and hasattr(scheduler, "cache_aware_threshold")
        and hasattr(scheduler_config, "cache_aware_admission_threshold")
        and prefix_caching
        and fcfs
    ):
        supported.append(FIELD_CACHE_AWARE_THRESHOLD)
    else:
        unsupported.append(FIELD_CACHE_AWARE_THRESHOLD)

    has_connector = getattr(scheduler, "connector", None) is not None
    has_fetch_stages = getattr(scheduler, "_kv_fetch_stages", None) is not None
    if (
        scheduler_config is not None
        and hasattr(scheduler_config, "max_num_inflight_kv_loads")
        and has_connector
        and has_fetch_stages
    ):
        supported.append(FIELD_MAX_INFLIGHT_KV_LOADS)
    else:
        unsupported.append(FIELD_MAX_INFLIGHT_KV_LOADS)

    if (
        scheduler_config is not None
        and hasattr(scheduler_config, "max_async_kv_loads_per_step")
        and has_connector
    ):
        supported.append(FIELD_MAX_ASYNC_KV_LOADS_PER_STEP)
    else:
        unsupported.append(FIELD_MAX_ASYNC_KV_LOADS_PER_STEP)

    for f in VLLM_ALL_FIELDS:
        if f not in supported and f not in unsupported:
            unsupported.append(f)
    return sorted(supported), sorted(unsupported)


def _ensure_rank_state(engine_core: Any) -> _VLLMRankState:
    state: _VLLMRankState | None = getattr(
        engine_core, "_gpustack_sentinel_state", None
    )
    if state is None:
        state = _VLLMRankState()
        engine_core._gpustack_sentinel_state = state

    vllm_cfg = getattr(engine_core, "vllm_config", None)
    parallel_cfg = getattr(vllm_cfg, "parallel_config", None)
    dp_size = int(getattr(parallel_cfg, "data_parallel_size", 1) or 1)
    if state.last_dp_size is None:
        state.last_dp_size = dp_size
    elif state.last_dp_size != dp_size:
        state.membership_epoch += 1
        state.last_dp_size = dp_size

    scheduler = getattr(engine_core, "scheduler", None)
    sched_cfg = getattr(scheduler, "scheduler_config", None) or getattr(
        vllm_cfg, "scheduler_config", None
    )
    if not state.boot_defaults and scheduler is not None:
        defaults: dict[str, Any] = {}
        for attr in (
            "max_num_running_reqs",
            "max_num_active_reqs",
            "max_num_scheduled_tokens",
            "cache_aware_window",
            "cache_aware_threshold",
        ):
            if hasattr(scheduler, attr):
                defaults[f"sched.{attr}"] = getattr(scheduler, attr)
        if sched_cfg is not None:
            for attr in (
                "max_num_active_seqs",
                "max_num_scheduled_tokens",
                "long_prefill_token_threshold",
                "cache_aware_admission_window",
                "cache_aware_admission_threshold",
                "max_num_inflight_kv_loads",
                "max_async_kv_loads_per_step",
            ):
                if hasattr(sched_cfg, attr):
                    defaults[f"cfg.{attr}"] = getattr(sched_cfg, attr)
        state.boot_defaults = defaults

    return state


def _capture_snapshot(scheduler: Any, sched_cfg: Any) -> dict[str, Any]:
    snap: dict[str, Any] = {}
    if scheduler is not None:
        for attr in (
            "max_num_active_reqs",
            "max_num_scheduled_tokens",
            "cache_aware_window",
            "cache_aware_threshold",
        ):
            if hasattr(scheduler, attr):
                snap[f"sched.{attr}"] = getattr(scheduler, attr)
    if sched_cfg is not None:
        for attr in (
            "max_num_active_seqs",
            "max_num_scheduled_tokens",
            "long_prefill_token_threshold",
            "cache_aware_admission_window",
            "cache_aware_admission_threshold",
            "max_num_inflight_kv_loads",
            "max_async_kv_loads_per_step",
        ):
            if hasattr(sched_cfg, attr):
                snap[f"cfg.{attr}"] = getattr(sched_cfg, attr)
    return snap


def _restore_snapshot(scheduler: Any, sched_cfg: Any, snap: dict[str, Any]) -> None:
    for key, val in snap.items():
        prefix, attr = key.split(".", 1)
        if prefix == "sched" and scheduler is not None and hasattr(scheduler, attr):
            setattr(scheduler, attr, val)
        elif prefix == "cfg" and sched_cfg is not None and hasattr(sched_cfg, attr):
            setattr(sched_cfg, attr, val)


def _read_canonical_boot_defaults(
    defaults: dict[str, Any], supported: list[str]
) -> dict[str, Any]:
    out: dict[str, Any] = {}
    supported_set = set(supported)
    if FIELD_MAX_ACTIVE_REQUESTS in supported_set and (
        "sched.max_num_running_reqs" in defaults
    ):
        out[FIELD_MAX_ACTIVE_REQUESTS] = int(defaults["sched.max_num_running_reqs"])
    if FIELD_MAX_BATCHED_TOKENS in supported_set and (
        "sched.max_num_scheduled_tokens" in defaults
    ):
        out[FIELD_MAX_BATCHED_TOKENS] = int(defaults["sched.max_num_scheduled_tokens"])
    if FIELD_LONG_PREFILL_TOKEN_THRESHOLD in supported_set and (
        "cfg.long_prefill_token_threshold" in defaults
    ):
        out[FIELD_LONG_PREFILL_TOKEN_THRESHOLD] = defaults[
            "cfg.long_prefill_token_threshold"
        ]
    if FIELD_CACHE_AWARE_WINDOW in supported_set and (
        "sched.cache_aware_window" in defaults
    ):
        out[FIELD_CACHE_AWARE_WINDOW] = defaults["sched.cache_aware_window"]
    if FIELD_CACHE_AWARE_THRESHOLD in supported_set and (
        "sched.cache_aware_threshold" in defaults
    ):
        out[FIELD_CACHE_AWARE_THRESHOLD] = defaults["sched.cache_aware_threshold"]
    if FIELD_MAX_INFLIGHT_KV_LOADS in supported_set and (
        "cfg.max_num_inflight_kv_loads" in defaults
    ):
        out[FIELD_MAX_INFLIGHT_KV_LOADS] = defaults["cfg.max_num_inflight_kv_loads"]
    if FIELD_MAX_ASYNC_KV_LOADS_PER_STEP in supported_set and (
        "cfg.max_async_kv_loads_per_step" in defaults
    ):
        out[FIELD_MAX_ASYNC_KV_LOADS_PER_STEP] = defaults[
            "cfg.max_async_kv_loads_per_step"
        ]
    return out


def _read_current_values(
    scheduler: Any, sched_cfg: Any, supported: list[str]
) -> dict[str, Any]:
    values: dict[str, Any] = {}
    supported_set = set(supported)
    if FIELD_MAX_ACTIVE_REQUESTS in supported_set:
        values[FIELD_MAX_ACTIVE_REQUESTS] = getattr(
            scheduler, "max_num_active_reqs", None
        )
    if FIELD_MAX_BATCHED_TOKENS in supported_set:
        values[FIELD_MAX_BATCHED_TOKENS] = getattr(
            scheduler, "max_num_scheduled_tokens", None
        )
    if FIELD_LONG_PREFILL_TOKEN_THRESHOLD in supported_set:
        values[FIELD_LONG_PREFILL_TOKEN_THRESHOLD] = getattr(
            sched_cfg, "long_prefill_token_threshold", None
        )
    if FIELD_CACHE_AWARE_WINDOW in supported_set:
        values[FIELD_CACHE_AWARE_WINDOW] = getattr(
            scheduler, "cache_aware_window", None
        )
    if FIELD_CACHE_AWARE_THRESHOLD in supported_set:
        values[FIELD_CACHE_AWARE_THRESHOLD] = getattr(
            scheduler, "cache_aware_threshold", None
        )
    if FIELD_MAX_INFLIGHT_KV_LOADS in supported_set:
        values[FIELD_MAX_INFLIGHT_KV_LOADS] = getattr(
            sched_cfg, "max_num_inflight_kv_loads", None
        )
    if FIELD_MAX_ASYNC_KV_LOADS_PER_STEP in supported_set:
        values[FIELD_MAX_ASYNC_KV_LOADS_PER_STEP] = getattr(
            sched_cfg, "max_async_kv_loads_per_step", None
        )
    return values


def _rank_id_of(engine_core: Any) -> int:
    vllm_cfg = getattr(engine_core, "vllm_config", None)
    parallel_cfg = getattr(vllm_cfg, "parallel_config", None)
    rank = getattr(parallel_cfg, "data_parallel_rank", None)
    if rank is None:
        rank = getattr(parallel_cfg, "data_parallel_index", 0)
    return int(rank or 0)


def _reset_one_field(
    canonical: str,
    scheduler: Any,
    sched_cfg: Any,
    defaults: dict[str, Any],
) -> None:
    if canonical == FIELD_MAX_ACTIVE_REQUESTS:
        if "sched.max_num_active_reqs" in defaults:
            scheduler.max_num_active_reqs = defaults["sched.max_num_active_reqs"]
        if sched_cfg is not None and "cfg.max_num_active_seqs" in defaults:
            sched_cfg.max_num_active_seqs = defaults["cfg.max_num_active_seqs"]
    elif canonical == FIELD_MAX_BATCHED_TOKENS:
        if "sched.max_num_scheduled_tokens" in defaults:
            scheduler.max_num_scheduled_tokens = defaults[
                "sched.max_num_scheduled_tokens"
            ]
        if sched_cfg is not None and "cfg.max_num_scheduled_tokens" in defaults:
            sched_cfg.max_num_scheduled_tokens = defaults[
                "cfg.max_num_scheduled_tokens"
            ]
    elif canonical == FIELD_LONG_PREFILL_TOKEN_THRESHOLD:
        if sched_cfg is not None and "cfg.long_prefill_token_threshold" in defaults:
            sched_cfg.long_prefill_token_threshold = defaults[
                "cfg.long_prefill_token_threshold"
            ]
    elif canonical == FIELD_CACHE_AWARE_WINDOW:
        if "sched.cache_aware_window" in defaults:
            scheduler.cache_aware_window = defaults["sched.cache_aware_window"]
        if sched_cfg is not None and "cfg.cache_aware_admission_window" in defaults:
            sched_cfg.cache_aware_admission_window = defaults[
                "cfg.cache_aware_admission_window"
            ]
    elif canonical == FIELD_CACHE_AWARE_THRESHOLD:
        if "sched.cache_aware_threshold" in defaults:
            scheduler.cache_aware_threshold = defaults["sched.cache_aware_threshold"]
        if sched_cfg is not None and "cfg.cache_aware_admission_threshold" in defaults:
            sched_cfg.cache_aware_admission_threshold = defaults[
                "cfg.cache_aware_admission_threshold"
            ]
    elif canonical == FIELD_MAX_INFLIGHT_KV_LOADS:
        if sched_cfg is not None and "cfg.max_num_inflight_kv_loads" in defaults:
            sched_cfg.max_num_inflight_kv_loads = defaults[
                "cfg.max_num_inflight_kv_loads"
            ]
    elif (
        canonical == FIELD_MAX_ASYNC_KV_LOADS_PER_STEP
        and sched_cfg is not None
        and "cfg.max_async_kv_loads_per_step" in defaults
    ):
        sched_cfg.max_async_kv_loads_per_step = defaults[
            "cfg.max_async_kv_loads_per_step"
        ]


def _worker_tp_rank(worker: Any) -> int:
    for attr in ("rank", "local_rank"):
        val = getattr(worker, attr, None)
        if isinstance(val, int) and not isinstance(val, bool):
            return val
    return 0


def _vllm_worker_plugin_probe_rpc(
    worker: Any, op: str, payload: dict[str, Any]
) -> dict[str, Any]:
    """Delegate probe RPC on rank-0 worker to a plugin-installed handler when present."""
    if _worker_tp_rank(worker) != 0:
        return {"ok": True, "skipped": True}
    handler = getattr(worker, "_gpustack_plugin_probe_rpc", None)
    if callable(handler):
        res = handler(op, payload)
        return res if isinstance(res, dict) else {"ok": True, "result": res}
    return {
        "ok": False,
        "error_code": "unsupported_engine_version",
        "message": "No ForgeEnginePlugin/v1 worker probe handler installed on vLLM rank-0 worker",
    }


def _enrich_worker_report(worker: Any, raw: dict[str, Any]) -> dict[str, Any]:
    if not raw:
        return {}
    out = dict(raw)
    tp_rank = _worker_tp_rank(worker)
    out.setdefault("rank", tp_rank)
    w_bid = str(out.get("worker_boot_id") or "").strip()
    if not w_bid:
        w_bid = str(getattr(worker, "_gpustack_worker_boot_id", "") or "").strip()
    if not w_bid:
        w_bid = get_process_worker_boot_id()
    out["worker_boot_id"] = w_bid
    raw_stats = out.get("kernel_dispatch_stats")
    stats_dict: dict[str, dict[str, int]] = (
        {str(k): dict(v) for k, v in raw_stats.items() if isinstance(v, dict)}
        if isinstance(raw_stats, dict)
        else {}
    )
    if stats_dict:
        out["kernel_dispatch_stats"] = stats_dict
    if "worker_ranks" not in out:
        rank_entry: dict[str, Any] = {
            "worker_boot_id": w_bid,
            "rank": tp_rank,
            "loaded_kernel_keys": list(out.get("loaded_kernel_keys") or ()),
            "kernel_dispatch_stats": stats_dict,
        }
        if out.get("dispatch_manifest_digest"):
            rank_entry["dispatch_manifest_digest"] = str(
                out["dispatch_manifest_digest"]
            )
        if (
            isinstance(out.get("plugin_post_deploy_diagnostics"), dict)
            and out["plugin_post_deploy_diagnostics"]
        ):
            rank_entry["plugin_post_deploy_diagnostics"] = dict(
                out["plugin_post_deploy_diagnostics"]
            )
        out["worker_ranks"] = [rank_entry]
    return out


def vllm_worker_kernel_report(worker: Any) -> dict[str, Any]:
    """GPU worker callback: report plugin-loaded forged kernel metadata and dispatch stats."""
    tp_rank = _worker_tp_rank(worker)
    worker_report_fn = getattr(worker, "_gpustack_kernel_report", None)
    if callable(worker_report_fn):
        res = worker_report_fn()
        if isinstance(res, dict):
            return _enrich_worker_report(worker, res)
    set_process_worker_identity(rank=tp_rank)
    return _enrich_worker_report(worker, get_process_kernel_report(engine="vLLM"))


def _resolve_tp_size(engine_core: Any) -> int:
    vllm_cfg = getattr(engine_core, "vllm_config", None)
    parallel_cfg = getattr(vllm_cfg, "parallel_config", None)
    return max(1, int(getattr(parallel_cfg, "tensor_parallel_size", 1) or 1))


def _dispatch_rank0_worker(engine_core: Any, fn: Any, *args: Any) -> dict[str, Any]:
    """Dispatch a callable to rank-0 GPU worker via collective_rpc(..., unique_reply_rank=0) or TP=1 in-process."""
    model_executor = getattr(engine_core, "model_executor", None)
    collective_rpc = getattr(model_executor, "collective_rpc", None)
    if callable(collective_rpc):
        try:
            res = collective_rpc(fn, args=args, unique_reply_rank=0)
        except TypeError:
            try:
                res = collective_rpc(fn, args=args)
            except Exception as exc:
                return {
                    "ok": False,
                    "error_code": "unsupported_engine_version",
                    "message": f"vLLM collective_rpc invocation incompatible: {exc}",
                }
        except Exception as exc:
            return {
                "ok": False,
                "error_code": "probe_worker_error",
                "message": str(exc),
            }
        if isinstance(res, list):
            if not res:
                return {
                    "ok": False,
                    "error_code": "unsupported_engine_version",
                    "message": "vLLM collective_rpc returned empty worker list",
                }
            res = res[0]
        if isinstance(res, dict):
            return res
        return {"ok": True, "result": res}

    # TP=1 in-process fallback when model_executor exposes local worker directly.
    if _resolve_tp_size(engine_core) == 1:
        for container in (model_executor, engine_core):
            if container is None:
                continue
            for attr in ("driver_worker", "worker"):
                worker = getattr(container, attr, None)
                if worker is not None and callable(
                    getattr(worker, "execute_model", None)
                ):
                    res = fn(worker, *args)
                    return res if isinstance(res, dict) else {"ok": True, "result": res}

    return {
        "ok": False,
        "error_code": "unsupported_engine_version",
        "message": "vLLM EngineCore lacks model_executor.collective_rpc and local rank-0 worker",
    }


def _has_kernel_report_fields(report: Any) -> bool:
    return isinstance(report, dict) and any(
        k in report
        for k in (
            "loaded_kernel_keys",
            "dispatch_manifest_digest",
            "kernel_load_error",
            "kernel_dispatch_stats",
            "worker_ranks",
            "plugin_post_deploy_diagnostics",
        )
    )


def _collect_rank_kernel_report(engine_core: Any) -> dict[str, Any]:
    worker_reports: list[dict[str, Any]] = []

    model_executor = getattr(engine_core, "model_executor", None)
    if model_executor is not None:
        collective_rpc = getattr(model_executor, "collective_rpc", None)
        if callable(collective_rpc):
            raw_res: Any = None
            try:
                raw_res = collective_rpc(vllm_worker_kernel_report, args=())
            except TypeError:
                try:
                    raw_res = collective_rpc(vllm_worker_kernel_report)
                except Exception:
                    raw_res = None
            except Exception:
                raw_res = None

            if isinstance(raw_res, (list, tuple)):
                for item in raw_res:
                    if _has_kernel_report_fields(item):
                        worker_reports.append(item)
            elif _has_kernel_report_fields(raw_res):
                worker_reports.append(raw_res)
        elif _resolve_tp_size(engine_core) == 1:
            for container in (model_executor, engine_core):
                if container is None:
                    continue
                found_local = False
                for attr in ("driver_worker", "worker"):
                    worker = getattr(container, attr, None)
                    if worker is not None and callable(
                        getattr(worker, "execute_model", None)
                    ):
                        w_rep = vllm_worker_kernel_report(worker)
                        if _has_kernel_report_fields(w_rep):
                            worker_reports.append(w_rep)
                        found_local = True
                        break
                if found_local:
                    break

    if worker_reports:
        return aggregate_kernel_reports(worker_reports)

    local_report = get_process_kernel_report(engine="vLLM")
    return local_report if _has_kernel_report_fields(local_report) else {}


def execute_engine_core_rpc(
    engine_core: Any, payload: dict[str, Any]
) -> dict[str, Any]:
    """Execute inspect, apply, rollback, or probe RPCs inside a vLLM EngineCore process."""
    state = _ensure_rank_state(engine_core)
    scheduler = getattr(engine_core, "scheduler", None)
    vllm_cfg = getattr(engine_core, "vllm_config", None)
    sched_cfg = getattr(scheduler, "scheduler_config", None) or getattr(
        vllm_cfg, "scheduler_config", None
    )
    supported, unsupported = _probe_vllm_capabilities(scheduler, sched_cfg)
    rank_id = _rank_id_of(engine_core)
    op = payload.get("op", "inspect")

    if op == "inspect":
        resp: dict[str, Any] = {
            "ok": True,
            "rank_id": rank_id,
            "boot_id": state.boot_id,
            "membership_epoch": state.membership_epoch,
            "applied_digest": state.applied_digest,
            "supported_fields": supported,
            "unsupported_fields": unsupported,
            "boot_defaults": _read_canonical_boot_defaults(
                state.boot_defaults, supported
            ),
            "values": _read_current_values(scheduler, sched_cfg, supported),
        }
        kernel_report = _collect_rank_kernel_report(engine_core)
        if kernel_report:
            resp.update(kernel_report)
        return resp

    if op in ("probe_start", "probe_collect", "probe_abort"):
        target_rank = int(payload.get("target_rank", 0))
        if rank_id != target_rank:
            return {
                "ok": True,
                "skipped": True,
                "rank_id": rank_id,
                "boot_id": state.boot_id,
            }
        worker_res = _dispatch_rank0_worker(
            engine_core, _vllm_worker_plugin_probe_rpc, op, dict(payload)
        )
        merged = dict(worker_res)
        merged["rank_id"] = rank_id
        merged["boot_id"] = state.boot_id
        return merged

    if op == "rollback":
        by_boot_id = payload.get("by_boot_id")
        if isinstance(by_boot_id, dict):
            entry = by_boot_id.get(state.boot_id)
            if not isinstance(entry, dict):
                return {
                    "ok": True,
                    "skipped": True,
                    "rank_id": rank_id,
                    "boot_id": state.boot_id,
                    "membership_epoch": state.membership_epoch,
                    "applied_digest": state.applied_digest,
                }
            snap = entry.get("snapshot") or {}
            prev_digest = str(entry.get("previous_digest", ""))
        else:
            snap = payload.get("snapshot") or {}
            prev_digest = str(payload.get("previous_digest", ""))
        _restore_snapshot(scheduler, sched_cfg, snap)
        state.applied_digest = prev_digest
        return {
            "ok": True,
            "rank_id": rank_id,
            "boot_id": state.boot_id,
            "membership_epoch": state.membership_epoch,
            "applied_digest": state.applied_digest,
        }

    if op != "apply":
        return {
            "ok": False,
            "error_code": "invalid_argument",
            "message": f"Unsupported EngineCore RPC op: {op!r}",
            "rank_id": rank_id,
        }

    parameters: dict[str, Any] = dict(payload.get("parameters") or {})
    reset_fields: list[str] = list(payload.get("reset_fields") or [])
    target_digest = str(payload.get("applied_config_digest", ""))

    supported_set = set(supported)
    missing_caps = [f for f in parameters if f not in supported_set]
    if missing_caps:
        return {
            "ok": False,
            "error_code": "unsupported_fields",
            "unsupported_fields": sorted(set(missing_caps)),
            "supported_fields": supported,
            "rank_id": rank_id,
            "boot_id": state.boot_id,
            "membership_epoch": state.membership_epoch,
            "applied_digest": state.applied_digest,
            "boot_defaults": _read_canonical_boot_defaults(
                state.boot_defaults, supported
            ),
            "values": _read_current_values(scheduler, sched_cfg, supported),
        }

    before_snap = _capture_snapshot(scheduler, sched_cfg)
    before_digest = state.applied_digest
    defaults = state.boot_defaults

    try:
        # Apply resets first so simultaneous field overrides win cleanly.
        for canonical in reset_fields:
            if canonical in supported_set:
                _reset_one_field(canonical, scheduler, sched_cfg, defaults)

        if FIELD_MAX_ACTIVE_REQUESTS in parameters:
            ceiling = int(
                defaults.get(
                    "sched.max_num_running_reqs",
                    getattr(scheduler, "max_num_running_reqs", 1),
                )
            )
            val = parse_strict_int(
                parameters[FIELD_MAX_ACTIVE_REQUESTS],
                FIELD_MAX_ACTIVE_REQUESTS,
                minimum=1,
                maximum=ceiling,
            )
            # Update max_num_active_reqs only; never mutate max_num_running_reqs.
            scheduler.max_num_active_reqs = val
            if sched_cfg is not None and hasattr(sched_cfg, "max_num_active_seqs"):
                sched_cfg.max_num_active_seqs = val

        if FIELD_MAX_BATCHED_TOKENS in parameters:
            token_ceiling = int(
                defaults.get(
                    "sched.max_num_scheduled_tokens",
                    getattr(scheduler, "max_num_scheduled_tokens", 1),
                )
            )
            val = parse_strict_int(
                parameters[FIELD_MAX_BATCHED_TOKENS],
                FIELD_MAX_BATCHED_TOKENS,
                minimum=1,
                maximum=token_ceiling,
            )
            scheduler.max_num_scheduled_tokens = val
            if sched_cfg is not None and hasattr(sched_cfg, "max_num_scheduled_tokens"):
                sched_cfg.max_num_scheduled_tokens = val

        if FIELD_LONG_PREFILL_TOKEN_THRESHOLD in parameters:
            eff_batched = int(getattr(scheduler, "max_num_scheduled_tokens", 1))
            max_model_len = getattr(scheduler, "max_model_len", _SENTINEL)
            if max_model_len is _SENTINEL:
                max_model_len = getattr(
                    getattr(vllm_cfg, "model_config", None), "max_model_len", None
                )
            upper = (
                min(eff_batched, int(max_model_len))
                if isinstance(max_model_len, int) and max_model_len > 0
                else eff_batched
            )
            val = parse_strict_int(
                parameters[FIELD_LONG_PREFILL_TOKEN_THRESHOLD],
                FIELD_LONG_PREFILL_TOKEN_THRESHOLD,
                minimum=0,
                maximum=upper,
            )
            sched_cfg.long_prefill_token_threshold = val

        if FIELD_CACHE_AWARE_WINDOW in parameters:
            val = parse_strict_int(
                parameters[FIELD_CACHE_AWARE_WINDOW],
                FIELD_CACHE_AWARE_WINDOW,
                minimum=0,
            )
            sched_cfg.cache_aware_admission_window = val
            scheduler.cache_aware_window = val

        if FIELD_CACHE_AWARE_THRESHOLD in parameters:
            fval = parse_decimal_float(
                parameters[FIELD_CACHE_AWARE_THRESHOLD],
                FIELD_CACHE_AWARE_THRESHOLD,
                minimum=0.0,
                maximum=1.0,
            )
            sched_cfg.cache_aware_admission_threshold = fval
            scheduler.cache_aware_threshold = fval

        if FIELD_MAX_INFLIGHT_KV_LOADS in parameters:
            val = parse_strict_int(
                parameters[FIELD_MAX_INFLIGHT_KV_LOADS],
                FIELD_MAX_INFLIGHT_KV_LOADS,
                minimum=1,
            )
            sched_cfg.max_num_inflight_kv_loads = val

        if FIELD_MAX_ASYNC_KV_LOADS_PER_STEP in parameters:
            val = parse_strict_int(
                parameters[FIELD_MAX_ASYNC_KV_LOADS_PER_STEP],
                FIELD_MAX_ASYNC_KV_LOADS_PER_STEP,
                minimum=1,
            )
            sched_cfg.max_async_kv_loads_per_step = val

        state.applied_digest = target_digest
        apply_resp: dict[str, Any] = {
            "ok": True,
            "rank_id": rank_id,
            "boot_id": state.boot_id,
            "membership_epoch": state.membership_epoch,
            "applied_digest": state.applied_digest,
            "supported_fields": supported,
            "unsupported_fields": unsupported,
            "boot_defaults": _read_canonical_boot_defaults(defaults, supported),
            "values": _read_current_values(scheduler, sched_cfg, supported),
            "previous_snapshot": before_snap,
            "previous_digest": before_digest,
        }
        kernel_report = _collect_rank_kernel_report(engine_core)
        if kernel_report:
            apply_resp.update(kernel_report)
        return apply_resp
    except InvalidRequestError as exc:
        _restore_snapshot(scheduler, sched_cfg, before_snap)
        state.applied_digest = before_digest
        return {
            "ok": False,
            "error_code": "invalid_argument",
            "message": exc.message,
            "rank_id": rank_id,
            "boot_id": state.boot_id,
            "membership_epoch": state.membership_epoch,
            "applied_digest": state.applied_digest,
        }
    except Exception as exc:
        _restore_snapshot(scheduler, sched_cfg, before_snap)
        state.applied_digest = before_digest
        return {
            "ok": False,
            "error_code": "internal_error",
            "message": str(exc),
            "rank_id": rank_id,
            "boot_id": state.boot_id,
            "membership_epoch": state.membership_epoch,
            "applied_digest": state.applied_digest,
        }


def attach_engine_core_utility(engine_core_cls: Any) -> None:
    """Attach gpustack_engine_sentinel_rpc onto vLLM EngineCore idempotently."""
    if hasattr(engine_core_cls, UTILITY_METHOD_NAME):
        return

    def _rpc_method(self: Any, payload: dict[str, Any]) -> dict[str, Any]:
        return execute_engine_core_rpc(self, payload)

    setattr(engine_core_cls, UTILITY_METHOD_NAME, _rpc_method)
