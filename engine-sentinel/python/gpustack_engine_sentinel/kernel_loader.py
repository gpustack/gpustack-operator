"""Lazy startup kernel dispatch loader reading /var/lib/gpustack/kernels/dispatch-manifest.json."""

from __future__ import annotations

import contextlib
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
from collections.abc import Callable
from dataclasses import dataclass, field
from functools import wraps
from pathlib import Path
from typing import Any

from gpustack_engine_sentinel.probe import (
    ALLOWED_OP_FAMILIES,
    canonical_engine_name,
    classify_op_family,
    is_excluded_operator,
    normalize_arch,
    normalize_engine_version,
    parse_local_kernel_key,
)
from gpustack_engine_sentinel.protocol import (
    DEFAULT_KERNEL_ARTIFACT_DIR,
    DISPATCH_MANIFEST_SCHEMA_VERSION,
    ENV_KERNEL_ARTIFACT_DIR,
)
from gpustack_engine_sentinel.verifier_families.m2_moe_gemm import (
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

    def load_callable(self) -> Callable[..., Any]:
        """Lazily import and return the override callable inside worker execution only."""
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
        stats_dict = dict(sorted(raw_stats_items, key=lambda kv: kv[0]))
        if self.worker_boot_id:
            out["worker_boot_id"] = self.worker_boot_id
        if self.rank is not None:
            out["rank"] = int(self.rank)
        if stats_dict or self.loaded_kernel_keys:
            for key in self.loaded_kernel_keys:
                stats_dict.setdefault(key, KernelKeyDispatchStats().to_dict())
            out["kernel_dispatch_stats"] = stats_dict
            if self.worker_boot_id:
                rank_entry: dict[str, Any] = {
                    "worker_boot_id": self.worker_boot_id,
                    "rank": int(self.rank) if self.rank is not None else 0,
                    "loaded_kernel_keys": list(self.loaded_kernel_keys),
                    "kernel_dispatch_stats": stats_dict,
                }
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
            ):
                return {"head_dim": dim_val}
            if op_family == "moe_router_topk":
                return {"num_experts_local": dim_val}
            if op_family in ("sampling_logits", "speculative_verify"):
                return {"vocab_size_local": dim_val}
    return {}


