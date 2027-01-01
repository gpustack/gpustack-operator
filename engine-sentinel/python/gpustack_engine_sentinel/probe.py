"""Short-window /gpustack/v1/probe controller, /dev/shm staging, and op-agnostic raw trace capture.

This module intentionally carries ZERO operator-family allowlists, ZERO engine kernel-name
regexes, and ZERO model-architecture config key guesses. It enforces resource guardrails
(/dev/shm ceiling, wall-clock cap, 512 KiB payload cap), security exclusions (multi-GPU
collectives, host-sync, and dense BLAS), CaptureUnit / LocalKernelKey wire integrity, and
hands raw probe data straight to the configured ForgeEnginePlugin/v1 plugin.
"""

from __future__ import annotations

import asyncio
import contextlib
import ctypes
import gzip
import hashlib
import hmac
import inspect
import json
import logging
import math
import os
import platform as _platform
import re
import shutil
import stat
import subprocess
import sys
import threading
import time
import uuid
from collections.abc import Callable, Mapping
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from gpustack_engine_sentinel.dtype_quant_registry import (
    get_quant_format_spec,
    normalize_tensor_role,
    resolve_tensor_role_and_quant_spec,
)
from gpustack_engine_sentinel.plugin_host import (
    LoadedEnginePlugin,
    load_engine_plugin,
)
from gpustack_engine_sentinel.protocol import (
    CAPTURE_UNIT_SCHEMA_VERSION,
    DEFAULT_PROBE_MIN_COOLDOWN_SECONDS,
    DEFAULT_PROBE_SHM_DIR,
    DEFAULT_SHM_SIZE_BYTES,
    ENV_PROBE_AUTH_TOKEN,
    ENV_PROBE_MIN_COOLDOWN_SECONDS,
    ENV_PROBE_SHM_DIR,
    ENV_PROBE_SHM_SIZE_BYTES,
    FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION,
    MAX_RUNTIME_ENV_VALUE_LENGTH,
    PROBE_MAX_PAYLOAD_BYTES,
    PROBE_MAX_SHM_BYTES,
    PROBE_SHM_FRACTION,
    PROBE_STALE_AGE_SECONDS,
    PROBE_WALL_CLOCK_CAP_SECONDS,
    EnginePluginLoadError,
    ProbeCooldownError,
    ProbeInProgressError,
    ProbeRequest,
    RolePausedError,
    SentinelError,
    UnauthorizedError,
)

LOGGER = logging.getLogger(__name__)

OP_CUSTOM_OP = "custom_op"
OP_FX_SUBGRAPH = "fx_subgraph"
CAPTURE_UNIT_OP_FAMILIES: frozenset[str] = frozenset({OP_CUSTOM_OP, OP_FX_SUBGRAPH})
MIN_FX_SUBGRAPH_NODES = 2
MAX_FX_SUBGRAPH_NODES = 12
MAX_CAPTURE_ID_LENGTH = 128

_MAX_TOP_RANKED_DEFINITIONS = 16
_MAX_HOTSPOT_KERNEL_NAME_LEN = 160
_RAW_EVENT_DEFAULT_CAP = 512
_RAW_META_MAX_MODULES = 256
_RAW_META_MAX_CONFIG_KEYS = 256
MAX_COMPILATION_CONFIG_BYTES = 1024
MAX_MODEL_PROFILE_BYTES = 4096
MAX_MODEL_PROFILE_PLUGIN_EXTENSIONS_BYTES = 2048
_MAX_PLUGIN_EXTENSIONS_DEPTH = 16
_FORBIDDEN_MODEL_PROFILE_KEYS: frozenset[str] = frozenset(
    {"__proto__", "constructor", "prototype"}
)

_GPU_EXEC_CATEGORIES: frozenset[str] = frozenset(
    {"kernel", "gpu_kernel", "hip_kernel", "gpu_op", "cuda_graph"}
)
_NON_GPU_CATEGORIES: frozenset[str] = frozenset(
    {
        "python_function",
        "cpu_op",
        "user_annotation",
        "cuda_runtime",
        "hip_runtime",
        "cuda_driver",
        "hip_driver",
        "gpu_user_annotation",
        "ac2g",
        "fwdbwd",
        "gpu_memcpy",
        "gpu_memset",
        "memcpy",
        "memset",
        "memory_copy",
        "memory_set",
    }
)

_COLLECTIVE_SUBSTRINGS: tuple[str, ...] = (
    "nccl",
    "rccl",
    "hccl",
    "nvshmem",
    "rocshmem",
    "msccl",
    "fused_all_reduce",
    "all_reduce",
    "all_gather",
    "reduce_scatter",
    "all_to_all",
    "allreduce",
    "allgather",
    "reducescatter",
    "alltoall",
    "c10d::",
    "dist::",
)

_EXACT_EXCLUDED_OPS: frozenset[str] = frozenset(
    {
        "gemm",
        "sgemm",
        "hgemm",
        "bgemm",
        "igemm",
        "dgemm",
        "matmul",
        "bmm",
        "addmm",
        "baddbmm",
        "mm",
        "linear",
        "aten::mm",
        "aten::addmm",
        "aten::bmm",
        "aten::matmul",
        "aten::linear",
        "torch.mm",
        "torch.matmul",
        "torch.bmm",
        "torch.addmm",
        "nn.linear",
        "all_reduce",
        "all_gather",
        "reduce_scatter",
        "all_to_all",
        "allreduce",
        "allgather",
        "reducescatter",
        "alltoall",
    }
)

_VENDOR_BLAS_PREFIXES: tuple[str, ...] = ("cublas", "hipblas", "rocblas")
_EXACT_NAMESPACED_DENSE_OPS: tuple[str, ...] = (
    "aten::mm",
    "aten.mm",
    "torch.mm",
    "aten::addmm",
    "aten.addmm",
    "torch.addmm",
    "aten::bmm",
    "aten.bmm",
    "torch.bmm",
    "aten::baddbmm",
    "aten.baddbmm",
    "torch.baddbmm",
    "aten::matmul",
    "aten.matmul",
    "torch.matmul",
    "aten::linear",
    "aten.linear",
    "nn.linear",
    "torch.nn.functional.linear",
)
_GENERIC_GEMM_TOKENS: frozenset[str] = frozenset(
    {
        "gemm",
        "sgemm",
        "hgemm",
        "bgemm",
        "igemm",
        "dgemm",
        "matmul",
        "bmm",
        "addmm",
        "baddbmm",
        "mm",
    }
)
_GROUPED_MOE_QUALIFIER_TOKENS: frozenset[str] = frozenset(
    {"grouped", "moe", "expert", "experts"}
)
_BLOCK_SCALED_QUALIFIER_SUBSTRINGS: tuple[str, ...] = (
    "deep_gemm",
    "deepgemm",
    "block_scaled",
    "blockwise",
    "subchannel",
)
_BLOCK_SCALED_QUALIFIER_TOKENS: frozenset[str] = frozenset(
    {"mxfp8", "mxfp4", "nvfp4", "fp4"}
)
_IDENTIFIER_SPLIT_RE = re.compile(r"[^a-z0-9]+")

_HOST_SYNC_EXACT_OPS: frozenset[str] = frozenset(
    {
        "item",
        "nonzero",
        "aten::item",
        "aten.item",
        "tensor.item",
        "aten::_local_scalar_dense",
        "aten._local_scalar_dense",
        "aten::nonzero",
        "aten.nonzero",
        "torch.nonzero",
        "aten::tolist",
        "aten.tolist",
        "tensor.tolist",
        "aten::numpy",
        "tensor.numpy",
        "aten::cpu",
        "tensor.cpu",
        "cudamemcpy",
        "hipmemcpy",
    }
)
_HOST_SYNC_NAMESPACED_OPS: tuple[str, ...] = (
    "aten::item",
    "aten.item",
    "tensor.item",
    "aten::_local_scalar_dense",
    "aten._local_scalar_dense",
    "aten::nonzero",
    "aten.nonzero",
    "torch.nonzero",
    "aten::tolist",
    "aten.tolist",
    "tensor.tolist",
    "aten::numpy",
    "aten.numpy",
    "tensor.numpy",
    "aten::cpu",
    "aten.cpu",
    "tensor.cpu",
)
_HOST_SYNC_BARE_OPS: frozenset[str] = frozenset(
    {"item", "nonzero", "cudamemcpy", "hipmemcpy"}
)
_HOST_SYNC_SUBSTRINGS: tuple[str, ...] = (
    "_local_scalar_dense",
    "cuda.synchronize",
    "torch.cuda.synchronize",
    "cuda_synchronize",
    "hip_synchronize",
    "device_synchronize",
    "stream_synchronize",
    "cudadevicesynchronize",
    "cudastreamsynchronize",
    "hipdevicesynchronize",
    "hipstreamsynchronize",
    "memcpy_d2h",
    "memcpy_h2d",
    "host_sync",
    "cpu_sync",
)
_HOST_SYNC_TOKEN_RE = re.compile(
    r"(^|[^a-z0-9])(d2h|h2d|dtoh|htod|cudamemcpy|hipmemcpy)([^a-z0-9]|$)"
)

_DYNAMIC_VAR_AXES: frozenset[str] = frozenset(
    {
        "batch",
        "batch_size",
        "bs",
        "context_len",
        "kv_len",
        "max_num_tokens",
        "max_seq_len",
        "num_decode_tokens",
        "num_prefill_tokens",
        "num_requests",
        "num_seqs",
        "num_tokens",
        "q_len",
        "seq_len",
        "seq_length",
        "sequence_length",
        "token_count",
        "total_tokens",
    }
)

_SAFE_OP_FAMILY_RE = re.compile(r"^[a-z][a-z0-9_]{1,63}$")
_SAFE_ARCH_RE = re.compile(r"^[a-z0-9][a-z0-9._-]{0,63}$")
_HEX16_RE = re.compile(r"^[0-9a-f]{16}$")
_NVIDIA_SM_OR_COMPUTE_RE = re.compile(r"^(?:sm|compute)_(\d+)([a-z]*)$")
_NVIDIA_DOT_COMCAP_RE = re.compile(r"^(\d+)\.(\d+)([a-z]*)$")
_VERSION_GIT_DESCRIBE_RE = re.compile(
    r"(?:-\d+)?[-.](?:g|git)[0-9a-fA-F]{6,}(?:[-.].*)?$", re.ASCII
)
_VERSION_DIRTY_RE = re.compile(r"[-.]dirty$", re.ASCII)
_CANONICAL_ENGINE_VERSION_RE = re.compile(
    r"^(\d+)\.(\d+)(?:\.\d+(?:\.\d+)?)?(?:(?:\.?|-)post\d+(?:\.\d+)*)?((?:(?:\.?[ab]|(?:\.?|-)(?:rc|alpha|beta|dev))\d*(?:\.\d+)*)?)$",
    re.ASCII,
)


def _match_namespaced_op(lower: str, op: str) -> bool:
    if lower == op:
        return True
    search_from = 0
    while True:
        idx = lower.find(op, search_from)
        if idx < 0:
            return False
        end = idx + len(op)
        start_ok = idx == 0 or lower[idx - 1] in (".", ":")
        end_ok = end == len(lower) or lower[end] in (".", ":")
        if start_ok and end_ok:
            return True
        search_from = idx + 1


def is_excluded_operator(name: str) -> bool:
    """Return True if operator name violates 4-step security exclusions (collectives, host-sync, dense BLAS)."""
    if not isinstance(name, str):
        return True
    lower = name.strip().lower()
    if not lower:
        return True
    tokens = [tok for tok in _IDENTIFIER_SPLIT_RE.split(lower) if tok]
    token_set = set(tokens)

    # Step 1: Hard exclude multi-GPU collectives unconditionally.
    for col in _COLLECTIVE_SUBSTRINGS:
        if col in lower:
            return True

    # Step 2: Hard exclude host-sync and host-transfer ops unconditionally.
    if lower in _HOST_SYNC_BARE_OPS or lower in _HOST_SYNC_EXACT_OPS:
        return True
    for op in _HOST_SYNC_NAMESPACED_OPS:
        if _match_namespaced_op(lower, op):
            return True
    for needle in _HOST_SYNC_SUBSTRINGS:
        if needle in lower:
            return True
    if _HOST_SYNC_TOKEN_RE.search(lower):
        return True

    # Step 3: Hard exclude vendor dense BLAS and standard unscaled dense GEMMs unconditionally.
    for prefix in _VENDOR_BLAS_PREFIXES:
        if lower.startswith(prefix) or any(tok.startswith(prefix) for tok in tokens):
            return True
    if "cutlass::gemm" in lower or "cutlass_gemm" in lower:
        return True
    if lower in _EXACT_EXCLUDED_OPS:
        return True
    for op in _EXACT_NAMESPACED_DENSE_OPS:
        if _match_namespaced_op(lower, op):
            return True

    # Step 4: Generic GEMM/MM tokens with structural grouped/MoE or block-scaled qualification.
    is_gemm_like = bool(token_set & _GENERIC_GEMM_TOKENS) or any(
        sub in lower for sub in ("gemm", "matmul", "addmm")
    )
    if not is_gemm_like:
        return False
    if token_set & _GROUPED_MOE_QUALIFIER_TOKENS:
        return False
    return not (
        any(sub in lower for sub in _BLOCK_SCALED_QUALIFIER_SUBSTRINGS)
        or bool(token_set & _BLOCK_SCALED_QUALIFIER_TOKENS)
    )


