"""Tests for ForgeEnginePlugin/v1 delegation across probe, forge_verifier, and kernel_loader."""

from __future__ import annotations

import asyncio
import hashlib
import json
import os
import struct
from pathlib import Path
from typing import Any

import pytest

from gpustack_engine_sentinel.device_launcher import (
    AbiBinding,
    KernelParamSpec,
    LaunchBucket,
    LaunchTable,
    ScalarBinding,
    SpecializationPredicate,
    TensorBinding,
)
from gpustack_engine_sentinel.forge_verifier import (
    EM_CUDA,
    ET_EXEC,
    verify_forge_output,
)
from gpustack_engine_sentinel.kernel_loader import (
    UNSUPPORTED_KERNEL_ARTIFACT_ERROR,
    KernelDispatchRegistry,
    PluginDeviceLauncherAdapter,
    get_process_kernel_registry,
    get_process_kernel_report,
    install_plugin_dispatch,
    load_kernel_dispatch_manifest,
    reset_process_kernel_registry,
)
from gpustack_engine_sentinel.latch import BootLatch
from gpustack_engine_sentinel.probe import (
    ProbeManager,
    format_local_kernel_key,
    validate_capture_unit,
)
from gpustack_engine_sentinel.protocol import (
    ARTIFACT_FORMAT_DEVICE_AOT,
    CAPTURE_UNIT_SCHEMA_VERSION,
    DISPATCH_MANIFEST_V2_SCHEMA_VERSION,
    ENV_FORGE_ENGINE_PLUGIN_DIR,
    ENV_KERNEL_ARTIFACT_DIR,
    FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
    SentinelError,
)
from tests.test_forge_verifier import _write_fake_torch_module

REPO_PYTHON_ROOT = Path(__file__).resolve().parents[1]


def _sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def _sha256_prefixed(data: bytes) -> str:
    return f"sha256:{_sha256_bytes(data)}"


def _stage_plugin_bundle(
    root: Path,
    *,
    package_name: str,
    plugin_source: str,
) -> Path:
    """Create a complete SHA-256 verified ForgeEnginePlugin/v1 directory on disk."""
    pkg_dir = root / "python" / package_name
    pkg_dir.mkdir(parents=True, exist_ok=True)
    init_file = pkg_dir / "__init__.py"
    plugin_file = pkg_dir / "plugin.py"
    init_file.write_text("# package init\n", encoding="utf-8")
    plugin_file.write_text(plugin_source, encoding="utf-8")

    files = {
        f"python/{package_name}/__init__.py": _sha256_bytes(init_file.read_bytes()),
        f"python/{package_name}/plugin.py": _sha256_bytes(plugin_file.read_bytes()),
    }
    checksum_lines = [f"{digest}  {rel}" for rel, digest in sorted(files.items())]
    (root / "checksums.sha256").write_text(
        "\n".join(checksum_lines) + "\n", encoding="utf-8"
    )
    yaml_lines = [
        "apiVersion: forge.gpustack.ai/v1alpha1",
        "kind: ForgeEnginePlugin",
        "metadata:",
        f"  name: {package_name}",
        "spec:",
        f"  protocolVersion: {FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION}",
        f"  entrypoint: {package_name}.plugin",
        "  methods:",
        "    - discover_and_probe",
        "    - build_stock_callable",
        "    - generate_inputs",
        "    - install_dispatch",
        "  checksums:",
    ]
    for rel, digest in sorted(files.items()):
        yaml_lines.append(f"    {rel}: {digest}")
    (root / "forge-engine-plugin.yaml").write_text(
        "\n".join(yaml_lines) + "\n", encoding="utf-8"
    )
    return root


def _make_sample_capture_unit(
    *,
    kind: str = "fx_subgraph",
    local_kernel_key: str | None = None,
    capture_id: str = "cap_fx_01",
    ir_hash16: str = "0123456789abcdef",
    nodes: list[dict[str, Any]] | None = None,
    target_op: str = "",
) -> dict[str, Any]:
    key = local_kernel_key or format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family=kind,
        const_axes={"hidden_size": 128},
        input_dtypes=["bfloat16"],
        output_dtypes=["bfloat16"],
        allow_capture_units=True,
    )
    unit: dict[str, Any] = {
        "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
        "captureId": capture_id,
        "kind": kind,
        "localKernelKey": key,
        "engine": "vLLM",
        "engineVersion": "0.8.5",
        "manufacturer": "nvidia",
        "architecture": "sm_90a",
        "inputs": [{"name": "x", "shape": [4, 128], "dtype": "bfloat16"}],
        "outputs": [{"name": "y", "shape": [4, 128], "dtype": "bfloat16"}],
        "scalars": {"scale": 2.0},
    }
    if kind == "fx_subgraph":
        unit["nodes"] = (
            nodes
            if nodes is not None
            else [
                {"op": "aten.add.Tensor", "target": "aten.add.Tensor"},
                {"op": "aten.mul.Tensor", "target": "aten.mul.Tensor"},
            ]
        )
        unit["eliminatedIntermediateBytes"] = 1024
        unit["irHash16"] = ir_hash16
    else:
        unit["targetOp"] = target_op or "custom.fused_scale_add"
        unit["callSignature"] = "fused_scale_add(x, scale)"
    return unit


def _make_fake_torch_dir(base: Path) -> Path:
    """Reuse the verifier test suite's full fake torch stub with seedable randn."""
    fake_dir = _write_fake_torch_module(base)
    with (fake_dir / "torch.py").open("a", encoding="utf-8") as fh:
        fh.write(
            "\nimport random as _plg_random\n"
            "def randn_seeded(shape, dtype=float32, device='cpu', seed=0):\n"
            "    del device\n"
            "    rng = _plg_random.Random(int(seed))\n"
            "    dims = tuple(int(d) for d in shape)\n"
            "    count = math.prod(dims) if dims else 1\n"
            "    return _FakeTensor([rng.uniform(-1.0, 1.0) for _ in range(count)], dims, dtype=dtype or float32)\n"
        )
    return fake_dir


def _make_elf64_cubin(sm: int = 90) -> bytes:
    ident = bytearray(16)
    ident[0:4] = b"\x7fELF"
    ident[4] = 2
    ident[5] = 1
    ident[6] = 1
    ident[7] = 0
    ident[8] = 7
    eff_flags = (sm << 8) | 0x04
    body = struct.pack(
        "<HHIQQQIHHHHHH",
        ET_EXEC,
        EM_CUDA,
        1,
        0,
        0,
        0,
        eff_flags,
        64,
        0,
        0,
        0,
        0,
        0,
    )
    return bytes(ident) + body


def _make_capture_launch_table(
    *,
    architecture: str = "sm_90a",
    kernel_symbol: str = "fused_fx_kernel",
) -> LaunchTable:
    return LaunchTable(
        schema_version="gpustack-kernel-launch/v1",
        source_dsl="triton",
        architecture=architecture,
        min_driver_version="550.54",
        toolkit_version="12.6",
        max_workspace_bytes=0,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(
                    name="x", role="tensor", dtype="bf16", min_align_bytes=16
                ),
            ),
            outputs=(
                TensorBinding(
                    name="out", role="tensor", dtype="bf16", min_align_bytes=16
                ),
            ),
            scalars=(ScalarBinding(name="scale", kind="f32"),),
        ),
        specialization_predicates=(
            SpecializationPredicate(kind="ptr_align", target="input:0", align_bytes=16),
            SpecializationPredicate(
                kind="stride_eq", target="input:0", dim=-1, value=1
            ),
        ),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=None,
                kernel_symbol=kernel_symbol,
                grid_expr=("num_tokens", "1", "1"),
                block_dims=(128, 1, 1),
                dynamic_smem_bytes=0,
                workspace_bytes_expr="0",
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="output_ptr:0"),
                    KernelParamSpec(offset=16, size=4, source="scalar:scale"),
                ),
            ),
        ),
    )


class _StubDriverBackend:
    """In-memory DriverBackend recording launches without touching CUDA/HIP libraries."""

    platform = "cuda"

    def __init__(self, *, fail_status: int = 0) -> None:
        self.fail_status = fail_status
        self.launches: list[tuple[Any, ...]] = []

    def module_load_data(self, _binary_bytes: bytes) -> tuple[int, int]:
        return 0, 101

    def module_get_function(self, _mod: int, _sym: str) -> tuple[int, int]:
        return 0, 202

    def materialize_function(self, _func: int) -> int:
        return 0

    def set_max_dynamic_smem(self, _func: int, _smem: int) -> int:
        return 0

    def encode_tma_descriptor(self, **_kwargs: Any) -> tuple[int, bytes]:
        return 1, b""

    def launch_prepacked(self, *args: Any, **kwargs: Any) -> int:
        self.launches.append((args, kwargs))
        return self.fail_status


class _FakeProbeBackend:
    engine = "vLLM"

    def __init__(self) -> None:
        self.builtin_called = False

    async def check_live(self) -> tuple[bool, bool, dict[str, Any] | None]:
        return True, False, None

    async def start_probe(self, spec: dict[str, Any]) -> dict[str, Any]:
        del spec
        self.builtin_called = True
        return {
            "status": "completed",
            "events": [],
            "engine_version": "0.8.5",
            "manufacturer": "nvidia",
            "architecture": "sm_90a",
        }


class _MockDeviceTensor:
    def __init__(
        self,
        shape: tuple[int, ...] = (4, 128),
        *,
        ptr: int = 0x1000,
        dtype: str = "bf16",
    ) -> None:
        self.shape = shape
        self.dtype = dtype
        self.device = type("_Dev", (), {"type": "cuda", "index": 0})()
        self._ptr = ptr

    def stride(self) -> tuple[int, ...]:
        s = []
        acc = 1
        for d in reversed(self.shape):
            s.append(acc)
            acc *= max(1, d)
        return tuple(reversed(s))

    def data_ptr(self) -> int:
        return self._ptr

    def is_contiguous(self) -> bool:
        return True

    def element_size(self) -> int:
        return 2


# ---------------------------------------------------------------------------
# 1. probe.py Delegation & Fail-Closed Tests
# ---------------------------------------------------------------------------


