"""Tests for per-key kernel dispatch counters and CUDAGraph capture/replay binding."""

from __future__ import annotations

import hashlib
import json
import sys
import types
from pathlib import Path
from typing import Any

import pytest

from gpustack_engine_sentinel.kernel_loader import (
    ENV_KERNEL_ARTIFACT_DIR,
    get_process_kernel_registry,
    get_process_kernel_report,
    patch_torch_cuda_graph,
    patch_vllm_custom_op_module,
    patch_vllm_layernorm_module,
    patch_vllm_rotary_embedding_module,
    reset_process_kernel_registry,
)
from gpustack_engine_sentinel.probe import format_local_kernel_key
from gpustack_engine_sentinel.protocol import DISPATCH_MANIFEST_SCHEMA_VERSION


class _MiniTensor:
    def __init__(self, shape: tuple[int, ...], val: float = 1.0) -> None:
        self.shape = shape
        self.val = val
        self.dtype = "bfloat16"
        self.device = "cuda"

    def float(self) -> _MiniTensor:
        return self

    def pow(self, _p: float) -> _MiniTensor:
        return self

    def mean(self, _dim: int, keepdim: bool = False) -> _MiniTensor:
        del keepdim
        return self

    def to(self, _dt: Any) -> _MiniTensor:
        return self

    def __add__(self, _other: Any) -> _MiniTensor:
        return self

    def __mul__(self, _other: Any) -> _MiniTensor:
        return self


def _install_mock_torch_with_cudagraph(monkeypatch: pytest.MonkeyPatch) -> Any:
    capturing = [False]

    class CUDAGraph:
        def __init__(self) -> None:
            self.replays = 0

        def capture_begin(self, *_args: Any, **_kwargs: Any) -> None:
            capturing[0] = True

        def capture_end(self) -> None:
            capturing[0] = False

        def replay(self) -> None:
            self.replays += 1

    registered_ops: dict[str, Any] = {}

    def custom_op(
        qualname: str,
        fn: Any,
        mutates_args: tuple[str, ...] = (),
        schema: str = "",
    ) -> Any:
        del mutates_args, schema

        class _OpHandle:
            def __call__(self, *args: Any, **kwargs: Any) -> Any:
                return fn(*args, **kwargs)

            @staticmethod
            def register_fake(_fake_fn: Any) -> None:
                return None

        handle = _OpHandle()
        registered_ops[qualname] = handle
        return handle

    compiling = [False]
    torch_mod = types.ModuleType("torch")
    cuda_mod = types.SimpleNamespace(
        is_available=lambda: True,
        is_current_stream_capturing=lambda: capturing[0],
        CUDAGraph=CUDAGraph,
        graphs=types.SimpleNamespace(CUDAGraph=CUDAGraph),
    )
    torch_mod.cuda = cuda_mod  # type: ignore[attr-defined]
    torch_mod.compiler = types.SimpleNamespace(is_compiling=lambda: compiling[0])  # type: ignore[attr-defined]
    torch_mod.library = types.SimpleNamespace(custom_op=custom_op)  # type: ignore[attr-defined]
    torch_mod.rsqrt = lambda x: x  # type: ignore[attr-defined]
    torch_mod.empty_like = lambda x: x  # type: ignore[attr-defined]
    torch_mod._set_compiling = lambda flag: compiling.__setitem__(0, bool(flag))  # type: ignore[attr-defined]
    monkeypatch.setitem(sys.modules, "torch", torch_mod)
    return torch_mod


