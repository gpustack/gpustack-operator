"""Passive, non-mutating torch.compile and fx.GraphModule snapshot observer.

Pure standard library at module import time. Captures structurally deduplicated,
privacy-stripped FX graph topology inside GPU worker processes without mutating
graphs, running FX passes, or retaining references to torch.fx or Tensor objects.
"""

from __future__ import annotations

import contextlib
import hashlib
import json
import math
import os
import sys
import threading
from collections.abc import Callable, Mapping
from typing import Any

from gpustack_engine_sentinel.protocol import ENV_ENABLE

MAX_FX_GRAPHS = 16
MAX_FX_NODES_PER_GRAPH = 512
MAX_FX_ARGS_PER_NODE = 12
MAX_FX_LIST_LEN = 8
MAX_FX_STR_LEN = 128
MAX_FX_GRAPHS_BYTES = 128 * 1024

FX_SOURCE_INDUCTOR_COMPILE_FX = "inductor_compile_fx"
FX_SOURCE_INDUCTOR_COMPILE_FX_INNER = "inductor_compile_fx_inner"
FX_SOURCE_TORCH_COMPILE_BACKEND = "torch_compile_backend"
FX_SOURCE_LIVE_GRAPH_MODULE = "live_graph_module"

FX_STAGE_POST_GRAD = "post_grad"
FX_STAGE_PRE_GRAD = "pre_grad"
FX_STAGE_LIVE_MODULE = "live_module"

_VALID_FX_SOURCES: frozenset[str] = frozenset(
    {
        FX_SOURCE_INDUCTOR_COMPILE_FX,
        FX_SOURCE_INDUCTOR_COMPILE_FX_INNER,
        FX_SOURCE_TORCH_COMPILE_BACKEND,
        FX_SOURCE_LIVE_GRAPH_MODULE,
    }
)
_VALID_FX_STAGES: frozenset[str] = frozenset(
    {
        FX_STAGE_POST_GRAD,
        FX_STAGE_PRE_GRAD,
        FX_STAGE_LIVE_MODULE,
    }
)
_DEFAULT_STAGE_BY_SOURCE: dict[str, str] = {
    FX_SOURCE_INDUCTOR_COMPILE_FX_INNER: FX_STAGE_POST_GRAD,
    FX_SOURCE_INDUCTOR_COMPILE_FX: FX_STAGE_PRE_GRAD,
    FX_SOURCE_TORCH_COMPILE_BACKEND: FX_STAGE_PRE_GRAD,
    FX_SOURCE_LIVE_GRAPH_MODULE: FX_STAGE_LIVE_MODULE,
}

_LOCK = threading.Lock()
_OBSERVED_BY_HASH: dict[str, dict[str, Any]] = {}
_INSTALLED = False


def _is_sentinel_enabled() -> bool:
    raw = os.environ.get(ENV_ENABLE, "").strip().lower()
    return raw in ("1", "true", "yes", "on")


def _truncate_str(val: str, limit: int = MAX_FX_STR_LEN) -> str:
    return val[:limit] if len(val) > limit else val


def _is_fx_node(obj: Any) -> bool:
    return (
        obj is not None
        and not isinstance(obj, (dict, list, tuple, str, bytes, int, float, bool))
        and isinstance(getattr(obj, "op", None), str)
        and isinstance(getattr(obj, "name", None), str)
        and hasattr(obj, "target")
    )


