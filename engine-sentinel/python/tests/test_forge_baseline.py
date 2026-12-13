"""Tests for pre-runner fail-open clean-engine forge_baseline generator."""

from __future__ import annotations

import json
import types
from pathlib import Path
from typing import Any

from gpustack_engine_sentinel import forge_baseline as fb
from gpustack_engine_sentinel.probe import format_local_kernel_key
from gpustack_engine_sentinel.protocol import (
    CAPTURE_UNIT_SCHEMA_VERSION,
    FORGE_BASELINE_SCHEMA_VERSION,
)


def _setup_input_dir(tmp_path: Path) -> tuple[Path, str]:
    in_dir = tmp_path / "input"
    (in_dir / "definitions").mkdir(parents=True)
    (in_dir / "workloads").mkdir(parents=True)
    (in_dir / "capture-units").mkdir(parents=True)

    key = format_local_kernel_key(
        engine="vllm",
        engine_version="0.34.0",
        manufacturer="nvidia",
        arch="sm_89",
        op_family="rmsnorm",
        const_axes={"hidden_size": 4096},
        input_dtypes=["bfloat16"],
        output_dtypes=["bfloat16"],
    )
    cu = {
        "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
        "captureId": "cap_rmsnorm_4096",
        "kind": "custom_op",
        "localKernelKey": key,
        "targetOp": "vllm._custom_ops.rms_norm",
    }
    req = {
        "schemaVersion": "gpustack-forge-request/v1",
        "engine": "vllm",
        "engineVersion": "0.34.0",
        "manufacturer": "nvidia",
        "architecture": "sm_89",
        "targetKernelKeys": [key],
        "minSpeedupRatio": 1.05,
        "atol": 1e-2,
        "rtol": 1e-2,
        "captureUnits": [cu],
    }
    (in_dir / "forge-request.json").write_text(json.dumps(req), encoding="utf-8")
    (in_dir / "definitions" / "rmsnorm.json").write_text(
        json.dumps({"name": "rmsnorm", "local_kernel_key": key}),
        encoding="utf-8",
    )
    wl_lines = [
        json.dumps(
            {
                "uuid": "wl-1",
                "definition": "rmsnorm",
                "local_kernel_key": key,
                "axes": {"num_tokens": 1},
                "inputs": {"x": {"type": "random"}},
                "observed_duration_us": 2.1,
                "call_count": 4,
            }
        ),
        json.dumps(
            {
                "uuid": "wl-128",
                "definition": "rmsnorm",
                "local_kernel_key": key,
                "axes": {"num_tokens": 128},
                "inputs": {"x": {"type": "random"}},
                "observed_duration_us": 0.0,
                "call_count": 0,
            }
        ),
    ]
    (in_dir / "workloads" / "rmsnorm.jsonl").write_text(
        "\n".join(wl_lines) + "\n", encoding="utf-8"
    )
    return in_dir, key


def test_forge_baseline_measures_all_buckets_records_source_and_cleans_scratch(
    tmp_path: Path,
) -> None:
    in_dir, key = _setup_input_dir(tmp_path)
    out_file = tmp_path / "baseline" / "engine-baselines.json"
    scratch = (
        str(tmp_path / "fb-triton"),
        str(tmp_path / "fb-inductor"),
        str(tmp_path / "fb-cache"),
    )

    def _stock_op(x: Any) -> Any:
        return x

    _stock_op.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]
    _stock_op.__gpustack_baseline_detail__ = "vllm._custom_ops.rms_norm"  # type: ignore[attr-defined]

    class _FakePlugin:
        def build_stock_callable(self, _cu: dict[str, Any]) -> Any:
            return _stock_op

        def generate_inputs(
            self,
            _cu: dict[str, Any],
            bucket_axes: dict[str, Any],
            **_kwargs: Any,
        ) -> list[Any]:
            return [[bucket_axes.get("num_tokens", 1)]]

    class _FakeEvent:
        def __init__(self, enable_timing: bool = False) -> None:
            del enable_timing

        def record(self) -> None:
            return None

        def synchronize(self) -> None:
            return None

        def elapsed_time(self, _other: Any) -> float:
            return 0.0025

    fake_torch = types.SimpleNamespace(
        cuda=types.SimpleNamespace(
            is_available=lambda: True,
            synchronize=lambda: None,
            Event=_FakeEvent,
        )
    )
    report = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=out_file,
        timeout_seconds=30.0,
        warmup_iters=1,
        bench_iters=2,
        plugin=_FakePlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
    )
    assert report["schemaVersion"] == FORGE_BASELINE_SCHEMA_VERSION
    assert report["status"] == "ok"
    assert len(report["entries"]) == 1
    entry = report["entries"][0]
    assert entry["localKernelKey"] == key
    assert entry["status"] == "ok"
    assert entry["baselineSource"] == "engine_native"
    assert entry["baselineDetail"] == "vllm._custom_ops.rms_norm"
    assert [b["bucketKey"] for b in entry["buckets"]] == [
        "num_tokens=1",
        "num_tokens=128",
    ]
    assert all(b["latencyUs"] >= 0.0 for b in entry["buckets"])

    # File written atomically and isolated scratch directories cleaned before exit.
    on_disk = json.loads(out_file.read_text(encoding="utf-8"))
    assert on_disk["status"] == "ok"
    for sdir in scratch:
        assert not Path(sdir).exists()


