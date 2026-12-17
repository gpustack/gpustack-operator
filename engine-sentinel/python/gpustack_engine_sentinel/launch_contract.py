"""Declarative device_aot launch contract schema, validation, and plugin adapter."""

from __future__ import annotations

import copy
from collections.abc import Mapping, Sequence
from dataclasses import dataclass
from typing import TYPE_CHECKING, Any

from .protocol import DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION

if TYPE_CHECKING:
    from .plugin_host import LoadedEnginePlugin

MAX_LAUNCH_CONTRACT_REASON_LEN = 256
MAX_OUTPUT_SHAPE_RANK = 16
MAX_OUTPUT_SHAPE_DIM_NAME_LEN = 128
MAX_OUTPUT_SHAPE_DIM_INT = (1 << 31) - 1

_ALLOWED_CONTRACT_KEYS: frozenset[str] = frozenset(
    {
        "schemaVersion",
        "prezeroOutputIndices",
        "outputShapeSpecs",
        "reason",
    }
)


class LaunchContractError(ValueError):
    """Fail-closed validation error for a declarative device_aot launch contract."""


@dataclass(frozen=True)
class DeviceAotLaunchContract:
    """Immutable, validated declarative launch semantics for a device_aot kernel."""

    schema_version: str = DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION
    prezero_output_indices: tuple[int, ...] = ()
    output_shape_specs: tuple[tuple[int | str, ...], ...] = ()
    reason: str = ""

    def to_dict(self) -> dict[str, Any]:
        """Serialize to a plain JSON-serializable wire dictionary."""
        out: dict[str, Any] = {
            "schemaVersion": self.schema_version,
            "prezeroOutputIndices": list(self.prezero_output_indices),
            "outputShapeSpecs": [list(spec) for spec in self.output_shape_specs],
        }
        if self.reason:
            out["reason"] = self.reason
        return out


def _read_output_alias_of(output_desc: Any) -> int | None:
    if isinstance(output_desc, Mapping):
        if "alias_of" in output_desc:
            return output_desc["alias_of"]
        return output_desc.get("aliasOf")
    return getattr(output_desc, "alias_of", None)


def build_abi_descriptors(
    abi_binding: Any,
) -> tuple[list[dict[str, Any]], list[dict[str, Any]]]:
    """Extract plain JSON-serializable input/output descriptors from an AbiBinding."""
    abi_inputs = [
        {
            "name": str(tb.name),
            "role": str(tb.role),
            "dtype": str(tb.dtype),
            "alias_of": tb.alias_of,
        }
        for tb in abi_binding.inputs
    ]
    abi_outputs = [
        {
            "name": str(tb.name),
            "role": str(tb.role),
            "dtype": str(tb.dtype),
            "alias_of": tb.alias_of,
        }
        for tb in abi_binding.outputs
    ]
    return abi_inputs, abi_outputs


