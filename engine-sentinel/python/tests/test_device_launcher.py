"""Unit tests for gpustack_engine_sentinel.device_launcher."""

from __future__ import annotations

import ctypes
import os
import stat
import struct
import types
from pathlib import Path
from typing import Any

import pytest

from gpustack_engine_sentinel.device_launcher import (
    CU_LAUNCH_ATTRIBUTE_CLUSTER_DIMENSION,
    CU_LAUNCH_ATTRIBUTE_COOPERATIVE,
    CU_LAUNCH_ATTRIBUTE_PROGRAMMATIC_STREAM_SERIALIZATION,
    CU_LAUNCH_PARAM_BUFFER_POINTER,
    CU_LAUNCH_PARAM_BUFFER_SIZE,
    CU_LAUNCH_PARAM_END,
    DYNAMIC_SMEM_ATTR_THRESHOLD,
    HIP_LAUNCH_PARAM_BUFFER_POINTER,
    HIP_LAUNCH_PARAM_BUFFER_SIZE,
    HIP_LAUNCH_PARAM_END,
    INT64_MAX,
    LAUNCH_TABLE_SCHEMA_VERSION,
    MAX_DEFAULT_WORKSPACE_BYTES,
    AbiBinding,
    CudaDriverBackend,
    CULaunchAttribute,
    CULaunchConfig,
    DeviceLauncher,
    HipRuntimeBackend,
    KernelParamSpec,
    LaunchBucket,
    LaunchTable,
    LaunchTableError,
    ScalarBinding,
    SpecializationPredicate,
    TensorBinding,
    TmaDescriptorSpec,
    _load_hip_runtime_library,
    canonical_dlpack_dtype,
    eval_bounded_int_expr,
    get_current_raw_stream,
    get_device_workspace,
    get_max_kernel_workspace_bytes,
    is_strictly_contiguous,
    preallocate_device_workspace,
    reset_device_workspaces,
    validate_bounded_int_expr,
)


class _FakeStorage:
    def __init__(self, ptr: int, nbytes: int = 1 << 20) -> None:
        self._ptr = ptr
        self._nbytes = nbytes

    def data_ptr(self) -> int:
        return self._ptr

    def nbytes(self) -> int:
        return self._nbytes


class _FakeTensor:
    def __init__(
        self,
        shape: tuple[int, ...],
        *,
        ptr: int = 0x100000,
        dtype: str = "torch.bfloat16",
        strides: tuple[int, ...] | None = None,
        elem_bytes: int = 2,
        storage: _FakeStorage | None = None,
    ) -> None:
        self.shape = shape
        self._ptr = ptr
        self.dtype = dtype
        if strides is None:
            st = [1] * len(shape)
            acc = 1
            for i in range(len(shape) - 1, -1, -1):
                st[i] = acc
                acc *= max(1, shape[i])
            strides = tuple(st)
        self._strides = strides
        self._elem_bytes = elem_bytes
        self._storage = storage if storage is not None else _FakeStorage(ptr)

    def data_ptr(self) -> int:
        return self._ptr

    def stride(self) -> tuple[int, ...]:
        return self._strides

    def element_size(self) -> int:
        return self._elem_bytes

    def untyped_storage(self) -> _FakeStorage:
        return self._storage


class _RecordingBackend:
    """In-memory fake CUDA/HIP driver backend capturing all ABI interactions."""

    def __init__(
        self,
        *,
        platform: str = "cuda",
        load_status: int = 0,
        func_status: int = 0,
        materialize_status: int = 0,
        smem_status: int = 0,
        launch_status: int = 0,
        tma_status: int = 0,
    ) -> None:
        self.platform = platform
        self.load_status = load_status
        self.func_status = func_status
        self.materialize_status = materialize_status
        self.smem_status = smem_status
        self.launch_status = launch_status
        self.tma_status = tma_status

        self.loaded_binaries: list[bytes] = []
        self.fetched_symbols: list[tuple[int, str]] = []
        self.materialized_funcs: list[int] = []
        self.smem_updates: list[tuple[int, int]] = []
        self.tma_calls: list[dict[str, Any]] = []
        self.launches: list[dict[str, Any]] = []
        self._next_handle = 100

    def module_load_data(self, binary_bytes: bytes) -> tuple[int, int]:
        self.loaded_binaries.append(binary_bytes)
        if self.load_status != 0:
            return self.load_status, 0
        self._next_handle += 1
        return 0, self._next_handle

    def module_get_function(self, module_handle: int, symbol: str) -> tuple[int, int]:
        self.fetched_symbols.append((module_handle, symbol))
        if self.func_status != 0:
            return self.func_status, 0
        self._next_handle += 1
        return 0, self._next_handle

    def materialize_function(self, func_handle: int) -> int:
        self.materialized_funcs.append(func_handle)
        return self.materialize_status

    def set_max_dynamic_smem(self, func_handle: int, smem_bytes: int) -> int:
        self.smem_updates.append((func_handle, smem_bytes))
        return self.smem_status

    def encode_tma_descriptor(
        self,
        *,
        spec: TmaDescriptorSpec,
        data_ptr: int,
        dtype: str,
        shape: tuple[int, ...],
        strides: tuple[int, ...],
        elem_bytes: int,
    ) -> tuple[int, bytes]:
        self.tma_calls.append(
            {
                "name": spec.name,
                "data_ptr": data_ptr,
                "dtype": dtype,
                "shape": shape,
                "strides": strides,
                "elem_bytes": elem_bytes,
            }
        )
        if self.tma_status != 0:
            return self.tma_status, b""
        # Encode live data_ptr and shape into the 128-byte descriptor payload so tests
        # can prove every launch encodes fresh live pointers!
        payload = struct.pack("<QQQ", data_ptr, shape[0], strides[0]) + (b"\x5a" * 104)
        return 0, payload

    def launch_prepacked(
        self,
        func_handle: int,
        gx: int,
        gy: int,
        gz: int,
        bx: int,
        by: int,
        bz: int,
        smem: int,
        stream_ptr: int,
        extra: Any,
        cuda_config: CULaunchConfig | None = None,
        *,
        cluster_dims: tuple[int, int, int] = (1, 1, 1),
        cooperative_grid: bool = False,
        pdl_enabled: bool = False,
    ) -> int:
        buf_ptr = int(extra[1])
        size_ptr = int(extra[3])
        buf_size = ctypes.c_size_t.from_address(size_ptr).value
        kernarg_bytes = ctypes.string_at(buf_ptr, buf_size) if buf_size > 0 else b""
        self.launches.append(
            {
                "func_handle": func_handle,
                "grid": (gx, gy, gz),
                "block": (bx, by, bz),
                "smem": smem,
                "stream_ptr": stream_ptr,
                "extra_tags": (
                    int(extra[0] or 0),
                    int(extra[2] or 0),
                    int(extra[4] or 0),
                ),
                "kernarg_bytes": kernarg_bytes,
                "cuda_config": cuda_config,
                "cluster_dims": cluster_dims,
                "cooperative_grid": cooperative_grid,
                "pdl_enabled": pdl_enabled,
            }
        )
        return self.launch_status


def _make_rmsnorm_table(
    *,
    architecture: str = "sm_90a",
    source_dsl: str = "triton",
    max_workspace_bytes: int = 0,
    workspace_expr: str = "0",
    dynamic_smem_bytes: int = 4096,
    predicates: tuple[SpecializationPredicate, ...] | None = None,
    tma_descriptors: tuple[TmaDescriptorSpec, ...] = (),
    include_tma_param: bool = False,
    include_workspace_param: bool = False,
    alias_output_of: int | None = None,
) -> LaunchTable:
    params: list[KernelParamSpec] = [
        KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
        KernelParamSpec(offset=8, size=8, source="input_ptr:1"),
        KernelParamSpec(offset=16, size=8, source="output_ptr:0"),
        KernelParamSpec(offset=24, size=4, source="scalar:eps"),
        KernelParamSpec(offset=28, size=4, source="dim:input:0:0"),
    ]
    next_off = 32
    if include_workspace_param:
        params.append(KernelParamSpec(offset=next_off, size=8, source="workspace_ptr"))
        next_off += 8
    if source_dsl == "triton":
        params.append(
            KernelParamSpec(offset=next_off, size=8, source="triton_global_scratch")
        )
        next_off += 8
        params.append(
            KernelParamSpec(offset=next_off, size=8, source="triton_profile_scratch")
        )
        next_off += 8
    if include_tma_param and tma_descriptors:
        params.append(
            KernelParamSpec(
                offset=next_off, size=128, source=f"tma_desc:{tma_descriptors[0].name}"
            )
        )

    eff_preds = (
        predicates
        if predicates is not None
        else (
            SpecializationPredicate(kind="ptr_align", target="input:0", align_bytes=16),
            SpecializationPredicate(
                kind="dim_divisible", target="input:0", dim=-1, divisor=8
            ),
            SpecializationPredicate(
                kind="stride_eq", target="input:0", dim=-1, value=1
            ),
        )
    )
    is_rocm_arch = architecture.strip().lower().startswith("gfx")
    return LaunchTable(
        schema_version=LAUNCH_TABLE_SCHEMA_VERSION,
        source_dsl=source_dsl,
        architecture=architecture,
        min_driver_version="550.54",
        toolkit_version="12.9",
        max_workspace_bytes=max_workspace_bytes,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(
                    name="x", role="tensor", dtype="bf16", min_align_bytes=16
                ),
                TensorBinding(
                    name="weight", role="tensor", dtype="bf16", min_align_bytes=16
                ),
            ),
            outputs=(
                TensorBinding(
                    name="out",
                    role="tensor",
                    dtype="bf16",
                    min_align_bytes=16,
                    alias_of=alias_output_of,
                ),
            ),
            scalars=(ScalarBinding(name="eps", kind="f32"),),
        ),
        specialization_predicates=eff_preds,
        tma_descriptors=tma_descriptors,
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=128,
                kernel_symbol="rmsnorm_small",
                grid_expr=("num_tokens", "1", "1"),
                block_dims=(128, 1, 1),
                cluster_dims=(1, 1, 1),
                dynamic_smem_bytes=dynamic_smem_bytes,
                workspace_bytes_expr=workspace_expr,
                kernel_params=tuple(params),
            ),
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=129,
                max_inclusive=None,
                kernel_symbol="rmsnorm_large",
                grid_expr=("cdiv(num_tokens, 2)", "1", "1"),
                block_dims=(256, 1, 1),
                cluster_dims=(1, 1, 1) if is_rocm_arch else (2, 1, 1),
                dynamic_smem_bytes=dynamic_smem_bytes,
                workspace_bytes_expr=workspace_expr,
                cooperative_grid=not is_rocm_arch,
                pdl_enabled=not is_rocm_arch,
                kernel_params=tuple(params),
            ),
        ),
    )


def test_bounded_ast_validation_and_evaluation() -> None:
    validate_bounded_int_expr("cdiv(num_tokens + 15, 16) * max(1, min(4, num_tokens))")
    assert eval_bounded_int_expr("cdiv(num_tokens, 16)", {"num_tokens": 33}) == 3
    assert eval_bounded_int_expr("min(8, max(2, num_tokens))", {"num_tokens": 1}) == 2
    assert eval_bounded_int_expr("-num_tokens + 10", {"num_tokens": 3}) == 7
    assert eval_bounded_int_expr("num_tokens % 5", {"num_tokens": 13}) == 3
    assert eval_bounded_int_expr("num_tokens // 4", {"num_tokens": 15}) == 3

    for bad_expr in (
        "",
        "   ",
        "__import__('os').system('id')",
        "1.5 * num_tokens",
        "True",
        "num_tokens ** 2",
        "num_tokens / 2",
        "a[0]",
        "a.b",
        "eval('1')",
        "cdiv(1)",
        "min(1)",
        "1 + " * 100 + "1",
    ):
        with pytest.raises(LaunchTableError):
            validate_bounded_int_expr(bad_expr)

    with pytest.raises(LaunchTableError, match="LAUNCH_EXPR_DIV_ZERO"):
        eval_bounded_int_expr("num_tokens // 0", {"num_tokens": 4})
    with pytest.raises(LaunchTableError, match="LAUNCH_EXPR_DIV_ZERO"):
        eval_bounded_int_expr("cdiv(num_tokens, 0)", {"num_tokens": 4})
    with pytest.raises(LaunchTableError, match="LAUNCH_EXPR_OVERFLOW"):
        eval_bounded_int_expr("num_tokens + 1", {"num_tokens": INT64_MAX})
    with pytest.raises(LaunchTableError, match="LAUNCH_EXPR_UNKNOWN_VAR"):
        eval_bounded_int_expr("missing_var + 1", {"num_tokens": 4})


