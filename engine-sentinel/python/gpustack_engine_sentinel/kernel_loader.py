"""Lazy startup kernel dispatch loader reading /var/lib/gpustack/kernels/dispatch-manifest.json."""

from __future__ import annotations

import contextlib
import copy
import hashlib
import importlib.util
import inspect
import json
import logging
import math
import os
import re
import stat
import sys
import threading
import uuid
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass, field
from functools import wraps
from pathlib import Path
from typing import Any

from gpustack_engine_sentinel.device_launcher import (
    ALLOWED_SOURCE_DSLS,
    DeviceLauncher,
    DriverBackend,
    LaunchTable,
    LaunchTableError,
    get_max_kernel_workspace_bytes,
    is_strictly_contiguous,
    preallocate_device_workspace,
)
from gpustack_engine_sentinel.launch_contract import (
    DeviceAotLaunchContract,
    LaunchContractError,
    parse_device_aot_launch_contract,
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
)
from gpustack_engine_sentinel.protocol import (
    ARTIFACT_FORMAT_DEVICE_AOT,
    ARTIFACT_FORMAT_PYTHON_SOURCE,
    DEFAULT_KERNEL_ARTIFACT_DIR,
    DEFAULT_MAX_DISPATCH_FILE_BYTES,
    DEFAULT_MAX_KERNEL_WORKSPACE_BYTES,
    DISPATCH_MANIFEST_SCHEMA_VERSION,
    DISPATCH_MANIFEST_V2_SCHEMA_VERSION,
    ENV_KERNEL_ARTIFACT_DIR,
    ENV_KERNEL_ENABLE_DEVICE_AOT,
    ENV_KERNEL_MAX_WORKSPACE_BYTES,
    EnginePluginLoadError,
)

LOGGER = logging.getLogger(__name__)
UNSUPPORTED_KERNEL_ARTIFACT_ERROR = "unsupported_kernel_artifact"

_NVIDIA_DOT_COMCAP_RE = re.compile(r"^(\d+)\.(\d+)([a-z]*)$")
_NVIDIA_SM_OR_COMPUTE_RE = re.compile(r"^(?:sm|compute)_(\d+)([a-z]*)$")
_DEF_NUMERIC_SUFFIX_RE = re.compile(r"_(\d{1,6})$")
_GRAPH_CAPTURE_TLS = threading.local()
_ELF_MAGIC = b"\x7fELF"
_SHA256_RE = re.compile(r"^sha256:[a-f0-9]{64}$")
_IR_HASH16_RE = re.compile(r"^[a-f0-9]{16}$")


class _DeviceAotShapeMismatch(Exception):
    """Raised internally when a device_aot launch falls back due to predicate/shape mismatch."""


class _DeviceAotRuntimeFallback(Exception):
    """Raised internally when a device_aot launch falls back due to workspace/driver failure."""


def is_device_aot_enabled(env: Mapping[str, str] | None = None) -> bool:
    """Honor ``GPUSTACK_KERNEL_ENABLE_DEVICE_AOT`` (default ``True``; fail-closed on disable)."""
    source = os.environ if env is None else env
    raw = str(source.get(ENV_KERNEL_ENABLE_DEVICE_AOT, "") or "").strip().lower()
    if not raw:
        return True
    if raw in ("1", "true", "yes", "on"):
        return True
    if raw in ("0", "false", "no", "off"):
        return False
    return False


def _has_elf_magic(path: Path) -> bool:
    try:
        with path.open("rb") as fh:
            return fh.read(4) == _ELF_MAGIC
    except OSError:
        return True


def _validate_python_source_file(path: Path) -> bool:
    """Require strict ``.py`` suffix and reject ELF / ``.so`` files before import."""
    if not path.name.lower().endswith(".py"):
        return False
    return not _has_elf_magic(path)


def _sha256_file_bounded(
    path: Path, *, max_bytes: int = DEFAULT_MAX_DISPATCH_FILE_BYTES
) -> str | None:
    try:
        st = os.lstat(path)
    except OSError:
        return None
    if not stat.S_ISREG(st.st_mode) or st.st_size > max_bytes:
        return None
    h = hashlib.sha256()
    read_total = 0
    try:
        with path.open("rb") as fh:
            while True:
                chunk = fh.read(65536)
                if not chunk:
                    break
                read_total += len(chunk)
                if read_total > max_bytes:
                    return None
                h.update(chunk)
    except OSError:
        return None
    return f"sha256:{h.hexdigest()}"


def _dlpack_to_torch_dtype(torch_mod: Any, dlpack_dtype: str) -> Any:
    mapping = {
        "fp16": "float16",
        "bf16": "bfloat16",
        "fp32": "float32",
        "fp64": "float64",
        "fp8_e4m3fn": "float8_e4m3fn",
        "fp8_e4m3fnuz": "float8_e4m3fnuz",
        "fp8_e5m2": "float8_e5m2",
        "fp8_e5m2fnuz": "float8_e5m2fnuz",
        "ue8m0": "float8_e8m0fnu",
        "fp8_e8m0fnu": "float8_e8m0fnu",
        "float8_e8m0fnu": "float8_e8m0fnu",
        "fp4_e2m1_packed": "float4_e2m1fn_x2",
        "fp4_e2m1_x2": "float4_e2m1fn_x2",
        "float4_e2m1fn_x2": "float4_e2m1fn_x2",
        "int8": "int8",
        "int16": "int16",
        "int32": "int32",
        "int64": "int64",
        "uint8": "uint8",
        "uint16": "uint16",
        "uint32": "uint32",
        "uint64": "uint64",
        "bool": "bool",
    }
    attr = mapping.get(dlpack_dtype)
    return getattr(torch_mod, attr, None) if attr and torch_mod is not None else None


def _tensor_shape_tuple(obj: Any) -> tuple[int, ...] | None:
    shape = getattr(obj, "shape", None)
    if shape is None:
        return None
    try:
        return tuple(int(d) for d in shape)
    except Exception:
        return None


def _is_torch_compiling() -> bool:
    fn = _get_torch_is_dynamo_compiling()
    if fn is None:
        return False
    try:
        return bool(fn())
    except Exception:
        return False


def _tensors_bitwise_equal(a: Any, b: Any, torch_mod: Any | None) -> bool:
    """Return True iff two tensors have identical shape and bitwise-identical values."""
    a_shape = _tensor_shape_tuple(a)
    b_shape = _tensor_shape_tuple(b)
    if a_shape is not None and b_shape is not None and a_shape != b_shape:
        return False
    tmod = torch_mod if torch_mod is not None else sys.modules.get("torch")
    equal_fn = getattr(tmod, "equal", None) if tmod is not None else None
    if callable(equal_fn):
        uint8_dt = getattr(tmod, "uint8", None)
        if uint8_dt is not None and callable(getattr(a, "view", None)):
            try:
                return bool(equal_fn(a.view(uint8_dt), b.view(uint8_dt)))
            except Exception:
                pass
        try:
            return bool(equal_fn(a, b))
        except Exception:
            pass
    a_data = getattr(a, "data", a)
    b_data = getattr(b, "data", b)
    try:
        return bool(a_data == b_data)
    except Exception:
        return False


def _can_alias_fused_add_residual(
    x: Any,
    residual: Any,
    out_binding: Any,
    torch_mod: Any | None,
) -> bool:
    """Return True iff ``residual`` can safely serve as in-place ``outputs[1]`` for fused_add_rmsnorm."""
    if x is None or residual is None or x is residual:
        return False
    x_shape = _tensor_shape_tuple(x)
    r_shape = _tensor_shape_tuple(residual)
    if not x_shape or r_shape != x_shape or any(d <= 0 for d in r_shape):
        return False
    if getattr(residual, "device", None) != getattr(x, "device", None):
        return False

    tmod = torch_mod if torch_mod is not None else sys.modules.get("torch")
    expected_dt = _dlpack_to_torch_dtype(tmod, out_binding.dtype)
    r_dtype = getattr(residual, "dtype", None)
    if expected_dt is not None:
        if r_dtype != expected_dt:
            return False
    elif isinstance(r_dtype, str):
        norm_r = r_dtype.removeprefix("torch.").lower()
        if norm_r != str(out_binding.dtype).lower():
            return False
    elif r_dtype != getattr(x, "dtype", None):
        return False

    r_stride_fn = getattr(residual, "stride", None)
    r_strides: tuple[int, ...] | None = None
    if callable(r_stride_fn):
        try:
            r_strides = tuple(int(s) for s in r_stride_fn())
        except Exception:
            return False
        if not is_strictly_contiguous(r_shape, r_strides):
            return False
    else:
        is_contig_fn = getattr(residual, "is_contiguous", None)
        if callable(is_contig_fn) and not bool(is_contig_fn()):
            return False

    r_ptr_fn = getattr(residual, "data_ptr", None)
    if callable(r_ptr_fn):
        try:
            r_ptr = int(r_ptr_fn())
        except Exception:
            return False
        min_align = max(1, int(getattr(out_binding, "min_align_bytes", 1)))
        if r_ptr % min_align != 0:
            return False
        x_ptr_fn = getattr(x, "data_ptr", None)
        if callable(x_ptr_fn):
            try:
                x_ptr = int(x_ptr_fn())
            except Exception:
                return False
            if x_ptr == r_ptr:
                return False
            x_es_fn = getattr(x, "element_size", None)
            r_es_fn = getattr(residual, "element_size", None)
            x_stride_fn = getattr(x, "stride", None)
            if (
                callable(x_es_fn)
                and callable(r_es_fn)
                and callable(x_stride_fn)
                and r_strides is not None
            ):
                try:
                    x_strides = tuple(int(s) for s in x_stride_fn())
                    x_span = (
                        sum(
                            (d - 1) * max(s, 0)
                            for d, s in zip(x_shape, x_strides, strict=True)
                        )
                        + 1
                    ) * int(x_es_fn())
                    r_span = (
                        sum(
                            (d - 1) * max(s, 0)
                            for d, s in zip(r_shape, r_strides, strict=True)
                        )
                        + 1
                    ) * int(r_es_fn())
                except Exception:
                    return False
                if x_ptr < r_ptr + r_span and r_ptr < x_ptr + x_span:
                    return False
    return True


def _resolve_declarative_output_shape(
    shape_spec: Sequence[int | str] | None,
    primary_shape: tuple[int, ...],
    const_axes: Mapping[str, int] | None,
    scalars: Mapping[str, int | float],
) -> tuple[int, ...] | None:
    """Resolve declarative output shape dims from ``const_axes``, ``scalars``, or primary dim 0."""
    if not shape_spec:
        return None
    resolved: list[int] = []
    for idx, dim in enumerate(shape_spec):
        if isinstance(dim, int) and not isinstance(dim, bool):
            if dim < 0:
                return None
            resolved.append(dim)
            continue
        if not isinstance(dim, str):
            return None
        key = dim.strip()
        if not key:
            return None
        if key.isdigit():
            resolved.append(int(key))
            continue
        if const_axes and key in const_axes:
            val = const_axes[key]
            if isinstance(val, int) and not isinstance(val, bool) and val >= 0:
                resolved.append(val)
                continue
        if key in scalars:
            val = int(scalars[key])
            if val >= 0:
                resolved.append(val)
                continue
        key_l = key.lower()
        if (
            idx == 0
            and key_l
            in ("num_tokens", "tokens", "m", "t", "batch", "batch_size", "seq_len")
            and primary_shape
        ):
            resolved.append(primary_shape[0])
            continue
        if idx < len(primary_shape) and key_l in ("hidden_size", "d", "k", "head_dim"):
            resolved.append(primary_shape[idx])
            continue
        return None
    return tuple(resolved)


def _allocate_device_aot_output(
    op_family: str,
    primary_input: Any,
    out_dtype: str,
    *,
    scalars: Mapping[str, int | float],
    torch_mod: Any | None,
    output_name: str = "",
    in_tensors: tuple[Any, ...] | list[Any] = (),
    output_shape_spec: Sequence[int | str] | None = None,
    const_axes: Mapping[str, int] | None = None,
) -> Any:
    shape = _tensor_shape_tuple(primary_input)
    if shape is None:
        raise _DeviceAotShapeMismatch(
            "Missing primary input shape for output allocation"
        )
    out_name_l = output_name.strip().lower()
    decl_shape = _resolve_declarative_output_shape(
        output_shape_spec, shape, const_axes, scalars
    )
    if decl_shape is not None:
        out_shape: tuple[int, ...] = decl_shape
    elif (
        "gemm" in op_family.lower()
        and len(shape) == 2
        and len(in_tensors) >= 2
        and (w_shape := _tensor_shape_tuple(in_tensors[1])) is not None
        and len(w_shape) == 3
        and w_shape[2] == shape[1]
    ):
        # Fallback 2D activation [M, K] x 3D grouped weight [E, N, K] -> [M, N] when spec absent.
        out_shape = (shape[0], w_shape[1])
    elif (
        "gemm" in op_family.lower()
        and len(shape) == 2
        and len(in_tensors) >= 4
        and (w_shape := _tensor_shape_tuple(in_tensors[1])) is not None
        and len(w_shape) == 2
        and w_shape[1] == shape[1]
    ):
        # Fallback 2D scaled GEMM [M, K] x [N, K] with scale tensors -> [M, N] when spec absent.
        out_shape = (shape[0], w_shape[0])
    elif op_family.lower() == "moe_fused_block" and len(shape) == 2:
        # Fallback full-block MoE fusion [M, H] -> [M, H] when outputShapeSpecs is absent.
        out_shape = (shape[0], shape[1])
    elif op_family == "activation_quant" and shape:
        half = shape[-1] // 2
        out_shape = (*shape[:-1], half if half > 0 else shape[-1])
    elif op_family == "rope_kv_append" and (
        out_name_l in ("k", "k_out", "key", "key_out") or out_name_l.startswith("k_")
    ):
        k_in = in_tensors[1] if len(in_tensors) >= 2 else None
        k_shape = _tensor_shape_tuple(k_in)
        out_shape = k_shape if k_shape is not None else shape
    elif op_family == "moe_router_topk" and shape:
        k = max(1, min(int(scalars.get("top_k", 8)), shape[-1]))
        out_shape = (*shape[:-1], k)
    elif op_family == "linear_attention_recurrent":
        state_in = in_tensors[3] if len(in_tensors) >= 4 else None
        state_shape = _tensor_shape_tuple(state_in)
        if "state" in out_name_l:
            if state_shape is not None and len(state_shape) == 4:
                out_shape = state_shape
            else:
                t_dim = shape[0] if shape else 1
                h_dim = int(
                    scalars.get(
                        "num_heads_local",
                        shape[1] if len(shape) >= 2 else 1,
                    )
                )
                k_dim = int(
                    scalars.get(
                        "head_dim",
                        shape[2] if len(shape) >= 3 else shape[-1],
                    )
                )
                v_dim = int(scalars.get("state_dim", k_dim))
                out_shape = (t_dim, h_dim, k_dim, v_dim)
        else:
            v_in = in_tensors[2] if len(in_tensors) >= 3 else None
            v_shape = _tensor_shape_tuple(v_in)
            if (
                state_shape is not None
                and len(state_shape) == 4
                and v_shape is not None
                and len(v_shape) == 3
                and v_shape[-1] == state_shape[-1]
                and shape[-1] == state_shape[-2]
            ):
                out_shape = v_shape
            else:
                out_shape = shape
    else:
        out_shape = shape

    tmod = torch_mod if torch_mod is not None else sys.modules.get("torch")
    if tmod is not None and callable(getattr(tmod, "empty", None)):
        dt = _dlpack_to_torch_dtype(tmod, out_dtype) or getattr(
            primary_input, "dtype", None
        )
        dev = getattr(primary_input, "device", "cpu")
        return tmod.empty(out_shape, device=dev, dtype=dt)
    empty_like_fn = getattr(primary_input, "new_empty", None)
    if callable(empty_like_fn):
        return empty_like_fn(out_shape)
    raise _DeviceAotRuntimeFallback("Cannot allocate output tensor without torch")


DISPATCH_STAT_FIELDS: tuple[str, ...] = (
    "applicable_invocations",
    "eager_hits",
    "compiled_hits",
    "graph_captures",
    "graph_bound_replays",
    "compile_bypasses",
    "shape_mismatches",
    "runtime_fallbacks",
)


@dataclass
class KernelKeyDispatchStats:
    """Monotonic per-worker-rank execution and fallback counters for one LocalKernelKey."""

    applicable_invocations: int = 0
    eager_hits: int = 0
    compiled_hits: int = 0
    graph_captures: int = 0
    graph_bound_replays: int = 0
    compile_bypasses: int = 0
    shape_mismatches: int = 0
    runtime_fallbacks: int = 0

    def to_dict(self) -> dict[str, int]:
        return {
            "applicable_invocations": int(self.applicable_invocations),
            "eager_hits": int(self.eager_hits),
            "compiled_hits": int(self.compiled_hits),
            "graph_captures": int(self.graph_captures),
            "graph_bound_replays": int(self.graph_bound_replays),
            "compile_bypasses": int(self.compile_bypasses),
            "shape_mismatches": int(self.shape_mismatches),
            "runtime_fallbacks": int(self.runtime_fallbacks),
        }

    @classmethod
    def from_dict(cls, raw: Any) -> KernelKeyDispatchStats:
        if not isinstance(raw, dict):
            return cls()
        return cls(
            applicable_invocations=max(
                0, int(raw.get("applicable_invocations", 0) or 0)
            ),
            eager_hits=max(0, int(raw.get("eager_hits", 0) or 0)),
            compiled_hits=max(0, int(raw.get("compiled_hits", 0) or 0)),
            graph_captures=max(0, int(raw.get("graph_captures", 0) or 0)),
            graph_bound_replays=max(0, int(raw.get("graph_bound_replays", 0) or 0)),
            compile_bypasses=max(0, int(raw.get("compile_bypasses", 0) or 0)),
            shape_mismatches=max(0, int(raw.get("shape_mismatches", 0) or 0)),
            runtime_fallbacks=max(0, int(raw.get("runtime_fallbacks", 0) or 0)),
        )


def _get_capture_stack() -> list[Any]:
    stack: list[Any] | None = getattr(_GRAPH_CAPTURE_TLS, "stack", None)
    if stack is None:
        stack = []
        _GRAPH_CAPTURE_TLS.stack = stack
    return stack


_LAST_PATCHED_CUDAGRAPH_CLS: type[Any] | None = None


def _get_torch_is_dynamo_compiling() -> Callable[[], bool] | None:
    """Return torch.compiler.is_dynamo_compiling if torch is already imported."""
    torch_mod = sys.modules.get("torch")
    if torch_mod is None:
        return None
    compiler_mod = getattr(torch_mod, "compiler", None)
    fn = getattr(compiler_mod, "is_dynamo_compiling", None)
    return fn if callable(fn) else None


def _is_stream_capturing(torch_mod: Any | None = None) -> tuple[bool, Any | None]:
    dynamo_fn = _get_torch_is_dynamo_compiling()
    if dynamo_fn is not None and dynamo_fn():
        return False, None
    stack = _get_capture_stack()
    active_graph = stack[-1] if stack else None
    if active_graph is not None:
        return True, active_graph
    mod = torch_mod if torch_mod is not None else sys.modules.get("torch")
    if mod is None:
        return False, None
    cuda_mod = getattr(mod, "cuda", None)
    if cuda_mod is None:
        return False, None
    is_init = getattr(cuda_mod, "is_initialized", None)
    if callable(is_init):
        with contextlib.suppress(Exception):
            if not bool(is_init()):
                return False, None
    fn = getattr(cuda_mod, "is_current_stream_capturing", None)
    if callable(fn):
        with contextlib.suppress(Exception):
            if bool(fn()):
                return True, None
    return False, None