def parse_device_aot_launch_contract(
    raw: Any,
    *,
    abi_outputs: Sequence[Any] | None = None,
) -> DeviceAotLaunchContract:
    """Validate a raw launch contract mapping fail-closed against allowlisted schema and ABI."""
    if not isinstance(raw, Mapping):
        raise LaunchContractError(
            f"launch contract must be a mapping, got {type(raw).__name__}"
        )

    for key in raw:
        if not isinstance(key, str) or key not in _ALLOWED_CONTRACT_KEYS:
            raise LaunchContractError(f"unsupported launch contract field: {key!r}")

    raw_schema = raw.get("schemaVersion")
    if raw_schema is None:
        schema_version = DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION
    elif (
        isinstance(raw_schema, str)
        and raw_schema == DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION
    ):
        schema_version = raw_schema
    else:
        raise LaunchContractError(
            f"unsupported launch contract schemaVersion {raw_schema!r}, "
            f"want {DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION!r}"
        )

    raw_prezero = raw.get("prezeroOutputIndices")
    prezero_indices: list[int] = []
    seen_indices: set[int] = set()
    if raw_prezero is not None:
        if not isinstance(raw_prezero, (list, tuple)):
            raise LaunchContractError(
                f"prezeroOutputIndices must be a list of non-negative ints, "
                f"got {type(raw_prezero).__name__}"
            )
        for item in raw_prezero:
            if isinstance(item, bool) or not isinstance(item, int) or item < 0:
                raise LaunchContractError(
                    f"prezeroOutputIndices entries must be non-negative ints, got {item!r}"
                )
            if item in seen_indices:
                raise LaunchContractError(
                    f"duplicate index {item} in prezeroOutputIndices"
                )
            if abi_outputs is not None:
                if item >= len(abi_outputs):
                    raise LaunchContractError(
                        f"prezeroOutputIndices index {item} out of range for "
                        f"{len(abi_outputs)} ABI outputs"
                    )
                if _read_output_alias_of(abi_outputs[item]) is not None:
                    raise LaunchContractError(
                        f"prezeroOutputIndices index {item} references an aliased ABI output"
                    )
            seen_indices.add(item)
            prezero_indices.append(item)

    raw_shapes = raw.get("outputShapeSpecs")
    output_shape_specs: list[tuple[int | str, ...]] = []
    if raw_shapes is not None:
        if not isinstance(raw_shapes, (list, tuple)):
            raise LaunchContractError(
                f"outputShapeSpecs must be a list of shape specs, "
                f"got {type(raw_shapes).__name__}"
            )
        if abi_outputs is not None and len(raw_shapes) > len(abi_outputs):
            raise LaunchContractError(
                f"outputShapeSpecs length {len(raw_shapes)} exceeds "
                f"{len(abi_outputs)} ABI outputs"
            )
        for spec_idx, raw_spec in enumerate(raw_shapes):
            if not isinstance(raw_spec, (list, tuple)):
                raise LaunchContractError(
                    f"outputShapeSpecs[{spec_idx}] must be a list of dims, "
                    f"got {type(raw_spec).__name__}"
                )
            if len(raw_spec) > MAX_OUTPUT_SHAPE_RANK:
                raise LaunchContractError(
                    f"outputShapeSpecs[{spec_idx}] rank {len(raw_spec)} exceeds "
                    f"maximum {MAX_OUTPUT_SHAPE_RANK}"
                )
            dims: list[int | str] = []
            for dim in raw_spec:
                if isinstance(dim, bool):
                    raise LaunchContractError(
                        f"outputShapeSpecs[{spec_idx}] dim must not be bool: {dim!r}"
                    )
                if isinstance(dim, int):
                    if dim < 0 or dim > MAX_OUTPUT_SHAPE_DIM_INT:
                        raise LaunchContractError(
                            f"outputShapeSpecs[{spec_idx}] int dim must be in "
                            f"[0, {MAX_OUTPUT_SHAPE_DIM_INT}], got {dim}"
                        )
                    dims.append(dim)
                elif isinstance(dim, str):
                    trimmed = dim.strip()
                    if (
                        not trimmed
                        or len(trimmed) > MAX_OUTPUT_SHAPE_DIM_NAME_LEN
                        or any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in trimmed)
                    ):
                        raise LaunchContractError(
                            f"outputShapeSpecs[{spec_idx}] invalid symbolic dim {dim!r}"
                        )
                    dims.append(trimmed)
                else:
                    raise LaunchContractError(
                        f"outputShapeSpecs[{spec_idx}] dim must be int or str, "
                        f"got {type(dim).__name__}"
                    )
            output_shape_specs.append(tuple(dims))

    raw_reason = raw.get("reason")
    if raw_reason is None:
        reason = ""
    elif isinstance(raw_reason, str):
        if len(raw_reason) > MAX_LAUNCH_CONTRACT_REASON_LEN:
            raise LaunchContractError(
                f"launch contract reason length {len(raw_reason)} exceeds "
                f"maximum {MAX_LAUNCH_CONTRACT_REASON_LEN}"
            )
        if any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in raw_reason):
            raise LaunchContractError(
                "launch contract reason contains forbidden control characters"
            )
        reason = raw_reason.strip()
    else:
        raise LaunchContractError(
            f"launch contract reason must be a string, got {type(raw_reason).__name__}"
        )

    return DeviceAotLaunchContract(
        schema_version=schema_version,
        prezero_output_indices=tuple(prezero_indices),
        output_shape_specs=tuple(output_shape_specs),
        reason=reason,
    )


def validate_device_aot_launch_contract(
    contract: DeviceAotLaunchContract | Mapping[str, Any],
    *,
    abi_outputs: Sequence[Any] | None = None,
) -> DeviceAotLaunchContract:
    """Re-validate a DeviceAotLaunchContract or raw mapping against an ABI binding."""
    if isinstance(contract, DeviceAotLaunchContract):
        return parse_device_aot_launch_contract(
            contract.to_dict(),
            abi_outputs=abi_outputs,
        )
    return parse_device_aot_launch_contract(contract, abi_outputs=abi_outputs)


def resolve_plugin_launch_contract(
    plugin: LoadedEnginePlugin | None,
    capture_unit: Mapping[str, Any] | None,
    *,
    op_family: str,
    abi_binding: Any,
    const_axes: Mapping[str, int] | None = None,
) -> DeviceAotLaunchContract | None:
    """Invoke optional plugin.resolve_launch_contract and validate the returned contract fail-closed.

    Returns None when the plugin is absent, does not expose ``resolve_launch_contract``,
    or ``capture_unit`` is None.
    Raises ``LaunchContractError`` if the plugin returns an invalid contract or if
    ``resolve_launch_contract`` is non-callable.
    """
    if plugin is None or capture_unit is None:
        return None
    resolver = getattr(plugin, "resolve_launch_contract", None)
    if resolver is None:
        return None
    if not callable(resolver):
        raise LaunchContractError(
            "plugin.resolve_launch_contract is present but not callable"
        )
    abi_inputs, abi_outputs = build_abi_descriptors(abi_binding)
    eff_const_axes = dict(const_axes) if const_axes is not None else None
    raw_contract = resolver(
        copy.deepcopy(dict(capture_unit)),
        op_family=str(op_family),
        abi_inputs=abi_inputs,
        abi_outputs=abi_outputs,
        const_axes=eff_const_axes,
    )
    return parse_device_aot_launch_contract(
        raw_contract,
        abi_outputs=abi_binding.outputs,
    )


__all__ = [
    "DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION",
    "MAX_LAUNCH_CONTRACT_REASON_LEN",
    "MAX_OUTPUT_SHAPE_DIM_INT",
    "MAX_OUTPUT_SHAPE_DIM_NAME_LEN",
    "MAX_OUTPUT_SHAPE_RANK",
    "DeviceAotLaunchContract",
    "LaunchContractError",
    "build_abi_descriptors",
    "parse_device_aot_launch_contract",
    "resolve_plugin_launch_contract",
    "validate_device_aot_launch_contract",
]