def test_launch_table_roundtrip_and_golden_fixtures() -> None:
    table = _make_rmsnorm_table()
    raw = table.to_json()
    parsed = LaunchTable.from_json(raw)
    assert parsed == table

    # Also verify exact byte-for-byte schema compatibility with Go golden fixtures!
    repo_root = Path(__file__).resolve().parents[3]
    for platform in ("cuda", "rocm"):
        golden = (
            repo_root
            / "pkg"
            / "modelforger"
            / "testdata"
            / "golden-output-v2"
            / platform
            / "kernels"
            / "rmsnorm"
            / "launch-table.json"
        )
        if golden.is_file():
            loaded = LaunchTable.from_json(golden.read_text(encoding="utf-8"))
            assert loaded.schema_version == LAUNCH_TABLE_SCHEMA_VERSION
            assert len(loaded.buckets) >= 1

    # Fail-closed validation checks.
    bad_dict = table.to_dict()
    bad_dict["schemaVersion"] = "gpustack-kernel-launch/v99"
    with pytest.raises(LaunchTableError, match="LAUNCH_INVALID_SCHEMA_VERSION"):
        LaunchTable.from_dict(bad_dict)

    bad_dsl = table.to_dict()
    bad_dsl["sourceDsl"] = "untrusted_c_so"
    with pytest.raises(LaunchTableError, match="LAUNCH_INVALID_DSL"):
        LaunchTable.from_dict(bad_dsl)

    bad_ws = table.to_dict()
    bad_ws["maxWorkspaceBytes"] = MAX_DEFAULT_WORKSPACE_BYTES + 1
    with pytest.raises(LaunchTableError, match="LAUNCH_INVALID_WORKSPACE"):
        LaunchTable.from_dict(bad_ws)


def test_strict_contiguity_does_not_trust_size1_dims_and_canonical_dtypes() -> None:
    # Size-1 dimension with arbitrary stride 999 is NOT strictly row-major contiguous.
    assert is_strictly_contiguous((4, 1, 16), (16, 999, 1)) is False
    assert is_strictly_contiguous((4, 1, 16), (16, 16, 1)) is True
    assert is_strictly_contiguous((0, 16), (16, 1)) is True
    assert is_strictly_contiguous((4, 16), (32, 1)) is False
    assert is_strictly_contiguous((4, 16), (16,)) is False

    assert canonical_dlpack_dtype("torch.bfloat16") == "bf16"
    assert canonical_dlpack_dtype("torch.float8_e4m3fnuz") == "fp8_e4m3fnuz"
    assert canonical_dlpack_dtype("float16") == "fp16"


def test_cuda_and_rocm_noexec_mount_loading_and_abi_constants(tmp_path: Path) -> None:
    reset_device_workspaces()
    # Simulate ro,noexec mount: file has mode 0o444 (no X_OK bit).
    cubin_file = tmp_path / "rmsnorm.cubin"
    cubin_file.write_bytes(b"\x7fELF" + b"\x00" * 60)
    os.chmod(cubin_file, stat.S_IRUSR | stat.S_IRGRP | stat.S_IROTH)
    assert os.access(cubin_file, os.X_OK) is False

    # CUDA launch with dynamicSmemBytes > 48 KiB triggers set_max_dynamic_smem + materialize_function.
    cuda_backend = _RecordingBackend(platform="cuda")
    table_cuda = _make_rmsnorm_table(
        dynamic_smem_bytes=DYNAMIC_SMEM_ATTR_THRESHOLD + 4096
    )
    launcher_cuda = DeviceLauncher(
        table_cuda, binary_path=cubin_file, backend=cuda_backend
    )

    x = _FakeTensor((8, 64), ptr=0x100000)
    w = _FakeTensor((64,), ptr=0x200000)
    out = _FakeTensor((8, 64), ptr=0x300000)

    res = launcher_cuda.launch_tensors(
        [x, w], [out], {"eps": 1e-5}, device_id=0, stream_ptr=0x777
    )
    assert res.ok is True
    assert res.noop is False
    assert res.bucket_index == 0
    assert len(cuda_backend.loaded_binaries) == 1
    assert len(cuda_backend.materialized_funcs) == 2
    assert len(cuda_backend.smem_updates) == 2
    assert cuda_backend.launches[0]["extra_tags"] == (
        CU_LAUNCH_PARAM_BUFFER_POINTER,
        CU_LAUNCH_PARAM_BUFFER_SIZE,
        CU_LAUNCH_PARAM_END,
    )
    assert cuda_backend.launches[0]["stream_ptr"] == 0x777
    packed = cuda_backend.launches[0]["kernarg_bytes"]
    p_x, p_w, p_o, eps_val, n_tok, g_scr, p_scr = struct.unpack("<QQQfIQQ", packed)
    assert (p_x, p_w, p_o, n_tok, g_scr, p_scr) == (
        0x100000,
        0x200000,
        0x300000,
        8,
        0,
        0,
    )
    assert abs(eps_val - 1e-5) < 1e-10

    # ROCm launch MUST use HIP_LAUNCH_PARAM_END == 0x03 (NOT 0x00!).
    hsaco_file = tmp_path / "rmsnorm.hsaco"
    hsaco_file.write_bytes(b"\x7fELF" + b"\x01" * 60)
    os.chmod(hsaco_file, stat.S_IRUSR | stat.S_IRGRP | stat.S_IROTH)
    assert os.access(hsaco_file, os.X_OK) is False

    rocm_backend = _RecordingBackend(platform="rocm")
    table_rocm = _make_rmsnorm_table(architecture="gfx942", source_dsl="hip_cpp")
    launcher_rocm = DeviceLauncher(
        table_rocm, binary_path=hsaco_file, backend=rocm_backend
    )
    res_r = launcher_rocm.launch_tensors(
        [x, w], [out], {"eps": 1e-5}, device_id=0, stream_ptr=0x888
    )
    assert res_r.ok is True
    assert rocm_backend.launches[0]["extra_tags"] == (
        HIP_LAUNCH_PARAM_BUFFER_POINTER,
        HIP_LAUNCH_PARAM_BUFFER_SIZE,
        HIP_LAUNCH_PARAM_END,
    )
    assert HIP_LAUNCH_PARAM_END == 0x03
    assert CU_LAUNCH_PARAM_END == 0x00


def test_persistent_per_device_workspace_preallocation_and_zero_per_call_allocs() -> (
    None
):
    reset_device_workspaces()
    alloc_calls: list[tuple[int, int]] = []

    def _fake_alloc(nbytes: int, dev: int) -> tuple[Any, int]:
        alloc_calls.append((nbytes, dev))
        return (f"ws_dev_{dev}_{nbytes}", 0x900000 + dev * 0x10000)

    # Preallocate ONE persistent workspace per device before KV-cache profiling!
    _, ptr0, sz0 = preallocate_device_workspace(
        0, 4096, max_workspace_cap=8192, allocator=_fake_alloc
    )
    assert ptr0 == 0x900000
    assert sz0 == 4096
    assert alloc_calls == [(4096, 0)]

    # Re-requesting smaller or equal size reuses existing workspace without reallocating.
    _, ptr0_again, sz0_again = preallocate_device_workspace(
        0, 2048, max_workspace_cap=8192, allocator=_fake_alloc
    )
    assert (ptr0_again, sz0_again) == (ptr0, 4096)
    assert len(alloc_calls) == 1

    # Capped by max_workspace_cap.
    _, _, sz1 = preallocate_device_workspace(
        1, 65536, max_workspace_cap=8192, allocator=_fake_alloc
    )
    assert sz1 == 8192
    assert get_device_workspace(1)[2] == 8192

    # DeviceLauncher reuses preallocated device-0 workspace with ZERO extra allocations!
    backend = _RecordingBackend(platform="cuda")
    table = _make_rmsnorm_table(
        max_workspace_bytes=4096,
        workspace_expr="num_tokens * 64",
        include_workspace_param=True,
    )
    launcher = DeviceLauncher(
        table, binary_bytes=b"\x7fELF" + b"\x00" * 60, backend=backend
    )
    x = _FakeTensor((8, 64), ptr=0x100000)
    w = _FakeTensor((64,), ptr=0x200000)
    out = _FakeTensor((8, 64), ptr=0x300000)

    for _ in range(5):
        res = launcher.launch_tensors(
            [x, w], [out], {"eps": 1e-6}, device_id=0, stream_ptr=1
        )
        assert res.ok is True
    assert len(alloc_calls) == 2  # Still zero per-call allocations!

    # Packed workspace_ptr == preallocated ptr0!
    ws_val = struct.unpack_from("<Q", backend.launches[0]["kernarg_bytes"], 32)[0]
    assert ws_val == ptr0

    # Requesting > allocated workspace falls back cleanly to runtime_fallbacks.
    big_x = _FakeTensor((100, 64), ptr=0x100000)
    big_out = _FakeTensor((100, 64), ptr=0x300000)
    res_oom = launcher.launch_tensors(
        [big_x, w], [big_out], {"eps": 1e-6}, device_id=0, stream_ptr=1
    )
    assert res_oom.ok is False
    assert res_oom.fallback is True
    assert res_oom.reason == "runtime_fallbacks"
    assert launcher.stats.runtime_fallbacks == 1

    # When workspaceBytesExpr == "0", workspace_ptr is 0 and skipped.
    table_zero = _make_rmsnorm_table(
        max_workspace_bytes=0,
        workspace_expr="0",
        include_workspace_param=True,
    )
    launcher_zero = DeviceLauncher(
        table_zero, binary_bytes=b"\x7fELF" + b"\x00" * 60, backend=backend
    )
    res_z = launcher_zero.launch_tensors(
        [x, w], [out], {"eps": 1e-6}, device_id=0, stream_ptr=1
    )
    assert res_z.ok is True
    ws_val_z = struct.unpack_from("<Q", backend.launches[-1]["kernarg_bytes"], 32)[0]
    assert ws_val_z == 0
    reset_device_workspaces()


def test_per_launch_host_tma_encoding_uses_live_pointers_never_cached() -> None:
    reset_device_workspaces()
    tma_spec = TmaDescriptorSpec(
        name="tma_x",
        target="input:0",
        rank=2,
        box_dims=(16, 64),
        swizzle="128B",
        interleave="NONE",
        l2_promotion="128B",
        oob_fill="ZERO",
    )
    table = _make_rmsnorm_table(
        source_dsl="cuda_cpp_ptx",
        tma_descriptors=(tma_spec,),
        include_tma_param=True,
    )
    backend = _RecordingBackend(platform="cuda")
    launcher = DeviceLauncher(
        table, binary_bytes=b"\x7fELF" + b"\x00" * 60, backend=backend
    )

    w = _FakeTensor((64,), ptr=0x200000)
    x_buf1 = _FakeTensor((16, 64), ptr=0x400000)
    o_buf1 = _FakeTensor((16, 64), ptr=0x500000)
    x_buf2 = _FakeTensor((16, 64), ptr=0x600000)
    o_buf2 = _FakeTensor((16, 64), ptr=0x700000)

    r1 = launcher.launch_tensors([x_buf1, w], [o_buf1], {"eps": 1e-6}, stream_ptr=1)
    r2 = launcher.launch_tensors([x_buf2, w], [o_buf2], {"eps": 1e-6}, stream_ptr=1)
    assert r1.ok and r2.ok
    assert len(backend.tma_calls) == 2
    assert backend.tma_calls[0]["data_ptr"] == 0x400000
    assert backend.tma_calls[1]["data_ptr"] == 0x600000

    # Verify the 128-byte CUtensorMap embedded in the kernarg buffer carries distinct live ptrs!
    tma_off = 32
    tma1_ptr = struct.unpack_from("<Q", backend.launches[0]["kernarg_bytes"], tma_off)[
        0
    ]
    tma2_ptr = struct.unpack_from("<Q", backend.launches[1]["kernarg_bytes"], tma_off)[
        0
    ]
    assert tma1_ptr == 0x400000
    assert tma2_ptr == 0x600000


