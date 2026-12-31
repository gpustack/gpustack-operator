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


def test_forge_baseline_cold_l2_uses_clean_readonly_reduction_and_persisting_reset(
    tmp_path: Path,
) -> None:
    import contextlib

    in_dir, key = _setup_input_dir(tmp_path)
    out_file = tmp_path / "baseline" / "cold-l2-baselines.json"
    scratch = (
        str(tmp_path / "fb-cold-triton"),
        str(tmp_path / "fb-cold-inductor"),
        str(tmp_path / "fb-cold-cache"),
    )

    alloc_calls: list[tuple[int, int, tuple[int, ...], Any, Any]] = []
    sum_calls: list[tuple[Any, Any]] = []
    persisting_resets = [0]

    class _FlushBuf:
        def zero_(self) -> None:
            raise AssertionError("dirty zero_() L2 write-flush must never be called")

    def _fake_randint(
        low: int, high: int, shape: tuple[int, ...], *, dtype: Any, device: Any
    ) -> _FlushBuf:
        alloc_calls.append((low, high, shape, dtype, device))
        return _FlushBuf()

    def _fake_sum(buf: Any, dtype: Any = None) -> int:
        sum_calls.append((buf, dtype))
        return 42

    class _FakeGraph:
        def replay(self) -> None:
            return None

    @contextlib.contextmanager
    def _graph_ctx(_g: Any) -> Any:
        yield

    class _FakeEvent:
        def __init__(self, enable_timing: bool = False) -> None:
            del enable_timing

        def record(self) -> None:
            return None

        def synchronize(self) -> None:
            return None

        def elapsed_time(self, _other: Any) -> float:
            return 0.004

    def _stock_op(x: Any) -> Any:
        return x

    _stock_op.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]

    class _FakePlugin:
        def build_stock_callable(self, _cu: dict[str, Any]) -> Any:
            return _stock_op

        def generate_inputs(
            self, _cu: dict[str, Any], axes: dict[str, Any], **_kw: Any
        ) -> list[Any]:
            return [[axes.get("num_tokens", 1)]]

    fake_torch = types.SimpleNamespace(
        int32="int32",
        int64="int64",
        randint=_fake_randint,
        sum=_fake_sum,
        cuda=types.SimpleNamespace(
            is_available=lambda: True,
            synchronize=lambda: None,
            Event=_FakeEvent,
            CUDAGraph=_FakeGraph,
            graph=_graph_ctx,
            current_device=lambda: 0,
            get_device_properties=lambda _idx: types.SimpleNamespace(
                L2_cache_size=50 * 1024 * 1024
            ),
            cudart=lambda: types.SimpleNamespace(
                cudaCtxResetPersistingL2Cache=lambda: (
                    persisting_resets.__setitem__(0, persisting_resets[0] + 1) or 0
                )
            ),
        ),
    )

    rep = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=out_file,
        warmup_iters=1,
        bench_iters=2,
        plugin=_FakePlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
    )
    assert rep["status"] == "ok"
    assert rep["timingMode"] == "cold_l2_graph"
    assert rep["entries"][0]["localKernelKey"] == key
    assert len(alloc_calls) == 1
    low, high, shape, dt, dev = alloc_calls[0]
    assert (low, high, dt, dev) == (0x01010101, 0x7F7F7F7F, "int32", "cuda")
    assert shape == ((256 * 1024 * 1024) // 4,)
    assert len(sum_calls) == 4  # 2 buckets * 2 bench_iters
    assert all(dtype == "int64" for _, dtype in sum_calls)
    assert persisting_resets[0] == 4


def test_forge_baseline_default_iters_and_gpu_clock_wakeup_ordering(
    tmp_path: Path, monkeypatch: Any
) -> None:
    assert fb.DEFAULT_BASELINE_WARMUP_ITERS == 10
    assert fb.DEFAULT_BASELINE_BENCH_ITERS == 30

    in_dir, _key = _setup_input_dir(tmp_path)
    out_file = tmp_path / "baseline" / "wakeup-baselines.json"
    scratch = (
        str(tmp_path / "fb-wake-triton"),
        str(tmp_path / "fb-wake-inductor"),
        str(tmp_path / "fb-wake-cache"),
    )

    events: list[str] = []

    def _stock_op(x: Any) -> Any:
        events.append("ref_fn")
        return x

    _stock_op.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]

    class _FakePlugin:
        def build_stock_callable(self, _cu: dict[str, Any]) -> Any:
            return _stock_op

        def generate_inputs(
            self, _cu: dict[str, Any], axes: dict[str, Any], **_kw: Any
        ) -> list[Any]:
            return [[axes.get("num_tokens", 1)]]

    class _FakeEvent:
        def __init__(self, enable_timing: bool = False) -> None:
            del enable_timing

        def record(self) -> None:
            return None

        def synchronize(self) -> None:
            return None

        def elapsed_time(self, _other: Any) -> float:
            return 0.01

    matmul_calls = [0]
    sync_calls = [0]
    perf_ticks = iter([0.0, 0.02, 0.06, 0.06, 0.0, 0.03, 0.06, 0.06])

    def _fake_ones(
        shape: tuple[int, ...], *, device: str, dtype: Any = None
    ) -> tuple[tuple[int, ...], str, Any]:
        return (shape, device, dtype)

    def _fake_matmul(a: Any, b: Any) -> tuple[Any, Any]:
        events.append("wakeup_matmul")
        matmul_calls[0] += 1
        return (a, b)

    def _fake_sync() -> None:
        sync_calls[0] += 1

    fake_cuda_torch = types.SimpleNamespace(
        float16="float16",
        ones=_fake_ones,
        matmul=_fake_matmul,
        cuda=types.SimpleNamespace(
            is_available=lambda: True,
            synchronize=_fake_sync,
            Event=_FakeEvent,
        ),
    )

    monkeypatch.setattr(fb.fv.time, "perf_counter", lambda: next(perf_ticks, 1.0))
    rep = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=out_file,
        timeout_seconds=30.0,
        warmup_iters=1,
        bench_iters=1,
        plugin=_FakePlugin(),  # type: ignore[arg-type]
        torch_mod=fake_cuda_torch,
        scratch_dirs=scratch,
    )
    assert rep["status"] == "ok"
    assert matmul_calls[0] >= 2
    assert sync_calls[0] >= 2
    # Wakeup must run before the first ref_fn invocation.
    assert events[0] == "wakeup_matmul"
    assert events.index("wakeup_matmul") < events.index("ref_fn")

    # CLI main() forwards default 10/30 iters and respects --warmup-iters / --bench-iters / --timeout-seconds.
    captured_calls: list[dict[str, Any]] = []

    def _spy_run(**kwargs: Any) -> dict[str, Any]:
        captured_calls.append(kwargs)
        return {"status": "ok"}

    monkeypatch.setattr(fb, "run_forge_baseline", _spy_run)
    assert fb.main(["--input-dir", str(in_dir), "--output-path", str(out_file)]) == 0
    assert captured_calls[-1]["warmup_iters"] == 10
    assert captured_calls[-1]["bench_iters"] == 30
    assert captured_calls[-1]["timeout_seconds"] is None

    assert (
        fb.main(
            [
                "--input-dir",
                str(in_dir),
                "--output-path",
                str(out_file),
                "--warmup-iters",
                "4",
                "--bench-iters",
                "12",
                "--timeout-seconds",
                "15.5",
            ]
        )
        == 0
    )
    assert captured_calls[-1]["warmup_iters"] == 4
    assert captured_calls[-1]["bench_iters"] == 12
    assert captured_calls[-1]["timeout_seconds"] == 15.5


