"""Generic vLLM and SGLang fused_moe runtime dispatch hooks and M2 capability advertisement."""

from __future__ import annotations

import hashlib
import inspect
import logging
import os
import sys
import threading
from collections.abc import Callable
from functools import wraps
from typing import Any

from gpustack_engine_sentinel.kernel_loader import (
    UNSUPPORTED_KERNEL_ARTIFACT_ERROR,
    KernelLoadStatus,
    LoadedKernelOverride,
    ensure_process_kernels_loaded,
    get_process_kernel_registry,
    patch_torch_cuda_graph,
)
from gpustack_engine_sentinel.protocol import ENV_KERNEL_ARTIFACT_DIR
from gpustack_engine_sentinel.verifier_families.moe_gemm import (
    M2_OP_FAMILIES,
    OP_FP8_BLOCK_SCALED_GEMM,
    OP_MOE_GROUPED_GEMM,
    get_m2_op_hook_capability,
    supports_fp8_block_scaled_gemm,
    tensors_alias_or_overlap,
)
from gpustack_engine_sentinel.verifier_families.standard_ops import (
    FP8_DTYPE_NAMES,
    canonical_dtype_name,
)

LOGGER = logging.getLogger(__name__)

VLLM_FUSED_MOE_TARGETS: frozenset[str] = frozenset(
    {
        "vllm.model_executor.layers.fused_moe",
        "vllm.model_executor.layers.fused_moe.fused_moe",
        "vllm.model_executor.layers.fused_moe.layer",
    }
)

SGLANG_FUSED_MOE_TARGETS: frozenset[str] = frozenset(
    {
        "sglang.srt.layers.moe.fused_moe_triton",
        "sglang.srt.layers.moe.fused_moe_triton.fused_moe",
        "sglang.srt.layers.moe.ep_moe.layer",
        "sglang.srt.layers.moe.fused_moe_native",
    }
)

MOE_HOOK_TARGETS: frozenset[str] = VLLM_FUSED_MOE_TARGETS | SGLANG_FUSED_MOE_TARGETS

_MOE_GROUPED_FN_NAMES: tuple[str, ...] = (
    "fused_experts",
    "fused_experts_impl",
    "fused_moe",
    "invoke_fused_moe_kernel",
    "moe_grouped_gemm",
)

_FP8_BLOCK_SCALED_FN_NAMES: tuple[str, ...] = (
    "w8a8_block_fp8_matmul",
    "fp8_block_scaled_gemm",
    "cutlass_block_fp8_moe_mm",
)

_MOE_CLASS_NAMES: tuple[str, ...] = (
    "FusedMoE",
    "UnquantizedFusedMoEMethod",
    "Fp8MoEMethod",
    "FusedMoEMethodBase",
    "EPMoE",
)

_MOE_METHOD_NAMES: tuple[str, ...] = (
    "apply",
    "forward_cuda",
    "forward_hip",
    "forward_oot",
    "forward_native",
    "forward",
)

_MOE_DISPATCH_GUARD = threading.local()
_MOE_CUSTOM_OPS: dict[str, Callable[..., Any]] = {}
_MOE_CUSTOM_OP_LOCK = threading.Lock()
_MOE_COMPILED_FALLBACK = object()


def advertise_moe_capabilities(
    engine: str | None,
    engine_version: str | None = None,
    *,
    manufacturer: str | None = None,
    architecture: str | None = None,
) -> dict[str, str]:
    """Return M2 op_hooks capability map for (engine, engine_version, manufacturer, architecture)."""
    eff_mfr = (
        manufacturer
        if manufacturer is not None
        else os.environ.get("GPUSTACK_HARDWARE_MANUFACTURER")
    )
    eff_arch = (
        architecture
        if architecture is not None
        else os.environ.get("GPUSTACK_HARDWARE_ARCHITECTURE")
    )
    return {
        OP_MOE_GROUPED_GEMM: get_m2_op_hook_capability(
            engine,
            engine_version,
            OP_MOE_GROUPED_GEMM,
            manufacturer=eff_mfr,
            architecture=eff_arch,
        ),
        OP_FP8_BLOCK_SCALED_GEMM: get_m2_op_hook_capability(
            engine,
            engine_version,
            OP_FP8_BLOCK_SCALED_GEMM,
            manufacturer=eff_mfr,
            architecture=eff_arch,
        ),
    }


