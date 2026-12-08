"""M1 operator-family verification contracts, fail-closed dtype/device guards, and comparators."""

from __future__ import annotations

import inspect
import math
import os
import secrets
from collections.abc import Callable, Collection, Sequence
from dataclasses import dataclass
from typing import Any

HOOK_STATUS_SERVING_HOOKED = "serving_hooked"
HOOK_STATUS_NO_PRODUCTION_HOOK = "no-production-hook"

ENV_VERIFY_REQUIRE_GPU = "GPUSTACK_FORGE_VERIFY_REQUIRE_GPU"

INTEGER_DTYPE_NAMES: frozenset[str] = frozenset(
    {"int64", "int32", "int16", "int8", "uint8"}
)
LOWP_FLOAT_DTYPE_NAMES: frozenset[str] = frozenset({"float16", "bfloat16"})
FP8_DTYPE_NAMES: frozenset[str] = frozenset(
    {"float8_e4m3fn", "float8_e4m3fnuz", "float8_e5m2"}
)
FLOAT_DTYPE_NAMES: frozenset[str] = (
    frozenset({"float32", "float64"}) | LOWP_FLOAT_DTYPE_NAMES | FP8_DTYPE_NAMES
)
SUPPORTED_DTYPE_NAMES: frozenset[str] = (
    FLOAT_DTYPE_NAMES | INTEGER_DTYPE_NAMES | frozenset({"bool"})
)

_FP8_MAX_FINITE: dict[str, float] = {
    "float8_e4m3fn": 448.0,
    "float8_e4m3fnuz": 240.0,
    "float8_e5m2": 57344.0,
}

STRESS_PROFILE_NAMES: tuple[str, ...] = (
    "base",
    "repeat",
    "seed1",
    "seed2",
    "amp_4x",
    "tiny_1_16x",
    "spikes",
    "zero_block",
    "const_rows",
    "int_edges",
)

CORE_STRESS_PROFILE_NAMES: tuple[str, ...] = (
    "base",
    "seed1",
    "spikes",
    "zero_block",
)

# Safe amplitude ceiling per dtype so (x + residual).pow(2) never overflows finite range.
_STRESS_SAFE_AMPLITUDE_BOUND: dict[str, float] = {
    "float8_e4m3fnuz": 6.0,
    "float8_e4m3fn": 8.0,
    "float8_e5m2": 32.0,
    "float16": 32.0,
    "bfloat16": 32.0,
    "float32": 64.0,
    "float64": 64.0,
}

DEFAULT_ATOL = 1e-2
DEFAULT_RTOL = 1e-2


def safe_amplitude_bound_for_dtype(raw_dtype: Any) -> float:
    """Return the maximum safe finite amplitude for raw_dtype to prevent synthetic x^2 overflow."""
    canon = canonical_dtype_name(raw_dtype)
    return _STRESS_SAFE_AMPLITUDE_BOUND.get(canon, 32.0)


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


_FAMILY_SPECS: dict[str, FamilyVerificationSpec] = {}
_HOOK_CAPABILITY_OVERRIDES: dict[tuple[str, str], str] = {}


def register_family_spec(spec: FamilyVerificationSpec) -> FamilyVerificationSpec:
    """Register or update verification rules for an operator family."""
    _FAMILY_SPECS[spec.op_family] = spec
    return spec


def get_family_spec(op_family: str) -> FamilyVerificationSpec | None:
    """Return the registered FamilyVerificationSpec for op_family, if any."""
    return _FAMILY_SPECS.get(str(op_family).strip().lower())


def register_hook_capability(engine: str, op_family: str, hook_status: str) -> None:
    """Register an explicit serving hook capability for (engine, op_family)."""
    if hook_status not in (HOOK_STATUS_SERVING_HOOKED, HOOK_STATUS_NO_PRODUCTION_HOOK):
        raise ValueError(f"Invalid hook_status: {hook_status!r}")
    _HOOK_CAPABILITY_OVERRIDES[(engine.strip().lower(), op_family.strip().lower())] = (
        hook_status
    )


def get_op_hook_capability(
    engine: str | None,
    engine_version: str | None,
    op_family: str | None,
    *,
    manufacturer: str | None = None,
    architecture: str | None = None,
    runtime_hooked_families: Collection[str] | None = None,
) -> str:
    """Return 'serving_hooked' or 'no-production-hook' for (engine, engine_version, op_family).

    When the serving engine's hooked modules are loaded in the current process (or when
    ``runtime_hooked_families`` is supplied from the worker process), hookability is
    determined dynamically by introspecting the live engine registries/layer modules
    rather than relying on hardcoded architecture-specific rules.
    """
    del engine_version
    eng = (engine or "").strip().lower()
    fam = (op_family or "").strip().lower()
    if eng not in ("vllm", "sglang") or not fam:
        return HOOK_STATUS_NO_PRODUCTION_HOOK
    override = _HOOK_CAPABILITY_OVERRIDES.get((eng, fam))
    if override is not None:
        return override
    spec = _FAMILY_SPECS.get(fam)
    if spec is None:
        return HOOK_STATUS_NO_PRODUCTION_HOOK

    resolved_runtime: frozenset[str] | None
    if runtime_hooked_families is not None:
        resolved_runtime = frozenset(
            str(item).strip().lower()
            for item in runtime_hooked_families
            if str(item).strip()
        )
    else:
        from gpustack_engine_sentinel.kernel_loader import (
            discover_runtime_hookable_op_families,
        )

        resolved_runtime = discover_runtime_hookable_op_families(eng)

    if resolved_runtime is not None:
        return (
            HOOK_STATUS_SERVING_HOOKED
            if fam in resolved_runtime
            else HOOK_STATUS_NO_PRODUCTION_HOOK
        )

    # Offline/unloaded fallback (when no engine modules are loaded in sys.modules):
    # retain conservative known-unhooked guard for AMD RDNA3 vLLM paged_attention.
    mfr = (manufacturer or "").strip().lower()
    arch = (architecture or "").strip().lower()
    if (
        eng == "vllm"
        and fam == "paged_attention"
        and mfr == "amd"
        and arch.startswith("gfx11")
    ):
        return HOOK_STATUS_NO_PRODUCTION_HOOK
    return spec.default_hook_status


def is_serving_hooked(
    engine: str | None,
    engine_version: str | None,
    op_family: str | None,
    *,
    manufacturer: str | None = None,
    architecture: str | None = None,
    runtime_hooked_families: Collection[str] | None = None,
) -> bool:
    """Return True iff (engine, engine_version, op_family) has an active serving dispatch hook."""
    return (
        get_op_hook_capability(
            engine,
            engine_version,
            op_family,
            manufacturer=manufacturer,
            architecture=architecture,
            runtime_hooked_families=runtime_hooked_families,
        )
        == HOOK_STATUS_SERVING_HOOKED
    )


def canonical_dtype_name(raw_dtype: Any) -> str:
    """Normalize a dtype object or string without falling back to float32."""
    if raw_dtype is None:
        return ""
    text = str(raw_dtype).strip().lower()
    text = text.removeprefix("torch.").removeprefix("c10::")
    aliases = {
        "long": "int64",
        "int": "int32",
        "short": "int16",
        "half": "float16",
        "double": "float64",
        "fp32": "float32",
        "fp16": "float16",
        "bf16": "bfloat16",
        "fp8_e4m3fn": "float8_e4m3fn",
        "fp8_e4m3fnuz": "float8_e4m3fnuz",
        "fp8_e5m2": "float8_e5m2",
    }
    return aliases.get(text, text)