def is_excluded_capture_target(name: str) -> bool:
    """Return True if a CaptureUnit targetOp or FX node violates security exclusions."""
    if not isinstance(name, str) or not name.strip():
        return True
    return is_excluded_operator(name)


def canonical_engine_name(raw: str | None) -> str:
    """Return canonical lowercase engine identifier (vllm or sglang) matching pkg/modelkernelkey."""
    text = (raw or "").strip()
    lower = text.lower()
    if lower in ("vllm", "sglang"):
        return lower
    return lower or "unknown"


def normalize_engine_version(raw: str | None) -> str:
    """Normalize engine version to canonical major.minor(+prerelease), stripping build and git suffixes."""
    if not isinstance(raw, str):
        raise ValueError(f"Invalid engineVersion: {raw!r}")
    text = raw.strip()
    if not text:
        raise ValueError("engineVersion must not be empty")
    if any(c.isspace() or c == "/" for c in text):
        raise ValueError(f"engineVersion {raw!r} contains invalid characters")
    if len(text) > 1 and text[0] in ("v", "V") and "0" <= text[1] <= "9":
        text = text[1:]
    plus = text.find("+")
    if plus >= 0:
        text = text[:plus]
    text = _VERSION_GIT_DESCRIBE_RE.sub("", text)
    text = _VERSION_DIRTY_RE.sub("", text)
    m = _CANONICAL_ENGINE_VERSION_RE.fullmatch(text)
    if m is None:
        raise ValueError(f"Invalid engineVersion: {raw!r}")
    return f"{m.group(1)}.{m.group(2)}{m.group(3) or ''}"


def _normalize_dtypes(dtypes: list[str] | tuple[str, ...] | None) -> list[str]:
    if not dtypes:
        return []
    out: list[str] = []
    for item in dtypes:
        text = str(item).strip().lower()
        text = text.removeprefix("torch.")
        text = text.removeprefix("c10::")
        if text:
            out.append(text)
    return out


def _canonicalize_constant_value(value: Any) -> Any:
    if isinstance(value, bool):
        return value
    if isinstance(value, float):
        if not math.isfinite(value):
            raise ValueError(f"Constant float value must be finite, got {value!r}")
        if value.is_integer():
            return int(value)
        return value
    if isinstance(value, dict):
        return {
            str(k): _canonicalize_constant_value(v) for k, v in sorted(value.items())
        }
    if isinstance(value, (list, tuple)):
        return [_canonicalize_constant_value(v) for v in value]
    return value


def compute_signature_hash16(
    const_axes: dict[str, int],
    input_dtypes: list[str] | tuple[str, ...],
    output_dtypes: list[str] | tuple[str, ...],
    constants: dict[str, Any] | None = None,
) -> str:
    """Compute first 16 lowercase hex chars of SHA-256 over canonical sorted-key JSON signature."""
    filtered_axes = {
        str(k).strip(): int(v)
        for k, v in sorted(const_axes.items())
        if str(k).strip() and str(k).strip().lower() not in _DYNAMIC_VAR_AXES
    }
    norm_constants: dict[str, Any] = {}
    for raw_k, v in sorted((constants or {}).items()):
        k = str(raw_k).strip()
        if not k:
            continue
        norm_constants[k] = _canonicalize_constant_value(v)
    payload = {
        "constAxes": filtered_axes,
        "constants": norm_constants,
        "inputDtypes": _normalize_dtypes(input_dtypes),
        "outputDtypes": _normalize_dtypes(output_dtypes),
    }
    encoded_str = json.dumps(
        payload,
        sort_keys=True,
        separators=(",", ":"),
        ensure_ascii=False,
        allow_nan=False,
    )
    encoded_str = encoded_str.replace("\u2028", "\\u2028").replace("\u2029", "\\u2029")
    return hashlib.sha256(encoded_str.encode("utf-8")).hexdigest()[:16]


def normalize_arch(manufacturer: str | None, arch: str | None) -> str:
    """Normalize accelerator architecture matching pkg/modelkernelkey/hardware.go:NormalizeArch."""
    manu = (manufacturer or "").strip().lower()
    raw = (arch or "").strip().lower()
    if not raw:
        return ""

    if manu == "nvidia" or (
        not manu
        and (
            _NVIDIA_SM_OR_COMPUTE_RE.match(raw) is not None
            or _NVIDIA_DOT_COMCAP_RE.match(raw) is not None
        )
    ):
        m = _NVIDIA_SM_OR_COMPUTE_RE.match(raw)
        if m is not None:
            return f"sm_{m.group(1)}{m.group(2)}"
        m = _NVIDIA_DOT_COMCAP_RE.match(raw)
        if m is not None:
            return f"sm_{m.group(1)}{m.group(2)}{m.group(3)}"
        return raw

    if manu in ("amd", "hygon") or (not manu and ":" in raw):
        colon = raw.find(":")
        if colon > 0:
            raw = raw[:colon]
        return raw

    if manu == "ascend":
        raw = raw.removeprefix("ascend-")
        raw = raw.removeprefix("ascend")
        return raw

    if manu:
        raw = raw.removeprefix(f"{manu}-")
    return raw


def _validate_op_family_slug(
    op_family: str,
    *,
    allow_capture_units: bool = True,
) -> None:
    if (
        not isinstance(op_family, str)
        or not _SAFE_OP_FAMILY_RE.fullmatch(op_family)
        or op_family.endswith("_")
        or "__" in op_family
    ):
        raise ValueError(f"Invalid opFamily slug: {op_family!r}")
    if op_family in CAPTURE_UNIT_OP_FAMILIES and not allow_capture_units:
        raise ValueError(
            f"CaptureUnit opFamily {op_family!r} requires allow_capture_units"
        )
    if is_excluded_operator(op_family):
        raise ValueError(f"Excluded opFamily: {op_family!r}")


def format_local_kernel_key(
    *,
    engine: str,
    engine_version: str,
    manufacturer: str,
    arch: str,
    op_family: str,
    const_axes: dict[str, int],
    input_dtypes: list[str] | tuple[str, ...],
    output_dtypes: list[str] | tuple[str, ...],
    constants: dict[str, Any] | None = None,
    allow_capture_units: bool = True,
) -> str:
    """Format canonical LocalKernelKey: <engine>/<engineVersion>/<manufacturer>/<arch>/<opFamily>/<signatureHash16>."""
    eng = canonical_engine_name(engine)
    ver = normalize_engine_version(engine_version)
    mfr = (manufacturer or "unknown").strip().lower() or "unknown"
    architecture = normalize_arch(mfr, arch) or "unknown"
    if any(c.isspace() or c == "/" for c in architecture) or not _SAFE_ARCH_RE.match(
        architecture
    ):
        raise ValueError(f"Invalid arch {arch!r} for manufacturer {mfr!r}")
    _validate_op_family_slug(op_family, allow_capture_units=allow_capture_units)
    sig = compute_signature_hash16(const_axes, input_dtypes, output_dtypes, constants)
    return f"{eng}/{ver}/{mfr}/{architecture}/{op_family}/{sig}"


def parse_local_kernel_key(
    key: str,
    *,
    allow_capture_units: bool = True,
) -> dict[str, str]:
    """Parse and validate a canonical LocalKernelKey string op-agnostically."""
    if not isinstance(key, str) or not key.strip():
        raise ValueError("LocalKernelKey must be a non-empty string")
    parts = key.strip().split("/")
    if len(parts) != 6 or any(not p for p in parts):
        raise ValueError(f"Invalid LocalKernelKey format: {key!r}")
    engine, engine_version, manufacturer, arch, op_family, sig = parts
    normalize_engine_version(engine_version)
    _validate_op_family_slug(op_family, allow_capture_units=allow_capture_units)
    if not _HEX16_RE.match(sig):
        raise ValueError(f"Invalid signatureHash16 in LocalKernelKey: {sig!r}")
    return {
        "engine": engine,
        "engine_version": engine_version,
        "manufacturer": manufacturer,
        "architecture": arch,
        "op_family": op_family,
        "signature_hash16": sig,
    }


def validate_capture_unit(unit: Any) -> dict[str, Any]:
    """Validate a gpustack-forge-capture/v1 CaptureUnit dict fail-closed."""
    if not isinstance(unit, dict):
        raise ValueError("CaptureUnit must be a JSON object")
    schema_version = unit.get("schemaVersion")
    if schema_version != CAPTURE_UNIT_SCHEMA_VERSION:
        raise ValueError(f"Unsupported CaptureUnit schemaVersion: {schema_version!r}")

    capture_id = unit.get("captureId")
    if (
        not isinstance(capture_id, str)
        or not capture_id
        or capture_id != capture_id.strip()
        or len(capture_id) > MAX_CAPTURE_ID_LENGTH
        or any(ord(c) < 0x20 or ord(c) == 0x7F or c in "/\\ \t" for c in capture_id)
        or ".." in capture_id
    ):
        raise ValueError(f"Invalid CaptureUnit captureId: {capture_id!r}")

    kind = unit.get("kind")
    if kind not in CAPTURE_UNIT_OP_FAMILIES:
        raise ValueError(f"Unsupported CaptureUnit kind: {kind!r}")

    raw_key = unit.get("localKernelKey")
    parsed = parse_local_kernel_key(str(raw_key or ""), allow_capture_units=True)
    if kind == OP_FX_SUBGRAPH:
        if parsed["op_family"] != OP_FX_SUBGRAPH:
            raise ValueError(
                f"CaptureUnit kind {kind!r} does not match localKernelKey opFamily {parsed['op_family']!r}"
            )
    elif parsed["op_family"] == OP_FX_SUBGRAPH:
        raise ValueError(
            f"CaptureUnit kind {kind!r} does not match localKernelKey opFamily {parsed['op_family']!r}"
        )

    ir_hash = unit.get("irHash16")
    if ir_hash not in (None, "") and (
        not isinstance(ir_hash, str) or _HEX16_RE.match(ir_hash) is None
    ):
        raise ValueError(f"Invalid CaptureUnit irHash16: {ir_hash!r}")

    elim_bytes = unit.get("eliminatedIntermediateBytes")
    if elim_bytes is not None and (
        isinstance(elim_bytes, bool)
        or not isinstance(elim_bytes, int)
        or elim_bytes < 0
    ):
        raise ValueError(
            f"CaptureUnit eliminatedIntermediateBytes must be a non-negative integer, got {elim_bytes!r}"
        )

    if kind == OP_CUSTOM_OP:
        target_op = unit.get("targetOp")
        if not isinstance(target_op, str) or not target_op.strip():
            raise ValueError("custom_op CaptureUnit requires non-empty targetOp")
        if is_excluded_capture_target(target_op):
            raise ValueError(f"custom_op targetOp {target_op!r} is excluded")
    else:
        nodes = unit.get("nodes")
        if not isinstance(nodes, list) or not (
            MIN_FX_SUBGRAPH_NODES <= len(nodes) <= MAX_FX_SUBGRAPH_NODES
        ):
            raise ValueError(
                f"fx_subgraph CaptureUnit nodes length must be in [{MIN_FX_SUBGRAPH_NODES}, {MAX_FX_SUBGRAPH_NODES}]"
            )
        candidate_fields = (
            "target",
            "targetOp",
            "target_op",
            "op",
            "opName",
            "op_name",
            "atenOp",
            "aten_op",
            "name",
        )
        for idx, node in enumerate(nodes):
            if isinstance(node, str):
                if not node.strip() or is_excluded_capture_target(node):
                    raise ValueError(f"fx_subgraph nodes[{idx}] {node!r} is excluded")
                continue
            if not isinstance(node, dict):
                raise ValueError(
                    f"fx_subgraph nodes[{idx}] must be an object or string"
                )
            found_target = False
            for fname in candidate_fields:
                val = node.get(fname)
                if isinstance(val, str) and val.strip():
                    found_target = True
                    if is_excluded_capture_target(val):
                        raise ValueError(
                            f"fx_subgraph nodes[{idx}].{fname} {val!r} is excluded"
                        )
            if not found_target:
                raise ValueError(
                    f"fx_subgraph nodes[{idx}] must specify a target or op name"
                )

    raw_unit_qf = unit.get("quantFormat")
    if raw_unit_qf is None:
        raw_unit_qf = unit.get("quant_format")
    if raw_unit_qf not in (None, "") and (
        not isinstance(raw_unit_qf, str) or get_quant_format_spec(raw_unit_qf) is None
    ):
        raise ValueError(f"Unsupported CaptureUnit quantFormat: {raw_unit_qf!r}")

    dense_spec = unit.get("denseLinearSpec")
    if dense_spec is None:
        dense_spec = unit.get("dense_linear_spec")
    if dense_spec is not None:
        if not isinstance(dense_spec, dict):
            raise ValueError("CaptureUnit denseLinearSpec must be a JSON object")
        raw_dspec_qf = dense_spec.get("quantFormat")
        if raw_dspec_qf is None:
            raw_dspec_qf = dense_spec.get("quant_format")
        if raw_dspec_qf not in (None, "") and (
            not isinstance(raw_dspec_qf, str)
            or get_quant_format_spec(raw_dspec_qf) is None
        ):
            raise ValueError(
                f"Unsupported CaptureUnit denseLinearSpec.quantFormat: {raw_dspec_qf!r}"
            )

    for io_key in ("inputs", "outputs"):
        io_specs = unit.get(io_key)
        if io_specs is None:
            continue
        if not isinstance(io_specs, list):
            raise ValueError(f"CaptureUnit {io_key} must be a list when provided")
        for idx, spec in enumerate(io_specs):
            if not isinstance(spec, dict):
                continue
            raw_role = spec.get("role")
            if raw_role not in (None, "") and (
                not isinstance(raw_role, str) or normalize_tensor_role(raw_role) is None
            ):
                raise ValueError(
                    f"Unsupported CaptureUnit {io_key}[{idx}].role: {raw_role!r}"
                )
            raw_spec_qf = spec.get("quantFormat")
            if raw_spec_qf is None:
                raw_spec_qf = spec.get("quant_format")
            if raw_spec_qf not in (None, "") and (
                not isinstance(raw_spec_qf, str)
                or get_quant_format_spec(raw_spec_qf) is None
            ):
                raise ValueError(
                    f"Unsupported CaptureUnit {io_key}[{idx}].quantFormat: {raw_spec_qf!r}"
                )

    resolve_tensor_role_and_quant_spec(capture_unit=unit)
    return dict(unit)


