"""Tests for multi-rank worker dispatch aggregation, boot_id restart detection, and non-target traffic."""

from __future__ import annotations

import asyncio
from types import SimpleNamespace
from typing import Any

from gpustack_engine_sentinel.kernel_loader import (
    aggregate_kernel_reports,
    reset_process_kernel_registry,
)
from gpustack_engine_sentinel.latch import BootLatch
from gpustack_engine_sentinel.probe import ProbeManager, format_local_kernel_key
from gpustack_engine_sentinel.server import SentinelControlPlane
from gpustack_engine_sentinel.sglang.hooks import (
    STATE_NAMESPACE_KEY,
    SGLangSentinelBackend,
)
from gpustack_engine_sentinel.vllm.hooks import VLLMSentinelBackend
from gpustack_engine_sentinel.vllm.utility import attach_engine_core_utility


def _make_key(op_family: str, hidden_size: int) -> str:
    return format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family=op_family,
        const_axes={"hidden_size": hidden_size},
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )


class _FakeTPWorker:
    def __init__(
        self,
        rank: int,
        worker_boot_id: str,
        key: str,
        digest: str,
        stats: dict[str, dict[str, int]],
    ) -> None:
        self.rank = rank
        self._gpustack_worker_boot_id = worker_boot_id
        self._key = key
        self._digest = digest
        self.stats = stats

    def _gpustack_kernel_report(self) -> dict[str, Any]:
        return {
            "rank": self.rank,
            "worker_boot_id": self._gpustack_worker_boot_id,
            "loaded_kernel_keys": [self._key],
            "dispatch_manifest_digest": self._digest,
            "kernel_dispatch_stats": self.stats,
        }


class _FakeModelExecutor:
    def __init__(self, workers: list[_FakeTPWorker]) -> None:
        self.workers = workers

    def collective_rpc(self, fn: Any, args: tuple[Any, ...] = ()) -> list[Any]:
        return [fn(w, *args) for w in self.workers]


class _FakeEngineCore:
    def __init__(self, dp_rank: int, workers: list[_FakeTPWorker]) -> None:
        self.vllm_config = SimpleNamespace(
            parallel_config=SimpleNamespace(
                data_parallel_rank=dp_rank,
                data_parallel_size=1,
                tensor_parallel_size=len(workers),
            ),
            scheduler_config=SimpleNamespace(),
        )
        self.scheduler = SimpleNamespace(
            max_num_running_reqs=64,
            max_num_active_reqs=64,
            max_num_scheduled_tokens=2048,
            scheduler_config=self.vllm_config.scheduler_config,
        )
        self.model_executor = _FakeModelExecutor(workers)


class _FakeMPClient:
    def __init__(self, cores: list[_FakeEngineCore]) -> None:
        self.cores = cores
        self.core_engines = [f"core-{i}" for i in range(len(cores))]

    async def call_utility_all_async(
        self, method_name: str, payload: dict[str, Any]
    ) -> list[dict[str, Any]]:
        return [getattr(c, method_name)(payload) for c in self.cores]