def test_run_gpu_clock_wakeup_noop_and_deadline_bounds(monkeypatch: Any) -> None:
    # 1. CPU device is a strict no-op.
    called = [0]
    cuda_mock = types.SimpleNamespace(
        float16="float16",
        ones=lambda *a, **kw: called.__setitem__(0, called[0] + 1),
        matmul=lambda a, b: called.__setitem__(0, called[0] + 1),
        cuda=types.SimpleNamespace(is_available=lambda: True, synchronize=lambda: None),
    )
    assert fb.fv.run_gpu_clock_wakeup(cuda_mock, device="cpu")["ran"] is False
    assert called[0] == 0

    # 2. Synthetic _FakeTensor torch module is a strict no-op even if device="cuda".
    fake_tensor_torch = types.SimpleNamespace(
        _FakeTensor=object,
        float16="float16",
        ones=lambda *a, **kw: called.__setitem__(0, called[0] + 1),
        matmul=lambda a, b: called.__setitem__(0, called[0] + 1),
        cuda=types.SimpleNamespace(is_available=lambda: True, synchronize=lambda: None),
    )
    assert fb.fv.run_gpu_clock_wakeup(fake_tensor_torch, device="cuda")["ran"] is False
    assert called[0] == 0

    # 3. Expired deadline_monotonic skips wakeup without running matmul.
    monkeypatch.setattr(fb.fv.time, "monotonic", lambda: 100.0)
    assert (
        fb.fv.run_gpu_clock_wakeup(cuda_mock, device="cuda", deadline_monotonic=99.0)[
            "ran"
        ]
        is False
    )
    assert called[0] == 0

    # 4. Remaining budget caps wakeup duration cleanly via clock_fn.
    clock_ticks = iter([0.0, 0.01, 0.02, 0.03, 0.05])
    res = fb.fv.run_gpu_clock_wakeup(
        cuda_mock,
        device="cuda",
        target_duration_ms=50.0,
        deadline_monotonic=100.1,  # 0.1s remaining -> 25% cap = 25ms
        clock_fn=lambda: next(clock_ticks, 0.1),
    )
    assert res["ran"] is True
    assert res["iterations"] == 3  # 0.0 -> 0.01 -> 0.02 -> 0.03 >= 0.025s
    assert res["elapsed_ms"] <= 50.0


def _setup_multi_key_input_dir(
    tmp_path: Path,
    key_specs: list[tuple[str, int, list[int]]],
) -> tuple[Path, list[str]]:
    in_dir = tmp_path / "input-multi"
    (in_dir / "definitions").mkdir(parents=True)
    (in_dir / "workloads").mkdir(parents=True)
    (in_dir / "capture-units").mkdir(parents=True)

    keys: list[str] = []
    capture_units: list[dict[str, Any]] = []
    for idx, (op_family, hidden_size, token_buckets) in enumerate(key_specs):
        key = format_local_kernel_key(
            engine="sglang",
            engine_version="1.0.1",
            manufacturer="nvidia",
            arch="sm_90",
            op_family=op_family,
            const_axes={"hidden_size": hidden_size},
            input_dtypes=["bfloat16"],
            output_dtypes=["bfloat16"],
        )
        def_name = f"{op_family}_{idx}"
        keys.append(key)
        capture_units.append(
            {
                "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
                "captureId": f"cap_{def_name}",
                "kind": "custom_op",
                "definition": def_name,
                "localKernelKey": key,
                "targetOp": f"sglang.ops.{def_name}",
            }
        )
        (in_dir / "definitions" / f"{def_name}.json").write_text(
            json.dumps({"name": def_name, "local_kernel_key": key}),
            encoding="utf-8",
        )
        wl_lines = [
            json.dumps(
                {
                    "uuid": f"wl-{def_name}-{tok}",
                    "definition": def_name,
                    "local_kernel_key": key,
                    "axes": {"num_tokens": tok},
                    "inputs": {"x": {"type": "random"}},
                    "observed_duration_us": 10.0,
                    "call_count": 4,
                }
            )
            for tok in token_buckets
        ]
        (in_dir / "workloads" / f"{def_name}.jsonl").write_text(
            "\n".join(wl_lines) + "\n", encoding="utf-8"
        )

    req = {
        "schemaVersion": "gpustack-forge-request/v1",
        "engine": "sglang",
        "engineVersion": "1.0.1",
        "manufacturer": "nvidia",
        "architecture": "sm_90",
        "targetKernelKeys": keys,
        "minSpeedupRatio": 1.05,
        "atol": 1e-2,
        "rtol": 1e-2,
        "captureUnits": capture_units,
    }
    (in_dir / "forge-request.json").write_text(json.dumps(req), encoding="utf-8")
    return in_dir, keys