def _shape_tuple(obj: Any) -> tuple[int, ...] | None:
    shape = getattr(obj, "shape", None)
    if shape is None:
        return None
    try:
        return tuple(int(d) for d in shape)
    except (TypeError, ValueError):
        return None


def _dtype_name(obj: Any) -> str:
    return canonical_dtype_name(getattr(obj, "dtype", None))


def _is_fp8_call(
    instance: Any,
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
) -> bool:
    if kwargs.get("use_fp8_w8a8") is True:
        return True
    if kwargs.get("block_shape") is not None and (
        kwargs.get("w1_scale") is not None
        or kwargs.get("b_scale") is not None
        or kwargs.get("a_scale") is not None
    ):
        return True
    if instance is not None and (
        bool(getattr(instance, "use_fp8_w8a8", False))
        or bool(getattr(instance, "block_quant", False))
    ):
        return True
    for item in (*args[:4], *kwargs.values()):
        if _shape_tuple(item) is not None and _dtype_name(item) in FP8_DTYPE_NAMES:
            return True
    return False


def _extract_moe_tensors(
    instance: Any,
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
) -> tuple[Any, Any]:
    """Extract (activation_tensor, weight_tensor) from generic vLLM/SGLang fused_moe calls."""
    act = None
    weight = None

    # Method signature `apply(self, layer, x, router_logits, ...)` in vLLM MoE methods:
    if (
        len(args) >= 2
        and _shape_tuple(args[0]) is None
        and _shape_tuple(args[1]) is not None
    ):
        layer_obj = args[0]
        act = args[1]
        weight = getattr(layer_obj, "w13_weight", getattr(layer_obj, "w1", None))
        return act, weight

    for key in ("hidden_states", "x", "a"):
        if key in kwargs and _shape_tuple(kwargs[key]) is not None:
            act = kwargs[key]
            break
    if act is None:
        for item in args:
            if _shape_tuple(item) is not None:
                act = item
                break

    for key in ("w1", "weights", "w13_weight", "b"):
        if key in kwargs and _shape_tuple(kwargs[key]) is not None:
            weight = kwargs[key]
            break
    if weight is None:
        seen_act = False
        for item in args:
            if item is act and not seen_act:
                seen_act = True
                continue
            shp = _shape_tuple(item)
            if shp is not None and len(shp) in (2, 3):
                weight = item
                break
    if weight is None and instance is not None:
        weight = getattr(
            instance,
            "w13_weight",
            getattr(instance, "w1", getattr(instance, "weights", None)),
        )
    return act, weight


