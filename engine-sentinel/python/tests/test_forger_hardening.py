"""Focused tests for Forge E2E hardening: graph timer, DeviceLauncher fast path, and dynamic hook introspection."""

from __future__ import annotations

import contextlib
import sys
import types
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
from gpustack_engine_sentinel.probe import distill_trace_events
from gpustack_engine_sentinel.verifier_families import (
    HOOK_STATUS_NO_PRODUCTION_HOOK,
    HOOK_STATUS_SERVING_HOOKED,
    get_op_hook_capability,
)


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

    # 7. Cold-L2 flush buffer is zeroed outside timed events and mutable inputs are restored.
    flushes = [0]
    flush_buf = SimpleNamespace(zero_=lambda: flushes.__setitem__(0, flushes[0] + 1))
    cold_torch = SimpleNamespace(
        cuda=SimpleNamespace(
            Event=lambda enable_timing=False: _FakeEvent(
                enable_timing=enable_timing, elapsed_seq=[0.05, 0.04]
            ),
            synchronize=lambda: None,
            CUDAGraph=_FakeGraph,
            graph=_noop_ctx,
        )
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


def test_dynamic_runtime_hook_introspection_tracks_live_engine_registries(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from gpustack_engine_sentinel.kernel_loader import (
        discover_runtime_hookable_op_families,
    )

    for mod_name in (
        "vllm.model_executor.custom_op",
        "vllm.model_executor.layers.layernorm",
        "vllm.model_executor.layers.rotary_embedding",
        "vllm.model_executor.layers.rotary_embedding.base",
        "vllm.model_executor.layers.activation",
        "vllm.v1.worker.gpu_model_runner",
        "sglang.srt.model_executor.model_runner",
        "sglang.srt.layers.layernorm",
        "sglang.srt.layers.rotary_embedding",
        "sglang.srt.layers.rotary_embedding.base",
    ):
        monkeypatch.delitem(sys.modules, mod_name, raising=False)

    assert discover_runtime_hookable_op_families("vLLM") is None
    # Offline fallback (no engine modules loaded): conservative RDNA3 guard still applies,
    # while NVIDIA sm_89 falls back to spec defaults.
    assert (
        get_op_hook_capability(
            "vLLM",
            "0.34.0",
            "paged_attention",
            manufacturer="amd",
            architecture="gfx1101",
        )
        == HOOK_STATUS_NO_PRODUCTION_HOOK
    )
    assert (
        get_op_hook_capability(
            "vLLM",
            "0.34.0",
            "paged_attention",
            manufacturer="nvidia",
            architecture="sm_89",
        )
        == HOOK_STATUS_SERVING_HOOKED
    )

    class _FakeRMSNorm:
        def forward_hip(self, x: Any) -> Any:
            return x

    fake_custom_op = types.ModuleType("vllm.model_executor.custom_op")
    fake_custom_op.op_registry = {"rms_norm": _FakeRMSNorm}  # type: ignore[attr-defined]
    monkeypatch.setitem(sys.modules, "vllm.model_executor.custom_op", fake_custom_op)

    assert discover_runtime_hookable_op_families("vLLM") == frozenset({"rmsnorm"})
    assert (
        get_op_hook_capability(
            "vLLM",
            "0.34.0",
            "paged_attention",
            manufacturer="amd",
            architecture="gfx1101",
        )
        == HOOK_STATUS_NO_PRODUCTION_HOOK
    )
    assert (
        get_op_hook_capability(
            "vLLM",
            "0.34.0",
            "paged_attention",
            manufacturer="nvidia",
            architecture="sm_89",
        )
        == HOOK_STATUS_NO_PRODUCTION_HOOK
    )
    assert (
        get_op_hook_capability(
            "vLLM",
            "0.34.0",
            "rmsnorm",
            manufacturer="amd",
            architecture="gfx1101",
        )
        == HOOK_STATUS_SERVING_HOOKED
    )

    events = [
        {
            "ph": "X",
            "cat": "kernel",
            "name": "paged_attention_v1_kernel",
            "dur": 500.0,
            "args": {"Input Dims": [[4, 16, 128]], "Input type": ["c10::BFloat16"]},
        },
        {
            "ph": "X",
            "cat": "kernel",
            "name": "rms_norm_kernel",
            "dur": 200.0,
            "args": {"Input Dims": [[4, 1024]], "Input type": ["c10::BFloat16"]},
        },
    ]
    payload = distill_trace_events(
        events,
        engine="vLLM",
        engine_version="0.34.0",
        manufacturer="amd",
        architecture="gfx1101",
    )
    assert (
        payload["capabilities"]["op_hooks"]["paged_attention"]
        == HOOK_STATUS_NO_PRODUCTION_HOOK
    )
    assert payload["capabilities"]["op_hooks"]["rmsnorm"] == HOOK_STATUS_SERVING_HOOKED
    by_fam = {b["op_family"]: b["hook_status"] for b in payload["bottlenecks"]}
    assert by_fam["paged_attention"] == HOOK_STATUS_NO_PRODUCTION_HOOK
    assert by_fam["rmsnorm"] == HOOK_STATUS_SERVING_HOOKED

    # A newer vLLM image registering paged_attention automatically reports serving_hooked.
    class _FakePagedAttention:
        def forward_hip(self, *args: Any) -> Any:
            return args[0]

    fake_custom_op.op_registry["paged_attention"] = _FakePagedAttention  # type: ignore[attr-defined]
    assert discover_runtime_hookable_op_families("vLLM") == frozenset(
        {"rmsnorm", "paged_attention"}
    )
    assert (
        get_op_hook_capability(
            "vLLM",
            "0.35.0",
            "paged_attention",
            manufacturer="amd",
            architecture="gfx1101",
        )
        == HOOK_STATUS_SERVING_HOOKED
    )

    # SGLang live layer module introspection + explicit worker-relayed hook set.
    class _FakeSGLangRMSNorm:
        def forward_cuda(self, x: Any) -> Any:
            return x

    fake_sgl_ln = types.ModuleType("sglang.srt.layers.layernorm")
    fake_sgl_ln.RMSNorm = _FakeSGLangRMSNorm  # type: ignore[attr-defined]
    monkeypatch.setitem(sys.modules, "sglang.srt.layers.layernorm", fake_sgl_ln)

    assert discover_runtime_hookable_op_families("SGLang") == frozenset({"rmsnorm"})
    sgl_payload = distill_trace_events(
        events,
        engine="SGLang",
        engine_version="0.5.23",
        manufacturer="nvidia",
        architecture="sm_89",
        runtime_hooked_families=["rmsnorm", "rope_kv_append"],
    )
    assert (
        sgl_payload["capabilities"]["op_hooks"]["rmsnorm"] == HOOK_STATUS_SERVING_HOOKED
    )
    assert (
        sgl_payload["capabilities"]["op_hooks"]["rope_kv_append"]
        == HOOK_STATUS_SERVING_HOOKED
    )
    assert (
        sgl_payload["capabilities"]["op_hooks"]["paged_attention"]
        == HOOK_STATUS_NO_PRODUCTION_HOOK
    )


def test_engine_hook_module_specs_match_m1_bootstrap_targets() -> None:
    """Guardrail: every M1 kernel-loader hook target in __init__._HOOK_TARGETS is introspected."""
    import gpustack_engine_sentinel as sentinel_init
    from gpustack_engine_sentinel.kernel_loader import _ENGINE_HOOK_MODULE_SPECS
    from gpustack_engine_sentinel.moe_dispatch import MOE_HOOK_TARGETS

    non_m1_targets = (
        sentinel_init._VLLM_API_SERVER_TARGETS
        | MOE_HOOK_TARGETS
        | {
            "vllm_omni.entrypoints.openai.api_server",
            "vllm.v1.engine.core",
            "sglang.srt.managers.scheduler",
            "sglang.srt.managers.scheduler_components.internal_state",
            "sglang.srt.entrypoints.http_server",
            "torch.cuda.graphs",
            "uvicorn.config",
        }
    )
    m1_bootstrap_targets = sentinel_init._HOOK_TARGETS - non_m1_targets
    introspected_targets = {
        mod_name
        for specs in _ENGINE_HOOK_MODULE_SPECS.values()
        for mod_name, _ in specs
    }
    assert introspected_targets == m1_bootstrap_targets


def test_probe_distills_gqa_rope_num_kv_heads_and_moe_grouped_gemm() -> None:
    """Verify probe distills distinct GQA num_kv_heads_local for RoPE and MoE grouped GEMM shapes."""
    import types

    from gpustack_engine_sentinel.probe import distill_trace_events
    from gpustack_engine_sentinel.sglang.hooks import SGLangSentinelBackend
    from gpustack_engine_sentinel.verifier_families.moe_gemm import generate_m2_inputs
    from gpustack_engine_sentinel.vllm.utility import _extract_worker_model_dims

    # 1. vLLM & SGLang model_dims extraction captures num_kv_heads_local, moe_intermediate_size_local, num_experts_per_tok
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
    worker = types.SimpleNamespace(
        model_config=vllm_model_cfg,
        parallel_config=types.SimpleNamespace(tensor_parallel_size=1),
    )
    vllm_dims = _extract_worker_model_dims(worker, observed_tokens=8)
    assert vllm_dims["num_heads_local"] == 32
    assert vllm_dims["num_kv_heads_local"] == 4
    assert vllm_dims["moe_intermediate_size_local"] == 768
    assert vllm_dims["num_experts_local"] == 128
    assert vllm_dims["num_experts_per_tok"] == 8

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
    sgl_dims = SGLangSentinelBackend._extract_sglang_model_dims(sgl_tm)
    assert sgl_dims["num_heads_local"] == 32
    assert sgl_dims["num_kv_heads_local"] == 8
    assert sgl_dims["moe_intermediate_size_local"] == 768
    assert sgl_dims["num_experts_per_tok"] == 8

    # 2. GQA rope_kv_append distillation from both model_dims fallback (CUDA Graph) and explicit input_dims
    payload = distill_trace_events(
        [
            {
                "name": "rotary_embedding_kernel",
                "dur_us": 120.0,
                "input_dims": [],
                "input_dtypes": ["bfloat16"],
            },
            {
                "name": "fused_moe_kernel",
                "dur_us": 850.0,
                "input_dims": [],
                "input_dtypes": ["bfloat16"],
            },
            {
                "name": "topk_softmax",
                "dur_us": 90.0,
                "input_dims": [],
                "input_dtypes": ["bfloat16"],
            },
        ],
        engine="vLLM",
        engine_version="0.34.0",
        manufacturer="nvidia",
        architecture="sm_89",
        model_dims=vllm_dims,
    )
    defs_by_op = {d["op_type"]: d for d in payload["definitions"]}
    rope_def = defs_by_op["rope_kv_append"]
    assert rope_def["axes"]["num_heads_local"] == {"type": "const", "value": 32}
    assert rope_def["axes"]["num_kv_heads_local"] == {"type": "const", "value": 4}
    assert rope_def["inputs"]["q"]["shape"] == [
        "num_tokens",
        "num_heads_local",
        "head_dim",
    ]
    assert rope_def["inputs"]["k"]["shape"] == [
        "num_tokens",
        "num_kv_heads_local",
        "head_dim",
    ]
    assert rope_def["outputs"]["k_out"]["shape"] == [
        "num_tokens",
        "num_kv_heads_local",
        "head_dim",
    ]

    # Explicit live input_dims (32Q/8KV) also distills num_kv_heads_local=8
    payload_live = distill_trace_events(
        [
            {
                "name": "apply_rotary_pos_emb",
                "dur_us": 100.0,
                "input_dims": [[16, 32, 128], [16, 8, 128]],
                "input_dtypes": ["bfloat16"],
            }
        ],
        engine="SGLang",
        engine_version="1.0.0",
        manufacturer="nvidia",
        architecture="sm_89",
    )
    live_rope = payload_live["definitions"][0]
    assert live_rope["axes"]["num_heads_local"] == {"type": "const", "value": 32}
    assert live_rope["axes"]["num_kv_heads_local"] == {"type": "const", "value": 8}

    # 3. moe_grouped_gemm & moe_router_topk definitions are valid and feed generate_m2_inputs cleanly
    moe_def = defs_by_op["moe_grouped_gemm"]
    assert moe_def["axes"]["num_experts_local"] == {"type": "const", "value": 128}
    assert moe_def["axes"]["num_experts_plus_one"] == {"type": "const", "value": 129}
    assert moe_def["axes"]["out_features"] == {"type": "const", "value": 768}
    assert moe_def["axes"]["hidden_size"] == {"type": "const", "value": 2048}
    assert moe_def["inputs"]["group_offsets"] == {
        "shape": ["num_experts_plus_one"],
        "dtype": "int32",
    }
    batches = generate_m2_inputs(
        None,
        moe_def,
        [{"axes": {"num_tokens": 8}}],
        op_family="moe_grouped_gemm",
        arch="sm_89",
        manufacturer="nvidia",
    )
    assert len(batches) == 1
    assert len(batches[0]) == 3

    router_def = defs_by_op["moe_router_topk"]
    assert router_def["axes"]["num_experts_local"] == {"type": "const", "value": 128}
    assert router_def["axes"]["top_k"] == {"type": "const", "value": 8}
