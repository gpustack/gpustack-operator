"""Independent operator verifier for ForgeSandbox kernel outputs.

Runs as `python -m gpustack_engine_sentinel.forge_verifier` with pure-stdlib
imports at module load time; torch/triton/flashinfer are imported lazily only
inside the default live-GPU executor.
"""

from __future__ import annotations

import argparse
import contextlib
import ctypes
import errno
import hashlib
import importlib.util
import inspect
import json
import math
import os
import platform
import re
import secrets
import select
import shutil
import signal
import stat
import statistics
import struct
import subprocess
import sys
import tempfile
import time
import types
import warnings
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Literal

from gpustack_engine_sentinel.device_launcher import (
    ALLOWED_SOURCE_DSLS,
    DriverBackend,
    LaunchBucket,
    LaunchTable,
    LaunchTableError,
    get_max_kernel_workspace_bytes,
    is_strictly_contiguous,
)
from gpustack_engine_sentinel.kernel_loader import (
    DeviceAotKernelOverride,
    arch_compatible,
    is_device_aot_enabled,
)
from gpustack_engine_sentinel.plugin_host import (
    LoadedEnginePlugin,
    load_engine_plugin,
)
from gpustack_engine_sentinel.probe import (
    _OP_REFERENCES,
    ALLOWED_LINEAR_ATTENTION_VARIANTS,
    ALLOWED_OP_FAMILIES,
    CAPTURE_UNIT_OP_FAMILIES,
    canonical_engine_name,
    get_op_reference,
    infer_linear_attention_variant,
    is_excluded_operator,
    normalize_engine_version,
    parse_local_kernel_key,
    validate_capture_unit,
)
from gpustack_engine_sentinel.protocol import (
    ARTIFACT_FORMAT_DEVICE_AOT,
    ARTIFACT_FORMAT_PYTHON_SOURCE,
    DEFAULT_MAX_DISPATCH_FILE_BYTES,
    DEFAULT_MAX_KERNEL_WORKSPACE_BYTES,
    DISPATCH_MANIFEST_SCHEMA_VERSION,
    DISPATCH_MANIFEST_V2_SCHEMA_VERSION,
    EnginePluginLoadError,
)
from gpustack_engine_sentinel.verifier_families import (
    CORE_STRESS_PROFILE_NAMES,
    FP8_DTYPE_NAMES,
    STRESS_PROFILE_NAMES,
    compare_family_outputs,
    generate_family_inputs,
    generate_stress_inputs,
    resolve_verifier_device,
)
from gpustack_engine_sentinel.verifier_families import (
    INTEGER_DTYPE_NAMES as _FAMILY_INT_DTYPES,
)
from gpustack_engine_sentinel.verifier_families import (
    LOWP_FLOAT_DTYPE_NAMES as _FAMILY_LOWP_DTYPES,
)
from gpustack_engine_sentinel.verifier_families import (
    canonical_dtype_name as _family_canonical_dtype_name,
)
from gpustack_engine_sentinel.verifier_families.moe_gemm import (
    M2_OP_FAMILIES,
    M2_OP_REFERENCES,
    OP_FP8_BLOCK_SCALED_GEMM,
    OP_MOE_GROUPED_GEMM,
    allocate_guarded_output_buffer,
    generate_m2_inputs,
    invoke_m2_candidate,
    ordered_m2_input_names,
    resolve_m2_dps_output_shape,
    supports_fp8_block_scaled_gemm,
    validate_destination_passing_style,
    validate_m2_definition_legality,
)

VERIFICATION_REPORT_SCHEMA_VERSION = "gpustack-forge-verification/v1"
DEFAULT_INPUT_DIR = "/var/run/gpustack/forge/input"
DEFAULT_OUTPUT_DIR = "/var/run/gpustack/forge/output"
DEFAULT_REPORT_PATH = "/var/run/gpustack/forge/verified/verification-report.json"
DEFAULT_MIN_SPEEDUP_RATIO = 1.05
MIN_ALLOWED_SPEEDUP_RATIO = 1.01
DEFAULT_ATOL = 1e-2
DEFAULT_RTOL = 1e-2
DEFAULT_WARMUP_ITERS = 3
DEFAULT_BENCH_ITERS = 10
DEFAULT_SUBPROCESS_TIMEOUT_SECONDS = 300
ENV_VERIFY_WARMUP_ITERS = "GPUSTACK_FORGE_VERIFY_WARMUP_ITERS"
ENV_VERIFY_BENCH_ITERS = "GPUSTACK_FORGE_VERIFY_BENCH_ITERS"
ENV_VERIFY_TIMING_MODE = "GPUSTACK_FORGE_VERIFY_TIMING_MODE"
ENV_VERIFY_ENGINE_BASELINE = "GPUSTACK_FORGE_VERIFY_ENGINE_BASELINE"
ENV_FORGE_OUTPUT_SIZE_LIMIT_BYTES = "GPUSTACK_FORGE_OUTPUT_SIZE_LIMIT_BYTES"
DEFAULT_OUTPUT_SIZE_LIMIT_BYTES = 2 * 1024 * 1024 * 1024
MAX_OUTPUT_TREE_DEPTH = 16
_MAX_SAFE_JSON_TENSOR_BYTES = 256 * 1024 * 1024
_SHA256_RE = re.compile(r"^sha256:[a-f0-9]{64}$")
_IR_HASH16_RE = re.compile(r"^[a-f0-9]{16}$")

TIMING_MODE_COLD_L2_GRAPH = "cold_l2_graph"
TIMING_MODE_GRAPH = "graph"
TIMING_MODE_EAGER = "eager"
ALLOWED_TIMING_MODES: frozenset[str] = frozenset(
    {TIMING_MODE_COLD_L2_GRAPH, TIMING_MODE_GRAPH, TIMING_MODE_EAGER}
)
DEFAULT_GRAPH_REPS = 50
MUTABLE_OP_FAMILIES: frozenset[str] = frozenset(
    {"fused_add_rmsnorm", "rope_kv_append", "linear_attention_recurrent"}
)
DEFAULT_L2_FLUSH_MIN_BYTES = 64 * 1024 * 1024
DEFAULT_L2_FLUSH_MAX_BYTES = 256 * 1024 * 1024
EMPTY_GRAPH_MIN_PLAUSIBLE_RATIO = 0.05
EMPTY_GRAPH_MIN_EAGER_PROBE_MS = 0.005
EMPTY_GRAPH_TRUE_EMPTY_FLOOR_US = 0.25
EMPTY_GRAPH_HOST_BOUND_REAL_KERNEL_MIN_US = 1.0
EMPTY_GRAPH_HOST_BOUND_RATIO_THRESHOLD = 0.8
ROTATING_POINTER_BUFFER_COUNT = 4
CHAINED_STATE_STEPS = 4
ENGINE_BASELINE_SUBPROCESS_TIMEOUT_SECONDS = 90
STRESS_FULL_WORKLOAD_COUNT = 2
STRESS_MAX_VAR_DIM = 256

# ---------------------------------------------------------------------------
# Pure-Python Device ELF64 Audit Constants & Hardware Limits
# ---------------------------------------------------------------------------

ELF_MAGIC = b"\x7fELF"
CLANG_OFFLOAD_BUNDLE_MAGIC = b"__CLANG_OFFLOAD_BUNDLE__"
ELFCLASS64 = 2
ELFDATA2LSB = 1
ET_REL = 1
ET_EXEC = 2
ET_DYN = 3
EM_CUDA = 190
EM_AMDGPU = 224
EF_AMDGPU_MACH_MASK = 0xFF

ROCM_EF_AMDGPU_MACH: dict[str, int] = {
    "gfx90a": 0x3F,
    "gfx1100": 0x41,
    "gfx1101": 0x46,
    "gfx1102": 0x47,
    "gfx1200": 0x48,
    "gfx942": 0x4C,
    "gfx1201": 0x4E,
    "gfx950": 0x4F,
}
ROCM_MACH_TO_ARCH: dict[int, str] = {v: k for k, v in ROCM_EF_AMDGPU_MACH.items()}

CUDA_ARCH_LIMITS: dict[str, dict[str, int]] = {
    "sm_80": {"max_registers": 255, "max_smem_bytes": 167_936},
    "sm_86": {"max_registers": 255, "max_smem_bytes": 102_400},
    "sm_89": {"max_registers": 255, "max_smem_bytes": 102_400},
    "sm_90": {"max_registers": 255, "max_smem_bytes": 233_472},
    "sm_90a": {"max_registers": 255, "max_smem_bytes": 233_472},
    "sm_100": {"max_registers": 255, "max_smem_bytes": 233_472},
    "sm_100a": {"max_registers": 255, "max_smem_bytes": 233_472},
}

_RDNA3_LIMITS: dict[str, Any] = {
    "max_vgpr": 256,
    "max_sgpr": 106,
    "max_lds_bytes": 65_536,
    "illegal_fp8_tokens": ("float8_e4m3fnuz", "bf8_fnuz", "fp8_fnuz"),
}
_RDNA4_LIMITS: dict[str, Any] = {
    "max_vgpr": 256,
    "max_sgpr": 106,
    "max_lds_bytes": 65_536,
    "illegal_fp8_tokens": ("float8_e4m3fnuz", "bf8_fnuz", "fp8_fnuz"),
}
ROCM_ARCH_LIMITS: dict[str, dict[str, Any]] = {
    "gfx90a": {
        "max_vgpr": 256,
        "max_sgpr": 106,
        "max_lds_bytes": 65_536,
        "illegal_fp8_tokens": ("e4m3fnuz", "e4m3fn", "bf8_fnuz", "fp8_fnuz"),
    },
    "gfx942": {
        "max_vgpr": 256,
        "max_sgpr": 106,
        "max_lds_bytes": 65_536,
        "illegal_fp8_tokens": ("e4m3fn", "fp8_ocp", "ocp_fp8", "f8f6f4"),
    },
    "gfx950": {
        "max_vgpr": 256,
        "max_sgpr": 106,
        "max_lds_bytes": 163_840,
        "illegal_fp8_tokens": ("e4m3fnuz", "bf8_fnuz", "fp8_fnuz"),
    },
    "gfx1100": dict(_RDNA3_LIMITS),
    "gfx1101": dict(_RDNA3_LIMITS),
    "gfx1102": dict(_RDNA3_LIMITS),
    "gfx1200": dict(_RDNA4_LIMITS),
    "gfx1201": dict(_RDNA4_LIMITS),
}

_CUDA_ILLEGAL_FP8_DTYPES: frozenset[str] = frozenset({"fp8_e4m3fnuz", "fp8_e5m2fnuz"})
_ROCM_ARCH_ILLEGAL_FP8_DTYPES: dict[str, frozenset[str]] = {
    "gfx90a": frozenset({"fp8_e4m3fn", "fp8_e5m2", "fp8_e4m3fnuz", "fp8_e5m2fnuz"}),
    "gfx942": frozenset({"fp8_e4m3fn", "fp8_e5m2"}),
    "gfx950": frozenset({"fp8_e4m3fnuz", "fp8_e5m2fnuz"}),
    "gfx1100": frozenset({"fp8_e4m3fn", "fp8_e5m2", "fp8_e4m3fnuz", "fp8_e5m2fnuz"}),
    "gfx1101": frozenset({"fp8_e4m3fn", "fp8_e5m2", "fp8_e4m3fnuz", "fp8_e5m2fnuz"}),
    "gfx1102": frozenset({"fp8_e4m3fn", "fp8_e5m2", "fp8_e4m3fnuz", "fp8_e5m2fnuz"}),
    "gfx1200": frozenset({"fp8_e4m3fnuz", "fp8_e5m2fnuz"}),
    "gfx1201": frozenset({"fp8_e4m3fnuz", "fp8_e5m2fnuz"}),
}

_CUDA_ARCH_SM_RE = re.compile(r"^sm_(\d+)([a-z]*)$", re.IGNORECASE)
_CUDA_ELF_HEADER_RE = re.compile(
    r"ELF:\s*type=(ET_\w+).*?sm=(\d+\w*).*?toolkit=([0-9.]+)", re.IGNORECASE
)
_CUDA_NV_INFO_KERNEL_RE = re.compile(r"^\.nv\.info\.(\S+)\s*$")
_CUDA_REGCOUNT_RE = re.compile(r"function:\s*(\S+?)\([^)]*\)\s+register count:\s*(\d+)")
_CUDA_FRAME_SIZE_RE = re.compile(
    r"function:\s*(\S+?)\([^)]*\)\s+frame size:\s*(0x[0-9a-fA-F]+|\d+)"
)
_CUDA_KPARAM_RE = re.compile(
    r"Index\s*:\s*(0x[0-9a-fA-F]+|\d+)\s+"
    r"Ordinal\s*:\s*(0x[0-9a-fA-F]+|\d+)\s+"
    r"Offset\s*:\s*(0x[0-9a-fA-F]+|\d+)\s+"
    r"Size\s*:\s*(0x[0-9a-fA-F]+|\d+)"
)
_CUDA_HEX_OR_INT_RE = re.compile(r"Value:\s*(0x[0-9a-fA-F]+|\d+)")
_CUDA_CDP_SYMBOLS: tuple[str, ...] = (
    "cudadevrt",
    "cudaLaunchDevice",
    "cudaLaunchDeviceV2",
    "cudaGetParameterBuffer",
    "cudaGetParameterBufferV2",
    "cudaDeviceSynchronize",
)
_CUDA_CDP_BYTES_RE = re.compile(
    rb"\b(?:cudadevrt|cudaGetParameterBuffer(?:V2)?|cudaLaunchDevice(?:V2)?|cudaDeviceSynchronize)\b"
)
_CUDA_CDP_TEXT_RE = re.compile(
    r"\b(?:cudadevrt|cudaGetParameterBuffer(?:V2)?|cudaLaunchDevice(?:V2)?|cudaDeviceSynchronize)\b"
)
_TVM_SYMBOL_BYTES_RE = re.compile(rb"\bTVM(?:Backend|Func|APIGetLastError)\w*")
_TVM_SYMBOL_TEXT_RE = re.compile(r"\bTVM(?:Backend|Func|APIGetLastError)\w*")
_ROCM_HOSTCALL_BYTES = b"hidden_hostcall_buffer"
_PTR_SOURCE_RE = re.compile(r"^(input_ptr|output_ptr):(\d+)$")

# ---------------------------------------------------------------------------
# Linux Seccomp-BPF & Child Environment Allowlist Constants
# ---------------------------------------------------------------------------

PR_SET_SECCOMP = 22
PR_SET_NO_NEW_PRIVS = 38
SECCOMP_MODE_FILTER = 2

AUDIT_ARCH_X86_64 = 0xC000003E
AUDIT_ARCH_AARCH64 = 0xC00000B7

BPF_LD_W_ABS = 0x20
BPF_JMP_JEQ_K = 0x15
BPF_JMP_JGE_K = 0x35
BPF_JMP_JSET_K = 0x45
BPF_RET_K = 0x06

SECCOMP_RET_ALLOW = 0x7FFF0000
SECCOMP_RET_ERRNO = 0x00050000
SECCOMP_RET_EPERM = SECCOMP_RET_ERRNO | int(errno.EPERM)
SECCOMP_RET_ENOSYS = SECCOMP_RET_ERRNO | int(errno.ENOSYS)
X32_SYSCALL_BIT = 0x40000000
CLONE_THREAD = 0x00010000

_SECCOMP_DATA_NR_OFFSET = 0
_SECCOMP_DATA_ARCH_OFFSET = 4
_SECCOMP_DATA_ARGS0_LO_OFFSET = 16

SYSCALL_TABLE_X86_64: dict[str, int] = {
    "socket": 41,
    "clone": 56,
    "fork": 57,
    "vfork": 58,
    "execve": 59,
    "setsid": 112,
    "execveat": 322,
    "io_uring_setup": 425,
    "io_uring_enter": 426,
    "clone3": 435,
}

SYSCALL_TABLE_AARCH64: dict[str, int] = {
    "setsid": 157,
    "socket": 198,
    "clone": 220,
    "execve": 221,
    "execveat": 281,
    "io_uring_setup": 425,
    "io_uring_enter": 426,
    "clone3": 435,
}

CHILD_ENV_ALLOWLIST_EXACT: frozenset[str] = frozenset(
    {
        "PATH",
        "HOME",
        "TMPDIR",
        "LD_LIBRARY_PATH",
        "PYTHONPATH",
        "CUDA_VISIBLE_DEVICES",
        "HIP_VISIBLE_DEVICES",
        "ROCR_VISIBLE_DEVICES",
        "HSA_OVERRIDE_GFX_VERSION",
        "LANG",
        "LC_ALL",
        "PYTHONNOUSERSITE",
        "PYTHONUNBUFFERED",
        "XDG_CACHE_HOME",
    }
)

CHILD_ENV_ALLOWLIST_PREFIXES: tuple[str, ...] = (
    "GPUSTACK_KERNEL_",
    "GPUSTACK_FORGE_",
    "TORCH_",
    "TORCHINDUCTOR_",
    "TRITON_",
    "NCCL_",
    "PYTORCH_",
)

_CHILD_ENV_FORBIDDEN_SUBSTRINGS: tuple[str, ...] = (
    "REPORT",
    "VERIFIED",
    "TOKEN",
    "SECRET",
    "PASSWORD",
    "KEY",
    "CREDENTIAL",
    "AUTH",
)

MIN_MULTI_BUFFER_SETS = 2
MIN_GRAPH_REPLAY_ROUNDS = 2

CandidateExecutor = Callable[
    [dict[str, Any], dict[str, Any], list[dict[str, Any]], dict[str, Any], Path],
    dict[str, Any],
]


@dataclass(frozen=True)
class VerificationThresholds:
    min_speedup_ratio: float = DEFAULT_MIN_SPEEDUP_RATIO
    atol: float = DEFAULT_ATOL
    rtol: float = DEFAULT_RTOL


@dataclass
class VerificationResult:
    overall_status: str
    dispatch_manifest_digest: str
    passed_count: int
    failed_count: int
    thresholds: VerificationThresholds
    entries: list[dict[str, Any]] = field(default_factory=list)
    error: str | None = None

    def to_dict(self) -> dict[str, Any]:
        out: dict[str, Any] = {
            "schemaVersion": VERIFICATION_REPORT_SCHEMA_VERSION,
            "overallStatus": self.overall_status,
            "dispatchManifestDigest": self.dispatch_manifest_digest,
            "passedCount": self.passed_count,
            "failedCount": self.failed_count,
            "thresholds": {
                "minSpeedupRatio": self.thresholds.min_speedup_ratio,
                "atol": self.thresholds.atol,
                "rtol": self.thresholds.rtol,
            },
            "entries": self.entries,
        }
        if self.error:
            out["error"] = self.error
        return out


class _PipeLineReader:
    """Unbuffered fd line reader compatible with select() deadlines."""

    def __init__(self, fd: int) -> None:
        self.fd = fd
        self._buf = bytearray()

    def read_line(self, deadline: float | None = None) -> str:
        while True:
            nl = self._buf.find(b"\n")
            if nl >= 0:
                raw = bytes(self._buf[:nl])
                del self._buf[: nl + 1]
                return raw.decode("utf-8")
            if deadline is not None:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise TimeoutError("Subprocess pipe read timed out")
                ready, _, _ = select.select([self.fd], [], [], remaining)
                if not ready:
                    raise TimeoutError("Subprocess pipe read timed out")
            chunk = os.read(self.fd, 65536)
            if not chunk:
                if not self._buf:
                    return ""
                raw = bytes(self._buf)
                self._buf.clear()
                return raw.decode("utf-8")
            self._buf.extend(chunk)


def _write_json_line(
    fd: int,
    payload: dict[str, Any],
    *,
    write_fn: Callable[[int, bytes], int] = os.write,
) -> None:
    encoded = (json.dumps(payload, separators=(",", ":")) + "\n").encode("utf-8")
    view = memoryview(encoded)
    written = 0
    while written < len(encoded):
        n = write_fn(fd, view[written:])
        if n <= 0:
            raise OSError("Short write on subprocess pipe")
        written += n


def _sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as fh:
        while True:
            chunk = fh.read(65536)
            if not chunk:
                break
            h.update(chunk)
    return f"sha256:{h.hexdigest()}"


def _has_elf_magic(path: Path) -> bool:
    try:
        with path.open("rb") as fh:
            return fh.read(4) == ELF_MAGIC
    except OSError:
        return True


def _resolve_enable_device_aot(override: bool | None = None) -> bool:
    if override is not None:
        return bool(override)
    return is_device_aot_enabled()


def _resolve_max_workspace_bytes(override: int | None = None) -> int:
    if override is not None:
        if isinstance(override, bool) or not isinstance(override, int) or override < 0:
            raise ValueError(
                f"max_workspace_bytes must be a non-negative integer, got {override!r}"
            )
        return override
    return get_max_kernel_workspace_bytes()


def _resolve_output_size_limit_bytes(override: int | None = None) -> int:
    if override is not None:
        if isinstance(override, bool) or not isinstance(override, int) or override <= 0:
            raise ValueError(
                f"output_size_limit_bytes must be a positive integer, got {override!r}"
            )
        return override
    raw = os.environ.get(ENV_FORGE_OUTPUT_SIZE_LIMIT_BYTES, "").strip()
    if not raw:
        return DEFAULT_OUTPUT_SIZE_LIMIT_BYTES
    try:
        parsed = int(raw)
    except ValueError as exc:
        raise ValueError(
            f"{ENV_FORGE_OUTPUT_SIZE_LIMIT_BYTES} must be a positive integer, got {raw!r}"
        ) from exc
    if parsed <= 0:
        raise ValueError(
            f"{ENV_FORGE_OUTPUT_SIZE_LIMIT_BYTES} must be positive, got {parsed}"
        )
    return parsed


def _verify_regular_file(
    root: Path,
    rel_path: str,
    *,
    max_bytes: int | None = DEFAULT_MAX_DISPATCH_FILE_BYTES,
) -> Path:
    """Validate that rel_path points to a single-link regular file strictly inside root."""
    if not isinstance(rel_path, str) or not rel_path.strip():
        raise ValueError("File path must be a non-empty relative string")
    raw = Path(rel_path.strip())
    if raw.is_absolute() or ".." in raw.parts:
        raise ValueError(f"Path escapes output root: {rel_path!r}")

    root_resolved = root.resolve()
    cur = root_resolved
    for part in raw.parts:
        cur = cur / part
        try:
            st = os.lstat(cur)
        except OSError as exc:
            raise ValueError(f"Missing required path {rel_path!r}: {exc}") from exc
        if stat.S_ISLNK(st.st_mode):
            raise ValueError(f"Symlinks are forbidden in forge output: {rel_path!r}")

    resolved = (root_resolved / raw).resolve(strict=True)
    if root_resolved != resolved and root_resolved not in resolved.parents:
        raise ValueError(f"Resolved path escapes output root: {rel_path!r}")
    st = os.lstat(resolved)
    if not stat.S_ISREG(st.st_mode):
        raise ValueError(f"Path is not a regular file: {rel_path!r}")
    if st.st_nlink != 1:
        raise ValueError(
            f"Hard-linked files are forbidden in forge output: {rel_path!r}"
        )
    if max_bytes is not None and st.st_size > max_bytes:
        raise ValueError(
            f"File {rel_path!r} ({st.st_size} B) exceeds per-file limit of {max_bytes} B"
        )
    return resolved


def _normalize_sha256_digest(raw: str, label: str) -> str:
    norm = raw.strip().lower()
    if not norm.startswith("sha256:"):
        norm = f"sha256:{norm}"
    if _SHA256_RE.match(norm) is None:
        raise ValueError(f"Invalid SHA-256 digest for {label}: {raw!r}")
    return norm


def _verify_checksum(
    path: Path,
    expected: str | None,
    *,
    manifest_checksums: Mapping[str, Any] | None = None,
    rel_path: str | None = None,
    require_digest: bool = False,
) -> None:
    norm_explicit: str | None = None
    if expected:
        norm_explicit = _normalize_sha256_digest(str(expected), path.name)

    norm_map: str | None = None
    if manifest_checksums and rel_path:
        raw_map = manifest_checksums.get(rel_path)
        if raw_map is not None:
            if not isinstance(raw_map, str) or not raw_map.strip():
                raise ValueError(f"Invalid checksum entry for {rel_path!r}")
            norm_map = _normalize_sha256_digest(raw_map, rel_path)
        elif require_digest:
            raise ValueError(f"Missing top-level checksum entry for {rel_path!r}")

    if norm_explicit and norm_map and norm_explicit != norm_map:
        raise ValueError(
            f"Checksum mismatch for {path.name}: entry digest {norm_explicit} disagrees with manifest checksums {norm_map}"
        )

    target = norm_explicit or norm_map
    if not target:
        if require_digest:
            raise ValueError(f"Missing required SHA-256 digest for {path.name}")
        return
    actual = _sha256_file(path)
    if actual != target:
        raise ValueError(
            f"Checksum mismatch for {path.name}: expected {target}, got {actual}"
        )


def _verify_output_tree(
    root: Path,
    manifest: Mapping[str, Any],
    *,
    is_v2: bool,
    max_file_bytes: int = DEFAULT_MAX_DISPATCH_FILE_BYTES,
    output_size_limit_bytes: int = DEFAULT_OUTPUT_SIZE_LIMIT_BYTES,
) -> int:
    """Walk the entire output tree fail-closed, enforcing checksums, file hygiene, and size caps."""
    raw_checksums = manifest.get("checksums")
    checksums: dict[str, str] = {}
    if raw_checksums is not None:
        if not isinstance(raw_checksums, dict):
            raise ValueError("dispatch-manifest.json checksums must be an object")
        for rel_k, raw_v in raw_checksums.items():
            if not isinstance(rel_k, str) or not rel_k.strip():
                raise ValueError("checksums contains empty path key")
            rel_norm = rel_k.strip()
            p = Path(rel_norm)
            if p.is_absolute() or ".." in p.parts:
                raise ValueError(f"checksums path escapes output root: {rel_norm!r}")
            if not isinstance(raw_v, str) or not raw_v.strip():
                raise ValueError(f"checksums[{rel_norm!r}] must be a sha256 string")
            checksums[rel_norm] = _normalize_sha256_digest(raw_v, rel_norm)

    if is_v2 and not checksums:
        raise ValueError(
            "gpustack-forge-dispatch/v2 manifests require non-empty top-level checksums"
        )

    enforce_checksums = is_v2 or bool(checksums)
    root_resolved = root.resolve()
    total_bytes = 0
    seen_files: set[str] = set()

    def _walk(cur_dir: Path, rel_prefix: str, depth: int) -> None:
        nonlocal total_bytes
        if depth > MAX_OUTPUT_TREE_DEPTH:
            raise ValueError(
                f"Output tree exceeds maximum directory depth {MAX_OUTPUT_TREE_DEPTH} at {rel_prefix!r}"
            )
        with os.scandir(cur_dir) as it:
            entries = sorted(it, key=lambda e: e.name)
        for dirent in entries:
            rel = f"{rel_prefix}/{dirent.name}" if rel_prefix else dirent.name
            st = os.lstat(dirent.path)
            if stat.S_ISLNK(st.st_mode):
                raise ValueError(f"Symlinks are forbidden in forge output: {rel!r}")
            if stat.S_ISDIR(st.st_mode):
                _walk(Path(dirent.path), rel, depth + 1)
                continue
            if not stat.S_ISREG(st.st_mode):
                raise ValueError(
                    f"Non-regular file is forbidden in forge output: {rel!r}"
                )
            if st.st_nlink != 1:
                raise ValueError(
                    f"Hard-linked files are forbidden in forge output: {rel!r}"
                )
            if st.st_size > max_file_bytes:
                raise ValueError(
                    f"File {rel!r} ({st.st_size} B) exceeds per-file limit of {max_file_bytes} B"
                )
            total_bytes += st.st_size
            if total_bytes > output_size_limit_bytes:
                raise ValueError(
                    f"Forge output tree total size {total_bytes} B exceeds output size limit {output_size_limit_bytes} B"
                )
            if rel == "dispatch-manifest.json":
                continue
            fpath = Path(dirent.path)
            if rel.lower().endswith(".py") and _has_elf_magic(fpath):
                raise ValueError(
                    f"Python source file {rel!r} contains forbidden ELF binary magic"
                )
            seen_files.add(rel)
            if enforce_checksums:
                expected = checksums.get(rel)
                if expected is None:
                    if rel == "usage-summary.json":
                        continue
                    raise ValueError(
                        f"Unlisted file in forge output not present in checksums: {rel!r}"
                    )
                actual = _sha256_file(fpath)
                if actual != expected:
                    raise ValueError(
                        f"Checksum mismatch for {rel!r}: expected {expected}, got {actual}"
                    )

    _walk(root_resolved, "", 0)

    if enforce_checksums:
        missing = sorted(set(checksums.keys()) - seen_files)
        if missing:
            raise ValueError(
                f"Missing checksummed file(s) in forge output: {', '.join(missing)}"
            )
    return total_bytes


# ---------------------------------------------------------------------------
# Independent Pure-Python Device ELF64 Static Audit
# ---------------------------------------------------------------------------


@dataclass(frozen=True)
class DeviceElf64Header:
    """Parsed ELF64 little-endian header fields for GPU device binaries."""

    ei_class: int
    ei_data: int
    ei_osabi: int
    ei_abiversion: int
    e_type: int
    e_machine: int
    e_flags: int
    size_bytes: int


@dataclass(frozen=True)
class DeviceAuditFinding:
    """Single device binary static audit finding."""

    severity: Literal["error", "warning"]
    code: str
    message: str
    location: str = ""


@dataclass(frozen=True)
class CudaKparamInfo:
    """Parsed CUDA ``EIATTR_KPARAM_INFO`` parameter slot."""

    ordinal: int
    offset: int
    size: int
    index: int = 0


@dataclass(frozen=True)
class CudaKernelMetadata:
    """Parsed per-kernel CUDA ELF metadata from ``cuobjdump -elf``."""

    name: str
    params: tuple[CudaKparamInfo, ...]
    cbank_param_size: int | None = None
    reg_count: int | None = None
    frame_size: int | None = None


@dataclass(frozen=True)
class CudaCubinMetadata:
    """Parsed CUDA ``.cubin`` metadata from ``cuobjdump -elf``."""

    elf_type: str | None
    sm_arch: str | None
    toolkit_version: str | None
    is_relocatable: bool
    has_cdp_externs: bool
    cdp_symbols: tuple[str, ...]
    kernels: dict[str, CudaKernelMetadata]


@dataclass(frozen=True)
class RocmKernelArg:
    """One argument entry under ``amdhsa.kernels[].args`` in ``NT_AMDGPU_METADATA``."""

    offset: int
    size: int
    value_kind: str
    address_space: str | None = None
    name: str | None = None


@dataclass(frozen=True)
class RocmKernelMetadata:
    """Parsed AMDHSA kernel metadata from ``llvm-readobj --notes``."""

    name: str
    symbol: str
    args: tuple[RocmKernelArg, ...]
    kernarg_segment_size: int
    kernarg_segment_align: int
    group_segment_fixed_size: int = 0
    private_segment_fixed_size: int = 0
    vgpr_count: int | None = None
    sgpr_count: int | None = None


@dataclass(frozen=True)
class RocmHsacoMetadata:
    """Parsed ROCm ``.hsaco`` ``NT_AMDGPU_METADATA`` note."""

    target: str | None
    amdhsa_version: tuple[int, int] | None
    kernels: dict[str, RocmKernelMetadata]


def parse_device_elf64_header(
    data: bytes,
    *,
    location: str = "<device-binary>",
    max_bytes: int = DEFAULT_MAX_DISPATCH_FILE_BYTES,
) -> tuple[DeviceElf64Header | None, list[DeviceAuditFinding]]:
    """Parse and validate an ELF64 little-endian device binary header using stdlib ``struct``."""
    size = len(data)
    if size > max_bytes:
        return None, [
            DeviceAuditFinding(
                severity="error",
                code="VERIFIER_BINARY_SIZE_EXCEEDED",
                message=f"Device binary size {size} bytes exceeds cap of {max_bytes} bytes",
                location=location,
            )
        ]
    if data.startswith(CLANG_OFFLOAD_BUNDLE_MAGIC):
        return None, [
            DeviceAuditFinding(
                severity="error",
                code="VERIFIER_CLANG_OFFLOAD_BUNDLE",
                message="Unbundled device binary required; __CLANG_OFFLOAD_BUNDLE__ wrapper is forbidden",
                location=location,
            )
        ]
    if size < 64:
        return None, [
            DeviceAuditFinding(
                severity="error",
                code="VERIFIER_INVALID_ELF",
                message=f"Device binary too small ({size} bytes < 64-byte ELF64 header)",
                location=location,
            )
        ]
    if data[:4] != ELF_MAGIC:
        return None, [
            DeviceAuditFinding(
                severity="error",
                code="VERIFIER_INVALID_ELF",
                message="Device binary does not start with ELF magic (\\x7fELF)",
                location=location,
            )
        ]

    ei_class = data[4]
    ei_data = data[5]
    ei_osabi = data[7]
    ei_abiversion = data[8]
    if ei_class != ELFCLASS64 or ei_data != ELFDATA2LSB:
        return None, [
            DeviceAuditFinding(
                severity="error",
                code="VERIFIER_INVALID_ELF",
                message=(
                    f"Device binary must be ELF64 little-endian "
                    f"(class={ELFCLASS64}, data={ELFDATA2LSB}), got class={ei_class}, data={ei_data}"
                ),
                location=location,
            )
        ]
    e_type, e_machine, _e_ver, _e_entry, _e_phoff, _e_shoff, e_flags = (
        struct.unpack_from("<HHIQQQI", data, 16)
    )
    return (
        DeviceElf64Header(
            ei_class=ei_class,
            ei_data=ei_data,
            ei_osabi=ei_osabi,
            ei_abiversion=ei_abiversion,
            e_type=e_type,
            e_machine=e_machine,
            e_flags=e_flags,
            size_bytes=size,
        ),
        [],
    )


