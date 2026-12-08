"""Tests for standard verifier_families: fail-closed GPU/dtype checks, non-zero int inputs, PyTree/tie-aware parity, and hook matrix."""

from __future__ import annotations

import types
from typing import Any

import pytest

from gpustack_engine_sentinel.probe import distill_trace_events
from gpustack_engine_sentinel.verifier_families import (
    HOOK_STATUS_NO_PRODUCTION_HOOK,
    HOOK_STATUS_SERVING_HOOKED,
    compare_family_outputs,
    generate_family_inputs,
    get_op_hook_capability,
    resolve_torch_dtype,
    resolve_verifier_device,
)


class _SimpleFakeTensor:
    def __init__(
        self,
        vals: list[float | int],
        shape: tuple[int, ...],
        dtype: str = "float32",
    ) -> None:
        self._vals = list(vals)
        self.shape = tuple(int(d) for d in shape)
        self.dtype = dtype

    def numel(self) -> int:
        return len(self._vals)


def _make_fake_torch_ns(
    *, cuda_available: bool = False, real_shaped: bool = False
) -> Any:
    ns = types.ModuleType("torch_mock")
    ns.cuda = types.SimpleNamespace(is_available=lambda: cuda_available)  # type: ignore[attr-defined]
    for dt in (
        "float32",
        "float16",
        "bfloat16",
        "float64",
        "float8_e4m3fn",
        "float8_e4m3fnuz",
        "float8_e5m2",
        "int64",
        "int32",
        "int16",
        "int8",
        "uint8",
        "bool",
    ):
        setattr(ns, dt, dt)

    if real_shaped:

        class Tensor:
            pass

        ns.Tensor = Tensor  # type: ignore[attr-defined]
        ns.save = lambda *_a, **_k: None  # type: ignore[attr-defined]
        ns.load = lambda *_a, **_k: None  # type: ignore[attr-defined]
    else:
        ns._FakeTensor = _SimpleFakeTensor  # type: ignore[attr-defined]

    def _randn(
        shape: list[int], device: str = "cpu", dtype: str = "float32"
    ) -> _SimpleFakeTensor:
        del device
        numel = 1
        for d in shape:
            numel *= int(d)
        vals = [0.25 + 0.1 * (i % 7) for i in range(numel)]
        return _SimpleFakeTensor(vals, tuple(shape), dtype=str(dtype))

    ns.randn = _randn  # type: ignore[attr-defined]
    return ns


def test_fail_closed_when_gpu_unavailable(monkeypatch: pytest.MonkeyPatch) -> None:
    # 1. Real PyTorch module without CUDA must raise RuntimeError (never fall back to "cpu").
    real_no_gpu = _make_fake_torch_ns(cuda_available=False, real_shaped=True)
    with pytest.raises(RuntimeError, match="CPU fallback is forbidden"):
        resolve_verifier_device(real_no_gpu)

    # 2. FakeTensor test harness also fails closed when GPUSTACK_FORGE_VERIFY_REQUIRE_GPU=1.
    fake_no_gpu = _make_fake_torch_ns(cuda_available=False, real_shaped=False)
    monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_REQUIRE_GPU", "1")
    with pytest.raises(RuntimeError, match="CPU fallback is forbidden"):
        resolve_verifier_device(fake_no_gpu)
    monkeypatch.delenv("GPUSTACK_FORGE_VERIFY_REQUIRE_GPU", raising=False)

    # 3. When CUDA is available, returns "cuda".
    real_with_gpu = _make_fake_torch_ns(cuda_available=True, real_shaped=True)
    assert resolve_verifier_device(real_with_gpu) == "cuda"


