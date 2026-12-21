# SPDX-License-Identifier: Apache-2.0
"""Trusted operator CUDA/HIP pure-device launcher for ``gpustack-kernel-launch/v1``.

Loads pure ``.cubin`` / ``.hsaco`` device binaries strictly via ``cuModuleLoadData`` /
``hipModuleLoadData`` from pure data reads (compatible with both CSI ``ro,nosuid,nodev``
and ``ImageVolumeSource`` ``ro,noexec`` mounts). Never invokes ``dlopen()`` on candidate
artifacts, never uses ``memfd_create``, never calls ``cudaGetLastError()`` /
``hipGetLastError()``, and never registers ``atexit`` module unloads.
"""

from __future__ import annotations

import ast
import contextlib
import ctypes
import functools
import itertools
import json
import os
import re
import struct
import threading
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Literal, Protocol

# ---------------------------------------------------------------------------
# gpustack-kernel-launch/v1 Contract Constants
# ---------------------------------------------------------------------------

LAUNCH_TABLE_SCHEMA_VERSION = "gpustack-kernel-launch/v1"
ENV_KERNEL_MAX_WORKSPACE_BYTES = "GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES"

ALLOWED_SOURCE_DSLS: frozenset[str] = frozenset(
    {"triton", "tilelang", "cuda_cpp_ptx", "hip_cpp", "tvm_aot", "cute_dsl"}
)

ALLOWED_DLPACK_DTYPES: frozenset[str] = frozenset(
    {
        "fp16",
        "bf16",
        "fp32",
        "fp64",
        "fp8_e4m3fn",
        "fp8_e4m3fnuz",
        "fp8_e5m2",
        "fp8_e5m2fnuz",
        "ue8m0",
        "fp4_e2m1_packed",
        "int8",
        "int16",
        "int32",
        "int64",
        "uint8",
        "uint16",
        "uint32",
        "uint64",
        "bool",
    }
)

ALLOWED_TENSOR_ROLES: frozenset[str] = frozenset({"tensor", "optional_tensor"})
ALLOWED_SCALE_LAYOUTS: frozenset[str] = frozenset({"row_major", "nvfp4_swizzled_128x4"})
ALLOWED_SCALAR_KINDS: frozenset[str] = frozenset(
    {"f32", "f64", "i32", "i64", "u32", "u64", "enum"}
)
ALLOWED_PREDICATE_KINDS: frozenset[str] = frozenset(
    {"ptr_align", "dim_divisible", "dim_eq", "stride_eq", "dtype_exact", "contiguous"}
)
ALLOWED_TMA_SWIZZLES: frozenset[str] = frozenset({"NONE", "32B", "64B", "128B"})
ALLOWED_TMA_INTERLEAVES: frozenset[str] = frozenset({"NONE", "16B", "32B"})
ALLOWED_TMA_L2_PROMOTIONS: frozenset[str] = frozenset({"NONE", "64B", "128B", "256B"})
ALLOWED_TMA_OOB_FILLS: frozenset[str] = frozenset({"ZERO", "NAN_REQUEST_ZERO_FMA"})

MAX_DEFAULT_WORKSPACE_BYTES = 64 * 1024 * 1024
MAX_EXPR_LENGTH = 256
MAX_EXPR_NODES = 64
MAX_VERSION_STRING_LENGTH = 64
INT64_MIN = -(1 << 63)
INT64_MAX = (1 << 63) - 1
UINT32_MAX = (1 << 32) - 1

TensorRole = Literal["tensor", "optional_tensor"]

_SCALAR_STRUCT_FORMAT: dict[str, tuple[str, int]] = {
    "f32": ("<f", 4),
    "f64": ("<d", 8),
    "i32": ("<i", 4),
    "i64": ("<q", 8),
    "u32": ("<I", 4),
    "u64": ("<Q", 8),
    "enum": ("<i", 4),
}

_TARGET_RE = re.compile(r"^(input|output):(\d+)$")
_PTR_SOURCE_RE = re.compile(r"^(input_ptr|output_ptr):(\d+)$")
_DIM_STRIDE_SOURCE_RE = re.compile(r"^(dim|stride):(input|output):(\d+):(-?\d+)$")

# ---------------------------------------------------------------------------
# CUDA Driver & HIP Runtime ABI Constants
# ---------------------------------------------------------------------------

CU_FUNC_ATTRIBUTE_MAX_THREADS_PER_BLOCK = 0
CU_FUNC_ATTRIBUTE_MAX_DYNAMIC_SHARED_SIZE_BYTES = 8

CU_LAUNCH_PARAM_END = 0x00
CU_LAUNCH_PARAM_BUFFER_POINTER = 0x01
CU_LAUNCH_PARAM_BUFFER_SIZE = 0x02

HIP_LAUNCH_PARAM_BUFFER_POINTER = 0x01
HIP_LAUNCH_PARAM_BUFFER_SIZE = 0x02
HIP_LAUNCH_PARAM_END = 0x03

DYNAMIC_SMEM_ATTR_THRESHOLD = 48 * 1024

# Verified against CUDA 12.9/13.0 /usr/local/cuda/include/cuda.h (CUlaunchAttributeID_enum):
# COOPERATIVE=2 (3 is SYNCHRONIZATION_POLICY), CLUSTER_DIMENSION=4,
# PROGRAMMATIC_STREAM_SERIALIZATION=6 (9 is MEM_SYNC_DOMAIN_MAP).
CU_LAUNCH_ATTRIBUTE_COOPERATIVE = 2
CU_LAUNCH_ATTRIBUTE_CLUSTER_DIMENSION = 4
CU_LAUNCH_ATTRIBUTE_PROGRAMMATIC_STREAM_SERIALIZATION = 6

_CU_TENSOR_MAP_DATA_TYPE: dict[str, int] = {
    "uint8": 0,
    "int8": 0,
    "fp8_e4m3fn": 0,
    "fp8_e5m2": 0,
    "ue8m0": 0,
    "fp4_e2m1_packed": 0,
    "uint16": 1,
    "int16": 1,
    "uint32": 2,
    "int32": 3,
    "uint64": 4,
    "int64": 5,
    "fp16": 6,
    "fp32": 7,
    "fp64": 8,
    "bf16": 9,
}

_CU_TENSOR_MAP_INTERLEAVE: dict[str, int] = {"NONE": 0, "16B": 1, "32B": 2}
_CU_TENSOR_MAP_SWIZZLE: dict[str, int] = {"NONE": 0, "32B": 1, "64B": 2, "128B": 3}
_CU_TENSOR_MAP_L2_PROMOTION: dict[str, int] = {
    "NONE": 0,
    "64B": 1,
    "128B": 2,
    "256B": 3,
}
_CU_TENSOR_MAP_OOB_FILL: dict[str, int] = {"ZERO": 0, "NAN_REQUEST_ZERO_FMA": 1}

_DLPACK_DTYPE_ALIASES: dict[str, str] = {
    "float16": "fp16",
    "fp16": "fp16",
    "half": "fp16",
    "bfloat16": "bf16",
    "bf16": "bf16",
    "float32": "fp32",
    "fp32": "fp32",
    "float": "fp32",
    "float64": "fp64",
    "fp64": "fp64",
    "double": "fp64",
    "float8_e4m3fn": "fp8_e4m3fn",
    "fp8_e4m3fn": "fp8_e4m3fn",
    "e4m3fn": "fp8_e4m3fn",
    "float8_e4m3fnuz": "fp8_e4m3fnuz",
    "fp8_e4m3fnuz": "fp8_e4m3fnuz",
    "e4m3fnuz": "fp8_e4m3fnuz",
    "float8_e5m2": "fp8_e5m2",
    "fp8_e5m2": "fp8_e5m2",
    "e5m2": "fp8_e5m2",
    "float8_e5m2fnuz": "fp8_e5m2fnuz",
    "fp8_e5m2fnuz": "fp8_e5m2fnuz",
    "e5m2fnuz": "fp8_e5m2fnuz",
    "ue8m0": "ue8m0",
    "fp4_e2m1_packed": "fp4_e2m1_packed",
    "int8": "int8",
    "int16": "int16",
    "int32": "int32",
    "int": "int32",
    "int64": "int64",
    "long": "int64",
    "uint8": "uint8",
    "uint16": "uint16",
    "uint32": "uint32",
    "uint64": "uint64",
    "bool": "bool",
}

DLPACK_DTYPE_BYTES: dict[str, int] = {
    "fp16": 2,
    "bf16": 2,
    "fp32": 4,
    "fp64": 8,
    "fp8_e4m3fn": 1,
    "fp8_e4m3fnuz": 1,
    "fp8_e5m2": 1,
    "fp8_e5m2fnuz": 1,
    "ue8m0": 1,
    "fp4_e2m1_packed": 1,
    "int8": 1,
    "int16": 2,
    "int32": 4,
    "int64": 8,
    "uint8": 1,
    "uint16": 2,
    "uint32": 4,
    "uint64": 8,
    "bool": 1,
}


# ---------------------------------------------------------------------------
# Launch Table Validation & Bounded Integer Arithmetic AST (Zero eval())
# ---------------------------------------------------------------------------


class LaunchTableError(ValueError):
    """Structured error raised when a launch table or expression fails validation."""

    def __init__(self, code: str, message: str) -> None:
        super().__init__(f"{code}: {message}")
        self.code = code
        self.message = message


def _require_int(value: Any, code: str, label: str) -> int:
    if isinstance(value, bool) or not isinstance(value, int):
        raise LaunchTableError(
            code, f"{label} must be an integer, got {type(value).__name__}"
        )
    return value


def _require_str(value: Any, code: str, label: str) -> str:
    if not isinstance(value, str) or not value.strip():
        raise LaunchTableError(code, f"{label} must be a non-empty string")
    return value


def _require_bounded_clean_str(value: Any, code: str, label: str) -> str:
    text = _require_str(value, code, label)
    trimmed = text.strip()
    if len(trimmed.encode("utf-8")) > MAX_VERSION_STRING_LENGTH:
        raise LaunchTableError(
            code, f"{label} exceeds max length {MAX_VERSION_STRING_LENGTH}"
        )
    if any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in text):
        raise LaunchTableError(code, f"{label} contains forbidden control character")
    return text


def _require_mapping(value: Any, label: str) -> Mapping[str, Any]:
    if not isinstance(value, Mapping):
        raise LaunchTableError("LAUNCH_INVALID_TYPE", f"{label} must be an object")
    return value


def _is_power_of_two(value: int) -> bool:
    return value >= 1 and (value & (value - 1)) == 0


def _check_int64(value: int, expr: str) -> int:
    if value < INT64_MIN or value > INT64_MAX:
        raise LaunchTableError(
            "LAUNCH_EXPR_OVERFLOW",
            f"Expression {expr!r} overflowed int64 bounds: {value}",
        )
    return value


def _parse_bounded_ast(expr: str) -> ast.Expression:
    if not isinstance(expr, str) or not expr.strip():
        raise LaunchTableError(
            "LAUNCH_EXPR_EMPTY", "Launch expression must be a non-empty string"
        )
    if len(expr) > MAX_EXPR_LENGTH:
        raise LaunchTableError(
            "LAUNCH_EXPR_TOO_LONG",
            f"Launch expression exceeds max length {MAX_EXPR_LENGTH}",
        )
    try:
        tree = ast.parse(expr, mode="eval")
    except SyntaxError as exc:
        raise LaunchTableError(
            "LAUNCH_EXPR_SYNTAX",
            f"Invalid syntax in launch expression {expr!r}: {exc.msg}",
        ) from exc

    node_count = sum(1 for _ in ast.walk(tree))
    if node_count > MAX_EXPR_NODES:
        raise LaunchTableError(
            "LAUNCH_EXPR_TOO_COMPLEX",
            f"Launch expression exceeds max AST node count {MAX_EXPR_NODES}",
        )
    return tree


def _validate_ast_node(node: ast.AST, expr: str) -> None:
    if isinstance(node, ast.Expression):
        _validate_ast_node(node.body, expr)
        return
    if isinstance(node, ast.Constant):
        if isinstance(node.value, bool) or not isinstance(node.value, int):
            raise LaunchTableError(
                "LAUNCH_EXPR_INVALID_CONST",
                f"Only integer constants are allowed in {expr!r}",
            )
        _check_int64(node.value, expr)
        return
    if isinstance(node, ast.Name):
        return
    if isinstance(node, ast.UnaryOp):
        if not isinstance(node.op, (ast.UAdd, ast.USub)):
            raise LaunchTableError(
                "LAUNCH_EXPR_INVALID_OP", f"Unsupported unary operator in {expr!r}"
            )
        _validate_ast_node(node.operand, expr)
        return
    if isinstance(node, ast.BinOp):
        if not isinstance(node.op, (ast.Add, ast.Sub, ast.Mult, ast.FloorDiv, ast.Mod)):
            raise LaunchTableError(
                "LAUNCH_EXPR_INVALID_OP", f"Unsupported binary operator in {expr!r}"
            )
        _validate_ast_node(node.left, expr)
        _validate_ast_node(node.right, expr)
        return
    if isinstance(node, ast.Call):
        if not isinstance(node.func, ast.Name) or node.keywords:
            raise LaunchTableError(
                "LAUNCH_EXPR_INVALID_CALL",
                f"Only simple function calls allowed in {expr!r}",
            )
        fn = node.func.id
        if fn == "cdiv":
            if len(node.args) != 2:
                raise LaunchTableError(
                    "LAUNCH_EXPR_INVALID_CALL", "cdiv requires 2 arguments"
                )
        elif fn in ("min", "max"):
            if len(node.args) < 2:
                raise LaunchTableError(
                    "LAUNCH_EXPR_INVALID_CALL", f"{fn} requires at least 2 arguments"
                )
        else:
            raise LaunchTableError(
                "LAUNCH_EXPR_INVALID_CALL", f"Unsupported function {fn!r} in {expr!r}"
            )
        for arg in node.args:
            _validate_ast_node(arg, expr)
        return
    raise LaunchTableError(
        "LAUNCH_EXPR_INVALID_NODE",
        f"Forbidden AST node {type(node).__name__} in {expr!r}",
    )


def validate_bounded_int_expr(expr: str) -> None:
    """Validate that ``expr`` is a safe bounded integer arithmetic AST without ``eval()``."""
    tree = _parse_bounded_ast(expr)
    _validate_ast_node(tree, expr)


