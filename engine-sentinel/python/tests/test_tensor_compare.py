"""Unit tests for op-agnostic tensor_compare utilities."""

from __future__ import annotations

import math
from types import SimpleNamespace
from typing import Any

import pytest

from gpustack_engine_sentinel.tensor_compare import (
    ENV_VERIFY_REQUIRE_GPU,
    canonical_dtype_name,
    compare_outputs,
    resolve_torch_dtype,
    resolve_verifier_device,
    validate_single_tensor_meta,
)


class _FakeTensor:
    def __init__(
        self,
        vals: list[float | int],
        shape: tuple[int, ...],
        dtype: str = "float32",
    ) -> None:
        self._vals = list(vals)
        self.shape = tuple(shape)
        self.dtype = dtype

    def numel(self) -> int:
        n = 1
        for d in self.shape:
            n *= d
        return n


def _make_fake_torch(*, cuda_available: bool = False) -> Any:
    return SimpleNamespace(
        _FakeTensor=_FakeTensor,
        float32="float32",
        float16="float16",
        bfloat16="bfloat16",
        int64="int64",
        int32="int32",
        bool="bool",
        cuda=SimpleNamespace(is_available=lambda: cuda_available),
    )


def test_canonical_dtype_and_resolve_torch_dtype_fail_closed() -> None:
    fake_torch = _make_fake_torch()
    assert canonical_dtype_name("torch.bfloat16") == "bfloat16"
    assert canonical_dtype_name("bf16") == "bfloat16"
    assert canonical_dtype_name("fp8_e4m3fn") == "float8_e4m3fn"
    assert canonical_dtype_name("long") == "int64"
    assert canonical_dtype_name(None) == ""

    assert resolve_torch_dtype(fake_torch, "bf16") == ("bfloat16", "bfloat16")
    assert resolve_torch_dtype(fake_torch, "fp8_e4m3fn") == (
        "float8_e4m3fn",
        "float8_e4m3fn",
    )

    with pytest.raises(ValueError, match="Unsupported tensor dtype"):
        resolve_torch_dtype(fake_torch, "complex128")