def compute_shm_budget_bytes(
    staging_root: Path,
    *,
    shm_size_override: int | None = None,
) -> int:
    """Compute staging ceiling as min(64 MiB, 5% of shmSize)."""
    shm_size = shm_size_override
    if shm_size is None:
        raw_env = os.environ.get(ENV_PROBE_SHM_SIZE_BYTES, "").strip()
        if raw_env:
            try:
                parsed = int(raw_env)
                if parsed > 0:
                    shm_size = parsed
            except ValueError:
                shm_size = None
    if shm_size is None:
        resolved_str = str(staging_root)
        if resolved_str == "/dev/shm" or resolved_str.startswith("/dev/shm/"):
            shm_mount = Path("/dev/shm")
            if shm_mount.is_dir():
                try:
                    st = os.statvfs(shm_mount)
                    detected = int(st.f_frsize) * int(st.f_blocks)
                    if detected > 0:
                        shm_size = detected
                except OSError:
                    shm_size = None
    if shm_size is None or shm_size <= 0:
        shm_size = DEFAULT_SHM_SIZE_BYTES
    return max(1, min(PROBE_MAX_SHM_BYTES, int(shm_size * PROBE_SHM_FRACTION)))


def directory_size_bytes(path: Path) -> int:
    """Sum regular file bytes under path without following symlinks."""
    if not path.exists():
        return 0
    total = 0
    for root, _dirs, files in os.walk(path, followlinks=False):
        for fname in files:
            fpath = Path(root) / fname
            try:
                st = os.lstat(fpath)
                if stat.S_ISREG(st.st_mode):
                    total += int(st.st_size)
            except OSError:
                continue
    return total


def _sweep_entry_if_stale(
    entry: Path, *, current_ts: float, max_age_seconds: float
) -> str | None:
    try:
        st = os.lstat(entry)
        age = current_ts - float(st.st_mtime)
        if age > max_age_seconds:
            if stat.S_ISDIR(st.st_mode):
                purge_probe_dir(entry)
            else:
                entry.unlink(missing_ok=True)
            return entry.name
    except OSError:
        return None
    return None


def purge_probe_dir(probe_dir: Path) -> int:
    """Delete all files and subdirectories under probe_dir, returning count of deleted files."""
    if not probe_dir.exists():
        return 0
    deleted = 0
    for root, dirs, files in os.walk(probe_dir, topdown=False, followlinks=False):
        for fname in files:
            fpath = Path(root) / fname
            with contextlib.suppress(OSError):
                fpath.unlink()
                deleted += 1
        for dname in dirs:
            dpath = Path(root) / dname
            with contextlib.suppress(OSError):
                if dpath.is_symlink():
                    dpath.unlink()
                    deleted += 1
                else:
                    dpath.rmdir()
    with contextlib.suppress(OSError):
        shutil.rmtree(probe_dir, ignore_errors=True)
    return deleted


def sweep_stale_probe_dirs(
    staging_root: Path,
    *,
    max_age_seconds: float = PROBE_STALE_AGE_SECONDS,
    now: float | None = None,
) -> list[str]:
    """Delete orphaned probe subdirectories older than max_age_seconds. Run only by API-server latch on startup."""
    if not staging_root.is_dir():
        return []
    current_ts = time.time() if now is None else now
    removed: list[str] = []
    try:
        entries = list(staging_root.iterdir())
    except OSError:
        return []
    for entry in entries:
        name = _sweep_entry_if_stale(
            entry, current_ts=current_ts, max_age_seconds=max_age_seconds
        )
        if name is not None:
            removed.append(name)
    return sorted(removed)


def load_chrome_trace_events(trace_path: Path) -> list[dict[str, Any]]:
    """Load Chrome trace events from a .json or .json.gz file safely."""
    if trace_path.suffix == ".gz":
        with gzip.open(trace_path, "rt", encoding="utf-8") as fh:
            data = json.load(fh)
    else:
        with trace_path.open("r", encoding="utf-8") as fh:
            data = json.load(fh)
    if isinstance(data, dict):
        raw_events = data.get("traceEvents") or data.get("events") or []
        return [ev for ev in raw_events if isinstance(ev, dict)]
    if isinstance(data, list):
        return [ev for ev in data if isinstance(ev, dict)]
    return []


_RANK0_WORKER_SNAPSHOT_FILE = "rank0_worker_snapshot.json"


def select_rank0_trace_file(probe_dir: Path) -> Path | None:
    """Select TP rank 0 trace file (*-TP-0*) if present, else first trace JSON file."""
    if not probe_dir.is_dir():
        return None
    candidates: list[Path] = []
    for entry in sorted(probe_dir.rglob("*")):
        if not entry.is_file() or entry.is_symlink():
            continue
        lname = entry.name.lower()
        if lname == _RANK0_WORKER_SNAPSHOT_FILE or lname.startswith(
            f".{_RANK0_WORKER_SNAPSHOT_FILE}"
        ):
            continue
        if lname.endswith((".trace.json.gz", ".trace.json", ".json.gz", ".json")):
            candidates.append(entry)
    if not candidates:
        return None
    for path in candidates:
        upper = path.name.upper()
        if (
            "-TP-0" in upper
            or "TP_0" in upper
            or "RANK-0" in upper
            or "RANK_0" in upper
        ):
            return path
    return candidates[0]


def _sanitize_raw_dims(raw: Any) -> list[list[int]]:
    if not isinstance(raw, (list, tuple)):
        return []
    out: list[list[int]] = []
    for item in raw[:8]:
        if isinstance(item, (list, tuple)):
            dims = [
                int(d)
                for d in item[:8]
                if isinstance(d, int) and not isinstance(d, bool) and d > 0
            ]
            if dims:
                out.append(dims)
    return out


def _sanitize_raw_dtypes(raw: Any) -> list[str]:
    if not isinstance(raw, (list, tuple)):
        return []
    return [str(d).strip() for d in raw[:8] if str(d).strip()]


def summarize_raw_trace_events(
    events: list[dict[str, Any]],
    *,
    max_events: int = _RAW_EVENT_DEFAULT_CAP,
) -> dict[str, Any]:
    """Aggregate raw Kineto events op-agnostically by (name, cat, input_dims, input_dtypes)."""
    grouped: dict[tuple[Any, ...], dict[str, Any]] = {}
    min_ts: float | None = None
    max_ts: float | None = None

    for ev in events:
        if not isinstance(ev, dict):
            continue
        ph = str(ev.get("ph") or "X").upper()
        if ph not in ("X", ""):
            continue
        cat = str(ev.get("cat") or "").strip().lower()
        if cat in _NON_GPU_CATEGORIES:
            continue
        if (
            cat
            and cat not in _GPU_EXEC_CATEGORIES
            and "kernel" not in cat
            and "gpu" not in cat
        ):
            continue
        name = str(ev.get("name") or "").strip()
        if not name:
            continue
        raw_dur = ev.get("dur")
        if raw_dur is None:
            raw_dur = ev.get("total_us")
        try:
            dur = float(raw_dur) if raw_dur is not None else 0.0
        except (TypeError, ValueError):
            dur = 0.0
        if not math.isfinite(dur) or dur < 0.0:
            dur = 0.0
        raw_ts = ev.get("ts")
        if (
            isinstance(raw_ts, (int, float))
            and not isinstance(raw_ts, bool)
            and math.isfinite(float(raw_ts))
        ):
            ts_f = float(raw_ts)
            min_ts = ts_f if min_ts is None else min(min_ts, ts_f)
            end_f = ts_f + dur
            max_ts = end_f if max_ts is None else max(max_ts, end_f)

        args = ev.get("args") if isinstance(ev.get("args"), dict) else {}
        in_dims = _sanitize_raw_dims(ev.get("input_dims") or args.get("Input Dims"))
        in_dts = _sanitize_raw_dtypes(ev.get("input_dtypes") or args.get("Input type"))
        key = (
            name[:256],
            cat or "kernel",
            tuple(tuple(d) for d in in_dims),
            tuple(in_dts),
        )
        slot = grouped.get(key)
        if slot is None:
            slot = {
                "name": name[:256],
                "cat": cat or "kernel",
                "count": 0,
                "total_us": 0.0,
                "input_dims": in_dims,
                "input_dtypes": in_dts,
            }
            grouped[key] = slot
        slot["count"] += max(1, int(ev.get("count") or 1))
        slot["total_us"] += dur

    rows = sorted(grouped.values(), key=lambda r: (-float(r["total_us"]), r["name"]))[
        :max_events
    ]
    for r in rows:
        r["total_us"] = round(float(r["total_us"]), 3)
    window_us = (
        round(max(0.0, (max_ts - min_ts)), 3)
        if (min_ts is not None and max_ts is not None)
        else 0.0
    )
    return {
        "raw_events": rows,
        "window_elapsed_us": window_us,
    }


def summarize_raw_probe_directory(
    probe_dir: Path,
    *,
    max_events: int = _RAW_EVENT_DEFAULT_CAP,
) -> dict[str, Any]:
    """Read rank-0 trace from probe_dir and return op-agnostic raw event summary."""
    raw_bytes = directory_size_bytes(probe_dir)
    trace_file = select_rank0_trace_file(probe_dir)
    events = load_chrome_trace_events(trace_file) if trace_file is not None else []
    summary = summarize_raw_trace_events(events, max_events=max_events)
    summary["raw_bytes_staged"] = raw_bytes
    return summary


def _extract_homogeneous_primitive_list(
    val: Any, *, max_list_len: int = 16, max_item_str_len: int = 128
) -> list[Any] | None:
    if not isinstance(val, (list, tuple)) or not val or len(val) > max_list_len:
        return None
    if all(isinstance(x, int) and not isinstance(x, bool) for x in val):
        return [int(x) for x in val]
    if all(isinstance(x, str) for x in val):
        return [x[:max_item_str_len] for x in val]
    if all(
        isinstance(x, (int, float))
        and not isinstance(x, bool)
        and math.isfinite(float(x))
        for x in val
    ):
        return [float(x) if isinstance(x, float) else int(x) for x in val]
    return None


def _is_nested_config_object(val: Any) -> bool:
    if isinstance(val, Mapping):
        return True
    if callable(val):
        return False
    if hasattr(val, "shape") or callable(getattr(val, "named_modules", None)):
        return False
    if callable(getattr(val, "to_dict", None)):
        return True
    return isinstance(getattr(val, "__dict__", None), Mapping)