def test_vllm_multi_rank_worker_aggregation_restart_detection_and_non_target_traffic(
    tmp_path: Any,
) -> None:
    reset_process_kernel_registry()
    attach_engine_core_utility(_FakeEngineCore)

    target_key = _make_key("rmsnorm", 4096)
    other_key = _make_key("layernorm", 4096)
    digest = "sha256:" + ("a" * 64)

    w0 = _FakeTPWorker(
        0,
        "worker-boot-0",
        target_key,
        digest,
        {
            target_key: {
                "applicable_invocations": 10,
                "eager_hits": 0,
                "compiled_hits": 0,
                "graph_captures": 1,
                "graph_bound_replays": 10,
                "compile_bypasses": 0,
                "shape_mismatches": 3,
                "runtime_fallbacks": 0,
            }
        },
    )
    w1 = _FakeTPWorker(
        1,
        "worker-boot-1",
        target_key,
        digest,
        {
            target_key: {
                "applicable_invocations": 10,
                "eager_hits": 0,
                "compiled_hits": 0,
                "graph_captures": 1,
                "graph_bound_replays": 10,
                "compile_bypasses": 0,
                "shape_mismatches": 3,
                "runtime_fallbacks": 0,
            }
        },
    )

    core = _FakeEngineCore(0, [w0, w1])
    backend = VLLMSentinelBackend()
    backend.bind(
        SimpleNamespace(engine_core=_FakeMPClient([core]), errored=False),
        SimpleNamespace(),
        SimpleNamespace(),
    )
    latch = BootLatch(require_ack=False)
    plane = SentinelControlPlane(
        backend=backend,
        latch=latch,
        probe_manager=ProbeManager(
            backend=backend,
            latch=latch,
            staging_root=tmp_path / "probe",
            sweep_on_init=False,
        ),
    )

    status, rc1 = asyncio.run(plane.handle_get_runtime_config())
    assert status == 200
    assert rc1["loaded_kernel_keys"] == [target_key]
    assert rc1["dispatch_manifest_digest"] == digest
    agg_stats = rc1["kernel_dispatch_stats"][target_key]
    assert agg_stats["applicable_invocations"] == 20
    assert agg_stats["graph_bound_replays"] == 20
    assert agg_stats["shape_mismatches"] == 6
    worker_boots_before = {
        (item["rank"], item["worker_boot_id"]) for item in rc1["worker_ranks"]
    }
    assert worker_boots_before == {(0, "worker-boot-0"), (1, "worker-boot-1")}

    # Repeated polling with identical worker_boot_id must NOT double-count monotonic stats.
    _, rc_repeat = asyncio.run(plane.handle_get_runtime_config())
    assert rc_repeat["kernel_dispatch_stats"][target_key]["graph_bound_replays"] == 20

    # Simulate mid-window worker restart on TP rank 1: new worker_boot_id and reset counters.
    w1._gpustack_worker_boot_id = "worker-boot-1-restarted"
    w1.stats = {
        target_key: {
            "applicable_invocations": 2,
            "eager_hits": 0,
            "compiled_hits": 0,
            "graph_captures": 1,
            "graph_bound_replays": 2,
            "compile_bypasses": 0,
            "shape_mismatches": 0,
            "runtime_fallbacks": 0,
        }
    }
    _, rc_restarted = asyncio.run(plane.handle_get_runtime_config())
    worker_boots_after = {
        (item["rank"], item["worker_boot_id"]) for item in rc_restarted["worker_ranks"]
    }
    assert worker_boots_after == {
        (0, "worker-boot-0"),
        (1, "worker-boot-1-restarted"),
    }
    assert worker_boots_after != worker_boots_before

    # Non-target-key traffic: traffic exercises other_key / mismatched shapes only -> target key has 0 applicable_invocations.
    w0.stats = {
        target_key: {
            "applicable_invocations": 0,
            "eager_hits": 0,
            "compiled_hits": 0,
            "graph_captures": 0,
            "graph_bound_replays": 0,
            "compile_bypasses": 0,
            "shape_mismatches": 14,
            "runtime_fallbacks": 0,
        },
        other_key: {
            "applicable_invocations": 14,
            "eager_hits": 14,
            "compiled_hits": 0,
            "graph_captures": 0,
            "graph_bound_replays": 0,
            "compile_bypasses": 0,
            "shape_mismatches": 0,
            "runtime_fallbacks": 0,
        },
    }
    w1.stats = dict(w0.stats)
    _, rc_non_target = asyncio.run(plane.handle_get_runtime_config())
    assert (
        rc_non_target["kernel_dispatch_stats"][target_key]["applicable_invocations"]
        == 0
    )
    assert rc_non_target["kernel_dispatch_stats"][target_key]["shape_mismatches"] == 28
    assert rc_non_target["kernel_dispatch_stats"][other_key]["eager_hits"] == 28


