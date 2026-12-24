"""Tests for vLLM rank-0 collective_rpc probe, SGLang in-process probe, and lazy startup kernel loader."""

from __future__ import annotations

import gzip
import json
import os
from pathlib import Path
from types import SimpleNamespace
from typing import Any

import pytest
from asgi_harness import FakeFastAPIApp, run_sync, send_asgi_request

from gpustack_engine_sentinel.kernel_loader import (
    UNSUPPORTED_KERNEL_ARTIFACT_ERROR,
    aggregate_kernel_reports,
    load_kernel_dispatch_manifest,
    reset_process_kernel_registry,
)
from gpustack_engine_sentinel.latch import BootLatch
from gpustack_engine_sentinel.probe import ProbeManager, format_local_kernel_key
from gpustack_engine_sentinel.protocol import (
    DISPATCH_MANIFEST_SCHEMA_VERSION,
    ENV_KERNEL_ARTIFACT_DIR,
    ENV_PROBE_MIN_COOLDOWN_SECONDS,
    ENV_PROBE_SHM_DIR,
)
from gpustack_engine_sentinel.server import (
    SentinelControlPlane,
    ensure_outermost_sentinel_middleware,
)
from gpustack_engine_sentinel.sglang.hooks import (
    SGLangSentinelBackend,
    patch_sglang_internal_state_module,
)
from gpustack_engine_sentinel.vllm.hooks import VLLMSentinelBackend
from gpustack_engine_sentinel.vllm.utility import attach_engine_core_utility

REPO_PYTHON_ROOT = Path(__file__).resolve().parents[1]


class _FakeTorchProfiler:
    """Pure-Python profiler double mimicking torch.profiler.profile without importing torch."""

    def __init__(self, events: list[Any]) -> None:
        self._events = events
        self.entered = False
        self.exited = False
        self.steps = 0

    def __enter__(self) -> _FakeTorchProfiler:
        self.entered = True
        return self

    def __exit__(self, exc_type: Any, exc: Any, tb: Any) -> None:
        del exc_type, exc, tb
        self.exited = True

    def step(self) -> None:
        self.steps += 1

    def key_averages(self, group_by_input_shape: bool = False) -> list[Any]:
        del group_by_input_shape
        return list(self._events)


class _FakeGPUWorker:
    def __init__(self, events: list[Any], *, rank: int = 0) -> None:
        self.rank = rank
        self.exec_calls = 0
        self.profiler = _FakeTorchProfiler(events)
        self._gpustack_profiler_factory = lambda: self.profiler

    def execute_model(self, batch: Any = None) -> dict[str, Any]:
        self.exec_calls += 1
        return {"step": self.exec_calls, "batch": batch}


class _FakeModelExecutor:
    def __init__(
        self, rank0_worker: _FakeGPUWorker, *other_workers: _FakeGPUWorker
    ) -> None:
        self.rank0_worker = rank0_worker
        self.workers = [rank0_worker, *other_workers]
        self.collective_calls: list[dict[str, Any]] = []

    def collective_rpc(
        self,
        fn: Any,
        args: tuple[Any, ...] = (),
        unique_reply_rank: int | None = None,
    ) -> Any:
        self.collective_calls.append(
            {
                "fn": getattr(fn, "__name__", str(fn)),
                "unique_reply_rank": unique_reply_rank,
            }
        )
        # Mirror upstream vLLM multiproc_executor: broadcast to all workers, return unique_reply_rank reply.
        results = [fn(w, *args) for w in self.workers]
        if unique_reply_rank is not None:
            return results[unique_reply_rank]
        return results


class _FakeVLLMEngineCore:
    def __init__(
        self,
        rank: int,
        *,
        model_executor: Any = None,
        tp_size: int = 2,
        dp_size: int = 2,
    ) -> None:
        self.vllm_config = SimpleNamespace(
            parallel_config=SimpleNamespace(
                data_parallel_rank=rank,
                data_parallel_index=rank,
                data_parallel_size=dp_size,
                tensor_parallel_size=tp_size,
            ),
            model_config=SimpleNamespace(max_model_len=8192),
            scheduler_config=SimpleNamespace(
                max_num_seqs=64,
                max_num_batched_tokens=4096,
                long_prefill_token_threshold=0,
                enable_chunked_prefill=True,
                policy="fcfs",
                cache_aware_admission_window=0,
                cache_aware_admission_threshold=0.5,
            ),
        )
        self.scheduler = SimpleNamespace(
            scheduler_config=self.vllm_config.scheduler_config,
            cache_config=SimpleNamespace(enable_prefix_caching=True),
            max_num_running_reqs=64,
            max_num_active_reqs=64,
            max_num_scheduled_tokens=4096,
            is_encoder_decoder=False,
            policy="fcfs",
            cache_aware_window=0,
            cache_aware_threshold=0.5,
            connector=None,
            _kv_fetch_stages=None,
        )
        self.model_executor = model_executor


class _FakeMPClient:
    def __init__(self, cores: list[_FakeVLLMEngineCore]) -> None:
        self.cores = cores
        self.core_engines = [i.to_bytes(2, "little") for i in range(len(cores))]
        self.resources = SimpleNamespace(engine_dead=False)

    async def call_utility_all_async(self, method: str, *args: Any) -> list[Any]:
        return [getattr(c, method)(*args) for c in self.cores]