def patch_torch_cuda_graph(
    torch_mod: Any | None = None, *, graphs_mod: Any | None = None
) -> bool:
    """Wrap torch.cuda.CUDAGraph capture_begin/capture_end/replay to bind forged kernel replays."""
    global _LAST_PATCHED_CUDAGRAPH_CLS
    if (
        torch_mod is None
        and graphs_mod is None
        and _LAST_PATCHED_CUDAGRAPH_CLS is not None
        and getattr(_LAST_PATCHED_CUDAGRAPH_CLS, "_gpustack_cudagraph_patched", False)
    ):
        cur_mod = sys.modules.get("torch")
        cur_cuda = getattr(cur_mod, "cuda", None) if cur_mod is not None else None
        if getattr(cur_cuda, "CUDAGraph", None) is _LAST_PATCHED_CUDAGRAPH_CLS:
            return True

    candidates: list[type[Any]] = []
    if graphs_mod is not None:
        cg_direct = getattr(graphs_mod, "CUDAGraph", None)
        if isinstance(cg_direct, type):
            candidates.append(cg_direct)

    mod = torch_mod if torch_mod is not None else sys.modules.get("torch")
    cuda_mod = getattr(mod, "cuda", None) if mod is not None else None
    if cuda_mod is not None:
        cg_cls = getattr(cuda_mod, "CUDAGraph", None)
        if isinstance(cg_cls, type) and cg_cls not in candidates:
            candidates.append(cg_cls)
        sub_graphs = getattr(cuda_mod, "graphs", None)
        cg_sub = getattr(sub_graphs, "CUDAGraph", None)
        if isinstance(cg_sub, type) and cg_sub not in candidates:
            candidates.append(cg_sub)

    if not candidates:
        return False

    patched_any = False
    for cls in candidates:
        if getattr(cls, "_gpustack_cudagraph_patched", False):
            patched_any = True
            continue
        orig_begin = getattr(cls, "capture_begin", None)
        orig_end = getattr(cls, "capture_end", None)
        orig_replay = getattr(cls, "replay", None)
        if not (callable(orig_begin) and callable(orig_end) and callable(orig_replay)):
            continue

        @wraps(orig_begin)
        def _wrapped_begin(
            self: Any, *args: Any, _ob: Any = orig_begin, **kwargs: Any
        ) -> Any:
            self._gpustack_bound_kernels = []
            res = _ob(self, *args, **kwargs)
            _get_capture_stack().append(self)
            return res

        @wraps(orig_end)
        def _wrapped_end(
            self: Any, *args: Any, _oe: Any = orig_end, **kwargs: Any
        ) -> Any:
            stack = _get_capture_stack()
            if stack and stack[-1] is self:
                stack.pop()
            elif self in stack:
                stack.remove(self)
            return _oe(self, *args, **kwargs)

        @wraps(orig_replay)
        def _wrapped_replay(
            self: Any, *args: Any, _or: Any = orig_replay, **kwargs: Any
        ) -> Any:
            res = _or(self, *args, **kwargs)
            bound = getattr(self, "_gpustack_bound_kernels", None)
            if bound:
                get_process_kernel_registry().record_graph_replay(bound)
            return res

        cls.capture_begin = _wrapped_begin  # type: ignore[attr-defined]
        cls.capture_end = _wrapped_end  # type: ignore[attr-defined]
        cls.replay = _wrapped_replay  # type: ignore[attr-defined]
        cls._gpustack_cudagraph_patched = True  # type: ignore[attr-defined]
        _LAST_PATCHED_CUDAGRAPH_CLS = cls
        patched_any = True

    return patched_any


@dataclass(frozen=True)
class LoadedKernelOverride:
    """Verified lazy kernel override entry from dispatch-manifest.json."""

    local_kernel_key: str
    op_family: str
    definition: str
    library_path: Path
    entrypoint: str
    solution_path: Path | None = None
    trace_path: Path | None = None
    const_axes: dict[str, int] = field(default_factory=dict)
    dispatchable: bool = True
    destination_passing_style: bool = False
    artifact_format: str = ARTIFACT_FORMAT_PYTHON_SOURCE
    ir_hash16: str = ""
    library_sha256: str = ""

    def load_callable(self) -> Callable[..., Any]:
        """Lazily import and return the override callable inside worker execution only."""
        try:
            st = os.lstat(self.library_path)
        except OSError as exc:
            raise ImportError(
                f"Cannot stat python_source artifact {self.library_path}: {exc}"
            ) from exc
        if not stat.S_ISREG(st.st_mode):
            raise ImportError(
                f"Refusing to load non-regular or symlink artifact {self.library_path}"
            )
        if not _validate_python_source_file(self.library_path):
            raise ImportError(
                f"Refusing to load non-Python or ELF artifact {self.library_path}"
            )
        actual_sha = _sha256_file_bounded(self.library_path)
        if actual_sha is None:
            raise ImportError(
                f"Refusing to load unreadable or oversized artifact {self.library_path}"
            )
        if self.library_sha256:
            expected_sha = _normalize_sha256_value(self.library_sha256)
            if expected_sha is None or actual_sha != expected_sha:
                raise ImportError(
                    f"Checksum mismatch for python_source artifact {self.library_path}"
                )
        mod_name = f"_gpustack_forged_kernel_{hashlib.sha256(str(self.library_path).encode('utf-8')).hexdigest()[:16]}"
        spec = importlib.util.spec_from_file_location(mod_name, str(self.library_path))
        if spec is None or spec.loader is None:
            raise ImportError(
                f"Cannot load forged kernel module from {self.library_path}"
            )
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
        fn = getattr(mod, self.entrypoint, None)
        if not callable(fn):
            raise AttributeError(
                f"Entrypoint {self.entrypoint!r} not found or not callable in {self.library_path}"
            )
        return fn


def _read_positive_int(val: Any) -> int:
    if isinstance(val, bool):
        return 0
    if isinstance(val, int):
        return max(0, val)
    if isinstance(val, float):
        if math.isfinite(val) and val.is_integer():
            return max(0, int(val))
        return 0
    if isinstance(val, str):
        raw = val.strip()
        if not raw:
            return 0
        try:
            return max(0, int(raw))
        except ValueError:
            return 0
    return 0


def _tensor_byte_span(tensor: Any) -> tuple[int, int] | None:
    """Return ``(start_ptr, end_ptr_exclusive)`` for a tensor when inspectable, else None."""
    ptr_fn = getattr(tensor, "data_ptr", None)
    if not callable(ptr_fn):
        return None
    try:
        ptr = int(ptr_fn())
    except Exception:
        return None
    shape = _tensor_shape_tuple(tensor)
    if not shape:
        return (ptr, ptr + 1)
    if any(d <= 0 for d in shape):
        return (ptr, ptr)
    es_fn = getattr(tensor, "element_size", None)
    es = 1
    if callable(es_fn):
        with contextlib.suppress(Exception):
            es = max(1, int(es_fn()))
    stride_fn = getattr(tensor, "stride", None)
    if callable(stride_fn):
        try:
            strides = tuple(int(s) for s in stride_fn())
            if len(strides) == len(shape):
                span = (
                    sum(
                        (d - 1) * max(s, 0) for d, s in zip(shape, strides, strict=True)
                    )
                    + 1
                ) * es
                return (ptr, ptr + max(1, span))
        except Exception:
            pass
    numel = math.prod(shape)
    return (ptr, ptr + max(1, numel * es))


def _tensor_overlaps_any_input(out_tensor: Any, in_tensors: Sequence[Any]) -> bool:
    """Return True if ``out_tensor`` is identical to or shares memory with any input tensor."""
    out_span = _tensor_byte_span(out_tensor)
    for inp in in_tensors:
        if inp is None:
            continue
        if out_tensor is inp:
            return True
        if out_span is None:
            continue
        in_span = _tensor_byte_span(inp)
        if in_span is None:
            continue
        if out_span[0] == in_span[0] or (
            out_span[1] > out_span[0]
            and in_span[1] > in_span[0]
            and out_span[0] < in_span[1]
            and in_span[0] < out_span[1]
        ):
            return True
    return False


def _zero_tensor_inplace(tensor: Any) -> None:
    """Zero a tensor in place using a pure device op (CUDA/HIP Graph capture safe)."""
    zero_fn = getattr(tensor, "zero_", None)
    if callable(zero_fn):
        zero_fn()
        return
    fill_fn = getattr(tensor, "fill_", None)
    if callable(fill_fn):
        fill_fn(0.0)
        return
    raise RuntimeError(
        f"device_aot pre-zero failed: object of type {type(tensor).__name__} "
        "exposes neither zero_ nor fill_"
    )


def is_ep_masked_moe_grouped_gemm(
    op_family: str,
    *sources: Mapping[str, Any] | None,
    const_axes: Mapping[str, int] | None = None,
) -> bool:
    """Return True when ``moe_grouped_gemm`` uses EP masked routing (EP >= 2).

    Mirrors ``forgevo_eval.eval_worker._resolve_ep_routing_mode`` and live serving
    ``runtime_hooks`` so dropped remote EP slots absent from
    ``sorted_token_ids[:num_tokens_post_padded]`` are pre-zeroed before kernel launch.
    """
    if op_family.strip().lower() != "moe_grouped_gemm":
        return False

    experts_global = 0
    experts_local = 0

    def _inspect_kv(key: str, val: Any) -> bool:
        nonlocal experts_global, experts_local
        k = key.strip().lower()
        if k in ("ep_routing", "eprouting"):
            return isinstance(val, str) and val.strip().lower() == "masked"
        if k == "ep_masked_routing":
            return val is True
        if k in ("moe_ep_size", "ep_size", "moeepsize", "epsize"):
            return _read_positive_int(val) > 1
        if k == "num_experts_global":
            g = _read_positive_int(val)
            if g > 0:
                experts_global = max(experts_global, g)
        elif k == "num_experts_local":
            loc = _read_positive_int(val)
            if loc > 0:
                experts_local = max(experts_local, loc)
        return False

    def _inspect_mapping(mapping: Mapping[str, Any]) -> bool:
        return any(isinstance(k, str) and _inspect_kv(k, v) for k, v in mapping.items())

    def _inspect_source(src: Mapping[str, Any], depth: int = 0) -> bool:
        if depth > 2:
            return False
        if _inspect_mapping(src):
            return True
        for sub_key in ("constants", "constAxes", "const_axes", "attrs"):
            sub = src.get(sub_key)
            if isinstance(sub, Mapping) and _inspect_mapping(sub):
                return True
        raw_axes = src.get("axes")
        if isinstance(raw_axes, Mapping):
            for k, spec in raw_axes.items():
                if not isinstance(k, str):
                    continue
                if isinstance(spec, Mapping):
                    if str(
                        spec.get("type") or ""
                    ).strip().lower() == "const" and _inspect_kv(k, spec.get("value")):
                        return True
                elif _inspect_kv(k, spec):
                    return True
        raw_scalars = src.get("scalars")
        if isinstance(raw_scalars, Mapping):
            if _inspect_mapping(raw_scalars):
                return True
        elif isinstance(raw_scalars, (list, tuple)):
            for sc in raw_scalars:
                if isinstance(sc, Mapping):
                    nm = sc.get("name")
                    if isinstance(nm, str) and _inspect_kv(nm, sc.get("value")):
                        return True
        for nested_key in ("spec", "captureUnit", "capture_unit"):
            nested = src.get(nested_key)
            if isinstance(nested, Mapping) and _inspect_source(nested, depth + 1):
                return True
        return False

    if isinstance(const_axes, Mapping) and _inspect_mapping(const_axes):
        return True
    for src in sources:
        if isinstance(src, Mapping) and _inspect_source(src):
            return True
    return experts_global > experts_local > 0


def _parse_gpu_device(tensor: Any, op_label: str) -> tuple[str, int]:
    """Require a GPU device (cuda/hip) and return normalized ``(device_type, device_index)``."""
    dev = getattr(tensor, "device", None)
    if dev is None:
        raise _DeviceAotShapeMismatch(f"{op_label}: tensor is missing .device")
    if isinstance(dev, str):
        dev_s = dev.strip().lower()
        if ":" in dev_s:
            dev_type, raw_idx = dev_s.split(":", 1)
            if dev_type not in ("cuda", "hip"):
                raise _DeviceAotShapeMismatch(
                    f"{op_label}: tensor must reside on a GPU device, got {dev!r}"
                )
            try:
                dev_idx = int(raw_idx)
            except ValueError as exc:
                raise _DeviceAotShapeMismatch(
                    f"{op_label}: invalid GPU device index in {dev!r}"
                ) from exc
            if dev_idx < 0:
                raise _DeviceAotShapeMismatch(
                    f"{op_label}: negative GPU device index in {dev!r}"
                )
            return dev_type, dev_idx
        if dev_s in ("cuda", "hip"):
            return dev_s, 0
        raise _DeviceAotShapeMismatch(
            f"{op_label}: tensor must reside on a GPU device, got {dev!r}"
        )
    dev_type = str(getattr(dev, "type", "") or "").strip().lower()
    if dev_type not in ("cuda", "hip"):
        raise _DeviceAotShapeMismatch(
            f"{op_label}: tensor must reside on a GPU device, got {dev!r}"
        )
    raw_idx_obj = getattr(dev, "index", None)
    if raw_idx_obj is None:
        return dev_type, 0
    if (
        isinstance(raw_idx_obj, bool)
        or not isinstance(raw_idx_obj, int)
        or raw_idx_obj < 0
    ):
        raise _DeviceAotShapeMismatch(
            f"{op_label}: invalid GPU device index {raw_idx_obj!r}"
        )
    return dev_type, raw_idx_obj


def _require_strictly_contiguous_tensor(
    tensor: Any, shape: tuple[int, ...], *, op_label: str, tensor_name: str
) -> None:
    stride_fn = getattr(tensor, "stride", None)
    if callable(stride_fn):
        try:
            strides = tuple(int(s) for s in stride_fn())
        except Exception as exc:
            raise _DeviceAotShapeMismatch(
                f"{op_label}: unable to read strides for {tensor_name}"
            ) from exc
        if not is_strictly_contiguous(shape, strides):
            raise _DeviceAotShapeMismatch(
                f"{op_label}: {tensor_name} shape={shape} strides={strides} is not strictly contiguous"
            )
        return
    is_contig_fn = getattr(tensor, "is_contiguous", None)
    if not callable(is_contig_fn) or not bool(is_contig_fn()):
        raise _DeviceAotShapeMismatch(
            f"{op_label}: {tensor_name} is not strictly contiguous"
        )


def _validate_inplace_norm_tensors(
    x: Any,
    paired: Any,
    weight: Any,
    *,
    expected_hidden_size: int | None,
    op_label: str,
    paired_label: str,
) -> tuple[tuple[int, int], int]:
    """Validate 2D rank, cross-tensor shapes, matching GPU device, and strict contiguity."""
    if x is None or paired is None or weight is None:
        raise _DeviceAotShapeMismatch(
            f"{op_label}: requires non-None x, {paired_label}, weight"
        )
    x_shape = _tensor_shape_tuple(x)
    p_shape = _tensor_shape_tuple(paired)
    w_shape = _tensor_shape_tuple(weight)
    if x_shape is None or len(x_shape) != 2 or x_shape[0] < 0 or x_shape[1] <= 0:
        raise _DeviceAotShapeMismatch(
            f"{op_label}: x must be a 2D tensor with positive hidden dim, got shape={x_shape}"
        )
    if p_shape != x_shape:
        raise _DeviceAotShapeMismatch(
            f"{op_label}: {paired_label} shape={p_shape} does not match x shape={x_shape}"
        )
    if w_shape != (x_shape[1],):
        raise _DeviceAotShapeMismatch(
            f"{op_label}: weight shape={w_shape} does not match expected ({x_shape[1]},)"
        )
    if (
        expected_hidden_size is not None
        and expected_hidden_size > 0
        and x_shape[1] != expected_hidden_size
    ):
        raise _DeviceAotShapeMismatch(
            f"{op_label}: hidden_size={x_shape[1]} does not match const_axes hidden_size={expected_hidden_size}"
        )

    x_dev = _parse_gpu_device(x, op_label)
    p_dev = _parse_gpu_device(paired, op_label)
    w_dev = _parse_gpu_device(weight, op_label)
    if x_dev != p_dev or x_dev != w_dev:
        raise _DeviceAotShapeMismatch(
            f"{op_label}: tensor device mismatch x={x_dev}, {paired_label}={p_dev}, weight={w_dev}"
        )

    _require_strictly_contiguous_tensor(x, x_shape, op_label=op_label, tensor_name="x")
    _require_strictly_contiguous_tensor(
        paired, p_shape, op_label=op_label, tensor_name=paired_label
    )
    _require_strictly_contiguous_tensor(
        weight, w_shape, op_label=op_label, tensor_name="weight"
    )
    return (x_shape[0], x_shape[1]), x_dev[1]


@dataclass
class DispatchPathCounters:
    """Lightweight monotonic per-key fast/slow dispatch path counters."""

    fast_path_hits: int = 0
    slow_path_bind_triggers: int = 0

    def to_dict(self) -> dict[str, int]:
        return {
            "fast_path_hits": int(self.fast_path_hits),
            "slow_path_bind_triggers": int(self.slow_path_bind_triggers),
        }