def _write_bundle(
    root: Path,
    *,
    op_family: str = "rmsnorm",
    hidden_size: int = 64,
    kernel_source: str | None = None,
) -> tuple[str, str]:
    (root / "kernels").mkdir(parents=True, exist_ok=True)
    (root / "solutions").mkdir(parents=True, exist_ok=True)
    const_axes = (
        {"hidden_size": hidden_size}
        if op_family != "rope_kv_append"
        else {"head_dim": hidden_size}
    )
    key = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family=op_family,
        const_axes=const_axes,
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )
    lib_file = root / "kernels" / f"{op_family}.py"
    lib_file.write_text(
        kernel_source or ("def run(x, weight, eps=1e-6):\n    return ('forged', x)\n"),
        encoding="utf-8",
    )
    sol_file = root / "solutions" / f"{op_family}.json"
    sol_file.write_text(
        json.dumps({"name": f"{op_family}_sol", "constAxes": const_axes}),
        encoding="utf-8",
    )
    manifest = {
        "schemaVersion": DISPATCH_MANIFEST_SCHEMA_VERSION,
        "compatibility": {
            "engine": "vLLM",
            "engineVersion": "0.8.5",
            "manufacturer": "nvidia",
            "architecture": "sm_90a",
        },
        "entries": [
            {
                "localKernelKey": key,
                "definition": f"{op_family}_{hidden_size}",
                "libraryPath": f"kernels/{op_family}.py",
                "solutionPath": f"solutions/{op_family}.json",
                "entrypoint": "run",
                "constAxes": const_axes,
            }
        ],
    }
    raw = json.dumps(manifest).encode("utf-8")
    (root / "dispatch-manifest.json").write_bytes(raw)
    digest = f"sha256:{hashlib.sha256(raw).hexdigest()}"
    return key, digest


def test_capture_only_vs_pure_cudagraph_replay_and_eager_compiled_counters(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    reset_process_kernel_registry()
    torch_mod = _install_mock_torch_with_cudagraph(monkeypatch)

    bundle = tmp_path / "bundle"
    key, digest = _write_bundle(bundle, op_family="rmsnorm", hidden_size=64)
    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(bundle))
    monkeypatch.setenv("GPUSTACK_ENGINE_VERSION", "0.8.5")
    monkeypatch.setenv("GPUSTACK_HARDWARE_MANUFACTURER", "nvidia")
    monkeypatch.setenv("GPUSTACK_HARDWARE_ARCHITECTURE", "sm_90a")

    ln_mod = types.ModuleType("vllm.model_executor.layers.layernorm")

    class RMSNorm:
        def __init__(self, hidden_size: int) -> None:
            self.hidden_size = hidden_size
            self.weight = _MiniTensor((hidden_size,))
            self.variance_epsilon = 1e-6

        def forward_cuda(self, x: Any, residual: Any = None) -> Any:
            return ("stock", x, residual)

    ln_mod.RMSNorm = RMSNorm  # type: ignore[attr-defined]
    patch_vllm_layernorm_module(ln_mod)
    assert patch_torch_cuda_graph(torch_mod) is True

    layer64 = ln_mod.RMSNorm(64)
    x64 = _MiniTensor((4, 64))
    x128 = _MiniTensor((4, 128))

    # 1. Capture-only: graph captures forged kernel once, zero replays yet.
    graph = torch_mod.cuda.CUDAGraph()
    graph.capture_begin()
    cap_out = layer64.forward_cuda(x64)
    graph.capture_end()
    assert cap_out[0] == "forged"

    rep_capture_only = get_process_kernel_report(engine="vLLM")
    stats_cap = rep_capture_only["kernel_dispatch_stats"][key]
    assert rep_capture_only["dispatch_manifest_digest"] == digest
    assert stats_cap["graph_captures"] == 1
    assert stats_cap["graph_bound_replays"] == 0
    assert stats_cap["eager_hits"] == 0
    assert stats_cap["compiled_hits"] == 0
    assert stats_cap["applicable_invocations"] == 0

    # 2. Pure graph replay: Python forward_cuda is NOT called, only graph.replay() runs 5 times.
    for _ in range(5):
        graph.replay()

    rep_replayed = get_process_kernel_report(engine="vLLM")
    stats_rep = rep_replayed["kernel_dispatch_stats"][key]
    assert stats_rep["graph_captures"] == 1
    assert stats_rep["graph_bound_replays"] == 5
    assert stats_rep["applicable_invocations"] == 5
    assert stats_rep["eager_hits"] == 0

    # 3. Eager execution and shape mismatch.
    eager_out = layer64.forward_cuda(x64)
    assert eager_out[0] == "forged"
    mismatch_out = layer64.forward_cuda(x128)
    assert mismatch_out[0] == "stock"

    # 4. Compiled execution via gpustack_forged::* custom_op.
    torch_mod._set_compiling(True)
    comp_out = layer64.forward_cuda(x64)
    assert comp_out[0] == "forged"
    # Residual != None falls back from compiled_dispatch -> compile_bypasses!
    bypass_out = layer64.forward_cuda(x64, residual=x64)
    assert bypass_out[0] == "stock"
    torch_mod._set_compiling(False)

    final_stats = get_process_kernel_report(engine="vLLM")["kernel_dispatch_stats"][key]
    assert final_stats["graph_captures"] == 1
    assert final_stats["graph_bound_replays"] == 5
    assert final_stats["eager_hits"] == 1
    assert final_stats["compiled_hits"] == 1
    assert final_stats["compile_bypasses"] == 1
    assert final_stats["shape_mismatches"] == 1
    # 5 graph replays + 1 eager + 1 compiled + 1 compile_bypass = 8 applicable invocations.
    assert final_stats["applicable_invocations"] == 8

    reset_process_kernel_registry()


