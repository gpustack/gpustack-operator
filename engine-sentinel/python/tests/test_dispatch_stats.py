"""Tests for op-agnostic per-key kernel dispatch counters and CUDAGraph capture/replay binding."""

from __future__ import annotations

import threading
import types

from gpustack_engine_sentinel.kernel_loader import (
    KernelLoadStatus,
    aggregate_kernel_reports,
    get_process_kernel_registry,
    patch_torch_cuda_graph,
    reset_process_kernel_registry,
)
from gpustack_engine_sentinel.vllm.utility import _enrich_worker_report


def test_concurrent_to_report_digest_rotation_graphs_hook_and_worker_boot_id() -> None:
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


def test_cudagraph_capture_and_replay_stats_handle_for_plugin_dispatch() -> None:
    """Verify plugin-reported CUDAGraph captures bind to graph replays cleanly."""
    reset_process_kernel_registry()
    reg = get_process_kernel_registry()
    reg._status = KernelLoadStatus(
        configured=True,
        dispatch_manifest_digest="sha256:" + ("1" * 64),
        loaded_kernel_keys=[],
        worker_boot_id=reg.worker_boot_id,
        dispatch_stats=reg._stats,
    )
    key = "vllm/0.34.0/nvidia/sm_89/fx_subgraph/0123456789abcdef"

    graphs_mod = types.ModuleType("torch.cuda.graphs")

    class _FakeCUDAGraph:
        def capture_begin(self) -> None:
            return None

        def capture_end(self) -> None:
            return None

        def replay(self) -> None:
            return None

    graphs_mod.CUDAGraph = _FakeCUDAGraph  # type: ignore[attr-defined]
    assert patch_torch_cuda_graph(None, graphs_mod=graphs_mod) is True

    g = _FakeCUDAGraph()
    g.capture_begin()
    try:
        reg.record_execution_hit(key, compiled=True)
    finally:
        g.capture_end()

    for _ in range(3):
        g.replay()

    snap = reg._stats[key].to_dict()
    assert snap["graph_captures"] == 1
    assert snap["graph_bound_replays"] == 3
    reset_process_kernel_registry()
