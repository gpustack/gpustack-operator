"""Op-agnostic tensor metadata validation, device guards, and numerical parity comparators.

This module contains zero operator-family math formulas, zero hardcoded engine hooks,
and zero third-party top-level imports. It provides the shared dtype/device guards and
generic tensor-tree parity comparison used by ``forge_verifier``.
"""

from __future__ import annotations

import math
import os
import re
import sys
from collections.abc import Sequence
from typing import Any

ENV_VERIFY_REQUIRE_GPU = "GPUSTACK_FORGE_VERIFY_REQUIRE_GPU"

_DTYPE_IDENT_RE = re.compile(r"^[a-z][a-z0-9_]{0,63}$")

INTEGER_DTYPE_NAMES: frozenset[str] = frozenset(
    {"int64", "int32", "int16", "int8", "uint64", "uint32", "uint16", "uint8"}
)
LOWP_FLOAT_DTYPE_NAMES: frozenset[str] = frozenset({"float16", "bfloat16"})
FP8_DTYPE_NAMES: frozenset[str] = frozenset(
    {
        "float8_e4m3fn",
        "float8_e4m3fnuz",
        "float8_e5m2",
        "float8_e5m2fnuz",
        "float8_e8m0fnu",
    }
)
FLOAT_DTYPE_NAMES: frozenset[str] = (
    frozenset({"float32", "float64"}) | LOWP_FLOAT_DTYPE_NAMES | FP8_DTYPE_NAMES
)
SUPPORTED_DTYPE_NAMES: frozenset[str] = (
    FLOAT_DTYPE_NAMES | INTEGER_DTYPE_NAMES | frozenset({"bool"})
)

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

DEFAULT_ATOL = 1e-2
DEFAULT_RTOL = 1e-2
DEFAULT_SCALE_ATOL_BY_RMS = True
DEFAULT_MAX_REL_L2 = 0.25
DEFAULT_REL_DENOM_FLOOR = 1e-8

# Physics-grounded parity bounds for quantized-input ops (e.g. W8A8 FP8/INT8, FP4)
# whose dynamic activation quantization introduces irreducible ~3-5% L2 noise relative
# to an exact BF16/FP32 oracle while keeping RMS-scaled atol, cosine, and L2 guards strict.
QUANTIZED_INPUT_ATOL = 0.10
QUANTIZED_INPUT_RTOL = 0.08
QUANTIZED_INPUT_MIN_MATCHED_RATIO = 0.95
QUANTIZED_INPUT_MIN_COS = 0.995
QUANTIZED_INPUT_MAX_REL_L2 = 0.10

# Minimum positive subnormal step (1 ULP at zero) for low-precision floating-point formats.
DTYPE_MIN_SUBNORMAL_ULP: dict[str, float] = {
    "float8_e4m3fn": 2.0**-9,
    "float8_e4m3fnuz": 2.0**-10,
    "float8_e5m2": 2.0**-16,
    "float8_e5m2fnuz": 2.0**-17,
    "float16": 2.0**-24,
    "bfloat16": 2.0**-133,
}

_DTYPE_ALIASES: dict[str, str] = {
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
    "fp8_e5m2fnuz": "float8_e5m2fnuz",
    "fp8_e8m0fnu": "float8_e8m0fnu",
    "nvfp4": "float4_e2m1fn_x2",
    "fp4_e2m1fn_x2": "float4_e2m1fn_x2",
}


def is_discrete_or_packed_dtype(dtype_name: str, tensor: Any | None = None) -> bool:
    """Return True for integer, bool, or bit-packed storage dtypes (e.g. NVFP4/E8M0/vendor packed)."""
    canon = canonical_dtype_name(dtype_name)
    if (
        canon in INTEGER_DTYPE_NAMES
        or canon == "bool"
        or canon.startswith(("int", "uint", "qint", "quint"))
        or canon.endswith(("_x2", "_x4", "e8m0fnu"))
    ):
        return True
    if tensor is not None:
        is_fp_fn = getattr(tensor, "is_floating_point", None)
        if callable(is_fp_fn):
            try:
                if not bool(is_fp_fn()):
                    return True
            except Exception:
                pass
    return False