def _normalize_target(op: str, target: Any) -> str:
    if isinstance(target, str):
        return _truncate_str(target.strip())
    if target is None:
        return ""
    # PyTorch OpOverload / OpOverloadPacket exposes .name() or clean str(target) like aten.rms_norm.default.
    t_type = type(target)
    t_mod = getattr(t_type, "__module__", "") or ""
    if t_mod.startswith("torch._ops"):
        raw = str(target).strip()
        if raw and not raw.startswith("<"):
            if not raw.startswith("torch.ops."):
                raw = f"torch.ops.{raw}"
            return _truncate_str(raw)
    name_fn = getattr(target, "name", None)
    if callable(name_fn):
        with contextlib.suppress(Exception):
            cand = name_fn()
            if isinstance(cand, str) and cand.strip() and not cand.startswith("<"):
                return _truncate_str(cand.strip())
    mod_name = getattr(target, "__module__", None)
    qual_name = getattr(target, "__qualname__", None) or getattr(
        target, "__name__", None
    )
    if isinstance(qual_name, str) and qual_name.strip():
        if isinstance(mod_name, str) and mod_name.strip():
            return _truncate_str(f"{mod_name}.{qual_name}")
        return _truncate_str(qual_name)
    if op == "call_module":
        return _truncate_str(str(target))
    return "<opaque>"


def _normalize_torch_enum_str(obj: Any) -> str | None:
    t_mod = getattr(type(obj), "__module__", "") or ""
    t_name = getattr(type(obj), "__name__", "") or ""
    if t_mod == "torch" and t_name in ("dtype", "memory_format", "layout", "device"):
        text = str(obj).strip().removeprefix("torch.")
        if text and not text.startswith("<"):
            return _truncate_str(text)
    return None


def _sanitize_arg(val: Any, *, _depth: int = 0) -> Any:
    if val is None or isinstance(val, bool):
        return val
    if isinstance(val, int):
        return val
    if isinstance(val, float):
        return val if math.isfinite(val) else "<opaque>"
    if isinstance(val, str):
        return _truncate_str(val)
    if _is_fx_node(val):
        return {"node": _truncate_str(str(val.name))}
    torch_str = _normalize_torch_enum_str(val)
    if torch_str is not None:
        return torch_str
    if _depth < 2 and isinstance(val, (list, tuple)):
        if len(val) > MAX_FX_LIST_LEN:
            return "<opaque>"
        return [_sanitize_arg(item, _depth=_depth + 1) for item in val]
    return "<opaque>"


def _extract_single_tensor_meta(obj: Any) -> dict[str, Any] | None:
    if obj is None or isinstance(obj, (bool, int, float, str, bytes, dict)):
        return None
    raw_shape = getattr(obj, "shape", None)
    if raw_shape is None or not isinstance(raw_shape, (tuple, list)):
        return None
    shape: list[int | str] = []
    for dim in raw_shape[:8]:
        if isinstance(dim, bool):
            return None
        if isinstance(dim, int):
            shape.append(dim)
        else:
            dim_s = str(dim).strip()
            if not dim_s or dim_s.startswith("<"):
                shape.append("sym")
            else:
                shape.append(dim_s[:32])
    raw_dtype = getattr(obj, "dtype", None)
    dtype_str = (
        _truncate_str(str(raw_dtype).strip().removeprefix("torch."), 64)
        if raw_dtype is not None
        else ""
    )
    entry: dict[str, Any] = {"shape": shape}
    if dtype_str:
        entry["dtype"] = dtype_str
    is_contig = getattr(obj, "is_contiguous", None)
    if callable(is_contig):
        with contextlib.suppress(Exception):
            contig_val = is_contig()
            if isinstance(contig_val, bool):
                entry["contiguous"] = contig_val
    else:
        raw_contig = getattr(obj, "contiguous", None)
        if isinstance(raw_contig, bool):
            entry["contiguous"] = raw_contig
    return entry


def _extract_node_tensor_meta(
    node: Any,
) -> dict[str, Any] | list[dict[str, Any]] | None:
    meta = getattr(node, "meta", None)
    if not isinstance(meta, Mapping):
        return None
    for key in ("val", "tensor_meta", "example_value"):
        candidate = meta.get(key)
        if candidate is None:
            continue
        single = _extract_single_tensor_meta(candidate)
        if single is not None:
            return single
        if isinstance(candidate, (list, tuple)) and candidate:
            items: list[dict[str, Any]] = []
            for sub in candidate[:4]:
                sub_meta = _extract_single_tensor_meta(sub)
                if sub_meta is not None:
                    items.append(sub_meta)
            if items:
                return items
    return None


