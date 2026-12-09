"""Lazy startup kernel dispatch loader reading /var/lib/gpustack/kernels/dispatch-manifest.json."""

from __future__ import annotations

import contextlib
import copy
import hashlib
import importlib.util
import inspect
import json
import logging
import os
import re
import stat
import sys
import threading
import uuid
from collections.abc import Callable, Mapping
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
from gpustack_engine_sentinel.plugin_host import (
    LoadedEnginePlugin,
    load_engine_plugin,
)
from gpustack_engine_sentinel.probe import (
    ALLOWED_OP_FAMILIES,
    CAPTURE_UNIT_OP_FAMILIES,
    canonical_engine_name,
    classify_op_family,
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
from gpustack_engine_sentinel.verifier_families.moe_gemm import (
    M2_OP_FAMILIES,
    OP_FP8_BLOCK_SCALED_GEMM,
    OP_MOE_GROUPED_GEMM,
    supports_fp8_block_scaled_gemm,
)

LOGGER = logging.getLogger(__name__)
UNSUPPORTED_KERNEL_ARTIFACT_ERROR = "unsupported_kernel_artifact"

_NVIDIA_DOT_COMCAP_RE = re.compile(r"^(\d+)\.(\d+)([a-z]*)$")
_NVIDIA_SM_OR_COMPUTE_RE = re.compile(r"^(?:sm|compute)_(\d+)([a-z]*)$")
_DEF_NUMERIC_SUFFIX_RE = re.compile(r"_(\d{1,6})$")
_CAMEL_TO_SNAKE_1 = re.compile(r"(.)([A-Z][a-z]+)")
_CAMEL_TO_SNAKE_2 = re.compile(r"([a-z0-9])([A-Z])")
_DISPATCH_METHOD_NAMES: tuple[str, ...] = (
    "forward_cuda",
    "forward_hip",
    "forward_oot",
    "forward_native",
)
_DISPATCH_GUARD = threading.local()
_GRAPH_CAPTURE_TLS = threading.local()
_REGISTERED_CUSTOM_OPS: dict[str, Any] = {}
_CUSTOM_OP_LOCK = threading.Lock()
_COMPILED_FALLBACK = object()
_ELF_MAGIC = b"\x7fELF"
_SHA256_RE = re.compile(r"^sha256:[a-f0-9]{64}$")
_IR_HASH16_RE = re.compile(r"^[a-f0-9]{16}$")
CUSTOM_OP_SUPPORTED_FAMILIES: frozenset[str] = ALLOWED_OP_FAMILIES | M2_OP_FAMILIES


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
        "int8": "int8",
        "int16": "int16",
        "int32": "int32",
        "int64": "int64",
        "uint8": "uint8",
        "bool": "bool",
    }
    attr = mapping.get(dlpack_dtype)
    return getattr(torch_mod, attr, None) if attr and torch_mod is not None else None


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


def _allocate_device_aot_output(
    op_family: str,
    primary_input: Any,
    out_dtype: str,
    *,
    scalars: Mapping[str, int | float],
    torch_mod: Any | None,
    output_name: str = "",
    in_tensors: tuple[Any, ...] | list[Any] = (),
) -> Any:
    shape = _tensor_shape_tuple(primary_input)
    if shape is None:
        raise _DeviceAotShapeMismatch(
            "Missing primary input shape for output allocation"
        )
    out_name_l = output_name.strip().lower()
    if op_family == "activation_quant" and shape:
        half = shape[-1] // 2
        out_shape: tuple[int, ...] = (*shape[:-1], half if half > 0 else shape[-1])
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

    def load_callable(self) -> Callable[..., Any]:
        """Lazily import and return the override callable inside worker execution only."""
        if not _validate_python_source_file(self.library_path):
            raise ImportError(
                f"Refusing to load non-Python or ELF artifact {self.library_path}"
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
        has_simple_outputs = all(
            ob.alias_of is None and ob.role != "optional_tensor" for ob in abi.outputs
        )
        can_alias_fused_residual = (
            op_family == "fused_add_rmsnorm"
            and len(abi.outputs) == 2
            and abi.outputs[1].alias_of is None
            and abi.outputs[1].role != "optional_tensor"
            and n_inputs >= 2
        )
        # Per-(bucket_idx, dev_id) bitwise-verified alias cache: absent=unchecked, True=safe, False=unsafe.
        alias_residual_state: dict[tuple[int, int], bool] = {}
        launch_table = self.launch_table
        bucket_axis_name = launch_table.buckets[0].axis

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
                )
                sep_out1 = _allocate_device_aot_output(
                    op_family,
                    primary,
                    abi.outputs[1].dtype,
                    scalars=scalar_vals,
                    torch_mod=torch_module,
                    output_name=abi.outputs[1].name,
                    in_tensors=in_tensors,
                )
                alias_out0 = _allocate_device_aot_output(
                    op_family,
                    primary,
                    abi.outputs[0].dtype,
                    scalars=scalar_vals,
                    torch_mod=torch_module,
                    output_name=abi.outputs[0].name,
                    in_tensors=in_tensors,
                )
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
            verified_aliases: dict[int, int] | None = None
            capturing, _ = _is_stream_capturing(torch_module)
            if (
                not kwargs
                and n_inputs <= len(args) <= n_inputs + n_scalars
                and has_simple_outputs
            ):
                in_tensors = list(args[:n_inputs])
                scalar_vals: dict[str, int | float] = {}
                for idx, (sname, is_float, default_v) in enumerate(scalar_specs):
                    raw_v = (
                        args[n_inputs + idx]
                        if (n_inputs + idx) < len(args)
                        else default_v
                    )
                    scalar_vals[sname] = float(raw_v) if is_float else int(raw_v)
                primary = next((t for t in in_tensors if t is not None), None)
                dev_id = 0
                if primary is not None:
                    dev_obj = getattr(primary, "device", None)
                    dev_idx = getattr(dev_obj, "index", None)
                    if isinstance(dev_idx, int) and dev_idx >= 0:
                        dev_id = dev_idx

                use_residual_alias = False
                if can_alias_fused_residual and _can_alias_fused_add_residual(
                    in_tensors[0], in_tensors[1], abi.outputs[1], torch_module
                ):
                    bucket_idx = _resolve_alias_bucket_index(in_tensors, scalar_vals)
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
                        )
                        for ob in abi.outputs
                    ]
                    fresh_outs = True
            else:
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
                for ob in abi.outputs:
                    if ob.alias_of is not None:
                        out_tensors.append(in_tensors[ob.alias_of])
                    elif (
                        ob.name in bound.arguments
                        and bound.arguments[ob.name] is not None
                    ):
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
                            )
                        )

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
        return _device_aot_dispatch


def _read_nonneg_int_attr(obj: Any, *names: str) -> int:
    for name in names:
        val = obj.get(name) if isinstance(obj, Mapping) else getattr(obj, name, None)
        if val is not None and not isinstance(val, bool):
            with contextlib.suppress(TypeError, ValueError):
                return max(0, int(val))
    return 0


def _normalize_plugin_stats_entry(raw: Any) -> dict[str, int]:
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
        compiled_hits += forged_exec - explicit_forged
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


def _extract_plugin_handle_stats(handle: Any) -> dict[str, dict[str, int]]:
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
            out[single_key.strip()] = _normalize_plugin_stats_entry(payload)
            return out
        for key, val in payload.items():
            if not isinstance(key, str) or not key.strip():
                continue
            if isinstance(val, Mapping) or hasattr(val, "__dict__"):
                out[key.strip()] = _normalize_plugin_stats_entry(val)
        return out

    single_key_attr = getattr(payload, "local_kernel_key", None) or getattr(
        payload, "localKernelKey", None
    )
    if isinstance(single_key_attr, str) and single_key_attr.strip():
        out[single_key_attr.strip()] = _normalize_plugin_stats_entry(payload)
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
        stats_dict = dict(sorted(raw_stats_items, key=lambda kv: kv[0]))
        for handle in handles_snapshot:
            for key, plugin_counters in _extract_plugin_handle_stats(handle).items():
                if key in stats_dict:
                    stats_dict[key] = _sum_stats(stats_dict[key], plugin_counters)
                else:
                    stats_dict[key] = dict(plugin_counters)
        stats_dict = dict(sorted(stats_dict.items(), key=lambda kv: kv[0]))
        if self.worker_boot_id:
            out["worker_boot_id"] = self.worker_boot_id
        if self.rank is not None:
            out["rank"] = int(self.rank)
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

    m = _DEF_NUMERIC_SUFFIX_RE.search(definition)
    if m is not None:
        dim_val = int(m.group(1))
        if 0 < dim_val < 1_000_000:
            if op_family in (
                "rmsnorm",
                "fused_add_rmsnorm",
                "layernorm",
                "activation_quant",
                "moe_permute_unpermute",
                "custom_elementwise_fusion",
                OP_MOE_GROUPED_GEMM,
                OP_FP8_BLOCK_SCALED_GEMM,
            ):
                return {"hidden_size": dim_val}
            if op_family in (
                "rope_kv_append",
                "paged_attention",
                "ragged_prefill_attention",
                "mla_local",
                "linear_attention_recurrent",
            ):
                return {"head_dim": dim_val}
            if op_family == "moe_router_topk":
                return {"num_experts_local": dim_val}
            if op_family in ("sampling_logits", "speculative_verify"):
                return {"vocab_size_local": dim_val}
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

    if allow_capture_units is None:
        has_capture_entry = any(
            isinstance(e, dict)
            and isinstance(e.get("localKernelKey"), str)
            and len(e["localKernelKey"].strip().split("/")) == 6
            and e["localKernelKey"].strip().split("/")[4].strip().lower()
            in CAPTURE_UNIT_OP_FAMILIES
            for e in entries
        )
        if has_capture_entry:
            try:
                capture_units_allowed = load_engine_plugin() is not None
            except EnginePluginLoadError:
                status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
                return status
        else:
            capture_units_allowed = False
    else:
        capture_units_allowed = bool(allow_capture_units)

    eff_mfr = (
        str(manufacturer or compat.get("manufacturer") or "").strip().lower() or None
    )
    eff_arch = str(architecture or compat.get("architecture") or "").strip() or None
    fp8_arch_supported = supports_fp8_block_scaled_gemm(eff_arch, manufacturer=eff_mfr)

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
                allow_fp8_block_scaled=fp8_arch_supported,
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
        is_valid_capture = capture_units_allowed and op_fam in CAPTURE_UNIT_OP_FAMILIES
        is_valid_m2 = op_fam == OP_MOE_GROUPED_GEMM or (
            op_fam == OP_FP8_BLOCK_SCALED_GEMM
            and fp8_arch_supported
            and supports_fp8_block_scaled_gemm(
                parsed["architecture"], manufacturer=parsed["manufacturer"]
            )
        )
        if (
            op_fam not in ALLOWED_OP_FAMILIES
            and not is_valid_m2
            and not is_valid_capture
        ) or is_excluded_operator(
            op_fam,
            arch=parsed["architecture"],
            manufacturer=parsed["manufacturer"],
            allow_fp8_block_scaled=fp8_arch_supported,
        ):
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
        if dps and parsed["op_family"] not in M2_OP_FAMILIES:
            status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
            status.skipped_kernel_keys.append(raw_key)
            continue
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
    """Safe adapter exposing verified DeviceLauncher backends to ForgeEnginePlugin/v1.

    Strictly admits verified, non-disabled ``DeviceAotKernelOverride`` artifacts so serving
    Pods never execute untrusted arbitrary Python kernel files through a plugin.
    """

    def __init__(
        self,
        registry: KernelDispatchRegistry,
        status: KernelLoadStatus,
    ) -> None:
        self._registry = registry
        self._status = status

    def list_keys(self) -> list[str]:
        """Return sorted verified, dispatchable device_aot localKernelKeys."""
        return sorted(
            key
            for key, ov in self._status.overrides.items()
            if isinstance(ov, DeviceAotKernelOverride)
            and ov.dispatchable
            and not self._registry.is_override_disabled(key)
        )

    def get_override(self, local_kernel_key: str) -> DeviceAotKernelOverride | None:
        """Return a verified, non-disabled DeviceAotKernelOverride, or None."""
        key = str(local_kernel_key or "").strip()
        if not key or self._registry.is_override_disabled(key):
            return None
        ov = self._status.overrides.get(key)
        if not isinstance(ov, DeviceAotKernelOverride) or not ov.dispatchable:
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
        if ov is None:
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
    ) -> Callable[..., Any]:
        """Build a metered device_aot callable with automatic stock fallback."""
        ov = self.get_override(local_kernel_key)
        if ov is None:
            raise ValueError(
                f"No verified dispatchable device_aot override for {local_kernel_key!r}"
            )
        inner = ov.load_callable(
            backend=backend,
            torch_module=torch_module,
            workspace_allocator=workspace_allocator,
        )
        key = ov.local_kernel_key

        def _plugin_dispatched(*args: Any, **kwargs: Any) -> Any:
            if self._registry.is_override_disabled(key):
                self._registry.record_runtime_fallback(key, torch_mod=torch_module)
                if callable(stock_fallback):
                    return stock_fallback(*args, **kwargs)
                raise RuntimeError(f"Kernel override {key!r} is disabled")
            try:
                out = inner(*args, **kwargs)
            except _DeviceAotShapeMismatch:
                self._registry.record_shape_mismatch(key)
                self._registry.record_runtime_fallback(key, torch_mod=torch_module)
                if callable(stock_fallback):
                    return stock_fallback(*args, **kwargs)
                raise
            except Exception:
                self._registry.record_runtime_fallback(key, torch_mod=torch_module)
                if callable(stock_fallback):
                    return stock_fallback(*args, **kwargs)
                raise
            self._registry.record_execution_hit(
                key, compiled=True, torch_mod=torch_module
            )
            return out

        return _plugin_dispatched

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
            else:
                for k in loaded.loaded_kernel_keys:
                    self._stats.setdefault(k, KernelKeyDispatchStats())
            loaded.worker_boot_id = self._worker_boot_id
            loaded.rank = self._rank
            loaded.dispatch_stats = self._stats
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

    def register_plugin_dispatch_handle(self, handle: Any) -> None:
        if handle is None:
            return
        if isinstance(handle, Mapping) and handle.get("handle") is not None:
            handle = handle["handle"]
        with self._lock:
            if handle not in self._status.plugin_dispatch_handles:
                self._status.plugin_dispatch_handles.append(handle)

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

        adapter = (
            device_launcher_adapter
            if device_launcher_adapter is not None
            else PluginDeviceLauncherAdapter(self, status)
        )
        handle = active_plugin.install_dispatch(engine_ctx, manifest_copy, adapter)
        if handle is not None:
            self.register_plugin_dispatch_handle(handle)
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