def test_probe_delegates_to_plugin_and_filters_excluded_capture_units(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    valid_fx = _make_sample_capture_unit(kind="fx_subgraph", capture_id="cap_fx_ok")
    valid_co = _make_sample_capture_unit(kind="custom_op", capture_id="cap_co_ok")
    bad_collective = _make_sample_capture_unit(
        kind="custom_op", capture_id="cap_bad_coll", target_op="nccl_all_reduce"
    )
    bad_gemm = _make_sample_capture_unit(
        kind="custom_op", capture_id="cap_bad_gemm", target_op="cublas_gemm"
    )
    bad_sync = _make_sample_capture_unit(
        kind="custom_op",
        capture_id="cap_bad_sync",
        target_op="cudaStreamSynchronize",
    )
    bad_nodes = _make_sample_capture_unit(
        kind="fx_subgraph",
        capture_id="cap_bad_nodes",
        nodes=[{"op": "aten.add.Tensor"}],
    )

    plugin_code = f"""
from __future__ import annotations

def discover_and_probe(engine_ctx, budget):
    return {{
        "capture_units": [
            {valid_fx!r},
            {valid_co!r},
            {bad_collective!r},
            {bad_gemm!r},
            {bad_sync!r},
            {bad_nodes!r},
        ],
        "capabilities": {{"engine": "vLLM", "architecture": "sm_90a"}},
        "diagnostics": {{"plugin_note": "ok"}},
    }}

def build_stock_callable(capture_unit):
    return lambda x: x

def generate_inputs(capture_unit, bucket_axes, *, stress_profile=None, device="cpu", seed=0):
    return ([], {{}})

def install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter):
    return None
"""
    plugin_dir = _stage_plugin_bundle(
        tmp_path / "plugin_probe",
        package_name="probe_mock_plugin_1",
        plugin_source=plugin_code,
    )
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(plugin_dir))

    backend = _FakeProbeBackend()
    latch = BootLatch(require_ack=False)
    pm = ProbeManager(
        backend=backend,
        latch=latch,
        staging_root=tmp_path / "probe_shm",
        cooldown_seconds=0.0,
        sweep_on_init=False,
    )
    status_code, resp = asyncio.run(
        pm.start_probe(
            {
                "expected_boot_id": latch.boot_id,
                "steps": 4,
                "engine_version": "0.8.5",
                "manufacturer": "nvidia",
                "architecture": "sm_90a",
            }
        )
    )
    assert status_code == 200
    assert resp["state"] == "completed"
    assert backend.builtin_called is False
    payload = resp["payload"]
    assert payload is not None
    assert payload["diagnostics"]["engine_plugin_active"] is True
    assert (
        payload["diagnostics"]["engine_plugin_protocol_version"]
        == FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION
    )
    assert payload["diagnostics"]["filtered_excluded_count"] == 4
    emitted_ids = [u["captureId"] for u in payload["capture_units"]]
    assert emitted_ids == ["cap_fx_ok", "cap_co_ok"]
    assert len(payload["bottlenecks"]) == 2
    assert {b["op_family"] for b in payload["bottlenecks"]} == {
        "fx_subgraph",
        "custom_op",
    }


def test_probe_fails_closed_on_tampered_plugin_and_falls_back_when_absent(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    plugin_code = """
def discover_and_probe(engine_ctx, budget):
    return {"capture_units": []}
def build_stock_callable(capture_unit):
    return lambda x: x
def generate_inputs(capture_unit, bucket_axes, *, stress_profile=None, device="cpu", seed=0):
    return ([], {})
def install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter):
    return None
"""
    plugin_dir = _stage_plugin_bundle(
        tmp_path / "plugin_tampered",
        package_name="probe_tampered_plugin_1",
        plugin_source=plugin_code,
    )
    # Tamper with plugin.py after checksums were written.
    (plugin_dir / "python" / "probe_tampered_plugin_1" / "plugin.py").write_text(
        plugin_code + "\n# tampered\n", encoding="utf-8"
    )
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(plugin_dir))

    latch_bad = BootLatch(require_ack=False)
    pm_bad = ProbeManager(
        backend=_FakeProbeBackend(),
        latch=latch_bad,
        staging_root=tmp_path / "probe_shm_bad",
        cooldown_seconds=0.0,
        sweep_on_init=False,
    )
    with pytest.raises(SentinelError) as exc_info:
        asyncio.run(
            pm_bad.start_probe({"expected_boot_id": latch_bad.boot_id, "steps": 3})
        )
    assert exc_info.value.error_code == "engine_plugin_load_error"

    # Absent plugin dir -> fails closed with 503 engine_plugin_required (zero legacy op fallback).
    monkeypatch.delenv(ENV_FORGE_ENGINE_PLUGIN_DIR, raising=False)
    fb_backend = _FakeProbeBackend()
    latch_none = BootLatch(require_ack=False)
    pm_none = ProbeManager(
        backend=fb_backend,
        latch=latch_none,
        staging_root=tmp_path / "probe_shm_none",
        cooldown_seconds=0.0,
        sweep_on_init=False,
    )
    with pytest.raises(SentinelError) as exc_absent:
        asyncio.run(
            pm_none.start_probe({"expected_boot_id": latch_none.boot_id, "steps": 3})
        )
    assert exc_absent.value.status_code == 503
    assert exc_absent.value.error_code == "engine_plugin_required"
    assert fb_backend.builtin_called is False


# ---------------------------------------------------------------------------
# 2. forge_verifier.py CaptureUnit Delegation & Fail-Closed Tests
# ---------------------------------------------------------------------------


def test_forge_verifier_delegates_capture_unit_and_rejects_missing_plugin(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake_torch_dir = _make_fake_torch_dir(tmp_path / "fake_torch")
    existing_pp = os.environ.get("PYTHONPATH", "")
    monkeypatch.setenv(
        "PYTHONPATH",
        os.pathsep.join(
            p for p in [str(fake_torch_dir), str(REPO_PYTHON_ROOT), existing_pp] if p
        ),
    )
    monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_WARMUP_ITERS", "1")
    monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_BENCH_ITERS", "2")

    fx_cu = _make_sample_capture_unit(kind="fx_subgraph", capture_id="cap_fx_verify")
    key = fx_cu["localKernelKey"]

    plugin_code = """
from __future__ import annotations
import time

def discover_and_probe(engine_ctx, budget):
    return {"capture_units": []}

def build_stock_callable(capture_unit):
    scale = float((capture_unit.get("scalars") or {}).get("scale", 2.0))
    def _stock(x):
        time.sleep(0.002)
        return (x + 1.0) * scale
    return _stock

def generate_inputs(capture_unit, bucket_axes, *, stress_profile=None, device="cpu", seed=0):
    import torch
    x = torch.randn_seeded((4, 128), dtype=torch.bfloat16, device=device, seed=seed)
    return ([x], {})

def install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter):
    return None
"""
    plugin_dir = _stage_plugin_bundle(
        tmp_path / "plugin_verify",
        package_name="verify_mock_plugin_1",
        plugin_source=plugin_code,
    )

    in_dir = tmp_path / "forge_in"
    out_dir = tmp_path / "forge_out"
    report_path = tmp_path / "verified" / "verification-report.json"
    (in_dir / "capture-units").mkdir(parents=True)
    (out_dir / "solutions").mkdir(parents=True)
    (out_dir / "kernels" / "fx_1").mkdir(parents=True)

    (in_dir / "capture-units" / "cap_fx_verify.json").write_text(
        json.dumps(fx_cu), encoding="utf-8"
    )
    (in_dir / "forge-request.json").write_text(
        json.dumps(
            {
                "engine": "vLLM",
                "engineVersion": "0.8.5",
                "manufacturer": "nvidia",
                "architecture": "sm_90a",
                "minSpeedupRatio": 1.05,
                "atol": 0.01,
                "rtol": 0.01,
                "targetKernelKeys": [key],
                "captureUnits": [fx_cu],
            }
        ),
        encoding="utf-8",
    )

    cand_py = out_dir / "kernels" / "fx_1" / "kernel.py"
    cand_py.write_text(
        "def run(x):\n    return (x + 1.0) * 2.0\n",
        encoding="utf-8",
    )
    sol_json = out_dir / "solutions" / "fx_1.json"
    sol_json.write_text(json.dumps({"name": "fx_1"}), encoding="utf-8")

    manifest = {
        "schemaVersion": "gpustack-forge-dispatch/v1",
        "compatibility": {
            "engine": "vLLM",
            "engineVersion": "0.8.5",
            "manufacturer": "nvidia",
            "architecture": "sm_90a",
        },
        "entries": [
            {
                "localKernelKey": key,
                "definition": "cap_fx_verify",
                "libraryPath": "kernels/fx_1/kernel.py",
                "librarySha256": _sha256_prefixed(cand_py.read_bytes()),
                "solutionPath": "solutions/fx_1.json",
                "solutionSha256": _sha256_prefixed(sol_json.read_bytes()),
                "entrypoint": "run",
                "irHash16": "0123456789abcdef",
            }
        ],
    }
    (out_dir / "dispatch-manifest.json").write_text(
        json.dumps(manifest), encoding="utf-8"
    )

    # Without plugin -> fail closed.
    monkeypatch.delenv(ENV_FORGE_ENGINE_PLUGIN_DIR, raising=False)
    res_no_plugin = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=report_path,
    )
    assert res_no_plugin.overall_status == "FAILED"
    assert "ForgeEnginePlugin/v1" in res_no_plugin.entries[0]["reason"]

    # With verified plugin -> PASSES and writes verification-report.json.
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(plugin_dir))
    res_ok = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=report_path,
    )
    assert res_ok.overall_status == "PASSED", res_ok.to_dict()
    assert res_ok.passed_count == 1
    assert res_ok.failed_count == 0
    assert report_path.is_file()
    persisted = json.loads(report_path.read_text(encoding="utf-8"))
    assert persisted["overallStatus"] == "PASSED"

    # Malformed irHash16 -> fail closed.
    bad_manifest = dict(manifest)
    bad_manifest["entries"] = [dict(manifest["entries"][0], irHash16="NOT_HEX")]
    (out_dir / "dispatch-manifest.json").write_text(
        json.dumps(bad_manifest), encoding="utf-8"
    )
    res_bad_hash = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=report_path,
    )
    assert res_bad_hash.overall_status == "FAILED"
    assert "irHash16" in res_bad_hash.entries[0]["reason"]


# ---------------------------------------------------------------------------
# 3. kernel_loader.py Delegation, DeviceLauncher Adapter & Stats Merge Tests
# ---------------------------------------------------------------------------