def test_forge_baseline_runs_gpu_clock_wakeup_once_per_session(
    tmp_path: Path, monkeypatch: Any
) -> None:
    in_dir, keys = _setup_multi_key_input_dir(
        tmp_path,
        [
            ("moe_fused_block", 2048, [1, 8, 64]),
            ("moe_grouped_gemm", 1024, [1, 8, 64]),
        ],
    )
    out_file = tmp_path / "baseline" / "single-wakeup.json"
    scratch = (
        str(tmp_path / "fb-sw-triton"),
        str(tmp_path / "fb-sw-inductor"),
        str(tmp_path / "fb-sw-cache"),
    )

    events: list[str] = []
    wakeup_calls: list[dict[str, Any]] = []

    def _spy_wakeup(
        torch_mod: Any,
        *,
        device: str,
        deadline_monotonic: float | None = None,
        **kw: Any,
    ) -> dict[str, Any]:
        del torch_mod, kw
        events.append("wakeup")
        wakeup_calls.append({"device": device, "deadline": deadline_monotonic})
        return {"ran": True, "iterations": 1, "elapsed_ms": 50.0}

    monkeypatch.setattr(fb.fv, "run_gpu_clock_wakeup", _spy_wakeup)

    class _FakePlugin:
        def build_stock_callable(self, cu: dict[str, Any]) -> Any:
            cap_id = cu["captureId"]

            def _op(x: Any) -> Any:
                events.append(f"ref:{cap_id}")
                return x

            _op.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]
            return _op

        def generate_inputs(
            self, _cu: dict[str, Any], axes: dict[str, Any], **_kw: Any
        ) -> list[Any]:
            return [[axes.get("num_tokens", 1)]]

    class _FakeEvent:
        def __init__(self, enable_timing: bool = False) -> None:
            del enable_timing

        def record(self) -> None:
            return None

        def synchronize(self) -> None:
            return None

        def elapsed_time(self, _other: Any) -> float:
            return 0.02

    fake_torch = types.SimpleNamespace(
        cuda=types.SimpleNamespace(
            is_available=lambda: True,
            synchronize=lambda: None,
            Event=_FakeEvent,
        )
    )

    rep = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=out_file,
        timeout_seconds=180.0,
        warmup_iters=1,
        bench_iters=1,
        plugin=_FakePlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
    )
    assert rep["status"] == "ok"
    assert [entry["localKernelKey"] for entry in rep["entries"]] == keys
    assert all(len(entry["buckets"]) == 3 for entry in rep["entries"])
    # Wakeup runs once per session rather than once per bucket (6 buckets total).
    assert len(wakeup_calls) == 1
    assert wakeup_calls[0]["device"] == "cuda"
    assert events[0] == "wakeup"
    assert events.count("wakeup") == 1


def test_forge_baseline_per_key_fair_slicing_prevents_starvation(
    tmp_path: Path, monkeypatch: Any
) -> None:
    # Verify per-key deadline helper bounds for both large and tight budgets.
    assert fb._compute_key_deadline(100.0, 280.0, 8) == 125.0  # 25s cold-JIT floor
    assert fb._compute_key_deadline(100.0, 280.0, 2) == 190.0  # 180 / 2 = 90s share
    assert fb._compute_key_deadline(100.0, 130.0, 2) == 115.0  # capped at 50% of 30s
    assert fb._compute_key_deadline(100.0, 120.0, 2) == 110.0  # never starves key #2
    assert fb._compute_key_deadline(100.0, 150.0, 1) == 150.0  # last key gets all

    in_dir, keys = _setup_multi_key_input_dir(
        tmp_path,
        [
            ("moe_fused_block", 2048, [1, 8, 64]),
            ("moe_grouped_gemm", 1024, [1, 8]),
        ],
    )
    out_file = tmp_path / "baseline" / "fair-slice.json"
    scratch = (
        str(tmp_path / "fb-fs-triton"),
        str(tmp_path / "fb-fs-inductor"),
        str(tmp_path / "fb-fs-cache"),
    )

    clock = [1000.0]
    monkeypatch.setattr(fb.time, "monotonic", lambda: clock[0])
    monkeypatch.setattr(
        fb.fv,
        "run_gpu_clock_wakeup",
        lambda *a, **kw: {"ran": True, "iterations": 1, "elapsed_ms": 1.0},
    )

    slow_key, fast_key = keys

    class _SlowThenFastPlugin:
        def build_stock_callable(self, cu: dict[str, Any]) -> Any:
            is_slow = cu["localKernelKey"] == slow_key

            def _op(x: Any) -> Any:
                # Key #1 consumes 40s per invocation so it hits its 90s per-key slice
                # before exhausting the 180s session budget; key #2 stays fast.
                clock[0] += 40.0 if is_slow else 0.05
                return x

            _op.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]
            return _op

        def generate_inputs(
            self, _cu: dict[str, Any], axes: dict[str, Any], **_kw: Any
        ) -> list[Any]:
            return [[axes.get("num_tokens", 1)]]

    class _FakeEvent:
        def __init__(self, enable_timing: bool = False) -> None:
            del enable_timing

        def record(self) -> None:
            return None

        def synchronize(self) -> None:
            return None

        def elapsed_time(self, _other: Any) -> float:
            return 0.015

    fake_torch = types.SimpleNamespace(
        cuda=types.SimpleNamespace(
            is_available=lambda: True,
            synchronize=lambda: None,
            Event=_FakeEvent,
        )
    )

    rep = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=out_file,
        timeout_seconds=180.0,
        warmup_iters=1,
        bench_iters=1,
        plugin=_SlowThenFastPlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
    )
    assert rep["status"] == "degraded"
    assert len(rep["entries"]) == 2

    entry_slow, entry_fast = rep["entries"]
    assert entry_slow["localKernelKey"] == slow_key
    assert entry_slow["status"] == "degraded"
    assert any(b.get("error") == "baseline_timeout" for b in entry_slow["buckets"])
    assert any("latencyUs" in b for b in entry_slow["buckets"])

    # Key #2 must retain budget and measure all buckets cleanly without baseline_timeout.
    assert entry_fast["localKernelKey"] == fast_key
    assert entry_fast["status"] == "ok"
    assert [b["bucketKey"] for b in entry_fast["buckets"]] == [
        "num_tokens=1",
        "num_tokens=8",
    ]
    assert all("latencyUs" in b and "error" not in b for b in entry_fast["buckets"])