def is_low_bit_quant_float_dtype(dtype_name: str) -> bool:
    """Return True for sub-16-bit floating-point formats (FP8/FP6/FP4) requiring quant-aware tolerances."""
    canon = canonical_dtype_name(dtype_name)
    return canon in FP8_DTYPE_NAMES or canon.startswith(
        ("float8", "fp8", "float6", "fp6", "float4", "fp4")
    )


def canonical_dtype_name(raw_dtype: Any) -> str:
    """Normalize a dtype object or string without falling back to float32."""
    if raw_dtype is None:
        return ""
    text = str(raw_dtype).strip().lower()
    text = text.removeprefix("torch.").removeprefix("c10::")
    return _DTYPE_ALIASES.get(text, text)


def resolve_torch_dtype(torch_mod: Any, raw_dtype: Any) -> tuple[str, Any]:
    """Resolve raw_dtype dynamically against runtime torch_mod without a closed dtype wall."""
    canon = canonical_dtype_name(raw_dtype)
    if not canon or _DTYPE_IDENT_RE.fullmatch(canon) is None or canon.startswith("_"):
        raise ValueError(f"Unsupported tensor dtype {raw_dtype!r}")
    if canon.startswith("complex"):
        raise ValueError(f"Unsupported tensor dtype {raw_dtype!r}")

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


def _tensor_flat_floats(tensor: Any) -> list[float]:
    if hasattr(tensor, "_vals"):
        return [float(v) for v in tensor._vals]
    return [float(v) for v in tensor.detach().cpu().float().reshape(-1).tolist()]


def _tensor_flat_ints(tensor: Any) -> list[int]:
    if hasattr(tensor, "_vals"):
        return [int(v) for v in tensor._vals]
    return [int(v) for v in tensor.detach().cpu().reshape(-1).tolist()]


def validate_single_tensor_meta(
    cand_out: Any,
    ref_out: Any,
    *,
    expected_dtype: str | None = None,
) -> tuple[tuple[int, ...], str]:
    """Validate shape, non-empty/zero-token consistency, and exact dtype parity."""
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
        or _DTYPE_IDENT_RE.fullmatch(cand_dtype) is None
        or _DTYPE_IDENT_RE.fullmatch(want_dtype) is None
        or cand_dtype.startswith("complex")
        or want_dtype.startswith("complex")
    ):
        raise RuntimeError(
            f"Unsupported output dtype: candidate={cand_dtype!r}, expected={want_dtype!r}"
        )
    if cand_dtype != want_dtype:
        raise RuntimeError(
            f"Output dtype mismatch: candidate {cand_dtype!r} != expected {want_dtype!r}"
        )
    return cand_shape, cand_dtype


def dtype_min_subnormal_ulp(dtype_name: str) -> float:
    """Return 1 subnormal ULP for low-precision float dtypes, or 0.0 for FP32/FP64/unknown."""
    return DTYPE_MIN_SUBNORMAL_ULP.get(canonical_dtype_name(dtype_name), 0.0)


def scaled_l2_norm_floats(vals: Sequence[float]) -> float:
    """Compute overflow-safe L2 norm of a finite float sequence via max-magnitude scaling."""
    scale = 0.0
    for v in vals:
        av = abs(v)
        if av > scale:
            scale = av
    if scale == 0.0:
        return 0.0
    sq = 0.0
    for v in vals:
        sv = v / scale
        sq += sv * sv
    return scale * math.sqrt(sq)


def scaled_l2_distance_floats(
    a_vals: Sequence[float], b_vals: Sequence[float]
) -> float:
    """Compute overflow-safe L2 distance between two equal-length finite float sequences."""
    scale = 0.0
    for av, bv in zip(a_vals, b_vals, strict=True):
        d = abs(av - bv)
        if d > scale:
            scale = d
    if scale == 0.0:
        return 0.0
    sq = 0.0
    for av, bv in zip(a_vals, b_vals, strict=True):
        sd = (av - bv) / scale
        sq += sd * sd
    return scale * math.sqrt(sq)