def test_kernel_loader_plugin_dispatch_device_aot_fallback_and_stats_merge(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    reset_process_kernel_registry()
    try:
        key = format_local_kernel_key(
            engine="vLLM",
            engine_version="0.8.5",
            manufacturer="nvidia",
            arch="sm_90a",
            op_family="fx_subgraph",
            const_axes={"hidden_size": 128},
            input_dtypes=["bfloat16"],
            output_dtypes=["bfloat16"],
            allow_capture_units=True,
        )
        art_dir = tmp_path / "artifacts"
        (art_dir / "kernels" / "fx_aot").mkdir(parents=True)
        (art_dir / "solutions").mkdir(parents=True)

        cubin_path = art_dir / "kernels" / "fx_aot" / "fused_fx.cubin"
        cubin_path.write_bytes(_make_elf64_cubin(sm=90))
        lt = _make_capture_launch_table()
        lt_path = art_dir / "kernels" / "fx_aot" / "launch_table.json"
        lt_path.write_text(lt.to_json(), encoding="utf-8")
        sol_path = art_dir / "solutions" / "fx_aot.json"
        sol_path.write_text(json.dumps({"name": "fx_aot"}), encoding="utf-8")

        cubin_sha = _sha256_prefixed(cubin_path.read_bytes())
        lt_sha = _sha256_prefixed(lt_path.read_bytes())
        sol_sha = _sha256_prefixed(sol_path.read_bytes())

        manifest = {
            "schemaVersion": DISPATCH_MANIFEST_V2_SCHEMA_VERSION,
            "compatibility": {
                "engine": "vLLM",
                "engineVersion": "0.8.5",
                "manufacturer": "nvidia",
                "architecture": "sm_90a",
            },
            "checksums": {
                "kernels/fx_aot/fused_fx.cubin": cubin_sha,
                "kernels/fx_aot/launch_table.json": lt_sha,
                "solutions/fx_aot.json": sol_sha,
            },
            "entries": [
                {
                    "localKernelKey": key,
                    "definition": "fx_aot",
                    "artifactFormat": ARTIFACT_FORMAT_DEVICE_AOT,
                    "solutionPath": "solutions/fx_aot.json",
                    "solutionSha256": sol_sha,
                    "irHash16": "fedcba9876543210",
                    "deviceArtifact": {
                        "sourceDsl": "triton",
                        "deviceBinaryPath": "kernels/fx_aot/fused_fx.cubin",
                        "deviceBinarySha256": cubin_sha,
                        "launchTablePath": "kernels/fx_aot/launch_table.json",
                        "launchTableSha256": lt_sha,
                        "maxWorkspaceBytes": 0,
                    },
                }
            ],
        }
        (art_dir / "dispatch-manifest.json").write_text(
            json.dumps(manifest), encoding="utf-8"
        )

        plugin_code = """
from __future__ import annotations

class _Handle:
    def __init__(self, key: str):
        self.key = key
        self.forged = 0
        self.fallbacks = 0
        self.mismatches = 0

    def snapshot(self):
        return {
            self.key: {
                "applicableInvocations": self.forged + self.fallbacks,
                "forgedExecutions": self.forged,
                "fallbackExecutions": self.fallbacks,
                "shapeMismatches": self.mismatches,
            }
        }

def discover_and_probe(engine_ctx, budget):
    return {"capture_units": []}

def build_stock_callable(capture_unit):
    return lambda x: x

def generate_inputs(capture_unit, bucket_axes, *, stress_profile=None, device="cpu", seed=0):
    return ([], {})

def install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter):
    keys = device_launcher_adapter.list_keys()
    assert len(keys) == 1
    k = keys[0]
    handle = _Handle(k)
    backend = engine_ctx["backend"]
    launcher = device_launcher_adapter.build_launcher(k, backend=backend)
    assert launcher is not None
    engine_ctx["installed_key"] = k
    engine_ctx["adapter"] = device_launcher_adapter
    engine_ctx["handle"] = handle
    return handle
"""
        plugin_dir = _stage_plugin_bundle(
            tmp_path / "plugin_dispatch",
            package_name="dispatch_mock_plugin_1",
            plugin_source=plugin_code,
        )

        # Without plugin, fx_subgraph entry is skipped.
        monkeypatch.delenv(ENV_FORGE_ENGINE_PLUGIN_DIR, raising=False)
        status_no_plugin = load_kernel_dispatch_manifest(
            art_dir,
            engine="vLLM",
            engine_version="0.8.5",
            manufacturer="nvidia",
            architecture="sm_90a",
        )
        assert status_no_plugin.loaded_kernel_keys == []
        assert status_no_plugin.skipped_kernel_keys == [key]

        # With verified plugin, fx_subgraph device_aot entry loads with irHash16.
        monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(plugin_dir))
        monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(art_dir))
        reg = get_process_kernel_registry()
        loaded = reg.load_from_env(
            engine="vLLM",
            engine_version="0.8.5",
            manufacturer="nvidia",
            architecture="sm_90a",
            force=True,
        )
        assert loaded.kernel_load_error is None
        assert loaded.loaded_kernel_keys == [key]
        assert loaded.overrides[key].ir_hash16 == "fedcba9876543210"

        stub_backend = _StubDriverBackend()
        engine_ctx: dict[str, Any] = {"backend": stub_backend}
        handle = install_plugin_dispatch(engine_ctx)
        assert handle is engine_ctx["handle"]
        assert engine_ctx["installed_key"] == key

        # Exercise DeviceLauncher callable + stock fallback on misaligned pointer.
        adapter: PluginDeviceLauncherAdapter = engine_ctx["adapter"]
        fallback_calls: list[str] = []

        def _stock_fallback(x: Any, scale: float = 1.0, out: Any = None) -> str:
            del x, scale, out
            fallback_calls.append("fallback")
            return "stock_result"

        dispatched = adapter.build_callable(
            key,
            stock_fallback=_stock_fallback,
            backend=stub_backend,
        )
        out_buf = _MockDeviceTensor((4, 128), ptr=0x2000)
        res_ok = dispatched(_MockDeviceTensor((4, 128), ptr=0x1000), 2.0, out=out_buf)
        assert res_ok is out_buf
        assert len(stub_backend.launches) == 1

        # Unaligned pointer triggers SpecializationPredicate shape mismatch -> stock fallback.
        res_fb = dispatched(_MockDeviceTensor((4, 128), ptr=0x1004), 2.0, out=out_buf)
        assert res_fb == "stock_result"
        assert fallback_calls == ["fallback"]

        # Simulate plugin-side handle counter increments (camelCase) and verify merge into report.
        handle.forged += 3
        report = get_process_kernel_report(
            engine="vLLM",
            engine_version="0.8.5",
            manufacturer="nvidia",
            architecture="sm_90a",
        )
        kstats = report["kernel_dispatch_stats"][key]
        # 1 from build_callable + 3 from handle = 4 compiled_hits
        assert kstats["compiled_hits"] == 4
        assert kstats["shape_mismatches"] == 1
        assert kstats["runtime_fallbacks"] == 1
        assert kstats["applicable_invocations"] == 5
        assert (
            report["kernel_dispatch_by_format"][ARTIFACT_FORMAT_DEVICE_AOT][
                "compiled_hits"
            ]
            == 4
        )
    finally:
        reset_process_kernel_registry()


# ---------------------------------------------------------------------------
# 4. End-to-End Staged Plugin Slice: probe -> forge_verifier -> kernel_loader
# ---------------------------------------------------------------------------


def test_end_to_end_staged_plugin_probe_verify_dispatch_slice(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Exercise full staged ForgeEnginePlugin/v1 flow: probe -> verify -> runtime_config."""
    reset_process_kernel_registry()
    try:
        fake_torch_dir = _make_fake_torch_dir(tmp_path / "e2e_torch")
        existing_pp = os.environ.get("PYTHONPATH", "")
        monkeypatch.setenv(
            "PYTHONPATH",
            os.pathsep.join(
                p
                for p in [str(fake_torch_dir), str(REPO_PYTHON_ROOT), existing_pp]
                if p
            ),
        )
        monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_WARMUP_ITERS", "1")
        monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_BENCH_ITERS", "2")

        fx_cu = _make_sample_capture_unit(
            kind="fx_subgraph",
            capture_id="cap_fx_e2e",
            ir_hash16="abcdef0123456789",
        )
        key = fx_cu["localKernelKey"]
        assert validate_capture_unit(fx_cu)["captureId"] == "cap_fx_e2e"

        plugin_code = f"""
from __future__ import annotations
import time

class _E2EStatsHandle:
    def __init__(self, key: str):
        self.key = key
        self.forged_executions = 0
        self.fallback_executions = 0

    def snapshot(self):
        return {{
            self.key: {{
                "applicable_invocations": self.forged_executions + self.fallback_executions,
                "forged_executions": self.forged_executions,
                "fallback_executions": self.fallback_executions,
                "shape_mismatches": 0,
            }}
        }}

def discover_and_probe(engine_ctx, budget):
    return {{
        "capture_units": [{fx_cu!r}],
        "capabilities": {{"engine": "vLLM", "architecture": "sm_90a"}},
    }}

def build_stock_callable(capture_unit):
    scale = float((capture_unit.get("scalars") or {{}}).get("scale", 2.0))
    def _stock(x):
        time.sleep(0.002)
        return (x + 1.0) * scale
    return _stock

def generate_inputs(capture_unit, bucket_axes, *, stress_profile=None, device="cpu", seed=0):
    import torch
    x = torch.randn_seeded((4, 128), dtype=torch.bfloat16, device=device, seed=seed)
    return ([x], {{}})

def install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter):
    keys = device_launcher_adapter.list_keys()
    assert keys == [{key!r}]
    handle = _E2EStatsHandle(keys[0])
    launcher = device_launcher_adapter.build_launcher(
        keys[0], backend=engine_ctx["backend"]
    )
    assert isinstance(launcher, object)
    engine_ctx["dispatch_handle"] = handle
    return handle