def test_fail_closed_on_unsupported_dtype() -> None:
    mock_torch = _make_fake_torch_ns()
    for supported in (
        "float32",
        "float16",
        "bfloat16",
        "float8_e4m3fn",
        "float8_e4m3fnuz",
        "float8_e5m2",
        "int64",
        "int32",
        "bool",
    ):
        canon, _ = resolve_torch_dtype(mock_torch, supported)
        assert canon == supported

    for unsupported in ("", "complex64", "quint8", "unknown_fp4", "nf4"):
        with pytest.raises(ValueError, match="Unsupported tensor dtype"):
            resolve_torch_dtype(mock_torch, unsupported)

    bad_def = {
        "op_type": "rmsnorm",
        "axes": {"hidden_size": {"type": "const", "value": 16}},
        "inputs": {
            "x": {"shape": [2, "hidden_size"], "dtype": "complex64"},
        },
    }
    with pytest.raises(ValueError, match="Unsupported tensor dtype"):
        generate_family_inputs(mock_torch, bad_def, [{"axes": {}}], "cpu")


def test_nonzero_integer_input_synthesis_for_paged_ragged_rope_and_permute() -> None:
    mock_torch = _make_fake_torch_ns()
    definition = {
        "op_type": "paged_attention",
        "axes": {
            "num_seqs": {"type": "var"},
            "num_heads_local": {"type": "const", "value": 4},
            "head_dim": {"type": "const", "value": 32},
            "num_blocks": {"type": "const", "value": 16},
        },
        "inputs": {
            "q": {
                "shape": ["num_seqs", "num_heads_local", "head_dim"],
                "dtype": "bfloat16",
            },
            "k_cache": {
                "shape": ["num_blocks", 16, "num_heads_local", "head_dim"],
                "dtype": "float8_e4m3fn",
            },
            "v_cache": {
                "shape": ["num_blocks", 16, "num_heads_local", "head_dim"],
                "dtype": "float8_e4m3fn",
            },
            "block_tables": {"shape": ["num_seqs", 3], "dtype": "int32"},
            "seq_lens": {"shape": ["num_seqs"], "dtype": "int32"},
            "cu_seqlens": {"shape": [4], "dtype": "int32"},
            "positions": {"shape": [6], "dtype": "int64"},
            "indices": {"shape": [6], "dtype": "int64"},
        },
    }
    batches = generate_family_inputs(
        mock_torch,
        definition,
        [{"axes": {"num_seqs": 3, "num_tokens": 9}}],
        "cpu",
        op_family="paged_attention",
    )
    assert len(batches) == 1
    q, k_cache, _v_cache, block_tables, seq_lens, cu_seqlens, positions, indices = (
        batches[0]
    )
    assert q.dtype == "bfloat16"
    assert k_cache.dtype == "float8_e4m3fn"

    # block_tables: unique in [0, 16) and NOT all zeros.
    assert any(v != 0 for v in block_tables._vals)
    assert len(set(block_tables._vals)) == len(block_tables._vals)
    assert all(0 <= v < 16 for v in block_tables._vals)

    # seq_lens: strictly positive.
    assert all(v > 0 for v in seq_lens._vals)

    # cu_seqlens: starts at 0 and strictly increases to > 0.
    assert cu_seqlens._vals[0] == 0
    assert all(
        cu_seqlens._vals[i] < cu_seqlens._vals[i + 1]
        for i in range(len(cu_seqlens._vals) - 1)
    )

    # positions and indices: non-zero and in-bounds.
    assert any(v > 0 for v in positions._vals)
    assert any(v > 0 for v in indices._vals)


