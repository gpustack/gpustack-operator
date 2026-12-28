# SPDX-License-Identifier: Apache-2.0
"""Declarative DtypeProfile, QuantFormatSpec, and bit-width QuantPrecisionTier registry.

Pure Python stdlib only: zero torch/triton/third-party imports and zero cross-package
dependencies so ``forgevo_eval``, ``forgevo_plugin``, and ``gpustack_engine_sentinel``
remain 100% standalone.
"""

from __future__ import annotations

import math
import re
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass, replace
from typing import Any, Literal, TypedDict

TensorRole = Literal[
    "activation",
    "weight",
    "scale",
    "global_scale",
    "zero_point",
    "bias",
    "routing_index",
    "mask",
    "state",
    "output",
]

ALLOWED_TENSOR_ROLES: frozenset[str] = frozenset(
    {
        "activation",
        "weight",
        "scale",
        "global_scale",
        "zero_point",
        "bias",
        "routing_index",
        "mask",
        "state",
        "output",
    }
)

# Declarative normalization map for op-specific / legacy CaptureUnit wire roles
# emitted by vLLM/SGLang MoE, RoPE, and RMSNorm producers onto canonical TensorRole.
TENSOR_ROLE_ALIASES: Mapping[str, TensorRole] = {
    "routing": "routing_index",
    "expert_map": "routing_index",
    "group_offsets": "routing_index",
    "sorted_token_ids": "routing_index",
    "routing_block_ids": "routing_index",
    "num_tokens_post_padded": "routing_index",
    "positions": "routing_index",
    "topk_weights": "state",
    "cos_sin_cache": "state",
    "residual": "activation",
    "tensor": "activation",
}


def normalize_tensor_role(raw_role: Any) -> TensorRole | None:
    """Normalize a canonical or legacy op-specific CaptureUnit tensor role, or return None."""
    if not isinstance(raw_role, str):
        return None
    norm = raw_role.strip().lower()
    if not norm:
        return None
    if norm in ALLOWED_TENSOR_ROLES:
        return norm  # type: ignore[return-value]
    return TENSOR_ROLE_ALIASES.get(norm)


ScaleLayoutKind = Literal[
    "none",
    "scalar",
    "per_token",
    "per_channel",
    "group_1d",
    "block_2d",
    "nvfp4_swizzled_128x4",
]

ALLOWED_SCALE_LAYOUTS: frozenset[str] = frozenset(
    {
        "none",
        "scalar",
        "per_token",
        "per_channel",
        "group_1d",
        "block_2d",
        "nvfp4_swizzled_128x4",
    }
)

PackedAxisKind = Literal["none", "k", "n"]

ArchSupportPredicate = Callable[[str, str], bool]  # (manufacturer, canonical_arch) -> bool

CANONICAL_ROUTING_INDEX_NAMES: frozenset[str] = frozenset(
    {
        "topk_ids",
        "sorted_token_ids",
        "expert_ids",
        "expert_map",
        "group_offsets",
        "num_tokens_post_padded",
        "slot_mapping",
        "block_tables",
        "seq_lens",
        "context_lens",
        "query_start_loc",
        "cu_seqlens_q",
        "cu_seqlens_k",
        "positions",
        "position_ids",
        "token_indices",
        "draft_token_ids",
        "target_token_ids",
    }
)

DUAL_REFERENCE_SIGMA_CONFIDENCE = 3.0
DUAL_REFERENCE_MIN_STAT_MARGIN = 0.05
DUAL_REFERENCE_MAX_STAT_MARGIN = 0.15
DUAL_REFERENCE_OUT_ULP_MULTIPLIER = 2.0

_E2M1_POSITIVE_MAGS: tuple[float, ...] = (0.0, 0.5, 1.0, 1.5, 2.0, 3.0, 4.0, 6.0)
_E2M1_NIBBLE_LUT: tuple[float, ...] = (
    0.0,
    0.5,
    1.0,
    1.5,
    2.0,
    3.0,
    4.0,
    6.0,
    -0.0,
    -0.5,
    -1.0,
    -1.5,
    -2.0,
    -3.0,
    -4.0,
    -6.0,
)

_NVIDIA_SM_RE = re.compile(r"^(?:sm|compute)_(\d+)([a-z]*)$")
_NVIDIA_DOT_RE = re.compile(r"^(\d+)\.(\d+)([a-z]*)$")
_CANON_NVIDIA_SM_RE = re.compile(r"^sm_(\d+)([a-z]*)$")
_CANON_AMD_GFX_RE = re.compile(r"^gfx([0-9a-f]+)$")
_CDNA3_FNUZ_RE = re.compile(r"^gfx94[0-9a-f]+$")
_CDNA4_PLUS_RE = re.compile(r"^gfx95[0-9a-f]+$")
_RDNA4_PLUS_RE = re.compile(r"^gfx12[0-9a-f]+$")


@dataclass(frozen=True)
class DtypeProfile:
    """Intrinsic bit-level physical specification of an individual storage/element dtype."""

    name: str
    aliases: tuple[str, ...]
    launch_table_token: str | None
    bit_width: int
    storage_bytes: int
    mantissa_bits: int
    exponent_bits: int
    packing_factor: int
    scale_dtype: str | None
    group_size: tuple[int, int] | None
    is_signed: bool
    is_floating: bool
    has_negative_zero: bool
    saturation_max: float | None
    min_subnormal_ulp: float
    arch_support_predicate_id: str
    arch_support_predicate: ArchSupportPredicate
    tensor_role_constraints: frozenset[TensorRole]

    @property
    def unit_roundoff(self) -> float:
        """Half-ULP relative rounding quantum u(m) = 2^(-(m + 1)) for floating/quant types."""
        if not self.is_floating and self.bit_width >= 16:
            return 0.0
        return 2.0 ** (-(self.mantissa_bits + 1))

    @property
    def logical_element_bytes(self) -> float:
        return float(self.storage_bytes) / float(self.packing_factor)

    def to_dict(self) -> dict[str, Any]:
        return {
            "name": self.name,
            "aliases": list(self.aliases),
            "launchTableToken": self.launch_table_token,
            "bitWidth": self.bit_width,
            "storageBytes": self.storage_bytes,
            "mantissaBits": self.mantissa_bits,
            "exponentBits": self.exponent_bits,
            "packingFactor": self.packing_factor,
            "scaleDtype": self.scale_dtype,
            "groupSize": list(self.group_size) if self.group_size is not None else None,
            "isSigned": self.is_signed,
            "isFloating": self.is_floating,
            "hasNegativeZero": self.has_negative_zero,
            "saturationMax": self.saturation_max,
            "minSubnormalUlp": self.min_subnormal_ulp,
            "archSupportPredicateId": self.arch_support_predicate_id,
            "tensorRoleConstraints": sorted(self.tensor_role_constraints),
        }


@dataclass(frozen=True)
class QuantFormatSpec:
    """Composite quantization contract binding storage containers, packing, and block scales."""

    name: str
    aliases: tuple[str, ...]
    element_logical_dtype: str
    storage_dtype: str
    activation_dtype: str
    bit_width: int
    mantissa_bits: int
    exponent_bits: int
    packing_factor: int
    packed_axis: PackedAxisKind
    scale_dtype: str | None
    global_scale_dtype: str | None
    scale_layout: ScaleLayoutKind
    group_size: tuple[int, int] | None
    is_signed: bool
    is_floating: bool
    has_zero_point: bool
    dynamic_activation_quant: bool
    saturation_max: float
    arch_support_predicate_id: str
    arch_support_predicate: ArchSupportPredicate
    tensor_role_constraints: Mapping[TensorRole, frozenset[str]]

    def to_dict(self) -> dict[str, Any]:
        return {
            "name": self.name,
            "aliases": list(self.aliases),
            "elementLogicalDtype": self.element_logical_dtype,
            "storageDtype": self.storage_dtype,
            "activationDtype": self.activation_dtype,
            "bitWidth": self.bit_width,
            "mantissaBits": self.mantissa_bits,
            "exponentBits": self.exponent_bits,
            "packingFactor": self.packing_factor,
            "packedAxis": self.packed_axis,
            "scaleDtype": self.scale_dtype,
            "globalScaleDtype": self.global_scale_dtype,
            "scaleLayout": self.scale_layout,
            "groupSize": list(self.group_size) if self.group_size is not None else None,
            "isSigned": self.is_signed,
            "isFloating": self.is_floating,
            "hasZeroPoint": self.has_zero_point,
            "dynamicActivationQuant": self.dynamic_activation_quant,
            "saturationMax": self.saturation_max,
            "archSupportPredicateId": self.arch_support_predicate_id,
            "tensorRoleConstraints": {
                role: sorted(dts) for role, dts in self.tensor_role_constraints.items()
            },
        }


@dataclass(frozen=True)
class QuantPrecisionTier:
    """Bit-width / mantissa-derived parity tolerance envelope."""

    tier_id: str
    min_mantissa_bits: int
    max_mantissa_bits: int
    base_atol: float
    rtol: float
    max_rel_l2: float
    min_cos: float | None
    min_matched_ratio: float
    requires_dual_reference: bool

    def to_dict(self) -> dict[str, Any]:
        return {
            "tierId": self.tier_id,
            "minMantissaBits": self.min_mantissa_bits,
            "maxMantissaBits": self.max_mantissa_bits,
            "baseAtol": self.base_atol,
            "rtol": self.rtol,
            "maxRelL2": self.max_rel_l2,
            "minCos": self.min_cos,
            "minMatchedRatio": self.min_matched_ratio,
            "requiresDualReference": self.requires_dual_reference,
        }


class CaptureQuantMetadataDict(TypedDict, total=False):
    """Additive wire fields on gpustack-forge-capture/v1 CaptureUnit / DenseLinearCaptureSpec."""

    quantFormat: str
    packingFactor: int
    scaleDtype: str
    hasGlobalScale: bool


def normalize_gpu_manufacturer(manufacturer: str | None) -> str:
    """Normalize GPU manufacturer token to ``nvidia``, ``amd``, ``hygon``, or ``""``."""
    raw = (manufacturer or "").strip().lower()
    if raw in ("nvidia", "cuda"):
        return "nvidia"
    if raw in ("amd", "rocm"):
        return "amd"
    if raw == "hygon":
        return "hygon"
    return raw


def normalize_gpu_arch(manufacturer: str | None, arch: str | None) -> str:
    """Normalize GPU arch token cleanly without raising on unknown strings."""
    manu = normalize_gpu_manufacturer(manufacturer)
    raw = (arch or "").strip().lower()
    if not raw or any(ch.isspace() or ch == "/" for ch in raw):
        return ""
    if manu in ("nvidia", ""):
        m = _NVIDIA_SM_RE.match(raw)
        if m is not None:
            return f"sm_{m.group(1)}{m.group(2)}"
        m = _NVIDIA_DOT_RE.match(raw)
        if m is not None:
            return f"sm_{m.group(1)}{m.group(2)}{m.group(3)}"
    if manu in ("amd", "hygon", "") and ":" in raw:
        raw = raw.split(":", 1)[0]
    return raw


def parse_nvidia_sm_num(canon_arch: str) -> int | None:
    m = _CANON_NVIDIA_SM_RE.match(canon_arch)
    return int(m.group(1)) if m is not None else None


def is_cdna3_fnuz_arch(arch: str | None) -> bool:
    """Return True iff ``arch`` is an AMD CDNA3 (``gfx94x``) target requiring FNUZ FP8 encoding."""
    canon = normalize_gpu_arch("amd", arch)
    return bool(_CDNA3_FNUZ_RE.match(canon))


def _resolve_manu_and_arch(manufacturer: str | None, arch: str | None) -> tuple[str, str]:
    manu = normalize_gpu_manufacturer(manufacturer)
    canon = normalize_gpu_arch(manu, arch)
    if not canon:
        return manu, ""
    if _CANON_NVIDIA_SM_RE.match(canon):
        if manu and manu != "nvidia":
            return manu, ""
        return "nvidia", canon
    if _CANON_AMD_GFX_RE.match(canon):
        if manu and manu not in ("amd", "hygon"):
            return manu, ""
        return (manu or "amd"), canon
    return manu, ""


def pred_all_gpu(manufacturer: str, canonical_arch: str) -> bool:
    manu, canon = _resolve_manu_and_arch(manufacturer, canonical_arch)
    if not canon:
        return False
    if manu == "nvidia":
        sm = parse_nvidia_sm_num(canon)
        return sm is not None and sm >= 70
    return manu in ("amd", "hygon") and bool(_CANON_AMD_GFX_RE.match(canon))


def pred_ocp_fp8_arch(manufacturer: str, canonical_arch: str) -> bool:
    """Software-dequant & storage legality: all valid GPUs except CDNA3 gfx94x."""
    manu, canon = _resolve_manu_and_arch(manufacturer, canonical_arch)
    if not pred_all_gpu(manu, canon):
        return False
    if manu in ("amd", "hygon") and _CDNA3_FNUZ_RE.match(canon):
        return False
    return True


def pred_ocp_fp8_hardware_arch(manufacturer: str, canonical_arch: str) -> bool:
    """Hardware-native / compiler ISA legality for OCP FP8 (excludes gfx90a & RDNA3 gfx11xx)."""
    manu, canon = _resolve_manu_and_arch(manufacturer, canonical_arch)
    if not pred_all_gpu(manu, canon):
        return False
    if manu == "nvidia":
        sm = parse_nvidia_sm_num(canon)
        return sm is not None and sm >= 80
    return bool(_CDNA4_PLUS_RE.match(canon) or _RDNA4_PLUS_RE.match(canon))


def pred_cdna3_fnuz_arch(manufacturer: str, canonical_arch: str) -> bool:
    manu, canon = _resolve_manu_and_arch(manufacturer, canonical_arch)
    return manu in ("amd", "hygon") and bool(_CDNA3_FNUZ_RE.match(canon))


def pred_nvfp4_native_arch(manufacturer: str, canonical_arch: str) -> bool:
    manu, canon = _resolve_manu_and_arch(manufacturer, canonical_arch)
    if manu != "nvidia" or not canon:
        return False
    sm = parse_nvidia_sm_num(canon)
    return sm is not None and sm >= 100


def pred_mxfp4_native_arch(manufacturer: str, canonical_arch: str) -> bool:
    manu, canon = _resolve_manu_and_arch(manufacturer, canonical_arch)
    if not canon:
        return False
    if manu == "nvidia":
        sm = parse_nvidia_sm_num(canon)
        return sm is not None and sm >= 100
    return manu in ("amd", "hygon") and bool(_CDNA4_PLUS_RE.match(canon))


ARCH_SUPPORT_PREDICATES: dict[str, ArchSupportPredicate] = {
    "all_gpu": pred_all_gpu,
    "ocp_fp8_arch": pred_ocp_fp8_arch,
    "ocp_fp8_hardware_arch": pred_ocp_fp8_hardware_arch,
    "cdna3_fnuz_arch": pred_cdna3_fnuz_arch,
    "nvfp4_native_arch": pred_nvfp4_native_arch,
    "mxfp4_native_arch": pred_mxfp4_native_arch,
}


