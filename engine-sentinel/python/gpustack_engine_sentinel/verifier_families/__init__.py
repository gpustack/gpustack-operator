"""Modular operator-family verification contracts, input synthesis, and PyTree comparators."""

from __future__ import annotations

import contextlib

from gpustack_engine_sentinel.verifier_families.standard_ops import (
    CORE_STRESS_PROFILE_NAMES,
    FP8_DTYPE_NAMES,
    HOOK_STATUS_NO_PRODUCTION_HOOK,
    HOOK_STATUS_SERVING_HOOKED,
    INTEGER_DTYPE_NAMES,
    LOWP_FLOAT_DTYPE_NAMES,
    STRESS_PROFILE_NAMES,
    SUPPORTED_DTYPE_NAMES,
    FamilyVerificationSpec,
    canonical_dtype_name,
    compare_family_outputs,
    generate_family_inputs,
    generate_stress_inputs,
    get_family_spec,
    get_op_hook_capability,
    is_serving_hooked,
    register_family_spec,
    register_hook_capability,
    resolve_torch_dtype,
    resolve_verifier_device,
    safe_amplitude_bound_for_dtype,
)

# Optional MoE/FP8 GEMM expansion module seam (registered automatically when present).
with contextlib.suppress(ImportError):
    from gpustack_engine_sentinel.verifier_families import (
        moe_gemm as _moe_gemm,  # type: ignore[import-not-found]  # noqa: F401
    )

__all__ = [
    "CORE_STRESS_PROFILE_NAMES",
    "FP8_DTYPE_NAMES",
    "HOOK_STATUS_NO_PRODUCTION_HOOK",
    "HOOK_STATUS_SERVING_HOOKED",
    "INTEGER_DTYPE_NAMES",
    "LOWP_FLOAT_DTYPE_NAMES",
    "STRESS_PROFILE_NAMES",
    "SUPPORTED_DTYPE_NAMES",
    "FamilyVerificationSpec",
    "canonical_dtype_name",
    "compare_family_outputs",
    "generate_family_inputs",
    "generate_stress_inputs",
    "get_family_spec",
    "get_op_hook_capability",
    "is_serving_hooked",
    "register_family_spec",
    "register_hook_capability",
    "resolve_torch_dtype",
    "resolve_verifier_device",
    "safe_amplitude_bound_for_dtype",
]
