"""Unit tests for kernel_loader RoPE 2D/3D views (Bug #7) and fused_add_rmsnorm residual aliasing (Bug #8)."""

from __future__ import annotations

import ctypes
import inspect
import struct
from pathlib import Path
from types import SimpleNamespace
from typing import Any

import pytest

from gpustack_engine_sentinel.device_launcher import (
    AbiBinding,
    KernelParamSpec,
    LaunchBucket,
    LaunchTable,
    ScalarBinding,
    TensorBinding,
)
from gpustack_engine_sentinel.kernel_loader import (
    _COMPILED_FALLBACK,
    DeviceAotKernelOverride,
    LoadedKernelOverride,
    _adapt_and_call_override,
    _allocate_device_aot_output,
    _build_core_compiled_dispatcher,
    _make_forged_method_wrapper,
    _register_core_family_custom_op,
    _to_rope_3d_view,
    get_process_kernel_registry,
)


class _ViewableTensor:
    """Minimal pure-Python tensor supporting zero-copy strided 2D qkv.split views and 3D unflatten."""

    _next_ptr = 0x100000

    def __init__(
        self,
        storage: list[float],
        shape: tuple[int, ...],
        strides: tuple[int, ...],
        *,
        offset: int = 0,
        dtype: str = "bfloat16",
        device: str = "cuda:0",
        base_ptr: int | None = None,
    ) -> None:
        self._storage = storage
        self.shape = shape
        self._strides = strides
        self._offset = offset
        self.ndim = len(shape)
        self.dtype = dtype
        self.device = device
        self._version = 1
        self.copy_calls = 0
        if base_ptr is None:
            cls = type(self)
            base_ptr = cls._next_ptr
            cls._next_ptr += max(4096, len(storage) * 4)
        self._base_ptr = base_ptr

    @classmethod
    def from_flat(
        cls,
        values: list[float],
        shape: tuple[int, ...],
        *,
        dtype: str = "bfloat16",
        device: str = "cuda:0",
    ) -> _ViewableTensor:
        strides: list[int] = [1] * len(shape)
        for i in range(len(shape) - 2, -1, -1):
            strides[i] = strides[i + 1] * shape[i + 1]
        return cls(
            list(values),
            shape,
            tuple(strides),
            dtype=dtype,
            device=device,
        )

    def stride(self) -> tuple[int, ...]:
        return self._strides

    def element_size(self) -> int:
        return 2

    def data_ptr(self) -> int:
        return self._base_ptr + self._offset * self.element_size()

    def is_contiguous(self) -> bool:
        expected = 1
        for dim, st in zip(reversed(self.shape), reversed(self._strides), strict=True):
            if dim > 1 and st != expected:
                return False
            expected *= dim
        return True

    def clone(self) -> _ViewableTensor:
        return _ViewableTensor.from_flat(
            self.to_flat(), self.shape, dtype=self.dtype, device=self.device
        )

    def _index_flat(self, idx: tuple[int, ...]) -> int:
        pos = self._offset
        for i, st in zip(idx, self._strides, strict=True):
            pos += i * st
        return pos

    def _iter_indices(self) -> list[tuple[int, ...]]:
        if not self.shape:
            return [()]
        out: list[tuple[int, ...]] = [()]
        for dim in self.shape:
            out = [(*prefix, i) for prefix in out for i in range(dim)]
        return out

    def to_flat(self) -> list[float]:
        return [self._storage[self._index_flat(idx)] for idx in self._iter_indices()]

    def write_flat(self, values: list[float]) -> None:
        indices = self._iter_indices()
        assert len(values) == len(indices)
        for idx, val in zip(indices, values, strict=True):
            self._storage[self._index_flat(idx)] = val

    def copy_(self, other: _ViewableTensor) -> _ViewableTensor:
        self.copy_calls += 1
        self.write_flat(other.to_flat())
        return self

    def unflatten(self, dim: int, sizes: tuple[int, int]) -> _ViewableTensor:
        assert dim in (-1, self.ndim - 1)
        assert self.ndim == 2
        d0, d1 = self.shape
        head_size = sizes[1]
        num_heads = d1 // head_size if sizes[0] == -1 else sizes[0]
        assert num_heads * head_size == d1
        assert self._strides[-1] == 1
        return _ViewableTensor(
            self._storage,
            (d0, num_heads, head_size),
            (self._strides[0], head_size, 1),
            offset=self._offset,
            dtype=self.dtype,
            device=self.device,
            base_ptr=self._base_ptr,
        )

    def view(self, *shape: int) -> _ViewableTensor:
        target = shape[0] if len(shape) == 1 and isinstance(shape[0], tuple) else shape
        if len(target) == 3 and self.ndim == 2:
            return self.unflatten(-1, (target[1], target[2]))
        if len(target) == 2 and self.ndim == 3:
            assert self.is_contiguous()
            return _ViewableTensor(
                self._storage,
                (target[0], target[1]),
                (target[1], 1),
                offset=self._offset,
                dtype=self.dtype,
                device=self.device,
                base_ptr=self._base_ptr,
            )
        raise RuntimeError(f"Unsupported view {self.shape} -> {target}")

    def reshape(self, shape: tuple[int, ...]) -> _ViewableTensor:
        return _ViewableTensor.from_flat(
            self.to_flat(), shape, dtype=self.dtype, device=self.device
        )

    def to(self, dtype: str) -> _ViewableTensor:
        return _ViewableTensor.from_flat(
            self.to_flat(), self.shape, dtype=dtype, device=self.device
        )

    def repeat(self, r0: int, r1: int) -> _ViewableTensor:
        assert self.ndim == 2 and r0 == 1
        rows, cols = self.shape
        flat = self.to_flat()
        out: list[float] = []
        for r in range(rows):
            row = flat[r * cols : (r + 1) * cols]
            out.extend(row * r1)
        return _ViewableTensor.from_flat(
            out, (rows, cols * r1), dtype=self.dtype, device=self.device
        )

    def __getitem__(self, idx: Any) -> _ViewableTensor:
        if isinstance(idx, tuple) and len(idx) == 2 and self.ndim == 2:
            rows_slice, cols_slice = idx
            rows, cols = self.shape
            flat = self.to_flat()
            row_indices = range(rows)[rows_slice]
            col_indices = range(cols)[cols_slice]
            out = [flat[r * cols + c] for r in row_indices for c in col_indices]
            return _ViewableTensor.from_flat(
                out,
                (len(row_indices), len(col_indices)),
                dtype=self.dtype,
                device=self.device,
            )
        if isinstance(idx, _ViewableTensor) and idx.ndim == 1 and self.ndim == 2:
            rows, cols = self.shape
            flat = self.to_flat()
            pos_list = [int(v) for v in idx.to_flat()]
            out: list[float] = []
            for p in pos_list:
                assert 0 <= p < rows
                out.extend(flat[p * cols : (p + 1) * cols])
            return _ViewableTensor.from_flat(
                out, (len(pos_list), cols), dtype=self.dtype, device=self.device
            )
        raise TypeError(f"Unsupported indexing {idx!r}")


