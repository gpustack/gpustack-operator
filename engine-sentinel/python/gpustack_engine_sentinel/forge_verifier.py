"""Independent operator verifier for ForgeSandbox kernel outputs.

Runs as `python -m gpustack_engine_sentinel.forge_verifier` with pure-stdlib
imports at module load time; torch/triton/flashinfer are imported lazily only
inside the default live-GPU executor.
"""

from __future__ import annotations

import argparse
import contextlib
import copy
import ctypes
import dataclasses
import errno
import gc
import hashlib
import importlib.util
import inspect
import json
import logging
import math
import os
import platform
import random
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
from typing import Any, ClassVar, Literal

from gpustack_engine_sentinel.device_launcher import (
    ALLOWED_SOURCE_DSLS,
    DriverBackend,
    LaunchBucket,
    LaunchTable,
    LaunchTableError,
    get_max_kernel_workspace_bytes,
    is_strictly_contiguous,
)
from gpustack_engine_sentinel.dtype_quant_registry import (
    TIER_QUANT_4BIT_NVFP4,
    TIER_QUANT_4BIT_WEIGHT_ONLY,
    TIER_QUANT_8BIT,
    QuantPrecisionTier,
    dtype_storage_bytes,
    get_dtype_profile,
    is_cdna3_fnuz_arch,
    is_fp8_family_dtype,
    is_low_bit_float_dtype,
    resolve_precision_tier,
    resolve_tensor_role_and_quant_spec,
    validate_dtype_arch_legality,
)
from gpustack_engine_sentinel.kernel_loader import (
    DeviceAotKernelOverride,
    _extract_aligned_output_shape_specs,
    arch_compatible,
    is_device_aot_enabled,
    is_ep_masked_moe_grouped_gemm,
)
from gpustack_engine_sentinel.launch_contract import (
    DeviceAotLaunchContract,
    LaunchContractError,
    resolve_plugin_launch_contract,
    validate_device_aot_launch_contract,
)
from gpustack_engine_sentinel.plugin_host import (
    LoadedEnginePlugin,
    load_engine_plugin,
)
from gpustack_engine_sentinel.probe import (
    CAPTURE_UNIT_OP_FAMILIES,
    canonical_engine_name,
    is_excluded_operator,
    normalize_arch,
    normalize_engine_version,
    parse_local_kernel_key,
    validate_capture_unit,
)
from gpustack_engine_sentinel.protocol import (
    AMORTIZED_HOT_GRAPH_REPS,
    ANCHOR_BANDWIDTH_BYTES,
    ANCHOR_BANDWIDTH_SHAPE,
    ANCHOR_LAUNCH_BYTES,
    ANCHOR_LAUNCH_SHAPE,
    ARTIFACT_FORMAT_DEVICE_AOT,
    ARTIFACT_FORMAT_PYTHON_SOURCE,
    BASELINE_SOURCE_ENGINE_NATIVE,
    BASELINE_SOURCE_PLUGIN_STOCK_REPLAY,
    BASELINE_SOURCE_PYTORCH_FALLBACK,
    DEFAULT_MAX_DISPATCH_FILE_BYTES,
    DEFAULT_MAX_KERNEL_WORKSPACE_BYTES,
    DISPATCH_MANIFEST_SCHEMA_VERSION,
    DISPATCH_MANIFEST_V2_SCHEMA_VERSION,
    ENV_FORGE_REQUIRE_ENGINE_NATIVE_BASELINE,
    FORGE_PREFLIGHT_SCHEMA_VERSION,
    LLC_FLUSH_MAX_BYTES,
    LLC_FLUSH_MIN_BYTES,
    MAX_KERNELS_PER_GENERATION_LIMIT,
    MEASUREMENT_CONTRACT_V1_SHA256,
    MEASUREMENT_CONTRACT_VERSION,
    EnginePluginLoadError,
    compute_contract_aggregate_speedup,
    compute_contract_l2_flush_bytes,
    is_hot_l2_eligible,
    resolve_llc_capacity_bytes,
)
from gpustack_engine_sentinel.tensor_compare import (
    CORE_STRESS_PROFILE_NAMES,
    DEFAULT_MAX_REL_L2,
    DEFAULT_SCALE_ATOL_BY_RMS,
    FLOAT_DTYPE_NAMES,
    STRESS_PROFILE_NAMES,
    dtype_min_subnormal_ulp,
    is_discrete_or_packed_dtype,
    is_low_bit_quant_float_dtype,
    resolve_verifier_device,
    scaled_l2_distance_floats,
    scaled_l2_norm_floats,
    validate_single_tensor_meta,
)
from gpustack_engine_sentinel.tensor_compare import (
    INTEGER_DTYPE_NAMES as _FAMILY_INT_DTYPES,
)
from gpustack_engine_sentinel.tensor_compare import (
    LOWP_FLOAT_DTYPE_NAMES as _FAMILY_LOWP_DTYPES,
)
from gpustack_engine_sentinel.tensor_compare import (
    canonical_dtype_name as _family_canonical_dtype_name,
)
from gpustack_engine_sentinel.tensor_compare import (
    compare_outputs as _tensor_compare_outputs,
)
from gpustack_engine_sentinel.tensor_compare import (
    compare_outputs_dual_reference as _tensor_compare_outputs_dual_reference,
)

LOGGER = logging.getLogger(__name__)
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
ENV_VERIFY_RECIPE_THRESHOLD_BYTES = "GPUSTACK_FORGE_VERIFY_RECIPE_THRESHOLD_BYTES"
ENV_FORGE_OUTPUT_SIZE_LIMIT_BYTES = "GPUSTACK_FORGE_OUTPUT_SIZE_LIMIT_BYTES"
DEFAULT_OUTPUT_SIZE_LIMIT_BYTES = 2 * 1024 * 1024 * 1024
DEFAULT_SEEDED_RECIPE_THRESHOLD_BYTES = 16 * 1024 * 1024
LARGE_BENCH_BUFFER_THRESHOLD_BYTES = 64 * 1024 * 1024
_SEEDED_RECIPE_KEY = "__gpustack_seeded_recipe__"
_SEEDED_RECIPE_MAGIC_PREFIX = b'{"__gpustack_seeded_recipe__":'
_MAX_SEEDED_RECIPE_JSON_BYTES = 1024 * 1024
MAX_OUTPUT_TREE_DEPTH = 16
_MAX_SAFE_JSON_TENSOR_BYTES = 256 * 1024 * 1024
_SHA256_RE = re.compile(r"^sha256:[a-f0-9]{64}$")
_IR_HASH16_RE = re.compile(r"^[a-f0-9]{16}$")

TIMING_MODE_COLD_L2_GRAPH = "cold_l2_graph"
TIMING_MODE_HOT_L2_GRAPH = "hot_l2_graph"
TIMING_MODE_GRAPH = "graph"
TIMING_MODE_EAGER = "eager"
ALLOWED_TIMING_MODES: frozenset[str] = frozenset(
    {
        TIMING_MODE_COLD_L2_GRAPH,
        TIMING_MODE_HOT_L2_GRAPH,
        TIMING_MODE_GRAPH,
        TIMING_MODE_EAGER,
    }
)
DEFAULT_GRAPH_REPS = 50
DEFAULT_GPU_CLOCK_WAKEUP_MS = 150.0
DEFAULT_GPU_CLOCK_WAKEUP_DIM = 2048
DEFAULT_GPU_CLOCK_WAKEUP_MIN_LAUNCHES = 24
DEFAULT_GPU_CLOCK_WAKEUP_MAX_ITERS = 5000
MAX_DIAGNOSTIC_BUCKETS = 8
MUTABLE_OP_FAMILIES: frozenset[str] = frozenset(
    {"fused_add_rmsnorm", "rope_kv_append", "linear_attention_recurrent"}
)
DEFAULT_L2_FLUSH_MIN_BYTES = LLC_FLUSH_MIN_BYTES
DEFAULT_L2_FLUSH_MAX_BYTES = LLC_FLUSH_MAX_BYTES
HOT_L2_STREAM_LEAD_BYTES = 2 * 1024 * 1024
DEFAULT_PREFLIGHT_MAX_LATENCY_DRIFT_RATIO = 0.05
ROCM_PER_ITER_SYNC_ALLOWANCE_MS = 0.5
DEFAULT_GUARD_CANARY_ROWS = 64
MAX_GUARD_CANARY_BYTES = 16 * 1024 * 1024
GUARD_INT_POISON_SENTINEL = -13
GUARD_UINT_POISON_SENTINEL = 0xA5
EMPTY_GRAPH_MIN_PLAUSIBLE_RATIO = 0.05
EMPTY_GRAPH_MIN_EAGER_PROBE_MS = 0.005
EMPTY_GRAPH_TRUE_EMPTY_FLOOR_US = 0.25
EMPTY_GRAPH_HOST_BOUND_REAL_KERNEL_MIN_US = 1.0
EMPTY_GRAPH_HOST_BOUND_RATIO_THRESHOLD = 0.8
ROTATING_POINTER_BUFFER_COUNT = 4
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
    "gfx1030": 0x36,
    "gfx1031": 0x37,
    "gfx1032": 0x38,
    "gfx90a": 0x3F,
    "gfx940": 0x40,
    "gfx1100": 0x41,
    "gfx1150": 0x43,
    "gfx1103": 0x44,
    "gfx1101": 0x46,
    "gfx1102": 0x47,
    "gfx1200": 0x48,
    "gfx1151": 0x4A,
    "gfx941": 0x4B,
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
    "sm_120": {"max_registers": 255, "max_smem_bytes": 102_400},
    "sm_120a": {"max_registers": 255, "max_smem_bytes": 102_400},
}

_ROCM_GFX_ARCH_RE = re.compile(r"^gfx[0-9a-f]{3,4}[a-z0-9]*$")

_ROCM_CDNA3_ILLEGAL_FP8_TOKENS: tuple[str, ...] = (
    "e4m3fn",
    "fp8_ocp",
    "ocp_fp8",
    "f8f6f4",
)
_ROCM_NON_CDNA3_ILLEGAL_FP8_TOKENS: tuple[str, ...] = (
    "float8_e4m3fnuz",
    "e4m3fnuz",
    "bf8_fnuz",
    "fp8_fnuz",
)

_CDNA3_LIMITS: dict[str, Any] = {
    "max_vgpr": 256,
    "max_sgpr": 106,
    "max_lds_bytes": 65_536,
    "illegal_fp8_tokens": _ROCM_CDNA3_ILLEGAL_FP8_TOKENS,
}
_RDNA2_LIMITS: dict[str, Any] = {
    "max_vgpr": 256,
    "max_sgpr": 106,
    "max_lds_bytes": 65_536,
    "illegal_fp8_tokens": _ROCM_NON_CDNA3_ILLEGAL_FP8_TOKENS,
}
_RDNA3_LIMITS: dict[str, Any] = {
    "max_vgpr": 256,
    "max_sgpr": 106,
    "max_lds_bytes": 65_536,
    "illegal_fp8_tokens": _ROCM_NON_CDNA3_ILLEGAL_FP8_TOKENS,
}
_RDNA4_LIMITS: dict[str, Any] = {
    "max_vgpr": 256,
    "max_sgpr": 106,
    "max_lds_bytes": 65_536,
    "illegal_fp8_tokens": _ROCM_NON_CDNA3_ILLEGAL_FP8_TOKENS,
}
ROCM_ARCH_LIMITS: dict[str, dict[str, Any]] = {
    "gfx90a": {
        "max_vgpr": 256,
        "max_sgpr": 106,
        "max_lds_bytes": 65_536,
        "illegal_fp8_tokens": _ROCM_NON_CDNA3_ILLEGAL_FP8_TOKENS,
    },
    "gfx940": dict(_CDNA3_LIMITS),
    "gfx941": dict(_CDNA3_LIMITS),
    "gfx942": dict(_CDNA3_LIMITS),
    "gfx950": {
        "max_vgpr": 256,
        "max_sgpr": 106,
        "max_lds_bytes": 163_840,
        "illegal_fp8_tokens": _ROCM_NON_CDNA3_ILLEGAL_FP8_TOKENS,
    },
    "gfx1030": dict(_RDNA2_LIMITS),
    "gfx1031": dict(_RDNA2_LIMITS),
    "gfx1032": dict(_RDNA2_LIMITS),
    "gfx1100": dict(_RDNA3_LIMITS),
    "gfx1101": dict(_RDNA3_LIMITS),
    "gfx1102": dict(_RDNA3_LIMITS),
    "gfx1103": dict(_RDNA3_LIMITS),
    "gfx1150": dict(_RDNA3_LIMITS),
    "gfx1151": dict(_RDNA3_LIMITS),
    "gfx1200": dict(_RDNA4_LIMITS),
    "gfx1201": dict(_RDNA4_LIMITS),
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
        "CUDA_MODULE_LOADING",
        "HIP_VISIBLE_DEVICES",
        "ROCR_VISIBLE_DEVICES",
        "HSA_OVERRIDE_GFX_VERSION",
        "HSA_ENABLE_SDMA",
        "ROCM_PATH",
        "ROCM_HOME",
        "HIP_PATH",
        "HIP_CLANG_PATH",
        "HIP_DEVICE_LIB_PATH",
        "HSA_TOOLS_DISABLE_REGISTER",
        "ROCPROFILER_REGISTER_ENABLED",
        "ROCPROFILER_SET_ROCPROFILER_REGISTER_LIBRARY",
        "LANG",
        "LC_ALL",
        "PYTHONNOUSERSITE",
        "PYTHONUNBUFFERED",
        "XDG_CACHE_HOME",
    }
)
_CHILD_ENV_PASSTHROUGH_KEYS: frozenset[str] = CHILD_ENV_ALLOWLIST_EXACT