def _eval_ast_node(node: ast.AST, variables: Mapping[str, int], expr: str) -> int:
    if isinstance(node, ast.Expression):
        return _eval_ast_node(node.body, variables, expr)
    if isinstance(node, ast.Constant):
        return _check_int64(int(node.value), expr)
    if isinstance(node, ast.Name):
        if node.id not in variables:
            raise LaunchTableError(
                "LAUNCH_EXPR_UNKNOWN_VAR",
                f"Unknown variable {node.id!r} in launch expression {expr!r}",
            )
        val = _require_int(
            variables[node.id], "LAUNCH_EXPR_INVALID_VAR", f"var {node.id}"
        )
        return _check_int64(val, expr)
    if isinstance(node, ast.UnaryOp):
        operand = _eval_ast_node(node.operand, variables, expr)
        return _check_int64(
            -operand if isinstance(node.op, ast.USub) else operand, expr
        )
    if isinstance(node, ast.BinOp):
        left = _eval_ast_node(node.left, variables, expr)
        right = _eval_ast_node(node.right, variables, expr)
        if isinstance(node.op, ast.Add):
            return _check_int64(left + right, expr)
        if isinstance(node.op, ast.Sub):
            return _check_int64(left - right, expr)
        if isinstance(node.op, ast.Mult):
            return _check_int64(left * right, expr)
        if right == 0:
            raise LaunchTableError(
                "LAUNCH_EXPR_DIV_ZERO", f"Division by zero in {expr!r}"
            )
        if isinstance(node.op, ast.FloorDiv):
            return _check_int64(left // right, expr)
        return _check_int64(left % right, expr)
    if not (isinstance(node, ast.Call) and isinstance(node.func, ast.Name)):
        raise LaunchTableError(
            "LAUNCH_EXPR_INVALID_NODE",
            f"Unsupported AST node {type(node).__name__} in {expr!r}",
        )
    fn = node.func.id
    args = [_eval_ast_node(a, variables, expr) for a in node.args]
    if fn == "cdiv":
        num, den = args
        if den <= 0:
            raise LaunchTableError(
                "LAUNCH_EXPR_DIV_ZERO", f"cdiv divisor must be positive in {expr!r}"
            )
        return _check_int64((num + den - 1) // den, expr)
    if fn == "min":
        return min(args)
    return max(args)


@functools.lru_cache(maxsize=512)
def _compile_validated_ast(expr: str) -> ast.Expression:
    tree = _parse_bounded_ast(expr)
    _validate_ast_node(tree, expr)
    return tree


def eval_bounded_int_expr(expr: str, variables: Mapping[str, int]) -> int:
    """Safely evaluate a bounded integer arithmetic AST expression without ``eval()``."""
    if expr in variables:
        val = variables[expr]
        if isinstance(val, bool) or not isinstance(val, int):
            raise LaunchTableError(
                "LAUNCH_EXPR_VAR_TYPE", f"Variable {expr!r} must be int"
            )
        return _check_int64(val, expr)
    if expr.isascii() and expr.isdigit() and len(expr) <= 19:
        return _check_int64(int(expr), expr)
    tree = _compile_validated_ast(expr)
    return _eval_ast_node(tree, variables, expr)


# ---------------------------------------------------------------------------
# gpustack-kernel-launch/v1 Schema Dataclasses
# ---------------------------------------------------------------------------


@dataclass(frozen=True)
class TensorBinding:
    """Ordered tensor parameter binding in ``abiBinding.inputs`` or ``outputs``."""

    name: str
    role: TensorRole = "tensor"
    dtype: str = "fp16"
    min_align_bytes: int = 16
    alias_of: int | None = None
    scale_layout: str | None = None

    def validate(self, *, is_output: bool, input_count: int) -> None:
        _require_str(self.name, "LAUNCH_INVALID_NAME", "tensor.name")
        if self.role not in ALLOWED_TENSOR_ROLES:
            raise LaunchTableError(
                "LAUNCH_INVALID_ROLE", f"Unsupported tensor role {self.role!r}"
            )
        if self.dtype not in ALLOWED_DLPACK_DTYPES:
            raise LaunchTableError(
                "LAUNCH_INVALID_DTYPE", f"Unsupported dtype {self.dtype!r}"
            )
        if (
            isinstance(self.min_align_bytes, bool)
            or not isinstance(self.min_align_bytes, int)
            or not _is_power_of_two(self.min_align_bytes)
        ):
            raise LaunchTableError(
                "LAUNCH_INVALID_ALIGN",
                f"minAlignBytes must be power of 2: {self.min_align_bytes}",
            )
        if (
            self.scale_layout is not None
            and self.scale_layout not in ALLOWED_SCALE_LAYOUTS
        ):
            raise LaunchTableError(
                "LAUNCH_INVALID_SCALE_LAYOUT",
                f"Unsupported scaleLayout {self.scale_layout!r}",
            )
        if self.alias_of is not None and (
            not is_output or not (0 <= self.alias_of < input_count)
        ):
            raise LaunchTableError(
                "LAUNCH_INVALID_ALIAS",
                f"Invalid aliasOf={self.alias_of} for tensor {self.name!r}",
            )

    def to_dict(self) -> dict[str, Any]:
        out: dict[str, Any] = {
            "name": self.name,
            "role": self.role,
            "dtype": self.dtype,
            "minAlignBytes": self.min_align_bytes,
        }
        if self.alias_of is not None:
            out["aliasOf"] = self.alias_of
        if self.scale_layout is not None:
            out["scaleLayout"] = self.scale_layout
        return out

    @classmethod
    def from_dict(cls, raw: Any) -> TensorBinding:
        obj = _require_mapping(raw, "TensorBinding")
        alias_raw = obj.get("aliasOf")
        alias_of = (
            _require_int(alias_raw, "LAUNCH_INVALID_ALIAS", "aliasOf")
            if alias_raw is not None
            else None
        )
        scale_raw = obj.get("scaleLayout")
        scale_layout = (
            _require_str(scale_raw, "LAUNCH_INVALID_SCALE_LAYOUT", "scaleLayout")
            if scale_raw is not None and scale_raw != ""
            else None
        )
        role_raw = obj.get("role")
        role_val = "tensor" if role_raw in (None, "") else role_raw
        align_raw = obj.get("minAlignBytes")
        align_val = 16 if align_raw is None else align_raw
        return cls(
            name=_require_str(obj.get("name"), "LAUNCH_INVALID_NAME", "tensor.name"),
            role=_require_str(role_val, "LAUNCH_INVALID_ROLE", "tensor.role"),  # type: ignore[arg-type]
            dtype=_require_str(
                obj.get("dtype"), "LAUNCH_INVALID_DTYPE", "tensor.dtype"
            ),
            min_align_bytes=_require_int(
                align_val, "LAUNCH_INVALID_ALIGN", "minAlignBytes"
            ),
            alias_of=alias_of,
            scale_layout=scale_layout,
        )


@dataclass(frozen=True)
class ScalarBinding:
    """Ordered typed scalar parameter in ``abiBinding.scalars``."""

    name: str
    kind: str

    def validate(self) -> None:
        _require_str(self.name, "LAUNCH_INVALID_NAME", "scalar.name")
        if self.kind not in ALLOWED_SCALAR_KINDS:
            raise LaunchTableError(
                "LAUNCH_INVALID_SCALAR_KIND", f"Unsupported scalar kind {self.kind!r}"
            )

    def to_dict(self) -> dict[str, Any]:
        return {"name": self.name, "kind": self.kind}

    @classmethod
    def from_dict(cls, raw: Any) -> ScalarBinding:
        obj = _require_mapping(raw, "ScalarBinding")
        return cls(
            name=_require_str(obj.get("name"), "LAUNCH_INVALID_NAME", "scalar.name"),
            kind=_require_str(
                obj.get("kind"), "LAUNCH_INVALID_SCALAR_KIND", "scalar.kind"
            ),
        )


@dataclass(frozen=True)
class AbiBinding:
    """Declarative ordered input, output, and scalar bindings."""

    inputs: tuple[TensorBinding, ...]
    outputs: tuple[TensorBinding, ...]
    scalars: tuple[ScalarBinding, ...] = ()

    def validate(self) -> None:
        if not self.inputs:
            raise LaunchTableError(
                "LAUNCH_EMPTY_INPUTS", "abiBinding.inputs must be non-empty"
            )
        seen_in: set[str] = set()
        for tensor in self.inputs:
            if tensor.name in seen_in:
                raise LaunchTableError(
                    "LAUNCH_DUPLICATE_NAME", f"Duplicate input {tensor.name!r}"
                )
            seen_in.add(tensor.name)
            tensor.validate(is_output=False, input_count=len(self.inputs))
        seen_out: set[str] = set()
        for tensor in self.outputs:
            if tensor.name in seen_out:
                raise LaunchTableError(
                    "LAUNCH_DUPLICATE_NAME", f"Duplicate output {tensor.name!r}"
                )
            seen_out.add(tensor.name)
            tensor.validate(is_output=True, input_count=len(self.inputs))
        seen_sc: set[str] = set()
        for scalar in self.scalars:
            if scalar.name in seen_sc:
                raise LaunchTableError(
                    "LAUNCH_DUPLICATE_NAME", f"Duplicate scalar {scalar.name!r}"
                )
            seen_sc.add(scalar.name)
            scalar.validate()

    def to_dict(self) -> dict[str, Any]:
        return {
            "inputs": [t.to_dict() for t in self.inputs],
            "outputs": [t.to_dict() for t in self.outputs],
            "scalars": [s.to_dict() for s in self.scalars],
        }

    @classmethod
    def from_dict(cls, raw: Any) -> AbiBinding:
        obj = _require_mapping(raw, "abiBinding")
        inputs_raw = obj.get("inputs")
        outputs_raw = obj.get("outputs")
        scalars_raw = obj.get("scalars")
        if scalars_raw is None:
            scalars_raw = []
        if (
            not isinstance(inputs_raw, list)
            or not isinstance(outputs_raw, list)
            or not isinstance(scalars_raw, list)
        ):
            raise LaunchTableError(
                "LAUNCH_INVALID_TYPE", "inputs, outputs, scalars must be lists"
            )
        binding = cls(
            inputs=tuple(TensorBinding.from_dict(x) for x in inputs_raw),
            outputs=tuple(TensorBinding.from_dict(x) for x in outputs_raw),
            scalars=tuple(ScalarBinding.from_dict(x) for x in scalars_raw),
        )
        binding.validate()
        return binding


def _validate_target_ref(target: str, abi: AbiBinding) -> tuple[str, int]:
    match = _TARGET_RE.match(target)
    if not match:
        raise LaunchTableError(
            "LAUNCH_INVALID_TARGET",
            f"Target must be 'input:<idx>' or 'output:<idx>', got {target!r}",
        )
    group, idx_s = match.group(1), match.group(2)
    idx = int(idx_s)
    limit = len(abi.inputs) if group == "input" else len(abi.outputs)
    if idx >= limit:
        raise LaunchTableError(
            "LAUNCH_INVALID_TARGET", f"Target {target!r} out of range (len={limit})"
        )
    return group, idx


@dataclass(frozen=True)
class SpecializationPredicate:
    """Explicit O(1) runtime dispatch guard checked before kernel launch."""

    kind: str
    target: str
    align_bytes: int | None = None
    dim: int | None = None
    divisor: int | None = None
    value: int | str | None = None

    def validate(self, abi: AbiBinding) -> None:
        if self.kind not in ALLOWED_PREDICATE_KINDS:
            raise LaunchTableError(
                "LAUNCH_INVALID_PREDICATE", f"Unsupported predicate kind {self.kind!r}"
            )
        _validate_target_ref(self.target, abi)
        if self.kind == "ptr_align" and (
            self.align_bytes is None or not _is_power_of_two(self.align_bytes)
        ):
            raise LaunchTableError(
                "LAUNCH_INVALID_PREDICATE", "ptr_align requires power-of-2 alignBytes"
            )
        if self.kind == "dim_divisible" and (
            self.dim is None or self.divisor is None or self.divisor < 1
        ):
            raise LaunchTableError(
                "LAUNCH_INVALID_PREDICATE",
                "dim_divisible requires dim and divisor >= 1",
            )
        if self.kind == "dim_eq" and (
            self.dim is None
            or isinstance(self.value, bool)
            or not isinstance(self.value, int)
            or self.value < 1
        ):
            raise LaunchTableError(
                "LAUNCH_INVALID_PREDICATE", "dim_eq requires dim and positive int value"
            )
        if self.kind == "stride_eq" and (
            self.dim is None
            or isinstance(self.value, bool)
            or not isinstance(self.value, int)
            or self.value < 0
        ):
            raise LaunchTableError(
                "LAUNCH_INVALID_PREDICATE",
                "stride_eq requires dim and non-negative int value",
            )
        if self.kind == "dtype_exact" and (
            not isinstance(self.value, str) or self.value not in ALLOWED_DLPACK_DTYPES
        ):
            raise LaunchTableError(
                "LAUNCH_INVALID_PREDICATE",
                "dtype_exact requires valid DLPack dtype value",
            )

    def to_dict(self) -> dict[str, Any]:
        out: dict[str, Any] = {"kind": self.kind, "target": self.target}
        if self.align_bytes is not None:
            out["alignBytes"] = self.align_bytes
        if self.dim is not None:
            out["dim"] = self.dim
        if self.divisor is not None:
            out["divisor"] = self.divisor
        if self.value is not None:
            out["value"] = self.value
        return out

    @classmethod
    def from_dict(cls, raw: Any) -> SpecializationPredicate:
        obj = _require_mapping(raw, "SpecializationPredicate")
        align_raw = obj.get("alignBytes")
        dim_raw = obj.get("dim")
        div_raw = obj.get("divisor")
        val_raw = obj.get("value")
        value: int | str | None = None
        if val_raw is not None:
            if isinstance(val_raw, bool) or not isinstance(val_raw, (int, str)):
                raise LaunchTableError(
                    "LAUNCH_INVALID_PREDICATE", "predicate.value must be int/str"
                )
            value = val_raw
        return cls(
            kind=_require_str(
                obj.get("kind"), "LAUNCH_INVALID_PREDICATE", "predicate.kind"
            ),
            target=_require_str(
                obj.get("target"), "LAUNCH_INVALID_TARGET", "predicate.target"
            ),
            align_bytes=(
                _require_int(align_raw, "LAUNCH_INVALID_PREDICATE", "alignBytes")
                if align_raw is not None
                else None
            ),
            dim=(
                _require_int(dim_raw, "LAUNCH_INVALID_PREDICATE", "dim")
                if dim_raw is not None
                else None
            ),
            divisor=(
                _require_int(div_raw, "LAUNCH_INVALID_PREDICATE", "divisor")
                if div_raw is not None
                else None
            ),
            value=value,
        )


@dataclass(frozen=True)
class TmaDescriptorSpec:
    """Declarative TMA ``CUtensorMap`` spec encoded on the host per launch."""

    name: str
    target: str
    rank: int
    box_dims: tuple[int, ...]
    swizzle: str = "NONE"
    interleave: str = "NONE"
    l2_promotion: str = "NONE"
    oob_fill: str = "ZERO"

    def validate(self, abi: AbiBinding) -> None:
        _require_str(self.name, "LAUNCH_INVALID_TMA", "tma.name")
        group, idx = _validate_target_ref(self.target, abi)
        target_binding = abi.inputs[idx] if group == "input" else abi.outputs[idx]
        if target_binding.dtype not in _CU_TENSOR_MAP_DATA_TYPE:
            raise LaunchTableError(
                "LAUNCH_INVALID_TMA",
                f"TMA descriptor {self.name!r} targets unsupported dtype {target_binding.dtype!r}",
            )
        if not (1 <= self.rank <= 5):
            raise LaunchTableError(
                "LAUNCH_INVALID_TMA", f"TMA rank must be 1..5, got {self.rank}"
            )
        if len(self.box_dims) != self.rank or any(d <= 0 for d in self.box_dims):
            raise LaunchTableError(
                "LAUNCH_INVALID_TMA",
                "TMA boxDims length must match rank with positive ints",
            )
        if self.swizzle not in ALLOWED_TMA_SWIZZLES:
            raise LaunchTableError(
                "LAUNCH_INVALID_TMA", f"Unsupported TMA swizzle {self.swizzle!r}"
            )
        if self.interleave not in ALLOWED_TMA_INTERLEAVES:
            raise LaunchTableError(
                "LAUNCH_INVALID_TMA", f"Unsupported TMA interleave {self.interleave!r}"
            )
        if self.l2_promotion not in ALLOWED_TMA_L2_PROMOTIONS:
            raise LaunchTableError(
                "LAUNCH_INVALID_TMA",
                f"Unsupported TMA l2Promotion {self.l2_promotion!r}",
            )
        if self.oob_fill not in ALLOWED_TMA_OOB_FILLS:
            raise LaunchTableError(
                "LAUNCH_INVALID_TMA", f"Unsupported TMA oobFill {self.oob_fill!r}"
            )

    def to_dict(self) -> dict[str, Any]:
        return {
            "name": self.name,
            "target": self.target,
            "rank": self.rank,
            "boxDims": list(self.box_dims),
            "swizzle": self.swizzle,
            "interleave": self.interleave,
            "l2Promotion": self.l2_promotion,
            "oobFill": self.oob_fill,
        }

    @classmethod
    def from_dict(cls, raw: Any) -> TmaDescriptorSpec:
        obj = _require_mapping(raw, "TmaDescriptorSpec")
        box_raw = obj.get("boxDims")
        if not isinstance(box_raw, list):
            raise LaunchTableError("LAUNCH_INVALID_TMA", "tma.boxDims must be a list")
        return cls(
            name=_require_str(obj.get("name"), "LAUNCH_INVALID_TMA", "tma.name"),
            target=_require_str(
                obj.get("target"), "LAUNCH_INVALID_TARGET", "tma.target"
            ),
            rank=_require_int(obj.get("rank"), "LAUNCH_INVALID_TMA", "tma.rank"),
            box_dims=tuple(
                _require_int(x, "LAUNCH_INVALID_TMA", "tma.boxDims[]") for x in box_raw
            ),
            swizzle=_require_str(
                obj.get("swizzle") or "NONE", "LAUNCH_INVALID_TMA", "tma.swizzle"
            ),
            interleave=_require_str(
                obj.get("interleave") or "NONE", "LAUNCH_INVALID_TMA", "tma.interleave"
            ),
            l2_promotion=_require_str(
                obj.get("l2Promotion") or "NONE",
                "LAUNCH_INVALID_TMA",
                "tma.l2Promotion",
            ),
            oob_fill=_require_str(
                obj.get("oobFill") or "ZERO", "LAUNCH_INVALID_TMA", "tma.oobFill"
            ),
        )


@dataclass(frozen=True)
class KernelParamSpec:
    """One byte-exact kernarg slot matching device ELF metadata."""

    offset: int
    size: int
    source: str

    def to_dict(self) -> dict[str, Any]:
        return {"offset": self.offset, "size": self.size, "source": self.source}

    @classmethod
    def from_dict(cls, raw: Any) -> KernelParamSpec:
        obj = _require_mapping(raw, "KernelParamSpec")
        return cls(
            offset=_require_int(
                obj.get("offset"), "LAUNCH_INVALID_PARAM_OFFSET", "param.offset"
            ),
            size=_require_int(
                obj.get("size"), "LAUNCH_INVALID_PARAM_SIZE", "param.size"
            ),
            source=_require_str(
                obj.get("source"), "LAUNCH_INVALID_PARAM_SOURCE", "param.source"
            ),
        )


def _validate_kernel_param_source(
    param: KernelParamSpec,
    abi: AbiBinding,
    scalar_map: Mapping[str, str],
    tma_names: frozenset[str],
) -> None:
    src = param.source
    ptr_match = _PTR_SOURCE_RE.match(src)
    if ptr_match:
        kind, idx_s = ptr_match.group(1), ptr_match.group(2)
        idx = int(idx_s)
        limit = len(abi.inputs) if kind == "input_ptr" else len(abi.outputs)
        if idx >= limit:
            raise LaunchTableError(
                "LAUNCH_INVALID_PARAM_SOURCE", f"Pointer index out of range: {src}"
            )
        if param.size != 8:
            raise LaunchTableError(
                "LAUNCH_INVALID_PARAM_SIZE", f"Pointer param {src!r} must have size 8"
            )
        return

    if src in ("workspace_ptr", "triton_global_scratch", "triton_profile_scratch"):
        if param.size != 8:
            raise LaunchTableError(
                "LAUNCH_INVALID_PARAM_SIZE",
                f"Scratch/workspace param {src!r} must have size 8",
            )
        return

    if src.startswith("scalar:"):
        sname = src.split(":", 1)[1]
        if sname not in scalar_map:
            raise LaunchTableError(
                "LAUNCH_INVALID_PARAM_SOURCE", f"Unknown scalar reference {src!r}"
            )
        _, expected_size = _SCALAR_STRUCT_FORMAT[scalar_map[sname]]
        if param.size != expected_size:
            raise LaunchTableError(
                "LAUNCH_INVALID_PARAM_SIZE",
                f"Scalar {src!r} expects size {expected_size}, got {param.size}",
            )
        return

    dim_match = _DIM_STRIDE_SOURCE_RE.match(src)
    if dim_match:
        _, group, idx_s, _ = dim_match.groups()
        idx = int(idx_s)
        limit = len(abi.inputs) if group == "input" else len(abi.outputs)
        if idx >= limit:
            raise LaunchTableError(
                "LAUNCH_INVALID_PARAM_SOURCE", f"Tensor index out of range: {src}"
            )
        if param.size not in (4, 8):
            raise LaunchTableError(
                "LAUNCH_INVALID_PARAM_SIZE",
                f"Dim/stride param {src!r} must have size 4 or 8",
            )
        return

    if src.startswith("tma_desc:"):
        tname = src.split(":", 1)[1]
        if tname not in tma_names:
            raise LaunchTableError(
                "LAUNCH_INVALID_PARAM_SOURCE", f"Unknown TMA descriptor {src!r}"
            )
        if param.size != 128:
            raise LaunchTableError(
                "LAUNCH_INVALID_PARAM_SIZE",
                f"TMA descriptor {src!r} must have size 128",
            )
        return

    raise LaunchTableError(
        "LAUNCH_INVALID_PARAM_SOURCE", f"Unsupported kernelParam source {src!r}"
    )


@dataclass(frozen=True)
class LaunchBucket:
    """Range-selected tile and launch configuration over a dynamic runtime axis."""

    axis: str
    min_inclusive: int
    max_inclusive: int | None
    kernel_symbol: str
    grid_expr: tuple[str, str, str]
    block_dims: tuple[int, int, int]
    cluster_dims: tuple[int, int, int] = (1, 1, 1)
    dynamic_smem_bytes: int = 0
    workspace_bytes_expr: str = "0"
    cooperative_grid: bool = False
    pdl_enabled: bool = False
    kernel_params: tuple[KernelParamSpec, ...] = ()

    def matches(self, axis_value: int) -> bool:
        if axis_value < self.min_inclusive:
            return False
        return self.max_inclusive is None or axis_value <= self.max_inclusive

    def validate(self, abi: AbiBinding, tma_names: frozenset[str]) -> None:
        _require_str(self.axis, "LAUNCH_INVALID_BUCKET", "bucket.axis")
        _require_str(self.kernel_symbol, "LAUNCH_INVALID_BUCKET", "bucket.kernelSymbol")
        if self.min_inclusive < 1:
            raise LaunchTableError(
                "LAUNCH_INVALID_BUCKET", "bucket.minInclusive must be >= 1"
            )
        if self.max_inclusive is not None and self.max_inclusive < self.min_inclusive:
            raise LaunchTableError(
                "LAUNCH_INVALID_BUCKET", "bucket.maxInclusive must be >= minInclusive"
            )
        if len(self.grid_expr) != 3:
            raise LaunchTableError(
                "LAUNCH_INVALID_BUCKET", "bucket.gridExpr must have 3 elements"
            )
        for gexpr in self.grid_expr:
            validate_bounded_int_expr(gexpr)
        validate_bounded_int_expr(self.workspace_bytes_expr)
        if len(self.block_dims) != 3 or any(d <= 0 for d in self.block_dims):
            raise LaunchTableError(
                "LAUNCH_INVALID_BUCKET", "bucket.blockDims must be 3 positive ints"
            )
        if len(self.cluster_dims) != 3 or any(d <= 0 for d in self.cluster_dims):
            raise LaunchTableError(
                "LAUNCH_INVALID_BUCKET", "bucket.clusterDims must be 3 positive ints"
            )
        if self.dynamic_smem_bytes < 0:
            raise LaunchTableError(
                "LAUNCH_INVALID_BUCKET", "dynamicSmemBytes must be >= 0"
            )

        scalar_map = {s.name: s.kind for s in abi.scalars}
        ordered = sorted(self.kernel_params, key=lambda p: p.offset)
        prev_end = 0
        for param in ordered:
            if param.offset < 0:
                raise LaunchTableError(
                    "LAUNCH_INVALID_PARAM_OFFSET", "param.offset must be >= 0"
                )
            if param.size <= 0:
                raise LaunchTableError(
                    "LAUNCH_INVALID_PARAM_SIZE", "param.size must be > 0"
                )
            if param.offset < prev_end:
                raise LaunchTableError(
                    "LAUNCH_PARAM_OVERLAP",
                    f"Kernel param at offset {param.offset} overlaps previous end {prev_end}",
                )
            if param.offset > INT64_MAX - param.size:
                raise LaunchTableError(
                    "LAUNCH_EXPR_OVERFLOW", "Kernel param offset+size overflows int64"
                )
            prev_end = param.offset + param.size
            _validate_kernel_param_source(param, abi, scalar_map, tma_names)

    def to_dict(self) -> dict[str, Any]:
        return {
            "axis": self.axis,
            "minInclusive": self.min_inclusive,
            "maxInclusive": self.max_inclusive,
            "kernelSymbol": self.kernel_symbol,
            "gridExpr": list(self.grid_expr),
            "blockDims": list(self.block_dims),
            "clusterDims": list(self.cluster_dims),
            "dynamicSmemBytes": self.dynamic_smem_bytes,
            "workspaceBytesExpr": self.workspace_bytes_expr,
            "cooperativeGrid": self.cooperative_grid,
            "pdlEnabled": self.pdl_enabled,
            "kernelParams": [p.to_dict() for p in self.kernel_params],
        }

    @classmethod
    def from_dict(cls, raw: Any) -> LaunchBucket:
        obj = _require_mapping(raw, "LaunchBucket")
        grid_raw = obj.get("gridExpr")
        block_raw = obj.get("blockDims")
        cluster_raw = obj.get("clusterDims")
        if cluster_raw is None:
            cluster_raw = [1, 1, 1]
        params_raw = obj.get("kernelParams")
        if params_raw is None:
            params_raw = []
        if (
            not isinstance(grid_raw, list)
            or len(grid_raw) != 3
            or not isinstance(block_raw, list)
            or len(block_raw) != 3
            or not isinstance(cluster_raw, list)
            or len(cluster_raw) != 3
            or not isinstance(params_raw, list)
        ):
            raise LaunchTableError(
                "LAUNCH_INVALID_BUCKET",
                "gridExpr/blockDims/clusterDims must be 3-element lists and kernelParams a list",
            )
        coop = obj.get("cooperativeGrid", False)
        pdl = obj.get("pdlEnabled", False)
        if not isinstance(coop, bool) or not isinstance(pdl, bool):
            raise LaunchTableError(
                "LAUNCH_INVALID_BUCKET",
                "cooperativeGrid and pdlEnabled must be booleans",
            )
        max_raw = obj.get("maxInclusive")
        ws_expr_raw = obj.get("workspaceBytesExpr")
        ws_expr = "0" if ws_expr_raw in (None, "") else ws_expr_raw
        return cls(
            axis=_require_str(obj.get("axis"), "LAUNCH_INVALID_BUCKET", "bucket.axis"),
            min_inclusive=_require_int(
                obj.get("minInclusive"), "LAUNCH_INVALID_BUCKET", "minInclusive"
            ),
            max_inclusive=(
                _require_int(max_raw, "LAUNCH_INVALID_BUCKET", "maxInclusive")
                if max_raw is not None
                else None
            ),
            kernel_symbol=_require_str(
                obj.get("kernelSymbol"), "LAUNCH_INVALID_BUCKET", "kernelSymbol"
            ),
            grid_expr=(
                _require_str(grid_raw[0], "LAUNCH_INVALID_BUCKET", "gridExpr[0]"),
                _require_str(grid_raw[1], "LAUNCH_INVALID_BUCKET", "gridExpr[1]"),
                _require_str(grid_raw[2], "LAUNCH_INVALID_BUCKET", "gridExpr[2]"),
            ),
            block_dims=(
                _require_int(block_raw[0], "LAUNCH_INVALID_BUCKET", "blockDims[0]"),
                _require_int(block_raw[1], "LAUNCH_INVALID_BUCKET", "blockDims[1]"),
                _require_int(block_raw[2], "LAUNCH_INVALID_BUCKET", "blockDims[2]"),
            ),
            cluster_dims=(
                _require_int(cluster_raw[0], "LAUNCH_INVALID_BUCKET", "clusterDims[0]"),
                _require_int(cluster_raw[1], "LAUNCH_INVALID_BUCKET", "clusterDims[1]"),
                _require_int(cluster_raw[2], "LAUNCH_INVALID_BUCKET", "clusterDims[2]"),
            ),
            dynamic_smem_bytes=_require_int(
                obj.get("dynamicSmemBytes", 0),
                "LAUNCH_INVALID_BUCKET",
                "dynamicSmemBytes",
            ),
            workspace_bytes_expr=_require_str(
                ws_expr, "LAUNCH_INVALID_BUCKET", "workspaceBytesExpr"
            ),
            cooperative_grid=coop,
            pdl_enabled=pdl,
            kernel_params=tuple(KernelParamSpec.from_dict(p) for p in params_raw),
        )


@dataclass(frozen=True)
class LaunchTable:
    """Complete ``gpustack-kernel-launch/v1`` contract for one device binary."""

    schema_version: str
    source_dsl: str
    architecture: str
    min_driver_version: str
    toolkit_version: str
    max_workspace_bytes: int
    abi_binding: AbiBinding
    specialization_predicates: tuple[SpecializationPredicate, ...] = ()
    tma_descriptors: tuple[TmaDescriptorSpec, ...] = ()
    buckets: tuple[LaunchBucket, ...] = ()

    def validate(self, *, max_workspace_cap: int = MAX_DEFAULT_WORKSPACE_BYTES) -> None:
        if self.schema_version != LAUNCH_TABLE_SCHEMA_VERSION:
            raise LaunchTableError(
                "LAUNCH_INVALID_SCHEMA_VERSION",
                f"Expected {LAUNCH_TABLE_SCHEMA_VERSION!r}, got {self.schema_version!r}",
            )
        if self.source_dsl not in ALLOWED_SOURCE_DSLS:
            raise LaunchTableError(
                "LAUNCH_INVALID_DSL", f"Unsupported sourceDsl {self.source_dsl!r}"
            )
        _require_bounded_clean_str(
            self.architecture, "LAUNCH_INVALID_ARCH", "architecture"
        )
        arch_lower = self.architecture.strip().lower()
        is_cuda_arch = arch_lower.startswith("sm_")
        is_rocm_arch = arch_lower.startswith("gfx")
        if is_cuda_arch and self.source_dsl == "hip_cpp":
            raise LaunchTableError(
                "LAUNCH_DSL_ARCH_MISMATCH",
                f"sourceDsl {self.source_dsl!r} is incompatible with CUDA architecture {self.architecture!r}",
            )
        if is_rocm_arch and self.source_dsl in {"cuda_cpp_ptx", "cute_dsl"}:
            raise LaunchTableError(
                "LAUNCH_DSL_ARCH_MISMATCH",
                f"sourceDsl {self.source_dsl!r} is incompatible with ROCm architecture {self.architecture!r}",
            )
        _require_bounded_clean_str(
            self.min_driver_version, "LAUNCH_INVALID_DRIVER", "minDriverVersion"
        )
        _require_bounded_clean_str(
            self.toolkit_version, "LAUNCH_INVALID_TOOLKIT", "toolkitVersion"
        )
        if (
            max_workspace_cap < 0
            or self.max_workspace_bytes < 0
            or self.max_workspace_bytes > max_workspace_cap
        ):
            raise LaunchTableError(
                "LAUNCH_INVALID_WORKSPACE",
                f"maxWorkspaceBytes must be in 0..{max_workspace_cap}, got {self.max_workspace_bytes}",
            )
        self.abi_binding.validate()
        for pred in self.specialization_predicates:
            pred.validate(self.abi_binding)

        if is_rocm_arch and self.tma_descriptors:
            raise LaunchTableError(
                "LAUNCH_INVALID_TMA",
                f"TMA descriptors are not supported on ROCm architecture {self.architecture!r}",
            )

        tma_names: set[str] = set()
        for tma in self.tma_descriptors:
            if tma.name in tma_names:
                raise LaunchTableError(
                    "LAUNCH_INVALID_TMA", f"Duplicate TMA descriptor {tma.name!r}"
                )
            tma.validate(self.abi_binding)
            tma_names.add(tma.name)
        frozen_tma = frozenset(tma_names)

        if not self.buckets:
            raise LaunchTableError(
                "LAUNCH_EMPTY_BUCKETS", "LaunchTable must define >= 1 bucket"
            )
        primary_axis = self.buckets[0].axis
        for bucket in self.buckets:
            bucket.validate(self.abi_binding, frozen_tma)
            if bucket.axis != primary_axis:
                raise LaunchTableError(
                    "LAUNCH_MULTI_AXIS_UNSUPPORTED",
                    f"Bucket axis {bucket.axis!r} differs from primary axis {primary_axis!r}",
                )
            if is_rocm_arch:
                if bucket.cooperative_grid:
                    raise LaunchTableError(
                        "LAUNCH_ROCM_UNSUPPORTED_FEATURE",
                        f"Bucket {bucket.kernel_symbol!r}: cooperativeGrid is not supported on ROCm",
                    )
                if bucket.pdl_enabled:
                    raise LaunchTableError(
                        "LAUNCH_ROCM_UNSUPPORTED_FEATURE",
                        f"Bucket {bucket.kernel_symbol!r}: pdlEnabled is not supported on ROCm",
                    )
                if tuple(bucket.cluster_dims) != (1, 1, 1):
                    raise LaunchTableError(
                        "LAUNCH_ROCM_UNSUPPORTED_FEATURE",
                        f"Bucket {bucket.kernel_symbol!r}: clusterDims {bucket.cluster_dims} must be (1, 1, 1) on ROCm",
                    )

        ordered = sorted(self.buckets, key=lambda b: b.min_inclusive)
        for prev, curr in itertools.pairwise(ordered):
            if prev.max_inclusive is None or curr.min_inclusive <= prev.max_inclusive:
                raise LaunchTableError(
                    "LAUNCH_BUCKET_OVERLAP",
                    f"Overlapping buckets on axis {primary_axis!r}: "
                    f"[{prev.min_inclusive}, {prev.max_inclusive}] vs "
                    f"[{curr.min_inclusive}, {curr.max_inclusive}]",
                )

    def select_bucket_index(self, axis_value: int) -> int | None:
        for idx, bucket in enumerate(self.buckets):
            if bucket.matches(axis_value):
                return idx
        return None

    def select_bucket(self, axis_value: int) -> LaunchBucket | None:
        idx = self.select_bucket_index(axis_value)
        return self.buckets[idx] if idx is not None else None

    def to_dict(self) -> dict[str, Any]:
        return {
            "schemaVersion": self.schema_version,
            "sourceDsl": self.source_dsl,
            "architecture": self.architecture,
            "minDriverVersion": self.min_driver_version,
            "toolkitVersion": self.toolkit_version,
            "maxWorkspaceBytes": self.max_workspace_bytes,
            "abiBinding": self.abi_binding.to_dict(),
            "specializationPredicates": [
                p.to_dict() for p in self.specialization_predicates
            ],
            "tmaDescriptors": [t.to_dict() for t in self.tma_descriptors],
            "buckets": [b.to_dict() for b in self.buckets],
        }

    def to_json(self) -> str:
        return json.dumps(self.to_dict(), indent=2, sort_keys=False)

    @classmethod
    def from_dict(
        cls, raw: Any, *, max_workspace_cap: int = MAX_DEFAULT_WORKSPACE_BYTES
    ) -> LaunchTable:
        obj = _require_mapping(raw, "LaunchTable")
        preds_raw = obj.get("specializationPredicates")
        tma_raw = obj.get("tmaDescriptors")
        buckets_raw = obj.get("buckets")
        if preds_raw is None:
            preds_raw = []
        if tma_raw is None:
            tma_raw = []
        if buckets_raw is None:
            buckets_raw = []
        if (
            not isinstance(preds_raw, list)
            or not isinstance(tma_raw, list)
            or not isinstance(buckets_raw, list)
        ):
            raise LaunchTableError(
                "LAUNCH_INVALID_TYPE",
                "specializationPredicates, tmaDescriptors, and buckets must be lists",
            )
        table = cls(
            schema_version=_require_str(
                obj.get("schemaVersion"),
                "LAUNCH_INVALID_SCHEMA_VERSION",
                "schemaVersion",
            ),
            source_dsl=_require_str(
                obj.get("sourceDsl"), "LAUNCH_INVALID_DSL", "sourceDsl"
            ),
            architecture=_require_str(
                obj.get("architecture"), "LAUNCH_INVALID_ARCH", "architecture"
            ),
            min_driver_version=_require_str(
                obj.get("minDriverVersion"),
                "LAUNCH_INVALID_DRIVER",
                "minDriverVersion",
            ),
            toolkit_version=_require_str(
                obj.get("toolkitVersion"), "LAUNCH_INVALID_TOOLKIT", "toolkitVersion"
            ),
            max_workspace_bytes=_require_int(
                obj.get("maxWorkspaceBytes", 0),
                "LAUNCH_INVALID_WORKSPACE",
                "maxWorkspaceBytes",
            ),
            abi_binding=AbiBinding.from_dict(obj.get("abiBinding")),
            specialization_predicates=tuple(
                SpecializationPredicate.from_dict(p) for p in preds_raw
            ),
            tma_descriptors=tuple(TmaDescriptorSpec.from_dict(t) for t in tma_raw),
            buckets=tuple(LaunchBucket.from_dict(b) for b in buckets_raw),
        )
        table.validate(max_workspace_cap=max_workspace_cap)
        return table

    @classmethod
    def from_json(
        cls, text: str, *, max_workspace_cap: int = MAX_DEFAULT_WORKSPACE_BYTES
    ) -> LaunchTable:
        try:
            raw = json.loads(text)
        except json.JSONDecodeError as exc:
            raise LaunchTableError(
                "LAUNCH_INVALID_JSON", f"Invalid JSON: {exc.msg}"
            ) from exc
        return cls.from_dict(raw, max_workspace_cap=max_workspace_cap)


# ---------------------------------------------------------------------------
# Pre-Packed Kernarg Buffer Planner
# ---------------------------------------------------------------------------


_KERNARG_KIND_IDS: dict[str, int] = {
    "input_ptr": 0,
    "output_ptr": 1,
    "scalar": 2,
    "dim_input": 3,
    "dim_output": 4,
    "stride_input": 5,
    "stride_output": 6,
    "workspace_ptr": 7,
    "triton_global_scratch": 8,
    "triton_profile_scratch": 9,
    "tma_desc": 10,
}


@dataclass(frozen=True)
class KernargSlot:
    """Pre-compiled packing instruction for one kernarg slot."""

    offset: int
    size: int
    struct_fmt: str
    kind: str
    index: int = 0
    dim: int = 0
    key: str = ""


@dataclass(frozen=True)
class KernargPackPlan:
    """Reusable pre-compiled plan for packing runtime args into a byte buffer."""

    total_bytes: int
    slots: tuple[KernargSlot, ...]
    _compiled_ops: tuple[tuple[int, int, int, int, str, Callable[..., Any]], ...] = (
        field(default=(), init=False, repr=False, compare=False)
    )

    def __post_init__(self) -> None:
        ops = tuple(
            (
                _KERNARG_KIND_IDS.get(slot.kind, 10),
                slot.offset,
                slot.index,
                slot.dim,
                slot.key,
                struct.Struct(slot.struct_fmt).pack_into,
            )
            for slot in self.slots
        )
        object.__setattr__(self, "_compiled_ops", ops)

    def pack_into(
        self,
        buf: Any,
        *,
        input_ptrs: tuple[int, ...] = (),
        output_ptrs: tuple[int, ...] = (),
        scalars: Mapping[str, int | float] | None = None,
        input_shapes: tuple[tuple[int, ...], ...] = (),
        output_shapes: tuple[tuple[int, ...], ...] = (),
        input_strides: tuple[tuple[int, ...], ...] = (),
        output_strides: tuple[tuple[int, ...], ...] = (),
        workspace_ptr: int = 0,
        global_scratch_ptr: int = 0,
        profile_scratch_ptr: int = 0,
        tma_bytes: Mapping[str, bytes] | None = None,
    ) -> None:
        sc = scalars if scalars is not None else {}
        tma = tma_bytes if tma_bytes is not None else {}
        for kind_id, offset, index, dim, key, pack_fn in self._compiled_ops:
            if kind_id == 0:
                val: Any = input_ptrs[index]
            elif kind_id == 1:
                val = output_ptrs[index]
            elif kind_id == 2:
                val = sc[key]
            elif kind_id == 3:
                val = input_shapes[index][dim]
            elif kind_id == 4:
                val = output_shapes[index][dim]
            elif kind_id == 5:
                val = input_strides[index][dim]
            elif kind_id == 6:
                val = output_strides[index][dim]
            elif kind_id == 7:
                val = workspace_ptr
            elif kind_id == 8:
                val = global_scratch_ptr
            elif kind_id == 9:
                val = profile_scratch_ptr
            else:
                val = tma[key]
            pack_fn(buf, offset, val)


def build_kernarg_pack_plan(bucket: LaunchBucket, abi: AbiBinding) -> KernargPackPlan:
    """Build a pre-compiled ``KernargPackPlan`` from a validated bucket and ABI binding."""
    scalar_map = {s.name: s.kind for s in abi.scalars}
    slots: list[KernargSlot] = []
    total_bytes = 0

    for param in sorted(bucket.kernel_params, key=lambda p: p.offset):
        total_bytes = max(total_bytes, param.offset + param.size)
        src = param.source
        ptr_match = _PTR_SOURCE_RE.match(src)
        if ptr_match:
            slots.append(
                KernargSlot(
                    offset=param.offset,
                    size=param.size,
                    struct_fmt="<Q",
                    kind=ptr_match.group(1),
                    index=int(ptr_match.group(2)),
                )
            )
            continue
        if src in ("workspace_ptr", "triton_global_scratch", "triton_profile_scratch"):
            slots.append(
                KernargSlot(
                    offset=param.offset, size=param.size, struct_fmt="<Q", kind=src
                )
            )
            continue
        if src.startswith("scalar:"):
            sname = src.split(":", 1)[1]
            fmt, _ = _SCALAR_STRUCT_FORMAT[scalar_map[sname]]
            slots.append(
                KernargSlot(
                    offset=param.offset,
                    size=param.size,
                    struct_fmt=fmt,
                    kind="scalar",
                    key=sname,
                )
            )
            continue
        dim_match = _DIM_STRIDE_SOURCE_RE.match(src)
        if dim_match:
            mode, group, idx_s, dim_s = dim_match.groups()
            fmt = "<I" if param.size == 4 else "<q"
            slots.append(
                KernargSlot(
                    offset=param.offset,
                    size=param.size,
                    struct_fmt=fmt,
                    kind=f"{mode}_{group}",
                    index=int(idx_s),
                    dim=int(dim_s),
                )
            )
            continue
        tname = src.split(":", 1)[1]
        slots.append(
            KernargSlot(
                offset=param.offset,
                size=128,
                struct_fmt="128s",
                kind="tma_desc",
                key=tname,
            )
        )

    return KernargPackPlan(total_bytes=total_bytes, slots=tuple(slots))


# ---------------------------------------------------------------------------
# CUDA Launch Config & Attribute C Structs
# ---------------------------------------------------------------------------


class _CUClusterDim(ctypes.Structure):
    _fields_ = [("x", ctypes.c_uint), ("y", ctypes.c_uint), ("z", ctypes.c_uint)]


class _CULaunchAttributeValue(ctypes.Union):
    _fields_ = [
        ("pad", ctypes.c_char * 64),
        ("cooperative", ctypes.c_int),
        ("clusterDim", _CUClusterDim),
        ("programmaticStreamSerializationAllowed", ctypes.c_int),
    ]


class CULaunchAttribute(ctypes.Structure):
    """CUDA 12+/13+ ``CUlaunchAttribute`` layout."""

    _fields_ = [
        ("id", ctypes.c_int),
        ("pad", ctypes.c_char * 4),
        ("value", _CULaunchAttributeValue),
    ]


class CULaunchConfig(ctypes.Structure):
    """CUDA 12+/13+ ``CUlaunchConfig`` layout for ``cuLaunchKernelEx``."""

    _fields_ = [
        ("gridDimX", ctypes.c_uint),
        ("gridDimY", ctypes.c_uint),
        ("gridDimZ", ctypes.c_uint),
        ("blockDimX", ctypes.c_uint),
        ("blockDimY", ctypes.c_uint),
        ("blockDimZ", ctypes.c_uint),
        ("sharedMemBytes", ctypes.c_uint),
        ("hStream", ctypes.c_void_p),
        ("attrs", ctypes.c_void_p),
        ("numAttrs", ctypes.c_uint),
    ]


# ---------------------------------------------------------------------------
# Persistent Per-Device Workspace Registry
# ---------------------------------------------------------------------------


@dataclass(frozen=True)
class _SharedWorkspace:
    holder: Any
    data_ptr: int
    num_bytes: int


_DEVICE_WORKSPACE_LOCK = threading.Lock()
_DEVICE_WORKSPACES: dict[int, _SharedWorkspace] = {}
_RETIRED_DEVICE_WORKSPACES: list[_SharedWorkspace] = []


def get_max_kernel_workspace_bytes(
    env: Mapping[str, str] | None = None,
) -> int:
    """Resolve ``GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES`` (default 64 MiB), failing closed on invalid values."""
    source = os.environ if env is None else env
    raw = str(source.get(ENV_KERNEL_MAX_WORKSPACE_BYTES, "") or "").strip()
    if not raw:
        return MAX_DEFAULT_WORKSPACE_BYTES
    try:
        parsed = int(raw, 10)
    except ValueError as exc:
        raise ValueError(
            f"{ENV_KERNEL_MAX_WORKSPACE_BYTES} must be a non-negative integer, got {raw!r}"
        ) from exc
    if parsed < 0:
        raise ValueError(
            f"{ENV_KERNEL_MAX_WORKSPACE_BYTES} must not be negative, got {parsed}"
        )
    return parsed


def get_device_workspace(device_id: int = 0) -> tuple[Any, int, int]:
    """Return ``(holder, data_ptr, num_bytes)`` for a preallocated per-device workspace."""
    with _DEVICE_WORKSPACE_LOCK:
        ws = _DEVICE_WORKSPACES.get(int(device_id))
        if ws is None:
            return None, 0, 0
        return ws.holder, ws.data_ptr, ws.num_bytes


def preallocate_device_workspace(
    device_id: int,
    max_bytes: int,
    *,
    max_workspace_cap: int | None = None,
    torch_module: Any | None = None,
    allocator: Callable[[int, int], tuple[Any, int]] | None = None,
) -> tuple[Any, int, int]:
    """Preallocate ONE persistent uint8 workspace buffer per device before KV profiling.

    Reuses an existing workspace when already sized ``>= capped``. Returns
    ``(holder, data_ptr, allocated_bytes)``.
    """
    dev = int(device_id)
    cap = (
        get_max_kernel_workspace_bytes()
        if max_workspace_cap is None
        else max(0, int(max_workspace_cap))
    )
    capped = min(max(0, int(max_bytes)), cap)
    with _DEVICE_WORKSPACE_LOCK:
        existing = _DEVICE_WORKSPACES.get(dev)
        if capped <= 0:
            if existing is not None:
                return existing.holder, existing.data_ptr, existing.num_bytes
            return None, 0, 0
        if existing is not None and existing.num_bytes >= capped:
            return existing.holder, existing.data_ptr, existing.num_bytes

        if allocator is not None:
            holder, ptr = allocator(capped, dev)
        else:
            mod = torch_module
            if mod is None:  # pragma: no cover - runtime torch import
                import torch as _torch

                mod = _torch
            holder = mod.empty((capped,), dtype=mod.uint8, device=f"cuda:{dev}")
            ptr = int(holder.data_ptr())
        ws = _SharedWorkspace(holder=holder, data_ptr=int(ptr), num_bytes=capped)
        if existing is not None:
            _RETIRED_DEVICE_WORKSPACES.append(existing)
        _DEVICE_WORKSPACES[dev] = ws
        return ws.holder, ws.data_ptr, ws.num_bytes


def reset_device_workspaces() -> None:
    """Clear process-global persistent per-device workspace registry (test isolation)."""
    with _DEVICE_WORKSPACE_LOCK:
        _DEVICE_WORKSPACES.clear()
        _RETIRED_DEVICE_WORKSPACES.clear()


# ---------------------------------------------------------------------------
# Helpers: Stream Handle, Dtype Normalization, Strict Contiguity
# ---------------------------------------------------------------------------


_DTYPE_OBJ_CACHE: dict[Any, str] = {}


def canonical_dlpack_dtype(raw_dtype: Any) -> str:
    """Normalize a PyTorch/string dtype into a ``gpustack-kernel-launch/v1`` DLPack code."""
    try:
        cached = _DTYPE_OBJ_CACHE.get(raw_dtype)
        if cached is not None:
            return cached
    except TypeError:
        cached = None
    text = str(raw_dtype).strip().lower().removeprefix("torch.").removeprefix("c10::")
    out = _DLPACK_DTYPE_ALIASES.get(text, text)
    if len(_DTYPE_OBJ_CACHE) < 128:
        with contextlib.suppress(TypeError):
            _DTYPE_OBJ_CACHE[raw_dtype] = out
    return out


def is_strictly_contiguous(shape: Sequence[int], strides: Sequence[int]) -> bool:
    """Compute true row-major contiguity from ``(shape, strides)``.

    Deliberately does not trust PyTorch's ``Tensor.is_contiguous()``, which ignores
    arbitrary strides on size-1 dimensions.
    """
    if len(shape) != len(strides):
        return False
    if not shape or any(d == 0 for d in shape):
        return True
    expected = 1
    for dim, stride in zip(reversed(shape), reversed(strides), strict=True):
        if stride != expected:
            return False
        expected *= dim
    return True


def get_current_raw_stream(device_idx: int, torch_module: Any | None = None) -> int:
    """Fetch the current raw CUDA/HIP stream pointer using the zero-overhead C-API path."""
    mod = torch_module
    if mod is None:  # pragma: no cover - optional runtime torch import
        try:
            import torch as _torch

            mod = _torch
        except ImportError:
            return 0
    c_mod = getattr(mod, "_C", None)
    fast_fn = (
        getattr(c_mod, "_cuda_getCurrentRawStream", None) if c_mod is not None else None
    )
    if callable(fast_fn):
        return int(fast_fn(int(device_idx)))
    cuda_mod = getattr(mod, "cuda", None)
    cur_fn = getattr(cuda_mod, "current_stream", None) if cuda_mod is not None else None
    if callable(cur_fn):
        stream_obj = cur_fn(int(device_idx))
        return int(getattr(stream_obj, "cuda_stream", 0))
    return 0


# ---------------------------------------------------------------------------
# Driver Backend Protocol & Concrete CUDA / HIP Backends
# ---------------------------------------------------------------------------


class DriverBackend(Protocol):
    """Abstract CUDA Driver / HIP Module backend (injectable for GPU-less tests)."""

    platform: str

    def module_load_data(self, binary_bytes: bytes) -> tuple[int, int]: ...

    def module_get_function(
        self, module_handle: int, symbol: str
    ) -> tuple[int, int]: ...

    def materialize_function(self, func_handle: int) -> int: ...

    def set_max_dynamic_smem(self, func_handle: int, smem_bytes: int) -> int: ...

    def encode_tma_descriptor(
        self,
        *,
        spec: TmaDescriptorSpec,
        data_ptr: int,
        dtype: str,
        shape: tuple[int, ...],
        strides: tuple[int, ...],
        elem_bytes: int,
    ) -> tuple[int, bytes]: ...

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
    ) -> int: ...


class CudaDriverBackend:
    """Thin ctypes wrapper around ``libcuda.so.1`` without ``cudaGetLastError`` calls."""

    platform = "cuda"
    _supports_kernel_params: bool = True

    def __init__(self, *, use_launch_ex: bool = True, lib: Any | None = None) -> None:
        self._lib = lib if lib is not None else ctypes.CDLL("libcuda.so.1")
        is_real_cdll = isinstance(self._lib, ctypes.CDLL)

        self._cuModuleLoadData = self._lib.cuModuleLoadData
        self._cuModuleGetFunction = self._lib.cuModuleGetFunction
        self._cuFuncGetAttribute = getattr(self._lib, "cuFuncGetAttribute", None)
        self._cuFuncSetAttribute = self._lib.cuFuncSetAttribute
        self._cuLaunchKernel = self._lib.cuLaunchKernel
        self._cuLaunchKernelEx = getattr(self._lib, "cuLaunchKernelEx", None)
        self._cuTensorMapEncodeTiled = getattr(
            self._lib, "cuTensorMapEncodeTiled", None
        )

        if is_real_cdll:  # pragma: no cover - live libcuda.so.1 ctypes signatures
            self._cuModuleLoadData.argtypes = [
                ctypes.POINTER(ctypes.c_void_p),
                ctypes.c_void_p,
            ]
            self._cuModuleLoadData.restype = ctypes.c_int

            self._cuModuleGetFunction.argtypes = [
                ctypes.POINTER(ctypes.c_void_p),
                ctypes.c_void_p,
                ctypes.c_char_p,
            ]
            self._cuModuleGetFunction.restype = ctypes.c_int

            if self._cuFuncGetAttribute is not None:
                self._cuFuncGetAttribute.argtypes = [
                    ctypes.POINTER(ctypes.c_int),
                    ctypes.c_int,
                    ctypes.c_void_p,
                ]
                self._cuFuncGetAttribute.restype = ctypes.c_int

            self._cuFuncSetAttribute.argtypes = [
                ctypes.c_void_p,
                ctypes.c_int,
                ctypes.c_int,
            ]
            self._cuFuncSetAttribute.restype = ctypes.c_int

            self._cuLaunchKernel.argtypes = [
                ctypes.c_void_p,
                ctypes.c_uint,
                ctypes.c_uint,
                ctypes.c_uint,
                ctypes.c_uint,
                ctypes.c_uint,
                ctypes.c_uint,
                ctypes.c_uint,
                ctypes.c_void_p,
                ctypes.c_void_p,
                ctypes.c_void_p,
            ]
            self._cuLaunchKernel.restype = ctypes.c_int

            if self._cuLaunchKernelEx is not None:
                self._cuLaunchKernelEx.argtypes = [
                    ctypes.POINTER(CULaunchConfig),
                    ctypes.c_void_p,
                    ctypes.c_void_p,
                    ctypes.c_void_p,
                ]
                self._cuLaunchKernelEx.restype = ctypes.c_int

            if self._cuTensorMapEncodeTiled is not None:
                self._cuTensorMapEncodeTiled.argtypes = [
                    ctypes.c_void_p,
                    ctypes.c_int,
                    ctypes.c_uint32,
                    ctypes.c_void_p,
                    ctypes.POINTER(ctypes.c_uint64),
                    ctypes.POINTER(ctypes.c_uint64),
                    ctypes.POINTER(ctypes.c_uint32),
                    ctypes.POINTER(ctypes.c_uint32),
                    ctypes.c_int,
                    ctypes.c_int,
                    ctypes.c_int,
                    ctypes.c_int,
                ]
                self._cuTensorMapEncodeTiled.restype = ctypes.c_int

        self._use_launch_ex = bool(use_launch_ex and self._cuLaunchKernelEx is not None)

    def module_load_data(self, binary_bytes: bytes) -> tuple[int, int]:
        mod = ctypes.c_void_p()
        raw = ctypes.create_string_buffer(binary_bytes)
        status = int(
            self._cuModuleLoadData(ctypes.byref(mod), ctypes.cast(raw, ctypes.c_void_p))
        )
        return status, int(mod.value or 0)

    def module_get_function(self, module_handle: int, symbol: str) -> tuple[int, int]:
        func = ctypes.c_void_p()
        status = int(
            self._cuModuleGetFunction(
                ctypes.byref(func),
                ctypes.c_void_p(module_handle),
                symbol.encode("utf-8"),
            )
        )
        return status, int(func.value or 0)

    def materialize_function(self, func_handle: int) -> int:
        """Eagerly materialize function under ``CUDA_MODULE_LOADING=LAZY``."""
        if self._cuFuncGetAttribute is None:
            return 0
        out_val = ctypes.c_int(0)
        return int(
            self._cuFuncGetAttribute(
                ctypes.byref(out_val),
                CU_FUNC_ATTRIBUTE_MAX_THREADS_PER_BLOCK,
                ctypes.c_void_p(func_handle),
            )
        )

    def set_max_dynamic_smem(self, func_handle: int, smem_bytes: int) -> int:
        return int(
            self._cuFuncSetAttribute(
                ctypes.c_void_p(func_handle),
                CU_FUNC_ATTRIBUTE_MAX_DYNAMIC_SHARED_SIZE_BYTES,
                int(smem_bytes),
            )
        )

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
        """Encode a fresh 128-byte ``CUtensorMap`` on the host via ``cuTensorMapEncodeTiled``."""
        if self._cuTensorMapEncodeTiled is None:
            return 1, b""
        tma_dtype = _CU_TENSOR_MAP_DATA_TYPE.get(dtype)
        if tma_dtype is None or len(shape) != spec.rank or len(strides) != spec.rank:
            return 1, b""
        rev_dims = list(reversed(shape))
        rev_strides_bytes = [int(s) * int(elem_bytes) for s in reversed(strides)]
        rev_box = list(reversed(spec.box_dims))

        rank = spec.rank
        global_dim = (ctypes.c_uint64 * rank)(*rev_dims)
        stride_count = max(1, rank - 1)
        outer_strides = rev_strides_bytes[1:] if rank > 1 else [0]
        global_strides = (ctypes.c_uint64 * stride_count)(*outer_strides)
        box_dim = (ctypes.c_uint32 * rank)(*rev_box)
        elem_strides = (ctypes.c_uint32 * rank)(*([1] * rank))

        raw_buf = (ctypes.c_uint8 * 192)()
        base_addr = ctypes.addressof(raw_buf)
        aligned_offset = (64 - (base_addr % 64)) % 64
        tmap_ptr = ctypes.c_void_p(base_addr + aligned_offset)

        status = int(
            self._cuTensorMapEncodeTiled(
                tmap_ptr,
                tma_dtype,
                rank,
                ctypes.c_void_p(data_ptr),
                global_dim,
                global_strides,
                box_dim,
                elem_strides,
                _CU_TENSOR_MAP_INTERLEAVE[spec.interleave],
                _CU_TENSOR_MAP_SWIZZLE[spec.swizzle],
                _CU_TENSOR_MAP_L2_PROMOTION[spec.l2_promotion],
                _CU_TENSOR_MAP_OOB_FILL[spec.oob_fill],
            )
        )
        if status != 0:
            return status, b""
        return 0, bytes(raw_buf[aligned_offset : aligned_offset + 128])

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
        kernel_params: Any = None,
    ) -> int:
        if self._use_launch_ex and cuda_config is not None:
            cuda_config.gridDimX = gx
            cuda_config.gridDimY = gy
            cuda_config.gridDimZ = gz
            cuda_config.blockDimX = bx
            cuda_config.blockDimY = by
            cuda_config.blockDimZ = bz
            cuda_config.sharedMemBytes = smem
            cuda_config.hStream = stream_ptr
            attr_scratch = None
            n_attrs = 0
            if tuple(cluster_dims) != (1, 1, 1) or cooperative_grid or pdl_enabled:
                attr_scratch = (CULaunchAttribute * 3)()
                if tuple(cluster_dims) != (1, 1, 1):
                    attr = attr_scratch[n_attrs]
                    attr.id = CU_LAUNCH_ATTRIBUTE_CLUSTER_DIMENSION
                    attr.value.clusterDim.x = cluster_dims[0]
                    attr.value.clusterDim.y = cluster_dims[1]
                    attr.value.clusterDim.z = cluster_dims[2]
                    n_attrs += 1
                if cooperative_grid:
                    attr = attr_scratch[n_attrs]
                    attr.id = CU_LAUNCH_ATTRIBUTE_COOPERATIVE
                    attr.value.cooperative = 1
                    n_attrs += 1
                if pdl_enabled:
                    attr = attr_scratch[n_attrs]
                    attr.id = CU_LAUNCH_ATTRIBUTE_PROGRAMMATIC_STREAM_SERIALIZATION
                    attr.value.programmaticStreamSerializationAllowed = 1
                    n_attrs += 1
            cuda_config.attrs = (
                ctypes.addressof(attr_scratch)
                if attr_scratch is not None and n_attrs > 0
                else None
            )
            cuda_config.numAttrs = n_attrs
            # CUDA Driver rejects CU_LAUNCH_PARAM_BUFFER_POINTER (extra) with
            # CU_LAUNCH_ATTRIBUTE_COOPERATIVE during CUDA Graph stream capture
            # (CUDA_ERROR_INVALID_VALUE), whereas kernelParams succeeds in both
            # eager execution and CUDA Graph capture/replay.
            if cooperative_grid and kernel_params is not None:
                return int(
                    self._cuLaunchKernelEx(
                        ctypes.byref(cuda_config), func_handle, kernel_params, None
                    )
                )
            return int(
                self._cuLaunchKernelEx(
                    ctypes.byref(cuda_config), func_handle, None, extra
                )
            )
        if tuple(cluster_dims) != (1, 1, 1) or cooperative_grid or pdl_enabled:
            return 1  # CUDA_ERROR_INVALID_VALUE
        return int(
            self._cuLaunchKernel(
                func_handle, gx, gy, gz, bx, by, bz, smem, stream_ptr, None, extra
            )
        )