def _make_non_contiguous_qkv_split(
    num_tokens: int,
    num_q_heads: int,
    num_kv_heads: int,
    head_size: int,
) -> tuple[_ViewableTensor, _ViewableTensor, _ViewableTensor]:
    """Build non-contiguous 2D (T, H*D) query/key views sliced from a packed QKV buffer."""
    q_dim = num_q_heads * head_size
    k_dim = num_kv_heads * head_size
    v_dim = k_dim
    total_dim = q_dim + k_dim + v_dim
    qkv = _ViewableTensor.from_flat(
        [float(i + 1) for i in range(num_tokens * total_dim)],
        (num_tokens, total_dim),
    )
    q_2d = _ViewableTensor(
        qkv._storage,
        (num_tokens, q_dim),
        (total_dim, 1),
        offset=0,
        dtype=qkv.dtype,
        device=qkv.device,
        base_ptr=qkv._base_ptr,
    )
    k_2d = _ViewableTensor(
        qkv._storage,
        (num_tokens, k_dim),
        (total_dim, 1),
        offset=q_dim,
        dtype=qkv.dtype,
        device=qkv.device,
        base_ptr=qkv._base_ptr,
    )
    assert not q_2d.is_contiguous()
    assert not k_2d.is_contiguous()
    return qkv, q_2d, k_2d


class _FakeRotaryEmbedding:
    def __init__(self, head_size: int = 4, max_pos: int = 8) -> None:
        self.head_size = head_size
        self.rotary_dim = head_size
        self.is_neox_style = True
        self.cos_sin_cache = _ViewableTensor.from_flat(
            [float(i + 1) * 0.25 for i in range(max_pos * head_size)],
            (max_pos, head_size),
            dtype="float32",
        )
        self.stock_calls = 0

    def forward(self, positions: Any, query: Any, key: Any) -> tuple[Any, Any]:
        self.stock_calls += 1
        return query, key


