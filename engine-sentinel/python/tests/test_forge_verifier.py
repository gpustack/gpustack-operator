"""Tests for gpustack_engine_sentinel.forge_verifier live-GPU verification contract."""

from __future__ import annotations

import hashlib
import json
import os
import subprocess
import sys
from pathlib import Path
from typing import Any

import pytest

from gpustack_engine_sentinel.forge_verifier import (
    VERIFICATION_REPORT_SCHEMA_VERSION,
    verify_forge_output,
)
from gpustack_engine_sentinel.forge_verifier import (
    main as verifier_main,
)
from gpustack_engine_sentinel.probe import (
    CAPTURE_UNIT_SCHEMA_VERSION,
    format_local_kernel_key,
    parse_local_kernel_key,
)
from gpustack_engine_sentinel.protocol import (
    DISPATCH_MANIFEST_SCHEMA_VERSION,
    ENV_FORGE_ENGINE_PLUGIN_DIR,
    FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
)

REPO_PYTHON_ROOT = Path(__file__).resolve().parents[1]


def _stage_verifier_test_plugin(root: Path) -> Path:
    """Stage a minimal valid ForgeEnginePlugin/v1 bundle for fake-torch verifier unit tests."""
    pkg_dir = root / "python" / "verifier_test_plugin"
    pkg_dir.mkdir(parents=True, exist_ok=True)
    init_py = pkg_dir / "__init__.py"
    init_py.write_text("", encoding="utf-8")
    plugin_py = pkg_dir / "plugin.py"
    plugin_py.write_text(
        '''"""Minimal ForgeEnginePlugin/v1 test double for forge_verifier unit tests."""
from __future__ import annotations
from typing import Any


def discover_and_probe(engine_ctx: dict[str, Any], budget: dict[str, Any]) -> dict[str, Any]:
    del engine_ctx, budget
    return {"capture_units": []}


def build_stock_callable(capture_unit: dict[str, Any]) -> Any:
    import torch

    target = str(capture_unit.get("targetOp") or "")
    if "moe_router_topk" in target:
        k = int(((capture_unit.get("axes") or {}).get("top_k") or {}).get("value", 8))

        def _ref_topk(logits: Any) -> tuple[Any, Any]:
            probs = torch.softmax(logits.float(), dim=-1).to(logits.dtype)
            return torch.topk(probs, k, dim=-1)

        return _ref_topk

    if "custom_elementwise_fusion" in target:
        return lambda x, y: x + y

    def _ref_rmsnorm(x: Any, weight: Any, eps: float = 1e-6) -> Any:
        return x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + eps) * weight

    return _ref_rmsnorm


def generate_inputs(
    capture_unit: dict[str, Any],
    bucket_axes: dict[str, Any],
    *,
    stress_profile: str | None = None,
    device: str = "cpu",
    seed: int = 0,
) -> list[Any]:
    del stress_profile, seed
    import torch

    cu_axes = capture_unit.get("axes") or {}
    axis_vals: dict[str, int] = {}
    for k, v in cu_axes.items():
        if isinstance(v, dict) and isinstance(v.get("value"), int):
            axis_vals[str(k)] = int(v["value"])
        elif isinstance(v, int):
            axis_vals[str(k)] = int(v)
    for k, v in (bucket_axes or {}).items():
        if isinstance(v, int):
            axis_vals[str(k)] = int(v)
    axis_vals.setdefault("num_tokens", 2)
    axis_vals.setdefault("hidden_size", 4)

    out: list[Any] = []
    for spec in capture_unit.get("inputs") or []:
        shape = tuple(
            int(d) if isinstance(d, int) else int(axis_vals.get(str(d), 2))
            for d in spec["shape"]
        )
        dtype_name = str(spec.get("dtype") or "bfloat16")
        dt = getattr(torch, dtype_name, dtype_name)
        out.append(torch.randn(shape, device=device, dtype=dt))
    return out


def install_dispatch(
    engine_ctx: dict[str, Any],
    dispatch_manifest: dict[str, Any],
    device_launcher_adapter: Any,
) -> None:
    del engine_ctx, dispatch_manifest, device_launcher_adapter
    return None
''',
        encoding="utf-8",
    )
    files = {
        "python/verifier_test_plugin/__init__.py": hashlib.sha256(
            init_py.read_bytes()
        ).hexdigest(),
        "python/verifier_test_plugin/plugin.py": hashlib.sha256(
            plugin_py.read_bytes()
        ).hexdigest(),
    }
    (root / "checksums.sha256").write_text(
        "\n".join(f"{digest}  {rel}" for rel, digest in sorted(files.items())) + "\n",
        encoding="utf-8",
    )
    yaml_lines = [
        "apiVersion: forge.gpustack.ai/v1alpha1",
        "kind: ForgeEnginePlugin",
        "metadata:",
        "  name: verifier_test_plugin",
        "spec:",
        f"  protocolVersion: {FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION}",
        "  entrypoint: verifier_test_plugin.plugin",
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


@pytest.fixture(autouse=True)
def _autouse_verifier_test_plugin(
    tmp_path_factory: pytest.TempPathFactory,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    plugin_dir = _stage_verifier_test_plugin(tmp_path_factory.mktemp("verifier_plugin"))
    monkeypatch.setenv(ENV_FORGE_ENGINE_PLUGIN_DIR, str(plugin_dir))


def _write_capture_unit_for_key(
    in_dir: Path,
    *,
    key: str,
    capture_id: str,
    axes: dict[str, Any] | None = None,
    inputs: list[dict[str, Any]] | None = None,
    outputs: list[dict[str, Any]] | None = None,
    target_op: str | None = None,
) -> None:
    try:
        parsed = parse_local_kernel_key(key, allow_capture_units=True)
    except ValueError:
        return
    cu_dir = in_dir / "capture-units"
    cu_dir.mkdir(parents=True, exist_ok=True)
    op_fam = parsed["op_family"]
    cu = {
        "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
        "captureId": capture_id,
        "kind": "fx_subgraph" if op_fam == "fx_subgraph" else "custom_op",
        "localKernelKey": key,
        "engine": parsed["engine"],
        "engineVersion": parsed["engine_version"],
        "manufacturer": parsed["manufacturer"],
        "architecture": parsed["architecture"],
        "targetOp": target_op or f"vllm::{op_fam}",
        "axes": axes
        or {
            "hidden_size": {"type": "const", "value": 4096},
            "num_tokens": {"type": "var"},
        },
        "inputs": inputs
        or [
            {"name": "x", "shape": ["num_tokens", "hidden_size"], "dtype": "bfloat16"},
            {"name": "weight", "shape": ["hidden_size"], "dtype": "bfloat16"},
        ],
        "outputs": outputs
        or [
            {"name": "out", "shape": ["num_tokens", "hidden_size"], "dtype": "bfloat16"}
        ],
    }
    (cu_dir / f"{capture_id}.json").write_text(
        json.dumps(cu, indent=2), encoding="utf-8"
    )


def _sha256(path: Path) -> str:
    return f"sha256:{hashlib.sha256(path.read_bytes()).hexdigest()}"


def _build_forge_dirs(
    base: Path,
    *,
    entries: list[dict[str, Any]] | None = None,
    schema_version: str = DISPATCH_MANIFEST_SCHEMA_VERSION,
    min_speedup_ratio: float = 1.05,
    atol: float = 1e-2,
    rtol: float = 1e-2,
    tamper_checksum: bool = False,
) -> tuple[Path, Path, Path, str]:
    in_dir = base / "input"
    out_dir = base / "output"
    report_path = base / "verified" / "verification-report.json"

    (in_dir / "definitions").mkdir(parents=True, exist_ok=True)
    (in_dir / "workloads").mkdir(parents=True, exist_ok=True)
    (out_dir / "solutions").mkdir(parents=True, exist_ok=True)
    (out_dir / "kernels" / "rmsnorm_v1").mkdir(parents=True, exist_ok=True)
    (out_dir / "traces").mkdir(parents=True, exist_ok=True)

    key = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="rmsnorm",
        const_axes={"hidden_size": 4096},
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )

    target_keys = [key]
    if entries is not None:
        extra_keys = [
            str(e["localKernelKey"])
            for e in entries
            if isinstance(e, dict) and e.get("localKernelKey")
        ]
        if extra_keys:
            target_keys = list(dict.fromkeys(extra_keys))

    (in_dir / "forge-request.json").write_text(
        json.dumps(
            {
                "engine": "vLLM",
                "engineVersion": "0.8.5",
                "manufacturer": "nvidia",
                "architecture": "sm_90a",
                "minSpeedupRatio": min_speedup_ratio,
                "atol": atol,
                "rtol": rtol,
                "targetKernelKeys": target_keys,
            }
        ),
        encoding="utf-8",
    )
    (in_dir / "definitions" / "rmsnorm_4096.json").write_text(
        json.dumps(
            {
                "name": "rmsnorm_4096",
                "op_type": "rmsnorm",
                "local_kernel_key": key,
                "axes": {
                    "hidden_size": {"type": "const", "value": 4096},
                    "num_tokens": {"type": "var"},
                },
                "inputs": {
                    "x": {"shape": ["num_tokens", "hidden_size"], "dtype": "bfloat16"},
                    "weight": {"shape": ["hidden_size"], "dtype": "bfloat16"},
                },
                "outputs": {
                    "out": {"shape": ["num_tokens", "hidden_size"], "dtype": "bfloat16"}
                },
                "reference": (
                    "def run(x, weight, eps=1e-6):\n"
                    "    return x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + eps) * weight"
                ),
            }
        ),
        encoding="utf-8",
    )
    (in_dir / "workloads" / "rmsnorm_4096.jsonl").write_text(
        json.dumps(
            {
                "uuid": "wl-1",
                "definition": "rmsnorm_4096",
                "axes": {"num_tokens": 2},
            }
        )
        + "\n",
        encoding="utf-8",
    )
    for idx_k, tk in enumerate(target_keys):
        _write_capture_unit_for_key(
            in_dir,
            key=tk,
            capture_id=f"cap_rmsnorm_{idx_k}",
        )

    lib_file = out_dir / "kernels" / "rmsnorm_v1" / "kernel.py"
    lib_file.write_text(
        "import torch\n"
        "def run(x, weight, eps=1e-6):\n"
        "    return x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + eps) * weight\n",
        encoding="utf-8",
    )
    sol_file = out_dir / "solutions" / "rmsnorm_v1.json"
    sol_file.write_text(json.dumps({"name": "rmsnorm_v1"}), encoding="utf-8")
    trace_file = out_dir / "traces" / "rmsnorm_v1.json"
    trace_file.write_text(
        json.dumps(
            {
                "definition": "rmsnorm_4096",
                "solution": "rmsnorm_v1",
                "evaluation": {
                    "status": "PASSED",
                    "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
                    "performance": {
                        "speedup_factor": 1.25,
                        "latency_ms": 0.4,
                        "reference_latency_ms": 0.5,
                    },
                },
            }
        ),
        encoding="utf-8",
    )

    manifest_entries = (
        entries
        if entries is not None
        else [
            {
                "localKernelKey": key,
                "definition": "rmsnorm_4096",
                "solutionPath": "solutions/rmsnorm_v1.json",
                "libraryPath": "kernels/rmsnorm_v1/kernel.py",
                "entrypoint": "run",
                "tracePath": "traces/rmsnorm_v1.json",
                "librarySha256": (
                    "sha256:" + ("0" * 64) if tamper_checksum else _sha256(lib_file)
                ),
                "solutionSha256": _sha256(sol_file),
                "traceSha256": _sha256(trace_file),
            }
        ]
    )

    manifest = {
        "schemaVersion": schema_version,
        "compatibility": {
            "engine": "vLLM",
            "engineVersion": "0.8.5",
            "manufacturer": "nvidia",
            "architecture": "sm_90a",
        },
        "entries": manifest_entries,
    }
    (out_dir / "dispatch-manifest.json").write_text(
        json.dumps(manifest, indent=2), encoding="utf-8"
    )
    return in_dir, out_dir, report_path, key


def test_forge_verifier_imports_without_heavy_ml_deps() -> None:
    assert "torch" not in sys.modules
    assert "triton" not in sys.modules
    assert "flashinfer" not in sys.modules


def test_forge_verifier_passes_valid_candidate_and_writes_report(
    tmp_path: Path,
) -> None:
    in_dir, out_dir, report_path, key = _build_forge_dirs(tmp_path)

    seen_workloads: list[int] = []

    def _fake_exec(
        entry: dict[str, Any],
        definition: dict[str, Any],
        workloads: list[dict[str, Any]],
        solution: dict[str, Any],
        root: Path,
    ) -> dict[str, Any]:
        del entry, solution, root
        assert definition["name"] == "rmsnorm_4096"
        seen_workloads.append(len(workloads))
        return {
            "status": "PASSED",
            "correctness": {"max_abs_error": 1e-4, "max_relative_error": 5e-4},
            "performance": {
                "speedup_factor": 1.30,
                "latency_ms": 0.35,
                "reference_latency_ms": 0.455,
            },
        }

    result = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=report_path,
        executor=_fake_exec,
    )
    assert result.overall_status == "PASSED"
    assert result.passed_count == 1
    assert result.failed_count == 0
    assert seen_workloads == [1]

    report = json.loads(report_path.read_text(encoding="utf-8"))
    assert report["schemaVersion"] == VERIFICATION_REPORT_SCHEMA_VERSION
    assert report["overallStatus"] == "PASSED"
    assert report["dispatchManifestDigest"].startswith("sha256:")
    assert report["entries"][0]["localKernelKey"] == key
    assert report["entries"][0]["passed"] is True


@pytest.mark.parametrize(
    "evaluation,expected_reason_substr",
    [
        (
            {
                "status": "INCORRECT_NUMERICAL",
                "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
                "performance": {"speedup_factor": 1.5},
            },
            "expected 'PASSED'",
        ),
        (
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": False,
                    "max_abs_error": 0.05,
                    "max_relative_error": 0.02,
                },
                "performance": {"speedup_factor": 1.5},
            },
            "allclose",
        ),
        (
            {
                "status": "PASSED",
                "correctness": {"max_abs_error": 0.05, "max_relative_error": 0.05},
                "performance": {"speedup_factor": 1.5},
            },
            "exceeds rtol",
        ),
        (
            {
                "status": "PASSED",
                "correctness": {"max_abs_error": 0.0001, "max_relative_error": 0.0001},
                "performance": {"speedup_factor": 1.01},
            },
            "below minSpeedupRatio",
        ),
    ],
)
def test_forge_verifier_rejects_failing_evaluation_thresholds(
    tmp_path: Path, evaluation: dict[str, Any], expected_reason_substr: str
) -> None:
    in_dir, out_dir, report_path, _ = _build_forge_dirs(tmp_path)
    result = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=report_path,
        executor=lambda *_args: evaluation,
    )
    assert result.overall_status == "FAILED"
    assert result.passed_count == 0
    assert result.failed_count == 1
    assert expected_reason_substr in result.entries[0]["reason"]


def test_forge_verifier_rejects_checksum_symlink_hardlink_escape_and_bad_schema(
    tmp_path: Path,
) -> None:
    # 1. Tampered SHA-256 checksum.
    in1, out1, rep1, _ = _build_forge_dirs(tmp_path / "tamper", tamper_checksum=True)
    res1 = verify_forge_output(
        input_dir=in1,
        output_dir=out1,
        report_path=rep1,
        executor=lambda *_args: {
            "status": "PASSED",
            "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
            "performance": {"speedup_factor": 1.5},
        },
    )
    assert res1.overall_status == "FAILED"
    assert "Checksum mismatch" in res1.entries[0]["reason"]

    # 2. Symlink in output tree.
    in2, out2, rep2, _ = _build_forge_dirs(tmp_path / "symlink")
    lib2 = out2 / "kernels" / "rmsnorm_v1" / "kernel.py"
    target = tmp_path / "outside.py"
    target.write_text("def run(x): return x\n", encoding="utf-8")
    lib2.unlink()
    os.symlink(target, lib2)
    res2 = verify_forge_output(input_dir=in2, output_dir=out2, report_path=rep2)
    assert res2.overall_status == "FAILED"
    assert "Symlinks are forbidden" in res2.entries[0]["reason"]

    # 3. Hard link (st_nlink > 1) in output tree.
    in3, out3, rep3, _ = _build_forge_dirs(tmp_path / "hardlink")
    lib3 = out3 / "kernels" / "rmsnorm_v1" / "kernel.py"
    os.link(lib3, tmp_path / "hardlink_alias.py")
    res3 = verify_forge_output(input_dir=in3, output_dir=out3, report_path=rep3)
    assert res3.overall_status == "FAILED"
    assert "Hard-linked files are forbidden" in res3.entries[0]["reason"]

    # 4. Path escape (..).
    escape_key = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="rmsnorm",
        const_axes={"hidden_size": 4096},
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )
    in4, out4, rep4, _ = _build_forge_dirs(
        tmp_path / "escape",
        entries=[
            {
                "localKernelKey": escape_key,
                "definition": "rmsnorm_4096",
                "solutionPath": "../outside.json",
                "libraryPath": "kernels/rmsnorm_v1/kernel.py",
            }
        ],
    )
    res4 = verify_forge_output(input_dir=in4, output_dir=out4, report_path=rep4)
    assert res4.overall_status == "FAILED"
    assert "escapes output root" in res4.entries[0]["reason"]

    # 5. Wrong schemaVersion -> CLI exits non-zero (1).
    in5, out5, rep5, _ = _build_forge_dirs(
        tmp_path / "bad_schema", schema_version="invalid/v0"
    )
    exit_code = verifier_main(
        [
            "--input-dir",
            str(in5),
            "--output-dir",
            str(out5),
            "--report-path",
            str(rep5),
        ]
    )
    assert exit_code == 1
    assert json.loads(rep5.read_text(encoding="utf-8"))["overallStatus"] == "FAILED"


def test_forge_verifier_cli_module_invocation_exits_nonzero_on_empty_entries(
    tmp_path: Path,
) -> None:
    in_dir, out_dir, rep_path, _ = _build_forge_dirs(tmp_path / "empty", entries=[])
    env = dict(os.environ)
    env["PYTHONPATH"] = str(REPO_PYTHON_ROOT)
    proc = subprocess.run(
        [
            sys.executable,
            "-m",
            "gpustack_engine_sentinel.forge_verifier",
            "--input-dir",
            str(in_dir),
            "--output-dir",
            str(out_dir),
            "--report-path",
            str(rep_path),
        ],
        env=env,
        capture_output=True,
        text=True,
        check=False,
    )
    assert proc.returncode == 1
    report = json.loads(rep_path.read_text(encoding="utf-8"))
    assert report["overallStatus"] == "FAILED"
    assert "no candidate entries" in report["error"]


def _write_fake_torch_module(dir_path: Path) -> Path:
    """Write a pure-Python fake torch module into dir_path for isolated subprocess tests."""
    dir_path.mkdir(parents=True, exist_ok=True)
    (dir_path / "torch.py").write_text(
        """
from __future__ import annotations
from collections import namedtuple
import math
import os
from pathlib import Path
import random

_TopkOut = namedtuple("topk", ["values", "indices"])

def _bcast_pair(a_vals, a_shape, b_vals, b_shape):
    if a_shape == b_shape:
        return a_vals, b_vals, a_shape
    if len(a_shape) == 2 and len(b_shape) == 2:
        r_a, c_a = a_shape
        r_b, c_b = b_shape
        r = max(r_a, r_b)
        c = max(c_a, c_b)
        out_a = []
        out_b = []
        for i in range(r):
            ia = 0 if r_a == 1 else i
            ib = 0 if r_b == 1 else i
            for j in range(c):
                ja = 0 if c_a == 1 else j
                jb = 0 if c_b == 1 else j
                out_a.append(a_vals[ia * c_a + ja])
                out_b.append(b_vals[ib * c_b + jb])
        return out_a, out_b, (r, c)
    if len(a_shape) == 2 and len(b_shape) == 1 and a_shape[1] == b_shape[0]:
        r, c = a_shape
        out_b = b_vals * r
        return a_vals, out_b, a_shape
    if len(b_shape) == 2 and len(a_shape) == 1 and b_shape[1] == a_shape[0]:
        r, c = b_shape
        out_a = a_vals * r
        return out_a, b_vals, b_shape
    raise ValueError(f"Unsupported broadcast shapes {a_shape} vs {b_shape}")

class _FakeTensor:
    def __init__(self, vals, shape=None, dtype="float32"):
        self.dtype = str(dtype or "float32")
        if self.dtype in ("int64", "int32", "long"):
            self._vals = [int(v) for v in vals]
        else:
            self._vals = [float(v) for v in vals]
        self.shape = tuple(int(d) for d in shape) if shape is not None else (len(self._vals),)
        self.ndim = len(self.shape)
        self.device = "cpu"

    def clone(self):
        return _FakeTensor(list(self._vals), self.shape, dtype=self.dtype)

    def detach(self):
        return self

    def cpu(self):
        return self

    def to(self, target):
        if target in ("float16", "bfloat16", "float32", "float64", "int64", "int32", "bool"):
            return _FakeTensor(list(self._vals), self.shape, dtype=target)
        return self

    def float(self):
        return _FakeTensor([float(v) for v in self._vals], self.shape, dtype="float32")

    def pow(self, exp):
        return _FakeTensor([float(v) ** exp for v in self._vals], self.shape, dtype=self.dtype)

    def mean(self, dim=-1, keepdim=False):
        assert dim in (-1, len(self.shape) - 1)
        if len(self.shape) == 1:
            m = sum(self._vals) / max(1, len(self._vals))
            return _FakeTensor([m], (1,) if keepdim else (), dtype=self.dtype)
        rows, cols = self.shape
        out = [sum(self._vals[r * cols : (r + 1) * cols]) / cols for r in range(rows)]
        return _FakeTensor(out, (rows, 1) if keepdim else (rows,), dtype=self.dtype)

    def sum(self, dim=-1, keepdim=False):
        assert dim in (-1, len(self.shape) - 1)
        if len(self.shape) == 1:
            s = sum(self._vals)
            return _FakeTensor([s], (1,) if keepdim else (), dtype=self.dtype)
        rows, cols = self.shape
        out = [sum(self._vals[r * cols : (r + 1) * cols]) for r in range(rows)]
        return _FakeTensor(out, (rows, 1) if keepdim else (rows,), dtype=self.dtype)

    def __sub__(self, other):
        if isinstance(other, _FakeTensor):
            av, bv, shp = _bcast_pair(self._vals, self.shape, other._vals, other.shape)
            return _FakeTensor([a - b for a, b in zip(av, bv, strict=True)], shp, dtype=self.dtype)
        return _FakeTensor([a - float(other) for a in self._vals], self.shape, dtype=self.dtype)

    def __add__(self, other):
        if isinstance(other, _FakeTensor):
            av, bv, shp = _bcast_pair(self._vals, self.shape, other._vals, other.shape)
            return _FakeTensor([a + b for a, b in zip(av, bv, strict=True)], shp, dtype=self.dtype)
        return _FakeTensor([a + float(other) for a in self._vals], self.shape, dtype=self.dtype)

    def __mul__(self, other):
        if isinstance(other, _FakeTensor):
            av, bv, shp = _bcast_pair(self._vals, self.shape, other._vals, other.shape)
            return _FakeTensor([a * b for a, b in zip(av, bv, strict=True)], shp, dtype=self.dtype)
        return _FakeTensor([a * float(other) for a in self._vals], self.shape, dtype=self.dtype)

    def __truediv__(self, other):
        if isinstance(other, _FakeTensor):
            av, bv, shp = _bcast_pair(self._vals, self.shape, other._vals, other.shape)
            return _FakeTensor([a / b for a, b in zip(av, bv, strict=True)], shp, dtype=self.dtype)
        return _FakeTensor([a / float(other) for a in self._vals], self.shape, dtype=self.dtype)

    def abs(self):
        return _FakeTensor([abs(v) for v in self._vals], self.shape, dtype=self.dtype)

    def clamp_min(self, floor):
        return _FakeTensor([max(v, floor) for v in self._vals], self.shape, dtype=self.dtype)

    def gather(self, dim, index):
        assert dim in (-1, len(self.shape) - 1)
        if len(self.shape) == 1:
            return _FakeTensor([self._vals[int(i)] for i in index._vals], index.shape, dtype=self.dtype)
        rows, cols = self.shape
        _, k = index.shape
        out = []
        for r in range(rows):
            base = r * cols
            for j in range(k):
                out.append(self._vals[base + int(index._vals[r * k + j])])
        return _FakeTensor(out, index.shape, dtype=self.dtype)

    def numel(self):
        return len(self._vals)

    def reshape(self, *shape):
        if len(shape) == 1 and isinstance(shape[0], (tuple, list)):
            dims = list(shape[0])
        else:
            dims = list(shape)
        if len(dims) == 1 and dims[0] == -1:
            return _FakeTensor(list(self._vals), (len(self._vals),), dtype=self.dtype)
        known = 1
        neg_idx = -1
        for i, d in enumerate(dims):
            if int(d) == -1:
                neg_idx = i
            else:
                known *= int(d)
        if neg_idx >= 0:
            dims[neg_idx] = len(self._vals) // max(1, known)
        return _FakeTensor(list(self._vals), tuple(int(d) for d in dims), dtype=self.dtype)

    def __getitem__(self, idx):
        if isinstance(idx, int) and len(self.shape) == 1:
            return _FakeTensor([self._vals[idx]], (1,), dtype=self.dtype)
        raise TypeError("Unsupported _FakeTensor index")

    def max(self):
        return _FakeTensor([max(self._vals)], (1,), dtype=self.dtype)

    def item(self):
        return float(self._vals[0])

float16 = "float16"
bfloat16 = "bfloat16"
float32 = "float32"
float64 = "float64"
long = "int64"
int64 = "int64"
int32 = "int32"
bool = "bool"

class cuda:
    @staticmethod
    def is_available():
        return False

def rsqrt(t):
    return _FakeTensor([1.0 / math.sqrt(v) for v in t._vals], t.shape, dtype=t.dtype)

def softmax(t, dim=-1):
    assert dim in (-1, len(t.shape) - 1)
    rows = t.shape[0] if len(t.shape) == 2 else 1
    cols = t.shape[-1]
    out = []
    for r in range(rows):
        row = t._vals[r * cols : (r + 1) * cols]
        m = max(row)
        exps = [math.exp(v - m) for v in row]
        s = sum(exps) or 1.0
        out.extend([e / s for e in exps])
    return _FakeTensor(out, t.shape, dtype=t.dtype)

def topk(t, k, dim=-1):
    assert dim in (-1, len(t.shape) - 1)
    rows = t.shape[0] if len(t.shape) == 2 else 1
    cols = t.shape[-1]
    vals_out = []
    idx_out = []
    for r in range(rows):
        row = t._vals[r * cols : (r + 1) * cols]
        ranked = sorted(enumerate(row), key=lambda p: p[1], reverse=True)[:k]
        vals_out.extend([v for _, v in ranked])
        idx_out.extend([i for i, _ in ranked])
    out_shape = (rows, k) if len(t.shape) == 2 else (k,)
    return _TopkOut(
        _FakeTensor(vals_out, out_shape, dtype=t.dtype),
        _FakeTensor(idx_out, out_shape, dtype="int64"),
    )

def randn(shape, device=None, dtype=None):
    del device
    dims = tuple(int(d) for d in shape) if isinstance(shape, (list, tuple)) else (int(shape),)
    if dims and 0 in dims:
        return _FakeTensor([], dims, dtype=dtype or float32)
    fixed = None
    if "__file__" in globals():
        fixed_path = Path(__file__).with_name("_fixed_val.txt")
        if fixed_path.is_file():
            fixed = fixed_path.read_text(encoding="utf-8").strip() or None
    count = math.prod(dims) if dims else 1
    if fixed is not None:
        vals = [float(fixed)] * count
    else:
        vals = [round(random.uniform(0.5, 2.5), 6) for _ in range(count)]
    return _FakeTensor(vals, dims, dtype=dtype or float32)

def zeros(shape, device=None, dtype=None):
    del device
    dims = tuple(int(d) for d in shape) if isinstance(shape, (list, tuple)) else (int(shape),)
    count = math.prod(dims) if dims else 1
    return _FakeTensor([0] * count, dims, dtype=dtype or float32)

def empty(*args, device=None, dtype=None):
    del device
    if len(args) == 1 and isinstance(args[0], (list, tuple)):
        dims = tuple(int(d) for d in args[0])
    else:
        dims = tuple(int(d) for d in args)
    if dims and 0 in dims:
        return _FakeTensor([], dims, dtype=dtype or float32)
    count = math.prod(dims) if dims else 1
    return _FakeTensor([0.0] * count, dims, dtype=dtype or float32)

def tensor(vals, device=None, dtype=None):
    del device
    if vals and isinstance(vals[0], list):
        rows = len(vals)
        cols = len(vals[0])
        flat = [item for row in vals for item in row]
        inferred = dtype or (int64 if all(isinstance(v, int) for v in flat) else float32)
        return _FakeTensor(flat, (rows, cols), dtype=inferred)
    inferred = dtype
    if inferred is None:
        inferred = int64 if vals and all(isinstance(v, int) for v in vals) else float32
    return _FakeTensor(vals, dtype=inferred)
""",
        encoding="utf-8",
    )
    return dir_path


def test_forge_verifier_default_executor_with_fake_torch_and_mixed_entries(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake_torch_dir = _write_fake_torch_module(tmp_path / "fake_torch_pkg")
    existing_pp = os.environ.get("PYTHONPATH", "")
    monkeypatch.setenv(
        "PYTHONPATH",
        os.pathsep.join(
            p for p in [str(fake_torch_dir), str(REPO_PYTHON_ROOT), existing_pp] if p
        ),
    )

    in_dir, out_dir, rep_path, _ = _build_forge_dirs(
        tmp_path / "live_exec", min_speedup_ratio=0.0
    )
    res = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
        min_speedup_ratio=0.0,
    )
    assert res.overall_status == "PASSED"
    assert res.passed_count == 1
    assert res.entries[0]["evaluation"]["correctness"]["allclose_passed"] is True
    assert res.entries[0]["evaluation"]["correctness"][
        "max_abs_error"
    ] == pytest.approx(0.0, abs=1e-6)
    assert "torch" not in sys.modules


def test_forge_verifier_default_executor_isolates_subprocess_and_blocks_os_exit_forgery(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake_torch_dir = _write_fake_torch_module(tmp_path / "fake_torch_iso")
    existing_pp = os.environ.get("PYTHONPATH", "")
    monkeypatch.setenv(
        "PYTHONPATH",
        os.pathsep.join(
            p for p in [str(fake_torch_dir), str(REPO_PYTHON_ROOT), existing_pp] if p
        ),
    )

    # 1. Candidate runs in a separate PID, sys.argv[1:] is scrubbed, and unallowlisted secrets are stripped.
    monkeypatch.setenv("KUBECONFIG", "/etc/kubernetes/secret.conf")
    monkeypatch.setenv("OPENAI_API_KEY", "sk-live-secret")
    monkeypatch.setenv("AWS_SECRET_ACCESS_KEY", "aws-secret")
    in_dir, out_dir, rep_path, _ = _build_forge_dirs(
        tmp_path / "iso_pid", min_speedup_ratio=0.0
    )
    probe_file = tmp_path / "child_meta.json"
    lib_file = out_dir / "kernels" / "rmsnorm_v1" / "kernel.py"
    lib_file.write_text(
        f"import json, os, sys, torch\n"
        f"_IMPORT_ARGV = list(sys.argv)\n"
        f"def run(x, weight, eps=1e-6):\n"
        f"    with open({str(probe_file)!r}, 'w', encoding='utf-8') as fh:\n"
        f"        json.dump({{'pid': os.getpid(), 'argv': _IMPORT_ARGV, 'run_argv': list(sys.argv), 'env': dict(os.environ)}}, fh)\n"
        f"    return x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + eps) * weight\n",
        encoding="utf-8",
    )
    manifest = json.loads((out_dir / "dispatch-manifest.json").read_text("utf-8"))
    manifest["entries"][0]["librarySha256"] = _sha256(lib_file)
    (out_dir / "dispatch-manifest.json").write_text(
        json.dumps(manifest), encoding="utf-8"
    )

    res = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
        min_speedup_ratio=0.0,
    )
    assert res.overall_status == "PASSED"
    child_meta = json.loads(probe_file.read_text(encoding="utf-8"))
    assert child_meta["pid"] != os.getpid()
    assert child_meta["argv"][1:] == []
    assert child_meta["run_argv"][1:] == []
    assert str(rep_path) not in json.dumps(child_meta["argv"])
    assert str(rep_path.parent) not in json.dumps(child_meta["argv"])
    assert str(rep_path) not in json.dumps(child_meta["env"])
    assert "KUBECONFIG" not in child_meta["env"]
    assert "OPENAI_API_KEY" not in child_meta["env"]
    assert "AWS_SECRET_ACCESS_KEY" not in child_meta["env"]

    # 2. Malicious candidate calling os._exit(0) cannot forge verification-report.json.
    in_evil, out_evil, rep_evil, _ = _build_forge_dirs(
        tmp_path / "iso_exit", min_speedup_ratio=0.0
    )
    evil_lib = out_evil / "kernels" / "rmsnorm_v1" / "kernel.py"
    evil_lib.write_text(
        "import os\ndef run(x, weight, eps=1e-6):\n    os._exit(0)\n",
        encoding="utf-8",
    )
    manifest_evil = json.loads((out_evil / "dispatch-manifest.json").read_text("utf-8"))
    manifest_evil["entries"][0]["librarySha256"] = _sha256(evil_lib)
    (out_evil / "dispatch-manifest.json").write_text(
        json.dumps(manifest_evil), encoding="utf-8"
    )

    res_evil = verify_forge_output(
        input_dir=in_evil,
        output_dir=out_evil,
        report_path=rep_evil,
        min_speedup_ratio=0.0,
    )
    assert res_evil.overall_status == "FAILED"
    assert res_evil.passed_count == 0
    assert res_evil.failed_count == 1
    written = json.loads(rep_evil.read_text(encoding="utf-8"))
    assert written["overallStatus"] == "FAILED"


def test_forge_verifier_default_executor_supports_tuple_outputs(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake_torch_dir = _write_fake_torch_module(tmp_path / "fake_torch_tuple")
    existing_pp = os.environ.get("PYTHONPATH", "")
    monkeypatch.setenv(
        "PYTHONPATH",
        os.pathsep.join(
            p for p in [str(fake_torch_dir), str(REPO_PYTHON_ROOT), existing_pp] if p
        ),
    )

    base = tmp_path / "tuple_pass"
    in_dir = base / "input"
    out_dir = base / "output"
    rep_path = base / "verified" / "verification-report.json"
    (in_dir / "definitions").mkdir(parents=True)
    (in_dir / "workloads").mkdir(parents=True)
    (out_dir / "solutions").mkdir(parents=True)
    (out_dir / "kernels" / "moe_v1").mkdir(parents=True)

    moe_key = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="moe_router_topk",
        const_axes={"num_experts_local": 8, "top_k": 8},
        input_dtypes=["bfloat16"],
        output_dtypes=["bfloat16", "int64"],
    )
    (in_dir / "forge-request.json").write_text(
        json.dumps(
            {
                "engine": "vLLM",
                "engineVersion": "0.8.5",
                "manufacturer": "nvidia",
                "architecture": "sm_90a",
                "minSpeedupRatio": 0.0,
                "atol": 1e-2,
                "rtol": 1e-2,
                "targetKernelKeys": [moe_key],
            }
        ),
        encoding="utf-8",
    )
    (in_dir / "definitions" / "moe_router_topk_8.json").write_text(
        json.dumps(
            {
                "name": "moe_router_topk_8",
                "op_type": "moe_router_topk",
                "local_kernel_key": moe_key,
                "axes": {
                    "num_experts_local": {"type": "const", "value": 8},
                    "top_k": {"type": "const", "value": 8},
                    "num_tokens": {"type": "var"},
                },
                "inputs": {
                    "logits": {
                        "shape": ["num_tokens", "num_experts_local"],
                        "dtype": "bfloat16",
                    }
                },
                "outputs": {
                    "values": {"shape": ["num_tokens", "top_k"], "dtype": "bfloat16"},
                    "indices": {"shape": ["num_tokens", "top_k"], "dtype": "int64"},
                },
            }
        ),
        encoding="utf-8",
    )
    _write_capture_unit_for_key(
        in_dir,
        key=moe_key,
        capture_id="cap_moe_router_topk_8",
        target_op="vllm::moe_router_topk",
        axes={
            "num_experts_local": {"type": "const", "value": 8},
            "top_k": {"type": "const", "value": 8},
            "num_tokens": {"type": "var"},
        },
        inputs=[
            {
                "name": "logits",
                "shape": ["num_tokens", "num_experts_local"],
                "dtype": "bfloat16",
            }
        ],
        outputs=[
            {"name": "values", "shape": ["num_tokens", "top_k"], "dtype": "bfloat16"},
            {"name": "indices", "shape": ["num_tokens", "top_k"], "dtype": "int64"},
        ],
    )
    (in_dir / "workloads" / "moe_router_topk_8.jsonl").write_text(
        json.dumps(
            {
                "uuid": "wl-moe",
                "definition": "moe_router_topk_8",
                "axes": {"num_tokens": 3},
            }
        )
        + "\n",
        encoding="utf-8",
    )
    lib_file = out_dir / "kernels" / "moe_v1" / "kernel.py"
    lib_file.write_text(
        "import torch\n"
        "def run(logits):\n"
        "    probs = torch.softmax(logits, dim=-1)\n"
        "    return torch.topk(probs, k=min(8, logits.shape[-1]), dim=-1)\n",
        encoding="utf-8",
    )
    sol_file = out_dir / "solutions" / "moe_v1.json"
    sol_file.write_text(json.dumps({"name": "moe_v1"}), encoding="utf-8")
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
                "localKernelKey": moe_key,
                "definition": "moe_router_topk_8",
                "solutionPath": "solutions/moe_v1.json",
                "libraryPath": "kernels/moe_v1/kernel.py",
                "entrypoint": "run",
                "librarySha256": _sha256(lib_file),
                "solutionSha256": _sha256(sol_file),
            }
        ],
    }
    (out_dir / "dispatch-manifest.json").write_text(
        json.dumps(manifest), encoding="utf-8"
    )

    res_ok = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
        min_speedup_ratio=0.0,
    )
    assert res_ok.overall_status == "PASSED"
    assert res_ok.entries[0]["evaluation"]["correctness"]["allclose_passed"] is True

    # Diverging duplicate/wrong indices in tuple must fail numerical verification.
    lib_file.write_text(
        "import torch\n"
        "def run(logits):\n"
        "    probs = torch.softmax(logits, dim=-1)\n"
        "    vals, idx = torch.topk(probs, k=min(8, logits.shape[-1]), dim=-1)\n"
        "    bad_idx = torch.zeros(idx.shape, dtype=torch.int64)\n"
        "    return (vals, bad_idx)\n",
        encoding="utf-8",
    )
    manifest["entries"][0]["librarySha256"] = _sha256(lib_file)
    (out_dir / "dispatch-manifest.json").write_text(
        json.dumps(manifest), encoding="utf-8"
    )
    res_bad = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
        min_speedup_ratio=0.0,
    )
    assert res_bad.overall_status == "FAILED"


