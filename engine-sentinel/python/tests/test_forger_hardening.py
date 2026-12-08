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
from gpustack_engine_sentinel.forge_verifier import _make_call_timer
from gpustack_engine_sentinel.probe import distill_trace_events
from gpustack_engine_sentinel.verifier_families import (
    HOOK_STATUS_NO_PRODUCTION_HOOK,
    HOOK_STATUS_SERVING_HOOKED,
    get_op_hook_capability,
)


class _FakeEvent:
    def __init__(self, enable_timing: bool = False) -> None:
        self.enable_timing = enable_timing

    def record(self) -> None:
        pass

    def synchronize(self) -> None:
        pass

    def elapsed_time(self, _other: _FakeEvent) -> float:
        # 100 replays took 0.14 ms total => 0.0014 ms (1.4 us) per call.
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

    fake_torch = SimpleNamespace(
        cuda=SimpleNamespace(
            Event=_FakeEvent,
            synchronize=lambda: None,
            CUDAGraph=_FakeGraph,
            graph=_graph_ctx,
        )
    )
    timer = _make_call_timer(fake_torch, "cuda")
    calls = [0]

    def _fn(x: _FakeTensor, scale: float = 1.0) -> tuple[_FakeTensor, float]:
        calls[0] += 1
        return x, scale

    arg = _FakeTensor((4, 1024), (1024, 1), 0x1000)
    ms1, out1 = timer(_fn, [arg, 2.0])
    ms2, out2 = timer(_fn, [arg, 2.0])

    assert len(captures) == 1
    # 1 warmup + 100 graph capture calls; second invocation replays the cached graph.
    assert calls[0] == 101
    assert out1[1] == 2.0
    assert out2[1] == 2.0
    assert abs(ms1 - 0.0014) < 1e-9
    assert abs(ms2 - 0.0014) < 1e-9

    # Distinct scalar values must not collide on recycled object id() and must capture a new graph.
    ms3, out3 = timer(_fn, [arg, 3.0])
    assert len(captures) == 2
    assert out3[1] == 3.0
    assert abs(ms3 - 0.0014) < 1e-9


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