def test_forge_baseline_amortizes_cold_import_before_key_deadline(
    tmp_path: Path, monkeypatch: Any
) -> None:
    key_specs: list[tuple[str, int, list[int]]] = [
        ("moe_fused_block", 2048, [1, 2, 4, 8, 16, 32]),
        *[("moe_grouped_gemm", 1024 + i, [1, 8]) for i in range(7)],
    ]
    in_dir, keys = _setup_multi_key_input_dir(tmp_path, key_specs)
    out_file = tmp_path / "baseline" / "cold-import.json"
    scratch = (
        str(tmp_path / "fb-ci-triton"),
        str(tmp_path / "fb-ci-inductor"),
        str(tmp_path / "fb-ci-cache"),
    )

    clock = [1000.0]
    monkeypatch.setattr(fb.time, "monotonic", lambda: clock[0])
    monkeypatch.setattr(
        fb.fv,
        "run_gpu_clock_wakeup",
        lambda *a, **kw: {"ran": True, "iterations": 1, "elapsed_ms": 1.0},
    )

    key0 = keys[0]
    imported = [False]

    class _ColdImportPlugin:
        def build_stock_callable(self, cu: dict[str, Any]) -> Any:
            if cu["localKernelKey"] == key0 and not imported[0]:
                imported[0] = True
                # Simulate >25s one-time cold engine import (exceeds 25s per-key floor).
                clock[0] += 26.0

            def _op(x: Any) -> Any:
                clock[0] += 0.5
                return x

            _op.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]
            return _op

        def generate_inputs(
            self, _cu: dict[str, Any], axes: dict[str, Any], **_kw: Any
        ) -> list[Any]:
            return [[axes.get("num_tokens", 1)]]

    class _FakeEvent:
        def __init__(self, enable_timing: bool = False) -> None:
            del enable_timing

        def record(self) -> None:
            return None

        def synchronize(self) -> None:
            return None

        def elapsed_time(self, _other: Any) -> float:
            return 0.02

    fake_torch = types.SimpleNamespace(
        cuda=types.SimpleNamespace(
            is_available=lambda: True,
            synchronize=lambda: None,
            Event=_FakeEvent,
        )
    )

    rep = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=out_file,
        timeout_seconds=180.0,
        warmup_iters=1,
        bench_iters=1,
        plugin=_ColdImportPlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
    )
    assert rep["status"] == "ok"
    assert len(rep["entries"]) == 8
    entry0 = rep["entries"][0]
    assert entry0["localKernelKey"] == key0
    assert entry0["status"] == "ok"
    assert len(entry0["buckets"]) == 6
    assert all("latencyUs" in b and "error" not in b for b in entry0["buckets"])
    assert all(e["status"] == "ok" for e in rep["entries"][1:])