def test_compile_bypass_during_cudagraph_capture_counts_applicable_without_forged_replays(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    reset_process_kernel_registry()
    torch_mod = _install_mock_torch_with_cudagraph(monkeypatch)

    bundle = tmp_path / "rope_bundle"
    key, _ = _write_bundle(
        bundle,
        op_family="rope_kv_append",
        hidden_size=128,
        kernel_source="def run(positions, q, k):\n    return (q, k)\n",
    )
    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(bundle))
    monkeypatch.setenv("GPUSTACK_ENGINE_VERSION", "0.8.5")
    monkeypatch.setenv("GPUSTACK_HARDWARE_MANUFACTURER", "nvidia")
    monkeypatch.setenv("GPUSTACK_HARDWARE_ARCHITECTURE", "sm_90a")

    rope_mod = types.ModuleType("vllm.model_executor.layers.rotary_embedding")

    class RotaryEmbedding:
        head_size = 128

        def forward_cuda(self, positions: Any, q: Any, k: Any) -> Any:
            return ("stock_rope", q, k, positions)

    rope_mod.RotaryEmbedding = RotaryEmbedding  # type: ignore[attr-defined]
    patch_vllm_rotary_embedding_module(rope_mod)
    patch_torch_cuda_graph(torch_mod)

    rope = rope_mod.RotaryEmbedding()
    pos = _MiniTensor((4,))
    q = _MiniTensor((4, 8, 128))
    k = _MiniTensor((4, 8, 128))

    # rope_kv_append has no torch.library.custom_op compiled dispatcher, so compiling during
    # graph capture records a stock-baked graph. Replaying it increments applicable_invocations
    # without incrementing graph_bound_replays!
    torch_mod._set_compiling(True)
    g = torch_mod.cuda.CUDAGraph()
    g.capture_begin()
    out = rope.forward_cuda(pos, q, k)
    g.capture_end()
    torch_mod._set_compiling(False)
    assert out[0] == "stock_rope"

    g.replay()
    g.replay()

    stats = get_process_kernel_report(engine="vLLM")["kernel_dispatch_stats"][key]
    assert stats["compile_bypasses"] == 1
    assert stats["graph_captures"] == 0
    assert stats["graph_bound_replays"] == 0
    assert stats["applicable_invocations"] == 2
    reset_process_kernel_registry()


def test_runtime_fallback_increments_counter_and_marks_kernel_load_error(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    reset_process_kernel_registry()
    _install_mock_torch_with_cudagraph(monkeypatch)

    bundle = tmp_path / "broken_bundle"
    key, _ = _write_bundle(
        bundle,
        op_family="rmsnorm",
        hidden_size=32,
        kernel_source="def run(x, weight, eps=1e-6):\n    raise RuntimeError('boom')\n",
    )
    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(bundle))
    monkeypatch.setenv("GPUSTACK_ENGINE_VERSION", "0.8.5")
    monkeypatch.setenv("GPUSTACK_HARDWARE_MANUFACTURER", "nvidia")
    monkeypatch.setenv("GPUSTACK_HARDWARE_ARCHITECTURE", "sm_90a")

    custom_mod = types.ModuleType("vllm.model_executor.custom_op")

    class BrokenRMSNorm:
        def __init__(self) -> None:
            self.weight = _MiniTensor((32,))
            self.variance_epsilon = 1e-6

        def forward_cuda(self, x: Any) -> Any:
            return ("stock_fallback", x)

    custom_mod.op_registry = {"rms_norm": BrokenRMSNorm}  # type: ignore[attr-defined]
    patch_vllm_custom_op_module(custom_mod)

    norm = BrokenRMSNorm()
    x = _MiniTensor((2, 32))
    assert norm.forward_cuda(x)[0] == "stock_fallback"
    assert norm.forward_cuda(x)[0] == "stock_fallback"

    rep = get_process_kernel_report(engine="vLLM")
    assert rep["kernel_load_error"] == "unsupported_kernel_artifact"
    stats = rep["kernel_dispatch_stats"][key]
    assert stats["runtime_fallbacks"] == 2
    assert stats["applicable_invocations"] == 2
    assert stats["eager_hits"] == 0
    assert get_process_kernel_registry().is_override_disabled(key) is True
    reset_process_kernel_registry()