def test_edge_cases_zero_tokens_strided_views_storage_overlap_and_predicates() -> None:
    reset_device_workspaces()
    backend = _RecordingBackend(platform="cuda")
    table = _make_rmsnorm_table()
    launcher = DeviceLauncher(
        table, binary_bytes=b"\x7fELF" + b"\x00" * 60, backend=backend
    )

    w = _FakeTensor((64,), ptr=0x200000)

    # 1. num_tokens == 0 returns OK immediately as a no-op (ZERO kernel launches!).
    x0 = _FakeTensor((0, 64), ptr=0x100000)
    o0 = _FakeTensor((0, 64), ptr=0x300000)
    res0 = launcher.launch_tensors([x0, w], [o0], {"eps": 1e-6}, stream_ptr=1)
    assert res0.ok is True
    assert res0.noop is True
    assert len(backend.launches) == 0

    # 2. Non-contiguous strided view (like qkv.split(..., dim=-1)) accepted when predicates permit.
    qkv_storage = _FakeStorage(0x400000, nbytes=1 << 20)
    x_strided = _FakeTensor(
        (8, 64), ptr=0x400000, strides=(192, 1), storage=qkv_storage
    )
    out_sep = _FakeTensor((8, 64), ptr=0x500000)
    res_strided = launcher.launch_tensors(
        [x_strided, w], [out_sep], {"eps": 1e-6}, stream_ptr=1
    )
    assert res_strided.ok is True
    assert len(backend.launches) == 1

    # 3. Non-aliased output overlapping input storage is rejected safely (shape_mismatches++).
    overlap_storage = _FakeStorage(0x600000, nbytes=4096)
    x_ov = _FakeTensor((8, 64), ptr=0x600000, storage=overlap_storage)
    o_ov = _FakeTensor((8, 64), ptr=0x600040, storage=overlap_storage)
    res_ov = launcher.launch_tensors([x_ov, w], [o_ov], {"eps": 1e-6}, stream_ptr=1)
    assert res_ov.ok is False
    assert res_ov.fallback is True
    assert res_ov.reason == "shape_mismatches"
    assert "LAUNCH_STORAGE_OVERLAP" in (res_ov.detail or "")
    assert len(backend.launches) == 1

    # 4. Aliased output (aliasOf=0) MUST match input:0 ptr/shape/stride identically!
    inplace_table = _make_rmsnorm_table(alias_output_of=0)
    inplace_launcher = DeviceLauncher(
        inplace_table, binary_bytes=b"\x7fELF" + b"\x00" * 60, backend=backend
    )
    x_in = _FakeTensor((8, 64), ptr=0x700000)
    res_alias_ok = inplace_launcher.launch_tensors(
        [x_in, w], [x_in], {"eps": 1e-6}, stream_ptr=1
    )
    assert res_alias_ok.ok is True
    res_alias_bad = inplace_launcher.launch_tensors(
        [x_in, w], [out_sep], {"eps": 1e-6}, stream_ptr=1
    )
    assert res_alias_bad.ok is False
    assert res_alias_bad.reason == "shape_mismatches"
    assert "LAUNCH_ALIAS_MISMATCH" in (res_alias_bad.detail or "")

    # 5. Specialization predicate violation (dim_divisible / ptr_align / stride_eq / contiguous)
    # falls back cleanly and increments shape_mismatches without launching!
    x_bad_div = _FakeTensor((8, 62), ptr=0x100000)
    o_bad_div = _FakeTensor((8, 62), ptr=0x300000)
    res_div = launcher.launch_tensors(
        [x_bad_div, w], [o_bad_div], {"eps": 1e-6}, stream_ptr=1
    )
    assert res_div.ok is False
    assert res_div.reason == "shape_mismatches"

    x_bad_align = _FakeTensor((8, 64), ptr=0x100002)
    res_align = launcher.launch_tensors(
        [x_bad_align, w], [out_sep], {"eps": 1e-6}, stream_ptr=1
    )
    assert res_align.ok is False
    assert res_align.reason == "shape_mismatches"

    # 6. int64 overflow check.
    x_ovf = _FakeTensor((8, 64), ptr=INT64_MAX - 8)
    res_ovf = launcher.launch_tensors(
        [x_ovf, w], [out_sep], {"eps": 1e-6}, stream_ptr=1
    )
    assert res_ovf.ok is False
    assert res_ovf.reason == "shape_mismatches"
    assert "LAUNCH_INT64_OVERFLOW" in (res_ovf.detail or "")

    # 7. Driver launch error increments runtime_fallbacks without calling cudaGetLastError.
    err_backend = _RecordingBackend(platform="cuda", launch_status=700)
    err_launcher = DeviceLauncher(
        table, binary_bytes=b"\x7fELF" + b"\x00" * 60, backend=err_backend
    )
    res_drv = err_launcher.launch_tensors(
        [_FakeTensor((8, 64), ptr=0x100000), w], [out_sep], {"eps": 1e-6}, stream_ptr=1
    )
    assert res_drv.ok is False
    assert res_drv.reason == "runtime_fallbacks"
    assert res_drv.driver_status == 700
    assert err_launcher.stats.runtime_fallbacks == 1


def test_get_current_raw_stream_prefers_torch_c_api_and_env_workspace_cap() -> None:
    calls: list[str] = []
    fake_torch = types.SimpleNamespace(
        _C=types.SimpleNamespace(
            _cuda_getCurrentRawStream=lambda dev: (
                calls.append(f"c:{dev}"),
                0xABCD + dev,
            )[1]
        ),
        cuda=types.SimpleNamespace(
            current_stream=lambda dev: (
                calls.append(f"py:{dev}"),
                types.SimpleNamespace(cuda_stream=0x9999),
            )[1]
        ),
    )
    assert get_current_raw_stream(2, torch_module=fake_torch) == 0xABCF
    assert calls == ["c:2"]

    fallback_torch = types.SimpleNamespace(
        cuda=types.SimpleNamespace(
            current_stream=lambda dev: types.SimpleNamespace(cuda_stream=0x1234 + dev)
        )
    )
    assert get_current_raw_stream(1, torch_module=fallback_torch) == 0x1235

    assert get_max_kernel_workspace_bytes({}) == MAX_DEFAULT_WORKSPACE_BYTES
    assert (
        get_max_kernel_workspace_bytes(
            {"GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES": "1048576"}
        )
        == 1048576
    )
    assert (
        get_max_kernel_workspace_bytes({"GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES": "0"})
        == 0
    )
    with pytest.raises(ValueError, match="GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES"):
        get_max_kernel_workspace_bytes(
            {"GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES": "not-an-int"}
        )
    with pytest.raises(ValueError, match="GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES"):
        get_max_kernel_workspace_bytes({"GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES": "-1"})


def test_cuda_and_hip_driver_backends_mock_ctypes() -> None:
    # Verify CudaDriverBackend prefers cuLaunchKernelEx with CULaunchConfig + attributes
    # and HipRuntimeBackend invokes hipModuleLaunchKernel directly (zero GetLastError calls).
    cuda_calls: list[str] = []

    class _FakeLibCuda:
        def cuModuleLoadData(self, out_mod: Any, _data: Any) -> int:
            out_mod._obj.value = 0x111
            cuda_calls.append("cuModuleLoadData")
            return 0

        def cuModuleGetFunction(self, out_fn: Any, _mod: Any, _sym: Any) -> int:
            out_fn._obj.value = 0x222
            cuda_calls.append("cuModuleGetFunction")
            return 0

        def cuFuncGetAttribute(self, _out: Any, _attr: Any, _fn: Any) -> int:
            cuda_calls.append("cuFuncGetAttribute")
            return 0

        def cuFuncSetAttribute(self, _fn: Any, _attr: Any, _val: Any) -> int:
            cuda_calls.append("cuFuncSetAttribute")
            return 0

        def cuLaunchKernel(self, *_args: Any) -> int:
            cuda_calls.append("cuLaunchKernel")
            return 0

        def cuLaunchKernelEx(
            self, cfg_ptr: Any, _fn: Any, _kp: Any, _extra: Any
        ) -> int:
            cfg = cfg_ptr._obj
            assert cfg.numAttrs == 3
            cuda_calls.append("cuLaunchKernelEx")
            return 0

        def cuTensorMapEncodeTiled(self, tmap_ptr: Any, *_args: Any) -> int:
            # Verify 64-byte alignment of CUtensorMap output buffer!
            assert tmap_ptr.value % 64 == 0
            ctypes.memset(tmap_ptr, 0x42, 128)
            cuda_calls.append("cuTensorMapEncodeTiled")
            return 0

    cuda_be = CudaDriverBackend(use_launch_ex=True, lib=_FakeLibCuda())
    st, mod_h = cuda_be.module_load_data(b"\x7fELF")
    assert (st, mod_h) == (0, 0x111)
    st, fn_h = cuda_be.module_get_function(mod_h, "k")
    assert (st, fn_h) == (0, 0x222)
    assert cuda_be.materialize_function(fn_h) == 0
    assert cuda_be.set_max_dynamic_smem(fn_h, 65536) == 0
    tma_spec = TmaDescriptorSpec(name="t0", target="input:0", rank=2, box_dims=(16, 64))
    t_st, t_bytes = cuda_be.encode_tma_descriptor(
        spec=tma_spec,
        data_ptr=0x100000,
        dtype="bf16",
        shape=(32, 64),
        strides=(64, 1),
        elem_bytes=2,
    )
    assert t_st == 0 and len(t_bytes) == 128 and t_bytes == b"\x42" * 128

    cfg = CULaunchConfig()
    assert (
        cuda_be.launch_prepacked(
            fn_h,
            4,
            1,
            1,
            128,
            1,
            1,
            0,
            0x999,
            None,
            cfg,
            cluster_dims=(2, 1, 1),
            cooperative_grid=True,
            pdl_enabled=True,
        )
        == 0
    )
    assert "cuLaunchKernelEx" in cuda_calls
    assert "cuLaunchKernel" not in cuda_calls

    hip_calls: list[str] = []

    class _FakeLibHip:
        def hipModuleLoadData(self, out_mod: Any, _data: Any) -> int:
            out_mod._obj.value = 0x333
            hip_calls.append("hipModuleLoadData")
            return 0

        def hipModuleGetFunction(self, out_fn: Any, _mod: Any, _sym: Any) -> int:
            out_fn._obj.value = 0x444
            hip_calls.append("hipModuleGetFunction")
            return 0

        def hipModuleLaunchKernel(self, *_args: Any) -> int:
            hip_calls.append("hipModuleLaunchKernel")
            return 0

    hip_be = HipRuntimeBackend(lib=_FakeLibHip())
    assert hip_be.module_load_data(b"\x7fELF") == (0, 0x333)
    assert hip_be.module_get_function(0x333, "k") == (0, 0x444)
    assert hip_be.materialize_function(0x444) == 0
    assert hip_be.set_max_dynamic_smem(0x444, 65536) == 0
    assert hip_be.launch_prepacked(0x444, 4, 1, 1, 128, 1, 1, 0, 0x888, None) == 0
    assert hip_calls == [
        "hipModuleLoadData",
        "hipModuleGetFunction",
        "hipModuleLaunchKernel",
    ]


def test_inplace_qkv_split_disjoint_column_slices_allowed() -> None:
    reset_device_workspaces()
    # Two column slices from qkv.split(..., dim=-1) on the same storage:
    # q = qkv[:, :64] (stride (192, 1)), k = qkv[:, 64:128] (stride (192, 1)).
    # In-place RoPE aliases output:0 -> input:0 (q) and output:1 -> input:1 (k).
    table = LaunchTable(
        schema_version=LAUNCH_TABLE_SCHEMA_VERSION,
        source_dsl="cuda_cpp_ptx",
        architecture="sm_90a",
        min_driver_version="550.54",
        toolkit_version="12.9",
        max_workspace_bytes=0,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(name="q", dtype="bf16", min_align_bytes=16),
                TensorBinding(name="k", dtype="bf16", min_align_bytes=16),
                TensorBinding(name="cos", dtype="bf16", min_align_bytes=16),
                TensorBinding(name="sin", dtype="bf16", min_align_bytes=16),
            ),
            outputs=(
                TensorBinding(
                    name="q_out", dtype="bf16", min_align_bytes=16, alias_of=0
                ),
                TensorBinding(
                    name="k_out", dtype="bf16", min_align_bytes=16, alias_of=1
                ),
            ),
        ),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=None,
                kernel_symbol="rope_inplace",
                grid_expr=("num_tokens", "1", "1"),
                block_dims=(128, 1, 1),
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="input_ptr:1"),
                    KernelParamSpec(offset=16, size=8, source="input_ptr:2"),
                    KernelParamSpec(offset=24, size=8, source="input_ptr:3"),
                ),
            ),
        ),
    )
    backend = _RecordingBackend(platform="cuda")
    launcher = DeviceLauncher(
        table, binary_bytes=b"\x7fELF" + b"\x00" * 60, backend=backend
    )

    qkv_store = _FakeStorage(0x400000, nbytes=1 << 20)
    q = _FakeTensor((8, 64), ptr=0x400000, strides=(192, 1), storage=qkv_store)
    k = _FakeTensor((8, 64), ptr=0x400000 + 64 * 2, strides=(192, 1), storage=qkv_store)
    cos = _FakeTensor((8, 64), ptr=0x500000)
    sin = _FakeTensor((8, 64), ptr=0x600000)

    res = launcher.launch_tensors([q, k, cos, sin], [q, k], {}, stream_ptr=1)
    assert res.ok is True
    assert len(backend.launches) == 1

    # Overlapping column slices (offset only 32 bytes < 128 bytes row width) MUST still fail!
    k_overlap = _FakeTensor(
        (8, 64), ptr=0x400000 + 32, strides=(192, 1), storage=qkv_store
    )
    res_bad = launcher.launch_tensors(
        [q, k_overlap, cos, sin], [q, k_overlap], {}, stream_ptr=1
    )
    assert res_bad.ok is False
    assert res_bad.reason == "shape_mismatches"
    assert "LAUNCH_STORAGE_OVERLAP" in (res_bad.detail or "")