class HipRuntimeBackend:
    """Thin ctypes wrapper around ``libamdhip64.so`` without ``hipGetLastError`` calls."""

    platform = "rocm"

    def __init__(self, *, lib: Any | None = None) -> None:
        self._lib = lib if lib is not None else ctypes.CDLL("libamdhip64.so")
        is_real_cdll = isinstance(self._lib, ctypes.CDLL)

        self._hipModuleLoadData = self._lib.hipModuleLoadData
        self._hipModuleGetFunction = self._lib.hipModuleGetFunction
        self._hipModuleLaunchKernel = self._lib.hipModuleLaunchKernel

        if is_real_cdll:  # pragma: no cover - live libamdhip64.so ctypes signatures
            self._hipModuleLoadData.argtypes = [
                ctypes.POINTER(ctypes.c_void_p),
                ctypes.c_void_p,
            ]
            self._hipModuleLoadData.restype = ctypes.c_int

            self._hipModuleGetFunction.argtypes = [
                ctypes.POINTER(ctypes.c_void_p),
                ctypes.c_void_p,
                ctypes.c_char_p,
            ]
            self._hipModuleGetFunction.restype = ctypes.c_int

            self._hipModuleLaunchKernel.argtypes = [
                ctypes.c_void_p,
                ctypes.c_uint,
                ctypes.c_uint,
                ctypes.c_uint,
                ctypes.c_uint,
                ctypes.c_uint,
                ctypes.c_uint,
                ctypes.c_uint,
                ctypes.c_void_p,
                ctypes.c_void_p,
                ctypes.c_void_p,
            ]
            self._hipModuleLaunchKernel.restype = ctypes.c_int

    def module_load_data(self, binary_bytes: bytes) -> tuple[int, int]:
        mod = ctypes.c_void_p()
        raw = ctypes.create_string_buffer(binary_bytes)
        status = int(
            self._hipModuleLoadData(
                ctypes.byref(mod), ctypes.cast(raw, ctypes.c_void_p)
            )
        )
        return status, int(mod.value or 0)

    def module_get_function(self, module_handle: int, symbol: str) -> tuple[int, int]:
        func = ctypes.c_void_p()
        status = int(
            self._hipModuleGetFunction(
                ctypes.byref(func),
                ctypes.c_void_p(module_handle),
                symbol.encode("utf-8"),
            )
        )
        return status, int(func.value or 0)

    def materialize_function(self, func_handle: int) -> int:
        del func_handle
        return 0

    def set_max_dynamic_smem(self, func_handle: int, smem_bytes: int) -> int:
        del func_handle, smem_bytes
        return 0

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
        del spec, data_ptr, dtype, shape, strides, elem_bytes
        return 1, b""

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
        del cuda_config
        if cooperative_grid or pdl_enabled or tuple(cluster_dims) != (1, 1, 1):
            return 1
        return int(
            self._hipModuleLaunchKernel(
                func_handle, gx, gy, gz, bx, by, bz, smem, stream_ptr, None, extra
            )
        )


