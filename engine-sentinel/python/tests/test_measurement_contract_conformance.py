"""Cross-repo conformance tests for gpustack-measurement-contract/v1 (SHA-256 + V1..V12)."""

from __future__ import annotations

import hashlib
import json

import pytest

from gpustack_engine_sentinel.protocol import (
    MEASUREMENT_CONTRACT_V1_MANIFEST,
    MEASUREMENT_CONTRACT_V1_SHA256,
    MEASUREMENT_CONTRACT_VERSION,
    compute_conservative_anchor_adjustment,
    compute_contract_aggregate_speedup,
    compute_contract_l2_flush_bytes,
    is_hot_l2_eligible,
    normalize_arch_prefix,
    resolve_contract_bucket_weights,
    resolve_llc_capacity_bytes,
)

EXPECTED_CONTRACT_V1_SHA256 = (
    "b5b1758169fec88829d4a1b232dbb2dd114a8b19459ba8165a7db7e9b5b3a55a"
)


def test_measurement_contract_v1_manifest_sha256_lock() -> None:
    assert MEASUREMENT_CONTRACT_VERSION == "gpustack-measurement-contract/v1"
    canonical_json = json.dumps(
        MEASUREMENT_CONTRACT_V1_MANIFEST,
        sort_keys=True,
        separators=(",", ":"),
    )
    computed = hashlib.sha256(canonical_json.encode("utf-8")).hexdigest()
    assert computed == MEASUREMENT_CONTRACT_V1_SHA256
    assert MEASUREMENT_CONTRACT_V1_SHA256 == EXPECTED_CONTRACT_V1_SHA256


@pytest.mark.parametrize(
    ("vector_id", "arch", "reported_l2", "expected_llc", "expected_flush"),
    [
        (
            "V1_sm90a_h200",
            "sm_90a",
            96 * 1024 * 1024,
            96 * 1024 * 1024,
            256 * 1024 * 1024,
        ),
        (
            "V2_sm100a_b200",
            "sm_100a",
            128 * 1024 * 1024,
            128 * 1024 * 1024,
            256 * 1024 * 1024,
        ),
        (
            "V3_gfx942_mi300x",
            "gfx942:sramecc+:xnack-",
            4 * 1024 * 1024,
            256 * 1024 * 1024,
            512 * 1024 * 1024,
        ),
        (
            "V4_gfx950_mi350x",
            "gfx950",
            4 * 1024 * 1024,
            256 * 1024 * 1024,
            512 * 1024 * 1024,
        ),
    ],
)
def test_vectors_v1_to_v4_llc_capacity_and_flush_bytes(
    vector_id: str,
    arch: str,
    reported_l2: int,
    expected_llc: int,
    expected_flush: int,
) -> None:
    del vector_id
    assert resolve_llc_capacity_bytes(arch, reported_l2) == expected_llc
    assert compute_contract_l2_flush_bytes(arch, reported_l2) == expected_flush


def test_normalize_arch_prefix_handles_rocm_target_features() -> None:
    assert normalize_arch_prefix("gfx942:sramecc+:xnack-") == "gfx942"
    assert normalize_arch_prefix("GFX950") == "gfx950"
    assert normalize_arch_prefix("sm_90a") == "sm_90a"
    assert normalize_arch_prefix("") == ""


@pytest.mark.parametrize(
    (
        "vector_id",
        "working_set_bytes",
        "static_weight_bytes",
        "llc_capacity_bytes",
        "has_mutable_inputs",
        "expected",
    ),
    [
        ("V5_rmsnorm_decode", 36 * 1024, 4 * 1024, 256 * 1024 * 1024, False, True),
        (
            "V6a_moe_grouped_gemm",
            384 * 1024 * 1024,
            384 * 1024 * 1024,
            256 * 1024 * 1024,
            False,
            False,
        ),
        (
            "V6b_fused_add_rmsnorm_mutable",
            52 * 1024,
            4 * 1024,
            256 * 1024 * 1024,
            True,
            False,
        ),
    ],
)
def test_vectors_v5_v6_hot_l2_eligibility(
    vector_id: str,
    working_set_bytes: int,
    static_weight_bytes: int,
    llc_capacity_bytes: int,
    has_mutable_inputs: bool,
    expected: bool,
) -> None:
    del vector_id
    assert (
        is_hot_l2_eligible(
            working_set_bytes=working_set_bytes,
            static_weight_bytes=static_weight_bytes,
            llc_capacity_bytes=llc_capacity_bytes,
            has_mutable_inputs=has_mutable_inputs,
        )
        is expected
    )


def test_vector_v7_mi300x_gen1_rmsnorm_anchor_compensation_rejects_phantom_speedup() -> (
    None
):
    adj = compute_conservative_anchor_adjustment(
        base_launch_cold_us=21.50,
        eval_launch_cold_us=12.60,
    )
    assert adj["rho_bw"] == pytest.approx(1.0, abs=1e-12)
    assert adj["delta_tau_cold_us"] == pytest.approx(8.65, abs=1e-12)

    cand_adj = adj["rho_bw"] * 13.050 + adj["delta_tau_cold_us"]
    assert cand_adj == pytest.approx(21.70, abs=1e-12)
    agg = compute_contract_aggregate_speedup([21.926], [cand_adj])
    assert agg["speedup_factor"] == pytest.approx(21.926 / 21.70, rel=1e-9)
    assert agg["speedup_factor"] < 1.05
    assert agg["passed"] is False


