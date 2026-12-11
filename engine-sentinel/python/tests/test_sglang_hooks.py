"""Tests for SGLang rank-0 on-demand probe snapshot sidecar and zero runtime_config bloat."""

from __future__ import annotations

import asyncio
import json
import os
import types
import uuid
from pathlib import Path
from typing import Any

import pytest

from gpustack_engine_sentinel.protocol import ENV_PROBE_SHM_DIR
from gpustack_engine_sentinel.sglang import hooks as sglang_hooks


class _FakeTensor:
    def __init__(self, shape: tuple[int, ...], dtype: str) -> None:
        self.shape = shape
        self.dtype = dtype


class _FakeLayer:
    def __init__(self) -> None:
        self.num_experts = 64
        self._parameters = {
            "weight": _FakeTensor((64, 1024, 2048), "torch.float8_e4m3fn")
        }
        self._buffers = {"weight_scale_inv": _FakeTensor((64, 8, 16), "torch.float32")}


class _FakeModel:
    def named_modules(self) -> list[tuple[str, Any]]:
        return [("layer0", _FakeLayer())]


class _UpdateRejected(ValueError):
    pass


class _UpdateHandler:
    def __init__(self, dry_run_fn: Any, apply_fn: Any) -> None:
        self.dry_run_fn = dry_run_fn
        self.apply_fn = apply_fn


def _make_patched_internal_state_controller(scheduler: Any) -> Any:
    class _Controller:
        def __init__(self, sched: Any) -> None:
            self.scheduler = sched

        def get_internal_state(self, _recv_req: Any) -> Any:
            return types.SimpleNamespace(internal_state={})

        def _update_handlers(self) -> dict[str, Any]:
            return {}

    fake_mod = types.SimpleNamespace(
        SchedulerInternalStateController=_Controller,
        _UpdateHandler=_UpdateHandler,
        UpdateRejected=_UpdateRejected,
    )
    sglang_hooks.patch_sglang_internal_state_module(fake_mod)
    return _Controller(scheduler)