def _matches_moe_const_axes(
    override: LoadedKernelOverride,
    instance: Any,
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
) -> bool:
    if not override.const_axes:
        return True

    act, weight = _extract_moe_tensors(instance, args, kwargs)
    act_shape = _shape_tuple(act)
    w_shape = _shape_tuple(weight)

    for axis_name, expected in override.const_axes.items():
        ax = axis_name.lower()
        if ax in ("hidden_size", "k"):
            if act_shape and len(act_shape) >= 2:
                if act_shape[-1] != expected:
                    return False
            elif w_shape and len(w_shape) >= 2:
                if w_shape[-1] != expected:
                    return False
            elif (
                instance is not None
                and getattr(instance, "hidden_size", None) == expected
            ):
                continue
            else:
                return False
        elif ax in ("num_experts_local", "num_local_experts", "num_experts"):
            if w_shape and len(w_shape) == 3:
                if w_shape[0] != expected:
                    return False
            elif instance is not None:
                inst_exp = getattr(
                    instance,
                    "num_local_experts",
                    getattr(
                        instance,
                        "local_num_experts",
                        getattr(instance, "num_experts", None),
                    ),
                )
                if inst_exp != expected:
                    return False
            else:
                return False
        elif ax in ("intermediate_size_local", "out_dim", "n"):
            if w_shape and len(w_shape) == 3:
                if w_shape[1] != expected and w_shape[1] // 2 != expected:
                    return False
            elif w_shape and len(w_shape) == 2:
                if w_shape[0] != expected:
                    return False
            elif instance is not None:
                inst_inter = getattr(
                    instance,
                    "intermediate_size_per_partition",
                    getattr(instance, "intermediate_size", None),
                )
                if inst_inter != expected:
                    return False
            else:
                return False
        elif ax == "top_k":
            topk_ids = kwargs.get("topk_ids")
            if topk_ids is None and len(args) >= 5:
                cand_ids = args[4]
                if _shape_tuple(cand_ids) is not None:
                    topk_ids = cand_ids
            tk_shape = _shape_tuple(topk_ids)
            if tk_shape and len(tk_shape) >= 2:
                if tk_shape[-1] != expected:
                    return False
            elif (
                instance is not None
                and getattr(instance, "top_k", None) is not None
                and getattr(instance, "top_k", None) != expected
            ):
                return False
        elif ax in ("block_n", "block_k"):
            block_shape = kwargs.get("block_shape")
            if isinstance(block_shape, (tuple, list)) and len(block_shape) == 2:
                idx = 0 if ax == "block_n" else 1
                if int(block_shape[idx]) != expected:
                    return False
        else:
            if instance is not None and getattr(instance, axis_name, None) == expected:
                continue
            return False
    return True


def _infer_moe_output_shape(
    override: LoadedKernelOverride | None,
    act: Any,
    weight: Any,
    kwargs: dict[str, Any],
) -> tuple[int, ...] | None:
    act_shape = _shape_tuple(act)
    if act_shape is None or not act_shape:
        return None
    w_shape = _shape_tuple(weight)

    const_axes = getattr(override, "const_axes", None) or {}
    declared_n: int | None = None
    for axis_key in ("out_dim", "n"):
        if axis_key in const_axes:
            declared_n = int(const_axes[axis_key])
            break

    n_dim: int | None = None
    if w_shape is not None:
        if len(w_shape) == 2:
            if w_shape[1] != act_shape[-1]:
                return None
            n_dim = w_shape[0]
        elif len(w_shape) == 3:
            if w_shape[2] != act_shape[-1] and w_shape[1] == act_shape[-1]:
                n_dim = act_shape[-1]
            else:
                if w_shape[2] != act_shape[-1]:
                    return None
                has_w2 = kwargs.get("w2") is not None
                n_dim = act_shape[-1] if has_w2 else w_shape[1]
        else:
            if declared_n is None:
                return None
            n_dim = declared_n
    else:
        n_dim = declared_n if declared_n is not None else act_shape[-1]

    if declared_n is not None and n_dim != declared_n:
        return None
    if n_dim is None or n_dim <= 0:
        return None
    return (*act_shape[:-1], n_dim)


def _infer_moe_output_dtype(act: Any, torch_mod: Any | None) -> Any:
    out_dt = getattr(act, "dtype", None)
    if torch_mod is not None and _dtype_name(act) in FP8_DTYPE_NAMES:
        out_dt = getattr(torch_mod, "bfloat16", out_dt)
    return out_dt


def _allocate_runtime_dps_out(
    override: LoadedKernelOverride | None,
    act: Any,
    weight: Any,
    kwargs: dict[str, Any],
    torch_mod: Any | None,
) -> Any:
    supplied = kwargs.get("out")
    if supplied is not None and _shape_tuple(supplied) is not None:
        return supplied

    act_shape = _shape_tuple(act)
    out_shape = _infer_moe_output_shape(override, act, weight, kwargs)
    if out_shape is None or act_shape is None:
        return None
    if torch_mod is not None and callable(getattr(torch_mod, "empty", None)):
        out_dt = _infer_moe_output_dtype(act, torch_mod)
        return torch_mod.empty(
            out_shape,
            device=getattr(act, "device", "cuda"),
            dtype=out_dt,
        )

    clone_fn = getattr(act, "clone", None)
    if callable(clone_fn) and out_shape == act_shape:
        return clone_fn()
    return None