def load_kernel_dispatch_manifest(
    artifact_dir: Path | str | None,
    *,
    engine: str | None = None,
    engine_version: str | None = None,
    manufacturer: str | None = None,
    architecture: str | None = None,
) -> KernelLoadStatus:
    """Validate and lazily index dispatch-manifest.json without importing torch/triton/flashinfer."""
    if artifact_dir is None or not str(artifact_dir).strip():
        return KernelLoadStatus(configured=False)

    root = Path(str(artifact_dir).strip())
    status = KernelLoadStatus(configured=True, artifact_dir=str(root))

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

    if manifest.get("schemaVersion") != DISPATCH_MANIFEST_SCHEMA_VERSION:
        status.kernel_load_error = UNSUPPORTED_KERNEL_ARTIFACT_ERROR
        return status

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
        try:
            parsed = parse_local_kernel_key(
                raw_key, allow_fp8_block_scaled=fp8_arch_supported
            )
        except ValueError:
            status.skipped_kernel_keys.append(str(raw_key))
            continue

        op_fam = parsed["op_family"]
        is_valid_m2 = op_fam == OP_MOE_GROUPED_GEMM or (
            op_fam == OP_FP8_BLOCK_SCALED_GEMM
            and fp8_arch_supported
            and supports_fp8_block_scaled_gemm(
                parsed["architecture"], manufacturer=parsed["manufacturer"]
            )
        )
        if (
            op_fam not in ALLOWED_OP_FAMILIES and not is_valid_m2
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

        lib_rel = entry.get("libraryPath")
        lib_file = _resolve_regular_file_under(root, str(lib_rel or ""))
        if lib_file is None:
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

        trace_rel = entry.get("tracePath")
        trace_file = (
            _resolve_regular_file_under(root, str(trace_rel))
            if isinstance(trace_rel, str) and trace_rel.strip()
            else None
        )
        if trace_rel and trace_file is None:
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
        override = LoadedKernelOverride(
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
        )
        status.overrides[raw_key.strip()] = override
        status.loaded_kernel_keys.append(raw_key.strip())

    status.loaded_kernel_keys = sorted(set(status.loaded_kernel_keys))
    status.skipped_kernel_keys = sorted(set(status.skipped_kernel_keys))
    return status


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

    def _ingest_worker_entry(entry: dict[str, Any]) -> None:
        w_bid = str(entry.get("worker_boot_id") or entry.get("boot_id") or "").strip()
        raw_stats = entry.get("kernel_dispatch_stats")
        parsed_stats: dict[str, dict[str, int]] = {}
        if isinstance(raw_stats, dict):
            for k, v in raw_stats.items():
                parsed_stats[str(k)] = KernelKeyDispatchStats.from_dict(v).to_dict()
        if not w_bid:
            if parsed_stats:
                anonymous_stats.append(parsed_stats)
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

    for r in present:
        nested = r.get("worker_ranks")
        if isinstance(nested, list) and nested:
            for item in nested:
                if isinstance(item, dict):
                    _ingest_worker_entry(item)
        elif "kernel_dispatch_stats" in r or "worker_boot_id" in r:
            _ingest_worker_entry(r)

    summed_stats: dict[str, dict[str, int]] = {}
    for w_entry in by_boot_id.values():
        for k, v in w_entry["kernel_dispatch_stats"].items():
            summed_stats[k] = (
                _sum_stats(summed_stats[k], v) if k in summed_stats else dict(v)
            )
    for anon in anonymous_stats:
        for k, v in anon.items():
            summed_stats[k] = (
                _sum_stats(summed_stats[k], v) if k in summed_stats else dict(v)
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
            if shape and len(shape) >= 3:
                if shape[-2] != expected:
                    return False
            elif shape and len(shape) >= 1:
                hd = override.const_axes.get("head_dim")
                if hd is None and instance is not None:
                    hd = getattr(
                        instance, "head_size", getattr(instance, "head_dim", None)
                    )
                if not (isinstance(hd, int) and hd > 0 and shape[-1] == expected * hd):
                    return False
            else:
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
        if (
            "cos" in param_names
            and "sin" in param_names
            and "positions" not in param_names
        ):
            # vLLM/SGLang RotaryEmbedding passes (positions, query, key[, offsets]).
            # Only dispatch (q, k, cos, sin) overrides when instance exposes a matching
            # full-dim NeoX cos_sin_cache for 3D (num_tokens, num_heads, head_dim) tensors;
            # otherwise fall back cleanly to stock RoPE without tripping kernel_load_error.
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
                or rotary_dim != head_size
                or getattr(query, "ndim", 0) != 3
                or getattr(key, "ndim", 0) != 3
                or query.shape[-1] != head_size
                or key.shape[-1] != head_size
                or getattr(positions, "ndim", 0) != 1
            ):
                return False, None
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
            return True, fn(query, key, cos_full, sin_full)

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


def _ensure_torch_custom_op(
    override: LoadedKernelOverride,
    op_family: str,
    target_name: str,
) -> Callable[..., Any] | None:
    """Register a Dynamo/fullgraph-safe torch.library.custom_op for a forged override."""
    if op_family not in ("rmsnorm", "layernorm", "activation_quant"):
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
    op_short_name = f"{op_family}_{key_hash}"
    qualname = f"gpustack_forged::{op_short_name}"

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

        def _record_failure() -> None:
            failed_holder[0] = True
            registry = get_process_kernel_registry()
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

        try:
            if op_family == "rmsnorm":

                def _impl(x: Any, weight: Any, eps: float) -> Any:
                    fn = _get_callable()
                    if fn is not None:
                        try:
                            out = fn(x, weight, eps)
                        except Exception:
                            _record_failure()
                            get_process_kernel_registry().record_runtime_fallback(
                                override.local_kernel_key, torch_mod=torch_mod
                            )
                        else:
                            get_process_kernel_registry().record_execution_hit(
                                override.local_kernel_key,
                                compiled=True,
                                torch_mod=torch_mod,
                            )
                            return out
                    else:
                        get_process_kernel_registry().record_runtime_fallback(
                            override.local_kernel_key, torch_mod=torch_mod
                        )
                    xf = x.float()
                    return (
                        xf
                        * torch_mod.rsqrt(xf.pow(2).mean(-1, keepdim=True) + float(eps))
                        * weight.float()
                    ).to(x.dtype)

                op = custom_op_fn(
                    qualname,
                    _impl,
                    mutates_args=(),
                    schema="(Tensor x, Tensor weight, float eps) -> Tensor",
                )

                def _fake_rms(x: Any, weight: Any, eps: float) -> Any:
                    del weight, eps
                    return torch_mod.empty_like(x)

                op.register_fake(_fake_rms)

            elif op_family == "layernorm":

                def _impl_ln(x: Any, weight: Any, bias: Any, eps: float) -> Any:
                    fn = _get_callable()
                    if fn is not None:
                        try:
                            out = fn(x, weight, bias, eps)
                        except Exception:
                            _record_failure()
                            get_process_kernel_registry().record_runtime_fallback(
                                override.local_kernel_key, torch_mod=torch_mod
                            )
                        else:
                            get_process_kernel_registry().record_execution_hit(
                                override.local_kernel_key,
                                compiled=True,
                                torch_mod=torch_mod,
                            )
                            return out
                    else:
                        get_process_kernel_registry().record_runtime_fallback(
                            override.local_kernel_key, torch_mod=torch_mod
                        )
                    return torch_mod.nn.functional.layer_norm(
                        x, (x.shape[-1],), weight, bias, float(eps)
                    )

                op = custom_op_fn(
                    qualname,
                    _impl_ln,
                    mutates_args=(),
                    schema="(Tensor x, Tensor weight, Tensor? bias, float eps) -> Tensor",
                )

                def _fake_ln(x: Any, weight: Any, bias: Any, eps: float) -> Any:
                    del weight, bias, eps
                    return torch_mod.empty_like(x)

                op.register_fake(_fake_ln)

            else:

                def _impl_act(x: Any) -> Any:
                    fn = _get_callable()
                    if fn is not None:
                        try:
                            out = fn(x)
                        except Exception:
                            _record_failure()
                            get_process_kernel_registry().record_runtime_fallback(
                                override.local_kernel_key, torch_mod=torch_mod
                            )
                        else:
                            get_process_kernel_registry().record_execution_hit(
                                override.local_kernel_key,
                                compiled=True,
                                torch_mod=torch_mod,
                            )
                            return out
                    else:
                        get_process_kernel_registry().record_runtime_fallback(
                            override.local_kernel_key, torch_mod=torch_mod
                        )
                    half = x.shape[-1] // 2
                    if half == 0:
                        return torch_mod.nn.functional.silu(x)
                    return (
                        torch_mod.nn.functional.silu(x[..., :half])
                        * x[..., half : 2 * half]
                    )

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

        except Exception:
            LOGGER.debug(
                "Could not register torch custom_op for %s; compiled trace will use stock op",
                qualname,
                exc_info=True,
            )
            return None

        _REGISTERED_CUSTOM_OPS[qualname] = op
        return op


def _build_compiled_dispatcher(
    op_family: str,
    overrides: list[LoadedKernelOverride],
    target_name: str,
) -> Callable[[Any, tuple[Any, ...], dict[str, Any]], Any] | None:
    """Build a lock-free, Dynamo/fullgraph-safe dispatcher backed by torch.library.custom_op."""
    entries: list[tuple[int | None, Callable[..., Any]]] = []
    for ov in overrides:
        if not ov.dispatchable:
            continue
        custom_op = _ensure_torch_custom_op(ov, op_family, target_name)
        if custom_op is None:
            continue
        expected_dim = ov.const_axes.get("hidden_size")
        entries.append((expected_dim, custom_op))

    if not entries:
        return None

    op_entries = tuple(entries)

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
            for expected_dim, custom_op in op_entries:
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
            for expected_dim, custom_op in op_entries:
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
            for expected_dim, custom_op in op_entries:
                if expected_dim is None or last_dim == expected_dim:
                    return custom_op(x)
            return _COMPILED_FALLBACK

        return _dispatch_act

    return None


def _make_forged_method_wrapper(
    orig_fn: Callable[..., Any],
    *,
    op_family: str,
    overrides: list[LoadedKernelOverride],
    is_static: bool,
    target_name: str,
) -> Callable[..., Any]:
    loaded_cache: dict[str, tuple[Callable[..., Any], inspect.Signature] | None] = {}
    patch_torch_cuda_graph()
    is_compiling_fn = _get_torch_is_compiling()
    is_dynamo_compiling_fn = _get_torch_is_dynamo_compiling()
    compiled_dispatch = (
        _build_compiled_dispatcher(op_family, overrides, target_name)
        if is_compiling_fn is not None
        else None
    )

    def _record_compile_fallback_stats(
        instance: Any, args: tuple[Any, ...], kwargs: dict[str, Any]
    ) -> None:
        registry = get_process_kernel_registry()
        for override in overrides:
            if not override.dispatchable:
                continue
            if _matches_const_axes(override, op_family, instance, args, kwargs):
                registry.record_compile_bypass(override.local_kernel_key)
            else:
                registry.record_shape_mismatch(override.local_kernel_key)

    def _try_dispatch(
        instance: Any, args: tuple[Any, ...], kwargs: dict[str, Any]
    ) -> tuple[bool, Any]:
        if getattr(_DISPATCH_GUARD, "active", False):
            return False, None
        patch_torch_cuda_graph()
        registry = get_process_kernel_registry()
        for override in overrides:
            if not override.dispatchable:
                continue
            if not _matches_const_axes(override, op_family, instance, args, kwargs):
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
                    fn, sig, op_family, instance, args, kwargs
                )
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

    if is_static:

        @wraps(orig_fn)
        def _static_wrapper(*args: Any, **kwargs: Any) -> Any:
            nonlocal is_compiling_fn, is_dynamo_compiling_fn, compiled_dispatch
            if is_compiling_fn is None and "torch" in sys.modules:
                is_compiling_fn = _get_torch_is_compiling()
                is_dynamo_compiling_fn = _get_torch_is_dynamo_compiling()
                if is_compiling_fn is not None and compiled_dispatch is None:
                    compiled_dispatch = _build_compiled_dispatcher(
                        op_family, overrides, target_name
                    )
            if is_compiling_fn is not None and is_compiling_fn():
                if compiled_dispatch is not None:
                    res = compiled_dispatch(None, args, kwargs)
                    if res is not _COMPILED_FALLBACK:
                        return res
                if is_dynamo_compiling_fn is None or not is_dynamo_compiling_fn():
                    _record_compile_fallback_stats(None, args, kwargs)
                return orig_fn(*args, **kwargs)
            dispatched, result = _try_dispatch(None, args, kwargs)
            if dispatched:
                return result
            return orig_fn(*args, **kwargs)

        _static_wrapper._gpustack_forged_wrapped = True  # type: ignore[attr-defined]
        return _static_wrapper

    @wraps(orig_fn)
    def _method_wrapper(self: Any, *args: Any, **kwargs: Any) -> Any:
        nonlocal is_compiling_fn, is_dynamo_compiling_fn, compiled_dispatch
        if is_compiling_fn is None and "torch" in sys.modules:
            is_compiling_fn = _get_torch_is_compiling()
            is_dynamo_compiling_fn = _get_torch_is_dynamo_compiling()
            if is_compiling_fn is not None and compiled_dispatch is None:
                compiled_dispatch = _build_compiled_dispatcher(
                    op_family, overrides, target_name
                )
        if is_compiling_fn is not None and is_compiling_fn():
            if compiled_dispatch is not None:
                res = compiled_dispatch(self, args, kwargs)
                if res is not _COMPILED_FALLBACK:
                    return res
            if is_dynamo_compiling_fn is None or not is_dynamo_compiling_fn():
                _record_compile_fallback_stats(self, args, kwargs)
            return orig_fn(self, *args, **kwargs)
        dispatched, result = _try_dispatch(self, args, kwargs)
        if dispatched:
            return result
        return orig_fn(self, *args, **kwargs)

    _method_wrapper._gpustack_forged_wrapped = True  # type: ignore[attr-defined]
    return _method_wrapper