def _extract_primitive_mapping(
    obj: Any,
    *,
    max_keys: int = _RAW_META_MAX_CONFIG_KEYS,
    max_depth: int = 2,
    max_list_len: int = 16,
    max_str_len: int = 256,
    _depth: int = 0,
) -> dict[str, Any]:
    if obj is None:
        return {}
    raw_dict: Mapping[Any, Any] | None = None
    if isinstance(obj, Mapping):
        raw_dict = obj
    else:
        to_dict = getattr(obj, "to_dict", None)
        if callable(to_dict):
            try:
                cand = to_dict()
                if isinstance(cand, Mapping):
                    raw_dict = cand
            except Exception:
                raw_dict = None
        if raw_dict is None:
            raw_dict = getattr(obj, "__dict__", None)
    if not isinstance(raw_dict, Mapping):
        return {}
    out: dict[str, Any] = {}
    nested_key_cap = min(max_keys, 64)
    for raw_k, val in raw_dict.items():
        if len(out) >= max_keys:
            break
        k = str(raw_k)
        if not k or k.startswith("_"):
            continue
        if isinstance(val, (bool, int)):
            out[k] = val
        elif isinstance(val, float):
            if math.isfinite(val):
                out[k] = val
        elif isinstance(val, str):
            out[k] = val[:max_str_len]
        elif isinstance(val, (list, tuple)):
            prim_list = _extract_homogeneous_primitive_list(
                val, max_list_len=max_list_len
            )
            if prim_list is not None:
                out[k] = prim_list
        elif _depth < max_depth and _is_nested_config_object(val):
            nested = _extract_primitive_mapping(
                val,
                max_keys=nested_key_cap,
                max_depth=max_depth,
                max_list_len=max_list_len,
                max_str_len=max_str_len,
                _depth=_depth + 1,
            )
            if nested:
                out[k] = nested
    return out


def _normalize_tensor_dtype_str(raw_dtype: Any) -> str:
    if raw_dtype is None:
        return ""
    text = str(raw_dtype).strip()
    if not text:
        return ""
    text = text.removeprefix("torch.")
    text = text.removeprefix("c10::")
    return text[:64]


def _extract_tensor_shape_and_dtype(val: Any) -> tuple[list[int] | None, str]:
    sh = getattr(val, "shape", None)
    if sh is None or not isinstance(sh, (tuple, list)):
        return None, ""
    dims = [
        int(d) for d in sh if isinstance(d, int) and not isinstance(d, bool) and d > 0
    ]
    if not dims:
        return None, ""
    dt = _normalize_tensor_dtype_str(getattr(val, "dtype", None))
    return dims, dt


def collect_raw_model_metadata(
    *,
    model_config: Any = None,
    parallel_config: Any = None,
    server_args: Any = None,
    model: Any = None,
    observed_tokens: int = 0,
) -> dict[str, Any]:
    """Collect op-agnostic raw model metadata (config scalars/dicts + loaded module shapes/dtypes)."""
    tp_size = 1
    pp_size = 1
    for cfg in (parallel_config, server_args):
        if cfg is None:
            continue
        for attr in ("tensor_parallel_size", "tp_size"):
            val = getattr(cfg, attr, None)
            if isinstance(val, int) and not isinstance(val, bool) and val > 0:
                tp_size = val
                break
        for attr in ("pipeline_parallel_size", "pp_size"):
            val = getattr(cfg, attr, None)
            if isinstance(val, int) and not isinstance(val, bool) and val > 0:
                pp_size = val
                break

    meta: dict[str, Any] = {"tp_size": tp_size}
    if pp_size > 1:
        meta["pp_size"] = pp_size
    if (
        isinstance(observed_tokens, int)
        and not isinstance(observed_tokens, bool)
        and observed_tokens > 0
    ):
        meta["observed_tokens"] = observed_tokens

    if model is not None:
        cls_name = type(model).__name__[:128]
        if cls_name:
            meta["model_class"] = cls_name

    if model_config is not None:
        dtype = getattr(model_config, "dtype", None)
        if dtype is not None:
            meta["dtype"] = str(dtype)
        mcfg_map = _extract_primitive_mapping(model_config)
        # Include standard getter methods if present on model_config without op assumptions.
        for meth, key in (
            ("get_hidden_size", "hidden_size"),
            ("get_head_size", "head_size"),
            ("get_vocab_size", "vocab_size"),
        ):
            fn = getattr(model_config, meth, None)
            if callable(fn):
                with contextlib.suppress(Exception):
                    v = fn()
                    if isinstance(v, int) and not isinstance(v, bool) and v > 0:
                        mcfg_map.setdefault(key, v)
        if parallel_config is not None:
            for meth, key in (
                ("get_num_attention_heads", "num_attention_heads"),
                ("get_num_kv_heads", "num_key_value_heads"),
            ):
                fn = getattr(model_config, meth, None)
                if callable(fn):
                    with contextlib.suppress(Exception):
                        v = fn(parallel_config)
                        if isinstance(v, int) and not isinstance(v, bool) and v > 0:
                            mcfg_map[key] = v * tp_size
        hf_cfg = getattr(model_config, "hf_config", None)
        hf_map = _extract_primitive_mapping(hf_cfg)
        if hf_map:
            meta["hf_config"] = hf_map

        # Extract total layer count: prefer hf_config, else PP-scaled get_num_layers (never TP-scaled).
        hf_layers = hf_map.get("num_hidden_layers")
        if not (
            isinstance(hf_layers, int)
            and not isinstance(hf_layers, bool)
            and hf_layers > 0
        ):
            text_cfg = hf_map.get("text_config")
            if isinstance(text_cfg, Mapping):
                hf_layers = text_cfg.get("num_hidden_layers")
        if (
            isinstance(hf_layers, int)
            and not isinstance(hf_layers, bool)
            and hf_layers > 0
        ):
            mcfg_map.setdefault("num_hidden_layers", hf_layers)
        elif parallel_config is not None:
            get_layers = getattr(model_config, "get_num_layers", None)
            if callable(get_layers):
                with contextlib.suppress(Exception):
                    local_layers = get_layers(parallel_config)
                    if (
                        isinstance(local_layers, int)
                        and not isinstance(local_layers, bool)
                        and local_layers > 0
                    ):
                        mcfg_map.setdefault("num_hidden_layers", local_layers * pp_size)

        if mcfg_map:
            meta["model_config"] = mcfg_map

    named_modules = getattr(model, "named_modules", None)
    if callable(named_modules):
        live_mods: list[dict[str, Any]] = []
        seen_sig: set[tuple[Any, ...]] = set()
        with contextlib.suppress(Exception):
            for _mname, mod in named_modules():
                if len(live_mods) >= _RAW_META_MAX_MODULES:
                    break
                cls_name = type(mod).__name__
                w_shapes: dict[str, list[int]] = {}
                w_dtypes: dict[str, str] = {}
                attrs: dict[str, int] = {}
                mod_dict = getattr(mod, "__dict__", None)
                if isinstance(mod_dict, Mapping):
                    for ak, av in mod_dict.items():
                        if isinstance(av, int) and not isinstance(av, bool) and av > 0:
                            attrs[str(ak)] = int(av)
                        else:
                            dims, dt = _extract_tensor_shape_and_dtype(av)
                            if dims:
                                w_shapes[str(ak)] = dims
                                if dt:
                                    w_dtypes[str(ak)] = dt
                for container_attr in ("_parameters", "_buffers"):
                    container = getattr(mod, container_attr, None)
                    if isinstance(container, Mapping):
                        for pk, pv in container.items():
                            dims, dt = _extract_tensor_shape_and_dtype(pv)
                            if dims:
                                w_shapes[str(pk)] = dims
                                if dt:
                                    w_dtypes[str(pk)] = dt
                if not w_shapes and not attrs:
                    continue
                sig = (
                    cls_name,
                    tuple(sorted((k, tuple(v)) for k, v in w_shapes.items())),
                    tuple(sorted(w_dtypes.items())),
                    tuple(sorted(attrs.items())),
                )
                if sig in seen_sig:
                    continue
                seen_sig.add(sig)
                mod_entry: dict[str, Any] = {
                    "cls": cls_name,
                    "weight_shapes": w_shapes,
                    "weight_dtypes": w_dtypes,
                    "attrs": attrs,
                }
                live_mods.append(mod_entry)
        if live_mods:
            meta["live_modules"] = live_mods

    return meta


def _pick_profile_field(mapping: Mapping[str, Any], *keys: str) -> Any:
    for key in keys:
        if key in mapping and mapping[key] is not None:
            return mapping[key]
    return None


def _coerce_bounded_str(val: Any, max_len: int) -> str | None:
    if not isinstance(val, str):
        return None
    cleaned = val.strip()
    if not cleaned:
        return None
    return cleaned[:max_len]


def _coerce_nonneg_int_opt(val: Any) -> int | None:
    if isinstance(val, bool) or not isinstance(val, int) or val < 0:
        return None
    return int(val)


def _coerce_nonneg_float_opt(val: Any) -> float | None:
    if isinstance(val, bool) or not isinstance(val, (int, float)):
        return None
    f = float(val)
    if not math.isfinite(f) or f < 0.0:
        return None
    return f


def _has_control_chars(s: str) -> bool:
    return any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in s)


def _validate_plugin_extensions_node(val: Any, *, depth: int) -> tuple[bool, Any]:
    if depth > _MAX_PLUGIN_EXTENSIONS_DEPTH:
        return False, None
    if val is None or isinstance(val, bool):
        return True, val
    if isinstance(val, int):
        return True, val
    if isinstance(val, float):
        if not math.isfinite(val):
            return False, None
        return True, val
    if isinstance(val, str):
        if _has_control_chars(val):
            return False, None
        return True, val
    if isinstance(val, (list, tuple)):
        out_list: list[Any] = []
        for item in val:
            ok, clean_item = _validate_plugin_extensions_node(item, depth=depth + 1)
            if not ok:
                return False, None
            out_list.append(clean_item)
        return True, out_list
    if isinstance(val, Mapping):
        out_dict: dict[str, Any] = {}
        for k, v in val.items():
            if (
                not isinstance(k, str)
                or not k
                or k in _FORBIDDEN_MODEL_PROFILE_KEYS
                or _has_control_chars(k)
            ):
                return False, None
            ok, clean_v = _validate_plugin_extensions_node(v, depth=depth + 1)
            if not ok:
                return False, None
            out_dict[k] = clean_v
        return True, out_dict
    return False, None


def sanitize_model_profile_plugin_extensions(raw: Any) -> dict[str, Any] | None:
    """Validate an opaque plugin_extensions JSON object (<= 2048 UTF-8 bytes, fail-closed)."""
    if not isinstance(raw, Mapping):
        return None
    ok, clean = _validate_plugin_extensions_node(raw, depth=0)
    if not ok or not isinstance(clean, dict) or not clean:
        return None
    try:
        encoded = json.dumps(clean, separators=(",", ":"), allow_nan=False).encode(
            "utf-8"
        )
    except (TypeError, ValueError):
        return None
    if len(encoded) > MAX_MODEL_PROFILE_PLUGIN_EXTENSIONS_BYTES:
        return None
    return clean