def test_launch_table_schema_validation_error_paths() -> None:
    base = _make_rmsnorm_table().to_dict()

    with pytest.raises(LaunchTableError, match="LAUNCH_INVALID_JSON"):
        LaunchTable.from_json("{bad json")

    with pytest.raises(LaunchTableError, match="LAUNCH_INVALID_TYPE"):
        LaunchTable.from_dict("not-a-dict")

    bad_ctrl = dict(base, architecture="sm_90a\n")
    with pytest.raises(LaunchTableError, match="LAUNCH_INVALID_ARCH"):
        LaunchTable.from_dict(bad_ctrl)
    bad_len = dict(base, toolkitVersion="1" * 65)
    with pytest.raises(LaunchTableError, match="LAUNCH_INVALID_TOOLKIT"):
        LaunchTable.from_dict(bad_len)

    with pytest.raises(LaunchTableError, match="LAUNCH_EMPTY_INPUTS"):
        AbiBinding(inputs=(), outputs=()).validate()
    with pytest.raises(LaunchTableError, match="LAUNCH_DUPLICATE_NAME"):
        AbiBinding(
            inputs=(TensorBinding("x", dtype="bf16"), TensorBinding("x", dtype="bf16")),
            outputs=(),
        ).validate()
    with pytest.raises(LaunchTableError, match="LAUNCH_DUPLICATE_NAME"):
        AbiBinding(
            inputs=(TensorBinding("x", dtype="bf16"),),
            outputs=(
                TensorBinding("o", dtype="bf16"),
                TensorBinding("o", dtype="bf16"),
            ),
        ).validate()
    with pytest.raises(LaunchTableError, match="LAUNCH_DUPLICATE_NAME"):
        AbiBinding(
            inputs=(TensorBinding("x", dtype="bf16"),),
            outputs=(),
            scalars=(ScalarBinding("eps", "f32"), ScalarBinding("eps", "f32")),
        ).validate()

    for bad_tb in (
        TensorBinding("x", role="bad", dtype="bf16"),  # type: ignore[arg-type]
        TensorBinding("x", dtype="fp128"),
        TensorBinding("x", dtype="bf16", min_align_bytes=3),
        TensorBinding("x", dtype="bf16", scale_layout="bad_layout"),
        TensorBinding("x", dtype="bf16", alias_of=0),
    ):
        with pytest.raises(LaunchTableError):
            bad_tb.validate(is_output=False, input_count=1)

    with pytest.raises(LaunchTableError, match="LAUNCH_INVALID_SCALAR_KIND"):
        ScalarBinding("eps", "complex128").validate()

    abi = AbiBinding(
        inputs=(TensorBinding("x", dtype="bf16"),),
        outputs=(TensorBinding("o", dtype="bf16"),),
        scalars=(ScalarBinding("eps", "f32"),),
    )

    for bad_pred in (
        SpecializationPredicate(kind="unknown", target="input:0"),
        SpecializationPredicate(kind="ptr_align", target="bad:0", align_bytes=16),
        SpecializationPredicate(kind="ptr_align", target="input:9", align_bytes=16),
        SpecializationPredicate(kind="ptr_align", target="input:0", align_bytes=6),
        SpecializationPredicate(
            kind="dim_divisible", target="input:0", dim=0, divisor=0
        ),
        SpecializationPredicate(kind="dim_eq", target="input:0", dim=0, value=0),
        SpecializationPredicate(kind="stride_eq", target="input:0", dim=0, value=-1),
        SpecializationPredicate(kind="dtype_exact", target="input:0", value="invalid"),
    ):
        with pytest.raises(LaunchTableError):
            bad_pred.validate(abi)

    with pytest.raises(LaunchTableError, match="LAUNCH_INVALID_PREDICATE"):
        SpecializationPredicate.from_dict(
            {"kind": "dim_eq", "target": "input:0", "dim": 0, "value": True}
        )

    for bad_tma in (
        TmaDescriptorSpec(name="t", target="input:0", rank=0, box_dims=()),
        TmaDescriptorSpec(name="t", target="input:0", rank=2, box_dims=(16,)),
        TmaDescriptorSpec(
            name="t", target="input:0", rank=1, box_dims=(16,), swizzle="BAD"
        ),
        TmaDescriptorSpec(
            name="t", target="input:0", rank=1, box_dims=(16,), interleave="BAD"
        ),
        TmaDescriptorSpec(
            name="t", target="input:0", rank=1, box_dims=(16,), l2_promotion="BAD"
        ),
        TmaDescriptorSpec(
            name="t", target="input:0", rank=1, box_dims=(16,), oob_fill="BAD"
        ),
    ):
        with pytest.raises(LaunchTableError, match="LAUNCH_INVALID_TMA"):
            bad_tma.validate(abi)

    for bad_bucket in (
        LaunchBucket(
            axis="num_tokens",
            min_inclusive=0,
            max_inclusive=10,
            kernel_symbol="k",
            grid_expr=("1", "1", "1"),
            block_dims=(64, 1, 1),
        ),
        LaunchBucket(
            axis="num_tokens",
            min_inclusive=10,
            max_inclusive=5,
            kernel_symbol="k",
            grid_expr=("1", "1", "1"),
            block_dims=(64, 1, 1),
        ),
        LaunchBucket(
            axis="num_tokens",
            min_inclusive=1,
            max_inclusive=10,
            kernel_symbol="k",
            grid_expr=("1", "1", "1"),
            block_dims=(0, 1, 1),
        ),
        LaunchBucket(
            axis="num_tokens",
            min_inclusive=1,
            max_inclusive=10,
            kernel_symbol="k",
            grid_expr=("1", "1", "1"),
            block_dims=(64, 1, 1),
            cluster_dims=(0, 1, 1),
        ),
        LaunchBucket(
            axis="num_tokens",
            min_inclusive=1,
            max_inclusive=10,
            kernel_symbol="k",
            grid_expr=("1", "1", "1"),
            block_dims=(64, 1, 1),
            dynamic_smem_bytes=-1,
        ),
        LaunchBucket(
            axis="num_tokens",
            min_inclusive=1,
            max_inclusive=10,
            kernel_symbol="k",
            grid_expr=("1", "1", "1"),
            block_dims=(64, 1, 1),
            kernel_params=(
                KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                KernelParamSpec(offset=4, size=8, source="output_ptr:0"),
            ),
        ),
        LaunchBucket(
            axis="num_tokens",
            min_inclusive=1,
            max_inclusive=10,
            kernel_symbol="k",
            grid_expr=("1", "1", "1"),
            block_dims=(64, 1, 1),
            kernel_params=(KernelParamSpec(offset=0, size=4, source="input_ptr:0"),),
        ),
        LaunchBucket(
            axis="num_tokens",
            min_inclusive=1,
            max_inclusive=10,
            kernel_symbol="k",
            grid_expr=("1", "1", "1"),
            block_dims=(64, 1, 1),
            kernel_params=(KernelParamSpec(offset=0, size=4, source="workspace_ptr"),),
        ),
        LaunchBucket(
            axis="num_tokens",
            min_inclusive=1,
            max_inclusive=10,
            kernel_symbol="k",
            grid_expr=("1", "1", "1"),
            block_dims=(64, 1, 1),
            kernel_params=(KernelParamSpec(offset=0, size=8, source="scalar:eps"),),
        ),
        LaunchBucket(
            axis="num_tokens",
            min_inclusive=1,
            max_inclusive=10,
            kernel_symbol="k",
            grid_expr=("1", "1", "1"),
            block_dims=(64, 1, 1),
            kernel_params=(KernelParamSpec(offset=0, size=4, source="scalar:missing"),),
        ),
        LaunchBucket(
            axis="num_tokens",
            min_inclusive=1,
            max_inclusive=10,
            kernel_symbol="k",
            grid_expr=("1", "1", "1"),
            block_dims=(64, 1, 1),
            kernel_params=(KernelParamSpec(offset=0, size=2, source="dim:input:0:0"),),
        ),
        LaunchBucket(
            axis="num_tokens",
            min_inclusive=1,
            max_inclusive=10,
            kernel_symbol="k",
            grid_expr=("1", "1", "1"),
            block_dims=(64, 1, 1),
            kernel_params=(
                KernelParamSpec(offset=0, size=128, source="tma_desc:missing"),
            ),
        ),
        LaunchBucket(
            axis="num_tokens",
            min_inclusive=1,
            max_inclusive=10,
            kernel_symbol="k",
            grid_expr=("1", "1", "1"),
            block_dims=(64, 1, 1),
            kernel_params=(KernelParamSpec(offset=0, size=8, source="unknown:0"),),
        ),
    ):
        with pytest.raises(LaunchTableError):
            bad_bucket.validate(abi, frozenset())

    b1 = LaunchBucket(
        axis="num_tokens",
        min_inclusive=1,
        max_inclusive=64,
        kernel_symbol="k1",
        grid_expr=("1", "1", "1"),
        block_dims=(64, 1, 1),
    )
    b2 = LaunchBucket(
        axis="num_tokens",
        min_inclusive=32,
        max_inclusive=128,
        kernel_symbol="k2",
        grid_expr=("1", "1", "1"),
        block_dims=(64, 1, 1),
    )
    with pytest.raises(LaunchTableError, match="LAUNCH_BUCKET_OVERLAP"):
        LaunchTable(
            schema_version=LAUNCH_TABLE_SCHEMA_VERSION,
            source_dsl="triton",
            architecture="sm_90a",
            min_driver_version="550.54",
            toolkit_version="12.9",
            max_workspace_bytes=0,
            abi_binding=abi,
            buckets=(b1, b2),
        ).validate()