@dataclass(frozen=True)
class DeviceAotKernelOverride(LoadedKernelOverride):
    """Verified pure-device AOT kernel override backed by ``DeviceLauncher``."""

    artifact_format: str = ARTIFACT_FORMAT_DEVICE_AOT
    device_binary_path: Path | None = None
    launch_table_path: Path | None = None
    launch_table: LaunchTable | None = None
    source_dsl: str = ""
    max_workspace_bytes: int = 0
    min_driver_version: str = ""
    toolkit_version: str = ""
    max_workspace_cap: int = DEFAULT_MAX_KERNEL_WORKSPACE_BYTES
    output_shape_specs: tuple[tuple[int | str, ...], ...] = ()
    ep_masked_zero_output: bool = False
    launch_contract: DeviceAotLaunchContract | None = None
    _path_counters: DispatchPathCounters = field(
        default_factory=DispatchPathCounters,
        compare=False,
        repr=False,
        hash=False,
    )

    @property
    def fast_path_hits(self) -> int:
        return int(self._path_counters.fast_path_hits)

    @property
    def slow_path_bind_triggers(self) -> int:
        return int(self._path_counters.slow_path_bind_triggers)

    def create_launcher(
        self,
        *,
        backend: DriverBackend | None = None,
        torch_module: Any | None = None,
        workspace_allocator: Callable[[int, int], tuple[Any, int]] | None = None,
    ) -> DeviceLauncher:
        if self.launch_table is None or self.device_binary_path is None:
            raise ValueError(
                f"Incomplete DeviceAotKernelOverride for {self.local_kernel_key}"
            )
        return DeviceLauncher(
            self.launch_table,
            binary_path=self.device_binary_path,
            backend=backend,
            workspace_allocator=workspace_allocator,
            max_workspace_cap=self.max_workspace_cap,
            torch_module=torch_module,
        )

    def load_callable(
        self,
        *,
        backend: DriverBackend | None = None,
        torch_module: Any | None = None,
        workspace_allocator: Callable[[int, int], tuple[Any, int]] | None = None,
    ) -> Callable[..., Any]:
        """Build a typed callable dispatching through the trusted ``DeviceLauncher``."""
        if self.launch_table is None:
            raise ValueError(
                f"DeviceAotKernelOverride missing launch_table for {self.local_kernel_key}"
            )
        launcher = self.create_launcher(
            backend=backend,
            torch_module=torch_module,
            workspace_allocator=workspace_allocator,
        )
        abi = self.launch_table.abi_binding
        in_names = [b.name for b in abi.inputs]
        scalar_names = [s.name for s in abi.scalars]
        op_family = self.op_family

        sig_params: list[inspect.Parameter] = []
        for tb in abi.inputs:
            default = None if tb.role == "optional_tensor" else inspect.Parameter.empty
            sig_params.append(
                inspect.Parameter(
                    tb.name,
                    inspect.Parameter.POSITIONAL_OR_KEYWORD,
                    default=default,
                )
            )
        for sc in abi.scalars:
            default_val: Any = 1e-6 if sc.name == "eps" else 0
            sig_params.append(
                inspect.Parameter(
                    sc.name,
                    inspect.Parameter.POSITIONAL_OR_KEYWORD,
                    default=default_val,
                )
            )
        # Support optional explicit destination-passing output tensors.
        out_kw_names = [o.name for o in abi.outputs if o.alias_of is None]
        out_kw_name_set = frozenset(
            oname
            for oname in out_kw_names
            if oname not in in_names and oname not in scalar_names
        )
        for oname in out_kw_names:
            if oname not in in_names and oname not in scalar_names:
                sig_params.append(
                    inspect.Parameter(
                        oname,
                        inspect.Parameter.KEYWORD_ONLY,
                        default=None,
                    )
                )
        adapter_sig = inspect.Signature(sig_params)

        n_inputs = len(in_names)
        n_scalars = len(abi.scalars)
        scalar_specs = tuple(
            (sc.name, sc.kind in ("f32", "f64"), 1e-6 if sc.name == "eps" else 0)
            for sc in abi.scalars
        )
        has_alias_of_output = any(ob.alias_of is not None for ob in abi.outputs)
        has_simple_outputs = all(
            ob.alias_of is None and ob.role != "optional_tensor" for ob in abi.outputs
        )
        path_counters = self._path_counters
        # Per-(bucket_idx, dev_id) bitwise-verified alias cache: absent=unchecked, True=safe, False=unsafe.
        alias_residual_state: dict[tuple[int, int], bool] = {}
        launch_table = self.launch_table
        bucket_axis_name = launch_table.buckets[0].axis
        out_shape_specs = self.output_shape_specs
        const_axes_map = self.const_axes
        in_name_set = {name.strip().lower() for name in in_names}
        has_padded_block_routing = {
            "sorted_token_ids",
            "num_tokens_post_padded",
        }.issubset(in_name_set)
        if self.launch_contract is not None:
            validated_contract = validate_device_aot_launch_contract(
                self.launch_contract,
                abi_outputs=abi.outputs,
            )
            prezero_output_indices = validated_contract.prezero_output_indices
            if validated_contract.output_shape_specs:
                merged_specs: list[tuple[int | str, ...]] = []
                n_specs = max(
                    len(validated_contract.output_shape_specs), len(out_shape_specs)
                )
                for spec_idx in range(n_specs):
                    c_spec = (
                        validated_contract.output_shape_specs[spec_idx]
                        if spec_idx < len(validated_contract.output_shape_specs)
                        else ()
                    )
                    b_spec = (
                        out_shape_specs[spec_idx]
                        if spec_idx < len(out_shape_specs)
                        else ()
                    )
                    merged_specs.append(c_spec or b_spec)
                out_shape_specs = tuple(merged_specs)
        else:
            prezero_output_indices = (
                (0,)
                if (
                    bool(self.ep_masked_zero_output)
                    and op_family == "moe_grouped_gemm"
                    and has_padded_block_routing
                    and bool(abi.outputs)
                    and abi.outputs[0].alias_of is None
                )
                else ()
            )
        can_alias_fused_residual = (
            op_family == "fused_add_rmsnorm"
            and len(abi.outputs) == 2
            and abi.outputs[1].alias_of is None
            and abi.outputs[1].role != "optional_tensor"
            and n_inputs >= 2
            and 1 not in prezero_output_indices
        )
        fast_launch_fresh = (
            launcher.build_fast_positional_launcher(
                n_inputs, len(abi.outputs), fresh_outputs=True
            )
            if has_simple_outputs
            else None
        )
        fast_launch_residual_alias = (
            launcher.build_fast_positional_launcher(
                n_inputs,
                len(abi.outputs),
                verified_aliases={1: 1},
                fresh_outputs=True,
            )
            if (has_simple_outputs and can_alias_fused_residual)
            else None
        )

        def _resolve_alias_bucket_index(
            in_tensors: list[Any],
            scalar_vals: dict[str, int | float],
        ) -> int | None:
            if bucket_axis_name in scalar_vals:
                eff_axis = int(scalar_vals[bucket_axis_name])
            else:
                first_shape = _tensor_shape_tuple(in_tensors[0])
                if not first_shape:
                    return None
                eff_axis = int(first_shape[0])
            return launch_table.select_bucket_index(eff_axis)

        def _verify_residual_alias_once(
            in_tensors: list[Any],
            scalar_vals: dict[str, int | float],
            primary: Any,
            dev_id: int,
            state_key: tuple[int, int],
        ) -> bool:
            clone_x = getattr(in_tensors[0], "clone", None)
            clone_r = getattr(in_tensors[1], "clone", None)
            if not (callable(clone_x) and callable(clone_r)):
                alias_residual_state[state_key] = False
                return False
            try:
                probe_x = clone_x()
                probe_res_sep = clone_r()
                probe_res_alias = clone_r()
                sep_out0 = _allocate_device_aot_output(
                    op_family,
                    primary,
                    abi.outputs[0].dtype,
                    scalars=scalar_vals,
                    torch_mod=torch_module,
                    output_name=abi.outputs[0].name,
                    in_tensors=in_tensors,
                    output_shape_spec=(
                        out_shape_specs[0] if len(out_shape_specs) > 0 else None
                    ),
                    const_axes=const_axes_map,
                )
                sep_out1 = _allocate_device_aot_output(
                    op_family,
                    primary,
                    abi.outputs[1].dtype,
                    scalars=scalar_vals,
                    torch_mod=torch_module,
                    output_name=abi.outputs[1].name,
                    in_tensors=in_tensors,
                    output_shape_spec=(
                        out_shape_specs[1] if len(out_shape_specs) > 1 else None
                    ),
                    const_axes=const_axes_map,
                )
                alias_out0 = _allocate_device_aot_output(
                    op_family,
                    primary,
                    abi.outputs[0].dtype,
                    scalars=scalar_vals,
                    torch_mod=torch_module,
                    output_name=abi.outputs[0].name,
                    in_tensors=in_tensors,
                    output_shape_spec=(
                        out_shape_specs[0] if len(out_shape_specs) > 0 else None
                    ),
                    const_axes=const_axes_map,
                )
                if 0 in prezero_output_indices:
                    _zero_tensor_inplace(sep_out0)
                    _zero_tensor_inplace(alias_out0)
                rest = in_tensors[2:]
                r_sep = launcher.launch_tensors(
                    [probe_x, probe_res_sep, *rest],
                    [sep_out0, sep_out1],
                    scalar_vals,
                    device_id=dev_id,
                    in_graph_capture=False,
                    fresh_outputs=True,
                )
                r_alias = launcher.launch_tensors(
                    [probe_x, probe_res_alias, *rest],
                    [alias_out0, probe_res_alias],
                    scalar_vals,
                    device_id=dev_id,
                    in_graph_capture=False,
                    fresh_outputs=False,
                    verified_aliases={1: 1},
                )
                if r_sep.noop or r_alias.noop:
                    alias_residual_state[state_key] = False
                    return False
                safe = (
                    r_sep.ok
                    and r_alias.ok
                    and _tensors_bitwise_equal(sep_out0, alias_out0, torch_module)
                    and _tensors_bitwise_equal(sep_out1, probe_res_alias, torch_module)
                )
            except Exception:
                safe = False
            alias_residual_state[state_key] = safe
            return safe

        def _device_aot_dispatch(*args: Any, **kwargs: Any) -> Any:
            fresh_outs = False
            caller_supplied_out_indices: set[int] = set()
            verified_aliases: dict[int, int] | None = None
            capturing, _ = _is_stream_capturing(torch_module)
            fast_kwargs_ok = not kwargs or all(
                k in out_kw_name_set and v is None for k, v in kwargs.items()
            )
            used_fast_path = False
            use_residual_alias = False
            fast_scalar_args: list[int | float] = []
            if (
                fast_kwargs_ok
                and (
                    n_inputs <= len(args) <= n_inputs + n_scalars
                    or (
                        n_scalars == 0
                        and len(args) == n_inputs + 1
                        and isinstance(args[-1], (int, float))
                    )
                )
                and has_simple_outputs
            ):
                used_fast_path = True
                path_counters.fast_path_hits += 1
                in_tensors = list(args[:n_inputs])
                scalar_vals: dict[str, int | float] = {}
                for idx, (sname, is_float, default_v) in enumerate(scalar_specs):
                    raw_v = (
                        args[n_inputs + idx]
                        if (n_inputs + idx) < len(args)
                        else default_v
                    )
                    coerced: int | float = float(raw_v) if is_float else int(raw_v)
                    scalar_vals[sname] = coerced
                    fast_scalar_args.append(coerced)
                primary = next((t for t in in_tensors if t is not None), None)
                dev_id = 0
                if primary is not None:
                    dev_obj = getattr(primary, "device", None)
                    dev_idx = getattr(dev_obj, "index", None)
                    if isinstance(dev_idx, int) and dev_idx >= 0:
                        dev_id = dev_idx

                if can_alias_fused_residual and _can_alias_fused_add_residual(
                    in_tensors[0], in_tensors[1], abi.outputs[1], torch_module
                ):
                    if launch_table.inplace_aliasing_certified:
                        use_residual_alias = True
                    else:
                        bucket_idx = _resolve_alias_bucket_index(
                            in_tensors, scalar_vals
                        )
                        if bucket_idx is not None:
                            state_key = (bucket_idx, dev_id)
                            cached_alias = alias_residual_state.get(state_key)
                            if cached_alias is True:
                                use_residual_alias = True
                            elif (
                                cached_alias is None
                                and not capturing
                                and not _is_torch_compiling()
                            ):
                                use_residual_alias = _verify_residual_alias_once(
                                    in_tensors, scalar_vals, primary, dev_id, state_key
                                )

                if use_residual_alias:
                    out0 = _allocate_device_aot_output(
                        op_family,
                        primary,
                        abi.outputs[0].dtype,
                        scalars=scalar_vals,
                        torch_mod=torch_module,
                        output_name=abi.outputs[0].name,
                        in_tensors=in_tensors,
                        output_shape_spec=(
                            out_shape_specs[0] if out_shape_specs else None
                        ),
                        const_axes=const_axes_map,
                    )
                    out_tensors = [out0, in_tensors[1]]
                    verified_aliases = {1: 1}
                    fresh_outs = True
                else:
                    out_tensors = [
                        _allocate_device_aot_output(
                            op_family,
                            primary,
                            ob.dtype,
                            scalars=scalar_vals,
                            torch_mod=torch_module,
                            output_name=ob.name,
                            in_tensors=in_tensors,
                            output_shape_spec=(
                                out_shape_specs[out_idx]
                                if out_idx < len(out_shape_specs)
                                else None
                            ),
                            const_axes=const_axes_map,
                        )
                        for out_idx, ob in enumerate(abi.outputs)
                    ]
                    fresh_outs = True
            else:
                path_counters.slow_path_bind_triggers += 1
                bound = adapter_sig.bind(*args, **kwargs)
                bound.apply_defaults()
                in_tensors = [bound.arguments[name] for name in in_names]
                scalar_vals = {}
                for sname, is_float, _ in scalar_specs:
                    raw_v = bound.arguments[sname]
                    scalar_vals[sname] = float(raw_v) if is_float else int(raw_v)

                primary = next((t for t in in_tensors if t is not None), None)
                dev_id = 0
                if primary is not None:
                    dev_obj = getattr(primary, "device", None)
                    dev_idx = getattr(dev_obj, "index", None)
                    if isinstance(dev_idx, int) and dev_idx >= 0:
                        dev_id = dev_idx
                out_tensors = []
                for out_idx, ob in enumerate(abi.outputs):
                    if ob.alias_of is not None:
                        out_tensors.append(in_tensors[ob.alias_of])
                    elif (
                        ob.name in bound.arguments
                        and bound.arguments[ob.name] is not None
                    ):
                        caller_supplied_out_indices.add(out_idx)
                        out_tensors.append(bound.arguments[ob.name])
                    elif ob.role == "optional_tensor":
                        out_tensors.append(None)
                    else:
                        out_tensors.append(
                            _allocate_device_aot_output(
                                op_family,
                                primary,
                                ob.dtype,
                                scalars=scalar_vals,
                                torch_mod=torch_module,
                                output_name=ob.name,
                                in_tensors=in_tensors,
                                output_shape_spec=(
                                    out_shape_specs[out_idx]
                                    if out_idx < len(out_shape_specs)
                                    else None
                                ),
                                const_axes=const_axes_map,
                            )
                        )
                fresh_outs = not caller_supplied_out_indices and not has_alias_of_output

            if prezero_output_indices:
                if caller_supplied_out_indices:
                    for prezero_idx in prezero_output_indices:
                        if (
                            prezero_idx in caller_supplied_out_indices
                            and prezero_idx < len(out_tensors)
                            and out_tensors[prezero_idx] is not None
                            and _tensor_overlaps_any_input(
                                out_tensors[prezero_idx], in_tensors
                            )
                        ):
                            raise _DeviceAotRuntimeFallback(
                                f"Refusing to pre-zero output {prezero_idx} overlapping an input tensor"
                            )
                    if (
                        any(
                            idx in caller_supplied_out_indices
                            for idx in prezero_output_indices
                        )
                        and _resolve_alias_bucket_index(in_tensors, scalar_vals) is None
                    ):
                        raise _DeviceAotShapeMismatch(
                            "device_aot bucket mismatch before pre-zeroing caller-supplied output"
                        )
                for prezero_idx in prezero_output_indices:
                    if (
                        prezero_idx < len(out_tensors)
                        and out_tensors[prezero_idx] is not None
                    ):
                        _zero_tensor_inplace(out_tensors[prezero_idx])

            if used_fast_path and fast_launch_fresh is not None:
                target_fast = (
                    fast_launch_residual_alias
                    if (use_residual_alias and fast_launch_residual_alias is not None)
                    else fast_launch_fresh
                )
                res = target_fast(
                    *in_tensors,
                    *out_tensors,
                    *fast_scalar_args,
                    device_id=dev_id,
                    in_graph_capture=capturing,
                )
            else:
                res = launcher.launch_tensors(
                    in_tensors,
                    out_tensors,
                    scalar_vals,
                    device_id=dev_id,
                    in_graph_capture=capturing,
                    fresh_outputs=fresh_outs,
                    verified_aliases=verified_aliases,
                )
            if not res.ok:
                if res.reason == "shape_mismatches":
                    raise _DeviceAotShapeMismatch(
                        res.detail or "device_aot predicate or shape mismatch"
                    )
                raise _DeviceAotRuntimeFallback(
                    res.detail
                    or f"device_aot runtime fallback (status={res.driver_status})"
                )
            if len(out_tensors) == 1:
                return out_tensors[0]
            return tuple(out_tensors)

        _device_aot_dispatch.__signature__ = adapter_sig  # type: ignore[attr-defined]
        _device_aot_dispatch._gpustack_device_launcher = launcher  # type: ignore[attr-defined]
        _device_aot_dispatch._gpustack_device_aot_op_family = op_family  # type: ignore[attr-defined]
        _device_aot_dispatch.__forgevo_is_device_aot__ = True  # type: ignore[attr-defined]
        _device_aot_dispatch._gpustack_alias_residual_state = alias_residual_state  # type: ignore[attr-defined]
        _device_aot_dispatch._gpustack_path_counters = path_counters  # type: ignore[attr-defined]
        return _device_aot_dispatch

    def load_inplace_callable(
        self,
        *,
        backend: DriverBackend | None = None,
        torch_module: Any | None = None,
        workspace_allocator: Callable[[int, int], tuple[Any, int]] | None = None,
    ) -> Callable[..., None] | None:
        """Build a zero-allocation in-place / destination-passing fast positional callable.

        Supported operator families:
        - ``fused_add_rmsnorm`` (3 inputs ``x, residual, weight``, 2 outputs ``y, residual_out``):
          certifies ``(0->0, 1->1)`` bitwise in-place safety once per ``(bucket_idx, dev_id)``
          (or trusts ``launch_table.inplace_aliasing_certified``) and returns
          ``_launch_inplace(x, residual, weight, eps=1e-6) -> None``.
        - ``rmsnorm`` (2 inputs ``x, weight``, 1 output ``y``):
          returns destination-passing ``_launch_inplace(out, x, weight, eps=1e-6) -> None``
          writing into caller-supplied ``out`` (verifying non-overlap with ``x`` unless
          ``(0->0)`` aliasing is certified).

        Returns ``None`` cleanly for unsupported op families or incompatible ABIs.
        """
        if self.launch_table is None or self.device_binary_path is None:
            return None
        op_family = self.op_family.strip().lower()
        if op_family not in ("fused_add_rmsnorm", "rmsnorm"):
            return None

        launch_table = self.launch_table
        abi = launch_table.abi_binding
        if len(abi.scalars) > 1:
            return None
        if self.launch_contract is not None:
            validated_contract = validate_device_aot_launch_contract(
                self.launch_contract,
                abi_outputs=abi.outputs,
            )
            prezero_output_indices = validated_contract.prezero_output_indices
        else:
            prezero_output_indices = ()

        has_scalar = len(abi.scalars) == 1
        scalar_name = abi.scalars[0].name if has_scalar else ""
        scalar_is_float = abi.scalars[0].kind in ("f32", "f64") if has_scalar else True
        bucket_axis_name = launch_table.buckets[0].axis
        out_shape_specs = self.output_shape_specs
        const_axes_map = self.const_axes
        raw_hidden_axis = const_axes_map.get("hidden_size")
        expected_hidden_size = (
            int(raw_hidden_axis)
            if isinstance(raw_hidden_axis, int)
            and not isinstance(raw_hidden_axis, bool)
            and raw_hidden_axis > 0
            else None
        )
        path_counters = self._path_counters

        if op_family == "fused_add_rmsnorm":
            if (
                len(abi.inputs) != 3
                or len(abi.outputs) != 2
                or abi.outputs[0].role == "optional_tensor"
                or abi.outputs[1].role == "optional_tensor"
                or abi.outputs[0].alias_of not in (None, 0)
                or abi.outputs[1].alias_of not in (None, 1)
                or 0 in prezero_output_indices
                or 1 in prezero_output_indices
            ):
                return None

            launcher = self.create_launcher(
                backend=backend,
                torch_module=torch_module,
                workspace_allocator=workspace_allocator,
            )
            fast_launch = launcher.build_fast_positional_launcher(
                3, 2, verified_aliases={0: 0, 1: 1}, fresh_outputs=False
            )
            pre_certified = bool(
                launch_table.inplace_aliasing_certified
                or (abi.outputs[0].alias_of == 0 and abi.outputs[1].alias_of == 1)
            )
            inplace_alias_state: dict[tuple[int, int], bool] = {}

            def _verify_fused_add_inplace_once(
                x: Any,
                residual: Any,
                weight: Any,
                eps: float,
                dev_id: int,
                state_key: tuple[int, int],
            ) -> bool:
                clone_x = getattr(x, "clone", None)
                clone_r = getattr(residual, "clone", None)
                if not (callable(clone_x) and callable(clone_r)):
                    inplace_alias_state[state_key] = False
                    return False
                try:
                    probe_x_sep = clone_x()
                    probe_r_sep = clone_r()
                    probe_x_inp = clone_x()
                    probe_r_inp = clone_r()
                    sc_val: int | float = float(eps) if scalar_is_float else int(eps)
                    sc_dict: dict[str, int | float] = (
                        {scalar_name: sc_val} if has_scalar else {}
                    )
                    in_list = [x, residual, weight]
                    sep_out0 = _allocate_device_aot_output(
                        op_family,
                        x,
                        abi.outputs[0].dtype,
                        scalars=sc_dict,
                        torch_mod=torch_module,
                        output_name=abi.outputs[0].name,
                        in_tensors=in_list,
                        output_shape_spec=(
                            out_shape_specs[0] if len(out_shape_specs) > 0 else None
                        ),
                        const_axes=const_axes_map,
                    )
                    sep_out1 = _allocate_device_aot_output(
                        op_family,
                        x,
                        abi.outputs[1].dtype,
                        scalars=sc_dict,
                        torch_mod=torch_module,
                        output_name=abi.outputs[1].name,
                        in_tensors=in_list,
                        output_shape_spec=(
                            out_shape_specs[1] if len(out_shape_specs) > 1 else None
                        ),
                        const_axes=const_axes_map,
                    )
                    r_sep = launcher.launch_tensors(
                        [probe_x_sep, probe_r_sep, weight],
                        [sep_out0, sep_out1],
                        sc_dict,
                        device_id=dev_id,
                        in_graph_capture=False,
                        fresh_outputs=True,
                    )
                    if has_scalar:
                        r_inp = fast_launch(
                            probe_x_inp,
                            probe_r_inp,
                            weight,
                            probe_x_inp,
                            probe_r_inp,
                            sc_val,
                            device_id=dev_id,
                            in_graph_capture=False,
                        )
                    else:
                        r_inp = fast_launch(
                            probe_x_inp,
                            probe_r_inp,
                            weight,
                            probe_x_inp,
                            probe_r_inp,
                            device_id=dev_id,
                            in_graph_capture=False,
                        )
                    if r_sep.noop or r_inp.noop:
                        inplace_alias_state[state_key] = False
                        return False
                    safe = (
                        r_sep.ok
                        and r_inp.ok
                        and _tensors_bitwise_equal(sep_out0, probe_x_inp, torch_module)
                        and _tensors_bitwise_equal(sep_out1, probe_r_inp, torch_module)
                    )
                except Exception:
                    safe = False
                inplace_alias_state[state_key] = safe
                return safe

            def _launch_fused_add_inplace(
                x: Any, residual: Any, weight: Any, eps: float = 1e-6
            ) -> None:
                x_shape, dev_id = _validate_inplace_norm_tensors(
                    x,
                    residual,
                    weight,
                    expected_hidden_size=expected_hidden_size,
                    op_label="fused_add_rmsnorm in-place",
                    paired_label="residual",
                )
                if x is residual or x is weight or residual is weight:
                    raise _DeviceAotShapeMismatch(
                        "fused_add_rmsnorm in-place inputs must be distinct tensors"
                    )
                capturing, _ = _is_stream_capturing(torch_module)

                if not pre_certified:
                    bucket_idx = launch_table.select_bucket_index(x_shape[0])
                    if bucket_idx is None:
                        raise _DeviceAotShapeMismatch(
                            f"LAUNCH_NO_BUCKET: no bucket matches {bucket_axis_name}={x_shape[0]}"
                        )
                    state_key = (bucket_idx, dev_id)
                    cached = inplace_alias_state.get(state_key)
                    if cached is False:
                        raise _DeviceAotRuntimeFallback(
                            "fused_add_rmsnorm (0->0, 1->1) in-place aliasing probe failed"
                        )
                    if cached is None:
                        if capturing or _is_torch_compiling():
                            raise _DeviceAotRuntimeFallback(
                                "Cannot run fused_add_rmsnorm in-place aliasing probe during capture/compile"
                            )
                        if not _verify_fused_add_inplace_once(
                            x, residual, weight, eps, dev_id, state_key
                        ):
                            raise _DeviceAotRuntimeFallback(
                                "fused_add_rmsnorm (0->0, 1->1) in-place aliasing probe failed"
                            )

                if has_scalar:
                    sc_val: int | float = float(eps) if scalar_is_float else int(eps)
                    res = fast_launch(
                        x,
                        residual,
                        weight,
                        x,
                        residual,
                        sc_val,
                        device_id=dev_id,
                        in_graph_capture=capturing,
                    )
                else:
                    res = fast_launch(
                        x,
                        residual,
                        weight,
                        x,
                        residual,
                        device_id=dev_id,
                        in_graph_capture=capturing,
                    )
                if not res.ok:
                    if res.reason == "shape_mismatches":
                        raise _DeviceAotShapeMismatch(
                            res.detail or "fused_add_rmsnorm in-place shape mismatch"
                        )
                    raise _DeviceAotRuntimeFallback(
                        res.detail
                        or f"fused_add_rmsnorm in-place runtime fallback (status={res.driver_status})"
                    )
                path_counters.fast_path_hits += 1

            _launch_fused_add_inplace._gpustack_device_launcher = launcher  # type: ignore[attr-defined]
            _launch_fused_add_inplace._gpustack_device_aot_op_family = op_family  # type: ignore[attr-defined]
            _launch_fused_add_inplace.__forgevo_is_device_aot__ = True  # type: ignore[attr-defined]
            _launch_fused_add_inplace._gpustack_inplace_alias_state = (  # type: ignore[attr-defined]
                inplace_alias_state
            )
            _launch_fused_add_inplace._gpustack_path_counters = path_counters  # type: ignore[attr-defined]
            return _launch_fused_add_inplace

        # rmsnorm: destination-passing _launch_inplace(out, x, weight, eps=1e-6) -> None
        if (
            len(abi.inputs) != 2
            or len(abi.outputs) != 1
            or abi.outputs[0].role == "optional_tensor"
            or abi.outputs[0].alias_of not in (None, 0)
            or 0 in prezero_output_indices
        ):
            return None

        launcher = self.create_launcher(
            backend=backend,
            torch_module=torch_module,
            workspace_allocator=workspace_allocator,
        )
        fast_launch_disjoint = launcher.build_fast_positional_launcher(
            2, 1, verified_aliases=None, fresh_outputs=False
        )
        fast_launch_alias = launcher.build_fast_positional_launcher(
            2, 1, verified_aliases={0: 0}, fresh_outputs=False
        )
        pre_certified = bool(
            launch_table.inplace_aliasing_certified or abi.outputs[0].alias_of == 0
        )
        rmsnorm_alias_state: dict[tuple[int, int], bool] = {}

        def _verify_rmsnorm_inplace_once(
            x: Any,
            weight: Any,
            eps: float,
            dev_id: int,
            state_key: tuple[int, int],
        ) -> bool:
            clone_x = getattr(x, "clone", None)
            if not callable(clone_x):
                rmsnorm_alias_state[state_key] = False
                return False
            try:
                probe_x_sep = clone_x()
                probe_x_inp = clone_x()
                sc_val: int | float = float(eps) if scalar_is_float else int(eps)
                sc_dict: dict[str, int | float] = (
                    {scalar_name: sc_val} if has_scalar else {}
                )
                sep_out = _allocate_device_aot_output(
                    op_family,
                    x,
                    abi.outputs[0].dtype,
                    scalars=sc_dict,
                    torch_mod=torch_module,
                    output_name=abi.outputs[0].name,
                    in_tensors=[x, weight],
                    output_shape_spec=(
                        out_shape_specs[0] if len(out_shape_specs) > 0 else None
                    ),
                    const_axes=const_axes_map,
                )
                r_sep = launcher.launch_tensors(
                    [probe_x_sep, weight],
                    [sep_out],
                    sc_dict,
                    device_id=dev_id,
                    in_graph_capture=False,
                    fresh_outputs=True,
                )
                if has_scalar:
                    r_inp = fast_launch_alias(
                        probe_x_inp,
                        weight,
                        probe_x_inp,
                        sc_val,
                        device_id=dev_id,
                        in_graph_capture=False,
                    )
                else:
                    r_inp = fast_launch_alias(
                        probe_x_inp,
                        weight,
                        probe_x_inp,
                        device_id=dev_id,
                        in_graph_capture=False,
                    )
                if r_sep.noop or r_inp.noop:
                    rmsnorm_alias_state[state_key] = False
                    return False
                safe = (
                    r_sep.ok
                    and r_inp.ok
                    and _tensors_bitwise_equal(sep_out, probe_x_inp, torch_module)
                )
            except Exception:
                safe = False
            rmsnorm_alias_state[state_key] = safe
            return safe

        def _launch_rmsnorm_inplace(
            out: Any, x: Any, weight: Any, eps: float = 1e-6
        ) -> None:
            x_shape, dev_id = _validate_inplace_norm_tensors(
                x,
                out,
                weight,
                expected_hidden_size=expected_hidden_size,
                op_label="rmsnorm destination-passing",
                paired_label="out",
            )
            capturing, _ = _is_stream_capturing(torch_module)

            out_aliases_x = out is x
            if not out_aliases_x:
                out_ptr_fn = getattr(out, "data_ptr", None)
                x_ptr_fn = getattr(x, "data_ptr", None)
                if callable(out_ptr_fn) and callable(x_ptr_fn):
                    with contextlib.suppress(Exception):
                        out_aliases_x = int(out_ptr_fn()) == int(x_ptr_fn())

            if out_aliases_x:
                if not pre_certified:
                    bucket_idx = launch_table.select_bucket_index(x_shape[0])
                    if bucket_idx is None:
                        raise _DeviceAotShapeMismatch(
                            f"LAUNCH_NO_BUCKET: no bucket matches {bucket_axis_name}={x_shape[0]}"
                        )
                    state_key = (bucket_idx, dev_id)
                    cached = rmsnorm_alias_state.get(state_key)
                    if cached is False:
                        raise _DeviceAotRuntimeFallback(
                            "rmsnorm (0->0) in-place aliasing probe failed"
                        )
                    if cached is None:
                        if capturing or _is_torch_compiling():
                            raise _DeviceAotRuntimeFallback(
                                "Cannot run rmsnorm in-place aliasing probe during capture/compile"
                            )
                        if not _verify_rmsnorm_inplace_once(
                            x, weight, eps, dev_id, state_key
                        ):
                            raise _DeviceAotRuntimeFallback(
                                "rmsnorm (0->0) in-place aliasing probe failed"
                            )
                target_launch = fast_launch_alias
            else:
                target_launch = fast_launch_disjoint

            if has_scalar:
                sc_val: int | float = float(eps) if scalar_is_float else int(eps)
                res = target_launch(
                    x,
                    weight,
                    out,
                    sc_val,
                    device_id=dev_id,
                    in_graph_capture=capturing,
                )
            else:
                res = target_launch(
                    x,
                    weight,
                    out,
                    device_id=dev_id,
                    in_graph_capture=capturing,
                )
            if not res.ok:
                if res.reason == "shape_mismatches":
                    raise _DeviceAotShapeMismatch(
                        res.detail or "rmsnorm destination-passing shape mismatch"
                    )
                raise _DeviceAotRuntimeFallback(
                    res.detail
                    or f"rmsnorm destination-passing runtime fallback (status={res.driver_status})"
                )
            path_counters.fast_path_hits += 1

        _launch_rmsnorm_inplace._gpustack_device_launcher = launcher  # type: ignore[attr-defined]
        _launch_rmsnorm_inplace._gpustack_device_aot_op_family = op_family  # type: ignore[attr-defined]
        _launch_rmsnorm_inplace.__forgevo_is_device_aot__ = True  # type: ignore[attr-defined]
        _launch_rmsnorm_inplace._gpustack_inplace_alias_state = rmsnorm_alias_state  # type: ignore[attr-defined]
        _launch_rmsnorm_inplace._gpustack_path_counters = path_counters  # type: ignore[attr-defined]
        return _launch_rmsnorm_inplace