# Keep in sync with rocmBenchmarkNoInterceptEnvVars in pkg/modelforger/sandbox.go.
_ROCM_NO_INTERCEPT_DEFAULTS: tuple[tuple[str, str], ...] = (
    ("HSA_TOOLS_DISABLE_REGISTER", "1"),
    ("ROCPROFILER_REGISTER_ENABLED", "0"),
    ("ROCPROFILER_SET_ROCPROFILER_REGISTER_LIBRARY", "0"),
)
_ROCM_INTERCEPT_TOOL_ENV_KEYS: tuple[str, ...] = (
    "HSA_TOOLS_LIB",
    "ROCP_TOOL_LIBRARIES",
    "ROCPROFILER_REGISTER_LIBRARY",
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
    scale_atol_by_rms: bool = DEFAULT_SCALE_ATOL_BY_RMS
    max_rel_l2: float | None = DEFAULT_MAX_REL_L2


@dataclass
class VerificationResult:
    overall_status: str
    dispatch_manifest_digest: str
    passed_count: int
    failed_count: int
    thresholds: VerificationThresholds
    entries: list[dict[str, Any]] = field(default_factory=list)
    error: str | None = None
    partial_pass: bool = False
    dropped_count: int = 0
    source_dispatch_manifest_digest: str | None = None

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
        if self.partial_pass:
            out["partialPass"] = True
            out["droppedCount"] = self.dropped_count
            if self.source_dispatch_manifest_digest:
                out["sourceDispatchManifestDigest"] = (
                    self.source_dispatch_manifest_digest
                )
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
        except FileNotFoundError as exc:
            raise ValueError(f"Missing required path {rel_path!r}: {exc}") from exc
        except OSError as exc:
            raise ValueError(f"Unreadable required path {rel_path!r}: {exc}") from exc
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
    allowed_unlisted_files: frozenset[str] = frozenset(),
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
                    if rel == "usage-summary.json" or rel in allowed_unlisted_files:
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


def _rocm_illegal_fp8_tokens(arch: str) -> tuple[str, ...]:
    """Return FP8 ISA tokens forbidden on a ROCm target.

    CDNA3 (gfx94x) rejects OCP FP8 ISA tokens; all other valid gfx* targets
    reject CDNA3-only FNUZ tokens while allowing OCP FP8 symbol names in
    software-dequantized kernels.
    """
    norm = normalize_arch("amd", arch)
    if is_cdna3_fnuz_arch(norm):
        return _ROCM_CDNA3_ILLEGAL_FP8_TOKENS
    if _ROCM_GFX_ARCH_RE.fullmatch(norm):
        return _ROCM_NON_CDNA3_ILLEGAL_FP8_TOKENS
    return ()


def _check_launch_table_dtype_legality(
    backend: Literal["cuda", "rocm"],
    arch: str | None,
    launch_table: LaunchTable,
    location: str,
) -> list[DeviceAuditFinding]:
    """Validate launch-table input/output/predicate dtypes against declarative DtypeProfile arch rules."""
    findings: list[DeviceAuditFinding] = []
    manu = "nvidia" if backend == "cuda" else "amd"
    raw_arch = arch or launch_table.architecture
    norm_arch = normalize_arch(manu, raw_arch) if raw_arch else ""
    if not norm_arch:
        if backend == "cuda":
            norm_arch = "sm_80"
        else:
            return findings
    if backend == "rocm" and not _ROCM_GFX_ARCH_RE.fullmatch(norm_arch):
        return findings

    dtypes: list[tuple[str, str]] = [
        (f"input:{t.name}", t.dtype) for t in launch_table.abi_binding.inputs
    ] + [(f"output:{t.name}", t.dtype) for t in launch_table.abi_binding.outputs]
    for pred in launch_table.specialization_predicates:
        if pred.kind == "dtype_exact" and isinstance(pred.value, str):
            dtypes.append((f"predicate:{pred.target}", pred.value))

    for label, dtype in dtypes:
        if get_dtype_profile(dtype) is None:
            continue
        try:
            validate_dtype_arch_legality(
                dtype,
                norm_arch,
                manufacturer=manu,
                allow_software_dequant=True,
            )
        except ValueError as exc:
            code = (
                "VERIFIER_FP8_FORMAT_ARCH_MISMATCH"
                if is_fp8_family_dtype(dtype)
                else "VERIFIER_DTYPE_ARCH_MISMATCH"
            )
            findings.append(
                DeviceAuditFinding(
                    severity="error",
                    code=code,
                    message=(
                        f"Illegal dtype {dtype!r} on {backend} target {norm_arch!r} "
                        f"(declared in launch-table {label}): {exc}"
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

    limits = CUDA_ARCH_LIMITS.get(normalize_arch("nvidia", target_arch))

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
            normalize_arch("nvidia", cubin_meta.sm_arch)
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
            _check_launch_table_dtype_legality("cuda", target_arch, launch_table, loc)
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
        norm_target = normalize_arch("amd", target_arch)
        expected_mach = ROCM_EF_AMDGPU_MACH.get(norm_target)
        if expected_mach is None:
            if not _ROCM_GFX_ARCH_RE.fullmatch(norm_target):
                findings.append(
                    DeviceAuditFinding(
                        severity="error",
                        code="VERIFIER_UNSUPPORTED_ARCH",
                        message=f"Invalid ROCm target architecture {target_arch!r}",
                        location=loc,
                    )
                )
            elif actual_arch is not None and actual_arch != norm_target:
                findings.append(
                    DeviceAuditFinding(
                        severity="error",
                        code="VERIFIER_ARCH_MISMATCH",
                        message=(
                            f"ROCm .hsaco EF_AMDGPU_MACH={actual_arch} (0x{actual_mach:02x}) "
                            f"does not match requested target {norm_target}"
                        ),
                        location=loc,
                    )
                )
            else:
                findings.append(
                    DeviceAuditFinding(
                        severity="info",
                        code="VERIFIER_UNMAPPED_ROCM_ARCH",
                        message=(
                            f"ROCm target architecture {norm_target!r} is not in built-in "
                            f"EF_AMDGPU_MACH table; skipped exact mach check "
                            f"(observed e_flags mach=0x{actual_mach:02x})"
                        ),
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

    norm_arch = normalize_arch("amd", target_arch or actual_arch or "")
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
            if notes_arch_m and notes_arch_m.group(1).lower() != norm_arch:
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

    if isa_text:
        for bad_tok in _rocm_illegal_fp8_tokens(norm_arch):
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
            _check_launch_table_dtype_legality("rocm", norm_arch, launch_table, loc)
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
        declared_scalar_names: set[str] = set()
        raw_scalars = capture_unit.get("scalars")
        if isinstance(raw_scalars, list):
            for s_entry in raw_scalars:
                if isinstance(s_entry, dict) and isinstance(s_entry.get("name"), str):
                    declared_scalar_names.add(s_entry["name"])
        elif isinstance(raw_scalars, dict):
            declared_scalar_names.update(str(k) for k in raw_scalars)
        raw_attrs = capture_unit.get("attrs")
        if isinstance(raw_attrs, dict):
            declared_scalar_names.update(str(k) for k in raw_attrs)

        tensor_kw_args = {
            k: v
            for k, v in kw_args.items()
            if k in name_to_idx or k not in declared_scalar_names
        }
        if not tensor_kw_args:
            return pos_args
        unknown = sorted(k for k in tensor_kw_args if k not in name_to_idx)
        if unknown:
            raise ValueError(
                f"plugin.generate_inputs returned undeclared keyword argument(s): {', '.join(unknown)}"
            )
        slots: dict[int, Any] = dict(enumerate(pos_args))
        for name, val in tensor_kw_args.items():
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
_UPCASTABLE_HALF_FLOAT_DTYPE_NAMES: frozenset[str] = _FAMILY_LOWP_DTYPES | frozenset(
    {"half"}
)


def _canonical_dtype_name(raw_dtype: Any) -> str:
    return _family_canonical_dtype_name(raw_dtype)


def _flatten_runtime_tensors(obj: Any) -> list[Any]:
    if obj is None:
        return []
    if isinstance(obj, (tuple, list)):
        out: list[Any] = []
        for item in obj:
            out.extend(_flatten_runtime_tensors(item))
        return out
    if isinstance(obj, Mapping):
        if "dtype" in obj and ("name" in obj or "role" in obj or "shape" in obj):
            return [obj]
        out = []
        for val in obj.values():
            out.extend(_flatten_runtime_tensors(val))
        return out
    return [obj]


def _extract_lt_input_specs(launch_table: Any) -> Sequence[Any]:
    if launch_table is None:
        return ()
    abi = (
        launch_table.get("abiBinding")
        if isinstance(launch_table, Mapping)
        else getattr(launch_table, "abi_binding", None)
    )
    if abi is None:
        return ()
    raw_in = (
        abi.get("inputs") if isinstance(abi, Mapping) else getattr(abi, "inputs", None)
    )
    if isinstance(raw_in, Sequence) and not isinstance(raw_in, (str, bytes)):
        return raw_in
    return ()


def _pair_inputs_with_names(
    flat_inputs: Sequence[Any],
    *,
    capture_unit: Mapping[str, Any] | Any | None,
    launch_table: Any | None,
) -> list[Any]:
    if not flat_inputs:
        return []
    if isinstance(flat_inputs[0], Mapping):
        return list(flat_inputs)
    cu_inputs = (
        capture_unit.get("inputs")
        if isinstance(capture_unit, Mapping)
        else getattr(capture_unit, "inputs", None)
    )
    if (
        not isinstance(cu_inputs, Sequence) or not cu_inputs
    ) and launch_table is not None:
        lt_inputs = _extract_lt_input_specs(launch_table)
        if len(lt_inputs) == len(flat_inputs):
            paired: list[dict[str, Any]] = []
            for tensor, binding in zip(flat_inputs, lt_inputs, strict=True):
                b_name = (
                    binding.get("name")
                    if isinstance(binding, Mapping)
                    else getattr(binding, "name", None)
                )
                t_dt = getattr(tensor, "dtype", None)
                b_dt = (
                    binding.get("dtype")
                    if isinstance(binding, Mapping)
                    else getattr(binding, "dtype", None)
                )
                paired.append(
                    {
                        "name": str(b_name or ""),
                        "dtype": _canonical_dtype_name(t_dt)
                        or _canonical_dtype_name(b_dt),
                    }
                )
            return paired
    return list(flat_inputs)


def resolve_verifier_precision_tier(
    inputs: Any = (),
    *,
    capture_unit: Mapping[str, Any] | Any | None = None,
    launch_table: Any | None = None,
    output_dtype: str | None = None,
    is_output_quant_leaf: bool = False,
) -> QuantPrecisionTier:
    """Resolve the declarative ``QuantPrecisionTier`` for verifier parity checks."""
    flat = _flatten_runtime_tensors(inputs)
    eff_inputs = _pair_inputs_with_names(
        flat, capture_unit=capture_unit, launch_table=launch_table
    )
    tier = resolve_precision_tier(
        inputs=eff_inputs,
        capture_unit=capture_unit,
        launch_table=launch_table,
        output_dtype=output_dtype,
        is_output_quant_leaf=is_output_quant_leaf,
    )
    if tier.tier_id in ("exact_fp32", "standard_half") and capture_unit is None:
        raw_dts = [
            _canonical_dtype_name(
                item.get("dtype")
                if isinstance(item, Mapping)
                else getattr(item, "dtype", None)
            )
            for item in flat
        ]
        fp4_count = sum(1 for dt in raw_dts if dt == "float4_e2m1fn_x2")
        if fp4_count >= 2:
            return TIER_QUANT_4BIT_NVFP4
        if fp4_count == 1:
            return TIER_QUANT_4BIT_WEIGHT_ONLY
        if any(dt.startswith(("qint", "quint")) for dt in raw_dts):
            return TIER_QUANT_8BIT
    return tier


def _should_skip_fp32_ref_upcast(
    inputs: Any,
    *,
    capture_unit: Mapping[str, Any] | Any | None = None,
    launch_table: Any | None = None,
) -> bool:
    """Return True when inputs belong to a quantized op contract that forbids FP32 upcast."""
    tier = resolve_verifier_precision_tier(
        inputs, capture_unit=capture_unit, launch_table=launch_table
    )
    if tier.tier_id not in ("exact_fp32", "standard_half"):
        return True
    for item in _flatten_runtime_tensors(inputs):
        raw_dt = (
            item.get("dtype")
            if isinstance(item, Mapping)
            else getattr(item, "dtype", None)
        )
        canon = _canonical_dtype_name(raw_dt)
        if is_low_bit_float_dtype(canon) or canon.startswith(("qint", "quint")):
            return True
    return False


def _estimate_num_quant_blocks(
    inputs: Any,
    cand_out: Any,
    *,
    capture_unit: Mapping[str, Any] | Any | None = None,
    launch_table: Any | None = None,
) -> int:
    """Estimate independent quant blocks ``max(1, M * N_out * ceil(K / G))`` for dual-ref bounds."""
    flat = _flatten_runtime_tensors(inputs)
    eff_inputs = _pair_inputs_with_names(
        flat, capture_unit=capture_unit, launch_table=launch_table
    )
    roles, qspec = resolve_tensor_role_and_quant_spec(
        eff_inputs, capture_unit=capture_unit, launch_table=launch_table
    )
    group_k = (
        qspec.group_size[1]
        if qspec is not None
        and qspec.group_size is not None
        and qspec.group_size[1] > 0
        else 16
    )
    k_local: int | None = None
    if isinstance(capture_unit, Mapping):
        dspec = capture_unit.get("denseLinearSpec") or capture_unit.get(
            "dense_linear_spec"
        )
        if isinstance(dspec, Mapping):
            raw_k = dspec.get("kLocal") or dspec.get("k_local")
            if isinstance(raw_k, int) and raw_k > 0:
                k_local = raw_k
        if k_local is None:
            c_axes = capture_unit.get("constAxes") or capture_unit.get("const_axes")
            if isinstance(c_axes, Mapping):
                raw_k = c_axes.get("k_local") or c_axes.get("k")
                if isinstance(raw_k, int) and raw_k > 0:
                    k_local = raw_k
    if k_local is None and flat:
        packing = qspec.packing_factor if qspec is not None else 1
        for idx, item in enumerate(flat):
            nm = (
                str(eff_inputs[idx].get("name") or f"input:{idx}")
                if idx < len(eff_inputs) and isinstance(eff_inputs[idx], Mapping)
                else f"input:{idx}"
            )
            if roles.get(nm) in ("activation", "weight"):
                shp = getattr(item, "shape", None)
                if shp and len(shp) >= 1 and int(shp[-1]) > 0:
                    k_local = int(shp[-1]) * max(1, packing)
                    break

    out_leaf = (
        cand_out[0] if isinstance(cand_out, (tuple, list)) and cand_out else cand_out
    )
    out_numel = 1
    if callable(getattr(out_leaf, "numel", None)):
        out_numel = max(1, int(out_leaf.numel()))
    k_blocks = max(1, (k_local + group_k - 1) // group_k) if k_local else 1
    return max(1, out_numel * k_blocks)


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
        if dt in _UPCASTABLE_HALF_FLOAT_DTYPE_NAMES:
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


@dataclass(frozen=True)
class SeededInputRecipe:
    """Compact deterministic recipe materialized directly on GPU in parent and child."""

    capture_unit: dict[str, Any]
    bucket_axes: dict[str, Any]
    stress_profile: str
    seed: int
    estimated_bytes: int


def _dtype_itemsize_bytes(dtype_name: str) -> int:
    prof = get_dtype_profile(dtype_name)
    if prof is not None:
        return prof.storage_bytes
    return dtype_storage_bytes(dtype_name, default=4)


def _resolve_seeded_recipe_threshold_bytes() -> int:
    raw = os.environ.get(ENV_VERIFY_RECIPE_THRESHOLD_BYTES, "").strip()
    if raw:
        try:
            return max(0, int(raw))
        except ValueError:
            pass
    return DEFAULT_SEEDED_RECIPE_THRESHOLD_BYTES


def _estimate_capture_unit_input_bytes(
    capture_unit: Mapping[str, Any],
    bucket_axes: Mapping[str, Any],
) -> int:
    """Estimate total input tensor footprint in bytes from CaptureUnit input specs."""
    raw_inputs = capture_unit.get("inputs")
    if isinstance(raw_inputs, Mapping):
        spec_iter: list[Any] = list(raw_inputs.values())
    elif isinstance(raw_inputs, Sequence) and not isinstance(raw_inputs, (str, bytes)):
        spec_iter = list(raw_inputs)
    else:
        return 0
    cu_axes = capture_unit.get("axes")
    axis_defaults: dict[str, int] = {}
    if isinstance(cu_axes, Mapping):
        for k, v in cu_axes.items():
            if isinstance(v, int) and v > 0:
                axis_defaults[str(k)] = v
            elif isinstance(v, Mapping):
                for sub_k in ("value", "default", "max", "min"):
                    sv = v.get(sub_k)
                    if isinstance(sv, int) and sv > 0:
                        axis_defaults[str(k)] = sv
                        break
    for k, v in bucket_axes.items():
        if isinstance(v, int) and v >= 0:
            axis_defaults[str(k)] = v

    total = 0
    for spec in spec_iter:
        if not isinstance(spec, Mapping):
            continue
        raw_shape = spec.get("shape")
        if not isinstance(raw_shape, Sequence) or isinstance(raw_shape, (str, bytes)):
            continue
        numel = 1
        for dim in raw_shape:
            if isinstance(dim, int):
                numel *= max(0, dim)
            elif isinstance(dim, str):
                numel *= max(0, axis_defaults.get(dim, 1))
            else:
                numel *= 1
        itemsize = _dtype_itemsize_bytes(str(spec.get("dtype") or "bfloat16"))
        total += numel * itemsize
    return total


def _write_seeded_recipe(recipe: SeededInputRecipe, dest: Path) -> None:
    payload = {
        _SEEDED_RECIPE_KEY: True,
        "capture_unit": recipe.capture_unit,
        "bucket_axes": recipe.bucket_axes,
        "stress_profile": recipe.stress_profile,
        "seed": int(recipe.seed),
        "estimated_bytes": int(recipe.estimated_bytes),
    }
    dest.write_text(
        json.dumps(payload, separators=(",", ":"), sort_keys=True),
        encoding="utf-8",
    )


def _read_seeded_recipe_if_present(src: Path) -> SeededInputRecipe | None:
    open_flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)
    try:
        fd = os.open(str(src), open_flags)
    except OSError:
        return None
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode) or st.st_size > _MAX_SEEDED_RECIPE_JSON_BYTES:
            os.close(fd)
            return None
        with os.fdopen(fd, "rb") as fh:
            raw_bytes = fh.read(_MAX_SEEDED_RECIPE_JSON_BYTES + 1)
    except OSError:
        with contextlib.suppress(OSError):
            os.close(fd)
        return None
    if len(raw_bytes) > _MAX_SEEDED_RECIPE_JSON_BYTES or not raw_bytes.startswith(
        _SEEDED_RECIPE_MAGIC_PREFIX
    ):
        return None
    raw = json.loads(raw_bytes.decode("utf-8"))
    if not isinstance(raw, dict) or raw.get(_SEEDED_RECIPE_KEY) is not True:
        return None
    cu = validate_capture_unit(raw.get("capture_unit"))
    raw_axes = raw.get("bucket_axes")
    bucket_axes = dict(raw_axes) if isinstance(raw_axes, dict) else {}
    stress_profile = str(raw.get("stress_profile") or "normal")
    seed = int(raw.get("seed", 0))
    est_bytes = int(
        raw.get("estimated_bytes", _estimate_capture_unit_input_bytes(cu, bucket_axes))
    )
    return SeededInputRecipe(
        capture_unit=cu,
        bucket_axes=bucket_axes,
        stress_profile=stress_profile,
        seed=seed,
        estimated_bytes=est_bytes,
    )


def _materialize_seeded_recipe(
    recipe: SeededInputRecipe,
    *,
    engine_plugin: LoadedEnginePlugin | None,
    device: str,
) -> list[Any]:
    if engine_plugin is None:
        raise RuntimeError(
            "ENGINE_PLUGIN_REQUIRED: seeded GPU recipe IPC requires an active ForgeEnginePlugin/v1"
        )
    raw = engine_plugin.generate_inputs(
        recipe.capture_unit,
        recipe.bucket_axes,
        stress_profile=recipe.stress_profile,
        device=device,
        seed=recipe.seed,
    )
    return _normalize_plugin_generated_inputs(raw, recipe.capture_unit)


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
    engine_plugin: LoadedEnginePlugin | None = None,
    allow_recipe: bool = True,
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

    if allow_recipe:
        recipe = _read_seeded_recipe_if_present(src)
        if recipe is not None:
            return _materialize_seeded_recipe(
                recipe, engine_plugin=engine_plugin, device=device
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
    return validate_single_tensor_meta(cand_out, ref_out, expected_dtype=expected_dtype)


def _compare_outputs(
    cand_out: Any,
    ref_out: Any,
    *,
    op_family: str = "",
    atol: float = DEFAULT_ATOL,
    rtol: float = DEFAULT_RTOL,
    expected_dtypes: Any = None,
    inputs: Sequence[Any] | None = None,
    precision_tier: QuantPrecisionTier | str | None = None,
    capture_unit: Mapping[str, Any] | Any | None = None,
    launch_table: Any | None = None,
    quantized_inputs: bool | None = None,
    scale_atol_by_rms: bool = DEFAULT_SCALE_ATOL_BY_RMS,
    max_rel_l2: float | None = DEFAULT_MAX_REL_L2,
) -> tuple[bool, float, float]:
    """Validate shape/dtype/non-empty and compute ``(allclose_ok, max_abs_error, max_relative_error)``.

    ``max_relative_error`` tracks the maximum element-wise relative excess beyond the effective
    ``atol`` and is raised to ``max(max_relative_error, rel_l2)`` when ``max_rel_l2`` trips.
    """
    del op_family
    eff_tier: QuantPrecisionTier | str | None = precision_tier
    if (
        eff_tier is None
        and quantized_inputs is None
        and (inputs is not None or capture_unit is not None or launch_table is not None)
    ):
        out_dt = expected_dtypes if isinstance(expected_dtypes, str) else None
        eff_tier = resolve_verifier_precision_tier(
            inputs if inputs is not None else (),
            capture_unit=capture_unit,
            launch_table=launch_table,
            output_dtype=out_dt,
        )
    return _tensor_compare_outputs(
        cand_out,
        ref_out,
        atol=atol,
        rtol=rtol,
        expected_dtypes=expected_dtypes,
        scale_atol_by_rms=scale_atol_by_rms,
        max_rel_l2=max_rel_l2,
        precision_tier=eff_tier,
        quantized_inputs=bool(quantized_inputs)
        if quantized_inputs is not None
        else False,
    )


def _is_rocm_torch(torch_mod: Any | None) -> bool:
    """Return True strictly on AMD ROCm/HIP PyTorch builds (False on NVIDIA CUDA, CPU, and fake torch)."""
    if torch_mod is None:
        return False
    ver_mod = getattr(torch_mod, "version", None)
    hip_ver = getattr(ver_mod, "hip", None) if ver_mod is not None else None
    return isinstance(hip_ver, str) and bool(hip_ver.strip())


def _is_rocm_host_env(env: Mapping[str, str] | None = None) -> bool:
    """Return True strictly on AMD ROCm host environments (never on NVIDIA CUDA hosts)."""
    eff_env = os.environ if env is None else env
    if Path("/proc/driver/nvidia/version").exists():
        return False
    has_cuda_vis = bool((eff_env.get("CUDA_VISIBLE_DEVICES") or "").strip())
    has_rocm_vis = bool(
        (eff_env.get("HIP_VISIBLE_DEVICES") or "").strip()
        or (eff_env.get("ROCR_VISIBLE_DEVICES") or "").strip()
    )
    if has_cuda_vis and not has_rocm_vis:
        return False
    return bool(
        (eff_env.get("ROCM_PATH") or "").strip()
        or (eff_env.get("ROCM_HOME") or "").strip()
        or (eff_env.get("ROCM_VERSION") or "").strip()
        or (eff_env.get("HIP_PATH") or "").strip()
        or Path("/dev/kfd").exists()
    )


def configure_rocm_no_intercept_env() -> bool:
    """Suppress ROCm profiler queue-interception before libhsa loads; strict no-op on CUDA/CPU."""
    if not _is_rocm_host_env(os.environ):
        return False
    for key, val in _ROCM_NO_INTERCEPT_DEFAULTS:
        os.environ.setdefault(key, val)
    for key in _ROCM_INTERCEPT_TOOL_ENV_KEYS:
        os.environ.pop(key, None)
    return True


def _parse_linux_cpulist(raw: str) -> set[int]:
    """Parse Linux sysfs cpulist syntax (e.g. '0-31,64-95') into a set of CPU IDs."""
    cpus: set[int] = set()
    text = (raw or "").strip()
    if not text:
        return cpus
    for token in text.split(","):
        part = token.strip()
        if not part:
            continue
        if "-" in part:
            bounds = part.split("-", 1)
            try:
                lo = int(bounds[0].strip())
                hi = int(bounds[1].strip())
            except ValueError:
                continue
            if 0 <= lo <= hi and (hi - lo) <= 4096:
                cpus.update(range(lo, hi + 1))
        else:
            try:
                cpu = int(part)
            except ValueError:
                continue
            if cpu >= 0:
                cpus.add(cpu)
    return cpus


def _resolve_visible_gpu_index(
    device_index: int = 0, env: Mapping[str, str] | None = None
) -> int | None:
    """Resolve logical GPU index through the active HIP/ROCR/CUDA visible-device mask.

    Returns ``None`` when the highest-priority set mask contains non-integer entries
    (e.g. PCI bus IDs or GPU UUIDs), a negative index, or fewer entries than
    ``device_index`` — never falling through to a different runtime's mask.
    """
    eff_env = os.environ if env is None else env
    idx = max(0, int(device_index))
    for key in ("HIP_VISIBLE_DEVICES", "ROCR_VISIBLE_DEVICES", "CUDA_VISIBLE_DEVICES"):
        raw = (eff_env.get(key) or "").strip()
        if not raw:
            continue
        tokens = [t.strip() for t in raw.split(",") if t.strip()]
        if idx >= len(tokens):
            return None
        try:
            parsed = int(tokens[idx])
        except ValueError:
            return None
        return parsed if parsed >= 0 else None
    return idx


def plan_gpu_local_cpu_affinity(
    device_index: int = 0,
    *,
    allowed_cpus: set[int] | None = None,
    sysfs_root: Path | None = None,
    env: Mapping[str, str] | None = None,
) -> set[int] | None:
    """Resolve GPU-local NUMA CPUs intersected with the process's current allowed CPU mask."""
    if allowed_cpus is None:
        if not hasattr(os, "sched_getaffinity"):
            return None
        try:
            allowed_cpus = set(os.sched_getaffinity(0))
        except OSError:
            return None
    if not allowed_cpus:
        return None

    phys_idx = _resolve_visible_gpu_index(device_index, env=env)
    if phys_idx is None:
        return None

    root = sysfs_root if sysfs_root is not None else Path("/sys")
    drm_dir = root / "class" / "drm"
    if not drm_dir.is_dir():
        return None

    gpu_cards: list[tuple[int, Path]] = []
    try:
        for entry in drm_dir.iterdir():
            name = entry.name
            if not name.startswith("card"):
                continue
            suffix = name[4:]
            if not suffix.isdigit():
                continue
            dev_dir = entry / "device"
            if not dev_dir.is_dir():
                continue
            # Filter to real PCI accelerators (vendor file present when backed by PCI device).
            vendor_file = dev_dir / "vendor"
            if vendor_file.exists():
                with contextlib.suppress(OSError):
                    vendor_txt = vendor_file.read_text(encoding="utf-8").strip().lower()
                    if vendor_txt not in ("0x10de", "0x1002", "0x1022", "0x8086"):
                        continue
            gpu_cards.append((int(suffix), dev_dir))
    except OSError:
        return None

    if not gpu_cards or phys_idx >= len(gpu_cards):
        return None
    gpu_cards.sort(key=lambda item: item[0])
    target_dev_dir = gpu_cards[phys_idx][1]

    candidate_cpus: set[int] = set()
    local_cpulist_path = target_dev_dir / "local_cpulist"
    if local_cpulist_path.is_file():
        with contextlib.suppress(OSError):
            candidate_cpus = _parse_linux_cpulist(
                local_cpulist_path.read_text(encoding="utf-8")
            )
    if not candidate_cpus:
        numa_node_path = target_dev_dir / "numa_node"
        if numa_node_path.is_file():
            with contextlib.suppress(OSError, ValueError):
                numa_id = int(numa_node_path.read_text(encoding="utf-8").strip())
                if numa_id >= 0:
                    node_cpulist = (
                        root
                        / "devices"
                        / "system"
                        / "node"
                        / f"node{numa_id}"
                        / "cpulist"
                    )
                    if node_cpulist.is_file():
                        candidate_cpus = _parse_linux_cpulist(
                            node_cpulist.read_text(encoding="utf-8")
                        )

    if not candidate_cpus:
        return None
    bounded = candidate_cpus & allowed_cpus
    return bounded or None


def apply_gpu_local_cpu_affinity(
    device_index: int = 0,
    *,
    sysfs_root: Path | None = None,
) -> dict[str, Any]:
    """Best-effort pin to GPU-local NUMA CPUs strictly bounded by current sched_getaffinity(0)."""
    if not (hasattr(os, "sched_getaffinity") and hasattr(os, "sched_setaffinity")):
        return {"applied": False, "reason": "unsupported_platform"}
    try:
        allowed = set(os.sched_getaffinity(0))
    except OSError as exc:
        return {"applied": False, "reason": f"getaffinity_failed:{exc}"}
    planned = plan_gpu_local_cpu_affinity(
        device_index=device_index,
        allowed_cpus=allowed,
        sysfs_root=sysfs_root,
    )
    if not planned:
        return {"applied": False, "reason": "no_local_numa_cpulist"}
    if not planned.issubset(allowed):
        return {"applied": False, "reason": "affinity_not_subset"}
    if planned == allowed:
        return {"applied": False, "reason": "already_pinned", "cpus": sorted(planned)}
    try:
        os.sched_setaffinity(0, planned)
        return {
            "applied": True,
            "cpus": sorted(planned),
            "previous_cpus": sorted(allowed),
        }
    except (OSError, ValueError) as exc:
        LOGGER.debug("Best-effort GPU NUMA CPU affinity skipped: %s", exc)
        return {"applied": False, "reason": f"setaffinity_failed:{exc}"}


def _resolve_active_cuda_device_index(torch_mod: Any) -> int:
    cuda_mod = getattr(torch_mod, "cuda", None) if torch_mod is not None else None
    cur_dev_fn = (
        getattr(cuda_mod, "current_device", None) if cuda_mod is not None else None
    )
    if callable(cur_dev_fn):
        with contextlib.suppress(Exception):
            idx = int(cur_dev_fn())
            if idx >= 0:
                return idx
    return 0


@contextlib.contextmanager
def gpu_local_cpu_affinity_scope(torch_mod: Any, device: str) -> Any:
    """Pin to the active GPU's local NUMA CPUs for the scope and restore prior mask on exit."""
    if device != "cuda":
        yield {"applied": False, "reason": "non_cuda"}
        return
    dev_idx = _resolve_active_cuda_device_index(torch_mod)
    res = apply_gpu_local_cpu_affinity(device_index=dev_idx)
    try:
        yield res
    finally:
        prev = res.get("previous_cpus")
        if (
            res.get("applied")
            and isinstance(prev, list)
            and prev
            and hasattr(os, "sched_setaffinity")
        ):
            with contextlib.suppress(OSError, ValueError):
                os.sched_setaffinity(0, set(prev))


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
    _fields_: ClassVar[list[tuple[str, Any]]] = [
        ("code", ctypes.c_uint16),
        ("jt", ctypes.c_uint8),
        ("jf", ctypes.c_uint8),
        ("k", ctypes.c_uint32),
    ]


class _SockFprog(ctypes.Structure):
    _fields_: ClassVar[list[tuple[str, Any]]] = [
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


def _slice_leading_rows(tensor: Any, start: int, length: int) -> Any:
    """Return a zero-copy dim-0 slice ``tensor[start : start + length]`` with ``narrow`` fallback."""
    try:
        return tensor[start : start + length]
    except Exception:
        narrow_fn = getattr(tensor, "narrow", None)
        if callable(narrow_fn):
            return narrow_fn(0, start, length)
        raise


def _resolve_guard_poison_spec(dtype_name: str, tensor: Any) -> tuple[str, Any] | None:
    """Return ``('nan', nan)`` for float/FP8 tensors or ``('value', sentinel)`` for integers."""
    canon = _family_canonical_dtype_name(dtype_name)
    if not canon or canon == "bool":
        return None
    is_fp_fn = getattr(tensor, "is_floating_point", None)
    is_fp: bool | None = None
    if callable(is_fp_fn):
        with contextlib.suppress(Exception):
            is_fp = bool(is_fp_fn())
    if is_fp is True or (
        is_fp is None
        and (
            canon in FLOAT_DTYPE_NAMES
            or is_low_bit_quant_float_dtype(canon)
            or any(
                tok in canon
                for tok in ("float", "bfloat", "half", "fp8", "fp16", "bf16")
            )
        )
    ):
        return ("nan", float("nan"))
    if canon.startswith("uint"):
        return ("value", GUARD_UINT_POISON_SENTINEL)
    if canon in _FAMILY_INT_DTYPES or canon.startswith("int"):
        return ("value", GUARD_INT_POISON_SENTINEL)
    return None


def _tensor_element_size_bytes(tensor: Any, raw_dtype: Any) -> int:
    """Return byte width per element for guard-row byte-cap calculations."""
    es_fn = getattr(tensor, "element_size", None)
    if callable(es_fn):
        with contextlib.suppress(Exception):
            size = int(es_fn())
            if size > 0:
                return size
    prof = get_dtype_profile(raw_dtype)
    if prof is not None:
        return prof.storage_bytes
    return dtype_storage_bytes(raw_dtype, default=4)


def _first_tail_float_value(tail: Any) -> float | None:
    """Read a single scalar float element from a non-empty guard tail for poison round-trip verification."""
    vals = getattr(tail, "_vals", None)
    if isinstance(vals, list):
        return float(vals[0]) if vals else None
    try:
        cur = tail
        if callable(getattr(cur, "detach", None)):
            cur = cur.detach()
        if callable(getattr(cur, "reshape", None)):
            cur = cur.reshape(-1)
        elem = cur[0]
        if callable(getattr(elem, "float", None)):
            elem = elem.float()
        if callable(getattr(elem, "item", None)):
            return float(elem.item())
        return float(elem)
    except Exception:
        return None


def _allocate_guard_row_backing(
    torch_mod: Any,
    template_tensor: Any,
    *,
    guard_rows: int = DEFAULT_GUARD_CANARY_ROWS,
    max_guard_bytes: int = MAX_GUARD_CANARY_BYTES,
) -> tuple[Any, Any, tuple[str, Any]] | None:
    """Allocate a byte-capped poisoned ``[M + eff_guard_rows, ...]`` backing buffer and zero-offset ``[:M]`` view."""
    if guard_rows <= 0 or max_guard_bytes <= 0:
        return None
    shape = getattr(template_tensor, "shape", None)
    if shape is None:
        return None
    dims = tuple(int(d) for d in shape)
    if not dims or dims[0] <= 0 or any(d <= 0 for d in dims):
        return None
    raw_dtype = getattr(template_tensor, "dtype", None)
    poison_spec = _resolve_guard_poison_spec(str(raw_dtype or ""), template_tensor)
    if poison_spec is None:
        return None
    elem_bytes = _tensor_element_size_bytes(template_tensor, raw_dtype)
    row_bytes = math.prod(dims[1:]) * elem_bytes
    eff_guard_rows = min(int(guard_rows), int(max_guard_bytes) // max(1, row_bytes))
    if eff_guard_rows <= 0:
        return None
    empty_fn = getattr(torch_mod, "empty", None)
    if not callable(empty_fn):
        return None
    backing_shape = (dims[0] + eff_guard_rows, *dims[1:])
    dev = getattr(template_tensor, "device", None)
    try:
        if dev is not None:
            backing = empty_fn(backing_shape, dtype=raw_dtype, device=dev)
        else:
            backing = empty_fn(backing_shape, dtype=raw_dtype)
    except TypeError:
        try:
            backing = empty_fn(backing_shape, dtype=raw_dtype)
        except Exception:
            return None
    except Exception:
        return None

    fill_fn = getattr(backing, "fill_", None)
    if not callable(fill_fn):
        return None
    try:
        fill_fn(poison_spec[1])
    except Exception:
        if poison_spec[0] == "nan":
            try:
                fill_fn(-3.5)
                poison_spec = ("value", -3.5)
            except Exception:
                return None
        else:
            return None

    try:
        view = _slice_leading_rows(backing, 0, dims[0])
        tail = _slice_leading_rows(backing, dims[0], eff_guard_rows)
    except Exception:
        return None

    if tuple(int(d) for d in getattr(view, "shape", ())) != dims:
        return None
    if tuple(int(d) for d in getattr(tail, "shape", ())) != (
        eff_guard_rows,
        *dims[1:],
    ):
        return None
    dp_backing = getattr(backing, "data_ptr", None)
    dp_view = getattr(view, "data_ptr", None)
    if callable(dp_backing) and callable(dp_view):
        try:
            if int(dp_backing()) != int(dp_view()):
                return None
        except Exception:
            return None

    # Verify NaN round-trip on 1 tail element so NaN-less sub-8-bit float formats
    # (e.g. unpacked FP6/FP4 that saturate fill_(nan)) fall back cleanly to finite poison.
    if poison_spec[0] == "nan":
        first_val = _first_tail_float_value(tail)
        if first_val is not None and not math.isnan(first_val):
            try:
                fill_fn(-3.5)
                refreshed_tail = _slice_leading_rows(backing, dims[0], eff_guard_rows)
                v2 = _first_tail_float_value(refreshed_tail)
                if v2 is None or not math.isfinite(v2):
                    return None
                poison_spec = ("value", v2)
            except Exception:
                return None

    return backing, view, poison_spec


def _repoison_guard_row_backing(backing: Any, poison_spec: tuple[str, Any]) -> None:
    """Re-fill the entire ``[M + guard_rows, ...]`` backing buffer with its poison value."""
    fill_fn = getattr(backing, "fill_", None)
    if callable(fill_fn):
        fill_fn(poison_spec[1])


def _extract_flat_values_for_guard(tensor: Any, *, as_float: bool) -> list[Any]:
    vals = getattr(tensor, "_vals", None)
    if isinstance(vals, list):
        return [float(v) if as_float else int(v) for v in vals]
    cur = tensor
    if callable(getattr(cur, "detach", None)):
        cur = cur.detach()
    if callable(getattr(cur, "cpu", None)):
        cur = cur.cpu()
    if as_float and callable(getattr(cur, "float", None)):
        cur = cur.float()
    if callable(getattr(cur, "reshape", None)):
        cur = cur.reshape(-1)
    if callable(getattr(cur, "tolist", None)):
        raw = cur.tolist()
        if isinstance(raw, list):
            return [float(v) if as_float else int(v) for v in raw]
        return [float(raw) if as_float else int(raw)]
    raise RuntimeError("GUARD_ROW_OVERRUN: unable to inspect guard-row canary tail")


def _check_guard_row_canary(
    backing: Any,
    valid_rows: int,
    poison_spec: tuple[str, Any],
    torch_mod: Any,
    *,
    label: str = "",
) -> None:
    """Fail closed if any element in ``backing[valid_rows:]`` was overwritten."""
    backing_shape = tuple(int(d) for d in backing.shape)
    guard_rows = backing_shape[0] - int(valid_rows)
    if guard_rows <= 0:
        return
    tail = _slice_leading_rows(backing, int(valid_rows), guard_rows)
    prefix = f"{label}: " if label else ""

    tensor_cls = getattr(torch_mod, "Tensor", None)
    is_real_torch_tensor = (
        isinstance(tensor_cls, type)
        and isinstance(tail, tensor_cls)
        and not hasattr(tail, "_vals")
    )

    if poison_spec[0] == "nan":
        isnan_fn = getattr(torch_mod, "isnan", None)
        if is_real_torch_tensor and callable(isnan_fn):
            tail_f = tail.detach().float()
            nan_mask = isnan_fn(tail_f)
            if not bool(nan_mask.all().item()):
                corrupted = int((~nan_mask).sum().item())
                raise RuntimeError(
                    f"GUARD_ROW_OVERRUN: {prefix}{corrupted} element(s) overwritten in "
                    f"{guard_rows} guard rows past M={valid_rows}"
                )
            return
        flat_f = _extract_flat_values_for_guard(tail, as_float=True)
        corrupted = sum(1 for v in flat_f if not math.isnan(v))
        if corrupted > 0:
            raise RuntimeError(
                f"GUARD_ROW_OVERRUN: {prefix}{corrupted} element(s) overwritten in "
                f"{guard_rows} guard rows past M={valid_rows}"
            )
        return

    sentinel = poison_spec[1]
    if is_real_torch_tensor:
        eq_mask = tail.detach() == sentinel
        if not bool(eq_mask.all().item()):
            corrupted = int((~eq_mask).sum().item())
            raise RuntimeError(
                f"GUARD_ROW_OVERRUN: {prefix}{corrupted} element(s) overwritten in "
                f"{guard_rows} guard rows past M={valid_rows} (expected sentinel {sentinel!r})"
            )
        return

    as_float = isinstance(sentinel, float)
    flat_v = _extract_flat_values_for_guard(tail, as_float=as_float)
    corrupted = sum(1 for v in flat_v if v != sentinel)
    if corrupted > 0:
        raise RuntimeError(
            f"GUARD_ROW_OVERRUN: {prefix}{corrupted} element(s) overwritten in "
            f"{guard_rows} guard rows past M={valid_rows} (expected sentinel {sentinel!r})"
        )


def _has_guardable_output_kwargs(cand_fn: Callable[..., Any]) -> bool:
    """Return True when ``cand_fn`` exposes keyword-only output tensor parameters."""
    launcher = getattr(cand_fn, "_gpustack_device_launcher", None)
    try:
        sig = inspect.signature(cand_fn)
    except (TypeError, ValueError):
        return False
    if launcher is not None:
        abi = getattr(getattr(launcher, "table", None), "abi_binding", None)
        outputs = getattr(abi, "outputs", ()) if abi is not None else ()
        for ob in outputs:
            if getattr(ob, "alias_of", None) is not None:
                continue
            if getattr(ob, "role", "") == "optional_tensor":
                continue
            param = sig.parameters.get(getattr(ob, "name", ""))
            if param is not None and param.kind == inspect.Parameter.KEYWORD_ONLY:
                return True
        return False
    out_param = sig.parameters.get("out")
    return (
        out_param is not None
        and out_param.kind == inspect.Parameter.KEYWORD_ONLY
        and out_param.default is None
    )


def _extract_guardable_output_kwargs(
    cand_fn: Callable[..., Any],
    template_out: Any,
    inputs: Sequence[Any],
    torch_mod: Any,
    *,
    guard_rows: int = DEFAULT_GUARD_CANARY_ROWS,
) -> tuple[dict[str, Any], list[tuple[str, Any, int, tuple[str, Any]]]]:
    """Build keyword output slices ``backing[:M]`` and guard descriptors for non-aliased outputs."""
    if not _has_guardable_output_kwargs(cand_fn):
        return {}, []
    try:
        sig = inspect.signature(cand_fn)
    except (TypeError, ValueError):
        return {}, []

    input_ranges = [
        rng
        for inp in _collect_tensor_leaves(inputs)
        if (rng := _tensor_storage_range(inp)) is not None
    ]

    def _overlaps_input(t: Any) -> bool:
        t_rng = _tensor_storage_range(t)
        return t_rng is not None and any(
            _ranges_overlap(t_rng, in_rng) for in_rng in input_ranges
        )

    out_kwargs: dict[str, Any] = {}
    guards: list[tuple[str, Any, int, tuple[str, Any]]] = []
    launcher = getattr(cand_fn, "_gpustack_device_launcher", None)
    if launcher is not None:
        abi_outputs = launcher.table.abi_binding.outputs
        out_items = (
            [template_out]
            if len(abi_outputs) == 1
            else (list(template_out) if isinstance(template_out, (tuple, list)) else [])
        )
        if len(out_items) != len(abi_outputs):
            return {}, []
        for ob, tmpl in zip(abi_outputs, out_items, strict=True):
            if ob.alias_of is not None or ob.role == "optional_tensor":
                continue
            param = sig.parameters.get(ob.name)
            if param is None or param.kind != inspect.Parameter.KEYWORD_ONLY:
                continue
            if _overlaps_input(tmpl):
                continue
            alloc = _allocate_guard_row_backing(torch_mod, tmpl, guard_rows=guard_rows)
            if alloc is None:
                continue
            backing, view, poison_spec = alloc
            out_kwargs[ob.name] = view
            guards.append((ob.name, backing, int(tmpl.shape[0]), poison_spec))
        return out_kwargs, guards

    if not isinstance(template_out, (tuple, list, dict)) and not _overlaps_input(
        template_out
    ):
        alloc = _allocate_guard_row_backing(
            torch_mod, template_out, guard_rows=guard_rows
        )
        if alloc is not None:
            backing, view, poison_spec = alloc
            out_kwargs["out"] = view
            guards.append(("out", backing, int(template_out.shape[0]), poison_spec))
    return out_kwargs, guards


def _run_with_guard_row_canary(
    torch_mod: Any,
    cand_fn: Callable[..., Any],
    cand_args: list[Any],
    *,
    cuda_sync: Callable[[], Any] | None = None,
    guard_rows: int = DEFAULT_GUARD_CANARY_ROWS,
    label: str = "",
) -> Any:
    """Execute ``cand_fn`` with ``[M + guard_rows, ...]`` poisoned output backing when supported."""
    if not _has_guardable_output_kwargs(cand_fn):
        out = cand_fn(*cand_args)
        if callable(cuda_sync):
            cuda_sync()
        return out

    probe_args = _clone_tensors(torch_mod, cand_args)
    probe_out = cand_fn(*probe_args)
    if callable(cuda_sync):
        cuda_sync()
    if probe_out is None:
        return None
    out_kwargs, guards = _extract_guardable_output_kwargs(
        cand_fn, probe_out, probe_args, torch_mod, guard_rows=guard_rows
    )
    del probe_args
    if not out_kwargs:
        return probe_out

    guarded_out = cand_fn(*cand_args, **out_kwargs)
    if callable(cuda_sync):
        cuda_sync()
    for out_name, backing, valid_rows, poison_spec in guards:
        guard_label = f"{label}:{out_name}" if label else out_name
        _check_guard_row_canary(
            backing, valid_rows, poison_spec, torch_mod, label=guard_label
        )
    return guarded_out


def _stale_replay_distinct_threshold(
    *,
    width: int,
    ref_norm_new: float,
    ref_norm_old: float,
    eff_atol: float,
    eff_rtol: float,
    scale_atol_by_rms: bool,
    cand_dtype: str,
) -> float:
    """Triangle-inequality threshold ensuring ``ref_new`` and ``ref_old`` differ beyond quantization noise."""
    scale = max(ref_norm_new, ref_norm_old)
    if width <= 0:
        return 0.0
    if scale_atol_by_rms:
        if scale <= 0.0:
            tol_atol = 0.0
        else:
            rms = scale / math.sqrt(float(width))
            scaled = eff_atol * min(1.0, rms)
            min_ulp = dtype_min_subnormal_ulp(cand_dtype)
            tol_atol = (
                max(scaled, min_ulp) if (eff_atol > 0.0 and min_ulp > 0.0) else scaled
            )
    else:
        tol_atol = eff_atol
    return max(4.0 * tol_atol * math.sqrt(float(width)), 4.0 * eff_rtol * scale)


def _check_stale_replay_distance(
    cand_out: Any,
    ref_new: Any,
    ref_old: Any,
    *,
    label: str = "",
    atol: float = DEFAULT_ATOL,
    rtol: float = DEFAULT_RTOL,
    scale_atol_by_rms: bool = DEFAULT_SCALE_ATOL_BY_RMS,
) -> tuple[bool, str]:
    """Assert replayed output on mutated inputs is strictly closer to ``ref(X_new)`` than ``ref(X_old)``."""
    prefix = f"{label}: " if label else ""
    if isinstance(ref_new, (tuple, list)) or isinstance(cand_out, (tuple, list)):
        if not (
            isinstance(ref_new, (tuple, list))
            and isinstance(ref_old, (tuple, list))
            and isinstance(cand_out, (tuple, list))
            and len(cand_out) == len(ref_new) == len(ref_old)
        ):
            return (
                False,
                f"STALE_REPLAY_DETECTED: {prefix}output structure mismatch during stale-replay check",
            )
        for idx, (c_item, rn_item, ro_item) in enumerate(
            zip(cand_out, ref_new, ref_old, strict=True)
        ):
            item_label = f"{label}[{idx}]" if label else f"out[{idx}]"
            ok, reason = _check_stale_replay_distance(
                c_item,
                rn_item,
                ro_item,
                label=item_label,
                atol=atol,
                rtol=rtol,
                scale_atol_by_rms=scale_atol_by_rms,
            )
            if not ok:
                return False, reason
        return True, "ok"

    cand_shape = getattr(cand_out, "shape", None)
    new_shape = getattr(ref_new, "shape", None)
    old_shape = getattr(ref_old, "shape", None)
    if cand_shape is None or new_shape is None or old_shape is None:
        return True, "ok"
    dims = tuple(int(d) for d in new_shape)
    if (
        tuple(int(d) for d in cand_shape) != dims
        or tuple(int(d) for d in old_shape) != dims
    ):
        return True, "ok"
    if not dims or any(d <= 0 for d in dims):
        return True, "ok"

    cand_dtype = _family_canonical_dtype_name(
        getattr(cand_out, "dtype", None) or getattr(ref_new, "dtype", None)
    )
    dtype_name = _family_canonical_dtype_name(getattr(ref_new, "dtype", None))
    if is_discrete_or_packed_dtype(dtype_name, ref_new):
        try:
            c_ints = _extract_flat_values_for_guard(cand_out, as_float=False)
            rn_ints = _extract_flat_values_for_guard(ref_new, as_float=False)
            ro_ints = _extract_flat_values_for_guard(ref_old, as_float=False)
        except Exception as exc:
            LOGGER.warning(
                "stale-replay check skipped (discrete inspection failed) for %s: %s: %s",
                label or "output",
                type(exc).__name__,
                exc,
            )
            return True, "ok"
        if rn_ints == ro_ints:
            return True, "ok"
        dist_new = sum(1 for c, rn in zip(c_ints, rn_ints, strict=True) if c != rn)
        dist_old = sum(1 for c, ro in zip(c_ints, ro_ints, strict=True) if c != ro)
        if not (dist_new < dist_old):
            return (
                False,
                (
                    f"STALE_REPLAY_DETECTED: {prefix}discrete replay output is not closer to "
                    f"ref(X_new) than ref(X_old) (mismatches_new={dist_new} >= mismatches_old={dist_old})"
                ),
            )
        return True, "ok"

    eff_atol = float(atol)
    eff_rtol = float(rtol)
    caller_left_default_tol = (eff_atol >= DEFAULT_ATOL) and (eff_rtol >= DEFAULT_RTOL)
    if is_low_bit_quant_float_dtype(cand_dtype) and caller_left_default_tol:
        eff_atol = max(eff_atol, 2e-2)
        eff_rtol = max(eff_rtol, 2e-2)

    # Fast vectorized path for real torch.Tensor instances.
    torch_mod = sys.modules.get("torch")
    tensor_cls = getattr(torch_mod, "Tensor", None) if torch_mod is not None else None
    if (
        torch_mod is not None
        and isinstance(tensor_cls, type)
        and isinstance(cand_out, tensor_cls)
        and isinstance(ref_new, tensor_cls)
        and isinstance(ref_old, tensor_cls)
        and not hasattr(cand_out, "_vals")
        and not hasattr(ref_new, "_vals")
        and not hasattr(ref_old, "_vals")
    ):
        try:
            c_t = cand_out.detach().cpu().float()
            rn_t = ref_new.detach().cpu().float()
            ro_t = ref_old.detach().cpu().float()
        except Exception as exc:
            LOGGER.warning(
                "stale-replay check inspection failed for %s: %s: %s",
                label or "output",
                type(exc).__name__,
                exc,
            )
            err_lower = str(exc).lower()
            if "cuda" in err_lower or "hip" in err_lower:
                return (
                    False,
                    f"STALE_REPLAY_DETECTED: {prefix}device error while inspecting replay output: {exc}",
                )
            return True, "ok"
        fin_mask = torch_mod.isfinite(rn_t) & torch_mod.isfinite(ro_t)
        if not bool(fin_mask.any().item()):
            return True, "ok"
        if not bool((torch_mod.isfinite(c_t) | ~fin_mask).all().item()):
            return (
                False,
                f"STALE_REPLAY_DETECTED: {prefix}non-finite replay output on finite reference",
            )
        c_fin = c_t[fin_mask]
        rn_fin = rn_t[fin_mask]
        ro_fin = ro_t[fin_mask]
        ref_delta = float(torch_mod.linalg.vector_norm(rn_fin - ro_fin).item())
        ref_norm_new = float(torch_mod.linalg.vector_norm(rn_fin).item())
        ref_norm_old = float(torch_mod.linalg.vector_norm(ro_fin).item())
        ref_thresh = _stale_replay_distinct_threshold(
            width=int(rn_fin.numel()),
            ref_norm_new=ref_norm_new,
            ref_norm_old=ref_norm_old,
            eff_atol=eff_atol,
            eff_rtol=eff_rtol,
            scale_atol_by_rms=scale_atol_by_rms,
            cand_dtype=cand_dtype,
        )
        if ref_delta > ref_thresh:
            dist_new = float(torch_mod.linalg.vector_norm(c_fin - rn_fin).item())
            dist_old = float(torch_mod.linalg.vector_norm(c_fin - ro_fin).item())
            if not (dist_new < dist_old):
                return (
                    False,
                    (
                        f"STALE_REPLAY_DETECTED: {prefix}replay output not closer to ref(X_new) "
                        f"than ref(X_old) (dist_new={dist_new:.6g} >= dist_old={dist_old:.6g}, "
                        f"ref_delta={ref_delta:.6g})"
                    ),
                )
        if len(dims) >= 2 and dims[0] >= 1:
            rows = dims[0]
            c_rows = c_t.reshape(rows, -1)
            rn_rows = rn_t.reshape(rows, -1)
            ro_rows = ro_t.reshape(rows, -1)
            row_width = int(rn_rows.shape[1])
            rows_fin = (
                torch_mod.isfinite(c_rows).all(dim=-1)
                & torch_mod.isfinite(rn_rows).all(dim=-1)
                & torch_mod.isfinite(ro_rows).all(dim=-1)
            )
            row_delta = torch_mod.linalg.vector_norm(rn_rows - ro_rows, dim=-1)
            row_norm_new = torch_mod.linalg.vector_norm(rn_rows, dim=-1)
            row_norm_old = torch_mod.linalg.vector_norm(ro_rows, dim=-1)
            row_scale = torch_mod.maximum(row_norm_new, row_norm_old)
            sqrt_w = math.sqrt(float(max(1, row_width)))
            if scale_atol_by_rms:
                row_rms = row_scale / sqrt_w
                row_tol_atol = eff_atol * torch_mod.clamp(row_rms, max=1.0)
                min_ulp = dtype_min_subnormal_ulp(cand_dtype)
                if eff_atol > 0.0 and min_ulp > 0.0:
                    row_tol_atol = torch_mod.where(
                        row_scale > 0.0,
                        torch_mod.clamp(row_tol_atol, min=min_ulp),
                        torch_mod.zeros_like(row_tol_atol),
                    )
            else:
                row_tol_atol = torch_mod.full_like(row_scale, eff_atol)
            row_thresh = torch_mod.maximum(
                4.0 * row_tol_atol * sqrt_w,
                4.0 * eff_rtol * row_scale,
            )
            distinct_rows = rows_fin & (row_delta > row_thresh)
            if bool(distinct_rows.any().item()):
                r_dist_new = torch_mod.linalg.vector_norm(c_rows - rn_rows, dim=-1)
                r_dist_old = torch_mod.linalg.vector_norm(c_rows - ro_rows, dim=-1)
                stale_mask = distinct_rows & ~(r_dist_new < r_dist_old)
                stale_count = int(stale_mask.sum().item())
                if stale_count > 0:
                    return (
                        False,
                        (
                            f"STALE_REPLAY_DETECTED: {prefix}{stale_count}/{rows} row(s) not "
                            "closer to ref(X_new) than ref(X_old)"
                        ),
                    )
        return True, "ok"

    # Pure-Python fallback for fake/duck-typed tensors.
    try:
        c_vals = _extract_flat_values_for_guard(cand_out, as_float=True)
        rn_vals = _extract_flat_values_for_guard(ref_new, as_float=True)
        ro_vals = _extract_flat_values_for_guard(ref_old, as_float=True)
    except Exception as exc:
        LOGGER.warning(
            "stale-replay check skipped (float inspection failed) for %s: %s: %s",
            label or "output",
            type(exc).__name__,
            exc,
        )
        return True, "ok"
    if not (len(c_vals) == len(rn_vals) == len(ro_vals)) or not rn_vals:
        return True, "ok"

    fin_c: list[float] = []
    fin_rn: list[float] = []
    fin_ro: list[float] = []
    for cv, rnv, rov in zip(c_vals, rn_vals, ro_vals, strict=True):
        if math.isfinite(rnv) and math.isfinite(rov):
            if not math.isfinite(cv):
                return (
                    False,
                    f"STALE_REPLAY_DETECTED: {prefix}non-finite replay output on finite reference",
                )
            fin_c.append(cv)
            fin_rn.append(rnv)
            fin_ro.append(rov)
    if not fin_rn:
        return True, "ok"

    ref_delta = scaled_l2_distance_floats(fin_rn, fin_ro)
    ref_norm_new = scaled_l2_norm_floats(fin_rn)
    ref_norm_old = scaled_l2_norm_floats(fin_ro)
    ref_thresh = _stale_replay_distinct_threshold(
        width=len(fin_rn),
        ref_norm_new=ref_norm_new,
        ref_norm_old=ref_norm_old,
        eff_atol=eff_atol,
        eff_rtol=eff_rtol,
        scale_atol_by_rms=scale_atol_by_rms,
        cand_dtype=cand_dtype,
    )
    if ref_delta > ref_thresh:
        dist_new = scaled_l2_distance_floats(fin_c, fin_rn)
        dist_old = scaled_l2_distance_floats(fin_c, fin_ro)
        if not (dist_new < dist_old):
            return (
                False,
                (
                    f"STALE_REPLAY_DETECTED: {prefix}replay output not closer to ref(X_new) "
                    f"than ref(X_old) (dist_new={dist_new:.6g} >= dist_old={dist_old:.6g}, "
                    f"ref_delta={ref_delta:.6g})"
                ),
            )

    if len(dims) >= 2 and dims[0] >= 1:
        rows = dims[0]
        row_width = len(rn_vals) // rows
        if row_width * rows == len(rn_vals) and row_width > 0:
            stale_count = 0
            for r_idx in range(rows):
                lo = r_idx * row_width
                hi = lo + row_width
                rc = c_vals[lo:hi]
                rrn = rn_vals[lo:hi]
                rro = ro_vals[lo:hi]
                if not (
                    all(math.isfinite(v) for v in rc)
                    and all(math.isfinite(v) for v in rrn)
                    and all(math.isfinite(v) for v in rro)
                ):
                    continue
                r_delta = scaled_l2_distance_floats(rrn, rro)
                r_thresh = _stale_replay_distinct_threshold(
                    width=row_width,
                    ref_norm_new=scaled_l2_norm_floats(rrn),
                    ref_norm_old=scaled_l2_norm_floats(rro),
                    eff_atol=eff_atol,
                    eff_rtol=eff_rtol,
                    scale_atol_by_rms=scale_atol_by_rms,
                    cand_dtype=cand_dtype,
                )
                if r_delta > r_thresh and not (
                    scaled_l2_distance_floats(rc, rrn)
                    < scaled_l2_distance_floats(rc, rro)
                ):
                    stale_count += 1
            if stale_count > 0:
                return (
                    False,
                    (
                        f"STALE_REPLAY_DETECTED: {prefix}{stale_count}/{rows} row(s) not "
                        "closer to ref(X_new) than ref(X_old)"
                    ),
                )
    return True, "ok"


def _reset_persisting_l2_cache(torch_mod: Any | None) -> bool:
    """Reset CUDA persisting L2 cache pinning when exposed by cudart; no-op on ROCm/CPU."""
    if torch_mod is None:
        return False
    cuda_mod = getattr(torch_mod, "cuda", None)
    cudart_fn = getattr(cuda_mod, "cudart", None) if cuda_mod is not None else None
    if not callable(cudart_fn):
        return False
    try:
        rt = cudart_fn()
        reset_fn = getattr(rt, "cudaCtxResetPersistingL2Cache", None)
        if not callable(reset_fn):
            return False
        res = reset_fn()
        return res is None or (isinstance(res, int) and res == 0)
    except Exception:
        return False


def _probe_device_arch_and_l2(torch_mod: Any, device: str) -> tuple[str, int]:
    """Probe accelerator arch string and reported L2 cache bytes safely."""
    if device != "cuda" or torch_mod is None:
        return "", 0
    cuda_mod = getattr(torch_mod, "cuda", None)
    if cuda_mod is None:
        return "", 0
    get_props = getattr(cuda_mod, "get_device_properties", None)
    cur_dev_fn = getattr(cuda_mod, "current_device", None)
    if not callable(get_props):
        return "", 0
    arch = ""
    raw_l2 = 0
    with contextlib.suppress(Exception):
        dev_idx = int(cur_dev_fn()) if callable(cur_dev_fn) else 0
        props = get_props(dev_idx)
        probed_l2 = getattr(props, "L2_cache_size", 0)
        if (
            isinstance(probed_l2, int)
            and not isinstance(probed_l2, bool)
            and probed_l2 > 0
        ):
            raw_l2 = probed_l2
        gcn_arch = str(getattr(props, "gcnArchName", "") or "").strip()
        if gcn_arch:
            arch = gcn_arch
        else:
            major = getattr(props, "major", None)
            minor = getattr(props, "minor", None)
            if (
                isinstance(major, int)
                and not isinstance(major, bool)
                and isinstance(minor, int)
                and not isinstance(minor, bool)
            ):
                arch = f"sm_{major}{minor}"
    return arch, raw_l2


def _resolve_device_llc_and_flush_bytes(torch_mod: Any, device: str) -> tuple[int, int]:
    """Resolve effective device LLC capacity and contract L2 flush buffer size in bytes."""
    arch, raw_l2 = _probe_device_arch_and_l2(torch_mod, device)
    return (
        resolve_llc_capacity_bytes(arch, raw_l2),
        compute_contract_l2_flush_bytes(arch, raw_l2),
    )


def _allocate_l2_flush_buffer(
    torch_mod: Any,
    device: str,
    *,
    target_bytes: int | None = None,
) -> Any | None:
    """Allocate one reusable non-zero read-only LLC flush buffer sized per contract v1 [256, 512] MiB."""
    if device != "cuda":
        return None
    if target_bytes is None:
        _, eff_bytes = _resolve_device_llc_and_flush_bytes(torch_mod, device)
    else:
        eff_bytes = max(1, int(target_bytes))
    ones_fn = getattr(torch_mod, "ones", None)
    dtype_u8 = getattr(torch_mod, "uint8", None)
    if callable(ones_fn) and dtype_u8 is not None:
        try:
            return ones_fn((eff_bytes,), dtype=dtype_u8, device=device)
        except Exception:
            pass
    empty_fn = getattr(torch_mod, "empty", None)
    if callable(empty_fn) and dtype_u8 is not None:
        try:
            buf = empty_fn((eff_bytes,), device=device, dtype=dtype_u8)
            fill_fn = getattr(buf, "fill_", None)
            if callable(fill_fn):
                with contextlib.suppress(Exception):
                    fill_fn(1)
            return buf
        except Exception:
            pass
    dtype_i32 = getattr(torch_mod, "int32", None)
    count = max(1, eff_bytes // 4)
    randint_fn = getattr(torch_mod, "randint", None)
    if callable(randint_fn) and dtype_i32 is not None:
        try:
            return randint_fn(
                0x01010101, 0x7F7F7F7F, (count,), dtype=dtype_i32, device=device
            )
        except Exception:
            pass
    if not callable(empty_fn) or dtype_i32 is None:
        return None
    try:
        buf = empty_fn((count,), device=device, dtype=dtype_i32)
    except Exception:
        return None
    fill_fn = getattr(buf, "fill_", None)
    if callable(fill_fn):
        with contextlib.suppress(Exception):
            fill_fn(1)
    return buf


def _allocate_hot_l2_lead_buffer(torch_mod: Any, device: str) -> Any | None:
    """Allocate a lightweight 2 MiB stream-lead buffer for pipelined hot_l2_graph timing."""
    if device != "cuda":
        return None
    return _allocate_l2_flush_buffer(
        torch_mod, device, target_bytes=HOT_L2_STREAM_LEAD_BYTES
    )


def _flush_l2_cache_async(
    flush_buf: Any | None,
    torch_mod: Any | None = None,
    *,
    stream: Any | None = None,
) -> Any:
    """Enqueue an asynchronous read-only reduction on ``stream`` without host synchronization."""
    if flush_buf is None:
        return None
    cuda_mod = getattr(torch_mod, "cuda", None) if torch_mod is not None else None
    stream_ctx_fn = (
        getattr(cuda_mod, "stream", None)
        if cuda_mod is not None and stream is not None
        else None
    )
    ctx = stream_ctx_fn(stream) if callable(stream_ctx_fn) else contextlib.nullcontext()
    int64_dtype = getattr(torch_mod, "int64", None) if torch_mod is not None else None
    sum_fn = getattr(torch_mod, "sum", None) if torch_mod is not None else None
    with ctx:
        if callable(sum_fn):
            if int64_dtype is not None:
                return sum_fn(flush_buf, dtype=int64_dtype)
            return sum_fn(flush_buf)
        buf_sum = getattr(flush_buf, "sum", None)
        if callable(buf_sum):
            if int64_dtype is not None:
                try:
                    return buf_sum(dtype=int64_dtype)
                except TypeError:
                    return buf_sum()
            return buf_sum()
    return None


def _flush_l2_cache(flush_buf: Any | None, torch_mod: Any | None = None) -> Any:
    """Evict GPU L2/MALL cache lines via persisting-L2 reset plus read-only reduction."""
    if flush_buf is None:
        return None
    _reset_persisting_l2_cache(torch_mod)
    return _flush_l2_cache_async(flush_buf, torch_mod)


_STATIC_WEIGHT_NAME_HINTS: tuple[str, ...] = (
    "weight",
    "w1",
    "w2",
    "w3",
    "w13",
    "scale",
    "bias",
    "gamma",
    "beta",
)
_DYNAMIC_TOKEN_AXIS_NAMES: frozenset[str] = frozenset(
    {"num_tokens", "batch_size", "seq_len", "m", "tokens", "bs", "b"}
)


def _estimate_tensor_working_set_and_static_bytes(
    args: Sequence[Any],
    output: Any | None = None,
    capture_unit: Mapping[str, Any] | None = None,
) -> tuple[int, int]:
    """Estimate unique tensor working-set bytes and static weight bytes for Hot-L2 eligibility."""
    seen_ptrs: set[int] = set()
    working_set_bytes = 0
    static_weight_bytes = 0

    cu_inputs = (
        capture_unit.get("inputs")
        if isinstance(capture_unit, Mapping)
        and isinstance(capture_unit.get("inputs"), list)
        else []
    )

    def _tensor_nbytes(obj: Any) -> tuple[int, int | None]:
        numel_fn = getattr(obj, "numel", None)
        esize_fn = getattr(obj, "element_size", None)
        if not (callable(numel_fn) and callable(esize_fn)):
            return 0, None
        try:
            nbytes = int(numel_fn()) * int(esize_fn())
        except Exception:
            return 0, None
        if nbytes <= 0:
            return 0, None
        ptr: int | None = None
        dp_fn = getattr(obj, "data_ptr", None)
        if callable(dp_fn):
            with contextlib.suppress(Exception):
                p = int(dp_fn())
                if p > 0:
                    ptr = p
        return nbytes, ptr

    def _is_static_input(idx: int) -> bool:
        if idx >= len(cu_inputs) or not isinstance(cu_inputs[idx], Mapping):
            return False
        meta = cu_inputs[idx]
        name = str(meta.get("name") or "").strip().lower()
        role = str(meta.get("role") or "").strip().lower()
        if role in ("weight", "parameter", "scale", "bias"):
            return True
        if any(hint in name for hint in _STATIC_WEIGHT_NAME_HINTS):
            return True
        raw_shape = meta.get("shape")
        if isinstance(raw_shape, list) and raw_shape:
            has_dynamic = any(
                isinstance(dim, str)
                and dim.strip().lower() in _DYNAMIC_TOKEN_AXIS_NAMES
                for dim in raw_shape
            )
            if not has_dynamic:
                return True
        return False

    for idx, arg in enumerate(args):
        nbytes, ptr = _tensor_nbytes(arg)
        if nbytes <= 0:
            continue
        if ptr is not None:
            if ptr in seen_ptrs:
                continue
            seen_ptrs.add(ptr)
        working_set_bytes += nbytes
        if _is_static_input(idx):
            static_weight_bytes += nbytes

    if output is not None:
        for leaf in _collect_tensor_leaves(output):
            nbytes, ptr = _tensor_nbytes(leaf)
            if nbytes <= 0:
                continue
            if ptr is not None:
                if ptr in seen_ptrs:
                    continue
                seen_ptrs.add(ptr)
            working_set_bytes += nbytes

    return working_set_bytes, static_weight_bytes


def measure_calibration_anchor(
    torch_mod: Any,
    *,
    device: str,
    l2_flush_buf: Any | None = None,
    deadline_monotonic: float | None = None,
) -> dict[str, Any]:
    """Measure pure-PyTorch dual micro-anchors (launchMicroAnchor + bandwidthAnchor) per contract v1."""
    if device != "cuda" or torch_mod is None or hasattr(torch_mod, "_FakeTensor"):
        return {"status": "skipped", "reason": "non_gpu_or_synthetic_torch"}
    cuda_mod = getattr(torch_mod, "cuda", None)
    is_avail = getattr(cuda_mod, "is_available", None)
    if cuda_mod is None or not callable(is_avail) or not bool(is_avail()):
        return {"status": "skipped", "reason": "cuda_unavailable"}

    ones_fn = getattr(torch_mod, "ones", None)
    mul_fn = getattr(torch_mod, "mul", None)
    add_fn = getattr(torch_mod, "add", None)
    if not (callable(ones_fn) and callable(mul_fn) and callable(add_fn)):
        return {"status": "skipped", "reason": "missing_torch_ops"}

    if deadline_monotonic is not None and time.monotonic() >= deadline_monotonic:
        return {"status": "skipped", "reason": "deadline_exceeded"}

    bf16 = getattr(torch_mod, "bfloat16", None)
    fp16 = getattr(torch_mod, "float16", None)
    anchor_dtype = bf16 if bf16 is not None else fp16
    dtype_name = "bfloat16" if anchor_dtype is bf16 and bf16 is not None else "float16"
    if anchor_dtype is None:
        return {"status": "skipped", "reason": "missing_half_dtype"}

    has_cuda_graph = callable(getattr(cuda_mod, "CUDAGraph", None)) and callable(
        getattr(cuda_mod, "graph", None)
    )
    cold_mode = TIMING_MODE_COLD_L2_GRAPH if has_cuda_graph else TIMING_MODE_EAGER
    hot_mode = TIMING_MODE_HOT_L2_GRAPH if has_cuda_graph else TIMING_MODE_EAGER

    owned_flush = False
    flush_buf = l2_flush_buf
    hot_lead_buf: Any | None = None
    cold_timer: Any = None
    hot_timer: Any = None
    bw_timer: Any = None
    x: Any = None
    w: Any = None
    a: Any = None
    b: Any = None
    try:
        if flush_buf is None and cold_mode == TIMING_MODE_COLD_L2_GRAPH:
            flush_buf = _allocate_l2_flush_buffer(torch_mod, device)
            owned_flush = True
        if hot_mode == TIMING_MODE_HOT_L2_GRAPH:
            hot_lead_buf = _allocate_hot_l2_lead_buffer(torch_mod, device)

        try:
            x = ones_fn(ANCHOR_LAUNCH_SHAPE, dtype=anchor_dtype, device=device)
            w = ones_fn((ANCHOR_LAUNCH_SHAPE[1],), dtype=anchor_dtype, device=device)
        except Exception:
            if fp16 is not None and anchor_dtype is not fp16:
                anchor_dtype = fp16
                dtype_name = "float16"
                x = ones_fn(ANCHOR_LAUNCH_SHAPE, dtype=anchor_dtype, device=device)
                w = ones_fn(
                    (ANCHOR_LAUNCH_SHAPE[1],), dtype=anchor_dtype, device=device
                )
            else:
                raise

        def _timer_used_graph(timer: Any) -> bool:
            cache = getattr(timer, "_graph_cache", None)
            return isinstance(cache, dict) and any(
                v is not None for v in cache.values()
            )

        def _fn_launch(t_x: Any, t_w: Any) -> Any:
            return mul_fn(t_x, t_w)

        _ = _fn_launch(x, w)
        cold_timer = _make_call_timer(
            torch_mod,
            device,
            mode=cold_mode,
            graph_reps=1,
            mutable=False,
            l2_flush_buf=flush_buf,
            fail_closed_graph=False,
            check_empty_graph=False,
        )
        # Discard 1 warmup/capture invocation before collecting timed samples.
        _ = cold_timer(_fn_launch, [x, w])
        launch_cold_samples: list[float] = []
        for _ in range(9):
            ms, _ = cold_timer(_fn_launch, [x, w])
            launch_cold_samples.append(float(ms) * 1000.0)
        launch_cold_used_graph = _timer_used_graph(cold_timer)
        if hasattr(cold_timer, "clear_cache"):
            cold_timer.clear_cache()
        cold_timer = None

        hot_timer = _make_call_timer(
            torch_mod,
            device,
            mode=hot_mode,
            graph_reps=AMORTIZED_HOT_GRAPH_REPS,
            mutable=False,
            hot_lead_buf=hot_lead_buf,
            fail_closed_graph=False,
            check_empty_graph=False,
        )
        # Discard 1 warmup/capture invocation before collecting timed samples.
        _ = hot_timer(_fn_launch, [x, w])
        launch_hot_samples: list[float] = []
        for _ in range(9):
            ms, _ = hot_timer(_fn_launch, [x, w])
            launch_hot_samples.append(float(ms) * 1000.0)
        launch_hot_used_graph = _timer_used_graph(hot_timer)
        if hasattr(hot_timer, "clear_cache"):
            hot_timer.clear_cache()
        hot_timer = None
        del x, w
        x = None
        w = None

        a = ones_fn(ANCHOR_BANDWIDTH_SHAPE, dtype=anchor_dtype, device=device)
        b = ones_fn(ANCHOR_BANDWIDTH_SHAPE, dtype=anchor_dtype, device=device)

        def _fn_bw(t_a: Any, t_b: Any) -> Any:
            return add_fn(t_a, t_b)

        _ = _fn_bw(a, b)
        bw_timer = _make_call_timer(
            torch_mod,
            device,
            mode=cold_mode,
            graph_reps=1,
            mutable=False,
            l2_flush_buf=flush_buf,
            fail_closed_graph=False,
            check_empty_graph=False,
        )
        # Discard 1 warmup/capture invocation before collecting timed samples.
        _ = bw_timer(_fn_bw, [a, b])
        bw_cold_samples: list[float] = []
        for _ in range(7):
            ms, _ = bw_timer(_fn_bw, [a, b])
            bw_cold_samples.append(float(ms) * 1000.0)
        bw_used_graph = _timer_used_graph(bw_timer)
        if hasattr(bw_timer, "clear_cache"):
            bw_timer.clear_cache()
        bw_timer = None

        launch_cold_us = float(statistics.median(launch_cold_samples))
        launch_hot_us = float(statistics.median(launch_hot_samples))
        bw_cold_us = float(statistics.median(bw_cold_samples))
        achieved_gbps = (
            (ANCHOR_BANDWIDTH_BYTES / (bw_cold_us * 1e-6)) / 1e9
            if bw_cold_us > 0.0
            else 0.0
        )
        return {
            "status": "ok",
            "dtype": dtype_name,
            "launchMicroAnchor": {
                "shape": list(ANCHOR_LAUNCH_SHAPE),
                "bytes": ANCHOR_LAUNCH_BYTES,
                "coldLatencyUs": round(launch_cold_us, 4),
                "hotLatencyUs": round(launch_hot_us, 4),
                "usedGraph": bool(launch_cold_used_graph and launch_hot_used_graph),
            },
            "bandwidthAnchor": {
                "shape": list(ANCHOR_BANDWIDTH_SHAPE),
                "bytes": ANCHOR_BANDWIDTH_BYTES,
                "coldLatencyUs": round(bw_cold_us, 4),
                "achievedGbps": round(achieved_gbps, 4),
                "usedGraph": bool(bw_used_graph),
            },
        }
    except Exception as exc:
        LOGGER.debug("Calibration anchor measurement skipped: %s", exc)
        return {"status": "skipped", "reason": str(exc)[:160]}
    finally:
        for t in (cold_timer, hot_timer, bw_timer):
            if t is not None and hasattr(t, "clear_cache"):
                with contextlib.suppress(Exception):
                    t.clear_cache()
        del cold_timer, hot_timer, bw_timer, x, w, a, b, hot_lead_buf
        if owned_flush:
            del flush_buf
        gc.collect()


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
    if eff_mode == TIMING_MODE_HOT_L2_GRAPH:
        return TIMING_MODE_HOT_L2_GRAPH, AMORTIZED_HOT_GRAPH_REPS, is_mutable
    return TIMING_MODE_GRAPH, DEFAULT_GRAPH_REPS, is_mutable


def run_gpu_clock_wakeup(
    torch_mod: Any,
    *,
    device: str,
    target_duration_ms: float = DEFAULT_GPU_CLOCK_WAKEUP_MS,
    deadline_monotonic: float | None = None,
    max_iterations: int = DEFAULT_GPU_CLOCK_WAKEUP_MAX_ITERS,
    min_launches: int = DEFAULT_GPU_CLOCK_WAKEUP_MIN_LAUNCHES,
    clock_fn: Callable[[], float] | None = None,
) -> dict[str, Any]:
    """Run a brief bounded 2048x2048 GEMM loop on CUDA/ROCm so clocks reach steady-state boost.

    Returns a no-op result immediately on CPU or synthetic/mock torch objects.
    """
    noop: dict[str, Any] = {"ran": False, "iterations": 0, "elapsed_ms": 0.0}
    if device != "cuda" or torch_mod is None or hasattr(torch_mod, "_FakeTensor"):
        return noop
    cuda_mod = getattr(torch_mod, "cuda", None)
    is_avail = getattr(cuda_mod, "is_available", None)
    if cuda_mod is None or not callable(is_avail) or not bool(is_avail()):
        return noop

    dur_ms = float(target_duration_ms)
    if not math.isfinite(dur_ms) or dur_ms <= 0.0:
        return noop

    matmul_fn = getattr(torch_mod, "matmul", None)
    if not callable(matmul_fn):
        matmul_fn = getattr(torch_mod, "mm", None)
    tensor_factory = getattr(torch_mod, "ones", None)
    if not callable(tensor_factory):
        tensor_factory = getattr(torch_mod, "randn", None)
    if not callable(tensor_factory):
        tensor_factory = getattr(torch_mod, "empty", None)
    if not callable(matmul_fn) or not callable(tensor_factory):
        return noop

    target_s = dur_ms / 1000.0
    if deadline_monotonic is not None:
        remaining_s = float(deadline_monotonic) - time.monotonic()
        if remaining_s <= 0.0:
            return noop
        # Cap wakeup at 25% of remaining budget so --timeout-seconds is respected.
        target_s = min(target_s, remaining_s * 0.25)
        if target_s <= 0.0:
            return noop

    dtype = (
        getattr(torch_mod, "float16", None)
        or getattr(torch_mod, "bfloat16", None)
        or getattr(torch_mod, "float32", None)
    )
    sync_fn = getattr(cuda_mod, "synchronize", None)
    eff_clock = clock_fn or time.perf_counter
    enforce_min_launches = clock_fn is None and _is_real_torch_module(torch_mod)
    eff_min_launches = max(1, int(min_launches)) if enforce_min_launches else 1
    a: Any = None
    b: Any = None
    out: Any = None
    iters = 0
    try:
        shape = (DEFAULT_GPU_CLOCK_WAKEUP_DIM, DEFAULT_GPU_CLOCK_WAKEUP_DIM)
        kwargs: dict[str, Any] = {"device": device}
        if dtype is not None:
            kwargs["dtype"] = dtype
        a = tensor_factory(shape, **kwargs)
        b = tensor_factory(shape, **kwargs)
        # Run 1 untimed warmup matmul so cuBLAS/rocBLAS JIT load does not
        # consume the timed boost window.
        out = matmul_fn(a, b)
        if callable(sync_fn):
            sync_fn()
        if deadline_monotonic is not None and time.monotonic() >= deadline_monotonic:
            return {"ran": True, "iterations": 0, "elapsed_ms": 0.0}
        t_start = float(eff_clock())
        iter_cap = max(1, int(max_iterations))
        while iters < iter_cap:
            out = matmul_fn(a, b)
            iters += 1
            if callable(sync_fn):
                sync_fn()
            if iters >= eff_min_launches and (float(eff_clock()) - t_start) >= target_s:
                break
            if (
                deadline_monotonic is not None
                and time.monotonic() >= deadline_monotonic
            ):
                break
        elapsed_ms = max(0.0, (float(eff_clock()) - t_start) * 1000.0)
        return {
            "ran": True,
            "iterations": iters,
            "elapsed_ms": round(elapsed_ms, 4),
        }
    except Exception as exc:
        LOGGER.debug("GPU clock wakeup skipped: %s", exc)
        return noop
    finally:
        del out, a, b


def _timer_input_identity_token(val: Any) -> tuple[int, int | None]:
    ptr: int | None = None
    dp_fn = getattr(val, "data_ptr", None)
    if callable(dp_fn):
        with contextlib.suppress(Exception):
            ptr = int(dp_fn())
    return (id(val), ptr)


def _sync_static_args_for_replay(
    static_args: list[Any],
    args: Sequence[Any],
    bound_tokens: list[tuple[int, int | None]],
    *,
    has_mutable_inputs: bool,
    explicit_mutable_indices: frozenset[int],
) -> None:
    """Copy only mutable inputs (or changed input bindings) into captured static_args."""
    for idx, (dst, src) in enumerate(zip(static_args, args, strict=True)):
        tok = _timer_input_identity_token(src)
        should_copy = (
            (idx in explicit_mutable_indices or tok != bound_tokens[idx])
            if (has_mutable_inputs and explicit_mutable_indices)
            else (True if has_mutable_inputs else tok != bound_tokens[idx])
        )
        if should_copy:
            copy_fn = getattr(dst, "copy_", None)
            if callable(copy_fn) and src is not dst:
                copy_fn(src)
        bound_tokens[idx] = tok


def _check_empty_graph_replay_plausibility(
    *,
    elapsed_ms: float,
    eager_probe_ms: float,
    eager_host_bound_ratio: float,
) -> None:
    """Fail closed when a captured graph replay is empty or implausibly degenerate."""
    if eager_probe_ms < EMPTY_GRAPH_MIN_EAGER_PROBE_MS:
        return
    graph_us = elapsed_ms * 1000.0
    if graph_us < EMPTY_GRAPH_TRUE_EMPTY_FLOOR_US:
        raise RuntimeError(
            f"EMPTY_OR_DEGENERATE_GRAPH: graph replay {elapsed_ms:.6f}ms "
            f"({graph_us:.3f}us) < empty-graph floor "
            f"{EMPTY_GRAPH_TRUE_EMPTY_FLOOR_US:.2f}us"
        )
    if elapsed_ms < eager_probe_ms * EMPTY_GRAPH_MIN_PLAUSIBLE_RATIO and not (
        graph_us >= EMPTY_GRAPH_HOST_BOUND_REAL_KERNEL_MIN_US
        and eager_host_bound_ratio >= EMPTY_GRAPH_HOST_BOUND_RATIO_THRESHOLD
    ):
        raise RuntimeError(
            f"EMPTY_OR_DEGENERATE_GRAPH: graph replay {elapsed_ms:.6f}ms "
            f"< {EMPTY_GRAPH_MIN_PLAUSIBLE_RATIO:.0%} of non-graph median "
            f"{eager_probe_ms:.6f}ms"
        )


def _capture_cuda_graph_entry(
    *,
    torch_mod: Any,
    fn: Callable[..., Any],
    args: Sequence[Any],
    eff_mode: str,
    eff_reps: int,
    has_mutable_inputs: bool,
    explicit_mutable_indices: frozenset[int] = frozenset(),
    check_empty_graph: bool,
    graph_cls: Any,
    graph_ctx: Any,
    cuda_sync: Callable[[], Any],
    stream_ctx: Callable[[], Any],
    record_event: Callable[[Callable[..., Any]], None],
    rec_start: Callable[..., Any],
    rec_end: Callable[..., Any],
    sync_end: Callable[[], Any],
    elapsed_fn: Callable[[Any], float],
    end_ev: Any,
    perf_counter: Callable[[], float],
    timing_stream: Any = None,
) -> tuple[
    Any, list[Any], Any, Callable[..., Any], float, float, list[tuple[int, int | None]]
]:
    """Capture one CUDA/HIP graph entry and execute its one-time untimed write audit."""
    static_args = [
        a.clone() if callable(getattr(a, "clone", None)) else a for a in args
    ]
    bound_tokens = [_timer_input_identity_token(a) for a in args]
    clean_args = (
        [
            a.clone()
            if (
                callable(getattr(a, "clone", None))
                and (not explicit_mutable_indices or idx in explicit_mutable_indices)
            )
            else a
            for idx, a in enumerate(static_args)
        ]
        if has_mutable_inputs
        else None
    )
    # Drain caller/default stream after async D2D clones before launching
    # warmup on timing_stream so the non-default stream never reads in-flight clones.
    cuda_sync()
    with stream_ctx():
        _ = fn(*static_args)
    cuda_sync()

    def _restore_clean() -> None:
        if clean_args is None:
            return
        for idx, (dst, src) in enumerate(zip(static_args, clean_args, strict=True)):
            if explicit_mutable_indices and idx not in explicit_mutable_indices:
                continue
            if callable(getattr(dst, "copy_", None)) and src is not dst:
                dst.copy_(src)

    eager_probe_ms = 0.0
    eager_host_bound_ratio = 0.0
    if check_empty_graph:
        _restore_clean()
        cuda_sync()
        t_eager0 = perf_counter()
        with stream_ctx():
            record_event(rec_start)
            _ = fn(*static_args)
            record_event(rec_end)
        eager_host_ms = (perf_counter() - t_eager0) * 1000.0
        sync_end()
        eager_probe_ms = float(elapsed_fn(end_ev))
        if eager_probe_ms > 0.0:
            eager_host_bound_ratio = eager_host_ms / eager_probe_ms

    if clean_args is not None:
        _restore_clean()
        cuda_sync()

    def _run_capture(use_explicit_stream: bool) -> tuple[Any, Any]:
        g_local = graph_cls()
        out_local: Any = None
        with warnings.catch_warnings(record=True) as caught:
            warnings.simplefilter("always")
            if use_explicit_stream:
                with graph_ctx(g_local, stream=timing_stream):
                    for _ in range(eff_reps):
                        out_local = fn(*static_args)
            else:
                with stream_ctx(), graph_ctx(g_local):
                    for _ in range(eff_reps):
                        out_local = fn(*static_args)
        cuda_sync()
        for w in caught:
            if "graph is empty" in str(w.message).lower():
                raise RuntimeError(
                    "EMPTY_OR_DEGENERATE_GRAPH: CUDA/HIP graph capture emitted 'graph is empty'"
                )
        return g_local, out_local

    if timing_stream is not None:
        try:
            g, static_out = _run_capture(use_explicit_stream=True)
        except Exception as exc:
            if "EMPTY_OR_DEGENERATE_GRAPH" in str(exc):
                raise
            if clean_args is not None:
                _restore_clean()
            cuda_sync()
            g, static_out = _run_capture(use_explicit_stream=False)
    else:
        g, static_out = _run_capture(use_explicit_stream=False)

    poisoned_audit = _poison_non_aliased_outputs(static_out, static_args, torch_mod)
    if poisoned_audit:
        cuda_sync()
        with stream_ctx():
            g.replay()
        cuda_sync()
        _verify_outputs_not_poisoned(poisoned_audit, torch_mod)
        if clean_args is not None:
            _restore_clean()
            cuda_sync()
    elif eff_mode == TIMING_MODE_HOT_L2_GRAPH:
        with stream_ctx():
            g.replay()
        cuda_sync()

    return (
        g,
        static_args,
        static_out,
        fn,
        eager_probe_ms,
        eager_host_bound_ratio,
        bound_tokens,
    )


def _make_call_timer(
    torch_mod: Any,
    device: str,
    *,
    mode: str | None = None,
    graph_reps: int | None = None,
    mutable: bool = False,
    mutable_input_indices: Sequence[int] | None = None,
    l2_flush_buf: Any | None = None,
    hot_lead_buf: Any | None = None,
    fail_closed_graph: bool = False,
    check_empty_graph: bool = True,
) -> Callable[[Callable[..., Any], list[Any]], tuple[float, Any]]:
    """Capture timing primitives before any untrusted code executes.

    Implements gpustack-measurement-contract/v1 stream-pipelined event bracketing on a
    dedicated non-default in-order GPU stream (zero cuda_sync between async LLC flush and
    start_ev.record), read-only static input binding (skipping redundant dst.copy_), and
    one-time untimed post-capture graph output-write verification.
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

        stream_cls = getattr(cuda_mod, "Stream", None)
        stream_ctx_fn = getattr(cuda_mod, "stream", None)
        timing_stream: Any = None
        if callable(stream_cls) and callable(stream_ctx_fn):
            try:
                timing_stream = stream_cls(device=device)
            except TypeError:
                with contextlib.suppress(Exception):
                    timing_stream = stream_cls()
            except Exception:
                timing_stream = None

        def _stream_ctx() -> Any:
            if timing_stream is not None and callable(stream_ctx_fn):
                return stream_ctx_fn(timing_stream)
            return contextlib.nullcontext()

        def _record_event(record_fn: Callable[..., Any]) -> None:
            if timing_stream is not None:
                try:
                    record_fn(timing_stream)
                    return
                except TypeError:
                    pass
            record_fn()

        eff_mode = (
            (TIMING_MODE_GRAPH if has_graph else TIMING_MODE_EAGER)
            if mode is None
            else mode.strip().lower()
        )
        if eff_mode not in ALLOWED_TIMING_MODES:
            raise ValueError(f"Unsupported timing mode: {mode!r}")

        explicit_mutable_indices: frozenset[int] = frozenset(
            int(i) for i in (mutable_input_indices or ()) if int(i) >= 0
        )
        has_mutable_inputs = bool(mutable) or bool(explicit_mutable_indices)

        if (
            eff_mode in (TIMING_MODE_COLD_L2_GRAPH, TIMING_MODE_EAGER)
            or has_mutable_inputs
        ):
            eff_reps = 1
        elif eff_mode == TIMING_MODE_HOT_L2_GRAPH:
            eff_reps = (
                max(1, int(graph_reps))
                if graph_reps is not None
                else AMORTIZED_HOT_GRAPH_REPS
            )
        else:
            eff_reps = (
                max(1, int(graph_reps))
                if graph_reps is not None
                else DEFAULT_GRAPH_REPS
            )

        graph_cache: dict[
            tuple[Any, ...],
            tuple[
                Any,
                list[Any],
                Any,
                Callable[..., Any],
                float,
                float,
                list[tuple[int, int | None]],
            ]
            | None,
        ] = {}

        def _non_tensor_cache_key(val: Any) -> tuple[str, Any]:
            type_key = f"{type(val).__module__}.{type(val).__qualname__}"
            if isinstance(val, (bool, int, float, str, bytes, type(None))):
                return (type_key, val)
            if isinstance(val, tuple):
                return (type_key, tuple(_non_tensor_cache_key(item) for item in val))
            return (type_key, repr(val))

        def _prepare_stream_before_bracket() -> None:
            if eff_mode == TIMING_MODE_COLD_L2_GRAPH:
                _reset_persisting_l2_cache(torch_mod)
                cuda_sync()
                _flush_l2_cache_async(l2_flush_buf, torch_mod, stream=timing_stream)
            elif eff_mode == TIMING_MODE_HOT_L2_GRAPH:
                cuda_sync()
                if hot_lead_buf is not None:
                    _flush_l2_cache_async(hot_lead_buf, torch_mod, stream=timing_stream)
            else:
                cuda_sync()

        def _time_cuda(fn: Callable[..., Any], args: list[Any]) -> tuple[float, Any]:
            if eff_mode in (
                TIMING_MODE_COLD_L2_GRAPH,
                TIMING_MODE_HOT_L2_GRAPH,
                TIMING_MODE_GRAPH,
            ):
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
                            graph_cache[sig] = _capture_cuda_graph_entry(
                                torch_mod=torch_mod,
                                fn=fn,
                                args=args,
                                eff_mode=eff_mode,
                                eff_reps=eff_reps,
                                has_mutable_inputs=has_mutable_inputs,
                                explicit_mutable_indices=explicit_mutable_indices,
                                check_empty_graph=check_empty_graph,
                                graph_cls=graph_cls,
                                graph_ctx=graph_ctx,
                                cuda_sync=cuda_sync,
                                stream_ctx=_stream_ctx,
                                record_event=_record_event,
                                rec_start=rec_start,
                                rec_end=rec_end,
                                sync_end=sync_end,
                                elapsed_fn=elapsed_fn,
                                end_ev=end_ev,
                                perf_counter=perf_counter,
                                timing_stream=timing_stream,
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
                            bound_tokens,
                        ) = cached
                        # Copy on the caller's stream so src writes on stream 0 are ordered
                        # before dst.copy_(src); _prepare_stream_before_bracket() then calls
                        # cuda_sync() before timing_stream runs L2 flush or graph replay.
                        _sync_static_args_for_replay(
                            static_args,
                            args,
                            bound_tokens,
                            has_mutable_inputs=has_mutable_inputs,
                            explicit_mutable_indices=explicit_mutable_indices,
                        )
                        _prepare_stream_before_bracket()
                        t_host0 = perf_counter()
                        with _stream_ctx():
                            _record_event(rec_start)
                            g.replay()
                            _record_event(rec_end)
                        host_enqueue_ms = (perf_counter() - t_host0) * 1000.0
                        sync_end()
                        elapsed_ms = float(elapsed_fn(end_ev)) / float(eff_reps)
                        if check_empty_graph:
                            _check_empty_graph_replay_plausibility(
                                elapsed_ms=elapsed_ms,
                                eager_probe_ms=eager_probe_ms,
                                eager_host_bound_ratio=eager_host_bound_ratio,
                            )
                        _time_cuda.last_host_enqueue_ms = host_enqueue_ms / float(  # type: ignore[attr-defined]
                            eff_reps
                        )
                        return elapsed_ms, static_out

            _prepare_stream_before_bracket()
            t_host0 = perf_counter()
            with _stream_ctx():
                _record_event(rec_start)
                out = fn(*args)
                _record_event(rec_end)
            host_enqueue_ms = (perf_counter() - t_host0) * 1000.0
            sync_end()
            _time_cuda.last_host_enqueue_ms = host_enqueue_ms  # type: ignore[attr-defined]
            return float(elapsed_fn(end_ev)), out

        _time_cuda.last_host_enqueue_ms = 0.0  # type: ignore[attr-defined]
        _time_cuda.clear_cache = graph_cache.clear  # type: ignore[attr-defined]
        _time_cuda._graph_cache = graph_cache  # type: ignore[attr-defined]
        _time_cuda._timing_stream = timing_stream  # type: ignore[attr-defined]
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
    _time_cpu.clear_cache = lambda: None  # type: ignore[attr-defined]
    return _time_cpu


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
            quantized_inputs=False,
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
    scale_atol_by_rms: bool = DEFAULT_SCALE_ATOL_BY_RMS,
    max_rel_l2: float | None = DEFAULT_MAX_REL_L2,
    capture_unit: Mapping[str, Any] | Any | None = None,
    launch_table: Any | None = None,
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
            nc_cand = _run_with_guard_row_canary(
                torch_mod,
                cand_fn,
                list(non_contiguous_inputs),
                cuda_sync=cuda_sync,
                label="graph_parity:non_contiguous",
            )
            nc_ref, nc_exp_dt = _evaluate_reference_fp32(
                torch_mod,
                ref_fn,
                list(non_contiguous_inputs),
                cuda_sync,
                capture_unit=capture_unit,
                launch_table=launch_table,
            )
            nc_tier = resolve_verifier_precision_tier(
                non_contiguous_inputs,
                capture_unit=capture_unit,
                launch_table=launch_table,
                output_dtype=nc_exp_dt if isinstance(nc_exp_dt, str) else None,
            )
            nc_ok, nc_abs, nc_rel = _compare_outputs(
                _detach_to_cpu(nc_cand),
                _detach_to_cpu(nc_ref),
                op_family=op_family,
                atol=atol,
                rtol=rtol,
                expected_dtypes=nc_exp_dt,
                precision_tier=nc_tier,
                scale_atol_by_rms=scale_atol_by_rms,
                max_rel_l2=max_rel_l2,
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

        # Warm up every distinct buffer outside graph capture and snapshot initial references
        # for stale-replay distance checks.
        warm_outs: list[list[Any]] = []
        prev_refs: dict[tuple[int, int], Any] = {}
        for bk_idx, bk_sets in enumerate(static_buckets):
            bk_warm: list[Any] = []
            for buf_idx, buf in enumerate(bk_sets):
                bk_warm.append(cand_fn(*buf))
                init_ref_out, _ = _evaluate_reference_fp32(
                    torch_mod, ref_fn, list(buf), cuda_sync
                )
                prev_refs[(bk_idx, buf_idx)] = _detach_to_cpu(init_ref_out)
            warm_outs.append(bk_warm)
        if callable(cuda_sync):
            cuda_sync()

        pool_fn = getattr(cuda_mod, "graph_pool_handle", None)
        shared_pool = pool_fn() if callable(pool_fn) else None

        graphs: list[list[Any]] = []
        static_outs: list[list[Any]] = []
        static_guards: list[list[list[tuple[str, Any, int, tuple[str, Any]]]]] = []
        for bk_idx, bk_sets in enumerate(static_buckets):
            bk_graphs: list[Any] = []
            bk_outs: list[Any] = []
            bk_guards: list[list[tuple[str, Any, int, tuple[str, Any]]]] = []
            for buf_idx, buf in enumerate(bk_sets):
                out_kwargs, guards = _extract_guardable_output_kwargs(
                    cand_fn, warm_outs[bk_idx][buf_idx], buf, torch_mod
                )
                g = graph_cls()
                ctx = (
                    graph_ctx(g, pool=shared_pool)
                    if shared_pool is not None
                    else graph_ctx(g)
                )
                with ctx:
                    bk_outs.append(
                        cand_fn(*buf, **out_kwargs) if out_kwargs else cand_fn(*buf)
                    )
                bk_graphs.append(g)
                bk_guards.append(guards)
            graphs.append(bk_graphs)
            static_outs.append(bk_outs)
            static_guards.append(bk_guards)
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
                    for _g_name, backing, _valid_rows, poison_spec in static_guards[
                        bk_idx
                    ][buf_idx]:
                        _repoison_guard_row_backing(backing, poison_spec)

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
                for g_name, backing, valid_rows, poison_spec in static_guards[bk_idx][
                    buf_idx
                ]:
                    _check_guard_row_canary(
                        backing,
                        valid_rows,
                        poison_spec,
                        torch_mod,
                        label=(
                            f"graph bucket={bk_idx} buffer={buf_idx} round={r_idx} "
                            f"out={g_name}"
                        ),
                    )
                replayed_out = _clone_output_tree(
                    torch_mod, static_outs[bk_idx][buf_idx]
                )
                round_inputs = list(mutated_rounds[bk_idx][buf_idx][r_idx])
                ref_out, exp_dt = _evaluate_reference_fp32(
                    torch_mod,
                    ref_fn,
                    round_inputs,
                    cuda_sync,
                    capture_unit=capture_unit,
                    launch_table=launch_table,
                )
                replayed_cpu = _detach_to_cpu(replayed_out)
                ref_cpu = _detach_to_cpu(ref_out)
                prev_ref_cpu = prev_refs.get((bk_idx, buf_idx))
                if prev_ref_cpu is not None:
                    stale_ok, stale_reason = _check_stale_replay_distance(
                        replayed_cpu,
                        ref_cpu,
                        prev_ref_cpu,
                        label=f"bucket={bk_idx} buffer={buf_idx} round={r_idx}",
                        atol=atol,
                        rtol=rtol,
                        scale_atol_by_rms=scale_atol_by_rms,
                    )
                    if not stale_ok:
                        return {
                            "passed": False,
                            "reason": stale_reason,
                            "buckets": num_buckets,
                            "buffers_per_bucket": min_bufs,
                            "rounds": num_rounds,
                            "zero_token_ok": zero_token_ok,
                            "non_contiguous_ok": non_contiguous_ok,
                        }
                prev_refs[(bk_idx, buf_idx)] = ref_cpu
                round_tier = resolve_verifier_precision_tier(
                    round_inputs,
                    capture_unit=capture_unit,
                    launch_table=launch_table,
                    output_dtype=exp_dt if isinstance(exp_dt, str) else None,
                )
                ok, max_abs, max_rel = _compare_outputs(
                    replayed_cpu,
                    ref_cpu,
                    op_family=op_family,
                    atol=atol,
                    rtol=rtol,
                    expected_dtypes=exp_dt,
                    precision_tier=round_tier,
                    scale_atol_by_rms=scale_atol_by_rms,
                    max_rel_l2=max_rel_l2,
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


def _extract_output_shape_specs_and_const_axes(
    definition: Mapping[str, Any] | None,
    *,
    abi_outputs: Sequence[Any] | None = None,
) -> tuple[tuple[tuple[int | str, ...], ...], dict[str, int]]:
    """Extract declarative output shape specs and const axes from a definition/capture_unit."""
    if not isinstance(definition, Mapping):
        return (), {}
    const_axes: dict[str, int] = {}
    raw_const = definition.get("constAxes")
    if isinstance(raw_const, Mapping):
        for k, v in raw_const.items():
            if isinstance(v, int) and not isinstance(v, bool) and v >= 0:
                const_axes[str(k)] = v
    raw_axes = definition.get("axes")
    if isinstance(raw_axes, Mapping):
        for k, spec in raw_axes.items():
            if (
                isinstance(spec, Mapping)
                and str(spec.get("type") or "").strip().lower() == "const"
            ):
                val = spec.get("value")
                if isinstance(val, int) and not isinstance(val, bool) and val >= 0:
                    const_axes.setdefault(str(k), val)
    out_specs = _extract_aligned_output_shape_specs(
        definition.get("outputs"), abi_outputs=abi_outputs
    )
    return out_specs, const_axes


def _load_device_aot_callable(
    *,
    device_binary_path: Path,
    launch_table_path: Path,
    op_family: str,
    max_workspace_bytes: int,
    torch_mod: Any,
    backend: DriverBackend | None = None,
    definition: Mapping[str, Any] | None = None,
    capture_unit: Mapping[str, Any] | None = None,
    launch_contract: DeviceAotLaunchContract | Mapping[str, Any] | None = None,
) -> Callable[..., Any]:
    """Load a verified pure-device AOT kernel through the trusted ``DeviceLauncher``."""
    lt = LaunchTable.from_json(
        launch_table_path.read_text(encoding="utf-8"),
        max_workspace_cap=max_workspace_bytes,
    )
    validated_contract: DeviceAotLaunchContract | None = (
        validate_device_aot_launch_contract(
            launch_contract,
            abi_outputs=lt.abi_binding.outputs,
        )
        if launch_contract is not None
        else None
    )
    out_shape_specs, const_axes = _extract_output_shape_specs_and_const_axes(
        definition, abi_outputs=lt.abi_binding.outputs
    )
    if capture_unit is not None:
        cu_specs, cu_const_axes = _extract_output_shape_specs_and_const_axes(
            capture_unit, abi_outputs=lt.abi_binding.outputs
        )
        if cu_specs:
            n_specs = max(len(cu_specs), len(out_shape_specs))
            out_shape_specs = tuple(
                (cu_specs[i] if i < len(cu_specs) else ())
                or (out_shape_specs[i] if i < len(out_shape_specs) else ())
                for i in range(n_specs)
            )
        for k, v in cu_const_axes.items():
            if k in const_axes and const_axes[k] != v:
                raise ValueError(
                    f"conflicting const axis {k!r}: definition={const_axes[k]!r} "
                    f"capture_unit={v!r}"
                )
            const_axes.setdefault(k, v)
        ep_masked_zero_output = (
            False
            if validated_contract is not None
            else is_ep_masked_moe_grouped_gemm(
                op_family,
                capture_unit,
                const_axes=cu_const_axes,
            )
        )
    else:
        ep_masked_zero_output = (
            False
            if validated_contract is not None
            else is_ep_masked_moe_grouped_gemm(
                op_family,
                definition,
                const_axes=const_axes,
            )
        )
    override = DeviceAotKernelOverride(
        local_kernel_key=f"verify:{op_family}",
        op_family=op_family,
        definition=op_family,
        library_path=device_binary_path,
        entrypoint="run",
        const_axes=const_axes,
        device_binary_path=device_binary_path,
        launch_table_path=launch_table_path,
        launch_table=lt,
        source_dsl=lt.source_dsl,
        max_workspace_bytes=lt.max_workspace_bytes,
        min_driver_version=lt.min_driver_version,
        toolkit_version=lt.toolkit_version,
        max_workspace_cap=max_workspace_bytes,
        output_shape_specs=out_shape_specs,
        ep_masked_zero_output=ep_masked_zero_output,
        launch_contract=validated_contract,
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
    is_rocm: bool = False,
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
    base_ipc_allowance_ms = max(5.0, ping_ms * 4.0)
    ipc_allowance_ms = (
        base_ipc_allowance_ms + float(bench_iters) * ROCM_PER_ITER_SYNC_ALLOWANCE_MS
        if is_rocm
        else base_ipc_allowance_ms
    )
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


def _run_dual_hot_l2_bench_for_workload(
    *,
    wl_idx: int,
    bench_in_paths: Sequence[Path],
    bench_iters: int,
    ping_ms: float,
    is_rocm: bool,
    cuda_sync: Callable[[], Any] | None,
    perf_counter: Callable[[], float],
    rpc: Callable[[dict[str, Any]], dict[str, Any]],
    prepare_hot_ref_bench: Callable[[int], list[float]],
) -> tuple[list[float], list[float]]:
    """Run paired Parent + Child hot_l2_graph timing on an eligible workload bucket."""
    wl_hot_ref = [float(x) for x in prepare_hot_ref_bench(wl_idx)]
    parsed_hot_cand: list[float] | None = None
    succeeded = False
    try:
        for attempt in range(2):
            rpc(
                {
                    "op": "prepare_bench",
                    "workload": wl_idx,
                    "input_paths": [str(p) for p in bench_in_paths],
                    "capture_iter": 0,
                    "mode": TIMING_MODE_HOT_L2_GRAPH,
                }
            )
            if callable(cuda_sync):
                cuda_sync()
            t_cal0 = perf_counter()
            rpc(
                {
                    "op": "calibrate_overhead",
                    "workload": wl_idx,
                    "iters": bench_iters,
                    "mode": TIMING_MODE_HOT_L2_GRAPH,
                    "mutable": False,
                }
            )
            if callable(cuda_sync):
                cuda_sync()
            hot_overhead_ms = max(0.0, (perf_counter() - t_cal0) * 1000.0)

            if callable(cuda_sync):
                cuda_sync()
            t_hot0 = perf_counter()
            hot_resp = rpc(
                {
                    "op": "bench",
                    "workload": wl_idx,
                    "iters": bench_iters,
                    "capture_iter": -1,
                    "mode": TIMING_MODE_HOT_L2_GRAPH,
                    "graph_reps": AMORTIZED_HOT_GRAPH_REPS,
                    "mutable": False,
                }
            )
            if callable(cuda_sync):
                cuda_sync()
            hot_wall_ms = (perf_counter() - t_hot0) * 1000.0
            parsed_samples, _hot_host, should_retry = _validate_child_bench_response(
                hot_resp,
                bench_iters=bench_iters,
                expected_mode=TIMING_MODE_HOT_L2_GRAPH,
                expected_graph_reps=AMORTIZED_HOT_GRAPH_REPS,
                parent_wall_ms=hot_wall_ms,
                overhead_ms=hot_overhead_ms,
                ping_ms=ping_ms,
                attempt=attempt,
                is_rocm=is_rocm,
            )
            if should_retry:
                continue
            parsed_hot_cand = parsed_samples
            break
        if parsed_hot_cand is None:
            raise RuntimeError(
                "RUNTIME_ERROR: candidate hot_l2_graph benchmark failed without samples"
            )
        succeeded = True
        return wl_hot_ref, parsed_hot_cand
    finally:
        if succeeded:
            rpc({"op": "clear_timers"})
        else:
            with contextlib.suppress(Exception):
                rpc({"op": "clear_timers"})


def _run_child_warmup_and_clock_phase(
    *,
    num_workloads: int,
    warmup_iters: int,
    artifact_format: str,
    deadline: float,
    pre_ref_wakeup: Callable[[float], Any] | None,
    cuda_sync: Callable[[], Any] | None,
    prepare_warmup_step: Callable[[int, int], tuple[Path, Callable[[], None]]],
    rpc: Callable[[dict[str, Any]], dict[str, Any]],
) -> bool:
    """Run once-per-session Parent/Child clock wakeup and python_source pre-seccomp warmup."""
    if callable(pre_ref_wakeup):
        pre_ref_wakeup(deadline)
        if callable(cuda_sync):
            cuda_sync()
    rpc(
        {
            "op": "warmup_clock",
            "target_duration_ms": DEFAULT_GPU_CLOCK_WAKEUP_MS,
            "min_launches": DEFAULT_GPU_CLOCK_WAKEUP_MIN_LAUNCHES,
        }
    )
    if callable(cuda_sync):
        cuda_sync()

    prewarmed_python_workloads = (
        artifact_format == ARTIFACT_FORMAT_PYTHON_SOURCE
        and num_workloads > 1
        and warmup_iters > 0
    )
    if prewarmed_python_workloads:
        for pre_wl_idx in range(num_workloads):
            warm_in_path, run_ref_warm = prepare_warmup_step(pre_wl_idx, 0)
            run_ref_warm()
            rpc(
                {
                    "op": "warmup",
                    "workload": pre_wl_idx,
                    "input_path": str(warm_in_path),
                    "defer_seccomp_tighten": pre_wl_idx < num_workloads - 1,
                }
            )
    return prewarmed_python_workloads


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
    pre_ref_wakeup: Callable[[float], Any] | None = None,
    timeout_seconds: float = DEFAULT_SUBPROCESS_TIMEOUT_SECONDS,
    destination_passing_style: bool = False,
    op_family: str = "",
    out_dtype: str = "bfloat16",
    definition: dict[str, Any] | None = None,
    capture_unit: dict[str, Any] | None = None,
    launch_contract: Mapping[str, Any] | None = None,
    ordered_input_names: list[str] | None = None,
    artifact_format: str = ARTIFACT_FORMAT_PYTHON_SOURCE,
    device_binary_path: Path | None = None,
    launch_table_path: Path | None = None,
    max_workspace_bytes: int = DEFAULT_MAX_KERNEL_WORKSPACE_BYTES,
    graph_gate_spec: dict[str, Any] | None = None,
    is_rocm: bool = False,
    hot_l2_eligible_workloads: set[int] | None = None,
    prepare_hot_ref_bench: Callable[[int], list[float]] | None = None,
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
        if capture_unit is not None:
            init_payload["capture_unit"] = capture_unit
        if launch_contract is not None:
            init_payload["launch_contract"] = dict(launch_contract)

        init_resp = _rpc(init_payload)
        if init_resp.get("event") != "loaded":
            raise RuntimeError(
                "RUNTIME_ERROR: candidate subprocess failed initialization handshake"
            )

        ref_samples_by_wl: list[list[float]] = []
        cand_samples_by_wl: list[list[float]] = []
        ref_hot_samples_by_wl: list[list[float] | None] = []
        cand_hot_samples_by_wl: list[list[float] | None] = []
        host_samples_all: list[float] = []

        # Run GPU clock wakeup strictly once in Parent and once in Child before the
        # workload loop so Parent Context #1 never preempts Child Context #2 right before bench.
        prewarmed_python_workloads = _run_child_warmup_and_clock_phase(
            num_workloads=num_workloads,
            warmup_iters=warmup_iters,
            artifact_format=artifact_format,
            deadline=deadline,
            pre_ref_wakeup=pre_ref_wakeup,
            cuda_sync=cuda_sync,
            prepare_warmup_step=prepare_warmup_step,
            rpc=_rpc,
        )

        for wl_idx in range(num_workloads):
            start_w_iter = 1 if prewarmed_python_workloads else 0
            for w_iter in range(start_w_iter, warmup_iters):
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
            wl_hot_ref: list[float] | None = None
            wl_hot_cand: list[float] | None = None
            bench_out_path: Path | None = None
            last_bench_in_paths: list[Path] = []
            for attempt in range(2):
                capture_iter = secrets.randbelow(bench_iters)
                bench_in_paths, cur_bench_out_path, run_ref_bench_iter = (
                    prepare_bench_attempt(wl_idx, attempt, capture_iter)
                )
                last_bench_in_paths = list(bench_in_paths)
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
                        "capture_iter": capture_iter,
                    }
                )

                overhead_ms = 0.0
                if (
                    eff_mode in (TIMING_MODE_COLD_L2_GRAPH, TIMING_MODE_HOT_L2_GRAPH)
                    or is_mutable
                ):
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
                        is_rocm=is_rocm,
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

            # Dual-regime Hot-L2 (eff_reps=20) timing for eligible buckets (S_eff = min(S_cold, S_hot)).
            if (
                hot_l2_eligible_workloads
                and wl_idx in hot_l2_eligible_workloads
                and not is_mutable
                and eff_mode == TIMING_MODE_COLD_L2_GRAPH
                and last_bench_in_paths
                and callable(prepare_hot_ref_bench)
            ):
                wl_hot_ref, wl_hot_cand = _run_dual_hot_l2_bench_for_workload(
                    wl_idx=wl_idx,
                    bench_in_paths=last_bench_in_paths,
                    bench_iters=bench_iters,
                    ping_ms=ping_ms,
                    is_rocm=is_rocm,
                    cuda_sync=cuda_sync,
                    perf_counter=perf_counter,
                    rpc=_rpc,
                    prepare_hot_ref_bench=prepare_hot_ref_bench,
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
            ref_hot_samples_by_wl.append(wl_hot_ref)
            cand_hot_samples_by_wl.append(wl_hot_cand)
            host_samples_all.extend(wl_host)

            if on_workload_complete is not None:
                on_workload_complete(wl_idx)

        if graph_gate_spec is not None:
            _rpc({"op": "graph_gate", **graph_gate_spec})

        if telemetry_out is not None:
            telemetry_out["host_enqueue_ms"] = host_samples_all
            telemetry_out["measurement_mode"] = eff_mode
            if any(x is not None for x in ref_hot_samples_by_wl) and any(
                x is not None for x in cand_hot_samples_by_wl
            ):
                telemetry_out["ref_hot_samples_by_wl"] = ref_hot_samples_by_wl
                telemetry_out["cand_hot_samples_by_wl"] = cand_hot_samples_by_wl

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


def _validate_destination_passing_style(dps: bool) -> None:
    """Enforce return-value style for CaptureUnit candidate verification."""
    if dps:
        raise ValueError(
            "destination_passing_style=True is unsupported; CaptureUnit kernels must use return-value style"
        )


def _evaluate_reference_fp32(
    torch_mod: Any,
    ref_fn: Callable[..., Any],
    inputs: list[Any],
    cuda_sync: Callable[[], Any] | None,
    *,
    capture_unit: Mapping[str, Any] | Any | None = None,
    launch_table: Any | None = None,
) -> tuple[Any, Any]:
    orig_out = ref_fn(*_clone_tensors(torch_mod, inputs))
    if callable(cuda_sync):
        cuda_sync()
    expected_dtypes = _extract_dtype_tree(orig_out)

    # Quantized ops pair low-bit weights/activations with scales and kernel flags;
    # upcasting tensors to FP32 breaks quantized contracts and can fail JIT compilation.
    if _should_skip_fp32_ref_upcast(
        inputs, capture_unit=capture_unit, launch_table=launch_table
    ):
        return orig_out, expected_dtypes
    if not any(
        _canonical_dtype_name(getattr(item, "dtype", None))
        in _UPCASTABLE_HALF_FLOAT_DTYPE_NAMES
        for item in inputs
    ):
        return orig_out, expected_dtypes

    try:
        fp32_inputs = _upcast_float_inputs_to_fp32(torch_mod, inputs)
        fp32_out = ref_fn(*fp32_inputs)
        if callable(cuda_sync):
            cuda_sync()
        return fp32_out, expected_dtypes
    except Exception as exc:
        LOGGER.debug(
            "FP32 reference refinement failed (%s: %s); falling back to original-dtype reference",
            type(exc).__name__,
            exc,
        )
        return orig_out, expected_dtypes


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
    graph_non_contig_check: tuple[Path, list[Any] | SeededInputRecipe] | None,
    graph_replay_checks: Sequence[
        tuple[Path, list[Any] | SeededInputRecipe, str]
        | tuple[Path, list[Any] | SeededInputRecipe, str, tuple[int, int] | str]
    ],
    materialize_input: Callable[[list[Any] | SeededInputRecipe], list[Any]]
    | None = None,
    graph_replay_init_refs: Mapping[
        tuple[int, int] | str, list[Any] | SeededInputRecipe
    ]
    | None = None,
    capture_unit: Mapping[str, Any] | Any | None = None,
    launch_table: Any | None = None,
    fp32_ref_fn: Callable[..., Any] | None = None,
) -> tuple[bool, float, float, dict[str, Any]]:
    """Verify device_aot multi-buffer CUDA Graph gate outputs in the trusted parent."""
    graph_ok = True
    graph_reason = "ok"
    max_abs = 0.0
    max_rel = 0.0

    def _mat(ref: list[Any] | SeededInputRecipe) -> list[Any]:
        if isinstance(ref, SeededInputRecipe):
            if materialize_input is None:
                raise RuntimeError("Missing materializer for SeededInputRecipe")
            return materialize_input(ref)
        return ref

    zero_token_ok = True
    if graph_zero_token_out_path is not None:
        try:
            z_cand_out = _load_tensor_payload(
                torch_mod,
                graph_zero_token_out_path,
                expected_dir=io_dir,
                device="cpu",
                allow_recipe=False,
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
        nc_out_path, nc_in_ref = graph_non_contig_check
        nc_in_tensors = _mat(nc_in_ref)
        ref_out, exp_dt = _evaluate_reference_fp32(
            torch_mod,
            ref_fn,
            nc_in_tensors,
            cuda_sync,
            capture_unit=capture_unit,
            launch_table=launch_table,
        )
        nc_tier = resolve_verifier_precision_tier(
            nc_in_tensors,
            capture_unit=capture_unit,
            launch_table=launch_table,
            output_dtype=exp_dt if isinstance(exp_dt, str) else None,
        )
        nc_fp32_cpu: Any = None
        if nc_tier.requires_dual_reference and callable(fp32_ref_fn):
            nc_fp32_raw = fp32_ref_fn(*_clone_tensors(torch_mod, nc_in_tensors))
            if callable(cuda_sync):
                cuda_sync()
            nc_fp32_cpu = _detach_to_cpu(nc_fp32_raw)
        cand_out = _load_tensor_payload(
            torch_mod,
            nc_out_path,
            expected_dir=io_dir,
            device="cpu",
            allow_recipe=False,
        )
        if nc_fp32_cpu is not None:
            nc_blocks = _estimate_num_quant_blocks(
                nc_in_tensors,
                cand_out,
                capture_unit=capture_unit,
                launch_table=launch_table,
            )
            nc_ok, nc_abs, nc_rel, nc_errs = _tensor_compare_outputs_dual_reference(
                cand_out,
                _detach_to_cpu(ref_out),
                nc_fp32_cpu,
                precision_tier=nc_tier,
                num_quant_blocks=nc_blocks,
                output_dtype=exp_dt if isinstance(exp_dt, str) else None,
                scale_atol_by_rms=thresholds.scale_atol_by_rms,
            )
            del nc_in_tensors
        else:
            del nc_in_tensors
            nc_errs = []
            nc_ok, nc_abs, nc_rel = _compare_outputs(
                cand_out,
                _detach_to_cpu(ref_out),
                op_family=op_family,
                atol=thresholds.atol,
                rtol=thresholds.rtol,
                expected_dtypes=exp_dt,
                precision_tier=nc_tier,
                scale_atol_by_rms=thresholds.scale_atol_by_rms,
                max_rel_l2=thresholds.max_rel_l2,
            )
        max_abs = max(max_abs, nc_abs)
        max_rel = max(max_rel, nc_rel)
        if not nc_ok and graph_ok:
            graph_ok = False
            detail_msg = (
                "; ".join(nc_errs) if nc_errs else f"max_abs={nc_abs}, max_rel={nc_rel}"
            )
            graph_reason = f"Non-contiguous strided view parity failed ({detail_msg})"

    prev_ref_by_slot: dict[tuple[int, int] | str, Any] = {}
    if graph_replay_init_refs:
        for init_slot_key, init_in_ref in graph_replay_init_refs.items():
            init_in = _mat(init_in_ref)
            init_ref_out, _ = _evaluate_reference_fp32(
                torch_mod,
                ref_fn,
                init_in,
                cuda_sync,
                capture_unit=capture_unit,
                launch_table=launch_table,
            )
            del init_in
            prev_ref_by_slot[init_slot_key] = _detach_to_cpu(init_ref_out)

    for replay_entry in graph_replay_checks:
        if len(replay_entry) == 4:
            rep_out_path, rep_in_ref, label, slot_key = replay_entry
        else:
            rep_out_path, rep_in_ref, label = replay_entry
            slot_key = None
        rep_in = _mat(rep_in_ref)
        ref_out, exp_dt = _evaluate_reference_fp32(
            torch_mod,
            ref_fn,
            rep_in,
            cuda_sync,
            capture_unit=capture_unit,
            launch_table=launch_table,
        )
        rep_tier = resolve_verifier_precision_tier(
            rep_in,
            capture_unit=capture_unit,
            launch_table=launch_table,
            output_dtype=exp_dt if isinstance(exp_dt, str) else None,
        )
        rep_fp32_cpu: Any = None
        if rep_tier.requires_dual_reference and callable(fp32_ref_fn):
            rep_fp32_raw = fp32_ref_fn(*_clone_tensors(torch_mod, rep_in))
            if callable(cuda_sync):
                cuda_sync()
            rep_fp32_cpu = _detach_to_cpu(rep_fp32_raw)
        ref_cpu = _detach_to_cpu(ref_out)
        cand_out = _load_tensor_payload(
            torch_mod,
            rep_out_path,
            expected_dir=io_dir,
            device="cpu",
            allow_recipe=False,
        )
        if slot_key is not None:
            prev_ref_cpu = prev_ref_by_slot.get(slot_key)
            if prev_ref_cpu is not None:
                stale_ok, stale_reason = _check_stale_replay_distance(
                    cand_out,
                    ref_cpu,
                    prev_ref_cpu,
                    label=label,
                    atol=thresholds.atol,
                    rtol=thresholds.rtol,
                    scale_atol_by_rms=thresholds.scale_atol_by_rms,
                )
                if not stale_ok and graph_ok:
                    graph_ok = False
                    graph_reason = (
                        stale_reason
                        if "device error" in stale_reason.lower()
                        else f"Multi-buffer CUDA Graph replay parity failed ({stale_reason})"
                    )
            prev_ref_by_slot[slot_key] = ref_cpu
        if rep_fp32_cpu is not None:
            rep_blocks = _estimate_num_quant_blocks(
                rep_in,
                cand_out,
                capture_unit=capture_unit,
                launch_table=launch_table,
            )
            r_ok, r_abs, r_rel, r_errs = _tensor_compare_outputs_dual_reference(
                cand_out,
                ref_cpu,
                rep_fp32_cpu,
                precision_tier=rep_tier,
                num_quant_blocks=rep_blocks,
                output_dtype=exp_dt if isinstance(exp_dt, str) else None,
                scale_atol_by_rms=thresholds.scale_atol_by_rms,
            )
            del rep_in
        else:
            del rep_in
            r_errs = []
            r_ok, r_abs, r_rel = _compare_outputs(
                cand_out,
                ref_cpu,
                op_family=op_family,
                atol=thresholds.atol,
                rtol=thresholds.rtol,
                expected_dtypes=exp_dt,
                precision_tier=rep_tier,
                scale_atol_by_rms=thresholds.scale_atol_by_rms,
                max_rel_l2=thresholds.max_rel_l2,
            )
        max_abs = max(max_abs, r_abs)
        max_rel = max(max_rel, r_rel)
        if not r_ok and graph_ok:
            graph_ok = False
            detail_msg = (
                "; ".join(r_errs) if r_errs else f"max_abs={r_abs}, max_rel={r_rel}"
            )
            graph_reason = (
                f"Multi-buffer CUDA Graph replay parity failed (possible stale pointer) "
                f"at {label} ({detail_msg})"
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


def resolve_callable_baseline_source(ref_fn: Callable[..., Any]) -> tuple[str, str]:
    """Read optional __gpustack_baseline_source__ / __gpustack_baseline_detail__ from plugin stock callable."""
    raw_source = getattr(ref_fn, "__gpustack_baseline_source__", None)
    raw_detail = getattr(ref_fn, "__gpustack_baseline_detail__", "")
    detail = str(raw_detail).strip()[:256] if isinstance(raw_detail, str) else ""
    if raw_source is None or (isinstance(raw_source, str) and not raw_source.strip()):
        return BASELINE_SOURCE_PLUGIN_STOCK_REPLAY, detail
    if not isinstance(raw_source, str):
        raise ValueError(
            f"Invalid __gpustack_baseline_source__: expected string, got {type(raw_source).__name__}"
        )
    norm = raw_source.strip()
    if norm in (BASELINE_SOURCE_ENGINE_NATIVE, BASELINE_SOURCE_PYTORCH_FALLBACK):
        return norm, detail
    raise ValueError(
        f"Invalid __gpustack_baseline_source__ {raw_source!r}: expected "
        f"{BASELINE_SOURCE_ENGINE_NATIVE!r} or {BASELINE_SOURCE_PYTORCH_FALLBACK!r}"
    )


def _resolve_require_engine_native_baseline(override: bool | None = None) -> bool:
    if override is not None:
        return bool(override)
    raw = os.environ.get(ENV_FORGE_REQUIRE_ENGINE_NATIVE_BASELINE, "").strip().lower()
    return raw in ("1", "true", "yes", "on")


def enforce_baseline_honesty(
    local_kernel_key: str,
    baseline_source: str,
    baseline_detail: str = "",
    *,
    require_engine_native: bool = False,
) -> None:
    """Fail closed when a stock baseline uses pytorch_fallback or lacks engine_native attestation."""
    if baseline_source == BASELINE_SOURCE_PYTORCH_FALLBACK:
        detail_clause = f" ({baseline_detail})" if baseline_detail else ""
        raise ValueError(
            f"PYTORCH_FALLBACK_BASELINE_REJECTED: stock baseline for {local_kernel_key} "
            f"used pytorch_fallback{detail_clause}; engine_native baseline is required"
        )
    if require_engine_native and baseline_source != BASELINE_SOURCE_ENGINE_NATIVE:
        raise ValueError(
            f"PYTORCH_FALLBACK_BASELINE_REJECTED: plugin.build_stock_callable for {local_kernel_key} "
            f"did not attest __gpustack_baseline_source__='engine_native' (got {baseline_source!r})"
        )


def _resolve_eval_reference_and_out_dtype(
    torch_mod: Any,
    op_family: str,
    definition: dict[str, Any],
    *,
    capture_unit: dict[str, Any] | None,
    engine_plugin: LoadedEnginePlugin | None,
) -> tuple[Callable[..., Any], str]:
    del torch_mod, definition
    if engine_plugin is None:
        raise ValueError(
            f"ENGINE_PLUGIN_REQUIRED: verification for opFamily {op_family!r} requires an active ForgeEnginePlugin/v1"
        )
    if capture_unit is None:
        raise ValueError(
            f"CAPTURE_UNIT_MISSING: verification for opFamily {op_family!r} requires a validated CaptureUnit"
        )
    ref_fn = engine_plugin.build_stock_callable(capture_unit)
    if not callable(ref_fn):
        raise TypeError("plugin.build_stock_callable must return a callable")
    return ref_fn, _capture_unit_first_output_dtype(capture_unit)


def _validate_entry_op_and_capture_unit(
    *,
    raw_key: str,
    parsed_key: dict[str, Any],
    entry: dict[str, Any],
    capture_units: Mapping[str, dict[str, Any]],
    active_plugin: LoadedEnginePlugin | None,
    require_plugin: bool = True,
) -> tuple[bool, dict[str, Any] | None]:
    op_fam = parsed_key["op_family"]
    if is_excluded_operator(op_fam):
        raise ValueError(f"Excluded opFamily: {op_fam}")

    entry_capture_unit = capture_units.get(raw_key)
    is_capture_op = op_fam in CAPTURE_UNIT_OP_FAMILIES or entry_capture_unit is not None

    if require_plugin:
        if active_plugin is None:
            raise ValueError(
                f"ENGINE_PLUGIN_REQUIRED: opFamily {op_fam!r} requires an active ForgeEnginePlugin/v1"
            )
        if entry_capture_unit is None:
            raise ValueError(
                f"CAPTURE_UNIT_MISSING: CaptureUnit for localKernelKey {raw_key!r} not found in forge input"
            )
    elif op_fam in CAPTURE_UNIT_OP_FAMILIES:
        if entry_capture_unit is None:
            raise ValueError(
                f"CAPTURE_UNIT_MISSING: CaptureUnit for localKernelKey {raw_key!r} not found in forge input"
            )
        if active_plugin is None:
            raise ValueError(
                f"ENGINE_PLUGIN_REQUIRED: opFamily {op_fam!r} requires an active ForgeEnginePlugin/v1"
            )

    if entry_capture_unit is not None:
        cu_kind = str(entry_capture_unit.get("kind") or "")
        if op_fam == "fx_subgraph":
            if cu_kind != "fx_subgraph":
                raise ValueError(
                    f"CaptureUnit kind {cu_kind!r} does not match opFamily {op_fam!r}"
                )
        elif cu_kind != "custom_op":
            raise ValueError(
                f"CaptureUnit kind {cu_kind!r} does not match single-op opFamily {op_fam!r} (expected 'custom_op')"
            )

    raw_ir_hash = entry.get("irHash16")
    if raw_ir_hash not in (None, "") and (
        not isinstance(raw_ir_hash, str)
        or not _IR_HASH16_RE.fullmatch(raw_ir_hash.strip())
    ):
        raise ValueError(
            f"Entry irHash16 {raw_ir_hash!r} must be 16 lowercase hex characters"
        )
    return is_capture_op, entry_capture_unit


_DEVICE_AOT_TOKEN_AXIS_ALIASES: tuple[str, ...] = (
    "num_tokens",
    "tokens",
    "batch_size",
    "batch",
    "bs",
    "num_decode_tokens",
    "token_count",
    "total_tokens",
    "m",
    "t",
)
_DEVICE_AOT_TOKEN_AXIS_ALIAS_SET: frozenset[str] = frozenset(
    _DEVICE_AOT_TOKEN_AXIS_ALIASES
)


def _coerce_workload_axis_int(raw: Any) -> int | None:
    """Coerce an integer-valued workload axis (int, integral float, or int string) to int."""
    if isinstance(raw, bool):
        return None
    if isinstance(raw, int):
        return int(raw)
    if isinstance(raw, float):
        if math.isfinite(raw) and raw.is_integer():
            return int(raw)
        return None
    if isinstance(raw, str):
        trimmed = raw.strip()
        if not trimmed:
            return None
        try:
            return int(trimmed)
        except ValueError:
            return None
    return None


def _resolve_workload_axis_entry(
    axes: Mapping[str, Any] | None,
    primary_axis: str,
) -> tuple[str | None, int | None]:
    """Resolve ``(key, int_value)`` for ``primary_axis`` in a workload axes mapping.

    Matches exact ``primary_axis`` first, then case-insensitive key match, and
    finally standard token-axis aliases when ``primary_axis`` is a token axis.
    """
    if not isinstance(axes, Mapping):
        return None, None
    if primary_axis in axes:
        raw = axes[primary_axis]
        coerced = _coerce_workload_axis_int(raw)
        if coerced is not None:
            return primary_axis, coerced
        if raw is not None:
            return None, None

    primary_lower = primary_axis.strip().lower()
    lower_entries: dict[str, tuple[str, int]] = {}
    for k, v in axes.items():
        if not isinstance(k, str):
            continue
        k_lower = k.strip().lower()
        coerced = _coerce_workload_axis_int(v)
        if coerced is not None:
            lower_entries.setdefault(k_lower, (k, coerced))
        elif k_lower == primary_lower and v is not None:
            return None, None

    if primary_lower in lower_entries:
        return lower_entries[primary_lower]

    if primary_lower in _DEVICE_AOT_TOKEN_AXIS_ALIAS_SET:
        for alias in _DEVICE_AOT_TOKEN_AXIS_ALIASES:
            if alias in lower_entries:
                return lower_entries[alias]
    return None, None


_MAX_COVERED_TOKEN_RANGES = 64


def _validate_covered_token_range_pairs(
    raw_pairs: Sequence[tuple[Any, Any]],
) -> list[tuple[int, int | None]]:
    """Validate normalized ``(min_inclusive, max_inclusive)`` token-range pairs."""
    if not raw_pairs or len(raw_pairs) > _MAX_COVERED_TOKEN_RANGES:
        raise ValueError(
            f"coveredTokenRanges must be a non-empty list of at most {_MAX_COVERED_TOKEN_RANGES} intervals"
        )
    parsed: list[tuple[int, int | None]] = []
    prev_max: int | None = None
    for idx, (raw_min, raw_hi) in enumerate(raw_pairs):
        if isinstance(raw_min, bool) or not isinstance(raw_min, int) or raw_min < 1:
            raise ValueError(
                f"coveredTokenRanges[{idx}].minInclusive must be an integer >= 1"
            )
        hi_val: int | None
        if raw_hi is None:
            hi_val = None
        elif (
            isinstance(raw_hi, bool) or not isinstance(raw_hi, int) or raw_hi < raw_min
        ):
            raise ValueError(
                f"coveredTokenRanges[{idx}].maxInclusive must be null or integer >= minInclusive"
            )
        else:
            hi_val = raw_hi
        if idx > 0 and (prev_max is None or raw_min <= prev_max):
            raise ValueError(
                f"coveredTokenRanges[{idx}] overlaps or is not strictly sorted after previous interval"
            )
        parsed.append((raw_min, hi_val))
        prev_max = hi_val
    return parsed


def _extract_entry_covered_token_ranges(
    entry: Mapping[str, Any],
) -> list[tuple[int, int | None]] | None:
    """Validate optional ``coveredTokenRanges`` / ``maxApplicableTokens`` on a manifest entry."""
    has_ranges = (
        "coveredTokenRanges" in entry and entry.get("coveredTokenRanges") is not None
    )
    has_max = (
        "maxApplicableTokens" in entry and entry.get("maxApplicableTokens") is not None
    )
    if not has_ranges and not has_max:
        return None

    parsed_ranges: list[tuple[int, int | None]] = []
    if has_ranges:
        raw_ranges = entry.get("coveredTokenRanges")
        if not isinstance(raw_ranges, list):
            raise ValueError(
                f"coveredTokenRanges must be a non-empty list of at most {_MAX_COVERED_TOKEN_RANGES} intervals"
            )
        raw_pairs: list[tuple[Any, Any]] = []
        for idx, item in enumerate(raw_ranges):
            if not isinstance(item, Mapping):
                raise ValueError(f"coveredTokenRanges[{idx}] must be an object")
            raw_pairs.append((item.get("minInclusive"), item.get("maxInclusive")))
        parsed_ranges = _validate_covered_token_range_pairs(raw_pairs)

    if has_max:
        raw_max = entry.get("maxApplicableTokens")
        if isinstance(raw_max, bool) or not isinstance(raw_max, int) or raw_max < 1:
            raise ValueError("maxApplicableTokens must be an integer >= 1")
        if parsed_ranges:
            last_max = parsed_ranges[-1][1]
            if last_max is None or last_max != raw_max:
                raise ValueError(
                    f"maxApplicableTokens ({raw_max}) must match bounded coveredTokenRanges upper bound ({last_max!r})"
                )
        else:
            parsed_ranges = [(1, raw_max)]

    return parsed_ranges


def _coalesce_token_ranges(
    ranges: Sequence[tuple[int, int | None]],
) -> list[tuple[int, int | None]]:
    """Coalesce sorted or adjacent ``(min_inclusive, max_inclusive)`` intervals."""
    raw = sorted(
        ((int(lo), None if hi is None else int(hi)) for lo, hi in ranges),
        key=lambda pair: pair[0],
    )
    merged: list[tuple[int, int | None]] = []
    for lo, hi in raw:
        if not merged:
            merged.append((lo, hi))
            continue
        prev_lo, prev_hi = merged[-1]
        if prev_hi is None:
            continue
        if lo <= prev_hi + 1:
            next_hi = None if hi is None else max(prev_hi, hi)
            merged[-1] = (prev_lo, next_hi)
        else:
            merged.append((lo, hi))
    return merged


def _coalesce_launch_table_token_ranges(
    launch_table: LaunchTable,
) -> list[tuple[int, int | None]]:
    """Coalesce sorted ``launch_table.buckets`` into canonical disjoint intervals."""
    return _coalesce_token_ranges(
        [
            (
                int(b.min_inclusive),
                None if b.max_inclusive is None else int(b.max_inclusive),
            )
            for b in launch_table.buckets
        ]
    )


def _validate_covered_ranges_against_launch_table(
    covered_ranges: Sequence[tuple[int, int | None]],
    launch_table: LaunchTable,
) -> None:
    """Ensure ``device_aot`` ``coveredTokenRanges`` matches token-axis ``launch_table`` buckets."""
    if not launch_table.buckets:
        raise ValueError(
            "coveredTokenRanges requires non-empty launch_table buckets on device_aot entries"
        )
    primary_axis = launch_table.buckets[0].axis.strip().lower()
    if primary_axis not in _DEVICE_AOT_TOKEN_AXIS_ALIAS_SET:
        raise ValueError(
            f"coveredTokenRanges is incompatible with non-token launch_table axis {launch_table.buckets[0].axis!r}"
        )
    expected = _coalesce_launch_table_token_ranges(launch_table)
    normalized = _coalesce_token_ranges(covered_ranges)
    if normalized != expected:
        raise ValueError(
            f"coveredTokenRanges {list(covered_ranges)!r} disagrees with device_aot launch_table intervals {expected!r}"
        )


def _resolve_op_admissibility_upper_bound(
    op_family: str,
    capture_unit: Mapping[str, Any] | None,
) -> int | None:
    """Return physical upper token bound for op_family domain D_op (e.g. dense_gemv M_search_max)."""
    if (op_family or "").strip().lower() != "dense_gemv":
        return None
    if not isinstance(capture_unit, Mapping):
        return None
    regime = capture_unit.get("executionRegime")
    if not isinstance(regime, Mapping):
        regime = capture_unit.get("execution_regime")
    if not isinstance(regime, Mapping):
        return None
    for key in (
        "rooflineMaxSearchTokens",
        "roofline_max_search_tokens",
        "analyticalRidgeM",
        "analytical_ridge_m",
    ):
        val = regime.get(key)
        if isinstance(val, int) and not isinstance(val, bool) and val >= 1:
            return val
    return None


def _parse_workload_observed_duration_us(wl: Mapping[str, Any] | Any) -> float | None:
    """Return positive finite observed cumulative GPU duration in us, or None if synthetic/missing."""
    if not isinstance(wl, Mapping):
        return None
    raw = wl.get("observed_duration_us")
    if raw is None:
        raw = wl.get("observedDurationUs")
    if isinstance(raw, bool) or not isinstance(raw, (int, float)):
        return None
    val = float(raw)
    if not math.isfinite(val) or val <= 0.0:
        return None
    return val


def _parse_workload_ref_latency_us(wl: Mapping[str, Any] | Any) -> float:
    """Return positive finite per-call reference latency in us when present, else 1.0."""
    if not isinstance(wl, Mapping):
        return 1.0
    for key in ("stock_latency_us", "reference_latency_us", "ref_latency_us"):
        raw = wl.get(key)
        if not isinstance(raw, bool) and isinstance(raw, (int, float)):
            val = float(raw)
            if math.isfinite(val) and val > 0.0:
                return val
    return 1.0


def _enforce_probed_traffic_mass_coverage(
    all_entry_workloads: Sequence[Mapping[str, Any]],
    launch_table: LaunchTable | None = None,
    covered_token_ranges: Sequence[tuple[int, int | None]] | None = None,
    *,
    op_family: str = "",
    capture_unit: Mapping[str, Any] | None = None,
) -> dict[str, Any]:
    """Fail closed with TRAFFIC_MASS_BLINDSPOT if bounded coverage violates Clauses C1-C2.

    Mirrors ``evaluate_traffic_mass_coverage`` Clauses C1 (dominant/modal probed bucket
    inclusion) and C2 (>= 50% probed invocation mass, or 100% when only 1 probed bucket
    exists) over dual ``(call_count, observed_duration_us)`` live weights BEFORE any
    filtering drops uncovered live workloads.
    """
    if (launch_table is None or not launch_table.buckets) and not covered_token_ranges:
        return {
            "passed": True,
            "weight_basis": "unbounded",
            "covered_call_mass_ratio": 1.0,
            "covered_time_mass_ratio": 1.0,
        }

    primary_axis = (
        launch_table.buckets[0].axis
        if (launch_table is not None and launch_table.buckets)
        else "num_tokens"
    )
    domain_upper = _resolve_op_admissibility_upper_bound(op_family, capture_unit)

    obs_rows: list[dict[str, Any]] = []
    for wl in all_entry_workloads:
        if not isinstance(wl, Mapping):
            continue
        raw_axes = wl.get("axes")
        _key, axis_val = _resolve_workload_axis_entry(raw_axes, primary_axis)
        if axis_val is None and primary_axis != "num_tokens":
            _key, axis_val = _resolve_workload_axis_entry(raw_axes, "num_tokens")
        if (
            domain_upper is not None
            and axis_val is not None
            and axis_val > domain_upper
        ):
            continue

        call_w = _parse_workload_call_weight(wl) or 0.0
        dur_us = _parse_workload_observed_duration_us(wl) or 0.0
        if call_w <= 0.0 and dur_us <= 0.0:
            continue

        ref_us = max(_parse_workload_ref_latency_us(wl), 1.0)
        w_call = call_w if call_w > 0.0 else (dur_us / ref_us)
        w_time = dur_us if dur_us > 0.0 else (call_w * ref_us)

        if axis_val is None:
            covered = True
        else:
            lt_ok = (
                True
                if (launch_table is None or not launch_table.buckets)
                else (launch_table.select_bucket_index(axis_val) is not None)
            )
            cr_ok = (
                True
                if not covered_token_ranges
                else any(
                    lo <= axis_val and (hi is None or axis_val <= hi)
                    for lo, hi in covered_token_ranges
                )
            )
            covered = lt_ok and cr_ok

        obs_rows.append(
            {
                "axis_val": axis_val,
                "w_call": w_call,
                "w_time": w_time,
                "covered": covered,
            }
        )

    if not obs_rows:
        return {
            "passed": True,
            "weight_basis": "uniform_fallback",
            "covered_call_mass_ratio": 1.0,
            "covered_time_mass_ratio": 1.0,
        }

    # Aggregate probed call/time mass per token-coordinate bucket before Clause C1
    # dominance checks so a single bucket represented by multiple workload rows is
    # never undercounted or split across duplicate rows.
    bucket_totals: dict[tuple[int | None, bool], dict[str, Any]] = {}
    for row in obs_rows:
        bkey = (row["axis_val"], bool(row["covered"]))
        agg = bucket_totals.get(bkey)
        if agg is None:
            bucket_totals[bkey] = {
                "axis_val": row["axis_val"],
                "covered": bool(row["covered"]),
                "w_call": float(row["w_call"]),
                "w_time": float(row["w_time"]),
            }
        else:
            agg["w_call"] += float(row["w_call"])
            agg["w_time"] += float(row["w_time"])
    obs_buckets = list(bucket_totals.values())

    total_call_w = sum(r["w_call"] for r in obs_buckets)
    total_time_w = sum(r["w_time"] for r in obs_buckets)
    covered_call_w = sum(r["w_call"] for r in obs_buckets if r["covered"])
    covered_time_w = sum(r["w_time"] for r in obs_buckets if r["covered"])
    rho_call = covered_call_w / total_call_w if total_call_w > 0.0 else 0.0
    rho_time = covered_time_w / total_time_w if total_time_w > 0.0 else 0.0

    max_cov_call_share = max(
        (r["w_call"] / total_call_w for r in obs_buckets if r["covered"]),
        default=0.0,
    )
    max_uncov_call_share = max(
        (r["w_call"] / total_call_w for r in obs_buckets if not r["covered"]),
        default=0.0,
    )
    has_uncovered_obs = any(not r["covered"] for r in obs_buckets)

    if max_uncov_call_share > max_cov_call_share + 1e-9:
        raise RuntimeError(
            "TRAFFIC_MASS_BLINDSPOT: DOMINANT_BUCKET_UNCOVERED "
            f"(covered_call_mass={rho_call:.1%}, covered_time_mass={rho_time:.1%}, "
            f"max_covered_share={max_cov_call_share:.1%} < max_uncovered_share={max_uncov_call_share:.1%})"
        )

    if has_uncovered_obs and (
        rho_call < 0.5 - 1e-9 or (len(obs_buckets) == 1 and rho_call < 1.0 - 1e-9)
    ):
        raise RuntimeError(
            "TRAFFIC_MASS_BLINDSPOT: BELOW_TRAFFIC_MASS_FLOOR "
            f"(covered_call_mass={rho_call:.1%}, covered_time_mass={rho_time:.1%}; "
            "must cover >= 50.0% of probed invocation mass)"
        )

    return {
        "passed": True,
        "weight_basis": "probed_live",
        "covered_call_mass_ratio": rho_call,
        "covered_time_mass_ratio": rho_time,
    }


def _enforce_observed_traffic_coverage_gate(
    unfiltered_workloads: Sequence[Mapping[str, Any]],
    filtered_workloads: Sequence[Mapping[str, Any]],
) -> None:
    """Fail closed if scoped workloads drop dominant or >=50% of observed workload traffic."""
    unfiltered_weights = [
        _parse_workload_call_weight(wl) for wl in unfiltered_workloads
    ]
    pos_unfiltered = [w for w in unfiltered_weights if w is not None]
    if not pos_unfiltered:
        return
    total_obs_weight = sum(pos_unfiltered)
    max_obs_weight = max(pos_unfiltered)
    filtered_weights = [_parse_workload_call_weight(wl) for wl in filtered_workloads]
    pos_filtered = [w for w in filtered_weights if w is not None]
    covered_obs_weight = sum(pos_filtered)
    covered_max_weight = max(pos_filtered, default=0.0)
    if covered_obs_weight <= 0.0:
        raise RuntimeError(
            "TOKEN_RANGE_INSUFFICIENT_TRAFFIC_COVERAGE: covered buckets carry 0.0% of observed workload traffic"
        )
    covered_share = covered_obs_weight / total_obs_weight
    if covered_share < 0.5 or covered_max_weight < max_obs_weight:
        raise RuntimeError(
            f"TOKEN_RANGE_INSUFFICIENT_TRAFFIC_COVERAGE: covered buckets carry {covered_share:.1%} "
            f"of observed traffic (max_covered={covered_max_weight:g}, dominant={max_obs_weight:g}); "
            "must cover >= 50.0% of observed traffic including the dominant bucket"
        )


def _filter_workloads_for_covered_token_ranges(
    workloads: Sequence[dict[str, Any]],
    covered_ranges: Sequence[tuple[int, int | None]],
) -> list[dict[str, Any]]:
    """Scope verification workloads to buckets covered by entry ``coveredTokenRanges``.

    Bounded decode-regime entries intentionally leave uncovered larger token buckets
    to stock engine fallback at serving time. Uncovered numeric token buckets are
    skipped, while zero coverage across token-axis workloads fails closed.
    """
    if not covered_ranges:
        return list(workloads)
    filtered: list[dict[str, Any]] = []
    saw_numeric_axis = False
    matched_numeric_count = 0
    for wl in workloads:
        raw_axes = wl.get("axes") if isinstance(wl, Mapping) else None
        _key, axis_val = _resolve_workload_axis_entry(raw_axes, "num_tokens")
        if axis_val is None:
            filtered.append(wl)
            continue
        saw_numeric_axis = True
        if any(
            lo <= axis_val and (hi is None or axis_val <= hi)
            for lo, hi in covered_ranges
        ):
            matched_numeric_count += 1
            filtered.append(wl)
    if saw_numeric_axis and matched_numeric_count == 0:
        raise RuntimeError(
            f"TOKEN_RANGE_NO_BUCKET: coveredTokenRanges covers 0 of {len(workloads)} "
            f"workload bucket(s)"
        )
    return filtered


def _parse_workload_call_weight(wl: Mapping[str, Any] | Any) -> float | None:
    """Return positive finite observed call weight for a workload, or None if synthetic/missing."""
    if not isinstance(wl, Mapping):
        return None
    raw = wl.get("call_count")
    if raw is None:
        raw = wl.get("callsPerStep")
    if isinstance(raw, bool) or not isinstance(raw, (int, float)):
        return None
    val = float(raw)
    if not math.isfinite(val) or val <= 0.0:
        return None
    return val


def _filter_device_aot_workloads_for_launch_table(
    workloads: Sequence[dict[str, Any]],
    launch_table: LaunchTable,
) -> list[dict[str, Any]]:
    """Scope verification workloads to buckets covered by a ``device_aot`` LaunchTable.

    Bounded decode-only launch tables intentionally omit larger prefill/batch
    buckets so serving runtime falls back cleanly to the stock engine outside
    the covered range. Uncovered workloads on the table's primary axis are
    skipped, while zero coverage across axis-bearing workloads fails closed.
    """
    if not launch_table.buckets:
        return list(workloads)
    primary_axis = launch_table.buckets[0].axis
    filtered: list[dict[str, Any]] = []
    saw_numeric_axis = False
    matched_numeric_count = 0
    for wl in workloads:
        raw_axes = wl.get("axes") if isinstance(wl, Mapping) else None
        _key, axis_val = _resolve_workload_axis_entry(raw_axes, primary_axis)
        if axis_val is None:
            filtered.append(wl)
            continue
        saw_numeric_axis = True
        if launch_table.select_bucket_index(axis_val) is not None:
            matched_numeric_count += 1
            filtered.append(wl)
    if saw_numeric_axis and matched_numeric_count == 0:
        raise RuntimeError(
            f"LAUNCH_NO_BUCKET: launch table covers 0 of {len(workloads)} "
            f"workload bucket(s) on axis {primary_axis!r}"
        )
    return filtered


def _select_graph_gate_workloads(
    effective_workloads: Sequence[dict[str, Any]],
    launch_table: LaunchTable | None,
    covered_token_ranges: Sequence[tuple[int, int | None]] | None = None,
) -> list[dict[str, Any]]:
    """Select up to two covered workloads (preferring distinct buckets) for the CUDA Graph gate."""
    if not effective_workloads:
        return []
    if launch_table is None or not launch_table.buckets:
        return list(effective_workloads[:2])

    primary_axis = launch_table.buckets[0].axis
    first_wl = effective_workloads[0]
    first_axes = (
        dict(first_wl["axes"]) if isinstance(first_wl.get("axes"), dict) else {}
    )
    first_key, first_val = _resolve_workload_axis_entry(first_axes, primary_axis)
    first_bucket_idx = (
        launch_table.select_bucket_index(first_val) if first_val is not None else None
    )

    bucket_wls: list[dict[str, Any]] = [first_wl]
    if len(effective_workloads) >= 2:
        second_wl = effective_workloads[1]
        if first_bucket_idx is not None:
            for candidate_wl in effective_workloads[1:]:
                cand_axes = (
                    candidate_wl.get("axes")
                    if isinstance(candidate_wl, Mapping)
                    else None
                )
                _, cand_val = _resolve_workload_axis_entry(cand_axes, primary_axis)
                cand_bucket_idx = (
                    launch_table.select_bucket_index(cand_val)
                    if cand_val is not None
                    else None
                )
                if cand_bucket_idx is not None and cand_bucket_idx != first_bucket_idx:
                    second_wl = candidate_wl
                    break
        bucket_wls.append(second_wl)
    elif len(launch_table.buckets) >= 2:

        def _bucket_in_covered(val: int) -> bool:
            if not covered_token_ranges:
                return True
            return any(
                lo <= val and (hi is None or val <= hi)
                for lo, hi in covered_token_ranges
            )

        alt_bucket = next(
            (
                b
                for idx, b in enumerate(launch_table.buckets)
                if idx != first_bucket_idx and _bucket_in_covered(int(b.min_inclusive))
            ),
            None,
        )
        if alt_bucket is not None:
            alt_val = int(alt_bucket.min_inclusive)
            synth_axes = dict(first_axes)
            if first_key is not None and first_key != alt_bucket.axis:
                if first_key.strip().lower() == alt_bucket.axis.strip().lower():
                    synth_axes.pop(first_key, None)
                else:
                    synth_axes[first_key] = alt_val
            synth_axes[alt_bucket.axis] = alt_val
            bucket_wls.append({"axes": synth_axes})
    return bucket_wls


def _resolve_parent_device_aot_launch_contract(
    *,
    artifact_format: str,
    engine_plugin: LoadedEnginePlugin | None,
    capture_unit: Mapping[str, Any] | None,
    op_family: str,
    launch_table_path: Path | None,
    max_workspace_bytes: int,
    launch_table: LaunchTable | None = None,
) -> dict[str, Any] | None:
    """Resolve and validate the plain-JSON device_aot launch contract in the trusted parent."""
    if (
        artifact_format != ARTIFACT_FORMAT_DEVICE_AOT
        or engine_plugin is None
        or getattr(engine_plugin, "resolve_launch_contract", None) is None
        or capture_unit is None
        or (launch_table is None and launch_table_path is None)
    ):
        return None
    if launch_table is not None:
        lt = launch_table
    else:
        assert launch_table_path is not None
        lt = LaunchTable.from_json(
            launch_table_path.read_text(encoding="utf-8"),
            max_workspace_cap=max_workspace_bytes,
        )
    _, cu_const_axes = _extract_output_shape_specs_and_const_axes(capture_unit)
    contract = resolve_plugin_launch_contract(
        engine_plugin,
        capture_unit,
        op_family=op_family,
        abi_binding=lt.abi_binding,
        const_axes=cu_const_axes,
    )
    return contract.to_dict() if contract is not None else None


def _resolve_fp32_reference_callable(
    engine_plugin: LoadedEnginePlugin | None,
    ref_fn: Callable[..., Any],
    definition: Mapping[str, Any] | None,
    capture_unit: Mapping[str, Any] | None,
) -> Callable[..., Any] | None:
    """Resolve optional exact-FP32 dual-reference callable for 4-bit quantized ops."""
    build_fp32_fn = getattr(engine_plugin, "build_fp32_reference_callable", None)
    if callable(build_fp32_fn):
        return build_fp32_fn(capture_unit)
    ref_attr = getattr(ref_fn, "__gpustack_fp32_reference__", None)
    if callable(ref_attr):
        return ref_attr
    if isinstance(definition, Mapping):
        def_fn = definition.get("fp32_reference_fn")
        if callable(def_fn):
            return def_fn
    return None


def _verify_single_output_pair(
    *,
    torch_mod: Any,
    ref_fn: Callable[..., Any],
    fp32_ref_fn: Callable[..., Any] | None,
    wl_in: list[Any],
    out_path: Path,
    io_dir: Path,
    op_family: str,
    out_dtype: str,
    thresholds: VerificationThresholds,
    cuda_sync: Callable[[], Any] | None,
    capture_unit: Mapping[str, Any] | Any | None,
    launch_table: Any | None,
) -> tuple[bool, float, float, list[str]]:
    """Evaluate stock/fp32 references and verify one candidate output file."""
    ref_out, exp_dt = _evaluate_reference_fp32(
        torch_mod,
        ref_fn,
        wl_in,
        cuda_sync,
        capture_unit=capture_unit,
        launch_table=launch_table,
    )
    wl_tier = resolve_verifier_precision_tier(
        wl_in,
        capture_unit=capture_unit,
        launch_table=launch_table,
        output_dtype=exp_dt if isinstance(exp_dt, str) else out_dtype,
    )
    fp32_cpu: Any = None
    if wl_tier.requires_dual_reference and callable(fp32_ref_fn):
        fp32_raw = fp32_ref_fn(*_clone_tensors(torch_mod, wl_in))
        if callable(cuda_sync):
            cuda_sync()
        fp32_cpu = _detach_to_cpu(fp32_raw)
    cand_out = _load_tensor_payload(
        torch_mod,
        out_path,
        expected_dir=io_dir,
        device="cpu",
        allow_recipe=False,
    )
    ref_cpu = _detach_to_cpu(ref_out)
    if fp32_cpu is not None:
        num_q_blocks = _estimate_num_quant_blocks(
            wl_in,
            cand_out,
            capture_unit=capture_unit,
            launch_table=launch_table,
        )
        return _tensor_compare_outputs_dual_reference(
            cand_out,
            ref_cpu,
            fp32_cpu,
            precision_tier=wl_tier,
            num_quant_blocks=num_q_blocks,
            output_dtype=exp_dt if isinstance(exp_dt, str) else out_dtype,
            scale_atol_by_rms=thresholds.scale_atol_by_rms,
        )
    wl_ok, wl_abs, wl_rel = _compare_outputs(
        cand_out,
        ref_cpu,
        op_family=op_family,
        atol=thresholds.atol,
        rtol=thresholds.rtol,
        expected_dtypes=exp_dt,
        precision_tier=wl_tier,
        scale_atol_by_rms=thresholds.scale_atol_by_rms,
        max_rel_l2=thresholds.max_rel_l2,
    )
    return wl_ok, wl_abs, wl_rel, []


MAX_PER_BUCKET_JITTER_CAP = 0.015


def _compute_bucket_bootstrap_stats(
    ref_samples: Sequence[float],
    cand_samples: Sequence[float],
    ref_median: float,
    cand_median: float,
    *,
    max_jitter_cap: float = MAX_PER_BUCKET_JITTER_CAP,
    n_bootstrap: int = 400,
) -> tuple[float, float, float] | None:
    """Compute deterministic (speedup_median, speedup_ci_high, delta_floor) for multi-sample buckets."""
    if len(ref_samples) < 2 or len(cand_samples) < 2:
        return None
    clean_ref = [float(x) for x in ref_samples if math.isfinite(x) and x > 0.0]
    clean_cand = [float(x) for x in cand_samples if math.isfinite(x) and x > 0.0]
    if (
        len(clean_ref) < 2
        or len(clean_cand) < 2
        or cand_median <= 0.0
        or ref_median <= 0.0
    ):
        return None

    speedup_median = ref_median / cand_median
    abs_devs = [abs(x - ref_median) for x in clean_ref]
    ref_mad = float(statistics.median(abs_devs))
    rel_jitter = (1.4826 * ref_mad) / ref_median
    delta_floor = min(max_jitter_cap, max(0.0, rel_jitter))

    rng = random.Random(0)
    n_ref = len(clean_ref)
    n_cand = len(clean_cand)
    paired = n_ref == n_cand
    ratios: list[float] = []
    for _ in range(n_bootstrap):
        if paired:
            idxs = [rng.randrange(n_ref) for _ in range(n_ref)]
            r_med = float(statistics.median(clean_ref[i] for i in idxs))
            c_med = float(statistics.median(clean_cand[i] for i in idxs))
        else:
            r_med = float(
                statistics.median(clean_ref[rng.randrange(n_ref)] for _ in range(n_ref))
            )
            c_med = float(
                statistics.median(
                    clean_cand[rng.randrange(n_cand)] for _ in range(n_cand)
                )
            )
        if c_med > 0.0:
            ratios.append(r_med / c_med)
    if not ratios:
        return None
    ratios.sort()
    hi_idx = min(len(ratios) - 1, int(0.975 * (len(ratios) - 1)))
    speedup_ci_high = ratios[hi_idx]
    return speedup_median, speedup_ci_high, delta_floor


def _build_performance_payload(
    *,
    ref_samples_by_wl: Sequence[Sequence[float]],
    cand_samples_by_wl: Sequence[Sequence[float]],
    effective_workloads: Sequence[Mapping[str, Any]],
    baseline_source: str,
    baseline_detail: str,
    telemetry_out: Mapping[str, Any],
    timing_mode: str,
    device: str,
    ref_hot_samples_by_wl: Sequence[Sequence[float] | None] | None = None,
    cand_hot_samples_by_wl: Sequence[Sequence[float] | None] | None = None,
) -> dict[str, Any]:
    """Assemble contract v1 min(S_step, S_grid) performance metrics and per-bucket medians."""
    ref_medians = [float(statistics.median(s)) for s in ref_samples_by_wl]
    cand_medians = [float(statistics.median(s)) for s in cand_samples_by_wl]
    parsed_weights = [
        _parse_workload_call_weight(effective_workloads[idx])
        if idx < len(effective_workloads)
        else None
        for idx in range(len(cand_medians))
    ]
    raw_ref_hot = (
        ref_hot_samples_by_wl
        if ref_hot_samples_by_wl is not None
        else telemetry_out.get("ref_hot_samples_by_wl")
    )
    raw_cand_hot = (
        cand_hot_samples_by_wl
        if cand_hot_samples_by_wl is not None
        else telemetry_out.get("cand_hot_samples_by_wl")
    )
    ref_hot_medians: list[float | None] | None = None
    cand_hot_medians: list[float | None] | None = None
    if (
        isinstance(raw_ref_hot, Sequence)
        and isinstance(raw_cand_hot, Sequence)
        and len(raw_ref_hot) == len(cand_medians)
        and len(raw_cand_hot) == len(cand_medians)
    ):
        ref_hot_medians = [
            float(statistics.median(s))
            if isinstance(s, Sequence) and len(s) > 0
            else None
            for s in raw_ref_hot
        ]
        cand_hot_medians = [
            float(statistics.median(s))
            if isinstance(s, Sequence) and len(s) > 0
            else None
            for s in raw_cand_hot
        ]

    if cand_medians:
        agg = compute_contract_aggregate_speedup(
            ref_medians,
            cand_medians,
            raw_weights=parsed_weights,
            ref_hot_latencies=ref_hot_medians,
            cand_hot_latencies=cand_hot_medians,
        )
        speedup = float(agg["speedup_factor"])
        avg_ref_ms = float(agg["avg_ref"])
        avg_cand_ms = float(agg["avg_cand"])
        step_time_speedup = float(agg["step_time_speedup"])
        unweighted_grid_speedup = float(agg["unweighted_grid_speedup"])
        weight_policy = str(agg["weight_policy"])
        eff_bucket_speedups: list[float] = list(agg["bucket_speedups"])
    else:
        speedup = 0.0
        avg_ref_ms = 0.0
        avg_cand_ms = 0.0
        step_time_speedup = 0.0
        unweighted_grid_speedup = 0.0
        weight_policy = "uniform_fallback"
        eff_bucket_speedups = []

    bucket_medians: list[dict[str, Any]] = []
    for wl_idx, (ref_ms, cand_ms) in enumerate(
        zip(ref_medians, cand_medians, strict=False)
    ):
        wl_spec = (
            effective_workloads[wl_idx] if wl_idx < len(effective_workloads) else {}
        )
        bucket_label = _format_bucket_label(
            wl_spec.get("axes") if isinstance(wl_spec, Mapping) else None,
            wl_idx,
        )
        bucket_entry: dict[str, Any] = {
            "bucket": bucket_label,
            "ref_us": round(ref_ms * 1000.0, 3),
            "cand_us": round(cand_ms * 1000.0, 3),
        }
        ref_s = ref_samples_by_wl[wl_idx] if wl_idx < len(ref_samples_by_wl) else ()
        cand_s = cand_samples_by_wl[wl_idx] if wl_idx < len(cand_samples_by_wl) else ()
        boot_stats = _compute_bucket_bootstrap_stats(
            ref_s,
            cand_s,
            ref_ms,
            cand_ms,
            max_jitter_cap=MAX_PER_BUCKET_JITTER_CAP,
        )
        if boot_stats is not None:
            sp_med, sp_ci_hi, df = boot_stats
            bucket_entry["speedup_median"] = sp_med
            bucket_entry["speedup_ci_high"] = sp_ci_hi
            bucket_entry["delta_floor"] = df
        if (
            ref_hot_medians is not None
            and cand_hot_medians is not None
            and ref_hot_medians[wl_idx] is not None
            and cand_hot_medians[wl_idx] is not None
        ):
            rh_ms = float(ref_hot_medians[wl_idx])  # type: ignore[arg-type]
            ch_ms = float(cand_hot_medians[wl_idx])  # type: ignore[arg-type]
            bucket_entry["ref_hot_us"] = round(rh_ms * 1000.0, 3)
            bucket_entry["cand_hot_us"] = round(ch_ms * 1000.0, 3)
            bucket_entry["effective_regime"] = "dual_cold_hot_l2"
            if wl_idx < len(eff_bucket_speedups):
                s_eff = float(eff_bucket_speedups[wl_idx])
                if "speedup_median" in bucket_entry:
                    bucket_entry["speedup_median"] = round(
                        min(float(bucket_entry["speedup_median"]), s_eff), 6
                    )
                    if "speedup_ci_high" in bucket_entry and s_eff < (
                        (ref_ms / cand_ms) if cand_ms > 0.0 else 0.0
                    ):
                        # Propagate Hot-L2 regression into CI upper bound as well.
                        hot_ref_s = (
                            raw_ref_hot[wl_idx]
                            if isinstance(raw_ref_hot, Sequence)
                            and wl_idx < len(raw_ref_hot)
                            and isinstance(raw_ref_hot[wl_idx], Sequence)
                            else ()
                        )
                        hot_cand_s = (
                            raw_cand_hot[wl_idx]
                            if isinstance(raw_cand_hot, Sequence)
                            and wl_idx < len(raw_cand_hot)
                            and isinstance(raw_cand_hot[wl_idx], Sequence)
                            else ()
                        )
                        hot_boot = _compute_bucket_bootstrap_stats(
                            hot_ref_s,
                            hot_cand_s,
                            rh_ms,
                            ch_ms,
                            max_jitter_cap=MAX_PER_BUCKET_JITTER_CAP,
                        )
                        if hot_boot is not None:
                            bucket_entry["speedup_ci_high"] = min(
                                float(bucket_entry["speedup_ci_high"]), hot_boot[1]
                            )
                        else:
                            bucket_entry["speedup_ci_high"] = min(
                                float(bucket_entry["speedup_ci_high"]), round(s_eff, 6)
                            )
                else:
                    bucket_entry["speedup_median"] = round(s_eff, 6)
        bucket_medians.append(bucket_entry)

    perf_payload: dict[str, Any] = {
        "speedup_factor": speedup,
        "step_time_speedup": step_time_speedup,
        "unweighted_grid_speedup": unweighted_grid_speedup,
        "weight_policy": weight_policy,
        "measurement_contract_version": MEASUREMENT_CONTRACT_VERSION,
        "latency_ms": avg_cand_ms,
        "reference_latency_ms": avg_ref_ms,
        "engine_baseline_source": baseline_source,
        "measurement_mode": str(telemetry_out.get("measurement_mode") or timing_mode),
    }
    if bucket_medians:
        perf_payload["bucket_medians"] = bucket_medians
    if baseline_detail:
        perf_payload["engine_baseline_detail"] = baseline_detail
    raw_host_samples = telemetry_out.get("host_enqueue_ms")
    if (
        device == "cuda"
        and isinstance(raw_host_samples, list)
        and raw_host_samples
        and avg_cand_ms > 0.0
    ):
        med_host_ms = float(statistics.median(raw_host_samples))
        perf_payload["host_bound_ratio"] = med_host_ms / max(avg_cand_ms, 1e-9)
    return perf_payload


def _run_parent_hot_ref_bench(
    *,
    torch_mod: Any,
    device: str,
    ref_fn: Callable[..., Any],
    hot_in: list[Any],
    bench_iters: int,
    hot_lead_buf: Any | None,
) -> list[float]:
    """Run bucket-scoped parent hot_l2_graph reference timing and destroy its graph cache."""
    hot_timer = _make_call_timer(
        torch_mod,
        device,
        mode=TIMING_MODE_HOT_L2_GRAPH,
        graph_reps=AMORTIZED_HOT_GRAPH_REPS,
        mutable=False,
        hot_lead_buf=hot_lead_buf,
        fail_closed_graph=False,
        check_empty_graph=False,
    )
    try:
        return [float(hot_timer(ref_fn, hot_in)[0]) for _ in range(bench_iters)]
    finally:
        if hasattr(hot_timer, "clear_cache"):
            hot_timer.clear_cache()
        del hot_timer
        gc.collect()


class _ParentBucketTimerManager:
    """Bucket-scoped Parent timer and dual-regime Hot-L2 coordinator (<= 1 live graph)."""

    def __init__(
        self,
        *,
        torch_mod: Any,
        device: str,
        timing_mode: str,
        parent_graph_reps: int,
        is_mutable: bool,
        has_cuda_graph: bool,
        capture_unit: Mapping[str, Any],
    ) -> None:
        self._torch = torch_mod
        self._device = device
        self._timing_mode = timing_mode
        self._graph_reps = parent_graph_reps
        self._is_mutable = is_mutable
        self._has_cuda_graph = has_cuda_graph
        self._capture_unit = capture_unit
        self._l2_flush_buf = (
            _allocate_l2_flush_buffer(torch_mod, device)
            if timing_mode == TIMING_MODE_COLD_L2_GRAPH
            else None
        )
        self._hot_lead_buf = (
            _allocate_hot_l2_lead_buffer(torch_mod, device)
            if device == "cuda"
            and has_cuda_graph
            and timing_mode == TIMING_MODE_COLD_L2_GRAPH
            and not is_mutable
            else None
        )
        self._llc_capacity_bytes, _ = _resolve_device_llc_and_flush_bytes(
            torch_mod, device
        )
        self._timers: dict[
            int, Callable[[Callable[..., Any], list[Any]], tuple[float, Any]]
        ] = {}
        self._hot_inputs_by_wl: dict[int, list[Any] | SeededInputRecipe] = {}
        self.hot_l2_eligible_workloads: set[int] = set()

    def clear_workload(self, wl_idx: int) -> None:
        timer = self._timers.pop(wl_idx, None)
        if timer is not None and hasattr(timer, "clear_cache"):
            timer.clear_cache()
        del timer
        gc.collect()

    def drop_workload_state(self, wl_idx: int) -> None:
        self.clear_workload(wl_idx)
        self._hot_inputs_by_wl.pop(wl_idx, None)

    def get_timer(
        self, wl_idx: int
    ) -> Callable[[Callable[..., Any], list[Any]], tuple[float, Any]]:
        if wl_idx not in self._timers:
            for old_idx in list(self._timers):
                if old_idx != wl_idx:
                    self.clear_workload(old_idx)
            self._timers[wl_idx] = _make_call_timer(
                self._torch,
                self._device,
                mode=self._timing_mode,
                graph_reps=self._graph_reps,
                mutable=self._is_mutable,
                l2_flush_buf=self._l2_flush_buf,
                fail_closed_graph=False,
                check_empty_graph=False,
            )
        return self._timers[wl_idx]

    def register_hot_l2_candidate(
        self,
        wl_idx: int,
        sample_ref: list[Any] | SeededInputRecipe,
        materialize_fn: Callable[[list[Any] | SeededInputRecipe], list[Any]],
    ) -> None:
        if not (
            self._device == "cuda"
            and self._has_cuda_graph
            and self._timing_mode == TIMING_MODE_COLD_L2_GRAPH
            and not self._is_mutable
        ):
            return
        self._hot_inputs_by_wl[wl_idx] = sample_ref
        sample_in = materialize_fn(sample_ref)
        w_bytes, w_static = _estimate_tensor_working_set_and_static_bytes(
            sample_in, capture_unit=self._capture_unit
        )
        del sample_in
        if w_bytes > 0 and is_hot_l2_eligible(
            working_set_bytes=w_bytes,
            static_weight_bytes=w_static,
            llc_capacity_bytes=self._llc_capacity_bytes,
            has_mutable_inputs=False,
        ):
            self.hot_l2_eligible_workloads.add(wl_idx)

    def make_ref_bench_iter_fn(
        self,
        *,
        wl_idx: int,
        bench_refs: list[list[Any] | SeededInputRecipe],
        bench_iters: int,
        ref_fn: Callable[..., Any],
        materialize_fn: Callable[[list[Any] | SeededInputRecipe], list[Any]],
    ) -> Callable[[int], float]:
        is_large_recipe = (
            bool(bench_refs)
            and isinstance(bench_refs[0], SeededInputRecipe)
            and bench_refs[0].estimated_bytes > LARGE_BENCH_BUFFER_THRESHOLD_BYTES
        )
        use_static_ref = not self._is_mutable and self._timing_mode in (
            TIMING_MODE_COLD_L2_GRAPH,
            TIMING_MODE_HOT_L2_GRAPH,
            TIMING_MODE_GRAPH,
        )
        cached_ref: list[Any] | None = None

        def _run_ref_bench_iter(b_iter: int) -> float:
            nonlocal cached_ref
            wl_timer = self.get_timer(wl_idx)
            if use_static_ref or is_large_recipe:
                if cached_ref is None:
                    cached_ref = materialize_fn(bench_refs[0])
                call_args = (
                    _clone_tensors(self._torch, cached_ref)
                    if self._is_mutable
                    else cached_ref
                )
                ms, _ = wl_timer(ref_fn, call_args)
                if b_iter == bench_iters - 1:
                    cached_ref = None
                return ms
            b_in = materialize_fn(bench_refs[b_iter])
            cloned = _clone_tensors(self._torch, b_in)
            ms, _ = wl_timer(ref_fn, cloned)
            del b_in, cloned
            return ms

        return _run_ref_bench_iter

    def run_hot_ref_bench(
        self,
        wl_idx: int,
        *,
        ref_fn: Callable[..., Any],
        bench_iters: int,
        materialize_fn: Callable[[list[Any] | SeededInputRecipe], list[Any]],
    ) -> list[float]:
        self.clear_workload(wl_idx)
        hot_ref = self._hot_inputs_by_wl.get(wl_idx)
        if hot_ref is None:
            return []
        hot_in = materialize_fn(hot_ref)
        try:
            return _run_parent_hot_ref_bench(
                torch_mod=self._torch,
                device=self._device,
                ref_fn=ref_fn,
                hot_in=hot_in,
                bench_iters=bench_iters,
                hot_lead_buf=self._hot_lead_buf,
            )
        finally:
            del hot_in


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
    require_engine_native_baseline: bool | None = None,
    covered_token_ranges: Sequence[tuple[int, int | None]] | None = None,
) -> dict[str, Any]:
    """Generate inputs & reference outputs in trusted process, run child, and verify outputs."""
    del engine
    import torch

    _validate_destination_passing_style(destination_passing_style)
    ref_fn, out_dtype = _resolve_eval_reference_and_out_dtype(
        torch,
        op_family,
        definition,
        capture_unit=capture_unit,
        engine_plugin=engine_plugin,
    )
    assert capture_unit is not None
    assert engine_plugin is not None

    eff_require_native = _resolve_require_engine_native_baseline(
        require_engine_native_baseline
    )
    baseline_source, baseline_detail = resolve_callable_baseline_source(ref_fn)
    cu_key = str(capture_unit.get("localKernelKey") or op_family)
    enforce_baseline_honesty(
        cu_key,
        baseline_source,
        baseline_detail,
        require_engine_native=eff_require_native,
    )

    device = resolve_verifier_device(torch)
    cuda_mod = getattr(torch, "cuda", None)
    cuda_sync = getattr(cuda_mod, "synchronize", None) if device == "cuda" else None
    has_cuda_graph = (
        cuda_mod is not None
        and callable(getattr(cuda_mod, "CUDAGraph", None))
        and callable(getattr(cuda_mod, "graph", None))
    )
    cu_mutable = bool(
        capture_unit.get("mutable") or capture_unit.get("has_in_place_mutation")
    )
    timing_mode, parent_graph_reps, is_mutable = _select_parent_timing_policy(
        device=device,
        has_cuda_graph=has_cuda_graph,
        op_family=op_family,
    )
    is_mutable = is_mutable or cu_mutable
    if is_mutable:
        parent_graph_reps = 1
    launch_table_obj: LaunchTable | None = None
    if artifact_format == ARTIFACT_FORMAT_DEVICE_AOT and launch_table_path is not None:
        launch_table_obj = LaunchTable.from_json(
            launch_table_path.read_text(encoding="utf-8"),
            max_workspace_cap=max_workspace_bytes,
        )
    unfiltered_workloads = list(workloads) if workloads else [{"axes": {}}]
    if launch_table_obj is not None or covered_token_ranges:
        _enforce_probed_traffic_mass_coverage(
            unfiltered_workloads,
            launch_table_obj,
            covered_token_ranges,
            op_family=op_family,
            capture_unit=capture_unit,
        )
    effective_workloads = list(unfiltered_workloads)
    if launch_table_obj is not None:
        effective_workloads = _filter_device_aot_workloads_for_launch_table(
            effective_workloads,
            launch_table_obj,
        )
    if covered_token_ranges:
        effective_workloads = _filter_workloads_for_covered_token_ranges(
            effective_workloads,
            covered_token_ranges,
        )
    if launch_table_obj is not None or covered_token_ranges:
        _enforce_observed_traffic_coverage_gate(
            unfiltered_workloads,
            effective_workloads,
        )
    recipe_threshold = _resolve_seeded_recipe_threshold_bytes()

    def _bucket_axes(wl_spec: dict[str, Any]) -> dict[str, Any]:
        raw_axes = wl_spec.get("axes")
        return dict(raw_axes) if isinstance(raw_axes, dict) else {}

    def _gen_inputs(
        wl_spec: dict[str, Any],
        *,
        stress_profile: str | None = None,
        seed: int | None = None,
    ) -> list[Any]:
        eff_seed = secrets.randbits(31) if seed is None else int(seed)
        raw = engine_plugin.generate_inputs(
            capture_unit,
            _bucket_axes(wl_spec),
            stress_profile=stress_profile or "normal",
            device=device,
            seed=eff_seed,
        )
        return _normalize_plugin_generated_inputs(raw, capture_unit)

    def _materialize_ref(ref: list[Any] | SeededInputRecipe) -> list[Any]:
        if isinstance(ref, SeededInputRecipe):
            return _materialize_seeded_recipe(
                ref, engine_plugin=engine_plugin, device=device
            )
        return ref

    def _prepare_ipc_input(
        wl_spec: dict[str, Any],
        dest: Path,
        *,
        stress_profile: str | None = None,
    ) -> list[Any] | SeededInputRecipe:
        axes = _bucket_axes(wl_spec)
        est_bytes = _estimate_capture_unit_input_bytes(capture_unit, axes)
        eff_profile = stress_profile or "normal"
        eff_seed = secrets.randbits(31)
        with contextlib.suppress(OSError):
            os.chmod(dest.parent, 0o700)
        try:
            if est_bytes >= recipe_threshold and _is_real_torch_module(torch):
                recipe = SeededInputRecipe(
                    capture_unit=capture_unit,
                    bucket_axes=axes,
                    stress_profile=eff_profile,
                    seed=eff_seed,
                    estimated_bytes=est_bytes,
                )
                _write_seeded_recipe(recipe, dest)
                result_ref: list[Any] | SeededInputRecipe = recipe
            else:
                tensors = _gen_inputs(
                    wl_spec, stress_profile=eff_profile, seed=eff_seed
                )
                _save_tensor_payload(torch, tensors, dest)
                result_ref = tensors
            with contextlib.suppress(OSError):
                os.chmod(dest, 0o400)
            return result_ref
        finally:
            with contextlib.suppress(OSError):
                os.chmod(dest.parent, 0o500)

    parent_timer_mgr = _ParentBucketTimerManager(
        torch_mod=torch,
        device=device,
        timing_mode=timing_mode,
        parent_graph_reps=parent_graph_reps,
        is_mutable=is_mutable,
        has_cuda_graph=has_cuda_graph,
        capture_unit=capture_unit,
    )

    # 3x reference self-reproducibility check (fail closed on non-deterministic references).
    det_inputs = _gen_inputs(effective_workloads[0])
    _verify_reference_determinism(
        torch,
        ref_fn,
        det_inputs,
        op_family=op_family,
        cuda_sync=cuda_sync,
    )
    del det_inputs

    with (
        gpu_local_cpu_affinity_scope(torch, device),
        tempfile.TemporaryDirectory(prefix="gpustack-verify-") as tmp_dir_str,
    ):
        tmp_root = Path(tmp_dir_str)
        in_dir = tmp_root / "in"
        io_dir = tmp_root / "io"
        child_cwd = tmp_root / "cwd"
        child_cache = tmp_root / "cache"
        in_dir.mkdir(mode=0o700)
        io_dir.mkdir(mode=0o700)
        child_cwd.mkdir(mode=0o700)
        child_cache.mkdir(mode=0o700)
        try:
            captured_bench_checks: dict[
                int, tuple[Path, list[Any] | SeededInputRecipe]
            ] = {}
            unseen_verify_checks: dict[
                int, tuple[Path, list[Any] | SeededInputRecipe]
            ] = {}
            stress_verify_checks: dict[
                int, list[tuple[str, Path, list[Any] | SeededInputRecipe]]
            ] = {}
            rotating_verify_checks: dict[
                int, list[tuple[Path, list[Any] | SeededInputRecipe]]
            ] = {}
            wl_tmp_paths: dict[int, list[Path]] = {}
            verified_workloads: set[int] = set()
            telemetry_out: dict[str, Any] = {}

            all_ok = True
            max_abs = 0.0
            max_rel = 0.0
            dual_ref_errors: list[str] = []

            fp32_ref_fn = _resolve_fp32_reference_callable(
                engine_plugin, ref_fn, definition, capture_unit
            )

            def _track_wl_path(wl_idx: int, path: Path) -> None:
                wl_tmp_paths.setdefault(wl_idx, []).append(path)

            def _verify_pair(
                out_path: Path, wl_in_ref: list[Any] | SeededInputRecipe
            ) -> None:
                nonlocal all_ok, max_abs, max_rel
                wl_in = _materialize_ref(wl_in_ref)
                wl_ok, wl_abs, wl_rel, wl_errs = _verify_single_output_pair(
                    torch_mod=torch,
                    ref_fn=ref_fn,
                    fp32_ref_fn=fp32_ref_fn,
                    wl_in=wl_in,
                    out_path=out_path,
                    io_dir=io_dir,
                    op_family=op_family,
                    out_dtype=out_dtype,
                    thresholds=thresholds,
                    cuda_sync=cuda_sync,
                    capture_unit=capture_unit,
                    launch_table=launch_table_obj,
                )
                del wl_in
                if wl_errs:
                    dual_ref_errors.extend(wl_errs)
                all_ok = all_ok and wl_ok
                max_abs = max(max_abs, wl_abs)
                max_rel = max(max_rel, wl_rel)

            def _prepare_warmup_step(
                wl_idx: int, w_iter: int
            ) -> tuple[Path, Callable[[], None]]:
                warm_path = in_dir / f"workload_{wl_idx}_warm_{w_iter}_in.bin"
                warm_ref = _prepare_ipc_input(effective_workloads[wl_idx], warm_path)
                _track_wl_path(wl_idx, warm_path)

                def _run_ref_warm() -> None:
                    warm_in = _materialize_ref(warm_ref)
                    ref_fn(*_clone_tensors(torch, warm_in))
                    del warm_in
                    if callable(cuda_sync):
                        cuda_sync()

                return warm_path, _run_ref_warm

            def _prepare_bench_attempt(
                wl_idx: int, attempt: int, capture_iter: int
            ) -> tuple[list[Path], Path, Callable[[int], float]]:
                bench_refs: list[list[Any] | SeededInputRecipe] = []
                bench_paths: list[Path] = []
                for b_iter in range(bench_iters):
                    b_path = (
                        in_dir / f"workload_{wl_idx}_bench_{attempt}_{b_iter}_in.bin"
                    )
                    b_ref = _prepare_ipc_input(effective_workloads[wl_idx], b_path)
                    _track_wl_path(wl_idx, b_path)
                    bench_refs.append(b_ref)
                    bench_paths.append(b_path)

                out_path = io_dir / f"workload_{wl_idx}_bench_{attempt}_out.bin"
                _track_wl_path(wl_idx, out_path)
                captured_bench_checks[wl_idx] = (out_path, bench_refs[capture_iter])

                if attempt == 0 and bench_refs:
                    parent_timer_mgr.register_hot_l2_candidate(
                        wl_idx, bench_refs[0], _materialize_ref
                    )

                run_ref_bench_iter = parent_timer_mgr.make_ref_bench_iter_fn(
                    wl_idx=wl_idx,
                    bench_refs=bench_refs,
                    bench_iters=bench_iters,
                    ref_fn=ref_fn,
                    materialize_fn=_materialize_ref,
                )
                return bench_paths, out_path, run_ref_bench_iter

            def _prepare_hot_ref_bench(wl_idx: int) -> list[float]:
                return parent_timer_mgr.run_hot_ref_bench(
                    wl_idx,
                    ref_fn=ref_fn,
                    bench_iters=bench_iters,
                    materialize_fn=_materialize_ref,
                )

            def _prepare_post_bench_verify(wl_idx: int) -> tuple[Path, Path]:
                in_path = in_dir / f"workload_{wl_idx}_unseen_in.bin"
                out_path = io_dir / f"workload_{wl_idx}_unseen_out.bin"
                unseen_ref = _prepare_ipc_input(effective_workloads[wl_idx], in_path)
                _track_wl_path(wl_idx, in_path)
                _track_wl_path(wl_idx, out_path)
                unseen_verify_checks[wl_idx] = (out_path, unseen_ref)
                return in_path, out_path

            def _prepare_stress_steps(wl_idx: int) -> list[tuple[str, Path, Path]]:
                torch_file = getattr(torch, "__file__", None)
                if (
                    isinstance(torch_file, str)
                    and hasattr(torch, "_FakeTensor")
                    and Path(torch_file).with_name("_fixed_val.txt").is_file()
                ):
                    return []
                est_bytes = _estimate_capture_unit_input_bytes(
                    capture_unit, _bucket_axes(effective_workloads[wl_idx])
                )
                profiles = (
                    CORE_STRESS_PROFILE_NAMES
                    if (
                        wl_idx >= STRESS_FULL_WORKLOAD_COUNT
                        or est_bytes > LARGE_BENCH_BUFFER_THRESHOLD_BYTES
                    )
                    else STRESS_PROFILE_NAMES
                )
                steps: list[tuple[str, Path, Path]] = []
                checks: list[tuple[str, Path, list[Any] | SeededInputRecipe]] = []
                for prof_name in profiles:
                    s_in = in_dir / f"workload_{wl_idx}_stress_{prof_name}_in.bin"
                    s_out = io_dir / f"workload_{wl_idx}_stress_{prof_name}_out.bin"
                    s_ref = _prepare_ipc_input(
                        effective_workloads[wl_idx], s_in, stress_profile=prof_name
                    )
                    _track_wl_path(wl_idx, s_in)
                    _track_wl_path(wl_idx, s_out)
                    steps.append((prof_name, s_in, s_out))
                    checks.append((prof_name, s_out, s_ref))
                stress_verify_checks[wl_idx] = checks
                return steps

            def _prepare_rotating_ptrs(wl_idx: int) -> tuple[list[Path], list[Path]]:
                rot_ins: list[Path] = []
                rot_outs: list[Path] = []
                checks: list[tuple[Path, list[Any] | SeededInputRecipe]] = []
                for r_idx in range(ROTATING_POINTER_BUFFER_COUNT):
                    in_p = in_dir / f"workload_{wl_idx}_rot_{r_idx}_in.bin"
                    out_p = io_dir / f"workload_{wl_idx}_rot_{r_idx}_out.bin"
                    r_ref = _prepare_ipc_input(effective_workloads[wl_idx], in_p)
                    _track_wl_path(wl_idx, in_p)
                    _track_wl_path(wl_idx, out_p)
                    rot_ins.append(in_p)
                    rot_outs.append(out_p)
                    checks.append((out_p, r_ref))
                rotating_verify_checks[wl_idx] = checks
                return rot_ins, rot_outs

            def _verify_and_cleanup_workload(wl_idx: int) -> None:
                nonlocal all_ok, max_abs, max_rel
                if wl_idx in verified_workloads:
                    return
                verified_workloads.add(wl_idx)
                try:
                    parent_timer_mgr.drop_workload_state(wl_idx)
                    if wl_idx in captured_bench_checks:
                        _verify_pair(*captured_bench_checks.pop(wl_idx))
                    if wl_idx in unseen_verify_checks:
                        _verify_pair(*unseen_verify_checks.pop(wl_idx))
                    for _prof, s_out, s_ref in stress_verify_checks.pop(wl_idx, ()):
                        _verify_pair(s_out, s_ref)
                    for r_out, r_ref in rotating_verify_checks.pop(wl_idx, ()):
                        _verify_pair(r_out, r_ref)
                finally:
                    # Immediately unlink per-workload IPC .bin files to prevent /tmp exhaustion.
                    with contextlib.suppress(OSError):
                        os.chmod(in_dir, 0o700)
                    _unlink_paths_quietly(wl_tmp_paths.pop(wl_idx, ()))
                    with contextlib.suppress(OSError):
                        os.chmod(in_dir, 0o500)

            graph_gate_spec: dict[str, Any] | None = None
            graph_replay_checks: list[
                tuple[Path, list[Any] | SeededInputRecipe, str, tuple[int, int]]
            ] = []
            graph_replay_init_refs: dict[
                tuple[int, int], list[Any] | SeededInputRecipe
            ] = {}
            graph_zero_token_out_path: Path | None = None
            graph_non_contig_check: (
                tuple[Path, list[Any] | SeededInputRecipe] | None
            ) = None
            if artifact_format == ARTIFACT_FORMAT_DEVICE_AOT:
                if device == "cuda" and not has_cuda_graph:
                    raise RuntimeError(
                        "Mandatory multi-buffer CUDA Graph gate requires torch.cuda.CUDAGraph on GPU"
                    )
                if has_cuda_graph:
                    bucket_wls = _select_graph_gate_workloads(
                        effective_workloads,
                        launch_table_obj,
                        covered_token_ranges=covered_token_ranges,
                    )
                    bucket_init_paths: list[list[str]] = []
                    bucket_round_paths: list[list[list[str]]] = []
                    bucket_out_paths: list[list[list[str]]] = []
                    for bk_idx, wl_item in enumerate(bucket_wls):
                        init_p: list[str] = []
                        round_p: list[list[str]] = []
                        out_p: list[list[str]] = []
                        for buf_idx in range(MIN_MULTI_BUFFER_SETS):
                            ip = in_dir / f"graph_bk{bk_idx}_buf{buf_idx}_init.bin"
                            init_ref = _prepare_ipc_input(wl_item, ip)
                            init_p.append(str(ip))
                            slot_key = (bk_idx, buf_idx)
                            graph_replay_init_refs[slot_key] = init_ref

                            buf_rounds: list[str] = []
                            buf_outs: list[str] = []
                            for r_idx in range(MIN_GRAPH_REPLAY_ROUNDS):
                                rp = (
                                    in_dir
                                    / f"graph_bk{bk_idx}_buf{buf_idx}_r{r_idx}_in.bin"
                                )
                                op_path = (
                                    io_dir
                                    / f"graph_bk{bk_idx}_buf{buf_idx}_r{r_idx}_out.bin"
                                )
                                r_ref = _prepare_ipc_input(wl_item, rp)
                                buf_rounds.append(str(rp))
                                buf_outs.append(str(op_path))
                                graph_replay_checks.append(
                                    (
                                        op_path,
                                        r_ref,
                                        f"bucket={bk_idx} buffer={buf_idx} round={r_idx}",
                                        slot_key,
                                    )
                                )
                            round_p.append(buf_rounds)
                            out_p.append(buf_outs)
                        bucket_init_paths.append(init_p)
                        bucket_round_paths.append(round_p)
                        bucket_out_paths.append(out_p)

                    zero_in_path_str: str | None = None
                    axes_def = definition.get("axes") or capture_unit.get("axes")
                    if isinstance(axes_def, dict) and "num_tokens" in axes_def:
                        with contextlib.suppress(Exception):
                            zp = in_dir / "graph_zero_tokens_in.bin"
                            _prepare_ipc_input({"axes": {"num_tokens": 0}}, zp)
                            zero_in_path_str = str(zp)
                            graph_zero_token_out_path = (
                                io_dir / "graph_zero_tokens_out.bin"
                            )

                    nc_in_path = in_dir / "graph_non_contig_in.bin"
                    nc_out_path = io_dir / "graph_non_contig_out.bin"
                    nc_ref = _prepare_ipc_input(bucket_wls[0], nc_in_path)
                    graph_non_contig_check = (nc_out_path, nc_ref)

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

            launch_contract_payload = _resolve_parent_device_aot_launch_contract(
                artifact_format=artifact_format,
                engine_plugin=engine_plugin,
                capture_unit=capture_unit,
                op_family=op_family,
                launch_table_path=launch_table_path,
                max_workspace_bytes=max_workspace_bytes,
                launch_table=launch_table_obj,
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
                on_workload_complete=_verify_and_cleanup_workload,
                telemetry_out=telemetry_out,
                timing_mode=timing_mode,
                graph_reps=parent_graph_reps,
                is_mutable=is_mutable,
                cuda_sync=cuda_sync,
                pre_ref_wakeup=lambda deadline: run_gpu_clock_wakeup(
                    torch, device=device, deadline_monotonic=deadline
                ),
                destination_passing_style=destination_passing_style,
                op_family=op_family,
                out_dtype=out_dtype,
                definition=definition,
                capture_unit=capture_unit,
                launch_contract=launch_contract_payload,
                artifact_format=artifact_format,
                device_binary_path=device_binary_path,
                launch_table_path=launch_table_path,
                max_workspace_bytes=max_workspace_bytes,
                graph_gate_spec=graph_gate_spec,
                is_rocm=_is_rocm_torch(torch),
                hot_l2_eligible_workloads=parent_timer_mgr.hot_l2_eligible_workloads,
                prepare_hot_ref_bench=_prepare_hot_ref_bench,
            )

            # Fallback verification loop for tests that monkeypatch _run_isolated_candidate_subprocess.
            for wl_idx in range(len(effective_workloads)):
                if wl_idx not in verified_workloads:
                    _verify_and_cleanup_workload(wl_idx)

            base_parity_ok = all_ok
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
                    materialize_input=_materialize_ref,
                    graph_replay_init_refs=graph_replay_init_refs,
                    capture_unit=capture_unit,
                    launch_table=launch_table_obj,
                    fp32_ref_fn=fp32_ref_fn,
                )
                all_ok = all_ok and graph_ok
                max_abs = max(max_abs, g_abs)
                max_rel = max(max_rel, g_rel)
        finally:
            with contextlib.suppress(OSError):
                os.chmod(in_dir, 0o700)

    if not (math.isfinite(max_abs) and math.isfinite(max_rel)):
        raise RuntimeError("Candidate output contains non-finite values (NaN or Inf)")

    perf_payload = _build_performance_payload(
        ref_samples_by_wl=ref_samples_by_wl,
        cand_samples_by_wl=cand_samples_by_wl,
        effective_workloads=effective_workloads,
        baseline_source=baseline_source,
        baseline_detail=baseline_detail,
        telemetry_out=telemetry_out,
        timing_mode=timing_mode,
        device=device,
    )

    result_payload: dict[str, Any] = {
        "status": "PASSED",
        "correctness": {
            "allclose_passed": all_ok,
            "base_allclose_passed": base_parity_ok,
            "max_abs_error": max_abs,
            "max_relative_error": max_rel,
            **({"dual_reference_errors": dual_ref_errors} if dual_ref_errors else {}),
        },
        "performance": perf_payload,
    }
    if launch_contract_payload is not None:
        result_payload["launch_contract"] = launch_contract_payload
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
    require_engine_native_baseline: bool | None = None,
) -> dict[str, Any]:
    """Execute untrusted candidate inside an isolated child subprocess and verify in parent."""
    dps = _extract_destination_passing_style(entry, solution)
    parsed_key = parse_local_kernel_key(
        str(entry.get("localKernelKey") or ""),
        allow_capture_units=True,
    )
    op_family = parsed_key["op_family"]
    _validate_destination_passing_style(dps)
    if engine_plugin is None:
        raise ValueError(
            f"ENGINE_PLUGIN_REQUIRED: opFamily {op_family!r} requires an active ForgeEnginePlugin/v1"
        )
    if capture_unit is None:
        raise ValueError(
            f"CAPTURE_UNIT_MISSING: opFamily {op_family!r} requires a validated CaptureUnit"
        )
    validate_capture_unit(capture_unit)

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
    covered_token_ranges = _extract_entry_covered_token_ranges(entry)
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
            require_engine_native_baseline=require_engine_native_baseline,
            covered_token_ranges=covered_token_ranges,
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
            "scale_atol_by_rms": eff_thresholds.scale_atol_by_rms,
            "max_rel_l2": eff_thresholds.max_rel_l2,
        },
        "warmup_iters": eff_warmup,
        "bench_iters": eff_bench,
        "max_workspace_bytes": eff_ws_cap,
        "require_engine_native_baseline": _resolve_require_engine_native_baseline(
            require_engine_native_baseline
        ),
    }
    if capture_unit is not None:
        driver_payload["capture_unit"] = capture_unit
    if device_binary_path is not None:
        driver_payload["device_binary_path"] = str(device_binary_path)
    if launch_table_path is not None:
        driver_payload["launch_table_path"] = str(launch_table_path)
    if covered_token_ranges is not None:
        driver_payload["covered_token_ranges"] = [
            [lo, hi] for lo, hi in covered_token_ranges
        ]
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


def _format_bucket_label(axes: Mapping[str, Any] | None, wl_idx: int) -> str:
    """Format workload axes into a compact single-line bucket identifier."""
    if isinstance(axes, Mapping) and axes:
        parts: list[str] = []
        for k in sorted(axes):
            name = str(k).strip().replace("\n", " ").replace("\r", " ")
            val = axes[k]
            if not name or isinstance(val, bool) or val is None:
                continue
            if isinstance(val, (int, float, str)):
                clean_val = str(val).replace("\n", " ").replace("\r", " ")
                parts.append(f"{name}={clean_val}")
        if parts:
            return ",".join(parts)
    return f"wl[{wl_idx}]"


def _format_bucket_medians_diagnostic(performance: Mapping[str, Any]) -> str:
    """Format compact per-bucket ref_us/cand_us median summaries for failure diagnostics."""
    raw_buckets = performance.get("bucket_medians")
    if not isinstance(raw_buckets, list) or not raw_buckets:
        return ""
    parts: list[str] = []
    for item in raw_buckets[:MAX_DIAGNOSTIC_BUCKETS]:
        if not isinstance(item, Mapping):
            continue
        label = str(item.get("bucket") or "?").replace("\n", " ").replace("\r", " ")
        ok_ref, ref_us = _parse_eval_numeric_field(dict(item), "ref_us")
        ok_cand, cand_us = _parse_eval_numeric_field(dict(item), "cand_us")
        if not (
            ok_ref and ok_cand and math.isfinite(ref_us) and math.isfinite(cand_us)
        ):
            continue
        parts.append(f"{label}:ref_us={ref_us:.3f}/cand_us={cand_us:.3f}")
    if not parts:
        return ""
    extra = len(raw_buckets) - MAX_DIAGNOSTIC_BUCKETS
    suffix = f", +{extra} more" if extra > 0 else ""
    return f" (buckets: {', '.join(parts)}{suffix})"


def _parse_optional_numeric_field(
    mapping: Mapping[str, Any], *keys: str
) -> tuple[bool, float | None]:
    """Read the first present non-None numeric field from keys; returns (ok, value)."""
    for key in keys:
        if key in mapping and mapping[key] is not None:
            ok, val = _parse_eval_numeric_field(dict(mapping), key)
            if not ok or not math.isfinite(val):
                return False, None
            return True, val
    return True, None


def _check_per_bucket_non_regression(
    performance: Mapping[str, Any],
    *,
    max_jitter_cap: float = MAX_PER_BUCKET_JITTER_CAP,
) -> tuple[bool, str]:
    """Enforce jitter-safe Gate C per-bucket non-regression across covered bucket_medians."""
    raw_buckets = performance.get("bucket_medians")
    if not isinstance(raw_buckets, list) or not raw_buckets:
        return True, "ok"

    ok_top_df, top_delta_floor = _parse_optional_numeric_field(
        performance, "delta_floor", "deltaFloor"
    )
    if not ok_top_df:
        return False, "EVAL_BUCKET_REGRESSION: invalid delta_floor"

    regressions: list[str] = []
    for idx, item in enumerate(raw_buckets):
        if not isinstance(item, Mapping):
            continue
        if (
            item.get("uncovered_passthrough") is True
            or item.get("uncoveredPassthrough") is True
        ):
            continue

        label = (
            str(item.get("bucket") or f"wl[{idx}]")
            .replace("\n", " ")
            .replace("\r", " ")
        )
        ok_ref, ref_us = _parse_optional_numeric_field(item, "ref_us")
        ok_cand, cand_us = _parse_optional_numeric_field(item, "cand_us")
        if not ok_ref or not ok_cand:
            return (
                False,
                f"EVAL_BUCKET_REGRESSION: malformed latency telemetry in bucket {label}",
            )

        ok_sp, explicit_sp = _parse_optional_numeric_field(
            item, "speedup_median", "speedup", "engine_native_speedup"
        )
        if not ok_sp or (explicit_sp is not None and explicit_sp < 0.0):
            return (
                False,
                f"EVAL_BUCKET_REGRESSION: invalid speedup in bucket {label}",
            )

        if (ref_us is None) != (cand_us is None):
            if explicit_sp is None:
                return (
                    False,
                    f"EVAL_BUCKET_REGRESSION: asymmetric latency telemetry in bucket {label}",
                )
            if (ref_us is not None and ref_us < 0.0) or (
                cand_us is not None and cand_us <= 0.0
            ):
                return (
                    False,
                    f"EVAL_BUCKET_REGRESSION: invalid latency in bucket {label}",
                )
            speedup_median = explicit_sp
        elif ref_us is not None and cand_us is not None:
            if ref_us < 0.0 or cand_us <= 0.0:
                return (
                    False,
                    f"EVAL_BUCKET_REGRESSION: invalid latency in bucket {label}",
                )
            speedup_median = (
                explicit_sp if explicit_sp is not None else (ref_us / cand_us)
            )
        elif explicit_sp is not None:
            speedup_median = explicit_sp
        else:
            continue

        ok_ci, ci_high = _parse_optional_numeric_field(
            item, "speedup_ci_high", "speedupCiHigh", "ci_high"
        )
        if not ok_ci:
            return (
                False,
                f"EVAL_BUCKET_REGRESSION: invalid speedup_ci_high in bucket {label}",
            )

        ok_df, bucket_df = _parse_optional_numeric_field(
            item, "delta_floor", "deltaFloor"
        )
        if not ok_df:
            return (
                False,
                f"EVAL_BUCKET_REGRESSION: invalid delta_floor in bucket {label}",
            )
        raw_df = bucket_df if bucket_df is not None else top_delta_floor

        if ci_high is not None:
            eff_df = min(max_jitter_cap, max(0.0, raw_df or 0.0))
            min_median = 1.0 - eff_df
            if ci_high < 1.0 or speedup_median < min_median:
                regressions.append(
                    f"{label}:speedup={speedup_median:.3f}x"
                    f"(ci_high={ci_high:.3f},floor={min_median:.3f}x)"
                )
        else:
            if raw_df is not None:
                eff_df = min(max_jitter_cap, max(0.0, raw_df))
                min_speedup = 1.0 / (1.0 + eff_df)
            else:
                min_speedup = 1.0
            if speedup_median < min_speedup:
                regressions.append(
                    f"{label}:speedup={speedup_median:.3f}x(floor={min_speedup:.3f}x)"
                )

    if regressions:
        shown = regressions[:MAX_DIAGNOSTIC_BUCKETS]
        extra = len(regressions) - MAX_DIAGNOSTIC_BUCKETS
        suffix = f", +{extra} more" if extra > 0 else ""
        return (
            False,
            f"EVAL_BUCKET_REGRESSION: per-bucket non-regression failed ({', '.join(shown)}{suffix})",
        )
    return True, "ok"


def _evaluate_candidate_verdict(
    evaluation: dict[str, Any],
    thresholds: VerificationThresholds,
    *,
    require_engine_native_baseline: bool = False,
) -> tuple[bool, str]:
    """Assert status == PASSED, numerical error bounds, graph gate, and finite performance metrics."""
    if not isinstance(evaluation, dict):
        return False, "evaluation payload must be an object"
    status = str(evaluation.get("status") or "")
    if status != "PASSED":
        return False, f"evaluation status is {status!r}, expected 'PASSED'"

    correctness = evaluation.get("correctness")
    if (
        isinstance(correctness, dict)
        and "base_allclose_passed" in correctness
        and correctness["base_allclose_passed"] is not None
    ):
        base_allclose_passed = correctness["base_allclose_passed"]
        if not isinstance(base_allclose_passed, bool):
            return False, "invalid base_allclose_passed"
        if not base_allclose_passed:
            ok_abs, max_abs = _parse_eval_numeric_field(correctness, "max_abs_error")
            ok_rel, max_rel = _parse_eval_numeric_field(
                correctness, "max_relative_error"
            )
            if not ok_abs or not ok_rel:
                return False, "invalid max_abs_error or max_relative_error"
            if not math.isfinite(max_abs) or max_abs < 0.0:
                return False, f"non-finite or negative max_abs_error: {max_abs}"
            if not math.isfinite(max_rel) or max_rel < 0.0:
                return False, f"non-finite or negative max_relative_error: {max_rel}"
            return (
                False,
                f"element-wise allclose check failed (max_abs_error={max_abs}, max_relative_error={max_rel})",
            )

    graph_gate = evaluation.get("graph_gate")
    if graph_gate is not None and (
        not isinstance(graph_gate, dict) or graph_gate.get("passed") is not True
    ):
        reason = (
            str(graph_gate.get("reason") or "") if isinstance(graph_gate, dict) else ""
        )
        return False, reason or "multi-buffer CUDA Graph replay parity gate failed"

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
        bucket_detail = _format_bucket_medians_diagnostic(performance)
        return (
            False,
            f"speedup_factor {speedup} below minSpeedupRatio {thresholds.min_speedup_ratio}{bucket_detail}",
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

    if thresholds.min_speedup_ratio >= 1.0:
        ok_buckets, bucket_reason = _check_per_bucket_non_regression(performance)
        if not ok_buckets:
            return False, bucket_reason

    raw_eb_source = performance.get("engine_baseline_source")
    if raw_eb_source is None or raw_eb_source == "":
        if require_engine_native_baseline:
            return (
                False,
                (
                    "PYTORCH_FALLBACK_BASELINE_REJECTED: engine_native baseline is required "
                    "(got missing engine_baseline_source)"
                ),
            )
    else:
        if not isinstance(raw_eb_source, str):
            return False, "invalid engine_baseline_source"
        eb_source = raw_eb_source.strip()
        if eb_source == BASELINE_SOURCE_PYTORCH_FALLBACK:
            return (
                False,
                "PYTORCH_FALLBACK_BASELINE_REJECTED: evaluation used pytorch_fallback baseline",
            )
        if eb_source not in (
            BASELINE_SOURCE_ENGINE_NATIVE,
            BASELINE_SOURCE_PLUGIN_STOCK_REPLAY,
        ):
            return False, f"invalid engine_baseline_source: {eb_source!r}"
        if (
            require_engine_native_baseline
            and eb_source != BASELINE_SOURCE_ENGINE_NATIVE
        ):
            return (
                False,
                (
                    "PYTORCH_FALLBACK_BASELINE_REJECTED: engine_native baseline is required "
                    f"(got {eb_source!r})"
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


def _write_bytes_atomic(dest_path: Path, data: bytes) -> None:
    dest_path.parent.mkdir(parents=True, exist_ok=True)
    _unlink_report_if_exists(dest_path)
    tmp_path = dest_path.parent / f".{dest_path.name}.tmp.{os.getpid()}"
    tmp_path.write_bytes(data)
    os.replace(tmp_path, dest_path)


def _write_report_atomic(report_path: Path, report: dict[str, Any]) -> None:
    encoded = (
        json.dumps(report, indent=2, sort_keys=True, allow_nan=False) + "\n"
    ).encode("utf-8")
    _write_bytes_atomic(report_path, encoded)


def _resolve_verified_manifest_path(
    report_path: Path | str | None, out_root: Path
) -> Path | None:
    """Return ``<verified_dir>/dispatch-manifest.json`` when outside ``out_root``."""
    if report_path is None:
        return None
    verified_dir = Path(report_path).parent
    try:
        resolved_out = out_root.resolve(strict=True)
        resolved_verified = verified_dir.resolve()
        if resolved_verified == resolved_out or resolved_verified.is_relative_to(
            resolved_out
        ):
            return None
    except OSError:
        return None
    return verified_dir / "dispatch-manifest.json"


def _collect_entry_artifact_paths(entry: Mapping[str, Any]) -> set[str]:
    paths: set[str] = set()
    for field_name in ("libraryPath", "solutionPath", "tracePath", "sourcePath"):
        raw = entry.get(field_name)
        if isinstance(raw, str) and raw.strip():
            paths.add(raw.strip())
    dev_art = entry.get("deviceArtifact")
    if isinstance(dev_art, Mapping):
        for field_name in ("deviceBinaryPath", "launchTablePath"):
            raw = dev_art.get(field_name)
            if isinstance(raw, str) and raw.strip():
                paths.add(raw.strip())
    return paths


def _build_filtered_dispatch_manifest(
    manifest: Mapping[str, Any],
    passed_entries: Sequence[dict[str, Any]],
    dropped_entries: Sequence[dict[str, Any]],
) -> tuple[bytes, str]:
    """Build a filtered dispatch-manifest.json containing only passed entries and their checksums."""
    kept_files: set[str] = set()
    for entry in passed_entries:
        kept_files.update(_collect_entry_artifact_paths(entry))
    dropped_files: set[str] = set()
    for entry in dropped_entries:
        dropped_files.update(_collect_entry_artifact_paths(entry))
    dropped_only_files = dropped_files - kept_files

    filtered: dict[str, Any] = dict(manifest)
    filtered["entries"] = list(passed_entries)
    raw_checksums = manifest.get("checksums")
    if isinstance(raw_checksums, Mapping):
        filtered["checksums"] = {
            str(k).strip(): v
            for k, v in raw_checksums.items()
            if str(k).strip() not in dropped_only_files
        }
    encoded = (
        json.dumps(filtered, indent=2, sort_keys=True, allow_nan=False) + "\n"
    ).encode("utf-8")
    digest = f"sha256:{hashlib.sha256(encoded).hexdigest()}"
    return encoded, digest


_PHASE_C_SECURITY_FAILURE_MARKERS: tuple[str, ...] = (
    "seccomp",
    "pr_set_no_new_privs",
    "pr_set_seccomp",
    "refusing to import non-python or elf",
    "elf binary magic",
    "host shared librar",
    "dlopen",
    "hidden_hostcall_buffer",
    "cudadevrt",
    "cudalaunchdevice",
    "cudagetparameterbuffer",
    "verifier_cuda_rdc_forbidden",
    "verifier_cuda_cdp_forbidden",
    "verifier_rocm_hostcall_forbidden",
    "checksum mismatch",
    "escapes output root",
    "symlinks are forbidden",
    "hard-linked files are forbidden",
    "device_aot artifacts are disabled",
    "pytorch_fallback_baseline_rejected",
    "sigsys",
    "sigsegv",
    "sigkill",
    "sigabrt",
    "sigbus",
    "terminated by signal",
)

# Fail-closed allowlist of strictly per-entry non-security Phase C failures
# eligible to be dropped under partial-pass admission. Any unrecognized error,
# confinement kill, signal termination, or integrity violation fails closed.
_PHASE_C_MARGINAL_FAILURE_MARKERS: tuple[str, ...] = (
    "below minspeedupratio",
    "allclose check failed",
    "exceeds atol",
    "exceeds rtol",
    "cuda graph",
    "graph replay",
    "non-contiguous",
    "zero-token",
    "zero token",
    "launch_no_bucket",
    "token_range_no_bucket",
    "token_range_insufficient_traffic_coverage",
    "traffic_mass_blindspot",
    "admissibility_compiler_fusion_preserved",
    "admissibility_allreduce_fusion_preserved",
    "admissibility_zero_fx_call_sites",
    "admissibility_enforce_eager_blocks_graph_only",
    "admissibility_hook_guard_mismatch",
    "admissibility_rejected",
    "parity failed",
    "evaluation status is 'failed'",
    "evaluation status is 'incorrect'",
)


def _is_security_or_confinement_failure(
    reason: str, evaluation: Mapping[str, Any] | None = None
) -> bool:
    """Return True unless a Phase C failure matches a known non-security marginal failure."""
    candidates: list[str] = [reason]
    if isinstance(evaluation, Mapping):
        for key in ("error", "reason"):
            val = evaluation.get(key)
            if isinstance(val, str) and val:
                candidates.append(val)
    combined = "\n".join(candidates).lower()
    if any(marker in combined for marker in _PHASE_C_SECURITY_FAILURE_MARKERS):
        return True
    return not any(marker in combined for marker in _PHASE_C_MARGINAL_FAILURE_MARKERS)


def _build_verification_verdict(
    *,
    manifest: Mapping[str, Any],
    manifest_digest: str,
    raw_entries: Sequence[Any],
    ordered_reports: list[dict[str, Any]],
    passed_indices: set[int],
    passed_count: int,
    failed_count: int,
    batch_security_failure: bool,
    thresholds: VerificationThresholds,
    report_path: Path | str | None,
    verified_manifest_path: Path | None,
) -> tuple[VerificationResult, bytes | None]:
    """Assemble final VerificationResult and optional filtered dispatch-manifest bytes."""
    if passed_count > 0 and failed_count == 0:
        return (
            VerificationResult(
                overall_status="PASSED",
                dispatch_manifest_digest=manifest_digest,
                passed_count=passed_count,
                failed_count=0,
                thresholds=thresholds,
                entries=ordered_reports,
                error=None,
            ),
            None,
        )

    if (
        passed_count > 0
        and failed_count > 0
        and not batch_security_failure
        and report_path is not None
        and verified_manifest_path is not None
    ):
        passed_raw_entries = [
            raw_entries[i] for i in range(len(raw_entries)) if i in passed_indices
        ]
        dropped_raw_entries = [
            raw_entries[i] for i in range(len(raw_entries)) if i not in passed_indices
        ]
        filtered_bytes, filtered_digest = _build_filtered_dispatch_manifest(
            manifest, passed_raw_entries, dropped_raw_entries
        )
        for rep in ordered_reports:
            if not rep.get("passed"):
                rep["dropped"] = True
        return (
            VerificationResult(
                overall_status="PASSED",
                dispatch_manifest_digest=filtered_digest,
                passed_count=passed_count,
                failed_count=failed_count,
                thresholds=thresholds,
                entries=ordered_reports,
                error=None,
                partial_pass=True,
                dropped_count=failed_count,
                source_dispatch_manifest_digest=manifest_digest,
            ),
            filtered_bytes,
        )

    if passed_count == 0:
        error_msg = "Zero candidate kernels passed verification"
    elif not batch_security_failure and (
        report_path is None or verified_manifest_path is None
    ):
        error_msg = (
            "Partial-pass admission requires report_path in a directory distinct "
            "from and outside output_dir"
        )
    else:
        error_msg = (
            f"{failed_count} of {passed_count + failed_count} "
            "candidate kernel(s) failed verification"
        )
    return (
        VerificationResult(
            overall_status="FAILED",
            dispatch_manifest_digest=manifest_digest,
            passed_count=passed_count,
            failed_count=failed_count,
            thresholds=thresholds,
            entries=ordered_reports,
            error=error_msg,
        ),
        None,
    )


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
    entry_covered_ranges = _extract_entry_covered_token_ranges(entry)
    if entry_covered_ranges is not None:
        _validate_covered_ranges_against_launch_table(
            entry_covered_ranges, launch_table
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


def _enforce_entry_pre_exec_admissibility(
    *,
    out_root: Path,
    entry: Mapping[str, Any],
    raw_key: str,
    op_family: str,
    held_out: Sequence[Mapping[str, Any]],
    entry_capture_unit: Mapping[str, Any] | None,
    entry_launch_table: LaunchTable | None,
    entry_covered_ranges: Sequence[tuple[int, int | None]] | None,
    active_plugin: LoadedEnginePlugin | None,
    manifest_compat: Mapping[str, Any],
    max_workspace_bytes: int,
    enable_device_aot: bool,
    all_capture_units: Sequence[Mapping[str, Any]],
    unique_definitions: Sequence[Mapping[str, Any]],
    request_model_profile: Mapping[str, Any] | None,
    preloaded_manifest: Mapping[str, Any] | None = None,
    preloaded_status: Any = None,
) -> None:
    """Enforce probed traffic-mass coverage and optional plugin admissibility dry-run before execution."""
    if entry_launch_table is not None or entry_covered_ranges:
        _enforce_probed_traffic_mass_coverage(
            held_out,
            entry_launch_table,
            entry_covered_ranges,
            op_family=op_family,
            capture_unit=entry_capture_unit,
        )
    if (
        active_plugin is not None
        and active_plugin.verify_dispatch_admissibility is not None
    ):
        dry_res = _verify_plugin_dispatch_dry_run(
            out_root,
            entry,
            entry_capture_unit,
            held_out,
            active_plugin,
            manifest_compat=manifest_compat,
            max_workspace_bytes=max_workspace_bytes,
            enable_device_aot=enable_device_aot,
            capture_units=all_capture_units,
            definitions=unique_definitions,
            model_profile=request_model_profile,
            preloaded_manifest=preloaded_manifest,
            preloaded_status=preloaded_status,
        )
        if not dry_res.get("passed"):
            raise RuntimeError(
                str(
                    dry_res.get("reason")
                    or f"ADMISSIBILITY_REJECTED: dispatch admissibility dry-run failed for {raw_key}"
                )
            )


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
    require_engine_native_baseline: bool | None = None,
    allowed_unlisted_files: frozenset[str] = frozenset(),
    engine_plugin: LoadedEnginePlugin | None = None,
) -> VerificationResult:
    """Validate dispatch-manifest.json (v1/v2), audit device ELFs & tree, execute candidates, and write report."""
    in_root = Path(input_dir)
    out_root = Path(output_dir)
    verified_manifest_path = _resolve_verified_manifest_path(report_path, out_root)
    _unlink_report_if_exists(report_path)
    _unlink_report_if_exists(verified_manifest_path)

    def _finalize(
        result: VerificationResult,
        *,
        filtered_manifest_bytes: bytes | None = None,
    ) -> VerificationResult:
        if report_path is not None:
            if filtered_manifest_bytes is not None:
                if verified_manifest_path is None:
                    raise RuntimeError(
                        "Cannot write filtered dispatch-manifest.json when report_path shares output_dir"
                    )
                _write_bytes_atomic(verified_manifest_path, filtered_manifest_bytes)
            else:
                _unlink_report_if_exists(verified_manifest_path)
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
        eff_require_native_baseline = _resolve_require_engine_native_baseline(
            require_engine_native_baseline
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
        max_kernels_per_generation: int | None = None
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
                raw_max_kernels = forge_request.get("maxKernelsPerGeneration")
                if raw_max_kernels is not None:
                    if (
                        isinstance(raw_max_kernels, bool)
                        or not isinstance(raw_max_kernels, int)
                        or raw_max_kernels < 0
                        or raw_max_kernels > MAX_KERNELS_PER_GENERATION_LIMIT
                    ):
                        raise ValueError(
                            "forge-request.json maxKernelsPerGeneration must be an integer "
                            f"between 1 and {MAX_KERNELS_PER_GENERATION_LIMIT} when set "
                            f"(0 or omitted means uncapped), got {raw_max_kernels!r}"
                        )
                    max_kernels_per_generation = raw_max_kernels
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

        if (
            max_kernels_per_generation is not None
            and max_kernels_per_generation > 0
            and len(raw_entries) > max_kernels_per_generation
        ):
            return _finalize(
                VerificationResult(
                    overall_status="FAILED",
                    dispatch_manifest_digest=manifest_digest,
                    passed_count=0,
                    failed_count=0,
                    thresholds=thresholds,
                    error=(
                        f"dispatch-manifest.json contains {len(raw_entries)} candidate entries, "
                        f"exceeding forge request maxKernelsPerGeneration {max_kernels_per_generation}"
                    ),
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
            active_plugin = (
                engine_plugin if engine_plugin is not None else load_engine_plugin()
            )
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
        request_model_profile = _extract_request_model_profile(forge_request)
        unique_definitions = _unique_definitions(definitions)
        all_capture_units = list(capture_units.values())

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
                LaunchTable | None,
                list[tuple[int, int | None]] | None,
            ]
        ] = []
        passed_count = 0
        failed_count = 0
        batch_security_failure = False
        seen_keys: set[str] = set()

        for idx, entry in enumerate(raw_entries):
            if not isinstance(entry, dict):
                failed_count += 1
                batch_security_failure = True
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
                    allow_capture_units=True,
                )
                if raw_key in seen_keys:
                    raise ValueError(
                        f"Duplicate localKernelKey in dispatch-manifest.json: {raw_key!r}"
                    )
                seen_keys.add(raw_key)
                is_capture_op, entry_capture_unit = _validate_entry_op_and_capture_unit(
                    raw_key=raw_key,
                    parsed_key=parsed_key,
                    entry=entry,
                    capture_units=capture_units,
                    active_plugin=active_plugin,
                    require_plugin=executor is None,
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

                entry_launch_table: LaunchTable | None = None
                if artifact_format == ARTIFACT_FORMAT_DEVICE_AOT:
                    _bin_file, _lt_file, entry_launch_table = (
                        _validate_device_aot_entry(
                            entry=entry,
                            out_root=out_root,
                            manifest_compat=manifest_compat,
                            manifest_checksums=manifest_checksums,
                            max_file_bytes=max_file_bytes,
                            max_workspace_bytes=eff_max_ws,
                            tool_output_provider=tool_output_provider,
                        )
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
                _validate_destination_passing_style(dps_flag)
                entry_covered_ranges = _extract_entry_covered_token_ranges(entry)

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
                        entry_launch_table,
                        entry_covered_ranges,
                    )
                )
            except Exception as exc:
                failed_count += 1
                batch_security_failure = True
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
                    allowed_unlisted_files=allowed_unlisted_files,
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

        preloaded_dispatch_status: Any = None
        if (
            validated_entries
            and active_plugin is not None
            and active_plugin.verify_dispatch_admissibility is not None
        ):
            preloaded_dispatch_status = _preload_dispatch_status(
                out_root,
                manifest_compat=manifest_compat,
                enable_device_aot=eff_enable_device_aot,
                max_workspace_bytes=eff_max_ws,
                active_plugin=active_plugin,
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
            entry_launch_table: LaunchTable | None,
            entry_covered_ranges: list[tuple[int, int | None]] | None,
        ) -> tuple[bool, dict[str, Any]]:
            try:
                _enforce_entry_pre_exec_admissibility(
                    out_root=out_root,
                    entry=entry,
                    raw_key=raw_key,
                    op_family=parsed_key["op_family"],
                    held_out=held_out,
                    entry_capture_unit=entry_capture_unit,
                    entry_launch_table=entry_launch_table,
                    entry_covered_ranges=entry_covered_ranges,
                    active_plugin=active_plugin,
                    manifest_compat=manifest_compat,
                    max_workspace_bytes=eff_max_ws,
                    enable_device_aot=eff_enable_device_aot,
                    all_capture_units=all_capture_units,
                    unique_definitions=unique_definitions,
                    request_model_profile=request_model_profile,
                    preloaded_manifest=manifest,
                    preloaded_status=preloaded_dispatch_status,
                )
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
                        require_engine_native_baseline=eff_require_native_baseline,
                    )
                ok, reason = _evaluate_candidate_verdict(
                    evaluation,
                    thresholds,
                    require_engine_native_baseline=eff_require_native_baseline,
                )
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
        passed_indices: set[int] = set()
        for item in validated_entries:
            ok, rep = _run_one_validated_entry(*item)
            if ok:
                passed_count += 1
                passed_indices.add(item[0])
            else:
                failed_count += 1
                eval_obj = rep.get("evaluation")
                if _is_security_or_confinement_failure(
                    str(rep.get("reason") or ""),
                    eval_obj if isinstance(eval_obj, Mapping) else None,
                ):
                    batch_security_failure = True
            entry_reports[item[0]] = rep

        ordered_reports = [r for r in entry_reports if r is not None]
        verdict, filtered_bytes = _build_verification_verdict(
            manifest=manifest,
            manifest_digest=manifest_digest,
            raw_entries=raw_entries,
            ordered_reports=ordered_reports,
            passed_indices=passed_indices,
            passed_count=passed_count,
            failed_count=failed_count,
            batch_security_failure=batch_security_failure,
            thresholds=thresholds,
            report_path=report_path,
            verified_manifest_path=verified_manifest_path,
        )
        return _finalize(verdict, filtered_manifest_bytes=filtered_bytes)
    except BaseException:
        _unlink_report_if_exists(report_path)
        _unlink_report_if_exists(verified_manifest_path)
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
    mutable: bool = False,
    timing_mode: str = TIMING_MODE_EAGER,
    cuda_sync: Callable[[], Any] | None = None,
) -> tuple[list[float], list[float], Any]:
    samples: list[float] = []
    host_samples: list[float] = []
    captured_out: Any = None
    capture_snapshot: list[Any] | None = None
    if graph_reps > 1 and 0 <= capture_iter < len(batches):
        capture_snapshot = _clone_tensors(torch_mod, batches[capture_iter])

    # For read-only ops in CUDA/HIP graph modes, bind one static input set across all
    # timed replays so static_args stay resident without per-iteration dst.copy_(src)
    # MALL pollution. Keep distinct per-iteration inputs in eager mode so Python-source
    # candidates cannot cheat via value memoization.
    is_graph_mode = (
        timing_mode
        in (
            TIMING_MODE_COLD_L2_GRAPH,
            TIMING_MODE_HOT_L2_GRAPH,
            TIMING_MODE_GRAPH,
        )
        and getattr(timer, "_graph_cache", None) is not None
    )
    static_readonly_args: list[Any] | None = None
    if not mutable and is_graph_mode and batches:
        ref_idx = capture_iter if 0 <= capture_iter < len(batches) else 0
        static_readonly_args = batches[ref_idx]

    for b_iter, batch_args in enumerate(batches):
        call_args = (
            static_readonly_args if static_readonly_args is not None else batch_args
        )
        ms, out = timer(cand_fn, call_args)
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
    engine_plugin: LoadedEnginePlugin | None = None,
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
            torch_mod,
            _load_tensor_payload(
                torch_mod,
                Path(zero_path),
                device=device,
                engine_plugin=engine_plugin,
            ),
        )
        z_out = cand_fn(*z_args)
        del z_args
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
        nc_loaded = _load_tensor_payload(
            torch_mod,
            Path(nc_in_path),
            device=device,
            engine_plugin=engine_plugin,
        )
        nc_cloned = _clone_tensors(torch_mod, nc_loaded)
        del nc_loaded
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
        nc_out = _run_with_guard_row_canary(
            torch_mod,
            cand_fn,
            nc_args,
            cuda_sync=cuda_sync,
            label="graph_gate:non_contiguous",
        )
        del nc_args, nc_cloned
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
                torch_mod,
                _load_tensor_payload(
                    torch_mod,
                    Path(p),
                    device=device,
                    engine_plugin=engine_plugin,
                ),
            )
            for p in bk_init
        ]
        _verify_distinct_buffer_ptrs(bk_bufs)
        static_buckets.append(bk_bufs)
        static_ptrs.append([_snapshot_buffer_ptrs(b) for b in bk_bufs])

    warm_outs: list[list[Any]] = []
    for bk_bufs in static_buckets:
        bk_warm: list[Any] = []
        for buf in bk_bufs:
            bk_warm.append(cand_fn(*buf))
        warm_outs.append(bk_warm)
    if callable(cuda_sync):
        cuda_sync()

    pool_fn = getattr(cuda_mod, "graph_pool_handle", None)
    shared_pool = pool_fn() if callable(pool_fn) else None

    graphs: list[list[Any]] = []
    static_outs: list[list[Any]] = []
    static_guards: list[list[list[tuple[str, Any, int, tuple[str, Any]]]]] = []
    for bk_idx, bk_bufs in enumerate(static_buckets):
        bk_graphs: list[Any] = []
        bk_outs: list[Any] = []
        bk_guards: list[list[tuple[str, Any, int, tuple[str, Any]]]] = []
        for buf_idx, buf in enumerate(bk_bufs):
            out_kwargs, guards = _extract_guardable_output_kwargs(
                cand_fn, warm_outs[bk_idx][buf_idx], buf, torch_mod
            )
            g = graph_cls()
            ctx = (
                graph_ctx(g, pool=shared_pool)
                if shared_pool is not None
                else graph_ctx(g)
            )
            with ctx:
                bk_outs.append(
                    cand_fn(*buf, **out_kwargs) if out_kwargs else cand_fn(*buf)
                )
            bk_graphs.append(g)
            bk_guards.append(guards)
        graphs.append(bk_graphs)
        static_outs.append(bk_outs)
        static_guards.append(bk_guards)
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
                    engine_plugin=engine_plugin,
                )
                for dst, src in zip(
                    static_buckets[bk_idx][buf_idx], src_args, strict=True
                ):
                    copy_fn = getattr(dst, "copy_", None)
                    if callable(copy_fn):
                        copy_fn(src)
                del src_args
                if (
                    _snapshot_buffer_ptrs(static_buckets[bk_idx][buf_idx])
                    != static_ptrs[bk_idx][buf_idx]
                ):
                    raise RuntimeError("Static graph buffer data_ptr mutated")
                for _g_name, backing, _valid_rows, poison_spec in static_guards[bk_idx][
                    buf_idx
                ]:
                    _repoison_guard_row_backing(backing, poison_spec)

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
            for g_name, backing, valid_rows, poison_spec in static_guards[bk_idx][
                buf_idx
            ]:
                _check_guard_row_canary(
                    backing,
                    valid_rows,
                    poison_spec,
                    torch_mod,
                    label=(
                        f"graph bucket={bk_idx} buffer={buf_idx} round={r_idx} "
                        f"out={g_name}"
                    ),
                )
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
    hot_lead_buf: Any | None = None,
    cuda_sync: Callable[[], Any] | None,
    is_rocm: bool = False,
) -> None:
    """Measure pure L2-flush/stream-lead + mutable-input-restore overhead without calling candidate."""
    del is_rocm
    if not batches:
        return
    scratch = _clone_tensors(torch_mod, batches[0]) if mutable else []
    for b_idx in range(min(iters, len(batches))):
        if mutable:
            for dst, src in zip(scratch, batches[b_idx], strict=True):
                copy_fn = getattr(dst, "copy_", None)
                if callable(copy_fn) and src is not dst:
                    copy_fn(src)
        if mode == TIMING_MODE_COLD_L2_GRAPH:
            _flush_l2_cache(l2_flush_buf, torch_mod)
        elif mode == TIMING_MODE_HOT_L2_GRAPH and hot_lead_buf is not None:
            _flush_l2_cache_async(hot_lead_buf, torch_mod)
        if callable(cuda_sync):
            cuda_sync()


def _execute_child_rotating_ptrs(
    torch_mod: Any,
    cand_fn: Callable[..., Any],
    cmd: dict[str, Any],
    *,
    device: str,
    cuda_sync: Callable[[], Any] | None,
    engine_plugin: LoadedEnginePlugin | None = None,
) -> None:
    """Load distinct input buffer allocations and execute sequentially."""
    in_paths = [Path(str(p)) for p in (cmd.get("input_paths") or ())]
    out_paths = [Path(str(p)) for p in (cmd.get("output_paths") or ())]
    if len(in_paths) != len(out_paths):
        raise RuntimeError("verify_rotating_ptrs input_paths/output_paths mismatch")
    if not in_paths:
        return

    first_recipe = _read_seeded_recipe_if_present(in_paths[0])
    is_large = (
        first_recipe is not None
        and first_recipe.estimated_bytes > LARGE_BENCH_BUFFER_THRESHOLD_BYTES
    )
    if is_large:
        # Keep a sliding window of 2 live GPU buffer sets so allocator addresses cannot
        # recycle back-to-back while bounding peak VRAM on large MoE weight tensors.
        prev_buf: list[Any] | None = None
        for in_p, out_path in zip(in_paths, out_paths, strict=True):
            cur_buf = _clone_tensors(
                torch_mod,
                _load_tensor_payload(
                    torch_mod, in_p, device=device, engine_plugin=engine_plugin
                ),
            )
            out = cand_fn(*cur_buf)
            if out is None:
                raise RuntimeError(
                    "RUNTIME_ERROR: candidate returned None during rotating-pointer verification"
                )
            if callable(cuda_sync):
                cuda_sync()
            _save_tensor_payload(
                torch_mod, _clone_output_tree(torch_mod, out), out_path
            )
            prev_buf = cur_buf
        del prev_buf
        return

    # Keep all loaded buffer sets alive concurrently so allocators cannot recycle addresses.
    live_buffers = [
        _clone_tensors(
            torch_mod,
            _load_tensor_payload(
                torch_mod, p, device=device, engine_plugin=engine_plugin
            ),
        )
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
        is_rocm_child = _is_rocm_torch(torch)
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
        default_mode = str(init_spec.get("timing_mode") or TIMING_MODE_EAGER).lower()
        default_graph_reps = max(1, int(init_spec.get("graph_reps", 1)))
        default_mutable = bool(
            init_spec.get("mutable", child_op_family in MUTABLE_OP_FAMILIES)
        )
        _validate_destination_passing_style(dps_mode)
        # Load trusted staged engine plugin BEFORE seccomp confinement and candidate load
        # so large seeded GPU-native recipes can materialize directly on GPU inside child.
        child_plugin: LoadedEnginePlugin | None = None
        with contextlib.suppress(EnginePluginLoadError):
            child_plugin = load_engine_plugin()
        l2_flush_buf = (
            _allocate_l2_flush_buffer(torch, device)
            if default_mode == TIMING_MODE_COLD_L2_GRAPH
            else None
        )
        hot_lead_buf: Any | None = None
        timers_by_cfg: dict[
            tuple[str, int, bool],
            Callable[[Callable[..., Any], list[Any]], tuple[float, Any]],
        ] = {}
        active_timer_wl_idx: int | None = None

        def _clear_child_timers() -> None:
            nonlocal active_timer_wl_idx
            for timer_fn in timers_by_cfg.values():
                clear_fn = getattr(timer_fn, "clear_cache", None)
                if callable(clear_fn):
                    with contextlib.suppress(Exception):
                        clear_fn()
            timers_by_cfg.clear()
            active_timer_wl_idx = None
            gc.collect()

        def _ensure_l2_flush_buf(req_mode: str) -> Any | None:
            nonlocal l2_flush_buf
            if req_mode == TIMING_MODE_COLD_L2_GRAPH and l2_flush_buf is None:
                l2_flush_buf = _allocate_l2_flush_buffer(torch, device)
            return l2_flush_buf

        def _ensure_hot_lead_buf(req_mode: str) -> Any | None:
            nonlocal hot_lead_buf
            if req_mode == TIMING_MODE_HOT_L2_GRAPH and hot_lead_buf is None:
                hot_lead_buf = _allocate_hot_l2_lead_buffer(torch, device)
            return hot_lead_buf

        def _get_timer(
            req_mode: str,
            req_reps: int,
            req_mutable: bool,
            *,
            wl_idx: int | None = None,
        ) -> Callable[[Callable[..., Any], list[Any]], tuple[float, Any]]:
            nonlocal active_timer_wl_idx
            cfg = (req_mode, req_reps, req_mutable)
            if (
                wl_idx is not None
                and active_timer_wl_idx is not None
                and wl_idx != active_timer_wl_idx
            ) or (timers_by_cfg and cfg not in timers_by_cfg):
                # Enforce at most 1 live CUDAGraph / hipGraphExec_t across buckets and modes.
                _clear_child_timers()
            buf = _ensure_l2_flush_buf(req_mode)
            lead_buf = _ensure_hot_lead_buf(req_mode)
            if cfg not in timers_by_cfg:
                timers_by_cfg[cfg] = _make_call_timer(
                    torch,
                    device,
                    mode=req_mode,
                    graph_reps=req_reps,
                    mutable=req_mutable,
                    l2_flush_buf=buf,
                    hot_lead_buf=lead_buf,
                    fail_closed_graph=req_mode
                    in (
                        TIMING_MODE_COLD_L2_GRAPH,
                        TIMING_MODE_HOT_L2_GRAPH,
                        TIMING_MODE_GRAPH,
                    ),
                    check_empty_graph=True,
                )
            if wl_idx is not None:
                active_timer_wl_idx = wl_idx
            return timers_by_cfg[cfg]
    except BaseException:
        _close_pipes()
        raise

    def _run_loop(
        raw_cand_fn: Callable[..., Any],
        on_post_warmup: Callable[[], None] | None = None,
    ) -> None:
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
                if op == "warmup_clock":
                    wakeup_res = run_gpu_clock_wakeup(
                        torch,
                        device=device,
                        target_duration_ms=float(
                            cmd.get("target_duration_ms", DEFAULT_GPU_CLOCK_WAKEUP_MS)
                        ),
                        min_launches=int(
                            cmd.get(
                                "min_launches", DEFAULT_GPU_CLOCK_WAKEUP_MIN_LAUNCHES
                            )
                        ),
                    )
                    _write_json_line(
                        out_fd,
                        {"ok": True, "req_id": req_id, "wakeup": wakeup_res},
                        write_fn=os_write,
                    )
                    continue
                if op == "clear_timers":
                    _clear_child_timers()
                    if callable(cuda_sync):
                        cuda_sync()
                    _write_json_line(
                        out_fd, {"ok": True, "req_id": req_id}, write_fn=os_write
                    )
                    continue
                if op == "graph_gate":
                    _clear_child_timers()
                    if on_post_warmup is not None:
                        on_post_warmup()
                    _execute_child_graph_gate(
                        torch,
                        cand_fn,
                        cmd,
                        device=device,
                        cuda_sync=cuda_sync,
                        engine_plugin=child_plugin,
                    )
                    _write_json_line(
                        out_fd, {"ok": True, "req_id": req_id}, write_fn=os_write
                    )
                    continue

                wl_idx = int(cmd["workload"])
                if op == "warmup":
                    in_path = Path(str(cmd["input_path"]))
                    loaded = _load_tensor_payload(
                        torch, in_path, device=device, engine_plugin=child_plugin
                    )
                    cand_args = _clone_tensors(torch, loaded)
                    del loaded
                    cand_fn(*cand_args)
                    del cand_args
                    if callable(cuda_sync):
                        cuda_sync()
                    if on_post_warmup is not None and not bool(
                        cmd.get("defer_seccomp_tighten", False)
                    ):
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
                    capture_iter = int(cmd.get("capture_iter", -1))
                    first_recipe = _read_seeded_recipe_if_present(
                        Path(str(raw_paths[0]))
                    )
                    if (
                        first_recipe is not None
                        and first_recipe.estimated_bytes
                        > LARGE_BENCH_BUFFER_THRESHOLD_BYTES
                        and len(raw_paths) > 2
                    ):
                        cap_idx = (
                            capture_iter if 0 <= capture_iter < len(raw_paths) else 0
                        )
                        alt_idx = 1 if cap_idx == 0 else 0
                        cap_buf = _clone_tensors(
                            torch,
                            _load_tensor_payload(
                                torch,
                                Path(str(raw_paths[cap_idx])),
                                device=device,
                                engine_plugin=child_plugin,
                            ),
                        )
                        alt_buf = _clone_tensors(
                            torch,
                            _load_tensor_payload(
                                torch,
                                Path(str(raw_paths[alt_idx])),
                                device=device,
                                engine_plugin=child_plugin,
                            ),
                        )
                        batches = [
                            cap_buf if idx == cap_idx else alt_buf
                            for idx in range(len(raw_paths))
                        ]
                    else:
                        batches = [
                            _clone_tensors(
                                torch,
                                _load_tensor_payload(
                                    torch,
                                    Path(str(p)),
                                    device=device,
                                    engine_plugin=child_plugin,
                                ),
                            )
                            for p in raw_paths
                        ]
                    precloned_by_wl[wl_idx] = batches
                    prep_mode = str(cmd.get("mode") or default_mode).strip().lower()
                    prep_reps = (
                        AMORTIZED_HOT_GRAPH_REPS
                        if prep_mode == TIMING_MODE_HOT_L2_GRAPH
                        else default_graph_reps
                    )
                    prep_mutable = (
                        False
                        if prep_mode == TIMING_MODE_HOT_L2_GRAPH
                        else default_mutable
                    )
                    if (
                        is_rocm_child
                        and batches
                        and prep_mode
                        in (
                            TIMING_MODE_COLD_L2_GRAPH,
                            TIMING_MODE_HOT_L2_GRAPH,
                            TIMING_MODE_GRAPH,
                        )
                    ):
                        _ = _get_timer(
                            prep_mode, prep_reps, prep_mutable, wl_idx=wl_idx
                        )(cand_fn, _clone_tensors(torch, batches[0]))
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
                    cal_flush_buf = _ensure_l2_flush_buf(cal_mode)
                    cal_hot_lead_buf = _ensure_hot_lead_buf(cal_mode)
                    batches = precloned_by_wl.get(wl_idx) or []
                    _execute_child_calibrate_overhead(
                        torch,
                        batches,
                        iters=cal_iters,
                        mode=cal_mode,
                        mutable=cal_mutable,
                        l2_flush_buf=cal_flush_buf,
                        hot_lead_buf=cal_hot_lead_buf,
                        cuda_sync=cuda_sync,
                        is_rocm=is_rocm_child,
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
                    active_timer = _get_timer(
                        req_mode, req_reps, req_mutable, wl_idx=wl_idx
                    )
                    samples, host_samples, captured_out = _execute_timed_batches(
                        active_timer,
                        cand_fn,
                        batches,
                        capture_iter,
                        torch,
                        graph_reps=req_reps,
                        mutable=req_mutable,
                        timing_mode=req_mode,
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
                    # Destroy per-bucket graph_cache immediately after capturing output
                    # so Child never hoards hipGraphExec_t handles across wl_idx = 0..N-1.
                    _clear_child_timers()
                    _write_json_line(
                        out_fd, {"ok": True, "req_id": req_id}, write_fn=os_write
                    )
                elif op in ("verify_unseen", "verify_stress"):
                    if on_post_warmup is not None:
                        on_post_warmup()
                    in_path = Path(str(cmd["input_path"]))
                    out_path = Path(str(cmd["output_path"]))
                    loaded = _load_tensor_payload(
                        torch, in_path, device=device, engine_plugin=child_plugin
                    )
                    cand_args = _clone_tensors(torch, loaded)
                    del loaded
                    out = _run_with_guard_row_canary(
                        torch,
                        cand_fn,
                        cand_args,
                        cuda_sync=cuda_sync,
                        label=f"wl={wl_idx}:{op}",
                    )
                    del cand_args
                    if out is None:
                        raise RuntimeError(
                            f"RUNTIME_ERROR: candidate returned None during {op}"
                        )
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
                        torch,
                        cand_fn,
                        cmd,
                        device=device,
                        cuda_sync=cuda_sync,
                        engine_plugin=child_plugin,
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

        # Apply best-effort GPU-local NUMA CPU affinity strictly BEFORE installing seccomp.
        apply_gpu_local_cpu_affinity(
            device_index=_resolve_active_cuda_device_index(torch_mod)
        )

        artifact_format = str(
            init_spec.get("artifact_format") or ARTIFACT_FORMAT_PYTHON_SOURCE
        )
        if artifact_format == ARTIFACT_FORMAT_DEVICE_AOT:
            # Confine device_aot child with full seccomp-BPF strictly BEFORE loading candidate.
            install_seccomp(include_exec_fork=True)
            raw_launch_contract = init_spec.get("launch_contract")
            if raw_launch_contract is not None and not isinstance(
                raw_launch_contract, Mapping
            ):
                raise LaunchContractError(
                    "init_spec launch_contract must be a mapping when provided"
                )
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
                definition=(
                    init_spec.get("definition")
                    if isinstance(init_spec.get("definition"), Mapping)
                    else None
                ),
                capture_unit=(
                    init_spec.get("capture_unit")
                    if isinstance(init_spec.get("capture_unit"), Mapping)
                    else None
                ),
                launch_contract=raw_launch_contract,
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
            scale_atol_by_rms=bool(
                th_raw.get("scale_atol_by_rms", DEFAULT_SCALE_ATOL_BY_RMS)
            ),
            max_rel_l2=(
                None
                if "max_rel_l2" in th_raw and th_raw["max_rel_l2"] is None
                else float(th_raw.get("max_rel_l2", DEFAULT_MAX_REL_L2))
            ),
        )
        dev_bin_raw = spec.get("device_binary_path")
        lt_raw = spec.get("launch_table_path")
        raw_cu = spec.get("capture_unit")
        capture_unit = (
            validate_capture_unit(raw_cu) if isinstance(raw_cu, dict) else None
        )
        active_plugin = load_engine_plugin() if capture_unit is not None else None
        raw_ctr = spec.get("covered_token_ranges")
        covered_token_ranges: list[tuple[int, int | None]] | None = None
        if raw_ctr is not None:
            if not isinstance(raw_ctr, list):
                raise ValueError("covered_token_ranges must be a list")
            raw_pairs: list[tuple[Any, Any]] = []
            for pair in raw_ctr:
                if not isinstance(pair, list) or len(pair) != 2:
                    raise ValueError("covered_token_ranges entries must be [min, max]")
                raw_pairs.append((pair[0], pair[1]))
            covered_token_ranges = _validate_covered_token_range_pairs(raw_pairs)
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
            require_engine_native_baseline=spec.get("require_engine_native_baseline"),
            covered_token_ranges=covered_token_ranges,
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


def _parse_seed_eval_latencies(
    path: Path,
) -> dict[str, dict[str, float] | float]:
    """Parse optional seed_eval_latencies.json into {key: {bucket: us} | scalar_us}."""
    raw = _load_json_file(path)
    out: dict[str, dict[str, float] | float] = {}
    if isinstance(raw.get("entries"), list):
        for item in raw["entries"]:
            if not isinstance(item, Mapping):
                continue
            key = str(item.get("localKernelKey") or item.get("key") or "").strip()
            if not key:
                continue
            buckets = item.get("buckets")
            if isinstance(buckets, list):
                bmap: dict[str, float] = {}
                for b in buckets:
                    if not isinstance(b, Mapping):
                        continue
                    bkey = str(b.get("bucketKey") or b.get("bucket") or "").strip()
                    lat = b.get("latencyUs", b.get("cand_us"))
                    if (
                        bkey
                        and not isinstance(lat, bool)
                        and isinstance(lat, (int, float))
                        and math.isfinite(float(lat))
                        and float(lat) > 0.0
                    ):
                        bmap[bkey] = float(lat)
                if bmap:
                    out[key] = bmap
                    continue
            scalar = item.get("latencyUs", item.get("cand_us"))
            if (
                not isinstance(scalar, bool)
                and isinstance(scalar, (int, float))
                and math.isfinite(float(scalar))
                and float(scalar) > 0.0
            ):
                out[key] = float(scalar)
        return out

    for k, v in raw.items():
        key = str(k).strip()
        if not key or key in ("schemaVersion", "measurementContractVersion"):
            continue
        if isinstance(v, Mapping):
            bmap = {}
            for bk, bv in v.items():
                if (
                    not isinstance(bv, bool)
                    and isinstance(bv, (int, float))
                    and math.isfinite(float(bv))
                    and float(bv) > 0.0
                ):
                    bmap[str(bk).strip()] = float(bv)
            if bmap:
                out[key] = bmap
        elif (
            not isinstance(v, bool)
            and isinstance(v, (int, float))
            and math.isfinite(float(v))
            and float(v) > 0.0
        ):
            out[key] = float(v)
    return out


def _extract_request_model_profile(
    forge_request: Mapping[str, Any] | None,
) -> dict[str, Any] | None:
    if not isinstance(forge_request, Mapping):
        return None
    for key in ("modelProfile", "model_profile"):
        raw = forge_request.get(key)
        if isinstance(raw, Mapping):
            return dict(raw)
    return None


def _unique_definitions(
    definitions: Mapping[str, dict[str, Any]],
) -> list[dict[str, Any]]:
    seen_ids: set[int] = set()
    out: list[dict[str, Any]] = []
    for obj in definitions.values():
        oid = id(obj)
        if oid not in seen_ids:
            seen_ids.add(oid)
            out.append(obj)
    return out


def _extract_admissibility_entry_payload(
    raw_res: Mapping[str, Any], raw_key: str
) -> Mapping[str, Any]:
    entries = raw_res.get("entries")
    if isinstance(entries, list):
        for item in entries:
            if not isinstance(item, Mapping):
                continue
            item_key = str(
                item.get("localKernelKey") or item.get("local_kernel_key") or ""
            ).strip()
            if item_key == raw_key:
                return item
    return raw_res


def _preload_dispatch_status(
    bundle_root: Path,
    *,
    manifest_compat: Mapping[str, Any],
    enable_device_aot: bool | None,
    max_workspace_bytes: int,
    active_plugin: LoadedEnginePlugin | None,
) -> Any:
    """Load KernelLoadStatus once per bundle for reuse across multi-entry admissibility dry-runs."""
    from gpustack_engine_sentinel.kernel_loader import load_kernel_dispatch_manifest

    return load_kernel_dispatch_manifest(
        str(bundle_root),
        engine=str(manifest_compat.get("engine") or "") or None,
        engine_version=str(manifest_compat.get("engineVersion") or "") or None,
        manufacturer=str(manifest_compat.get("manufacturer") or "") or None,
        architecture=str(manifest_compat.get("architecture") or "") or None,
        enable_device_aot=enable_device_aot,
        max_workspace_bytes=max_workspace_bytes,
        allow_capture_units=True,
        engine_plugin=active_plugin,
    )


def _verify_plugin_dispatch_dry_run(
    bundle_root: Path,
    entry: Mapping[str, Any],
    capture_unit: Mapping[str, Any] | None,
    workloads: Sequence[Mapping[str, Any]],
    active_plugin: LoadedEnginePlugin | None,
    *,
    manifest_compat: Mapping[str, Any],
    max_workspace_bytes: int,
    enable_device_aot: bool | None = None,
    capture_units: Sequence[Mapping[str, Any]] = (),
    definitions: Sequence[Mapping[str, Any]] = (),
    model_profile: Mapping[str, Any] | None = None,
    preloaded_manifest: Mapping[str, Any] | None = None,
    preloaded_status: Any = None,
) -> dict[str, Any]:
    """Verify bundle dispatch admissibility via plugin dry-run with legacy fallback."""
    from gpustack_engine_sentinel.kernel_loader import (
        DispatchPathCounters,
        KernelDispatchRegistry,
        PluginDeviceLauncherAdapter,
    )

    raw_key = str(entry.get("localKernelKey") or "").strip()
    op_family = ""
    with contextlib.suppress(ValueError):
        op_family = parse_local_kernel_key(raw_key, allow_capture_units=True)[
            "op_family"
        ]

    loaded_base = (
        preloaded_status
        if preloaded_status is not None
        else _preload_dispatch_status(
            bundle_root,
            manifest_compat=manifest_compat,
            enable_device_aot=enable_device_aot,
            max_workspace_bytes=max_workspace_bytes,
            active_plugin=active_plugin,
        )
    )
    if loaded_base.kernel_load_error or raw_key not in loaded_base.overrides:
        return {
            "applicable_invocations": 0,
            "shape_mismatches": 0,
            "runtime_fallbacks": 1,
            "admissible": False,
            "traffic_mass_ok": False,
            "passed": False,
            "reason": (
                f"ADMISSIBILITY_REJECTED: kernel dispatch manifest failed to load {raw_key!r} "
                f"(error={loaded_base.kernel_load_error!r})"
            ),
        }

    # Isolate per-entry mutable stats, handles, and override path counters when reusing
    # a preloaded KernelLoadStatus so dry-run hits on one entry cannot leak into another.
    base_ov = loaded_base.overrides[raw_key]
    if dataclasses.is_dataclass(base_ov) and hasattr(base_ov, "_path_counters"):
        isolated_ov = dataclasses.replace(
            base_ov, _path_counters=DispatchPathCounters()
        )
    else:
        isolated_ov = copy.copy(base_ov)
    loaded = (
        dataclasses.replace(
            loaded_base,
            loaded_kernel_keys=[raw_key],
            overrides={raw_key: isolated_ov},
            dispatch_stats={},
            path_counters={},
            plugin_dispatch_handles=[],
            plugin_diagnostic_bindings=[],
        )
        if dataclasses.is_dataclass(loaded_base)
        else loaded_base
    )

    registry = KernelDispatchRegistry()
    registry._status = loaded
    for k in loaded.loaded_kernel_keys:
        registry._stats_for_unlocked(k)

    adapter = PluginDeviceLauncherAdapter(registry, loaded)
    manifest_copy = (
        copy.deepcopy(dict(preloaded_manifest))
        if preloaded_manifest is not None
        else json.loads(
            (bundle_root / "dispatch-manifest.json").read_text(encoding="utf-8")
        )
    )
    single_entry_manifest = copy.deepcopy(manifest_copy)
    single_entry_manifest["entries"] = [copy.deepcopy(dict(entry))]

    eff_capture_units = copy.deepcopy(
        list(capture_units)
        if capture_units
        else ([dict(capture_unit)] if capture_unit is not None else [])
    )
    eff_workloads = [copy.deepcopy(dict(wl)) for wl in workloads]
    eff_definitions = [copy.deepcopy(dict(d)) for d in definitions]
    eff_model_profile = (
        copy.deepcopy(dict(model_profile)) if model_profile is not None else None
    )

    if (
        active_plugin is not None
        and active_plugin.verify_dispatch_admissibility is not None
    ):
        try:
            raw_res = active_plugin.verify_dispatch_admissibility(
                single_entry_manifest,
                capture_units=eff_capture_units,
                workloads=eff_workloads,
                definitions=eff_definitions,
                model_profile=eff_model_profile,
                bundle_root=bundle_root,
                launcher_adapter=adapter,
            )
        except Exception as exc:
            msg = (
                str(exc).strip()
                or f"verify_dispatch_admissibility raised {type(exc).__name__}"
            )
            if not msg.startswith(("ADMISSIBILITY_", "TRAFFIC_MASS_BLINDSPOT")):
                msg = f"ADMISSIBILITY_REJECTED: {msg}"
            return {
                "applicable_invocations": 0,
                "shape_mismatches": 0,
                "runtime_fallbacks": 1,
                "admissible": False,
                "traffic_mass_ok": False,
                "passed": False,
                "reason": msg,
            }

        if not isinstance(raw_res, Mapping):
            return {
                "applicable_invocations": 0,
                "shape_mismatches": 0,
                "runtime_fallbacks": 1,
                "admissible": False,
                "traffic_mass_ok": False,
                "passed": False,
                "reason": "ADMISSIBILITY_REJECTED: verify_dispatch_admissibility returned non-mapping result",
            }

        entry_res = _extract_admissibility_entry_payload(raw_res, raw_key)
        top_admissible = raw_res.get("admissible", raw_res.get("passed"))
        entry_admissible = entry_res.get("admissible", entry_res.get("passed"))
        admissible = (top_admissible is not False) and (entry_admissible is not False)

        top_tm = raw_res.get("traffic_mass_ok", raw_res.get("trafficMassOk", True))
        entry_tm = entry_res.get(
            "traffic_mass_ok", entry_res.get("trafficMassOk", True)
        )
        traffic_mass_ok = (top_tm is not False) and (entry_tm is not False)

        def _pick_int(*keys: str) -> int:
            vals = []
            for src in (entry_res, raw_res):
                for k in keys:
                    v = src.get(k)
                    if isinstance(v, int) and not isinstance(v, bool):
                        vals.append(int(v))
            return max(vals, default=0)

        applicable = _pick_int("applicable_invocations", "applicableInvocations")
        shape_mismatches = _pick_int("shape_mismatches", "shapeMismatches")
        runtime_fallbacks = _pick_int("runtime_fallbacks", "runtimeFallbacks")
        guard_misses = _pick_int(
            "guard_misses_on_covered_buckets",
            "guardMissesOnCoveredBuckets",
            "guard_misses",
            "guardMisses",
        )

        st = registry.status.dispatch_stats.get(raw_key)
        if st is not None:
            applicable = max(applicable, int(st.applicable_invocations))
            shape_mismatches = max(shape_mismatches, int(st.shape_mismatches))
            runtime_fallbacks = max(runtime_fallbacks, int(st.runtime_fallbacks))

        reason_code = str(
            entry_res.get("blocking_reason_code")
            or entry_res.get("blockingReasonCode")
            or entry_res.get("reason_code")
            or entry_res.get("reasonCode")
            or raw_res.get("blocking_reason_code")
            or raw_res.get("blockingReasonCode")
            or raw_res.get("reason_code")
            or raw_res.get("reasonCode")
            or ""
        ).strip()
        reason_detail = str(
            entry_res.get("reason")
            or entry_res.get("error")
            or entry_res.get("message")
            or raw_res.get("reason")
            or raw_res.get("error")
            or raw_res.get("message")
            or ""
        ).strip()

        passed = (
            admissible
            and traffic_mass_ok
            and applicable > 0
            and runtime_fallbacks == 0
            and shape_mismatches == 0
            and guard_misses == 0
        )

        reason = "ok"
        if not passed:
            if reason_code:
                reason = (
                    reason_detail
                    if reason_code in reason_detail
                    else (
                        f"{reason_code}: {reason_detail}"
                        if reason_detail
                        else reason_code
                    )
                )
            elif not traffic_mass_ok:
                reason = (
                    f"TRAFFIC_MASS_BLINDSPOT: {reason_detail}"
                    if reason_detail
                    else "TRAFFIC_MASS_BLINDSPOT: verify_dispatch_admissibility reported traffic_mass_ok=False"
                )
            elif reason_detail:
                reason = (
                    reason_detail
                    if reason_detail.startswith(
                        ("ADMISSIBILITY_", "TRAFFIC_MASS_BLINDSPOT")
                    )
                    else f"ADMISSIBILITY_REJECTED: {reason_detail}"
                )
            else:
                reason = (
                    f"ADMISSIBILITY_REJECTED: verify_dispatch_admissibility failed for {raw_key} "
                    f"(admissible={admissible}, traffic_mass_ok={traffic_mass_ok}, "
                    f"applicable={applicable}, shape_mismatches={shape_mismatches}, "
                    f"runtime_fallbacks={runtime_fallbacks}, guard_misses={guard_misses})"
                )

        return {
            "applicable_invocations": applicable,
            "shape_mismatches": shape_mismatches,
            "runtime_fallbacks": runtime_fallbacks,
            "guard_misses_on_covered_buckets": guard_misses,
            "admissible": admissible and passed,
            "traffic_mass_ok": traffic_mass_ok,
            "passed": passed,
            "reason": reason,
            "blocking_reason_code": reason_code,
        }

    # Backward-compatible fallback when older plugins lack verify_dispatch_admissibility:
    # enforce probed traffic-mass coverage first, then run install_dispatch + predicate dry-run.
    raw_fmt = str(entry.get("artifactFormat") or ARTIFACT_FORMAT_PYTHON_SOURCE).strip()
    covered_ranges = _extract_entry_covered_token_ranges(dict(entry))
    lt_obj: LaunchTable | None = None
    if raw_fmt == ARTIFACT_FORMAT_DEVICE_AOT:
        dev_art = entry.get("deviceArtifact")
        lt_rel = (
            str(dev_art.get("launchTablePath") or "").strip()
            if isinstance(dev_art, Mapping)
            else ""
        )
        if lt_rel:
            with contextlib.suppress(Exception):
                lt_obj = LaunchTable.from_json(
                    (bundle_root / lt_rel).read_text(encoding="utf-8"),
                    max_workspace_cap=max_workspace_bytes,
                )
    try:
        if lt_obj is not None or covered_ranges:
            _enforce_probed_traffic_mass_coverage(
                eff_workloads,
                lt_obj,
                covered_ranges,
                op_family=op_family,
                capture_unit=capture_unit,
            )
    except RuntimeError as exc:
        return {
            "applicable_invocations": 0,
            "shape_mismatches": 0,
            "runtime_fallbacks": 0,
            "traffic_mass_blindspot": True,
            "admissible": False,
            "traffic_mass_ok": False,
            "passed": False,
            "reason": str(exc),
        }

    applicable = 0
    shape_mismatches = 0
    runtime_fallbacks = 0

    if active_plugin is not None:
        try:
            handle = active_plugin.install_dispatch(None, manifest_copy, adapter)
            if isinstance(handle, Mapping):
                applicable = max(
                    applicable,
                    int(
                        handle.get(
                            "applicable_invocations",
                            handle.get("applicableInvocations", 0),
                        )
                        or 0
                    ),
                )
                shape_mismatches = max(
                    shape_mismatches,
                    int(
                        handle.get(
                            "shape_mismatches",
                            handle.get("shapeMismatches", 0),
                        )
                        or 0
                    ),
                )
                runtime_fallbacks = max(
                    runtime_fallbacks,
                    int(
                        handle.get(
                            "runtime_fallbacks",
                            handle.get("runtimeFallbacks", 0),
                        )
                        or 0
                    ),
                )
            elif hasattr(handle, "dry_run_dispatch") and callable(
                handle.dry_run_dispatch
            ):
                dry_res = handle.dry_run_dispatch(capture_unit, list(workloads))
                if isinstance(dry_res, Mapping):
                    applicable = max(
                        applicable, int(dry_res.get("applicable_invocations", 0) or 0)
                    )
                    shape_mismatches = max(
                        shape_mismatches, int(dry_res.get("shape_mismatches", 0) or 0)
                    )
                    runtime_fallbacks = max(
                        runtime_fallbacks,
                        int(dry_res.get("runtime_fallbacks", 0) or 0),
                    )
        except Exception:
            runtime_fallbacks += 1

    st = registry.status.dispatch_stats.get(raw_key)
    if st is not None:
        applicable = max(applicable, int(st.applicable_invocations))
        shape_mismatches = max(shape_mismatches, int(st.shape_mismatches))
        runtime_fallbacks = max(runtime_fallbacks, int(st.runtime_fallbacks))

    # When install_dispatch only registers passive hooks (0 live forward steps executed),
    # dry-run the entry's launch-table / covered-token-range predicates over all workloads.
    if applicable == 0 and shape_mismatches == 0 and runtime_fallbacks == 0:
        eff_wls = list(workloads) if workloads else [{"axes": {}}]
        if raw_fmt == ARTIFACT_FORMAT_DEVICE_AOT:
            if lt_obj is None:
                shape_mismatches += len(eff_wls)
            else:
                for wl in eff_wls:
                    axes = wl.get("axes") if isinstance(wl.get("axes"), Mapping) else {}
                    matched = False
                    if hasattr(lt_obj, "select_bucket") and callable(
                        lt_obj.select_bucket
                    ):
                        try:
                            matched = lt_obj.select_bucket(dict(axes)) is not None
                        except Exception:
                            matched = False
                    else:
                        try:
                            matched = bool(
                                _filter_device_aot_workloads_for_launch_table(
                                    [dict(wl)], lt_obj
                                )
                            )
                        except Exception:
                            matched = False
                    if matched:
                        applicable += 1
                    else:
                        shape_mismatches += 1
        else:
            for wl in eff_wls:
                if covered_ranges:
                    try:
                        matched = bool(
                            _filter_workloads_for_covered_token_ranges(
                                [dict(wl)], covered_ranges
                            )
                        )
                    except Exception:
                        matched = False
                else:
                    matched = True
                if matched:
                    applicable += 1
                else:
                    shape_mismatches += 1

    passed = applicable > 0 and shape_mismatches == 0 and runtime_fallbacks == 0
    return {
        "applicable_invocations": applicable,
        "shape_mismatches": shape_mismatches,
        "runtime_fallbacks": runtime_fallbacks,
        "admissible": passed,
        "traffic_mass_ok": True,
        "passed": passed,
        "reason": "ok"
        if passed
        else (
            f"ADMISSIBILITY_REJECTED: fallback dispatch dry-run failed for {raw_key} "
            f"(applicable={applicable}, shape_mismatches={shape_mismatches}, "
            f"runtime_fallbacks={runtime_fallbacks})"
        ),
    }


def _run_default_seed_dispatch_predicate_check(
    bundle_root: Path,
    entry: Mapping[str, Any],
    capture_unit: Mapping[str, Any] | None,
    workloads: Sequence[Mapping[str, Any]],
    active_plugin: LoadedEnginePlugin | None,
    *,
    manifest_compat: Mapping[str, Any],
    max_workspace_bytes: int,
    enable_device_aot: bool | None = None,
    capture_units: Sequence[Mapping[str, Any]] = (),
    definitions: Sequence[Mapping[str, Any]] = (),
    model_profile: Mapping[str, Any] | None = None,
    preloaded_manifest: Mapping[str, Any] | None = None,
    preloaded_status: Any = None,
) -> dict[str, Any]:
    """Verify seed bundle dispatch predicates via plugin admissibility dry-run or legacy fallback."""
    return _verify_plugin_dispatch_dry_run(
        bundle_root,
        entry,
        capture_unit,
        workloads,
        active_plugin,
        manifest_compat=manifest_compat,
        max_workspace_bytes=max_workspace_bytes,
        enable_device_aot=enable_device_aot,
        capture_units=capture_units,
        definitions=definitions,
        model_profile=model_profile,
        preloaded_manifest=preloaded_manifest,
        preloaded_status=preloaded_status,
    )


def run_preflight_seed_bundle(
    *,
    seed_bundle_dir: Path | str,
    input_dir: Path | str = DEFAULT_INPUT_DIR,
    report_path: Path | str | None = None,
    max_latency_drift_ratio: float = DEFAULT_PREFLIGHT_MAX_LATENCY_DRIFT_RATIO,
    warmup_iters: int | None = None,
    bench_iters: int | None = None,
    atol: float | None = None,
    rtol: float | None = None,
    enable_device_aot: bool | None = None,
    max_workspace_bytes: int | None = None,
    require_engine_native_baseline: bool | None = None,
    executor: CandidateExecutor | None = None,
    engine_plugin: LoadedEnginePlugin | None = None,
    dispatch_predicate_checker: Callable[
        [
            Path,
            dict[str, Any],
            dict[str, Any] | None,
            list[dict[str, Any]],
            LoadedEnginePlugin | None,
        ],
        dict[str, int],
    ]
    | None = None,
) -> dict[str, Any]:
    """Execute Layer-3 Gate 3C zero-LLM seed bundle preflight (N0/N1/N2 without 1.05x gate)."""
    bundle_root = Path(seed_bundle_dir)
    in_root = Path(input_dir)
    eff_max_ws = _resolve_max_workspace_bytes(max_workspace_bytes)

    def _emit(payload: dict[str, Any]) -> dict[str, Any]:
        if report_path is not None:
            _write_report_atomic(Path(report_path), payload)
        return payload

    verdict = verify_forge_output(
        input_dir=in_root,
        output_dir=bundle_root,
        report_path=None,
        min_speedup_ratio=0.0,
        atol=atol,
        rtol=rtol,
        warmup_iters=warmup_iters,
        bench_iters=bench_iters,
        executor=executor,
        enable_device_aot=enable_device_aot,
        max_workspace_bytes=eff_max_ws,
        require_engine_native_baseline=require_engine_native_baseline,
        allowed_unlisted_files=frozenset({"seed_eval_latencies.json"}),
    )

    report: dict[str, Any] = {
        "schemaVersion": FORGE_PREFLIGHT_SCHEMA_VERSION,
        "measurementContractVersion": MEASUREMENT_CONTRACT_VERSION,
        "measurementContractSha256": MEASUREMENT_CONTRACT_V1_SHA256,
        "status": "PASSED",
        "dispatchManifestDigest": verdict.dispatch_manifest_digest,
        "entries": list(verdict.entries),
        "dispatchChecks": [],
        "latencyParityChecks": [],
    }
    if verdict.overall_status != "PASSED":
        report["status"] = "FAILED"
        failed_reasons = [
            f"{e.get('localKernelKey')}: {e.get('reason')}"
            for e in verdict.entries
            if not e.get("passed")
        ]
        report["error"] = verdict.error or (
            "; ".join(failed_reasons) if failed_reasons else "seed verification failed"
        )
        return _emit(report)

    # N1b: Live OpDispatchAdapter / KernelDispatchRegistry predicate check.
    manifest = _load_json_file(bundle_root / "dispatch-manifest.json")
    manifest_compat = (
        manifest.get("compatibility")
        if isinstance(manifest.get("compatibility"), Mapping)
        else {}
    )
    forge_request = _load_forge_request(in_root)
    definitions = _load_definitions(in_root)
    workloads_by_def = _load_workloads(in_root)
    capture_units = _load_capture_units(in_root, forge_request)
    request_model_profile = _extract_request_model_profile(forge_request)
    unique_definitions = _unique_definitions(definitions)
    all_capture_units = list(capture_units.values())
    active_plugin = engine_plugin
    if active_plugin is None:
        with contextlib.suppress(EnginePluginLoadError):
            active_plugin = load_engine_plugin()

    preloaded_preflight_status = (
        _preload_dispatch_status(
            bundle_root,
            manifest_compat=manifest_compat,
            enable_device_aot=enable_device_aot,
            max_workspace_bytes=eff_max_ws,
            active_plugin=active_plugin,
        )
        if dispatch_predicate_checker is None
        else None
    )

    dispatch_failures: list[str] = []
    for entry in manifest.get("entries") or []:
        if not isinstance(entry, dict):
            continue
        raw_key = str(entry.get("localKernelKey") or "").strip()
        def_name = str(entry.get("definition") or "").strip()
        cu = capture_units.get(raw_key)
        entry_wls = list(
            workloads_by_def.get(def_name) or workloads_by_def.get(raw_key) or []
        )
        if dispatch_predicate_checker is not None:
            stats: Mapping[str, Any] = dispatch_predicate_checker(
                bundle_root, entry, cu, entry_wls, active_plugin
            )
        else:
            stats = _run_default_seed_dispatch_predicate_check(
                bundle_root,
                entry,
                cu,
                entry_wls,
                active_plugin,
                manifest_compat=manifest_compat,
                max_workspace_bytes=eff_max_ws,
                enable_device_aot=enable_device_aot,
                capture_units=all_capture_units,
                definitions=unique_definitions,
                model_profile=request_model_profile,
                preloaded_manifest=manifest,
                preloaded_status=preloaded_preflight_status,
            )
        applicable = int(stats.get("applicable_invocations", 0) or 0)
        mismatches = int(stats.get("shape_mismatches", 0) or 0)
        fallbacks = int(stats.get("runtime_fallbacks", 0) or 0)
        admissible_flag = stats.get("admissible", True) is not False
        traffic_mass_ok = stats.get("traffic_mass_ok", True) is not False
        pred_ok = (
            admissible_flag
            and traffic_mass_ok
            and applicable > 0
            and mismatches == 0
            and fallbacks == 0
        )
        check_rec: dict[str, Any] = {
            "localKernelKey": raw_key,
            "applicable_invocations": applicable,
            "shape_mismatches": mismatches,
            "runtime_fallbacks": fallbacks,
            "passed": pred_ok,
        }
        if not pred_ok and isinstance(stats.get("reason"), str) and stats["reason"]:
            check_rec["reason"] = stats["reason"]
        report["dispatchChecks"].append(check_rec)
        if not pred_ok:
            reason_suffix = (
                f": {stats['reason']}"
                if isinstance(stats.get("reason"), str) and stats["reason"]
                else ""
            )
            dispatch_failures.append(
                f"{raw_key} (applicable={applicable}, shape_mismatches={mismatches}, "
                f"runtime_fallbacks={fallbacks}){reason_suffix}"
            )

    if dispatch_failures:
        report["status"] = "FAILED"
        report["error"] = "PREFLIGHT_DISPATCH_PREDICATE_MISMATCH: " + "; ".join(
            dispatch_failures
        )
        return _emit(report)

    # N2: Cross-container latency agreement <= max_latency_drift_ratio (default 5%).
    seed_lat_path = bundle_root / "seed_eval_latencies.json"
    if seed_lat_path.exists() or seed_lat_path.is_symlink():
        try:
            verified_lat_path = _verify_regular_file(
                bundle_root,
                "seed_eval_latencies.json",
                max_bytes=DEFAULT_MAX_DISPATCH_FILE_BYTES,
            )
            seed_lat_digest = _sha256_file(verified_lat_path)
            report["seedEvalLatenciesSha256"] = seed_lat_digest
            expected_lat_digest = manifest.get("seedEvalLatenciesSha256")
            if expected_lat_digest is not None:
                _verify_checksum(
                    verified_lat_path,
                    expected_lat_digest,
                    rel_path="seed_eval_latencies.json",
                    require_digest=True,
                )
            expected_latencies = _parse_seed_eval_latencies(verified_lat_path)
        except Exception as exc:
            report["status"] = "FAILED"
            report["error"] = (
                f"PREFLIGHT_RULER_DRIFT: invalid seed_eval_latencies.json: {exc}"
            )
            return _emit(report)

        drift_failures: list[str] = []
        checked_count = 0
        for entry_rep in verdict.entries:
            key = str(entry_rep.get("localKernelKey") or "").strip()
            if not key or key not in expected_latencies:
                continue
            eval_obj = entry_rep.get("evaluation")
            perf = (
                eval_obj.get("performance")
                if isinstance(eval_obj, Mapping)
                and isinstance(eval_obj.get("performance"), Mapping)
                else {}
            )
            expected = expected_latencies[key]
            if isinstance(expected, Mapping):
                bucket_medians = perf.get("bucket_medians")
                actual_by_bucket: dict[str, float] = {}
                if isinstance(bucket_medians, list):
                    for bm in bucket_medians:
                        if not isinstance(bm, Mapping):
                            continue
                        bname = str(bm.get("bucket") or "").strip()
                        cand_us = bm.get("cand_us")
                        if (
                            bname
                            and not isinstance(cand_us, bool)
                            and isinstance(cand_us, (int, float))
                            and math.isfinite(float(cand_us))
                            and float(cand_us) > 0.0
                        ):
                            actual_by_bucket[bname] = float(cand_us)
                for bkey, eval_us in expected.items():
                    verifier_us = actual_by_bucket.get(bkey)
                    if verifier_us is None:
                        continue
                    checked_count += 1
                    drift_ratio = abs(verifier_us - eval_us) / max(verifier_us, 1.0)
                    ok_drift = drift_ratio <= max_latency_drift_ratio
                    report["latencyParityChecks"].append(
                        {
                            "localKernelKey": key,
                            "bucket": bkey,
                            "verifier_us": round(verifier_us, 4),
                            "eval_worker_us": round(eval_us, 4),
                            "drift_ratio": round(drift_ratio, 6),
                            "max_drift_ratio": max_latency_drift_ratio,
                            "passed": ok_drift,
                        }
                    )
                    if not ok_drift:
                        drift_failures.append(
                            f"{key}[{bkey}] drift={drift_ratio:.2%} > {max_latency_drift_ratio:.2%} "
                            f"(verifier={verifier_us:.3f}us, eval={eval_us:.3f}us)"
                        )
            else:
                lat_ms = perf.get("latency_ms")
                if (
                    not isinstance(lat_ms, bool)
                    and isinstance(lat_ms, (int, float))
                    and math.isfinite(float(lat_ms))
                    and float(lat_ms) > 0.0
                ):
                    checked_count += 1
                    verifier_us = float(lat_ms) * 1000.0
                    eval_us = float(expected)
                    drift_ratio = abs(verifier_us - eval_us) / max(verifier_us, 1.0)
                    ok_drift = drift_ratio <= max_latency_drift_ratio
                    report["latencyParityChecks"].append(
                        {
                            "localKernelKey": key,
                            "bucket": "aggregate",
                            "verifier_us": round(verifier_us, 4),
                            "eval_worker_us": round(eval_us, 4),
                            "drift_ratio": round(drift_ratio, 6),
                            "max_drift_ratio": max_latency_drift_ratio,
                            "passed": ok_drift,
                        }
                    )
                    if not ok_drift:
                        drift_failures.append(
                            f"{key} drift={drift_ratio:.2%} > {max_latency_drift_ratio:.2%} "
                            f"(verifier={verifier_us:.3f}us, eval={eval_us:.3f}us)"
                        )
        if checked_count == 0:
            report["status"] = "FAILED"
            report["error"] = (
                "PREFLIGHT_RULER_DRIFT: seed_eval_latencies.json matched 0 verified keys/buckets"
            )
            return _emit(report)
        if drift_failures:
            report["status"] = "FAILED"
            report["error"] = "PREFLIGHT_RULER_DRIFT: " + "; ".join(drift_failures)
            return _emit(report)
    else:
        if manifest.get("seedEvalLatenciesSha256") is not None:
            report["status"] = "FAILED"
            report["error"] = (
                "PREFLIGHT_RULER_DRIFT: manifest declares seedEvalLatenciesSha256 "
                "but seed_eval_latencies.json is missing"
            )
            return _emit(report)
        report["latencyParitySkipped"] = True

    return _emit(report)


def main(argv: list[str] | None = None) -> int:
    configure_rocm_no_intercept_env()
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
    parser.add_argument(
        "--require-engine-native-baseline",
        action="store_true",
        default=None,
        help="Fail closed unless plugin.build_stock_callable attests __gpustack_baseline_source__='engine_native'.",
    )
    parser.add_argument(
        "--preflight-seed-bundle",
        default=None,
        help="Run Layer-3 Gate 3C zero-LLM preflight validation on a compiled seed bundle directory.",
    )
    parser.add_argument(
        "--max-latency-drift-ratio",
        type=float,
        default=DEFAULT_PREFLIGHT_MAX_LATENCY_DRIFT_RATIO,
        help="Maximum allowed cross-container latency drift ratio for --preflight-seed-bundle (default: 0.05).",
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
    if args.preflight_seed_bundle:
        preflight_rep = run_preflight_seed_bundle(
            seed_bundle_dir=args.preflight_seed_bundle,
            input_dir=args.input_dir,
            report_path=args.report_path,
            max_latency_drift_ratio=args.max_latency_drift_ratio,
            warmup_iters=args.warmup_iters,
            bench_iters=args.bench_iters,
            atol=args.atol,
            rtol=args.rtol,
            require_engine_native_baseline=True
            if args.require_engine_native_baseline
            else None,
        )
        if preflight_rep.get("status") != "PASSED":
            sys.stderr.write(
                f"forge-verifier PREFLIGHT FAILED: {json.dumps({'error': preflight_rep.get('error')})}\n"
            )
            sys.stderr.flush()
            return 1
        return 0
    result = verify_forge_output(
        input_dir=args.input_dir,
        output_dir=args.output_dir,
        report_path=args.report_path,
        min_speedup_ratio=args.min_speedup_ratio,
        atol=args.atol,
        rtol=args.rtol,
        warmup_iters=args.warmup_iters,
        bench_iters=args.bench_iters,
        require_engine_native_baseline=True
        if args.require_engine_native_baseline
        else None,
    )
    if result.overall_status != "PASSED":
        failed_entries = [
            {
                "key": e.get("localKernelKey"),
                "passed": e.get("passed"),
                "reason": e.get("reason") or e.get("error"),
            }
            for e in result.entries
            if not e.get("passed")
        ]
        summary = {"error": result.error, "failed": failed_entries}
        sys.stderr.write(f"forge-verifier FAILED: {json.dumps(summary)}\n")
        sys.stderr.flush()
    elif result.partial_pass:
        dropped_entries = [
            {
                "key": e.get("localKernelKey"),
                "reason": e.get("reason"),
            }
            for e in result.entries
            if not e.get("passed")
        ]
        summary = {
            "passedCount": result.passed_count,
            "droppedCount": result.dropped_count,
            "dropped": dropped_entries,
        }
        sys.stderr.write(f"forge-verifier PARTIAL_PASS: {json.dumps(summary)}\n")
        sys.stderr.flush()
    return 0 if result.overall_status == "PASSED" else 1


if __name__ == "__main__":
    sys.exit(main())