def _invoke_moe_override(
    fn: Callable[..., Any],
    sig: inspect.Signature,
    override: LoadedKernelOverride,
    instance: Any,
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
    torch_mod: Any | None,
) -> tuple[bool, Any]:
    dps = bool(getattr(override, "destination_passing_style", False))
    if dps and override.op_family not in M2_OP_FAMILIES:
        raise RuntimeError(
            f"destination_passing_style is forbidden for non-M2 opFamily {override.op_family!r}"
        )

    call_kwargs = dict(kwargs)
    out_buf = None
    if dps:
        act, weight = _extract_moe_tensors(instance, args, call_kwargs)
        out_buf = _allocate_runtime_dps_out(
            override, act, weight, call_kwargs, torch_mod
        )
        if out_buf is None:
            return False, None
        for item in args:
            if _shape_tuple(item) is not None and tensors_alias_or_overlap(
                out_buf, item
            ):
                raise ValueError("Destination output buffer aliases MoE input tensor")
        if "out" in sig.parameters or any(
            p.kind == inspect.Parameter.VAR_KEYWORD for p in sig.parameters.values()
        ):
            call_kwargs["out"] = out_buf
        else:
            args = (*args, out_buf)

    try:
        sig.bind(*args, **call_kwargs)
    except TypeError:
        return False, None

    res = fn(*args, **call_kwargs)
    if dps:
        return True, out_buf if res is None else res
    if res is None:
        raise RuntimeError("Return-value MoE override returned None")
    return True, res


def _get_torch_is_compiling() -> Callable[[], bool] | None:
    torch_mod = sys.modules.get("torch")
    if torch_mod is None:
        return None
    compiler_mod = getattr(torch_mod, "compiler", None)
    fn = getattr(compiler_mod, "is_compiling", None)
    if callable(fn):
        return fn
    dynamo_mod = getattr(torch_mod, "_dynamo", None)
    fn = getattr(dynamo_mod, "is_compiling", None)
    return fn if callable(fn) else None


