"""The HIXL runtime seam: lazy, API-checked, fail-closed.

Nothing in this module imports hixl, torch, or torch_npu at module scope,
so the wheel stays pure Python (py3-none-any) and installs anywhere: a
CPU-only host probes the stack — learning what is missing instead of
crashing — and an Ascend host reaches the vendor API through one seam,
the HixlAPI protocol below, implemented once over the reviewed package
(RealHixlAPI, every import inside a method) and once for tests (the
injected fake in testing.py). No C extension is built at wheel time; any
native bridge a later release needs stays a version-pinned separate
decision, never a compilation step smuggled into this package.
"""

import ctypes
import importlib.util
import json
import os
import stat
import threading
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass
from importlib import metadata
from typing import Protocol

from gpustack_model_transfer.backends.hixl.errors import (
    RuntimeUnavailableError,
    TransferRefusedError,
    VersionMismatchError,
)
from gpustack_model_transfer.backends.hixl.memory import AlignedHostBuffer
from gpustack_model_transfer.core.errors import SourceUnavailableError
from gpustack_model_transfer.envs import get_envs

_FLAT_PROTOCOL_DESC_KEY = "comm_resource_config.protocol_desc"
_FLAT_NIC_TOPO_PATH_KEY = "comm_resource_config.nic_topo_path"
_DEFAULT_HIXLEP_DIRS = ("/host/etc/hixlep", "/etc/hixlep")
_ACL_LIB_CANDIDATES = ("libacl_rt.so", "libascendcl.so")
_COMM_RES_REMEDIATION = (
    "set local_comm_res_path to an explicit endpoint file or set ASCEND_LOCAL_COMM_RES"
)

# Source-review provenance only; runtime admission does not compare versions.
PINNED_VERSION = "0.0.1"
PINNED_COMMIT = "cf8617188bbcc48e5eeca27572ea27bb80622da4"

# The pieces the real-host path needs. torch must be imported before
# torch_npu (the npu backend registers onto the running torch), and hixl
# after both. All are probed, never imported eagerly.
_REQUIRED_MODULES = ("hixl",)
_DEVICE_MODULES = ("torch", "torch_npu")


@dataclass(frozen=True)
class RuntimeReadiness:
    """What the host has, and what is missing for the real transport."""

    hixl_available: bool
    version: str
    torch_available: bool
    torch_npu_available: bool
    npu_available: bool
    missing: tuple

    @property
    def ready(self) -> bool:
        return not self.missing


@dataclass(frozen=True)
class TransferOutcome:
    """One submitted transfer's observed state at a poll.

    state is the backend's own word: "succeeded" and "failed" are
    terminal, "pending" is not. enforcement says who refused a denied
    transfer — only "backend" counts as enforcement.
    """

    state: str
    detail: str = ""
    enforcement: str = ""


class RegistrationRetainedError(RuntimeError):
    """A registration the backend refused to release is now retained.

    retainment is the live quarantine owner: it holds the exact native
    handles and strong buffer references, so nothing is finalized until
    the source service disposes it through a qualified fence. The
    exception is how the wrapper tells the service what it must hold.
    """

    def __init__(self, retainment, message: str):
        super().__init__(message)
        self.retainment = retainment


class _Retainment:
    """Strong references to a leaked registration's handles and buffers.

    Holding the buffers is what keeps the pinned addresses real; holding
    the handles is what lets a qualified fence deregister them later. An
    exception message naming a leak would retain nothing — the objects
    would be finalized the moment the frames unwound.
    """

    def __init__(self, handles: dict, buffers: dict, detail: str):
        self.handles = dict(handles)
        self.buffers = dict(buffers)
        self.detail = detail
        self.owners = ()


_RETAINED: list = []
_RETAINED_LOCK = threading.Lock()


def retain_registration(handles: dict, buffers: dict, detail: str) -> _Retainment:
    """Move a leaked registration into the process-wide quarantine owner."""
    retainment = _Retainment(handles, buffers, detail)
    with _RETAINED_LOCK:
        _RETAINED.append(retainment)
    return retainment


def retained_registrations() -> tuple:
    """Every registration currently retained; diagnostics and fences read
    this, never shared status."""
    with _RETAINED_LOCK:
        return tuple(_RETAINED)


def release_retained(retainment) -> bool:
    """Drop one retainment once a qualified fence has disposed of it."""
    with _RETAINED_LOCK:
        try:
            _RETAINED.remove(retainment)
        except ValueError:
            return False
        return True