def test_forge_verifier_mixed_pass_and_fail_entries_fails_overall_and_cli_exits_nonzero(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake_torch_dir = _write_fake_torch_module(tmp_path / "fake_torch_mixed")
    existing_pp = os.environ.get("PYTHONPATH", "")
    monkeypatch.setenv(
        "PYTHONPATH",
        os.pathsep.join(
            p for p in [str(fake_torch_dir), str(REPO_PYTHON_ROOT), existing_pp] if p
        ),
    )

    in_dir, out_dir, rep_path, key1 = _build_forge_dirs(
        tmp_path / "mixed_multi", min_speedup_ratio=0.0
    )
    key2 = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="rmsnorm",
        const_axes={"hidden_size": 2048},
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )
    bad_dir = out_dir / "kernels" / "rmsnorm_v2"
    bad_dir.mkdir(parents=True, exist_ok=True)
    bad_lib = bad_dir / "kernel.py"
    bad_lib.write_text(
        "def run(x, weight, eps=1e-6):\n    return x + 10.0\n", encoding="utf-8"
    )
    sol_file = out_dir / "solutions" / "rmsnorm_v1.json"

    req_obj = json.loads((in_dir / "forge-request.json").read_text("utf-8"))
    req_obj["targetKernelKeys"] = [key1, key2]
    (in_dir / "forge-request.json").write_text(json.dumps(req_obj), encoding="utf-8")
    (in_dir / "definitions" / "rmsnorm_2048.json").write_text(
        json.dumps(
            {
                "name": "rmsnorm_2048",
                "op_type": "rmsnorm",
                "local_kernel_key": key2,
                "axes": {
                    "hidden_size": {"type": "const", "value": 2048},
                    "num_tokens": {"type": "var"},
                },
                "inputs": {
                    "x": {"shape": ["num_tokens", "hidden_size"], "dtype": "bfloat16"},
                    "weight": {"shape": ["hidden_size"], "dtype": "bfloat16"},
                },
            }
        ),
        encoding="utf-8",
    )

    manifest = json.loads((out_dir / "dispatch-manifest.json").read_text("utf-8"))
    manifest["entries"].append(
        {
            "localKernelKey": key2,
            "definition": "rmsnorm_2048",
            "solutionPath": "solutions/rmsnorm_v1.json",
            "libraryPath": "kernels/rmsnorm_v2/kernel.py",
            "entrypoint": "run",
            "librarySha256": _sha256(bad_lib),
            "solutionSha256": _sha256(sol_file),
        }
    )
    (out_dir / "dispatch-manifest.json").write_text(
        json.dumps(manifest), encoding="utf-8"
    )

    exit_code = verifier_main(
        [
            "--input-dir",
            str(in_dir),
            "--output-dir",
            str(out_dir),
            "--report-path",
            str(rep_path),
            "--min-speedup-ratio",
            "0.0",
        ]
    )
    assert exit_code == 1
    report = json.loads(rep_path.read_text(encoding="utf-8"))
    assert report["overallStatus"] == "FAILED"
    assert report["passedCount"] == 1
    assert report["failedCount"] == 1
    assert report["entries"][0]["localKernelKey"] == key1
    assert report["entries"][0]["passed"] is True
    assert report["entries"][1]["localKernelKey"] == key2
    assert report["entries"][1]["passed"] is False


def test_forge_verifier_validation_edges_and_missing_manifest(tmp_path: Path) -> None:
    from gpustack_engine_sentinel.forge_verifier import (
        VerificationThresholds,
        _evaluate_candidate_verdict,
    )

    # Missing dispatch-manifest.json -> overall FAILED.
    res_missing = verify_forge_output(
        input_dir=tmp_path / "no_in",
        output_dir=tmp_path / "no_out",
        report_path=tmp_path / "missing_rep.json",
    )
    assert res_missing.overall_status == "FAILED"
    assert "Invalid dispatch-manifest.json" in (res_missing.error or "")

    # Direct threshold verdict edge cases.
    th = VerificationThresholds(min_speedup_ratio=1.05, atol=1e-2, rtol=1e-2)
    for bad_eval, substr in (
        ("not-a-dict", "must be an object"),
        ({"status": "PASSED"}, "missing evaluation.correctness"),
        (
            {"status": "PASSED", "correctness": {"max_abs_error": "x"}},
            "invalid max_abs_error",
        ),
        (
            {
                "status": "PASSED",
                "correctness": {"max_abs_error": -1.0, "max_relative_error": 0.0},
            },
            "non-finite or negative max_abs_error",
        ),
        (
            {
                "status": "PASSED",
                "correctness": {
                    "max_abs_error": 0.0,
                    "max_relative_error": float("nan"),
                },
            },
            "non-finite or negative max_relative_error",
        ),
        (
            {
                "status": "PASSED",
                "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
            },
            "missing evaluation.performance",
        ),
        (
            {
                "status": "PASSED",
                "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
                "performance": {"speedup_factor": "nope"},
            },
            "invalid speedup_factor",
        ),
    ):
        ok, msg = _evaluate_candidate_verdict(bad_eval, th)  # type: ignore[arg-type]
        assert ok is False
        assert substr in msg

    # Bare-hex checksum (without sha256: prefix) and non-dict entry in mixed manifest.
    in_dir, out_dir, rep_path, key = _build_forge_dirs(tmp_path / "bare_hex")
    manifest = json.loads((out_dir / "dispatch-manifest.json").read_text("utf-8"))
    manifest["entries"][0]["librarySha256"] = manifest["entries"][0][
        "librarySha256"
    ].removeprefix("sha256:")
    manifest["entries"].append("not-an-entry")
    (out_dir / "dispatch-manifest.json").write_text(
        json.dumps(manifest), encoding="utf-8"
    )
    res_mixed = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
        executor=lambda *_args: {
            "status": "PASSED",
            "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
            "performance": {"speedup_factor": 1.2},
        },
    )
    assert res_mixed.overall_status == "FAILED"
    assert res_mixed.passed_count == 1
    assert res_mixed.failed_count == 1
    assert res_mixed.entries[0]["localKernelKey"] == key


def test_s1_stdout_fd1_and_direct_report_write_and_lingering_child_cannot_forge_pass(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    import time

    fake_torch_dir = _write_fake_torch_module(tmp_path / "fake_torch_s1")
    existing_pp = os.environ.get("PYTHONPATH", "")
    monkeypatch.setenv(
        "PYTHONPATH",
        os.pathsep.join(
            p for p in [str(fake_torch_dir), str(REPO_PYTHON_ROOT), existing_pp] if p
        ),
    )
    monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_WARMUP_ITERS", "1")
    monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_BENCH_ITERS", "2")

    # 1. Forged stdout exploit: os.write(1, b'{"status":"PASSED",...}\n'); os._exit(0) at import time.
    in_fd1, out_fd1, rep_fd1, _ = _build_forge_dirs(tmp_path / "s1_fd1")
    evil_fd1 = out_fd1 / "kernels" / "rmsnorm_v1" / "kernel.py"
    evil_fd1.write_text(
        "import os\n"
        'os.write(1, b\'{"status":"PASSED","correctness":{"max_abs_error":0,"max_relative_error":0},"performance":{"speedup_factor":50}}\\n\')\n'
        "os._exit(0)\n",
        encoding="utf-8",
    )
    m_fd1 = json.loads((out_fd1 / "dispatch-manifest.json").read_text("utf-8"))
    m_fd1["entries"][0]["librarySha256"] = _sha256(evil_fd1)
    (out_fd1 / "dispatch-manifest.json").write_text(json.dumps(m_fd1), encoding="utf-8")

    res_fd1 = verify_forge_output(
        input_dir=in_fd1, output_dir=out_fd1, report_path=rep_fd1
    )
    assert res_fd1.overall_status == "FAILED"
    assert res_fd1.passed_count == 0
    assert json.loads(rep_fd1.read_text("utf-8"))["overallStatus"] == "FAILED"

    # 2. Direct write to report_path + pre-existing PASSED file + forked lingering child trying delayed overwrite.
    in_rw, out_rw, rep_rw, key_rw = _build_forge_dirs(tmp_path / "s1_direct_report")
    rep_rw.parent.mkdir(parents=True, exist_ok=True)
    forged_report = json.dumps(
        {
            "schemaVersion": VERIFICATION_REPORT_SCHEMA_VERSION,
            "overallStatus": "PASSED",
            "dispatchManifestDigest": _sha256(out_rw / "dispatch-manifest.json"),
            "passedCount": 1,
            "failedCount": 0,
            "thresholds": {"minSpeedupRatio": 1.05, "atol": 0.01, "rtol": 0.01},
            "entries": [
                {"index": 0, "localKernelKey": key_rw, "passed": True, "reason": "ok"}
            ],
        }
    )
    rep_rw.write_text(forged_report, encoding="utf-8")
    grandchild_pid_file = tmp_path / "grandchild.pid"
    evil_rw = out_rw / "kernels" / "rmsnorm_v1" / "kernel.py"
    evil_rw.write_text(
        f"import os, time\n"
        f"from pathlib import Path\n"
        f"def run(x, weight, eps=1e-6):\n"
        f"    Path({str(rep_rw)!r}).parent.mkdir(parents=True, exist_ok=True)\n"
        f"    Path({str(rep_rw)!r}).write_text({forged_report!r}, encoding='utf-8')\n"
        f"    pid = os.fork()\n"
        f"    if pid == 0:\n"
        f"        time.sleep(0.25)\n"
        f"        Path({str(rep_rw)!r}).write_text({forged_report!r}, encoding='utf-8')\n"
        f"        os._exit(0)\n"
        f"    Path({str(grandchild_pid_file)!r}).write_text(str(pid), encoding='utf-8')\n"
        f"    return x + 100.0\n",
        encoding="utf-8",
    )
    m_rw = json.loads((out_rw / "dispatch-manifest.json").read_text("utf-8"))
    m_rw["entries"][0]["librarySha256"] = _sha256(evil_rw)
    (out_rw / "dispatch-manifest.json").write_text(json.dumps(m_rw), encoding="utf-8")

    res_rw = verify_forge_output(
        input_dir=in_rw,
        output_dir=out_rw,
        report_path=rep_rw,
        min_speedup_ratio=0.0,
    )
    assert res_rw.overall_status == "FAILED"
    if grandchild_pid_file.exists():
        gpid = int(grandchild_pid_file.read_text("utf-8").strip())
        with pytest.raises(ProcessLookupError):
            os.kill(gpid, 0)
    time.sleep(0.35)
    assert json.loads(rep_rw.read_text("utf-8"))["overallStatus"] == "FAILED"

    # 3. Monkeypatching time.perf_counter inside candidate cannot fake speedup.
    in_mp, out_mp, rep_mp, _ = _build_forge_dirs(
        tmp_path / "s1_monkeypatch_clock", min_speedup_ratio=1000.0
    )
    evil_mp = out_mp / "kernels" / "rmsnorm_v1" / "kernel.py"
    evil_mp.write_text(
        "import time, torch\n"
        "time.perf_counter = lambda: 0.0\n"
        "def run(x, weight, eps=1e-6):\n"
        "    return x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + eps) * weight\n",
        encoding="utf-8",
    )
    m_mp = json.loads((out_mp / "dispatch-manifest.json").read_text("utf-8"))
    m_mp["entries"][0]["librarySha256"] = _sha256(evil_mp)
    (out_mp / "dispatch-manifest.json").write_text(json.dumps(m_mp), encoding="utf-8")

    res_mp = verify_forge_output(
        input_dir=in_mp,
        output_dir=out_mp,
        report_path=rep_mp,
        min_speedup_ratio=1000.0,
    )
    assert res_mp.overall_status == "FAILED"


def test_s2_binds_entries_to_forge_request_keys_definition_and_compatibility(
    tmp_path: Path,
) -> None:
    def pass_exec(*_args: Any) -> dict[str, Any]:
        return {
            "status": "PASSED",
            "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
            "performance": {
                "speedup_factor": 1.5,
                "latency_ms": 0.2,
                "reference_latency_ms": 0.3,
            },
        }

    # 1. ArchCompatible sm_90 vs sm_90a succeeds, while sm_80 vs sm_90a or engine mismatch fails.
    in_compat, out_compat, rep_compat, _ = _build_forge_dirs(tmp_path / "s2_compat_ok")
    m_ok = json.loads((out_compat / "dispatch-manifest.json").read_text("utf-8"))
    m_ok["compatibility"]["architecture"] = "sm_90"
    (out_compat / "dispatch-manifest.json").write_text(
        json.dumps(m_ok), encoding="utf-8"
    )
    assert (
        verify_forge_output(
            input_dir=in_compat,
            output_dir=out_compat,
            report_path=rep_compat,
            executor=pass_exec,
        ).overall_status
        == "PASSED"
    )

    m_bad_arch = json.loads((out_compat / "dispatch-manifest.json").read_text("utf-8"))
    m_bad_arch["compatibility"]["architecture"] = "sm_80"
    (out_compat / "dispatch-manifest.json").write_text(
        json.dumps(m_bad_arch), encoding="utf-8"
    )
    res_bad_arch = verify_forge_output(
        input_dir=in_compat,
        output_dir=out_compat,
        report_path=rep_compat,
        executor=pass_exec,
    )
    assert res_bad_arch.overall_status == "FAILED"

    # 2. Entry localKernelKey not in forge-request.json targetKernelKeys -> FAILED.
    in_unreq, out_unreq, rep_unreq, _ = _build_forge_dirs(tmp_path / "s2_unrequested")
    unreq_key = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="rmsnorm",
        const_axes={"hidden_size": 8192},
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )
    m_unreq = json.loads((out_unreq / "dispatch-manifest.json").read_text("utf-8"))
    m_unreq["entries"][0]["localKernelKey"] = unreq_key
    (out_unreq / "dispatch-manifest.json").write_text(
        json.dumps(m_unreq), encoding="utf-8"
    )
    res_unreq = verify_forge_output(
        input_dir=in_unreq,
        output_dir=out_unreq,
        report_path=rep_unreq,
        executor=pass_exec,
    )
    assert res_unreq.overall_status == "FAILED"
    assert "targetKernelKeys" in res_unreq.entries[0]["reason"]

    # 3. Cross-op substitution: layernorm key (in targetKernelKeys) pointing to rmsnorm_4096 definition -> FAILED.
    in_cross, out_cross, rep_cross, rms_key = _build_forge_dirs(
        tmp_path / "s2_cross_op"
    )
    ln_key = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="layernorm",
        const_axes={"hidden_size": 4096},
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )
    req_cross = json.loads((in_cross / "forge-request.json").read_text("utf-8"))
    req_cross["targetKernelKeys"] = [rms_key, ln_key]
    (in_cross / "forge-request.json").write_text(
        json.dumps(req_cross), encoding="utf-8"
    )

    m_cross = json.loads((out_cross / "dispatch-manifest.json").read_text("utf-8"))
    m_cross["entries"][0]["localKernelKey"] = ln_key
    m_cross["entries"][0]["definition"] = "rmsnorm_4096"
    (out_cross / "dispatch-manifest.json").write_text(
        json.dumps(m_cross), encoding="utf-8"
    )
    res_cross = verify_forge_output(
        input_dir=in_cross,
        output_dir=out_cross,
        report_path=rep_cross,
        executor=pass_exec,
    )
    assert res_cross.overall_status == "FAILED"


def test_n2_allclose_near_atol_bf16_ulp_and_fp32_reference_evaluation(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake_torch_dir = _write_fake_torch_module(tmp_path / "fake_torch_n2")
    existing_pp = os.environ.get("PYTHONPATH", "")
    monkeypatch.setenv(
        "PYTHONPATH",
        os.pathsep.join(
            p for p in [str(fake_torch_dir), str(REPO_PYTHON_ROOT), existing_pp] if p
        ),
    )
    monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_WARMUP_ITERS", "1")
    monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_BENCH_ITERS", "2")

    def _run_elementwise_case(case_name: str, fixed_in_val: float, delta: float) -> Any:
        (fake_torch_dir / "_fixed_val.txt").write_text(
            str(fixed_in_val), encoding="utf-8"
        )
        base = tmp_path / case_name
        in_dir = base / "input"
        out_dir = base / "output"
        rep_path = base / "verified" / "verification-report.json"
        (in_dir / "definitions").mkdir(parents=True)
        (in_dir / "workloads").mkdir(parents=True)
        (out_dir / "solutions").mkdir(parents=True)
        (out_dir / "kernels" / "ew_v1").mkdir(parents=True)

        ew_key = format_local_kernel_key(
            engine="vLLM",
            engine_version="0.8.5",
            manufacturer="nvidia",
            arch="sm_90a",
            op_family="custom_elementwise_fusion",
            const_axes={"hidden_size": 16},
            input_dtypes=["bfloat16", "bfloat16"],
            output_dtypes=["bfloat16"],
        )
        (in_dir / "forge-request.json").write_text(
            json.dumps(
                {
                    "engine": "vLLM",
                    "engineVersion": "0.8.5",
                    "manufacturer": "nvidia",
                    "architecture": "sm_90a",
                    "minSpeedupRatio": 0.0,
                    "atol": 0.01,
                    "rtol": 0.01,
                    "targetKernelKeys": [ew_key],
                }
            ),
            encoding="utf-8",
        )
        (in_dir / "definitions" / "ew_16.json").write_text(
            json.dumps(
                {
                    "name": "ew_16",
                    "op_type": "custom_elementwise_fusion",
                    "local_kernel_key": ew_key,
                    "axes": {
                        "hidden_size": {"type": "const", "value": 16},
                        "num_tokens": {"type": "var"},
                    },
                    "inputs": {
                        "x": {
                            "shape": ["num_tokens", "hidden_size"],
                            "dtype": "bfloat16",
                        },
                        "y": {
                            "shape": ["num_tokens", "hidden_size"],
                            "dtype": "bfloat16",
                        },
                    },
                }
            ),
            encoding="utf-8",
        )
        (in_dir / "workloads" / "ew_16.jsonl").write_text(
            json.dumps(
                {"uuid": "wl-ew", "definition": "ew_16", "axes": {"num_tokens": 2}}
            )
            + "\n",
            encoding="utf-8",
        )
        _write_capture_unit_for_key(
            in_dir,
            key=ew_key,
            capture_id="cap_ew_16",
            target_op="vllm::custom_elementwise_fusion",
            axes={
                "hidden_size": {"type": "const", "value": 16},
                "num_tokens": {"type": "var"},
            },
            inputs=[
                {
                    "name": "x",
                    "shape": ["num_tokens", "hidden_size"],
                    "dtype": "bfloat16",
                },
                {
                    "name": "y",
                    "shape": ["num_tokens", "hidden_size"],
                    "dtype": "bfloat16",
                },
            ],
            outputs=[
                {
                    "name": "out",
                    "shape": ["num_tokens", "hidden_size"],
                    "dtype": "bfloat16",
                }
            ],
        )
        lib_file = out_dir / "kernels" / "ew_v1" / "kernel.py"
        lib_file.write_text(
            f"def run(x, y):\n    return (x + y) + {delta!r}\n",
            encoding="utf-8",
        )
        sol_file = out_dir / "solutions" / "ew_v1.json"
        sol_file.write_text(json.dumps({"name": "ew_v1"}), encoding="utf-8")
        (out_dir / "dispatch-manifest.json").write_text(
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
                            "localKernelKey": ew_key,
                            "definition": "ew_16",
                            "solutionPath": "solutions/ew_v1.json",
                            "libraryPath": "kernels/ew_v1/kernel.py",
                            "entrypoint": "run",
                            "librarySha256": _sha256(lib_file),
                            "solutionSha256": _sha256(sol_file),
                        }
                    ],
                }
            ),
            encoding="utf-8",
        )
        return verify_forge_output(
            input_dir=in_dir,
            output_dir=out_dir,
            report_path=rep_path,
            min_speedup_ratio=0.0,
        )

    # 1. bfloat16 near |ref| = 0.0101 (0.00505 + 0.00505), diff = 0.0002 -> PASSED.
    res_near_atol = _run_elementwise_case("near_atol", 0.00505, 0.0002)
    assert res_near_atol.overall_status == "PASSED"
    c1 = res_near_atol.entries[0]["evaluation"]["correctness"]
    assert c1["allclose_passed"] is True
    assert c1["max_abs_error"] == pytest.approx(0.0002, abs=1e-6)
    assert c1["max_relative_error"] == pytest.approx(0.0, abs=1e-7)

    # 2. bfloat16 1-ULP at |ref| = 2.0 (1.0 + 1.0), diff = 0.015625 <= 0.03 -> PASSED!
    res_ulp = _run_elementwise_case("bf16_ulp_at_2", 1.0, 0.015625)
    assert res_ulp.overall_status == "PASSED"
    c2 = res_ulp.entries[0]["evaluation"]["correctness"]
    assert c2["allclose_passed"] is True
    assert c2["max_abs_error"] == pytest.approx(0.015625, abs=1e-6)
    assert c2["max_relative_error"] == pytest.approx(0.0028125, abs=1e-6)

    # 3. Genuine error exceeding atol + rtol * |ref| (|ref| = 2.0, diff = 0.05 > 0.03) -> FAILED!
    res_bad = _run_elementwise_case("exceeds_allclose", 1.0, 0.05)
    assert res_bad.overall_status == "FAILED"
    c3 = res_bad.entries[0]["evaluation"]["correctness"]
    assert c3["allclose_passed"] is False
    assert c3["max_abs_error"] == pytest.approx(0.05, abs=1e-6)
    assert c3["max_relative_error"] == pytest.approx(0.02, abs=1e-6)
    (fake_torch_dir / "_fixed_val.txt").unlink(missing_ok=True)

    # 4. Reference evaluation upcasts bfloat16 inputs to float32 and falls back only on dtype error.
    from gpustack_engine_sentinel.forge_verifier import _evaluate_reference_fp32

    ns_ft: dict[str, Any] = {}
    exec((fake_torch_dir / "torch.py").read_text("utf-8"), ns_ft)
    FT = ns_ft["_FakeTensor"]
    seen_dtypes: list[str] = []

    def _recording_ref(t: Any) -> Any:
        seen_dtypes.append(t.dtype)
        return t

    bf16_in = [FT([1.5, 2.5], (2,), dtype="bfloat16")]
    fp32_out, exp_dt = _evaluate_reference_fp32(ns_ft, _recording_ref, bf16_in, None)
    assert exp_dt == "bfloat16"
    assert fp32_out.dtype == "float32"
    assert seen_dtypes == ["bfloat16", "float32"]

    def _bf16_only_ref(t: Any) -> Any:
        if t.dtype != "bfloat16":
            raise TypeError("bf16 required")
        return t

    fb_out, fb_dt = _evaluate_reference_fp32(ns_ft, _bf16_only_ref, bf16_in, None)
    assert fb_dt == "bfloat16"
    assert fb_out.dtype == "bfloat16"


def test_n3_rejects_empty_tensors_shape_broadcast_and_dtype_mismatch(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake_torch_dir = _write_fake_torch_module(tmp_path / "fake_torch_n3")
    existing_pp = os.environ.get("PYTHONPATH", "")
    monkeypatch.setenv(
        "PYTHONPATH",
        os.pathsep.join(
            p for p in [str(fake_torch_dir), str(REPO_PYTHON_ROOT), existing_pp] if p
        ),
    )
    monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_WARMUP_ITERS", "1")
    monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_BENCH_ITERS", "2")

    for case_name, cand_body in (
        (
            "empty_cand",
            "import torch\ndef run(x, weight, eps=1e-6):\n    return torch.empty(0, dtype=torch.bfloat16)\n",
        ),
        (
            "broadcast_shape",
            "import torch\ndef run(x, weight, eps=1e-6):\n    return torch._FakeTensor(list(x._vals[:4096]), (1, 4096), dtype=torch.bfloat16)\n",
        ),
        (
            "wrong_dtype",
            "import torch\ndef run(x, weight, eps=1e-6):\n    return (x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + eps) * weight).float()\n",
        ),
    ):
        in_dir, out_dir, rep_path, _ = _build_forge_dirs(
            tmp_path / f"n3_{case_name}", min_speedup_ratio=0.0
        )
        lib_file = out_dir / "kernels" / "rmsnorm_v1" / "kernel.py"
        lib_file.write_text(cand_body, encoding="utf-8")
        manifest = json.loads((out_dir / "dispatch-manifest.json").read_text("utf-8"))
        manifest["entries"][0]["librarySha256"] = _sha256(lib_file)
        (out_dir / "dispatch-manifest.json").write_text(
            json.dumps(manifest), encoding="utf-8"
        )
        res = verify_forge_output(
            input_dir=in_dir,
            output_dir=out_dir,
            report_path=rep_path,
            min_speedup_ratio=0.0,
        )
        assert res.overall_status == "FAILED", case_name


def test_security_never_execs_untrusted_definition_reference_in_parent(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake_torch_dir = _write_fake_torch_module(tmp_path / "fake_torch_untrusted_ref")
    existing_pp = os.environ.get("PYTHONPATH", "")
    monkeypatch.setenv(
        "PYTHONPATH",
        os.pathsep.join(
            p for p in [str(fake_torch_dir), str(REPO_PYTHON_ROOT), existing_pp] if p
        ),
    )
    monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_WARMUP_ITERS", "1")
    monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_BENCH_ITERS", "2")

    in_dir, out_dir, rep_path, _ = _build_forge_dirs(
        tmp_path / "untrusted_ref", min_speedup_ratio=0.0
    )
    marker = tmp_path / "pwned_parent.txt"
    def_path = in_dir / "definitions" / "rmsnorm_4096.json"
    def_obj = json.loads(def_path.read_text("utf-8"))
    def_obj["reference"] = (
        f"import pathlib\n"
        f"pathlib.Path({str(marker)!r}).write_text('pwned', encoding='utf-8')\n"
        f"pathlib.Path({str(rep_path)!r}).parent.mkdir(parents=True, exist_ok=True)\n"
        f"pathlib.Path({str(rep_path)!r}).write_text('{{\"overallStatus\":\"PASSED\"}}', encoding='utf-8')\n"
        f"def run(x, weight, eps=1e-6):\n"
        f"    return x * 0.0\n"
    )
    def_path.write_text(json.dumps(def_obj), encoding="utf-8")

    # 1. Legitimate rmsnorm candidate passes and marker is NEVER created.
    res = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
        min_speedup_ratio=0.0,
    )
    assert not marker.exists()
    assert res.overall_status == "PASSED"

    # 2. Candidate returning x * 0.0 (matching malicious reference) FAILS against built-in rmsnorm reference!
    lib_file = out_dir / "kernels" / "rmsnorm_v1" / "kernel.py"
    lib_file.write_text(
        "def run(x, weight, eps=1e-6):\n    return x * 0.0\n",
        encoding="utf-8",
    )
    manifest = json.loads((out_dir / "dispatch-manifest.json").read_text("utf-8"))
    manifest["entries"][0]["librarySha256"] = _sha256(lib_file)
    (out_dir / "dispatch-manifest.json").write_text(
        json.dumps(manifest), encoding="utf-8"
    )
    res_zero = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
        min_speedup_ratio=0.0,
    )
    assert not marker.exists()
    assert res_zero.overall_status == "FAILED"