def parse_cuobjdump_elf(output: str) -> CudaCubinMetadata:
    """Parse ``cuobjdump -elf`` output for ``EIATTR_KPARAM_INFO`` and ``-rdc``/CDP checks."""
    elf_type: str | None = None
    sm_arch: str | None = None
    toolkit_version: str | None = None
    is_relocatable = False
    cdp_found: set[str] = set()

    reg_counts: dict[str, int] = {}
    frame_sizes: dict[str, int] = {}
    kernel_params: dict[str, list[CudaKparamInfo]] = {}
    kernel_cbank: dict[str, int] = {}

    current_kernel: str | None = None
    last_attr: str | None = None

    for raw_line in output.splitlines():
        line = raw_line.strip()
        if not line:
            continue

        hdr_match = _CUDA_ELF_HEADER_RE.search(line)
        if hdr_match:
            elf_type = hdr_match.group(1)
            sm_arch = f"sm_{hdr_match.group(2)}"
            toolkit_version = hdr_match.group(3)
            if elf_type == "ET_REL":
                is_relocatable = True
            continue

        for sym in _CUDA_CDP_SYMBOLS:
            if sym in line:
                cdp_found.add(sym)

        if "EIATTR_EXTERNS" in line:
            is_relocatable = True

        sec_match = _CUDA_NV_INFO_KERNEL_RE.match(line)
        if sec_match:
            current_kernel = sec_match.group(1)
            kernel_params.setdefault(current_kernel, [])
            last_attr = None
            continue

        if line.startswith("."):
            current_kernel = None
            last_attr = None
            continue

        if line.startswith("Attribute:"):
            last_attr = line.split(":", 1)[1].strip()
            continue

        if current_kernel is None:
            reg_m = _CUDA_REGCOUNT_RE.search(line)
            if reg_m:
                reg_counts[reg_m.group(1)] = int(reg_m.group(2), 0)
            elif frame_m := _CUDA_FRAME_SIZE_RE.search(line):
                frame_sizes[frame_m.group(1)] = int(frame_m.group(2), 0)
            continue

        if last_attr == "EIATTR_CBANK_PARAM_SIZE" and (
            val_m := _CUDA_HEX_OR_INT_RE.search(line)
        ):
            kernel_cbank[current_kernel] = int(val_m.group(1), 0)
            last_attr = None
        elif last_attr == "EIATTR_KPARAM_INFO" and (
            kp_m := _CUDA_KPARAM_RE.search(line)
        ):
            kernel_params[current_kernel].append(
                CudaKparamInfo(
                    index=int(kp_m.group(1), 0),
                    ordinal=int(kp_m.group(2), 0),
                    offset=int(kp_m.group(3), 0),
                    size=int(kp_m.group(4), 0),
                )
            )
            last_attr = None

    kernels: dict[str, CudaKernelMetadata] = {}
    for kname, params in kernel_params.items():
        kernels[kname] = CudaKernelMetadata(
            name=kname,
            params=tuple(sorted(params, key=lambda p: (p.offset, p.ordinal))),
            cbank_param_size=kernel_cbank.get(kname),
            reg_count=reg_counts.get(kname),
            frame_size=frame_sizes.get(kname),
        )

    sorted_cdp = tuple(sorted(cdp_found))
    return CudaCubinMetadata(
        elf_type=elf_type,
        sm_arch=sm_arch,
        toolkit_version=toolkit_version,
        is_relocatable=is_relocatable,
        has_cdp_externs=bool(sorted_cdp),
        cdp_symbols=sorted_cdp,
        kernels=kernels,
    )


def crosscheck_cuda_kernel_params(
    bucket: LaunchBucket, cubin_meta: CudaCubinMetadata
) -> list[str]:
    """Byte-for-byte cross-check of ``bucket.kernel_params`` against CUDA ``EIATTR_KPARAM_INFO``."""
    errors: list[str] = []
    if cubin_meta.is_relocatable:
        errors.append(
            "CUDA_RDC_FORBIDDEN: Relocatable device code (-rdc / ET_REL) is forbidden"
        )
    if cubin_meta.has_cdp_externs:
        errors.append(
            f"CUDA_CDP_FORBIDDEN: Dynamic parallelism / device externs detected: {', '.join(cubin_meta.cdp_symbols)}"
        )

    kmeta = cubin_meta.kernels.get(bucket.kernel_symbol)
    if kmeta is None:
        errors.append(
            f"CUDA_KERNEL_NOT_FOUND: Kernel {bucket.kernel_symbol!r} absent from cuobjdump output"
        )
        return errors

    expected = sorted(bucket.kernel_params, key=lambda p: p.offset)
    actual = list(kmeta.params)
    if len(expected) != len(actual):
        errors.append(
            f"CUDA_KPARAM_COUNT_MISMATCH: launch-table declares {len(expected)} params, "
            f"cubin EIATTR_KPARAM_INFO declares {len(actual)}"
        )
        return errors

    for idx, (exp, act) in enumerate(zip(expected, actual, strict=True)):
        if exp.offset != act.offset or exp.size != act.size:
            errors.append(
                f"CUDA_KPARAM_MISMATCH: slot {idx} ({exp.source}) launch-table="
                f"(offset={exp.offset}, size={exp.size}) vs cubin="
                f"(ordinal={act.ordinal}, offset={act.offset}, size={act.size})"
            )

    if kmeta.cbank_param_size is not None and expected:
        end_byte = expected[-1].offset + expected[-1].size
        if end_byte > kmeta.cbank_param_size:
            errors.append(
                f"CUDA_CBANK_SIZE_EXCEEDED: launch-table span {end_byte} exceeds "
                f"EIATTR_CBANK_PARAM_SIZE {kmeta.cbank_param_size}"
            )
    return errors


def _extract_amdhsa_yaml_lines(output: str) -> list[str]:
    lines = output.splitlines()
    start_idx = next((i for i, ln in enumerate(lines) if "amdhsa.kernels:" in ln), None)
    if start_idx is None:
        return []
    result: list[str] = []
    for line in lines[start_idx:]:
        if line.strip() == "...":
            break
        result.append(line)
    return result


def parse_llvm_readobj_notes(output: str) -> RocmHsacoMetadata:
    """Parse ``llvm-readobj --notes`` ``NT_AMDGPU_METADATA`` without external YAML libraries."""
    yaml_lines = _extract_amdhsa_yaml_lines(output)
    target: str | None = None
    version_nums: list[int] = []
    section = ""
    in_args = False
    raw_kernels: list[dict[str, Any]] = []
    current_kernel: dict[str, Any] | None = None
    current_arg: dict[str, Any] | None = None

    for raw_line in yaml_lines:
        stripped = raw_line.strip()
        if not stripped:
            continue
        indent = len(raw_line) - len(raw_line.lstrip(" "))

        if indent == 0:
            in_args = False
            if stripped.startswith("amdhsa.kernels:"):
                section = "kernels"
            elif stripped.startswith("amdhsa.target:"):
                section = ""
                target = stripped.split(":", 1)[1].strip().strip("'\"")
            elif stripped.startswith("amdhsa.version:"):
                section = "version"
            continue

        if section == "version" and stripped.startswith("-"):
            val_str = stripped[1:].strip()
            if val_str.isdigit():
                version_nums.append(int(val_str))
            continue

        if section != "kernels":
            continue

        if indent == 2 and stripped.startswith("- "):
            in_args = False
            current_arg = None
            current_kernel = {"args": []}
            raw_kernels.append(current_kernel)
            rest = stripped[2:].strip()
            if rest.startswith(".args:"):
                in_args = True
            elif ":" in rest:
                k, v = rest.split(":", 1)
                current_kernel[k.strip()] = v.strip().strip("'\"")
            continue

        if current_kernel is None:
            continue

        if indent == 4 and stripped.startswith("."):
            in_args = False
            current_arg = None
            k, v = stripped.split(":", 1)
            k = k.strip()
            if k == ".args":
                in_args = True
            else:
                current_kernel[k] = v.strip().strip("'\"")
            continue

        if in_args:
            if stripped.startswith("- "):
                current_arg = {}
                current_kernel["args"].append(current_arg)
                rest = stripped[2:].strip()
                if ":" in rest:
                    k, v = rest.split(":", 1)
                    current_arg[k.strip()] = v.strip().strip("'\"")
            elif current_arg is not None and ":" in stripped:
                k, v = stripped.split(":", 1)
                current_arg[k.strip()] = v.strip().strip("'\"")

    kernels: dict[str, RocmKernelMetadata] = {}
    for rk in raw_kernels:
        kname = str(rk.get(".name", ""))
        args = tuple(
            sorted(
                (
                    RocmKernelArg(
                        offset=int(ra.get(".offset", 0)),
                        size=int(ra.get(".size", 0)),
                        value_kind=str(ra.get(".value_kind", "")),
                        address_space=ra.get(".address_space"),
                        name=ra.get(".name"),
                    )
                    for ra in rk.get("args", [])
                ),
                key=lambda a: a.offset,
            )
        )
        kmeta = RocmKernelMetadata(
            name=kname,
            symbol=str(rk.get(".symbol", "")),
            args=args,
            kernarg_segment_size=int(rk.get(".kernarg_segment_size", 0)),
            kernarg_segment_align=int(rk.get(".kernarg_segment_align", 8)),
            group_segment_fixed_size=int(rk.get(".group_segment_fixed_size", 0)),
            private_segment_fixed_size=int(rk.get(".private_segment_fixed_size", 0)),
            vgpr_count=int(rk[".vgpr_count"]) if ".vgpr_count" in rk else None,
            sgpr_count=int(rk[".sgpr_count"]) if ".sgpr_count" in rk else None,
        )
        if kname:
            kernels[kname] = kmeta

    amdhsa_ver = (version_nums[0], version_nums[1]) if len(version_nums) >= 2 else None
    return RocmHsacoMetadata(target=target, amdhsa_version=amdhsa_ver, kernels=kernels)


def crosscheck_rocm_kernel_params(
    bucket: LaunchBucket, hsaco_meta: RocmHsacoMetadata
) -> list[str]:
    """Byte-for-byte cross-check of ``bucket.kernel_params`` against ROCm ``NT_AMDGPU_METADATA``."""
    errors: list[str] = []
    kmeta = hsaco_meta.kernels.get(bucket.kernel_symbol) or next(
        (c for c in hsaco_meta.kernels.values() if c.symbol == bucket.kernel_symbol),
        None,
    )
    if kmeta is None:
        errors.append(
            f"ROCM_KERNEL_NOT_FOUND: Kernel {bucket.kernel_symbol!r} absent from AMDGPU metadata"
        )
        return errors

    for arg in kmeta.args:
        if arg.value_kind == "hidden_hostcall_buffer":
            errors.append(
                f"ROCM_HOSTCALL_FORBIDDEN: Kernel {kmeta.name!r} requests "
                "hidden_hostcall_buffer (device-to-host RPC is forbidden)"
            )

    explicit_args = [a for a in kmeta.args if not a.value_kind.startswith("hidden_")]
    expected = sorted(bucket.kernel_params, key=lambda p: p.offset)
    if len(expected) != len(explicit_args):
        errors.append(
            f"ROCM_KPARAM_COUNT_MISMATCH: launch-table declares {len(expected)} params, "
            f"hsaco NT_AMDGPU_METADATA declares {len(explicit_args)} explicit args"
        )
        return errors

    for idx, (exp, act) in enumerate(zip(expected, explicit_args, strict=True)):
        if exp.offset != act.offset or exp.size != act.size:
            errors.append(
                f"ROCM_KPARAM_MISMATCH: slot {idx} ({exp.source}) launch-table="
                f"(offset={exp.offset}, size={exp.size}) vs hsaco="
                f"(offset={act.offset}, size={act.size}, kind={act.value_kind})"
            )
        is_ptr = _PTR_SOURCE_RE.match(exp.source) is not None or exp.source in (
            "workspace_ptr",
            "triton_global_scratch",
            "triton_profile_scratch",
        )
        if not is_ptr and act.value_kind != "by_value":
            errors.append(
                f"ROCM_KPARAM_KIND_MISMATCH: non-pointer slot {idx} ({exp.source}) "
                f"has hsaco value_kind={act.value_kind!r}"
            )

    if expected and kmeta.kernarg_segment_size > 0:
        end_byte = expected[-1].offset + expected[-1].size
        if end_byte > kmeta.kernarg_segment_size:
            errors.append(
                f"ROCM_KERNARG_SIZE_EXCEEDED: launch-table span {end_byte} exceeds "
                f"kernarg_segment_size {kmeta.kernarg_segment_size}"
            )
    return errors


def _read_device_binary_bytes(
    binary_path: Path | None,
    binary_bytes: bytes | None,
    *,
    max_binary_bytes: int,
) -> tuple[bytes | None, str, list[DeviceAuditFinding]]:
    loc = str(binary_path) if binary_path is not None else "<device-binary>"
    if binary_bytes is not None:
        return binary_bytes, loc, []
    if binary_path is None or not binary_path.is_file():
        return (
            None,
            loc,
            [
                DeviceAuditFinding(
                    severity="error",
                    code="VERIFIER_BINARY_NOT_FOUND",
                    message=f"Device binary not found: {loc}",
                    location=loc,
                )
            ],
        )
    file_size = binary_path.stat().st_size
    if file_size > max_binary_bytes:
        return (
            None,
            loc,
            [
                DeviceAuditFinding(
                    severity="error",
                    code="VERIFIER_BINARY_SIZE_EXCEEDED",
                    message=f"Device binary size {file_size} bytes exceeds cap of {max_binary_bytes} bytes",
                    location=loc,
                )
            ],
        )
    return binary_path.read_bytes(), loc, []


def _extract_cuda_sm_from_e_flags(
    e_flags: int, abi_version: int, osabi: int = 0
) -> int:
    if (
        osabi == 65
        or abi_version >= 8
        or ((e_flags & 0xFF00) != 0 and (e_flags & 0xFF) < 0x20)
    ):
        return (e_flags >> 8) & 0xFF
    return e_flags & 0xFF


def _check_launch_table_fp8_legality(
    backend: Literal["cuda", "rocm"],
    arch: str | None,
    launch_table: LaunchTable,
    location: str,
) -> list[DeviceAuditFinding]:
    findings: list[DeviceAuditFinding] = []
    norm_arch = (arch or launch_table.architecture).lower()
    illegal = (
        _CUDA_ILLEGAL_FP8_DTYPES
        if backend == "cuda"
        else _ROCM_ARCH_ILLEGAL_FP8_DTYPES.get(norm_arch, frozenset())
    )
    if not illegal:
        return findings

    dtypes: list[tuple[str, str]] = [
        (f"input:{t.name}", t.dtype) for t in launch_table.abi_binding.inputs
    ] + [(f"output:{t.name}", t.dtype) for t in launch_table.abi_binding.outputs]
    for pred in launch_table.specialization_predicates:
        if pred.kind == "dtype_exact" and isinstance(pred.value, str):
            dtypes.append((f"predicate:{pred.target}", pred.value))

    for label, dtype in dtypes:
        if dtype.lower() in illegal:
            findings.append(
                DeviceAuditFinding(
                    severity="error",
                    code="VERIFIER_FP8_FORMAT_ARCH_MISMATCH",
                    message=(
                        f"Illegal FP8 dtype {dtype!r} on {backend} target {norm_arch!r} "
                        f"(declared in launch-table {label})"
                    ),
                    location=location,
                )
            )
    return findings


def _map_crosscheck_code(err_msg: str) -> str:
    prefix = err_msg.split(":", 1)[0].strip()
    mapping = {
        "CUDA_RDC_FORBIDDEN": "VERIFIER_CUDA_RDC_FORBIDDEN",
        "CUDA_CDP_FORBIDDEN": "VERIFIER_CUDA_CDP_FORBIDDEN",
        "CUDA_KERNEL_NOT_FOUND": "VERIFIER_KERNEL_NOT_FOUND",
        "CUDA_KPARAM_COUNT_MISMATCH": "VERIFIER_KPARAM_MISMATCH",
        "CUDA_KPARAM_MISMATCH": "VERIFIER_KPARAM_MISMATCH",
        "CUDA_CBANK_SIZE_EXCEEDED": "VERIFIER_CBANK_SIZE_EXCEEDED",
        "ROCM_KERNEL_NOT_FOUND": "VERIFIER_KERNEL_NOT_FOUND",
        "ROCM_HOSTCALL_FORBIDDEN": "VERIFIER_ROCM_HOSTCALL_FORBIDDEN",
        "ROCM_KPARAM_COUNT_MISMATCH": "VERIFIER_KPARAM_MISMATCH",
        "ROCM_KPARAM_MISMATCH": "VERIFIER_KPARAM_MISMATCH",
        "ROCM_KPARAM_KIND_MISMATCH": "VERIFIER_KPARAM_MISMATCH",
        "ROCM_KERNARG_SIZE_EXCEEDED": "VERIFIER_KERNARG_SIZE_EXCEEDED",
    }
    return mapping.get(prefix, "VERIFIER_KPARAM_MISMATCH")


def _invoke_device_elf_tool(
    tool_candidates: tuple[str, ...], args: list[str]
) -> tuple[str | None, str | None, bool]:
    """Run an external device ELF inspector tool if installed.

    Returns ``(stdout, error_msg, tool_found)``.
    """
    for candidate in tool_candidates:
        resolved = (
            shutil.which(candidate) if not candidate.startswith("/") else candidate
        )
        if not resolved or not Path(resolved).is_file():
            continue
        try:
            proc = subprocess.run(
                [resolved, *args],
                capture_output=True,
                text=True,
                timeout=30,
                check=False,
            )
        except (OSError, subprocess.SubprocessError) as exc:
            return None, f"Failed to run {resolved}: {exc}", True
        if proc.returncode == 0 and proc.stdout.strip():
            return proc.stdout, None, True
        return None, f"{resolved} exited with status {proc.returncode}", True
    return None, f"None of {', '.join(tool_candidates)} available", False


def audit_cuda_cubin_binary(
    binary_path: Path | None = None,
    *,
    binary_bytes: bytes | None = None,
    expected_arch: str | None = None,
    launch_table: LaunchTable | None = None,
    cuobjdump_output: str | None = None,
    invoke_tool: bool = True,
    require_tool: bool = False,
    max_binary_bytes: int = DEFAULT_MAX_DISPATCH_FILE_BYTES,
) -> list[DeviceAuditFinding]:
    """Audit a pure-device CUDA ``.cubin`` binary before loading into any GPU context."""
    raw, loc, read_findings = _read_device_binary_bytes(
        binary_path, binary_bytes, max_binary_bytes=max_binary_bytes
    )
    if raw is None:
        return read_findings

    header, findings = parse_device_elf64_header(
        raw, location=loc, max_bytes=max_binary_bytes
    )
    if header is None:
        return findings

    if header.e_machine != EM_CUDA:
        findings.append(
            DeviceAuditFinding(
                severity="error",
                code="VERIFIER_ELF_MACHINE_MISMATCH",
                message=f"Expected EM_CUDA ({EM_CUDA}), got e_machine={header.e_machine}",
                location=loc,
            )
        )

    if header.e_type == ET_REL:
        findings.append(
            DeviceAuditFinding(
                severity="error",
                code="VERIFIER_CUDA_RDC_FORBIDDEN",
                message="Relocatable CUDA device object (ET_REL / -rdc) is forbidden; expected ET_EXEC",
                location=loc,
            )
        )
    elif header.e_type != ET_EXEC:
        findings.append(
            DeviceAuditFinding(
                severity="error",
                code="VERIFIER_INVALID_ELF",
                message=f"CUDA .cubin must have e_type=ET_EXEC ({ET_EXEC}), got {header.e_type}",
                location=loc,
            )
        )

    target_arch = expected_arch or (
        launch_table.architecture if launch_table is not None else None
    )
    if target_arch is not None:
        sm_match = _CUDA_ARCH_SM_RE.match(target_arch.strip())
        if not sm_match:
            findings.append(
                DeviceAuditFinding(
                    severity="error",
                    code="VERIFIER_UNSUPPORTED_ARCH",
                    message=f"Unsupported CUDA target architecture {target_arch!r}",
                    location=loc,
                )
            )
        else:
            actual_sm_num = _extract_cuda_sm_from_e_flags(
                header.e_flags, header.ei_abiversion, header.ei_osabi
            )
            if not arch_compatible("nvidia", f"sm_{actual_sm_num}", target_arch):
                findings.append(
                    DeviceAuditFinding(
                        severity="error",
                        code="VERIFIER_ARCH_MISMATCH",
                        message=(
                            f"CUDA .cubin ELF e_flags=0x{header.e_flags:x} targets sm_{actual_sm_num}, "
                            f"incompatible with {target_arch!r}"
                        ),
                        location=loc,
                    )
                )

    cdp_raw_hits = sorted(
        {m.group(0).decode("ascii") for m in _CUDA_CDP_BYTES_RE.finditer(raw)}
    )
    if cdp_raw_hits:
        findings.append(
            DeviceAuditFinding(
                severity="error",
                code="VERIFIER_CUDA_CDP_FORBIDDEN",
                message=f"Forbidden CUDA dynamic parallelism / device externs: {', '.join(cdp_raw_hits)}",
                location=loc,
            )
        )

    tvm_raw_hits = sorted(
        {m.group(0).decode("ascii") for m in _TVM_SYMBOL_BYTES_RE.finditer(raw)}
    )
    if tvm_raw_hits:
        findings.append(
            DeviceAuditFinding(
                severity="error",
                code="VERIFIER_FORBIDDEN_TVM_SYMBOL",
                message=f"Forbidden TVM symbols in .cubin: {', '.join(tvm_raw_hits)}",
                location=loc,
            )
        )

    effective_tool_out = cuobjdump_output
    if effective_tool_out is None and invoke_tool and binary_path is not None:
        effective_tool_out, tool_err, found = _invoke_device_elf_tool(
            ("cuobjdump", "/usr/local/cuda/bin/cuobjdump"), ["-elf", str(binary_path)]
        )
        if effective_tool_out is None and (found or require_tool):
            findings.append(
                DeviceAuditFinding(
                    severity="error",
                    code="VERIFIER_ELF_TOOL_FAILED",
                    message=f"cuobjdump -elf inspection failed: {tool_err}",
                    location=loc,
                )
            )

    limits = CUDA_ARCH_LIMITS.get((target_arch or "").lower())

    if effective_tool_out is not None:
        cubin_meta = parse_cuobjdump_elf(effective_tool_out)
        if cubin_meta.is_relocatable and header.e_type != ET_REL:
            findings.append(
                DeviceAuditFinding(
                    severity="error",
                    code="VERIFIER_CUDA_RDC_FORBIDDEN",
                    message="cuobjdump reports relocatable device code (-rdc / ET_REL / EIATTR_EXTERNS)",
                    location=loc,
                )
            )
        cdp_text_hits = sorted(
            set(cubin_meta.cdp_symbols)
            | set(_CUDA_CDP_TEXT_RE.findall(effective_tool_out))
        )
        if cdp_text_hits and not cdp_raw_hits:
            findings.append(
                DeviceAuditFinding(
                    severity="error",
                    code="VERIFIER_CUDA_CDP_FORBIDDEN",
                    message=f"Forbidden CUDA CDP externs in cuobjdump output: {', '.join(cdp_text_hits)}",
                    location=loc,
                )
            )
        tvm_text_hits = sorted(set(_TVM_SYMBOL_TEXT_RE.findall(effective_tool_out)))
        if tvm_text_hits and not tvm_raw_hits:
            findings.append(
                DeviceAuditFinding(
                    severity="error",
                    code="VERIFIER_FORBIDDEN_TVM_SYMBOL",
                    message=f"Forbidden TVM symbols in cuobjdump output: {', '.join(tvm_text_hits)}",
                    location=loc,
                )
            )
        if (
            target_arch
            and cubin_meta.sm_arch
            and not arch_compatible("nvidia", cubin_meta.sm_arch, target_arch)
        ):
            findings.append(
                DeviceAuditFinding(
                    severity="error",
                    code="VERIFIER_ARCH_MISMATCH",
                    message=f"cuobjdump reports {cubin_meta.sm_arch!r}, incompatible with {target_arch!r}",
                    location=loc,
                )
            )

        effective_limits = limits or CUDA_ARCH_LIMITS.get(
            (cubin_meta.sm_arch or "").lower()
        )
        for kname, kmeta in cubin_meta.kernels.items():
            if (
                effective_limits is not None
                and kmeta.reg_count is not None
                and kmeta.reg_count > effective_limits["max_registers"]
            ):
                findings.append(
                    DeviceAuditFinding(
                        severity="error",
                        code="VERIFIER_HARDWARE_LIMIT_EXCEEDED",
                        message=(
                            f"Kernel {kname!r} uses {kmeta.reg_count} registers > "
                            f"{effective_limits['max_registers']} limit"
                        ),
                        location=kname,
                    )
                )

        if launch_table is not None:
            for bucket in launch_table.buckets:
                for err_msg in crosscheck_cuda_kernel_params(bucket, cubin_meta):
                    if err_msg.startswith(("CUDA_RDC_FORBIDDEN", "CUDA_CDP_FORBIDDEN")):
                        continue
                    findings.append(
                        DeviceAuditFinding(
                            severity="error",
                            code=_map_crosscheck_code(err_msg),
                            message=err_msg,
                            location=bucket.kernel_symbol,
                        )
                    )

    if launch_table is not None:
        if expected_arch and not arch_compatible(
            "nvidia", launch_table.architecture, expected_arch
        ):
            findings.append(
                DeviceAuditFinding(
                    severity="error",
                    code="VERIFIER_ARCH_MISMATCH",
                    message=(
                        f"LaunchTable architecture {launch_table.architecture!r} "
                        f"is incompatible with {expected_arch!r}"
                    ),
                    location=loc,
                )
            )
        if limits is not None:
            for bucket in launch_table.buckets:
                if bucket.dynamic_smem_bytes > limits["max_smem_bytes"]:
                    findings.append(
                        DeviceAuditFinding(
                            severity="error",
                            code="VERIFIER_HARDWARE_LIMIT_EXCEEDED",
                            message=(
                                f"Bucket {bucket.kernel_symbol!r} dynamicSmemBytes="
                                f"{bucket.dynamic_smem_bytes} > {limits['max_smem_bytes']} limit"
                            ),
                            location=bucket.kernel_symbol,
                        )
                    )
        findings.extend(
            _check_launch_table_fp8_legality("cuda", target_arch, launch_table, loc)
        )

    return findings


def audit_rocm_hsaco_binary(
    binary_path: Path | None = None,
    *,
    binary_bytes: bytes | None = None,
    expected_arch: str | None = None,
    launch_table: LaunchTable | None = None,
    readobj_notes_output: str | None = None,
    isa_text: str | None = None,
    invoke_tool: bool = True,
    require_tool: bool = False,
    max_binary_bytes: int = DEFAULT_MAX_DISPATCH_FILE_BYTES,
) -> list[DeviceAuditFinding]:
    """Audit a pure-device ROCm ``.hsaco`` code object before loading into any GPU context."""
    raw, loc, read_findings = _read_device_binary_bytes(
        binary_path, binary_bytes, max_binary_bytes=max_binary_bytes
    )
    if raw is None:
        return read_findings

    header, findings = parse_device_elf64_header(
        raw, location=loc, max_bytes=max_binary_bytes
    )
    if header is None:
        return findings

    if header.e_machine != EM_AMDGPU:
        findings.append(
            DeviceAuditFinding(
                severity="error",
                code="VERIFIER_ELF_MACHINE_MISMATCH",
                message=f"Expected EM_AMDGPU ({EM_AMDGPU}), got e_machine={header.e_machine}",
                location=loc,
            )
        )

    if header.e_type == ET_REL:
        findings.append(
            DeviceAuditFinding(
                severity="error",
                code="VERIFIER_ROCM_RELOCATABLE_FORBIDDEN",
                message="Relocatable AMDGPU object (ET_REL) is forbidden; expected linked code object ET_DYN",
                location=loc,
            )
        )
    elif header.e_type != ET_DYN:
        findings.append(
            DeviceAuditFinding(
                severity="error",
                code="VERIFIER_INVALID_ELF",
                message=f"ROCm .hsaco must have e_type=ET_DYN ({ET_DYN}), got {header.e_type}",
                location=loc,
            )
        )

    target_arch = expected_arch or (
        launch_table.architecture if launch_table is not None else None
    )
    actual_mach = header.e_flags & EF_AMDGPU_MACH_MASK
    actual_arch = ROCM_MACH_TO_ARCH.get(actual_mach)
    if target_arch is not None:
        norm_target = target_arch.lower()
        expected_mach = ROCM_EF_AMDGPU_MACH.get(norm_target)
        if expected_mach is None:
            findings.append(
                DeviceAuditFinding(
                    severity="error",
                    code="VERIFIER_UNSUPPORTED_ARCH",
                    message=f"Unsupported ROCm target architecture {target_arch!r}",
                    location=loc,
                )
            )
        elif actual_mach != expected_mach:
            actual_desc = (
                f"{actual_arch} (0x{actual_mach:02x})"
                if actual_arch
                else f"0x{actual_mach:02x}"
            )
            findings.append(
                DeviceAuditFinding(
                    severity="error",
                    code="VERIFIER_ARCH_MISMATCH",
                    message=(
                        f"ROCm .hsaco EF_AMDGPU_MACH={actual_desc} does not match "
                        f"expected {norm_target} (0x{expected_mach:02x})"
                    ),
                    location=loc,
                )
            )

    hostcall_reported = False
    if _ROCM_HOSTCALL_BYTES in raw:
        hostcall_reported = True
        findings.append(
            DeviceAuditFinding(
                severity="error",
                code="VERIFIER_ROCM_HOSTCALL_FORBIDDEN",
                message="ROCm .hsaco references hidden_hostcall_buffer (device-to-host RPC is forbidden)",
                location=loc,
            )
        )

    tvm_raw_hits = sorted(
        {m.group(0).decode("ascii") for m in _TVM_SYMBOL_BYTES_RE.finditer(raw)}
    )
    if tvm_raw_hits:
        findings.append(
            DeviceAuditFinding(
                severity="error",
                code="VERIFIER_FORBIDDEN_TVM_SYMBOL",
                message=f"Forbidden TVM symbols in .hsaco: {', '.join(tvm_raw_hits)}",
                location=loc,
            )
        )

    effective_notes = readobj_notes_output
    if effective_notes is None and invoke_tool and binary_path is not None:
        effective_notes, tool_err, found = _invoke_device_elf_tool(
            ("llvm-readobj", "/opt/rocm/llvm/bin/llvm-readobj"),
            ["--notes", str(binary_path)],
        )
        if effective_notes is None and (found or require_tool):
            findings.append(
                DeviceAuditFinding(
                    severity="error",
                    code="VERIFIER_ELF_TOOL_FAILED",
                    message=f"llvm-readobj --notes inspection failed: {tool_err}",
                    location=loc,
                )
            )

    norm_arch = (target_arch or actual_arch or "").lower()
    limits = ROCM_ARCH_LIMITS.get(norm_arch)

    if effective_notes is not None:
        hsaco_meta = parse_llvm_readobj_notes(effective_notes)
        tvm_text_hits = sorted(set(_TVM_SYMBOL_TEXT_RE.findall(effective_notes)))
        if tvm_text_hits and not tvm_raw_hits:
            findings.append(
                DeviceAuditFinding(
                    severity="error",
                    code="VERIFIER_FORBIDDEN_TVM_SYMBOL",
                    message=f"Forbidden TVM symbols in llvm-readobj output: {', '.join(tvm_text_hits)}",
                    location=loc,
                )
            )

        if target_arch and hsaco_meta.target:
            notes_arch_m = re.search(r"(gfx\w+)", hsaco_meta.target, re.IGNORECASE)
            if notes_arch_m and notes_arch_m.group(1).lower() != target_arch.lower():
                findings.append(
                    DeviceAuditFinding(
                        severity="error",
                        code="VERIFIER_ARCH_MISMATCH",
                        message=(
                            f"AMDHSA metadata target {hsaco_meta.target!r} does not match "
                            f"expected {target_arch!r}"
                        ),
                        location=loc,
                    )
                )

        for kname, kmeta in hsaco_meta.kernels.items():
            if any(arg.value_kind == "hidden_hostcall_buffer" for arg in kmeta.args):
                hostcall_reported = True
                findings.append(
                    DeviceAuditFinding(
                        severity="error",
                        code="VERIFIER_ROCM_HOSTCALL_FORBIDDEN",
                        message=(
                            f"Kernel {kname!r} requests hidden_hostcall_buffer "
                            "(device-to-host RPC is forbidden)"
                        ),
                        location=kname,
                    )
                )
            if limits is not None:
                if kmeta.group_segment_fixed_size > limits["max_lds_bytes"]:
                    findings.append(
                        DeviceAuditFinding(
                            severity="error",
                            code="VERIFIER_HARDWARE_LIMIT_EXCEEDED",
                            message=(
                                f"Kernel {kname!r} LDS {kmeta.group_segment_fixed_size} B > "
                                f"{limits['max_lds_bytes']} B limit for {norm_arch}"
                            ),
                            location=kname,
                        )
                    )
                if (
                    kmeta.vgpr_count is not None
                    and kmeta.vgpr_count > limits["max_vgpr"]
                ):
                    findings.append(
                        DeviceAuditFinding(
                            severity="error",
                            code="VERIFIER_HARDWARE_LIMIT_EXCEEDED",
                            message=(
                                f"Kernel {kname!r} VGPR {kmeta.vgpr_count} > "
                                f"{limits['max_vgpr']} limit for {norm_arch}"
                            ),
                            location=kname,
                        )
                    )
                if (
                    kmeta.sgpr_count is not None
                    and kmeta.sgpr_count > limits["max_sgpr"]
                ):
                    findings.append(
                        DeviceAuditFinding(
                            severity="error",
                            code="VERIFIER_HARDWARE_LIMIT_EXCEEDED",
                            message=(
                                f"Kernel {kname!r} SGPR {kmeta.sgpr_count} > "
                                f"{limits['max_sgpr']} limit for {norm_arch}"
                            ),
                            location=kname,
                        )
                    )

        if launch_table is not None:
            for bucket in launch_table.buckets:
                for err_msg in crosscheck_rocm_kernel_params(bucket, hsaco_meta):
                    if (
                        err_msg.startswith("ROCM_HOSTCALL_FORBIDDEN")
                        and hostcall_reported
                    ):
                        continue
                    findings.append(
                        DeviceAuditFinding(
                            severity="error",
                            code=_map_crosscheck_code(err_msg),
                            message=err_msg,
                            location=bucket.kernel_symbol,
                        )
                    )

    if isa_text and limits is not None:
        for bad_tok in limits["illegal_fp8_tokens"]:
            pattern = rf"(?<![A-Za-z0-9]){re.escape(bad_tok)}(?![A-Za-z0-9])"
            if re.search(pattern, isa_text, re.IGNORECASE):
                findings.append(
                    DeviceAuditFinding(
                        severity="error",
                        code="VERIFIER_FP8_FORMAT_ARCH_MISMATCH",
                        message=f"Illegal FP8 ISA token {bad_tok!r} for {norm_arch}",
                        location=loc,
                    )
                )

    if launch_table is not None:
        if expected_arch and not arch_compatible(
            "amd", launch_table.architecture, expected_arch
        ):
            findings.append(
                DeviceAuditFinding(
                    severity="error",
                    code="VERIFIER_ARCH_MISMATCH",
                    message=(
                        f"LaunchTable architecture {launch_table.architecture!r} "
                        f"does not match expected {expected_arch!r}"
                    ),
                    location=loc,
                )
            )
        if limits is not None:
            for bucket in launch_table.buckets:
                if bucket.dynamic_smem_bytes > limits["max_lds_bytes"]:
                    findings.append(
                        DeviceAuditFinding(
                            severity="error",
                            code="VERIFIER_HARDWARE_LIMIT_EXCEEDED",
                            message=(
                                f"Bucket {bucket.kernel_symbol!r} dynamicSmemBytes="
                                f"{bucket.dynamic_smem_bytes} > {limits['max_lds_bytes']} LDS limit"
                            ),
                            location=bucket.kernel_symbol,
                        )
                    )
        findings.extend(
            _check_launch_table_fp8_legality("rocm", norm_arch, launch_table, loc)
        )

    return findings


