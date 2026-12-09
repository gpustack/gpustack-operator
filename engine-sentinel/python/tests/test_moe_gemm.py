"""Tests for M2 moe_grouped_gemm & fp8_block_scaled_gemm oracles, DPS guards, arch legality, and fused_moe telemetry."""

from __future__ import annotations

import hashlib
import json
import sys
import types
from pathlib import Path
from typing import Any

import pytest

from gpustack_engine_sentinel.forge_verifier import verify_forge_output
from gpustack_engine_sentinel.kernel_loader import (
    ENV_KERNEL_ARTIFACT_DIR,
    UNSUPPORTED_KERNEL_ARTIFACT_ERROR,
    aggregate_kernel_reports,
    get_process_kernel_registry,
    get_process_kernel_report,
    load_kernel_dispatch_manifest,
    patch_torch_cuda_graph,
    reset_process_kernel_registry,
)
from gpustack_engine_sentinel.moe_dispatch import (
    advertise_moe_capabilities,
    apply_moe_target_hook,
    patch_sglang_fused_moe_module,
    patch_vllm_fused_moe_module,
)
from gpustack_engine_sentinel.probe import (
    classify_op_family,
    distill_trace_events,
    format_local_kernel_key,
    is_excluded_operator,
    parse_local_kernel_key,
)
from gpustack_engine_sentinel.protocol import DISPATCH_MANIFEST_SCHEMA_VERSION
from gpustack_engine_sentinel.verifier_families import (
    HOOK_STATUS_NO_PRODUCTION_HOOK,
    HOOK_STATUS_SERVING_HOOKED,
    get_family_spec,
)
from gpustack_engine_sentinel.verifier_families.moe_gemm import (
    OP_FP8_BLOCK_SCALED_GEMM,
    OP_MOE_GROUPED_GEMM,
    M2EvalTensor,
    allocate_guarded_output_buffer,
    dequantize_fp8_block_scaled_to_fp32,
    fp8_block_scaled_gemm_oracle,
    generate_m2_inputs,
    invoke_m2_candidate,
    legal_fp8_dtypes_for_arch,
    moe_grouped_gemm_oracle,
    ordered_m2_input_names,
    supports_fp8_block_scaled_gemm,
    synthesize_moe_routing,
    validate_destination_passing_style,
    validate_fp8_arch_legality,
    validate_m2_definition_legality,
    verify_m2_candidate,
)


def test_m2_modules_import_pure_stdlib_and_auto_register_family_specs() -> None:
    moe_spec = get_family_spec(OP_MOE_GROUPED_GEMM)
    fp8_spec = get_family_spec(OP_FP8_BLOCK_SCALED_GEMM)
    assert moe_spec is not None
    assert moe_spec.default_hook_status == HOOK_STATUS_SERVING_HOOKED
    assert moe_spec.min_matched_ratio == pytest.approx(0.99)
    assert fp8_spec is not None
    assert fp8_spec.default_hook_status == HOOK_STATUS_NO_PRODUCTION_HOOK
    assert fp8_spec.min_matched_ratio == pytest.approx(0.95)


@pytest.mark.parametrize(
    "manufacturer,arch,expected_supported,expected_dtypes",
    [
        ("nvidia", "sm_90a", True, {"float8_e4m3fn", "float8_e5m2"}),
        ("NVIDIA", "9.0a", True, {"float8_e4m3fn", "float8_e5m2"}),
        ("nvidia", "sm_100a", True, {"float8_e4m3fn", "float8_e5m2"}),
        ("amd", "gfx942", True, {"float8_e4m3fnuz"}),
        ("amd", "gfx942:sramecc+:xnack-", True, {"float8_e4m3fnuz"}),
        ("amd", "gfx950", True, {"float8_e4m3fn", "float8_e5m2"}),
        ("nvidia", "sm_80", False, set()),
        ("nvidia", "sm_89", False, set()),
        ("nvidia", "sm_90", False, set()),
        ("amd", "gfx90a", False, set()),
        ("ascend", "910b", False, set()),
        ("nvidia", "gfx942", False, set()),
        ("amd", "sm_90a", False, set()),
        ("nvidia", "", False, set()),
    ],
)
def test_arch_capability_gating_and_fp8_legality_matrix(
    manufacturer: str,
    arch: str,
    expected_supported: bool,
    expected_dtypes: set[str],
) -> None:
    assert (
        supports_fp8_block_scaled_gemm(arch, manufacturer=manufacturer)
        is expected_supported
    )
    assert (
        set(legal_fp8_dtypes_for_arch(arch, manufacturer=manufacturer))
        == expected_dtypes
    )

    caps = advertise_moe_capabilities(
        "vLLM",
        "0.34.0",
        manufacturer=manufacturer,
        architecture=arch,
    )
    assert caps[OP_MOE_GROUPED_GEMM] == HOOK_STATUS_SERVING_HOOKED
    assert caps[OP_FP8_BLOCK_SCALED_GEMM] == (
        HOOK_STATUS_SERVING_HOOKED
        if expected_supported
        else HOOK_STATUS_NO_PRODUCTION_HOOK
    )

    for dt in ("float8_e4m3fn", "float8_e4m3fnuz", "float8_e5m2"):
        if dt in expected_dtypes:
            assert validate_fp8_arch_legality(dt, arch, manufacturer=manufacturer) == dt
        else:
            with pytest.raises(ValueError):
                validate_fp8_arch_legality(dt, arch, manufacturer=manufacturer)