def _ensure_moe_torch_custom_op(
    override: LoadedKernelOverride,
    orig_fn: Callable[..., Any],
    target_name: str,
    *,
    arity: int = 3,
) -> Callable[..., Any] | None:
    """Register a Dynamo/fullgraph-safe torch.library.custom_op for M2 MoE/FP8 GEMM overrides."""
    if arity < 2 or arity > 12:
        return None
    torch_mod = sys.modules.get("torch")
    if torch_mod is None:
        return None
    lib_mod = getattr(torch_mod, "library", None)
    custom_op_fn = getattr(lib_mod, "custom_op", None)
    if not callable(custom_op_fn):
        return None

    key_hash = hashlib.sha256(
        f"{override.local_kernel_key}:{target_name}:{arity}".encode()
    ).hexdigest()[:16]
    qualname = f"gpustack_forged::moe_{override.op_family}_{key_hash}_a{arity}"

    with _MOE_CUSTOM_OP_LOCK:
        existing = _MOE_CUSTOM_OPS.get(qualname)
        if existing is not None:
            return existing

        loaded_holder: list[tuple[Callable[..., Any], inspect.Signature] | None] = []
        failed_holder = [False]

        def _load_fn() -> tuple[Callable[..., Any], inspect.Signature] | None:
            if failed_holder[0]:
                return None
            registry = get_process_kernel_registry()
            if registry.is_override_disabled(override.local_kernel_key):
                failed_holder[0] = True
                return None
            if not loaded_holder:
                try:
                    fn = override.load_callable()
                    loaded_holder.append((fn, inspect.signature(fn)))
                except Exception:
                    failed_holder[0] = True
                    registry.record_runtime_error(
                        override.local_kernel_key,
                        UNSUPPORTED_KERNEL_ARTIFACT_ERROR,
                    )
                    return None
            return loaded_holder[0]

        try:

            def _impl(*t_args: Any) -> Any:
                registry = get_process_kernel_registry()
                pair = _load_fn()
                if pair is not None:
                    fn, sig = pair
                    try:
                        ok, out = _invoke_moe_override(
                            fn, sig, override, None, t_args, {}, torch_mod
                        )
                    except Exception:
                        failed_holder[0] = True
                        registry.record_runtime_error(
                            override.local_kernel_key,
                            UNSUPPORTED_KERNEL_ARTIFACT_ERROR,
                        )
                        registry.record_runtime_fallback(
                            override.local_kernel_key, torch_mod=torch_mod
                        )
                    else:
                        if ok:
                            registry.record_execution_hit(
                                override.local_kernel_key,
                                compiled=True,
                                torch_mod=torch_mod,
                            )
                            return out
                        registry.record_compile_bypass(
                            override.local_kernel_key, torch_mod=torch_mod
                        )
                        return orig_fn(*t_args)
                else:
                    registry.record_runtime_fallback(
                        override.local_kernel_key, torch_mod=torch_mod
                    )
                return orig_fn(*t_args)

            schema_args = ", ".join(f"Tensor arg{idx}" for idx in range(arity))
            op = custom_op_fn(
                qualname,
                _impl,
                mutates_args=(),
                schema=f"({schema_args}) -> Tensor",
            )

            def _fake_moe(*fake_args: Any) -> Any:
                x = fake_args[0]
                w = fake_args[1] if len(fake_args) > 1 else None
                out_shape = _infer_moe_output_shape(override, x, w, {})
                empty_fn = getattr(torch_mod, "empty", None)
                if out_shape is not None and callable(empty_fn):
                    return empty_fn(
                        out_shape,
                        dtype=_infer_moe_output_dtype(x, torch_mod),
                        device=getattr(x, "device", "meta"),
                    )
                empty_like = getattr(torch_mod, "empty_like", None)
                return empty_like(x) if callable(empty_like) else x

            op.register_fake(_fake_moe)
        except Exception:
            LOGGER.debug(
                "Could not register MoE custom_op %s; compiled graph will use stock op",
                qualname,
                exc_info=True,
            )
            return None

        _MOE_CUSTOM_OPS[qualname] = op
        return op


def _select_candidate_overrides(
    overrides_by_family: dict[str, list[LoadedKernelOverride]],
    *,
    preferred_family: str | None,
    instance: Any,
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
) -> list[LoadedKernelOverride]:
    fp8_call = _is_fp8_call(instance, args, kwargs)
    arch = os.environ.get("GPUSTACK_HARDWARE_ARCHITECTURE")
    mfr = os.environ.get("GPUSTACK_HARDWARE_MANUFACTURER")
    fp8_arch_ok = supports_fp8_block_scaled_gemm(arch, manufacturer=mfr)

    ordered: list[LoadedKernelOverride] = []
    if preferred_family == OP_FP8_BLOCK_SCALED_GEMM or fp8_call:
        if fp8_arch_ok:
            ordered.extend(overrides_by_family.get(OP_FP8_BLOCK_SCALED_GEMM, ()))
        if preferred_family != OP_FP8_BLOCK_SCALED_GEMM:
            ordered.extend(overrides_by_family.get(OP_MOE_GROUPED_GEMM, ()))
    else:
        ordered.extend(overrides_by_family.get(OP_MOE_GROUPED_GEMM, ()))
    return [ov for ov in ordered if ov.dispatchable]