def test_forge_baseline_first_bucket_and_hard_session_deadline(
    tmp_path: Path, monkeypatch: Any
) -> None:
    key_specs: list[tuple[str, int, list[int]]] = [
        ("moe_fused_block", 2048, [1, 8, 64]),
        *[("moe_grouped_gemm", 1024 + i, [1, 8]) for i in range(7)],
    ]
    in_dir, keys = _setup_multi_key_input_dir(tmp_path, key_specs)
    scratch = (
        str(tmp_path / "fb-sd-triton"),
        str(tmp_path / "fb-sd-inductor"),
        str(tmp_path / "fb-sd-cache"),
    )

    monkeypatch.setattr(
        fb.fv,
        "run_gpu_clock_wakeup",
        lambda *a, **kw: {"ran": True, "iterations": 1, "elapsed_ms": 1.0},
    )

    class _FakeEvent:
        def __init__(self, enable_timing: bool = False) -> None:
            del enable_timing

        def record(self) -> None:
            return None

        def synchronize(self) -> None:
            return None

        def elapsed_time(self, _other: Any) -> float:
            return 0.02

    fake_torch = types.SimpleNamespace(
        cuda=types.SimpleNamespace(
            is_available=lambda: True,
            synchronize=lambda: None,
            Event=_FakeEvent,
        )
    )

    # 1. Bucket 0 cold JIT (>25s slice, <50% post-import cap) completes and preserves a
    #    post-JIT slice for buckets 1-2 while keys 1-7 retain budget.
    clock_jit = [2000.0]
    monkeypatch.setattr(fb.time, "monotonic", lambda: clock_jit[0])
    key0 = keys[0]
    jit_done = [False]

    class _SlowFirstBucketPlugin:
        def build_stock_callable(self, cu: dict[str, Any]) -> Any:
            is_key0 = cu["localKernelKey"] == key0
            if is_key0:
                clock_jit[0] += 26.0

            def _op(x: Any) -> Any:
                if is_key0 and not jit_done[0]:
                    jit_done[0] = True
                    # Exceeds 25s key_deadline (2026+25=2051) while still < session_deadline (2180).
                    clock_jit[0] += 28.0
                else:
                    clock_jit[0] += 0.1
                return x

            _op.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]
            return _op

        def generate_inputs(
            self, _cu: dict[str, Any], axes: dict[str, Any], **_kw: Any
        ) -> list[Any]:
            return [[axes.get("num_tokens", 1)]]

    rep_jit = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=tmp_path / "jit-first-bucket.json",
        timeout_seconds=180.0,
        warmup_iters=1,
        bench_iters=1,
        plugin=_SlowFirstBucketPlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
    )
    assert rep_jit["status"] == "ok"
    entry0 = rep_jit["entries"][0]
    assert entry0["status"] == "ok"
    assert all("latencyUs" in b and "error" not in b for b in entry0["buckets"])
    assert all(e["status"] == "ok" for e in rep_jit["entries"][1:])

    # 2. Hard session_deadline is never exceeded even for bucket 0 when import exhausts session.
    clock_hard = [3000.0]
    monkeypatch.setattr(fb.time, "monotonic", lambda: clock_hard[0])

    class _ExhaustSessionPlugin:
        def build_stock_callable(self, _cu: dict[str, Any]) -> Any:
            clock_hard[0] += 185.0

            def _op(x: Any) -> Any:
                raise AssertionError("ref_fn must not run past hard session_deadline")

            _op.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]
            return _op

        def generate_inputs(
            self, _cu: dict[str, Any], axes: dict[str, Any], **_kw: Any
        ) -> list[Any]:
            return [[axes.get("num_tokens", 1)]]

    rep_hard = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=tmp_path / "hard-deadline.json",
        timeout_seconds=180.0,
        warmup_iters=1,
        bench_iters=1,
        plugin=_ExhaustSessionPlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
    )
    assert rep_hard["status"] == "degraded"
    assert all(
        b.get("error") == "baseline_timeout" for b in rep_hard["entries"][0]["buckets"]
    )
    assert all(e["status"] == "failed" for e in rep_hard["entries"][1:])

    # 3. Non-first key's bucket 0 must obey its per-key slice so a slow middle key
    #    cannot consume the remaining session budget and starve later keys.
    clock_mid = [4000.0]
    monkeypatch.setattr(fb.time, "monotonic", lambda: clock_mid[0])
    slow_mid_key = keys[2]

    class _SlowMiddleKeyPlugin:
        def build_stock_callable(self, cu: dict[str, Any]) -> Any:
            is_slow_mid = cu["localKernelKey"] == slow_mid_key

            def _op(x: Any) -> Any:
                # Exceeds slow_mid_key's per-key slice (~30s) during warmup so bucket 0
                # times out on key_deadline instead of eating the rest of the 180s session.
                clock_mid[0] += 35.0 if is_slow_mid else 0.1
                return x

            _op.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]
            return _op

        def generate_inputs(
            self, _cu: dict[str, Any], axes: dict[str, Any], **_kw: Any
        ) -> list[Any]:
            return [[axes.get("num_tokens", 1)]]

    rep_mid = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=tmp_path / "slow-middle-key.json",
        timeout_seconds=180.0,
        warmup_iters=1,
        bench_iters=1,
        plugin=_SlowMiddleKeyPlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
    )
    assert rep_mid["status"] == "degraded"
    assert rep_mid["entries"][0]["status"] == "ok"
    assert rep_mid["entries"][1]["status"] == "ok"
    assert rep_mid["entries"][2]["status"] == "degraded"
    assert all(
        b.get("error") == "baseline_timeout" for b in rep_mid["entries"][2]["buckets"]
    )
    # Keys 3..7 must still have budget and measure cleanly without starvation.
    assert all(e["status"] == "ok" for e in rep_mid["entries"][3:])