class HixlAPI(Protocol):
    """The transport surface this backend drives.

    The real implementation wraps the reviewed hixl package; tests inject
    a fake with the same surface. Everything here is a backend boundary.
    """

    version: str

    def create_agent(self, name: str, settings: dict) -> object:
        """Create one agent. settings carry the agent's own transport
        options; the implementation applies them to this agent alone."""

    def register_memory(self, agent, buffers: dict) -> object:
        """Register named owned buffers in the CONSUMING process, per the
        documented ordering; returns a registration handle."""

    def connect(self, agent, peer: dict) -> object:
        """Connect to a peer. Registration must precede this."""

    def disconnect(self, agent, connection) -> None:
        """Disconnect a connection. This must precede deregistration."""

    def deregister(self, agent, registration) -> None:
        """Deregister memory. Disconnection must precede this."""

    def submit_write(
        self,
        agent,
        registration,
        connection,
        window_name: str,
        source: dict,
        length: int,
    ) -> str:
        """Submit the source-initiated direction for length bytes between
        the peer's published remote address and the named window; returns
        the operation id. source carries {'addr': int}: the vendor library
        moves addresses, never file names. A binding that executes a WRITE
        on the submitting engine — pushing that process's own window bytes
        outward — must refuse here rather than overwrite the peer, because
        the source-initiated shape belongs to the source's own process."""

    def submit_read(
        self,
        agent,
        registration,
        connection,
        window_name: str,
        source: dict,
        length: int,
    ) -> str:
        """Submit the target-initiated direction: pull length bytes from
        the peer's published remote address into the named window; the
        direction a consuming process can always honor, present so the
        other direction's isolation can be probed, not presumed."""

    def poll(self, agent, operation_id: str) -> TransferOutcome:
        """Observe one submitted operation's state, without deciding it."""

    def device_memory_bytes(self, agent) -> int:
        """Device-wide NPU runtime allocations outside any framework
        allocator; the accounting compares this, not live tensor bytes."""

    def describe_connection(self, connection) -> list:
        """The records connection setup and rendezvous would emit."""


def probe_runtime() -> RuntimeReadiness:
    """Probe the stack without importing it: availability by spec, the
    version by an import only when the package is there."""
    missing = []
    hixl_available = _importable("hixl")
    torch_available = _importable("torch")
    torch_npu_available = _importable("torch_npu")
    npu_available = False
    version = ""
    if not hixl_available:
        missing.append("hixl")
    else:
        version = _hixl_version()
    if not torch_available:
        missing.append("torch")
    if not torch_npu_available:
        missing.append("torch_npu")
    if torch_available and torch_npu_available:
        try:
            import torch
            import torch_npu  # noqa: F401

            npu_available = bool(torch.npu.is_available())
        except Exception as exc:
            missing.append(f"npu stack: {exc}")
        else:
            if not npu_available:
                missing.append("npu")
    return RuntimeReadiness(
        hixl_available=hixl_available,
        version=version,
        torch_available=torch_available,
        torch_npu_available=torch_npu_available,
        npu_available=npu_available,
        missing=tuple(missing),
    )


def _normalize_global_resource_dict(raw_obj: dict) -> dict:
    """Normalize nested comm_resource_config.protocol_desc to HIXL's flat dotted key."""
    nested = raw_obj.get("comm_resource_config")
    if not isinstance(nested, dict) or "protocol_desc" not in nested:
        return dict(raw_obj)
    nested_copy = dict(nested)
    nested_proto = nested_copy.pop("protocol_desc")
    has_flat = _FLAT_PROTOCOL_DESC_KEY in raw_obj
    normalized: dict = {}
    for key, value in raw_obj.items():
        if key == "comm_resource_config":
            if not has_flat:
                normalized[_FLAT_PROTOCOL_DESC_KEY] = nested_proto
            if nested_copy:
                normalized["comm_resource_config"] = nested_copy
        else:
            normalized[key] = value
    return normalized


def _resolve_acl_physical_device_id(*, loader=None) -> int:
    """Resolve the active ACL thread's physical NPU ID without guessing device 0."""
    lib_loader = ctypes.CDLL if loader is None else loader
    get_device = None
    get_phy_id = None
    for lib_name in _ACL_LIB_CANDIDATES:
        try:
            lib = lib_loader(lib_name)
        except OSError:
            continue
        if get_device is None:
            get_device = getattr(lib, "aclrtGetDevice", None)
        if get_phy_id is None:
            get_phy_id = getattr(lib, "aclrtGetPhyDevIdByUserDevId", None)
        if get_device is not None and get_phy_id is not None:
            break
    if not callable(get_device) or not callable(get_phy_id):
        raise SourceUnavailableError(
            "cannot resolve physical NPU ID for local_comm_res_path directory: "
            "aclrtGetDevice / aclrtGetPhyDevIdByUserDevId unavailable in "
            f"{', '.join(_ACL_LIB_CANDIDATES)}; {_COMM_RES_REMEDIATION}"
        )
    if hasattr(get_device, "argtypes"):
        get_device.argtypes = [ctypes.POINTER(ctypes.c_int32)]
        get_device.restype = ctypes.c_int32
    if hasattr(get_phy_id, "argtypes"):
        get_phy_id.argtypes = [ctypes.c_int32, ctypes.POINTER(ctypes.c_int32)]
        get_phy_id.restype = ctypes.c_int32

    user_dev = ctypes.c_int32(-1)
    status = int(get_device(ctypes.byref(user_dev)))
    if status != 0 or user_dev.value < 0:
        raise SourceUnavailableError(
            f"aclrtGetDevice failed while resolving local_comm_res_path "
            f"(status {status}, device {user_dev.value}); {_COMM_RES_REMEDIATION}"
        )
    phy_dev = ctypes.c_int32(-1)
    status = int(get_phy_id(int(user_dev.value), ctypes.byref(phy_dev)))
    if status != 0 or phy_dev.value < 0:
        raise SourceUnavailableError(
            f"aclrtGetPhyDevIdByUserDevId({user_dev.value}) failed while resolving "
            f"local_comm_res_path (status {status}, physical {phy_dev.value}); "
            f"{_COMM_RES_REMEDIATION}"
        )
    return int(phy_dev.value)