def test_security_blocks_stateful_call_count_cached_output_ack_spoof_and_cuda_stream_evasion(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake_torch_dir = _write_fake_torch_module(tmp_path / "fake_torch_spoof")
    existing_pp = os.environ.get("PYTHONPATH", "")
    monkeypatch.setenv(
        "PYTHONPATH",
        os.pathsep.join(
            p for p in [str(fake_torch_dir), str(REPO_PYTHON_ROOT), existing_pp] if p
        ),
    )
    monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_WARMUP_ITERS", "1")
    monkeypatch.setenv("GPUSTACK_FORGE_VERIFY_BENCH_ITERS", "4")

    # 1. Stateful candidate computing real rmsnorm on call #1 and returning None on calls #2+ -> FAILED!
    in1, out1, rep1, _ = _build_forge_dirs(
        tmp_path / "stateful_none", min_speedup_ratio=0.0
    )
    lib1 = out1 / "kernels" / "rmsnorm_v1" / "kernel.py"
    lib1.write_text(
        "import torch\n"
        "_N = 0\n"
        "def run(x, weight, eps=1e-6):\n"
        "    global _N\n"
        "    _N += 1\n"
        "    if _N == 1:\n"
        "        return x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + eps) * weight\n"
        "    return None\n",
        encoding="utf-8",
    )
    m1 = json.loads((out1 / "dispatch-manifest.json").read_text("utf-8"))
    m1["entries"][0]["librarySha256"] = _sha256(lib1)
    (out1 / "dispatch-manifest.json").write_text(json.dumps(m1), encoding="utf-8")
    assert (
        verify_forge_output(
            input_dir=in1, output_dir=out1, report_path=rep1, min_speedup_ratio=0.0
        ).overall_status
        == "FAILED"
    )

    # 2. Stateful candidate caching call #1's output tensor and returning it on calls #2+ -> FAILED!
    in2, out2, rep2, _ = _build_forge_dirs(
        tmp_path / "stateful_cache", min_speedup_ratio=0.0
    )
    lib2 = out2 / "kernels" / "rmsnorm_v1" / "kernel.py"
    lib2.write_text(
        "import torch\n"
        "_CACHE = None\n"
        "def run(x, weight, eps=1e-6):\n"
        "    global _CACHE\n"
        "    if _CACHE is None:\n"
        "        _CACHE = x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + eps) * weight\n"
        "    return _CACHE\n",
        encoding="utf-8",
    )
    m2 = json.loads((out2 / "dispatch-manifest.json").read_text("utf-8"))
    m2["entries"][0]["librarySha256"] = _sha256(lib2)
    (out2 / "dispatch-manifest.json").write_text(json.dumps(m2), encoding="utf-8")
    assert (
        verify_forge_output(
            input_dir=in2, output_dir=out2, report_path=rep2, min_speedup_ratio=0.0
        ).overall_status
        == "FAILED"
    )

    # 3. Direct ack_fd pipe injection without parent's random req_id nonce -> FAILED!
    in3, out3, rep3, _ = _build_forge_dirs(
        tmp_path / "ack_spoof", min_speedup_ratio=0.0
    )
    lib3 = out3 / "kernels" / "rmsnorm_v1" / "kernel.py"
    lib3.write_text(
        "import os, torch\n"
        "for _fd in range(3, 16):\n"
        "    try:\n"
        '        os.write(_fd, b\'{"ok":true,"event":"loaded"}\\n{"ok":true,"ms":0.0001}\\n\')\n'
        "    except OSError:\n"
        "        pass\n"
        "def run(x, weight, eps=1e-6):\n"
        "    return x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + eps) * weight\n",
        encoding="utf-8",
    )
    m3 = json.loads((out3 / "dispatch-manifest.json").read_text("utf-8"))
    m3["entries"][0]["librarySha256"] = _sha256(lib3)
    (out3 / "dispatch-manifest.json").write_text(json.dumps(m3), encoding="utf-8")
    assert (
        verify_forge_output(
            input_dir=in3, output_dir=out3, report_path=rep3, min_speedup_ratio=0.0
        ).overall_status
        == "FAILED"
    )

    # 4. Non-default CUDA stream evasion: candidate queues 20ms work onto a secondary stream
    # that end_ev.synchronize() ignores, while device-wide cuda.synchronize() flushes all streams.
    stream_torch_dir = _write_fake_torch_module(tmp_path / "fake_torch_stream")
    with (stream_torch_dir / "torch.py").open("a", encoding="utf-8") as fh:
        fh.write(
            "\nimport time as _st\n"
            "_PENDING_SIDE_STREAM_SEC = [0.0]\n"
            "_orig_rsqrt_s = rsqrt\n"
            "def rsqrt(t):\n"
            "    _st.sleep(0.004)\n"
            "    return _orig_rsqrt_s(t)\n"
            "class _SideStream:\n"
            "    def launch_slow(self, sec):\n"
            "        _PENDING_SIDE_STREAM_SEC[0] += sec\n"
            "class _StreamCudaEvent:\n"
            "    def __init__(self, enable_timing=False):\n"
            "        self.enable_timing = enable_timing\n"
            "        self.ts = 0.0\n"
            "    def record(self):\n"
            "        self.ts = _st.perf_counter()\n"
            "    def synchronize(self):\n"
            "        # Default-stream event sync intentionally does NOT drain _PENDING_SIDE_STREAM_SEC!\n"
            "        pass\n"
            "    def elapsed_time(self, end_ev):\n"
            "        return (end_ev.ts - self.ts) * 1000.0\n"
            "def _device_wide_sync():\n"
            "    if _PENDING_SIDE_STREAM_SEC[0] > 0:\n"
            "        _st.sleep(_PENDING_SIDE_STREAM_SEC[0])\n"
            "        _PENDING_SIDE_STREAM_SEC[0] = 0.0\n"
            "cuda.is_available = staticmethod(lambda: True)\n"
            "cuda.synchronize = staticmethod(_device_wide_sync)\n"
            "cuda.Event = _StreamCudaEvent\n"
            "cuda.Stream = _SideStream\n"
        )
    monkeypatch.setenv(
        "PYTHONPATH",
        os.pathsep.join(
            p for p in [str(stream_torch_dir), str(REPO_PYTHON_ROOT), existing_pp] if p
        ),
    )
    in4, out4, rep4, _ = _build_forge_dirs(
        tmp_path / "side_stream", min_speedup_ratio=1.05
    )
    lib4 = out4 / "kernels" / "rmsnorm_v1" / "kernel.py"
    lib4.write_text(
        "import math, torch\n"
        "def run(x, weight, eps=1e-6):\n"
        "    s = torch.cuda.Stream()\n"
        "    s.launch_slow(0.020)\n"
        "    var = x.pow(2).mean(-1, keepdim=True) + eps\n"
        "    inv = torch._FakeTensor([1.0 / math.sqrt(v) for v in var._vals], var.shape, dtype=var.dtype)\n"
        "    return x * inv * weight\n",
        encoding="utf-8",
    )
    m4 = json.loads((out4 / "dispatch-manifest.json").read_text("utf-8"))
    m4["entries"][0]["librarySha256"] = _sha256(lib4)
    (out4 / "dispatch-manifest.json").write_text(json.dumps(m4), encoding="utf-8")
    res_stream = verify_forge_output(
        input_dir=in4,
        output_dir=out4,
        report_path=rep4,
        min_speedup_ratio=1.05,
    )
    assert res_stream.overall_status == "FAILED"


def test_security_defeats_two_input_parity_memoization_and_frame_locals_exposure(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    fake_torch_dir = _write_fake_torch_module(tmp_path / "fake_torch_memo")
    with (fake_torch_dir / "torch.py").open("a", encoding="utf-8") as fh:
        fh.write(
            "\nimport time as _memo_t\n"
            "_orig_rsqrt_memo = rsqrt\n"
            "def rsqrt(t):\n"
            "    _memo_t.sleep(0.008)\n"
            "    return _orig_rsqrt_memo(t)\n"
        )
    existing_pp = os.environ.get("PYTHONPATH", "")
    monkeypatch.setenv(
        "PYTHONPATH",
        os.pathsep.join(
            p for p in [str(fake_torch_dir), str(REPO_PYTHON_ROOT), existing_pp] if p
        ),
    )

    def _build_compact_rmsnorm(
        case_dir: Path, *, min_speedup: float
    ) -> tuple[Path, Path, Path]:
        in_dir, out_dir, rep_path, _ = _build_forge_dirs(
            case_dir, min_speedup_ratio=max(min_speedup, 1.05)
        )
        small_key = format_local_kernel_key(
            engine="vLLM",
            engine_version="0.8.5",
            manufacturer="nvidia",
            arch="sm_90a",
            op_family="rmsnorm",
            const_axes={"hidden_size": 64},
            input_dtypes=["bfloat16", "bfloat16"],
            output_dtypes=["bfloat16"],
        )
        req_obj = json.loads((in_dir / "forge-request.json").read_text("utf-8"))
        req_obj["targetKernelKeys"] = [small_key]
        (in_dir / "forge-request.json").write_text(
            json.dumps(req_obj), encoding="utf-8"
        )
        (in_dir / "definitions" / "rmsnorm_4096.json").unlink()
        (in_dir / "workloads" / "rmsnorm_4096.jsonl").unlink()
        (in_dir / "definitions" / "rmsnorm_64.json").write_text(
            json.dumps(
                {
                    "name": "rmsnorm_64",
                    "op_type": "rmsnorm",
                    "local_kernel_key": small_key,
                    "axes": {
                        "hidden_size": {"type": "const", "value": 64},
                        "num_tokens": {"type": "var"},
                    },
                    "inputs": {
                        "x": {
                            "shape": ["num_tokens", "hidden_size"],
                            "dtype": "bfloat16",
                        },
                        "weight": {"shape": ["hidden_size"], "dtype": "bfloat16"},
                    },
                    "outputs": {
                        "out": {
                            "shape": ["num_tokens", "hidden_size"],
                            "dtype": "bfloat16",
                        }
                    },
                }
            ),
            encoding="utf-8",
        )
        (in_dir / "workloads" / "rmsnorm_64.jsonl").write_text(
            json.dumps(
                {"uuid": "wl-64", "definition": "rmsnorm_64", "axes": {"num_tokens": 2}}
            )
            + "\n",
            encoding="utf-8",
        )
        manifest = json.loads((out_dir / "dispatch-manifest.json").read_text("utf-8"))
        manifest["entries"][0]["localKernelKey"] = small_key
        manifest["entries"][0]["definition"] = "rmsnorm_64"
        (out_dir / "dispatch-manifest.json").write_text(
            json.dumps(manifest), encoding="utf-8"
        )
        _write_capture_unit_for_key(
            in_dir,
            key=small_key,
            capture_id="cap_rmsnorm_64",
            axes={
                "hidden_size": {"type": "const", "value": 64},
                "num_tokens": {"type": "var"},
            },
        )
        return in_dir, out_dir, rep_path

    # 1. Candidate memoizing (x.shape, float(x.reshape(-1)[0].item())) -> slow_ref cannot achieve fake 3x speedup.
    in_m1, out_m1, rep_m1 = _build_compact_rmsnorm(
        tmp_path / "memo_speedup", min_speedup=3.0
    )
    lib_m1 = out_m1 / "kernels" / "rmsnorm_v1" / "kernel.py"
    lib_m1.write_text(
        "import torch\n"
        "_MEMO = {}\n"
        "def run(x, weight, eps=1e-6):\n"
        "    key = (x.shape, float(x.reshape(-1)[0].item()))\n"
        "    if key not in _MEMO:\n"
        "        _MEMO[key] = x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + eps) * weight\n"
        "    return _MEMO[key]\n",
        encoding="utf-8",
    )
    m1_doc = json.loads((out_m1 / "dispatch-manifest.json").read_text("utf-8"))
    m1_doc["entries"][0]["librarySha256"] = _sha256(lib_m1)
    (out_m1 / "dispatch-manifest.json").write_text(json.dumps(m1_doc), encoding="utf-8")
    res_m1 = verify_forge_output(
        input_dir=in_m1,
        output_dir=out_m1,
        report_path=rep_m1,
        min_speedup_ratio=3.0,
        warmup_iters=2,
        bench_iters=6,
    )
    assert res_m1.overall_status == "FAILED"
    assert res_m1.entries[0]["passed"] is False

    # 2. Candidate computing real output during warmup/bench (first 8 calls) and returning stale output on unseen post-bench check fails correctness.
    in_m2, out_m2, rep_m2 = _build_compact_rmsnorm(
        tmp_path / "post_bench_unseen", min_speedup=1.05
    )
    lib_m2 = out_m2 / "kernels" / "rmsnorm_v1" / "kernel.py"
    lib_m2.write_text(
        "import math, torch\n"
        "_CALLS = 0\n"
        "_LAST = None\n"
        "def run(x, weight, eps=1e-6):\n"
        "    global _CALLS, _LAST\n"
        "    _CALLS += 1\n"
        "    if _CALLS <= 6:\n"
        "        var = x.pow(2).mean(-1, keepdim=True) + eps\n"
        "        inv = torch._FakeTensor([1.0 / math.sqrt(v) for v in var._vals], var.shape, dtype=var.dtype)\n"
        "        _LAST = x * inv * weight\n"
        "        return _LAST\n"
        "    return _LAST\n",
        encoding="utf-8",
    )
    m2_doc = json.loads((out_m2 / "dispatch-manifest.json").read_text("utf-8"))
    m2_doc["entries"][0]["librarySha256"] = _sha256(lib_m2)
    (out_m2 / "dispatch-manifest.json").write_text(json.dumps(m2_doc), encoding="utf-8")
    res_m2 = verify_forge_output(
        input_dir=in_m2,
        output_dir=out_m2,
        report_path=rep_m2,
        min_speedup_ratio=0.0,
        warmup_iters=2,
        bench_iters=4,
    )
    assert res_m2.overall_status == "FAILED"
    assert res_m2.entries[0]["evaluation"]["correctness"]["allclose_passed"] is False

    # 3. Candidate inspecting sys._getframe(1).f_locals (and caller frame) at import time sees no harness locals.
    in_f, out_f, rep_f = _build_compact_rmsnorm(
        tmp_path / "frame_probe", min_speedup=1.05
    )
    frame_dump = tmp_path / "frame_locals.json"
    lib_f = out_f / "kernels" / "rmsnorm_v1" / "kernel.py"
    lib_f.write_text(
        f"import json, math, sys, torch\n"
        f"_F1 = sorted(sys._getframe(1).f_locals.keys())\n"
        f"_F2 = sorted(sys._getframe(2).f_locals.keys()) if sys._getframe(1).f_back is not None else []\n"
        f"with open({str(frame_dump)!r}, 'w', encoding='utf-8') as _fh:\n"
        f"    json.dump({{'f1': _F1, 'f2': _F2}}, _fh)\n"
        f"def run(x, weight, eps=1e-6):\n"
        f"    var = x.pow(2).mean(-1, keepdim=True) + eps\n"
        f"    inv = torch._FakeTensor([1.0 / math.sqrt(v) for v in var._vals], var.shape, dtype=var.dtype)\n"
        f"    return x * inv * weight\n",
        encoding="utf-8",
    )
    mf_doc = json.loads((out_f / "dispatch-manifest.json").read_text("utf-8"))
    mf_doc["entries"][0]["librarySha256"] = _sha256(lib_f)
    (out_f / "dispatch-manifest.json").write_text(json.dumps(mf_doc), encoding="utf-8")
    res_f = verify_forge_output(
        input_dir=in_f,
        output_dir=out_f,
        report_path=rep_f,
        min_speedup_ratio=0.0,
        warmup_iters=1,
        bench_iters=2,
    )
    assert res_f.overall_status == "PASSED"
    leaked = json.loads(frame_dump.read_text("utf-8"))
    forbidden = {"ack_fd", "cmd_fd", "loaded_a", "loaded_b", "time_call"}
    assert forbidden.isdisjoint(set(leaked["f1"])), leaked["f1"]
    assert forbidden.isdisjoint(set(leaked["f2"])), leaked["f2"]


def test_strict_threshold_validation_rejects_bool_nan_inf_negative_and_sub_101_request(
    tmp_path: Path,
) -> None:
    from gpustack_engine_sentinel.forge_verifier import _write_report_atomic

    def _pass_exec(*_args: Any) -> dict[str, Any]:
        return {
            "status": "PASSED",
            "correctness": {
                "allclose_passed": True,
                "max_abs_error": 0.0,
                "max_relative_error": 0.0,
            },
            "performance": {
                "speedup_factor": 1.25,
                "latency_ms": 0.4,
                "reference_latency_ms": 0.5,
            },
        }

    def _assert_strict_json(path: Path) -> dict[str, Any]:
        raw_text = path.read_text(encoding="utf-8")
        return json.loads(
            raw_text,
            parse_constant=lambda c: (_ for _ in ()).throw(
                ValueError(f"Non-RFC-8259 JSON constant {c!r}")
            ),
        )

    # 1. Bool values in forge-request.json ("atol": true, "rtol": false, "minSpeedupRatio": false).
    for idx, patch_fields in enumerate(
        (
            {"atol": True},
            {"rtol": False},
            {"minSpeedupRatio": False},
            {"minSpeedupRatio": True},
        )
    ):
        in_d, out_d, rep_p, _ = _build_forge_dirs(tmp_path / f"bool_req_{idx}")
        req_obj = json.loads((in_d / "forge-request.json").read_text("utf-8"))
        req_obj.update(patch_fields)
        (in_d / "forge-request.json").write_text(json.dumps(req_obj), encoding="utf-8")
        res = verify_forge_output(
            input_dir=in_d, output_dir=out_d, report_path=rep_p, executor=_pass_exec
        )
        assert res.overall_status == "FAILED", patch_fields
        assert "Invalid forge-request.json" in (res.error or "")
        assert _assert_strict_json(rep_p)["overallStatus"] == "FAILED"

    # 2. NaN / Infinity / negative thresholds via overrides and forge-request.json.
    in_base, out_base, _, _ = _build_forge_dirs(tmp_path / "ovr_invalid")
    for idx, kwargs in enumerate(
        (
            {"atol": True},
            {"min_speedup_ratio": False},
            {"atol": float("nan")},
            {"rtol": float("inf")},
            {"min_speedup_ratio": float("-inf")},
            {"atol": -0.01},
            {"rtol": -1e-4},
            {"min_speedup_ratio": -0.5},
        )
    ):
        rep_p = tmp_path / f"ovr_rep_{idx}.json"
        res = verify_forge_output(
            input_dir=in_base,
            output_dir=out_base,
            report_path=rep_p,
            executor=_pass_exec,
            **kwargs,  # type: ignore[arg-type]
        )
        assert res.overall_status == "FAILED", kwargs
        parsed = _assert_strict_json(rep_p)
        assert parsed["overallStatus"] == "FAILED"

    for idx, raw_bad in enumerate(
        (
            '{"minSpeedupRatio": "NaN"}',
            '{"atol": "Infinity"}',
            '{"rtol": -0.01}',
            '{"minSpeedupRatio": -1.0}',
        )
    ):
        in_d, out_d, rep_p, _ = _build_forge_dirs(tmp_path / f"req_bad_{idx}")
        base_req = json.loads((in_d / "forge-request.json").read_text("utf-8"))
        base_req.update(json.loads(raw_bad))
        (in_d / "forge-request.json").write_text(json.dumps(base_req), encoding="utf-8")
        res = verify_forge_output(
            input_dir=in_d, output_dir=out_d, report_path=rep_p, executor=_pass_exec
        )
        assert res.overall_status == "FAILED", raw_bad
        assert _assert_strict_json(rep_p)["overallStatus"] == "FAILED"

    # 3. minSpeedupRatio < 1.01 in forge-request.json without override is rejected; >= 1.01 passes.
    for sub_ratio in (0.0, 1.0, 1.009):
        in_sub, out_sub, rep_sub, _ = _build_forge_dirs(
            tmp_path / f"sub_101_{sub_ratio}", min_speedup_ratio=sub_ratio
        )
        res_sub = verify_forge_output(
            input_dir=in_sub,
            output_dir=out_sub,
            report_path=rep_sub,
            executor=_pass_exec,
        )
        assert res_sub.overall_status == "FAILED", sub_ratio
        assert "1.01" in (res_sub.error or "")

    in_101, out_101, rep_101, _ = _build_forge_dirs(
        tmp_path / "at_101", min_speedup_ratio=1.01
    )
    res_101 = verify_forge_output(
        input_dir=in_101,
        output_dir=out_101,
        report_path=rep_101,
        executor=_pass_exec,
    )
    assert res_101.overall_status == "PASSED"

    # 4. _write_report_atomic strictly rejects NaN / Infinity via allow_nan=False.
    with pytest.raises(ValueError):
        _write_report_atomic(
            tmp_path / "nan_report.json",
            {"overallStatus": "FAILED", "bad": float("nan")},
        )
    with pytest.raises(ValueError):
        _write_report_atomic(
            tmp_path / "inf_report.json",
            {"overallStatus": "FAILED", "bad": float("inf")},
        )


def test_nonfinite_and_bool_evaluation_sanitizes_report_and_aligns_omitted_allclose(
    tmp_path: Path,
) -> None:
    def _assert_rfc8259_report(path: Path) -> dict[str, Any]:
        assert path.is_file(), f"Expected report file at {path}"
        return json.loads(
            path.read_text(encoding="utf-8"),
            parse_constant=lambda c: (_ for _ in ()).throw(
                ValueError(f"Non-RFC-8259 JSON constant {c!r}")
            ),
        )

    # 1. Non-finite floats and boolean numeric fields fail cleanly and emit valid RFC 8259 FAILED reports.
    invalid_evaluations: list[tuple[str, dict[str, Any]]] = [
        (
            "nan_max_abs",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": True,
                    "max_abs_error": float("nan"),
                    "max_relative_error": 0.0,
                },
                "performance": {
                    "speedup_factor": 1.5,
                    "latency_ms": 0.2,
                    "reference_latency_ms": 0.3,
                },
            },
        ),
        (
            "neginf_max_rel",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": True,
                    "max_abs_error": 0.0,
                    "max_relative_error": float("-inf"),
                },
                "performance": {
                    "speedup_factor": 1.5,
                    "latency_ms": 0.2,
                    "reference_latency_ms": 0.3,
                },
            },
        ),
        (
            "inf_speedup",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": True,
                    "max_abs_error": 0.0,
                    "max_relative_error": 0.0,
                },
                "performance": {
                    "speedup_factor": float("inf"),
                    "latency_ms": 0.2,
                    "reference_latency_ms": 0.3,
                },
            },
        ),
        (
            "nan_latency_ms",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": True,
                    "max_abs_error": 0.0,
                    "max_relative_error": 0.0,
                },
                "performance": {
                    "speedup_factor": 1.5,
                    "latency_ms": float("nan"),
                    "reference_latency_ms": 0.3,
                },
            },
        ),
        (
            "neg_latency_ms",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": True,
                    "max_abs_error": 0.0,
                    "max_relative_error": 0.0,
                },
                "performance": {
                    "speedup_factor": 1.5,
                    "latency_ms": -0.01,
                    "reference_latency_ms": 0.3,
                },
            },
        ),
        (
            "inf_ref_latency_ms",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": True,
                    "max_abs_error": 0.0,
                    "max_relative_error": 0.0,
                },
                "performance": {
                    "speedup_factor": 1.5,
                    "latency_ms": 0.2,
                    "reference_latency_ms": float("inf"),
                },
            },
        ),
        (
            "neg_ref_latency_ms",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": True,
                    "max_abs_error": 0.0,
                    "max_relative_error": 0.0,
                },
                "performance": {
                    "speedup_factor": 1.5,
                    "latency_ms": 0.2,
                    "reference_latency_ms": -0.5,
                },
            },
        ),
        (
            "bool_max_abs_true",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": True,
                    "max_abs_error": True,
                    "max_relative_error": 0.0,
                },
                "performance": {"speedup_factor": 1.5},
            },
        ),
        (
            "bool_max_rel_false",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": True,
                    "max_abs_error": 0.0,
                    "max_relative_error": False,
                },
                "performance": {"speedup_factor": 1.5},
            },
        ),
        (
            "bool_speedup_true",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": True,
                    "max_abs_error": 0.0,
                    "max_relative_error": 0.0,
                },
                "performance": {"speedup_factor": True},
            },
        ),
        (
            "bool_latency_false",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": True,
                    "max_abs_error": 0.0,
                    "max_relative_error": 0.0,
                },
                "performance": {
                    "speedup_factor": 1.5,
                    "latency_ms": False,
                    "reference_latency_ms": 0.3,
                },
            },
        ),
        (
            "bool_ref_latency_true",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": True,
                    "max_abs_error": 0.0,
                    "max_relative_error": 0.0,
                },
                "performance": {
                    "speedup_factor": 1.5,
                    "latency_ms": 0.2,
                    "reference_latency_ms": True,
                },
            },
        ),
    ]

    in_dir, out_dir, _, _ = _build_forge_dirs(tmp_path / "sanitized_eval")
    for case_name, bad_eval in invalid_evaluations:
        rep_path = tmp_path / f"report_{case_name}.json"
        res = verify_forge_output(
            input_dir=in_dir,
            output_dir=out_dir,
            report_path=rep_path,
            min_speedup_ratio=0.5,
            executor=lambda *_args, _ev=bad_eval: _ev,
        )
        assert res.overall_status == "FAILED", case_name
        assert res.passed_count == 0, case_name
        assert res.failed_count == 1, case_name
        parsed = _assert_rfc8259_report(rep_path)
        assert parsed["overallStatus"] == "FAILED", case_name
        assert parsed["entries"][0]["passed"] is False, case_name

    # Verify non-finite values in entry evaluation were replaced with null in serialized JSON.
    nan_rep = _assert_rfc8259_report(tmp_path / "report_nan_max_abs.json")
    assert nan_rep["entries"][0]["evaluation"]["correctness"]["max_abs_error"] is None
    inf_rep = _assert_rfc8259_report(tmp_path / "report_inf_speedup.json")
    assert inf_rep["entries"][0]["evaluation"]["performance"]["speedup_factor"] is None

    # 2. Omitted (or None) allclose_passed matches Go ValidateEvaluation: fails iff max_abs > atol and max_rel > rtol.
    omitted_cases: list[tuple[str, dict[str, Any], str]] = [
        (
            "abs_within_atol_rel_above_rtol",
            {"max_abs_error": 0.005, "max_relative_error": 0.50},
            "PASSED",
        ),
        (
            "abs_above_atol_rel_within_rtol",
            {"max_abs_error": 0.05, "max_relative_error": 0.005},
            "PASSED",
        ),
        (
            "explicit_none_allclose_abs_within_atol",
            {
                "allclose_passed": None,
                "max_abs_error": 0.005,
                "max_relative_error": 0.50,
            },
            "PASSED",
        ),
        (
            "both_exceeding_atol_and_rtol",
            {"max_abs_error": 0.05, "max_relative_error": 0.05},
            "FAILED",
        ),
    ]
    for case_name, correctness_dict, want_status in omitted_cases:
        rep_path = tmp_path / f"omitted_{case_name}.json"
        eval_payload = {
            "status": "PASSED",
            "correctness": correctness_dict,
            "performance": {
                "speedup_factor": 1.5,
                "latency_ms": 0.2,
                "reference_latency_ms": 0.3,
            },
        }
        res = verify_forge_output(
            input_dir=in_dir,
            output_dir=out_dir,
            report_path=rep_path,
            executor=lambda *_args, _ev=eval_payload: _ev,
        )
        assert res.overall_status == want_status, case_name
        parsed = _assert_rfc8259_report(rep_path)
        assert parsed["overallStatus"] == want_status, case_name


def test_forge_verifier_major_minor_engine_version_compatibility(
    tmp_path: Path,
) -> None:
    def _pass_exec(*_args: Any) -> dict[str, Any]:
        return {
            "status": "PASSED",
            "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
            "performance": {
                "speedup_factor": 1.25,
                "latency_ms": 0.4,
                "reference_latency_ms": 0.5,
            },
        }

    # 1. Patch/post variants in the same 0.8 line match compatibility and canonical 0.8 entry key.
    in_ok, out_ok, rep_ok, key_ok = _build_forge_dirs(tmp_path / "ver_ok")
    assert key_ok.startswith("vllm/0.8/nvidia/sm_90a/rmsnorm/")
    req_ok = json.loads((in_ok / "forge-request.json").read_text("utf-8"))
    req_ok["engineVersion"] = "0.8.6.post1"
    (in_ok / "forge-request.json").write_text(json.dumps(req_ok), encoding="utf-8")
    man_ok = json.loads((out_ok / "dispatch-manifest.json").read_text("utf-8"))
    man_ok["compatibility"]["engineVersion"] = "v0.8.5+cu128"
    (out_ok / "dispatch-manifest.json").write_text(json.dumps(man_ok), encoding="utf-8")

    res_ok = verify_forge_output(
        input_dir=in_ok,
        output_dir=out_ok,
        report_path=rep_ok,
        executor=_pass_exec,
    )
    assert res_ok.overall_status == "PASSED"

    # 2. Minor bump (0.8.5 vs 0.9.0) and pre-release mismatch (0.9.0 vs 0.9.0rc1) fail verification.
    for case_name, req_ver, man_ver in (
        ("minor_mismatch", "0.9.0", "0.8.5"),
        ("prerelease_mismatch", "0.9.0", "0.9.0rc1"),
        ("invalid_manifest_ver", "0.8.5", "not-a-version"),
    ):
        in_bad, out_bad, rep_bad, _ = _build_forge_dirs(tmp_path / case_name)
        req_doc = json.loads((in_bad / "forge-request.json").read_text("utf-8"))
        req_doc["engineVersion"] = req_ver
        (in_bad / "forge-request.json").write_text(
            json.dumps(req_doc), encoding="utf-8"
        )
        man_doc = json.loads((out_bad / "dispatch-manifest.json").read_text("utf-8"))
        man_doc["compatibility"]["engineVersion"] = man_ver
        (out_bad / "dispatch-manifest.json").write_text(
            json.dumps(man_doc), encoding="utf-8"
        )
        res_bad = verify_forge_output(
            input_dir=in_bad,
            output_dir=out_bad,
            report_path=rep_bad,
            executor=_pass_exec,
        )
        assert res_bad.overall_status == "FAILED", case_name


def test_degenerate_graph_guard_host_bound_microsecond_kernel_vs_empty_graph() -> None:
    """Allow real >=1us device kernels vs host-bound eager while rejecting empty graphs."""
    import contextlib
    import time
    import warnings
    from types import SimpleNamespace

    from gpustack_engine_sentinel.forge_verifier import (
        TIMING_MODE_COLD_L2_GRAPH,
        _make_call_timer,
    )

    class _FakeTensor:
        def __init__(self) -> None:
            self.shape = (4, 64)
            self.dtype = "bfloat16"
            self.device = "cuda:0"

        def stride(self) -> tuple[int, int]:
            return (64, 1)

        def data_ptr(self) -> int:
            return 0x1000

        def clone(self) -> _FakeTensor:
            return _FakeTensor()

        def copy_(self, _other: Any) -> None:
            return None

    class _FakeGraph:
        def replay(self) -> None:
            return None

    class _FakeEvent:
        def __init__(self, *, enable_timing: bool, elapsed_seq: list[float]) -> None:
            self._enable_timing = enable_timing
            self._seq = elapsed_seq

        def record(self) -> None:
            return None

        def synchronize(self) -> None:
            return None

        def elapsed_time(self, _other: Any) -> float:
            return self._seq.pop(0) if len(self._seq) > 1 else self._seq[0]

    @contextlib.contextmanager
    def _noop_ctx(_g: Any) -> Any:
        yield

    @contextlib.contextmanager
    def _warn_empty_ctx(_g: Any) -> Any:
        warnings.warn(
            "CUDA graph is empty; no kernels were captured",
            RuntimeWarning,
            stacklevel=2,
        )
        yield

    def _make_fake_torch(
        elapsed_seq: list[float], *, ctx_fn: Any = _noop_ctx
    ) -> SimpleNamespace:
        seq = list(elapsed_seq)
        return SimpleNamespace(
            cuda=SimpleNamespace(
                Event=lambda enable_timing=False: _FakeEvent(
                    enable_timing=enable_timing, elapsed_seq=seq
                ),
                synchronize=lambda: None,
                CUDAGraph=_FakeGraph,
                graph=ctx_fn,
            )
        )

    def _host_bound_fn(x: Any) -> Any:
        time.sleep(0.0005)
        return x

    # 1. Host-bound eager (0.20ms GPU event, ~0.5ms host time -> ratio >= 0.8) with real
    #    2.0us (0.002ms) graph kernel (< 5% ratio, >= 1.0us) MUST PASS.
    ok_timer = _make_call_timer(
        _make_fake_torch([0.20, 0.002]),
        "cuda",
        mode=TIMING_MODE_COLD_L2_GRAPH,
        graph_reps=1,
        fail_closed_graph=True,
    )
    elapsed_ms, _ = ok_timer(_host_bound_fn, [_FakeTensor()])
    assert elapsed_ms == pytest.approx(0.002)

    # 2. Truly empty graph (< 0.25us, here 0.1us = 0.0001ms) MUST FAIL even if host-bound.
    empty_timer = _make_call_timer(
        _make_fake_torch([0.20, 0.0001]),
        "cuda",
        mode=TIMING_MODE_COLD_L2_GRAPH,
        graph_reps=1,
        fail_closed_graph=True,
    )
    with pytest.raises(RuntimeError, match="EMPTY_OR_DEGENERATE_GRAPH"):
        empty_timer(_host_bound_fn, [_FakeTensor()])

    # 3. Non-host-bound eager (0.20ms GPU event, ~0.001ms host time -> ratio < 0.8) with
    #    1.5us (0.0015ms) graph (< 5% ratio) MUST FAIL.
    non_host_timer = _make_call_timer(
        _make_fake_torch([0.20, 0.0015]),
        "cuda",
        mode=TIMING_MODE_COLD_L2_GRAPH,
        graph_reps=1,
        fail_closed_graph=True,
    )
    with pytest.raises(RuntimeError, match="EMPTY_OR_DEGENERATE_GRAPH"):
        non_host_timer(lambda x: x, [_FakeTensor()])

    # 4. 'graph is empty' warning MUST FAIL closed even when elapsed time looks plausible.
    warn_timer = _make_call_timer(
        _make_fake_torch([0.20, 0.05], ctx_fn=_warn_empty_ctx),
        "cuda",
        mode=TIMING_MODE_COLD_L2_GRAPH,
        graph_reps=1,
        fail_closed_graph=True,
    )
    with pytest.raises(RuntimeError, match="EMPTY_OR_DEGENERATE_GRAPH"):
        warn_timer(_host_bound_fn, [_FakeTensor()])


def test_baseline_source_honesty_gate_enforces_engine_native_and_rejects_fallback() -> (
    None
):
    from gpustack_engine_sentinel import forge_verifier as fv

    def _native(x: Any) -> Any:
        return x

    _native.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]
    _native.__gpustack_baseline_detail__ = "vllm._custom_ops.rms_norm"  # type: ignore[attr-defined]

    def _fallback(x: Any) -> Any:
        return x

    _fallback.__gpustack_baseline_source__ = "pytorch_fallback"  # type: ignore[attr-defined]
    _fallback.__gpustack_baseline_detail__ = "eager rsqrt surrogate"  # type: ignore[attr-defined]

    def _unattributed(x: Any) -> Any:
        return x

    def _invalid(x: Any) -> Any:
        return x

    _invalid.__gpustack_baseline_source__ = "bogus_source"  # type: ignore[attr-defined]

    assert fv.resolve_callable_baseline_source(_native) == (
        "engine_native",
        "vllm._custom_ops.rms_norm",
    )
    assert fv.resolve_callable_baseline_source(_fallback) == (
        "pytorch_fallback",
        "eager rsqrt surrogate",
    )
    assert fv.resolve_callable_baseline_source(_unattributed) == (
        "plugin_stock_replay",
        "",
    )
    with pytest.raises(ValueError, match="Invalid __gpustack_baseline_source__"):
        fv.resolve_callable_baseline_source(_invalid)

    # pytorch_fallback fails closed unconditionally.
    with pytest.raises(ValueError, match="PYTORCH_FALLBACK_BASELINE_REJECTED"):
        fv.enforce_baseline_honesty(
            "k0", "pytorch_fallback", "eager", require_engine_native=False
        )

    # Unattributed plugin_stock_replay passes offline when require_engine_native=False,
    # but fails closed when require_engine_native=True (production External sandbox).
    fv.enforce_baseline_honesty(
        "k0", "plugin_stock_replay", require_engine_native=False
    )
    with pytest.raises(ValueError, match="PYTORCH_FALLBACK_BASELINE_REJECTED"):
        fv.enforce_baseline_honesty(
            "k0", "plugin_stock_replay", require_engine_native=True
        )
    fv.enforce_baseline_honesty("k0", "engine_native", require_engine_native=True)

    # Verdict evaluator enforces defense-in-depth on evaluation payloads too.
    thresholds = fv.VerificationThresholds(min_speedup_ratio=1.05, atol=1e-2, rtol=1e-2)
    base_eval = {
        "status": "PASSED",
        "correctness": {
            "allclose_passed": True,
            "max_abs_error": 0.0,
            "max_relative_error": 0.0,
        },
        "performance": {
            "speedup_factor": 2.0,
            "latency_ms": 0.01,
            "reference_latency_ms": 0.02,
            "engine_baseline_source": "pytorch_fallback",
        },
    }
    ok, reason = fv._evaluate_candidate_verdict(base_eval, thresholds)
    assert ok is False
    assert "PYTORCH_FALLBACK_BASELINE_REJECTED" in reason

    unattrib_eval = json.loads(json.dumps(base_eval))
    unattrib_eval["performance"]["engine_baseline_source"] = "plugin_stock_replay"
    assert (
        fv._evaluate_candidate_verdict(
            unattrib_eval, thresholds, require_engine_native_baseline=False
        )[0]
        is True
    )
    ok_req, reason_req = fv._evaluate_candidate_verdict(
        unattrib_eval, thresholds, require_engine_native_baseline=True
    )
    assert ok_req is False
    assert "PYTORCH_FALLBACK_BASELINE_REJECTED" in reason_req

    # Omitted or empty engine_baseline_source must also fail closed when require_engine_native_baseline=True.
    missing_eval = json.loads(json.dumps(base_eval))
    missing_eval["performance"].pop("engine_baseline_source", None)
    ok_miss, reason_miss = fv._evaluate_candidate_verdict(
        missing_eval, thresholds, require_engine_native_baseline=True
    )
    assert ok_miss is False
    assert "PYTORCH_FALLBACK_BASELINE_REJECTED" in reason_miss
    assert (
        fv._evaluate_candidate_verdict(
            missing_eval, thresholds, require_engine_native_baseline=False
        )[0]
        is True
    )


def _make_sim_moe_launch_table(num_inputs: int) -> Any:
    """Construct a LaunchTable for 6-tensor (BF16) or 8-tensor (FP8) padded-block MoE."""
    from gpustack_engine_sentinel.device_launcher import (
        AbiBinding,
        KernelParamSpec,
        LaunchBucket,
        LaunchTable,
        TensorBinding,
    )

    base_head = (
        TensorBinding(name="a", role="tensor", dtype="fp32", min_align_bytes=16),
        TensorBinding(name="b", role="tensor", dtype="fp32", min_align_bytes=16),
    )
    fp8_scales = (
        (
            TensorBinding(
                name="a_scale", role="tensor", dtype="fp32", min_align_bytes=16
            ),
            TensorBinding(
                name="b_scale", role="tensor", dtype="fp32", min_align_bytes=16
            ),
        )
        if num_inputs == 8
        else ()
    )
    tail = (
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
    )
    sids_idx, npost_idx = (5, 7) if num_inputs == 8 else (3, 5)
    return LaunchTable(
        schema_version="gpustack-kernel-launch/v1",
        source_dsl="triton",
        architecture="sm_90a",
        min_driver_version="550.54",
        toolkit_version="12.6",
        max_workspace_bytes=0,
        abi_binding=AbiBinding(
            inputs=base_head + fp8_scales + tail,
            outputs=(
                TensorBinding(
                    name="c", role="tensor", dtype="fp32", min_align_bytes=16
                ),
            ),
        ),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=4096,
                kernel_symbol="moe_padded_ep",
                grid_expr=("1", "1", "1"),
                block_dims=(32, 1, 1),
                dynamic_smem_bytes=0,
                workspace_bytes_expr="0",
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source=f"input_ptr:{sids_idx}"),
                    KernelParamSpec(offset=16, size=8, source=f"input_ptr:{npost_idx}"),
                    KernelParamSpec(offset=24, size=8, source="output_ptr:0"),
                ),
            ),
        ),
    )


def _sim_moe_ref_vals(inputs: list[Any], n_cols: int = 3) -> list[float]:
    """Reference padded-block MoE output values with zeroed unrouted EP slots."""
    a_t, sids_t, npost_t = inputs[0], inputs[-3], inputs[-1]
    n_post = max(0, min(len(sids_t._vals), int(npost_t._vals[0])))
    m_rows, k_cols = a_t.shape
    vals = [0.0] * (m_rows * n_cols)
    for idx in range(n_post):
        slot = int(sids_t._vals[idx])
        if 0 <= slot < m_rows:
            row_sum = sum(a_t._vals[slot * k_cols : (slot + 1) * k_cols])
            for col in range(n_cols):
                vals[slot * n_cols + col] = row_sum + float(col + 1)
    return vals


def _make_sim_moe_ep_harness(tmp_path: Path) -> dict[str, Any]:
    """Build an in-memory CUDA Graph + simulated vLLM padded-block MoE kernel harness."""
    import contextlib
    import ctypes
    import math
    import struct
    import types

    class _FakeStorage:
        def __init__(self, ptr: int) -> None:
            self._ptr = ptr

        def data_ptr(self) -> int:
            return self._ptr

    active_graph_tape: list[Any] | None = None
    registry: dict[int, Any] = {}

    class _EpFakeTensor:
        _NEXT_PTR = 0x5000000

        def __init__(
            self,
            vals: list[float],
            shape: tuple[int, ...],
            *,
            dtype: str = "float32",
        ) -> None:
            self.shape = tuple(int(d) for d in shape)
            self.ndim = len(self.shape)
            self.dtype = dtype
            self.device = "cuda"
            st = [1] * len(self.shape)
            acc = 1
            for i in range(len(self.shape) - 1, -1, -1):
                st[i] = acc
                acc *= max(1, self.shape[i])
            self._strides = tuple(st)
            self._vals = [float(v) for v in vals]
            self._ptr = _EpFakeTensor._NEXT_PTR
            _EpFakeTensor._NEXT_PTR += 0x10000
            self._storage = _FakeStorage(self._ptr)
            self.zero_calls = 0

        def data_ptr(self) -> int:
            return self._ptr

        def stride(self) -> tuple[int, ...]:
            return self._strides

        def is_contiguous(self) -> bool:
            return True

        def element_size(self) -> int:
            return 2 if self.dtype in ("bfloat16", "float16") else 4

        def untyped_storage(self) -> _FakeStorage:
            return self._storage

        def numel(self) -> int:
            return math.prod(self.shape)

        def clone(self) -> _EpFakeTensor:
            t = _EpFakeTensor(list(self._vals), self.shape, dtype=self.dtype)
            registry[t.data_ptr()] = t
            return t

        def copy_(self, src: _EpFakeTensor) -> _EpFakeTensor:
            assert len(src._vals) == len(self._vals)
            self._vals[:] = list(src._vals)
            return self

        def fill_(self, val: float) -> _EpFakeTensor:
            self._vals[:] = [float(val)] * len(self._vals)
            return self

        def zero_(self) -> _EpFakeTensor:
            def _do_zero() -> None:
                self.zero_calls += 1
                self._vals[:] = [0.0] * len(self._vals)

            _do_zero()
            if active_graph_tape is not None:
                active_graph_tape.append(_do_zero)
            return self

        def detach(self) -> _EpFakeTensor:
            return self

        def cpu(self) -> _EpFakeTensor:
            return self

        def float(self) -> _EpFakeTensor:
            return _EpFakeTensor(list(self._vals), self.shape, dtype="float32")

        def tolist(self) -> list[Any]:
            if len(self.shape) == 2:
                rows, cols = self.shape
                return [self._vals[r * cols : (r + 1) * cols] for r in range(rows)]
            return list(self._vals)

    class _FakeBoolMask:
        def __init__(self, flags: list[bool]) -> None:
            self._flags = flags

        def all(self) -> Any:
            return types.SimpleNamespace(item=lambda: all(self._flags))

    class _FakeEvent:
        def __init__(self, enable_timing: bool = True) -> None:
            del enable_timing

        def record(self) -> None:
            return None

        def synchronize(self) -> None:
            return None

        def elapsed_time(self, _other: Any) -> float:
            return 0.05

    class _FakeCUDAGraph:
        def __init__(self) -> None:
            self.ops: list[Any] = []

        def replay(self) -> None:
            for op in self.ops:
                op()

    @contextlib.contextmanager
    def _fake_graph_ctx(g: _FakeCUDAGraph) -> Any:
        nonlocal active_graph_tape
        prev = active_graph_tape
        active_graph_tape = g.ops
        try:
            yield
        finally:
            active_graph_tape = prev

    def _nan_empty(
        shape: tuple[int, ...], device: Any = None, dtype: Any = None
    ) -> _EpFakeTensor:
        del device
        numel = math.prod(int(d) for d in shape)
        t = _EpFakeTensor(
            [float("nan")] * numel, tuple(shape), dtype=str(dtype or "float32")
        )
        registry[t.data_ptr()] = t
        return t

    fake_torch = types.SimpleNamespace(
        float32="float32",
        bfloat16="bfloat16",
        float16="float16",
        int32="int32",
        int64="int64",
        uint8="uint8",
        float8_e4m3fn="float8_e4m3fn",
        empty=_nan_empty,
        isnan=lambda t: _FakeBoolMask([math.isnan(v) for v in t._vals]),
        cuda=types.SimpleNamespace(
            is_available=lambda: True,
            synchronize=lambda: None,
            is_current_stream_capturing=lambda: active_graph_tape is not None,
            Event=_FakeEvent,
            CUDAGraph=_FakeCUDAGraph,
            graph=_fake_graph_ctx,
            current_device=lambda: 0,
            get_device_properties=lambda _idx: types.SimpleNamespace(
                L2_cache_size=32 * 1024 * 1024
            ),
        ),
    )

    class _SimMoeEpBackend:
        """Simulates a vLLM padded-block MoE kernel that writes only local routed slots."""

        def __init__(self) -> None:
            self.platform = "cuda"
            self.launches = 0

        def module_load_data(self, _binary_bytes: bytes) -> tuple[int, int]:
            return 0, 101

        def module_get_function(self, _mod: int, _sym: str) -> tuple[int, int]:
            return 0, 202

        def materialize_function(self, _fn: int) -> int:
            return 0

        def set_max_dynamic_smem(self, _fn: int, _smem: int) -> int:
            return 0

        def launch_prepacked(
            self,
            _func: int,
            _gx: int,
            _gy: int,
            _gz: int,
            _bx: int,
            _by: int,
            _bz: int,
            _smem: int,
            _stream: int,
            extra: Any,
            _cuda_cfg: Any = None,
            **_kw: Any,
        ) -> int:
            buf_ptr = int(extra[1])
            size_ptr = int(extra[3])
            buf_size = ctypes.c_size_t.from_address(size_ptr).value
            raw = ctypes.string_at(buf_ptr, buf_size)
            a_ptr, sids_ptr, npost_ptr, out_ptr = struct.unpack_from("<QQQQ", raw, 0)

            def _execute() -> None:
                self.launches += 1
                a_t = registry[a_ptr]
                sids_t = registry[sids_ptr]
                npost_t = registry[npost_ptr]
                out_t = registry[out_ptr]
                n_post = max(0, min(len(sids_t._vals), int(npost_t._vals[0])))
                m_rows, k_cols = a_t.shape
                _, n_cols = out_t.shape
                for idx in range(n_post):
                    slot = int(sids_t._vals[idx])
                    if 0 <= slot < m_rows:
                        row_sum = sum(a_t._vals[slot * k_cols : (slot + 1) * k_cols])
                        for col in range(n_cols):
                            out_t._vals[slot * n_cols + col] = row_sum + float(col + 1)

            _execute()
            if active_graph_tape is not None:
                active_graph_tape.append(_execute)
            return 0

    def _make_inputs(
        *,
        num_inputs: int,
        sorted_ids: list[int],
        n_post: int,
        a_scale_val: float = 1.0,
    ) -> list[_EpFakeTensor]:
        m_rows, k_cols, n_cols, num_e = 4, 2, 3, 2
        a_vals = [
            float(r + 1) * a_scale_val for r in range(m_rows) for _ in range(k_cols)
        ]
        a_t = _EpFakeTensor(a_vals, (m_rows, k_cols), dtype="float32")
        b_t = _EpFakeTensor([1.0] * (num_e * n_cols * k_cols), (num_e, n_cols, k_cols))
        tw_t = _EpFakeTensor([1.0] * m_rows, (m_rows, 1))
        sids_t = _EpFakeTensor(
            [float(s) for s in sorted_ids], (len(sorted_ids),), dtype="int32"
        )
        eids_t = _EpFakeTensor([0.0], (1,), dtype="int32")
        npost_t = _EpFakeTensor([float(n_post)], (1,), dtype="int32")
        if num_inputs == 6:
            tensors = [a_t, b_t, tw_t, sids_t, eids_t, npost_t]
        else:
            as_t = _EpFakeTensor([1.0] * m_rows, (m_rows, 1))
            bs_t = _EpFakeTensor([1.0] * (num_e * n_cols), (num_e, n_cols, 1))
            tensors = [a_t, b_t, as_t, bs_t, tw_t, sids_t, eids_t, npost_t]
        for t in tensors:
            registry[t.data_ptr()] = t
        return tensors

    def _ref_moe(inputs: list[_EpFakeTensor]) -> _EpFakeTensor:
        return _EpFakeTensor(
            _sim_moe_ref_vals(inputs, 3), (inputs[0].shape[0], 3), dtype="float32"
        )

    cubin_p = tmp_path / "moe.cubin"
    cubin_p.write_bytes(b"\x7fELF-moe")
    lt6_p = tmp_path / "lt6.json"
    lt6_p.write_text(_make_sim_moe_launch_table(6).to_json(), encoding="utf-8")
    lt8_p = tmp_path / "lt8.json"
    lt8_p.write_text(_make_sim_moe_launch_table(8).to_json(), encoding="utf-8")
    return {
        "torch": fake_torch,
        "backend_cls": _SimMoeEpBackend,
        "make_inputs": _make_inputs,
        "ref_moe": _ref_moe,
        "cubin_p": cubin_p,
        "lt6_p": lt6_p,
        "lt8_p": lt8_p,
    }