def resolve_torch_dtype(torch_mod: Any, raw_dtype: Any) -> tuple[str, Any]:
    """Resolve raw_dtype to (canonical_name, torch_dtype), failing closed on unknown dtypes."""
    canon = canonical_dtype_name(raw_dtype)
    if not canon or canon not in SUPPORTED_DTYPE_NAMES:
        raise ValueError(
            f"Unsupported tensor dtype {raw_dtype!r}; supported dtypes are {sorted(SUPPORTED_DTYPE_NAMES)}"
        )

    is_fake = hasattr(torch_mod, "_FakeTensor")
    attr = getattr(torch_mod, canon, None)
    if attr is None and canon == "int64":
        attr = getattr(torch_mod, "long", None)
    if attr is None and canon == "int32":
        attr = getattr(torch_mod, "int", None)
    if attr is None and canon == "float16":
        attr = getattr(torch_mod, "half", None)
    if attr is None:
        if is_fake:
            return canon, canon
        raise ValueError(
            f"Runtime torch build does not expose required dtype {canon!r}"
        )
    return canon, attr


def resolve_verifier_device(torch_mod: Any) -> str:
    """Require live CUDA/ROCm accelerator availability; never silently fall back to CPU."""
    cuda_mod = getattr(torch_mod, "cuda", None)
    is_avail_fn = getattr(cuda_mod, "is_available", None)
    cuda_ok = bool(is_avail_fn()) if callable(is_avail_fn) else False
    if cuda_ok:
        return "cuda"

    require_gpu = os.environ.get(ENV_VERIFY_REQUIRE_GPU, "").strip() == "1"
    if hasattr(torch_mod, "_FakeTensor") and not require_gpu:
        return "cpu"

    raise RuntimeError(
        "Accelerator device unavailable (torch.cuda.is_available() is False); "
        "CPU fallback is forbidden in forge-verifier"
    )


def _ordered_input_names(
    inputs_def: dict[str, Any],
    ref_fn: Callable[..., Any] | None = None,
) -> list[str]:
    target = getattr(ref_fn, "__wrapped__", ref_fn)
    if target is not None:
        try:
            sig = inspect.signature(target)
            sig_names = [
                p.name for p in sig.parameters.values() if p.name in inputs_def
            ]
            if sig_names:
                remaining = [k for k in inputs_def if k not in sig_names]
                return sig_names + remaining
        except (TypeError, ValueError):
            pass
    return list(inputs_def.keys())


def _numel_of_shape(shape: Sequence[int]) -> int:
    total = 1
    for dim in shape:
        total *= int(dim)
    return total


def _make_int_tensor(
    torch_mod: Any,
    values: list[int],
    shape: list[int],
    *,
    canon_dtype: str,
    torch_dtype: Any,
    device: str,
) -> Any:
    fake_cls = getattr(torch_mod, "_FakeTensor", None)
    if callable(fake_cls) and not isinstance(getattr(torch_mod, "Tensor", None), type):
        try:
            return fake_cls(values, tuple(shape), dtype=canon_dtype)
        except TypeError:
            inst = fake_cls(values, tuple(shape))
            inst.dtype = canon_dtype
            return inst

    tensor_fn = getattr(torch_mod, "tensor", None)
    if not callable(tensor_fn):
        raise RuntimeError("torch module does not expose torch.tensor")
    t = tensor_fn(values, device=device, dtype=torch_dtype)
    reshape_fn = getattr(t, "reshape", None)
    if callable(reshape_fn):
        t = reshape_fn(tuple(shape))
    return t


def _make_bool_tensor(
    torch_mod: Any,
    values: list[bool],
    shape: list[int],
    *,
    torch_dtype: Any,
    device: str,
) -> Any:
    fake_cls = getattr(torch_mod, "_FakeTensor", None)
    if callable(fake_cls) and not isinstance(getattr(torch_mod, "Tensor", None), type):
        ints = [1 if v else 0 for v in values]
        try:
            return fake_cls(ints, tuple(shape), dtype="bool")
        except TypeError:
            inst = fake_cls(ints, tuple(shape))
            inst.dtype = "bool"
            return inst
    t = torch_mod.tensor(values, device=device, dtype=torch_dtype)
    return t.reshape(tuple(shape))


def _make_fp8_tensor(
    torch_mod: Any,
    shape: list[int],
    *,
    canon_dtype: str,
    torch_dtype: Any,
    device: str,
) -> Any:
    max_val = _FP8_MAX_FINITE.get(canon_dtype, 240.0)
    fake_cls = getattr(torch_mod, "_FakeTensor", None)
    if callable(fake_cls) and not isinstance(getattr(torch_mod, "Tensor", None), type):
        numel = _numel_of_shape(shape)
        vals = [
            round(((idx * 17 + 5) % 29 - 14) * 0.125, 4) or 0.25 for idx in range(numel)
        ]
        try:
            return fake_cls(vals, tuple(shape), dtype=canon_dtype)
        except TypeError:
            inst = fake_cls(vals, tuple(shape))
            inst.dtype = canon_dtype
            return inst

    fp32_dtype = torch_mod.float32
    base = torch_mod.randn(shape, device=device, dtype=fp32_dtype).clamp(
        -min(4.0, max_val), min(4.0, max_val)
    )
    if canon_dtype == "float8_e4m3fnuz":
        # Avoid negative zero bit patterns on fnuz architectures.
        base = torch_mod.where(base == 0.0, torch_mod.full_like(base, 0.125), base)
    return base.to(torch_dtype)