def test_sglang_probe_snapshot_rank0_writes_sidecar_and_get_internal_state_stays_lean(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    shm_root = tmp_path / "shm"
    probe_id = str(uuid.uuid4())
    probe_dir = shm_root / probe_id
    probe_dir.mkdir(mode=0o700, parents=True)
    os.chmod(probe_dir, 0o700)
    monkeypatch.setenv(ENV_PROBE_SHM_DIR, str(shm_root))

    scheduler = types.SimpleNamespace(
        tp_rank=0,
        dp_rank=0,
        pp_rank=0,
        tp_worker=types.SimpleNamespace(
            model_runner=types.SimpleNamespace(
                model=_FakeModel(),
                model_config=types.SimpleNamespace(
                    dtype="torch.bfloat16",
                    hf_config={"quantization_config": {"quant_method": "fp8"}},
                ),
                server_args=types.SimpleNamespace(tp_size=1),
            )
        ),
    )
    ctrl = _make_patched_internal_state_controller(scheduler)

    # get_internal_state (polled by /gpustack/v1/runtime_config) must NOT contain live_modules or fx_graphs.
    state_out = ctrl.get_internal_state(None)
    sentinel_state = state_out.internal_state[sglang_hooks.STATE_NAMESPACE_KEY]
    assert "live_modules" not in sentinel_state
    assert "fx_graphs" not in sentinel_state
    assert "raw_model_metadata" not in sentinel_state

    handler = ctrl._update_handlers()[sglang_hooks.PROBE_SNAPSHOT_BUNDLE_KEY]
    handler.dry_run_fn(sglang_hooks.PROBE_SNAPSHOT_BUNDLE_KEY, {"probe_id": probe_id})
    handler.apply_fn(sglang_hooks.PROBE_SNAPSHOT_BUNDLE_KEY, {"probe_id": probe_id})

    snap_file = probe_dir / sglang_hooks.RANK0_WORKER_SNAPSHOT_FILE
    assert snap_file.is_file()
    snap = json.loads(snap_file.read_text(encoding="utf-8"))
    raw_meta = snap["raw_model_metadata"]
    assert raw_meta["model_class"] == "_FakeModel"
    assert raw_meta["live_modules"][0]["weight_dtypes"]["weight"] == "float8_e4m3fn"
    assert raw_meta["live_modules"][0]["weight_dtypes"]["weight_scale_inv"] == "float32"
    assert snap["fx_graphs"] == []


def test_sglang_probe_snapshot_skips_nonzero_rank_and_rejects_traversal_or_symlink(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    shm_root = tmp_path / "shm"
    probe_id = str(uuid.uuid4())
    probe_dir = shm_root / probe_id
    probe_dir.mkdir(mode=0o700, parents=True)
    os.chmod(probe_dir, 0o700)
    monkeypatch.setenv(ENV_PROBE_SHM_DIR, str(shm_root))

    # Non-zero rank must be a strict no-op.
    sched_rank1 = types.SimpleNamespace(tp_rank=1, dp_rank=0, pp_rank=0)
    ctrl1 = _make_patched_internal_state_controller(sched_rank1)
    handler1 = ctrl1._update_handlers()[sglang_hooks.PROBE_SNAPSHOT_BUNDLE_KEY]
    handler1.apply_fn(sglang_hooks.PROBE_SNAPSHOT_BUNDLE_KEY, {"probe_id": probe_id})
    assert not (probe_dir / sglang_hooks.RANK0_WORKER_SNAPSHOT_FILE).exists()

    # Path traversal probe_id must be rejected at dry-run.
    sched_rank0 = types.SimpleNamespace(tp_rank=0, dp_rank=0, pp_rank=0)
    ctrl0 = _make_patched_internal_state_controller(sched_rank0)
    handler0 = ctrl0._update_handlers()[sglang_hooks.PROBE_SNAPSHOT_BUNDLE_KEY]
    with pytest.raises(_UpdateRejected):
        handler0.dry_run_fn(
            sglang_hooks.PROBE_SNAPSHOT_BUNDLE_KEY, {"probe_id": "../escape"}
        )

    # Symlink probe directory must be refused cleanly without writing through it.
    real_outside = tmp_path / "outside"
    real_outside.mkdir(mode=0o700)
    sym_id = str(uuid.uuid4())
    (shm_root / sym_id).symlink_to(real_outside)
    handler0.apply_fn(sglang_hooks.PROBE_SNAPSHOT_BUNDLE_KEY, {"probe_id": sym_id})
    assert not (real_outside / sglang_hooks.RANK0_WORKER_SNAPSHOT_FILE).exists()


def test_sglang_collect_probe_merges_gpu_snapshot_and_degrades_cleanly_without_set_state(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    shm_root = tmp_path / "shm"
    probe_id = str(uuid.uuid4())
    probe_dir = shm_root / probe_id
    probe_dir.mkdir(mode=0o700, parents=True)
    os.chmod(probe_dir, 0o700)
    monkeypatch.setenv(ENV_PROBE_SHM_DIR, str(shm_root))

    trace_path = probe_dir / "rank-0-TP-0.trace.json"
    trace_path.write_text(
        json.dumps(
            {
                "traceEvents": [
                    {
                        "ph": "X",
                        "cat": "kernel",
                        "name": "sgl_rmsnorm",
                        "ts": 10.0,
                        "dur": 4.2,
                    }
                ]
            }
        ),
        encoding="utf-8",
    )

    scheduler = types.SimpleNamespace(
        tp_rank=0,
        dp_rank=0,
        pp_rank=0,
        tp_worker=types.SimpleNamespace(
            model_runner=types.SimpleNamespace(
                model=_FakeModel(),
                model_config=types.SimpleNamespace(dtype="torch.bfloat16"),
                server_args=types.SimpleNamespace(tp_size=2),
            )
        ),
    )
    ctrl = _make_patched_internal_state_controller(scheduler)
    handler = ctrl._update_handlers()[sglang_hooks.PROBE_SNAPSHOT_BUNDLE_KEY]

    class _FakeTM:
        is_profiling = False
        model_config = types.SimpleNamespace(dtype="torch.bfloat16")
        server_args = types.SimpleNamespace(tp_size=2)

        async def start_profile(self, **_kwargs: Any) -> None:
            return None

        async def set_internal_state(self, req: Any) -> list[bool]:
            bundle = req.server_args[sglang_hooks.PROBE_SNAPSHOT_BUNDLE_KEY]
            handler.dry_run_fn(sglang_hooks.PROBE_SNAPSHOT_BUNDLE_KEY, bundle)
            handler.apply_fn(sglang_hooks.PROBE_SNAPSHOT_BUNDLE_KEY, bundle)
            return [True]

    http_mod = types.SimpleNamespace(
        _global_state=types.SimpleNamespace(tokenizer_manager=_FakeTM())
    )
    backend = sglang_hooks.SGLangSentinelBackend(http_mod)
    monkeypatch.setattr(
        backend,
        "_make_set_req",
        lambda server_args: types.SimpleNamespace(server_args=server_args),
    )

    async def _run() -> None:
        await backend.start_probe(
            {"probe_id": probe_id, "output_dir": str(probe_dir), "steps": 4}
        )
        res = await backend.collect_probe({"probe_id": probe_id})
        assert res["status"] == "completed"
        raw_probe = res["raw_probe"]
        assert raw_probe["raw_model_metadata"]["model_class"] == "_FakeModel"
        assert len(raw_probe["raw_model_metadata"]["live_modules"]) == 1
        assert raw_probe["fx_graphs"] == []
        assert not probe_dir.exists()

    asyncio.run(_run())

    # Graceful degradation when TokenizerManager lacks set_internal_state.
    probe_id2 = str(uuid.uuid4())
    probe_dir2 = shm_root / probe_id2
    probe_dir2.mkdir(mode=0o700, parents=True)
    os.chmod(probe_dir2, 0o700)
    (probe_dir2 / "rank-0-TP-0.trace.json").write_text(
        json.dumps({"traceEvents": []}), encoding="utf-8"
    )
    tm_no_set = types.SimpleNamespace(
        is_profiling=False,
        model_config=types.SimpleNamespace(dtype="torch.bfloat16"),
        server_args=types.SimpleNamespace(tp_size=1),
        start_profile=lambda **_kw: None,
    )
    backend2 = sglang_hooks.SGLangSentinelBackend(
        types.SimpleNamespace(
            _global_state=types.SimpleNamespace(tokenizer_manager=tm_no_set)
        )
    )

    async def _run2() -> None:
        await backend2.start_probe(
            {"probe_id": probe_id2, "output_dir": str(probe_dir2), "steps": 4}
        )
        res2 = await backend2.collect_probe({"probe_id": probe_id2})
        assert res2["status"] == "completed"
        assert res2["raw_probe"]["fx_graphs"] == []

    asyncio.run(_run2())
