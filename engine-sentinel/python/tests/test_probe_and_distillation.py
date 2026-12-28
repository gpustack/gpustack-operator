"""Op-agnostic unit tests for /gpustack/v1/probe, security fence, /dev/shm guardrails, and plugin delegation."""

from __future__ import annotations

import gzip
import json
import os
import types
from pathlib import Path
from typing import Any

import pytest
from asgi_harness import run_sync

import gpustack_engine_sentinel.probe as probe_mod
from gpustack_engine_sentinel.latch import BootLatch
from gpustack_engine_sentinel.probe import (
    ProbeManager,
    _enforce_payload_budget,
    collect_raw_model_metadata,
    collect_runtime_environment,
    compute_shm_budget_bytes,
    compute_signature_hash16,
    directory_size_bytes,
    format_local_kernel_key,
    is_excluded_capture_target,
    is_excluded_operator,
    load_chrome_trace_events,
    normalize_arch,
    normalize_engine_version,
    parse_local_kernel_key,
    purge_probe_dir,
    reset_runtime_environment_cache,
    sanitize_runtime_environment,
    select_rank0_trace_file,
    summarize_raw_probe_directory,
    summarize_raw_trace_events,
    sweep_stale_probe_dirs,
    validate_capture_unit,
    validate_probe_auth,
)
from gpustack_engine_sentinel.protocol import (
    CAPTURE_UNIT_SCHEMA_VERSION,
    PROBE_MAX_PAYLOAD_BYTES,
    ProbeCooldownError,
    RolePausedError,
    SentinelError,
    UnauthorizedError,
)


def test_probe_module_contains_zero_hardcoded_op_family_lists() -> None:
    """Architectural guardrail: gpustack-operator probe.py carries zero op-family allowlists."""
    for removed in (
        "ALLOWED_OP_FAMILIES",
        "M2_OP_FAMILIES",
        "GROUPED_GEMM_OP_FAMILIES",
        "OP_MOE_GROUPED_GEMM",
        "OP_FP8_BLOCK_SCALED_GEMM",
        "_MOE_GROUPED_GEMM_PATTERNS",
        "_OP_FAMILY_PATTERNS",
        "classify_op_family",
        "distill_trace_events",
        "distill_probe_directory",
    ):
        assert not hasattr(probe_mod, removed), f"Unexpected legacy symbol: {removed}"


def test_security_exclusion_fence_and_open_safe_slug_kernel_keys() -> None:
    """Hard security exclusions block collectives, host-sync, and dense BLAS while allowing any safe op slug."""
    for excluded in (
        "nccl_all_reduce",
        "alltoall_moe_grouped_gemm",
        "fused_all_reduce_rmsnorm",
        "rccl_broadcast",
        "c10d::allreduce_",
        "cublas_gemm",
        "cublas_moe_gemm",
        "hipblas_sgemm",
        "cutlass_gemm",
        "aten::mm",
        "torch.ops.aten.mm.default",
        "aten::matmul",
        "aten::_scaled_mm",
        "nn.linear",
        "gemm",
        "fused_gemm_tile",
        "my_matmul_v2",
        "custom_bmm",
        "fast_mm",
        "nccl_cutlass_fp4_moe_mm",
        "alltoall_moe_grouped_gemm",
        "cuda.synchronize",
        "aten::item",
        "torch.ops.aten.item.default",
        "torch.ops.aten.nonzero.default",
        "torch.ops.aten.tolist.default",
        "torch.ops.aten.cpu.default",
        "memcpy_d2h",
        "",
    ):
        assert is_excluded_operator(excluded) is True, excluded
        assert is_excluded_capture_target(excluded) is True, excluded

    # Precision-agnostic grouped MoE and block-scaled GEMM targets admit in plugin mode
    for target_op in (
        "vllm::cutlass_fp4_moe_mm",
        "sgl_kernel::fp8_blockwise_scaled_grouped_mm",
        "mxfp4_grouped_gemm",
        "nvfp4_grouped_gemm",
        "vllm::deep_gemm_fp8_nt",
        "int4_grouped_mm",
    ):
        assert is_excluded_operator(target_op) is False, target_op
        assert is_excluded_capture_target(target_op) is False, target_op

    # Any future single-GPU op slug is accepted without operator allowlist churn
    for slug in (
        "rmsnorm",
        "moe_grouped_gemm",
        "fp8_block_scaled_gemm",
        "mxfp8_grouped_gemm",
        "nvfp4_moe_experts",
        "situ_and_mul",
        "mla_absorb_decode",
        "custom_op",
        "fx_subgraph",
    ):
        assert is_excluded_operator(slug) is False, slug
        key = format_local_kernel_key(
            engine="vLLM",
            engine_version="0.34.0+cu129",
            manufacturer="NVIDIA",
            arch="8.9",
            op_family=slug,
            const_axes={"hidden_size": 4096},
            input_dtypes=["torch.bfloat16"],
            output_dtypes=["bfloat16"],
        )
        parsed = parse_local_kernel_key(key)
        assert parsed["op_family"] == slug
        assert parsed["architecture"] == "sm_89"
        assert parsed["engine_version"] == "0.34"

    # Malformed slugs and excluded op families still fail closed
    for bad_op in (
        "BadCaps",
        "has-dash",
        "nccl_custom",
        "cublas_op",
        "fused_gemm_tile",
        "my_matmul_v2",
        "a_",
        "custom__op",
        "a",
        "123op",
    ):
        with pytest.raises(ValueError):
            format_local_kernel_key(
                engine="vllm",
                engine_version="0.34.0",
                manufacturer="nvidia",
                arch="sm_89",
                op_family=bad_op,
                const_axes={"hidden_size": 64},
                input_dtypes=["bfloat16"],
                output_dtypes=["bfloat16"],
            )