def _synthesize_integer_values(
    in_name: str,
    shape: list[int],
    *,
    op_family: str,
    axis_vals: dict[str, int],
    resolved_shapes: dict[str, list[int]],
) -> list[int]:
    """Synthesize valid, non-zero op-aware integer/index buffers (never all-zeros)."""
    numel = _numel_of_shape(shape)
    if numel <= 0:
        raise ValueError(f"Input {in_name!r} resolved to empty shape {shape}")

    lname = in_name.strip().lower()

    # 1. Cumulative ragged offsets: cu_seqlens = [0, s1, s1+s2, ..., total_tokens].
    if "cu_seqlens" in lname or lname in ("group_offsets", "expert_offsets"):
        if numel == 1:
            return [max(1, int(axis_vals.get("num_tokens", 1)))]
        n_segs = numel - 1
        total_tokens = int(
            axis_vals.get(
                "num_tokens",
                axis_vals.get("total_tokens", max(n_segs * 4, n_segs)),
            )
        )
        for peer_name in ("q", "k", "x", "hidden_states"):
            peer_shape = resolved_shapes.get(peer_name)
            if peer_shape and peer_shape[0] >= n_segs:
                total_tokens = peer_shape[0]
                break
        total_tokens = max(total_tokens, n_segs)
        base_seg = total_tokens // n_segs
        rem = total_tokens % n_segs
        offsets = [0]
        acc = 0
        for idx in range(n_segs):
            seg_len = base_seg + (1 if idx < rem else 0)
            acc += max(1, seg_len)
            offsets.append(acc)
        return offsets

    # 2. Sequence lengths: strictly positive [1..max_seq_len].
    if lname in ("seq_lens", "kv_lens", "context_lens", "sequence_lengths"):
        max_len = int(
            axis_vals.get(
                "max_seq_len",
                axis_vals.get("kv_len", axis_vals.get("seq_len", 16)),
            )
        )
        for cache_name in ("k_cache", "v_cache"):
            cshape = resolved_shapes.get(cache_name)
            if cshape:
                block_size = int(
                    axis_vals.get("block_size", axis_vals.get("page_size", 16))
                )
                bt_shape = resolved_shapes.get("block_tables")
                if bt_shape and len(bt_shape) >= 2:
                    max_len = min(max_len, max(1, bt_shape[-1] * max(1, block_size)))
                else:
                    max_len = min(max_len, max(1, cshape[0]))
                break
        max_len = max(1, max_len)
        return [max(1, max_len - (idx % max_len)) for idx in range(numel)]

    # 3. Paged KV block tables: unique non-contiguous shuffled block IDs in [0, num_blocks).
    if "block_table" in lname or "page_table" in lname or lname == "page_indices":
        num_blocks = int(axis_vals.get("num_blocks", 0))
        for cache_name in ("k_cache", "v_cache"):
            cshape = resolved_shapes.get(cache_name)
            if cshape and cshape[0] >= numel:
                num_blocks = cshape[0]
                break
        if num_blocks < numel:
            num_blocks = max(numel + 4, 8)
        # Deterministic coprime stride + random seed offset so entries are unique & non-zero.
        seed_off = (
            1 + secrets.randbelow(max(1, num_blocks - 1)) if num_blocks > 1 else 0
        )
        step = 3
        while math.gcd(step, num_blocks) != 1:
            step += 2
        vals = [((seed_off + idx * step) % num_blocks) for idx in range(numel)]
        if num_blocks > 1 and all(v == 0 for v in vals):
            vals[0] = 1
        return vals

    # 4. RoPE / KV slot positions: valid non-zero positions within cos/sin cache bounds.
    if "position" in lname or lname == "slot_mapping":
        max_pos = 0
        for cache_name in ("cos_sin_cache", "cos", "sin"):
            cshape = resolved_shapes.get(cache_name)
            if cshape and cshape[0] > 0:
                max_pos = cshape[0]
                break
        if max_pos <= 0:
            max_pos = max(numel + 8, 32)
        if max_pos == 1:
            return [0] * numel
        return [1 + (idx % (max_pos - 1)) for idx in range(numel)]

    # 5. Permutation / expert / token indices.
    if "indices" in lname or "ids" in lname or lname in ("perm", "expert_ids"):
        bound = 0
        if op_family in ("moe_router_topk", "moe_grouped_gemm"):
            bound = int(
                axis_vals.get(
                    "num_experts_local",
                    axis_vals.get("num_local_experts", 8),
                )
            )
        if bound <= 0:
            x_shape = resolved_shapes.get("x")
            if x_shape and x_shape[0] > 0:
                bound = x_shape[0]
        if bound <= 0:
            bound = max(numel, 4)
        if bound == 1:
            return [0] * numel
        return [
            ((bound - 1 - idx) % bound) or 1
            if numel == 1
            else ((bound - 1 - idx) % bound)
            for idx in range(numel)
        ]

    # Default integer input: strictly positive bounded integers (never zero-filled).
    return [((idx * 3 + 1) % 7) + 1 for idx in range(numel)]


def generate_family_inputs(
    torch_mod: Any,
    definition: dict[str, Any],
    workloads: list[dict[str, Any]],
    device: str,
    *,
    op_family: str = "",
    ref_fn: Callable[..., Any] | None = None,
) -> list[list[Any]]:
    """Synthesize per-workload input tensor lists with fail-closed dtype and non-zero int rules."""
    axes_def = definition.get("axes") or {}
    inputs_def = definition.get("inputs") or {}
    eff_op = (op_family or str(definition.get("op_type") or "")).strip().lower()
    ordered_names = _ordered_input_names(inputs_def, ref_fn)
    active_workloads = workloads or [{"axes": {}}]

    all_inputs: list[list[Any]] = []
    for wl in active_workloads:
        axis_vals: dict[str, int] = {}
        for ax_name, ax_spec in axes_def.items():
            if isinstance(ax_spec, dict) and ax_spec.get("type") == "const":
                axis_vals[ax_name] = int(ax_spec["value"])
        for ax_name, val in (wl.get("axes") or {}).items():
            axis_vals[ax_name] = int(val)

        resolved_shapes: dict[str, list[int]] = {}
        resolved_dtypes: dict[str, tuple[str, Any]] = {}
        for in_name in ordered_names:
            in_spec = inputs_def[in_name]
            shape: list[int] = []
            for dim_ref in in_spec.get("shape", ()):
                if isinstance(dim_ref, str):
                    if dim_ref in axis_vals:
                        dim_val = int(axis_vals[dim_ref])
                    elif not axes_def or dim_ref in axes_def:
                        default_dim = 4 if "seqlens" in in_name.lower() else 2
                        dim_val = default_dim
                    else:
                        raise ValueError(
                            f"Input {in_name!r} references undeclared symbolic axis {dim_ref!r} "
                            f"(declared axes: {sorted(axes_def)})"
                        )
                else:
                    dim_val = int(dim_ref)
                if dim_val <= 0:
                    raise ValueError(
                        f"Input {in_name!r} resolved non-positive dimension {dim_val} in shape {in_spec.get('shape')}"
                    )
                shape.append(dim_val)
            if not shape:
                raise ValueError(f"Input {in_name!r} must declare a non-empty shape")
            resolved_shapes[in_name] = shape
            raw_dt = in_spec.get("dtype", "float32")
            resolved_dtypes[in_name] = resolve_torch_dtype(torch_mod, raw_dt)

        tensors: list[Any] = []
        for in_name in ordered_names:
            shape = resolved_shapes[in_name]
            canon_dt, torch_dt = resolved_dtypes[in_name]
            if canon_dt in INTEGER_DTYPE_NAMES:
                int_vals = _synthesize_integer_values(
                    in_name,
                    shape,
                    op_family=eff_op,
                    axis_vals=axis_vals,
                    resolved_shapes=resolved_shapes,
                )
                tensors.append(
                    _make_int_tensor(
                        torch_mod,
                        int_vals,
                        shape,
                        canon_dtype=canon_dt,
                        torch_dtype=torch_dt,
                        device=device,
                    )
                )
            elif canon_dt == "bool":
                numel = _numel_of_shape(shape)
                bool_vals = [(idx % 2 == 0) for idx in range(numel)]
                tensors.append(
                    _make_bool_tensor(
                        torch_mod,
                        bool_vals,
                        shape,
                        torch_dtype=torch_dt,
                        device=device,
                    )
                )
            elif canon_dt in FP8_DTYPE_NAMES:
                tensors.append(
                    _make_fp8_tensor(
                        torch_mod,
                        shape,
                        canon_dtype=canon_dt,
                        torch_dtype=torch_dt,
                        device=device,
                    )
                )
            else:
                tensors.append(torch_mod.randn(shape, device=device, dtype=torch_dt))
        all_inputs.append(tensors)
    return all_inputs


