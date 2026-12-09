"""Short-window /gpustack/v1/probe controller, /dev/shm staging, and FlashInfer Trace distillation."""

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
from collections.abc import Callable, Collection, Mapping
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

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
    UnsupportedEngineVersionError,
)
from gpustack_engine_sentinel.verifier_families import get_op_hook_capability
from gpustack_engine_sentinel.verifier_families.moe_gemm import (
    M2_OP_FAMILIES,
    M2_OP_REFERENCES,
    OP_FP8_BLOCK_SCALED_GEMM,
    OP_MOE_GROUPED_GEMM,
    get_m2_op_hook_capability,
    supports_fp8_block_scaled_gemm,
)

LOGGER = logging.getLogger(__name__)

ALLOWED_OP_FAMILIES: frozenset[str] = frozenset(
    {
        "rmsnorm",
        "fused_add_rmsnorm",
        "layernorm",
        "rope_kv_append",
        "activation_quant",
        "moe_router_topk",
        "moe_permute_unpermute",
        "paged_attention",
        "ragged_prefill_attention",
        "mla_local",
        "linear_attention_recurrent",
        "speculative_verify",
        "sampling_logits",
        "custom_elementwise_fusion",
    }
)

ALLOWED_LINEAR_ATTENTION_VARIANTS: frozenset[str] = frozenset({"gdn", "kda", "mamba2"})

OP_CUSTOM_OP = "custom_op"
OP_FX_SUBGRAPH = "fx_subgraph"
CAPTURE_UNIT_OP_FAMILIES: frozenset[str] = frozenset({OP_CUSTOM_OP, OP_FX_SUBGRAPH})
MIN_FX_SUBGRAPH_NODES = 2
MAX_FX_SUBGRAPH_NODES = 5
MAX_CAPTURE_ID_LENGTH = 128

_GPU_EXEC_CATEGORIES: frozenset[str] = frozenset(
    {"kernel", "gpu_kernel", "hip_kernel", "gpu_op", "cuda_graph"}
)
_GPU_MEM_CATEGORIES: frozenset[str] = frozenset({"gpu_memcpy", "gpu_memset"})
_NON_GPU_CATEGORIES: frozenset[str] = frozenset(
    {
        "python_function",
        "cpu_op",
        "user_annotation",
        "cuda_runtime",
        "hip_runtime",
        "cuda_driver",
        "hip_driver",
        "ac2g",
        "overhead",
        "gpu_user_annotation",
        "cpu_instant_event",
        "trace",
        "runtime",
    }
)
_RUNTIME_LAUNCH_CATEGORIES: frozenset[str] = frozenset(
    {"cuda_runtime", "hip_runtime", "cuda_driver", "hip_driver"}
)