def _tensor_meta_sig(
    tmeta: dict[str, Any] | list[dict[str, Any]] | None,
) -> tuple[str, int]:
    if isinstance(tmeta, dict):
        return str(tmeta.get("dtype") or ""), len(tmeta.get("shape") or ())
    if isinstance(tmeta, list) and tmeta and isinstance(tmeta[0], dict):
        return str(tmeta[0].get("dtype") or ""), len(tmeta[0].get("shape") or ())
    return "", 0


def _resolve_fx_stage(source: str, stage: str | None) -> str:
    if stage is None:
        return _DEFAULT_STAGE_BY_SOURCE.get(source, FX_STAGE_PRE_GRAD)
    if stage not in _VALID_FX_STAGES:
        raise ValueError(f"Unsupported FX graph stage: {stage!r}")
    return stage


def serialize_fx_graph(
    gm: Any,
    *,
    source: str,
    stage: str | None = None,
    graph_id: str | None = None,
    max_nodes: int = MAX_FX_NODES_PER_GRAPH,
) -> dict[str, Any] | None:
    """Serialize an fx.GraphModule into a bounded, privacy-stripped JSON dict without mutating gm."""
    if source not in _VALID_FX_SOURCES:
        raise ValueError(f"Unsupported FX graph source: {source!r}")
    eff_stage = _resolve_fx_stage(source, stage)
    graph = getattr(gm, "graph", None)
    raw_nodes = getattr(graph, "nodes", None)
    if raw_nodes is None:
        return None

    nodes_out: list[dict[str, Any]] = []
    sig_rows: list[list[Any]] = []
    total_nodes = 0
    truncated = False

    for node in raw_nodes:
        total_nodes += 1
        op = _truncate_str(str(getattr(node, "op", "") or ""))
        name = _truncate_str(str(getattr(node, "name", "") or ""))
        target = _normalize_target(op, getattr(node, "target", None))
        tmeta = _extract_node_tensor_meta(node)
        dt_sig, ndim_sig = _tensor_meta_sig(tmeta)
        sig_rows.append([op, target, dt_sig, ndim_sig])

        if len(nodes_out) >= max_nodes:
            truncated = True
            continue

        raw_args = getattr(node, "args", ())
        args_out: list[Any] = []
        if isinstance(raw_args, (list, tuple)):
            for arg in raw_args[:MAX_FX_ARGS_PER_NODE]:
                args_out.append(_sanitize_arg(arg))

        raw_kwargs = getattr(node, "kwargs", None)
        kwargs_out: dict[str, Any] = {}
        if isinstance(raw_kwargs, Mapping):
            for kw_k, kw_v in raw_kwargs.items():
                if len(kwargs_out) >= MAX_FX_ARGS_PER_NODE:
                    break
                k_str = _truncate_str(str(kw_k), 64)
                if k_str:
                    kwargs_out[k_str] = _sanitize_arg(kw_v)

        node_entry: dict[str, Any] = {
            "name": name,
            "op": op,
            "target": target,
            "args": args_out,
            "kwargs": kwargs_out,
            "tensor_meta": tmeta,
        }
        nodes_out.append(node_entry)

    if total_nodes == 0:
        return None

    sig_encoded = json.dumps(
        sig_rows, separators=(",", ":"), ensure_ascii=False, allow_nan=False
    ).encode("utf-8")
    graph_hash16 = hashlib.sha256(sig_encoded).hexdigest()[:16]

    return {
        "graph_id": _truncate_str(graph_id or f"fx_{graph_hash16[:8]}", 64),
        "graph_hash16": graph_hash16,
        "source": source,
        "stage": eff_stage,
        "repeat_count": 1,
        "num_nodes": total_nodes,
        "truncated": truncated,
        "nodes": nodes_out,
    }