"""
        plugin_dir = _stage_plugin_bundle(
            tmp_path / "e2e_plugin",
            package_name="e2e_mock_plugin_1",
            plugin_source=plugin_code,
        )
        monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(plugin_dir))

        # Step 1: /gpustack/v1/probe emits CaptureUnit (fx_subgraph).
        latch = BootLatch(require_ack=False)
        pm = ProbeManager(
            backend=_FakeProbeBackend(),
            latch=latch,
            staging_root=tmp_path / "e2e_probe_shm",
            cooldown_seconds=0.0,
            sweep_on_init=False,
        )
        code, resp = asyncio.run(
            pm.start_probe(
                {
                    "expected_boot_id": latch.boot_id,
                    "steps": 4,
                    "engine_version": "0.8.5",
                    "manufacturer": "nvidia",
                    "architecture": "sm_90a",
                }
            )
        )
        assert code == 200
        assert resp["state"] == "completed"
        probe_payload = resp["payload"]
        assert probe_payload is not None
        assert probe_payload["diagnostics"]["engine_plugin_active"] is True
        emitted_cus = probe_payload["capture_units"]
        assert len(emitted_cus) == 1
        assert emitted_cus[0]["localKernelKey"] == key

        # Step 2: forge_verifier verifies candidate against plugin stock-op replay.
        in_dir = tmp_path / "e2e_in"
        out_dir = tmp_path / "e2e_out"
        rep_path = tmp_path / "e2e_verified" / "verification-report.json"
        (in_dir / "capture-units").mkdir(parents=True)
        (out_dir / "solutions").mkdir(parents=True)
        (out_dir / "kernels" / "fx_e2e").mkdir(parents=True)
        (in_dir / "capture-units" / "cap_fx_e2e.json").write_text(
            json.dumps(emitted_cus[0]), encoding="utf-8"
        )
        (in_dir / "forge-request.json").write_text(
            json.dumps(
                {
                    "engine": "vLLM",
                    "engineVersion": "0.8.5",
                    "manufacturer": "nvidia",
                    "architecture": "sm_90a",
                    "minSpeedupRatio": 1.05,
                    "atol": 0.01,
                    "rtol": 0.01,
                    "targetKernelKeys": [key],
                    "captureUnits": emitted_cus,
                }
            ),
            encoding="utf-8",
        )
        cand_py = out_dir / "kernels" / "fx_e2e" / "kernel.py"
        cand_py.write_text(
            "def run(x):\n    return (x + 1.0) * 2.0\n", encoding="utf-8"
        )
        sol_json = out_dir / "solutions" / "fx_e2e.json"
        sol_json.write_text(json.dumps({"name": "fx_e2e"}), encoding="utf-8")
        (out_dir / "dispatch-manifest.json").write_text(
            json.dumps(
                {
                    "schemaVersion": "gpustack-forge-dispatch/v1",
                    "compatibility": {
                        "engine": "vLLM",
                        "engineVersion": "0.8.5",
                        "manufacturer": "nvidia",
                        "architecture": "sm_90a",
                    },
                    "entries": [
                        {
                            "localKernelKey": key,
                            "definition": "cap_fx_e2e",
                            "libraryPath": "kernels/fx_e2e/kernel.py",
                            "librarySha256": _sha256_prefixed(cand_py.read_bytes()),
                            "solutionPath": "solutions/fx_e2e.json",
                            "solutionSha256": _sha256_prefixed(sol_json.read_bytes()),
                            "entrypoint": "run",
                            "irHash16": "abcdef0123456789",
                        }
                    ],
                }
            ),
            encoding="utf-8",
        )
        verify_res = verify_forge_output(
            input_dir=in_dir,
            output_dir=out_dir,
            report_path=rep_path,
        )
        assert verify_res.overall_status == "PASSED", verify_res.to_dict()
        assert (
            json.loads(rep_path.read_text(encoding="utf-8"))["overallStatus"]
            == "PASSED"
        )

        # Step 3: serving Pod kernel_loader loads verified device_aot bundle and installs plugin dispatch.
        serve_dir = tmp_path / "e2e_serve_kernels"
        (serve_dir / "kernels" / "fx_e2e").mkdir(parents=True)
        (serve_dir / "solutions").mkdir(parents=True)
        cubin = serve_dir / "kernels" / "fx_e2e" / "fused.cubin"
        cubin.write_bytes(_make_elf64_cubin(sm=90))
        lt_file = serve_dir / "kernels" / "fx_e2e" / "launch_table.json"
        lt_file.write_text(_make_capture_launch_table().to_json(), encoding="utf-8")
        s_sol = serve_dir / "solutions" / "fx_e2e.json"
        s_sol.write_text(json.dumps({"name": "fx_e2e"}), encoding="utf-8")
        (serve_dir / "dispatch-manifest.json").write_text(
            json.dumps(
                {
                    "schemaVersion": DISPATCH_MANIFEST_V2_SCHEMA_VERSION,
                    "compatibility": {
                        "engine": "vLLM",
                        "engineVersion": "0.8.5",
                        "manufacturer": "nvidia",
                        "architecture": "sm_90a",
                    },
                    "checksums": {
                        "kernels/fx_e2e/fused.cubin": _sha256_prefixed(
                            cubin.read_bytes()
                        ),
                        "kernels/fx_e2e/launch_table.json": _sha256_prefixed(
                            lt_file.read_bytes()
                        ),
                        "solutions/fx_e2e.json": _sha256_prefixed(s_sol.read_bytes()),
                    },
                    "entries": [
                        {
                            "localKernelKey": key,
                            "definition": "cap_fx_e2e",
                            "artifactFormat": ARTIFACT_FORMAT_DEVICE_AOT,
                            "solutionPath": "solutions/fx_e2e.json",
                            "solutionSha256": _sha256_prefixed(s_sol.read_bytes()),
                            "irHash16": "abcdef0123456789",
                            "deviceArtifact": {
                                "sourceDsl": "triton",
                                "deviceBinaryPath": "kernels/fx_e2e/fused.cubin",
                                "deviceBinarySha256": _sha256_prefixed(
                                    cubin.read_bytes()
                                ),
                                "launchTablePath": "kernels/fx_e2e/launch_table.json",
                                "launchTableSha256": _sha256_prefixed(
                                    lt_file.read_bytes()
                                ),
                                "maxWorkspaceBytes": 0,
                            },
                        }
                    ],
                }
            ),
            encoding="utf-8",
        )
        monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(serve_dir))
        reg = KernelDispatchRegistry()
        status = reg.load_from_env(
            engine="vLLM",
            engine_version="0.8.5",
            manufacturer="nvidia",
            architecture="sm_90a",
            force=True,
        )
        assert status.loaded_kernel_keys == [key]
        ctx: dict[str, Any] = {"backend": _StubDriverBackend()}
        handle = reg.install_plugin_dispatch(ctx)
        assert handle is not None
        handle.forged_executions += 5

        runtime_cfg_report = status.to_report()
        kstats = runtime_cfg_report["kernel_dispatch_stats"][key]
        assert kstats["compiled_hits"] == 5
        assert kstats["runtime_fallbacks"] == 0
        assert kstats["applicable_invocations"] == 5
    finally:
        reset_process_kernel_registry()


def test_kernel_loader_fails_closed_on_tampered_plugin(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    plugin_code = """
def discover_and_probe(engine_ctx, budget): return {}
def build_stock_callable(capture_unit): return lambda x: x
def generate_inputs(capture_unit, bucket_axes, *, stress_profile="normal", device="cpu", seed=0): return ([], {})
def install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter): return None
"""
    plugin_dir = _stage_plugin_bundle(
        tmp_path / "tampered_kl_plugin",
        package_name="tampered_kl_plugin_1",
        plugin_source=plugin_code,
    )
    (plugin_dir / "python" / "tampered_kl_plugin_1" / "plugin.py").write_text(
        plugin_code + "\n# tampered\n", encoding="utf-8"
    )
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(plugin_dir))

    # 1. Legacy-only manifest (rmsnorm) must NOT fail when a tampered plugin bundle is present.
    legacy_dir = tmp_path / "kl_legacy"
    (legacy_dir / "kernels" / "rms").mkdir(parents=True)
    (legacy_dir / "solutions").mkdir(parents=True)
    rms_key = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="rmsnorm",
        const_axes={"hidden_size": 128},
        input_dtypes=["bfloat16"],
        output_dtypes=["bfloat16"],
    )
    rms_py = legacy_dir / "kernels" / "rms" / "kernel.py"
    rms_py.write_text("def run(x): return x\n", encoding="utf-8")
    rms_sol = legacy_dir / "solutions" / "rms.json"
    rms_sol.write_text(json.dumps({"name": "rms"}), encoding="utf-8")
    (legacy_dir / "dispatch-manifest.json").write_text(
        json.dumps(
            {
                "schemaVersion": "gpustack-forge-dispatch/v1",
                "compatibility": {
                    "engine": "vLLM",
                    "engineVersion": "0.8.5",
                    "manufacturer": "nvidia",
                    "architecture": "sm_90a",
                },
                "entries": [
                    {
                        "localKernelKey": rms_key,
                        "definition": "rms",
                        "libraryPath": "kernels/rms/kernel.py",
                        "librarySha256": _sha256_prefixed(rms_py.read_bytes()),
                        "solutionPath": "solutions/rms.json",
                        "solutionSha256": _sha256_prefixed(rms_sol.read_bytes()),
                        "entrypoint": "run",
                    }
                ],
            }
        ),
        encoding="utf-8",
    )
    legacy_status = load_kernel_dispatch_manifest(
        legacy_dir,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert legacy_status.kernel_load_error is None
    assert legacy_status.loaded_kernel_keys == [rms_key]

    # 2. Manifest containing a capture-unit entry fails closed on tampered plugin.
    cu_dir = tmp_path / "kl_capture"
    cu_dir.mkdir()
    fx_key = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="fx_subgraph",
        const_axes={"hidden_size": 128},
        input_dtypes=["bfloat16"],
        output_dtypes=["bfloat16"],
        allow_capture_units=True,
    )
    (cu_dir / "dispatch-manifest.json").write_text(
        json.dumps(
            {
                "schemaVersion": "gpustack-forge-dispatch/v1",
                "compatibility": {
                    "engine": "vLLM",
                    "engineVersion": "0.8.5",
                    "manufacturer": "nvidia",
                    "architecture": "sm_90a",
                },
                "entries": [{"localKernelKey": fx_key}],
            }
        ),
        encoding="utf-8",
    )
    cu_status = load_kernel_dispatch_manifest(
        cu_dir,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert cu_status.kernel_load_error == UNSUPPORTED_KERNEL_ARTIFACT_ERROR


def test_plugin_dispatch_wrapped_handle_unwrapping_and_empty_per_key(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Unwrap handle from wrapped install_dispatch dicts and ignore empty perKey metadata."""
    from gpustack_engine_sentinel.kernel_loader import _extract_plugin_handle_stats

    reset_process_kernel_registry()
    try:
        key = format_local_kernel_key(
            engine="vLLM",
            engine_version="0.8.5",
            manufacturer="nvidia",
            arch="sm_90a",
            op_family="fx_subgraph",
            const_axes={"hidden_size": 128},
            input_dtypes=["bfloat16"],
            output_dtypes=["bfloat16"],
            allow_capture_units=True,
        )

        # Direct _extract_plugin_handle_stats checks: empty perKey returns {} cleanly,
        # never misinterpreting metadata fields as kernel keys.
        empty_wrapper = {
            "protocolVersion": FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
            "engine": "vLLM",
            "perKey": {},
        }
        assert _extract_plugin_handle_stats(empty_wrapper) == {}

        populated_wrapper = {
            "protocolVersion": FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
            "engine": "vLLM",
            "perKey": {
                key: {
                    "applicableInvocations": 3,
                    "forgedExecutions": 2,
                    "fallbackExecutions": 1,
                }
            },
        }
        extracted = _extract_plugin_handle_stats(populated_wrapper)
        assert list(extracted.keys()) == [key]
        assert extracted[key]["compiled_hits"] == 2
        assert extracted[key]["runtime_fallbacks"] == 1
        assert extracted[key]["applicable_invocations"] == 3

        # End-to-end install_plugin_dispatch returning wrapped snapshot dict with live handle.
        art_dir = tmp_path / "wrapped_art"
        (art_dir / "kernels" / "fx_wrap").mkdir(parents=True)
        (art_dir / "solutions").mkdir(parents=True)
        cubin = art_dir / "kernels" / "fx_wrap" / "fused.cubin"
        cubin.write_bytes(_make_elf64_cubin(sm=90))
        lt_path = art_dir / "kernels" / "fx_wrap" / "launch_table.json"
        lt_path.write_text(_make_capture_launch_table().to_json(), encoding="utf-8")
        sol_path = art_dir / "solutions" / "fx_wrap.json"
        sol_path.write_text(json.dumps({"name": "fx_wrap"}), encoding="utf-8")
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
                    "checksums": {
                        "kernels/fx_wrap/fused.cubin": _sha256_prefixed(
                            cubin.read_bytes()
                        ),
                        "kernels/fx_wrap/launch_table.json": _sha256_prefixed(
                            lt_path.read_bytes()
                        ),
                        "solutions/fx_wrap.json": _sha256_prefixed(
                            sol_path.read_bytes()
                        ),
                    },
                    "entries": [
                        {
                            "localKernelKey": key,
                            "definition": "fx_wrap",
                            "artifactFormat": ARTIFACT_FORMAT_DEVICE_AOT,
                            "solutionPath": "solutions/fx_wrap.json",
                            "solutionSha256": _sha256_prefixed(sol_path.read_bytes()),
                            "deviceArtifact": {
                                "sourceDsl": "triton",
                                "deviceBinaryPath": "kernels/fx_wrap/fused.cubin",
                                "deviceBinarySha256": _sha256_prefixed(
                                    cubin.read_bytes()
                                ),
                                "launchTablePath": "kernels/fx_wrap/launch_table.json",
                                "launchTableSha256": _sha256_prefixed(
                                    lt_path.read_bytes()
                                ),
                                "maxWorkspaceBytes": 0,
                            },
                        }
                    ],
                }
            ),
            encoding="utf-8",
        )

        plugin_code = f"""
from __future__ import annotations

class _LiveWrappedHandle:
    def __init__(self, key: str):
        self.key = key
        self.forged = 0

    def snapshot(self):
        if self.forged == 0:
            return {{
                "protocolVersion": {FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION!r},
                "engine": "vLLM",
                "perKey": {{}},
            }}
        return {{
            "protocolVersion": {FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION!r},
            "engine": "vLLM",
            "perKey": {{
                self.key: {{
                    "applicableInvocations": self.forged,
                    "forgedExecutions": self.forged,
                    "fallbackExecutions": 0,
                }}
            }},
        }}

def discover_and_probe(engine_ctx, budget):
    return {{"capture_units": []}}

def build_stock_callable(capture_unit):
    return lambda x: x

def generate_inputs(capture_unit, bucket_axes, *, stress_profile="normal", device="cpu", seed=0):
    return ([], {{}})

def install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter):
    keys = device_launcher_adapter.list_keys()
    live = _LiveWrappedHandle(keys[0])
    engine_ctx["live_handle"] = live
    return {{
        "protocolVersion": {FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION!r},
        "engine": "vLLM",
        "handle": live,
        "perKey": {{}},
    }}
"""
        plugin_dir = _stage_plugin_bundle(
            tmp_path / "wrapped_plugin",
            package_name="wrapped_dispatch_plugin_1",
            plugin_source=plugin_code,
        )
        monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(plugin_dir))
        monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(art_dir))

        reg = KernelDispatchRegistry()
        status = reg.load_from_env(
            engine="vLLM",
            engine_version="0.8.5",
            manufacturer="nvidia",
            architecture="sm_90a",
            force=True,
        )
        ctx: dict[str, Any] = {}
        wrapped_ret = reg.install_plugin_dispatch(ctx)
        assert isinstance(wrapped_ret, dict)
        assert status.plugin_dispatch_handles == [ctx["live_handle"]]

        # Before any hits, empty perKey leaves only the loaded kernel key with 0 counts.
        rep0 = status.to_report()
        assert list(rep0["kernel_dispatch_stats"].keys()) == [key]
        assert rep0["kernel_dispatch_stats"][key]["compiled_hits"] == 0

        # Live counter increment on unwrapped handle appears dynamically on next scrape.
        ctx["live_handle"].forged = 2
        rep1 = status.to_report()
        assert list(rep1["kernel_dispatch_stats"].keys()) == [key]
        assert rep1["kernel_dispatch_stats"][key]["compiled_hits"] == 2
        assert rep1["kernel_dispatch_stats"][key]["applicable_invocations"] == 2
        assert rep1["kernel_dispatch_stats"][key]["runtime_fallbacks"] == 0
        # Passing the wrapped dict itself directly to _extract_plugin_handle_stats also polls live.
        direct_live = _extract_plugin_handle_stats(wrapped_ret)
        assert list(direct_live.keys()) == [key]
        assert direct_live[key]["compiled_hits"] == 2
    finally:
        reset_process_kernel_registry()