def test_probe_capabilities_and_key_gating_for_m2_families() -> None:
    # Mandatory moe_grouped_gemm is allowed; dense GEMMs and collectives remain excluded.
    assert is_excluded_operator("moe_grouped_gemm") is False
    assert classify_op_family("moe_grouped_gemm") == OP_MOE_GROUPED_GEMM
    assert classify_op_family("vllm::fused_moe") == OP_MOE_GROUPED_GEMM
    assert is_excluded_operator("alltoall_moe_grouped_gemm") is True
    assert classify_op_family("alltoall_moe_grouped_gemm") is None
    assert is_excluded_operator("aten::linear") is True
    assert is_excluded_operator("matmul") is True
    assert is_excluded_operator("gemm") is True

    # Without explicit capability/arch, fp8_block_scaled_gemm fails closed.
    assert is_excluded_operator("fp8_block_scaled_gemm") is True
    assert classify_op_family("fp8_block_scaled_gemm") is None
    with pytest.raises(ValueError, match="Unsupported or excluded opFamily"):
        format_local_kernel_key(
            engine="vLLM",
            engine_version="0.34.0",
            manufacturer="nvidia",
            arch="sm_90a",
            op_family=OP_FP8_BLOCK_SCALED_GEMM,
            const_axes={"hidden_size": 128},
            input_dtypes=["float8_e4m3fn"],
            output_dtypes=["bfloat16"],
            allow_fp8_block_scaled=False,
        )

    # Unsupported arch sm_80 fails closed even with allow_fp8_block_scaled=True.
    with pytest.raises(ValueError, match="Unsupported or excluded opFamily"):
        format_local_kernel_key(
            engine="vLLM",
            engine_version="0.34.0",
            manufacturer="nvidia",
            arch="sm_80",
            op_family=OP_FP8_BLOCK_SCALED_GEMM,
            const_axes={"hidden_size": 128},
            input_dtypes=["float8_e4m3fn"],
            output_dtypes=["bfloat16"],
            allow_fp8_block_scaled=True,
        )

    # Supported arch sm_90a succeeds when capability is enabled.
    fp8_key = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.34.0",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family=OP_FP8_BLOCK_SCALED_GEMM,
        const_axes={"hidden_size": 128},
        input_dtypes=["float8_e4m3fn"],
        output_dtypes=["bfloat16"],
        allow_fp8_block_scaled=True,
    )
    parsed = parse_local_kernel_key(fp8_key, allow_fp8_block_scaled=True)
    assert parsed["op_family"] == OP_FP8_BLOCK_SCALED_GEMM
    with pytest.raises(ValueError):
        parse_local_kernel_key(fp8_key, allow_fp8_block_scaled=False)

    # Probe capability advertisement reflects arch gate.
    distilled_h100 = distill_trace_events(
        [],
        engine="vllm",
        engine_version="0.34.0",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert (
        distilled_h100["capabilities"]["op_hooks"][OP_MOE_GROUPED_GEMM]
        == HOOK_STATUS_SERVING_HOOKED
    )
    assert (
        distilled_h100["capabilities"]["op_hooks"][OP_FP8_BLOCK_SCALED_GEMM]
        == HOOK_STATUS_SERVING_HOOKED
    )

    distilled_a100 = distill_trace_events(
        [],
        engine="sglang",
        engine_version="0.5.23",
        manufacturer="nvidia",
        architecture="sm_80",
    )
    assert (
        distilled_a100["capabilities"]["op_hooks"][OP_MOE_GROUPED_GEMM]
        == HOOK_STATUS_SERVING_HOOKED
    )
    assert (
        distilled_a100["capabilities"]["op_hooks"][OP_FP8_BLOCK_SCALED_GEMM]
        == HOOK_STATUS_NO_PRODUCTION_HOOK
    )


def _sample_fp8_definition(fp8_dtype: str) -> dict[str, Any]:
    return {
        "name": f"fp8_bs_gemm_{fp8_dtype}",
        "op_type": OP_FP8_BLOCK_SCALED_GEMM,
        "axes": {
            "M": {"type": "var"},
            "N": {"type": "const", "value": 8},
            "K": {"type": "const", "value": 8},
            "S_M": {"type": "var"},
            "S_N": {"type": "const", "value": 2},
            "S_K": {"type": "const", "value": 2},
        },
        "inputs": {
            "a": {"shape": ["M", "K"], "dtype": fp8_dtype},
            "b": {"shape": ["N", "K"], "dtype": fp8_dtype},
            "a_scale": {"shape": ["S_M", "S_K"], "dtype": "float32"},
            "b_scale": {"shape": ["S_N", "S_K"], "dtype": "float32"},
        },
        "outputs": {
            "out": {"shape": ["M", "N"], "dtype": "bfloat16"},
        },
    }


@pytest.mark.parametrize(
    "manufacturer,arch,fp8_dtype",
    [
        ("nvidia", "sm_90a", "float8_e4m3fn"),
        ("nvidia", "sm_100a", "float8_e5m2"),
        ("amd", "gfx942", "float8_e4m3fnuz"),
        ("amd", "gfx950", "float8_e4m3fn"),
        ("amd", "gfx950", "float8_e5m2"),
    ],
)
def test_fp8_block_scaled_gemm_oracle_parity_across_formats_and_archs(
    manufacturer: str,
    arch: str,
    fp8_dtype: str,
) -> None:
    definition = _sample_fp8_definition(fp8_dtype)
    workloads = [{"axes": {"M": 6, "S_M": 2}}]

    def _good_fp8_cand(a: Any, b: Any, a_scale: Any, b_scale: Any) -> Any:
        return fp8_block_scaled_gemm_oracle(
            a,
            b,
            a_scale,
            b_scale,
            out_dtype="bfloat16",
            arch=arch,
            manufacturer=manufacturer,
        )

    verdict = verify_m2_candidate(
        _good_fp8_cand,
        op_family=OP_FP8_BLOCK_SCALED_GEMM,
        definition=definition,
        workloads=workloads,
        destination_passing_style=False,
        arch=arch,
        manufacturer=manufacturer,
    )
    assert verdict["passed"] is True
    assert verdict["workloads_evaluated"] == 2

    # Drift check: candidate ignoring b_scale must be rejected!
    def _drifted_fp8_cand(a: Any, b: Any, a_scale: Any, b_scale: Any) -> Any:
        unit_b_scale = M2EvalTensor(
            [1.0] * b_scale.numel(), b_scale.shape, dtype="float32"
        )
        return fp8_block_scaled_gemm_oracle(
            a, b, a_scale, unit_b_scale, out_dtype="bfloat16"
        )

    bad_verdict = verify_m2_candidate(
        _drifted_fp8_cand,
        op_family=OP_FP8_BLOCK_SCALED_GEMM,
        definition=definition,
        workloads=workloads,
        arch=arch,
        manufacturer=manufacturer,
    )
    assert bad_verdict["passed"] is False


def test_fp8_fnuz_rejects_negative_zero_and_illegal_arch_combinations() -> None:
    neg_zero_fnuz = M2EvalTensor(
        [-0.0, 1.0, 2.0, -1.5], (2, 2), dtype="float8_e4m3fnuz"
    )
    scale = M2EvalTensor([0.5], (1,), dtype="float32")
    with pytest.raises(ValueError, match="negative-zero"):
        dequantize_fp8_block_scaled_to_fp32(
            neg_zero_fnuz, scale, arch="gfx942", manufacturer="amd"
        )

    # e4m3fn on gfx942 must fail closed; e4m3fnuz on sm_90a/gfx950 must fail closed.
    with pytest.raises(ValueError, match="illegal on architecture"):
        validate_m2_definition_legality(
            OP_FP8_BLOCK_SCALED_GEMM,
            _sample_fp8_definition("float8_e4m3fn"),
            arch="gfx942",
            manufacturer="amd",
        )
    with pytest.raises(ValueError, match="illegal on architecture"):
        validate_m2_definition_legality(
            OP_FP8_BLOCK_SCALED_GEMM,
            _sample_fp8_definition("float8_e4m3fnuz"),
            arch="sm_90a",
            manufacturer="nvidia",
        )
    with pytest.raises(ValueError, match="illegal on architecture"):
        validate_m2_definition_legality(
            OP_FP8_BLOCK_SCALED_GEMM,
            _sample_fp8_definition("float8_e4m3fnuz"),
            arch="gfx950",
            manufacturer="amd",
        )


def _sample_moe_grouped_definition() -> dict[str, Any]:
    return {
        "name": "moe_grouped_gemm_test",
        "op_type": OP_MOE_GROUPED_GEMM,
        "axes": {
            "num_tokens": {"type": "var"},
            "hidden_size": {"type": "const", "value": 8},
            "intermediate_size_local": {"type": "const", "value": 6},
            "num_experts_local": {"type": "const", "value": 4},
        },
        "inputs": {
            "x": {"shape": ["num_tokens", "hidden_size"], "dtype": "bfloat16"},
            "weights": {
                "shape": [
                    "num_experts_local",
                    "intermediate_size_local",
                    "hidden_size",
                ],
                "dtype": "bfloat16",
            },
            "group_offsets": {"shape": [5], "dtype": "int32"},
            "expert_ids": {"shape": ["num_experts_local"], "dtype": "int32"},
        },
        "outputs": {
            "out": {
                "shape": ["num_tokens", "intermediate_size_local"],
                "dtype": "bfloat16",
            },
        },
    }


def test_moe_grouped_gemm_nonzero_skewed_and_empty_expert_synthesis_and_parity() -> (
    None
):
    # 1. Skewed routing with M=10, E=4: must have M_e == 0 empty expert, skewed hot expert, and non-zero expert_ids.
    offsets, expert_ids = synthesize_moe_routing(10, 4, seed=2)
    assert offsets[0] == 0
    assert offsets[-1] == 10
    group_counts = [offsets[i + 1] - offsets[i] for i in range(4)]
    assert 0 in group_counts, f"Expected >= 1 empty expert (M_e=0), got {group_counts}"
    assert max(group_counts) >= 6, f"Expected skewed hot expert, got {group_counts}"
    assert any(eid > 0 for eid in expert_ids)
    assert len(set(expert_ids)) == 4
    assert all(0 <= eid < 4 for eid in expert_ids)

    # 2. Decode regime M < E (M=3, E=8): multiple empty experts and exact sum == 3.
    dec_offs, dec_eids = synthesize_moe_routing(3, 8, seed=1)
    assert dec_offs[0] == 0 and dec_offs[-1] == 3
    dec_counts = [dec_offs[i + 1] - dec_offs[i] for i in range(8)]
    assert dec_counts.count(0) >= 5
    assert sum(dec_counts) == 3
    assert any(eid > 0 for eid in dec_eids)

    # 3. End-to-end input synthesis + oracle parity + drift rejection.
    definition = _sample_moe_grouped_definition()
    batches = generate_m2_inputs(
        None,
        definition,
        [{"axes": {"num_tokens": 10}}, {"axes": {"num_tokens": 2}}],
        op_family=OP_MOE_GROUPED_GEMM,
    )
    assert len(batches) == 2
    x0, w0, go0, eid0 = batches[0]
    assert x0.shape == (10, 8)
    assert w0.shape == (4, 6, 8)
    offs0 = [int(v) for v in go0._vals]
    assert offs0[0] == 0 and offs0[-1] == 10
    assert any(offs0[i + 1] == offs0[i] for i in range(4))
    assert any(int(v) != 0 for v in eid0._vals)

    def _valid_moe_cand(
        x: Any, weights: Any, group_offsets: Any, expert_ids: Any
    ) -> Any:
        return moe_grouped_gemm_oracle(
            x, weights, group_offsets, expert_ids, out_dtype="bfloat16"
        )

    res = verify_m2_candidate(
        _valid_moe_cand,
        op_family=OP_MOE_GROUPED_GEMM,
        definition=definition,
        workloads=[{"axes": {"num_tokens": 10}}, {"axes": {"num_tokens": 2}}],
    )
    assert res["passed"] is True
    assert res["workloads_evaluated"] == 3

    # Candidate that ignores expert_ids and uses identity [0..E-1] must fail parity!
    def _wrong_expert_routing_cand(
        x: Any, weights: Any, group_offsets: Any, expert_ids: Any
    ) -> Any:
        del expert_ids
        return moe_grouped_gemm_oracle(
            x, weights, group_offsets, expert_ids=None, out_dtype="bfloat16"
        )

    bad_res = verify_m2_candidate(
        _wrong_expert_routing_cand,
        op_family=OP_MOE_GROUPED_GEMM,
        definition=definition,
        workloads=[{"axes": {"num_tokens": 10}}],
    )
    assert bad_res["passed"] is False


def test_destination_passing_style_m2_only_aliasing_and_sentinel_oob_guards() -> None:
    # 1. M1 families strictly forbid destination_passing_style=True.
    for m1_op in (
        "rmsnorm",
        "layernorm",
        "rope_kv_append",
        "moe_router_topk",
        "paged_attention",
    ):
        with pytest.raises(
            ValueError, match="destination_passing_style=True is forbidden"
        ):
            validate_destination_passing_style(m1_op, True)

    definition = _sample_moe_grouped_definition()

    # 2. Valid M2 DPS candidate writing in-place into out= and returning None.
    def _dps_inplace_cand(
        x: Any,
        weights: Any,
        group_offsets: Any,
        expert_ids: Any,
        *,
        out: Any,
    ) -> None:
        computed = moe_grouped_gemm_oracle(
            x, weights, group_offsets, expert_ids, out_dtype="bfloat16"
        )
        out.copy_from_flat(computed._vals)

    dps_ok = verify_m2_candidate(
        _dps_inplace_cand,
        op_family=OP_MOE_GROUPED_GEMM,
        definition=definition,
        workloads=[{"axes": {"num_tokens": 8}}],
        destination_passing_style=True,
    )
    assert dps_ok["passed"] is True
    assert dps_ok["destination_passing_style"] is True

    # 3. Input-output aliasing protection: passing x or a slice of x as out_buffer fails closed!
    sample_inputs = generate_m2_inputs(
        None,
        definition,
        [{"axes": {"num_tokens": 6}}],
        op_family=OP_MOE_GROUPED_GEMM,
    )[0]
    aliased_out = sample_inputs[0].slice_flat(0, 36, (6, 6))
    with pytest.raises(ValueError, match="aliases read-only input"):
        invoke_m2_candidate(
            _dps_inplace_cand,
            sample_inputs,
            op_family=OP_MOE_GROUPED_GEMM,
            destination_passing_style=True,
            out_buffer=aliased_out,
        )

    # 4. Return-value candidate returning an alias of input fails closed!
    def _aliasing_return_cand(
        x: Any, weights: Any, group_offsets: Any, expert_ids: Any
    ) -> Any:
        del weights, group_offsets, expert_ids
        return x.slice_flat(0, 36, (6, 6))

    with pytest.raises(ValueError, match="aliases read-only input"):
        invoke_m2_candidate(
            _aliasing_return_cand,
            sample_inputs,
            op_family=OP_MOE_GROUPED_GEMM,
            destination_passing_style=False,
        )

    # 5. DPS candidate ignoring out= and returning a freshly allocated tensor fails closed!
    def _ignores_out_cand(
        x: Any, weights: Any, group_offsets: Any, expert_ids: Any, *, out: Any
    ) -> Any:
        del out
        return moe_grouped_gemm_oracle(
            x, weights, group_offsets, expert_ids, out_dtype="bfloat16"
        )

    fresh_out, _ = allocate_guarded_output_buffer((6, 6), dtype="bfloat16")
    with pytest.raises(RuntimeError, match="freshly allocated tensor"):
        invoke_m2_candidate(
            _ignores_out_cand,
            sample_inputs,
            op_family=OP_MOE_GROUPED_GEMM,
            destination_passing_style=True,
            out_buffer=fresh_out,
        )

    # 6. Out-of-bounds sentinel detection (both prefix underflow and suffix overflow).
    def _oob_overflow_cand(
        x: Any, weights: Any, group_offsets: Any, expert_ids: Any, *, out: Any
    ) -> None:
        computed = moe_grouped_gemm_oracle(
            x, weights, group_offsets, expert_ids, out_dtype="bfloat16"
        )
        out.copy_from_flat(computed._vals)
        # Corrupt 1 element past end of out slice inside backing buffer!
        out._storage[out._offset + out.numel()] = 999.0

    with pytest.raises(RuntimeError, match="Out-of-bounds write detected"):
        verify_m2_candidate(
            _oob_overflow_cand,
            op_family=OP_MOE_GROUPED_GEMM,
            definition=definition,
            workloads=[{"axes": {"num_tokens": 6}}],
            destination_passing_style=True,
        )

    # 7. Read-only input mutation detection fails closed!
    def _mutates_input_cand(
        x: Any, weights: Any, group_offsets: Any, expert_ids: Any, *, out: Any
    ) -> None:
        computed = moe_grouped_gemm_oracle(
            x, weights, group_offsets, expert_ids, out_dtype="bfloat16"
        )
        x._storage[x._offset] = 777.0
        out.copy_from_flat(computed._vals)

    with pytest.raises(RuntimeError, match="mutated in-place"):
        verify_m2_candidate(
            _mutates_input_cand,
            op_family=OP_MOE_GROUPED_GEMM,
            definition=definition,
            workloads=[{"axes": {"num_tokens": 6}}],
            destination_passing_style=True,
        )


def test_forge_verifier_accepts_m2_dps_and_rejects_m1_dps_or_unsupported_fp8_arch(
    tmp_path: Path,
) -> None:
    def _stub_executor(
        entry: dict[str, Any],
        _definition: dict[str, Any],
        _workloads: list[dict[str, Any]],
        _solution: dict[str, Any],
        _out_dir: Path,
    ) -> dict[str, Any]:
        del entry
        return {
            "status": "PASSED",
            "correctness": {
                "allclose_passed": True,
                "max_abs_error": 1e-3,
                "max_relative_error": 1e-3,
            },
            "performance": {
                "speedup_factor": 1.25,
                "latency_ms": 0.4,
                "reference_latency_ms": 0.5,
            },
        }

    # 1. Valid M2 fp8_block_scaled_gemm with destination_passing_style=True on sm_90a PASSES.
    in_dir = tmp_path / "in_ok"
    out_dir = tmp_path / "out_ok"
    (in_dir / "definitions").mkdir(parents=True)
    (out_dir / "kernels").mkdir(parents=True)
    (out_dir / "solutions").mkdir(parents=True)

    fp8_key = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.34.0",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family=OP_FP8_BLOCK_SCALED_GEMM,
        const_axes={"N": 8, "K": 8},
        input_dtypes=["float8_e4m3fn", "float8_e4m3fn", "float32", "float32"],
        output_dtypes=["bfloat16"],
        allow_fp8_block_scaled=True,
    )
    def_obj = _sample_fp8_definition("float8_e4m3fn")
    def_obj["name"] = "fp8_bs_sm90a"
    def_obj["local_kernel_key"] = fp8_key
    (in_dir / "definitions" / "fp8_bs_sm90a.json").write_text(
        json.dumps(def_obj), encoding="utf-8"
    )
    (out_dir / "kernels" / "k.py").write_text(
        "def run(a, b, a_scale, b_scale, *, out):\n    return out\n",
        encoding="utf-8",
    )
    (out_dir / "solutions" / "s.json").write_text(
        json.dumps(
            {
                "name": "sol_fp8",
                "definition": "fp8_bs_sm90a",
                "spec": {"destination_passing_style": True},
            }
        ),
        encoding="utf-8",
    )
    (out_dir / "dispatch-manifest.json").write_text(
        json.dumps(
            {
                "schemaVersion": DISPATCH_MANIFEST_SCHEMA_VERSION,
                "compatibility": {
                    "engine": "vLLM",
                    "engineVersion": "0.34.0",
                    "manufacturer": "nvidia",
                    "architecture": "sm_90a",
                },
                "entries": [
                    {
                        "localKernelKey": fp8_key,
                        "definition": "fp8_bs_sm90a",
                        "libraryPath": "kernels/k.py",
                        "solutionPath": "solutions/s.json",
                        "entrypoint": "run",
                    }
                ],
            }
        ),
        encoding="utf-8",
    )
    report_ok = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=tmp_path / "rep_ok.json",
        executor=_stub_executor,
    )
    assert report_ok.overall_status == "PASSED"
    assert report_ok.passed_count == 1

    # 2. M1 rmsnorm with destination_passing_style=True MUST FAIL CLOSED!
    m1_out = tmp_path / "out_m1_dps"
    (m1_out / "kernels").mkdir(parents=True)
    (m1_out / "solutions").mkdir(parents=True)
    rms_key = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.34.0",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="rmsnorm",
        const_axes={"hidden_size": 64},
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )
    (m1_out / "kernels" / "rms.py").write_text(
        "def run(x, w, *, out):\n    return out\n", encoding="utf-8"
    )
    (m1_out / "solutions" / "rms.json").write_text(
        json.dumps({"name": "rms_dps", "spec": {"destination_passing_style": True}}),
        encoding="utf-8",
    )
    (m1_out / "dispatch-manifest.json").write_text(
        json.dumps(
            {
                "schemaVersion": DISPATCH_MANIFEST_SCHEMA_VERSION,
                "compatibility": {
                    "engine": "vLLM",
                    "engineVersion": "0.34.0",
                    "manufacturer": "nvidia",
                    "architecture": "sm_90a",
                },
                "entries": [
                    {
                        "localKernelKey": rms_key,
                        "definition": "rmsnorm_64",
                        "libraryPath": "kernels/rms.py",
                        "solutionPath": "solutions/rms.json",
                        "entrypoint": "run",
                    }
                ],
            }
        ),
        encoding="utf-8",
    )
    rep_m1_dps = verify_forge_output(
        input_dir=tmp_path / "empty_in",
        output_dir=m1_out,
        report_path=tmp_path / "rep_m1_dps.json",
        executor=_stub_executor,
    )
    assert rep_m1_dps.overall_status == "FAILED"
    assert "destination_passing_style" in rep_m1_dps.entries[0]["reason"]

    # Also verify kernel_loader rejects M1 DPS manifest entries fail-closed.
    load_st = load_kernel_dispatch_manifest(
        m1_out,
        engine="vLLM",
        engine_version="0.34.0",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert load_st.kernel_load_error == UNSUPPORTED_KERNEL_ARTIFACT_ERROR
    assert load_st.loaded_kernel_keys == []


class _MiniMoETensor:
    def __init__(
        self,
        shape: tuple[int, ...],
        dtype: str = "bfloat16",
        tag: str = "stock_in",
    ) -> None:
        self.shape = shape
        self.dtype = dtype
        self.device = "cuda"
        self.tag = tag

    def numel(self) -> int:
        n = 1
        for d in self.shape:
            n *= d
        return n

    def element_size(self) -> int:
        return 2

    def data_ptr(self) -> int:
        return id(self) * 64

    def clone(self) -> _MiniMoETensor:
        return _MiniMoETensor(self.shape, dtype=self.dtype, tag=self.tag)


def _install_mock_torch_for_moe(monkeypatch: pytest.MonkeyPatch) -> Any:
    capturing = [False]
    compiling = [False]

    class CUDAGraph:
        def __init__(self) -> None:
            self.replays = 0

        def capture_begin(self, *_a: Any, **_k: Any) -> None:
            capturing[0] = True

        def capture_end(self) -> None:
            capturing[0] = False

        def replay(self) -> None:
            self.replays += 1

    def custom_op(
        qualname: str,
        fn: Any,
        mutates_args: tuple[str, ...] = (),
        schema: str = "",
    ) -> Any:
        del qualname, mutates_args, schema

        class _OpHandle:
            def __call__(self, *args: Any, **kwargs: Any) -> Any:
                return fn(*args, **kwargs)

            @staticmethod
            def register_fake(_fake_fn: Any) -> None:
                return None

        return _OpHandle()

    torch_mod = types.ModuleType("torch")
    torch_mod.bfloat16 = "bfloat16"  # type: ignore[attr-defined]
    torch_mod.cuda = types.SimpleNamespace(  # type: ignore[attr-defined]
        is_available=lambda: True,
        is_current_stream_capturing=lambda: capturing[0],
        CUDAGraph=CUDAGraph,
        graphs=types.SimpleNamespace(CUDAGraph=CUDAGraph),
    )
    torch_mod.compiler = types.SimpleNamespace(  # type: ignore[attr-defined]
        is_compiling=lambda: compiling[0]
    )
    torch_mod.library = types.SimpleNamespace(custom_op=custom_op)  # type: ignore[attr-defined]
    torch_mod.empty = (  # type: ignore[attr-defined]
        lambda shape, device="cuda", dtype="bfloat16": _MiniMoETensor(
            tuple(shape), dtype=str(dtype), tag="dps_alloc"
        )
    )
    torch_mod.empty_like = lambda x: _MiniMoETensor(x.shape, dtype=x.dtype, tag="fake")  # type: ignore[attr-defined]
    torch_mod._set_compiling = lambda flag: compiling.__setitem__(0, bool(flag))  # type: ignore[attr-defined]
    monkeypatch.setitem(sys.modules, "torch", torch_mod)
    return torch_mod


def _write_moe_bundle(
    root: Path,
    *,
    engine: str,
    engine_version: str,
    manufacturer: str,
    arch: str,
    entries_spec: list[dict[str, Any]],
) -> tuple[dict[str, str], str]:
    (root / "kernels").mkdir(parents=True, exist_ok=True)
    (root / "solutions").mkdir(parents=True, exist_ok=True)
    manifest_entries: list[dict[str, Any]] = []
    keys_by_op: dict[str, str] = {}

    for idx, spec in enumerate(entries_spec):
        op_fam = spec["op_family"]
        const_axes = spec["const_axes"]
        dps = bool(spec.get("dps", False))
        key = format_local_kernel_key(
            engine=engine,
            engine_version=engine_version,
            manufacturer=manufacturer,
            arch=arch,
            op_family=op_fam,
            const_axes=const_axes,
            input_dtypes=spec.get("input_dtypes", ["bfloat16", "bfloat16", "int32"]),
            output_dtypes=["bfloat16"],
            allow_fp8_block_scaled=True,
        )
        keys_by_op[op_fam] = key
        lib_rel = f"kernels/{op_fam}_{idx}.py"
        sol_rel = f"solutions/{op_fam}_{idx}.json"
        (root / lib_rel).write_text(spec["source"], encoding="utf-8")
        (root / sol_rel).write_text(
            json.dumps(
                {
                    "name": f"sol_{idx}",
                    "constAxes": const_axes,
                    "spec": {"destination_passing_style": dps},
                }
            ),
            encoding="utf-8",
        )
        manifest_entries.append(
            {
                "localKernelKey": key,
                "definition": f"{op_fam}_{idx}",
                "libraryPath": lib_rel,
                "solutionPath": sol_rel,
                "entrypoint": "run",
                "constAxes": const_axes,
            }
        )

    manifest = {
        "schemaVersion": DISPATCH_MANIFEST_SCHEMA_VERSION,
        "compatibility": {
            "engine": engine,
            "engineVersion": engine_version,
            "manufacturer": manufacturer,
            "architecture": arch,
        },
        "entries": manifest_entries,
    }
    raw = json.dumps(manifest, sort_keys=True).encode("utf-8")
    (root / "dispatch-manifest.json").write_bytes(raw)
    digest = f"sha256:{hashlib.sha256(raw).hexdigest()}"
    return keys_by_op, digest


def test_vllm_and_sglang_fused_moe_dispatch_cudagraph_replays_dps_and_rank_aggregation(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    reset_process_kernel_registry()
    torch_mod = _install_mock_torch_for_moe(monkeypatch)

    # 1. vLLM on NVIDIA sm_90a with BOTH moe_grouped_gemm and DPS fp8_block_scaled_gemm.
    vllm_bundle = tmp_path / "vllm_moe_bundle"
    keys, digest = _write_moe_bundle(
        vllm_bundle,
        engine="vLLM",
        engine_version="0.34.0",
        manufacturer="nvidia",
        arch="sm_90a",
        entries_spec=[
            {
                "op_family": OP_MOE_GROUPED_GEMM,
                "const_axes": {"hidden_size": 64, "num_experts_local": 8},
                "source": (
                    "def run(hidden_states, w1, w2, topk_weights=None, topk_ids=None, **kw):\n"
                    "    return ('forged_vllm_moe', hidden_states)\n"
                ),
            },
            {
                "op_family": OP_FP8_BLOCK_SCALED_GEMM,
                "const_axes": {"hidden_size": 64, "out_dim": 128},
                "dps": True,
                "input_dtypes": [
                    "float8_e4m3fn",
                    "float8_e4m3fn",
                    "float32",
                    "float32",
                ],
                "source": (
                    "def run(a, b, a_scale, b_scale, *, out):\n"
                    "    out.tag = 'forged_dps_fp8'\n"
                    "    return out\n"
                ),
            },
        ],
    )
    moe_key = keys[OP_MOE_GROUPED_GEMM]
    fp8_key = keys[OP_FP8_BLOCK_SCALED_GEMM]

    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(vllm_bundle))
    monkeypatch.setenv("GPUSTACK_ENGINE_VERSION", "0.34.0")
    monkeypatch.setenv("GPUSTACK_HARDWARE_MANUFACTURER", "nvidia")
    monkeypatch.setenv("GPUSTACK_HARDWARE_ARCHITECTURE", "sm_90a")
    get_process_kernel_registry().set_worker_identity(
        rank=0, worker_boot_id="worker-rank-0"
    )

    vllm_moe_mod = types.ModuleType("vllm.model_executor.layers.fused_moe")
    vllm_moe_mod.fused_experts = (  # type: ignore[attr-defined]
        lambda hidden_states, w1, w2, topk_weights=None, topk_ids=None, **kw: (
            "stock_vllm_moe",
            hidden_states,
        )
    )
    vllm_moe_mod.w8a8_block_fp8_matmul = (  # type: ignore[attr-defined]
        lambda a, b, a_scale, b_scale: ("stock_fp8", a)
    )

    assert apply_moe_target_hook("vllm.model_executor.layers.fused_moe", vllm_moe_mod)
    assert patch_torch_cuda_graph(torch_mod) is True
    assert vllm_moe_mod._gpustack_moe_capabilities == {
        OP_MOE_GROUPED_GEMM: HOOK_STATUS_SERVING_HOOKED,
        OP_FP8_BLOCK_SCALED_GEMM: HOOK_STATUS_SERVING_HOOKED,
    }

    hs64 = _MiniMoETensor((4, 64))
    hs128 = _MiniMoETensor((4, 128))
    w1 = _MiniMoETensor((8, 128, 64))
    w2 = _MiniMoETensor((8, 64, 64))
    tw = _MiniMoETensor((4, 2))
    ti = _MiniMoETensor((4, 2), dtype="int32")

    # (a) CUDAGraph capture-only: graph_captures=1, graph_bound_replays=0, applicable=0.
    graph = torch_mod.cuda.CUDAGraph()
    graph.capture_begin()
    cap_res = vllm_moe_mod.fused_experts(hs64, w1, w2, tw, ti)
    graph.capture_end()
    assert cap_res[0] == "forged_vllm_moe"

    cap_stats = get_process_kernel_report(engine="vLLM")["kernel_dispatch_stats"][
        moe_key
    ]
    assert cap_stats["graph_captures"] == 1
    assert cap_stats["graph_bound_replays"] == 0
    assert cap_stats["applicable_invocations"] == 0

    # (b) Pure CUDAGraph replay (4x): increments graph_bound_replays and applicable_invocations!
    for _ in range(4):
        graph.replay()

    rep_after_replay = get_process_kernel_report(engine="vLLM")
    assert rep_after_replay["dispatch_manifest_digest"] == digest
    s_moe = rep_after_replay["kernel_dispatch_stats"][moe_key]
    assert s_moe["graph_bound_replays"] == 4
    assert s_moe["applicable_invocations"] == 4
    assert s_moe["eager_hits"] == 0

    # (c) Eager hit, shape mismatch, torch.compile custom_op hit, and compile_bypass.
    assert vllm_moe_mod.fused_experts(hs64, w1, w2, tw, ti)[0] == "forged_vllm_moe"
    assert vllm_moe_mod.fused_experts(hs128, w1, w2, tw, ti)[0] == "stock_vllm_moe"

    torch_mod._set_compiling(True)
    assert vllm_moe_mod.fused_experts(hs64, w1, w2)[0] == "forged_vllm_moe"
    # Passing non-tensor keyword triggers compile_bypass cleanly back to stock!
    assert (
        vllm_moe_mod.fused_experts(hs64, w1, w2, inplace=False)[0] == "stock_vllm_moe"
    )
    torch_mod._set_compiling(False)

    # (d) FP8 block-scaled GEMM DPS runtime dispatch hit!
    a_fp8 = _MiniMoETensor((4, 64), dtype="float8_e4m3fn")
    b_fp8 = _MiniMoETensor((128, 64), dtype="float8_e4m3fn")
    as_t = _MiniMoETensor((1, 1), dtype="float32")
    bs_t = _MiniMoETensor((1, 1), dtype="float32")
    fp8_out = vllm_moe_mod.w8a8_block_fp8_matmul(a_fp8, b_fp8, as_t, bs_t)
    assert fp8_out.tag == "forged_dps_fp8"
    assert fp8_out.shape == (4, 128)

    rank0_report = get_process_kernel_report(engine="vLLM")
    s_final = rank0_report["kernel_dispatch_stats"][moe_key]
    assert s_final["graph_captures"] == 1
    assert s_final["graph_bound_replays"] == 4
    assert s_final["eager_hits"] == 1
    assert s_final["compiled_hits"] == 1
    assert s_final["compile_bypasses"] == 1
    assert s_final["shape_mismatches"] == 1
    assert s_final["applicable_invocations"] == 7

    s_fp8 = rank0_report["kernel_dispatch_stats"][fp8_key]
    assert s_fp8["eager_hits"] == 1
    assert s_fp8["applicable_invocations"] == 1

    # 2. SGLang on AMD gfx942: test EPMoE + fused_moe + CUDAGraph replay + runtime_fallbacks + multi-rank merge.
    reset_process_kernel_registry()
    sgl_bundle = tmp_path / "sgl_moe_bundle"
    sgl_keys, _ = _write_moe_bundle(
        sgl_bundle,
        engine="SGLang",
        engine_version="0.5.23",
        manufacturer="amd",
        arch="gfx942",
        entries_spec=[
            {
                "op_family": OP_MOE_GROUPED_GEMM,
                "const_axes": {"hidden_size": 32, "num_experts_local": 4},
                "source": (
                    "CALLS = 0\n"
                    "def run(hidden_states, w1, w2, topk_weights, topk_ids, **kw):\n"
                    "    global CALLS\n"
                    "    CALLS += 1\n"
                    "    if CALLS >= 3:\n"
                    "        raise RuntimeError('simulated runtime fault')\n"
                    "    return ('forged_sglang_moe', hidden_states)\n"
                ),
            }
        ],
    )
    sgl_moe_key = sgl_keys[OP_MOE_GROUPED_GEMM]
    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(sgl_bundle))
    monkeypatch.setenv("GPUSTACK_ENGINE_VERSION", "0.5.23")
    monkeypatch.setenv("GPUSTACK_HARDWARE_MANUFACTURER", "amd")
    monkeypatch.setenv("GPUSTACK_HARDWARE_ARCHITECTURE", "gfx942")
    get_process_kernel_registry().set_worker_identity(
        rank=1, worker_boot_id="sgl-rank-1"
    )

    sgl_mod = types.ModuleType("sglang.srt.layers.moe.fused_moe_triton")

    class EPMoE:
        def __init__(self) -> None:
            self.hidden_size = 32
            self.num_local_experts = 4
            self.w13_weight = _MiniMoETensor((4, 64, 32))

        def forward_hip(
            self,
            hidden_states: Any,
            w1: Any,
            w2: Any,
            topk_weights: Any,
            topk_ids: Any,
        ) -> Any:
            return ("stock_sglang_epmoe", hidden_states)

    sgl_mod.EPMoE = EPMoE  # type: ignore[attr-defined]
    patch_sglang_fused_moe_module(sgl_mod)
    patch_torch_cuda_graph(torch_mod)

    ep_layer = sgl_mod.EPMoE()
    x32 = _MiniMoETensor((2, 32))
    w1_sgl = _MiniMoETensor((4, 64, 32))
    w2_sgl = _MiniMoETensor((4, 32, 32))
    tw_sgl = _MiniMoETensor((2, 2))
    ti_sgl = _MiniMoETensor((2, 2), dtype="int32")

    # Call 1 (graph capture) + 2 replays -> CALLS == 1
    sgl_graph = torch_mod.cuda.CUDAGraph()
    sgl_graph.capture_begin()
    assert (
        ep_layer.forward_hip(x32, w1_sgl, w2_sgl, tw_sgl, ti_sgl)[0]
        == "forged_sglang_moe"
    )
    sgl_graph.capture_end()
    sgl_graph.replay()
    sgl_graph.replay()

    # Call 2 (eager) -> CALLS == 2 (succeeds)
    assert (
        ep_layer.forward_hip(x32, w1_sgl, w2_sgl, tw_sgl, ti_sgl)[0]
        == "forged_sglang_moe"
    )
    # Call 3 (eager) -> CALLS == 3 (raises -> runtime_fallbacks=1, disables override, returns stock!)
    assert (
        ep_layer.forward_hip(x32, w1_sgl, w2_sgl, tw_sgl, ti_sgl)[0]
        == "stock_sglang_epmoe"
    )
    # Subsequent replay of disabled override increments applicable_invocations ONLY, not graph_bound_replays!
    sgl_graph.replay()

    sgl_rep = get_process_kernel_report(engine="SGLang")
    s_sgl = sgl_rep["kernel_dispatch_stats"][sgl_moe_key]
    assert s_sgl["graph_captures"] == 1
    assert s_sgl["graph_bound_replays"] == 2
    assert s_sgl["eager_hits"] == 1
    assert s_sgl["runtime_fallbacks"] == 1
    assert s_sgl["applicable_invocations"] == 5

    # Verify multi-rank aggregation deduplicates by worker_boot_id and sums distinct ranks.
    rank0_clone = json.loads(json.dumps(sgl_rep))
    rank0_clone["worker_boot_id"] = "sgl-rank-0"
    rank0_clone["rank"] = 0
    rank0_clone["worker_ranks"][0]["worker_boot_id"] = "sgl-rank-0"
    rank0_clone["worker_ranks"][0]["rank"] = 0
    merged = aggregate_kernel_reports([rank0_clone, sgl_rep, sgl_rep])
    assert len(merged["worker_ranks"]) == 2
    assert merged["kernel_dispatch_stats"][sgl_moe_key]["graph_bound_replays"] == 4
    assert merged["kernel_dispatch_stats"][sgl_moe_key]["applicable_invocations"] == 10

    reset_process_kernel_registry()