def test_forge_baseline_preserves_post_jit_slice_for_remaining_buckets(
    tmp_path: Path, monkeypatch: Any
) -> None:
    key_specs: list[tuple[str, int, list[int]]] = [
        ("moe_fused_block", 2048, [1, 2, 4, 8, 16, 32]),
        ("moe_grouped_gemm", 1024, [1, 2, 4, 8]),
        *[("moe_grouped_gemm", 1025 + i, [1, 8]) for i in range(6)],
    ]
    in_dir, keys = _setup_multi_key_input_dir(tmp_path, key_specs)
    scratch = (
        str(tmp_path / "fb-pj-triton"),
        str(tmp_path / "fb-pj-inductor"),
        str(tmp_path / "fb-pj-cache"),
    )

    monkeypatch.setattr(
        fb.fv,
        "run_gpu_clock_wakeup",
        lambda *a, **kw: {"ran": True, "iterations": 1, "elapsed_ms": 1.0},
    )

    class _FakeEvent:
        def __init__(self, enable_timing: bool = False) -> None:
            del enable_timing

        def record(self) -> None:
            return None

        def synchronize(self) -> None:
            return None

        def elapsed_time(self, _other: Any) -> float:
            return 0.0392

    fake_torch = types.SimpleNamespace(
        cuda=types.SimpleNamespace(
            is_available=lambda: True,
            synchronize=lambda: None,
            Event=_FakeEvent,
        )
    )

    clock = [5000.0]
    monkeypatch.setattr(fb.time, "monotonic", lambda: clock[0])
    key0, key1 = keys[0], keys[1]
    key0_jit_done = [False]
    key1_calls = [0]

    class _ColdJitPlugin:
        def build_stock_callable(self, cu: dict[str, Any]) -> Any:
            ckey = cu["localKernelKey"]
            if ckey == key0:
                # 26s one-time engine cold import -> 154s post-import remaining,
                # 25s initial slice (5051), 77s 50% cap (5103).
                clock[0] += 26.0

            def _op(x: Any) -> Any:
                if ckey == key0 and not key0_jit_done[0]:
                    key0_jit_done[0] = True
                    # 28s cold JIT on key 0 bucket 0 exceeds 25s initial slice.
                    clock[0] += 28.0
                elif ckey == key1 and key1_calls[0] < 2:
                    key1_calls[0] += 1
                    # Non-first key bucket 0 finishes warmup in 24s (<25s slice)
                    # and crosses its initial 25s slice during its final bench call.
                    clock[0] += 24.0 if key1_calls[0] == 1 else 2.0
                else:
                    clock[0] += 0.1
                return x

            _op.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]
            return _op

        def generate_inputs(
            self, _cu: dict[str, Any], axes: dict[str, Any], **_kw: Any
        ) -> list[Any]:
            return [[axes.get("num_tokens", 1)]]

    rep = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=tmp_path / "post-jit-all-buckets.json",
        timeout_seconds=180.0,
        warmup_iters=1,
        bench_iters=1,
        plugin=_ColdJitPlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
    )
    assert rep["status"] == "ok"
    assert len(rep["entries"]) == 8

    entry0 = rep["entries"][0]
    assert entry0["localKernelKey"] == key0
    assert entry0["status"] == "ok"
    assert len(entry0["buckets"]) == 6
    assert all("latencyUs" in b and "error" not in b for b in entry0["buckets"])

    entry1 = rep["entries"][1]
    assert entry1["localKernelKey"] == key1
    assert entry1["status"] == "ok"
    assert len(entry1["buckets"]) == 4
    assert all("latencyUs" in b and "error" not in b for b in entry1["buckets"])
    assert all(e["status"] == "ok" for e in rep["entries"][2:])


def test_forge_baseline_post_jit_recompute_enforces_half_session_cap(
    tmp_path: Path, monkeypatch: Any
) -> None:
    key_specs: list[tuple[str, int, list[int]]] = [
        ("moe_fused_block", 2048, [1, 2, 4, 8, 16, 32]),
        *[("moe_grouped_gemm", 1024 + i, [1, 8]) for i in range(7)],
    ]
    in_dir, keys = _setup_multi_key_input_dir(tmp_path, key_specs)
    scratch = (
        str(tmp_path / "fb-cap-triton"),
        str(tmp_path / "fb-cap-inductor"),
        str(tmp_path / "fb-cap-cache"),
    )

    monkeypatch.setattr(
        fb.fv,
        "run_gpu_clock_wakeup",
        lambda *a, **kw: {"ran": True, "iterations": 1, "elapsed_ms": 1.0},
    )

    class _FakeEvent:
        def __init__(self, enable_timing: bool = False) -> None:
            del enable_timing

        def record(self) -> None:
            return None

        def synchronize(self) -> None:
            return None

        def elapsed_time(self, _other: Any) -> float:
            return 0.02

    fake_torch = types.SimpleNamespace(
        cuda=types.SimpleNamespace(
            is_available=lambda: True,
            synchronize=lambda: None,
            Event=_FakeEvent,
        )
    )
    key0 = keys[0]

    # 1. Key 0 finishes bucket 0 near the 50% post-import cap (65s of 77s cap); recomputed
    #    slice stays strictly bounded at 50% (77s -> 6103.0) rather than adding a full 25s
    #    (6116.0), so bucket 1 completes under the cap, buckets 2..5 time out at the cap,
    #    and keys 1-7 never starve.
    clock_cap = [6000.0]
    monkeypatch.setattr(fb.time, "monotonic", lambda: clock_cap[0])
    key0_bucket0_done = [False]

    class _NearCapPlugin:
        def build_stock_callable(self, cu: dict[str, Any]) -> Any:
            is_key0 = cu["localKernelKey"] == key0
            if is_key0:
                clock_cap[0] += 26.0  # post_import_rem = 154s -> 50% cap at 6103.0

            def _op(x: Any) -> Any:
                if is_key0:
                    if not key0_bucket0_done[0]:
                        key0_bucket0_done[0] = True
                        clock_cap[0] += (
                            60.0  # 6086.0 warmup + 5.0 bench = 6091.0 < 6103.0
                        )
                    else:
                        clock_cap[0] += 5.0
                else:
                    clock_cap[0] += 0.1
                return x

            _op.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]
            return _op

        def generate_inputs(
            self, _cu: dict[str, Any], axes: dict[str, Any], **_kw: Any
        ) -> list[Any]:
            return [[axes.get("num_tokens", 1)]]

    rep_cap = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=tmp_path / "post-jit-cap.json",
        timeout_seconds=180.0,
        warmup_iters=1,
        bench_iters=1,
        plugin=_NearCapPlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
    )
    assert rep_cap["status"] == "degraded"
    entry0_cap = rep_cap["entries"][0]
    assert entry0_cap["status"] == "degraded"
    assert "latencyUs" in entry0_cap["buckets"][0]
    assert "latencyUs" in entry0_cap["buckets"][1]
    assert all(b.get("error") == "baseline_timeout" for b in entry0_cap["buckets"][2:])
    assert all(e["status"] == "ok" for e in rep_cap["entries"][1:])

    # 2. If Key 0 bucket 0 itself times out past the 50% cap, deadline_monotonic is NOT
    #    extended: buckets 1..5 immediately report baseline_timeout without invoking ref_fn.
    clock_to = [7000.0]
    monkeypatch.setattr(fb.time, "monotonic", lambda: clock_to[0])
    key0_invocations = [0]

    class _Bucket0TimeoutPlugin:
        def build_stock_callable(self, cu: dict[str, Any]) -> Any:
            is_key0 = cu["localKernelKey"] == key0
            if is_key0:
                clock_to[0] += 26.0  # post_import_rem = 154s -> 50% cap at 7103.0

            def _op(x: Any) -> Any:
                if is_key0:
                    key0_invocations[0] += 1
                    clock_to[0] += 80.0  # 7106.0 > 7103.0 cap -> warmup times out bench
                else:
                    clock_to[0] += 0.1
                return x

            _op.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]
            return _op

        def generate_inputs(
            self, _cu: dict[str, Any], axes: dict[str, Any], **_kw: Any
        ) -> list[Any]:
            return [[axes.get("num_tokens", 1)]]

    rep_to = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=tmp_path / "bucket0-timeout.json",
        timeout_seconds=180.0,
        warmup_iters=1,
        bench_iters=1,
        plugin=_Bucket0TimeoutPlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
    )
    assert rep_to["status"] == "degraded"
    entry0_to = rep_to["entries"][0]
    assert entry0_to["status"] == "degraded"
    assert key0_invocations[0] == 1
    assert all(b.get("error") == "baseline_timeout" for b in entry0_to["buckets"])
    assert all(e["status"] == "ok" for e in rep_to["entries"][1:])