def test_sglang_multi_rank_dispatch_aggregation_and_deduplication() -> None:
    sgl_key = format_local_kernel_key(
        engine="SGLang",
        engine_version="0.4.6",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="rmsnorm",
        const_axes={"hidden_size": 4096},
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )
    digest = "sha256:" + ("b" * 64)

    class _FakeTM:
        is_pause = False
        gracefully_exit = False
        server_status = "Healthy"

        async def get_internal_state(self) -> list[dict[str, Any]]:
            return [
                {
                    STATE_NAMESPACE_KEY: {
                        "rank_id": 0,
                        "boot_id": "sgl-boot-0",
                        "worker_boot_id": "sgl-boot-0",
                        "membership_epoch": 1,
                        "applied_digest": "cfg-1",
                        "supported_fields": [],
                        "unsupported_fields": [],
                        "boot_defaults": {},
                        "values": {},
                        "loaded_kernel_keys": [sgl_key],
                        "dispatch_manifest_digest": digest,
                        "kernel_dispatch_stats": {
                            sgl_key: {
                                "applicable_invocations": 7,
                                "eager_hits": 2,
                                "compiled_hits": 0,
                                "graph_captures": 1,
                                "graph_bound_replays": 5,
                                "compile_bypasses": 0,
                                "shape_mismatches": 0,
                                "runtime_fallbacks": 0,
                            }
                        },
                    }
                },
                {
                    STATE_NAMESPACE_KEY: {
                        "rank_id": 1,
                        "boot_id": "sgl-boot-1",
                        "worker_boot_id": "sgl-boot-1",
                        "membership_epoch": 1,
                        "applied_digest": "cfg-1",
                        "supported_fields": [],
                        "unsupported_fields": [],
                        "boot_defaults": {},
                        "values": {},
                        "loaded_kernel_keys": [sgl_key],
                        "dispatch_manifest_digest": digest,
                        "kernel_dispatch_stats": {
                            sgl_key: {
                                "applicable_invocations": 8,
                                "eager_hits": 3,
                                "compiled_hits": 0,
                                "graph_captures": 1,
                                "graph_bound_replays": 5,
                                "compile_bypasses": 0,
                                "shape_mismatches": 0,
                                "runtime_fallbacks": 0,
                            }
                        },
                    }
                },
            ]

    http_mod = SimpleNamespace(
        _global_state=SimpleNamespace(tokenizer_manager=_FakeTM())
    )
    backend = SGLangSentinelBackend(http_mod)
    state = asyncio.run(backend.get_runtime_config())
    assert state["loaded_kernel_keys"] == [sgl_key]
    assert state["kernel_dispatch_stats"][sgl_key]["applicable_invocations"] == 15
    assert state["kernel_dispatch_stats"][sgl_key]["eager_hits"] == 5
    assert state["kernel_dispatch_stats"][sgl_key]["graph_bound_replays"] == 10
    assert len(state["worker_ranks"]) == 2

    # Merging the aggregated summary with an updated monotonic snapshot for sgl-boot-0 updates rank 0 without double-counting rank 1.
    updated = aggregate_kernel_reports(
        [
            state,
            {
                "worker_boot_id": "sgl-boot-0",
                "rank": 0,
                "loaded_kernel_keys": [sgl_key],
                "dispatch_manifest_digest": digest,
                "kernel_dispatch_stats": {
                    sgl_key: {
                        "applicable_invocations": 10,
                        "eager_hits": 2,
                        "compiled_hits": 0,
                        "graph_captures": 1,
                        "graph_bound_replays": 8,
                        "compile_bypasses": 0,
                        "shape_mismatches": 0,
                        "runtime_fallbacks": 0,
                    }
                },
            },
        ]
    )
    assert updated["kernel_dispatch_stats"][sgl_key]["applicable_invocations"] == 18
    assert updated["kernel_dispatch_stats"][sgl_key]["graph_bound_replays"] == 13