def _read_nonneg_int_attr(obj: Any, *names: str) -> int:
    for name in names:
        val = obj.get(name) if isinstance(obj, Mapping) else getattr(obj, name, None)
        if val is not None and not isinstance(val, bool):
            with contextlib.suppress(TypeError, ValueError):
                return max(0, int(val))
    return 0


def _normalize_plugin_stats_entry(
    raw: Any,
    *,
    artifact_format: str | None = None,
) -> dict[str, int]:
    """Normalize plugin DispatchStatsHandle counters into Go's 8-field wire format."""
    applicable = _read_nonneg_int_attr(
        raw, "applicable_invocations", "applicableInvocations"
    )
    eager_hits = _read_nonneg_int_attr(raw, "eager_hits", "eagerHits")
    compiled_hits = _read_nonneg_int_attr(raw, "compiled_hits", "compiledHits")
    graph_captures = _read_nonneg_int_attr(raw, "graph_captures", "graphCaptures")
    graph_replays = _read_nonneg_int_attr(
        raw, "graph_bound_replays", "graphBoundReplays"
    )
    compile_bypasses = _read_nonneg_int_attr(raw, "compile_bypasses", "compileBypasses")
    shape_mismatches = _read_nonneg_int_attr(raw, "shape_mismatches", "shapeMismatches")
    runtime_fallbacks = _read_nonneg_int_attr(
        raw, "runtime_fallbacks", "runtimeFallbacks"
    )
    forged_exec = _read_nonneg_int_attr(raw, "forged_executions", "forgedExecutions")
    fallback_exec = _read_nonneg_int_attr(
        raw, "fallback_executions", "fallbackExecutions"
    )

    explicit_forged = eager_hits + compiled_hits + graph_replays
    if forged_exec > explicit_forged:
        unclassified = forged_exec - explicit_forged
        if artifact_format == ARTIFACT_FORMAT_PYTHON_SOURCE:
            eager_hits += unclassified
        else:
            compiled_hits += unclassified
    runtime_fallbacks = max(runtime_fallbacks, fallback_exec)
    total_forged = eager_hits + compiled_hits + graph_replays
    applicable = max(applicable, total_forged + runtime_fallbacks)
    return {
        "applicable_invocations": applicable,
        "eager_hits": eager_hits,
        "compiled_hits": compiled_hits,
        "graph_captures": graph_captures,
        "graph_bound_replays": graph_replays,
        "compile_bypasses": compile_bypasses,
        "shape_mismatches": shape_mismatches,
        "runtime_fallbacks": runtime_fallbacks,
    }


def _extract_plugin_handle_stats(
    handle: Any,
    *,
    key_artifact_formats: Mapping[str, str] | None = None,
) -> dict[str, dict[str, int]]:
    """Read per-key monotonic dispatch counters from a plugin DispatchStatsHandle."""
    if handle is None:
        return {}
    if isinstance(handle, Mapping) and handle.get("handle") is not None:
        handle = handle["handle"]
    payload: Any = handle
    for method_name in ("snapshot", "to_dict", "get_stats", "stats"):
        attr = getattr(handle, method_name, None)
        if callable(attr):
            try:
                payload = attr()
                break
            except Exception:
                return {}
        elif isinstance(attr, Mapping):
            payload = attr
            break

    formats = key_artifact_formats or {}
    out: dict[str, dict[str, int]] = {}
    if isinstance(payload, Mapping):
        for container_key in (
            "kernel_dispatch_stats",
            "kernelDispatchStats",
            "per_key",
            "perKey",
        ):
            if container_key in payload and isinstance(payload[container_key], Mapping):
                payload = payload[container_key]
                if not payload:
                    return {}
                break
        single_key = payload.get("local_kernel_key") or payload.get("localKernelKey")
        if isinstance(single_key, str) and single_key.strip():
            sk = single_key.strip()
            out[sk] = _normalize_plugin_stats_entry(
                payload, artifact_format=formats.get(sk)
            )
            return out
        for key, val in payload.items():
            if not isinstance(key, str) or not key.strip():
                continue
            if isinstance(val, Mapping) or hasattr(val, "__dict__"):
                k = key.strip()
                out[k] = _normalize_plugin_stats_entry(
                    val, artifact_format=formats.get(k)
                )
        return out

    single_key_attr = getattr(payload, "local_kernel_key", None) or getattr(
        payload, "localKernelKey", None
    )
    if isinstance(single_key_attr, str) and single_key_attr.strip():
        sk = single_key_attr.strip()
        out[sk] = _normalize_plugin_stats_entry(
            payload, artifact_format=formats.get(sk)
        )
    return out


def _compute_stats_by_format(
    stats_dict: Mapping[str, dict[str, int]],
    key_formats: Mapping[str, str],
) -> dict[str, dict[str, int]]:
    by_format: dict[str, dict[str, int]] = {}
    for key, counters in stats_dict.items():
        fmt = key_formats.get(key) or ARTIFACT_FORMAT_PYTHON_SOURCE
        if fmt in by_format:
            by_format[fmt] = _sum_stats(by_format[fmt], counters)
        else:
            by_format[fmt] = KernelKeyDispatchStats.from_dict(counters).to_dict()
    return {k: by_format[k] for k in sorted(by_format)}


_MAX_DIAGNOSTIC_DEPTH = 6
_MAX_DIAGNOSTIC_MAP_KEYS = 128
_MAX_DIAGNOSTIC_LIST_LEN = 64
_MAX_DIAGNOSTIC_STR_LEN = 1024
_MAX_DIAGNOSTIC_WARNINGS = 32
_MAX_DIAGNOSTIC_WARNING_STR_LEN = 256
_FORBIDDEN_DIAGNOSTIC_KEYS: frozenset[str] = frozenset(
    {"__proto__", "constructor", "prototype"}
)
_AVERAGED_NUMERIC_DIAGNOSTIC_KEYS: frozenset[str] = frozenset(
    {"measuredHostDispatchUs", "measured_host_dispatch_us"}
)


def _strip_diagnostic_control_chars(text: str) -> str:
    if not any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in text):
        return text
    return "".join(ch for ch in text if ord(ch) >= 0x20 and ord(ch) != 0x7F)


def _normalize_diagnostic_warnings(raw_warnings: Any) -> list[str]:
    """Normalize warnings into Go/TS wire-compatible list[str] (<= 256 chars, max 32 items)."""
    if not isinstance(raw_warnings, (list, tuple)):
        return []
    out: list[str] = []
    seen: set[str] = set()
    for item in raw_warnings:
        if len(out) >= _MAX_DIAGNOSTIC_WARNINGS:
            break
        text = ""
        if isinstance(item, str):
            text = _strip_diagnostic_control_chars(item).strip()
        elif isinstance(item, Mapping):
            code = _strip_diagnostic_control_chars(str(item.get("code") or "")).strip()
            msg = _strip_diagnostic_control_chars(
                str(item.get("message") or "")
            ).strip()
            text = f"{code}: {msg}" if code and msg else code or msg
        elif item is not None:
            text = _strip_diagnostic_control_chars(str(item)).strip()
        if not text:
            continue
        clipped = text[:_MAX_DIAGNOSTIC_WARNING_STR_LEN]
        if clipped not in seen:
            seen.add(clipped)
            out.append(clipped)
    return out


def _sanitize_diagnostic_value(value: Any, *, depth: int = 0) -> Any:
    """Convert arbitrary plugin diagnostic payload into bounded JSON-safe primitives."""
    if depth > _MAX_DIAGNOSTIC_DEPTH:
        return None
    if value is None or isinstance(value, (bool, int)):
        return value
    if isinstance(value, str):
        return _strip_diagnostic_control_chars(value)[:_MAX_DIAGNOSTIC_STR_LEN]
    if isinstance(value, float):
        return value if math.isfinite(value) else None
    if isinstance(value, Mapping):
        out: dict[str, Any] = {}
        for k, v in value.items():
            if not isinstance(k, str):
                continue
            norm_k = _strip_diagnostic_control_chars(k).strip()[
                :_MAX_DIAGNOSTIC_STR_LEN
            ]
            if not norm_k or norm_k in _FORBIDDEN_DIAGNOSTIC_KEYS:
                continue
            if len(out) >= _MAX_DIAGNOSTIC_MAP_KEYS:
                break
            if norm_k == "warnings" and isinstance(v, (list, tuple)):
                out[norm_k] = _normalize_diagnostic_warnings(v)
            else:
                out[norm_k] = _sanitize_diagnostic_value(v, depth=depth + 1)
        return out
    if isinstance(value, (list, tuple)):
        return [
            _sanitize_diagnostic_value(item, depth=depth + 1)
            for item in value[:_MAX_DIAGNOSTIC_LIST_LEN]
        ]
    return _strip_diagnostic_control_chars(str(value))[:_MAX_DIAGNOSTIC_STR_LEN]