def test_forge_baseline_fail_open_exit_zero_on_plugin_error_or_missing_plugin(
    tmp_path: Path, monkeypatch: Any
) -> None:
    in_dir, _key = _setup_input_dir(tmp_path)
    out_file = tmp_path / "baseline" / "engine-baselines.json"
    monkeypatch.setattr(fb, "load_engine_plugin", lambda: None)
    rc = fb.main(
        [
            "--input-dir",
            str(in_dir),
            "--output-path",
            str(out_file),
            "--timeout-seconds",
            "10",
        ]
    )
    assert rc == 0
    on_disk = json.loads(out_file.read_text(encoding="utf-8"))
    assert on_disk["schemaVersion"] == FORGE_BASELINE_SCHEMA_VERSION
    assert on_disk["status"] == "degraded"
    assert "ENGINE_PLUGIN_REQUIRED" in on_disk["error"]


def test_forge_baseline_rejects_pytorch_fallback_unattributed_and_handles_timeout(
    tmp_path: Path, monkeypatch: Any
) -> None:
    in_dir, key = _setup_input_dir(tmp_path)
    scratch = (
        str(tmp_path / "fb2-triton"),
        str(tmp_path / "fb2-inductor"),
        str(tmp_path / "fb2-cache"),
    )

    class _FakeEvent:
        def __init__(self, enable_timing: bool = False) -> None:
            del enable_timing

        def record(self) -> None:
            return None

        def synchronize(self) -> None:
            return None

        def elapsed_time(self, _other: Any) -> float:
            return 0.002

    fake_torch = types.SimpleNamespace(
        cuda=types.SimpleNamespace(
            is_available=lambda: True,
            synchronize=lambda: None,
            Event=_FakeEvent,
        )
    )

    # 1. Explicit pytorch_fallback fails closed per entry (fail-open degraded report).
    def _fallback_op(x: Any) -> Any:
        return x

    _fallback_op.__gpustack_baseline_source__ = "pytorch_fallback"  # type: ignore[attr-defined]
    _fallback_op.__gpustack_baseline_detail__ = "eager fallback"  # type: ignore[attr-defined]

    class _FallbackPlugin:
        def build_stock_callable(self, _cu: dict[str, Any]) -> Any:
            return _fallback_op

        def generate_inputs(
            self, _cu: dict[str, Any], axes: dict[str, Any], **_kw: Any
        ) -> list[Any]:
            return [[axes.get("num_tokens", 1)]]

    out_fb = tmp_path / "out_fallback.json"
    rep_fb = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=out_fb,
        plugin=_FallbackPlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
        require_engine_native_baseline=False,
    )
    assert rep_fb["status"] == "degraded"
    assert rep_fb["entries"][0]["localKernelKey"] == key
    assert rep_fb["entries"][0]["status"] == "failed"
    assert rep_fb["entries"][0]["baselineSource"] == "pytorch_fallback"
    assert "PYTORCH_FALLBACK_BASELINE_REJECTED" in rep_fb["entries"][0]["error"]

    # 2. Unattributed callable rejected when require_engine_native_baseline=True.
    class _UnattribPlugin:
        def build_stock_callable(self, _cu: dict[str, Any]) -> Any:
            return lambda x: x

        def generate_inputs(
            self, _cu: dict[str, Any], axes: dict[str, Any], **_kw: Any
        ) -> list[Any]:
            return [[axes.get("num_tokens", 1)]]

    out_un = tmp_path / "out_unattrib.json"
    rep_un = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=out_un,
        plugin=_UnattribPlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
        require_engine_native_baseline=True,
    )
    assert rep_un["status"] == "degraded"
    assert rep_un["entries"][0]["status"] == "failed"
    assert "PYTORCH_FALLBACK_BASELINE_REJECTED" in rep_un["entries"][0]["error"]

    # 3. Wall-clock timeout degrades cleanly without raising.
    def _native_op(x: Any) -> Any:
        return x

    _native_op.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]

    class _NativePlugin:
        def build_stock_callable(self, _cu: dict[str, Any]) -> Any:
            return _native_op

        def generate_inputs(
            self, _cu: dict[str, Any], axes: dict[str, Any], **_kw: Any
        ) -> list[Any]:
            return [[axes.get("num_tokens", 1)]]

    ticks = iter([100.0, 100.0, 100.0, 200.0, 200.0, 200.0])
    monkeypatch.setattr(fb.time, "monotonic", lambda: next(ticks, 200.0))
    out_to = tmp_path / "out_timeout.json"
    rep_to = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=out_to,
        timeout_seconds=5.0,
        warmup_iters=1,
        bench_iters=1,
        plugin=_NativePlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
        require_engine_native_baseline=True,
    )
    assert rep_to["status"] == "degraded"
    assert rep_to["entries"][0]["status"] in ("degraded", "failed")