def test_forge_verifier_passes_normal_stress_profile_by_default(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Ensure forge_verifier passes stress_profile='normal' (never None) by default."""
    fake_torch_dir = _make_fake_torch_dir(tmp_path / "strict_stress_torch")
    existing_pp = os.environ.get("PYTHONPATH", "")
    monkeypatch.setenv(
        "PYTHONPATH",
        os.pathsep.join(
            p for p in [str(fake_torch_dir), str(REPO_PYTHON_ROOT), existing_pp] if p
        ),
    )
    monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_WARMUP_ITERS", "1")
    monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_BENCH_ITERS", "2")

    cu = _make_sample_capture_unit(kind="fx_subgraph", capture_id="cap_fx_strict_sp")
    key = cu["localKernelKey"]
    seen_log = tmp_path / "seen_stress_profiles.jsonl"

    plugin_code = f"""
from __future__ import annotations
import json, time
from pathlib import Path

_SEEN_LOG = Path({str(seen_log)!r})

def discover_and_probe(engine_ctx, budget):
    return {{"capture_units": []}}

def build_stock_callable(capture_unit):
    scale = float((capture_unit.get("scalars") or {{}}).get("scale", 2.0))
    def _stock(x):
        time.sleep(0.002)
        return (x + 1.0) * scale
    return _stock

def generate_inputs(capture_unit, bucket_axes, *, stress_profile: str = "normal", device="cpu", seed=0):
    if not isinstance(stress_profile, str) or not stress_profile:
        raise TypeError(f"stress_profile must be a non-empty str, got {{stress_profile!r}}")
    with _SEEN_LOG.open("a", encoding="utf-8") as fh:
        fh.write(json.dumps(stress_profile) + "\\n")
    import torch
    x = torch.randn_seeded((4, 128), dtype=torch.bfloat16, device=device, seed=seed)
    return ([x], {{}})

def install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter):
    return None
"""
    plugin_dir = _stage_plugin_bundle(
        tmp_path / "strict_sp_plugin",
        package_name="strict_stress_profile_plugin_1",
        plugin_source=plugin_code,
    )
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(plugin_dir))

    in_dir = tmp_path / "strict_in"
    out_dir = tmp_path / "strict_out"
    rep_path = tmp_path / "strict_verified" / "verification-report.json"
    (in_dir / "capture-units").mkdir(parents=True)
    (out_dir / "solutions").mkdir(parents=True)
    (out_dir / "kernels" / "fx_sp").mkdir(parents=True)

    (in_dir / "capture-units" / "cap_fx_strict_sp.json").write_text(
        json.dumps(cu), encoding="utf-8"
    )
    (in_dir / "forge-request.json").write_text(
        json.dumps(
            {
                "engine": "vLLM",
                "engineVersion": "0.8.5",
                "manufacturer": "nvidia",
                "architecture": "sm_90a",
                "minSpeedupRatio": 1.05,
                "atol": 0.01,
                "rtol": 0.01,
                "targetKernelKeys": [key],
                "captureUnits": [cu],
            }
        ),
        encoding="utf-8",
    )
    cand_py = out_dir / "kernels" / "fx_sp" / "kernel.py"
    cand_py.write_text("def run(x):\n    return (x + 1.0) * 2.0\n", encoding="utf-8")
    sol_json = out_dir / "solutions" / "fx_sp.json"
    sol_json.write_text(json.dumps({"name": "fx_sp"}), encoding="utf-8")
    (out_dir / "dispatch-manifest.json").write_text(
        json.dumps(
            {
                "schemaVersion": "gpustack-forge-dispatch/v1",
                "compatibility": {
                    "engine": "vLLM",
                    "engineVersion": "0.8.5",
                    "manufacturer": "nvidia",
                    "architecture": "sm_90a",
                },
                "entries": [
                    {
                        "localKernelKey": key,
                        "definition": "cap_fx_strict_sp",
                        "libraryPath": "kernels/fx_sp/kernel.py",
                        "librarySha256": _sha256_prefixed(cand_py.read_bytes()),
                        "solutionPath": "solutions/fx_sp.json",
                        "solutionSha256": _sha256_prefixed(sol_json.read_bytes()),
                        "entrypoint": "run",
                    }
                ],
            }
        ),
        encoding="utf-8",
    )

    res = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
    )
    assert res.overall_status == "PASSED", res.to_dict()
    seen = [
        json.loads(line)
        for line in seen_log.read_text(encoding="utf-8").splitlines()
        if line.strip()
    ]
    assert "normal" in seen
    assert all(isinstance(sp, str) and sp for sp in seen)


def test_review_hardening_capture_unit_conflicts_kwargs_probe_timeout_and_manifest_deepcopy(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Verify conflict detection, strict kwarg placement, sync probe timeout, safe coercion, and deep copy."""
    from gpustack_engine_sentinel.forge_verifier import (
        _load_capture_units,
        _normalize_plugin_generated_inputs,
    )
    from gpustack_engine_sentinel.probe import is_excluded_operator

    # 1. Host-sync exclusion must not falsely exclude cudaMemcpyAsync / hipMemcpyAsync / aten::nonzero_numpy.
    assert is_excluded_operator("cudaMemcpy") is True
    assert is_excluded_operator("hipMemcpy") is True
    assert is_excluded_operator("aten::nonzero") is True
    assert is_excluded_operator("aten::nonzero.default") is True
    assert is_excluded_operator("cudaMemcpyAsync") is False
    assert is_excluded_operator("hipMemcpyAsync") is False
    assert is_excluded_operator("aten::nonzero_numpy") is False

    # 2. _load_capture_units allows identical duplicate (request + capture-units/) and rejects conflict.
    cu_a = _make_sample_capture_unit(kind="fx_subgraph", capture_id="cap_dup")
    cu_conflict = dict(
        cu_a, captureId="cap_dup_conflict", eliminatedIntermediateBytes=9999
    )
    in_same = tmp_path / "cu_same"
    (in_same / "capture-units").mkdir(parents=True)
    (in_same / "capture-units" / "cap_dup.json").write_text(
        json.dumps(cu_a), encoding="utf-8"
    )
    loaded_same = _load_capture_units(in_same, {"captureUnits": [cu_a]})
    assert cu_a["localKernelKey"] in loaded_same

    (in_same / "capture-units" / "cap_dup.json").write_text(
        json.dumps(cu_conflict), encoding="utf-8"
    )
    with pytest.raises(ValueError, match="Conflicting duplicate CaptureUnit"):
        _load_capture_units(in_same, {"captureUnits": [cu_a]})

    # 3. _normalize_plugin_generated_inputs places kwargs at declared index and fails closed on errors.
    cu_multi = {
        "inputs": [
            {"name": "x", "shape": [4], "dtype": "bf16"},
            {"name": "weight", "shape": [4], "dtype": "bf16"},
            {"name": "bias", "shape": [4], "dtype": "bf16"},
        ]
    }
    assert _normalize_plugin_generated_inputs(
        (["X"], {"bias": "B", "weight": "W"}), cu_multi
    ) == ["X", "W", "B"]
    with pytest.raises(ValueError, match="undeclared keyword"):
        _normalize_plugin_generated_inputs((["X"], {"extra": 1}), cu_multi)
    with pytest.raises(ValueError, match="collides with positional"):
        _normalize_plugin_generated_inputs((["X", "W"], {"weight": "W2"}), cu_multi)
    with pytest.raises(ValueError, match="omitted required positional"):
        _normalize_plugin_generated_inputs((["X"], {"bias": "B"}), cu_multi)

    # 4. Sync plugin discover_and_probe respects wall_clock_cap_seconds without blocking event loop.
    slow_code = """
import time
def discover_and_probe(engine_ctx, budget):
    time.sleep(0.5)
    return {"capture_units": []}
def build_stock_callable(capture_unit): return lambda x: x
def generate_inputs(capture_unit, bucket_axes, *, stress_profile="normal", device="cpu", seed=0): return ([], {})
def install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter): return None
"""
    slow_dir = _stage_plugin_bundle(
        tmp_path / "slow_plugin",
        package_name="slow_sync_plugin_1",
        plugin_source=slow_code,
    )
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(slow_dir))
    latch = BootLatch(require_ack=False)
    pm_slow = ProbeManager(
        backend=_FakeProbeBackend(),
        latch=latch,
        staging_root=tmp_path / "slow_shm",
        cooldown_seconds=0.0,
        wall_clock_cap_seconds=0.05,
        sweep_on_init=False,
    )
    with pytest.raises(SentinelError) as timeout_exc:
        asyncio.run(
            pm_slow.start_probe({"expected_boot_id": latch.boot_id, "steps": 3})
        )
    assert timeout_exc.value.error_code == "probe_timeout"

    # 5. Malformed numeric telemetry coerces safely, and non-list definitions raises structured SentinelError.
    cu_bad_nums = _make_sample_capture_unit(kind="fx_subgraph", capture_id="cap_nums")
    cu_bad_nums["observedDurationUs"] = "high"
    cu_bad_nums["gpuTimeSharePercent"] = "12%"
    cu_bad_nums["callCount"] = "many"
    bad_defs_code = f"""
def discover_and_probe(engine_ctx, budget):
    return {{"capture_units": [{cu_bad_nums!r}], "definitions": "not-a-list"}}
def build_stock_callable(capture_unit): return lambda x: x
def generate_inputs(capture_unit, bucket_axes, *, stress_profile="normal", device="cpu", seed=0): return ([], {{}})
def install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter): return None
"""
    bad_defs_dir = _stage_plugin_bundle(
        tmp_path / "bad_defs_plugin",
        package_name="bad_defs_plugin_1",
        plugin_source=bad_defs_code,
    )
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(bad_defs_dir))
    pm_bad = ProbeManager(
        backend=_FakeProbeBackend(),
        latch=latch,
        staging_root=tmp_path / "bad_defs_shm",
        cooldown_seconds=0.0,
        sweep_on_init=False,
    )
    with pytest.raises(SentinelError) as bad_exc:
        asyncio.run(pm_bad.start_probe({"expected_boot_id": latch.boot_id, "steps": 3}))
    assert bad_exc.value.error_code == "engine_plugin_probe_failed"

    ok_nums_code = f"""
def discover_and_probe(engine_ctx, budget):
    return {{
        "capture_units": [{cu_bad_nums!r}],
        "diagnostics": {{"filtered_excluded_count": "nan"}},
    }}
def build_stock_callable(capture_unit): return lambda x: x
def generate_inputs(capture_unit, bucket_axes, *, stress_profile="normal", device="cpu", seed=0): return ([], {{}})
def install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter): return None
"""
    ok_nums_dir = _stage_plugin_bundle(
        tmp_path / "ok_nums_plugin",
        package_name="ok_nums_plugin_1",
        plugin_source=ok_nums_code,
    )
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(ok_nums_dir))
    pm_ok = ProbeManager(
        backend=_FakeProbeBackend(),
        latch=latch,
        staging_root=tmp_path / "ok_nums_shm",
        cooldown_seconds=0.0,
        sweep_on_init=False,
    )
    code_ok, resp_ok = asyncio.run(
        pm_ok.start_probe({"expected_boot_id": latch.boot_id, "steps": 3})
    )
    assert code_ok == 200
    assert resp_ok["payload"]["bottlenecks"][0]["gpu_time_us"] == 0.0
    assert resp_ok["payload"]["bottlenecks"][0]["call_count"] == 1

    # 6. install_plugin_dispatch deep-copies dispatch_manifest so plugin mutation cannot corrupt status.
    mutating_code = """
def discover_and_probe(engine_ctx, budget): return {}
def build_stock_callable(capture_unit): return lambda x: x
def generate_inputs(capture_unit, bucket_axes, *, stress_profile="normal", device="cpu", seed=0): return ([], {})
def install_dispatch(engine_ctx, dispatch_manifest, device_launcher_adapter):
    dispatch_manifest["entries"].clear()
    dispatch_manifest["compatibility"]["engine"] = "mutated"
    return None
"""
    mut_dir = _stage_plugin_bundle(
        tmp_path / "mut_plugin",
        package_name="mut_dispatch_plugin_1",
        plugin_source=mutating_code,
    )
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(mut_dir))
    art_dir = tmp_path / "mut_art"
    (art_dir / "kernels" / "fx_m").mkdir(parents=True)
    (art_dir / "solutions").mkdir(parents=True)
    cubin = art_dir / "kernels" / "fx_m" / "fused.cubin"
    cubin.write_bytes(_make_elf64_cubin(sm=90))
    lt_path = art_dir / "kernels" / "fx_m" / "launch_table.json"
    lt_path.write_text(_make_capture_launch_table().to_json(), encoding="utf-8")
    sol_path = art_dir / "solutions" / "fx_m.json"
    sol_path.write_text(json.dumps({"name": "fx_m"}), encoding="utf-8")
    fx_k = cu_a["localKernelKey"]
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
                "checksums": {
                    "kernels/fx_m/fused.cubin": _sha256_prefixed(cubin.read_bytes()),
                    "kernels/fx_m/launch_table.json": _sha256_prefixed(
                        lt_path.read_bytes()
                    ),
                    "solutions/fx_m.json": _sha256_prefixed(sol_path.read_bytes()),
                },
                "entries": [
                    {
                        "localKernelKey": fx_k,
                        "definition": "fx_m",
                        "artifactFormat": ARTIFACT_FORMAT_DEVICE_AOT,
                        "solutionPath": "solutions/fx_m.json",
                        "solutionSha256": _sha256_prefixed(sol_path.read_bytes()),
                        "deviceArtifact": {
                            "sourceDsl": "triton",
                            "deviceBinaryPath": "kernels/fx_m/fused.cubin",
                            "deviceBinarySha256": _sha256_prefixed(cubin.read_bytes()),
                            "launchTablePath": "kernels/fx_m/launch_table.json",
                            "launchTableSha256": _sha256_prefixed(lt_path.read_bytes()),
                            "maxWorkspaceBytes": 0,
                        },
                    }
                ],
            }
        ),
        encoding="utf-8",
    )
    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(art_dir))
    reg = KernelDispatchRegistry()
    st = reg.load_from_env(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
        force=True,
    )
    reg.install_plugin_dispatch({})
    assert st.dispatch_manifest is not None
    assert len(st.dispatch_manifest["entries"]) == 1
    assert st.dispatch_manifest["compatibility"]["engine"] == "vLLM"