def _invoke_plugin_diagnostics(
    plugin: Any, handle: Any, engine_ctx: Any = None
) -> dict[str, Any]:
    """Fail-open invocation of optional ForgeEnginePlugin/v1 collect_post_deploy_diagnostics."""
    if plugin is None:
        return {}
    collector = getattr(plugin, "collect_post_deploy_diagnostics", None)
    if not callable(collector):
        return {}
    try:
        try:
            raw = collector(handle, engine_ctx)
        except TypeError:
            sig = inspect.signature(collector)
            positional = [
                p
                for p in sig.parameters.values()
                if p.kind
                in (
                    inspect.Parameter.POSITIONAL_ONLY,
                    inspect.Parameter.POSITIONAL_OR_KEYWORD,
                )
            ]
            has_varargs = any(
                p.kind == inspect.Parameter.VAR_POSITIONAL
                for p in sig.parameters.values()
            )
            if not has_varargs and len(positional) == 1:
                raw = collector(handle)
            else:
                raise
        if not isinstance(raw, Mapping):
            return {}
        sanitized = _sanitize_diagnostic_value(raw)
        return sanitized if isinstance(sanitized, dict) else {}
    except Exception:
        LOGGER.debug(
            "ForgeEnginePlugin/v1 collect_post_deploy_diagnostics failed; failing open",
            exc_info=True,
        )
        return {}


def _merge_same_boot_diagnostics(
    prev: dict[str, Any], curr: dict[str, Any]
) -> dict[str, Any]:
    """Merge repeated snapshots for the same worker_boot_id without double-counting."""
    merged = copy.deepcopy(prev)
    for k, v in curr.items():
        if k == "by_rank":
            continue
        if k not in merged:
            merged[k] = copy.deepcopy(v)
            continue
        old = merged[k]
        if isinstance(old, dict) and isinstance(v, dict):
            merged[k] = _merge_same_boot_diagnostics(old, v)
        elif (
            k not in _AVERAGED_NUMERIC_DIAGNOSTIC_KEYS
            and isinstance(old, int)
            and not isinstance(old, bool)
            and isinstance(v, int)
            and not isinstance(v, bool)
        ):
            merged[k] = max(old, v)
        else:
            merged[k] = copy.deepcopy(v)
    return merged


def _merge_diagnostic_dicts_across_ranks(dicts: list[dict[str, Any]]) -> dict[str, Any]:
    """Merge per-rank diagnostic dicts: sum ints, average floats, recurse dicts."""
    cleaned = [
        {k: v for k, v in d.items() if k != "by_rank"}
        for d in dicts
        if isinstance(d, dict)
    ]
    if not cleaned:
        return {}
    if len(cleaned) == 1:
        return copy.deepcopy(cleaned[0])

    all_keys = sorted({k for d in cleaned for k in d})
    out: dict[str, Any] = {}
    for key in all_keys:
        vals = [d[key] for d in cleaned if key in d and d[key] is not None]
        if not vals:
            out[key] = None
            continue
        if all(isinstance(v, dict) for v in vals):
            out[key] = _merge_diagnostic_dicts_across_ranks(vals)
        elif all(isinstance(v, bool) for v in vals):
            out[key] = all(vals)
        elif key in _AVERAGED_NUMERIC_DIAGNOSTIC_KEYS and all(
            isinstance(v, (int, float)) and not isinstance(v, bool) for v in vals
        ):
            out[key] = sum(float(v) for v in vals) / len(vals)
        elif all(isinstance(v, int) and not isinstance(v, bool) for v in vals):
            out[key] = sum(vals)
        elif all(isinstance(v, (int, float)) and not isinstance(v, bool) for v in vals):
            out[key] = sum(float(v) for v in vals) / len(vals)
        elif all(isinstance(v, list) for v in vals):
            if key == "warnings":
                flat_warnings: list[Any] = []
                for lst in vals:
                    flat_warnings.extend(lst)
                out[key] = _normalize_diagnostic_warnings(flat_warnings)
                continue
            combined: list[Any] = []
            seen_scalars: set[Any] = set()
            seen_structured: set[str] = set()
            for lst in vals:
                for item in lst:
                    if len(combined) >= _MAX_DIAGNOSTIC_LIST_LEN:
                        break
                    if isinstance(item, (str, int, float, bool)):
                        marker = (type(item), item)
                        if marker not in seen_scalars:
                            seen_scalars.add(marker)
                            combined.append(item)
                    else:
                        try:
                            canon = json.dumps(
                                item, sort_keys=True, separators=(",", ":")
                            )
                        except (TypeError, ValueError):
                            canon = repr(item)
                        if canon not in seen_structured:
                            seen_structured.add(canon)
                            combined.append(copy.deepcopy(item))
            out[key] = combined
        else:
            first = vals[0]
            if all(v == first for v in vals[1:]):
                out[key] = copy.deepcopy(first)
            else:
                uniq: list[Any] = []
                for v in vals:
                    if v not in uniq:
                        uniq.append(copy.deepcopy(v))
                out[key] = uniq
    return out


def _merge_cross_rank_diagnostics(
    entries: list[tuple[int | None, str | None, dict[str, Any]]],
) -> dict[str, Any]:
    """Merge diagnostics across distinct ranks without mutating plugin schema keys."""
    valid = [
        {k: v for k, v in diag.items() if k != "by_rank"}
        for _, _, diag in entries
        if isinstance(diag, dict) and diag
    ]
    if not valid:
        return {}
    return _merge_diagnostic_dicts_across_ranks(valid)


@dataclass
class KernelLoadStatus:
    """Per-process kernel dispatch manifest load outcome."""

    configured: bool = False
    artifact_dir: str = ""
    dispatch_manifest_digest: str | None = None
    loaded_kernel_keys: list[str] = field(default_factory=list)
    skipped_kernel_keys: list[str] = field(default_factory=list)
    kernel_load_error: str | None = None
    overrides: dict[str, LoadedKernelOverride] = field(default_factory=dict)
    worker_boot_id: str = ""
    rank: int | None = None
    dispatch_stats: dict[str, KernelKeyDispatchStats] = field(default_factory=dict)
    key_artifact_formats: dict[str, str] = field(default_factory=dict)
    max_workspace_bytes: int = 0
    preallocated_workspaces: dict[int, int] = field(default_factory=dict)
    dispatch_manifest: dict[str, Any] | None = None
    plugin_dispatch_handles: list[Any] = field(default_factory=list)
    path_counters: dict[str, DispatchPathCounters] = field(default_factory=dict)
    plugin_diagnostic_bindings: list[tuple[Any, Any, Any]] = field(default_factory=list)

    def _collect_path_counters_snapshot(self) -> dict[str, dict[str, int]]:
        snapshot: dict[str, dict[str, int]] = {}
        for key, ctr in self.path_counters.items():
            snapshot[key] = ctr.to_dict()
        for key, ov in self.overrides.items():
            if isinstance(ov, DeviceAotKernelOverride):
                ov_d = ov._path_counters.to_dict()
                if key in snapshot:
                    snapshot[key] = {
                        "fast_path_hits": snapshot[key]["fast_path_hits"]
                        + ov_d["fast_path_hits"],
                        "slow_path_bind_triggers": snapshot[key][
                            "slow_path_bind_triggers"
                        ]
                        + ov_d["slow_path_bind_triggers"],
                    }
                else:
                    snapshot[key] = ov_d
        return {k: snapshot[k] for k in sorted(snapshot)}

    def _collect_diagnostics_snapshot(
        self, bindings_snapshot: list[tuple[Any, Any, Any]]
    ) -> dict[str, Any]:
        plugin_diags: list[dict[str, Any]] = []
        for plugin, handle, engine_ctx in bindings_snapshot:
            diag = _invoke_plugin_diagnostics(plugin, handle, engine_ctx)
            if diag:
                plugin_diags.append(diag)
        return (
            _merge_diagnostic_dicts_across_ranks(plugin_diags) if plugin_diags else {}
        )

    def to_report(self) -> dict[str, Any]:
        """Return strictly additive wire fields when kernel loading is configured, else empty dict."""
        if not self.configured:
            return {}
        out: dict[str, Any] = {
            "loaded_kernel_keys": list(self.loaded_kernel_keys),
        }
        if self.dispatch_manifest_digest:
            out["dispatch_manifest_digest"] = self.dispatch_manifest_digest
        if self.kernel_load_error:
            out["kernel_load_error"] = self.kernel_load_error
        with get_process_kernel_registry()._lock:
            raw_stats_items = [(k, v.to_dict()) for k, v in self.dispatch_stats.items()]
            handles_snapshot = list(self.plugin_dispatch_handles)
            bindings_snapshot = list(self.plugin_diagnostic_bindings)
        stats_dict = dict(sorted(raw_stats_items, key=lambda kv: kv[0]))
        for handle in handles_snapshot:
            handle_obj = (
                handle.get("handle")
                if isinstance(handle, Mapping) and handle.get("handle") is not None
                else handle
            )
            shares_adapter = callable(
                getattr(
                    getattr(handle_obj, "_device_launcher_adapter", None),
                    "record_forged_execution",
                    None,
                )
            )
            for key, plugin_counters in _extract_plugin_handle_stats(
                handle, key_artifact_formats=self.key_artifact_formats
            ).items():
                if key in stats_dict:
                    if shares_adapter:
                        stats_dict[key] = _merge_stats_monotonic(
                            stats_dict[key], plugin_counters
                        )
                    else:
                        stats_dict[key] = _sum_stats(stats_dict[key], plugin_counters)
                else:
                    stats_dict[key] = dict(plugin_counters)
        stats_dict = dict(sorted(stats_dict.items(), key=lambda kv: kv[0]))
        plugin_diag = self._collect_diagnostics_snapshot(bindings_snapshot)
        if self.worker_boot_id:
            out["worker_boot_id"] = self.worker_boot_id
        if self.rank is not None:
            out["rank"] = int(self.rank)
        if plugin_diag:
            out["plugin_post_deploy_diagnostics"] = plugin_diag
        if stats_dict or self.loaded_kernel_keys:
            for key in self.loaded_kernel_keys:
                stats_dict.setdefault(key, KernelKeyDispatchStats().to_dict())
            out["kernel_dispatch_stats"] = stats_dict
            by_format = _compute_stats_by_format(stats_dict, self.key_artifact_formats)
            if by_format:
                out["kernel_dispatch_by_format"] = by_format
            if self.worker_boot_id:
                rank_entry: dict[str, Any] = {
                    "worker_boot_id": self.worker_boot_id,
                    "rank": int(self.rank) if self.rank is not None else 0,
                    "loaded_kernel_keys": list(self.loaded_kernel_keys),
                    "kernel_dispatch_stats": stats_dict,
                }
                if by_format:
                    rank_entry["kernel_dispatch_by_format"] = by_format
                if self.dispatch_manifest_digest:
                    rank_entry["dispatch_manifest_digest"] = (
                        self.dispatch_manifest_digest
                    )
                if plugin_diag:
                    rank_entry["plugin_post_deploy_diagnostics"] = copy.deepcopy(
                        plugin_diag
                    )
                out["worker_ranks"] = [rank_entry]
        return out


def _resolve_regular_file_under(root: Path, rel_path: str) -> Path | None:
    """Resolve a relative path strictly inside root, rejecting escapes, symlinks, and non-regular files."""
    if not isinstance(rel_path, str) or not rel_path.strip():
        return None
    raw = Path(rel_path.strip())
    if raw.is_absolute() or ".." in raw.parts:
        return None
    root_resolved = root.resolve()
    candidate = root_resolved / raw
    # Reject symlinks anywhere along the relative path.
    cur = root_resolved
    for part in raw.parts:
        cur = cur / part
        try:
            st = os.lstat(cur)
        except OSError:
            return None
        if stat.S_ISLNK(st.st_mode):
            return None
    try:
        resolved = candidate.resolve(strict=True)
    except OSError:
        return None
    if root_resolved != resolved and root_resolved not in resolved.parents:
        return None
    try:
        st = os.lstat(resolved)
    except OSError:
        return None
    if not stat.S_ISREG(st.st_mode):
        return None
    return resolved


def _split_nvidia_sm(arch: str) -> tuple[str, str]:
    m = _NVIDIA_SM_OR_COMPUTE_RE.match(arch)
    if m is None:
        return "", ""
    return f"sm_{m.group(1)}", m.group(2)


def arch_compatible(manufacturer: str | None, a: str | None, b: str | None) -> bool:
    """Check architecture compatibility matching pkg/worker/kernelkey/hardware.go:ArchCompatible."""
    manu = (manufacturer or "").strip().lower()
    na = normalize_arch(manu, a)
    nb = normalize_arch(manu, b)
    if not na or not nb:
        return na == nb
    if na == nb:
        return True
    if manu == "nvidia" or not manu:
        base_a, var_a = _split_nvidia_sm(na)
        base_b, var_b = _split_nvidia_sm(nb)
        if base_a and base_a == base_b and (var_a == "" or var_b == ""):
            return True
    return False


def _is_compatible(
    *,
    want_engine: str | None,
    want_version: str | None,
    want_manufacturer: str | None,
    want_arch: str | None,
    have_engine: str | None,
    have_version: str | None,
    have_manufacturer: str | None,
    have_arch: str | None,
) -> bool:
    if (
        want_engine
        and have_engine
        and canonical_engine_name(want_engine).lower()
        != canonical_engine_name(have_engine).lower()
    ):
        return False
    norm_want_ver: str | None = None
    if want_version is not None and (
        not isinstance(want_version, str) or want_version.strip()
    ):
        try:
            norm_want_ver = normalize_engine_version(want_version)
        except ValueError:
            return False
    norm_have_ver: str | None = None
    if have_version is not None and (
        not isinstance(have_version, str) or have_version.strip()
    ):
        try:
            norm_have_ver = normalize_engine_version(have_version)
        except ValueError:
            return False
    if norm_want_ver and norm_have_ver and norm_want_ver != norm_have_ver:
        return False
    if (
        want_manufacturer
        and have_manufacturer
        and want_manufacturer.strip().lower() != have_manufacturer.strip().lower()
    ):
        return False
    if want_arch and have_arch:
        eff_manu = (want_manufacturer or have_manufacturer or "").strip().lower()
        return arch_compatible(eff_manu, want_arch, have_arch)
    return True


def _parse_const_axes_mapping(raw: Any) -> dict[str, int]:
    if not isinstance(raw, dict):
        return {}
    out: dict[str, int] = {}
    for k, v in raw.items():
        ks = str(k).strip()
        if not ks:
            continue
        if isinstance(v, bool):
            continue
        if isinstance(v, int) and v > 0:
            out[ks] = v
        elif (
            isinstance(v, dict)
            and v.get("type") == "const"
            and isinstance(v.get("value"), int)
            and not isinstance(v.get("value"), bool)
            and int(v["value"]) > 0
        ):
            out[ks] = int(v["value"])
    return out


def _load_solution_json(sol_file: Path | None) -> dict[str, Any] | None:
    if sol_file is None:
        return None
    try:
        sol_obj = json.loads(sol_file.read_text(encoding="utf-8"))
    except Exception:
        return None
    return sol_obj if isinstance(sol_obj, dict) else None


def _is_mock_entry(entry: dict[str, Any], sol_obj: dict[str, Any] | None) -> bool:
    if entry.get("mock") is True:
        return True
    if sol_obj is not None:
        if sol_obj.get("mock") is True:
            return True
        spec_obj = sol_obj.get("spec")
        if isinstance(spec_obj, dict) and spec_obj.get("mock") is True:
            return True
    return False


def _extract_const_axes_for_entry(
    entry: dict[str, Any],
    sol_obj: dict[str, Any] | None,
    op_family: str,
    definition: str,
) -> dict[str, int]:
    for key in ("constAxes", "const_axes", "axes"):
        parsed = _parse_const_axes_mapping(entry.get(key))
        if parsed:
            return parsed

    if sol_obj is not None:
        for key in ("constAxes", "const_axes", "axes"):
            parsed = _parse_const_axes_mapping(sol_obj.get(key))
            if parsed:
                return parsed
        spec_obj = sol_obj.get("spec")
        if isinstance(spec_obj, dict):
            for key in ("constAxes", "const_axes", "axes"):
                parsed = _parse_const_axes_mapping(spec_obj.get(key))
                if parsed:
                    return parsed
    return {}


def _normalize_sha256_value(raw: Any) -> str | None:
    """Normalize a ``sha256:<64-hex>`` or bare ``<64-hex>`` digest string."""
    if not isinstance(raw, str):
        return None
    norm = raw.strip().lower()
    if not norm:
        return None
    if not norm.startswith("sha256:"):
        norm = f"sha256:{norm}"
    if _SHA256_RE.match(norm) is None:
        return None
    return norm


def _verify_manifest_checksum(
    rel_path: str,
    file_path: Path,
    *,
    checksums: Mapping[str, str] | None,
    explicit_sha256: Any = None,
    require_digest: bool = False,
) -> bool:
    """Verify bounded file size and SHA-256 against explicit digest and/or manifest checksums."""
    want_explicit: str | None = None
    if explicit_sha256 is not None and (
        not isinstance(explicit_sha256, str) or explicit_sha256.strip()
    ):
        want_explicit = _normalize_sha256_value(explicit_sha256)
        if want_explicit is None:
            return False

    want_map: str | None = None
    if checksums is not None:
        raw_map = checksums.get(rel_path)
        if raw_map is not None:
            want_map = _normalize_sha256_value(raw_map)
            if want_map is None:
                return False
            if want_explicit is not None and want_explicit != want_map:
                return False
        elif require_digest:
            return False

    expected = want_explicit or want_map
    if expected is None:
        if require_digest:
            return False
        return _sha256_file_bounded(file_path) is not None

    actual = _sha256_file_bounded(file_path)
    return actual is not None and actual == expected


def _build_manifest_entry_capture_context(
    entry: Mapping[str, Any],
    sol_obj: Mapping[str, Any] | None,
    op_family: str,
    const_axes: Mapping[str, int],
) -> dict[str, Any]:
    """Build a capture-unit-compatible context mapping for plugin launch contract resolution."""
    nested_cu = entry.get("captureUnit") or entry.get("capture_unit")
    base = dict(nested_cu) if isinstance(nested_cu, Mapping) else dict(entry)
    # Preserve manifest entry markers covered by dispatch_manifest_digest without overwriting nested captureUnit fields.
    for entry_key in (
        "localKernelKey",
        "definition",
        "epRouting",
        "ep_routing",
        "ep_masked_routing",
        "constants",
        "scalars",
        "axes",
        "outputs",
        "attrs",
    ):
        if entry_key not in base and entry_key in entry:
            base[entry_key] = entry[entry_key]
    base.setdefault("opFamily", op_family)
    if const_axes and "constAxes" not in base and "const_axes" not in base:
        base["constAxes"] = dict(const_axes)
    if isinstance(sol_obj, Mapping):
        for meta_key in ("constants", "scalars", "axes", "outputs", "attrs", "spec"):
            if meta_key not in base and meta_key in sol_obj:
                base[meta_key] = sol_obj[meta_key]
    return base