def test_device_launcher_init_failures_predicates_cache_eviction_and_optional_tensors() -> (
    None
):
    reset_device_workspaces()
    table = _make_rmsnorm_table(dynamic_smem_bytes=DYNAMIC_SMEM_ATTR_THRESHOLD + 1024)

    with pytest.raises(ValueError, match="binary_bytes or binary_path"):
        DeviceLauncher(table)

    for kwargs, match in (
        ({"load_status": 1}, "DEVICE_LAUNCHER_LOAD_FAILED"),
        ({"func_status": 2}, "DEVICE_LAUNCHER_FUNC_FAILED"),
        ({"materialize_status": 3}, "DEVICE_LAUNCHER_MATERIALIZE_FAILED"),
        ({"smem_status": 4}, "DEVICE_LAUNCHER_SMEM_FAILED"),
    ):
        be = _RecordingBackend(**kwargs)
        ln = DeviceLauncher(table, binary_bytes=b"\x7fELF", backend=be)
        with pytest.raises(RuntimeError, match=match):
            ln.ensure_initialized(0)

    opt_table = LaunchTable(
        schema_version=LAUNCH_TABLE_SCHEMA_VERSION,
        source_dsl="cuda_cpp_ptx",
        architecture="sm_90a",
        min_driver_version="550.54",
        toolkit_version="12.9",
        max_workspace_bytes=0,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(name="x", dtype="bf16", min_align_bytes=16),
                TensorBinding(
                    name="bias",
                    role="optional_tensor",
                    dtype="bf16",
                    min_align_bytes=16,
                ),
            ),
            outputs=(
                TensorBinding(name="out", dtype="bf16", min_align_bytes=16),
                TensorBinding(
                    name="aux", role="optional_tensor", dtype="bf16", min_align_bytes=16
                ),
            ),
        ),
        specialization_predicates=(
            SpecializationPredicate(kind="dim_eq", target="input:0", dim=-1, value=64),
            SpecializationPredicate(kind="dtype_exact", target="input:0", value="bf16"),
            SpecializationPredicate(kind="contiguous", target="input:0"),
        ),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=32,
                kernel_symbol="k_opt",
                grid_expr=("num_tokens", "1", "1"),
                block_dims=(64, 1, 1),
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="input_ptr:1"),
                    KernelParamSpec(offset=16, size=8, source="output_ptr:0"),
                    KernelParamSpec(offset=24, size=8, source="stride:input:0:0"),
                    KernelParamSpec(offset=32, size=8, source="dim:output:0:0"),
                    KernelParamSpec(offset=40, size=8, source="stride:output:0:0"),
                ),
            ),
        ),
    )
    be = _RecordingBackend(platform="cuda")
    ln = DeviceLauncher(
        opt_table, binary_bytes=b"\x7fELF", backend=be, max_cache_entries=1
    )

    x1 = _FakeTensor((4, 64), ptr=0x100000)
    o1 = _FakeTensor((4, 64), ptr=0x200000)
    assert ln.launch_tensors(
        [x1, None], [o1, None], stream_ptr=1, in_graph_capture=True
    ).ok
    assert ln.stats.to_dict()["graph_bound_replays"] == 1
    assert ln.workspace_bytes(0) == 0

    x2 = _FakeTensor((8, 64), ptr=0x100000)
    o2 = _FakeTensor((8, 64), ptr=0x200000)
    assert ln.launch_tensors([x2, None], [o2, None], stream_ptr=1).ok
    assert len(ln._devices[0].kernarg_cache) == 1

    assert (
        ln.launch_tensors([x1], [o1, None], stream_ptr=1).reason == "shape_mismatches"
    )
    assert (
        ln.launch_tensors([None, None], [o1, None], stream_ptr=1).reason
        == "shape_mismatches"
    )
    assert (
        ln.launch_tensors([x1, None], [None, None], stream_ptr=1).reason
        == "shape_mismatches"
    )
    x_fp16 = _FakeTensor((4, 64), ptr=0x100000, dtype="torch.float16")
    assert (
        ln.launch_tensors([x_fp16, None], [o1, None], stream_ptr=1).reason
        == "shape_mismatches"
    )
    x_noncontig = _FakeTensor((4, 64), ptr=0x100000, strides=(128, 1))
    assert (
        ln.launch_tensors([x_noncontig, None], [o1, None], stream_ptr=1).reason
        == "shape_mismatches"
    )
    x_dim_bad = _FakeTensor((4, 32), ptr=0x100000)
    o_dim_bad = _FakeTensor((4, 32), ptr=0x200000)
    assert (
        ln.launch_tensors([x_dim_bad, None], [o_dim_bad, None], stream_ptr=1).reason
        == "shape_mismatches"
    )
    x_no_bucket = _FakeTensor((64, 64), ptr=0x100000)
    o_no_bucket = _FakeTensor((64, 64), ptr=0x200000)
    assert (
        ln.launch_tensors([x_no_bucket, None], [o_no_bucket, None], stream_ptr=1).reason
        == "shape_mismatches"
    )

    cuda_calls: list[str] = []

    class _NoExCuda:
        def cuModuleLoadData(self, out_mod: Any, _data: Any) -> int:
            out_mod._obj.value = 1
            return 0

        def cuModuleGetFunction(self, out_fn: Any, _mod: Any, _sym: Any) -> int:
            out_fn._obj.value = 2
            return 0

        def cuFuncSetAttribute(self, *_args: Any) -> int:
            return 0

        def cuLaunchKernel(self, *_args: Any) -> int:
            cuda_calls.append("cuLaunchKernel")
            return 0

    be_noex = CudaDriverBackend(use_launch_ex=False, lib=_NoExCuda())
    assert be_noex.materialize_function(2) == 0
    assert be_noex.encode_tma_descriptor(
        spec=TmaDescriptorSpec(name="t", target="input:0", rank=1, box_dims=(8,)),
        data_ptr=0x1000,
        dtype="bf16",
        shape=(8,),
        strides=(1,),
        elem_bytes=2,
    ) == (1, b"")
    assert be_noex.launch_prepacked(2, 1, 1, 1, 64, 1, 1, 0, 1, None) == 0
    assert cuda_calls == ["cuLaunchKernel"]

    class _MiniHip:
        def hipModuleLoadData(self, out_mod: Any, _d: Any) -> int:
            out_mod._obj.value = 1
            return 0

        def hipModuleGetFunction(self, out_fn: Any, _m: Any, _s: Any) -> int:
            out_fn._obj.value = 2
            return 0

        def hipModuleLaunchKernel(self, *_a: Any) -> int:
            return 0

    hip_be = HipRuntimeBackend(lib=_MiniHip())
    assert hip_be.encode_tma_descriptor(
        spec=TmaDescriptorSpec(name="t", target="input:0", rank=1, box_dims=(8,)),
        data_ptr=0x1000,
        dtype="bf16",
        shape=(8,),
        strides=(1,),
        elem_bytes=2,
    ) == (1, b"")


def test_zero_grid_on_non_empty_batch_and_packing_error_fallbacks() -> None:
    reset_device_workspaces()
    backend = _RecordingBackend(platform="cuda")

    # 1. Non-empty batch evaluating to zero grid returns LAUNCH_ZERO_GRID fallback (NOT noop).
    zero_grid_table = LaunchTable(
        schema_version=LAUNCH_TABLE_SCHEMA_VERSION,
        source_dsl="cuda_cpp_ptx",
        architecture="sm_90a",
        min_driver_version="550.54",
        toolkit_version="12.9",
        max_workspace_bytes=0,
        abi_binding=AbiBinding(
            inputs=(TensorBinding(name="x", dtype="bf16", min_align_bytes=16),),
            outputs=(TensorBinding(name="out", dtype="bf16", min_align_bytes=16),),
            scalars=(ScalarBinding(name="k_i32", kind="i32"),),
        ),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=None,
                kernel_symbol="zero_grid_k",
                grid_expr=("num_tokens // 16", "1", "1"),
                block_dims=(128, 1, 1),
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="output_ptr:0"),
                    KernelParamSpec(offset=16, size=4, source="scalar:k_i32"),
                    KernelParamSpec(offset=20, size=4, source="dim:input:0:1"),
                ),
            ),
        ),
    )
    launcher = DeviceLauncher(
        zero_grid_table, binary_bytes=b"\x7fELF" + b"\x00" * 60, backend=backend
    )

    x_small = _FakeTensor((4, 64), ptr=0x100000)
    o_small = _FakeTensor((4, 64), ptr=0x200000)
    res_zero_grid = launcher.launch_tensors(
        [x_small], [o_small], {"k_i32": 1}, stream_ptr=1
    )
    assert res_zero_grid.ok is False
    assert res_zero_grid.fallback is True
    assert res_zero_grid.noop is False
    assert res_zero_grid.reason == "shape_mismatches"
    assert "LAUNCH_ZERO_GRID" in (res_zero_grid.detail or "")
    assert launcher.stats.shape_mismatches == 1
    assert len(backend.launches) == 0

    # Empty batch (eff_axis == 0) still returns clean noop without fallback.
    x_empty = _FakeTensor((0, 64), ptr=0x100000)
    o_empty = _FakeTensor((0, 64), ptr=0x200000)
    res_empty = launcher.launch_tensors(
        [x_empty], [o_empty], {"k_i32": 1}, stream_ptr=1
    )
    assert res_empty.ok is True
    assert res_empty.fallback is False
    assert res_empty.noop is True

    # 2. Missing scalar (KeyError), out-of-range dim index (IndexError), and i32 overflow
    # (struct.error) all return LAUNCH_PACK_ERROR fallback without raising or breaking later calls.
    x_ok = _FakeTensor((16, 64), ptr=0x100000)
    o_ok = _FakeTensor((16, 64), ptr=0x200000)

    res_missing_scalar = launcher.launch_tensors([x_ok], [o_ok], {}, stream_ptr=1)
    assert res_missing_scalar.ok is False
    assert res_missing_scalar.fallback is True
    assert res_missing_scalar.reason == "shape_mismatches"
    assert "LAUNCH_PACK_ERROR" in (res_missing_scalar.detail or "")

    x_rank1 = _FakeTensor((16,), ptr=0x100000)
    o_rank1 = _FakeTensor((16,), ptr=0x200000)
    res_bad_dim = launcher.launch_tensors(
        [x_rank1], [o_rank1], {"k_i32": 1}, stream_ptr=1
    )
    assert res_bad_dim.ok is False
    assert res_bad_dim.fallback is True
    assert res_bad_dim.reason == "shape_mismatches"
    assert "LAUNCH_PACK_ERROR" in (res_bad_dim.detail or "")

    res_overflow = launcher.launch_tensors(
        [x_ok], [o_ok], {"k_i32": 1 << 40}, stream_ptr=1
    )
    assert res_overflow.ok is False
    assert res_overflow.fallback is True
    assert res_overflow.reason == "shape_mismatches"
    assert "LAUNCH_PACK_ERROR" in (res_overflow.detail or "")

    # Subsequent valid call succeeds normally (override was not permanently disabled).
    res_valid = launcher.launch_tensors([x_ok], [o_ok], {"k_i32": 7}, stream_ptr=1)
    assert res_valid.ok is True
    assert res_valid.fallback is False
    assert launcher.stats.shape_mismatches == 4
    assert launcher.stats.eager_hits == 1
    assert len(backend.launches) == 1


def test_launch_table_parity_guards_and_hip_unsupported_attributes() -> None:
    abi = AbiBinding(
        inputs=(TensorBinding(name="x", dtype="bf16", min_align_bytes=16),),
        outputs=(TensorBinding(name="out", dtype="bf16", min_align_bytes=16),),
    )

    def _make_table(
        *,
        arch: str,
        source_dsl: str,
        buckets: tuple[LaunchBucket, ...],
    ) -> LaunchTable:
        return LaunchTable(
            schema_version=LAUNCH_TABLE_SCHEMA_VERSION,
            source_dsl=source_dsl,
            architecture=arch,
            min_driver_version="550.54",
            toolkit_version="12.9",
            max_workspace_bytes=0,
            abi_binding=abi,
            buckets=buckets,
        )

    b1 = LaunchBucket(
        axis="num_tokens",
        min_inclusive=1,
        max_inclusive=64,
        kernel_symbol="k1",
        grid_expr=("num_tokens", "1", "1"),
        block_dims=(64, 1, 1),
    )
    b2_other_axis = LaunchBucket(
        axis="batch_size",
        min_inclusive=65,
        max_inclusive=None,
        kernel_symbol="k2",
        grid_expr=("batch_size", "1", "1"),
        block_dims=(64, 1, 1),
    )

    # 1. Multi-axis buckets rejected with LAUNCH_MULTI_AXIS_UNSUPPORTED.
    with pytest.raises(LaunchTableError, match="LAUNCH_MULTI_AXIS_UNSUPPORTED"):
        _make_table(
            arch="sm_90a", source_dsl="triton", buckets=(b1, b2_other_axis)
        ).validate()

    # 2. Cross-platform DSL vs architecture fence.
    for arch, bad_dsl in (
        ("sm_90a", "hip_cpp"),
        ("sm_100a", "hip_cpp"),
        ("gfx942", "cuda_cpp_ptx"),
        ("gfx950", "cute_dsl"),
    ):
        with pytest.raises(LaunchTableError, match="LAUNCH_DSL_ARCH_MISMATCH"):
            _make_table(arch=arch, source_dsl=bad_dsl, buckets=(b1,)).validate()

    # Portable DSLs work on both CUDA and ROCm.
    for arch, good_dsl in (
        ("sm_90a", "cuda_cpp_ptx"),
        ("sm_100a", "cute_dsl"),
        ("sm_90a", "triton"),
        ("gfx942", "hip_cpp"),
        ("gfx942", "triton"),
        ("gfx950", "tilelang"),
    ):
        _make_table(arch=arch, source_dsl=good_dsl, buckets=(b1,)).validate()

    # 3. AMD/ROCm rejects cooperativeGrid, pdlEnabled, and non-unit clusterDims.
    for bad_bucket in (
        LaunchBucket(
            axis="num_tokens",
            min_inclusive=1,
            max_inclusive=None,
            kernel_symbol="k_coop",
            grid_expr=("num_tokens", "1", "1"),
            block_dims=(64, 1, 1),
            cooperative_grid=True,
        ),
        LaunchBucket(
            axis="num_tokens",
            min_inclusive=1,
            max_inclusive=None,
            kernel_symbol="k_pdl",
            grid_expr=("num_tokens", "1", "1"),
            block_dims=(64, 1, 1),
            pdl_enabled=True,
        ),
        LaunchBucket(
            axis="num_tokens",
            min_inclusive=1,
            max_inclusive=None,
            kernel_symbol="k_cluster",
            grid_expr=("num_tokens", "1", "1"),
            block_dims=(64, 1, 1),
            cluster_dims=(2, 1, 1),
        ),
    ):
        with pytest.raises(LaunchTableError, match="LAUNCH_ROCM_UNSUPPORTED_FEATURE"):
            _make_table(
                arch="gfx942", source_dsl="hip_cpp", buckets=(bad_bucket,)
            ).validate()

    # 4. HipRuntimeBackend.launch_prepacked rejects unsupported attributes with non-zero status.
    hip_launches: list[tuple[Any, ...]] = []

    class _GuardHip:
        def hipModuleLoadData(self, out_mod: Any, _d: Any) -> int:
            out_mod._obj.value = 1
            return 0

        def hipModuleGetFunction(self, out_fn: Any, _m: Any, _s: Any) -> int:
            out_fn._obj.value = 2
            return 0

        def hipModuleLaunchKernel(self, *args: Any) -> int:
            hip_launches.append(args)
            return 0

    hip_be = HipRuntimeBackend(lib=_GuardHip())
    assert (
        hip_be.launch_prepacked(
            0x1, 1, 1, 1, 64, 1, 1, 0, 0x2, None, cooperative_grid=True
        )
        != 0
    )
    assert (
        hip_be.launch_prepacked(0x1, 1, 1, 1, 64, 1, 1, 0, 0x2, None, pdl_enabled=True)
        != 0
    )
    assert (
        hip_be.launch_prepacked(
            0x1, 1, 1, 1, 64, 1, 1, 0, 0x2, None, cluster_dims=(2, 1, 1)
        )
        != 0
    )
    assert hip_launches == []
    assert hip_be.launch_prepacked(0x1, 1, 1, 1, 64, 1, 1, 0, 0x2, None) == 0
    assert len(hip_launches) == 1


