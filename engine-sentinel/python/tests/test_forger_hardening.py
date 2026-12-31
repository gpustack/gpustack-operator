"""Focused tests for Forge E2E hardening: graph timer, DeviceLauncher fast path, and dynamic hook introspection."""

from __future__ import annotations

import contextlib
import types
from pathlib import Path
from types import SimpleNamespace
from typing import Any

import pytest

from gpustack_engine_sentinel.device_launcher import (
    AbiBinding,
    DeviceLauncher,
    KernelParamSpec,
    LaunchBucket,
    LaunchTable,
    ScalarBinding,
    SpecializationPredicate,
    TensorBinding,
)
from gpustack_engine_sentinel.forge_verifier import (
    TIMING_MODE_COLD_L2_GRAPH,
    TIMING_MODE_EAGER,
    TIMING_MODE_GRAPH,
    _make_call_timer,
    _poison_non_aliased_outputs,
    _select_parent_timing_policy,
    _validate_child_bench_response,
    _verify_outputs_not_poisoned,
    _verify_reference_determinism,
)
from gpustack_engine_sentinel.probe import summarize_raw_trace_events


class _FakeEvent:
    def __init__(
        self, enable_timing: bool = False, elapsed_seq: list[float] | None = None
    ) -> None:
        self.enable_timing = enable_timing
        self._elapsed_seq = elapsed_seq

    def record(self) -> None:
        pass

    def synchronize(self) -> None:
        pass

    def elapsed_time(self, _other: _FakeEvent) -> float:
        if self._elapsed_seq:
            return self._elapsed_seq.pop(0)
        # 50 replays took 0.14 ms total => 0.0028 ms (2.8 us) per call.
        return 0.14


class _FakeGraph:
    def __init__(self) -> None:
        self.replays = 0

    def replay(self) -> None:
        self.replays += 1


class _FakeTensor:
    def __init__(
        self, shape: tuple[int, ...], strides: tuple[int, ...], ptr: int
    ) -> None:
        self.shape = shape
        self._strides = strides
        self._ptr = ptr
        self.dtype = "bfloat16"

    def stride(self) -> tuple[int, ...]:
        return self._strides

    def data_ptr(self) -> int:
        return self._ptr

    def element_size(self) -> int:
        return 2

    def clone(self) -> _FakeTensor:
        return _FakeTensor(self.shape, self._strides, self._ptr)

    def copy_(self, _other: Any) -> None:
        pass


class _StubBackend:
    platform = "cuda"

    def __init__(self) -> None:
        self.launches = 0

    def module_load_data(self, _binary_bytes: bytes) -> tuple[int, int]:
        return 0, 101

    def module_get_function(self, _mod: int, _sym: str) -> tuple[int, int]:
        return 0, 202

    def materialize_function(self, _func: int) -> int:
        return 0

    def set_max_dynamic_smem(self, _func: int, _smem: int) -> int:
        return 0

    def encode_tma_descriptor(self, **_kwargs: Any) -> tuple[int, bytes]:
        return 1, b""

    def launch_prepacked(self, *_args: Any, **_kwargs: Any) -> int:
        self.launches += 1
        return 0


def test_make_call_timer_cuda_graph_divides_by_graph_reps() -> None:
    captures: list[int] = []

    @contextlib.contextmanager
    def _graph_ctx(_g: Any) -> Any:
        captures.append(1)
        yield

    # First call per signature is the 1-call eager probe (~0.004 ms), then graph replays (50 * 0.0028 = 0.14 ms).
    elapsed_seq = [0.004, 0.14, 0.14, 0.004, 0.14]
    fake_torch = SimpleNamespace(
        cuda=SimpleNamespace(
            Event=lambda enable_timing=False: _FakeEvent(
                enable_timing=enable_timing, elapsed_seq=elapsed_seq
            ),
            synchronize=lambda: None,
            CUDAGraph=_FakeGraph,
            graph=_graph_ctx,
        )
    )
    timer = _make_call_timer(fake_torch, "cuda", mode=TIMING_MODE_GRAPH, graph_reps=50)
    calls = [0]

    def _fn(x: _FakeTensor, scale: float = 1.0) -> tuple[_FakeTensor, float]:
        calls[0] += 1
        return x, scale

    arg = _FakeTensor((4, 1024), (1024, 1), 0x1000)
    ms1, out1 = timer(_fn, [arg, 2.0])
    ms2, out2 = timer(_fn, [arg, 2.0])

    assert len(captures) == 1
    # 1 warmup + 1 eager probe + 50 graph capture calls; second invocation replays the cached graph.
    assert calls[0] == 52
    assert out1[1] == 2.0
    assert out2[1] == 2.0
    assert abs(ms1 - 0.0028) < 1e-9
    assert abs(ms2 - 0.0028) < 1e-9

    # Distinct scalar values must not collide on recycled object id() and must capture a new graph.
    ms3, out3 = timer(_fn, [arg, 3.0])
    assert len(captures) == 2
    assert out3[1] == 3.0
    assert abs(ms3 - 0.0028) < 1e-9


def test_parent_timing_policy_cold_l2_empty_graph_and_anti_cheat_guards() -> None:
    import warnings

    # 1. Parent timing policy enforces graph_reps=1 for cold_l2_graph, eager, and all mutable ops.
    assert _select_parent_timing_policy(
        device="cuda", has_cuda_graph=True, op_family="rmsnorm", requested_mode=""
    ) == (TIMING_MODE_COLD_L2_GRAPH, 1, False)
    assert _select_parent_timing_policy(
        device="cuda",
        has_cuda_graph=True,
        op_family="fused_add_rmsnorm",
        requested_mode="graph",
    ) == (TIMING_MODE_GRAPH, 1, True)
    assert _select_parent_timing_policy(
        device="cuda",
        has_cuda_graph=True,
        op_family="rmsnorm",
        requested_mode="graph",
    ) == (TIMING_MODE_GRAPH, 50, False)
    assert _select_parent_timing_policy(
        device="cpu", has_cuda_graph=False, op_family="rmsnorm", requested_mode=""
    ) == (TIMING_MODE_EAGER, 1, False)

    # 2. Anti-cheat rejects child attempting to override mode or graph_reps.
    with pytest.raises(RuntimeError, match="override graph_reps"):
        _validate_child_bench_response(
            {"samples": [0.002, 0.002], "mode": "cold_l2_graph", "graph_reps": 100},
            bench_iters=2,
            expected_mode="cold_l2_graph",
            expected_graph_reps=1,
            parent_wall_ms=10.0,
            overhead_ms=8.0,
            ping_ms=0.5,
            attempt=0,
        )
    with pytest.raises(RuntimeError, match="override timing mode"):
        _validate_child_bench_response(
            {"samples": [0.002, 0.002], "mode": "eager", "graph_reps": 1},
            bench_iters=2,
            expected_mode="cold_l2_graph",
            expected_graph_reps=1,
            parent_wall_ms=10.0,
            overhead_ms=8.0,
            ping_ms=0.5,
            attempt=0,
        )

    # 3. Calibrated L2/restore overhead reconciles fast ~2us kernels cleanly without false rejection.
    samples, host_ms, retry = _validate_child_bench_response(
        {
            "samples": [0.002, 0.002, 0.002],
            "host_enqueue_ms": [0.005, 0.005, 0.005],
            "mode": "cold_l2_graph",
            "graph_reps": 1,
        },
        bench_iters=3,
        expected_mode="cold_l2_graph",
        expected_graph_reps=1,
        parent_wall_ms=12.0,
        overhead_ms=11.0,
        ping_ms=0.5,
        attempt=0,
    )
    assert not retry
    assert len(samples) == 3
    assert len(host_ms) == 3

    # 4. Graph mode with graph_reps=50 reconciles total executed time (sum * 50) against parent wall-clock.
    samples_g, _, retry_g = _validate_child_bench_response(
        {"samples": [0.2, 0.2], "mode": "graph", "graph_reps": 50},
        bench_iters=2,
        expected_mode="graph",
        expected_graph_reps=50,
        parent_wall_ms=21.0,
        overhead_ms=0.0,
        ping_ms=0.5,
        attempt=0,
    )
    assert not retry_g
    assert samples_g == [0.2, 0.2]

    # 5. Empty-graph guard rejects "graph is empty" warning AND < 5% plausibility floor.
    @contextlib.contextmanager
    def _empty_warn_ctx(_g: Any) -> Any:
        warnings.warn(
            "The CUDA Graph is empty. This usually means ...",
            UserWarning,
            stacklevel=2,
        )
        yield

    warn_torch = SimpleNamespace(
        cuda=SimpleNamespace(
            Event=lambda enable_timing=False: _FakeEvent(
                enable_timing=enable_timing, elapsed_seq=[0.05, 0.05]
            ),
            synchronize=lambda: None,
            CUDAGraph=_FakeGraph,
            graph=_empty_warn_ctx,
        )
    )
    warn_timer = _make_call_timer(
        warn_torch,
        "cuda",
        mode=TIMING_MODE_COLD_L2_GRAPH,
        graph_reps=1,
        fail_closed_graph=True,
    )
    with pytest.raises(RuntimeError, match="EMPTY_OR_DEGENERATE_GRAPH"):
        warn_timer(lambda x: x, [_FakeTensor((4, 64), (64, 1), 0x1000)])

    @contextlib.contextmanager
    def _noop_ctx(_g: Any) -> Any:
        yield

    # Eager probe 0.20 ms vs graph replay 0.001 ms (0.5% < 5% floor) -> rejected.
    floor_torch = SimpleNamespace(
        cuda=SimpleNamespace(
            Event=lambda enable_timing=False: _FakeEvent(
                enable_timing=enable_timing, elapsed_seq=[0.20, 0.001]
            ),
            synchronize=lambda: None,
            CUDAGraph=_FakeGraph,
            graph=_noop_ctx,
        )
    )
    floor_timer = _make_call_timer(
        floor_torch,
        "cuda",
        mode=TIMING_MODE_COLD_L2_GRAPH,
        graph_reps=1,
        fail_closed_graph=True,
    )
    with pytest.raises(RuntimeError, match="EMPTY_OR_DEGENERATE_GRAPH"):
        floor_timer(lambda x: x, [_FakeTensor((4, 64), (64, 1), 0x1000)])

    # 6. fail_closed_graph rejects capture failure instead of silently falling back to eager.
    @contextlib.contextmanager
    def _failing_ctx(_g: Any) -> Any:
        raise RuntimeError("capture unsupported")
        yield

    fail_torch = SimpleNamespace(
        cuda=SimpleNamespace(
            Event=lambda enable_timing=False: _FakeEvent(
                enable_timing=enable_timing, elapsed_seq=[0.05]
            ),
            synchronize=lambda: None,
            CUDAGraph=_FakeGraph,
            graph=_failing_ctx,
        )
    )
    fail_timer = _make_call_timer(
        fail_torch,
        "cuda",
        mode=TIMING_MODE_COLD_L2_GRAPH,
        graph_reps=1,
        fail_closed_graph=True,
    )
    with pytest.raises(RuntimeError, match="GRAPH_CAPTURE_FAILED"):
        fail_timer(lambda x: x, [_FakeTensor((4, 64), (64, 1), 0x1000)])

    # 7. Cold-L2 flush uses clean read-only reduction + persisting-L2 reset outside timed events.
    flushes = [0]
    persisting_resets = [0]
    zero_writes = [0]

    def _forbid_zero() -> None:
        zero_writes[0] += 1
        raise AssertionError("dirty zero_() L2 write-flush must not be called")

    flush_buf = SimpleNamespace(zero_=_forbid_zero)
    cold_torch = SimpleNamespace(
        int64="int64",
        sum=lambda buf, dtype=None: (
            flushes.__setitem__(0, flushes[0] + 1),
            (buf, dtype),
        )[1],
        cuda=SimpleNamespace(
            Event=lambda enable_timing=False: _FakeEvent(
                enable_timing=enable_timing, elapsed_seq=[0.05, 0.04]
            ),
            synchronize=lambda: None,
            CUDAGraph=_FakeGraph,
            graph=_noop_ctx,
            cudart=lambda: SimpleNamespace(
                cudaCtxResetPersistingL2Cache=lambda: (
                    persisting_resets.__setitem__(0, persisting_resets[0] + 1) or 0
                )
            ),
        ),
    )
    cold_timer = _make_call_timer(
        cold_torch,
        "cuda",
        mode=TIMING_MODE_COLD_L2_GRAPH,
        graph_reps=1,
        mutable=True,
        l2_flush_buf=flush_buf,
        fail_closed_graph=True,
    )
    ms_c, _ = cold_timer(lambda x: x, [_FakeTensor((4, 64), (64, 1), 0x2000)])
    assert abs(ms_c - 0.04) < 1e-9
    assert flushes[0] == 1
    assert persisting_resets[0] == 1
    assert zero_writes[0] == 0