def _normalized_config_uses_roce_host(normalized: Mapping[str, object]) -> bool:
    protocol_desc = normalized.get(_FLAT_PROTOCOL_DESC_KEY)
    if isinstance(protocol_desc, str):
        return protocol_desc == "roce:host"
    if isinstance(protocol_desc, list):
        return any(
            isinstance(item, str) and item == "roce:host" for item in protocol_desc
        )
    return False


def _has_explicit_nic_topo_path(normalized: Mapping[str, object]) -> bool:
    flat = normalized.get(_FLAT_NIC_TOPO_PATH_KEY)
    if isinstance(flat, str) and flat.strip():
        return True
    nested = normalized.get("comm_resource_config")
    if isinstance(nested, Mapping):
        nested_val = nested.get("nic_topo_path")
        if isinstance(nested_val, str) and nested_val.strip():
            return True
    return False


def _is_non_symlink_dir(path: str) -> bool:
    """Return True iff path exists as an accessible real non-symlink directory."""
    if not isinstance(path, str) or not path:
        return False
    clean = path.rstrip("/") or "/"
    try:
        st = os.lstat(clean)
    except OSError:
        return False
    if stat.S_ISLNK(st.st_mode) or not stat.S_ISDIR(st.st_mode):
        return False
    if clean.startswith("/host/"):
        cur = "/host"
        for part in clean[len("/host/") :].split("/"):
            if not part:
                continue
            cur = f"{cur}/{part}"
            try:
                part_st = os.lstat(cur)
            except OSError:
                return False
            if stat.S_ISLNK(part_st.st_mode) or not stat.S_ISDIR(part_st.st_mode):
                return False
    flags = os.O_RDONLY | getattr(os, "O_DIRECTORY", 0) | getattr(os, "O_NOFOLLOW", 0)
    try:
        fd = os.open(clean, flags)
    except OSError:
        return False
    os.close(fd)
    return True


def _probe_hixlep_dir(hixlep_dirs: Sequence[str] | None = None) -> str | None:
    """Return the first real non-symlink hixlep directory from the search order."""
    candidates = _DEFAULT_HIXLEP_DIRS if hixlep_dirs is None else hixlep_dirs
    for candidate in candidates:
        if _is_non_symlink_dir(candidate):
            return candidate.rstrip("/") or "/"
    return None


def _is_non_symlink_regular_file(
    dir_path: str, filename: str, *, strict_dir_nofollow: bool
) -> bool:
    """Return True iff <dir_path>/<filename> is a regular non-symlink file."""
    clean_dir = dir_path.rstrip("/") or "/"
    file_flags = (
        os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0)
    )
    dir_flags = os.O_RDONLY | getattr(os, "O_DIRECTORY", 0)
    if strict_dir_nofollow:
        dir_flags |= getattr(os, "O_NOFOLLOW", 0)
    if os.open in os.supports_dir_fd:
        try:
            dir_fd = os.open(clean_dir, dir_flags)
        except OSError:
            return False
        try:
            try:
                file_fd = os.open(filename, file_flags, dir_fd=dir_fd)
            except OSError:
                return False
            try:
                st = os.fstat(file_fd)
            finally:
                os.close(file_fd)
            return stat.S_ISREG(st.st_mode)
        finally:
            os.close(dir_fd)
    endpoint_file = os.path.join(clean_dir, filename)
    try:
        dir_st = os.lstat(clean_dir) if strict_dir_nofollow else os.stat(clean_dir)
        file_st = os.lstat(endpoint_file)
    except OSError:
        return False
    return (
        not (strict_dir_nofollow and stat.S_ISLNK(dir_st.st_mode))
        and stat.S_ISDIR(dir_st.st_mode)
        and not stat.S_ISLNK(file_st.st_mode)
        and stat.S_ISREG(file_st.st_mode)
    )


def _select_comm_res_dir(
    normalized: Mapping[str, object],
    *,
    has_local_comm_res: bool,
    hixlep_dirs: Sequence[str] | None = None,
) -> tuple[str | None, bool]:
    """Select the directory requiring NPU endpoint file resolution, if any."""
    if has_local_comm_res:
        return None, False
    local_path = normalized.get("local_comm_res_path")
    if isinstance(local_path, str) and local_path:
        if os.path.isdir(local_path):
            return local_path, False
        return None, False
    if local_path is not None and not isinstance(local_path, str):
        return None, False
    if _has_explicit_nic_topo_path(normalized):
        return None, False
    if not _normalized_config_uses_roce_host(normalized):
        return None, False
    probed = _probe_hixlep_dir(hixlep_dirs)
    if probed is not None:
        return probed, True
    return None, False