def test_rope_eager_2d_non_contiguous_and_3d_and_device_aot_dispatch(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Bug #7: eager RoPE accepts 2D non-contiguous qkv.split views, 3D views, and device_aot callables."""
    registry = get_process_kernel_registry()
    registry.reset()

    rope_key = "vllm/0.33/amd/gfx1101/rope_kv_append/aaaaaaaaaaaaaaaa"
    seen_shapes: list[tuple[tuple[int, ...], tuple[int, ...], tuple[int, ...]]] = []

    def _forged_rope(*args: Any, **kwargs: Any) -> tuple[Any, Any]:
        # Intentionally omit cos/sin from signature to mimic a DeviceAot wrapper.
        q_3d, k_3d, cos_full, sin_full = args[:4]
        seen_shapes.append((q_3d.shape, k_3d.shape, cos_full.shape))
        assert sin_full.shape == cos_full.shape
        q_3d.write_flat([v + 10.0 for v in q_3d.to_flat()])
        k_3d.write_flat([v + 20.0 for v in k_3d.to_flat()])
        return q_3d, k_3d

    _forged_rope._gpustack_device_aot_op_family = "rope_kv_append"  # type: ignore[attr-defined]
    _forged_rope.__forgevo_is_device_aot__ = True  # type: ignore[attr-defined]

    class _StubOverride(LoadedKernelOverride):
        def load_callable(self) -> Any:
            return _forged_rope

    override = _StubOverride(
        local_kernel_key=rope_key,
        op_family="rope_kv_append",
        definition="rope_def",
        library_path=Path("/nonexistent/rope.py"),
        entrypoint="run",
        const_axes={"head_dim": 4},
        dispatchable=True,
    )

    rope = _FakeRotaryEmbedding(head_size=4)
    wrapped = _make_forged_method_wrapper(
        _FakeRotaryEmbedding.forward,
        op_family="rope_kv_append",
        overrides=[override],
        is_static=False,
        target_name="vllm.model_executor.layers.rotary_embedding",
    )

    # 1. 2D non-contiguous slices from qkv.split (num_tokens=2, q_heads=4, kv_heads=2, head_size=4).
    _, q_2d, k_2d = _make_non_contiguous_qkv_split(
        num_tokens=2, num_q_heads=4, num_kv_heads=2, head_size=4
    )
    orig_q_vals = q_2d.to_flat()
    orig_k_vals = k_2d.to_flat()
    positions = _ViewableTensor.from_flat([0.0, 3.0], (2,), dtype="int64")

    q_out_2d, k_out_2d = wrapped(rope, positions, q_2d, k_2d)
    assert q_out_2d is q_2d
    assert k_out_2d is k_2d
    assert q_out_2d.shape == (2, 16)
    assert k_out_2d.shape == (2, 8)
    assert q_2d.to_flat() == [v + 10.0 for v in orig_q_vals]
    assert k_2d.to_flat() == [v + 20.0 for v in orig_k_vals]
    assert rope.stock_calls == 0

    # 2. 3D contiguous views also continue to work identically.
    q_3d = _ViewableTensor.from_flat([float(i) for i in range(2 * 3 * 4)], (2, 3, 4))
    k_3d = _ViewableTensor.from_flat([float(i) for i in range(2 * 1 * 4)], (2, 1, 4))
    q_out_3d, k_out_3d = wrapped(rope, positions, q_3d, k_3d)
    assert q_out_3d.shape == (2, 3, 4)
    assert k_out_3d.shape == (2, 1, 4)
    assert seen_shapes == [
        ((2, 4, 4), (2, 2, 4), (2, 4)),
        ((2, 3, 4), (2, 1, 4), (2, 4)),
    ]

    stats = registry.status.dispatch_stats[rope_key].to_dict()
    assert stats["applicable_invocations"] == 2
    assert stats["eager_hits"] == 2

    # 3. Out-of-place eager override reshapes returned 3D outputs back to original 2D shapes.
    def _out_of_place_rope(q: Any, k: Any, cos: Any, sin: Any) -> tuple[Any, Any]:
        del cos, sin
        return (
            _ViewableTensor.from_flat([v * 2.0 for v in q.to_flat()], q.shape),
            _ViewableTensor.from_flat([v * 3.0 for v in k.to_flat()], k.shape),
        )

    _, q2, k2 = _make_non_contiguous_qkv_split(2, 2, 1, 4)
    ok, res = _adapt_and_call_override(
        _out_of_place_rope,
        inspect.signature(_out_of_place_rope),
        "rope_kv_append",
        rope,
        (positions, q2, k2),
        {},
    )
    assert ok is True
    assert res[0].shape == q2.shape == (2, 8)
    assert res[1].shape == k2.shape == (2, 4)

    # 4. Invalid 2D shape (last dim not divisible by head_size) falls back cleanly.
    bad_q = _ViewableTensor.from_flat([0.0] * 10, (2, 5))
    bad_k = _ViewableTensor.from_flat([0.0] * 8, (2, 4))
    ok_bad, _ = _adapt_and_call_override(
        _forged_rope,
        inspect.signature(_forged_rope),
        "rope_kv_append",
        rope,
        (positions, bad_q, bad_k),
        {},
    )
    assert ok_bad is False


def test_rope_compiled_2d_non_contiguous_and_3d_dispatch() -> None:
    """Bug #7: compiled _dispatch_rope handles 2D non-contiguous qkv.split views and 3D views."""
    registry = get_process_kernel_registry()
    registry.reset()

    rope_key = "vllm/0.33/amd/gfx1101/rope_kv_append/bbbbbbbbbbbbbbbb"
    override = LoadedKernelOverride(
        local_kernel_key=rope_key,
        op_family="rope_kv_append",
        definition="rope_def",
        library_path=Path("/nonexistent/rope.py"),
        entrypoint="run",
        const_axes={"head_dim": 4},
        dispatchable=True,
    )

    recorded_3d: list[tuple[tuple[int, ...], tuple[int, ...]]] = []

    def _invoke_forged(call_args: tuple[Any, ...]) -> tuple[bool, Any]:
        q_3d, k_3d, _cos, _sin = call_args
        recorded_3d.append((q_3d.shape, k_3d.shape))
        out_q = _ViewableTensor.from_flat(
            [v + 100.0 for v in q_3d.to_flat()], q_3d.shape
        )
        out_k = _ViewableTensor.from_flat(
            [v + 200.0 for v in k_3d.to_flat()], k_3d.shape
        )
        registry.record_execution_hit(rope_key, compiled=True)
        return True, (out_q, out_k)

    def _fake_custom_op(
        _qualname: str,
        impl_fn: Any,
        *,
        mutates_args: tuple[str, ...],
        schema: str,
    ) -> Any:
        assert mutates_args == ("q", "k")
        assert "Tensor(a!) q" in schema
        impl_fn.register_fake = lambda _fn: None
        return impl_fn

    fake_torch = SimpleNamespace(cat=None)
    custom_op = _register_core_family_custom_op(
        "rope_kv_append",
        "gpustack_forged::rope_kv_append_test",
        _fake_custom_op,
        _invoke_forged,
        fake_torch,
    )
    assert custom_op is not None

    dispatcher = _build_core_compiled_dispatcher(
        "rope_kv_append", ((override, custom_op),)
    )
    assert dispatcher is not None

    rope = _FakeRotaryEmbedding(head_size=4)
    positions = _ViewableTensor.from_flat([1.0, 2.0], (2,), dtype="int64")

    # 1. 2D non-contiguous qkv.split views are mutated in-place through zero-copy 3D views.
    _, q_2d, k_2d = _make_non_contiguous_qkv_split(
        num_tokens=2, num_q_heads=4, num_kv_heads=2, head_size=4
    )
    orig_q = q_2d.to_flat()
    orig_k = k_2d.to_flat()
    ret_q_2d, ret_k_2d = dispatcher(rope, (positions, q_2d, k_2d), {})
    assert ret_q_2d is q_2d
    assert ret_k_2d is k_2d
    assert q_2d.to_flat() == [v + 100.0 for v in orig_q]
    assert k_2d.to_flat() == [v + 200.0 for v in orig_k]

    # 2. 3D views also mutate in-place cleanly.
    q_3d = _ViewableTensor.from_flat([float(i) for i in range(2 * 2 * 4)], (2, 2, 4))
    k_3d = _ViewableTensor.from_flat([float(i) for i in range(2 * 1 * 4)], (2, 1, 4))
    ret_q_3d, ret_k_3d = dispatcher(rope, (positions, q_3d, k_3d), {})
    assert ret_q_3d is q_3d
    assert ret_k_3d is k_3d
    assert recorded_3d == [
        ((2, 4, 4), (2, 2, 4)),
        ((2, 2, 4), (2, 1, 4)),
    ]

    stats = registry.status.dispatch_stats[rope_key].to_dict()
    assert stats["applicable_invocations"] == 2
    assert stats["compiled_hits"] == 2


def _make_fused_add_launch_table() -> LaunchTable:
    return LaunchTable(
        schema_version="gpustack-kernel-launch/v1",
        source_dsl="triton",
        architecture="sm_89",
        min_driver_version="550.0",
        toolkit_version="12.9",
        max_workspace_bytes=0,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(name="x", dtype="bf16", min_align_bytes=16),
                TensorBinding(name="residual", dtype="bf16", min_align_bytes=16),
                TensorBinding(name="weight", dtype="bf16", min_align_bytes=16),
            ),
            outputs=(
                TensorBinding(name="out", dtype="bf16", min_align_bytes=16),
                TensorBinding(name="residual_out", dtype="bf16", min_align_bytes=16),
            ),
            scalars=(ScalarBinding(name="eps", kind="f32"),),
        ),
        specialization_predicates=(),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=4096,
                kernel_symbol="fused_add_rmsnorm_kernel",
                grid_expr=("num_tokens", "1", "1"),
                block_dims=(128, 1, 1),
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="input_ptr:1"),
                    KernelParamSpec(offset=16, size=8, source="input_ptr:2"),
                    KernelParamSpec(offset=24, size=8, source="output_ptr:0"),
                    KernelParamSpec(offset=32, size=8, source="output_ptr:1"),
                    KernelParamSpec(offset=40, size=4, source="scalar:eps"),
                ),
            ),
        ),
    )