def _compute_graph_hash16(raw_nodes: Any) -> str | None:
    """Compute a streaming structural graph hash without building arg/kwarg payloads."""
    hasher = hashlib.sha256()
    hasher.update(b"[")
    count = 0
    for node in raw_nodes:
        op = _truncate_str(str(getattr(node, "op", "") or ""))
        target = _normalize_target(op, getattr(node, "target", None))
        tmeta = _extract_node_tensor_meta(node)
        dt_sig, ndim_sig = _tensor_meta_sig(tmeta)
        if count > 0:
            hasher.update(b",")
        hasher.update(
            json.dumps(
                [op, target, dt_sig, ndim_sig],
                separators=(",", ":"),
                ensure_ascii=False,
                allow_nan=False,
            ).encode("utf-8")
        )
        count += 1
    if count == 0:
        return None
    hasher.update(b"]")
    return hasher.hexdigest()[:16]


def record_fx_graph(gm: Any, *, source: str, stage: str | None = None) -> None:
    """Passively serialize and deduplicate gm into the bounded process-local ring buffer."""
    try:
        eff_stage = _resolve_fx_stage(source, stage)
        graph = getattr(gm, "graph", None)
        raw_nodes = getattr(graph, "nodes", None) if graph is not None else None
        if raw_nodes is None:
            return
        ghash = _compute_graph_hash16(raw_nodes)
        if ghash is None:
            return
        with _LOCK:
            existing = _OBSERVED_BY_HASH.get(ghash)
            if existing is not None:
                existing["repeat_count"] = int(existing.get("repeat_count", 1)) + 1
                if (
                    eff_stage == FX_STAGE_POST_GRAD
                    and existing.get("stage") != FX_STAGE_POST_GRAD
                ):
                    existing["stage"] = FX_STAGE_POST_GRAD
                    existing["source"] = source
                return
        serialized = serialize_fx_graph(gm, source=source, stage=eff_stage)
    except Exception:
        return
    if serialized is None:
        return

    ghash = serialized["graph_hash16"]
    with _LOCK:
        existing = _OBSERVED_BY_HASH.get(ghash)
        if existing is not None:
            existing["repeat_count"] = int(existing.get("repeat_count", 1)) + 1
            if (
                eff_stage == FX_STAGE_POST_GRAD
                and existing.get("stage") != FX_STAGE_POST_GRAD
            ):
                existing["stage"] = FX_STAGE_POST_GRAD
                existing["source"] = source
            return
        if len(_OBSERVED_BY_HASH) >= MAX_FX_GRAPHS:
            # Evict truncated pre-grad / lowest-repeat smallest graphs first so
            # non-truncated post_grad piecewise subgraphs are preserved.
            victim_hash = min(
                _OBSERVED_BY_HASH,
                key=lambda h: (
                    1
                    if _OBSERVED_BY_HASH[h].get("stage") == FX_STAGE_POST_GRAD
                    and not _OBSERVED_BY_HASH[h].get("truncated")
                    else 0,
                    1 if _OBSERVED_BY_HASH[h].get("stage") == FX_STAGE_POST_GRAD else 0,
                    0 if _OBSERVED_BY_HASH[h].get("truncated") else 1,
                    int(_OBSERVED_BY_HASH[h].get("repeat_count", 1)),
                    int(_OBSERVED_BY_HASH[h].get("num_nodes", 0)),
                    h,
                ),
            )
            _OBSERVED_BY_HASH.pop(victim_hash, None)
        serialized["graph_id"] = f"fx_{len(_OBSERVED_BY_HASH)}"
        _OBSERVED_BY_HASH[ghash] = serialized


def _wrap_compile_backend(backend: Callable[..., Any]) -> Callable[..., Any]:
    if getattr(backend, "_gpustack_fx_observed", False):
        return backend

    def _observed_backend(gm: Any, *args: Any, **kwargs: Any) -> Any:
        record_fx_graph(
            gm, source=FX_SOURCE_TORCH_COMPILE_BACKEND, stage=FX_STAGE_PRE_GRAD
        )
        return backend(gm, *args, **kwargs)

    _observed_backend._gpustack_fx_observed = True  # type: ignore[attr-defined]
    return _observed_backend


