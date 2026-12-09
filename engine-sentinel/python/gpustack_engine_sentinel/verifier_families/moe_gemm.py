"""MoE grouped GEMM and arch-gated FP8 block-scaled GEMM verification contracts and oracles."""

from __future__ import annotations

import inspect
import math
import random
import re
from collections.abc import Callable, Sequence
from typing import Any

from gpustack_engine_sentinel.verifier_families.standard_ops import (
    FLOAT_DTYPE_NAMES,
    FP8_DTYPE_NAMES,
    HOOK_STATUS_NO_PRODUCTION_HOOK,
    HOOK_STATUS_SERVING_HOOKED,
    INTEGER_DTYPE_NAMES,
    SUPPORTED_DTYPE_NAMES,
    FamilyVerificationSpec,
    canonical_dtype_name,
    compare_family_outputs,
    register_family_spec,
    resolve_torch_dtype,
)

OP_MOE_GROUPED_GEMM = "moe_grouped_gemm"
OP_FP8_BLOCK_SCALED_GEMM = "fp8_block_scaled_gemm"

M2_OP_FAMILIES: frozenset[str] = frozenset(
    {
        OP_MOE_GROUPED_GEMM,
        OP_FP8_BLOCK_SCALED_GEMM,
    }
)

FP8_BLOCK_SCALED_GEMM_ARCHS: dict[str, frozenset[str]] = {
    "nvidia": frozenset({"sm_90a", "sm_100a"}),
    "amd": frozenset({"gfx942", "gfx950"}),
}

ALL_FP8_BLOCK_SCALED_ARCHS: frozenset[str] = frozenset(
    {"sm_90a", "sm_100a", "gfx942", "gfx950"}
)

# Hardware-legal FP8 formats per supported target architecture.
ARCH_LEGAL_FP8_DTYPES: dict[str, frozenset[str]] = {
    "sm_90a": frozenset({"float8_e4m3fn", "float8_e5m2"}),
    "sm_100a": frozenset({"float8_e4m3fn", "float8_e5m2"}),
    "gfx942": frozenset({"float8_e4m3fnuz"}),
    "gfx950": frozenset({"float8_e4m3fn", "float8_e5m2"}),
}

FP8_MAX_FINITE: dict[str, float] = {
    "float8_e4m3fn": 448.0,
    "float8_e4m3fnuz": 240.0,
    "float8_e5m2": 57344.0,
}

GUARD_SENTINEL_ELEMS = 64
GUARD_SENTINEL_VALUE = -125.0
INTERIOR_POISON_VALUE = -3.5

_NVIDIA_SM_RE = re.compile(r"^(?:sm|compute)_(\d+)([a-z]*)$")
_NVIDIA_DOT_RE = re.compile(r"^(\d+)\.(\d+)([a-z]*)$")

M2_OP_REFERENCES: dict[str, str] = {
    OP_MOE_GROUPED_GEMM: (
        "def run(x, weights, group_offsets, expert_ids=None):\n"
        "    m_total = x.shape[0]\n"
        "    out_dim = weights.shape[1]\n"
        "    out = torch.zeros((m_total, out_dim), device=x.device, dtype=x.dtype)\n"
        "    offs = group_offsets.detach().cpu().tolist()\n"
        "    eids = expert_ids.detach().cpu().tolist() if expert_ids is not None else list(range(len(offs) - 1))\n"
        "    for g in range(len(offs) - 1):\n"
        "        s = int(offs[g])\n"
        "        e = int(offs[g + 1])\n"
        "        if e <= s:\n"
        "            continue\n"
        "        eid = int(eids[g])\n"
        "        if eid < 0:\n"
        "            continue\n"
        "        prod = torch.matmul(x[s:e].float(), weights[eid].float().transpose(-2, -1))\n"
        "        out[s:e] = prod.to(x.dtype)\n"
        "    return out"
    ),
    OP_FP8_BLOCK_SCALED_GEMM: (
        "def run(a, b, a_scale, b_scale):\n"
        "    m, k = a.shape\n"
        "    n = b.shape[0]\n"
        "    sa0, sa1 = a_scale.shape\n"
        "    sb0, sb1 = b_scale.shape\n"
        "    bm = (m + sa0 - 1) // sa0\n"
        "    bka = (k + sa1 - 1) // sa1\n"
        "    bn = (n + sb0 - 1) // sb0\n"
        "    bkb = (k + sb1 - 1) // sb1\n"
        "    a_exp = a_scale.float().repeat_interleave(bm, dim=0)[:m].repeat_interleave(bka, dim=1)[:, :k]\n"
        "    b_exp = b_scale.float().repeat_interleave(bn, dim=0)[:n].repeat_interleave(bkb, dim=1)[:, :k]\n"
        "    prod = torch.matmul(a.float() * a_exp, (b.float() * b_exp).transpose(-2, -1))\n"
        "    return prod.to(torch.bfloat16)"
    ),
}


def canonical_m2_dtype_name(raw_dtype: Any) -> str:
    """Normalize M2 dtype strings including shorthand FP8 names, failing closed on unknown."""
    if raw_dtype is None:
        return ""
    text = str(raw_dtype).strip().lower()
    text = text.removeprefix("torch.").removeprefix("c10::")
    short_fp8 = {
        "e4m3fn": "float8_e4m3fn",
        "e4m3fnuz": "float8_e4m3fnuz",
        "e5m2": "float8_e5m2",
    }
    if text in short_fp8:
        return short_fp8[text]
    return canonical_dtype_name(text)


def normalize_m2_arch(arch: str | None, *, manufacturer: str | None = None) -> str:
    """Normalize accelerator architecture identifier for M2 capability checks."""
    manu = (manufacturer or "").strip().lower()
    raw = (arch or "").strip().lower()
    if not raw or any(ch.isspace() or ch == "/" for ch in raw):
        return ""

    if manu == "nvidia" or not manu:
        m = _NVIDIA_SM_RE.match(raw)
        if m is not None:
            return f"sm_{m.group(1)}{m.group(2)}"
        m = _NVIDIA_DOT_RE.match(raw)
        if m is not None:
            return f"sm_{m.group(1)}{m.group(2)}{m.group(3)}"

    if manu in ("amd", "hygon") or (not manu and ":" in raw):
        colon = raw.find(":")
        if colon > 0:
            raw = raw[:colon]

    return raw


def supports_fp8_block_scaled_gemm(
    arch: str | None, *, manufacturer: str | None = None
) -> bool:
    """Return True iff (manufacturer, arch) supports fp8_block_scaled_gemm fail-closed."""
    manu = (manufacturer or "").strip().lower()
    norm_arch = normalize_m2_arch(arch, manufacturer=manu or None)
    if not norm_arch or norm_arch not in ALL_FP8_BLOCK_SCALED_ARCHS:
        return False
    if manu:
        allowed = FP8_BLOCK_SCALED_GEMM_ARCHS.get(manu)
        if allowed is None or norm_arch not in allowed:
            return False
    return True


def legal_fp8_dtypes_for_arch(
    arch: str | None, *, manufacturer: str | None = None
) -> frozenset[str]:
    """Return the set of legal FP8 canonical dtype names for arch, or empty frozenset."""
    if not supports_fp8_block_scaled_gemm(arch, manufacturer=manufacturer):
        return frozenset()
    norm_arch = normalize_m2_arch(arch, manufacturer=manufacturer)
    return ARCH_LEGAL_FP8_DTYPES.get(norm_arch, frozenset())


def validate_fp8_arch_legality(
    raw_dtype: Any,
    arch: str | None,
    *,
    manufacturer: str | None = None,
) -> str:
    """Validate that raw_dtype is a supported FP8 format legal on arch; fail closed otherwise."""
    canon = canonical_m2_dtype_name(raw_dtype)
    if canon not in FP8_DTYPE_NAMES:
        raise ValueError(
            f"Expected FP8 dtype in {sorted(FP8_DTYPE_NAMES)}, got {raw_dtype!r}"
        )
    if not supports_fp8_block_scaled_gemm(arch, manufacturer=manufacturer):
        raise ValueError(
            f"Architecture {arch!r} (manufacturer={manufacturer!r}) does not support "
            f"FP8 block-scaled GEMM; allowed architectures are {sorted(ALL_FP8_BLOCK_SCALED_ARCHS)}"
        )
    legal = legal_fp8_dtypes_for_arch(arch, manufacturer=manufacturer)
    if canon not in legal:
        norm_arch = normalize_m2_arch(arch, manufacturer=manufacturer)
        raise ValueError(
            f"FP8 dtype {canon!r} is illegal on architecture {norm_arch!r}; "
            f"legal FP8 dtypes are {sorted(legal)}"
        )
    return canon


def validate_destination_passing_style(
    op_family: str,
    destination_passing_style: bool,
) -> None:
    """Enforce that destination_passing_style=True is used strictly on M2 GEMM families."""
    fam = (op_family or "").strip().lower()
    if destination_passing_style and fam not in M2_OP_FAMILIES:
        raise ValueError(
            f"destination_passing_style=True is forbidden for opFamily {op_family!r}; "
            f"only M2 families {sorted(M2_OP_FAMILIES)} permit destination-passing style"
        )