def _make_fake_torch_for_aot() -> Any:
    def _empty(
        shape: tuple[int, ...], device: str = "cuda:0", dtype: Any = "bfloat16"
    ) -> _ViewableTensor:
        size = 1
        for d in shape:
            size *= d
        return _ViewableTensor.from_flat(
            [0.0] * size, shape, dtype=str(dtype), device=device
        )

    def _equal(a: _ViewableTensor, b: _ViewableTensor) -> bool:
        return a.shape == b.shape and a.to_flat() == b.to_flat()

    return SimpleNamespace(
        bfloat16="bfloat16",
        float16="float16",
        float32="float32",
        uint8=None,
        empty=_empty,
        equal=_equal,
        cuda=SimpleNamespace(is_current_stream_capturing=lambda: False),
    )


class _SimFusedAddBackend:
    """Simulated GPU backend writing outputs via pointer lookup to test alias safety & fallback."""

    platform = "cuda"

    def __init__(self, *, corrupt_when_aliased: bool = False) -> None:
        self.corrupt_when_aliased = corrupt_when_aliased
        self.ptr_to_tensor: dict[int, _ViewableTensor] = {}
        self.launch_count = 0

    def register(self, t: _ViewableTensor) -> None:
        self.ptr_to_tensor[t.data_ptr()] = t

    def module_load_data(self, _binary_bytes: bytes) -> tuple[int, int]:
        return 0, 101

    def module_get_function(self, _mod: int, _sym: str) -> tuple[int, int]:
        return 0, 202

    def materialize_function(self, _func: int) -> int:
        return 0

    def set_max_dynamic_smem(self, _func: int, _smem: int) -> int:
        return 0

    def encode_tma_descriptor(self, **_kwargs: Any) -> tuple[int, bytes]:
        return 1, b""

    def launch_prepacked(
        self,
        _func: int,
        _gx: int,
        _gy: int,
        _gz: int,
        _bx: int,
        _by: int,
        _bz: int,
        _smem: int,
        _stream: int,
        extra: Any,
        _cuda_config: Any,
        **_kwargs: Any,
    ) -> int:
        self.launch_count += 1
        # Unpack the 5 input/output uint64 device pointers from CU_LAUNCH_PARAM_BUFFER_POINTER.
        raw_buf = ctypes.string_at(int(extra[1]), 40)
        ptrs = struct.unpack_from("<5Q", raw_buf, 0)
        x_t = self.ptr_to_tensor[ptrs[0]]
        res_t = self.ptr_to_tensor[ptrs[1]]
        out_t = self.ptr_to_tensor[ptrs[3]]
        res_out_t = self.ptr_to_tensor[ptrs[4]]

        x_vals = x_t.to_flat()
        r_vals = res_t.to_flat()
        summed = [xv + rv for xv, rv in zip(x_vals, r_vals, strict=True)]
        res_out_t.write_flat(summed)
        if self.corrupt_when_aliased and ptrs[4] == ptrs[1]:
            # Simulate a multi-pass kernel that re-reads residual after overwriting residual_out.
            r_after = res_t.to_flat()
            out_t.write_flat([sv + ra for sv, ra in zip(summed, r_after, strict=True)])
        else:
            out_t.write_flat([sv * 0.5 for sv in summed])
        return 0


