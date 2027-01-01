"""Zero-intrusion engine sentinel package for vLLM and SGLang."""

from __future__ import annotations

import contextlib
import hashlib
import importlib.abc
import importlib.machinery
import importlib.metadata
import os
import re
import shutil
import sys
import time
from pathlib import Path
from typing import Any


def _resolve_package_version() -> str:
    try:
        return importlib.metadata.version("gpustack-engine-sentinel")
    except importlib.metadata.PackageNotFoundError:
        return "0.0.0"


__version__: str = _resolve_package_version()

_BOOTSTRAP_INSTALLED = False

_VLLM_API_SERVER_TARGETS: frozenset[str] = frozenset(
    {
        "vllm.entrypoints.launchers.app",
        "vllm.entrypoints.launchers.api_server.app_state",
        "vllm.entrypoints.launchers.api_server.entry",
        "vllm.entrypoints.openai.api_server",
    }
)

# Strictly engine control-plane and worker-lifecycle entrypoints.
# Operator- and layer-specific kernel dispatch hooks are installed by the
# verified ForgeEnginePlugin/v1 bundle via plugin_host.attach_plugin_model_runner_hook().
_HOOK_TARGETS: frozenset[str] = _VLLM_API_SERVER_TARGETS | frozenset(
    {
        "vllm_omni.entrypoints.openai.api_server",
        "vllm.v1.engine.core",
        "vllm.v1.worker.gpu_model_runner",
        "vllm.v1.worker.gpu.model_runner",
        "sglang.srt.managers.scheduler",
        "sglang.srt.managers.scheduler_components.internal_state",
        "sglang.srt.entrypoints.http_server",
        "sglang.srt.model_executor.model_runner",
        "uvicorn.config",
    }
)


def _apply_target_hook(fullname: str, module: Any) -> None:
    if fullname in _VLLM_API_SERVER_TARGETS:
        from gpustack_engine_sentinel.vllm.hooks import patch_vllm_api_server_module

        patch_vllm_api_server_module(module)
    elif fullname == "vllm_omni.entrypoints.openai.api_server":
        from gpustack_engine_sentinel.vllm.hooks import (
            patch_vllm_omni_api_server_module,
        )

        patch_vllm_omni_api_server_module(module)
    elif fullname == "vllm.v1.engine.core":
        engine_core_cls = getattr(module, "EngineCore", None)
        if engine_core_cls is not None:
            from gpustack_engine_sentinel.vllm.utility import (
                attach_engine_core_utility,
            )

            attach_engine_core_utility(engine_core_cls)
    elif fullname in (
        "vllm.v1.worker.gpu_model_runner",
        "vllm.v1.worker.gpu.model_runner",
    ):
        from gpustack_engine_sentinel.plugin_host import (
            attach_plugin_model_runner_hook,
        )

        attach_plugin_model_runner_hook(
            module,
            target_name=fullname,
            engine="vLLM",
            class_names=("GPUModelRunner",),
        )
    elif fullname == "sglang.srt.managers.scheduler":
        from gpustack_engine_sentinel.sglang.hooks import (
            patch_sglang_scheduler_module,
        )

        patch_sglang_scheduler_module(module)
    elif fullname == "sglang.srt.managers.scheduler_components.internal_state":
        from gpustack_engine_sentinel.sglang.hooks import (
            patch_sglang_internal_state_module,
        )

        patch_sglang_internal_state_module(module)
    elif fullname == "sglang.srt.entrypoints.http_server":
        from gpustack_engine_sentinel.sglang.hooks import (
            patch_sglang_http_server_module,
        )

        patch_sglang_http_server_module(module)
    elif fullname == "sglang.srt.model_executor.model_runner":
        from gpustack_engine_sentinel.plugin_host import (
            attach_plugin_model_runner_hook,
        )

        attach_plugin_model_runner_hook(
            module,
            target_name=fullname,
            engine="SGLang",
            class_names=("ModelRunner",),
        )
    elif fullname == "uvicorn.config":
        from gpustack_engine_sentinel.uvicorn_hook import patch_uvicorn_config_module

        patch_uvicorn_config_module(module)