def _camel_to_snake(name: str) -> str:
    step1 = _CAMEL_TO_SNAKE_1.sub(r"\1_\2", name)
    return _CAMEL_TO_SNAKE_2.sub(r"\1_\2", step1).lower()


def _resolve_op_family_for_class(
    op_cls: type[Any], explicit_name: str | None = None
) -> str | None:
    for candidate in (
        explicit_name,
        getattr(op_cls, "name", None),
        getattr(op_cls, "__name__", None),
    ):
        if isinstance(candidate, str) and candidate.strip():
            lowered = candidate.strip().lower()
            # Gated / group RMSNorm layers (e.g. RMSNormGated) have different math
            # (optional SiLU gating / group_size) and must not bind plain rmsnorm overrides.
            if "gated" in lowered:
                return None
            family = classify_op_family(candidate)
            if family is not None:
                return family
            snake = _camel_to_snake(candidate.strip())
            family = classify_op_family(snake)
            if family is not None:
                return family
    return None


def _wrap_class_dispatch_methods(
    op_cls: type[Any],
    *,
    op_family: str,
    overrides: list[LoadedKernelOverride],
    target_name: str,
) -> bool:
    if not isinstance(op_cls, type) or not overrides:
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
            op_family=op_family,
            overrides=overrides,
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
                    op_family=op_family,
                    overrides=overrides,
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

    # 1. Bind any classes already registered in vLLM's op_registry.
    op_registry = getattr(mod, "op_registry", None)
    if isinstance(op_registry, dict):
        for reg_name, op_cls in list(op_registry.items()):
            if not isinstance(op_cls, type):
                continue
            family = _resolve_op_family_for_class(op_cls, explicit_name=str(reg_name))
            if family and family in by_family:
                _wrap_class_dispatch_methods(
                    op_cls,
                    op_family=family,
                    overrides=by_family[family],
                    target_name=target_name,
                )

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
                    family = _resolve_op_family_for_class(
                        registered_cls, explicit_name=name
                    )
                    if family and family in by_family:
                        _wrap_class_dispatch_methods(
                            registered_cls,
                            op_family=family,
                            overrides=by_family[family],
                            target_name=target_name,
                        )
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
                family = _resolve_op_family_for_class(type(self))
                if family and family in by_family:
                    _wrap_class_dispatch_methods(
                        type(self),
                        op_family=family,
                        overrides=by_family[family],
                        target_name=target_name,
                    )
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
        family = _resolve_op_family_for_class(attr_val, explicit_name=attr_name)
        if family and family in by_family:
            _wrap_class_dispatch_methods(
                attr_val,
                op_family=family,
                overrides=by_family[family],
                target_name=target_name,
            )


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
        op_families=("rmsnorm", "layernorm"),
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
        op_families=("rmsnorm", "layernorm"),
    )