def test_fused_add_rmsnorm_device_aot_zero_copy_residual_alias_and_fallback(
    tmp_path: Path,
) -> None:
    """Bug #8: verified alias-safe fused_add_rmsnorm skips residual.copy_; unsafe kernel falls back."""
    bin_path = tmp_path / "fused_add.cubin"
    bin_path.write_bytes(b"\x7fELF" + b"\x00" * 60)
    lt = _make_fused_add_launch_table()
    fake_torch = _make_fake_torch_for_aot()

    # Track every allocated tensor by pointer so _SimFusedAddBackend can write outputs.
    def _run_scenario(*, corrupt_when_aliased: bool) -> None:
        backend = _SimFusedAddBackend(corrupt_when_aliased=corrupt_when_aliased)
        orig_empty = fake_torch.empty

        def _tracking_empty(
            shape: tuple[int, ...], device: str = "cuda:0", dtype: Any = "bfloat16"
        ) -> _ViewableTensor:
            t = orig_empty(shape, device=device, dtype=dtype)
            backend.register(t)
            return t

        orig_clone = _ViewableTensor.clone

        def _tracking_clone(self: _ViewableTensor) -> _ViewableTensor:
            t = orig_clone(self)
            backend.register(t)
            return t

        fake_torch_local = SimpleNamespace(
            bfloat16="bfloat16",
            float16="float16",
            float32="float32",
            uint8=None,
            empty=_tracking_empty,
            equal=fake_torch.equal,
            cuda=fake_torch.cuda,
        )
        old_clone = _ViewableTensor.clone
        _ViewableTensor.clone = _tracking_clone  # type: ignore[method-assign]
        try:
            ov = DeviceAotKernelOverride(
                local_kernel_key="vllm/0.34/nvidia/sm_89/fused_add_rmsnorm/cccccccccccccccc",
                op_family="fused_add_rmsnorm",
                definition="fused_add_def",
                library_path=bin_path,
                entrypoint="fused_add_rmsnorm_kernel",
                device_binary_path=bin_path,
                launch_table=lt,
                dispatchable=True,
            )
            fn = ov.load_callable(backend=backend, torch_module=fake_torch_local)

            def _make_inputs() -> tuple[
                _ViewableTensor, _ViewableTensor, _ViewableTensor
            ]:
                x = _ViewableTensor.from_flat([1.0, 2.0, 3.0, 4.0], (2, 2))
                res = _ViewableTensor.from_flat([10.0, 20.0, 30.0, 40.0], (2, 2))
                w = _ViewableTensor.from_flat([1.0, 1.0], (2,))
                for t in (x, res, w):
                    backend.register(t)
                return x, res, w

            # Wire through compiled _impl_fused_add_rms custom_op to observe residual.copy_ calls.
            def _fake_custom_op(
                _qualname: str,
                impl_fn: Any,
                *,
                mutates_args: tuple[str, ...],
                schema: str,
            ) -> Any:
                del mutates_args, schema
                impl_fn.register_fake = lambda _f: None
                return impl_fn

            custom_op = _register_core_family_custom_op(
                "fused_add_rmsnorm",
                f"gpustack_forged::fused_add_test_{corrupt_when_aliased}",
                _fake_custom_op,
                lambda call_args: (True, fn(*call_args)),
                fake_torch_local,
            )
            assert custom_op is not None

            x1, res1, w1 = _make_inputs()
            out1 = custom_op(x1, res1, w1, 1e-6)
            assert out1.to_flat() == [5.5, 11.0, 16.5, 22.0]
            assert res1.to_flat() == [11.0, 22.0, 33.0, 44.0]

            launches_after_first = backend.launch_count
            x2, res2, w2 = _make_inputs()
            out2 = custom_op(x2, res2, w2, 1e-6)
            assert out2.to_flat() == [5.5, 11.0, 16.5, 22.0]
            assert res2.to_flat() == [11.0, 22.0, 33.0, 44.0]
            # Second call NEVER re-runs the one-time probe (only 1 GPU launch).
            assert backend.launch_count == launches_after_first + 1

            if not corrupt_when_aliased:
                assert fn._gpustack_alias_residual_state == {(0, 0): True}  # type: ignore[attr-defined]
                assert res1.copy_calls == 0
                assert res2.copy_calls == 0
                # Also verify eager adapter skips residual.copy_ on alias-safe kernel.
                x3, res3, w3 = _make_inputs()
                norm_layer = SimpleNamespace(weight=w3, variance_epsilon=1e-6)
                ok3, (eo3, er3) = _adapt_and_call_override(
                    fn,
                    inspect.signature(fn),
                    "fused_add_rmsnorm",
                    norm_layer,
                    (x3, res3),
                    {},
                )
                assert ok3 is True
                assert er3 is res3
                assert res3.copy_calls == 0
                assert eo3.to_flat() == [5.5, 11.0, 16.5, 22.0]
            else:
                assert fn._gpustack_alias_residual_state == {(0, 0): False}  # type: ignore[attr-defined]
                assert res1.copy_calls == 1
                assert res2.copy_calls == 1
        finally:
            _ViewableTensor.clone = old_clone  # type: ignore[method-assign]

    _run_scenario(corrupt_when_aliased=False)
    _run_scenario(corrupt_when_aliased=True)