# ---------------------------------------------------------------------------
# Trusted Per-Device Launcher State & Dispatch Telemetry
# ---------------------------------------------------------------------------


@dataclass
class DeviceLaunchStats:
    """Per-launcher dispatch telemetry counters."""

    eager_hits: int = 0
    graph_bound_replays: int = 0
    shape_mismatches: int = 0
    runtime_fallbacks: int = 0

    def to_dict(self) -> dict[str, int]:
        return {
            "eager_hits": self.eager_hits,
            "graph_bound_replays": self.graph_bound_replays,
            "shape_mismatches": self.shape_mismatches,
            "runtime_fallbacks": self.runtime_fallbacks,
        }


@dataclass(frozen=True)
class LaunchResult:
    """Structured launch result returned by ``DeviceLauncher.launch_tensors``."""

    ok: bool
    fallback: bool = False
    noop: bool = False
    bucket_index: int | None = None
    reason: Literal["shape_mismatches", "runtime_fallbacks"] | None = None
    detail: str | None = None
    driver_status: int = 0


@dataclass
class _BucketSlot:
    bucket: LaunchBucket
    func_handle: int
    pack_plan: KernargPackPlan


@dataclass
class _CachedKernargEntry:
    buffer: Any
    size_c: ctypes.c_size_t
    extra: Any
    cuda_config: CULaunchConfig | None
    kernel_params: Any = None