def _resolve_global_resource_config(
    global_cfg: str,
    *,
    has_local_comm_res: bool,
    phy_id_resolver: Callable[[], int] | None = None,
    hixlep_dirs: Sequence[str] | None = None,
) -> str:
    try:
        parsed = json.loads(global_cfg)
    except (TypeError, ValueError):
        return global_cfg
    if not isinstance(parsed, dict):
        return global_cfg

    normalized = _normalize_global_resource_dict(parsed)
    target_dir, strict_dir_nofollow = _select_comm_res_dir(
        normalized,
        has_local_comm_res=has_local_comm_res,
        hixlep_dirs=hixlep_dirs,
    )
    if target_dir is not None:
        resolver = phy_id_resolver or _resolve_acl_physical_device_id
        try:
            phy_id = resolver()
        except SourceUnavailableError:
            raise
        except Exception as exc:
            raise SourceUnavailableError(
                f"failed to resolve physical NPU ID for {target_dir!r} "
                f"({type(exc).__name__}); {_COMM_RES_REMEDIATION}"
            ) from None
        if isinstance(phy_id, bool) or not isinstance(phy_id, int) or phy_id < 0:
            raise SourceUnavailableError(
                f"invalid physical NPU ID {phy_id!r} resolved for {target_dir!r}; "
                f"{_COMM_RES_REMEDIATION}"
            )
        leaf_name = f"ub_endpoint_npu_{phy_id}.json"
        endpoint_file = os.path.join(target_dir, leaf_name)
        if not _is_non_symlink_regular_file(
            target_dir, leaf_name, strict_dir_nofollow=strict_dir_nofollow
        ):
            raise SourceUnavailableError(
                f"Ascend communication resource file {endpoint_file!r} does not exist, "
                f"is a symlink, or is not a regular file; {_COMM_RES_REMEDIATION}"
            )
        normalized["local_comm_res_path"] = endpoint_file

    return json.dumps(normalized, separators=(",", ":"))


def build_hixl_init_options(
    env: Mapping[str, str] | None = None,
    *,
    phy_id_resolver: Callable[[], int] | None = None,
    hixlep_dirs: Sequence[str] | None = None,
) -> dict[str, str]:
    """Build Hixl.initialize() options from Ascend communication env vars.

    Always preserves BufferPool=0:0, normalizes nested comm_resource_config
    protocol_desc to HIXL's literal dotted key, forwards LocalCommRes and
    GlobalResourceConfig when set, resolves an explicit directory
    local_comm_res_path or probed /host/etc/hixlep / /etc/hixlep directory
    under roce:host to <dir>/ub_endpoint_npu_<phy_id>.json, and omits
    local_comm_res_path when absent so CANN 9.3 auto-generation runs.
    """
    cfg = get_envs(env)
    options: dict[str, str] = {"BufferPool": "0:0"}
    local_comm_res = cfg.ASCEND_LOCAL_COMM_RES
    if local_comm_res:
        options["LocalCommRes"] = local_comm_res
    global_cfg = cfg.ASCEND_GLOBAL_RESOURCE_CONFIG
    if global_cfg:
        options["GlobalResourceConfig"] = _resolve_global_resource_config(
            global_cfg,
            has_local_comm_res=bool(local_comm_res),
            phy_id_resolver=phy_id_resolver,
            hixlep_dirs=hixlep_dirs,
        )
    return options


def _global_config_uses_roce_host(global_cfg: str) -> bool:
    if not global_cfg:
        return False
    try:
        parsed = json.loads(global_cfg)
    except (TypeError, ValueError):
        return False
    if not isinstance(parsed, dict):
        return False
    return _normalized_config_uses_roce_host(_normalize_global_resource_dict(parsed))


def uses_roce_host_protocol(env: Mapping[str, str] | None = None) -> bool:
    """Return True iff canonicalized ASCEND_GLOBAL_RESOURCE_CONFIG selects roce:host."""
    return _global_config_uses_roce_host(get_envs(env).ASCEND_GLOBAL_RESOURCE_CONFIG)


def options_use_roce_host(options: Mapping[str, str] | None) -> bool:
    """Return True iff resolved HIXL initialize options select roce:host."""
    if not isinstance(options, Mapping):
        return False
    raw = options.get("GlobalResourceConfig", "")
    return _global_config_uses_roce_host(raw if isinstance(raw, str) else "")