def test_patch_vllm_fused_moe_skips_fp8_override_when_runtime_arch_is_unsupported(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    reset_process_kernel_registry()
    _install_mock_torch_for_moe(monkeypatch)

    bundle = tmp_path / "fp8_bundle_on_sm80"
    _write_moe_bundle(
        bundle,
        engine="vLLM",
        engine_version="0.34.0",
        manufacturer="nvidia",
        arch="sm_90a",
        entries_spec=[
            {
                "op_family": OP_FP8_BLOCK_SCALED_GEMM,
                "const_axes": {"hidden_size": 64, "out_dim": 128},
                "input_dtypes": [
                    "float8_e4m3fn",
                    "float8_e4m3fn",
                    "float32",
                    "float32",
                ],
                "source": "def run(a, b, a_scale, b_scale):\n    return ('forged', a)\n",
            }
        ],
    )
    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(bundle))
    monkeypatch.setenv("GPUSTACK_ENGINE_VERSION", "0.34.0")
    monkeypatch.setenv("GPUSTACK_HARDWARE_MANUFACTURER", "nvidia")
    monkeypatch.setenv("GPUSTACK_HARDWARE_ARCHITECTURE", "sm_80")

    mod = types.ModuleType("vllm.model_executor.layers.fused_moe")
    mod.w8a8_block_fp8_matmul = lambda a, b, as_, bs_: ("stock_sm80", a)  # type: ignore[attr-defined]
    st = patch_vllm_fused_moe_module(mod)
    assert st.loaded_kernel_keys == []
    reset_process_kernel_registry()