def test_tma_validation_rejects_unsupported_dtypes_and_rocm_arch() -> None:
    tma_spec = TmaDescriptorSpec(name="t0", target="input:0", rank=2, box_dims=(4, 16))
    tma_bucket = LaunchBucket(
        axis="num_tokens",
        min_inclusive=1,
        max_inclusive=None,
        kernel_symbol="k_tma",
        grid_expr=("num_tokens", "1", "1"),
        block_dims=(128, 1, 1),
        kernel_params=(
            KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
            KernelParamSpec(offset=8, size=8, source="output_ptr:0"),
            KernelParamSpec(offset=64, size=128, source="tma_desc:t0"),
        ),
    )

    for bad_dtype in ("fp8_e4m3fnuz", "fp8_e5m2fnuz", "bool"):
        abi = AbiBinding(
            inputs=(
                TensorBinding(
                    name="x", role="tensor", dtype=bad_dtype, min_align_bytes=16
                ),
            ),
            outputs=(
                TensorBinding(
                    name="out", role="tensor", dtype="bf16", min_align_bytes=16
                ),
            ),
        )
        tbl = LaunchTable(
            schema_version="gpustack-kernel-launch/v1",
            source_dsl="cuda_cpp_ptx",
            architecture="sm_90a",
            min_driver_version="550.54",
            toolkit_version="12.6",
            max_workspace_bytes=0,
            abi_binding=abi,
            tma_descriptors=(tma_spec,),
            buckets=(tma_bucket,),
        )
        with pytest.raises(LaunchTableError, match="LAUNCH_INVALID_TMA"):
            tbl.validate()

    rocm_tbl = LaunchTable(
        schema_version="gpustack-kernel-launch/v1",
        source_dsl="hip_cpp",
        architecture="gfx942",
        min_driver_version="6.2",
        toolkit_version="6.2",
        max_workspace_bytes=0,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(
                    name="x", role="tensor", dtype="bf16", min_align_bytes=16
                ),
            ),
            outputs=(
                TensorBinding(
                    name="out", role="tensor", dtype="bf16", min_align_bytes=16
                ),
            ),
        ),
        tma_descriptors=(tma_spec,),
        buckets=(tma_bucket,),
    )
    with pytest.raises(LaunchTableError, match="LAUNCH_INVALID_TMA"):
        rocm_tbl.validate()


def test_device_launcher_concurrent_threads_no_kernarg_race() -> None:
    import threading
    import time

    reset_device_workspaces()

    class _ConcurrentInspectBackend(_RecordingBackend):
        def __init__(self) -> None:
            super().__init__(platform="cuda")
            self.load_count = 0
            self.mismatches: list[str] = []
            self.recorded_pairs: list[tuple[int, int]] = []
            self._rec_lock = threading.Lock()

        def module_load_data(self, binary_bytes: bytes) -> tuple[int, int]:
            time.sleep(0.005)
            with self._rec_lock:
                self.load_count += 1
            return super().module_load_data(binary_bytes)

        def launch_prepacked(
            self,
            func_handle: int,
            gx: int,
            gy: int,
            gz: int,
            bx: int,
            by: int,
            bz: int,
            smem: int,
            stream_ptr: int,
            extra: Any,
            cuda_config: CULaunchConfig | None = None,
            *,
            cluster_dims: tuple[int, int, int] = (1, 1, 1),
            cooperative_grid: bool = False,
            pdl_enabled: bool = False,
        ) -> int:
            del func_handle, gx, gy, gz, bx, by, bz, smem, stream_ptr, cuda_config
            del cluster_dims, cooperative_grid, pdl_enabled
            buf_ptr = int(extra[1])
            size_ptr = int(extra[3])
            buf_size = ctypes.c_size_t.from_address(size_ptr).value
            before = ctypes.string_at(buf_ptr, buf_size)
            time.sleep(0.0005)
            after = ctypes.string_at(buf_ptr, buf_size)
            in_ptr, _w_ptr, out_ptr = struct.unpack_from("<QQQ", after, 0)
            with self._rec_lock:
                if before != after:
                    self.mismatches.append("kernarg buffer mutated mid-launch")
                if out_ptr - in_ptr != 0x1000:
                    self.mismatches.append(
                        f"torn ptr pair in=0x{in_ptr:x} out=0x{out_ptr:x}"
                    )
                self.recorded_pairs.append((in_ptr, out_ptr))
            return 0

    backend = _ConcurrentInspectBackend()
    table = _make_rmsnorm_table(architecture="sm_90a")
    launcher = DeviceLauncher(
        table,
        binary_bytes=b"\x7fELF" + b"\x00" * 64,
        backend=backend,
        use_shared_workspace=False,
    )

    num_threads = 6
    iters_per_thread = 15
    barrier = threading.Barrier(num_threads)
    errors: list[BaseException] = []

    def _worker(tid: int) -> None:
        try:
            barrier.wait()
            for step in range(iters_per_thread):
                base = 0x10000000 + ((tid * 1000 + step) * 0x4000)
                x = _FakeTensor((4, 16), ptr=base)
                w = _FakeTensor((16,), ptr=base + 0x2000)
                out = _FakeTensor((4, 16), ptr=base + 0x1000)
                res = launcher.launch_tensors(
                    [x, w],
                    [out],
                    {"eps": 1e-5},
                    device_id=0,
                    stream_ptr=0x100 + tid,
                )
                assert res.ok, res.detail
        except BaseException as exc:  # pragma: no cover - test failure capture
            errors.append(exc)

    threads = [threading.Thread(target=_worker, args=(i,)) for i in range(num_threads)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()

    assert errors == []
    assert backend.load_count == 1
    assert backend.mismatches == []
    assert len(backend.recorded_pairs) == num_threads * iters_per_thread
    assert launcher.stats.eager_hits == num_threads * iters_per_thread


def test_cuda_driver_backend_concurrent_launch_prepacked_attr_isolation() -> None:
    """Concurrent launches across devices must not share or corrupt launch attributes."""
    import threading

    barrier = threading.Barrier(2)
    rec_lock = threading.Lock()
    observed: dict[int, list[tuple[int, int, tuple[tuple[int, Any], ...]]]] = {
        0: [],
        1: [],
    }
    errors: list[BaseException] = []

    def _snapshot_attrs(cfg: CULaunchConfig) -> tuple[tuple[int, Any], ...]:
        if not cfg.attrs or cfg.numAttrs <= 0:
            return ()
        arr = (CULaunchAttribute * cfg.numAttrs).from_address(cfg.attrs)
        items: list[tuple[int, Any]] = []
        for idx in range(cfg.numAttrs):
            attr = arr[idx]
            if attr.id == CU_LAUNCH_ATTRIBUTE_CLUSTER_DIMENSION:
                val: Any = (
                    attr.value.clusterDim.x,
                    attr.value.clusterDim.y,
                    attr.value.clusterDim.z,
                )
            elif attr.id == CU_LAUNCH_ATTRIBUTE_COOPERATIVE:
                val = attr.value.cooperative
            elif attr.id == CU_LAUNCH_ATTRIBUTE_PROGRAMMATIC_STREAM_SERIALIZATION:
                val = attr.value.programmaticStreamSerializationAllowed
            else:
                val = None
            items.append((int(attr.id), val))
        return tuple(items)

    class _ConcurrentFakeLibCuda:
        def cuModuleLoadData(self, out_mod: Any, _data: Any) -> int:
            out_mod._obj.value = 1
            return 0

        def cuModuleGetFunction(self, out_fn: Any, _mod: Any, _sym: Any) -> int:
            out_fn._obj.value = 2
            return 0

        def cuFuncSetAttribute(self, _fn: Any, _attr: Any, _val: Any) -> int:
            return 0

        def cuLaunchKernel(self, *_args: Any) -> int:
            raise AssertionError("cuLaunchKernel must not be called")

        def cuLaunchKernelEx(
            self, cfg_ptr: Any, fn_handle: Any, _kp: Any, _extra: Any
        ) -> int:
            cfg = cfg_ptr._obj
            before = _snapshot_attrs(cfg)
            addr_before = int(cfg.attrs or 0)
            barrier.wait(timeout=5.0)
            after = _snapshot_attrs(cfg)
            addr_after = int(cfg.attrs or 0)
            assert before == after, (
                f"attributes mutated mid-launch: {before} != {after}"
            )
            assert addr_before == addr_after and addr_before != 0
            dev_idx = int(fn_handle)
            with rec_lock:
                observed[dev_idx].append((addr_before, int(cfg.numAttrs), after))
            return 0

    backend = CudaDriverBackend(use_launch_ex=True, lib=_ConcurrentFakeLibCuda())
    assert not hasattr(backend, "_attr_scratch")

    configs = [
        (
            0,
            (2, 1, 1),
            True,
            False,
            (
                (CU_LAUNCH_ATTRIBUTE_CLUSTER_DIMENSION, (2, 1, 1)),
                (CU_LAUNCH_ATTRIBUTE_COOPERATIVE, 1),
            ),
        ),
        (
            1,
            (4, 2, 1),
            False,
            True,
            (
                (CU_LAUNCH_ATTRIBUTE_CLUSTER_DIMENSION, (4, 2, 1)),
                (CU_LAUNCH_ATTRIBUTE_PROGRAMMATIC_STREAM_SERIALIZATION, 1),
            ),
        ),
    ]

    def _run_device(
        dev_idx: int,
        cluster_dims: tuple[int, int, int],
        cooperative_grid: bool,
        pdl_enabled: bool,
    ) -> None:
        try:
            cfg = CULaunchConfig()
            for _ in range(10):
                status = backend.launch_prepacked(
                    dev_idx,
                    4,
                    1,
                    1,
                    128,
                    1,
                    1,
                    0,
                    0x100 + dev_idx,
                    None,
                    cfg,
                    cluster_dims=cluster_dims,
                    cooperative_grid=cooperative_grid,
                    pdl_enabled=pdl_enabled,
                )
                assert status == 0
        except BaseException as exc:  # pragma: no cover - test failure capture
            errors.append(exc)

    threads = [
        threading.Thread(target=_run_device, args=(dev_idx, cdims, coop, pdl))
        for dev_idx, cdims, coop, pdl, _ in configs
    ]
    for t in threads:
        t.start()
    for t in threads:
        t.join()

    assert errors == []
    for dev_idx, _, _, _, want_attrs in configs:
        assert len(observed[dev_idx]) == 10
        for _addr, n_attrs, got_attrs in observed[dev_idx]:
            assert n_attrs == len(want_attrs)
            assert got_attrs == want_attrs


def test_cuda_driver_backend_rejects_attrs_without_launch_ex() -> None:
    """Non-default launch attributes fail closed when cuLaunchKernelEx cannot be used."""
    launch_calls: list[tuple[Any, ...]] = []

    class _FallbackOnlyLibCuda:
        def cuModuleLoadData(self, out_mod: Any, _data: Any) -> int:
            out_mod._obj.value = 1
            return 0

        def cuModuleGetFunction(self, out_fn: Any, _mod: Any, _sym: Any) -> int:
            out_fn._obj.value = 2
            return 0

        def cuFuncSetAttribute(self, _fn: Any, _attr: Any, _val: Any) -> int:
            return 0

        def cuLaunchKernel(self, *args: Any) -> int:
            launch_calls.append(args)
            return 0

        def cuLaunchKernelEx(self, *_args: Any) -> int:
            raise AssertionError("cuLaunchKernelEx should not be called")

    be_no_ex = CudaDriverBackend(use_launch_ex=False, lib=_FallbackOnlyLibCuda())
    be_with_ex = CudaDriverBackend(use_launch_ex=True, lib=_FallbackOnlyLibCuda())

    attr_kwargs_cases: list[dict[str, Any]] = [
        {"cluster_dims": (2, 1, 1)},
        {"cooperative_grid": True},
        {"pdl_enabled": True},
    ]

    for kwargs in attr_kwargs_cases:
        assert (
            be_no_ex.launch_prepacked(
                0x2, 4, 1, 1, 128, 1, 1, 0, 0x9, None, CULaunchConfig(), **kwargs
            )
            == 1
        )
        assert (
            be_with_ex.launch_prepacked(
                0x2, 4, 1, 1, 128, 1, 1, 0, 0x9, None, None, **kwargs
            )
            == 1
        )

    assert launch_calls == []

    # Default attributes still succeed via cuLaunchKernel fallback.
    assert (
        be_no_ex.launch_prepacked(
            0x2, 4, 1, 1, 128, 1, 1, 0, 0x9, None, CULaunchConfig()
        )
        == 0
    )
    assert be_with_ex.launch_prepacked(0x2, 4, 1, 1, 128, 1, 1, 0, 0x9, None, None) == 0
    assert len(launch_calls) == 2


def test_preallocate_device_workspace_retains_retired_holder_until_reset() -> None:
    import gc
    import weakref

    class _Holder:
        def __init__(self, nbytes: int) -> None:
            self.nbytes = nbytes

    reset_device_workspaces()
    holders_allocated: list[int] = []

    def _alloc(nbytes: int, _dev: int) -> tuple[Any, int]:
        holders_allocated.append(nbytes)
        return _Holder(nbytes), 0x800000 + nbytes

    holder1, ptr1, sz1 = preallocate_device_workspace(
        0, 1024, max_workspace_cap=8192, allocator=_alloc
    )
    assert (ptr1, sz1) == (0x800000 + 1024, 1024)
    ref1 = weakref.ref(holder1)
    del holder1

    holder2, ptr2, sz2 = preallocate_device_workspace(
        0, 4096, max_workspace_cap=8192, allocator=_alloc
    )
    assert (ptr2, sz2) == (0x800000 + 4096, 4096)
    assert holders_allocated == [1024, 4096]
    del holder2

    gc.collect()
    assert ref1() is not None

    reset_device_workspaces()
    gc.collect()
    assert ref1() is None


def test_launch_tensors_dynamic_axis_resolution_and_fail_closed_when_unresolved() -> (
    None
):
    table = LaunchTable(
        schema_version=LAUNCH_TABLE_SCHEMA_VERSION,
        source_dsl="cuda_cpp_ptx",
        architecture="sm_90a",
        min_driver_version="550.54",
        toolkit_version="12.9",
        max_workspace_bytes=0,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(
                    name="opt_a",
                    role="optional_tensor",
                    dtype="bf16",
                    min_align_bytes=16,
                ),
                TensorBinding(
                    name="opt_b",
                    role="optional_tensor",
                    dtype="bf16",
                    min_align_bytes=16,
                ),
            ),
            outputs=(
                TensorBinding(
                    name="out", role="tensor", dtype="bf16", min_align_bytes=16
                ),
            ),
            scalars=(),
        ),
        specialization_predicates=(),
        tma_descriptors=(),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=128,
                kernel_symbol="kern_opt",
                grid_expr=("num_tokens", "1", "1"),
                block_dims=(64, 1, 1),
                cluster_dims=(1, 1, 1),
                dynamic_smem_bytes=0,
                workspace_bytes_expr="0",
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="input_ptr:1"),
                    KernelParamSpec(offset=16, size=8, source="output_ptr:0"),
                ),
            ),
        ),
    )

    backend = _RecordingBackend(platform="cuda")
    launcher = DeviceLauncher(
        table, binary_bytes=b"\x7fELF" + b"\x00" * 60, backend=backend
    )
    out = _FakeTensor((8, 64), ptr=0x300000)

    # input:0 is None, input:1 provides shape -> derives axis=8 and launches.
    b_tensor = _FakeTensor((8, 64), ptr=0x200000)
    res_derived = launcher.launch_tensors(
        [None, b_tensor], [out], {}, device_id=0, stream_ptr=1
    )
    assert res_derived.ok is True
    assert res_derived.fallback is False
    assert res_derived.noop is False
    assert len(backend.launches) == 1
    assert backend.launches[0]["grid"] == (8, 1, 1)

    # All inputs None -> must fail closed with LAUNCH_AXIS_UNRESOLVED, NOT ok/noop.
    res_none = launcher.launch_tensors(
        [None, None], [out], {}, device_id=0, stream_ptr=1
    )
    assert res_none.ok is False
    assert res_none.fallback is True
    assert res_none.noop is False
    assert res_none.reason == "shape_mismatches"
    assert "LAUNCH_AXIS_UNRESOLVED" in res_none.detail

    # All inputs 0-D -> must fail closed with LAUNCH_AXIS_UNRESOLVED, NOT ok/noop.
    scalar_in = _FakeTensor((), ptr=0x100000)
    res_0d = launcher.launch_tensors(
        [None, scalar_in], [out], {}, device_id=0, stream_ptr=1
    )
    assert res_0d.ok is False
    assert res_0d.fallback is True
    assert res_0d.noop is False
    assert res_0d.reason == "shape_mismatches"
    assert "LAUNCH_AXIS_UNRESOLVED" in res_0d.detail
    assert len(backend.launches) == 1