def hixl_init_options_need_acl_context(
    env: Mapping[str, str] | None = None,
    *,
    hixlep_dirs: Sequence[str] | None = None,
) -> bool:
    """Return True iff build_hixl_init_options() queries the active ACL thread."""
    cfg = get_envs(env)
    if cfg.ASCEND_LOCAL_COMM_RES:
        return False
    global_cfg = cfg.ASCEND_GLOBAL_RESOURCE_CONFIG
    if not global_cfg:
        return False
    try:
        parsed = json.loads(global_cfg)
    except (TypeError, ValueError):
        return False
    if not isinstance(parsed, dict):
        return False
    normalized = _normalize_global_resource_dict(parsed)
    target_dir, _ = _select_comm_res_dir(
        normalized,
        has_local_comm_res=False,
        hixlep_dirs=hixlep_dirs,
    )
    return target_dir is not None


def load_runtime(api=None) -> HixlAPI:
    """Return the lazy runtime without a version-number gate.

    Vendor methods validate the required API surface before native use.
    Source-review versions describe provenance, not runtime admission.
    """
    if api is not None:
        return api
    if not _importable("hixl"):
        raise RuntimeUnavailableError("the hixl runtime is unavailable")
    return RealHixlAPI()


def _importable(name: str) -> bool:
    try:
        return importlib.util.find_spec(name) is not None
    except (ImportError, ValueError):
        return False


def _hixl_version() -> str:
    """Return diagnostic distribution metadata, or empty when unavailable."""

    try:
        return str(metadata.version("hixl"))
    except Exception:
        # Version metadata is optional and never controls native admission.
        return ""


def _address_of(buffer) -> int:
    """Return the buffer's data address, never a temporary copy's.

    A device tensor answers through its own data_ptr (torch and torch_npu
    tensors both expose it). A writable host buffer answers through a
    ctypes view of its own storage: building a temporary bytes copy and
    taking its address would register memory the transfer never touches.
    A read-only buffer cannot back a registered window and is refused.
    """
    data_ptr = getattr(buffer, "data_ptr", None)
    if callable(data_ptr):
        return int(data_ptr())
    if isinstance(buffer, (bytearray, memoryview)) and not (
        isinstance(buffer, memoryview) and buffer.readonly
    ):
        from ctypes import addressof, c_char

        return addressof(c_char.from_buffer(buffer))
    # bytes lands here and is refused: a read-only source snapshot has no
    # writable storage to register, and a temporary copy's address would
    # be freed the moment this call returns — a dangling registration.
    raise TypeError("registered buffer must be writable or expose data_ptr()")


_KNOWN_DEVICE_TYPES = ("cpu", "cuda", "npu", "mlu", "rocm", "privateuseone")


def _buffer_extent(buffer) -> tuple:
    """Return (byte extent, "HOST" | "DEVICE") for a registrable buffer.

    A tensor answers through its device contract: device.type names the
    memory class — "cpu" is host, a known accelerator type is device, and
    an unknown device type is refused rather than guessed. The extent is
    the tensor's true byte size (nbytes when the framework exposes it,
    numel()*element_size() otherwise) — len() is an element count for
    anything but byte views. Storage must report C-contiguity and the
    window must be non-empty: an address-based registration of a strided
    view would pin bytes the transfer never touches. A writable host
    buffer is host memory sized by its true byte count — a memoryview's
    nbytes, not its item count.
    """
    if isinstance(buffer, AlignedHostBuffer):
        return buffer.size_bytes, "HOST"
    data_ptr = getattr(buffer, "data_ptr", None)
    if callable(data_ptr):
        device_type = str(getattr(getattr(buffer, "device", None), "type", ""))
        if device_type not in _KNOWN_DEVICE_TYPES:
            raise TypeError(
                f"unsupported tensor device {device_type!r}: the memory "
                "class must be a known device type, never a guess"
            )
        extent = getattr(buffer, "nbytes", None)
        if not isinstance(extent, int) or callable(extent):
            numel = getattr(buffer, "numel", None)
            element_size = getattr(buffer, "element_size", None)
            if not (callable(numel) and callable(element_size)):
                raise TypeError(
                    "a tensor window must expose nbytes or numel() and "
                    "element_size() so the registration pins the true "
                    "byte extent"
                )
            extent = int(numel()) * int(element_size())
        if extent <= 0:
            raise ValueError("an empty tensor cannot back a transfer window")
        is_contiguous = getattr(buffer, "is_contiguous", None)
        if not callable(is_contiguous):
            raise TypeError(
                "a tensor window must report its contiguity: a strided "
                "view's address would not pin its logical bytes"
            )
        if not is_contiguous():
            raise TypeError(
                "a registered tensor window must be C-contiguous: a "
                "strided view's address would not pin its logical bytes"
            )
        return extent, ("HOST" if device_type == "cpu" else "DEVICE")
    if isinstance(buffer, memoryview):
        if buffer.readonly:
            raise TypeError("a host memoryview window must be writable")
        if buffer.format not in ("B", "b"):
            raise TypeError(
                "a host memoryview window must be a byte view; another "
                "format's len() is an item count, not a byte extent"
            )
        return buffer.nbytes, "HOST"
    if isinstance(buffer, bytearray):
        return len(buffer), "HOST"
    raise TypeError("registered buffer must be writable or expose data_ptr()")