def test_pytree_rope_2tuple_tie_aware_moe_topk_sampling_tvd_and_fp8() -> None:
    # 1. rope_kv_append requires 2-tuple (q_out, k_out).
    q_ref = _SimpleFakeTensor([1.0, 2.0, 3.0, 4.0], (2, 2), "bfloat16")
    k_ref = _SimpleFakeTensor([-1.0, -2.0, 0.5, 1.5], (2, 2), "bfloat16")
    ok_rope, _, _ = compare_family_outputs(
        (q_ref, k_ref), (q_ref, k_ref), op_family="rope_kv_append"
    )
    assert ok_rope is True
    with pytest.raises(RuntimeError, match="2-tuple"):
        compare_family_outputs(q_ref, (q_ref, k_ref), op_family="rope_kv_append")

    # 2. moe_router_topk: tied logits [2.0, 2.0002, 0.1, -1.0] in bfloat16 (tau_tie=1e-3)
    # allow swapping indices (0, 1) <-> (1, 0), but reject picking separated index 2!
    logits = _SimpleFakeTensor([2.0, 2.0002, 0.1, -1.0], (1, 4), "bfloat16")
    ref_w = _SimpleFakeTensor([0.46, 0.46], (1, 2), "bfloat16")
    ref_ids = _SimpleFakeTensor([1, 0], (1, 2), "int64")
    cand_ids_tied_swap = _SimpleFakeTensor([0, 1], (1, 2), "int64")
    ok_tie, _, _ = compare_family_outputs(
        (ref_w, cand_ids_tied_swap),
        (ref_w, ref_ids),
        op_family="moe_router_topk",
        inputs=[logits],
    )
    assert ok_tie is True

    cand_ids_wrong_sep = _SimpleFakeTensor([0, 2], (1, 2), "int64")
    ok_sep, _, _ = compare_family_outputs(
        (ref_w, cand_ids_wrong_sep),
        (ref_w, ref_ids),
        op_family="moe_router_topk",
        inputs=[logits],
    )
    assert ok_sep is False

    # 3. sampling_logits: greedy top-1 flip or TVD > 1e-2 fails even if elementwise diff <= 1e-2!
    ref_probs = _SimpleFakeTensor([0.55, 0.45, 0.0, 0.0], (1, 4), "float32")
    cand_probs_good = _SimpleFakeTensor([0.546, 0.454, 0.0, 0.0], (1, 4), "float32")
    ok_samp, _, _ = compare_family_outputs(
        cand_probs_good, ref_probs, op_family="sampling_logits"
    )
    assert ok_samp is True

    # Subtle perturbation across 4 bins: each diff is 0.008 <= atol 0.01, but TVD = 0.5 * (4 * 0.008) = 0.016 > 0.01 -> rejected!
    cand_probs_bad_tvd = _SimpleFakeTensor(
        [0.542, 0.442, 0.008, 0.008], (1, 4), "float32"
    )
    ok_bad_tvd, _, _ = compare_family_outputs(
        cand_probs_bad_tvd, ref_probs, op_family="sampling_logits"
    )
    assert ok_bad_tvd is False

    # 4. FP8 exact dtype + dequantized FP32 tolerance.
    fp8_ref = _SimpleFakeTensor([1.0, -0.5, 2.0, 0.25], (2, 2), "float8_e4m3fn")
    fp8_cand = _SimpleFakeTensor([1.015, -0.49, 2.02, 0.24], (2, 2), "float8_e4m3fn")
    ok_fp8, _, _ = compare_family_outputs(
        fp8_cand, fp8_ref, op_family="activation_quant"
    )
    assert ok_fp8 is True

    fp8_wrong_variant = _SimpleFakeTensor(
        [1.0, -0.5, 2.0, 0.25], (2, 2), "float8_e4m3fnuz"
    )
    with pytest.raises(RuntimeError, match="Output dtype mismatch"):
        compare_family_outputs(fp8_wrong_variant, fp8_ref, op_family="activation_quant")