@dataclass
class _DeviceState:
    device_id: int
    module_handle: int
    slots: dict[int, _BucketSlot]
    workspace_holder: Any = None
    workspace_ptr: int = 0
    workspace_bytes: int = 0
    kernarg_cache: dict[tuple[Any, ...], _CachedKernargEntry] = field(
        default_factory=dict
    )
    lock: threading.Lock = field(default_factory=threading.Lock)


@dataclass(frozen=True)
class _TensorRange:
    storage_key: int
    start_byte: int
    end_byte: int
    shape: tuple[int, ...]
    strides: tuple[int, ...]
    elem_bytes: int


def _tensor_shape(tensor: Any) -> tuple[int, ...]:
    s = tensor.shape
    return s if type(s) is tuple else tuple(s)


def _tensor_strides(tensor: Any, shape: tuple[int, ...]) -> tuple[int, ...]:
    stride_fn = getattr(tensor, "stride", None)
    if callable(stride_fn):
        st_raw = stride_fn()
        return st_raw if type(st_raw) is tuple else tuple(st_raw)
    st = [1] * len(shape)
    acc = 1
    for i in range(len(shape) - 1, -1, -1):
        st[i] = acc
        acc *= max(1, shape[i])
    return tuple(st)


def _tensor_elem_bytes(tensor: Any, dlpack_dtype: str) -> int:
    elem_fn = getattr(tensor, "element_size", None)
    if callable(elem_fn):
        return int(elem_fn())
    return DLPACK_DTYPE_BYTES.get(dlpack_dtype, 4)