def test_forge_baseline_emits_contract_metadata_calibration_anchor_and_hot_l2(
    tmp_path: Path,
) -> None:
    import contextlib

    from gpustack_engine_sentinel.protocol import MEASUREMENT_CONTRACT_VERSION

    in_dir, key = _setup_input_dir(tmp_path)
    out_file = tmp_path / "baseline" / "anchor-baselines.json"
    scratch = (
        str(tmp_path / "fb-anc-triton"),
        str(tmp_path / "fb-anc-inductor"),
        str(tmp_path / "fb-anc-cache"),
    )

    class _FakeTensor:
        _NEXT_PTR = 0x200000

        def __init__(self, shape: tuple[int, ...], elem_size: int = 2) -> None:
            self._ptr = _FakeTensor._NEXT_PTR
            _FakeTensor._NEXT_PTR += 0x10000
            self.shape = shape
            self.dtype = "bfloat16"
            self._elem_size = elem_size

        def numel(self) -> int:
            n = 1
            for d in self.shape:
                n *= d
            return n

        def element_size(self) -> int:
            return self._elem_size

        def data_ptr(self) -> int:
            return self._ptr

        def stride(self) -> tuple[int, ...]:
            return tuple([1] * len(self.shape))

        def clone(self) -> _FakeTensor:
            return _FakeTensor(self.shape, self._elem_size)

        def copy_(self, _src: Any) -> None:
            return None

    class _FakeStream:
        def __init__(self, device: Any = None) -> None:
            self.device = device

    @contextlib.contextmanager
    def _stream_ctx(_s: Any) -> Any:
        yield

    class _FakeGraph:
        def replay(self) -> None:
            return None

    @contextlib.contextmanager
    def _graph_ctx(_g: Any) -> Any:
        yield

    class _FakeEvent:
        def __init__(self, enable_timing: bool = False) -> None:
            del enable_timing

        def record(self, _stream: Any = None) -> None:
            return None

        def synchronize(self) -> None:
            return None

        def elapsed_time(self, _other: Any) -> float:
            return 0.04  # 40 us (cold=40us; hot_reps=20 -> 2.0us/call)

    def _stock_op(x: Any, w: Any) -> Any:
        return x

    _stock_op.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]

    class _FakePlugin:
        def build_stock_callable(self, _cu: dict[str, Any]) -> Any:
            return _stock_op

        def generate_inputs(
            self, _cu: dict[str, Any], axes: dict[str, Any], **_kw: Any
        ) -> list[Any]:
            toks = int(axes.get("num_tokens", 1))
            # Small rmsnorm working set -> eligible for Hot-L2 residency.
            return [_FakeTensor((toks, 2048)), _FakeTensor((2048,))]

    fake_torch = types.SimpleNamespace(
        version=types.SimpleNamespace(hip="10.1.0", cuda=None),
        bfloat16="bfloat16",
        float16="float16",
        int32="int32",
        int64="int64",
        ones=lambda shape, dtype=None, device=None: _FakeTensor(shape),
        mul=lambda a, b: _FakeTensor(a.shape),
        add=lambda a, b: _FakeTensor(a.shape),
        matmul=lambda a, b: _FakeTensor(a.shape),
        randint=lambda _lo, _hi, shape, dtype=None, device=None: _FakeTensor(
            shape, elem_size=4
        ),
        sum=lambda buf, dtype=None: 1,
        cuda=types.SimpleNamespace(
            is_available=lambda: True,
            current_device=lambda: 0,
            get_device_properties=lambda _idx: types.SimpleNamespace(
                L2_cache_size=4 * 1024 * 1024,
                gcnArchName="gfx942:sramecc+:xnack-",
            ),
            synchronize=lambda: None,
            Event=_FakeEvent,
            Stream=_FakeStream,
            stream=_stream_ctx,
            CUDAGraph=_FakeGraph,
            graph=_graph_ctx,
        ),
    )

    rep = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=out_file,
        warmup_iters=1,
        bench_iters=2,
        plugin=_FakePlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
    )
    assert rep["status"] == "ok"
    assert rep["measurementContractVersion"] == MEASUREMENT_CONTRACT_VERSION
    assert rep["llcCapacityBytes"] == 256 * 1024 * 1024
    assert rep["l2FlushBytes"] == 512 * 1024 * 1024

    anchor = rep["calibrationAnchor"]
    assert anchor["status"] == "ok"
    assert anchor["dtype"] == "bfloat16"
    assert anchor["launchMicroAnchor"]["shape"] == [4, 2048]
    assert anchor["launchMicroAnchor"]["bytes"] == 34816
    assert anchor["launchMicroAnchor"]["coldLatencyUs"] == 40.0
    assert anchor["launchMicroAnchor"]["hotLatencyUs"] == 2.0
    assert anchor["bandwidthAnchor"]["shape"] == [8192, 4096]
    assert anchor["bandwidthAnchor"]["bytes"] == 201326592
    assert anchor["bandwidthAnchor"]["coldLatencyUs"] == 40.0
    assert anchor["bandwidthAnchor"]["achievedGbps"] > 0.0

    entry = rep["entries"][0]
    assert entry["localKernelKey"] == key
    for bucket in entry["buckets"]:
        assert bucket["latencyUs"] == 40.0
        assert bucket["hotL2LatencyUs"] == 2.0
        assert bucket["effectiveRegime"] == "dual_cold_hot_l2"