def test_hook_capability_matrix_and_probe_window_metrics() -> None:
    assert (
        get_op_hook_capability("vLLM", "0.8.5", "rmsnorm") == HOOK_STATUS_SERVING_HOOKED
    )
    assert (
        get_op_hook_capability("SGLang", "0.5.0", "rope_kv_append")
        == HOOK_STATUS_SERVING_HOOKED
    )
    assert (
        get_op_hook_capability("vLLM", "0.8.5", "custom_elementwise_fusion")
        == HOOK_STATUS_NO_PRODUCTION_HOOK
    )

    events = [
        {
            "name": "vllm::rms_norm",
            "dur": 120.0,
            "input_dims": [[8, 4096], [4096]],
            "input_dtypes": ["bfloat16", "bfloat16"],
            "count": 4,
        },
        {
            "name": "elementwise_fusion_kernel",
            "dur": 40.0,
            "input_dims": [[8, 4096], [8, 4096]],
            "input_dtypes": ["bfloat16", "bfloat16"],
            "count": 4,
        },
        {
            "name": "cublasLt_gemm",
            "dur": 240.0,
            "input_dims": [[8, 4096]],
            "count": 4,
        },
    ]
    distilled = distill_trace_events(
        events,
        engine="vllm",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
        steps_captured=4,
        wall_clock_seconds=0.001,
    )
    hooks_by_op = {b["op_family"]: b["hook_status"] for b in distilled["bottlenecks"]}
    assert hooks_by_op["rmsnorm"] == HOOK_STATUS_SERVING_HOOKED
    assert hooks_by_op["custom_elementwise_fusion"] == HOOK_STATUS_NO_PRODUCTION_HOOK
    assert (
        distilled["capabilities"]["op_hooks"]["custom_elementwise_fusion"]
        == HOOK_STATUS_NO_PRODUCTION_HOOK
    )

    wm = distilled["window_metrics"]
    assert wm["step_count"] == 4
    assert wm["window_elapsed_us"] == pytest.approx(1000.0)
    assert wm["drop_mass"] == pytest.approx(240.0 / 400.0)
    assert len(wm["stage_baselines"]) == 1
    assert len(wm["stage_bucket_rows"]) == 2
    lo, hi = wm["non_overlapped_share_interval"]
    assert 0.0 <= lo <= hi <= 1.0