def _tensor_byte_range(
    tensor: Any,
    shape: tuple[int, ...],
    strides: tuple[int, ...],
    elem_bytes: int,
) -> _TensorRange | None:
    """Compute tensor storage address range with ``int64`` overflow validation."""
    if elem_bytes <= 0:
        raise OverflowError("Non-positive element byte size")
    ndim = len(shape)
    if ndim == 2:
        d0, d1 = shape
        s0, s1 = strides
        if d0 < 0 or d1 < 0 or d0 > INT64_MAX or d1 > INT64_MAX:
            raise OverflowError(f"Dimension outside int64 bounds: {shape}")
        numel = d0 * d1
        if numel > INT64_MAX:
            raise OverflowError(f"Tensor numel overflowed int64 bounds: {numel}")
        if numel == 0:
            return None
        if s0 < 0 or s1 < 0 or s0 > INT64_MAX or s1 > INT64_MAX:
            raise OverflowError(f"Stride outside int64 bounds: {strides}")
        max_elem_offset = (d0 - 1) * s0 + (d1 - 1) * s1
        if max_elem_offset > INT64_MAX:
            raise OverflowError(
                f"Element extent overflowed int64 bounds: {max_elem_offset}"
            )
    elif ndim == 1:
        d0 = shape[0]
        s0 = strides[0]
        if d0 < 0 or d0 > INT64_MAX:
            raise OverflowError(f"Dimension {d0} outside int64 bounds")
        if d0 == 0:
            return None
        if s0 < 0 or s0 > INT64_MAX:
            raise OverflowError(f"Stride {s0} outside int64 bounds")
        max_elem_offset = (d0 - 1) * s0
        if max_elem_offset > INT64_MAX:
            raise OverflowError(
                f"Element extent overflowed int64 bounds: {max_elem_offset}"
            )
    else:
        numel = 1
        for dim in shape:
            if dim < 0 or dim > INT64_MAX:
                raise OverflowError(f"Dimension {dim} outside int64 bounds")
            numel *= dim
            if numel > INT64_MAX:
                raise OverflowError(f"Tensor numel overflowed int64 bounds: {numel}")
        if numel == 0:
            return None

        max_elem_offset = 0
        for dim, stride in zip(shape, strides, strict=True):
            if stride < 0 or stride > INT64_MAX:
                raise OverflowError(f"Stride {stride} outside int64 bounds")
            term = (dim - 1) * stride
            max_elem_offset += term
            if max_elem_offset > INT64_MAX:
                raise OverflowError(
                    f"Element extent overflowed int64 bounds: {max_elem_offset}"
                )

    span_bytes = (max_elem_offset + 1) * elem_bytes
    if span_bytes > INT64_MAX:
        raise OverflowError(f"Byte span overflowed int64 bounds: {span_bytes}")

    base_ptr = int(tensor.data_ptr())
    end_ptr = base_ptr + span_bytes
    if base_ptr < 0 or end_ptr > INT64_MAX:
        raise OverflowError(
            f"Address range overflowed int64 bounds: {base_ptr}..{end_ptr}"
        )

    storage_fn = getattr(tensor, "untyped_storage", None)
    if callable(storage_fn):
        storage = storage_fn()
        storage_key = int(storage.data_ptr())
    else:
        storage_key = base_ptr
    return _TensorRange(
        storage_key=storage_key,
        start_byte=base_ptr,
        end_byte=end_ptr,
        shape=shape,
        strides=strides,
        elem_bytes=elem_bytes,
    )


def _disjoint_strided_column_slices(a: _TensorRange, b: _TensorRange) -> bool:
    """Detect disjoint interleaved slices (such as ``qkv.split(..., dim=-1)``)."""
    if (
        a.storage_key != b.storage_key
        or len(a.shape) < 2
        or len(a.shape) != len(b.shape)
        or a.shape[:-1] != b.shape[:-1]
        or a.strides[:-1] != b.strides[:-1]
    ):
        return False
    outer_stride_bytes = a.strides[-2] * a.elem_bytes
    if (
        outer_stride_bytes <= 0
        or a.strides[-2] * a.elem_bytes != b.strides[-2] * b.elem_bytes
    ):
        return False
    span_a = ((a.shape[-1] - 1) * a.strides[-1] + 1) * a.elem_bytes
    span_b = ((b.shape[-1] - 1) * b.strides[-1] + 1) * b.elem_bytes
    if (
        span_a <= 0
        or span_b <= 0
        or span_a > outer_stride_bytes
        or span_b > outer_stride_bytes
    ):
        return False
    # Ensure all outer dims walk non-overlapping stride steps.
    for dim, stride in zip(a.shape[:-1], a.strides[:-1], strict=True):
        if dim > 1 and stride * a.elem_bytes < outer_stride_bytes:
            return False
    if a.start_byte <= b.start_byte:
        first_span, second_span = span_a, span_b
        delta = b.start_byte - a.start_byte
    else:
        first_span, second_span = span_b, span_a
        delta = a.start_byte - b.start_byte
    if delta >= outer_stride_bytes:
        return False
    return delta >= first_span and (delta + second_span) <= outer_stride_bytes


def _ranges_overlap(a: _TensorRange | None, b: _TensorRange | None) -> bool:
    if a is None or b is None:
        return False
    if not (a.start_byte < b.end_byte and b.start_byte < a.end_byte):
        return False
    return not _disjoint_strided_column_slices(a, b)