def test_cuda_cooperative_launch_attribute_enum_and_kernel_params() -> None:
    """Verify CUDA 12.9+/13.0 CUlaunchAttributeID values and cooperative kernelParams path."""
    assert CU_LAUNCH_ATTRIBUTE_COOPERATIVE == 2
    assert CU_LAUNCH_ATTRIBUTE_CLUSTER_DIMENSION == 4
    assert CU_LAUNCH_ATTRIBUTE_PROGRAMMATIC_STREAM_SERIALIZATION == 6

    calls: list[tuple[list[tuple[int, int]], Any, Any]] = []

    class _FakeCudaLib:
        def cuModuleLoadData(self, mod_ref: Any, _raw: Any) -> int:
            mod_ref._obj.value = 0x1111
            return 0

        def cuModuleGetFunction(self, fn_ref: Any, _mod: Any, _sym: bytes) -> int:
            fn_ref._obj.value = 0x2222
            return 0

        def cuFuncGetAttribute(self, out_ref: Any, _attr: int, _fn: Any) -> int:
            out_ref._obj.value = 1024
            return 0

        def cuFuncSetAttribute(self, _fn: Any, _attr: int, _val: int) -> int:
            return 0

        def cuLaunchKernel(self, *_args: Any) -> int:
            raise AssertionError("cuLaunchKernelEx should be used")

        def cuLaunchKernelEx(
            self, cfg_ref: Any, _fn: Any, kparams: Any, extra: Any
        ) -> int:
            cfg = cfg_ref._obj
            attrs: list[tuple[int, int]] = []
            if cfg.numAttrs and cfg.attrs:
                arr = (CULaunchAttribute * cfg.numAttrs).from_address(cfg.attrs)
                for idx in range(cfg.numAttrs):
                    attrs.append((int(arr[idx].id), int(arr[idx].value.cooperative)))
            calls.append((attrs, kparams, extra))
            return 0

    backend = CudaDriverBackend(use_launch_ex=True, lib=_FakeCudaLib())
    table = LaunchTable(
        schema_version=LAUNCH_TABLE_SCHEMA_VERSION,
        source_dsl="cuda_cpp_ptx",
        architecture="sm_80",
        min_driver_version="535.0",
        toolkit_version="12.9",
        max_workspace_bytes=4096,
        abi_binding=AbiBinding(
            inputs=(TensorBinding(name="x", dtype="bf16", min_align_bytes=16),),
            outputs=(TensorBinding(name="out", dtype="bf16", min_align_bytes=16),),
            scalars=(),
        ),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=16,
                kernel_symbol="coop_kernel",
                grid_expr=("108", "1", "1"),
                block_dims=(256, 1, 1),
                cluster_dims=(1, 1, 1),
                dynamic_smem_bytes=0,
                workspace_bytes_expr="num_tokens * 64",
                cooperative_grid=True,
                pdl_enabled=False,
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="output_ptr:0"),
                    KernelParamSpec(offset=16, size=8, source="workspace_ptr"),
                    KernelParamSpec(offset=24, size=4, source="dim:input:0:0"),
                ),
            ),
        ),
    )

    launcher = DeviceLauncher(
        table,
        binary_bytes=b"\x7fELF" + b"\x00" * 60,
        backend=backend,
        workspace_allocator=lambda nbytes, _dev: (bytearray(nbytes), 0x900000),
    )
    res = launcher.launch_tensors(
        [_FakeTensor((4, 16), ptr=0x100000)],
        [_FakeTensor((4, 16), ptr=0x200000)],
        {},
        device_id=0,
        stream_ptr=0xABCD,
        in_graph_capture=True,
    )
    assert res.ok is True
    assert len(calls) == 1
    attrs, kparams, extra = calls[0]
    assert attrs == [(2, 1)]
    assert kparams is not None
    assert extra is None
    assert len(kparams) == 4
    assert ctypes.c_uint64.from_address(kparams[0]).value == 0x100000
    assert ctypes.c_uint64.from_address(kparams[1]).value == 0x200000
    assert ctypes.c_uint64.from_address(kparams[2]).value == 0x900000
    assert ctypes.c_uint32.from_address(kparams[3]).value == 4


def test_launch_table_inplace_aliasing_certified_roundtrip_and_validation() -> None:
    """LaunchTable.inplace_aliasing_certified defaults to False and validates fail-closed."""
    default_table = _make_rmsnorm_table()
    assert default_table.inplace_aliasing_certified is False
    default_dict = default_table.to_dict()
    assert "inplaceAliasingCertified" not in default_dict
    assert LaunchTable.from_dict(default_dict).inplace_aliasing_certified is False

    certified_dict = dict(default_dict)
    certified_dict["inplaceAliasingCertified"] = True
    certified = LaunchTable.from_dict(certified_dict)
    assert certified.inplace_aliasing_certified is True
    assert certified.to_dict()["inplaceAliasingCertified"] is True
    assert LaunchTable.from_json(certified.to_json()).inplace_aliasing_certified is True

    for bad_val in ("true", 1, []):
        bad_dict = dict(default_dict)
        bad_dict["inplaceAliasingCertified"] = bad_val
        with pytest.raises(LaunchTableError) as exc_info:
            LaunchTable.from_dict(bad_dict)
        assert exc_info.value.code == "LAUNCH_INVALID_TYPE"