def test_resolve_verifier_device_requires_gpu_for_real_torch(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    # Real-like torch (no _FakeTensor) without CUDA MUST fail closed.
    no_gpu = SimpleNamespace(cuda=SimpleNamespace(is_available=lambda: False))
    with pytest.raises(RuntimeError, match="CPU fallback is forbidden"):
        resolve_verifier_device(no_gpu)

    # Fake torch allows CPU unless GPUSTACK_FORGE_VERIFY_REQUIRE_GPU=1.
    fake_cpu = _make_fake_torch(cuda_available=False)
    monkeypatch.delenv(ENV_VERIFY_REQUIRE_GPU, raising=False)
    assert resolve_verifier_device(fake_cpu) == "cpu"

    monkeypatch.setenv(ENV_VERIFY_REQUIRE_GPU, "1")
    with pytest.raises(RuntimeError, match="CPU fallback is forbidden"):
        resolve_verifier_device(fake_cpu)

    fake_gpu = _make_fake_torch(cuda_available=True)
    assert resolve_verifier_device(fake_gpu) == "cuda"


def test_compare_outputs_float_int_pytree_and_error_edges() -> None:
    ref = _FakeTensor([1.0, 2.0, 3.0, 4.0], (2, 2), dtype="bfloat16")
    cand_ok = _FakeTensor([1.001, 1.999, 3.002, 3.998], (2, 2), dtype="bfloat16")
    ok, max_abs, max_rel = compare_outputs(cand_ok, ref, atol=1e-2, rtol=1e-2)
    assert ok is True
    assert max_abs == pytest.approx(0.002, abs=1e-6)
    assert max_rel < 0.01

    # Exceeds tolerance.
    cand_bad = _FakeTensor([1.0, 2.5, 3.0, 4.0], (2, 2), dtype="bfloat16")
    ok_bad, abs_bad, _ = compare_outputs(cand_bad, ref, atol=1e-2, rtol=1e-2)
    assert ok_bad is False
    assert abs_bad == pytest.approx(0.5)

    # Non-finite values fail closed.
    cand_nan = _FakeTensor([1.0, math.nan, 3.0, 4.0], (2, 2), dtype="bfloat16")
    ok_nan, abs_nan, rel_nan = compare_outputs(cand_nan, ref)
    assert ok_nan is False
    assert not math.isfinite(abs_nan) and not math.isfinite(rel_nan)

    # Exact integer matching inside PyTree tuples.
    idx_ref = _FakeTensor([0, 3, 2, 1], (2, 2), dtype="int64")
    idx_ok = _FakeTensor([0, 3, 2, 1], (2, 2), dtype="int64")
    idx_bad = _FakeTensor([0, 2, 2, 1], (2, 2), dtype="int64")
    t_ok, _, _ = compare_outputs(
        (cand_ok, idx_ok),
        (ref, idx_ref),
        expected_dtypes=["bfloat16", "int64"],
    )
    assert t_ok is True
    t_bad, _, _ = compare_outputs(
        (cand_ok, idx_bad),
        (ref, idx_ref),
        expected_dtypes=["bfloat16", "int64"],
    )
    assert t_bad is False

    # Shape / dtype / arity mismatches raise RuntimeError.
    with pytest.raises(RuntimeError, match="shape mismatch"):
        validate_single_tensor_meta(
            _FakeTensor([1.0, 2.0], (1, 2), dtype="bfloat16"), ref
        )
    with pytest.raises(RuntimeError, match="dtype mismatch"):
        validate_single_tensor_meta(
            _FakeTensor([1.0, 2.0, 3.0, 4.0], (2, 2), dtype="float16"),
            ref,
            expected_dtype="bfloat16",
        )
    with pytest.raises(RuntimeError, match="structure mismatch"):
        compare_outputs((cand_ok,), (ref, idx_ref))


def test_future_nvfp4_mxfp_and_vendor_custom_dtypes_are_not_blocked() -> None:
    """Open dtype resolution supports NVFP4, E8M0, and custom vendor dtypes without operator edits."""
    fake_torch = _make_fake_torch()
    assert canonical_dtype_name("nvfp4") == "float4_e2m1fn_x2"
    assert canonical_dtype_name("fp8_e8m0fnu") == "float8_e8m0fnu"
    assert resolve_torch_dtype(fake_torch, "nvfp4") == (
        "float4_e2m1fn_x2",
        "float4_e2m1fn_x2",
    )
    assert resolve_torch_dtype(fake_torch, "vendor_fp6_e3m2") == (
        "vendor_fp6_e3m2",
        "vendor_fp6_e3m2",
    )

    # Packed NVFP4 (float4_e2m1fn_x2) compares exact packed bytes without closed allowlist rejection.
    nvfp4_ref = _FakeTensor([0x12, 0x34, 0x56, 0x78], (2, 2), dtype="float4_e2m1fn_x2")
    nvfp4_ok = _FakeTensor([0x12, 0x34, 0x56, 0x78], (2, 2), dtype="float4_e2m1fn_x2")
    nvfp4_bad = _FakeTensor([0x12, 0x35, 0x56, 0x78], (2, 2), dtype="float4_e2m1fn_x2")
    assert compare_outputs(nvfp4_ok, nvfp4_ref) == (True, 0.0, 0.0)
    assert compare_outputs(nvfp4_bad, nvfp4_ref)[0] is False

    # Future vendor floating-point dtype compares via allclose without operator changes.
    v_ref = _FakeTensor([1.0, 2.0], (1, 2), dtype="vendor_fp6_e3m2")
    v_ok = _FakeTensor([1.001, 2.001], (1, 2), dtype="vendor_fp6_e3m2")
    assert compare_outputs(v_ok, v_ref)[0] is True


@pytest.mark.parametrize(
    ("name", "cand_vals", "ref_vals", "kwargs", "want_ok"),
    [
        (
            "zero_ref_exact_zero_passes",
            [0.0, 0.0, 0.0, 0.0],
            [0.0, 0.0, 0.0, 0.0],
            {"atol": 1e-2, "rtol": 1e-2},
            True,
        ),
        (
            "zero_ref_nonzero_noise_fails_zero_slack",
            [1e-4, 0.0, 0.0, 0.0],
            [0.0, 0.0, 0.0, 0.0],
            {"atol": 1e-2, "rtol": 1e-2},
            False,
        ),
        (
            "low_rms_constant_zero_blocked_by_rms_atol_and_rel_l2",
            [0.0, 0.0, 0.0, 0.0],
            [1e-3, -1e-3, 1e-3, -1e-3],
            {"atol": 1e-2, "rtol": 1e-2},
            False,
        ),
        (
            "low_rms_accurate_candidate_passes",
            [1.005e-3, -0.995e-3, 1.004e-3, -0.996e-3],
            [1e-3, -1e-3, 1e-3, -1e-3],
            {"atol": 1e-2, "rtol": 1e-2},
            True,
        ),
        (
            "flat_atol_still_blocks_constant_zero_via_max_rel_l2",
            [0.0, 0.0, 0.0, 0.0],
            [5e-3, -5e-3, 5e-3, -5e-3],
            {
                "atol": 1e-2,
                "rtol": 1e-2,
                "scale_atol_by_rms": False,
                "max_rel_l2": 0.25,
            },
            False,
        ),
        (
            "opt_out_flat_atol_and_no_rel_l2_preserves_legacy_mode",
            [0.0, 0.0, 0.0, 0.0],
            [5e-3, -5e-3, 5e-3, -5e-3],
            {
                "atol": 1e-2,
                "rtol": 1e-2,
                "scale_atol_by_rms": False,
                "max_rel_l2": None,
            },
            True,
        ),
        (
            "tight_max_rel_l2_rejects_systematic_bias",
            [1.08, 1.08, 1.08, 1.08],
            [1.0, 1.0, 1.0, 1.0],
            {"atol": 0.1, "rtol": 0.1, "max_rel_l2": 0.05},
            False,
        ),
    ],
)
def test_rms_scaled_atol_and_max_rel_l2_degeneracy_guard(
    name: str,
    cand_vals: list[float],
    ref_vals: list[float],
    kwargs: dict[str, Any],
    want_ok: bool,
) -> None:
    del name
    cand = _FakeTensor(cand_vals, (2, 2), dtype="bfloat16")
    ref = _FakeTensor(ref_vals, (2, 2), dtype="bfloat16")
    ok, _max_abs, _max_rel = compare_outputs(cand, ref, **kwargs)
    assert ok is want_ok


def test_per_output_rms_scaling_on_multi_output_pytree_and_invalid_max_rel_l2() -> None:
    # Multi-output PyTree: high-RMS primary branch is exact, low-RMS secondary branch is zeroed -> rejected.
    high_ref = _FakeTensor([10.0, -10.0, 10.0, -10.0], (2, 2), dtype="bfloat16")
    high_cand = _FakeTensor([10.0, -10.0, 10.0, -10.0], (2, 2), dtype="bfloat16")
    low_ref = _FakeTensor([2e-3, -2e-3, 2e-3, -2e-3], (2, 2), dtype="bfloat16")
    low_zero = _FakeTensor([0.0, 0.0, 0.0, 0.0], (2, 2), dtype="bfloat16")
    low_good = _FakeTensor(
        [2.005e-3, -1.995e-3, 2.004e-3, -1.996e-3], (2, 2), dtype="bfloat16"
    )

    bad_ok, _, bad_rel = compare_outputs(
        (high_cand, low_zero), (high_ref, low_ref), atol=1e-2, rtol=1e-2
    )
    assert bad_ok is False
    assert math.isfinite(bad_rel) and bad_rel >= 1.0

    good_ok, _, _ = compare_outputs(
        (high_cand, low_good), (high_ref, low_ref), atol=1e-2, rtol=1e-2
    )
    assert good_ok is True

    with pytest.raises(ValueError, match="max_rel_l2"):
        compare_outputs(high_cand, high_ref, max_rel_l2=-0.1)
    with pytest.raises(ValueError, match="max_rel_l2"):
        compare_outputs(high_cand, high_ref, max_rel_l2=float("nan"))


def test_finite_zero_ref_mismatch_returns_finite_max_rel_and_fp8_outlier_passes() -> (
    None
):
    # Finite mismatch on all-zero reference fails with FINITE max_rel (never inf).
    z_ref = _FakeTensor([0.0, 0.0, 0.0, 0.0], (2, 2), dtype="bfloat16")
    z_cand = _FakeTensor([1e-4, 0.0, 0.0, 0.0], (2, 2), dtype="bfloat16")
    ok, max_abs, max_rel = compare_outputs(z_cand, z_ref, atol=1e-2, rtol=1e-2)
    assert ok is False
    assert max_abs == pytest.approx(1e-4)
    assert math.isfinite(max_rel) and max_rel > 0.0

    # Passing FP8 tensor with 1/200 (0.5% < 1%) zero-ref outlier returns (True, finite, finite).
    n = 200
    fp8_ref_vals = [0.08] * n
    fp8_cand_vals = [0.08] * n
    fp8_ref_vals[0] = 0.0
    fp8_cand_vals[0] = 0.005  # > tol_atol at abs_ref == 0.0, within 1% outlier budget
    fp8_ref = _FakeTensor(fp8_ref_vals, (n,), dtype="float8_e4m3fn")
    fp8_cand = _FakeTensor(fp8_cand_vals, (n,), dtype="float8_e4m3fn")
    fp8_ok, fp8_abs, fp8_rel = compare_outputs(fp8_cand, fp8_ref, atol=1e-2, rtol=1e-2)
    assert fp8_ok is True
    assert math.isfinite(fp8_abs) and math.isfinite(fp8_rel)


def test_subnormal_ulp_floor_for_fp8_tiny_and_fp16_underflow() -> None:
    # 1. float8_e4m3fn under tiny_1_16x (RMS ~ 0.04): 1 subnormal ULP (2^-9) passes.
    ulp_fp8 = 2.0**-9
    fp8_ref = _FakeTensor([0.04, -0.04, 0.04, -0.04], (2, 2), dtype="float8_e4m3fn")
    fp8_cand = _FakeTensor(
        [0.04 + ulp_fp8, -0.04 - ulp_fp8, 0.04 + ulp_fp8, -0.04],
        (2, 2),
        dtype="float8_e4m3fn",
    )
    ok_fp8, _, _ = compare_outputs(fp8_cand, fp8_ref, atol=1e-2, rtol=1e-2)
    assert ok_fp8 is True

    # 2. float16 subnormal underflow against FP32 ref (2e-8 < 2^-25): bit-exact 0.0 passes.
    fp16_ref = _FakeTensor([2e-8, -2e-8, 1.5e-8, -1.5e-8], (2, 2), dtype="float32")
    fp16_cand = _FakeTensor([0.0, 0.0, 0.0, 0.0], (2, 2), dtype="float16")
    # validate_single_tensor_meta compares canonical dtype; pass matching dtype for unit test.
    fp16_ref_same = _FakeTensor([2e-8, -2e-8, 1.5e-8, -1.5e-8], (2, 2), dtype="float16")
    ok_u, _, _ = compare_outputs(fp16_cand, fp16_ref_same, atol=1e-2, rtol=1e-2)
    assert ok_u is True
    del fp16_ref

    # 3. Low-RMS float16 branch (RMS = 1e-3 >> 4 * 2^-24) still rejects constant-zero output.
    low_fp16_ref = _FakeTensor([1e-3, -1e-3, 1e-3, -1e-3], (2, 2), dtype="float16")
    low_fp16_zero = _FakeTensor([0.0, 0.0, 0.0, 0.0], (2, 2), dtype="float16")
    ok_low, _, _ = compare_outputs(low_fp16_zero, low_fp16_ref, atol=1e-2, rtol=1e-2)
    assert ok_low is False


def test_uniform_large_tensor_uses_true_rms_across_pure_python_and_vectorized_paths(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    import sys

    from gpustack_engine_sentinel.tensor_compare import _effective_rms_atol

    n = 10_000
    # True RMS of N=10,000 ones is 1.0 (ref_norm = 100.0, NOT max/sqrt(N) = 0.01).
    assert _effective_rms_atol(
        1e-2,
        scale_atol_by_rms=True,
        ref_norm=100.0,
        finite_count=n,
        cand_dtype="bfloat16",
    ) == pytest.approx(1e-2)

    # 1. Pure-Python path: with rtol=0.0, diff=0.008 passes iff tol_atol == 1e-2 (true RMS == 1.0).
    ref_py = _FakeTensor([1.0] * n, (n,), dtype="bfloat16")
    cand_py = _FakeTensor([1.008] * n, (n,), dtype="bfloat16")
    ok_py, abs_py, _ = compare_outputs(cand_py, ref_py, atol=1e-2, rtol=0.0)
    assert ok_py is True
    assert abs_py == pytest.approx(0.008, abs=1e-6)

    # 2. Vectorized torch path via a lightweight real-Tensor-like stub (no _vals attribute).
    class _VecTensor:
        def __init__(self, data: list[float | bool], dtype: str = "bfloat16") -> None:
            self._data = list(data)
            self.shape = (len(self._data),)
            self.dtype = dtype

        def numel(self) -> int:
            return len(self._data)

        def detach(self) -> _VecTensor:
            return self

        def float(self) -> _VecTensor:
            return _VecTensor([float(v) for v in self._data], dtype="float32")

        def reshape(self, _dim: int) -> _VecTensor:
            return self

        def abs(self) -> _VecTensor:
            return _VecTensor([abs(float(v)) for v in self._data], dtype=self.dtype)

        def max(self) -> _VecTensor:
            return _VecTensor([max(float(v) for v in self._data)], dtype=self.dtype)

        def sum(self) -> _VecTensor:
            return _VecTensor([sum(float(v) for v in self._data)], dtype=self.dtype)

        def all(self) -> _VecTensor:
            return _VecTensor([all(bool(v) for v in self._data)], dtype="bool")

        def any(self) -> _VecTensor:
            return _VecTensor([any(bool(v) for v in self._data)], dtype="bool")

        def item(self) -> float | bool:
            return self._data[0]

        def clamp(self, **kwargs: float) -> _VecTensor:
            lo = float(kwargs["min"])
            return _VecTensor([max(float(v), lo) for v in self._data], dtype=self.dtype)

        def __sub__(self, other: _VecTensor | float) -> _VecTensor:
            if isinstance(other, _VecTensor):
                return _VecTensor(
                    [
                        float(a) - float(b)
                        for a, b in zip(self._data, other._data, strict=True)
                    ],
                    dtype=self.dtype,
                )
            return _VecTensor(
                [float(a) - float(other) for a in self._data], dtype=self.dtype
            )

        def __add__(self, other: _VecTensor | float) -> _VecTensor:
            if isinstance(other, _VecTensor):
                return _VecTensor(
                    [
                        float(a) + float(b)
                        for a, b in zip(self._data, other._data, strict=True)
                    ],
                    dtype=self.dtype,
                )
            return _VecTensor(
                [float(a) + float(other) for a in self._data], dtype=self.dtype
            )

        def __radd__(self, other: float) -> _VecTensor:
            return self.__add__(other)

        def __mul__(self, other: _VecTensor | float) -> _VecTensor:
            if isinstance(other, _VecTensor):
                return _VecTensor(
                    [
                        float(a) * float(b)
                        for a, b in zip(self._data, other._data, strict=True)
                    ],
                    dtype=self.dtype,
                )
            return _VecTensor(
                [float(a) * float(other) for a in self._data], dtype=self.dtype
            )

        def __rmul__(self, other: float) -> _VecTensor:
            return self.__mul__(other)

        def __truediv__(self, other: _VecTensor | float) -> _VecTensor:
            if isinstance(other, _VecTensor):
                return _VecTensor(
                    [
                        float(a) / float(b)
                        for a, b in zip(self._data, other._data, strict=True)
                    ],
                    dtype=self.dtype,
                )
            return _VecTensor(
                [float(a) / float(other) for a in self._data], dtype=self.dtype
            )

        def __le__(self, other: _VecTensor | float) -> _VecTensor:
            if isinstance(other, _VecTensor):
                return _VecTensor(
                    [
                        float(a) <= float(b)
                        for a, b in zip(self._data, other._data, strict=True)
                    ],
                    dtype="bool",
                )
            return _VecTensor(
                [float(a) <= float(other) for a in self._data], dtype="bool"
            )

        def __gt__(self, other: float) -> _VecTensor:
            return _VecTensor(
                [float(a) > float(other) for a in self._data], dtype="bool"
            )

        def __and__(self, other: _VecTensor) -> _VecTensor:
            return _VecTensor(
                [
                    bool(a) and bool(b)
                    for a, b in zip(self._data, other._data, strict=True)
                ],
                dtype="bool",
            )

        def __or__(self, other: _VecTensor) -> _VecTensor:
            return _VecTensor(
                [
                    bool(a) or bool(b)
                    for a, b in zip(self._data, other._data, strict=True)
                ],
                dtype="bool",
            )

    vec_torch = SimpleNamespace(
        Tensor=_VecTensor,
        isneginf=lambda t: _VecTensor(
            [v == float("-inf") for v in t._data], dtype="bool"
        ),
        isfinite=lambda t: _VecTensor(
            [math.isfinite(float(v)) for v in t._data], dtype="bool"
        ),
        zeros_like=lambda t: _VecTensor([0.0] * len(t._data), dtype=t.dtype),
        where=lambda cond, a, b: _VecTensor(
            [
                av if bool(cv) else bv
                for cv, av, bv in zip(cond._data, a._data, b._data, strict=True)
            ],
            dtype=a.dtype,
        ),
        linalg=SimpleNamespace(
            vector_norm=lambda t: _VecTensor(
                [math.sqrt(sum(float(v) * float(v) for v in t._data))], dtype="float32"
            )
        ),
    )
    monkeypatch.setitem(sys.modules, "torch", vec_torch)
    ref_vec = _VecTensor([1.0] * n, dtype="bfloat16")
    cand_vec = _VecTensor([1.008] * n, dtype="bfloat16")
    ok_vec, abs_vec, _ = compare_outputs(cand_vec, ref_vec, atol=1e-2, rtol=0.0)
    assert ok_vec is True
    assert abs_vec == pytest.approx(0.008, abs=1e-6)

    # 3. Vectorized torch path also honors quantized_inputs=True vs False consistently.
    n_q = 256
    base_ref = [0.01296 * math.sin(0.37 * i + 0.1) * math.sqrt(2.0) for i in range(n_q)]
    noise_q = [0.00055 * math.cos(1.13 * i + 0.4) * math.sqrt(2.0) for i in range(n_q)]
    cand_q = [r + d for r, d in zip(base_ref, noise_q, strict=True)]
    ok_q_off, _, _ = compare_outputs(
        _VecTensor(cand_q, dtype="bfloat16"),
        _VecTensor(base_ref, dtype="bfloat16"),
        quantized_inputs=False,
    )
    ok_q_on, _, _ = compare_outputs(
        _VecTensor(cand_q, dtype="bfloat16"),
        _VecTensor(base_ref, dtype="bfloat16"),
        quantized_inputs=True,
    )
    assert ok_q_off is False
    assert ok_q_on is True

    # 4. Vectorized torch path scales quantized-tier atol by ref_rms on high-RMS stress profiles
    #    while keeping max_rel_l2 degeneracy guard active and strict tiers capped at 1.0.
    from gpustack_engine_sentinel.dtype_quant_registry import TIER_QUANT_8BIT

    hi_ref = [
        0.0 if i < 15 else (1800.0 if i % 2 == 0 else -1800.0) for i in range(100)
    ]
    hi_cand = [
        25.0 if i < 15 else (hi_ref[i] + (25.0 if i % 3 == 0 else -20.0))
        for i in range(100)
    ]
    ok_hi_q, max_abs_hi_q, max_rel_hi_q = compare_outputs(
        _VecTensor(hi_cand, dtype="bfloat16"),
        _VecTensor(hi_ref, dtype="bfloat16"),
        precision_tier=TIER_QUANT_8BIT,
    )
    assert ok_hi_q is True
    assert max_abs_hi_q == pytest.approx(25.0)
    assert max_rel_hi_q == pytest.approx(0.0)

    # Systematic drift inside upscaled elementwise tol still trips max_rel_l2.
    hi_drift = [0.0 if i < 15 else (hi_ref[i] + 200.0) for i in range(100)]
    ok_hi_drift, _, max_rel_hi_drift = compare_outputs(
        _VecTensor(hi_drift, dtype="bfloat16"),
        _VecTensor(hi_ref, dtype="bfloat16"),
        precision_tier=TIER_QUANT_8BIT,
    )
    assert ok_hi_drift is False
    assert max_rel_hi_drift > 0.10

    ok_hi_strict, _, _ = compare_outputs(
        _VecTensor(hi_cand, dtype="bfloat16"),
        _VecTensor(hi_ref, dtype="bfloat16"),
        atol=1e-2,
        rtol=1e-2,
    )
    assert ok_hi_strict is False


def _build_h200_w8a8_profile(
    n: int = 4096,
    *,
    target_rms: float = 0.01296,
    target_rel_l2: float = 0.0425,
    peak_outlier: float = 0.00220,
) -> tuple[list[float], list[float]]:
    """Build deterministic BF16 reference/candidate vectors matching the live H200 W8A8 profile."""
    raw_ref = [math.sin(0.73 * i + 0.25) + 0.35 * math.cos(1.91 * i) for i in range(n)]
    ref_rms_raw = math.sqrt(sum(v * v for v in raw_ref) / n)
    ref_vals = [v * (target_rms / ref_rms_raw) for v in raw_ref]

    # Build zero-mean orthogonal-ish quantization noise with realistic tail peak (~0.00220).
    raw_err = [math.sin(2.41 * i + 0.7) * math.cos(0.53 * i + 0.3) for i in range(n)]
    # Scale body to target_rel_l2 while placing a controlled peak outlier matching max_abs.
    ref_norm = math.sqrt(sum(v * v for v in ref_vals))
    err_norm_raw = math.sqrt(sum(v * v for v in raw_err))
    err_vals = [v * (target_rel_l2 * ref_norm / err_norm_raw) for v in raw_err]
    err_vals[0] = peak_outlier
    cand_vals = [r + e for r, e in zip(ref_vals, err_vals, strict=True)]
    return cand_vals, ref_vals


@pytest.mark.parametrize(
    ("case_name", "cand_mode", "kwargs", "want_ok"),
    [
        (
            "h200_w8a8_profile_passes_with_quantized_inputs",
            "h200_w8a8",
            {"quantized_inputs": True},
            True,
        ),
        (
            "h200_w8a8_profile_rejected_without_quantized_inputs",
            "h200_w8a8",
            {"quantized_inputs": False},
            False,
        ),
        (
            "explicit_tighter_atol_rtol_enforced_even_with_quantized_inputs",
            "h200_w8a8",
            {"atol": 1e-3, "rtol": 1e-3, "quantized_inputs": True},
            False,
        ),
        (
            "explicit_tighter_rtol_only_enforced_with_quantized_inputs",
            "h200_w8a8",
            {"atol": 1e-2, "rtol": 1e-3, "quantized_inputs": True},
            False,
        ),
        (
            "buggy_kernel_rel_l2_0p15_rejected_with_quantized_inputs",
            "rel_l2_0p15",
            {"quantized_inputs": True},
            False,
        ),
        (
            "buggy_kernel_cos_0p98_rejected_with_quantized_inputs",
            "cos_0p98",
            {"quantized_inputs": True},
            False,
        ),
        (
            "degenerate_zero_output_rejected_with_quantized_inputs",
            "zeros",
            {"quantized_inputs": True},
            False,
        ),
        (
            "degenerate_constant_output_rejected_with_quantized_inputs",
            "constant",
            {"quantized_inputs": True},
            False,
        ),
        (
            "nan_output_rejected_with_quantized_inputs",
            "nan",
            {"quantized_inputs": True},
            False,
        ),
        (
            "zero_ref_nonzero_noise_rejected_with_quantized_inputs",
            "zero_ref_noise",
            {"quantized_inputs": True},
            False,
        ),
    ],
)
def test_quantized_input_parity_profile_and_bug_guards(
    case_name: str,
    cand_mode: str,
    kwargs: dict[str, Any],
    want_ok: bool,
) -> None:
    del case_name
    cand_w8a8, ref_vals = _build_h200_w8a8_profile()
    n = len(ref_vals)

    if cand_mode == "h200_w8a8":
        cand_vals = cand_w8a8
        # Verify the synthetic fixture faithfully matches the empirical H200 W8A8 measurements.
        ref_norm = math.sqrt(sum(r * r for r in ref_vals))
        diff_norm = math.sqrt(
            sum((c - r) ** 2 for c, r in zip(cand_vals, ref_vals, strict=True))
        )
        dot = sum(c * r for c, r in zip(cand_vals, ref_vals, strict=True))
        cand_norm = math.sqrt(sum(c * c for c in cand_vals))
        assert ref_norm / math.sqrt(n) == pytest.approx(0.01296, rel=1e-3)
        assert diff_norm / ref_norm == pytest.approx(0.0425, abs=0.005)
        assert dot / (cand_norm * ref_norm) == pytest.approx(0.9991, abs=0.0005)
        assert max(
            abs(c - r) for c, r in zip(cand_vals, ref_vals, strict=True)
        ) == pytest.approx(0.00220, abs=1e-4)
    elif cand_mode == "rel_l2_0p15":
        cand_vals, ref_vals = _build_h200_w8a8_profile(
            target_rel_l2=0.15, peak_outlier=0.0020
        )
    elif cand_mode == "cos_0p98":
        # Rotate ref by angle theta where cos(theta) = 0.98 using an orthogonal component.
        ortho = [ref_vals[(i + 1) % n] for i in range(n)]
        dot_or = sum(o * r for o, r in zip(ortho, ref_vals, strict=True))
        rr = sum(r * r for r in ref_vals)
        ortho = [o - (dot_or / rr) * r for o, r in zip(ortho, ref_vals, strict=True)]
        o_norm = math.sqrt(sum(o * o for o in ortho))
        r_norm = math.sqrt(rr)
        theta = math.acos(0.98)
        cand_vals = [
            math.cos(theta) * r + math.sin(theta) * (r_norm / o_norm) * o
            for r, o in zip(ref_vals, ortho, strict=True)
        ]
    elif cand_mode == "zeros":
        cand_vals = [0.0] * n
    elif cand_mode == "constant":
        cand_vals = [0.01296] * n
    elif cand_mode == "nan":
        cand_vals = list(cand_w8a8)
        cand_vals[17] = float("nan")
    elif cand_mode == "zero_ref_noise":
        ref_vals = [0.0] * 64
        cand_vals = [1e-4] + [0.0] * 63
        n = 64
    else:
        raise AssertionError(f"Unhandled mode {cand_mode!r}")

    ok, _max_abs, _max_rel = compare_outputs(
        _FakeTensor(cand_vals, (1, n), dtype="bfloat16"),
        _FakeTensor(ref_vals, (1, n), dtype="bfloat16"),
        **kwargs,
    )
    assert ok is want_ok


def test_quantized_inputs_pytree_propagation_and_fp8_output_cosine_preserved() -> None:
    cand_w8a8, ref_vals = _build_h200_w8a8_profile(n=256)
    bf16_cand = _FakeTensor(cand_w8a8, (1, 256), dtype="bfloat16")
    bf16_ref = _FakeTensor(ref_vals, (1, 256), dtype="bfloat16")
    idx_ref = _FakeTensor([0, 3, 2, 1], (2, 2), dtype="int64")
    idx_ok = _FakeTensor([0, 3, 2, 1], (2, 2), dtype="int64")
    idx_bad = _FakeTensor([0, 2, 2, 1], (2, 2), dtype="int64")

    # Multi-output PyTree propagates quantized_inputs to float leaves while keeping int exact.
    ok_tree, _, _ = compare_outputs(
        (bf16_cand, idx_ok),
        (bf16_ref, idx_ref),
        expected_dtypes=["bfloat16", "int64"],
        quantized_inputs=True,
    )
    assert ok_tree is True
    bad_tree, _, _ = compare_outputs(
        (bf16_cand, idx_bad),
        (bf16_ref, idx_ref),
        expected_dtypes=["bfloat16", "int64"],
        quantized_inputs=True,
    )
    assert bad_tree is False

    # FP8 output + quantized_inputs keeps the stricter 0.998 cosine threshold (rejects cos=0.996).
    n = 256
    fp8_ref = [math.sin(0.5 * i + 0.2) for i in range(n)]
    ortho = [fp8_ref[(i + 1) % n] for i in range(n)]
    dot_or = sum(o * r for o, r in zip(ortho, fp8_ref, strict=True))
    rr = sum(r * r for r in fp8_ref)
    ortho = [o - (dot_or / rr) * r for o, r in zip(ortho, fp8_ref, strict=True)]
    scale = math.sqrt(rr) / math.sqrt(sum(o * o for o in ortho))
    theta = math.acos(0.996)
    fp8_cand = [
        math.cos(theta) * r + math.sin(theta) * scale * o
        for r, o in zip(fp8_ref, ortho, strict=True)
    ]
    ok_fp8, _, _ = compare_outputs(
        _FakeTensor(fp8_cand, (n,), dtype="float8_e4m3fn"),
        _FakeTensor(fp8_ref, (n,), dtype="float8_e4m3fn"),
        quantized_inputs=True,
    )
    assert ok_fp8 is False


def _parse_golden_floats(raw_vals: list[Any]) -> list[float]:
    out: list[float] = []
    for item in raw_vals:
        if isinstance(item, str):
            low = item.strip().lower()
            if low == "nan":
                out.append(float("nan"))
            elif low in ("inf", "+inf"):
                out.append(float("inf"))
            elif low == "-inf":
                out.append(float("-inf"))
            else:
                out.append(float(item))
        else:
            out.append(float(item))
    return out


def test_parity_contracts_v1_sha256_and_declarative_registries() -> None:
    """Lock byte-identical SHA-256 and full schema alignment against parity_contracts_v1.json."""
    import hashlib
    import json
    from pathlib import Path

    from gpustack_engine_sentinel import dtype_quant_registry as reg

    tests_dir = Path(__file__).resolve().parent
    fixture_path = tests_dir / "fixtures" / "parity_contracts_v1.json"
    registry_path = (
        tests_dir.parent / "gpustack_engine_sentinel" / "dtype_quant_registry.py"
    )

    assert (
        hashlib.sha256(registry_path.read_bytes()).hexdigest()
        == "64c6d8da2e11c56d6bb4a0ac2ed433781418923ac037251138dad063c71f329c"
    )
    assert (
        hashlib.sha256(fixture_path.read_bytes()).hexdigest()
        == "8f0ef5daf22853f4683ec9d9edfa13fe4bc050adde42e4b7b1531e1c4f3f9694"
    )

    doc = json.loads(fixture_path.read_text(encoding="utf-8"))
    assert doc["schemaVersion"] == "forgevo-parity-golden/v1"

    assert len(reg.DTYPE_PROFILE_REGISTRY) == 16
    assert set(doc["dtypeProfiles"].keys()) == set(reg.DTYPE_PROFILE_REGISTRY.keys())
    for name, expected_prof in doc["dtypeProfiles"].items():
        actual_prof = reg.DTYPE_PROFILE_REGISTRY[name].to_dict()
        for k, v in expected_prof.items():
            assert actual_prof[k] == v, f"dtypeProfile {name}.{k}"

    assert len(reg.QUANT_FORMAT_REGISTRY) == 35
    assert set(doc["quantFormats"].keys()) == set(reg.QUANT_FORMAT_REGISTRY.keys())
    for name, expected_qfmt in doc["quantFormats"].items():
        actual_qfmt = reg.QUANT_FORMAT_REGISTRY[name].to_dict()
        for k, v in expected_qfmt.items():
            assert actual_qfmt[k] == v, f"quantFormat {name}.{k}"

    assert len(reg.PRECISION_TIER_REGISTRY) == 10
    assert set(doc["precisionTiers"].keys()) == set(reg.PRECISION_TIER_REGISTRY.keys())
    for name, expected_tier in doc["precisionTiers"].items():
        actual_tier = reg.PRECISION_TIER_REGISTRY[name].to_dict()
        for k, v in expected_tier.items():
            assert actual_tier[k] == v, f"precisionTier {name}.{k}"

    assert len(reg.DIRECT_ENGINE_ANCHOR_BOUNDS_REGISTRY) == 10
    assert set(doc["directEngineAnchorBounds"].keys()) == set(
        reg.DIRECT_ENGINE_ANCHOR_BOUNDS_REGISTRY.keys()
    )
    for name, expected_anchor in doc["directEngineAnchorBounds"].items():
        actual_anchor = reg.DIRECT_ENGINE_ANCHOR_BOUNDS_REGISTRY[name].to_dict()
        for k, v in expected_anchor.items():
            assert actual_anchor[k] == v, f"directEngineAnchorBounds {name}.{k}"

    policy = doc["dualReferencePolicy"]
    assert policy["sigmaConfidence"] == reg.DUAL_REFERENCE_SIGMA_CONFIDENCE
    assert policy["minStatMargin"] == reg.DUAL_REFERENCE_MIN_STAT_MARGIN
    assert policy["maxStatMargin"] == reg.DUAL_REFERENCE_MAX_STAT_MARGIN
    assert policy["outUlpMultiplier"] == reg.DUAL_REFERENCE_OUT_ULP_MULTIPLIER


def test_parity_contracts_v1_executes_all_14_golden_test_vectors() -> None:
    """Execute every cross-repo golden testVector in parity_contracts_v1.json."""
    import json
    from pathlib import Path

    from gpustack_engine_sentinel import dtype_quant_registry as reg
    from gpustack_engine_sentinel.tensor_compare import compare_outputs_dual_reference

    fixture_path = (
        Path(__file__).resolve().parent / "fixtures" / "parity_contracts_v1.json"
    )
    doc = json.loads(fixture_path.read_text(encoding="utf-8"))
    vectors = doc["testVectors"]
    assert len(vectors) == 14

    for vec in vectors:
        checker = vec["checker"]
        expected = vec.get("expected", {})

        if checker == "rms_rel_l2":
            cand_vals = _parse_golden_floats(vec["candidate"]["values"])
            ref_vals = _parse_golden_floats(vec["reference"]["values"])
            cand = _FakeTensor(cand_vals, (len(cand_vals),), dtype="bfloat16")
            ref = _FakeTensor(ref_vals, (len(ref_vals),), dtype="bfloat16")
            ok, _max_abs, _max_rel = compare_outputs(cand, ref)
            assert ok is expected["passed"], vec["id"]

        elif checker == "tier_and_rms_rel_l2":
            tier = reg.resolve_precision_tier(
                quant_format=vec.get("quantFormat"),
                inputs=vec.get("inputs", ()),
                output_dtype=vec.get("outputDtype"),
            )
            assert tier.tier_id == expected["precisionTier"], vec["id"]
            if "maxRelL2" in expected:
                assert tier.max_rel_l2 == pytest.approx(expected["maxRelL2"]), vec["id"]

            cand_vals = _parse_golden_floats(vec["candidate"]["values"])
            ref_vals = _parse_golden_floats(vec["reference"]["values"])
            out_dt = vec.get("outputDtype") or "bfloat16"
            cand = _FakeTensor(cand_vals, (len(cand_vals),), dtype=out_dt)
            ref = _FakeTensor(ref_vals, (len(ref_vals),), dtype=out_dt)
            ok, _max_abs, _max_rel = compare_outputs(cand, ref, precision_tier=tier)
            assert ok is expected["passed"], vec["id"]

        elif checker == "dual_reference":
            tier = reg.get_precision_tier(vec["precisionTier"])
            out_dt = vec.get("outputDtype") or "bfloat16"
            cand_vals = _parse_golden_floats(vec["candidate"]["values"])
            stock_vals = _parse_golden_floats(vec["stock"]["values"])
            fp32_vals = _parse_golden_floats(vec["fp32Reference"]["values"])
            cand = _FakeTensor(cand_vals, (len(cand_vals),), dtype=out_dt)
            stock = _FakeTensor(stock_vals, (len(stock_vals),), dtype=out_dt)
            fp32_ref = _FakeTensor(fp32_vals, (len(fp32_vals),), dtype="float32")
            ok, _max_abs, _max_rel, errs = compare_outputs_dual_reference(
                cand,
                stock,
                fp32_ref,
                precision_tier=tier,
                num_quant_blocks=int(vec["numQuantBlocks"]),
                output_dtype=out_dt,
            )
            assert ok is expected["passed"], f"{vec['id']}: errs={errs}"
            for exp_code in expected.get("errorCodes", ()):
                mapped = exp_code.replace("EVAL_", "VERIFIER_")
                assert any(mapped in e for e in errs), (
                    f"{vec['id']}: expected {mapped} in {errs}"
                )

        elif checker == "e8m0_decode":
            decoded = [reg.decode_e8m0_byte(b) for b in vec["bytes"]]
            assert [math.isnan(v) for v in decoded] == expected["isNaN"], vec["id"]
            assert decoded[0] == pytest.approx(expected["u0Exact"]), vec["id"]
            assert decoded[1] == pytest.approx(expected["u127Exact"]), vec["id"]

        elif checker == "quantize_scalar":
            res = reg.quantize_scalar_to_profile(float(vec["input"]), vec["dtype"])
            assert res == expected["value"], vec["id"]
            assert (math.copysign(1.0, res) < 0.0) is expected["signBitNegative"], vec[
                "id"
            ]

        elif checker == "arch_legality":
            for chk in vec["checks"]:
                manu = chk["manufacturer"]
                arch = chk["arch"]
                if "dtype" in chk:
                    allow_sw = bool(chk.get("allowSoftwareDequant", True))
                    if chk["legal"]:
                        reg.validate_dtype_arch_legality(
                            chk["dtype"],
                            arch,
                            manufacturer=manu,
                            allow_software_dequant=allow_sw,
                        )
                    else:
                        with pytest.raises(ValueError):
                            reg.validate_dtype_arch_legality(
                                chk["dtype"],
                                arch,
                                manufacturer=manu,
                                allow_software_dequant=allow_sw,
                            )
                else:
                    qspec = reg.require_quant_format_spec(chk["format"])
                    assert (
                        qspec.arch_support_predicate(
                            manu, reg.normalize_gpu_arch(manu, arch)
                        )
                        is chk["legal"]
                    ), chk
        else:
            raise AssertionError(f"Unhandled golden testVector checker {checker!r}")


def test_dual_reference_and_registry_coverage_edges(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Cover PyTree, NaN/Inf, cosine-only failure, precision_tier strings, and registry APIs."""
    import sys

    from gpustack_engine_sentinel import dtype_quant_registry as reg
    from gpustack_engine_sentinel.tensor_compare import (
        DTYPE_MIN_SUBNORMAL_ULP,
        compare_outputs_dual_reference,
        is_discrete_or_packed_dtype,
    )

    assert DTYPE_MIN_SUBNORMAL_ULP["float8_e4m3fn"] == pytest.approx(2.0**-9)
    assert is_discrete_or_packed_dtype("float4_e2m1fn_x2") is True
    assert is_discrete_or_packed_dtype("float8_e8m0fnu") is True
    assert is_discrete_or_packed_dtype("bfloat16") is False

    # String precision_tier and unknown tier error
    ref = _FakeTensor([1.0, 1.0, 1.0, 1.0], (2, 2), dtype="bfloat16")
    cand = _FakeTensor([1.06, 0.94, 1.06, 0.94], (2, 2), dtype="bfloat16")
    assert compare_outputs(cand, ref, precision_tier="quant_8bit")[0] is True
    with pytest.raises(ValueError, match="UNKNOWN_PRECISION_TIER"):
        compare_outputs(cand, ref, precision_tier="no_such_tier")

    # All-NaN / partial-NaN reference rejected in both compare_outputs and dual_reference
    all_nan = _FakeTensor([math.nan, math.nan], (2,), dtype="bfloat16")
    part_nan = _FakeTensor([math.nan, 1.0], (2,), dtype="bfloat16")
    neg_inf = _FakeTensor([1.0, float("-inf")], (2,), dtype="bfloat16")
    assert compare_outputs(all_nan, all_nan) == (False, float("inf"), float("inf"))
    assert compare_outputs(part_nan, part_nan) == (False, float("inf"), float("inf"))
    assert compare_outputs(neg_inf, neg_inf) == (True, 0.0, 0.0)

    ok_an, _, _, errs_an = compare_outputs_dual_reference(
        all_nan,
        all_nan,
        all_nan,
        precision_tier="quant_4bit_nvfp4",
        num_quant_blocks=64,
    )
    assert ok_an is False and any(
        "VERIFIER_PARITY_ALL_NAN_REFERENCE" in e for e in errs_an
    )

    ok_pn, _, _, errs_pn = compare_outputs_dual_reference(
        part_nan,
        part_nan,
        part_nan,
        precision_tier="quant_4bit_nvfp4",
        num_quant_blocks=64,
    )
    assert ok_pn is False and any("VERIFIER_PARITY_NAN_REFERENCE" in e for e in errs_pn)

    ok_sn, _, _, errs_sn = compare_outputs_dual_reference(
        _FakeTensor([1.0, 1.0], (2,), dtype="bfloat16"),
        all_nan,
        _FakeTensor([1.0, 1.0], (2,), dtype="float32"),
        precision_tier="quant_4bit_nvfp4",
        num_quant_blocks=64,
    )
    assert ok_sn is False and any(
        "VERIFIER_PARITY_ALL_NAN_REFERENCE" in e for e in errs_sn
    )

    ok_spn, _, _, errs_spn = compare_outputs_dual_reference(
        _FakeTensor([1.0, 1.0], (2,), dtype="bfloat16"),
        part_nan,
        _FakeTensor([1.0, 1.0], (2,), dtype="float32"),
        precision_tier="quant_4bit_nvfp4",
        num_quant_blocks=64,
    )
    assert ok_spn is False and any(
        "VERIFIER_PARITY_NAN_REFERENCE" in e for e in errs_spn
    )

    ok_nf, _, _, errs_nf = compare_outputs_dual_reference(
        _FakeTensor([1.0, float("inf")], (2,), dtype="bfloat16"),
        _FakeTensor([1.0, 1.0], (2,), dtype="bfloat16"),
        _FakeTensor([1.0, 1.0], (2,), dtype="float32"),
        precision_tier="quant_4bit_nvfp4",
        num_quant_blocks=64,
    )
    assert ok_nf is False and any(
        "VERIFIER_PARITY_NONFINITE_MISMATCH" in e for e in errs_nf
    )

    # Matching -inf passes dual reference
    ok_ni, _, _, errs_ni = compare_outputs_dual_reference(
        neg_inf,
        neg_inf,
        neg_inf,
        precision_tier="quant_4bit_nvfp4",
        num_quant_blocks=64,
    )
    assert ok_ni is True and errs_ni == []

    # Cosine-only degradation triggers VERIFIER_DUAL_REF_COSINE_EXCEEDED
    fp32_c = _FakeTensor([1.0, 0.0, 0.0, 0.0], (4,), dtype="float32")
    stock_c = _FakeTensor([1.0, 0.0, 0.0, 0.0], (4,), dtype="bfloat16")
    # Small orthogonal tilt: rel_l2 = 0.02, stock_rel_l2 = 0.0, cand_cos ~ 0.9998 < min_cos ~ 0.99988
    cand_tilt = _FakeTensor([1.0, 0.02, 0.0, 0.0], (4,), dtype="bfloat16")
    ok_cos, _, _, errs_cos = compare_outputs_dual_reference(
        cand_tilt,
        stock_c,
        fp32_c,
        precision_tier="quant_4bit_nvfp4",
        num_quant_blocks=4_194_304,
        output_dtype="bfloat16",
    )
    assert ok_cos is False
    assert any("VERIFIER_DUAL_REF_COSINE_EXCEEDED" in e for e in errs_cos)

    # PyTree, empty, and discrete dual reference branches
    empty_t = _FakeTensor([], (0,), dtype="bfloat16")
    assert compare_outputs_dual_reference(
        empty_t, empty_t, empty_t, precision_tier="quant_4bit_nvfp4"
    ) == (True, 0.0, 0.0, [])
    idx_ok = _FakeTensor([1, 2], (2,), dtype="int32")
    idx_bad = _FakeTensor([1, 3], (2,), dtype="int32")
    assert (
        compare_outputs_dual_reference(
            (neg_inf, idx_ok),
            (neg_inf, idx_ok),
            (neg_inf, idx_ok),
            precision_tier="quant_4bit_nvfp4",
        )[0]
        is True
    )
    assert (
        compare_outputs_dual_reference(
            (neg_inf, idx_bad),
            (neg_inf, idx_ok),
            (neg_inf, idx_ok),
            precision_tier="quant_4bit_nvfp4",
        )[0]
        is False
    )
    with pytest.raises(RuntimeError, match="structure mismatch"):
        compare_outputs_dual_reference(
            (neg_inf,),
            (neg_inf, idx_ok),
            (neg_inf, idx_ok),
            precision_tier="quant_4bit_nvfp4",
        )
    with pytest.raises(RuntimeError, match="shape mismatch"):
        compare_outputs_dual_reference(
            neg_inf,
            neg_inf,
            _FakeTensor([1.0], (1,), dtype="float32"),
            precision_tier="quant_4bit_nvfp4",
        )

    # Torch-like tensor path in compare_outputs_dual_reference
    class _TorchStub:
        def __init__(self, vals: list[float], dtype: str) -> None:
            self._d = vals
            self.shape = (len(vals),)
            self.dtype = dtype

        def numel(self) -> int:
            return len(self._d)

        def detach(self) -> _TorchStub:
            return self

        def cpu(self) -> _TorchStub:
            return self

        def float(self) -> _TorchStub:
            return _TorchStub(self._d, "float32")

        def reshape(self, _n: int) -> _TorchStub:
            return self

        def tolist(self) -> list[float]:
            return list(self._d)

    monkeypatch.setitem(sys.modules, "torch", SimpleNamespace(Tensor=_TorchStub))
    assert (
        compare_outputs_dual_reference(
            _TorchStub([1.01, 0.99], "bfloat16"),
            _TorchStub([1.005, 0.995], "bfloat16"),
            _TorchStub([1.0, 1.0], "float32"),
            precision_tier="quant_4bit_nvfp4",
            num_quant_blocks=1024,
        )[0]
        is True
    )

    # DtypeProfile / QuantFormatSpec helper coverage
    fp4_prof = reg.require_dtype_profile("float4_e2m1fn_x2")
    assert fp4_prof.unit_roundoff == pytest.approx(0.25)
    assert fp4_prof.logical_element_bytes == pytest.approx(0.5)
    assert reg.require_dtype_profile("float32").unit_roundoff == pytest.approx(2.0**-24)
    assert reg.require_dtype_profile("int32").unit_roundoff == 0.0
    assert "float4_e2m1fn_x2" in reg.roles_allowed_dtypes("weight")
    assert reg.dtype_storage_bytes("float64") == 8
    assert reg.dtype_storage_bytes("unknown_dt", default=7) == 7
    assert reg.dtype_saturation_max("float8_e4m3fnuz") == 240.0
    assert reg.dtype_saturation_max("unknown", arch="gfx942") == 240.0
    assert reg.default_fp8_dtype_for_arch("gfx942") == "float8_e4m3fnuz"
    assert reg.default_fp8_dtype_for_arch("gfx950") == "float8_e4m3fn"
    assert reg.arch_supports_ocp_or_fnuz_fp8("nvidia", "sm_90a") is True
    assert reg.is_quantized_dtype_or_format("nvfp4_w4a4") is True
    assert reg.is_quantized_dtype_or_format("bfloat16") is False
    assert reg.is_quantized_dtype_or_format(None) is False
    assert reg.unpack_e2m1_byte(0x7F) == (-6.0, 6.0)
    assert reg.unpack_e2m1_byte(0xF7) == (6.0, -6.0)
    assert reg.quantize_scalar_to_profile(10.0, "float4_e2m1fn_x2") == 6.0
    assert reg.quantize_scalar_to_profile(-10.0, "float4_e2m1fn_x2") == -6.0
    assert reg.quantize_scalar_to_profile(2.5, "float4_e2m1fn_x2") == 2.0
    assert reg.quantize_scalar_to_profile(5.0, "float4_e2m1fn_x2") == 4.0
    assert reg.quantize_scalar_to_profile(0.25, "float4_e2m1fn_x2") == 0.0
    assert math.isnan(reg.quantize_scalar_to_profile(float("nan"), "float8_e4m3fn"))
    assert reg.quantize_scalar_to_profile(300.0, "float8_e4m3fnuz") == 240.0
    assert reg.quantize_scalar_to_profile(-300.0, "float8_e4m3fnuz") == -240.0
    assert reg.quantize_scalar_to_profile(1.25, "float32") == 1.25
    assert reg.quantize_scalar_to_profile(1.25, "float8_e4m3fn") == 1.25
    assert reg.quantize_scalar_to_profile(-0.0, "float8_e4m3fn") == 0.0
    assert reg.quantize_scalar_to_profile(12.3, "int8") == 12.0
    assert reg.quantize_scalar_to_profile(-5.0, "uint8") == 0.0
    assert reg.quantize_scalar_to_profile(-0.7, "bool") == 0.0
    assert reg.quantize_scalar_to_profile(0.0, "float8_e8m0fnu") == 2.0**-127
    assert reg.quantize_scalar_to_profile(0.5, "float8_e8m0fnu") == 0.5
    assert reg.quantize_scalar_to_profile(1.0, "float8_e8m0fnu") == 1.0
    assert reg.quantize_scalar_to_profile(2.0, "float8_e8m0fnu") == 2.0
    assert reg.quantize_scalar_to_profile(-3.0, "float8_e8m0fnu") == pytest.approx(
        2.0**-127
    )
    assert reg.quantize_scalar_to_profile(1e-40, "float8_e8m0fnu") == pytest.approx(
        2.0**-127
    )
    assert reg.quantize_scalar_to_profile(1e40, "float8_e8m0fnu") == 2.0**127
    assert reg.canonical_dtype_name("c10::Half") == "float16"
    assert reg.canonical_dtype_name("torch.bfloat16") == "bfloat16"
    assert reg.canonical_dtype_name(None) == ""
    assert reg.DTYPE_PROFILE_REGISTRY["int64"].saturation_max is None
    assert reg.dtype_saturation_max("int64") == float(2**63 - 1)
    assert reg.dtype_saturation_max("", arch="sm_90a") == 448.0
    with pytest.raises(ValueError, match="PARITY_UNSUPPORTED_DTYPE"):
        reg.dtype_saturation_max("unknown")
    # Bare "b" is classified as bias (not weight) unless GEMM (a/a_scale/b_scale) naming is used
    roles_b_bias, qspec_b_bias = reg.resolve_tensor_role_and_quant_spec(
        capture_unit={
            "quantFormat": "int8_w8a8",
            "inputs": [
                {"name": "x", "dtype": "int8"},
                {"name": "weight", "dtype": "int8"},
                {"name": "b", "dtype": "float16"},
                {"name": "w_scale", "dtype": "float32"},
            ],
        }
    )
    assert qspec_b_bias is not None and qspec_b_bias.name == "int8_w8a8"
    assert roles_b_bias["b"] == "bias"
    roles_gemm_ab, qspec_gemm_ab = reg.resolve_tensor_role_and_quant_spec(
        [
            {"name": "a", "dtype": "uint8"},
            {"name": "b", "dtype": "uint8"},
            {"name": "b_scale", "dtype": "float8_e4m3fn"},
        ]
    )
    assert roles_gemm_ab["b"] == "weight"
    assert qspec_gemm_ab is not None and qspec_gemm_ab.name == "nvfp4_w4a4"
    assert reg.roles_allowed_dtypes("weight", include_aliases=False)
    assert reg.normalize_gpu_manufacturer("cuda") == "nvidia"
    assert reg.normalize_gpu_manufacturer("rocm") == "amd"
    assert reg.normalize_gpu_manufacturer("hygon") == "hygon"
    assert reg.normalize_gpu_manufacturer("intel") == "intel"
    assert reg.normalize_gpu_arch("nvidia", "compute_90a") == "sm_90a"
    assert reg.normalize_gpu_arch("nvidia", "9.0a") == "sm_90a"
    assert reg.normalize_gpu_arch("amd", "gfx942:sramecc+") == "gfx942"
    assert reg.normalize_gpu_arch("nvidia", "bad arch/x") == ""
    assert reg.pred_all_gpu("nvidia", "sm_60") is False
    assert reg.pred_all_gpu("amd", "sm_90a") is False
    assert reg.pred_all_gpu("nvidia", "gfx942") is False
    assert reg.pred_all_gpu("nvidia", "unknown") is False
    assert reg.pred_ocp_fp8_hardware_arch("amd", "gfx90a") is False
    assert reg.pred_ocp_fp8_hardware_arch("amd", "gfx950") is True
    assert reg.pred_ocp_fp8_hardware_arch("nvidia", "sm_89") is True
    assert reg.pred_ocp_fp8_hardware_arch("nvidia", "unknown") is False
    assert reg.pred_nvfp4_native_arch("amd", "gfx950") is False
    assert reg.pred_mxfp4_native_arch("nvidia", "sm_100a") is True
    assert reg.pred_mxfp4_native_arch("nvidia", "unknown") is False
    assert reg.legal_dtypes_for_arch("unknown") == frozenset()
    assert "float8_e4m3fn" in reg.legal_dtypes_for_arch("gfx950", category="all")
    assert reg.validate_dtype_arch_legality("float8_e4m3fn", None) == "float8_e4m3fn"
    with pytest.raises(ValueError, match="PARITY_UNSUPPORTED_DTYPE"):
        reg.validate_dtype_arch_legality("unknown_dt", "sm_90a")
    with pytest.raises(ValueError, match="FP8_DTYPE_REQUIRED"):
        reg.validate_dtype_arch_legality("bfloat16", "sm_90a", require_fp8=True)
    with pytest.raises(ValueError, match="FP8_ARCH_UNSUPPORTED"):
        reg.validate_dtype_arch_legality(
            "float8_e4m3fn", "bad_arch", manufacturer="cpu"
        )
    with pytest.raises(ValueError, match="UNKNOWN_QUANT_FORMAT"):
        reg.require_quant_format_spec("bogus_qfmt")
    with pytest.raises(ValueError, match="PARITY_UNSUPPORTED_DTYPE"):
        reg.require_dtype_profile("bogus_dt")
    with pytest.raises(ValueError, match="CAPTURE_UNIT_QUANT_ROLE_DTYPE_MISMATCH"):
        reg.resolve_tensor_role_and_quant_spec(
            capture_unit={
                "quantFormat": "nvfp4_w4a4",
                "inputs": [
                    {"name": "weight", "dtype": "int32", "role": "weight"},
                ],
            }
        )
    with pytest.raises(ValueError, match="CAPTURE_UNIT_QUANT_ROLE_DTYPE_MISMATCH"):
        reg.resolve_tensor_role_and_quant_spec(
            capture_unit={
                "inputs": [
                    {
                        "name": "weight",
                        "dtype": "int32",
                        "role": "weight",
                        "quantFormat": "nvfp4_w4a4",
                    },
                ],
            }
        )
    # Tier 1 capture_unit scalar quant_format + Tier 2 structural scale-pairing variants
    _, qspec_scalar = reg.resolve_tensor_role_and_quant_spec(
        capture_unit={
            "localKernelKey": "vllm/0.34/nvidia/sm_100a/custom_op/1111111111111111",
            "scalars": [{"name": "quant_format", "value": "mxfp4_w4a4"}],
            "inputs": [{"name": "x", "dtype": "uint8"}],
        }
    )
    assert qspec_scalar is not None and qspec_scalar.name == "mxfp4_w4a4"
    roles_nv, qspec_nv = reg.resolve_tensor_role_and_quant_spec(
        [
            {"name": "x", "dtype": "uint8"},
            {"name": "w", "dtype": "uint8"},
            {"name": "w_scale", "dtype": "float8_e4m3fn"},
            {"name": "global_scale", "dtype": "float32"},
            {"name": "bias", "dtype": "bfloat16"},
            {"name": "mask", "dtype": "bool"},
            {"name": "topk_ids", "dtype": "int32"},
            {"name": "extra_state", "dtype": "float32"},
        ]
    )
    assert qspec_nv is not None and qspec_nv.name == "nvfp4_w4a4"
    assert roles_nv["w"] == "weight" and roles_nv["w_scale"] == "scale"
    assert roles_nv["global_scale"] == "global_scale" and roles_nv["bias"] == "bias"
    assert roles_nv["mask"] == "mask" and roles_nv["topk_ids"] == "routing_index"
    assert roles_nv["extra_state"] == "state"
    _, qspec_mx = reg.resolve_tensor_role_and_quant_spec(
        [
            {"name": "x", "dtype": "bfloat16"},
            {"name": "w", "dtype": "uint8"},
            {"name": "w_scale", "dtype": "float8_e8m0fnu"},
        ]
    )
    assert qspec_mx is not None and qspec_mx.name == "mxfp4_w4a16"
    _, qspec_awq = reg.resolve_tensor_role_and_quant_spec(
        [
            {"name": "x", "dtype": "float16"},
            {"name": "qweight", "dtype": "int32"},
            {"name": "scales", "dtype": "float16"},
            {"name": "qzeros", "dtype": "int32"},
        ]
    )
    assert qspec_awq is not None and qspec_awq.name == "w4a16_awq_int32"
    _, qspec_i8 = reg.resolve_tensor_role_and_quant_spec(
        [
            {"name": "x", "dtype": "int8"},
            {"name": "w", "dtype": "int8"},
            {"name": "w_scale", "dtype": "float32"},
        ]
    )
    assert qspec_i8 is not None and qspec_i8.name == "int8_w8a8"
    _, qspec_mxfp8 = reg.resolve_tensor_role_and_quant_spec(
        [
            {"name": "x", "dtype": "float8_e4m3fn"},
            {"name": "w", "dtype": "float8_e4m3fn"},
            {"name": "w_scale", "dtype": "float8_e8m0fnu"},
        ]
    )
    assert qspec_mxfp8 is not None and qspec_mxfp8.name == "mxfp8_e4m3"
    _, qspec_fnuz = reg.resolve_tensor_role_and_quant_spec(
        [
            {"name": "x", "dtype": "float8_e4m3fnuz"},
            {"name": "w", "dtype": "float8_e4m3fnuz"},
            {"name": "w_scale", "dtype": "float32"},
        ]
    )
    assert qspec_fnuz is not None and qspec_fnuz.name == "fp8_fnuz_per_tensor"
    _, qspec_e5m2 = reg.resolve_tensor_role_and_quant_spec(
        [
            {"name": "x", "dtype": "float8_e5m2"},
            {"name": "w", "dtype": "float8_e5m2"},
            {"name": "w_scale", "dtype": "float32"},
        ]
    )
    assert qspec_e5m2 is not None and qspec_e5m2.name == "fp8_e5m2_per_tensor"
    assert (
        reg.resolve_precision_tier(output_dtype="float8_e4m3fn").tier_id
        == "quant_8bit_output"
    )
    assert (
        reg.resolve_precision_tier(
            output_dtype="float8_e5m2", is_output_quant_leaf=True
        ).tier_id
        == "quant_mid_low_bit"
    )
    assert (
        reg.resolve_precision_tier(
            input_dtypes=["float32"], output_dtype="float32"
        ).tier_id
        == "exact_fp32"
    )
    assert (
        reg.resolve_precision_tier(input_dtypes=["float6_e3m2fn"]).tier_id
        == "quant_mid_low_bit"
    )
    assert (
        reg.resolve_precision_tier(
            inputs=[
                {"name": "w", "dtype": "int8", "role": "weight"},
                {"name": "w_scale", "dtype": "float32", "role": "scale"},
            ],
        ).tier_id
        == "quant_8bit"
    )
    assert reg.resolve_precision_tier(input_dtypes=["int8"]).tier_id == "exact_fp32"

    # Direct engine-anchor gate rejects triangle-inequality loophole where dist(cand, fp32) <= dist(stock, fp32)
    # while cand diverges from stock beyond the direct engine-anchor envelope (e.g. W8A16 vs W8A8).
    fp32_tri = _FakeTensor([1.0, 1.0, 1.0, 1.0], (4,), dtype="float32")
    stock_tri = _FakeTensor([1.03, 0.97, 1.03, 0.97], (4,), dtype="bfloat16")
    cand_tri = _FakeTensor([0.97, 1.03, 0.97, 1.03], (4,), dtype="bfloat16")
    ok_tri, _, _, errs_tri = compare_outputs_dual_reference(
        cand_tri,
        stock_tri,
        fp32_tri,
        precision_tier="quant_8bit",
        output_dtype="bfloat16",
    )
    assert ok_tri is False
    assert any("EVAL_ENGINE_ANCHOR_" in e for e in errs_tri)


def test_vectorized_torch_discrete_nonfinite_and_error_branches(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Exercise vectorized torch path branches in tensor_compare for >=95% branch coverage."""
    import sys

    from gpustack_engine_sentinel.tensor_compare import (
        _try_vectorized_torch_compare,
        _vector_norm_scaled,
        is_discrete_or_packed_dtype,
        is_low_bit_quant_float_dtype,
        resolve_torch_dtype,
        scaled_l2_distance_floats,
        scaled_l2_norm_floats,
    )

    assert scaled_l2_norm_floats([0.0, 0.0]) == 0.0
    assert scaled_l2_distance_floats([1.0, 2.0], [1.0, 2.0]) == 0.0
    assert is_low_bit_quant_float_dtype("fp6_e3m2_custom") is True
    assert is_discrete_or_packed_dtype("qint8") is True
    assert (
        is_discrete_or_packed_dtype(
            "float32", SimpleNamespace(is_floating_point=lambda: False)
        )
        is True
    )
    assert resolve_torch_dtype(
        SimpleNamespace(_FakeTensor=object, int32="i32", float16="f16"), "int32"
    ) == ("int32", "i32")
    assert resolve_torch_dtype(
        SimpleNamespace(_FakeTensor=object, half="f16"), "float16"
    ) == ("float16", "f16")
    with pytest.raises(ValueError, match="does not expose required dtype"):
        resolve_torch_dtype(SimpleNamespace(), "bfloat16")

    class _FullVecTensor:
        def __init__(self, data: list[Any], dtype: str = "bfloat16") -> None:
            self._data = list(data)
            self.shape = (len(self._data),)
            self.dtype = dtype

        def numel(self) -> int:
            return len(self._data)

        def detach(self) -> _FullVecTensor:
            return self

        def contiguous(self) -> _FullVecTensor:
            return self

        def reshape(self, _dim: int) -> _FullVecTensor:
            return self

        def view(self, dtype: str) -> _FullVecTensor:
            return _FullVecTensor([int(v) for v in self._data], dtype=dtype)

        def to(self, dtype: str) -> _FullVecTensor:
            if self.dtype == "float4_e2m1fn_x2" and dtype == "int64":
                raise RuntimeError("cannot cast packed")
            return _FullVecTensor(
                [int(v) if "int" in dtype else float(v) for v in self._data],
                dtype=dtype,
            )

        def float(self) -> _FullVecTensor:
            if self.dtype == "vendor_exotic_f":
                raise RuntimeError("no float cast")
            return _FullVecTensor([float(v) for v in self._data], dtype="float32")

        def abs(self) -> _FullVecTensor:
            return _FullVecTensor([abs(v) for v in self._data], dtype=self.dtype)

        def max(self) -> _FullVecTensor:
            return _FullVecTensor([max(self._data)], dtype=self.dtype)

        def sum(self) -> _FullVecTensor:
            return _FullVecTensor([sum(self._data)], dtype=self.dtype)

        def all(self) -> _FullVecTensor:
            return _FullVecTensor([all(bool(v) for v in self._data)], dtype="bool")

        def any(self) -> _FullVecTensor:
            return _FullVecTensor([any(bool(v) for v in self._data)], dtype="bool")

        def item(self) -> Any:
            return self._data[0]

        def clamp(self, **kwargs: float) -> _FullVecTensor:
            lo = float(kwargs["min"])
            return _FullVecTensor(
                [max(float(v), lo) for v in self._data], dtype=self.dtype
            )

        def __ne__(self, other: _FullVecTensor) -> _FullVecTensor:  # type: ignore[override]
            return _FullVecTensor(
                [a != b for a, b in zip(self._data, other._data, strict=True)],
                dtype="bool",
            )

        def __sub__(self, other: _FullVecTensor | float) -> _FullVecTensor:
            if isinstance(other, _FullVecTensor):
                return _FullVecTensor(
                    [a - b for a, b in zip(self._data, other._data, strict=True)],
                    dtype=self.dtype,
                )
            return _FullVecTensor([a - other for a in self._data], dtype=self.dtype)

        def __add__(self, other: _FullVecTensor | float) -> _FullVecTensor:
            if isinstance(other, _FullVecTensor):
                return _FullVecTensor(
                    [a + b for a, b in zip(self._data, other._data, strict=True)],
                    dtype=self.dtype,
                )
            return _FullVecTensor([a + other for a in self._data], dtype=self.dtype)

        def __radd__(self, other: float) -> _FullVecTensor:
            return self.__add__(other)

        def __mul__(self, other: _FullVecTensor | float) -> _FullVecTensor:
            if isinstance(other, _FullVecTensor):
                return _FullVecTensor(
                    [a * b for a, b in zip(self._data, other._data, strict=True)],
                    dtype=self.dtype,
                )
            return _FullVecTensor([a * other for a in self._data], dtype=self.dtype)

        def __rmul__(self, other: float) -> _FullVecTensor:
            return self.__mul__(other)

        def __truediv__(self, other: _FullVecTensor | float) -> _FullVecTensor:
            if isinstance(other, _FullVecTensor):
                return _FullVecTensor(
                    [a / b for a, b in zip(self._data, other._data, strict=True)],
                    dtype=self.dtype,
                )
            return _FullVecTensor([a / other for a in self._data], dtype=self.dtype)

        def __le__(self, other: _FullVecTensor | float) -> _FullVecTensor:
            if isinstance(other, _FullVecTensor):
                return _FullVecTensor(
                    [a <= b for a, b in zip(self._data, other._data, strict=True)],
                    dtype="bool",
                )
            return _FullVecTensor([a <= other for a in self._data], dtype="bool")

        def __gt__(self, other: float) -> _FullVecTensor:
            return _FullVecTensor([a > other for a in self._data], dtype="bool")

        def __and__(self, other: _FullVecTensor) -> _FullVecTensor:
            return _FullVecTensor(
                [
                    bool(a) and bool(b)
                    for a, b in zip(self._data, other._data, strict=True)
                ],
                dtype="bool",
            )

        def __or__(self, other: _FullVecTensor) -> _FullVecTensor:
            return _FullVecTensor(
                [
                    bool(a) or bool(b)
                    for a, b in zip(self._data, other._data, strict=True)
                ],
                dtype="bool",
            )

    vec_torch = SimpleNamespace(
        Tensor=_FullVecTensor,
        int64="int64",
        uint8="uint8",
        isneginf=lambda t: _FullVecTensor(
            [v == float("-inf") for v in t._data], dtype="bool"
        ),
        isfinite=lambda t: _FullVecTensor(
            [math.isfinite(float(v)) for v in t._data], dtype="bool"
        ),
        zeros_like=lambda t: _FullVecTensor([0.0] * len(t._data), dtype=t.dtype),
        where=lambda cond, a, b: _FullVecTensor(
            [
                av if bool(cv) else bv
                for cv, av, bv in zip(cond._data, a._data, b._data, strict=True)
            ],
            dtype=a.dtype,
        ),
    )
    monkeypatch.setitem(sys.modules, "torch", vec_torch)

    # _vector_norm_scaled fallback without linalg.vector_norm + scale <= 0
    assert _vector_norm_scaled(vec_torch, _FullVecTensor([1.0, 1.0]), 0.0) == 0.0
    assert _vector_norm_scaled(
        vec_torch, _FullVecTensor([3.0, 4.0]), 1.0
    ) == pytest.approx(5.0)

    # Non-Tensor duck type returns None from _try_vectorized_torch_compare
    assert (
        _try_vectorized_torch_compare(
            "bad",
            "bad",
            cand_dtype="bfloat16",
            eff_atol=0.01,
            eff_rtol=0.01,
            min_matched_ratio=1.0,
            min_cos=None,
        )
        is None
    )
    assert (
        _try_vectorized_torch_compare(
            SimpleNamespace(detach=lambda: None, reshape=lambda _: None),
            SimpleNamespace(detach=lambda: None, reshape=lambda _: None),
            cand_dtype="bfloat16",
            eff_atol=0.01,
            eff_rtol=0.01,
            min_matched_ratio=1.0,
            min_cos=None,
        )
        is None
    )

    # Empty, bool, int32, packed uint8-view, and vendor exotic uint8 fallback
    assert compare_outputs(
        _FullVecTensor([], "bfloat16"), _FullVecTensor([], "bfloat16")
    ) == (True, 0.0, 0.0)
    assert compare_outputs(
        _FullVecTensor([True, False], "bool"), _FullVecTensor([True, False], "bool")
    ) == (True, 0.0, 0.0)
    assert compare_outputs(
        _FullVecTensor([1, 2], "int32"), _FullVecTensor([1, 3], "int32")
    ) == (False, 1.0, 1.0)
    assert compare_outputs(
        _FullVecTensor([1, 2], "float4_e2m1fn_x2"),
        _FullVecTensor([1, 2], "float4_e2m1fn_x2"),
    ) == (True, 0.0, 0.0)
    assert compare_outputs(
        _FullVecTensor([1, 2], "vendor_exotic_f"),
        _FullVecTensor([1, 2], "vendor_exotic_f"),
    ) == (True, 0.0, 0.0)

    # Non-finite, zero-ref, rel_l2 fail, and min_cos fail on vectorized torch path
    assert compare_outputs(
        _FullVecTensor([math.nan, 1.0]), _FullVecTensor([math.nan, 1.0])
    ) == (False, float("inf"), float("inf"))
    assert compare_outputs(_FullVecTensor([0.0, 0.0]), _FullVecTensor([0.0, 0.0])) == (
        True,
        0.0,
        0.0,
    )
    assert (
        compare_outputs(_FullVecTensor([0.0, 1e-3]), _FullVecTensor([0.0, 0.0]))[0]
        is False
    )
    assert (
        compare_outputs(
            _FullVecTensor([1.15, 0.85]),
            _FullVecTensor([1.0, 1.0]),
            precision_tier="quant_8bit",
        )[0]
        is False
    )
    assert (
        compare_outputs(
            _FullVecTensor([0.0, 0.0, 0.0, 0.0]),
            _FullVecTensor([0.0, 0.0, 0.0, 0.0]),
            precision_tier="quant_8bit",
        )[0]
        is True
    )
    assert (
        compare_outputs(
            _FullVecTensor([0.0, 1.0]),
            _FullVecTensor([1.0, 0.0]),
            atol=2.0,
            rtol=2.0,
            max_rel_l2=2.0,
        )[0]
        is True
    )
    assert _try_vectorized_torch_compare(
        _FullVecTensor([0.0, 0.0]),
        _FullVecTensor([0.0, 0.0]),
        cand_dtype="bfloat16",
        eff_atol=1.0,
        eff_rtol=1.0,
        min_matched_ratio=1.0,
        min_cos=0.99,
        max_rel_l2=None,
    ) == (True, 0.0, 0.0)
    # Vectorized cosine fail
    assert (
        _try_vectorized_torch_compare(
            _FullVecTensor([1.0, 0.2]),
            _FullVecTensor([1.0, 0.0]),
            cand_dtype="bfloat16",
            eff_atol=1.0,
            eff_rtol=1.0,
            min_matched_ratio=0.9,
            min_cos=0.998,
            max_rel_l2=0.5,
        )[0]
        is False
    )
    assert (
        _try_vectorized_torch_compare(
            _FullVecTensor([0.0, 0.0]),
            _FullVecTensor([1.0, 0.0]),
            cand_dtype="bfloat16",
            eff_atol=2.0,
            eff_rtol=2.0,
            min_matched_ratio=0.9,
            min_cos=0.998,
            max_rel_l2=2.0,
        )[0]
        is False
    )
    # Additional tensor_compare edge guards
    with pytest.raises(ValueError, match="max_rel_l2"):
        compare_outputs(
            _FakeTensor([1.0], (1,)), _FakeTensor([1.0], (1,)), max_rel_l2=True
        )  # type: ignore[arg-type]
    with pytest.raises(RuntimeError, match="not a valid tensor"):
        validate_single_tensor_meta(None, _FakeTensor([1.0], (1,)))
    with pytest.raises(RuntimeError, match="Unsupported output dtype"):
        validate_single_tensor_meta(
            _FakeTensor([1.0], (1,), dtype="complex64"),
            _FakeTensor([1.0], (1,), dtype="complex64"),
        )


def test_probe_validate_capture_unit_accepts_legacy_moe_and_rope_roles() -> None:
    """Real MoE and RoPE CaptureUnits emitted by forgevo-plugin must pass probe validation."""
    from gpustack_engine_sentinel.dtype_quant_registry import normalize_tensor_role
    from gpustack_engine_sentinel.probe import validate_capture_unit

    mfb_cu = {
        "schemaVersion": "gpustack-forge-capture/v1",
        "captureId": "op_moe_fused_block_289038ca99cf978b",
        "kind": "custom_op",
        "targetOp": "vllm::fused_moe",
        "localKernelKey": "vllm/0.36/nvidia/sm_80/moe_fused_block/289038ca99cf978b",
        "opFamily": "moe_fused_block",
        "inputs": [
            {
                "name": "hidden_states",
                "dtype": "bfloat16",
                "shape": ["num_tokens", 2048],
            },
            {
                "name": "w1",
                "dtype": "bfloat16",
                "shape": [64, 1536, 2048],
                "role": "weight",
            },
            {
                "name": "w2",
                "dtype": "bfloat16",
                "shape": [64, 2048, 768],
                "role": "weight",
            },
            {
                "name": "topk_weights",
                "dtype": "float32",
                "shape": ["num_tokens", 8],
                "role": "topk_weights",
            },
            {
                "name": "topk_ids",
                "dtype": "int32",
                "shape": ["num_tokens", 8],
                "role": "routing",
            },
            {
                "name": "expert_map",
                "dtype": "int32",
                "shape": [128],
                "role": "expert_map",
            },
        ],
        "outputs": [
            {"name": "out", "dtype": "bfloat16", "shape": ["num_tokens", 2048]}
        ],
    }
    validated = validate_capture_unit(mfb_cu)
    assert validated["localKernelKey"] == mfb_cu["localKernelKey"]

    for alias in (
        "routing",
        "expert_map",
        "group_offsets",
        "sorted_token_ids",
        "routing_block_ids",
        "num_tokens_post_padded",
        "positions",
        "topk_weights",
        "cos_sin_cache",
        "residual",
        "tensor",
    ):
        assert normalize_tensor_role(alias) is not None

    bad_cu = dict(mfb_cu)
    bad_cu["inputs"] = [
        {"name": "x", "dtype": "bfloat16", "shape": [4, 2048], "role": "bogus_role"}
    ]
    with pytest.raises(
        ValueError, match="Unsupported CaptureUnit inputs\\[0\\]\\.role"
    ):
        validate_capture_unit(bad_cu)


def test_dtype_quant_registry_non_numeric_leaf_and_numpy_like_swizzle_fallback() -> (
    None
):
    from decimal import Decimal

    from gpustack_engine_sentinel import dtype_quant_registry as reg

    ok_dec, _, errs_dec = reg.verify_direct_engine_anchor_parity(
        Decimal("1.5"), 1.5, dtype="float32"
    )
    assert ok_dec is True and errs_dec == []
    ok_str, _, errs_str = reg.verify_direct_engine_anchor_parity(
        "tag_a", "tag_b", dtype="float32"
    )
    assert ok_str is False and any(
        "EVAL_ENGINE_ANCHOR_STRUCTURE_MISMATCH" in e for e in errs_str
    )
    ok_nest, _, errs_nest = reg.verify_direct_engine_anchor_parity(
        [["a"]], [["b"]], dtype="float32"
    )
    assert ok_nest is False and any(
        "EVAL_ENGINE_ANCHOR_STRUCTURE_MISMATCH" in e for e in errs_nest
    )

    class _NumpyLikeContainer:
        def __init__(self, vals: list[float], shp: tuple[int, ...]) -> None:
            self._vals = vals
            self.shape = shp
            self.dtype = "float32"

        def tolist(self) -> list[float]:
            return list(self._vals)

    np_like = _NumpyLikeContainer([float(i) for i in range(20)], (4, 5))
    swiz = reg.swizzle_nvfp4_scales_128x4(np_like)
    assert isinstance(swiz, list) and len(swiz) == 128 and len(swiz[0]) == 8
    flat_swiz = [v for row in swiz for v in row]
    unswiz = reg.unswizzle_nvfp4_scales_128x4(
        _NumpyLikeContainer(flat_swiz, (128, 8)), 4, 5
    )
    assert isinstance(unswiz, list) and len(unswiz) == 4 and len(unswiz[0]) == 5
    assert [v for row in unswiz for v in row] == [float(i) for i in range(20)]


def test_quantized_tier_rms_atol_scales_for_high_rms_stress_profiles() -> None:
    """Quantized tiers scale atol linearly with ref_rms while strict tiers stay capped at 1.0."""
    from gpustack_engine_sentinel.dtype_quant_registry import TIER_QUANT_8BIT
    from gpustack_engine_sentinel.tensor_compare import _effective_rms_atol

    assert _effective_rms_atol(
        0.10,
        scale_atol_by_rms=True,
        ref_norm=16110.0,
        finite_count=100,
        cand_dtype="bfloat16",
        allow_rms_upscale=False,
    ) == pytest.approx(0.10)
    assert _effective_rms_atol(
        0.10,
        scale_atol_by_rms=True,
        ref_norm=16110.0,
        finite_count=100,
        cand_dtype="bfloat16",
        allow_rms_upscale=True,
    ) == pytest.approx(161.1)

    ref_vals = [
        0.0 if i < 15 else (1800.0 if i % 2 == 0 else -1800.0) for i in range(100)
    ]
    cand_vals = [
        25.0 if i < 15 else (ref_vals[i] + (25.0 if i % 3 == 0 else -20.0))
        for i in range(100)
    ]
    ref_t = _FakeTensor(ref_vals, (100,), dtype="bfloat16")
    cand_t = _FakeTensor(cand_vals, (100,), dtype="bfloat16")

    ok_q, max_abs_q, max_rel_q = compare_outputs(
        cand_t, ref_t, precision_tier=TIER_QUANT_8BIT
    )
    assert ok_q is True
    assert max_abs_q == pytest.approx(25.0)
    assert max_rel_q == pytest.approx(0.0)

    # Non-finite base_atol/ref_norm and float64 overflow fail closed (never return inf/nan).
    assert (
        _effective_rms_atol(
            float("inf"),
            scale_atol_by_rms=True,
            ref_norm=100.0,
            finite_count=100,
            allow_rms_upscale=True,
        )
        == 0.0
    )
    assert (
        _effective_rms_atol(
            0.10,
            scale_atol_by_rms=True,
            ref_norm=float("inf"),
            finite_count=100,
            allow_rms_upscale=True,
        )
        == 0.0
    )
    assert (
        _effective_rms_atol(
            0.10,
            scale_atol_by_rms=True,
            ref_norm=float("nan"),
            finite_count=100,
            allow_rms_upscale=True,
        )
        == 0.0
    )
    assert _effective_rms_atol(
        1e200,
        scale_atol_by_rms=True,
        ref_norm=1e200,
        finite_count=1,
        allow_rms_upscale=True,
    ) == pytest.approx(1e200)

    # Overflowing finite float64 ref norm with opposite-sign candidate fails closed.
    ok_ovf, _, _ = compare_outputs(
        _FakeTensor([-1e308] * 4, (4,), dtype="float64"),
        _FakeTensor([1e308] * 4, (4,), dtype="float64"),
        precision_tier=TIER_QUANT_8BIT,
    )
    assert ok_ovf is False

    # Systematic drift inside upscaled elementwise tol still fails max_rel_l2.
    drift_vals = [0.0 if i < 15 else (ref_vals[i] + 200.0) for i in range(100)]
    ok_drift, _, max_rel_drift = compare_outputs(
        _FakeTensor(drift_vals, (100,), dtype="bfloat16"),
        ref_t,
        precision_tier=TIER_QUANT_8BIT,
    )
    assert ok_drift is False
    assert max_rel_drift > 0.10

    bad_vals = [ref_vals[i] + 350.0 for i in range(100)]
    ok_bad, _, max_rel_bad = compare_outputs(
        _FakeTensor(bad_vals, (100,), dtype="bfloat16"),
        ref_t,
        precision_tier=TIER_QUANT_8BIT,
    )
    assert ok_bad is False
    assert max_rel_bad > 0.10

    ok_strict, _, _ = compare_outputs(cand_t, ref_t, atol=1e-2, rtol=1e-2)
    assert ok_strict is False
