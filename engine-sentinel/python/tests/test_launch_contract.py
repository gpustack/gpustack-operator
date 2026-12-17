"""Tests for declarative device_aot launch contract validation and plugin adapter."""

from __future__ import annotations

import json
import subprocess
import sys
import types
from typing import Any

import pytest

from gpustack_engine_sentinel.device_launcher import AbiBinding, TensorBinding
from gpustack_engine_sentinel.launch_contract import (
    DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION,
    MAX_LAUNCH_CONTRACT_REASON_LEN,
    MAX_OUTPUT_SHAPE_DIM_INT,
    MAX_OUTPUT_SHAPE_RANK,
    DeviceAotLaunchContract,
    LaunchContractError,
    build_abi_descriptors,
    parse_device_aot_launch_contract,
    resolve_plugin_launch_contract,
    validate_device_aot_launch_contract,
)


def _sample_abi() -> AbiBinding:
    return AbiBinding(
        inputs=(
            TensorBinding(name="a", role="tensor", dtype="bf16", min_align_bytes=16),
            TensorBinding(name="b", role="tensor", dtype="bf16", min_align_bytes=16),
        ),
        outputs=(
            TensorBinding(name="c", role="tensor", dtype="bf16", min_align_bytes=16),
            TensorBinding(
                name="a_inplace",
                role="tensor",
                dtype="bf16",
                min_align_bytes=16,
                alias_of=0,
            ),
            TensorBinding(name="aux", role="tensor", dtype="fp32", min_align_bytes=16),
        ),
    )


def test_launch_contract_imports_without_torch_or_third_party() -> None:
    proc = subprocess.run(
        [
            sys.executable,
            "-c",
            (
                "import sys; sys.modules['torch'] = None; "
                "import gpustack_engine_sentinel.launch_contract as lc; "
                "assert lc.parse_device_aot_launch_contract({}).prezero_output_indices == ()"
            ),
        ],
        check=False,
        capture_output=True,
        text=True,
    )
    assert proc.returncode == 0, proc.stderr


@pytest.mark.parametrize(
    ("raw", "want_prezero", "want_shapes", "want_reason"),
    [
        ({}, (), (), ""),
        (
            {
                "schemaVersion": DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION,
                "prezeroOutputIndices": [0],
                "reason": "EP >= 2 masked MoE",
            },
            (0,),
            (),
            "EP >= 2 masked MoE",
        ),
        (
            {
                "prezeroOutputIndices": [0, 2],
                "outputShapeSpecs": [["num_tokens", "out_features"], [], [4, "d"]],
                "reason": "  multi-output zeroing  ",
            },
            (0, 2),
            (("num_tokens", "out_features"), (), (4, "d")),
            "multi-output zeroing",
        ),
        (
            {
                "schemaVersion": None,
                "prezeroOutputIndices": None,
                "outputShapeSpecs": None,
                "reason": None,
            },
            (),
            (),
            "",
        ),
    ],
)
def test_parse_device_aot_launch_contract_valid_cases(
    raw: dict[str, Any],
    want_prezero: tuple[int, ...],
    want_shapes: tuple[tuple[int | str, ...], ...],
    want_reason: str,
) -> None:
    abi = _sample_abi()
    contract = parse_device_aot_launch_contract(raw, abi_outputs=abi.outputs)
    assert contract.schema_version == DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION
    assert contract.prezero_output_indices == want_prezero
    assert contract.output_shape_specs == want_shapes
    assert contract.reason == want_reason

    # Plain JSON round-trip through dict descriptors must produce identical contract.
    wire_json = json.dumps(contract.to_dict())
    _, abi_outputs = build_abi_descriptors(abi)
    reparsed = parse_device_aot_launch_contract(
        json.loads(wire_json), abi_outputs=abi_outputs
    )
    assert reparsed == contract
    assert (
        validate_device_aot_launch_contract(contract, abi_outputs=abi.outputs)
        == contract
    )


@pytest.mark.parametrize(
    "bad_raw",
    [
        None,
        [],
        "invalid",
        42,
        dict,
        {"unknownKey": True},
        {"disableNanPoison": True},
        {"hook": lambda x: x},
        {"schemaVersion": "gpustack-launch-contract/v2"},
        {"schemaVersion": 1},
        {"prezeroOutputIndices": "0"},
        {"prezeroOutputIndices": {0}},
        {"prezeroOutputIndices": [True]},
        {"prezeroOutputIndices": [False]},
        {"prezeroOutputIndices": [0.0]},
        {"prezeroOutputIndices": ["0"]},
        {"prezeroOutputIndices": [-1]},
        {"prezeroOutputIndices": [0, 0]},
        {"prezeroOutputIndices": [3]},  # out of range for 3 outputs
        {"prezeroOutputIndices": [1]},  # aliases input 0
        {"outputShapeSpecs": "num_tokens"},
        {"outputShapeSpecs": [["num_tokens"], ["num_tokens"], ["num_tokens"], ["x"]]},
        {"outputShapeSpecs": ["num_tokens"]},
        {"outputShapeSpecs": [[True]]},
        {"outputShapeSpecs": [[-1]]},
        {"outputShapeSpecs": [[MAX_OUTPUT_SHAPE_DIM_INT + 1]]},
        {"outputShapeSpecs": [[1.5]]},
        {"outputShapeSpecs": [[""]]},
        {"outputShapeSpecs": [["   "]]},
        {"outputShapeSpecs": [["bad\nname"]]},
        {"outputShapeSpecs": [[lambda: 1]]},
        {"outputShapeSpecs": [[1] * (MAX_OUTPUT_SHAPE_RANK + 1)]},
        {"reason": 123},
        {"reason": "x" * (MAX_LAUNCH_CONTRACT_REASON_LEN + 1)},
        {"reason": "line1\nline2"},
        {"reason": "nul\x00byte"},
    ],
)
def test_parse_device_aot_launch_contract_fails_closed(bad_raw: Any) -> None:
    abi = _sample_abi()
    with pytest.raises(LaunchContractError):
        parse_device_aot_launch_contract(bad_raw, abi_outputs=abi.outputs)