def _extract_aligned_output_shape_specs(
    raw_outputs: Any,
    abi_outputs: Sequence[Any] | None = None,
) -> tuple[tuple[int | str, ...], ...]:
    """Extract output shape specs aligned to ``abi_outputs`` order without shifting sparse entries."""
    if not isinstance(raw_outputs, (list, Mapping)):
        return ()

    if abi_outputs is not None:
        if not abi_outputs:
            return ()
        aligned: list[tuple[int | str, ...]] = [() for _ in abi_outputs]
        exact_idx: dict[str, int] = {}
        lower_idx: dict[str, int] = {}
        for idx, ob in enumerate(abi_outputs):
            name = (
                str(ob.get("name") or "")
                if isinstance(ob, Mapping)
                else str(getattr(ob, "name", "") or "")
            ).strip()
            if name:
                exact_idx.setdefault(name, idx)
                lower_idx.setdefault(name.lower(), idx)

        if isinstance(raw_outputs, Mapping):
            for out_name, item in raw_outputs.items():
                if not isinstance(out_name, str) or not isinstance(item, Mapping):
                    continue
                shape = item.get("shape")
                if not isinstance(shape, (list, tuple)) or not shape:
                    continue
                key = out_name.strip()
                target_idx = exact_idx.get(key)
                if target_idx is None:
                    target_idx = lower_idx.get(key.lower())
                if target_idx is not None:
                    aligned[target_idx] = tuple(shape)
        else:
            for pos, item in enumerate(raw_outputs):
                if not isinstance(item, Mapping):
                    continue
                shape = item.get("shape")
                if not isinstance(shape, (list, tuple)) or not shape:
                    continue
                raw_name = item.get("name")
                target_idx: int | None = None
                if isinstance(raw_name, str) and raw_name.strip():
                    key = raw_name.strip()
                    target_idx = exact_idx.get(key)
                    if target_idx is None:
                        target_idx = lower_idx.get(key.lower())
                elif pos < len(aligned):
                    target_idx = pos
                if target_idx is not None:
                    aligned[target_idx] = tuple(shape)
        return tuple(aligned) if any(aligned) else ()

    out_specs: list[tuple[int | str, ...]] = []
    if isinstance(raw_outputs, list):
        for item in raw_outputs:
            if isinstance(item, Mapping) and isinstance(
                item.get("shape"), (list, tuple)
            ):
                out_specs.append(tuple(item["shape"]))
            else:
                out_specs.append(())
    else:
        for item in raw_outputs.values():
            if isinstance(item, Mapping) and isinstance(
                item.get("shape"), (list, tuple)
            ):
                out_specs.append(tuple(item["shape"]))
            else:
                out_specs.append(())
    return tuple(out_specs) if any(out_specs) else ()


def _extract_manifest_output_shape_specs(
    entry: Mapping[str, Any],
    sol_obj: Mapping[str, Any] | None,
    abi_outputs: Sequence[Any] | None = None,
) -> tuple[tuple[int | str, ...], ...]:
    """Extract declarative output shape specs aligned to ABI output order."""
    candidates: list[Mapping[str, Any]] = [entry]
    for key in ("captureUnit", "capture_unit"):
        nested = entry.get(key)
        if isinstance(nested, Mapping):
            candidates.insert(0, nested)
    if isinstance(sol_obj, Mapping):
        candidates.append(sol_obj)
        spec_obj = sol_obj.get("spec")
        if isinstance(spec_obj, Mapping):
            candidates.append(spec_obj)
    for src in candidates:
        specs = _extract_aligned_output_shape_specs(
            src.get("outputs"), abi_outputs=abi_outputs
        )
        if specs:
            return specs
    return ()


def load_kernel_dispatch_manifest(
    artifact_dir: Path | str | None,
    *,
    engine: str | None = None,
    engine_version: str | None = None,
    manufacturer: str | None = None,
    architecture: str | None = None,
    enable_device_aot: bool | None = None,
    max_workspace_bytes: int | None = None,
    allow_capture_units: bool | None = None,
    engine_plugin: LoadedEnginePlugin | None = None,
) -> KernelLoadStatus:
    """Validate and lazily index dispatch-manifest.json without importing torch/triton/flashinfer."""
    if artifact_dir is None or not str(artifact_dir).strip():
        return KernelLoadStatus(configured=False)

    root = Path(str(artifact_dir).strip())
    status = KernelLoadStatus(configured=True, artifact_dir=str(root))
    device_aot_allowed = (
        is_device_aot_enabled()
        if enable_device_aot is None
        else bool(enable_device_aot)
    )
    try:
        workspace_cap = (
            get_max_kernel_workspace_bytes()
            if max_workspace_bytes is None
            else max(0, int(max_workspace_bytes))
        )
    except ValueError:
        status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
        return status

    manifest_path = _resolve_regular_file_under(root, "dispatch-manifest.json")
    if manifest_path is None:
        status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
        return status

    try:
        raw_bytes = manifest_path.read_bytes()
        status.dispatch_manifest_digest = (
            f"sha256:{hashlib.sha256(raw_bytes).hexdigest()}"
        )
        manifest = json.loads(raw_bytes.decode("utf-8"))
    except Exception:
        status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
        return status

    if not isinstance(manifest, dict):
        status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
        return status

    schema_version = manifest.get("schemaVersion")
    if schema_version not in (
        DISPATCH_MANIFEST_SCHEMA_VERSION,
        DISPATCH_MANIFEST_V2_SCHEMA_VERSION,
    ):
        status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
        return status
    is_v2 = schema_version == DISPATCH_MANIFEST_V2_SCHEMA_VERSION
    if is_v2 and not device_aot_allowed:
        status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
        return status

    raw_checksums = manifest.get("checksums")
    checksums: dict[str, str] | None = None
    if raw_checksums is not None:
        if not isinstance(raw_checksums, dict):
            status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
            return status
        checksums = {str(k): str(v) for k, v in raw_checksums.items()}

    compat = manifest.get("compatibility")
    if not isinstance(compat, dict):
        status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
        return status

    if not _is_compatible(
        want_engine=compat.get("engine"),
        want_version=compat.get("engineVersion"),
        want_manufacturer=compat.get("manufacturer"),
        want_arch=compat.get("architecture"),
        have_engine=engine,
        have_version=engine_version,
        have_manufacturer=manufacturer,
        have_arch=architecture,
    ):
        status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
        return status

    entries = manifest.get("entries")
    if not isinstance(entries, list):
        status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
        return status
    status.dispatch_manifest = manifest

    has_capture_entry = any(
        isinstance(e, dict)
        and isinstance(e.get("localKernelKey"), str)
        and len(e["localKernelKey"].strip().split("/")) == 6
        and e["localKernelKey"].strip().split("/")[4].strip().lower()
        in CAPTURE_UNIT_OP_FAMILIES
        for e in entries
    )
    has_unpinned_device_aot_entry = any(
        isinstance(e, dict)
        and str(e.get("artifactFormat") or "").strip() == ARTIFACT_FORMAT_DEVICE_AOT
        and not (
            isinstance(e.get("deviceArtifact"), dict)
            and e["deviceArtifact"].get("launchContract") is not None
        )
        for e in entries
    )

    active_plugin: LoadedEnginePlugin | None = engine_plugin
    should_probe_plugin = allow_capture_units is not False and (
        (allow_capture_units is None and has_capture_entry)
        or has_unpinned_device_aot_entry
    )
    if active_plugin is None and should_probe_plugin:
        try:
            active_plugin = load_engine_plugin()
        except EnginePluginLoadError as exc:
            if has_capture_entry:
                status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
                return status
            LOGGER.warning(
                "Optional engine plugin load failed for non-capture device_aot manifest; "
                "falling back to built-in launch heuristics: %s",
                exc,
            )
            active_plugin = None

    if allow_capture_units is None:
        capture_units_allowed = has_capture_entry and active_plugin is not None
    else:
        capture_units_allowed = bool(allow_capture_units)

    eff_mfr = (
        str(manufacturer or compat.get("manufacturer") or "").strip().lower() or None
    )
    eff_arch = str(architecture or compat.get("architecture") or "").strip() or None

    for entry in entries:
        if not isinstance(entry, dict):
            continue
        raw_key = entry.get("localKernelKey")
        if not isinstance(raw_key, str) or not raw_key.strip():
            continue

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
            status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
            status.skipped_kernel_keys.append(raw_key)
            continue

        if not is_v2 and (
            artifact_format == ARTIFACT_FORMAT_DEVICE_AOT
            or entry.get("deviceArtifact") is not None
        ):
            status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
            return status

        if artifact_format == ARTIFACT_FORMAT_DEVICE_AOT and not device_aot_allowed:
            status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
            return status

        try:
            parsed = parse_local_kernel_key(
                raw_key,
                allow_capture_units=capture_units_allowed,
            )
        except ValueError:
            status.skipped_kernel_keys.append(str(raw_key))
            continue

        raw_ir_hash = entry.get("irHash16")
        ir_hash16 = ""
        if raw_ir_hash not in (None, ""):
            if not isinstance(raw_ir_hash, str) or not _IR_HASH16_RE.fullmatch(
                raw_ir_hash.strip()
            ):
                status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
                status.skipped_kernel_keys.append(raw_key)
                continue
            ir_hash16 = raw_ir_hash.strip()

        op_fam = parsed["op_family"]
        if (
            op_fam in CAPTURE_UNIT_OP_FAMILIES and not capture_units_allowed
        ) or is_excluded_operator(op_fam):
            status.skipped_kernel_keys.append(raw_key)
            continue

        if not _is_compatible(
            want_engine=parsed["engine"],
            want_version=parsed["engine_version"],
            want_manufacturer=parsed["manufacturer"],
            want_arch=parsed["architecture"],
            have_engine=engine,
            have_version=engine_version,
            have_manufacturer=manufacturer,
            have_arch=architecture,
        ):
            status.skipped_kernel_keys.append(raw_key)
            continue

        sol_rel = entry.get("solutionPath")
        sol_file = (
            _resolve_regular_file_under(root, str(sol_rel))
            if isinstance(sol_rel, str) and sol_rel.strip()
            else None
        )
        if sol_rel and sol_file is None:
            status.skipped_kernel_keys.append(raw_key)
            continue
        if (
            sol_file is not None
            and isinstance(sol_rel, str)
            and not _verify_manifest_checksum(
                sol_rel.strip(),
                sol_file,
                checksums=checksums,
                explicit_sha256=entry.get("solutionSha256"),
                require_digest=False,
            )
        ):
            status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
            status.skipped_kernel_keys.append(raw_key)
            continue

        trace_rel = entry.get("tracePath")
        trace_file = (
            _resolve_regular_file_under(root, str(trace_rel))
            if isinstance(trace_rel, str) and trace_rel.strip()
            else None
        )
        if trace_rel and trace_file is None:
            status.skipped_kernel_keys.append(raw_key)
            continue
        if (
            trace_file is not None
            and isinstance(trace_rel, str)
            and not _verify_manifest_checksum(
                trace_rel.strip(),
                trace_file,
                checksums=checksums,
                explicit_sha256=entry.get("traceSha256"),
                require_digest=False,
            )
        ):
            status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
            status.skipped_kernel_keys.append(raw_key)
            continue

        entrypoint = str(entry.get("entrypoint") or "run").strip() or "run"
        definition_name = str(entry.get("definition") or parsed["op_family"])
        sol_obj = _load_solution_json(sol_file)
        dps = bool(
            entry.get("destinationPassingStyle")
            or entry.get("destination_passing_style")
            or (sol_obj or {}).get("destination_passing_style")
            or ((sol_obj or {}).get("spec") or {}).get("destination_passing_style")
        )
        const_axes = _extract_const_axes_for_entry(
            entry, sol_obj, parsed["op_family"], definition_name
        )
        dispatchable = not _is_mock_entry(entry, sol_obj)

        if artifact_format == ARTIFACT_FORMAT_PYTHON_SOURCE:
            lib_rel = entry.get("libraryPath")
            lib_rel_str = str(lib_rel or "").strip()
            lib_file = _resolve_regular_file_under(root, lib_rel_str)
            if lib_file is None:
                status.skipped_kernel_keys.append(raw_key)
                continue
            if not _validate_python_source_file(lib_file):
                status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
                status.skipped_kernel_keys.append(raw_key)
                continue
            if not _verify_manifest_checksum(
                lib_rel_str,
                lib_file,
                checksums=checksums,
                explicit_sha256=entry.get("librarySha256"),
                require_digest=False,
            ):
                status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
                status.skipped_kernel_keys.append(raw_key)
                continue
            verified_lib_sha = (
                _normalize_sha256_value(entry.get("librarySha256"))
                or (
                    _normalize_sha256_value(checksums.get(lib_rel_str))
                    if isinstance(checksums, Mapping)
                    else None
                )
                or ""
            )
            override: LoadedKernelOverride = LoadedKernelOverride(
                local_kernel_key=raw_key.strip(),
                op_family=parsed["op_family"],
                definition=definition_name,
                library_path=lib_file,
                entrypoint=entrypoint,
                solution_path=sol_file,
                trace_path=trace_file,
                const_axes=const_axes,
                dispatchable=dispatchable,
                destination_passing_style=dps,
                artifact_format=ARTIFACT_FORMAT_PYTHON_SOURCE,
                ir_hash16=ir_hash16,
                library_sha256=verified_lib_sha,
            )
        else:
            dev_art = entry.get("deviceArtifact")
            if not isinstance(dev_art, dict):
                status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
                status.skipped_kernel_keys.append(raw_key)
                continue
            source_dsl = str(dev_art.get("sourceDsl") or "").strip()
            if source_dsl not in ALLOWED_SOURCE_DSLS:
                status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
                status.skipped_kernel_keys.append(raw_key)
                continue
            bin_rel = str(dev_art.get("deviceBinaryPath") or "").strip()
            lt_rel = str(dev_art.get("launchTablePath") or "").strip()
            if not (
                bin_rel.lower().endswith(".cubin") or bin_rel.lower().endswith(".hsaco")
            ):
                status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
                status.skipped_kernel_keys.append(raw_key)
                continue
            bin_file = _resolve_regular_file_under(root, bin_rel)
            lt_file = _resolve_regular_file_under(root, lt_rel)
            if bin_file is None or lt_file is None:
                status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
                status.skipped_kernel_keys.append(raw_key)
                continue
            if not _verify_manifest_checksum(
                bin_rel,
                bin_file,
                checksums=checksums,
                explicit_sha256=dev_art.get("deviceBinarySha256"),
                require_digest=True,
            ) or not _verify_manifest_checksum(
                lt_rel,
                lt_file,
                checksums=checksums,
                explicit_sha256=dev_art.get("launchTableSha256"),
                require_digest=True,
            ):
                status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
                status.skipped_kernel_keys.append(raw_key)
                continue
            raw_ws = dev_art.get("maxWorkspaceBytes", 0)
            if (
                isinstance(raw_ws, bool)
                or not isinstance(raw_ws, int)
                or raw_ws < 0
                or raw_ws > workspace_cap
            ):
                status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
                status.skipped_kernel_keys.append(raw_key)
                continue
            try:
                lt_text = lt_file.read_text(encoding="utf-8")
                launch_table = LaunchTable.from_json(
                    lt_text, max_workspace_cap=workspace_cap
                )
            except (OSError, UnicodeDecodeError, LaunchTableError):
                status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
                status.skipped_kernel_keys.append(raw_key)
                continue
            if (
                launch_table.source_dsl != source_dsl
                or launch_table.max_workspace_bytes > raw_ws
                or (
                    eff_arch
                    and not arch_compatible(
                        eff_mfr, launch_table.architecture, eff_arch
                    )
                )
            ):
                status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
                status.skipped_kernel_keys.append(raw_key)
                continue
            launch_contract: DeviceAotLaunchContract | None = None
            raw_pinned_contract = dev_art.get("launchContract")
            if raw_pinned_contract is not None:
                try:
                    launch_contract = parse_device_aot_launch_contract(
                        raw_pinned_contract,
                        abi_outputs=launch_table.abi_binding.outputs,
                    )
                except Exception as exc:
                    LOGGER.warning(
                        "Skipping device_aot kernel %s: invalid manifest launchContract: %s",
                        raw_key,
                        exc,
                    )
                    status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
                    status.skipped_kernel_keys.append(raw_key)
                    continue
                ep_masked_zero_output = False
            elif (
                active_plugin is not None
                and getattr(active_plugin, "resolve_launch_contract", None) is not None
            ):
                capture_ctx = _build_manifest_entry_capture_context(
                    entry, sol_obj, parsed["op_family"], const_axes
                )
                try:
                    launch_contract = resolve_plugin_launch_contract(
                        active_plugin,
                        capture_ctx,
                        op_family=parsed["op_family"],
                        abi_binding=launch_table.abi_binding,
                        const_axes=const_axes,
                    )
                except Exception as exc:
                    LOGGER.warning(
                        "Skipping device_aot kernel %s: invalid plugin launch contract: %s",
                        raw_key,
                        exc,
                    )
                    status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
                    status.skipped_kernel_keys.append(raw_key)
                    continue
                ep_masked_zero_output = False
            else:
                ep_masked_zero_output = is_ep_masked_moe_grouped_gemm(
                    parsed["op_family"],
                    entry,
                    sol_obj,
                    const_axes=const_axes,
                )
            base_output_shape_specs = _extract_manifest_output_shape_specs(
                entry,
                sol_obj,
                abi_outputs=launch_table.abi_binding.outputs,
            )
            override = DeviceAotKernelOverride(
                local_kernel_key=raw_key.strip(),
                op_family=parsed["op_family"],
                definition=definition_name,
                library_path=bin_file,
                entrypoint=entrypoint,
                solution_path=sol_file,
                trace_path=trace_file,
                const_axes=const_axes,
                dispatchable=dispatchable,
                destination_passing_style=dps,
                artifact_format=ARTIFACT_FORMAT_DEVICE_AOT,
                ir_hash16=ir_hash16,
                device_binary_path=bin_file,
                launch_table_path=lt_file,
                launch_table=launch_table,
                source_dsl=source_dsl,
                max_workspace_bytes=raw_ws,
                min_driver_version=str(dev_art.get("minDriverVersion") or "").strip(),
                toolkit_version=str(dev_art.get("toolkitVersion") or "").strip(),
                max_workspace_cap=workspace_cap,
                output_shape_specs=base_output_shape_specs,
                ep_masked_zero_output=ep_masked_zero_output,
                launch_contract=launch_contract,
            )
            status.max_workspace_bytes = max(status.max_workspace_bytes, raw_ws)

        key_clean = raw_key.strip()
        status.overrides[key_clean] = override
        status.key_artifact_formats[key_clean] = override.artifact_format
        status.loaded_kernel_keys.append(key_clean)

    status.loaded_kernel_keys = sorted(set(status.loaded_kernel_keys))
    status.skipped_kernel_keys = sorted(set(status.skipped_kernel_keys))
    return status


def preallocate_kernel_workspaces(
    status: KernelLoadStatus | None = None,
    *,
    device_ids: tuple[int, ...] | list[int] = (0,),
    max_workspace_cap: int | None = None,
    torch_module: Any | None = None,
    allocator: Callable[[int, int], tuple[Any, int]] | None = None,
) -> dict[int, int]:
    """Preallocate one bounded persistent workspace per device before KV-cache profiling."""
    eff_status = status if status is not None else get_process_kernel_registry().status
    needed = max(0, int(eff_status.max_workspace_bytes))
    if needed <= 0:
        return {}
    cap = (
        get_max_kernel_workspace_bytes()
        if max_workspace_cap is None
        else max(0, int(max_workspace_cap))
    )
    allocated: dict[int, int] = {}
    for dev_id in device_ids:
        _, _, alloc_bytes = preallocate_device_workspace(
            int(dev_id),
            needed,
            max_workspace_cap=cap,
            torch_module=torch_module,
            allocator=allocator,
        )
        if alloc_bytes > 0:
            allocated[int(dev_id)] = alloc_bytes
            eff_status.preallocated_workspaces[int(dev_id)] = alloc_bytes
    return allocated


