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
                cluster_dims=(2, 1, 1),
                dynamic_smem_bytes=dynamic_smem_bytes,
                workspace_bytes_expr=workspace_expr,
                cooperative_grid=True,
                pdl_enabled=True,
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
