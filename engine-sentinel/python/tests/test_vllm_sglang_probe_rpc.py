"""Tests for generic vLLM and SGLang rank-0 worker probe RPC bridges."""

from __future__ import annotations

import asyncio
import hashlib
import json
from pathlib import Path
from types import SimpleNamespace
from typing import Any

import pytest

from gpustack_engine_sentinel.plugin_host import (
    PLUGIN_CHECKSUMS_FILENAME,
    PLUGIN_MANIFEST_FILENAME,
    reset_process_plugin_state,
)
from gpustack_engine_sentinel.protocol import (
    ENV_FORGE_ENGINE_PLUGIN_DIR,
    FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
    SentinelError,
    UnsupportedEngineVersionError,
)
from gpustack_engine_sentinel.sglang import hooks as sglang_hooks
from gpustack_engine_sentinel.vllm.hooks import VLLMSentinelBackend
from gpustack_engine_sentinel.vllm.utility import attach_engine_core_utility


def _sha256_hex(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def _stage_probe_plugin(
    root: Path,
    *,
    pkg_name: str,
    include_worker_probe_rpc: bool = True,
) -> Path:
    root.mkdir(parents=True, exist_ok=True)
    pkg_dir = root / "python" / pkg_name
    pkg_dir.mkdir(parents=True, exist_ok=True)
    init_bytes = b'"""Test probe plugin."""\n'
    code = """
calls = []

def discover_and_probe(engine_ctx, budget):
    return {"capture_units": []}

def build_stock_callable(capture_unit):
    return lambda *args, **kwargs: args[0]

def generate_inputs(capture_unit, bucket_axes, *, stress_profile=None, device=None, seed=0):
    return ((), {})

def install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter):
    return {"installed": True}
""".lstrip()
    if include_worker_probe_rpc:
        code += """
def worker_probe_rpc(worker, engine, op, payload):
    calls.append((worker, engine, op, dict(payload)))
    if payload.get("force_error"):
        return {
            "ok": False,
            "error_code": payload["force_error"],
            "message": f"forced {payload['force_error']}",
        }
    return {
        "ok": True,
        "status": "completed" if op == "probe_collect" else ("aborted" if op == "probe_abort" else "running"),
        "engine": engine,
        "op": op,
        "worker_id": getattr(worker, "worker_id", None),
        "probe_id": payload.get("probe_id"),
        "saw_rpc_id": "rpc_id" in payload,
    }
"""
    entry_bytes = code.encode("utf-8")
    (pkg_dir / "__init__.py").write_bytes(init_bytes)
    (pkg_dir / "entry.py").write_bytes(entry_bytes)

    rel_init = f"python/{pkg_name}/__init__.py"
    rel_entry = f"python/{pkg_name}/entry.py"
    init_hex = _sha256_hex(init_bytes)
    entry_hex = _sha256_hex(entry_bytes)
    spec: dict[str, Any] = {
        "protocolVersion": FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
        "entrypoint": f"{pkg_name}.entry",
        "methods": [
            "discover_and_probe",
            "build_stock_callable",
            "generate_inputs",
            "install_dispatch",
        ],
        "checksums": {
            rel_init: f"sha256:{init_hex}",
            rel_entry: f"sha256:{entry_hex}",
        },
    }
    if include_worker_probe_rpc:
        spec["optionalMethods"] = ["worker_probe_rpc"]
    manifest_doc = {
        "apiVersion": "forger.example.io/v1alpha1",
        "kind": "ForgeEnginePlugin",
        "metadata": {"name": pkg_name, "version": "1.0.0"},
        "spec": spec,
    }
    manifest_path = root / PLUGIN_MANIFEST_FILENAME
    manifest_path.write_text(
        json.dumps(manifest_doc, indent=2) + "\n", encoding="utf-8"
    )
    cs_lines = [
        f"{init_hex}  {rel_init}",
        f"{entry_hex}  {rel_entry}",
        f"{_sha256_hex(manifest_path.read_bytes())}  {PLUGIN_MANIFEST_FILENAME}",
    ]
    (root / PLUGIN_CHECKSUMS_FILENAME).write_text(
        "\n".join(cs_lines) + "\n", encoding="utf-8"
    )
    return root


class _FakeVLLMWorker:
    def __init__(self, rank: int, worker_id: str) -> None:
        self.rank = rank
        self.worker_id = worker_id

    def execute_model(self) -> None:
        return None


class _FakeVLLMModelExecutor:
    def __init__(
        self, workers: list[_FakeVLLMWorker], *, support_unique_reply_rank: bool = True
    ) -> None:
        self.workers = workers
        self._support_unique_reply_rank = support_unique_reply_rank

    def collective_rpc(self, fn: Any, args: tuple[Any, ...] = (), **kwargs: Any) -> Any:
        if "unique_reply_rank" in kwargs and not self._support_unique_reply_rank:
            raise TypeError("unique_reply_rank unsupported")
        results = [fn(w, *args) for w in self.workers]
        if "unique_reply_rank" in kwargs:
            return results[kwargs["unique_reply_rank"]]
        return results


class _FakeVLLMEngineCore:
    def __init__(
        self,
        dp_rank: int,
        workers: list[_FakeVLLMWorker],
        *,
        support_unique_reply_rank: bool = True,
    ) -> None:
        self.vllm_config = SimpleNamespace(
            parallel_config=SimpleNamespace(
                data_parallel_rank=dp_rank,
                data_parallel_index=dp_rank,
                data_parallel_size=2,
                tensor_parallel_size=len(workers),
            ),
            scheduler_config=SimpleNamespace(),
            model_config=SimpleNamespace(max_model_len=4096),
        )
        self.scheduler = SimpleNamespace(
            scheduler_config=self.vllm_config.scheduler_config
        )
        self.model_executor = _FakeVLLMModelExecutor(
            workers, support_unique_reply_rank=support_unique_reply_rank
        )


class _FakeVLLMMultiRankClient:
    def __init__(self, cores: list[_FakeVLLMEngineCore]) -> None:
        self.cores = cores
        self.core_engines = [i.to_bytes(2, "little") for i in range(len(cores))]
        self.resources = SimpleNamespace(engine_dead=False)

    async def call_utility_all_async(self, method: str, *args: Any) -> list[Any]:
        return [getattr(core, method)(*args) for core in self.cores]


def test_vllm_backend_probe_rpc_delegates_to_plugin_on_rank0_only(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    attach_engine_core_utility(_FakeVLLMEngineCore)

    # Intentionally place TP rank 1 before rank 0 with unique_reply_rank unsupported to verify non-skipped selection.
    w0_tp1 = _FakeVLLMWorker(rank=1, worker_id="dp0-tp1")
    w0_tp0 = _FakeVLLMWorker(rank=0, worker_id="dp0-tp0")
    w1_tp0 = _FakeVLLMWorker(rank=0, worker_id="dp1-tp0")

    core0 = _FakeVLLMEngineCore(0, [w0_tp1, w0_tp0], support_unique_reply_rank=False)
    core1 = _FakeVLLMEngineCore(1, [w1_tp0])
    mp_client = _FakeVLLMMultiRankClient([core1, core0])
    backend = VLLMSentinelBackend()
    backend.bind(
        SimpleNamespace(engine_core=mp_client), SimpleNamespace(), SimpleNamespace()
    )

    reset_process_plugin_state()
    try:
        # 1. Missing plugin -> HTTP 503 engine_plugin_required.
        monkeypatch.delenv(ENV_FORGE_ENGINE_PLUGIN_DIR, raising=False)
        with pytest.raises(SentinelError) as exc_missing:
            asyncio.run(backend.start_probe({"probe_id": "p-vllm-0", "steps": 4}))
        assert exc_missing.value.status_code == 503
        assert exc_missing.value.error_code == "engine_plugin_required"

        # 2. Plugin lacking worker_probe_rpc -> HTTP 422 unsupported_engine_version.
        no_rpc_dir = _stage_probe_plugin(
            tmp_path / "vllm_no_rpc",
            pkg_name="vllm_no_rpc_plugin",
            include_worker_probe_rpc=False,
        )
        monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(no_rpc_dir))
        with pytest.raises(UnsupportedEngineVersionError):
            asyncio.run(backend.start_probe({"probe_id": "p-vllm-1", "steps": 4}))

        # 3. Plugin with worker_probe_rpc handles start/collect/abort on DP=0 TP=0 only.
        rpc_dir = _stage_probe_plugin(
            tmp_path / "vllm_with_rpc",
            pkg_name="vllm_with_rpc_plugin",
            include_worker_probe_rpc=True,
        )
        monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(rpc_dir))

        start_res = asyncio.run(
            backend.start_probe({"probe_id": "p-vllm-2", "steps": 4})
        )
        collect_res = asyncio.run(backend.collect_probe({"probe_id": "p-vllm-2"}))
        abort_res = asyncio.run(backend.abort_probe({"probe_id": "p-vllm-2"}))

        assert start_res["ok"] is True
        assert start_res["status"] == "running"
        assert start_res["engine"] == "vllm"
        assert start_res["op"] == "probe_start"
        assert start_res["worker_id"] == "dp0-tp0"
        assert start_res["rank_id"] == 0

        assert collect_res["ok"] is True
        assert collect_res["status"] == "completed"
        assert collect_res["op"] == "probe_collect"
        assert collect_res["worker_id"] == "dp0-tp0"

        assert abort_res["ok"] is True
        assert abort_res["status"] == "aborted"
        assert abort_res["op"] == "probe_abort"
        assert abort_res["worker_id"] == "dp0-tp0"

        # 4. Structured error codes propagate with proper HTTP status.
        with pytest.raises(SentinelError) as exc_busy:
            asyncio.run(
                backend.start_probe(
                    {"probe_id": "p-vllm-busy", "force_error": "probe_in_progress"}
                )
            )
        assert exc_busy.value.status_code == 409
        assert exc_busy.value.error_code == "probe_in_progress"
    finally:
        reset_process_plugin_state()