class PluginDeviceLauncherAdapter:
    """Safe adapter exposing verified kernel overrides to ForgeEnginePlugin/v1.

    Strictly admits manifest-checksum-verified, non-disabled ``DeviceAotKernelOverride``
    and non-ELF ``LoadedKernelOverride`` (``python_source``) artifacts mounted from the
    read-only operator artifact directory. ``build_launcher`` and
    ``build_inplace_callable`` remain restricted to ``DeviceAotKernelOverride``.
    """

    def __init__(
        self,
        registry: KernelDispatchRegistry,
        status: KernelLoadStatus,
    ) -> None:
        self._registry = registry
        self._status = status

    @staticmethod
    def _is_admitted_override(ov: Any) -> bool:
        if isinstance(ov, DeviceAotKernelOverride):
            return bool(ov.dispatchable)
        if isinstance(ov, LoadedKernelOverride):
            return (
                bool(ov.dispatchable)
                and ov.artifact_format == ARTIFACT_FORMAT_PYTHON_SOURCE
                and bool(ov.library_sha256)
            )
        return False

    def list_keys(self) -> list[str]:
        """Return sorted verified, dispatchable localKernelKeys."""
        return sorted(
            key
            for key, ov in self._status.overrides.items()
            if self._is_admitted_override(ov)
            and not self._registry.is_override_disabled(key)
        )

    def get_override(self, local_kernel_key: str) -> LoadedKernelOverride | None:
        """Return a verified, non-disabled LoadedKernelOverride, or None."""
        key = str(local_kernel_key or "").strip()
        if not key or self._registry.is_override_disabled(key):
            return None
        ov = self._status.overrides.get(key)
        if not self._is_admitted_override(ov):
            return None
        return ov

    def build_launcher(
        self,
        local_kernel_key: str,
        *,
        backend: DriverBackend | None = None,
        torch_module: Any | None = None,
        workspace_allocator: Callable[[int, int], tuple[Any, int]] | None = None,
    ) -> DeviceLauncher:
        """Construct a verified DeviceLauncher for a device_aot manifest entry."""
        ov = self.get_override(local_kernel_key)
        if not isinstance(ov, DeviceAotKernelOverride):
            raise ValueError(
                f"No verified dispatchable device_aot override for {local_kernel_key!r}"
            )
        return ov.create_launcher(
            backend=backend,
            torch_module=torch_module,
            workspace_allocator=workspace_allocator,
        )

    def build_callable(
        self,
        local_kernel_key: str,
        *,
        stock_fallback: Callable[..., Any] | None = None,
        backend: DriverBackend | None = None,
        torch_module: Any | None = None,
        workspace_allocator: Callable[[int, int], tuple[Any, int]] | None = None,
        defer_metering: bool = False,
    ) -> Callable[..., Any]:
        """Build a metered kernel callable with automatic stock fallback."""
        ov = self.get_override(local_kernel_key)
        if ov is None:
            raise ValueError(
                f"No verified dispatchable kernel override for {local_kernel_key!r}"
            )
        is_device_aot = isinstance(ov, DeviceAotKernelOverride)
        if is_device_aot:
            inner = ov.load_callable(
                backend=backend,
                torch_module=torch_module,
                workspace_allocator=workspace_allocator,
            )
        else:
            inner = ov.load_callable()
        key = ov.local_kernel_key
        should_meter = not defer_metering

        def _plugin_dispatched(*args: Any, **kwargs: Any) -> Any:
            eff_torch = (
                torch_module if torch_module is not None else sys.modules.get("torch")
            )
            if self._registry.is_override_disabled(key):
                if should_meter:
                    self._registry.record_runtime_fallback(key, torch_mod=eff_torch)
                if callable(stock_fallback):
                    return stock_fallback(*args, **kwargs)
                raise RuntimeError(f"Kernel override {key!r} is disabled")
            try:
                out = inner(*args, **kwargs)
            except _DeviceAotShapeMismatch as exc:
                if should_meter:
                    self._registry.record_shape_mismatch(key)
                    if "LAUNCH_NO_BUCKET" not in str(exc):
                        self._registry.record_runtime_fallback(key, torch_mod=eff_torch)
                if callable(stock_fallback):
                    return stock_fallback(*args, **kwargs)
                raise
            except Exception as exc:
                if should_meter and "LAUNCH_NO_BUCKET" not in str(exc):
                    self._registry.record_runtime_fallback(key, torch_mod=eff_torch)
                if callable(stock_fallback):
                    return stock_fallback(*args, **kwargs)
                raise
            if should_meter:
                self._registry.record_execution_hit(
                    key, compiled=is_device_aot, torch_mod=eff_torch
                )
            return out

        if callable(inner):
            try:
                if is_device_aot:
                    _plugin_dispatched = wraps(inner)(_plugin_dispatched)
                else:
                    # Preserve __wrapped__ for inspect.signature without copying arbitrary __dict__ entries.
                    _plugin_dispatched = wraps(inner, updated=())(_plugin_dispatched)
            except (AttributeError, TypeError):
                _plugin_dispatched.__wrapped__ = inner  # type: ignore[attr-defined]
        _plugin_dispatched._gpustack_metered_callable = should_meter  # type: ignore[attr-defined]
        _plugin_dispatched._gpustack_artifact_format = ov.artifact_format  # type: ignore[attr-defined]
        return _plugin_dispatched

    def build_inplace_callable(
        self,
        local_kernel_key: str,
        *,
        stock_fallback: Callable[..., Any] | None = None,
        backend: DriverBackend | None = None,
        torch_module: Any | None = None,
        workspace_allocator: Callable[[int, int], tuple[Any, int]] | None = None,
    ) -> Callable[..., Any] | None:
        """Build a metered zero-alloc in-place/destination-passing callable, or None."""
        ov = self.get_override(local_kernel_key)
        if not isinstance(ov, DeviceAotKernelOverride):
            return None
        inner = ov.load_inplace_callable(
            backend=backend,
            torch_module=torch_module,
            workspace_allocator=workspace_allocator,
        )
        if inner is None:
            return None
        key = ov.local_kernel_key

        def _plugin_dispatched_inplace(*args: Any, **kwargs: Any) -> Any:
            eff_torch = (
                torch_module if torch_module is not None else sys.modules.get("torch")
            )
            if self._registry.is_override_disabled(key):
                self._registry.record_runtime_fallback(key, torch_mod=eff_torch)
                if callable(stock_fallback):
                    return stock_fallback(*args, **kwargs)
                raise RuntimeError(f"Kernel override {key!r} is disabled")
            try:
                out = inner(*args, **kwargs)
            except _DeviceAotShapeMismatch as exc:
                self._registry.record_shape_mismatch(key)
                if "LAUNCH_NO_BUCKET" not in str(exc):
                    self._registry.record_runtime_fallback(key, torch_mod=eff_torch)
                if callable(stock_fallback):
                    return stock_fallback(*args, **kwargs)
                raise
            except Exception as exc:
                if "LAUNCH_NO_BUCKET" not in str(exc):
                    self._registry.record_runtime_fallback(key, torch_mod=eff_torch)
                if callable(stock_fallback):
                    return stock_fallback(*args, **kwargs)
                raise
            self._registry.record_execution_hit(key, compiled=True, torch_mod=eff_torch)
            return out

        _plugin_dispatched_inplace._gpustack_device_launcher = getattr(  # type: ignore[attr-defined]
            inner, "_gpustack_device_launcher", None
        )
        _plugin_dispatched_inplace._gpustack_path_counters = getattr(  # type: ignore[attr-defined]
            inner, "_gpustack_path_counters", None
        )
        _plugin_dispatched_inplace._gpustack_inplace_alias_state = getattr(  # type: ignore[attr-defined]
            inner, "_gpustack_inplace_alias_state", None
        )
        _plugin_dispatched_inplace._gpustack_metered_callable = True  # type: ignore[attr-defined]
        _plugin_dispatched_inplace._gpustack_artifact_format = ov.artifact_format  # type: ignore[attr-defined]
        return _plugin_dispatched_inplace

    def record_forged_execution(
        self,
        local_kernel_key: str,
        *,
        compiled: bool = True,
        torch_mod: Any | None = None,
    ) -> None:
        self._registry.record_execution_hit(
            local_kernel_key, compiled=compiled, torch_mod=torch_mod
        )

    def record_fallback_execution(
        self,
        local_kernel_key: str,
        *,
        torch_mod: Any | None = None,
    ) -> None:
        self._registry.record_runtime_fallback(local_kernel_key, torch_mod=torch_mod)

    def record_shape_mismatch(self, local_kernel_key: str) -> None:
        self._registry.record_shape_mismatch(local_kernel_key)

    def get_key_telemetry(self, local_kernel_key: str) -> dict[str, int]:
        """Return per-key dispatch & fast/slow-path telemetry for plugin diagnostics."""
        key = str(local_kernel_key or "").strip()
        with self._registry._lock:
            st = self._registry._stats.get(key)
            stats_d = (
                st.to_dict() if st is not None else KernelKeyDispatchStats().to_dict()
            )
        path_d = self._registry.get_path_counters(key).get(
            key, {"fast_path_hits": 0, "slow_path_bind_triggers": 0}
        )
        eager_hits = int(stats_d["eager_hits"])
        compiled_hits = int(stats_d["compiled_hits"])
        graph_replays = int(stats_d["graph_bound_replays"])
        return {
            "forged_executions": eager_hits + compiled_hits + graph_replays,
            "compiled_hits": compiled_hits,
            "graph_replay_hits": graph_replays,
            "runtime_fallbacks": int(stats_d["runtime_fallbacks"]),
            "shape_mismatches": int(stats_d["shape_mismatches"]),
            "fast_path_hits": int(path_d.get("fast_path_hits", 0)),
            "slow_path_bind_triggers": int(path_d.get("slow_path_bind_triggers", 0)),
        }


class KernelDispatchRegistry:
    """Process-local registry for verified forged kernel overrides."""

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self._worker_boot_id = str(uuid.uuid4())
        self._rank: int | None = None
        self._status = KernelLoadStatus(configured=False)
        self._registered_targets: set[str] = set()
        self._disabled_keys: set[str] = set()
        self._stats: dict[str, KernelKeyDispatchStats] = {}
        self._path_counters: dict[str, DispatchPathCounters] = {}

    @property
    def worker_boot_id(self) -> str:
        with self._lock:
            return self._worker_boot_id

    def set_worker_identity(
        self, *, rank: int | None = None, worker_boot_id: str | None = None
    ) -> None:
        with self._lock:
            if rank is not None:
                self._rank = int(rank)
                self._status.rank = int(rank)
            if worker_boot_id:
                self._worker_boot_id = str(worker_boot_id)
                self._status.worker_boot_id = str(worker_boot_id)

    def _stats_for_unlocked(self, local_kernel_key: str) -> KernelKeyDispatchStats:
        st = self._stats.get(local_kernel_key)
        if st is None:
            st = KernelKeyDispatchStats()
            self._stats[local_kernel_key] = st
            self._status.dispatch_stats[local_kernel_key] = st
        return st

    def record_execution_hit(
        self,
        local_kernel_key: str,
        *,
        compiled: bool = False,
        torch_mod: Any | None = None,
    ) -> None:
        capturing, graph_obj = _is_stream_capturing(torch_mod)
        with self._lock:
            st = self._stats_for_unlocked(local_kernel_key)
            digest = self._status.dispatch_manifest_digest
            if capturing:
                st.graph_captures += 1
                if graph_obj is not None:
                    bound = getattr(graph_obj, "_gpustack_bound_kernels", None)
                    if isinstance(bound, list):
                        bound.append((local_kernel_key, digest, True))
            else:
                st.applicable_invocations += 1
                if compiled:
                    st.compiled_hits += 1
                else:
                    st.eager_hits += 1

    def record_compile_bypass(
        self, local_kernel_key: str, *, torch_mod: Any | None = None
    ) -> None:
        capturing, graph_obj = _is_stream_capturing(torch_mod)
        with self._lock:
            st = self._stats_for_unlocked(local_kernel_key)
            st.compile_bypasses += 1
            digest = self._status.dispatch_manifest_digest
            if capturing:
                if graph_obj is not None:
                    bound = getattr(graph_obj, "_gpustack_bound_kernels", None)
                    if isinstance(bound, list):
                        bound.append((local_kernel_key, digest, False))
            else:
                st.applicable_invocations += 1

    def record_shape_mismatch(self, local_kernel_key: str) -> None:
        with self._lock:
            st = self._stats_for_unlocked(local_kernel_key)
            st.shape_mismatches += 1

    def _path_counters_for_unlocked(
        self, local_kernel_key: str
    ) -> DispatchPathCounters:
        ctr = self._path_counters.get(local_kernel_key)
        if ctr is None:
            ctr = DispatchPathCounters()
            self._path_counters[local_kernel_key] = ctr
            self._status.path_counters[local_kernel_key] = ctr
        return ctr

    def record_fast_path_hit(self, local_kernel_key: str) -> None:
        with self._lock:
            self._path_counters_for_unlocked(local_kernel_key).fast_path_hits += 1

    def record_slow_path_bind_trigger(self, local_kernel_key: str) -> None:
        with self._lock:
            self._path_counters_for_unlocked(
                local_kernel_key
            ).slow_path_bind_triggers += 1

    def get_path_counters(
        self, local_kernel_key: str | None = None
    ) -> dict[str, dict[str, int]]:
        with self._lock:
            snap = self._status._collect_path_counters_snapshot()
            for key, ctr in self._path_counters.items():
                if key not in snap:
                    snap[key] = ctr.to_dict()
        if local_kernel_key is not None:
            k = str(local_kernel_key).strip()
            return {k: snap[k]} if k in snap else {}
        return {k: snap[k] for k in sorted(snap)}

    def collect_plugin_post_deploy_diagnostics(
        self,
        *,
        handle: Any | None = None,
        engine_ctx: Any = None,
        plugin: LoadedEnginePlugin | None = None,
    ) -> dict[str, Any]:
        """Safely invoke active plugin collect_post_deploy_diagnostics (fail-open -> {})."""
        if plugin is not None:
            return _invoke_plugin_diagnostics(plugin, handle, engine_ctx)
        with self._lock:
            bindings = list(self._status.plugin_diagnostic_bindings)
            status = self._status
        return status._collect_diagnostics_snapshot(bindings)

    def record_runtime_fallback(
        self, local_kernel_key: str, *, torch_mod: Any | None = None
    ) -> None:
        capturing, graph_obj = _is_stream_capturing(torch_mod)
        with self._lock:
            st = self._stats_for_unlocked(local_kernel_key)
            st.runtime_fallbacks += 1
            digest = self._status.dispatch_manifest_digest
            if capturing:
                if graph_obj is not None:
                    bound = getattr(graph_obj, "_gpustack_bound_kernels", None)
                    if isinstance(bound, list):
                        bound.append((local_kernel_key, digest, False))
            else:
                st.applicable_invocations += 1

    def record_graph_replay(
        self, bound_entries: list[tuple[str, str | None, bool]]
    ) -> None:
        with self._lock:
            if not self._status.configured:
                return
            cur_digest = self._status.dispatch_manifest_digest
            for key, captured_digest, is_forged in bound_entries:
                if captured_digest != cur_digest:
                    continue
                st = self._stats_for_unlocked(key)
                st.applicable_invocations += 1
                if is_forged and key not in self._disabled_keys:
                    st.graph_bound_replays += 1

    @property
    def status(self) -> KernelLoadStatus:
        with self._lock:
            return self._status

    def load_from_env(
        self,
        *,
        engine: str | None = None,
        engine_version: str | None = None,
        manufacturer: str | None = None,
        architecture: str | None = None,
        force: bool = False,
    ) -> KernelLoadStatus:
        artifact_dir = os.environ.get(ENV_KERNEL_ARTIFACT_DIR, "").strip()
        if not artifact_dir:
            with self._lock:
                if force:
                    self._status = KernelLoadStatus(configured=False)
                    self._disabled_keys.clear()
                return self._status

        with self._lock:
            if (
                not force
                and self._status.configured
                and self._status.artifact_dir == artifact_dir
            ):
                return self._status

        resolved_engine = (
            engine or os.environ.get("GPUSTACK_ENGINE_SENTINEL_ENGINE") or None
        )
        resolved_version = (
            engine_version or os.environ.get("GPUSTACK_ENGINE_VERSION") or None
        )
        resolved_mfr = (
            manufacturer or os.environ.get("GPUSTACK_HARDWARE_MANUFACTURER") or None
        )
        resolved_arch = (
            architecture or os.environ.get("GPUSTACK_HARDWARE_ARCHITECTURE") or None
        )

        loaded = load_kernel_dispatch_manifest(
            artifact_dir,
            engine=resolved_engine,
            engine_version=resolved_version,
            manufacturer=resolved_mfr,
            architecture=resolved_arch,
        )
        patch_torch_cuda_graph()
        if loaded.max_workspace_bytes > 0 and "torch" in sys.modules:
            tmod = sys.modules.get("torch")
            cuda_mod = getattr(tmod, "cuda", None) if tmod is not None else None
            is_avail = getattr(cuda_mod, "is_available", None)
            if callable(is_avail):
                with contextlib.suppress(Exception):
                    if bool(is_avail()):
                        cur_dev_fn = getattr(cuda_mod, "current_device", None)
                        dev_idx = int(cur_dev_fn()) if callable(cur_dev_fn) else 0
                        preallocate_kernel_workspaces(
                            loaded,
                            device_ids=(dev_idx,),
                            torch_module=tmod,
                        )
        with self._lock:
            prev_digest = self._status.dispatch_manifest_digest
            if force or prev_digest != loaded.dispatch_manifest_digest:
                self._stats = {
                    k: KernelKeyDispatchStats() for k in loaded.loaded_kernel_keys
                }
                self._path_counters = {}
            else:
                for k in loaded.loaded_kernel_keys:
                    self._stats.setdefault(k, KernelKeyDispatchStats())
            loaded.worker_boot_id = self._worker_boot_id
            loaded.rank = self._rank
            loaded.dispatch_stats = self._stats
            loaded.path_counters = self._path_counters
            self._status = loaded
            if force:
                self._disabled_keys.clear()
            return self._status

    def get_override_for_family(self, op_family: str) -> LoadedKernelOverride | None:
        with self._lock:
            for override in self._status.overrides.values():
                if (
                    override.op_family == op_family
                    and override.dispatchable
                    and override.local_kernel_key not in self._disabled_keys
                ):
                    return override
            return None

    def is_override_disabled(self, local_kernel_key: str) -> bool:
        with self._lock:
            return local_kernel_key in self._disabled_keys

    def record_runtime_error(
        self,
        local_kernel_key: str,
        error_code: str = UNSUPPORTED_KERNEL_ARTIFACT_ERROR,
    ) -> bool:
        """Disable a failing override and record kernel_load_error; returns True on first failure."""
        with self._lock:
            first_failure = local_kernel_key not in self._disabled_keys
            self._disabled_keys.add(local_kernel_key)
            if self._status.configured and not self._status.kernel_load_error:
                self._status.kernel_load_error = error_code
            return first_failure

    def mark_target_hooked(self, target_name: str) -> None:
        with self._lock:
            self._registered_targets.add(target_name)

    def register_plugin_dispatch_handle(
        self,
        handle: Any,
        *,
        plugin: LoadedEnginePlugin | None = None,
        engine_ctx: Any = None,
    ) -> None:
        if handle is None:
            return
        raw_handle = handle
        if isinstance(handle, Mapping) and handle.get("handle") is not None:
            handle = handle["handle"]
        with self._lock:
            if handle not in self._status.plugin_dispatch_handles:
                self._status.plugin_dispatch_handles.append(handle)
            if plugin is not None:
                replaced = False
                for idx, (existing_p, existing_h, existing_ctx) in enumerate(
                    self._status.plugin_diagnostic_bindings
                ):
                    if existing_p is plugin and existing_h is raw_handle:
                        self._status.plugin_diagnostic_bindings[idx] = (
                            plugin,
                            raw_handle,
                            engine_ctx if engine_ctx is not None else existing_ctx,
                        )
                        replaced = True
                        break
                if not replaced:
                    self._status.plugin_diagnostic_bindings.append(
                        (plugin, raw_handle, engine_ctx)
                    )

    def install_plugin_dispatch(
        self,
        engine_ctx: Any = None,
        *,
        plugin: LoadedEnginePlugin | None = None,
        device_launcher_adapter: PluginDeviceLauncherAdapter | None = None,
    ) -> Any:
        """Delegate runtime dispatch installation to an active ForgeEnginePlugin/v1."""
        try:
            active_plugin = plugin if plugin is not None else load_engine_plugin()
        except EnginePluginLoadError:
            with self._lock:
                if self._status.configured and not self._status.kernel_load_error:
                    self._status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
            raise
        if active_plugin is None:
            return None

        with self._lock:
            status = self._status
            manifest = status.dispatch_manifest
            if not status.configured or manifest is None or status.kernel_load_error:
                return None
            if not status.loaded_kernel_keys:
                return None
            manifest_copy = copy.deepcopy(manifest)
            entries = manifest_copy.get("entries")
            if isinstance(entries, list):
                for entry in entries:
                    if not isinstance(entry, dict):
                        continue
                    ekey = str(entry.get("localKernelKey") or "").strip()
                    ov = status.overrides.get(ekey)
                    if ov is not None and ov.const_axes and not entry.get("constAxes"):
                        entry["constAxes"] = dict(ov.const_axes)

        adapter = (
            device_launcher_adapter
            if device_launcher_adapter is not None
            else PluginDeviceLauncherAdapter(self, status)
        )
        handle = active_plugin.install_dispatch(engine_ctx, manifest_copy, adapter)
        if handle is not None:
            self.register_plugin_dispatch_handle(
                handle, plugin=active_plugin, engine_ctx=engine_ctx
            )
        return handle

    @property
    def registered_targets(self) -> frozenset[str]:
        with self._lock:
            return frozenset(self._registered_targets)

    def reset(self) -> None:
        with self._lock:
            self._worker_boot_id = str(uuid.uuid4())
            self._rank = None
            self._status = KernelLoadStatus(configured=False)
            self._registered_targets.clear()
            self._disabled_keys.clear()
            self._stats.clear()
            self._path_counters.clear()