def _wrap_inner_compile(inner_fn: Callable[..., Any]) -> Callable[..., Any]:
    if getattr(inner_fn, "_gpustack_fx_observed", False):
        return inner_fn

    def _observed_inner(gm: Any, *args: Any, **kwargs: Any) -> Any:
        record_fx_graph(
            gm,
            source=FX_SOURCE_INDUCTOR_COMPILE_FX_INNER,
            stage=FX_STAGE_POST_GRAD,
        )
        return inner_fn(gm, *args, **kwargs)

    _observed_inner._gpustack_fx_observed = True  # type: ignore[attr-defined]
    return _observed_inner


_PATCHED_REFS: list[tuple[Any, str, Any]] = []


def _patch_inductor_compile_fx(compile_fx_mod: Any) -> bool:
    patched = False

    orig_inner = getattr(compile_fx_mod, "compile_fx_inner", None)
    if callable(orig_inner) and not getattr(orig_inner, "_gpustack_fx_observed", False):
        observed_inner = _wrap_inner_compile(orig_inner)
        compile_fx_mod.compile_fx_inner = observed_inner
        with _LOCK:
            _PATCHED_REFS.append((compile_fx_mod, "compile_fx_inner", orig_inner))
        patched = True

    orig_fn = getattr(compile_fx_mod, "compile_fx", None)
    if callable(orig_fn) and not getattr(orig_fn, "_gpustack_fx_observed", False):

        def _observed_compile_fx(model_: Any, *args: Any, **kwargs: Any) -> Any:
            record_fx_graph(
                model_,
                source=FX_SOURCE_INDUCTOR_COMPILE_FX,
                stage=FX_STAGE_PRE_GRAD,
            )
            inner_compile = kwargs.get("inner_compile")
            if callable(inner_compile) and not getattr(
                inner_compile, "_gpustack_fx_observed", False
            ):
                new_kwargs = dict(kwargs)
                new_kwargs["inner_compile"] = _wrap_inner_compile(inner_compile)
                return orig_fn(model_, *args, **new_kwargs)
            return orig_fn(model_, *args, **kwargs)

        _observed_compile_fx._gpustack_fx_observed = True  # type: ignore[attr-defined]
        compile_fx_mod.compile_fx = _observed_compile_fx
        with _LOCK:
            _PATCHED_REFS.append((compile_fx_mod, "compile_fx", orig_fn))
        patched = True

    return patched


def _patch_torch_compile(torch_mod: Any) -> bool:
    orig_compile = getattr(torch_mod, "compile", None)
    if not callable(orig_compile) or getattr(
        orig_compile, "_gpustack_fx_observed", False
    ):
        return False

    def _observed_torch_compile(*args: Any, **kwargs: Any) -> Any:
        new_kwargs = dict(kwargs)
        backend = new_kwargs.get("backend")
        if callable(backend):
            new_kwargs["backend"] = _wrap_compile_backend(backend)
        return orig_compile(*args, **new_kwargs)

    _observed_torch_compile._gpustack_fx_observed = True  # type: ignore[attr-defined]
    torch_mod.compile = _observed_torch_compile
    with _LOCK:
        _PATCHED_REFS.append((torch_mod, "compile", orig_compile))
    return True


def uninstall_fx_observer() -> int:
    """Restore any patched ``torch.compile`` / ``compile_fx`` entrypoints."""
    global _INSTALLED
    with _LOCK:
        refs = list(_PATCHED_REFS)
        _PATCHED_REFS.clear()
        _INSTALLED = False
    restored = 0
    for mod, attr, orig_fn in reversed(refs):
        with contextlib.suppress(Exception):
            cur = getattr(mod, attr, None)
            if getattr(cur, "_gpustack_fx_observed", False):
                setattr(mod, attr, orig_fn)
                restored += 1
    return restored