def make_moe_dispatch_wrapper(
    orig_fn: Callable[..., Any],
    *,
    overrides_by_family: dict[str, list[LoadedKernelOverride]],
    preferred_family: str | None,
    is_method: bool,
    target_name: str,
) -> Callable[..., Any]:
    """Wrap a vLLM or SGLang fused_moe function or method with telemetry and CUDAGraph binding."""
    loaded_cache: dict[str, tuple[Callable[..., Any], inspect.Signature] | None] = {}
    patch_torch_cuda_graph()
    is_compiling_fn = _get_torch_is_compiling()

    def _run_compiled(
        instance: Any,
        args: tuple[Any, ...],
        kwargs: dict[str, Any],
    ) -> Any:
        torch_mod = sys.modules.get("torch")
        registry = get_process_kernel_registry()
        candidates = _select_candidate_overrides(
            overrides_by_family,
            preferred_family=preferred_family,
            instance=instance,
            args=args,
            kwargs=kwargs,
        )
        tensor_cls = (
            getattr(torch_mod, "Tensor", None) if torch_mod is not None else None
        )
        all_tensors = (
            all(isinstance(a, tensor_cls) for a in args)
            if isinstance(tensor_cls, type)
            else all(_shape_tuple(a) is not None for a in args)
        )
        dynamo_fn = getattr(
            getattr(torch_mod, "compiler", None), "is_dynamo_compiling", None
        )
        in_dynamo = callable(dynamo_fn) and dynamo_fn()
        for ov in candidates:
            if not _matches_moe_const_axes(ov, instance, args, kwargs):
                if not in_dynamo:
                    registry.record_shape_mismatch(ov.local_kernel_key)
                continue
            if instance is None and not kwargs and 2 <= len(args) <= 12 and all_tensors:
                custom_op = _ensure_moe_torch_custom_op(
                    ov, orig_fn, target_name, arity=len(args)
                )
                if custom_op is not None:
                    return custom_op(*args)
            if not in_dynamo:
                registry.record_compile_bypass(ov.local_kernel_key, torch_mod=torch_mod)
            continue
        return _MOE_COMPILED_FALLBACK

    def _run_eager_or_capture(
        instance: Any,
        args: tuple[Any, ...],
        kwargs: dict[str, Any],
    ) -> tuple[bool, Any]:
        if getattr(_MOE_DISPATCH_GUARD, "active", False):
            return False, None
        torch_mod = sys.modules.get("torch")
        patch_torch_cuda_graph()
        registry = get_process_kernel_registry()
        candidates = _select_candidate_overrides(
            overrides_by_family,
            preferred_family=preferred_family,
            instance=instance,
            args=args,
            kwargs=kwargs,
        )
        for ov in candidates:
            if not _matches_moe_const_axes(ov, instance, args, kwargs):
                registry.record_shape_mismatch(ov.local_kernel_key)
                continue
            if registry.is_override_disabled(ov.local_kernel_key):
                registry.record_runtime_fallback(
                    ov.local_kernel_key, torch_mod=torch_mod
                )
                continue
            cached = loaded_cache.get(ov.local_kernel_key)
            if ov.local_kernel_key not in loaded_cache:
                try:
                    fn = ov.load_callable()
                    cached = (fn, inspect.signature(fn))
                except Exception:
                    registry.record_runtime_error(
                        ov.local_kernel_key,
                        UNSUPPORTED_KERNEL_ARTIFACT_ERROR,
                    )
                    cached = None
                loaded_cache[ov.local_kernel_key] = cached
            if cached is None:
                registry.record_runtime_fallback(
                    ov.local_kernel_key, torch_mod=torch_mod
                )
                continue

            fn, sig = cached
            _MOE_DISPATCH_GUARD.active = True
            try:
                ok, result = _invoke_moe_override(
                    fn, sig, ov, instance, args, kwargs, torch_mod
                )
            except Exception:
                loaded_cache[ov.local_kernel_key] = None
                registry.record_runtime_error(
                    ov.local_kernel_key,
                    UNSUPPORTED_KERNEL_ARTIFACT_ERROR,
                )
                registry.record_runtime_fallback(
                    ov.local_kernel_key, torch_mod=torch_mod
                )
                continue
            finally:
                _MOE_DISPATCH_GUARD.active = False

            if ok:
                registry.record_execution_hit(
                    ov.local_kernel_key, compiled=False, torch_mod=torch_mod
                )
                return True, result
            registry.record_shape_mismatch(ov.local_kernel_key)
        return False, None

    if not is_method:

        @wraps(orig_fn)
        def _fn_wrapper(*args: Any, **kwargs: Any) -> Any:
            nonlocal is_compiling_fn
            if is_compiling_fn is None and "torch" in sys.modules:
                is_compiling_fn = _get_torch_is_compiling()
            if is_compiling_fn is not None and is_compiling_fn():
                comp_res = _run_compiled(None, args, kwargs)
                if comp_res is not _MOE_COMPILED_FALLBACK:
                    return comp_res
                return orig_fn(*args, **kwargs)
            hit, res = _run_eager_or_capture(None, args, kwargs)
            if hit:
                return res
            return orig_fn(*args, **kwargs)

        _fn_wrapper._gpustack_moe_wrapped = True  # type: ignore[attr-defined]
        return _fn_wrapper

    @wraps(orig_fn)
    def _method_wrapper(self: Any, *args: Any, **kwargs: Any) -> Any:
        nonlocal is_compiling_fn
        if is_compiling_fn is None and "torch" in sys.modules:
            is_compiling_fn = _get_torch_is_compiling()
        if is_compiling_fn is not None and is_compiling_fn():
            comp_res = _run_compiled(self, args, kwargs)
            if comp_res is not _MOE_COMPILED_FALLBACK:
                return comp_res
            return orig_fn(self, *args, **kwargs)
        hit, res = _run_eager_or_capture(self, args, kwargs)
        if hit:
            return res
        return orig_fn(self, *args, **kwargs)

    _method_wrapper._gpustack_moe_wrapped = True  # type: ignore[attr-defined]
    return _method_wrapper