_EXACT_EXCLUDED_OPS: frozenset[str] = frozenset(
    {
        "gemm",
        "matmul",
        "bmm",
        "addmm",
        "mm",
        "sgemm",
        "hgemm",
        "bgemm",
        "igemm",
        "dgemm",
        "aten::mm",
        "aten::addmm",
        "aten::bmm",
        "aten::matmul",
        "aten::linear",
        "aten::baddbmm",
        "linear",
        "nn.linear",
        "torch.nn.functional.linear",
        "fp8_blockwise_gemm",
        "mxfp8_gemm",
        "nvfp4_gemm",
        "cutlass_block_scaled_gemm",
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

_EXCLUDED_SUBSTRINGS: tuple[str, ...] = (
    "cublas",
    "hipblas",
    "rocblas",
    "deep_gemm",
    "deepgemm",
    "block_scaled_gemm",
    "blockwise_gemm",
    "fp8_blockwise_gemm",
    "mxfp8_gemm",
    "nvfp4_gemm",
    "cutlass_block_scaled_gemm",
    "cutlass_gemm",
    "cutlass::gemm",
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
    "aten::mm",
    "aten::addmm",
    "aten::bmm",
    "aten::matmul",
    "aten::linear",
    "nn.linear",
    "torch.nn.functional.linear",
)

_EXCLUDED_TOKEN_RE = re.compile(
    r"(^|[^a-z0-9])(gemm|sgemm|hgemm|bgemm|igemm|dgemm|matmul|bmm|addmm|baddbmm|mm)([^a-z0-9]|$)"
)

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
_HOST_SYNC_ATEN_OVERLOAD_PREFIXES: tuple[str, ...] = tuple(
    f"{op}." for op in sorted(_HOST_SYNC_EXACT_OPS) if op.startswith("aten")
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

_OP_FAMILY_PATTERNS: tuple[tuple[str, tuple[str, ...]], ...] = (
    (
        "fused_add_rmsnorm",
        (
            "fused_add_rmsnorm",
            "fused_add_rms_norm",
            "fusedaddrmsnorm",
            "fusedaddrmsnormkernel",
            "add_rms_norm",
            "add_rmsnorm",
        ),
    ),
    ("rmsnorm", ("rmsnorm", "rms_norm")),
    ("layernorm", ("layernorm", "layer_norm")),
    (
        "linear_attention_recurrent",
        (
            "linear_attention_recurrent",
            "gated_delta_rule",
            "gated_delta_net",
            "fused_recurrent_gated_delta",
            "chunk_gated_delta",
            "fused_recurrent_kda",
            "chunk_kda",
            "kimi_delta",
            "mamba2",
            "mamba_chunk_scan",
            "selective_state_update",
            "selective_scan",
            "ssd_chunk_scan",
            "gdn_recurrent",
        ),
    ),
    (
        "rope_kv_append",
        (
            "rope_kv_append",
            "rotary_embedding",
            "apply_rotary",
            "rope",
            "reshape_and_cache",
            "append_paged_kv",
            "kv_cache_append",
        ),
    ),
    (
        "activation_quant",
        (
            "activation_quant",
            "silu_and_mul",
            "mul_silu",
            "silu_mul",
            "gelu_and_mul",
            "swiglu",
            "scaled_fp8_quant",
            "dynamic_scaled_fp8_quant",
            "static_scaled_fp8_quant",
            "per_token_group_quant",
            "per_token_quant",
            "act_quant",
        ),
    ),
    (
        "moe_router_topk",
        ("moe_router_topk", "topk_softmax", "moe_router", "grouped_topk", "fused_topk"),
    ),
    (
        "moe_permute_unpermute",
        (
            "moe_permute_unpermute",
            "moe_permute",
            "moe_unpermute",
            "moe_align_block_size",
            "moe_sum",
            "moe_shuffle",
        ),
    ),
    (
        "paged_attention",
        (
            "paged_attention",
            "flash_attn_with_kvcache",
            "batch_decode_with_paged_kv",
            "paged_kv",
        ),
    ),
    (
        "ragged_prefill_attention",
        (
            "ragged_prefill_attention",
            "batch_prefill_with_ragged_kv",
            "flash_attn_varlen",
            "ragged_prefill",
        ),
    ),
    (
        "mla_local",
        ("mla_local", "flash_mla", "concat_mla", "mla_decode", "mla_prefill"),
    ),
    (
        "speculative_verify",
        (
            "speculative_verify",
            "verify_tree",
            "rejection_sample",
            "spec_verify",
            "eagle_verify",
        ),
    ),
    (
        "sampling_logits",
        (
            "sampling_logits",
            "top_k_top_p",
            "sampling_from_probs",
            "min_p_sampling",
            "renorm_probs",
            "logits_processor",
        ),
    ),
    (
        "custom_elementwise_fusion",
        (
            "custom_elementwise_fusion",
            "fused_add",
            "elementwise_fusion",
            "fused_bias",
            "fused_mul",
        ),
    ),
)

_OP_REFERENCES: dict[str, str] = {
    "rmsnorm": (
        "def run(x, weight, eps=1e-6):\n"
        "    return x * torch.rsqrt(x.pow(2).mean(-1, keepdim=True) + eps) * weight"
    ),
    "fused_add_rmsnorm": (
        "def run(x, residual, weight, eps=1e-6):\n"
        "    res_f = x.float() + residual.float()\n"
        "    out_f = res_f * torch.rsqrt(res_f.pow(2).mean(-1, keepdim=True) + eps) * weight.float()\n"
        "    return (out_f.to(x.dtype), res_f.to(residual.dtype))"
    ),
    "layernorm": (
        "def run(x, weight, bias=None, eps=1e-5):\n"
        "    return torch.nn.functional.layer_norm(x, (x.shape[-1],), weight, bias, eps)"
    ),
    "rope_kv_append": (
        "def run(q, k, cos, sin):\n"
        "    c = cos.unsqueeze(-2) if cos.ndim < q.ndim else cos\n"
        "    s = sin.unsqueeze(-2) if sin.ndim < q.ndim else sin\n"
        "    half = q.shape[-1] // 2\n"
        "    if half == 0:\n"
        "        return (q * c, k * c)\n"
        "    q_rot = torch.cat((-q[..., half : 2 * half], q[..., :half]), dim=-1)\n"
        "    k_rot = torch.cat((-k[..., half : 2 * half], k[..., :half]), dim=-1)\n"
        "    c_use = c[..., : 2 * half]\n"
        "    s_use = s[..., : 2 * half]\n"
        "    return (\n"
        "        q[..., : 2 * half] * c_use + q_rot * s_use,\n"
        "        k[..., : 2 * half] * c_use + k_rot * s_use,\n"
        "    )"
    ),
    "activation_quant": (
        "def run(x):\n"
        "    half = x.shape[-1] // 2\n"
        "    if half == 0:\n"
        "        return torch.nn.functional.silu(x)\n"
        "    return torch.nn.functional.silu(x[..., :half]) * x[..., half : 2 * half]"
    ),
    "moe_router_topk": (
        "def run(logits, top_k=8):\n"
        "    k = max(1, min(int(top_k), logits.shape[-1]))\n"
        "    probs = torch.softmax(logits, dim=-1)\n"
        "    return torch.topk(probs, k=k, dim=-1)"
    ),
    "moe_permute_unpermute": (
        "def run(x, indices=None):\n"
        "    if indices is None:\n"
        "        indices = torch.arange(x.shape[0] - 1, -1, -1, device=x.device, dtype=torch.long)\n"
        "    return x.index_select(0, indices)"
    ),
    "paged_attention": (
        "def run(q, k_cache, v_cache):\n"
        "    scale = q.shape[-1] ** -0.5\n"
        "    if q.ndim == 3:\n"
        "        qh = q.transpose(0, 1)\n"
        "        kh = k_cache.transpose(0, 1)\n"
        "        vh = v_cache.transpose(0, 1)\n"
        "        scores = torch.matmul(qh, kh.transpose(-2, -1)) * scale\n"
        "        probs = torch.softmax(scores, dim=-1)\n"
        "        return torch.matmul(probs, vh).transpose(0, 1)\n"
        "    scores = torch.matmul(q, k_cache.transpose(-2, -1)) * scale\n"
        "    probs = torch.softmax(scores, dim=-1)\n"
        "    return torch.matmul(probs, v_cache)"
    ),
    "ragged_prefill_attention": (
        "def run(q, k, v):\n"
        "    scale = q.shape[-1] ** -0.5\n"
        "    if q.ndim == 3:\n"
        "        qh = q.transpose(0, 1)\n"
        "        kh = k.transpose(0, 1)\n"
        "        vh = v.transpose(0, 1)\n"
        "        scores = torch.matmul(qh, kh.transpose(-2, -1)) * scale\n"
        "        t = scores.shape[-1]\n"
        "        mask = torch.triu(torch.ones((t, t), device=q.device, dtype=torch.bool), diagonal=1)\n"
        "        scores = scores.masked_fill(mask, float('-inf'))\n"
        "        probs = torch.softmax(scores, dim=-1)\n"
        "        return torch.matmul(probs, vh).transpose(0, 1)\n"
        "    scores = torch.matmul(q, k.transpose(-2, -1)) * scale\n"
        "    t = scores.shape[-1]\n"
        "    mask = torch.triu(torch.ones((t, t), device=q.device, dtype=torch.bool), diagonal=1)\n"
        "    scores = scores.masked_fill(mask, float('-inf'))\n"
        "    probs = torch.softmax(scores, dim=-1)\n"
        "    return torch.matmul(probs, v)"
    ),
    "mla_local": (
        "def run(q_nope, q_pe, kv_c, k_pe):\n"
        "    q = torch.cat((q_nope, q_pe), dim=-1)\n"
        "    k = torch.cat((kv_c, k_pe), dim=-1)\n"
        "    scale = q.shape[-1] ** -0.5\n"
        "    if q.ndim == 3:\n"
        "        qh = q.transpose(0, 1)\n"
        "        kh = k.transpose(0, 1)\n"
        "        vh = kv_c.transpose(0, 1)\n"
        "        scores = torch.matmul(qh, kh.transpose(-2, -1)) * scale\n"
        "        probs = torch.softmax(scores, dim=-1)\n"
        "        return torch.matmul(probs, vh).transpose(0, 1)\n"
        "    scores = torch.matmul(q, k.transpose(-2, -1)) * scale\n"
        "    probs = torch.softmax(scores, dim=-1)\n"
        "    return torch.matmul(probs, kv_c)"
    ),
    "speculative_verify": (
        "def run(draft_logits, target_logits):\n"
        "    draft_probs = torch.softmax(draft_logits, dim=-1)\n"
        "    target_probs = torch.softmax(target_logits, dim=-1)\n"
        "    ratio = target_probs / draft_probs.clamp_min(1e-8)\n"
        "    return torch.clamp(ratio, max=1.0)"
    ),
    "sampling_logits": (
        "def run(logits, top_k=50, top_p=0.9):\n"
        "    k = max(1, min(int(top_k), logits.shape[-1]))\n"
        "    top_vals, top_idx = torch.topk(logits, k=k, dim=-1)\n"
        "    probs = torch.softmax(top_vals, dim=-1)\n"
        "    cumprobs = torch.cumsum(probs, dim=-1)\n"
        "    keep = (cumprobs - probs) <= float(top_p)\n"
        "    masked = probs * keep.to(probs.dtype)\n"
        "    norm = masked.sum(dim=-1, keepdim=True).clamp_min(1e-8)\n"
        "    return (masked / norm, top_idx)"
    ),
    "custom_elementwise_fusion": "def run(x, y):\n    return x + y",
    "linear_attention_recurrent": (
        "def run(q, k, v, state, g, beta):\n"
        "    qf, kf, vf, sf = q.float(), k.float(), v.float(), state.float()\n"
        "    decay = torch.exp(g.float().clamp(-20.0, 0.0))[..., None, None]\n"
        "    sf = sf * decay\n"
        "    kv_mem = torch.einsum('...hd,...hde->...he', kf, sf)\n"
        "    delta = (vf - kv_mem) * torch.sigmoid(beta.float())[..., None]\n"
        "    next_s = sf + torch.einsum('...hd,...he->...hde', kf, delta)\n"
        "    out = torch.einsum('...hd,...hde->...he', qf, next_s)\n"
        "    return (out.to(q.dtype), next_s.to(state.dtype))"
    ),
}

_OP_REFERENCES_BY_VARIANT: dict[tuple[str, str], str] = {
    ("linear_attention_recurrent", "gdn"): _OP_REFERENCES["linear_attention_recurrent"],
    ("linear_attention_recurrent", "kda"): (
        "def run(q, k, v, state, g, beta):\n"
        "    qf, kf, vf, sf = q.float(), k.float(), v.float(), state.float()\n"
        "    decay = torch.exp(g.float().clamp(-20.0, 0.0))[..., None]\n"
        "    sf = sf * decay\n"
        "    kv_mem = torch.einsum('...hd,...hde->...he', kf, sf)\n"
        "    delta = (vf - kv_mem) * torch.sigmoid(beta.float())[..., None]\n"
        "    next_s = sf + torch.einsum('...hd,...he->...hde', kf, delta)\n"
        "    out = torch.einsum('...hd,...hde->...he', qf, next_s)\n"
        "    return (out.to(q.dtype), next_s.to(state.dtype))"
    ),
    ("linear_attention_recurrent", "mamba2"): (
        "def run(x, b, c, state, dt, a):\n"
        "    xf, bf, cf, sf = x.float(), b.float(), c.float(), state.float()\n"
        "    dtf = torch.nn.functional.softplus(dt.float()).clamp(max=4.0)\n"
        "    af = -torch.abs(a.float()).clamp(max=5.0)\n"
        "    dA = torch.exp((dtf * af).clamp(-20.0, 0.0))[..., None, None]\n"
        "    dBx = torch.einsum('...h,...hd,...hn->...hdn', dtf, xf, bf)\n"
        "    next_s = sf * dA + dBx\n"
        "    out = torch.einsum('...hdn,...hn->...hd', next_s, cf)\n"
        "    return (out.to(x.dtype), next_s.to(state.dtype))"
    ),
}


def infer_linear_attention_variant(
    name: str, constants: Mapping[str, Any] | None = None
) -> str:
    """Resolve canonical linear_attention_recurrent variant ('gdn', 'kda', or 'mamba2')."""
    if isinstance(constants, Mapping):
        raw_v = constants.get("variant")
        if isinstance(raw_v, str):
            norm_v = raw_v.strip().lower()
            if norm_v in ALLOWED_LINEAR_ATTENTION_VARIANTS:
                return norm_v
    lower = (name or "").strip().lower()
    if "kda" in lower or "kimi_delta" in lower:
        return "kda"
    if (
        "mamba" in lower
        or "selective_state" in lower
        or "selective_scan" in lower
        or "ssd_chunk" in lower
    ):
        return "mamba2"
    return "gdn"


def get_op_reference(op_family: str, constants: Mapping[str, Any] | None = None) -> str:
    """Return built-in trusted reference implementation for op_family (and variant if present)."""
    if isinstance(constants, Mapping):
        raw_v = constants.get("variant")
        if isinstance(raw_v, str):
            ref = _OP_REFERENCES_BY_VARIANT.get((op_family, raw_v.strip().lower()))
            if ref:
                return ref
    return _OP_REFERENCES.get(op_family) or M2_OP_REFERENCES.get(
        op_family, "def run(x): return x"
    )


_VERSION_GIT_DESCRIBE_RE = re.compile(
    r"(?:-\d+)?[-.](?:g|git)[0-9a-fA-F]{6,}(?:[-.].*)?$", re.ASCII
)
_VERSION_DIRTY_RE = re.compile(r"[-.]dirty$", re.ASCII)
_CANONICAL_ENGINE_VERSION_RE = re.compile(
    r"^(\d+)\.(\d+)(?:\.\d+(?:\.\d+)?)?(?:(?:\.?|-)post\d+(?:\.\d+)*)?((?:(?:\.?[ab]|(?:\.?|-)(?:rc|alpha|beta|dev))\d*(?:\.\d+)*)?)$",
    re.ASCII,
)
_HEX16_RE = re.compile(r"^[0-9a-f]{16}$")
_NVIDIA_DOT_COMCAP_RE = re.compile(r"^(\d+)\.(\d+)([a-z]*)$")
_NVIDIA_SM_OR_COMPUTE_RE = re.compile(r"^(?:sm|compute)_(\d+)([a-z]*)$")
_SAFE_ARCH_RE = re.compile(r"^[a-z0-9][a-z0-9._-]*$")
_MAX_HOTSPOT_KERNEL_NAME_LEN = 256
_MAX_TOP_RANKED_DEFINITIONS = 16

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

_SENSITIVE_ARG_KEYS: frozenset[str] = frozenset(
    {
        "prompt",
        "prompts",
        "prompt_text",
        "text",
        "input_text",
        "input_ids",
        "token_ids",
        "tokens",
        "raw_tensor",
        "tensor_data",
        "tensor_values",
        "values",
        "data",
        "activations",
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


def is_excluded_operator(
    name: str,
    *,
    arch: str | None = None,
    manufacturer: str | None = None,
    allow_fp8_block_scaled: bool = False,
) -> bool:
    """Return True if operator name matches regular GEMM, gated-off block-scaled GEMM, or collectives."""
    if not isinstance(name, str):
        return True
    lower = name.strip().lower()
    if not lower:
        return True
    for col in _COLLECTIVE_SUBSTRINGS:
        if col in lower:
            return True
    if lower == OP_MOE_GROUPED_GEMM or lower.startswith(f"{OP_MOE_GROUPED_GEMM}_"):
        return False
    if lower == OP_FP8_BLOCK_SCALED_GEMM or lower.startswith(
        f"{OP_FP8_BLOCK_SCALED_GEMM}_"
    ):
        return not (
            allow_fp8_block_scaled
            and supports_fp8_block_scaled_gemm(arch, manufacturer=manufacturer)
        )
    if (
        lower in _EXACT_EXCLUDED_OPS
        or lower in _HOST_SYNC_EXACT_OPS
        or lower.startswith(_HOST_SYNC_ATEN_OVERLOAD_PREFIXES)
    ):
        return True
    for needle in _EXCLUDED_SUBSTRINGS:
        if needle in lower:
            return True
    for needle in _HOST_SYNC_SUBSTRINGS:
        if needle in lower:
            return True
    return bool(_EXCLUDED_TOKEN_RE.search(lower) or _HOST_SYNC_TOKEN_RE.search(lower))


def is_excluded_capture_target(name: str) -> bool:
    """Return True if a CaptureUnit targetOp or FX node matches excluded collectives, GEMMs, or host-sync ops."""
    if not isinstance(name, str) or not name.strip():
        return True
    return is_excluded_operator(name, allow_fp8_block_scaled=False)


def classify_op_family(
    name: str,
    *,
    arch: str | None = None,
    manufacturer: str | None = None,
    allow_fp8_block_scaled: bool = False,
) -> str | None:
    """Map a profiler operator name to an allowed single-GPU OpFamily, or None if excluded/unknown."""
    if not isinstance(name, str) or not name.strip():
        return None
    if is_excluded_operator(
        name,
        arch=arch,
        manufacturer=manufacturer,
        allow_fp8_block_scaled=allow_fp8_block_scaled,
    ):
        return None
    lower = name.strip().lower()
    if lower in ALLOWED_OP_FAMILIES or lower == OP_MOE_GROUPED_GEMM:
        return lower
    if (
        lower == OP_FP8_BLOCK_SCALED_GEMM
        and allow_fp8_block_scaled
        and supports_fp8_block_scaled_gemm(arch, manufacturer=manufacturer)
    ):
        return OP_FP8_BLOCK_SCALED_GEMM
    if any(pat in lower for pat in ("moe_grouped_gemm", "fused_moe", "fused_experts")):
        return OP_MOE_GROUPED_GEMM
    for family, patterns in _OP_FAMILY_PATTERNS:
        for pat in patterns:
            if pat in lower:
                return family
    return None


def canonical_engine_name(raw: str | None) -> str:
    """Return canonical lowercase engine identifier (vllm or sglang) matching pkg/worker/kernelkey."""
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
    return f"{m.group(1)}.{m.group(2)}{m.group(3)}"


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
        if k == "variant":
            if not isinstance(v, str):
                raise ValueError(
                    f"Constant 'variant' must be a string, got {type(v).__name__}"
                )
            norm_v = v.strip().lower()
            if norm_v not in ALLOWED_LINEAR_ATTENTION_VARIANTS:
                raise ValueError(
                    f"Unsupported constant variant {v!r}: must be one of {sorted(ALLOWED_LINEAR_ATTENTION_VARIANTS)}"
                )
            norm_constants[k] = norm_v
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
    # Match Go encoding/json escaping of U+2028/U+2029 for cross-language hash parity.
    encoded_str = encoded_str.replace("\u2028", "\\u2028").replace("\u2029", "\\u2029")
    return hashlib.sha256(encoded_str.encode("utf-8")).hexdigest()[:16]


def normalize_arch(manufacturer: str | None, arch: str | None) -> str:
    """Normalize accelerator architecture matching pkg/worker/kernelkey/hardware.go:NormalizeArch."""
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
    allow_fp8_block_scaled: bool = False,
    allow_capture_units: bool = False,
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
    is_allowed_m2 = op_family == OP_MOE_GROUPED_GEMM or (
        op_family == OP_FP8_BLOCK_SCALED_GEMM
        and allow_fp8_block_scaled
        and supports_fp8_block_scaled_gemm(architecture, manufacturer=mfr)
    )
    is_allowed_capture = allow_capture_units and op_family in CAPTURE_UNIT_OP_FAMILIES
    if (
        op_family not in ALLOWED_OP_FAMILIES
        and not is_allowed_m2
        and not is_allowed_capture
    ) or is_excluded_operator(
        op_family,
        arch=architecture,
        manufacturer=mfr,
        allow_fp8_block_scaled=allow_fp8_block_scaled,
    ):
        raise ValueError(f"Unsupported or excluded opFamily: {op_family!r}")
    if op_family == "linear_attention_recurrent":
        raw_variant = (constants or {}).get("variant")
        if (
            not isinstance(raw_variant, str)
            or raw_variant.strip().lower() not in ALLOWED_LINEAR_ATTENTION_VARIANTS
        ):
            raise ValueError(
                "opFamily 'linear_attention_recurrent' requires constants['variant'] "
                f"in {sorted(ALLOWED_LINEAR_ATTENTION_VARIANTS)}"
            )
    sig = compute_signature_hash16(const_axes, input_dtypes, output_dtypes, constants)
    return f"{eng}/{ver}/{mfr}/{architecture}/{op_family}/{sig}"


def parse_local_kernel_key(
    key: str,
    *,
    allow_fp8_block_scaled: bool = False,
    allow_capture_units: bool = False,
) -> dict[str, str]:
    """Parse and validate a canonical LocalKernelKey string."""
    if not isinstance(key, str) or not key.strip():
        raise ValueError("LocalKernelKey must be a non-empty string")
    parts = key.strip().split("/")
    if len(parts) != 6 or any(not p for p in parts):
        raise ValueError(f"Invalid LocalKernelKey format: {key!r}")
    engine, engine_version, manufacturer, arch, op_family, sig = parts
    normalize_engine_version(engine_version)
    is_allowed_m2 = op_family == OP_MOE_GROUPED_GEMM or (
        op_family == OP_FP8_BLOCK_SCALED_GEMM
        and allow_fp8_block_scaled
        and supports_fp8_block_scaled_gemm(arch, manufacturer=manufacturer)
    )
    is_allowed_capture = allow_capture_units and op_family in CAPTURE_UNIT_OP_FAMILIES
    if (
        op_family not in ALLOWED_OP_FAMILIES
        and not is_allowed_m2
        and not is_allowed_capture
    ) or is_excluded_operator(
        op_family,
        arch=arch,
        manufacturer=manufacturer,
        allow_fp8_block_scaled=allow_fp8_block_scaled,
    ):
        raise ValueError(
            f"Excluded or invalid opFamily in LocalKernelKey: {op_family!r}"
        )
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
    parsed = parse_local_kernel_key(
        str(raw_key or ""),
        allow_fp8_block_scaled=True,
        allow_capture_units=True,
    )
    if parsed["op_family"] != kind:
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


def _extract_shapes_and_axes(
    op_family: str,
    input_dims: list[list[int]],
    constants: dict[str, Any] | None = None,
) -> tuple[dict[str, int], dict[str, int], dict[str, list[str]], dict[str, list[str]]]:
    """Separate static const axes (per-GPU shard dims) from dynamic var axes (batch/tokens/seq)."""
    primary_shape: list[int] = []
    for shp in input_dims:
        if (
            isinstance(shp, list)
            and shp
            and all(isinstance(d, int) and d > 0 for d in shp)
        ):
            primary_shape = shp
            break

    if not primary_shape:
        primary_shape = [1, 1]

    if op_family in (
        "rmsnorm",
        "fused_add_rmsnorm",
        "layernorm",
        "activation_quant",
        "custom_elementwise_fusion",
    ):
        hidden_size = primary_shape[-1]
        num_tokens = 1
        for dim in primary_shape[:-1]:
            num_tokens *= dim
        const_axes = {"hidden_size": hidden_size}
        var_axes = {"num_tokens": num_tokens}
        in_specs: dict[str, list[str]] = {"x": ["num_tokens", "hidden_size"]}
        if op_family == "fused_add_rmsnorm":
            in_specs["residual"] = ["num_tokens", "hidden_size"]
            in_specs["weight"] = ["hidden_size"]
            return (
                const_axes,
                var_axes,
                in_specs,
                {
                    "out": ["num_tokens", "hidden_size"],
                    "residual_out": ["num_tokens", "hidden_size"],
                },
            )
        if op_family == "activation_quant":
            half_hidden_size = max(1, hidden_size // 2)
            const_axes["half_hidden_size"] = half_hidden_size
            return (
                const_axes,
                var_axes,
                in_specs,
                {"out": ["num_tokens", "half_hidden_size"]},
            )
        if op_family in ("rmsnorm", "layernorm"):
            in_specs["weight"] = ["hidden_size"]
        if op_family == "layernorm":
            in_specs["bias"] = ["hidden_size"]
        if op_family == "custom_elementwise_fusion":
            in_specs["y"] = ["num_tokens", "hidden_size"]
        return const_axes, var_axes, in_specs, {"out": ["num_tokens", "hidden_size"]}

    if op_family == "linear_attention_recurrent":
        variant = infer_linear_attention_variant("", constants)
        state_shape = next(
            (
                shp
                for shp in input_dims
                if isinstance(shp, list)
                and len(shp) == 4
                and all(isinstance(d, int) and d > 0 for d in shp)
            ),
            None,
        )
        if state_shape is not None:
            num_tokens = state_shape[0]
            num_heads_local = state_shape[1]
            head_dim = state_shape[2]
            state_dim = state_shape[3]
        elif len(primary_shape) >= 3:
            num_tokens = 1
            for dim in primary_shape[:-2]:
                num_tokens *= dim
            num_heads_local = primary_shape[-2]
            head_dim = primary_shape[-1]
            state_dim = head_dim
            if len(input_dims) >= 3 and len(input_dims[2]) >= 3:
                state_dim = input_dims[2][-1]
            elif len(input_dims) >= 2 and len(input_dims[1]) >= 3:
                state_dim = input_dims[1][-1]
        else:
            num_tokens = primary_shape[0] if len(primary_shape) > 1 else 1
            num_heads_local = 1
            head_dim = primary_shape[-1]
            state_dim = head_dim

        const_axes = {
            "num_heads_local": num_heads_local,
            "head_dim": head_dim,
            "state_dim": state_dim,
        }
        var_axes = {"num_tokens": num_tokens}
        if variant == "mamba2":
            return (
                const_axes,
                var_axes,
                {
                    "x": ["num_tokens", "num_heads_local", "head_dim"],
                    "b": ["num_tokens", "num_heads_local", "state_dim"],
                    "c": ["num_tokens", "num_heads_local", "state_dim"],
                    "state": [
                        "num_tokens",
                        "num_heads_local",
                        "head_dim",
                        "state_dim",
                    ],
                    "dt": ["num_tokens", "num_heads_local"],
                    "a": ["num_heads_local"],
                },
                {
                    "out": ["num_tokens", "num_heads_local", "head_dim"],
                    "next_state": [
                        "num_tokens",
                        "num_heads_local",
                        "head_dim",
                        "state_dim",
                    ],
                },
            )
        g_shape = (
            ["num_tokens", "num_heads_local", "head_dim"]
            if variant == "kda"
            else ["num_tokens", "num_heads_local"]
        )
        return (
            const_axes,
            var_axes,
            {
                "q": ["num_tokens", "num_heads_local", "head_dim"],
                "k": ["num_tokens", "num_heads_local", "head_dim"],
                "v": ["num_tokens", "num_heads_local", "state_dim"],
                "state": [
                    "num_tokens",
                    "num_heads_local",
                    "head_dim",
                    "state_dim",
                ],
                "g": g_shape,
                "beta": ["num_tokens", "num_heads_local"],
            },
            {
                "out": ["num_tokens", "num_heads_local", "state_dim"],
                "next_state": [
                    "num_tokens",
                    "num_heads_local",
                    "head_dim",
                    "state_dim",
                ],
            },
        )

    if op_family in (
        "rope_kv_append",
        "paged_attention",
        "ragged_prefill_attention",
        "mla_local",
    ):
        if len(primary_shape) >= 3:
            head_dim = primary_shape[-1]
            num_heads_local = primary_shape[-2]
            num_tokens = 1
            for dim in primary_shape[:-2]:
                num_tokens *= dim
            const_axes = {
                "num_heads_local": num_heads_local,
                "head_dim": head_dim,
            }
            var_axes = {"num_tokens": num_tokens}
            shape_ref = ["num_tokens", "num_heads_local", "head_dim"]
        else:
            head_dim = primary_shape[-1]
            num_tokens = primary_shape[0] if len(primary_shape) > 1 else 1
            const_axes = {"head_dim": head_dim}
            var_axes = {"num_tokens": num_tokens}
            shape_ref = ["num_tokens", "head_dim"]

        if op_family == "rope_kv_append":
            cos_sin_shape = ["num_tokens", "head_dim"]
            k_shape_ref = shape_ref
            if len(primary_shape) >= 3:
                for cand_shape in input_dims[1:]:
                    if (
                        isinstance(cand_shape, list)
                        and len(cand_shape) >= 3
                        and all(isinstance(d, int) and d > 0 for d in cand_shape)
                        and cand_shape[-1] == head_dim
                    ):
                        cand_tokens = 1
                        for dim in cand_shape[:-2]:
                            cand_tokens *= dim
                        if (
                            cand_tokens == num_tokens
                            and cand_shape[-2] != const_axes["num_heads_local"]
                        ):
                            const_axes["num_kv_heads_local"] = cand_shape[-2]
                            k_shape_ref = [
                                "num_tokens",
                                "num_kv_heads_local",
                                "head_dim",
                            ]
                            break
            return (
                const_axes,
                var_axes,
                {
                    "q": shape_ref,
                    "k": k_shape_ref,
                    "cos": cos_sin_shape,
                    "sin": cos_sin_shape,
                },
                {"q_out": shape_ref, "k_out": k_shape_ref},
            )
        if op_family == "paged_attention":
            return (
                const_axes,
                var_axes,
                {"q": shape_ref, "k_cache": shape_ref, "v_cache": shape_ref},
                {"out": shape_ref},
            )
        if op_family == "ragged_prefill_attention":
            return (
                const_axes,
                var_axes,
                {"q": shape_ref, "k": shape_ref, "v": shape_ref},
                {"out": shape_ref},
            )
        return (
            const_axes,
            var_axes,
            {
                "q_nope": shape_ref,
                "q_pe": shape_ref,
                "kv_c": shape_ref,
                "k_pe": shape_ref,
            },
            {"out": shape_ref},
        )

    if op_family == OP_MOE_GROUPED_GEMM:
        hidden_size = primary_shape[-1]
        num_tokens = 1
        for dim in primary_shape[:-1]:
            num_tokens *= dim
        num_experts_local = 0
        out_features = 0
        for cand_shape in input_dims[1:]:
            if (
                isinstance(cand_shape, list)
                and len(cand_shape) == 3
                and all(isinstance(d, int) and d > 0 for d in cand_shape)
                and cand_shape[2] == hidden_size
            ):
                num_experts_local = cand_shape[0]
                out_features = cand_shape[1]
                break
        if num_experts_local <= 0 and isinstance(constants, dict):
            num_experts_local = _positive_int(constants.get("num_experts_local"))
        if num_experts_local <= 0:
            num_experts_local = 8
        if out_features <= 0 and isinstance(constants, dict):
            out_features = _positive_int(constants.get("out_features"))
        if out_features <= 0:
            out_features = hidden_size
        return (
            {
                "num_experts_local": num_experts_local,
                "num_experts_plus_one": num_experts_local + 1,
                "out_features": out_features,
                "hidden_size": hidden_size,
            },
            {"num_tokens": num_tokens},
            {
                "x": ["num_tokens", "hidden_size"],
                "weights": ["num_experts_local", "out_features", "hidden_size"],
                "group_offsets": ["num_experts_plus_one"],
            },
            {"out": ["num_tokens", "out_features"]},
        )

    if op_family in ("moe_router_topk", "moe_permute_unpermute"):
        last_dim = primary_shape[-1]
        num_tokens = 1
        for dim in primary_shape[:-1]:
            num_tokens *= dim
        if op_family == "moe_router_topk":
            raw_k = constants.get("top_k") if isinstance(constants, dict) else None
            eff_k = (
                int(raw_k)
                if isinstance(raw_k, int) and not isinstance(raw_k, bool) and raw_k > 0
                else 8
            )
            top_k = max(1, min(eff_k, last_dim))
            return (
                {"num_experts_local": last_dim, "top_k": top_k},
                {"num_tokens": num_tokens},
                {"logits": ["num_tokens", "num_experts_local"]},
                {
                    "values": ["num_tokens", "top_k"],
                    "indices": ["num_tokens", "top_k"],
                },
            )
        return (
            {"hidden_size": last_dim},
            {"num_tokens": num_tokens},
            {"x": ["num_tokens", "hidden_size"]},
            {"out": ["num_tokens", "hidden_size"]},
        )

    if op_family in ("sampling_logits", "speculative_verify"):
        vocab_or_dim = primary_shape[-1]
        batch_size = 1
        for dim in primary_shape[:-1]:
            batch_size *= dim
        if op_family == "speculative_verify":
            return (
                {"vocab_size_local": vocab_or_dim},
                {"batch_size": batch_size},
                {
                    "draft_logits": ["batch_size", "vocab_size_local"],
                    "target_logits": ["batch_size", "vocab_size_local"],
                },
                {"out": ["batch_size", "vocab_size_local"]},
            )
        raw_k = constants.get("top_k") if isinstance(constants, dict) else None
        eff_k = (
            int(raw_k)
            if isinstance(raw_k, int) and not isinstance(raw_k, bool) and raw_k > 0
            else 50
        )
        top_k = max(1, min(eff_k, vocab_or_dim))
        return (
            {"vocab_size_local": vocab_or_dim, "top_k": top_k},
            {"batch_size": batch_size},
            {"logits": ["batch_size", "vocab_size_local"]},
            {
                "probs": ["batch_size", "top_k"],
                "indices": ["batch_size", "top_k"],
            },
        )

    hidden_size = primary_shape[-1]
    num_tokens = 1
    for dim in primary_shape[:-1]:
        num_tokens *= dim
    return (
        {"hidden_size": hidden_size},
        {"num_tokens": num_tokens},
        {"x": ["num_tokens", "hidden_size"]},
        {"out": ["num_tokens", "hidden_size"]},
    )


def _sanitize_input_dims(raw_dims: Any) -> list[list[int]]:
    if not isinstance(raw_dims, list):
        return []
    out: list[list[int]] = []
    for item in raw_dims:
        if isinstance(item, list):
            clean = [
                int(d)
                for d in item
                if isinstance(d, int) and not isinstance(d, bool) and d > 0
            ]
            if clean:
                out.append(clean)
        elif isinstance(item, int) and not isinstance(item, bool) and item > 0:
            out.append([int(item)])
    return out


def _sanitize_constants(raw_constants: Any) -> dict[str, Any]:
    if not isinstance(raw_constants, dict):
        return {}
    allowed_keys = {
        "eps",
        "top_k",
        "page_size",
        "block_size",
        "is_causal",
        "scale",
        "variant",
    }
    out: dict[str, Any] = {}
    for k, v in raw_constants.items():
        ks = str(k)
        if ks.lower() in _SENSITIVE_ARG_KEYS or ks not in allowed_keys:
            continue
        if ks == "variant":
            if isinstance(v, str):
                norm_v = v.strip().lower()
                if norm_v in ALLOWED_LINEAR_ATTENTION_VARIANTS:
                    out[ks] = norm_v
            continue
        if isinstance(v, (int, float, bool)):
            if isinstance(v, float) and not math.isfinite(v):
                continue
            out[ks] = v
    return out


def _is_gpu_execution_category(cat: str) -> bool:
    """Return True for GPU kernel/graph execution categories or legacy events omitting cat."""
    if not cat or cat in _GPU_EXEC_CATEGORIES:
        return True
    if cat in _NON_GPU_CATEGORIES or cat in _GPU_MEM_CATEGORIES:
        return False
    # Stay permissive for unrecognized GPU/kernel execution categories while rejecting host categories.
    if any(tok in cat for tok in ("runtime", "driver", "annotation", "cpu", "python")):
        return False
    return any(tok in cat for tok in ("kernel", "gpu", "hip", "cuda"))


def _parse_optional_float(val: Any) -> float | None:
    if val is None or isinstance(val, bool):
        return None
    try:
        parsed = float(val)
    except (TypeError, ValueError):
        return None
    return parsed if math.isfinite(parsed) else None


def _build_trace_correlation_and_warmup_context(
    events: list[dict[str, Any]],
) -> tuple[
    dict[Any, tuple[list[list[int]], list[str], bool]],
    dict[Any, tuple[list[list[int]], list[str], bool]],
    list[tuple[float, float]],
    set[Any],
]:
    """Build cpu_op -> runtime -> kernel shape correlation maps and capture-warmup intervals."""
    ext_id_to_shape: dict[Any, tuple[float, list[list[int]], list[str], bool]] = {}
    corr_to_shape: dict[Any, tuple[list[list[int]], list[str], bool]] = {}
    cpu_ops_by_thread: dict[
        tuple[Any, Any], list[tuple[float, float, list[list[int]], list[str], bool]]
    ] = {}
    runtime_events: list[dict[str, Any]] = []
    capture_intervals: list[tuple[float, float]] = []
    open_captures: dict[tuple[Any, Any], float] = {}
    warmup_correlations: set[Any] = set()

    for raw in events:
        if not isinstance(raw, dict):
            continue
        raw_ph = raw.get("ph")
        if raw_ph is not None and str(raw_ph).strip() not in ("", "X"):
            continue
        name = raw.get("name")
        if not isinstance(name, str) or not name.strip():
            continue
        lname = name.strip().lower()
        cat = str(raw.get("cat") or "").strip().lower()
        args = raw.get("args") if isinstance(raw.get("args"), dict) else {}
        ts = _parse_optional_float(raw.get("ts"))
        dur = _parse_optional_float(raw.get("dur")) or 0.0
        if dur < 0.0:
            dur = 0.0
        pid = raw.get("pid")
        tid = raw.get("tid")
        stream_key = (pid, args.get("stream", tid))

        if "streambegincapture" in lname or "graphbegincapture" in lname:
            if ts is not None:
                open_captures[stream_key] = ts
            continue
        if "streamendcapture" in lname or "graphendcapture" in lname:
            if ts is not None:
                begin_ts = open_captures.pop(stream_key, None)
                if begin_ts is None:
                    # Fall back to most recently opened capture on the same process.
                    for open_k in list(open_captures):
                        if open_k[0] == pid:
                            begin_ts = open_captures.pop(open_k)
                            break
                if begin_ts is not None:
                    capture_intervals.append(
                        (min(begin_ts, ts), max(begin_ts, ts + dur))
                    )
            continue
        if (
            "cudagraphcapture" in lname or "hipgraphcapture" in lname
        ) and ts is not None:
            capture_intervals.append((ts, ts + dur))

        if cat == "cpu_op":
            raw_dims = (
                raw.get("input_dims")
                or raw.get("shapes")
                or args.get("Input Dims")
                or args.get("input_dims")
                or []
            )
            dims = _sanitize_input_dims(raw_dims)
            if not dims:
                continue
            raw_dtypes = (
                raw.get("input_dtypes")
                or args.get("Input type")
                or args.get("input_dtypes")
                or []
            )
            if isinstance(raw_dtypes, str):
                raw_dtypes = [raw_dtypes]
            dtypes = _normalize_dtypes(
                raw_dtypes if isinstance(raw_dtypes, list) else []
            )
            has_explicit_dtypes = bool(dtypes)
            ext_id = args.get("External id")
            if ext_id is not None:
                prev = ext_id_to_shape.get(ext_id)
                if prev is None or dur <= prev[0]:
                    ext_id_to_shape[ext_id] = (dur, dims, dtypes, has_explicit_dtypes)
            corr = args.get("correlation")
            if corr is not None and corr not in corr_to_shape:
                corr_to_shape[corr] = (dims, dtypes, has_explicit_dtypes)
            if ts is not None:
                cpu_ops_by_thread.setdefault((pid, tid), []).append(
                    (ts, ts + dur, dims, dtypes, has_explicit_dtypes)
                )
        elif cat in _RUNTIME_LAUNCH_CATEGORIES:
            runtime_events.append(raw)

    for rt in runtime_events:
        args = rt.get("args") if isinstance(rt.get("args"), dict) else {}
        corr = args.get("correlation")
        if corr is None:
            continue
        ts = _parse_optional_float(rt.get("ts"))
        is_explicit_warmup = bool(rt.get("is_warmup") or args.get("is_warmup"))
        if is_explicit_warmup or (
            ts is not None and any(lo <= ts <= hi for lo, hi in capture_intervals)
        ):
            warmup_correlations.add(corr)
        if corr in corr_to_shape:
            continue
        ext_id = args.get("External id")
        if ext_id is not None and ext_id in ext_id_to_shape:
            _, dims, dtypes, has_dt = ext_id_to_shape[ext_id]
            corr_to_shape[corr] = (dims, dtypes, has_dt)
            continue
        if ts is not None:
            thread_ops = cpu_ops_by_thread.get((rt.get("pid"), rt.get("tid")))
            if thread_ops:
                best: tuple[float, list[list[int]], list[str], bool] | None = None
                for op_start, op_end, dims, dtypes, has_dt in thread_ops:
                    if op_start <= ts <= op_end:
                        span = op_end - op_start
                        if best is None or span < best[0]:
                            best = (span, dims, dtypes, has_dt)
                if best is not None:
                    corr_to_shape[corr] = (best[1], best[2], best[3])

    clean_ext_map = {
        ext_id: (dims, dtypes, has_dt)
        for ext_id, (_, dims, dtypes, has_dt) in ext_id_to_shape.items()
    }
    return corr_to_shape, clean_ext_map, capture_intervals, warmup_correlations


def _normalize_trace_event(raw: dict[str, Any]) -> dict[str, Any] | None:
    """Extract only privacy-safe GPU operator metadata (never prompt text, token IDs, or tensor values)."""
    if not isinstance(raw, dict):
        return None
    raw_ph = raw.get("ph")
    if raw_ph is not None and str(raw_ph).strip() not in ("", "X"):
        return None
    name = raw.get("name")
    if not isinstance(name, str) or not name.strip():
        return None

    cat = str(raw.get("cat") or "").strip().lower()
    is_gpu_mem = cat in _GPU_MEM_CATEGORIES
    if not is_gpu_mem and not _is_gpu_execution_category(cat):
        return None

    args = raw.get("args") if isinstance(raw.get("args"), dict) else {}

    # Duration in microseconds.
    raw_dur = (
        raw.get("dur")
        if raw.get("dur") is not None
        else raw.get(
            "duration_us",
            raw.get("self_device_time_total", raw.get("cuda_time_us", 0.0)),
        )
    )
    try:
        dur_us = float(raw_dur or 0.0)
    except (TypeError, ValueError):
        dur_us = 0.0
    if dur_us < 0:
        dur_us = 0.0

    raw_dims = (
        raw.get("input_dims")
        or raw.get("shapes")
        or args.get("Input Dims")
        or args.get("input_dims")
        or []
    )
    input_dims = _sanitize_input_dims(raw_dims)

    raw_dtypes = (
        raw.get("input_dtypes")
        or args.get("Input type")
        or args.get("input_dtypes")
        or []
    )
    if isinstance(raw_dtypes, str):
        raw_dtypes = [raw_dtypes]
    input_dtypes = _normalize_dtypes(raw_dtypes if isinstance(raw_dtypes, list) else [])

    raw_out_dtypes = raw.get("output_dtypes") or args.get("output_dtypes") or []
    if isinstance(raw_out_dtypes, str):
        raw_out_dtypes = [raw_out_dtypes]
    output_dtypes = _normalize_dtypes(
        raw_out_dtypes if isinstance(raw_out_dtypes, list) else []
    )
    has_explicit_dtypes = bool(input_dtypes)
    if not output_dtypes and input_dtypes:
        output_dtypes = [input_dtypes[0]]
    if not input_dtypes:
        input_dtypes = ["bfloat16"]
    if not output_dtypes:
        output_dtypes = list(input_dtypes[:1])

    count = raw.get("count", 1)
    try:
        call_count = max(1, int(count))
    except (TypeError, ValueError):
        call_count = 1

    is_cuda_graph = bool(
        raw.get("is_cuda_graph", False)
        or "cuda_graph" in cat
        or "cudagraph" in name.lower()
        or "cuda_graph" in name.lower()
        or "graphlaunch" in name.lower()
    )
    constants = _sanitize_constants(raw.get("constants") or args.get("constants"))
    ts = _parse_optional_float(raw.get("ts"))
    is_warmup = bool(raw.get("is_warmup") or args.get("is_warmup"))

    return {
        "name": name.strip(),
        "cat": cat,
        "dur_us": dur_us,
        "ts": ts,
        "correlation": args.get("correlation"),
        "external_id": args.get("External id"),
        "is_warmup": is_warmup,
        "is_gpu_mem": is_gpu_mem,
        "input_dims": input_dims,
        "input_dtypes": input_dtypes,
        "output_dtypes": output_dtypes,
        "has_explicit_dtypes": has_explicit_dtypes,
        "call_count": call_count,
        "is_cuda_graph": is_cuda_graph,
        "constants": constants,
    }


def _enforce_payload_budget(
    payload: dict[str, Any], max_bytes: int = PROBE_MAX_PAYLOAD_BYTES
) -> dict[str, Any]:
    """Ensure serialized distilled payload never exceeds max_bytes."""
    raw_diag = payload.get("diagnostics")
    if isinstance(raw_diag, dict) and isinstance(
        raw_diag.get("cuda_graph_hotspots"), list
    ):
        capped_hotspots: list[dict[str, Any]] = []
        changed_hs = False
        for item in raw_diag["cuda_graph_hotspots"]:
            if not isinstance(item, dict):
                continue
            kname = str(item.get("kernel_name") or "")
            if len(kname) > _MAX_HOTSPOT_KERNEL_NAME_LEN:
                item = dict(item)
                item["kernel_name"] = kname[:_MAX_HOTSPOT_KERNEL_NAME_LEN]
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

    # 1. Drop tail definitions and bottlenecks beyond rank 16 with their workloads.
    while len(definitions) > _MAX_TOP_RANKED_DEFINITIONS and _size() > max_bytes:
        _drop_tail_definition()

    # 2. Trim excess workloads (lowest duration first) while keeping >= 1 workload per retained definition.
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

    # 3. Drop lowest-ranked definitions and bottlenecks down to 1 with their workloads.
    while len(definitions) > 1 and _size() > max_bytes:
        _drop_tail_definition()

    # 3b. Drop optional auxiliary window_metrics / capabilities before losing hotspots or last workload.
    if _size() > max_bytes and isinstance(payload.get("window_metrics"), dict):
        wm = dict(payload["window_metrics"])
        wm["stage_bucket_rows"] = []
        wm["stock_spans"] = []
        payload["window_metrics"] = wm
    if _size() > max_bytes:
        payload.pop("capabilities", None)
    if _size() > max_bytes:
        payload.pop("window_metrics", None)

    # 4. Trim cuda_graph_hotspots down to [].
    hotspots = list(diagnostics.get("cuda_graph_hotspots") or [])
    while hotspots and _size() > max_bytes:
        hotspots.pop()
        diagnostics["cuda_graph_hotspots"] = hotspots

    # 5. Last resort: trim remaining workloads and tail capture_units.
    while workloads and _size() > max_bytes:
        workloads.pop()
        payload["workloads"] = workloads
    capture_units = list(payload.get("capture_units") or [])
    while len(capture_units) > 1 and _size() > max_bytes:
        capture_units.pop()
        payload["capture_units"] = capture_units

    return payload


def _positive_int(val: Any) -> int:
    if isinstance(val, bool):
        return 0
    try:
        n = int(val)
    except (TypeError, ValueError):
        return 0
    return max(0, n)


def _synthesize_input_dims_from_model_dims(
    op_family: str,
    model_dims: dict[str, Any] | None,
) -> tuple[list[list[int]], list[str]]:
    """Derive static per-GPU tensor dims for CUDA-graph GPU kernels using engine model_config."""
    if not isinstance(model_dims, dict) or not model_dims:
        return [], []
    num_tokens = max(1, _positive_int(model_dims.get("num_tokens")))
    raw_dtype = model_dims.get("dtype")
    dtypes = _normalize_dtypes([raw_dtype]) if raw_dtype else []

    hidden_size = _positive_int(model_dims.get("hidden_size"))
    intermediate_local = _positive_int(model_dims.get("intermediate_size_local"))
    moe_intermediate_local = _positive_int(
        model_dims.get("moe_intermediate_size_local")
    )
    head_dim = _positive_int(model_dims.get("head_dim"))
    num_heads_local = _positive_int(model_dims.get("num_heads_local"))
    num_kv_heads_local = _positive_int(model_dims.get("num_kv_heads_local"))
    num_experts_local = _positive_int(model_dims.get("num_experts_local"))
    vocab_size_local = _positive_int(model_dims.get("vocab_size_local"))

    if op_family in (
        "rmsnorm",
        "fused_add_rmsnorm",
        "layernorm",
        "moe_permute_unpermute",
        "custom_elementwise_fusion",
    ):
        if hidden_size > 0:
            return [[num_tokens, hidden_size]], dtypes
        return [], []
    if op_family == "linear_attention_recurrent":
        lin_heads = (
            _positive_int(model_dims.get("linear_num_value_heads")) or num_heads_local
        )
        lin_k_dim = _positive_int(model_dims.get("linear_key_head_dim")) or head_dim
        lin_v_dim = (
            _positive_int(model_dims.get("linear_value_head_dim"))
            or _positive_int(model_dims.get("ssm_state_size"))
            or lin_k_dim
        )
        if lin_heads > 0 and lin_k_dim > 0 and lin_v_dim > 0:
            return [[num_tokens, lin_heads, lin_k_dim, lin_v_dim]], dtypes
        return [], []
    if op_family == "activation_quant":
        act_width = intermediate_local * 2 if intermediate_local > 0 else hidden_size
        if act_width > 0:
            return [[num_tokens, act_width]], dtypes
        return [], []
    if op_family in (
        "rope_kv_append",
        "paged_attention",
        "ragged_prefill_attention",
        "mla_local",
    ):
        if head_dim > 0:
            if num_heads_local > 0:
                if (
                    op_family == "rope_kv_append"
                    and num_kv_heads_local > 0
                    and num_kv_heads_local != num_heads_local
                ):
                    return [
                        [num_tokens, num_heads_local, head_dim],
                        [num_tokens, num_kv_heads_local, head_dim],
                    ], dtypes
                return [[num_tokens, num_heads_local, head_dim]], dtypes
            return [[num_tokens, head_dim]], dtypes
        return [], []
    if op_family == OP_MOE_GROUPED_GEMM:
        if hidden_size > 0 and num_experts_local > 0:
            out_features = moe_intermediate_local or intermediate_local or hidden_size
            return [
                [num_tokens, hidden_size],
                [num_experts_local, out_features, hidden_size],
            ], dtypes
        return [], []
    if op_family == "moe_router_topk":
        if num_experts_local > 0:
            return [[num_tokens, num_experts_local]], dtypes
        return [], []
    if op_family in ("sampling_logits", "speculative_verify"):
        if vocab_size_local > 0:
            return [[num_tokens, vocab_size_local]], dtypes
        return [], []
    return [], []


def distill_trace_events(
    events: list[dict[str, Any]],
    *,
    engine: str,
    engine_version: str = "0.0.0",
    manufacturer: str = "nvidia",
    architecture: str = "unknown",
    steps_captured: int = 0,
    raw_bytes_staged: int = 0,
    wall_clock_seconds: float = 0.0,
    max_payload_bytes: int = PROBE_MAX_PAYLOAD_BYTES,
    model_dims: dict[str, Any] | None = None,
    allow_fp8_block_scaled: bool | None = None,
    runtime_hooked_families: Collection[str] | None = None,
) -> dict[str, Any]:
    """Distill profiler events into privacy-safe FlashInfer Trace Definition + Workload JSON."""
    filtered_excluded_count = 0
    unclassified_count = 0
    warmup_shapes_excluded = 0
    cuda_graph_hotspots: dict[str, dict[str, Any]] = {}
    grouped_defs: dict[str, dict[str, Any]] = {}
    grouped_workloads: dict[
        tuple[str, tuple[tuple[str, int], ...]], dict[str, Any]
    ] = {}
    total_gpu_us = 0.0
    excluded_gpu_us = 0.0
    unclassified_gpu_us = 0.0
    used_synthetic_shapes = False

    (
        corr_to_shape,
        ext_id_to_shape,
        capture_intervals,
        warmup_correlations,
    ) = _build_trace_correlation_and_warmup_context(events)

    norm_mfr = (manufacturer or "unknown").strip().lower() or "unknown"
    norm_arch = normalize_arch(norm_mfr, architecture) or "unknown"
    eff_allow_fp8 = (
        supports_fp8_block_scaled_gemm(norm_arch, manufacturer=norm_mfr)
        if allow_fp8_block_scaled is None
        else bool(allow_fp8_block_scaled)
    )
    if runtime_hooked_families is not None:
        eff_runtime_hooked: frozenset[str] | None = frozenset(
            str(item).strip().lower()
            for item in runtime_hooked_families
            if str(item).strip()
        )
    else:
        from gpustack_engine_sentinel.kernel_loader import (
            discover_runtime_hookable_op_families,
        )

        eff_runtime_hooked = discover_runtime_hookable_op_families(engine)

    for raw in events:
        ev = _normalize_trace_event(raw)
        if ev is None:
            continue

        ev_ts = ev["ts"]
        ev_corr = ev["correlation"]
        is_capture_warmup = bool(
            ev["is_warmup"]
            or (
                ev_ts is not None
                and any(lo <= ev_ts <= hi for lo, hi in capture_intervals)
            )
            or (ev_corr is not None and ev_corr in warmup_correlations)
        )
        if is_capture_warmup:
            warmup_shapes_excluded += 1
            continue

        total_gpu_us += ev["dur_us"]
        name = ev["name"]

        if ev["is_gpu_mem"] or is_excluded_operator(
            name,
            arch=norm_arch,
            manufacturer=norm_mfr,
            allow_fp8_block_scaled=eff_allow_fp8,
        ):
            filtered_excluded_count += 1
            excluded_gpu_us += ev["dur_us"]
            continue

        capped_name = name[:_MAX_HOTSPOT_KERNEL_NAME_LEN]
        recorded_hotspot = False
        if ev["is_cuda_graph"]:
            hs = cuda_graph_hotspots.setdefault(
                capped_name,
                {
                    "kernel_name": capped_name,
                    "total_duration_us": 0.0,
                    "call_count": 0,
                },
            )
            hs["total_duration_us"] += ev["dur_us"]
            hs["call_count"] += ev["call_count"]
            recorded_hotspot = True

        op_family = classify_op_family(
            name,
            arch=norm_arch,
            manufacturer=norm_mfr,
            allow_fp8_block_scaled=eff_allow_fp8,
        )
        if op_family is None:
            unclassified_count += 1
            unclassified_gpu_us += ev["dur_us"]
            continue

        eff_input_dims = ev["input_dims"]
        eff_input_dtypes = ev["input_dtypes"]
        eff_raw_out_dtypes = ev["output_dtypes"]
        has_explicit_dtypes = bool(ev.get("has_explicit_dtypes"))

        if not eff_input_dims:
            corr_hit = (
                corr_to_shape.get(ev_corr) if ev_corr is not None else None
            ) or (
                ext_id_to_shape.get(ev["external_id"])
                if ev["external_id"] is not None
                else None
            )
            if corr_hit is not None:
                c_dims, c_dtypes, c_has_dt = corr_hit
                eff_input_dims = c_dims
                if c_dtypes and not has_explicit_dtypes:
                    eff_input_dtypes = c_dtypes
                    eff_raw_out_dtypes = list(c_dtypes[:1])
                    has_explicit_dtypes = c_has_dt

        if not eff_input_dims:
            # CUDA-graph kernel launch without aten input shapes: record hotspot once, and
            # synthesize static per-GPU dims from engine model_config when available.
            if not recorded_hotspot:
                hs = cuda_graph_hotspots.setdefault(
                    capped_name,
                    {
                        "kernel_name": capped_name,
                        "total_duration_us": 0.0,
                        "call_count": 0,
                    },
                )
                hs["total_duration_us"] += ev["dur_us"]
                hs["call_count"] += ev["call_count"]
                recorded_hotspot = True
            synth_dims, synth_dtypes = _synthesize_input_dims_from_model_dims(
                op_family, model_dims
            )
            if not synth_dims:
                continue
            used_synthetic_shapes = True
            eff_input_dims = synth_dims
            if synth_dtypes and not has_explicit_dtypes:
                eff_input_dtypes = synth_dtypes
                eff_raw_out_dtypes = list(synth_dtypes[:1])

        eff_constants = dict(ev["constants"])
        if op_family == "linear_attention_recurrent":
            eff_constants["variant"] = infer_linear_attention_variant(
                name, eff_constants
            )
        if (
            op_family == "moe_router_topk"
            and "top_k" not in eff_constants
            and isinstance(model_dims, dict)
        ):
            model_topk = _positive_int(model_dims.get("num_experts_per_tok"))
            if model_topk > 0:
                eff_constants["top_k"] = model_topk

        const_axes, var_axes, in_shape_map, out_shape_map = _extract_shapes_and_axes(
            op_family, eff_input_dims, eff_constants
        )
        eff_in_dtypes_list: list[str] = []
        for idx, in_name in enumerate(in_shape_map):
            if op_family == OP_MOE_GROUPED_GEMM and in_name in (
                "group_offsets",
                "expert_ids",
            ):
                eff_in_dtypes_list.append("int32")
            elif idx < len(eff_input_dtypes):
                eff_in_dtypes_list.append(eff_input_dtypes[idx])
            elif op_family == "linear_attention_recurrent" and in_name in (
                "state",
                "g",
                "beta",
                "dt",
                "a",
            ):
                eff_in_dtypes_list.append("float32")
            else:
                eff_in_dtypes_list.append(eff_input_dtypes[0])

        eff_output_dtypes: list[str] = []
        for idx, out_name in enumerate(out_shape_map):
            if out_name == "indices":
                eff_output_dtypes.append("int64")
            elif out_name == "next_state":
                eff_output_dtypes.append(
                    eff_raw_out_dtypes[idx]
                    if idx < len(eff_raw_out_dtypes)
                    else "float32"
                )
            elif idx < len(eff_raw_out_dtypes):
                eff_output_dtypes.append(eff_raw_out_dtypes[idx])
            else:
                eff_output_dtypes.append(eff_raw_out_dtypes[0])

        local_key = format_local_kernel_key(
            engine=engine,
            engine_version=engine_version,
            manufacturer=norm_mfr,
            arch=norm_arch,
            op_family=op_family,
            const_axes=const_axes,
            input_dtypes=eff_in_dtypes_list
            if op_family == "linear_attention_recurrent"
            else eff_input_dtypes,
            output_dtypes=eff_output_dtypes,
            constants=eff_constants,
            allow_fp8_block_scaled=eff_allow_fp8,
        )
        sig16 = local_key.rsplit("/", 1)[-1]
        def_name = f"{op_family}_{sig16}"

        if local_key not in grouped_defs:
            axes_spec: dict[str, dict[str, Any]] = {
                k: {"type": "const", "value": int(v)}
                for k, v in sorted(const_axes.items())
            }
            for vk in sorted(var_axes.keys()):
                axes_spec[vk] = {"type": "var"}

            inputs_spec: dict[str, dict[str, Any]] = {}
            for idx, (in_name, dims_ref) in enumerate(in_shape_map.items()):
                dtype = eff_in_dtypes_list[idx]
                inputs_spec[in_name] = {"shape": dims_ref, "dtype": dtype}

            outputs_spec: dict[str, dict[str, Any]] = {}
            for idx, (out_name, dims_ref) in enumerate(out_shape_map.items()):
                outputs_spec[out_name] = {
                    "shape": dims_ref,
                    "dtype": eff_output_dtypes[idx],
                }

            hook_status = (
                get_m2_op_hook_capability(
                    engine,
                    engine_version,
                    op_family,
                    manufacturer=norm_mfr,
                    architecture=norm_arch,
                )
                if op_family in M2_OP_FAMILIES
                else get_op_hook_capability(
                    engine,
                    engine_version,
                    op_family,
                    manufacturer=norm_mfr,
                    architecture=norm_arch,
                    runtime_hooked_families=eff_runtime_hooked,
                )
            )
            def_tags = [canonical_engine_name(engine), op_family]
            if op_family == "linear_attention_recurrent":
                def_tags.append(str(eff_constants["variant"]))
            grouped_defs[local_key] = {
                "definition": {
                    "name": def_name,
                    "op_type": op_family,
                    "local_kernel_key": local_key,
                    "axes": axes_spec,
                    "inputs": inputs_spec,
                    "outputs": outputs_spec,
                    "reference": get_op_reference(op_family, eff_constants),
                    "tags": def_tags,
                    "hook_status": hook_status,
                },
                "local_kernel_key": local_key,
                "op_family": op_family,
                "hook_status": hook_status,
                "gpu_time_us": 0.0,
                "call_count": 0,
                "input_names": list(inputs_spec.keys()),
            }

        entry = grouped_defs[local_key]
        entry["gpu_time_us"] += ev["dur_us"]
        entry["call_count"] += ev["call_count"]

        var_key = tuple(sorted((k, int(v)) for k, v in var_axes.items()))
        wl_key = (local_key, var_key)
        if wl_key not in grouped_workloads:
            wl_hash = hashlib.sha256(
                json.dumps(
                    {"definition": def_name, "axes": dict(var_key)},
                    sort_keys=True,
                    separators=(",", ":"),
                ).encode("utf-8")
            ).hexdigest()[:16]
            grouped_workloads[wl_key] = {
                "uuid": f"wl-{wl_hash}",
                "definition": def_name,
                "local_kernel_key": local_key,
                "axes": dict(var_key),
                "inputs": {
                    in_name: {"type": "random"} for in_name in entry["input_names"]
                },
                "observed_duration_us": 0.0,
                "call_count": 0,
            }
        wl = grouped_workloads[wl_key]
        wl["observed_duration_us"] += ev["dur_us"]
        wl["call_count"] += ev["call_count"]

    ranked_groups = sorted(
        grouped_defs.values(),
        key=lambda item: (-float(item["gpu_time_us"]), item["local_kernel_key"]),
    )
    definitions = [item["definition"] for item in ranked_groups]
    bottlenecks: list[dict[str, Any]] = []
    for item in ranked_groups:
        share = (
            round((float(item["gpu_time_us"]) / total_gpu_us) * 100.0, 2)
            if total_gpu_us > 0.0
            else 0.0
        )
        bottlenecks.append(
            {
                "local_kernel_key": item["local_kernel_key"],
                "op_family": item["op_family"],
                "gpu_time_us": round(float(item["gpu_time_us"]), 3),
                "gpu_time_share_percent": share,
                "call_count": int(item["call_count"]),
                "hook_status": item["hook_status"],
            }
        )

    workloads = sorted(
        grouped_workloads.values(),
        key=lambda w: (-float(w["observed_duration_us"]), str(w["uuid"])),
    )
    for w in workloads:
        w["observed_duration_us"] = round(float(w["observed_duration_us"]), 3)

    hotspots = sorted(
        cuda_graph_hotspots.values(),
        key=lambda h: (-float(h["total_duration_us"]), str(h["kernel_name"])),
    )[:32]
    for h in hotspots:
        h["total_duration_us"] = round(float(h["total_duration_us"]), 3)

    norm_eng = canonical_engine_name(engine)
    norm_ver = normalize_engine_version(engine_version)
    eff_steps = max(0, int(steps_captured))
    step_denom = max(1, eff_steps)
    window_elapsed_us = round(max(0.0, float(wall_clock_seconds) * 1_000_000.0), 3)
    eligible_gpu_us = max(0.0, total_gpu_us - excluded_gpu_us - unclassified_gpu_us)
    drop_mass = (
        round(
            min(1.0, max(0.0, (excluded_gpu_us + unclassified_gpu_us) / total_gpu_us)),
            6,
        )
        if total_gpu_us > 0.0
        else 0.0
    )
    high_share = (
        round(min(1.0, max(0.0, eligible_gpu_us / total_gpu_us)), 6)
        if total_gpu_us > 0.0
        else 0.0
    )
    low_denom = max(total_gpu_us, window_elapsed_us)
    low_share = (
        round(min(high_share, max(0.0, eligible_gpu_us / low_denom)), 6)
        if low_denom > 0.0
        else 0.0
    )
    stock_spans = [
        {
            "local_kernel_key": item["local_kernel_key"],
            "op_family": item["op_family"],
            "mean_us": round(
                float(item["gpu_time_us"]) / max(1, int(item["call_count"])), 3
            ),
            "calls_per_step": round(int(item["call_count"]) / step_denom, 4),
            "total_gpu_us": round(float(item["gpu_time_us"]), 3),
        }
        for item in ranked_groups[:_MAX_TOP_RANKED_DEFINITIONS]
    ]
    eff_total_step_us = window_elapsed_us if window_elapsed_us > 0.0 else total_gpu_us
    stage_baselines = (
        [
            {
                "stage_id": "step",
                "mean_step_us": round(eff_total_step_us / step_denom, 3),
                "step_count": eff_steps,
            }
        ]
        if eff_steps > 0 or total_gpu_us > 0.0
        else []
    )
    stage_bucket_rows = [
        {
            "stage_id": "step",
            "bucket_id": str(w["uuid"]),
            "local_kernel_key": str(w["local_kernel_key"]),
            "calls_per_step": round(int(w.get("call_count", 1) or 1) / step_denom, 4),
            "stock_latency_us": round(
                float(w.get("observed_duration_us", 0.0))
                / max(1, int(w.get("call_count", 1) or 1)),
                3,
            ),
            "axes": dict(w.get("axes") or {}),
        }
        for w in workloads[:64]
    ]

    payload: dict[str, Any] = {
        "schema_version": "flashinfer-trace/v1",
        "engine": norm_eng,
        "engine_version": norm_ver,
        "manufacturer": norm_mfr,
        "architecture": norm_arch,
        "definitions": definitions,
        "workloads": workloads,
        "bottlenecks": bottlenecks,
        "capabilities": {
            "op_hooks": {
                **{
                    fam: get_op_hook_capability(
                        norm_eng,
                        norm_ver,
                        fam,
                        manufacturer=norm_mfr,
                        architecture=norm_arch,
                        runtime_hooked_families=eff_runtime_hooked,
                    )
                    for fam in sorted(ALLOWED_OP_FAMILIES)
                },
                **{
                    fam: get_m2_op_hook_capability(
                        norm_eng,
                        norm_ver,
                        fam,
                        manufacturer=norm_mfr,
                        architecture=norm_arch,
                    )
                    for fam in sorted(M2_OP_FAMILIES)
                },
            }
        },
        "window_metrics": {
            "window_elapsed_us": window_elapsed_us,
            "step_count": eff_steps,
            "drop_mass": drop_mass,
            "stock_spans": stock_spans,
            "non_overlapped_share_interval": [low_share, high_share],
            "stage_baselines": stage_baselines,
            "stage_bucket_rows": stage_bucket_rows,
            "has_synthetic_shapes": used_synthetic_shapes,
        },
        "diagnostics": {
            "steps_captured": int(steps_captured),
            "filtered_excluded_count": int(filtered_excluded_count),
            "unclassified_count": int(unclassified_count),
            "warmup_shapes_excluded": int(warmup_shapes_excluded),
            "raw_bytes_staged": int(raw_bytes_staged),
            "wall_clock_seconds": round(float(wall_clock_seconds), 4),
            "cuda_graph_hotspots": hotspots,
            "has_synthetic_shapes": used_synthetic_shapes,
            "truncated": False,
        },
    }
    return _enforce_payload_budget(payload, max_bytes=max_payload_bytes)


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


def select_rank0_trace_file(probe_dir: Path) -> Path | None:
    """Select TP rank 0 trace file (*-TP-0*) if present, else first trace JSON file."""
    if not probe_dir.is_dir():
        return None
    candidates: list[Path] = []
    for entry in sorted(probe_dir.rglob("*")):
        if not entry.is_file() or entry.is_symlink():
            continue
        lname = entry.name.lower()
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


def distill_probe_directory(
    probe_dir: Path,
    *,
    engine: str,
    engine_version: str = "0.0.0",
    manufacturer: str = "nvidia",
    architecture: str = "unknown",
    steps_captured: int = 0,
    wall_clock_seconds: float = 0.0,
    max_payload_bytes: int = PROBE_MAX_PAYLOAD_BYTES,
    model_dims: dict[str, Any] | None = None,
    allow_fp8_block_scaled: bool | None = None,
    runtime_hooked_families: Collection[str] | None = None,
) -> dict[str, Any]:
    """Distill rank-0 trace file from probe_dir into FlashInfer Trace JSON."""
    raw_bytes = directory_size_bytes(probe_dir)
    trace_file = select_rank0_trace_file(probe_dir)
    events = load_chrome_trace_events(trace_file) if trace_file is not None else []
    return distill_trace_events(
        events,
        engine=engine,
        engine_version=engine_version,
        manufacturer=manufacturer,
        architecture=architecture,
        steps_captured=steps_captured,
        raw_bytes_staged=raw_bytes,
        wall_clock_seconds=wall_clock_seconds,
        max_payload_bytes=max_payload_bytes,
        model_dims=model_dims,
        allow_fp8_block_scaled=allow_fp8_block_scaled,
        runtime_hooked_families=runtime_hooked_families,
    )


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
        if self._record.state == "running" and self._record.probe_id is not None:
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
            if isinstance(res.get("payload"), dict):
                rec.payload = _enforce_payload_budget(dict(res["payload"]))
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

    def _finish_failed(self, probe_id: str, error_code: str, message: str) -> None:
        rec = self._record
        if rec.probe_id != probe_id:
            return
        rec.state = "failed"
        rec.finished_at = self._clock()
        rec.error_code = error_code
        rec.error = message
        if rec.staging_dir is not None:
            purge_probe_dir(rec.staging_dir)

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

            if active_plugin is not None:
                return await self._run_plugin_probe(
                    active_plugin,
                    req=req,
                    boot_id=snap.boot_id,
                    now=now,
                )

            start_fn = getattr(self._backend, "start_probe", None)
            if not callable(start_fn):
                raise UnsupportedEngineVersionError(
                    f"Engine backend {getattr(self._backend, 'engine', 'unknown')!r} does not support probing"
                )

            probe_id = str(uuid.uuid4())
            staging_dir = self._staging_root / probe_id
            max_shm_bytes = compute_shm_budget_bytes(
                self._staging_root, shm_size_override=self._shm_size_override
            )
            staging_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
            with contextlib.suppress(OSError):
                os.chmod(staging_dir, 0o700)

            spec = {
                "boot_id": snap.boot_id,
                "probe_id": probe_id,
                "steps": req.steps,
                "output_dir": str(staging_dir),
                "max_shm_bytes": max_shm_bytes,
                "wall_clock_cap_seconds": self._wall_clock_cap_seconds,
                "engine_version": req.engine_version or "0.0.0",
                "manufacturer": req.manufacturer or "nvidia",
                "architecture": req.architecture or "unknown",
                "metadata": dict(req.metadata),
            }

            try:
                start_res = start_fn(spec)
                if inspect.isawaitable(start_res):
                    start_res = await start_res
            except SentinelError:
                purge_probe_dir(staging_dir)
                raise
            except Exception as exc:
                purge_probe_dir(staging_dir)
                raise SentinelError(
                    500, "probe_start_failed", f"Failed to start probe: {exc}"
                ) from exc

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
                },
            )

            if isinstance(start_res, dict) and str(
                start_res.get("status") or ""
            ).lower() in (
                "completed",
                "failed",
                "aborted",
            ):
                try:
                    self._apply_backend_result(start_res)
                finally:
                    purge_probe_dir(staging_dir)
                return 200, self._build_response()

            # Run bounded background watcher so GET /gpustack/v1/probe and DELETE /gpustack/v1/probe work asynchronously.
            self._active_task = asyncio.create_task(
                self._run_probe_lifecycle(probe_id, staging_dir, max_shm_bytes, now)
            )
            return 200, self._build_response()

    async def _run_plugin_probe(
        self,
        plugin: LoadedEnginePlugin,
        *,
        req: ProbeRequest,
        boot_id: str,
        now: float,
    ) -> tuple[int, dict[str, Any]]:
        probe_id = str(uuid.uuid4())
        staging_dir = self._staging_root / probe_id
        max_shm_bytes = compute_shm_budget_bytes(
            self._staging_root, shm_size_override=self._shm_size_override
        )
        staging_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
        with contextlib.suppress(OSError):
            os.chmod(staging_dir, 0o700)

        engine_name = canonical_engine_name(getattr(self._backend, "engine", ""))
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
            "engine_version": req.engine_version or "0.0.0",
            "manufacturer": req.manufacturer or "nvidia",
            "architecture": req.architecture or "unknown",
            "metadata": dict(req.metadata),
        }
        started_wall = self._clock()
        try:
            if inspect.iscoroutinefunction(plugin.discover_and_probe):
                plugin_res = await asyncio.wait_for(
                    plugin.discover_and_probe(engine_ctx, budget),
                    timeout=self._wall_clock_cap_seconds,
                )
            else:
                raw_res = await asyncio.wait_for(
                    asyncio.to_thread(plugin.discover_and_probe, engine_ctx, budget),
                    timeout=self._wall_clock_cap_seconds,
                )
                if inspect.isawaitable(raw_res):
                    remaining = max(
                        0.001,
                        self._wall_clock_cap_seconds
                        - max(0.0, self._clock() - started_wall),
                    )
                    plugin_res = await asyncio.wait_for(raw_res, timeout=remaining)
                else:
                    plugin_res = raw_res
        except TimeoutError as exc:
            purge_probe_dir(staging_dir)
            raise SentinelError(
                500,
                "probe_timeout",
                f"Engine plugin probe exceeded {self._wall_clock_cap_seconds}s wall-clock cap",
            ) from exc
        except SentinelError:
            purge_probe_dir(staging_dir)
            raise
        except Exception as exc:
            purge_probe_dir(staging_dir)
            raise SentinelError(
                500,
                "engine_plugin_probe_failed",
                f"Engine plugin discover_and_probe failed: {exc}",
            ) from exc
        finally:
            purge_probe_dir(staging_dir)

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
                    parsed = parse_local_kernel_key(
                        b_key, allow_fp8_block_scaled=True, allow_capture_units=True
                    )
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
            valid_bottlenecks.append(
                {
                    "local_kernel_key": ukey,
                    "op_family": str(unit["kind"]),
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
        return 200, self._build_response()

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
                purge_probe_dir(rec.staging_dir)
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