def install_fx_observer(*, force: bool = False, torch_mod: Any = None) -> bool:
    """Lazily install passive compile-time FX observers in GPU worker processes."""
    global _INSTALLED
    if not force and not _is_sentinel_enabled():
        return False

    patched_any = False
    tmod = torch_mod if torch_mod is not None else sys.modules.get("torch")
    if tmod is not None:
        with contextlib.suppress(Exception):
            patched_any = _patch_torch_compile(tmod) or patched_any

    inductor_mod = sys.modules.get("torch._inductor.compile_fx")
    if inductor_mod is None and tmod is not None and torch_mod is None:
        with contextlib.suppress(Exception):
            import importlib

            inductor_mod = importlib.import_module("torch._inductor.compile_fx")
    if inductor_mod is not None:
        with contextlib.suppress(Exception):
            patched_any = _patch_inductor_compile_fx(inductor_mod) or patched_any

    if patched_any:
        _INSTALLED = True
    return patched_any


def _is_graph_module(mod: Any) -> bool:
    graph = getattr(mod, "graph", None)
    return graph is not None and hasattr(graph, "nodes")


def _is_piecewise_or_backend_holder(obj: Any) -> bool:
    cls_lower = type(obj).__name__.lower()
    if any(
        tok in cls_lower
        for tok in ("piecewisebackend", "vllmbackend", "piecewise", "concretesizeentry")
    ):
        return True
    return any(
        getattr(obj, attr, None) is not None
        for attr in (
            "vllm_backend",
            "split_gm",
            "piecewise_backends",
            "compiled_subgraphs",
            "concrete_size_entries",
        )
    )


_PIECEWISE_WALK_ATTRS: tuple[str, ...] = (
    "vllm_backend",
    "backend",
    "split_gm",
    "piecewise_backends",
    "subgraphs",
    "compiled_subgraphs",
    "compiled_callable",
    "compiled_model",
    "concrete_size_entries",
    "entries",
    "runnable",
    "compiled_graph_for_general_shape",
    "graph",
    "gm",
    "graph_module",
    "submodules",
    "model",
)