_PROCESS_REGISTRY = KernelDispatchRegistry()


def get_process_kernel_registry() -> KernelDispatchRegistry:
    return _PROCESS_REGISTRY


def reset_process_kernel_registry() -> None:
    _PROCESS_REGISTRY.reset()


def ensure_process_kernels_loaded(
    *,
    engine: str | None = None,
    engine_version: str | None = None,
    manufacturer: str | None = None,
    architecture: str | None = None,
    force: bool = False,
) -> KernelLoadStatus:
    """Load kernel manifest lazily when GPUSTACK_KERNEL_ARTIFACT_DIR is set."""
    return _PROCESS_REGISTRY.load_from_env(
        engine=engine,
        engine_version=engine_version,
        manufacturer=manufacturer,
        architecture=architecture,
        force=force,
    )


def get_process_kernel_report(
    *,
    engine: str | None = None,
    engine_version: str | None = None,
    manufacturer: str | None = None,
    architecture: str | None = None,
) -> dict[str, Any]:
    """Return additive kernel report dict for the current process, or {} if unconfigured."""
    if not os.environ.get(ENV_KERNEL_ARTIFACT_DIR, "").strip():
        status = _PROCESS_REGISTRY.status
        return status.to_report() if status.configured else {}
    status = ensure_process_kernels_loaded(
        engine=engine,
        engine_version=engine_version,
        manufacturer=manufacturer,
        architecture=architecture,
    )
    return status.to_report()


def install_plugin_dispatch(
    engine_ctx: Any = None,
    *,
    plugin: LoadedEnginePlugin | None = None,
    device_launcher_adapter: PluginDeviceLauncherAdapter | None = None,
) -> Any:
    """Install active ForgeEnginePlugin/v1 dispatch against the process kernel registry."""
    return _PROCESS_REGISTRY.install_plugin_dispatch(
        engine_ctx,
        plugin=plugin,
        device_launcher_adapter=device_launcher_adapter,
    )


def _merge_stats_monotonic(a: dict[str, int], b: dict[str, int]) -> dict[str, int]:
    return {
        field_name: max(int(a.get(field_name, 0) or 0), int(b.get(field_name, 0) or 0))
        for field_name in DISPATCH_STAT_FIELDS
    }


def _sum_stats(a: dict[str, int], b: dict[str, int]) -> dict[str, int]:
    return {
        field_name: int(a.get(field_name, 0) or 0) + int(b.get(field_name, 0) or 0)
        for field_name in DISPATCH_STAT_FIELDS
    }


def aggregate_kernel_reports(reports: list[dict[str, Any]]) -> dict[str, Any]:
    """Aggregate per-rank kernel loader reports into a top-level summary."""
    present = [
        r
        for r in reports
        if isinstance(r, dict)
        and (
            "loaded_kernel_keys" in r
            or "dispatch_manifest_digest" in r
            or "kernel_load_error" in r
            or "kernel_dispatch_stats" in r
            or "kernel_dispatch_by_format" in r
            or "worker_ranks" in r
            or "plugin_post_deploy_diagnostics" in r
        )
    ]
    if not present:
        return {}

    key_sets = [
        set(r.get("loaded_kernel_keys") or ())
        for r in present
        if isinstance(r.get("loaded_kernel_keys"), list)
    ]
    common_keys = sorted(set.intersection(*key_sets)) if key_sets else []

    digests = [
        str(r["dispatch_manifest_digest"])
        for r in present
        if r.get("dispatch_manifest_digest")
    ]
    errors = [
        str(r["kernel_load_error"]) for r in present if r.get("kernel_load_error")
    ]

    # Deduplicate worker-rank snapshots by worker_boot_id (taking monotonic max per boot_id)
    # before summing across distinct GPU worker processes.
    by_boot_id: dict[str, dict[str, Any]] = {}
    anonymous_stats: list[dict[str, dict[str, int]]] = []
    anonymous_by_format: list[dict[str, dict[str, int]]] = []
    anonymous_diags: list[tuple[int | None, dict[str, Any]]] = []

    def _parse_stats_map(raw_map: Any) -> dict[str, dict[str, int]]:
        parsed_map: dict[str, dict[str, int]] = {}
        if isinstance(raw_map, dict):
            for k, v in raw_map.items():
                parsed_map[str(k)] = KernelKeyDispatchStats.from_dict(v).to_dict()
        return parsed_map

    def _ingest_worker_entry(entry: dict[str, Any]) -> None:
        w_bid = str(entry.get("worker_boot_id") or entry.get("boot_id") or "").strip()
        parsed_stats = _parse_stats_map(entry.get("kernel_dispatch_stats"))
        parsed_by_fmt = _parse_stats_map(entry.get("kernel_dispatch_by_format"))
        raw_diag = entry.get("plugin_post_deploy_diagnostics")
        parsed_diag: dict[str, Any] | None = (
            {k: copy.deepcopy(v) for k, v in raw_diag.items() if k != "by_rank"}
            if isinstance(raw_diag, dict) and raw_diag
            else None
        )
        rank_val = entry.get("rank", entry.get("rank_id"))
        rank_opt = (
            int(rank_val)
            if isinstance(rank_val, int) and not isinstance(rank_val, bool)
            else None
        )
        if not w_bid:
            if parsed_stats:
                anonymous_stats.append(parsed_stats)
            if parsed_by_fmt:
                anonymous_by_format.append(parsed_by_fmt)
            if parsed_diag:
                anonymous_diags.append((rank_opt, parsed_diag))
            return
        rank_int = rank_opt if rank_opt is not None else 0
        entry_digest = str(entry.get("dispatch_manifest_digest") or "").strip()
        existing = by_boot_id.get(w_bid)
        if existing is None:
            rec: dict[str, Any] = {
                "worker_boot_id": w_bid,
                "rank": rank_int,
                "loaded_kernel_keys": list(entry.get("loaded_kernel_keys") or ()),
                "kernel_dispatch_stats": parsed_stats,
            }
            if parsed_by_fmt:
                rec["kernel_dispatch_by_format"] = parsed_by_fmt
            if entry_digest:
                rec["dispatch_manifest_digest"] = entry_digest
            if parsed_diag:
                rec["plugin_post_deploy_diagnostics"] = parsed_diag
            by_boot_id[w_bid] = rec
        else:
            prev_digest = str(existing.get("dispatch_manifest_digest") or "").strip()
            if entry_digest and prev_digest and entry_digest != prev_digest:
                # Manifest digest rotated in-process; replace pre-rotation counters cleanly.
                existing["rank"] = rank_int
                existing["loaded_kernel_keys"] = list(
                    entry.get("loaded_kernel_keys") or ()
                )
                existing["dispatch_manifest_digest"] = entry_digest
                existing["kernel_dispatch_stats"] = parsed_stats
                if parsed_by_fmt:
                    existing["kernel_dispatch_by_format"] = parsed_by_fmt
                else:
                    existing.pop("kernel_dispatch_by_format", None)
                if parsed_diag:
                    existing["plugin_post_deploy_diagnostics"] = parsed_diag
                else:
                    existing.pop("plugin_post_deploy_diagnostics", None)
            else:
                if entry_digest and not prev_digest:
                    existing["dispatch_manifest_digest"] = entry_digest
                merged_kstats = dict(existing["kernel_dispatch_stats"])
                for k, v in parsed_stats.items():
                    if k in merged_kstats:
                        merged_kstats[k] = _merge_stats_monotonic(merged_kstats[k], v)
                    else:
                        merged_kstats[k] = dict(v)
                existing["kernel_dispatch_stats"] = merged_kstats
                if parsed_by_fmt:
                    merged_fmt = dict(existing.get("kernel_dispatch_by_format") or {})
                    for fmt_name, v in parsed_by_fmt.items():
                        if fmt_name in merged_fmt:
                            merged_fmt[fmt_name] = _merge_stats_monotonic(
                                merged_fmt[fmt_name], v
                            )
                        else:
                            merged_fmt[fmt_name] = dict(v)
                    existing["kernel_dispatch_by_format"] = merged_fmt
                if parsed_diag:
                    prev_diag = existing.get("plugin_post_deploy_diagnostics")
                    if isinstance(prev_diag, dict):
                        existing["plugin_post_deploy_diagnostics"] = (
                            _merge_same_boot_diagnostics(prev_diag, parsed_diag)
                        )
                    else:
                        existing["plugin_post_deploy_diagnostics"] = parsed_diag

    for r in present:
        nested = r.get("worker_ranks")
        if isinstance(nested, list) and nested:
            for item in nested:
                if isinstance(item, dict):
                    _ingest_worker_entry(item)
        elif (
            "kernel_dispatch_stats" in r
            or "kernel_dispatch_by_format" in r
            or "worker_boot_id" in r
            or "plugin_post_deploy_diagnostics" in r
        ):
            _ingest_worker_entry(r)

    summed_stats: dict[str, dict[str, int]] = {}
    summed_by_format: dict[str, dict[str, int]] = {}
    ordered_workers = sorted(
        by_boot_id.values(),
        key=lambda item: (int(item["rank"]), str(item["worker_boot_id"])),
    )
    diag_entries: list[tuple[int | None, str | None, dict[str, Any]]] = []
    for w_entry in ordered_workers:
        for k, v in w_entry["kernel_dispatch_stats"].items():
            summed_stats[k] = (
                _sum_stats(summed_stats[k], v) if k in summed_stats else dict(v)
            )
        for fmt_name, v in (w_entry.get("kernel_dispatch_by_format") or {}).items():
            summed_by_format[fmt_name] = (
                _sum_stats(summed_by_format[fmt_name], v)
                if fmt_name in summed_by_format
                else dict(v)
            )
        w_diag = w_entry.get("plugin_post_deploy_diagnostics")
        if isinstance(w_diag, dict) and w_diag:
            diag_entries.append(
                (int(w_entry["rank"]), str(w_entry["worker_boot_id"]), w_diag)
            )
    for anon in anonymous_stats:
        for k, v in anon.items():
            summed_stats[k] = (
                _sum_stats(summed_stats[k], v) if k in summed_stats else dict(v)
            )
    for anon_fmt in anonymous_by_format:
        for fmt_name, v in anon_fmt.items():
            summed_by_format[fmt_name] = (
                _sum_stats(summed_by_format[fmt_name], v)
                if fmt_name in summed_by_format
                else dict(v)
            )
    for rank_opt, anon_diag in anonymous_diags:
        diag_entries.append((rank_opt, None, anon_diag))

    out: dict[str, Any] = {"loaded_kernel_keys": common_keys}
    if digests:
        unique_digests = sorted(set(digests))
        if len(unique_digests) == 1:
            out["dispatch_manifest_digest"] = unique_digests[0]
        else:
            out["dispatch_manifest_digest"] = unique_digests[0]
            if not errors:
                errors.append(UNSUPPORTED_KERNEL_ARTIFACT_ERROR)
    if errors:
        out["kernel_load_error"] = errors[0]
    if summed_stats:
        out["kernel_dispatch_stats"] = {
            k: summed_stats[k] for k in sorted(summed_stats)
        }
    if summed_by_format:
        out["kernel_dispatch_by_format"] = {
            k: summed_by_format[k] for k in sorted(summed_by_format)
        }
    if ordered_workers:
        out["worker_ranks"] = ordered_workers
    merged_diags = _merge_cross_rank_diagnostics(diag_entries)
    if merged_diags:
        out["plugin_post_deploy_diagnostics"] = merged_diags
    return out


def discover_runtime_hookable_op_families(
    engine: str | None,
) -> frozenset[str] | None:
    """Op-agnostic sentinel delegates hook discovery to the staged ForgeEnginePlugin/v1."""
    del engine
    return None


def _attach_plugin_lifecycle_hook(
    mod: Any,
    *,
    target_name: str,
    engine: str,
    class_names: tuple[str, ...],
) -> KernelLoadStatus:
    """Load manifest and wrap runner model-load lifecycle to delegate dispatch to ForgeEnginePlugin/v1."""
    # Activate passive FX graph observer in GPU worker processes even before any kernel artifact exists.
    try:
        from gpustack_engine_sentinel.fx_observer import install_fx_observer

        install_fx_observer()
    except Exception:
        LOGGER.debug("FX observer setup skipped", exc_info=True)

    status = ensure_process_kernels_loaded(engine=engine)
    if mod is None or not status.configured:
        return status

    try:
        patch_torch_cuda_graph()
    except Exception:
        LOGGER.debug("CUDA graph capture hook setup skipped", exc_info=True)

    if not status.loaded_kernel_keys or status.kernel_load_error:
        return status

    for cls_name in class_names:
        runner_cls = getattr(mod, cls_name, None)
        if not isinstance(runner_cls, type):
            continue
        orig_load = getattr(runner_cls, "load_model", None)
        if not callable(orig_load) or getattr(
            orig_load, "_gpustack_plugin_wrapped", False
        ):
            continue

        def _make_wrapped(
            orig_fn: Callable[..., Any],
            eng: str,
            tgt: str,
        ) -> Callable[..., Any]:
            def _wrapped_load_model(self: Any, *args: Any, **kwargs: Any) -> Any:
                try:
                    preallocate_kernel_workspaces(
                        _PROCESS_REGISTRY.status,
                        registry=_PROCESS_REGISTRY,
                    )
                except Exception:
                    LOGGER.debug(
                        "Pre-load workspace preallocation skipped", exc_info=True
                    )
                try:
                    install_plugin_dispatch(
                        {
                            "engine": eng,
                            "target": tgt,
                            "model_runner": self,
                            "model": None,
                            "phase": "pre_load",
                            "torch_mod": sys.modules.get("torch"),
                        }
                    )
                except Exception:
                    LOGGER.warning(
                        "ForgeEnginePlugin/v1 pre-load install_dispatch failed on %s; falling back to stock engine",
                        tgt,
                        exc_info=True,
                    )
                result = orig_fn(self, *args, **kwargs)
                try:
                    preallocate_kernel_workspaces(
                        _PROCESS_REGISTRY.status,
                        registry=_PROCESS_REGISTRY,
                    )
                except Exception:
                    LOGGER.debug("Workspace preallocation skipped", exc_info=True)
                try:
                    install_plugin_dispatch(
                        {
                            "engine": eng,
                            "target": tgt,
                            "model_runner": self,
                            "model": getattr(self, "model", None),
                            "phase": "post_load",
                            "torch_mod": sys.modules.get("torch"),
                        }
                    )
                except Exception:
                    LOGGER.warning(
                        "ForgeEnginePlugin/v1 post-load install_dispatch failed on %s; falling back to stock engine",
                        tgt,
                        exc_info=True,
                    )
                return result

            _wrapped_load_model._gpustack_plugin_wrapped = True  # type: ignore[attr-defined]
            return _wrapped_load_model

        try:
            runner_cls.load_model = _make_wrapped(orig_load, engine, target_name)  # type: ignore[attr-defined]
            _PROCESS_REGISTRY.record_target(target_name)
        except Exception:
            LOGGER.debug(
                "Could not wrap %s.load_model for plugin dispatch",
                cls_name,
                exc_info=True,
            )

    return _PROCESS_REGISTRY.status


def patch_vllm_gpu_model_runner_module(mod: Any) -> KernelLoadStatus:
    """Lazy post-import lifecycle hook for vllm.v1.worker.gpu_model_runner."""
    return _attach_plugin_lifecycle_hook(
        mod,
        target_name="vllm.v1.worker.gpu_model_runner",
        engine="vLLM",
        class_names=("GPUModelRunner",),
    )


def patch_sglang_model_runner_module(mod: Any) -> KernelLoadStatus:
    """Lazy post-import lifecycle hook for sglang.srt.model_executor.model_runner."""
    return _attach_plugin_lifecycle_hook(
        mod,
        target_name="sglang.srt.model_executor.model_runner",
        engine="SGLang",
        class_names=("ModelRunner",),
    )


__all__ = [
    "ARTIFACT_FORMAT_DEVICE_AOT",
    "ARTIFACT_FORMAT_PYTHON_SOURCE",
    "DEFAULT_KERNEL_ARTIFACT_DIR",
    "DISPATCH_STAT_FIELDS",
    "ENV_KERNEL_ENABLE_DEVICE_AOT",
    "ENV_KERNEL_MAX_WORKSPACE_BYTES",
    "UNSUPPORTED_KERNEL_ARTIFACT_ERROR",
    "DeviceAotKernelOverride",
    "DeviceAotLaunchContract",
    "DispatchPathCounters",
    "KernelDispatchRegistry",
    "KernelKeyDispatchStats",
    "KernelLoadStatus",
    "LaunchContractError",
    "LoadedKernelOverride",
    "PluginDeviceLauncherAdapter",
    "aggregate_kernel_reports",
    "arch_compatible",
    "discover_runtime_hookable_op_families",
    "ensure_process_kernels_loaded",
    "get_process_kernel_registry",
    "get_process_kernel_report",
    "install_plugin_dispatch",
    "is_device_aot_enabled",
    "is_ep_masked_moe_grouped_gemm",
    "load_kernel_dispatch_manifest",
    "normalize_arch",
    "patch_sglang_model_runner_module",
    "patch_torch_cuda_graph",
    "patch_vllm_gpu_model_runner_module",
    "preallocate_kernel_workspaces",
    "reset_process_kernel_registry",
]