def test_fused_add_rmsnorm_alias_probe_is_per_bucket_and_skips_empty_tensors(
    tmp_path: Path,
) -> None:
    """PR #941 review: alias verification caches per (bucket_idx, dev_id) and skips 0-token probes."""
    bin_path = tmp_path / "fused_add_multi_bucket.cubin"
    bin_path.write_bytes(b"\x7fELF" + b"\x00" * 60)

    multi_bucket_lt = LaunchTable(
        schema_version="gpustack-kernel-launch/v1",
        source_dsl="triton",
        architecture="sm_89",
        min_driver_version="550.0",
        toolkit_version="12.9",
        max_workspace_bytes=0,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(name="x", dtype="bf16", min_align_bytes=16),
                TensorBinding(name="residual", dtype="bf16", min_align_bytes=16),
                TensorBinding(name="weight", dtype="bf16", min_align_bytes=16),
            ),
            outputs=(
                TensorBinding(name="out", dtype="bf16", min_align_bytes=16),
                TensorBinding(name="residual_out", dtype="bf16", min_align_bytes=16),
            ),
            scalars=(ScalarBinding(name="eps", kind="f32"),),
        ),
        specialization_predicates=(),
        buckets=(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=2,
                kernel_symbol="fused_add_decode",
                grid_expr=("num_tokens", "1", "1"),
                block_dims=(128, 1, 1),
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="input_ptr:1"),
                    KernelParamSpec(offset=16, size=8, source="input_ptr:2"),
                    KernelParamSpec(offset=24, size=8, source="output_ptr:0"),
                    KernelParamSpec(offset=32, size=8, source="output_ptr:1"),
                    KernelParamSpec(offset=40, size=4, source="scalar:eps"),
                ),
            ),
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=3,
                max_inclusive=16,
                kernel_symbol="fused_add_prefill",
                grid_expr=("num_tokens", "1", "1"),
                block_dims=(128, 1, 1),
                kernel_params=(
                    KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
                    KernelParamSpec(offset=8, size=8, source="input_ptr:1"),
                    KernelParamSpec(offset=16, size=8, source="input_ptr:2"),
                    KernelParamSpec(offset=24, size=8, source="output_ptr:0"),
                    KernelParamSpec(offset=32, size=8, source="output_ptr:1"),
                    KernelParamSpec(offset=40, size=4, source="scalar:eps"),
                ),
            ),
        ),
    )

    class _PerBucketBackend(_SimFusedAddBackend):
        def module_get_function(self, _mod: int, sym: str) -> tuple[int, int]:
            return 0, 201 if sym == "fused_add_decode" else 202

        def launch_prepacked(
            self,
            func: int,
            gx: int,
            gy: int,
            gz: int,
            bx: int,
            by: int,
            bz: int,
            smem: int,
            stream: int,
            extra: Any,
            cuda_config: Any,
            **kwargs: Any,
        ) -> int:
            # Bucket 0 (func=201) is alias-safe; bucket 1 (func=202) corrupts when aliased.
            self.corrupt_when_aliased = func == 202
            return super().launch_prepacked(
                func, gx, gy, gz, bx, by, bz, smem, stream, extra, cuda_config, **kwargs
            )

    backend = _PerBucketBackend()
    fake_torch = _make_fake_torch_for_aot()
    orig_empty = fake_torch.empty

    def _tracking_empty(
        shape: tuple[int, ...], device: str = "cuda:0", dtype: Any = "bfloat16"
    ) -> _ViewableTensor:
        t = orig_empty(shape, device=device, dtype=dtype)
        backend.register(t)
        return t

    orig_clone = _ViewableTensor.clone

    def _tracking_clone(self: _ViewableTensor) -> _ViewableTensor:
        t = orig_clone(self)
        backend.register(t)
        return t

    fake_torch_local = SimpleNamespace(
        bfloat16="bfloat16",
        float16="float16",
        float32="float32",
        uint8=None,
        empty=_tracking_empty,
        equal=fake_torch.equal,
        cuda=fake_torch.cuda,
    )
    _ViewableTensor.clone = _tracking_clone  # type: ignore[method-assign]
    try:
        ov = DeviceAotKernelOverride(
            local_kernel_key="vllm/0.34/nvidia/sm_89/fused_add_rmsnorm/dddddddddddddddd",
            op_family="fused_add_rmsnorm",
            definition="fused_add_def",
            library_path=bin_path,
            entrypoint="fused_add_decode",
            device_binary_path=bin_path,
            launch_table=multi_bucket_lt,
            dispatchable=True,
        )
        fn = ov.load_callable(backend=backend, torch_module=fake_torch_local)

        def _make_batch(
            n_tokens: int,
        ) -> tuple[_ViewableTensor, _ViewableTensor, _ViewableTensor]:
            x = _ViewableTensor.from_flat(
                [float(i + 1) for i in range(n_tokens * 2)], (n_tokens, 2)
            )
            res = _ViewableTensor.from_flat(
                [float((i + 1) * 10) for i in range(n_tokens * 2)], (n_tokens, 2)
            )
            w = _ViewableTensor.from_flat([1.0, 1.0], (2,))
            for t in (x, res, w):
                backend.register(t)
            return x, res, w

        # 1. Zero-token batch skips the probe completely (0 launches) and leaves cache clean.
        x0, r0, w0 = _make_batch(0)
        fn(x0, r0, w0, 1e-6)
        assert backend.launch_count == 0
        assert fn._gpustack_alias_residual_state == {}  # type: ignore[attr-defined]

        # 2. Bucket 0 (num_tokens=2) verifies safe -> aliased directly (r1_out is r1).
        x1, r1, w1 = _make_batch(2)
        out1, r1_out = fn(x1, r1, w1, 1e-6)
        assert r1_out is r1
        assert fn._gpustack_alias_residual_state == {(0, 0): True}  # type: ignore[attr-defined]
        assert out1.to_flat() == [5.5, 11.0, 16.5, 22.0]

        # 3. Bucket 1 (num_tokens=4) probes independently, detects alias corruption, falls back safely.
        x2, r2, w2 = _make_batch(4)
        out2, r2_out = fn(x2, r2, w2, 1e-6)
        assert r2_out is not r2
        assert fn._gpustack_alias_residual_state == {(0, 0): True, (1, 0): False}  # type: ignore[attr-defined]
        assert out2.to_flat() == [5.5, 11.0, 16.5, 22.0, 27.5, 33.0, 38.5, 44.0]
        assert r2_out.to_flat() == [11.0, 22.0, 33.0, 44.0, 55.0, 66.0, 77.0, 88.0]
    finally:
        _ViewableTensor.clone = orig_clone  # type: ignore[method-assign]