def _registered_extent(buffer, extent: int, addr: int) -> int:
    """Return verified registration byte length for owned padded blocks, else extent."""
    if isinstance(buffer, AlignedHostBuffer):
        return buffer.registration_bytes
    from gpustack_model_transfer.source.memory import AclBlock

    if isinstance(buffer, AclBlock):
        alloc_addr = buffer.allocation_address
        aligned_offset = buffer.aligned_offset
        reg_bytes = buffer.registration_bytes
        alloc_bytes = buffer.allocation_bytes
        if (
            isinstance(alloc_addr, bool)
            or not isinstance(alloc_addr, int)
            or alloc_addr <= 0
            or isinstance(addr, bool)
            or not isinstance(addr, int)
            or addr < alloc_addr
            or isinstance(aligned_offset, bool)
            or not isinstance(aligned_offset, int)
            or isinstance(reg_bytes, bool)
            or not isinstance(reg_bytes, int)
            or isinstance(alloc_bytes, bool)
            or not isinstance(alloc_bytes, int)
        ):
            raise ValueError(
                "AclBlock registration bounds are inconsistent with its allocation"
            )
        actual_offset = addr - alloc_addr
        if (
            actual_offset != aligned_offset
            or actual_offset < 0
            or reg_bytes < extent
            or actual_offset + reg_bytes > alloc_bytes
        ):
            raise ValueError(
                "AclBlock registration bounds are inconsistent with its allocation"
            )
        if (
            buffer.mapping is not None
            and len(buffer.mapping) < actual_offset + reg_bytes
        ):
            raise ValueError(
                "AclBlock mapping length is shorter than its registered range"
            )
        return reg_bytes
    return extent


class _RealAgent:
    """The native client plus the wrapper's own metadata.

    The pinned binding's Hixl object is a plain pybind class without
    dynamic attributes, so the agent's name and settings live on this
    Python wrapper next to the native client, never on the vendor object.
    """

    def __init__(self, client, name: str, settings: dict):
        self.client = client
        self.name = name
        self.settings = settings


class _RealRegistration:
    """The per-window vendor handles, the strong buffer references that
    keep the pinned addresses real, and the name-to-window mapping."""

    def __init__(self, handles: dict, windows: dict, buffers: dict):
        self.handles = handles
        self.windows = windows
        self.buffers = buffers


