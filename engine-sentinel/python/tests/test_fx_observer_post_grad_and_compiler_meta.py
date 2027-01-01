"""Tests for post-grad FX observer capture, compiler metadata export, and payload budget priority."""

from __future__ import annotations

import enum
import gc
import json
import sys
import types
import weakref
from typing import Any

import pytest

from gpustack_engine_sentinel import fx_observer
from gpustack_engine_sentinel import probe as probe_mod
from gpustack_engine_sentinel.sglang import hooks as sglang_hooks
from gpustack_engine_sentinel.vllm import utility as vllm_utility


@pytest.fixture(autouse=True)
def _reset_fx_observer_between_tests() -> Any:
    fx_observer.reset_fx_observer_state()
    yield
    fx_observer.uninstall_fx_observer()
    fx_observer.reset_fx_observer_state()


class _FakeMetaTensor:
    def __init__(
        self, shape: tuple[int | str, ...], dtype: str = "torch.bfloat16"
    ) -> None:
        self.shape = shape
        self.dtype = dtype

    def is_contiguous(self) -> bool:
        return True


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
        self, nodes: list[_FakeNode], *, submods: list[tuple[str, Any]] | None = None
    ) -> None:
        self.graph = _FakeGraph(nodes)
        self._submods = submods or []

    def named_modules(self) -> list[tuple[str, Any]]:
        return [("", self), *self._submods]


def _make_gm(tag: str, *, num_ops: int = 3) -> _FakeGraphModule:
    nodes: list[_FakeNode] = [
        _FakeNode(
            "placeholder",
            "x",
            "x",
            meta={"val": _FakeMetaTensor(("s0", 4096))},
        )
    ]
    prev = nodes[0]
    for idx in range(num_ops):
        nxt = _FakeNode(
            "call_function",
            f"{tag}_{idx}",
            f"torch.ops.vllm.{tag}_{idx}",
            args=(prev,),
            meta={"val": _FakeMetaTensor(("s0", 4096))},
        )
        nodes.append(nxt)
        prev = nxt
    nodes.append(_FakeNode("output", "output", "output", args=(prev,)))
    return _FakeGraphModule(nodes)