_PROCESS_REGISTRY = KernelDispatchRegistry()


def get_process_kernel_registry() -> KernelDispatchRegistry:
    return _PROCESS_REGISTRY


def reset_process_kernel_registry() -> None:
    _PROCESS_REGISTRY.reset()
    with _CUSTOM_OP_LOCK:
        _REGISTERED_CUSTOM_OPS.clear()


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
        if not w_bid:
            if parsed_stats:
                anonymous_stats.append(parsed_stats)
            if parsed_by_fmt:
                anonymous_by_format.append(parsed_by_fmt)
            return
        rank_val = entry.get("rank", entry.get("rank_id", 0))
        rank_int = (
            int(rank_val)
            if isinstance(rank_val, int) and not isinstance(rank_val, bool)
            else 0
        )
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
        ):
            _ingest_worker_entry(r)

    summed_stats: dict[str, dict[str, int]] = {}
    summed_by_format: dict[str, dict[str, int]] = {}
    for w_entry in by_boot_id.values():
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
    if by_boot_id:
        out["worker_ranks"] = sorted(
            by_boot_id.values(),
            key=lambda item: (int(item["rank"]), str(item["worker_boot_id"])),
        )
    return out


def _safe_register_override(
    register_fn: Callable[[str, LoadedKernelOverride], Any],
    family: str,
    override: LoadedKernelOverride,
    target_name: str,
) -> None:
    try:
        register_fn(family, override)
    except Exception:
        LOGGER.warning(
            "Failed registering forged override %s on %s",
            override.local_kernel_key,
            target_name,
            exc_info=True,
        )


def _tensor_shape_tuple(obj: Any) -> tuple[int, ...] | None:
    shape = getattr(obj, "shape", None)
    if shape is None:
        return None
    try:
        dims = tuple(int(d) for d in shape)
    except (TypeError, ValueError):
        return None
    return dims


def _find_primary_tensor(
    op_family: str, args: tuple[Any, ...], kwargs: dict[str, Any]
) -> Any:
    if op_family == "rope_kv_append":
        if len(args) >= 2:
            s0 = _tensor_shape_tuple(args[0])
            s1 = _tensor_shape_tuple(args[1])
            if s1 is not None and (s0 is None or len(s0) <= 1):
                return args[1]
        if "query" in kwargs and _tensor_shape_tuple(kwargs["query"]) is not None:
            return kwargs["query"]
        if "q" in kwargs and _tensor_shape_tuple(kwargs["q"]) is not None:
            return kwargs["q"]
    for item in args:
        if _tensor_shape_tuple(item) is not None:
            return item
    for item in kwargs.values():
        if _tensor_shape_tuple(item) is not None:
            return item
    return None


def _find_rope_key_tensor(args: tuple[Any, ...], kwargs: dict[str, Any]) -> Any:
    if len(args) >= 3:
        s0 = _tensor_shape_tuple(args[0])
        s2 = _tensor_shape_tuple(args[2])
        if s2 is not None and (s0 is None or len(s0) <= 1):
            return args[2]
    if len(args) >= 2:
        s0 = _tensor_shape_tuple(args[0])
        s1 = _tensor_shape_tuple(args[1])
        if s0 is not None and len(s0) >= 2 and s1 is not None:
            return args[1]
    if "key" in kwargs and _tensor_shape_tuple(kwargs["key"]) is not None:
        return kwargs["key"]
    if "k" in kwargs and _tensor_shape_tuple(kwargs["k"]) is not None:
        return kwargs["k"]
    return None


def _tensor_matches_head_count(
    t_shape: tuple[int, ...] | None, expected: int, hd: Any
) -> bool:
    if not t_shape:
        return False
    if len(t_shape) >= 3:
        return t_shape[-2] == expected
    return isinstance(hd, int) and hd > 0 and t_shape[-1] == expected * hd