class _UpdateRejected(ValueError):
    pass


class _UpdateHandler:
    def __init__(self, validate: Any, apply: Any) -> None:
        self.validate = validate
        self.apply = apply


def _make_patched_sglang_controller(scheduler: Any) -> Any:
    class _Controller:
        def __init__(self, sched: Any) -> None:
            self.scheduler = sched

        def get_internal_state(self, _recv_req: Any) -> Any:
            return SimpleNamespace(internal_state={})

        def set_internal_state(self, recv_req: Any) -> Any:
            handlers = self._update_handlers()
            try:
                for key, value in recv_req.server_args.items():
                    handler = handlers.get(key)
                    if handler is None:
                        raise _UpdateRejected(f"unsupported {key}")
                    handler.validate(key, value)
            except _UpdateRejected:
                return SimpleNamespace(updated=False)
            for key, value in recv_req.server_args.items():
                handlers[key].apply(key, value)
            return SimpleNamespace(updated=True)

        def _update_handlers(self) -> dict[str, Any]:
            return {}

    fake_mod = SimpleNamespace(
        SchedulerInternalStateController=_Controller,
        _UpdateHandler=_UpdateHandler,
        UpdateRejected=_UpdateRejected,
    )
    sglang_hooks.patch_sglang_internal_state_module(fake_mod)
    return _Controller(scheduler)