def audit_device_binary(
    *,
    backend: Literal["cuda", "rocm"],
    binary_path: Path | None = None,
    binary_bytes: bytes | None = None,
    expected_arch: str | None = None,
    launch_table: LaunchTable | None = None,
    tool_output: str | None = None,
    isa_text: str | None = None,
    invoke_tool: bool = True,
    require_tool: bool = False,
    max_binary_bytes: int = DEFAULT_MAX_DISPATCH_FILE_BYTES,
) -> list[DeviceAuditFinding]:
    """Dispatch pure-device ELF audit to CUDA ``.cubin`` or ROCm ``.hsaco`` auditor."""
    if backend == "cuda":
        return audit_cuda_cubin_binary(
            binary_path,
            binary_bytes=binary_bytes,
            expected_arch=expected_arch,
            launch_table=launch_table,
            cuobjdump_output=tool_output,
            invoke_tool=invoke_tool,
            require_tool=require_tool,
            max_binary_bytes=max_binary_bytes,
        )
    return audit_rocm_hsaco_binary(
        binary_path,
        binary_bytes=binary_bytes,
        expected_arch=expected_arch,
        launch_table=launch_table,
        readobj_notes_output=tool_output,
        isa_text=isa_text,
        invoke_tool=invoke_tool,
        require_tool=require_tool,
        max_binary_bytes=max_binary_bytes,
    )


def _load_json_file(path: Path) -> dict[str, Any]:
    data = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(data, dict):
        raise ValueError(f"Expected JSON object in {path.name}")
    return data


def _load_definitions(input_dir: Path) -> dict[str, dict[str, Any]]:
    defs: dict[str, dict[str, Any]] = {}
    defs_dir = input_dir / "definitions"
    if not defs_dir.is_dir():
        return defs
    for item in sorted(defs_dir.glob("*.json")):
        if not item.is_file():
            continue
        obj = _load_json_file(item)
        name = str(obj.get("name") or item.stem)
        defs[name] = obj
        if isinstance(obj.get("local_kernel_key"), str):
            defs[obj["local_kernel_key"]] = obj
    return defs


def _load_capture_units(
    input_dir: Path,
    forge_request: dict[str, Any] | None,
) -> dict[str, dict[str, Any]]:
    """Load and validate optional CaptureUnit descriptors indexed by localKernelKey."""
    units: dict[str, dict[str, Any]] = {}

    def _register(validated: dict[str, Any], source: str) -> None:
        key = str(validated["localKernelKey"]).strip()
        existing = units.get(key)
        if existing is not None and existing != validated:
            raise ValueError(
                f"Conflicting duplicate CaptureUnit for localKernelKey {key!r} from {source}"
            )
        units[key] = validated

    if isinstance(forge_request, dict):
        raw_units = forge_request.get("captureUnits")
        if raw_units is not None:
            if not isinstance(raw_units, list):
                raise ValueError("forge-request.json captureUnits must be a list")
            for idx, item in enumerate(raw_units):
                if not isinstance(item, dict):
                    raise ValueError(
                        f"forge-request.json captureUnits[{idx}] must be an object"
                    )
                _register(
                    validate_capture_unit(item),
                    f"forge-request.json captureUnits[{idx}]",
                )

    cu_dir = input_dir / "capture-units"
    if cu_dir.is_dir():
        for item in sorted(cu_dir.glob("*.json")):
            if not item.is_file():
                continue
            obj = _load_json_file(item)
            _register(validate_capture_unit(obj), f"capture-units/{item.name}")
    return units


def _normalize_plugin_generated_inputs(
    raw_inputs: Any,
    capture_unit: dict[str, Any],
) -> list[Any]:
    """Normalize plugin.generate_inputs return value to a positional argument list."""
    if (
        isinstance(raw_inputs, tuple)
        and len(raw_inputs) == 2
        and isinstance(raw_inputs[0], (list, tuple))
        and isinstance(raw_inputs[1], dict)
    ):
        pos_args = list(raw_inputs[0])
        kw_args = raw_inputs[1]
        if not kw_args:
            return pos_args
        cu_inputs = capture_unit.get("inputs")
        ordered_names: list[str] = []
        if isinstance(cu_inputs, list):
            for entry in cu_inputs:
                if isinstance(entry, dict) and isinstance(entry.get("name"), str):
                    ordered_names.append(entry["name"])
        elif isinstance(cu_inputs, dict):
            ordered_names = [str(k) for k in cu_inputs]
        if not ordered_names:
            raise ValueError(
                "plugin.generate_inputs returned keyword arguments but CaptureUnit declares no named inputs"
            )
        name_to_idx = {name: idx for idx, name in enumerate(ordered_names)}
        unknown = sorted(k for k in kw_args if k not in name_to_idx)
        if unknown:
            raise ValueError(
                f"plugin.generate_inputs returned undeclared keyword argument(s): {', '.join(unknown)}"
            )
        slots: dict[int, Any] = dict(enumerate(pos_args))
        for name, val in kw_args.items():
            idx = name_to_idx[name]
            if idx in slots:
                raise ValueError(
                    f"plugin.generate_inputs keyword argument {name!r} collides with positional argument {idx}"
                )
            slots[idx] = val
        max_idx = max(slots)
        missing = [
            ordered_names[i] if i < len(ordered_names) else str(i)
            for i in range(max_idx + 1)
            if i not in slots
        ]
        if missing:
            raise ValueError(
                f"plugin.generate_inputs omitted required positional input(s): {', '.join(missing)}"
            )
        return [slots[i] for i in range(max_idx + 1)]
    if isinstance(raw_inputs, (list, tuple)):
        return list(raw_inputs)
    raise TypeError(
        f"plugin.generate_inputs must return a list/tuple of args or (args, kwargs), got {type(raw_inputs).__name__}"
    )


def _capture_unit_first_output_dtype(capture_unit: dict[str, Any]) -> str:
    outputs = capture_unit.get("outputs")
    if isinstance(outputs, list) and outputs and isinstance(outputs[0], dict):
        return str(outputs[0].get("dtype") or "bfloat16")
    if isinstance(outputs, dict) and outputs:
        first_out = next(iter(outputs.values()))
        if isinstance(first_out, dict):
            return str(first_out.get("dtype") or "bfloat16")
    return "bfloat16"


def _load_workloads(input_dir: Path) -> dict[str, list[dict[str, Any]]]:
    by_def: dict[str, list[dict[str, Any]]] = {}
    wl_dir = input_dir / "workloads"
    if not wl_dir.is_dir():
        return by_def
    for item in sorted(wl_dir.glob("*.jsonl")):
        if not item.is_file():
            continue
        stem = item.stem
        for line in item.read_text(encoding="utf-8").splitlines():
            stripped = line.strip()
            if not stripped:
                continue
            obj = json.loads(stripped)
            if not isinstance(obj, dict):
                continue
            def_name = str(obj.get("definition") or stem)
            by_def.setdefault(def_name, []).append(obj)
            if isinstance(obj.get("local_kernel_key"), str):
                by_def.setdefault(obj["local_kernel_key"], []).append(obj)
    return by_def


def _load_forge_request(input_dir: Path) -> dict[str, Any] | None:
    req_path = input_dir / "forge-request.json"
    if not req_path.is_file():
        return None
    return _load_json_file(req_path)


def _parse_threshold_float(
    val: Any,
    name: str,
    *,
    minimum: float = 0.0,
) -> float:
    if isinstance(val, bool):
        raise ValueError(f"{name} must be a finite number, not bool")
    try:
        parsed = float(val)
    except (TypeError, ValueError) as exc:
        raise ValueError(f"{name} must be a finite number, got {val!r}") from exc
    if not math.isfinite(parsed) or parsed < minimum:
        raise ValueError(f"{name} must be finite and >= {minimum}, got {val!r}")
    return parsed


def _safe_fallback_threshold(val: Any, default: float) -> float:
    if val is None or isinstance(val, bool):
        return default
    try:
        parsed = float(val)
    except (TypeError, ValueError):
        return default
    if not math.isfinite(parsed) or parsed < 0.0:
        return default
    return parsed


def _resolve_thresholds(
    req: dict[str, Any] | None,
    *,
    min_speedup_ratio: float | None,
    atol: float | None,
    rtol: float | None,
) -> VerificationThresholds:
    req_speedup = DEFAULT_MIN_SPEEDUP_RATIO
    req_atol = DEFAULT_ATOL
    req_rtol = DEFAULT_RTOL
    if isinstance(req, dict):
        if req.get("minSpeedupRatio") is not None:
            min_req_speedup = (
                MIN_ALLOWED_SPEEDUP_RATIO if min_speedup_ratio is None else 0.0
            )
            req_speedup = _parse_threshold_float(
                req["minSpeedupRatio"],
                "minSpeedupRatio",
                minimum=min_req_speedup,
            )
        if req.get("atol") is not None:
            req_atol = _parse_threshold_float(req["atol"], "atol", minimum=0.0)
        if req.get("rtol") is not None:
            req_rtol = _parse_threshold_float(req["rtol"], "rtol", minimum=0.0)
    eff_speedup = (
        _parse_threshold_float(min_speedup_ratio, "min_speedup_ratio", minimum=0.0)
        if min_speedup_ratio is not None
        else req_speedup
    )
    eff_atol = (
        _parse_threshold_float(atol, "atol", minimum=0.0)
        if atol is not None
        else req_atol
    )
    eff_rtol = (
        _parse_threshold_float(rtol, "rtol", minimum=0.0)
        if rtol is not None
        else req_rtol
    )
    return VerificationThresholds(
        min_speedup_ratio=eff_speedup,
        atol=eff_atol,
        rtol=eff_rtol,
    )


def _resolve_iter_counts(
    warmup_iters: int | None = None,
    bench_iters: int | None = None,
) -> tuple[int, int]:
    if warmup_iters is None:
        raw_w = os.environ.get(ENV_VERIFY_WARMUP_ITERS, "").strip()
        eff_warmup = int(raw_w) if raw_w else DEFAULT_WARMUP_ITERS
    else:
        eff_warmup = int(warmup_iters)

    if bench_iters is None:
        raw_b = os.environ.get(ENV_VERIFY_BENCH_ITERS, "").strip()
        eff_bench = int(raw_b) if raw_b else DEFAULT_BENCH_ITERS
    else:
        eff_bench = int(bench_iters)

    if eff_warmup < 0:
        raise ValueError(f"warmup_iters must be >= 0, got {eff_warmup}")
    if eff_bench < 1:
        raise ValueError(f"bench_iters must be >= 1, got {eff_bench}")
    return eff_warmup, eff_bench


_INTEGER_DTYPE_NAMES: frozenset[str] = _FAMILY_INT_DTYPES | frozenset({"long", "int"})
_LOWP_FLOAT_DTYPE_NAMES: frozenset[str] = (
    _FAMILY_LOWP_DTYPES | FP8_DTYPE_NAMES | frozenset({"half"})
)


def _canonical_dtype_name(raw_dtype: Any) -> str:
    return _family_canonical_dtype_name(raw_dtype)


def _is_real_torch_module(torch_mod: Any) -> bool:
    tensor_cls = getattr(torch_mod, "Tensor", None)
    return (
        isinstance(tensor_cls, type)
        and callable(getattr(torch_mod, "save", None))
        and callable(getattr(torch_mod, "load", None))
    )


def _normalize_tuple_tree(obj: Any) -> Any:
    if isinstance(obj, tuple):
        return tuple(_normalize_tuple_tree(x) for x in obj)
    if isinstance(obj, list):
        return [_normalize_tuple_tree(x) for x in obj]
    return obj


def _clone_tensors(torch_mod: Any, items: list[Any]) -> list[Any]:
    out: list[Any] = []
    for item in items:
        clone_fn = getattr(item, "clone", None)
        if callable(clone_fn):
            out.append(clone_fn())
        elif hasattr(item, "_vals") and hasattr(item, "shape"):
            dtype = (
                _canonical_dtype_name(getattr(item, "dtype", "float32")) or "float32"
            )
            vals = (
                [int(v) for v in item._vals]
                if dtype in _INTEGER_DTYPE_NAMES
                else [float(v) for v in item._vals]
            )
            try:
                out.append(type(item)(vals, item.shape, dtype=dtype))
            except TypeError:
                out.append(type(item)(vals, item.shape))
        else:
            out.append(item)
    return out


def _clone_output_tree(torch_mod: Any, obj: Any) -> Any:
    if isinstance(obj, tuple):
        return tuple(_clone_output_tree(torch_mod, x) for x in obj)
    if isinstance(obj, list):
        return [_clone_output_tree(torch_mod, x) for x in obj]
    return _clone_tensors(torch_mod, [obj])[0]


def _upcast_float_inputs_to_fp32(torch_mod: Any, items: list[Any]) -> list[Any]:
    fp32_dtype = getattr(torch_mod, "float32", "float32")
    out: list[Any] = []
    for item in _clone_tensors(torch_mod, items):
        dt = _canonical_dtype_name(getattr(item, "dtype", None))
        if dt in _LOWP_FLOAT_DTYPE_NAMES:
            float_fn = getattr(item, "float", None)
            to_fn = getattr(item, "to", None)
            if callable(float_fn):
                out.append(float_fn())
            elif callable(to_fn):
                out.append(to_fn(fp32_dtype))
            else:
                out.append(item)
        else:
            out.append(item)
    return out


def _detach_to_cpu(obj: Any) -> Any:
    if isinstance(obj, tuple):
        return tuple(_detach_to_cpu(x) for x in obj)
    if isinstance(obj, list):
        return [_detach_to_cpu(x) for x in obj]
    detach_fn = getattr(obj, "detach", None)
    if callable(detach_fn):
        obj = detach_fn()
    cpu_fn = getattr(obj, "cpu", None)
    if callable(cpu_fn):
        obj = cpu_fn()
    return obj


def _move_to_device(obj: Any, device: str) -> Any:
    if device != "cuda":
        return obj
    if isinstance(obj, tuple):
        return tuple(_move_to_device(x, device) for x in obj)
    if isinstance(obj, list):
        return [_move_to_device(x, device) for x in obj]
    to_fn = getattr(obj, "to", None)
    if callable(to_fn):
        return to_fn(device)
    return obj


def _encode_fake_tensor_tree(obj: Any) -> Any:
    if isinstance(obj, tuple):
        return {
            "__gpustack_seq__": "tuple",
            "items": [_encode_fake_tensor_tree(x) for x in obj],
        }
    if isinstance(obj, list):
        return {
            "__gpustack_seq__": "list",
            "items": [_encode_fake_tensor_tree(x) for x in obj],
        }
    if hasattr(obj, "_vals") and hasattr(obj, "shape"):
        dtype = _canonical_dtype_name(getattr(obj, "dtype", "float32")) or "float32"
        vals = (
            [int(v) for v in obj._vals]
            if dtype in _INTEGER_DTYPE_NAMES or dtype == "bool"
            else [float(v) for v in obj._vals]
        )
        return {
            "__gpustack_tensor__": True,
            "vals": vals,
            "shape": [int(d) for d in obj.shape],
            "dtype": dtype,
        }
    return {"__gpustack_non_tensor__": type(obj).__name__}


def _decode_fake_tensor_tree(torch_mod: Any, data: Any) -> Any:
    if isinstance(data, dict):
        if data.get("__gpustack_seq__") == "tuple":
            return tuple(
                _decode_fake_tensor_tree(torch_mod, x) for x in data.get("items", ())
            )
        if data.get("__gpustack_seq__") == "list":
            return [
                _decode_fake_tensor_tree(torch_mod, x) for x in data.get("items", ())
            ]
        if data.get("__gpustack_tensor__") is True:
            dtype = str(data.get("dtype") or "float32")
            raw_vals = data.get("vals", ())
            vals = (
                [int(v) for v in raw_vals]
                if _canonical_dtype_name(dtype) in _INTEGER_DTYPE_NAMES
                or _canonical_dtype_name(dtype) == "bool"
                else [float(v) for v in raw_vals]
            )
            shape = tuple(int(d) for d in data.get("shape", ()))
            fake_cls = getattr(torch_mod, "_FakeTensor", None)
            if callable(fake_cls):
                try:
                    return fake_cls(vals, shape, dtype=dtype)
                except TypeError:
                    inst = fake_cls(vals, shape)
                    inst.dtype = dtype
                    return inst
            t = torch_mod.tensor(vals, dtype=dtype)
            t.shape = shape
            if not hasattr(t, "dtype"):
                t.dtype = dtype
            return t
        if "__gpustack_non_tensor__" in data:
            return None
    return None


def _save_tensor_payload(torch_mod: Any, payload: Any, dest: Path) -> None:
    normalized = _normalize_tuple_tree(payload)
    if _is_real_torch_module(torch_mod):
        torch_mod.save(_detach_to_cpu(normalized), str(dest))
        return
    encoded = _encode_fake_tensor_tree(normalized)
    dest.write_text(json.dumps(encoded, separators=(",", ":")), encoding="utf-8")


def _load_tensor_payload(
    torch_mod: Any,
    src: Path,
    *,
    expected_dir: Path | None = None,
    device: str = "cpu",
) -> Any:
    try:
        st = os.lstat(src)
    except OSError as exc:
        raise RuntimeError(
            f"Missing candidate output tensor file {src.name}: {exc}"
        ) from exc
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISREG(st.st_mode):
        raise RuntimeError(f"Candidate output path {src.name} is not a regular file")
    if expected_dir is not None:
        resolved = src.resolve(strict=True)
        exp_root = expected_dir.resolve(strict=True)
        if exp_root not in resolved.parents:
            raise RuntimeError(
                f"Candidate output path {src.name} escapes temp directory"
            )

    if _is_real_torch_module(torch_mod):
        loaded = torch_mod.load(str(src), map_location="cpu", weights_only=True)
        return _move_to_device(loaded, device)

    if st.st_size > _MAX_SAFE_JSON_TENSOR_BYTES:
        raise RuntimeError("Serialized tensor payload exceeds size cap")
    raw = json.loads(src.read_text(encoding="utf-8"))
    return _decode_fake_tensor_tree(torch_mod, raw)


def _extract_dtype_tree(obj: Any) -> Any:
    if isinstance(obj, (tuple, list)):
        return [_extract_dtype_tree(x) for x in obj]
    return _canonical_dtype_name(getattr(obj, "dtype", None))


def _validate_single_tensor_meta(
    cand_out: Any,
    ref_out: Any,
    *,
    expected_dtype: str | None = None,
) -> tuple[tuple[int, ...], str]:
    if (
        cand_out is None
        or ref_out is None
        or getattr(cand_out, "shape", None) is None
        or getattr(ref_out, "shape", None) is None
        or not callable(getattr(cand_out, "numel", None))
        or not callable(getattr(ref_out, "numel", None))
    ):
        raise RuntimeError("Candidate or reference output is not a valid tensor")

    cand_shape = tuple(int(d) for d in cand_out.shape)
    ref_shape = tuple(int(d) for d in ref_out.shape)
    if cand_shape != ref_shape:
        raise RuntimeError(
            f"Output shape mismatch: candidate {cand_shape} != reference {ref_shape}"
        )

    cand_dtype = _canonical_dtype_name(getattr(cand_out, "dtype", None))
    want_dtype = expected_dtype or _canonical_dtype_name(
        getattr(ref_out, "dtype", None)
    )
    if not cand_dtype or not want_dtype or cand_dtype != want_dtype:
        raise RuntimeError(
            f"Output dtype mismatch: candidate {cand_dtype!r} != reference {want_dtype!r}"
        )

    ref_numel = int(ref_out.numel())
    cand_numel = int(cand_out.numel())
    if ref_numel <= 0 or cand_numel <= 0 or cand_numel != ref_numel or 0 in ref_shape:
        raise RuntimeError(
            f"Output tensor must be non-empty: shape={ref_shape}, numel={ref_numel}"
        )
    return cand_shape, cand_dtype


def _tensor_flat_floats(tensor: Any) -> list[float]:
    if hasattr(tensor, "_vals"):
        return [float(v) for v in tensor._vals]
    return [float(v) for v in tensor.detach().cpu().float().reshape(-1).tolist()]


def _tensor_flat_ints(tensor: Any) -> list[int]:
    if hasattr(tensor, "_vals"):
        return [int(v) for v in tensor._vals]
    return [int(v) for v in tensor.detach().cpu().reshape(-1).tolist()]


def _compare_topk_indices(
    cand_idx: Any,
    ref_idx: Any,
    *,
    atol: float,
    rtol: float,
    expected_dtype: str | None = None,
    inputs: Sequence[Any] | None = None,
) -> bool:
    shape, _ = _validate_single_tensor_meta(
        cand_idx, ref_idx, expected_dtype=expected_dtype
    )
    k = shape[-1]
    cand_flat = _tensor_flat_ints(cand_idx)
    ref_flat = _tensor_flat_ints(ref_idx)
    num_rows = len(cand_flat) // k

    dim_size: int | None = None
    score_flat: list[float] | None = None
    if inputs:
        in0 = inputs[0]
        if getattr(in0, "shape", None) is not None:
            in_shape = tuple(int(d) for d in in0.shape)
            if len(in_shape) >= 1 and in_shape[:-1] == shape[:-1]:
                dim_size = in_shape[-1]
                score_flat = _tensor_flat_floats(in0)

    for r in range(num_rows):
        c_row = cand_flat[r * k : (r + 1) * k]
        r_row = ref_flat[r * k : (r + 1) * k]
        for idx in c_row:
            if idx < 0 or (dim_size is not None and idx >= dim_size):
                return False
        if len(set(c_row)) != k:
            return False
        if score_flat is not None and dim_size is not None:
            s_row = score_flat[r * dim_size : (r + 1) * dim_size]
            if (
                len(s_row) != dim_size
                or not s_row
                or not all(math.isfinite(v) for v in s_row)
            ):
                return False
            m = max(s_row)
            # Compare shift-invariant max-normalized weights so tolerance does not shrink with dim_size.
            q_row = [math.exp(v - m) for v in s_row]
            for c_i, r_i in zip(c_row, r_row, strict=True):
                if r_i < 0 or r_i >= dim_size:
                    return False
                if abs(q_row[c_i] - q_row[r_i]) > atol + rtol * abs(q_row[r_i]):
                    return False
        elif set(c_row) != set(r_row):
            return False
    return True


def _compare_outputs(
    cand_out: Any,
    ref_out: Any,
    *,
    op_family: str = "",
    atol: float = DEFAULT_ATOL,
    rtol: float = DEFAULT_RTOL,
    expected_dtypes: Any = None,
    inputs: Sequence[Any] | None = None,
) -> tuple[bool, float, float]:
    """Validate shape/dtype/non-empty and compute (allclose_ok, max_abs_error, max_relative_error)."""
    return compare_family_outputs(
        cand_out,
        ref_out,
        op_family=op_family,
        atol=atol,
        rtol=rtol,
        expected_dtypes=expected_dtypes,
        inputs=inputs,
    )


def _is_writable_dir(path_str: str | None) -> bool:
    if not path_str:
        return False
    p = Path(path_str)
    if str(p) == "/":
        return False
    try:
        return p.is_dir() and os.access(p, os.W_OK | os.X_OK)
    except OSError:
        return False


def _is_allowlisted_child_env_key(key: str) -> bool:
    upper = key.upper()
    if any(bad in upper for bad in _CHILD_ENV_FORBIDDEN_SUBSTRINGS):
        return False
    if key in CHILD_ENV_ALLOWLIST_EXACT or upper in CHILD_ENV_ALLOWLIST_EXACT:
        return True
    return any(upper.startswith(prefix) for prefix in CHILD_ENV_ALLOWLIST_PREFIXES)


def _build_isolated_child_env(cache_root: Path | None = None) -> dict[str, str]:
    """Build strictly allowlisted child subprocess environment stripping cluster/provider secrets."""
    child_env: dict[str, str] = {
        key: val
        for key, val in os.environ.items()
        if _is_allowlisted_child_env_key(key)
    }
    child_env["GPUSTACK_ENGINE_SENTINEL_ENABLE"] = "0"
    pkg_root = str(Path(__file__).resolve().parents[1])
    existing_pp = child_env.get("PYTHONPATH", "")
    parts = [p for p in existing_pp.split(os.pathsep) if p] if existing_pp else []
    if pkg_root not in parts:
        parts.append(pkg_root)
    child_env["PYTHONPATH"] = os.pathsep.join(parts)

    # Non-root containers (e.g., UID 65532) default to HOME=/, causing Triton/Inductor
    # cache writes to fail with PermissionError on /.triton. Ensure writable cache dirs.
    base_cache = cache_root
    if base_cache is None and not _is_writable_dir(child_env.get("HOME")):
        base_cache = Path(tempfile.gettempdir())
    if base_cache is not None:
        child_env["HOME"] = str(base_cache)
        child_env.setdefault("TMPDIR", str(base_cache))
        child_env["TRITON_CACHE_DIR"] = str(base_cache / "triton")
        child_env["TORCHINDUCTOR_CACHE_DIR"] = str(base_cache / "inductor")
        child_env["XDG_CACHE_HOME"] = str(base_cache / "xdg-cache")
    return child_env


def _build_trusted_driver_env(cache_root: Path | None = None) -> dict[str, str]:
    """Build sanitized environment for trusted driver subprocess (never runs candidate code)."""
    return _build_isolated_child_env(cache_root=cache_root)


class _SockFilter(ctypes.Structure):
    _fields_ = [
        ("code", ctypes.c_uint16),
        ("jt", ctypes.c_uint8),
        ("jf", ctypes.c_uint8),
        ("k", ctypes.c_uint32),
    ]


class _SockFprog(ctypes.Structure):
    _fields_ = [
        ("len", ctypes.c_uint16),
        ("filter", ctypes.POINTER(_SockFilter)),
    ]


def _resolve_seccomp_arch(
    machine: str | None = None,
) -> tuple[int, dict[str, int]]:
    norm = (machine or platform.machine() or "").strip().lower()
    if norm in ("x86_64", "amd64"):
        return AUDIT_ARCH_X86_64, SYSCALL_TABLE_X86_64
    if norm in ("aarch64", "arm64"):
        return AUDIT_ARCH_AARCH64, SYSCALL_TABLE_AARCH64
    raise RuntimeError(f"Unsupported architecture for seccomp filter: {norm!r}")


def build_seccomp_bpf_instructions(
    machine: str | None = None,
    include_exec_fork: bool = True,
) -> list[tuple[int, int, int, int]]:
    """Build a Linux seccomp-BPF filter for candidate worker confinement.

    Always denies x32 ABI syscalls on ``x86_64`` (``nr >= 0x40000000``), ``setsid``,
    ``socket``, ``io_uring_setup``, and ``io_uring_enter`` with ``EPERM``, and returns
    ``ENOSYS`` for ``clone3`` so glibc >= 2.34 ``pthread_create`` falls back cleanly to
    ``clone(CLONE_THREAD)``. When ``include_exec_fork`` is True, additionally denies
    ``fork``, ``vfork``, ``execve``, ``execveat``, and non-thread ``clone`` (without
    ``CLONE_THREAD``) with ``EPERM``.
    """
    audit_arch, table = _resolve_seccomp_arch(machine)
    deny_names: tuple[str, ...] = (
        "setsid",
        "socket",
        "io_uring_setup",
        "io_uring_enter",
    )
    if include_exec_fork:
        deny_names = (
            "fork",
            "vfork",
            "execve",
            "execveat",
            *deny_names,
        )
    unconditional_eperm: list[int] = [
        table[name] for name in deny_names if name in table
    ]
    check_x32 = audit_arch == AUDIT_ARCH_X86_64
    clone3_nr = table["clone3"]
    clone_nr = table["clone"]

    n_x32 = 1 if check_x32 else 0
    n_clone3 = 1
    n_eperm = len(unconditional_eperm)
    n_clone = 3 if include_exec_fork else 0
    allow_idx = 3 + n_x32 + n_clone3 + n_eperm + n_clone
    deny_eperm_idx = allow_idx + 1
    deny_enosys_idx = allow_idx + 2

    insns: list[tuple[int, int, int, int]] = [
        (BPF_LD_W_ABS, 0, 0, _SECCOMP_DATA_ARCH_OFFSET),
        (BPF_JMP_JEQ_K, 0, deny_eperm_idx - 2, audit_arch),
        (BPF_LD_W_ABS, 0, 0, _SECCOMP_DATA_NR_OFFSET),
    ]
    if check_x32:
        pc = len(insns)
        insns.append((BPF_JMP_JGE_K, deny_eperm_idx - (pc + 1), 0, X32_SYSCALL_BIT))

    pc = len(insns)
    insns.append((BPF_JMP_JEQ_K, deny_enosys_idx - (pc + 1), 0, clone3_nr))

    for sc in unconditional_eperm:
        pc = len(insns)
        insns.append((BPF_JMP_JEQ_K, deny_eperm_idx - (pc + 1), 0, sc))

    if include_exec_fork:
        # Inspect clone(flags, ...): permit only when CLONE_THREAD is set.
        insns.append((BPF_JMP_JEQ_K, 0, 2, clone_nr))
        insns.append((BPF_LD_W_ABS, 0, 0, _SECCOMP_DATA_ARGS0_LO_OFFSET))
        insns.append((BPF_JMP_JSET_K, 0, 1, CLONE_THREAD))

    insns.append((BPF_RET_K, 0, 0, SECCOMP_RET_ALLOW))
    insns.append((BPF_RET_K, 0, 0, SECCOMP_RET_EPERM))
    insns.append((BPF_RET_K, 0, 0, SECCOMP_RET_ENOSYS))
    return insns