def test_version_arch_and_signature_normalization_parity() -> None:
    assert normalize_engine_version("v0.8.6.post1+cu124") == "0.8"
    assert normalize_engine_version("0.9.0rc1-g1234abcd.dirty") == "0.9rc1"
    assert normalize_arch("nvidia", "compute_90a") == "sm_90a"
    assert normalize_arch("amd", "gfx1101:sramecc-:xnack-") == "gfx1101"
    h1 = compute_signature_hash16(
        {"hidden_size": 2048, "num_tokens": 16},
        ["torch.bfloat16"],
        ["c10::bfloat16"],
        {"eps": 1e-6},
    )
    h2 = compute_signature_hash16(
        {"hidden_size": 2048, "num_tokens": 999},
        ["bfloat16"],
        ["bfloat16"],
        {"eps": 1e-6},
    )
    assert h1 == h2 and len(h1) == 16


def test_validate_capture_unit_accepts_single_op_and_fx_and_blocks_excluded() -> None:
    key_single = format_local_kernel_key(
        engine="vllm",
        engine_version="0.34.0",
        manufacturer="nvidia",
        arch="sm_89",
        op_family="moe_grouped_gemm",
        const_axes={"hidden_size": 2048},
        input_dtypes=["bfloat16"],
        output_dtypes=["bfloat16"],
    )
    cu_single = validate_capture_unit(
        {
            "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
            "captureId": "op_moe_001",
            "kind": "custom_op",
            "localKernelKey": key_single,
            "targetOp": "torch.ops.vllm.fused_experts",
        }
    )
    assert cu_single["captureId"] == "op_moe_001"

    key_fx = format_local_kernel_key(
        engine="vllm",
        engine_version="0.34.0",
        manufacturer="nvidia",
        arch="sm_89",
        op_family="fx_subgraph",
        const_axes={"hidden_size": 2048},
        input_dtypes=["bfloat16"],
        output_dtypes=["float8_e4m3fn"],
    )
    cu_fx = validate_capture_unit(
        {
            "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
            "captureId": "fx_001",
            "kind": "fx_subgraph",
            "localKernelKey": key_fx,
            "irHash16": "0123456789abcdef",
            "eliminatedIntermediateBytes": 65536,
            "nodes": [
                {"target": "torch.ops._C.rms_norm"},
                {"target": "torch.ops._C.static_scaled_fp8_quant"},
            ],
        }
    )
    assert cu_fx["kind"] == "fx_subgraph"
    assert probe_mod.MAX_FX_SUBGRAPH_NODES == 12

    # Boundary: 12 nodes accepted, 13 nodes rejected.
    cu_fx_12 = validate_capture_unit(
        {
            "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
            "captureId": "fx_012",
            "kind": "fx_subgraph",
            "localKernelKey": key_fx,
            "nodes": [{"target": f"aten.op_{i}"} for i in range(12)],
        }
    )
    assert len(cu_fx_12["nodes"]) == 12
    with pytest.raises(ValueError, match=r"\[2, 12\]"):
        validate_capture_unit(
            {
                "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
                "captureId": "fx_013",
                "kind": "fx_subgraph",
                "localKernelKey": key_fx,
                "nodes": [{"target": f"aten.op_{i}"} for i in range(13)],
            }
        )

    # Excluded targetOp or FX node fails closed
    with pytest.raises(ValueError):
        validate_capture_unit(
            {
                "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
                "captureId": "bad_nccl",
                "kind": "custom_op",
                "localKernelKey": key_single,
                "targetOp": "nccl_all_reduce",
            }
        )
    with pytest.raises(ValueError):
        validate_capture_unit(
            {
                "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
                "captureId": "bad_fx_blas",
                "kind": "fx_subgraph",
                "localKernelKey": key_fx,
                "nodes": [
                    {"target": "torch.ops._C.rms_norm"},
                    {"target": "aten::mm"},
                ],
            }
        )