def test_resolve_plugin_launch_contract_wiring_and_defensive_copies() -> None:
    abi = _sample_abi()
    capture_unit: dict[str, Any] = {
        "localKernelKey": "vllm/0.8.5/nvidia/sm_90a/moe_grouped_gemm/abc",
        "scalars": [{"name": "ep_routing", "value": "masked"}],
    }
    const_axes = {"out_features": 128}
    observed: dict[str, Any] = {}

    def _resolver(
        cu: dict[str, Any],
        *,
        op_family: str,
        abi_inputs: list[dict[str, Any]],
        abi_outputs: list[dict[str, Any]],
        const_axes: dict[str, int] | None = None,
    ) -> dict[str, Any]:
        observed["cu"] = dict(cu)
        observed["op_family"] = op_family
        observed["abi_inputs"] = list(abi_inputs)
        observed["abi_outputs"] = list(abi_outputs)
        observed["const_axes"] = dict(const_axes or {})
        # Mutate inputs to verify defensive copy isolation.
        cu["mutated"] = True
        if const_axes is not None:
            const_axes["mutated"] = 999
        return {
            "schemaVersion": DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION,
            "prezeroOutputIndices": [0, 2],
            "outputShapeSpecs": [["num_tokens", "out_features"]],
            "reason": "ep_masked_moe",
        }

    plugin = types.SimpleNamespace(resolve_launch_contract=_resolver)
    contract = resolve_plugin_launch_contract(
        plugin,  # type: ignore[arg-type]
        capture_unit,
        op_family="moe_grouped_gemm",
        abi_binding=abi,
        const_axes=const_axes,
    )
    assert contract == DeviceAotLaunchContract(
        schema_version=DEVICE_AOT_LAUNCH_CONTRACT_SCHEMA_VERSION,
        prezero_output_indices=(0, 2),
        output_shape_specs=(("num_tokens", "out_features"),),
        reason="ep_masked_moe",
    )
    assert observed["op_family"] == "moe_grouped_gemm"
    assert observed["abi_inputs"] == [
        {"name": "a", "role": "tensor", "dtype": "bf16", "alias_of": None},
        {"name": "b", "role": "tensor", "dtype": "bf16", "alias_of": None},
    ]
    assert observed["abi_outputs"] == [
        {"name": "c", "role": "tensor", "dtype": "bf16", "alias_of": None},
        {"name": "a_inplace", "role": "tensor", "dtype": "bf16", "alias_of": 0},
        {"name": "aux", "role": "tensor", "dtype": "fp32", "alias_of": None},
    ]
    assert observed["const_axes"] == {"out_features": 128}
    assert "mutated" not in capture_unit
    assert "mutated" not in const_axes

    # Absent plugin, absent capture_unit, or absent method returns None cleanly.
    assert (
        resolve_plugin_launch_contract(
            None, capture_unit, op_family="moe_grouped_gemm", abi_binding=abi
        )
        is None
    )
    assert (
        resolve_plugin_launch_contract(
            plugin,  # type: ignore[arg-type]
            None,
            op_family="moe_grouped_gemm",
            abi_binding=abi,
        )
        is None
    )
    legacy_plugin = types.SimpleNamespace(resolve_launch_contract=None)
    assert (
        resolve_plugin_launch_contract(
            legacy_plugin,  # type: ignore[arg-type]
            capture_unit,
            op_family="moe_grouped_gemm",
            abi_binding=abi,
        )
        is None
    )

    # Non-callable resolver or invalid return payload fails closed.
    bad_plugin = types.SimpleNamespace(resolve_launch_contract="not_callable")
    with pytest.raises(LaunchContractError):
        resolve_plugin_launch_contract(
            bad_plugin,  # type: ignore[arg-type]
            capture_unit,
            op_family="moe_grouped_gemm",
            abi_binding=abi,
        )

    bad_return_plugin = types.SimpleNamespace(
        resolve_launch_contract=lambda *_a, **_kw: {"prezeroOutputIndices": [1]}
    )
    with pytest.raises(LaunchContractError):
        resolve_plugin_launch_contract(
            bad_return_plugin,  # type: ignore[arg-type]
            capture_unit,
            op_family="moe_grouped_gemm",
            abi_binding=abi,
        )