class _SentinelPostImportFinder(importlib.abc.MetaPathFinder):
    """Lazily patches vLLM and SGLang lifecycle modules on first import without eager framework imports."""

    def __init__(self) -> None:
        self._active: set[str] = set()

    def find_spec(
        self, fullname: str, path: Any, target: Any = None
    ) -> importlib.machinery.ModuleSpec | None:
        if fullname not in _HOOK_TARGETS or fullname in self._active:
            return None
        self._active.add(fullname)
        try:
            spec = importlib.machinery.PathFinder.find_spec(fullname, path, target)
        finally:
            self._active.discard(fullname)
        if spec is None or spec.loader is None:
            return spec
        orig_exec = getattr(spec.loader, "exec_module", None)
        if callable(orig_exec):

            def _wrapped_exec(module: Any) -> None:
                orig_exec(module)
                _apply_target_hook(fullname, module)

            spec.loader.exec_module = _wrapped_exec  # type: ignore[method-assign]
        return spec


_FORGE_CACHE_TAG_RE = re.compile(r"^forge-[0-9a-f]{16}$")
_STALE_FORGE_CACHE_GRACE_SECONDS = 600.0


def _isolate_compile_cache_for_forged_kernels() -> None:
    """Scope VLLM_CACHE_ROOT / TORCHINDUCTOR_CACHE_DIR per manifest+plugin digest.

    Prevents vLLM's persistent ``torch_aot_compile`` disk cache from replaying a stale
    pre-forge compiled graph when a promoted kernel manifest or engine plugin changes.
    """
    art_dir = os.environ.get("GPUSTACK_KERNEL_ARTIFACT_DIR", "").strip()
    if not art_dir:
        return
    manifest_path = Path(art_dir) / "dispatch-manifest.json"
    try:
        manifest_bytes = manifest_path.read_bytes()
    except OSError:
        return
    hasher = hashlib.sha256(manifest_bytes)
    plugin_dir = os.environ.get("GPUSTACK_FORGE_ENGINE_PLUGIN_DIR", "").strip()
    if plugin_dir:
        checksum_path = Path(plugin_dir) / "checksums.sha256"
        with contextlib.suppress(OSError):
            hasher.update(checksum_path.read_bytes())
    tag = f"forge-{hasher.hexdigest()[:16]}"
    now = time.time()
    for env_key in ("VLLM_CACHE_ROOT", "TORCHINDUCTOR_CACHE_DIR"):
        base = os.environ.get(env_key, "").strip()
        if not base:
            continue
        if Path(base).name == tag:
            continue
        scoped = os.path.join(base, tag)
        try:
            os.makedirs(scoped, exist_ok=True)
        except OSError:
            continue
        # Best-effort prune only stale sentinel-owned forge-<16hex> dirs older than the grace window
        # so concurrently running sibling processes with different digests keep their live caches.
        with contextlib.suppress(OSError):
            for entry in os.scandir(base):
                if (
                    entry.name != tag
                    and _FORGE_CACHE_TAG_RE.fullmatch(entry.name)
                    and entry.is_dir(follow_symlinks=False)
                ):
                    with contextlib.suppress(OSError):
                        mtime = entry.stat(follow_symlinks=False).st_mtime
                        if (now - mtime) > _STALE_FORGE_CACHE_GRACE_SECONDS:
                            shutil.rmtree(entry.path, ignore_errors=True)
        os.environ[env_key] = scoped


def bootstrap_process() -> None:
    """Install lazy import hooks in the current interpreter (main or spawned child)."""
    global _BOOTSTRAP_INSTALLED
    if _BOOTSTRAP_INSTALLED:
        return
    _BOOTSTRAP_INSTALLED = True

    _isolate_compile_cache_for_forged_kernels()

    if not any(isinstance(f, _SentinelPostImportFinder) for f in sys.meta_path):
        sys.meta_path.insert(0, _SentinelPostImportFinder())

    for target in tuple(_HOOK_TARGETS):
        loaded = sys.modules.get(target)
        if loaded is not None:
            _apply_target_hook(target, loaded)


install_bootstrap = bootstrap_process

__all__ = [
    "__version__",
    "bootstrap_process",
]