def test_prefix_underflow_sentinel_inactive_expert_and_3d_fp8_grouped_moe() -> None:
    definition = _sample_moe_grouped_definition()

    # 1. Prefix underflow 1 element BEFORE out slice must also fail closed!
    def _oob_underflow_cand(
        x: Any, weights: Any, group_offsets: Any, expert_ids: Any, *, out: Any
    ) -> None:
        computed = moe_grouped_gemm_oracle(
            x, weights, group_offsets, expert_ids, out_dtype="bfloat16"
        )
        out.copy_from_flat(computed._vals)
        out._storage[out._offset - 1] = -999.0

    with pytest.raises(RuntimeError, match="Out-of-bounds write detected"):
        verify_m2_candidate(
            _oob_underflow_cand,
            op_family=OP_MOE_GROUPED_GEMM,
            definition=definition,
            workloads=[{"axes": {"num_tokens": 4}}],
            destination_passing_style=True,
        )

    # 2. Trailing positional `out` parameter works cleanly in DPS mode.
    def _positional_dps_cand(
        x: Any, weights: Any, group_offsets: Any, expert_ids: Any, out: Any
    ) -> Any:
        computed = moe_grouped_gemm_oracle(
            x, weights, group_offsets, expert_ids, out_dtype="bfloat16"
        )
        out.copy_from_flat(computed._vals)
        return out

    pos_verdict = verify_m2_candidate(
        _positional_dps_cand,
        op_family=OP_MOE_GROUPED_GEMM,
        definition=definition,
        workloads=[{"axes": {"num_tokens": 5}}],
        destination_passing_style=True,
    )
    assert pos_verdict["passed"] is True

    # 3. Inactive expert_id == -1 allowed iff M_e == 0; rejected when M_e > 0.
    x = M2EvalTensor([0.5] * 16, (4, 4), dtype="bfloat16")
    w = M2EvalTensor([0.25] * (3 * 2 * 4), (3, 2, 4), dtype="bfloat16")
    offs_zero_inactive = M2EvalTensor([0, 0, 4, 4], (4,), dtype="int32")
    eids_zero_inactive = M2EvalTensor([-1, 2, -1], (3,), dtype="int32")
    out_ok = moe_grouped_gemm_oracle(x, w, offs_zero_inactive, eids_zero_inactive)
    assert out_ok.shape == (4, 2)

    offs_bad_inactive = M2EvalTensor([0, 2, 4, 4], (4,), dtype="int32")
    with pytest.raises(ValueError, match="Inactive expert_id -1"):
        moe_grouped_gemm_oracle(x, w, offs_bad_inactive, eids_zero_inactive)

    # 4. 3D FP8 block-scaled moe_grouped_gemm oracle on gfx942 (e4m3fnuz).
    x_fp8 = M2EvalTensor([1.0] * 16, (4, 4), dtype="float8_e4m3fnuz")
    w_fp8 = M2EvalTensor([0.5] * (2 * 4 * 4), (2, 4, 4), dtype="float8_e4m3fnuz")
    xs = M2EvalTensor([0.5] * 8, (4, 2), dtype="float32")
    ws = M2EvalTensor([2.0] * (2 * 2 * 2), (2, 2, 2), dtype="float32")
    offs = M2EvalTensor([0, 0, 4], (3,), dtype="int32")
    eids = M2EvalTensor([0, 1], (2,), dtype="int32")
    fp8_moe_out = moe_grouped_gemm_oracle(
        x_fp8,
        w_fp8,
        offs,
        eids,
        x_scale=xs,
        w_scale=ws,
        arch="gfx942",
        manufacturer="amd",
    )
    assert fp8_moe_out.shape == (4, 4)
    assert all(v == pytest.approx(2.0) for v in fp8_moe_out._vals)