def sanitize_model_profile(raw: Any) -> dict[str, Any] | None:
    """Validate and normalize an optional plugin-emitted ModelProfile into bounded snake_case JSON."""
    if not isinstance(raw, Mapping):
        return None

    out: dict[str, Any] = {}
    mcls = _coerce_bounded_str(
        _pick_profile_field(raw, "model_class", "modelClass"), 128
    )
    if mcls is not None:
        out["model_class"] = mcls

    is_moe = _pick_profile_field(raw, "is_moe", "isMoE")
    if isinstance(is_moe, bool):
        out["is_moe"] = is_moe

    act_dt = _coerce_bounded_str(
        _pick_profile_field(raw, "activation_dtype", "activationDtype"), 32
    )
    if act_dt is not None:
        out["activation_dtype"] = act_dt

    for snake, camel in (
        ("num_layers", "numLayers"),
        ("hidden_size", "hiddenSize"),
        ("intermediate_size", "intermediateSize"),
        ("moe_intermediate_size", "moeIntermediateSize"),
        ("num_attention_heads", "numAttentionHeads"),
        ("num_kv_heads", "numKvHeads"),
        ("head_dim", "headDim"),
        ("num_experts", "numExperts"),
        ("num_shared_experts", "numSharedExperts"),
        ("top_k", "topK"),
        ("tp_size", "tpSize"),
        ("ep_size", "epSize"),
    ):
        iv = _coerce_nonneg_int_opt(_pick_profile_field(raw, snake, camel))
        if iv is not None:
            out[snake] = iv

    raw_quant = _pick_profile_field(raw, "quantization")
    if isinstance(raw_quant, Mapping):
        qout: dict[str, Any] = {}
        for snake, camel, limit in (
            ("method", "method", 64),
            ("weight_dtype", "weightDtype", 32),
            ("activation_dtype", "activationDtype", 32),
            ("activation_scheme", "activationScheme", 32),
        ):
            sv = _coerce_bounded_str(
                _pick_profile_field(raw_quant, snake, camel), limit
            )
            if sv is not None:
                qout[snake] = sv
        wbs = _pick_profile_field(raw_quant, "weight_block_size", "weightBlockSize")
        if isinstance(wbs, (list, tuple)) and 0 < len(wbs) <= 4:
            dims = [
                int(d)
                for d in wbs
                if isinstance(d, int) and not isinstance(d, bool) and d > 0
            ]
            if len(dims) == len(wbs):
                qout["weight_block_size"] = dims
        gs = _coerce_nonneg_int_opt(
            _pick_profile_field(raw_quant, "group_size", "groupSize")
        )
        if gs is not None:
            qout["group_size"] = gs
        if qout:
            out["quantization"] = qout

    raw_step = _pick_profile_field(raw, "step_breakdown", "stepBreakdown")
    if isinstance(raw_step, Mapping):
        sout: dict[str, float] = {}
        for snake, camel in (
            ("dense_gemm_us", "denseGemmUs"),
            ("attention_us", "attentionUs"),
            ("moe_us", "moeUs"),
            ("elementwise_us", "elementwiseUs"),
            ("communication_us", "communicationUs"),
            ("other_us", "otherUs"),
            ("total_gpu_time_us", "totalGpuTimeUs"),
        ):
            fv = _coerce_nonneg_float_opt(_pick_profile_field(raw_step, snake, camel))
            if fv is not None:
                sout[snake] = round(fv, 3)
        if sout:
            out["step_breakdown"] = sout

    raw_ext = _pick_profile_field(raw, "plugin_extensions", "pluginExtensions")
    if raw_ext is not None:
        san_ext = sanitize_model_profile_plugin_extensions(raw_ext)
        if san_ext is not None:
            out["plugin_extensions"] = san_ext

    if not out:
        return None
    encoded = json.dumps(out, separators=(",", ":"), allow_nan=False).encode("utf-8")
    if len(encoded) > MAX_MODEL_PROFILE_BYTES:
        return None
    return out


def _extract_enum_or_str(val: Any, *, max_len: int = 64) -> str | None:
    if val is None or isinstance(val, bool):
        return None
    enum_name = getattr(val, "name", None)
    if (
        isinstance(enum_name, str)
        and enum_name.strip()
        and hasattr(val, "value")
        and not isinstance(val, type)
    ):
        return enum_name.strip()[:max_len]
    if isinstance(val, str):
        cleaned = val.strip()
        return cleaned[:max_len] if cleaned else None
    return None


def _extract_sorted_pos_ints(val: Any, *, max_len: int) -> list[int]:
    if isinstance(val, int) and not isinstance(val, bool) and val > 0:
        return [int(val)] if max_len > 0 else []
    if not isinstance(val, (list, tuple, set)):
        return []
    seen = sorted(
        {
            int(item)
            for item in val
            if isinstance(item, int) and not isinstance(item, bool) and item > 0
        }
    )
    return seen[:max_len]


def _extract_bounded_str_list(
    val: Any, *, max_len: int, max_item_len: int = 96
) -> list[str]:
    if not isinstance(val, (list, tuple, set)):
        return []
    out: list[str] = []
    seen: set[str] = set()
    for item in val:
        if len(out) >= max_len:
            break
        if isinstance(item, str):
            cleaned = item.strip()[:max_item_len]
            if cleaned and cleaned not in seen:
                seen.add(cleaned)
                out.append(cleaned)
    return out


def sanitize_compilation_config(
    raw: Mapping[str, Any] | None,
    *,
    max_bytes: int = MAX_COMPILATION_CONFIG_BYTES,
) -> dict[str, Any]:
    """Normalize and bound compiler/graph config metadata to <= max_bytes JSON."""
    if not isinstance(raw, Mapping) or max_bytes <= 2:
        return {}

    out: dict[str, Any] = {}

    raw_level = raw.get("level")
    if isinstance(raw_level, int) and not isinstance(raw_level, bool):
        out["level"] = int(raw_level)
    else:
        lvl_str = _extract_enum_or_str(raw_level)
        if lvl_str is not None:
            out["level"] = lvl_str

    raw_mode = raw.get("mode")
    mode_enum = _extract_enum_or_str(raw_mode)
    if mode_enum is not None:
        out["mode"] = mode_enum
    elif isinstance(raw_mode, int) and not isinstance(raw_mode, bool):
        out["mode"] = int(raw_mode)

    backend = _extract_enum_or_str(raw.get("backend"))
    if backend is not None:
        out["backend"] = backend

    use_inductor = raw.get("use_inductor")
    if isinstance(use_inductor, bool):
        out["use_inductor"] = use_inductor

    cg_mode = _extract_enum_or_str(raw.get("cudagraph_mode"))
    if cg_mode is not None:
        out["cudagraph_mode"] = cg_mode

    max_cg = raw.get("max_cudagraph_capture_size")
    if isinstance(max_cg, int) and not isinstance(max_cg, bool) and max_cg >= 0:
        out["max_cudagraph_capture_size"] = int(max_cg)

    cg_sizes = _extract_sorted_pos_ints(raw.get("cudagraph_capture_sizes"), max_len=64)
    if cg_sizes:
        out["cudagraph_capture_sizes"] = cg_sizes

    compile_sizes = _extract_sorted_pos_ints(raw.get("compile_sizes"), max_len=32)
    if compile_sizes:
        out["compile_sizes"] = compile_sizes

    compile_endpoints = _extract_sorted_pos_ints(
        raw.get("compile_ranges_endpoints"), max_len=32
    )
    if compile_endpoints:
        out["compile_ranges_endpoints"] = compile_endpoints

    splitting_ops = _extract_bounded_str_list(raw.get("splitting_ops"), max_len=32)
    if splitting_ops:
        out["splitting_ops"] = splitting_ops

    custom_ops = _extract_bounded_str_list(raw.get("custom_ops"), max_len=64)
    if custom_ops:
        out["custom_ops"] = custom_ops

    raw_pass_cfg = raw.get("pass_config")
    if raw_pass_cfg is not None:
        pass_out: dict[str, bool] = {}
        for pkey in ("enable_fusion", "enable_noop", "enable_fi_allreduce_fusion"):
            pval = (
                raw_pass_cfg.get(pkey)
                if isinstance(raw_pass_cfg, Mapping)
                else getattr(raw_pass_cfg, pkey, None)
            )
            if isinstance(pval, bool):
                pass_out[pkey] = pval
        if pass_out:
            out["pass_config"] = pass_out

    moe_bsm = _extract_sorted_pos_ints(raw.get("moe_block_size_m"), max_len=16)
    if moe_bsm:
        out["moe_block_size_m"] = moe_bsm

    rocm_aiter = raw.get("rocm_aiter_moe_enabled")
    if isinstance(rocm_aiter, bool):
        out["rocm_aiter_moe_enabled"] = rocm_aiter

    if not out:
        return {}

    def _encoded_len() -> int:
        return len(
            json.dumps(out, separators=(",", ":"), allow_nan=False).encode("utf-8")
        )

    if _encoded_len() <= max_bytes:
        return out

    # Trim lower-priority list fields from the tail first, preserving core scalar flags.
    for list_key in (
        "custom_ops",
        "splitting_ops",
        "cudagraph_capture_sizes",
        "compile_sizes",
        "compile_ranges_endpoints",
        "moe_block_size_m",
    ):
        while list_key in out and _encoded_len() > max_bytes:
            items = out[list_key]
            if isinstance(items, list) and len(items) > 1:
                items.pop()
            else:
                out.pop(list_key, None)

    for fallback_key in (
        "pass_config",
        "rocm_aiter_moe_enabled",
        "max_cudagraph_capture_size",
        "cudagraph_mode",
        "backend",
        "mode",
        "level",
        "use_inductor",
    ):
        if _encoded_len() <= max_bytes:
            break
        out.pop(fallback_key, None)

    return out if _encoded_len() <= max_bytes else {}


def _enforce_payload_budget(
    payload: dict[str, Any], max_bytes: int = PROBE_MAX_PAYLOAD_BYTES
) -> dict[str, Any]:
    """Ensure serialized probe payload never exceeds max_bytes."""
    raw_diag = payload.get("diagnostics")
    if isinstance(raw_diag, dict) and isinstance(
        raw_diag.get("cuda_graph_hotspots"), list
    ):
        capped_hotspots: list[dict[str, Any]] = []
        changed_hs = False
        for item in raw_diag["cuda_graph_hotspots"]:
            if not isinstance(item, dict):
                continue
            kname = str(item.get("kernel_name") or item.get("name") or "")
            if len(kname) > _MAX_HOTSPOT_KERNEL_NAME_LEN:
                item = dict(item)
                key_field = "kernel_name" if "kernel_name" in item else "name"
                item[key_field] = kname[:_MAX_HOTSPOT_KERNEL_NAME_LEN]
                changed_hs = True
            capped_hotspots.append(item)
        if changed_hs:
            diag_copy = dict(raw_diag)
            diag_copy["cuda_graph_hotspots"] = capped_hotspots
            payload["diagnostics"] = diag_copy

    def _size() -> int:
        return len(json.dumps(payload, separators=(",", ":")).encode("utf-8"))

    if _size() <= max_bytes:
        return payload

    diagnostics = dict(payload.get("diagnostics") or {})
    diagnostics["truncated"] = True
    payload["diagnostics"] = diagnostics

    # Evict raw in-process probe inputs FIRST before touching any distilled definitions/workloads.
    # Trim raw_events tail and raw_model_metadata["live_modules"] BEFORE evicting fx_graphs.
    if isinstance(payload.get("raw_events"), list) and _size() > max_bytes:
        raw_events = list(payload["raw_events"])
        while raw_events and _size() > max_bytes:
            raw_events.pop()
            payload["raw_events"] = raw_events
    if isinstance(payload.get("raw_model_metadata"), dict) and _size() > max_bytes:
        raw_meta = dict(payload["raw_model_metadata"])
        if isinstance(raw_meta.get("live_modules"), list):
            live_mods = list(raw_meta["live_modules"])
            while live_mods and _size() > max_bytes:
                live_mods.pop()
                if live_mods:
                    raw_meta["live_modules"] = live_mods
                else:
                    raw_meta.pop("live_modules", None)
                if raw_meta:
                    payload["raw_model_metadata"] = raw_meta
                else:
                    payload.pop("raw_model_metadata", None)
    if _size() > max_bytes and "fx_graphs" in payload:
        if isinstance(payload.get("fx_graphs"), list):
            fx_list = list(payload["fx_graphs"])
            while fx_list and _size() > max_bytes:
                fx_list.pop()
                if fx_list:
                    payload["fx_graphs"] = fx_list
                else:
                    payload.pop("fx_graphs", None)
        else:
            payload.pop("fx_graphs", None)
    if isinstance(payload.get("raw_model_metadata"), dict) and _size() > max_bytes:
        raw_meta = dict(payload["raw_model_metadata"])
        for cfg_key in ("hf_config", "model_config"):
            if _size() > max_bytes and cfg_key in raw_meta:
                raw_meta.pop(cfg_key, None)
                if raw_meta:
                    payload["raw_model_metadata"] = raw_meta
                else:
                    payload.pop("raw_model_metadata", None)
        if _size() > max_bytes:
            payload.pop("raw_model_metadata", None)

    if _size() <= max_bytes:
        return payload

    workloads = list(payload.get("workloads") or [])
    definitions = list(payload.get("definitions") or [])
    bottlenecks = list(payload.get("bottlenecks") or [])

    workloads.sort(
        key=lambda w: (
            -float(w.get("observed_duration_us", 0.0)),
            str(w.get("uuid", "")),
        )
    )
    payload["workloads"] = workloads

    def _drop_tail_definition() -> None:
        nonlocal workloads, bottlenecks
        removed_def = definitions.pop()
        removed_name = removed_def.get("name")
        removed_key = removed_def.get("local_kernel_key")
        payload["definitions"] = definitions
        workloads = [
            w
            for w in workloads
            if w.get("definition") != removed_name
            and (not removed_key or w.get("local_kernel_key") != removed_key)
        ]
        payload["workloads"] = workloads
        if removed_key:
            bottlenecks = [
                b for b in bottlenecks if b.get("local_kernel_key") != removed_key
            ]
        elif len(bottlenecks) > len(definitions):
            bottlenecks = bottlenecks[: len(definitions)]
        payload["bottlenecks"] = bottlenecks

    while len(definitions) > _MAX_TOP_RANKED_DEFINITIONS and _size() > max_bytes:
        _drop_tail_definition()

    retained_names = {
        str(d.get("name")) for d in definitions if isinstance(d, dict) and d.get("name")
    }
    wl_counts: dict[str, int] = {}
    for w in workloads:
        dname = str(w.get("definition") or "")
        if dname:
            wl_counts[dname] = wl_counts.get(dname, 0) + 1

    while _size() > max_bytes:
        evict_idx = -1
        for idx in range(len(workloads) - 1, -1, -1):
            dname = str(workloads[idx].get("definition") or "")
            if dname not in retained_names or wl_counts.get(dname, 0) > 1:
                evict_idx = idx
                break
        if evict_idx < 0:
            break
        removed_wl = workloads.pop(evict_idx)
        dname = str(removed_wl.get("definition") or "")
        if dname in wl_counts:
            wl_counts[dname] -= 1
        payload["workloads"] = workloads

    # (4) Drop cuda_graph_hotspots before window_metrics or remaining definitions.
    hotspots = list(diagnostics.get("cuda_graph_hotspots") or [])
    while hotspots and _size() > max_bytes:
        hotspots.pop()
        diagnostics["cuda_graph_hotspots"] = hotspots

    # (5) Drop window_metrics.stock_spans, then window_metrics.stage_bucket_rows.
    if _size() > max_bytes and isinstance(payload.get("window_metrics"), dict):
        wm = dict(payload["window_metrics"])
        if wm.get("stock_spans"):
            wm["stock_spans"] = []
            payload["window_metrics"] = wm
        if _size() > max_bytes and wm.get("stage_bucket_rows"):
            wm["stage_bucket_rows"] = []
            payload["window_metrics"] = wm

    # (6) Drop tail definitions and capture_units down to 1 (and excess workloads if needed).
    while len(definitions) > 1 and _size() > max_bytes:
        _drop_tail_definition()
    while workloads and _size() > max_bytes:
        workloads.pop()
        payload["workloads"] = workloads
    capture_units = list(payload.get("capture_units") or [])
    while len(capture_units) > 1 and _size() > max_bytes:
        capture_units.pop()
        payload["capture_units"] = capture_units

    # (7) Last resort: drop capabilities, window_metrics, and finally model_profile.
    if _size() > max_bytes:
        payload.pop("capabilities", None)
    if _size() > max_bytes:
        payload.pop("window_metrics", None)
    if _size() > max_bytes and "model_profile" in payload:
        payload.pop("model_profile", None)

    return payload