def test_forge_baseline_hot_l2_failure_preserves_cold_l2_entry_and_reuses_hot_lead_buf(
    tmp_path: Path, monkeypatch: Any
) -> None:
    import contextlib

    in_dir, keys = _setup_multi_key_input_dir(
        tmp_path,
        [
            ("rmsnorm", 2048, [1, 4]),
            ("rmsnorm", 1024, [1, 4]),
        ],
    )
    out_file = tmp_path / "baseline" / "hot-fallback.json"
    scratch = (
        str(tmp_path / "fb-hf-triton"),
        str(tmp_path / "fb-hf-inductor"),
        str(tmp_path / "fb-hf-cache"),
    )

    class _MiniTensor:
        _NEXT_PTR = 0x300000

        def __init__(self, shape: tuple[int, ...]) -> None:
            self._ptr = _MiniTensor._NEXT_PTR
            _MiniTensor._NEXT_PTR += 0x10000
            self.shape = shape
            self.dtype = "bfloat16"

        def numel(self) -> int:
            n = 1
            for d in self.shape:
                n *= d
            return n

        def element_size(self) -> int:
            return 2

        def data_ptr(self) -> int:
            return self._ptr

        def stride(self) -> tuple[int, ...]:
            return tuple([1] * len(self.shape))

        def clone(self) -> _MiniTensor:
            return _MiniTensor(self.shape)

        def copy_(self, _src: Any) -> None:
            return None

    class _FakeGraph:
        def replay(self) -> None:
            return None

    @contextlib.contextmanager
    def _graph_ctx(_g: Any) -> Any:
        yield

    class _FakeEvent:
        def __init__(self, enable_timing: bool = False) -> None:
            del enable_timing

        def record(self, _stream: Any = None) -> None:
            return None

        def synchronize(self) -> None:
            return None

        def elapsed_time(self, _other: Any) -> float:
            return 0.015

    def _stock_op(x: Any) -> Any:
        return x

    _stock_op.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]

    class _FakePlugin:
        def build_stock_callable(self, _cu: dict[str, Any]) -> Any:
            return _stock_op

        def generate_inputs(
            self, _cu: dict[str, Any], axes: dict[str, Any], **_kw: Any
        ) -> list[Any]:
            return [_MiniTensor((int(axes.get("num_tokens", 1)), 2048))]

    hot_lead_allocs = [0]
    orig_alloc_hot = fb.fv._allocate_hot_l2_lead_buffer

    def _spy_alloc_hot(tmod: Any, dev: str) -> Any:
        hot_lead_allocs[0] += 1
        return orig_alloc_hot(tmod, dev)

    monkeypatch.setattr(fb.fv, "_allocate_hot_l2_lead_buffer", _spy_alloc_hot)

    fake_torch = types.SimpleNamespace(
        int32="int32",
        int64="int64",
        randint=lambda _lo, _hi, shape, dtype=None, device=None: _MiniTensor(shape),
        sum=lambda buf, dtype=None: 1,
        cuda=types.SimpleNamespace(
            is_available=lambda: True,
            current_device=lambda: 0,
            get_device_properties=lambda _idx: types.SimpleNamespace(
                L2_cache_size=64 * 1024 * 1024
            ),
            synchronize=lambda: None,
            Event=_FakeEvent,
            CUDAGraph=_FakeGraph,
            graph=_graph_ctx,
        ),
    )

    # 1. Session-shared hot_lead_buf is allocated strictly ONCE across 2 keys * 2 buckets = 4 buckets.
    rep_ok = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=out_file,
        warmup_iters=1,
        bench_iters=1,
        plugin=_FakePlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
    )
    assert rep_ok["status"] == "ok"
    assert [e["localKernelKey"] for e in rep_ok["entries"]] == keys
    assert hot_lead_allocs[0] == 1

    # 2. Failure during Hot-L2 enrichment falls back to cold_l2 without discarding cold latencyUs.
    orig_make_timer = fb.fv._make_call_timer

    def _fail_hot_timer(*args: Any, **kwargs: Any) -> Any:
        if kwargs.get("mode") == fb.fv.TIMING_MODE_HOT_L2_GRAPH:
            raise RuntimeError("EMPTY_OR_DEGENERATE_GRAPH: hot graph empty")
        return orig_make_timer(*args, **kwargs)

    monkeypatch.setattr(fb.fv, "_make_call_timer", _fail_hot_timer)
    rep_fb = fb.run_forge_baseline(
        input_dir=in_dir,
        output_path=tmp_path / "baseline" / "hot-fail-preserved.json",
        warmup_iters=1,
        bench_iters=1,
        plugin=_FakePlugin(),  # type: ignore[arg-type]
        torch_mod=fake_torch,
        scratch_dirs=scratch,
    )
    assert rep_fb["status"] == "ok"
    for entry in rep_fb["entries"]:
        assert entry["status"] == "ok"
        for b in entry["buckets"]:
            assert b["latencyUs"] == 15.0
            assert b["effectiveRegime"] == "cold_l2"
            assert "hotL2LatencyUs" not in b
            assert "EMPTY_OR_DEGENERATE_GRAPH" in b["hotL2Error"]
            assert "error" not in b