def test_bootstrap_post_import_hook_patches_vllm_and_sglang_fused_moe_in_subprocess(
    tmp_path: Path,
) -> None:
    import os
    import subprocess

    bundle = tmp_path / "boot_bundle"
    keys, _ = _write_moe_bundle(
        bundle,
        engine="vLLM",
        engine_version="0.34.0",
        manufacturer="nvidia",
        arch="sm_90a",
        entries_spec=[
            {
                "op_family": OP_MOE_GROUPED_GEMM,
                "const_axes": {"hidden_size": 16, "num_experts_local": 2},
                "source": (
                    "def run(hidden_states, w1, w2):\n"
                    "    return ('boot_forged_moe', hidden_states)\n"
                ),
            }
        ],
    )
    fake_site = tmp_path / "fake_site"
    vllm_moe_dir = fake_site / "vllm" / "model_executor" / "layers"
    vllm_moe_dir.mkdir(parents=True)
    for pkg_dir in (
        fake_site / "vllm",
        fake_site / "vllm" / "model_executor",
        vllm_moe_dir,
    ):
        (pkg_dir / "__init__.py").write_text("", encoding="utf-8")
    (vllm_moe_dir / "fused_moe.py").write_text(
        "def fused_experts(hidden_states, w1, w2):\n    return ('stock', hidden_states)\n",
        encoding="utf-8",
    )

    repo_python_root = Path(__file__).resolve().parents[1]
    env = dict(os.environ)
    env["GPUSTACK_ENGINE_SENTINEL_ENABLE"] = "1"
    env[ENV_KERNEL_ARTIFACT_DIR] = str(bundle)
    env["GPUSTACK_ENGINE_VERSION"] = "0.34.0"
    env["GPUSTACK_HARDWARE_MANUFACTURER"] = "nvidia"
    env["GPUSTACK_HARDWARE_ARCHITECTURE"] = "sm_90a"
    env["PYTHONPATH"] = os.pathsep.join([str(repo_python_root), str(fake_site)])

    probe_code = (
        "import json\n"
        "from types import SimpleNamespace\n"
        "import vllm.model_executor.layers.fused_moe as fm\n"
        "from gpustack_engine_sentinel.kernel_loader import get_process_kernel_report\n"
        "t = lambda shp: SimpleNamespace(shape=shp, dtype='bfloat16', device='cuda')\n"
        "tag, _ = fm.fused_experts(t((2, 16)), t((2, 32, 16)), t((2, 16, 16)))\n"
        "rep = get_process_kernel_report(engine='vLLM')\n"
        "print(json.dumps({'tag': tag, 'caps': fm._gpustack_moe_capabilities, 'stats': rep['kernel_dispatch_stats']}))\n"
    )
    proc = subprocess.run(
        [sys.executable, "-c", probe_code],
        env=env,
        capture_output=True,
        text=True,
        timeout=15,
        check=True,
    )
    data = json.loads(proc.stdout.strip())
    assert data["tag"] == "boot_forged_moe"
    assert data["caps"][OP_MOE_GROUPED_GEMM] == HOOK_STATUS_SERVING_HOOKED
    assert data["caps"][OP_FP8_BLOCK_SCALED_GEMM] == HOOK_STATUS_SERVING_HOOKED
    assert data["stats"][keys[OP_MOE_GROUPED_GEMM]]["eager_hits"] == 1