class _FakeSGLangTM:
    def __init__(self, controllers: list[Any]) -> None:
        self._controllers = controllers

    async def set_internal_state(self, req: Any) -> list[bool]:
        return [ctrl.set_internal_state(req).updated for ctrl in self._controllers]

    async def get_internal_state(self) -> list[dict[str, Any]]:
        return [
            ctrl.get_internal_state(None).internal_state for ctrl in self._controllers
        ]


def test_sglang_backend_probe_rpc_delegates_to_plugin_and_stays_clean_in_runtime_config(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    sched_dp1 = SimpleNamespace(
        dp_rank=1,
        tp_rank=0,
        pp_rank=0,
        tp_worker=SimpleNamespace(worker_id="sgl-dp1-tp0"),
    )
    sched_tp1 = SimpleNamespace(
        dp_rank=0,
        tp_rank=1,
        pp_rank=0,
        tp_worker=SimpleNamespace(worker_id="sgl-dp0-tp1"),
    )
    sched_rank0 = SimpleNamespace(
        dp_rank=0,
        tp_rank=0,
        pp_rank=0,
        tp_worker=SimpleNamespace(
            worker_id="sgl-dp0-tp0",
            model_runner=SimpleNamespace(model="fake-sglang-model"),
        ),
    )

    ctrl_dp1 = _make_patched_sglang_controller(sched_dp1)
    ctrl_tp1 = _make_patched_sglang_controller(sched_tp1)
    ctrl_rank0 = _make_patched_sglang_controller(sched_rank0)
    tm = _FakeSGLangTM([ctrl_dp1, ctrl_tp1, ctrl_rank0])
    http_mod = SimpleNamespace(_global_state=SimpleNamespace(tokenizer_manager=tm))
    backend = sglang_hooks.SGLangSentinelBackend(http_mod)
    monkeypatch.setattr(
        backend,
        "_make_set_req",
        lambda server_args: SimpleNamespace(server_args=server_args),
    )

    reset_process_plugin_state()
    try:
        # 1. Missing plugin -> HTTP 503 engine_plugin_required.
        monkeypatch.delenv(ENV_FORGE_ENGINE_PLUGIN_DIR, raising=False)
        with pytest.raises(SentinelError) as exc_missing:
            asyncio.run(backend.start_probe({"probe_id": "p-sgl-0", "steps": 4}))
        assert exc_missing.value.status_code == 503
        assert exc_missing.value.error_code == "engine_plugin_required"

        # 2. Plugin lacking worker_probe_rpc -> HTTP 422 unsupported_engine_version.
        no_rpc_dir = _stage_probe_plugin(
            tmp_path / "sglang_no_rpc",
            pkg_name="sglang_no_rpc_plugin",
            include_worker_probe_rpc=False,
        )
        monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(no_rpc_dir))
        with pytest.raises(UnsupportedEngineVersionError):
            asyncio.run(backend.start_probe({"probe_id": "p-sgl-1", "steps": 4}))

        # 3. Plugin with worker_probe_rpc executes on DP=0 TP=0 PP=0 tp_worker only,
        #    and internal rpc_id is stripped from payload passed to the plugin.
        rpc_dir = _stage_probe_plugin(
            tmp_path / "sglang_with_rpc",
            pkg_name="sglang_with_rpc_plugin",
            include_worker_probe_rpc=True,
        )
        monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(rpc_dir))

        start_res = asyncio.run(
            backend.start_probe({"probe_id": "p-sgl-2", "steps": 4})
        )
        collect_res = asyncio.run(backend.collect_probe({"probe_id": "p-sgl-2"}))
        abort_res = asyncio.run(backend.abort_probe({"probe_id": "p-sgl-2"}))

        assert start_res["ok"] is True
        assert start_res["status"] == "running"
        assert start_res["engine"] == "sglang"
        assert start_res["op"] == "probe_start"
        assert start_res["worker_id"] == "sgl-dp0-tp0"
        assert start_res["saw_rpc_id"] is False
        assert start_res["rank_id"] == 0

        assert collect_res["ok"] is True
        assert collect_res["status"] == "completed"
        assert collect_res["op"] == "probe_collect"
        assert collect_res["worker_id"] == "sgl-dp0-tp0"

        assert abort_res["ok"] is True
        assert abort_res["status"] == "aborted"
        assert abort_res["op"] == "probe_abort"
        assert abort_res["worker_id"] == "sgl-dp0-tp0"

        # 4. get_runtime_config does not expose probe_rpc_result or probe_rpc_id.
        tm_dp_only = _FakeSGLangTM([ctrl_dp1, ctrl_rank0])
        backend_cfg = sglang_hooks.SGLangSentinelBackend(
            SimpleNamespace(_global_state=SimpleNamespace(tokenizer_manager=tm_dp_only))
        )
        runtime_cfg = asyncio.run(backend_cfg.get_runtime_config())
        assert "probe_rpc_result" not in runtime_cfg
        assert "probe_rpc_id" not in runtime_cfg
        for rank in runtime_cfg["ranks"]:
            assert "probe_rpc_result" not in rank
            assert "probe_rpc_id" not in rank

        # 5. Stale probe RPC result expires after TTL so get_internal_state stays lean.
        rank0_state = sched_rank0._gpustack_sentinel_state
        rank0_state.last_probe_rpc_at -= (
            sglang_hooks._PROBE_RPC_RESULT_TTL_SECONDS + 1.0
        )
        state_out = ctrl_rank0.get_internal_state(None).internal_state[
            sglang_hooks.STATE_NAMESPACE_KEY
        ]
        assert "probe_rpc_result" not in state_out
        assert "probe_rpc_id" not in state_out

        # 6. Worker override hook works on tp_worker.
        sched_rank0.tp_worker._gpustack_plugin_probe_rpc = lambda op, payload: {
            "ok": True,
            "override": True,
            "op": op,
            "probe_id": payload.get("probe_id"),
        }
        override_res = asyncio.run(
            backend.collect_probe({"probe_id": "p-sgl-override"})
        )
        assert override_res["override"] is True
        assert override_res["op"] == "probe_collect"
        delattr(sched_rank0.tp_worker, "_gpustack_plugin_probe_rpc")

        # 7. Uninitialized or unsupported TokenizerManager raises UnsupportedEngineVersionError.
        backend_no_tm = sglang_hooks.SGLangSentinelBackend(
            SimpleNamespace(_global_state=SimpleNamespace(tokenizer_manager=None))
        )
        with pytest.raises(UnsupportedEngineVersionError):
            asyncio.run(backend_no_tm.start_probe({"probe_id": "p-sgl-none"}))

        backend_no_rpc = sglang_hooks.SGLangSentinelBackend(
            SimpleNamespace(
                _global_state=SimpleNamespace(tokenizer_manager=SimpleNamespace())
            )
        )
        with pytest.raises(UnsupportedEngineVersionError):
            asyncio.run(backend_no_rpc.start_probe({"probe_id": "p-sgl-norpc"}))
    finally:
        reset_process_plugin_state()
