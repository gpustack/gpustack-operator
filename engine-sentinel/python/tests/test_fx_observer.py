"""Tests for passive, non-mutating FX graph observer and privacy-stripped serialization."""

from __future__ import annotations

import gc
import json
import sys
import types
import weakref
from typing import Any

import pytest

from gpustack_engine_sentinel import fx_observer
from gpustack_engine_sentinel import probe as probe_mod


class _FakeMetaTensor:
    def __init__(
        self,
        shape: tuple[int | str, ...],
        dtype: str,
        *,
        contiguous: bool = True,
    ) -> None:
        self.shape = shape
        self.dtype = dtype
        self._contiguous = contiguous
        self.secret_weight_values = [1.2345, 6.789]

    def is_contiguous(self) -> bool:
        return self._contiguous


class _FakeNode:
    def __init__(
        self,
        op: str,
        name: str,
        target: Any,
        args: tuple[Any, ...] = (),
        kwargs: dict[str, Any] | None = None,
        meta: dict[str, Any] | None = None,
    ) -> None:
        self.op = op
        self.name = name
        self.target = target
        self.args = args
        self.kwargs = kwargs or {}
        self.meta = meta or {}


class _FakeGraph:
    def __init__(self, nodes: list[_FakeNode]) -> None:
        self.nodes = nodes


class _FakeGraphModule:
    def __init__(
        self, nodes: list[_FakeNode], code: str = "def forward(x): return x"
    ) -> None:
        self.graph = _FakeGraph(nodes)
        self.code = code


def _sample_gm(hidden: int = 4096, *, extra_secret: Any = None) -> _FakeGraphModule:
    x_node = _FakeNode(
        "placeholder",
        "hidden_states",
        "hidden_states",
        meta={"val": _FakeMetaTensor(("s0", hidden), "torch.bfloat16")},
    )
    w_node = _FakeNode(
        "get_attr",
        "weight",
        "layers.0.input_layernorm.weight",
        meta={"val": _FakeMetaTensor((hidden,), "torch.bfloat16")},
    )

    def rms_norm(*_args: Any, **_kwargs: Any) -> Any:
        return None

    rms_norm.__module__ = "vllm._custom_ops"
    rms_norm.__qualname__ = "rms_norm"

    call_args: list[Any] = [x_node, w_node, 1e-6]
    if extra_secret is not None:
        call_args.append(extra_secret)
    norm_node = _FakeNode(
        "call_function",
        "rms_norm_1",
        rms_norm,
        args=tuple(call_args),
        kwargs={"out_dtype": "bfloat16", "secret_obj": object()},
        meta={
            "val": _FakeMetaTensor(("s0", hidden), "torch.bfloat16", contiguous=True)
        },
    )
    out_node = _FakeNode("output", "output", "output", args=(norm_node,))
    return _FakeGraphModule(
        [x_node, w_node, norm_node, out_node],
        code="SECRET_SOURCE_CODE_MUST_NEVER_LEAK",
    )


def test_fx_observer_dedup_privacy_stripping_and_zero_reference_retention() -> None:
    fx_observer.reset_fx_observer_state()

    class _SecretTensorObj:
        def __repr__(self) -> str:
            return "SECRET_PROMPT_REPR_DO_NOT_LEAK"

    gm1 = _sample_gm(4096, extra_secret=_SecretTensorObj())
    gm2 = _sample_gm(4096, extra_secret=_SecretTensorObj())
    weak_gm1 = weakref.ref(gm1)
    weak_gm2 = weakref.ref(gm2)
    orig_node_count = len(gm1.graph.nodes)

    fx_observer.record_fx_graph(gm1, source=fx_observer.FX_SOURCE_INDUCTOR_COMPILE_FX)
    fx_observer.record_fx_graph(gm2, source=fx_observer.FX_SOURCE_INDUCTOR_COMPILE_FX)
    # Non-mutation check
    assert len(gm1.graph.nodes) == orig_node_count

    del gm1, gm2
    gc.collect()
    # Zero reference retention check
    assert weak_gm1() is None
    assert weak_gm2() is None

    snaps = fx_observer.collect_fx_graph_snapshots()
    assert len(snaps) == 1
    snap = snaps[0]
    assert snap["repeat_count"] == 2
    assert snap["source"] == fx_observer.FX_SOURCE_INDUCTOR_COMPILE_FX
    assert snap["num_nodes"] == 4
    assert snap["truncated"] is False
    assert len(snap["graph_hash16"]) == 16

    encoded = json.dumps(snap)
    assert "SECRET_SOURCE_CODE_MUST_NEVER_LEAK" not in encoded
    assert "SECRET_PROMPT_REPR_DO_NOT_LEAK" not in encoded
    assert "1.2345" not in encoded

    norm = snap["nodes"][2]
    assert norm["target"] == "vllm._custom_ops.rms_norm"
    assert norm["args"][:3] == [{"node": "hidden_states"}, {"node": "weight"}, 1e-6]
    assert norm["args"][3] == "<opaque>"
    assert norm["kwargs"]["secret_obj"] == "<opaque>"
    assert norm["tensor_meta"] == {
        "shape": ["s0", 4096],
        "dtype": "bfloat16",
        "contiguous": True,
    }