def test_raw_trace_summarization_and_model_metadata_collection(tmp_path: Path) -> None:
    trace_dir = tmp_path / "trace"
    trace_dir.mkdir()
    tp0 = trace_dir / "worker-TP-0.trace.json.gz"
    tp1 = trace_dir / "worker-TP-1.trace.json.gz"
    tp1.write_bytes(gzip.compress(b'{"traceEvents": []}'))
    tp0.write_bytes(
        gzip.compress(
            json.dumps(
                {
                    "traceEvents": [
                        {
                            "ph": "X",
                            "cat": "kernel",
                            "name": "fused_moe_kernel",
                            "ts": 100.0,
                            "dur": 250.0,
                            "args": {
                                "Input Dims": [[8, 2048]],
                                "Input type": ["bfloat16"],
                            },
                        },
                        {
                            "ph": "X",
                            "cat": "kernel",
                            "name": "fused_moe_kernel",
                            "ts": 400.0,
                            "dur": 150.0,
                            "args": {
                                "Input Dims": [[8, 2048]],
                                "Input type": ["bfloat16"],
                            },
                        },
                        {
                            "ph": "X",
                            "cat": "cpu_op",
                            "name": "python_host_overhead",
                            "ts": 50.0,
                            "dur": 999.0,
                        },
                    ]
                }
            ).encode("utf-8")
        )
    )
    assert select_rank0_trace_file(trace_dir) == tp0
    assert len(load_chrome_trace_events(tp0)) == 3
    summary = summarize_raw_probe_directory(trace_dir)
    assert summary["raw_bytes_staged"] > 0
    assert summary["window_elapsed_us"] == 450.0
    assert len(summary["raw_events"]) == 1
    assert summary["raw_events"][0]["count"] == 2
    assert summary["raw_events"][0]["total_us"] == 400.0
    assert summary["raw_events"][0]["input_dims"] == [[8, 2048]]

    # Op-agnostic raw model metadata passes nested text_config + live module weight shapes verbatim
    class _Param:
        def __init__(self, shape: tuple[int, ...]) -> None:
            self.shape = shape

    class _AnyLayer:
        def __init__(self) -> None:
            self.w13_weight = _Param((256, 4096, 7168))
            self.top_k = 8

    class _Model:
        def named_modules(self) -> list[tuple[str, Any]]:
            return [("m0", _AnyLayer())]

    hf_cfg = types.SimpleNamespace(
        text_config=types.SimpleNamespace(
            n_routed_experts=256,
            num_experts_per_token=8,
            kv_lora_rank=512,
        )
    )
    meta = collect_raw_model_metadata(
        model_config=types.SimpleNamespace(
            hidden_size=7168, dtype="bfloat16", hf_config=hf_cfg
        ),
        parallel_config=types.SimpleNamespace(tensor_parallel_size=2),
        model=_Model(),
        observed_tokens=16,
    )
    assert meta["tp_size"] == 2
    assert meta["observed_tokens"] == 16
    assert meta["hf_config"]["text_config"]["n_routed_experts"] == 256
    assert meta["hf_config"]["text_config"]["num_experts_per_token"] == 8
    assert meta["live_modules"][0]["weight_shapes"]["w13_weight"] == [256, 4096, 7168]


def test_shm_budget_stale_sweep_auth_and_payload_budget(tmp_path: Path) -> None:
    assert compute_shm_budget_bytes(tmp_path, shm_size_override=100 * 1024 * 1024) == (
        5 * 1024 * 1024
    )
    stale = tmp_path / "old-probe"
    stale.mkdir()
    f = stale / "trace.json"
    f.write_text("{}")
    assert directory_size_bytes(stale) == 2
    os.utime(stale, (1000.0, 1000.0))
    removed = sweep_stale_probe_dirs(tmp_path, max_age_seconds=60.0, now=5000.0)
    assert removed == ["old-probe"]
    assert purge_probe_dir(stale) == 0

    validate_probe_auth({"Authorization": "Bearer secret"}, expected_token="secret")
    with pytest.raises(UnauthorizedError):
        validate_probe_auth({"Authorization": "Bearer wrong"}, expected_token="secret")

    # Payload budget caps oversized plugin responses <= max_bytes cleanly
    huge_payload: dict[str, Any] = {
        "definitions": [
            {"name": f"op_{i}", "local_kernel_key": f"k_{i}"} for i in range(25)
        ],
        "workloads": [
            {
                "uuid": f"wl_{i}_{j}",
                "definition": f"op_{i}",
                "local_kernel_key": f"k_{i}",
                "observed_duration_us": float(100 - j),
                "pad": "x" * 200,
            }
            for i in range(25)
            for j in range(5)
        ],
        "bottlenecks": [
            {"local_kernel_key": f"k_{i}", "gpu_time_us": 100.0} for i in range(25)
        ],
        "diagnostics": {
            "cuda_graph_hotspots": [
                {"kernel_name": "k" * 300, "gpu_time_us": 50.0} for _ in range(10)
            ]
        },
    }
    trimmed = _enforce_payload_budget(huge_payload, max_bytes=4096)
    assert trimmed["diagnostics"]["truncated"] is True
    assert len(json.dumps(trimmed, separators=(",", ":")).encode("utf-8")) <= 4096