def _wrap_moe_class(
    cls: type[Any],
    *,
    overrides_by_family: dict[str, list[LoadedKernelOverride]],
    target_name: str,
) -> bool:
    wrapped_any = False
    preferred = (
        OP_FP8_BLOCK_SCALED_GEMM
        if "fp8" in cls.__name__.lower()
        else OP_MOE_GROUPED_GEMM
    )
    for method_name in _MOE_METHOD_NAMES:
        raw_attr = cls.__dict__.get(method_name)
        if raw_attr is None:
            continue
        is_static = isinstance(raw_attr, staticmethod)
        orig_fn = raw_attr.__func__ if is_static else raw_attr
        if not callable(orig_fn) or getattr(orig_fn, "_gpustack_moe_wrapped", False):
            continue
        wrapped = make_moe_dispatch_wrapper(
            orig_fn,
            overrides_by_family=overrides_by_family,
            preferred_family=preferred,
            is_method=not is_static,
            target_name=f"{target_name}.{cls.__name__}.{method_name}",
        )
        setattr(cls, method_name, staticmethod(wrapped) if is_static else wrapped)
        wrapped_any = True
        # Only wrap the primary platform/apply method when present so self.forward -> self.forward_cuda
        # does not double-dispatch.
        if method_name in (
            "apply",
            "forward_cuda",
            "forward_hip",
            "forward_oot",
            "forward_native",
        ):
            break
    return wrapped_any