def test_fx_observer_wraps_compile_fx_and_torch_compile_backend_passively(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    fx_observer.reset_fx_observer_state()
    calls: list[str] = []

    def _orig_compile_fx(gm: Any, _inputs: Any) -> str:
        calls.append("compile_fx")
        return f"compiled:{len(gm.graph.nodes)}"

    fake_inductor = types.SimpleNamespace(compile_fx=_orig_compile_fx)
    monkeypatch.setitem(sys.modules, "torch._inductor.compile_fx", fake_inductor)

    def _orig_torch_compile(fn: Any, *, backend: Any = None) -> Any:
        calls.append("torch.compile")
        return backend

    fake_torch = types.SimpleNamespace(compile=_orig_torch_compile)
    assert fx_observer.install_fx_observer(force=True, torch_mod=fake_torch) is True

    gm_a = _sample_gm(4096)
    res_a = fake_inductor.compile_fx(gm_a, [])
    assert res_a == "compiled:4"

    def _custom_backend(gm: Any, _inputs: Any) -> str:
        calls.append("custom_backend")
        return f"backend:{len(gm.graph.nodes)}"

    wrapped_backend = fake_torch.compile(lambda x: x, backend=_custom_backend)
    gm_b = _sample_gm(2048)
    # Give gm_b a distinct node target so it does not dedup with gm_a.
    gm_b.graph.nodes[2].target = "torch.ops.sgl_kernel.fused_add_rmsnorm"
    assert wrapped_backend(gm_b, []) == "backend:4"

    assert calls == ["compile_fx", "torch.compile", "custom_backend"]
    snaps = fx_observer.collect_fx_graph_snapshots()
    assert len(snaps) == 2
    assert {s["source"] for s in snaps} == {
        fx_observer.FX_SOURCE_INDUCTOR_COMPILE_FX,
        fx_observer.FX_SOURCE_TORCH_COMPILE_BACKEND,
    }


def test_fx_observer_caps_nodes_graphs_bytes_and_fallback_walk() -> None:
    fx_observer.reset_fx_observer_state()
    assert fx_observer.MAX_FX_NODES_PER_GRAPH == 512
    assert fx_observer.MAX_FX_GRAPHS_BYTES == 128 * 1024

    # Fallback live_graph_module walk when compile-time buffer is empty.
    many_nodes = [
        _FakeNode("call_function", f"op_{i}", f"torch.ops.vllm.op_{i}")
        for i in range(fx_observer.MAX_FX_NODES_PER_GRAPH + 20)
    ]
    big_gm = _FakeGraphModule(many_nodes)

    class _Model:
        def named_modules(self) -> list[tuple[str, Any]]:
            return [("sub0", big_gm), ("sub1", big_gm)]

    snaps = fx_observer.collect_fx_graph_snapshots(model=_Model())
    assert len(snaps) == 1
    assert snaps[0]["source"] == fx_observer.FX_SOURCE_LIVE_GRAPH_MODULE
    assert snaps[0]["repeat_count"] == 2
    assert snaps[0]["truncated"] is True
    assert snaps[0]["num_nodes"] == fx_observer.MAX_FX_NODES_PER_GRAPH + 20
    assert len(snaps[0]["nodes"]) == fx_observer.MAX_FX_NODES_PER_GRAPH

    # Byte cap enforcement.
    tiny = fx_observer.collect_fx_graph_snapshots(model=_Model(), max_bytes=100)
    assert tiny == []


def test_enforce_payload_budget_evicts_raw_fields_before_distilled_outputs() -> None:
    payload: dict[str, Any] = {
        "definitions": [{"name": "def_0", "local_kernel_key": "k0"}],
        "workloads": [
            {
                "uuid": "w0",
                "definition": "def_0",
                "local_kernel_key": "k0",
                "observed_duration_us": 10.0,
            }
        ],
        "bottlenecks": [{"local_kernel_key": "k0", "op_family": "rmsnorm"}],
        "capture_units": [{"captureId": "c0", "localKernelKey": "k0"}],
        "model_profile": {"model_class": "Qwen3ForCausalLM", "is_moe": False},
        "fx_graphs": [{"graph_id": "fx_0", "nodes": [{"name": "x" * 2000}]}],
        "raw_events": [{"name": "ev" * 500}],
        "raw_model_metadata": {"live_modules": [{"cls": "m" * 500}]},
        "diagnostics": {},
    }
    trimmed = probe_mod._enforce_payload_budget(payload, max_bytes=700)
    assert "fx_graphs" not in trimmed
    assert trimmed.get("raw_events") == []
    assert "raw_model_metadata" not in trimmed
    # Distilled outputs and model_profile stay intact after raw fields are dropped.
    assert len(trimmed["definitions"]) == 1
    assert len(trimmed["capture_units"]) == 1
    assert trimmed["model_profile"]["model_class"] == "Qwen3ForCausalLM"


def test_enforce_payload_budget_follows_spec_steps_4_through_7_order() -> None:
    payload: dict[str, Any] = {
        "definitions": [
            {"name": "def_0", "local_kernel_key": "k0"},
            {"name": "def_1", "local_kernel_key": "k1"},
        ],
        "workloads": [
            {
                "uuid": "w0",
                "definition": "def_0",
                "local_kernel_key": "k0",
                "observed_duration_us": 20.0,
            },
            {
                "uuid": "w1",
                "definition": "def_1",
                "local_kernel_key": "k1",
                "observed_duration_us": 10.0,
            },
        ],
        "bottlenecks": [
            {"local_kernel_key": "k0", "op_family": "rmsnorm"},
            {"local_kernel_key": "k1", "op_family": "rmsnorm"},
        ],
        "capture_units": [
            {"captureId": "c0", "localKernelKey": "k0"},
            {"captureId": "c1", "localKernelKey": "k1"},
        ],
        "capabilities": {"op_hooks": {"rmsnorm": "serving_hooked"}},
        "window_metrics": {
            "window_elapsed_us": 1000.0,
            "stock_spans": [{"local_kernel_key": "k0", "total_gpu_time_us": 10.0}] * 6,
            "stage_bucket_rows": [
                {
                    "local_kernel_key": "k0",
                    "bucket_id": "num_tokens=1",
                    "stock_latency_us": 2.0,
                }
            ]
            * 4,
        },
        "model_profile": {"model_class": "Qwen3MoeForCausalLM", "is_moe": True},
        "diagnostics": {
            "cuda_graph_hotspots": [
                {"name": f"hot_{i}_" + ("a" * 80)} for i in range(6)
            ],
        },
    }
    # Budget large enough to keep both definitions + stage_bucket_rows + model_profile once hotspots and stock_spans drop.
    trimmed = probe_mod._enforce_payload_budget(payload, max_bytes=1250)
    assert len(trimmed["definitions"]) == 2
    assert trimmed["diagnostics"]["cuda_graph_hotspots"] == []
    assert trimmed["window_metrics"]["stock_spans"] == []
    assert trimmed["model_profile"]["model_class"] == "Qwen3MoeForCausalLM"