def validate_m2_definition_legality(
    op_family: str,
    definition: dict[str, Any],
    *,
    arch: str | None = None,
    manufacturer: str | None = None,
    destination_passing_style: bool = False,
) -> None:
    """Validate M2 operator family, arch gate, FP8 format legality, and DPS policy."""
    fam = (op_family or str(definition.get("op_type") or "")).strip().lower()
    validate_destination_passing_style(fam, destination_passing_style)
    if fam not in M2_OP_FAMILIES:
        raise ValueError(f"Unsupported M2 opFamily {fam!r}")

    inputs_def = definition.get("inputs") or {}
    outputs_def = definition.get("outputs") or {}
    fp8_seen: list[str] = []

    for spec_map in (inputs_def, outputs_def):
        if not isinstance(spec_map, dict):
            continue
        for spec in spec_map.values():
            if not isinstance(spec, dict):
                continue
            raw_dt = spec.get("dtype")
            if raw_dt is None:
                continue
            canon = canonical_m2_dtype_name(raw_dt)
            if not canon or canon not in SUPPORTED_DTYPE_NAMES:
                raise ValueError(f"Unsupported tensor dtype {raw_dt!r} in {fam!r}")
            if canon in FP8_DTYPE_NAMES:
                fp8_seen.append(canon)

    if fam == OP_FP8_BLOCK_SCALED_GEMM:
        if not supports_fp8_block_scaled_gemm(arch, manufacturer=manufacturer):
            raise ValueError(
                f"opFamily {OP_FP8_BLOCK_SCALED_GEMM!r} is unsupported on "
                f"{manufacturer or 'unknown'}/{arch or 'unknown'}; "
                f"requires {sorted(ALL_FP8_BLOCK_SCALED_ARCHS)}"
            )
        if not fp8_seen:
            raise ValueError(
                f"opFamily {OP_FP8_BLOCK_SCALED_GEMM!r} requires FP8 operand dtypes"
            )
        for fp8_dt in fp8_seen:
            validate_fp8_arch_legality(fp8_dt, arch, manufacturer=manufacturer)
    elif fp8_seen and arch is not None and str(arch).strip():
        for fp8_dt in fp8_seen:
            validate_fp8_arch_legality(fp8_dt, arch, manufacturer=manufacturer)


def get_m2_op_hook_capability(
    engine: str | None,
    engine_version: str | None,
    op_family: str | None,
    *,
    manufacturer: str | None = None,
    architecture: str | None = None,
) -> str:
    """Return 'serving_hooked' or 'no-production-hook' for M2 families under arch gates."""
    del engine_version
    eng = (engine or "").strip().lower()
    fam = (op_family or "").strip().lower()
    if eng not in ("vllm", "sglang"):
        return HOOK_STATUS_NO_PRODUCTION_HOOK
    if fam == OP_MOE_GROUPED_GEMM:
        return HOOK_STATUS_SERVING_HOOKED
    if fam == OP_FP8_BLOCK_SCALED_GEMM:
        if supports_fp8_block_scaled_gemm(architecture, manufacturer=manufacturer):
            return HOOK_STATUS_SERVING_HOOKED
        return HOOK_STATUS_NO_PRODUCTION_HOOK
    return HOOK_STATUS_NO_PRODUCTION_HOOK


class M2EvalTensor:
    """Pure-Python tensor backing with shared storage offsets for offline M2 DPS & sentinel tests."""

    def __init__(
        self,
        vals: Sequence[float | int],
        shape: Sequence[int],
        dtype: str = "float32",
        *,
        device: str = "cuda",
        _storage: list[float | int] | None = None,
        _offset: int = 0,
    ) -> None:
        self.shape = tuple(int(d) for d in shape)
        canon = canonical_m2_dtype_name(dtype)
        if not canon or canon not in SUPPORTED_DTYPE_NAMES:
            raise ValueError(f"Unsupported M2EvalTensor dtype {dtype!r}")
        self.dtype = canon
        self.device = device
        expected_numel = 1
        for dim in self.shape:
            if dim < 0:
                raise ValueError(f"Negative tensor dimension in {self.shape}")
            expected_numel *= dim
        self._numel = expected_numel
        if _storage is not None:
            if _offset < 0 or _offset + expected_numel > len(_storage):
                raise ValueError("M2EvalTensor view exceeds backing storage bounds")
            self._storage = _storage
            self._offset = int(_offset)
        else:
            cast_vals: list[float | int] = (
                [int(v) for v in vals]
                if canon in INTEGER_DTYPE_NAMES or canon == "bool"
                else [float(v) for v in vals]
            )
            if len(cast_vals) != expected_numel:
                raise ValueError(
                    f"Value count {len(cast_vals)} != shape {self.shape} ({expected_numel})"
                )
            self._storage = cast_vals
            self._offset = 0

    @property
    def _vals(self) -> list[float | int]:
        return self._storage[self._offset : self._offset + self._numel]

    def numel(self) -> int:
        return self._numel

    def data_ptr(self) -> int:
        # Synthetic byte-addressed pointer over object identity + element offset (4 bytes/elem).
        return id(self._storage) * 16 + self._offset * 4

    def element_size(self) -> int:
        return 4

    def clone(self) -> M2EvalTensor:
        return M2EvalTensor(
            list(self._vals),
            self.shape,
            dtype=self.dtype,
            device=self.device,
        )

    def copy_from_flat(self, values: Sequence[float | int]) -> M2EvalTensor:
        if len(values) != self._numel:
            raise ValueError(
                f"Cannot copy {len(values)} values into tensor of numel {self._numel}"
            )
        is_int = self.dtype in INTEGER_DTYPE_NAMES or self.dtype == "bool"
        for i, val in enumerate(values):
            self._storage[self._offset + i] = int(val) if is_int else float(val)
        return self

    def slice_flat(self, start: int, length: int, shape: Sequence[int]) -> M2EvalTensor:
        if (
            start < 0
            or length < 0
            or self._offset + start + length > len(self._storage)
        ):
            raise ValueError("Invalid flat slice bounds on M2EvalTensor")
        return M2EvalTensor(
            (),
            shape,
            dtype=self.dtype,
            device=self.device,
            _storage=self._storage,
            _offset=self._offset + start,
        )


def _is_real_torch_tensor(obj: Any) -> bool:
    return (
        not isinstance(obj, M2EvalTensor)
        and not hasattr(obj, "_vals")
        and callable(getattr(obj, "detach", None))
        and callable(getattr(obj, "cpu", None))
        and callable(getattr(obj, "tolist", None))
    )


def _tensor_shape(tensor: Any) -> tuple[int, ...]:
    raw_shape = getattr(tensor, "shape", None)
    if raw_shape is None:
        raise ValueError(f"Expected tensor with .shape, got {type(tensor).__name__}")
    return tuple(int(d) for d in raw_shape)


def _tensor_dtype(tensor: Any) -> str:
    canon = canonical_m2_dtype_name(getattr(tensor, "dtype", None))
    if not canon or canon not in SUPPORTED_DTYPE_NAMES:
        raise ValueError(f"Unsupported tensor dtype {getattr(tensor, 'dtype', None)!r}")
    return canon


def _tensor_flat_floats(tensor: Any) -> list[float]:
    if isinstance(tensor, M2EvalTensor):
        return [float(v) for v in tensor._vals]
    if hasattr(tensor, "_vals"):
        return [float(v) for v in tensor._vals]
    return [float(v) for v in tensor.detach().cpu().float().reshape(-1).tolist()]


def _tensor_flat_ints(tensor: Any) -> list[int]:
    if isinstance(tensor, M2EvalTensor):
        return [int(v) for v in tensor._vals]
    if hasattr(tensor, "_vals"):
        return [int(v) for v in tensor._vals]
    return [int(v) for v in tensor.detach().cpu().reshape(-1).tolist()]


def _quantize_fp8_value(val: float, fp8_dtype: str) -> float:
    if not math.isfinite(val):
        raise ValueError(f"Non-finite value {val!r} cannot be quantized to {fp8_dtype}")
    max_val = FP8_MAX_FINITE[fp8_dtype]
    clamped = max(-max_val, min(max_val, float(val)))
    if clamped == 0.0:
        return 0.0 if fp8_dtype == "float8_e4m3fnuz" else clamped
    mant_bits = 2 if fp8_dtype == "float8_e5m2" else 3
    m, exp = math.frexp(clamped)
    step = 2.0 ** (-mant_bits)
    q_m = round(m / step) * step
    out = math.ldexp(q_m, exp)
    if abs(out) > max_val:
        out = math.copysign(max_val, out)
    if fp8_dtype == "float8_e4m3fnuz" and out == 0.0:
        return 0.0
    return out


def _quantize_lowp_float(val: float, dtype: str) -> float:
    if dtype == "float32" or dtype == "float64":
        return float(val)
    if dtype in FP8_DTYPE_NAMES:
        return _quantize_fp8_value(val, dtype)
    if not math.isfinite(val) or val == 0.0:
        return float(val)
    # Approximate BF16 (7-bit mantissa) and FP16 (10-bit mantissa) rounding.
    mant_bits = 8 if dtype == "bfloat16" else 11
    m, exp = math.frexp(float(val))
    step = 2.0 ** (-mant_bits)
    q_m = round(m / step) * step
    return math.ldexp(q_m, exp)


def _build_output_tensor(
    vals: list[float],
    shape: tuple[int, ...],
    *,
    dtype: str,
    device: str = "cuda",
    torch_mod: Any | None = None,
) -> Any:
    canon = canonical_m2_dtype_name(dtype)
    if not canon or canon not in FLOAT_DTYPE_NAMES:
        raise ValueError(f"Unsupported float output dtype {dtype!r}")

    if (
        torch_mod is not None
        and not hasattr(torch_mod, "_FakeTensor")
        and isinstance(getattr(torch_mod, "Tensor", None), type)
    ):
        _, torch_dt = resolve_torch_dtype(torch_mod, canon)
        fp32_t = torch_mod.tensor(vals, device=device, dtype=torch_mod.float32).reshape(
            shape
        )
        return fp32_t.to(torch_dt)

    rounded = [_quantize_lowp_float(v, canon) for v in vals]
    if torch_mod is not None and callable(getattr(torch_mod, "_FakeTensor", None)):
        fake_cls = torch_mod._FakeTensor
        try:
            return fake_cls(rounded, shape, dtype=canon)
        except TypeError:
            inst = fake_cls(rounded, shape)
            inst.dtype = canon
            return inst
    return M2EvalTensor(rounded, shape, dtype=canon, device=device)