DTYPE_PROFILE_REGISTRY: dict[str, DtypeProfile] = {
    "float32": DtypeProfile(
        name="float32",
        aliases=("fp32", "float"),
        launch_table_token="fp32",
        bit_width=32,
        storage_bytes=4,
        mantissa_bits=23,
        exponent_bits=8,
        packing_factor=1,
        scale_dtype=None,
        group_size=None,
        is_signed=True,
        is_floating=True,
        has_negative_zero=True,
        saturation_max=3.4028235e38,
        min_subnormal_ulp=2.0**-149,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints=frozenset(
            {"activation", "weight", "scale", "global_scale", "bias", "state", "output"}
        ),
    ),
    "float16": DtypeProfile(
        name="float16",
        aliases=("fp16", "half"),
        launch_table_token="fp16",
        bit_width=16,
        storage_bytes=2,
        mantissa_bits=10,
        exponent_bits=5,
        packing_factor=1,
        scale_dtype=None,
        group_size=None,
        is_signed=True,
        is_floating=True,
        has_negative_zero=True,
        saturation_max=65504.0,
        min_subnormal_ulp=2.0**-24,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints=frozenset(
            {"activation", "weight", "scale", "bias", "state", "output"}
        ),
    ),
    "bfloat16": DtypeProfile(
        name="bfloat16",
        aliases=("bf16",),
        launch_table_token="bf16",
        bit_width=16,
        storage_bytes=2,
        mantissa_bits=7,
        exponent_bits=8,
        packing_factor=1,
        scale_dtype=None,
        group_size=None,
        is_signed=True,
        is_floating=True,
        has_negative_zero=True,
        saturation_max=3.3895314e38,
        min_subnormal_ulp=2.0**-133,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints=frozenset(
            {"activation", "weight", "scale", "bias", "state", "output"}
        ),
    ),
    "float8_e4m3fn": DtypeProfile(
        name="float8_e4m3fn",
        aliases=("fp8_e4m3fn", "e4m3fn"),
        launch_table_token="fp8_e4m3fn",
        bit_width=8,
        storage_bytes=1,
        mantissa_bits=3,
        exponent_bits=4,
        packing_factor=1,
        scale_dtype=None,
        group_size=None,
        is_signed=True,
        is_floating=True,
        has_negative_zero=True,
        saturation_max=448.0,
        min_subnormal_ulp=2.0**-9,
        arch_support_predicate_id="ocp_fp8_arch",
        arch_support_predicate=pred_ocp_fp8_arch,
        tensor_role_constraints=frozenset({"activation", "weight", "scale", "state", "output"}),
    ),
    "float8_e4m3fnuz": DtypeProfile(
        name="float8_e4m3fnuz",
        aliases=("fp8_e4m3fnuz", "e4m3fnuz"),
        launch_table_token="fp8_e4m3fnuz",
        bit_width=8,
        storage_bytes=1,
        mantissa_bits=3,
        exponent_bits=4,
        packing_factor=1,
        scale_dtype=None,
        group_size=None,
        is_signed=True,
        is_floating=True,
        has_negative_zero=False,
        saturation_max=240.0,
        min_subnormal_ulp=2.0**-10,
        arch_support_predicate_id="cdna3_fnuz_arch",
        arch_support_predicate=pred_cdna3_fnuz_arch,
        tensor_role_constraints=frozenset({"activation", "weight", "state", "output"}),
    ),
    "float8_e5m2": DtypeProfile(
        name="float8_e5m2",
        aliases=("fp8_e5m2", "e5m2"),
        launch_table_token="fp8_e5m2",
        bit_width=8,
        storage_bytes=1,
        mantissa_bits=2,
        exponent_bits=5,
        packing_factor=1,
        scale_dtype=None,
        group_size=None,
        is_signed=True,
        is_floating=True,
        has_negative_zero=True,
        saturation_max=57344.0,
        min_subnormal_ulp=2.0**-16,
        arch_support_predicate_id="ocp_fp8_arch",
        arch_support_predicate=pred_ocp_fp8_arch,
        tensor_role_constraints=frozenset({"activation", "weight", "state", "output"}),
    ),
    "float8_e5m2fnuz": DtypeProfile(
        name="float8_e5m2fnuz",
        aliases=("fp8_e5m2fnuz", "e5m2fnuz"),
        launch_table_token="fp8_e5m2fnuz",
        bit_width=8,
        storage_bytes=1,
        mantissa_bits=2,
        exponent_bits=5,
        packing_factor=1,
        scale_dtype=None,
        group_size=None,
        is_signed=True,
        is_floating=True,
        has_negative_zero=False,
        saturation_max=57344.0,
        min_subnormal_ulp=2.0**-17,
        arch_support_predicate_id="cdna3_fnuz_arch",
        arch_support_predicate=pred_cdna3_fnuz_arch,
        tensor_role_constraints=frozenset({"activation", "weight", "state", "output"}),
    ),
    "float8_e8m0fnu": DtypeProfile(
        name="float8_e8m0fnu",
        aliases=("fp8_e8m0fnu", "ue8m0", "e8m0"),
        launch_table_token="ue8m0",
        bit_width=8,
        storage_bytes=1,
        mantissa_bits=0,
        exponent_bits=8,
        packing_factor=1,
        scale_dtype=None,
        group_size=None,
        is_signed=False,
        is_floating=True,
        has_negative_zero=False,
        saturation_max=2.0**127,
        min_subnormal_ulp=2.0**-127,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints=frozenset({"scale"}),
    ),
    "float6_e3m2fn": DtypeProfile(
        name="float6_e3m2fn",
        aliases=("fp6_e3m2fn", "fp6_e3m2"),
        launch_table_token="fp6_e3m2fn",
        bit_width=6,
        storage_bytes=1,
        mantissa_bits=2,
        exponent_bits=3,
        packing_factor=1,
        scale_dtype="float8_e8m0fnu",
        group_size=(1, 32),
        is_signed=True,
        is_floating=True,
        has_negative_zero=True,
        saturation_max=28.0,
        min_subnormal_ulp=2.0**-4,
        arch_support_predicate_id="mxfp4_native_arch",
        arch_support_predicate=pred_mxfp4_native_arch,
        tensor_role_constraints=frozenset({"activation", "weight"}),
    ),
    "float6_e2m3fn": DtypeProfile(
        name="float6_e2m3fn",
        aliases=("fp6_e2m3fn", "fp6_e2m3"),
        launch_table_token="fp6_e2m3fn",
        bit_width=6,
        storage_bytes=1,
        mantissa_bits=3,
        exponent_bits=2,
        packing_factor=1,
        scale_dtype="float8_e8m0fnu",
        group_size=(1, 32),
        is_signed=True,
        is_floating=True,
        has_negative_zero=True,
        saturation_max=7.5,
        min_subnormal_ulp=2.0**-3,
        arch_support_predicate_id="mxfp4_native_arch",
        arch_support_predicate=pred_mxfp4_native_arch,
        tensor_role_constraints=frozenset({"activation", "weight"}),
    ),
    "float4_e2m1fn_x2": DtypeProfile(
        name="float4_e2m1fn_x2",
        aliases=("fp4_e2m1_x2", "fp4_e2m1_packed", "fp4_e2m1", "e2m1"),
        launch_table_token="fp4_e2m1_packed",
        bit_width=4,
        storage_bytes=1,
        mantissa_bits=1,
        exponent_bits=2,
        packing_factor=2,
        scale_dtype=None,
        group_size=None,
        is_signed=True,
        is_floating=True,
        has_negative_zero=True,
        saturation_max=6.0,
        min_subnormal_ulp=0.5,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints=frozenset({"activation", "weight", "output"}),
    ),
    "int8": DtypeProfile(
        name="int8",
        aliases=("i8",),
        launch_table_token="int8",
        bit_width=8,
        storage_bytes=1,
        mantissa_bits=7,
        exponent_bits=0,
        packing_factor=1,
        scale_dtype=None,
        group_size=None,
        is_signed=True,
        is_floating=False,
        has_negative_zero=False,
        saturation_max=127.0,
        min_subnormal_ulp=1.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints=frozenset({"activation", "weight", "mask", "state", "output"}),
    ),
    "uint8": DtypeProfile(
        name="uint8",
        aliases=("u8",),
        launch_table_token="uint8",
        bit_width=8,
        storage_bytes=1,
        mantissa_bits=8,
        exponent_bits=0,
        packing_factor=1,
        scale_dtype=None,
        group_size=None,
        is_signed=False,
        is_floating=False,
        has_negative_zero=False,
        saturation_max=255.0,
        min_subnormal_ulp=1.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints=frozenset(
            {"activation", "weight", "scale", "zero_point", "mask", "state", "output"}
        ),
    ),
    "int32": DtypeProfile(
        name="int32",
        aliases=("int", "i32"),
        launch_table_token="int32",
        bit_width=32,
        storage_bytes=4,
        mantissa_bits=31,
        exponent_bits=0,
        packing_factor=1,
        scale_dtype=None,
        group_size=None,
        is_signed=True,
        is_floating=False,
        has_negative_zero=False,
        saturation_max=2147483647.0,
        min_subnormal_ulp=1.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints=frozenset(
            {"weight", "zero_point", "routing_index", "mask", "state", "output"}
        ),
    ),
    "int64": DtypeProfile(
        name="int64",
        aliases=("long", "i64"),
        launch_table_token="int64",
        bit_width=64,
        storage_bytes=8,
        mantissa_bits=63,
        exponent_bits=0,
        packing_factor=1,
        scale_dtype=None,
        group_size=None,
        is_signed=True,
        is_floating=False,
        has_negative_zero=False,
        saturation_max=None,
        min_subnormal_ulp=1.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints=frozenset({"routing_index", "mask", "state", "output"}),
    ),
    "bool": DtypeProfile(
        name="bool",
        aliases=("i1",),
        launch_table_token="bool",
        bit_width=1,
        storage_bytes=1,
        mantissa_bits=0,
        exponent_bits=0,
        packing_factor=1,
        scale_dtype=None,
        group_size=None,
        is_signed=False,
        is_floating=False,
        has_negative_zero=False,
        saturation_max=1.0,
        min_subnormal_ulp=1.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints=frozenset({"mask", "output"}),
    ),
}

_DTYPE_ALIAS_MAP: dict[str, str] = {}
for _prof_name, _prof in DTYPE_PROFILE_REGISTRY.items():
    _DTYPE_ALIAS_MAP[_prof_name] = _prof_name
    for _alias in _prof.aliases:
        _DTYPE_ALIAS_MAP[_alias] = _prof_name

_EXTRA_CANONICAL_DTYPES: dict[str, tuple[str, int]] = {
    "float64": ("float64", 8),
    "fp64": ("float64", 8),
    "double": ("float64", 8),
    "int16": ("int16", 2),
    "i16": ("int16", 2),
    "uint16": ("uint16", 2),
    "u16": ("uint16", 2),
    "uint32": ("uint32", 4),
    "u32": ("uint32", 4),
    "uint64": ("uint64", 8),
    "u64": ("uint64", 8),
}

_FP4_STORAGE_DTYPES: frozenset[str] = frozenset({"uint8", "float4_e2m1fn_x2"})
_E8M0_SCALE_DTYPES: frozenset[str] = frozenset({"float8_e8m0fnu", "uint8"})
_FLOAT_SCALE_DTYPES: frozenset[str] = frozenset({"float32", "float16", "bfloat16"})
_HALF_ACT_DTYPES: frozenset[str] = frozenset({"float16", "bfloat16"})