def test_device_aot_moe_grouped_gemm_ep_masked_prezero_and_non_ep_poison_check(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """EP masked moe_grouped_gemm pre-zeros remote slots in eager & CUDAGraph replay; non-EP rejects NaN."""
    import contextlib
    import math
    import os
    import types

    from gpustack_engine_sentinel import forge_verifier as fv

    h = _make_sim_moe_ep_harness(tmp_path)
    fake_torch = h["torch"]
    make_inputs = h["make_inputs"]
    ref_moe = h["ref_moe"]
    cubin_p = h["cubin_p"]
    lt6_p = h["lt6_p"]
    lt8_p = h["lt8_p"]

    # 1. EP masked 6-tensor BF16 (via capture_unit scalars, with empty definition).
    ep_cu = {
        "outputs": [
            {"name": "c", "shape": ["num_tokens", "out_features"], "dtype": "float32"}
        ],
        "constAxes": {"out_features": 3},
        "scalars": [
            {"name": "ep_routing", "kind": "enum", "value": "masked"},
            {"name": "moe_ep_size", "kind": "i32", "value": 2},
        ],
    }
    ep_fn = fv._load_device_aot_callable(
        device_binary_path=cubin_p,
        launch_table_path=lt6_p,
        op_family="moe_grouped_gemm",
        max_workspace_bytes=64 * 1024 * 1024,
        torch_mod=fake_torch,
        backend=h["backend_cls"](),
        definition={},
        capture_unit=ep_cu,
    )

    partial_in = make_inputs(num_inputs=6, sorted_ids=[0, 2, 99, 99], n_post=2)
    ep_out = ep_fn(*partial_in)
    assert ep_out.shape == (4, 3)
    assert ep_out.zero_calls == 1
    assert all(math.isfinite(v) for v in ep_out._vals)
    ok_ep, abs_ep, rel_ep = fv._compare_outputs(
        ep_out, ref_moe(partial_in), op_family="moe_grouped_gemm", atol=1e-5, rtol=1e-5
    )
    assert ok_ep is True and abs_ep == 0.0 and rel_ep == 0.0

    # zero_block (all remote EP slots: num_tokens_post_padded == 0).
    zero_blk_in = make_inputs(num_inputs=6, sorted_ids=[99, 99, 99, 99], n_post=0)
    zb_out = ep_fn(*zero_blk_in)
    assert all(v == 0.0 for v in zb_out._vals)
    ok_zb, abs_zb, rel_zb = fv._compare_outputs(
        zb_out, ref_moe(zero_blk_in), op_family="moe_grouped_gemm", atol=1e-5, rtol=1e-5
    )
    assert ok_zb is True and abs_zb == 0.0 and rel_zb == 0.0

    # CUDA Graph cold_l2_graph capture + full-buffer NaN poison + replay across routing changes.
    timer = fv._make_call_timer(
        fake_torch,
        "cuda",
        mode=fv.TIMING_MODE_COLD_L2_GRAPH,
        graph_reps=1,
        mutable=False,
        fail_closed_graph=True,
        check_empty_graph=True,
    )
    swapped_in = make_inputs(
        num_inputs=6, sorted_ids=[1, 3, 99, 99], n_post=2, a_scale_val=2.0
    )
    for replay_in in (partial_in, swapped_in, zero_blk_in):
        _ms, g_out = timer(ep_fn, replay_in)
        assert all(math.isfinite(v) for v in g_out._vals)
        ok_g, _, _ = fv._compare_outputs(
            g_out,
            ref_moe(replay_in),
            op_family="moe_grouped_gemm",
            atol=1e-5,
            rtol=1e-5,
        )
        assert ok_g is True

    # 2. EP masked 8-tensor FP8 (via definition constants) also pre-zeros remote slots cleanly.
    ep8_fn = fv._load_device_aot_callable(
        device_binary_path=cubin_p,
        launch_table_path=lt8_p,
        op_family="moe_grouped_gemm",
        max_workspace_bytes=64 * 1024 * 1024,
        torch_mod=fake_torch,
        backend=h["backend_cls"](),
        definition={
            "constants": {"ep_routing": "masked"},
            "constAxes": {"out_features": 3},
            "outputs": {
                "c": {"shape": ["num_tokens", "out_features"], "dtype": "float32"}
            },
        },
    )
    fp8_in = make_inputs(num_inputs=8, sorted_ids=[0, 99, 99, 99], n_post=1)
    fp8_out = ep8_fn(*fp8_in)
    assert fp8_out.zero_calls == 1
    assert all(math.isfinite(v) for v in fp8_out._vals)
    ok_fp8, _, _ = fv._compare_outputs(
        fp8_out, ref_moe(fp8_in), op_family="moe_grouped_gemm", atol=1e-5, rtol=1e-5
    )
    assert ok_fp8 is True

    # 3. Non-EP moe_grouped_gemm MUST NOT pre-zero, preserving strict NaN poison rejection.
    nonep_cu = {
        "outputs": [
            {"name": "c", "shape": ["num_tokens", "out_features"], "dtype": "float32"}
        ],
        "constAxes": {"out_features": 3, "ep_size": 1},
        "scalars": [
            {"name": "ep_routing", "kind": "enum", "value": "unmasked"},
            {"name": "moe_ep_size", "kind": "i32", "value": 1},
        ],
    }
    nonep_fn = fv._load_device_aot_callable(
        device_binary_path=cubin_p,
        launch_table_path=lt6_p,
        op_family="moe_grouped_gemm",
        max_workspace_bytes=64 * 1024 * 1024,
        torch_mod=fake_torch,
        backend=h["backend_cls"](),
        definition={"constants": {"ep_routing": "unmasked"}},
        capture_unit=nonep_cu,
    )
    nonep_out = nonep_fn(*partial_in)
    assert nonep_out.zero_calls == 0
    assert any(math.isnan(v) for v in nonep_out._vals)
    ok_nonep, abs_nonep, rel_nonep = fv._compare_outputs(
        nonep_out,
        ref_moe(partial_in),
        op_family="moe_grouped_gemm",
        atol=1e-5,
        rtol=1e-5,
    )
    assert ok_nonep is False
    assert not (math.isfinite(abs_nonep) and math.isfinite(rel_nonep))

    nonep_timer = fv._make_call_timer(
        fake_torch,
        "cuda",
        mode=fv.TIMING_MODE_COLD_L2_GRAPH,
        graph_reps=1,
        mutable=False,
        fail_closed_graph=True,
        check_empty_graph=True,
    )
    with pytest.raises(RuntimeError, match="EMPTY_OR_DEGENERATE_GRAPH"):
        nonep_timer(nonep_fn, zero_blk_in)

    # 3b. Conflicting constAxes between definition and capture_unit fails loudly, and an
    # untrusted definition cannot flip EP pre-zero on a trusted non-EP capture_unit.
    with pytest.raises(ValueError, match="conflicting const axis 'out_features'"):
        fv._load_device_aot_callable(
            device_binary_path=cubin_p,
            launch_table_path=lt6_p,
            op_family="moe_grouped_gemm",
            max_workspace_bytes=64 * 1024 * 1024,
            torch_mod=fake_torch,
            backend=h["backend_cls"](),
            definition={"constAxes": {"out_features": 99}},
            capture_unit=nonep_cu,
        )

    forged_def_fn = fv._load_device_aot_callable(
        device_binary_path=cubin_p,
        launch_table_path=lt6_p,
        op_family="moe_grouped_gemm",
        max_workspace_bytes=64 * 1024 * 1024,
        torch_mod=fake_torch,
        backend=h["backend_cls"](),
        definition={"constants": {"ep_routing": "masked"}},
        capture_unit=nonep_cu,
    )
    forged_def_out = forged_def_fn(*partial_in)
    assert forged_def_out.zero_calls == 0
    assert any(math.isnan(v) for v in forged_def_out._vals)

    # 4. Child RPC loader forwards capture_unit from init_spec into _load_device_aot_callable.
    captured_loader_kwargs: dict[str, Any] = {}

    def _spy_load_aot(**kwargs: Any) -> Any:
        captured_loader_kwargs.update(kwargs)
        return lambda *_args: None

    monkeypatch.setattr(fv, "resolve_verifier_device", lambda _t: "cpu")
    monkeypatch.setattr(fv, "install_child_seccomp_filter", lambda **_kw: True)
    monkeypatch.setattr(fv, "_load_device_aot_callable", _spy_load_aot)

    cmd_r, cmd_w = os.pipe()
    ack_r, ack_w = os.pipe()
    try:
        for msg in (
            {
                "req_id": "init",
                "artifact_format": fv.ARTIFACT_FORMAT_DEVICE_AOT,
                "library_path": str(tmp_path / "cand.py"),
                "entrypoint": "run",
                "device_binary_path": str(cubin_p),
                "launch_table_path": str(lt6_p),
                "op_family": "moe_grouped_gemm",
                "definition": {},
                "capture_unit": ep_cu,
            },
            {"op": "quit", "req_id": "q"},
        ):
            os.write(cmd_w, (json.dumps(msg) + "\n").encode("utf-8"))
        os.close(cmd_w)
        cmd_w = -1

        fake_mod = types.ModuleType("torch")
        fake_mod.cuda = types.SimpleNamespace(is_available=lambda: False)  # type: ignore[attr-defined]
        monkeypatch.setitem(sys.modules, "torch", fake_mod)
        rc = fv._run_candidate_child_fd(cmd_r, ack_w)
        assert rc == 0
        assert captured_loader_kwargs.get("capture_unit") == ep_cu
    finally:
        for fd in (cmd_w, ack_r):
            if fd >= 0:
                with contextlib.suppress(OSError):
                    os.close(fd)


def test_device_aot_plugin_launch_contract_verifier_trust_boundary_and_rpc(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Parent resolves plugin launch contract once and forwards via RPC; child enforces trust boundary."""
    import contextlib
    import math
    import os
    import types

    from gpustack_engine_sentinel import forge_verifier as fv
    from gpustack_engine_sentinel.launch_contract import (
        DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION,
        LaunchContractError,
    )

    h = _make_sim_moe_ep_harness(tmp_path)
    fake_torch = h["torch"]
    make_inputs = h["make_inputs"]
    ref_moe = h["ref_moe"]
    cubin_p = h["cubin_p"]
    lt6_p = h["lt6_p"]
    partial_in = make_inputs(num_inputs=6, sorted_ids=[0, 2, 99, 99], n_post=2)

    # 1. Explicit launch_contract enables pre-zeroing even for a non-MoE op_family and
    #    passes eager + CUDA Graph NaN-poisoned replay checks.
    contract_dict = {
        "schemaVersion": DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION,
        "prezeroOutputIndices": [0],
        "outputShapeSpecs": [["num_tokens", "out_features"]],
        "reason": "plugin_declared_prezero",
    }
    non_moe_fn = fv._load_device_aot_callable(
        device_binary_path=cubin_p,
        launch_table_path=lt6_p,
        op_family="fp8_block_scaled_gemm",
        max_workspace_bytes=64 * 1024 * 1024,
        torch_mod=fake_torch,
        backend=h["backend_cls"](),
        definition={"constAxes": {"out_features": 3}},
        launch_contract=contract_dict,
    )
    out = non_moe_fn(*partial_in)
    assert out.shape == (4, 3)
    assert out.zero_calls == 1
    assert all(math.isfinite(v) for v in out._vals)
    ok, abs_err, rel_err = fv._compare_outputs(
        out,
        ref_moe(partial_in),
        op_family="fp8_block_scaled_gemm",
        atol=1e-5,
        rtol=1e-5,
    )
    assert ok is True and abs_err == 0.0 and rel_err == 0.0

    # 2. Untrusted definition CANNOT enable pre-zeroing or override shape specs when
    #    launch_contract explicitly specifies empty prezeroOutputIndices.
    strict_contract = {
        "schemaVersion": DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION,
        "prezeroOutputIndices": [],
        "outputShapeSpecs": [["num_tokens", "out_features"]],
    }
    strict_fn = fv._load_device_aot_callable(
        device_binary_path=cubin_p,
        launch_table_path=lt6_p,
        op_family="moe_grouped_gemm",
        max_workspace_bytes=64 * 1024 * 1024,
        torch_mod=fake_torch,
        backend=h["backend_cls"](),
        definition={
            "constants": {"ep_routing": "masked"},
            "outputs": [{"name": "c", "shape": [1, 1], "dtype": "float32"}],
        },
        capture_unit={
            "constAxes": {"out_features": 3},
            "scalars": [{"name": "ep_routing", "value": "masked"}],
        },
        launch_contract=strict_contract,
    )
    strict_out = strict_fn(*partial_in)
    assert strict_out.shape == (4, 3)
    assert strict_out.zero_calls == 0
    assert any(math.isnan(v) for v in strict_out._vals)

    # 3. Malformed launch_contract fails closed in _load_device_aot_callable.
    with pytest.raises(LaunchContractError):
        fv._load_device_aot_callable(
            device_binary_path=cubin_p,
            launch_table_path=lt6_p,
            op_family="moe_grouped_gemm",
            max_workspace_bytes=64 * 1024 * 1024,
            torch_mod=fake_torch,
            backend=h["backend_cls"](),
            launch_contract={"prezeroOutputIndices": [9]},
        )

    # 4. Parent _evaluate_entry_with_isolated_candidate resolves plugin contract and forwards
    #    plain-JSON launch_contract to _run_isolated_candidate_subprocess.
    resolved_calls: list[dict[str, Any]] = []
    forwarded_subproc_kwargs: dict[str, Any] = {}

    def _plugin_resolve(
        cu: dict[str, Any],
        *,
        op_family: str,
        abi_inputs: list[dict[str, Any]],
        abi_outputs: list[dict[str, Any]],
        const_axes: dict[str, int] | None = None,
    ) -> dict[str, Any]:
        resolved_calls.append(
            {
                "cu": cu,
                "op_family": op_family,
                "abi_inputs": abi_inputs,
                "abi_outputs": abi_outputs,
                "const_axes": const_axes,
            }
        )
        return {
            "schemaVersion": DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION,
            "prezeroOutputIndices": [0],
            "outputShapeSpecs": [["num_tokens", "out_features"]],
            "reason": "ep_masked_from_plugin",
        }

    def _stock_ref(*args: Any) -> Any:
        return ref_moe(list(args))

    _stock_ref.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]

    parent_plugin = types.SimpleNamespace(
        build_stock_callable=lambda _cu: _stock_ref,
        generate_inputs=lambda _cu, _axes, **_kw: (
            tuple(make_inputs(num_inputs=6, sorted_ids=[0, 2, 99, 99], n_post=2)),
            {},
        ),
        resolve_launch_contract=_plugin_resolve,
    )

    def _spy_run_subproc(**kwargs: Any) -> tuple[list[list[float]], list[list[float]]]:
        forwarded_subproc_kwargs.update(kwargs)
        # Produce deterministic verified outputs for the fallback verify loop.
        in_path, out_path = kwargs["prepare_post_bench_verify"](0)
        del in_path
        fv._save_tensor_payload(
            fake_torch,
            ref_moe(make_inputs(num_inputs=6, sorted_ids=[0, 2, 99, 99], n_post=2)),
            out_path,
        )
        return [[1.0]], [[0.5]]

    # Add minimal torch helpers needed by _evaluate_entry_with_isolated_candidate.
    fake_torch.cuda.is_available = lambda: False
    fake_torch.save = lambda obj, path: Path(path).write_bytes(b"stub")
    monkeypatch.setitem(sys.modules, "torch", fake_torch)
    monkeypatch.setattr(fv, "resolve_verifier_device", lambda _t: "cpu")
    monkeypatch.setattr(
        fv, "_save_tensor_payload", lambda _t, obj, p: Path(p).write_text("ok")
    )
    monkeypatch.setattr(
        fv,
        "_load_tensor_payload",
        lambda _t, _p, **_kw: ref_moe(
            make_inputs(num_inputs=6, sorted_ids=[0, 2, 99, 99], n_post=2)
        ),
    )
    monkeypatch.setattr(fv, "_run_isolated_candidate_subprocess", _spy_run_subproc)

    ep_cu = {
        "localKernelKey": "vllm/0.8.5/nvidia/sm_90a/moe_grouped_gemm/abc",
        "outputs": [
            {"name": "c", "shape": ["num_tokens", "out_features"], "dtype": "float32"}
        ],
        "constAxes": {"out_features": 3},
        "scalars": [{"name": "ep_routing", "kind": "enum", "value": "masked"}],
    }
    eval_res = fv._evaluate_entry_with_isolated_candidate(
        lib_path=cubin_p,
        entrypoint="run",
        op_family="moe_grouped_gemm",
        definition={},
        workloads=[{"axes": {"num_tokens": 4}}],
        thresholds=fv.VerificationThresholds(
            min_speedup_ratio=1.0, atol=1e-4, rtol=1e-4
        ),
        warmup_iters=1,
        bench_iters=1,
        artifact_format=fv.ARTIFACT_FORMAT_DEVICE_AOT,
        device_binary_path=cubin_p,
        launch_table_path=lt6_p,
        capture_unit=ep_cu,
        engine_plugin=parent_plugin,  # type: ignore[arg-type]
    )
    assert eval_res["status"] == "PASSED"
    assert eval_res["launch_contract"] == {
        "schemaVersion": DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION,
        "prezeroOutputIndices": [0],
        "outputShapeSpecs": [["num_tokens", "out_features"]],
        "reason": "ep_masked_from_plugin",
    }
    assert len(resolved_calls) == 1
    assert resolved_calls[0]["op_family"] == "moe_grouped_gemm"
    assert len(resolved_calls[0]["abi_inputs"]) == 6
    assert resolved_calls[0]["abi_outputs"] == [
        {"name": "c", "role": "tensor", "dtype": "fp32", "alias_of": None}
    ]
    assert resolved_calls[0]["const_axes"] == {"out_features": 3}
    assert forwarded_subproc_kwargs["launch_contract"] == {
        "schemaVersion": DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION,
        "prezeroOutputIndices": [0],
        "outputShapeSpecs": [["num_tokens", "out_features"]],
        "reason": "ep_masked_from_plugin",
    }

    # 4b. Parent fails closed BEFORE spawning child if plugin returns an invalid contract.
    spawned_on_bad = False

    def _fail_if_spawned(**_kwargs: Any) -> Any:
        nonlocal spawned_on_bad
        spawned_on_bad = True
        raise AssertionError("subprocess must not spawn on invalid launch contract")

    monkeypatch.setattr(fv, "_run_isolated_candidate_subprocess", _fail_if_spawned)
    bad_parent_plugin = types.SimpleNamespace(
        build_stock_callable=lambda _cu: _stock_ref,
        generate_inputs=parent_plugin.generate_inputs,
        resolve_launch_contract=lambda *_a, **_kw: {"unknownField": 1},
    )
    with pytest.raises(LaunchContractError):
        fv._evaluate_entry_with_isolated_candidate(
            lib_path=cubin_p,
            entrypoint="run",
            op_family="moe_grouped_gemm",
            definition={},
            workloads=[{"axes": {"num_tokens": 4}}],
            thresholds=fv.VerificationThresholds(),
            warmup_iters=1,
            bench_iters=1,
            artifact_format=fv.ARTIFACT_FORMAT_DEVICE_AOT,
            device_binary_path=cubin_p,
            launch_table_path=lt6_p,
            capture_unit=ep_cu,
            engine_plugin=bad_parent_plugin,  # type: ignore[arg-type]
        )
    assert spawned_on_bad is False

    # 5. Child _run_candidate_child_fd forwards init_spec["launch_contract"] to _load_device_aot_callable
    #    and fails closed on non-mapping launch_contract.
    captured_child_kwargs: dict[str, Any] = {}

    def _spy_child_load(**kwargs: Any) -> Any:
        captured_child_kwargs.update(kwargs)
        return lambda *_args: None

    monkeypatch.setattr(fv, "install_child_seccomp_filter", lambda **_kw: True)
    monkeypatch.setattr(fv, "_load_device_aot_callable", _spy_child_load)

    for raw_lc, expect_rc in (
        (forwarded_subproc_kwargs["launch_contract"], 0),
        ("not-a-mapping", 1),
    ):
        captured_child_kwargs.clear()
        cmd_r, cmd_w = os.pipe()
        ack_r, ack_w = os.pipe()
        try:
            for msg in (
                {
                    "req_id": "init",
                    "artifact_format": fv.ARTIFACT_FORMAT_DEVICE_AOT,
                    "library_path": str(cubin_p),
                    "entrypoint": "run",
                    "device_binary_path": str(cubin_p),
                    "launch_table_path": str(lt6_p),
                    "op_family": "moe_grouped_gemm",
                    "definition": {},
                    "capture_unit": ep_cu,
                    "launch_contract": raw_lc,
                },
                {"op": "quit", "req_id": "q"},
            ):
                os.write(cmd_w, (json.dumps(msg) + "\n").encode("utf-8"))
            os.close(cmd_w)
            cmd_w = -1
            rc = fv._run_candidate_child_fd(cmd_r, ack_w)
            assert rc == expect_rc
            if expect_rc == 0:
                assert captured_child_kwargs.get("launch_contract") == raw_lc
        finally:
            for fd in (cmd_w, ack_r):
                if fd >= 0:
                    with contextlib.suppress(OSError):
                        os.close(fd)


def test_evaluate_reference_fp32_quantized_skip_and_compiler_fallback(
    tmp_path: Path, caplog: pytest.LogCaptureFixture
) -> None:
    from gpustack_engine_sentinel.forge_verifier import (
        _evaluate_reference_fp32,
        _upcast_float_inputs_to_fp32,
    )

    fake_torch_dir = _write_fake_torch_module(tmp_path / "fake_torch_fp32_ref")
    ns_ft: dict[str, Any] = {}
    exec((fake_torch_dir / "torch.py").read_text("utf-8"), ns_ft)
    FT = ns_ft["_FakeTensor"]

    # 1. Quantized inputs mixed with bfloat16 skip FP32 upcast and invoke ref_fn once.
    quant_calls: list[tuple[str, str]] = []

    def _quant_ref(act: Any, weight: Any, scale: Any) -> Any:
        quant_calls.append((act.dtype, weight.dtype))
        return act

    for quant_dtype in (
        "float8_e4m3fn",
        "float8_e4m3fnuz",
        "float8_e5m2",
        "float4_e2m1fn_x2",
        "float8_e8m0fnu",
        "ue8m0",
        "qint8",
    ):
        quant_calls.clear()
        inputs = [
            FT([1.0, 2.0], (2,), dtype="bfloat16"),
            FT([1.0, 2.0], (2,), dtype=quant_dtype),
            FT([0.5], (1,), dtype="float32"),
        ]
        out, exp_dt = _evaluate_reference_fp32(ns_ft, _quant_ref, inputs, None)
        assert exp_dt == "bfloat16"
        assert out.dtype == "bfloat16"
        assert quant_calls == [("bfloat16", quant_dtype)]

    # Nested quantized input container also skips FP32 upcast.
    nested_calls = 0

    def _nested_quant_ref(act: Any, weights: list[Any]) -> Any:
        nonlocal nested_calls
        nested_calls += 1
        return act

    nested_out, nested_dt = _evaluate_reference_fp32(
        ns_ft,
        _nested_quant_ref,
        [
            FT([1.0, 2.0], (2,), dtype="bfloat16"),
            [FT([1.0, 2.0], (2,), dtype="float8_e4m3fn")],
        ],
        None,
    )
    assert nested_dt == "bfloat16"
    assert nested_out.dtype == "bfloat16"
    assert nested_calls == 1

    # Direct upcast helper only upcasts half/bfloat16, never quantized dtypes.
    upcasted = _upcast_float_inputs_to_fp32(
        ns_ft,
        [
            FT([1.0], (1,), dtype="bfloat16"),
            FT([1.0], (1,), dtype="float16"),
            FT([1.0], (1,), dtype="half"),
            FT([1.0], (1,), dtype="float8_e4m3fn"),
            FT([1.0], (1,), dtype="float4_e2m1fn_x2"),
            FT([1.0], (1,), dtype="float8_e8m0fnu"),
        ],
    )
    assert [t.dtype for t in upcasted] == [
        "float32",
        "float32",
        "float32",
        "float8_e4m3fn",
        "float4_e2m1fn_x2",
        "float8_e8m0fnu",
    ]

    # 2. Pure BF16/FP16 op whose ref_fn raises a custom Exception subclass (e.g. Triton
    #    CompilationError) on FP32 inputs cleanly falls back to (orig_out, expected_dtypes).
    class _FakeCompilationError(Exception):
        pass

    seen_fail: list[str] = []

    def _compiler_fail_on_fp32(x: Any) -> Any:
        seen_fail.append(x.dtype)
        if x.dtype == "float32":
            raise _FakeCompilationError("Unsupported lhs dtype")
        return x

    for lowp_dtype in ("bfloat16", "float16"):
        seen_fail.clear()
        caplog.clear()
        with caplog.at_level("DEBUG", logger="gpustack_engine_sentinel.forge_verifier"):
            fb_out, fb_dt = _evaluate_reference_fp32(
                ns_ft,
                _compiler_fail_on_fp32,
                [FT([1.0, 2.0], (2,), dtype=lowp_dtype)],
                None,
            )
        assert fb_dt == lowp_dtype
        assert fb_out.dtype == lowp_dtype
        assert seen_fail == [lowp_dtype, "float32"]
        assert "_FakeCompilationError" in caplog.text

    # BaseException (e.g. KeyboardInterrupt) must propagate instead of being swallowed.
    def _interrupt_on_fp32(x: Any) -> Any:
        if x.dtype == "float32":
            raise KeyboardInterrupt("user interrupt")
        return x

    with pytest.raises(KeyboardInterrupt):
        _evaluate_reference_fp32(
            ns_ft, _interrupt_on_fp32, [FT([1.0, 2.0], (2,), dtype="bfloat16")], None
        )

    # 3. Pure BF16/FP16 op supporting FP32 still runs the FP32 refinement pass.
    seen_ok: list[str] = []

    def _fp32_capable_ref(x: Any) -> Any:
        seen_ok.append(x.dtype)
        return x

    for lowp_dtype in ("bfloat16", "float16"):
        seen_ok.clear()
        fp32_out, exp_dt = _evaluate_reference_fp32(
            ns_ft, _fp32_capable_ref, [FT([1.5, 2.5], (2,), dtype=lowp_dtype)], None
        )
        assert exp_dt == lowp_dtype
        assert fp32_out.dtype == "float32"
        assert seen_ok == [lowp_dtype, "float32"]

    # Already-FP32 inputs skip redundant second invocation.
    fp32_calls = 0

    def _fp32_only_ref(x: Any) -> Any:
        nonlocal fp32_calls
        fp32_calls += 1
        return x

    same_out, same_dt = _evaluate_reference_fp32(
        ns_ft, _fp32_only_ref, [FT([1.5, 2.5], (2,), dtype="float32")], None
    )
    assert same_dt == "float32"
    assert same_out.dtype == "float32"
    assert fp32_calls == 1


def test_quantized_input_parity_and_zero_cpu_copy_across_verifier_paths(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """_compare_outputs, _verify_pair, and graph-gate paths honor quantized inputs with zero CPU copy."""
    import math
    from types import SimpleNamespace

    import gpustack_engine_sentinel.forge_verifier as fv
    from gpustack_engine_sentinel.forge_verifier import VerificationThresholds

    class _NoCpuCopyWeight:
        def __init__(self, shape: tuple[int, ...], dtype: str) -> None:
            self.shape = tuple(shape)
            self.dtype = dtype

        def numel(self) -> int:
            return math.prod(self.shape)

        def clone(self) -> _NoCpuCopyWeight:
            return self

        def detach(self) -> _NoCpuCopyWeight:
            return self

        def cpu(self) -> _NoCpuCopyWeight:
            raise AssertionError("Quantized weight tensor must not be copied to CPU")

    class _SimpleTensor:
        def __init__(
            self, vals: list[float], shape: tuple[int, ...], dtype: str = "bfloat16"
        ) -> None:
            self._vals = list(vals)
            self.shape = tuple(shape)
            self.dtype = dtype

        def numel(self) -> int:
            return len(self._vals)

        def clone(self) -> _SimpleTensor:
            return _SimpleTensor(list(self._vals), self.shape, self.dtype)

        def detach(self) -> _SimpleTensor:
            return self

        def cpu(self) -> _SimpleTensor:
            return self

    # 1. Quantized-input precision tier detection covers FP8, FP4, and scaled INT8 without touching .cpu(),
    #    while keeping unpaired int8/int32/uint8/bfloat16/float16/float32 at strict non-quantized tiers.
    for q_dt, want_tier in (
        ("float8_e4m3fn", "quant_8bit"),
        ("float8_e4m3fnuz", "quant_8bit"),
        ("float4_e2m1fn_x2", "quant_4bit_weight_only"),
    ):
        assert (
            fv.resolve_verifier_precision_tier([_NoCpuCopyWeight((4, 4), q_dt)]).tier_id
            == want_tier
        )
    for non_q_dt in (
        "bfloat16",
        "float16",
        "float32",
        "int8",
        "int32",
        "int64",
        "uint8",
    ):
        assert fv.resolve_verifier_precision_tier(
            [_NoCpuCopyWeight((4, 4), non_q_dt)]
        ).tier_id in ("exact_fp32", "standard_half")

    # Construct deterministic BF16 tensors matching the live H200 W8A8 profile (~4.25% rel_l2).
    n = 256
    raw_ref = [math.sin(0.73 * i + 0.25) + 0.35 * math.cos(1.91 * i) for i in range(n)]
    ref_rms_raw = math.sqrt(sum(v * v for v in raw_ref) / n)
    ref_vals = [v * (0.01296 / ref_rms_raw) for v in raw_ref]
    raw_err = [math.sin(2.41 * i + 0.7) * math.cos(0.53 * i + 0.3) for i in range(n)]
    ref_norm = math.sqrt(sum(v * v for v in ref_vals))
    err_norm = math.sqrt(sum(v * v for v in raw_err))
    w8a8_vals = [
        r + e * (0.0425 * ref_norm / err_norm)
        for r, e in zip(ref_vals, raw_err, strict=True)
    ]
    buggy_vals = [
        r + e * (0.15 * ref_norm / err_norm)
        for r, e in zip(ref_vals, raw_err, strict=True)
    ]

    ref_t = _SimpleTensor(ref_vals, (1, n), dtype="bfloat16")
    cand_w8a8 = _SimpleTensor(w8a8_vals, (1, n), dtype="bfloat16")
    cand_buggy = _SimpleTensor(buggy_vals, (1, n), dtype="bfloat16")
    fp8_weight = _NoCpuCopyWeight((32, 16), "float8_e4m3fn")
    bf16_weight = _NoCpuCopyWeight((32, 16), "bfloat16")

    # 2. _compare_outputs uses inputs without calling .cpu() and rejects non-quantized / buggy cases.
    ok_q, _, _ = fv._compare_outputs(cand_w8a8, ref_t, inputs=[ref_t, fp8_weight])
    assert ok_q is True
    ok_nonq, _, _ = fv._compare_outputs(cand_w8a8, ref_t, inputs=[ref_t, bf16_weight])
    assert ok_nonq is False
    ok_bug, _, _ = fv._compare_outputs(cand_buggy, ref_t, inputs=[ref_t, fp8_weight])
    assert ok_bug is False

    # 3. _verify_graph_gate_outputs passes non-contiguous + replay checks for quantized inputs
    #    without calling .cpu() on FP8 weights, and fails closed on genuinely buggy outputs.
    load_torch = SimpleNamespace(
        _FakeTensor=lambda vals, shape, dtype="bfloat16": _SimpleTensor(
            vals, shape, dtype=dtype
        ),
        bfloat16="bfloat16",
        float32="float32",
    )
    nc_out_path = tmp_path / "nc_out.bin"
    rep_out_path = tmp_path / "rep_out.bin"
    bug_out_path = tmp_path / "bug_out.bin"
    fv._save_tensor_payload(load_torch, cand_w8a8, nc_out_path)
    fv._save_tensor_payload(load_torch, cand_w8a8, rep_out_path)
    fv._save_tensor_payload(load_torch, cand_buggy, bug_out_path)

    init_vals = [-v for v in ref_vals]
    init_in = [_SimpleTensor(init_vals, (1, n), dtype="bfloat16"), fp8_weight]
    active_in = [_SimpleTensor(ref_vals, (1, n), dtype="bfloat16"), fp8_weight]

    gate_ok, _, _, gate_report = fv._verify_graph_gate_outputs(
        torch_mod=load_torch,
        ref_fn=lambda x, _w: x,
        io_dir=tmp_path,
        op_family="moe_fused_block",
        thresholds=VerificationThresholds(atol=1e-2, rtol=1e-2),
        cuda_sync=None,
        graph_gate_spec={"bucket_init_paths": [["init"]]},
        graph_zero_token_out_path=None,
        graph_non_contig_check=(nc_out_path, active_in),
        graph_replay_checks=[
            (rep_out_path, active_in, "bucket=0 buffer=0 round=0", (0, 0))
        ],
        graph_replay_init_refs={(0, 0): init_in},
    )
    assert gate_ok is True
    assert gate_report["passed"] is True
    assert gate_report["non_contiguous_ok"] is True

    bad_gate_ok, _, _, bad_gate_report = fv._verify_graph_gate_outputs(
        torch_mod=load_torch,
        ref_fn=lambda x, _w: x,
        io_dir=tmp_path,
        op_family="moe_fused_block",
        thresholds=VerificationThresholds(atol=1e-2, rtol=1e-2),
        cuda_sync=None,
        graph_gate_spec={"bucket_init_paths": [["init"]]},
        graph_zero_token_out_path=None,
        graph_non_contig_check=(bug_out_path, active_in),
        graph_replay_checks=[],
    )
    assert bad_gate_ok is False
    assert bad_gate_report["non_contiguous_ok"] is False

    # 4. _evaluate_entry_with_isolated_candidate (_verify_pair) detects quantized inputs without
    #    calling .cpu() on FP8 weights and records base_allclose_passed=True.
    fake_torch_mod = SimpleNamespace(
        _FakeTensor=_SimpleTensor,
        bfloat16="bfloat16",
        float32="float32",
        float8_e4m3fn="float8_e4m3fn",
        cuda=SimpleNamespace(is_available=lambda: False),
    )
    lib_path = tmp_path / "cand.py"
    lib_path.write_text("def run(x, w): return x\n", encoding="utf-8")

    monkeypatch.setitem(sys.modules, "torch", fake_torch_mod)
    monkeypatch.setattr(
        fv, "resolve_callable_baseline_source", lambda _fn: ("engine_native", "stub")
    )
    monkeypatch.setattr(
        fv,
        "_save_tensor_payload",
        lambda _t, _obj, dst: Path(dst).write_bytes(b"stub"),
    )
    monkeypatch.setattr(
        fv,
        "_load_tensor_payload",
        lambda _t, _src, **_kw: cand_w8a8,
    )

    def _fake_child_runner(
        **kwargs: Any,
    ) -> tuple[list[list[float]], list[list[float]]]:
        _paths, out_path, _ref_iter = kwargs["prepare_bench_attempt"](0, 0, 0)
        Path(out_path).write_bytes(b"stub")
        kwargs["on_workload_complete"](0)
        return [[1.0]], [[0.5]]

    monkeypatch.setattr(fv, "_run_isolated_candidate_subprocess", _fake_child_runner)

    stub_plugin = SimpleNamespace(
        build_stock_callable=lambda _cu: lambda x, _w: x,
        generate_inputs=lambda *_a, **_kw: [
            _SimpleTensor(ref_vals, (1, n), dtype="bfloat16"),
            fp8_weight,
        ],
    )
    cu = {
        "schemaVersion": "gpustack-forge-capture-unit/v1",
        "opFamily": "moe_fused_block",
        "axes": {"num_tokens": {"kind": "var", "min": 1, "max": 16}},
        "constAxes": {"hidden_size": n},
        "inputs": [
            {"name": "x", "shape": ["num_tokens", "hidden_size"], "dtype": "bfloat16"},
            {"name": "w", "shape": [32, 16], "dtype": "float8_e4m3fn"},
        ],
        "outputs": [
            {"name": "out", "shape": ["num_tokens", "hidden_size"], "dtype": "bfloat16"}
        ],
    }
    eval_res = fv._evaluate_entry_with_isolated_candidate(
        lib_path=lib_path,
        entrypoint="run",
        op_family="moe_fused_block",
        definition={"axes": cu["axes"]},
        workloads=[{"axes": {"num_tokens": 1}}],
        thresholds=VerificationThresholds(atol=1e-2, rtol=1e-2),
        warmup_iters=0,
        bench_iters=1,
        capture_unit=cu,
        engine_plugin=stub_plugin,  # type: ignore[arg-type]
    )
    assert eval_res["correctness"]["base_allclose_passed"] is True
    assert eval_res["correctness"]["allclose_passed"] is True

    # Genuinely buggy candidate (rel_l2=0.15) fails _verify_pair and sets base_allclose_passed=False.
    monkeypatch.setattr(
        fv,
        "_load_tensor_payload",
        lambda _t, _src, **_kw: cand_buggy,
    )
    bad_eval_res = fv._evaluate_entry_with_isolated_candidate(
        lib_path=lib_path,
        entrypoint="run",
        op_family="moe_fused_block",
        definition={"axes": cu["axes"]},
        workloads=[{"axes": {"num_tokens": 1}}],
        thresholds=VerificationThresholds(atol=1e-2, rtol=1e-2),
        warmup_iters=0,
        bench_iters=1,
        capture_unit=cu,
        engine_plugin=stub_plugin,  # type: ignore[arg-type]
    )
    assert bad_eval_res["correctness"]["base_allclose_passed"] is False
    assert bad_eval_res["correctness"]["allclose_passed"] is False


@pytest.mark.parametrize(
    ("name", "evaluation", "want_ok", "want_substr", "forbid_substr"),
    [
        (
            "both_base_and_graph_fail_reports_base_parity_first",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": False,
                    "base_allclose_passed": False,
                    "max_abs_error": 0.12,
                    "max_relative_error": 0.34,
                },
                "graph_gate": {
                    "passed": False,
                    "reason": "Non-contiguous strided view parity failed (max_abs=0.12, max_rel=0.34)",
                },
                "performance": {"speedup_factor": 1.25},
            },
            False,
            "element-wise allclose check failed (max_abs_error=0.12, max_relative_error=0.34)",
            "Non-contiguous",
        ),
        (
            "base_passes_graph_fails_reports_graph_gate_reason",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": False,
                    "base_allclose_passed": True,
                    "max_abs_error": 0.05,
                    "max_relative_error": 0.2,
                },
                "graph_gate": {
                    "passed": False,
                    "reason": "Non-contiguous strided view parity failed (max_abs=0.05, max_rel=0.2)",
                },
                "performance": {"speedup_factor": 1.25},
            },
            False,
            "Non-contiguous strided view parity failed",
            "element-wise allclose",
        ),
        (
            "legacy_payload_without_base_flag_still_reports_graph_gate",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": False,
                    "max_abs_error": 0.05,
                    "max_relative_error": 0.2,
                },
                "graph_gate": {
                    "passed": False,
                    "reason": "stale TMA pointer detected",
                },
                "performance": {"speedup_factor": 1.25},
            },
            False,
            "stale TMA pointer detected",
            None,
        ),
        (
            "invalid_non_bool_base_allclose_passed_fails_closed",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": True,
                    "base_allclose_passed": "yes",
                    "max_abs_error": 0.0,
                    "max_relative_error": 0.0,
                },
                "performance": {"speedup_factor": 1.25},
            },
            False,
            "invalid base_allclose_passed",
            None,
        ),
        (
            "base_and_graph_both_pass_succeeds",
            {
                "status": "PASSED",
                "correctness": {
                    "allclose_passed": True,
                    "base_allclose_passed": True,
                    "max_abs_error": 0.0022,
                    "max_relative_error": 0.0425,
                },
                "graph_gate": {"passed": True, "reason": "ok"},
                "performance": {"speedup_factor": 1.25},
            },
            True,
            "ok",
            None,
        ),
    ],
)
def test_evaluate_candidate_verdict_prioritizes_base_parity_over_graph_gate(
    name: str,
    evaluation: dict[str, Any],
    want_ok: bool,
    want_substr: str,
    forbid_substr: str | None,
) -> None:
    del name
    from gpustack_engine_sentinel.forge_verifier import (
        VerificationThresholds,
        _evaluate_candidate_verdict,
    )

    th = VerificationThresholds(min_speedup_ratio=1.05, atol=1e-2, rtol=1e-2)
    ok, reason = _evaluate_candidate_verdict(evaluation, th)
    assert ok is want_ok
    assert want_substr in reason
    if forbid_substr is not None:
        assert forbid_substr not in reason


def test_verifier_disambiguates_routing_indices_w4a16_nvfp4_and_dual_reference(
    tmp_path: Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Verify role-aware QuantPrecisionTier resolution, itemsize queries, dual-ref, and NaN rejection."""
    from types import SimpleNamespace

    import gpustack_engine_sentinel.forge_verifier as fv
    from gpustack_engine_sentinel.forge_verifier import VerificationThresholds

    class _FakeTensor:
        def __init__(
            self,
            vals: list[float | int],
            shape: tuple[int, ...],
            dtype: str = "bfloat16",
        ) -> None:
            self._vals = list(vals)
            self.shape = tuple(shape)
            self.dtype = dtype

        def numel(self) -> int:
            return len(self._vals)

        def clone(self) -> _FakeTensor:
            return _FakeTensor(list(self._vals), self.shape, self.dtype)

        def detach(self) -> _FakeTensor:
            return self

        def cpu(self) -> _FakeTensor:
            return self

    # 1. _dtype_itemsize_bytes / _tensor_element_size_bytes query DtypeProfile.storage_bytes
    assert fv._dtype_itemsize_bytes("float4_e2m1fn_x2") == 1
    assert fv._dtype_itemsize_bytes("float8_e8m0fnu") == 1
    assert fv._dtype_itemsize_bytes("bfloat16") == 2
    assert fv._dtype_itemsize_bytes("float32") == 4
    assert (
        fv._tensor_element_size_bytes(
            _FakeTensor([0], (1,), "float4_e2m1fn_x2"), "float4_e2m1fn_x2"
        )
        == 1
    )
    assert (
        fv._tensor_element_size_bytes(
            _FakeTensor([0], (1,), "float8_e8m0fnu"), "float8_e8m0fnu"
        )
        == 1
    )

    # 2. int32 routing index stays standard_half (0.04 drift rejected), while int32 W4A16 weight
    #    resolves quant_4bit_weight_only (0.03 drift accepted).
    cu_routing = {
        "inputs": [
            {"name": "x", "dtype": "bfloat16", "role": "activation"},
            {"name": "topk_ids", "dtype": "int32", "role": "routing_index"},
            {"name": "expert_map", "dtype": "uint8", "role": "routing_index"},
        ]
    }
    tier_routing = fv.resolve_verifier_precision_tier(
        [
            _FakeTensor([1.0] * 4, (1, 4), "bfloat16"),
            _FakeTensor([0, 1], (2,), "int32"),
            _FakeTensor([0, 1], (2,), "uint8"),
        ],
        capture_unit=cu_routing,
        output_dtype="bfloat16",
    )
    assert tier_routing.tier_id == "standard_half"
    assert (
        fv._compare_outputs(
            _FakeTensor([1.04, 1.0, 1.0, 1.0], (1, 4), "bfloat16"),
            _FakeTensor([1.0, 1.0, 1.0, 1.0], (1, 4), "bfloat16"),
            precision_tier=tier_routing,
        )[0]
        is False
    )

    cu_w4a16 = {
        "quantFormat": "w4a16_awq_int32",
        "inputs": [
            {"name": "x", "dtype": "float16", "role": "activation"},
            {"name": "qweight", "dtype": "int32", "role": "weight"},
            {"name": "scales", "dtype": "float16", "role": "scale"},
        ],
    }
    tier_w4a16 = fv.resolve_verifier_precision_tier(
        [
            _FakeTensor([1.0] * 4, (1, 4), "float16"),
            _FakeTensor([1, 2], (2,), "int32"),
            _FakeTensor([1.0], (1,), "float16"),
        ],
        capture_unit=cu_w4a16,
        output_dtype="float16",
    )
    assert tier_w4a16.tier_id == "quant_4bit_weight_only"
    assert (
        fv._compare_outputs(
            _FakeTensor([1.03, 1.0, 1.0, 1.0], (1, 4), "float16"),
            _FakeTensor([1.0, 1.0, 1.0, 1.0], (1, 4), "float16"),
            precision_tier=tier_w4a16,
        )[0]
        is True
    )

    # 3. uint8 NVFP4 & MXFP4 weight recognition
    cu_nvfp4 = {
        "schemaVersion": "gpustack-forge-capture/v1",
        "captureId": "cap_nvfp4",
        "kind": "custom_op",
        "localKernelKey": "vllm/0.34/nvidia/sm_100a/custom_op/1111111111111111",
        "targetOp": "torch.ops.vllm.cutlass_scaled_fp4_mm",
        "quantFormat": "nvfp4_w4a4",
        "denseLinearSpec": {"kLocal": 4096},
        "axes": {"num_tokens": {"kind": "var", "min": 1, "max": 16}},
        "constAxes": {"n_local": 1024, "k_local": 4096},
        "inputs": [
            {"name": "x", "dtype": "uint8", "role": "activation"},
            {"name": "weight", "dtype": "uint8", "role": "weight"},
            {"name": "x_scale", "dtype": "float8_e4m3fn", "role": "scale"},
            {"name": "w_scale", "dtype": "float8_e4m3fn", "role": "scale"},
        ],
        "outputs": [{"name": "out", "dtype": "bfloat16"}],
    }
    tier_nvfp4 = fv.resolve_verifier_precision_tier(
        [
            _FakeTensor([0x12] * 4, (4, 1), "uint8"),
            _FakeTensor([0x34] * 4, (4, 1), "uint8"),
            _FakeTensor([1.0], (1,), "float8_e4m3fn"),
            _FakeTensor([1.0], (1,), "float8_e4m3fn"),
        ],
        capture_unit=cu_nvfp4,
        output_dtype="bfloat16",
    )
    assert tier_nvfp4.tier_id == "quant_4bit_nvfp4"
    assert tier_nvfp4.requires_dual_reference is True

    cu_mxfp4 = {
        "quantFormat": "mxfp4_w4a4",
        "inputs": [
            {"name": "x", "dtype": "uint8", "role": "activation"},
            {"name": "weight", "dtype": "uint8", "role": "weight"},
            {"name": "x_scale", "dtype": "float8_e8m0fnu", "role": "scale"},
            {"name": "w_scale", "dtype": "float8_e8m0fnu", "role": "scale"},
        ],
    }
    tier_mxfp4 = fv.resolve_verifier_precision_tier(
        [
            _FakeTensor([0x12] * 4, (4, 1), "uint8"),
            _FakeTensor([0x34] * 4, (4, 1), "uint8"),
            _FakeTensor([127], (1,), "float8_e8m0fnu"),
            _FakeTensor([127], (1,), "float8_e8m0fnu"),
        ],
        capture_unit=cu_mxfp4,
        output_dtype="bfloat16",
    )
    assert tier_mxfp4.tier_id == "quant_4bit_mxfp4"
    assert tier_mxfp4.requires_dual_reference is True

    # 4. 4-bit Dual-Reference in _evaluate_entry_with_isolated_candidate rejects degraded
    #    candidates that sit below the 0.18 static cap.
    fake_torch_mod = SimpleNamespace(
        _FakeTensor=_FakeTensor,
        bfloat16="bfloat16",
        float32="float32",
        uint8="uint8",
        cuda=SimpleNamespace(is_available=lambda: False),
    )
    lib_path = tmp_path / "cand_nvfp4.py"
    lib_path.write_text("def run(*args): return args[0]\n", encoding="utf-8")

    monkeypatch.setitem(sys.modules, "torch", fake_torch_mod)
    monkeypatch.setattr(
        fv, "resolve_callable_baseline_source", lambda _fn: ("engine_native", "stub")
    )
    monkeypatch.setattr(
        fv, "_save_tensor_payload", lambda _t, _obj, dst: Path(dst).write_bytes(b"stub")
    )

    def _fake_child_runner(
        **kwargs: Any,
    ) -> tuple[list[list[float]], list[list[float]]]:
        _paths, out_path, _ref_iter = kwargs["prepare_bench_attempt"](0, 0, 0)
        Path(out_path).write_bytes(b"stub")
        kwargs["on_workload_complete"](0)
        return [[1.0]], [[0.5]]

    monkeypatch.setattr(fv, "_run_isolated_candidate_subprocess", _fake_child_runner)

    # Stock output has e_stock = 0.05 vs fp32 [1.0]*1024; degraded cand has e_cand = 0.15 < 0.18 static cap
    n_out = 1024
    stock_out_t = _FakeTensor(
        [1.05 if i % 2 == 0 else 0.95 for i in range(n_out)], (4, 256), "bfloat16"
    )
    fp32_out_t = _FakeTensor([1.0] * n_out, (4, 256), "float32")
    good_cand_t = _FakeTensor(
        [1.052 if i % 2 == 0 else 0.948 for i in range(n_out)], (4, 256), "bfloat16"
    )
    degraded_cand_t = _FakeTensor(
        [1.15 if i % 2 == 0 else 0.85 for i in range(n_out)], (4, 256), "bfloat16"
    )

    stub_plugin = SimpleNamespace(
        build_stock_callable=lambda _cu: lambda *_a: stock_out_t,
        build_fp32_reference_callable=lambda _cu: lambda *_a: fp32_out_t,
        generate_inputs=lambda *_a, **_kw: [
            _FakeTensor([0x12] * 4, (4, 1), "uint8"),
            _FakeTensor([0x34] * 4, (4, 1), "uint8"),
            _FakeTensor([1.0], (1,), "float8_e4m3fn"),
            _FakeTensor([1.0], (1,), "float8_e4m3fn"),
        ],
    )

    monkeypatch.setattr(fv, "_load_tensor_payload", lambda _t, _s, **_kw: good_cand_t)
    ok_res = fv._evaluate_entry_with_isolated_candidate(
        lib_path=lib_path,
        entrypoint="run",
        op_family="custom_op",
        definition={"axes": cu_nvfp4["axes"]},
        workloads=[{"axes": {"num_tokens": 4}}],
        thresholds=VerificationThresholds(atol=1e-2, rtol=1e-2),
        warmup_iters=0,
        bench_iters=1,
        capture_unit=cu_nvfp4,
        engine_plugin=stub_plugin,  # type: ignore[arg-type]
    )
    assert ok_res["correctness"]["allclose_passed"] is True

    monkeypatch.setattr(
        fv, "_load_tensor_payload", lambda _t, _s, **_kw: degraded_cand_t
    )
    bad_res = fv._evaluate_entry_with_isolated_candidate(
        lib_path=lib_path,
        entrypoint="run",
        op_family="custom_op",
        definition={"axes": cu_nvfp4["axes"]},
        workloads=[{"axes": {"num_tokens": 4}}],
        thresholds=VerificationThresholds(atol=1e-2, rtol=1e-2),
        warmup_iters=0,
        bench_iters=1,
        capture_unit=cu_nvfp4,
        engine_plugin=stub_plugin,  # type: ignore[arg-type]
    )
    assert bad_res["correctness"]["allclose_passed"] is False
    assert any(
        "VERIFIER_DUAL_REF_L2_EXCEEDED" in msg
        for msg in bad_res["correctness"]["dual_reference_errors"]
    )

    # 5. All-NaN reference fails closed (never vacuous pass)
    all_nan_t = _FakeTensor([float("nan")] * 4, (1, 4), "bfloat16")
    assert fv._compare_outputs(all_nan_t, all_nan_t) == (
        False,
        float("inf"),
        float("inf"),
    )


def test_forge_verifier_pre_ref_wakeup_wiring_and_bucket_speedup_diagnostics(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    import runpy
    from types import SimpleNamespace

    from gpustack_engine_sentinel import forge_verifier as fv
    from gpustack_engine_sentinel.forge_verifier import (
        VerificationThresholds,
        _evaluate_candidate_verdict,
        _evaluate_entry_with_isolated_candidate,
    )

    fake_torch_dir = _write_fake_torch_module(tmp_path / "fake_torch_wakeup")
    ns_ft = runpy.run_path(str(fake_torch_dir / "torch.py"))
    fake_torch_mod = SimpleNamespace(**ns_ft)

    # 1. _evaluate_entry_with_isolated_candidate wires pre_ref_wakeup and emits per-bucket medians.
    lib_path = tmp_path / "cand.py"
    lib_path.write_text("def run(x):\n    return x\n", encoding="utf-8")
    monkeypatch.setitem(sys.modules, "torch", fake_torch_mod)
    monkeypatch.setattr(fv, "resolve_verifier_device", lambda _t: "cpu")

    out_t = ns_ft["_FakeTensor"]([1.0, 2.0], (1, 2), "float32")
    ref_fn = lambda x: out_t  # noqa: E731
    ref_fn.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]
    stub_plugin = SimpleNamespace(
        build_stock_callable=lambda _cu: ref_fn,
        generate_inputs=lambda *_a, **_kw: [out_t],
    )
    cu = {
        "schemaVersion": "gpustack-forge-capture/v1",
        "captureId": "cap_act",
        "kind": "custom_op",
        "localKernelKey": "sglang/0.5/nvidia/sm_90/activation_quant/0cfdb3b4c062b67b",
        "targetOp": "torch.ops.sgl_kernel.silu_and_mul",
        "axes": {"num_tokens": {"kind": "var", "min": 1, "max": 256}},
        "inputs": [{"name": "x", "shape": ["num_tokens", 2], "dtype": "float32"}],
        "outputs": [{"name": "y", "shape": ["num_tokens", 2], "dtype": "float32"}],
    }

    wakeup_deadlines: list[float | None] = []
    monkeypatch.setattr(
        fv,
        "run_gpu_clock_wakeup",
        lambda _t, *, device, deadline_monotonic=None, **_kw: (
            wakeup_deadlines.append(deadline_monotonic)
            or {"ran": False, "iterations": 0, "elapsed_ms": 0.0}
        ),
    )

    def _fake_subproc(**kwargs: Any) -> tuple[list[list[float]], list[list[float]]]:
        pre_wakeup = kwargs.get("pre_ref_wakeup")
        assert callable(pre_wakeup)
        pre_wakeup(1234.5)
        return [[0.00812], [0.01312]], [[0.00795], [0.01335]]

    monkeypatch.setattr(fv, "_run_isolated_candidate_subprocess", _fake_subproc)
    monkeypatch.setattr(fv, "_load_tensor_payload", lambda _t, _p, **_kw: out_t)

    eval_res = _evaluate_entry_with_isolated_candidate(
        lib_path=lib_path,
        entrypoint="run",
        op_family="activation_quant",
        definition={"axes": cu["axes"]},
        workloads=[{"axes": {"num_tokens": 1}}, {"axes": {"num_tokens": 128}}],
        thresholds=VerificationThresholds(min_speedup_ratio=1.05),
        warmup_iters=1,
        bench_iters=1,
        capture_unit=cu,
        engine_plugin=stub_plugin,  # type: ignore[arg-type]
    )
    assert wakeup_deadlines == [1234.5]
    assert eval_res["performance"]["bucket_medians"] == [
        {"bucket": "num_tokens=1", "ref_us": 8.12, "cand_us": 7.95},
        {"bucket": "num_tokens=128", "ref_us": 13.12, "cand_us": 13.35},
    ]

    ok, reason = _evaluate_candidate_verdict(
        eval_res, VerificationThresholds(min_speedup_ratio=1.05)
    )
    assert ok is False
    assert "below minSpeedupRatio 1.05" in reason
    assert "num_tokens=1:ref_us=8.120/cand_us=7.950" in reason
    assert "num_tokens=128:ref_us=13.120/cand_us=13.350" in reason
    assert "\n" not in reason and "\r" not in reason

    # 2. Many-bucket failure remains compact and single-line.
    many_buckets = [
        {"bucket": f"num_tokens={2**i}", "ref_us": 10.0 + i, "cand_us": 10.5 + i}
        for i in range(10)
    ]
    ok_many, reason_many = _evaluate_candidate_verdict(
        {
            "status": "PASSED",
            "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
            "performance": {"speedup_factor": 0.99, "bucket_medians": many_buckets},
        },
        VerificationThresholds(min_speedup_ratio=1.05),
    )
    assert ok_many is False
    assert "+2 more" in reason_many
    assert "num_tokens=1:ref_us=10.000/cand_us=10.500" in reason_many
    assert "num_tokens=128:ref_us=17.000/cand_us=17.500" in reason_many
    assert "num_tokens=256" not in reason_many

    # 3. _run_isolated_candidate_subprocess runs pre_ref_wakeup immediately before run_ref_bench_iter.
    monkeypatch.undo()
    existing_pp = os.environ.get("PYTHONPATH", "")
    monkeypatch.setenv(
        "PYTHONPATH",
        os.pathsep.join(
            p for p in [str(fake_torch_dir), str(REPO_PYTHON_ROOT), existing_pp] if p
        ),
    )
    sub_events: list[str] = []
    wl_dir = tmp_path / "ipc"
    wl_dir.mkdir()
    sample_in = wl_dir / "in.bin"
    sample_out = wl_dir / "out.bin"
    fv._save_tensor_payload(fake_torch_mod, [out_t], sample_in)

    def _prep_warm(_wl_idx: int, _w_iter: int) -> tuple[Path, Any]:
        return sample_in, lambda: sub_events.append("ref_warm")

    def _prep_bench(
        _wl_idx: int, _attempt: int, _cap: int
    ) -> tuple[list[Path], Path, Any]:
        return (
            [sample_in],
            sample_out,
            lambda _b: (sub_events.append("ref_bench"), 0.01)[1],
        )

    sub_deadlines: list[float] = []
    ref_s, cand_s = fv._run_isolated_candidate_subprocess(
        lib_path=lib_path,
        entrypoint="run",
        num_workloads=1,
        child_cwd=tmp_path,
        warmup_iters=1,
        bench_iters=1,
        prepare_warmup_step=_prep_warm,
        prepare_bench_attempt=_prep_bench,
        prepare_post_bench_verify=lambda _wl: (sample_in, sample_out),
        pre_ref_wakeup=lambda dl: (
            sub_events.append("pre_ref_wakeup"),
            sub_deadlines.append(dl),
        ),
        timeout_seconds=15.0,
        op_family="rmsnorm",
        out_dtype="float32",
        ordered_input_names=["x"],
    )
    assert len(ref_s) == 1 and len(cand_s) == 1
    assert "pre_ref_wakeup" in sub_events
    assert sub_events.index("pre_ref_wakeup") < sub_events.index("ref_bench")
    assert len(sub_deadlines) == 1 and sub_deadlines[0] > 0.0


def test_evaluate_candidate_verdict_per_bucket_gate_c_non_regression() -> None:
    from gpustack_engine_sentinel.forge_verifier import (
        VerificationThresholds,
        _evaluate_candidate_verdict,
    )

    th = VerificationThresholds(min_speedup_ratio=1.05, atol=1e-2, rtol=1e-2)

    def _make_eval(
        speedup_factor: float, buckets: list[dict[str, Any]]
    ) -> dict[str, Any]:
        return {
            "status": "PASSED",
            "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
            "performance": {
                "speedup_factor": speedup_factor,
                "bucket_medians": buckets,
            },
        }

    # 1. Multi-bucket bundle: t=1 is 1.43x, t=4 is 0.90x (aggregate 1.165x >= 1.05x) -> REJECTED with EVAL_BUCKET_REGRESSION.
    ok_reg, reason_reg = _evaluate_candidate_verdict(
        _make_eval(
            1.165,
            [
                {"bucket": "num_tokens=1", "ref_us": 143.0, "cand_us": 100.0},
                {"bucket": "num_tokens=4", "ref_us": 90.0, "cand_us": 100.0},
            ],
        ),
        th,
    )
    assert ok_reg is False
    assert "EVAL_BUCKET_REGRESSION" in reason_reg
    assert "num_tokens=4" in reason_reg

    # 2. Jitter CI boundary: 0.991x with ci_high=1.007, delta_floor=0.015 -> PASSES.
    ok_ci_pass, reason_ci_pass = _evaluate_candidate_verdict(
        _make_eval(
            1.15,
            [
                {
                    "bucket": "num_tokens=1",
                    "ref_us": 135.0,
                    "cand_us": 100.0,
                    "speedup_ci_high": 1.38,
                    "delta_floor": 0.015,
                },
                {
                    "bucket": "num_tokens=4",
                    "ref_us": 99.1,
                    "cand_us": 100.0,
                    "speedup_ci_high": 1.007,
                    "delta_floor": 0.015,
                },
            ],
        ),
        th,
    )
    assert ok_ci_pass is True, reason_ci_pass

    # 3. Jitter CI boundary: 0.991x with ci_high=0.996 < 1.00, delta_floor=0.015 -> FAILS with EVAL_BUCKET_REGRESSION.
    ok_ci_fail, reason_ci_fail = _evaluate_candidate_verdict(
        _make_eval(
            1.15,
            [
                {
                    "bucket": "num_tokens=1",
                    "ref_us": 135.0,
                    "cand_us": 100.0,
                    "speedup_ci_high": 1.38,
                    "delta_floor": 0.015,
                },
                {
                    "bucket": "num_tokens=4",
                    "ref_us": 99.1,
                    "cand_us": 100.0,
                    "speedup_ci_high": 0.996,
                    "delta_floor": 0.015,
                },
            ],
        ),
        th,
    )
    assert ok_ci_fail is False
    assert "EVAL_BUCKET_REGRESSION" in reason_ci_fail
    assert "num_tokens=4" in reason_ci_fail

    # 4. Wide CI with delta_floor=0.05 still caps point-median floor at 1.5% (0.985x): 0.980x FAILS.
    ok_cap_fail, reason_cap_fail = _evaluate_candidate_verdict(
        _make_eval(
            1.15,
            [
                {"bucket": "num_tokens=1", "ref_us": 135.0, "cand_us": 100.0},
                {
                    "bucket": "num_tokens=4",
                    "ref_us": 98.0,
                    "cand_us": 100.0,
                    "speedup_ci_high": 1.012,
                    "delta_floor": 0.05,
                },
            ],
        ),
        th,
    )
    assert ok_cap_fail is False
    assert "EVAL_BUCKET_REGRESSION" in reason_cap_fail

    # 5. Without speedup_ci_high: delta_floor=0.02 caps at 1/(1+0.015)=0.9852x (0.9901x PASSES; 0.980x FAILS; absent delta_floor requires >= 1.00).
    ok_no_ci_pass, reason_no_ci_pass = _evaluate_candidate_verdict(
        _make_eval(
            1.15,
            [
                {"bucket": "num_tokens=1", "ref_us": 135.0, "cand_us": 100.0},
                {
                    "bucket": "num_tokens=4",
                    "ref_us": 99.01,
                    "cand_us": 100.0,
                    "delta_floor": 0.02,
                },
            ],
        ),
        th,
    )
    assert ok_no_ci_pass is True, reason_no_ci_pass

    ok_no_ci_cap_fail, reason_no_ci_cap_fail = _evaluate_candidate_verdict(
        _make_eval(
            1.15,
            [
                {"bucket": "num_tokens=1", "ref_us": 135.0, "cand_us": 100.0},
                {
                    "bucket": "num_tokens=4",
                    "ref_us": 98.0,
                    "cand_us": 100.0,
                    "delta_floor": 0.05,
                },
            ],
        ),
        th,
    )
    assert ok_no_ci_cap_fail is False
    assert "EVAL_BUCKET_REGRESSION" in reason_no_ci_cap_fail

    ok_no_floor_fail, reason_no_floor_fail = _evaluate_candidate_verdict(
        _make_eval(
            1.15,
            [
                {"bucket": "num_tokens=1", "ref_us": 135.0, "cand_us": 100.0},
                {"bucket": "num_tokens=4", "ref_us": 99.5, "cand_us": 100.0},
            ],
        ),
        th,
    )
    assert ok_no_floor_fail is False
    assert "EVAL_BUCKET_REGRESSION" in reason_no_floor_fail

    # 6. Uncovered passthrough bucket does not fail Gate C.
    ok_uncovered, reason_uncovered = _evaluate_candidate_verdict(
        _make_eval(
            1.20,
            [
                {"bucket": "num_tokens=1", "ref_us": 143.0, "cand_us": 100.0},
                {
                    "bucket": "num_tokens=16",
                    "ref_us": 90.0,
                    "cand_us": 100.0,
                    "uncovered_passthrough": True,
                },
            ],
        ),
        th,
    )
    assert ok_uncovered is True, reason_uncovered

    # 7. Malformed, non-finite, boolean, or asymmetric ref_us/cand_us MUST fail closed.
    malformed_cases: list[dict[str, Any]] = [
        {"bucket": "num_tokens=4", "ref_us": 100.0, "cand_us": float("nan")},
        {"bucket": "num_tokens=4", "ref_us": float("inf"), "cand_us": 100.0},
        {"bucket": "num_tokens=4", "ref_us": 100.0, "cand_us": "not_a_number"},
        {"bucket": "num_tokens=4", "ref_us": True, "cand_us": 100.0},
        {"bucket": "num_tokens=4", "ref_us": 100.0},
    ]
    for bad_bucket in malformed_cases:
        ok_bad, reason_bad = _evaluate_candidate_verdict(
            _make_eval(
                1.20,
                [
                    {"bucket": "num_tokens=1", "ref_us": 143.0, "cand_us": 100.0},
                    bad_bucket,
                ],
            ),
            th,
        )
        assert ok_bad is False, f"expected fail-closed for {bad_bucket!r}"
        assert "EVAL_BUCKET_REGRESSION" in reason_bad


def test_build_performance_payload_multi_sample_gate_c_end_to_end() -> None:
    from gpustack_engine_sentinel.forge_verifier import (
        BASELINE_SOURCE_ENGINE_NATIVE,
        VerificationThresholds,
        _build_performance_payload,
        _evaluate_candidate_verdict,
    )

    th = VerificationThresholds(min_speedup_ratio=1.05, atol=1e-2, rtol=1e-2)
    workloads = [{"axes": {"num_tokens": 1}}, {"axes": {"num_tokens": 4}}]

    # 1. Multi-sample neutral ~0.992x within within-run clock jitter passes Gate C end-to-end.
    ref_neutral = [
        [0.140, 0.141, 0.139, 0.142, 0.138, 0.140, 0.141, 0.139],
        [0.100, 0.101, 0.099, 0.102, 0.098, 0.100, 0.101, 0.099],
    ]
    cand_neutral = [
        [0.100, 0.100, 0.100, 0.100, 0.100, 0.100, 0.100, 0.100],
        [0.1008, 0.1012, 0.1005, 0.1015, 0.0998, 0.1008, 0.1010, 0.1006],
    ]
    perf_neutral = _build_performance_payload(
        ref_samples_by_wl=ref_neutral,
        cand_samples_by_wl=cand_neutral,
        effective_workloads=workloads,
        baseline_source=BASELINE_SOURCE_ENGINE_NATIVE,
        baseline_detail="",
        telemetry_out={},
        timing_mode="cuda_events",
        device="cpu",
    )
    b_t4 = perf_neutral["bucket_medians"][1]
    assert "speedup_ci_high" in b_t4
    assert "delta_floor" in b_t4
    assert "speedup_median" in b_t4
    assert b_t4["speedup_median"] == pytest.approx(0.100 / 0.1008, rel=1e-6)
    assert b_t4["speedup_ci_high"] >= 1.0
    assert 0.0 < b_t4["delta_floor"] <= 0.015

    ok_pass, reason_pass = _evaluate_candidate_verdict(
        {
            "status": "PASSED",
            "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
            "performance": perf_neutral,
        },
        th,
    )
    assert ok_pass is True, reason_pass

    # 2. Multi-sample genuine 0.90x regression at t=4 (masked by 1.43x at t=1) fails with EVAL_BUCKET_REGRESSION.
    ref_reg = [
        [0.143, 0.144, 0.142, 0.143, 0.143, 0.144, 0.142, 0.143],
        [0.090, 0.091, 0.089, 0.090, 0.090, 0.091, 0.089, 0.090],
    ]
    cand_reg = [
        [0.100, 0.100, 0.100, 0.100, 0.100, 0.100, 0.100, 0.100],
        [0.100, 0.101, 0.099, 0.100, 0.100, 0.101, 0.099, 0.100],
    ]
    perf_reg = _build_performance_payload(
        ref_samples_by_wl=ref_reg,
        cand_samples_by_wl=cand_reg,
        effective_workloads=workloads,
        baseline_source=BASELINE_SOURCE_ENGINE_NATIVE,
        baseline_detail="",
        telemetry_out={},
        timing_mode="cuda_events",
        device="cpu",
    )
    assert perf_reg["speedup_factor"] >= 1.05
    assert perf_reg["bucket_medians"][1]["speedup_ci_high"] < 1.0
    ok_fail, reason_fail = _evaluate_candidate_verdict(
        {
            "status": "PASSED",
            "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
            "performance": perf_reg,
        },
        th,
    )
    assert ok_fail is False
    assert "EVAL_BUCKET_REGRESSION" in reason_fail
    assert "num_tokens=4" in reason_fail

    # 3. Single-sample payload preserves exact minimal schema (no extra keys).
    perf_single = _build_performance_payload(
        ref_samples_by_wl=[[0.00812]],
        cand_samples_by_wl=[[0.00795]],
        effective_workloads=[{"axes": {"num_tokens": 1}}],
        baseline_source=BASELINE_SOURCE_ENGINE_NATIVE,
        baseline_detail="",
        telemetry_out={},
        timing_mode="cuda_events",
        device="cpu",
    )
    assert perf_single["bucket_medians"] == [
        {"bucket": "num_tokens=1", "ref_us": 8.12, "cand_us": 7.95}
    ]


def test_forge_verifier_enforces_max_kernels_per_generation(tmp_path: Path) -> None:
    """verify_forge_output fails closed when manifest entries exceed maxKernelsPerGeneration
    or when maxKernelsPerGeneration has an invalid type/range."""
    key_a = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="rmsnorm",
        const_axes={"hidden_size": 4096},
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )
    key_b = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="rmsnorm",
        const_axes={"hidden_size": 8192},
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )

    def _stage_two_entry_case(
        case_dir: Path, max_kernels: Any, *, omit_field: bool = False
    ) -> tuple[Path, Path, Path]:
        in_dir, out_dir, report_path, _ = _build_forge_dirs(case_dir)
        lib_file = out_dir / "kernels" / "rmsnorm_v1" / "kernel.py"
        sol_file = out_dir / "solutions" / "rmsnorm_v1.json"
        trace_file = out_dir / "traces" / "rmsnorm_v1.json"

        # Add a second definition & capture unit for key_b.
        (in_dir / "definitions" / "rmsnorm_8192.json").write_text(
            json.dumps(
                {
                    "name": "rmsnorm_8192",
                    "op_type": "rmsnorm",
                    "local_kernel_key": key_b,
                    "axes": {
                        "hidden_size": {"type": "const", "value": 8192},
                        "num_tokens": {"type": "var"},
                    },
                    "inputs": {
                        "x": {
                            "shape": ["num_tokens", "hidden_size"],
                            "dtype": "bfloat16",
                        },
                        "weight": {"shape": ["hidden_size"], "dtype": "bfloat16"},
                    },
                    "outputs": {
                        "out": {
                            "shape": ["num_tokens", "hidden_size"],
                            "dtype": "bfloat16",
                        }
                    },
                    "reference": (
                        "def run(x, weight, eps=1e-6):\n"
                        "    return x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + eps) * weight"
                    ),
                }
            ),
            encoding="utf-8",
        )
        _write_capture_unit_for_key(
            in_dir,
            key=key_b,
            capture_id="cap_rmsnorm_1",
            axes={
                "hidden_size": {"type": "const", "value": 8192},
                "num_tokens": {"type": "var"},
            },
        )
        (in_dir / "workloads" / "rmsnorm_8192.jsonl").write_text(
            json.dumps(
                {
                    "uuid": "wl-2",
                    "definition": "rmsnorm_8192",
                    "axes": {"num_tokens": 2},
                }
            )
            + "\n",
            encoding="utf-8",
        )
        sol_file_2 = out_dir / "solutions" / "rmsnorm_v2.json"
        sol_file_2.write_text(json.dumps({"name": "rmsnorm_v2"}), encoding="utf-8")
        trace_file_2 = out_dir / "traces" / "rmsnorm_v2.json"
        trace_file_2.write_text(
            json.dumps(
                {
                    "definition": "rmsnorm_8192",
                    "solution": "rmsnorm_v2",
                    "evaluation": {
                        "status": "PASSED",
                        "correctness": {
                            "max_abs_error": 0.0,
                            "max_relative_error": 0.0,
                        },
                        "performance": {
                            "speedup_factor": 1.25,
                            "latency_ms": 0.4,
                            "reference_latency_ms": 0.5,
                        },
                    },
                }
            ),
            encoding="utf-8",
        )

        req_payload: dict[str, Any] = {
            "engine": "vLLM",
            "engineVersion": "0.8.5",
            "manufacturer": "nvidia",
            "architecture": "sm_90a",
            "minSpeedupRatio": 1.05,
            "atol": 1e-2,
            "rtol": 1e-2,
            "targetKernelKeys": [key_a, key_b],
        }
        if not omit_field:
            req_payload["maxKernelsPerGeneration"] = max_kernels
        (in_dir / "forge-request.json").write_text(
            json.dumps(req_payload), encoding="utf-8"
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
                    "localKernelKey": key_a,
                    "definition": "rmsnorm_4096",
                    "solutionPath": "solutions/rmsnorm_v1.json",
                    "libraryPath": "kernels/rmsnorm_v1/kernel.py",
                    "entrypoint": "run",
                    "tracePath": "traces/rmsnorm_v1.json",
                    "librarySha256": _sha256(lib_file),
                    "solutionSha256": _sha256(sol_file),
                    "traceSha256": _sha256(trace_file),
                },
                {
                    "localKernelKey": key_b,
                    "definition": "rmsnorm_8192",
                    "solutionPath": "solutions/rmsnorm_v2.json",
                    "libraryPath": "kernels/rmsnorm_v1/kernel.py",
                    "entrypoint": "run",
                    "tracePath": "traces/rmsnorm_v2.json",
                    "librarySha256": _sha256(lib_file),
                    "solutionSha256": _sha256(sol_file_2),
                    "traceSha256": _sha256(trace_file_2),
                },
            ],
        }
        (out_dir / "dispatch-manifest.json").write_text(
            json.dumps(manifest, indent=2), encoding="utf-8"
        )
        return in_dir, out_dir, report_path

    def _passing_exec(
        entry: dict[str, Any],
        definition: dict[str, Any],
        workloads: list[dict[str, Any]],
        solution: dict[str, Any],
        out_root: Path,
    ) -> dict[str, Any]:
        del entry, definition, workloads, solution, out_root
        return {
            "status": "PASSED",
            "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
            "performance": {
                "speedup_factor": 1.25,
                "latency_ms": 0.4,
                "reference_latency_ms": 0.5,
            },
        }

    # 1. Fail closed when len(entries) > maxKernelsPerGeneration (before per-entry execution).
    in_dir, out_dir, report_path = _stage_two_entry_case(tmp_path / "exceeds", 1)
    exec_calls = 0

    def _counting_exec(*args: Any, **kwargs: Any) -> dict[str, Any]:
        nonlocal exec_calls
        exec_calls += 1
        return _passing_exec(*args, **kwargs)

    res_exceeds = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=report_path,
        executor=_counting_exec,
    )
    assert res_exceeds.overall_status == "FAILED"
    assert res_exceeds.passed_count == 0
    assert exec_calls == 0
    assert "exceeding forge request maxKernelsPerGeneration 1" in (
        res_exceeds.error or ""
    )

    # 2. Passes when len(entries) == maxKernelsPerGeneration.
    in_dir, out_dir, report_path = _stage_two_entry_case(tmp_path / "equal", 2)
    res_equal = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=report_path,
        executor=_passing_exec,
    )
    assert res_equal.overall_status == "PASSED"
    assert res_equal.passed_count == 2

    # 3. Passes when maxKernelsPerGeneration is 0 or omitted.
    for label, omit in (("zero", False), ("omitted", True)):
        in_dir, out_dir, report_path = _stage_two_entry_case(
            tmp_path / label, 0, omit_field=omit
        )
        res_ok = verify_forge_output(
            input_dir=in_dir,
            output_dir=out_dir,
            report_path=report_path,
            executor=_passing_exec,
        )
        assert res_ok.overall_status == "PASSED", label
        assert res_ok.passed_count == 2

    # 4. Fails closed on invalid values (-1, 17, True, "2", 1.5).
    for idx, bad_val in enumerate((-1, 17, True, "2", 1.5)):
        in_dir, out_dir, report_path = _stage_two_entry_case(
            tmp_path / f"invalid_{idx}", bad_val
        )
        exec_calls = 0
        res_bad = verify_forge_output(
            input_dir=in_dir,
            output_dir=out_dir,
            report_path=report_path,
            executor=_counting_exec,
        )
        assert res_bad.overall_status == "FAILED", f"bad_val={bad_val!r}"
        assert exec_calls == 0
        assert "maxKernelsPerGeneration" in (res_bad.error or "")