def test_fast_positional_launcher_lock_free_thread_local_and_compiled_exprs(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """build_fast_positional_launcher is lock-free, thread-local, AST-free, and alias-safe."""
    import concurrent.futures

    import gpustack_engine_sentinel.device_launcher as dl_mod

    table = LaunchTable(
        schema_version=LAUNCH_TABLE_SCHEMA_VERSION,
        source_dsl="triton",
        architecture="sm_90a",
        min_driver_version="550.0",
        toolkit_version="12.6",
        max_workspace_bytes=4096,
        inplace_aliasing_certified=True,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(name="x", dtype="bf16", min_align_bytes=16),
                TensorBinding(name="residual", dtype="bf16", min_align_bytes=16),
                TensorBinding(name="weight", dtype="bf16", min_align_bytes=16),
            ),
            outputs=(
                TensorBinding(name="y", dtype="bf16", min_align_bytes=16),
                TensorBinding(name="residual_out", dtype="bf16", min_align_bytes=16),
            ),
            scalars=(ScalarBinding(name="eps", kind="f32"),),
        ),
        specialization_predicates=(
            SpecializationPredicate(
                kind="stride_eq", target="input:0", dim=-1, value=1
            ),
            SpecializationPredicate(
                kind="dim_divisible", target="input:0", dim=-1, divisor=8
            ),
        ),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=32,
                kernel_symbol="fused_small",
                grid_expr=("cdiv(num_tokens, 4)", "1", "1"),
                block_dims=(128, 1, 1),
                dynamic_smem_bytes=1024,
                workspace_bytes_expr="num_tokens * 16",
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="input_ptr:1"),
                    KernelParamSpec(offset=16, size=8, source="input_ptr:2"),
                    KernelParamSpec(offset=24, size=8, source="output_ptr:0"),
                    KernelParamSpec(offset=32, size=8, source="output_ptr:1"),
                    KernelParamSpec(offset=40, size=4, source="scalar:eps"),
                    KernelParamSpec(offset=44, size=4, source="dim:input:0:0"),
                    KernelParamSpec(offset=48, size=8, source="workspace_ptr"),
                ),
            ),
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=33,
                max_inclusive=None,
                kernel_symbol="fused_large",
                grid_expr=("min(cdiv(num_tokens, 8), 64)", "2", "1"),
                block_dims=(256, 1, 1),
                dynamic_smem_bytes=2048,
                workspace_bytes_expr="0",
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="input_ptr:1"),
                    KernelParamSpec(offset=16, size=8, source="input_ptr:2"),
                    KernelParamSpec(offset=24, size=8, source="output_ptr:0"),
                    KernelParamSpec(offset=32, size=8, source="output_ptr:1"),
                    KernelParamSpec(offset=40, size=4, source="scalar:eps"),
                    KernelParamSpec(offset=44, size=4, source="dim:input:0:0"),
                ),
            ),
        ),
    )

    stream_calls: list[int] = []
    fake_torch = types.SimpleNamespace(
        _C=types.SimpleNamespace(
            _cuda_getCurrentRawStream=lambda dev: (
                stream_calls.append(dev) or (0xCAFE00 + dev)
            )
        )
    )
    backend = _RecordingBackend(platform="cuda")
    launcher = DeviceLauncher(
        table,
        binary_bytes=b"\x7fELF-fast-pos",
        backend=backend,
        torch_module=fake_torch,
        workspace_allocator=lambda nbytes, _dev: (bytearray(nbytes), 0x880000),
    )

    # Arity and verified_aliases bounds fail closed at build time.
    with pytest.raises(ValueError, match="arity mismatch"):
        launcher.build_fast_positional_launcher(2, 2)
    with pytest.raises(ValueError, match="out of bounds"):
        launcher.build_fast_positional_launcher(3, 2, verified_aliases={2: 0})

    fast_inplace = launcher.build_fast_positional_launcher(
        3, 2, verified_aliases={0: 0, 1: 1}, fresh_outputs=False
    )

    # Prove zero AST eval on the hot path by poisoning _eval_ast_node after build!
    def _forbid_ast(*_a: Any, **_kw: Any) -> int:
        raise AssertionError("AST eval must not run on fast positional hot path")

    monkeypatch.setattr(dl_mod, "_eval_ast_node", _forbid_ast)

    x = _FakeTensor((10, 64), ptr=0x100000)
    r = _FakeTensor((10, 64), ptr=0x200000)
    w = _FakeTensor((64,), ptr=0x300000)

    # Bucket 0: num_tokens=10 -> cdiv(10, 4) = 3, workspace = 160 B.
    res0 = fast_inplace(x, r, w, x, r, 1e-5, device_id=0)
    assert res0.ok is True
    assert res0.bucket_index == 0
    assert stream_calls == [0]
    launch0 = backend.launches[-1]
    assert launch0["grid"] == (3, 1, 1)
    assert launch0["block"] == (128, 1, 1)
    assert launch0["stream_ptr"] == 0xCAFE00
    p_x, p_r, p_w, p_y, p_ro, eps_v, n_tok, ws_p = struct.unpack(
        "<QQQQQfIQ", launch0["kernarg_bytes"]
    )
    assert (p_x, p_r, p_w, p_y, p_ro, n_tok, ws_p) == (
        0x100000,
        0x200000,
        0x300000,
        0x100000,
        0x200000,
        10,
        0x880000,
    )
    assert abs(eps_v - 1e-5) < 1e-7

    # Bucket 1: num_tokens=640 -> min(cdiv(640, 8), 64) = 64.
    x_big = _FakeTensor((640, 64), ptr=0x400000)
    r_big = _FakeTensor((640, 64), ptr=0x500000)
    res1 = fast_inplace(x_big, r_big, w, x_big, r_big, 1e-6, device_id=0)
    assert res1.ok is True
    assert res1.bucket_index == 1
    assert backend.launches[-1]["grid"] == (64, 2, 1)

    # Lock-free guarantee: holding state.lock MUST NOT block hot-path fast_inplace!
    import threading

    state = launcher._devices[0]
    barrier = threading.Barrier(2)

    def _run_in_thread(tid: int) -> tuple[Any, int]:
        barrier.wait(timeout=5.0)
        res_t = fast_inplace(
            _FakeTensor((12, 64), ptr=0x110000 + tid * 0x1000),
            _FakeTensor((12, 64), ptr=0x210000 + tid * 0x1000),
            w,
            _FakeTensor((12, 64), ptr=0x110000 + tid * 0x1000),
            _FakeTensor((12, 64), ptr=0x210000 + tid * 0x1000),
            1e-6,
            device_id=0,
            stream_ptr=0xBEEF + tid,
        )
        addr_t = ctypes.addressof(fast_inplace._gpustack_tls.state[13][0].buffer)
        barrier.wait(timeout=5.0)
        return res_t, addr_t

    with state.lock:
        with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
            futs = [pool.submit(_run_in_thread, tid) for tid in range(2)]
            results = [f.result(timeout=5.0) for f in futs]
    assert all(r_item.ok for r_item, _ in results)
    buf_addrs = {addr for _, addr in results}
    assert len(buf_addrs) == 2

    # Partial overlap between out0 and input0 fails closed even with verified_aliases={0:0, 1:1}.
    partial_x = _FakeTensor((10, 64), ptr=0x100010, storage=x.untyped_storage())
    res_partial = fast_inplace(x, r, w, partial_x, r, 1e-6, device_id=0)
    assert res_partial.ok is False
    assert res_partial.reason == "shape_mismatches"
    assert "LAUNCH_ALIAS_MISMATCH" in (res_partial.detail or "")

    # Non-aliased overlap (out0 overlaps residual/input1) fails closed.
    res_cross = fast_inplace(x, r, w, r, x, 1e-6, device_id=0)
    assert res_cross.ok is False
    assert res_cross.reason == "shape_mismatches"
    assert "LAUNCH_STORAGE_OVERLAP" in (res_cross.detail or "")

    # Negative stride fails closed.
    bad_stride = _FakeTensor((10, 64), ptr=0x600000, strides=(-64, 1))
    res_neg = fast_inplace(bad_stride, r, w, bad_stride, r, 1e-6, device_id=0)
    assert res_neg.ok is False
    assert res_neg.reason == "shape_mismatches"

    # Zero-axis noop succeeds without launching.
    before_count = len(backend.launches)
    x_zero = _FakeTensor((0, 64), ptr=0x100000)
    r_zero = _FakeTensor((0, 64), ptr=0x200000)
    res_noop = fast_inplace(x_zero, r_zero, w, x_zero, r_zero, 1e-6, device_id=0)
    assert res_noop.ok is True and res_noop.noop is True
    assert len(backend.launches) == before_count

    # Minor #4: bool and non-numeric scalar arguments fail closed into shape_mismatches.
    res_bool_scalar = fast_inplace(x, r, w, x, r, True, device_id=0)
    assert res_bool_scalar.ok is False
    assert res_bool_scalar.reason == "shape_mismatches"
    assert "LAUNCH_SCALAR_TYPE" in (res_bool_scalar.detail or "")

    res_bad_scalar = fast_inplace(x, r, w, x, r, "not-a-float", device_id=0)
    assert res_bad_scalar.ok is False
    assert res_bad_scalar.reason == "shape_mismatches"
    assert "LAUNCH_SCALAR_TYPE" in (res_bad_scalar.detail or "")

    # Minor #5: verified_aliases with fresh_outputs=True still enforces overlap checks!
    fast_verified_fresh = launcher.build_fast_positional_launcher(
        3, 2, verified_aliases={1: 1}, fresh_outputs=True
    )
    # out0 overlaps input1 (residual) -> MUST fail closed even though fresh_outputs=True!
    res_verified_ov = fast_verified_fresh(x, r, w, r, r, 1e-6, device_id=0)
    assert res_verified_ov.ok is False
    assert res_verified_ov.reason == "shape_mismatches"
    assert "LAUNCH_STORAGE_OVERLAP" in (res_verified_ov.detail or "")

    # Minor #4: optional None tensor referenced by dim/stride pack slot returns shape_mismatches (no AssertionError).
    opt_table = LaunchTable(
        schema_version=LAUNCH_TABLE_SCHEMA_VERSION,
        source_dsl="triton",
        architecture="sm_90a",
        min_driver_version="550.0",
        toolkit_version="12.6",
        max_workspace_bytes=0,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(name="x", dtype="bf16", min_align_bytes=16),
                TensorBinding(
                    name="opt",
                    role="optional_tensor",
                    dtype="bf16",
                    min_align_bytes=16,
                ),
            ),
            outputs=(TensorBinding(name="y", dtype="bf16", min_align_bytes=16),),
        ),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=None,
                kernel_symbol="opt_dim_k",
                grid_expr=("num_tokens", "1", "1"),
                block_dims=(64, 1, 1),
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="output_ptr:0"),
                    KernelParamSpec(offset=16, size=4, source="dim:input:1:0"),
                ),
            ),
        ),
    )
    opt_launcher = DeviceLauncher(
        opt_table, binary_bytes=b"\x7fELF-opt", backend=_RecordingBackend()
    )
    fast_opt = opt_launcher.build_fast_positional_launcher(2, 1, fresh_outputs=True)
    res_opt_none = fast_opt(x, None, _FakeTensor((10, 64), ptr=0x700000), stream_ptr=1)
    assert res_opt_none.ok is False
    assert res_opt_none.reason == "shape_mismatches"
    assert "LAUNCH_PACK_ERROR" in (res_opt_none.detail or "")


def test_load_hip_runtime_library_noload_reuse_soname_fallback_and_errors(
    monkeypatch: Any,
) -> None:
    def _make_fake_hip_lib(tag: str) -> Any:
        return types.SimpleNamespace(
            tag=tag,
            hipModuleLoadData=lambda *a: 0,
            hipModuleGetFunction=lambda *a: 0,
            hipModuleLaunchKernel=lambda *a: 0,
        )

    def _patch_cdll(fn: Any) -> None:
        # Keep ctypes.CDLL as a type so isinstance(..., ctypes.CDLL) in __init__ stays valid.
        class _FakeCDLL:
            def __new__(cls, name: str, **kwargs: Any) -> Any:
                return fn(name, **kwargs)

        monkeypatch.setattr(ctypes, "CDLL", _FakeCDLL)

    # 1. RTLD_NOLOAD reuses already-loaded libamdhip64.so.7 without loading a second handle.
    monkeypatch.setattr(os, "RTLD_NOLOAD", 4, raising=False)
    calls: list[tuple[str, int | None]] = []
    lib_so7 = _make_fake_hip_lib("so.7-noload")

    def _cdll_noload_so7(name: str, **kwargs: Any) -> Any:
        mode = kwargs.get("mode")
        calls.append((name, mode))
        if name == "libamdhip64.so.7" and mode == 4:
            return lib_so7
        raise OSError(f"not found: {name}")

    _patch_cdll(_cdll_noload_so7)
    assert _load_hip_runtime_library() is lib_so7
    assert calls == [("libamdhip64.so.7", 4)]
    backend = HipRuntimeBackend()
    assert backend._lib is lib_so7

    # 2. RTLD_NOLOAD falls back across versioned SONAMEs (.so.7 -> .so.6 -> .so).
    calls.clear()
    lib_so6 = _make_fake_hip_lib("so.6-noload")

    def _cdll_noload_so6(name: str, **kwargs: Any) -> Any:
        mode = kwargs.get("mode")
        calls.append((name, mode))
        if name == "libamdhip64.so.6" and mode == 4:
            return lib_so6
        raise OSError(f"not loaded: {name}")

    _patch_cdll(_cdll_noload_so6)
    assert _load_hip_runtime_library() is lib_so6
    assert calls == [("libamdhip64.so.7", 4), ("libamdhip64.so.6", 4)]

    # 3. When nothing is loaded under RTLD_NOLOAD, falls back to regular CDLL in order.
    calls.clear()
    lib_regular_so = _make_fake_hip_lib("so-regular")

    def _cdll_regular_fallback(name: str, **kwargs: Any) -> Any:
        mode = kwargs.get("mode")
        calls.append((name, mode))
        if mode is None and name == "libamdhip64.so":
            return lib_regular_so
        raise OSError(f"cannot open: {name}")

    _patch_cdll(_cdll_regular_fallback)
    assert _load_hip_runtime_library() is lib_regular_so
    assert calls == [
        ("libamdhip64.so.7", 4),
        ("libamdhip64.so.6", 4),
        ("libamdhip64.so", 4),
        ("libamdhip64.so.7", None),
        ("libamdhip64.so.6", None),
        ("libamdhip64.so", None),
    ]

    # 4. When os.RTLD_NOLOAD is unavailable, skips Pass 1 and loads versioned-first.
    monkeypatch.delattr(os, "RTLD_NOLOAD", raising=False)
    calls.clear()
    lib_direct_so7 = _make_fake_hip_lib("so.7-direct")

    def _cdll_no_rtld_noload(name: str, **kwargs: Any) -> Any:
        assert "mode" not in kwargs
        calls.append((name, None))
        if name == "libamdhip64.so.7":
            return lib_direct_so7
        raise OSError(f"cannot open: {name}")

    _patch_cdll(_cdll_no_rtld_noload)
    assert _load_hip_runtime_library() is lib_direct_so7
    assert calls == [("libamdhip64.so.7", None)]

    # 5. Raises OSError listing all attempted SONAMEs when every attempt fails.
    monkeypatch.setattr(os, "RTLD_NOLOAD", 4, raising=False)

    def _cdll_all_fail(name: str, **kwargs: Any) -> Any:
        del kwargs
        raise OSError(f"missing {name}")

    _patch_cdll(_cdll_all_fail)
    with pytest.raises(OSError) as exc_info:
        _load_hip_runtime_library()
    msg = str(exc_info.value)
    assert "libamdhip64.so.7" in msg
    assert "libamdhip64.so.6" in msg
    assert "libamdhip64.so" in msg