def test_new_family_specs_vectorized_comparator_and_strict_tolerance(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    import math
    import sys

    from gpustack_engine_sentinel.verifier_families import get_family_spec

    fused_spec = get_family_spec("fused_add_rmsnorm")
    assert fused_spec is not None
    assert fused_spec.return_container == "tuple2"

    lin_spec = get_family_spec("linear_attention_recurrent")
    assert lin_spec is not None
    assert lin_spec.return_container == "tuple2"
    assert lin_spec.min_cosine_similarity == pytest.approx(0.999)

    # Reject single tensor when tuple2 is required.
    t1 = _SimpleFakeTensor([1.0, 2.0], (1, 2), "bfloat16")
    t2 = _SimpleFakeTensor([0.5, -0.5], (1, 2), "bfloat16")
    ok, _, _ = compare_family_outputs((t1, t2), (t1, t2), op_family="fused_add_rmsnorm")
    assert ok is True
    with pytest.raises(RuntimeError, match="2-tuple"):
        compare_family_outputs(t1, (t1, t2), op_family="fused_add_rmsnorm")
    with pytest.raises(RuntimeError, match="2-tuple"):
        compare_family_outputs(t1, (t1, t2), op_family="linear_attention_recurrent")

    # Explicit tighter atol=1e-5 MUST NOT be silently relaxed on FP8.
    fp8_ref = _SimpleFakeTensor([1.0, -0.5, 2.0, 0.25], (2, 2), "float8_e4m3fn")
    fp8_cand = _SimpleFakeTensor([1.005, -0.5, 2.0, 0.25], (2, 2), "float8_e4m3fn")
    ok_default, _, _ = compare_family_outputs(
        fp8_cand, fp8_ref, op_family="activation_quant"
    )
    assert ok_default is True
    ok_tight, _, _ = compare_family_outputs(
        fp8_cand, fp8_ref, op_family="activation_quant", atol=1e-5, rtol=1e-5
    )
    assert ok_tight is False

    # Vectorized torch.Tensor path must NEVER invoke .tolist()!
    class _VecTensor:
        def __init__(
            self, data: list[Any], shape: tuple[int, ...], dtype: str = "float32"
        ) -> None:
            self._data = list(data)
            self.shape = tuple(shape)
            self.dtype = dtype

        def numel(self) -> int:
            return len(self._data)

        def detach(self) -> _VecTensor:
            return self

        def float(self) -> _VecTensor:
            return _VecTensor([float(v) for v in self._data], self.shape, "float32")

        def reshape(self, *shape: int) -> _VecTensor:
            if shape == (-1,):
                return _VecTensor(self._data, (len(self._data),), self.dtype)
            return _VecTensor(self._data, shape, self.dtype)

        def to(self, dtype: str) -> _VecTensor:
            if dtype == "int64":
                return _VecTensor([int(v) for v in self._data], self.shape, "int64")
            return _VecTensor([float(v) for v in self._data], self.shape, str(dtype))

        def abs(self) -> _VecTensor:
            return _VecTensor([abs(v) for v in self._data], self.shape, self.dtype)

        def max(self) -> _VecTensor:
            return _VecTensor([max(self._data)], (1,), self.dtype)

        def sum(self) -> _VecTensor:
            return _VecTensor([sum(self._data)], (1,), self.dtype)

        def all(self) -> _VecTensor:
            return _VecTensor([all(self._data)], (1,), "bool")

        def any(self) -> _VecTensor:
            return _VecTensor([any(self._data)], (1,), "bool")

        def item(self) -> Any:
            return self._data[0]

        def clamp(self, *, min: float = 0.0) -> _VecTensor:  # noqa: A002
            return _VecTensor([max(min, v) for v in self._data], self.shape, self.dtype)

        def tolist(self) -> list[Any]:
            raise AssertionError(
                ".tolist() must not be called on vectorized torch.Tensor path"
            )

        def __sub__(self, other: Any) -> _VecTensor:
            if isinstance(other, _VecTensor):
                return _VecTensor(
                    [a - b for a, b in zip(self._data, other._data, strict=True)],
                    self.shape,
                    self.dtype,
                )
            return _VecTensor([a - other for a in self._data], self.shape, self.dtype)

        def __add__(self, other: Any) -> _VecTensor:
            if isinstance(other, _VecTensor):
                return _VecTensor(
                    [a + b for a, b in zip(self._data, other._data, strict=True)],
                    self.shape,
                    self.dtype,
                )
            return _VecTensor([a + other for a in self._data], self.shape, self.dtype)

        def __radd__(self, other: Any) -> _VecTensor:
            return self.__add__(other)

        def __mul__(self, other: Any) -> _VecTensor:
            if isinstance(other, _VecTensor):
                return _VecTensor(
                    [a * b for a, b in zip(self._data, other._data, strict=True)],
                    self.shape,
                    self.dtype,
                )
            return _VecTensor([a * other for a in self._data], self.shape, self.dtype)

        def __rmul__(self, other: Any) -> _VecTensor:
            return self.__mul__(other)

        def __truediv__(self, other: Any) -> _VecTensor:
            return _VecTensor(
                [a / b for a, b in zip(self._data, other._data, strict=True)],
                self.shape,
                self.dtype,
            )

        def __le__(self, other: Any) -> _VecTensor:
            if isinstance(other, _VecTensor):
                return _VecTensor(
                    [a <= b for a, b in zip(self._data, other._data, strict=True)],
                    self.shape,
                    "bool",
                )
            return _VecTensor([a <= other for a in self._data], self.shape, "bool")

        def __gt__(self, other: Any) -> _VecTensor:
            return _VecTensor([a > other for a in self._data], self.shape, "bool")

        def __eq__(self, other: Any) -> Any:
            return _VecTensor([a == other for a in self._data], self.shape, "bool")

        def __ne__(self, other: Any) -> Any:
            if isinstance(other, _VecTensor):
                return _VecTensor(
                    [a != b for a, b in zip(self._data, other._data, strict=True)],
                    self.shape,
                    "bool",
                )
            return _VecTensor([a != other for a in self._data], self.shape, "bool")

        def __and__(self, other: _VecTensor) -> _VecTensor:
            return _VecTensor(
                [
                    bool(a) and bool(b)
                    for a, b in zip(self._data, other._data, strict=True)
                ],
                self.shape,
                "bool",
            )

        def __or__(self, other: _VecTensor) -> _VecTensor:
            return _VecTensor(
                [
                    bool(a) or bool(b)
                    for a, b in zip(self._data, other._data, strict=True)
                ],
                self.shape,
                "bool",
            )

    vec_torch = types.ModuleType("torch")
    vec_torch.int64 = "int64"  # type: ignore[attr-defined]
    vec_torch.isneginf = lambda t: _VecTensor(
        [v == float("-inf") for v in t._data], t.shape, "bool"
    )  # type: ignore[attr-defined]
    vec_torch.isfinite = lambda t: _VecTensor(
        [math.isfinite(v) for v in t._data], t.shape, "bool"
    )  # type: ignore[attr-defined]
    vec_torch.zeros_like = lambda t: _VecTensor([0.0] * len(t._data), t.shape, t.dtype)  # type: ignore[attr-defined]
    vec_torch.where = lambda cond, a, b: _VecTensor(
        [
            av if c else bv
            for c, av, bv in zip(cond._data, a._data, b._data, strict=True)
        ],
        a.shape,
        a.dtype,
    )  # type: ignore[attr-defined]
    monkeypatch.setitem(sys.modules, "torch", vec_torch)

    vc = _VecTensor([1.0, -float("inf"), 2.0, 3.0], (2, 2), "bfloat16")
    vr = _VecTensor([1.001, -float("inf"), 2.0, 3.0], (2, 2), "bfloat16")
    v_ok, v_abs, _ = compare_family_outputs(vc, vr, op_family="rmsnorm")
    assert v_ok is True
    assert v_abs == pytest.approx(0.001)

    vi1 = _VecTensor([1, 2, 3], (3,), "int64")
    vi2 = _VecTensor([1, 2, 3], (3,), "int64")
    vi_ok, vi_abs, _ = compare_family_outputs(vi1, vi2, op_family="rmsnorm")
    assert vi_ok is True
    assert vi_abs == 0.0


def test_deterministic_10_profile_stress_inputs_and_dtype_safe_bounds() -> None:
    from gpustack_engine_sentinel.verifier_families import (
        STRESS_PROFILE_NAMES,
        generate_stress_inputs,
        safe_amplitude_bound_for_dtype,
    )

    mock_torch = _make_fake_torch_ns()
    for dtype_name, max_finite in (
        ("float16", 65504.0),
        ("float8_e4m3fn", 448.0),
        ("float8_e4m3fnuz", 240.0),
    ):
        defn = {
            "op_type": "fused_add_rmsnorm",
            "axes": {
                "num_tokens": {"type": "var"},
                "hidden_size": {"type": "const", "value": 32},
            },
            "inputs": {
                "x": {"shape": ["num_tokens", "hidden_size"], "dtype": dtype_name},
                "residual": {
                    "shape": ["num_tokens", "hidden_size"],
                    "dtype": dtype_name,
                },
                "weight": {"shape": ["hidden_size"], "dtype": dtype_name},
            },
        }
        cases = generate_stress_inputs(
            mock_torch,
            defn,
            {"axes": {"num_tokens": 512}},
            "cpu",
            op_family="fused_add_rmsnorm",
            max_var_dim=8,
        )
        assert [name for name, _ in cases] == list(STRESS_PROFILE_NAMES)
        by_name = dict(cases)

        # var axis capped at max_var_dim=8 while const hidden_size stays 32.
        assert by_name["base"][0].shape == (8, 32)
        assert by_name["base"][2].shape == (32,)

        # base and repeat must be identical; seed1 and seed2 must differ.
        assert by_name["base"][0]._vals == by_name["repeat"][0]._vals
        assert by_name["seed1"][0]._vals != by_name["seed2"][0]._vals

        # const_rows is uniform 0.5; zero_block zeros first half.
        assert all(v == 0.5 for v in by_name["const_rows"][0]._vals)
        zb = by_name["zero_block"][0]._vals
        assert all(v == 0.0 for v in zb[: len(zb) // 2])

        # Every profile's values stay safely within dtype bounds so (x + residual)^2 never overflows.
        bound = safe_amplitude_bound_for_dtype(dtype_name)
        assert (2.0 * bound) ** 2 < max_finite
        for prof_name, tensors in cases:
            for t in tensors:
                max_mag = max(abs(v) for v in t._vals)
                assert max_mag <= bound + 1e-6, (
                    f"{dtype_name} profile {prof_name} max={max_mag} > safe bound={bound}"
                )