def test_vllm_rank0_collective_rpc_probe_autostops_and_distills(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setenv(ENV_PROBE_MIN_COOLDOWN_SECONDS, "0")
    attach_engine_core_utility(_FakeVLLMEngineCore)

    events = [
        SimpleNamespace(
            key="vllm::rms_norm",
            self_device_time_total=240.0,
            input_shapes=[[64, 4096], [4096]],
            input_dtypes=["bfloat16", "bfloat16"],
            count=3,
        ),
        SimpleNamespace(
            key="vllm::rotary_embedding",
            self_device_time_total=110.0,
            input_shapes=[[64, 8, 128]],
            input_dtypes=["bfloat16"],
            count=3,
        ),
        SimpleNamespace(
            key="cublasLtMatmul",
            self_device_time_total=950.0,
            input_shapes=[[64, 4096], [4096, 4096]],
            input_dtypes=["bfloat16", "bfloat16"],
            count=3,
        ),
        SimpleNamespace(
            key="ncclKernel_AllReduce",
            self_device_time_total=300.0,
            input_shapes=[[64, 4096]],
            input_dtypes=["bfloat16"],
            count=3,
        ),
    ]
    worker0 = _FakeGPUWorker(events, rank=0)
    worker1 = _FakeGPUWorker([], rank=1)
    exec0 = _FakeModelExecutor(worker0, worker1)
    core0 = _FakeVLLMEngineCore(0, model_executor=exec0, tp_size=2, dp_size=2)
    core1 = _FakeVLLMEngineCore(1, model_executor=None, tp_size=2, dp_size=2)
    ec = SimpleNamespace(engine_core=_FakeMPClient([core0, core1]), errored=False)

    backend = VLLMSentinelBackend()
    backend.bind(ec, SimpleNamespace(), SimpleNamespace())
    latch = BootLatch(require_ack=False)
    mgr = ProbeManager(
        backend=backend,
        latch=latch,
        staging_root=tmp_path,
        cooldown_seconds=0.0,
        sweep_on_init=False,
    )
    app = FakeFastAPIApp()
    plane = SentinelControlPlane(backend=backend, latch=latch, probe_manager=mgr)
    plane.install_routes(app)
    ensure_outermost_sentinel_middleware(app, control_plane=plane)

    async def _run() -> None:
        probe_id = "vllm-rank0-test"
        staging_dir = tmp_path / probe_id
        staging_dir.mkdir(parents=True, exist_ok=True)
        spec = {
            "probe_id": probe_id,
            "steps": 3,
            "output_dir": str(staging_dir),
            "staging_dir": str(staging_dir),
            "engine_version": "0.8.5+cu128",
            "manufacturer": "nvidia",
            "architecture": "sm_90a",
        }
        start_res = await backend.start_probe(spec)
        assert start_res["status"] == "running"
        assert exec0.collective_calls[0]["unique_reply_rank"] == 0

        # Run 4 model steps on both TP workers: only rank 0 profiles (3 steps); rank 1 stays untouched!
        for i in range(4):
            worker0.execute_model(batch=i)
            worker1.execute_model(batch=i)

        assert worker0.profiler.entered is True
        assert worker0.profiler.exited is True
        assert worker0.profiler.steps == 3
        assert worker0.exec_calls == 4
        assert worker1.profiler.entered is False
        assert worker1.profiler.steps == 0

        col_res = await backend.collect_probe(spec)
        assert col_res["status"] == "completed"
        raw_probe = col_res["raw_probe"]
        assert raw_probe["steps_captured"] == 3
        names = {e["name"] for e in raw_probe["raw_events"]}
        assert "vllm::rms_norm" in names
        assert "vllm::rotary_embedding" in names

    run_sync(_run())


def test_vllm_tp1_inprocess_and_unsupported_engine_version(tmp_path: Path) -> None:
    from gpustack_engine_sentinel.protocol import SentinelError

    attach_engine_core_utility(_FakeVLLMEngineCore)

    # 1. TP=1 in-process direct worker (no collective_rpc).
    worker0 = _FakeGPUWorker(
        [
            {
                "name": "vllm::rms_norm",
                "dur": 80.0,
                "input_dims": [[32, 2048], [2048]],
                "input_dtypes": ["float16", "float16"],
            }
        ]
    )
    tp1_executor = SimpleNamespace(driver_worker=worker0)
    core_tp1 = _FakeVLLMEngineCore(0, model_executor=tp1_executor, tp_size=1, dp_size=1)
    ec_tp1 = SimpleNamespace(engine_core=_FakeMPClient([core_tp1]), errored=False)

    backend_tp1 = VLLMSentinelBackend()
    backend_tp1.bind(ec_tp1, SimpleNamespace(), SimpleNamespace())

    async def _run_tp1() -> None:
        out_dir = tmp_path / "tp1"
        out_dir.mkdir(parents=True, exist_ok=True)
        spec = {
            "probe_id": "tp1-probe",
            "steps": 3,
            "output_dir": str(out_dir),
            "staging_dir": str(out_dir),
            "engine_version": "0.8.5",
            "manufacturer": "nvidia",
            "architecture": "sm_90a",
        }
        start_res = await backend_tp1.start_probe(spec)
        assert start_res["status"] == "running"
        for _ in range(3):
            worker0.execute_model()
        col_res = await backend_tp1.collect_probe(spec)
        assert col_res["status"] == "completed"
        assert len(col_res["raw_probe"]["raw_events"]) == 1
        assert col_res["raw_probe"]["raw_events"][0]["name"] == "vllm::rms_norm"

    run_sync(_run_tp1())

    # 2. Missing model_executor / collective_rpc -> HTTP 422 unsupported_engine_version.
    core_old = _FakeVLLMEngineCore(0, model_executor=None, tp_size=2, dp_size=1)
    ec_old = SimpleNamespace(engine_core=_FakeMPClient([core_old]), errored=False)
    backend_old = VLLMSentinelBackend()
    backend_old.bind(ec_old, SimpleNamespace(), SimpleNamespace())
    out_old = tmp_path / "old"
    out_old.mkdir(parents=True, exist_ok=True)

    with pytest.raises(SentinelError) as exc_422:
        run_sync(
            backend_old.start_probe(
                {
                    "probe_id": "old-probe",
                    "steps": 4,
                    "output_dir": str(out_old),
                    "staging_dir": str(out_old),
                }
            )
        )
    assert exc_422.value.status_code == 422
    assert exc_422.value.error_code == "unsupported_engine_version"


def test_sglang_inprocess_probe_record_shapes_and_all_rank_cleanup(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.delenv("SGLANG_ADMIN_API_KEY", raising=False)
    monkeypatch.setenv(ENV_PROBE_SHM_DIR, str(tmp_path / "sglang_shm"))

    class _FakeSGLangTokenizerManager:
        def __init__(self) -> None:
            self.is_pause = False
            self.gracefully_exit = False
            self.server_status = "Up"
            self.is_profiling = False
            self.start_calls: list[dict[str, Any]] = []
            self.stop_calls = 0

        async def start_profile(
            self,
            output_dir: str | None = None,
            num_steps: int | None = None,
            activities: list[str] | None = None,
            record_shapes: bool = False,
        ) -> str:
            self.start_calls.append(
                {
                    "output_dir": output_dir,
                    "num_steps": num_steps,
                    "activities": activities,
                    "record_shapes": record_shapes,
                }
            )
            out = Path(str(output_dir))
            # Simulate multi-rank TP trace export (TP-0, TP-1, TP-2) with sensitive prompt noise.
            rank0_trace = {
                "traceEvents": [
                    {
                        "name": "sglang::fused_add_rms_norm",
                        "dur": 150.0,
                        "args": {
                            "Input Dims": [[64, 4096], [4096]],
                            "Input type": ["bfloat16", "bfloat16"],
                            "prompt": "DO_NOT_LEAK_THIS_PROMPT",
                        },
                    },
                    {
                        "name": "deep_gemm_fp8_gemm",
                        "dur": 800.0,
                        "args": {"Input Dims": [[64, 4096], [4096, 4096]]},
                    },
                    {
                        "name": "ncclAllReduce",
                        "dur": 200.0,
                        "args": {"Input Dims": [[64, 4096]]},
                    },
                ]
            }
            with gzip.open(
                out / "sglang-TP-0-step4.trace.json.gz", "wt", encoding="utf-8"
            ) as fh:
                json.dump(rank0_trace, fh)
            # TP-1 and TP-2 also write trace files that MUST be deleted in finally!
            (out / "sglang-TP-1-step4.trace.json.gz").write_bytes(b"rank1-trace-data")
            (out / "sglang-TP-2-step4.trace.json.gz").write_bytes(b"rank2-trace-data")
            return "started"

        async def stop_profile(self) -> None:
            self.stop_calls += 1
            self.is_profiling = False

    tm = _FakeSGLangTokenizerManager()
    http_mod = SimpleNamespace(
        get_global_state=lambda: SimpleNamespace(tokenizer_manager=tm)
    )
    backend = SGLangSentinelBackend(http_mod)
    latch = BootLatch(require_ack=False)
    app = FakeFastAPIApp()
    plane = SentinelControlPlane(
        backend=backend,
        latch=latch,
        probe_manager=ProbeManager(
            backend=backend,
            latch=latch,
            staging_root=tmp_path / "sglang_shm",
            cooldown_seconds=0.0,
            sweep_on_init=False,
        ),
    )
    ensure_outermost_sentinel_middleware(app, control_plane=plane)

    async def _run_sglang() -> None:
        probe_dir = tmp_path / "sglang_shm" / "sgl-p1"
        probe_dir.mkdir(parents=True, exist_ok=True)
        spec = {
            "probe_id": "sgl-p1",
            "steps": 4,
            "output_dir": str(probe_dir),
            "staging_dir": str(probe_dir),
            "engine_version": "0.4.6+cu124",
            "manufacturer": "nvidia",
            "architecture": "sm_90a",
        }
        start_res = await backend.start_probe(spec)
        assert start_res["status"] == "running"
        assert tm.start_calls[0]["num_steps"] == 4
        assert tm.start_calls[0]["activities"] == ["CPU", "GPU"]
        assert tm.start_calls[0]["record_shapes"] is True

        col_res = await backend.collect_probe(spec)
        assert col_res["status"] == "completed"
        raw_probe = col_res["raw_probe"]
        assert raw_probe["steps_captured"] == 4
        names = {e["name"] for e in raw_probe["raw_events"]}
        assert "sglang::fused_add_rms_norm" in names
        assert "DO_NOT_LEAK_THIS_PROMPT" not in json.dumps(raw_probe)

    run_sync(_run_sglang())

    # Also verify upstream SGLang ProfileReq-object signature: start_profile(self, req=None).
    class _UpstreamReqTM:
        def __init__(self) -> None:
            self.is_pause = False
            self.is_profiling = False
            self.received_reqs: list[Any] = []

        async def start_profile(self, req: Any = None) -> str:
            self.received_reqs.append(req)
            out = Path(str(req.output_dir))
            (out / "sglang-TP-0.trace.json").write_text(
                json.dumps(
                    {
                        "traceEvents": [
                            {
                                "name": "sglang::fused_add_rms_norm",
                                "dur": 75.0,
                                "args": {
                                    "Input Dims": [[32, 4096], [4096]],
                                    "Input type": ["bfloat16", "bfloat16"],
                                },
                            }
                        ]
                    }
                ),
                encoding="utf-8",
            )
            return "ok"

    req_tm = _UpstreamReqTM()
    req_backend = SGLangSentinelBackend(
        SimpleNamespace(
            get_global_state=lambda: SimpleNamespace(tokenizer_manager=req_tm)
        )
    )

    async def _run_sglang_req() -> None:
        out_req = tmp_path / "sglang_req_shm" / "req-1"
        out_req.mkdir(parents=True, exist_ok=True)
        spec = {
            "probe_id": "req-1",
            "steps": 3,
            "output_dir": str(out_req),
            "staging_dir": str(out_req),
            "engine_version": "0.4.6",
            "manufacturer": "nvidia",
            "architecture": "sm_90a",
        }
        start_res = await req_backend.start_probe(spec)
        assert start_res["status"] == "running"
        assert len(req_tm.received_reqs) == 1
        assert req_tm.received_reqs[0].num_steps == 3
        assert req_tm.received_reqs[0].activities == ["CPU", "GPU"]
        assert req_tm.received_reqs[0].record_shapes is True
        col_res = await req_backend.collect_probe(spec)
        assert col_res["status"] == "completed"
        assert (
            col_res["raw_probe"]["raw_events"][0]["name"]
            == "sglang::fused_add_rms_norm"
        )

    run_sync(_run_sglang_req())

    # TokenizerManager without start_profile returns 422 unsupported_engine_version.
    from gpustack_engine_sentinel.protocol import SentinelError

    no_prof_mod = SimpleNamespace(
        get_global_state=lambda: SimpleNamespace(
            tokenizer_manager=SimpleNamespace(is_pause=False)
        )
    )
    backend_no_prof = SGLangSentinelBackend(no_prof_mod)
    out_np = tmp_path / "sglang_noprof"
    out_np.mkdir(parents=True, exist_ok=True)
    with pytest.raises(SentinelError) as exc_np:
        run_sync(
            backend_no_prof.start_probe(
                {
                    "probe_id": "np-1",
                    "steps": 4,
                    "output_dir": str(out_np),
                    "staging_dir": str(out_np),
                }
            )
        )
    assert exc_np.value.status_code == 422
    assert exc_np.value.error_code == "unsupported_engine_version"


def _write_sample_kernel_bundle(
    root: Path,
    *,
    engine: str = "vLLM",
    engine_version: str = "0.8.5",
    manufacturer: str = "nvidia",
    architecture: str = "sm_90a",
    include_mismatch: bool = True,
) -> tuple[str, str]:
    root.mkdir(parents=True, exist_ok=True)
    kernel_dir = root / "kernels" / "rmsnorm_v1"
    kernel_dir.mkdir(parents=True, exist_ok=True)
    (kernel_dir / "kernel.py").write_text(
        "def run(x):\n    return x * 2\n",
        encoding="utf-8",
    )
    (root / "solutions").mkdir(exist_ok=True)
    (root / "solutions" / "rmsnorm_v1.json").write_text(
        json.dumps({"name": "rmsnorm_v1"}), encoding="utf-8"
    )
    (root / "traces").mkdir(exist_ok=True)
    (root / "traces" / "rmsnorm_v1.json").write_text(
        json.dumps({"evaluation": {"status": "PASSED"}}), encoding="utf-8"
    )

    good_key = format_local_kernel_key(
        engine=engine,
        engine_version=engine_version,
        manufacturer=manufacturer,
        arch=architecture,
        op_family="rmsnorm",
        const_axes={"hidden_size": 4096},
        input_dtypes=["bfloat16"],
        output_dtypes=["bfloat16"],
    )
    entries: list[dict[str, Any]] = [
        {
            "localKernelKey": good_key,
            "definition": "rmsnorm_4096",
            "solutionPath": "solutions/rmsnorm_v1.json",
            "libraryPath": "kernels/rmsnorm_v1/kernel.py",
            "entrypoint": "run",
            "tracePath": "traces/rmsnorm_v1.json",
            "speedupRatio": 1.25,
        }
    ]
    if include_mismatch:
        other_arch_key = format_local_kernel_key(
            engine=engine,
            engine_version=engine_version,
            manufacturer=manufacturer,
            arch="sm_80",
            op_family="layernorm",
            const_axes={"hidden_size": 4096},
            input_dtypes=["bfloat16"],
            output_dtypes=["bfloat16"],
        )
        entries.append(
            {
                "localKernelKey": other_arch_key,
                "definition": "layernorm_4096",
                "solutionPath": "solutions/rmsnorm_v1.json",
                "libraryPath": "kernels/rmsnorm_v1/kernel.py",
                "entrypoint": "run",
            }
        )
    manifest = {
        "schemaVersion": DISPATCH_MANIFEST_SCHEMA_VERSION,
        "compatibility": {
            "engine": engine,
            "engineVersion": engine_version,
            "manufacturer": manufacturer,
            "architecture": architecture,
        },
        "entries": entries,
    }
    raw = json.dumps(manifest, sort_keys=True, separators=(",", ":")).encode("utf-8")
    (root / "dispatch-manifest.json").write_bytes(raw)
    import hashlib

    digest = f"sha256:{hashlib.sha256(raw).hexdigest()}"
    return good_key, digest


def test_kernel_loader_validates_skips_mismatches_and_reports_additively(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    reset_process_kernel_registry()
    bundle_dir = tmp_path / "kernels"
    good_key, expected_digest = _write_sample_kernel_bundle(bundle_dir)

    # 1. Valid bundle loads matching key and skips mismatched sm_80 key cleanly.
    status = load_kernel_dispatch_manifest(
        bundle_dir,
        engine="vLLM",
        engine_version="0.8.5+cu128",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert status.configured is True
    assert status.kernel_load_error is None
    assert status.dispatch_manifest_digest == expected_digest
    assert status.loaded_kernel_keys == [good_key]
    assert len(status.skipped_kernel_keys) == 1
    assert status.overrides[good_key].load_callable()(21) == 42

    # 2. Manifest-level arch mismatch returns unsupported_kernel_artifact cleanly.
    bad_arch = load_kernel_dispatch_manifest(
        bundle_dir,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="amd",
        architecture="gfx942",
    )
    assert bad_arch.kernel_load_error == UNSUPPORTED_KERNEL_ARTIFACT_ERROR
    assert bad_arch.loaded_kernel_keys == []

    # 3. Wrong schemaVersion or missing manifest returns unsupported_kernel_artifact.
    broken_dir = tmp_path / "broken_kernels"
    broken_dir.mkdir()
    (broken_dir / "dispatch-manifest.json").write_text(
        json.dumps({"schemaVersion": "wrong/v99", "compatibility": {}, "entries": []}),
        encoding="utf-8",
    )
    broken = load_kernel_dispatch_manifest(broken_dir, engine="vLLM")
    assert broken.kernel_load_error == UNSUPPORTED_KERNEL_ARTIFACT_ERROR

    # 4. Wire reporting on /gpustack/v1/runtime_config and /gpustack/v1/ready when GPUSTACK_KERNEL_ARTIFACT_DIR is set.
    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(bundle_dir))
    monkeypatch.setenv("GPUSTACK_ENGINE_VERSION", "0.8.5")
    monkeypatch.setenv("GPUSTACK_HARDWARE_MANUFACTURER", "nvidia")
    monkeypatch.setenv("GPUSTACK_HARDWARE_ARCHITECTURE", "sm_90a")
    reset_process_kernel_registry()

    attach_engine_core_utility(_FakeVLLMEngineCore)
    core0 = _FakeVLLMEngineCore(0, model_executor=None, tp_size=1, dp_size=1)
    ec = SimpleNamespace(engine_core=_FakeMPClient([core0]), errored=False)
    backend = VLLMSentinelBackend()
    backend.bind(ec, SimpleNamespace(), SimpleNamespace())
    latch = BootLatch(require_ack=False)
    app = FakeFastAPIApp()
    plane = SentinelControlPlane(
        backend=backend,
        latch=latch,
        probe_manager=ProbeManager(
            backend=backend,
            latch=latch,
            staging_root=tmp_path / "p",
            sweep_on_init=False,
        ),
    )
    ensure_outermost_sentinel_middleware(app, control_plane=plane)

    r_rc = run_sync(send_asgi_request(app, "GET", "/gpustack/v1/runtime_config"))
    assert r_rc.status_code == 200
    rc_body = r_rc.json()
    assert rc_body["loaded_kernel_keys"] == [good_key]
    assert rc_body["dispatch_manifest_digest"] == expected_digest
    assert rc_body["ranks"][0]["loaded_kernel_keys"] == [good_key]
    assert rc_body["ranks"][0]["dispatch_manifest_digest"] == expected_digest

    r_ready = run_sync(send_asgi_request(app, "GET", "/gpustack/v1/ready"))
    assert r_ready.status_code == 200
    ready_body = r_ready.json()
    assert ready_body["ready"] is True
    assert ready_body["loaded_kernel_keys"] == [good_key]
    assert ready_body["dispatch_manifest_digest"] == expected_digest

    # 5. Aggregate kernel reports intersects keys across ranks and detects digest drift.
    agg = aggregate_kernel_reports(
        [
            {
                "loaded_kernel_keys": ["k1", "k2"],
                "dispatch_manifest_digest": "sha256:a",
            },
            {
                "loaded_kernel_keys": ["k2", "k3"],
                "dispatch_manifest_digest": "sha256:b",
            },
        ]
    )
    assert agg["loaded_kernel_keys"] == ["k2"]
    assert agg["kernel_load_error"] == UNSUPPORTED_KERNEL_ARTIFACT_ERROR

    reset_process_kernel_registry()


def test_sglang_internal_state_reports_loaded_kernels(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    bundle_dir = tmp_path / "sglang_kernels"
    good_key, expected_digest = _write_sample_kernel_bundle(
        bundle_dir, engine="SGLang", engine_version="0.4.6", include_mismatch=False
    )
    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(bundle_dir))
    monkeypatch.setenv("GPUSTACK_ENGINE_VERSION", "0.4.6")
    monkeypatch.setenv("GPUSTACK_HARDWARE_MANUFACTURER", "nvidia")
    monkeypatch.setenv("GPUSTACK_HARDWARE_ARCHITECTURE", "sm_90a")
    reset_process_kernel_registry()

    class _UpdateHandler:
        def __init__(self, validate: Any, apply: Any) -> None:
            self.validate = validate
            self.apply = apply

    class _Ctrl:
        def __init__(self, scheduler: Any) -> None:
            self.scheduler = scheduler

        def get_internal_state(self, recv_req: Any) -> Any:
            del recv_req
            return SimpleNamespace(internal_state={})

        def _update_handlers(self) -> dict[str, Any]:
            return {}

    fake_mod = SimpleNamespace(
        SchedulerInternalStateController=_Ctrl,
        _UpdateHandler=_UpdateHandler,
        UpdateRejected=ValueError,
    )
    patch_sglang_internal_state_module(fake_mod)

    sched = SimpleNamespace(
        dp_rank=0,
        max_running_requests=32,
        chunked_prefill_size=2048,
        prefill_decode_interval=0,
        _prefill_decode_interval_remaining=0,
        pause_state=SimpleNamespace(paused=False),
        get_num_allocatable_reqs=lambda running_bs, beam_width=None: 32 - running_bs,
    )
    ctrl = _Ctrl(sched)
    out = ctrl.get_internal_state(object())
    sentinel_state = out.internal_state["gpustack_engine_sentinel"]
    assert sentinel_state["loaded_kernel_keys"] == [good_key]
    assert sentinel_state["dispatch_manifest_digest"] == expected_digest
    reset_process_kernel_registry()


def test_vllm_abort_restores_execute_model_and_sglang_shm_exceeded_purges_all_ranks(
    tmp_path: Path,
) -> None:
    attach_engine_core_utility(_FakeVLLMEngineCore)
    worker0 = _FakeGPUWorker([])
    orig_exec = worker0.execute_model
    exec0 = _FakeModelExecutor(worker0)
    core0 = _FakeVLLMEngineCore(0, model_executor=exec0, tp_size=2, dp_size=1)
    ec = SimpleNamespace(engine_core=_FakeMPClient([core0]), errored=False)
    backend = VLLMSentinelBackend()
    backend.bind(ec, SimpleNamespace(), SimpleNamespace())
    latch = BootLatch(require_ack=False)
    app = FakeFastAPIApp()
    plane = SentinelControlPlane(
        backend=backend,
        latch=latch,
        probe_manager=ProbeManager(
            backend=backend,
            latch=latch,
            staging_root=tmp_path / "vllm_abort",
            cooldown_seconds=0.0,
            sweep_on_init=False,
        ),
    )
    ensure_outermost_sentinel_middleware(app, control_plane=plane)

    async def _run_abort() -> None:
        out_ab = tmp_path / "vllm_abort" / "ab-1"
        out_ab.mkdir(parents=True, exist_ok=True)
        spec = {
            "probe_id": "ab-1",
            "steps": 5,
            "output_dir": str(out_ab),
            "staging_dir": str(out_ab),
        }
        start_res = await backend.start_probe(spec)
        assert start_res["status"] == "running"
        worker0.execute_model()  # 1 step only, still running.
        assert worker0.execute_model is not orig_exec

        await backend.abort_probe(spec)
        assert worker0.execute_model == orig_exec

    run_sync(_run_abort())

    # SGLang abort_probe stops profiling cleanly.
    class _OverflowTM:
        def __init__(self) -> None:
            self.is_pause = False
            self.is_profiling = True
            self.stopped = False

        async def start_profile(self, output_dir: str, **kwargs: Any) -> None:
            del kwargs
            out = Path(output_dir)
            (out / "sglang-TP-0.trace.json").write_bytes(b"a" * 512)
            (out / "sglang-TP-1.trace.json").write_bytes(b"b" * 512)

        async def stop_profile(self) -> None:
            self.stopped = True
            self.is_profiling = False

    tm = _OverflowTM()
    sgl_backend = SGLangSentinelBackend(
        SimpleNamespace(get_global_state=lambda: SimpleNamespace(tokenizer_manager=tm))
    )

    async def _run_sgl_cap() -> None:
        out_cap = tmp_path / "sgl_cap" / "cap-1"
        out_cap.mkdir(parents=True, exist_ok=True)
        await sgl_backend.start_probe(
            {
                "probe_id": "cap-1",
                "steps": 3,
                "output_dir": str(out_cap),
                "staging_dir": str(out_cap),
            }
        )
        await sgl_backend.abort_probe({"probe_id": "cap-1"})
        assert tm.stopped is True

    run_sync(_run_sgl_cap())


def test_kernel_loader_rejects_symlinks_missing_manifest_and_tracks_registry(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    from gpustack_engine_sentinel.kernel_loader import (
        ensure_process_kernels_loaded,
        get_process_kernel_registry,
    )

    reset_process_kernel_registry()
    # Unconfigured dir -> dormant.
    assert load_kernel_dispatch_manifest(None).configured is False
    # Missing directory -> unsupported_kernel_artifact.
    assert (
        load_kernel_dispatch_manifest(tmp_path / "does_not_exist").kernel_load_error
        == UNSUPPORTED_KERNEL_ARTIFACT_ERROR
    )

    # Symlinked libraryPath is skipped cleanly while valid manifest stays intact.
    sym_dir = tmp_path / "sym_bundle"
    good_key, _ = _write_sample_kernel_bundle(sym_dir, include_mismatch=False)
    outside = tmp_path / "evil.py"
    outside.write_text("def run(x): return x\n", encoding="utf-8")
    lib = sym_dir / "kernels" / "rmsnorm_v1" / "kernel.py"
    lib.unlink()
    os.symlink(outside, lib)
    sym_status = load_kernel_dispatch_manifest(sym_dir, engine="vLLM")
    assert sym_status.loaded_kernel_keys == []
    assert good_key in sym_status.skipped_kernel_keys

    # Registry helper APIs.
    ok_dir = tmp_path / "ok_bundle"
    ok_key, _ = _write_sample_kernel_bundle(ok_dir, include_mismatch=False)
    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(ok_dir))
    monkeypatch.setenv("GPUSTACK_ENGINE_VERSION", "0.8.5")
    monkeypatch.setenv("GPUSTACK_HARDWARE_MANUFACTURER", "nvidia")
    monkeypatch.setenv("GPUSTACK_HARDWARE_ARCHITECTURE", "sm_90a")
    loaded = ensure_process_kernels_loaded(engine="vLLM", force=True)
    assert loaded.loaded_kernel_keys == [ok_key]
    reg = get_process_kernel_registry()
    assert reg.get_override_for_family("rmsnorm") is not None
    assert reg.get_override_for_family("nonexistent") is None
    reg.mark_target_hooked("vllm.model_executor.custom_op")
    assert "vllm.model_executor.custom_op" in reg.registered_targets
    reset_process_kernel_registry()


@pytest.mark.parametrize(
    "manufacturer,want_arch,have_arch,expected",
    [
        ("nvidia", "sm_90", "sm_90a", True),
        ("nvidia", "sm_90a", "sm_90", True),
        ("nvidia", "sm_90a", "9.0", True),
        ("nvidia", "9.0", "sm_90a", True),
        ("nvidia", "compute_90a", "9.0", True),
        ("nvidia", "sm_90a", "sm_90f", False),
        ("nvidia", "sm_80", "sm_90", False),
        ("amd", "gfx942:sramecc+:xnack-", "gfx942", True),
        ("amd", "gfx942", "gfx942:sramecc+", True),
        ("amd", "gfx942", "gfx90a", False),
    ],
)
def test_kernel_loader_arch_compatible_parity_with_go_kernelkey(
    tmp_path: Path,
    manufacturer: str,
    want_arch: str,
    have_arch: str,
    expected: bool,
) -> None:
    from gpustack_engine_sentinel.kernel_loader import arch_compatible

    assert arch_compatible(manufacturer, want_arch, have_arch) is expected

    bundle_dir = tmp_path / f"bundle_{manufacturer}_{want_arch.replace(':', '_')}"
    good_key, _ = _write_sample_kernel_bundle(
        bundle_dir,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer=manufacturer,
        architecture=want_arch,
        include_mismatch=False,
    )
    status = load_kernel_dispatch_manifest(
        bundle_dir,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer=manufacturer,
        architecture=have_arch,
    )
    if expected:
        assert status.kernel_load_error is None
        assert status.loaded_kernel_keys == [good_key]
    else:
        assert status.kernel_load_error == UNSUPPORTED_KERNEL_ARTIFACT_ERROR
        assert status.loaded_kernel_keys == []


def test_profiler_events_no_double_count_when_key_averages_and_trace_file_both_exist(
    tmp_path: Path,
) -> None:
    from gpustack_engine_sentinel.vllm.utility import _extract_profiler_events

    trace_dir = tmp_path / "prof_out"
    trace_dir.mkdir()
    (trace_dir / "rank-0.trace.json").write_text(
        json.dumps(
            {
                "traceEvents": [
                    {
                        "name": "vllm::rms_norm",
                        "dur": 100.0,
                        "args": {"Input Dims": [[16, 4096], [4096]]},
                    }
                ]
            }
        ),
        encoding="utf-8",
    )

    prof_with_events = _FakeTorchProfiler(
        [
            SimpleNamespace(
                key="vllm::rms_norm",
                self_device_time_total=100.0,
                input_shapes=[[16, 4096], [4096]],
                input_dtypes=["bfloat16", "bfloat16"],
                count=2,
            )
        ]
    )
    extracted = _extract_profiler_events(prof_with_events, trace_dir)
    assert len(extracted) == 1
    assert extracted[0]["dur"] == 100.0
    assert extracted[0]["count"] == 2

    # Fallback to trace file still works when profiler key_averages() is empty.
    prof_empty = _FakeTorchProfiler([])
    fallback = _extract_profiler_events(prof_empty, trace_dir)
    assert len(fallback) == 1
    assert fallback[0]["name"] == "vllm::rms_norm"


def test_vllm_tp_multirank_surfaces_nonzero_worker_kernel_load_error_on_ready_and_runtime_config(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    from gpustack_engine_sentinel.kernel_loader import KernelDispatchRegistry

    monkeypatch.delenv(ENV_KERNEL_ARTIFACT_DIR, raising=False)
    reset_process_kernel_registry()

    bundle_dir = tmp_path / "tp_bundle"
    good_key, expected_digest = _write_sample_kernel_bundle(
        bundle_dir, include_mismatch=False
    )

    # Simulate TP=2 where rank 0 loaded cleanly and rank 1 hit a runtime kernel_load_error.
    reg_rank0 = KernelDispatchRegistry()
    reg_rank0._status = load_kernel_dispatch_manifest(
        bundle_dir,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    reg_rank1 = KernelDispatchRegistry()
    reg_rank1._status = load_kernel_dispatch_manifest(
        bundle_dir,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    reg_rank1.record_runtime_error(good_key)

    worker0 = _FakeGPUWorker([], rank=0)
    worker0._gpustack_kernel_registry = reg_rank0  # type: ignore[attr-defined]
    worker1 = _FakeGPUWorker([], rank=1)
    worker1._gpustack_kernel_registry = reg_rank1  # type: ignore[attr-defined]

    exec_tp2 = _FakeModelExecutor(worker0, worker1)
    attach_engine_core_utility(_FakeVLLMEngineCore)
    core0 = _FakeVLLMEngineCore(0, model_executor=exec_tp2, tp_size=2, dp_size=1)
    ec = SimpleNamespace(engine_core=_FakeMPClient([core0]), errored=False)

    backend = VLLMSentinelBackend()
    backend.bind(ec, SimpleNamespace(), SimpleNamespace())
    latch = BootLatch(require_ack=False)
    app = FakeFastAPIApp()
    plane = SentinelControlPlane(
        backend=backend,
        latch=latch,
        probe_manager=ProbeManager(
            backend=backend,
            latch=latch,
            staging_root=tmp_path / "p_tp2",
            sweep_on_init=False,
        ),
    )
    ensure_outermost_sentinel_middleware(app, control_plane=plane)

    # Poll /gpustack/v1/ready FIRST (before /runtime_config): rank 1 error must already surface!
    r_ready = run_sync(send_asgi_request(app, "GET", "/gpustack/v1/ready"))
    assert r_ready.status_code == 503
    ready_body = r_ready.json()
    assert ready_body["ready"] is False
    assert ready_body["kernel_load_error"] == UNSUPPORTED_KERNEL_ARTIFACT_ERROR
    assert ready_body["dispatch_manifest_digest"] == expected_digest
    assert any(
        c["fn"] == "vllm_worker_kernel_report" and c["unique_reply_rank"] is None
        for c in exec_tp2.collective_calls
    )

    # Poll /gpustack/v1/runtime_config: rank 1 error surfaces on rank receipt and top-level summary.
    r_rc = run_sync(send_asgi_request(app, "GET", "/gpustack/v1/runtime_config"))
    assert r_rc.status_code == 200
    rc_body = r_rc.json()
    assert rc_body["ready"] is False
    assert rc_body["kernel_load_error"] == UNSUPPORTED_KERNEL_ARTIFACT_ERROR
    assert rc_body["ranks"][0]["kernel_load_error"] == UNSUPPORTED_KERNEL_ARTIFACT_ERROR


def test_sglang_ready_queries_scheduler_subprocesses_for_kernel_load_error(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    from gpustack_engine_sentinel.sglang.hooks import STATE_NAMESPACE_KEY

    bundle_dir = tmp_path / "sglang_ready_bundle"
    good_key, expected_digest = _write_sample_kernel_bundle(
        bundle_dir,
        engine="SGLang",
        engine_version="0.4.6",
        include_mismatch=False,
    )

    # Parent HTTP process sees a structurally valid manifest on disk with kernel_load_error=None.
    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(bundle_dir))
    monkeypatch.setenv("GPUSTACK_ENGINE_VERSION", "0.4.6")
    monkeypatch.setenv("GPUSTACK_HARDWARE_MANUFACTURER", "nvidia")
    monkeypatch.setenv("GPUSTACK_HARDWARE_ARCHITECTURE", "sm_90a")
    reset_process_kernel_registry()

    class _FakeSchedulerTM:
        def __init__(self, *, rank1_error: str | None, fail_rpc: bool = False) -> None:
            self.is_pause = False
            self.gracefully_exit = False
            self.server_status = "Up"
            self.rank1_error = rank1_error
            self.fail_rpc = fail_rpc
            self.internal_state_calls = 0

        def is_ready(self) -> bool:
            return True

        async def get_internal_state(self) -> list[dict[str, Any]]:
            self.internal_state_calls += 1
            if self.fail_rpc:
                raise RuntimeError("scheduler internal state temporarily unavailable")
            rank0_state: dict[str, Any] = {
                "rank_id": 0,
                "boot_id": "sgl-boot-0",
                "membership_epoch": 1,
                "applied_digest": "",
                "supported_fields": [],
                "unsupported_fields": [],
                "values": {},
                "loaded_kernel_keys": [good_key],
                "dispatch_manifest_digest": expected_digest,
            }
            rank1_state: dict[str, Any] = {
                "rank_id": 1,
                "boot_id": "sgl-boot-1",
                "membership_epoch": 1,
                "applied_digest": "",
                "supported_fields": [],
                "unsupported_fields": [],
                "values": {},
                "loaded_kernel_keys": [good_key],
                "dispatch_manifest_digest": expected_digest,
            }
            if self.rank1_error:
                rank1_state["kernel_load_error"] = self.rank1_error
            return [
                {STATE_NAMESPACE_KEY: rank0_state},
                {STATE_NAMESPACE_KEY: rank1_state},
            ]

    try:
        tm_err = _FakeSchedulerTM(rank1_error=UNSUPPORTED_KERNEL_ARTIFACT_ERROR)
        backend_err = SGLangSentinelBackend(
            SimpleNamespace(
                get_global_state=lambda: SimpleNamespace(tokenizer_manager=tm_err)
            )
        )
        latch_err = BootLatch(require_ack=False)
        app_err = FakeFastAPIApp()
        plane_err = SentinelControlPlane(
            backend=backend_err,
            latch=latch_err,
            probe_manager=ProbeManager(
                backend=backend_err,
                latch=latch_err,
                staging_root=tmp_path / "p_sgl_err",
                sweep_on_init=False,
            ),
        )
        ensure_outermost_sentinel_middleware(app_err, control_plane=plane_err)

        # Poll /gpustack/v1/ready directly without calling /gpustack/v1/runtime_config first.
        r_ready = run_sync(send_asgi_request(app_err, "GET", "/gpustack/v1/ready"))
        assert r_ready.status_code == 503
        ready_body = r_ready.json()
        assert ready_body["ready"] is False
        assert ready_body["reason"] == UNSUPPORTED_KERNEL_ARTIFACT_ERROR
        assert ready_body["kernel_load_error"] == UNSUPPORTED_KERNEL_ARTIFACT_ERROR
        assert ready_body["dispatch_manifest_digest"] == expected_digest
        assert tm_err.internal_state_calls >= 1

        # Transient get_internal_state failure falls back cleanly to local report without crashing /ready.
        tm_transient = _FakeSchedulerTM(rank1_error=None, fail_rpc=True)
        backend_ok = SGLangSentinelBackend(
            SimpleNamespace(
                get_global_state=lambda: SimpleNamespace(tokenizer_manager=tm_transient)
            )
        )
        latch_ok = BootLatch(require_ack=False)
        app_ok = FakeFastAPIApp()
        plane_ok = SentinelControlPlane(
            backend=backend_ok,
            latch=latch_ok,
            probe_manager=ProbeManager(
                backend=backend_ok,
                latch=latch_ok,
                staging_root=tmp_path / "p_sgl_ok",
                sweep_on_init=False,
            ),
        )
        ensure_outermost_sentinel_middleware(app_ok, control_plane=plane_ok)
        r_fallback = run_sync(send_asgi_request(app_ok, "GET", "/gpustack/v1/ready"))
        assert r_fallback.status_code == 200
        assert r_fallback.json()["ready"] is True
    finally:
        reset_process_kernel_registry()


def test_kernel_loader_major_minor_version_sharing_and_minor_or_prerelease_skip(
    tmp_path: Path,
) -> None:
    reset_process_kernel_registry()

    # 1. Bundle built for 0.8.5 (canonical 0.8) loads cleanly across 0.8.x patch/post releases.
    bundle_08 = tmp_path / "bundle_08"
    key_08, digest_08 = _write_sample_kernel_bundle(
        bundle_08,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
        include_mismatch=False,
    )
    assert key_08.startswith("vllm/0.8/nvidia/sm_90a/rmsnorm/")

    for compat_runtime_ver in (
        "0.8.6",
        "0.8",
        "v0.8.6+cu128",
        "0.8.6.post1",
        "0.8.5-12-g1a2b3c4",
    ):
        st_ok = load_kernel_dispatch_manifest(
            bundle_08,
            engine="vLLM",
            engine_version=compat_runtime_ver,
            manufacturer="nvidia",
            architecture="sm_90a",
        )
        assert st_ok.kernel_load_error is None, compat_runtime_ver
        assert st_ok.dispatch_manifest_digest == digest_08
        assert st_ok.loaded_kernel_keys == [key_08]

    # 2. Manifest built for 0.8.5 is rejected cleanly on 0.9.0, 0.9.0rc1, or invalid version strings.
    for incompat_runtime_ver in ("0.9.0", "0.9.0rc1", "invalid-version"):
        st_rej = load_kernel_dispatch_manifest(
            bundle_08,
            engine="vLLM",
            engine_version=incompat_runtime_ver,
            manufacturer="nvidia",
            architecture="sm_90a",
        )
        assert st_rej.kernel_load_error == UNSUPPORTED_KERNEL_ARTIFACT_ERROR
        assert st_rej.loaded_kernel_keys == []

    # 3. Entry-level filtering skips a 0.8 entry on 0.9.0 and skips a 0.9 entry on 0.9.0rc1.
    entry_filter_dir = tmp_path / "entry_version_filter"
    key_09 = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.9.0",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="layernorm",
        const_axes={"hidden_size": 4096},
        input_dtypes=["bfloat16"],
        output_dtypes=["bfloat16"],
    )
    (entry_filter_dir / "kernels" / "k").mkdir(parents=True)
    (entry_filter_dir / "kernels" / "k" / "kernel.py").write_text(
        "def run(x):\n    return x\n",
        encoding="utf-8",
    )
    (entry_filter_dir / "dispatch-manifest.json").write_text(
        json.dumps(
            {
                "schemaVersion": DISPATCH_MANIFEST_SCHEMA_VERSION,
                "compatibility": {
                    "engine": "vLLM",
                    "manufacturer": "nvidia",
                    "architecture": "sm_90a",
                },
                "entries": [
                    {
                        "localKernelKey": key_08,
                        "definition": "rmsnorm_4096",
                        "libraryPath": "kernels/k/kernel.py",
                        "entrypoint": "run",
                    },
                    {
                        "localKernelKey": key_09,
                        "definition": "layernorm_4096",
                        "libraryPath": "kernels/k/kernel.py",
                        "entrypoint": "run",
                    },
                ],
            }
        ),
        encoding="utf-8",
    )

    on_086 = load_kernel_dispatch_manifest(
        entry_filter_dir,
        engine="vLLM",
        engine_version="0.8.6",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert on_086.kernel_load_error is None
    assert on_086.loaded_kernel_keys == [key_08]
    assert on_086.skipped_kernel_keys == [key_09]

    on_090 = load_kernel_dispatch_manifest(
        entry_filter_dir,
        engine="vLLM",
        engine_version="0.9.0",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert on_090.kernel_load_error is None
    assert on_090.loaded_kernel_keys == [key_09]
    assert on_090.skipped_kernel_keys == [key_08]

    on_090rc1 = load_kernel_dispatch_manifest(
        entry_filter_dir,
        engine="vLLM",
        engine_version="0.9.0rc1",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert on_090rc1.kernel_load_error is None
    assert on_090rc1.loaded_kernel_keys == []
    assert on_090rc1.skipped_kernel_keys == sorted([key_08, key_09])
    reset_process_kernel_registry()


def test_sglang_collect_probe_waits_for_partial_trace_flush(tmp_path: Path) -> None:
    import gzip

    trace_dir = tmp_path / "sglang_probe_flush"
    trace_dir.mkdir()

    class _NoIsProfilingTM:
        async def start_profile(self, **_kwargs: Any) -> None:
            return None

    backend = SGLangSentinelBackend(
        SimpleNamespace(
            get_global_state=lambda: SimpleNamespace(
                tokenizer_manager=_NoIsProfilingTM()
            )
        )
    )
    start_res = run_sync(
        backend.start_probe(
            {
                "probe_id": "p-flush",
                "output_dir": str(trace_dir),
                "steps": 4,
                "engine_version": "0.5.22",
                "manufacturer": "nvidia",
                "architecture": "sm_90",
            }
        )
    )
    assert start_res["status"] == "running"

    trace_path = trace_dir / "rank-TP-0.trace.json.gz"

    # 1. Newly opened 0-byte trace file stays running and does NOT purge output_dir.
    trace_path.write_bytes(b"")
    r0 = run_sync(backend.collect_probe({"probe_id": "p-flush"}))
    assert r0["status"] == "running"
    assert trace_path.exists()

    # 2. Truncated partial gzip payload stays running and does NOT purge output_dir.
    full_gz = gzip.compress(
        json.dumps(
            {
                "traceEvents": [
                    {
                        "name": "sglang::rms_norm",
                        "dur": 250.0,
                        "input_dims": [[4, 4096], [4096]],
                        "input_dtypes": ["bfloat16", "bfloat16"],
                    }
                ]
            }
        ).encode("utf-8")
    )
    trace_path.write_bytes(full_gz[: max(1, len(full_gz) // 2)])
    r1 = run_sync(backend.collect_probe({"probe_id": "p-flush"}))
    assert r1["status"] == "running"
    assert trace_path.exists()

    # 3. Once full gzip trace finishes flushing, collect_probe completes and purges output_dir.
    trace_path.write_bytes(full_gz)
    r2 = run_sync(backend.collect_probe({"probe_id": "p-flush"}))
    assert r2["status"] == "completed"
    assert len(r2["raw_probe"]["raw_events"]) == 1
    assert r2["raw_probe"]["raw_events"][0]["name"] == "sglang::rms_norm"
    assert not trace_dir.exists()


def test_probe_request_rejects_malformed_version_and_arch_and_worker_finalizer_guards_exceptions(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    import stat

    from gpustack_engine_sentinel.probe import compute_signature_hash16
    from gpustack_engine_sentinel.protocol import InvalidRequestError, ProbeRequest
    from gpustack_engine_sentinel.vllm.utility import vllm_worker_probe_start

    monkeypatch.setenv(ENV_PROBE_MIN_COOLDOWN_SECONDS, "0")

    for bad_body in (
        {"expected_boot_id": "boot-1", "engine_version": "abc!!"},
        {"expected_boot_id": "boot-1", "architecture": "sm 90 x"},
        {"expected_boot_id": "boot-1", "manufacturer": "nv/idia"},
    ):
        with pytest.raises(InvalidRequestError):
            ProbeRequest.from_dict(bad_body)

    # Staging directories are created with owner-only 0o700 permissions.
    stage_dir = tmp_path / "worker_stage_0700"
    worker = _FakeGPUWorker(
        [
            SimpleNamespace(
                key="vllm::rms_norm",
                self_device_time_total=120.0,
                input_shapes=[[8, 4096], [4096]],
                input_dtypes=["bfloat16", "bfloat16"],
                count=3,
            )
        ],
        rank=0,
    )
    res = vllm_worker_probe_start(
        worker,
        {
            "probe_id": "p-err-guard",
            "output_dir": str(stage_dir),
            "steps": 3,
            "engine_version": "abc!!",
            "manufacturer": "nvidia",
            "architecture": "sm_90a",
        },
    )
    assert res["ok"] is True
    assert stat.S_IMODE(stage_dir.stat().st_mode) == 0o700

    # Even if malformed engine_version reaches the worker session directly, execute_model
    # must NOT raise: probe finalization records status="failed" and restores execute_model.
    for i in range(3):
        worker.execute_model(batch=i)
    session = worker._gpustack_probe_session
    assert session.status == "failed"
    assert session.error_code == "probe_distill_failed"
    assert not stage_dir.exists()

    # Cross-language hash parity: c10:: dtype prefix, whole-number float 1.0 == 1, U+2028/U+2029,
    # and fail-closed rejection of non-finite float constants mirroring Go's encoding/json.
    h1 = compute_signature_hash16(
        {"hidden_size": 4096},
        ["torch.float16"],
        ["float16"],
        constants={"scale": 1.0, "sep": "a\u2028b\u2029c"},
    )
    h2 = compute_signature_hash16(
        {"hidden_size": 4096},
        ["c10::float16"],
        ["c10::float16"],
        constants={"scale": 1, "sep": "a\u2028b\u2029c"},
    )
    assert h1 == h2
    for bad_val in (float("nan"), float("inf"), float("-inf")):
        with pytest.raises(ValueError, match="finite"):
            compute_signature_hash16(
                {"hidden_size": 4096},
                ["float16"],
                ["float16"],
                constants={"scale": bad_val},
            )


def _make_v2_device_aot_bundle(
    root: Path,
    *,
    op_family: str = "rmsnorm",
    hidden_size: int = 64,
    source_dsl: str = "triton",
    architecture: str = "sm_90a",
    manufacturer: str = "nvidia",
    max_workspace_bytes: int = 4096,
    schema_version: str = "gpustack-forge-dispatch/v2",
    make_noexec: bool = False,
) -> tuple[str, Path, Path]:
    import hashlib
    import stat

    from gpustack_engine_sentinel.device_launcher import LAUNCH_TABLE_SCHEMA_VERSION
    from gpustack_engine_sentinel.probe import format_local_kernel_key

    (root / "kernels" / op_family).mkdir(parents=True, exist_ok=True)
    (root / "solutions").mkdir(parents=True, exist_ok=True)
    (root / "traces").mkdir(parents=True, exist_ok=True)

    ext = "hsaco" if architecture.startswith("gfx") else "cubin"
    bin_rel = f"kernels/{op_family}/kernel.{ext}"
    lt_rel = f"kernels/{op_family}/launch-table.json"
    sol_rel = f"solutions/{op_family}_v2.json"
    tr_rel = f"traces/{op_family}_v2.json"

    bin_path = root / bin_rel
    bin_bytes = b"\x7fELF" + b"\x02" * 60
    bin_path.write_bytes(bin_bytes)

    lt_obj = {
        "schemaVersion": LAUNCH_TABLE_SCHEMA_VERSION,
        "sourceDsl": source_dsl,
        "architecture": architecture,
        "minDriverVersion": "550.54",
        "toolkitVersion": "12.9",
        "maxWorkspaceBytes": max_workspace_bytes,
        "abiBinding": {
            "inputs": [
                {"name": "x", "role": "tensor", "dtype": "bf16", "minAlignBytes": 16},
                {
                    "name": "weight",
                    "role": "tensor",
                    "dtype": "bf16",
                    "minAlignBytes": 16,
                },
            ],
            "outputs": [
                {"name": "out", "role": "tensor", "dtype": "bf16", "minAlignBytes": 16}
            ],
            "scalars": [{"name": "eps", "kind": "f32"}],
        },
        "specializationPredicates": [
            {"kind": "ptr_align", "target": "input:0", "alignBytes": 16},
            {"kind": "dim_divisible", "target": "input:0", "dim": -1, "divisor": 8},
            {"kind": "stride_eq", "target": "input:0", "dim": -1, "value": 1},
        ],
        "tmaDescriptors": [],
        "buckets": [
            {
                "axis": "num_tokens",
                "minInclusive": 1,
                "maxInclusive": None,
                "kernelSymbol": f"{op_family}_kernel",
                "gridExpr": ["num_tokens", "1", "1"],
                "blockDims": [128, 1, 1],
                "clusterDims": [1, 1, 1],
                "dynamicSmemBytes": 0,
                "workspaceBytesExpr": str(max_workspace_bytes),
                "cooperativeGrid": False,
                "pdlEnabled": False,
                "kernelParams": [
                    {"offset": 0, "size": 8, "source": "input_ptr:0"},
                    {"offset": 8, "size": 8, "source": "input_ptr:1"},
                    {"offset": 16, "size": 8, "source": "output_ptr:0"},
                    {"offset": 24, "size": 4, "source": "scalar:eps"},
                    {"offset": 28, "size": 4, "source": "dim:input:0:0"},
                ],
            }
        ],
    }
    lt_path = root / lt_rel
    lt_bytes = json.dumps(lt_obj).encode("utf-8")
    lt_path.write_bytes(lt_bytes)

    sol_bytes = json.dumps(
        {"name": f"{op_family}_sol", "constAxes": {"hidden_size": hidden_size}}
    ).encode("utf-8")
    (root / sol_rel).write_bytes(sol_bytes)
    tr_bytes = json.dumps({"definition": f"{op_family}_{hidden_size}"}).encode("utf-8")
    (root / tr_rel).write_bytes(tr_bytes)

    if make_noexec:
        for p in (bin_path, lt_path, root / sol_rel, root / tr_rel):
            os.chmod(p, stat.S_IRUSR | stat.S_IRGRP | stat.S_IROTH)

    def _sha(data: bytes) -> str:
        return f"sha256:{hashlib.sha256(data).hexdigest()}"

    key = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer=manufacturer,
        arch=architecture,
        op_family=op_family,
        const_axes={"hidden_size": hidden_size},
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )
    manifest = {
        "schemaVersion": schema_version,
        "compatibility": {
            "engine": "vLLM",
            "engineVersion": "0.8.5",
            "manufacturer": manufacturer,
            "architecture": architecture,
        },
        "checksums": {
            bin_rel: _sha(bin_bytes),
            lt_rel: _sha(lt_bytes),
            sol_rel: _sha(sol_bytes),
            tr_rel: _sha(tr_bytes),
        },
        "entries": [
            {
                "artifactFormat": "device_aot",
                "localKernelKey": key,
                "definition": f"{op_family}_{hidden_size}",
                "solutionPath": sol_rel,
                "solutionSha256": _sha(sol_bytes),
                "tracePath": tr_rel,
                "traceSha256": _sha(tr_bytes),
                "entrypoint": op_family,
                "deviceArtifact": {
                    "sourceDsl": source_dsl,
                    "deviceBinaryPath": bin_rel,
                    "deviceBinarySha256": _sha(bin_bytes),
                    "launchTablePath": lt_rel,
                    "launchTableSha256": _sha(lt_bytes),
                    "minDriverVersion": "550.54",
                    "toolkitVersion": "12.9",
                    "maxWorkspaceBytes": max_workspace_bytes,
                },
            }
        ],
    }
    (root / "dispatch-manifest.json").write_text(json.dumps(manifest), encoding="utf-8")
    return key, bin_path, lt_path


def test_v1_rejects_device_aot_and_elf_so_and_v2_loads_from_noexec_with_kill_switch_and_workspace(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    from gpustack_engine_sentinel.device_launcher import (
        get_device_workspace,
        reset_device_workspaces,
    )
    from gpustack_engine_sentinel.kernel_loader import (
        ARTIFACT_FORMAT_DEVICE_AOT,
        ENV_KERNEL_ENABLE_DEVICE_AOT,
        ENV_KERNEL_MAX_WORKSPACE_BYTES,
        UNSUPPORTED_KERNEL_ARTIFACT_ERROR,
        DeviceAotKernelOverride,
        LoadedKernelOverride,
        load_kernel_dispatch_manifest,
        preallocate_kernel_workspaces,
        reset_process_kernel_registry,
    )
    from gpustack_engine_sentinel.probe import format_local_kernel_key
    from gpustack_engine_sentinel.protocol import DISPATCH_MANIFEST_SCHEMA_VERSION

    reset_device_workspaces()
    reset_process_kernel_registry()

    # 1. v1 manifest smuggling a device_aot entry fails closed!
    v1_smuggle = tmp_path / "v1_smuggle"
    _make_v2_device_aot_bundle(
        v1_smuggle, schema_version=DISPATCH_MANIFEST_SCHEMA_VERSION
    )
    st_v1_smuggle = load_kernel_dispatch_manifest(
        v1_smuggle,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert st_v1_smuggle.kernel_load_error == UNSUPPORTED_KERNEL_ARTIFACT_ERROR
    assert st_v1_smuggle.loaded_kernel_keys == []

    # 2. v1 python_source rejects .so suffix AND .py containing ELF magic BEFORE spec_from_file_location!
    for label, fname, content in (
        ("so_ext", "evil.so", b"\x7fELF\x02\x01\x01\x00"),
        ("elf_in_py", "disguised.py", b"\x7fELF\x02\x01\x01\x00"),
    ):
        bad_dir = tmp_path / label
        (bad_dir / "kernels").mkdir(parents=True, exist_ok=True)
        bad_file = bad_dir / "kernels" / fname
        bad_file.write_bytes(content)
        k = format_local_kernel_key(
            engine="vLLM",
            engine_version="0.8.5",
            manufacturer="nvidia",
            arch="sm_90a",
            op_family="rmsnorm",
            const_axes={"hidden_size": 64},
            input_dtypes=["bfloat16", "bfloat16"],
            output_dtypes=["bfloat16"],
        )
        (bad_dir / "dispatch-manifest.json").write_text(
            json.dumps(
                {
                    "schemaVersion": DISPATCH_MANIFEST_SCHEMA_VERSION,
                    "compatibility": {
                        "engine": "vLLM",
                        "engineVersion": "0.8.5",
                        "manufacturer": "nvidia",
                        "architecture": "sm_90a",
                    },
                    "entries": [
                        {
                            "localKernelKey": k,
                            "definition": "rmsnorm_64",
                            "libraryPath": f"kernels/{fname}",
                            "entrypoint": "run",
                        }
                    ],
                }
            ),
            encoding="utf-8",
        )
        st_bad = load_kernel_dispatch_manifest(
            bad_dir,
            engine="vLLM",
            engine_version="0.8.5",
            manufacturer="nvidia",
            architecture="sm_90a",
        )
        assert st_bad.kernel_load_error == UNSUPPORTED_KERNEL_ARTIFACT_ERROR
        assert st_bad.loaded_kernel_keys == []

        # Defense-in-depth inside LoadedKernelOverride.load_callable() directly:
        ov_direct = LoadedKernelOverride(
            local_kernel_key=k,
            op_family="rmsnorm",
            definition="rmsnorm_64",
            library_path=bad_file,
            entrypoint="run",
        )
        with pytest.raises(ImportError, match=r"ELF|non-Python"):
            ov_direct.load_callable()

    # 3. v2 bundle loads cleanly from a ro,noexec-simulated directory!
    v2_noexec = tmp_path / "v2_noexec"
    key_v2, bin_path, _ = _make_v2_device_aot_bundle(
        v2_noexec, max_workspace_bytes=4096, make_noexec=True
    )
    assert os.access(bin_path, os.X_OK) is False

    # 4. Kill-switch GPUSTACK_KERNEL_ENABLE_DEVICE_AOT=0 rejects v2 fail-closed!
    monkeypatch.setenv(ENV_KERNEL_ENABLE_DEVICE_AOT, "0")
    st_killed = load_kernel_dispatch_manifest(
        v2_noexec,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert st_killed.kernel_load_error == UNSUPPORTED_KERNEL_ARTIFACT_ERROR
    assert st_killed.loaded_kernel_keys == []

    # 5. Re-enable and verify workspace cap enforcement + preallocation before KV profiling.
    monkeypatch.setenv(ENV_KERNEL_ENABLE_DEVICE_AOT, "1")
    monkeypatch.setenv(ENV_KERNEL_MAX_WORKSPACE_BYTES, "2048")
    st_over_cap = load_kernel_dispatch_manifest(
        v2_noexec,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert st_over_cap.kernel_load_error == UNSUPPORTED_KERNEL_ARTIFACT_ERROR
    assert st_over_cap.loaded_kernel_keys == []

    monkeypatch.setenv(ENV_KERNEL_MAX_WORKSPACE_BYTES, "8192")
    st_ok = load_kernel_dispatch_manifest(
        v2_noexec,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert st_ok.kernel_load_error is None
    assert st_ok.loaded_kernel_keys == [key_v2]
    assert st_ok.key_artifact_formats[key_v2] == ARTIFACT_FORMAT_DEVICE_AOT
    assert st_ok.max_workspace_bytes == 4096
    ov_aot = st_ok.overrides[key_v2]
    assert isinstance(ov_aot, DeviceAotKernelOverride)

    allocs: list[tuple[int, int]] = []
    pre = preallocate_kernel_workspaces(
        st_ok,
        device_ids=(0,),
        allocator=lambda n, d: (allocs.append((n, d)), (f"ws_{d}", 0x800000))[1],
    )
    assert pre == {0: 4096}
    assert allocs == [(4096, 0)]
    assert get_device_workspace(0)[1:] == (0x800000, 4096)

    reset_device_workspaces()
    reset_process_kernel_registry()


def test_probe_runtime_environment_and_runtime_config_exposure(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    from gpustack_engine_sentinel.kernel_loader import (
        ENV_KERNEL_ARTIFACT_DIR,
        reset_process_kernel_registry,
    )
    from gpustack_engine_sentinel.latch import BootLatch
    from gpustack_engine_sentinel.probe import (
        ProbeManager,
        collect_runtime_environment,
        reset_runtime_environment_cache,
        sanitize_runtime_environment,
    )
    from gpustack_engine_sentinel.server import SentinelControlPlane

    reset_runtime_environment_cache()
    reset_process_kernel_registry()

    nv_ver = tmp_path / "nvidia_version"
    nv_ver.write_text("570.124.06\n", encoding="utf-8")

    fake_torch_cuda = SimpleNamespace(
        version=SimpleNamespace(cuda="12.9", hip=None),
    )
    fake_plat = SimpleNamespace(libc_ver=lambda: ("glibc", "2.39"))
    env_cuda = collect_runtime_environment(
        torch_module=fake_torch_cuda,
        platform_module=fake_plat,
        nvidia_version_path=nv_ver,
        which_fn=lambda name: "/usr/local/cuda/bin/ptxas" if name == "ptxas" else None,
        run_cmd_fn=lambda *_a, **_kw: SimpleNamespace(
            stdout="Allowed values: 'sm_80','sm_89','sm_90','sm_90a','sm_100a'.\n",
            stderr="",
        ),
    )
    assert env_cuda == {
        "libc_ver": "2.39",
        "cuda_driver_version": "570.124.06",
        "cuda_runtime_version": "12.9",
        "ptxas_max_isa": "sm_100a",
    }

    # ROCm environment omits CUDA/ptxas fields cleanly and populates hip_runtime_version.
    fake_torch_rocm = SimpleNamespace(
        version=SimpleNamespace(cuda=None, hip="6.3.42131"),
    )
    env_rocm = collect_runtime_environment(
        torch_module=fake_torch_rocm,
        platform_module=SimpleNamespace(libc_ver=lambda: ("", "")),
        nvidia_version_path=tmp_path / "missing_nvidia_version",
        ctypes_module=SimpleNamespace(
            CDLL=lambda _n: (_ for _ in ()).throw(OSError("no libcuda"))
        ),
        which_fn=lambda _name: None,
    )
    assert env_rocm == {"hip_runtime_version": "6.3.42131"}

    # Sanitization drops control chars, >64-byte strings, and unknown keys.
    assert sanitize_runtime_environment(
        {
            "libcVer": "2.39",
            "cuda_driver_version": "570\n124",
            "hip_runtime_version": "6" * 65,
            "unknown_field": "ignored",
        }
    ) == {"libc_ver": "2.39"}

    # Verify /gpustack/v1/runtime_config exposes runtime_environment and kernel_dispatch_by_format.
    v2_dir = tmp_path / "rc_v2"
    key_v2, _, _ = _make_v2_device_aot_bundle(v2_dir, max_workspace_bytes=0)
    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(v2_dir))
    monkeypatch.setenv("GPUSTACK_ENGINE_VERSION", "0.8.5")
    monkeypatch.setenv("GPUSTACK_HARDWARE_MANUFACTURER", "nvidia")
    monkeypatch.setenv("GPUSTACK_HARDWARE_ARCHITECTURE", "sm_90a")
    monkeypatch.setattr(
        "gpustack_engine_sentinel.server.get_cached_runtime_environment",
        lambda: dict(env_cuda),
    )

    class _MiniBackend:
        engine = "vllm"

        async def check_live(self) -> tuple[bool, bool, str | None]:
            return True, False, None

        async def get_runtime_config(self) -> dict[str, Any]:
            return {
                "membership_epoch": 1,
                "supported_fields": [],
                "unsupported_fields": [],
                "boot_defaults": {},
                "ranks": [],
                "values": {},
            }

        async def apply_runtime_config(self, _req: dict[str, Any]) -> dict[str, Any]:
            return await self.get_runtime_config()

    backend = _MiniBackend()
    latch = BootLatch(require_ack=False)
    plane = SentinelControlPlane(
        backend=backend,
        latch=latch,
        probe_manager=ProbeManager(
            backend=backend,
            latch=latch,
            staging_root=tmp_path / "p",
            sweep_on_init=False,
        ),
    )
    code, rc = run_sync(plane.handle_get_runtime_config())
    assert code == 200
    assert rc["values"]["runtime_environment"] == env_cuda
    assert rc["runtime_environment"] == env_cuda
    assert rc["loaded_kernel_keys"] == [key_v2]
    assert "device_aot" in rc["kernel_dispatch_by_format"]
    assert rc["values"]["kernel_dispatch_by_format"] == rc["kernel_dispatch_by_format"]

    reset_runtime_environment_cache()
    reset_process_kernel_registry()


def test_v1_manifest_empty_or_partial_checksums_falls_back_to_entry_sha256(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    import hashlib

    key = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="rmsnorm",
        const_axes={"hidden_size": 64},
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )

    for label, top_checksums in (
        ("empty_checksums", {}),
        ("partial_checksums", {"solutions/other.json": "sha256:" + ("a" * 64)}),
    ):
        bundle = tmp_path / label
        (bundle / "kernels").mkdir(parents=True)
        lib_path = bundle / "kernels" / "rmsnorm.py"
        lib_bytes = b"def run(x, w):\n    return x\n"
        lib_path.write_bytes(lib_bytes)
        lib_sha = f"sha256:{hashlib.sha256(lib_bytes).hexdigest()}"

        (bundle / "dispatch-manifest.json").write_text(
            json.dumps(
                {
                    "schemaVersion": DISPATCH_MANIFEST_SCHEMA_VERSION,
                    "compatibility": {
                        "engine": "vLLM",
                        "engineVersion": "0.8.5",
                        "manufacturer": "nvidia",
                        "architecture": "sm_90a",
                    },
                    "checksums": top_checksums,
                    "entries": [
                        {
                            "localKernelKey": key,
                            "definition": "rmsnorm_64",
                            "libraryPath": "kernels/rmsnorm.py",
                            "librarySha256": lib_sha,
                            "entrypoint": "run",
                        }
                    ],
                }
            ),
            encoding="utf-8",
        )
        st = load_kernel_dispatch_manifest(
            bundle,
            engine="vLLM",
            engine_version="0.8.5",
            manufacturer="nvidia",
            architecture="sm_90a",
        )
        assert st.kernel_load_error is None, label
        assert st.loaded_kernel_keys == [key], label

    # Malformed GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES fails closed cleanly in loader.
    monkeypatch.setenv("GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES", "not-an-int")
    st_bad_ws = load_kernel_dispatch_manifest(
        tmp_path / "empty_checksums",
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert st_bad_ws.kernel_load_error == UNSUPPORTED_KERNEL_ARTIFACT_ERROR
    assert st_bad_ws.loaded_kernel_keys == []


def test_handle_runtime_config_offloads_cached_runtime_environment_via_to_thread(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    import gpustack_engine_sentinel.server as srv

    fake_env = {"cuda_driver_version": "570.124", "libc_ver": "2.39"}
    to_thread_calls: list[Any] = []

    async def _fake_to_thread(func: Any, *args: Any, **kwargs: Any) -> Any:
        to_thread_calls.append(func)
        return func(*args, **kwargs)

    monkeypatch.setattr(srv, "get_cached_runtime_environment", lambda: dict(fake_env))
    monkeypatch.setattr(srv.asyncio, "to_thread", _fake_to_thread)

    class _MiniBackend:
        engine = "vllm"

        def __init__(self, explicit_env: dict[str, str] | None = None) -> None:
            self._explicit_env = explicit_env

        async def check_live(self) -> tuple[bool, bool, str | None]:
            return True, False, None

        async def get_runtime_config(self) -> dict[str, Any]:
            state: dict[str, Any] = {
                "membership_epoch": 1,
                "supported_fields": [],
                "unsupported_fields": [],
                "boot_defaults": {},
                "ranks": [],
                "values": {},
            }
            if self._explicit_env is not None:
                state["runtime_environment"] = dict(self._explicit_env)
            return state

        async def apply_runtime_config(self, _req: dict[str, Any]) -> dict[str, Any]:
            return await self.get_runtime_config()

    backend = _MiniBackend()
    latch = BootLatch(require_ack=False)
    plane = SentinelControlPlane(
        backend=backend,
        latch=latch,
        probe_manager=ProbeManager(
            backend=backend,
            latch=latch,
            staging_root=tmp_path / "p1",
            sweep_on_init=False,
        ),
    )

    code, rc = run_sync(plane.handle_get_runtime_config())
    assert code == 200
    assert rc["values"]["runtime_environment"] == fake_env
    assert len(to_thread_calls) == 1
    assert to_thread_calls[0] is srv.get_cached_runtime_environment

    post_code, post_rc = run_sync(
        plane.handle_post_runtime_config(
            {
                "operation_id": "op-1",
                "expected_boot_id": latch.snapshot().boot_id,
                "generation": 1,
                "applied_config_digest": "sha256:" + ("a" * 64),
                "parameters": {},
                "reset_fields": [],
            }
        )
    )
    assert post_code == 200
    assert post_rc["values"]["runtime_environment"] == fake_env
    assert len(to_thread_calls) == 2

    # Explicit runtime_environment in state_dict skips asyncio.to_thread completely.
    explicit_backend = _MiniBackend(explicit_env={"libc_ver": "2.39"})
    explicit_plane = SentinelControlPlane(
        backend=explicit_backend,
        latch=BootLatch(require_ack=False),
        probe_manager=ProbeManager(
            backend=explicit_backend,
            latch=BootLatch(require_ack=False),
            staging_root=tmp_path / "p2",
            sweep_on_init=False,
        ),
    )
    code_exp, rc_exp = run_sync(explicit_plane.handle_get_runtime_config())
    assert code_exp == 200
    assert rc_exp["runtime_environment"] == {"libc_ver": "2.39"}
    assert len(to_thread_calls) == 2


def test_verify_manifest_checksum_accepts_bare_hex_and_rejects_bad_or_mismatched(
    tmp_path: Path,
) -> None:
    import hashlib

    from gpustack_engine_sentinel.kernel_loader import _verify_manifest_checksum

    rel_path = "kernels/op/kernel.cubin"
    target = tmp_path / "kernel.cubin"
    payload = b"\x7fELF-device-binary-payload"
    target.write_bytes(payload)
    bare_hex = hashlib.sha256(payload).hexdigest()
    prefixed = f"sha256:{bare_hex}"
    other_bare = "0" * 64 if bare_hex != "0" * 64 else "1" * 64

    # Accepts bare 64-hex (lowercase or uppercase) in explicit_sha256 and checksums.
    assert _verify_manifest_checksum(
        rel_path, target, checksums=None, explicit_sha256=bare_hex, require_digest=True
    )
    assert _verify_manifest_checksum(
        rel_path,
        target,
        checksums={rel_path: bare_hex.upper()},
        explicit_sha256=None,
        require_digest=True,
    )
    assert _verify_manifest_checksum(
        rel_path,
        target,
        checksums={rel_path: prefixed},
        explicit_sha256=bare_hex,
        require_digest=True,
    )

    # Rejects malformed digests in explicit_sha256 or checksums.
    for bad in ("not-a-digest", "sha256:short", "g" * 64, "md5:" + bare_hex, 12345):
        assert not _verify_manifest_checksum(
            rel_path, target, checksums=None, explicit_sha256=bad, require_digest=True
        )
        assert not _verify_manifest_checksum(
            rel_path,
            target,
            checksums={rel_path: bad},  # type: ignore[dict-item]
            explicit_sha256=None,
            require_digest=True,
        )

    # Rejects mismatched bare-hex explicit vs prefixed manifest checksum.
    assert not _verify_manifest_checksum(
        rel_path,
        target,
        checksums={rel_path: prefixed},
        explicit_sha256=other_bare,
        require_digest=True,
    )
    assert not _verify_manifest_checksum(
        rel_path,
        target,
        checksums={rel_path: f"sha256:{other_bare}"},
        explicit_sha256=bare_hex,
        require_digest=True,
    )


def test_ep_masked_moe_grouped_gemm_detection_and_manifest_flag(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """EP >= 2 masked moe_grouped_gemm detection sets ep_masked_zero_output; non-EP leaves it False."""
    import hashlib

    from gpustack_engine_sentinel.device_launcher import (
        AbiBinding,
        KernelParamSpec,
        LaunchBucket,
        LaunchTable,
        TensorBinding,
    )
    from gpustack_engine_sentinel.kernel_loader import (
        ARTIFACT_FORMAT_DEVICE_AOT,
        ENV_KERNEL_ENABLE_DEVICE_AOT,
        DeviceAotKernelOverride,
        is_ep_masked_moe_grouped_gemm,
        load_kernel_dispatch_manifest,
    )
    from gpustack_engine_sentinel.protocol import DISPATCH_MANIFEST_V2_SCHEMA_VERSION

    # Positive EP masked signals across definition, capture_unit, const_axes, and entry metadata.
    assert is_ep_masked_moe_grouped_gemm(
        "moe_grouped_gemm", {"constants": {"ep_routing": "masked"}}
    )
    assert is_ep_masked_moe_grouped_gemm(
        "moe_grouped_gemm",
        {"scalars": [{"name": "ep_routing", "kind": "enum", "value": "masked"}]},
    )
    assert is_ep_masked_moe_grouped_gemm(
        "moe_grouped_gemm",
        {"scalars": [{"name": "moe_ep_size", "kind": "i32", "value": 2}]},
    )
    assert is_ep_masked_moe_grouped_gemm(
        "moe_grouped_gemm",
        {"axes": {"ep_size": {"type": "const", "value": 4}}},
    )
    assert is_ep_masked_moe_grouped_gemm(
        "moe_grouped_gemm",
        const_axes={"num_experts_global": 128, "num_experts_local": 64},
    )
    assert is_ep_masked_moe_grouped_gemm("moe_grouped_gemm", {"epRouting": "masked"})

    # Negative non-EP and non-MoE signals must stay False.
    assert not is_ep_masked_moe_grouped_gemm(
        "moe_grouped_gemm",
        {
            "constants": {"ep_routing": "unmasked"},
            "scalars": [{"name": "moe_ep_size", "kind": "i32", "value": 1}],
        },
        const_axes={"ep_size": 1, "num_experts_global": 64, "num_experts_local": 64},
    )
    assert not is_ep_masked_moe_grouped_gemm(
        "moe_grouped_gemm",
        {"scalars": [{"name": "moe_ep_size", "value": True}]},
    )
    assert not is_ep_masked_moe_grouped_gemm(
        "rmsnorm",
        {"constants": {"ep_routing": "masked"}, "constAxes": {"ep_size": 4}},
    )

    # Manifest loading propagates ep_masked_zero_output onto DeviceAotKernelOverride.
    monkeypatch.setenv(ENV_KERNEL_ENABLE_DEVICE_AOT, "true")
    lt = LaunchTable(
        schema_version="gpustack-kernel-launch/v1",
        source_dsl="triton",
        architecture="sm_90a",
        min_driver_version="550.54",
        toolkit_version="12.6",
        max_workspace_bytes=0,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(
                    name="a", role="tensor", dtype="bf16", min_align_bytes=16
                ),
                TensorBinding(
                    name="b", role="tensor", dtype="bf16", min_align_bytes=16
                ),
                TensorBinding(
                    name="topk_weights", role="tensor", dtype="fp32", min_align_bytes=16
                ),
                TensorBinding(
                    name="sorted_token_ids",
                    role="tensor",
                    dtype="int32",
                    min_align_bytes=16,
                ),
                TensorBinding(
                    name="expert_ids", role="tensor", dtype="int32", min_align_bytes=16
                ),
                TensorBinding(
                    name="num_tokens_post_padded",
                    role="tensor",
                    dtype="int32",
                    min_align_bytes=4,
                ),
            ),
            outputs=(
                TensorBinding(
                    name="c", role="tensor", dtype="bf16", min_align_bytes=16
                ),
            ),
        ),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=4096,
                kernel_symbol="moe_ep_kernel",
                grid_expr=("1", "1", "1"),
                block_dims=(32, 1, 1),
                dynamic_smem_bytes=0,
                workspace_bytes_expr="0",
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="output_ptr:0"),
                ),
            ),
        ),
    )
    bin_bytes = b"\x7fELF-fake-moe-cubin"
    lt_text = lt.to_json()
    bin_rel = "kernels/moe/kernel.cubin"
    lt_rel = "kernels/moe/launch-table.json"
    bin_path = tmp_path / bin_rel
    lt_path = tmp_path / lt_rel
    bin_path.parent.mkdir(parents=True, exist_ok=True)
    bin_path.write_bytes(bin_bytes)
    lt_path.write_text(lt_text, encoding="utf-8")
    bin_sha = f"sha256:{hashlib.sha256(bin_bytes).hexdigest()}"
    lt_sha = f"sha256:{hashlib.sha256(lt_text.encode('utf-8')).hexdigest()}"

    from gpustack_engine_sentinel.probe import format_local_kernel_key

    key_ep = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="moe_grouped_gemm",
        const_axes={"moe_ep_size": 2, "out_features": 4},
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )
    key_nonep = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="moe_grouped_gemm",
        const_axes={"moe_ep_size": 1, "out_features": 4},
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )
    manifest = {
        "schemaVersion": DISPATCH_MANIFEST_V2_SCHEMA_VERSION,
        "compatibility": {
            "engine": "vLLM",
            "engineVersion": "0.8.5",
            "manufacturer": "nvidia",
            "architecture": "sm_90a",
        },
        "checksums": {bin_rel: bin_sha, lt_rel: lt_sha},
        "entries": [
            {
                "localKernelKey": key_ep,
                "definition": "moe_grouped_gemm_ep",
                "artifactFormat": ARTIFACT_FORMAT_DEVICE_AOT,
                "epRouting": "masked",
                "constAxes": {"moe_ep_size": 2, "out_features": 4},
                "deviceArtifact": {
                    "sourceDsl": "triton",
                    "deviceBinaryPath": bin_rel,
                    "deviceBinarySha256": bin_sha,
                    "launchTablePath": lt_rel,
                    "launchTableSha256": lt_sha,
                    "maxWorkspaceBytes": 0,
                },
            },
            {
                "localKernelKey": key_nonep,
                "definition": "moe_grouped_gemm_nonep",
                "artifactFormat": ARTIFACT_FORMAT_DEVICE_AOT,
                "epRouting": "unmasked",
                "constAxes": {"moe_ep_size": 1, "out_features": 4},
                "deviceArtifact": {
                    "sourceDsl": "triton",
                    "deviceBinaryPath": bin_rel,
                    "deviceBinarySha256": bin_sha,
                    "launchTablePath": lt_rel,
                    "launchTableSha256": lt_sha,
                    "maxWorkspaceBytes": 0,
                },
            },
        ],
    }
    (tmp_path / "dispatch-manifest.json").write_text(
        json.dumps(manifest), encoding="utf-8"
    )

    st = load_kernel_dispatch_manifest(
        tmp_path,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert st.kernel_load_error is None
    ov_ep = st.overrides[key_ep]
    ov_nonep = st.overrides[key_nonep]
    assert isinstance(ov_ep, DeviceAotKernelOverride)
    assert isinstance(ov_nonep, DeviceAotKernelOverride)
    assert ov_ep.ep_masked_zero_output is True
    assert ov_nonep.ep_masked_zero_output is False


def test_ep_masked_prezero_review_invariants(tmp_path: Path) -> None:
    """Lock in exact-int parsing, fail-loud zeroing, and ABI-semantic padded-block gating."""
    from gpustack_engine_sentinel.device_launcher import (
        AbiBinding,
        KernelParamSpec,
        LaunchBucket,
        LaunchTable,
        TensorBinding,
    )
    from gpustack_engine_sentinel.kernel_loader import (
        DeviceAotKernelOverride,
        _zero_tensor_inplace,
        is_ep_masked_moe_grouped_gemm,
    )

    # Exact-integer string/float encodings are recognized; bool/fractional/non-finite are rejected.
    assert is_ep_masked_moe_grouped_gemm(
        "moe_grouped_gemm", {"constAxes": {"ep_size": "4"}}
    )
    assert is_ep_masked_moe_grouped_gemm(
        "moe_grouped_gemm", {"constAxes": {"ep_size": 4.0}}
    )
    assert not is_ep_masked_moe_grouped_gemm(
        "moe_grouped_gemm", {"constAxes": {"ep_size": 2.5}}
    )
    assert not is_ep_masked_moe_grouped_gemm(
        "moe_grouped_gemm", {"constAxes": {"ep_size": float("inf")}}
    )
    assert not is_ep_masked_moe_grouped_gemm(
        "moe_grouped_gemm", {"constAxes": {"ep_size": float("nan")}}
    )
    assert not is_ep_masked_moe_grouped_gemm(
        "moe_grouped_gemm", {"constAxes": {"ep_size": "abc"}}
    )

    # _zero_tensor_inplace fails loudly if neither zero_ nor fill_ is callable.
    with pytest.raises(RuntimeError, match="exposes neither zero_ nor fill_"):
        _zero_tensor_inplace(object())

    # ABI-semantic gating: 5-input padded-block ABI pre-zeros; 6-input group_offsets ABI does not.
    class _StubTensor:
        _NEXT_PTR = 0x10000000

        def __init__(self, shape: tuple[int, ...], dtype: str = "float32") -> None:
            self.shape = shape
            self.dtype = dtype
            self.device = "cpu"
            self.zero_calls = 0
            self._ptr = _StubTensor._NEXT_PTR
            _StubTensor._NEXT_PTR += 0x100000

        def data_ptr(self) -> int:
            return self._ptr

        def is_contiguous(self) -> bool:
            return True

        def element_size(self) -> int:
            return 4

        def zero_(self) -> _StubTensor:
            self.zero_calls += 1
            return self

    class _StubTorch:
        float32 = "float32"
        bfloat16 = "bfloat16"
        int32 = "int32"

        @staticmethod
        def empty(
            shape: tuple[int, ...], device: Any = None, dtype: Any = None
        ) -> _StubTensor:
            del device
            return _StubTensor(tuple(shape), str(dtype or "float32"))

    class _NoopBackend:
        platform = "cuda"

        def module_load_data(self, _binary_bytes: bytes) -> tuple[int, int]:
            return 0, 101

        def module_get_function(self, _mod: int, _sym: str) -> tuple[int, int]:
            return 0, 202

        def materialize_function(self, _fn: int) -> int:
            return 0

        def set_max_dynamic_smem(self, _fn: int, _smem: int) -> int:
            return 0

        def launch_prepacked(self, *_args: Any, **_kwargs: Any) -> int:
            return 0

        def module_unload(self, _mod: int) -> int:
            return 0

    cubin = tmp_path / "k.cubin"
    cubin.write_bytes(b"\x7fELF")

    def _run_abi(input_names: tuple[str, ...]) -> _StubTensor:
        lt = LaunchTable(
            schema_version="gpustack-kernel-launch/v1",
            source_dsl="triton",
            architecture="sm_80",
            min_driver_version="550.54",
            toolkit_version="12.6",
            max_workspace_bytes=0,
            abi_binding=AbiBinding(
                inputs=tuple(
                    TensorBinding(
                        name=n, role="tensor", dtype="fp32", min_align_bytes=4
                    )
                    for n in input_names
                ),
                outputs=(
                    TensorBinding(
                        name="c", role="tensor", dtype="fp32", min_align_bytes=4
                    ),
                ),
            ),
            buckets=(
                LaunchBucket(
                    axis="num_tokens",
                    min_inclusive=1,
                    max_inclusive=128,
                    kernel_symbol="k",
                    grid_expr=("1", "1", "1"),
                    block_dims=(32, 1, 1),
                    dynamic_smem_bytes=0,
                    workspace_bytes_expr="0",
                    kernel_params=(
                        KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                        KernelParamSpec(offset=8, size=8, source="output_ptr:0"),
                    ),
                ),
            ),
        )
        ov = DeviceAotKernelOverride(
            local_kernel_key="test:moe",
            op_family="moe_grouped_gemm",
            definition="moe_grouped_gemm",
            library_path=cubin,
            entrypoint="run",
            const_axes={"out_features": 4},
            device_binary_path=cubin,
            launch_table_path=tmp_path / "lt.json",
            launch_table=lt,
            output_shape_specs=(("num_tokens", "out_features"),),
            ep_masked_zero_output=True,
        )
        fn = ov.load_callable(backend=_NoopBackend(), torch_module=_StubTorch())
        args = [_StubTensor((2, 4)) for _ in input_names]
        return fn(*args)

    padded5_out = _run_abi(
        ("a", "b", "sorted_token_ids", "expert_ids", "num_tokens_post_padded")
    )
    assert padded5_out.zero_calls == 1

    grouped6_out = _run_abi(
        ("a", "b", "a_scale", "b_scale", "group_offsets", "expert_ids")
    )
    assert grouped6_out.zero_calls == 0


def test_device_aot_launch_contract_execution_and_manifest_loading(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """DeviceAotKernelOverride and load_kernel_dispatch_manifest honor validated launch contracts."""
    import hashlib
    import types

    from gpustack_engine_sentinel.device_launcher import (
        AbiBinding,
        KernelParamSpec,
        LaunchBucket,
        LaunchTable,
        TensorBinding,
    )
    from gpustack_engine_sentinel.kernel_loader import (
        ARTIFACT_FORMAT_DEVICE_AOT,
        ENV_KERNEL_ENABLE_DEVICE_AOT,
        UNSUPPORTED_KERNEL_ARTIFACT_ERROR,
        DeviceAotKernelOverride,
        DeviceAotLaunchContract,
        LaunchContractError,
        load_kernel_dispatch_manifest,
    )
    from gpustack_engine_sentinel.plugin_host import (
        PLUGIN_CHECKSUMS_FILENAME,
        PLUGIN_MANIFEST_FILENAME,
    )
    from gpustack_engine_sentinel.probe import format_local_kernel_key
    from gpustack_engine_sentinel.protocol import (
        DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION,
        DISPATCH_MANIFEST_V2_SCHEMA_VERSION,
        ENV_FORGE_ENGINE_PLUGIN_DIR,
        FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
    )

    class _StubTensor:
        _NEXT_PTR = 0x10000000

        def __init__(self, shape: tuple[int, ...], dtype: str = "float32") -> None:
            self.shape = shape
            self.dtype = dtype
            self.device = "cpu"
            self.zero_calls = 0
            self._ptr = _StubTensor._NEXT_PTR
            _StubTensor._NEXT_PTR += 0x100000

        def data_ptr(self) -> int:
            return self._ptr

        def is_contiguous(self) -> bool:
            return True

        def element_size(self) -> int:
            return 4

        def zero_(self) -> _StubTensor:
            self.zero_calls += 1
            return self

    class _StubTorch:
        float32 = "float32"
        bfloat16 = "bfloat16"
        int32 = "int32"

        @staticmethod
        def empty(
            shape: tuple[int, ...], device: Any = None, dtype: Any = None
        ) -> _StubTensor:
            del device
            return _StubTensor(tuple(shape), str(dtype or "float32"))

    class _NoopBackend:
        platform = "cuda"

        def module_load_data(self, _binary_bytes: bytes) -> tuple[int, int]:
            return 0, 101

        def module_get_function(self, _mod: int, _sym: str) -> tuple[int, int]:
            return 0, 202

        def materialize_function(self, _fn: int) -> int:
            return 0

        def set_max_dynamic_smem(self, _fn: int, _smem: int) -> int:
            return 0

        def launch_prepacked(self, *_args: Any, **_kwargs: Any) -> int:
            return 0

        def module_unload(self, _mod: int) -> int:
            return 0

    multi_lt = LaunchTable(
        schema_version="gpustack-kernel-launch/v1",
        source_dsl="triton",
        architecture="sm_90a",
        min_driver_version="550.54",
        toolkit_version="12.6",
        max_workspace_bytes=0,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(name="a", role="tensor", dtype="fp32", min_align_bytes=4),
                TensorBinding(name="b", role="tensor", dtype="fp32", min_align_bytes=4),
            ),
            outputs=(
                TensorBinding(
                    name="c0", role="tensor", dtype="fp32", min_align_bytes=4
                ),
                TensorBinding(
                    name="c1", role="tensor", dtype="fp32", min_align_bytes=4
                ),
                TensorBinding(
                    name="c2", role="tensor", dtype="fp32", min_align_bytes=4
                ),
            ),
        ),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=128,
                kernel_symbol="k_multi",
                grid_expr=("1", "1", "1"),
                block_dims=(32, 1, 1),
                dynamic_smem_bytes=0,
                workspace_bytes_expr="0",
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="output_ptr:0"),
                ),
            ),
        ),
    )

    cubin = tmp_path / "multi.cubin"
    cubin.write_bytes(b"\x7fELF-multi")

    # 1. Multi-output pre-zeroing + contract output_shape_specs precedence & sparse merge.
    contract = DeviceAotLaunchContract(
        prezero_output_indices=(0, 2),
        output_shape_specs=(("num_tokens", "out_features"), (), ("num_tokens", 7)),
        reason="sparse_multi_output",
    )
    ov = DeviceAotKernelOverride(
        local_kernel_key="test:multi",
        op_family="fp8_block_scaled_gemm",
        definition="fp8_block_scaled_gemm",
        library_path=cubin,
        entrypoint="run",
        const_axes={"out_features": 5},
        device_binary_path=cubin,
        launch_table_path=tmp_path / "lt.json",
        launch_table=multi_lt,
        output_shape_specs=(
            ("num_tokens", 99),
            ("num_tokens", 6),
            ("num_tokens", 88),
        ),
        ep_masked_zero_output=False,
        launch_contract=contract,
    )
    fn = ov.load_callable(backend=_NoopBackend(), torch_module=_StubTorch())
    o0, o1, o2 = fn(_StubTensor((3, 4)), _StubTensor((3, 4)))
    assert (o0.zero_calls, o1.zero_calls, o2.zero_calls) == (1, 0, 1)
    assert (o0.shape, o1.shape, o2.shape) == ((3, 5), (3, 6), (3, 7))

    # 2. Explicit empty contract suppresses legacy ep_masked_zero_output fallback.
    empty_ov = DeviceAotKernelOverride(
        local_kernel_key="test:empty_contract",
        op_family="moe_grouped_gemm",
        definition="moe_grouped_gemm",
        library_path=cubin,
        entrypoint="run",
        const_axes={"out_features": 5},
        device_binary_path=cubin,
        launch_table_path=tmp_path / "lt.json",
        launch_table=LaunchTable(
            schema_version="gpustack-kernel-launch/v1",
            source_dsl="triton",
            architecture="sm_90a",
            min_driver_version="550.54",
            toolkit_version="12.6",
            max_workspace_bytes=0,
            abi_binding=AbiBinding(
                inputs=(
                    TensorBinding(
                        name="a", role="tensor", dtype="fp32", min_align_bytes=4
                    ),
                    TensorBinding(
                        name="sorted_token_ids",
                        role="tensor",
                        dtype="int32",
                        min_align_bytes=4,
                    ),
                    TensorBinding(
                        name="num_tokens_post_padded",
                        role="tensor",
                        dtype="int32",
                        min_align_bytes=4,
                    ),
                ),
                outputs=(
                    TensorBinding(
                        name="c", role="tensor", dtype="fp32", min_align_bytes=4
                    ),
                ),
            ),
            buckets=multi_lt.buckets,
        ),
        ep_masked_zero_output=True,
        launch_contract=DeviceAotLaunchContract(prezero_output_indices=()),
    )
    empty_fn = empty_ov.load_callable(backend=_NoopBackend(), torch_module=_StubTorch())
    empty_out = empty_fn(
        _StubTensor((2, 4)),
        _StubTensor((2,), dtype="int32"),
        _StubTensor((1,), dtype="int32"),
    )
    assert empty_out.zero_calls == 0

    # 3. Invalid launch_contract fails closed at load_callable().
    bad_ov = DeviceAotKernelOverride(
        local_kernel_key="test:bad_contract",
        op_family="moe_grouped_gemm",
        definition="moe_grouped_gemm",
        library_path=cubin,
        entrypoint="run",
        device_binary_path=cubin,
        launch_table_path=tmp_path / "lt.json",
        launch_table=multi_lt,
        launch_contract=DeviceAotLaunchContract(prezero_output_indices=(9,)),
    )
    with pytest.raises(LaunchContractError):
        bad_ov.load_callable(backend=_NoopBackend(), torch_module=_StubTorch())

    # 4. load_kernel_dispatch_manifest delegates to staged plugin.resolve_launch_contract.
    monkeypatch.setenv(ENV_KERNEL_ENABLE_DEVICE_AOT, "true")
    art_dir = tmp_path / "manifest_art"
    bin_rel = "kernels/k/kernel.cubin"
    lt_rel = "kernels/k/launch-table.json"
    bin_path = art_dir / bin_rel
    lt_path = art_dir / lt_rel
    bin_path.parent.mkdir(parents=True, exist_ok=True)
    bin_bytes = b"\x7fELF-manifest-cubin"
    lt_text = multi_lt.to_json()
    bin_path.write_bytes(bin_bytes)
    lt_path.write_text(lt_text, encoding="utf-8")
    bin_sha = f"sha256:{hashlib.sha256(bin_bytes).hexdigest()}"
    lt_sha = f"sha256:{hashlib.sha256(lt_text.encode('utf-8')).hexdigest()}"

    key_moe = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="moe_grouped_gemm",
        const_axes={"out_features": 5, "moe_ep_size": 2},
        input_dtypes=["float32", "float32"],
        output_dtypes=["float32"],
    )
    manifest = {
        "schemaVersion": DISPATCH_MANIFEST_V2_SCHEMA_VERSION,
        "compatibility": {
            "engine": "vLLM",
            "engineVersion": "0.8.5",
            "manufacturer": "nvidia",
            "architecture": "sm_90a",
        },
        "checksums": {bin_rel: bin_sha, lt_rel: lt_sha},
        "entries": [
            {
                "localKernelKey": key_moe,
                "definition": "moe_grouped_gemm_ep",
                "artifactFormat": ARTIFACT_FORMAT_DEVICE_AOT,
                "epRouting": "masked",
                "constAxes": {"out_features": 5, "moe_ep_size": 2},
                "deviceArtifact": {
                    "sourceDsl": "triton",
                    "deviceBinaryPath": bin_rel,
                    "deviceBinarySha256": bin_sha,
                    "launchTablePath": lt_rel,
                    "launchTableSha256": lt_sha,
                    "maxWorkspaceBytes": 0,
                },
            }
        ],
    }
    (art_dir / "dispatch-manifest.json").write_text(
        json.dumps(manifest), encoding="utf-8"
    )

    # 4a. Auto-discovered staged plugin from GPUSTACK_FORGE_ENGINE_PLUGIN_DIR.
    plugin_root = tmp_path / "staged_lc_plugin"
    pkg_dir = plugin_root / "python" / "lc_manifest_plugin"
    pkg_dir.mkdir(parents=True)
    init_bytes = b'"""Plugin."""\n'
    entry_code = (
        "def discover_and_probe(ctx, budget): return {'capture_units': []}\n"
        "def build_stock_callable(cu): return lambda *a, **kw: a[0]\n"
        "def generate_inputs(cu, axes, **kw): return ((), {})\n"
        "def install_dispatch(ctx, manifest, adapter): return None\n"
        "def resolve_launch_contract(cu, *, op_family, abi_inputs, abi_outputs, const_axes=None):\n"
        "    return {\n"
        f"        'schemaVersion': {DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION!r},\n"
        "        'prezeroOutputIndices': [0, 2],\n"
        "        'outputShapeSpecs': [['num_tokens', 'out_features']],\n"
        "        'reason': f'{op_family}:ep={const_axes.get(\"moe_ep_size\")}',\n"
        "    }\n"
    ).encode()
    (pkg_dir / "__init__.py").write_bytes(init_bytes)
    (pkg_dir / "entry.py").write_bytes(entry_code)
    init_hex = hashlib.sha256(init_bytes).hexdigest()
    entry_hex = hashlib.sha256(entry_code).hexdigest()
    plugin_manifest = {
        "apiVersion": "forger.example.io/v1alpha1",
        "kind": "ForgeEnginePlugin",
        "spec": {
            "protocolVersion": FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
            "entrypoint": "lc_manifest_plugin.entry",
            "methods": [
                "discover_and_probe",
                "build_stock_callable",
                "generate_inputs",
                "install_dispatch",
            ],
            "optionalMethods": ["resolve_launch_contract"],
            "checksums": {
                "python/lc_manifest_plugin/__init__.py": f"sha256:{init_hex}",
                "python/lc_manifest_plugin/entry.py": f"sha256:{entry_hex}",
            },
        },
    }
    pm_path = plugin_root / PLUGIN_MANIFEST_FILENAME
    pm_path.write_text(json.dumps(plugin_manifest), encoding="utf-8")
    (plugin_root / PLUGIN_CHECKSUMS_FILENAME).write_text(
        f"{init_hex}  python/lc_manifest_plugin/__init__.py\n"
        f"{entry_hex}  python/lc_manifest_plugin/entry.py\n"
        f"{hashlib.sha256(pm_path.read_bytes()).hexdigest()}  {PLUGIN_MANIFEST_FILENAME}\n",
        encoding="utf-8",
    )
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(plugin_root))

    st_plugin = load_kernel_dispatch_manifest(
        art_dir,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert st_plugin.kernel_load_error is None
    ov_loaded = st_plugin.overrides[key_moe]
    assert isinstance(ov_loaded, DeviceAotKernelOverride)
    assert ov_loaded.launch_contract == DeviceAotLaunchContract(
        schema_version=DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION,
        prezero_output_indices=(0, 2),
        output_shape_specs=(("num_tokens", "out_features"),),
        reason="moe_grouped_gemm:ep=2",
    )
    assert ov_loaded.ep_masked_zero_output is False

    # 4b. Invalid contract returned by plugin fails closed on manifest entry.
    bad_plugin = types.SimpleNamespace(
        resolve_launch_contract=lambda *_a, **_kw: {"prezeroOutputIndices": [99]}
    )
    st_bad = load_kernel_dispatch_manifest(
        art_dir,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
        engine_plugin=bad_plugin,  # type: ignore[arg-type]
    )
    assert st_bad.kernel_load_error == UNSUPPORTED_KERNEL_ARTIFACT_ERROR
    assert key_moe in st_bad.skipped_kernel_keys
    assert key_moe not in st_bad.overrides

    # 4c. Legacy plugin without resolve_launch_contract falls back to built-in EP detection.
    legacy_plugin = types.SimpleNamespace(resolve_launch_contract=None)
    st_legacy = load_kernel_dispatch_manifest(
        art_dir,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
        engine_plugin=legacy_plugin,  # type: ignore[arg-type]
    )
    assert st_legacy.kernel_load_error is None
    ov_legacy = st_legacy.overrides[key_moe]
    assert isinstance(ov_legacy, DeviceAotKernelOverride)
    assert ov_legacy.launch_contract is None
    assert ov_legacy.ep_masked_zero_output is True

    # 4d. Manifest-pinned deviceArtifact.launchContract is honored and validated fail-closed.
    pinned_manifest = json.loads(json.dumps(manifest))
    pinned_manifest["entries"][0]["deviceArtifact"]["launchContract"] = {
        "schemaVersion": DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION,
        "prezeroOutputIndices": [0],
        "outputShapeSpecs": [["num_tokens", "out_features"]],
        "reason": "pinned_in_manifest",
    }
    (art_dir / "dispatch-manifest.json").write_text(
        json.dumps(pinned_manifest), encoding="utf-8"
    )
    st_pinned = load_kernel_dispatch_manifest(
        art_dir,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
        engine_plugin=legacy_plugin,  # type: ignore[arg-type]
    )
    assert st_pinned.kernel_load_error is None
    ov_pinned = st_pinned.overrides[key_moe]
    assert isinstance(ov_pinned, DeviceAotKernelOverride)
    assert ov_pinned.launch_contract == DeviceAotLaunchContract(
        schema_version=DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION,
        prezero_output_indices=(0,),
        output_shape_specs=(("num_tokens", "out_features"),),
        reason="pinned_in_manifest",
    )

    # 4e. Explicit allow_capture_units=False does not probe a broken plugin directory.
    broken_plugin_dir = tmp_path / "broken_plugin_dir"
    broken_plugin_dir.mkdir()
    (broken_plugin_dir / PLUGIN_MANIFEST_FILENAME).write_text(
        "not: [valid", encoding="utf-8"
    )
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(broken_plugin_dir))
    (art_dir / "dispatch-manifest.json").write_text(
        json.dumps(manifest), encoding="utf-8"
    )
    st_isolated = load_kernel_dispatch_manifest(
        art_dir,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
        allow_capture_units=False,
    )
    assert st_isolated.kernel_load_error is None
    assert key_moe in st_isolated.overrides

    # 5. Pre-zero refuses to clobber caller-supplied output overlapping an input or on bucket mismatch.
    from gpustack_engine_sentinel.kernel_loader import (
        _DeviceAotRuntimeFallback,
        _DeviceAotShapeMismatch,
    )

    a_in = _StubTensor((3, 4))
    b_in = _StubTensor((3, 4))
    with pytest.raises(_DeviceAotRuntimeFallback, match="overlapping an input"):
        fn(a_in, b_in, c0=a_in)
    assert a_in.zero_calls == 0

    caller_out = _StubTensor((500, 5))
    with pytest.raises(_DeviceAotShapeMismatch, match="bucket mismatch"):
        fn(_StubTensor((500, 4)), _StubTensor((500, 4)), c0=caller_out)
    assert caller_out.zero_calls == 0

    # 6. T4: Sparse outputs lists and reordered name-keyed mappings preserve ABI output alignment.
    from gpustack_engine_sentinel.kernel_loader import (
        _extract_aligned_output_shape_specs,
    )

    abi_outs = (
        TensorBinding(name="c0", role="tensor", dtype="fp32", min_align_bytes=4),
        TensorBinding(name="c1", role="tensor", dtype="fp32", min_align_bytes=4),
    )
    assert _extract_aligned_output_shape_specs(
        [{}, {"shape": ["num_tokens", "out_features"]}],
        abi_outputs=abi_outs,
    ) == ((), ("num_tokens", "out_features"))
    assert _extract_aligned_output_shape_specs(
        [{}, {"shape": ["num_tokens", "out_features"]}],
    ) == ((), ("num_tokens", "out_features"))
    assert _extract_aligned_output_shape_specs(
        {
            "c1": {"shape": ["num_tokens", 8]},
            "c0": {"shape": ["num_tokens", 4]},
        },
        abi_outputs=abi_outs,
    ) == (("num_tokens", 4), ("num_tokens", 8))
    assert _extract_aligned_output_shape_specs(
        [
            {"name": "c1", "shape": ["num_tokens", 8]},
            {"name": "c0"},
        ],
        abi_outputs=abi_outs,
    ) == ((), ("num_tokens", 8))

    # 7. T5: Corrupt plugin dir does not abort non-capture device_aot manifests (pinned or unpinned).
    (art_dir / "dispatch-manifest.json").write_text(
        json.dumps(pinned_manifest), encoding="utf-8"
    )
    st_pinned_broken_plugin = load_kernel_dispatch_manifest(
        art_dir,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert st_pinned_broken_plugin.kernel_load_error is None
    assert key_moe in st_pinned_broken_plugin.overrides

    (art_dir / "dispatch-manifest.json").write_text(
        json.dumps(manifest), encoding="utf-8"
    )
    st_unpinned_broken_plugin = load_kernel_dispatch_manifest(
        art_dir,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert st_unpinned_broken_plugin.kernel_load_error is None
    ov_fallback = st_unpinned_broken_plugin.overrides[key_moe]
    assert isinstance(ov_fallback, DeviceAotKernelOverride)
    assert ov_fallback.launch_contract is None
    assert ov_fallback.ep_masked_zero_output is True


def test_device_aot_all_none_output_kwargs_fast_path_and_slow_path_fresh_outs(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Bug Fix 1: all-None output kwargs stay on fast path; slow path sets fresh_outputs=True when fresh."""
    import inspect

    from gpustack_engine_sentinel.device_launcher import (
        AbiBinding,
        KernelParamSpec,
        LaunchBucket,
        LaunchTable,
        ScalarBinding,
        TensorBinding,
    )
    from gpustack_engine_sentinel.kernel_loader import DeviceAotKernelOverride

    class _StubTensor:
        _NEXT_PTR = 0x20000000

        def __init__(self, shape: tuple[int, ...], dtype: str = "bfloat16") -> None:
            self.shape = shape
            self.dtype = dtype
            self.device = "cpu"
            self._ptr = _StubTensor._NEXT_PTR
            _StubTensor._NEXT_PTR += 0x100000

        def data_ptr(self) -> int:
            return self._ptr

        def stride(self) -> tuple[int, ...]:
            return (self.shape[1], 1) if len(self.shape) == 2 else (1,)

        def element_size(self) -> int:
            return 2

    class _StubTorch:
        bfloat16 = "bfloat16"

        @staticmethod
        def empty(
            shape: tuple[int, ...], device: Any = None, dtype: Any = None
        ) -> _StubTensor:
            del device
            return _StubTensor(tuple(shape), str(dtype or "bfloat16"))

    class _NoopBackend:
        platform = "cuda"

        def module_load_data(self, _b: bytes) -> tuple[int, int]:
            return 0, 1

        def module_get_function(self, _m: int, _s: str) -> tuple[int, int]:
            return 0, 2

        def materialize_function(self, _f: int) -> int:
            return 0

        def set_max_dynamic_smem(self, _f: int, _sm: int) -> int:
            return 0

        def launch_prepacked(self, *_a: Any, **_kw: Any) -> int:
            return 0

    lt = LaunchTable(
        schema_version="gpustack-kernel-launch/v1",
        source_dsl="triton",
        architecture="sm_90a",
        min_driver_version="550.0",
        toolkit_version="12.6",
        max_workspace_bytes=0,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(name="x", dtype="bf16", min_align_bytes=16),
                TensorBinding(name="residual", dtype="bf16", min_align_bytes=16),
                TensorBinding(name="weight", dtype="bf16", min_align_bytes=16),
            ),
            outputs=(
                TensorBinding(name="y", dtype="bf16", min_align_bytes=16),
                TensorBinding(name="residual_out", dtype="bf16", min_align_bytes=16),
            ),
            scalars=(ScalarBinding(name="eps", kind="f32"),),
        ),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=None,
                kernel_symbol="fused_add_rmsnorm_k",
                grid_expr=("num_tokens", "1", "1"),
                block_dims=(128, 1, 1),
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="input_ptr:1"),
                    KernelParamSpec(offset=16, size=8, source="input_ptr:2"),
                    KernelParamSpec(offset=24, size=8, source="output_ptr:0"),
                    KernelParamSpec(offset=32, size=8, source="output_ptr:1"),
                    KernelParamSpec(offset=40, size=4, source="scalar:eps"),
                ),
            ),
        ),
    )

    cubin = tmp_path / "fused.cubin"
    cubin.write_bytes(b"\x7fELF-fused")
    ov = DeviceAotKernelOverride(
        local_kernel_key="test:fused_add_rmsnorm",
        op_family="fused_add_rmsnorm",
        definition="fused_add_rmsnorm",
        library_path=cubin,
        entrypoint="run",
        device_binary_path=cubin,
        launch_table_path=tmp_path / "lt.json",
        launch_table=lt,
    )
    fn = ov.load_callable(backend=_NoopBackend(), torch_module=_StubTorch())

    bind_calls = 0
    orig_bind = inspect.Signature.bind

    def _spy_bind(self_sig: Any, *a: Any, **kw: Any) -> Any:
        nonlocal bind_calls
        bind_calls += 1
        return orig_bind(self_sig, *a, **kw)

    monkeypatch.setattr(inspect.Signature, "bind", _spy_bind)

    x = _StubTensor((4, 64))
    r = _StubTensor((4, 64))
    w = _StubTensor((64,))

    # 1. All-None output kwargs MUST hit fast path with zero Signature.bind calls!
    y1, r1 = fn(x, r, w, 1e-6, y=None, residual_out=None)
    assert y1.shape == (4, 64) and r1.shape == (4, 64)
    assert bind_calls == 0
    assert ov.fast_path_hits == 1
    assert ov.slow_path_bind_triggers == 0

    # Partial all-None output kwarg also hits fast path.
    y2, r2 = fn(x, r, w, y=None)
    assert y2.shape == (4, 64) and r2.shape == (4, 64)
    assert bind_calls == 0
    assert ov.fast_path_hits == 2
    assert ov.slow_path_bind_triggers == 0

    # Unknown kwarg still fails closed via Signature.bind -> TypeError.
    with pytest.raises(TypeError):
        fn(x, r, w, bogus=None)
    assert bind_calls == 1
    assert ov.slow_path_bind_triggers == 1

    # 2. Slow path (e.g. scalar kwarg eps=1e-5, all outputs freshly allocated) MUST pass fresh_outputs=True.
    launcher = fn._gpustack_device_launcher
    seen_fresh_flags: list[bool] = []
    orig_launch = launcher.launch_tensors

    def _spy_launch(*a: Any, **kw: Any) -> Any:
        seen_fresh_flags.append(bool(kw.get("fresh_outputs", False)))
        return orig_launch(*a, **kw)

    monkeypatch.setattr(launcher, "launch_tensors", _spy_launch)

    y3, r3 = fn(x, r, w, eps=1e-5)
    assert y3.shape == (4, 64) and r3.shape == (4, 64)
    assert seen_fresh_flags == [True]
    assert ov.slow_path_bind_triggers == 2

    # Slow path with caller-supplied output tensor MUST pass fresh_outputs=False.
    caller_y = _StubTensor((4, 64))
    y4, _ = fn(x, r, w, eps=1e-5, y=caller_y)
    assert y4 is caller_y
    assert seen_fresh_flags == [True, False]
    assert ov.slow_path_bind_triggers == 3


def test_device_aot_inplace_callable_fused_add_rmsnorm_and_rmsnorm(
    tmp_path: Path,
) -> None:
    """In-place callables execute with 0 steady-state allocations and fail closed on unsafe aliasing."""
    import ctypes
    import struct
    from typing import ClassVar

    from gpustack_engine_sentinel.device_launcher import (
        AbiBinding,
        KernelParamSpec,
        LaunchBucket,
        LaunchTable,
        ScalarBinding,
        TensorBinding,
    )
    from gpustack_engine_sentinel.kernel_loader import (
        DeviceAotKernelOverride,
        KernelDispatchRegistry,
        KernelLoadStatus,
        PluginDeviceLauncherAdapter,
        _DeviceAotRuntimeFallback,
        _DeviceAotShapeMismatch,
    )

    class _SimTensor:
        _NEXT_PTR = 0x30000000
        _MEMORY: ClassVar[dict[int, list[float]]] = {}
        clone_calls: ClassVar[int] = 0

        def __init__(
            self,
            values: list[float],
            shape: tuple[int, ...],
            *,
            dtype: str = "float32",
            ptr: int | None = None,
            device: Any = "cuda:0",
            strides: tuple[int, ...] | None = None,
        ) -> None:
            self.shape = shape
            self.dtype = dtype
            self.device = device
            self._strides = strides
            self._ptr = ptr if ptr is not None else _SimTensor._NEXT_PTR
            if ptr is None:
                _SimTensor._NEXT_PTR += 0x100000
                _SimTensor._MEMORY[self._ptr] = list(values)
            elif self._ptr not in _SimTensor._MEMORY:
                _SimTensor._MEMORY[self._ptr] = list(values)

        @property
        def data(self) -> list[float]:
            return _SimTensor._MEMORY[self._ptr]

        def data_ptr(self) -> int:
            return self._ptr

        def stride(self) -> tuple[int, ...]:
            if self._strides is not None:
                return self._strides
            if len(self.shape) == 2:
                return (self.shape[1], 1)
            if len(self.shape) == 1:
                return (1,)
            st = [1] * len(self.shape)
            acc = 1
            for idx in range(len(self.shape) - 1, -1, -1):
                st[idx] = acc
                acc *= max(1, self.shape[idx])
            return tuple(st)

        def element_size(self) -> int:
            return 4

        def clone(self) -> _SimTensor:
            _SimTensor.clone_calls += 1
            return _SimTensor(
                list(self.data), self.shape, dtype=self.dtype, device=self.device
            )

    class _CountingTorch:
        float32 = "float32"

        def __init__(self, *, capturing: bool = False) -> None:
            self.empty_calls = 0
            self.equal_calls = 0
            self.capturing = capturing
            self.cuda = self

        def is_initialized(self) -> bool:
            return True

        def is_current_stream_capturing(self) -> bool:
            return self.capturing

        def empty(
            self, shape: tuple[int, ...], device: Any = None, dtype: Any = None
        ) -> _SimTensor:
            self.empty_calls += 1
            n = 1
            for d in shape:
                n *= d
            return _SimTensor(
                [0.0] * n,
                tuple(shape),
                dtype=str(dtype or "float32"),
                device=device or "cuda:0",
            )

        def equal(self, a: _SimTensor, b: _SimTensor) -> bool:
            self.equal_calls += 1
            return a.shape == b.shape and a.data == b.data

    class _SimFusedAddBackend:
        platform = "cuda"

        def __init__(self, *, corrupt_when_aliased: bool = False) -> None:
            self.corrupt_when_aliased = corrupt_when_aliased
            self.launch_count = 0

        def module_load_data(self, _b: bytes) -> tuple[int, int]:
            return 0, 11

        def module_get_function(self, _m: int, _s: str) -> tuple[int, int]:
            return 0, 22

        def materialize_function(self, _f: int) -> int:
            return 0

        def set_max_dynamic_smem(self, _f: int, _sm: int) -> int:
            return 0

        def launch_prepacked(
            self,
            _fn: int,
            _gx: int,
            _gy: int,
            _gz: int,
            _bx: int,
            _by: int,
            _bz: int,
            _smem: int,
            _stream: int,
            extra: Any,
            _cfg: Any = None,
            **_kw: Any,
        ) -> int:
            self.launch_count += 1
            buf_ptr = int(extra[1])
            buf_size = ctypes.c_size_t.from_address(int(extra[3])).value
            raw = ctypes.string_at(buf_ptr, buf_size)
            p_x, p_r, p_w, p_y, p_ro, _eps = struct.unpack("<QQQQQf", raw)
            x_vals = list(_SimTensor._MEMORY[p_x])
            r_vals = list(_SimTensor._MEMORY[p_r])
            w_vals = list(_SimTensor._MEMORY[p_w])
            n_cols = len(w_vals)
            new_r = [xv + rv for xv, rv in zip(x_vals, r_vals, strict=True)]
            new_y = [rv * w_vals[i % n_cols] for i, rv in enumerate(new_r)]
            if self.corrupt_when_aliased and (p_y == p_x or p_ro == p_r):
                new_y = [v + 999.0 for v in new_y]
            _SimTensor._MEMORY[p_y][:] = new_y
            _SimTensor._MEMORY[p_ro][:] = new_r
            return 0

    class _SimRmsNormBackend:
        platform = "cuda"

        def __init__(self, *, corrupt_when_aliased: bool = False) -> None:
            self.corrupt_when_aliased = corrupt_when_aliased
            self.launch_count = 0

        def module_load_data(self, _b: bytes) -> tuple[int, int]:
            return 0, 31

        def module_get_function(self, _m: int, _s: str) -> tuple[int, int]:
            return 0, 32

        def materialize_function(self, _f: int) -> int:
            return 0

        def set_max_dynamic_smem(self, _f: int, _sm: int) -> int:
            return 0

        def launch_prepacked(
            self,
            _fn: int,
            _gx: int,
            _gy: int,
            _gz: int,
            _bx: int,
            _by: int,
            _bz: int,
            _smem: int,
            _stream: int,
            extra: Any,
            _cfg: Any = None,
            **_kw: Any,
        ) -> int:
            self.launch_count += 1
            buf_ptr = int(extra[1])
            buf_size = ctypes.c_size_t.from_address(int(extra[3])).value
            raw = ctypes.string_at(buf_ptr, buf_size)
            p_x, p_w, p_y, _eps = struct.unpack("<QQQf", raw)
            x_vals = list(_SimTensor._MEMORY[p_x])
            w_vals = list(_SimTensor._MEMORY[p_w])
            n_cols = len(w_vals)
            new_y = [xv * w_vals[i % n_cols] for i, xv in enumerate(x_vals)]
            if self.corrupt_when_aliased and p_y == p_x:
                new_y = [v - 123.0 for v in new_y]
            _SimTensor._MEMORY[p_y][:] = new_y
            return 0

    def _make_fused_table(*, certified: bool) -> LaunchTable:
        return LaunchTable(
            schema_version="gpustack-kernel-launch/v1",
            source_dsl="triton",
            architecture="sm_90a",
            min_driver_version="550.0",
            toolkit_version="12.6",
            max_workspace_bytes=0,
            inplace_aliasing_certified=certified,
            abi_binding=AbiBinding(
                inputs=(
                    TensorBinding(name="x", dtype="fp32", min_align_bytes=4),
                    TensorBinding(name="residual", dtype="fp32", min_align_bytes=4),
                    TensorBinding(name="weight", dtype="fp32", min_align_bytes=4),
                ),
                outputs=(
                    TensorBinding(name="y", dtype="fp32", min_align_bytes=4),
                    TensorBinding(name="residual_out", dtype="fp32", min_align_bytes=4),
                ),
                scalars=(ScalarBinding(name="eps", kind="f32"),),
            ),
            buckets=(
                LaunchBucket(
                    axis="num_tokens",
                    min_inclusive=1,
                    max_inclusive=None,
                    kernel_symbol="fused_k",
                    grid_expr=("num_tokens", "1", "1"),
                    block_dims=(64, 1, 1),
                    kernel_params=(
                        KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                        KernelParamSpec(offset=8, size=8, source="input_ptr:1"),
                        KernelParamSpec(offset=16, size=8, source="input_ptr:2"),
                        KernelParamSpec(offset=24, size=8, source="output_ptr:0"),
                        KernelParamSpec(offset=32, size=8, source="output_ptr:1"),
                        KernelParamSpec(offset=40, size=4, source="scalar:eps"),
                    ),
                ),
            ),
        )

    def _make_rms_table(*, certified: bool) -> LaunchTable:
        return LaunchTable(
            schema_version="gpustack-kernel-launch/v1",
            source_dsl="triton",
            architecture="sm_90a",
            min_driver_version="550.0",
            toolkit_version="12.6",
            max_workspace_bytes=0,
            inplace_aliasing_certified=certified,
            abi_binding=AbiBinding(
                inputs=(
                    TensorBinding(name="x", dtype="fp32", min_align_bytes=4),
                    TensorBinding(name="weight", dtype="fp32", min_align_bytes=4),
                ),
                outputs=(TensorBinding(name="y", dtype="fp32", min_align_bytes=4),),
                scalars=(ScalarBinding(name="eps", kind="f32"),),
            ),
            buckets=(
                LaunchBucket(
                    axis="num_tokens",
                    min_inclusive=1,
                    max_inclusive=None,
                    kernel_symbol="rms_k",
                    grid_expr=("num_tokens", "1", "1"),
                    block_dims=(64, 1, 1),
                    kernel_params=(
                        KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                        KernelParamSpec(offset=8, size=8, source="input_ptr:1"),
                        KernelParamSpec(offset=16, size=8, source="output_ptr:0"),
                        KernelParamSpec(offset=24, size=4, source="scalar:eps"),
                    ),
                ),
            ),
        )

    cubin = tmp_path / "k.cubin"
    cubin.write_bytes(b"\x7fELF-k")

    # 1. fused_add_rmsnorm uncertified: probes once, then zero allocations on steady-state calls.
    torch_stub = _CountingTorch()
    ov_probe = DeviceAotKernelOverride(
        local_kernel_key="k:fused:probe",
        op_family="fused_add_rmsnorm",
        definition="fused_add_rmsnorm",
        library_path=cubin,
        entrypoint="run",
        device_binary_path=cubin,
        launch_table_path=tmp_path / "lt.json",
        launch_table=_make_fused_table(certified=False),
    )
    fn_probe = ov_probe.load_inplace_callable(
        backend=_SimFusedAddBackend(), torch_module=torch_stub
    )
    assert fn_probe is not None
    x = _SimTensor([1.0, 2.0, 3.0, 4.0], (2, 2))
    r = _SimTensor([10.0, 20.0, 30.0, 40.0], (2, 2))
    w = _SimTensor([2.0, 0.5], (2,))
    ret = fn_probe(x, r, w, 1e-6)
    assert ret is None
    assert r.data == [11.0, 22.0, 33.0, 44.0]
    assert x.data == [22.0, 11.0, 66.0, 22.0]
    assert fn_probe._gpustack_inplace_alias_state == {(0, 0): True}
    allocs_after_probe = torch_stub.empty_calls
    assert allocs_after_probe == 2  # only probe's sep_out0/sep_out1

    # Steady-state calls MUST allocate 0 tensors!
    x2 = _SimTensor([2.0, 4.0, 6.0, 8.0], (2, 2))
    r2 = _SimTensor([1.0, 1.0, 1.0, 1.0], (2, 2))
    assert fn_probe(x2, r2, w, 1e-6) is None
    assert torch_stub.empty_calls == allocs_after_probe
    assert ov_probe.fast_path_hits == 2
    assert ov_probe.slow_path_bind_triggers == 0

    # 2. fused_add_rmsnorm with inplaceAliasingCertified=True: 0 allocations even on call #1!
    torch_cert = _CountingTorch()
    ov_cert = DeviceAotKernelOverride(
        local_kernel_key="k:fused:cert",
        op_family="fused_add_rmsnorm",
        definition="fused_add_rmsnorm",
        library_path=cubin,
        entrypoint="run",
        device_binary_path=cubin,
        launch_table_path=tmp_path / "lt.json",
        launch_table=_make_fused_table(certified=True),
    )
    fn_cert = ov_cert.load_inplace_callable(
        backend=_SimFusedAddBackend(), torch_module=torch_cert
    )
    assert fn_cert is not None
    xc = _SimTensor([3.0, 4.0], (1, 2))
    rc = _SimTensor([5.0, 6.0], (1, 2))
    assert fn_cert(xc, rc, w, 1e-6) is None
    assert torch_cert.empty_calls == 0
    assert rc.data == [8.0, 10.0]
    assert xc.data == [16.0, 5.0]

    # 3. Bitwise alias probe failure fails closed without clobbering caller tensors and triggers stock_fallback.
    ov_unsafe = DeviceAotKernelOverride(
        local_kernel_key="k:fused:unsafe",
        op_family="fused_add_rmsnorm",
        definition="fused_add_rmsnorm",
        library_path=cubin,
        entrypoint="run",
        device_binary_path=cubin,
        launch_table_path=tmp_path / "lt.json",
        launch_table=_make_fused_table(certified=False),
    )
    reg = KernelDispatchRegistry()
    status = KernelLoadStatus(
        configured=True,
        loaded_kernel_keys=["k:fused:unsafe"],
        overrides={"k:fused:unsafe": ov_unsafe},
    )
    reg._status = status
    adapter = PluginDeviceLauncherAdapter(reg, status)
    fallback_calls: list[tuple[Any, ...]] = []
    wrapped_unsafe = adapter.build_inplace_callable(
        "k:fused:unsafe",
        stock_fallback=lambda *a: fallback_calls.append(a),
        backend=_SimFusedAddBackend(corrupt_when_aliased=True),
        torch_module=_CountingTorch(),
    )
    assert wrapped_unsafe is not None
    xu = _SimTensor([1.0, 2.0], (1, 2))
    ru = _SimTensor([3.0, 4.0], (1, 2))
    wrapped_unsafe(xu, ru, w, 1e-6)
    assert len(fallback_calls) == 1
    # Real caller tensors untouched by failed probe!
    assert xu.data == [1.0, 2.0]
    assert ru.data == [3.0, 4.0]
    assert wrapped_unsafe._gpustack_inplace_alias_state == {(0, 0): False}
    assert reg._stats["k:fused:unsafe"].runtime_fallbacks == 1

    # Direct load_inplace_callable raises _DeviceAotRuntimeFallback when probe fails.
    raw_unsafe = ov_unsafe.load_inplace_callable(
        backend=_SimFusedAddBackend(corrupt_when_aliased=True),
        torch_module=_CountingTorch(),
    )
    assert raw_unsafe is not None
    with pytest.raises(_DeviceAotRuntimeFallback, match="aliasing probe failed"):
        raw_unsafe(xu, ru, w, 1e-6)

    # 4. rmsnorm destination-passing (disjoint out) + true in-place (out is x) + overlap guard.
    torch_rms = _CountingTorch()
    ov_rms = DeviceAotKernelOverride(
        local_kernel_key="k:rms",
        op_family="rmsnorm",
        definition="rmsnorm",
        library_path=cubin,
        entrypoint="run",
        device_binary_path=cubin,
        launch_table_path=tmp_path / "lt.json",
        launch_table=_make_rms_table(certified=False),
    )
    fn_rms = ov_rms.load_inplace_callable(
        backend=_SimRmsNormBackend(), torch_module=torch_rms
    )
    assert fn_rms is not None
    xr = _SimTensor([2.0, 4.0], (1, 2))
    out_r = _SimTensor([0.0, 0.0], (1, 2))
    assert fn_rms(out_r, xr, w, 1e-6) is None
    assert out_r.data == [4.0, 2.0]
    assert torch_rms.empty_calls == 0  # disjoint destination-passing: 0 allocations!

    # Partial overlap between out and x fails closed!
    partial_out = _SimTensor([0.0, 0.0], (1, 2), ptr=xr.data_ptr() + 4)
    with pytest.raises(_DeviceAotShapeMismatch, match="LAUNCH_STORAGE_OVERLAP"):
        fn_rms(partial_out, xr, w, 1e-6)

    # True in-place (out is x): probes once, then 0 allocations on repeat calls.
    assert fn_rms(xr, xr, w, 1e-6) is None
    assert xr.data == [4.0, 2.0]
    assert torch_rms.empty_calls == 1
    assert fn_rms(xr, xr, w, 1e-6) is None
    assert xr.data == [8.0, 1.0]
    assert torch_rms.empty_calls == 1

    # Unsupported rmsnorm (0->0) probe failure fails closed.
    fn_rms_bad = ov_rms.load_inplace_callable(
        backend=_SimRmsNormBackend(corrupt_when_aliased=True),
        torch_module=_CountingTorch(),
    )
    assert fn_rms_bad is not None
    xr_safe = _SimTensor([5.0, 6.0], (1, 2))
    with pytest.raises(_DeviceAotRuntimeFallback, match="aliasing probe failed"):
        fn_rms_bad(xr_safe, xr_safe, w, 1e-6)
    assert xr_safe.data == [5.0, 6.0]

    # 5. Unsupported op family returns None cleanly.
    ov_other = DeviceAotKernelOverride(
        local_kernel_key="k:gemm",
        op_family="moe_grouped_gemm",
        definition="moe_grouped_gemm",
        library_path=cubin,
        entrypoint="run",
        device_binary_path=cubin,
        launch_table_path=tmp_path / "lt.json",
        launch_table=_make_rms_table(certified=True),
    )
    assert ov_other.load_inplace_callable(backend=_SimRmsNormBackend()) is None
    status.overrides["k:gemm"] = ov_other
    assert adapter.build_inplace_callable("k:gemm") is None

    # 6. Blocker #1: 1D/3D rank, cross-tensor shape, hidden_size, device-match/CPU, and strict-contiguity guards.
    ov_guarded = DeviceAotKernelOverride(
        local_kernel_key="k:fused:guard",
        op_family="fused_add_rmsnorm",
        definition="fused_add_rmsnorm",
        library_path=cubin,
        entrypoint="run",
        const_axes={"hidden_size": 2},
        device_binary_path=cubin,
        launch_table_path=tmp_path / "lt.json",
        launch_table=_make_fused_table(certified=True),
    )
    fn_guard = ov_guarded.load_inplace_callable(
        backend=_SimFusedAddBackend(), torch_module=_CountingTorch()
    )
    assert fn_guard is not None
    # 1D x rejected
    with pytest.raises(_DeviceAotShapeMismatch, match="2D tensor"):
        fn_guard(_SimTensor([1.0, 2.0], (2,)), _SimTensor([1.0, 2.0], (2,)), w, 1e-6)
    # 3D x rejected
    with pytest.raises(_DeviceAotShapeMismatch, match="2D tensor"):
        fn_guard(
            _SimTensor([1.0] * 4, (1, 2, 2)),
            _SimTensor([1.0] * 4, (1, 2, 2)),
            w,
            1e-6,
        )
    # Mismatched residual shape rejected
    with pytest.raises(_DeviceAotShapeMismatch, match="residual shape"):
        fn_guard(
            _SimTensor([1.0, 2.0], (1, 2)),
            _SimTensor([1.0, 2.0, 3.0, 4.0], (2, 2)),
            w,
            1e-6,
        )
    # Mismatched weight shape rejected
    with pytest.raises(_DeviceAotShapeMismatch, match="weight shape"):
        fn_guard(
            _SimTensor([1.0, 2.0], (1, 2)),
            _SimTensor([1.0, 2.0], (1, 2)),
            _SimTensor([1.0, 2.0, 3.0], (3,)),
            1e-6,
        )
    # Mismatched const_axes hidden_size rejected
    with pytest.raises(_DeviceAotShapeMismatch, match="const_axes hidden_size"):
        fn_guard(
            _SimTensor([1.0, 2.0, 3.0, 4.0], (1, 4)),
            _SimTensor([1.0, 2.0, 3.0, 4.0], (1, 4)),
            _SimTensor([1.0, 2.0, 3.0, 4.0], (4,)),
            1e-6,
        )
    # CPU tensor rejected
    with pytest.raises(_DeviceAotShapeMismatch, match="GPU device"):
        fn_guard(
            _SimTensor([1.0, 2.0], (1, 2), device="cpu"),
            _SimTensor([1.0, 2.0], (1, 2), device="cpu"),
            _SimTensor([1.0, 2.0], (2,), device="cpu"),
            1e-6,
        )
    # Peer GPU mismatch (cuda:0 vs cuda:1) rejected
    with pytest.raises(_DeviceAotShapeMismatch, match="device mismatch"):
        fn_guard(
            _SimTensor([1.0, 2.0], (1, 2), device="cuda:0"),
            _SimTensor([1.0, 2.0], (1, 2), device="cuda:1"),
            _SimTensor([1.0, 2.0], (2,), device="cuda:0"),
            1e-6,
        )
    # Non-contiguous tensor rejected
    with pytest.raises(_DeviceAotShapeMismatch, match="strictly contiguous"):
        fn_guard(
            _SimTensor([1.0, 2.0, 3.0, 4.0], (2, 2), strides=(4, 1)),
            _SimTensor([1.0, 2.0, 3.0, 4.0], (2, 2)),
            w,
            1e-6,
        )

    # Same guards on rmsnorm destination-passing callable
    ov_rms_guard = DeviceAotKernelOverride(
        local_kernel_key="k:rms:guard",
        op_family="rmsnorm",
        definition="rmsnorm",
        library_path=cubin,
        entrypoint="run",
        const_axes={"hidden_size": 2},
        device_binary_path=cubin,
        launch_table_path=tmp_path / "lt.json",
        launch_table=_make_rms_table(certified=True),
    )
    fn_rms_guard = ov_rms_guard.load_inplace_callable(
        backend=_SimRmsNormBackend(), torch_module=_CountingTorch()
    )
    assert fn_rms_guard is not None
    with pytest.raises(_DeviceAotShapeMismatch, match="out shape"):
        fn_rms_guard(
            _SimTensor([0.0] * 4, (2, 2)),
            _SimTensor([1.0, 2.0], (1, 2)),
            w,
            1e-6,
        )
    with pytest.raises(_DeviceAotShapeMismatch, match="strictly contiguous"):
        fn_rms_guard(
            _SimTensor([0.0] * 4, (2, 2), strides=(1, 2)),
            _SimTensor([1.0] * 4, (2, 2)),
            w,
            1e-6,
        )

    # 7. Nit #7: first-call uncertified load_inplace_callable during CUDA Graph capture
    # must NOT call .clone() or torch.equal(), must fall back cleanly, and subsequent eager
    # call must certify & run in-place.
    cap_torch = _CountingTorch(capturing=True)
    ov_cap = DeviceAotKernelOverride(
        local_kernel_key="k:fused:cap",
        op_family="fused_add_rmsnorm",
        definition="fused_add_rmsnorm",
        library_path=cubin,
        entrypoint="run",
        device_binary_path=cubin,
        launch_table_path=tmp_path / "lt.json",
        launch_table=_make_fused_table(certified=False),
    )
    fn_cap = ov_cap.load_inplace_callable(
        backend=_SimFusedAddBackend(), torch_module=cap_torch
    )
    assert fn_cap is not None
    clones_before = _SimTensor.clone_calls
    x_cap = _SimTensor([1.0, 2.0], (1, 2))
    r_cap = _SimTensor([3.0, 4.0], (1, 2))
    with pytest.raises(_DeviceAotRuntimeFallback, match="capture/compile"):
        fn_cap(x_cap, r_cap, w, 1e-6)
    assert _SimTensor.clone_calls == clones_before
    assert cap_torch.equal_calls == 0
    assert cap_torch.empty_calls == 0
    assert fn_cap._gpustack_inplace_alias_state == {}
    # Caller tensors untouched during aborted capture call.
    assert x_cap.data == [1.0, 2.0] and r_cap.data == [3.0, 4.0]

    # Subsequent eager call certifies once and succeeds in-place!
    cap_torch.capturing = False
    assert fn_cap(x_cap, r_cap, w, 1e-6) is None
    assert fn_cap._gpustack_inplace_alias_state == {(0, 0): True}
    assert r_cap.data == [4.0, 6.0]
    assert x_cap.data == [8.0, 3.0]

    # 8. Major #2: PluginDeviceLauncherAdapter.get_key_telemetry exposes all 7 counters.
    telem_reg = KernelDispatchRegistry()
    telem_status = KernelLoadStatus(
        configured=True,
        loaded_kernel_keys=["k:fused:cert"],
        overrides={"k:fused:cert": ov_cert},
    )
    telem_reg._status = telem_status
    telem_status.dispatch_stats = telem_reg._stats
    telem_status.path_counters = telem_reg._path_counters
    telem_adapter = PluginDeviceLauncherAdapter(telem_reg, telem_status)
    telem_reg.record_execution_hit("k:fused:cert", compiled=True)
    telem_reg.record_execution_hit("k:fused:cert", compiled=False)
    telem_reg.record_shape_mismatch("k:fused:cert")
    telem_reg.record_runtime_fallback("k:fused:cert")
    telem_reg.record_slow_path_bind_trigger("k:fused:cert")
    telem = telem_adapter.get_key_telemetry("k:fused:cert")
    assert telem == {
        "forged_executions": 2,
        "compiled_hits": 1,
        "graph_replay_hits": 0,
        "runtime_fallbacks": 1,
        "shape_mismatches": 1,
        "fast_path_hits": 1,  # from ov_cert._path_counters
        "slow_path_bind_triggers": 1,
    }

    # 9. Cross-PR addendum: LAUNCH_NO_BUCKET passthrough in build_callable / build_inplace_callable
    # increments shape_mismatches without incrementing runtime_fallbacks!
    capped_lt = LaunchTable(
        schema_version="gpustack-kernel-launch/v1",
        source_dsl="triton",
        architecture="sm_90a",
        min_driver_version="550.0",
        toolkit_version="12.6",
        max_workspace_bytes=0,
        inplace_aliasing_certified=True,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(name="x", dtype="fp32", min_align_bytes=4),
                TensorBinding(name="weight", dtype="fp32", min_align_bytes=4),
            ),
            outputs=(TensorBinding(name="y", dtype="fp32", min_align_bytes=4),),
            scalars=(ScalarBinding(name="eps", kind="f32"),),
        ),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=4,
                kernel_symbol="rms_small",
                grid_expr=("num_tokens", "1", "1"),
                block_dims=(64, 1, 1),
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="input_ptr:1"),
                    KernelParamSpec(offset=16, size=8, source="output_ptr:0"),
                    KernelParamSpec(offset=24, size=4, source="scalar:eps"),
                ),
            ),
        ),
    )
    ov_capped = DeviceAotKernelOverride(
        local_kernel_key="k:rms:capped",
        op_family="rmsnorm",
        definition="rmsnorm",
        library_path=cubin,
        entrypoint="run",
        device_binary_path=cubin,
        launch_table_path=tmp_path / "lt.json",
        launch_table=capped_lt,
    )
    cap_reg = KernelDispatchRegistry()
    cap_status = KernelLoadStatus(
        configured=True,
        loaded_kernel_keys=["k:rms:capped"],
        overrides={"k:rms:capped": ov_capped},
    )
    cap_reg._status = cap_status
    cap_status.dispatch_stats = cap_reg._stats
    cap_status.path_counters = cap_reg._path_counters
    cap_adapter = PluginDeviceLauncherAdapter(cap_reg, cap_status)
    no_bucket_fallbacks: list[str] = []
    cap_callable = cap_adapter.build_callable(
        "k:rms:capped",
        stock_fallback=lambda *_a: no_bucket_fallbacks.append("callable") or "ok",
        backend=_SimRmsNormBackend(),
        torch_module=_CountingTorch(),
    )
    cap_inplace = cap_adapter.build_inplace_callable(
        "k:rms:capped",
        stock_fallback=lambda *_a: no_bucket_fallbacks.append("inplace"),
        backend=_SimRmsNormBackend(),
        torch_module=_CountingTorch(),
    )
    assert cap_inplace is not None
    # num_tokens=8 exceeds bucket max_inclusive=4 -> LAUNCH_NO_BUCKET passthrough!
    big_x = _SimTensor([1.0] * 16, (8, 2))
    big_out = _SimTensor([0.0] * 16, (8, 2))
    assert cap_callable(big_x, w, 1e-6) == "ok"
    cap_inplace(big_out, big_x, w, 1e-6)
    assert no_bucket_fallbacks == ["callable", "inplace"]
    cap_telem = cap_adapter.get_key_telemetry("k:rms:capped")
    assert cap_telem["shape_mismatches"] == 2
    assert cap_telem["runtime_fallbacks"] == 0


def test_plugin_collect_post_deploy_diagnostics_single_multi_rank_and_fail_open(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """collect_post_deploy_diagnostics wires through plugin_host, kernel_loader, and runtime_config."""
    import asyncio
    import hashlib
    import json
    import types

    from gpustack_engine_sentinel.device_launcher import (
        AbiBinding,
        KernelParamSpec,
        LaunchBucket,
        LaunchTable,
        TensorBinding,
    )
    from gpustack_engine_sentinel.kernel_loader import (
        ARTIFACT_FORMAT_DEVICE_AOT,
        ENV_KERNEL_ENABLE_DEVICE_AOT,
        KernelDispatchRegistry,
        aggregate_kernel_reports,
        get_process_kernel_registry,
        get_process_kernel_report,
        install_plugin_dispatch,
        reset_process_kernel_registry,
    )
    from gpustack_engine_sentinel.latch import BootLatch
    from gpustack_engine_sentinel.plugin_host import (
        PLUGIN_CHECKSUMS_FILENAME,
        PLUGIN_MANIFEST_FILENAME,
        load_engine_plugin,
    )
    from gpustack_engine_sentinel.probe import ProbeManager, format_local_kernel_key
    from gpustack_engine_sentinel.protocol import (
        DISPATCH_MANIFEST_V2_SCHEMA_VERSION,
        ENV_KERNEL_ARTIFACT_DIR,
        FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
        OPTIONAL_ENGINE_PLUGIN_METHODS,
        EnginePluginLoadError,
    )
    from gpustack_engine_sentinel.server import SentinelControlPlane

    assert "collect_post_deploy_diagnostics" in OPTIONAL_ENGINE_PLUGIN_METHODS

    def _stage_diag_plugin(
        root: Path,
        pkg_name: str,
        extra_code: str,
        *,
        optional_methods: list[str] | None = None,
    ) -> Path:
        pkg_dir = root / "python" / pkg_name
        pkg_dir.mkdir(parents=True, exist_ok=True)
        init_b = b'"""diag plugin"""\n'
        entry_src = (
            "def discover_and_probe(ctx, budget): return {'capture_units': []}\n"
            "def build_stock_callable(cu): return lambda *a, **kw: a[0]\n"
            "def generate_inputs(cu, axes, **kw): return ((), {})\n"
            "def install_dispatch(ctx, manifest, adapter):\n"
            "    return {'tag': 'diag-handle', 'ctx_role': (ctx or {}).get('role', 'worker')}\n"
            + extra_code
        ).encode()
        (pkg_dir / "__init__.py").write_bytes(init_b)
        (pkg_dir / "entry.py").write_bytes(entry_src)
        ih = hashlib.sha256(init_b).hexdigest()
        eh = hashlib.sha256(entry_src).hexdigest()
        spec_obj: dict[str, Any] = {
            "protocolVersion": FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
            "entrypoint": f"{pkg_name}.entry",
            "methods": [
                "discover_and_probe",
                "build_stock_callable",
                "generate_inputs",
                "install_dispatch",
            ],
            "checksums": {
                f"python/{pkg_name}/__init__.py": f"sha256:{ih}",
                f"python/{pkg_name}/entry.py": f"sha256:{eh}",
            },
        }
        if optional_methods is not None:
            spec_obj["optionalMethods"] = optional_methods
        pm = root / PLUGIN_MANIFEST_FILENAME
        pm.write_text(
            json.dumps(
                {
                    "apiVersion": "forger.example.io/v1alpha1",
                    "kind": "ForgeEnginePlugin",
                    "spec": spec_obj,
                }
            ),
            encoding="utf-8",
        )
        (root / PLUGIN_CHECKSUMS_FILENAME).write_text(
            f"{ih}  python/{pkg_name}/__init__.py\n"
            f"{eh}  python/{pkg_name}/entry.py\n"
            f"{hashlib.sha256(pm.read_bytes()).hexdigest()}  {PLUGIN_MANIFEST_FILENAME}\n",
            encoding="utf-8",
        )
        return root

    # 1. plugin_host binds optional collect_post_deploy_diagnostics, allows omission, fails closed if declared-missing.
    legacy_p = load_engine_plugin(
        _stage_diag_plugin(tmp_path / "p_legacy", "p_legacy", "")
    )
    assert legacy_p is not None
    assert legacy_p.collect_post_deploy_diagnostics is None

    with pytest.raises(EnginePluginLoadError) as exc_missing:
        load_engine_plugin(
            _stage_diag_plugin(
                tmp_path / "p_decl_miss",
                "p_decl_miss",
                "",
                optional_methods=["collect_post_deploy_diagnostics"],
            )
        )
    assert exc_missing.value.code == "missing_methods"

    active_p = load_engine_plugin(
        _stage_diag_plugin(
            tmp_path / "p_active",
            "p_active",
            "def collect_post_deploy_diagnostics(handle, engine_ctx=None):\n"
            "    return {\n"
            "        'installed_hooks': 3,\n"
            "        'avg_dispatch_us': 1.25,\n"
            "        'inplace_active': True,\n"
            "        'handle_tag': handle['tag'],\n"
            "        'ctx_role': (engine_ctx or {}).get('role', 'none'),\n"
            "        'nan_metric': float('nan'),\n"
            "    }\n",
            optional_methods=["collect_post_deploy_diagnostics"],
        )
    )
    assert active_p is not None
    assert callable(active_p.collect_post_deploy_diagnostics)

    # 2. Single-rank end-to-end: manifest -> install_plugin_dispatch -> get_process_kernel_report -> runtime_config.
    reset_process_kernel_registry()
    monkeypatch.setenv(ENV_KERNEL_ENABLE_DEVICE_AOT, "true")
    art_dir = tmp_path / "diag_art"
    bin_rel = "k/a.cubin"
    lt_rel = "k/lt.json"
    (art_dir / bin_rel).parent.mkdir(parents=True)
    bin_bytes = b"\x7fELF-diag"
    lt = LaunchTable(
        schema_version="gpustack-kernel-launch/v1",
        source_dsl="triton",
        architecture="sm_90a",
        min_driver_version="550.0",
        toolkit_version="12.6",
        max_workspace_bytes=0,
        abi_binding=AbiBinding(
            inputs=(TensorBinding(name="x", dtype="fp32", min_align_bytes=4),),
            outputs=(TensorBinding(name="y", dtype="fp32", min_align_bytes=4),),
        ),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=None,
                kernel_symbol="k0",
                grid_expr=("1", "1", "1"),
                block_dims=(32, 1, 1),
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="output_ptr:0"),
                ),
            ),
        ),
    )
    lt_text = lt.to_json()
    (art_dir / bin_rel).write_bytes(bin_bytes)
    (art_dir / lt_rel).write_text(lt_text, encoding="utf-8")
    bin_sha = f"sha256:{hashlib.sha256(bin_bytes).hexdigest()}"
    lt_sha = f"sha256:{hashlib.sha256(lt_text.encode()).hexdigest()}"
    kkey = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="rmsnorm",
        const_axes={"hidden_size": 128},
        input_dtypes=["float32"],
        output_dtypes=["float32"],
    )
    (art_dir / "dispatch-manifest.json").write_text(
        json.dumps(
            {
                "schemaVersion": DISPATCH_MANIFEST_V2_SCHEMA_VERSION,
                "compatibility": {
                    "engine": "vLLM",
                    "engineVersion": "0.8.5",
                    "manufacturer": "nvidia",
                    "architecture": "sm_90a",
                },
                "checksums": {bin_rel: bin_sha, lt_rel: lt_sha},
                "entries": [
                    {
                        "localKernelKey": kkey,
                        "artifactFormat": ARTIFACT_FORMAT_DEVICE_AOT,
                        "deviceArtifact": {
                            "sourceDsl": "triton",
                            "deviceBinaryPath": bin_rel,
                            "deviceBinarySha256": bin_sha,
                            "launchTablePath": lt_rel,
                            "launchTableSha256": lt_sha,
                            "maxWorkspaceBytes": 0,
                        },
                    }
                ],
            }
        ),
        encoding="utf-8",
    )
    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(art_dir))
    reg = get_process_kernel_registry()
    reg.set_worker_identity(rank=0, worker_boot_id="diag-boot-0")
    reg.load_from_env(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
        force=True,
    )
    reg.record_fast_path_hit(kkey)
    reg.record_fast_path_hit(kkey)
    install_plugin_dispatch({"role": "tp0"}, plugin=active_p)

    report = get_process_kernel_report(engine="vLLM")
    diag = report["plugin_post_deploy_diagnostics"]
    assert diag["installed_hooks"] == 3
    assert diag["avg_dispatch_us"] == 1.25
    assert diag["inplace_active"] is True
    assert diag["handle_tag"] == "diag-handle"
    assert diag["ctx_role"] == "tp0"
    assert diag["nan_metric"] is None
    # Schema-clean: sentinel must NOT inject undocumented dispatch_path_counters or by_rank!
    assert "dispatch_path_counters" not in diag
    assert "by_rank" not in diag
    assert report["worker_ranks"][0]["plugin_post_deploy_diagnostics"] == diag
    assert reg.get_path_counters(kkey)[kkey] == {
        "fast_path_hits": 2,
        "slow_path_bind_triggers": 0,
    }

    class _SingleRankBackend:
        engine = "vllm"

        async def check_live(self) -> tuple[bool, bool, str | None]:
            return True, False, None

        async def get_runtime_config(self) -> dict[str, Any]:
            return {
                "membership_epoch": 1,
                "supported_fields": [],
                "unsupported_fields": [],
                "boot_defaults": {},
                "ranks": [],
                "values": {},
            }

        async def apply_runtime_config(self, _req: dict[str, Any]) -> dict[str, Any]:
            return await self.get_runtime_config()

    latch = BootLatch(require_ack=False)
    plane = SentinelControlPlane(
        backend=_SingleRankBackend(),
        latch=latch,
        probe_manager=ProbeManager(
            backend=_SingleRankBackend(),
            latch=latch,
            staging_root=tmp_path / "probe_single",
            sweep_on_init=False,
        ),
    )
    status_code, rc_single = asyncio.run(plane.handle_get_runtime_config())
    assert status_code == 200
    assert rc_single["plugin_post_deploy_diagnostics"]["installed_hooks"] == 3
    assert "dispatch_path_counters" not in rc_single["plugin_post_deploy_diagnostics"]
    # JSON serialization safety check (NaN sanitized to None).
    json.dumps(rc_single, allow_nan=False)

    # 3. Multi-rank aggregation sums int counters, averages floats, deduplicates dict/str warnings,
    # keeps top-level schema clean (no by_rank), preserves per-rank on worker_ranks, and deduplicates same worker_boot_id.
    r0 = {
        "worker_boot_id": "boot-r0",
        "rank": 0,
        "loaded_kernel_keys": [kkey],
        "dispatch_manifest_digest": "sha256:" + ("a" * 64),
        "kernel_dispatch_stats": {
            kkey: {"applicable_invocations": 10, "compiled_hits": 10}
        },
        "plugin_post_deploy_diagnostics": {
            "installed_hooks": 4,
            "avg_dispatch_us": 1.0,
            "inplace_active": True,
            "mode": "inplace",
            "warnings": [
                "minor_warn",
                {"code": "W_ALIAS", "message": "fallback on bucket 1"},
            ],
        },
    }
    r1 = {
        "worker_boot_id": "boot-r1",
        "rank": 1,
        "loaded_kernel_keys": [kkey],
        "dispatch_manifest_digest": "sha256:" + ("a" * 64),
        "kernel_dispatch_stats": {
            kkey: {"applicable_invocations": 20, "compiled_hits": 20}
        },
        "plugin_post_deploy_diagnostics": {
            "installed_hooks": 4,
            "avg_dispatch_us": 3.0,
            "inplace_active": True,
            "mode": "inplace",
            "warnings": [
                "minor_warn",
                {"message": "fallback on bucket 1", "code": "W_ALIAS"},
                {"code": "W_RANK1", "message": "rank1 only"},
            ],
        },
    }
    agg = aggregate_kernel_reports([r0, r1])
    agg_diag = agg["plugin_post_deploy_diagnostics"]
    assert agg_diag["installed_hooks"] == 8
    assert agg_diag["avg_dispatch_us"] == 2.0
    assert agg_diag["inplace_active"] is True
    assert agg_diag["mode"] == "inplace"
    assert "by_rank" not in agg_diag
    assert agg_diag["warnings"] == [
        "minor_warn",
        "W_ALIAS: fallback on bucket 1",
        "W_RANK1: rank1 only",
    ]
    assert len(agg["worker_ranks"]) == 2
    assert (
        agg["worker_ranks"][0]["plugin_post_deploy_diagnostics"]["avg_dispatch_us"]
        == 1.0
    )
    assert (
        agg["worker_ranks"][1]["plugin_post_deploy_diagnostics"]["avg_dispatch_us"]
        == 3.0
    )

    # Re-polling boot-r0 with monotonic update MUST NOT double-count boot-r1 or boot-r0!
    r0_updated = dict(r0)
    r0_updated["plugin_post_deploy_diagnostics"] = {
        "installed_hooks": 4,
        "avg_dispatch_us": 2.0,
        "inplace_active": True,
        "mode": "inplace",
        "warnings": ["minor_warn"],
    }
    agg2 = aggregate_kernel_reports([agg, r0_updated])
    assert agg2["plugin_post_deploy_diagnostics"]["installed_hooks"] == 8
    assert agg2["plugin_post_deploy_diagnostics"]["avg_dispatch_us"] == 2.5

    # Multi-rank SentinelControlPlane runtime_config exposure via worker_ranks.
    class _MultiRankBackend:
        engine = "vllm"

        async def check_live(self) -> tuple[bool, bool, str | None]:
            return True, False, None

        async def get_runtime_config(self) -> dict[str, Any]:
            return {
                "membership_epoch": 1,
                "supported_fields": [],
                "unsupported_fields": [],
                "boot_defaults": {},
                "ranks": [r0, r1],
                "values": {},
                "loaded_kernel_keys": [kkey],
                "worker_ranks": agg["worker_ranks"],
            }

        async def apply_runtime_config(self, _req: dict[str, Any]) -> dict[str, Any]:
            return await self.get_runtime_config()

    multi_plane = SentinelControlPlane(
        backend=_MultiRankBackend(),
        latch=BootLatch(require_ack=False),
        probe_manager=ProbeManager(
            backend=_MultiRankBackend(),
            latch=BootLatch(require_ack=False),
            staging_root=tmp_path / "probe_multi",
            sweep_on_init=False,
        ),
    )
    sc_m, rc_multi = asyncio.run(multi_plane.handle_get_runtime_config())
    assert sc_m == 200
    assert rc_multi["plugin_post_deploy_diagnostics"]["installed_hooks"] == 8
    assert rc_multi["plugin_post_deploy_diagnostics"]["avg_dispatch_us"] == 2.0
    assert "by_rank" not in rc_multi["plugin_post_deploy_diagnostics"]
    assert len(rc_multi["worker_ranks"]) == 2
    assert (
        rc_multi["worker_ranks"][1]["plugin_post_deploy_diagnostics"]["avg_dispatch_us"]
        == 3.0
    )

    # 3b. Major #3 & Minor #6: vLLM utility/hooks & SGLang hooks forward plugin_post_deploy_diagnostics,
    # and _sanitize_diagnostic_value enforces key/list/string bounds.
    from gpustack_engine_sentinel.kernel_loader import _sanitize_diagnostic_value
    from gpustack_engine_sentinel.sglang.hooks import (
        STATE_NAMESPACE_KEY,
        SGLangSentinelBackend,
    )
    from gpustack_engine_sentinel.vllm.hooks import VLLMSentinelBackend
    from gpustack_engine_sentinel.vllm.utility import (
        _enrich_worker_report,
        _has_kernel_report_fields,
    )

    bounded = _sanitize_diagnostic_value(
        {
            **{f"k{i}": i for i in range(200)},
            "long_list": list(range(100)),
            "long_str": "a" * 2048,
        }
    )
    assert len(bounded) == 128
    bounded_shapes = _sanitize_diagnostic_value(
        {
            "long_list": list(range(100)),
            "long_str": "x" * 2048,
            "warnings": [{"code": f"W{i}", "message": "m" * 300} for i in range(40)],
        }
    )
    assert len(bounded_shapes["long_list"]) == 64
    assert len(bounded_shapes["long_str"]) == 1024
    assert len(bounded_shapes["warnings"]) == 32
    assert all(
        isinstance(item, str) and len(item) == 256
        for item in bounded_shapes["warnings"]
    )

    # Additive Rev 2 post-deploy diagnostic fields survive sanitization and multi-rank merge,
    # while prototype-pollution keys and control characters are stripped.
    from gpustack_engine_sentinel.kernel_loader import (
        _merge_diagnostic_dicts_across_ranks,
    )

    rev2_sanitized = _sanitize_diagnostic_value(
        {
            "executionModeByKey": {
                "k1": "graph_capture_only",
                "k2": "graph_and_eager",
                "__proto__": "evil",
            },
            "compileRangeSplitEndpoints": [24, 256],
            "nonGraphPassthroughsByKey": {"k1": 5},
            "compilerFusionsPreservedCount": 3,
            "measuredHostDispatchUs": 64,
            "__proto__": {"polluted": True},
            "constructor": "bad",
            "ctrl\x00key": "val\x1b[31m\n",
            "warnings": [
                "warn\x00with\nctrl\x7f",
                {"code": "W\x07_1", "message": "bad\x1b\rline"},
            ],
        }
    )
    assert rev2_sanitized["executionModeByKey"] == {
        "k1": "graph_capture_only",
        "k2": "graph_and_eager",
    }
    assert rev2_sanitized["compileRangeSplitEndpoints"] == [24, 256]
    assert rev2_sanitized["nonGraphPassthroughsByKey"] == {"k1": 5}
    assert rev2_sanitized["compilerFusionsPreservedCount"] == 3
    assert rev2_sanitized["measuredHostDispatchUs"] == 64
    assert "__proto__" not in rev2_sanitized
    assert "constructor" not in rev2_sanitized
    assert rev2_sanitized["warnings"] == ["warnwithctrl", "W_1: badline"]

    rev2_merged = _merge_diagnostic_dicts_across_ranks(
        [
            rev2_sanitized,
            {
                "executionModeByKey": {
                    "k1": "graph_capture_only",
                    "k2": "graph_and_eager",
                },
                "compileRangeSplitEndpoints": [24, 256],
                "nonGraphPassthroughsByKey": {"k1": 7},
                "compilerFusionsPreservedCount": 2,
                "measuredHostDispatchUs": 66,
            },
        ]
    )
    assert rev2_merged["nonGraphPassthroughsByKey"] == {"k1": 12}
    assert rev2_merged["compilerFusionsPreservedCount"] == 5
    assert rev2_merged["measuredHostDispatchUs"] == 65.0
    assert rev2_merged["compileRangeSplitEndpoints"] == [24, 256]

    assert _has_kernel_report_fields({"plugin_post_deploy_diagnostics": {"ok": True}})
    enriched = _enrich_worker_report(
        types.SimpleNamespace(rank=0, _gpustack_worker_boot_id="vllm-wb-0"),
        {
            "loaded_kernel_keys": [kkey],
            "plugin_post_deploy_diagnostics": {"installed_hooks": 5},
        },
    )
    assert enriched["worker_ranks"][0]["plugin_post_deploy_diagnostics"] == {
        "installed_hooks": 5
    }
    vllm_kfields = VLLMSentinelBackend._extract_rank_kernel_fields(enriched)
    assert vllm_kfields["plugin_post_deploy_diagnostics"] == {"installed_hooks": 5}

    class _FakeSglTm:
        is_pause = False
        gracefully_exit = False
        server_status = "Healthy"

        async def get_internal_state(self) -> list[dict[str, Any]]:
            return [
                {
                    STATE_NAMESPACE_KEY: {
                        "rank_id": 0,
                        "boot_id": "sgl-diag-0",
                        "worker_boot_id": "sgl-diag-0",
                        "membership_epoch": 1,
                        "applied_digest": "d1",
                        "supported_fields": [],
                        "unsupported_fields": [],
                        "boot_defaults": {},
                        "values": {},
                        "loaded_kernel_keys": [kkey],
                        "plugin_post_deploy_diagnostics": {
                            "installed_hooks": 2,
                            "avg_dispatch_us": 1.5,
                        },
                    }
                }
            ]

    sgl_backend = SGLangSentinelBackend(
        types.SimpleNamespace(
            _global_state=types.SimpleNamespace(tokenizer_manager=_FakeSglTm())
        )
    )
    sgl_state = asyncio.run(sgl_backend.get_runtime_config())
    assert sgl_state["plugin_post_deploy_diagnostics"] == {
        "installed_hooks": 2,
        "avg_dispatch_us": 1.5,
    }
    assert sgl_state["ranks"][0]["plugin_post_deploy_diagnostics"] == {
        "installed_hooks": 2,
        "avg_dispatch_us": 1.5,
    }

    # 4. Fail-open: legacy plugin without method AND broken plugin raising exception never break serving.
    broken_p = types.SimpleNamespace(
        install_dispatch=lambda *_a: {"h": 1},
        collect_post_deploy_diagnostics=lambda *_a: (_ for _ in ()).throw(
            RuntimeError("plugin diag exploded")
        ),
    )
    local_reg = KernelDispatchRegistry()
    assert local_reg.collect_plugin_post_deploy_diagnostics(plugin=legacy_p) == {}
    assert (
        local_reg.collect_plugin_post_deploy_diagnostics(
            plugin=broken_p,  # type: ignore[arg-type]
            handle={"h": 1},
        )
        == {}
    )

    reset_process_kernel_registry()
    reg_clean = get_process_kernel_registry()
    reg_clean.set_worker_identity(rank=0, worker_boot_id="legacy-boot-0")
    reg_clean.load_from_env(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
        force=True,
    )
    install_plugin_dispatch({"role": "tp0"}, plugin=legacy_p)
    legacy_report = get_process_kernel_report(engine="vLLM")
    assert "plugin_post_deploy_diagnostics" not in legacy_report
    sc_leg, rc_leg = asyncio.run(plane.handle_get_runtime_config())
    assert sc_leg == 200
    assert "plugin_post_deploy_diagnostics" not in rc_leg
    reset_process_kernel_registry()