def test_seeded_gpu_recipe_ipc_avoids_large_tensor_serialization_and_materializes_deterministically(
    tmp_path: Path,
) -> None:
    """201M-element MoE weights write a ~2 KB JSON recipe instead of 402 MB raw tensors."""
    import types

    from gpustack_engine_sentinel.forge_verifier import (
        SeededInputRecipe,
        _estimate_capture_unit_input_bytes,
        _load_tensor_payload,
        _read_seeded_recipe_if_present,
        _write_seeded_recipe,
    )

    moe_cu = _make_sample_capture_unit(
        kind="custom_op",
        capture_id="cap_moe_gemm",
    )
    moe_cu["localKernelKey"] = (
        "vllm/0.34.0/nvidia/sm_89/moe_grouped_gemm/0123456789abcdef"
    )
    moe_cu["inputs"] = [
        {"name": "x", "shape": ["num_tokens", 2048], "dtype": "bfloat16"},
        {"name": "w1", "shape": [128, 768, 2048], "dtype": "bfloat16"},
        {"name": "w2", "shape": [128, 2048, 768], "dtype": "bfloat16"},
        {"name": "topk_ids", "shape": ["num_tokens", 8], "dtype": "int32"},
        {"name": "topk_weights", "shape": ["num_tokens", 8], "dtype": "float32"},
    ]
    moe_cu["outputs"] = [
        {"name": "y", "shape": ["num_tokens", 2048], "dtype": "bfloat16"}
    ]
    moe_cu["axes"] = {"num_tokens": {"type": "var", "default": 128}}
    est = _estimate_capture_unit_input_bytes(moe_cu, {"num_tokens": 128})
    # 2 * 128 * 768 * 2048 * 2 bytes = 768 MiB >> 16 MiB threshold.
    assert est > 768 * 1024 * 1024

    recipe = SeededInputRecipe(
        capture_unit=moe_cu,
        bucket_axes={"num_tokens": 128},
        stress_profile="normal",
        seed=424242,
        estimated_bytes=est,
    )
    recipe_path = tmp_path / "moe_in.bin"
    _write_seeded_recipe(recipe, recipe_path)
    # File on disk must be tiny JSON (< 4 KB), never raw 800 MB tensors!
    assert recipe_path.stat().st_size < 4096

    parsed = _read_seeded_recipe_if_present(recipe_path)
    assert parsed is not None
    assert parsed.seed == 424242
    assert parsed.estimated_bytes == est

    seen_calls: list[tuple[str, int, str]] = []

    class _RecipePlugin:
        def generate_inputs(
            self,
            cu: dict[str, Any],
            axes: dict[str, Any],
            *,
            stress_profile: str | None = None,
            device: str = "cpu",
            seed: int = 0,
        ) -> list[Any]:
            seen_calls.append((device, seed, str(stress_profile)))
            # Deterministic synthetic return keyed by seed.
            return [f"tensor:{cu['captureId']}:{axes['num_tokens']}:{device}:{seed}"]

    fake_torch = types.SimpleNamespace()
    mat_parent = _load_tensor_payload(
        fake_torch,
        recipe_path,
        device="cuda",
        engine_plugin=_RecipePlugin(),  # type: ignore[arg-type]
    )
    mat_child = _load_tensor_payload(
        fake_torch,
        recipe_path,
        device="cuda",
        engine_plugin=_RecipePlugin(),  # type: ignore[arg-type]
    )
    assert mat_parent == mat_child == ["tensor:cap_moe_gemm:128:cuda:424242"]
    assert seen_calls == [("cuda", 424242, "normal"), ("cuda", 424242, "normal")]

    # Without an active plugin, seeded recipe fails closed.
    with pytest.raises(RuntimeError, match="ENGINE_PLUGIN_REQUIRED"):
        _load_tensor_payload(fake_torch, recipe_path, device="cuda", engine_plugin=None)

    # Parent output loads pass allow_recipe=False so candidate outputs cannot trigger recipe parsing.
    _load_tensor_payload(
        fake_torch,
        recipe_path,
        device="cpu",
        engine_plugin=_RecipePlugin(),  # type: ignore[arg-type]
        allow_recipe=False,
    )
    assert len(seen_calls) == 2

    # Dict-form CaptureUnit inputs must estimate non-zero bytes identically to list-form inputs.
    from gpustack_engine_sentinel.forge_verifier import (
        _estimate_capture_unit_input_bytes,
    )

    dict_cu = {
        "axes": {
            "num_tokens": {"type": "var"},
            "hidden_size": {"type": "const", "value": 2048},
        },
        "inputs": {
            "x": {"shape": ["num_tokens", "hidden_size"], "dtype": "bfloat16"},
            "weights": {"shape": [128, 768, 2048], "dtype": "bfloat16"},
        },
    }
    assert (
        _estimate_capture_unit_input_bytes(dict_cu, {"num_tokens": 128})
        > 16 * 1024 * 1024
    )

    # ProbeManager._apply_backend_result accepts both "payload" and "raw_probe",
    # and _enforce_payload_budget trims oversized raw_events / raw_model_metadata.
    from gpustack_engine_sentinel.probe import ProbeManager, _enforce_payload_budget

    pm = ProbeManager(
        backend=types.SimpleNamespace(),
        latch=types.SimpleNamespace(boot_id="boot-test"),
        staging_root=tmp_path / "shm",
    )
    pm._apply_backend_result(
        {
            "status": "completed",
            "raw_probe": {"raw_events": [{"name": "vllm::rms_norm"}]},
        }
    )
    assert pm._record.state == "completed"
    assert pm._record.payload is not None
    assert pm._record.payload["raw_events"][0]["name"] == "vllm::rms_norm"

    oversized_raw = {
        "raw_events": [
            {"name": f"vllm::op_{i}_" + ("x" * 120), "total_us": float(500 - i)}
            for i in range(100)
        ],
        "raw_model_metadata": {
            "live_modules": [
                {"name": f"layers.{i}", "weight_shapes": {"w": [4096, 4096]}}
                for i in range(100)
            ],
            "hf_config": {f"k{i}": i for i in range(100)},
        },
    }
    trimmed_raw = _enforce_payload_budget(oversized_raw, max_bytes=2048)
    assert len(json.dumps(trimmed_raw, separators=(",", ":")).encode("utf-8")) <= 2048
    assert len(trimmed_raw["raw_events"]) < 100
    assert len(trimmed_raw["raw_model_metadata"]["live_modules"]) < 100