def patch_sglang_rotary_embedding_module(mod: Any) -> KernelLoadStatus:
    """Lazy post-import hook for sglang.srt.layers.rotary_embedding."""
    return _attach_overrides_to_module(
        mod,
        target_name="sglang.srt.layers.rotary_embedding",
        engine="SGLang",
        op_families=("rope_kv_append",),
    )


__all__ = [
    "DEFAULT_KERNEL_ARTIFACT_DIR",
    "DISPATCH_STAT_FIELDS",
    "UNSUPPORTED_KERNEL_ARTIFACT_ERROR",
    "KernelDispatchRegistry",
    "KernelKeyDispatchStats",
    "KernelLoadStatus",
    "LoadedKernelOverride",
    "aggregate_kernel_reports",
    "arch_compatible",
    "ensure_process_kernels_loaded",
    "get_process_kernel_registry",
    "get_process_kernel_report",
    "load_kernel_dispatch_manifest",
    "normalize_arch",
    "patch_sglang_layernorm_module",
    "patch_sglang_model_runner_module",
    "patch_sglang_rotary_embedding_module",
    "patch_torch_cuda_graph",
    "patch_vllm_activation_module",
    "patch_vllm_custom_op_module",
    "patch_vllm_gpu_model_runner_module",
    "patch_vllm_layernorm_module",
    "patch_vllm_rotary_embedding_module",
    "reset_process_kernel_registry",
]