def test_compile_fx_inner_hooks_post_grad_and_uninstalls_cleanly(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    fx_observer.reset_fx_observer_state()
    calls: list[str] = []

    def _orig_compile_fx_inner(gm: Any, _inputs: Any) -> str:
        calls.append("compile_fx_inner")
        return f"inner:{len(gm.graph.nodes)}"

    def _orig_compile_fx(gm: Any, inputs: Any, *, inner_compile: Any = None) -> str:
        calls.append("compile_fx")
        if callable(inner_compile):
            return inner_compile(gm, inputs)
        return f"outer:{len(gm.graph.nodes)}"

    fake_inductor = types.SimpleNamespace(
        compile_fx=_orig_compile_fx,
        compile_fx_inner=_orig_compile_fx_inner,
    )
    monkeypatch.setitem(sys.modules, "torch._inductor.compile_fx", fake_inductor)
    fake_torch = types.SimpleNamespace(compile=lambda fn, **kw: fn)

    assert fx_observer.install_fx_observer(force=True, torch_mod=fake_torch) is True
    try:
        gm_pre = _make_gm("pre_op")
        gm_post = _make_gm("post_op")
        gm_kw_inner = _make_gm("kw_inner_op")

        assert fake_inductor.compile_fx(gm_pre, []) == "outer:5"
        assert fake_inductor.compile_fx_inner(gm_post, []) == "inner:5"
        assert (
            fake_inductor.compile_fx(
                gm_kw_inner,
                [],
                inner_compile=lambda gm, _i: f"custom:{len(gm.graph.nodes)}",
            )
            == "custom:5"
        )

        assert calls == ["compile_fx", "compile_fx_inner", "compile_fx"]
        snaps = fx_observer.collect_fx_graph_snapshots()
        by_target = {s["nodes"][1]["target"]: s for s in snaps}

        assert by_target["torch.ops.vllm.post_op_0"]["source"] == (
            fx_observer.FX_SOURCE_INDUCTOR_COMPILE_FX_INNER
        )
        assert by_target["torch.ops.vllm.post_op_0"]["stage"] == (
            fx_observer.FX_STAGE_POST_GRAD
        )
        # Same graph seen by compile_fx (pre_grad) and explicit inner_compile (post_grad)
        # upgrades cleanly to post_grad!
        assert by_target["torch.ops.vllm.kw_inner_op_0"]["stage"] == (
            fx_observer.FX_STAGE_POST_GRAD
        )
        assert by_target["torch.ops.vllm.pre_op_0"]["stage"] == (
            fx_observer.FX_STAGE_PRE_GRAD
        )
        # Non-truncated post_grad graphs come ahead of pre_grad graphs.
        assert snaps[0]["stage"] == fx_observer.FX_STAGE_POST_GRAD
        assert snaps[1]["stage"] == fx_observer.FX_STAGE_POST_GRAD
    finally:
        restored = fx_observer.uninstall_fx_observer()
        assert restored >= 2
        assert fake_inductor.compile_fx is _orig_compile_fx
        assert fake_inductor.compile_fx_inner is _orig_compile_fx_inner


def test_collect_fx_graph_snapshots_walks_piecewise_and_vllm_backend_when_outer_truncated() -> (
    None
):
    fx_observer.reset_fx_observer_state()

    # Simulate warm persistent compile-cache boot where only a truncated >512-node
    # outer torch_compile_backend graph was observed at compile time.
    truncated_outer = _make_gm(
        "outer_dynamo", num_ops=fx_observer.MAX_FX_NODES_PER_GRAPH + 40
    )
    fx_observer.record_fx_graph(
        truncated_outer, source=fx_observer.FX_SOURCE_TORCH_COMPILE_BACKEND
    )

    # PiecewiseBackend holds a non-truncated post-grad subgraph + cyclic back-ref to VllmBackend.
    pw_gm = _make_gm("fused_add_rms_norm_piecewise", num_ops=4)
    weak_pw_gm = weakref.ref(pw_gm)

    class _ConcreteSizeEntry:
        def __init__(self, graph: Any) -> None:
            self.graph = graph

    class _PiecewiseBackend:
        def __init__(self, graph: Any) -> None:
            self.graph = graph
            self.concrete_size_entries = {4: _ConcreteSizeEntry(graph)}
            self.vllm_backend: Any = None

    class _VllmBackend:
        def __init__(self, pw: Any) -> None:
            self.piecewise_backends = [pw]
            self.split_gm = _FakeGraphModule(
                [_FakeNode("call_module", "submod_0", "submod_0")],
                submods=[("submod_0", pw)],
            )

    pw_backend = _PiecewiseBackend(pw_gm)
    vllm_backend = _VllmBackend(pw_backend)
    pw_backend.vllm_backend = vllm_backend

    runner = types.SimpleNamespace(
        model=types.SimpleNamespace(vllm_backend=vllm_backend)
    )

    snaps = fx_observer.collect_fx_graph_snapshots(model=runner.model, runner=runner)
    assert len(snaps) >= 2
    # Non-truncated post_grad piecewise subgraph is prioritized FIRST over truncated outer graph!
    assert snaps[0]["stage"] == fx_observer.FX_STAGE_POST_GRAD
    assert snaps[0]["truncated"] is False
    assert any(
        n["target"] == "torch.ops.vllm.fused_add_rms_norm_piecewise_0"
        for n in snaps[0]["nodes"]
    )
    assert any(s["truncated"] is True for s in snaps[1:])

    # Verify zero reference retention on inspected piecewise graph module.
    del pw_gm, pw_backend, vllm_backend, runner
    gc.collect()
    assert weak_pw_gm() is None


def test_bound_fx_graphs_by_bytes_prioritizes_non_truncated_post_grad() -> None:
    graphs = [
        {
            "graph_id": "a",
            "graph_hash16": "aaaaaaaaaaaaaaaa",
            "source": fx_observer.FX_SOURCE_TORCH_COMPILE_BACKEND,
            "stage": fx_observer.FX_STAGE_PRE_GRAD,
            "repeat_count": 50,
            "num_nodes": 800,
            "truncated": True,
            "nodes": [{"name": "x" * 600}],
        },
        {
            "graph_id": "b",
            "graph_hash16": "bbbbbbbbbbbbbbbb",
            "source": fx_observer.FX_SOURCE_TORCH_COMPILE_BACKEND,
            "stage": fx_observer.FX_STAGE_PRE_GRAD,
            "repeat_count": 10,
            "num_nodes": 12,
            "truncated": False,
            "nodes": [{"name": "y" * 200}],
        },
        {
            "graph_id": "c",
            "graph_hash16": "cccccccccccccccc",
            "source": fx_observer.FX_SOURCE_INDUCTOR_COMPILE_FX_INNER,
            "stage": fx_observer.FX_STAGE_POST_GRAD,
            "repeat_count": 4,
            "num_nodes": 10,
            "truncated": False,
            "nodes": [{"name": "z" * 200}],
        },
    ]
    bounded = fx_observer._bound_fx_graphs_by_bytes(graphs, max_bytes=450)
    assert len(bounded) == 1
    assert bounded[0]["graph_hash16"] == "cccccccccccccccc"
    assert bounded[0]["stage"] == fx_observer.FX_STAGE_POST_GRAD


def test_vllm_worker_extracts_bounded_compilation_config_and_moe_hints() -> None:
    class _CompilationMode(enum.IntEnum):
        VLLM_COMPILE = 3

    class _CUDAGraphMode(enum.Enum):
        FULL_AND_PIECEWISE = "FULL_AND_PIECEWISE"

    class _FusedMoE:
        def __init__(self, bsm: int) -> None:
            self.block_size_m = bsm
            self.moe_config = types.SimpleNamespace(
                block_size_m=bsm, rocm_aiter_moe_enabled=False
            )

    class _RaisingMoE:
        @property
        def block_size_m(self) -> int:
            raise RuntimeError("lazy moe property unavailable")

    class _FakeModel:
        def named_modules(self) -> list[tuple[str, Any]]:
            return [
                ("layers.0.broken_moe", _RaisingMoE()),
                ("layers.1.mlp", _FusedMoE(16)),
                ("layers.2.mlp", _FusedMoE(32)),
            ]

    comp_cfg = types.SimpleNamespace(
        level=3,
        mode=_CompilationMode.VLLM_COMPILE,
        backend="inductor",
        use_inductor=True,
        cudagraph_mode=_CUDAGraphMode.FULL_AND_PIECEWISE,
        max_cudagraph_capture_size=512,
        cudagraph_capture_sizes=[32, 1, 8, 4, 16, 4],
        compile_sizes=[4, 16, 32],
        compile_ranges_endpoints=[16, 64, 256],
        splitting_ops=["vllm.unified_attention_with_output"],
        custom_ops=["none", "+rms_norm"],
        pass_config=types.SimpleNamespace(
            enable_fusion=True,
            enable_noop=True,
            enable_fi_allreduce_fusion=False,
        ),
    )
    worker = types.SimpleNamespace(
        vllm_config=types.SimpleNamespace(
            compilation_config=comp_cfg,
            parallel_config=types.SimpleNamespace(tensor_parallel_size=1),
            model_config=types.SimpleNamespace(dtype="bfloat16"),
        ),
        model_runner=types.SimpleNamespace(model=_FakeModel()),
    )

    raw_meta = vllm_utility._extract_worker_raw_metadata(worker, observed_tokens=4)
    cc = raw_meta["compilation_config"]
    assert cc["level"] == 3
    assert cc["mode"] == "VLLM_COMPILE"
    assert cc["backend"] == "inductor"
    assert cc["use_inductor"] is True
    assert cc["cudagraph_mode"] == "FULL_AND_PIECEWISE"
    assert cc["max_cudagraph_capture_size"] == 512
    assert cc["cudagraph_capture_sizes"] == [1, 4, 8, 16, 32]
    assert cc["compile_sizes"] == [4, 16, 32]
    assert cc["compile_ranges_endpoints"] == [16, 64, 256]
    assert cc["splitting_ops"] == ["vllm.unified_attention_with_output"]
    assert cc["custom_ops"] == ["none", "+rms_norm"]
    assert cc["pass_config"] == {
        "enable_fusion": True,
        "enable_noop": True,
        "enable_fi_allreduce_fusion": False,
    }
    assert cc["moe_block_size_m"] == [16, 32]
    assert cc["rocm_aiter_moe_enabled"] is False
    assert (
        len(json.dumps(cc, separators=(",", ":"), allow_nan=False).encode("utf-8"))
        <= probe_mod.MAX_COMPILATION_CONFIG_BYTES
    )

    # Oversized custom_ops / splitting_ops lists are deterministically trimmed to <= 1024 bytes
    # while retaining core scalar flags.
    huge_cfg = types.SimpleNamespace(
        level=3,
        mode=_CompilationMode.VLLM_COMPILE,
        backend="inductor",
        use_inductor=True,
        cudagraph_mode=_CUDAGraphMode.FULL_AND_PIECEWISE,
        max_cudagraph_capture_size=512,
        cudagraph_capture_sizes=list(range(1, 65)),
        splitting_ops=[f"vllm.splitting_op_{i}_" + ("a" * 60) for i in range(32)],
        custom_ops=[f"+custom_op_{i}_" + ("b" * 60) for i in range(64)],
        pass_config={"enable_fusion": True, "enable_noop": False},
    )
    huge_worker = types.SimpleNamespace(
        vllm_config=types.SimpleNamespace(compilation_config=huge_cfg)
    )
    huge_meta = vllm_utility._extract_worker_raw_metadata(
        huge_worker, observed_tokens=1
    )
    huge_cc = huge_meta["compilation_config"]
    encoded_huge = json.dumps(huge_cc, separators=(",", ":"), allow_nan=False).encode(
        "utf-8"
    )
    assert len(encoded_huge) <= 1024
    assert huge_cc["mode"] == "VLLM_COMPILE"
    assert huge_cc["use_inductor"] is True
    assert huge_cc["cudagraph_mode"] == "FULL_AND_PIECEWISE"

    # Minimal worker without compilation_config omits the key cleanly.
    minimal_worker = types.SimpleNamespace(
        vllm_config=types.SimpleNamespace(
            parallel_config=types.SimpleNamespace(tensor_parallel_size=1)
        )
    )
    minimal_meta = vllm_utility._extract_worker_raw_metadata(
        minimal_worker, observed_tokens=1
    )
    assert "compilation_config" not in minimal_meta


def test_sglang_extracts_and_merges_bounded_compilation_config() -> None:
    server_args = types.SimpleNamespace(
        enable_torch_compile=True,
        torch_compile_max_bs=32,
        disable_cuda_graph=False,
        enable_piecewise_cuda_graph=True,
        cuda_graph_max_bs=256,
        piecewise_cuda_graph_tokens=[4, 16, 64],
    )
    runner = types.SimpleNamespace(
        model=None,
        model_config=None,
        server_args=server_args,
        capture_bs=[1, 2, 4, 8, 16],
    )
    scheduler = types.SimpleNamespace(
        tp_worker=types.SimpleNamespace(model_runner=runner),
        model_config=None,
        server_args=server_args,
    )

    worker_snap = sglang_hooks._extract_sglang_scheduler_worker_snapshot(scheduler)
    w_cc = worker_snap["raw_model_metadata"]["compilation_config"]
    assert w_cc["use_inductor"] is True
    assert w_cc["backend"] == "inductor"
    assert w_cc["cudagraph_mode"] == "FULL_AND_PIECEWISE"
    assert w_cc["max_cudagraph_capture_size"] == 256
    assert w_cc["cudagraph_capture_sizes"] == [1, 2, 4, 8, 16]
    assert w_cc["compile_sizes"] == [4, 16, 64]
    assert w_cc["compile_ranges_endpoints"] == [32]

    tm = types.SimpleNamespace(
        model_config=None,
        server_args=types.SimpleNamespace(enable_torch_compile=True),
    )
    tm_meta = sglang_hooks.SGLangSentinelBackend._extract_sglang_raw_metadata(tm)
    merged = sglang_hooks.SGLangSentinelBackend._merge_worker_metadata(
        tm_meta, worker_snap["raw_model_metadata"]
    )
    assert merged["compilation_config"]["cudagraph_capture_sizes"] == [1, 2, 4, 8, 16]
    assert merged["compilation_config"]["use_inductor"] is True

    # Scalar int piecewise_cuda_graph_tokens / cuda_graph_bs survive sanitization.
    scalar_args = types.SimpleNamespace(
        enable_torch_compile=True,
        cuda_graph_bs=16,
        piecewise_cuda_graph_tokens=32,
    )
    scalar_meta = sglang_hooks.SGLangSentinelBackend._extract_sglang_raw_metadata(
        types.SimpleNamespace(model_config=None, server_args=scalar_args)
    )
    assert scalar_meta["compilation_config"]["cudagraph_capture_sizes"] == [16]
    assert scalar_meta["compilation_config"]["compile_sizes"] == [32]

    # Minimal mock without compiler attributes omits compilation_config cleanly.
    empty_meta = sglang_hooks.SGLangSentinelBackend._extract_sglang_raw_metadata(
        types.SimpleNamespace(model_config=None, server_args=types.SimpleNamespace())
    )
    assert "compilation_config" not in empty_meta


def test_enforce_payload_budget_trims_raw_events_and_live_modules_before_fx_graphs() -> (
    None
):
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
        "fx_graphs": [
            {
                "graph_id": "fx_0",
                "stage": "post_grad",
                "truncated": False,
                "nodes": [{"name": "norm_0", "target": "vllm.rms_norm"}],
            }
        ],
        "raw_events": [{"name": f"ev_{i}_" + ("e" * 200)} for i in range(6)],
        "raw_model_metadata": {
            "compilation_config": {"mode": "VLLM_COMPILE", "use_inductor": True},
            "live_modules": [{"cls": f"mod_{i}_" + ("m" * 200)} for i in range(6)],
        },
        "diagnostics": {},
    }

    # Budget tight enough to empty raw_events and live_modules while preserving
    # distilled fields + fx_graphs + compilation_config.
    budget_with_fx = (
        len(
            json.dumps(
                {
                    **payload,
                    "raw_events": [],
                    "raw_model_metadata": {
                        "compilation_config": payload["raw_model_metadata"][
                            "compilation_config"
                        ]
                    },
                    "diagnostics": {"truncated": True},
                },
                separators=(",", ":"),
            ).encode("utf-8")
        )
        + 16
    )
    trimmed = probe_mod._enforce_payload_budget(payload, max_bytes=budget_with_fx)
    assert trimmed["diagnostics"]["truncated"] is True
    assert "fx_graphs" in trimmed and len(trimmed["fx_graphs"]) == 1
    assert trimmed["fx_graphs"][0]["stage"] == "post_grad"
    assert trimmed["raw_model_metadata"]["compilation_config"]["use_inductor"] is True
    assert len(trimmed["raw_events"]) == 0
    assert "live_modules" not in trimmed["raw_model_metadata"]