def _effective_rms_atol(
    base_atol: float,
    *,
    scale_atol_by_rms: bool,
    ref_norm: float,
    finite_count: int,
    cand_dtype: str = "",
) -> float:
    """Scale ``atol`` by ``min(1.0, RMS(ref))`` with zero slack on zero-ref and subnormal-ULP floor on nonzero-ref."""
    if not scale_atol_by_rms or finite_count <= 0:
        return base_atol
    if ref_norm <= 0.0:
        return 0.0
    ref_rms = ref_norm / math.sqrt(float(finite_count))
    scaled = base_atol * min(1.0, ref_rms)
    if base_atol <= 0.0:
        return 0.0
    min_ulp = dtype_min_subnormal_ulp(cand_dtype)
    return max(scaled, min_ulp) if min_ulp > 0.0 else scaled


def _validate_max_rel_l2(max_rel_l2: float | None) -> float | None:
    if max_rel_l2 is None:
        return None
    if isinstance(max_rel_l2, bool) or not isinstance(max_rel_l2, (int, float)):
        raise ValueError(
            f"max_rel_l2 must be a finite float or None, got {max_rel_l2!r}"
        )
    parsed = float(max_rel_l2)
    if not math.isfinite(parsed) or parsed < 0.0:
        raise ValueError(f"max_rel_l2 must be finite and >= 0.0, got {max_rel_l2!r}")
    return parsed


def _vector_norm_scaled(torch_mod: Any, tensor: Any, scale: float) -> float:
    """Compute overflow-safe L2 norm using a positive magnitude scale."""
    if scale <= 0.0:
        return 0.0
    scaled = tensor / scale
    linalg_mod = getattr(torch_mod, "linalg", None)
    vec_norm_fn = (
        getattr(linalg_mod, "vector_norm", None) if linalg_mod is not None else None
    )
    if callable(vec_norm_fn):
        return scale * float(vec_norm_fn(scaled).item())
    return scale * math.sqrt(float((scaled * scaled).sum().item()))