def test_concurrent_to_report_digest_rotation_graphs_hook_and_worker_boot_id() -> None:
    import threading

    from gpustack_engine_sentinel.kernel_loader import (
        KernelLoadStatus,
        aggregate_kernel_reports,
        patch_torch_cuda_graph,
    )
    from gpustack_engine_sentinel.vllm.utility import _enrich_worker_report

    reset_process_kernel_registry()
    reg = get_process_kernel_registry()
    status = KernelLoadStatus(
        configured=True,
        dispatch_manifest_digest="sha256:" + ("1" * 64),
        loaded_kernel_keys=[],
        worker_boot_id=reg.worker_boot_id,
        dispatch_stats=reg._stats,
    )
    reg._status = status

    errors: list[Exception] = []

    def _writer() -> None:
        try:
            for idx in range(120):
                reg.record_execution_hit(f"vllm/0.8/nvidia/sm_90a/rmsnorm/{idx:016x}")
        except Exception as exc:  # pragma: no cover
            errors.append(exc)

    def _reader() -> None:
        try:
            for _ in range(120):
                rep = status.to_report()
                assert "kernel_dispatch_stats" in rep
        except Exception as exc:  # pragma: no cover
            errors.append(exc)

    t1 = threading.Thread(target=_writer)
    t2 = threading.Thread(target=_reader)
    t1.start()
    t2.start()
    t1.join(timeout=5)
    t2.join(timeout=5)
    assert errors == []

    # Manifest digest rotation in-process replaces pre-rotation maxima cleanly.
    k0 = "vllm/0.8/nvidia/sm_90a/rmsnorm/0000000000000001"
    old_rep = {
        "worker_boot_id": "boot-same",
        "rank": 0,
        "loaded_kernel_keys": [k0],
        "dispatch_manifest_digest": "sha256:" + ("a" * 64),
        "kernel_dispatch_stats": {k0: {"applicable_invocations": 50, "eager_hits": 50}},
    }
    new_rep = {
        "worker_boot_id": "boot-same",
        "rank": 0,
        "loaded_kernel_keys": [k0],
        "dispatch_manifest_digest": "sha256:" + ("b" * 64),
        "kernel_dispatch_stats": {k0: {"applicable_invocations": 2, "eager_hits": 2}},
    }
    agg = aggregate_kernel_reports([old_rep, new_rep])
    assert agg["kernel_dispatch_stats"][k0]["eager_hits"] == 2

    # patch_torch_cuda_graph patches CUDAGraph directly from graphs_mod when torch_mod is None.
    graphs_mod = types.ModuleType("torch.cuda.graphs")

    class StandaloneGraph:
        def capture_begin(self) -> None:
            return None

        def capture_end(self) -> None:
            return None

        def replay(self) -> None:
            return None

    graphs_mod.CUDAGraph = StandaloneGraph  # type: ignore[attr-defined]
    assert patch_torch_cuda_graph(None, graphs_mod=graphs_mod) is True
    assert getattr(StandaloneGraph, "_gpustack_cudagraph_patched", False) is True

    # Slotted worker objects without _gpustack_worker_boot_id reuse process-stable boot_id.
    class _SlottedWorker:
        __slots__ = ("rank",)

        def __init__(self) -> None:
            self.rank = 0

    r1 = _enrich_worker_report(_SlottedWorker(), {"loaded_kernel_keys": [k0]})
    r2 = _enrich_worker_report(_SlottedWorker(), {"loaded_kernel_keys": [k0]})
    assert r1["worker_boot_id"] == reg.worker_boot_id
    assert r1["worker_boot_id"] == r2["worker_boot_id"]
    reset_process_kernel_registry()