def _attach_moe_hooks(
    mod: Any,
    *,
    target_name: str,
    engine: str,
) -> KernelLoadStatus:
    registry = get_process_kernel_registry()
    if not os.environ.get(ENV_KERNEL_ARTIFACT_DIR, "").strip():
        return registry.status

    status = ensure_process_kernels_loaded(engine=engine)
    registry.mark_target_hooked(target_name)
    if getattr(mod, "_gpustack_moe_dispatch_patched", False):
        return status

    arch = os.environ.get("GPUSTACK_HARDWARE_ARCHITECTURE")
    mfr = os.environ.get("GPUSTACK_HARDWARE_MANUFACTURER")
    fp8_ok = supports_fp8_block_scaled_gemm(arch, manufacturer=mfr)

    by_family: dict[str, list[LoadedKernelOverride]] = {}
    for ov in status.overrides.values():
        if not ov.dispatchable or ov.op_family not in M2_OP_FAMILIES:
            continue
        if ov.op_family == OP_FP8_BLOCK_SCALED_GEMM and not fp8_ok:
            continue
        by_family.setdefault(ov.op_family, []).append(ov)

    mod._gpustack_moe_capabilities = advertise_moe_capabilities(
        engine,
        os.environ.get("GPUSTACK_ENGINE_VERSION"),
        manufacturer=mfr,
        architecture=arch,
    )
    mod._gpustack_moe_overrides = {fam: list(items) for fam, items in by_family.items()}

    if by_family:
        for fn_name in _MOE_GROUPED_FN_NAMES:
            fn = getattr(mod, fn_name, None)
            if (
                callable(fn)
                and not isinstance(fn, type)
                and not getattr(fn, "_gpustack_moe_wrapped", False)
            ):
                setattr(
                    mod,
                    fn_name,
                    make_moe_dispatch_wrapper(
                        fn,
                        overrides_by_family=by_family,
                        preferred_family=OP_MOE_GROUPED_GEMM,
                        is_method=False,
                        target_name=f"{target_name}.{fn_name}",
                    ),
                )

        for fn_name in _FP8_BLOCK_SCALED_FN_NAMES:
            fn = getattr(mod, fn_name, None)
            if (
                callable(fn)
                and not isinstance(fn, type)
                and not getattr(fn, "_gpustack_moe_wrapped", False)
            ):
                setattr(
                    mod,
                    fn_name,
                    make_moe_dispatch_wrapper(
                        fn,
                        overrides_by_family=by_family,
                        preferred_family=OP_FP8_BLOCK_SCALED_GEMM,
                        is_method=False,
                        target_name=f"{target_name}.{fn_name}",
                    ),
                )

        for cls_name in _MOE_CLASS_NAMES:
            cls_obj = getattr(mod, cls_name, None)
            if isinstance(cls_obj, type):
                _wrap_moe_class(
                    cls_obj,
                    overrides_by_family=by_family,
                    target_name=target_name,
                )

    mod._gpustack_moe_dispatch_patched = True
    return status


def patch_vllm_fused_moe_module(
    mod: Any,
    *,
    target_name: str = "vllm.model_executor.layers.fused_moe",
) -> KernelLoadStatus:
    """Lazy post-import hook for vLLM fused_moe modules."""
    return _attach_moe_hooks(mod, target_name=target_name, engine="vLLM")


def patch_sglang_fused_moe_module(
    mod: Any,
    *,
    target_name: str = "sglang.srt.layers.moe.fused_moe_triton",
) -> KernelLoadStatus:
    """Lazy post-import hook for SGLang fused_moe modules."""
    return _attach_moe_hooks(mod, target_name=target_name, engine="SGLang")


def apply_moe_target_hook(fullname: str, module: Any) -> bool:
    """Dispatch post-import hook for known vLLM and SGLang fused_moe module names."""
    if fullname in VLLM_FUSED_MOE_TARGETS:
        patch_vllm_fused_moe_module(module, target_name=fullname)
        return True
    if fullname in SGLANG_FUSED_MOE_TARGETS:
        patch_sglang_fused_moe_module(module, target_name=fullname)
        return True
    return False


__all__ = [
    "MOE_HOOK_TARGETS",
    "SGLANG_FUSED_MOE_TARGETS",
    "VLLM_FUSED_MOE_TARGETS",
    "advertise_moe_capabilities",
    "apply_moe_target_hook",
    "make_moe_dispatch_wrapper",
    "patch_sglang_fused_moe_module",
    "patch_vllm_fused_moe_module",
]