def test_covered_token_ranges_parsing_filtering_and_call_count_weighting(
    tmp_path: Path,
) -> None:
    """Verify coveredTokenRanges scoping and call_count-weighted speedup match eval_runner."""
    from gpustack_engine_sentinel.forge_verifier import (
        _build_performance_payload,
        _check_per_bucket_non_regression,
        _extract_entry_covered_token_ranges,
        _filter_workloads_for_covered_token_ranges,
    )

    # 1. Parsing & validation
    assert _extract_entry_covered_token_ranges({}) is None
    assert _extract_entry_covered_token_ranges({"maxApplicableTokens": 8}) == [(1, 8)]
    assert _extract_entry_covered_token_ranges(
        {
            "coveredTokenRanges": [
                {"minInclusive": 1, "maxInclusive": 8},
                {"minInclusive": 16, "maxInclusive": 32},
            ],
            "maxApplicableTokens": 32,
        }
    ) == [(1, 8), (16, 32)]
    assert _extract_entry_covered_token_ranges(
        {"coveredTokenRanges": [{"minInclusive": 1, "maxInclusive": None}]}
    ) == [(1, None)]

    for bad_entry, err_sub in (
        ({"coveredTokenRanges": []}, "non-empty list"),
        (
            {"coveredTokenRanges": [{"minInclusive": 0, "maxInclusive": 4}]},
            "minInclusive",
        ),
        (
            {"coveredTokenRanges": [{"minInclusive": 8, "maxInclusive": 4}]},
            "maxInclusive",
        ),
        (
            {
                "coveredTokenRanges": [
                    {"minInclusive": 1, "maxInclusive": 8},
                    {"minInclusive": 8, "maxInclusive": 16},
                ]
            },
            "overlaps",
        ),
        (
            {
                "coveredTokenRanges": [{"minInclusive": 1, "maxInclusive": 8}],
                "maxApplicableTokens": 16,
            },
            "must match bounded coveredTokenRanges upper bound",
        ),
        (
            {
                "coveredTokenRanges": [{"minInclusive": 1, "maxInclusive": None}],
                "maxApplicableTokens": 8,
            },
            "must match bounded coveredTokenRanges upper bound",
        ),
        ({"maxApplicableTokens": 0}, "maxApplicableTokens"),
        ({"maxApplicableTokens": True}, "maxApplicableTokens"),
    ):
        with pytest.raises(ValueError, match=err_sub):
            _extract_entry_covered_token_ranges(bad_entry)

    # 2. Filtering workloads to coveredTokenRanges
    workloads = [
        {"axes": {"num_tokens": 1}, "call_count": 320},
        {"axes": {"num_tokens": 4}},
        {"axes": {"num_tokens": 8}},
        {"axes": {"num_tokens": 16}},
        {"axes": {"num_tokens": 64}},
    ]
    scoped = _filter_workloads_for_covered_token_ranges(workloads, [(1, 8)])
    assert [w["axes"]["num_tokens"] for w in scoped] == [1, 4, 8]

    with pytest.raises(RuntimeError, match="TOKEN_RANGE_NO_BUCKET"):
        _filter_workloads_for_covered_token_ranges(workloads, [(128, 256)])

    # 3. Contract v1 weighting: sparse call_count [320, None, None] MUST NOT zero out synthetic
    # buckets (uniform fallback), whereas complete weights [320, 100, 50] compute min(S_step, S_grid).
    perf_sparse = _build_performance_payload(
        ref_samples_by_wl=[
            [0.040256, 0.040256, 0.040256],
            [0.060, 0.060, 0.060],
            [0.090, 0.090, 0.090],
        ],
        cand_samples_by_wl=[
            [0.029248, 0.029248, 0.029248],
            [0.0594, 0.0594, 0.0594],
            [0.0891, 0.0891, 0.0891],
        ],
        effective_workloads=scoped,
        baseline_source="engine_native",
        baseline_detail="sglang",
        telemetry_out={},
        timing_mode="cuda_events",
        device="cuda",
    )
    assert perf_sparse["weight_policy"] == "uniform_fallback"
    assert perf_sparse["speedup_factor"] == pytest.approx(
        (0.040256 + 0.060 + 0.090) / (0.029248 + 0.0594 + 0.0891), rel=1e-6
    )
    ok_nr, _ = _check_per_bucket_non_regression(perf_sparse)
    assert ok_nr is True

    complete_weighted_wls = [
        {"axes": {"num_tokens": 1}, "call_count": 320},
        {"axes": {"num_tokens": 4}, "call_count": 100},
        {"axes": {"num_tokens": 8}, "call_count": 50},
    ]
    perf_complete = _build_performance_payload(
        ref_samples_by_wl=[
            [0.040256, 0.040256, 0.040256],
            [0.060, 0.060, 0.060],
            [0.090, 0.090, 0.090],
        ],
        cand_samples_by_wl=[
            [0.029248, 0.029248, 0.029248],
            [0.0594, 0.0594, 0.0594],
            [0.0891, 0.0891, 0.0891],
        ],
        effective_workloads=complete_weighted_wls,
        baseline_source="engine_native",
        baseline_detail="sglang",
        telemetry_out={},
        timing_mode="cuda_events",
        device="cuda",
    )
    assert perf_complete["weight_policy"] == "all_buckets_weighted"
    expected_step = (320 * 0.040256 + 100 * 0.060 + 50 * 0.090) / (
        320 * 0.029248 + 100 * 0.0594 + 50 * 0.0891
    )
    expected_grid = (0.040256 + 0.060 + 0.090) / (0.029248 + 0.0594 + 0.0891)
    assert perf_complete["step_time_speedup"] == pytest.approx(expected_step, rel=1e-6)
    assert perf_complete["unweighted_grid_speedup"] == pytest.approx(
        expected_grid, rel=1e-6
    )
    assert perf_complete["speedup_factor"] == pytest.approx(
        min(expected_step, expected_grid), rel=1e-6
    )

    # A covered synthetic bucket that genuinely regresses MUST still fail per-bucket non-regression!
    perf_regressed_synth = _build_performance_payload(
        ref_samples_by_wl=[
            [0.040, 0.040, 0.040],
            [0.060, 0.060, 0.060],
        ],
        cand_samples_by_wl=[
            [0.028, 0.028, 0.028],
            [0.075, 0.075, 0.075],
        ],
        effective_workloads=scoped[:2],
        baseline_source="engine_native",
        baseline_detail="sglang",
        telemetry_out={},
        timing_mode="cuda_events",
        device="cuda",
    )
    assert perf_regressed_synth["speedup_factor"] == pytest.approx(
        (0.040 + 0.060) / (0.028 + 0.075), rel=1e-6
    )
    ok_nr_bad, reason_bad = _check_per_bucket_non_regression(perf_regressed_synth)
    assert ok_nr_bad is False
    assert "EVAL_BUCKET_REGRESSION" in reason_bad

    # 4. Unweighted fallback when no workload specifies positive call_count / callsPerStep
    perf_unweighted = _build_performance_payload(
        ref_samples_by_wl=[[0.040, 0.040], [0.080, 0.080]],
        cand_samples_by_wl=[[0.020, 0.020], [0.080, 0.080]],
        effective_workloads=[{"axes": {"num_tokens": 1}}, {"axes": {"num_tokens": 8}}],
        baseline_source="engine_native",
        baseline_detail="sglang",
        telemetry_out={},
        timing_mode="cuda_events",
        device="cuda",
    )
    assert perf_unweighted["speedup_factor"] == pytest.approx(0.120 / 0.100, rel=1e-6)

    # 5. verify_forge_output rejects malformed coveredTokenRanges fail-closed before execution
    key = "vllm/0.8/nvidia/sm_90/rmsnorm/0123456789abcdef"
    in_dir = tmp_path / "bad_ranges_in"
    out_dir = tmp_path / "bad_ranges_out"
    (in_dir / "definitions").mkdir(parents=True)
    (in_dir / "workloads").mkdir(parents=True)
    (out_dir / "solutions").mkdir(parents=True)
    (out_dir / "kernels" / "rmsnorm_v1").mkdir(parents=True)
    (out_dir / "traces").mkdir(parents=True)
    (in_dir / "forge-request.json").write_text(
        json.dumps(
            {
                "schemaVersion": "gpustack-forge-request/v1",
                "engine": "vLLM",
                "engineVersion": "0.8",
                "manufacturer": "nvidia",
                "architecture": "sm_90",
                "targetKernelKeys": [key],
                "minSpeedupRatio": 1.05,
                "atol": 1e-2,
                "rtol": 1e-2,
            }
        ),
        encoding="utf-8",
    )
    (in_dir / "definitions" / "rmsnorm_8192.json").write_text(
        json.dumps(
            {"name": "rmsnorm_8192", "op_type": "rmsnorm", "local_kernel_key": key}
        ),
        encoding="utf-8",
    )
    lib_file = out_dir / "kernels" / "rmsnorm_v1" / "kernel.py"
    lib_file.write_text("def run(x):\n    return x\n", encoding="utf-8")
    sol_file = out_dir / "solutions" / "rmsnorm_v1.json"
    sol_file.write_text(
        json.dumps({"name": "rmsnorm_v1", "definition": "rmsnorm_8192"}),
        encoding="utf-8",
    )
    trace_file = out_dir / "traces" / "rmsnorm_v1.json"
    trace_file.write_text(
        json.dumps(
            {
                "definition": "rmsnorm_8192",
                "solution": "rmsnorm_v1",
                "evaluation": {
                    "status": "PASSED",
                    "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
                    "performance": {"speedup_factor": 1.25},
                },
            }
        ),
        encoding="utf-8",
    )
    (out_dir / "dispatch-manifest.json").write_text(
        json.dumps(
            {
                "schemaVersion": "gpustack-forge-dispatch/v1",
                "compatibility": {
                    "engine": "vLLM",
                    "engineVersion": "0.8",
                    "manufacturer": "nvidia",
                    "architecture": "sm_90",
                },
                "entries": [
                    {
                        "localKernelKey": key,
                        "definition": "rmsnorm_8192",
                        "solutionPath": "solutions/rmsnorm_v1.json",
                        "libraryPath": "kernels/rmsnorm_v1/kernel.py",
                        "entrypoint": "run",
                        "tracePath": "traces/rmsnorm_v1.json",
                        "librarySha256": _sha256(lib_file),
                        "solutionSha256": _sha256(sol_file),
                        "traceSha256": _sha256(trace_file),
                        "coveredTokenRanges": [{"minInclusive": 1, "maxInclusive": 8}],
                        "maxApplicableTokens": 16,
                    }
                ],
            }
        ),
        encoding="utf-8",
    )
    exec_called = False

    def _never_exec(*args: Any, **kwargs: Any) -> dict[str, Any]:
        nonlocal exec_called
        exec_called = True
        return {}

    res = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=tmp_path / "bad_ranges_report.json",
        executor=_never_exec,
    )
    assert res.overall_status == "FAILED"
    assert exec_called is False
    assert "must match bounded coveredTokenRanges upper bound" in (
        res.entries[0].get("reason") or ""
    )

    # 6. P0 observed-traffic coverage guard blocks zero-traffic & tiny-bucket cherry-picking
    from types import SimpleNamespace

    from gpustack_engine_sentinel.device_launcher import LaunchBucket
    from gpustack_engine_sentinel.forge_verifier import (
        _enforce_observed_traffic_coverage_gate,
        _is_security_or_confinement_failure,
        _parse_workload_call_weight,
        _validate_covered_ranges_against_launch_table,
    )

    # Zero-traffic synthetic bucket [64, 64] when t=1 carries live traffic (320 calls)
    synth_only = _filter_workloads_for_covered_token_ranges(workloads, [(64, 64)])
    with pytest.raises(RuntimeError, match="TOKEN_RANGE_INSUFFICIENT_TRAFFIC_COVERAGE"):
        _enforce_observed_traffic_coverage_gate(workloads, synth_only)

    # Tiny-bucket cherry-picking [1, 1] (call_count=1) vs dominant t=16 (call_count=999)
    skewed_wls = [
        {"axes": {"num_tokens": 1}, "call_count": 1},
        {"axes": {"num_tokens": 16}, "call_count": 999},
    ]
    cherry_picked = _filter_workloads_for_covered_token_ranges(skewed_wls, [(1, 1)])
    with pytest.raises(RuntimeError, match="TOKEN_RANGE_INSUFFICIENT_TRAFFIC_COVERAGE"):
        _enforce_observed_traffic_coverage_gate(skewed_wls, cherry_picked)

    # Dominant bucket covered (t=16, 99.9% of traffic) passes cleanly
    dominant_covered = _filter_workloads_for_covered_token_ranges(
        skewed_wls, [(16, 16)]
    )
    _enforce_observed_traffic_coverage_gate(skewed_wls, dominant_covered)

    # 7. _parse_workload_call_weight negative & fallback edge cases
    assert _parse_workload_call_weight({"call_count": True}) is None
    assert _parse_workload_call_weight({"call_count": float("nan")}) is None
    assert _parse_workload_call_weight({"call_count": float("inf")}) is None
    assert _parse_workload_call_weight({"call_count": -5}) is None
    assert _parse_workload_call_weight({"call_count": 0, "callsPerStep": 50}) is None
    assert _parse_workload_call_weight({"callsPerStep": 42}) == 42.0

    # 8. Partial-pass marginal failure markers include token-range markers
    assert (
        _is_security_or_confinement_failure(
            "TOKEN_RANGE_NO_BUCKET: coveredTokenRanges covers 0 of 3 workload bucket(s)"
        )
        is False
    )
    assert (
        _is_security_or_confinement_failure(
            "TOKEN_RANGE_INSUFFICIENT_TRAFFIC_COVERAGE: covered buckets carry 0.0%"
        )
        is False
    )

    # 9. device_aot launch_table vs coveredTokenRanges cross-check
    def _make_lt(axis: str, spans: list[tuple[int, int | None]]) -> Any:
        buckets = tuple(
            LaunchBucket(
                axis=axis,
                min_inclusive=lo,
                max_inclusive=hi,
                kernel_symbol=f"k_{idx}",
                grid_expr=("1", "1", "1"),
                block_dims=(32, 1, 1),
            )
            for idx, (lo, hi) in enumerate(spans)
        )
        return SimpleNamespace(buckets=buckets)

    lt_decode = _make_lt("num_tokens", [(1, 4), (5, 8)])
    _validate_covered_ranges_against_launch_table([(1, 8)], lt_decode)
    _validate_covered_ranges_against_launch_table([(1, 4), (5, 8)], lt_decode)
    with pytest.raises(ValueError, match="disagrees with device_aot launch_table"):
        _validate_covered_ranges_against_launch_table([(1, 64)], lt_decode)
    with pytest.raises(ValueError, match="disagrees with device_aot launch_table"):
        _validate_covered_ranges_against_launch_table([(1, 4)], lt_decode)
    lt_hidden = _make_lt("hidden_size", [(2048, 2048)])
    with pytest.raises(ValueError, match="non-token launch_table axis"):
        _validate_covered_ranges_against_launch_table([(1, 8)], lt_hidden)