def _matches_const_axes(
    override: LoadedKernelOverride,
    op_family: str,
    instance: Any,
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
) -> bool:
    if not override.const_axes:
        return True
    primary = _find_primary_tensor(op_family, args, kwargs)
    shape = _tensor_shape_tuple(primary)

    for axis_name, expected in override.const_axes.items():
        ax = axis_name.lower()
        if ax in ("hidden_size", "num_experts_local", "vocab_size_local"):
            if shape:
                if shape[-1] != expected:
                    return False
            elif instance is not None:
                attr_val = getattr(instance, ax, None)
                if attr_val != expected:
                    return False
            else:
                return False
        elif ax == "head_dim":
            if shape and len(shape) >= 3:
                if shape[-1] != expected:
                    return False
            elif shape and len(shape) >= 1:
                inst_hd = (
                    getattr(
                        instance,
                        "head_size",
                        getattr(instance, "head_dim", None),
                    )
                    if instance is not None
                    else None
                )
                if shape[-1] == expected:
                    continue
                if inst_hd == expected and shape[-1] % expected == 0:
                    continue
                return False
            elif instance is not None:
                inst_hd = getattr(
                    instance, "head_size", getattr(instance, "head_dim", None)
                )
                if inst_hd != expected:
                    return False
            else:
                return False
        elif ax == "num_heads_local":
            hd = override.const_axes.get("head_dim")
            if hd is None and instance is not None:
                hd = getattr(instance, "head_size", getattr(instance, "head_dim", None))
            if not _tensor_matches_head_count(shape, expected, hd):
                return False
            if op_family == "rope_kv_append" and not any(
                k.lower() in ("num_kv_heads_local", "num_kv_heads")
                for k in override.const_axes
            ):
                k_shape = _tensor_shape_tuple(_find_rope_key_tensor(args, kwargs))
                if k_shape and not _tensor_matches_head_count(k_shape, expected, hd):
                    return False
        elif ax in ("num_kv_heads_local", "num_kv_heads"):
            k_shape = _tensor_shape_tuple(_find_rope_key_tensor(args, kwargs))
            hd = override.const_axes.get("head_dim")
            if hd is None and instance is not None:
                hd = getattr(instance, "head_size", getattr(instance, "head_dim", None))
            if k_shape:
                if not _tensor_matches_head_count(k_shape, expected, hd):
                    return False
            elif instance is None or getattr(instance, axis_name, None) != expected:
                return False
        elif ax == "half_hidden_size":
            if shape and len(shape) >= 1:
                if max(1, shape[-1] // 2) != expected:
                    return False
            elif instance is not None and hasattr(instance, "hidden_size"):
                if max(1, int(instance.hidden_size) // 2) != expected:
                    return False
            else:
                return False
        elif ax == "top_k":
            if instance is not None and hasattr(instance, "top_k"):
                if getattr(instance, "top_k", None) != expected:
                    return False
            elif shape and len(shape) >= 1:
                if expected > shape[-1]:
                    return False
            else:
                return False
        elif ax == "state_dim":
            state_arg = args[3] if len(args) >= 4 else kwargs.get("state")
            state_shp = _tensor_shape_tuple(state_arg)
            if state_shp and len(state_shp) >= 4:
                if state_shp[-1] != expected:
                    return False
            elif instance is not None:
                inst_sd = getattr(
                    instance,
                    "state_dim",
                    getattr(
                        instance,
                        "ssm_state_size",
                        getattr(instance, "head_v_dim", None),
                    ),
                )
                if inst_sd != expected:
                    return False
            else:
                return False
        else:
            if instance is None or getattr(instance, axis_name, None) != expected:
                return False
    return True


def _is_gemma_rmsnorm(instance: Any) -> bool:
    """Return True for zero-centered GemmaRMSNorm / Qwen3.5RMSNorm layers (y = rms_norm(x) * (1 + w))."""
    if instance is None:
        return False
    cls = type(instance)
    cls_name = str(getattr(cls, "__name__", "") or "").lower()
    op_name = str(getattr(cls, "name", "") or "").lower()
    combined = f"{cls_name} {op_name}"
    return "gemma" in combined or "qwen3_5" in combined or "qwen3next" in combined


def _is_torch_compiling() -> bool:
    is_compiling = _get_torch_is_compiling()
    if is_compiling is None:
        return False
    try:
        return bool(is_compiling())
    except Exception:
        return False


def _effective_rmsnorm_weight(instance: Any, weight: Any) -> Any:
    if weight is None or not _is_gemma_rmsnorm(instance):
        return weight
    cache_key = (
        id(weight),
        getattr(weight, "_version", None),
        getattr(weight, "dtype", None),
        getattr(weight, "device", None),
    )
    cached = getattr(instance, "_gpustack_rmsnorm_shifted_weight_cache", None)
    if isinstance(cached, tuple) and len(cached) == 2 and cached[0] == cache_key:
        return cached[1]
    shifted = (weight.float() if hasattr(weight, "float") else weight) + 1.0
    if not _is_torch_compiling():
        with contextlib.suppress(Exception):
            instance._gpustack_rmsnorm_shifted_weight_cache = (cache_key, shifted)
    return shifted


def _get_rope_cos_sin_full_tables(
    instance: Any,
    cos_sin_cache: Any,
    head_size: int,
    target_dtype: Any,
) -> tuple[Any, Any] | None:
    """Return cached (cos_full, sin_full) lookup tables for a 2D NeoX cos_sin_cache."""
    half = head_size // 2
    if (
        half <= 0
        or getattr(cos_sin_cache, "ndim", 0) != 2
        or cos_sin_cache.shape[-1] != head_size
    ):
        return None
    cache_key = (
        id(cos_sin_cache),
        getattr(cos_sin_cache, "_version", None),
        target_dtype,
        getattr(cos_sin_cache, "device", None),
        head_size,
    )
    cached = getattr(instance, "_gpustack_rope_cos_sin_full_cache", None)
    if isinstance(cached, tuple) and len(cached) == 3 and cached[0] == cache_key:
        return cached[1], cached[2]
    try:
        c_half = cos_sin_cache[:, :half].to(target_dtype)
        s_half = cos_sin_cache[:, half:].to(target_dtype)
        cos_full_table = c_half.repeat(1, 2)
        sin_full_table = s_half.repeat(1, 2)
    except Exception:
        return None
    if not _is_torch_compiling():
        with contextlib.suppress(Exception):
            instance._gpustack_rope_cos_sin_full_cache = (
                cache_key,
                cos_full_table,
                sin_full_table,
            )
    return cos_full_table, sin_full_table


def _to_rope_3d_view(tensor: Any, head_size: int) -> tuple[Any, bool] | None:
    """Return a zero-copy 3D ``(num_tokens, num_heads, head_size)`` view and ``was_2d`` flag."""
    ndim = getattr(tensor, "ndim", 0)
    if ndim == 3:
        if tensor.shape[-1] != head_size:
            return None
        return tensor, False
    if ndim == 2:
        last_dim = tensor.shape[-1]
        if last_dim < head_size or last_dim % head_size != 0:
            return None
        if hasattr(type(tensor), "unflatten"):
            return tensor.unflatten(-1, (-1, head_size)), True
        return tensor.view(tensor.shape[0], last_dim // head_size, head_size), True
    return None


def _prepare_rope_3d_views(
    positions: Any,
    query: Any,
    key: Any,
    head_size: int,
) -> tuple[Any, Any, bool, bool] | None:
    """Normalize 2D or 3D RoPE query/key tensors into zero-copy 3D views ``(T, H, D)``."""
    if getattr(positions, "ndim", 0) != 1:
        return None
    q_res = _to_rope_3d_view(query, head_size)
    if q_res is None:
        return None
    k_res = _to_rope_3d_view(key, head_size)
    if k_res is None:
        return None
    q_3d, q_was_2d = q_res
    k_3d, k_was_2d = k_res
    if q_3d.shape[0] != k_3d.shape[0] or q_3d.shape[0] != positions.shape[0]:
        return None
    return q_3d, k_3d, q_was_2d, k_was_2d


def _adapt_and_call_override(
    fn: Callable[..., Any],
    sig: inspect.Signature,
    op_family: str,
    instance: Any,
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
) -> tuple[bool, Any]:
    pos_params = [
        p
        for p in sig.parameters.values()
        if p.kind
        in (
            inspect.Parameter.POSITIONAL_ONLY,
            inspect.Parameter.POSITIONAL_OR_KEYWORD,
        )
    ]

    if op_family == "fused_add_rmsnorm":
        x = args[0] if args else kwargs.get("x")
        residual = args[1] if len(args) > 1 else kwargs.get("residual")
        if x is None or residual is None:
            return False, None
        if _is_gemma_rmsnorm(instance):
            return False, None
        weight = getattr(instance, "weight", None) if instance is not None else None
        if weight is None:
            return False, None
        eps = (
            getattr(instance, "variance_epsilon", getattr(instance, "eps", 1e-6))
            if instance is not None
            else 1e-6
        )
        if len(pos_params) >= 4:
            res = fn(x, residual, weight, eps)
        elif len(pos_params) == 3:
            res = fn(x, residual, weight)
        else:
            return False, None
        if isinstance(res, tuple) and len(res) == 2:
            out, residual_out = res
            if residual_out is not residual and callable(
                getattr(residual, "copy_", None)
            ):
                residual.copy_(residual_out)
            return True, (out, residual)
        return True, res

    if op_family == "rmsnorm":
        x = args[0] if args else kwargs.get("x")
        residual = args[1] if len(args) > 1 else kwargs.get("residual")
        if x is None:
            return False, None
        if residual is not None:
            if _is_gemma_rmsnorm(instance):
                return False, None
            if "residual" in sig.parameters:
                return True, fn(*args, **kwargs)
            return False, None
        weight = getattr(instance, "weight", None) if instance is not None else None
        weight = _effective_rmsnorm_weight(instance, weight)
        eps = (
            getattr(instance, "variance_epsilon", getattr(instance, "eps", 1e-6))
            if instance is not None
            else 1e-6
        )
        if len(pos_params) == 1:
            if _is_gemma_rmsnorm(instance):
                return False, None
            return True, fn(x)
        if len(pos_params) == 2:
            if weight is None:
                return False, None
            return True, fn(x, weight)
        if len(pos_params) >= 3:
            if weight is None:
                return False, None
            return True, fn(x, weight, eps)

    if op_family == "layernorm":
        x = args[0] if args else kwargs.get("x")
        if x is None:
            return False, None
        weight = getattr(instance, "weight", None) if instance is not None else None
        bias = getattr(instance, "bias", None) if instance is not None else None
        eps = (
            getattr(instance, "eps", getattr(instance, "variance_epsilon", 1e-5))
            if instance is not None
            else 1e-5
        )
        if len(pos_params) == 1:
            return True, fn(x)
        if len(pos_params) == 2:
            if weight is None:
                return False, None
            return True, fn(x, weight)
        if len(pos_params) == 3:
            if weight is None:
                return False, None
            return True, fn(x, weight, bias)
        if len(pos_params) >= 4:
            if weight is None:
                return False, None
            return True, fn(x, weight, bias, eps)

    if op_family == "rope_kv_append":
        param_names = set(sig.parameters.keys())
        is_device_aot_rope = (
            getattr(fn, "_gpustack_device_aot_op_family", None) == "rope_kv_append"
            or bool(getattr(fn, "__forgevo_is_device_aot__", False))
            or hasattr(fn, "_gpustack_device_launcher")
        )
        should_adapt_engine_rope = (
            "cos" in param_names
            and "sin" in param_names
            and "positions" not in param_names
        ) or (
            is_device_aot_rope
            and instance is not None
            and len(args) >= 3
            and getattr(args[0], "ndim", 0) == 1
        )
        if should_adapt_engine_rope:
            # vLLM/SGLang RotaryEmbedding passes (positions, query, key[, offsets]).
            # Accept both 3D (num_tokens, num_heads, head_dim) and 2D (num_tokens, num_heads * head_dim)
            # tensors (including non-contiguous qkv.split views) when instance exposes a matching
            # full-dim NeoX cos_sin_cache; otherwise fall back cleanly to stock RoPE.
            if instance is None or len(args) < 3:
                return False, None
            positions, query, key = args[0], args[1], args[2]
            cos_sin_cache = getattr(instance, "cos_sin_cache", None)
            head_size = getattr(
                instance, "head_size", getattr(instance, "head_dim", None)
            )
            rotary_dim = getattr(instance, "rotary_dim", head_size)
            is_neox = getattr(instance, "is_neox_style", True)
            if (
                cos_sin_cache is None
                or not is_neox
                or not isinstance(head_size, int)
                or head_size <= 0
                or rotary_dim != head_size
            ):
                return False, None
            views = _prepare_rope_3d_views(positions, query, key, head_size)
            if views is None:
                return False, None
            q_3d, k_3d, q_was_2d, k_was_2d = views
            try:
                tables = _get_rope_cos_sin_full_tables(
                    instance, cos_sin_cache, head_size, query.dtype
                )
                if tables is not None:
                    cos_full = tables[0][positions]
                    sin_full = tables[1][positions]
                else:
                    cs = cos_sin_cache[positions]
                    half = head_size // 2
                    if (
                        getattr(cs, "ndim", 0) != 2
                        or cs.shape[-1] != head_size
                        or half <= 0
                    ):
                        return False, None
                    c_half = cs[..., :half].to(query.dtype)
                    s_half = cs[..., half:].to(query.dtype)
                    cos_full = c_half.repeat(1, 2)
                    sin_full = s_half.repeat(1, 2)
            except Exception:
                return False, None
            res = fn(q_3d, k_3d, cos_full, sin_full)
            if (q_was_2d or k_was_2d) and isinstance(res, tuple) and len(res) >= 2:
                q_out, k_out = res[0], res[1]
                if q_was_2d:
                    if q_out is q_3d:
                        q_out = query
                    else:
                        reshape_q = getattr(q_out, "reshape", None)
                        q_out = (
                            reshape_q(query.shape)
                            if callable(reshape_q)
                            else q_out.view(query.shape)
                        )
                if k_was_2d:
                    if k_out is k_3d:
                        k_out = key
                    else:
                        reshape_k = getattr(k_out, "reshape", None)
                        k_out = (
                            reshape_k(key.shape)
                            if callable(reshape_k)
                            else k_out.view(key.shape)
                        )
                return True, (q_out, k_out, *res[2:])
            return True, res

    try:
        sig.bind(*args, **kwargs)
    except TypeError:
        return False, None
    return True, fn(*args, **kwargs)


def _get_torch_is_compiling() -> Callable[[], bool] | None:
    """Return torch.compiler.is_compiling if torch is already imported, without importing torch."""
    torch_mod = sys.modules.get("torch")
    if torch_mod is None:
        return None
    compiler_mod = getattr(torch_mod, "compiler", None)
    fn = getattr(compiler_mod, "is_compiling", None)
    if callable(fn):
        return fn
    dynamo_mod = getattr(torch_mod, "_dynamo", None)
    fn = getattr(dynamo_mod, "is_compiling", None)
    return fn if callable(fn) else None


def _register_core_family_custom_op(
    op_family: str,
    qualname: str,
    custom_op_fn: Callable[..., Any],
    invoke_forged: Callable[[tuple[Any, ...]], tuple[bool, Any]],
    torch_mod: Any,
) -> Any | None:
    if op_family == "fused_add_rmsnorm":

        def _impl_fused_add_rms(x: Any, residual: Any, weight: Any, eps: float) -> Any:
            ok, res = invoke_forged((x, residual, weight, eps))
            if ok:
                if isinstance(res, tuple) and len(res) == 2:
                    out, residual_out = res
                    if residual_out is not residual and callable(
                        getattr(residual, "copy_", None)
                    ):
                        residual.copy_(residual_out)
                    return out
                return res
            res_f = x.float() + residual.float()
            out_f = (
                res_f
                * torch_mod.rsqrt(res_f.pow(2).mean(-1, keepdim=True) + float(eps))
                * weight.float()
            )
            if callable(getattr(residual, "copy_", None)):
                residual.copy_(res_f.to(residual.dtype))
            return out_f.to(x.dtype)

        op = custom_op_fn(
            qualname,
            _impl_fused_add_rms,
            mutates_args=("residual",),
            schema="(Tensor x, Tensor(a!) residual, Tensor weight, float eps) -> Tensor",
        )
        op.register_fake(lambda x, residual, weight, eps: torch_mod.empty_like(x))
        return op

    if op_family == "rmsnorm":

        def _impl_rms(x: Any, weight: Any, eps: float) -> Any:
            ok, out = invoke_forged((x, weight, eps))
            if ok:
                return out
            xf = x.float()
            return (
                xf
                * torch_mod.rsqrt(xf.pow(2).mean(-1, keepdim=True) + float(eps))
                * weight.float()
            ).to(x.dtype)

        op = custom_op_fn(
            qualname,
            _impl_rms,
            mutates_args=(),
            schema="(Tensor x, Tensor weight, float eps) -> Tensor",
        )
        op.register_fake(lambda x, weight, eps: torch_mod.empty_like(x))
        return op

    if op_family == "layernorm":

        def _impl_ln(x: Any, weight: Any, bias: Any, eps: float) -> Any:
            ok, out = invoke_forged((x, weight, bias, eps))
            if ok:
                return out
            return torch_mod.nn.functional.layer_norm(
                x, (x.shape[-1],), weight, bias, float(eps)
            )

        op = custom_op_fn(
            qualname,
            _impl_ln,
            mutates_args=(),
            schema="(Tensor x, Tensor weight, Tensor? bias, float eps) -> Tensor",
        )
        op.register_fake(lambda x, weight, bias, eps: torch_mod.empty_like(x))
        return op

    if op_family == "activation_quant":

        def _impl_act(x: Any) -> Any:
            ok, out = invoke_forged((x,))
            if ok:
                return out
            half = x.shape[-1] // 2
            if half == 0:
                return torch_mod.nn.functional.silu(x)
            return torch_mod.nn.functional.silu(x[..., :half]) * x[..., half : 2 * half]

        op = custom_op_fn(
            qualname,
            _impl_act,
            mutates_args=(),
            schema="(Tensor x) -> Tensor",
        )

        def _fake_act(x: Any) -> Any:
            half = x.shape[-1] // 2
            out_shape = (*x.shape[:-1], half if half > 0 else x.shape[-1])
            return torch_mod.empty(out_shape, device=x.device, dtype=x.dtype)

        op.register_fake(_fake_act)
        return op

    if op_family == "rope_kv_append":

        def _impl_rope(q: Any, k: Any, cos: Any, sin: Any) -> None:
            ok, out = invoke_forged((q, k, cos, sin))
            if ok:
                if isinstance(out, tuple) and len(out) >= 2:
                    if out[0] is not q and callable(getattr(q, "copy_", None)):
                        q.copy_(out[0])
                    if out[1] is not k and callable(getattr(k, "copy_", None)):
                        k.copy_(out[1])
                return
            c = (
                cos.unsqueeze(-2)
                if getattr(cos, "ndim", 0) < getattr(q, "ndim", 0)
                else cos
            )
            s = (
                sin.unsqueeze(-2)
                if getattr(sin, "ndim", 0) < getattr(q, "ndim", 0)
                else sin
            )
            half = q.shape[-1] // 2
            if half > 0 and callable(getattr(torch_mod, "cat", None)):
                q_rot = torch_mod.cat((-q[..., half : 2 * half], q[..., :half]), dim=-1)
                k_rot = torch_mod.cat((-k[..., half : 2 * half], k[..., :half]), dim=-1)
                q_new = (
                    q[..., : 2 * half] * c[..., : 2 * half] + q_rot * s[..., : 2 * half]
                )
                k_new = (
                    k[..., : 2 * half] * c[..., : 2 * half] + k_rot * s[..., : 2 * half]
                )
                if callable(getattr(q, "copy_", None)):
                    q.copy_(q_new)
                if callable(getattr(k, "copy_", None)):
                    k.copy_(k_new)

        op = custom_op_fn(
            qualname,
            _impl_rope,
            mutates_args=("q", "k"),
            schema="(Tensor(a!) q, Tensor(b!) k, Tensor cos, Tensor sin) -> ()",
        )
        op.register_fake(lambda q, k, cos, sin: None)
        return op

    return None


def _register_extended_family_custom_op(
    op_family: str,
    qualname: str,
    custom_op_fn: Callable[..., Any],
    invoke_forged: Callable[[tuple[Any, ...]], tuple[bool, Any]],
    torch_mod: Any,
) -> Any | None:
    if op_family == "moe_router_topk":

        def _impl_router(logits: Any, top_k: int) -> tuple[Any, Any]:
            ok, out = invoke_forged((logits, int(top_k)))
            if ok:
                return out
            k = max(1, min(int(top_k), logits.shape[-1]))
            probs = torch_mod.softmax(logits, dim=-1)
            vals, idx = torch_mod.topk(probs, k=k, dim=-1)
            return vals, idx

        op = custom_op_fn(
            qualname,
            _impl_router,
            mutates_args=(),
            schema="(Tensor logits, int top_k) -> (Tensor, Tensor)",
        )

        def _fake_router(logits: Any, top_k: int) -> tuple[Any, Any]:
            k = max(1, min(int(top_k), logits.shape[-1]))
            out_shape = (*logits.shape[:-1], k)
            return (
                torch_mod.empty(out_shape, device=logits.device, dtype=logits.dtype),
                torch_mod.empty(out_shape, device=logits.device, dtype=torch_mod.int64),
            )

        op.register_fake(_fake_router)
        return op

    if op_family == "moe_permute_unpermute":

        def _impl_perm(x: Any, indices: Any) -> Any:
            ok, out = invoke_forged((x, indices))
            if ok:
                return out
            if indices is None:
                return x.clone() if callable(getattr(x, "clone", None)) else x
            return x.index_select(0, indices)

        op = custom_op_fn(
            qualname,
            _impl_perm,
            mutates_args=(),
            schema="(Tensor x, Tensor? indices) -> Tensor",
        )

        def _fake_perm(x: Any, indices: Any) -> Any:
            if indices is None:
                return torch_mod.empty_like(x)
            return torch_mod.empty(
                (indices.shape[0], *x.shape[1:]), device=x.device, dtype=x.dtype
            )

        op.register_fake(_fake_perm)
        return op

    if op_family in ("paged_attention", "ragged_prefill_attention"):
        schema_str = (
            "(Tensor q, Tensor k_cache, Tensor v_cache) -> Tensor"
            if op_family == "paged_attention"
            else "(Tensor q, Tensor k, Tensor v) -> Tensor"
        )

        def _impl_attn(q: Any, k: Any, v: Any) -> Any:
            ok, out = invoke_forged((q, k, v))
            if ok:
                return out
            scale = q.shape[-1] ** -0.5
            scores = torch_mod.matmul(q, k.transpose(-2, -1)) * scale
            probs = torch_mod.softmax(scores, dim=-1)
            return torch_mod.matmul(probs, v)

        op = custom_op_fn(qualname, _impl_attn, mutates_args=(), schema=schema_str)
        op.register_fake(lambda q, k, v: torch_mod.empty_like(q))
        return op

    if op_family == "mla_local":

        def _impl_mla(q_nope: Any, q_pe: Any, kv_c: Any, k_pe: Any) -> Any:
            ok, out = invoke_forged((q_nope, q_pe, kv_c, k_pe))
            if ok:
                return out
            q_all = torch_mod.cat((q_nope, q_pe), dim=-1)
            k_all = torch_mod.cat((kv_c, k_pe), dim=-1)
            scale = q_all.shape[-1] ** -0.5
            scores = torch_mod.matmul(q_all, k_all.transpose(-2, -1)) * scale
            probs = torch_mod.softmax(scores, dim=-1)
            return torch_mod.matmul(probs, kv_c)

        op = custom_op_fn(
            qualname,
            _impl_mla,
            mutates_args=(),
            schema="(Tensor q_nope, Tensor q_pe, Tensor kv_c, Tensor k_pe) -> Tensor",
        )
        op.register_fake(
            lambda q_nope, q_pe, kv_c, k_pe: torch_mod.empty(
                (*q_nope.shape[:-1], kv_c.shape[-1]),
                device=q_nope.device,
                dtype=q_nope.dtype,
            )
        )
        return op

    if op_family == "speculative_verify":

        def _impl_spec(draft_probs: Any, target_probs: Any) -> Any:
            ok, out = invoke_forged((draft_probs, target_probs))
            if ok:
                return out
            return torch_mod.argmax(target_probs, dim=-1)

        op = custom_op_fn(
            qualname,
            _impl_spec,
            mutates_args=(),
            schema="(Tensor draft_probs, Tensor target_probs) -> Tensor",
        )
        op.register_fake(
            lambda draft_probs, target_probs: torch_mod.empty(
                draft_probs.shape[:-1],
                device=draft_probs.device,
                dtype=torch_mod.int64,
            )
        )
        return op

    if op_family == "sampling_logits":

        def _impl_samp(logits: Any) -> Any:
            ok, out = invoke_forged((logits,))
            if ok:
                return out
            return torch_mod.softmax(logits, dim=-1)

        op = custom_op_fn(
            qualname,
            _impl_samp,
            mutates_args=(),
            schema="(Tensor logits) -> Tensor",
        )
        op.register_fake(lambda logits: torch_mod.empty_like(logits))
        return op

    if op_family == "custom_elementwise_fusion":

        def _impl_elem(x: Any, other: Any) -> Any:
            ok, out = invoke_forged((x,) if other is None else (x, other))
            if ok:
                return out
            return x if other is None else (x + other)

        op = custom_op_fn(
            qualname,
            _impl_elem,
            mutates_args=(),
            schema="(Tensor x, Tensor? other) -> Tensor",
        )
        op.register_fake(lambda x, other: torch_mod.empty_like(x))
        return op

    return None


def _register_m2_family_custom_op(
    op_family: str,
    dps: bool,
    qualname: str,
    custom_op_fn: Callable[..., Any],
    invoke_forged: Callable[[tuple[Any, ...]], tuple[bool, Any]],
    torch_mod: Any,
) -> Any:
    if op_family == OP_MOE_GROUPED_GEMM:
        if dps:

            def _impl_moe_dps(
                hidden_states: Any,
                w1: Any,
                w2: Any,
                topk_weights: Any,
                topk_ids: Any,
                out: Any,
            ) -> None:
                ok, res = invoke_forged(
                    (hidden_states, w1, w2, topk_weights, topk_ids, out)
                )
                if ok:
                    if (
                        res is not None
                        and res is not out
                        and callable(getattr(out, "copy_", None))
                    ):
                        out.copy_(res)
                    return
                if callable(getattr(out, "copy_", None)):
                    out.copy_(hidden_states)

            op = custom_op_fn(
                qualname,
                _impl_moe_dps,
                mutates_args=("out",),
                schema=(
                    "(Tensor hidden_states, Tensor w1, Tensor w2, "
                    "Tensor topk_weights, Tensor topk_ids, Tensor(a!) out) -> ()"
                ),
            )
            op.register_fake(lambda *_args: None)
            return op

        def _impl_moe(
            hidden_states: Any, w1: Any, w2: Any, topk_weights: Any, topk_ids: Any
        ) -> Any:
            ok, res = invoke_forged((hidden_states, w1, w2, topk_weights, topk_ids))
            return res if ok else hidden_states

        op = custom_op_fn(
            qualname,
            _impl_moe,
            mutates_args=(),
            schema=(
                "(Tensor hidden_states, Tensor w1, Tensor w2, "
                "Tensor topk_weights, Tensor topk_ids) -> Tensor"
            ),
        )
        op.register_fake(
            lambda hidden_states, *_rest: torch_mod.empty_like(hidden_states)
        )
        return op

    if dps:

        def _impl_fp8_dps(a: Any, b: Any, a_scale: Any, b_scale: Any, out: Any) -> None:
            ok, res = invoke_forged((a, b, a_scale, b_scale, out))
            if ok:
                if (
                    res is not None
                    and res is not out
                    and callable(getattr(out, "copy_", None))
                ):
                    out.copy_(res)
                return
            if callable(getattr(out, "zero_", None)):
                out.zero_()

        op = custom_op_fn(
            qualname,
            _impl_fp8_dps,
            mutates_args=("out",),
            schema="(Tensor a, Tensor b, Tensor a_scale, Tensor b_scale, Tensor(a!) out) -> ()",
        )
        op.register_fake(lambda *_args: None)
        return op

    def _impl_fp8(a: Any, b: Any, a_scale: Any, b_scale: Any) -> Any:
        ok, res = invoke_forged((a, b, a_scale, b_scale))
        if ok:
            return res
        return torch_mod.matmul(a.float(), b.float().transpose(-2, -1))

    op = custom_op_fn(
        qualname,
        _impl_fp8,
        mutates_args=(),
        schema="(Tensor a, Tensor b, Tensor a_scale, Tensor b_scale) -> Tensor",
    )
    op.register_fake(
        lambda a, b, a_scale, b_scale: torch_mod.empty(
            (*a.shape[:-1], b.shape[0]), device=a.device, dtype=torch_mod.bfloat16
        )
    )
    return op


def _ensure_torch_custom_op(
    override: LoadedKernelOverride,
    op_family: str,
    target_name: str,
) -> Callable[..., Any] | None:
    """Register a Dynamo/fullgraph-safe torch.library.custom_op for any allowlisted family."""
    if op_family not in CUSTOM_OP_SUPPORTED_FAMILIES:
        return None
    torch_mod = sys.modules.get("torch")
    if torch_mod is None:
        return None
    lib_mod = getattr(torch_mod, "library", None)
    custom_op_fn = getattr(lib_mod, "custom_op", None)
    if not callable(custom_op_fn):
        return None

    key_hash = hashlib.sha256(override.local_kernel_key.encode("utf-8")).hexdigest()[
        :16
    ]
    dps_suffix = (
        "_dps"
        if (override.destination_passing_style and op_family in M2_OP_FAMILIES)
        else ""
    )
    qualname = f"gpustack_forged::{op_family}{dps_suffix}_{key_hash}"

    with _CUSTOM_OP_LOCK:
        existing = _REGISTERED_CUSTOM_OPS.get(qualname)
        if existing is not None:
            return existing

        loaded_holder: list[Callable[..., Any] | None] = []
        failed_holder = [False]

        def _get_callable() -> Callable[..., Any] | None:
            if failed_holder[0]:
                return None
            registry = get_process_kernel_registry()
            if registry.is_override_disabled(override.local_kernel_key):
                failed_holder[0] = True
                return None
            if not loaded_holder:
                try:
                    loaded_holder.append(override.load_callable())
                except Exception:
                    failed_holder[0] = True
                    if registry.record_runtime_error(
                        override.local_kernel_key,
                        UNSUPPORTED_KERNEL_ARTIFACT_ERROR,
                    ):
                        LOGGER.warning(
                            "Failed lazily loading forged kernel %s for %s; falling back to stock op",
                            override.local_kernel_key,
                            target_name,
                            exc_info=True,
                        )
                    return None
            return loaded_holder[0]

        def _invoke_forged(call_args: tuple[Any, ...]) -> tuple[bool, Any]:
            fn = _get_callable()
            registry = get_process_kernel_registry()
            if fn is None:
                registry.record_runtime_fallback(
                    override.local_kernel_key, torch_mod=torch_mod
                )
                return False, None
            try:
                out = fn(*call_args)
            except _DeviceAotShapeMismatch:
                registry.record_shape_mismatch(override.local_kernel_key)
                return False, None
            except _DeviceAotRuntimeFallback:
                registry.record_runtime_fallback(
                    override.local_kernel_key, torch_mod=torch_mod
                )
                return False, None
            except Exception:
                failed_holder[0] = True
                if registry.record_runtime_error(
                    override.local_kernel_key,
                    UNSUPPORTED_KERNEL_ARTIFACT_ERROR,
                ):
                    LOGGER.warning(
                        "Forged kernel %s raised during compiled %s call; disabling override and falling back to stock op",
                        override.local_kernel_key,
                        target_name,
                        exc_info=True,
                    )
                registry.record_runtime_fallback(
                    override.local_kernel_key, torch_mod=torch_mod
                )
                return False, None
            registry.record_execution_hit(
                override.local_kernel_key,
                compiled=True,
                torch_mod=torch_mod,
            )
            return True, out

        try:
            op = _register_core_family_custom_op(
                op_family, qualname, custom_op_fn, _invoke_forged, torch_mod
            )
            if op is None:
                op = _register_extended_family_custom_op(
                    op_family, qualname, custom_op_fn, _invoke_forged, torch_mod
                )
            if op is None:
                op = _register_m2_family_custom_op(
                    op_family,
                    override.destination_passing_style,
                    qualname,
                    custom_op_fn,
                    _invoke_forged,
                    torch_mod,
                )
        except Exception:
            LOGGER.debug(
                "Could not register torch custom_op for %s; compiled trace will use stock op",
                qualname,
                exc_info=True,
            )
            return None

        _REGISTERED_CUSTOM_OPS[qualname] = op
        return op


ensure_torch_custom_op = _ensure_torch_custom_op


def _build_core_compiled_dispatcher(
    op_family: str,
    op_entries: tuple[tuple[LoadedKernelOverride, Callable[..., Any]], ...],
) -> Callable[[Any, tuple[Any, ...], dict[str, Any]], Any] | None:
    if op_family == "fused_add_rmsnorm":

        def _dispatch_fused_add_rmsnorm(
            instance: Any, args: tuple[Any, ...], kwargs: dict[str, Any]
        ) -> Any:
            if instance is None or _is_gemma_rmsnorm(instance):
                return _COMPILED_FALLBACK
            x = None
            residual = None
            if len(args) == 2 and not kwargs:
                x, residual = args[0], args[1]
            elif len(args) == 1 and len(kwargs) == 1 and "residual" in kwargs:
                x, residual = args[0], kwargs.get("residual")
            if x is None or residual is None:
                return _COMPILED_FALLBACK
            weight = getattr(instance, "weight", None)
            if weight is None:
                return _COMPILED_FALLBACK
            eps = float(
                getattr(instance, "variance_epsilon", getattr(instance, "eps", 1e-6))
            )
            last_dim = x.shape[-1]
            for ov, custom_op in op_entries:
                expected_dim = ov.const_axes.get("hidden_size")
                if expected_dim is None or last_dim == expected_dim:
                    out = custom_op(x, residual, weight, eps)
                    return out, residual
            return _COMPILED_FALLBACK

        return _dispatch_fused_add_rmsnorm

    if op_family == "rmsnorm":

        def _dispatch_rmsnorm(
            instance: Any, args: tuple[Any, ...], kwargs: dict[str, Any]
        ) -> Any:
            x = None
            if (
                (len(args) == 1 and not kwargs)
                or (len(args) == 2 and args[1] is None and not kwargs)
                or (
                    len(args) == 1
                    and len(kwargs) == 1
                    and "residual" in kwargs
                    and kwargs.get("residual") is None
                )
            ):
                x = args[0]
            if x is None or instance is None:
                return _COMPILED_FALLBACK
            weight = getattr(instance, "weight", None)
            if weight is None:
                return _COMPILED_FALLBACK
            weight = _effective_rmsnorm_weight(instance, weight)
            eps = float(
                getattr(instance, "variance_epsilon", getattr(instance, "eps", 1e-6))
            )
            last_dim = x.shape[-1]
            for ov, custom_op in op_entries:
                expected_dim = ov.const_axes.get("hidden_size")
                if expected_dim is None or last_dim == expected_dim:
                    return custom_op(x, weight, eps)
            return _COMPILED_FALLBACK

        return _dispatch_rmsnorm

    if op_family == "layernorm":

        def _dispatch_layernorm(
            instance: Any, args: tuple[Any, ...], kwargs: dict[str, Any]
        ) -> Any:
            if len(args) != 1 or kwargs or instance is None:
                return _COMPILED_FALLBACK
            x = args[0]
            weight = getattr(instance, "weight", None)
            if weight is None:
                return _COMPILED_FALLBACK
            bias = getattr(instance, "bias", None)
            eps = float(
                getattr(instance, "eps", getattr(instance, "variance_epsilon", 1e-5))
            )
            last_dim = x.shape[-1]
            for ov, custom_op in op_entries:
                expected_dim = ov.const_axes.get("hidden_size")
                if expected_dim is None or last_dim == expected_dim:
                    return custom_op(x, weight, bias, eps)
            return _COMPILED_FALLBACK

        return _dispatch_layernorm

    if op_family == "activation_quant":

        def _dispatch_act(
            instance: Any, args: tuple[Any, ...], kwargs: dict[str, Any]
        ) -> Any:
            del instance
            if len(args) != 1 or kwargs:
                return _COMPILED_FALLBACK
            x = args[0]
            last_dim = x.shape[-1]
            for ov, custom_op in op_entries:
                expected_dim = ov.const_axes.get("hidden_size")
                if expected_dim is None or last_dim == expected_dim:
                    return custom_op(x)
            return _COMPILED_FALLBACK

        return _dispatch_act

    if op_family == "rope_kv_append":

        def _dispatch_rope(
            instance: Any, args: tuple[Any, ...], kwargs: dict[str, Any]
        ) -> Any:
            if kwargs or instance is None or len(args) < 3:
                return _COMPILED_FALLBACK
            positions, query, key = args[0], args[1], args[2]
            cos_sin_cache = getattr(instance, "cos_sin_cache", None)
            head_size = getattr(
                instance, "head_size", getattr(instance, "head_dim", None)
            )
            rotary_dim = getattr(instance, "rotary_dim", head_size)
            is_neox = getattr(instance, "is_neox_style", True)
            if (
                cos_sin_cache is None
                or not is_neox
                or not isinstance(head_size, int)
                or head_size <= 0
                or rotary_dim != head_size
            ):
                return _COMPILED_FALLBACK
            views = _prepare_rope_3d_views(positions, query, key, head_size)
            if views is None:
                return _COMPILED_FALLBACK
            q_3d, k_3d, _, _ = views
            tables = _get_rope_cos_sin_full_tables(
                instance, cos_sin_cache, head_size, query.dtype
            )
            if tables is None:
                return _COMPILED_FALLBACK
            cos_full = tables[0][positions]
            sin_full = tables[1][positions]
            for ov, custom_op in op_entries:
                expected_hd = ov.const_axes.get("head_dim")
                if expected_hd is not None and head_size != expected_hd:
                    continue
                expected_nh = ov.const_axes.get("num_heads_local")
                if expected_nh is not None and q_3d.shape[1] != expected_nh:
                    continue
                expected_nkv = ov.const_axes.get("num_kv_heads_local")
                if expected_nkv is None:
                    expected_nkv = ov.const_axes.get("num_kv_heads")
                if expected_nkv is not None:
                    if k_3d.shape[1] != expected_nkv:
                        continue
                elif expected_nh is not None and k_3d.shape[1] != expected_nh:
                    # Forged RoPE kernels distilled with a single num_heads_local axis assume
                    # MHA (num_kv_heads == num_heads_local); fail closed to stock RoPE on GQA shapes.
                    continue
                custom_op(q_3d, k_3d, cos_full, sin_full)
                return query, key
            return _COMPILED_FALLBACK

        return _dispatch_rope

    return None


def _build_extended_compiled_dispatcher(
    op_family: str,
    op_entries: tuple[tuple[LoadedKernelOverride, Callable[..., Any]], ...],
) -> Callable[[Any, tuple[Any, ...], dict[str, Any]], Any] | None:
    if op_family == "moe_router_topk":

        def _dispatch_router(
            instance: Any, args: tuple[Any, ...], kwargs: dict[str, Any]
        ) -> Any:
            if kwargs or not args:
                return _COMPILED_FALLBACK
            logits = args[0]
            top_k = (
                int(args[1])
                if len(args) >= 2 and isinstance(args[1], int)
                else int(getattr(instance, "top_k", 8))
            )
            last_dim = logits.shape[-1]
            for ov, custom_op in op_entries:
                expected = ov.const_axes.get("num_experts_local")
                if expected is None or last_dim == expected:
                    return custom_op(logits, top_k)
            return _COMPILED_FALLBACK

        return _dispatch_router

    if op_family in ("moe_permute_unpermute", "custom_elementwise_fusion"):

        def _dispatch_opt2(
            instance: Any, args: tuple[Any, ...], kwargs: dict[str, Any]
        ) -> Any:
            del instance
            if kwargs or not (1 <= len(args) <= 2):
                return _COMPILED_FALLBACK
            x = args[0]
            second = args[1] if len(args) == 2 else None
            last_dim = x.shape[-1]
            for ov, custom_op in op_entries:
                expected = ov.const_axes.get("hidden_size")
                if expected is None or last_dim == expected:
                    return custom_op(x, second)
            return _COMPILED_FALLBACK

        return _dispatch_opt2

    if op_family in (
        "paged_attention",
        "ragged_prefill_attention",
        "mla_local",
        "speculative_verify",
        "sampling_logits",
    ):
        arity_axis = {
            "paged_attention": (3, "head_dim"),
            "ragged_prefill_attention": (3, "head_dim"),
            "mla_local": (4, "head_dim"),
            "speculative_verify": (2, "vocab_size_local"),
            "sampling_logits": (1, "vocab_size_local"),
        }
        want_arity, axis_key = arity_axis[op_family]

        def _dispatch_fixed(
            instance: Any, args: tuple[Any, ...], kwargs: dict[str, Any]
        ) -> Any:
            del instance
            if kwargs or len(args) != want_arity:
                return _COMPILED_FALLBACK
            last_dim = args[0].shape[-1]
            for ov, custom_op in op_entries:
                expected = ov.const_axes.get(axis_key)
                if expected is None or last_dim == expected:
                    return custom_op(*args)
            return _COMPILED_FALLBACK

        return _dispatch_fixed

    if op_family in M2_OP_FAMILIES:
        base_arity = 5 if op_family == OP_MOE_GROUPED_GEMM else 4

        def _dispatch_m2(
            instance: Any, args: tuple[Any, ...], kwargs: dict[str, Any]
        ) -> Any:
            del instance
            if kwargs or len(args) not in (base_arity, base_arity + 1):
                return _COMPILED_FALLBACK
            last_dim = args[0].shape[-1]
            for ov, custom_op in op_entries:
                expected = ov.const_axes.get("hidden_size")
                if expected is not None and last_dim != expected:
                    continue
                if ov.destination_passing_style and len(args) == base_arity + 1:
                    custom_op(*args)
                    return args[base_arity]
                if not ov.destination_passing_style and len(args) == base_arity:
                    return custom_op(*args)
            return _COMPILED_FALLBACK

        return _dispatch_m2

    return None


def _build_compiled_dispatcher(
    op_family: str,
    overrides: list[LoadedKernelOverride],
    target_name: str,
) -> Callable[[Any, tuple[Any, ...], dict[str, Any]], Any] | None:
    """Build a lock-free, Dynamo/fullgraph-safe dispatcher backed by torch.library.custom_op."""
    entries: list[tuple[LoadedKernelOverride, Callable[..., Any]]] = []
    for ov in overrides:
        if not ov.dispatchable:
            continue
        custom_op = _ensure_torch_custom_op(ov, op_family, target_name)
        if custom_op is not None:
            entries.append((ov, custom_op))
    if not entries:
        return None
    op_entries = tuple(entries)
    return _build_core_compiled_dispatcher(
        op_family, op_entries
    ) or _build_extended_compiled_dispatcher(op_family, op_entries)


def _instance_ineligible_cache_key(
    instance: Any,
    has_residual: bool,
    manifest_digest: str | None,
) -> tuple[str | None, bool, int, int] | None:
    if instance is None:
        return None
    weight = getattr(instance, "weight", None)
    if weight is None:
        return None
    w_shape = _tensor_shape_tuple(weight)
    if not w_shape:
        return None
    return (manifest_digest, bool(has_residual), id(weight), int(w_shape[-1]))


def _is_instance_permanently_incompatible(
    instance: Any,
    op_family: str,
    overrides: list[LoadedKernelOverride],
) -> bool:
    """Return True only when an immutable layer weight/class can never match any override."""
    if instance is None or not overrides:
        return False
    if op_family == "fused_add_rmsnorm" and _is_gemma_rmsnorm(instance):
        return True
    if op_family not in ("rmsnorm", "fused_add_rmsnorm", "layernorm"):
        return False
    weight = getattr(instance, "weight", None)
    w_shape = _tensor_shape_tuple(weight)
    if not w_shape:
        return False
    w_dim = int(w_shape[-1])
    saw_dispatchable = False
    for ov in overrides:
        if not ov.dispatchable:
            continue
        saw_dispatchable = True
        expected_dim = ov.const_axes.get("hidden_size")
        if expected_dim is None or int(expected_dim) == w_dim:
            return False
    return saw_dispatchable


def _check_or_record_instance_ineligible(
    instance: Any,
    active_fam: str,
    active_overrides: list[LoadedKernelOverride],
    has_residual: bool,
    manifest_digest: str | None,
) -> bool:
    """Return True if instance is permanently incompatible, caching only when not compiling."""
    fast_key = _instance_ineligible_cache_key(instance, has_residual, manifest_digest)
    if fast_key is None:
        return False
    ineligible_cache = getattr(instance, "_gpustack_ineligible_cache", None)
    if isinstance(ineligible_cache, set) and fast_key in ineligible_cache:
        return True
    if not _is_instance_permanently_incompatible(
        instance, active_fam, active_overrides
    ):
        return False
    if not _is_torch_compiling():
        with contextlib.suppress(Exception):
            if not isinstance(ineligible_cache, set):
                ineligible_cache = set()
                instance._gpustack_ineligible_cache = ineligible_cache
            ineligible_cache.add(fast_key)
    return True


def _try_dispatch_for_family(
    *,
    active_fam: str,
    active_overrides: list[LoadedKernelOverride],
    has_residual: bool,
    instance: Any,
    args: tuple[Any, ...],
    kwargs: dict[str, Any],
    loaded_cache: dict[str, tuple[Callable[..., Any], inspect.Signature] | None],
    target_name: str,
) -> tuple[bool, Any]:
    if getattr(_DISPATCH_GUARD, "active", False):
        return False, None
    registry = get_process_kernel_registry()
    if _check_or_record_instance_ineligible(
        instance,
        active_fam,
        active_overrides,
        has_residual,
        registry.status.dispatch_manifest_digest,
    ):
        return False, None

    patch_torch_cuda_graph()
    for override in active_overrides:
        if not override.dispatchable:
            continue
        if not _matches_const_axes(override, active_fam, instance, args, kwargs):
            registry.record_shape_mismatch(override.local_kernel_key)
            continue
        if registry.is_override_disabled(override.local_kernel_key):
            registry.record_runtime_fallback(override.local_kernel_key)
            continue
        cached = loaded_cache.get(override.local_kernel_key)
        if override.local_kernel_key not in loaded_cache:
            try:
                fn = override.load_callable()
                cached = (fn, inspect.signature(fn))
            except Exception:
                first_err = registry.record_runtime_error(
                    override.local_kernel_key,
                    UNSUPPORTED_KERNEL_ARTIFACT_ERROR,
                )
                if first_err:
                    LOGGER.warning(
                        "Failed lazily loading forged kernel %s for %s; falling back to stock op",
                        override.local_kernel_key,
                        target_name,
                        exc_info=True,
                    )
                cached = None
            loaded_cache[override.local_kernel_key] = cached
        if cached is None:
            registry.record_runtime_fallback(override.local_kernel_key)
            continue
        fn, sig = cached
        _DISPATCH_GUARD.active = True
        try:
            ok, result = _adapt_and_call_override(
                fn, sig, active_fam, instance, args, kwargs
            )
        except _DeviceAotShapeMismatch:
            registry.record_shape_mismatch(override.local_kernel_key)
            continue
        except _DeviceAotRuntimeFallback:
            registry.record_runtime_fallback(override.local_kernel_key)
            continue
        except Exception:
            loaded_cache[override.local_kernel_key] = None
            first_err = registry.record_runtime_error(
                override.local_kernel_key,
                UNSUPPORTED_KERNEL_ARTIFACT_ERROR,
            )
            registry.record_runtime_fallback(override.local_kernel_key)
            if first_err:
                LOGGER.warning(
                    "Forged kernel %s raised during %s forward call; disabling override and falling back to stock op",
                    override.local_kernel_key,
                    target_name,
                    exc_info=True,
                )
            continue
        finally:
            _DISPATCH_GUARD.active = False
        if ok:
            registry.record_execution_hit(override.local_kernel_key, compiled=False)
            return True, result
        registry.record_shape_mismatch(override.local_kernel_key)
    return False, None


def _make_forged_method_wrapper(
    orig_fn: Callable[..., Any],
    *,
    op_family: str | None = None,
    overrides: list[LoadedKernelOverride] | None = None,
    overrides_by_family: Mapping[str, list[LoadedKernelOverride]] | None = None,
    is_static: bool,
    target_name: str,
) -> Callable[..., Any]:
    fam_map: dict[str, list[LoadedKernelOverride]] = {}
    if overrides_by_family:
        for fam, ovs in overrides_by_family.items():
            if ovs:
                fam_map[str(fam)] = list(ovs)
    elif op_family and overrides:
        fam_map[str(op_family)] = list(overrides)
    if not fam_map:
        return orig_fn

    family_keys = tuple(fam_map.keys())
    is_rms_dual = "rmsnorm" in fam_map or "fused_add_rmsnorm" in fam_map
    sole_family = family_keys[0] if len(family_keys) == 1 else None

    loaded_cache: dict[str, tuple[Callable[..., Any], inspect.Signature] | None] = {}
    patch_torch_cuda_graph()
    is_compiling_fn = _get_torch_is_compiling()
    is_dynamo_compiling_fn = _get_torch_is_dynamo_compiling()
    compiled_dispatchers: dict[
        str, Callable[[Any, tuple[Any, ...], dict[str, Any]], Any] | None
    ] = {}

    def _ensure_compiled_dispatchers() -> None:
        for fam, ovs in fam_map.items():
            if fam not in compiled_dispatchers:
                compiled_dispatchers[fam] = _build_compiled_dispatcher(
                    fam, ovs, target_name
                )

    if is_compiling_fn is not None:
        _ensure_compiled_dispatchers()

    def _select_active_family(
        args: tuple[Any, ...], kwargs: dict[str, Any]
    ) -> tuple[str | None, bool]:
        if is_rms_dual:
            residual = args[1] if len(args) > 1 else kwargs.get("residual")
            has_res = residual is not None
            if has_res:
                if "fused_add_rmsnorm" in fam_map:
                    return "fused_add_rmsnorm", True
                if "rmsnorm" in fam_map:
                    return "rmsnorm", True
                return None, True
            if "rmsnorm" in fam_map:
                return "rmsnorm", False
            return None, False
        return sole_family, False

    def _record_compile_fallback_stats(
        active_fam: str,
        active_overrides: list[LoadedKernelOverride],
        instance: Any,
        args: tuple[Any, ...],
        kwargs: dict[str, Any],
    ) -> None:
        registry = get_process_kernel_registry()
        for override in active_overrides:
            if not override.dispatchable:
                continue
            if _matches_const_axes(override, active_fam, instance, args, kwargs):
                registry.record_compile_bypass(override.local_kernel_key)
            else:
                registry.record_shape_mismatch(override.local_kernel_key)

    def _dispatch_call(
        instance: Any, args: tuple[Any, ...], kwargs: dict[str, Any]
    ) -> tuple[bool, Any]:
        nonlocal is_compiling_fn, is_dynamo_compiling_fn
        active_fam, has_res = _select_active_family(args, kwargs)
        if active_fam is None:
            return False, None
        active_overrides = fam_map[active_fam]
        if is_compiling_fn is None and "torch" in sys.modules:
            is_compiling_fn = _get_torch_is_compiling()
            is_dynamo_compiling_fn = _get_torch_is_dynamo_compiling()
            if is_compiling_fn is not None:
                _ensure_compiled_dispatchers()
        if is_compiling_fn is not None and is_compiling_fn():
            comp = compiled_dispatchers.get(active_fam)
            if comp is not None:
                res = comp(instance, args, kwargs)
                if res is not _COMPILED_FALLBACK:
                    return True, res
            if is_dynamo_compiling_fn is None or not is_dynamo_compiling_fn():
                _record_compile_fallback_stats(
                    active_fam, active_overrides, instance, args, kwargs
                )
            return False, None
        return _try_dispatch_for_family(
            active_fam=active_fam,
            active_overrides=active_overrides,
            has_residual=has_res,
            instance=instance,
            args=args,
            kwargs=kwargs,
            loaded_cache=loaded_cache,
            target_name=target_name,
        )

    if is_static:

        @wraps(orig_fn)
        def _static_wrapper(*args: Any, **kwargs: Any) -> Any:
            dispatched, result = _dispatch_call(None, args, kwargs)
            return result if dispatched else orig_fn(*args, **kwargs)

        _static_wrapper._gpustack_forged_wrapped = True  # type: ignore[attr-defined]
        return _static_wrapper

    @wraps(orig_fn)
    def _method_wrapper(self: Any, *args: Any, **kwargs: Any) -> Any:
        dispatched, result = _dispatch_call(self, args, kwargs)
        return result if dispatched else orig_fn(self, *args, **kwargs)

    _method_wrapper._gpustack_forged_wrapped = True  # type: ignore[attr-defined]
    return _method_wrapper


def _camel_to_snake(name: str) -> str:
    step1 = _CAMEL_TO_SNAKE_1.sub(r"\1_\2", name)
    return _CAMEL_TO_SNAKE_2.sub(r"\1_\2", step1).lower()


def _fn_accepts_param(fn: Callable[..., Any], param_name: str) -> bool:
    try:
        return param_name in inspect.signature(fn).parameters
    except (TypeError, ValueError):
        return False


def _class_dispatch_accepts_param(op_cls: type[Any], param_name: str) -> bool:
    """Return True iff any wrappable dispatch method on op_cls accepts param_name."""
    methods: list[Callable[..., Any]] = []
    for method_name in _DISPATCH_METHOD_NAMES:
        raw_attr = op_cls.__dict__.get(method_name)
        if raw_attr is None:
            continue
        orig_fn = raw_attr.__func__ if isinstance(raw_attr, staticmethod) else raw_attr
        if callable(orig_fn):
            methods.append(orig_fn)
    if not methods:
        raw_fwd = op_cls.__dict__.get("forward")
        if raw_fwd is not None:
            orig_fn = raw_fwd.__func__ if isinstance(raw_fwd, staticmethod) else raw_fwd
            if callable(orig_fn):
                methods.append(orig_fn)
    return any(_fn_accepts_param(fn, param_name) for fn in methods)


def _resolve_op_families_for_class(
    op_cls: type[Any], explicit_name: str | None = None
) -> tuple[str, ...]:
    """Resolve all canonical op families supported by op_cls (multi-family aware)."""
    for candidate in (
        explicit_name,
        getattr(op_cls, "name", None),
        getattr(op_cls, "__name__", None),
    ):
        if isinstance(candidate, str) and candidate.strip():
            lowered = candidate.strip().lower()
            # Gated / group RMSNorm layers (e.g. RMSNormGated) have different math
            # (optional SiLU gating / group_size) and must not bind plain rmsnorm overrides,
            # while GatedDeltaNet / GatedDeltaRule linear-attention layers remain discoverable.
            if "gated" in lowered and "norm" in lowered:
                return ()
            # GeluAndMul computes GELU(x1)*x2 and must not bind SiLU-only activation_quant overrides.
            if "gelu" in lowered:
                return ()
            family = classify_op_family(candidate)
            if family is None:
                snake = _camel_to_snake(candidate.strip())
                family = classify_op_family(snake)
            if family is not None:
                if family == "rmsnorm":
                    if _class_dispatch_accepts_param(op_cls, "residual"):
                        return ("rmsnorm", "fused_add_rmsnorm")
                    return ("rmsnorm",)
                return (family,)
    return ()


def _resolve_op_family_for_class(
    op_cls: type[Any], explicit_name: str | None = None
) -> str | None:
    families = _resolve_op_families_for_class(op_cls, explicit_name=explicit_name)
    return families[0] if families else None


def _wrap_class_dispatch_methods(
    op_cls: type[Any],
    *,
    op_family: str | None = None,
    overrides: list[LoadedKernelOverride] | None = None,
    overrides_by_family: Mapping[str, list[LoadedKernelOverride]] | None = None,
    target_name: str,
) -> bool:
    fam_map: dict[str, list[LoadedKernelOverride]] = {}
    if overrides_by_family:
        for fam, ovs in overrides_by_family.items():
            if ovs:
                fam_map[str(fam)] = list(ovs)
    elif op_family and overrides:
        fam_map[str(op_family)] = list(overrides)
    if not isinstance(op_cls, type) or not fam_map:
        return False

    wrapped_any = False
    has_platform_method = False
    for method_name in _DISPATCH_METHOD_NAMES:
        raw_attr = op_cls.__dict__.get(method_name)
        if raw_attr is None:
            continue
        has_platform_method = True
        is_static = isinstance(raw_attr, staticmethod)
        orig_fn = raw_attr.__func__ if is_static else raw_attr
        if not callable(orig_fn) or getattr(orig_fn, "_gpustack_forged_wrapped", False):
            continue
        wrapped = _make_forged_method_wrapper(
            orig_fn,
            overrides_by_family=fam_map,
            is_static=is_static,
            target_name=target_name,
        )
        setattr(op_cls, method_name, staticmethod(wrapped) if is_static else wrapped)
        wrapped_any = True

    if not has_platform_method:
        raw_fwd = op_cls.__dict__.get("forward")
        if raw_fwd is not None:
            is_static = isinstance(raw_fwd, staticmethod)
            orig_fn = raw_fwd.__func__ if is_static else raw_fwd
            if callable(orig_fn) and not getattr(
                orig_fn, "_gpustack_forged_wrapped", False
            ):
                wrapped = _make_forged_method_wrapper(
                    orig_fn,
                    overrides_by_family=fam_map,
                    is_static=is_static,
                    target_name=target_name,
                )
                op_cls.forward = (  # type: ignore[attr-defined]
                    staticmethod(wrapped) if is_static else wrapped
                )
                wrapped_any = True
    return wrapped_any


def _bind_overrides_to_module_classes(
    mod: Any,
    *,
    by_family: dict[str, list[LoadedKernelOverride]],
    target_name: str,
) -> None:
    if not by_family:
        return

    def _bind_cls(op_cls: type[Any], explicit_name: str | None = None) -> None:
        families = _resolve_op_families_for_class(op_cls, explicit_name=explicit_name)
        matched = {fam: by_family[fam] for fam in families if fam in by_family}
        if matched:
            _wrap_class_dispatch_methods(
                op_cls,
                overrides_by_family=matched,
                target_name=target_name,
            )

    # 1. Bind any classes already registered in vLLM's op_registry.
    op_registry = getattr(mod, "op_registry", None)
    if isinstance(op_registry, dict):
        for reg_name, op_cls in list(op_registry.items()):
            if not isinstance(op_cls, type):
                continue
            _bind_cls(op_cls, explicit_name=str(reg_name))

    # 2. Wrap vLLM CustomOp.register and dispatch_forward so classes registered later are bound automatically.
    custom_op_cls = getattr(mod, "CustomOp", None)
    if isinstance(custom_op_cls, type):
        raw_register = custom_op_cls.__dict__.get("register")
        if isinstance(raw_register, classmethod) and not getattr(
            raw_register.__func__, "_gpustack_forged_wrapped", False
        ):
            orig_register_fn = raw_register.__func__

            @wraps(orig_register_fn)
            def _wrapped_register(
                cls: type[Any], name: str, *args: Any, **kwargs: Any
            ) -> Any:
                orig_decorator = orig_register_fn(cls, name, *args, **kwargs)

                def _decorator(op_cls: type[Any]) -> type[Any]:
                    registered_cls = orig_decorator(op_cls)
                    _bind_cls(registered_cls, explicit_name=name)
                    return registered_cls

                return _decorator

            _wrapped_register._gpustack_forged_wrapped = True  # type: ignore[attr-defined]
            custom_op_cls.register = classmethod(_wrapped_register)

        raw_dispatch = custom_op_cls.__dict__.get("dispatch_forward")
        if callable(raw_dispatch) and not getattr(
            raw_dispatch, "_gpustack_forged_wrapped", False
        ):

            @wraps(raw_dispatch)
            def _wrapped_dispatch_forward(self: Any, *args: Any, **kwargs: Any) -> Any:
                _bind_cls(type(self))
                return raw_dispatch(self, *args, **kwargs)

            _wrapped_dispatch_forward._gpustack_forged_wrapped = True  # type: ignore[attr-defined]
            custom_op_cls.dispatch_forward = _wrapped_dispatch_forward

    # 3. Bind matching operator classes exposed directly on the module (SGLang/vLLM layer modules).
    for attr_name in dir(mod):
        if attr_name.startswith("_"):
            continue
        try:
            attr_val = getattr(mod, attr_name)
        except Exception:
            continue
        if not isinstance(attr_val, type) or attr_val is custom_op_cls:
            continue
        _bind_cls(attr_val, explicit_name=attr_name)


def _attach_overrides_to_module(
    mod: Any,
    *,
    target_name: str,
    engine: str,
    op_families: tuple[str, ...] | None = None,
) -> KernelLoadStatus:
    """Attach verified lazy override hooks onto a target module without eager heavy imports."""
    registry = get_process_kernel_registry()
    if not os.environ.get(ENV_KERNEL_ARTIFACT_DIR, "").strip():
        return registry.status

    status = ensure_process_kernels_loaded(engine=engine)
    registry.mark_target_hooked(target_name)
    if getattr(mod, "_gpustack_kernel_loader_patched", False):
        return status

    selected: dict[str, LoadedKernelOverride] = {}
    by_family: dict[str, list[LoadedKernelOverride]] = {}
    for override in status.overrides.values():
        if not override.dispatchable:
            continue
        if op_families is None or override.op_family in op_families:
            selected[override.op_family] = override
            by_family.setdefault(override.op_family, []).append(override)

    # Expose registry metadata cleanly on the module for custom-op / layer dispatch.
    mod._gpustack_kernel_overrides = selected
    mod._gpustack_dispatch_manifest_digest = status.dispatch_manifest_digest
    mod._gpustack_loaded_kernel_keys = list(status.loaded_kernel_keys)

    # Bind forged callables into real vLLM CustomOp / SGLang layer dispatch methods.
    _bind_overrides_to_module_classes(mod, by_family=by_family, target_name=target_name)

    # If the target module exposes a custom-op registration hook, register lazy shims.
    register_fn = getattr(mod, "register_gpustack_override", None)
    if callable(register_fn):
        for family, override in selected.items():
            _safe_register_override(register_fn, family, override, target_name)

    mod._gpustack_kernel_loader_patched = True
    return status


_ENGINE_HOOK_MODULE_SPECS: dict[str, tuple[tuple[str, tuple[str, ...] | None], ...]] = {
    "vllm": (
        ("vllm.model_executor.custom_op", None),
        (
            "vllm.model_executor.layers.layernorm",
            ("rmsnorm", "fused_add_rmsnorm", "layernorm"),
        ),
        ("vllm.model_executor.layers.rotary_embedding", ("rope_kv_append",)),
        ("vllm.model_executor.layers.rotary_embedding.base", ("rope_kv_append",)),
        ("vllm.model_executor.layers.activation", ("activation_quant",)),
        (
            "vllm.model_executor.layers.mamba.mamba_mixer2",
            ("linear_attention_recurrent",),
        ),
        ("vllm.model_executor.layers.mamba.gdn", ("linear_attention_recurrent",)),
        (
            "vllm.model_executor.layers.linear_attention",
            ("linear_attention_recurrent",),
        ),
        ("vllm.v1.worker.gpu_model_runner", None),
    ),
    "sglang": (
        ("sglang.srt.model_executor.model_runner", None),
        (
            "sglang.srt.layers.layernorm",
            ("rmsnorm", "fused_add_rmsnorm", "layernorm"),
        ),
        ("sglang.srt.layers.rotary_embedding", ("rope_kv_append",)),
        ("sglang.srt.layers.rotary_embedding.base", ("rope_kv_append",)),
        ("sglang.srt.layers.activation", ("activation_quant",)),
        (
            "sglang.srt.layers.attention.mamba.mamba2",
            ("linear_attention_recurrent",),
        ),
        (
            "sglang.srt.layers.attention.fla.gated_delta_net",
            ("linear_attention_recurrent",),
        ),
        (
            "sglang.srt.layers.linear_attention",
            ("linear_attention_recurrent",),
        ),
    ),
}


def _class_has_wrappable_dispatch_method(op_cls: type[Any]) -> bool:
    """Return True iff _wrap_class_dispatch_methods can wrap a dispatch method on op_cls."""
    for method_name in _DISPATCH_METHOD_NAMES:
        raw_attr = op_cls.__dict__.get(method_name)
        if raw_attr is None:
            continue
        orig_fn = raw_attr.__func__ if isinstance(raw_attr, staticmethod) else raw_attr
        if callable(orig_fn):
            return True
    raw_fwd = op_cls.__dict__.get("forward")
    if raw_fwd is not None:
        orig_fn = raw_fwd.__func__ if isinstance(raw_fwd, staticmethod) else raw_fwd
        if callable(orig_fn):
            return True
    return False


def _collect_hookable_families_from_module(
    mod: Any, allowed_families: tuple[str, ...] | None
) -> set[str]:
    """Inspect a loaded engine module using the same class-resolution rules as override binding."""
    found: set[str] = set()
    allowed_set = set(allowed_families) if allowed_families is not None else None

    def _record_many(families: tuple[str, ...]) -> None:
        for family in families:
            if family and (allowed_set is None or family in allowed_set):
                found.add(family)

    op_registry = getattr(mod, "op_registry", None)
    if isinstance(op_registry, dict):
        for reg_name, op_cls in list(op_registry.items()):
            if not isinstance(op_cls, type):
                continue
            if not _class_has_wrappable_dispatch_method(op_cls):
                continue
            _record_many(
                _resolve_op_families_for_class(op_cls, explicit_name=str(reg_name))
            )

    custom_op_cls = getattr(mod, "CustomOp", None)
    for attr_name in dir(mod):
        if attr_name.startswith("_"):
            continue
        try:
            attr_val = getattr(mod, attr_name)
        except Exception:
            continue
        if not isinstance(attr_val, type) or attr_val is custom_op_cls:
            continue
        if not _class_has_wrappable_dispatch_method(attr_val):
            continue
        _record_many(_resolve_op_families_for_class(attr_val, explicit_name=attr_name))

    existing_overrides = getattr(mod, "_gpustack_kernel_overrides", None)
    if isinstance(existing_overrides, dict):
        for fam in existing_overrides:
            if isinstance(fam, str):
                _record_many((fam.strip().lower(),))

    return found


def discover_runtime_hookable_op_families(engine: str | None) -> frozenset[str] | None:
    """Introspect loaded engine modules in sys.modules to find truly hookable M1 op families.

    Returns ``None`` when none of the engine's hooked modules are loaded in the current
    process (e.g., offline CLI / unit tests), allowing callers to fall back to static
    family defaults without eagerly importing heavy engine frameworks.
    """
    eng = (engine or "").strip().lower()
    specs = _ENGINE_HOOK_MODULE_SPECS.get(eng)
    if specs is None:
        return None
    found_any_module = False
    discovered: set[str] = set()
    for mod_name, allowed_families in specs:
        mod = sys.modules.get(mod_name)
        if mod is None:
            continue
        found_any_module = True
        discovered.update(_collect_hookable_families_from_module(mod, allowed_families))
    if not found_any_module:
        return None
    return frozenset(discovered)


def patch_vllm_custom_op_module(mod: Any) -> KernelLoadStatus:
    """Lazy post-import hook for vllm.model_executor.custom_op."""
    return _attach_overrides_to_module(
        mod,
        target_name="vllm.model_executor.custom_op",
        engine="vLLM",
    )


def patch_vllm_layernorm_module(mod: Any) -> KernelLoadStatus:
    """Lazy post-import hook for vllm.model_executor.layers.layernorm."""
    return _attach_overrides_to_module(
        mod,
        target_name="vllm.model_executor.layers.layernorm",
        engine="vLLM",
        op_families=("rmsnorm", "fused_add_rmsnorm", "layernorm"),
    )


def patch_vllm_rotary_embedding_module(mod: Any) -> KernelLoadStatus:
    """Lazy post-import hook for vllm.model_executor.layers.rotary_embedding."""
    return _attach_overrides_to_module(
        mod,
        target_name="vllm.model_executor.layers.rotary_embedding",
        engine="vLLM",
        op_families=("rope_kv_append",),
    )


def patch_vllm_activation_module(mod: Any) -> KernelLoadStatus:
    """Lazy post-import hook for vllm.model_executor.layers.activation."""
    return _attach_overrides_to_module(
        mod,
        target_name="vllm.model_executor.layers.activation",
        engine="vLLM",
        op_families=("activation_quant",),
    )


def patch_vllm_linear_attention_module(
    mod: Any, *, target_name: str = "vllm.model_executor.layers.linear_attention"
) -> KernelLoadStatus:
    """Lazy post-import hook for vLLM linear-attention / GDN / Mamba2 layer modules."""
    return _attach_overrides_to_module(
        mod,
        target_name=target_name,
        engine="vLLM",
        op_families=("linear_attention_recurrent",),
    )


def patch_vllm_gpu_model_runner_module(mod: Any) -> KernelLoadStatus:
    """Lazy post-import hook for vllm.v1.worker.gpu_model_runner."""
    return _attach_overrides_to_module(
        mod,
        target_name="vllm.v1.worker.gpu_model_runner",
        engine="vLLM",
    )


def patch_sglang_model_runner_module(mod: Any) -> KernelLoadStatus:
    """Lazy post-import hook for sglang.srt.model_executor.model_runner."""
    return _attach_overrides_to_module(
        mod,
        target_name="sglang.srt.model_executor.model_runner",
        engine="SGLang",
    )


def patch_sglang_layernorm_module(mod: Any) -> KernelLoadStatus:
    """Lazy post-import hook for sglang.srt.layers.layernorm."""
    return _attach_overrides_to_module(
        mod,
        target_name="sglang.srt.layers.layernorm",
        engine="SGLang",
        op_families=("rmsnorm", "fused_add_rmsnorm", "layernorm"),
    )


def patch_sglang_rotary_embedding_module(mod: Any) -> KernelLoadStatus:
    """Lazy post-import hook for sglang.srt.layers.rotary_embedding."""
    return _attach_overrides_to_module(
        mod,
        target_name="sglang.srt.layers.rotary_embedding",
        engine="SGLang",
        op_families=("rope_kv_append",),
    )


def patch_sglang_activation_module(mod: Any) -> KernelLoadStatus:
    """Lazy post-import hook for sglang.srt.layers.activation."""
    return _attach_overrides_to_module(
        mod,
        target_name="sglang.srt.layers.activation",
        engine="SGLang",
        op_families=("activation_quant",),
    )


def patch_sglang_linear_attention_module(
    mod: Any, *, target_name: str = "sglang.srt.layers.linear_attention"
) -> KernelLoadStatus:
    """Lazy post-import hook for SGLang linear-attention / GDN / Mamba2 layer modules."""
    return _attach_overrides_to_module(
        mod,
        target_name=target_name,
        engine="SGLang",
        op_families=("linear_attention_recurrent",),
    )


__all__ = [
    "ARTIFACT_FORMAT_DEVICE_AOT",
    "ARTIFACT_FORMAT_PYTHON_SOURCE",
    "CUSTOM_OP_SUPPORTED_FAMILIES",
    "DEFAULT_KERNEL_ARTIFACT_DIR",
    "DISPATCH_STAT_FIELDS",
    "ENV_KERNEL_ENABLE_DEVICE_AOT",
    "ENV_KERNEL_MAX_WORKSPACE_BYTES",
    "UNSUPPORTED_KERNEL_ARTIFACT_ERROR",
    "DeviceAotKernelOverride",
    "KernelDispatchRegistry",
    "KernelKeyDispatchStats",
    "KernelLoadStatus",
    "LoadedKernelOverride",
    "PluginDeviceLauncherAdapter",
    "aggregate_kernel_reports",
    "arch_compatible",
    "discover_runtime_hookable_op_families",
    "ensure_process_kernels_loaded",
    "ensure_torch_custom_op",
    "get_process_kernel_registry",
    "get_process_kernel_report",
    "install_plugin_dispatch",
    "is_device_aot_enabled",
    "load_kernel_dispatch_manifest",
    "normalize_arch",
    "patch_sglang_activation_module",
    "patch_sglang_layernorm_module",
    "patch_sglang_linear_attention_module",
    "patch_sglang_model_runner_module",
    "patch_sglang_rotary_embedding_module",
    "patch_torch_cuda_graph",
    "patch_vllm_activation_module",
    "patch_vllm_custom_op_module",
    "patch_vllm_gpu_model_runner_module",
    "patch_vllm_layernorm_module",
    "patch_vllm_linear_attention_module",
    "patch_vllm_rotary_embedding_module",
    "preallocate_kernel_workspaces",
    "reset_process_kernel_registry",
]