def test_allocate_device_aot_output_rope_gqa_uses_k_shape() -> None:
    """Bug #11: _allocate_device_aot_output allocates k_out with k.shape for GQA rope_kv_append."""
    fake_torch = _make_fake_torch_for_aot()
    q = _ViewableTensor.from_flat([0.0] * (2 * 32 * 128), (2, 32, 128))
    k = _ViewableTensor.from_flat([0.0] * (2 * 8 * 128), (2, 8, 128))

    q_out = _allocate_device_aot_output(
        "rope_kv_append",
        q,
        "bf16",
        scalars={},
        torch_mod=fake_torch,
        output_name="q_out",
        in_tensors=(q, k),
    )
    k_out = _allocate_device_aot_output(
        "rope_kv_append",
        q,
        "bf16",
        scalars={},
        torch_mod=fake_torch,
        output_name="k_out",
        in_tensors=(q, k),
    )
    assert q_out.shape == (2, 32, 128)
    assert k_out.shape == (2, 8, 128)


def test_rope_gqa_vs_mha_head_count_safety_compiled_and_eager() -> None:
    """Bug #11: MHA RoPE fails closed on GQA shapes while explicit GQA axes succeed (compiled & eager)."""
    registry = get_process_kernel_registry()
    registry.reset()

    rope = _FakeRotaryEmbedding(head_size=4)
    positions = _ViewableTensor.from_flat([0.0, 1.0], (2,), dtype="int64")
    q_3d = _ViewableTensor.from_flat([float(i) for i in range(2 * 4 * 4)], (2, 4, 4))
    k_3d = _ViewableTensor.from_flat([float(i) for i in range(2 * 2 * 4)], (2, 2, 4))
    _, q_2d, k_2d = _make_non_contiguous_qkv_split(
        num_tokens=2, num_q_heads=4, num_kv_heads=2, head_size=4
    )

    mha_key = "vllm/0.34/nvidia/sm_89/rope_kv_append/1111111111111111"
    gqa_key = "vllm/0.34/nvidia/sm_89/rope_kv_append/2222222222222222"

    mha_calls = [0]
    gqa_calls = [0]

    def _mha_op(q: Any, k: Any, cos: Any, sin: Any) -> None:
        del q, k, cos, sin
        mha_calls[0] += 1

    def _gqa_op(q: Any, k: Any, cos: Any, sin: Any) -> None:
        del q, k, cos, sin
        gqa_calls[0] += 1

    mha_ov = LoadedKernelOverride(
        local_kernel_key=mha_key,
        op_family="rope_kv_append",
        definition="rope_mha",
        library_path=Path("/nonexistent/mha.py"),
        entrypoint="run",
        const_axes={"num_heads_local": 4, "head_dim": 4},
        dispatchable=True,
    )
    gqa_ov = LoadedKernelOverride(
        local_kernel_key=gqa_key,
        op_family="rope_kv_append",
        definition="rope_gqa",
        library_path=Path("/nonexistent/gqa.py"),
        entrypoint="run",
        const_axes={"num_heads_local": 4, "num_kv_heads_local": 2, "head_dim": 4},
        dispatchable=True,
    )

    # 1. Compiled: MHA override must fail closed (_COMPILED_FALLBACK) on GQA 3D and 2D inputs.
    mha_dispatcher = _build_core_compiled_dispatcher(
        "rope_kv_append", ((mha_ov, _mha_op),)
    )
    assert mha_dispatcher is not None
    assert mha_dispatcher(rope, (positions, q_3d, k_3d), {}) is _COMPILED_FALLBACK
    assert mha_dispatcher(rope, (positions, q_2d, k_2d), {}) is _COMPILED_FALLBACK
    assert mha_calls[0] == 0

    # 2. Compiled: explicit GQA override (num_heads_local=4, num_kv_heads_local=2) succeeds on 3D & 2D.
    gqa_dispatcher = _build_core_compiled_dispatcher(
        "rope_kv_append", ((gqa_ov, _gqa_op),)
    )
    assert gqa_dispatcher is not None
    ret_q3, ret_k3 = gqa_dispatcher(rope, (positions, q_3d, k_3d), {})
    assert ret_q3 is q_3d and ret_k3 is k_3d
    ret_q2, ret_k2 = gqa_dispatcher(rope, (positions, q_2d, k_2d), {})
    assert ret_q2 is q_2d and ret_k2 is k_2d
    assert gqa_calls[0] == 2

    # 3. Eager: MHA override also fails closed to stock RoPE on GQA, while GQA override dispatches.
    eager_hits = [0]

    def _forged_gqa(q: Any, k: Any, cos: Any, sin: Any) -> tuple[Any, Any]:
        del cos, sin
        eager_hits[0] += 1
        return q, k

    class _StubEagerOverride(LoadedKernelOverride):
        def load_callable(self) -> Any:
            return _forged_gqa

    mha_eager_ov = _StubEagerOverride(
        local_kernel_key=mha_key,
        op_family="rope_kv_append",
        definition="rope_mha",
        library_path=Path("/nonexistent/mha.py"),
        entrypoint="run",
        const_axes={"num_heads_local": 4, "head_dim": 4},
        dispatchable=True,
    )
    gqa_eager_ov = _StubEagerOverride(
        local_kernel_key=gqa_key,
        op_family="rope_kv_append",
        definition="rope_gqa",
        library_path=Path("/nonexistent/gqa.py"),
        entrypoint="run",
        const_axes={"num_heads_local": 4, "num_kv_heads_local": 2, "head_dim": 4},
        dispatchable=True,
    )

    mha_wrapped = _make_forged_method_wrapper(
        _FakeRotaryEmbedding.forward,
        op_family="rope_kv_append",
        overrides=[mha_eager_ov],
        is_static=False,
        target_name="vllm.model_executor.layers.rotary_embedding",
    )
    mha_wrapped(rope, positions, q_2d, k_2d)
    assert eager_hits[0] == 0
    assert rope.stock_calls == 1

    gqa_wrapped = _make_forged_method_wrapper(
        _FakeRotaryEmbedding.forward,
        op_family="rope_kv_append",
        overrides=[gqa_eager_ov],
        is_static=False,
        target_name="vllm.model_executor.layers.rotary_embedding",
    )
    gqa_wrapped(rope, positions, q_2d, k_2d)
    assert eager_hits[0] == 1
    assert rope.stock_calls == 1


def test_to_rope_3d_view_uses_type_hasattr_and_view_fallback() -> None:
    """Dynamo fix: _to_rope_3d_view checks hasattr(type(tensor), 'unflatten') and falls back to view()."""

    class _ViewOnlyTensor:
        def __init__(self, shape: tuple[int, ...]) -> None:
            self.shape = shape
            self.ndim = len(shape)
            self.view_calls: list[tuple[int, ...]] = []

        def view(self, *shape: int) -> _ViewOnlyTensor:
            self.view_calls.append(shape)
            return _ViewOnlyTensor(shape)

    t_view_only = _ViewOnlyTensor((2, 16))
    res = _to_rope_3d_view(t_view_only, 4)
    assert res is not None
    v3d, was_2d = res
    assert was_2d is True
    assert v3d.shape == (2, 4, 4)
    assert t_view_only.view_calls == [(2, 4, 4)]

    # Tensor type defining unflatten uses unflatten directly.
    t_unflatten = _ViewableTensor.from_flat([0.0] * 32, (2, 16))
    res_u = _to_rope_3d_view(t_unflatten, 4)
    assert res_u is not None
    u3d, was_2d_u = res_u
    assert was_2d_u is True
    assert u3d.shape == (2, 4, 4)