def validate_probe_auth(
    headers: dict[str, str] | list[tuple[bytes, bytes]] | None,
    *,
    expected_token: str | None = None,
) -> None:
    """Enforce optional shared-secret / bearer-token gate when GPUSTACK_PROBE_AUTH_TOKEN is configured."""
    token = (
        expected_token
        if expected_token is not None
        else os.environ.get(ENV_PROBE_AUTH_TOKEN, "")
    ).strip()
    if not token:
        return

    norm_headers: dict[str, str] = {}
    if isinstance(headers, dict):
        for k, v in headers.items():
            norm_headers[str(k).lower()] = str(v)
    elif isinstance(headers, list):
        for k_b, v_b in headers:
            norm_headers[k_b.decode("latin1").lower()] = v_b.decode("latin1")

    provided = ""
    auth_val = norm_headers.get("authorization", "").strip()
    if auth_val.lower().startswith("bearer "):
        provided = auth_val[7:].strip()
    if not provided:
        provided = norm_headers.get("x-gpustack-probe-token", "").strip()

    if not provided or not hmac.compare_digest(provided, token):
        raise UnauthorizedError


@dataclass
class _ProbeRecord:
    probe_id: str | None = None
    state: str = "idle"
    steps: int = 0
    started_at: float | None = None
    finished_at: float | None = None
    error: str | None = None
    error_code: str | None = None
    payload: dict[str, Any] | None = None
    diagnostics: dict[str, Any] = field(default_factory=dict)
    staging_dir: Path | None = None