def test_storage_overlap_safe_output_poisoning_and_reference_determinism() -> None:
    import math

    class _BufTensor:
        def __init__(self, ptr: int, n: int, val: float) -> None:
            self._ptr = ptr
            self._vals = [val] * n
            self.shape = (n,)
            self.dtype = "float32"

        def data_ptr(self) -> int:
            return self._ptr

        def numel(self) -> int:
            return len(self._vals)

        def element_size(self) -> int:
            return 4

        def fill_(self, v: float) -> None:
            self._vals = [float(v)] * len(self._vals)

        def clone(self) -> _BufTensor:
            t = _BufTensor(self._ptr + 0x10000, len(self._vals), 0.0)
            t._vals = list(self._vals)
            return t

        def detach(self) -> _BufTensor:
            return self

        def cpu(self) -> _BufTensor:
            return self

    class _FakeBool:
        def __init__(self, val: bool) -> None:
            self._v = val

        def all(self) -> _FakeBool:
            return self

        def item(self) -> bool:
            return self._v

    fake_torch = SimpleNamespace(
        isnan=lambda t: _FakeBool(all(math.isnan(v) for v in t._vals))
    )

    # Case A: fused_add_rmsnorm (aliasOf: 1 -> residual_out aliases input[1]).
    x_in = _BufTensor(0x1000, 8, 1.0)
    res_in = _BufTensor(0x2000, 8, 2.5)
    w_in = _BufTensor(0x3000, 8, 1.0)
    out_disjoint = _BufTensor(0x4000, 8, 0.5)
    res_aliased = _BufTensor(0x2000, 8, 2.5)  # overlaps res_in!

    poisoned = _poison_non_aliased_outputs(
        (out_disjoint, res_aliased), [x_in, res_in, w_in], fake_torch
    )
    assert poisoned == [out_disjoint]
    assert all(math.isnan(v) for v in out_disjoint._vals)
    # Aliased residual MUST remain untouched!
    assert res_aliased._vals == [2.5] * 8
    with pytest.raises(RuntimeError, match="EMPTY_OR_DEGENERATE_GRAPH"):
        _verify_outputs_not_poisoned(poisoned, fake_torch)
    # After kernel writes finite values into out_disjoint, check passes.
    out_disjoint.fill_(3.0)
    _verify_outputs_not_poisoned(poisoned, fake_torch)

    # Case B: linear_attention_recurrent (aliasOf: 3 -> next_state overlaps input[3]).
    q, k, v = (
        _BufTensor(0x5000, 4, 1.0),
        _BufTensor(0x5100, 4, 1.0),
        _BufTensor(0x5200, 4, 1.0),
    )
    state_in = _BufTensor(0x5300, 8, 7.0)
    state_view_alias = _BufTensor(
        0x5308, 4, 7.0
    )  # partial interior overlap with state_in!
    out_la = _BufTensor(0x6000, 4, 0.25)
    poisoned_la = _poison_non_aliased_outputs(
        (out_la, state_view_alias), [q, k, v, state_in], fake_torch
    )
    assert poisoned_la == [out_la]
    assert state_view_alias._vals == [7.0] * 4

    # Case C: 3x reference self-reproducibility check passes deterministic ref, rejects stateful ref.
    det_in = [_BufTensor(0x7000, 4, 1.5)]
    _verify_reference_determinism(
        fake_torch, lambda t: t, det_in, op_family="rmsnorm", cuda_sync=None
    )

    counter = [0]

    def _nondet_ref(t: _BufTensor) -> _BufTensor:
        counter[0] += 1
        out = t.clone()
        out.fill_(float(counter[0]))
        return out

    with pytest.raises(RuntimeError, match="REFERENCE_NON_DETERMINISTIC"):
        _verify_reference_determinism(
            fake_torch, _nondet_ref, det_in, op_family="rmsnorm", cuda_sync=None
        )


def test_device_launcher_fresh_outputs_fast_path_and_negative_stride_guard() -> None:
    table = LaunchTable(
        schema_version="gpustack-kernel-launch/v1",
        source_dsl="triton",
        architecture="sm_89",
        min_driver_version="550.0",
        toolkit_version="12.9",
        max_workspace_bytes=0,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(name="x", dtype="bf16", min_align_bytes=16),
                TensorBinding(name="w", dtype="bf16", min_align_bytes=16),
            ),
            outputs=(TensorBinding(name="out", dtype="bf16", min_align_bytes=16),),
            scalars=(ScalarBinding(name="eps", kind="f32"),),
        ),
        specialization_predicates=(
            SpecializationPredicate(
                kind="stride_eq", target="input:0", dim=-1, value=1
            ),
        ),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=None,
                kernel_symbol="run",
                grid_expr=("num_tokens", "1", "1"),
                block_dims=(128, 1, 1),
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="input_ptr:1"),
                    KernelParamSpec(offset=16, size=8, source="output_ptr:0"),
                    KernelParamSpec(offset=24, size=4, source="scalar:eps"),
                ),
            ),
        ),
    )
    backend = _StubBackend()
    launcher = DeviceLauncher(table, binary_bytes=b"\x7fELF", backend=backend)

    x = _FakeTensor((8, 1024), (1024, 1), 0x1000)
    w = _FakeTensor((1024,), (1,), 0x8000)
    out = _FakeTensor((8, 1024), (1024, 1), 0x9000)

    res = launcher.launch_tensors(
        [x, w], [out], {"eps": 1e-6}, stream_ptr=1, fresh_outputs=True
    )
    assert res.ok
    assert backend.launches == 1

    # Negative stride must still fail closed on the fresh_outputs fast path.
    bad_x = _FakeTensor((8, 1024), (-1024, 1), 0x1000)
    bad_res = launcher.launch_tensors(
        [bad_x, w], [out], {"eps": 1e-6}, stream_ptr=1, fresh_outputs=True
    )
    assert not bad_res.ok
    assert bad_res.reason == "shape_mismatches"


