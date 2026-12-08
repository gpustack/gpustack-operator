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


def test_per_artifact_format_dispatch_stats_and_device_aot_override_dispatch(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    from gpustack_engine_sentinel.device_launcher import (
        LAUNCH_TABLE_SCHEMA_VERSION,
        reset_device_workspaces,
    )
    from gpustack_engine_sentinel.kernel_loader import (
        ARTIFACT_FORMAT_DEVICE_AOT,
        ARTIFACT_FORMAT_PYTHON_SOURCE,
        DeviceAotKernelOverride,
        aggregate_kernel_reports,
    )
    from gpustack_engine_sentinel.protocol import DISPATCH_MANIFEST_V2_SCHEMA_VERSION

    reset_device_workspaces()
    reset_process_kernel_registry()

    class _FakeStorage:
        def __init__(self, ptr: int) -> None:
            self._ptr = ptr

        def data_ptr(self) -> int:
            return self._ptr

    class _AotTensor:
        def __init__(
            self,
            shape: tuple[int, ...],
            *,
            ptr: int,
            dtype: str = "bfloat16",
            strides: tuple[int, ...] | None = None,
        ) -> None:
            self.shape = shape
            self._ptr = ptr
            self.dtype = dtype
            self.device = types.SimpleNamespace(index=0)
            if strides is None:
                st = [1] * len(shape)
                acc = 1
                for i in range(len(shape) - 1, -1, -1):
                    st[i] = acc
                    acc *= max(1, shape[i])
                strides = tuple(st)
            self._strides = strides
            self._storage = _FakeStorage(ptr)

        def data_ptr(self) -> int:
            return self._ptr

        def stride(self) -> tuple[int, ...]:
            return self._strides

        def element_size(self) -> int:
            return 2

        def untyped_storage(self) -> _FakeStorage:
            return self._storage

    alloc_counter = [0]

    def _empty(
        shape: tuple[int, ...], device: Any = None, dtype: Any = None
    ) -> _AotTensor:
        del device, dtype
        alloc_counter[0] += 1
        return _AotTensor(tuple(shape), ptr=0x500000 + alloc_counter[0] * 0x10000)

    torch_mod = _install_mock_torch_with_cudagraph(monkeypatch)
    torch_mod.empty = _empty  # type: ignore[attr-defined]
    torch_mod.bfloat16 = "bfloat16"  # type: ignore[attr-defined]
    torch_mod._C = types.SimpleNamespace(_cuda_getCurrentRawStream=lambda _d: 0x999)  # type: ignore[attr-defined]

    class _FakeBackend:
        platform = "cuda"

        def __init__(self) -> None:
            self.launches = 0
            self.launch_status = 0

        def module_load_data(self, _b: bytes) -> tuple[int, int]:
            return 0, 101

        def module_get_function(self, _m: int, _s: str) -> tuple[int, int]:
            return 0, 202

        def materialize_function(self, _f: int) -> int:
            return 0

        def set_max_dynamic_smem(self, _f: int, _n: int) -> int:
            return 0

        def encode_tma_descriptor(self, **_kw: Any) -> tuple[int, bytes]:
            return 0, b"\x00" * 128

        def launch_prepacked(self, *_a: Any, **_kw: Any) -> int:
            self.launches += 1
            return self.launch_status

    fake_be = _FakeBackend()
    orig_create = DeviceAotKernelOverride.create_launcher

    def _patched_create(self: DeviceAotKernelOverride, **_kw: Any) -> Any:
        return orig_create(self, backend=fake_be, torch_module=torch_mod)

    monkeypatch.setattr(DeviceAotKernelOverride, "create_launcher", _patched_create)

    bundle = tmp_path / "mixed_v2"
    (bundle / "kernels" / "rmsnorm").mkdir(parents=True, exist_ok=True)
    (bundle / "kernels" / "layernorm").mkdir(parents=True, exist_ok=True)

    py_rel = "kernels/layernorm/ln.py"
    py_bytes = (
        b"def run(x, weight, bias=None, eps=1e-5):\n    return ('forged_py', x)\n"
    )
    (bundle / py_rel).write_bytes(py_bytes)

    bin_rel = "kernels/rmsnorm/kernel.cubin"
    bin_bytes = b"\x7fELF" + b"\x00" * 60
    (bundle / bin_rel).write_bytes(bin_bytes)

    lt_rel = "kernels/rmsnorm/launch-table.json"
    lt_bytes = json.dumps(
        {
            "schemaVersion": LAUNCH_TABLE_SCHEMA_VERSION,
            "sourceDsl": "triton",
            "architecture": "sm_90a",
            "minDriverVersion": "550.54",
            "toolkitVersion": "12.9",
            "maxWorkspaceBytes": 0,
            "abiBinding": {
                "inputs": [
                    {
                        "name": "x",
                        "role": "tensor",
                        "dtype": "bf16",
                        "minAlignBytes": 16,
                    },
                    {
                        "name": "weight",
                        "role": "tensor",
                        "dtype": "bf16",
                        "minAlignBytes": 16,
                    },
                ],
                "outputs": [
                    {
                        "name": "out",
                        "role": "tensor",
                        "dtype": "bf16",
                        "minAlignBytes": 16,
                    }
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
                    "kernelSymbol": "rms_kern",
                    "gridExpr": ["num_tokens", "1", "1"],
                    "blockDims": [128, 1, 1],
                    "clusterDims": [1, 1, 1],
                    "dynamicSmemBytes": 0,
                    "workspaceBytesExpr": "0",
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
    ).encode("utf-8")
    (bundle / lt_rel).write_bytes(lt_bytes)

    def _sha(b: bytes) -> str:
        return f"sha256:{hashlib.sha256(b).hexdigest()}"

    key_aot = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="rmsnorm",
        const_axes={"hidden_size": 64},
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )
    key_py = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="layernorm",
        const_axes={"hidden_size": 64},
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
        "checksums": {
            py_rel: _sha(py_bytes),
            bin_rel: _sha(bin_bytes),
            lt_rel: _sha(lt_bytes),
        },
        "entries": [
            {
                "artifactFormat": ARTIFACT_FORMAT_DEVICE_AOT,
                "localKernelKey": key_aot,
                "definition": "rmsnorm_64",
                "entrypoint": "rms_kern",
                "constAxes": {"hidden_size": 64},
                "deviceArtifact": {
                    "sourceDsl": "triton",
                    "deviceBinaryPath": bin_rel,
                    "deviceBinarySha256": _sha(bin_bytes),
                    "launchTablePath": lt_rel,
                    "launchTableSha256": _sha(lt_bytes),
                    "minDriverVersion": "550.54",
                    "toolkitVersion": "12.9",
                    "maxWorkspaceBytes": 0,
                },
            },
            {
                "artifactFormat": ARTIFACT_FORMAT_PYTHON_SOURCE,
                "localKernelKey": key_py,
                "definition": "layernorm_64",
                "libraryPath": py_rel,
                "librarySha256": _sha(py_bytes),
                "entrypoint": "run",
                "constAxes": {"hidden_size": 64},
            },
        ],
    }
    (bundle / "dispatch-manifest.json").write_text(
        json.dumps(manifest), encoding="utf-8"
    )
    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(bundle))
    monkeypatch.setenv("GPUSTACK_ENGINE_VERSION", "0.8.5")
    monkeypatch.setenv("GPUSTACK_HARDWARE_MANUFACTURER", "nvidia")
    monkeypatch.setenv("GPUSTACK_HARDWARE_ARCHITECTURE", "sm_90a")

    ln_mod = types.ModuleType("vllm.model_executor.layers.layernorm")

    class RMSNorm:
        def __init__(self) -> None:
            self.weight = _AotTensor((64,), ptr=0x200000)
            self.variance_epsilon = 1e-6

        def forward_cuda(self, x: Any) -> Any:
            return ("stock_rms", x)

    class LayerNorm:
        def __init__(self) -> None:
            self.weight = _AotTensor((64,), ptr=0x210000)
            self.bias = None
            self.eps = 1e-5

        def forward_cuda(self, x: Any) -> Any:
            return ("stock_ln", x)

    ln_mod.RMSNorm = RMSNorm  # type: ignore[attr-defined]
    ln_mod.LayerNorm = LayerNorm  # type: ignore[attr-defined]
    patch_vllm_layernorm_module(ln_mod)

    rms = ln_mod.RMSNorm()
    ln = ln_mod.LayerNorm()

    # 1. device_aot eager hit!
    x_ok = _AotTensor((4, 64), ptr=0x100000)
    out_aot = rms.forward_cuda(x_ok)
    assert isinstance(out_aot, _AotTensor)
    assert fake_be.launches == 1

    # 2. device_aot specialization predicate mismatch (misaligned ptr) -> falls back to stock
    #    with shape_mismatches++ and does NOT disable the override!
    x_misaligned = _AotTensor((4, 64), ptr=0x100002)
    out_mis = rms.forward_cuda(x_misaligned)
    assert out_mis[0] == "stock_rms"
    assert get_process_kernel_registry().is_override_disabled(key_aot) is False

    # 3. Subsequent valid call still hits device_aot!
    out_aot2 = rms.forward_cuda(x_ok)
    assert isinstance(out_aot2, _AotTensor)
    assert fake_be.launches == 2

    # 4. device_aot driver error -> runtime_fallbacks++!
    fake_be.launch_status = 700
    out_err = rms.forward_cuda(x_ok)
    assert out_err[0] == "stock_rms"
    fake_be.launch_status = 0

    # 5. python_source eager hit on LayerNorm!
    out_py = ln.forward_cuda(x_ok)
    assert out_py[0] == "forged_py"

    rep = get_process_kernel_report(engine="vLLM")
    by_fmt = rep["kernel_dispatch_by_format"]
    assert set(by_fmt.keys()) == {
        ARTIFACT_FORMAT_DEVICE_AOT,
        ARTIFACT_FORMAT_PYTHON_SOURCE,
    }
    assert by_fmt[ARTIFACT_FORMAT_DEVICE_AOT]["eager_hits"] == 2
    assert by_fmt[ARTIFACT_FORMAT_DEVICE_AOT]["shape_mismatches"] == 1
    assert by_fmt[ARTIFACT_FORMAT_DEVICE_AOT]["runtime_fallbacks"] == 1
    assert by_fmt[ARTIFACT_FORMAT_PYTHON_SOURCE]["eager_hits"] == 1

    # 6. Multi-rank aggregation deduplicates same worker_boot_id and sums distinct ranks!
    rank0_copy = dict(rep)
    rank1_rep = {
        "worker_boot_id": "worker-rank-1",
        "rank": 1,
        "loaded_kernel_keys": list(rep["loaded_kernel_keys"]),
        "dispatch_manifest_digest": rep["dispatch_manifest_digest"],
        "kernel_dispatch_stats": rep["kernel_dispatch_stats"],
        "kernel_dispatch_by_format": rep["kernel_dispatch_by_format"],
    }
    agg = aggregate_kernel_reports([rep, rank0_copy, rank1_rep])
    assert (
        agg["kernel_dispatch_by_format"][ARTIFACT_FORMAT_DEVICE_AOT]["eager_hits"] == 4
    )
    assert (
        agg["kernel_dispatch_by_format"][ARTIFACT_FORMAT_PYTHON_SOURCE]["eager_hits"]
        == 2
    )

    reset_device_workspaces()
    reset_process_kernel_registry()


def test_rope_kv_append_compiled_custom_op_executes_without_bypass(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    reset_process_kernel_registry()
    torch_mod = _install_mock_torch_with_cudagraph(monkeypatch)

    class _RopeTensor:
        def __init__(
            self, data: Any, shape: tuple[int, ...], dtype: str = "bfloat16"
        ) -> None:
            self.data = data
            self.shape = shape
            self.ndim = len(shape)
            self.dtype = dtype
            self.device = "cuda:0"
            self.copied_from: Any = None

        def to(self, dt: str) -> _RopeTensor:
            return _RopeTensor(self.data, self.shape, dtype=dt)

        def repeat(self, _r0: int, _r1: int) -> _RopeTensor:
            return _RopeTensor(
                self.data, (self.shape[0], self.shape[1] * 2), dtype=self.dtype
            )

        def __getitem__(self, _idx: Any) -> _RopeTensor:
            if len(self.shape) == 2:
                return _RopeTensor(
                    self.data, (self.shape[0], self.shape[1] // 2), dtype=self.dtype
                )
            return self

        def copy_(self, other: Any) -> None:
            self.copied_from = other

    bundle = tmp_path / "rope_compiled_bundle"
    key, _ = _write_bundle(
        bundle,
        op_family="rope_kv_append",
        hidden_size=128,
        kernel_source="def run(q, k, cos, sin):\n    return (('rot_q', q), ('rot_k', k))\n",
    )
    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(bundle))
    monkeypatch.setenv("GPUSTACK_ENGINE_VERSION", "0.8.5")
    monkeypatch.setenv("GPUSTACK_HARDWARE_MANUFACTURER", "nvidia")
    monkeypatch.setenv("GPUSTACK_HARDWARE_ARCHITECTURE", "sm_90a")

    rope_mod = types.ModuleType("vllm.model_executor.layers.rotary_embedding")

    class RotaryEmbedding:
        head_size = 128
        rotary_dim = 128
        is_neox_style = True

        def __init__(self) -> None:
            self.cos_sin_cache = _RopeTensor("cs", (16, 128))

        def forward_cuda(self, positions: Any, q: Any, k: Any) -> Any:
            return ("stock_rope", q, k, positions)

    rope_mod.RotaryEmbedding = RotaryEmbedding  # type: ignore[attr-defined]
    patch_vllm_rotary_embedding_module(rope_mod)

    rope = rope_mod.RotaryEmbedding()
    pos = _RopeTensor("p", (4,))
    q = _RopeTensor("q", (4, 8, 128))
    k = _RopeTensor("k", (4, 8, 128))

    torch_mod._set_compiling(True)
    out_q, out_k = rope.forward_cuda(pos, q, k)
    torch_mod._set_compiling(False)

    assert out_q is q and out_k is k
    assert q.copied_from == ("rot_q", q)
    assert k.copied_from == ("rot_k", k)
    stats = get_process_kernel_report(engine="vLLM")["kernel_dispatch_stats"][key]
    assert stats["compiled_hits"] == 1
    assert stats["compile_bypasses"] == 0
    reset_process_kernel_registry()


def test_per_instance_fast_path_cache_and_fused_only_dispatch(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """QKNorm(128) caches immutable ineligibility (never writing during compile); RMSNorm(64) with x128 still tracks shape_mismatches."""
    reset_process_kernel_registry()
    torch_mod = _install_mock_torch_with_cudagraph(monkeypatch)

    bundle = tmp_path / "fastpath_bundle"
    key, _ = _write_bundle(bundle, op_family="rmsnorm", hidden_size=64)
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

    qknorm128 = ln_mod.RMSNorm(128)
    layer64 = ln_mod.RMSNorm(64)
    x128 = _MiniTensor((4, 128))
    x64 = _MiniTensor((4, 64))

    # 1. During torch.compile, QKNorm(128) MUST NOT write instance attributes.
    torch_mod._set_compiling(True)
    assert qknorm128.forward_cuda(x128)[0] == "stock"
    assert not hasattr(qknorm128, "_gpustack_ineligible_cache")
    torch_mod._set_compiling(False)

    # 2. In eager mode, QKNorm(128) caches permanent ineligibility without polluting shape_mismatches.
    for _ in range(5):
        assert qknorm128.forward_cuda(x128)[0] == "stock"
    assert isinstance(getattr(qknorm128, "_gpustack_ineligible_cache", None), set)
    assert len(qknorm128._gpustack_ineligible_cache) == 1

    # 3. Compatible layer64 called with unexpected x128 MUST NOT be cached ineligible and increments shape_mismatches.
    assert layer64.forward_cuda(x64)[0] == "forged"
    assert layer64.forward_cuda(x128)[0] == "stock"
    assert not hasattr(layer64, "_gpustack_ineligible_cache")

    stats = get_process_kernel_report(engine="vLLM")["kernel_dispatch_stats"][key]
    assert stats["eager_hits"] == 1
    assert (
        stats["shape_mismatches"] == 2
    )  # 1 from compiled QKNorm fallback + 1 from layer64(x128)
    reset_process_kernel_registry()

    # 4. fused_add_rmsnorm-only manifest on RMSNorm handles residual=None cleanly without shape_mismatches.
    fused_bundle = tmp_path / "fused_only_bundle"
    fused_key, _ = _write_bundle(
        fused_bundle,
        op_family="fused_add_rmsnorm",
        hidden_size=64,
        kernel_source="def run(x, residual, weight, eps=1e-6):\n    return (('forged_fused', x), residual)\n",
    )
    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(fused_bundle))
    ln_mod2 = types.ModuleType("vllm.model_executor.layers.layernorm")

    class RMSNorm2:
        def __init__(self, hidden_size: int) -> None:
            self.hidden_size = hidden_size
            self.weight = _MiniTensor((hidden_size,))
            self.variance_epsilon = 1e-6

        def forward_cuda(self, x: Any, residual: Any = None) -> Any:
            return ("stock", x, residual)

    ln_mod2.RMSNorm = RMSNorm2  # type: ignore[attr-defined]
    patch_vllm_layernorm_module(ln_mod2)
    rms2 = ln_mod2.RMSNorm(64)
    assert rms2.forward_cuda(x64)[0] == "stock"
    out_f, res_f = rms2.forward_cuda(x64, x64)
    assert out_f == ("forged_fused", x64)
    assert res_f is x64
    f_stats = get_process_kernel_report(engine="vLLM")["kernel_dispatch_stats"][
        fused_key
    ]
    assert f_stats["eager_hits"] == 1
    assert f_stats["shape_mismatches"] == 0
    reset_process_kernel_registry()