def test_m2_round1_review_regressions(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    from gpustack_engine_sentinel.moe_dispatch import (
        _allocate_runtime_dps_out,
        _infer_moe_output_shape,
        make_moe_dispatch_wrapper,
    )
    from gpustack_engine_sentinel.probe import (
        distill_trace_events,
        is_excluded_operator,
    )
    from gpustack_engine_sentinel.verifier_families import generate_family_inputs
    from gpustack_engine_sentinel.verifier_families.moe_gemm import (
        resolve_m2_dps_output_shape,
    )

    reset_process_kernel_registry()
    mock_torch = _install_mock_torch_for_moe(monkeypatch)

    # 1. Undeclared typo'd symbolic axis fails closed with ValueError.
    bad_axis_def = {
        "op_type": "rmsnorm",
        "axes": {
            "hidden_size": {"type": "const", "value": 16},
            "num_tokens": {"type": "var"},
        },
        "inputs": {"x": {"shape": ["num_tokens", "hidden_szie"], "dtype": "bfloat16"}},
        "outputs": {
            "out": {"shape": ["num_tokens", "hidden_size"], "dtype": "bfloat16"}
        },
    }
    with pytest.raises(ValueError, match="undeclared symbolic axis"):
        generate_family_inputs(
            mock_torch, bad_axis_def, [{"axes": {"num_tokens": 4}}], "cpu"
        )

    # 2. distill_trace_events distills fp8_block_scaled_gemm on sm_90a and excludes on sm_80;
    #    exact "linear" is excluded while "fused_linear_rmsnorm" is not excluded as dense GEMM.
    assert is_excluded_operator("linear") is True
    assert is_excluded_operator("fused_linear_rmsnorm") is False
    fp8_events = [
        {
            "ph": "X",
            "cat": "kernel",
            "name": OP_FP8_BLOCK_SCALED_GEMM,
            "dur": 250.0,
            "args": {
                "Input Dims": [[8, 128], [256, 128], [8, 1], [2, 1]],
                "Input type": ["float8_e4m3fn", "float8_e4m3fn", "float32", "float32"],
            },
        }
    ]
    distilled_h100 = distill_trace_events(
        fp8_events,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_90a",
    )
    assert any(
        b["op_family"] == OP_FP8_BLOCK_SCALED_GEMM
        for b in distilled_h100["bottlenecks"]
    )
    distilled_a100 = distill_trace_events(
        fp8_events,
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        architecture="sm_80",
    )
    assert distilled_a100["bottlenecks"] == []

    # 3. resolve_m2_dps_output_shape uses declared definition output shape.
    fp8_def = {
        "axes": {
            "m": {"type": "var"},
            "k": {"type": "const", "value": 16},
            "out_dim": {"type": "const", "value": 32},
        },
        "inputs": {
            "a": {"shape": ["m", "k"], "dtype": "float8_e4m3fn"},
            "b": {"shape": ["out_dim", "k"], "dtype": "float8_e4m3fn"},
        },
        "outputs": {"out": {"shape": ["m", "out_dim"], "dtype": "bfloat16"}},
    }
    t_a = _MiniMoETensor((4, 16), dtype="float8_e4m3fn")
    t_b = _MiniMoETensor((32, 16), dtype="float8_e4m3fn")
    assert resolve_m2_dps_output_shape(
        OP_FP8_BLOCK_SCALED_GEMM, [t_a, t_b], definition=fp8_def
    ) == (4, 32)

    # 4. _allocate_runtime_dps_out rejects weight/const_axes out_dim disagreement.
    from gpustack_engine_sentinel.kernel_loader import LoadedKernelOverride

    mismatch_ov = LoadedKernelOverride(
        local_kernel_key="vllm/0.8/nvidia/sm_90a/fp8_block_scaled_gemm/0123456789abcdef",
        op_family=OP_FP8_BLOCK_SCALED_GEMM,
        definition="fp8_def",
        library_path=tmp_path / "noop.py",
        entrypoint="run",
        const_axes={"out_dim": 64},
        destination_passing_style=True,
    )
    assert _infer_moe_output_shape(mismatch_ov, t_a, t_b, {}) is None
    assert _allocate_runtime_dps_out(mismatch_ov, t_a, t_b, {}, mock_torch) is None
    # 3-D [E, K, N] weight where w_shape[1] == K also enforces declared out_dim cross-check.
    t_w3d_ekn = _MiniMoETensor((2, 16, 32), dtype="float8_e4m3fn")
    assert _infer_moe_output_shape(mismatch_ov, t_a, t_w3d_ekn, {}) is None
    # Reversed reference parameter order (b, a) preserves exact axis binding via ordered_input_names/ref_fn.
    import gpustack_engine_sentinel.verifier_families.moe_gemm as moe_gemm_mod

    assert "ordered_m2_input_names" in moe_gemm_mod.__all__
    reversed_names = ordered_m2_input_names(
        OP_FP8_BLOCK_SCALED_GEMM,
        fp8_def["inputs"],
        ref_fn=lambda b, a: b,
    )
    assert reversed_names == ["b", "a"]
    assert resolve_m2_dps_output_shape(
        OP_FP8_BLOCK_SCALED_GEMM,
        [t_b, t_a],
        definition=fp8_def,
        ordered_input_names=reversed_names,
    ) == (4, 32)

    # 5. _run_compiled supports 5-arg custom_op calls and fake tensor shape/dtype parity.
    bundle = tmp_path / "compiled_5arg"
    keys, _ = _write_moe_bundle(
        bundle,
        engine="vLLM",
        engine_version="0.34.0",
        manufacturer="nvidia",
        arch="sm_90a",
        entries_spec=[
            {
                "op_family": OP_FP8_BLOCK_SCALED_GEMM,
                "const_axes": {"hidden_size": 16, "out_dim": 32},
                "source": ("def run(a, b, a_s, b_s, bias):\n    return bias\n"),
            }
        ],
    )
    monkeypatch.setenv(ENV_KERNEL_ARTIFACT_DIR, str(bundle))
    monkeypatch.setenv("GPUSTACK_ENGINE_VERSION", "0.34.0")
    monkeypatch.setenv("GPUSTACK_HARDWARE_MANUFACTURER", "nvidia")
    monkeypatch.setenv("GPUSTACK_HARDWARE_ARCHITECTURE", "sm_90a")
    loaded = get_process_kernel_registry().load_from_env(force=True)
    ov = loaded.overrides[keys[OP_FP8_BLOCK_SCALED_GEMM]]

    wrapped = make_moe_dispatch_wrapper(
        lambda *a: a[-1],
        overrides_by_family={OP_FP8_BLOCK_SCALED_GEMM: [ov]},
        preferred_family=OP_FP8_BLOCK_SCALED_GEMM,
        is_method=False,
        target_name="fused_fp8_5arg",
    )
    mock_torch._set_compiling(True)
    bias_out = _MiniMoETensor((4, 32), dtype="bfloat16")
    res = wrapped(
        t_a,
        t_b,
        _MiniMoETensor((4, 1), dtype="float32"),
        _MiniMoETensor((2, 1), dtype="float32"),
        bias_out,
    )
    mock_torch._set_compiling(False)
    assert res is bias_out
    stats = get_process_kernel_report(engine="vLLM")["kernel_dispatch_stats"][
        keys[OP_FP8_BLOCK_SCALED_GEMM]
    ]
    assert stats["compiled_hits"] == 1
    reset_process_kernel_registry()


def test_m2_generator_isolation_and_per_token_grouped_oracle() -> None:
    """PR #941 review: input gen uses private torch.Generator (no global manual_seed) and per-token oracle batches by expert."""
    from types import SimpleNamespace

    from gpustack_engine_sentinel.verifier_families.moe_gemm import (
        _moe_grouped_gemm_oracle_torch,
        generate_m2_inputs,
    )

    # 1. Verify generate_m2_synthetic_inputs uses private Generator instead of mutating torch.manual_seed.
    gen_seeds: list[int] = []
    used_generators: list[Any] = []

    class _FakeGen:
        def __init__(self, device: str = "cpu") -> None:
            self.device = device
            self.seed: int | None = None

        def manual_seed(self, val: int) -> _FakeGen:
            self.seed = val
            gen_seeds.append(val)
            return self

    class _FakeT:
        def __init__(self, shape: tuple[int, ...], dtype: str = "float32") -> None:
            self.shape = shape
            self.dtype = dtype

        def uniform_(self, _lo: float, _hi: float, generator: Any = None) -> _FakeT:
            used_generators.append(generator)
            return self

        def abs(self) -> _FakeT:
            return self

        def __lt__(self, _val: float) -> _FakeT:
            return self

        def __mul__(self, _val: float) -> _FakeT:
            return self

        def to(self, dt: Any) -> _FakeT:
            if not isinstance(dt, str):
                raise TypeError(
                    f"to() received an invalid combination of arguments - got ({type(dt).__name__})"
                )
            return _FakeT(self.shape, dtype=dt)

        def repeat(self, reps: int) -> _FakeT:
            return _FakeT((self.shape[0] * reps,), dtype=self.dtype)

        def __getitem__(self, sl: Any) -> _FakeT:
            if isinstance(sl, slice) and sl.stop is not None:
                return _FakeT((sl.stop,), dtype=self.dtype)
            return self

        def reshape(self, shape: tuple[int, ...]) -> _FakeT:
            return _FakeT(shape, dtype=self.dtype)

        def contiguous(self) -> _FakeT:
            return self

    def _fail_global_manual_seed(_seed: int) -> None:
        raise AssertionError(
            "generate_m2_synthetic_inputs must NOT call torch.manual_seed"
        )

    def _strict_tensor(
        vals: Any, dtype: Any = "float32", device: str = "cpu"
    ) -> _FakeT:
        if not isinstance(dtype, str):
            raise TypeError(
                f"tensor() received an invalid dtype - got ({type(dtype).__name__})"
            )
        return _FakeT((len(vals),), dtype=dtype)

    fake_torch = SimpleNamespace(
        float32="float32",
        bfloat16="bfloat16",
        float8_e4m3fn="float8_e4m3fn",
        Generator=_FakeGen,
        manual_seed=_fail_global_manual_seed,
        tensor=_strict_tensor,
        empty=lambda shape, dtype="float32", device="cpu": _FakeT(
            shape, dtype=str(dtype)
        ),
        full_like=lambda t, _v: t,
        where=lambda _c, _a, b: b,
        randn=lambda shape, dtype="float32", device="cpu", generator=None: (
            used_generators.append(generator) or _FakeT(shape, dtype=str(dtype))
        ),
    )

    definition = {
        "op_type": OP_FP8_BLOCK_SCALED_GEMM,
        "axes": {
            "num_tokens": {"type": "var"},
            "hidden_size": {"type": "const", "value": 128},
            "out_dim": {"type": "const", "value": 128},
        },
        "inputs": {
            "a": {"shape": ["num_tokens", "hidden_size"], "dtype": "fp8_e4m3fn"},
            "b": {"shape": ["out_dim", "hidden_size"], "dtype": "bfloat16"},
            "w_scale": {"shape": [64, 128], "dtype": "float32"},
        },
    }
    batches = generate_m2_inputs(
        fake_torch,
        definition,
        [{"axes": {"num_tokens": 4}}],
        device="cpu",
        op_family=OP_FP8_BLOCK_SCALED_GEMM,
        arch="sm_90a",
        manufacturer="nvidia",
        seed=7,
    )
    assert len(batches) == 1 and len(batches[0]) == 3
    assert [t.dtype for t in batches[0]] == ["float8_e4m3fn", "bfloat16", "float32"]
    assert len(gen_seeds) == 2
    assert all(isinstance(g, _FakeGen) for g in used_generators)

    # 2. Verify per-token (group_offsets=None) torch oracle batches matmul by unique expert_id.
    matmul_batch_sizes: list[int] = []

    class _MatTensor:
        def __init__(self, rows: list[list[float]], dtype: str = "float32") -> None:
            self.rows = [list(r) for r in rows]
            self.dtype = dtype
            self.device = "cpu"
            self.shape = (len(rows), len(rows[0]) if rows else 0)

        def float(self) -> _MatTensor:
            return self

        def to(self, dt: Any) -> _MatTensor:
            if not isinstance(dt, str):
                raise TypeError(
                    f"to() received an invalid combination of arguments - got ({type(dt).__name__})"
                )
            return _MatTensor(self.rows, dtype=dt)

        def contiguous(self) -> _MatTensor:
            return self

        def __getitem__(self, idx: Any) -> _MatTensor:
            if isinstance(idx, list):
                return _MatTensor([self.rows[i] for i in idx], dtype=self.dtype)
            return _MatTensor(self.rows[idx], dtype=self.dtype)

        def __setitem__(self, idx: Any, val: _MatTensor) -> None:
            assert isinstance(idx, list)
            for dst_i, row in zip(idx, val.rows, strict=True):
                self.rows[dst_i] = list(row)

    class _W3D:
        def __init__(self, mats: list[list[list[float]]]) -> None:
            self.mats = mats
            self.dtype = "float32"
            self.device = "cpu"
            self.shape = (len(mats), len(mats[0]), len(mats[0][0]))

        def __getitem__(self, eid: int) -> Any:
            mat = self.mats[eid]

            class _W2D:
                def float(self) -> _W2D:
                    return self

                def transpose(self, _a: int, _b: int) -> Any:
                    n_out = len(mat)
                    k_dim = len(mat[0])
                    return [[mat[j][i] for j in range(n_out)] for i in range(k_dim)]

            return _W2D()

    class _IntVec:
        def __init__(self, vals: list[int]) -> None:
            self._vals = vals
            self.dtype = "int64"
            self.shape = (len(vals),)

        def detach(self) -> _IntVec:
            return self

        def cpu(self) -> _IntVec:
            return self

        def reshape(self, _n: int) -> _IntVec:
            return self

        def tolist(self) -> list[int]:
            return list(self._vals)

    def _fake_matmul(a: _MatTensor, w_t: list[list[float]]) -> _MatTensor:
        matmul_batch_sizes.append(len(a.rows))
        n_out = len(w_t[0])
        res: list[list[float]] = []
        for row in a.rows:
            res.append(
                [sum(row[k] * w_t[k][j] for k in range(len(row))) for j in range(n_out)]
            )
        return _MatTensor(res)

    oracle_torch = SimpleNamespace(
        float32="float32",
        int64="int64",
        zeros=lambda shape, dtype="float32", device="cpu": _MatTensor(
            [[0.0] * shape[1] for _ in range(shape[0])], dtype=str(dtype)
        ),
        tensor=lambda vals, dtype="int64", device="cpu": list(vals),
        matmul=_fake_matmul,
    )
    x_t = _MatTensor([[1.0, 2.0], [3.0, 4.0], [5.0, 6.0], [7.0, 8.0]])
    w_t = _W3D(
        [
            [[1.0, 0.0], [0.0, 1.0]],  # expert 0: identity
            [[2.0, 0.0], [0.0, 2.0]],  # expert 1: 2x
        ]
    )
    eids_t = _IntVec(
        [0, 1, 0, 1]
    )  # 4 tokens across 2 experts -> only 2 batched matmuls!
    out = _moe_grouped_gemm_oracle_torch(
        x_t,
        w_t,
        group_offsets=None,
        expert_ids=eids_t,
        routing_weights=None,
        bias=None,
        m_total=4,
        n_out=2,
        num_experts=2,
        transpose_w=True,
        eff_out_dt="float32",
        torch_mod=oracle_torch,
    )
    assert sorted(matmul_batch_sizes) == [2, 2]
    assert out.rows == [[1.0, 2.0], [6.0, 8.0], [5.0, 6.0], [14.0, 16.0]]