class DeviceLauncher:
    """Trusted per-device CUDA/HIP launcher for ``gpustack-kernel-launch/v1`` artifacts."""

    def __init__(
        self,
        table: LaunchTable,
        *,
        binary_bytes: bytes | None = None,
        binary_path: Path | None = None,
        backend: DriverBackend | None = None,
        workspace_allocator: Callable[[int, int], tuple[Any, int]] | None = None,
        max_workspace_cap: int | None = None,
        torch_module: Any | None = None,
        max_cache_entries: int = 256,
        use_shared_workspace: bool = True,
    ) -> None:
        eff_cap = (
            get_max_kernel_workspace_bytes()
            if max_workspace_cap is None
            else int(max_workspace_cap)
        )
        table.validate(max_workspace_cap=eff_cap)
        if binary_bytes is None and binary_path is None:
            raise ValueError(
                "DeviceLauncher requires either binary_bytes or binary_path"
            )
        self.table = table
        self._binary_bytes = binary_bytes
        self._binary_path = Path(binary_path) if binary_path is not None else None
        self._backend = backend
        self._workspace_allocator = workspace_allocator
        self._max_workspace_cap = eff_cap
        self._torch_module = torch_module
        self._max_cache_entries = max(1, int(max_cache_entries))
        self._use_shared_workspace = bool(
            use_shared_workspace and workspace_allocator is None
        )
        self._init_lock = threading.Lock()
        self._devices: dict[int, _DeviceState] = {}
        self.stats = DeviceLaunchStats()
        self._has_workspace = bool(table.max_workspace_bytes > 0)
        self._compiled_predicates: tuple[
            tuple[
                bool,
                int,
                str,
                int | None,
                int | None,
                int | None,
                int | str | None,
                str,
            ],
            ...,
        ] = tuple(
            (
                pred.target.startswith("output:"),
                int(pred.target.split(":", 1)[1]),
                pred.kind,
                pred.align_bytes,
                pred.dim,
                pred.divisor,
                pred.value,
                pred.target,
            )
            for pred in table.specialization_predicates
        )
        self._has_aliases = any(
            o.alias_of is not None for o in table.abi_binding.outputs
        )
        self._raw_stream_fn: Callable[[int], int] | None = None
        if torch_module is not None:
            c_mod = getattr(torch_module, "_C", None)
            fast_fn = (
                getattr(c_mod, "_cuda_getCurrentRawStream", None)
                if c_mod is not None
                else None
            )
            if callable(fast_fn):
                self._raw_stream_fn = fast_fn
        self._compiled_bucket_exprs: tuple[
            tuple[
                tuple[int | None, str | None, str],
                tuple[int | None, str | None, str],
                tuple[int | None, str | None, str],
                tuple[int | None, str | None, str],
            ],
            ...,
        ] = tuple(
            (
                self._compile_expr_hint(b.grid_expr[0], b.axis),
                self._compile_expr_hint(b.grid_expr[1], b.axis),
                self._compile_expr_hint(b.grid_expr[2], b.axis),
                self._compile_expr_hint(b.workspace_bytes_expr, b.axis),
            )
            for b in table.buckets
        )

    @staticmethod
    def _compile_expr_hint(expr: str, axis: str) -> tuple[int | None, str | None, str]:
        stripped = expr.strip()
        if stripped.isascii() and stripped.isdigit() and len(stripped) <= 19:
            return int(stripped), None, expr
        if stripped == axis:
            return None, axis, expr
        return None, None, expr

    @staticmethod
    def _eval_expr_hint(
        hint: tuple[int | None, str | None, str],
        axis_val: int,
        expr_env: Mapping[str, int] | None,
        axis_name: str,
        extra_vars: Mapping[str, int] | None,
    ) -> int:
        const_val, var_name, raw_expr = hint
        if const_val is not None:
            return const_val
        if var_name is not None:
            return axis_val
        if expr_env is None:
            env: dict[str, int] = {axis_name: axis_val}
            if extra_vars:
                env.update({k: int(v) for k, v in extra_vars.items()})
            return eval_bounded_int_expr(raw_expr, env)
        return eval_bounded_int_expr(raw_expr, expr_env)

    def _get_backend(self) -> DriverBackend:
        if self._backend is None:  # pragma: no cover - live driver auto-selection
            if self.table.architecture.lower().startswith("gfx"):
                self._backend = HipRuntimeBackend()
            else:
                self._backend = CudaDriverBackend(use_launch_ex=True)
        return self._backend

    def _read_binary_bytes(self) -> bytes:
        if self._binary_bytes is None:
            assert self._binary_path is not None
            # Pure data read: works identically on ro,nosuid,nodev and ro,noexec mounts.
            self._binary_bytes = self._binary_path.read_bytes()
        return self._binary_bytes

    def _resolve_persistent_workspace(
        self, num_bytes: int, device_id: int
    ) -> tuple[Any, int, int]:
        if num_bytes <= 0:
            if self._use_shared_workspace:
                return get_device_workspace(device_id)
            return None, 0, 0
        capped = min(int(num_bytes), self._max_workspace_cap)
        if self._use_shared_workspace:
            return preallocate_device_workspace(
                device_id,
                capped,
                max_workspace_cap=self._max_workspace_cap,
                torch_module=self._torch_module,
            )
        if self._workspace_allocator is not None:
            holder, ptr = self._workspace_allocator(capped, device_id)
            return holder, int(ptr), capped
        mod = self._torch_module
        if mod is None:  # pragma: no cover - live PyTorch workspace allocation
            import torch as _torch

            mod = _torch
        buf = mod.empty((capped,), dtype=mod.uint8, device=f"cuda:{device_id}")
        return buf, int(buf.data_ptr()), capped

    def ensure_initialized(self, device_id: int = 0) -> _DeviceState:
        """Lazily initialize module, functions, and bounded workspace once per ``device_id``.

        Never registers an ``atexit`` module unload handler.
        """
        existing = self._devices.get(device_id)
        if existing is not None:
            if self._use_shared_workspace and self._has_workspace:
                with existing.lock:
                    ws_holder, ws_ptr, ws_bytes = get_device_workspace(device_id)
                    if ws_bytes > existing.workspace_bytes:
                        existing.workspace_holder = ws_holder
                        existing.workspace_ptr = ws_ptr
                        existing.workspace_bytes = ws_bytes
            return existing

        with self._init_lock:
            existing = self._devices.get(device_id)
            if existing is not None:
                if self._use_shared_workspace and self._has_workspace:
                    with existing.lock:
                        ws_holder, ws_ptr, ws_bytes = get_device_workspace(device_id)
                        if ws_bytes > existing.workspace_bytes:
                            existing.workspace_holder = ws_holder
                            existing.workspace_ptr = ws_ptr
                            existing.workspace_bytes = ws_bytes
                return existing

            backend = self._get_backend()
            raw_bytes = self._read_binary_bytes()
            status, mod_handle = backend.module_load_data(raw_bytes)
            if status != 0:
                raise RuntimeError(
                    f"DEVICE_LAUNCHER_LOAD_FAILED: module_load_data failed with status {status}"
                )

            slots: dict[int, _BucketSlot] = {}
            for idx, bucket in enumerate(self.table.buckets):
                f_status, func_handle = backend.module_get_function(
                    mod_handle, bucket.kernel_symbol
                )
                if f_status != 0:
                    raise RuntimeError(
                        f"DEVICE_LAUNCHER_FUNC_FAILED: module_get_function({bucket.kernel_symbol!r}) "
                        f"failed with status {f_status}"
                    )
                m_status = backend.materialize_function(func_handle)
                if m_status != 0:
                    raise RuntimeError(
                        f"DEVICE_LAUNCHER_MATERIALIZE_FAILED: materialize_function({bucket.kernel_symbol!r}) "
                        f"failed with status {m_status}"
                    )
                if bucket.dynamic_smem_bytes > DYNAMIC_SMEM_ATTR_THRESHOLD:
                    a_status = backend.set_max_dynamic_smem(
                        func_handle, bucket.dynamic_smem_bytes
                    )
                    if a_status != 0:
                        raise RuntimeError(
                            f"DEVICE_LAUNCHER_SMEM_FAILED: set_max_dynamic_smem({bucket.dynamic_smem_bytes}) "
                            f"failed with status {a_status}"
                        )
                pack_plan = build_kernarg_pack_plan(bucket, self.table.abi_binding)
                slots[idx] = _BucketSlot(
                    bucket=bucket, func_handle=func_handle, pack_plan=pack_plan
                )

            ws_holder, ws_ptr, ws_bytes = self._resolve_persistent_workspace(
                self.table.max_workspace_bytes, device_id
            )
            state = _DeviceState(
                device_id=device_id,
                module_handle=mod_handle,
                slots=slots,
                workspace_holder=ws_holder,
                workspace_ptr=ws_ptr,
                workspace_bytes=ws_bytes,
            )
            self._devices[device_id] = state
            return state

    def workspace_bytes(self, device_id: int = 0) -> int:
        state = self._devices.get(device_id)
        if state is not None:
            return state.workspace_bytes
        if self._use_shared_workspace:
            return get_device_workspace(device_id)[2]
        return 0

    def _get_or_create_kernarg_entry(
        self,
        state: _DeviceState,
        bucket_idx: int,
        sig_key: tuple[Any, ...],
        pack_plan: KernargPackPlan,
        is_rocm: bool,
    ) -> _CachedKernargEntry:
        cache_key = (bucket_idx, sig_key)
        entry = state.kernarg_cache.get(cache_key)
        if entry is not None:
            return entry

        if len(state.kernarg_cache) >= self._max_cache_entries:
            oldest_key = next(iter(state.kernarg_cache))
            del state.kernarg_cache[oldest_key]

        p_ptr = (
            HIP_LAUNCH_PARAM_BUFFER_POINTER
            if is_rocm
            else CU_LAUNCH_PARAM_BUFFER_POINTER
        )
        p_size = (
            HIP_LAUNCH_PARAM_BUFFER_SIZE if is_rocm else CU_LAUNCH_PARAM_BUFFER_SIZE
        )
        p_end = HIP_LAUNCH_PARAM_END if is_rocm else CU_LAUNCH_PARAM_END

        buf = (ctypes.c_uint8 * max(pack_plan.total_bytes, 1))()
        buf_addr = ctypes.addressof(buf)
        size_c = ctypes.c_size_t(pack_plan.total_bytes)
        extra = (ctypes.c_void_p * 5)(
            ctypes.c_void_p(p_ptr),
            ctypes.c_void_p(buf_addr),
            ctypes.c_void_p(p_size),
            ctypes.c_void_p(ctypes.addressof(size_c)),
            ctypes.c_void_p(p_end),
        )
        cuda_cfg = None if is_rocm else CULaunchConfig(0, 0, 0, 0, 0, 0, 0, 0, None, 0)
        kernel_params = (
            None
            if is_rocm or not pack_plan.slots
            else (ctypes.c_void_p * len(pack_plan.slots))(
                *(ctypes.c_void_p(buf_addr + slot.offset) for slot in pack_plan.slots)
            )
        )
        entry = _CachedKernargEntry(
            buffer=buf,
            size_c=size_c,
            extra=extra,
            cuda_config=cuda_cfg,
            kernel_params=kernel_params,
        )
        state.kernarg_cache[cache_key] = entry
        return entry

    def _fallback(
        self,
        reason: Literal["shape_mismatches", "runtime_fallbacks"],
        detail: str,
        *,
        driver_status: int = 0,
    ) -> LaunchResult:
        if reason == "shape_mismatches":
            self.stats.shape_mismatches += 1
        else:
            self.stats.runtime_fallbacks += 1
        return LaunchResult(
            ok=False,
            fallback=True,
            noop=False,
            reason=reason,
            detail=detail,
            driver_status=driver_status,
        )

    def _resolve_target_meta(
        self,
        target: str,
        in_meta: list[tuple[int, tuple[int, ...], tuple[int, ...], str, int] | None],
        out_meta: list[tuple[int, tuple[int, ...], tuple[int, ...], str, int] | None],
    ) -> tuple[int, tuple[int, ...], tuple[int, ...], str, int] | None:
        group, idx_s = target.split(":", 1)
        idx = int(idx_s)
        return in_meta[idx] if group == "input" else out_meta[idx]

    def _validate_predicates(
        self,
        in_meta: list[tuple[int, tuple[int, ...], tuple[int, ...], str, int] | None],
        out_meta: list[tuple[int, tuple[int, ...], tuple[int, ...], str, int] | None],
    ) -> str | None:
        for (
            is_out,
            idx,
            kind,
            align_bytes,
            dim,
            divisor,
            value,
            target,
        ) in self._compiled_predicates:
            meta = out_meta[idx] if is_out else in_meta[idx]
            if meta is None:
                continue
            ptr, shape, strides, dtype, _ = meta
            if kind == "ptr_align":
                assert align_bytes is not None
                if ptr % align_bytes != 0:
                    return (
                        f"LAUNCH_PREDICATE_ALIGN: {target} ptr=0x{ptr:x} "
                        f"not aligned to {align_bytes} B"
                    )
            elif kind == "dim_divisible":
                assert dim is not None
                assert divisor is not None
                dim_idx = dim + len(shape) if dim < 0 else dim
                if not (0 <= dim_idx < len(shape)) or shape[dim_idx] % divisor != 0:
                    return (
                        f"LAUNCH_PREDICATE_DIV: {target} dim[{dim}] "
                        f"not divisible by {divisor} (shape={shape})"
                    )
            elif kind == "dim_eq":
                assert dim is not None
                assert isinstance(value, int)
                dim_idx = dim + len(shape) if dim < 0 else dim
                if not (0 <= dim_idx < len(shape)) or shape[dim_idx] != value:
                    return (
                        f"LAUNCH_PREDICATE_DIM_EQ: {target} dim[{dim}] != "
                        f"{value} (shape={shape})"
                    )
            elif kind == "stride_eq":
                assert dim is not None
                assert isinstance(value, int)
                dim_idx = dim + len(strides) if dim < 0 else dim
                if not (0 <= dim_idx < len(strides)) or strides[dim_idx] != value:
                    return (
                        f"LAUNCH_PREDICATE_STRIDE_EQ: {target} stride[{dim}] != "
                        f"{value} (strides={strides})"
                    )
            elif kind == "dtype_exact":
                if dtype != value:
                    return (
                        f"LAUNCH_PREDICATE_DTYPE: {target} dtype={dtype!r} != {value!r}"
                    )
            elif kind == "contiguous" and not is_strictly_contiguous(shape, strides):
                return (
                    f"LAUNCH_PREDICATE_CONTIGUOUS: {target} shape={shape} "
                    f"strides={strides} is not strictly row-major contiguous"
                )
        return None

    def _collect_tensor_meta(
        self,
        tensors: Sequence[Any],
        bindings: tuple[TensorBinding, ...],
        *,
        is_output: bool,
        skip_overlap: bool,
    ) -> tuple[
        list[tuple[int, tuple[int, ...], tuple[int, ...], str, int] | None],
        list[_TensorRange | None],
        LaunchResult | None,
    ]:
        meta_list: list[
            tuple[int, tuple[int, ...], tuple[int, ...], str, int] | None
        ] = []
        range_list: list[_TensorRange | None] = []
        label = "output" if is_output else "input"
        missing_code = "LAUNCH_MISSING_OUTPUT" if is_output else "LAUNCH_MISSING_INPUT"

        for idx, (tensor, binding) in enumerate(zip(tensors, bindings, strict=True)):
            if tensor is None:
                if binding.role != "optional_tensor":
                    return (
                        meta_list,
                        range_list,
                        self._fallback(
                            "shape_mismatches",
                            f"{missing_code}: required {label}:{idx} ({binding.name}) is None",
                        ),
                    )
                meta_list.append(None)
                if not skip_overlap:
                    range_list.append(None)
                continue
            shape = _tensor_shape(tensor)
            strides = _tensor_strides(tensor, shape)
            dtype = canonical_dlpack_dtype(tensor.dtype)
            elem_bytes = _tensor_elem_bytes(tensor, dtype)
            ptr = int(tensor.data_ptr())
            if not skip_overlap:
                try:
                    brange = _tensor_byte_range(tensor, shape, strides, elem_bytes)
                except OverflowError as exc:
                    return (
                        meta_list,
                        range_list,
                        self._fallback(
                            "shape_mismatches", f"LAUNCH_INT64_OVERFLOW: {exc}"
                        ),
                    )
                range_list.append(brange)
            elif ptr < 0 or ptr > INT64_MAX:
                return (
                    meta_list,
                    range_list,
                    self._fallback(
                        "shape_mismatches",
                        f"LAUNCH_INT64_OVERFLOW: ptr {ptr} out of bounds",
                    ),
                )
            elif any(d < 0 or d > INT64_MAX for d in shape) or any(
                s < 0 or s > INT64_MAX for s in strides
            ):
                return (
                    meta_list,
                    range_list,
                    self._fallback(
                        "shape_mismatches",
                        f"LAUNCH_INT64_OVERFLOW: {label}:{idx} shape/stride out of int64 bounds",
                    ),
                )
            meta_list.append((ptr, shape, strides, dtype, elem_bytes))
        return meta_list, range_list, None

    def _resolve_raw_stream(self, device_id: int, stream_ptr: int | None) -> int:
        if stream_ptr is not None:
            return int(stream_ptr)
        if self._raw_stream_fn is not None:
            return int(self._raw_stream_fn(device_id))
        mod = self._torch_module
        if mod is None:
            import sys as _sys

            mod = _sys.modules.get("torch")
        c_mod = getattr(mod, "_C", None) if mod is not None else None
        fast_fn = (
            getattr(c_mod, "_cuda_getCurrentRawStream", None)
            if c_mod is not None
            else None
        )
        if callable(fast_fn):
            self._raw_stream_fn = fast_fn
            return int(fast_fn(device_id))
        return get_current_raw_stream(device_id, torch_module=self._torch_module)

    def launch_tensors(
        self,
        inputs: Sequence[Any],
        outputs: Sequence[Any],
        scalars: Mapping[str, int | float] | None = None,
        *,
        device_id: int = 0,
        stream_ptr: int | None = None,
        axis_value: int | None = None,
        extra_vars: Mapping[str, int] | None = None,
        in_graph_capture: bool = False,
        fresh_outputs: bool = False,
        verified_aliases: Mapping[int, int] | None = None,
    ) -> LaunchResult:
        """Validate ABI/predicates/aliasing, pack kernargs, encode TMA, and launch on GPU."""
        abi = self.table.abi_binding
        if len(inputs) != len(abi.inputs) or len(outputs) != len(abi.outputs):
            return self._fallback(
                "shape_mismatches",
                f"LAUNCH_ARITY_MISMATCH: expected ({len(abi.inputs)}, {len(abi.outputs)}), "
                f"got ({len(inputs)}, {len(outputs)})",
            )

        scalar_map: Mapping[str, int | float] = scalars if scalars is not None else {}
        skip_overlap = bool(fresh_outputs and not self._has_aliases)
        in_meta, in_ranges, err_res = self._collect_tensor_meta(
            inputs, abi.inputs, is_output=False, skip_overlap=skip_overlap
        )
        if err_res is not None:
            return err_res
        out_meta, out_ranges, err_res = self._collect_tensor_meta(
            outputs, abi.outputs, is_output=True, skip_overlap=skip_overlap
        )
        if err_res is not None:
            return err_res

        axis_name = self.table.buckets[0].axis
        if axis_value is None:
            if extra_vars and axis_name in extra_vars:
                eff_axis = int(extra_vars[axis_name])
            elif axis_name in scalar_map:
                eff_axis = int(scalar_map[axis_name])
            else:
                first_meta = next((m for m in in_meta if m is not None and m[1]), None)
                if first_meta is None:
                    return self._fallback(
                        "shape_mismatches",
                        f"LAUNCH_AXIS_UNRESOLVED: axis {axis_name!r} could not be derived",
                    )
                eff_axis = int(first_meta[1][0])
        else:
            eff_axis = int(axis_value)

        if eff_axis < 0 or eff_axis > INT64_MAX:
            return self._fallback(
                "shape_mismatches",
                f"LAUNCH_INT64_OVERFLOW: axis {axis_name}={eff_axis} outside [0, INT64_MAX]",
            )
        if eff_axis == 0:
            return LaunchResult(ok=True, fallback=False, noop=True)

        for idx, (meta, binding) in enumerate(zip(in_meta, abi.inputs, strict=True)):
            if meta is None:
                continue
            ptr, _, _, dtype, _ = meta
            if dtype != binding.dtype:
                return self._fallback(
                    "shape_mismatches",
                    f"LAUNCH_DTYPE_MISMATCH: input:{idx} got {dtype!r}, expected {binding.dtype!r}",
                )
            if ptr % binding.min_align_bytes != 0:
                return self._fallback(
                    "shape_mismatches",
                    f"LAUNCH_ALIGN_MISMATCH: input:{idx} ptr=0x{ptr:x} not aligned to {binding.min_align_bytes}",
                )
        for idx, (meta, binding) in enumerate(zip(out_meta, abi.outputs, strict=True)):
            if meta is None:
                continue
            ptr, _, _, dtype, _ = meta
            if dtype != binding.dtype:
                return self._fallback(
                    "shape_mismatches",
                    f"LAUNCH_DTYPE_MISMATCH: output:{idx} got {dtype!r}, expected {binding.dtype!r}",
                )
            if ptr % binding.min_align_bytes != 0:
                return self._fallback(
                    "shape_mismatches",
                    f"LAUNCH_ALIGN_MISMATCH: output:{idx} ptr=0x{ptr:x} not aligned to {binding.min_align_bytes}",
                )

        if not skip_overlap:
            for out_idx, (o_meta, o_range, o_bind) in enumerate(
                zip(out_meta, out_ranges, abi.outputs, strict=True)
            ):
                if o_meta is None:
                    continue
                for in_idx, (i_meta, i_range) in enumerate(
                    zip(in_meta, in_ranges, strict=True)
                ):
                    if i_meta is None:
                        continue
                    if o_bind.alias_of == in_idx or (
                        verified_aliases is not None
                        and verified_aliases.get(out_idx) == in_idx
                    ):
                        if o_meta[:4] != i_meta[:4]:
                            return self._fallback(
                                "shape_mismatches",
                                f"LAUNCH_ALIAS_MISMATCH: output:{out_idx} must exactly alias input:{in_idx}",
                            )
                    elif _ranges_overlap(o_range, i_range):
                        return self._fallback(
                            "shape_mismatches",
                            f"LAUNCH_STORAGE_OVERLAP: non-aliased output:{out_idx} overlaps input:{in_idx}",
                        )
                for other_idx in range(out_idx + 1, len(out_ranges)):
                    if _ranges_overlap(o_range, out_ranges[other_idx]):
                        return self._fallback(
                            "shape_mismatches",
                            f"LAUNCH_STORAGE_OVERLAP: output:{out_idx} overlaps output:{other_idx}",
                        )

        pred_err = self._validate_predicates(in_meta, out_meta)
        if pred_err is not None:
            return self._fallback("shape_mismatches", pred_err)

        bucket_idx = self.table.select_bucket_index(eff_axis)
        if bucket_idx is None:
            return self._fallback(
                "shape_mismatches",
                f"LAUNCH_NO_BUCKET: no bucket matches {axis_name}={eff_axis}",
            )
        bucket = self.table.buckets[bucket_idx]
        h_gx, h_gy, h_gz, h_ws = self._compiled_bucket_exprs[bucket_idx]
        expr_env: dict[str, int] | None = None
        if extra_vars:
            expr_env = {bucket.axis: eff_axis}
            expr_env.update({k: int(v) for k, v in extra_vars.items()})

        try:
            gx = self._eval_expr_hint(h_gx, eff_axis, expr_env, bucket.axis, extra_vars)
            gy = self._eval_expr_hint(h_gy, eff_axis, expr_env, bucket.axis, extra_vars)
            gz = self._eval_expr_hint(h_gz, eff_axis, expr_env, bucket.axis, extra_vars)
            req_ws = self._eval_expr_hint(
                h_ws, eff_axis, expr_env, bucket.axis, extra_vars
            )
        except LaunchTableError as exc:
            return self._fallback("shape_mismatches", str(exc))

        if gx <= 0 or gy <= 0 or gz <= 0:
            return self._fallback(
                "shape_mismatches",
                f"LAUNCH_ZERO_GRID: non-empty {axis_name}={eff_axis} evaluated to zero grid ({gx}, {gy}, {gz})",
            )
        if gx > UINT32_MAX or gy > UINT32_MAX or gz > UINT32_MAX:
            return self._fallback(
                "shape_mismatches",
                f"LAUNCH_INT64_OVERFLOW: grid ({gx}, {gy}, {gz}) exceeds uint32 range",
            )

        state = self.ensure_initialized(device_id)
        if req_ws != 0 or self._has_workspace:
            with state.lock:
                avail_ws_bytes = state.workspace_bytes
                avail_ws_ptr = state.workspace_ptr
            if req_ws < 0 or req_ws > avail_ws_bytes:
                return self._fallback(
                    "runtime_fallbacks",
                    f"LAUNCH_WORKSPACE_EXCEEDED: required {req_ws} B > allocated {avail_ws_bytes} B",
                )
            ws_ptr = avail_ws_ptr if req_ws > 0 else 0
        else:
            ws_ptr = 0

        backend = self._get_backend()
        tma_bytes: dict[str, bytes] = {}
        for tma in self.table.tma_descriptors:
            meta = self._resolve_target_meta(tma.target, in_meta, out_meta)
            if meta is None:
                return self._fallback(
                    "shape_mismatches",
                    f"LAUNCH_TMA_MISSING_TARGET: TMA target {tma.target} is None",
                )
            t_ptr, t_shape, t_strides, t_dtype, t_eb = meta
            t_status, encoded = backend.encode_tma_descriptor(
                spec=tma,
                data_ptr=t_ptr,
                dtype=t_dtype,
                shape=t_shape,
                strides=t_strides,
                elem_bytes=t_eb,
            )
            if t_status != 0 or len(encoded) != 128:
                return self._fallback(
                    "runtime_fallbacks",
                    f"LAUNCH_TMA_ENCODE_FAILED: descriptor {tma.name!r} status={t_status}",
                    driver_status=t_status,
                )
            tma_bytes[tma.name] = encoded

        slot = state.slots[bucket_idx]
        sig_key = (
            tuple((m[1], m[2], m[3]) if m is not None else None for m in in_meta),
            tuple((m[1], m[2], m[3]) if m is not None else None for m in out_meta),
        )
        is_rocm = backend.platform == "rocm"
        eff_stream = self._resolve_raw_stream(device_id, stream_ptr)
        bx, by, bz = bucket.block_dims
        with state.lock:
            entry = self._get_or_create_kernarg_entry(
                state, bucket_idx, sig_key, slot.pack_plan, is_rocm
            )

            try:
                slot.pack_plan.pack_into(
                    entry.buffer,
                    input_ptrs=tuple(m[0] if m is not None else 0 for m in in_meta),
                    output_ptrs=tuple(m[0] if m is not None else 0 for m in out_meta),
                    scalars=scalar_map,
                    input_shapes=tuple(m[1] if m is not None else () for m in in_meta),
                    output_shapes=tuple(
                        m[1] if m is not None else () for m in out_meta
                    ),
                    input_strides=tuple(m[2] if m is not None else () for m in in_meta),
                    output_strides=tuple(
                        m[2] if m is not None else () for m in out_meta
                    ),
                    workspace_ptr=ws_ptr,
                    global_scratch_ptr=(
                        ws_ptr
                        if req_ws > 0 and self.table.source_dsl == "triton"
                        else 0
                    ),
                    profile_scratch_ptr=0,
                    tma_bytes=tma_bytes or None,
                )
            except (
                struct.error,
                IndexError,
                KeyError,
                OverflowError,
                ValueError,
            ) as exc:
                return self._fallback("shape_mismatches", f"LAUNCH_PACK_ERROR: {exc}")

            launch_kwargs: dict[str, Any] = {
                "cluster_dims": bucket.cluster_dims,
                "cooperative_grid": bucket.cooperative_grid,
                "pdl_enabled": bucket.pdl_enabled,
            }
            if getattr(backend, "_supports_kernel_params", False):
                launch_kwargs["kernel_params"] = entry.kernel_params
            status = int(
                backend.launch_prepacked(
                    slot.func_handle,
                    gx,
                    gy,
                    gz,
                    bx,
                    by,
                    bz,
                    bucket.dynamic_smem_bytes,
                    eff_stream,
                    entry.extra,
                    entry.cuda_config,
                    **launch_kwargs,
                )
            )
            if status != 0:
                return self._fallback(
                    "runtime_fallbacks",
                    f"LAUNCH_DRIVER_ERROR: kernel {bucket.kernel_symbol!r} returned status {status}",
                    driver_status=status,
                )

            if in_graph_capture:
                self.stats.graph_bound_replays += 1
            else:
                self.stats.eager_hits += 1
        return LaunchResult(
            ok=True, fallback=False, noop=False, bucket_index=bucket_idx
        )