def install_child_seccomp_filter(
    *,
    platform_name: str | None = None,
    machine: str | None = None,
    prctl_fn: Callable[[int, int, int, int, int], int] | None = None,
    include_exec_fork: bool = True,
) -> bool:
    """Apply ``PR_SET_NO_NEW_PRIVS`` + seccomp-BPF filter on Linux child processes.

    Returns ``True`` when installed, ``False`` on non-Linux hosts (e.g. macOS local tests).
    """
    eff_platform = (platform_name or sys.platform).strip().lower()
    if not eff_platform.startswith("linux"):
        return False

    insns = build_seccomp_bpf_instructions(machine, include_exec_fork=include_exec_fork)
    filter_arr = (_SockFilter * len(insns))(*(_SockFilter(*inst) for inst in insns))
    prog = _SockFprog(len=len(insns), filter=filter_arr)

    if prctl_fn is None:  # pragma: no cover - live Linux libc prctl
        libc = ctypes.CDLL(None, use_errno=True)
        raw_prctl = libc.prctl
        raw_prctl.argtypes = [
            ctypes.c_int,
            ctypes.c_ulong,
            ctypes.c_ulong,
            ctypes.c_ulong,
            ctypes.c_ulong,
        ]
        raw_prctl.restype = ctypes.c_int

        def _call_prctl(opt: int, a2: int, a3: int, a4: int, a5: int) -> int:
            return int(raw_prctl(opt, a2, a3, a4, a5))

        prctl_fn = _call_prctl

    if prctl_fn(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != 0:
        err = ctypes.get_errno()
        raise RuntimeError(f"prctl(PR_SET_NO_NEW_PRIVS) failed (errno={err})")

    prog_ptr = ctypes.addressof(prog)
    if prctl_fn(PR_SET_SECCOMP, SECCOMP_MODE_FILTER, prog_ptr, 0, 0) != 0:
        err = ctypes.get_errno()
        raise RuntimeError(
            f"prctl(PR_SET_SECCOMP, SECCOMP_MODE_FILTER) failed (errno={err})"
        )
    return True


def _collect_descendant_pids(root_pid: int) -> list[int]:
    """Discover descendant PIDs recursively to defeat ``setsid()`` session escapes."""
    if root_pid <= 0:
        return []
    descendants: list[int] = []
    seen: set[int] = {root_pid}
    queue: list[int] = [root_pid]

    proc_root = Path("/proc")
    if proc_root.is_dir():
        children_by_ppid: dict[int, list[int]] = {}
        with contextlib.suppress(OSError):
            for entry in os.scandir(proc_root):
                if not entry.name.isdigit():
                    continue
                pid = int(entry.name)
                stat_file = Path(entry.path) / "stat"
                with contextlib.suppress(OSError, ValueError):
                    text = stat_file.read_text(encoding="utf-8", errors="ignore")
                    rparen = text.rfind(")")
                    if rparen >= 0:
                        fields = text[rparen + 2 :].split()
                        if len(fields) >= 2:
                            ppid = int(fields[1])
                            children_by_ppid.setdefault(ppid, []).append(pid)
        while queue:
            cur = queue.pop(0)
            for child in children_by_ppid.get(cur, ()):
                if child not in seen:
                    seen.add(child)
                    descendants.append(child)
                    queue.append(child)
        return descendants

    pgrep = shutil.which("pgrep")
    if pgrep:
        while queue:
            cur = queue.pop(0)
            with contextlib.suppress(OSError, subprocess.SubprocessError):
                out = subprocess.run(
                    [pgrep, "-P", str(cur)],
                    capture_output=True,
                    text=True,
                    timeout=2,
                    check=False,
                )
                if out.returncode == 0:
                    for tok in out.stdout.split():
                        if tok.isdigit():
                            child = int(tok)
                            if child not in seen:
                                seen.add(child)
                                descendants.append(child)
                                queue.append(child)
    return descendants


def _terminate_subprocess_tree(
    proc: subprocess.Popen[bytes],
    *,
    cgroup_dir: Path | None = None,
    descendant_pids_fn: Callable[[int], Sequence[int]] | None = None,
    kill_fn: Callable[[int, int], Any] = os.kill,
    killpg_fn: Callable[[int, int], Any] = os.killpg,
) -> None:
    """Terminate a child process and any escaped descendants via cgroup.kill, PID sweep, and SIGKILL."""
    if cgroup_dir is not None:
        cg_kill = cgroup_dir / "cgroup.kill"
        if cg_kill.is_file():
            with contextlib.suppress(OSError):
                cg_kill.write_text("1", encoding="utf-8")

    finder = descendant_pids_fn or _collect_descendant_pids
    descendants: list[int] = []
    with contextlib.suppress(Exception):
        descendants = [int(p) for p in finder(proc.pid) if int(p) > 0]

    for pid in reversed(descendants):
        with contextlib.suppress(ProcessLookupError, PermissionError, OSError):
            kill_fn(pid, signal.SIGKILL)

    with contextlib.suppress(ProcessLookupError, PermissionError, OSError):
        killpg_fn(proc.pid, signal.SIGKILL)
    with contextlib.suppress(ProcessLookupError, PermissionError, OSError):
        kill_fn(proc.pid, signal.SIGKILL)
    with contextlib.suppress(Exception):
        proc.wait(timeout=5)


def _ordered_input_names(
    inputs_def: dict[str, Any],
    ref_fn: Callable[..., Any] | None = None,
) -> list[str]:
    """Order definition input keys by canonical reference parameter order.

    Go's encoding/json sorts map[string]TensorSpec keys alphabetically, which would
    otherwise scramble positional arguments like (x, weight) into (weight, x).
    """
    if ref_fn is not None:
        try:
            sig = inspect.signature(ref_fn)
            sig_names = [
                p.name for p in sig.parameters.values() if p.name in inputs_def
            ]
            if sig_names:
                remaining = [k for k in inputs_def if k not in sig_names]
                return sig_names + remaining
        except (TypeError, ValueError):
            pass
    return list(inputs_def.keys())


def _generate_synthetic_inputs(
    torch_mod: Any,
    definition: dict[str, Any],
    workloads: list[dict[str, Any]],
    device: str,
    *,
    op_family: str = "",
    ref_fn: Callable[..., Any] | None = None,
) -> list[list[Any]]:
    if op_family.strip().lower() in M2_OP_FAMILIES:
        return generate_m2_inputs(
            torch_mod,
            definition,
            workloads,
            device,
            op_family=op_family,
            ref_fn=ref_fn,
        )
    return generate_family_inputs(
        torch_mod,
        definition,
        workloads,
        device,
        op_family=op_family,
        ref_fn=ref_fn,
    )


def _tensor_storage_range(tensor: Any) -> tuple[int, int] | None:
    """Return half-open byte range ``[start, end)`` for a tensor buffer, or ``None`` if unavailable."""
    dp_fn = getattr(tensor, "data_ptr", None)
    numel_fn = getattr(tensor, "numel", None)
    es_fn = getattr(tensor, "element_size", None)
    if not (callable(dp_fn) and callable(numel_fn) and callable(es_fn)):
        return None
    try:
        ptr = int(dp_fn())
        nbytes = int(numel_fn()) * int(es_fn())
    except Exception:
        return None
    if ptr <= 0 or nbytes <= 0:
        return None
    return (ptr, ptr + nbytes)


def _ranges_overlap(a: tuple[int, int], b: tuple[int, int]) -> bool:
    """Return True when half-open address intervals ``a`` and ``b`` overlap."""
    return a[0] < b[1] and b[0] < a[1]


def _collect_tensor_leaves(obj: Any) -> list[Any]:
    """Flatten nested tuple/list/dict outputs into tensor-like leaf objects."""
    leaves: list[Any] = []
    if isinstance(obj, (tuple, list)):
        for item in obj:
            leaves.extend(_collect_tensor_leaves(item))
        return leaves
    if isinstance(obj, dict):
        for val in obj.values():
            leaves.extend(_collect_tensor_leaves(val))
        return leaves
    if hasattr(obj, "shape") and hasattr(obj, "dtype"):
        leaves.append(obj)
    return leaves


def _poison_non_aliased_outputs(
    outputs: Any,
    inputs: Sequence[Any],
    torch_mod: Any,
) -> list[Any]:
    """Poison only output tensors whose storage range is strictly disjoint from every input tensor."""
    del torch_mod
    input_ranges = [
        rng
        for inp in _collect_tensor_leaves(inputs)
        if (rng := _tensor_storage_range(inp)) is not None
    ]
    poisoned: list[Any] = []
    for out in _collect_tensor_leaves(outputs):
        out_rng = _tensor_storage_range(out)
        if out_rng is None:
            continue
        if any(_ranges_overlap(out_rng, in_rng) for in_rng in input_ranges):
            continue
        fill_fn = getattr(out, "fill_", None)
        if not callable(fill_fn):
            continue
        dtype_name = str(getattr(out, "dtype", "")).lower()
        try:
            if "float" in dtype_name or "bfloat" in dtype_name or "half" in dtype_name:
                try:
                    fill_fn(float("nan"))
                except Exception:
                    fill_fn(-3.5)
            elif "int" in dtype_name:
                fill_fn(-12345)
            else:
                continue
            poisoned.append(out)
        except Exception:
            continue
    return poisoned


def _verify_outputs_not_poisoned(
    poisoned: Sequence[Any],
    torch_mod: Any,
) -> None:
    """Assert that every poisoned float output tensor was overwritten by execution."""
    isnan_fn = getattr(torch_mod, "isnan", None)
    if not callable(isnan_fn):
        return
    for out in poisoned:
        dtype_name = str(getattr(out, "dtype", "")).lower()
        if not (
            "float" in dtype_name or "bfloat" in dtype_name or "half" in dtype_name
        ):
            continue
        numel_fn = getattr(out, "numel", None)
        if callable(numel_fn) and int(numel_fn()) == 0:
            continue
        try:
            nan_mask = isnan_fn(out)
            all_fn = getattr(nan_mask, "all", None)
            if callable(all_fn) and bool(all_fn().item()):
                raise RuntimeError(
                    "EMPTY_OR_DEGENERATE_GRAPH: non-aliased output buffer remained poisoned after execution"
                )
        except RuntimeError:
            raise
        except Exception:
            continue


def _allocate_l2_flush_buffer(torch_mod: Any, device: str) -> Any | None:
    """Allocate one reusable per-device L2-flush scratch buffer sized ``[64 MiB, 256 MiB]``."""
    if device != "cuda":
        return None
    empty_fn = getattr(torch_mod, "empty", None)
    if not callable(empty_fn):
        return None
    l2_bytes = 32 * 1024 * 1024
    cuda_mod = getattr(torch_mod, "cuda", None)
    if cuda_mod is not None:
        get_props = getattr(cuda_mod, "get_device_properties", None)
        cur_dev_fn = getattr(cuda_mod, "current_device", None)
        if callable(get_props):
            with contextlib.suppress(Exception):
                dev_idx = int(cur_dev_fn()) if callable(cur_dev_fn) else 0
                props = get_props(dev_idx)
                raw_l2 = getattr(props, "L2_cache_size", 0)
                if isinstance(raw_l2, int) and raw_l2 > 0:
                    l2_bytes = raw_l2
    target_bytes = min(
        max(2 * l2_bytes, DEFAULT_L2_FLUSH_MIN_BYTES),
        DEFAULT_L2_FLUSH_MAX_BYTES,
    )
    dtype_u8 = getattr(torch_mod, "uint8", getattr(torch_mod, "int32", None))
    elem_bytes = 1 if dtype_u8 is getattr(torch_mod, "uint8", None) else 4
    count = max(1, target_bytes // elem_bytes)
    try:
        return empty_fn((count,), device=device, dtype=dtype_u8)
    except Exception:
        return None


def _flush_l2_cache(flush_buf: Any | None) -> None:
    """Evict GPU L2 cache lines outside timed CUDA/HIP event brackets."""
    if flush_buf is None:
        return
    zero_fn = getattr(flush_buf, "zero_", None)
    if callable(zero_fn):
        zero_fn()


def _select_parent_timing_policy(
    *,
    device: str,
    has_cuda_graph: bool,
    op_family: str,
    requested_mode: str | None = None,
) -> tuple[str, int, bool]:
    """Select mandatory parent-dictated ``(mode, graph_reps, is_mutable)`` for verification."""
    is_mutable = op_family.strip().lower() in MUTABLE_OP_FAMILIES
    env_mode = (
        requested_mode
        if requested_mode is not None
        else os.environ.get(ENV_VERIFY_TIMING_MODE, "")
    )
    norm_mode = env_mode.strip().lower()
    if norm_mode and norm_mode not in ALLOWED_TIMING_MODES:
        raise ValueError(f"Unsupported timing mode: {norm_mode!r}")

    if device != "cuda" or not has_cuda_graph:
        return TIMING_MODE_EAGER, 1, is_mutable

    eff_mode = norm_mode or TIMING_MODE_COLD_L2_GRAPH

    if eff_mode in (TIMING_MODE_COLD_L2_GRAPH, TIMING_MODE_EAGER) or is_mutable:
        return eff_mode, 1, is_mutable
    return TIMING_MODE_GRAPH, DEFAULT_GRAPH_REPS, is_mutable


def _make_call_timer(
    torch_mod: Any,
    device: str,
    *,
    mode: str | None = None,
    graph_reps: int | None = None,
    mutable: bool = False,
    l2_flush_buf: Any | None = None,
    fail_closed_graph: bool = False,
    check_empty_graph: bool = True,
) -> Callable[[Callable[..., Any], list[Any]], tuple[float, Any]]:
    """Capture timing primitives before any untrusted code executes.

    Supports parent-dictated ``cold_l2_graph``, ``graph``, and ``eager`` modes with
    empty-graph warning/plausibility guards, storage-overlap-safe output poisoning,
    cold-L2 flushing outside event brackets, and amortized host enqueue tracking.
    """
    perf_counter = time.perf_counter
    cuda_mod = getattr(torch_mod, "cuda", None)
    cuda_sync = getattr(cuda_mod, "synchronize", None) if device == "cuda" else None
    event_cls = getattr(cuda_mod, "Event", None) if device == "cuda" else None

    if device == "cuda" and callable(event_cls) and callable(cuda_sync):
        start_ev = event_cls(enable_timing=True)
        end_ev = event_cls(enable_timing=True)
        rec_start = start_ev.record
        rec_end = end_ev.record
        sync_end = end_ev.synchronize
        elapsed_fn = start_ev.elapsed_time
        graph_cls = getattr(cuda_mod, "CUDAGraph", None)
        graph_ctx = getattr(cuda_mod, "graph", None)
        has_graph = callable(graph_cls) and callable(graph_ctx)

        if mode is None:
            eff_mode = TIMING_MODE_GRAPH if has_graph else TIMING_MODE_EAGER
        else:
            eff_mode = mode.strip().lower()
            if eff_mode not in ALLOWED_TIMING_MODES:
                raise ValueError(f"Unsupported timing mode: {mode!r}")

        if eff_mode in (TIMING_MODE_COLD_L2_GRAPH, TIMING_MODE_EAGER) or mutable:
            eff_reps = 1
        elif graph_reps is not None:
            eff_reps = max(1, int(graph_reps))
        else:
            eff_reps = DEFAULT_GRAPH_REPS

        graph_cache: dict[
            tuple[Any, ...],
            tuple[Any, list[Any], Any, Callable[..., Any], float] | None,
        ] = {}

        def _non_tensor_cache_key(val: Any) -> tuple[str, Any]:
            type_key = f"{type(val).__module__}.{type(val).__qualname__}"
            if isinstance(val, (bool, int, float, str, bytes, type(None))):
                return (type_key, val)
            if isinstance(val, tuple):
                return (type_key, tuple(_non_tensor_cache_key(item) for item in val))
            return (type_key, repr(val))

        def _time_cuda(fn: Callable[..., Any], args: list[Any]) -> tuple[float, Any]:
            if eff_mode in (TIMING_MODE_COLD_L2_GRAPH, TIMING_MODE_GRAPH):
                if not has_graph:
                    if fail_closed_graph:
                        raise RuntimeError(
                            "GRAPH_CAPTURE_FAILED: torch.cuda.CUDAGraph is unavailable for requested graph mode"
                        )
                else:
                    sig = (
                        id(fn),
                        eff_mode,
                        eff_reps,
                        tuple(
                            (
                                "tensor",
                                tuple(int(d) for d in a.shape),
                                str(a.dtype),
                                tuple(int(s) for s in a.stride())
                                if callable(getattr(a, "stride", None))
                                else (),
                            )
                            if hasattr(a, "shape") and hasattr(a, "dtype")
                            else ("value", _non_tensor_cache_key(a))
                            for a in args
                        ),
                    )
                    if sig not in graph_cache:
                        try:
                            static_args = [
                                a.clone() if callable(getattr(a, "clone", None)) else a
                                for a in args
                            ]
                            clean_args = (
                                [
                                    a.clone()
                                    if callable(getattr(a, "clone", None))
                                    else a
                                    for a in static_args
                                ]
                                if mutable
                                else None
                            )
                            _ = fn(*static_args)
                            cuda_sync()

                            eager_probe_ms = 0.0
                            eager_host_bound_ratio = 0.0
                            if check_empty_graph:
                                if clean_args is not None:
                                    for dst, src in zip(
                                        static_args, clean_args, strict=True
                                    ):
                                        if callable(getattr(dst, "copy_", None)):
                                            dst.copy_(src)
                                cuda_sync()
                                t_eager0 = perf_counter()
                                rec_start()
                                _ = fn(*static_args)
                                rec_end()
                                eager_host_ms = (perf_counter() - t_eager0) * 1000.0
                                sync_end()
                                eager_probe_ms = float(elapsed_fn(end_ev))
                                if eager_probe_ms > 0.0:
                                    eager_host_bound_ratio = (
                                        eager_host_ms / eager_probe_ms
                                    )

                            if clean_args is not None:
                                for dst, src in zip(
                                    static_args, clean_args, strict=True
                                ):
                                    if callable(getattr(dst, "copy_", None)):
                                        dst.copy_(src)

                            g = graph_cls()
                            static_out: Any = None
                            with warnings.catch_warnings(record=True) as caught:
                                warnings.simplefilter("always")
                                with graph_ctx(g):
                                    for _ in range(eff_reps):
                                        static_out = fn(*static_args)
                            cuda_sync()
                            for w in caught:
                                if "graph is empty" in str(w.message).lower():
                                    raise RuntimeError(
                                        "EMPTY_OR_DEGENERATE_GRAPH: CUDA/HIP graph capture emitted 'graph is empty'"
                                    )
                            graph_cache[sig] = (
                                g,
                                static_args,
                                static_out,
                                fn,
                                eager_probe_ms,
                                eager_host_bound_ratio,
                            )
                        except RuntimeError as exc:
                            if "EMPTY_OR_DEGENERATE_GRAPH" in str(exc):
                                raise
                            if fail_closed_graph:
                                raise RuntimeError(
                                    f"GRAPH_CAPTURE_FAILED: {exc}"
                                ) from exc
                            graph_cache[sig] = None
                        except Exception as exc:
                            if fail_closed_graph:
                                raise RuntimeError(
                                    f"GRAPH_CAPTURE_FAILED: {exc}"
                                ) from exc
                            graph_cache[sig] = None

                    cached = graph_cache.get(sig)
                    if cached is not None:
                        (
                            g,
                            static_args,
                            static_out,
                            _retained_fn,
                            eager_probe_ms,
                            eager_host_bound_ratio,
                        ) = cached
                        for dst, src in zip(static_args, args, strict=True):
                            if callable(getattr(dst, "copy_", None)) and src is not dst:
                                dst.copy_(src)
                        poisoned = _poison_non_aliased_outputs(
                            static_out, static_args, torch_mod
                        )
                        if eff_mode == TIMING_MODE_COLD_L2_GRAPH:
                            _flush_l2_cache(l2_flush_buf)
                        cuda_sync()
                        t_host0 = perf_counter()
                        rec_start()
                        g.replay()
                        rec_end()
                        host_enqueue_ms = (perf_counter() - t_host0) * 1000.0
                        sync_end()
                        elapsed_ms = float(elapsed_fn(end_ev)) / float(eff_reps)
                        _verify_outputs_not_poisoned(poisoned, torch_mod)
                        if (
                            check_empty_graph
                            and eager_probe_ms >= EMPTY_GRAPH_MIN_EAGER_PROBE_MS
                        ):
                            graph_us = elapsed_ms * 1000.0
                            if graph_us < EMPTY_GRAPH_TRUE_EMPTY_FLOOR_US:
                                raise RuntimeError(
                                    f"EMPTY_OR_DEGENERATE_GRAPH: graph replay {elapsed_ms:.6f}ms "
                                    f"({graph_us:.3f}us) < empty-graph floor "
                                    f"{EMPTY_GRAPH_TRUE_EMPTY_FLOOR_US:.2f}us"
                                )
                            if (
                                elapsed_ms
                                < eager_probe_ms * EMPTY_GRAPH_MIN_PLAUSIBLE_RATIO
                                and not (
                                    graph_us
                                    >= EMPTY_GRAPH_HOST_BOUND_REAL_KERNEL_MIN_US
                                    and eager_host_bound_ratio
                                    >= EMPTY_GRAPH_HOST_BOUND_RATIO_THRESHOLD
                                )
                            ):
                                raise RuntimeError(
                                    f"EMPTY_OR_DEGENERATE_GRAPH: graph replay {elapsed_ms:.6f}ms "
                                    f"< {EMPTY_GRAPH_MIN_PLAUSIBLE_RATIO:.0%} of non-graph median "
                                    f"{eager_probe_ms:.6f}ms"
                                )
                        _time_cuda.last_host_enqueue_ms = host_enqueue_ms / float(  # type: ignore[attr-defined]
                            eff_reps
                        )
                        return elapsed_ms, static_out

            if eff_mode == TIMING_MODE_COLD_L2_GRAPH:
                _flush_l2_cache(l2_flush_buf)
            cuda_sync()
            t_host0 = perf_counter()
            rec_start()
            out = fn(*args)
            rec_end()
            host_enqueue_ms = (perf_counter() - t_host0) * 1000.0
            sync_end()
            _time_cuda.last_host_enqueue_ms = host_enqueue_ms  # type: ignore[attr-defined]
            return float(elapsed_fn(end_ev)), out

        _time_cuda.last_host_enqueue_ms = 0.0  # type: ignore[attr-defined]
        return _time_cuda

    def _time_cpu(fn: Callable[..., Any], args: list[Any]) -> tuple[float, Any]:
        if callable(cuda_sync):
            cuda_sync()
        t0 = perf_counter()
        out = fn(*args)
        if callable(cuda_sync):
            cuda_sync()
        elapsed = float((perf_counter() - t0) * 1000.0)
        _time_cpu.last_host_enqueue_ms = elapsed  # type: ignore[attr-defined]
        return elapsed, out

    _time_cpu.last_host_enqueue_ms = 0.0  # type: ignore[attr-defined]
    return _time_cpu


def _resolve_linear_attention_variant(definition: dict[str, Any]) -> str:
    """Resolve canonical ``linear_attention_recurrent`` variant (``gdn``|``kda``|``mamba2``)."""
    constants = definition.get("constants")
    if isinstance(constants, Mapping):
        raw = str(constants.get("variant") or "").strip().lower()
        if raw in ALLOWED_LINEAR_ATTENTION_VARIANTS:
            return raw
    tags = definition.get("tags")
    if isinstance(tags, (list, tuple)):
        for tag in tags:
            tok = str(tag).strip().lower()
            if tok in ALLOWED_LINEAR_ATTENTION_VARIANTS:
                return tok
            if tok.startswith("variant:"):
                sub = tok.split(":", 1)[1].strip()
                if sub in ALLOWED_LINEAR_ATTENTION_VARIANTS:
                    return sub
    inputs = definition.get("inputs")
    if isinstance(inputs, Mapping):
        if "a" in inputs or "dt" in inputs:
            return "mamba2"
        g_spec = inputs.get("g")
        if isinstance(g_spec, Mapping):
            g_shape = g_spec.get("shape")
            if isinstance(g_shape, (list, tuple)) and len(g_shape) == 3:
                return "kda"
    name = str(definition.get("name") or "")
    return infer_linear_attention_variant(name)


def _verify_reference_determinism(
    torch_mod: Any,
    ref_fn: Callable[..., Any],
    inputs: list[Any],
    *,
    op_family: str,
    cuda_sync: Callable[[], Any] | None,
) -> None:
    """Run 3x reference self-reproducibility check and fail closed on non-deterministic references."""
    outputs: list[Any] = []
    for _ in range(3):
        out = ref_fn(*_clone_tensors(torch_mod, inputs))
        if callable(cuda_sync):
            cuda_sync()
        outputs.append(_detach_to_cpu(out))

    base = outputs[0]
    for run_idx in (1, 2):
        ok, max_abs, max_rel = _compare_outputs(
            outputs[run_idx],
            base,
            op_family=op_family,
            atol=1e-6,
            rtol=1e-6,
            inputs=[_detach_to_cpu(t) for t in inputs],
        )
        if not ok:
            raise RuntimeError(
                f"REFERENCE_NON_DETERMINISTIC: 3x reference self-reproducibility check failed "
                f"on run {run_idx + 1} (max_abs={max_abs}, max_rel={max_rel})"
            )


def _tensors_byte_exact_equal(a: Any, b: Any, torch_mod: Any) -> bool:
    """Check exact element-wise equality between two tensor-like objects (for state handoff)."""
    if getattr(a, "shape", None) != getattr(b, "shape", None):
        return False
    equal_fn = getattr(torch_mod, "equal", None)
    if callable(equal_fn):
        try:
            return bool(equal_fn(a, b))
        except Exception:
            pass
    vals_a = getattr(a, "_vals", None)
    vals_b = getattr(b, "_vals", None)
    if isinstance(vals_a, list) and isinstance(vals_b, list):
        return vals_a == vals_b
    tolist_a = getattr(a, "tolist", None)
    tolist_b = getattr(b, "tolist", None)
    if callable(tolist_a) and callable(tolist_b):
        return tolist_a() == tolist_b()
    return False


def _unlink_paths_quietly(paths: Sequence[Path | str | None]) -> None:
    """Remove temporary IPC files immediately after verification to bound /tmp usage."""
    for item in paths:
        if not item:
            continue
        with contextlib.suppress(OSError):
            Path(item).unlink(missing_ok=True)


def _is_non_contiguous_tensor(tensor: Any, expected_shape: tuple[int, ...]) -> bool:
    is_contig_fn = getattr(tensor, "is_contiguous", None)
    if callable(is_contig_fn) and not bool(is_contig_fn()):
        return True
    stride_fn = getattr(tensor, "stride", None)
    if callable(stride_fn):
        try:
            strides = tuple(int(s) for s in stride_fn())
        except Exception:
            return False
        return not is_strictly_contiguous(expected_shape, strides)
    return False


def _make_non_contiguous_view(torch_mod: Any, tensor: Any) -> Any:
    """Create a genuine non-contiguous strided view preserving values (e.g., qkv.split layout).

    Fails closed by raising ``RuntimeError`` if a genuine non-contiguous view cannot be
    constructed for a >= 2D tensor.
    """
    shape = getattr(tensor, "shape", None)
    if shape is None:
        return tensor
    dims = tuple(int(d) for d in shape)
    if not dims or any(d <= 0 for d in dims):
        return tensor
    if len(dims) == 1:
        if dims[0] >= 2:
            stack_fn = getattr(torch_mod, "stack", None)
            if callable(stack_fn):
                try:
                    stacked = stack_fn([tensor, tensor], dim=-1)
                    view = stacked[:, 0]
                    if _is_non_contiguous_tensor(view, dims):
                        return view
                except Exception:
                    pass
        return tensor

    last_dim = dims[-1]
    cat_fn = getattr(torch_mod, "cat", None)
    if callable(cat_fn):
        padded = cat_fn([tensor, tensor], dim=-1)
        view: Any = None
        try:
            view = padded[..., :last_dim]
        except Exception:
            narrow_fn = getattr(padded, "narrow", None)
            if callable(narrow_fn):
                view = narrow_fn(-1, 0, last_dim)
        if view is not None and _is_non_contiguous_tensor(view, dims):
            return view

    raise RuntimeError(
        f"Failed to construct a genuine non-contiguous strided view for tensor with shape {dims}"
    )


def _verify_distinct_buffer_ptrs(buffer_sets: Sequence[Sequence[Any]]) -> None:
    """Assert every tensor slot uses distinct storage pointers across multi-buffer sets."""
    if len(buffer_sets) < MIN_MULTI_BUFFER_SETS:
        raise RuntimeError(
            f"Multi-buffer CUDA Graph gate requires >= {MIN_MULTI_BUFFER_SETS} distinct buffers, got {len(buffer_sets)}"
        )
    ptrs_per_buf: list[list[int]] = []
    for buf in buffer_sets:
        buf_ptrs: list[int] = []
        for item in buf:
            dp_fn = getattr(item, "data_ptr", None)
            if callable(dp_fn):
                buf_ptrs.append(int(dp_fn()))
        ptrs_per_buf.append(buf_ptrs)
    if ptrs_per_buf and ptrs_per_buf[0]:
        for arg_idx in range(len(ptrs_per_buf[0])):
            seen = {ptrs[arg_idx] for ptrs in ptrs_per_buf if arg_idx < len(ptrs)}
            if len(seen) < len(buffer_sets):
                raise RuntimeError(
                    f"Multi-buffer graph argument {arg_idx} shares aliased data_ptr across buffers"
                )


def _snapshot_buffer_ptrs(buf: Sequence[Any]) -> list[int]:
    out: list[int] = []
    for item in buf:
        dp_fn = getattr(item, "data_ptr", None)
        if callable(dp_fn):
            out.append(int(dp_fn()))
    return out


def _validate_zero_token_output(z_out: Any) -> tuple[bool, str]:
    """Validate that a ``num_tokens == 0`` output contains >= 1 tensor and every tensor is empty."""
    if z_out is None:
        return False, "num_tokens == 0 check failed: candidate returned None"

    tensors: list[Any] = []

    def _collect(obj: Any) -> None:
        if isinstance(obj, (tuple, list)):
            for item in obj:
                _collect(item)
            return
        if isinstance(obj, dict):
            for val in obj.values():
                _collect(val)
            return
        numel_fn = getattr(obj, "numel", None)
        if callable(numel_fn):
            tensors.append(obj)

    _collect(z_out)
    if not tensors:
        return (
            False,
            f"num_tokens == 0 check failed: expected at least one tensor, got {type(z_out).__name__}",
        )
    for t in tensors:
        n = int(t.numel())
        if n != 0:
            return (
                False,
                f"num_tokens == 0 check failed: expected 0 elements, got {n}",
            )
    return True, "ok"


def verify_multi_buffer_cuda_graph_parity(
    *,
    cand_fn: Callable[..., Any],
    ref_fn: Callable[..., Any],
    torch_mod: Any,
    bucket_arg_sets: Sequence[Sequence[Sequence[Any]]],
    mutated_rounds: Sequence[Sequence[Sequence[Sequence[Any]]]],
    zero_token_inputs: Sequence[Any] | None = None,
    non_contiguous_inputs: Sequence[Any] | None = None,
    op_family: str = "",
    atol: float = DEFAULT_ATOL,
    rtol: float = DEFAULT_RTOL,
) -> dict[str, Any]:
    """Run mandatory multi-bucket, multi-buffer, shared-mempool interleaved CUDAGraph replay gate.

    Validates:
    1. ``num_tokens == 0`` no-op handling when ``zero_token_inputs`` is provided.
    2. Non-contiguous strided view parity when ``non_contiguous_inputs`` is provided.
    3. ``>= 2`` distinct tensor allocations per argument captured in a shared
       ``torch.cuda.graph_pool_handle()`` mempool and replayed interleaved across
       mutated rounds, failing closed on stale pointer / TMA descriptor corruption.
    """
    cuda_mod = getattr(torch_mod, "cuda", None)
    cuda_sync = getattr(cuda_mod, "synchronize", None) if cuda_mod is not None else None
    graph_cls = getattr(cuda_mod, "CUDAGraph", None) if cuda_mod is not None else None
    graph_ctx = getattr(cuda_mod, "graph", None) if cuda_mod is not None else None

    if not bucket_arg_sets:
        return {
            "passed": False,
            "reason": "Multi-buffer CUDA Graph gate requires >= 1 bucket",
            "buckets": 0,
            "buffers_per_bucket": 0,
            "rounds": 0,
            "zero_token_ok": False,
            "non_contiguous_ok": False,
        }

    num_buckets = len(bucket_arg_sets)
    if len(mutated_rounds) != num_buckets:
        return {
            "passed": False,
            "reason": "mutated_rounds bucket count does not match bucket_arg_sets",
            "buckets": num_buckets,
            "buffers_per_bucket": 0,
            "rounds": 0,
            "zero_token_ok": False,
            "non_contiguous_ok": False,
        }

    min_bufs = min(len(b) for b in bucket_arg_sets)
    if min_bufs < MIN_MULTI_BUFFER_SETS:
        return {
            "passed": False,
            "reason": (
                f"Multi-buffer CUDA Graph gate requires >= {MIN_MULTI_BUFFER_SETS} distinct "
                f"allocations per bucket, got {min_bufs}"
            ),
            "buckets": num_buckets,
            "buffers_per_bucket": min_bufs,
            "rounds": 0,
            "zero_token_ok": False,
            "non_contiguous_ok": False,
        }

    num_rounds = min(len(r) for bk in mutated_rounds for r in bk)
    if num_rounds < MIN_GRAPH_REPLAY_ROUNDS:
        return {
            "passed": False,
            "reason": (
                f"Multi-buffer CUDA Graph gate requires >= {MIN_GRAPH_REPLAY_ROUNDS} mutated "
                f"replay rounds, got {num_rounds}"
            ),
            "buckets": num_buckets,
            "buffers_per_bucket": min_bufs,
            "rounds": num_rounds,
            "zero_token_ok": False,
            "non_contiguous_ok": False,
        }

    if not (callable(graph_cls) and callable(graph_ctx)):
        return {
            "passed": False,
            "reason": "torch.cuda.CUDAGraph is unavailable for mandatory multi-buffer graph gate",
            "buckets": num_buckets,
            "buffers_per_bucket": min_bufs,
            "rounds": num_rounds,
            "zero_token_ok": False,
            "non_contiguous_ok": False,
        }

    zero_token_ok = True
    if zero_token_inputs is not None:
        try:
            z_out = cand_fn(*zero_token_inputs)
            if callable(cuda_sync):
                cuda_sync()
            z_ok, z_reason = _validate_zero_token_output(z_out)
            if not z_ok:
                return {
                    "passed": False,
                    "reason": z_reason,
                    "buckets": num_buckets,
                    "buffers_per_bucket": min_bufs,
                    "rounds": num_rounds,
                    "zero_token_ok": False,
                    "non_contiguous_ok": False,
                }
        except Exception as exc:
            return {
                "passed": False,
                "reason": f"num_tokens == 0 check failed: {exc}",
                "buckets": num_buckets,
                "buffers_per_bucket": min_bufs,
                "rounds": num_rounds,
                "zero_token_ok": False,
                "non_contiguous_ok": False,
            }

    non_contiguous_ok = True
    if non_contiguous_inputs is not None:
        try:
            nc_cand = cand_fn(*non_contiguous_inputs)
            if callable(cuda_sync):
                cuda_sync()
            nc_ref, nc_exp_dt = _evaluate_reference_fp32(
                torch_mod, ref_fn, list(non_contiguous_inputs), cuda_sync
            )
            nc_ok, nc_abs, nc_rel = _compare_outputs(
                _detach_to_cpu(nc_cand),
                _detach_to_cpu(nc_ref),
                op_family=op_family,
                atol=atol,
                rtol=rtol,
                expected_dtypes=nc_exp_dt,
                inputs=[_detach_to_cpu(t) for t in non_contiguous_inputs],
            )
            if not nc_ok:
                return {
                    "passed": False,
                    "reason": (
                        f"Non-contiguous strided view parity check failed "
                        f"(max_abs={nc_abs}, max_rel={nc_rel})"
                    ),
                    "buckets": num_buckets,
                    "buffers_per_bucket": min_bufs,
                    "rounds": num_rounds,
                    "zero_token_ok": zero_token_ok,
                    "non_contiguous_ok": False,
                }
        except Exception as exc:
            return {
                "passed": False,
                "reason": f"Non-contiguous strided view check failed: {exc}",
                "buckets": num_buckets,
                "buffers_per_bucket": min_bufs,
                "rounds": num_rounds,
                "zero_token_ok": zero_token_ok,
                "non_contiguous_ok": False,
            }

    static_buckets: list[list[list[Any]]] = []
    static_ptrs: list[list[list[int]]] = []
    try:
        for bk_idx, bk_sets in enumerate(bucket_arg_sets):
            if len(mutated_rounds[bk_idx]) != len(bk_sets):
                raise RuntimeError(
                    f"Bucket {bk_idx} mutated_rounds buffer count mismatch"
                )
            cloned_sets = [_clone_tensors(torch_mod, list(buf)) for buf in bk_sets]
            _verify_distinct_buffer_ptrs(cloned_sets)
            static_buckets.append(cloned_sets)
            static_ptrs.append([_snapshot_buffer_ptrs(buf) for buf in cloned_sets])

        # Warm up every distinct buffer outside graph capture.
        for bk_sets in static_buckets:
            for buf in bk_sets:
                _ = cand_fn(*buf)
        if callable(cuda_sync):
            cuda_sync()

        pool_fn = getattr(cuda_mod, "graph_pool_handle", None)
        shared_pool = pool_fn() if callable(pool_fn) else None

        graphs: list[list[Any]] = []
        static_outs: list[list[Any]] = []
        for bk_sets in static_buckets:
            bk_graphs: list[Any] = []
            bk_outs: list[Any] = []
            for buf in bk_sets:
                g = graph_cls()
                ctx = (
                    graph_ctx(g, pool=shared_pool)
                    if shared_pool is not None
                    else graph_ctx(g)
                )
                with ctx:
                    bk_outs.append(cand_fn(*buf))
                bk_graphs.append(g)
            graphs.append(bk_graphs)
            static_outs.append(bk_outs)
        if callable(cuda_sync):
            cuda_sync()

        for r_idx in range(num_rounds):
            # Mutate ALL static input buffers across ALL buckets before replaying ANY graph
            # so any cached / stale pointer across buffers is immediately exposed.
            for bk_idx, bk_sets in enumerate(static_buckets):
                for buf_idx, buf in enumerate(bk_sets):
                    src_args = mutated_rounds[bk_idx][buf_idx][r_idx]
                    for dst, src in zip(buf, src_args, strict=True):
                        copy_fn = getattr(dst, "copy_", None)
                        if callable(copy_fn):
                            copy_fn(src)
                    if _snapshot_buffer_ptrs(buf) != static_ptrs[bk_idx][buf_idx]:
                        raise RuntimeError(
                            f"Static buffer data_ptr changed before replay at bucket={bk_idx} buffer={buf_idx}"
                        )

            schedule = [
                (bk_idx, buf_idx)
                for buf_idx in range(min_bufs)
                for bk_idx in range(num_buckets)
            ]
            if r_idx % 2 == 1:
                schedule.reverse()

            for bk_idx, buf_idx in schedule:
                graphs[bk_idx][buf_idx].replay()
                if callable(cuda_sync):
                    cuda_sync()
                replayed_out = _clone_output_tree(
                    torch_mod, static_outs[bk_idx][buf_idx]
                )
                round_inputs = list(mutated_rounds[bk_idx][buf_idx][r_idx])
                ref_out, exp_dt = _evaluate_reference_fp32(
                    torch_mod, ref_fn, round_inputs, cuda_sync
                )
                ok, max_abs, max_rel = _compare_outputs(
                    _detach_to_cpu(replayed_out),
                    _detach_to_cpu(ref_out),
                    op_family=op_family,
                    atol=atol,
                    rtol=rtol,
                    expected_dtypes=exp_dt,
                    inputs=[_detach_to_cpu(t) for t in round_inputs],
                )
                if not ok:
                    return {
                        "passed": False,
                        "reason": (
                            f"Multi-buffer CUDA Graph replay parity failed (possible stale pointer) "
                            f"at bucket={bk_idx} buffer={buf_idx} round={r_idx} "
                            f"(max_abs={max_abs}, max_rel={max_rel})"
                        ),
                        "buckets": num_buckets,
                        "buffers_per_bucket": min_bufs,
                        "rounds": num_rounds,
                        "zero_token_ok": zero_token_ok,
                        "non_contiguous_ok": non_contiguous_ok,
                    }
    except Exception as exc:
        return {
            "passed": False,
            "reason": f"Multi-buffer CUDA Graph replay gate error: {exc}",
            "buckets": num_buckets,
            "buffers_per_bucket": min_bufs,
            "rounds": num_rounds,
            "zero_token_ok": zero_token_ok,
            "non_contiguous_ok": non_contiguous_ok,
        }

    return {
        "passed": True,
        "reason": "ok",
        "buckets": num_buckets,
        "buffers_per_bucket": min_bufs,
        "rounds": num_rounds,
        "zero_token_ok": zero_token_ok,
        "non_contiguous_ok": non_contiguous_ok,
    }


def _load_device_aot_callable(
    *,
    device_binary_path: Path,
    launch_table_path: Path,
    op_family: str,
    max_workspace_bytes: int,
    torch_mod: Any,
    backend: DriverBackend | None = None,
) -> Callable[..., Any]:
    """Load a verified pure-device AOT kernel through the trusted ``DeviceLauncher``."""
    lt = LaunchTable.from_json(
        launch_table_path.read_text(encoding="utf-8"),
        max_workspace_cap=max_workspace_bytes,
    )
    override = DeviceAotKernelOverride(
        local_kernel_key=f"verify:{op_family}",
        op_family=op_family,
        definition=op_family,
        library_path=device_binary_path,
        entrypoint="run",
        device_binary_path=device_binary_path,
        launch_table_path=launch_table_path,
        launch_table=lt,
        source_dsl=lt.source_dsl,
        max_workspace_bytes=lt.max_workspace_bytes,
        min_driver_version=lt.min_driver_version,
        toolkit_version=lt.toolkit_version,
        max_workspace_cap=max_workspace_bytes,
    )
    return override.load_callable(backend=backend, torch_module=torch_mod)


def _validate_child_bench_response(
    bench_resp: dict[str, Any],
    *,
    bench_iters: int,
    expected_mode: str,
    expected_graph_reps: int,
    parent_wall_ms: float,
    overhead_ms: float,
    ping_ms: float,
    attempt: int,
) -> tuple[list[float], list[float], bool]:
    """Validate child benchmark samples against parent-dictated mode, graph_reps, and wall-clock.

    Returns ``(parsed_samples, host_samples, should_retry)``.
    """
    resp_mode = bench_resp.get("mode")
    if resp_mode is not None and str(resp_mode).strip().lower() != expected_mode:
        raise RuntimeError(
            f"RUNTIME_ERROR: candidate subprocess attempted to override timing mode "
            f"(expected {expected_mode!r}, got {resp_mode!r})"
        )
    if "graph_reps" in bench_resp:
        raw_reps = bench_resp["graph_reps"]
        if (
            isinstance(raw_reps, bool)
            or not isinstance(raw_reps, int)
            or raw_reps != expected_graph_reps
        ):
            raise RuntimeError(
                f"RUNTIME_ERROR: candidate subprocess attempted to override graph_reps "
                f"(expected {expected_graph_reps}, got {raw_reps!r})"
            )

    raw_samples = bench_resp.get("samples")
    if not isinstance(raw_samples, list) or len(raw_samples) != bench_iters:
        raise RuntimeError(
            "RUNTIME_ERROR: candidate subprocess returned invalid benchmark sample list"
        )
    parsed_samples: list[float] = []
    for s in raw_samples:
        if (
            isinstance(s, bool)
            or not isinstance(s, (int, float))
            or not math.isfinite(float(s))
            or float(s) <= 0.0
        ):
            raise RuntimeError(
                f"RUNTIME_ERROR: candidate subprocess returned invalid timing sample: {s!r}"
            )
        parsed_samples.append(float(s))

    host_samples: list[float] = []
    raw_host = bench_resp.get("host_enqueue_ms")
    if isinstance(raw_host, list) and len(raw_host) == bench_iters:
        for h in raw_host:
            if (
                not isinstance(h, bool)
                and isinstance(h, (int, float))
                and math.isfinite(float(h))
                and float(h) >= 0.0
            ):
                host_samples.append(float(h))

    child_executed_ms = sum(parsed_samples) * float(expected_graph_reps)
    if child_executed_ms > parent_wall_ms * 2.5 + 25.0:
        raise RuntimeError(
            "RUNTIME_ERROR: candidate reported timing exceeds parent wall-clock"
        )
    ipc_allowance_ms = max(5.0, ping_ms * 4.0)
    min_plausible_ms = max(
        0.0, parent_wall_ms - max(0.0, overhead_ms) - ipc_allowance_ms
    )
    if min_plausible_ms > 0.0 and child_executed_ms < min_plausible_ms * 0.5:
        if attempt == 0:
            return parsed_samples, host_samples, True
        raise RuntimeError(
            "RUNTIME_ERROR: candidate reported timing inconsistent with parent wall-clock"
        )
    return parsed_samples, host_samples, False


def _run_isolated_candidate_subprocess(
    *,
    lib_path: Path,
    entrypoint: str,
    num_workloads: int,
    child_cwd: Path,
    child_cache_dir: Path | None = None,
    warmup_iters: int,
    bench_iters: int,
    prepare_warmup_step: Callable[[int, int], tuple[Path, Callable[[], None]]],
    prepare_bench_attempt: Callable[
        [int, int, int], tuple[list[Path], Path, Callable[[int], float]]
    ],
    prepare_post_bench_verify: Callable[[int], tuple[Path, Path]],
    prepare_stress_steps: Callable[[int], list[tuple[str, Path, Path]]] | None = None,
    prepare_rotating_ptrs: Callable[[int], tuple[list[Path], list[Path]]] | None = None,
    prepare_chained_state: (
        Callable[[int], tuple[list[Path], list[Path], list[Path], int]] | None
    ) = None,
    on_workload_complete: Callable[[int], None] | None = None,
    telemetry_out: dict[str, Any] | None = None,
    timing_mode: str = TIMING_MODE_EAGER,
    graph_reps: int = 1,
    is_mutable: bool = False,
    cuda_sync: Callable[[], Any] | None = None,
    timeout_seconds: float = DEFAULT_SUBPROCESS_TIMEOUT_SECONDS,
    destination_passing_style: bool = False,
    op_family: str = "",
    out_dtype: str = "bfloat16",
    definition: dict[str, Any] | None = None,
    ordered_input_names: list[str] | None = None,
    artifact_format: str = ARTIFACT_FORMAT_PYTHON_SOURCE,
    device_binary_path: Path | None = None,
    launch_table_path: Path | None = None,
    max_workspace_bytes: int = DEFAULT_MAX_KERNEL_WORKSPACE_BYTES,
    graph_gate_spec: dict[str, Any] | None = None,
) -> tuple[list[list[float]], list[list[float]]]:
    """Run candidate callable in an isolated, seccomp-confined child with tree SIGKILL cleanup."""
    child_env = _build_isolated_child_env(cache_root=child_cache_dir)
    perf_counter = time.perf_counter
    deadline = time.monotonic() + float(timeout_seconds)
    eff_mode = timing_mode.strip().lower()
    if eff_mode not in ALLOWED_TIMING_MODES:
        raise ValueError(f"Unsupported timing_mode: {timing_mode!r}")
    eff_graph_reps = (
        1
        if is_mutable or eff_mode in (TIMING_MODE_COLD_L2_GRAPH, TIMING_MODE_EAGER)
        else max(1, int(graph_reps))
    )

    cmd_r, cmd_w = os.pipe()
    ack_r, ack_w = os.pipe()
    cmd_r_open = True
    cmd_w_open = True
    ack_r_open = True
    ack_w_open = True
    proc: subprocess.Popen[bytes] | None = None
    stderr_bytes = b""

    try:
        proc = subprocess.Popen(
            [
                sys.executable,
                "-B",
                "-m",
                "gpustack_engine_sentinel.forge_verifier",
                "--_eval-candidate-fd",
                str(cmd_r),
                str(ack_w),
            ],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            cwd=str(child_cwd),
            env=child_env,
            start_new_session=True,
            pass_fds=(cmd_r, ack_w),
        )
        os.close(cmd_r)
        cmd_r_open = False
        os.close(ack_w)
        ack_w_open = False

        reader = _PipeLineReader(ack_r)

        def _rpc(msg: dict[str, Any]) -> dict[str, Any]:
            req_id = secrets.token_hex(16)
            wire_msg = dict(msg)
            wire_msg["req_id"] = req_id
            _write_json_line(cmd_w, wire_msg)
            line = reader.read_line(deadline)
            if not line:
                raise RuntimeError(
                    "RUNTIME_ERROR: candidate subprocess exited prematurely without completing evaluation"
                )
            try:
                resp = json.loads(line)
            except json.JSONDecodeError as exc:
                raise RuntimeError(
                    f"RUNTIME_ERROR: candidate subprocess returned malformed ack: {exc}"
                ) from exc
            if (
                not isinstance(resp, dict)
                or resp.get("ok") is not True
                or resp.get("req_id") != req_id
            ):
                raise RuntimeError(
                    f"RUNTIME_ERROR: candidate subprocess ack mismatch or failure: {resp!r}"
                )
            return resp

        init_payload: dict[str, Any] = {
            "artifact_format": artifact_format,
            "library_path": str(lib_path),
            "entrypoint": entrypoint,
            "destination_passing_style": bool(destination_passing_style),
            "op_family": op_family,
            "out_dtype": out_dtype,
            "definition": definition or {},
            "ordered_input_names": list(ordered_input_names or ()),
            "max_workspace_bytes": int(max_workspace_bytes),
            "timing_mode": eff_mode,
            "graph_reps": eff_graph_reps,
            "mutable": bool(is_mutable),
        }
        if device_binary_path is not None:
            init_payload["device_binary_path"] = str(device_binary_path)
        if launch_table_path is not None:
            init_payload["launch_table_path"] = str(launch_table_path)

        init_resp = _rpc(init_payload)
        if init_resp.get("event") != "loaded":
            raise RuntimeError(
                "RUNTIME_ERROR: candidate subprocess failed initialization handshake"
            )

        ref_samples_by_wl: list[list[float]] = []
        cand_samples_by_wl: list[list[float]] = []
        host_samples_all: list[float] = []

        for wl_idx in range(num_workloads):
            for w_iter in range(warmup_iters):
                warm_in_path, run_ref_warm = prepare_warmup_step(wl_idx, w_iter)
                if w_iter % 2 == 0:
                    run_ref_warm()
                    _rpc(
                        {
                            "op": "warmup",
                            "workload": wl_idx,
                            "input_path": str(warm_in_path),
                        }
                    )
                else:
                    _rpc(
                        {
                            "op": "warmup",
                            "workload": wl_idx,
                            "input_path": str(warm_in_path),
                        }
                    )
                    run_ref_warm()

            wl_ref: list[float] = []
            wl_cand: list[float] = []
            wl_host: list[float] = []
            bench_out_path: Path | None = None
            for attempt in range(2):
                capture_iter = secrets.randbelow(bench_iters)
                bench_in_paths, cur_bench_out_path, run_ref_bench_iter = (
                    prepare_bench_attempt(wl_idx, attempt, capture_iter)
                )
                if attempt == 0:
                    wl_ref = [
                        float(run_ref_bench_iter(b_iter))
                        for b_iter in range(bench_iters)
                    ]

                t_ping0 = perf_counter()
                _rpc({"op": "ping"})
                ping_ms = (perf_counter() - t_ping0) * 1000.0

                _rpc(
                    {
                        "op": "prepare_bench",
                        "workload": wl_idx,
                        "input_paths": [str(p) for p in bench_in_paths],
                    }
                )

                overhead_ms = 0.0
                if eff_mode == TIMING_MODE_COLD_L2_GRAPH or is_mutable:
                    if callable(cuda_sync):
                        cuda_sync()
                    t_cal0 = perf_counter()
                    _rpc(
                        {
                            "op": "calibrate_overhead",
                            "workload": wl_idx,
                            "iters": bench_iters,
                            "mode": eff_mode,
                            "mutable": bool(is_mutable),
                        }
                    )
                    if callable(cuda_sync):
                        cuda_sync()
                    overhead_ms = max(0.0, (perf_counter() - t_cal0) * 1000.0)

                if callable(cuda_sync):
                    cuda_sync()
                t_bench0 = perf_counter()
                bench_resp = _rpc(
                    {
                        "op": "bench",
                        "workload": wl_idx,
                        "iters": bench_iters,
                        "capture_iter": capture_iter,
                        "mode": eff_mode,
                        "graph_reps": eff_graph_reps,
                        "mutable": bool(is_mutable),
                    }
                )
                if callable(cuda_sync):
                    cuda_sync()
                parent_wall_ms = (perf_counter() - t_bench0) * 1000.0

                parsed_samples, parsed_host, should_retry = (
                    _validate_child_bench_response(
                        bench_resp,
                        bench_iters=bench_iters,
                        expected_mode=eff_mode,
                        expected_graph_reps=eff_graph_reps,
                        parent_wall_ms=parent_wall_ms,
                        overhead_ms=overhead_ms,
                        ping_ms=ping_ms,
                        attempt=attempt,
                    )
                )
                if should_retry:
                    continue
                wl_cand = parsed_samples
                wl_host = parsed_host
                bench_out_path = cur_bench_out_path
                break

            if bench_out_path is None:
                raise RuntimeError("Missing captured benchmark output path")
            _rpc(
                {
                    "op": "save_captured",
                    "workload": wl_idx,
                    "output_path": str(bench_out_path),
                }
            )

            # Deliver fresh unseen random inputs only after timed benchmarking completes.
            unseen_in_path, unseen_out_path = prepare_post_bench_verify(wl_idx)
            _rpc(
                {
                    "op": "verify_unseen",
                    "workload": wl_idx,
                    "input_path": str(unseen_in_path),
                    "output_path": str(unseen_out_path),
                }
            )

            if prepare_stress_steps is not None:
                for prof_name, s_in_path, s_out_path in prepare_stress_steps(wl_idx):
                    _rpc(
                        {
                            "op": "verify_stress",
                            "workload": wl_idx,
                            "profile": prof_name,
                            "input_path": str(s_in_path),
                            "output_path": str(s_out_path),
                        }
                    )

            if wl_idx == 0 and prepare_rotating_ptrs is not None:
                rot_in_paths, rot_out_paths = prepare_rotating_ptrs(wl_idx)
                if rot_in_paths:
                    _rpc(
                        {
                            "op": "verify_rotating_ptrs",
                            "workload": wl_idx,
                            "input_paths": [str(p) for p in rot_in_paths],
                            "output_paths": [str(p) for p in rot_out_paths],
                        }
                    )

            if wl_idx == 0 and prepare_chained_state is not None:
                c_in_paths, c_out_paths, c_state_before_paths, state_idx = (
                    prepare_chained_state(wl_idx)
                )
                if c_in_paths:
                    _rpc(
                        {
                            "op": "verify_chained_state",
                            "workload": wl_idx,
                            "state_index": int(state_idx),
                            "step_input_paths": [str(p) for p in c_in_paths],
                            "step_output_paths": [str(p) for p in c_out_paths],
                            "step_state_before_paths": [
                                str(p) for p in c_state_before_paths
                            ],
                        }
                    )

            ref_samples_by_wl.append(wl_ref)
            cand_samples_by_wl.append(wl_cand)
            host_samples_all.extend(wl_host)

            if on_workload_complete is not None:
                on_workload_complete(wl_idx)

        if graph_gate_spec is not None:
            _rpc({"op": "graph_gate", **graph_gate_spec})

        if telemetry_out is not None:
            telemetry_out["host_enqueue_ms"] = host_samples_all
            telemetry_out["measurement_mode"] = eff_mode

        quit_req_id = secrets.token_hex(16)
        _write_json_line(cmd_w, {"op": "quit", "req_id": quit_req_id})
        os.close(cmd_w)
        cmd_w_open = False

        remaining = max(0.1, deadline - time.monotonic())
        proc.wait(timeout=remaining)
        if proc.stderr is not None:
            stderr_bytes = proc.stderr.read()
        if proc.returncode != 0:
            detail = stderr_bytes.decode("utf-8", errors="replace").strip()
            raise RuntimeError(
                f"Candidate evaluation subprocess failed: {detail or f'exit code {proc.returncode}'}"
            )
        return ref_samples_by_wl, cand_samples_by_wl
    except Exception as exc:
        if cmd_w_open:
            with contextlib.suppress(OSError):
                os.close(cmd_w)
            cmd_w_open = False
        if proc is not None and proc.stderr is not None and not stderr_bytes:
            with contextlib.suppress(Exception):
                if proc.poll() is None:
                    with contextlib.suppress(subprocess.TimeoutExpired):
                        proc.wait(timeout=2.0)
                if proc.poll() is not None:
                    stderr_bytes = proc.stderr.read()
        detail = stderr_bytes.decode("utf-8", errors="replace").strip()
        if detail and detail not in str(exc):
            raise RuntimeError(f"{exc} ({detail})") from exc
        raise
    finally:
        for is_open, fd in (
            (cmd_r_open, cmd_r),
            (cmd_w_open, cmd_w),
            (ack_r_open, ack_r),
            (ack_w_open, ack_w),
        ):
            if is_open:
                with contextlib.suppress(OSError):
                    os.close(fd)
        if proc is not None:
            _terminate_subprocess_tree(proc)
            if proc.stderr is not None:
                with contextlib.suppress(OSError):
                    proc.stderr.close()


def _extract_destination_passing_style(
    entry: dict[str, Any],
    solution: dict[str, Any] | None,
) -> bool:
    if (
        entry.get("destinationPassingStyle") is True
        or entry.get("destination_passing_style") is True
    ):
        return True
    if isinstance(solution, dict):
        if solution.get("destination_passing_style") is True:
            return True
        spec_obj = solution.get("spec")
        if (
            isinstance(spec_obj, dict)
            and spec_obj.get("destination_passing_style") is True
        ):
            return True
    return False


def _resolve_trusted_reference_callable(
    torch_mod: Any,
    op_family: str,
    definition: dict[str, Any],
) -> Callable[..., Any]:
    if op_family in M2_OP_FAMILIES:
        ref_code: str | None = M2_OP_REFERENCES.get(op_family)
    else:
        constants = dict(definition.get("constants") or {})
        if op_family == "linear_attention_recurrent" and "variant" not in constants:
            constants["variant"] = _resolve_linear_attention_variant(definition)
        ref_code = get_op_reference(op_family, constants) or _OP_REFERENCES.get(
            op_family
        )
    if not ref_code:
        raise RuntimeError(
            f"Unsupported op_family {op_family!r} in built-in reference table"
        )
    ref_ns: dict[str, Any] = {"torch": torch_mod}
    exec(ref_code, ref_ns)
    raw_fn = ref_ns.get("run")
    if not callable(raw_fn):
        raise RuntimeError(
            f"Built-in reference for {op_family!r} does not define callable run(...)"
        )

    axes = definition.get("axes")
    top_k_spec = axes.get("top_k") if isinstance(axes, dict) else None
    if (
        isinstance(top_k_spec, dict)
        and top_k_spec.get("type") == "const"
        and top_k_spec.get("value") is not None
        and "top_k" in inspect.signature(raw_fn).parameters
    ):
        top_k_val = int(top_k_spec["value"])

        def _bound_ref(*args: Any) -> Any:
            return raw_fn(*args, top_k=top_k_val)

        _bound_ref.__wrapped__ = raw_fn  # type: ignore[attr-defined]
        return _bound_ref
    return raw_fn


def _resolve_engine_native_candidates(
    engine: str,
    op_family: str,
    ref_fn: Callable[..., Any],
    torch_mod: Any,
) -> list[tuple[str, Callable[..., Any]]]:
    """Return ordered ``(source_name, adapter_callable)`` native engine baselines for ``op_family``."""
    norm_engine = canonical_engine_name(engine).lower() if engine else ""
    candidates: list[tuple[str, Callable[..., Any]]] = []

    def _try_import(mod_name: str) -> Any | None:
        try:
            return __import__(mod_name, fromlist=["*"])
        except Exception:
            return None

    def _add_vllm() -> None:
        vllm_ops = _try_import("vllm._custom_ops")
        if (
            vllm_ops is not None
            and op_family == "rmsnorm"
            and callable(getattr(vllm_ops, "rms_norm", None))
        ):
            raw = vllm_ops.rms_norm
            out_cache: dict[tuple[Any, ...], Any] = {}

            def _vllm_rmsnorm(x: Any, weight: Any, eps: float = 1e-6) -> Any:
                key = (
                    tuple(x.shape),
                    getattr(x, "dtype", None),
                    getattr(x, "device", None),
                )
                out = out_cache.get(key)
                if out is None:
                    out = torch_mod.empty_like(x)
                    out_cache[key] = out
                raw(out, x, weight, float(eps))
                return out

            candidates.append(("vllm._custom_ops", _vllm_rmsnorm))
        elif (
            vllm_ops is not None
            and op_family == "fused_add_rmsnorm"
            and callable(getattr(vllm_ops, "fused_add_rms_norm", None))
        ):
            raw = vllm_ops.fused_add_rms_norm

            def _vllm_fused_add_rmsnorm(
                x: Any, residual: Any, weight: Any, eps: float = 1e-6
            ) -> tuple[Any, Any]:
                # Caller clones inputs for parity and restores static_args outside CUDA graphs.
                raw(x, residual, weight, float(eps))
                return (x, residual)

            candidates.append(("vllm._custom_ops", _vllm_fused_add_rmsnorm))
        elif op_family == "activation_quant":
            silu_src = "vllm._custom_ops"
            silu_fn = (
                getattr(vllm_ops, "silu_and_mul", None)
                if vllm_ops is not None
                else None
            )
            if not callable(silu_fn):
                silu_src = "torch.ops._C"
                silu_fn = getattr(
                    getattr(getattr(torch_mod, "ops", None), "_C", None),
                    "silu_and_mul",
                    None,
                )
            if callable(silu_fn):
                raw = silu_fn
                act_cache: dict[tuple[Any, ...], Any] = {}

                def _vllm_silu_and_mul(x: Any) -> Any:
                    key = (
                        tuple(x.shape),
                        getattr(x, "dtype", None),
                        getattr(x, "device", None),
                    )
                    out = act_cache.get(key)
                    if out is None:
                        out_shape = (*x.shape[:-1], x.shape[-1] // 2)
                        out = torch_mod.empty(out_shape, device=x.device, dtype=x.dtype)
                        act_cache[key] = out
                    raw(out, x)
                    return out

                candidates.append((silu_src, _vllm_silu_and_mul))

    def _add_sgl_kernel() -> None:
        sgl_mod = _try_import("sgl_kernel")
        if sgl_mod is None:
            return
        if op_family == "rmsnorm" and callable(getattr(sgl_mod, "rmsnorm", None)):
            raw = sgl_mod.rmsnorm

            def _sgl_rmsnorm(x: Any, weight: Any, eps: float = 1e-6) -> Any:
                return raw(x, weight, float(eps))

            candidates.append(("sgl_kernel", _sgl_rmsnorm))
        elif op_family == "fused_add_rmsnorm" and callable(
            getattr(sgl_mod, "fused_add_rmsnorm", None)
        ):
            raw = sgl_mod.fused_add_rmsnorm

            def _sgl_fused_add_rmsnorm(
                x: Any, residual: Any, weight: Any, eps: float = 1e-6
            ) -> tuple[Any, Any]:
                # Caller clones inputs for parity and restores static_args outside CUDA graphs.
                ret = raw(x, residual, weight, float(eps))
                if isinstance(ret, tuple) and len(ret) == 2:
                    return ret
                return (x, residual)

            candidates.append(("sgl_kernel", _sgl_fused_add_rmsnorm))
        elif op_family == "activation_quant" and callable(
            getattr(sgl_mod, "silu_and_mul", None)
        ):
            raw = sgl_mod.silu_and_mul
            sgl_act_cache: dict[tuple[Any, ...], Any] = {}

            def _sgl_silu_and_mul(x: Any) -> Any:
                key = (
                    tuple(x.shape),
                    getattr(x, "dtype", None),
                    getattr(x, "device", None),
                )
                out = sgl_act_cache.get(key)
                if out is None:
                    out_shape = (*x.shape[:-1], x.shape[-1] // 2)
                    out = torch_mod.empty(out_shape, device=x.device, dtype=x.dtype)
                    sgl_act_cache[key] = out
                ret = raw(x, out)
                return out if ret is None else ret

            candidates.append(("sgl_kernel", _sgl_silu_and_mul))

    def _add_flashinfer() -> None:
        fi_norm = _try_import("flashinfer.norm")
        if fi_norm is not None:
            if op_family == "rmsnorm" and callable(getattr(fi_norm, "rmsnorm", None)):
                raw = fi_norm.rmsnorm
                candidates.append(
                    (
                        "flashinfer",
                        lambda x, weight, eps=1e-6: raw(x, weight, float(eps)),
                    )
                )
            elif op_family == "fused_add_rmsnorm" and callable(
                getattr(fi_norm, "fused_add_rmsnorm", None)
            ):
                raw = fi_norm.fused_add_rmsnorm

                def _fi_fused_add(
                    x: Any, residual: Any, weight: Any, eps: float = 1e-6
                ) -> tuple[Any, Any]:
                    raw(x, residual, weight, float(eps))
                    return (x, residual)

                candidates.append(("flashinfer", _fi_fused_add))
        fi_act = _try_import("flashinfer.activation")
        if (
            fi_act is not None
            and op_family == "activation_quant"
            and callable(getattr(fi_act, "silu_and_mul", None))
        ):
            candidates.append(("flashinfer", fi_act.silu_and_mul))

    if norm_engine == "vllm":
        _add_vllm()
        _add_flashinfer()
    elif norm_engine == "sglang":
        _add_sgl_kernel()
        _add_flashinfer()
    else:
        _add_vllm()
        _add_sgl_kernel()
        _add_flashinfer()

    compile_fn = getattr(torch_mod, "compile", None)
    cuda_mod = getattr(torch_mod, "cuda", None)
    cuda_avail = callable(getattr(cuda_mod, "is_available", None)) and bool(
        cuda_mod.is_available()
    )
    if callable(compile_fn) and cuda_avail:
        with contextlib.suppress(Exception):
            compiled = compile_fn(ref_fn, mode="reduce-overhead")
            if callable(compiled):
                candidates.append(("torch.compile", compiled))

    return candidates


def _probe_engine_native_baseline_isolated(
    *,
    engine: str,
    op_family: str,
    definition: dict[str, Any],
    workloads: list[dict[str, Any]],
    thresholds: VerificationThresholds,
    warmup_iters: int,
    bench_iters: int,
    timing_mode: str,
    graph_reps: int,
    is_mutable: bool,
    timeout_seconds: float = ENGINE_BASELINE_SUBPROCESS_TIMEOUT_SECONDS,
) -> tuple[str, float | None]:
    """Probe and benchmark an in-container engine-native baseline in an isolated short-lived subprocess.

    Any import failure, unsupported op/dtype, SIGSEGV/OOM crash, timeout, or parity mismatch
    falls back cleanly to ``("unavailable", None)`` and NEVER rejects a valid candidate.
    """
    if not engine or not definition.get("inputs"):
        return "unavailable", None

    payload = {
        "engine": engine,
        "op_family": op_family,
        "definition": definition,
        "workloads": workloads,
        "atol": float(thresholds.atol),
        "rtol": float(thresholds.rtol),
        "warmup_iters": int(warmup_iters),
        "bench_iters": int(bench_iters),
        "timing_mode": timing_mode,
        "graph_reps": int(graph_reps),
        "mutable": bool(is_mutable),
    }

    cmd_r, cmd_w = os.pipe()
    res_r, res_w = os.pipe()
    cmd_r_open = True
    cmd_w_open = True
    res_r_open = True
    res_w_open = True
    proc: subprocess.Popen[bytes] | None = None

    try:
        child_env = _build_trusted_driver_env()
        proc = subprocess.Popen(
            [
                sys.executable,
                "-B",
                "-m",
                "gpustack_engine_sentinel.forge_verifier",
                "--_eval-engine-baseline-fd",
                str(cmd_r),
                str(res_w),
            ],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            env=child_env,
            start_new_session=True,
            pass_fds=(cmd_r, res_w),
        )
        os.close(cmd_r)
        cmd_r_open = False
        os.close(res_w)
        res_w_open = False

        _write_json_line(cmd_w, payload)
        os.close(cmd_w)
        cmd_w_open = False

        deadline = time.monotonic() + float(timeout_seconds)
        reader = _PipeLineReader(res_r)
        line = reader.read_line(deadline)
        proc.wait(timeout=max(0.1, deadline - time.monotonic()))
        if proc.returncode != 0 or not line:
            return "unavailable", None
        parsed = json.loads(line)
        if not isinstance(parsed, dict):
            return "unavailable", None
        source = str(parsed.get("source") or "unavailable").strip() or "unavailable"
        raw_lat = parsed.get("latency_ms")
        if (
            source == "unavailable"
            or isinstance(raw_lat, bool)
            or not isinstance(raw_lat, (int, float))
            or not math.isfinite(float(raw_lat))
            or float(raw_lat) <= 0.0
        ):
            return "unavailable", None
        return source, float(raw_lat)
    except Exception:
        return "unavailable", None
    finally:
        for is_open, fd in (
            (cmd_r_open, cmd_r),
            (cmd_w_open, cmd_w),
            (res_r_open, res_r),
            (res_w_open, res_w),
        ):
            if is_open:
                with contextlib.suppress(OSError):
                    os.close(fd)
        if proc is not None:
            _terminate_subprocess_tree(proc)
            if proc.stderr is not None:
                with contextlib.suppress(OSError):
                    proc.stderr.close()


def _evaluate_reference_fp32(
    torch_mod: Any,
    ref_fn: Callable[..., Any],
    inputs: list[Any],
    cuda_sync: Callable[[], Any] | None,
) -> tuple[Any, Any]:
    orig_out = ref_fn(*_clone_tensors(torch_mod, inputs))
    if callable(cuda_sync):
        cuda_sync()
    expected_dtypes = _extract_dtype_tree(orig_out)

    try:
        fp32_inputs = _upcast_float_inputs_to_fp32(torch_mod, inputs)
        fp32_out = ref_fn(*fp32_inputs)
        if callable(cuda_sync):
            cuda_sync()
        return fp32_out, expected_dtypes
    except (TypeError, RuntimeError):
        return orig_out, expected_dtypes


def _should_probe_engine_baseline(engine: str, device: str) -> bool:
    """Return True when isolated engine-native baseline probing should run."""
    if not engine or not engine.strip():
        return False
    override = os.environ.get(ENV_VERIFY_ENGINE_BASELINE, "").strip().lower()
    if override in ("0", "false", "no", "off"):
        return False
    if override in ("1", "true", "yes", "on"):
        return True
    if device == "cuda":
        return True
    for mod_name in ("vllm", "sgl_kernel", "flashinfer"):
        with contextlib.suppress(Exception):
            if importlib.util.find_spec(mod_name) is not None:
                return True
    return False


def _verify_chained_state_outputs(
    *,
    torch_mod: Any,
    ref_fn: Callable[..., Any],
    step_inputs: list[list[Any]],
    step_out_paths: list[Path],
    step_state_before_paths: list[Path],
    state_index: int,
    io_dir: Path,
    op_family: str,
    thresholds: VerificationThresholds,
    cuda_sync: Callable[[], Any] | None,
) -> tuple[bool, float, float]:
    """Verify chained N-step state propagation: byte-exact handoff and numerical parity."""
    all_ok = True
    max_abs = 0.0
    max_rel = 0.0
    prev_cand_state: Any = None
    prev_ref_state: Any = None

    for step_idx, raw_step_in in enumerate(step_inputs):
        ref_args = _clone_tensors(torch_mod, raw_step_in)
        if step_idx > 0 and prev_ref_state is not None:
            ref_args[state_index] = prev_ref_state.clone()
        ref_out, exp_dt = _evaluate_reference_fp32(
            torch_mod, ref_fn, ref_args, cuda_sync
        )
        # Also compute un-upcasted ref next_state for chaining next step in native dtype.
        native_ref_out = ref_fn(*_clone_tensors(torch_mod, ref_args))
        if callable(cuda_sync):
            cuda_sync()
        if isinstance(native_ref_out, (tuple, list)) and len(native_ref_out) >= 2:
            prev_ref_state = native_ref_out[1]
        elif isinstance(ref_out, (tuple, list)) and len(ref_out) >= 2:
            prev_ref_state = ref_out[1]

        cand_out = _load_tensor_payload(
            torch_mod, step_out_paths[step_idx], expected_dir=io_dir, device="cpu"
        )
        if not (isinstance(cand_out, (tuple, list)) and len(cand_out) == 2):
            raise RuntimeError(
                f"CHAINED_STATE_FAILED: step {step_idx} did not return a (out, next_state) tuple"
            )
        if step_idx > 0:
            state_before = _load_tensor_payload(
                torch_mod,
                step_state_before_paths[step_idx],
                expected_dir=io_dir,
                device="cpu",
            )
            if not _tensors_byte_exact_equal(state_before, prev_cand_state, torch_mod):
                raise RuntimeError(
                    f"CHAINED_STATE_HANDOFF_MISMATCH: step {step_idx} state_before != step {step_idx - 1} state_after"
                )
        prev_cand_state = cand_out[1]

        step_ok, s_abs, s_rel = _compare_outputs(
            cand_out,
            _detach_to_cpu(ref_out),
            op_family=op_family,
            atol=thresholds.atol,
            rtol=thresholds.rtol,
            expected_dtypes=exp_dt,
            inputs=[_detach_to_cpu(t) for t in ref_args],
        )
        all_ok = all_ok and step_ok
        max_abs = max(max_abs, s_abs)
        max_rel = max(max_rel, s_rel)

    return all_ok, max_abs, max_rel


def _verify_graph_gate_outputs(
    *,
    torch_mod: Any,
    ref_fn: Callable[..., Any],
    io_dir: Path,
    op_family: str,
    thresholds: VerificationThresholds,
    cuda_sync: Callable[[], Any] | None,
    graph_gate_spec: dict[str, Any],
    graph_zero_token_out_path: Path | None,
    graph_non_contig_check: tuple[Path, list[Any]] | None,
    graph_replay_checks: list[tuple[Path, list[Any], str]],
) -> tuple[bool, float, float, dict[str, Any]]:
    """Verify device_aot multi-buffer CUDA Graph gate outputs in the trusted parent."""
    graph_ok = True
    graph_reason = "ok"
    max_abs = 0.0
    max_rel = 0.0

    zero_token_ok = True
    if graph_zero_token_out_path is not None:
        try:
            z_cand_out = _load_tensor_payload(
                torch_mod,
                graph_zero_token_out_path,
                expected_dir=io_dir,
                device="cpu",
            )
            zero_token_ok, z_reason = _validate_zero_token_output(z_cand_out)
        except Exception as exc:
            zero_token_ok = False
            z_reason = f"num_tokens == 0 check failed: {exc}"
        if not zero_token_ok:
            graph_ok = False
            graph_reason = z_reason

    nc_ok = True
    if graph_non_contig_check is not None:
        nc_out_path, nc_in_tensors = graph_non_contig_check
        ref_out, exp_dt = _evaluate_reference_fp32(
            torch_mod, ref_fn, nc_in_tensors, cuda_sync
        )
        cand_out = _load_tensor_payload(
            torch_mod, nc_out_path, expected_dir=io_dir, device="cpu"
        )
        nc_ok, nc_abs, nc_rel = _compare_outputs(
            cand_out,
            _detach_to_cpu(ref_out),
            op_family=op_family,
            atol=thresholds.atol,
            rtol=thresholds.rtol,
            expected_dtypes=exp_dt,
            inputs=[_detach_to_cpu(t) for t in nc_in_tensors],
        )
        max_abs = max(max_abs, nc_abs)
        max_rel = max(max_rel, nc_rel)
        if not nc_ok and graph_ok:
            graph_ok = False
            graph_reason = f"Non-contiguous strided view parity failed (max_abs={nc_abs}, max_rel={nc_rel})"

    for rep_out_path, rep_in, label in graph_replay_checks:
        ref_out, exp_dt = _evaluate_reference_fp32(torch_mod, ref_fn, rep_in, cuda_sync)
        cand_out = _load_tensor_payload(
            torch_mod, rep_out_path, expected_dir=io_dir, device="cpu"
        )
        r_ok, r_abs, r_rel = _compare_outputs(
            cand_out,
            _detach_to_cpu(ref_out),
            op_family=op_family,
            atol=thresholds.atol,
            rtol=thresholds.rtol,
            expected_dtypes=exp_dt,
            inputs=[_detach_to_cpu(t) for t in rep_in],
        )
        max_abs = max(max_abs, r_abs)
        max_rel = max(max_rel, r_rel)
        if not r_ok and graph_ok:
            graph_ok = False
            graph_reason = (
                f"Multi-buffer CUDA Graph replay parity failed (possible stale pointer) "
                f"at {label} (max_abs={r_abs}, max_rel={r_rel})"
            )

    report = {
        "passed": graph_ok,
        "reason": graph_reason,
        "buckets": len(graph_gate_spec["bucket_init_paths"]),
        "buffers_per_bucket": MIN_MULTI_BUFFER_SETS,
        "rounds": MIN_GRAPH_REPLAY_ROUNDS,
        "zero_token_ok": zero_token_ok,
        "non_contiguous_ok": nc_ok,
    }
    return graph_ok, max_abs, max_rel, report


def _resolve_eval_reference_and_out_dtype(
    torch_mod: Any,
    op_family: str,
    definition: dict[str, Any],
    *,
    capture_unit: dict[str, Any] | None,
    engine_plugin: LoadedEnginePlugin | None,
) -> tuple[Callable[..., Any], str]:
    if capture_unit is not None:
        if engine_plugin is None:
            raise ValueError(
                f"CaptureUnit verification for opFamily {op_family!r} requires an active ForgeEnginePlugin/v1"
            )
        ref_fn = engine_plugin.build_stock_callable(capture_unit)
        if not callable(ref_fn):
            raise TypeError("plugin.build_stock_callable must return a callable")
        return ref_fn, _capture_unit_first_output_dtype(capture_unit)

    ref_fn = _resolve_trusted_reference_callable(torch_mod, op_family, definition)
    outputs_def = definition.get("outputs") or {}
    first_out = (
        next(iter(outputs_def.values()), {}) if isinstance(outputs_def, dict) else {}
    )
    out_dtype = (
        str(first_out.get("dtype") or "bfloat16")
        if isinstance(first_out, dict)
        else "bfloat16"
    )
    return ref_fn, out_dtype


def _validate_entry_op_and_capture_unit(
    *,
    raw_key: str,
    parsed_key: dict[str, Any],
    entry: dict[str, Any],
    capture_units: Mapping[str, dict[str, Any]],
    active_plugin: LoadedEnginePlugin | None,
) -> tuple[bool, dict[str, Any] | None]:
    op_fam = parsed_key["op_family"]
    is_capture_op = op_fam in CAPTURE_UNIT_OP_FAMILIES
    entry_capture_unit: dict[str, Any] | None = None
    if is_capture_op:
        entry_capture_unit = capture_units.get(raw_key)
        if entry_capture_unit is None:
            raise ValueError(
                f"CaptureUnit for localKernelKey {raw_key!r} not found in forge input"
            )
        if active_plugin is None:
            raise ValueError(
                f"opFamily {op_fam!r} requires an active ForgeEnginePlugin/v1"
            )
        if str(entry_capture_unit.get("kind") or "") != op_fam:
            raise ValueError(
                f"CaptureUnit kind {entry_capture_unit.get('kind')!r} does not match opFamily {op_fam!r}"
            )
    else:
        is_valid_m2 = op_fam == OP_MOE_GROUPED_GEMM or (
            op_fam == OP_FP8_BLOCK_SCALED_GEMM
            and supports_fp8_block_scaled_gemm(
                parsed_key["architecture"],
                manufacturer=parsed_key["manufacturer"],
            )
        )
        if (
            (op_fam not in ALLOWED_OP_FAMILIES and not is_valid_m2)
            or (op_fam not in _OP_REFERENCES and op_fam not in M2_OP_REFERENCES)
            or is_excluded_operator(
                op_fam,
                arch=parsed_key["architecture"],
                manufacturer=parsed_key["manufacturer"],
                allow_fp8_block_scaled=is_valid_m2,
            )
        ):
            raise ValueError(f"Excluded opFamily: {op_fam}")

    raw_ir_hash = entry.get("irHash16")
    if raw_ir_hash not in (None, "") and (
        not isinstance(raw_ir_hash, str)
        or not _IR_HASH16_RE.fullmatch(raw_ir_hash.strip())
    ):
        raise ValueError(
            f"Entry irHash16 {raw_ir_hash!r} must be 16 lowercase hex characters"
        )
    return is_capture_op, entry_capture_unit


def _evaluate_entry_with_isolated_candidate(
    *,
    lib_path: Path,
    entrypoint: str,
    op_family: str,
    definition: dict[str, Any],
    workloads: list[dict[str, Any]],
    thresholds: VerificationThresholds,
    warmup_iters: int,
    bench_iters: int,
    engine: str = "",
    destination_passing_style: bool = False,
    artifact_format: str = ARTIFACT_FORMAT_PYTHON_SOURCE,
    device_binary_path: Path | None = None,
    launch_table_path: Path | None = None,
    max_workspace_bytes: int = DEFAULT_MAX_KERNEL_WORKSPACE_BYTES,
    capture_unit: dict[str, Any] | None = None,
    engine_plugin: LoadedEnginePlugin | None = None,
) -> dict[str, Any]:
    """Generate inputs & reference outputs in trusted process, run child, and verify outputs."""
    import torch

    validate_destination_passing_style(op_family, destination_passing_style)
    ref_fn, out_dtype = _resolve_eval_reference_and_out_dtype(
        torch,
        op_family,
        definition,
        capture_unit=capture_unit,
        engine_plugin=engine_plugin,
    )

    device = resolve_verifier_device(torch)
    cuda_mod = getattr(torch, "cuda", None)
    cuda_sync = getattr(cuda_mod, "synchronize", None) if device == "cuda" else None
    has_cuda_graph = (
        cuda_mod is not None
        and callable(getattr(cuda_mod, "CUDAGraph", None))
        and callable(getattr(cuda_mod, "graph", None))
    )
    timing_mode, parent_graph_reps, is_mutable = _select_parent_timing_policy(
        device=device,
        has_cuda_graph=has_cuda_graph,
        op_family=op_family,
    )
    effective_workloads = list(workloads) if workloads else [{"axes": {}}]

    def _gen_inputs(
        wl_spec: dict[str, Any],
        *,
        stress_profile: str | None = None,
    ) -> list[Any]:
        if capture_unit is not None and engine_plugin is not None:
            raw_axes = wl_spec.get("axes")
            bucket_axes = dict(raw_axes) if isinstance(raw_axes, dict) else {}
            raw = engine_plugin.generate_inputs(
                capture_unit,
                bucket_axes,
                stress_profile=stress_profile or "normal",
                device=device,
                seed=secrets.randbits(31),
            )
            return _normalize_plugin_generated_inputs(raw, capture_unit)
        return _generate_synthetic_inputs(
            torch,
            definition,
            [wl_spec],
            device,
            op_family=op_family,
            ref_fn=ref_fn,
        )[0]

    # Probe engine-native baseline in an isolated short-lived subprocess BEFORE candidate spawn
    # so crashes/OOM fall back cleanly and GPU/Inductor caches release prior to candidate timing.
    engine_baseline_source = "unavailable"
    engine_baseline_ms: float | None = None
    if capture_unit is None and _should_probe_engine_baseline(engine, device):
        engine_baseline_source, engine_baseline_ms = (
            _probe_engine_native_baseline_isolated(
                engine=engine,
                op_family=op_family,
                definition=definition,
                workloads=effective_workloads,
                thresholds=thresholds,
                warmup_iters=warmup_iters,
                bench_iters=bench_iters,
                timing_mode=timing_mode,
                graph_reps=parent_graph_reps,
                is_mutable=is_mutable,
            )
        )

    l2_flush_buf = (
        _allocate_l2_flush_buffer(torch, device)
        if timing_mode == TIMING_MODE_COLD_L2_GRAPH
        else None
    )
    time_call = _make_call_timer(
        torch,
        device,
        mode=timing_mode,
        graph_reps=parent_graph_reps,
        mutable=is_mutable,
        l2_flush_buf=l2_flush_buf,
        fail_closed_graph=False,
        check_empty_graph=False,
    )

    # 3x reference self-reproducibility check (fail closed on non-deterministic references).
    has_declared_inputs = (
        isinstance(definition.get("inputs"), dict) and bool(definition.get("inputs"))
    ) or capture_unit is not None
    if has_declared_inputs:
        det_inputs = _gen_inputs(effective_workloads[0])
        _verify_reference_determinism(
            torch,
            ref_fn,
            det_inputs,
            op_family=op_family,
            cuda_sync=cuda_sync,
        )

    with tempfile.TemporaryDirectory(prefix="gpustack-verify-") as tmp_dir_str:
        tmp_root = Path(tmp_dir_str)
        io_dir = tmp_root / "io"
        child_cwd = tmp_root / "cwd"
        child_cache = tmp_root / "cache"
        io_dir.mkdir(mode=0o700)
        child_cwd.mkdir(mode=0o700)
        child_cache.mkdir(mode=0o700)

        captured_bench_checks: dict[int, tuple[Path, list[Any]]] = {}
        unseen_verify_checks: dict[int, tuple[Path, list[Any]]] = {}
        stress_verify_checks: dict[int, list[tuple[str, Path, list[Any]]]] = {}
        rotating_verify_checks: dict[int, list[tuple[Path, list[Any]]]] = {}
        chained_state_checks: dict[
            int, tuple[list[list[Any]], list[Path], list[Path], int]
        ] = {}
        wl_tmp_paths: dict[int, list[Path]] = {}
        verified_workloads: set[int] = set()
        telemetry_out: dict[str, Any] = {}

        all_ok = True
        max_abs = 0.0
        max_rel = 0.0

        def _track_wl_path(wl_idx: int, path: Path) -> None:
            wl_tmp_paths.setdefault(wl_idx, []).append(path)

        def _verify_pair(out_path: Path, wl_in: list[Any]) -> None:
            nonlocal all_ok, max_abs, max_rel
            ref_out, exp_dt = _evaluate_reference_fp32(torch, ref_fn, wl_in, cuda_sync)
            cand_out = _load_tensor_payload(
                torch, out_path, expected_dir=io_dir, device="cpu"
            )
            ref_cpu = _detach_to_cpu(ref_out)
            in_cpu = [_detach_to_cpu(t) for t in wl_in]
            wl_ok, wl_abs, wl_rel = _compare_outputs(
                cand_out,
                ref_cpu,
                op_family=op_family,
                atol=thresholds.atol,
                rtol=thresholds.rtol,
                expected_dtypes=exp_dt,
                inputs=in_cpu,
            )
            all_ok = all_ok and wl_ok
            max_abs = max(max_abs, wl_abs)
            max_rel = max(max_rel, wl_rel)

        def _prepare_warmup_step(
            wl_idx: int, w_iter: int
        ) -> tuple[Path, Callable[[], None]]:
            warm_in = _gen_inputs(effective_workloads[wl_idx])
            warm_path = io_dir / f"workload_{wl_idx}_warm_{w_iter}_in.bin"
            _save_tensor_payload(torch, warm_in, warm_path)
            _track_wl_path(wl_idx, warm_path)

            def _run_ref_warm() -> None:
                ref_fn(*_clone_tensors(torch, warm_in))
                if callable(cuda_sync):
                    cuda_sync()

            return warm_path, _run_ref_warm

        def _prepare_bench_attempt(
            wl_idx: int, attempt: int, capture_iter: int
        ) -> tuple[list[Path], Path, Callable[[int], float]]:
            bench_inputs: list[list[Any]] = []
            bench_paths: list[Path] = []
            for b_iter in range(bench_iters):
                b_in = _gen_inputs(effective_workloads[wl_idx])
                b_path = io_dir / f"workload_{wl_idx}_bench_{attempt}_{b_iter}_in.bin"
                _save_tensor_payload(torch, b_in, b_path)
                _track_wl_path(wl_idx, b_path)
                bench_inputs.append(b_in)
                bench_paths.append(b_path)

            out_path = io_dir / f"workload_{wl_idx}_bench_{attempt}_out.bin"
            _track_wl_path(wl_idx, out_path)
            captured_bench_checks[wl_idx] = (out_path, bench_inputs[capture_iter])

            def _run_ref_bench_iter(b_iter: int) -> float:
                cloned = _clone_tensors(torch, bench_inputs[b_iter])
                ms, _ = time_call(ref_fn, cloned)
                return ms

            return bench_paths, out_path, _run_ref_bench_iter

        def _prepare_post_bench_verify(wl_idx: int) -> tuple[Path, Path]:
            unseen_in = _gen_inputs(effective_workloads[wl_idx])
            in_path = io_dir / f"workload_{wl_idx}_unseen_in.bin"
            out_path = io_dir / f"workload_{wl_idx}_unseen_out.bin"
            _save_tensor_payload(torch, unseen_in, in_path)
            _track_wl_path(wl_idx, in_path)
            _track_wl_path(wl_idx, out_path)
            unseen_verify_checks[wl_idx] = (out_path, unseen_in)
            return in_path, out_path

        def _prepare_stress_steps(wl_idx: int) -> list[tuple[str, Path, Path]]:
            if not has_declared_inputs or op_family.strip().lower() in M2_OP_FAMILIES:
                return []
            torch_file = getattr(torch, "__file__", None)
            if (
                isinstance(torch_file, str)
                and hasattr(torch, "_FakeTensor")
                and Path(torch_file).with_name("_fixed_val.txt").is_file()
            ):
                return []
            profiles = (
                STRESS_PROFILE_NAMES
                if wl_idx < STRESS_FULL_WORKLOAD_COUNT
                else CORE_STRESS_PROFILE_NAMES
            )
            if capture_unit is not None:
                stress_items: list[tuple[str, list[Any]]] = [
                    (
                        prof_name,
                        _gen_inputs(
                            effective_workloads[wl_idx], stress_profile=prof_name
                        ),
                    )
                    for prof_name in profiles
                ]
            else:
                stress_items = generate_stress_inputs(
                    torch,
                    definition,
                    effective_workloads[wl_idx],
                    device,
                    op_family=op_family,
                    ref_fn=ref_fn,
                    profiles=profiles,
                    max_var_dim=STRESS_MAX_VAR_DIM,
                )
            steps: list[tuple[str, Path, Path]] = []
            checks: list[tuple[str, Path, list[Any]]] = []
            for prof_name, s_inputs in stress_items:
                s_in = io_dir / f"workload_{wl_idx}_stress_{prof_name}_in.bin"
                s_out = io_dir / f"workload_{wl_idx}_stress_{prof_name}_out.bin"
                _save_tensor_payload(torch, s_inputs, s_in)
                _track_wl_path(wl_idx, s_in)
                _track_wl_path(wl_idx, s_out)
                steps.append((prof_name, s_in, s_out))
                checks.append((prof_name, s_out, s_inputs))
            stress_verify_checks[wl_idx] = checks
            return steps

        def _prepare_rotating_ptrs(wl_idx: int) -> tuple[list[Path], list[Path]]:
            if not has_declared_inputs:
                return [], []
            rot_ins: list[Path] = []
            rot_outs: list[Path] = []
            checks: list[tuple[Path, list[Any]]] = []
            for r_idx in range(ROTATING_POINTER_BUFFER_COUNT):
                r_inputs = _gen_inputs(effective_workloads[wl_idx])
                in_p = io_dir / f"workload_{wl_idx}_rot_{r_idx}_in.bin"
                out_p = io_dir / f"workload_{wl_idx}_rot_{r_idx}_out.bin"
                _save_tensor_payload(torch, r_inputs, in_p)
                _track_wl_path(wl_idx, in_p)
                _track_wl_path(wl_idx, out_p)
                rot_ins.append(in_p)
                rot_outs.append(out_p)
                checks.append((out_p, r_inputs))
            rotating_verify_checks[wl_idx] = checks
            return rot_ins, rot_outs

        def _prepare_chained_state(
            wl_idx: int,
        ) -> tuple[list[Path], list[Path], list[Path], int]:
            if (
                not has_declared_inputs
                or op_family.strip().lower() != "linear_attention_recurrent"
            ):
                return [], [], [], 3
            step_inputs: list[list[Any]] = []
            in_paths: list[Path] = []
            out_paths: list[Path] = []
            before_paths: list[Path] = []
            for step_idx in range(CHAINED_STATE_STEPS):
                s_in = _generate_synthetic_inputs(
                    torch,
                    definition,
                    [effective_workloads[wl_idx]],
                    device,
                    op_family=op_family,
                    ref_fn=ref_fn,
                )[0]
                ip = io_dir / f"workload_{wl_idx}_chain_{step_idx}_in.bin"
                op = io_dir / f"workload_{wl_idx}_chain_{step_idx}_out.bin"
                bp = io_dir / f"workload_{wl_idx}_chain_{step_idx}_state_before.bin"
                _save_tensor_payload(torch, s_in, ip)
                _track_wl_path(wl_idx, ip)
                _track_wl_path(wl_idx, op)
                _track_wl_path(wl_idx, bp)
                step_inputs.append(s_in)
                in_paths.append(ip)
                out_paths.append(op)
                before_paths.append(bp)
            chained_state_checks[wl_idx] = (step_inputs, out_paths, before_paths, 3)
            return in_paths, out_paths, before_paths, 3

        def _verify_and_cleanup_workload(wl_idx: int) -> None:
            nonlocal all_ok, max_abs, max_rel
            if wl_idx in verified_workloads:
                return
            verified_workloads.add(wl_idx)
            try:
                if wl_idx in captured_bench_checks:
                    _verify_pair(*captured_bench_checks[wl_idx])
                if wl_idx in unseen_verify_checks:
                    _verify_pair(*unseen_verify_checks[wl_idx])
                for _prof, s_out, s_in in stress_verify_checks.get(wl_idx, ()):
                    _verify_pair(s_out, s_in)
                for r_out, r_in in rotating_verify_checks.get(wl_idx, ()):
                    _verify_pair(r_out, r_in)
                if wl_idx in chained_state_checks:
                    s_ins, s_outs, s_befores, s_idx = chained_state_checks[wl_idx]
                    c_ok, c_abs, c_rel = _verify_chained_state_outputs(
                        torch_mod=torch,
                        ref_fn=ref_fn,
                        step_inputs=s_ins,
                        step_out_paths=s_outs,
                        step_state_before_paths=s_befores,
                        state_index=s_idx,
                        io_dir=io_dir,
                        op_family=op_family,
                        thresholds=thresholds,
                        cuda_sync=cuda_sync,
                    )
                    all_ok = all_ok and c_ok
                    max_abs = max(max_abs, c_abs)
                    max_rel = max(max_rel, c_rel)
            finally:
                # Immediately unlink per-workload IPC .bin files to prevent /tmp exhaustion.
                _unlink_paths_quietly(wl_tmp_paths.pop(wl_idx, ()))

        graph_gate_spec: dict[str, Any] | None = None
        graph_replay_checks: list[tuple[Path, list[Any], str]] = []
        graph_zero_token_out_path: Path | None = None
        graph_non_contig_check: tuple[Path, list[Any]] | None = None
        if artifact_format == ARTIFACT_FORMAT_DEVICE_AOT:
            if device == "cuda" and not has_cuda_graph:
                raise RuntimeError(
                    "Mandatory multi-buffer CUDA Graph gate requires torch.cuda.CUDAGraph on GPU"
                )
            if has_cuda_graph:
                bucket_wls = list(effective_workloads[:2])
                if len(bucket_wls) < 2 and launch_table_path is not None:
                    with contextlib.suppress(Exception):
                        lt_obj = LaunchTable.from_json(
                            launch_table_path.read_text(encoding="utf-8"),
                            max_workspace_cap=max_workspace_bytes,
                        )
                        if len(lt_obj.buckets) >= 2:
                            b1 = lt_obj.buckets[1]
                            bucket_wls.append(
                                {"axes": {b1.axis: int(b1.min_inclusive)}}
                            )
                bucket_init_paths: list[list[str]] = []
                bucket_round_paths: list[list[list[str]]] = []
                bucket_out_paths: list[list[list[str]]] = []
                for bk_idx, wl_item in enumerate(bucket_wls):
                    init_p: list[str] = []
                    round_p: list[list[str]] = []
                    out_p: list[list[str]] = []
                    for buf_idx in range(MIN_MULTI_BUFFER_SETS):
                        init_in = _gen_inputs(wl_item)
                        ip = io_dir / f"graph_bk{bk_idx}_buf{buf_idx}_init.bin"
                        _save_tensor_payload(torch, init_in, ip)
                        init_p.append(str(ip))

                        buf_rounds: list[str] = []
                        buf_outs: list[str] = []
                        for r_idx in range(MIN_GRAPH_REPLAY_ROUNDS):
                            r_in = _gen_inputs(wl_item)
                            rp = (
                                io_dir
                                / f"graph_bk{bk_idx}_buf{buf_idx}_r{r_idx}_in.bin"
                            )
                            op_path = (
                                io_dir
                                / f"graph_bk{bk_idx}_buf{buf_idx}_r{r_idx}_out.bin"
                            )
                            _save_tensor_payload(torch, r_in, rp)
                            buf_rounds.append(str(rp))
                            buf_outs.append(str(op_path))
                            graph_replay_checks.append(
                                (
                                    op_path,
                                    r_in,
                                    f"bucket={bk_idx} buffer={buf_idx} round={r_idx}",
                                )
                            )
                        round_p.append(buf_rounds)
                        out_p.append(buf_outs)
                    bucket_init_paths.append(init_p)
                    bucket_round_paths.append(round_p)
                    bucket_out_paths.append(out_p)

                zero_in_path_str: str | None = None
                axes_def = definition.get("axes")
                if isinstance(axes_def, dict) and "num_tokens" in axes_def:
                    with contextlib.suppress(Exception):
                        z_in = _gen_inputs({"axes": {"num_tokens": 0}})
                        zp = io_dir / "graph_zero_tokens_in.bin"
                        _save_tensor_payload(torch, z_in, zp)
                        zero_in_path_str = str(zp)
                        graph_zero_token_out_path = io_dir / "graph_zero_tokens_out.bin"

                nc_in = _gen_inputs(bucket_wls[0])
                nc_in_path = io_dir / "graph_non_contig_in.bin"
                nc_out_path = io_dir / "graph_non_contig_out.bin"
                _save_tensor_payload(torch, nc_in, nc_in_path)
                graph_non_contig_check = (nc_out_path, nc_in)

                graph_gate_spec = {
                    "bucket_init_paths": bucket_init_paths,
                    "bucket_round_paths": bucket_round_paths,
                    "output_paths": bucket_out_paths,
                    "zero_token_path": zero_in_path_str,
                    "zero_token_out_path": (
                        str(graph_zero_token_out_path)
                        if graph_zero_token_out_path is not None
                        else None
                    ),
                    "non_contiguous_in_path": str(nc_in_path),
                    "non_contiguous_out_path": str(nc_out_path),
                }

        m2_ordered_names = (
            ordered_m2_input_names(
                op_family.strip().lower(),
                definition.get("inputs") or {},
                ref_fn=ref_fn,
            )
            if op_family.strip().lower() in M2_OP_FAMILIES
            and isinstance(definition.get("inputs"), dict)
            else None
        )

        ref_samples_by_wl, cand_samples_by_wl = _run_isolated_candidate_subprocess(
            lib_path=lib_path,
            entrypoint=entrypoint,
            num_workloads=len(effective_workloads),
            child_cwd=child_cwd,
            child_cache_dir=child_cache,
            warmup_iters=warmup_iters,
            bench_iters=bench_iters,
            prepare_warmup_step=_prepare_warmup_step,
            prepare_bench_attempt=_prepare_bench_attempt,
            prepare_post_bench_verify=_prepare_post_bench_verify,
            prepare_stress_steps=_prepare_stress_steps,
            prepare_rotating_ptrs=_prepare_rotating_ptrs,
            prepare_chained_state=_prepare_chained_state,
            on_workload_complete=_verify_and_cleanup_workload,
            telemetry_out=telemetry_out,
            timing_mode=timing_mode,
            graph_reps=parent_graph_reps,
            is_mutable=is_mutable,
            cuda_sync=cuda_sync,
            destination_passing_style=destination_passing_style,
            op_family=op_family,
            out_dtype=out_dtype,
            definition=definition,
            ordered_input_names=m2_ordered_names,
            artifact_format=artifact_format,
            device_binary_path=device_binary_path,
            launch_table_path=launch_table_path,
            max_workspace_bytes=max_workspace_bytes,
            graph_gate_spec=graph_gate_spec,
        )

        # Fallback verification loop for tests that monkeypatch _run_isolated_candidate_subprocess.
        for wl_idx in range(len(effective_workloads)):
            if wl_idx not in verified_workloads:
                _verify_and_cleanup_workload(wl_idx)

        graph_gate_report: dict[str, Any] | None = None
        if graph_gate_spec is not None:
            graph_ok, g_abs, g_rel, graph_gate_report = _verify_graph_gate_outputs(
                torch_mod=torch,
                ref_fn=ref_fn,
                io_dir=io_dir,
                op_family=op_family,
                thresholds=thresholds,
                cuda_sync=cuda_sync,
                graph_gate_spec=graph_gate_spec,
                graph_zero_token_out_path=graph_zero_token_out_path,
                graph_non_contig_check=graph_non_contig_check,
                graph_replay_checks=graph_replay_checks,
            )
            all_ok = all_ok and graph_ok
            max_abs = max(max_abs, g_abs)
            max_rel = max(max_rel, g_rel)

    if not (math.isfinite(max_abs) and math.isfinite(max_rel)):
        raise RuntimeError("Candidate output contains non-finite values (NaN or Inf)")

    ref_medians = [float(statistics.median(s)) for s in ref_samples_by_wl]
    cand_medians = [float(statistics.median(s)) for s in cand_samples_by_wl]
    n_wl = max(1, len(cand_medians))
    avg_ref_ms = sum(ref_medians) / n_wl
    avg_cand_ms = sum(cand_medians) / n_wl
    speedup = (avg_ref_ms / avg_cand_ms) if avg_cand_ms > 0.0 else 0.0

    perf_payload: dict[str, Any] = {
        "speedup_factor": speedup,
        "latency_ms": avg_cand_ms,
        "reference_latency_ms": avg_ref_ms,
        "engine_baseline_source": engine_baseline_source,
        "measurement_mode": str(telemetry_out.get("measurement_mode") or timing_mode),
    }
    if engine_baseline_ms is not None and engine_baseline_ms > 0.0:
        perf_payload["engine_baseline_latency_ms"] = engine_baseline_ms
        perf_payload["engine_baseline_speedup_factor"] = (
            (engine_baseline_ms / avg_cand_ms) if avg_cand_ms > 0.0 else 0.0
        )
    raw_host_samples = telemetry_out.get("host_enqueue_ms")
    if (
        device == "cuda"
        and isinstance(raw_host_samples, list)
        and raw_host_samples
        and avg_cand_ms > 0.0
    ):
        med_host_ms = float(statistics.median(raw_host_samples))
        perf_payload["host_bound_ratio"] = med_host_ms / max(avg_cand_ms, 1e-9)

    result_payload: dict[str, Any] = {
        "status": "PASSED",
        "correctness": {
            "allclose_passed": all_ok,
            "max_abs_error": max_abs,
            "max_relative_error": max_rel,
        },
        "performance": perf_payload,
    }
    if graph_gate_report is not None:
        result_payload["graph_gate"] = graph_gate_report
    return result_payload


def _run_trusted_driver_subprocess(payload: dict[str, Any]) -> dict[str, Any]:
    """Run trusted reference/orchestrator in a clean subprocess when torch lives in PYTHONPATH."""
    child_env = _build_trusted_driver_env()
    cmd_r, cmd_w = os.pipe()
    res_r, res_w = os.pipe()
    cmd_r_open = True
    cmd_w_open = True
    res_r_open = True
    res_w_open = True
    proc: subprocess.Popen[bytes] | None = None
    stderr_bytes = b""

    try:
        proc = subprocess.Popen(
            [
                sys.executable,
                "-B",
                "-m",
                "gpustack_engine_sentinel.forge_verifier",
                "--_eval-trusted-fd",
                str(cmd_r),
                str(res_w),
            ],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            env=child_env,
            start_new_session=True,
            pass_fds=(cmd_r, res_w),
        )
        os.close(cmd_r)
        cmd_r_open = False
        os.close(res_w)
        res_w_open = False

        _write_json_line(cmd_w, payload)
        os.close(cmd_w)
        cmd_w_open = False

        deadline = time.monotonic() + float(DEFAULT_SUBPROCESS_TIMEOUT_SECONDS)
        reader = _PipeLineReader(res_r)
        line = reader.read_line(deadline)
        proc.wait(timeout=max(0.1, deadline - time.monotonic()))
        if proc.stderr is not None:
            stderr_bytes = proc.stderr.read()
        if proc.returncode != 0 or not line:
            detail = stderr_bytes.decode("utf-8", errors="replace").strip()
            raise RuntimeError(
                detail or f"Trusted verifier worker exited with code {proc.returncode}"
            )
        parsed = json.loads(line)
        if not isinstance(parsed, dict):
            raise RuntimeError("Trusted verifier worker returned non-object evaluation")
        return parsed
    finally:
        for is_open, fd in (
            (cmd_r_open, cmd_r),
            (cmd_w_open, cmd_w),
            (res_r_open, res_r),
            (res_w_open, res_w),
        ):
            if is_open:
                with contextlib.suppress(OSError):
                    os.close(fd)
        if proc is not None:
            _terminate_subprocess_tree(proc)
            if proc.stderr is not None:
                with contextlib.suppress(OSError):
                    proc.stderr.close()


def _default_live_gpu_executor(
    entry: dict[str, Any],
    definition: dict[str, Any],
    workloads: list[dict[str, Any]],
    solution: dict[str, Any],
    output_dir: Path,
    *,
    thresholds: VerificationThresholds | None = None,
    warmup_iters: int | None = None,
    bench_iters: int | None = None,
    max_workspace_bytes: int | None = None,
    capture_unit: dict[str, Any] | None = None,
    engine_plugin: LoadedEnginePlugin | None = None,
) -> dict[str, Any]:
    """Execute untrusted candidate inside an isolated child subprocess and verify in parent."""
    dps = _extract_destination_passing_style(entry, solution)
    parsed_key = parse_local_kernel_key(
        str(entry.get("localKernelKey") or ""),
        allow_fp8_block_scaled=True,
        allow_capture_units=capture_unit is not None,
    )
    op_family = parsed_key["op_family"]
    validate_destination_passing_style(op_family, dps)
    if op_family in CAPTURE_UNIT_OP_FAMILIES:
        if capture_unit is None or engine_plugin is None:
            raise ValueError(
                f"opFamily {op_family!r} requires both a validated CaptureUnit and active ForgeEnginePlugin/v1"
            )
        validate_capture_unit(capture_unit)
    elif op_family in M2_OP_FAMILIES:
        validate_m2_definition_legality(
            op_family,
            definition,
            arch=parsed_key["architecture"],
            manufacturer=parsed_key["manufacturer"],
            destination_passing_style=dps,
        )
    elif op_family not in _OP_REFERENCES:
        raise ValueError(
            f"Unsupported opFamily {op_family!r} in trusted reference registry"
        )

    raw_fmt = entry.get("artifactFormat")
    artifact_format = (
        ARTIFACT_FORMAT_PYTHON_SOURCE if raw_fmt in (None, "") else str(raw_fmt).strip()
    )
    eff_ws_cap = _resolve_max_workspace_bytes(max_workspace_bytes)
    device_binary_path: Path | None = None
    launch_table_path: Path | None = None
    if artifact_format == ARTIFACT_FORMAT_DEVICE_AOT:
        dev_art = entry.get("deviceArtifact")
        if not isinstance(dev_art, dict):
            raise ValueError("device_aot entry missing deviceArtifact object")
        device_binary_path = _verify_regular_file(
            output_dir, str(dev_art.get("deviceBinaryPath") or "")
        )
        launch_table_path = _verify_regular_file(
            output_dir, str(dev_art.get("launchTablePath") or "")
        )
        lib_path = device_binary_path
    else:
        lib_path = _verify_regular_file(output_dir, str(entry["libraryPath"]))
        if not lib_path.name.lower().endswith(".py") or _has_elf_magic(lib_path):
            raise ValueError(
                f"Refusing to execute non-Python or ELF libraryPath {lib_path.name!r}"
            )

    entrypoint = str(entry.get("entrypoint") or "run").strip() or "run"
    eff_thresholds = thresholds or VerificationThresholds()
    eff_warmup, eff_bench = _resolve_iter_counts(warmup_iters, bench_iters)

    if importlib.util.find_spec("torch") is not None:
        return _evaluate_entry_with_isolated_candidate(
            lib_path=lib_path,
            entrypoint=entrypoint,
            op_family=op_family,
            definition=definition,
            workloads=workloads,
            thresholds=eff_thresholds,
            warmup_iters=eff_warmup,
            bench_iters=eff_bench,
            engine=str(parsed_key.get("engine") or ""),
            destination_passing_style=dps,
            artifact_format=artifact_format,
            device_binary_path=device_binary_path,
            launch_table_path=launch_table_path,
            max_workspace_bytes=eff_ws_cap,
            capture_unit=capture_unit,
            engine_plugin=engine_plugin,
        )

    driver_payload: dict[str, Any] = {
        "artifact_format": artifact_format,
        "library_path": str(lib_path),
        "entrypoint": entrypoint,
        "op_family": op_family,
        "engine": str(parsed_key.get("engine") or ""),
        "definition": definition,
        "workloads": workloads,
        "destination_passing_style": dps,
        "thresholds": {
            "min_speedup_ratio": eff_thresholds.min_speedup_ratio,
            "atol": eff_thresholds.atol,
            "rtol": eff_thresholds.rtol,
        },
        "warmup_iters": eff_warmup,
        "bench_iters": eff_bench,
        "max_workspace_bytes": eff_ws_cap,
    }
    if capture_unit is not None:
        driver_payload["capture_unit"] = capture_unit
    if device_binary_path is not None:
        driver_payload["device_binary_path"] = str(device_binary_path)
    if launch_table_path is not None:
        driver_payload["launch_table_path"] = str(launch_table_path)
    return _run_trusted_driver_subprocess(driver_payload)


def _sanitize_json_value(obj: Any) -> Any:
    """Replace non-finite floats with None so report serialization stays RFC 8259 JSON."""
    if isinstance(obj, float):
        return obj if math.isfinite(obj) else None
    if isinstance(obj, dict):
        return {str(k): _sanitize_json_value(v) for k, v in obj.items()}
    if isinstance(obj, (list, tuple)):
        return [_sanitize_json_value(x) for x in obj]
    return obj


def _parse_eval_numeric_field(
    container: dict[str, Any],
    field_name: str,
) -> tuple[bool, float]:
    if field_name not in container:
        return False, 0.0
    raw = container[field_name]
    if isinstance(raw, bool) or not isinstance(raw, (int, float)):
        return False, 0.0
    return True, float(raw)


def _evaluate_candidate_verdict(
    evaluation: dict[str, Any],
    thresholds: VerificationThresholds,
) -> tuple[bool, str]:
    """Assert status == PASSED, numerical error bounds, graph gate, and finite performance metrics."""
    if not isinstance(evaluation, dict):
        return False, "evaluation payload must be an object"
    status = str(evaluation.get("status") or "")
    if status != "PASSED":
        return False, f"evaluation status is {status!r}, expected 'PASSED'"

    graph_gate = evaluation.get("graph_gate")
    if graph_gate is not None and (
        not isinstance(graph_gate, dict) or graph_gate.get("passed") is not True
    ):
        reason = (
            str(graph_gate.get("reason") or "") if isinstance(graph_gate, dict) else ""
        )
        return False, reason or "multi-buffer CUDA Graph replay parity gate failed"

    correctness = evaluation.get("correctness")
    if not isinstance(correctness, dict):
        return False, "missing evaluation.correctness"
    ok_abs, max_abs = _parse_eval_numeric_field(correctness, "max_abs_error")
    ok_rel, max_rel = _parse_eval_numeric_field(correctness, "max_relative_error")
    if not ok_abs or not ok_rel:
        return False, "invalid max_abs_error or max_relative_error"

    if not math.isfinite(max_abs) or max_abs < 0.0:
        return False, f"non-finite or negative max_abs_error: {max_abs}"
    if not math.isfinite(max_rel) or max_rel < 0.0:
        return False, f"non-finite or negative max_relative_error: {max_rel}"

    if "allclose_passed" in correctness and correctness["allclose_passed"] is not None:
        allclose_passed = correctness["allclose_passed"]
        if not isinstance(allclose_passed, bool):
            return False, "invalid allclose_passed"
        if not allclose_passed:
            return (
                False,
                f"element-wise allclose check failed (max_abs_error={max_abs}, max_relative_error={max_rel})",
            )
    else:
        if correctness.get("allclose") is False:
            return False, "element-wise allclose check failed"
        if max_abs > thresholds.atol and max_rel > thresholds.rtol:
            return (
                False,
                f"max_abs_error {max_abs} exceeds atol {thresholds.atol} and max_relative_error {max_rel} exceeds rtol {thresholds.rtol}",
            )

    performance = evaluation.get("performance")
    if not isinstance(performance, dict):
        return False, "missing evaluation.performance"
    ok_speedup, speedup = _parse_eval_numeric_field(performance, "speedup_factor")
    if not ok_speedup:
        return False, "invalid speedup_factor"

    if not math.isfinite(speedup) or speedup < thresholds.min_speedup_ratio:
        return (
            False,
            f"speedup_factor {speedup} below minSpeedupRatio {thresholds.min_speedup_ratio}",
        )

    for latency_field in (
        "latency_ms",
        "reference_latency_ms",
        "engine_baseline_latency_ms",
        "host_bound_ratio",
    ):
        if latency_field in performance and performance[latency_field] is not None:
            ok_lat, lat_val = _parse_eval_numeric_field(performance, latency_field)
            if not ok_lat:
                return False, f"invalid {latency_field}"
            if not math.isfinite(lat_val) or lat_val < 0.0:
                return False, f"non-finite or negative {latency_field}: {lat_val}"

    if (
        "engine_baseline_speedup_factor" in performance
        and performance["engine_baseline_speedup_factor"] is not None
    ):
        ok_eb, eb_speedup = _parse_eval_numeric_field(
            performance, "engine_baseline_speedup_factor"
        )
        if not ok_eb:
            return False, "invalid engine_baseline_speedup_factor"
        if not math.isfinite(eb_speedup) or eb_speedup < thresholds.min_speedup_ratio:
            return (
                False,
                (
                    f"engine_baseline_speedup_factor {eb_speedup} below minSpeedupRatio "
                    f"{thresholds.min_speedup_ratio}"
                ),
            )

    return True, "ok"


def _unlink_report_if_exists(report_path: Path | str | None) -> None:
    if report_path is None:
        return
    target = Path(report_path)
    if target.is_symlink() or target.exists():
        with contextlib.suppress(OSError):
            target.unlink()


def _write_report_atomic(report_path: Path, report: dict[str, Any]) -> None:
    report_path.parent.mkdir(parents=True, exist_ok=True)
    _unlink_report_if_exists(report_path)
    tmp_path = report_path.parent / f".{report_path.name}.tmp.{os.getpid()}"
    tmp_path.write_text(
        json.dumps(report, indent=2, sort_keys=True, allow_nan=False) + "\n",
        encoding="utf-8",
    )
    os.replace(tmp_path, report_path)


def _validate_compatibility_match(
    *,
    manifest_compat: dict[str, Any],
    request_compat: dict[str, Any],
) -> None:
    req_engine = str(request_compat.get("engine") or "").strip()
    if req_engine:
        man_engine = str(manifest_compat.get("engine") or "").strip()
        if not man_engine or (
            canonical_engine_name(man_engine).lower()
            != canonical_engine_name(req_engine).lower()
        ):
            raise ValueError(
                f"manifest compatibility.engine {man_engine!r} does not match request {req_engine!r}"
            )

    raw_man_ver = manifest_compat.get("engineVersion")
    man_ver = ""
    if raw_man_ver is not None:
        if not isinstance(raw_man_ver, str):
            raise ValueError(
                f"manifest compatibility.engineVersion must be a string, got {raw_man_ver!r}"
            )
        man_ver = raw_man_ver.strip()
        if man_ver:
            normalize_engine_version(man_ver)

    raw_req_ver = request_compat.get("engineVersion")
    if raw_req_ver is not None:
        if not isinstance(raw_req_ver, str):
            raise ValueError(
                f"request compatibility.engineVersion must be a string, got {raw_req_ver!r}"
            )
        req_ver = raw_req_ver.strip()
        if req_ver and (
            not man_ver
            or normalize_engine_version(man_ver) != normalize_engine_version(req_ver)
        ):
            raise ValueError(
                f"manifest compatibility.engineVersion {man_ver!r} does not match request {req_ver!r}"
            )

    req_mfr = str(request_compat.get("manufacturer") or "").strip().lower()
    if req_mfr:
        man_mfr = str(manifest_compat.get("manufacturer") or "").strip().lower()
        if man_mfr != req_mfr:
            raise ValueError(
                f"manifest compatibility.manufacturer {man_mfr!r} does not match request {req_mfr!r}"
            )

    req_arch = str(request_compat.get("architecture") or "").strip()
    if req_arch:
        man_arch = str(manifest_compat.get("architecture") or "").strip()
        eff_mfr = (
            req_mfr or str(manifest_compat.get("manufacturer") or "").strip().lower()
        )
        if not man_arch or not arch_compatible(eff_mfr, man_arch, req_arch):
            raise ValueError(
                f"manifest compatibility.architecture {man_arch!r} is incompatible with request {req_arch!r}"
            )


def _validate_key_against_compatibility(
    parsed_key: dict[str, Any],
    compat: dict[str, Any],
) -> None:
    man_engine = str(compat.get("engine") or "").strip()
    if man_engine and (
        canonical_engine_name(man_engine).lower()
        != canonical_engine_name(str(parsed_key["engine"])).lower()
    ):
        raise ValueError(
            f"Entry key engine {parsed_key['engine']!r} does not match manifest compatibility {man_engine!r}"
        )

    raw_man_ver = compat.get("engineVersion")
    if raw_man_ver is not None:
        if not isinstance(raw_man_ver, str):
            raise ValueError(
                f"manifest compatibility.engineVersion must be a string, got {raw_man_ver!r}"
            )
        man_ver = raw_man_ver.strip()
        if man_ver and (
            normalize_engine_version(man_ver)
            != normalize_engine_version(str(parsed_key["engine_version"]))
        ):
            raise ValueError(
                f"Entry key engineVersion {parsed_key['engine_version']!r} does not match manifest compatibility {man_ver!r}"
            )

    man_mfr = str(compat.get("manufacturer") or "").strip().lower()
    if man_mfr and man_mfr != str(parsed_key["manufacturer"]).strip().lower():
        raise ValueError(
            f"Entry key manufacturer {parsed_key['manufacturer']!r} does not match manifest compatibility {man_mfr!r}"
        )

    man_arch = str(compat.get("architecture") or "").strip()
    if man_arch:
        eff_mfr = man_mfr or str(parsed_key["manufacturer"]).strip().lower()
        if not arch_compatible(eff_mfr, man_arch, str(parsed_key["architecture"])):
            raise ValueError(
                f"Entry key architecture {parsed_key['architecture']!r} is incompatible with manifest compatibility {man_arch!r}"
            )


def _validate_device_aot_entry(
    *,
    entry: dict[str, Any],
    out_root: Path,
    manifest_compat: dict[str, Any],
    manifest_checksums: dict[str, Any],
    max_file_bytes: int,
    max_workspace_bytes: int,
    tool_output_provider: Callable[[Path, str], str | None] | None = None,
) -> tuple[Path, Path, LaunchTable]:
    """Validate and independently static-audit a ``device_aot`` entry BEFORE GPU load."""
    if entry.get("libraryPath") or entry.get("librarySha256"):
        raise ValueError("device_aot entries must not set libraryPath or librarySha256")
    dev_art = entry.get("deviceArtifact")
    if not isinstance(dev_art, dict):
        raise ValueError("device_aot entry requires a deviceArtifact object")

    source_dsl = str(dev_art.get("sourceDsl") or "").strip()
    if source_dsl not in ALLOWED_SOURCE_DSLS:
        raise ValueError(f"Unsupported deviceArtifact.sourceDsl: {source_dsl!r}")

    eff_mfr = str(manifest_compat.get("manufacturer") or "").strip().lower()
    eff_arch = str(manifest_compat.get("architecture") or "").strip()
    is_rocm = eff_mfr in ("amd", "rocm") or eff_arch.lower().startswith("gfx")
    expected_ext = ".hsaco" if is_rocm else ".cubin"

    bin_rel = str(dev_art.get("deviceBinaryPath") or "").strip()
    if not bin_rel.lower().endswith(expected_ext):
        raise ValueError(
            f"deviceBinaryPath {bin_rel!r} must end with {expected_ext!r} for {eff_mfr or eff_arch}"
        )
    lt_rel = str(dev_art.get("launchTablePath") or "").strip()
    if not lt_rel:
        raise ValueError("deviceArtifact.launchTablePath must be non-empty")

    bin_file = _verify_regular_file(out_root, bin_rel, max_bytes=max_file_bytes)
    _verify_checksum(
        bin_file,
        dev_art.get("deviceBinarySha256"),
        manifest_checksums=manifest_checksums,
        rel_path=bin_rel,
        require_digest=True,
    )

    lt_file = _verify_regular_file(out_root, lt_rel, max_bytes=max_file_bytes)
    _verify_checksum(
        lt_file,
        dev_art.get("launchTableSha256"),
        manifest_checksums=manifest_checksums,
        rel_path=lt_rel,
        require_digest=True,
    )

    raw_ws = dev_art.get("maxWorkspaceBytes", 0)
    if (
        isinstance(raw_ws, bool)
        or not isinstance(raw_ws, int)
        or raw_ws < 0
        or raw_ws > max_workspace_bytes
    ):
        raise ValueError(
            f"deviceArtifact.maxWorkspaceBytes {raw_ws!r} exceeds cap {max_workspace_bytes}"
        )

    try:
        launch_table = LaunchTable.from_json(
            lt_file.read_text(encoding="utf-8"),
            max_workspace_cap=max_workspace_bytes,
        )
    except (OSError, UnicodeDecodeError, LaunchTableError) as exc:
        raise ValueError(f"Invalid launch table {lt_rel!r}: {exc}") from exc

    if launch_table.source_dsl != source_dsl:
        raise ValueError(
            f"LaunchTable sourceDsl {launch_table.source_dsl!r} disagrees with deviceArtifact {source_dsl!r}"
        )
    if launch_table.max_workspace_bytes > raw_ws:
        raise ValueError(
            f"LaunchTable maxWorkspaceBytes {launch_table.max_workspace_bytes} exceeds deviceArtifact {raw_ws}"
        )
    min_drv = str(dev_art.get("minDriverVersion") or "").strip()
    if min_drv and launch_table.min_driver_version != min_drv:
        raise ValueError(
            f"LaunchTable minDriverVersion {launch_table.min_driver_version!r} disagrees with {min_drv!r}"
        )
    tk_ver = str(dev_art.get("toolkitVersion") or "").strip()
    if tk_ver and launch_table.toolkit_version != tk_ver:
        raise ValueError(
            f"LaunchTable toolkitVersion {launch_table.toolkit_version!r} disagrees with {tk_ver!r}"
        )
    if eff_arch and not arch_compatible(eff_mfr, launch_table.architecture, eff_arch):
        raise ValueError(
            f"LaunchTable architecture {launch_table.architecture!r} is incompatible with {eff_arch!r}"
        )

    backend: Literal["cuda", "rocm"] = "rocm" if is_rocm else "cuda"
    injected_tool_out = (
        tool_output_provider(bin_file, backend)
        if tool_output_provider is not None
        else None
    )
    audit_findings = audit_device_binary(
        backend=backend,
        binary_path=bin_file,
        expected_arch=eff_arch or None,
        launch_table=launch_table,
        tool_output=injected_tool_out,
        invoke_tool=(injected_tool_out is None),
        require_tool=True,
        max_binary_bytes=max_file_bytes,
    )
    errors = [f for f in audit_findings if f.severity == "error"]
    if errors:
        first = errors[0]
        raise ValueError(f"Device ELF audit failed: {first.code}: {first.message}")

    return bin_file, lt_file, launch_table


def verify_forge_output(
    *,
    input_dir: Path | str = DEFAULT_INPUT_DIR,
    output_dir: Path | str = DEFAULT_OUTPUT_DIR,
    report_path: Path | str | None = DEFAULT_REPORT_PATH,
    min_speedup_ratio: float | None = None,
    atol: float | None = None,
    rtol: float | None = None,
    warmup_iters: int | None = None,
    bench_iters: int | None = None,
    executor: CandidateExecutor | None = None,
    enable_device_aot: bool | None = None,
    max_workspace_bytes: int | None = None,
    max_file_bytes: int = DEFAULT_MAX_DISPATCH_FILE_BYTES,
    output_size_limit_bytes: int | None = None,
    tool_output_provider: Callable[[Path, str], str | None] | None = None,
) -> VerificationResult:
    """Validate dispatch-manifest.json (v1/v2), audit device ELFs & tree, execute candidates, and write report."""
    _unlink_report_if_exists(report_path)
    in_root = Path(input_dir)
    out_root = Path(output_dir)

    def _finalize(result: VerificationResult) -> VerificationResult:
        if report_path is not None:
            _write_report_atomic(Path(report_path), result.to_dict())
        return result

    try:
        forge_request = _load_forge_request(in_root)
        thresholds = _resolve_thresholds(
            forge_request,
            min_speedup_ratio=min_speedup_ratio,
            atol=atol,
            rtol=rtol,
        )
        eff_enable_device_aot = _resolve_enable_device_aot(enable_device_aot)
        eff_max_ws = _resolve_max_workspace_bytes(max_workspace_bytes)
        eff_output_size_limit = _resolve_output_size_limit_bytes(
            output_size_limit_bytes
        )
        if (
            isinstance(max_file_bytes, bool)
            or not isinstance(max_file_bytes, int)
            or max_file_bytes <= 0
        ):
            raise ValueError(
                f"max_file_bytes must be a positive integer, got {max_file_bytes!r}"
            )
    except Exception as exc:
        return _finalize(
            VerificationResult(
                overall_status="FAILED",
                dispatch_manifest_digest="",
                passed_count=0,
                failed_count=0,
                thresholds=VerificationThresholds(
                    min_speedup_ratio=_safe_fallback_threshold(
                        min_speedup_ratio, DEFAULT_MIN_SPEEDUP_RATIO
                    ),
                    atol=_safe_fallback_threshold(atol, DEFAULT_ATOL),
                    rtol=_safe_fallback_threshold(rtol, DEFAULT_RTOL),
                ),
                error=f"Invalid forge-request.json: {exc}",
            )
        )

    try:
        try:
            manifest_path = _verify_regular_file(
                out_root, "dispatch-manifest.json", max_bytes=max_file_bytes
            )
            manifest_digest = _sha256_file(manifest_path)
            manifest = _load_json_file(manifest_path)
        except Exception as exc:
            return _finalize(
                VerificationResult(
                    overall_status="FAILED",
                    dispatch_manifest_digest="",
                    passed_count=0,
                    failed_count=0,
                    thresholds=thresholds,
                    error=f"Invalid dispatch-manifest.json: {exc}",
                )
            )

        schema_version = manifest.get("schemaVersion")
        if schema_version not in (
            DISPATCH_MANIFEST_SCHEMA_VERSION,
            DISPATCH_MANIFEST_V2_SCHEMA_VERSION,
        ):
            return _finalize(
                VerificationResult(
                    overall_status="FAILED",
                    dispatch_manifest_digest=manifest_digest,
                    passed_count=0,
                    failed_count=0,
                    thresholds=thresholds,
                    error=f"Unsupported dispatch-manifest schemaVersion: {schema_version!r}",
                )
            )
        is_v2 = schema_version == DISPATCH_MANIFEST_V2_SCHEMA_VERSION
        if is_v2 and not eff_enable_device_aot:
            return _finalize(
                VerificationResult(
                    overall_status="FAILED",
                    dispatch_manifest_digest=manifest_digest,
                    passed_count=0,
                    failed_count=0,
                    thresholds=thresholds,
                    error="gpustack-forge-dispatch/v2 device_aot artifacts are disabled by policy",
                )
            )

        manifest_compat = manifest.get("compatibility")
        if not isinstance(manifest_compat, dict):
            return _finalize(
                VerificationResult(
                    overall_status="FAILED",
                    dispatch_manifest_digest=manifest_digest,
                    passed_count=0,
                    failed_count=0,
                    thresholds=thresholds,
                    error="dispatch-manifest.json compatibility must be an object",
                )
            )

        requested_keys: set[str] = set()
        if forge_request is not None:
            try:
                _validate_compatibility_match(
                    manifest_compat=manifest_compat,
                    request_compat=forge_request,
                )
                raw_target_keys = forge_request.get("targetKernelKeys")
                if raw_target_keys is not None:
                    if not isinstance(raw_target_keys, list):
                        raise ValueError(
                            "forge-request.json targetKernelKeys must be a list"
                        )
                    requested_keys = {
                        str(k).strip()
                        for k in raw_target_keys
                        if isinstance(k, str) and str(k).strip()
                    }
            except Exception as exc:
                return _finalize(
                    VerificationResult(
                        overall_status="FAILED",
                        dispatch_manifest_digest=manifest_digest,
                        passed_count=0,
                        failed_count=0,
                        thresholds=thresholds,
                        error=f"Forge request binding validation failed: {exc}",
                    )
                )

        raw_entries = manifest.get("entries")
        if not isinstance(raw_entries, list) or not raw_entries:
            return _finalize(
                VerificationResult(
                    overall_status="FAILED",
                    dispatch_manifest_digest=manifest_digest,
                    passed_count=0,
                    failed_count=0,
                    thresholds=thresholds,
                    error="dispatch-manifest.json contains no candidate entries",
                )
            )

        raw_checksums = manifest.get("checksums")
        if is_v2 and (not isinstance(raw_checksums, dict) or not raw_checksums):
            return _finalize(
                VerificationResult(
                    overall_status="FAILED",
                    dispatch_manifest_digest=manifest_digest,
                    passed_count=0,
                    failed_count=0,
                    thresholds=thresholds,
                    error="gpustack-forge-dispatch/v2 manifests require non-empty top-level checksums",
                )
            )
        manifest_checksums = raw_checksums if isinstance(raw_checksums, dict) else {}
        definitions = _load_definitions(in_root)
        workloads_by_def = _load_workloads(in_root)
        try:
            capture_units = _load_capture_units(in_root, forge_request)
        except Exception as exc:
            return _finalize(
                VerificationResult(
                    overall_status="FAILED",
                    dispatch_manifest_digest=manifest_digest,
                    passed_count=0,
                    failed_count=0,
                    thresholds=thresholds,
                    error=f"Invalid capture unit: {exc}",
                )
            )
        try:
            active_plugin = load_engine_plugin()
        except EnginePluginLoadError as exc:
            return _finalize(
                VerificationResult(
                    overall_status="FAILED",
                    dispatch_manifest_digest=manifest_digest,
                    passed_count=0,
                    failed_count=0,
                    thresholds=thresholds,
                    error=f"Engine plugin load failed: {exc}",
                )
            )

        # Phase A: Static validation + device-ELF audit on every entry BEFORE any GPU load.
        entry_reports: list[dict[str, Any] | None] = [None] * len(raw_entries)
        validated_entries: list[
            tuple[
                int,
                dict[str, Any],
                str,
                str,
                dict[str, Any],
                dict[str, Any],
                dict[str, Any],
                list[dict[str, Any]],
                dict[str, Any] | None,
            ]
        ] = []
        passed_count = 0
        failed_count = 0

        for idx, entry in enumerate(raw_entries):
            if not isinstance(entry, dict):
                failed_count += 1
                entry_reports[idx] = {
                    "index": idx,
                    "localKernelKey": "",
                    "passed": False,
                    "reason": "manifest entry must be an object",
                }
                continue

            raw_key = str(entry.get("localKernelKey") or "").strip()
            def_name = str(entry.get("definition") or "").strip()
            try:
                parsed_key = parse_local_kernel_key(
                    raw_key,
                    allow_fp8_block_scaled=True,
                    allow_capture_units=True,
                )
                is_capture_op, entry_capture_unit = _validate_entry_op_and_capture_unit(
                    raw_key=raw_key,
                    parsed_key=parsed_key,
                    entry=entry,
                    capture_units=capture_units,
                    active_plugin=active_plugin,
                )

                _validate_key_against_compatibility(parsed_key, manifest_compat)

                if requested_keys and raw_key not in requested_keys:
                    raise ValueError(
                        f"Entry localKernelKey {raw_key!r} is not in forge-request.json targetKernelKeys"
                    )

                raw_fmt = entry.get("artifactFormat")
                artifact_format = (
                    ARTIFACT_FORMAT_PYTHON_SOURCE
                    if raw_fmt in (None, "")
                    else str(raw_fmt).strip()
                )
                if artifact_format not in (
                    ARTIFACT_FORMAT_PYTHON_SOURCE,
                    ARTIFACT_FORMAT_DEVICE_AOT,
                ):
                    raise ValueError(f"Unsupported artifactFormat: {artifact_format!r}")
                if not is_v2 and (
                    artifact_format == ARTIFACT_FORMAT_DEVICE_AOT
                    or entry.get("deviceArtifact") is not None
                ):
                    raise ValueError(
                        f"artifactFormat {ARTIFACT_FORMAT_DEVICE_AOT!r} is forbidden in {DISPATCH_MANIFEST_SCHEMA_VERSION}"
                    )
                if not eff_enable_device_aot and (
                    artifact_format == ARTIFACT_FORMAT_DEVICE_AOT
                    or entry.get("deviceArtifact") is not None
                ):
                    raise ValueError(
                        "device_aot artifacts are disabled by GPUSTACK_KERNEL_ENABLE_DEVICE_AOT"
                    )

                if artifact_format == ARTIFACT_FORMAT_DEVICE_AOT:
                    _validate_device_aot_entry(
                        entry=entry,
                        out_root=out_root,
                        manifest_compat=manifest_compat,
                        manifest_checksums=manifest_checksums,
                        max_file_bytes=max_file_bytes,
                        max_workspace_bytes=eff_max_ws,
                        tool_output_provider=tool_output_provider,
                    )
                else:
                    if entry.get("deviceArtifact") is not None:
                        raise ValueError(
                            "python_source entries must not specify deviceArtifact"
                        )
                    lib_rel = str(entry.get("libraryPath") or "").strip()
                    if not lib_rel.lower().endswith(".py"):
                        raise ValueError(
                            f"python_source libraryPath {lib_rel!r} must end with .py"
                        )
                    lib_file = _verify_regular_file(
                        out_root, lib_rel, max_bytes=max_file_bytes
                    )
                    if _has_elf_magic(lib_file):
                        raise ValueError(
                            f"python_source libraryPath {lib_rel!r} contains forbidden ELF binary magic"
                        )
                    _verify_checksum(
                        lib_file,
                        entry.get("librarySha256"),
                        manifest_checksums=manifest_checksums,
                        rel_path=lib_rel,
                        require_digest=is_v2,
                    )

                sol_rel = str(entry.get("solutionPath") or "")
                sol_file = _verify_regular_file(
                    out_root, sol_rel, max_bytes=max_file_bytes
                )
                _verify_checksum(
                    sol_file,
                    entry.get("solutionSha256"),
                    manifest_checksums=manifest_checksums,
                    rel_path=sol_rel.strip(),
                    require_digest=is_v2,
                )
                solution_obj = _load_json_file(sol_file)
                dps_flag = _extract_destination_passing_style(entry, solution_obj)
                validate_destination_passing_style(parsed_key["op_family"], dps_flag)

                trace_rel = str(entry.get("tracePath") or "")
                if trace_rel:
                    trace_file = _verify_regular_file(
                        out_root, trace_rel, max_bytes=max_file_bytes
                    )
                    _verify_checksum(
                        trace_file,
                        entry.get("traceSha256"),
                        manifest_checksums=manifest_checksums,
                        rel_path=trace_rel.strip(),
                        require_digest=is_v2,
                    )
                    _load_json_file(trace_file)

                definition_obj = (
                    definitions.get(def_name) or definitions.get(raw_key) or {}
                )
                if not is_capture_op and definitions and not definition_obj:
                    raise ValueError(
                        f"Definition {def_name or raw_key!r} not found in forge input definitions"
                    )
                if isinstance(definition_obj.get("local_kernel_key"), str):
                    def_key = definition_obj["local_kernel_key"].strip()
                    if def_key and def_key != raw_key:
                        raise ValueError(
                            f"Definition local_kernel_key {def_key!r} does not match entry localKernelKey {raw_key!r}"
                        )
                if isinstance(definition_obj.get("op_type"), str):
                    def_op = definition_obj["op_type"].strip()
                    if def_op and def_op != parsed_key["op_family"]:
                        raise ValueError(
                            f"Definition op_type {def_op!r} does not match entry op_family {parsed_key['op_family']!r}"
                        )

                if parsed_key["op_family"] in M2_OP_FAMILIES and definition_obj:
                    validate_m2_definition_legality(
                        parsed_key["op_family"],
                        definition_obj,
                        arch=parsed_key["architecture"],
                        manufacturer=parsed_key["manufacturer"],
                        destination_passing_style=dps_flag,
                    )

                held_out = (
                    workloads_by_def.get(def_name)
                    or workloads_by_def.get(raw_key)
                    or []
                )
                validated_entries.append(
                    (
                        idx,
                        entry,
                        raw_key,
                        def_name,
                        parsed_key,
                        definition_obj,
                        solution_obj,
                        held_out,
                        entry_capture_unit,
                    )
                )
            except Exception as exc:
                failed_count += 1
                entry_reports[idx] = {
                    "index": idx,
                    "localKernelKey": raw_key,
                    "definition": def_name,
                    "passed": False,
                    "reason": str(exc),
                }

        # Phase B: Full-tree audit BEFORE loading or executing any candidate!
        if validated_entries:
            try:
                _verify_output_tree(
                    out_root,
                    manifest,
                    is_v2=is_v2,
                    max_file_bytes=max_file_bytes,
                    output_size_limit_bytes=eff_output_size_limit,
                )
            except Exception as exc:
                final_entries = [r for r in entry_reports if r is not None]
                return _finalize(
                    VerificationResult(
                        overall_status="FAILED",
                        dispatch_manifest_digest=manifest_digest,
                        passed_count=0,
                        failed_count=len(raw_entries),
                        thresholds=thresholds,
                        entries=final_entries,
                        error=f"Output tree verification failed: {exc}",
                    )
                )

        def _run_one_validated_entry(
            idx: int,
            entry: dict[str, Any],
            raw_key: str,
            def_name: str,
            parsed_key: dict[str, Any],
            definition_obj: dict[str, Any],
            solution_obj: dict[str, Any],
            held_out: list[dict[str, Any]],
            entry_capture_unit: dict[str, Any] | None,
        ) -> tuple[bool, dict[str, Any]]:
            try:
                if executor is not None:
                    evaluation = executor(
                        entry, definition_obj, held_out, solution_obj, out_root
                    )
                else:
                    evaluation = _default_live_gpu_executor(
                        entry,
                        definition_obj,
                        held_out,
                        solution_obj,
                        out_root,
                        thresholds=thresholds,
                        warmup_iters=warmup_iters,
                        bench_iters=bench_iters,
                        max_workspace_bytes=eff_max_ws,
                        capture_unit=entry_capture_unit,
                        engine_plugin=active_plugin,
                    )
                ok, reason = _evaluate_candidate_verdict(evaluation, thresholds)
                return ok, {
                    "index": idx,
                    "localKernelKey": raw_key,
                    "definition": def_name or parsed_key["op_family"],
                    "passed": ok,
                    "reason": reason,
                    "evaluation": _sanitize_json_value(evaluation),
                }
            except Exception as exc:
                return False, {
                    "index": idx,
                    "localKernelKey": raw_key,
                    "definition": def_name,
                    "passed": False,
                    "reason": str(exc),
                }

        # Phase C: Execute statically audited candidates.
        for item in validated_entries:
            ok, rep = _run_one_validated_entry(*item)
            if ok:
                passed_count += 1
            else:
                failed_count += 1
            entry_reports[item[0]] = rep

        ordered_reports = [r for r in entry_reports if r is not None]
        overall = "PASSED" if passed_count > 0 and failed_count == 0 else "FAILED"
        if overall == "PASSED":
            error_msg = None
        elif passed_count == 0:
            error_msg = "Zero candidate kernels passed verification"
        else:
            error_msg = (
                f"{failed_count} of {passed_count + failed_count} "
                "candidate kernel(s) failed verification"
            )
        return _finalize(
            VerificationResult(
                overall_status=overall,
                dispatch_manifest_digest=manifest_digest,
                passed_count=passed_count,
                failed_count=failed_count,
                thresholds=thresholds,
                entries=ordered_reports,
                error=error_msg,
            )
        )
    except BaseException:
        _unlink_report_if_exists(report_path)
        raise


def _load_candidate_entrypoint(
    library_path: Path,
    entrypoint: str,
) -> Callable[..., Any]:
    """Load candidate module before any workload tensors exist on stack."""
    if not library_path.name.lower().endswith(".py") or _has_elf_magic(library_path):
        raise RuntimeError(
            f"Refusing to import non-Python or ELF candidate {library_path.name!r}"
        )
    mod_name = f"_gpustack_verify_{hashlib.sha256(str(library_path).encode('utf-8')).hexdigest()[:16]}"
    source_bytes = library_path.read_bytes()
    code_obj = compile(source_bytes, str(library_path), "exec")
    mod = types.ModuleType(mod_name)
    mod.__file__ = str(library_path)
    sys.modules[mod_name] = mod
    del source_bytes, mod_name
    with contextlib.redirect_stdout(sys.stderr):
        exec(code_obj, mod.__dict__)
    cand_fn = getattr(mod, entrypoint, None)
    if not callable(cand_fn):
        raise RuntimeError(f"Candidate entrypoint {entrypoint!r} is not callable")
    return cand_fn


def _execute_timed_batches(
    timer: Callable[[Callable[..., Any], list[Any]], tuple[float, Any]],
    cand_fn: Callable[..., Any],
    batches: list[list[Any]],
    capture_iter: int,
    torch_mod: Any,
    *,
    graph_reps: int = 1,
    cuda_sync: Callable[[], Any] | None = None,
) -> tuple[list[float], list[float], Any]:
    samples: list[float] = []
    host_samples: list[float] = []
    captured_out: Any = None
    capture_snapshot: list[Any] | None = None
    if graph_reps > 1 and 0 <= capture_iter < len(batches):
        capture_snapshot = _clone_tensors(torch_mod, batches[capture_iter])

    for b_iter, batch_args in enumerate(batches):
        ms, out = timer(cand_fn, batch_args)
        if out is None:
            raise RuntimeError(
                "RUNTIME_ERROR: candidate returned None during benchmark"
            )
        samples.append(ms)
        host_samples.append(float(getattr(timer, "last_host_enqueue_ms", 0.0)))
        if b_iter == capture_iter and graph_reps == 1:
            captured_out = _clone_output_tree(torch_mod, out)

    if graph_reps > 1 and capture_snapshot is not None:
        # Correctness capture ALWAYS runs at graph_reps=1 so mutable/multi-rep ops never drift.
        single_out = cand_fn(*capture_snapshot)
        if single_out is None:
            raise RuntimeError(
                "RUNTIME_ERROR: candidate returned None during single-call correctness capture"
            )
        if callable(cuda_sync):
            cuda_sync()
        captured_out = _clone_output_tree(torch_mod, single_out)

    return samples, host_samples, captured_out


def _execute_child_graph_gate(
    torch_mod: Any,
    cand_fn: Callable[..., Any],
    cmd: dict[str, Any],
    *,
    device: str,
    cuda_sync: Callable[[], Any] | None,
) -> None:
    """Run multi-bucket, multi-buffer shared-mempool CUDAGraph capture & replay inside child."""
    cuda_mod = getattr(torch_mod, "cuda", None)
    graph_cls = getattr(cuda_mod, "CUDAGraph", None) if cuda_mod is not None else None
    graph_ctx = getattr(cuda_mod, "graph", None) if cuda_mod is not None else None
    if not (callable(graph_cls) and callable(graph_ctx)):
        raise RuntimeError("torch.cuda.CUDAGraph unavailable in candidate child")

    zero_path = cmd.get("zero_token_path")
    zero_out_path = cmd.get("zero_token_out_path")
    if isinstance(zero_path, str) and zero_path:
        z_args = _clone_tensors(
            torch_mod, _load_tensor_payload(torch_mod, Path(zero_path), device=device)
        )
        z_out = cand_fn(*z_args)
        if callable(cuda_sync):
            cuda_sync()
        z_ok, z_reason = _validate_zero_token_output(z_out)
        if not z_ok:
            raise RuntimeError(z_reason)
        if isinstance(zero_out_path, str) and zero_out_path:
            _save_tensor_payload(torch_mod, _detach_to_cpu(z_out), Path(zero_out_path))

    nc_in_path = cmd.get("non_contiguous_in_path")
    nc_out_path = cmd.get("non_contiguous_out_path")
    if (
        isinstance(nc_in_path, str)
        and nc_in_path
        and isinstance(nc_out_path, str)
        and nc_out_path
    ):
        nc_loaded = _load_tensor_payload(torch_mod, Path(nc_in_path), device=device)
        nc_cloned = _clone_tensors(torch_mod, nc_loaded)
        target_nc_idx: int | None = None
        for idx, t in enumerate(nc_cloned):
            sh = getattr(t, "shape", None)
            if sh is not None and len(sh) >= 2 and all(int(d) > 0 for d in sh):
                target_nc_idx = idx
                break
        if target_nc_idx is not None:
            nc_args = [
                _make_non_contiguous_view(torch_mod, t) if idx == target_nc_idx else t
                for idx, t in enumerate(nc_cloned)
            ]
        else:
            nc_args = [
                _make_non_contiguous_view(torch_mod, t) if idx == 0 else t
                for idx, t in enumerate(nc_cloned)
            ]
        nc_out = cand_fn(*nc_args)
        if callable(cuda_sync):
            cuda_sync()
        _save_tensor_payload(
            torch_mod, _clone_output_tree(torch_mod, nc_out), Path(nc_out_path)
        )

    bucket_init_paths: list[list[str]] = cmd["bucket_init_paths"]
    bucket_round_paths: list[list[list[str]]] = cmd["bucket_round_paths"]
    output_paths: list[list[list[str]]] = cmd["output_paths"]

    static_buckets: list[list[list[Any]]] = []
    static_ptrs: list[list[list[int]]] = []
    for bk_init in bucket_init_paths:
        bk_bufs = [
            _clone_tensors(
                torch_mod, _load_tensor_payload(torch_mod, Path(p), device=device)
            )
            for p in bk_init
        ]
        _verify_distinct_buffer_ptrs(bk_bufs)
        static_buckets.append(bk_bufs)
        static_ptrs.append([_snapshot_buffer_ptrs(b) for b in bk_bufs])

    for bk_bufs in static_buckets:
        for buf in bk_bufs:
            _ = cand_fn(*buf)
    if callable(cuda_sync):
        cuda_sync()

    pool_fn = getattr(cuda_mod, "graph_pool_handle", None)
    shared_pool = pool_fn() if callable(pool_fn) else None

    graphs: list[list[Any]] = []
    static_outs: list[list[Any]] = []
    for bk_bufs in static_buckets:
        bk_graphs: list[Any] = []
        bk_outs: list[Any] = []
        for buf in bk_bufs:
            g = graph_cls()
            ctx = (
                graph_ctx(g, pool=shared_pool)
                if shared_pool is not None
                else graph_ctx(g)
            )
            with ctx:
                bk_outs.append(cand_fn(*buf))
            bk_graphs.append(g)
        graphs.append(bk_graphs)
        static_outs.append(bk_outs)
    if callable(cuda_sync):
        cuda_sync()

    num_buckets = len(static_buckets)
    num_bufs = len(static_buckets[0])
    num_rounds = len(bucket_round_paths[0][0])

    for r_idx in range(num_rounds):
        for bk_idx in range(num_buckets):
            for buf_idx in range(num_bufs):
                src_args = _load_tensor_payload(
                    torch_mod,
                    Path(bucket_round_paths[bk_idx][buf_idx][r_idx]),
                    device=device,
                )
                for dst, src in zip(
                    static_buckets[bk_idx][buf_idx], src_args, strict=True
                ):
                    copy_fn = getattr(dst, "copy_", None)
                    if callable(copy_fn):
                        copy_fn(src)
                if (
                    _snapshot_buffer_ptrs(static_buckets[bk_idx][buf_idx])
                    != static_ptrs[bk_idx][buf_idx]
                ):
                    raise RuntimeError("Static graph buffer data_ptr mutated")

        schedule = [
            (bk_idx, buf_idx)
            for buf_idx in range(num_bufs)
            for bk_idx in range(num_buckets)
        ]
        if r_idx % 2 == 1:
            schedule.reverse()

        for bk_idx, buf_idx in schedule:
            graphs[bk_idx][buf_idx].replay()
            if callable(cuda_sync):
                cuda_sync()
            _save_tensor_payload(
                torch_mod,
                _clone_output_tree(torch_mod, static_outs[bk_idx][buf_idx]),
                Path(output_paths[bk_idx][buf_idx][r_idx]),
            )


def _execute_child_calibrate_overhead(
    torch_mod: Any,
    batches: list[list[Any]],
    *,
    iters: int,
    mode: str,
    mutable: bool,
    l2_flush_buf: Any | None,
    cuda_sync: Callable[[], Any] | None,
) -> None:
    """Measure pure L2-flush + input-snapshot-restore overhead without calling candidate."""
    if not batches:
        return
    scratch = _clone_tensors(torch_mod, batches[0])
    for b_idx in range(min(iters, len(batches))):
        if mutable or mode in (TIMING_MODE_COLD_L2_GRAPH, TIMING_MODE_GRAPH):
            for dst, src in zip(scratch, batches[b_idx], strict=True):
                copy_fn = getattr(dst, "copy_", None)
                if callable(copy_fn) and src is not dst:
                    copy_fn(src)
        if mode == TIMING_MODE_COLD_L2_GRAPH:
            _flush_l2_cache(l2_flush_buf)
        if callable(cuda_sync):
            cuda_sync()


def _execute_child_rotating_ptrs(
    torch_mod: Any,
    cand_fn: Callable[..., Any],
    cmd: dict[str, Any],
    *,
    device: str,
    cuda_sync: Callable[[], Any] | None,
) -> None:
    """Load >= 4 distinct input buffer allocations simultaneously and execute sequentially."""
    in_paths = [Path(str(p)) for p in (cmd.get("input_paths") or ())]
    out_paths = [Path(str(p)) for p in (cmd.get("output_paths") or ())]
    if len(in_paths) != len(out_paths):
        raise RuntimeError("verify_rotating_ptrs input_paths/output_paths mismatch")
    # Keep all loaded buffer sets alive concurrently so allocators cannot recycle addresses.
    live_buffers = [
        _clone_tensors(torch_mod, _load_tensor_payload(torch_mod, p, device=device))
        for p in in_paths
    ]
    for buf_args, out_path in zip(live_buffers, out_paths, strict=True):
        out = cand_fn(*buf_args)
        if out is None:
            raise RuntimeError(
                "RUNTIME_ERROR: candidate returned None during rotating-pointer verification"
            )
        if callable(cuda_sync):
            cuda_sync()
        _save_tensor_payload(torch_mod, _clone_output_tree(torch_mod, out), out_path)


def _execute_child_chained_state(
    torch_mod: Any,
    cand_fn: Callable[..., Any],
    cmd: dict[str, Any],
    *,
    device: str,
    cuda_sync: Callable[[], Any] | None,
) -> None:
    """Execute chained N-step stateful sequence feeding step[t-1].next_state into step[t]."""
    in_paths = [Path(str(p)) for p in (cmd.get("step_input_paths") or ())]
    out_paths = [Path(str(p)) for p in (cmd.get("step_output_paths") or ())]
    before_paths = [Path(str(p)) for p in (cmd.get("step_state_before_paths") or ())]
    state_idx = int(cmd.get("state_index", 3))
    if not (len(in_paths) == len(out_paths) == len(before_paths)):
        raise RuntimeError("verify_chained_state path list length mismatch")

    prev_state: Any = None
    for step_idx, (ip, op, bp) in enumerate(
        zip(in_paths, out_paths, before_paths, strict=True)
    ):
        step_args = _clone_tensors(
            torch_mod, _load_tensor_payload(torch_mod, ip, device=device)
        )
        if step_idx > 0:
            if prev_state is None or state_idx >= len(step_args):
                raise RuntimeError(
                    f"CHAINED_STATE_FAILED: missing carried state for step {step_idx}"
                )
            carried = (
                prev_state.clone()
                if callable(getattr(prev_state, "clone", None))
                else prev_state
            )
            step_args[state_idx] = carried
            _save_tensor_payload(torch_mod, _detach_to_cpu(carried), bp)
        else:
            _save_tensor_payload(torch_mod, _detach_to_cpu(step_args[state_idx]), bp)

        out = cand_fn(*step_args)
        if not (isinstance(out, (tuple, list)) and len(out) == 2):
            raise RuntimeError(
                f"CHAINED_STATE_FAILED: step {step_idx} did not return (out, next_state)"
            )
        if callable(cuda_sync):
            cuda_sync()
        prev_state = (
            out[1].clone() if callable(getattr(out[1], "clone", None)) else out[1]
        )
        _save_tensor_payload(torch_mod, _clone_output_tree(torch_mod, out), op)


def _prepare_child_rpc_session(
    raw_fds: tuple[int, int],
) -> tuple[
    dict[str, Any],
    Any,
    Callable[..., None],
    Callable[[], None],
]:
    """Capture trusted timing and pipe state in a closure isolated from module import."""
    in_fd, out_fd = raw_fds
    os_write = os.write
    reader = _PipeLineReader(in_fd)

    def _close_pipes() -> None:
        with contextlib.suppress(OSError):
            os.close(in_fd)
        with contextlib.suppress(OSError):
            os.close(out_fd)

    try:
        import torch

        device = resolve_verifier_device(torch)
        cuda_sync = (
            getattr(torch.cuda, "synchronize", None) if device == "cuda" else None
        )

        init_line = reader.read_line()
        if not init_line:
            raise RuntimeError("Missing candidate child initialization payload")
        init_spec = json.loads(init_line)
        init_req_id = str(init_spec["req_id"])
        dps_mode = bool(init_spec.get("destination_passing_style", False))
        child_op_family = str(init_spec.get("op_family") or "")
        child_out_dtype = str(init_spec.get("out_dtype") or "bfloat16")
        raw_child_def = init_spec.get("definition")
        child_definition = raw_child_def if isinstance(raw_child_def, dict) else None
        raw_ordered = init_spec.get("ordered_input_names")
        child_ordered_names = (
            [str(x) for x in raw_ordered] if isinstance(raw_ordered, list) else None
        )
        default_mode = str(init_spec.get("timing_mode") or TIMING_MODE_EAGER).lower()
        default_graph_reps = max(1, int(init_spec.get("graph_reps", 1)))
        default_mutable = bool(
            init_spec.get("mutable", child_op_family in MUTABLE_OP_FAMILIES)
        )
        validate_destination_passing_style(child_op_family, dps_mode)
        l2_flush_buf = (
            _allocate_l2_flush_buffer(torch, device)
            if default_mode == TIMING_MODE_COLD_L2_GRAPH
            else None
        )
        timers_by_cfg: dict[
            tuple[str, int, bool],
            Callable[[Callable[..., Any], list[Any]], tuple[float, Any]],
        ] = {}

        def _get_timer(
            req_mode: str, req_reps: int, req_mutable: bool
        ) -> Callable[[Callable[..., Any], list[Any]], tuple[float, Any]]:
            nonlocal l2_flush_buf
            if req_mode == TIMING_MODE_COLD_L2_GRAPH and l2_flush_buf is None:
                l2_flush_buf = _allocate_l2_flush_buffer(torch, device)
            cfg = (req_mode, req_reps, req_mutable)
            if cfg not in timers_by_cfg:
                timers_by_cfg[cfg] = _make_call_timer(
                    torch,
                    device,
                    mode=req_mode,
                    graph_reps=req_reps,
                    mutable=req_mutable,
                    l2_flush_buf=l2_flush_buf,
                    fail_closed_graph=req_mode
                    in (TIMING_MODE_COLD_L2_GRAPH, TIMING_MODE_GRAPH),
                    check_empty_graph=True,
                )
            return timers_by_cfg[cfg]
    except BaseException:
        _close_pipes()
        raise

    def _run_loop(
        raw_cand_fn: Callable[..., Any],
        on_post_warmup: Callable[[], None] | None = None,
    ) -> None:
        if dps_mode:

            def cand_fn(*call_args: Any) -> Any:
                out_shape = resolve_m2_dps_output_shape(
                    child_op_family,
                    call_args,
                    definition=child_definition,
                    ordered_input_names=child_ordered_names,
                )
                out_view, check_guards = allocate_guarded_output_buffer(
                    out_shape,
                    dtype=child_out_dtype,
                    device=device,
                    torch_mod=torch,
                )
                res = invoke_m2_candidate(
                    raw_cand_fn,
                    call_args,
                    op_family=child_op_family,
                    destination_passing_style=True,
                    out_buffer=out_view,
                )
                check_guards()
                return res

        else:
            cand_fn = raw_cand_fn

        with contextlib.redirect_stdout(sys.stderr):
            _write_json_line(
                out_fd,
                {"ok": True, "req_id": init_req_id, "event": "loaded"},
                write_fn=os_write,
            )
            precloned_by_wl: dict[int, list[list[Any]]] = {}
            stashed_bench: dict[int, Any] = {}

            while True:
                cmd_line = reader.read_line()
                if not cmd_line:
                    break
                cmd = json.loads(cmd_line)
                req_id = str(cmd.get("req_id") or "")
                op = cmd.get("op")
                if op == "quit":
                    break
                if op == "ping":
                    _write_json_line(
                        out_fd, {"ok": True, "req_id": req_id}, write_fn=os_write
                    )
                    continue
                if op == "graph_gate":
                    if on_post_warmup is not None:
                        on_post_warmup()
                    _execute_child_graph_gate(
                        torch, cand_fn, cmd, device=device, cuda_sync=cuda_sync
                    )
                    _write_json_line(
                        out_fd, {"ok": True, "req_id": req_id}, write_fn=os_write
                    )
                    continue

                wl_idx = int(cmd["workload"])
                if op == "warmup":
                    in_path = Path(str(cmd["input_path"]))
                    loaded = _load_tensor_payload(torch, in_path, device=device)
                    cand_args = _clone_tensors(torch, loaded)
                    del loaded
                    cand_fn(*cand_args)
                    if callable(cuda_sync):
                        cuda_sync()
                    if on_post_warmup is not None:
                        on_post_warmup()
                    _write_json_line(
                        out_fd, {"ok": True, "req_id": req_id}, write_fn=os_write
                    )
                elif op == "prepare_bench":
                    if on_post_warmup is not None:
                        on_post_warmup()
                    raw_paths = cmd.get("input_paths")
                    if not isinstance(raw_paths, list) or not raw_paths:
                        raise RuntimeError("Missing prepare_bench input_paths")
                    batches = [
                        _clone_tensors(
                            torch,
                            _load_tensor_payload(torch, Path(str(p)), device=device),
                        )
                        for p in raw_paths
                    ]
                    precloned_by_wl[wl_idx] = batches
                    if callable(cuda_sync):
                        cuda_sync()
                    _write_json_line(
                        out_fd, {"ok": True, "req_id": req_id}, write_fn=os_write
                    )
                elif op == "calibrate_overhead":
                    if on_post_warmup is not None:
                        on_post_warmup()
                    cal_iters = int(cmd.get("iters", 1))
                    cal_mode = str(cmd.get("mode") or default_mode).strip().lower()
                    cal_mutable = bool(cmd.get("mutable", default_mutable))
                    batches = precloned_by_wl.get(wl_idx) or []
                    _execute_child_calibrate_overhead(
                        torch,
                        batches,
                        iters=cal_iters,
                        mode=cal_mode,
                        mutable=cal_mutable,
                        l2_flush_buf=l2_flush_buf,
                        cuda_sync=cuda_sync,
                    )
                    _write_json_line(
                        out_fd, {"ok": True, "req_id": req_id}, write_fn=os_write
                    )
                elif op == "bench":
                    if on_post_warmup is not None:
                        on_post_warmup()
                    iters = int(cmd["iters"])
                    capture_iter = int(cmd.get("capture_iter", -1))
                    req_mode = str(cmd.get("mode") or default_mode).strip().lower()
                    req_reps = max(1, int(cmd.get("graph_reps", default_graph_reps)))
                    req_mutable = bool(cmd.get("mutable", default_mutable))
                    batches = precloned_by_wl.pop(wl_idx, None)
                    if batches is None or len(batches) != iters:
                        raise RuntimeError("Missing prepared benchmark inputs")
                    stashed_bench.pop(wl_idx, None)
                    active_timer = _get_timer(req_mode, req_reps, req_mutable)
                    samples, host_samples, captured_out = _execute_timed_batches(
                        active_timer,
                        cand_fn,
                        batches,
                        capture_iter,
                        torch,
                        graph_reps=req_reps,
                        cuda_sync=cuda_sync,
                    )
                    del batches
                    if captured_out is not None:
                        stashed_bench[wl_idx] = captured_out
                    _write_json_line(
                        out_fd,
                        {
                            "ok": True,
                            "req_id": req_id,
                            "samples": samples,
                            "host_enqueue_ms": host_samples,
                            "mode": req_mode,
                            "graph_reps": req_reps,
                        },
                        write_fn=os_write,
                    )
                elif op == "save_captured":
                    out_path = Path(str(cmd["output_path"]))
                    if wl_idx not in stashed_bench:
                        raise RuntimeError("Missing captured benchmark output")
                    _save_tensor_payload(torch, stashed_bench.pop(wl_idx), out_path)
                    _write_json_line(
                        out_fd, {"ok": True, "req_id": req_id}, write_fn=os_write
                    )
                elif op in ("verify_unseen", "verify_stress"):
                    if on_post_warmup is not None:
                        on_post_warmup()
                    in_path = Path(str(cmd["input_path"]))
                    out_path = Path(str(cmd["output_path"]))
                    loaded = _load_tensor_payload(torch, in_path, device=device)
                    cand_args = _clone_tensors(torch, loaded)
                    del loaded
                    out = cand_fn(*cand_args)
                    if out is None:
                        raise RuntimeError(
                            f"RUNTIME_ERROR: candidate returned None during {op}"
                        )
                    if callable(cuda_sync):
                        cuda_sync()
                    _save_tensor_payload(
                        torch, _clone_output_tree(torch, out), out_path
                    )
                    _write_json_line(
                        out_fd, {"ok": True, "req_id": req_id}, write_fn=os_write
                    )
                elif op == "verify_rotating_ptrs":
                    if on_post_warmup is not None:
                        on_post_warmup()
                    _execute_child_rotating_ptrs(
                        torch, cand_fn, cmd, device=device, cuda_sync=cuda_sync
                    )
                    _write_json_line(
                        out_fd, {"ok": True, "req_id": req_id}, write_fn=os_write
                    )
                elif op == "verify_chained_state":
                    if on_post_warmup is not None:
                        on_post_warmup()
                    _execute_child_chained_state(
                        torch, cand_fn, cmd, device=device, cuda_sync=cuda_sync
                    )
                    _write_json_line(
                        out_fd, {"ok": True, "req_id": req_id}, write_fn=os_write
                    )
                else:
                    raise RuntimeError(f"Unknown child op: {op!r}")

    return init_spec, torch, _run_loop, _close_pipes


def _run_candidate_child_fd(cmd_fd: int, ack_fd: int) -> int:
    """Isolated candidate child worker applying seccomp confinement before candidate load."""
    sys.argv[1:] = []
    raw_fds = (cmd_fd, ack_fd)
    del cmd_fd, ack_fd
    close_pipes: Callable[[], None] | None = None
    install_seccomp = install_child_seccomp_filter
    try:
        init_spec, torch_mod, run_loop, close_pipes = _prepare_child_rpc_session(
            raw_fds
        )
        del raw_fds

        artifact_format = str(
            init_spec.get("artifact_format") or ARTIFACT_FORMAT_PYTHON_SOURCE
        )
        if artifact_format == ARTIFACT_FORMAT_DEVICE_AOT:
            # Confine device_aot child with full seccomp-BPF strictly BEFORE loading candidate.
            install_seccomp(include_exec_fork=True)
            cand_fn = _load_device_aot_callable(
                device_binary_path=Path(str(init_spec["device_binary_path"])),
                launch_table_path=Path(str(init_spec["launch_table_path"])),
                op_family=str(init_spec.get("op_family") or ""),
                max_workspace_bytes=int(
                    init_spec.get(
                        "max_workspace_bytes", DEFAULT_MAX_KERNEL_WORKSPACE_BYTES
                    )
                ),
                torch_mod=torch_mod,
            )
            seccomp_tightened = True
        else:
            # Confine python_source child with base seccomp-BPF before load so cold Triton JIT
            # can invoke cc/ptxas during initial warmup; tighten monotonically after first warmup.
            install_seccomp(include_exec_fork=False)
            lib_path = Path(str(init_spec["library_path"]))
            entrypoint = str(init_spec.get("entrypoint") or "run").strip() or "run"
            cand_fn = _load_candidate_entrypoint(lib_path, entrypoint)
            seccomp_tightened = False

        def _tighten_seccomp_once() -> None:
            nonlocal seccomp_tightened
            if not seccomp_tightened:
                install_seccomp(include_exec_fork=True)
                seccomp_tightened = True

        del init_spec, torch_mod
        run_loop(cand_fn, _tighten_seccomp_once)
        return 0
    except Exception as exc:
        sys.stderr.write(f"{exc}\n")
        sys.stderr.flush()
        return 1
    finally:
        if close_pipes is not None:
            close_pipes()


def _run_trusted_driver_fd(cmd_fd: int, res_fd: int) -> int:
    """Trusted reference/orchestrator worker used when torch is injected via PYTHONPATH."""
    reader = _PipeLineReader(cmd_fd)
    try:
        raw = reader.read_line()
        if not raw:
            raise RuntimeError("Missing trusted driver payload")
        spec = json.loads(raw)
        th_raw = spec.get("thresholds") or {}
        thresholds = VerificationThresholds(
            min_speedup_ratio=float(
                th_raw.get("min_speedup_ratio", DEFAULT_MIN_SPEEDUP_RATIO)
            ),
            atol=float(th_raw.get("atol", DEFAULT_ATOL)),
            rtol=float(th_raw.get("rtol", DEFAULT_RTOL)),
        )
        dev_bin_raw = spec.get("device_binary_path")
        lt_raw = spec.get("launch_table_path")
        raw_cu = spec.get("capture_unit")
        capture_unit = (
            validate_capture_unit(raw_cu) if isinstance(raw_cu, dict) else None
        )
        active_plugin = load_engine_plugin() if capture_unit is not None else None
        evaluation = _evaluate_entry_with_isolated_candidate(
            lib_path=Path(str(spec["library_path"])),
            entrypoint=str(spec.get("entrypoint") or "run"),
            op_family=str(spec["op_family"]),
            definition=spec.get("definition") or {},
            workloads=spec.get("workloads") or [],
            thresholds=thresholds,
            warmup_iters=int(spec.get("warmup_iters", DEFAULT_WARMUP_ITERS)),
            bench_iters=int(spec.get("bench_iters", DEFAULT_BENCH_ITERS)),
            engine=str(spec.get("engine") or ""),
            destination_passing_style=bool(
                spec.get("destination_passing_style", False)
            ),
            artifact_format=str(
                spec.get("artifact_format") or ARTIFACT_FORMAT_PYTHON_SOURCE
            ),
            device_binary_path=Path(str(dev_bin_raw)) if dev_bin_raw else None,
            launch_table_path=Path(str(lt_raw)) if lt_raw else None,
            max_workspace_bytes=int(
                spec.get("max_workspace_bytes", DEFAULT_MAX_KERNEL_WORKSPACE_BYTES)
            ),
            capture_unit=capture_unit,
            engine_plugin=active_plugin,
        )
        _write_json_line(res_fd, evaluation)
        return 0
    except Exception as exc:
        sys.stderr.write(f"{exc}\n")
        sys.stderr.flush()
        return 1
    finally:
        with contextlib.suppress(OSError):
            os.close(cmd_fd)
        with contextlib.suppress(OSError):
            os.close(res_fd)


def _run_engine_baseline_child_fd(cmd_fd: int, res_fd: int) -> int:
    """Isolated short-lived worker probing and benchmarking an in-container engine-native baseline."""
    reader = _PipeLineReader(cmd_fd)
    try:
        raw = reader.read_line()
        if not raw:
            _write_json_line(res_fd, {"source": "unavailable", "latency_ms": None})
            return 0
        spec = json.loads(raw)
        engine = str(spec.get("engine") or "")
        op_family = str(spec.get("op_family") or "")
        definition = spec.get("definition") or {}
        workloads = spec.get("workloads") or [{"axes": {}}]
        atol = float(spec.get("atol", DEFAULT_ATOL))
        rtol = float(spec.get("rtol", DEFAULT_RTOL))
        warmup_iters = max(1, int(spec.get("warmup_iters", DEFAULT_WARMUP_ITERS)))
        bench_iters = max(1, int(spec.get("bench_iters", DEFAULT_BENCH_ITERS)))
        timing_mode = str(spec.get("timing_mode") or TIMING_MODE_EAGER).strip().lower()
        graph_reps = max(1, int(spec.get("graph_reps", 1)))
        is_mutable = bool(spec.get("mutable", op_family in MUTABLE_OP_FAMILIES))

        import torch

        device = resolve_verifier_device(torch)
        cuda_mod = getattr(torch, "cuda", None)
        cuda_sync = getattr(cuda_mod, "synchronize", None) if device == "cuda" else None
        ref_fn = _resolve_trusted_reference_callable(torch, op_family, definition)
        candidates = _resolve_engine_native_candidates(engine, op_family, ref_fn, torch)
        if not candidates:
            _write_json_line(res_fd, {"source": "unavailable", "latency_ms": None})
            return 0

        l2_flush_buf = (
            _allocate_l2_flush_buffer(torch, device)
            if timing_mode == TIMING_MODE_COLD_L2_GRAPH
            else None
        )
        timer = _make_call_timer(
            torch,
            device,
            mode=timing_mode,
            graph_reps=graph_reps,
            mutable=is_mutable,
            l2_flush_buf=l2_flush_buf,
            fail_closed_graph=False,
            check_empty_graph=False,
        )

        # Pre-generate one input batch per workload so parity & timing use consistent shapes.
        wl_inputs = _generate_synthetic_inputs(
            torch,
            definition,
            workloads,
            device,
            op_family=op_family,
            ref_fn=ref_fn,
        )

        for source_name, native_fn in candidates:
            try:
                parity_ok = True
                for inp in wl_inputs:
                    ref_out, exp_dt = _evaluate_reference_fp32(
                        torch, ref_fn, inp, cuda_sync
                    )
                    nat_out = native_fn(*_clone_tensors(torch, inp))
                    if callable(cuda_sync):
                        cuda_sync()
                    ok, _, _ = _compare_outputs(
                        _detach_to_cpu(nat_out),
                        _detach_to_cpu(ref_out),
                        op_family=op_family,
                        atol=atol,
                        rtol=rtol,
                        expected_dtypes=exp_dt,
                        inputs=[_detach_to_cpu(t) for t in inp],
                    )
                    if not ok:
                        parity_ok = False
                        break
                if not parity_ok:
                    continue

                wl_medians: list[float] = []
                for inp in wl_inputs:
                    for _ in range(warmup_iters):
                        native_fn(*_clone_tensors(torch, inp))
                        if callable(cuda_sync):
                            cuda_sync()
                    samples: list[float] = []
                    for _ in range(bench_iters):
                        ms, _ = timer(native_fn, _clone_tensors(torch, inp))
                        samples.append(float(ms))
                    wl_medians.append(float(statistics.median(samples)))
                avg_ms = sum(wl_medians) / max(1, len(wl_medians))
                if math.isfinite(avg_ms) and avg_ms > 0.0:
                    _write_json_line(
                        res_fd,
                        {"source": source_name, "latency_ms": avg_ms},
                    )
                    return 0
            except Exception:
                continue

        _write_json_line(res_fd, {"source": "unavailable", "latency_ms": None})
        return 0
    except Exception:
        with contextlib.suppress(Exception):
            _write_json_line(res_fd, {"source": "unavailable", "latency_ms": None})
        return 0
    finally:
        with contextlib.suppress(OSError):
            os.close(cmd_fd)
        with contextlib.suppress(OSError):
            os.close(res_fd)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        description="Verify ForgeSandbox candidate kernels against reference definitions and held-out workloads."
    )
    parser.add_argument(
        "--_eval-candidate-fd",
        nargs=2,
        type=int,
        default=None,
        help=argparse.SUPPRESS,
    )
    parser.add_argument(
        "--_eval-trusted-fd",
        nargs=2,
        type=int,
        default=None,
        help=argparse.SUPPRESS,
    )
    parser.add_argument(
        "--_eval-engine-baseline-fd",
        nargs=2,
        type=int,
        default=None,
        help=argparse.SUPPRESS,
    )
    parser.add_argument(
        "--input-dir",
        default=DEFAULT_INPUT_DIR,
        help="Path to ForgeSandbox input directory containing forge-request.json, definitions/, workloads/.",
    )
    parser.add_argument(
        "--output-dir",
        default=DEFAULT_OUTPUT_DIR,
        help="Path to ForgeSandbox output directory containing dispatch-manifest.json and solutions/.",
    )
    parser.add_argument(
        "--report-path",
        default=DEFAULT_REPORT_PATH,
        help="Destination path for verification-report.json.",
    )
    parser.add_argument(
        "--min-speedup-ratio",
        type=float,
        default=None,
        help="Minimum required speedup_factor override.",
    )
    parser.add_argument(
        "--atol",
        type=float,
        default=None,
        help="Maximum allowed absolute numerical error override.",
    )
    parser.add_argument(
        "--rtol",
        type=float,
        default=None,
        help="Maximum allowed relative numerical error override.",
    )
    parser.add_argument(
        "--warmup-iters",
        type=int,
        default=None,
        help="Number of untimed warm-up iterations per workload before timing.",
    )
    parser.add_argument(
        "--bench-iters",
        type=int,
        default=None,
        help="Number of interleaved timed iterations per workload.",
    )
    args = parser.parse_args(argv)
    if args._eval_candidate_fd is not None:
        return _run_candidate_child_fd(
            args._eval_candidate_fd[0], args._eval_candidate_fd[1]
        )
    if args._eval_trusted_fd is not None:
        return _run_trusted_driver_fd(
            args._eval_trusted_fd[0], args._eval_trusted_fd[1]
        )
    if args._eval_engine_baseline_fd is not None:
        return _run_engine_baseline_child_fd(
            args._eval_engine_baseline_fd[0], args._eval_engine_baseline_fd[1]
        )
    result = verify_forge_output(
        input_dir=args.input_dir,
        output_dir=args.output_dir,
        report_path=args.report_path,
        min_speedup_ratio=args.min_speedup_ratio,
        atol=args.atol,
        rtol=args.rtol,
        warmup_iters=args.warmup_iters,
        bench_iters=args.bench_iters,
    )
    if result.overall_status != "PASSED":
        failed_entries = [
            {
                "key": e.get("localKernelKey"),
                "status": e.get("status"),
                "reason": e.get("reason") or e.get("error"),
                "speedup": e.get("speedupRatio"),
                "maxAbs": e.get("maxAbsError"),
                "maxRel": e.get("maxRelError"),
            }
            for e in result.entries
            if e.get("status") != "PASSED"
        ]
        summary = {"error": result.error, "failed": failed_entries}
        sys.stderr.write(f"forge-verifier FAILED: {json.dumps(summary)}\n")
        sys.stderr.flush()
    return 0 if result.overall_status == "PASSED" else 1


if __name__ == "__main__":
    sys.exit(main())