def test_vector_v8_mi300x_gen2_moe_grouped_gemm_anchor_compensation_rejects() -> None:
    adj = compute_conservative_anchor_adjustment(
        base_launch_cold_us=21.50,
        eval_launch_cold_us=12.60,
    )
    assert adj["delta_tau_cold_us"] == pytest.approx(8.65, abs=1e-12)

    ref_us = [28.645, 50.808]
    cand_raw_us = [25.177, 45.503]
    cand_adj_us = [adj["rho_bw"] * c + adj["delta_tau_cold_us"] for c in cand_raw_us]
    agg = compute_contract_aggregate_speedup(ref_us, cand_adj_us)
    assert agg["speedup_factor"] == pytest.approx(
        sum(ref_us) / sum(cand_adj_us), rel=1e-9
    )
    assert agg["speedup_factor"] < 1.05
    assert agg["per_bucket_ok"] is False
    assert agg["passed"] is False


def test_vector_v9_mi300x_gen3_moe_sparse_weights_uniform_fallback_accepts() -> None:
    ref_us = [100.929, 184.855, 311.314]
    cand_us = [99.205, 137.410, 253.052]
    weights, policy = resolve_contract_bucket_weights([384, None, None])
    assert weights == [1.0, 1.0, 1.0]
    assert policy == "uniform_fallback"

    agg = compute_contract_aggregate_speedup(
        ref_us,
        cand_us,
        raw_weights=[384, None, None],
    )
    expected = sum(ref_us) / sum(cand_us)
    assert agg["weight_policy"] == "uniform_fallback"
    assert agg["speedup_factor"] == pytest.approx(expected, rel=1e-9)
    assert agg["step_time_speedup"] == pytest.approx(expected, rel=1e-9)
    assert agg["unweighted_grid_speedup"] == pytest.approx(expected, rel=1e-9)
    assert agg["speedup_factor"] == pytest.approx(1.2193960385323087, rel=1e-9)
    assert agg["per_bucket_ok"] is True
    assert agg["passed"] is True


def test_vector_v10_complete_multi_bucket_weights_min_of_step_and_grid() -> None:
    ref_us = [40.0, 100.0, 300.0]
    cand_us = [32.0, 80.0, 270.0]
    raw_weights = [300, 100, 20]

    weights, policy = resolve_contract_bucket_weights(raw_weights)
    assert weights == [300.0, 100.0, 20.0]
    assert policy == "all_buckets_weighted"

    expected_step = (300 * 40.0 + 100 * 100.0 + 20 * 300.0) / (
        300 * 32.0 + 100 * 80.0 + 20 * 270.0
    )
    expected_grid = (40.0 + 100.0 + 300.0) / (32.0 + 80.0 + 270.0)
    expected_primary = min(expected_step, expected_grid)

    agg = compute_contract_aggregate_speedup(ref_us, cand_us, raw_weights=raw_weights)
    assert agg["weight_policy"] == "all_buckets_weighted"
    assert agg["step_time_speedup"] == pytest.approx(expected_step, abs=1e-9)
    assert agg["unweighted_grid_speedup"] == pytest.approx(expected_grid, abs=1e-9)
    assert agg["speedup_factor"] == pytest.approx(expected_primary, abs=1e-9)
    assert agg["per_bucket_ok"] is True
    assert agg["passed"] is True


def test_vector_v11_one_sided_negative_drift_noop_and_deadband_clamps() -> None:
    # Negative drift (sandbox slower than baseline) MUST remain a strict no-op.
    neg = compute_conservative_anchor_adjustment(
        base_launch_cold_us=10.0,
        eval_launch_cold_us=15.0,
        base_bw_us=40.0,
        eval_bw_us=50.0,
        base_launch_hot_us=2.0,
        eval_launch_hot_us=3.5,
    )
    assert neg == {
        "rho_bw": 1.0,
        "delta_tau_cold_us": 0.0,
        "delta_tau_hot_us": 0.0,
    }

    # Within 1.5% bandwidth deadband -> rho_bw remains 1.0.
    deadband = compute_conservative_anchor_adjustment(
        base_launch_cold_us=3.0,
        eval_launch_cold_us=2.9,
        base_bw_us=50.5,
        eval_bw_us=50.0,  # 1.0% <= 1.5%
    )
    assert deadband["rho_bw"] == 1.0
    assert deadband["delta_tau_cold_us"] == 0.0

    # Bandwidth ratio capped at 1.25.
    clamped = compute_conservative_anchor_adjustment(
        base_launch_cold_us=3.0,
        eval_launch_cold_us=2.0,
        base_bw_us=80.0,
        eval_bw_us=40.0,  # raw 2.0 -> clamped 1.25
    )
    assert clamped["rho_bw"] == pytest.approx(1.25, abs=1e-12)
    assert clamped["delta_tau_cold_us"] == pytest.approx(0.25, abs=1e-12)


def test_vector_v12_per_bucket_non_regression_boundary() -> None:
    # Bucket speedups: 1.30x, 1.25x, 0.975x -> aggregate >= 1.05x, but bucket 2 < 0.98.
    ref_us = [130.0, 125.0, 97.5]
    cand_us = [100.0, 100.0, 100.0]
    agg = compute_contract_aggregate_speedup(ref_us, cand_us)
    assert agg["speedup_factor"] >= 1.05
    assert agg["bucket_speedups"][2] == pytest.approx(0.975, rel=1e-9)
    assert agg["per_bucket_ok"] is False
    assert agg["passed"] is False