class RealHixlAPI:
    """The HixlAPI surface over the reviewed hixl package, address-based.

    Every vendor import happens inside a method, so probing or importing
    this module on a host without the stack costs nothing and refuses
    cleanly. The pinned binding (hixl 0.0.1, commit cf861718) exposes one
    client constructed as Hixl() and driven through
    initialize(local_engine, options), register_mem(MemDesc, MemType) ->
    (status, handle) per buffer, status-returning connect/disconnect,
    transfer_async(remote_engine, op, [TransferOpDesc]) -> (status,
    request), and get_transfer_status(request) -> (status, state): this
    wrapper maps the HixlAPI protocol onto exactly that surface and
    refuses, with the pin named, when the installed binding does not
    carry it. Descriptors the reader submits are remote ADDRESSES the
    peer published — never file names or window labels, which the vendor
    library does not understand.
    """

    # The pinned binding's own names, checked before first use: a
    # binding that moved or dropped one is not the reviewed baseline.
    _PINNED_METHODS = (
        "initialize",
        "finalize",
        "register_mem",
        "deregister_mem",
        "connect",
        "disconnect",
        "transfer_async",
        "get_transfer_status",
    )
    _PINNED_NAMES = ("MemDesc", "MemType", "TransferOp", "TransferStatus", "SUCCESS")

    def __init__(self):
        self._hixl = None

    @property
    def version(self) -> str:
        return _hixl_version()

    def _require(self):
        if self._hixl is None:
            import hixl

            self._check_surface(hixl)
            self._hixl = hixl
        return self._hixl

    def _check_surface(self, hixl) -> None:
        client = getattr(hixl, "Hixl", None)
        missing = [name for name in self._PINNED_METHODS if not hasattr(client, name)]
        missing += [name for name in self._PINNED_NAMES if not hasattr(hixl, name)]
        if client is None:
            missing = ["Hixl"]
        if missing:
            raise VersionMismatchError(
                "the installed hixl binding lacks the required API surface "
                f"({', '.join(missing)}); source-review baseline: {PINNED_VERSION} "
                f"commit {PINNED_COMMIT[:12]}"
            )
        try:
            desc = hixl.MemDesc(0, 0)
            initial = desc.local_only
            if not isinstance(initial, bool):
                raise TypeError("MemDesc.local_only must be bool")
            desc.local_only = not initial
            toggled = desc.local_only
            desc.local_only = initial
            restored = desc.local_only
        except Exception:
            raise VersionMismatchError(
                "the installed hixl binding lacks a readable/writable boolean "
                f"MemDesc.local_only; source-review baseline: {PINNED_VERSION} "
                f"commit {PINNED_COMMIT[:12]}"
            ) from None
        if toggled is not (not initial) or restored is not initial:
            raise VersionMismatchError(
                "the installed hixl binding lacks a readable/writable boolean "
                f"MemDesc.local_only; source-review baseline: {PINNED_VERSION} "
                f"commit {PINNED_COMMIT[:12]}"
            )

    def create_agent(self, name: str, settings: dict) -> object:
        hixl = self._require()
        settings = dict(settings or {})
        # The pinned binding requires an explicit local engine identity at
        # initialize; a caller that cannot name its own engine has not
        # been wired for this deployment, and failing closed here is the
        # honest answer.
        local_engine = settings.get("local_engine")
        if not isinstance(local_engine, str) or not local_engine:
            raise ValueError(
                "agent settings must carry a non-empty 'local_engine': "
                "the pinned binding requires initialize(local_engine, options)"
            )
        options = settings.get("initialize_options") or {}
        if not isinstance(options, dict) or not all(
            isinstance(key, str) and isinstance(value, str)
            for key, value in options.items()
        ):
            raise ValueError(
                "agent settings 'initialize_options' must be a str->str map"
            )
        client = hixl.Hixl()
        status = client.initialize(local_engine, options)
        if status != hixl.SUCCESS:
            raise RuntimeError(
                f"hixl initialize refused agent {name!r} (status {status})"
            )
        return _RealAgent(client=client, name=name, settings=settings)

    def register_memory(self, agent, buffers: dict) -> object:
        hixl = self._require()
        # Address-based descriptors, one register_mem call per named
        # window; the pinned call returns that buffer's own handle. The
        # buffer contract decides host versus device memory and the true
        # byte extent; the name mapping travels in the wrapper because
        # the vendor handles alone are not addressable by window name.
        handles = {}
        windows = {}
        try:
            for name, buffer in buffers.items():
                addr = _address_of(buffer)
                extent, memory_class = _buffer_extent(buffer)
                registered_extent = _registered_extent(buffer, extent, addr)
                mem_type = (
                    hixl.MemType.MEM_DEVICE
                    if memory_class == "DEVICE"
                    else hixl.MemType.MEM_HOST
                )
                windows[name] = {
                    "addr": addr,
                    "len": extent,
                    "type": memory_class,
                }
                status, handle = agent.client.register_mem(
                    hixl.MemDesc(addr, registered_extent), mem_type
                )
                if status != hixl.SUCCESS:
                    raise RuntimeError(
                        f"hixl register_mem refused buffer {name!r} (status {status})"
                    )
                handles[name] = handle
        except BaseException:
            # A later failure must not leak the earlier handles: roll the
            # completed registrations back. A refused rollback cannot be
            # undone, so the exact handles and strong buffer references
            # move into the quarantine owner and the typed error carries
            # it to the source service — naming a leak retains nothing.
            for name, handle in reversed(list(handles.items())):
                try:
                    rollback = agent.client.deregister_mem(handle)
                except BaseException:
                    retainment = retain_registration(
                        handles, buffers, "hixl registration rollback raised"
                    )
                    raise RegistrationRetainedError(
                        retainment, "hixl rollback failed; registrations retained"
                    ) from None
                if rollback != hixl.SUCCESS:
                    retainment = retain_registration(
                        handles,
                        buffers,
                        f"hixl rollback refused buffer {name!r} (status {rollback})",
                    )
                    raise RegistrationRetainedError(
                        retainment,
                        f"hixl rollback of buffer {name!r} refused "
                        f"(status {rollback}); {len(handles)} registration(s) "
                        "and their buffers are retained for a qualified fence",
                    ) from None
                handles.pop(name)
            raise
        return _RealRegistration(
            handles=handles, windows=windows, buffers=dict(buffers)
        )

    def connect(self, agent, peer: dict) -> object:
        hixl = self._require()
        if "endpoint" not in peer:
            raise ValueError("the peer descriptor carries no endpoint to connect")
        status = agent.client.connect(peer["endpoint"])
        if status != hixl.SUCCESS:
            raise RuntimeError(
                f"hixl connect refused {peer['endpoint']!r} (status {status})"
            )
        # The connection's identity on this binding is the remote engine
        # string itself: every later call addresses the peer by it.
        return peer["endpoint"]

    def disconnect(self, agent, connection) -> None:
        hixl = self._require()
        status = agent.client.disconnect(connection)
        if status != hixl.SUCCESS:
            raise RuntimeError(
                f"hixl disconnect refused {connection!r} (status {status})"
            )

    def deregister(self, agent, registration) -> None:
        """Deregister one window per held handle.

        A handle leaves the registration exactly once, when its
        deregistration succeeds; a refused handle stays on the
        registration and its buffers move into the quarantine owner, so a
        retry can never double-free and a refusal can never silently drop
        the vendor registration or finalize its buffers.
        """
        hixl = self._require()
        for name in list(registration.handles.keys()):
            handle = registration.handles[name]
            status = agent.client.deregister_mem(handle)
            if status == hixl.SUCCESS:
                registration.handles.pop(name)
                registration.windows.pop(name, None)
                continue
            retainment = retain_registration(
                registration.handles,
                {key: registration.buffers[key] for key in registration.handles},
                f"hixl deregister_mem refused window {name!r} (status {status})",
            )
            raise RegistrationRetainedError(
                retainment,
                f"hixl deregister_mem refused window {name!r} "
                f"(status {status}); all remaining handles and buffers are "
                "retained for a qualified fence",
            )

    def submit_write(
        self, agent, registration, connection, window_name, source, length
    ) -> str:
        return self._submit(
            "write", agent, registration, connection, window_name, source, length
        )

    def submit_read(
        self, agent, registration, connection, window_name, source, length
    ) -> str:
        return self._submit(
            "read", agent, registration, connection, window_name, source, length
        )

    def _submit(
        self, direction, agent, registration, connection, window_name, source, length
    ) -> str:
        """Submit one address-based transfer over the pinned surface.

        The pinned binding executes every op on the submitting process's
        own engine: TransferOp.WRITE pushes this process's memory to the
        peer address and TransferOp.READ pulls the peer address into this
        process's memory. A consuming process whose registration windows
        are its own may therefore only pull: submit_read maps onto
        TransferOp.READ with TransferOpDesc(local window, remote address,
        length), and submit_write is refused — a WRITE submitted here
        would push this process's window bytes over the peer's registered
        region. The measured source-initiated WRITE belongs to the
        source's own process and registration, which is the T22 service
        wiring, not this call.
        """
        hixl = self._require()
        remote = self._remote_descriptor(source, length)
        local = registration.windows[window_name]
        if length > local["len"]:
            raise ValueError(
                f"the transfer of {length} bytes exceeds window "
                f"{window_name!r} ({local['len']} bytes)"
            )
        if direction == "write":
            raise TransferRefusedError(
                "the pinned hixl binding executes a WRITE on the submitting "
                "engine: a consuming process must not push its window bytes "
                "onto the peer's registered region; submit reads instead"
            )
        status, operation = agent.client.transfer_async(
            connection,
            hixl.TransferOp.READ,
            [hixl.TransferOpDesc(local["addr"], remote["addr"], length)],
        )
        if status != hixl.SUCCESS:
            raise TransferRefusedError(
                f"hixl transfer_async refused the read (status {status})"
            )
        return str(operation)

    @staticmethod
    def _remote_descriptor(source: dict, length: int) -> dict:
        try:
            addr = int(source["addr"])
        except (KeyError, TypeError, ValueError) as exc:
            raise ValueError(
                "a remote source descriptor carries the peer's published "
                "address: {'addr': int, 'length': int}"
            ) from exc
        return {"addr": addr, "len": int(length), "type": "HOST"}

    def poll(self, agent, operation_id: str) -> TransferOutcome:
        """Observe one submitted transfer without deciding it.

        get_transfer_status is the pinned completion observation, compared
        by exact enum identity: only COMPLETED and FAILED are released
        requests per the pinned interface documentation. TIMEOUT is NOT
        released — the documentation requires disconnect and cleanup
        before reuse — so an unresolved answer stays non-terminal and the
        caller keeps the operation and its buffers retained until a
        qualified fence applies. A refused observation raises so the
        caller retains UNKNOWN instead of inventing a terminal state.
        """
        hixl = self._require()
        try:
            request = int(operation_id)
        except (TypeError, ValueError) as exc:
            raise ValueError(
                f"operation id {operation_id!r} is not a pinned request handle"
            ) from exc
        status, transfer_status = agent.client.get_transfer_status(request)
        if status != hixl.SUCCESS:
            raise RuntimeError(
                f"hixl get_transfer_status refused handle {operation_id} "
                f"(status {status})"
            )
        if transfer_status == hixl.TransferStatus.COMPLETED:
            return TransferOutcome(state="succeeded", detail="COMPLETED")
        if transfer_status == hixl.TransferStatus.FAILED:
            return TransferOutcome(state="failed", detail="FAILED")
        if transfer_status == hixl.TransferStatus.TIMEOUT:
            return TransferOutcome(
                state="pending",
                detail=(
                    "TIMEOUT: the request is not released; retained until "
                    "disconnect and cleanup"
                ),
            )
        return TransferOutcome(
            state="pending", detail=f"unresolved transfer state {transfer_status!r}"
        )

    def device_memory_bytes(self, agent) -> int:
        # Measured on the host through torch_npu's device-wide stats,
        # outside any framework allocator; injected by the host suite.
        raise NotImplementedError("device memory is measured by the host suite")

    def describe_connection(self, connection) -> list:
        # The records connection setup emits are host-specific; the host
        # suite injects their reader. The seam keeps one audit shape.
        raise NotImplementedError("connection records are read by the host suite")


__all__ = [
    "PINNED_COMMIT",
    "PINNED_VERSION",
    "HixlAPI",
    "RealHixlAPI",
    "RuntimeReadiness",
    "TransferOutcome",
    "build_hixl_init_options",
    "load_runtime",
    "probe_runtime",
    "uses_roce_host_protocol",
]