QUANT_FORMAT_REGISTRY: dict[str, QuantFormatSpec] = {
    "unquantized_fp32": QuantFormatSpec(
        name="unquantized_fp32",
        aliases=("fp32",),
        element_logical_dtype="float32",
        storage_dtype="float32",
        activation_dtype="float32",
        bit_width=32,
        mantissa_bits=23,
        exponent_bits=8,
        packing_factor=1,
        packed_axis="none",
        scale_dtype=None,
        global_scale_dtype=None,
        scale_layout="none",
        group_size=None,
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=False,
        saturation_max=3.4028235e38,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": frozenset({"float32"}),
            "weight": frozenset({"float32"}),
            "bias": frozenset({"float32"}),
            "output": frozenset({"float32"}),
        },
    ),
    "unquantized_fp16": QuantFormatSpec(
        name="unquantized_fp16",
        aliases=("fp16",),
        element_logical_dtype="float16",
        storage_dtype="float16",
        activation_dtype="float16",
        bit_width=16,
        mantissa_bits=10,
        exponent_bits=5,
        packing_factor=1,
        packed_axis="none",
        scale_dtype=None,
        global_scale_dtype=None,
        scale_layout="none",
        group_size=None,
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=False,
        saturation_max=65504.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": frozenset({"float16"}),
            "weight": frozenset({"float16"}),
            "bias": frozenset({"float16"}),
            "output": frozenset({"float16"}),
        },
    ),
    "unquantized_bf16": QuantFormatSpec(
        name="unquantized_bf16",
        aliases=("bf16",),
        element_logical_dtype="bfloat16",
        storage_dtype="bfloat16",
        activation_dtype="bfloat16",
        bit_width=16,
        mantissa_bits=7,
        exponent_bits=8,
        packing_factor=1,
        packed_axis="none",
        scale_dtype=None,
        global_scale_dtype=None,
        scale_layout="none",
        group_size=None,
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=False,
        saturation_max=3.3895314e38,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": frozenset({"bfloat16"}),
            "weight": frozenset({"bfloat16"}),
            "bias": frozenset({"bfloat16"}),
            "output": frozenset({"bfloat16"}),
        },
    ),
    "fp8_per_tensor": QuantFormatSpec(
        name="fp8_per_tensor",
        aliases=("fp8", "fp8_w8a8"),
        element_logical_dtype="float8_e4m3fn",
        storage_dtype="float8_e4m3fn",
        activation_dtype="float8_e4m3fn",
        bit_width=8,
        mantissa_bits=3,
        exponent_bits=4,
        packing_factor=1,
        packed_axis="none",
        scale_dtype="float32",
        global_scale_dtype=None,
        scale_layout="scalar",
        group_size=None,
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=True,
        saturation_max=448.0,
        arch_support_predicate_id="ocp_fp8_arch",
        arch_support_predicate=pred_ocp_fp8_arch,
        tensor_role_constraints={
            "activation": frozenset({"float8_e4m3fn", "bfloat16", "float16"}),
            "weight": frozenset({"float8_e4m3fn"}),
            "scale": frozenset({"float32"}),
            "output": _HALF_ACT_DTYPES | frozenset({"float32", "float8_e4m3fn"}),
        },
    ),
    "fp8_per_channel": QuantFormatSpec(
        name="fp8_per_channel",
        aliases=(),
        element_logical_dtype="float8_e4m3fn",
        storage_dtype="float8_e4m3fn",
        activation_dtype="float8_e4m3fn",
        bit_width=8,
        mantissa_bits=3,
        exponent_bits=4,
        packing_factor=1,
        packed_axis="none",
        scale_dtype="float32",
        global_scale_dtype=None,
        scale_layout="per_channel",
        group_size=(1, -1),
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=True,
        saturation_max=448.0,
        arch_support_predicate_id="ocp_fp8_arch",
        arch_support_predicate=pred_ocp_fp8_arch,
        tensor_role_constraints={
            "activation": frozenset({"float8_e4m3fn", "bfloat16", "float16"}),
            "weight": frozenset({"float8_e4m3fn"}),
            "scale": frozenset({"float32"}),
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "fp8_block": QuantFormatSpec(
        name="fp8_block",
        aliases=("fp8_block_2d",),
        element_logical_dtype="float8_e4m3fn",
        storage_dtype="float8_e4m3fn",
        activation_dtype="float8_e4m3fn",
        bit_width=8,
        mantissa_bits=3,
        exponent_bits=4,
        packing_factor=1,
        packed_axis="none",
        scale_dtype="float32",
        global_scale_dtype=None,
        scale_layout="block_2d",
        group_size=(128, 128),
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=True,
        saturation_max=448.0,
        arch_support_predicate_id="ocp_fp8_arch",
        arch_support_predicate=pred_ocp_fp8_arch,
        tensor_role_constraints={
            "activation": frozenset({"float8_e4m3fn", "bfloat16", "float16"}),
            "weight": frozenset({"float8_e4m3fn"}),
            "scale": frozenset({"float32"}),
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "fp8_fnuz_per_tensor": QuantFormatSpec(
        name="fp8_fnuz_per_tensor",
        aliases=(),
        element_logical_dtype="float8_e4m3fnuz",
        storage_dtype="float8_e4m3fnuz",
        activation_dtype="float8_e4m3fnuz",
        bit_width=8,
        mantissa_bits=3,
        exponent_bits=4,
        packing_factor=1,
        packed_axis="none",
        scale_dtype="float32",
        global_scale_dtype=None,
        scale_layout="scalar",
        group_size=None,
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=True,
        saturation_max=240.0,
        arch_support_predicate_id="cdna3_fnuz_arch",
        arch_support_predicate=pred_cdna3_fnuz_arch,
        tensor_role_constraints={
            "activation": frozenset({"float8_e4m3fnuz", "bfloat16", "float16"}),
            "weight": frozenset({"float8_e4m3fnuz"}),
            "scale": frozenset({"float32"}),
            "output": _HALF_ACT_DTYPES | frozenset({"float32", "float8_e4m3fnuz"}),
        },
    ),
    "fp8_fnuz_per_channel": QuantFormatSpec(
        name="fp8_fnuz_per_channel",
        aliases=(),
        element_logical_dtype="float8_e4m3fnuz",
        storage_dtype="float8_e4m3fnuz",
        activation_dtype="float8_e4m3fnuz",
        bit_width=8,
        mantissa_bits=3,
        exponent_bits=4,
        packing_factor=1,
        packed_axis="none",
        scale_dtype="float32",
        global_scale_dtype=None,
        scale_layout="per_channel",
        group_size=(1, -1),
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=True,
        saturation_max=240.0,
        arch_support_predicate_id="cdna3_fnuz_arch",
        arch_support_predicate=pred_cdna3_fnuz_arch,
        tensor_role_constraints={
            "activation": frozenset({"float8_e4m3fnuz", "bfloat16", "float16"}),
            "weight": frozenset({"float8_e4m3fnuz"}),
            "scale": frozenset({"float32"}),
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "fp8_fnuz_block": QuantFormatSpec(
        name="fp8_fnuz_block",
        aliases=(),
        element_logical_dtype="float8_e4m3fnuz",
        storage_dtype="float8_e4m3fnuz",
        activation_dtype="float8_e4m3fnuz",
        bit_width=8,
        mantissa_bits=3,
        exponent_bits=4,
        packing_factor=1,
        packed_axis="none",
        scale_dtype="float32",
        global_scale_dtype=None,
        scale_layout="block_2d",
        group_size=(128, 128),
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=True,
        saturation_max=240.0,
        arch_support_predicate_id="cdna3_fnuz_arch",
        arch_support_predicate=pred_cdna3_fnuz_arch,
        tensor_role_constraints={
            "activation": frozenset({"float8_e4m3fnuz", "bfloat16", "float16"}),
            "weight": frozenset({"float8_e4m3fnuz"}),
            "scale": frozenset({"float32"}),
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "fp8_e5m2_per_tensor": QuantFormatSpec(
        name="fp8_e5m2_per_tensor",
        aliases=("fp8_e5m2",),
        element_logical_dtype="float8_e5m2",
        storage_dtype="float8_e5m2",
        activation_dtype="float8_e5m2",
        bit_width=8,
        mantissa_bits=2,
        exponent_bits=5,
        packing_factor=1,
        packed_axis="none",
        scale_dtype="float32",
        global_scale_dtype=None,
        scale_layout="scalar",
        group_size=None,
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=True,
        saturation_max=57344.0,
        arch_support_predicate_id="ocp_fp8_arch",
        arch_support_predicate=pred_ocp_fp8_arch,
        tensor_role_constraints={
            "activation": frozenset({"float8_e5m2", "bfloat16", "float16"}),
            "weight": frozenset({"float8_e5m2"}),
            "scale": frozenset({"float32"}),
            "output": _HALF_ACT_DTYPES | frozenset({"float32", "float8_e5m2"}),
        },
    ),
    "mxfp8_e4m3": QuantFormatSpec(
        name="mxfp8_e4m3",
        aliases=("mxfp8",),
        element_logical_dtype="float8_e4m3fn",
        storage_dtype="float8_e4m3fn",
        activation_dtype="float8_e4m3fn",
        bit_width=8,
        mantissa_bits=3,
        exponent_bits=4,
        packing_factor=1,
        packed_axis="none",
        scale_dtype="float8_e8m0fnu",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 32),
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=True,
        saturation_max=448.0,
        arch_support_predicate_id="mxfp4_native_arch",
        arch_support_predicate=pred_mxfp4_native_arch,
        tensor_role_constraints={
            "activation": frozenset({"float8_e4m3fn", "bfloat16", "float16"}),
            "weight": frozenset({"float8_e4m3fn"}),
            "scale": _E8M0_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "int8_w8a8": QuantFormatSpec(
        name="int8_w8a8",
        aliases=("w8a8", "int8"),
        element_logical_dtype="int8",
        storage_dtype="int8",
        activation_dtype="int8",
        bit_width=8,
        mantissa_bits=6,
        exponent_bits=0,
        packing_factor=1,
        packed_axis="none",
        scale_dtype="float32",
        global_scale_dtype=None,
        scale_layout="per_channel",
        group_size=(1, -1),
        is_signed=True,
        is_floating=False,
        has_zero_point=False,
        dynamic_activation_quant=True,
        saturation_max=127.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": frozenset({"int8", "bfloat16", "float16"}),
            "weight": frozenset({"int8"}),
            "scale": _FLOAT_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "w4a16_awq_int32": QuantFormatSpec(
        name="w4a16_awq_int32",
        aliases=("w4a16", "awq_int32", "awq"),
        element_logical_dtype="uint4",
        storage_dtype="int32",
        activation_dtype="float16",
        bit_width=4,
        mantissa_bits=3,
        exponent_bits=0,
        packing_factor=8,
        packed_axis="n",
        scale_dtype="float16",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 128),
        is_signed=False,
        is_floating=False,
        has_zero_point=True,
        dynamic_activation_quant=False,
        saturation_max=15.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": frozenset({"int32"}),
            "scale": _FLOAT_SCALE_DTYPES,
            "zero_point": frozenset({"int32"}),
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "w4a16_gptq_int32": QuantFormatSpec(
        name="w4a16_gptq_int32",
        aliases=("gptq_int32", "gptq"),
        element_logical_dtype="uint4",
        storage_dtype="int32",
        activation_dtype="float16",
        bit_width=4,
        mantissa_bits=3,
        exponent_bits=0,
        packing_factor=8,
        packed_axis="k",
        scale_dtype="float16",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 128),
        is_signed=False,
        is_floating=False,
        has_zero_point=True,
        dynamic_activation_quant=False,
        saturation_max=15.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": frozenset({"int32"}),
            "scale": _FLOAT_SCALE_DTYPES,
            "zero_point": frozenset({"int32"}),
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "w4a16_marlin_int32": QuantFormatSpec(
        name="w4a16_marlin_int32",
        aliases=("marlin_int32", "w4a16_marlin"),
        element_logical_dtype="int4",
        storage_dtype="int32",
        activation_dtype="bfloat16",
        bit_width=4,
        mantissa_bits=3,
        exponent_bits=0,
        packing_factor=8,
        packed_axis="k",
        scale_dtype="bfloat16",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 128),
        is_signed=True,
        is_floating=False,
        has_zero_point=False,
        dynamic_activation_quant=False,
        saturation_max=7.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": frozenset({"int32"}),
            "scale": _FLOAT_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "nvfp4_w4a4": QuantFormatSpec(
        name="nvfp4_w4a4",
        aliases=("nvfp4",),
        element_logical_dtype="fp4_e2m1",
        storage_dtype="uint8",
        activation_dtype="uint8",
        bit_width=4,
        mantissa_bits=1,
        exponent_bits=2,
        packing_factor=2,
        packed_axis="k",
        scale_dtype="float8_e4m3fn",
        global_scale_dtype="float32",
        scale_layout="group_1d",
        group_size=(1, 16),
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=True,
        saturation_max=6.0,
        arch_support_predicate_id="nvfp4_native_arch",
        arch_support_predicate=pred_nvfp4_native_arch,
        tensor_role_constraints={
            "activation": _FP4_STORAGE_DTYPES | _HALF_ACT_DTYPES,
            "weight": _FP4_STORAGE_DTYPES,
            "scale": frozenset({"float8_e4m3fn"}),
            "global_scale": frozenset({"float32"}),
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "nvfp4_w4a16": QuantFormatSpec(
        name="nvfp4_w4a16",
        aliases=(),
        element_logical_dtype="fp4_e2m1",
        storage_dtype="uint8",
        activation_dtype="bfloat16",
        bit_width=4,
        mantissa_bits=1,
        exponent_bits=2,
        packing_factor=2,
        packed_axis="k",
        scale_dtype="float8_e4m3fn",
        global_scale_dtype="float32",
        scale_layout="group_1d",
        group_size=(1, 16),
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=False,
        saturation_max=6.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": _FP4_STORAGE_DTYPES,
            "scale": frozenset({"float8_e4m3fn"}),
            "global_scale": frozenset({"float32"}),
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "mxfp4_w4a4": QuantFormatSpec(
        name="mxfp4_w4a4",
        aliases=("mxfp4",),
        element_logical_dtype="fp4_e2m1",
        storage_dtype="uint8",
        activation_dtype="uint8",
        bit_width=4,
        mantissa_bits=1,
        exponent_bits=2,
        packing_factor=2,
        packed_axis="k",
        scale_dtype="float8_e8m0fnu",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 32),
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=True,
        saturation_max=6.0,
        arch_support_predicate_id="mxfp4_native_arch",
        arch_support_predicate=pred_mxfp4_native_arch,
        tensor_role_constraints={
            "activation": _FP4_STORAGE_DTYPES | _HALF_ACT_DTYPES,
            "weight": _FP4_STORAGE_DTYPES,
            "scale": _E8M0_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "mxfp4_w4a16": QuantFormatSpec(
        name="mxfp4_w4a16",
        aliases=(),
        element_logical_dtype="fp4_e2m1",
        storage_dtype="uint8",
        activation_dtype="bfloat16",
        bit_width=4,
        mantissa_bits=1,
        exponent_bits=2,
        packing_factor=2,
        packed_axis="k",
        scale_dtype="float8_e8m0fnu",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 32),
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=False,
        saturation_max=6.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": _FP4_STORAGE_DTYPES,
            "scale": _E8M0_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "int8_w8a8_block": QuantFormatSpec(
        name="int8_w8a8_block",
        aliases=("int8_block", "block_int8"),
        element_logical_dtype="int8",
        storage_dtype="int8",
        activation_dtype="int8",
        bit_width=8,
        mantissa_bits=6,
        exponent_bits=0,
        packing_factor=1,
        packed_axis="none",
        scale_dtype="float32",
        global_scale_dtype=None,
        scale_layout="block_2d",
        group_size=(128, 128),
        is_signed=True,
        is_floating=False,
        has_zero_point=False,
        dynamic_activation_quant=True,
        saturation_max=127.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": frozenset({"int8", "bfloat16", "float16"}),
            "weight": frozenset({"int8"}),
            "scale": _FLOAT_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "w8a16_fp8": QuantFormatSpec(
        name="w8a16_fp8",
        aliases=("fp8_w8a16",),
        element_logical_dtype="float8_e4m3fn",
        storage_dtype="float8_e4m3fn",
        activation_dtype="bfloat16",
        bit_width=8,
        mantissa_bits=3,
        exponent_bits=4,
        packing_factor=1,
        packed_axis="none",
        scale_dtype="float32",
        global_scale_dtype=None,
        scale_layout="per_channel",
        group_size=(1, -1),
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=False,
        saturation_max=448.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": frozenset({"float8_e4m3fn", "float8_e4m3fnuz"}),
            "scale": _FLOAT_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "w8a16_int8_per_channel": QuantFormatSpec(
        name="w8a16_int8_per_channel",
        aliases=("w8a16_int8",),
        element_logical_dtype="int8",
        storage_dtype="int8",
        activation_dtype="bfloat16",
        bit_width=8,
        mantissa_bits=7,
        exponent_bits=0,
        packing_factor=1,
        packed_axis="none",
        scale_dtype="float32",
        global_scale_dtype=None,
        scale_layout="per_channel",
        group_size=(1, -1),
        is_signed=True,
        is_floating=False,
        has_zero_point=False,
        dynamic_activation_quant=False,
        saturation_max=127.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": frozenset({"int8"}),
            "scale": _FLOAT_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "w8a16_uint8_wna16_sym": QuantFormatSpec(
        name="w8a16_uint8_wna16_sym",
        aliases=(),
        element_logical_dtype="uint8",
        storage_dtype="uint8",
        activation_dtype="float16",
        bit_width=8,
        mantissa_bits=8,
        exponent_bits=0,
        packing_factor=1,
        packed_axis="none",
        scale_dtype="float16",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 128),
        is_signed=False,
        is_floating=False,
        has_zero_point=False,
        dynamic_activation_quant=False,
        saturation_max=255.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": frozenset({"uint8"}),
            "scale": _FLOAT_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "w8a16_uint8_wna16_asym": QuantFormatSpec(
        name="w8a16_uint8_wna16_asym",
        aliases=(),
        element_logical_dtype="uint8",
        storage_dtype="uint8",
        activation_dtype="float16",
        bit_width=8,
        mantissa_bits=8,
        exponent_bits=0,
        packing_factor=1,
        packed_axis="none",
        scale_dtype="float16",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 128),
        is_signed=False,
        is_floating=False,
        has_zero_point=True,
        dynamic_activation_quant=False,
        saturation_max=255.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": frozenset({"uint8"}),
            "scale": _FLOAT_SCALE_DTYPES,
            "zero_point": frozenset({"uint8", "int32"}),
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "w8a16_int8_marlin": QuantFormatSpec(
        name="w8a16_int8_marlin",
        aliases=(),
        element_logical_dtype="uint8",
        storage_dtype="int32",
        activation_dtype="float16",
        bit_width=8,
        mantissa_bits=8,
        exponent_bits=0,
        packing_factor=4,
        packed_axis="k",
        scale_dtype="float16",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 128),
        is_signed=False,
        is_floating=False,
        has_zero_point=False,
        dynamic_activation_quant=False,
        saturation_max=255.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": frozenset({"int32"}),
            "scale": _FLOAT_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "w8a16_fp8_marlin": QuantFormatSpec(
        name="w8a16_fp8_marlin",
        aliases=(),
        element_logical_dtype="float8_e4m3fn",
        storage_dtype="int32",
        activation_dtype="bfloat16",
        bit_width=8,
        mantissa_bits=3,
        exponent_bits=4,
        packing_factor=4,
        packed_axis="k",
        scale_dtype="bfloat16",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 128),
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=False,
        saturation_max=448.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": frozenset({"int32"}),
            "scale": _HALF_ACT_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "w8a16_mxfp8_marlin": QuantFormatSpec(
        name="w8a16_mxfp8_marlin",
        aliases=(),
        element_logical_dtype="float8_e4m3fn",
        storage_dtype="int32",
        activation_dtype="bfloat16",
        bit_width=8,
        mantissa_bits=3,
        exponent_bits=4,
        packing_factor=4,
        packed_axis="k",
        scale_dtype="uint8",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 32),
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=False,
        saturation_max=448.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": frozenset({"int32"}),
            "scale": _E8M0_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "w4a16_uint8_wna16_sym": QuantFormatSpec(
        name="w4a16_uint8_wna16_sym",
        aliases=(),
        element_logical_dtype="uint4",
        storage_dtype="uint8",
        activation_dtype="float16",
        bit_width=4,
        mantissa_bits=3,
        exponent_bits=0,
        packing_factor=2,
        packed_axis="k",
        scale_dtype="float16",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 128),
        is_signed=False,
        is_floating=False,
        has_zero_point=False,
        dynamic_activation_quant=False,
        saturation_max=15.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": frozenset({"uint8"}),
            "scale": _FLOAT_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "w4a16_uint8_wna16_asym": QuantFormatSpec(
        name="w4a16_uint8_wna16_asym",
        aliases=(),
        element_logical_dtype="uint4",
        storage_dtype="uint8",
        activation_dtype="float16",
        bit_width=4,
        mantissa_bits=3,
        exponent_bits=0,
        packing_factor=2,
        packed_axis="k",
        scale_dtype="float16",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 128),
        is_signed=False,
        is_floating=False,
        has_zero_point=True,
        dynamic_activation_quant=False,
        saturation_max=15.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": frozenset({"uint8"}),
            "scale": _FLOAT_SCALE_DTYPES,
            "zero_point": frozenset({"uint8", "int32"}),
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "w4a16_marlin_asym_int32": QuantFormatSpec(
        name="w4a16_marlin_asym_int32",
        aliases=(),
        element_logical_dtype="uint4",
        storage_dtype="int32",
        activation_dtype="float16",
        bit_width=4,
        mantissa_bits=3,
        exponent_bits=0,
        packing_factor=8,
        packed_axis="k",
        scale_dtype="float16",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 128),
        is_signed=False,
        is_floating=False,
        has_zero_point=True,
        dynamic_activation_quant=False,
        saturation_max=15.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": frozenset({"int32"}),
            "scale": _FLOAT_SCALE_DTYPES,
            "zero_point": frozenset({"int32", "uint8"}),
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "nvfp4_w4a16_marlin": QuantFormatSpec(
        name="nvfp4_w4a16_marlin",
        aliases=(),
        element_logical_dtype="fp4_e2m1",
        storage_dtype="int32",
        activation_dtype="bfloat16",
        bit_width=4,
        mantissa_bits=1,
        exponent_bits=2,
        packing_factor=8,
        packed_axis="k",
        scale_dtype="float8_e4m3fn",
        global_scale_dtype="bfloat16",
        scale_layout="group_1d",
        group_size=(1, 16),
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=False,
        saturation_max=6.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": frozenset({"int32"}),
            "scale": frozenset({"float8_e4m3fn"}),
            "global_scale": _FLOAT_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "mxfp4_w4a16_marlin": QuantFormatSpec(
        name="mxfp4_w4a16_marlin",
        aliases=(),
        element_logical_dtype="fp4_e2m1",
        storage_dtype="int32",
        activation_dtype="bfloat16",
        bit_width=4,
        mantissa_bits=1,
        exponent_bits=2,
        packing_factor=8,
        packed_axis="k",
        scale_dtype="uint8",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 32),
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=False,
        saturation_max=6.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": _HALF_ACT_DTYPES,
            "weight": frozenset({"int32"}),
            "scale": _E8M0_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "w4a8_fp8_sglang_int8": QuantFormatSpec(
        name="w4a8_fp8_sglang_int8",
        aliases=(),
        element_logical_dtype="int4",
        storage_dtype="int8",
        activation_dtype="float8_e4m3fn",
        bit_width=4,
        mantissa_bits=3,
        exponent_bits=0,
        packing_factor=2,
        packed_axis="k",
        scale_dtype="bfloat16",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 128),
        is_signed=True,
        is_floating=False,
        has_zero_point=False,
        dynamic_activation_quant=True,
        saturation_max=7.0,
        arch_support_predicate_id="ocp_fp8_arch",
        arch_support_predicate=pred_ocp_fp8_arch,
        tensor_role_constraints={
            "activation": frozenset({"float8_e4m3fn", "bfloat16", "float16"}),
            "weight": frozenset({"int8"}),
            "scale": _FLOAT_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "w4a8_mxfp4_fp8": QuantFormatSpec(
        name="w4a8_mxfp4_fp8",
        aliases=(),
        element_logical_dtype="fp4_e2m1",
        storage_dtype="uint8",
        activation_dtype="float8_e4m3fn",
        bit_width=4,
        mantissa_bits=1,
        exponent_bits=2,
        packing_factor=2,
        packed_axis="k",
        scale_dtype="uint8",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 32),
        is_signed=True,
        is_floating=True,
        has_zero_point=False,
        dynamic_activation_quant=True,
        saturation_max=6.0,
        arch_support_predicate_id="ocp_fp8_arch",
        arch_support_predicate=pred_ocp_fp8_arch,
        tensor_role_constraints={
            "activation": frozenset({"float8_e4m3fn", "bfloat16", "float16"}),
            "weight": _FP4_STORAGE_DTYPES,
            "scale": _E8M0_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
    "w4a8_int8_rdna3_sym": QuantFormatSpec(
        name="w4a8_int8_rdna3_sym",
        aliases=(),
        element_logical_dtype="uint4",
        storage_dtype="uint8",
        activation_dtype="int8",
        bit_width=4,
        mantissa_bits=3,
        exponent_bits=0,
        packing_factor=2,
        packed_axis="k",
        scale_dtype="float16",
        global_scale_dtype=None,
        scale_layout="group_1d",
        group_size=(1, 128),
        is_signed=False,
        is_floating=False,
        has_zero_point=False,
        dynamic_activation_quant=True,
        saturation_max=15.0,
        arch_support_predicate_id="all_gpu",
        arch_support_predicate=pred_all_gpu,
        tensor_role_constraints={
            "activation": frozenset({"int8", "bfloat16", "float16"}),
            "weight": frozenset({"uint8"}),
            "scale": _FLOAT_SCALE_DTYPES,
            "output": _HALF_ACT_DTYPES | frozenset({"float32"}),
        },
    ),
}

_QUANT_FORMAT_ALIAS_MAP: dict[str, str] = {}
for _q_name, _q_spec in QUANT_FORMAT_REGISTRY.items():
    _QUANT_FORMAT_ALIAS_MAP[_q_name] = _q_name
    for _q_alias in _q_spec.aliases:
        _QUANT_FORMAT_ALIAS_MAP[_q_alias] = _q_name

_SWIZZLED_QUANT_FORMAT_ALIASES: Mapping[str, tuple[str, ScaleLayoutKind]] = {
    "nvfp4_w4a4_swizzled_128x4": ("nvfp4_w4a4", "nvfp4_swizzled_128x4"),
    "nvfp4_swizzled_128x4": ("nvfp4_w4a4", "nvfp4_swizzled_128x4"),
    "nvfp4_w4a16_swizzled_128x4": ("nvfp4_w4a16", "nvfp4_swizzled_128x4"),
}


@dataclass(frozen=True)
class DirectEngineAnchorBounds:
    """Direct pairwise ``Y_cand`` vs ``Y_engine_native`` tolerance envelope."""

    profile_id: str
    atol_rms: float
    rtol: float
    max_rel_l2: float
    min_cos: float
    min_matched_ratio: float

    def to_dict(self) -> dict[str, Any]:
        return {
            "profileId": self.profile_id,
            "atolRms": self.atol_rms,
            "rtol": self.rtol,
            "maxRelL2": self.max_rel_l2,
            "minCos": self.min_cos,
            "minMatchedRatio": self.min_matched_ratio,
        }


ENGINE_ANCHOR_EXACT_FP32 = DirectEngineAnchorBounds(
    profile_id="exact_fp32",
    atol_rms=1e-4,
    rtol=1e-4,
    max_rel_l2=1e-3,
    min_cos=0.99999,
    min_matched_ratio=0.999,
)
ENGINE_ANCHOR_STANDARD_FP16 = DirectEngineAnchorBounds(
    profile_id="standard_fp16",
    atol_rms=2e-3,
    rtol=3e-3,
    max_rel_l2=0.01,
    min_cos=0.9997,
    min_matched_ratio=0.99,
)
ENGINE_ANCHOR_STANDARD_BF16 = DirectEngineAnchorBounds(
    profile_id="standard_bf16",
    atol_rms=3e-3,
    rtol=5e-3,
    max_rel_l2=0.015,
    min_cos=0.9995,
    min_matched_ratio=0.99,
)
ENGINE_ANCHOR_QUANT_8BIT_WEIGHT_ONLY = DirectEngineAnchorBounds(
    profile_id="quant_8bit_weight_only",
    atol_rms=0.008,
    rtol=0.01,
    max_rel_l2=0.015,
    min_cos=0.9993,
    min_matched_ratio=0.985,
)
ENGINE_ANCHOR_QUANT_8BIT_FP8 = DirectEngineAnchorBounds(
    profile_id="quant_8bit_fp8",
    atol_rms=2e-2,
    rtol=2e-2,
    max_rel_l2=0.025,
    min_cos=0.999,
    min_matched_ratio=0.98,
)
ENGINE_ANCHOR_QUANT_6BIT = DirectEngineAnchorBounds(
    profile_id="quant_6bit",
    atol_rms=3e-2,
    rtol=3e-2,
    max_rel_l2=0.035,
    min_cos=0.9985,
    min_matched_ratio=0.96,
)
ENGINE_ANCHOR_QUANT_4BIT_WEIGHT_ONLY = DirectEngineAnchorBounds(
    profile_id="quant_4bit_weight_only",
    atol_rms=1.5e-2,
    rtol=1.5e-2,
    max_rel_l2=0.02,
    min_cos=0.999,
    min_matched_ratio=0.98,
)
ENGINE_ANCHOR_QUANT_4BIT_W4A8 = DirectEngineAnchorBounds(
    profile_id="quant_4bit_w4a8",
    atol_rms=0.02,
    rtol=0.025,
    max_rel_l2=0.03,
    min_cos=0.999,
    min_matched_ratio=0.97,
)
ENGINE_ANCHOR_QUANT_4BIT_NVFP4 = DirectEngineAnchorBounds(
    profile_id="quant_4bit_nvfp4",
    atol_rms=3e-2,
    rtol=4e-2,
    max_rel_l2=0.04,
    min_cos=0.998,
    min_matched_ratio=0.95,
)
ENGINE_ANCHOR_QUANT_4BIT_MXFP4 = DirectEngineAnchorBounds(
    profile_id="quant_4bit_mxfp4",
    atol_rms=4e-2,
    rtol=5e-2,
    max_rel_l2=0.05,
    min_cos=0.997,
    min_matched_ratio=0.95,
)

DIRECT_ENGINE_ANCHOR_BOUNDS_REGISTRY: dict[str, DirectEngineAnchorBounds] = {
    b.profile_id: b
    for b in (
        ENGINE_ANCHOR_EXACT_FP32,
        ENGINE_ANCHOR_STANDARD_FP16,
        ENGINE_ANCHOR_STANDARD_BF16,
        ENGINE_ANCHOR_QUANT_8BIT_WEIGHT_ONLY,
        ENGINE_ANCHOR_QUANT_8BIT_FP8,
        ENGINE_ANCHOR_QUANT_6BIT,
        ENGINE_ANCHOR_QUANT_4BIT_WEIGHT_ONLY,
        ENGINE_ANCHOR_QUANT_4BIT_W4A8,
        ENGINE_ANCHOR_QUANT_4BIT_NVFP4,
        ENGINE_ANCHOR_QUANT_4BIT_MXFP4,
    )
}


TIER_EXACT_FP32 = QuantPrecisionTier(
    tier_id="exact_fp32",
    min_mantissa_bits=23,
    max_mantissa_bits=64,
    base_atol=1e-4,
    rtol=1e-4,
    max_rel_l2=0.03,
    min_cos=None,
    min_matched_ratio=1.00,
    requires_dual_reference=False,
)
TIER_STANDARD_HALF = QuantPrecisionTier(
    tier_id="standard_half",
    min_mantissa_bits=7,
    max_mantissa_bits=10,
    base_atol=1e-2,
    rtol=1e-2,
    max_rel_l2=0.08,
    min_cos=None,
    min_matched_ratio=1.00,
    requires_dual_reference=False,
)
TIER_QUANT_8BIT_WEIGHT_ONLY = QuantPrecisionTier(
    tier_id="quant_8bit_weight_only",
    min_mantissa_bits=7,
    max_mantissa_bits=8,
    base_atol=0.025,
    rtol=0.025,
    max_rel_l2=0.03,
    min_cos=0.999,
    min_matched_ratio=0.99,
    requires_dual_reference=False,
)
TIER_QUANT_8BIT_OUTPUT = QuantPrecisionTier(
    tier_id="quant_8bit_output",
    min_mantissa_bits=3,
    max_mantissa_bits=3,
    base_atol=2e-2,
    rtol=2e-2,
    max_rel_l2=0.10,
    min_cos=0.998,
    min_matched_ratio=0.99,
    requires_dual_reference=False,
)
TIER_QUANT_8BIT = QuantPrecisionTier(
    tier_id="quant_8bit",
    min_mantissa_bits=3,
    max_mantissa_bits=6,
    base_atol=0.10,
    rtol=0.08,
    max_rel_l2=0.10,
    min_cos=0.995,
    min_matched_ratio=0.95,
    requires_dual_reference=False,
)
TIER_QUANT_MID_LOW_BIT = QuantPrecisionTier(
    tier_id="quant_mid_low_bit",
    min_mantissa_bits=2,
    max_mantissa_bits=2,
    base_atol=0.18,
    rtol=0.16,
    max_rel_l2=0.18,
    min_cos=0.984,
    min_matched_ratio=0.92,
    requires_dual_reference=False,
)
TIER_QUANT_4BIT_WEIGHT_ONLY = QuantPrecisionTier(
    tier_id="quant_4bit_weight_only",
    min_mantissa_bits=1,
    max_mantissa_bits=3,
    base_atol=0.05,
    rtol=0.05,
    max_rel_l2=0.05,
    min_cos=0.998,
    min_matched_ratio=0.98,
    requires_dual_reference=False,
)
TIER_QUANT_4BIT_W4A8 = QuantPrecisionTier(
    tier_id="quant_4bit_w4a8",
    min_mantissa_bits=3,
    max_mantissa_bits=4,
    base_atol=0.10,
    rtol=0.10,
    max_rel_l2=0.10,
    min_cos=0.994,
    min_matched_ratio=0.94,
    requires_dual_reference=True,
)
TIER_QUANT_4BIT_NVFP4 = QuantPrecisionTier(
    tier_id="quant_4bit_nvfp4",
    min_mantissa_bits=1,
    max_mantissa_bits=1,
    base_atol=0.20,
    rtol=0.16,
    max_rel_l2=0.18,
    min_cos=0.984,
    min_matched_ratio=0.90,
    requires_dual_reference=True,
)
TIER_QUANT_4BIT_MXFP4 = QuantPrecisionTier(
    tier_id="quant_4bit_mxfp4",
    min_mantissa_bits=1,
    max_mantissa_bits=1,
    base_atol=0.25,
    rtol=0.20,
    max_rel_l2=0.22,
    min_cos=0.976,
    min_matched_ratio=0.90,
    requires_dual_reference=True,
)

PRECISION_TIER_REGISTRY: dict[str, QuantPrecisionTier] = {
    t.tier_id: t
    for t in (
        TIER_EXACT_FP32,
        TIER_STANDARD_HALF,
        TIER_QUANT_8BIT_WEIGHT_ONLY,
        TIER_QUANT_8BIT_OUTPUT,
        TIER_QUANT_8BIT,
        TIER_QUANT_MID_LOW_BIT,
        TIER_QUANT_4BIT_WEIGHT_ONLY,
        TIER_QUANT_4BIT_W4A8,
        TIER_QUANT_4BIT_NVFP4,
        TIER_QUANT_4BIT_MXFP4,
    )
}


def canonical_dtype_name(raw_dtype: Any) -> str:
    """Normalize any PyTorch/DLPack/short dtype string to its canonical registry name."""
    if raw_dtype is None:
        return ""
    text = str(raw_dtype).strip().lower()
    if text.startswith("torch."):
        text = text[6:]
    elif text.startswith("c10::"):
        text = text[5:]
    if text in _DTYPE_ALIAS_MAP:
        return _DTYPE_ALIAS_MAP[text]
    if text in _EXTRA_CANONICAL_DTYPES:
        return _EXTRA_CANONICAL_DTYPES[text][0]
    return text


def get_dtype_profile(raw_dtype: Any) -> DtypeProfile | None:
    """Look up a declarative ``DtypeProfile`` by canonical name or alias."""
    canon = canonical_dtype_name(raw_dtype)
    return DTYPE_PROFILE_REGISTRY.get(canon)


def require_dtype_profile(raw_dtype: Any) -> DtypeProfile:
    """Return ``DtypeProfile`` for ``raw_dtype`` or raise ``ValueError``."""
    prof = get_dtype_profile(raw_dtype)
    if prof is None:
        raise ValueError(f"PARITY_UNSUPPORTED_DTYPE: unknown dtype {raw_dtype!r}")
    return prof


def _unswizzled_base_scale_layout(spec: QuantFormatSpec | None) -> ScaleLayoutKind:
    if spec is None:
        return "group_1d"
    base = QUANT_FORMAT_REGISTRY.get(spec.name)
    return base.scale_layout if base is not None else "group_1d"


def _apply_scale_layout_override(
    spec: QuantFormatSpec,
    scale_layout: ScaleLayoutKind | str | None,
) -> QuantFormatSpec:
    if scale_layout is None:
        return spec
    norm = str(scale_layout).strip().lower()
    if norm == "row_major":
        norm = _unswizzled_base_scale_layout(spec)
    if norm not in ALLOWED_SCALE_LAYOUTS:
        raise ValueError(f"UNKNOWN_SCALE_LAYOUT: unsupported scale_layout {scale_layout!r}")
    if norm == "nvfp4_swizzled_128x4" and not spec.name.startswith("nvfp4"):
        raise ValueError(
            f"INCOMPATIBLE_SCALE_LAYOUT: scale_layout='nvfp4_swizzled_128x4' "
            f"is incompatible with quant_format={spec.name!r}"
        )
    if norm == spec.scale_layout:
        return spec
    return replace(spec, scale_layout=norm)  # type: ignore[arg-type]


def get_quant_format_spec(
    raw_format: Any,
    *,
    scale_layout: ScaleLayoutKind | str | None = None,
) -> QuantFormatSpec | None:
    """Look up a declarative ``QuantFormatSpec`` by canonical name or alias."""
    if raw_format is None:
        return None
    text = str(raw_format).strip().lower()
    inferred_layout: ScaleLayoutKind | None = None
    if text in _SWIZZLED_QUANT_FORMAT_ALIASES:
        base_name, inferred_layout = _SWIZZLED_QUANT_FORMAT_ALIASES[text]
        spec = QUANT_FORMAT_REGISTRY.get(base_name)
    else:
        canon = _QUANT_FORMAT_ALIAS_MAP.get(text, text)
        spec = QUANT_FORMAT_REGISTRY.get(canon)
    if spec is None:
        return None
    eff_layout = scale_layout if scale_layout is not None else inferred_layout
    return _apply_scale_layout_override(spec, eff_layout)


def require_quant_format_spec(
    raw_format: Any,
    *,
    scale_layout: ScaleLayoutKind | str | None = None,
) -> QuantFormatSpec:
    """Return ``QuantFormatSpec`` for ``raw_format`` or raise ``ValueError``."""
    spec = get_quant_format_spec(raw_format, scale_layout=scale_layout)
    if spec is None:
        raise ValueError(f"UNKNOWN_QUANT_FORMAT: unsupported quant_format {raw_format!r}")
    return spec


def get_precision_tier(tier_id: str) -> QuantPrecisionTier:
    norm = str(tier_id).strip().lower()
    tier = PRECISION_TIER_REGISTRY.get(norm)
    if tier is None:
        raise ValueError(f"UNKNOWN_PRECISION_TIER: unsupported precision tier {tier_id!r}")
    return tier


def roles_allowed_dtypes(role: TensorRole, *, include_aliases: bool = True) -> tuple[str, ...]:
    """Return all canonical (and optional alias) dtype names legal for ``role``."""
    out: list[str] = []
    for prof in DTYPE_PROFILE_REGISTRY.values():
        if role in prof.tensor_role_constraints:
            out.append(prof.name)
            if include_aliases:
                for al in prof.aliases:
                    if al not in out:
                        out.append(al)
    return tuple(out)


def dtype_storage_bytes(raw_dtype: Any, default: int = 2) -> int:
    """Return physical storage bytes per tensor element from ``DTYPE_PROFILE_REGISTRY``."""
    canon = canonical_dtype_name(raw_dtype)
    prof = DTYPE_PROFILE_REGISTRY.get(canon)
    if prof is not None:
        return prof.storage_bytes
    if canon in _EXTRA_CANONICAL_DTYPES:
        return _EXTRA_CANONICAL_DTYPES[canon][1]
    for _alias, (extra_name, extra_bytes) in _EXTRA_CANONICAL_DTYPES.items():
        if canon == extra_name:
            return extra_bytes
    return int(default)


def dtype_saturation_max(raw_dtype: Any, arch: str | None = None) -> float:
    """Return finite saturation ceiling from ``DtypeProfile`` (arch-aware when omitted/generic)."""
    prof = get_dtype_profile(raw_dtype)
    if prof is not None:
        if prof.saturation_max is not None:
            return float(prof.saturation_max)
        if not prof.is_floating:
            return float(
                (2 ** (prof.bit_width - 1) - 1) if prof.is_signed else (2**prof.bit_width - 1)
            )
    if arch and is_cdna3_fnuz_arch(arch):
        return 240.0
    if not raw_dtype or is_fp8_family_dtype(raw_dtype) or (arch and pred_all_gpu("", arch)):
        return 448.0
    raise ValueError(f"PARITY_UNSUPPORTED_DTYPE: no saturation ceiling for {raw_dtype!r}")


def default_fp8_dtype_for_arch(arch: str | None) -> str:
    """Return canonical FP8 E4M3 dtype string for ``arch``."""
    return "float8_e4m3fnuz" if is_cdna3_fnuz_arch(arch) else "float8_e4m3fn"


def arch_supports_ocp_or_fnuz_fp8(manufacturer: str | None, arch: str | None) -> bool:
    """Return True iff ``(manufacturer, arch)`` is a valid GPU arch supporting FP8."""
    return pred_all_gpu(manufacturer or "", arch or "")


def is_low_bit_float_dtype(raw_dtype: Any) -> bool:
    """Return True iff ``raw_dtype`` is a sub-16-bit floating-point storage/compute dtype."""
    prof = get_dtype_profile(raw_dtype)
    return prof is not None and prof.is_floating and prof.bit_width <= 8


def is_fp8_family_dtype(raw_dtype: Any) -> bool:
    """Return True iff ``raw_dtype`` is an 8-bit IEEE/FNUZ floating-point dtype (excluding E8M0)."""
    prof = get_dtype_profile(raw_dtype)
    return prof is not None and prof.is_floating and prof.bit_width == 8 and prof.is_signed


def is_discrete_dtype(raw_dtype: Any) -> bool:
    """Return True iff ``raw_dtype`` is an integer or boolean dtype."""
    prof = get_dtype_profile(raw_dtype)
    if prof is not None:
        return not prof.is_floating
    return canonical_dtype_name(raw_dtype) in ("int16", "uint16", "uint32", "uint64")


def is_quantized_dtype_or_format(raw_val: Any) -> bool:
    """Return True iff ``raw_val`` denotes a <=8-bit floating dtype or quantized format."""
    if raw_val is None:
        return False
    qspec = get_quant_format_spec(raw_val)
    if qspec is not None:
        return qspec.bit_width <= 8
    prof = get_dtype_profile(raw_val)
    if prof is not None:
        return (prof.is_floating and prof.bit_width <= 8) or prof.name == "int8"
    return False


def legal_dtypes_for_arch(
    arch: str | None,
    *,
    manufacturer: str | None = None,
    category: Literal["fp8", "all"] = "fp8",
    allow_software_dequant: bool = True,
) -> frozenset[str]:
    """Return legal canonical dtype names for ``(manufacturer, arch)``."""
    manu, canon_arch = _resolve_manu_and_arch(manufacturer, arch)
    if not pred_all_gpu(manu, canon_arch):
        return frozenset()
    out: set[str] = set()
    for prof in DTYPE_PROFILE_REGISTRY.values():
        if category == "fp8" and not (prof.is_floating and prof.bit_width == 8 and prof.is_signed):
            continue
        if prof.arch_support_predicate_id == "ocp_fp8_arch" and not allow_software_dequant:
            if not pred_ocp_fp8_hardware_arch(manu, canon_arch):
                continue
        elif not prof.arch_support_predicate(manu, canon_arch):
            continue
        out.add(prof.name)
    return frozenset(out)


def validate_dtype_arch_legality(
    raw_dtype: Any,
    arch: str | None,
    *,
    manufacturer: str | None = None,
    allow_software_dequant: bool = True,
    require_fp8: bool = False,
) -> str:
    """Validate that ``raw_dtype`` is legal on ``(manufacturer, arch)``; fail closed otherwise."""
    prof = get_dtype_profile(raw_dtype)
    if prof is None:
        raise ValueError(f"PARITY_UNSUPPORTED_DTYPE: unsupported dtype {raw_dtype!r}")
    if require_fp8 and not (prof.is_floating and prof.bit_width == 8 and prof.is_signed):
        raise ValueError(f"FP8_DTYPE_REQUIRED: expected 8-bit floating dtype, got {raw_dtype!r}")
    if not arch and not manufacturer:
        return prof.name
    manu, canon_arch = _resolve_manu_and_arch(manufacturer, arch)
    if not pred_all_gpu(manu, canon_arch):
        raise ValueError(
            f"FP8_ARCH_UNSUPPORTED: arch {arch!r} (manufacturer={manufacturer!r}) is not a supported GPU target"
        )
    if prof.arch_support_predicate_id == "ocp_fp8_arch" and not allow_software_dequant:
        ok = pred_ocp_fp8_hardware_arch(manu, canon_arch)
    else:
        ok = prof.arch_support_predicate(manu, canon_arch)
    if not ok:
        legal = sorted(
            legal_dtypes_for_arch(
                canon_arch,
                manufacturer=manu,
                category="fp8" if (prof.is_floating and prof.bit_width == 8) else "all",
                allow_software_dequant=allow_software_dequant,
            )
        )
        raise ValueError(
            f"FP8_ARCH_MISMATCH: {prof.name!r} is illegal on {canon_arch!r}; legal={legal}"
        )
    return prof.name


def quantize_scalar_to_profile(value: float, raw_dtype: Any) -> float:
    """Simulate scalar quantization (saturation, negative-zero, RNE) from ``DtypeProfile``."""
    prof = require_dtype_profile(raw_dtype)
    if math.isnan(value):
        return float("nan")
    max_val = prof.saturation_max
    if max_val is not None:
        if value > max_val:
            clamped = max_val
        elif not prof.is_signed and value < 0.0:
            clamped = 0.0
        elif prof.is_signed and value < -max_val:
            clamped = -max_val
        else:
            clamped = float(value)
    else:
        clamped = 0.0 if (not prof.is_signed and value < 0.0) else float(value)

    if clamped == 0.0:
        if prof.is_floating and prof.mantissa_bits == 0:
            # E8M0 has no zero representation: byte 0x00 decodes to min_subnormal_ulp (2**-127).
            return prof.min_subnormal_ulp
        return clamped if prof.has_negative_zero else 0.0

    # 4-bit E2M1 lattice with exact IEEE RNE midpoint ties (0.25->0.0, 2.5->2.0, 5.0->4.0)
    if prof.name == "float4_e2m1fn_x2":
        sign = -1.0 if clamped < 0.0 else 1.0
        mag = abs(clamped)
        best_idx = 0
        best_dist = float("inf")
        for idx, cand in enumerate(_E2M1_POSITIVE_MAGS):
            dist = abs(mag - cand)
            if dist < best_dist - 1e-15:
                best_dist = dist
                best_idx = idx
            elif abs(dist - best_dist) <= 1e-15:
                # Tie -> even index in E2M1 table (0.0, 1.0, 2.0, 4.0 have LSB=0)
                if idx % 2 == 0:
                    best_idx = idx
        return math.copysign(_E2M1_POSITIVE_MAGS[best_idx], sign)

    if not prof.is_floating:
        return float(round(clamped))

    mant_bits = prof.mantissa_bits
    if mant_bits >= 23:
        return clamped
    if mant_bits == 0:
        # Pure exponent-only power-of-two lattice (e.g. float8_e8m0fnu):
        # clamp to [min_subnormal_ulp, saturation_max] and round in log2 space
        # so exact powers of two never collapse to 0.0.
        if clamped < prof.min_subnormal_ulp:
            return prof.min_subnormal_ulp
        exp_rounded = round(math.log2(clamped))
        res = math.ldexp(1.0, exp_rounded)
        if max_val is not None and res > max_val:
            return max_val
        if res < prof.min_subnormal_ulp:
            return prof.min_subnormal_ulp
        return res
    m, exp = math.frexp(clamped)
    step = 2.0 ** (-mant_bits)
    q_m = round(m / step) * step
    res = math.ldexp(q_m, exp)
    if max_val is not None and abs(res) > max_val:
        res = math.copysign(max_val, res)
    if res == 0.0 and not prof.has_negative_zero:
        return 0.0
    return res


def unpack_e2m1_byte(byte_val: int) -> tuple[float, float]:
    """Decode one packed ``uint8`` byte into ``(low_nibble_f64, high_nibble_f64)``."""
    b = int(byte_val) & 0xFF
    return _E2M1_NIBBLE_LUT[b & 0x0F], _E2M1_NIBBLE_LUT[(b >> 4) & 0x0F]


def decode_e8m0_byte(u8: int) -> float:
    """Decode one OCP MX E8M0 scale byte: ``0xFF -> NaN``, ``0x00 -> 2^-127``, ``u8 -> 2^(u8-127)``."""
    b = int(u8) & 0xFF
    if b == 0xFF:
        return float("nan")
    return math.ldexp(1.0, b - 127)


def encode_e8m0_scale(
    amax: float,
    *,
    max_representable: float = 6.0,
    rounding: Literal["ceil", "rne"] = "ceil",
) -> int:
    """Encode a block ``amax`` into an OCP MX E8M0 byte using ``ceil`` or ``rne`` exponent rounding."""
    if rounding not in ("ceil", "rne"):
        raise ValueError(f"E8M0_INVALID_ROUNDING: expected 'ceil' or 'rne', got {rounding!r}")
    val = float(amax)
    denom = float(max_representable)
    if not math.isfinite(denom) or denom <= 0.0:
        raise ValueError(
            f"E8M0_INVALID_MAX_REPRESENTABLE: expected finite positive max_representable, "
            f"got {max_representable!r}"
        )
    if math.isnan(val) or math.isinf(val):
        return 0xFF
    if val <= 0.0:
        return 0x00
    ratio = val / denom
    if ratio <= math.ldexp(1.0, -127):
        return 0x00
    log2_ratio = math.log2(ratio)
    exp = math.ceil(log2_ratio) if rounding == "ceil" else round(log2_ratio)
    biased = exp + 127
    if biased < 0:
        return 0x00
    if biased > 254:
        return 254
    return int(biased)


def _field_get(obj: Any, *keys: str, default: Any = None) -> Any:
    for k in keys:
        if isinstance(obj, Mapping) and k in obj and obj[k] is not None:
            return obj[k]
        if not isinstance(obj, Mapping):
            val = getattr(obj, k, None)
            if val is not None:
                return val
    return default


def resolve_tensor_role_and_quant_spec(
    inputs: Sequence[Mapping[str, Any] | Any] = (),
    *,
    capture_unit: Mapping[str, Any] | Any | None = None,
    launch_table: Mapping[str, Any] | Any | None = None,
) -> tuple[dict[str, TensorRole], QuantFormatSpec | None]:
    """3-tier metadata-driven disambiguation of packed quant weights vs discrete index tensors."""
    roles: dict[str, TensorRole] = {}
    qspec: QuantFormatSpec | None = None

    cu_inputs: Sequence[Any] = ()
    if capture_unit is not None:
        raw_cu_in = _field_get(capture_unit, "inputs")
        if isinstance(raw_cu_in, Sequence) and not isinstance(raw_cu_in, (str, bytes)):
            cu_inputs = raw_cu_in
        dspec = _field_get(capture_unit, "denseLinearSpec", "dense_linear_spec")
        raw_qf = _field_get(capture_unit, "quantFormat", "quant_format") or (
            _field_get(dspec, "quantFormat", "quant_format") if dspec is not None else None
        )
        if not raw_qf:
            lkk = str(_field_get(capture_unit, "localKernelKey", "local_kernel_key") or "")
            if lkk:
                for sc in _field_get(capture_unit, "scalars") or ():
                    sname = str(_field_get(sc, "name") or "").strip().lower()
                    if sname in ("quant_format", "quant_mode"):
                        raw_qf = _field_get(sc, "value")
                        break
        if raw_qf:
            qspec = get_quant_format_spec(raw_qf)

    lt_inputs: Sequence[Any] = ()
    if launch_table is not None:
        abi = _field_get(launch_table, "abiBinding", "abi_binding")
        raw_lt_in = _field_get(abi, "inputs") if abi is not None else None
        if isinstance(raw_lt_in, Sequence) and not isinstance(raw_lt_in, (str, bytes)):
            lt_inputs = raw_lt_in

    effective_specs: Sequence[Any] = cu_inputs or inputs or lt_inputs
    parsed_items: list[tuple[str, str, str | None, QuantFormatSpec | None]] = []

    for idx, item in enumerate(effective_specs):
        name = str(_field_get(item, "name") or f"input:{idx}").strip()
        raw_dt = _field_get(item, "dtype")
        dt = canonical_dtype_name(raw_dt)
        raw_role = _field_get(item, "role")
        norm_role = str(raw_role).strip().lower() if raw_role is not None else None
        item_qf = get_quant_format_spec(_field_get(item, "quantFormat", "quant_format"))
        if item_qf is not None and qspec is None:
            qspec = item_qf
        parsed_items.append((name, dt, norm_role, item_qf))

    # Tier 1: Explicit roles + Canonical Routing-Name Fence
    for name, dt, norm_role, item_qf in parsed_items:
        nlow = name.lower()
        canonical_role = normalize_tensor_role(norm_role)
        if canonical_role is not None:
            if item_qf is not None and canonical_role in item_qf.tensor_role_constraints:
                if dt and dt not in item_qf.tensor_role_constraints[canonical_role]:
                    raise ValueError(
                        f"CAPTURE_UNIT_QUANT_ROLE_DTYPE_MISMATCH: input {name!r} role={canonical_role!r} "
                        f"dtype={dt!r} is incompatible with quantFormat={item_qf.name!r}"
                    )
            roles[name] = canonical_role
            continue
        if nlow in CANONICAL_ROUTING_INDEX_NAMES:
            roles[name] = "routing_index"
            continue
        if nlow in ("global_scale", "weight_scale_2", "input_global_scale", "alpha"):
            roles[name] = "global_scale"
        elif nlow in ("qzeros", "zeros", "zero_point", "weight_zeros"):
            roles[name] = "zero_point"
        elif nlow == "bias":
            roles[name] = "bias"
        elif nlow in ("mask", "attn_mask") or dt == "bool":
            roles[name] = "mask"
        elif nlow.endswith(("_scale", "_scales", "_scale_inv")) or nlow in ("scales", "scale"):
            roles[name] = "scale"

    has_gemm_a_operand = any(
        n.lower() in ("a", "a_scale", "b_scale") for n, _, _, _ in parsed_items
    )
    # Classify bare "b" as bias unless inputs explicitly follow (a, b) GEMM naming
    for name, _dt, norm_role, _item_qf in parsed_items:
        if (
            name not in roles
            and norm_role is None
            and name.lower() == "b"
            and not has_gemm_a_operand
        ):
            roles[name] = "bias"

    # Validate unit-level quantFormat against explicit weight/activation roles when both exist
    if qspec is not None:
        for name, dt, _norm_role, _item_qf in parsed_items:
            r_assigned = roles.get(name)
            if (
                r_assigned in ("weight", "activation")
                and r_assigned in qspec.tensor_role_constraints
            ):
                if dt and dt not in qspec.tensor_role_constraints[r_assigned]:
                    raise ValueError(
                        f"CAPTURE_UNIT_QUANT_ROLE_DTYPE_MISMATCH: input {name!r} role={r_assigned!r} "
                        f"dtype={dt!r} is incompatible with quantFormat={qspec.name!r}"
                    )

    # Tier 2: Structural Scale-Pairing for Legacy V1/V2 Manifests
    scale_dtypes = [dt for name, dt, _, _ in parsed_items if roles.get(name) == "scale"]
    has_zero_point = any(roles.get(name) == "zero_point" for name, _, _, _ in parsed_items)
    has_global_scale = any(roles.get(name) == "global_scale" for name, _, _, _ in parsed_items)

    if qspec is None and scale_dtypes:
        act_dt_cand = next(
            (
                dt
                for name, dt, _, _ in parsed_items
                if roles.get(name) == "activation" or name.lower() in ("x", "a", "input")
            ),
            "",
        )
        w_dt_cand = next(
            (
                dt
                for name, dt, _, _ in parsed_items
                if roles.get(name) == "weight"
                or name.lower() in ("weight", "weights", "w", "w1", "w2", "qweight")
            ),
            "",
        )
        if not w_dt_cand and has_gemm_a_operand:
            w_dt_cand = next(
                (dt for name, dt, _, _ in parsed_items if name.lower() == "b"),
                "",
            )
        if w_dt_cand in _FP4_STORAGE_DTYPES:
            if any(sd == "float8_e4m3fn" for sd in scale_dtypes) or has_global_scale:
                qspec = QUANT_FORMAT_REGISTRY[
                    "nvfp4_w4a4" if act_dt_cand in _FP4_STORAGE_DTYPES else "nvfp4_w4a16"
                ]
            elif any(sd in _E8M0_SCALE_DTYPES for sd in scale_dtypes):
                qspec = QUANT_FORMAT_REGISTRY[
                    "mxfp4_w4a4" if act_dt_cand in _FP4_STORAGE_DTYPES else "mxfp4_w4a16"
                ]
        elif w_dt_cand == "int32" and any(sd in _FLOAT_SCALE_DTYPES for sd in scale_dtypes):
            qspec = QUANT_FORMAT_REGISTRY[
                "w4a16_awq_int32" if has_zero_point else "w4a16_marlin_int32"
            ]
        elif w_dt_cand == "int8" and any(sd in _FLOAT_SCALE_DTYPES for sd in scale_dtypes):
            qspec = QUANT_FORMAT_REGISTRY["int8_w8a8"]
        elif w_dt_cand == "float8_e4m3fn":
            if any(sd in _E8M0_SCALE_DTYPES for sd in scale_dtypes):
                qspec = QUANT_FORMAT_REGISTRY["mxfp8_e4m3"]
            else:
                qspec = QUANT_FORMAT_REGISTRY["fp8_per_tensor"]
        elif w_dt_cand == "float8_e4m3fnuz":
            qspec = QUANT_FORMAT_REGISTRY["fp8_fnuz_per_tensor"]
        elif w_dt_cand == "float8_e5m2":
            qspec = QUANT_FORMAT_REGISTRY["fp8_e5m2_per_tensor"]

    for name, dt, _norm_role, _item_qf in parsed_items:
        if name in roles:
            continue
        nlow = name.lower()
        if nlow in ("x", "a", "input", "hidden_states", "q", "k", "v"):
            roles[name] = "activation"
        elif nlow in ("weight", "weights", "w", "w1", "w2", "qweight") or (
            nlow == "b" and has_gemm_a_operand
        ):
            roles[name] = "weight"
        elif dt == "int64" or (dt == "int32" and qspec is None):
            roles[name] = "routing_index"
        else:
            roles[name] = "state"

    if qspec is not None and qspec.name.startswith("nvfp4"):
        for item in effective_specs:
            raw_sl = _field_get(item, "scaleLayout", "scale_layout")
            if isinstance(raw_sl, str) and raw_sl.strip().lower() == "nvfp4_swizzled_128x4":
                qspec = _apply_scale_layout_override(qspec, "nvfp4_swizzled_128x4")
                break

    return roles, qspec


def resolve_precision_tier(
    *,
    quant_format: str | None = None,
    input_dtypes: Sequence[str] = (),
    output_dtype: str | None = None,
    capture_unit: Mapping[str, Any] | Any | None = None,
    launch_table: Mapping[str, Any] | Any | None = None,
    inputs: Sequence[Mapping[str, Any] | Any] = (),
    is_output_quant_leaf: bool = False,
) -> QuantPrecisionTier:
    """Resolve the bit-width / mantissa-derived ``QuantPrecisionTier``."""
    out_canon = canonical_dtype_name(output_dtype)
    if is_output_quant_leaf or is_fp8_family_dtype(out_canon):
        out_prof = get_dtype_profile(out_canon)
        if out_prof is not None and out_prof.mantissa_bits <= 2:
            return TIER_QUANT_MID_LOW_BIT
        return TIER_QUANT_8BIT_OUTPUT

    qspec = get_quant_format_spec(quant_format)
    roles: dict[str, TensorRole] = {}
    if qspec is None and (capture_unit is not None or launch_table is not None or inputs):
        roles, qspec = resolve_tensor_role_and_quant_spec(
            inputs, capture_unit=capture_unit, launch_table=launch_table
        )

    if qspec is not None:
        if qspec.name == "nvfp4_w4a4":
            return TIER_QUANT_4BIT_NVFP4
        if qspec.name == "mxfp4_w4a4":
            return TIER_QUANT_4BIT_MXFP4
        if qspec.bit_width == 4 and not qspec.dynamic_activation_quant:
            return TIER_QUANT_4BIT_WEIGHT_ONLY
        if qspec.bit_width == 4 and qspec.dynamic_activation_quant:
            return TIER_QUANT_4BIT_W4A8
        if qspec.bit_width == 8 and not qspec.dynamic_activation_quant and not qspec.is_floating:
            return TIER_QUANT_8BIT_WEIGHT_ONLY
        if qspec.bit_width <= 6 or qspec.mantissa_bits == 2:
            return TIER_QUANT_MID_LOW_BIT
        if qspec.bit_width == 8:
            return TIER_QUANT_8BIT

    # Tier 3 fallback: inspect raw input dtypes (only float<=8bit or paired int8, NEVER unpaired int32/uint8)
    relevant_dts: list[str] = []
    if roles:
        spec_list: Sequence[Any] = (
            _field_get(capture_unit, "inputs") if capture_unit is not None else inputs
        ) or ()
        for idx, item in enumerate(spec_list):
            nm = str(_field_get(item, "name") or f"input:{idx}").strip()
            if roles.get(nm) in ("routing_index", "mask", "scale", "global_scale", "zero_point"):
                continue
            dt = canonical_dtype_name(_field_get(item, "dtype"))
            if dt:
                relevant_dts.append(dt)
    if not relevant_dts:
        relevant_dts = [canonical_dtype_name(dt) for dt in input_dtypes if dt]

    has_scale_role = any(r in ("scale", "global_scale") for r in roles.values())
    has_mid_low = False
    has_8bit_quant = False
    has_half = False
    for dt in relevant_dts:
        prof = get_dtype_profile(dt)
        if prof is None:
            continue
        if prof.name in ("float6_e3m2fn", "float6_e2m3fn", "float8_e5m2", "float8_e5m2fnuz"):
            has_mid_low = True
        elif (prof.is_floating and prof.bit_width == 8 and prof.is_signed) or (
            prof.name == "int8" and has_scale_role
        ):
            has_8bit_quant = True
        elif prof.name in ("float16", "bfloat16"):
            has_half = True

    if has_mid_low:
        return TIER_QUANT_MID_LOW_BIT
    if has_8bit_quant:
        return TIER_QUANT_8BIT
    if has_half or out_canon in ("float16", "bfloat16"):
        return TIER_STANDARD_HALF
    return TIER_EXACT_FP32


def compute_dual_reference_bounds(
    *,
    num_quant_blocks: int = 1,
    output_dtype: str = "bfloat16",
    stock_rel_l2: float,
    stock_cosine: float,
) -> tuple[float, float, float, float]:
    """Compute 4-bit Dual-Reference Non-Degradation envelopes from first principles.

    Returns ``(stat_margin, out_ulp_floor, max_cand_rel_l2, min_cand_cosine)``.
    """
    n_blk = max(1, int(num_quant_blocks))
    raw_margin = DUAL_REFERENCE_SIGMA_CONFIDENCE / math.sqrt(float(n_blk))
    stat_margin = min(
        DUAL_REFERENCE_MAX_STAT_MARGIN, max(DUAL_REFERENCE_MIN_STAT_MARGIN, raw_margin)
    )
    out_prof = get_dtype_profile(output_dtype)
    m_out = out_prof.mantissa_bits if out_prof is not None and out_prof.is_floating else 7
    out_ulp_floor = DUAL_REFERENCE_OUT_ULP_MULTIPLIER * (2.0 ** (-m_out))

    max_cand_rel_l2 = (1.0 + stat_margin) * max(0.0, float(stock_rel_l2)) + out_ulp_floor
    stock_cos_gap = max(0.0, 1.0 - float(stock_cosine))
    max_cand_cos_gap = (1.0 + 2.0 * stat_margin) * stock_cos_gap + 0.5 * (
        out_ulp_floor * out_ulp_floor
    )
    min_cand_cosine = 1.0 - max_cand_cos_gap
    return stat_margin, out_ulp_floor, max_cand_rel_l2, min_cand_cosine


def _resolve_input_list_scale_layout(
    spec_list: Sequence[Any],
    qspec: QuantFormatSpec | None,
) -> ScaleLayoutKind | None:
    saw_row_major = False
    for item in spec_list:
        raw_sl = _field_get(item, "scaleLayout", "scale_layout")
        if isinstance(raw_sl, str):
            sl_norm = raw_sl.strip().lower()
            if sl_norm == "nvfp4_swizzled_128x4":
                return "nvfp4_swizzled_128x4"
            if sl_norm == "row_major":
                saw_row_major = True
    if saw_row_major:
        return _unswizzled_base_scale_layout(qspec)
    return None


def _validate_resolved_scale_layout(
    layout: ScaleLayoutKind,
    qspec: QuantFormatSpec | None,
) -> ScaleLayoutKind:
    if (
        layout == "nvfp4_swizzled_128x4"
        and qspec is not None
        and not qspec.name.startswith("nvfp4")
    ):
        raise ValueError(
            f"INCOMPATIBLE_SCALE_LAYOUT: scale_layout='nvfp4_swizzled_128x4' "
            f"is incompatible with quant_format={qspec.name!r}"
        )
    return layout


def resolve_scale_layout(
    *,
    quant_format: str | QuantFormatSpec | None = None,
    scale_layout: ScaleLayoutKind | str | None = None,
    capture_unit: Mapping[str, Any] | Any | None = None,
    launch_table: Mapping[str, Any] | Any | None = None,
    inputs: Sequence[Mapping[str, Any] | Any] = (),
) -> ScaleLayoutKind:
    """Resolve the canonical ``ScaleLayoutKind`` across explicit overrides and contract metadata."""
    qspec = (
        quant_format
        if isinstance(quant_format, QuantFormatSpec)
        else get_quant_format_spec(quant_format)
    )
    if qspec is None and (capture_unit is not None or launch_table is not None or inputs):
        _, qspec = resolve_tensor_role_and_quant_spec(
            inputs, capture_unit=capture_unit, launch_table=launch_table
        )
    if scale_layout is not None:
        norm = str(scale_layout).strip().lower()
        if norm == "row_major":
            return _unswizzled_base_scale_layout(qspec)
        if norm in ALLOWED_SCALE_LAYOUTS:
            return _validate_resolved_scale_layout(norm, qspec)  # type: ignore[arg-type]
        raise ValueError(f"UNKNOWN_SCALE_LAYOUT: unsupported scale_layout {scale_layout!r}")

    for container in (launch_table, capture_unit):
        if container is None:
            continue
        abi = _field_get(container, "abiBinding", "abi_binding")
        spec_list = (
            _field_get(abi, "inputs") if abi is not None else _field_get(container, "inputs")
        )
        if isinstance(spec_list, Sequence) and not isinstance(spec_list, (str, bytes)):
            found = _resolve_input_list_scale_layout(spec_list, qspec)
            if found is not None:
                return _validate_resolved_scale_layout(found, qspec)
        raw_top = _field_get(container, "scaleLayout", "scale_layout")
        if isinstance(raw_top, str):
            sl_top = raw_top.strip().lower()
            if sl_top == "row_major":
                return _unswizzled_base_scale_layout(qspec)
            if sl_top in ALLOWED_SCALE_LAYOUTS:
                return _validate_resolved_scale_layout(sl_top, qspec)  # type: ignore[arg-type]

    found_inputs = _resolve_input_list_scale_layout(inputs, qspec)
    if found_inputs is not None:
        return _validate_resolved_scale_layout(found_inputs, qspec)

    if qspec is not None:
        return qspec.scale_layout
    return "none"


def _bounds_from_quant_format(spec: QuantFormatSpec) -> DirectEngineAnchorBounds:
    if spec.name == "nvfp4_w4a4":
        return ENGINE_ANCHOR_QUANT_4BIT_NVFP4
    if spec.name == "mxfp4_w4a4":
        return ENGINE_ANCHOR_QUANT_4BIT_MXFP4
    if spec.bit_width == 4 and not spec.dynamic_activation_quant:
        return ENGINE_ANCHOR_QUANT_4BIT_WEIGHT_ONLY
    if spec.bit_width == 4 and spec.dynamic_activation_quant:
        return ENGINE_ANCHOR_QUANT_4BIT_W4A8
    if spec.bit_width == 8 and not spec.dynamic_activation_quant and not spec.is_floating:
        return ENGINE_ANCHOR_QUANT_8BIT_WEIGHT_ONLY
    if spec.bit_width == 8:
        return ENGINE_ANCHOR_QUANT_8BIT_FP8
    if spec.bit_width <= 6 or spec.mantissa_bits == 2:
        return ENGINE_ANCHOR_QUANT_6BIT
    if spec.name == "unquantized_fp16":
        return ENGINE_ANCHOR_STANDARD_FP16
    if spec.name == "unquantized_bf16":
        return ENGINE_ANCHOR_STANDARD_BF16
    return ENGINE_ANCHOR_EXACT_FP32


def _bounds_from_dtype_profile(prof: DtypeProfile) -> DirectEngineAnchorBounds:
    if prof.name == "float4_e2m1fn_x2":
        return ENGINE_ANCHOR_QUANT_4BIT_NVFP4
    if prof.bit_width == 6 and prof.is_floating:
        return ENGINE_ANCHOR_QUANT_6BIT
    if (prof.is_floating and prof.bit_width == 8) or prof.name == "int8":
        return ENGINE_ANCHOR_QUANT_8BIT_FP8
    if prof.name == "float16":
        return ENGINE_ANCHOR_STANDARD_FP16
    if prof.name == "bfloat16":
        return ENGINE_ANCHOR_STANDARD_BF16
    return ENGINE_ANCHOR_EXACT_FP32


def _bounds_from_precision_tier(
    tier: QuantPrecisionTier,
    *,
    dtype_hint: str = "",
    input_dtypes: Sequence[str] = (),
) -> DirectEngineAnchorBounds:
    tid = tier.tier_id
    if tid == "quant_4bit_nvfp4":
        return ENGINE_ANCHOR_QUANT_4BIT_NVFP4
    if tid == "quant_4bit_mxfp4":
        return ENGINE_ANCHOR_QUANT_4BIT_MXFP4
    if tid == "quant_4bit_weight_only":
        return ENGINE_ANCHOR_QUANT_4BIT_WEIGHT_ONLY
    if tid == "quant_4bit_w4a8":
        return ENGINE_ANCHOR_QUANT_4BIT_W4A8
    if tid == "quant_8bit_weight_only":
        return ENGINE_ANCHOR_QUANT_8BIT_WEIGHT_ONLY
    if tid in ("quant_8bit", "quant_8bit_output"):
        return ENGINE_ANCHOR_QUANT_8BIT_FP8
    if tid == "quant_mid_low_bit":
        if is_fp8_family_dtype(dtype_hint) or any(is_fp8_family_dtype(dt) for dt in input_dtypes):
            return ENGINE_ANCHOR_QUANT_8BIT_FP8
        return ENGINE_ANCHOR_QUANT_6BIT
    if tid == "standard_half":
        if dtype_hint == "float16":
            return ENGINE_ANCHOR_STANDARD_FP16
        return ENGINE_ANCHOR_STANDARD_BF16
    return ENGINE_ANCHOR_EXACT_FP32


def _extract_contract_dtypes(
    *,
    capture_unit: Mapping[str, Any] | Any | None = None,
    launch_table: Mapping[str, Any] | Any | None = None,
    inputs: Sequence[Mapping[str, Any] | Any] = (),
    roles: Mapping[str, TensorRole] = (),
) -> tuple[list[str], str]:
    in_dts: list[str] = []
    out_dt = ""
    spec_in: Sequence[Any] = ()
    spec_out: Sequence[Any] = ()
    if capture_unit is not None:
        raw_in = _field_get(capture_unit, "inputs")
        if isinstance(raw_in, Sequence) and not isinstance(raw_in, (str, bytes)):
            spec_in = raw_in
        raw_out = _field_get(capture_unit, "outputs")
        if isinstance(raw_out, Sequence) and not isinstance(raw_out, (str, bytes)):
            spec_out = raw_out
    if not spec_in and launch_table is not None:
        abi = _field_get(launch_table, "abiBinding", "abi_binding")
        raw_lt_in = _field_get(abi, "inputs") if abi is not None else None
        if isinstance(raw_lt_in, Sequence) and not isinstance(raw_lt_in, (str, bytes)):
            spec_in = raw_lt_in
        raw_lt_out = _field_get(abi, "outputs") if abi is not None else None
        if isinstance(raw_lt_out, Sequence) and not isinstance(raw_lt_out, (str, bytes)):
            spec_out = raw_lt_out
    if not spec_in:
        spec_in = inputs

    for idx, item in enumerate(spec_in):
        nm = str(_field_get(item, "name") or f"input:{idx}").strip()
        if roles.get(nm) in ("routing_index", "mask", "scale", "global_scale", "zero_point"):
            continue
        dt = canonical_dtype_name(_field_get(item, "dtype"))
        if dt:
            in_dts.append(dt)
    for item in spec_out:
        dt = canonical_dtype_name(_field_get(item, "dtype"))
        if dt:
            out_dt = dt
            break
    return in_dts, out_dt


def resolve_engine_anchor_tolerances(
    *,
    quant_format: str | QuantFormatSpec | None = None,
    dtype: str | DtypeProfile | None = None,
    precision_tier: str | QuantPrecisionTier | None = None,
    input_dtypes: Sequence[str] = (),
    output_dtype: str | None = None,
    capture_unit: Mapping[str, Any] | Any | None = None,
    launch_table: Mapping[str, Any] | Any | None = None,
    inputs: Sequence[Mapping[str, Any] | Any] = (),
) -> DirectEngineAnchorBounds:
    """Resolve direct pairwise ``Y_cand`` vs ``Y_engine_native`` tolerance bounds."""
    if quant_format is not None:
        qspec = (
            quant_format
            if isinstance(quant_format, QuantFormatSpec)
            else require_quant_format_spec(quant_format)
        )
        return _bounds_from_quant_format(qspec)

    inferred_in_dts: list[str] = []
    inferred_out_dt = ""
    if capture_unit is not None or launch_table is not None or inputs:
        roles_inferred, qspec_inferred = resolve_tensor_role_and_quant_spec(
            inputs, capture_unit=capture_unit, launch_table=launch_table
        )
        if qspec_inferred is not None:
            return _bounds_from_quant_format(qspec_inferred)
        inferred_in_dts, inferred_out_dt = _extract_contract_dtypes(
            capture_unit=capture_unit,
            launch_table=launch_table,
            inputs=inputs,
            roles=roles_inferred,
        )

    eff_input_dtypes = [canonical_dtype_name(dt) for dt in input_dtypes if dt] + inferred_in_dts
    eff_output_dtype = canonical_dtype_name(output_dtype) or inferred_out_dt
    dtype_hint = (
        dtype.name
        if isinstance(dtype, DtypeProfile)
        else (canonical_dtype_name(dtype) if dtype is not None else eff_output_dtype)
    )

    if precision_tier is not None:
        tier = (
            precision_tier
            if isinstance(precision_tier, QuantPrecisionTier)
            else get_precision_tier(precision_tier)
        )
        return _bounds_from_precision_tier(
            tier, dtype_hint=dtype_hint, input_dtypes=eff_input_dtypes
        )

    if dtype is not None:
        prof = dtype if isinstance(dtype, DtypeProfile) else require_dtype_profile(dtype)
        return _bounds_from_dtype_profile(prof)

    resolved_tier = resolve_precision_tier(
        input_dtypes=eff_input_dtypes,
        output_dtype=eff_output_dtype or None,
        capture_unit=capture_unit,
        launch_table=launch_table,
        inputs=inputs,
    )
    return _bounds_from_precision_tier(
        resolved_tier, dtype_hint=dtype_hint, input_dtypes=eff_input_dtypes
    )


def _is_tensor_like_value(obj: Any) -> bool:
    return hasattr(obj, "shape") and hasattr(obj, "tolist") and callable(obj.tolist)


def _is_pytree_list(obj: Any) -> bool:
    return isinstance(obj, list) and any(
        isinstance(item, tuple)
        or item is None
        or _is_tensor_like_value(item)
        or _is_pytree_list(item)
        for item in obj
    )


def _extract_array_shape(val: Any) -> tuple[int, ...]:
    if _is_tensor_like_value(val):
        return tuple(int(d) for d in val.shape)
    shape, _ = _infer_nested_list_shape_and_flat(val)
    return shape


def _is_numeric_scalar_leaf(val: Any) -> bool:
    if isinstance(val, (int, float)):
        return True
    if isinstance(val, (str, bytes, list, tuple)) or _is_tensor_like_value(val):
        return False
    try:
        float(val)
    except (TypeError, ValueError):
        return False
    return True


def _validate_parity_structure(cand: Any, eng: Any, path: str = "root") -> list[str]:
    if cand is None and eng is None:
        return []
    if cand is None or eng is None:
        return [
            f"EVAL_ENGINE_ANCHOR_STRUCTURE_MISMATCH: path={path} "
            f"cand={type(cand).__name__} vs engine_native={type(eng).__name__}"
        ]
    if isinstance(cand, tuple) or isinstance(eng, tuple):
        if not (isinstance(cand, tuple) and isinstance(eng, tuple)):
            return [
                f"EVAL_ENGINE_ANCHOR_STRUCTURE_MISMATCH: path={path} container kind mismatch "
                f"({type(cand).__name__} vs {type(eng).__name__})"
            ]
        if len(cand) != len(eng):
            return [
                f"EVAL_ENGINE_ANCHOR_STRUCTURE_MISMATCH: path={path} tuple arity "
                f"cand={len(cand)} vs engine_native={len(eng)}"
            ]
        for idx, (c_item, e_item) in enumerate(zip(cand, eng, strict=True)):
            sub_errs = _validate_parity_structure(c_item, e_item, f"{path}[{idx}]")
            if sub_errs:
                return sub_errs
        return []
    if _is_pytree_list(cand) or _is_pytree_list(eng):
        if not (isinstance(cand, list) and isinstance(eng, list)):
            return [
                f"EVAL_ENGINE_ANCHOR_STRUCTURE_MISMATCH: path={path} container kind mismatch "
                f"({type(cand).__name__} vs {type(eng).__name__})"
            ]
        if len(cand) != len(eng):
            return [
                f"EVAL_ENGINE_ANCHOR_STRUCTURE_MISMATCH: path={path} list arity "
                f"cand={len(cand)} vs engine_native={len(eng)}"
            ]
        for idx, (c_item, e_item) in enumerate(zip(cand, eng, strict=True)):
            sub_errs = _validate_parity_structure(c_item, e_item, f"{path}[{idx}]")
            if sub_errs:
                return sub_errs
        return []
    c_is_scalar = _is_numeric_scalar_leaf(cand)
    e_is_scalar = _is_numeric_scalar_leaf(eng)
    if c_is_scalar and e_is_scalar:
        return []
    if c_is_scalar or e_is_scalar:
        return [
            f"EVAL_ENGINE_ANCHOR_STRUCTURE_MISMATCH: path={path} scalar vs non-scalar "
            f"({type(cand).__name__} vs {type(eng).__name__})"
        ]
    if (not isinstance(cand, list) and not _is_tensor_like_value(cand)) or (
        not isinstance(eng, list) and not _is_tensor_like_value(eng)
    ):
        return [
            f"EVAL_ENGINE_ANCHOR_STRUCTURE_MISMATCH: path={path} non-numeric leaf "
            f"({type(cand).__name__} vs {type(eng).__name__})"
        ]
    try:
        c_shape = _extract_array_shape(cand)
        e_shape = _extract_array_shape(eng)
    except ValueError as exc:
        return [f"EVAL_ENGINE_ANCHOR_SHAPE_MISMATCH: path={path} {exc}"]
    if c_shape != e_shape:
        if len(c_shape) == 1 and len(e_shape) == 1:
            return [
                f"EVAL_ENGINE_ANCHOR_LENGTH_MISMATCH: path={path} cand={c_shape[0]} "
                f"vs engine_native={e_shape[0]}"
            ]
        return [
            f"EVAL_ENGINE_ANCHOR_SHAPE_MISMATCH: path={path} cand_shape={c_shape} "
            f"vs engine_native_shape={e_shape}"
        ]
    return []


def _flatten_numeric_floats(values: Any) -> list[float]:
    if values is None:
        return []
    if (
        hasattr(values, "detach")
        and hasattr(values, "cpu")
        and hasattr(values, "float")
        and hasattr(values, "reshape")
        and hasattr(values, "tolist")
    ):
        raw = values.detach().cpu().float().reshape(-1).tolist()
        return [float(v) for v in raw]
    if hasattr(values, "tolist") and callable(values.tolist):
        raw = values.tolist()
        return _flatten_numeric_floats(raw)
    if isinstance(values, (list, tuple)):
        out: list[float] = []
        for item in values:
            if isinstance(item, (int, float)):
                out.append(float(item))
            else:
                out.extend(_flatten_numeric_floats(item))
        return out
    return [float(values)]


def verify_direct_engine_anchor_parity(
    cand_values: Any,
    engine_native_values: Any,
    *,
    bounds: DirectEngineAnchorBounds | None = None,
    quant_format: str | QuantFormatSpec | None = None,
    dtype: str | DtypeProfile | None = None,
    precision_tier: str | QuantPrecisionTier | None = None,
    input_dtypes: Sequence[str] = (),
    output_dtype: str | None = None,
    capture_unit: Mapping[str, Any] | Any | None = None,
    launch_table: Mapping[str, Any] | Any | None = None,
    inputs: Sequence[Mapping[str, Any] | Any] = (),
    min_abs_floor: float = 1e-6,
) -> tuple[bool, dict[str, Any], list[str]]:
    """Verify direct pairwise ``Y_cand`` vs ``Y_engine_native`` parity.

    Closes the triangle-inequality loophole of FP64 error-radius ratio checks by
    bounding direct pairwise ``rel_l2``, cosine similarity, and RMS-scaled elementwise
    agreement against calibrated ``DirectEngineAnchorBounds``.
    """
    eff_bounds = (
        bounds
        if bounds is not None
        else resolve_engine_anchor_tolerances(
            quant_format=quant_format,
            dtype=dtype,
            precision_tier=precision_tier,
            input_dtypes=input_dtypes,
            output_dtype=output_dtype,
            capture_unit=capture_unit,
            launch_table=launch_table,
            inputs=inputs,
        )
    )
    struct_errors = _validate_parity_structure(cand_values, engine_native_values)
    if struct_errors:
        return (
            False,
            {
                "profile_id": eff_bounds.profile_id,
                "rel_l2": float("inf"),
                "cos": 0.0,
                "matched_ratio": 0.0,
            },
            struct_errors,
        )
    try:
        c_vals = _flatten_numeric_floats(cand_values)
        e_vals = _flatten_numeric_floats(engine_native_values)
    except (TypeError, ValueError) as exc:
        return (
            False,
            {
                "profile_id": eff_bounds.profile_id,
                "rel_l2": float("inf"),
                "cos": 0.0,
                "matched_ratio": 0.0,
            },
            [f"EVAL_ENGINE_ANCHOR_STRUCTURE_MISMATCH: non-numeric leaf ({exc})"],
        )
    if not e_vals:
        return (
            True,
            {
                "profile_id": eff_bounds.profile_id,
                "rms_engine": 0.0,
                "eff_atol": 0.0,
                "max_abs_diff": 0.0,
                "rel_l2": 0.0,
                "cos": 1.0,
                "matched_ratio": 1.0,
            },
            [],
        )

    for label, vals in (("engine_native", e_vals), ("candidate", c_vals)):
        if any(math.isnan(v) or math.isinf(v) for v in vals):
            return (
                False,
                {
                    "profile_id": eff_bounds.profile_id,
                    "rel_l2": float("inf"),
                    "cos": 0.0,
                    "matched_ratio": 0.0,
                },
                [
                    f"EVAL_ENGINE_ANCHOR_NONFINITE_MISMATCH: {label} emitted NaN/Inf "
                    f"in direct engine-anchor check"
                ],
            )

    n = len(e_vals)
    sum_c2 = 0.0
    sum_e2 = 0.0
    sum_diff2 = 0.0
    dot = 0.0
    max_abs = 0.0
    for cv, ev in zip(c_vals, e_vals, strict=True):
        diff = abs(cv - ev)
        if diff > max_abs:
            max_abs = diff
        sum_c2 += cv * cv
        sum_e2 += ev * ev
        sum_diff2 += diff * diff
        dot += cv * ev

    rms_eng = math.sqrt(sum_e2 / float(n))
    eff_atol = 0.0 if rms_eng == 0.0 else max(float(min_abs_floor), eff_bounds.atol_rms * rms_eng)
    if sum_e2 == 0.0 and sum_diff2 == 0.0:
        rel_l2 = 0.0
    elif sum_e2 == 0.0:
        rel_l2 = float("inf")
    else:
        rel_l2 = math.sqrt(sum_diff2) / math.sqrt(sum_e2)

    if sum_c2 == 0.0 and sum_e2 == 0.0:
        cos = 1.0
    elif sum_c2 == 0.0 or sum_e2 == 0.0:
        cos = 0.0
    else:
        cos = max(-1.0, min(1.0, dot / (math.sqrt(sum_c2) * math.sqrt(sum_e2))))

    matched = 0
    for cv, ev in zip(c_vals, e_vals, strict=True):
        if abs(cv - ev) <= eff_atol + eff_bounds.rtol * abs(ev):
            matched += 1
    matched_ratio = float(matched) / float(n)

    errors: list[str] = []
    if rel_l2 > eff_bounds.max_rel_l2:
        errors.append(
            f"EVAL_ENGINE_ANCHOR_REL_L2_EXCEEDED: rel_l2={rel_l2:.6g} > "
            f"max_rel_l2={eff_bounds.max_rel_l2:.6g} (profile={eff_bounds.profile_id})"
        )
    if cos < eff_bounds.min_cos:
        errors.append(
            f"EVAL_ENGINE_ANCHOR_COSINE_EXCEEDED: cos={cos:.6f} < "
            f"min_cos={eff_bounds.min_cos:.6f} (profile={eff_bounds.profile_id})"
        )
    if matched_ratio < eff_bounds.min_matched_ratio:
        errors.append(
            f"EVAL_ENGINE_ANCHOR_PARITY_FAILED: matched_ratio={matched_ratio:.6f} < "
            f"min_matched_ratio={eff_bounds.min_matched_ratio:.6f} "
            f"(max_abs={max_abs:.6g}, eff_atol={eff_atol:.6g}, rtol={eff_bounds.rtol:.6g}, "
            f"profile={eff_bounds.profile_id})"
        )

    metrics = {
        "profile_id": eff_bounds.profile_id,
        "rms_engine": round(rms_eng, 8),
        "eff_atol": round(eff_atol, 8),
        "max_abs_diff": round(max_abs, 8),
        "rel_l2": round(rel_l2, 8) if math.isfinite(rel_l2) else float("inf"),
        "cos": round(cos, 8),
        "matched_ratio": round(matched_ratio, 8),
        "bound_max_rel_l2": eff_bounds.max_rel_l2,
        "bound_min_cos": eff_bounds.min_cos,
        "bound_min_matched_ratio": eff_bounds.min_matched_ratio,
    }
    return len(errors) == 0, metrics, errors


# ---------------------------------------------------------------------------
# CUTLASS Sm100 SfAtom 32x4x4 (128x4-padded) NVFP4 Scale Swizzle / Unswizzle
# ---------------------------------------------------------------------------


def _is_vectorized_tensor(obj: Any) -> bool:
    return (
        hasattr(obj, "shape")
        and hasattr(obj, "reshape")
        and hasattr(obj, "permute")
        and hasattr(obj, "new_zeros")
        and hasattr(obj, "contiguous")
    )


def _is_flat_tensor_container(obj: Any) -> bool:
    return (
        hasattr(obj, "shape")
        and hasattr(obj, "dtype")
        and hasattr(obj, "tolist")
        and callable(obj.tolist)
        and not _is_vectorized_tensor(obj)
    )


def _infer_nested_list_shape_and_flat(obj: Any) -> tuple[tuple[int, ...], list[Any]]:
    if not isinstance(obj, (list, tuple)):
        return (), [obj]
    if len(obj) == 0:
        return (0,), []
    first_shape, _ = _infer_nested_list_shape_and_flat(obj[0])
    flat: list[Any] = []
    for item in obj:
        sub_shape, sub_flat = _infer_nested_list_shape_and_flat(item)
        if sub_shape != first_shape:
            raise ValueError(
                f"NVFP4_SWIZZLE_SHAPE_MISMATCH: ragged nested sequence {sub_shape} != {first_shape}"
            )
        flat.extend(sub_flat)
    return (len(obj), *first_shape), flat


def _unflatten_nested_list(flat: Sequence[Any], shape: tuple[int, ...]) -> list[Any]:
    if len(shape) == 1:
        return list(flat)
    dim0 = shape[0]
    rest = shape[1:]
    stride = 1
    for d in rest:
        stride *= d
    if stride == 0:
        return [_unflatten_nested_list([], rest) for _ in range(dim0)]
    return [_unflatten_nested_list(flat[i * stride : (i + 1) * stride], rest) for i in range(dim0)]


def nvfp4_swizzled_128x4_shape(
    rows: int,
    k_groups: int,
    *,
    batch_dims: tuple[int, ...] = (),
    as_5d: bool = False,
) -> tuple[int, ...]:
    """Return the CUTLASS ``Sm100`` ``SfAtom`` padded scale shape for ``(rows, k_groups)``."""
    r = int(rows)
    k = int(k_groups)
    if r < 0 or k < 0 or any(int(b) < 0 for b in batch_dims):
        raise ValueError(
            f"NVFP4_SWIZZLE_INVALID_DIMS: rows={r}, k_groups={k}, batch_dims={batch_dims}"
        )
    m_tiles = (r + 127) // 128 if r > 0 else 0
    k_tiles = (k + 3) // 4 if k > 0 else 0
    b_tuple = tuple(int(b) for b in batch_dims)
    if as_5d:
        return (*b_tuple, m_tiles, k_tiles, 32, 4, 4)
    return (*b_tuple, m_tiles * 128, k_tiles * 4)


def swizzle_nvfp4_scales_128x4(
    linear_scales: Any,
    *,
    as_5d: bool = False,
) -> Any:
    """Pack linear NVFP4 scales ``[M, K_groups]`` or ``[E, M, K_groups]`` into CUTLASS ``32x4x4`` ``SfAtom`` order.

    Vectorized on PyTorch tensors (CPU or CUDA, zero third-party imports)
    and pure-Python for ``EvalTensor``, ``_PluginTensor``, and nested Python lists.
    """
    if _is_vectorized_tensor(linear_scales):
        shape = tuple(int(d) for d in linear_scales.shape)
        if len(shape) not in (2, 3):
            raise ValueError(
                f"NVFP4_SWIZZLE_SHAPE_MISMATCH: expected 2D [M, K_groups] or 3D [E, M, K_groups], "
                f"got shape {shape}"
            )
        batch = shape[:-2]
        rows, k_groups = shape[-2], shape[-1]
        m_tiles = (rows + 127) // 128 if rows > 0 else 0
        k_tiles = (k_groups + 3) // 4 if k_groups > 0 else 0
        padded_m = m_tiles * 128
        padded_k = k_tiles * 4
        out_shape = (*batch, m_tiles, k_tiles, 32, 4, 4) if as_5d else (*batch, padded_m, padded_k)
        if rows == 0 or k_groups == 0:
            return linear_scales.new_zeros(out_shape)
        if padded_m != rows or padded_k != k_groups:
            padded = linear_scales.new_zeros((*batch, padded_m, padded_k))
            padded[..., :rows, :k_groups] = linear_scales
        else:
            padded = linear_scales.contiguous()
        b_ndim = len(batch)
        view_5d = padded.reshape((*batch, m_tiles, 4, 32, k_tiles, 4))
        perm = (*range(b_ndim), b_ndim + 0, b_ndim + 3, b_ndim + 2, b_ndim + 1, b_ndim + 4)
        swiz = view_5d.permute(perm).contiguous()
        return swiz if as_5d else swiz.reshape((*batch, padded_m, padded_k))

    is_flat_container = _is_flat_tensor_container(linear_scales)
    if is_flat_container:
        shape = tuple(int(d) for d in linear_scales.shape)
        flat_in = list(linear_scales.tolist())
    else:
        if isinstance(linear_scales, (list, tuple)) and len(linear_scales) == 0:
            return []
        shape, flat_in = _infer_nested_list_shape_and_flat(linear_scales)

    if len(shape) not in (2, 3):
        raise ValueError(
            f"NVFP4_SWIZZLE_SHAPE_MISMATCH: expected 2D [M, K_groups] or 3D [E, M, K_groups], "
            f"got shape {shape}"
        )
    batch = shape[:-2]
    rows, k_groups = shape[-2], shape[-1]
    batch_size = batch[0] if batch else 1
    m_tiles = (rows + 127) // 128 if rows > 0 else 0
    k_tiles = (k_groups + 3) // 4 if k_groups > 0 else 0
    padded_m = m_tiles * 128
    padded_k = k_tiles * 4
    out_shape = (*batch, m_tiles, k_tiles, 32, 4, 4) if as_5d else (*batch, padded_m, padded_k)

    tile_elems = padded_m * padded_k
    zero_val: Any = (
        0 if (flat_in and isinstance(flat_in[0], int) and not isinstance(flat_in[0], bool)) else 0.0
    )
    out_flat = [zero_val] * (batch_size * tile_elems)
    in_mat_elems = rows * k_groups
    for b_idx in range(batch_size):
        in_base = b_idx * in_mat_elems
        out_base = b_idx * tile_elems
        for r in range(rows):
            r_base = in_base + r * k_groups
            m_tile, row_in_128 = divmod(r, 128)
            outer_m_4, inner_m_32 = divmod(row_in_128, 32)
            row_tile_base = out_base + m_tile * k_tiles * 512 + inner_m_32 * 16 + outer_m_4 * 4
            for k in range(k_groups):
                k_tile, inner_k_4 = divmod(k, 4)
                dst_idx = row_tile_base + k_tile * 512 + inner_k_4
                out_flat[dst_idx] = flat_in[r_base + k]

    if is_flat_container:
        try:
            return type(linear_scales)(
                out_flat,
                out_shape,
                dtype=linear_scales.dtype,
                device=getattr(linear_scales, "device", "cpu"),
            )
        except TypeError:
            return _unflatten_nested_list(out_flat, out_shape)
    return _unflatten_nested_list(out_flat, out_shape)


def _validate_swizzled_128x4_shape(
    shape: tuple[int, ...],
    rows: int,
    k_groups: int,
    *,
    batch_dims: tuple[int, ...] | None = None,
) -> tuple[tuple[int, ...], int, int]:
    m_tiles = (rows + 127) // 128 if rows > 0 else 0
    k_tiles = (k_groups + 3) // 4 if k_groups > 0 else 0
    padded_m = m_tiles * 128
    padded_k = k_tiles * 4
    tile_elems = padded_m * padded_k
    exp_batch = tuple(int(b) for b in batch_dims) if batch_dims is not None else None

    if len(shape) == 1:
        if shape[0] != tile_elems or (exp_batch is not None and exp_batch != ()):
            raise ValueError(
                f"NVFP4_SWIZZLE_SHAPE_MISMATCH: 1D scales len={shape[0]} != expected {tile_elems} "
                f"for rows={rows}, k_groups={k_groups}, batch_dims={exp_batch}"
            )
        return (), m_tiles, k_tiles
    if len(shape) == 2:
        if shape == (padded_m, padded_k) and exp_batch in (None, ()):
            return (), m_tiles, k_tiles
        # Batched flattened 2D (E, padded_m * padded_k): unambiguous for rows>0, k_groups>0
        # because padded_m >= 128 implies tile_elems = padded_m * padded_k > padded_k.
        if (tile_elems > 0 and shape[1] == tile_elems) or (
            exp_batch is not None and len(exp_batch) == 1 and shape == (exp_batch[0], tile_elems)
        ):
            if exp_batch is not None and exp_batch != (shape[0],):
                raise ValueError(
                    f"NVFP4_SWIZZLE_SHAPE_MISMATCH: 2D batched scales shape={shape} "
                    f"does not match batch_dims={exp_batch}"
                )
            return (shape[0],), m_tiles, k_tiles
        raise ValueError(
            f"NVFP4_SWIZZLE_SHAPE_MISMATCH: 2D scales shape={shape} != expected "
            f"{(padded_m, padded_k)} for rows={rows}, k_groups={k_groups}"
        )
    if len(shape) == 3:
        if shape[1:] != (padded_m, padded_k) or (
            exp_batch is not None and exp_batch != (shape[0],)
        ):
            raise ValueError(
                f"NVFP4_SWIZZLE_SHAPE_MISMATCH: 3D scales shape={shape} != expected "
                f"({shape[0]}, {padded_m}, {padded_k}) for rows={rows}, k_groups={k_groups}"
            )
        return (shape[0],), m_tiles, k_tiles
    if len(shape) == 5:
        if shape != (m_tiles, k_tiles, 32, 4, 4) or (exp_batch is not None and exp_batch != ()):
            raise ValueError(
                f"NVFP4_SWIZZLE_SHAPE_MISMATCH: 5D scales shape={shape} != expected "
                f"{(m_tiles, k_tiles, 32, 4, 4)} for rows={rows}, k_groups={k_groups}"
            )
        return (), m_tiles, k_tiles
    if len(shape) == 6:
        if shape[1:] != (m_tiles, k_tiles, 32, 4, 4) or (
            exp_batch is not None and exp_batch != (shape[0],)
        ):
            raise ValueError(
                f"NVFP4_SWIZZLE_SHAPE_MISMATCH: 6D scales shape={shape} != expected "
                f"({shape[0]}, {m_tiles}, {k_tiles}, 32, 4, 4) for rows={rows}, k_groups={k_groups}"
            )
        return (shape[0],), m_tiles, k_tiles
    raise ValueError(
        f"NVFP4_SWIZZLE_SHAPE_MISMATCH: unsupported swizzled scales rank={len(shape)} shape={shape}"
    )


def unswizzle_nvfp4_scales_128x4(
    scales: Any,
    rows: int,
    k_groups: int,
    *,
    batch_dims: tuple[int, ...] | None = None,
) -> Any:
    """Unpack CUTLASS ``Sm100`` ``32x4x4`` (``128x4``-padded) NVFP4 scales back to linear ``[M, K_groups]`` or ``[E, M, K_groups]``."""
    r = int(rows)
    k = int(k_groups)
    if r < 0 or k < 0 or (batch_dims is not None and any(int(b) < 0 for b in batch_dims)):
        raise ValueError(
            f"NVFP4_SWIZZLE_INVALID_DIMS: rows={r}, k_groups={k}, batch_dims={batch_dims}"
        )

    if _is_vectorized_tensor(scales):
        shape = tuple(int(d) for d in scales.shape)
        batch, m_tiles, k_tiles = _validate_swizzled_128x4_shape(shape, r, k, batch_dims=batch_dims)
        if r == 0 or k == 0:
            return scales.new_zeros((*batch, r, k))
        b_ndim = len(batch)
        view_5d = scales.contiguous().reshape((*batch, m_tiles, k_tiles, 32, 4, 4))
        perm = (*range(b_ndim), b_ndim + 0, b_ndim + 3, b_ndim + 2, b_ndim + 1, b_ndim + 4)
        linear_padded = (
            view_5d.permute(perm).contiguous().reshape((*batch, m_tiles * 128, k_tiles * 4))
        )
        return linear_padded[..., :r, :k].contiguous()

    is_flat_container = _is_flat_tensor_container(scales)
    if is_flat_container:
        shape = tuple(int(d) for d in scales.shape)
        flat_in = list(scales.tolist())
    else:
        if isinstance(scales, (list, tuple)) and len(scales) == 0 and (r == 0 or k == 0):
            return []
        shape, flat_in = _infer_nested_list_shape_and_flat(scales)

    batch, m_tiles, k_tiles = _validate_swizzled_128x4_shape(shape, r, k, batch_dims=batch_dims)
    batch_size = batch[0] if batch else 1
    out_shape = (*batch, r, k)
    tile_elems = (m_tiles * 128) * (k_tiles * 4)
    out_flat: list[Any] = []
    for b_idx in range(batch_size):
        in_base = b_idx * tile_elems
        for row in range(r):
            m_tile, row_in_128 = divmod(row, 128)
            outer_m_4, inner_m_32 = divmod(row_in_128, 32)
            row_tile_base = in_base + m_tile * k_tiles * 512 + inner_m_32 * 16 + outer_m_4 * 4
            for kg in range(k):
                k_tile, inner_k_4 = divmod(kg, 4)
                src_idx = row_tile_base + k_tile * 512 + inner_k_4
                out_flat.append(flat_in[src_idx])

    if is_flat_container:
        try:
            return type(scales)(
                out_flat,
                out_shape,
                dtype=scales.dtype,
                device=getattr(scales, "device", "cpu"),
            )
        except TypeError:
            return _unflatten_nested_list(out_flat, out_shape)
    return _unflatten_nested_list(out_flat, out_shape)


def normalize_nvfp4_scales(
    scales: Any,
    rows: int,
    k_groups: int,
    *,
    scale_layout: ScaleLayoutKind | str | None = None,
) -> Any:
    """Return linear ``[M, K_groups]`` / ``[E, M, K_groups]`` scales, unswizzling iff ``scale_layout == 'nvfp4_swizzled_128x4'``."""
    if isinstance(scale_layout, str) and scale_layout.strip().lower() == "nvfp4_swizzled_128x4":
        return unswizzle_nvfp4_scales_128x4(scales, rows, k_groups)
    return scales


__all__ = [
    "ALLOWED_SCALE_LAYOUTS",
    "ALLOWED_TENSOR_ROLES",
    "ARCH_SUPPORT_PREDICATES",
    "CANONICAL_ROUTING_INDEX_NAMES",
    "DIRECT_ENGINE_ANCHOR_BOUNDS_REGISTRY",
    "DTYPE_PROFILE_REGISTRY",
    "DUAL_REFERENCE_MAX_STAT_MARGIN",
    "DUAL_REFERENCE_MIN_STAT_MARGIN",
    "DUAL_REFERENCE_OUT_ULP_MULTIPLIER",
    "DUAL_REFERENCE_SIGMA_CONFIDENCE",
    "ENGINE_ANCHOR_EXACT_FP32",
    "ENGINE_ANCHOR_QUANT_4BIT_MXFP4",
    "ENGINE_ANCHOR_QUANT_4BIT_NVFP4",
    "ENGINE_ANCHOR_QUANT_4BIT_W4A8",
    "ENGINE_ANCHOR_QUANT_4BIT_WEIGHT_ONLY",
    "ENGINE_ANCHOR_QUANT_6BIT",
    "ENGINE_ANCHOR_QUANT_8BIT_FP8",
    "ENGINE_ANCHOR_QUANT_8BIT_WEIGHT_ONLY",
    "ENGINE_ANCHOR_STANDARD_BF16",
    "ENGINE_ANCHOR_STANDARD_FP16",
    "PRECISION_TIER_REGISTRY",
    "QUANT_FORMAT_REGISTRY",
    "TENSOR_ROLE_ALIASES",
    "TIER_EXACT_FP32",
    "TIER_QUANT_4BIT_MXFP4",
    "TIER_QUANT_4BIT_NVFP4",
    "TIER_QUANT_4BIT_W4A8",
    "TIER_QUANT_4BIT_WEIGHT_ONLY",
    "TIER_QUANT_8BIT",
    "TIER_QUANT_8BIT_OUTPUT",
    "TIER_QUANT_8BIT_WEIGHT_ONLY",
    "TIER_QUANT_MID_LOW_BIT",
    "TIER_STANDARD_HALF",
    "ArchSupportPredicate",
    "CaptureQuantMetadataDict",
    "DirectEngineAnchorBounds",
    "DtypeProfile",
    "PackedAxisKind",
    "QuantFormatSpec",
    "QuantPrecisionTier",
    "ScaleLayoutKind",
    "TensorRole",
    "arch_supports_ocp_or_fnuz_fp8",
    "canonical_dtype_name",
    "compute_dual_reference_bounds",
    "decode_e8m0_byte",
    "default_fp8_dtype_for_arch",
    "dtype_saturation_max",
    "dtype_storage_bytes",
    "encode_e8m0_scale",
    "get_dtype_profile",
    "get_precision_tier",
    "get_quant_format_spec",
    "is_cdna3_fnuz_arch",
    "is_discrete_dtype",
    "is_fp8_family_dtype",
    "is_low_bit_float_dtype",
    "is_quantized_dtype_or_format",
    "legal_dtypes_for_arch",
    "normalize_gpu_arch",
    "normalize_gpu_manufacturer",
    "normalize_nvfp4_scales",
    "normalize_tensor_role",
    "nvfp4_swizzled_128x4_shape",
    "parse_nvidia_sm_num",
    "pred_all_gpu",
    "pred_cdna3_fnuz_arch",
    "pred_mxfp4_native_arch",
    "pred_nvfp4_native_arch",
    "pred_ocp_fp8_arch",
    "pred_ocp_fp8_hardware_arch",
    "quantize_scalar_to_profile",
    "require_dtype_profile",
    "require_quant_format_spec",
    "resolve_engine_anchor_tolerances",
    "resolve_precision_tier",
    "resolve_scale_layout",
    "resolve_tensor_role_and_quant_spec",
    "roles_allowed_dtypes",
    "swizzle_nvfp4_scales_128x4",
    "unpack_e2m1_byte",
    "unswizzle_nvfp4_scales_128x4",
    "validate_dtype_arch_legality",
    "verify_direct_engine_anchor_parity",
]