def _make_deterministic_float_tensor(
    torch_mod: Any,
    shape: list[int],
    *,
    canon_dtype: str,
    torch_dtype: Any,
    device: str,
    profile: str,
    seed: int,
    input_name: str = "",
) -> Any:
    """Create a deterministic, dtype-bounded float tensor for a stress profile."""
    safe_bound = safe_amplitude_bound_for_dtype(canon_dtype)
    base_bound = min(4.0, safe_bound)
    spike_mag = min(16.0, safe_bound)
    amp_scale = 4.0

    fake_cls = getattr(torch_mod, "_FakeTensor", None)
    if callable(fake_cls) and not isinstance(getattr(torch_mod, "Tensor", None), type):
        numel = _numel_of_shape(shape)
        vals: list[float] = []
        for idx in range(numel):
            h = ((idx + 1) * 2654435761 + seed * 40503) & 0xFFFFFFFF
            u = ((h % 2001) - 1000) / 500.0  # [-2.0, 2.0]
            if profile == "const_rows":
                v = 0.5
            elif profile == "tiny_1_16x":
                v = u / 16.0
            elif profile == "amp_4x":
                v = max(-safe_bound, min(safe_bound, u * amp_scale))
            elif profile == "spikes":
                if idx % 17 == 0:
                    v = spike_mag if (idx % 34 == 0) else -spike_mag
                else:
                    v = max(-base_bound, min(base_bound, u))
            elif profile == "zero_block":
                v = 0.0 if idx < (numel // 2) else max(-base_bound, min(base_bound, u))
            else:
                v = max(-base_bound, min(base_bound, u))
            if (
                canon_dtype == "float8_e4m3fnuz"
                and v == 0.0
                and profile != "zero_block"
            ):
                v = 0.125
            vals.append(float(v))
        try:
            return fake_cls(vals, tuple(shape), dtype=canon_dtype)
        except TypeError:
            inst = fake_cls(vals, tuple(shape))
            inst.dtype = canon_dtype
            return inst

    fp32_dtype = getattr(torch_mod, "float32", torch_dtype)
    gen = None
    generator_cls = getattr(torch_mod, "Generator", None)
    if callable(generator_cls):
        try:
            gen = generator_cls(device="cpu")
            gen.manual_seed(int(seed) & 0x7FFFFFFF)
        except Exception:
            gen = None

    if profile == "const_rows":
        base = torch_mod.full(shape, 0.5, device=device, dtype=fp32_dtype)
    else:
        if gen is not None:
            base = torch_mod.randn(shape, generator=gen, dtype=fp32_dtype).to(device)
        else:
            manual_seed = getattr(torch_mod, "manual_seed", None)
            if callable(manual_seed):
                manual_seed(int(seed) & 0x7FFFFFFF)
            base = torch_mod.randn(shape, device=device, dtype=fp32_dtype)
        if profile == "amp_4x":
            base = (base * amp_scale).clamp(-safe_bound, safe_bound)
        elif profile == "tiny_1_16x":
            base = (base / 16.0).clamp(-safe_bound, safe_bound)
        elif profile == "spikes":
            base = base.clamp(-base_bound, base_bound)
            flat = base.reshape(-1)
            if int(flat.numel()) > 0:
                stride = max(1, min(17, int(flat.numel())))
                flat[::stride] = spike_mag
                if int(flat.numel()) > stride:
                    flat[stride :: stride * 2] = -spike_mag
        elif profile == "zero_block":
            base = base.clamp(-base_bound, base_bound)
            if len(shape) >= 1 and shape[0] >= 2:
                base[: shape[0] // 2].zero_()
            else:
                flat = base.reshape(-1)
                flat[: int(flat.numel()) // 2].zero_()
        else:
            base = base.clamp(-base_bound, base_bound)

    if input_name.strip().lower() in ("g", "a", "dt") and profile != "zero_block":
        base = base.clamp(-min(4.0, safe_bound), min(4.0, safe_bound))

    if canon_dtype == "float8_e4m3fnuz" and profile != "zero_block":
        base = torch_mod.where(base == 0.0, torch_mod.full_like(base, 0.125), base)
    return base.to(torch_dtype)


def _synthesize_int_edges_values(
    in_name: str,
    shape: list[int],
    *,
    op_family: str,
    axis_vals: dict[str, int],
    resolved_shapes: dict[str, list[int]],
) -> list[int]:
    """Synthesize boundary-hitting valid integer values for the 'int_edges' stress profile."""
    base = _synthesize_integer_values(
        in_name,
        shape,
        op_family=op_family,
        axis_vals=axis_vals,
        resolved_shapes=resolved_shapes,
    )
    lname = in_name.strip().lower()
    if not base:
        return base
    if lname in ("seq_lens", "kv_lens", "context_lens", "sequence_lengths"):
        max_v = max(base)
        return [1 if idx % 2 == 0 else max_v for idx in range(len(base))]
    if "position" in lname or lname == "slot_mapping":
        max_v = max(base)
        return [
            0 if idx == 0 else (max_v if idx == len(base) - 1 else base[idx])
            for idx in range(len(base))
        ]
    if "indices" in lname or "ids" in lname or lname in ("perm", "expert_ids"):
        max_v = max(base)
        return [
            0 if idx == 0 else (max_v if idx == len(base) - 1 else base[idx])
            for idx in range(len(base))
        ]
    return base


def generate_stress_inputs(
    torch_mod: Any,
    definition: dict[str, Any],
    workload: dict[str, Any],
    device: str,
    *,
    op_family: str = "",
    ref_fn: Callable[..., Any] | None = None,
    profiles: Sequence[str] = STRESS_PROFILE_NAMES,
    max_var_dim: int | None = None,
) -> list[tuple[str, list[Any]]]:
    """Generate deterministic dtype-bounded adversarial stress inputs for one workload."""
    axes_def = definition.get("axes") or {}
    inputs_def = definition.get("inputs") or {}
    eff_op = (op_family or str(definition.get("op_type") or "")).strip().lower()
    ordered_names = _ordered_input_names(inputs_def, ref_fn)

    axis_vals: dict[str, int] = {}
    var_axis_names: set[str] = set()
    for ax_name, ax_spec in axes_def.items():
        if isinstance(ax_spec, dict) and ax_spec.get("type") == "const":
            axis_vals[ax_name] = int(ax_spec["value"])
        else:
            var_axis_names.add(ax_name)
    for ax_name, val in (workload.get("axes") or {}).items():
        iv = int(val)
        if max_var_dim is not None and ax_name in var_axis_names and iv > max_var_dim:
            iv = int(max_var_dim)
        axis_vals[ax_name] = iv

    resolved_shapes: dict[str, list[int]] = {}
    resolved_dtypes: dict[str, tuple[str, Any]] = {}
    for in_name in ordered_names:
        in_spec = inputs_def[in_name]
        shape: list[int] = []
        for dim_ref in in_spec.get("shape", ()):
            if isinstance(dim_ref, str):
                if dim_ref in axis_vals:
                    dim_val = int(axis_vals[dim_ref])
                elif not axes_def or dim_ref in axes_def:
                    dim_val = 4 if "seqlens" in in_name.lower() else 2
                else:
                    raise ValueError(
                        f"Input {in_name!r} references undeclared symbolic axis {dim_ref!r} "
                        f"(declared axes: {sorted(axes_def)})"
                    )
            else:
                dim_val = int(dim_ref)
            if dim_val <= 0:
                raise ValueError(
                    f"Input {in_name!r} resolved non-positive dimension {dim_val} in shape {in_spec.get('shape')}"
                )
            shape.append(dim_val)
        if not shape:
            raise ValueError(f"Input {in_name!r} must declare a non-empty shape")
        resolved_shapes[in_name] = shape
        resolved_dtypes[in_name] = resolve_torch_dtype(
            torch_mod, in_spec.get("dtype", "float32")
        )

    profile_seeds: dict[str, int] = {
        "base": 1001,
        "repeat": 1001,
        "seed1": 2027,
        "seed2": 3049,
        "amp_4x": 4057,
        "tiny_1_16x": 5077,
        "spikes": 6089,
        "zero_block": 7099,
        "const_rows": 8111,
        "int_edges": 9127,
    }

    results: list[tuple[str, list[Any]]] = []
    for raw_prof in profiles:
        prof = str(raw_prof).strip().lower()
        base_seed = profile_seeds.get(prof, 1001)
        tensors: list[Any] = []
        for idx, in_name in enumerate(ordered_names):
            shape = resolved_shapes[in_name]
            canon_dt, torch_dt = resolved_dtypes[in_name]
            if canon_dt in INTEGER_DTYPE_NAMES:
                int_vals = (
                    _synthesize_int_edges_values(
                        in_name,
                        shape,
                        op_family=eff_op,
                        axis_vals=axis_vals,
                        resolved_shapes=resolved_shapes,
                    )
                    if prof == "int_edges"
                    else _synthesize_integer_values(
                        in_name,
                        shape,
                        op_family=eff_op,
                        axis_vals=axis_vals,
                        resolved_shapes=resolved_shapes,
                    )
                )
                tensors.append(
                    _make_int_tensor(
                        torch_mod,
                        int_vals,
                        shape,
                        canon_dtype=canon_dt,
                        torch_dtype=torch_dt,
                        device=device,
                    )
                )
            elif canon_dt == "bool":
                numel = _numel_of_shape(shape)
                bool_vals = (
                    [False] * numel
                    if prof == "zero_block"
                    else [True] * numel
                    if prof == "const_rows"
                    else [((i + base_seed) % 2 == 0) for i in range(numel)]
                )
                tensors.append(
                    _make_bool_tensor(
                        torch_mod,
                        bool_vals,
                        shape,
                        torch_dtype=torch_dt,
                        device=device,
                    )
                )
            else:
                tensors.append(
                    _make_deterministic_float_tensor(
                        torch_mod,
                        shape,
                        canon_dtype=canon_dt,
                        torch_dtype=torch_dt,
                        device=device,
                        profile=prof,
                        seed=base_seed + idx * 31,
                        input_name=in_name,
                    )
                )
        results.append((prof, tensors))
    return results


def _try_vectorized_torch_compare(
    cand_out: Any,
    ref_out: Any,
    *,
    cand_dtype: str,
    eff_atol: float,
    eff_rtol: float,
    min_matched_ratio: float,
    min_cos: float | None,
) -> tuple[bool, float, float] | None:
    """Fast vectorized comparison for real torch.Tensor outputs; returns None for _FakeTensor."""
    if hasattr(cand_out, "_vals") or hasattr(ref_out, "_vals"):
        return None
    if not (
        callable(getattr(cand_out, "detach", None))
        and callable(getattr(ref_out, "detach", None))
        and callable(getattr(cand_out, "reshape", None))
        and callable(getattr(ref_out, "reshape", None))
    ):
        return None
    import sys

    torch_mod = sys.modules.get("torch")
    if torch_mod is None:
        try:
            import torch as torch_mod  # type: ignore[no-redef]
        except Exception:
            return None

    if cand_dtype in INTEGER_DTYPE_NAMES or cand_dtype == "bool":
        c_flat = cand_out.detach().reshape(-1)
        r_flat = ref_out.detach().reshape(-1)
        if cand_dtype == "bool":
            diff = (c_flat != r_flat).to(torch_mod.int64)
        else:
            diff = (c_flat.to(torch_mod.int64) - r_flat.to(torch_mod.int64)).abs()
        max_diff = float(diff.max().item())
        if max_diff == 0.0:
            return True, 0.0, 0.0
        return False, max_diff, max_diff

    c = cand_out.detach().float().reshape(-1)
    r = ref_out.detach().float().reshape(-1)
    numel = int(r.numel())
    if numel <= 0 or int(c.numel()) != numel:
        raise RuntimeError("Empty or mismatched tensor element buffer")

    both_neg_inf = torch_mod.isneginf(c) & torch_mod.isneginf(r)
    both_finite = torch_mod.isfinite(c) & torch_mod.isfinite(r)
    if not bool((both_finite | both_neg_inf).all().item()):
        return False, float("inf"), float("inf")

    zeros = torch_mod.zeros_like(c)
    c_fin = torch_mod.where(both_neg_inf, zeros, c)
    r_fin = torch_mod.where(both_neg_inf, zeros, r)
    diff = (c_fin - r_fin).abs()
    abs_ref = r_fin.abs()
    max_abs = float(diff.max().item())
    within_tol = both_neg_inf | (diff <= (eff_atol + eff_rtol * abs_ref))
    matched = int(within_tol.sum().item())

    excess = diff - eff_atol
    has_excess = excess > 0.0
    if bool(has_excess.any().item()):
        if bool((has_excess & (abs_ref == 0.0)).any().item()):
            max_rel = float("inf")
        else:
            rel_vals = torch_mod.where(
                has_excess, excess / abs_ref.clamp(min=1e-30), zeros
            )
            max_rel = float(rel_vals.max().item())
    else:
        max_rel = 0.0

    ratio = matched / numel
    all_ok = (
        (matched == numel) if min_matched_ratio >= 1.0 else (ratio >= min_matched_ratio)
    )
    if all_ok and min_cos is not None:
        dot = float((c_fin * r_fin).sum().item())
        na = float((c_fin * c_fin).sum().item())
        nb = float((r_fin * r_fin).sum().item())
        if na <= 1e-24 and nb <= 1e-24:
            cos_sim = 1.0
        elif na <= 1e-24 or nb <= 1e-24:
            cos_sim = 0.0
        else:
            cos_sim = dot / math.sqrt(na * nb)
        if cos_sim < min_cos:
            all_ok = False
    return all_ok, max_abs, max_rel


def _tensor_flat_floats(tensor: Any) -> list[float]:
    if hasattr(tensor, "_vals"):
        return [float(v) for v in tensor._vals]
    return [float(v) for v in tensor.detach().cpu().float().reshape(-1).tolist()]


def _tensor_flat_ints(tensor: Any) -> list[int]:
    if hasattr(tensor, "_vals"):
        return [int(v) for v in tensor._vals]
    return [int(v) for v in tensor.detach().cpu().reshape(-1).tolist()]


def _validate_single_tensor_meta(
    cand_out: Any,
    ref_out: Any,
    *,
    expected_dtype: str | None = None,
) -> tuple[tuple[int, ...], str]:
    if (
        cand_out is None
        or ref_out is None
        or getattr(cand_out, "shape", None) is None
        or getattr(ref_out, "shape", None) is None
        or not callable(getattr(cand_out, "numel", None))
        or not callable(getattr(ref_out, "numel", None))
    ):
        raise RuntimeError("Candidate or reference output is not a valid tensor")

    cand_shape = tuple(int(d) for d in cand_out.shape)
    ref_shape = tuple(int(d) for d in ref_out.shape)
    if cand_shape != ref_shape:
        raise RuntimeError(
            f"Output shape mismatch: candidate {cand_shape} != reference {ref_shape}"
        )

    cand_dtype = canonical_dtype_name(getattr(cand_out, "dtype", None))
    want_dtype = canonical_dtype_name(expected_dtype) or canonical_dtype_name(
        getattr(ref_out, "dtype", None)
    )
    if (
        not cand_dtype
        or not want_dtype
        or cand_dtype not in SUPPORTED_DTYPE_NAMES
        or want_dtype not in SUPPORTED_DTYPE_NAMES
    ):
        raise RuntimeError(
            f"Unsupported output dtype: candidate={cand_dtype!r}, expected={want_dtype!r}"
        )
    if cand_dtype != want_dtype:
        raise RuntimeError(
            f"Output dtype mismatch: candidate {cand_dtype!r} != reference {want_dtype!r}"
        )

    ref_numel = int(ref_out.numel())
    cand_numel = int(cand_out.numel())
    if ref_numel <= 0 or cand_numel <= 0 or cand_numel != ref_numel or 0 in ref_shape:
        raise RuntimeError(
            f"Output tensor must be non-empty: shape={ref_shape}, numel={ref_numel}"
        )
    return cand_shape, cand_dtype


def _cosine_similarity(a: Sequence[float], b: Sequence[float]) -> float:
    dot = 0.0
    na = 0.0
    nb = 0.0
    for av, bv in zip(a, b, strict=True):
        if not (math.isfinite(av) and math.isfinite(bv)):
            continue
        dot += av * bv
        na += av * av
        nb += bv * bv
    if na <= 1e-24 and nb <= 1e-24:
        return 1.0
    if na <= 1e-24 or nb <= 1e-24:
        return 0.0
    return dot / math.sqrt(na * nb)


def _compare_paired_topk(
    cand_weights: Any,
    cand_ids: Any,
    ref_weights: Any,
    ref_ids: Any,
    *,
    op_family: str = "",
    atol: float,
    rtol: float,
    expected_weight_dtype: str | None,
    expected_id_dtype: str | None,
    inputs: Sequence[Any] | None,
) -> tuple[bool, float, float]:
    """Validate paired (topk_weights, topk_ids) under tie-aware equivalence."""
    w_shape, w_dtype = _validate_single_tensor_meta(
        cand_weights, ref_weights, expected_dtype=expected_weight_dtype
    )
    id_shape, _ = _validate_single_tensor_meta(
        cand_ids, ref_ids, expected_dtype=expected_id_dtype
    )
    if w_shape != id_shape:
        raise RuntimeError(
            f"Paired top-k shape mismatch: weights {w_shape} != indices {id_shape}"
        )

    k = w_shape[-1]
    cw_flat = _tensor_flat_floats(cand_weights)
    rw_flat = _tensor_flat_floats(ref_weights)
    ci_flat = _tensor_flat_ints(cand_ids)
    ri_flat = _tensor_flat_ints(ref_ids)
    num_rows = len(ci_flat) // k

    tau_tie = 1e-5 if w_dtype in ("float32", "float64") else 1e-3

    dim_size: int | None = None
    score_flat: list[float] | None = None
    if inputs:
        in0 = inputs[0]
        if getattr(in0, "shape", None) is not None:
            in_shape = tuple(int(d) for d in in0.shape)
            if len(in_shape) >= 1 and in_shape[:-1] == w_shape[:-1]:
                dim_size = in_shape[-1]
                score_flat = _tensor_flat_floats(in0)

    matched = 0
    total = len(cw_flat)
    max_abs = 0.0
    max_rel = 0.0
    indices_ok = True

    for r in range(num_rows):
        c_ids = ci_flat[r * k : (r + 1) * k]
        r_ids = ri_flat[r * k : (r + 1) * k]
        c_ws = cw_flat[r * k : (r + 1) * k]
        r_ws = rw_flat[r * k : (r + 1) * k]

        if any(
            not (math.isfinite(cw) and math.isfinite(rw))
            for cw, rw in zip(c_ws, r_ws, strict=True)
        ):
            return False, float("inf"), float("inf")

        if len(set(c_ids)) != k:
            indices_ok = False
        for idx in c_ids:
            if idx < 0 or (dim_size is not None and idx >= dim_size):
                indices_ok = False

        if score_flat is not None and dim_size is not None:
            s_row = score_flat[r * dim_size : (r + 1) * dim_size]
            if len(s_row) != dim_size or not all(math.isfinite(v) for v in s_row):
                return False, float("inf"), float("inf")
            m = max(s_row)
            q_row = [math.exp(v - m) for v in s_row]
            for pos, (c_i, r_i) in enumerate(zip(c_ids, r_ids, strict=True)):
                if r_i < 0 or r_i >= dim_size or c_i < 0 or c_i >= dim_size:
                    indices_ok = False
                    continue
                if op_family == "moe_router_topk":
                    if c_i != r_i and abs(s_row[c_i] - s_row[r_i]) > tau_tie:
                        indices_ok = False
                    if pos > 0 and s_row[c_ids[pos - 1]] + tau_tie < s_row[c_i]:
                        indices_ok = False
                elif abs(q_row[c_i] - q_row[r_i]) > atol + rtol * abs(q_row[r_i]):
                    indices_ok = False
        elif c_ids != r_ids:
            # Without input logits, allow permutation only where oracle weights themselves tie within tau_tie.
            for c_i, r_i, cw, rw in zip(c_ids, r_ids, c_ws, r_ws, strict=True):
                if c_i != r_i and abs(cw - rw) > tau_tie:
                    indices_ok = False

        for cw, rw in zip(c_ws, r_ws, strict=True):
            diff = abs(cw - rw)
            abs_ref = abs(rw)
            max_abs = max(max_abs, diff)
            tol = atol + rtol * (abs_ref + 1e-8)
            if diff <= tol:
                matched += 1
            excess = diff - atol
            if excess > 0.0:
                rel = (excess / abs_ref) if abs_ref > 0.0 else float("inf")
                max_rel = max(max_rel, rel)

    matched_ratio = (matched / total) if total > 0 else 0.0
    weights_ok = (
        matched_ratio >= 0.99 if (atol >= 1e-2 and rtol >= 1e-2) else (matched == total)
    )
    return bool(indices_ok and weights_ok), max_abs, max_rel


def _check_sampling_distribution(
    cand_probs_or_logits: Any,
    ref_probs_or_logits: Any,
    *,
    cand_indices: Any = None,
    ref_indices: Any = None,
    inputs: Sequence[Any] | None = None,
) -> bool:
    """Enforce greedy top-1 agreement (margin > 0.05) and probability TVD <= 1e-2."""
    shape = tuple(int(d) for d in ref_probs_or_logits.shape)
    width = shape[-1]
    c_flat = _tensor_flat_floats(cand_probs_or_logits)
    r_flat = _tensor_flat_floats(ref_probs_or_logits)
    num_rows = len(r_flat) // max(1, width)

    ci_flat = _tensor_flat_ints(cand_indices) if cand_indices is not None else None
    ri_flat = _tensor_flat_ints(ref_indices) if ref_indices is not None else None
    raw_logits_flat: list[float] | None = None
    logits_width = 0
    if inputs and getattr(inputs[0], "shape", None) is not None:
        in_shape = tuple(int(d) for d in inputs[0].shape)
        if len(in_shape) >= 1 and in_shape[:-1] == shape[:-1]:
            logits_width = in_shape[-1]
            raw_logits_flat = _tensor_flat_floats(inputs[0])

    def _to_probs(row: list[float]) -> list[float]:
        # If row already sums to ~1 with non-negative entries, treat as probabilities; else softmax.
        s = sum(row)
        if all(v >= -1e-6 for v in row) and abs(s - 1.0) <= 5e-2 and s > 0.0:
            norm = sum(max(0.0, v) for v in row) or 1.0
            return [max(0.0, v) / norm for v in row]
        m = max(row)
        exps = [math.exp(v - m) for v in row]
        z = sum(exps) or 1.0
        return [e / z for e in exps]

    for r in range(num_rows):
        c_row = c_flat[r * width : (r + 1) * width]
        r_row = r_flat[r * width : (r + 1) * width]
        if not c_row or any(
            not (math.isfinite(cv) and math.isfinite(rv))
            for cv, rv in zip(c_row, r_row, strict=True)
        ):
            return False

        p_cand = _to_probs(c_row)
        p_ref = _to_probs(r_row)

        if ci_flat is not None and ri_flat is not None and logits_width > 0:
            c_toks = ci_flat[r * width : (r + 1) * width]
            r_toks = ri_flat[r * width : (r + 1) * width]
            vocab_p_cand: dict[int, float] = {}
            vocab_p_ref: dict[int, float] = {}
            for tok, pv in zip(c_toks, p_cand, strict=True):
                if tok < 0 or tok >= logits_width:
                    return False
                vocab_p_cand[tok] = vocab_p_cand.get(tok, 0.0) + pv
            for tok, pv in zip(r_toks, p_ref, strict=True):
                vocab_p_ref[tok] = vocab_p_ref.get(tok, 0.0) + pv
            union_keys = set(vocab_p_cand) | set(vocab_p_ref)
            tvd = 0.5 * sum(
                abs(vocab_p_cand.get(tok, 0.0) - vocab_p_ref.get(tok, 0.0))
                for tok in union_keys
            )
            if tvd > 1e-2:
                return False

            c_best_pos = max(range(width), key=lambda i: p_cand[i])
            r_best_pos = max(range(width), key=lambda i: p_ref[i])
            c_top1 = c_toks[c_best_pos]
            r_top1 = r_toks[r_best_pos]
            if raw_logits_flat is not None:
                l_row = raw_logits_flat[r * logits_width : (r + 1) * logits_width]
                sorted_l = sorted(l_row, reverse=True)
                margin = (sorted_l[0] - sorted_l[1]) if len(sorted_l) >= 2 else 1.0
                if margin > 0.05 and c_top1 != r_top1:
                    return False
                if margin <= 0.05 and (sorted_l[0] - l_row[c_top1]) > 0.05:
                    return False
        else:
            tvd = 0.5 * sum(abs(pc - pr) for pc, pr in zip(p_cand, p_ref, strict=True))
            if tvd > 1e-2:
                return False
            c_top1 = max(range(width), key=lambda i: c_row[i])
            r_top1 = max(range(width), key=lambda i: r_row[i])
            sorted_r = sorted(r_row, reverse=True)
            margin = (sorted_r[0] - sorted_r[1]) if len(sorted_r) >= 2 else 1.0
            if margin > 0.05 and c_top1 != r_top1:
                return False
            if margin <= 0.05 and (sorted_r[0] - r_row[c_top1]) > 0.05:
                return False

    return True


def compare_family_outputs(
    cand_out: Any,
    ref_out: Any,
    *,
    op_family: str = "",
    atol: float = 1e-2,
    rtol: float = 1e-2,
    expected_dtypes: Any = None,
    inputs: Sequence[Any] | None = None,
) -> tuple[bool, float, float]:
    """Validate PyTree tensor-tree N0 invariants and op-aware N1 numerical parity."""
    fam = op_family.strip().lower()
    spec = get_family_spec(fam)

    if spec is not None:
        if spec.return_container == "tuple2" and isinstance(ref_out, (tuple, list)):
            if not isinstance(cand_out, (tuple, list)) or len(cand_out) != 2:
                raise RuntimeError(
                    f"Operator family {fam!r} requires a 2-tuple tensor return, got {type(cand_out).__name__}"
                )
        elif (
            spec.return_container == "tensor"
            and not isinstance(ref_out, (tuple, list))
            and isinstance(cand_out, (tuple, list))
        ):
            raise RuntimeError(
                f"Operator family {fam!r} requires a single tensor return, got {type(cand_out).__name__}"
            )

    if isinstance(ref_out, (tuple, list)) or isinstance(cand_out, (tuple, list)):
        if not (
            isinstance(ref_out, (tuple, list))
            and isinstance(cand_out, (tuple, list))
            and len(cand_out) == len(ref_out)
            and len(ref_out) > 0
        ):
            raise RuntimeError("Candidate and reference output structure mismatch")

        exp_list = (
            expected_dtypes
            if isinstance(expected_dtypes, list)
            and len(expected_dtypes) == len(ref_out)
            else [None] * len(ref_out)
        )

        if len(ref_out) == 2:
            dt0 = canonical_dtype_name(exp_list[0]) or canonical_dtype_name(
                getattr(ref_out[0], "dtype", None)
            )
            dt1 = canonical_dtype_name(exp_list[1]) or canonical_dtype_name(
                getattr(ref_out[1], "dtype", None)
            )
            shp0 = (
                tuple(int(d) for d in ref_out[0].shape)
                if getattr(ref_out[0], "shape", None) is not None
                else None
            )
            shp1 = (
                tuple(int(d) for d in ref_out[1].shape)
                if getattr(ref_out[1], "shape", None) is not None
                else None
            )
            if (
                dt0
                and dt0 not in INTEGER_DTYPE_NAMES
                and dt1 in INTEGER_DTYPE_NAMES
                and shp0 is not None
                and shp0 == shp1
            ):
                if fam == "sampling_logits" or (
                    spec is not None and spec.sampling_distribution_check
                ):
                    w_ok, w_abs, w_rel = compare_family_outputs(
                        cand_out[0],
                        ref_out[0],
                        op_family="",
                        atol=atol,
                        rtol=rtol,
                        expected_dtypes=exp_list[0],
                    )
                    _validate_single_tensor_meta(
                        cand_out[1], ref_out[1], expected_dtype=exp_list[1]
                    )
                    dist_ok = _check_sampling_distribution(
                        cand_out[0],
                        ref_out[0],
                        cand_indices=cand_out[1],
                        ref_indices=ref_out[1],
                        inputs=inputs,
                    )
                    return bool(w_ok and dist_ok), w_abs, w_rel

                return _compare_paired_topk(
                    cand_out[0],
                    cand_out[1],
                    ref_out[0],
                    ref_out[1],
                    op_family=fam,
                    atol=atol,
                    rtol=rtol,
                    expected_weight_dtype=exp_list[0],
                    expected_id_dtype=exp_list[1],
                    inputs=inputs,
                )

        all_ok = True
        max_abs = 0.0
        max_rel = 0.0
        for cand_item, ref_item, exp_dt in zip(
            cand_out, ref_out, exp_list, strict=True
        ):
            item_ok, item_abs, item_rel = compare_family_outputs(
                cand_item,
                ref_item,
                op_family=fam if fam != "rope_kv_append" else "",
                atol=atol,
                rtol=rtol,
                expected_dtypes=exp_dt,
                inputs=inputs,
            )
            all_ok = all_ok and item_ok
            max_abs = max(max_abs, item_abs)
            max_rel = max(max_rel, item_rel)
        return all_ok, max_abs, max_rel

    exp_dt_str = expected_dtypes if isinstance(expected_dtypes, str) else None
    _, cand_dtype = _validate_single_tensor_meta(
        cand_out, ref_out, expected_dtype=exp_dt_str
    )

    if cand_dtype in INTEGER_DTYPE_NAMES or cand_dtype == "bool":
        vec_int = _try_vectorized_torch_compare(
            cand_out,
            ref_out,
            cand_dtype=cand_dtype,
            eff_atol=atol,
            eff_rtol=rtol,
            min_matched_ratio=1.0,
            min_cos=None,
        )
        if vec_int is not None:
            return vec_int
        cand_ints = _tensor_flat_ints(cand_out)
        ref_ints = _tensor_flat_ints(ref_out)
        if cand_ints == ref_ints:
            return True, 0.0, 0.0
        max_diff = float(
            max(abs(cv - rv) for cv, rv in zip(cand_ints, ref_ints, strict=True))
        )
        return False, max_diff, max_diff

    eff_atol = atol
    eff_rtol = rtol
    min_matched_ratio = spec.min_matched_ratio if spec is not None else 1.0
    min_cos = spec.min_cosine_similarity if spec is not None else None
    caller_left_default_tol = (atol >= DEFAULT_ATOL) and (rtol >= DEFAULT_RTOL)

    if cand_dtype in FP8_DTYPE_NAMES and caller_left_default_tol:
        eff_atol = max(eff_atol, 2e-2)
        eff_rtol = max(eff_rtol, 2e-2)
        min_matched_ratio = min(min_matched_ratio, 0.99)
        min_cos = 0.998 if min_cos is None else min(min_cos, 0.998)
    elif not caller_left_default_tol:
        # Caller requested tighter custom tolerance: never silently relax tolerances.
        min_matched_ratio = 1.0

    vec_res = _try_vectorized_torch_compare(
        cand_out,
        ref_out,
        cand_dtype=cand_dtype,
        eff_atol=eff_atol,
        eff_rtol=eff_rtol,
        min_matched_ratio=min_matched_ratio,
        min_cos=min_cos,
    )
    if vec_res is not None:
        all_ok, max_abs, max_rel = vec_res
        if (
            all_ok
            and (
                fam == "sampling_logits"
                or (spec is not None and spec.sampling_distribution_check)
            )
            and not _check_sampling_distribution(cand_out, ref_out, inputs=inputs)
        ):
            all_ok = False
        return all_ok, max_abs, max_rel

    cand_vals = _tensor_flat_floats(cand_out)
    ref_vals = _tensor_flat_floats(ref_out)
    if len(cand_vals) != len(ref_vals) or not ref_vals:
        raise RuntimeError("Empty or mismatched tensor element buffer")

    matched = 0
    max_abs = 0.0
    max_rel = 0.0
    for cv, rv in zip(cand_vals, ref_vals, strict=True):
        if cv == float("-inf") and rv == float("-inf"):
            matched += 1
            continue
        if not (math.isfinite(cv) and math.isfinite(rv)):
            return False, float("inf"), float("inf")
        diff = abs(cv - rv)
        abs_ref = abs(rv)
        if diff > max_abs:
            max_abs = diff
        if diff <= eff_atol + eff_rtol * abs_ref:
            matched += 1
        excess = diff - eff_atol
        if excess > 0.0:
            rel = (excess / abs_ref) if abs_ref > 0.0 else float("inf")
            if rel > max_rel:
                max_rel = rel

    ratio = matched / len(ref_vals)
    all_ok = (
        matched == len(ref_vals)
        if min_matched_ratio >= 1.0
        else (ratio >= min_matched_ratio)
    )
    if (
        all_ok
        and min_cos is not None
        and _cosine_similarity(cand_vals, ref_vals) < min_cos
    ):
        all_ok = False
    if (
        all_ok
        and (
            fam == "sampling_logits"
            or (spec is not None and spec.sampling_distribution_check)
        )
        and not _check_sampling_distribution(cand_out, ref_out, inputs=inputs)
    ):
        all_ok = False

    return all_ok, max_abs, max_rel


def _register_m1_defaults() -> None:
    register_family_spec(
        FamilyVerificationSpec(
            op_family="rmsnorm",
            return_container="any",
            min_matched_ratio=1.0,
            default_hook_status=HOOK_STATUS_SERVING_HOOKED,
        )
    )
    register_family_spec(
        FamilyVerificationSpec(
            op_family="fused_add_rmsnorm",
            return_container="tuple2",
            min_matched_ratio=1.0,
            default_hook_status=HOOK_STATUS_SERVING_HOOKED,
        )
    )
    register_family_spec(
        FamilyVerificationSpec(
            op_family="layernorm",
            return_container="tensor",
            min_matched_ratio=1.0,
            default_hook_status=HOOK_STATUS_SERVING_HOOKED,
        )
    )
    register_family_spec(
        FamilyVerificationSpec(
            op_family="rope_kv_append",
            return_container="tuple2",
            min_matched_ratio=1.0,
            default_hook_status=HOOK_STATUS_SERVING_HOOKED,
        )
    )
    register_family_spec(
        FamilyVerificationSpec(
            op_family="activation_quant",
            return_container="any",
            min_matched_ratio=1.0,
            default_hook_status=HOOK_STATUS_SERVING_HOOKED,
        )
    )
    register_family_spec(
        FamilyVerificationSpec(
            op_family="moe_router_topk",
            return_container="tuple2",
            min_matched_ratio=0.99,
            tie_aware_topk=True,
            default_hook_status=HOOK_STATUS_SERVING_HOOKED,
        )
    )
    register_family_spec(
        FamilyVerificationSpec(
            op_family="moe_permute_unpermute",
            return_container="any",
            min_matched_ratio=1.0,
            default_hook_status=HOOK_STATUS_SERVING_HOOKED,
        )
    )
    register_family_spec(
        FamilyVerificationSpec(
            op_family="paged_attention",
            return_container="tensor",
            min_matched_ratio=0.99,
            min_cosine_similarity=0.999,
            default_hook_status=HOOK_STATUS_SERVING_HOOKED,
        )
    )
    register_family_spec(
        FamilyVerificationSpec(
            op_family="ragged_prefill_attention",
            return_container="tensor",
            min_matched_ratio=0.99,
            min_cosine_similarity=0.999,
            default_hook_status=HOOK_STATUS_SERVING_HOOKED,
        )
    )
    register_family_spec(
        FamilyVerificationSpec(
            op_family="mla_local",
            return_container="tensor",
            min_matched_ratio=0.99,
            min_cosine_similarity=0.999,
            default_hook_status=HOOK_STATUS_SERVING_HOOKED,
        )
    )
    register_family_spec(
        FamilyVerificationSpec(
            op_family="linear_attention_recurrent",
            return_container="tuple2",
            min_matched_ratio=0.99,
            min_cosine_similarity=0.999,
            default_hook_status=HOOK_STATUS_SERVING_HOOKED,
        )
    )
    register_family_spec(
        FamilyVerificationSpec(
            op_family="speculative_verify",
            return_container="any",
            min_matched_ratio=0.99,
            default_hook_status=HOOK_STATUS_SERVING_HOOKED,
        )
    )
    register_family_spec(
        FamilyVerificationSpec(
            op_family="sampling_logits",
            return_container="any",
            min_matched_ratio=0.99,
            sampling_distribution_check=True,
            default_hook_status=HOOK_STATUS_SERVING_HOOKED,
        )
    )
    register_family_spec(
        FamilyVerificationSpec(
            op_family="custom_elementwise_fusion",
            return_container="any",
            min_matched_ratio=1.0,
            default_hook_status=HOOK_STATUS_NO_PRODUCTION_HOOK,
        )
    )


_register_m1_defaults()