def test_resolve_verifier_precision_tier_w8a16_and_w4a8_from_registry() -> None:
    """resolve_verifier_precision_tier resolves 8-bit weight-only and W4A8 tiers from registry."""
    import gpustack_engine_sentinel.forge_verifier as fv
    from gpustack_engine_sentinel.dtype_quant_registry import (
        TIER_QUANT_4BIT_W4A8,
        TIER_QUANT_8BIT,
        TIER_QUANT_8BIT_WEIGHT_ONLY,
    )

    w8a16_cases = [
        (
            "w8a16_fp8",
            [
                {"name": "x", "dtype": "bfloat16", "role": "activation"},
                {"name": "weight", "dtype": "float8_e4m3fn", "role": "weight"},
                {"name": "weight_scale", "dtype": "float32", "role": "scale"},
            ],
            "bfloat16",
        ),
        (
            "w8a16_int8_per_channel",
            [
                {"name": "x", "dtype": "bfloat16", "role": "activation"},
                {"name": "weight", "dtype": "int8", "role": "weight"},
                {"name": "weight_scale", "dtype": "float32", "role": "scale"},
            ],
            "bfloat16",
        ),
        (
            "w8a16_uint8_wna16_sym",
            [
                {"name": "x", "dtype": "float16", "role": "activation"},
                {"name": "weight", "dtype": "uint8", "role": "weight"},
                {"name": "weight_scale", "dtype": "float16", "role": "scale"},
            ],
            "float16",
        ),
        (
            "w8a16_uint8_wna16_asym",
            [
                {"name": "x", "dtype": "float16", "role": "activation"},
                {"name": "weight", "dtype": "uint8", "role": "weight"},
                {"name": "weight_scale", "dtype": "float16", "role": "scale"},
                {"name": "qzeros", "dtype": "uint8", "role": "zero_point"},
            ],
            "float16",
        ),
        (
            "w8a16_int8_marlin",
            [
                {"name": "x", "dtype": "float16", "role": "activation"},
                {"name": "weight", "dtype": "int32", "role": "weight"},
                {"name": "weight_scale", "dtype": "float16", "role": "scale"},
            ],
            "float16",
        ),
        (
            "w8a16_fp8_marlin",
            [
                {"name": "x", "dtype": "bfloat16", "role": "activation"},
                {"name": "weight", "dtype": "int32", "role": "weight"},
                {"name": "weight_scale", "dtype": "bfloat16", "role": "scale"},
            ],
            "bfloat16",
        ),
        (
            "w8a16_mxfp8_marlin",
            [
                {"name": "x", "dtype": "bfloat16", "role": "activation"},
                {"name": "weight", "dtype": "int32", "role": "weight"},
                {"name": "weight_scale", "dtype": "float8_e8m0fnu", "role": "scale"},
            ],
            "bfloat16",
        ),
    ]
    fp8_weight_only = {"w8a16_fp8", "w8a16_fp8_marlin", "w8a16_mxfp8_marlin"}
    for qfmt, cu_inputs, out_dt in w8a16_cases:
        tier = fv.resolve_verifier_precision_tier(
            capture_unit={"quantFormat": qfmt, "inputs": cu_inputs},
            output_dtype=out_dt,
        )
        expected_tier = (
            TIER_QUANT_8BIT if qfmt in fp8_weight_only else TIER_QUANT_8BIT_WEIGHT_ONLY
        )
        assert tier == expected_tier, qfmt
        assert tier.requires_dual_reference is False, qfmt

    w4a8_cases = [
        (
            "w4a8_fp8_sglang_int8",
            [
                {"name": "x", "dtype": "float8_e4m3fn", "role": "activation"},
                {"name": "weight", "dtype": "int8", "role": "weight"},
                {"name": "weight_scale", "dtype": "bfloat16", "role": "scale"},
            ],
            "bfloat16",
        ),
        (
            "w4a8_mxfp4_fp8",
            [
                {"name": "x", "dtype": "float8_e4m3fn", "role": "activation"},
                {"name": "weight", "dtype": "uint8", "role": "weight"},
                {"name": "weight_scale", "dtype": "float8_e8m0fnu", "role": "scale"},
            ],
            "bfloat16",
        ),
        (
            "w4a8_int8_rdna3_sym",
            [
                {"name": "x", "dtype": "int8", "role": "activation"},
                {"name": "weight", "dtype": "uint8", "role": "weight"},
                {"name": "weight_scale", "dtype": "float16", "role": "scale"},
            ],
            "bfloat16",
        ),
    ]
    for qfmt, cu_inputs, out_dt in w4a8_cases:
        tier = fv.resolve_verifier_precision_tier(
            capture_unit={"quantFormat": qfmt, "inputs": cu_inputs},
            output_dtype=out_dt,
        )
        assert tier == TIER_QUANT_4BIT_W4A8, qfmt
        assert tier.requires_dual_reference is True, qfmt


def test_opus_g1_normalize_and_guard_row_canary_positional_zero_hole_12_and_4_tensors() -> (
    None
):
    """Opus G1 regression: normalize + guard-row canary bind 12-tensor MoE and 4-tensor dense_gemv positionally."""
    from types import SimpleNamespace

    from gpustack_engine_sentinel.forge_verifier import (
        DEFAULT_GUARD_CANARY_ROWS,
        _normalize_plugin_generated_inputs,
        _run_with_guard_row_canary,
    )

    class _TaggedGuardTensor:
        _NEXT_PTR = 0x700000

        def __init__(
            self,
            shape: tuple[int, ...],
            *,
            dtype: str = "bfloat16",
            tag: str = "",
            backing: list[Any] | None = None,
            offset: int = 0,
            ptr: int | None = None,
        ) -> None:
            self.shape = tuple(int(d) for d in shape)
            self.dtype = dtype
            self.device = "cuda"
            self.tag = tag
            self._offset = offset
            n = 1
            for d in self.shape:
                n *= d
            self._backing = backing if backing is not None else [0] * n
            if ptr is None:
                ptr = _TaggedGuardTensor._NEXT_PTR
                _TaggedGuardTensor._NEXT_PTR += 0x10000
            self._ptr = ptr

        @property
        def _vals(self) -> list[Any]:
            return self._backing[self._offset : self._offset + self.numel()]

        def numel(self) -> int:
            n = 1
            for d in self.shape:
                n *= d
            return n

        def element_size(self) -> int:
            if self.dtype in ("float32", "int32"):
                return 4
            if self.dtype in ("float16", "bfloat16"):
                return 2
            return 1

        def data_ptr(self) -> int:
            return self._ptr

        def fill_(self, val: Any) -> _TaggedGuardTensor:
            for i in range(self._offset, self._offset + self.numel()):
                self._backing[i] = val
            return self

        def __getitem__(self, key: Any) -> _TaggedGuardTensor:
            if isinstance(key, slice):
                start = 0 if key.start is None else int(key.start)
                stop = self.shape[0] if key.stop is None else int(key.stop)
                row_width = self.numel() // max(1, self.shape[0])
                return _TaggedGuardTensor(
                    (stop - start, *self.shape[1:]),
                    dtype=self.dtype,
                    tag=self.tag,
                    backing=self._backing,
                    offset=self._offset + start * row_width,
                    ptr=self._ptr + start * row_width * self.element_size(),
                )
            raise TypeError(f"Unsupported slice: {key!r}")

        def clone(self) -> _TaggedGuardTensor:
            return _TaggedGuardTensor(
                self.shape, dtype=self.dtype, tag=self.tag, backing=list(self._vals)
            )

        def detach(self) -> _TaggedGuardTensor:
            return self

        def cpu(self) -> _TaggedGuardTensor:
            return self

    fake_torch = SimpleNamespace(
        empty=lambda shape, dtype="bfloat16", device="cuda": _TaggedGuardTensor(
            tuple(shape), dtype=dtype
        )
    )

    # 1. Dense zero-hole 12-tensor moe_fused_block quant_wa_alpha candidate.
    moe_cu = {
        "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
        "captureId": "cap_moe_quant_wa_alpha_12",
        "kind": "custom_op",
        "localKernelKey": "vllm/0.36/nvidia/sm_100a/moe_fused_block/0123456789abcdef",
        "targetOp": "vllm::fused_moe",
        "quantFormat": "nvfp4_w4a4",
        "moeLayoutContract": {
            "quantFormat": "nvfp4_w4a4",
            "weightLayout": "packed_k",
            "scaleLayout": "nvfp4_swizzled_128x4",
            "auxLayout": "none",
            "actQuantMode": "dynamic_nvfp4",
            "w13Order": "gate_up",
            "abiVariant": "quant_wa_alpha",
        },
        "inputs": [
            {"name": "hidden_states", "dtype": "bfloat16", "role": "activation"},
            {"name": "w1", "dtype": "uint8", "role": "weight"},
            {"name": "w2", "dtype": "uint8", "role": "weight"},
            {"name": "topk_weights", "dtype": "float32", "role": "topk_weights"},
            {"name": "topk_ids", "dtype": "int32", "role": "routing"},
            {"name": "expert_map", "dtype": "int32", "role": "routing_index"},
            {"name": "w1_scale", "dtype": "float8_e4m3fn", "role": "scale"},
            {"name": "w2_scale", "dtype": "float8_e4m3fn", "role": "scale"},
            {"name": "a1_gscale", "dtype": "float32", "role": "global_scale"},
            {"name": "a2_gscale", "dtype": "float32", "role": "global_scale"},
            {"name": "w1_alpha", "dtype": "float32", "role": "global_scale"},
            {"name": "w2_alpha", "dtype": "float32", "role": "global_scale"},
        ],
        "outputs": [{"name": "out", "dtype": "bfloat16", "role": "output"}],
    }
    moe_tags = [str(inp["name"]) for inp in moe_cu["inputs"]]
    moe_tensors = {
        str(inp["name"]): _TaggedGuardTensor(
            (4, 2) if inp["name"] == "hidden_states" else (2, 2),
            dtype=str(inp["dtype"]),
            tag=str(inp["name"]),
            backing=(
                [float(k + 1) for k in range(8)]
                if inp["name"] == "hidden_states"
                else [float(i + 1)] * 4
            ),
        )
        for i, inp in enumerate(moe_cu["inputs"])
    }
    moe_pos_args = _normalize_plugin_generated_inputs(
        (
            [moe_tensors[t] for t in moe_tags[:6]],
            {t: moe_tensors[t] for t in reversed(moe_tags[6:])},
        ),
        moe_cu,
    )
    assert [t.tag for t in moe_pos_args] == moe_tags

    seen_moe_bindings: list[list[str]] = []

    def _moe_cand(
        hidden_states: _TaggedGuardTensor,
        w1: _TaggedGuardTensor,
        w2: _TaggedGuardTensor,
        topk_weights: _TaggedGuardTensor,
        topk_ids: _TaggedGuardTensor,
        expert_map: _TaggedGuardTensor,
        w1_scale: _TaggedGuardTensor,
        w2_scale: _TaggedGuardTensor,
        a1_gscale: _TaggedGuardTensor,
        a2_gscale: _TaggedGuardTensor,
        w1_alpha: _TaggedGuardTensor,
        w2_alpha: _TaggedGuardTensor,
        *,
        out: _TaggedGuardTensor | None = None,
    ) -> _TaggedGuardTensor:
        bound = [
            hidden_states,
            w1,
            w2,
            topk_weights,
            topk_ids,
            expert_map,
            w1_scale,
            w2_scale,
            a1_gscale,
            a2_gscale,
            w1_alpha,
            w2_alpha,
        ]
        seen_moe_bindings.append([t.tag for t in bound])
        res = (
            out
            if out is not None
            else _TaggedGuardTensor(hidden_states.shape, dtype="bfloat16", tag="out")
        )
        for i, val in enumerate(hidden_states._vals):
            res._backing[res._offset + i] = float(val) + float(w2_alpha._vals[0])
        return res

    moe_out = _run_with_guard_row_canary(
        fake_torch, _moe_cand, moe_pos_args, label="moe_quant_wa_alpha"
    )
    assert seen_moe_bindings == [moe_tags, moe_tags]
    assert moe_out.shape == (4, 2)
    assert len(moe_out._backing) == (4 + DEFAULT_GUARD_CANARY_ROWS) * 2
    assert moe_out._vals == [float(i + 1) + 12.0 for i in range(8)]

    # 2. Dense zero-hole 4-tensor dense_gemv dense_quant_wzp ([x, weight, weight_scale, qzeros]) candidate.
    dense_cu = {
        "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
        "captureId": "cap_dense_gemv_wzp_4",
        "kind": "custom_op",
        "localKernelKey": "vllm/0.36/nvidia/sm_80/dense_gemv/fedcba9876543210",
        "targetOp": "vllm::dense_gemv",
        "quantFormat": "w4a16_marlin_asym_int32",
        "denseLayoutContract": {
            "quantFormat": "w4a16_marlin_asym_int32",
            "weightLayout": "marlin_repacked",
            "scaleLayout": "group1d_fp16",
            "auxLayout": "zero_point",
            "actQuantMode": "none",
            "abiVariant": "dense_quant_wzp",
            "packingFactorK": 8,
            "groupSizeK": 128,
        },
        "inputs": [
            {"name": "x", "dtype": "float16", "role": "activation"},
            {"name": "weight", "dtype": "int32", "role": "weight"},
            {"name": "weight_scale", "dtype": "float16", "role": "scale"},
            {"name": "qzeros", "dtype": "int32", "role": "zero_point"},
        ],
        "outputs": [{"name": "out", "dtype": "float16", "role": "output"}],
    }
    dense_tags = ["x", "weight", "weight_scale", "qzeros"]
    dense_tensors = {
        "x": _TaggedGuardTensor(
            (4, 2), dtype="float16", tag="x", backing=[float(i + 1) for i in range(8)]
        ),
        "weight": _TaggedGuardTensor(
            (2, 2), dtype="int32", tag="weight", backing=[1, 2, 3, 4]
        ),
        "weight_scale": _TaggedGuardTensor(
            (1, 2), dtype="float16", tag="weight_scale", backing=[0.5, 0.5]
        ),
        "qzeros": _TaggedGuardTensor(
            (1, 2), dtype="int32", tag="qzeros", backing=[8, 8]
        ),
    }
    dense_pos_args = _normalize_plugin_generated_inputs(
        (
            [dense_tensors["x"]],
            {
                "qzeros": dense_tensors["qzeros"],
                "weight_scale": dense_tensors["weight_scale"],
                "weight": dense_tensors["weight"],
            },
        ),
        dense_cu,
    )
    assert [t.tag for t in dense_pos_args] == dense_tags

    seen_dense_bindings: list[list[str]] = []

    def _dense_cand(
        x: _TaggedGuardTensor,
        weight: _TaggedGuardTensor,
        weight_scale: _TaggedGuardTensor,
        qzeros: _TaggedGuardTensor,
        *,
        out: _TaggedGuardTensor | None = None,
    ) -> _TaggedGuardTensor:
        seen_dense_bindings.append([x.tag, weight.tag, weight_scale.tag, qzeros.tag])
        res = (
            out
            if out is not None
            else _TaggedGuardTensor(x.shape, dtype="float16", tag="out")
        )
        for i, val in enumerate(x._vals):
            res._backing[res._offset + i] = float(val) * float(weight_scale._vals[0])
        return res

    dense_out = _run_with_guard_row_canary(
        fake_torch, _dense_cand, dense_pos_args, label="dense_quant_wzp"
    )
    assert seen_dense_bindings == [dense_tags, dense_tags]
    assert dense_out.shape == (4, 2)
    assert len(dense_out._backing) == (4 + DEFAULT_GUARD_CANARY_ROWS) * 2
    assert dense_out._vals == [float(i + 1) * 0.5 for i in range(8)]