def test_probe_manager_delegates_to_plugin_and_enforces_guardrails(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    class _Backend:
        engine_name = "vLLM"

        async def check_live(self) -> tuple[bool, bool, str]:
            return True, False, ""

        async def is_paused(self) -> bool:
            return False

    key = format_local_kernel_key(
        engine="vllm",
        engine_version="0.34.0",
        manufacturer="nvidia",
        arch="sm_89",
        op_family="situ_and_mul",
        const_axes={"hidden_size": 2048},
        input_dtypes=["bfloat16"],
        output_dtypes=["bfloat16"],
    )
    plugin_payload = {
        "schema_version": "flashinfer-trace/v1",
        "engine": "vllm",
        "engine_version": "0.34.0",
        "manufacturer": "nvidia",
        "architecture": "sm_89",
        "definitions": [{"name": "situ_0", "local_kernel_key": key}],
        "workloads": [{"uuid": "w0", "definition": "situ_0", "local_kernel_key": key}],
        "bottlenecks": [
            {
                "local_kernel_key": key,
                "op_family": "situ_and_mul",
                "gpu_time_us": 120.0,
                "gpu_time_share_percent": 15.0,
                "call_count": 4,
            },
            {
                "local_kernel_key": "vllm/0.34/nvidia/sm_89/nccl_all_reduce/0123456789abcdef",
                "op_family": "nccl_all_reduce",
                "gpu_time_us": 999.0,
            },
        ],
        "capture_units": [
            {
                "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
                "captureId": "op_situ_01",
                "kind": "custom_op",
                "localKernelKey": key,
                "targetOp": "torch.ops._C.situ_and_mul",
            }
        ],
    }

    latch = BootLatch(require_ack=False)
    mgr = ProbeManager(
        backend=_Backend(),
        latch=latch,
        staging_root=tmp_path / "pm",
        cooldown_seconds=60.0,
        sweep_on_init=False,
    )

    # Missing plugin fails closed with 503 engine_plugin_required
    monkeypatch.setattr(probe_mod, "load_engine_plugin", lambda: None)
    with pytest.raises(SentinelError) as missing_exc:
        run_sync(mgr.start_probe({"expected_boot_id": latch.boot_id, "steps": 4}))
    assert missing_exc.value.status_code == 503
    assert missing_exc.value.error_code == "engine_plugin_required"

    # Active plugin succeeds, allows custom slug situ_and_mul, and strips nccl_all_reduce
    monkeypatch.setattr(
        probe_mod,
        "load_engine_plugin",
        lambda: types.SimpleNamespace(
            protocol_version="gpustack-forge-engine-plugin/v1",
            discover_and_probe=lambda _ctx, _budget: dict(plugin_payload),
        ),
    )
    status, env = run_sync(
        mgr.start_probe({"expected_boot_id": latch.boot_id, "steps": 4})
    )
    assert status == 200
    assert env["state"] == "completed"
    assert len(env["payload"]["bottlenecks"]) == 1
    assert env["payload"]["bottlenecks"][0]["op_family"] == "situ_and_mul"
    assert env["payload"]["diagnostics"]["filtered_excluded_count"] == 1
    assert (
        len(json.dumps(env, separators=(",", ":")).encode("utf-8"))
        <= PROBE_MAX_PAYLOAD_BYTES
    )

    # Immediate retry hits cooldown
    with pytest.raises(ProbeCooldownError):
        run_sync(mgr.start_probe({"expected_boot_id": latch.boot_id, "steps": 4}))

    # Paused engine rejects probe
    class _PausedBackend:
        engine_name = "vLLM"

        async def check_live(self) -> tuple[bool, bool, str]:
            return True, True, ""

        async def is_paused(self) -> bool:
            return True

    paused_mgr = ProbeManager(
        backend=_PausedBackend(),
        latch=latch,
        staging_root=tmp_path / "pm_paused",
        cooldown_seconds=0.0,
        sweep_on_init=False,
    )
    with pytest.raises(RolePausedError):
        run_sync(
            paused_mgr.start_probe({"expected_boot_id": latch.boot_id, "steps": 4})
        )


def test_runtime_environment_sanitization_and_collection() -> None:
    reset_runtime_environment_cache()
    san = sanitize_runtime_environment(
        {"cudaRuntimeVersion": "12.9", "ptxasMaxIsa": "sm_100a", "ignored": "bad"}
    )
    assert san == {"cuda_runtime_version": "12.9", "ptxas_max_isa": "sm_100a"}
    env = collect_runtime_environment()
    assert isinstance(env, dict)
    assert summarize_raw_trace_events([])["raw_events"] == []


def test_async_plugin_probe_returns_202_immediately_and_completes_via_get(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Async live plugin probes must return 202 Accepted immediately so 5s HTTP clients never time out."""
    import asyncio

    class _Backend:
        engine = "vLLM"

        async def check_live(self) -> tuple[bool, bool, str]:
            return True, False, ""

    key = format_local_kernel_key(
        engine="vllm",
        engine_version="0.34.0",
        manufacturer="nvidia",
        arch="sm_89",
        op_family="moe_grouped_gemm",
        const_axes={"hidden_size": 2048},
        input_dtypes=["bfloat16"],
        output_dtypes=["bfloat16"],
    )

    async def _async_discover(_ctx: Any, _budget: Any) -> dict[str, Any]:
        await asyncio.sleep(0.05)
        return {
            "schema_version": "flashinfer-trace/v1",
            "engine": "vllm",
            "engine_version": "0.34.0",
            "manufacturer": "nvidia",
            "architecture": "sm_89",
            "definitions": [{"name": "moe_0", "local_kernel_key": key}],
            "workloads": [
                {"uuid": "w0", "definition": "moe_0", "local_kernel_key": key}
            ],
            "bottlenecks": [
                {
                    "local_kernel_key": key,
                    "op_family": "moe_grouped_gemm",
                    "gpu_time_us": 400.0,
                    "gpu_time_share_percent": 33.5,
                    "call_count": 4,
                }
            ],
            "capture_units": [
                {
                    "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
                    "captureId": "op_moe_async",
                    "kind": "custom_op",
                    "localKernelKey": key,
                    "targetOp": "torch.ops.vllm.fused_experts",
                }
            ],
        }

    latch = BootLatch(require_ack=False)
    mgr = ProbeManager(
        backend=_Backend(),
        latch=latch,
        staging_root=tmp_path / "pm_async",
        cooldown_seconds=0.0,
        sweep_on_init=False,
    )
    monkeypatch.setattr(
        probe_mod,
        "load_engine_plugin",
        lambda: types.SimpleNamespace(
            protocol_version="gpustack-forge-engine-plugin/v1",
            discover_and_probe=_async_discover,
        ),
    )

    async def _run() -> None:
        st, body = await mgr.start_probe(
            {"expected_boot_id": latch.boot_id, "steps": 4}
        )
        assert st == 202
        assert body["state"] == "running"
        for _ in range(40):
            _, polled = await mgr.get_probe()
            if polled["state"] == "completed":
                assert polled["payload"]["capture_units"][0]["captureId"] == (
                    "op_moe_async"
                )
                return
            await asyncio.sleep(0.02)
        raise AssertionError("Async plugin probe did not complete")

    run_sync(_run())


def test_collect_raw_model_metadata_dtypes_buffers_nested_quant_and_pp_layers() -> None:
    class _FakeTensor:
        def __init__(self, shape: tuple[int, ...], dtype: str) -> None:
            self.shape = shape
            self.dtype = dtype

    class _RMSNorm:
        def __init__(self, dtype: str) -> None:
            self._parameters = {"weight": _FakeTensor((2048,), dtype)}
            self._buffers = {}

    class _QuantMoE:
        def __init__(self) -> None:
            self.num_experts = 128
            self.top_k = 8
            self._parameters = {
                "w13_weight": _FakeTensor((128, 1536, 2048), "torch.float8_e4m3fn"),
            }
            self._buffers = {
                "w13_weight_scale_inv": _FakeTensor((128, 12, 16), "torch.float32"),
            }

    class Qwen3MoeForCausalLM:
        def __init__(self) -> None:
            self._mods = [
                ("norm_bf16", _RMSNorm("torch.bfloat16")),
                ("norm_fp16", _RMSNorm("torch.float16")),
                ("moe", _QuantMoE()),
            ]

        def named_modules(self) -> list[tuple[str, Any]]:
            return list(self._mods)

    class _HFConfig:
        def to_dict(self) -> dict[str, Any]:
            return {
                "model_type": "qwen3_moe",
                "architectures": ["Qwen3MoeForCausalLM"],
                "num_experts": 128,
                "num_experts_per_tok": 8,
                "quantization_config": {
                    "quant_method": "fp8",
                    "activation_scheme": "dynamic",
                    "fmt": "e4m3",
                    "weight_block_size": [128, 128],
                    "modules_to_not_convert": ["lm_head", "mlp.gate"],
                    "deep_ignored": {"level3": {"level4": 1}},
                },
                "text_config": {
                    "hidden_size": 2048,
                    "quantization_config": {"group_size": 16, "fmt": "nvfp4"},
                },
            }

    class _ModelConfig:
        dtype = "torch.bfloat16"
        hf_config = _HFConfig()

        def get_hidden_size(self) -> int:
            return 2048

        def get_num_layers(self, _parallel_cfg: Any) -> int:
            return 24

    class _ParallelConfig:
        tensor_parallel_size = 4
        pipeline_parallel_size = 2

    meta = probe_mod.collect_raw_model_metadata(
        model_config=_ModelConfig(),
        parallel_config=_ParallelConfig(),
        model=Qwen3MoeForCausalLM(),
        observed_tokens=32,
    )
    assert meta["model_class"] == "Qwen3MoeForCausalLM"
    assert meta["tp_size"] == 4
    assert meta["pp_size"] == 2
    # PP-scaled (24 * 2 = 48), never TP-scaled (24 * 4 = 96)
    assert meta["model_config"]["num_hidden_layers"] == 48
    qcfg = meta["hf_config"]["quantization_config"]
    assert qcfg["quant_method"] == "fp8"
    assert qcfg["weight_block_size"] == [128, 128]
    assert qcfg["modules_to_not_convert"] == ["lm_head", "mlp.gate"]
    assert meta["hf_config"]["architectures"] == ["Qwen3MoeForCausalLM"]
    assert meta["hf_config"]["text_config"]["quantization_config"]["fmt"] == "nvfp4"

    live = meta["live_modules"]
    rms_entries = [m for m in live if m["cls"] == "_RMSNorm"]
    assert len(rms_entries) == 2
    assert {m["weight_dtypes"]["weight"] for m in rms_entries} == {
        "bfloat16",
        "float16",
    }
    moe_entry = next(m for m in live if m["cls"] == "_QuantMoE")
    assert moe_entry["weight_shapes"]["w13_weight"] == [128, 1536, 2048]
    assert moe_entry["weight_dtypes"]["w13_weight"] == "float8_e4m3fn"
    assert moe_entry["weight_shapes"]["w13_weight_scale_inv"] == [128, 12, 16]
    assert moe_entry["weight_dtypes"]["w13_weight_scale_inv"] == "float32"


def test_sanitize_model_profile_normalizes_camel_and_enforces_bounds() -> None:
    prof = probe_mod.sanitize_model_profile(
        {
            "modelClass": "Qwen3MoeForCausalLM",
            "isMoE": True,
            "activationDtype": "bfloat16",
            "numLayers": 48,
            "hiddenSize": 2048,
            "numExperts": 128,
            "topK": 8,
            "tpSize": 1,
            "quantization": {
                "method": "fp8",
                "weightDtype": "float8_e4m3fn",
                "activationScheme": "dynamic",
                "weightBlockSize": [128, 128],
            },
            "stepBreakdown": {
                "denseGemmUs": 310.5,
                "attentionUs": 220.0,
                "moeUs": 950.25,
                "elementwiseUs": 180.0,
                "otherUs": 40.0,
                "totalGpuTimeUs": 1700.75,
                "badNeg": -5.0,
            },
        }
    )
    assert prof is not None
    assert prof["model_class"] == "Qwen3MoeForCausalLM"
    assert prof["is_moe"] is True
    assert prof["num_layers"] == 48
    assert prof["num_experts"] == 128
    assert prof["quantization"]["weight_block_size"] == [128, 128]
    assert prof["step_breakdown"]["moe_us"] == 950.25
    assert "badNeg" not in prof["step_breakdown"]

    # Non-finite / negative / invalid types are stripped; empty profiles return None.
    assert probe_mod.sanitize_model_profile({"numLayers": -1, "isMoE": "yes"}) is None
    assert probe_mod.sanitize_model_profile("not-a-dict") is None

    # Opaque bounded plugin_extensions / pluginExtensions validation.
    ext_payload = {
        "schemaVersion": "gpustack-forge-structural-profile/v1",
        "compilerState": {"maxGraphCaptureTokens": 256, "inductorEnabled": True},
    }
    prof_ext = probe_mod.sanitize_model_profile({"pluginExtensions": ext_payload})
    assert prof_ext == {"plugin_extensions": ext_payload}

    exact_blob = "a" * (
        probe_mod.MAX_MODEL_PROFILE_PLUGIN_EXTENSIONS_BYTES - len('{"p":""}')
    )
    assert probe_mod.sanitize_model_profile(
        {"plugin_extensions": {"p": exact_blob}}
    ) == {"plugin_extensions": {"p": exact_blob}}
    # Over 2048 bytes, non-dict, prototype-pollution keys, and control chars are rejected.
    assert (
        probe_mod.sanitize_model_profile({"plugin_extensions": {"p": exact_blob + "x"}})
        is None
    )
    assert probe_mod.sanitize_model_profile({"plugin_extensions": [1, 2, 3]}) is None
    assert (
        probe_mod.sanitize_model_profile(
            {"plugin_extensions": {"nested": {"__proto__": {"x": 1}}}}
        )
        is None
    )
    assert (
        probe_mod.sanitize_model_profile({"plugin_extensions": {"constructor": "bad"}})
        is None
    )
    assert (
        probe_mod.sanitize_model_profile({"plugin_extensions": {"ok": "has\x00ctrl"}})
        is None
    )
    assert (
        probe_mod.sanitize_model_profile({"plugin_extensions": {"bad\nkey": 1}}) is None
    )


def test_validate_capture_unit_accepts_all_5_family_formats_and_layout_contracts() -> (
    None
):
    from gpustack_engine_sentinel.dtype_quant_registry import (
        resolve_tensor_role_and_quant_spec,
    )

    # All 16 newly added quant formats spanning all 5 quantization families.
    format_cases: list[dict[str, Any]] = [
        # Family 1: W8A8
        {
            "quant_format": "int8_w8a8_block",
            "op_family": "moe_fused_block",
            "manufacturer": "nvidia",
            "arch": "sm_90a",
            "target_op": "vllm::fused_moe",
            "inputs": [
                {"name": "hidden_states", "dtype": "bfloat16", "role": "activation"},
                {"name": "w1", "dtype": "int8", "role": "weight"},
                {"name": "w2", "dtype": "int8", "role": "weight"},
                {"name": "w1_scale", "dtype": "float32", "role": "scale"},
                {"name": "w2_scale", "dtype": "float32", "role": "scale"},
            ],
            "output_dtype": "bfloat16",
            "layout_key": "moeLayoutContract",
            "layout_contract": {
                "quantFormat": "int8_w8a8_block",
                "weightLayout": "packed_k",
                "scaleLayout": "block2d_fp32",
                "auxLayout": "none",
                "actQuantMode": "dynamic_int8_per_token",
                "w13Order": "gate_up",
                "abiVariant": "quant_wa",
            },
        },
        # Family 2: W8A16 (FP8, INT8 per-channel, WNA16 sym/asym, Marlin)
        {
            "quant_format": "w8a16_fp8",
            "op_family": "dense_gemv",
            "manufacturer": "nvidia",
            "arch": "sm_89",
            "target_op": "vllm::dense_gemv",
            "inputs": [
                {"name": "x", "dtype": "bfloat16", "role": "activation"},
                {"name": "weight", "dtype": "float8_e4m3fn", "role": "weight"},
                {"name": "weight_scale", "dtype": "float32", "role": "scale"},
            ],
            "output_dtype": "bfloat16",
            "layout_key": "denseLayoutContract",
            "layout_contract": {
                "quantFormat": "w8a16_fp8",
                "weightLayout": "row_major",
                "scaleLayout": "per_channel_fp32",
                "auxLayout": "none",
                "actQuantMode": "none",
                "abiVariant": "dense_quant_w",
                "packingFactorK": 1,
                "groupSizeK": 0,
            },
        },
        {
            "quant_format": "w8a16_int8_per_channel",
            "op_family": "dense_gemv",
            "manufacturer": "nvidia",
            "arch": "sm_89",
            "target_op": "vllm::dense_gemv",
            "inputs": [
                {"name": "x", "dtype": "bfloat16", "role": "activation"},
                {"name": "weight", "dtype": "int8", "role": "weight"},
                {"name": "weight_scale", "dtype": "float32", "role": "scale"},
            ],
            "output_dtype": "bfloat16",
        },
        {
            "quant_format": "w8a16_uint8_wna16_sym",
            "op_family": "dense_gemv",
            "manufacturer": "nvidia",
            "arch": "sm_80",
            "target_op": "vllm::dense_gemv",
            "inputs": [
                {"name": "x", "dtype": "float16", "role": "activation"},
                {"name": "weight", "dtype": "uint8", "role": "weight"},
                {"name": "weight_scale", "dtype": "float16", "role": "scale"},
            ],
            "output_dtype": "float16",
        },
        {
            "quant_format": "w8a16_uint8_wna16_asym",
            "op_family": "dense_gemv",
            "manufacturer": "nvidia",
            "arch": "sm_80",
            "target_op": "vllm::dense_gemv",
            "inputs": [
                {"name": "x", "dtype": "float16", "role": "activation"},
                {"name": "weight", "dtype": "uint8", "role": "weight"},
                {"name": "weight_scale", "dtype": "float16", "role": "scale"},
                {"name": "qzeros", "dtype": "uint8", "role": "zero_point"},
            ],
            "output_dtype": "float16",
            "expect_zero_point": "qzeros",
        },
        {
            "quant_format": "w8a16_int8_marlin",
            "op_family": "dense_gemv",
            "manufacturer": "nvidia",
            "arch": "sm_80",
            "target_op": "vllm::dense_gemv",
            "inputs": [
                {"name": "x", "dtype": "float16", "role": "activation"},
                {"name": "weight", "dtype": "int32", "role": "weight"},
                {"name": "weight_scale", "dtype": "float16", "role": "scale"},
            ],
            "output_dtype": "float16",
        },
        {
            "quant_format": "w8a16_fp8_marlin",
            "op_family": "dense_gemv",
            "manufacturer": "nvidia",
            "arch": "sm_80",
            "target_op": "vllm::dense_gemv",
            "inputs": [
                {"name": "x", "dtype": "bfloat16", "role": "activation"},
                {"name": "weight", "dtype": "int32", "role": "weight"},
                {"name": "weight_scale", "dtype": "bfloat16", "role": "scale"},
            ],
            "output_dtype": "bfloat16",
        },
        {
            "quant_format": "w8a16_mxfp8_marlin",
            "op_family": "dense_gemv",
            "manufacturer": "nvidia",
            "arch": "sm_89",
            "target_op": "vllm::dense_gemv",
            "inputs": [
                {"name": "x", "dtype": "bfloat16", "role": "activation"},
                {"name": "weight", "dtype": "int32", "role": "weight"},
                {"name": "weight_scale", "dtype": "float8_e8m0fnu", "role": "scale"},
            ],
            "output_dtype": "bfloat16",
        },
        # Family 3: W4A16 (WNA16 sym/asym, Marlin asym int32, FP4 Marlin)
        {
            "quant_format": "w4a16_uint8_wna16_sym",
            "op_family": "dense_gemv",
            "manufacturer": "nvidia",
            "arch": "sm_80",
            "target_op": "vllm::dense_gemv",
            "inputs": [
                {"name": "x", "dtype": "float16", "role": "activation"},
                {"name": "weight", "dtype": "uint8", "role": "weight"},
                {"name": "weight_scale", "dtype": "float16", "role": "scale"},
            ],
            "output_dtype": "float16",
        },
        {
            "quant_format": "w4a16_uint8_wna16_asym",
            "op_family": "moe_fused_block",
            "manufacturer": "nvidia",
            "arch": "sm_80",
            "target_op": "vllm::fused_moe",
            "inputs": [
                {"name": "hidden_states", "dtype": "float16", "role": "activation"},
                {"name": "w1", "dtype": "uint8", "role": "weight"},
                {"name": "w2", "dtype": "uint8", "role": "weight"},
                {"name": "w1_scale", "dtype": "float16", "role": "scale"},
                {"name": "w2_scale", "dtype": "float16", "role": "scale"},
                {"name": "qzeros", "dtype": "uint8", "role": "zero_point"},
            ],
            "output_dtype": "float16",
            "layout_key": "moeLayoutContract",
            "layout_contract": {
                "quantFormat": "w4a16_uint8_wna16_asym",
                "weightLayout": "packed_k",
                "scaleLayout": "group1d_fp16",
                "auxLayout": "zero_point",
                "actQuantMode": "none",
                "w13Order": "gate_up",
                "abiVariant": "quant_wzp",
            },
            "expect_zero_point": "qzeros",
        },
        {
            "quant_format": "w4a16_marlin_asym_int32",
            "op_family": "dense_gemv",
            "manufacturer": "nvidia",
            "arch": "sm_80",
            "target_op": "vllm::dense_gemv",
            "inputs": [
                {"name": "x", "dtype": "float16", "role": "activation"},
                {"name": "weight", "dtype": "int32", "role": "weight"},
                {"name": "weight_scale", "dtype": "float16", "role": "scale"},
                {"name": "qzeros", "dtype": "int32", "role": "zero_point"},
            ],
            "output_dtype": "float16",
            "layout_key": "denseLayoutContract",
            "layout_contract": {
                "quantFormat": "w4a16_marlin_asym_int32",
                "weightLayout": "marlin_repacked",
                "scaleLayout": "group1d_fp16",
                "auxLayout": "zero_point",
                "actQuantMode": "none",
                "abiVariant": "dense_quant_wzp",
                "packingFactorK": 8,
                "groupSizeK": 128,
            },
            "expect_zero_point": "qzeros",
        },
        # Family 5 / FP4 W4A16 Marlin
        {
            "quant_format": "nvfp4_w4a16_marlin",
            "op_family": "dense_gemv",
            "manufacturer": "nvidia",
            "arch": "sm_90a",
            "target_op": "vllm::dense_gemv",
            "inputs": [
                {"name": "x", "dtype": "bfloat16", "role": "activation"},
                {"name": "weight", "dtype": "int32", "role": "weight"},
                {"name": "weight_scale", "dtype": "float8_e4m3fn", "role": "scale"},
                {"name": "global_scale", "dtype": "bfloat16", "role": "global_scale"},
            ],
            "output_dtype": "bfloat16",
        },
        {
            "quant_format": "mxfp4_w4a16_marlin",
            "op_family": "dense_gemv",
            "manufacturer": "nvidia",
            "arch": "sm_90a",
            "target_op": "vllm::dense_gemv",
            "inputs": [
                {"name": "x", "dtype": "bfloat16", "role": "activation"},
                {"name": "weight", "dtype": "int32", "role": "weight"},
                {"name": "weight_scale", "dtype": "float8_e8m0fnu", "role": "scale"},
            ],
            "output_dtype": "bfloat16",
        },
        # Family 4: W4A8
        {
            "quant_format": "w4a8_fp8_sglang_int8",
            "op_family": "dense_gemv",
            "manufacturer": "nvidia",
            "arch": "sm_90a",
            "target_op": "sglang::dense_gemv",
            "inputs": [
                {"name": "x", "dtype": "float8_e4m3fn", "role": "activation"},
                {"name": "weight", "dtype": "int8", "role": "weight"},
                {"name": "weight_scale", "dtype": "bfloat16", "role": "scale"},
            ],
            "output_dtype": "bfloat16",
        },
        {
            "quant_format": "w4a8_mxfp4_fp8",
            "op_family": "moe_fused_block",
            "manufacturer": "amd",
            "arch": "gfx950",
            "target_op": "sglang::fused_moe",
            "inputs": [
                {
                    "name": "hidden_states",
                    "dtype": "float8_e4m3fn",
                    "role": "activation",
                },
                {"name": "w1", "dtype": "uint8", "role": "weight"},
                {"name": "w2", "dtype": "uint8", "role": "weight"},
                {"name": "w1_scale", "dtype": "float8_e8m0fnu", "role": "scale"},
                {"name": "w2_scale", "dtype": "float8_e8m0fnu", "role": "scale"},
            ],
            "output_dtype": "bfloat16",
        },
        {
            "quant_format": "w4a8_int8_rdna3_sym",
            "op_family": "dense_gemv",
            "manufacturer": "amd",
            "arch": "gfx1101",
            "target_op": "vllm::dense_gemv",
            "inputs": [
                {"name": "x", "dtype": "int8", "role": "activation"},
                {"name": "weight", "dtype": "uint8", "role": "weight"},
                {"name": "weight_scale", "dtype": "float16", "role": "scale"},
            ],
            "output_dtype": "bfloat16",
        },
    ]

    for idx, case in enumerate(format_cases):
        qfmt = str(case["quant_format"])
        key = format_local_kernel_key(
            engine="vllm",
            engine_version="0.36.0",
            manufacturer=str(case["manufacturer"]),
            arch=str(case["arch"]),
            op_family=str(case["op_family"]),
            const_axes={"hidden_size": 2048},
            input_dtypes=[str(inp["dtype"]) for inp in case["inputs"]],
            output_dtypes=[str(case["output_dtype"])],
            constants={"quant_format": qfmt},
        )
        cu: dict[str, Any] = {
            "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
            "captureId": f"cap_5family_{idx}_{qfmt}",
            "kind": "custom_op",
            "localKernelKey": key,
            "targetOp": str(case["target_op"]),
            "quantFormat": qfmt,
            "inputs": case["inputs"],
            "outputs": [
                {"name": "out", "dtype": case["output_dtype"], "role": "output"}
            ],
        }
        if "layout_key" in case:
            cu[str(case["layout_key"])] = case["layout_contract"]

        validated = validate_capture_unit(cu)
        assert validated["quantFormat"] == qfmt
        if "layout_key" in case:
            assert validated[str(case["layout_key"])] == case["layout_contract"]

        roles, resolved_qspec = resolve_tensor_role_and_quant_spec(
            capture_unit=validated
        )
        assert resolved_qspec is not None and resolved_qspec.name == qfmt
        if "expect_zero_point" in case:
            assert roles[str(case["expect_zero_point"])] == "zero_point"