def test_delete_probe_aborts_blocked_sync_plugin_probe_without_lock_starvation(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """DELETE /gpustack/v1/probe must abort a slow sync plugin probe immediately without waiting for wall_clock_cap."""
    import asyncio
    import threading
    import time
    import types

    from gpustack_engine_sentinel import probe as probe_mod
    from gpustack_engine_sentinel.probe import ProbeManager

    entered = threading.Event()
    release = threading.Event()
    aborted_ids: list[str] = []

    class _SlowSyncPlugin:
        protocol_version = "gpustack-forge-engine-plugin/v1"

        def discover_and_probe(
            self, engine_ctx: dict[str, Any], budget: dict[str, Any]
        ) -> dict[str, Any]:
            del engine_ctx, budget
            entered.set()
            release.wait(timeout=10.0)
            return {"definitions": [], "workloads": [], "bottlenecks": []}

    class _FakeBackend:
        engine = "vllm"

        async def check_live(self) -> tuple[bool, bool, dict[str, Any]]:
            return True, False, {}

        async def abort_probe(self, spec: dict[str, Any]) -> dict[str, Any]:
            aborted_ids.append(str(spec.get("probe_id") or ""))
            return {"ok": True}

    class _FakeLatch:
        boot_id = "boot-abort-test"

        def check_expected_boot_id(self, expected: str | None) -> None:
            del expected

        def snapshot(self) -> Any:
            return types.SimpleNamespace(boot_id=self.boot_id, paused=False)

    monkeypatch.setattr(probe_mod, "load_engine_plugin", lambda: _SlowSyncPlugin())
    pm = ProbeManager(
        backend=_FakeBackend(),
        latch=_FakeLatch(),
        staging_root=tmp_path / "shm",
        cooldown_seconds=0.0,
        wall_clock_cap_seconds=10.0,
    )

    async def _run() -> None:
        start_task = asyncio.create_task(
            pm.start_probe({"expected_boot_id": "boot-abort-test", "steps": 3})
        )
        deadline = time.monotonic() + 2.0
        while not entered.is_set():
            if start_task.done():
                # Surface any startup exception immediately instead of spinning forever.
                await start_task
                raise AssertionError("start_task finished before plugin entered")
            assert time.monotonic() < deadline, (
                "timed out waiting for sync plugin to enter"
            )
            await asyncio.sleep(0.01)

        t0 = time.monotonic()
        status, resp = await pm.delete_probe()
        elapsed = time.monotonic() - t0
        release.set()

        assert status == 200
        assert resp["state"] == "aborted"
        assert elapsed < 2.0, f"delete_probe blocked on lock for {elapsed:.2f}s"
        assert len(aborted_ids) == 1
        await start_task

    asyncio.run(_run())


def test_sync_plugin_timeout_enforces_cooldown_and_defers_staging_purge(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Sync plugin timeout must keep staging_dir intact until the worker exits and still enforce cooldown."""
    import asyncio
    import threading
    import time
    import types

    from gpustack_engine_sentinel import probe as probe_mod
    from gpustack_engine_sentinel.probe import ProbeManager
    from gpustack_engine_sentinel.protocol import ProbeCooldownError, SentinelError

    entered = threading.Event()
    release = threading.Event()
    exited = threading.Event()
    observed_staging: list[Path] = []
    dir_existed_before_exit: list[bool] = []

    class _HangingSyncPlugin:
        protocol_version = "gpustack-forge-engine-plugin/v1"

        def discover_and_probe(
            self, engine_ctx: dict[str, Any], budget: dict[str, Any]
        ) -> dict[str, Any]:
            del budget
            sdir = Path(str(engine_ctx["staging_dir"]))
            observed_staging.append(sdir)
            (sdir / "trace.tmp").write_text("in-flight", encoding="utf-8")
            entered.set()
            release.wait(timeout=5.0)
            dir_existed_before_exit.append(sdir.is_dir())
            exited.set()
            return {"definitions": [], "workloads": [], "bottlenecks": []}

    class _FakeBackend:
        engine = "vllm"

        async def check_live(self) -> tuple[bool, bool, dict[str, Any]]:
            return True, False, {}

        async def abort_probe(self, spec: dict[str, Any]) -> dict[str, Any]:
            del spec
            return {"ok": True}

    class _FakeLatch:
        boot_id = "boot-timeout-test"

        def check_expected_boot_id(self, expected: str | None) -> None:
            del expected

        def snapshot(self) -> Any:
            return types.SimpleNamespace(boot_id=self.boot_id, paused=False)

    monkeypatch.setattr(probe_mod, "load_engine_plugin", lambda: _HangingSyncPlugin())
    pm = ProbeManager(
        backend=_FakeBackend(),
        latch=_FakeLatch(),
        staging_root=tmp_path / "shm",
        cooldown_seconds=60.0,
        wall_clock_cap_seconds=0.1,
    )

    async def _run() -> None:
        with pytest.raises(SentinelError) as exc_info:
            await pm.start_probe({"expected_boot_id": "boot-timeout-test", "steps": 3})
        assert exc_info.value.error_code == "probe_timeout"

        # Cooldown MUST still be enforced immediately after a timed-out probe.
        with pytest.raises(ProbeCooldownError):
            await pm.start_probe({"expected_boot_id": "boot-timeout-test", "steps": 3})

        # Worker is still running; staging_dir must not have been raced/deleted yet.
        assert entered.is_set()
        assert observed_staging and observed_staging[0].is_dir()

        release.set()
        assert exited.wait(timeout=2.0)
        # Wait briefly for worker's finally block to finish deferred purge_probe_dir.
        deadline = time.monotonic() + 2.0
        while observed_staging[0].exists() and time.monotonic() < deadline:
            await asyncio.sleep(0.01)
        assert dir_existed_before_exit == [True]
        assert not observed_staging[0].exists()

    asyncio.run(_run())


def test_single_op_custom_op_capture_unit_with_canonical_op_family_key_and_model_runner_hook(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Single-op kind='custom_op' accepts canonical keys (e.g. moe_grouped_gemm) and
    GPUModelRunner.load_model automatically installs plugin dispatch."""
    import types

    from gpustack_engine_sentinel.forge_verifier import (
        _validate_entry_op_and_capture_unit,
    )
    from gpustack_engine_sentinel.kernel_loader import (
        patch_vllm_gpu_model_runner_module,
    )
    from gpustack_engine_sentinel.probe import parse_local_kernel_key

    cu = _make_sample_capture_unit(
        kind="custom_op",
        capture_id="cap_single_moe",
    )
    cu["localKernelKey"] = "vllm/0.34.0/nvidia/sm_89/moe_grouped_gemm/fedcba9876543210"
    key = cu["localKernelKey"]
    parsed = parse_local_kernel_key(key, allow_capture_units=True)
    stub_plugin = types.SimpleNamespace(manifest=types.SimpleNamespace(name="stub"))
    is_cap, resolved_cu = _validate_entry_op_and_capture_unit(
        raw_key=key,
        parsed_key=parsed,
        entry={"localKernelKey": key},
        capture_units={key: cu},
        active_plugin=stub_plugin,  # type: ignore[arg-type]
        require_plugin=True,
    )
    assert is_cap is True
    assert resolved_cu == cu

    # Missing plugin fails closed when require_plugin=True.
    with pytest.raises(ValueError, match="ENGINE_PLUGIN_REQUIRED"):
        _validate_entry_op_and_capture_unit(
            raw_key=key,
            parsed_key=parsed,
            entry={"localKernelKey": key},
            capture_units={key: cu},
            active_plugin=None,
            require_plugin=True,
        )

    # Missing CaptureUnit fails closed when require_plugin=True.
    with pytest.raises(ValueError, match="CAPTURE_UNIT_MISSING"):
        _validate_entry_op_and_capture_unit(
            raw_key=key,
            parsed_key=parsed,
            entry={"localKernelKey": key},
            capture_units={},
            active_plugin=stub_plugin,  # type: ignore[arg-type]
            require_plugin=True,
        )

    # GPUModelRunner.load_model automatically triggers ensure_process_kernels_loaded + install_plugin_dispatch.
    installed_ctxs: list[dict[str, Any]] = []
    import gpustack_engine_sentinel.kernel_loader as kl

    monkeypatch.setattr(
        kl,
        "ensure_process_kernels_loaded",
        lambda **_kw: kl.KernelLoadStatus(configured=True, loaded_kernel_keys=[key]),
    )
    monkeypatch.setattr(
        kl.get_process_kernel_registry(),
        "install_plugin_dispatch",
        lambda ctx, **_kw: installed_ctxs.append(dict(ctx)) or True,
    )

    class _DummyGPUModelRunner:
        def __init__(self) -> None:
            self.model: Any = None

        def load_model(self) -> str:
            self.model = object()
            return "loaded"

    fake_mod = types.ModuleType("vllm.v1.worker.gpu_model_runner")
    fake_mod.GPUModelRunner = _DummyGPUModelRunner  # type: ignore[attr-defined]
    patch_vllm_gpu_model_runner_module(fake_mod)

    runner = _DummyGPUModelRunner()
    assert runner.load_model() == "loaded"
    assert len(installed_ctxs) == 2
    assert installed_ctxs[0]["phase"] == "pre_load"
    assert installed_ctxs[0]["engine"] == "vLLM"
    assert installed_ctxs[0]["model_runner"] is runner
    assert installed_ctxs[0]["model"] is None
    assert installed_ctxs[1]["phase"] == "post_load"
    assert installed_ctxs[1]["engine"] == "vLLM"
    assert installed_ctxs[1]["model_runner"] is runner
    assert installed_ctxs[1]["model"] is runner.model

    # _normalize_plugin_generated_inputs admits declared CaptureUnit scalar kwargs (e.g. eps)
    # while still rejecting truly undeclared kwargs.
    from gpustack_engine_sentinel.forge_verifier import (
        _normalize_plugin_generated_inputs,
    )

    cu_with_eps = {
        "inputs": [{"name": "x"}, {"name": "weight"}],
        "scalars": [{"name": "eps", "dtype": "float32", "value": 1e-6}],
    }
    assert _normalize_plugin_generated_inputs(
        (["t_x", "t_w"], {"eps": 1e-6}), cu_with_eps
    ) == [
        "t_x",
        "t_w",
    ]
    with pytest.raises(ValueError, match="undeclared keyword argument"):
        _normalize_plugin_generated_inputs((["t_x", "t_w"], {"bogus": 1}), cu_with_eps)


def test_probe_manager_passes_max_subgraph_nodes_and_preserves_plugin_extensions(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    import asyncio
    import types

    from gpustack_engine_sentinel import probe as probe_mod
    from gpustack_engine_sentinel.probe import ProbeManager

    seen_budgets: list[dict[str, Any]] = []

    class _BudgetPlugin:
        protocol_version = "gpustack-forge-engine-plugin/v1"

        def discover_and_probe(
            self, engine_ctx: dict[str, Any], budget: dict[str, Any]
        ) -> dict[str, Any]:
            del engine_ctx
            seen_budgets.append(dict(budget))
            return {
                "definitions": [],
                "workloads": [],
                "bottlenecks": [],
                "model_profile": {
                    "numLayers": 32,
                    "pluginExtensions": {
                        "schemaVersion": "gpustack-forge-structural-profile/v1",
                        "compilerState": {"maxGraphCaptureTokens": 256},
                    },
                },
            }

    class _FakeBackend:
        engine = "vllm"

        async def check_live(self) -> tuple[bool, bool, dict[str, Any]]:
            return True, False, {}

    class _FakeLatch:
        boot_id = "boot-budget-test"

        def check_expected_boot_id(self, expected: str | None) -> None:
            del expected

        def snapshot(self) -> Any:
            return types.SimpleNamespace(boot_id=self.boot_id, paused=False)

    monkeypatch.setattr(probe_mod, "load_engine_plugin", lambda: _BudgetPlugin())
    pm = ProbeManager(
        backend=_FakeBackend(),
        latch=_FakeLatch(),
        staging_root=tmp_path / "shm",
        cooldown_seconds=0.0,
        wall_clock_cap_seconds=10.0,
    )
    status, resp = asyncio.run(
        pm.start_probe({"expected_boot_id": "boot-budget-test", "steps": 3})
    )
    assert status == 200
    assert resp["state"] == "completed"
    assert seen_budgets and seen_budgets[0]["max_subgraph_nodes"] == 12
    assert resp["payload"]["model_profile"]["plugin_extensions"] == {
        "schemaVersion": "gpustack-forge-structural-profile/v1",
        "compilerState": {"maxGraphCaptureTokens": 256},
    }


def test_plugin_adapter_admits_verified_python_source_with_checksum_metering_and_report(
    tmp_path: Path,
) -> None:
    """PluginDeviceLauncherAdapter admits checksum-verified python_source overrides cleanly.

    Verifies:
    - Unchecksummed python_source entries (empty library_sha256) are rejected by list_keys/get_override.
    - Verified python_source entries are exposed via build_callable (not build_launcher / build_inplace_callable).
    - wraps(inner, updated=()) preserves inspect.signature without leaking inner.__dict__ attributes.
    - defer_metering=True leaves terminal hit/fallback attribution to the plugin hook.
    - LAUNCH_NO_BUCKET exceptions never increment runtime_fallbacks.
    - Integrated status.to_report() with a shared-adapter plugin handle reports exact 1x eager_hits
      (never phantom compiled_hits, never 2x double-counted, never CUDAGraph capture inflated).
    - Tampered content, symlinks, and ELF bytes fail closed in load_callable().
    """
    import hashlib
    import inspect
    import types

    from gpustack_engine_sentinel.kernel_loader import (
        KernelDispatchRegistry,
        KernelLoadStatus,
        LoadedKernelOverride,
        _get_capture_stack,
    )

    key = "vllm/0.36/nvidia/sm_90/moe_grouped_gemm/091343f6fe56c605"
    kernel_py = tmp_path / "kernel.py"
    kernel_py.write_text(
        "def run(x, w1, w2, w1_scale, w2_scale, topk_weights, topk_ids, expert_map):\n"
        "    if x == 'boom':\n"
        "        raise RuntimeError('kernel_failed')\n"
        "    if x == 'no_bucket':\n"
        "        raise RuntimeError('LAUNCH_NO_BUCKET:64')\n"
        "    return ('forged', x, expert_map)\n"
        "run.launch_table = 'spoofed_attr'\n",
        encoding="utf-8",
    )
    digest = f"sha256:{hashlib.sha256(kernel_py.read_bytes()).hexdigest()}"

    # 1. Unchecksummed python_source override MUST be rejected by PluginDeviceLauncherAdapter.
    unverified_ov = LoadedKernelOverride(
        local_kernel_key=key,
        op_family="moe_grouped_gemm",
        definition="moe_grouped_gemm_091343f6fe56c605",
        library_path=kernel_py,
        entrypoint="run",
        dispatchable=True,
        artifact_format="python_source",
        library_sha256="",
    )
    reg_unv = KernelDispatchRegistry()
    st_unv = KernelLoadStatus(
        configured=True,
        loaded_kernel_keys=[key],
        overrides={key: unverified_ov},
    )
    reg_unv._status = st_unv
    ad_unv = PluginDeviceLauncherAdapter(reg_unv, st_unv)
    assert ad_unv.list_keys() == []
    assert ad_unv.get_override(key) is None
    with pytest.raises(ValueError, match="No verified dispatchable kernel override"):
        ad_unv.build_callable(key)

    # 2. Checksum-verified python_source override is admitted via build_callable only.
    ov = LoadedKernelOverride(
        local_kernel_key=key,
        op_family="moe_grouped_gemm",
        definition="moe_grouped_gemm_091343f6fe56c605",
        library_path=kernel_py,
        entrypoint="run",
        dispatchable=True,
        artifact_format="python_source",
        library_sha256=digest,
    )
    reg = KernelDispatchRegistry()
    status = KernelLoadStatus(
        configured=True,
        dispatch_manifest_digest="sha256:manifest123",
        loaded_kernel_keys=[key],
        overrides={key: ov},
        key_artifact_formats={key: "python_source"},
    )
    reg._status = status
    adapter = PluginDeviceLauncherAdapter(reg, status)

    assert adapter.list_keys() == [key]
    assert adapter.get_override(key) is ov
    with pytest.raises(ValueError, match="device_aot"):
        adapter.build_launcher(key)
    assert adapter.build_inplace_callable(key) is None

    bound_graph = types.SimpleNamespace(_gpustack_bound_kernels=[])
    cap_state = {"capturing": False}
    fake_torch = types.SimpleNamespace(
        cuda=types.SimpleNamespace(
            is_current_stream_capturing=lambda: cap_state["capturing"],
        )
    )

    fallback_calls: list[tuple[Any, ...]] = []

    def _stock(*args: Any, **kwargs: Any) -> Any:
        del kwargs
        fallback_calls.append(args)
        return ("stock", args[0])

    fn = adapter.build_callable(key, stock_fallback=_stock, torch_module=fake_torch)
    assert getattr(fn, "_gpustack_metered_callable", False) is True
    assert getattr(fn, "_gpustack_artifact_format", None) == "python_source"
    # updated=() prevents arbitrary inner.__dict__ attributes from spoofing device_aot launchers.
    assert not hasattr(fn, "launch_table")
    assert tuple(inspect.signature(fn).parameters.keys()) == (
        "x",
        "w1",
        "w2",
        "w1_scale",
        "w2_scale",
        "topk_weights",
        "topk_ids",
        "expert_map",
    )

    # 3. Eager hit + CUDAGraph capture + LAUNCH_NO_BUCKET passthrough + real error.
    assert fn("in1", 1, 2, 3, 4, 5, 6, "emap0") == ("forged", "in1", "emap0")
    st = reg._stats[key]
    assert st.applicable_invocations == 1
    assert st.eager_hits == 1
    assert st.compiled_hits == 0
    assert st.graph_captures == 0

    cap_state["capturing"] = True
    cap_stack = _get_capture_stack()
    cap_stack.append(bound_graph)
    try:
        assert fn("in2", 1, 2, 3, 4, 5, 6, "emap1") == ("forged", "in2", "emap1")
    finally:
        cap_stack.pop()
        cap_state["capturing"] = False
    assert st.graph_captures == 1
    assert st.applicable_invocations == 1  # unchanged during capture
    assert bound_graph._gpustack_bound_kernels == [(key, "sha256:manifest123", True)]

    # LAUNCH_NO_BUCKET must NEVER increment runtime_fallbacks.
    assert fn("no_bucket", 1, 2, 3, 4, 5, 6, "emap_nb") == ("stock", "no_bucket")
    assert st.runtime_fallbacks == 0

    # Integrated status.to_report() with a shared-adapter plugin handle: zero double-counting,
    # zero phantom compiled_hits!
    class _SharedPluginHandle:
        def __init__(self) -> None:
            self._device_launcher_adapter = adapter

        def snapshot(self) -> dict[str, Any]:
            return {
                "perKey": {
                    key: {
                        "applicableInvocations": 1,
                        "forgedExecutions": 1,
                        "fallbackExecutions": 0,
                    }
                }
            }

    status.plugin_dispatch_handles.append(_SharedPluginHandle())
    rep = status.to_report()
    kstats = rep["kernel_dispatch_stats"][key]
    assert kstats["applicable_invocations"] == 1
    assert kstats["eager_hits"] == 1
    assert kstats["compiled_hits"] == 0
    assert kstats["graph_captures"] == 1
    assert kstats["runtime_fallbacks"] == 0
    assert rep["kernel_dispatch_by_format"]["python_source"]["eager_hits"] == 1
    assert rep["kernel_dispatch_by_format"]["python_source"]["compiled_hits"] == 0

    # 4. defer_metering=True defers hit/fallback accounting to caller while enforcing disable guard.
    fn_deferred = adapter.build_callable(
        key, torch_module=fake_torch, defer_metering=True
    )
    assert getattr(fn_deferred, "_gpustack_metered_callable", True) is False
    assert fn_deferred("in_def", 1, 2, 3, 4, 5, 6, "emap_d") == (
        "forged",
        "in_def",
        "emap_d",
    )
    assert st.eager_hits == 1  # unchanged until caller commits outcome
    with pytest.raises(RuntimeError, match="kernel_failed"):
        fn_deferred("boom", 1, 2, 3, 4, 5, 6, "emap_d2")
    assert st.runtime_fallbacks == 0  # unchanged until caller commits outcome

    # 5. Real error on metered callable + disabled override both record runtime_fallbacks.
    assert fn("boom", 1, 2, 3, 4, 5, 6, "emap2") == ("stock", "boom")
    assert st.runtime_fallbacks == 1
    reg.record_runtime_error(key)
    assert adapter.list_keys() == []
    assert adapter.get_override(key) is None
    assert fn("in3", 1, 2, 3, 4, 5, 6, "emap3") == ("stock", "in3")
    assert st.runtime_fallbacks == 2

    # 6. Post-manifest tampering, symlinks, and ELF bytes all fail closed at load_callable().
    kernel_py.write_text("def run(*a): return 'tampered'\n", encoding="utf-8")
    with pytest.raises(ImportError, match="Checksum mismatch"):
        ov.load_callable()

    sym_py = tmp_path / "link.py"
    sym_py.symlink_to(kernel_py)
    sym_ov = LoadedKernelOverride(
        local_kernel_key=key,
        op_family="moe_grouped_gemm",
        definition="sym",
        library_path=sym_py,
        entrypoint="run",
        dispatchable=True,
        artifact_format="python_source",
        library_sha256=digest,
    )
    with pytest.raises(ImportError, match="non-regular or symlink"):
        sym_ov.load_callable()

    elf_py = tmp_path / "elf_smuggle.py"
    elf_py.write_bytes(b"\x7fELF\x02\x01\x01\x00")
    elf_sha = f"sha256:{hashlib.sha256(elf_py.read_bytes()).hexdigest()}"
    bad_key = "vllm/0.36/nvidia/sm_90/moe_grouped_gemm/deadbeefcafebabe"
    bad_ov = LoadedKernelOverride(
        local_kernel_key=bad_key,
        op_family="moe_grouped_gemm",
        definition="bad",
        library_path=elf_py,
        entrypoint="run",
        dispatchable=True,
        artifact_format="python_source",
        library_sha256=elf_sha,
    )
    status.overrides[bad_key] = bad_ov
    with pytest.raises(ImportError, match="non-Python or ELF"):
        adapter.build_callable(bad_key)