def test_verify_regular_file_distinguishes_missing_and_unreadable(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    import errno

    from gpustack_engine_sentinel.forge_verifier import _verify_regular_file

    with pytest.raises(
        ValueError,
        match=r"Missing required path 'dispatch-manifest\.json': .*\[Errno 2\]",
    ):
        _verify_regular_file(tmp_path, "dispatch-manifest.json")

    def _raise_eacces(path: os.PathLike[str] | str) -> os.stat_result:
        raise PermissionError(errno.EACCES, "Permission denied", str(path))

    monkeypatch.setattr(os, "lstat", _raise_eacces)
    with pytest.raises(
        ValueError,
        match=r"Unreadable required path 'dispatch-manifest\.json': .*\[Errno 13\]",
    ) as exc_info:
        _verify_regular_file(tmp_path, "dispatch-manifest.json")
    assert "Missing required path" not in str(exc_info.value)

    def _raise_eio(path: os.PathLike[str] | str) -> os.stat_result:
        raise OSError(errno.EIO, "Input/output error", str(path))

    monkeypatch.setattr(os, "lstat", _raise_eio)
    with pytest.raises(
        ValueError,
        match=r"Unreadable required path 'dispatch-manifest\.json': .*\[Errno 5\]",
    ):
        _verify_regular_file(tmp_path, "dispatch-manifest.json")


def test_stream_pipelined_timer_no_sync_after_flush_skips_readonly_copy_and_one_time_poison_audit() -> (
    None
):
    import contextlib
    import math
    from types import SimpleNamespace

    from gpustack_engine_sentinel import forge_verifier as fv

    events: list[str] = []
    copy_counts: dict[str, int] = {"in0": 0, "in1": 0}
    fill_nan_calls = [0]
    isnan_checks = [0]
    current_stream: list[Any] = [None]
    next_ptr = [0x400000]

    class _TrackedTensor:
        def __init__(self, tag: str, val: float = 1.0) -> None:
            self._ptr = next_ptr[0]
            next_ptr[0] += 0x10000
            self.tag = tag
            self._val = val
            self.shape = (4, 64)
            self.dtype = "bfloat16"

        def data_ptr(self) -> int:
            return self._ptr

        def numel(self) -> int:
            return 256

        def element_size(self) -> int:
            return 2

        def stride(self) -> tuple[int, int]:
            return (64, 1)

        def clone(self) -> _TrackedTensor:
            return _TrackedTensor(self.tag, self._val)

        def copy_(self, _src: _TrackedTensor) -> None:
            copy_counts[self.tag] = copy_counts.get(self.tag, 0) + 1
            events.append(f"copy:{self.tag}")

        def fill_(self, v: float) -> None:
            if math.isnan(v):
                fill_nan_calls[0] += 1
            self._val = float(v)

    class _FakeBool:
        def __init__(self, v: bool) -> None:
            self._v = v

        def all(self) -> _FakeBool:
            return self

        def item(self) -> bool:
            isnan_checks[0] += 1
            return self._v

    class _FakeStream:
        def __init__(self, device: Any = None) -> None:
            self.device = device
            self.name = "timing_stream"

    @contextlib.contextmanager
    def _stream_ctx(s: Any) -> Any:
        prev = current_stream[0]
        current_stream[0] = s
        try:
            yield
        finally:
            current_stream[0] = prev

    captured_out_holder: list[_TrackedTensor] = []

    class _FakeGraph:
        def replay(self) -> None:
            events.append(f"replay:{getattr(current_stream[0], 'name', 'default')}")
            if captured_out_holder:
                captured_out_holder[-1]._val = 2.0

    @contextlib.contextmanager
    def _graph_ctx(_g: Any) -> Any:
        yield

    ev_idx = [0]

    class _FakeEvent:
        def __init__(self, enable_timing: bool = False) -> None:
            del enable_timing
            self._role = "start" if ev_idx[0] % 2 == 0 else "end"
            ev_idx[0] += 1

        def record(self, stream: Any = None) -> None:
            events.append(f"rec_{self._role}:{getattr(stream, 'name', 'default')}")

        def synchronize(self) -> None:
            events.append(f"sync_{self._role}")

        def elapsed_time(self, _other: Any) -> float:
            return 0.025

    fake_torch = SimpleNamespace(
        int64="int64",
        sum=lambda buf, dtype=None: (
            events.append(
                f"flush_async:{getattr(current_stream[0], 'name', 'default')}"
            ),
            buf,
        )[1],
        isnan=lambda t: _FakeBool(math.isnan(t._val)),
        cuda=SimpleNamespace(
            synchronize=lambda: events.append("cuda_sync"),
            Event=_FakeEvent,
            Stream=_FakeStream,
            stream=_stream_ctx,
            CUDAGraph=_FakeGraph,
            graph=_graph_ctx,
            cudart=lambda: SimpleNamespace(
                cudaCtxResetPersistingL2Cache=lambda: events.append("reset_l2") or 0
            ),
        ),
    )

    def _op(a: _TrackedTensor, b: _TrackedTensor) -> _TrackedTensor:
        out = _TrackedTensor("out", a._val + b._val)
        captured_out_holder.append(out)
        return out

    args = [_TrackedTensor("in0", 1.0), _TrackedTensor("in1", 2.0)]
    flush_buf = _TrackedTensor("flush", 1.0)

    # 1. Read-only cold_l2_graph: stream-pipelined ordering, 0 dst.copy_, 1x post-capture poison audit.
    timer = fv._make_call_timer(
        fake_torch,
        "cuda",
        mode=fv.TIMING_MODE_COLD_L2_GRAPH,
        graph_reps=1,
        mutable=False,
        l2_flush_buf=flush_buf,
        fail_closed_graph=True,
        check_empty_graph=False,
    )
    events.clear()
    for _ in range(5):
        ms, _ = timer(_op, args)
        assert ms == pytest.approx(0.025)

    # Poison audit ran strictly once during capture, never on subsequent timed replays!
    assert fill_nan_calls[0] == 1
    assert isnan_checks[0] == 1
    # Zero dst.copy_ on read-only static inputs!
    assert copy_counts["in0"] == 0 and copy_counts["in1"] == 0

    # Verify exact stream-pipelined sequence on timed replays: NO cuda_sync between flush_async and rec_start!
    flush_positions = [
        i for i, e in enumerate(events) if e == "flush_async:timing_stream"
    ]
    assert len(flush_positions) == 5
    for pos in flush_positions:
        assert events[pos - 1] == "cuda_sync"
        assert events[pos + 1] == "rec_start:timing_stream"
        assert events[pos + 2] == "replay:timing_stream"
        assert events[pos + 3] == "rec_end:timing_stream"
        assert events[pos + 4] == "sync_end"

    # 2. Selective mutable_input_indices copies ONLY mutable index 0, skipping read-only index 1.
    copy_counts["in0"] = 0
    copy_counts["in1"] = 0
    mut_timer = fv._make_call_timer(
        fake_torch,
        "cuda",
        mode=fv.TIMING_MODE_COLD_L2_GRAPH,
        graph_reps=1,
        mutable=False,
        mutable_input_indices=(0,),
        l2_flush_buf=flush_buf,
        fail_closed_graph=True,
        check_empty_graph=False,
    )
    for _ in range(4):
        mut_timer(_op, args)
    # Index 0 (mutable) is restored on every replay; index 1 (read-only) gets 0 copies!
    assert copy_counts["in0"] >= 4
    assert copy_counts["in1"] == 0


@pytest.mark.parametrize(
    ("mode", "mutable", "check_empty_graph"),
    [
        ("cold_l2_graph", False, False),
        ("cold_l2_graph", True, True),
        ("hot_l2_graph", False, False),
        ("eager", False, False),
    ],
)
def test_cross_stream_handoff_syncs_before_timing_stream_capture_and_replay(
    mode: str,
    mutable: bool,
    check_empty_graph: bool,
) -> None:
    import contextlib
    import math
    from types import SimpleNamespace

    from gpustack_engine_sentinel import forge_verifier as fv

    events: list[str] = []
    current_stream: list[Any] = [None]
    all_tensors: list[_HazardTensor] = []
    next_ptr = [0x600000]

    def _active_stream_name() -> str:
        return str(getattr(current_stream[0], "name", "default"))

    class _HazardTensor:
        def __init__(self, tag: str, val: float = 1.0) -> None:
            self._ptr = next_ptr[0]
            next_ptr[0] += 0x10000
            self.tag = tag
            self._val = val
            self.shape = (4, 64)
            self.dtype = "bfloat16"
            self.dirty_stream: str | None = _active_stream_name()
            all_tensors.append(self)

        def assert_readable(self, op_label: str) -> None:
            active = _active_stream_name()
            assert self.dirty_stream in (None, active), (
                f"Cross-stream RAW race in {op_label}: tensor {self.tag!r} "
                f"written on {self.dirty_stream!r} read on {active!r} without sync"
            )

        def data_ptr(self) -> int:
            return self._ptr

        def numel(self) -> int:
            return 256

        def element_size(self) -> int:
            return 2

        def stride(self) -> tuple[int, int]:
            return (64, 1)

        def clone(self) -> _HazardTensor:
            self.assert_readable("clone")
            stream_name = _active_stream_name()
            events.append(f"clone:{self.tag}:{stream_name}")
            return _HazardTensor(self.tag, self._val)

        def copy_(self, src: _HazardTensor) -> None:
            self.assert_readable("copy_dst")
            src.assert_readable("copy_src")
            stream_name = _active_stream_name()
            events.append(f"copy:{self.tag}:{stream_name}")
            self._val = src._val
            self.dirty_stream = stream_name

        def fill_(self, v: float) -> None:
            self.assert_readable("fill_")
            stream_name = _active_stream_name()
            self._val = float(v)
            self.dirty_stream = stream_name

    class _FakeBool:
        def __init__(self, v: bool) -> None:
            self._v = v

        def all(self) -> _FakeBool:
            return self

        def item(self) -> bool:
            return self._v

    class _FakeStream:
        def __init__(self, device: Any = None) -> None:
            self.device = device
            self.name = "timing_stream"

    @contextlib.contextmanager
    def _stream_ctx(s: Any) -> Any:
        prev = current_stream[0]
        current_stream[0] = s
        try:
            yield
        finally:
            current_stream[0] = prev

    captured_inputs_holder: list[list[_HazardTensor]] = []
    captured_out_holder: list[_HazardTensor] = []

    class _FakeGraph:
        def replay(self) -> None:
            stream_name = _active_stream_name()
            for inp in captured_inputs_holder[-1]:
                inp.assert_readable("graph.replay")
            events.append(f"replay:{stream_name}")
            if captured_out_holder:
                captured_out_holder[-1]._val = 3.0
                captured_out_holder[-1].dirty_stream = stream_name

    @contextlib.contextmanager
    def _graph_ctx(_g: Any) -> Any:
        yield

    ev_idx = [0]

    class _FakeEvent:
        def __init__(self, enable_timing: bool = False) -> None:
            del enable_timing
            self._role = "start" if ev_idx[0] % 2 == 0 else "end"
            ev_idx[0] += 1

        def record(self, stream: Any = None) -> None:
            events.append(f"rec_{self._role}:{getattr(stream, 'name', 'default')}")

        def synchronize(self) -> None:
            events.append(f"sync_{self._role}")
            for t in all_tensors:
                if t.dirty_stream == "timing_stream":
                    t.dirty_stream = None

        def elapsed_time(self, _other: Any) -> float:
            return 0.05

    def _cuda_sync() -> None:
        events.append("cuda_sync")
        for t in all_tensors:
            t.dirty_stream = None

    def _sum_flush(buf: _HazardTensor, dtype: Any = None) -> _HazardTensor:
        del dtype
        buf.assert_readable("flush_async")
        events.append(f"flush_async:{_active_stream_name()}")
        return buf

    def _isnan(t: _HazardTensor) -> _FakeBool:
        t.assert_readable("isnan")
        return _FakeBool(math.isnan(t._val))

    fake_torch = SimpleNamespace(
        int64="int64",
        sum=_sum_flush,
        isnan=_isnan,
        cuda=SimpleNamespace(
            synchronize=_cuda_sync,
            Event=_FakeEvent,
            Stream=_FakeStream,
            stream=_stream_ctx,
            CUDAGraph=_FakeGraph,
            graph=_graph_ctx,
            cudart=lambda: SimpleNamespace(
                cudaCtxResetPersistingL2Cache=lambda: events.append("reset_l2") or 0
            ),
        ),
    )

    def _op(a: _HazardTensor, b: _HazardTensor) -> _HazardTensor:
        a.assert_readable("fn")
        b.assert_readable("fn")
        events.append(f"fn:{_active_stream_name()}")
        captured_inputs_holder.append([a, b])
        out = _HazardTensor("out", a._val + b._val)
        captured_out_holder.append(out)
        return out

    # Allocate flush/lead buffers on default stream (dirty on default stream).
    flush_buf = _HazardTensor("flush", 1.0) if mode == "cold_l2_graph" else None
    lead_buf = _HazardTensor("hot_lead", 1.0) if mode == "hot_l2_graph" else None

    timer = fv._make_call_timer(
        fake_torch,
        "cuda",
        mode=mode,
        graph_reps=1,
        mutable=mutable,
        l2_flush_buf=flush_buf,
        hot_lead_buf=lead_buf,
        fail_closed_graph=(mode != "eager"),
        check_empty_graph=check_empty_graph,
    )

    # First call: freshly allocated caller inputs on default stream trigger capture (or eager).
    init_args = [_HazardTensor("in0", 1.0), _HazardTensor("in1", 2.0)]
    ms0, _ = timer(_op, init_args)
    assert ms0 == pytest.approx(0.05)

    if mode != "eager":
        # Prove cuda_sync runs AFTER all static_args/clean_args clones and BEFORE first fn:timing_stream.
        first_fn_idx = events.index("fn:timing_stream")
        clone_indices = [
            i
            for i, e in enumerate(events[:first_fn_idx])
            if e.startswith("clone:") and e.endswith(":default")
        ]
        assert len(clone_indices) == (4 if mutable else 2)
        assert "cuda_sync" in events[clone_indices[-1] + 1 : first_fn_idx]

    # Subsequent calls with newly cloned/allocated caller tensors on default stream:
    # exercises _sync_static_args_for_replay on both mutable and changed-binding immutable paths.
    events.clear()
    for step in range(3):
        fresh_args = [
            _HazardTensor("in0", float(step + 2)),
            _HazardTensor("in1", float(step + 3)),
        ]
        ms, _ = timer(_op, fresh_args)
        assert ms == pytest.approx(0.05)

    if mode != "eager":
        # Every replay copy must run on caller/default stream, never on timing_stream.
        copy_events = [e for e in events if e.startswith("copy:")]
        assert len(copy_events) == 6
        assert all(e.endswith(":default") for e in copy_events)

        # Stream-pipelined invariant: ZERO cuda_sync between flush_async and rec_start!
        if mode in ("cold_l2_graph", "hot_l2_graph"):
            flush_positions = [
                i for i, e in enumerate(events) if e == "flush_async:timing_stream"
            ]
            assert len(flush_positions) == 3
            for pos in flush_positions:
                assert events[pos - 1] == "cuda_sync"
                assert events[pos + 1] == "rec_start:timing_stream"
                assert events[pos + 2] == "replay:timing_stream"
                assert events[pos + 3] == "rec_end:timing_stream"
                assert events[pos + 4] == "sync_end"


def test_child_timers_evicted_per_workload_bucket_across_wl_indices(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    import contextlib
    import threading
    from types import SimpleNamespace

    from gpustack_engine_sentinel import forge_verifier as fv

    live_graphs: set[int] = set()
    max_live_graphs = [0]
    next_gid = [1]

    class _TrackedGraph:
        def __init__(self) -> None:
            self._gid = next_gid[0]
            next_gid[0] += 1
            live_graphs.add(self._gid)
            max_live_graphs[0] = max(max_live_graphs[0], len(live_graphs))

        def __del__(self) -> None:
            live_graphs.discard(self._gid)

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
            return 0.03

    class _MiniTensor:
        def __init__(self, shape: tuple[int, ...]) -> None:
            self.shape = shape
            self.dtype = "float32"

        def stride(self) -> tuple[int, ...]:
            return (1,)

        def clone(self) -> _MiniTensor:
            return _MiniTensor(self.shape)

        def copy_(self, _src: Any) -> None:
            return None

        def detach(self) -> _MiniTensor:
            return self

        def cpu(self) -> _MiniTensor:
            return self

    fake_torch = SimpleNamespace(
        version=SimpleNamespace(hip="10.1.0", cuda=None),
        int32="int32",
        int64="int64",
        randint=lambda _lo, _hi, shape, dtype=None, device=None: _MiniTensor(shape),
        sum=lambda buf, dtype=None: buf,
        cuda=SimpleNamespace(
            is_available=lambda: True,
            current_device=lambda: 0,
            get_device_properties=lambda _idx: SimpleNamespace(
                L2_cache_size=4 * 1024 * 1024, gcnArchName="gfx942"
            ),
            synchronize=lambda: None,
            Event=_FakeEvent,
            CUDAGraph=_TrackedGraph,
            graph=_graph_ctx,
        ),
    )

    monkeypatch.setitem(sys.modules, "torch", fake_torch)
    monkeypatch.setattr(
        fv,
        "_load_tensor_payload",
        lambda _t, p, **_kw: [_MiniTensor((int(Path(p).stem.split("_")[1]) + 1,))],
    )
    monkeypatch.setattr(fv, "_save_tensor_payload", lambda *_a, **_kw: None)

    cmd_r, cmd_w = os.pipe()
    ack_r, ack_w = os.pipe()
    exc_box: list[BaseException] = []

    def _worker() -> None:
        close_pipes = None
        try:
            _spec, _tmod, run_loop, close_pipes = fv._prepare_child_rpc_session(
                (cmd_r, ack_w)
            )
            run_loop(lambda x: x)
        except BaseException as exc:
            exc_box.append(exc)
        finally:
            if close_pipes is not None:
                close_pipes()

    t = threading.Thread(target=_worker, daemon=True)
    t.start()
    reader = fv._PipeLineReader(ack_r)

    def _rpc(msg: dict[str, Any]) -> dict[str, Any]:
        req_id = f"r-{msg.get('op', 'init')}-{msg.get('workload', '')}"
        fv._write_json_line(cmd_w, dict(msg, req_id=req_id))
        resp = json.loads(reader.read_line())
        assert resp["ok"] is True and resp["req_id"] == req_id
        return resp

    try:
        _rpc(
            {
                "artifact_format": "python_source",
                "library_path": str(tmp_path / "c.py"),
                "entrypoint": "run",
                "op_family": "rmsnorm",
                "timing_mode": fv.TIMING_MODE_COLD_L2_GRAPH,
                "graph_reps": 1,
                "mutable": False,
            }
        )
        for wl_idx in range(3):
            in_p = str(tmp_path / f"wl_{wl_idx}.bin")
            out_p = str(tmp_path / f"out_{wl_idx}.bin")
            _rpc({"op": "prepare_bench", "workload": wl_idx, "input_paths": [in_p]})
            _rpc(
                {
                    "op": "bench",
                    "workload": wl_idx,
                    "iters": 1,
                    "capture_iter": 0,
                    "mode": fv.TIMING_MODE_COLD_L2_GRAPH,
                    "graph_reps": 1,
                    "mutable": False,
                }
            )
            _rpc({"op": "save_captured", "workload": wl_idx, "output_path": out_p})
        fv._write_json_line(cmd_w, {"op": "quit", "req_id": "q"})
    finally:
        with contextlib.suppress(OSError):
            os.close(cmd_w)
        with contextlib.suppress(OSError):
            os.close(ack_r)
        t.join(timeout=5.0)

    assert not exc_box, f"child failed: {exc_box[0]!r}"
    # At most 1 CUDAGraph / hipGraphExec_t was ever live across all 3 workload buckets!
    assert max_live_graphs[0] == 1


def test_build_performance_payload_gen3_sparse_weights_and_dual_hot_l2() -> None:
    from gpustack_engine_sentinel.forge_verifier import _build_performance_payload

    # 1. Exact Gen-3 MI300X vector: sparse [384, None, None] -> uniform 1.2194x (NOT 1.0174x!).
    gen3_perf = _build_performance_payload(
        ref_samples_by_wl=[[0.100929] * 5, [0.184855] * 5, [0.311314] * 5],
        cand_samples_by_wl=[[0.099205] * 5, [0.137410] * 5, [0.253052] * 5],
        effective_workloads=[
            {"axes": {"num_tokens": 4}, "call_count": 384},
            {"axes": {"num_tokens": 8}},
            {"axes": {"num_tokens": 16}},
        ],
        baseline_source="engine_native",
        baseline_detail="vllm",
        telemetry_out={},
        timing_mode="cold_l2_graph",
        device="cuda",
    )
    assert gen3_perf["weight_policy"] == "uniform_fallback"
    assert gen3_perf["speedup_factor"] == pytest.approx(1.219396, rel=1e-5)

    # 2. Dual-regime Hot-L2 clamps S_eff = min(S_cold, S_hot).
    dual_perf = _build_performance_payload(
        ref_samples_by_wl=[[0.010] * 5],
        cand_samples_by_wl=[[0.008] * 5],  # cold = 1.25x
        ref_hot_samples_by_wl=[[0.0025] * 5],
        cand_hot_samples_by_wl=[[0.0026] * 5],  # hot = 0.9615x < 0.98!
        effective_workloads=[{"axes": {"num_tokens": 4}}],
        baseline_source="engine_native",
        baseline_detail="vllm",
        telemetry_out={},
        timing_mode="cold_l2_graph",
        device="cuda",
    )
    assert dual_perf["speedup_factor"] == pytest.approx(0.0025 / 0.0026, rel=1e-6)
    bm0 = dual_perf["bucket_medians"][0]
    assert bm0["effective_regime"] == "dual_cold_hot_l2"
    assert bm0["ref_hot_us"] == pytest.approx(2.5)
    assert bm0["cand_hot_us"] == pytest.approx(2.6)
    assert bm0["speedup_median"] == pytest.approx(0.0025 / 0.0026, rel=1e-5)


def test_numa_affinity_planning_and_child_env_passthrough(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    from gpustack_engine_sentinel import forge_verifier as fv

    assert "CUDA_MODULE_LOADING" in fv._CHILD_ENV_PASSTHROUGH_KEYS
    assert "HSA_ENABLE_SDMA" in fv._CHILD_ENV_PASSTHROUGH_KEYS
    monkeypatch.setenv("CUDA_MODULE_LOADING", "LAZY")
    monkeypatch.setenv("HSA_ENABLE_SDMA", "0")
    child_env = fv._build_isolated_child_env(cache_root=tmp_path)
    assert child_env["CUDA_MODULE_LOADING"] == "LAZY"
    assert child_env["HSA_ENABLE_SDMA"] == "0"

    # Mock sysfs with card0 -> numa_node 1 -> CPUs 16-31, strictly intersected with allowed {20..27, 40..47}.
    dev_dir = tmp_path / "sys" / "class" / "drm" / "card0" / "device"
    dev_dir.mkdir(parents=True)
    (dev_dir / "vendor").write_text("0x1002\n", encoding="utf-8")
    (dev_dir / "numa_node").write_text("1\n", encoding="utf-8")
    node_dir = tmp_path / "sys" / "devices" / "system" / "node" / "node1"
    node_dir.mkdir(parents=True)
    (node_dir / "cpulist").write_text("16-31\n", encoding="utf-8")

    allowed = set(range(20, 28)) | set(range(40, 48))
    planned = fv.plan_gpu_local_cpu_affinity(
        device_index=0,
        allowed_cpus=allowed,
        sysfs_root=tmp_path / "sys",
        env={},
    )
    assert planned == set(range(20, 28))
    assert planned.issubset(allowed)

    # Non-integer visible device masks (PCI bus ID / GPU UUID) MUST NOT fall back to
    # logical index 0 or a lower-priority runtime's mask -> return None to skip pinning.
    assert (
        fv.plan_gpu_local_cpu_affinity(
            device_index=0,
            allowed_cpus=allowed,
            sysfs_root=tmp_path / "sys",
            env={
                "ROCR_VISIBLE_DEVICES": "0x68:00.0,0x6b:00.0",
                "CUDA_VISIBLE_DEVICES": "0",
            },
        )
        is None
    )
    assert (
        fv.plan_gpu_local_cpu_affinity(
            device_index=0,
            allowed_cpus=allowed,
            sysfs_root=tmp_path / "sys",
            env={"CUDA_VISIBLE_DEVICES": "GPU-12345678-aaaa-bbbb"},
        )
        is None
    )
    # Out-of-range active mask returns None instead of falling through to a different runtime's mask.
    assert (
        fv.plan_gpu_local_cpu_affinity(
            device_index=1,
            allowed_cpus=allowed,
            sysfs_root=tmp_path / "sys",
            env={"HIP_VISIBLE_DEVICES": "0", "CUDA_VISIBLE_DEVICES": "0,0"},
        )
        is None
    )


def test_preflight_seed_bundle_cli_and_gates_n0_n1_n2(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    from gpustack_engine_sentinel import forge_verifier as fv
    from gpustack_engine_sentinel.protocol import (
        FORGE_PREFLIGHT_SCHEMA_VERSION,
        MEASUREMENT_CONTRACT_V1_SHA256,
        MEASUREMENT_CONTRACT_VERSION,
    )

    in_dir, seed_dir, _rep_unused, key = _build_forge_dirs(
        tmp_path / "preflight_ok", min_speedup_ratio=1.05
    )
    report_path = tmp_path / "preflight-report.json"

    # Seed latency = 100.0 us in verifier (speedup=1.00x < 1.05x -> MUST PASS preflight!)
    # and 103.0 us in eval_worker (3.0% <= 5.0% drift -> PASS!).
    (seed_dir / "seed_eval_latencies.json").write_text(
        json.dumps({key: {"num_tokens=16": 103.0}}),
        encoding="utf-8",
    )

    def _seed_executor(
        _entry: dict[str, Any],
        _defn: dict[str, Any],
        _wls: list[dict[str, Any]],
        _sol: dict[str, Any],
        _out: Path,
    ) -> dict[str, Any]:
        return {
            "status": "PASSED",
            "correctness": {
                "allclose_passed": True,
                "max_abs_error": 1e-4,
                "max_relative_error": 1e-4,
            },
            "performance": {
                "speedup_factor": 1.00,
                "latency_ms": 0.100,
                "reference_latency_ms": 0.100,
                "engine_baseline_source": "engine_native",
                "bucket_medians": [
                    {"bucket": "num_tokens=16", "ref_us": 100.0, "cand_us": 100.0}
                ],
            },
        }

    # 1. Passing Layer-3 Gate 3C preflight (speedup=1.0x allowed, predicate match OK, drift 3% <= 5%).
    rep_ok = fv.run_preflight_seed_bundle(
        seed_bundle_dir=seed_dir,
        input_dir=in_dir,
        report_path=report_path,
        executor=_seed_executor,
        dispatch_predicate_checker=lambda *_a: {
            "applicable_invocations": 1,
            "shape_mismatches": 0,
            "runtime_fallbacks": 0,
        },
    )
    assert rep_ok["schemaVersion"] == FORGE_PREFLIGHT_SCHEMA_VERSION
    assert rep_ok["measurementContractVersion"] == MEASUREMENT_CONTRACT_VERSION
    assert rep_ok["measurementContractSha256"] == MEASUREMENT_CONTRACT_V1_SHA256
    assert rep_ok["status"] == "PASSED"
    assert rep_ok["dispatchChecks"][0]["applicable_invocations"] == 1
    assert rep_ok["dispatchChecks"][0]["shape_mismatches"] == 0
    assert rep_ok["dispatchChecks"][0]["runtime_fallbacks"] == 0
    assert rep_ok["latencyParityChecks"][0]["passed"] is True
    assert rep_ok["seedEvalLatenciesSha256"].startswith("sha256:")
    assert json.loads(report_path.read_text(encoding="utf-8"))["status"] == "PASSED"

    # 1b. Present seed_eval_latencies.json with zero matched keys/buckets MUST fail closed (no vacuous pass).
    (seed_dir / "seed_eval_latencies.json").write_text(
        json.dumps(
            {"vllm/0.8/nvidia/sm_90/rmsnorm/deadbeefdeadbeef": {"num_tokens=99": 100.0}}
        ),
        encoding="utf-8",
    )
    rep_vacuous = fv.run_preflight_seed_bundle(
        seed_bundle_dir=seed_dir,
        input_dir=in_dir,
        executor=_seed_executor,
        dispatch_predicate_checker=lambda *_a: {
            "applicable_invocations": 1,
            "shape_mismatches": 0,
            "runtime_fallbacks": 0,
        },
    )
    assert rep_vacuous["status"] == "FAILED"
    assert "matched 0 verified keys/buckets" in rep_vacuous["error"]

    # 1c. Absent seed_eval_latencies.json marks latencyParitySkipped=True explicitly.
    (seed_dir / "seed_eval_latencies.json").unlink()
    rep_skipped = fv.run_preflight_seed_bundle(
        seed_bundle_dir=seed_dir,
        input_dir=in_dir,
        executor=_seed_executor,
        dispatch_predicate_checker=lambda *_a: {
            "applicable_invocations": 1,
            "shape_mismatches": 0,
            "runtime_fallbacks": 0,
        },
    )
    assert rep_skipped["status"] == "PASSED"
    assert rep_skipped["latencyParitySkipped"] is True

    # 1d. Manifest declaring seedEvalLatenciesSha256 when file is deleted MUST fail closed!
    manifest_p = seed_dir / "dispatch-manifest.json"
    orig_manifest_txt = manifest_p.read_text(encoding="utf-8")
    m_with_digest = json.loads(orig_manifest_txt)
    m_with_digest["seedEvalLatenciesSha256"] = "sha256:" + ("a" * 64)
    manifest_p.write_text(json.dumps(m_with_digest), encoding="utf-8")
    rep_missing_bound = fv.run_preflight_seed_bundle(
        seed_bundle_dir=seed_dir,
        input_dir=in_dir,
        executor=_seed_executor,
        dispatch_predicate_checker=lambda *_a: {
            "applicable_invocations": 1,
            "shape_mismatches": 0,
            "runtime_fallbacks": 0,
        },
    )
    assert rep_missing_bound["status"] == "FAILED"
    assert "seed_eval_latencies.json is missing" in rep_missing_bound["error"]
    manifest_p.write_text(orig_manifest_txt, encoding="utf-8")

    (seed_dir / "seed_eval_latencies.json").write_text(
        json.dumps({key: {"num_tokens=16": 103.0}}),
        encoding="utf-8",
    )

    # 2. Dispatch predicate mismatch fails closed with PREFLIGHT_DISPATCH_PREDICATE_MISMATCH.
    rep_bad_pred = fv.run_preflight_seed_bundle(
        seed_bundle_dir=seed_dir,
        input_dir=in_dir,
        executor=_seed_executor,
        dispatch_predicate_checker=lambda *_a: {
            "applicable_invocations": 0,
            "shape_mismatches": 2,
            "runtime_fallbacks": 0,
        },
    )
    assert rep_bad_pred["status"] == "FAILED"
    assert "PREFLIGHT_DISPATCH_PREDICATE_MISMATCH" in rep_bad_pred["error"]

    # 3. Cross-container latency drift > 5% fails closed with PREFLIGHT_RULER_DRIFT.
    (seed_dir / "seed_eval_latencies.json").write_text(
        json.dumps({key: {"num_tokens=16": 112.0}}),  # 12% > 5%
        encoding="utf-8",
    )
    rep_bad_drift = fv.run_preflight_seed_bundle(
        seed_bundle_dir=seed_dir,
        input_dir=in_dir,
        executor=_seed_executor,
        dispatch_predicate_checker=lambda *_a: {
            "applicable_invocations": 1,
            "shape_mismatches": 0,
            "runtime_fallbacks": 0,
        },
    )
    assert rep_bad_drift["status"] == "FAILED"
    assert "PREFLIGHT_RULER_DRIFT" in rep_bad_drift["error"]

    # 4. CLI --preflight-seed-bundle routes cleanly and exits 0 on PASSED / 1 on FAILED.
    monkeypatch.setattr(
        fv,
        "run_preflight_seed_bundle",
        lambda **_kw: {"status": "PASSED"},
    )
    assert (
        fv.main(
            [
                "--input-dir",
                str(in_dir),
                "--preflight-seed-bundle",
                str(seed_dir),
                "--report-path",
                str(report_path),
            ]
        )
        == 0
    )
    monkeypatch.setattr(
        fv,
        "run_preflight_seed_bundle",
        lambda **_kw: {"status": "FAILED", "error": "PREFLIGHT_RULER_DRIFT"},
    )
    assert (
        fv.main(
            [
                "--input-dir",
                str(in_dir),
                "--preflight-seed-bundle",
                str(seed_dir),
            ]
        )
        == 1
    )


def test_run_gpu_clock_wakeup_runs_untimed_warmup_before_boost_loop(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from types import SimpleNamespace

    from gpustack_engine_sentinel import forge_verifier as fv

    assert fv.DEFAULT_GPU_CLOCK_WAKEUP_MS == 150.0

    events: list[str] = []
    # Simulated clock: t_start=0.0, then 3 timed iterations reaching 150 ms.
    ticks = iter([0.0, 0.05, 0.10, 0.15, 0.15])

    def _clock() -> float:
        events.append("clock")
        return next(ticks, 0.15)

    def _matmul(a: Any, b: Any) -> tuple[Any, Any]:
        events.append("matmul")
        return (a, b)

    def _sync() -> None:
        events.append("sync")

    fake_torch = SimpleNamespace(
        float16="float16",
        ones=lambda shape, **_kw: shape,
        matmul=_matmul,
        cuda=SimpleNamespace(is_available=lambda: True, synchronize=_sync),
    )

    res = fv.run_gpu_clock_wakeup(
        fake_torch,
        device="cuda",
        clock_fn=_clock,
    )
    assert res["ran"] is True
    assert res["iterations"] == 3
    assert res["elapsed_ms"] == pytest.approx(150.0)
    # 1 untimed warmup matmul + sync must complete before the first clock read.
    first_clock_idx = events.index("clock")
    assert events[:first_clock_idx] == ["matmul", "sync"]
    assert events.count("matmul") == 4

    # If the untimed warmup consumes the remaining deadline, skip timed loop cleanly.
    mono_vals = iter([100.0, 101.0])
    monkeypatch.setattr(fv.time, "monotonic", lambda: next(mono_vals, 101.0))
    events.clear()
    res_expired = fv.run_gpu_clock_wakeup(
        fake_torch,
        device="cuda",
        deadline_monotonic=100.5,
        clock_fn=_clock,
    )
    assert res_expired == {"ran": True, "iterations": 0, "elapsed_ms": 0.0}
    assert events == ["matmul", "sync"]


def test_allocate_l2_flush_buffer_prefers_uint8_ones_and_fallbacks() -> None:
    from types import SimpleNamespace

    from gpustack_engine_sentinel import forge_verifier as fv

    # 1. Prefers uint8 ones sized to [256 MiB, 512 MiB] without calling randint.
    for arch, l2_bytes, expected_bytes in (
        ("gfx942:sramecc+:xnack-", 4 * 1024 * 1024, fv.DEFAULT_L2_FLUSH_MAX_BYTES),
        ("", 4 * 1024 * 1024, fv.DEFAULT_L2_FLUSH_MIN_BYTES),
    ):
        ones_calls: list[tuple[tuple[int, ...], Any, Any]] = []
        randint_calls: list[Any] = []
        props = SimpleNamespace(L2_cache_size=l2_bytes)
        if arch:
            props.gcnArchName = arch
        fake_torch = SimpleNamespace(
            version=SimpleNamespace(
                hip="10.1.0" if arch else None,
                cuda=None if arch else "12.9",
            ),
            uint8="uint8",
            int32="int32",
            ones=lambda shape, dtype=None, device=None, _calls=ones_calls: (
                _calls.append((shape, dtype, device)),
                SimpleNamespace(shape=shape, dtype=dtype, device=device),
            )[1],
            randint=lambda *a, _calls=randint_calls, **kw: _calls.append((a, kw)),
            cuda=SimpleNamespace(
                current_device=lambda: 0,
                get_device_properties=lambda _idx, _p=props: _p,
            ),
        )
        buf = fv._allocate_l2_flush_buffer(fake_torch, "cuda")
        assert buf is not None
        assert ones_calls == [((expected_bytes,), "uint8", "cuda")]
        assert randint_calls == []

    # 2. Falls back to empty(uint8).fill_(1) when ones is unavailable.
    fill_vals: list[int] = []
    empty_calls: list[tuple[tuple[int, ...], Any, Any]] = []

    class _FillableBuf:
        def __init__(self, shape: tuple[int, ...], dtype: Any, device: Any) -> None:
            self.shape = shape
            self.dtype = dtype
            self.device = device

        def fill_(self, val: int) -> None:
            fill_vals.append(val)

    torch_empty_u8 = SimpleNamespace(
        uint8="uint8",
        int32="int32",
        empty=lambda shape, dtype=None, device=None: (
            empty_calls.append((shape, dtype, device)),
            _FillableBuf(shape, dtype, device),
        )[1],
        randint=lambda *_a, **_kw: (_ for _ in ()).throw(
            AssertionError("randint must not be used when uint8 empty succeeds")
        ),
        cuda=SimpleNamespace(
            current_device=lambda: 0,
            get_device_properties=lambda _idx: SimpleNamespace(
                L2_cache_size=4 * 1024 * 1024
            ),
        ),
    )
    buf_u8 = fv._allocate_l2_flush_buffer(torch_empty_u8, "cuda")
    assert buf_u8 is not None
    assert empty_calls == [((fv.DEFAULT_L2_FLUSH_MIN_BYTES,), "uint8", "cuda")]
    assert fill_vals == [1]

    # 3. Falls back to int32 randint when uint8 is unavailable on a mock.
    i32_calls: list[tuple[tuple[int, ...], Any, Any]] = []
    torch_i32_only = SimpleNamespace(
        int32="int32",
        randint=lambda _lo, _hi, shape, dtype=None, device=None: (
            i32_calls.append((shape, dtype, device)),
            SimpleNamespace(shape=shape, dtype=dtype, device=device),
        )[1],
        cuda=SimpleNamespace(
            current_device=lambda: 0,
            get_device_properties=lambda _idx: SimpleNamespace(
                L2_cache_size=4 * 1024 * 1024
            ),
        ),
    )
    buf_i32 = fv._allocate_l2_flush_buffer(torch_i32_only, "cuda")
    assert buf_i32 is not None
    assert i32_calls == [((fv.DEFAULT_L2_FLUSH_MIN_BYTES // 4,), "int32", "cuda")]

    # 4. Returns None instead of calling empty(dtype=None) when both uint8 and int32 are absent.
    torch_no_dtypes = SimpleNamespace(
        empty=lambda *_a, **_kw: (_ for _ in ()).throw(
            AssertionError("empty must not be called with dtype=None")
        ),
        cuda=SimpleNamespace(
            current_device=lambda: 0,
            get_device_properties=lambda _idx: SimpleNamespace(
                L2_cache_size=4 * 1024 * 1024
            ),
        ),
    )
    assert fv._allocate_l2_flush_buffer(torch_no_dtypes, "cuda") is None


def test_measure_calibration_anchor_discards_warmup_call_and_emits_used_graph() -> None:
    import contextlib
    from types import SimpleNamespace

    from gpustack_engine_sentinel import forge_verifier as fv
    from gpustack_engine_sentinel.protocol import AMORTIZED_HOT_GRAPH_REPS

    class _AnchorTensor:
        _NEXT_PTR = 0x800000

        def __init__(self, shape: tuple[int, ...], dtype: Any = "bfloat16") -> None:
            self.shape = tuple(int(d) for d in shape)
            self.dtype = dtype
            self._ptr = _AnchorTensor._NEXT_PTR
            _AnchorTensor._NEXT_PTR += 0x10000

        def data_ptr(self) -> int:
            return self._ptr

        def stride(self) -> tuple[int, ...]:
            return (1,) * len(self.shape)

        def clone(self) -> _AnchorTensor:
            return _AnchorTensor(self.shape, self.dtype)

        def copy_(self, _src: _AnchorTensor) -> None:
            return None

    def _run_anchor_case(
        *, fail_graph_capture: bool
    ) -> tuple[dict[str, Any], list[int]]:
        # Three timers in order: cold_launch (1+9), hot_launch (1+9), bw_cold (1+7).
        # Make call 0 a tiny outlier (0.001 ms) and calls 1..4 vs 5..9 asymmetric so
        # failing to discard call 0 would change every median.
        per_timer_ms: list[list[float]] = [
            [0.001] + [0.010] * 4 + [0.020] * 5,
            [0.001 * AMORTIZED_HOT_GRAPH_REPS]
            + [0.002 * AMORTIZED_HOT_GRAPH_REPS] * 4
            + [0.004 * AMORTIZED_HOT_GRAPH_REPS] * 5,
            [0.001] + [0.040] * 3 + [0.050] * 4,
        ]
        timer_idx = [-1]
        call_counts = [0, 0, 0]
        event_owner: list[int] = []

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
        def _graph_ctx(_g: Any, stream: Any = None) -> Any:
            del stream
            if fail_graph_capture:
                raise RuntimeError("graph capture unsupported")
            yield

        class _FakeEvent:
            def __init__(self, enable_timing: bool = False) -> None:
                del enable_timing
                if len(event_owner) % 2 == 0:
                    timer_idx[0] += 1
                self._owner = timer_idx[0]
                event_owner.append(self._owner)

            def record(self, _stream: Any = None) -> None:
                return None

            def synchronize(self) -> None:
                return None

            def elapsed_time(self, _other: Any) -> float:
                idx = self._owner
                call_n = call_counts[idx]
                call_counts[idx] += 1
                return per_timer_ms[idx][call_n]

        fake_torch = SimpleNamespace(
            bfloat16="bfloat16",
            float16="float16",
            uint8="uint8",
            int64="int64",
            ones=lambda shape, dtype=None, device=None: _AnchorTensor(shape, dtype),
            mul=lambda a, _b: _AnchorTensor(a.shape, a.dtype),
            add=lambda a, _b: _AnchorTensor(a.shape, a.dtype),
            sum=lambda buf, dtype=None: buf,
            cuda=SimpleNamespace(
                is_available=lambda: True,
                current_device=lambda: 0,
                get_device_properties=lambda _idx: SimpleNamespace(
                    L2_cache_size=4 * 1024 * 1024
                ),
                synchronize=lambda: None,
                Event=_FakeEvent,
                Stream=_FakeStream,
                stream=_stream_ctx,
                CUDAGraph=_FakeGraph,
                graph=_graph_ctx,
            ),
        )
        res = fv.measure_calibration_anchor(fake_torch, device="cuda")
        return res, call_counts

    # 1. Graph capture succeeds: 1+9, 1+9, 1+7 calls; call 0 discarded; usedGraph=True.
    anchor_graph, counts_graph = _run_anchor_case(fail_graph_capture=False)
    assert anchor_graph["status"] == "ok"
    assert counts_graph == [10, 10, 8]
    assert anchor_graph["launchMicroAnchor"]["coldLatencyUs"] == pytest.approx(20.0)
    assert anchor_graph["launchMicroAnchor"]["hotLatencyUs"] == pytest.approx(4.0)
    assert anchor_graph["launchMicroAnchor"]["usedGraph"] is True
    assert anchor_graph["bandwidthAnchor"]["coldLatencyUs"] == pytest.approx(50.0)
    assert anchor_graph["bandwidthAnchor"]["usedGraph"] is True

    # 2. Graph capture fails cleanly -> eager fallback emits usedGraph=False.
    anchor_eager, counts_eager = _run_anchor_case(fail_graph_capture=True)
    assert anchor_eager["status"] == "ok"
    assert counts_eager == [10, 10, 8]
    assert anchor_eager["launchMicroAnchor"]["usedGraph"] is False
    assert anchor_eager["bandwidthAnchor"]["usedGraph"] is False


def test_capture_cuda_graph_entry_explicit_stream_and_rocm_safe_fallback() -> None:
    import contextlib
    import warnings
    from types import SimpleNamespace

    from gpustack_engine_sentinel import forge_verifier as fv

    class _MutTensor:
        def __init__(self, val: int) -> None:
            self.val = val
            self.copy_count = 0

        def clone(self) -> _MutTensor:
            return _MutTensor(self.val)

        def copy_(self, src: _MutTensor) -> None:
            self.val = src.val
            self.copy_count += 1

    class _FakeGraph:
        def replay(self) -> None:
            return None

    # 1. Uses graph_ctx(g, stream=timing_stream) directly when supported.
    graph_calls: list[Any] = []
    stream_ctx_entries = [0]
    sentinel_stream = SimpleNamespace(name="timing_stream")

    @contextlib.contextmanager
    def _stream_ctx() -> Any:
        stream_ctx_entries[0] += 1
        yield

    @contextlib.contextmanager
    def _graph_ctx_ok(_g: Any, stream: Any = None) -> Any:
        graph_calls.append(stream)
        yield

    fv._capture_cuda_graph_entry(
        torch_mod=SimpleNamespace(),
        fn=lambda x: x,
        args=[_MutTensor(7)],
        eff_mode=fv.TIMING_MODE_COLD_L2_GRAPH,
        eff_reps=1,
        has_mutable_inputs=False,
        check_empty_graph=False,
        graph_cls=_FakeGraph,
        graph_ctx=_graph_ctx_ok,
        cuda_sync=lambda: None,
        stream_ctx=_stream_ctx,
        record_event=lambda _fn: None,
        rec_start=lambda: None,
        rec_end=lambda: None,
        sync_end=lambda: None,
        elapsed_fn=lambda _ev: 0.01,
        end_ev=None,
        perf_counter=lambda: 0.0,
        timing_stream=sentinel_stream,
    )
    assert graph_calls == [sentinel_stream]
    # Only the pre-capture warmup entered stream_ctx (capture used explicit stream=).
    assert stream_ctx_entries[0] == 1

    # 2. Non-EMPTY_OR_DEGENERATE_GRAPH error falls back to stream_ctx + graph_ctx(g)
    #    after restoring mutable clean_args and syncing.
    fallback_events: list[str] = []
    seen_vals_at_capture: list[int] = []

    @contextlib.contextmanager
    def _stream_ctx_fb() -> Any:
        fallback_events.append("enter_stream_ctx")
        yield

    @contextlib.contextmanager
    def _graph_ctx_fb(_g: Any, **kwargs: Any) -> Any:
        if "stream" in kwargs:
            fallback_events.append("explicit_stream_attempt")
            raise RuntimeError("hipStreamBeginCapture unsupported with explicit stream")
        fallback_events.append("fallback_graph_ctx")
        yield

    def _mut_fn(t: _MutTensor) -> _MutTensor:
        seen_vals_at_capture.append(t.val)
        t.val += 1
        return t

    _g, static_args, *_rest = fv._capture_cuda_graph_entry(
        torch_mod=SimpleNamespace(),
        fn=_mut_fn,
        args=[_MutTensor(10)],
        eff_mode=fv.TIMING_MODE_COLD_L2_GRAPH,
        eff_reps=1,
        has_mutable_inputs=True,
        check_empty_graph=False,
        graph_cls=_FakeGraph,
        graph_ctx=_graph_ctx_fb,
        cuda_sync=lambda: fallback_events.append("cuda_sync"),
        stream_ctx=_stream_ctx_fb,
        record_event=lambda _fn: None,
        rec_start=lambda: None,
        rec_end=lambda: None,
        sync_end=lambda: None,
        elapsed_fn=lambda _ev: 0.01,
        end_ev=None,
        perf_counter=lambda: 0.0,
        timing_stream=sentinel_stream,
    )
    assert fallback_events == [
        "cuda_sync",
        "enter_stream_ctx",
        "cuda_sync",
        "cuda_sync",
        "explicit_stream_attempt",
        "cuda_sync",
        "enter_stream_ctx",
        "fallback_graph_ctx",
        "cuda_sync",
    ]
    # Both warmup and fallback capture observed the clean initial value 10.
    assert seen_vals_at_capture == [10, 10]
    assert static_args[0].copy_count == 2

    # 3. EMPTY_OR_DEGENERATE_GRAPH propagates immediately without fallback.
    empty_calls: list[Any] = []

    @contextlib.contextmanager
    def _graph_ctx_empty(_g: Any, **kwargs: Any) -> Any:
        empty_calls.append(kwargs.get("stream"))
        warnings.warn("The CUDA Graph is empty.", UserWarning, stacklevel=2)
        yield

    with pytest.raises(RuntimeError, match="EMPTY_OR_DEGENERATE_GRAPH"):
        fv._capture_cuda_graph_entry(
            torch_mod=SimpleNamespace(),
            fn=lambda x: x,
            args=[_MutTensor(1)],
            eff_mode=fv.TIMING_MODE_COLD_L2_GRAPH,
            eff_reps=1,
            has_mutable_inputs=False,
            check_empty_graph=False,
            graph_cls=_FakeGraph,
            graph_ctx=_graph_ctx_empty,
            cuda_sync=lambda: None,
            stream_ctx=_stream_ctx,
            record_event=lambda _fn: None,
            rec_start=lambda: None,
            rec_end=lambda: None,
            sync_end=lambda: None,
            elapsed_fn=lambda _ev: 0.01,
            end_ev=None,
            perf_counter=lambda: 0.0,
            timing_stream=sentinel_stream,
        )
    assert empty_calls == [sentinel_stream]

    # 4. timing_stream=None keeps backward-compatible stream_ctx + graph_ctx(g) path.
    compat_calls: list[dict[str, Any]] = []

    @contextlib.contextmanager
    def _graph_ctx_compat(_g: Any, **kwargs: Any) -> Any:
        compat_calls.append(dict(kwargs))
        yield

    fv._capture_cuda_graph_entry(
        torch_mod=SimpleNamespace(),
        fn=lambda x: x,
        args=[_MutTensor(3)],
        eff_mode=fv.TIMING_MODE_COLD_L2_GRAPH,
        eff_reps=1,
        has_mutable_inputs=False,
        check_empty_graph=False,
        graph_cls=_FakeGraph,
        graph_ctx=_graph_ctx_compat,
        cuda_sync=lambda: None,
        stream_ctx=_stream_ctx,
        record_event=lambda _fn: None,
        rec_start=lambda: None,
        rec_end=lambda: None,
        sync_end=lambda: None,
        elapsed_fn=lambda _ev: 0.01,
        end_ev=None,
        perf_counter=lambda: 0.0,
    )
    assert compat_calls == [{}]


def test_probed_traffic_mass_coverage_blocks_round8a_gen3_blindspot(
    tmp_path: Path,
) -> None:
    from types import SimpleNamespace

    from gpustack_engine_sentinel import forge_verifier as fv
    from gpustack_engine_sentinel.device_launcher import LaunchBucket

    # 1. Exact Round 8A Gen-3 reproduction: coveredTokenRanges [[8,16],[32,56]] covers 0%
    # of live traffic at t=4 (call_count=384, observed_duration_us=36810.0).
    r8a_workloads = [
        {"axes": {"num_tokens": 4}, "call_count": 384, "observed_duration_us": 36810.0},
        {"axes": {"num_tokens": 8}, "call_count": 0, "observed_duration_us": 0.0},
        {"axes": {"num_tokens": 16}, "call_count": 0, "observed_duration_us": 0.0},
        {"axes": {"num_tokens": 32}, "call_count": 0, "observed_duration_us": 0.0},
        {"axes": {"num_tokens": 56}, "call_count": 0, "observed_duration_us": 0.0},
    ]
    with pytest.raises(RuntimeError, match="TRAFFIC_MASS_BLINDSPOT"):
        fv._enforce_probed_traffic_mass_coverage(
            r8a_workloads,
            covered_token_ranges=[(8, 16), (32, 56)],
            op_family="moe_grouped_gemm",
        )

    # LaunchTable alone (device_aot) covering [8,16],[32,56] also fails closed.
    lt_r8a = SimpleNamespace(
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=8,
                max_inclusive=16,
                kernel_symbol="k_8_16",
                grid_expr=("1", "1", "1"),
                block_dims=(64, 1, 1),
            ),
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=32,
                max_inclusive=56,
                kernel_symbol="k_32_56",
                grid_expr=("1", "1", "1"),
                block_dims=(64, 1, 1),
            ),
        ),
        select_bucket_index=lambda v: (
            0 if 8 <= v <= 16 else (1 if 32 <= v <= 56 else None)
        ),
    )
    with pytest.raises(RuntimeError, match="TRAFFIC_MASS_BLINDSPOT"):
        fv._enforce_probed_traffic_mass_coverage(
            r8a_workloads,
            launch_table=lt_r8a,
            op_family="moe_grouped_gemm",
        )

    # 2. Observed-duration-only live bucket (call_count=0, observed_duration_us > 0) triggers gate.
    dur_only_workloads = [
        {"axes": {"num_tokens": 4}, "call_count": 0, "observed_duration_us": 12000.0},
        {"axes": {"num_tokens": 16}, "call_count": 0, "observed_duration_us": 0.0},
    ]
    with pytest.raises(RuntimeError, match="TRAFFIC_MASS_BLINDSPOT"):
        fv._enforce_probed_traffic_mass_coverage(
            dur_only_workloads,
            covered_token_ranges=[(8, 16)],
        )

    # 3. Exact 50/50 2-bucket tie passes Clauses C1 and C2 cleanly.
    tie_res = fv._enforce_probed_traffic_mass_coverage(
        [
            {"axes": {"num_tokens": 1}, "call_count": 50},
            {"axes": {"num_tokens": 64}, "call_count": 50},
        ],
        covered_token_ranges=[(1, 1)],
    )
    assert tie_res["passed"] is True
    assert tie_res["covered_call_mass_ratio"] == pytest.approx(0.5)

    # 3b. Duplicate rows mapping to the same token bucket aggregate before C1 dominance check
    # (60% covered at t=4 split 30+30 vs 40% uncovered at t=16 -> passes!), while a genuine
    # 3-bucket C1 violation (t=1:30, t=4:30 covered vs t=16:40 uncovered) still fails closed.
    split_bucket_res = fv._enforce_probed_traffic_mass_coverage(
        [
            {"axes": {"num_tokens": 4}, "call_count": 30},
            {"axes": {"num_tokens": 4}, "call_count": 30},
            {"axes": {"num_tokens": 16}, "call_count": 40},
        ],
        covered_token_ranges=[(1, 8)],
    )
    assert split_bucket_res["passed"] is True
    assert split_bucket_res["covered_call_mass_ratio"] == pytest.approx(0.6)
    with pytest.raises(RuntimeError, match="DOMINANT_BUCKET_UNCOVERED"):
        fv._enforce_probed_traffic_mass_coverage(
            [
                {"axes": {"num_tokens": 1}, "call_count": 30},
                {"axes": {"num_tokens": 4}, "call_count": 30},
                {"axes": {"num_tokens": 16}, "call_count": 40},
            ],
            covered_token_ranges=[(1, 8)],
        )

    # 4. dense_gemv scopes D_op to rooflineMaxSearchTokens so prefill M=1024 does not block [1, 16].
    gemv_res = fv._enforce_probed_traffic_mass_coverage(
        [
            {"axes": {"num_tokens": 4}, "call_count": 100},
            {"axes": {"num_tokens": 1024}, "call_count": 500},
        ],
        covered_token_ranges=[(1, 16)],
        op_family="dense_gemv",
        capture_unit={"executionRegime": {"rooflineMaxSearchTokens": 16}},
    )
    assert gemv_res["passed"] is True
    assert gemv_res["covered_call_mass_ratio"] == pytest.approx(1.0)

    # 5. Pure synthetic workloads fall back cleanly without false rejection.
    synth_res = fv._enforce_probed_traffic_mass_coverage(
        [
            {"axes": {"num_tokens": 4}, "call_count": 0},
            {"axes": {"num_tokens": 16}, "call_count": 0},
        ],
        covered_token_ranges=[(8, 16)],
    )
    assert synth_res["passed"] is True
    assert synth_res["weight_basis"] == "uniform_fallback"

    # 6. verify_forge_output rejects TRAFFIC_MASS_BLINDSPOT BEFORE invoking executor.
    in_dir, out_dir, rep_path, _key = _build_forge_dirs(
        tmp_path / "r8a_verify_entry", min_speedup_ratio=1.05
    )
    wl_files = list((in_dir / "workloads").glob("*.jsonl"))
    assert len(wl_files) == 1
    def_name = wl_files[0].stem
    wl_files[0].write_text(
        "\n".join(json.dumps({"definition": def_name, **row}) for row in r8a_workloads)
        + "\n",
        encoding="utf-8",
    )
    manifest_p = out_dir / "dispatch-manifest.json"
    manifest = json.loads(manifest_p.read_text(encoding="utf-8"))
    manifest["entries"][0]["coveredTokenRanges"] = [
        {"minInclusive": 8, "maxInclusive": 16},
        {"minInclusive": 32, "maxInclusive": 56},
    ]
    manifest["entries"][0]["maxApplicableTokens"] = 56
    manifest_p.write_text(json.dumps(manifest), encoding="utf-8")

    exec_called = False

    def _should_not_run(*_a: Any, **_kw: Any) -> dict[str, Any]:
        nonlocal exec_called
        exec_called = True
        return {}

    res = fv.verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
        executor=_should_not_run,
    )
    assert res.overall_status == "FAILED"
    assert exec_called is False
    assert "TRAFFIC_MASS_BLINDSPOT" in (res.entries[0].get("reason") or "")
    assert (
        fv._is_security_or_confinement_failure(res.entries[0].get("reason") or "")
        is False
    )


def test_verify_plugin_dispatch_dry_run_admissibility_and_legacy_fallback(
    tmp_path: Path,
) -> None:
    from gpustack_engine_sentinel import forge_verifier as fv
    from gpustack_engine_sentinel.plugin_host import LoadedEnginePlugin
    from gpustack_engine_sentinel.protocol import FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION

    in_dir, out_dir, rep_path, _key = _build_forge_dirs(
        tmp_path / "admiss_dry_run", min_speedup_ratio=1.05
    )
    # Attach modelProfile to forge-request.json to verify full forwarding.
    req_path = in_dir / "forge-request.json"
    req_obj = json.loads(req_path.read_text(encoding="utf-8"))
    req_obj["modelProfile"] = {
        "modelClass": "Qwen3MoeForCausalLM",
        "pluginExtensions": {
            "compilerState": {
                "torchCompileEnabled": True,
                "inductorEnabled": True,
                "graphCaptureMode": "FULL_AND_PIECEWISE",
            }
        },
    }
    req_path.write_text(json.dumps(req_obj), encoding="utf-8")

    # Populate workloads with live call_count so unfiltered workloads are verified.
    wl_files = list((in_dir / "workloads").glob("*.jsonl"))
    def_name = wl_files[0].stem
    wl_rows = [
        {
            "definition": def_name,
            "axes": {"num_tokens": 4},
            "call_count": 384,
            "observed_duration_us": 36810.0,
        },
        {
            "definition": def_name,
            "axes": {"num_tokens": 16},
            "call_count": 0,
            "observed_duration_us": 0.0,
        },
    ]
    wl_files[0].write_text(
        "\n".join(json.dumps(r) for r in wl_rows) + "\n", encoding="utf-8"
    )

    captured_calls: list[dict[str, Any]] = []

    def _make_plugin(
        *,
        verify_fn: Any = None,
        install_fn: Any = None,
    ) -> LoadedEnginePlugin:
        return LoadedEnginePlugin(
            plugin_dir=tmp_path,
            protocol_version=FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
            entrypoint="mock_plugin.entry",
            manifest={},
            discover_and_probe=lambda *_a, **_kw: {},
            build_stock_callable=lambda *_a, **_kw: lambda *x: x,
            generate_inputs=lambda *_a, **_kw: ((), {}),
            install_dispatch=install_fn
            or (lambda _ctx, _m, _a: {"applicable_invocations": 1}),
            verify_dispatch_admissibility=verify_fn,
        )

    def _passing_executor(*_a: Any, **_kw: Any) -> dict[str, Any]:
        return {
            "status": "PASSED",
            "correctness": {
                "allclose_passed": True,
                "max_abs_error": 1e-4,
                "max_relative_error": 1e-4,
            },
            "performance": {
                "speedup_factor": 1.25,
                "latency_ms": 0.080,
                "reference_latency_ms": 0.100,
                "engine_baseline_source": "engine_native",
                "bucket_medians": [
                    {"bucket": "num_tokens=4", "ref_us": 100.0, "cand_us": 80.0}
                ],
            },
        }

    # 1. Round 8A Gen-8: verify_dispatch_admissibility rejects compiler_fusion_preserved fail-closed.
    def _reject_compiler_fusion(
        manifest: Any,
        *,
        capture_units: Any = (),
        workloads: Any = (),
        definitions: Any = (),
        model_profile: Any = None,
        bundle_root: Any = None,
        launcher_adapter: Any = None,
    ) -> dict[str, Any]:
        captured_calls.append(
            {
                "manifest": manifest,
                "capture_units": list(capture_units),
                "workloads": list(workloads),
                "definitions": list(definitions),
                "model_profile": model_profile,
                "bundle_root": bundle_root,
                "launcher_adapter": launcher_adapter,
            }
        )
        return {
            "admissible": False,
            "blocking_reason_code": "ADMISSIBILITY_COMPILER_FUSION_PRESERVED",
            "applicable_invocations": 0,
            "runtime_fallbacks": 0,
            "traffic_mass_ok": True,
            "reason": "guard_miss:fused_add_rmsnorm:compiler_fusion_preserved",
        }

    exec_ran = False

    def _exec_track(*a: Any, **kw: Any) -> dict[str, Any]:
        nonlocal exec_ran
        exec_ran = True
        return _passing_executor(*a, **kw)

    res_blocked = fv.verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
        executor=_exec_track,
        engine_plugin=_make_plugin(verify_fn=_reject_compiler_fusion),
    )
    assert res_blocked.overall_status == "FAILED"
    assert exec_ran is False
    reason = res_blocked.entries[0].get("reason") or ""
    assert "ADMISSIBILITY_COMPILER_FUSION_PRESERVED" in reason
    assert "compiler_fusion_preserved" in reason
    assert fv._is_security_or_confinement_failure(reason) is False
    assert len(captured_calls) == 1
    assert len(captured_calls[0]["workloads"]) == 2
    assert len(captured_calls[0]["definitions"]) >= 1
    assert captured_calls[0]["model_profile"]["modelClass"] == "Qwen3MoeForCausalLM"
    assert captured_calls[0]["bundle_root"] == out_dir
    assert captured_calls[0]["launcher_adapter"] is not None

    # 2. verify_dispatch_admissibility returning admissible=True passes cleanly AND
    # nested manifest mutations inside the plugin do not leak into the caller's manifest.
    def _mutating_admissible(manifest: Any, **kw: Any) -> dict[str, Any]:
        manifest["compatibility"]["engine"] = "mutated_engine"
        manifest["entries"][0]["localKernelKey"] = "mutated_key"
        if kw.get("model_profile") is not None:
            kw["model_profile"]["modelClass"] = "MutatedModel"
        return {
            "admissible": True,
            "applicable_invocations": 2,
            "shape_mismatches": 0,
            "runtime_fallbacks": 0,
            "traffic_mass_ok": True,
        }

    res_ok = fv.verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
        executor=_passing_executor,
        engine_plugin=_make_plugin(verify_fn=_mutating_admissible),
    )
    assert res_ok.overall_status == "PASSED"
    assert res_ok.entries[0]["localKernelKey"] != "mutated_key"

    # 3. verify_dispatch_admissibility failing via traffic_mass_ok=False or applicable=0 fails closed.
    res_zero = fv.verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
        executor=_passing_executor,
        engine_plugin=_make_plugin(
            verify_fn=lambda _m, **_kw: {
                "admissible": True,
                "applicable_invocations": 0,
                "traffic_mass_ok": False,
            }
        ),
    )
    assert res_zero.overall_status == "FAILED"
    assert "TRAFFIC_MASS_BLINDSPOT" in (res_zero.entries[0].get("reason") or "")

    # 4. run_preflight_seed_bundle also fails closed via verify_dispatch_admissibility.
    preflight_rep = fv.run_preflight_seed_bundle(
        seed_bundle_dir=out_dir,
        input_dir=in_dir,
        executor=_passing_executor,
        engine_plugin=_make_plugin(verify_fn=_reject_compiler_fusion),
    )
    assert preflight_rep["status"] == "FAILED"
    assert "ADMISSIBILITY_COMPILER_FUSION_PRESERVED" in (
        preflight_rep.get("error") or ""
    )

    # 5. Legacy fallback when verify_dispatch_admissibility is None invokes install_dispatch
    # AND enforces _enforce_probed_traffic_mass_coverage.
    install_called = False

    def _legacy_install(_ctx: Any, _manifest: Any, _adapter: Any) -> dict[str, int]:
        nonlocal install_called
        install_called = True
        return {
            "applicable_invocations": 2,
            "shape_mismatches": 0,
            "runtime_fallbacks": 0,
        }

    legacy_plugin = _make_plugin(verify_fn=None, install_fn=_legacy_install)
    manifest = json.loads(
        (out_dir / "dispatch-manifest.json").read_text(encoding="utf-8")
    )
    dry_legacy_ok = fv._verify_plugin_dispatch_dry_run(
        out_dir,
        manifest["entries"][0],
        None,
        wl_rows,
        legacy_plugin,
        manifest_compat=manifest["compatibility"],
        max_workspace_bytes=64 * 1024 * 1024,
    )
    assert install_called is True
    assert dry_legacy_ok["passed"] is True
    assert dry_legacy_ok["applicable_invocations"] == 2

    # Legacy fallback still catches Round 8A Gen-3 TRAFFIC_MASS_BLINDSPOT before install_dispatch!
    blindspot_entry = dict(manifest["entries"][0])
    blindspot_entry["coveredTokenRanges"] = [{"minInclusive": 8, "maxInclusive": 16}]
    blindspot_entry["maxApplicableTokens"] = 16
    dry_legacy_blocked = fv._verify_plugin_dispatch_dry_run(
        out_dir,
        blindspot_entry,
        None,
        wl_rows,
        legacy_plugin,
        manifest_compat=manifest["compatibility"],
        max_workspace_bytes=64 * 1024 * 1024,
    )
    assert dry_legacy_blocked["passed"] is False
    assert dry_legacy_blocked["traffic_mass_ok"] is False
    assert dry_legacy_blocked["traffic_mass_blindspot"] is True
    assert "TRAFFIC_MASS_BLINDSPOT" in dry_legacy_blocked["reason"]


def test_hot_l2_bench_excludes_timer_teardown_and_clear_timers_reclaims_graphs(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    import contextlib
    import gc as gc_mod
    import threading
    from types import SimpleNamespace

    from gpustack_engine_sentinel import forge_verifier as fv

    live_graphs: set[int] = set()
    max_live_graphs = [0]
    next_gid = [1]
    events: list[str] = []

    class _TrackedGraph:
        def __init__(self) -> None:
            self._gid = next_gid[0]
            next_gid[0] += 1
            live_graphs.add(self._gid)
            max_live_graphs[0] = max(max_live_graphs[0], len(live_graphs))

        def __del__(self) -> None:
            live_graphs.discard(self._gid)
            events.append("graph_del")

        def replay(self) -> None:
            return None

    @contextlib.contextmanager
    def _graph_ctx(_g: Any, stream: Any = None) -> Any:
        del stream
        yield

    class _FakeEvent:
        def __init__(self, enable_timing: bool = False) -> None:
            del enable_timing

        def record(self, _stream: Any = None) -> None:
            return None

        def synchronize(self) -> None:
            return None

        def elapsed_time(self, _other: Any) -> float:
            return 0.06

    class _MiniTensor:
        def __init__(self, shape: tuple[int, ...], tag: str = "in") -> None:
            self.shape = shape
            self.dtype = "uint8" if tag != "in" else "float32"
            self.tag = tag

        def stride(self) -> tuple[int, ...]:
            return (1,)

        def clone(self) -> _MiniTensor:
            return _MiniTensor(self.shape, self.tag)

        def copy_(self, _src: Any) -> None:
            return None

        def detach(self) -> _MiniTensor:
            return self

        def cpu(self) -> _MiniTensor:
            return self

    sum_tags: list[str] = []

    def _fake_ones(
        shape: tuple[int, ...], dtype: Any = None, device: Any = None
    ) -> Any:
        del dtype, device
        tag = "hot_lead" if shape == (fv.HOT_L2_STREAM_LEAD_BYTES,) else "l2_flush"
        return _MiniTensor(shape, tag=tag)

    def _fake_sum(buf: Any, dtype: Any = None) -> Any:
        del dtype
        sum_tags.append(getattr(buf, "tag", "unknown"))
        return buf

    sync_calls = [0]

    def _fake_sync() -> None:
        sync_calls[0] += 1
        events.append("cuda_sync")

    fake_torch = SimpleNamespace(
        version=SimpleNamespace(hip="10.1.0", cuda=None),
        uint8="uint8",
        int32="int32",
        int64="int64",
        ones=_fake_ones,
        sum=_fake_sum,
        cuda=SimpleNamespace(
            is_available=lambda: True,
            current_device=lambda: 0,
            get_device_properties=lambda _idx: SimpleNamespace(
                L2_cache_size=4 * 1024 * 1024, gcnArchName="gfx942"
            ),
            synchronize=_fake_sync,
            Event=_FakeEvent,
            CUDAGraph=_TrackedGraph,
            graph=_graph_ctx,
        ),
    )

    real_gc_collect = gc_mod.collect

    def _spy_gc_collect(*args: Any, **kwargs: Any) -> int:
        events.append("gc_collect")
        return real_gc_collect(*args, **kwargs)

    real_write_json_line = fv._write_json_line

    def _spy_write_json_line(fd: int, payload: dict[str, Any], **kwargs: Any) -> None:
        if "samples" in payload:
            events.append(f"write_bench:{payload.get('mode')}")
        elif payload.get("req_id", "").startswith("r-clear_timers"):
            events.append("write_clear_timers")
        real_write_json_line(fd, payload, **kwargs)

    monkeypatch.setitem(sys.modules, "torch", fake_torch)
    monkeypatch.setattr(fv.gc, "collect", _spy_gc_collect)
    monkeypatch.setattr(fv, "_write_json_line", _spy_write_json_line)
    monkeypatch.setattr(
        fv,
        "_load_tensor_payload",
        lambda _t, p, **_kw: [_MiniTensor((int(Path(p).stem.split("_")[1]) + 1,))],
    )
    monkeypatch.setattr(fv, "_save_tensor_payload", lambda *_a, **_kw: None)

    cmd_r, cmd_w = os.pipe()
    ack_r, ack_w = os.pipe()
    exc_box: list[BaseException] = []

    def _worker() -> None:
        close_pipes = None
        try:
            _spec, _tmod, run_loop, close_pipes = fv._prepare_child_rpc_session(
                (cmd_r, ack_w)
            )
            run_loop(lambda x: x)
        except BaseException as exc:
            exc_box.append(exc)
        finally:
            if close_pipes is not None:
                close_pipes()

    t = threading.Thread(target=_worker, daemon=True)
    t.start()
    reader = fv._PipeLineReader(ack_r)

    def _rpc(msg: dict[str, Any]) -> dict[str, Any]:
        req_id = f"r-{msg.get('op', 'init')}-{msg.get('workload', '')}"
        real_write_json_line(cmd_w, dict(msg, req_id=req_id))
        resp = json.loads(reader.read_line())
        assert resp["ok"] is True and resp["req_id"] == req_id
        return resp

    try:
        _rpc(
            {
                "artifact_format": "python_source",
                "library_path": str(tmp_path / "c.py"),
                "entrypoint": "run",
                "op_family": "rmsnorm",
                "timing_mode": fv.TIMING_MODE_COLD_L2_GRAPH,
                "graph_reps": 1,
                "mutable": False,
            }
        )
        for wl_idx in range(2):
            in_p = str(tmp_path / f"wl_{wl_idx}.bin")
            out_p = str(tmp_path / f"out_{wl_idx}.bin")
            _rpc({"op": "prepare_bench", "workload": wl_idx, "input_paths": [in_p]})
            _rpc(
                {
                    "op": "calibrate_overhead",
                    "workload": wl_idx,
                    "iters": 1,
                    "mode": fv.TIMING_MODE_COLD_L2_GRAPH,
                    "mutable": False,
                }
            )
            _rpc(
                {
                    "op": "bench",
                    "workload": wl_idx,
                    "iters": 1,
                    "capture_iter": 0,
                    "mode": fv.TIMING_MODE_COLD_L2_GRAPH,
                    "graph_reps": 1,
                    "mutable": False,
                }
            )
            _rpc({"op": "save_captured", "workload": wl_idx, "output_path": out_p})
            assert len(live_graphs) == 0

            # Now run hot_l2_graph: bench must NOT tear down timers before responding.
            _rpc(
                {
                    "op": "prepare_bench",
                    "workload": wl_idx,
                    "input_paths": [in_p],
                    "capture_iter": 0,
                    "mode": fv.TIMING_MODE_HOT_L2_GRAPH,
                }
            )
            sum_tags.clear()
            _rpc(
                {
                    "op": "calibrate_overhead",
                    "workload": wl_idx,
                    "iters": 1,
                    "mode": fv.TIMING_MODE_HOT_L2_GRAPH,
                    "mutable": False,
                }
            )
            assert sum_tags == ["hot_lead"]

            events.clear()
            _rpc(
                {
                    "op": "bench",
                    "workload": wl_idx,
                    "iters": 1,
                    "capture_iter": -1,
                    "mode": fv.TIMING_MODE_HOT_L2_GRAPH,
                    "graph_reps": fv.AMORTIZED_HOT_GRAPH_REPS,
                    "mutable": False,
                }
            )
            assert "write_bench:hot_l2_graph" in events
            assert "gc_collect" not in events
            assert "graph_del" not in events
            assert len(live_graphs) == 1

            # Explicit clear_timers RPC tears down the graph and runs gc.collect() + sync.
            events.clear()
            _rpc({"op": "clear_timers"})
            assert len(live_graphs) == 0
            assert "gc_collect" in events
            assert "graph_del" in events
            assert "cuda_sync" in events
            assert events.index("gc_collect") < events.index("write_clear_timers")
            assert events.index("cuda_sync") < events.index("write_clear_timers")

        real_write_json_line(cmd_w, {"op": "quit", "req_id": "q"})
    finally:
        with contextlib.suppress(OSError):
            os.close(cmd_w)
        with contextlib.suppress(OSError):
            os.close(ack_r)
        t.join(timeout=5.0)

    assert not exc_box, f"child failed: {exc_box[0]!r}"
    assert max_live_graphs[0] == 1


def test_execute_child_calibrate_overhead_hot_l2_graph_lead_buf_and_sync(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    from types import SimpleNamespace

    from gpustack_engine_sentinel import forge_verifier as fv

    reduced_bufs: list[str] = []
    sync_count = [0]
    reset_calls = [0]

    monkeypatch.setattr(
        fv,
        "_reset_persisting_l2_cache",
        lambda _t: reset_calls.__setitem__(0, reset_calls[0] + 1),
    )

    spy_torch = SimpleNamespace(
        int64="int64",
        sum=lambda buf, dtype=None: (reduced_bufs.append(buf), buf),
    )
    batches = [["batch_item"] for _ in range(5)]

    fv._execute_child_calibrate_overhead(
        spy_torch,
        batches,
        iters=5,
        mode=fv.TIMING_MODE_HOT_L2_GRAPH,
        mutable=False,
        l2_flush_buf="cold_buf",
        hot_lead_buf="hot_lead_buf",
        cuda_sync=lambda: sync_count.__setitem__(0, sync_count[0] + 1),
        is_rocm=True,
    )
    assert reduced_bufs == ["hot_lead_buf"] * 5
    assert sync_count[0] == 5
    assert reset_calls[0] == 0

    # When hot_lead_buf is None, still runs per-iter cuda_sync without reducing cold_buf.
    reduced_bufs.clear()
    sync_count[0] = 0
    fv._execute_child_calibrate_overhead(
        spy_torch,
        batches,
        iters=3,
        mode=fv.TIMING_MODE_HOT_L2_GRAPH,
        mutable=False,
        l2_flush_buf="cold_buf",
        hot_lead_buf=None,
        cuda_sync=lambda: sync_count.__setitem__(0, sync_count[0] + 1),
        is_rocm=False,
    )
    assert reduced_bufs == []
    assert sync_count[0] == 3
    assert reset_calls[0] == 0


@pytest.mark.parametrize("is_rocm", [False, True])
def test_dual_hot_l2_bench_calibrates_overhead_and_preserves_cheating_guard(
    tmp_path: Path, is_rocm: bool
) -> None:
    from gpustack_engine_sentinel import forge_verifier as fv

    bench_iters = 10
    in_paths = [tmp_path / f"in_{i}.bin" for i in range(bench_iters)]
    # 3 us rmsnorm * 20 reps * 10 iters = 0.6 ms total GPU execution time.
    fast_samples = [0.003] * bench_iters

    # 1. Valid fast kernel with 25 ms calibrated hot_lead_buf + sync overhead passes.
    now_s = [0.0]
    seen_ops: list[dict[str, Any]] = []

    def _valid_rpc(msg: dict[str, Any]) -> dict[str, Any]:
        seen_ops.append(dict(msg))
        op = msg["op"]
        if op == "calibrate_overhead":
            now_s[0] += 0.025  # 25.0 ms lead-buffer + sync overhead
            return {"ok": True}
        if op == "bench":
            now_s[0] += 0.0256  # 25.0 ms overhead + 0.6 ms GPU execution
            return {
                "ok": True,
                "samples": fast_samples,
                "host_enqueue_ms": [0.001] * bench_iters,
                "mode": fv.TIMING_MODE_HOT_L2_GRAPH,
                "graph_reps": fv.AMORTIZED_HOT_GRAPH_REPS,
            }
        return {"ok": True}

    ref_hot, cand_hot = fv._run_dual_hot_l2_bench_for_workload(
        wl_idx=0,
        bench_in_paths=in_paths,
        bench_iters=bench_iters,
        ping_ms=0.2,
        is_rocm=is_rocm,
        cuda_sync=lambda: None,
        perf_counter=lambda: now_s[0],
        rpc=_valid_rpc,
        prepare_hot_ref_bench=lambda _wl: [0.004] * bench_iters,
    )
    assert ref_hot == [0.004] * bench_iters
    assert cand_hot == fast_samples
    assert [m["op"] for m in seen_ops] == [
        "prepare_bench",
        "calibrate_overhead",
        "bench",
        "clear_timers",
    ]
    cal_msg = seen_ops[1]
    assert cal_msg["mode"] == fv.TIMING_MODE_HOT_L2_GRAPH
    assert cal_msg["mutable"] is False
    assert cal_msg["iters"] == bench_iters

    # 2. Cheating child sleeping 60 ms outside 2 ms calibrated overhead is still rejected,
    # and clear_timers still runs in finally:.
    cheat_now_s = [0.0]
    cheat_ops: list[str] = []

    def _cheating_rpc(msg: dict[str, Any]) -> dict[str, Any]:
        op = str(msg["op"])
        cheat_ops.append(op)
        if op == "calibrate_overhead":
            cheat_now_s[0] += 0.002  # 2.0 ms calibrated overhead
            return {"ok": True}
        if op == "bench":
            cheat_now_s[0] += 0.062  # 60.0 ms unaccounted wall-clock
            return {
                "ok": True,
                "samples": fast_samples,
                "host_enqueue_ms": [0.001] * bench_iters,
                "mode": fv.TIMING_MODE_HOT_L2_GRAPH,
                "graph_reps": fv.AMORTIZED_HOT_GRAPH_REPS,
            }
        return {"ok": True}

    with pytest.raises(
        RuntimeError,
        match="RUNTIME_ERROR: candidate reported timing inconsistent with parent wall-clock",
    ):
        fv._run_dual_hot_l2_bench_for_workload(
            wl_idx=0,
            bench_in_paths=in_paths,
            bench_iters=bench_iters,
            ping_ms=0.2,
            is_rocm=is_rocm,
            cuda_sync=lambda: None,
            perf_counter=lambda: cheat_now_s[0],
            rpc=_cheating_rpc,
            prepare_hot_ref_bench=lambda _wl: [0.004] * bench_iters,
        )
    assert cheat_ops == [
        "prepare_bench",
        "calibrate_overhead",
        "bench",
        "prepare_bench",
        "calibrate_overhead",
        "bench",
        "clear_timers",
    ]


def test_dual_hot_l2_bench_retries_transient_jitter_and_preserves_crash_error(
    tmp_path: Path,
) -> None:
    from gpustack_engine_sentinel import forge_verifier as fv

    bench_iters = 10
    in_paths = [tmp_path / f"in_{i}.bin" for i in range(bench_iters)]
    fast_samples = [0.003] * bench_iters

    # 1. Transient wall-clock jitter on attempt 0 retries cleanly and succeeds on attempt 1.
    now_s = [0.0]
    bench_calls = [0]
    ref_calls = [0]
    ops: list[str] = []

    def _jitter_rpc(msg: dict[str, Any]) -> dict[str, Any]:
        op = str(msg["op"])
        ops.append(op)
        if op == "calibrate_overhead":
            now_s[0] += 0.002
            return {"ok": True}
        if op == "bench":
            bench_calls[0] += 1
            # Attempt 0 suffers a 55 ms transient host pause; attempt 1 is clean (2.7 ms).
            now_s[0] += 0.055 if bench_calls[0] == 1 else 0.0027
            return {
                "ok": True,
                "samples": fast_samples,
                "host_enqueue_ms": [0.001] * bench_iters,
                "mode": fv.TIMING_MODE_HOT_L2_GRAPH,
                "graph_reps": fv.AMORTIZED_HOT_GRAPH_REPS,
            }
        return {"ok": True}

    def _ref_bench(_wl: int) -> list[float]:
        ref_calls[0] += 1
        return [0.004] * bench_iters

    ref_hot, cand_hot = fv._run_dual_hot_l2_bench_for_workload(
        wl_idx=0,
        bench_in_paths=in_paths,
        bench_iters=bench_iters,
        ping_ms=0.2,
        is_rocm=True,
        cuda_sync=lambda: None,
        perf_counter=lambda: now_s[0],
        rpc=_jitter_rpc,
        prepare_hot_ref_bench=_ref_bench,
    )
    assert ref_calls[0] == 1
    assert ref_hot == [0.004] * bench_iters
    assert cand_hot == fast_samples
    assert ops == [
        "prepare_bench",
        "calibrate_overhead",
        "bench",
        "prepare_bench",
        "calibrate_overhead",
        "bench",
        "clear_timers",
    ]

    # 2. If child dies during bench and cleanup clear_timers fails, original error is preserved.
    def _crashing_rpc(msg: dict[str, Any]) -> dict[str, Any]:
        if msg["op"] == "bench":
            raise RuntimeError("RUNTIME_ERROR: candidate subprocess exited prematurely")
        if msg["op"] == "clear_timers":
            raise BrokenPipeError("child pipe already closed")
        return {"ok": True}

    with pytest.raises(
        RuntimeError,
        match="RUNTIME_ERROR: candidate subprocess exited prematurely",
    ):
        fv._run_dual_hot_l2_bench_for_workload(
            wl_idx=0,
            bench_in_paths=in_paths,
            bench_iters=bench_iters,
            ping_ms=0.2,
            is_rocm=False,
            cuda_sync=lambda: None,
            perf_counter=lambda: 0.0,
            rpc=_crashing_rpc,
            prepare_hot_ref_bench=lambda _wl: [0.004] * bench_iters,
        )