__all__ = [
    "ALLOWED_DLPACK_DTYPES",
    "ALLOWED_PREDICATE_KINDS",
    "ALLOWED_SCALAR_KINDS",
    "ALLOWED_SCALE_LAYOUTS",
    "ALLOWED_SOURCE_DSLS",
    "ALLOWED_TENSOR_ROLES",
    "ALLOWED_TMA_INTERLEAVES",
    "ALLOWED_TMA_L2_PROMOTIONS",
    "ALLOWED_TMA_OOB_FILLS",
    "ALLOWED_TMA_SWIZZLES",
    "CU_FUNC_ATTRIBUTE_MAX_DYNAMIC_SHARED_SIZE_BYTES",
    "CU_FUNC_ATTRIBUTE_MAX_THREADS_PER_BLOCK",
    "CU_LAUNCH_ATTRIBUTE_CLUSTER_DIMENSION",
    "CU_LAUNCH_ATTRIBUTE_COOPERATIVE",
    "CU_LAUNCH_ATTRIBUTE_PROGRAMMATIC_STREAM_SERIALIZATION",
    "CU_LAUNCH_PARAM_BUFFER_POINTER",
    "CU_LAUNCH_PARAM_BUFFER_SIZE",
    "CU_LAUNCH_PARAM_END",
    "DLPACK_DTYPE_BYTES",
    "DYNAMIC_SMEM_ATTR_THRESHOLD",
    "ENV_KERNEL_MAX_WORKSPACE_BYTES",
    "HIP_LAUNCH_PARAM_BUFFER_POINTER",
    "HIP_LAUNCH_PARAM_BUFFER_SIZE",
    "HIP_LAUNCH_PARAM_END",
    "INT64_MAX",
    "INT64_MIN",
    "LAUNCH_TABLE_SCHEMA_VERSION",
    "MAX_DEFAULT_WORKSPACE_BYTES",
    "MAX_EXPR_LENGTH",
    "MAX_EXPR_NODES",
    "AbiBinding",
    "CULaunchAttribute",
    "CULaunchConfig",
    "CudaDriverBackend",
    "DeviceLaunchStats",
    "DeviceLauncher",
    "DriverBackend",
    "HipRuntimeBackend",
    "KernargPackPlan",
    "KernargSlot",
    "KernelParamSpec",
    "LaunchBucket",
    "LaunchResult",
    "LaunchTable",
    "LaunchTableError",
    "ScalarBinding",
    "SpecializationPredicate",
    "TensorBinding",
    "TmaDescriptorSpec",
    "build_kernarg_pack_plan",
    "canonical_dlpack_dtype",
    "eval_bounded_int_expr",
    "get_current_raw_stream",
    "get_device_workspace",
    "get_max_kernel_workspace_bytes",
    "is_strictly_contiguous",
    "preallocate_device_workspace",
    "reset_device_workspaces",
    "validate_bounded_int_expr",
]