def _walk_piecewise_subgraphs(
    *,
    model: Any = None,
    runner: Any = None,
    include_generic_live_modules: bool = False,
    max_graphs: int = MAX_FX_GRAPHS,
) -> list[dict[str, Any]]:
    """Inspect PiecewiseBackend/VllmBackend sub-compiled callables (and optional live GraphModules)."""
    discovered_by_hash: dict[str, dict[str, Any]] = {}
    visited: set[int] = set()
    # Queue tuples of (obj, from_piecewise_backend).
    queue: list[tuple[Any, bool]] = []
    for root in (model, runner):
        if root is not None:
            queue.append((root, _is_piecewise_or_backend_holder(root)))

    def _record_live(gm: Any, *, is_piecewise: bool) -> None:
        stage = FX_STAGE_POST_GRAD if is_piecewise else FX_STAGE_LIVE_MODULE
        serialized = serialize_fx_graph(
            gm, source=FX_SOURCE_LIVE_GRAPH_MODULE, stage=stage
        )
        if serialized is None:
            return
        ghash = serialized["graph_hash16"]
        existing = discovered_by_hash.get(ghash)
        if existing is not None:
            existing["repeat_count"] = int(existing.get("repeat_count", 1)) + 1
            if (
                stage == FX_STAGE_POST_GRAD
                and existing.get("stage") != FX_STAGE_POST_GRAD
            ):
                existing["stage"] = FX_STAGE_POST_GRAD
        elif len(discovered_by_hash) < max_graphs * 2:
            discovered_by_hash[ghash] = serialized

    def _enqueue(val: Any, *, from_pw: bool) -> None:
        if val is None or isinstance(val, (bool, int, float, str, bytes)):
            return
        oid = id(val)
        if oid in visited or len(visited) >= 2048:
            return
        if isinstance(val, (list, tuple, set)):
            visited.add(oid)
            for item in list(val)[:64]:
                _enqueue(item, from_pw=from_pw)
            return
        if isinstance(val, Mapping):
            visited.add(oid)
            for item in list(val.values())[:64]:
                _enqueue(item, from_pw=from_pw)
            return
        queue.append((val, from_pw or _is_piecewise_or_backend_holder(val)))

    while queue and len(visited) < 2048:
        obj, from_pw = queue.pop(0)
        oid = id(obj)
        if oid in visited:
            continue
        visited.add(oid)

        is_pw = from_pw or _is_piecewise_or_backend_holder(obj)

        if _is_graph_module(obj):
            if is_pw or include_generic_live_modules:
                _record_live(obj, is_piecewise=is_pw)
            # A split_gm GraphModule may itself own PiecewiseBackend / submod_* children.
            named_mods = getattr(obj, "named_modules", None)
            if callable(named_mods):
                with contextlib.suppress(Exception):
                    for idx, (_mname, submod) in enumerate(named_mods()):
                        if idx >= 512:
                            break
                        if submod is obj:
                            continue
                        if _is_graph_module(submod) or _is_piecewise_or_backend_holder(
                            submod
                        ):
                            _enqueue(submod, from_pw=is_pw)
            continue

        # Walk explicit PiecewiseBackend / VllmBackend / runner attributes.
        for attr in _PIECEWISE_WALK_ATTRS:
            val = getattr(obj, attr, None)
            if val is None or val is obj:
                continue
            attr_is_pw = is_pw or attr in (
                "vllm_backend",
                "split_gm",
                "piecewise_backends",
                "subgraphs",
                "compiled_subgraphs",
                "concrete_size_entries",
                "compiled_graph_for_general_shape",
            )
            _enqueue(val, from_pw=attr_is_pw)

        named_mods = getattr(obj, "named_modules", None)
        if callable(named_mods):
            with contextlib.suppress(Exception):
                for idx, (_mname, submod) in enumerate(named_mods()):
                    if idx >= 512:
                        break
                    if submod is obj:
                        continue
                    sub_is_pw = is_pw or _is_piecewise_or_backend_holder(submod)
                    if _is_graph_module(submod) and (
                        sub_is_pw or include_generic_live_modules
                    ):
                        _record_live(submod, is_piecewise=sub_is_pw)
                        if id(submod) not in visited:
                            visited.add(id(submod))
                            sub_named = getattr(submod, "named_modules", None)
                            if callable(sub_named):
                                with contextlib.suppress(Exception):
                                    for cidx, (_cname, cmod) in enumerate(sub_named()):
                                        if cidx >= 512:
                                            break
                                        if cmod is submod:
                                            continue
                                        if _is_piecewise_or_backend_holder(cmod):
                                            _enqueue(cmod, from_pw=True)
                    elif sub_is_pw:
                        _enqueue(submod, from_pw=True)

    return list(discovered_by_hash.values())


def _graph_priority_key(g: dict[str, Any]) -> tuple[int, int, int, int, int, str]:
    is_post_grad = (
        g.get("stage") == FX_STAGE_POST_GRAD
        or g.get("source") == FX_SOURCE_INDUCTOR_COMPILE_FX_INNER
    )
    is_truncated = bool(g.get("truncated", False))
    return (
        0 if (is_post_grad and not is_truncated) else 1,
        0 if not is_truncated else 1,
        0 if is_post_grad else 1,
        -int(g.get("repeat_count", 1)),
        -int(g.get("num_nodes", 0)),
        str(g.get("graph_hash16", "")),
    )