class ProbeManager:
    """Manages /gpustack/v1/probe short-window profiling, abuse controls, and /dev/shm cleanup."""

    def __init__(
        self,
        *,
        backend: Any,
        latch: Any,
        staging_root: Path | str | None = None,
        cooldown_seconds: float | None = None,
        wall_clock_cap_seconds: float = PROBE_WALL_CLOCK_CAP_SECONDS,
        shm_size_override: int | None = None,
        auth_token: str | None = None,
        clock: Callable[[], float] | None = None,
        sweep_on_init: bool = True,
    ) -> None:
        self._backend = backend
        self._latch = latch
        raw_root = (
            str(staging_root)
            if staging_root is not None
            else os.environ.get(ENV_PROBE_SHM_DIR, DEFAULT_PROBE_SHM_DIR)
        )
        self._staging_root = Path(raw_root)
        self._cooldown_override = cooldown_seconds
        self._wall_clock_cap_seconds = float(wall_clock_cap_seconds)
        self._shm_size_override = shm_size_override
        self._auth_token_override = auth_token
        self._clock = clock or time.monotonic
        self._record = _ProbeRecord()
        self._last_started_monotonic: float | None = None
        self._active_task: asyncio.Task[None] | None = None
        self._sync_defer_purge: dict[str, tuple[threading.Event, threading.Event]] = {}
        self._state_lock: asyncio.Lock | None = None
        self._state_lock_loop: asyncio.AbstractEventLoop | None = None
        self._swept_stale_dirs: list[str] = []
        if sweep_on_init:
            self._swept_stale_dirs = sweep_stale_probe_dirs(self._staging_root)

    def _get_lock(self) -> asyncio.Lock:
        loop = asyncio.get_running_loop()
        if self._state_lock is None or self._state_lock_loop is not loop:
            self._state_lock = asyncio.Lock()
            self._state_lock_loop = loop
        return self._state_lock

    @property
    def staging_root(self) -> Path:
        return self._staging_root

    @property
    def swept_stale_dirs(self) -> list[str]:
        return list(self._swept_stale_dirs)

    def _effective_cooldown(self) -> float:
        if self._cooldown_override is not None:
            return max(0.0, float(self._cooldown_override))
        raw = os.environ.get(ENV_PROBE_MIN_COOLDOWN_SECONDS, "").strip()
        if raw:
            try:
                val = float(raw)
                if val >= 0.0:
                    return val
            except ValueError:
                pass
        return DEFAULT_PROBE_MIN_COOLDOWN_SECONDS

    def check_auth(
        self, headers: dict[str, str] | list[tuple[bytes, bytes]] | None
    ) -> None:
        validate_probe_auth(headers, expected_token=self._auth_token_override)

    def _build_response(self) -> dict[str, Any]:
        snap = self._latch.snapshot()
        rec = self._record
        out: dict[str, Any] = {
            "boot_id": snap.boot_id,
            "state": rec.state,
            "probe_id": rec.probe_id,
            "steps": rec.steps,
        }
        if rec.error is not None:
            out["error"] = rec.error
        if rec.error_code is not None:
            out["error_code"] = rec.error_code
        if rec.payload is not None:
            placeholder = dict(out)
            placeholder["payload"] = None
            overhead_bytes = (
                len(json.dumps(placeholder, separators=(",", ":")).encode("utf-8")) - 4
            )
            payload_budget = max(256, PROBE_MAX_PAYLOAD_BYTES - overhead_bytes)
            rec.payload = _enforce_payload_budget(
                dict(rec.payload), max_bytes=payload_budget
            )
            rec.diagnostics = dict(rec.payload.get("diagnostics") or {})
            out["payload"] = rec.payload
        else:
            out["diagnostics"] = dict(rec.diagnostics)
        return out

    async def get_probe(self) -> tuple[int, dict[str, Any]]:
        if (
            self._record.state == "running"
            and self._record.probe_id is not None
            and self._active_task is None
        ):
            await self._poll_backend_once()
        return 200, self._build_response()

    async def _poll_backend_once(self) -> None:
        rec = self._record
        if rec.state != "running" or rec.probe_id is None:
            return
        collect_fn = getattr(self._backend, "collect_probe", None)
        if not callable(collect_fn):
            return
        try:
            res = collect_fn(
                {
                    "boot_id": self._latch.boot_id,
                    "probe_id": rec.probe_id,
                    "output_dir": str(rec.staging_dir) if rec.staging_dir else "",
                    "max_shm_bytes": compute_shm_budget_bytes(
                        self._staging_root, shm_size_override=self._shm_size_override
                    ),
                }
            )
            if inspect.isawaitable(res):
                res = await res
            if isinstance(res, dict):
                self._apply_backend_result(res)
        except Exception as exc:
            self._finish_failed(rec.probe_id, "probe_collect_failed", str(exc))

    def _apply_backend_result(self, res: dict[str, Any]) -> None:
        rec = self._record
        status = str(res.get("status") or "").lower()
        if status == "completed":
            rec.state = "completed"
            rec.finished_at = self._clock()
            raw_payload = res.get("payload")
            if not isinstance(raw_payload, dict):
                raw_payload = res.get("raw_probe")
            if isinstance(raw_payload, dict):
                rec.payload = _enforce_payload_budget(dict(raw_payload))
                rec.diagnostics = dict(rec.payload.get("diagnostics") or {})
            elif isinstance(res.get("diagnostics"), dict):
                rec.diagnostics = dict(res["diagnostics"])
            if rec.staging_dir is not None:
                purge_probe_dir(rec.staging_dir)
        elif status == "aborted":
            rec.state = "aborted"
            rec.finished_at = self._clock()
            rec.error_code = str(res.get("error_code") or "probe_aborted")
            rec.error = str(res.get("message") or "Probe aborted")
            if rec.staging_dir is not None:
                purge_probe_dir(rec.staging_dir)
        elif status == "failed":
            rec.state = "failed"
            rec.finished_at = self._clock()
            rec.error_code = str(res.get("error_code") or "probe_failed")
            rec.error = str(res.get("message") or "Probe failed")
            if rec.staging_dir is not None:
                purge_probe_dir(rec.staging_dir)

    def _finish_failed(
        self,
        probe_id: str,
        error_code: str,
        message: str,
        *,
        purge_now: bool = True,
    ) -> None:
        rec = self._record
        if rec.probe_id != probe_id:
            return
        rec.state = "failed"
        rec.finished_at = self._clock()
        rec.error_code = error_code
        rec.error = message
        if purge_now and rec.staging_dir is not None:
            purge_probe_dir(rec.staging_dir)
            rec.staging_dir = None

    async def _abort_backend(self, probe_id: str, staging_dir: Path | None) -> None:
        abort_fn = getattr(self._backend, "abort_probe", None)
        if callable(abort_fn):
            try:
                res = abort_fn(
                    {
                        "boot_id": self._latch.boot_id,
                        "probe_id": probe_id,
                        "output_dir": str(staging_dir) if staging_dir else "",
                    }
                )
                if inspect.isawaitable(res):
                    await res
            except Exception:
                LOGGER.debug(
                    "Backend abort_probe failed for %s", probe_id, exc_info=True
                )

    async def _run_probe_lifecycle(
        self,
        probe_id: str,
        staging_dir: Path,
        max_shm_bytes: int,
        started_monotonic: float,
    ) -> None:
        try:
            while self._record.state == "running" and self._record.probe_id == probe_id:
                elapsed = self._clock() - started_monotonic
                if elapsed > self._wall_clock_cap_seconds:
                    await self._abort_backend(probe_id, staging_dir)
                    if (
                        self._record.probe_id == probe_id
                        and self._record.state == "running"
                    ):
                        self._record.state = "failed"
                        self._record.finished_at = self._clock()
                        self._record.error_code = "probe_timeout"
                        self._record.error = f"Probe exceeded {self._wall_clock_cap_seconds}s wall-clock cap"
                        self._record.diagnostics["wall_clock_seconds"] = round(
                            elapsed, 4
                        )
                    return

                staged_bytes = await asyncio.to_thread(
                    directory_size_bytes, staging_dir
                )
                if staged_bytes > max_shm_bytes:
                    await self._abort_backend(probe_id, staging_dir)
                    if (
                        self._record.probe_id == probe_id
                        and self._record.state == "running"
                    ):
                        self._record.state = "failed"
                        self._record.finished_at = self._clock()
                        self._record.error_code = "probe_shm_budget_exceeded"
                        self._record.error = f"Probe staging exceeded {max_shm_bytes} byte ceiling ({staged_bytes} bytes)"
                        self._record.diagnostics["raw_bytes_staged"] = staged_bytes
                    return

                await self._poll_backend_once()
                if self._record.state != "running":
                    return
                await asyncio.sleep(0.02)
        except asyncio.CancelledError:
            await self._abort_backend(probe_id, staging_dir)
            if self._record.probe_id == probe_id and self._record.state == "running":
                self._record.state = "aborted"
                self._record.finished_at = self._clock()
            raise
        finally:
            await asyncio.to_thread(purge_probe_dir, staging_dir)

    async def start_probe(self, body: Any) -> tuple[int, dict[str, Any]]:
        req = ProbeRequest.from_dict(body)
        async with self._get_lock():
            self._latch.check_expected_boot_id(req.expected_boot_id)
            snap = self._latch.snapshot()

            _, engine_paused, _ = await self._backend.check_live()
            if snap.paused or engine_paused:
                raise RolePausedError(boot_id=snap.boot_id)

            if self._record.state == "running" and self._record.probe_id is not None:
                raise ProbeInProgressError(
                    boot_id=snap.boot_id, probe_id=self._record.probe_id
                )

            now = self._clock()
            cooldown = self._effective_cooldown()
            if (
                self._last_started_monotonic is not None
                and cooldown > 0.0
                and (now - self._last_started_monotonic) < cooldown
            ):
                retry_after = cooldown - (now - self._last_started_monotonic)
                raise ProbeCooldownError(
                    boot_id=snap.boot_id,
                    retry_after_seconds=retry_after,
                    cooldown_seconds=cooldown,
                )

            try:
                active_plugin = load_engine_plugin()
            except EnginePluginLoadError as exc:
                raise SentinelError(
                    500,
                    "engine_plugin_load_error",
                    f"Failed loading ForgeEnginePlugin/v1 bundle: {exc}",
                    extra={"plugin_error_code": exc.code},
                ) from exc

            if active_plugin is None:
                raise SentinelError(
                    503,
                    "engine_plugin_required",
                    "ENGINE_PLUGIN_REQUIRED: ForgeEnginePlugin/v1 bundle must be staged at "
                    "GPUSTACK_FORGE_ENGINE_PLUGIN_DIR before probing",
                )

            probe_id = str(uuid.uuid4())
            staging_dir = self._staging_root / probe_id
            max_shm_bytes = compute_shm_budget_bytes(
                self._staging_root, shm_size_override=self._shm_size_override
            )
            staging_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
            with contextlib.suppress(OSError):
                os.chmod(staging_dir, 0o700)

            engine_name = canonical_engine_name(getattr(self._backend, "engine", ""))
            self._last_started_monotonic = now
            self._record = _ProbeRecord(
                probe_id=probe_id,
                state="running",
                steps=req.steps,
                started_at=now,
                staging_dir=staging_dir,
                diagnostics={
                    "max_shm_bytes": max_shm_bytes,
                    "wall_clock_cap_seconds": self._wall_clock_cap_seconds,
                    "engine_plugin_active": True,
                    "engine_plugin_protocol_version": (
                        active_plugin.protocol_version
                        or FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION
                    ),
                },
            )
            boot_id = snap.boot_id

        # Execute the plugin outside self._get_lock() so DELETE /gpustack/v1/probe
        # can abort a slow or hung probe immediately without waiting for wall_clock_cap.
        return await self._run_plugin_probe(
            active_plugin,
            req=req,
            probe_id=probe_id,
            staging_dir=staging_dir,
            max_shm_bytes=max_shm_bytes,
            engine_name=engine_name,
            boot_id=boot_id,
            now=now,
        )

    async def _run_plugin_probe(
        self,
        plugin: LoadedEnginePlugin,
        *,
        req: ProbeRequest,
        probe_id: str,
        staging_dir: Path,
        max_shm_bytes: int,
        engine_name: str,
        boot_id: str,
        now: float,
    ) -> tuple[int, dict[str, Any]]:
        engine_ctx: dict[str, Any] = {
            "backend": self._backend,
            "engine": engine_name,
            "boot_id": boot_id,
            "probe_id": probe_id,
            "staging_dir": str(staging_dir),
        }
        budget: dict[str, Any] = {
            "steps": req.steps,
            "max_shm_bytes": max_shm_bytes,
            "wall_clock_cap_seconds": self._wall_clock_cap_seconds,
            "max_payload_bytes": PROBE_MAX_PAYLOAD_BYTES,
            "max_subgraph_nodes": MAX_FX_SUBGRAPH_NODES,
            "engine_version": req.engine_version or "0.0.0",
            "manufacturer": req.manufacturer or "nvidia",
            "architecture": req.architecture or "unknown",
            "metadata": dict(req.metadata),
        }
        started_wall = self._clock()
        coro: Any | None = None
        plugin_res: Any = None
        sync_task: asyncio.Task[Any] | None = None
        worker_done = threading.Event()
        defer_purge = threading.Event()

        def _invoke_sync_plugin() -> Any:
            try:
                return plugin.discover_and_probe(engine_ctx, budget)
            finally:
                worker_done.set()
                if defer_purge.is_set():
                    purge_probe_dir(staging_dir)

        async def _purge_or_defer() -> None:
            if sync_task is not None and not worker_done.is_set():
                defer_purge.set()
                # Re-check after setting the flag to close the narrow race where the
                # worker thread finished between the first check and defer_purge.set().
                if worker_done.is_set():
                    await asyncio.to_thread(purge_probe_dir, staging_dir)
            else:
                await asyncio.to_thread(purge_probe_dir, staging_dir)

        try:
            if inspect.iscoroutinefunction(plugin.discover_and_probe):
                coro = plugin.discover_and_probe(engine_ctx, budget)
            else:
                sync_task = asyncio.create_task(asyncio.to_thread(_invoke_sync_plugin))
                async with self._get_lock():
                    if (
                        self._record.probe_id != probe_id
                        or self._record.state != "running"
                    ):
                        sync_task.cancel()
                        self._record.staging_dir = None
                        await _purge_or_defer()
                        return 200, self._build_response()
                    self._active_task = sync_task
                    self._sync_defer_purge[probe_id] = (worker_done, defer_purge)
                try:
                    raw_res = await asyncio.wait_for(
                        sync_task,
                        timeout=self._wall_clock_cap_seconds,
                    )
                except asyncio.CancelledError:
                    async with self._get_lock():
                        if self._active_task is sync_task:
                            self._active_task = None
                        self._sync_defer_purge.pop(probe_id, None)
                        if (
                            self._record.probe_id == probe_id
                            and self._record.state == "aborted"
                        ):
                            self._record.staging_dir = None
                            await _purge_or_defer()
                            return 200, self._build_response()
                    raise
                finally:
                    async with self._get_lock():
                        if self._active_task is sync_task:
                            self._active_task = None
                        self._sync_defer_purge.pop(probe_id, None)
                if inspect.isawaitable(raw_res):
                    coro = raw_res
                else:
                    plugin_res = raw_res
        except TimeoutError as exc:
            async with self._get_lock():
                self._finish_failed(
                    probe_id,
                    "probe_timeout",
                    f"Engine plugin probe exceeded {self._wall_clock_cap_seconds}s wall-clock cap",
                    purge_now=False,
                )
                self._record.staging_dir = None
            await self._abort_backend(probe_id, staging_dir)
            await _purge_or_defer()
            raise SentinelError(
                500,
                "probe_timeout",
                f"Engine plugin probe exceeded {self._wall_clock_cap_seconds}s wall-clock cap",
            ) from exc
        except SentinelError as exc:
            async with self._get_lock():
                self._finish_failed(
                    probe_id, exc.error_code, exc.message, purge_now=False
                )
                self._record.staging_dir = None
            await _purge_or_defer()
            raise
        except Exception as exc:
            async with self._get_lock():
                self._finish_failed(
                    probe_id,
                    "engine_plugin_probe_failed",
                    f"Engine plugin discover_and_probe failed: {exc}",
                    purge_now=False,
                )
                self._record.staging_dir = None
            await _purge_or_defer()
            raise SentinelError(
                500,
                "engine_plugin_probe_failed",
                f"Engine plugin discover_and_probe failed: {exc}",
            ) from exc

        if coro is not None:
            async with self._get_lock():
                if self._record.probe_id != probe_id or self._record.state != "running":
                    close_fn = getattr(coro, "close", None)
                    if callable(close_fn):
                        close_fn()
                    self._record.staging_dir = None
                    await asyncio.to_thread(purge_probe_dir, staging_dir)
                    return 200, self._build_response()
                self._last_started_monotonic = now

                async def _drive_async_plugin_probe() -> None:
                    try:
                        res = await asyncio.wait_for(
                            coro, timeout=self._wall_clock_cap_seconds
                        )
                        self._finalize_plugin_probe_result(
                            res,
                            plugin=plugin,
                            req=req,
                            probe_id=probe_id,
                            engine_name=engine_name,
                            max_shm_bytes=max_shm_bytes,
                            now=now,
                            started_wall=started_wall,
                        )
                    except asyncio.CancelledError:
                        await self._abort_backend(probe_id, staging_dir)
                        if (
                            self._record.probe_id == probe_id
                            and self._record.state == "running"
                        ):
                            self._record.state = "aborted"
                            self._record.finished_at = self._clock()
                        raise
                    except TimeoutError:
                        await self._abort_backend(probe_id, staging_dir)
                        self._finish_failed(
                            probe_id,
                            "probe_timeout",
                            f"Engine plugin probe exceeded {self._wall_clock_cap_seconds}s wall-clock cap",
                            purge_now=False,
                        )
                    except SentinelError as exc:
                        self._finish_failed(
                            probe_id, exc.error_code, exc.message, purge_now=False
                        )
                    except Exception as exc:
                        self._finish_failed(
                            probe_id,
                            "engine_plugin_probe_failed",
                            f"Engine plugin discover_and_probe failed: {exc}",
                            purge_now=False,
                        )
                    finally:
                        self._record.staging_dir = None
                        await asyncio.to_thread(purge_probe_dir, staging_dir)
                        if self._active_task is asyncio.current_task():
                            self._active_task = None

                self._active_task = asyncio.create_task(_drive_async_plugin_probe())
                return 202, self._build_response()

        try:
            async with self._get_lock():
                if self._record.probe_id != probe_id or self._record.state != "running":
                    return 200, self._build_response()
                self._finalize_plugin_probe_result(
                    plugin_res,
                    plugin=plugin,
                    req=req,
                    probe_id=probe_id,
                    engine_name=engine_name,
                    max_shm_bytes=max_shm_bytes,
                    now=now,
                    started_wall=started_wall,
                )
                return 200, self._build_response()
        except SentinelError as exc:
            async with self._get_lock():
                self._finish_failed(
                    probe_id, exc.error_code, exc.message, purge_now=False
                )
                self._record.staging_dir = None
            raise
        finally:
            await asyncio.to_thread(purge_probe_dir, staging_dir)

    def _finalize_plugin_probe_result(
        self,
        plugin_res: Any,
        *,
        plugin: LoadedEnginePlugin,
        req: ProbeRequest,
        probe_id: str,
        engine_name: str,
        max_shm_bytes: int,
        now: float,
        started_wall: float,
    ) -> None:
        if not isinstance(plugin_res, dict):
            raise SentinelError(
                500,
                "engine_plugin_probe_failed",
                "Engine plugin discover_and_probe must return a mapping payload",
            )

        def _coerce_nonneg_float(val: Any) -> float:
            if val is None or isinstance(val, bool):
                return 0.0
            try:
                f = float(val)
            except (TypeError, ValueError):
                return 0.0
            return f if math.isfinite(f) and f >= 0.0 else 0.0

        def _coerce_nonneg_int(val: Any, *, minimum: int = 0) -> int:
            if val is None or isinstance(val, bool):
                return minimum
            try:
                iv = int(val)
            except (TypeError, ValueError):
                return minimum
            return max(minimum, iv)

        raw_defs = plugin_res.get("definitions")
        if raw_defs is None:
            norm_defs: list[Any] = []
        elif isinstance(raw_defs, list):
            norm_defs = list(raw_defs)
        else:
            raise SentinelError(
                500,
                "engine_plugin_probe_failed",
                "Engine plugin probe 'definitions' must be a list",
            )

        raw_wls = plugin_res.get("workloads")
        if raw_wls is None:
            norm_wls: list[Any] = []
        elif isinstance(raw_wls, list):
            norm_wls = list(raw_wls)
        else:
            raise SentinelError(
                500,
                "engine_plugin_probe_failed",
                "Engine plugin probe 'workloads' must be a list",
            )

        raw_units = plugin_res.get("capture_units")
        if raw_units is None:
            raw_units = plugin_res.get("captureUnits")
        filtered_excluded = 0
        valid_units: list[dict[str, Any]] = []
        seen_capture_ids: set[str] = set()
        if isinstance(raw_units, list):
            for item in raw_units:
                try:
                    checked = validate_capture_unit(item)
                except ValueError:
                    filtered_excluded += 1
                    continue
                cid = str(checked["captureId"])
                if cid in seen_capture_ids:
                    continue
                seen_capture_ids.add(cid)
                valid_units.append(checked)

        raw_bottlenecks = plugin_res.get("bottlenecks")
        valid_bottlenecks: list[dict[str, Any]] = []
        seen_bn_keys: set[str] = set()
        if isinstance(raw_bottlenecks, list):
            for bn in raw_bottlenecks:
                if not isinstance(bn, dict):
                    continue
                b_key = str(bn.get("local_kernel_key") or "").strip()
                b_fam = str(bn.get("op_family") or "").strip()
                if not b_key or is_excluded_capture_target(b_fam or b_key):
                    filtered_excluded += 1
                    continue
                try:
                    parsed = parse_local_kernel_key(b_key, allow_capture_units=True)
                except ValueError:
                    filtered_excluded += 1
                    continue
                bn_copy = dict(bn)
                bn_copy["local_kernel_key"] = b_key
                bn_copy["op_family"] = parsed["op_family"]
                valid_bottlenecks.append(bn_copy)
                seen_bn_keys.add(b_key)

        for unit in valid_units:
            ukey = str(unit["localKernelKey"])
            if ukey in seen_bn_keys:
                continue
            unit_op_fam = parse_local_kernel_key(ukey, allow_capture_units=True)[
                "op_family"
            ]
            valid_bottlenecks.append(
                {
                    "local_kernel_key": ukey,
                    "op_family": unit_op_fam,
                    "gpu_time_us": _coerce_nonneg_float(unit.get("observedDurationUs")),
                    "gpu_time_share_percent": _coerce_nonneg_float(
                        unit.get("gpuTimeSharePercent")
                    ),
                    "call_count": _coerce_nonneg_int(unit.get("callCount"), minimum=1),
                    "hook_status": "serving_hooked",
                }
            )
            seen_bn_keys.add(ukey)

        raw_caps = plugin_res.get("capabilities")
        op_hooks: dict[str, str] = {}
        if isinstance(raw_caps, dict) and isinstance(raw_caps.get("op_hooks"), dict):
            op_hooks = {
                str(k): str(v) for k, v in raw_caps["op_hooks"].items() if str(k)
            }
        op_hooks.setdefault(OP_CUSTOM_OP, "serving_hooked")
        op_hooks.setdefault(OP_FX_SUBGRAPH, "serving_hooked")
        for bn in valid_bottlenecks:
            bn_fam = str(bn.get("op_family") or "").strip()
            if bn_fam:
                op_hooks.setdefault(bn_fam, "serving_hooked")

        raw_diag = plugin_res.get("diagnostics")
        diagnostics: dict[str, Any] = (
            dict(raw_diag) if isinstance(raw_diag, dict) else {}
        )
        diagnostics["filtered_excluded_count"] = (
            _coerce_nonneg_int(diagnostics.get("filtered_excluded_count"))
            + filtered_excluded
        )
        diagnostics["max_shm_bytes"] = max_shm_bytes
        diagnostics["wall_clock_cap_seconds"] = self._wall_clock_cap_seconds
        diagnostics["wall_clock_seconds"] = round(
            max(0.0, self._clock() - started_wall), 4
        )
        diagnostics["engine_plugin_active"] = True
        diagnostics["engine_plugin_protocol_version"] = (
            plugin.protocol_version or FORGE_ENGINE_PLUGIN_PROTOCOL_VERSION
        )

        payload: dict[str, Any] = {
            "schema_version": str(
                plugin_res.get("schema_version") or "flashinfer-trace/v1"
            ),
            "engine": str(plugin_res.get("engine") or engine_name),
            "engine_version": str(
                plugin_res.get("engine_version") or req.engine_version or "0.0.0"
            ),
            "manufacturer": str(
                plugin_res.get("manufacturer") or req.manufacturer or "nvidia"
            ),
            "architecture": str(
                plugin_res.get("architecture") or req.architecture or "unknown"
            ),
            "definitions": norm_defs,
            "workloads": norm_wls,
            "bottlenecks": valid_bottlenecks,
            "capture_units": valid_units,
            "capabilities": {"op_hooks": op_hooks},
            "diagnostics": diagnostics,
        }
        if isinstance(plugin_res.get("window_metrics"), dict):
            payload["window_metrics"] = dict(plugin_res["window_metrics"])
        if isinstance(plugin_res.get("runtime_environment"), dict):
            payload["runtime_environment"] = dict(plugin_res["runtime_environment"])
        san_profile = sanitize_model_profile(
            plugin_res.get("model_profile")
            if plugin_res.get("model_profile") is not None
            else plugin_res.get("modelProfile")
        )
        if san_profile is not None:
            payload["model_profile"] = san_profile

        self._last_started_monotonic = now
        self._record = _ProbeRecord(
            probe_id=probe_id,
            state="completed",
            steps=req.steps,
            started_at=now,
            finished_at=self._clock(),
            staging_dir=None,
            diagnostics=dict(diagnostics),
            payload=_enforce_payload_budget(payload),
        )

    async def delete_probe(self) -> tuple[int, dict[str, Any]]:
        async with self._get_lock():
            rec = self._record
            active_task = self._active_task
            self._active_task = None
            if active_task is not None and not active_task.done():
                active_task.cancel()
                try:
                    await active_task
                except asyncio.CancelledError:
                    pass
                except Exception:
                    pass

            if rec.probe_id is not None and rec.state == "running":
                await self._abort_backend(rec.probe_id, rec.staging_dir)
                rec.state = "aborted"
                rec.finished_at = self._clock()
            if rec.staging_dir is not None:
                staging_dir = rec.staging_dir
                rec.staging_dir = None
                defer_pair = (
                    self._sync_defer_purge.get(rec.probe_id)
                    if rec.probe_id is not None
                    else None
                )
                if defer_pair is not None and not defer_pair[0].is_set():
                    defer_pair[1].set()
                    if defer_pair[0].is_set():
                        await asyncio.to_thread(purge_probe_dir, staging_dir)
                else:
                    await asyncio.to_thread(purge_probe_dir, staging_dir)
            return 200, self._build_response()