def _try_vectorized_torch_compare(
    cand_out: Any,
    ref_out: Any,
    *,
    cand_dtype: str,
    eff_atol: float,
    eff_rtol: float,
    min_matched_ratio: float,
    min_cos: float | None,
    scale_atol_by_rms: bool = DEFAULT_SCALE_ATOL_BY_RMS,
    max_rel_l2: float | None = DEFAULT_MAX_REL_L2,
) -> tuple[bool, float, float] | None:
    """Fast vectorized comparison for real torch.Tensor outputs; returns None for fake tensors."""
    if hasattr(cand_out, "_vals") or hasattr(ref_out, "_vals"):
        return None
    if not (
        callable(getattr(cand_out, "detach", None))
        and callable(getattr(ref_out, "detach", None))
        and callable(getattr(cand_out, "reshape", None))
        and callable(getattr(ref_out, "reshape", None))
    ):
        return None

    torch_mod = sys.modules.get("torch")
    if torch_mod is None:
        try:
            import torch as torch_mod  # type: ignore[no-redef]
        except Exception:
            return None

    # Guard against custom duck-typed tensors that are not torch.Tensor instances.
    tensor_cls = getattr(torch_mod, "Tensor", None)
    if isinstance(tensor_cls, type) and (
        not isinstance(cand_out, tensor_cls) or not isinstance(ref_out, tensor_cls)
    ):
        return None

    if int(ref_out.numel()) == 0 and int(cand_out.numel()) == 0:
        return True, 0.0, 0.0

    if is_discrete_or_packed_dtype(cand_dtype, cand_out):
        c_flat = cand_out.detach().reshape(-1)
        r_flat = ref_out.detach().reshape(-1)
        if cand_dtype == "bool":
            diff = (c_flat != r_flat).to(torch_mod.int64)
        else:
            try:
                diff = (c_flat.to(torch_mod.int64) - r_flat.to(torch_mod.int64)).abs()
            except Exception:
                # Packed sub-byte / custom storage dtypes (e.g. NVFP4 float4_e2m1fn_x2, E8M0):
                # compare exact storage bytes via uint8 view.
                c_bytes = c_flat.contiguous().view(torch_mod.uint8)
                r_bytes = r_flat.contiguous().view(torch_mod.uint8)
                diff = (c_bytes != r_bytes).to(torch_mod.int64)
        max_diff = float(diff.max().item())
        if max_diff == 0.0:
            return True, 0.0, 0.0
        return False, max_diff, max_diff

    try:
        c = cand_out.detach().float().reshape(-1)
        r = ref_out.detach().float().reshape(-1)
    except Exception:
        # Fallback for future vendor float/packed dtypes that cannot upcast directly via .float().
        c_bytes = cand_out.detach().contiguous().view(torch_mod.uint8).reshape(-1)
        r_bytes = ref_out.detach().contiguous().view(torch_mod.uint8).reshape(-1)
        mismatches = float((c_bytes != r_bytes).to(torch_mod.int64).max().item())
        return (mismatches == 0.0), mismatches, mismatches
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
    finite_count = numel - int(both_neg_inf.sum().item())
    diff = (c_fin - r_fin).abs()
    abs_ref = r_fin.abs()
    max_abs = float(diff.max().item())

    ref_scale = float(abs_ref.max().item()) if finite_count > 0 else 0.0
    if ref_scale > 0.0:
        ref_norm = _vector_norm_scaled(torch_mod, abs_ref, ref_scale)
        diff_norm = _vector_norm_scaled(torch_mod, diff, ref_scale)
        rel_l2 = (diff_norm / ref_norm) if ref_norm > 0.0 else 0.0
    else:
        ref_norm = 0.0
        rel_l2 = 0.0

    ref_rms = (ref_norm / math.sqrt(float(finite_count))) if finite_count > 0 else 0.0
    min_ulp = dtype_min_subnormal_ulp(cand_dtype)
    tol_atol = _effective_rms_atol(
        eff_atol,
        scale_atol_by_rms=scale_atol_by_rms,
        ref_norm=ref_norm,
        finite_count=finite_count,
        cand_dtype=cand_dtype,
    )
    within_tol = both_neg_inf | (diff <= (tol_atol + eff_rtol * abs_ref))
    matched = int(within_tol.sum().item())

    excess_pass = diff - eff_atol
    excess_fail = diff - tol_atol
    excess = torch_mod.where(within_tol, excess_pass, excess_fail)
    has_excess = excess > 0.0
    if bool(has_excess.any().item()):
        denom_floor = max(ref_rms, DEFAULT_REL_DENOM_FLOOR)
        denom = abs_ref.clamp(min=denom_floor)
        rel_vals = torch_mod.where(has_excess, excess / denom, zeros)
        max_rel = float(rel_vals.max().item())
    else:
        max_rel = 0.0

    ratio = matched / numel
    all_ok = (
        (matched == numel) if min_matched_ratio >= 1.0 else (ratio >= min_matched_ratio)
    )
    rel_l2_active = ref_scale > 0.0 and ref_rms > (4.0 * min_ulp)
    if max_rel_l2 is not None and rel_l2_active and rel_l2 > max_rel_l2:
        all_ok = False
        if math.isfinite(max_rel):
            max_rel = max(max_rel, rel_l2)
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