def test_bootstrap_hook_targets_contain_zero_layer_or_op_modules() -> None:
    """Guardrail: __init__._HOOK_TARGETS only hooks engine lifecycle/control-plane modules."""
    import gpustack_engine_sentinel as sentinel_init

    for target in sentinel_init._HOOK_TARGETS:
        assert ".layers." not in target, f"Unexpected layer hook in sentinel: {target}"
        assert "custom_op" not in target, f"Unexpected op hook in sentinel: {target}"
        assert "fused_moe" not in target, f"Unexpected MoE hook in sentinel: {target}"


def test_raw_probe_metadata_and_event_summarization_are_op_agnostic() -> None:
    """Verify vLLM/SGLang workers emit op-agnostic raw metadata and raw Kineto summaries."""
    from gpustack_engine_sentinel.sglang.hooks import SGLangSentinelBackend
    from gpustack_engine_sentinel.vllm.utility import _extract_worker_raw_metadata

    hf_cfg = types.SimpleNamespace(
        intermediate_size=6144,
        moe_intermediate_size=768,
        num_experts=128,
        num_experts_per_tok=8,
        num_key_value_heads=4,
    )
    vllm_model_cfg = types.SimpleNamespace(
        hidden_size=2048,
        head_size=128,
        vocab_size=151936,
        dtype="bfloat16",
        hf_config=hf_cfg,
        get_num_attention_heads=lambda _pc: 32,
        get_num_kv_heads=lambda _pc: 4,
    )

    class _FakeParam:
        def __init__(self, shape: tuple[int, ...]) -> None:
            self.shape = shape

    class _FakeMoE:
        def __init__(self) -> None:
            self.w13_weight = _FakeParam((128, 1536, 2048))
            self.top_k = 8

    class _FakeModel:
        def named_modules(self) -> list[tuple[str, Any]]:
            return [("layers.0.moe", _FakeMoE())]

    worker = types.SimpleNamespace(
        model_config=vllm_model_cfg,
        parallel_config=types.SimpleNamespace(tensor_parallel_size=1),
        model_runner=types.SimpleNamespace(model=_FakeModel()),
    )
    vllm_meta = _extract_worker_raw_metadata(worker, observed_tokens=8)
    assert vllm_meta["observed_tokens"] == 8
    assert vllm_meta["hf_config"]["num_experts"] == 128
    assert vllm_meta["model_config"]["num_key_value_heads"] == 4
    assert vllm_meta["live_modules"][0]["weight_shapes"]["w13_weight"] == [
        128,
        1536,
        2048,
    ]

    sgl_tm = types.SimpleNamespace(
        model_config=types.SimpleNamespace(
            hidden_size=4096,
            head_dim=128,
            num_attention_heads=32,
            num_key_value_heads=8,
            vocab_size=151936,
            hf_config=hf_cfg,
        ),
        server_args=types.SimpleNamespace(tp_size=1),
    )
    sgl_meta = SGLangSentinelBackend._extract_sglang_raw_metadata(sgl_tm)
    assert sgl_meta["model_config"]["num_key_value_heads"] == 8
    assert sgl_meta["hf_config"]["moe_intermediate_size"] == 768

    summary = summarize_raw_trace_events(
        [
            {"name": "rotary_embedding_kernel", "dur": 120.0, "ts": 100.0},
            {"name": "fused_moe_kernel", "dur": 850.0, "ts": 250.0},
            {"name": "topk_softmax", "dur": 90.0, "ts": 1150.0},
            {"name": "cpu_only_op", "cat": "cpu_op", "dur": 500.0},
        ]
    )
    assert [e["name"] for e in summary["raw_events"]] == [
        "fused_moe_kernel",
        "rotary_embedding_kernel",
        "topk_softmax",
    ]
    assert summary["window_elapsed_us"] == 1140.0