_PTXAS_SM_RE = re.compile(r"\bsm_(\d+)([a-z]*)\b")
_RUNTIME_ENV_KEYS: tuple[str, ...] = (
    "libc_ver",
    "cuda_driver_version",
    "cuda_runtime_version",
    "hip_runtime_version",
    "ptxas_max_isa",
)
_RUNTIME_ENV_CAMEL_TO_SNAKE: dict[str, str] = {
    "libcVer": "libc_ver",
    "cudaDriverVersion": "cuda_driver_version",
    "cudaRuntimeVersion": "cuda_runtime_version",
    "hipRuntimeVersion": "hip_runtime_version",
    "ptxasMaxIsa": "ptxas_max_isa",
}
_RUNTIME_ENV_LOCK = threading.Lock()
_RUNTIME_ENV_CACHE: tuple[bool, dict[str, str]] | None = None


def _sanitize_runtime_env_value(raw: Any) -> str | None:
    if not isinstance(raw, str):
        return None
    trimmed = raw.strip()
    if not trimmed:
        return None
    if len(trimmed.encode("utf-8")) > MAX_RUNTIME_ENV_VALUE_LENGTH:
        return None
    if any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in trimmed):
        return None
    return trimmed


def sanitize_runtime_environment(raw: Mapping[str, Any] | None) -> dict[str, str]:
    """Normalize and bound a runtime_environment dictionary, omitting invalid/empty values."""
    if not isinstance(raw, Mapping):
        return {}
    out: dict[str, str] = {}
    for k, v in raw.items():
        ks = str(k).strip()
        canonical = _RUNTIME_ENV_CAMEL_TO_SNAKE.get(ks, ks)
        if canonical not in _RUNTIME_ENV_KEYS:
            continue
        cleaned = _sanitize_runtime_env_value(v)
        if cleaned is not None:
            out[canonical] = cleaned
    return out


def _parse_ptxas_max_isa(help_text: str) -> str | None:
    best_rank: tuple[int, int, str] | None = None
    best_isa: str | None = None
    for match in _PTXAS_SM_RE.finditer(help_text.lower()):
        num = int(match.group(1))
        suffix = match.group(2)
        rank = (num, 1 if suffix else 0, suffix)
        if best_rank is None or rank > best_rank:
            best_rank = rank
            best_isa = f"sm_{num}{suffix}"
    return best_isa


def _probe_cuda_driver_version(
    *,
    nvidia_version_path: str | Path = "/sys/module/nvidia/version",
    ctypes_module: Any | None = None,
) -> str | None:
    try:
        p = Path(nvidia_version_path)
        if p.is_file():
            raw = p.read_text(encoding="utf-8", errors="ignore").strip()
            if raw:
                token = raw.split()[0]
                cleaned = _sanitize_runtime_env_value(token)
                if cleaned:
                    return cleaned
    except OSError:
        pass

    ct = ctypes if ctypes_module is None else ctypes_module
    try:
        lib = ct.CDLL("libcuda.so.1")
        fn = getattr(lib, "cuDriverGetVersion", None)
        if fn is None:
            return None
        ver_c = ct.c_int(0)
        if int(fn(ct.byref(ver_c))) == 0 and int(ver_c.value) > 0:
            raw_v = int(ver_c.value)
            return _sanitize_runtime_env_value(
                f"{raw_v // 1000}.{(raw_v % 1000) // 10}"
            )
    except Exception:
        return None
    return None


def _probe_ptxas_max_isa(
    *,
    which_fn: Callable[[str], str | None] | None = None,
    run_cmd_fn: Callable[..., Any] | None = None,
) -> str | None:
    locator = shutil.which if which_fn is None else which_fn
    ptxas_bin = locator("ptxas")
    if not ptxas_bin and which_fn is None:
        fallback = Path("/usr/local/cuda/bin/ptxas")
        if fallback.is_file() and os.access(fallback, os.X_OK):
            ptxas_bin = str(fallback)
    if not ptxas_bin:
        return None
    runner = subprocess.run if run_cmd_fn is None else run_cmd_fn
    try:
        proc = runner(
            [ptxas_bin, "--help"],
            capture_output=True,
            text=True,
            timeout=2.0,
            check=False,
        )
        combined = (
            f"{getattr(proc, 'stdout', '') or ''}\n{getattr(proc, 'stderr', '') or ''}"
        )
        return _sanitize_runtime_env_value(_parse_ptxas_max_isa(combined))
    except Exception:
        return None


def collect_runtime_environment(
    *,
    torch_module: Any | None = None,
    which_fn: Callable[[str], str | None] | None = None,
    run_cmd_fn: Callable[..., Any] | None = None,
    platform_module: Any | None = None,
    ctypes_module: Any | None = None,
    nvidia_version_path: str | Path = "/sys/module/nvidia/version",
) -> dict[str, str]:
    """Collect bounded runtime library/driver versions for ``/gpustack/v1/runtime_config``.

    Omits unavailable fields cleanly and never triggers an eager ``import torch``.
    """
    env: dict[str, str] = {}
    plat = _platform if platform_module is None else platform_module
    try:
        libc_fn = getattr(plat, "libc_ver", None)
        if callable(libc_fn):
            _, libc_ver = libc_fn()
            cleaned = _sanitize_runtime_env_value(libc_ver)
            if cleaned:
                env["libc_ver"] = cleaned
    except Exception:
        pass

    driver_ver = _probe_cuda_driver_version(
        nvidia_version_path=nvidia_version_path,
        ctypes_module=ctypes_module,
    )
    if driver_ver:
        env["cuda_driver_version"] = driver_ver

    tmod = torch_module if torch_module is not None else sys.modules.get("torch")
    if tmod is not None:
        ver_obj = getattr(tmod, "version", None)
        cuda_rt = _sanitize_runtime_env_value(getattr(ver_obj, "cuda", None))
        if cuda_rt:
            env["cuda_runtime_version"] = cuda_rt
        hip_rt = _sanitize_runtime_env_value(getattr(ver_obj, "hip", None))
        if hip_rt:
            env["hip_runtime_version"] = hip_rt

    ptxas_isa = _probe_ptxas_max_isa(which_fn=which_fn, run_cmd_fn=run_cmd_fn)
    if ptxas_isa:
        env["ptxas_max_isa"] = ptxas_isa

    return env


def get_cached_runtime_environment() -> dict[str, str]:
    """Return cached runtime environment, refreshing once if ``torch`` is imported later."""
    global _RUNTIME_ENV_CACHE
    torch_loaded = "torch" in sys.modules
    with _RUNTIME_ENV_LOCK:
        if _RUNTIME_ENV_CACHE is not None and (
            _RUNTIME_ENV_CACHE[0] or not torch_loaded
        ):
            return dict(_RUNTIME_ENV_CACHE[1])
    collected = collect_runtime_environment()
    with _RUNTIME_ENV_LOCK:
        _RUNTIME_ENV_CACHE = (torch_loaded, dict(collected))
    return collected


def reset_runtime_environment_cache() -> None:
    """Clear the cached runtime environment probe (used by tests)."""
    global _RUNTIME_ENV_CACHE
    with _RUNTIME_ENV_LOCK:
        _RUNTIME_ENV_CACHE = None