def compare_outputs(
    cand_out: Any,
    ref_out: Any,
    *,
    atol: float = DEFAULT_ATOL,
    rtol: float = DEFAULT_RTOL,
    expected_dtypes: Any = None,
    inputs: Sequence[Any] | None = None,
    scale_atol_by_rms: bool = DEFAULT_SCALE_ATOL_BY_RMS,
    max_rel_l2: float | None = DEFAULT_MAX_REL_L2,
    quantized_inputs: bool = False,
) -> tuple[bool, float, float]:
    """Compare candidate vs reference tensor or tuple/list PyTree outputs op-agnostically.

    Enforces exact container arity, shape parity, dtype parity, finiteness (allowing matching
    ``-inf`` values), exact equality on integer/bool tensors, vectorized ``allclose`` on
    floating-point tensors with per-output RMS-scaled ``atol`` and ``max_rel_l2`` degeneracy
    guard, FP8 output tolerances (``>= 99%`` matched elements and cosine similarity
    ``>= 0.998`` when caller keeps default tolerances), and quantized-input float tolerances
    when ``quantized_inputs=True`` with default tolerances (RMS-scaled ``atol >= 0.10``,
    ``rtol >= 0.08``, ``>= 95%`` matched elements, cosine ``>= 0.995``, and ``max_rel_l2 <= 0.10``).

    Returns ``(all_ok, max_abs, max_rel)``. For floating-point outputs, ``max_rel`` holds
    the maximum element-wise relative excess beyond the effective ``atol``; when the
    tensor-level ``max_rel_l2`` guard trips, ``max_rel`` is raised to
    ``max(max_rel, rel_l2)`` while preserving the 3-tuple return contract.
    """
    del (
        inputs
    )  # Reserved for signature compatibility; comparison is strictly op-agnostic.
    eff_max_rel_l2 = _validate_max_rel_l2(max_rel_l2)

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
        all_ok = True
        max_abs = 0.0
        max_rel = 0.0
        for cand_item, ref_item, exp_dt in zip(
            cand_out, ref_out, exp_list, strict=True
        ):
            item_ok, item_abs, item_rel = compare_outputs(
                cand_item,
                ref_item,
                atol=atol,
                rtol=rtol,
                expected_dtypes=exp_dt,
                scale_atol_by_rms=scale_atol_by_rms,
                max_rel_l2=eff_max_rel_l2,
                quantized_inputs=quantized_inputs,
            )
            all_ok = all_ok and item_ok
            max_abs = max(max_abs, item_abs)
            max_rel = max(max_rel, item_rel)
        return all_ok, max_abs, max_rel

    exp_dt_str = expected_dtypes if isinstance(expected_dtypes, str) else None
    _, cand_dtype = validate_single_tensor_meta(
        cand_out, ref_out, expected_dtype=exp_dt_str
    )

    if int(ref_out.numel()) == 0 and int(cand_out.numel()) == 0:
        return True, 0.0, 0.0

    if is_discrete_or_packed_dtype(cand_dtype, cand_out):
        vec_int = _try_vectorized_torch_compare(
            cand_out,
            ref_out,
            cand_dtype=cand_dtype,
            eff_atol=atol,
            eff_rtol=rtol,
            min_matched_ratio=1.0,
            min_cos=None,
            scale_atol_by_rms=False,
            max_rel_l2=None,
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
    min_matched_ratio = 1.0
    min_cos: float | None = None
    caller_left_default_tol = (atol >= DEFAULT_ATOL) and (rtol >= DEFAULT_RTOL)

    if is_low_bit_quant_float_dtype(cand_dtype) and caller_left_default_tol:
        eff_atol = max(eff_atol, 2e-2)
        eff_rtol = max(eff_rtol, 2e-2)
        min_matched_ratio = 0.99
        min_cos = 0.998

    if quantized_inputs and caller_left_default_tol:
        eff_atol = max(eff_atol, QUANTIZED_INPUT_ATOL)
        eff_rtol = max(eff_rtol, QUANTIZED_INPUT_RTOL)
        min_matched_ratio = min(min_matched_ratio, QUANTIZED_INPUT_MIN_MATCHED_RATIO)
        min_cos = (
            QUANTIZED_INPUT_MIN_COS
            if min_cos is None
            else max(min_cos, QUANTIZED_INPUT_MIN_COS)
        )
        eff_max_rel_l2 = (
            min(eff_max_rel_l2, QUANTIZED_INPUT_MAX_REL_L2)
            if eff_max_rel_l2 is not None
            else QUANTIZED_INPUT_MAX_REL_L2
        )

    vec_res = _try_vectorized_torch_compare(
        cand_out,
        ref_out,
        cand_dtype=cand_dtype,
        eff_atol=eff_atol,
        eff_rtol=eff_rtol,
        min_matched_ratio=min_matched_ratio,
        min_cos=min_cos,
        scale_atol_by_rms=scale_atol_by_rms,
        max_rel_l2=eff_max_rel_l2,
    )
    if vec_res is not None:
        return vec_res

    cand_vals = _tensor_flat_floats(cand_out)
    ref_vals = _tensor_flat_floats(ref_out)
    if len(cand_vals) != len(ref_vals) or not ref_vals:
        raise RuntimeError("Empty or mismatched tensor element buffer")

    finite_pairs: list[tuple[float, float]] = []
    ref_scale = 0.0
    neg_inf_matches = 0
    for cv, rv in zip(cand_vals, ref_vals, strict=True):
        if cv == float("-inf") and rv == float("-inf"):
            neg_inf_matches += 1
            continue
        if not (math.isfinite(cv) and math.isfinite(rv)):
            return False, float("inf"), float("inf")
        abs_rv = abs(rv)
        if abs_rv > ref_scale:
            ref_scale = abs_rv
        finite_pairs.append((cv, rv))

    finite_count = len(finite_pairs)
    if ref_scale > 0.0:
        fin_c = [cv for cv, _ in finite_pairs]
        fin_r = [rv for _, rv in finite_pairs]
        ref_norm = scaled_l2_norm_floats(fin_r)
        diff_norm = scaled_l2_distance_floats(fin_c, fin_r)
        rel_l2 = (diff_norm / ref_norm) if ref_norm > 0.0 else 0.0
    else:
        ref_norm = 0.0
        rel_l2 = 0.0

    ref_rms = (ref_norm / math.sqrt(float(finite_count))) if finite_count > 0 else 0.0
    min_ulp = dtype_min_subnormal_ulp(cand_dtype)
    tol_atol = _effective_rms_atol(
        eff_atol,
        scale_atol_by_rms=scale_atol_by_rms,
        ref_norm=ref_norm,
        finite_count=finite_count,
        cand_dtype=cand_dtype,
    )

    matched = neg_inf_matches
    max_abs = 0.0
    max_rel = 0.0
    dot = 0.0
    na = 0.0
    nb = 0.0
    denom_floor = max(ref_rms, DEFAULT_REL_DENOM_FLOOR)
    for cv, rv in finite_pairs:
        diff = abs(cv - rv)
        abs_ref = abs(rv)
        if diff > max_abs:
            max_abs = diff
        elem_ok = diff <= (tol_atol + eff_rtol * abs_ref)
        if elem_ok:
            matched += 1
            excess = diff - eff_atol
        else:
            excess = diff - tol_atol
        if excess > 0.0:
            rel = excess / max(abs_ref, denom_floor)
            if rel > max_rel:
                max_rel = rel
        dot += cv * rv
        na += cv * cv
        nb += rv * rv

    ratio = matched / len(ref_vals)
    all_ok = (
        (matched == len(ref_vals))
        if min_matched_ratio >= 1.0
        else (ratio >= min_matched_ratio)
    )
    rel_l2_active = ref_scale > 0.0 and ref_rms > (4.0 * min_ulp)
    if eff_max_rel_l2 is not None and rel_l2_active and rel_l2 > eff_max_rel_l2:
        all_ok = False
        if math.isfinite(max_rel):
            max_rel = max(max_rel, rel_l2)
    if all_ok and min_cos is not None:
        if na <= 1e-24 and nb <= 1e-24:
            cos_sim = 1.0
        elif na <= 1e-24 or nb <= 1e-24:
            cos_sim = 0.0
        else:
            cos_sim = dot / math.sqrt(na * nb)
        if cos_sim < min_cos:
            all_ok = False
    return all_ok, max_abs, max_rel


__all__ = [
    "CORE_STRESS_PROFILE_NAMES",
    "DEFAULT_ATOL",
    "DEFAULT_MAX_REL_L2",
    "DEFAULT_REL_DENOM_FLOOR",
    "DEFAULT_RTOL",
    "DEFAULT_SCALE_ATOL_BY_RMS",
    "DTYPE_MIN_SUBNORMAL_ULP",
    "ENV_VERIFY_REQUIRE_GPU",
    "FLOAT_DTYPE_NAMES",
    "FP8_DTYPE_NAMES",
    "INTEGER_DTYPE_NAMES",
    "LOWP_FLOAT_DTYPE_NAMES",
    "QUANTIZED_INPUT_ATOL",
    "QUANTIZED_INPUT_MAX_REL_L2",
    "QUANTIZED_INPUT_MIN_COS",
    "QUANTIZED_INPUT_MIN_MATCHED_RATIO",
    "QUANTIZED_INPUT_RTOL",
    "STRESS_PROFILE_NAMES",
    "SUPPORTED_DTYPE_NAMES",
    "canonical_dtype_name",
    "compare_outputs",
    "dtype_min_subnormal_ulp",
    "is_low_bit_quant_float_dtype",
    "resolve_torch_dtype",
    "resolve_verifier_device",
    "scaled_l2_distance_floats",
    "scaled_l2_norm_floats",
    "validate_single_tensor_meta",
]
