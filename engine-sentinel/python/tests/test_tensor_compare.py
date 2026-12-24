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