def _bound_fx_graphs_by_bytes(
    graphs: list[dict[str, Any]],
    *,
    max_graphs: int = MAX_FX_GRAPHS,
    max_bytes: int = MAX_FX_GRAPHS_BYTES,
) -> list[dict[str, Any]]:
    ordered = sorted(graphs, key=_graph_priority_key)[:max_graphs]

    selected: list[dict[str, Any]] = []
    running_bytes = 2  # "[]"
    for idx, item in enumerate(ordered):
        copy_item = dict(item)
        copy_item["graph_id"] = f"fx_{idx}"
        encoded_len = len(
            json.dumps(copy_item, separators=(",", ":"), allow_nan=False).encode(
                "utf-8"
            )
        )
        sep = 1 if selected else 0
        if running_bytes + sep + encoded_len > max_bytes:
            continue
        selected.append(copy_item)
        running_bytes += sep + encoded_len
    return selected


def collect_fx_graph_snapshots(
    *,
    model: Any = None,
    runner: Any = None,
    max_graphs: int = MAX_FX_GRAPHS,
    max_bytes: int = MAX_FX_GRAPHS_BYTES,
) -> list[dict[str, Any]]:
    """Return bounded JSON-safe FX graph snapshots from compile buffer or piecewise/module walk."""
    with _LOCK:
        captured = [dict(g) for g in _OBSERVED_BY_HASH.values()]

    has_clean_post_grad = any(
        (
            g.get("stage") == FX_STAGE_POST_GRAD
            or g.get("source") == FX_SOURCE_INDUCTOR_COMPILE_FX_INNER
        )
        and not bool(g.get("truncated", False))
        for g in captured
    )

    if not captured:
        if model is None and runner is None:
            return []
        fallback = _walk_piecewise_subgraphs(
            model=model,
            runner=runner,
            include_generic_live_modules=True,
            max_graphs=max_graphs,
        )
        return _bound_fx_graphs_by_bytes(
            fallback,
            max_graphs=max_graphs,
            max_bytes=max_bytes,
        )

    if not has_clean_post_grad and (model is not None or runner is not None):
        piecewise = _walk_piecewise_subgraphs(
            model=model,
            runner=runner,
            include_generic_live_modules=False,
            max_graphs=max_graphs,
        )
        if piecewise:
            by_hash: dict[str, dict[str, Any]] = {
                str(g.get("graph_hash16", "")): dict(g) for g in captured
            }
            for item in piecewise:
                ghash = str(item.get("graph_hash16", ""))
                existing = by_hash.get(ghash)
                if existing is not None:
                    if (
                        item.get("stage") == FX_STAGE_POST_GRAD
                        and existing.get("stage") != FX_STAGE_POST_GRAD
                    ):
                        existing["stage"] = FX_STAGE_POST_GRAD
                    existing["repeat_count"] = max(
                        int(existing.get("repeat_count", 1)),
                        int(item.get("repeat_count", 1)),
                    )
                else:
                    by_hash[ghash] = item
            captured = list(by_hash.values())

    return _bound_fx_graphs_by_bytes(
        captured, max_graphs=max_graphs, max_bytes=max_bytes
    )


def reset_fx_observer_state() -> None:
    """Clear observed FX graph snapshots (for unit tests)."""
    global _INSTALLED
    with _LOCK:
        _OBSERVED_BY_HASH.clear()
        _INSTALLED = False


__all__ = [
    "FX_SOURCE_INDUCTOR_COMPILE_FX",
    "FX_SOURCE_INDUCTOR_COMPILE_FX_INNER",
    "FX_SOURCE_LIVE_GRAPH_MODULE",
    "FX_SOURCE_TORCH_COMPILE_BACKEND",
    "FX_STAGE_LIVE_MODULE",
    "FX_STAGE_POST_GRAD",
    "FX_STAGE_PRE_GRAD",
    "MAX_FX_ARGS_PER_NODE",
    "MAX_FX_GRAPHS",
    "MAX_FX_GRAPHS_BYTES",
    "MAX_FX_NODES_PER_GRAPH",
    "MAX_FX_STR_LEN",
    "collect_fx_graph_snapshots",
    "install_fx_observer",
    "record_fx_graph",
    "reset_fx_observer_state",
    "serialize_fx_graph",
    "uninstall_fx_observer",
]