def test_clean_readonly_l2_flush_allocation_and_persisting_reset_fallbacks() -> None:
    from gpustack_engine_sentinel.forge_verifier import (
        DEFAULT_L2_FLUSH_MAX_BYTES,
        DEFAULT_L2_FLUSH_MIN_BYTES,
        _allocate_l2_flush_buffer,
        _flush_l2_cache,
        _reset_persisting_l2_cache,
    )

    # 1. Buffer allocates non-zero random int32 data sized [64 MiB, 256 MiB] (and None on CPU).
    seen_allocs: list[tuple[int, int, tuple[int, ...], Any, Any]] = []

    def _make_torch(l2_bytes: int, cudart_obj: Any = None) -> Any:
        cuda_ns = SimpleNamespace(
            current_device=lambda: 0,
            get_device_properties=lambda _idx: SimpleNamespace(L2_cache_size=l2_bytes),
        )
        if cudart_obj is not None:
            cuda_ns.cudart = lambda: cudart_obj
        return SimpleNamespace(
            int32="int32",
            int64="int64",
            randint=lambda lo, hi, shape, dtype=None, device=None: (
                seen_allocs.append((lo, hi, shape, dtype, device)),
                SimpleNamespace(shape=shape, dtype=dtype, device=device),
            )[1],
            sum=lambda buf, dtype=None: ("sum_sink", buf, dtype),
            cuda=cuda_ns,
        )

    assert _allocate_l2_flush_buffer(_make_torch(32 * 1024 * 1024), "cpu") is None

    buf_small = _allocate_l2_flush_buffer(_make_torch(8 * 1024 * 1024), "cuda")
    assert buf_small is not None
    assert seen_allocs[-1] == (
        0x01010101,
        0x7F7F7F7F,
        (DEFAULT_L2_FLUSH_MIN_BYTES // 4,),
        "int32",
        "cuda",
    )

    buf_large = _allocate_l2_flush_buffer(_make_torch(256 * 1024 * 1024), "cuda")
    assert buf_large is not None
    assert seen_allocs[-1] == (
        0x01010101,
        0x7F7F7F7F,
        (DEFAULT_L2_FLUSH_MAX_BYTES // 4,),
        "int32",
        "cuda",
    )

    # 2. _flush_l2_cache invokes cudaCtxResetPersistingL2Cache when present and uses read-only sum.
    resets = [0]
    cuda_torch = _make_torch(
        50 * 1024 * 1024,
        cudart_obj=SimpleNamespace(
            cudaCtxResetPersistingL2Cache=lambda: (
                resets.__setitem__(0, resets[0] + 1) or 0
            )
        ),
    )

    class _NoZeroBuf:
        def zero_(self) -> None:
            raise AssertionError("zero_() must never be called during L2 flush")

    sink = _flush_l2_cache(_NoZeroBuf(), cuda_torch)
    assert resets[0] == 1
    assert sink[0] == "sum_sink" and sink[2] == "int64"

    # 3. Gracefully skips when cudart or cudaCtxResetPersistingL2Cache is absent (ROCm/CPU) or errors.
    rocm_torch = _make_torch(256 * 1024 * 1024, cudart_obj=None)
    assert _reset_persisting_l2_cache(rocm_torch) is False
    assert _flush_l2_cache(_NoZeroBuf(), rocm_torch)[0] == "sum_sink"

    older_rt_torch = _make_torch(32 * 1024 * 1024, cudart_obj=SimpleNamespace())
    assert _reset_persisting_l2_cache(older_rt_torch) is False

    err_rt_torch = _make_torch(
        32 * 1024 * 1024,
        cudart_obj=SimpleNamespace(
            cudaCtxResetPersistingL2Cache=lambda: (_ for _ in ()).throw(
                RuntimeError("unsupported")
            )
        ),
    )
    assert _reset_persisting_l2_cache(err_rt_torch) is False
    assert _flush_l2_cache(_NoZeroBuf(), err_rt_torch)[0] == "sum_sink"


def test_guard_row_overrun_canary_float_and_int_eager_and_graph() -> None:
    import math

    from gpustack_engine_sentinel.forge_verifier import (
        DEFAULT_GUARD_CANARY_ROWS,
        _run_with_guard_row_canary,
        verify_multi_buffer_cuda_graph_parity,
    )

    class _SliceableBufTensor:
        _NEXT_PTR = 0x500000

        def __init__(
            self,
            shape: tuple[int, ...],
            *,
            dtype: str = "float32",
            backing: list[Any] | None = None,
            offset: int = 0,
            ptr: int | None = None,
        ) -> None:
            self.shape = tuple(int(d) for d in shape)
            self.dtype = dtype
            self.device = "cuda"
            self._offset = offset
            n = 1
            for d in self.shape:
                n *= d
            self._backing = backing if backing is not None else [0] * n
            if ptr is None:
                ptr = _SliceableBufTensor._NEXT_PTR
                _SliceableBufTensor._NEXT_PTR += 0x10000
            self._ptr = ptr

        @property
        def _vals(self) -> list[Any]:
            n = self.numel()
            return self._backing[self._offset : self._offset + n]

        def numel(self) -> int:
            n = 1
            for d in self.shape:
                n *= d
            return n

        def element_size(self) -> int:
            return 2 if self.dtype in ("bfloat16", "float16") else 4

        def data_ptr(self) -> int:
            return self._ptr

        def fill_(self, val: Any) -> _SliceableBufTensor:
            n = self.numel()
            for i in range(self._offset, self._offset + n):
                self._backing[i] = val
            return self

        def __getitem__(self, key: Any) -> _SliceableBufTensor:
            if isinstance(key, slice):
                start = 0 if key.start is None else int(key.start)
                stop = self.shape[0] if key.stop is None else int(key.stop)
                row_width = self.numel() // max(1, self.shape[0])
                new_shape = (stop - start, *self.shape[1:])
                return _SliceableBufTensor(
                    new_shape,
                    dtype=self.dtype,
                    backing=self._backing,
                    offset=self._offset + start * row_width,
                    ptr=self._ptr + start * row_width * self.element_size(),
                )
            raise TypeError(f"Unsupported slice: {key!r}")

        def clone(self) -> _SliceableBufTensor:
            return _SliceableBufTensor(
                self.shape, dtype=self.dtype, backing=list(self._vals)
            )

        def copy_(self, src: _SliceableBufTensor) -> _SliceableBufTensor:
            vals = src._vals
            for i, v in enumerate(vals):
                self._backing[self._offset + i] = v
            return self

        def detach(self) -> _SliceableBufTensor:
            return self

        def cpu(self) -> _SliceableBufTensor:
            return self

    class _ReplayGraph:
        def __init__(self) -> None:
            self.fn: Any = None

        def replay(self) -> None:
            assert self.fn is not None
            self.fn()

    captured_graphs: list[_ReplayGraph] = []

    @contextlib.contextmanager
    def _capture_ctx(g: _ReplayGraph, pool: Any = None) -> Any:
        del pool
        captured_graphs.append(g)
        yield

    fake_torch = SimpleNamespace(
        empty=lambda shape, dtype="float32", device="cuda": _SliceableBufTensor(
            tuple(shape), dtype=dtype
        ),
        cuda=SimpleNamespace(
            synchronize=lambda: None,
            CUDAGraph=_ReplayGraph,
            graph=_capture_ctx,
            graph_pool_handle=lambda: "pool-0",
        ),
    )

    # 1. Float/FP8 and int eager canary checks pass on clean writes and fail closed on overrun.
    for dt, val_fn in (
        ("bfloat16", lambda v: float(v) * 2.0),
        ("float8_e4m3fn", lambda v: float(v) * 2.0),
        ("int32", lambda v: int(v) + 7),
    ):
        x = _SliceableBufTensor((4, 2), dtype=dt, backing=[1, 2, 3, 4, 5, 6, 7, 8])
        seen_out_backing_len = [0]

        def _make_cand(
            overrun: bool,
            _val_fn: Any = val_fn,
            _seen_len: list[int] = seen_out_backing_len,
        ) -> Any:
            def _cand(
                inp: _SliceableBufTensor, *, out: _SliceableBufTensor | None = None
            ) -> _SliceableBufTensor:
                if out is None:
                    res = _SliceableBufTensor(inp.shape, dtype=inp.dtype)
                else:
                    res = out
                    _seen_len[0] = len(res._backing)
                for i, v in enumerate(inp._vals):
                    res._backing[res._offset + i] = _val_fn(v)
                if overrun and out is not None:
                    # Simulate unpredicated M-tail tile store writing into row M.
                    res._backing[res._offset + inp.numel()] = _val_fn(1)
                return res

            return _cand

        clean_out = _run_with_guard_row_canary(
            fake_torch, _make_cand(False), [x], label=f"clean-{dt}"
        )
        assert clean_out.shape == (4, 2)
        assert seen_out_backing_len[0] == (4 + DEFAULT_GUARD_CANARY_ROWS) * 2
        if dt == "int32":
            assert clean_out._vals == [8, 9, 10, 11, 12, 13, 14, 15]
        else:
            assert all(math.isfinite(float(v)) for v in clean_out._vals)

        with pytest.raises(RuntimeError, match="GUARD_ROW_OVERRUN"):
            _run_with_guard_row_canary(
                fake_torch, _make_cand(True), [x], label=f"overrun-{dt}"
            )

    # 2. Graph-replay canary catches overrun during replay AND verifies re-poisoning across rounds.
    def _make_graph_cand(overrun_on_replay: bool) -> Any:
        def _cand(
            inp: _SliceableBufTensor, *, out: _SliceableBufTensor | None = None
        ) -> _SliceableBufTensor:
            target = (
                out
                if out is not None
                else _SliceableBufTensor(inp.shape, dtype=inp.dtype)
            )

            def _exec() -> None:
                for i, v in enumerate(inp._vals):
                    target._backing[target._offset + i] = float(v) * 2.0
                if overrun_on_replay and out is not None:
                    target._backing[target._offset + inp.numel() + 1] = 1.25

            _exec()
            if captured_graphs:
                captured_graphs[-1].fn = _exec
            return target

        return _cand

    def _ref(inp: _SliceableBufTensor) -> _SliceableBufTensor:
        return _SliceableBufTensor(
            inp.shape, dtype=inp.dtype, backing=[float(v) * 2.0 for v in inp._vals]
        )

    b0 = [_SliceableBufTensor((2, 2), dtype="float32", backing=[1.0, 2.0, 3.0, 4.0])]
    b1 = [_SliceableBufTensor((2, 2), dtype="float32", backing=[5.0, 6.0, 7.0, 8.0])]
    rounds = [
        [
            [
                [
                    _SliceableBufTensor(
                        (2, 2), dtype="float32", backing=[10.0, 11.0, 12.0, 13.0]
                    )
                ],
                [
                    _SliceableBufTensor(
                        (2, 2), dtype="float32", backing=[-4.0, -3.0, -2.0, -1.0]
                    )
                ],
            ],
            [
                [
                    _SliceableBufTensor(
                        (2, 2), dtype="float32", backing=[20.0, 21.0, 22.0, 23.0]
                    )
                ],
                [
                    _SliceableBufTensor(
                        (2, 2), dtype="float32", backing=[-8.0, -7.0, -6.0, -5.0]
                    )
                ],
            ],
        ]
    ]

    captured_graphs.clear()
    ok_res = verify_multi_buffer_cuda_graph_parity(
        cand_fn=_make_graph_cand(False),
        ref_fn=_ref,
        torch_mod=fake_torch,
        bucket_arg_sets=[[b0, b1]],
        mutated_rounds=rounds,
    )
    assert ok_res["passed"] is True

    captured_graphs.clear()
    bad_res = verify_multi_buffer_cuda_graph_parity(
        cand_fn=_make_graph_cand(True),
        ref_fn=_ref,
        torch_mod=fake_torch,
        bucket_arg_sets=[[b0, b1]],
        mutated_rounds=rounds,
    )
    assert bad_res["passed"] is False
    assert "GUARD_ROW_OVERRUN" in bad_res["reason"]


def test_stale_replay_distance_check_unit_and_graph_integration() -> None:
    from gpustack_engine_sentinel.forge_verifier import (
        _check_stale_replay_distance,
        verify_multi_buffer_cuda_graph_parity,
    )

    class _SimpleTensor:
        _NEXT_PTR = 0x700000

        def __init__(
            self,
            vals: list[float | int],
            shape: tuple[int, ...],
            *,
            dtype: str = "float32",
            ptr: int | None = None,
        ) -> None:
            self._vals = list(vals)
            self.shape = tuple(shape)
            self.dtype = dtype
            self.device = "cuda"
            if ptr is None:
                ptr = _SimpleTensor._NEXT_PTR
                _SimpleTensor._NEXT_PTR += 0x10000
            self._ptr = ptr

        def numel(self) -> int:
            return len(self._vals)

        def data_ptr(self) -> int:
            return self._ptr

        def clone(self) -> _SimpleTensor:
            return _SimpleTensor(list(self._vals), self.shape, dtype=self.dtype)

        def copy_(self, src: _SimpleTensor) -> _SimpleTensor:
            self._vals = list(src._vals)
            return self

        def detach(self) -> _SimpleTensor:
            return self

        def cpu(self) -> _SimpleTensor:
            return self

    # 1. Direct unit checks: fresh passes, stale fails, partial-row stale fails, identical ref skips cleanly.
    ref_old = _SimpleTensor([1.0, 2.0, 3.0, 4.0], (2, 2))
    ref_new = _SimpleTensor([1.5, 2.5, 3.5, 4.5], (2, 2))

    ok_fresh, _ = _check_stale_replay_distance(
        _SimpleTensor([1.49, 2.51, 3.49, 4.51], (2, 2)), ref_new, ref_old
    )
    assert ok_fresh is True

    ok_stale, reason_stale = _check_stale_replay_distance(
        _SimpleTensor([1.0, 2.0, 3.0, 4.0], (2, 2)), ref_new, ref_old
    )
    assert ok_stale is False
    assert "STALE_REPLAY_DETECTED" in reason_stale

    # Row 0 updated, row 1 still stale from ref_old -> caught by per-row stale distance check!
    ok_partial, reason_partial = _check_stale_replay_distance(
        _SimpleTensor([1.5, 2.5, 3.0, 4.0], (2, 2)), ref_new, ref_old
    )
    assert ok_partial is False
    assert "STALE_REPLAY_DETECTED" in reason_partial

    # Identical ref_new == ref_old never false-fails.
    ok_same, _ = _check_stale_replay_distance(ref_old, ref_old, ref_old)
    assert ok_same is True

    # Discrete/int stale replay detection.
    int_old = _SimpleTensor([1, 2, 3, 4], (2, 2), dtype="int32")
    int_new = _SimpleTensor([5, 6, 7, 8], (2, 2), dtype="int32")
    assert _check_stale_replay_distance(int_new, int_new, int_old)[0] is True
    assert _check_stale_replay_distance(int_old, int_new, int_old)[0] is False

    # 2. Integration with verify_multi_buffer_cuda_graph_parity:
    # A stale replay stuck at capture-time values is rejected with STALE_REPLAY_DETECTED.
    class _StaleGraph:
        def replay(self) -> None:
            # Does not re-read mutated static input -> output stays stuck at capture-time values.
            return None

    @contextlib.contextmanager
    def _ctx(_g: _StaleGraph, pool: Any = None) -> Any:
        del pool
        yield

    stale_torch = SimpleNamespace(
        cuda=SimpleNamespace(
            synchronize=lambda: None,
            CUDAGraph=_StaleGraph,
            graph=_ctx,
            graph_pool_handle=lambda: "pool-stale",
        )
    )

    def _stale_cand(inp: _SimpleTensor) -> _SimpleTensor:
        return _SimpleTensor([float(v) * 2.0 for v in inp._vals], inp.shape)

    b0 = [_SimpleTensor([1.0, 2.0, 3.0, 4.0], (2, 2))]
    b1 = [_SimpleTensor([2.0, 3.0, 4.0, 5.0], (2, 2))]
    rounds = [
        [
            [
                [_SimpleTensor([5.0, 6.0, 7.0, 8.0], (2, 2))],
                [_SimpleTensor([-3.0, -2.0, -1.0, 0.0], (2, 2))],
            ],
            [
                [_SimpleTensor([6.0, 7.0, 8.0, 9.0], (2, 2))],
                [_SimpleTensor([-4.0, -3.0, -2.0, -1.0], (2, 2))],
            ],
        ]
    ]
    res = verify_multi_buffer_cuda_graph_parity(
        cand_fn=_stale_cand,
        ref_fn=_stale_cand,
        torch_mod=stale_torch,
        bucket_arg_sets=[[b0, b1]],
        mutated_rounds=rounds,
        atol=1e-2,
        rtol=1e-2,
    )
    assert res["passed"] is False
    assert "STALE_REPLAY_DETECTED" in res["reason"]


def test_stale_replay_bit_exact_bf16_row_quantization_and_warning_on_fault(
    caplog: pytest.LogCaptureFixture,
) -> None:
    import logging

    from gpustack_engine_sentinel.forge_verifier import _check_stale_replay_distance

    class _QuantTensor:
        def __init__(
            self, vals: list[float], shape: tuple[int, ...], dtype: str
        ) -> None:
            self._vals = list(vals)
            self.shape = tuple(shape)
            self.dtype = dtype

        def numel(self) -> int:
            return len(self._vals)

    # Bit-exact BF16 quantization of FP32 ref_new=3.8510 is 3.84375, closer to ref_old=3.8440
    # than ref_new=3.8510, yet delta=0.0070 is well below 4 * rtol * scale -> MUST PASS.
    ro = _QuantTensor([3.8440, 1.0000], (2, 1), dtype="float32")
    rn = _QuantTensor([3.8510, 4.0000], (2, 1), dtype="float32")
    cand = _QuantTensor([3.84375, 4.0000], (2, 1), dtype="bfloat16")
    ok, reason = _check_stale_replay_distance(cand, rn, ro, atol=1e-2, rtol=1e-2)
    assert ok is True, reason

    # FP8 e4m3fn 1-ULP quantization (delta ~ 5% < 4 * 2e-2 = 8%) also passes without false positive.
    fp8_ro = _QuantTensor([1.00, 1.00], (2, 1), dtype="float32")
    fp8_rn = _QuantTensor([1.05, 3.00], (2, 1), dtype="float32")
    fp8_cand = _QuantTensor([1.00, 3.00], (2, 1), dtype="float8_e4m3fn")
    ok_fp8, reason_fp8 = _check_stale_replay_distance(
        fp8_cand, fp8_rn, fp8_ro, atol=1e-2, rtol=1e-2
    )
    assert ok_fp8 is True, reason_fp8

    # Uninspectable tensor logs a warning instead of failing open silently.
    class _BrokenTensor:
        shape = (2, 2)
        dtype = "float32"

        def tolist(self) -> list[float]:
            raise RuntimeError("simulated copy fault")

    with caplog.at_level(logging.WARNING):
        ok_broken, _ = _check_stale_replay_distance(
            _BrokenTensor(), _BrokenTensor(), _BrokenTensor(), label="broken-slot"
        )
    assert ok_broken is True
    assert any("stale-replay check skipped" in rec.message for rec in caplog.records)


def test_guard_row_byte_cap_nanless_fp6_fallback_and_structured_slot_key(
    tmp_path: Path,
) -> None:
    from gpustack_engine_sentinel.forge_verifier import (
        MAX_GUARD_CANARY_BYTES,
        VerificationThresholds,
        _allocate_guard_row_backing,
        _check_guard_row_canary,
        _save_tensor_payload,
        _verify_graph_gate_outputs,
    )

    allocated_shapes: list[tuple[int, ...]] = []

    class _LightSliceTensor:
        def __init__(
            self,
            shape: tuple[int, ...],
            *,
            dtype: str = "bfloat16",
            elem_size: int = 2,
            saturate_nan: bool = False,
            cell: list[Any] | None = None,
        ) -> None:
            self.shape = tuple(int(d) for d in shape)
            self.dtype = dtype
            self._elem_size = elem_size
            self._saturate_nan = saturate_nan
            self._cell = cell if cell is not None else [0.0]
            self.device = "cuda"

        def element_size(self) -> int:
            return self._elem_size

        def data_ptr(self) -> int:
            return 0x1000

        def fill_(self, val: Any) -> _LightSliceTensor:
            if self._saturate_nan and isinstance(val, float) and val != val:
                self._cell[0] = 6.0
            else:
                self._cell[0] = val
            return self

        @property
        def _vals(self) -> list[Any]:
            # Only allocate a compact representative slice for small test tensors.
            n = 1
            for d in self.shape:
                n *= d
            return [self._cell[0]] * min(n, 16)

        def __getitem__(self, key: slice) -> _LightSliceTensor:
            start = 0 if key.start is None else int(key.start)
            stop = self.shape[0] if key.stop is None else int(key.stop)
            return _LightSliceTensor(
                (stop - start, *self.shape[1:]),
                dtype=self.dtype,
                elem_size=self._elem_size,
                saturate_nan=self._saturate_nan,
                cell=self._cell,
            )

    def _empty(
        shape: tuple[int, ...], dtype: str = "bfloat16", device: str = "cuda"
    ) -> Any:
        del device
        allocated_shapes.append(tuple(shape))
        return _LightSliceTensor(
            tuple(shape),
            dtype=dtype,
            elem_size=2 if dtype == "bfloat16" else 1,
            saturate_nan=(dtype == "float6_e3m2fn"),
        )

    fake_torch = SimpleNamespace(empty=_empty)

    # 1. 3D BF16 tensor (2, 1024, 1024): row_bytes = 2 MiB -> capped to 16 MiB // 2 MiB = 8 guard rows.
    t_3d = _LightSliceTensor((2, 1024, 1024), dtype="bfloat16", elem_size=2)
    alloc_3d = _allocate_guard_row_backing(fake_torch, t_3d, guard_rows=64)
    assert alloc_3d is not None
    backing_3d, view_3d, _ = alloc_3d
    assert view_3d.shape == (2, 1024, 1024)
    assert backing_3d.shape == (
        2 + (MAX_GUARD_CANARY_BYTES // (2 * 1024 * 1024)),
        1024,
        1024,
    )
    assert allocated_shapes[-1] == (10, 1024, 1024)

    # 2. Huge 3D BF16 tensor (1, 4096, 8192): row_bytes = 64 MiB > 16 MiB cap -> returns None cleanly.
    t_huge = _LightSliceTensor((1, 4096, 8192), dtype="bfloat16", elem_size=2)
    assert _allocate_guard_row_backing(fake_torch, t_huge, guard_rows=64) is None

    # 3. NaN-less FP6 format saturating fill_(nan) falls back to finite poison (-3.5) and catches overrun.
    t_fp6 = _LightSliceTensor(
        (2, 2), dtype="float6_e3m2fn", elem_size=1, saturate_nan=True
    )
    alloc_fp6 = _allocate_guard_row_backing(fake_torch, t_fp6, guard_rows=4)
    assert alloc_fp6 is not None
    backing_fp6, _view_fp6, poison_fp6 = alloc_fp6
    assert poison_fp6 == ("value", -3.5)
    _check_guard_row_canary(backing_fp6, 2, poison_fp6, fake_torch)
    backing_fp6._cell[0] = 1.0
    with pytest.raises(RuntimeError, match="GUARD_ROW_OVERRUN"):
        _check_guard_row_canary(backing_fp6, 2, poison_fp6, fake_torch)

    # 4. _verify_graph_gate_outputs uses explicit structured (bk_idx, buf_idx) slot keys
    #    independent of display label formatting.
    class _PayloadTensor:
        def __init__(self, vals: list[float], shape: tuple[int, ...]) -> None:
            self._vals = list(vals)
            self.shape = tuple(shape)
            self.dtype = "float32"

        def numel(self) -> int:
            return len(self._vals)

        def clone(self) -> _PayloadTensor:
            return _PayloadTensor(list(self._vals), self.shape)

        def detach(self) -> _PayloadTensor:
            return self

        def cpu(self) -> _PayloadTensor:
            return self

    stale_out_path = tmp_path / "stale_out.bin"
    init_in = [_PayloadTensor([1.0, 2.0, 3.0, 4.0], (2, 2))]
    mutated_in = [_PayloadTensor([10.0, 20.0, 30.0, 40.0], (2, 2))]
    # Candidate returns stale init output instead of mutated output.
    stale_cand = _PayloadTensor([1.0, 2.0, 3.0, 4.0], (2, 2))
    load_torch = SimpleNamespace(
        _FakeTensor=lambda vals, shape, dtype="float32": _PayloadTensor(vals, shape),
        float32="float32",
    )
    _save_tensor_payload(load_torch, stale_cand, stale_out_path)
    gate_ok, _, _, report = _verify_graph_gate_outputs(
        torch_mod=load_torch,
        ref_fn=lambda x: x,
        io_dir=tmp_path,
        op_family="rmsnorm",
        thresholds=VerificationThresholds(atol=1e-2, rtol=1e-2),
        cuda_sync=None,
        graph_gate_spec={"bucket_init_paths": [["init"]]},
        graph_zero_token_out_path=None,
        graph_non_contig_check=None,
        graph_replay_checks=[
            (stale_out_path, mutated_in, "custom-display-label-no-round-token", (0, 0))
        ],
        graph_replay_init_refs={(0, 0): init_in},
    )
    assert gate_ok is False
    assert "STALE_REPLAY_DETECTED" in report["reason"]


def test_is_rocm_torch_strict_detection() -> None:
    from gpustack_engine_sentinel.forge_verifier import _is_rocm_torch

    assert (
        _is_rocm_torch(
            SimpleNamespace(version=SimpleNamespace(hip="10.1.0", cuda=None))
        )
        is True
    )
    assert (
        _is_rocm_torch(SimpleNamespace(version=SimpleNamespace(hip="", cuda=None)))
        is False
    )
    assert (
        _is_rocm_torch(SimpleNamespace(version=SimpleNamespace(hip="   ", cuda=None)))
        is False
    )
    assert (
        _is_rocm_torch(SimpleNamespace(version=SimpleNamespace(hip=None, cuda="12.9")))
        is False
    )
    assert _is_rocm_torch(SimpleNamespace()) is False
    assert _is_rocm_torch(None) is False


def test_rocm_no_intercept_env_guard_and_child_allowlist(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    import os

    from gpustack_engine_sentinel import forge_baseline as fb
    from gpustack_engine_sentinel.forge_verifier import (
        _build_isolated_child_env,
        _is_rocm_host_env,
        configure_rocm_no_intercept_env,
    )

    real_exists = Path.exists

    # 1. ROCm host environment: sets suppression vars, strips tool-injection vars, and preserves in child env.
    def _rocm_exists(self: Path) -> bool:
        s = str(self)
        if s == "/proc/driver/nvidia/version":
            return False
        if s == "/dev/kfd":
            return True
        return real_exists(self)

    monkeypatch.setattr(Path, "exists", _rocm_exists)
    monkeypatch.delenv("CUDA_VISIBLE_DEVICES", raising=False)
    monkeypatch.delenv("HSA_TOOLS_DISABLE_REGISTER", raising=False)
    monkeypatch.delenv("ROCPROFILER_REGISTER_ENABLED", raising=False)
    monkeypatch.delenv("ROCPROFILER_SET_ROCPROFILER_REGISTER_LIBRARY", raising=False)
    monkeypatch.setenv("ROCM_PATH", "/opt/rocm")
    monkeypatch.setenv("ROCM_HOME", "/opt/rocm")
    monkeypatch.setenv("HIP_PATH", "/opt/rocm/hip")
    monkeypatch.setenv("HIP_CLANG_PATH", "/opt/rocm/lib/llvm/bin")
    monkeypatch.setenv("HIP_DEVICE_LIB_PATH", "/opt/rocm/amdgcn/bitcode")
    monkeypatch.setenv("HSA_TOOLS_LIB", "librocprofiler.so")
    monkeypatch.setenv("ROCP_TOOL_LIBRARIES", "/lib/rocp.so")
    monkeypatch.setenv("ROCPROFILER_REGISTER_LIBRARY", "/lib/x.so")

    assert _is_rocm_host_env() is True
    assert configure_rocm_no_intercept_env() is True
    assert os.environ["HSA_TOOLS_DISABLE_REGISTER"] == "1"
    assert os.environ["ROCPROFILER_REGISTER_ENABLED"] == "0"
    assert os.environ["ROCPROFILER_SET_ROCPROFILER_REGISTER_LIBRARY"] == "0"
    assert "HSA_TOOLS_LIB" not in os.environ
    assert "ROCP_TOOL_LIBRARIES" not in os.environ
    assert "ROCPROFILER_REGISTER_LIBRARY" not in os.environ

    child_env = _build_isolated_child_env()
    assert child_env["ROCM_PATH"] == "/opt/rocm"
    assert child_env["ROCM_HOME"] == "/opt/rocm"
    assert child_env["HIP_PATH"] == "/opt/rocm/hip"
    assert child_env["HIP_CLANG_PATH"] == "/opt/rocm/lib/llvm/bin"
    assert child_env["HIP_DEVICE_LIB_PATH"] == "/opt/rocm/amdgcn/bitcode"
    assert child_env["HSA_TOOLS_DISABLE_REGISTER"] == "1"
    assert child_env["ROCPROFILER_REGISTER_ENABLED"] == "0"
    assert child_env["ROCPROFILER_SET_ROCPROFILER_REGISTER_LIBRARY"] == "0"

    # 2. Negative / CUDA regression: NVIDIA CUDA host env is detected as False and os.environ is untouched.
    def _cuda_exists(self: Path) -> bool:
        s = str(self)
        if s == "/proc/driver/nvidia/version":
            return True
        if s == "/dev/kfd":
            return False
        return real_exists(self)

    monkeypatch.setattr(Path, "exists", _cuda_exists)
    for k in (
        "ROCM_PATH",
        "ROCM_HOME",
        "ROCM_VERSION",
        "HIP_PATH",
        "HIP_VISIBLE_DEVICES",
        "ROCR_VISIBLE_DEVICES",
        "HSA_TOOLS_DISABLE_REGISTER",
        "ROCPROFILER_REGISTER_ENABLED",
        "ROCPROFILER_SET_ROCPROFILER_REGISTER_LIBRARY",
    ):
        monkeypatch.delenv(k, raising=False)
    monkeypatch.setenv("CUDA_VISIBLE_DEVICES", "0")
    before_env = dict(os.environ)

    assert _is_rocm_host_env() is False
    assert configure_rocm_no_intercept_env() is False
    assert dict(os.environ) == before_env

    # 3. forge_baseline invokes configure_rocm_no_intercept_env before torch import.
    baseline_guard_calls = [0]
    monkeypatch.setattr(
        fb.fv,
        "configure_rocm_no_intercept_env",
        lambda: (
            baseline_guard_calls.__setitem__(0, baseline_guard_calls[0] + 1),
            False,
        )[1],
    )
    fb.run_forge_baseline(input_dir=Path("/nonexistent-forge-baseline-input"))
    assert baseline_guard_calls[0] == 1


def test_rocm_wall_clock_reconciliation_prevents_false_reject_on_15us_kernel() -> None:
    # MI300X Gen 2 rmsnorm scenario: bench_iters=10, 15us samples -> child_executed_ms=0.15ms.
    samples, host_ms, retry = _validate_child_bench_response(
        {
            "samples": [0.015] * 10,
            "mode": "cold_l2_graph",
            "graph_reps": 1,
        },
        bench_iters=10,
        expected_mode="cold_l2_graph",
        expected_graph_reps=1,
        parent_wall_ms=14.0,
        overhead_ms=5.0,
        ping_ms=0.4,
        attempt=1,
        is_rocm=True,
    )
    assert retry is False
    assert len(samples) == 10
    assert host_ms == []

    # Genuine host stall/cheat fails closed on ROCm even when child spoofs host_enqueue_ms.
    with pytest.raises(
        RuntimeError,
        match="RUNTIME_ERROR: candidate reported timing inconsistent with parent wall-clock",
    ):
        _validate_child_bench_response(
            {
                "samples": [0.015] * 10,
                "host_enqueue_ms": [3.5] * 10,
                "mode": "cold_l2_graph",
                "graph_reps": 1,
            },
            bench_iters=10,
            expected_mode="cold_l2_graph",
            expected_graph_reps=1,
            parent_wall_ms=40.0,
            overhead_ms=5.0,
            ping_ms=0.4,
            attempt=1,
            is_rocm=True,
        )


def test_cuda_wall_clock_anti_cheat_100_percent_unchanged() -> None:
    # Exact same parameters as ROCm test above with default is_rocm=False:
    # min_plausible_ms = 14.0 - 5.0 - 5.0 = 4.0; 0.15 < 2.0 -> retries on attempt=0, raises on attempt=1.
    _, _, retry0 = _validate_child_bench_response(
        {
            "samples": [0.015] * 10,
            "mode": "cold_l2_graph",
            "graph_reps": 1,
        },
        bench_iters=10,
        expected_mode="cold_l2_graph",
        expected_graph_reps=1,
        parent_wall_ms=14.0,
        overhead_ms=5.0,
        ping_ms=0.4,
        attempt=0,
    )
    assert retry0 is True

    with pytest.raises(
        RuntimeError,
        match="RUNTIME_ERROR: candidate reported timing inconsistent with parent wall-clock",
    ):
        _validate_child_bench_response(
            {
                "samples": [0.015] * 10,
                "mode": "cold_l2_graph",
                "graph_reps": 1,
            },
            bench_iters=10,
            expected_mode="cold_l2_graph",
            expected_graph_reps=1,
            parent_wall_ms=14.0,
            overhead_ms=5.0,
            ping_ms=0.4,
            attempt=1,
        )


def test_rocm_calibrate_overhead_includes_poison_and_verify_d2h_sync() -> None:
    from gpustack_engine_sentinel.forge_verifier import (
        _execute_child_calibrate_overhead,
    )

    copy_calls = [0]
    fill_calls: list[float] = []
    isnan_item_calls = [0]
    flush_calls = [0]
    next_ptr = [0x100000]

    class _SpyTensor:
        def __init__(self, val: float = 0.0) -> None:
            self._ptr = next_ptr[0]
            next_ptr[0] += 0x10000
            self._val = val
            self.shape = (8,)
            self.dtype = "float32"

        def data_ptr(self) -> int:
            return self._ptr

        def numel(self) -> int:
            return 8

        def element_size(self) -> int:
            return 4

        def clone(self) -> _SpyTensor:
            return _SpyTensor(self._val)

        def copy_(self, src: _SpyTensor) -> None:
            copy_calls[0] += 1
            self._val = src._val

        def fill_(self, val: float) -> None:
            fill_calls.append(float(val))
            self._val = float(val)

    spy_torch = SimpleNamespace(
        int64="int64",
        sum=lambda buf, dtype=None: (
            flush_calls.__setitem__(0, flush_calls[0] + 1),
            buf,
        ),
        isnan=lambda _t: isnan_item_calls.__setitem__(0, isnan_item_calls[0] + 1),
    )
    batches = [[_SpyTensor(1.0)] for _ in range(4)]

    # Under contract v1, output write audit moved to one-time post-capture and read-only
    # inputs skip dst.copy_(src): calibrate_overhead runs only L2 flush + sync (0 poison/copy).
    _execute_child_calibrate_overhead(
        spy_torch,
        batches,
        iters=4,
        mode=TIMING_MODE_COLD_L2_GRAPH,
        mutable=False,
        l2_flush_buf=_SpyTensor(1.0),
        cuda_sync=lambda: None,
        is_rocm=True,
    )
    assert flush_calls[0] == 4
    assert copy_calls[0] == 0
    assert isnan_item_calls[0] == 0
    assert fill_calls == []

    # Mutable ops still include per-iter input snapshot restore during calibration.
    _execute_child_calibrate_overhead(
        spy_torch,
        batches,
        iters=4,
        mode=TIMING_MODE_COLD_L2_GRAPH,
        mutable=True,
        l2_flush_buf=_SpyTensor(1.0),
        cuda_sync=lambda: None,
        is_rocm=False,
    )
    assert copy_calls[0] == 4
    assert isnan_item_calls[0] == 0
    assert fill_calls == []


def test_rocm_mall_l2_flush_sizing_vs_cuda_unchanged() -> None:
    from gpustack_engine_sentinel.forge_verifier import (
        DEFAULT_L2_FLUSH_MAX_BYTES,
        DEFAULT_L2_FLUSH_MIN_BYTES,
        _allocate_l2_flush_buffer,
    )

    alloc_counts: list[int] = []

    def _make_torch(
        *,
        hip_ver: str | None,
        cuda_ver: str | None,
        l2_bytes: int,
        gcn_arch: str = "",
    ) -> Any:
        props = SimpleNamespace(L2_cache_size=l2_bytes)
        if gcn_arch:
            props.gcnArchName = gcn_arch
        return SimpleNamespace(
            version=SimpleNamespace(hip=hip_ver, cuda=cuda_ver),
            int32="int32",
            randint=lambda _lo, _hi, shape, dtype=None, device=None: (
                alloc_counts.append(shape[0]),
                SimpleNamespace(shape=shape, dtype=dtype, device=device),
            )[1],
            cuda=SimpleNamespace(
                current_device=lambda: 0,
                get_device_properties=lambda _idx: props,
            ),
        )

    # ROCm CDNA3 (MI300X gfx942) reports 4 MiB single-XCD L2 -> 256 MiB MALL -> 512 MiB flush (2.0x).
    rocm_mi300x = _make_torch(
        hip_ver="10.1.0",
        cuda_ver=None,
        l2_bytes=4 * 1024 * 1024,
        gcn_arch="gfx942:sramecc+:xnack-",
    )
    buf_rocm = _allocate_l2_flush_buffer(rocm_mi300x, "cuda")
    assert buf_rocm is not None
    assert alloc_counts[-1] == DEFAULT_L2_FLUSH_MAX_BYTES // 4 == 134_217_728

    # ROCm CDNA4 (MI350 gfx950) also gets 512 MiB MALL flush (2.0x 256 MiB).
    rocm_mi350 = _make_torch(
        hip_ver="10.1.0",
        cuda_ver=None,
        l2_bytes=4 * 1024 * 1024,
        gcn_arch="gfx950",
    )
    assert _allocate_l2_flush_buffer(rocm_mi350, "cuda") is not None
    assert alloc_counts[-1] == DEFAULT_L2_FLUSH_MAX_BYTES // 4

    # NVIDIA CUDA with 4..128 MiB L2 gets 256 MiB contract floor (DEFAULT_L2_FLUSH_MIN_BYTES).
    cuda_torch = _make_torch(
        hip_ver=None,
        cuda_ver="12.9",
        l2_bytes=4 * 1024 * 1024,
    )
    buf_cuda = _allocate_l2_flush_buffer(cuda_torch, "cuda")
    assert buf_cuda is not None
    assert alloc_counts[-1] == DEFAULT_L2_FLUSH_MIN_BYTES // 4 == 67_108_864


def test_rocm_pre_bench_clock_wakeup_called_twice_vs_cuda_once(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    import json
    import os
    import threading

    from gpustack_engine_sentinel import forge_verifier as fv

    def _run_with_is_rocm(is_rocm_flag: bool) -> list[str]:
        events: list[str] = []

        class _FakeProc:
            def __init__(self, cmd: list[str], **_kwargs: Any) -> None:
                idx = cmd.index("--_eval-candidate-fd")
                in_fd = int(cmd[idx + 1])
                out_fd = int(cmd[idx + 2])
                self._in_fd = os.dup(in_fd)
                self._out_fd = os.dup(out_fd)
                self.pid = 999999
                self.returncode = 0
                self.stderr = SimpleNamespace(read=lambda: b"", close=lambda: None)
                self._thread = threading.Thread(target=self._serve, daemon=True)
                self._thread.start()

            def _serve(self) -> None:
                reader = fv._PipeLineReader(self._in_fd)
                try:
                    init_raw = reader.read_line()
                    init_msg = json.loads(init_raw)
                    fv._write_json_line(
                        self._out_fd,
                        {"ok": True, "req_id": init_msg["req_id"], "event": "loaded"},
                    )
                    while True:
                        line = reader.read_line()
                        if not line:
                            break
                        msg = json.loads(line)
                        op = msg.get("op")
                        events.append(f"rpc:{op}")
                        if op == "quit":
                            break
                        if op == "bench":
                            iters = int(msg["iters"])
                            fv._write_json_line(
                                self._out_fd,
                                {
                                    "ok": True,
                                    "req_id": msg["req_id"],
                                    "samples": [0.02] * iters,
                                    "host_enqueue_ms": [0.01] * iters,
                                    "mode": msg["mode"],
                                    "graph_reps": msg["graph_reps"],
                                },
                            )
                        else:
                            fv._write_json_line(
                                self._out_fd, {"ok": True, "req_id": msg["req_id"]}
                            )
                finally:
                    with contextlib.suppress(OSError):
                        os.close(self._in_fd)
                    with contextlib.suppress(OSError):
                        os.close(self._out_fd)

            def wait(self, timeout: float | None = None) -> int:
                del timeout
                self._thread.join(timeout=5.0)
                return 0

            def poll(self) -> int | None:
                return None if self._thread.is_alive() else 0

        monkeypatch.setattr(fv.subprocess, "Popen", _FakeProc)

        sample_in = tmp_path / "in.bin"
        sample_out = tmp_path / "out.bin"
        sample_in.write_bytes(b"{}")

        fv._run_isolated_candidate_subprocess(
            lib_path=tmp_path / "cand.py",
            entrypoint="run",
            num_workloads=2,
            child_cwd=tmp_path,
            warmup_iters=0,
            bench_iters=2,
            prepare_warmup_step=lambda _w, _i: (sample_in, lambda: None),
            prepare_bench_attempt=lambda _w, _a, _c: (
                [sample_in, sample_in],
                sample_out,
                lambda _b: (events.append("ref_bench"), 0.02)[1],
            ),
            prepare_post_bench_verify=lambda _w: (sample_in, sample_out),
            timing_mode=TIMING_MODE_COLD_L2_GRAPH,
            graph_reps=1,
            is_mutable=False,
            cuda_sync=lambda: None,
            pre_ref_wakeup=lambda _dl: events.append("wakeup"),
            is_rocm=is_rocm_flag,
        )
        return events

    # Contract v1: Parent wakeup runs strictly ONCE before workload loop (NEVER between
    # calibrate_overhead and rpc:bench!), and Child receives rpc:warmup_clock once up front.
    for is_rocm_flag in (True, False):
        events = _run_with_is_rocm(is_rocm_flag)
        wakeup_indices = [i for i, e in enumerate(events) if e == "wakeup"]
        child_wakeup_indices = [
            i for i, e in enumerate(events) if e == "rpc:warmup_clock"
        ]
        assert len(wakeup_indices) == 1
        assert len(child_wakeup_indices) == 1
        assert wakeup_indices[0] < events.index("ref_bench")
        assert child_wakeup_indices[0] < events.index("ref_bench")
        # Must NOT interleave Parent wakeup immediately before Child bench.
        assert all(
            not (
                events.index("rpc:calibrate_overhead") < wi < events.index("rpc:bench")
            )
            for wi in wakeup_indices
        )


def test_rocm_prepare_bench_prewarms_graph_timer_vs_cuda_unchanged(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    import json
    import os
    import sys
    import threading

    from gpustack_engine_sentinel import forge_verifier as fv

    def _run_child_session(
        *, hip_ver: str | None, cuda_ver: str | None
    ) -> tuple[int, int]:
        captures_during_prepare = [0]
        captures_during_bench = [0]
        phase = ["init"]

        captured_out: list[Any] = []

        class _ChildGraph:
            def replay(self) -> None:
                if captured_out:
                    captured_out[-1].fill_(4.0)

        @contextlib.contextmanager
        def _graph_ctx(_g: Any) -> Any:
            if phase[0] == "prepare_bench":
                captures_during_prepare[0] += 1
            elif phase[0] == "bench":
                captures_during_bench[0] += 1
            yield

        class _ChildTensor:
            _NEXT_PTR = 0x900000

            def __init__(self, val: float = 1.0) -> None:
                self._ptr = _ChildTensor._NEXT_PTR
                _ChildTensor._NEXT_PTR += 0x10000
                self._val = val
                self.shape = (4,)
                self.dtype = "float32"

            def stride(self) -> tuple[int, ...]:
                return (1,)

            def data_ptr(self) -> int:
                return self._ptr

            def numel(self) -> int:
                return 4

            def element_size(self) -> int:
                return 4

            def clone(self) -> _ChildTensor:
                return _ChildTensor(self._val)

            def copy_(self, src: _ChildTensor) -> None:
                self._val = src._val

            def fill_(self, val: float) -> None:
                self._val = float(val)

            def detach(self) -> _ChildTensor:
                return self

            def cpu(self) -> _ChildTensor:
                return self

        class _BoolRes:
            def __init__(self, v: bool) -> None:
                self._v = v

            def all(self) -> _BoolRes:
                return self

            def item(self) -> bool:
                return self._v

        fake_torch = SimpleNamespace(
            version=SimpleNamespace(hip=hip_ver, cuda=cuda_ver),
            float32="float32",
            int32="int32",
            int64="int64",
            empty_like=lambda t: _ChildTensor(t._val),
            isnan=lambda t: _BoolRes(t._val != t._val),
            randint=lambda _lo, _hi, shape, dtype=None, device=None: SimpleNamespace(
                shape=shape, dtype=dtype, device=device
            ),
            sum=lambda buf, dtype=None: (buf, dtype),
            cuda=SimpleNamespace(
                is_available=lambda: True,
                current_device=lambda: 0,
                get_device_properties=lambda _idx: SimpleNamespace(
                    L2_cache_size=4 * 1024 * 1024, gcnArchName="gfx942"
                ),
                synchronize=lambda: None,
                Event=lambda enable_timing=False: _FakeEvent(
                    enable_timing=enable_timing,
                    elapsed_seq=[0.05, 0.04, 0.04, 0.04, 0.04],
                ),
                CUDAGraph=_ChildGraph,
                graph=_graph_ctx,
            ),
        )

        monkeypatch.setitem(sys.modules, "torch", fake_torch)
        monkeypatch.setattr(
            fv,
            "_load_tensor_payload",
            lambda _t, _p, **_kw: [_ChildTensor(2.0)],
        )

        cmd_r, cmd_w = os.pipe()
        ack_r, ack_w = os.pipe()
        exc_box: list[BaseException] = []

        def _cand_fn(x: _ChildTensor) -> _ChildTensor:
            out = _ChildTensor(x._val * 2.0)
            captured_out.append(out)
            return out

        def _worker() -> None:
            close_pipes = None
            try:
                _spec, _tmod, run_loop, close_pipes = fv._prepare_child_rpc_session(
                    (cmd_r, ack_w)
                )
                run_loop(_cand_fn)
            except BaseException as exc:
                exc_box.append(exc)
            finally:
                if close_pipes is not None:
                    close_pipes()

        t = threading.Thread(target=_worker, daemon=True)
        t.start()
        reader = fv._PipeLineReader(ack_r)

        def _rpc(msg: dict[str, Any]) -> dict[str, Any]:
            req_id = f"req-{msg.get('op', 'init')}"
            wire = dict(msg, req_id=req_id)
            fv._write_json_line(cmd_w, wire)
            resp = json.loads(reader.read_line())
            assert resp["ok"] is True and resp["req_id"] == req_id
            return resp

        try:
            _rpc(
                {
                    "artifact_format": "python_source",
                    "library_path": str(tmp_path / "c.py"),
                    "entrypoint": "run",
                    "op_family": "rmsnorm",
                    "timing_mode": TIMING_MODE_COLD_L2_GRAPH,
                    "graph_reps": 1,
                    "mutable": False,
                }
            )
            in_p = str(tmp_path / "b0.bin")
            phase[0] = "prepare_bench"
            _rpc({"op": "prepare_bench", "workload": 0, "input_paths": [in_p, in_p]})
            phase[0] = "bench"
            _rpc(
                {
                    "op": "bench",
                    "workload": 0,
                    "iters": 2,
                    "capture_iter": 0,
                    "mode": TIMING_MODE_COLD_L2_GRAPH,
                    "graph_reps": 1,
                    "mutable": False,
                }
            )
            fv._write_json_line(cmd_w, {"op": "quit", "req_id": "q"})
        finally:
            with contextlib.suppress(OSError):
                os.close(cmd_w)
            with contextlib.suppress(OSError):
                os.close(ack_r)
            t.join(timeout=5.0)
        assert not exc_box, f"child session failed: {exc_box[0]!r}"
        return captures_during_prepare[0], captures_during_bench[0]

    # ROCm pre-warms HIP graph capture during prepare_bench -> 0 cold captures during bench!
    assert _run_child_session(hip_ver="10.1.0", cuda_ver=None) == (1, 0)
    # Negative / CUDA regression: CUDA does not capture during prepare_bench; captures in bench as before.
    assert _run_child_session(hip_ver=None, cuda_ver="12.9") == (0, 1)