def dequantize_fp8_block_scaled_to_fp32(
    tensor: Any,
    scale: Any,
    *,
    arch: str | None = None,
    manufacturer: str | None = None,
) -> tuple[list[float], tuple[int, ...]]:
    """Dequantize a 2D or 3D FP8 tensor with per-tensor, per-row, or 2D block scales into FP32."""
    dt = _tensor_dtype(tensor)
    if dt not in FP8_DTYPE_NAMES:
        raise ValueError(
            f"Expected FP8 tensor dtype in {sorted(FP8_DTYPE_NAMES)}, got {dt!r}"
        )
    if arch is not None and str(arch).strip():
        validate_fp8_arch_legality(dt, arch, manufacturer=manufacturer)

    scale_dt = _tensor_dtype(scale)
    if scale_dt not in ("float32", "float16", "bfloat16"):
        raise ValueError(
            f"Block scale tensor must have float32/float16/bfloat16 dtype, got {scale_dt!r}"
        )

    t_shape = _tensor_shape(tensor)
    s_shape = _tensor_shape(scale)
    t_vals = _tensor_flat_floats(tensor)
    s_vals = _tensor_flat_floats(scale)

    max_finite = FP8_MAX_FINITE[dt]
    for v in t_vals:
        if not math.isfinite(v):
            raise ValueError(f"FP8 input contains non-finite value {v!r}")
        if abs(v) > max_finite * (1.0 + 1e-5):
            raise ValueError(
                f"FP8 value {v!r} exceeds saturation ceiling {max_finite} for {dt}"
            )
        if dt == "float8_e4m3fnuz" and v == 0.0 and math.copysign(1.0, v) < 0.0:
            raise ValueError("float8_e4m3fnuz forbids negative-zero (-0.0) encoding")
    for sv in s_vals:
        if not math.isfinite(sv):
            raise ValueError(f"Block scale contains non-finite value {sv!r}")

    if len(t_vals) == 0:
        return [], t_shape

    if len(t_shape) == 2:
        d0, d1 = t_shape
        if len(s_vals) == 1:
            sc = s_vals[0]
            return [v * sc for v in t_vals], t_shape
        if len(s_shape) == 1:
            if s_shape[0] == d0:
                s0, s1 = d0, 1
            elif s_shape[0] == d1:
                s0, s1 = 1, d1
            else:
                raise ValueError(
                    f"1D scale shape {s_shape} incompatible with 2D tensor {t_shape}"
                )
        elif len(s_shape) == 2:
            s0, s1 = s_shape
        else:
            raise ValueError(
                f"Scale shape {s_shape} incompatible with 2D tensor {t_shape}"
            )
        if s0 <= 0 or s1 <= 0:
            raise ValueError(f"Invalid non-positive scale shape {s_shape}")
        b0 = max(1, math.ceil(d0 / s0))
        b1 = max(1, math.ceil(d1 / s1))
        if (d0 - 1) // b0 >= s0 or (d1 - 1) // b1 >= s1:
            raise ValueError(
                f"Block scale shape {s_shape} does not cover tensor shape {t_shape}"
            )
        out = [0.0] * len(t_vals)
        for r in range(d0):
            sr = min(s0 - 1, r // b0)
            row_base = r * d1
            s_row_base = sr * s1
            for c in range(d1):
                sc_idx = s_row_base + min(s1 - 1, c // b1)
                out[row_base + c] = t_vals[row_base + c] * s_vals[sc_idx]
        return out, t_shape

    if len(t_shape) == 3:
        groups, d0, d1 = t_shape
        plane = d0 * d1
        if len(s_vals) == 1:
            sc = s_vals[0]
            return [v * sc for v in t_vals], t_shape
        if len(s_shape) != 3 or s_shape[0] != groups:
            raise ValueError(
                f"3D tensor shape {t_shape} requires 3D scale shape (E, S0, S1), got {s_shape}"
            )
        _, s0, s1 = s_shape
        if s0 <= 0 or s1 <= 0:
            raise ValueError(f"Invalid non-positive 3D scale shape {s_shape}")
        b0 = max(1, math.ceil(d0 / s0))
        b1 = max(1, math.ceil(d1 / s1))
        s_plane = s0 * s1
        out = [0.0] * len(t_vals)
        for g in range(groups):
            t_g = g * plane
            s_g = g * s_plane
            for r in range(d0):
                sr = min(s0 - 1, r // b0)
                for c in range(d1):
                    sc_val = s_vals[s_g + sr * s1 + min(s1 - 1, c // b1)]
                    out[t_g + r * d1 + c] = t_vals[t_g + r * d1 + c] * sc_val
        return out, t_shape

    raise ValueError(
        f"Unsupported FP8 tensor rank for shape {t_shape}; expected 2D or 3D"
    )


def fp8_block_scaled_gemm_oracle(
    a: Any,
    b: Any,
    a_scale: Any,
    b_scale: Any,
    *,
    bias: Any = None,
    out_dtype: str = "bfloat16",
    transpose_b: bool = True,
    arch: str | None = None,
    manufacturer: str | None = None,
    torch_mod: Any | None = None,
) -> Any:
    """Reference FP32-accumulated block-scaled FP8 GEMM oracle (supports e4m3fn, e4m3fnuz, e5m2)."""
    if (
        arch is not None
        and str(arch).strip()
        and not supports_fp8_block_scaled_gemm(arch, manufacturer=manufacturer)
    ):
        raise ValueError(
            f"fp8_block_scaled_gemm is unsupported on {manufacturer or 'unknown'}/{arch}"
        )

    a_fp32, a_shape = dequantize_fp8_block_scaled_to_fp32(
        a, a_scale, arch=arch, manufacturer=manufacturer
    )
    b_fp32, b_shape = dequantize_fp8_block_scaled_to_fp32(
        b, b_scale, arch=arch, manufacturer=manufacturer
    )
    if len(a_shape) != 2 or len(b_shape) != 2:
        raise ValueError(
            f"fp8_block_scaled_gemm expects 2D operands, got a={a_shape}, b={b_shape}"
        )

    m, k_a = a_shape
    if transpose_b:
        n, k_b = b_shape
    else:
        k_b, n = b_shape
    if k_a != k_b:
        raise ValueError(
            f"Inner K dimension mismatch in fp8_block_scaled_gemm: a={a_shape}, b={b_shape} (transpose_b={transpose_b})"
        )

    bias_vals: list[float] | None = None
    if bias is not None:
        bias_shape = _tensor_shape(bias)
        if bias_shape != (n,):
            raise ValueError(f"Expected bias shape ({n},), got {bias_shape}")
        bias_vals = _tensor_flat_floats(bias)

    out_vals = [0.0] * (m * n)
    for row in range(m):
        a_base = row * k_a
        out_base = row * n
        for col in range(n):
            acc = 0.0
            if transpose_b:
                b_base = col * k_a
                for kk in range(k_a):
                    acc += a_fp32[a_base + kk] * b_fp32[b_base + kk]
            else:
                for kk in range(k_a):
                    acc += a_fp32[a_base + kk] * b_fp32[kk * n + col]
            if bias_vals is not None:
                acc += bias_vals[col]
            out_vals[out_base + col] = acc

    dev = str(getattr(a, "device", "cuda"))
    return _build_output_tensor(
        out_vals,
        (m, n),
        dtype=out_dtype,
        device=dev,
        torch_mod=torch_mod,
    )


def _moe_grouped_gemm_oracle_torch(
    x: Any,
    weights: Any,
    *,
    group_offsets: Any,
    expert_ids: Any,
    routing_weights: Any,
    bias: Any,
    m_total: int,
    n_out: int,
    num_experts: int,
    transpose_w: bool,
    eff_out_dt: str,
    torch_mod: Any,
) -> Any:
    """GPU/PyTorch fast path for ``moe_grouped_gemm_oracle`` on real PyTorch tensors."""
    _, out_torch_dt = resolve_torch_dtype(torch_mod, eff_out_dt)
    x_dev = getattr(x, "device", "cuda")
    out_t = torch_mod.zeros((m_total, n_out), dtype=torch_mod.float32, device=x_dev)
    rw_t = None
    if routing_weights is not None:
        rw_shape = _tensor_shape(routing_weights)
        if rw_shape not in ((m_total,), (m_total, 1)):
            raise ValueError(
                f"routing_weights shape {rw_shape} must be ({m_total},) or ({m_total}, 1)"
            )
        rw_t = routing_weights.float().reshape(m_total, 1)
    bias_t = None
    bias_per_expert_t = False
    if bias is not None:
        b_shape = _tensor_shape(bias)
        if b_shape == (num_experts, n_out):
            bias_per_expert_t = True
            bias_t = bias.float()
        elif b_shape == (n_out,):
            bias_t = bias.float()
        else:
            raise ValueError(
                f"Unsupported moe_grouped_gemm bias shape {b_shape}; expected ({num_experts}, {n_out}) or ({n_out},)"
            )

    if group_offsets is not None:
        off_dt = _tensor_dtype(group_offsets)
        if off_dt not in ("int32", "int64"):
            raise ValueError(f"group_offsets must be int32 or int64, got {off_dt!r}")
        offs = _tensor_flat_ints(group_offsets)
        if len(offs) < 2:
            raise ValueError(f"group_offsets must have length >= 2, got {len(offs)}")
        if offs[0] != 0 or offs[-1] > m_total:
            raise ValueError(
                f"Invalid group_offsets bounds: start={offs[0]}, end={offs[-1]}, m_total={m_total}"
            )
        for idx in range(len(offs) - 1):
            if offs[idx] > offs[idx + 1]:
                raise ValueError(
                    f"group_offsets must be monotonic non-decreasing, got {offs}"
                )
        num_groups = len(offs) - 1
        if expert_ids is not None:
            eid_dt = _tensor_dtype(expert_ids)
            if eid_dt not in ("int32", "int64"):
                raise ValueError(f"expert_ids must be int32 or int64, got {eid_dt!r}")
            eids = _tensor_flat_ints(expert_ids)
            if len(eids) != num_groups:
                raise ValueError(
                    f"expert_ids length {len(eids)} must equal num_groups {num_groups}"
                )
        else:
            if num_groups > num_experts:
                raise ValueError(
                    f"num_groups {num_groups} exceeds num_experts {num_experts} without expert_ids"
                )
            eids = list(range(num_groups))

        for g in range(num_groups):
            row_start = offs[g]
            row_end = offs[g + 1]
            m_e = row_end - row_start
            eid = eids[g]
            if eid == -1:
                if m_e != 0:
                    raise ValueError(
                        f"Inactive expert_id -1 at group {g} must have M_e == 0, got {m_e}"
                    )
                continue
            if eid < 0 or eid >= num_experts:
                raise ValueError(
                    f"expert_ids[{g}]={eid} out of range [0, {num_experts})"
                )
            if m_e == 0:
                continue
            w_e = weights[eid].float()
            if transpose_w:
                w_e = w_e.transpose(-2, -1)
            prod = torch_mod.matmul(x[row_start:row_end].float(), w_e)
            if bias_t is not None:
                prod = prod + (bias_t[eid] if bias_per_expert_t else bias_t)
            if rw_t is not None:
                prod = prod * rw_t[row_start:row_end]
            out_t[row_start:row_end] = prod
    else:
        eid_dt = _tensor_dtype(expert_ids)
        if eid_dt not in ("int32", "int64"):
            raise ValueError(f"expert_ids must be int32 or int64, got {eid_dt!r}")
        eids = _tensor_flat_ints(expert_ids)
        if len(eids) != m_total:
            raise ValueError(
                f"Per-token expert_ids length {len(eids)} must equal M={m_total}"
            )
        rows_by_expert: dict[int, list[int]] = {}
        for r, eid in enumerate(eids):
            if eid < 0 or eid >= num_experts:
                raise ValueError(
                    f"expert_ids[{r}]={eid} out of range [0, {num_experts})"
                )
            rows_by_expert.setdefault(eid, []).append(r)
        for eid, rows in rows_by_expert.items():
            idx_t = torch_mod.tensor(rows, dtype=torch_mod.int64, device=x.device)
            w_e = weights[eid].float()
            if transpose_w:
                w_e = w_e.transpose(-2, -1)
            prod = torch_mod.matmul(x[idx_t].float(), w_e)
            if bias_t is not None:
                prod = prod + (bias_t[eid] if bias_per_expert_t else bias_t)
            if rw_t is not None:
                prod = prod * rw_t[idx_t]
            out_t[idx_t] = prod

    return out_t.to(out_torch_dt).contiguous()


def moe_grouped_gemm_oracle(
    x: Any,
    weights: Any,
    group_offsets: Any = None,
    expert_ids: Any = None,
    *,
    x_scale: Any = None,
    w_scale: Any = None,
    routing_weights: Any = None,
    bias: Any = None,
    out_dtype: str | None = None,
    transpose_w: bool = True,
    arch: str | None = None,
    manufacturer: str | None = None,
    torch_mod: Any | None = None,
) -> Any:
    """Reference FP32-accumulated grouped-expert MoE GEMM oracle.

    Supports empty expert groups (M_e = 0), skewed expert token counts, non-zero
    expert_ids routing, and optional FP8 block-scaled operands.
    """
    x_dt = _tensor_dtype(x)
    w_dt = _tensor_dtype(weights)
    x_shape = _tensor_shape(x)
    w_shape = _tensor_shape(weights)

    if len(x_shape) != 2 or len(w_shape) != 3:
        raise ValueError(
            f"moe_grouped_gemm expects x=(M, K) and weights=(E, N, K), got x={x_shape}, weights={w_shape}"
        )

    m_total, k_x = x_shape
    num_experts = w_shape[0]
    if transpose_w:
        n_out, k_w = w_shape[1], w_shape[2]
    else:
        k_w, n_out = w_shape[1], w_shape[2]
    if k_x != k_w or num_experts <= 0:
        raise ValueError(
            f"Incompatible moe_grouped_gemm shapes x={x_shape}, weights={w_shape}"
        )

    if group_offsets is None and expert_ids is None:
        raise ValueError("moe_grouped_gemm requires group_offsets and/or expert_ids")

    # Fast GPU/PyTorch execution path when real PyTorch tensors are provided (avoids
    # materializing 200M+ element expert weight tensors into Python float lists).
    if (
        torch_mod is not None
        and not isinstance(x, M2EvalTensor)
        and not isinstance(weights, M2EvalTensor)
        and x_dt in ("float32", "float16", "bfloat16")
        and w_dt in ("float32", "float16", "bfloat16")
        and callable(getattr(torch_mod, "matmul", None))
        and callable(getattr(torch_mod, "zeros", None))
    ):
        return _moe_grouped_gemm_oracle_torch(
            x,
            weights,
            group_offsets=group_offsets,
            expert_ids=expert_ids,
            routing_weights=routing_weights,
            bias=bias,
            m_total=m_total,
            n_out=n_out,
            num_experts=num_experts,
            transpose_w=transpose_w,
            eff_out_dt=out_dtype or x_dt,
            torch_mod=torch_mod,
        )

    if x_dt in FP8_DTYPE_NAMES:
        if x_scale is None:
            raise ValueError("FP8 x activation in moe_grouped_gemm requires x_scale")
        x_fp32, _ = dequantize_fp8_block_scaled_to_fp32(
            x, x_scale, arch=arch, manufacturer=manufacturer
        )
    elif x_dt in ("float32", "float16", "bfloat16"):
        x_fp32 = _tensor_flat_floats(x)
    else:
        raise ValueError(f"Unsupported x dtype {x_dt!r} for moe_grouped_gemm")

    if w_dt in FP8_DTYPE_NAMES:
        if w_scale is None:
            raise ValueError("FP8 weights in moe_grouped_gemm require w_scale")
        w_fp32, _ = dequantize_fp8_block_scaled_to_fp32(
            weights, w_scale, arch=arch, manufacturer=manufacturer
        )
    elif w_dt in ("float32", "float16", "bfloat16"):
        w_fp32 = _tensor_flat_floats(weights)
    else:
        raise ValueError(f"Unsupported weights dtype {w_dt!r} for moe_grouped_gemm")

    rw_vals: list[float] | None = None
    if routing_weights is not None:
        rw_shape = _tensor_shape(routing_weights)
        if rw_shape not in ((m_total,), (m_total, 1)):
            raise ValueError(
                f"routing_weights shape {rw_shape} must be ({m_total},) or ({m_total}, 1)"
            )
        rw_vals = _tensor_flat_floats(routing_weights)

    bias_vals: list[float] | None = None
    bias_per_expert = False
    if bias is not None:
        b_shape = _tensor_shape(bias)
        if b_shape == (num_experts, n_out):
            bias_per_expert = True
            bias_vals = _tensor_flat_floats(bias)
        elif b_shape == (n_out,):
            bias_vals = _tensor_flat_floats(bias)
        else:
            raise ValueError(
                f"Unsupported moe_grouped_gemm bias shape {b_shape}; expected ({num_experts}, {n_out}) or ({n_out},)"
            )

    if group_offsets is None and expert_ids is None:
        raise ValueError("moe_grouped_gemm requires group_offsets and/or expert_ids")

    out_vals = [0.0] * (m_total * n_out)
    w_expert_stride = n_out * k_x

    if group_offsets is not None:
        off_dt = _tensor_dtype(group_offsets)
        if off_dt not in ("int32", "int64"):
            raise ValueError(f"group_offsets must be int32 or int64, got {off_dt!r}")
        offs = _tensor_flat_ints(group_offsets)
        if len(offs) < 2:
            raise ValueError(f"group_offsets must have length >= 2, got {len(offs)}")
        if offs[0] != 0 or offs[-1] > m_total:
            raise ValueError(
                f"Invalid group_offsets bounds: start={offs[0]}, end={offs[-1]}, m_total={m_total}"
            )
        for idx in range(len(offs) - 1):
            if offs[idx] > offs[idx + 1]:
                raise ValueError(
                    f"group_offsets must be monotonic non-decreasing, got {offs}"
                )

        num_groups = len(offs) - 1
        if expert_ids is not None:
            eid_dt = _tensor_dtype(expert_ids)
            if eid_dt not in ("int32", "int64"):
                raise ValueError(f"expert_ids must be int32 or int64, got {eid_dt!r}")
            eids = _tensor_flat_ints(expert_ids)
            if len(eids) != num_groups:
                raise ValueError(
                    f"expert_ids length {len(eids)} must equal num_groups {num_groups}"
                )
        else:
            if num_groups > num_experts:
                raise ValueError(
                    f"num_groups {num_groups} exceeds num_experts {num_experts} without expert_ids"
                )
            eids = list(range(num_groups))

        for g in range(num_groups):
            row_start = offs[g]
            row_end = offs[g + 1]
            m_e = row_end - row_start
            eid = eids[g]
            if eid == -1:
                if m_e != 0:
                    raise ValueError(
                        f"Inactive expert_id -1 at group {g} must have M_e == 0, got {m_e}"
                    )
                continue
            if eid < 0 or eid >= num_experts:
                raise ValueError(
                    f"expert_ids[{g}]={eid} out of range [0, {num_experts})"
                )
            if m_e == 0:
                continue

            w_e_base = eid * w_expert_stride
            for r in range(row_start, row_end):
                x_base = r * k_x
                out_base = r * n_out
                scale_r = rw_vals[r] if rw_vals is not None else 1.0
                for col in range(n_out):
                    acc = 0.0
                    if transpose_w:
                        w_col_base = w_e_base + col * k_x
                        for kk in range(k_x):
                            acc += x_fp32[x_base + kk] * w_fp32[w_col_base + kk]
                    else:
                        for kk in range(k_x):
                            acc += (
                                x_fp32[x_base + kk]
                                * w_fp32[w_e_base + kk * n_out + col]
                            )
                    if bias_vals is not None:
                        b_idx = (eid * n_out + col) if bias_per_expert else col
                        acc += bias_vals[b_idx]
                    out_vals[out_base + col] = acc * scale_r
    else:
        eid_dt = _tensor_dtype(expert_ids)
        if eid_dt not in ("int32", "int64"):
            raise ValueError(f"expert_ids must be int32 or int64, got {eid_dt!r}")
        eids = _tensor_flat_ints(expert_ids)
        if len(eids) != m_total:
            raise ValueError(
                f"Per-token expert_ids length {len(eids)} must equal M={m_total}"
            )
        for r, eid in enumerate(eids):
            if eid < 0 or eid >= num_experts:
                raise ValueError(
                    f"expert_ids[{r}]={eid} out of range [0, {num_experts})"
                )
            w_e_base = eid * w_expert_stride
            x_base = r * k_x
            out_base = r * n_out
            scale_r = rw_vals[r] if rw_vals is not None else 1.0
            for col in range(n_out):
                acc = 0.0
                if transpose_w:
                    w_col_base = w_e_base + col * k_x
                    for kk in range(k_x):
                        acc += x_fp32[x_base + kk] * w_fp32[w_col_base + kk]
                else:
                    for kk in range(k_x):
                        acc += x_fp32[x_base + kk] * w_fp32[w_e_base + kk * n_out + col]
                if bias_vals is not None:
                    b_idx = (eid * n_out + col) if bias_per_expert else col
                    acc += bias_vals[b_idx]
                out_vals[out_base + col] = acc * scale_r

    eff_out_dt = out_dtype or ("bfloat16" if x_dt in FP8_DTYPE_NAMES else x_dt)
    dev = str(getattr(x, "device", "cuda"))
    return _build_output_tensor(
        out_vals,
        (m_total, n_out),
        dtype=eff_out_dt,
        device=dev,
        torch_mod=torch_mod,
    )


def synthesize_moe_routing(
    total_tokens: int,
    num_groups: int,
    *,
    num_experts_local: int | None = None,
    profile: str = "skewed_with_empty",
    seed: int = 0,
) -> tuple[list[int], list[int]]:
    """Synthesize realistic (group_offsets, expert_ids) including skewed loads and M_e=0 empty groups."""
    if total_tokens < 0:
        raise ValueError(f"total_tokens must be >= 0, got {total_tokens}")
    if num_groups <= 0:
        raise ValueError(f"num_groups must be >= 1, got {num_groups}")
    eff_experts = max(num_groups, int(num_experts_local or num_groups))

    counts = [0] * num_groups
    if total_tokens > 0:
        if num_groups == 1 or profile == "single_hot_expert":
            hot_idx = seed % num_groups
            counts[hot_idx] = total_tokens
        elif profile == "uniform":
            base = total_tokens // num_groups
            rem = total_tokens % num_groups
            for g in range(num_groups):
                counts[g] = base + (1 if g < rem else 0)
        else:
            # Default "skewed_with_empty": guarantee >= 1 empty group (M_e == 0) when num_groups >= 2
            # and route a skewed majority to a hot non-zero group index.
            empty_idx = seed % num_groups
            hot_idx = (empty_idx + 1) % num_groups
            active_others = [
                g for g in range(num_groups) if g not in (empty_idx, hot_idx)
            ]
            if not active_others or total_tokens == 1:
                counts[hot_idx] = total_tokens
            else:
                hot_share = max(1, math.ceil(total_tokens * 0.6))
                rem = total_tokens - hot_share
                if rem == 0 and total_tokens >= 2:
                    hot_share = total_tokens - 1
                    rem = 1
                counts[hot_idx] = hot_share
                for idx, g in enumerate(active_others):
                    if rem <= 0:
                        break
                    give = 1 if idx < len(active_others) - 1 else rem
                    give = min(give, rem)
                    counts[g] += give
                    rem -= give
                if rem > 0:
                    counts[hot_idx] += rem

    offsets = [0]
    acc = 0
    for c in counts:
        acc += c
        offsets.append(acc)

    if eff_experts == 1:
        expert_ids = [0] * num_groups
    else:
        step = 3
        while math.gcd(step, eff_experts) != 1:
            step += 2
        start = 1 + (seed % (eff_experts - 1))
        expert_ids = [((start + g * step) % eff_experts) for g in range(num_groups)]
        if all(eid == 0 for eid in expert_ids):
            expert_ids[0] = 1

    return offsets, expert_ids


def _make_tensor_from_floats(
    torch_mod: Any | None,
    vals: list[float],
    shape: tuple[int, ...],
    *,
    canon_dtype: str,
    device: str,
) -> Any:
    if (
        torch_mod is not None
        and not hasattr(torch_mod, "_FakeTensor")
        and isinstance(getattr(torch_mod, "Tensor", None), type)
    ):
        _, torch_dt = resolve_torch_dtype(torch_mod, canon_dtype)
        t = torch_mod.tensor(vals, device=device, dtype=torch_mod.float32).reshape(
            shape
        )
        if canon_dtype == "float8_e4m3fnuz":
            t = torch_mod.where(t == 0.0, torch_mod.full_like(t, 0.125), t)
        return t.to(torch_dt)

    q_vals = [_quantize_lowp_float(v, canon_dtype) for v in vals]
    if torch_mod is not None and callable(getattr(torch_mod, "_FakeTensor", None)):
        fake_cls = torch_mod._FakeTensor
        try:
            return fake_cls(q_vals, shape, dtype=canon_dtype)
        except TypeError:
            inst = fake_cls(q_vals, shape)
            inst.dtype = canon_dtype
            return inst
    return M2EvalTensor(q_vals, shape, dtype=canon_dtype, device=device)


def _make_tensor_from_ints(
    torch_mod: Any | None,
    vals: list[int],
    shape: tuple[int, ...],
    *,
    canon_dtype: str,
    device: str,
) -> Any:
    if (
        torch_mod is not None
        and not hasattr(torch_mod, "_FakeTensor")
        and isinstance(getattr(torch_mod, "Tensor", None), type)
    ):
        _, torch_dt = resolve_torch_dtype(torch_mod, canon_dtype)
        return torch_mod.tensor(vals, device=device, dtype=torch_dt).reshape(shape)
    if torch_mod is not None and callable(getattr(torch_mod, "_FakeTensor", None)):
        fake_cls = torch_mod._FakeTensor
        try:
            return fake_cls(list(vals), shape, dtype=canon_dtype)
        except TypeError:
            inst = fake_cls(list(vals), shape)
            inst.dtype = canon_dtype
            return inst
    return M2EvalTensor(list(vals), shape, dtype=canon_dtype, device=device)


def _ordered_m2_input_names(
    op_family: str,
    inputs_def: dict[str, Any],
    ref_fn: Callable[..., Any] | None = None,
) -> list[str]:
    if ref_fn is not None:
        target = getattr(ref_fn, "__wrapped__", ref_fn)
        try:
            sig = inspect.signature(target)
            sig_names = [
                p.name for p in sig.parameters.values() if p.name in inputs_def
            ]
            if sig_names:
                return sig_names + [k for k in inputs_def if k not in sig_names]
        except (TypeError, ValueError):
            pass

    preferred = (
        (
            "x",
            "weights",
            "group_offsets",
            "expert_ids",
            "x_scale",
            "w_scale",
            "routing_weights",
            "bias",
        )
        if op_family == OP_MOE_GROUPED_GEMM
        else ("a", "b", "a_scale", "b_scale", "bias")
    )
    head = [name for name in preferred if name in inputs_def]
    tail = [name for name in inputs_def if name not in head]
    return head + tail


def ordered_m2_input_names(
    op_family: str,
    inputs_def: dict[str, Any],
    ref_fn: Callable[..., Any] | None = None,
) -> list[str]:
    """Return canonical positional input names for an M2 operator family definition."""
    return _ordered_m2_input_names(op_family, inputs_def, ref_fn=ref_fn)


def generate_m2_inputs(
    torch_mod: Any | None,
    definition: dict[str, Any],
    workloads: list[dict[str, Any]],
    device: str = "cuda",
    *,
    op_family: str = "",
    arch: str | None = None,
    manufacturer: str | None = None,
    routing_profile: str = "skewed_with_empty",
    scale_stress: bool = False,
    seed: int = 0,
    ref_fn: Callable[..., Any] | None = None,
) -> list[list[Any]]:
    """Synthesize M2 inputs with skewed/empty-expert routing and arch-verified FP8 scales."""
    eff_op = (op_family or str(definition.get("op_type") or "")).strip().lower()
    validate_m2_definition_legality(
        eff_op,
        definition,
        arch=arch,
        manufacturer=manufacturer,
    )

    axes_def = definition.get("axes") or {}
    inputs_def = definition.get("inputs") or {}
    ordered_names = _ordered_m2_input_names(eff_op, inputs_def, ref_fn=ref_fn)
    active_workloads = workloads or [{"axes": {}}]

    batches: list[list[Any]] = []
    for wl_idx, wl in enumerate(active_workloads):
        rng = random.Random(10_007 + seed * 97 + wl_idx * 31)
        axis_vals: dict[str, int] = {}
        for ax_name, ax_spec in axes_def.items():
            if isinstance(ax_spec, dict) and ax_spec.get("type") == "const":
                axis_vals[ax_name] = int(ax_spec["value"])
        for ax_name, val in (wl.get("axes") or {}).items():
            axis_vals[ax_name] = int(val)

        resolved_shapes: dict[str, tuple[int, ...]] = {}
        resolved_dtypes: dict[str, str] = {}
        for in_name in ordered_names:
            in_spec = inputs_def[in_name]
            dims: list[int] = []
            for dim_ref in in_spec.get("shape", ()):
                if isinstance(dim_ref, str):
                    if dim_ref in axis_vals:
                        dval = int(axis_vals[dim_ref])
                    elif dim_ref == "num_experts_plus_one":
                        dval = int(axis_vals.get("num_experts_local", 4)) + 1
                    else:
                        dval = 8
                else:
                    dval = int(dim_ref)
                if dval <= 0:
                    raise ValueError(
                        f"Input {in_name!r} resolved non-positive dim {dval} in {in_spec.get('shape')}"
                    )
                dims.append(dval)
            if not dims:
                raise ValueError(f"Input {in_name!r} must declare a non-empty shape")
            resolved_shapes[in_name] = tuple(dims)
            canon_dt = canonical_m2_dtype_name(in_spec.get("dtype", "float32"))
            if not canon_dt or canon_dt not in SUPPORTED_DTYPE_NAMES:
                raise ValueError(
                    f"Unsupported dtype {in_spec.get('dtype')!r} on input {in_name!r}"
                )
            if torch_mod is not None:
                resolve_torch_dtype(torch_mod, canon_dt)
            resolved_dtypes[in_name] = canon_dt

        total_tokens = int(axis_vals.get("num_tokens", axis_vals.get("M", 8)))
        for act_name in ("x", "a", "hidden_states"):
            if act_name in resolved_shapes:
                total_tokens = resolved_shapes[act_name][0]
                break

        num_experts = int(axis_vals.get("num_experts_local", 4))
        if "weights" in resolved_shapes and len(resolved_shapes["weights"]) == 3:
            num_experts = resolved_shapes["weights"][0]

        num_groups = num_experts
        for off_name in ("group_offsets", "expert_offsets"):
            if off_name in resolved_shapes:
                num_groups = max(1, resolved_shapes[off_name][0] - 1)
                break

        wl_profile = str(wl.get("routing_profile") or routing_profile)
        group_offsets_vals, expert_ids_vals = synthesize_moe_routing(
            total_tokens,
            num_groups,
            num_experts_local=num_experts,
            profile=wl_profile,
            seed=seed + wl_idx,
        )

        tensors: list[Any] = []
        for in_name in ordered_names:
            shape = resolved_shapes[in_name]
            canon_dt = resolved_dtypes[in_name]
            numel = 1
            for d in shape:
                numel *= d
            lname = in_name.lower()

            if canon_dt in INTEGER_DTYPE_NAMES:
                if lname in ("group_offsets", "expert_offsets"):
                    int_vals = group_offsets_vals
                elif lname == "expert_ids":
                    if numel == num_groups:
                        int_vals = expert_ids_vals
                    else:
                        int_vals = [
                            expert_ids_vals[idx % len(expert_ids_vals)]
                            for idx in range(numel)
                        ]
                else:
                    int_vals = [
                        ((idx * 3 + 1) % max(2, num_experts)) for idx in range(numel)
                    ]
                tensors.append(
                    _make_tensor_from_ints(
                        torch_mod,
                        int_vals,
                        shape,
                        canon_dtype=canon_dt,
                        device=device,
                    )
                )
            elif "scale" in lname:
                if (
                    torch_mod is not None
                    and numel > 4096
                    and callable(getattr(torch_mod, "tensor", None))
                ):
                    ladder = (
                        (0.03125, 0.25, 1.0, 3.5, 12.0, 0.0625)
                        if scale_stress
                        else tuple(0.125 + 0.0625 * i for i in range(9))
                    )
                    _, scale_torch_dt = resolve_torch_dtype(torch_mod, canon_dt)
                    base_t = torch_mod.tensor(
                        list(ladder),
                        dtype=scale_torch_dt,
                        device=device,
                    )
                    reps = (numel + len(ladder) - 1) // len(ladder)
                    tensors.append(
                        base_t.repeat(reps)[:numel].reshape(shape).contiguous()
                    )
                else:
                    if scale_stress:
                        ladder = (0.03125, 0.25, 1.0, 3.5, 12.0, 0.0625)
                        s_vals = [ladder[idx % len(ladder)] for idx in range(numel)]
                    else:
                        s_vals = [0.125 + 0.0625 * (idx % 9) for idx in range(numel)]
                    tensors.append(
                        _make_tensor_from_floats(
                            torch_mod,
                            s_vals,
                            shape,
                            canon_dtype=canon_dt,
                            device=device,
                        )
                    )
            elif canon_dt in FP8_DTYPE_NAMES:
                max_f = FP8_MAX_FINITE[canon_dt]
                cap = min(max_f * 0.5, 32.0) if scale_stress else 3.5
                if (
                    torch_mod is not None
                    and callable(getattr(torch_mod, "empty", None))
                    and callable(getattr(torch_mod, "where", None))
                ):
                    seed_val = 10_007 + seed * 97 + wl_idx * 31 + len(tensors) * 13
                    gen = None
                    gen_cls = getattr(torch_mod, "Generator", None)
                    if callable(gen_cls):
                        gen = gen_cls(device=device)
                        gen.manual_seed(seed_val)
                    t_fp32 = torch_mod.empty(
                        shape, dtype=torch_mod.float32, device=device
                    )
                    if gen is not None:
                        t_fp32.uniform_(-cap, cap, generator=gen)
                    else:
                        t_fp32.uniform_(-cap, cap)
                    t_fp32 = torch_mod.where(
                        t_fp32.abs() < 0.05,
                        torch_mod.full_like(t_fp32, 0.25),
                        t_fp32,
                    )
                    _, act_torch_dt = resolve_torch_dtype(torch_mod, canon_dt)
                    tensors.append(t_fp32.to(act_torch_dt).contiguous())
                else:
                    f_vals: list[float] = []
                    for _ in range(numel):
                        v = rng.uniform(-cap, cap)
                        if abs(v) < 0.05:
                            v = 0.25
                        f_vals.append(v)
                    tensors.append(
                        _make_tensor_from_floats(
                            torch_mod,
                            f_vals,
                            shape,
                            canon_dtype=canon_dt,
                            device=device,
                        )
                    )
            else:
                if torch_mod is not None and callable(
                    getattr(torch_mod, "randn", None)
                ):
                    seed_val = 10_007 + seed * 97 + wl_idx * 31 + len(tensors) * 13
                    gen = None
                    gen_cls = getattr(torch_mod, "Generator", None)
                    if callable(gen_cls):
                        gen = gen_cls(device=device)
                        gen.manual_seed(seed_val)
                    if gen is not None:
                        t_fp32 = (
                            torch_mod.randn(
                                shape,
                                dtype=torch_mod.float32,
                                device=device,
                                generator=gen,
                            )
                            * 0.75
                        )
                    else:
                        t_fp32 = (
                            torch_mod.randn(
                                shape, dtype=torch_mod.float32, device=device
                            )
                            * 0.75
                        )
                    _, act_torch_dt = resolve_torch_dtype(torch_mod, canon_dt)
                    tensors.append(t_fp32.to(act_torch_dt).contiguous())
                else:
                    f_vals = [rng.gauss(0.0, 0.75) for _ in range(numel)]
                    tensors.append(
                        _make_tensor_from_floats(
                            torch_mod,
                            f_vals,
                            shape,
                            canon_dtype=canon_dt,
                            device=device,
                        )
                    )
        batches.append(tensors)
    return batches


def tensors_alias_or_overlap(a: Any, b: Any) -> bool:
    """Return True if tensors a and b share or overlap underlying memory storage."""
    if a is None or b is None:
        return False
    if a is b:
        return True

    if isinstance(a, M2EvalTensor) and isinstance(b, M2EvalTensor):
        if a._storage is not b._storage:
            return False
        a0, a1 = a._offset, a._offset + a._numel
        b0, b1 = b._offset, b._offset + b._numel
        if a._numel == 0 or b._numel == 0:
            return a0 == b0
        return max(a0, b0) < min(a1, b1)

    ptr_a_fn = getattr(a, "data_ptr", None)
    ptr_b_fn = getattr(b, "data_ptr", None)
    if callable(ptr_a_fn) and callable(ptr_b_fn):
        ptr_a = int(ptr_a_fn())
        ptr_b = int(ptr_b_fn())
        if ptr_a == 0 or ptr_b == 0:
            return False
        es_a = (
            int(a.element_size()) if callable(getattr(a, "element_size", None)) else 4
        )
        es_b = (
            int(b.element_size()) if callable(getattr(b, "element_size", None)) else 4
        )
        nb_a = max(1, int(a.numel()) * es_a)
        nb_b = max(1, int(b.numel()) * es_b)
        return max(ptr_a, ptr_b) < min(ptr_a + nb_a, ptr_b + nb_b)

    return False


def _snapshot_tensor_bits(
    tensor: Any,
) -> tuple[str, tuple[int, ...], Any]:
    dt = _tensor_dtype(tensor)
    shp = _tensor_shape(tensor)
    if (
        not isinstance(tensor, M2EvalTensor)
        and callable(getattr(tensor, "detach", None))
        and callable(getattr(tensor, "clone", None))
        and callable(getattr(tensor, "eq", None))
    ):
        return dt, shp, tensor.detach().clone()
    if dt in INTEGER_DTYPE_NAMES or dt == "bool":
        return dt, shp, _tensor_flat_ints(tensor)
    return dt, shp, _tensor_flat_floats(tensor)


def _assert_snapshot_unchanged(
    tensor: Any,
    snap: tuple[str, tuple[int, ...], Any],
    label: str,
) -> None:
    exp_dt, exp_shp, exp_vals = snap
    cur_dt = _tensor_dtype(tensor)
    cur_shp = _tensor_shape(tensor)
    if cur_dt != exp_dt or cur_shp != exp_shp:
        raise RuntimeError(
            f"Read-only input {label} metadata mutated: ({cur_dt}, {cur_shp}) != ({exp_dt}, {exp_shp})"
        )
    if (
        not isinstance(exp_vals, list)
        and callable(getattr(tensor, "eq", None))
        and callable(getattr(exp_vals, "eq", None))
    ):
        same = tensor.eq(exp_vals)
        if (
            cur_dt not in INTEGER_DTYPE_NAMES
            and cur_dt != "bool"
            and callable(getattr(tensor, "isnan", None))
        ):
            same = same | (tensor.isnan() & exp_vals.isnan())
        if not bool(same.all().item()):
            raise RuntimeError(f"Read-only input {label} mutated in-place on GPU")
        return

    _, _, cur_vals = _snapshot_tensor_bits(tensor)
    if len(cur_vals) != len(exp_vals):
        raise RuntimeError(
            f"Read-only input {label} metadata mutated: ({cur_dt}, {cur_shp}) != ({exp_dt}, {exp_shp})"
        )
    for idx, (cv, ev) in enumerate(zip(cur_vals, exp_vals, strict=True)):
        if isinstance(ev, float) and math.isnan(ev):
            if not (isinstance(cv, float) and math.isnan(cv)):
                raise RuntimeError(
                    f"Read-only input {label} mutated at flat index {idx}"
                )
        elif cv != ev:
            raise RuntimeError(
                f"Read-only input {label} mutated in-place at flat index {idx}: {cv} != {ev}"
            )


def allocate_guarded_output_buffer(
    shape: tuple[int, ...],
    *,
    dtype: str,
    device: str = "cuda",
    torch_mod: Any | None = None,
    guard_elems: int = GUARD_SENTINEL_ELEMS,
) -> tuple[Any, Callable[[], None]]:
    """Allocate a pre/post sentinel-guarded output view and return (out_view, check_sentinels)."""
    canon = canonical_m2_dtype_name(dtype)
    numel = 1
    for d in shape:
        numel *= d
    total = numel + 2 * guard_elems

    if (
        torch_mod is not None
        and not hasattr(torch_mod, "_FakeTensor")
        and isinstance(getattr(torch_mod, "Tensor", None), type)
    ):
        _, torch_dt = resolve_torch_dtype(torch_mod, canon)
        backing = torch_mod.full(
            (total,), GUARD_SENTINEL_VALUE, device=device, dtype=torch_dt
        )
        expected_guard = backing[:guard_elems].detach().cpu().float().tolist()
        interior = backing[guard_elems : guard_elems + numel]
        interior.fill_(INTERIOR_POISON_VALUE)
        out_view = interior.view(shape)

        def _check_torch_guards() -> None:
            pre = backing[:guard_elems].detach().cpu().float().tolist()
            post = backing[guard_elems + numel :].detach().cpu().float().tolist()
            if pre != expected_guard or post != expected_guard:
                raise RuntimeError(
                    "Out-of-bounds write detected in destination_passing_style sentinel guard region"
                )

        return out_view, _check_torch_guards

    sentinel_q = _quantize_lowp_float(GUARD_SENTINEL_VALUE, canon)
    poison_q = _quantize_lowp_float(INTERIOR_POISON_VALUE, canon)
    backing_list: list[float | int] = (
        [sentinel_q] * guard_elems + [poison_q] * numel + [sentinel_q] * guard_elems
    )
    full_eval = M2EvalTensor(
        (),
        (total,),
        dtype=canon,
        device=device,
        _storage=backing_list,
        _offset=0,
    )
    out_eval = full_eval.slice_flat(guard_elems, numel, shape)

    def _check_eval_guards() -> None:
        pre = full_eval._storage[:guard_elems]
        post = full_eval._storage[guard_elems + numel :]
        if any(v != sentinel_q for v in pre) or any(v != sentinel_q for v in post):
            raise RuntimeError(
                "Out-of-bounds write detected in destination_passing_style sentinel guard region"
            )

    return out_eval, _check_eval_guards


def invoke_m2_candidate(
    cand_fn: Callable[..., Any],
    inputs: Sequence[Any],
    *,
    op_family: str,
    destination_passing_style: bool = False,
    out_buffer: Any = None,
) -> Any:
    """Invoke an M2 candidate in return-value or destination-passing style with aliasing checks."""
    validate_destination_passing_style(op_family, destination_passing_style)
    sig = inspect.signature(cand_fn)
    params = sig.parameters
    has_var_kw = any(p.kind == inspect.Parameter.VAR_KEYWORD for p in params.values())

    if not destination_passing_style:
        if "out" in params and params["out"].default is inspect.Parameter.empty:
            raise ValueError(
                "Candidate requires 'out' buffer while destination_passing_style=False"
            )
        ret = cand_fn(*inputs)
        if ret is None:
            raise RuntimeError("Return-value candidate returned None")
        for idx, inp in enumerate(inputs):
            if tensors_alias_or_overlap(ret, inp):
                raise ValueError(
                    f"Candidate output aliases read-only input tensor at position {idx}"
                )
        return ret

    if out_buffer is None:
        raise ValueError(
            "destination_passing_style=True requires a preallocated out_buffer"
        )
    for idx, inp in enumerate(inputs):
        if tensors_alias_or_overlap(out_buffer, inp):
            raise ValueError(
                f"Destination output buffer aliases read-only input tensor at position {idx}"
            )

    if (
        "out" in params and params["out"].kind != inspect.Parameter.POSITIONAL_ONLY
    ) or has_var_kw:
        ret = cand_fn(*inputs, out=out_buffer)
    else:
        pos_params = [
            p
            for p in params.values()
            if p.kind
            in (
                inspect.Parameter.POSITIONAL_ONLY,
                inspect.Parameter.POSITIONAL_OR_KEYWORD,
            )
        ]
        if len(pos_params) == len(inputs) + 1:
            ret = cand_fn(*inputs, out_buffer)
        else:
            raise ValueError(
                "destination_passing_style=True candidate does not accept 'out' keyword or trailing output buffer"
            )

    if ret is not None:
        if not tensors_alias_or_overlap(ret, out_buffer):
            raise RuntimeError(
                "destination_passing_style=True candidate returned a freshly allocated tensor instead of writing into out"
            )
        for idx, inp in enumerate(inputs):
            if tensors_alias_or_overlap(ret, inp):
                raise ValueError(
                    f"Candidate output aliases read-only input tensor at position {idx}"
                )
    return out_buffer


def resolve_m2_dps_output_shape(
    op_family: str,
    inputs: Sequence[Any],
    *,
    definition: dict[str, Any] | None = None,
    ordered_input_names: Sequence[str] | None = None,
    ref_fn: Callable[..., Any] | None = None,
) -> tuple[int, ...]:
    """Resolve expected output shape for M2 destination-passing-style buffers from definition or inputs."""
    fam = op_family.strip().lower()
    if fam not in M2_OP_FAMILIES:
        raise ValueError(
            f"destination_passing_style output shape resolution is only valid for M2 families, got {op_family!r}"
        )

    if (
        isinstance(definition, dict)
        and definition.get("outputs")
        and definition.get("inputs")
    ):
        axes_def = definition.get("axes") or {}
        inputs_def = definition.get("inputs") or {}
        outputs_def = definition.get("outputs") or {}
        axis_vals: dict[str, int] = {}
        for ax_name, ax_spec in axes_def.items():
            if isinstance(ax_spec, dict) and ax_spec.get("type") == "const":
                axis_vals[ax_name] = int(ax_spec["value"])
        ordered = (
            [str(n) for n in ordered_input_names if str(n) in inputs_def]
            if ordered_input_names
            else _ordered_m2_input_names(fam, inputs_def, ref_fn=ref_fn)
        )
        for idx, in_name in enumerate(ordered):
            if idx >= len(inputs):
                break
            in_spec = inputs_def.get(in_name) or {}
            decl_dims = in_spec.get("shape") or ()
            actual_shp = _tensor_shape(inputs[idx])
            if len(decl_dims) == len(actual_shp):
                for dim_ref, actual_dim in zip(decl_dims, actual_shp, strict=True):
                    if isinstance(dim_ref, str):
                        axis_vals[dim_ref] = int(actual_dim)
        first_out = next(iter(outputs_def.values()), None)
        if isinstance(first_out, dict) and first_out.get("shape"):
            resolved: list[int] = []
            all_found = True
            for dim_ref in first_out["shape"]:
                if isinstance(dim_ref, str):
                    if dim_ref not in axis_vals:
                        all_found = False
                        break
                    resolved.append(int(axis_vals[dim_ref]))
                else:
                    resolved.append(int(dim_ref))
            if all_found and resolved and all(d > 0 for d in resolved):
                return tuple(resolved)

    if len(inputs) < 2:
        raise ValueError(
            f"{fam} destination_passing_style requires at least 2 input tensors, got {len(inputs)}"
        )
    act_shp = _tensor_shape(inputs[0])
    w_shp = _tensor_shape(inputs[1])
    if len(act_shp) < 1:
        raise ValueError(f"{fam} activation tensor must be at least 1-D, got {act_shp}")
    if len(w_shp) == 2:
        n_dim = int(w_shp[0])
    elif len(w_shp) == 3:
        n_dim = int(w_shp[1])
    else:
        raise ValueError(
            f"{fam} weight tensor must be 2-D [N, K] or 3-D [E, N, K] when output axes are omitted, got {w_shp}"
        )
    return (*act_shp[:-1], n_dim)


def evaluate_m2_oracle_fp32(
    op_family: str,
    inputs: Sequence[Any],
    definition: dict[str, Any],
    *,
    arch: str | None = None,
    manufacturer: str | None = None,
    torch_mod: Any | None = None,
) -> tuple[Any, str]:
    """Compute (fp32_oracle_tensor, expected_output_dtype) for an M2 operator family."""
    fam = op_family.strip().lower()
    outputs_def = definition.get("outputs") or {}
    first_out_spec = (
        next(iter(outputs_def.values()), {}) if isinstance(outputs_def, dict) else {}
    )
    raw_out_dt = (
        first_out_spec.get("dtype") if isinstance(first_out_spec, dict) else None
    )

    if fam == OP_FP8_BLOCK_SCALED_GEMM:
        if len(inputs) < 4:
            raise ValueError(
                f"fp8_block_scaled_gemm expects at least 4 inputs (a, b, a_scale, b_scale), got {len(inputs)}"
            )
        exp_dt = canonical_m2_dtype_name(raw_out_dt or "bfloat16")
        bias = inputs[4] if len(inputs) >= 5 else None
        fp32_ref = fp8_block_scaled_gemm_oracle(
            inputs[0],
            inputs[1],
            inputs[2],
            inputs[3],
            bias=bias,
            out_dtype="float32",
            arch=arch,
            manufacturer=manufacturer,
            torch_mod=torch_mod,
        )
        return fp32_ref, exp_dt

    if fam == OP_MOE_GROUPED_GEMM:
        if len(inputs) < 3:
            raise ValueError(
                f"moe_grouped_gemm expects at least 3 inputs (x, weights, group_offsets), got {len(inputs)}"
            )
        in0_dt = _tensor_dtype(inputs[0])
        exp_dt = canonical_m2_dtype_name(
            raw_out_dt or ("bfloat16" if in0_dt in FP8_DTYPE_NAMES else in0_dt)
        )
        ordered = _ordered_m2_input_names(fam, definition.get("inputs") or {})
        by_name = {
            name: inputs[idx] for idx, name in enumerate(ordered) if idx < len(inputs)
        }
        x_in = by_name.get("x", inputs[0])
        w_in = by_name.get("weights", inputs[1])
        go_in = by_name.get("group_offsets", inputs[2] if len(inputs) > 2 else None)
        eid_in = by_name.get("expert_ids", inputs[3] if len(inputs) > 3 else None)
        fp32_ref = moe_grouped_gemm_oracle(
            x_in,
            w_in,
            group_offsets=go_in,
            expert_ids=eid_in,
            x_scale=by_name.get("x_scale"),
            w_scale=by_name.get("w_scale"),
            routing_weights=by_name.get("routing_weights"),
            bias=by_name.get("bias"),
            out_dtype="float32",
            arch=arch,
            manufacturer=manufacturer,
            torch_mod=torch_mod,
        )
        return fp32_ref, exp_dt

    raise ValueError(f"Unsupported M2 oracle opFamily {op_family!r}")


def verify_m2_candidate(
    cand_fn: Callable[..., Any],
    *,
    op_family: str,
    definition: dict[str, Any],
    workloads: list[dict[str, Any]] | None = None,
    destination_passing_style: bool = False,
    arch: str | None = None,
    manufacturer: str | None = None,
    torch_mod: Any | None = None,
    atol: float | None = None,
    rtol: float | None = None,
    include_held_out_stress: bool = True,
    supplied_out_buffer: Any = None,
) -> dict[str, Any]:
    """Run full M2 oracle parity, input-immutability, aliasing, sentinel OOB, and held-out stress checks."""
    fam = op_family.strip().lower()
    validate_m2_definition_legality(
        fam,
        definition,
        arch=arch,
        manufacturer=manufacturer,
        destination_passing_style=destination_passing_style,
    )

    eff_atol = (
        float(atol)
        if atol is not None
        else (2e-2 if fam == OP_FP8_BLOCK_SCALED_GEMM else 1e-2)
    )
    eff_rtol = (
        float(rtol)
        if rtol is not None
        else (2e-2 if fam == OP_FP8_BLOCK_SCALED_GEMM else 1e-2)
    )

    base_wls = list(workloads) if workloads else [{"axes": {}}]
    batches = generate_m2_inputs(
        torch_mod,
        definition,
        base_wls,
        arch=arch,
        manufacturer=manufacturer,
        routing_profile="skewed_with_empty",
        seed=1,
    )
    if include_held_out_stress:
        batches.extend(
            generate_m2_inputs(
                torch_mod,
                definition,
                base_wls[:1],
                arch=arch,
                manufacturer=manufacturer,
                routing_profile="single_hot_expert",
                scale_stress=(fam == OP_FP8_BLOCK_SCALED_GEMM),
                seed=99,
            )
        )

    all_ok = True
    max_abs = 0.0
    max_rel = 0.0

    for batch_idx, raw_inputs in enumerate(batches):
        cloned_inputs = [
            inp.clone() if callable(getattr(inp, "clone", None)) else inp
            for inp in raw_inputs
        ]
        snapshots = [_snapshot_tensor_bits(inp) for inp in cloned_inputs]
        fp32_ref, exp_out_dt = evaluate_m2_oracle_fp32(
            fam,
            raw_inputs,
            definition,
            arch=arch,
            manufacturer=manufacturer,
            torch_mod=torch_mod,
        )
        ref_shape = _tensor_shape(fp32_ref)
        dev = str(getattr(cloned_inputs[0], "device", "cuda"))

        check_guards: Callable[[], None] | None = None
        out_buf: Any = None
        if destination_passing_style:
            if supplied_out_buffer is not None and batch_idx == 0:
                out_buf = supplied_out_buffer
            else:
                out_buf, check_guards = allocate_guarded_output_buffer(
                    ref_shape,
                    dtype=exp_out_dt,
                    device=dev,
                    torch_mod=torch_mod,
                )

        cand_out = invoke_m2_candidate(
            cand_fn,
            cloned_inputs,
            op_family=fam,
            destination_passing_style=destination_passing_style,
            out_buffer=out_buf,
        )
        if check_guards is not None:
            check_guards()

        for in_idx, (inp, snap) in enumerate(
            zip(cloned_inputs, snapshots, strict=True)
        ):
            _assert_snapshot_unchanged(inp, snap, f"arg[{in_idx}]")

        # Wrap FP32 oracle values with expected output dtype metadata so N0 dtype check
        # enforces exact output dtype while N1 compares against FP32 oracle values.
        typed_oracle = M2EvalTensor(
            _tensor_flat_floats(fp32_ref),
            ref_shape,
            dtype=exp_out_dt,
            device=dev,
        )
        ok, cur_abs, cur_rel = compare_family_outputs(
            cand_out,
            typed_oracle,
            op_family=fam,
            atol=eff_atol,
            rtol=eff_rtol,
            expected_dtypes=exp_out_dt,
            inputs=cloned_inputs,
        )
        all_ok = all_ok and ok
        max_abs = max(max_abs, cur_abs)
        max_rel = max(max_rel, cur_rel)

    return {
        "passed": bool(all_ok),
        "max_abs_error": max_abs,
        "max_relative_error": max_rel,
        "workloads_evaluated": len(batches),
        "destination_passing_style": destination_passing_style,
    }


def _register_m2_defaults() -> None:
    register_family_spec(
        FamilyVerificationSpec(
            op_family=OP_MOE_GROUPED_GEMM,
            return_container="tensor",
            min_matched_ratio=0.99,
            min_cosine_similarity=0.999,
            default_hook_status=HOOK_STATUS_SERVING_HOOKED,
        )
    )
    register_family_spec(
        FamilyVerificationSpec(
            op_family=OP_FP8_BLOCK_SCALED_GEMM,
            return_container="tensor",
            min_matched_ratio=0.95,
            min_cosine_similarity=0.998,
            default_hook_status=HOOK_STATUS_NO_PRODUCTION_HOOK,
        )
    )


_register_m2_defaults()

__all__ = [
    "ALL_FP8_BLOCK_SCALED_ARCHS",
    "ARCH_LEGAL_FP8_DTYPES",
    "FP8_BLOCK_SCALED_GEMM_ARCHS",
    "FP8_MAX_FINITE",
    "GUARD_SENTINEL_ELEMS",
    "GUARD_SENTINEL_VALUE",
    "M2_OP_FAMILIES",
    "M2_OP_REFERENCES",
    "OP_FP8_BLOCK_SCALED_GEMM",
    "OP_MOE_GROUPED_GEMM",
    "M2EvalTensor",
    "allocate_guarded_output_buffer",
    "canonical_m2_dtype_name",
    "dequantize_fp8_block_scaled_to_fp32",
    "evaluate_m2_oracle_fp32",
    "fp8_block_scaled_gemm_oracle",
    "generate_m2_inputs",
    "get_m2_op_hook_capability",
    "invoke_m2_candidate",
    "legal_fp8_dtypes_for_arch",
    "moe_grouped_gemm_oracle",
    "normalize_m2_arch",
    "ordered_m2_input_names",
    "resolve_m2_dps_output_shape",
    "supports_fp8_block_scaled_gemm",
    "synthesize_moe_routing",
    "tensors_alias_or_overlap",
    "validate_destination_passing_style",
    "validate_fp8_arch_legality",
    "validate_m2_definition_legality",
    "verify_m2_candidate",
]
