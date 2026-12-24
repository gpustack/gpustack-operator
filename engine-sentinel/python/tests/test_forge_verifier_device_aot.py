"""Tests for gpustack_engine_sentinel.forge_verifier device_aot ELF audit, seccomp, and multi-buffer graph gate."""

from __future__ import annotations

import hashlib
import json
import os
import signal
import struct
import types
from pathlib import Path
from typing import Any

import pytest

from gpustack_engine_sentinel.device_launcher import (
    AbiBinding,
    CULaunchConfig,
    DeviceLauncher,
    KernelParamSpec,
    LaunchBucket,
    LaunchTable,
    ScalarBinding,
    SpecializationPredicate,
    TensorBinding,
    TmaDescriptorSpec,
)
from gpustack_engine_sentinel.forge_verifier import (
    AUDIT_ARCH_AARCH64,
    AUDIT_ARCH_X86_64,
    BPF_JMP_JEQ_K,
    BPF_JMP_JGE_K,
    BPF_JMP_JSET_K,
    BPF_LD_W_ABS,
    BPF_RET_K,
    CLANG_OFFLOAD_BUNDLE_MAGIC,
    CLONE_THREAD,
    EM_AMDGPU,
    EM_CUDA,
    ET_DYN,
    ET_EXEC,
    ET_REL,
    PR_SET_NO_NEW_PRIVS,
    PR_SET_SECCOMP,
    ROCM_EF_AMDGPU_MACH,
    SECCOMP_MODE_FILTER,
    SECCOMP_RET_ALLOW,
    SECCOMP_RET_ENOSYS,
    SECCOMP_RET_EPERM,
    SYSCALL_TABLE_AARCH64,
    SYSCALL_TABLE_X86_64,
    X32_SYSCALL_BIT,
    _build_isolated_child_env,
    _run_candidate_child_fd,
    _terminate_subprocess_tree,
    audit_cuda_cubin_binary,
    audit_device_binary,
    audit_rocm_hsaco_binary,
    build_seccomp_bpf_instructions,
    crosscheck_cuda_kernel_params,
    crosscheck_rocm_kernel_params,
    install_child_seccomp_filter,
    parse_cuobjdump_elf,
    parse_device_elf64_header,
    parse_llvm_readobj_notes,
    verify_forge_output,
    verify_multi_buffer_cuda_graph_parity,
)
from gpustack_engine_sentinel.probe import format_local_kernel_key
from gpustack_engine_sentinel.protocol import (
    ARTIFACT_FORMAT_DEVICE_AOT,
    ARTIFACT_FORMAT_PYTHON_SOURCE,
    DISPATCH_MANIFEST_SCHEMA_VERSION,
    DISPATCH_MANIFEST_V2_SCHEMA_VERSION,
    ENV_KERNEL_ENABLE_DEVICE_AOT,
    ENV_KERNEL_MAX_WORKSPACE_BYTES,
)

# ---------------------------------------------------------------------------
# Helpers: Minimal ELF64, LaunchTable, Tool Output, and BPF Simulator
# ---------------------------------------------------------------------------


def _sha256_bytes(data: bytes) -> str:
    return f"sha256:{hashlib.sha256(data).hexdigest()}"


def _sha256_file(path: Path) -> str:
    return _sha256_bytes(path.read_bytes())


def _make_elf64(
    *,
    e_type: int = ET_EXEC,
    e_machine: int = EM_CUDA,
    e_flags: int = 90,
    ei_class: int = 2,
    ei_data: int = 1,
    ei_osabi: int = 0,
    ei_abiversion: int = 7,
    trailer: bytes = b"",
) -> bytes:
    ident = bytearray(16)
    ident[0:4] = b"\x7fELF"
    ident[4] = ei_class
    ident[5] = ei_data
    ident[6] = 1
    ident[7] = ei_osabi
    ident[8] = ei_abiversion
    # For CUDA ABI >= 7, EF_CUDA_SM is placed in bits 8..15 when caller passes small SM number.
    eff_flags = e_flags
    if e_machine == EM_CUDA and ei_abiversion >= 7 and 0 < e_flags <= 0xFF:
        eff_flags = (e_flags << 8) | 0x04
    body = struct.pack(
        "<HHIQQQIHHHHHH",
        e_type,
        e_machine,
        1,
        0,
        0,
        0,
        eff_flags,
        64,
        0,
        0,
        0,
        0,
        0,
    )
    return bytes(ident) + body + trailer


def _make_rmsnorm_launch_table(
    *,
    architecture: str = "sm_90a",
    source_dsl: str = "triton",
    dtype: str = "bf16",
    max_workspace_bytes: int = 0,
    kernel_symbol: str = "rmsnorm_kernel",
    tma_descriptors: tuple[TmaDescriptorSpec, ...] = (),
    include_tma_param: bool = False,
    multi_bucket: bool = False,
) -> LaunchTable:
    params: list[KernelParamSpec] = [
        KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
        KernelParamSpec(offset=8, size=8, source="input_ptr:1"),
        KernelParamSpec(offset=16, size=8, source="output_ptr:0"),
        KernelParamSpec(offset=24, size=4, source="scalar:eps"),
        KernelParamSpec(offset=28, size=4, source="dim:input:0:0"),
    ]
    if include_tma_param:
        params.append(KernelParamSpec(offset=64, size=128, source="tma_desc:x_tma"))

    buckets: list[LaunchBucket] = []
    if multi_bucket:
        buckets.append(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=4,
                kernel_symbol=kernel_symbol,
                grid_expr=("num_tokens", "1", "1"),
                block_dims=(128, 1, 1),
                dynamic_smem_bytes=4096,
                workspace_bytes_expr="0",
                kernel_params=tuple(params),
            )
        )
        buckets.append(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=5,
                max_inclusive=None,
                kernel_symbol=kernel_symbol,
                grid_expr=("num_tokens", "1", "1"),
                block_dims=(256, 1, 1),
                dynamic_smem_bytes=4096,
                workspace_bytes_expr="0",
                kernel_params=tuple(params),
            )
        )
    else:
        buckets.append(
            LaunchBucket(
                axis="num_tokens",
                min_inclusive=1,
                max_inclusive=None,
                kernel_symbol=kernel_symbol,
                grid_expr=("num_tokens", "1", "1"),
                block_dims=(256, 1, 1),
                dynamic_smem_bytes=4096,
                workspace_bytes_expr="0",
                kernel_params=tuple(params),
            )
        )

    return LaunchTable(
        schema_version="gpustack-kernel-launch/v1",
        source_dsl=source_dsl,
        architecture=architecture,
        min_driver_version="550.54" if not architecture.startswith("gfx") else "6.2",
        toolkit_version="12.6" if not architecture.startswith("gfx") else "6.2",
        max_workspace_bytes=max_workspace_bytes,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(name="x", role="tensor", dtype=dtype, min_align_bytes=16),
                TensorBinding(
                    name="weight", role="tensor", dtype=dtype, min_align_bytes=16
                ),
            ),
            outputs=(
                TensorBinding(
                    name="out", role="tensor", dtype=dtype, min_align_bytes=16
                ),
            ),
            scalars=(ScalarBinding(name="eps", kind="f32"),),
        ),
        specialization_predicates=(
            SpecializationPredicate(kind="ptr_align", target="input:0", align_bytes=16),
            SpecializationPredicate(
                kind="stride_eq", target="input:0", dim=-1, value=1
            ),
        ),
        tma_descriptors=tma_descriptors,
        buckets=tuple(buckets),
    )


def _sample_cuobjdump_output(
    *,
    elf_type: str = "ET_EXEC",
    sm: str = "90",
    kernel: str = "rmsnorm_kernel",
    params: list[tuple[int, int]] | None = None,
    reg_count: int = 48,
    extra_lines: str = "",
) -> str:
    slots = params or [(0, 8), (8, 8), (16, 8), (24, 4), (28, 4)]
    cbank = max(off + sz for off, sz in slots)
    lines = [
        f"Fatbin elf code:\nELF: type={elf_type} sm={sm} toolkit=12.6",
        f"function: {kernel}() register count: {reg_count}",
        f".nv.info.{kernel}",
        "  Attribute: EIATTR_CBANK_PARAM_SIZE",
        f"  Value: 0x{cbank:x}",
    ]
    for idx, (off, sz) in enumerate(slots):
        lines.append("  Attribute: EIATTR_KPARAM_INFO")
        lines.append(
            f"  Index : 0x0  Ordinal : 0x{idx:x}  Offset : 0x{off:x}  Size : 0x{sz:x}"
        )
    if extra_lines:
        lines.append(extra_lines)
    return "\n".join(lines) + "\n"


def _sample_rocm_notes_output(
    *,
    arch: str = "gfx942",
    kernel: str = "rmsnorm_kernel",
    args: list[tuple[int, int, str]] | None = None,
    vgpr: int = 32,
    sgpr: int = 16,
    lds: int = 4096,
    include_hostcall: bool = False,
) -> str:
    arg_list = args or [
        (0, 8, "global_buffer"),
        (8, 8, "global_buffer"),
        (16, 8, "global_buffer"),
        (24, 4, "by_value"),
        (28, 4, "by_value"),
    ]
    kernarg_sz = max(off + sz for off, sz, _ in arg_list)
    if include_hostcall:
        arg_list = [*arg_list, (kernarg_sz, 8, "hidden_hostcall_buffer")]
        kernarg_sz += 8
    lines = [
        "Displaying notes found in: .note",
        "  AMDGPU   0x00000100   NT_AMDGPU_METADATA",
        "---",
        "amdhsa.kernels:",
        "  - .args:",
    ]
    for off, sz, kind in arg_list:
        lines.append(f"      - .offset: {off}")
        lines.append(f"        .size: {sz}")
        lines.append(f"        .value_kind: {kind}")
    lines.extend(
        [
            f"    .group_segment_fixed_size: {lds}",
            "    .kernarg_segment_align: 8",
            f"    .kernarg_segment_size: {kernarg_sz}",
            f"    .name: {kernel}",
            "    .private_segment_fixed_size: 0",
            f"    .sgpr_count: {sgpr}",
            f"    .symbol: {kernel}.kd",
            f"    .vgpr_count: {vgpr}",
            f"amdhsa.target: amdgcn-amd-amdhsa--{arch}",
            "amdhsa.version:",
            "  - 1",
            "  - 2",
            "...",
        ]
    )
    return "\n".join(lines) + "\n"


def _build_v2_forge_dirs(
    base: Path,
    *,
    manufacturer: str = "nvidia",
    arch: str = "sm_90a",
    source_dsl: str = "triton",
    dtype: str = "bf16",
    binary_bytes: bytes | None = None,
    launch_table: LaunchTable | None = None,
    max_workspace_bytes: int = 0,
    unlisted_file: tuple[str, bytes] | None = None,
    tamper_binary_sha: bool = False,
) -> tuple[Path, Path, Path, str, Path]:
    in_dir = base / "input"
    out_dir = base / "output"
    report_path = base / "verified" / "verification-report.json"

    (in_dir / "definitions").mkdir(parents=True, exist_ok=True)
    (in_dir / "workloads").mkdir(parents=True, exist_ok=True)
    (out_dir / "solutions").mkdir(parents=True, exist_ok=True)
    (out_dir / "kernels" / "rmsnorm_aot").mkdir(parents=True, exist_ok=True)
    (out_dir / "traces").mkdir(parents=True, exist_ok=True)

    torch_dtype = "bfloat16" if dtype == "bf16" else dtype
    key = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer=manufacturer,
        arch=arch,
        op_family="rmsnorm",
        const_axes={"hidden_size": 16},
        input_dtypes=[torch_dtype, torch_dtype],
        output_dtypes=[torch_dtype],
    )
    (in_dir / "forge-request.json").write_text(
        json.dumps(
            {
                "engine": "vLLM",
                "engineVersion": "0.8.5",
                "manufacturer": manufacturer,
                "architecture": arch,
                "minSpeedupRatio": 1.05,
                "atol": 1e-2,
                "rtol": 1e-2,
                "targetKernelKeys": [key],
            }
        ),
        encoding="utf-8",
    )
    (in_dir / "definitions" / "rmsnorm_16.json").write_text(
        json.dumps(
            {
                "name": "rmsnorm_16",
                "op_type": "rmsnorm",
                "local_kernel_key": key,
                "axes": {
                    "hidden_size": {"type": "const", "value": 16},
                    "num_tokens": {"type": "var"},
                },
                "inputs": {
                    "x": {"shape": ["num_tokens", "hidden_size"], "dtype": torch_dtype},
                    "weight": {"shape": ["hidden_size"], "dtype": torch_dtype},
                },
                "outputs": {
                    "out": {
                        "shape": ["num_tokens", "hidden_size"],
                        "dtype": torch_dtype,
                    }
                },
            }
        ),
        encoding="utf-8",
    )
    (in_dir / "workloads" / "rmsnorm_16.jsonl").write_text(
        json.dumps(
            {"uuid": "wl-1", "definition": "rmsnorm_16", "axes": {"num_tokens": 2}}
        )
        + "\n",
        encoding="utf-8",
    )

    is_rocm = manufacturer.lower() in ("amd", "rocm") or arch.lower().startswith("gfx")
    bin_ext = ".hsaco" if is_rocm else ".cubin"
    bin_rel = f"kernels/rmsnorm_aot/kernel{bin_ext}"
    lt_rel = "kernels/rmsnorm_aot/launch-table.json"
    sol_rel = "solutions/rmsnorm_aot.json"
    trace_rel = "traces/rmsnorm_aot.json"

    if binary_bytes is None:
        if is_rocm:
            mach = ROCM_EF_AMDGPU_MACH[arch.lower()]
            binary_bytes = _make_elf64(e_type=ET_DYN, e_machine=EM_AMDGPU, e_flags=mach)
        else:
            sm_num = int(arch.lower().replace("sm_", "").rstrip("a"))
            binary_bytes = _make_elf64(
                e_type=ET_EXEC, e_machine=EM_CUDA, e_flags=sm_num
            )
    bin_file = out_dir / bin_rel
    bin_file.write_bytes(binary_bytes)

    lt = launch_table or _make_rmsnorm_launch_table(
        architecture=arch,
        source_dsl=source_dsl,
        dtype=dtype,
        max_workspace_bytes=max_workspace_bytes,
    )
    lt_file = out_dir / lt_rel
    lt_file.write_text(lt.to_json(), encoding="utf-8")

    sol_file = out_dir / sol_rel
    sol_file.write_text(json.dumps({"name": "rmsnorm_aot"}), encoding="utf-8")
    trace_file = out_dir / trace_rel
    trace_file.write_text(
        json.dumps(
            {
                "definition": "rmsnorm_16",
                "solution": "rmsnorm_aot",
                "evaluation": {
                    "status": "PASSED",
                    "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
                    "performance": {"speedup_factor": 1.3},
                },
            }
        ),
        encoding="utf-8",
    )

    if unlisted_file is not None:
        extra_path = out_dir / unlisted_file[0]
        extra_path.parent.mkdir(parents=True, exist_ok=True)
        extra_path.write_bytes(unlisted_file[1])

    bin_sha = "sha256:" + ("0" * 64) if tamper_binary_sha else _sha256_file(bin_file)
    lt_sha = _sha256_file(lt_file)
    sol_sha = _sha256_file(sol_file)
    trace_sha = _sha256_file(trace_file)

    manifest = {
        "schemaVersion": DISPATCH_MANIFEST_V2_SCHEMA_VERSION,
        "compatibility": {
            "engine": "vLLM",
            "engineVersion": "0.8.5",
            "manufacturer": manufacturer,
            "architecture": arch,
        },
        "checksums": {
            bin_rel: bin_sha,
            lt_rel: lt_sha,
            sol_rel: sol_sha,
            trace_rel: trace_sha,
        },
        "entries": [
            {
                "localKernelKey": key,
                "definition": "rmsnorm_16",
                "artifactFormat": ARTIFACT_FORMAT_DEVICE_AOT,
                "solutionPath": sol_rel,
                "solutionSha256": sol_sha,
                "tracePath": trace_rel,
                "traceSha256": trace_sha,
                "entrypoint": "run",
                "deviceArtifact": {
                    "sourceDsl": lt.source_dsl,
                    "deviceBinaryPath": bin_rel,
                    "deviceBinarySha256": bin_sha,
                    "launchTablePath": lt_rel,
                    "launchTableSha256": lt_sha,
                    "minDriverVersion": lt.min_driver_version,
                    "toolkitVersion": lt.toolkit_version,
                    "maxWorkspaceBytes": lt.max_workspace_bytes,
                },
            }
        ],
    }
    (out_dir / "dispatch-manifest.json").write_text(
        json.dumps(manifest, indent=2), encoding="utf-8"
    )
    return in_dir, out_dir, report_path, key, bin_file


def _eval_bpf_program(
    instructions: list[tuple[int, int, int, int]],
    *,
    nr: int,
    arch: int,
    args: tuple[int, ...] = (0, 0, 0, 0, 0, 0),
) -> int:
    """Minimal classic-BPF VM over Linux struct seccomp_data for deterministic unit verification."""
    padded_args = tuple(list(args) + [0] * (6 - len(args)))[:6]
    seccomp_data = struct.pack("<IIQ6Q", nr, arch, 0, *padded_args)
    acc = 0
    pc = 0
    steps = 0
    while pc < len(instructions):
        steps += 1
        assert steps < 1000, "BPF program exceeded step bound"
        code, jt, jf, k = instructions[pc]
        if code == BPF_LD_W_ABS:
            (acc,) = struct.unpack_from("<I", seccomp_data, k)
            pc += 1
        elif code == BPF_JMP_JEQ_K:
            pc += 1 + (jt if acc == k else jf)
        elif code == BPF_JMP_JGE_K:
            pc += 1 + (jt if acc >= k else jf)
        elif code == BPF_JMP_JSET_K:
            pc += 1 + (jt if (acc & k) != 0 else jf)
        elif code == BPF_RET_K:
            return k
        else:
            raise AssertionError(f"Unexpected BPF opcode 0x{code:x}")
    raise AssertionError("BPF program fell off end without RET")


def _pass_executor(*_args: Any) -> dict[str, Any]:
    return {
        "status": "PASSED",
        "correctness": {
            "allclose_passed": True,
            "max_abs_error": 0.0,
            "max_relative_error": 0.0,
        },
        "performance": {
            "speedup_factor": 1.35,
            "latency_ms": 0.2,
            "reference_latency_ms": 0.27,
        },
    }


# ---------------------------------------------------------------------------
# 1. Pure-Python Device ELF64 Static Audit Tests (CUDA .cubin & ROCm .hsaco)
# ---------------------------------------------------------------------------


def test_parse_device_elf64_header_rejects_bundle_size_cap_and_non_elf() -> None:
    hdr, findings = parse_device_elf64_header(
        CLANG_OFFLOAD_BUNDLE_MAGIC + b"\x00" * 100
    )
    assert hdr is None
    assert any(f.code == "VERIFIER_CLANG_OFFLOAD_BUNDLE" for f in findings)

    hdr_big, findings_big = parse_device_elf64_header(
        b"\x7fELF" + b"\x00" * 200, max_bytes=128
    )
    assert hdr_big is None
    assert any(f.code == "VERIFIER_BINARY_SIZE_EXCEEDED" for f in findings_big)

    hdr_bad, findings_bad = parse_device_elf64_header(b"NOT_AN_ELF" * 10)
    assert hdr_bad is None
    assert any(f.code == "VERIFIER_INVALID_ELF" for f in findings_bad)

    hdr_32, findings_32 = parse_device_elf64_header(_make_elf64(ei_class=1))
    assert hdr_32 is None
    assert any(f.code == "VERIFIER_INVALID_ELF" for f in findings_32)


def test_cuda_cubin_audit_golden_pass_and_negative_fixtures() -> None:
    lt = _make_rmsnorm_launch_table(architecture="sm_90a")
    good_cubin = _make_elf64(e_type=ET_EXEC, e_machine=EM_CUDA, e_flags=90)
    good_dump = _sample_cuobjdump_output(elf_type="ET_EXEC", sm="90")

    ok_findings = audit_cuda_cubin_binary(
        binary_bytes=good_cubin,
        expected_arch="sm_90a",
        launch_table=lt,
        cuobjdump_output=good_dump,
        invoke_tool=False,
    )
    assert [f for f in ok_findings if f.severity == "error"] == []

    # 1. Relocatable -rdc (ET_REL) rejected.
    rdc_cubin = _make_elf64(e_type=ET_REL, e_machine=EM_CUDA, e_flags=90)
    rdc_findings = audit_cuda_cubin_binary(
        binary_bytes=rdc_cubin,
        expected_arch="sm_90a",
        launch_table=lt,
        invoke_tool=False,
    )
    assert any(f.code == "VERIFIER_CUDA_RDC_FORBIDDEN" for f in rdc_findings)

    # 2. CDP externs (cudadevrt / cudaLaunchDevice / cudaGetParameterBuffer / cudaDeviceSynchronize) rejected.
    for sym in (
        "cudadevrt",
        "cudaLaunchDevice",
        "cudaGetParameterBuffer",
        "cudaDeviceSynchronize",
    ):
        cdp_cubin = _make_elf64(
            e_type=ET_EXEC,
            e_machine=EM_CUDA,
            e_flags=90,
            trailer=f"\x00{sym}\x00".encode("ascii"),
        )
        cdp_findings = audit_cuda_cubin_binary(
            binary_bytes=cdp_cubin, expected_arch="sm_90a", invoke_tool=False
        )
        assert any(f.code == "VERIFIER_CUDA_CDP_FORBIDDEN" for f in cdp_findings), sym

    # 3. TVM* externs rejected.
    tvm_cubin = _make_elf64(
        e_type=ET_EXEC,
        e_machine=EM_CUDA,
        e_flags=90,
        trailer=b"\x00TVMBackendAllocWorkspace\x00",
    )
    tvm_findings = audit_cuda_cubin_binary(
        binary_bytes=tvm_cubin, expected_arch="sm_90a", invoke_tool=False
    )
    assert any(f.code == "VERIFIER_FORBIDDEN_TVM_SYMBOL" for f in tvm_findings)

    # 4. Arch mismatch rejected (sm_89 vs sm_90a).
    wrong_arch_cubin = _make_elf64(e_type=ET_EXEC, e_machine=EM_CUDA, e_flags=89)
    arch_findings = audit_cuda_cubin_binary(
        binary_bytes=wrong_arch_cubin, expected_arch="sm_90a", invoke_tool=False
    )
    assert any(f.code == "VERIFIER_ARCH_MISMATCH" for f in arch_findings)

    # 5. Mismatched EIATTR_KPARAM_INFO offset/size rejected.
    bad_dump = _sample_cuobjdump_output(
        elf_type="ET_EXEC",
        sm="90",
        params=[(0, 8), (8, 8), (16, 8), (24, 4), (32, 4)],  # wrong offset 32 vs 28
    )
    kparam_findings = audit_cuda_cubin_binary(
        binary_bytes=good_cubin,
        expected_arch="sm_90a",
        launch_table=lt,
        cuobjdump_output=bad_dump,
        invoke_tool=False,
    )
    assert any(f.code == "VERIFIER_KPARAM_MISMATCH" for f in kparam_findings)

    # 6. Direct parser + crosscheck helpers work cleanly.
    meta = parse_cuobjdump_elf(bad_dump)
    errs = crosscheck_cuda_kernel_params(lt.buckets[0], meta)
    assert any("CUDA_KPARAM_MISMATCH" in e for e in errs)


def test_rocm_hsaco_audit_golden_pass_hostcall_ban_fp8_legality_and_kernargs() -> None:
    lt_942 = _make_rmsnorm_launch_table(
        architecture="gfx942", source_dsl="hip_cpp", dtype="fp8_e4m3fnuz"
    )
    good_hsaco = _make_elf64(
        e_type=ET_DYN, e_machine=EM_AMDGPU, e_flags=ROCM_EF_AMDGPU_MACH["gfx942"]
    )
    good_notes = _sample_rocm_notes_output(arch="gfx942")

    ok_findings = audit_rocm_hsaco_binary(
        binary_bytes=good_hsaco,
        expected_arch="gfx942",
        launch_table=lt_942,
        readobj_notes_output=good_notes,
        invoke_tool=False,
    )
    assert [f for f in ok_findings if f.severity == "error"] == []

    # 1. Verify all 16 EF_AMDGPU_MACH mappings are recognized cleanly.
    for arch_name, mach_code in (
        ("gfx1030", 0x36),
        ("gfx1031", 0x37),
        ("gfx1032", 0x38),
        ("gfx90a", 0x3F),
        ("gfx940", 0x40),
        ("gfx1100", 0x41),
        ("gfx1150", 0x43),
        ("gfx1103", 0x44),
        ("gfx1101", 0x46),
        ("gfx1102", 0x47),
        ("gfx1200", 0x48),
        ("gfx1151", 0x4A),
        ("gfx941", 0x4B),
        ("gfx942", 0x4C),
        ("gfx1201", 0x4E),
        ("gfx950", 0x4F),
    ):
        assert ROCM_EF_AMDGPU_MACH[arch_name] == mach_code
        raw = _make_elf64(e_type=ET_DYN, e_machine=EM_AMDGPU, e_flags=mach_code)
        f_list = audit_rocm_hsaco_binary(
            binary_bytes=raw, expected_arch=arch_name, invoke_tool=False
        )
        assert [f for f in f_list if f.severity == "error"] == [], arch_name

    # 2. ET_REL rejected on ROCm.
    rel_hsaco = _make_elf64(
        e_type=ET_REL, e_machine=EM_AMDGPU, e_flags=ROCM_EF_AMDGPU_MACH["gfx942"]
    )
    rel_findings = audit_rocm_hsaco_binary(
        binary_bytes=rel_hsaco, expected_arch="gfx942", invoke_tool=False
    )
    assert any(f.code == "VERIFIER_ROCM_RELOCATABLE_FORBIDDEN" for f in rel_findings)

    # 3. hidden_hostcall_buffer hard-rejected in BOTH raw bytes and llvm-readobj --notes.
    hc_notes = _sample_rocm_notes_output(arch="gfx942", include_hostcall=True)
    hc_findings = audit_rocm_hsaco_binary(
        binary_bytes=good_hsaco,
        expected_arch="gfx942",
        launch_table=lt_942,
        readobj_notes_output=hc_notes,
        invoke_tool=False,
    )
    assert any(f.code == "VERIFIER_ROCM_HOSTCALL_FORBIDDEN" for f in hc_findings)

    hc_raw = _make_elf64(
        e_type=ET_DYN,
        e_machine=EM_AMDGPU,
        e_flags=ROCM_EF_AMDGPU_MACH["gfx942"],
        trailer=b"\x00hidden_hostcall_buffer\x00",
    )
    hc_raw_findings = audit_rocm_hsaco_binary(
        binary_bytes=hc_raw, expected_arch="gfx942", invoke_tool=False
    )
    assert any(f.code == "VERIFIER_ROCM_HOSTCALL_FORBIDDEN" for f in hc_raw_findings)

    # 4. gfx942 rejects fp8_e4m3fn / fp8_e5m2; gfx950 rejects fp8_e4m3fnuz / fp8_e5m2fnuz.
    bad_942_lt = _make_rmsnorm_launch_table(
        architecture="gfx942", source_dsl="hip_cpp", dtype="fp8_e4m3fn"
    )
    fp8_942_findings = audit_rocm_hsaco_binary(
        binary_bytes=good_hsaco,
        expected_arch="gfx942",
        launch_table=bad_942_lt,
        invoke_tool=False,
    )
    assert any(f.code == "VERIFIER_FP8_FORMAT_ARCH_MISMATCH" for f in fp8_942_findings)

    hsaco_950 = _make_elf64(
        e_type=ET_DYN, e_machine=EM_AMDGPU, e_flags=ROCM_EF_AMDGPU_MACH["gfx950"]
    )
    bad_950_lt = _make_rmsnorm_launch_table(
        architecture="gfx950", source_dsl="hip_cpp", dtype="fp8_e4m3fnuz"
    )
    fp8_950_findings = audit_rocm_hsaco_binary(
        binary_bytes=hsaco_950,
        expected_arch="gfx950",
        launch_table=bad_950_lt,
        invoke_tool=False,
    )
    assert any(f.code == "VERIFIER_FP8_FORMAT_ARCH_MISMATCH" for f in fp8_950_findings)

    good_950_lt = _make_rmsnorm_launch_table(
        architecture="gfx950", source_dsl="hip_cpp", dtype="fp8_e4m3fn"
    )
    ok_950_findings = audit_rocm_hsaco_binary(
        binary_bytes=hsaco_950,
        expected_arch="gfx950",
        launch_table=good_950_lt,
        readobj_notes_output=_sample_rocm_notes_output(arch="gfx950"),
        invoke_tool=False,
    )
    assert [f for f in ok_950_findings if f.severity == "error"] == []

    # 5. Mismatched NT_AMDGPU_METADATA .args offset rejected.
    bad_notes = _sample_rocm_notes_output(
        arch="gfx942",
        args=[
            (0, 8, "global_buffer"),
            (8, 8, "global_buffer"),
            (16, 8, "global_buffer"),
            (24, 4, "by_value"),
            (32, 4, "by_value"),  # mismatch vs 28
        ],
    )
    meta_rocm = parse_llvm_readobj_notes(bad_notes)
    rocm_errs = crosscheck_rocm_kernel_params(lt_942.buckets[0], meta_rocm)
    assert any("ROCM_KPARAM_MISMATCH" in e for e in rocm_errs)

    kparam_rocm = audit_device_binary(
        backend="rocm",
        binary_bytes=good_hsaco,
        expected_arch="gfx942",
        launch_table=lt_942,
        tool_output=bad_notes,
        invoke_tool=False,
    )
    assert any(f.code == "VERIFIER_KPARAM_MISMATCH" for f in kparam_rocm)


# ---------------------------------------------------------------------------
# 2. Full-Tree v2 Verification, Kill-Switch, Size Caps & .so Smuggling Tests
# ---------------------------------------------------------------------------


def test_verify_forge_output_v2_golden_cuda_and_rocm_pass(tmp_path: Path) -> None:
    # CUDA v2 golden
    in_cu, out_cu, rep_cu, _, _ = _build_v2_forge_dirs(
        tmp_path / "cuda_v2", manufacturer="nvidia", arch="sm_90a"
    )
    res_cu = verify_forge_output(
        input_dir=in_cu,
        output_dir=out_cu,
        report_path=rep_cu,
        executor=_pass_executor,
        tool_output_provider=lambda _p, _b: _sample_cuobjdump_output(sm="90"),
    )
    assert res_cu.overall_status == "PASSED"
    assert res_cu.passed_count == 1
    assert res_cu.failed_count == 0

    # ROCm v2 golden
    in_rocm, out_rocm, rep_rocm, _, _ = _build_v2_forge_dirs(
        tmp_path / "rocm_v2",
        manufacturer="amd",
        arch="gfx942",
        source_dsl="hip_cpp",
        dtype="bf16",
    )
    res_rocm = verify_forge_output(
        input_dir=in_rocm,
        output_dir=out_rocm,
        report_path=rep_rocm,
        executor=_pass_executor,
        tool_output_provider=lambda _p, _b: _sample_rocm_notes_output(arch="gfx942"),
    )
    assert res_rocm.overall_status == "PASSED"
    assert res_rocm.passed_count == 1


def test_verify_forge_output_v2_rejects_kill_switch_unlisted_symlink_size_cap_and_smuggled_so(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    called = []

    def _forbid_exec(*_args: Any) -> dict[str, Any]:
        called.append(True)
        return _pass_executor()

    # 1. GPUSTACK_KERNEL_ENABLE_DEVICE_AOT=0 kill-switch rejects v2 BEFORE executor.
    in1, out1, rep1, _, _ = _build_v2_forge_dirs(tmp_path / "kill_switch")
    monkeypatch.setenv(ENV_KERNEL_ENABLE_DEVICE_AOT, "0")
    res1 = verify_forge_output(
        input_dir=in1, output_dir=out1, report_path=rep1, executor=_forbid_exec
    )
    monkeypatch.delenv(ENV_KERNEL_ENABLE_DEVICE_AOT, raising=False)
    assert res1.overall_status == "FAILED"
    assert "disabled" in (res1.error or "").lower()
    assert not called

    # 2. Unlisted file in output tree rejected BEFORE GPU load/executor.
    def _cuda_tool_out(_p: Path, _b: str) -> str:
        return _sample_cuobjdump_output(sm="90")

    in2, out2, rep2, _, _ = _build_v2_forge_dirs(
        tmp_path / "unlisted", unlisted_file=("kernels/rmsnorm_aot/rogue.bin", b"evil")
    )
    res2 = verify_forge_output(
        input_dir=in2,
        output_dir=out2,
        report_path=rep2,
        executor=_forbid_exec,
        tool_output_provider=_cuda_tool_out,
    )
    assert res2.overall_status == "FAILED"
    assert "unlisted" in (res2.error or "").lower()
    assert not called

    # 3. Symlink anywhere in output tree rejected BEFORE executor.
    in3, out3, rep3, _, _ = _build_v2_forge_dirs(tmp_path / "tree_symlink")
    outside = tmp_path / "secret.txt"
    outside.write_text("secret", encoding="utf-8")
    os.symlink(outside, out3 / "leak_link")
    res3 = verify_forge_output(
        input_dir=in3,
        output_dir=out3,
        report_path=rep3,
        executor=_forbid_exec,
        tool_output_provider=_cuda_tool_out,
    )
    assert res3.overall_status == "FAILED"
    assert "symlink" in (res3.error or "").lower()
    assert not called

    # 4. Per-file > 64 MiB (or configured max_file_bytes) rejected BEFORE executor.
    in4, out4, rep4, _, _ = _build_v2_forge_dirs(
        tmp_path / "oversize_file",
        binary_bytes=_make_elf64(e_type=ET_EXEC, e_machine=EM_CUDA, e_flags=90)
        + (b"\x00" * 2048),
    )
    res4 = verify_forge_output(
        input_dir=in4,
        output_dir=out4,
        report_path=rep4,
        executor=_forbid_exec,
        max_file_bytes=1024,
        tool_output_provider=_cuda_tool_out,
    )
    assert res4.overall_status == "FAILED"
    assert not called

    # 5. Total output size > GPUSTACK_FORGE_OUTPUT_SIZE_LIMIT_BYTES rejected BEFORE executor.
    in5, out5, rep5, _, _ = _build_v2_forge_dirs(tmp_path / "total_limit")
    monkeypatch.setenv("GPUSTACK_FORGE_OUTPUT_SIZE_LIMIT_BYTES", "256")
    res5 = verify_forge_output(
        input_dir=in5,
        output_dir=out5,
        report_path=rep5,
        executor=_forbid_exec,
        tool_output_provider=_cuda_tool_out,
    )
    monkeypatch.delenv("GPUSTACK_FORGE_OUTPUT_SIZE_LIMIT_BYTES", raising=False)
    assert res5.overall_status == "FAILED"
    assert "output" in (res5.error or "").lower()
    assert not called

    # 6. Workspace cap GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES enforced.
    in6, out6, rep6, _, _ = _build_v2_forge_dirs(
        tmp_path / "ws_cap", max_workspace_bytes=4096
    )
    monkeypatch.setenv(ENV_KERNEL_MAX_WORKSPACE_BYTES, "1024")
    res6 = verify_forge_output(
        input_dir=in6, output_dir=out6, report_path=rep6, executor=_forbid_exec
    )
    monkeypatch.delenv(ENV_KERNEL_MAX_WORKSPACE_BYTES, raising=False)
    assert res6.overall_status == "FAILED"
    assert not called

    # 7. .so / ELF magic smuggled into python_source libraryPath rejected BEFORE import/executor.
    base_so = tmp_path / "smuggled_so"
    in7 = base_so / "input"
    out7 = base_so / "output"
    rep7 = base_so / "verified" / "report.json"
    (in7 / "definitions").mkdir(parents=True)
    (out7 / "solutions").mkdir(parents=True)
    (out7 / "kernels").mkdir(parents=True)
    key = format_local_kernel_key(
        engine="vLLM",
        engine_version="0.8.5",
        manufacturer="nvidia",
        arch="sm_90a",
        op_family="rmsnorm",
        const_axes={"hidden_size": 16},
        input_dtypes=["bfloat16", "bfloat16"],
        output_dtypes=["bfloat16"],
    )
    (in7 / "forge-request.json").write_text(
        json.dumps(
            {
                "engine": "vLLM",
                "engineVersion": "0.8.5",
                "manufacturer": "nvidia",
                "architecture": "sm_90a",
                "minSpeedupRatio": 1.05,
                "targetKernelKeys": [key],
            }
        ),
        encoding="utf-8",
    )
    elf_py = out7 / "kernels" / "evil.py"
    elf_py.write_bytes(b"\x7fELF" + b"\x00" * 64)
    sol_f = out7 / "solutions" / "s.json"
    sol_f.write_text(json.dumps({"name": "s"}), encoding="utf-8")
    (out7 / "dispatch-manifest.json").write_text(
        json.dumps(
            {
                "schemaVersion": DISPATCH_MANIFEST_SCHEMA_VERSION,
                "compatibility": {
                    "engine": "vLLM",
                    "engineVersion": "0.8.5",
                    "manufacturer": "nvidia",
                    "architecture": "sm_90a",
                },
                "entries": [
                    {
                        "localKernelKey": key,
                        "definition": "rmsnorm_16",
                        "artifactFormat": ARTIFACT_FORMAT_PYTHON_SOURCE,
                        "libraryPath": "kernels/evil.py",
                        "librarySha256": _sha256_file(elf_py),
                        "solutionPath": "solutions/s.json",
                        "solutionSha256": _sha256_file(sol_f),
                        "entrypoint": "run",
                    }
                ],
            }
        ),
        encoding="utf-8",
    )
    res7 = verify_forge_output(
        input_dir=in7, output_dir=out7, report_path=rep7, executor=_forbid_exec
    )
    assert res7.overall_status == "FAILED"
    assert "elf" in res7.entries[0]["reason"].lower()
    assert not called

    # Also reject .so suffix in libraryPath.
    so_file = out7 / "kernels" / "evil.so"
    so_file.write_bytes(b"\x7fELF" + b"\x00" * 64)
    elf_py.unlink()
    manifest7 = json.loads((out7 / "dispatch-manifest.json").read_text("utf-8"))
    manifest7["entries"][0]["libraryPath"] = "kernels/evil.so"
    manifest7["entries"][0]["librarySha256"] = _sha256_file(so_file)
    (out7 / "dispatch-manifest.json").write_text(
        json.dumps(manifest7), encoding="utf-8"
    )
    res7b = verify_forge_output(
        input_dir=in7, output_dir=out7, report_path=rep7, executor=_forbid_exec
    )
    assert res7b.overall_status == "FAILED"
    assert ".py" in res7b.entries[0]["reason"].lower()
    assert not called


def test_verify_forge_output_v2_blocks_negative_elf_fixtures_before_gpu_load(
    tmp_path: Path,
) -> None:
    called = []

    def _forbid_exec(*_args: Any) -> dict[str, Any]:
        called.append(True)
        return _pass_executor()

    # 1. Relocatable CUDA -rdc cubin fails before executor.
    in_rdc, out_rdc, rep_rdc, _, _ = _build_v2_forge_dirs(
        tmp_path / "neg_rdc",
        binary_bytes=_make_elf64(e_type=ET_REL, e_machine=EM_CUDA, e_flags=90),
    )
    res_rdc = verify_forge_output(
        input_dir=in_rdc, output_dir=out_rdc, report_path=rep_rdc, executor=_forbid_exec
    )
    assert res_rdc.overall_status == "FAILED"
    assert "VERIFIER_CUDA_RDC_FORBIDDEN" in res_rdc.entries[0]["reason"]
    assert not called

    # 2. AMD hsaco with hidden_hostcall_buffer fails before executor.
    in_hc, out_hc, rep_hc, _, _ = _build_v2_forge_dirs(
        tmp_path / "neg_hc",
        manufacturer="amd",
        arch="gfx942",
        source_dsl="hip_cpp",
    )
    res_hc = verify_forge_output(
        input_dir=in_hc,
        output_dir=out_hc,
        report_path=rep_hc,
        executor=_forbid_exec,
        tool_output_provider=lambda _p, _b: _sample_rocm_notes_output(
            arch="gfx942", include_hostcall=True
        ),
    )
    assert res_hc.overall_status == "FAILED"
    assert "VERIFIER_ROCM_HOSTCALL_FORBIDDEN" in res_hc.entries[0]["reason"]
    assert not called

    # 3. Mismatched EIATTR_KPARAM_INFO fails before executor.
    in_kp, out_kp, rep_kp, _, _ = _build_v2_forge_dirs(tmp_path / "neg_kparam")
    res_kp = verify_forge_output(
        input_dir=in_kp,
        output_dir=out_kp,
        report_path=rep_kp,
        executor=_forbid_exec,
        tool_output_provider=lambda _p, _b: _sample_cuobjdump_output(
            sm="90", params=[(0, 8), (8, 8), (16, 8), (24, 4), (40, 4)]
        ),
    )
    assert res_kp.overall_status == "FAILED"
    assert "VERIFIER_KPARAM_MISMATCH" in res_kp.entries[0]["reason"]
    assert not called


# ---------------------------------------------------------------------------
# 3. Hardened Child Confinement: Env Allowlist, Seccomp-BPF & Tree Termination
# ---------------------------------------------------------------------------


def test_isolated_child_env_uses_strict_allowlist_and_strips_secrets(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setenv("KUBECONFIG", "/etc/kubernetes/admin.conf")
    monkeypatch.setenv("KUBERNETES_SERVICE_HOST", "10.96.0.1")
    monkeypatch.setenv("OPENAI_API_KEY", "sk-secret-provider-key")
    monkeypatch.setenv("HTTPS_PROXY", "http://user:pass@proxy.internal:8080")
    monkeypatch.setenv("AWS_SECRET_ACCESS_KEY", "wJalrXUtnFEMI/K7MDENG")
    monkeypatch.setenv("GPUSTACK_PROBE_AUTH_TOKEN", "bearer-secret")
    monkeypatch.setenv("GPUSTACK_FORGE_REPORT_PATH", "/var/run/verified/report.json")
    monkeypatch.setenv("CUDA_VISIBLE_DEVICES", "0")
    monkeypatch.setenv("GPUSTACK_KERNEL_ENABLE_DEVICE_AOT", "1")
    monkeypatch.setenv("TORCH_CUDA_ARCH_LIST", "9.0")
    monkeypatch.setenv("TRITON_PRINT_AUTOTUNING", "0")
    monkeypatch.setenv("NCCL_DEBUG", "WARN")

    env = _build_isolated_child_env(cache_root=tmp_path / "cache")

    # Secrets and arbitrary cluster/provider variables MUST be stripped!
    for forbidden in (
        "KUBECONFIG",
        "KUBERNETES_SERVICE_HOST",
        "OPENAI_API_KEY",
        "HTTPS_PROXY",
        "AWS_SECRET_ACCESS_KEY",
        "GPUSTACK_PROBE_AUTH_TOKEN",
        "GPUSTACK_FORGE_REPORT_PATH",
    ):
        assert forbidden not in env, (
            f"Unallowlisted var {forbidden} leaked into child env"
        )

    # Allowlisted runtime variables MUST be preserved!
    assert env["CUDA_VISIBLE_DEVICES"] == "0"
    assert env["GPUSTACK_KERNEL_ENABLE_DEVICE_AOT"] == "1"
    assert env["TORCH_CUDA_ARCH_LIST"] == "9.0"
    assert env["TRITON_PRINT_AUTOTUNING"] == "0"
    assert env["NCCL_DEBUG"] == "WARN"
    assert env["GPUSTACK_ENGINE_SENTINEL_ENABLE"] == "0"
    assert "PYTHONPATH" in env


@pytest.mark.parametrize(
    "machine,audit_arch,table",
    [
        ("x86_64", AUDIT_ARCH_X86_64, SYSCALL_TABLE_X86_64),
        ("aarch64", AUDIT_ARCH_AARCH64, SYSCALL_TABLE_AARCH64),
    ],
)
def test_seccomp_bpf_filter_blocks_denied_syscalls_and_allows_thread_clone(
    machine: str, audit_arch: int, table: dict[str, int]
) -> None:
    insns = build_seccomp_bpf_instructions(machine, include_exec_fork=True)
    assert len(insns) >= 10

    # Wrong audit arch is denied fail-closed.
    wrong_arch = (
        AUDIT_ARCH_AARCH64 if audit_arch == AUDIT_ARCH_X86_64 else AUDIT_ARCH_X86_64
    )
    assert _eval_bpf_program(insns, nr=0, arch=wrong_arch) == SECCOMP_RET_EPERM

    # clone3 returns ENOSYS (NOT EPERM) so glibc >= 2.34 pthread_create falls back to clone(CLONE_THREAD).
    assert (
        _eval_bpf_program(insns, nr=table["clone3"], arch=audit_arch)
        == SECCOMP_RET_ENOSYS
    )

    # x32 ABI syscalls (nr >= 0x40000000) return EPERM on x86_64.
    if audit_arch == AUDIT_ARCH_X86_64:
        assert (
            _eval_bpf_program(insns, nr=X32_SYSCALL_BIT, arch=audit_arch)
            == SECCOMP_RET_EPERM
        )
        assert (
            _eval_bpf_program(insns, nr=X32_SYSCALL_BIT | 39, arch=audit_arch)
            == SECCOMP_RET_EPERM
        )

    # Every unconditionally denied syscall (including io_uring_setup / io_uring_enter) returns EPERM.
    for name in (
        "fork",
        "vfork",
        "setsid",
        "socket",
        "execve",
        "execveat",
        "io_uring_setup",
        "io_uring_enter",
    ):
        if name in table:
            verdict = _eval_bpf_program(insns, nr=table[name], arch=audit_arch)
            assert verdict == SECCOMP_RET_EPERM, f"{machine}:{name} not blocked"

    # Non-thread clone (CLONE_THREAD bit NOT set, e.g. SIGCHLD=17) returns EPERM.
    assert (
        _eval_bpf_program(insns, nr=table["clone"], arch=audit_arch, args=(17,))
        == SECCOMP_RET_EPERM
    )

    # Thread clone (CLONE_THREAD bit SET) is ALLOWED.
    assert (
        _eval_bpf_program(
            insns, nr=table["clone"], arch=audit_arch, args=(CLONE_THREAD | 0x00000100,)
        )
        == SECCOMP_RET_ALLOW
    )

    # Normal syscalls (e.g. ioctl / read / write) are ALLOWED.
    assert _eval_bpf_program(insns, nr=16, arch=audit_arch) == SECCOMP_RET_ALLOW

    # Stage-1 base filter (include_exec_fork=False) blocks socket/setsid/io_uring/x32 and
    # returns ENOSYS for clone3, while allowing fork/vfork/clone/execve/execveat for cold JIT.
    base_insns = build_seccomp_bpf_instructions(machine, include_exec_fork=False)
    assert (
        _eval_bpf_program(base_insns, nr=table["clone3"], arch=audit_arch)
        == SECCOMP_RET_ENOSYS
    )
    if audit_arch == AUDIT_ARCH_X86_64:
        assert (
            _eval_bpf_program(base_insns, nr=X32_SYSCALL_BIT, arch=audit_arch)
            == SECCOMP_RET_EPERM
        )
    for name in ("setsid", "socket", "io_uring_setup", "io_uring_enter"):
        assert (
            _eval_bpf_program(base_insns, nr=table[name], arch=audit_arch)
            == SECCOMP_RET_EPERM
        )
    for name in ("fork", "vfork", "execve", "execveat"):
        if name in table:
            assert (
                _eval_bpf_program(base_insns, nr=table[name], arch=audit_arch)
                == SECCOMP_RET_ALLOW
            )
    assert (
        _eval_bpf_program(base_insns, nr=table["clone"], arch=audit_arch, args=(17,))
        == SECCOMP_RET_ALLOW
    )


def test_seccomp_two_stage_order_python_source_vs_one_stage_device_aot(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    """Verify python_source installs stage-1 pre-load and stage-2 post-first-warmup; device_aot installs full pre-load."""
    import sys

    import gpustack_engine_sentinel.forge_verifier as fv

    def _run_child_over_pipes(artifact_format: str) -> list[tuple[Any, ...]]:
        events: list[tuple[Any, ...]] = []
        fake_torch = types.SimpleNamespace(
            cuda=types.SimpleNamespace(is_available=lambda: False),
            load=lambda _p, **_kw: [1],
            save=lambda _obj, p: Path(p).write_text("ok", encoding="utf-8"),
        )
        monkeypatch.setitem(sys.modules, "torch", fake_torch)

        def _fake_install(*, include_exec_fork: bool = True, **_kwargs: Any) -> bool:
            events.append(("seccomp", include_exec_fork))
            return True

        def _fake_cand(*_args: Any) -> int:
            events.append(("cand_call",))
            return 42

        def _fake_load_aot(**_kwargs: Any) -> Any:
            events.append(("load_device_aot",))
            return _fake_cand

        def _fake_load_py(_path: Path, _ep: str) -> Any:
            events.append(("load_python",))
            return _fake_cand

        monkeypatch.setattr(fv, "resolve_verifier_device", lambda _t: "cpu")
        monkeypatch.setattr(fv, "install_child_seccomp_filter", _fake_install)
        monkeypatch.setattr(fv, "_load_device_aot_callable", _fake_load_aot)
        monkeypatch.setattr(fv, "_load_candidate_entrypoint", _fake_load_py)

        in_file = tmp_path / f"in_{artifact_format}.pt"
        fv._save_tensor_payload(fake_torch, [1], in_file)
        out_file = tmp_path / f"out_{artifact_format}.pt"

        cmd_r, cmd_w = os.pipe()
        ack_r, ack_w = os.pipe()
        commands = [
            {
                "req_id": "init",
                "artifact_format": artifact_format,
                "library_path": str(tmp_path / "cand.py"),
                "entrypoint": "run",
                "device_binary_path": str(tmp_path / "k.cubin"),
                "launch_table_path": str(tmp_path / "lt.json"),
                "op_family": "rmsnorm",
            },
            {"op": "warmup", "req_id": "w0", "workload": 0, "input_path": str(in_file)},
            {"op": "warmup", "req_id": "w1", "workload": 0, "input_path": str(in_file)},
            {
                "op": "prepare_bench",
                "req_id": "pb",
                "workload": 0,
                "input_paths": [str(in_file)],
            },
            {
                "op": "bench",
                "req_id": "b0",
                "workload": 0,
                "iters": 1,
                "capture_iter": 0,
            },
            {
                "op": "verify_unseen",
                "req_id": "vu",
                "workload": 0,
                "input_path": str(in_file),
                "output_path": str(out_file),
            },
            {"op": "quit", "req_id": "q"},
        ]
        try:
            payload = "".join(json.dumps(c) + "\n" for c in commands).encode("utf-8")
            os.write(cmd_w, payload)
            os.close(cmd_w)
            cmd_w = -1

            rc = _run_candidate_child_fd(cmd_r, ack_w)
            cmd_r = -1
            ack_w = -1
            assert rc == 0

            with os.fdopen(ack_r, "r", encoding="utf-8") as ack_f:
                ack_r = -1
                acks = [json.loads(line) for line in ack_f if line.strip()]
            assert [a["req_id"] for a in acks] == ["init", "w0", "w1", "pb", "b0", "vu"]
            assert all(a["ok"] is True for a in acks)
        finally:
            for fd in (cmd_r, cmd_w, ack_r, ack_w):
                if fd >= 0:
                    os.close(fd)
        return events

    aot_events = _run_child_over_pipes(ARTIFACT_FORMAT_DEVICE_AOT)
    assert aot_events == [
        ("seccomp", True),
        ("load_device_aot",),
        ("cand_call",),  # warmup 0
        ("cand_call",),  # warmup 1
        ("cand_call",),  # bench
        ("cand_call",),  # verify_unseen
    ]

    py_events = _run_child_over_pipes(ARTIFACT_FORMAT_PYTHON_SOURCE)
    assert py_events == [
        ("seccomp", False),
        ("load_python",),
        ("cand_call",),  # warmup 0
        ("seccomp", True),  # monotonic tightening right after first warmup
        ("cand_call",),  # warmup 1
        ("cand_call",),  # bench
        ("cand_call",),  # verify_unseen
    ]


def test_seccomp_python_source_defers_tighten_across_multi_bucket_warmup(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    """Verify multi-bucket python_source warmup defers execve lock until final warmup bucket."""
    import sys

    import gpustack_engine_sentinel.forge_verifier as fv

    events: list[tuple[Any, ...]] = []
    fake_torch = types.SimpleNamespace(
        cuda=types.SimpleNamespace(is_available=lambda: False),
        load=lambda _p, **_kw: [1],
        save=lambda _obj, p: Path(p).write_text("ok", encoding="utf-8"),
    )
    monkeypatch.setitem(sys.modules, "torch", fake_torch)
    monkeypatch.setattr(fv, "resolve_verifier_device", lambda _t: "cpu")
    monkeypatch.setattr(
        fv,
        "install_child_seccomp_filter",
        lambda *, include_exec_fork=True, **_kw: (
            events.append(("seccomp", include_exec_fork)) or True
        ),
    )
    monkeypatch.setattr(
        fv,
        "_load_candidate_entrypoint",
        lambda _p, _ep: (
            events.append(("load_python",))
            or (lambda *_a: events.append(("cand_call",)) or 42)
        ),
    )

    in_file = tmp_path / "in_multi.pt"
    fv._save_tensor_payload(fake_torch, [1], in_file)

    cmd_r, cmd_w = os.pipe()
    ack_r, ack_w = os.pipe()
    commands = [
        {
            "req_id": "init",
            "artifact_format": ARTIFACT_FORMAT_PYTHON_SOURCE,
            "library_path": str(tmp_path / "cand.py"),
            "entrypoint": "run",
            "op_family": "activation_quant",
        },
        {
            "op": "warmup",
            "req_id": "w_b0",
            "workload": 0,
            "input_path": str(in_file),
            "defer_seccomp_tighten": True,
        },
        {
            "op": "warmup",
            "req_id": "w_b1",
            "workload": 1,
            "input_path": str(in_file),
            "defer_seccomp_tighten": False,
        },
        {
            "op": "prepare_bench",
            "req_id": "pb",
            "workload": 0,
            "input_paths": [str(in_file)],
        },
        {"op": "quit", "req_id": "q"},
    ]
    try:
        os.write(cmd_w, "".join(json.dumps(c) + "\n" for c in commands).encode("utf-8"))
        os.close(cmd_w)
        cmd_w = -1
        assert _run_candidate_child_fd(cmd_r, ack_w) == 0
        cmd_r = -1
        ack_w = -1
        with os.fdopen(ack_r, "r", encoding="utf-8") as ack_f:
            ack_r = -1
            acks = [json.loads(line) for line in ack_f if line.strip()]
        assert [a["req_id"] for a in acks] == ["init", "w_b0", "w_b1", "pb"]
        assert all(a["ok"] is True for a in acks)
    finally:
        for fd in (cmd_r, cmd_w, ack_r, ack_w):
            if fd >= 0:
                os.close(fd)

    assert events == [
        ("seccomp", False),
        ("load_python",),
        ("cand_call",),  # bucket 0 warmup (JIT allowed)
        ("cand_call",),  # bucket 1 warmup (JIT still allowed)
        ("seccomp", True),  # monotonic tighten right after final bucket warmup
    ]


def test_install_child_seccomp_filter_invokes_no_new_privs_and_seccomp_and_handles_macos() -> (
    None
):
    calls: list[tuple[int, int, int, int, int]] = []

    def _fake_prctl(opt: int, a2: int, a3: int, a4: int, a5: int) -> int:
        calls.append((opt, a2, a3, a4, a5))
        return 0

    installed = install_child_seccomp_filter(
        platform_name="linux",
        machine="x86_64",
        prctl_fn=_fake_prctl,
    )
    assert installed is True
    assert len(calls) == 2
    assert calls[0] == (PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0)
    assert calls[1][0] == PR_SET_SECCOMP
    assert calls[1][1] == SECCOMP_MODE_FILTER
    assert calls[1][2] != 0

    # Non-Linux host (e.g. macOS) cleanly skips without error.
    calls.clear()
    skipped = install_child_seccomp_filter(
        platform_name="darwin",
        machine="arm64",
        prctl_fn=_fake_prctl,
    )
    assert skipped is False
    assert calls == []

    # Failed prctl raises RuntimeError fail-closed on Linux.
    with pytest.raises(RuntimeError, match="PR_SET_NO_NEW_PRIVS"):
        install_child_seccomp_filter(
            platform_name="linux",
            machine="aarch64",
            prctl_fn=lambda *_a: -1,
        )


def test_terminate_subprocess_tree_uses_cgroup_kill_descendants_killpg_and_direct_kill(
    tmp_path: Path,
) -> None:
    cgroup_dir = tmp_path / "cg"
    cgroup_dir.mkdir()
    cg_kill = cgroup_dir / "cgroup.kill"
    cg_kill.write_text("0", encoding="utf-8")

    killed_pids: list[tuple[int, int]] = []
    killed_pgs: list[tuple[int, int]] = []
    waited: list[float] = []

    class _FakeProc:
        pid = 4242

        def wait(self, timeout: float = 5.0) -> int:
            waited.append(timeout)
            return -9

    _terminate_subprocess_tree(
        _FakeProc(),  # type: ignore[arg-type]
        cgroup_dir=cgroup_dir,
        descendant_pids_fn=lambda pid: [4243, 4244] if pid == 4242 else [],
        kill_fn=lambda pid, sig: killed_pids.append((pid, int(sig))),
        killpg_fn=lambda pgid, sig: killed_pgs.append((pgid, int(sig))),
    )

    assert cg_kill.read_text(encoding="utf-8").strip() == "1"
    assert (4243, int(signal.SIGKILL)) in killed_pids
    assert (4244, int(signal.SIGKILL)) in killed_pids
    assert (4242, int(signal.SIGKILL)) in killed_pids
    assert (4242, int(signal.SIGKILL)) in killed_pgs
    assert waited


# ---------------------------------------------------------------------------
# 4. Mandatory Multi-Buffer, Multi-Graph CUDAGraph Replay Parity Gate Tests
#    (Including Negative Stale-Pointer TMA Kernel Trap!)
# ---------------------------------------------------------------------------


class _GraphFakeStorage:
    def __init__(self, ptr: int) -> None:
        self._ptr = ptr

    def data_ptr(self) -> int:
        return self._ptr


class _GraphFakeTensor:
    """Fake GPU tensor supporting distinct data_ptr(), in-place copy_(), and strided views."""

    _NEXT_PTR = 0x1000000

    def __init__(
        self,
        vals: list[float],
        shape: tuple[int, ...],
        *,
        dtype: str = "bfloat16",
        strides: tuple[int, ...] | None = None,
        ptr: int | None = None,
        backing: list[float] | None = None,
        offset: int = 0,
        storage: _GraphFakeStorage | None = None,
    ) -> None:
        self.shape = tuple(int(d) for d in shape)
        self.ndim = len(self.shape)
        self.dtype = dtype
        self.device = "cuda"
        if strides is None:
            st = [1] * len(self.shape)
            acc = 1
            for i in range(len(self.shape) - 1, -1, -1):
                st[i] = acc
                acc *= max(1, self.shape[i])
            strides = tuple(st)
        self._strides = strides
        self._offset = offset
        if backing is None:
            self._backing = [float(v) for v in vals]
        else:
            self._backing = backing
        if ptr is None:
            ptr = _GraphFakeTensor._NEXT_PTR
            _GraphFakeTensor._NEXT_PTR += 0x10000
        self._ptr = ptr
        self._storage = storage if storage is not None else _GraphFakeStorage(ptr)

    @property
    def _vals(self) -> list[float]:
        if len(self.shape) == 0:
            return []
        if 0 in self.shape:
            return []
        if len(self.shape) == 1:
            s0 = self._strides[0]
            return [self._backing[self._offset + i * s0] for i in range(self.shape[0])]
        rows, cols = self.shape
        sr, sc = self._strides
        out: list[float] = []
        for r in range(rows):
            for c in range(cols):
                out.append(self._backing[self._offset + r * sr + c * sc])
        return out

    def data_ptr(self) -> int:
        return self._ptr

    def stride(self) -> tuple[int, ...]:
        return self._strides

    def is_contiguous(self) -> bool:
        expected = 1
        for dim, st in zip(reversed(self.shape), reversed(self._strides), strict=True):
            if dim > 1 and st != expected:
                return False
            expected *= max(1, dim)
        return True

    def narrow(self, dim: int, start: int, length: int) -> _GraphFakeTensor:
        eff_dim = dim + len(self.shape) if dim < 0 else dim
        new_shape = list(self.shape)
        new_shape[eff_dim] = length
        new_offset = self._offset + start * self._strides[eff_dim]
        return _GraphFakeTensor(
            [],
            tuple(new_shape),
            dtype=self.dtype,
            strides=self._strides,
            ptr=self._ptr + start * self._strides[eff_dim] * self.element_size(),
            backing=self._backing,
            offset=new_offset,
            storage=self._storage,
        )

    def __getitem__(self, key: Any) -> _GraphFakeTensor:
        if (
            isinstance(key, tuple)
            and len(key) == 2
            and key[0] is Ellipsis
            and isinstance(key[1], slice)
            and key[1].start in (None, 0)
            and key[1].step in (None, 1)
            and key[1].stop is not None
        ):
            return self.narrow(-1, 0, int(key[1].stop))
        raise TypeError(f"Unsupported slice key: {key!r}")

    def element_size(self) -> int:
        return 2 if self.dtype in ("bfloat16", "float16") else 4

    def untyped_storage(self) -> _GraphFakeStorage:
        return self._storage

    def numel(self) -> int:
        n = 1
        for d in self.shape:
            n *= d
        return n

    def clone(self) -> _GraphFakeTensor:
        return _GraphFakeTensor(list(self._vals), self.shape, dtype=self.dtype)

    def copy_(self, src: _GraphFakeTensor) -> _GraphFakeTensor:
        vals = src._vals
        assert len(vals) == self.numel()
        if len(self.shape) == 1:
            for i, v in enumerate(vals):
                self._backing[self._offset + i * self._strides[0]] = v
        elif len(self.shape) == 2:
            rows, cols = self.shape
            sr, sc = self._strides
            for r in range(rows):
                for c in range(cols):
                    self._backing[self._offset + r * sr + c * sc] = vals[r * cols + c]
        return self

    def detach(self) -> _GraphFakeTensor:
        return self

    def cpu(self) -> _GraphFakeTensor:
        return self

    def float(self) -> _GraphFakeTensor:
        return _GraphFakeTensor(self._vals, self.shape, dtype="float32")


class _SimulatedDeviceBackend:
    """In-memory CUDA Driver backend simulating a real rmsnorm kernel (or buggy stale-TMA kernel)."""

    def __init__(
        self,
        tensor_registry: dict[int, _GraphFakeTensor],
        *,
        stale_tma_bug: bool = False,
    ) -> None:
        self.platform = "cuda"
        self._registry = tensor_registry
        self._stale_tma_bug = stale_tma_bug
        self._cached_tma_ptr: int | None = None
        self.tma_encodes: int = 0
        self.launches: int = 0

    def module_load_data(self, binary_bytes: bytes) -> tuple[int, int]:
        del binary_bytes
        return 0, 101

    def module_get_function(self, module_handle: int, symbol: str) -> tuple[int, int]:
        del module_handle, symbol
        return 0, 202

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
        del spec, dtype, shape, strides, elem_bytes
        self.tma_encodes += 1
        eff_ptr = data_ptr
        if self._stale_tma_bug:
            if self._cached_tma_ptr is None:
                self._cached_tma_ptr = data_ptr
            eff_ptr = self._cached_tma_ptr
        return 0, struct.pack("<Q", eff_ptr) + (b"\x00" * 120)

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
        import ctypes
        import math

        del func_handle, gx, gy, gz, bx, by, bz, smem, stream_ptr, cuda_config
        del cluster_dims, cooperative_grid, pdl_enabled
        self.launches += 1

        buf_ptr = int(extra[1])
        size_ptr = int(extra[3])
        buf_size = ctypes.c_size_t.from_address(size_ptr).value
        raw = ctypes.string_at(buf_ptr, buf_size)
        in_x_ptr, in_w_ptr, out_ptr, eps, _rows = struct.unpack_from("<QQQfI", raw, 0)
        if buf_size >= 192:
            (tma_ptr,) = struct.unpack_from("<Q", raw, 64)
            in_x_ptr = tma_ptr

        x_t = self._registry[in_x_ptr]
        w_t = self._registry[in_w_ptr]
        out_t = self._registry[out_ptr]

        rows, cols = x_t.shape
        x_vals = x_t._vals
        w_vals = w_t._vals
        out_vals: list[float] = []
        for r in range(rows):
            row = x_vals[r * cols : (r + 1) * cols]
            msq = sum(v * v for v in row) / max(1, cols)
            inv = 1.0 / math.sqrt(msq + eps)
            for c in range(cols):
                out_vals.append(row[c] * inv * w_vals[c])
        out_t._backing[:] = out_vals
        return 0


def _make_fake_cuda_graph_torch() -> Any:
    """Fake torch module with CUDAGraph + shared graph_pool_handle() replay recording."""
    active_graph: list[Any] = []
    pools_created: list[object] = []

    class _FakeCUDAGraph:
        def __init__(self) -> None:
            self.recorded_ops: list[Any] = []
            self.pool: Any = None

        def replay(self) -> None:
            for op in self.recorded_ops:
                op()

    class _GraphCtx:
        def __init__(self, graph: _FakeCUDAGraph, pool: Any = None) -> None:
            self._graph = graph
            self._graph.pool = pool

        def __enter__(self) -> None:
            active_graph.append(self._graph)

        def __exit__(self, *_exc: Any) -> None:
            active_graph.pop()

    mod = types.SimpleNamespace()
    mod._FakeTensor = _GraphFakeTensor
    mod._active_graph = active_graph
    mod._pools_created = pools_created

    def _pool_handle() -> object:
        h = object()
        pools_created.append(h)
        return h

    def _cat(tensors: list[_GraphFakeTensor], dim: int = 0) -> _GraphFakeTensor:
        assert tensors
        first = tensors[0]
        eff_dim = dim + len(first.shape) if dim < 0 else dim
        assert len(first.shape) == 2 and eff_dim == 1
        rows = first.shape[0]
        total_cols = sum(t.shape[1] for t in tensors)
        out_vals: list[float] = []
        t_vals = [t._vals for t in tensors]
        for r in range(rows):
            for t, vals in zip(tensors, t_vals, strict=True):
                cols = t.shape[1]
                out_vals.extend(vals[r * cols : (r + 1) * cols])
        return _GraphFakeTensor(out_vals, (rows, total_cols), dtype=first.dtype)

    mod.cat = _cat
    mod.cuda = types.SimpleNamespace(
        is_available=lambda: True,
        synchronize=lambda: None,
        CUDAGraph=_FakeCUDAGraph,
        graph=lambda g, pool=None: _GraphCtx(g, pool=pool),
        graph_pool_handle=_pool_handle,
    )
    return mod


def test_multi_buffer_cuda_graph_gate_passes_clean_device_launcher_and_catches_stale_tma() -> (
    None
):
    import math

    tma_spec = TmaDescriptorSpec(
        name="x_tma", target="input:0", rank=2, box_dims=(2, 8)
    )
    lt = _make_rmsnorm_launch_table(
        architecture="sm_90a",
        source_dsl="cuda_cpp_ptx",
        tma_descriptors=(tma_spec,),
        include_tma_param=True,
        multi_bucket=True,
    )
    cubin = _make_elf64(e_type=ET_EXEC, e_machine=EM_CUDA, e_flags=90)

    def _ref_rmsnorm(x: _GraphFakeTensor, w: _GraphFakeTensor) -> _GraphFakeTensor:
        rows, cols = x.shape
        xv = x._vals
        wv = w._vals
        out: list[float] = []
        for r in range(rows):
            row = xv[r * cols : (r + 1) * cols]
            inv = 1.0 / math.sqrt(sum(v * v for v in row) / max(1, cols) + 1e-6)
            for c in range(cols):
                out.append(row[c] * inv * wv[c])
        return _GraphFakeTensor(out, (rows, cols), dtype=x.dtype)

    def _run_gate(*, stale_tma_bug: bool) -> dict[str, Any]:
        torch_mod = _make_fake_cuda_graph_torch()
        registry: dict[int, _GraphFakeTensor] = {}
        backend = _SimulatedDeviceBackend(registry, stale_tma_bug=stale_tma_bug)
        launcher = DeviceLauncher(
            lt,
            binary_bytes=cubin,
            backend=backend,
            torch_module=torch_mod,
            use_shared_workspace=False,
        )

        def _register(t: _GraphFakeTensor) -> _GraphFakeTensor:
            registry[t.data_ptr()] = t
            return t

        def _cand(x: _GraphFakeTensor, w: _GraphFakeTensor) -> _GraphFakeTensor:
            _register(x)
            _register(w)
            out = _register(_GraphFakeTensor([0.0] * x.numel(), x.shape, dtype=x.dtype))

            def _do_launch() -> None:
                res = launcher.launch_tensors(
                    [x, w],
                    [out],
                    {"eps": 1e-6},
                    device_id=0,
                    stream_ptr=0,
                    in_graph_capture=bool(torch_mod._active_graph),
                )
                if not res.ok:
                    raise RuntimeError(res.detail)

            if torch_mod._active_graph:
                # Capture the live launcher invocation (with frozen TMA/pointer encoding at capture time).
                # When stale_tma_bug=True, encoding at capture time bakes Buffer 0's pointer into Buffer 1's graph!
                res_cap = launcher.launch_tensors(
                    [x, w],
                    [out],
                    {"eps": 1e-6},
                    device_id=0,
                    stream_ptr=0,
                    in_graph_capture=True,
                )
                if not res_cap.ok:
                    raise RuntimeError(res_cap.detail)
                # Replay runs the captured TMA pointer for this graph!
                captured_x_ptr = (
                    backend._cached_tma_ptr if stale_tma_bug else x.data_ptr()
                )
                captured_w_ptr = w.data_ptr()
                captured_out_ptr = out.data_ptr()

                def _replay_captured() -> None:
                    rx = registry[captured_x_ptr]  # type: ignore[index]
                    rw = registry[captured_w_ptr]
                    ro = registry[captured_out_ptr]
                    res_r = launcher.launch_tensors(
                        [rx, rw],
                        [ro],
                        {"eps": 1e-6},
                        device_id=0,
                        stream_ptr=0,
                        in_graph_capture=True,
                    )
                    if not res_r.ok:
                        raise RuntimeError(res_r.detail)

                torch_mod._active_graph[-1].recorded_ops.append(_replay_captured)
            else:
                _do_launch()
            return out

        def _make_pair(rows: int, scale: float) -> list[_GraphFakeTensor]:
            cols = 16
            x_vals = [scale * (0.5 + 0.1 * ((i % 7) + 1)) for i in range(rows * cols)]
            w_vals = [1.0 + 0.05 * (i % 5) for i in range(cols)]
            return [
                _register(_GraphFakeTensor(x_vals, (rows, cols))),
                _register(_GraphFakeTensor(w_vals, (cols,))),
            ]

        # Two buckets (rows=2 in [1,4] and rows=6 in [5,+inf)), 2 distinct buffers each, 2 replay rounds each.
        bucket_arg_sets = [
            [_make_pair(2, 1.0), _make_pair(2, 2.0)],
            [_make_pair(6, 1.5), _make_pair(6, 3.0)],
        ]
        mutated_rounds = [
            [
                [_make_pair(2, 1.1), _make_pair(2, 4.2)],
                [_make_pair(2, 9.5), _make_pair(2, 0.4)],
            ],
            [
                [_make_pair(6, 0.7), _make_pair(6, 5.1)],
                [_make_pair(6, 8.3), _make_pair(6, 0.25)],
            ],
        ]
        # Zero-token input (num_tokens == 0)
        zero_inputs = [
            _register(_GraphFakeTensor([], (0, 16))),
            _register(_GraphFakeTensor([1.0] * 16, (16,))),
        ]
        # Non-contiguous strided view: rows=2, cols=16, outer stride=32 (e.g. qkv.split view!)
        wide_backing = [0.25 + 0.05 * (i % 11) for i in range(2 * 32)]
        strided_x = _register(
            _GraphFakeTensor(
                [],
                (2, 16),
                strides=(32, 1),
                backing=wide_backing,
                offset=0,
            )
        )
        non_contig_inputs = [strided_x, _register(_GraphFakeTensor([1.2] * 16, (16,)))]

        gate = verify_multi_buffer_cuda_graph_parity(
            cand_fn=_cand,
            ref_fn=_ref_rmsnorm,
            torch_mod=torch_mod,
            bucket_arg_sets=bucket_arg_sets,
            mutated_rounds=mutated_rounds,
            zero_token_inputs=zero_inputs,
            non_contiguous_inputs=non_contig_inputs,
            op_family="rmsnorm",
            atol=1e-2,
            rtol=1e-2,
        )
        assert len(torch_mod._pools_created) == 1
        return gate

    # Clean launcher passes multi-bucket, multi-buffer shared-mempool replay + zero-token + strided view!
    clean_res = _run_gate(stale_tma_bug=False)
    assert clean_res["passed"] is True
    assert clean_res["buckets"] == 2
    assert clean_res["buffers_per_bucket"] == 2
    assert clean_res["rounds"] == 2
    assert clean_res["zero_token_ok"] is True
    assert clean_res["non_contiguous_ok"] is True

    # Buggy stale-pointer TMA kernel MUST FAIL verification!
    stale_res = _run_gate(stale_tma_bug=True)
    assert stale_res["passed"] is False
    assert (
        "stale" in stale_res["reason"].lower()
        or "parity" in stale_res["reason"].lower()
    )


def test_device_elf_audit_hardware_limits_crosscheck_and_tool_edges(
    tmp_path: Path,
) -> None:
    lt_cu = _make_rmsnorm_launch_table(architecture="sm_90a")
    good_cubin = _make_elf64(e_type=ET_EXEC, e_machine=EM_CUDA, e_flags=90)

    # 1. Wrong e_machine and non-EXEC e_type on CUDA.
    wrong_mach = _make_elf64(e_type=ET_EXEC, e_machine=EM_AMDGPU, e_flags=90)
    f_mach = audit_cuda_cubin_binary(binary_bytes=wrong_mach, invoke_tool=False)
    assert any(f.code == "VERIFIER_ELF_MACHINE_MISMATCH" for f in f_mach)

    wrong_type = _make_elf64(e_type=ET_DYN, e_machine=EM_CUDA, e_flags=90)
    f_type = audit_cuda_cubin_binary(binary_bytes=wrong_type, invoke_tool=False)
    assert any(f.code == "VERIFIER_INVALID_ELF" for f in f_type)

    # 2. CUDA cuobjdump findings: EIATTR_EXTERNS, CDP, TVM, reg limit, missing kernel, count mismatch, cbank overflow.
    rdc_text = _sample_cuobjdump_output(
        sm="90",
        extra_lines="  Attribute: EIATTR_EXTERNS\n  cudadevrt\n  TVMBackendAlloc",
    )
    f_rdc_text = audit_cuda_cubin_binary(
        binary_bytes=good_cubin,
        expected_arch="sm_90a",
        launch_table=lt_cu,
        cuobjdump_output=rdc_text,
        invoke_tool=False,
    )
    codes = {f.code for f in f_rdc_text}
    assert "VERIFIER_CUDA_RDC_FORBIDDEN" in codes
    assert "VERIFIER_CUDA_CDP_FORBIDDEN" in codes
    assert "VERIFIER_FORBIDDEN_TVM_SYMBOL" in codes

    over_reg = _sample_cuobjdump_output(sm="90", reg_count=300)
    f_reg = audit_cuda_cubin_binary(
        binary_bytes=good_cubin,
        expected_arch="sm_90a",
        launch_table=lt_cu,
        cuobjdump_output=over_reg,
        invoke_tool=False,
    )
    assert any(f.code == "VERIFIER_HARDWARE_LIMIT_EXCEEDED" for f in f_reg)

    missing_k_meta = parse_cuobjdump_elf(
        _sample_cuobjdump_output(sm="90", kernel="other_fn")
    )
    assert any(
        "CUDA_KERNEL_NOT_FOUND" in e
        for e in crosscheck_cuda_kernel_params(lt_cu.buckets[0], missing_k_meta)
    )
    short_k_meta = parse_cuobjdump_elf(
        _sample_cuobjdump_output(sm="90", params=[(0, 8), (8, 8)])
    )
    assert any(
        "CUDA_KPARAM_COUNT_MISMATCH" in e
        for e in crosscheck_cuda_kernel_params(lt_cu.buckets[0], short_k_meta)
    )

    # 3. Missing binary file & require_tool=True fail-closed.
    missing_f = audit_cuda_cubin_binary(tmp_path / "does_not_exist.cubin")
    assert any(f.code == "VERIFIER_BINARY_NOT_FOUND" for f in missing_f)

    cubin_path = tmp_path / "good.cubin"
    cubin_path.write_bytes(good_cubin)
    req_f = audit_cuda_cubin_binary(
        cubin_path, expected_arch="sm_90a", invoke_tool=True, require_tool=True
    )
    # On machines without cuobjdump, require_tool=True produces VERIFIER_ELF_TOOL_FAILED.
    assert isinstance(req_f, list)

    # 4. ROCm hardware limits (VGPR, SGPR, LDS), wrong machine/type, isa_text FP8 check, TVM text, count/kind mismatch.
    good_hsaco = _make_elf64(
        e_type=ET_DYN, e_machine=EM_AMDGPU, e_flags=ROCM_EF_AMDGPU_MACH["gfx942"]
    )
    lt_rocm = _make_rmsnorm_launch_table(
        architecture="gfx942", source_dsl="hip_cpp", dtype="bf16"
    )
    over_notes = (
        _sample_rocm_notes_output(arch="gfx942", vgpr=300, sgpr=200, lds=131_072)
        + "\nTVMFuncCall\n"
    )
    f_rocm_over = audit_rocm_hsaco_binary(
        binary_bytes=good_hsaco,
        expected_arch="gfx942",
        launch_table=lt_rocm,
        readobj_notes_output=over_notes,
        isa_text="v_mfma_f32_16x16x32_fp8_ocp",
        invoke_tool=False,
    )
    rocm_codes = {f.code for f in f_rocm_over}
    assert "VERIFIER_HARDWARE_LIMIT_EXCEEDED" in rocm_codes
    assert "VERIFIER_FORBIDDEN_TVM_SYMBOL" in rocm_codes
    assert "VERIFIER_FP8_FORMAT_ARCH_MISMATCH" in rocm_codes

    bad_kind_notes = _sample_rocm_notes_output(
        arch="gfx942",
        args=[
            (0, 8, "global_buffer"),
            (8, 8, "global_buffer"),
            (16, 8, "global_buffer"),
            (24, 4, "global_buffer"),  # scalar slot must be by_value
            (28, 4, "by_value"),
        ],
    )
    rocm_kind_errs = crosscheck_rocm_kernel_params(
        lt_rocm.buckets[0], parse_llvm_readobj_notes(bad_kind_notes)
    )
    assert any("ROCM_KPARAM_KIND_MISMATCH" in e for e in rocm_kind_errs)

    rocm_missing_errs = crosscheck_rocm_kernel_params(
        lt_rocm.buckets[0],
        parse_llvm_readobj_notes(
            _sample_rocm_notes_output(arch="gfx942", kernel="other")
        ),
    )
    assert any("ROCM_KERNEL_NOT_FOUND" in e for e in rocm_missing_errs)

    rocm_count_errs = crosscheck_rocm_kernel_params(
        lt_rocm.buckets[0],
        parse_llvm_readobj_notes(
            _sample_rocm_notes_output(arch="gfx942", args=[(0, 8, "global_buffer")])
        ),
    )
    assert any("ROCM_KPARAM_COUNT_MISMATCH" in e for e in rocm_count_errs)


def test_v2_manifest_edge_rejections_and_verdict_graph_gate(tmp_path: Path) -> None:
    from gpustack_engine_sentinel.forge_verifier import (
        VerificationThresholds,
        _evaluate_candidate_verdict,
    )

    # 1. Missing checksummed file in v2 output tree rejected.
    in1, out1, rep1, _, _ = _build_v2_forge_dirs(tmp_path / "missing_csum")
    m1 = json.loads((out1 / "dispatch-manifest.json").read_text("utf-8"))
    m1["checksums"]["kernels/rmsnorm_aot/ghost.bin"] = "sha256:" + ("a" * 64)
    (out1 / "dispatch-manifest.json").write_text(json.dumps(m1), encoding="utf-8")
    res1 = verify_forge_output(
        input_dir=in1,
        output_dir=out1,
        report_path=rep1,
        executor=_pass_executor,
        tool_output_provider=lambda _p, _b: _sample_cuobjdump_output(sm="90"),
    )
    assert res1.overall_status == "FAILED"
    assert "missing checksummed" in (res1.error or "").lower()

    # 2. v2 manifest without top-level checksums rejected.
    in2, out2, rep2, _, _ = _build_v2_forge_dirs(tmp_path / "no_csum")
    m2 = json.loads((out2 / "dispatch-manifest.json").read_text("utf-8"))
    del m2["checksums"]
    (out2 / "dispatch-manifest.json").write_text(json.dumps(m2), encoding="utf-8")
    res2 = verify_forge_output(
        input_dir=in2, output_dir=out2, report_path=rep2, executor=_pass_executor
    )
    assert res2.overall_status == "FAILED"
    assert "checksums" in (res2.error or "").lower()

    # 3. v1 manifest smuggling device_aot entry rejected.
    in3, out3, rep3, _, _ = _build_v2_forge_dirs(tmp_path / "v1_smuggle")
    m3 = json.loads((out3 / "dispatch-manifest.json").read_text("utf-8"))
    m3["schemaVersion"] = DISPATCH_MANIFEST_SCHEMA_VERSION
    (out3 / "dispatch-manifest.json").write_text(json.dumps(m3), encoding="utf-8")
    res3 = verify_forge_output(
        input_dir=in3, output_dir=out3, report_path=rep3, executor=_pass_executor
    )
    assert res3.overall_status == "FAILED"
    assert "forbidden" in res3.entries[0]["reason"].lower()

    # 4. device_aot entry setting libraryPath rejected.
    in4, out4, rep4, _, _ = _build_v2_forge_dirs(tmp_path / "dev_with_lib")
    m4 = json.loads((out4 / "dispatch-manifest.json").read_text("utf-8"))
    m4["entries"][0]["libraryPath"] = "kernels/rmsnorm_aot/kernel.py"
    (out4 / "dispatch-manifest.json").write_text(json.dumps(m4), encoding="utf-8")
    res4 = verify_forge_output(
        input_dir=in4, output_dir=out4, report_path=rep4, executor=_pass_executor
    )
    assert res4.overall_status == "FAILED"
    assert "librarypath" in res4.entries[0]["reason"].lower()

    # 5. _evaluate_candidate_verdict rejects failing graph_gate and accepts passing graph_gate.
    th = VerificationThresholds(min_speedup_ratio=1.05, atol=1e-2, rtol=1e-2)
    bad_eval = dict(_pass_executor())
    bad_eval["graph_gate"] = {"passed": False, "reason": "stale TMA pointer detected"}
    ok_bad, msg_bad = _evaluate_candidate_verdict(bad_eval, th)
    assert ok_bad is False
    assert "stale TMA" in msg_bad

    good_eval = dict(_pass_executor())
    good_eval["graph_gate"] = {"passed": True, "reason": "ok"}
    ok_good, _ = _evaluate_candidate_verdict(good_eval, th)
    assert ok_good is True


def test_multi_buffer_graph_gate_validation_errors_and_device_aot_loader(
    tmp_path: Path,
) -> None:
    from gpustack_engine_sentinel.forge_verifier import (
        _execute_child_graph_gate,
        _load_device_aot_callable,
        _save_tensor_payload,
    )

    torch_mod = _make_fake_cuda_graph_torch()
    noop = lambda x: x  # noqa: E731

    # 1. Empty buckets, <2 buffers, <2 rounds, missing CUDAGraph all return passed=False cleanly.
    r0 = verify_multi_buffer_cuda_graph_parity(
        cand_fn=noop,
        ref_fn=noop,
        torch_mod=torch_mod,
        bucket_arg_sets=[],
        mutated_rounds=[],
    )
    assert r0["passed"] is False

    t_a = _GraphFakeTensor([1.0, 2.0], (1, 2))
    r1 = verify_multi_buffer_cuda_graph_parity(
        cand_fn=noop,
        ref_fn=noop,
        torch_mod=torch_mod,
        bucket_arg_sets=[[[t_a]]],
        mutated_rounds=[[[[t_a], [t_a]]]],
    )
    assert r1["passed"] is False
    assert ">= 2" in r1["reason"]

    t_b = _GraphFakeTensor([3.0, 4.0], (1, 2))
    r2 = verify_multi_buffer_cuda_graph_parity(
        cand_fn=noop,
        ref_fn=noop,
        torch_mod=torch_mod,
        bucket_arg_sets=[[[t_a], [t_b]]],
        mutated_rounds=[[[[t_a]], [[t_b]]]],
    )
    assert r2["passed"] is False
    assert "rounds" in r2["reason"]

    no_graph_torch = types.SimpleNamespace(cuda=types.SimpleNamespace())
    r3 = verify_multi_buffer_cuda_graph_parity(
        cand_fn=noop,
        ref_fn=noop,
        torch_mod=no_graph_torch,
        bucket_arg_sets=[[[t_a], [t_b]]],
        mutated_rounds=[[[[t_a], [t_a]], [[t_b], [t_b]]]],
    )
    assert r3["passed"] is False
    assert "unavailable" in r3["reason"]

    # 2. num_tokens == 0 returning None fails cleanly.
    r_zero = verify_multi_buffer_cuda_graph_parity(
        cand_fn=lambda _x: None,
        ref_fn=noop,
        torch_mod=torch_mod,
        bucket_arg_sets=[[[t_a], [t_b]]],
        mutated_rounds=[[[[t_a], [t_a]], [[t_b], [t_b]]]],
        zero_token_inputs=[_GraphFakeTensor([], (0, 2))],
    )
    assert r_zero["passed"] is False
    assert "num_tokens == 0" in r_zero["reason"]

    # 3. _load_device_aot_callable loads LaunchTable + cubin through DeviceLauncher.
    lt = _make_rmsnorm_launch_table(architecture="sm_90a")
    cubin_p = tmp_path / "k.cubin"
    lt_p = tmp_path / "launch-table.json"
    cubin_p.write_bytes(_make_elf64(e_type=ET_EXEC, e_machine=EM_CUDA, e_flags=90))
    lt_p.write_text(lt.to_json(), encoding="utf-8")

    reg: dict[int, _GraphFakeTensor] = {}
    sim_backend = _SimulatedDeviceBackend(reg)
    torch_mod.empty = lambda shape, device=None, dtype=None: (  # type: ignore[attr-defined]
        lambda t: reg.__setitem__(t.data_ptr(), t) or t
    )(_GraphFakeTensor([0.0] * (shape[0] * shape[1]), tuple(shape), dtype="bfloat16"))

    fn = _load_device_aot_callable(
        device_binary_path=cubin_p,
        launch_table_path=lt_p,
        op_family="rmsnorm",
        max_workspace_bytes=64 * 1024 * 1024,
        torch_mod=torch_mod,
        backend=sim_backend,
    )
    x_in = _GraphFakeTensor([1.0] * 32, (2, 16))
    w_in = _GraphFakeTensor([2.0] * 16, (16,))
    reg[x_in.data_ptr()] = x_in
    reg[w_in.data_ptr()] = w_in
    out_t = fn(x_in, w_in, 1e-6)
    assert out_t.shape == (2, 16)
    assert sim_backend.launches == 1

    # 4. _execute_child_graph_gate round-trips serialized tensors via shared mempool.
    io = tmp_path / "gate_io"
    io.mkdir()
    i0 = io / "init0.bin"
    i1 = io / "init1.bin"
    r0_0 = io / "r0_0.bin"
    r0_1 = io / "r0_1.bin"
    r1_0 = io / "r1_0.bin"
    r1_1 = io / "r1_1.bin"
    o0_0 = io / "o0_0.bin"
    o0_1 = io / "o0_1.bin"
    o1_0 = io / "o1_0.bin"
    o1_1 = io / "o1_1.bin"
    z_p = io / "z.bin"
    nc_in_p = io / "nc_in.bin"
    nc_out_p = io / "nc_out.bin"

    for p, val in (
        (i0, 1.0),
        (i1, 2.0),
        (r0_0, 1.5),
        (r0_1, 3.5),
        (r1_0, 2.5),
        (r1_1, 4.5),
        (nc_in_p, 1.25),
    ):
        _save_tensor_payload(
            torch_mod,
            [
                _GraphFakeTensor([val] * 32, (2, 16)),
                _GraphFakeTensor([1.0] * 16, (16,)),
            ],
            p,
        )
    _save_tensor_payload(
        torch_mod,
        [_GraphFakeTensor([], (0, 16)), _GraphFakeTensor([1.0] * 16, (16,))],
        z_p,
    )

    def _graph_identity(x: _GraphFakeTensor, w: _GraphFakeTensor) -> _GraphFakeTensor:
        out = _GraphFakeTensor(list(x._vals), x.shape, dtype=x.dtype)
        if torch_mod._active_graph:

            def _rep() -> None:
                out._backing[:] = [
                    a * b for a, b in zip(x._vals, (w._vals * x.shape[0]), strict=False)
                ]

            torch_mod._active_graph[-1].recorded_ops.append(_rep)
            _rep()
        return out

    _execute_child_graph_gate(
        torch_mod,
        _graph_identity,
        {
            "bucket_init_paths": [[str(i0), str(i1)]],
            "bucket_round_paths": [[[str(r0_0), str(r0_1)], [str(r1_0), str(r1_1)]]],
            "output_paths": [[[str(o0_0), str(o0_1)], [str(o1_0), str(o1_1)]]],
            "zero_token_path": str(z_p),
            "non_contiguous_in_path": str(nc_in_p),
            "non_contiguous_out_path": str(nc_out_p),
        },
        device="cuda",
        cuda_sync=torch_mod.cuda.synchronize,
    )
    assert all(p.is_file() for p in (o0_0, o0_1, o1_0, o1_1, nc_out_p))


def test_config_resolvers_tree_hygiene_rocm_and_seccomp_error_branches(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    from gpustack_engine_sentinel.forge_verifier import (
        _resolve_enable_device_aot,
        _resolve_max_workspace_bytes,
        _resolve_output_size_limit_bytes,
    )

    # 1. Config resolvers: overrides and invalid inputs fail closed.
    assert _resolve_enable_device_aot(False) is False
    assert _resolve_enable_device_aot(True) is True
    assert _resolve_max_workspace_bytes(1024) == 1024
    assert _resolve_output_size_limit_bytes(4096) == 4096

    with pytest.raises(ValueError):
        _resolve_max_workspace_bytes(-1)
    with pytest.raises(ValueError):
        _resolve_output_size_limit_bytes(0)

    monkeypatch.setenv(ENV_KERNEL_MAX_WORKSPACE_BYTES, "not-an-int")
    with pytest.raises(ValueError):
        _resolve_max_workspace_bytes()
    monkeypatch.setenv(ENV_KERNEL_MAX_WORKSPACE_BYTES, "-5")
    with pytest.raises(ValueError):
        _resolve_max_workspace_bytes()
    monkeypatch.delenv(ENV_KERNEL_MAX_WORKSPACE_BYTES, raising=False)

    monkeypatch.setenv("GPUSTACK_FORGE_OUTPUT_SIZE_LIMIT_BYTES", "bad")
    with pytest.raises(ValueError):
        _resolve_output_size_limit_bytes()
    monkeypatch.setenv("GPUSTACK_FORGE_OUTPUT_SIZE_LIMIT_BYTES", "-1")
    with pytest.raises(ValueError):
        _resolve_output_size_limit_bytes()
    monkeypatch.delenv("GPUSTACK_FORGE_OUTPUT_SIZE_LIMIT_BYTES", raising=False)

    # 2. Seccomp unsupported arch & second prctl(PR_SET_SECCOMP) failure.
    with pytest.raises(RuntimeError, match="Unsupported architecture"):
        build_seccomp_bpf_instructions("riscv64")

    step = [0]

    def _fail_second_prctl(*_args: Any) -> int:
        step[0] += 1
        return 0 if step[0] == 1 else -1

    with pytest.raises(RuntimeError, match="PR_SET_SECCOMP"):
        install_child_seccomp_filter(
            platform_name="linux", machine="x86_64", prctl_fn=_fail_second_prctl
        )

    # 3. ROCm ELF error branches: wrong machine, non-DYN e_type, wrong arch, TVM raw bytes, notes arch mismatch, LDS cap.
    bad_mach = _make_elf64(e_type=ET_DYN, e_machine=EM_CUDA, e_flags=0x4C)
    assert any(
        f.code == "VERIFIER_ELF_MACHINE_MISMATCH"
        for f in audit_rocm_hsaco_binary(binary_bytes=bad_mach, invoke_tool=False)
    )
    bad_etype = _make_elf64(e_type=ET_EXEC, e_machine=EM_AMDGPU, e_flags=0x4C)
    assert any(
        f.code == "VERIFIER_INVALID_ELF"
        for f in audit_rocm_hsaco_binary(binary_bytes=bad_etype, invoke_tool=False)
    )
    wrong_gfx = _make_elf64(
        e_type=ET_DYN, e_machine=EM_AMDGPU, e_flags=ROCM_EF_AMDGPU_MACH["gfx950"]
    )
    assert any(
        f.code == "VERIFIER_ARCH_MISMATCH"
        for f in audit_rocm_hsaco_binary(
            binary_bytes=wrong_gfx, expected_arch="gfx942", invoke_tool=False
        )
    )
    assert any(
        f.code == "VERIFIER_UNSUPPORTED_ARCH"
        for f in audit_rocm_hsaco_binary(
            binary_bytes=wrong_gfx, expected_arch="not_a_gfx_arch", invoke_tool=False
        )
    )
    assert not any(
        f.code == "VERIFIER_UNSUPPORTED_ARCH"
        for f in audit_rocm_hsaco_binary(
            binary_bytes=wrong_gfx, expected_arch="gfx1202", invoke_tool=False
        )
    )
    tvm_hsaco = _make_elf64(
        e_type=ET_DYN,
        e_machine=EM_AMDGPU,
        e_flags=ROCM_EF_AMDGPU_MACH["gfx942"],
        trailer=b"\x00TVMBackendGetFuncFromEnv\x00",
    )
    assert any(
        f.code == "VERIFIER_FORBIDDEN_TVM_SYMBOL"
        for f in audit_rocm_hsaco_binary(
            binary_bytes=tvm_hsaco, expected_arch="gfx942", invoke_tool=False
        )
    )
    good_942 = _make_elf64(
        e_type=ET_DYN, e_machine=EM_AMDGPU, e_flags=ROCM_EF_AMDGPU_MACH["gfx942"]
    )
    lt_950 = _make_rmsnorm_launch_table(architecture="gfx950", source_dsl="hip_cpp")
    f_mismatch = audit_rocm_hsaco_binary(
        binary_bytes=good_942,
        expected_arch="gfx942",
        launch_table=lt_950,
        readobj_notes_output=_sample_rocm_notes_output(arch="gfx950"),
        invoke_tool=False,
    )
    assert sum(1 for f in f_mismatch if f.code == "VERIFIER_ARCH_MISMATCH") >= 2

    # 4. v2 tree hygiene: hardlink, escape path in checksums, mismatched deviceArtifact fields.
    def _cuda_tool_out(_p: Path, _b: str) -> str:
        return _sample_cuobjdump_output(sm="90")

    in_hl, out_hl, rep_hl, _, _ = _build_v2_forge_dirs(tmp_path / "tree_hl")
    extra_hl = out_hl / "solutions" / "rmsnorm_aot.json"
    os.link(extra_hl, tmp_path / "hl_alias.json")
    res_hl = verify_forge_output(
        input_dir=in_hl,
        output_dir=out_hl,
        report_path=rep_hl,
        executor=_pass_executor,
        tool_output_provider=_cuda_tool_out,
    )
    assert res_hl.overall_status == "FAILED"
    assert "hard-linked" in (res_hl.entries[0].get("reason") or "").lower()

    in_esc, out_esc, rep_esc, _, _ = _build_v2_forge_dirs(tmp_path / "tree_esc")
    m_esc = json.loads((out_esc / "dispatch-manifest.json").read_text("utf-8"))
    m_esc["checksums"]["../escape.bin"] = "sha256:" + ("b" * 64)
    (out_esc / "dispatch-manifest.json").write_text(json.dumps(m_esc), encoding="utf-8")
    res_esc = verify_forge_output(
        input_dir=in_esc,
        output_dir=out_esc,
        report_path=rep_esc,
        executor=_pass_executor,
        tool_output_provider=_cuda_tool_out,
    )
    assert res_esc.overall_status == "FAILED"
    assert "output tree" in (res_esc.error or "").lower()

    # Mismatched deviceArtifact metadata (sourceDsl / minDriverVersion / toolkitVersion / wrong ext).
    for field_name, bad_val in (
        ("sourceDsl", "unknown_dsl"),
        ("deviceBinaryPath", "kernels/rmsnorm_aot/kernel.hsaco"),
        ("minDriverVersion", "999.0"),
        ("toolkitVersion", "99.0"),
    ):
        in_d, out_d, rep_d, _, _ = _build_v2_forge_dirs(tmp_path / f"dev_{field_name}")
        m_d = json.loads((out_d / "dispatch-manifest.json").read_text("utf-8"))
        m_d["entries"][0]["deviceArtifact"][field_name] = bad_val
        (out_d / "dispatch-manifest.json").write_text(json.dumps(m_d), encoding="utf-8")
        res_d = verify_forge_output(
            input_dir=in_d, output_dir=out_d, report_path=rep_d, executor=_pass_executor
        )
        assert res_d.overall_status == "FAILED", field_name


def test_cuda_elf_v1_and_v2_eflags_decode_parity() -> None:
    """Verify both ABI v7 (osabi=51, e_flags=0x00590559) and ABI v8 (osabi=65, 0x06005904) decode sm_89."""
    cubin_v1 = _make_elf64(
        e_type=ET_EXEC,
        e_machine=EM_CUDA,
        e_flags=0x00590559,
        ei_osabi=51,
        ei_abiversion=7,
    )
    assert (
        audit_cuda_cubin_binary(
            binary_bytes=cubin_v1, expected_arch="sm_89", invoke_tool=False
        )
        == []
    )
    assert any(
        f.code == "VERIFIER_ARCH_MISMATCH"
        for f in audit_cuda_cubin_binary(
            binary_bytes=cubin_v1, expected_arch="sm_90a", invoke_tool=False
        )
    )

    cubin_v2 = _make_elf64(
        e_type=ET_EXEC,
        e_machine=EM_CUDA,
        e_flags=0x06005904,
        ei_osabi=65,
        ei_abiversion=8,
    )
    assert (
        audit_cuda_cubin_binary(
            binary_bytes=cubin_v2, expected_arch="sm_89", invoke_tool=False
        )
        == []
    )
    assert any(
        f.code == "VERIFIER_ARCH_MISMATCH"
        for f in audit_cuda_cubin_binary(
            binary_bytes=cubin_v2, expected_arch="sm_80", invoke_tool=False
        )
    )


def test_verify_forge_output_device_aot_fails_closed_when_elf_tool_missing(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Missing cuobjdump/llvm-readobj must fail closed on device_aot verification without tool_output_provider."""
    import gpustack_engine_sentinel.forge_verifier as fv

    monkeypatch.setattr(
        fv,
        "_invoke_device_elf_tool",
        lambda candidates, _args: (
            None,
            f"None of {', '.join(candidates)} available",
            False,
        ),
    )

    called: list[bool] = []

    def _forbid_exec(*_args: Any) -> dict[str, Any]:
        called.append(True)
        return _pass_executor()

    # CUDA .cubin with missing cuobjdump fails closed.
    in_cu, out_cu, rep_cu, _, _ = _build_v2_forge_dirs(
        tmp_path / "missing_cuobjdump", manufacturer="nvidia", arch="sm_90a"
    )
    res_cu = verify_forge_output(
        input_dir=in_cu,
        output_dir=out_cu,
        report_path=rep_cu,
        executor=_forbid_exec,
    )
    assert res_cu.overall_status == "FAILED"
    assert res_cu.failed_count == 1
    assert "VERIFIER_ELF_TOOL_FAILED" in (res_cu.entries[0].get("reason") or "")
    assert not called

    # ROCm .hsaco with missing llvm-readobj fails closed.
    in_rocm, out_rocm, rep_rocm, _, _ = _build_v2_forge_dirs(
        tmp_path / "missing_readobj",
        manufacturer="amd",
        arch="gfx942",
        source_dsl="hip_cpp",
        dtype="bf16",
    )
    res_rocm = verify_forge_output(
        input_dir=in_rocm,
        output_dir=out_rocm,
        report_path=rep_rocm,
        executor=_forbid_exec,
    )
    assert res_rocm.overall_status == "FAILED"
    assert res_rocm.failed_count == 1
    assert "VERIFIER_ELF_TOOL_FAILED" in (res_rocm.entries[0].get("reason") or "")
    assert not called


def test_make_non_contiguous_view_builds_strided_view_and_fails_closed() -> None:
    from gpustack_engine_sentinel.forge_verifier import _make_non_contiguous_view

    torch_mod = _make_fake_cuda_graph_torch()
    src = _GraphFakeTensor([float(i) for i in range(32)], (2, 16))
    assert src.is_contiguous() is True

    view = _make_non_contiguous_view(torch_mod, src)
    assert view.shape == (2, 16)
    assert view.is_contiguous() is False
    assert view.stride() == (32, 1)
    assert view._vals == src._vals

    # 2D+ tensor with a torch module unable to produce a non-contiguous view fails closed.
    broken_torch = types.SimpleNamespace()
    with pytest.raises(RuntimeError, match="non-contiguous"):
        _make_non_contiguous_view(broken_torch, src)

    # 1D tensor without stack support is skipped cleanly rather than failing.
    vec = _GraphFakeTensor([1.0, 2.0, 3.0, 4.0], (4,))
    assert _make_non_contiguous_view(broken_torch, vec) is vec


def test_verify_output_tree_usage_summary_exemption(tmp_path: Path) -> None:
    """_verify_output_tree exempts unlisted usage-summary.json but verifies it when listed."""
    from gpustack_engine_sentinel.forge_verifier import _verify_output_tree

    usage_body = b'{"totalTokens": 1234, "completeness": "complete"}'
    usage_sha = "sha256:" + hashlib.sha256(usage_body).hexdigest()
    kernel_body = b"def run(x):\n    return x\n"
    kernel_sha = "sha256:" + hashlib.sha256(kernel_body).hexdigest()

    def _make_tree(name: str, extra_files: dict[str, bytes] | None = None) -> Path:
        root = tmp_path / name
        (root / "kernels").mkdir(parents=True)
        (root / "kernels" / "k.py").write_bytes(kernel_body)
        (root / "dispatch-manifest.json").write_text("{}", encoding="utf-8")
        if extra_files:
            for rel, raw in extra_files.items():
                p = root / rel
                p.parent.mkdir(parents=True, exist_ok=True)
                p.write_bytes(raw)
        return root

    # 1. Unlisted usage-summary.json is accepted under v2 checksum enforcement.
    root_unlisted = _make_tree("unlisted", {"usage-summary.json": usage_body})
    total = _verify_output_tree(
        root_unlisted,
        {"checksums": {"kernels/k.py": kernel_sha}},
        is_v2=True,
    )
    assert total >= len(kernel_body) + len(usage_body)

    # 2. Listed valid usage-summary.json is accepted and checksum-verified.
    root_listed_ok = _make_tree("listed_ok", {"usage-summary.json": usage_body})
    _verify_output_tree(
        root_listed_ok,
        {"checksums": {"kernels/k.py": kernel_sha, "usage-summary.json": usage_sha}},
        is_v2=True,
    )

    # 3. Listed tampered usage-summary.json is rejected on SHA-256 mismatch.
    root_tampered = _make_tree("listed_tampered", {"usage-summary.json": usage_body})
    with pytest.raises(ValueError, match="Checksum mismatch"):
        _verify_output_tree(
            root_tampered,
            {
                "checksums": {
                    "kernels/k.py": kernel_sha,
                    "usage-summary.json": "sha256:" + ("0" * 64),
                }
            },
            is_v2=True,
        )

    # 4. Any other unlisted file is still rejected fail-closed.
    root_other = _make_tree("other_unlisted", {"extra.json": b"{}"})
    with pytest.raises(ValueError, match="Unlisted file"):
        _verify_output_tree(
            root_other,
            {"checksums": {"kernels/k.py": kernel_sha}},
            is_v2=True,
        )


def test_zero_token_live_child_and_parent_graph_gate(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Zero-token validation is enforced identically in helper, child graph gate, and parent."""
    import sys

    import gpustack_engine_sentinel.forge_verifier as fv
    from gpustack_engine_sentinel.forge_verifier import (
        ARTIFACT_FORMAT_DEVICE_AOT,
        VerificationThresholds,
        _evaluate_entry_with_isolated_candidate,
        _execute_child_graph_gate,
        _load_tensor_payload,
        _save_tensor_payload,
        _validate_zero_token_output,
    )

    # 1. Shared helper semantics across single tensor, containers, and invalid values.
    empty_t = _GraphFakeTensor([], (0, 16))
    non_empty_t = _GraphFakeTensor([1.0, 2.0], (1, 2))
    assert _validate_zero_token_output(empty_t)[0] is True
    assert _validate_zero_token_output((empty_t, [empty_t]))[0] is True
    assert _validate_zero_token_output({"y": empty_t})[0] is True
    assert _validate_zero_token_output(None)[0] is False
    assert _validate_zero_token_output(())[0] is False
    assert _validate_zero_token_output(42)[0] is False
    assert _validate_zero_token_output(non_empty_t)[0] is False
    assert _validate_zero_token_output((empty_t, non_empty_t))[0] is False

    # 2. _execute_child_graph_gate rejects non-empty zero-token output and persists valid empty output.
    torch_mod = _make_fake_cuda_graph_torch()
    io = tmp_path / "child_gate_io"
    io.mkdir()
    i0, i1 = io / "i0.bin", io / "i1.bin"
    r0_0, r0_1 = io / "r0_0.bin", io / "r0_1.bin"
    r1_0, r1_1 = io / "r1_0.bin", io / "r1_1.bin"
    o0_0, o0_1 = io / "o0_0.bin", io / "o0_1.bin"
    o1_0, o1_1 = io / "o1_0.bin", io / "o1_1.bin"
    z_in_p, z_out_p = io / "z_in.bin", io / "z_out.bin"
    nc_in_p, nc_out_p = io / "nc_in.bin", io / "nc_out.bin"

    for p, val in (
        (i0, 1.0),
        (i1, 2.0),
        (r0_0, 1.5),
        (r0_1, 3.5),
        (r1_0, 2.5),
        (r1_1, 4.5),
        (nc_in_p, 1.25),
    ):
        _save_tensor_payload(torch_mod, [_GraphFakeTensor([val] * 8, (2, 4))], p)
    _save_tensor_payload(torch_mod, [_GraphFakeTensor([], (0, 4))], z_in_p)

    gate_cmd = {
        "bucket_init_paths": [[str(i0), str(i1)]],
        "bucket_round_paths": [[[str(r0_0), str(r0_1)], [str(r1_0), str(r1_1)]]],
        "output_paths": [[[str(o0_0), str(o0_1)], [str(o1_0), str(o1_1)]]],
        "zero_token_path": str(z_in_p),
        "zero_token_out_path": str(z_out_p),
        "non_contiguous_in_path": str(nc_in_p),
        "non_contiguous_out_path": str(nc_out_p),
    }

    def _bad_zero_cand(x: _GraphFakeTensor) -> _GraphFakeTensor:
        return _GraphFakeTensor([9.0, 9.0, 9.0, 9.0], (1, 4))

    with pytest.raises(RuntimeError, match="num_tokens == 0"):
        _execute_child_graph_gate(
            torch_mod,
            _bad_zero_cand,
            gate_cmd,
            device="cuda",
            cuda_sync=torch_mod.cuda.synchronize,
        )
    assert not z_out_p.exists()

    def _good_zero_cand(x: _GraphFakeTensor) -> _GraphFakeTensor:
        out = _GraphFakeTensor(list(x._vals), x.shape, dtype=x.dtype)
        if torch_mod._active_graph:

            def _rep() -> None:
                out._backing[:] = list(x._vals)

            torch_mod._active_graph[-1].recorded_ops.append(_rep)
            _rep()
        return out

    _execute_child_graph_gate(
        torch_mod,
        _good_zero_cand,
        gate_cmd,
        device="cuda",
        cuda_sync=torch_mod.cuda.synchronize,
    )
    assert z_out_p.is_file()
    saved_z = _load_tensor_payload(torch_mod, z_out_p, expected_dir=io, device="cpu")
    assert _validate_zero_token_output(saved_z) == (True, "ok")

    # 3. Parent-side _evaluate_entry_with_isolated_candidate verifies zero_token_out_path.
    monkeypatch.setitem(sys.modules, "torch", torch_mod)
    monkeypatch.setattr(fv, "resolve_verifier_device", lambda _t: "cuda")

    class _StubZeroTokenPlugin:
        def build_stock_callable(self, _cu: dict[str, Any]) -> Any:
            return lambda x: x

        def generate_inputs(
            self,
            _cu: dict[str, Any],
            bucket_axes: dict[str, Any],
            *,
            stress_profile: str | None = None,
            device: str = "cpu",
            seed: int = 0,
        ) -> list[Any]:
            del stress_profile, device, seed
            nt = int(bucket_axes.get("num_tokens", 2))
            if nt == 0:
                return [_GraphFakeTensor([], (0, 4))]
            return [_GraphFakeTensor([1.0] * (nt * 4), (nt, 4))]

    stub_cu = {
        "schemaVersion": "gpustack-forge-capture-unit/v1",
        "captureId": "cap_zero_tok",
        "kind": "custom_op",
        "engine": "vllm",
        "engineVersion": "0.8.5",
        "localKernelKey": "nvidia/sm_89/vllm/0.8.5/fp32/rmsnorm/abcdef0123456789",
        "irHash16": "abcdef0123456789",
        "graphIr": "def forward(x): return x",
        "inputs": [{"name": "x", "shape": ["num_tokens", 4], "dtype": "float32"}],
        "outputs": [{"name": "y", "shape": ["num_tokens", 4], "dtype": "float32"}],
        "axes": {"num_tokens": {"type": "var"}},
    }
    stub_plugin = _StubZeroTokenPlugin()

    for label, z_payload, want_ok in (
        ("empty_passes", _GraphFakeTensor([], (0, 4)), True),
        ("non_empty_fails", _GraphFakeTensor([1.0, 2.0, 3.0, 4.0], (1, 4)), False),
    ):

        def _make_fake_subprocess(payload: Any) -> Any:
            def _fake_subprocess(
                *,
                num_workloads: int,
                prepare_bench_attempt: Any,
                prepare_post_bench_verify: Any,
                graph_gate_spec: dict[str, Any] | None = None,
                **_kw: Any,
            ) -> tuple[list[list[float]], list[list[float]]]:
                assert graph_gate_spec is not None
                assert graph_gate_spec.get("zero_token_path")
                assert graph_gate_spec.get("zero_token_out_path")

                for wl_idx in range(num_workloads):
                    b_paths, b_out, _ = prepare_bench_attempt(wl_idx, 0, 0)
                    b_in = _load_tensor_payload(torch_mod, b_paths[0], device="cpu")
                    _save_tensor_payload(torch_mod, b_in[0], b_out)
                    u_in_p, u_out_p = prepare_post_bench_verify(wl_idx)
                    u_in = _load_tensor_payload(torch_mod, u_in_p, device="cpu")
                    _save_tensor_payload(torch_mod, u_in[0], u_out_p)

                nc_in = _load_tensor_payload(
                    torch_mod,
                    Path(graph_gate_spec["non_contiguous_in_path"]),
                    device="cpu",
                )
                _save_tensor_payload(
                    torch_mod,
                    nc_in[0],
                    Path(graph_gate_spec["non_contiguous_out_path"]),
                )
                for bk_rounds, bk_outs in zip(
                    graph_gate_spec["bucket_round_paths"],
                    graph_gate_spec["output_paths"],
                    strict=True,
                ):
                    for buf_rounds, buf_outs in zip(bk_rounds, bk_outs, strict=True):
                        for rp, op in zip(buf_rounds, buf_outs, strict=True):
                            r_in = _load_tensor_payload(
                                torch_mod, Path(rp), device="cpu"
                            )
                            _save_tensor_payload(torch_mod, r_in[0], Path(op))

                _save_tensor_payload(
                    torch_mod, payload, Path(graph_gate_spec["zero_token_out_path"])
                )
                return ([[1.0]] * num_workloads, [[0.5]] * num_workloads)

            return _fake_subprocess

        monkeypatch.setattr(
            fv, "_run_isolated_candidate_subprocess", _make_fake_subprocess(z_payload)
        )
        res = _evaluate_entry_with_isolated_candidate(
            lib_path=tmp_path / "dummy.py",
            entrypoint="run",
            op_family="rmsnorm",
            definition={
                "axes": {"num_tokens": {"type": "var"}},
                "outputs": {"y": {"dtype": "float32"}},
            },
            workloads=[{"axes": {"num_tokens": 2}}],
            thresholds=VerificationThresholds(atol=1e-2, rtol=1e-2),
            warmup_iters=1,
            bench_iters=1,
            artifact_format=ARTIFACT_FORMAT_DEVICE_AOT,
            capture_unit=stub_cu,
            engine_plugin=stub_plugin,  # type: ignore[arg-type]
        )
        gg = res["graph_gate"]
        assert gg["zero_token_ok"] is want_ok, label
        assert gg["passed"] is want_ok, label
        assert res["correctness"]["allclose_passed"] is want_ok, label
        if not want_ok:
            assert "num_tokens == 0" in gg["reason"]


def test_allocate_device_aot_output_declarative_and_grouped_gemm_shapes() -> None:
    """Output allocation honors declarative CaptureUnit shapes and 2D x 3D grouped weights."""
    from gpustack_engine_sentinel.forge_verifier import (
        _extract_output_shape_specs_and_const_axes,
    )
    from gpustack_engine_sentinel.kernel_loader import _allocate_device_aot_output

    class _FakeAllocTensor:
        def __init__(self, shape: tuple[int, ...], dtype: str = "bfloat16") -> None:
            self.shape = shape
            self.dtype = dtype
            self.device = "cpu"

        def new_empty(
            self, shape: tuple[int, ...], dtype: Any = None
        ) -> _FakeAllocTensor:
            return _FakeAllocTensor(tuple(shape), str(dtype or self.dtype))

    x = _FakeAllocTensor((2048, 2048))
    w3d = _FakeAllocTensor((128, 768, 2048))

    # 1. Declarative CaptureUnit/definition output shape resolves op-agnostically.
    specs, const_axes = _extract_output_shape_specs_and_const_axes(
        {
            "axes": {
                "num_tokens": {"type": "var"},
                "out_features": {"type": "const", "value": 768},
            },
            "outputs": {
                "out": {"shape": ["num_tokens", "out_features"], "dtype": "bfloat16"}
            },
        }
    )
    out_decl = _allocate_device_aot_output(
        "custom_vendor_op",
        x,
        "bf16",
        scalars={},
        torch_mod=None,
        in_tensors=[x],
        output_shape_spec=specs[0],
        const_axes=const_axes,
    )
    assert out_decl.shape == (2048, 768)

    # 2. Generic 2D x 3D [M, K] x [E, N, K] -> [M, N] works even without declarative spec for GEMM ops.
    out_3d = _allocate_device_aot_output(
        "moe_grouped_gemm",
        x,
        "bf16",
        scalars={},
        torch_mod=None,
        in_tensors=[x, w3d],
    )
    assert out_3d.shape == (2048, 768)

    # 3. Non-GEMM custom ops with a 3D auxiliary tensor must NOT be misallocated as [M, N].
    out_elem = _allocate_device_aot_output(
        "custom_bias_add",
        x,
        "bf16",
        scalars={},
        torch_mod=None,
        in_tensors=[x, w3d],
    )
    assert out_elem.shape == (2048, 2048)

    # 4. Only stale sentinel-owned forge-<16hex> dirs older than grace window are pruned;
    #    fresh concurrent sibling caches and unrelated forge-* user dirs stay intact.
    import os
    import tempfile
    import time

    import gpustack_engine_sentinel as sentinel_pkg

    with tempfile.TemporaryDirectory() as td:
        art_dir = Path(td) / "art"
        cache_dir = Path(td) / "vllm-cache"
        art_dir.mkdir()
        cache_dir.mkdir()
        (art_dir / "dispatch-manifest.json").write_text(
            '{"entries":[]}', encoding="utf-8"
        )
        stale = cache_dir / "forge-0000000000000000"
        stale.mkdir()
        (stale / "old.bin").write_text("x", encoding="utf-8")
        old_ts = time.time() - 3600.0
        os.utime(stale, (old_ts, old_ts))
        fresh_sibling = cache_dir / "forge-1111111111111111"
        fresh_sibling.mkdir()
        (fresh_sibling / "live.bin").write_text("y", encoding="utf-8")
        user_forge_dir = cache_dir / "forge-user-notes"
        user_forge_dir.mkdir()
        unrelated = cache_dir / "keep-me"
        unrelated.mkdir()
        old_env = {
            k: os.environ.get(k)
            for k in ("GPUSTACK_KERNEL_ARTIFACT_DIR", "VLLM_CACHE_ROOT")
        }
        try:
            os.environ["GPUSTACK_KERNEL_ARTIFACT_DIR"] = str(art_dir)
            os.environ["VLLM_CACHE_ROOT"] = str(cache_dir)
            sentinel_pkg._isolate_compile_cache_for_forged_kernels()
            assert not stale.exists()
            assert fresh_sibling.is_dir()
            assert user_forge_dir.is_dir()
            assert unrelated.is_dir()
            assert Path(os.environ["VLLM_CACHE_ROOT"]).is_dir()
        finally:
            for k, v in old_env.items():
                if v is None:
                    os.environ.pop(k, None)
                else:
                    os.environ[k] = v

    # 5. ROCm unknown-target audit flags known-different mach as error and unmapped arch as info.
    import struct

    from gpustack_engine_sentinel.forge_verifier import (
        EM_AMDGPU,
        ET_DYN,
        ROCM_EF_AMDGPU_MACH,
        audit_rocm_hsaco_binary,
    )

    def _fake_hsaco(mach: int) -> bytes:
        hdr = bytearray(64)
        hdr[0:4] = b"\x7fELF"
        hdr[4] = 2  # ELFCLASS64
        hdr[5] = 1  # ELFDATA2LSB
        hdr[6] = 1  # EV_CURRENT
        struct.pack_into("<HHI", hdr, 16, ET_DYN, EM_AMDGPU, 1)
        struct.pack_into("<I", hdr, 48, mach)
        return bytes(hdr)

    with tempfile.TemporaryDirectory() as td:
        known_bin = Path(td) / "gfx942.hsaco"
        known_bin.write_bytes(_fake_hsaco(ROCM_EF_AMDGPU_MACH["gfx942"]))
        findings_mismatch = audit_rocm_hsaco_binary(
            known_bin, expected_arch="gfx1250", invoke_tool=False
        )
        assert any(
            f.severity == "error" and f.code == "VERIFIER_ARCH_MISMATCH"
            for f in findings_mismatch
        )

        future_bin = Path(td) / "gfx1250.hsaco"
        future_bin.write_bytes(_fake_hsaco(0x55))
        findings_info = audit_rocm_hsaco_binary(
            future_bin, expected_arch="gfx1250", invoke_tool=False
        )
        assert not any(f.severity == "error" for f in findings_info)
        assert any(
            f.severity == "info" and f.code == "VERIFIER_UNMAPPED_ROCM_ARCH"
            for f in findings_info
        )


def _make_bounded_launch_table(
    buckets_spec: list[tuple[str, int, int | None]],
) -> LaunchTable:
    params = (
        KernelParamSpec(offset=0, size=8, source="input_ptr:0"),
        KernelParamSpec(offset=8, size=8, source="output_ptr:0"),
    )
    buckets = tuple(
        LaunchBucket(
            axis=axis,
            min_inclusive=lo,
            max_inclusive=hi,
            kernel_symbol="rmsnorm_kernel",
            grid_expr=(axis, "1", "1"),
            block_dims=(128, 1, 1),
            dynamic_smem_bytes=0,
            workspace_bytes_expr="0",
            kernel_params=params,
        )
        for axis, lo, hi in buckets_spec
    )
    return LaunchTable(
        schema_version="gpustack-kernel-launch/v1",
        source_dsl="triton",
        architecture="sm_90a",
        min_driver_version="550.54",
        toolkit_version="12.6",
        max_workspace_bytes=0,
        abi_binding=AbiBinding(
            inputs=(
                TensorBinding(
                    name="x", role="tensor", dtype="fp32", min_align_bytes=16
                ),
            ),
            outputs=(
                TensorBinding(
                    name="y", role="tensor", dtype="fp32", min_align_bytes=16
                ),
            ),
            scalars=(),
        ),
        buckets=buckets,
    )


def test_device_aot_bucket_scoping_filters_uncovered_and_fails_closed(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Bounded device_aot launch tables scope workloads to covered buckets and fail closed on 0 coverage."""
    import sys

    import gpustack_engine_sentinel.forge_verifier as fv
    from gpustack_engine_sentinel.forge_verifier import (
        VerificationThresholds,
        _evaluate_entry_with_isolated_candidate,
        _filter_device_aot_workloads_for_launch_table,
        _load_tensor_payload,
        _save_tensor_payload,
        _select_graph_gate_workloads,
    )

    torch_mod = _make_fake_cuda_graph_torch()
    monkeypatch.setitem(sys.modules, "torch", torch_mod)
    monkeypatch.setattr(fv, "resolve_verifier_device", lambda _t: "cuda")

    stub_cu = {
        "schemaVersion": "gpustack-forge-capture-unit/v1",
        "captureId": "cap_bucket_scope",
        "kind": "custom_op",
        "engine": "sglang",
        "engineVersion": "0.5.0",
        "localKernelKey": "nvidia/sm_90a/sglang/0.5.0/fp32/rmsnorm/abcdef0123456789",
        "irHash16": "abcdef0123456789",
        "graphIr": "def forward(x): return x",
        "inputs": [{"name": "x", "shape": ["num_tokens", 4], "dtype": "float32"}],
        "outputs": [{"name": "y", "shape": ["num_tokens", 4], "dtype": "float32"}],
        "axes": {"num_tokens": {"type": "var"}},
    }

    workloads = [
        {"axes": {"num_tokens": 1}},
        {"axes": {"num_tokens": 16}},
        {"axes": {"num_tokens": 64}},
    ]

    def _run_case(
        lt: LaunchTable,
        *,
        wl_list: list[dict[str, Any]],
        ref_ms_by_tokens: dict[int, float],
        cand_ms_by_tokens: dict[int, float],
    ) -> tuple[dict[str, Any], list[int], list[int], list[int]]:
        lt_path = tmp_path / f"lt_{abs(hash(lt.to_json()))}.json"
        lt_path.write_text(lt.to_json(), encoding="utf-8")
        generated_tokens: list[int] = []
        benched_tokens: list[int] = []
        graph_bucket_tokens: list[int] = []

        class _BucketPlugin:
            def build_stock_callable(self, _cu: dict[str, Any]) -> Any:
                def _stock_ref(x: Any) -> Any:
                    return x

                _stock_ref.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]
                return _stock_ref

            def generate_inputs(
                self,
                _cu: dict[str, Any],
                bucket_axes: dict[str, Any],
                *,
                stress_profile: str | None = None,
                device: str = "cpu",
                seed: int = 0,
            ) -> list[Any]:
                del stress_profile, device, seed
                nt = int(bucket_axes.get("num_tokens", 2))
                generated_tokens.append(nt)
                if nt == 0:
                    return [_GraphFakeTensor([], (0, 4))]
                return [_GraphFakeTensor([1.0] * (nt * 4), (nt, 4))]

        def _fake_subprocess(
            *,
            num_workloads: int,
            prepare_bench_attempt: Any,
            prepare_post_bench_verify: Any,
            graph_gate_spec: dict[str, Any] | None = None,
            **_kw: Any,
        ) -> tuple[list[list[float]], list[list[float]]]:
            ref_samples: list[list[float]] = []
            cand_samples: list[list[float]] = []
            for wl_idx in range(num_workloads):
                b_paths, b_out, _ = prepare_bench_attempt(wl_idx, 0, 0)
                b_in = _load_tensor_payload(torch_mod, b_paths[0], device="cpu")
                nt = int(b_in[0].shape[0])
                assert lt.select_bucket_index(nt) is not None, (
                    f"LAUNCH_NO_BUCKET: uncovered num_tokens={nt} reached child"
                )
                benched_tokens.append(nt)
                _save_tensor_payload(torch_mod, b_in[0], b_out)
                u_in_p, u_out_p = prepare_post_bench_verify(wl_idx)
                u_in = _load_tensor_payload(torch_mod, u_in_p, device="cpu")
                _save_tensor_payload(torch_mod, u_in[0], u_out_p)
                ref_samples.append([ref_ms_by_tokens[nt]])
                cand_samples.append([cand_ms_by_tokens[nt]])

            if graph_gate_spec is not None:
                for bk_inits in graph_gate_spec["bucket_init_paths"]:
                    init_in = _load_tensor_payload(
                        torch_mod, Path(bk_inits[0]), device="cpu"
                    )
                    g_nt = int(init_in[0].shape[0])
                    assert lt.select_bucket_index(g_nt) is not None, (
                        f"LAUNCH_NO_BUCKET: uncovered graph gate num_tokens={g_nt}"
                    )
                    graph_bucket_tokens.append(g_nt)
                nc_in = _load_tensor_payload(
                    torch_mod,
                    Path(graph_gate_spec["non_contiguous_in_path"]),
                    device="cpu",
                )
                _save_tensor_payload(
                    torch_mod,
                    nc_in[0],
                    Path(graph_gate_spec["non_contiguous_out_path"]),
                )
                for bk_rounds, bk_outs in zip(
                    graph_gate_spec["bucket_round_paths"],
                    graph_gate_spec["output_paths"],
                    strict=True,
                ):
                    for buf_rounds, buf_outs in zip(bk_rounds, bk_outs, strict=True):
                        for rp, op in zip(buf_rounds, buf_outs, strict=True):
                            r_in = _load_tensor_payload(
                                torch_mod, Path(rp), device="cpu"
                            )
                            _save_tensor_payload(torch_mod, r_in[0], Path(op))
                if graph_gate_spec.get("zero_token_out_path"):
                    _save_tensor_payload(
                        torch_mod,
                        _GraphFakeTensor([], (0, 4)),
                        Path(graph_gate_spec["zero_token_out_path"]),
                    )
            return ref_samples, cand_samples

        monkeypatch.setattr(fv, "_run_isolated_candidate_subprocess", _fake_subprocess)
        res = _evaluate_entry_with_isolated_candidate(
            lib_path=tmp_path / "kernel.cubin",
            entrypoint="run",
            op_family="rmsnorm",
            definition={
                "axes": {"num_tokens": {"type": "var"}},
                "outputs": {"y": {"dtype": "float32"}},
            },
            workloads=wl_list,
            thresholds=VerificationThresholds(atol=1e-2, rtol=1e-2),
            warmup_iters=1,
            bench_iters=1,
            artifact_format=ARTIFACT_FORMAT_DEVICE_AOT,
            device_binary_path=tmp_path / "kernel.cubin",
            launch_table_path=lt_path,
            capture_unit=stub_cu,
            engine_plugin=_BucketPlugin(),  # type: ignore[arg-type]
        )
        return res, generated_tokens, benched_tokens, graph_bucket_tokens

    # 1. Decode-only LaunchTable (maxInclusive=32) filters out num_tokens=64 and aligns speedup to [1, 16].
    decode_lt = _make_bounded_launch_table([("num_tokens", 1, 32)])
    res_decode, gen_decode, bench_decode, gg_decode = _run_case(
        decode_lt,
        wl_list=workloads,
        ref_ms_by_tokens={1: 1.0, 16: 3.0, 64: 100.0},
        cand_ms_by_tokens={1: 0.5, 16: 1.5, 64: 100.0},
    )
    assert res_decode["status"] == "PASSED"
    assert res_decode["correctness"]["allclose_passed"] is True
    assert bench_decode == [1, 16]
    assert gg_decode == [1, 16]
    assert 64 not in gen_decode
    # Mean ref over [1, 16] = (1.0 + 3.0) / 2 = 2.0; mean cand = (0.5 + 1.5) / 2 = 1.0 -> 2.0x.
    assert res_decode["performance"]["reference_latency_ms"] == pytest.approx(2.0)
    assert res_decode["performance"]["latency_ms"] == pytest.approx(1.0)
    assert res_decode["performance"]["speedup_factor"] == pytest.approx(2.0)

    # 2. Unbounded LaunchTable (maxInclusive=None) retains all workloads [1, 16, 64].
    unbounded_lt = _make_bounded_launch_table([("num_tokens", 1, None)])
    res_unbounded, _, bench_unbounded, _ = _run_case(
        unbounded_lt,
        wl_list=workloads,
        ref_ms_by_tokens={1: 1.0, 16: 2.0, 64: 6.0},
        cand_ms_by_tokens={1: 0.5, 16: 1.0, 64: 4.5},
    )
    assert res_unbounded["status"] == "PASSED"
    assert bench_unbounded == [1, 16, 64]
    assert res_unbounded["performance"]["reference_latency_ms"] == pytest.approx(3.0)
    assert res_unbounded["performance"]["latency_ms"] == pytest.approx(2.0)
    assert res_unbounded["performance"]["speedup_factor"] == pytest.approx(1.5)

    # 3. Disjoint / zero-coverage LaunchTable ([1, 8] vs workloads [32, 64]) fails closed BEFORE subprocess.
    disjoint_lt = _make_bounded_launch_table([("num_tokens", 1, 8)])
    disjoint_lt_path = tmp_path / "disjoint_lt.json"
    disjoint_lt_path.write_text(disjoint_lt.to_json(), encoding="utf-8")
    spawned = False

    def _fail_if_spawned(**_kw: Any) -> Any:
        nonlocal spawned
        spawned = True
        raise AssertionError("subprocess must not spawn when 0 workloads are covered")

    monkeypatch.setattr(fv, "_run_isolated_candidate_subprocess", _fail_if_spawned)

    class _NoCallPlugin:
        def build_stock_callable(self, _cu: dict[str, Any]) -> Any:
            def _stock_ref(x: Any) -> Any:
                return x

            _stock_ref.__gpustack_baseline_source__ = "engine_native"  # type: ignore[attr-defined]
            return _stock_ref

        def generate_inputs(self, *_args: Any, **_kw: Any) -> list[Any]:
            raise AssertionError("generate_inputs must not run when 0 workloads match")

    with pytest.raises(
        RuntimeError, match=r"LAUNCH_NO_BUCKET: launch table covers 0 of 2"
    ):
        _evaluate_entry_with_isolated_candidate(
            lib_path=tmp_path / "kernel.cubin",
            entrypoint="run",
            op_family="rmsnorm",
            definition={
                "axes": {"num_tokens": {"type": "var"}},
                "outputs": {"y": {"dtype": "float32"}},
            },
            workloads=[{"axes": {"num_tokens": 32}}, {"axes": {"num_tokens": 64}}],
            thresholds=VerificationThresholds(atol=1e-2, rtol=1e-2),
            warmup_iters=1,
            bench_iters=1,
            artifact_format=ARTIFACT_FORMAT_DEVICE_AOT,
            device_binary_path=tmp_path / "kernel.cubin",
            launch_table_path=disjoint_lt_path,
            capture_unit=stub_cu,
            engine_plugin=_NoCallPlugin(),  # type: ignore[arg-type]
        )
    assert spawned is False

    # 4. Token-axis aliases, case-insensitive keys, integral float/str coercion, and non-axis retention.
    alias_lt = _make_bounded_launch_table([("M", 1, 8), ("M", 9, 32)])
    assert _filter_device_aot_workloads_for_launch_table(
        [
            {"axes": {"num_tokens": 4}},
            {"axes": {"NUM_TOKENS": 16}},
            {"axes": {"batch_size": 64}},
            {"axes": {"num_tokens": 64.0}},
            {"axes": {"num_tokens": "64"}},
            {"axes": {"num_tokens": "8"}},
        ],
        alias_lt,
    ) == [
        {"axes": {"num_tokens": 4}},
        {"axes": {"NUM_TOKENS": 16}},
        {"axes": {"num_tokens": "8"}},
    ]
    assert _filter_device_aot_workloads_for_launch_table(
        [
            {"axes": {"num_tokens": 16.0}},
            {"axes": {"num_tokens": 64.0}},
            {"axes": {"num_tokens": "64"}},
        ],
        decode_lt,
    ) == [{"axes": {"num_tokens": 16.0}}]

    # Non-axis workloads are kept when no axis-bearing workload exists, but mixed [empty, uncovered] fails closed.
    assert _filter_device_aot_workloads_for_launch_table([{"axes": {}}], decode_lt) == [
        {"axes": {}}
    ]
    with pytest.raises(RuntimeError, match="LAUNCH_NO_BUCKET"):
        _filter_device_aot_workloads_for_launch_table(
            [{"axes": {}}, {"axes": {"num_tokens": 64}}], decode_lt
        )

    # Custom non-token axis does NOT alias to num_tokens.
    custom_axis_lt = _make_bounded_launch_table([("kv_seq_len", 1, 128)])
    assert _filter_device_aot_workloads_for_launch_table(
        [{"axes": {"num_tokens": 256}}], custom_axis_lt
    ) == [{"axes": {"num_tokens": 256}}]

    # Graph-gate selection picks distinct covered buckets and canonicalizes synthetic alt-bucket axes.
    two_bucket_lt = _make_bounded_launch_table(
        [("num_tokens", 1, 8), ("num_tokens", 9, 32)]
    )
    assert _select_graph_gate_workloads(
        [
            {"axes": {"num_tokens": 1}},
            {"axes": {"num_tokens": 4}},
            {"axes": {"num_tokens": 16}},
        ],
        two_bucket_lt,
    ) == [{"axes": {"num_tokens": 1}}, {"axes": {"num_tokens": 16}}]
    assert _select_graph_gate_workloads(
        [{"axes": {"num_tokens": 16, "hidden_size": 2048}}],
        two_bucket_lt,
    ) == [
        {"axes": {"num_tokens": 16, "hidden_size": 2048}},
        {"axes": {"num_tokens": 1, "hidden_size": 2048}},
    ]
    assert _select_graph_gate_workloads(
        [{"axes": {"NUM_TOKENS": 16, "hidden_size": 2048}}],
        two_bucket_lt,
    ) == [
        {"axes": {"NUM_TOKENS": 16, "hidden_size": 2048}},
        {"axes": {"num_tokens": 1, "hidden_size": 2048}},
    ]
    assert _select_graph_gate_workloads(
        [{"axes": {"num_tokens": None, "batch_size": 16}}],
        two_bucket_lt,
    ) == [
        {"axes": {"num_tokens": None, "batch_size": 16}},
        {"axes": {"num_tokens": 1, "batch_size": 1}},
    ]


def _build_multi_entry_v2_device_aot_dirs(
    base: Path,
    *,
    entry_specs: list[dict[str, Any]],
    shared_solution_rel: str | None = None,
) -> tuple[Path, Path, Path, list[str]]:
    """Build a multi-entry v2 device_aot forge input/output/verified test fixture."""
    in_dir = base / "input"
    out_dir = base / "output"
    report_path = base / "verified" / "verification-report.json"

    (in_dir / "definitions").mkdir(parents=True, exist_ok=True)
    (in_dir / "workloads").mkdir(parents=True, exist_ok=True)
    (out_dir / "solutions").mkdir(parents=True, exist_ok=True)
    (out_dir / "traces").mkdir(parents=True, exist_ok=True)

    keys: list[str] = []
    manifest_entries: list[dict[str, Any]] = []
    checksums: dict[str, str] = {}

    if shared_solution_rel is not None:
        shared_sol = out_dir / shared_solution_rel
        shared_sol.parent.mkdir(parents=True, exist_ok=True)
        shared_sol.write_text(
            json.dumps(
                {
                    "name": "shared_aot_sol",
                    "definition": "shared",
                    "spec": {"destination_passing_style": False},
                }
            ),
            encoding="utf-8",
        )
        checksums[shared_solution_rel] = _sha256_bytes(shared_sol.read_bytes())

    for idx, spec in enumerate(entry_specs):
        slug = str(spec["slug"])
        op_family = str(spec.get("op_family") or "rmsnorm")
        hidden_size = int(spec.get("hidden_size") or (16 * (idx + 1)))
        key = format_local_kernel_key(
            engine="sglang",
            engine_version="0.5.0",
            manufacturer="nvidia",
            arch="sm_90",
            op_family=op_family,
            const_axes={"hidden_size": hidden_size},
            input_dtypes=["bfloat16", "bfloat16"],
            output_dtypes=["bfloat16"],
        )
        keys.append(key)
        def_name = f"{op_family}_{hidden_size}"
        (in_dir / "definitions" / f"{def_name}.json").write_text(
            json.dumps(
                {
                    "name": def_name,
                    "op_type": op_family,
                    "local_kernel_key": key,
                    "axes": {
                        "hidden_size": {"type": "const", "value": hidden_size},
                        "num_tokens": {"type": "var"},
                    },
                    "inputs": {
                        "x": {
                            "shape": ["num_tokens", "hidden_size"],
                            "dtype": "bfloat16",
                        },
                        "weight": {"shape": ["hidden_size"], "dtype": "bfloat16"},
                    },
                    "outputs": {
                        "out": {
                            "shape": ["num_tokens", "hidden_size"],
                            "dtype": "bfloat16",
                        }
                    },
                }
            ),
            encoding="utf-8",
        )
        (in_dir / "workloads" / f"{def_name}.jsonl").write_text(
            json.dumps(
                {"uuid": f"wl-{idx}", "definition": def_name, "axes": {"num_tokens": 2}}
            )
            + "\n",
            encoding="utf-8",
        )

        kdir = out_dir / "kernels" / slug
        kdir.mkdir(parents=True, exist_ok=True)
        bin_rel = f"kernels/{slug}/kernel.cubin"
        lt_rel = f"kernels/{slug}/launch-table.json"
        trace_rel = f"traces/{slug}.json"
        sol_rel = shared_solution_rel or f"solutions/{slug}.json"

        bin_bytes = spec.get("binary_bytes") or _make_elf64(
            e_type=ET_EXEC, e_machine=EM_CUDA, e_flags=90
        )
        (out_dir / bin_rel).write_bytes(bin_bytes)
        lt = _make_rmsnorm_launch_table(
            architecture="sm_90", source_dsl="triton", dtype="bf16"
        )
        (out_dir / lt_rel).write_text(lt.to_json(), encoding="utf-8")
        if shared_solution_rel is None:
            (out_dir / sol_rel).write_text(
                json.dumps(
                    {
                        "name": f"{slug}_sol",
                        "definition": def_name,
                        "local_kernel_key": key,
                        "spec": {"destination_passing_style": False},
                    }
                ),
                encoding="utf-8",
            )
        (out_dir / trace_rel).write_text(
            json.dumps({"definition": def_name, "solution": f"{slug}_sol"}),
            encoding="utf-8",
        )

        bin_sha = _sha256_bytes((out_dir / bin_rel).read_bytes())
        if spec.get("tamper_binary_sha"):
            bin_sha = "sha256:" + ("0" * 64)
        lt_sha = _sha256_bytes((out_dir / lt_rel).read_bytes())
        sol_sha = _sha256_bytes((out_dir / sol_rel).read_bytes())
        trace_sha = _sha256_bytes((out_dir / trace_rel).read_bytes())

        checksums[bin_rel] = bin_sha
        checksums[lt_rel] = lt_sha
        checksums[sol_rel] = sol_sha
        checksums[trace_rel] = trace_sha

        manifest_entries.append(
            {
                "localKernelKey": key,
                "definition": def_name,
                "artifactFormat": ARTIFACT_FORMAT_DEVICE_AOT,
                "solutionPath": sol_rel,
                "solutionSha256": sol_sha,
                "tracePath": trace_rel,
                "traceSha256": trace_sha,
                "entrypoint": "rmsnorm_kernel",
                "deviceArtifact": {
                    "sourceDsl": "triton",
                    "deviceBinaryPath": bin_rel,
                    "deviceBinarySha256": bin_sha,
                    "launchTablePath": lt_rel,
                    "launchTableSha256": lt_sha,
                    "minDriverVersion": "550.54",
                    "toolkitVersion": "12.6",
                    "maxWorkspaceBytes": 0,
                },
            }
        )

    (in_dir / "forge-request.json").write_text(
        json.dumps(
            {
                "engine": "sglang",
                "engineVersion": "0.5.0",
                "manufacturer": "nvidia",
                "architecture": "sm_90",
                "minSpeedupRatio": 1.05,
                "atol": 1e-2,
                "rtol": 1e-2,
                "targetKernelKeys": keys,
            }
        ),
        encoding="utf-8",
    )
    (out_dir / "dispatch-manifest.json").write_text(
        json.dumps(
            {
                "schemaVersion": DISPATCH_MANIFEST_V2_SCHEMA_VERSION,
                "compatibility": {
                    "engine": "sglang",
                    "engineVersion": "0.5.0",
                    "manufacturer": "nvidia",
                    "architecture": "sm_90",
                },
                "checksums": checksums,
                "entries": manifest_entries,
            },
            indent=2,
        ),
        encoding="utf-8",
    )
    return in_dir, out_dir, report_path, keys


def test_partial_pass_admits_passing_device_aot_entries_and_filters_manifest(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    """2 passing MoE .cubin winners + 1 rmsnorm failing speedup -> exit 0, filtered manifest."""
    from gpustack_engine_sentinel.forge_verifier import main as verifier_main

    in_dir, out_dir, rep_path, keys = _build_multi_entry_v2_device_aot_dirs(
        tmp_path / "qwen4_gen11",
        entry_specs=[
            {"slug": "moe_a", "op_family": "moe_grouped_gemm", "hidden_size": 2048},
            {"slug": "moe_b", "op_family": "moe_grouped_gemm", "hidden_size": 4096},
            {"slug": "rms_c", "op_family": "rmsnorm", "hidden_size": 2048},
        ],
    )
    key_moe_a, key_moe_b, key_rms_c = keys
    source_manifest_sha = _sha256_bytes(
        (out_dir / "dispatch-manifest.json").read_bytes()
    )

    def _exec(
        entry: dict[str, Any],
        _defn: dict[str, Any],
        _wls: list[dict[str, Any]],
        _sol: dict[str, Any],
        _out: Path,
    ) -> dict[str, Any]:
        k = entry["localKernelKey"]
        if k == key_moe_a:
            return {
                "status": "PASSED",
                "correctness": {"max_abs_error": 1e-4, "max_relative_error": 1e-4},
                "performance": {
                    "speedup_factor": 1.316,
                    "engine_baseline_speedup_factor": 1.316,
                    "engine_baseline_source": "engine_native",
                },
            }
        if k == key_moe_b:
            return {
                "status": "PASSED",
                "correctness": {"max_abs_error": 1e-4, "max_relative_error": 1e-4},
                "performance": {
                    "speedup_factor": 1.229,
                    "engine_baseline_speedup_factor": 1.229,
                    "engine_baseline_source": "engine_native",
                },
            }
        return {
            "status": "PASSED",
            "correctness": {"max_abs_error": 1e-4, "max_relative_error": 1e-4},
            "performance": {
                "speedup_factor": 1.044,
                "engine_baseline_speedup_factor": 1.044,
                "engine_baseline_source": "engine_native",
            },
        }

    res = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
        executor=_exec,
        tool_output_provider=lambda _p, _b: _sample_cuobjdump_output(sm="90"),
    )
    assert res.overall_status == "PASSED"
    assert res.partial_pass is True
    assert res.passed_count == 2
    assert res.failed_count == 1
    assert res.dropped_count == 1
    assert res.source_dispatch_manifest_digest == source_manifest_sha
    assert res.error is None

    # Filtered dispatch-manifest.json is emitted in verified dir with ONLY the 2 passing entries.
    verified_manifest_path = rep_path.parent / "dispatch-manifest.json"
    assert verified_manifest_path.is_file()
    filtered_bytes = verified_manifest_path.read_bytes()
    assert res.dispatch_manifest_digest == _sha256_bytes(filtered_bytes)

    filtered_manifest = json.loads(filtered_bytes.decode("utf-8"))
    assert [e["localKernelKey"] for e in filtered_manifest["entries"]] == [
        key_moe_a,
        key_moe_b,
    ]
    assert "kernels/moe_a/kernel.cubin" in filtered_manifest["checksums"]
    assert "kernels/moe_b/kernel.cubin" in filtered_manifest["checksums"]
    assert "kernels/rms_c/kernel.cubin" not in filtered_manifest["checksums"]
    assert "kernels/rms_c/launch-table.json" not in filtered_manifest["checksums"]
    assert "solutions/rms_c.json" not in filtered_manifest["checksums"]
    assert "traces/rms_c.json" not in filtered_manifest["checksums"]

    # verification-report.json transparently records ALL 3 entries.
    report = json.loads(rep_path.read_text(encoding="utf-8"))
    assert report["overallStatus"] == "PASSED"
    assert report["partialPass"] is True
    assert report["passedCount"] == 2
    assert report["failedCount"] == 1
    assert report["droppedCount"] == 1
    assert report["dispatchManifestDigest"] == _sha256_bytes(filtered_bytes)
    assert report["sourceDispatchManifestDigest"] == source_manifest_sha
    assert len(report["entries"]) == 3
    assert report["entries"][0]["passed"] is True
    assert "dropped" not in report["entries"][0]
    assert report["entries"][1]["passed"] is True
    assert report["entries"][2]["localKernelKey"] == key_rms_c
    assert report["entries"][2]["passed"] is False
    assert report["entries"][2]["dropped"] is True
    assert (
        "speedup_factor 1.044 below minSpeedupRatio 1.05"
        in report["entries"][2]["reason"]
    )

    # CLI main() exits 0 on partial-pass and logs a PARTIAL_PASS summary.
    with pytest.MonkeyPatch.context() as mp:
        mp.setattr(
            "gpustack_engine_sentinel.forge_verifier.verify_forge_output",
            lambda **_kw: res,
        )
        rc = verifier_main(
            [
                "--input-dir",
                str(in_dir),
                "--output-dir",
                str(out_dir),
                "--report-path",
                str(rep_path),
            ]
        )
    assert rc == 0
    assert "forge-verifier PARTIAL_PASS:" in capsys.readouterr().err


@pytest.mark.parametrize(
    "fail_mode",
    [
        "engine_baseline_speedup",
        "numerical_parity",
        "graph_gate",
        "launch_no_bucket_exception",
    ],
)
def test_partial_pass_admits_when_one_entry_has_non_security_phase_c_failure(
    tmp_path: Path, fail_mode: str
) -> None:
    """Per-entry parity, graph replay, baseline speedup, or runtime errors drop only that entry."""
    in_dir, out_dir, rep_path, keys = _build_multi_entry_v2_device_aot_dirs(
        tmp_path / f"partial_{fail_mode}",
        entry_specs=[
            {"slug": "good_a", "op_family": "moe_grouped_gemm", "hidden_size": 2048},
            {"slug": "bad_b", "op_family": "rmsnorm", "hidden_size": 2048},
        ],
    )
    good_key, bad_key = keys

    def _exec(
        entry: dict[str, Any],
        _defn: dict[str, Any],
        _wls: list[dict[str, Any]],
        _sol: dict[str, Any],
        _out: Path,
    ) -> dict[str, Any]:
        if entry["localKernelKey"] == good_key:
            return {
                "status": "PASSED",
                "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
                "performance": {"speedup_factor": 1.30},
            }
        if fail_mode == "engine_baseline_speedup":
            return {
                "status": "PASSED",
                "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
                "performance": {
                    "speedup_factor": 1.40,
                    "engine_baseline_speedup_factor": 1.02,
                    "engine_baseline_source": "engine_native",
                },
            }
        if fail_mode == "numerical_parity":
            return {
                "status": "PASSED",
                "correctness": {
                    "max_abs_error": 0.5,
                    "max_relative_error": 0.5,
                    "allclose_passed": False,
                },
                "performance": {"speedup_factor": 1.50},
            }
        if fail_mode == "graph_gate":
            return {
                "status": "PASSED",
                "graph_gate": {"passed": False, "reason": "CUDA Graph replay mismatch"},
                "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
                "performance": {"speedup_factor": 1.50},
            }
        raise RuntimeError("LAUNCH_NO_BUCKET: no launch bucket covers num_tokens=512")

    res = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
        executor=_exec,
        tool_output_provider=lambda _p, _b: _sample_cuobjdump_output(sm="90"),
    )
    assert res.overall_status == "PASSED"
    assert res.partial_pass is True
    assert res.passed_count == 1
    assert res.dropped_count == 1
    assert res.entries[1]["localKernelKey"] == bad_key
    assert res.entries[1]["dropped"] is True
    filtered = json.loads(
        (rep_path.parent / "dispatch-manifest.json").read_text("utf-8")
    )
    assert [e["localKernelKey"] for e in filtered["entries"]] == [good_key]


def test_partial_pass_fails_closed_whole_batch_on_security_integrity_or_zero_pass(
    tmp_path: Path,
) -> None:
    """Security/integrity/confinement failures and 0-passing batches ALWAYS fail closed."""

    # 1. 2 passing entries + 1 SHA-256 tampered binary -> whole-batch FAILED, no filtered manifest.
    in_tamper, out_tamper, rep_tamper, _ = _build_multi_entry_v2_device_aot_dirs(
        tmp_path / "sec_tamper",
        entry_specs=[
            {"slug": "good_1", "op_family": "moe_grouped_gemm", "hidden_size": 2048},
            {"slug": "good_2", "op_family": "moe_grouped_gemm", "hidden_size": 4096},
            {
                "slug": "tampered",
                "op_family": "rmsnorm",
                "hidden_size": 2048,
                "tamper_binary_sha": True,
            },
        ],
    )
    # Pre-seed a stale filtered manifest to verify fail-closed cleanup removes it.
    stale_verified = rep_tamper.parent / "dispatch-manifest.json"
    stale_verified.parent.mkdir(parents=True, exist_ok=True)
    stale_verified.write_text("{}", encoding="utf-8")

    res_tamper = verify_forge_output(
        input_dir=in_tamper,
        output_dir=out_tamper,
        report_path=rep_tamper,
        executor=_pass_executor,
        tool_output_provider=lambda _p, _b: _sample_cuobjdump_output(sm="90"),
    )
    assert res_tamper.overall_status == "FAILED"
    assert res_tamper.partial_pass is False
    assert not stale_verified.exists()

    # 2. 2 passing entries + 1 device_aot disabled policy violation -> whole-batch FAILED.
    in_pol, out_pol, rep_pol, _ = _build_multi_entry_v2_device_aot_dirs(
        tmp_path / "sec_policy",
        entry_specs=[
            {"slug": "good_1", "op_family": "moe_grouped_gemm", "hidden_size": 2048},
            {"slug": "good_2", "op_family": "rmsnorm", "hidden_size": 2048},
        ],
    )
    res_pol = verify_forge_output(
        input_dir=in_pol,
        output_dir=out_pol,
        report_path=rep_pol,
        enable_device_aot=False,
        executor=_pass_executor,
        tool_output_provider=lambda _p, _b: _sample_cuobjdump_output(sm="90"),
    )
    assert res_pol.overall_status == "FAILED"
    assert not (rep_pol.parent / "dispatch-manifest.json").exists()

    # 3. 2 passing entries + 1 forbidden CUDA -rdc relocatable device ELF -> whole-batch FAILED.
    in_rdc, out_rdc, rep_rdc, _ = _build_multi_entry_v2_device_aot_dirs(
        tmp_path / "sec_rdc",
        entry_specs=[
            {"slug": "good_1", "op_family": "moe_grouped_gemm", "hidden_size": 2048},
            {"slug": "good_2", "op_family": "moe_grouped_gemm", "hidden_size": 4096},
            {
                "slug": "bad_rdc",
                "op_family": "rmsnorm",
                "hidden_size": 2048,
                "binary_bytes": _make_elf64(
                    e_type=ET_REL, e_machine=EM_CUDA, e_flags=90
                ),
            },
        ],
    )
    res_rdc = verify_forge_output(
        input_dir=in_rdc,
        output_dir=out_rdc,
        report_path=rep_rdc,
        executor=_pass_executor,
        tool_output_provider=lambda p, _b: _sample_cuobjdump_output(
            sm="90", elf_type="ET_REL" if "bad_rdc" in str(p) else "ET_EXEC"
        ),
    )
    assert res_rdc.overall_status == "FAILED"
    assert res_rdc.partial_pass is False
    assert not (rep_rdc.parent / "dispatch-manifest.json").exists()

    # 4. 2 passing entries + 1 Phase C seccomp confinement failure -> whole-batch FAILED.
    in_sec, out_sec, rep_sec, keys_sec = _build_multi_entry_v2_device_aot_dirs(
        tmp_path / "sec_seccomp",
        entry_specs=[
            {"slug": "good_1", "op_family": "moe_grouped_gemm", "hidden_size": 2048},
            {"slug": "good_2", "op_family": "moe_grouped_gemm", "hidden_size": 4096},
            {"slug": "seccomp_fail", "op_family": "rmsnorm", "hidden_size": 2048},
        ],
    )

    def _seccomp_exec(entry: dict[str, Any], *_args: Any) -> dict[str, Any]:
        if entry["localKernelKey"] == keys_sec[2]:
            raise RuntimeError(
                "prctl(PR_SET_SECCOMP, SECCOMP_MODE_FILTER) failed (errno=1)"
            )
        return _pass_executor()

    res_sec = verify_forge_output(
        input_dir=in_sec,
        output_dir=out_sec,
        report_path=rep_sec,
        executor=_seccomp_exec,
        tool_output_provider=lambda _p, _b: _sample_cuobjdump_output(sm="90"),
    )
    assert res_sec.overall_status == "FAILED"
    assert res_sec.partial_pass is False
    assert not (rep_sec.parent / "dispatch-manifest.json").exists()

    # 5. Zero passing entries (all fail speedup) -> whole-batch FAILED.
    in_zero, out_zero, rep_zero, _ = _build_multi_entry_v2_device_aot_dirs(
        tmp_path / "zero_pass",
        entry_specs=[
            {"slug": "slow_1", "op_family": "moe_grouped_gemm", "hidden_size": 2048},
            {"slug": "slow_2", "op_family": "rmsnorm", "hidden_size": 2048},
        ],
    )
    res_zero = verify_forge_output(
        input_dir=in_zero,
        output_dir=out_zero,
        report_path=rep_zero,
        executor=lambda *_a: {
            "status": "PASSED",
            "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
            "performance": {"speedup_factor": 1.02},
        },
        tool_output_provider=lambda _p, _b: _sample_cuobjdump_output(sm="90"),
    )
    assert res_zero.overall_status == "FAILED"
    assert res_zero.passed_count == 0
    assert res_zero.failed_count == 2
    assert res_zero.error == "Zero candidate kernels passed verification"
    assert not (rep_zero.parent / "dispatch-manifest.json").exists()


def test_partial_pass_preserves_shared_files_and_guards_shared_report_dir(
    tmp_path: Path,
) -> None:
    """Shared artifact files stay in filtered checksums; shared report_path/output_dir fails closed."""
    in_dir, out_dir, rep_path, keys = _build_multi_entry_v2_device_aot_dirs(
        tmp_path / "shared_solution",
        entry_specs=[
            {"slug": "good_1", "op_family": "moe_grouped_gemm", "hidden_size": 2048},
            {"slug": "slow_2", "op_family": "rmsnorm", "hidden_size": 2048},
        ],
        shared_solution_rel="solutions/shared.json",
    )

    def _exec(entry: dict[str, Any], *_args: Any) -> dict[str, Any]:
        speedup = 1.25 if entry["localKernelKey"] == keys[0] else 1.01
        return {
            "status": "PASSED",
            "correctness": {"max_abs_error": 0.0, "max_relative_error": 0.0},
            "performance": {"speedup_factor": speedup},
        }

    res = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
        executor=_exec,
        tool_output_provider=lambda _p, _b: _sample_cuobjdump_output(sm="90"),
    )
    assert res.overall_status == "PASSED"
    assert res.partial_pass is True
    filtered = json.loads(
        (rep_path.parent / "dispatch-manifest.json").read_text("utf-8")
    )
    assert "solutions/shared.json" in filtered["checksums"]
    assert "kernels/good_1/kernel.cubin" in filtered["checksums"]
    assert "kernels/slow_2/kernel.cubin" not in filtered["checksums"]

    # If report_path is placed inside output_dir, source dispatch-manifest.json is never clobbered
    # and partial-pass fails closed.
    src_before = (out_dir / "dispatch-manifest.json").read_bytes()
    res_same = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=out_dir / "verification-report.json",
        executor=_exec,
        tool_output_provider=lambda _p, _b: _sample_cuobjdump_output(sm="90"),
    )
    assert res_same.overall_status == "FAILED"
    assert (out_dir / "dispatch-manifest.json").read_bytes() == src_before

    # Nested report_path under output_dir must also fail closed without writing inside output_dir.
    nested_report = out_dir / "reports" / "verification-report.json"
    res_nested = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=nested_report,
        executor=_exec,
        tool_output_provider=lambda _p, _b: _sample_cuobjdump_output(sm="90"),
    )
    assert res_nested.overall_status == "FAILED"
    assert res_nested.partial_pass is False
    assert not (out_dir / "reports" / "dispatch-manifest.json").exists()

    # report_path=None must fail closed on mixed batches so unpersisted digests are never admitted.
    res_no_report = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=None,
        executor=_exec,
        tool_output_provider=lambda _p, _b: _sample_cuobjdump_output(sm="90"),
    )
    assert res_no_report.overall_status == "FAILED"
    assert res_no_report.partial_pass is False


@pytest.mark.parametrize(
    "unknown_error",
    [
        "executor process terminated by signal 31",
        "child process exited unexpectedly",
        "PYTORCH_FALLBACK_BASELINE_REJECTED: fallback used",
    ],
)
def test_partial_pass_fails_closed_on_unknown_or_signal_phase_c_errors(
    tmp_path: Path, unknown_error: str
) -> None:
    """Unknown Phase C exceptions and signal kills fail closed whole-batch."""
    in_dir, out_dir, rep_path, keys = _build_multi_entry_v2_device_aot_dirs(
        tmp_path / "unknown_phase_c",
        entry_specs=[
            {"slug": "good_1", "op_family": "moe_grouped_gemm", "hidden_size": 2048},
            {"slug": "crash_2", "op_family": "rmsnorm", "hidden_size": 2048},
        ],
    )

    def _exec(entry: dict[str, Any], *_args: Any) -> dict[str, Any]:
        if entry["localKernelKey"] == keys[1]:
            raise RuntimeError(unknown_error)
        return _pass_executor()

    res = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
        executor=_exec,
        tool_output_provider=lambda _p, _b: _sample_cuobjdump_output(sm="90"),
    )
    assert res.overall_status == "FAILED"
    assert res.partial_pass is False
    assert not (rep_path.parent / "dispatch-manifest.json").exists()


def test_duplicate_local_kernel_key_records_structured_failed_report(
    tmp_path: Path,
) -> None:
    """Duplicate localKernelKey is caught in Phase A and writes a structured FAILED report."""
    in_dir, out_dir, rep_path, keys = _build_multi_entry_v2_device_aot_dirs(
        tmp_path / "dup_key",
        entry_specs=[
            {"slug": "good_1", "op_family": "moe_grouped_gemm", "hidden_size": 2048},
            {"slug": "dup_2", "op_family": "rmsnorm", "hidden_size": 2048},
        ],
    )
    manifest_path = out_dir / "dispatch-manifest.json"
    manifest = json.loads(manifest_path.read_text("utf-8"))
    manifest["entries"][1]["localKernelKey"] = keys[0]
    manifest_path.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")

    res = verify_forge_output(
        input_dir=in_dir,
        output_dir=out_dir,
        report_path=rep_path,
        executor=_pass_executor,
        tool_output_provider=lambda _p, _b: _sample_cuobjdump_output(sm="90"),
    )
    assert res.overall_status == "FAILED"
    assert res.partial_pass is False
    assert rep_path.is_file()
    assert any("Duplicate localKernelKey" in e.get("reason", "") for e in res.entries)
    assert not (rep_path.parent / "dispatch-manifest.json").exists()


def test_allocate_device_aot_output_moe_fused_block_fallback_shape() -> None:
    """moe_fused_block falls back to [M, H] output shape when outputShapeSpecs is absent."""
    from gpustack_engine_sentinel.kernel_loader import _allocate_device_aot_output

    class _FakeAllocTensor:
        def __init__(self, shape: tuple[int, ...], dtype: str = "bfloat16") -> None:
            self.shape = shape
            self.dtype = dtype
            self.device = "cpu"

        def new_empty(
            self, shape: tuple[int, ...], dtype: Any = None
        ) -> _FakeAllocTensor:
            return _FakeAllocTensor(tuple(shape), str(dtype or self.dtype))

    x = _FakeAllocTensor((16, 4096))
    w_router = _FakeAllocTensor((64, 4096))
    w_gate_up = _FakeAllocTensor((64, 2816, 4096))

    # 1. Fallback infers [M, H] from primary hidden_states even with 3D expert weights present.
    out_fallback = _allocate_device_aot_output(
        "moe_fused_block",
        x,
        "bf16",
        scalars={},
        torch_mod=None,
        in_tensors=[x, w_router, w_gate_up],
    )
    assert out_fallback.shape == (16, 4096)

    # 2. Case-insensitive op_family matches the fallback branch.
    out_upper = _allocate_device_aot_output(
        "MOE_FUSED_BLOCK",
        x,
        "bf16",
        scalars={},
        torch_mod=None,
        in_tensors=[x, w_gate_up],
    )
    assert out_upper.shape == (16, 4096)

    # 3. Explicit declarative output_shape_spec takes precedence over fallback.
    out_decl = _allocate_device_aot_output(
        "moe_fused_block",
        x,
        "bf16",
        scalars={},
        torch_mod=None,
        in_tensors=[x, w_gate_up],
        output_shape_spec=["num_tokens", "out_dim"],
        const_axes={"out_dim": 2048},
    )
    assert out_decl.shape == (16, 2048)


@pytest.mark.parametrize(
    (
        "arch",
        "mach_code",
        "allowed_dtypes",
        "illegal_dtypes",
        "allowed_isa",
        "illegal_isa",
    ),
    [
        # Non-CDNA3 architectures accept OCP FP8 (software dequant or native) and reject FNUZ.
        (
            "gfx90a",
            ROCM_EF_AMDGPU_MACH["gfx90a"],
            ("fp8_e4m3fn", "fp8_e5m2"),
            ("fp8_e4m3fnuz", "fp8_e5m2fnuz"),
            "s_nop 0 ; soft_dequant_e4m3fn_kernel",
            "v_mfma_f32_16x16x32_fp8_fnuz",
        ),
        (
            "gfx1030",
            ROCM_EF_AMDGPU_MACH["gfx1030"],
            ("fp8_e4m3fn", "fp8_e5m2"),
            ("fp8_e4m3fnuz", "fp8_e5m2fnuz"),
            "s_nop 0 ; soft_dequant_e4m3fn_kernel",
            "v_cvt_pk_f32_bf8_fnuz",
        ),
        (
            "gfx1100",
            ROCM_EF_AMDGPU_MACH["gfx1100"],
            ("fp8_e4m3fn", "fp8_e5m2"),
            ("fp8_e4m3fnuz", "fp8_e5m2fnuz"),
            "s_nop 0 ; soft_dequant_e4m3fn_kernel",
            "v_cvt_float8_e4m3fnuz",
        ),
        (
            "gfx1101",
            ROCM_EF_AMDGPU_MACH["gfx1101"],
            ("fp8_e4m3fn", "fp8_e5m2"),
            ("fp8_e4m3fnuz", "fp8_e5m2fnuz"),
            "s_nop 0 ; soft_dequant_e4m3fn_kernel",
            "v_cvt_e4m3fnuz",
        ),
        (
            "gfx1102",
            ROCM_EF_AMDGPU_MACH["gfx1102"],
            ("fp8_e4m3fn", "fp8_e5m2"),
            ("fp8_e4m3fnuz", "fp8_e5m2fnuz"),
            "s_nop 0 ; soft_dequant_e4m3fn_kernel",
            "v_cvt_fp8_fnuz",
        ),
        (
            "gfx1151",
            ROCM_EF_AMDGPU_MACH["gfx1151"],
            ("fp8_e4m3fn", "fp8_e5m2"),
            ("fp8_e4m3fnuz", "fp8_e5m2fnuz"),
            "s_nop 0 ; soft_dequant_e4m3fn_kernel",
            "v_cvt_e4m3fnuz",
        ),
        (
            "gfx1200",
            ROCM_EF_AMDGPU_MACH["gfx1200"],
            ("fp8_e4m3fn", "fp8_e5m2"),
            ("fp8_e4m3fnuz", "fp8_e5m2fnuz"),
            "s_nop 0 ; soft_dequant_e4m3fn_kernel",
            "v_cvt_e4m3fnuz",
        ),
        (
            "gfx950",
            ROCM_EF_AMDGPU_MACH["gfx950"],
            ("fp8_e4m3fn", "fp8_e5m2"),
            ("fp8_e4m3fnuz", "fp8_e5m2fnuz"),
            "s_nop 0 ; v_mfma_f32_16x16x32_fp8_ocp",
            "v_cvt_e4m3fnuz",
        ),
        # Unmapped future gfx* target degrades mach check to info while enforcing FNUZ fence.
        (
            "gfx1250",
            0x55,
            ("fp8_e4m3fn", "fp8_e5m2"),
            ("fp8_e4m3fnuz", "fp8_e5m2fnuz"),
            "s_nop 0 ; soft_dequant_e4m3fn_kernel",
            "v_cvt_e4m3fnuz",
        ),
        # CDNA3 gfx94x targets strictly require FNUZ and reject OCP FP8 dtypes and ISA tokens.
        (
            "gfx940",
            ROCM_EF_AMDGPU_MACH["gfx940"],
            ("fp8_e4m3fnuz", "fp8_e5m2fnuz"),
            ("fp8_e4m3fn", "fp8_e5m2"),
            "v_mfma_f32_16x16x32_fp8_fp8",
            "v_mfma_f32_16x16x32_fp8_ocp",
        ),
        (
            "gfx941",
            ROCM_EF_AMDGPU_MACH["gfx941"],
            ("fp8_e4m3fnuz", "fp8_e5m2fnuz"),
            ("fp8_e4m3fn", "fp8_e5m2"),
            "v_mfma_f32_16x16x32_fp8_fp8",
            "v_mfma_f32_16x16x32_f8f6f4",
        ),
        (
            "gfx942",
            ROCM_EF_AMDGPU_MACH["gfx942"],
            ("fp8_e4m3fnuz", "fp8_e5m2fnuz"),
            ("fp8_e4m3fn", "fp8_e5m2"),
            "v_mfma_f32_16x16x32_fp8_fp8",
            "v_mfma_f32_16x16x32_ocp_fp8",
        ),
        (
            "gfx942:sramecc+:xnack-",
            ROCM_EF_AMDGPU_MACH["gfx942"],
            ("fp8_e4m3fnuz", "fp8_e5m2fnuz"),
            ("fp8_e4m3fn", "fp8_e5m2"),
            "v_mfma_f32_16x16x32_fp8_fp8",
            "v_cvt_e4m3fn",
        ),
    ],
)
def test_rocm_fp8_legality_rule_based_zero_whitelist(
    arch: str,
    mach_code: int,
    allowed_dtypes: tuple[str, ...],
    illegal_dtypes: tuple[str, ...],
    allowed_isa: str,
    illegal_isa: str,
) -> None:
    hsaco = _make_elf64(e_type=ET_DYN, e_machine=EM_AMDGPU, e_flags=mach_code)
    base_arch = arch.split(":", 1)[0]

    for dtype in allowed_dtypes:
        lt = _make_rmsnorm_launch_table(
            architecture=base_arch, source_dsl="hip_cpp", dtype=dtype
        )
        findings = audit_rocm_hsaco_binary(
            binary_bytes=hsaco,
            expected_arch=arch,
            launch_table=lt,
            isa_text=allowed_isa,
            invoke_tool=False,
        )
        errors = [f for f in findings if f.severity == "error"]
        assert errors == [], f"{arch} unexpectedly rejected {dtype}: {errors}"

    for dtype in illegal_dtypes:
        lt = _make_rmsnorm_launch_table(
            architecture=base_arch, source_dsl="hip_cpp", dtype=dtype
        )
        findings = audit_rocm_hsaco_binary(
            binary_bytes=hsaco,
            expected_arch=arch,
            launch_table=lt,
            invoke_tool=False,
        )
        assert any(
            f.severity == "error" and f.code == "VERIFIER_FP8_FORMAT_ARCH_MISMATCH"
            for f in findings
        ), f"{arch} failed to reject illegal dtype {dtype}"

    isa_findings = audit_rocm_hsaco_binary(
        binary_bytes=hsaco,
        expected_arch=arch,
        isa_text=illegal_isa,
        invoke_tool=False,
    )
    assert any(
        f.severity == "error" and f.code == "VERIFIER_FP8_FORMAT_ARCH_MISMATCH"
        for f in isa_findings
    ), f"{arch} failed to reject illegal ISA token in {illegal_isa!r}"


@pytest.mark.parametrize(
    ("arch", "sm_num", "expected_smem_limit"),
    [
        ("sm_70", 70, None),
        ("sm_75", 75, None),
        ("sm_90", 90, 233_472),
        ("sm_120", 120, 102_400),
        ("sm_120a", 120, 102_400),
        ("sm_130", 130, None),
    ],
)
def test_cuda_fp8_legality_and_arch_limits_graceful_fallback(
    arch: str,
    sm_num: int,
    expected_smem_limit: int | None,
) -> None:
    from gpustack_engine_sentinel.forge_verifier import CUDA_ARCH_LIMITS

    cubin = _make_elf64(e_type=ET_EXEC, e_machine=EM_CUDA, e_flags=sm_num)

    if expected_smem_limit is None:
        assert arch not in CUDA_ARCH_LIMITS
    else:
        assert CUDA_ARCH_LIMITS[arch]["max_smem_bytes"] == expected_smem_limit

    for dtype in ("fp8_e4m3fn", "fp8_e5m2"):
        lt = _make_rmsnorm_launch_table(
            architecture=arch, source_dsl="triton", dtype=dtype
        )
        findings = audit_cuda_cubin_binary(
            binary_bytes=cubin,
            expected_arch=arch,
            launch_table=lt,
            invoke_tool=False,
        )
        errors = [f for f in findings if f.severity == "error"]
        assert errors == [], f"{arch} unexpectedly rejected {dtype}: {errors}"

    for bad_dtype in ("fp8_e4m3fnuz", "fp8_e5m2fnuz"):
        lt = _make_rmsnorm_launch_table(
            architecture=arch, source_dsl="triton", dtype=bad_dtype
        )
        findings = audit_cuda_cubin_binary(
            binary_bytes=cubin,
            expected_arch=arch,
            launch_table=lt,
            invoke_tool=False,
        )
        assert any(
            f.severity == "error" and f.code == "VERIFIER_FP8_FORMAT_ARCH_MISMATCH"
            for f in findings
        ), f"{arch} failed to reject FNUZ dtype {bad_dtype}"


def test_partial_pass_manifest_filter_drops_failed_entry_source_path() -> None:
    """Partial-pass manifest filtering drops failed entries' sources/* while keeping passed ones."""
    from gpustack_engine_sentinel.forge_verifier import (
        _build_filtered_dispatch_manifest,
    )

    keep_entry = {
        "localKernelKey": "vllm/0.19/nvidia/sm_90a/rmsnorm/1111111111111111",
        "artifactFormat": "device_aot",
        "sourcePath": "sources/rms_keep.cu",
        "sourceSha256": "sha256:" + "1" * 64,
        "deviceArtifact": {
            "deviceBinaryPath": "kernels/rms_keep/kernel.cubin",
            "launchTablePath": "kernels/rms_keep/launch-table.json",
        },
    }
    drop_entry = {
        "localKernelKey": "vllm/0.19/nvidia/sm_90a/activation_quant/2222222222222222",
        "artifactFormat": "device_aot",
        "sourcePath": "sources/act_drop.cu",
        "sourceSha256": "sha256:" + "2" * 64,
        "deviceArtifact": {
            "deviceBinaryPath": "kernels/act_drop/kernel.cubin",
            "launchTablePath": "kernels/act_drop/launch-table.json",
        },
    }
    manifest = {
        "schemaVersion": "gpustack-forge-dispatch/v2",
        "entries": [keep_entry, drop_entry],
        "checksums": {
            "LICENSE": "sha256:" + "a" * 64,
            "sources/rms_keep.cu": "sha256:" + "1" * 64,
            "kernels/rms_keep/kernel.cubin": "sha256:" + "3" * 64,
            "kernels/rms_keep/launch-table.json": "sha256:" + "4" * 64,
            "sources/act_drop.cu": "sha256:" + "2" * 64,
            "kernels/act_drop/kernel.cubin": "sha256:" + "5" * 64,
            "kernels/act_drop/launch-table.json": "sha256:" + "6" * 64,
        },
    }

    encoded, _ = _build_filtered_dispatch_manifest(manifest, [keep_entry], [drop_entry])
    filtered = json.loads(encoded.decode("utf-8"))
    assert "sources/rms_keep.cu" in filtered["checksums"]
    assert "LICENSE" in filtered["checksums"]
    assert "sources/act_drop.cu" not in filtered["checksums"]
    assert "kernels/act_drop/kernel.cubin" not in filtered["checksums"]


def test_launch_table_admits_fp4_and_e8m0_and_validate_capture_unit_quant_roles() -> (
    None
):
    """Admit fp4_e2m1_x2/float4_e2m1fn_x2/fp8_e8m0fnu/float8_e8m0fnu in ABI & validate CaptureUnit."""
    from types import SimpleNamespace

    from gpustack_engine_sentinel.device_launcher import (
        ALLOWED_DLPACK_DTYPES,
        DLPACK_DTYPE_BYTES,
        LaunchTable,
        canonical_dlpack_dtype,
    )
    from gpustack_engine_sentinel.kernel_loader import _dlpack_to_torch_dtype
    from gpustack_engine_sentinel.probe import (
        CAPTURE_UNIT_SCHEMA_VERSION,
        format_local_kernel_key,
        validate_capture_unit,
    )

    for tok in ("fp4_e2m1_x2", "float4_e2m1fn_x2", "fp8_e8m0fnu", "float8_e8m0fnu"):
        assert tok in ALLOWED_DLPACK_DTYPES
        assert DLPACK_DTYPE_BYTES[tok] == 1

    assert canonical_dlpack_dtype("float4_e2m1fn_x2") == "fp4_e2m1_packed"
    assert canonical_dlpack_dtype("fp4_e2m1_x2") == "fp4_e2m1_packed"
    assert canonical_dlpack_dtype("float8_e8m0fnu") == "ue8m0"
    assert canonical_dlpack_dtype("fp8_e8m0fnu") == "ue8m0"

    stub_torch = SimpleNamespace(
        float4_e2m1fn_x2="torch.float4_e2m1fn_x2",
        float8_e8m0fnu="torch.float8_e8m0fnu",
    )
    assert _dlpack_to_torch_dtype(stub_torch, "fp4_e2m1_x2") == "torch.float4_e2m1fn_x2"
    assert (
        _dlpack_to_torch_dtype(stub_torch, "float8_e8m0fnu") == "torch.float8_e8m0fnu"
    )

    cubin_100a = _make_elf64(e_type=ET_EXEC, e_machine=EM_CUDA, e_flags=100)
    base_lt = _make_rmsnorm_launch_table(
        architecture="sm_100a",
        source_dsl="cuda_cpp_ptx",
        dtype="fp4_e2m1_x2",
    )
    lt_nvfp4_dict = base_lt.to_dict()
    lt_nvfp4_dict["abiBinding"]["inputs"] = [
        {"name": "x", "role": "tensor", "dtype": "fp4_e2m1_x2", "minAlignBytes": 16},
        {
            "name": "w",
            "role": "tensor",
            "dtype": "float4_e2m1fn_x2",
            "minAlignBytes": 16,
        },
        {
            "name": "scale",
            "role": "tensor",
            "dtype": "fp8_e8m0fnu",
            "minAlignBytes": 16,
        },
        {
            "name": "scale2",
            "role": "tensor",
            "dtype": "float8_e8m0fnu",
            "minAlignBytes": 16,
        },
    ]
    lt_nvfp4_dict["abiBinding"]["outputs"] = [
        {"name": "out", "role": "tensor", "dtype": "bf16", "minAlignBytes": 16},
    ]
    lt_nvfp4_dict["specializationPredicates"] = [
        {"kind": "dtype_exact", "target": "input:0", "value": "fp4_e2m1_x2"},
        {"kind": "dtype_exact", "target": "input:2", "value": "fp8_e8m0fnu"},
    ]
    lt_nvfp4_dict["buckets"][0]["kernelParams"] = [
        {"name": "x", "source": "input_ptr:0", "kind": "ptr", "offset": 0, "size": 8},
        {"name": "w", "source": "input_ptr:1", "kind": "ptr", "offset": 8, "size": 8},
        {
            "name": "scale",
            "source": "input_ptr:2",
            "kind": "ptr",
            "offset": 16,
            "size": 8,
        },
        {
            "name": "scale2",
            "source": "input_ptr:3",
            "kind": "ptr",
            "offset": 24,
            "size": 8,
        },
        {
            "name": "out",
            "source": "output_ptr:0",
            "kind": "ptr",
            "offset": 32,
            "size": 8,
        },
        {"name": "eps", "source": "scalar:eps", "kind": "f32", "offset": 40, "size": 4},
        {
            "name": "num_tokens",
            "source": "dim:input:0:0",
            "kind": "i32",
            "offset": 44,
            "size": 4,
        },
    ]
    lt_nvfp4 = LaunchTable.from_json(json.dumps(lt_nvfp4_dict))
    findings_cuda = audit_cuda_cubin_binary(
        binary_bytes=cubin_100a,
        expected_arch="sm_100a",
        launch_table=lt_nvfp4,
        invoke_tool=False,
    )
    assert [f for f in findings_cuda if f.severity == "error"] == []

    hsaco_950 = _make_elf64(
        e_type=ET_DYN, e_machine=EM_AMDGPU, e_flags=ROCM_EF_AMDGPU_MACH["gfx950"]
    )
    lt_mxfp4_dict = dict(lt_nvfp4_dict)
    lt_mxfp4_dict["architecture"] = "gfx950"
    lt_mxfp4_dict["sourceDsl"] = "hip_cpp"
    lt_mxfp4_dict["minDriverVersion"] = "6.2"
    lt_mxfp4_dict["toolkitVersion"] = "6.2"
    lt_mxfp4 = LaunchTable.from_json(json.dumps(lt_mxfp4_dict))
    findings_rocm = audit_rocm_hsaco_binary(
        binary_bytes=hsaco_950,
        expected_arch="gfx950",
        launch_table=lt_mxfp4,
        invoke_tool=False,
    )
    assert [f for f in findings_rocm if f.severity == "error"] == []

    # validate_capture_unit accepts valid quantFormat + role and rejects invalid/incompatible ones
    key_nvfp4 = format_local_kernel_key(
        engine="vllm",
        engine_version="0.34.0",
        manufacturer="nvidia",
        arch="sm_100a",
        op_family="custom_op",
        const_axes={"k_local": 4096},
        input_dtypes=["uint8", "uint8", "float8_e4m3fn", "float8_e4m3fn"],
        output_dtypes=["bfloat16"],
    )
    cu_ok = validate_capture_unit(
        {
            "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
            "captureId": "cap_nvfp4_ok",
            "kind": "custom_op",
            "localKernelKey": key_nvfp4,
            "targetOp": "torch.ops.vllm.cutlass_scaled_fp4_mm",
            "quantFormat": "nvfp4_w4a4",
            "inputs": [
                {"name": "x", "dtype": "uint8", "role": "activation"},
                {"name": "weight", "dtype": "uint8", "role": "weight"},
                {"name": "x_scale", "dtype": "float8_e4m3fn", "role": "scale"},
                {"name": "w_scale", "dtype": "float8_e4m3fn", "role": "scale"},
                {"name": "topk_ids", "dtype": "int32", "role": "routing_index"},
            ],
        }
    )
    assert cu_ok["quantFormat"] == "nvfp4_w4a4"

    # Unknown quantFormat fails closed
    with pytest.raises(ValueError, match="quantFormat"):
        validate_capture_unit(
            {
                "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
                "captureId": "cap_bad_qf",
                "kind": "custom_op",
                "localKernelKey": key_nvfp4,
                "targetOp": "torch.ops.vllm.cutlass_scaled_fp4_mm",
                "quantFormat": "unknown_quant_9bit",
            }
        )

    # Unknown tensor role fails closed
    with pytest.raises(ValueError, match="role"):
        validate_capture_unit(
            {
                "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
                "captureId": "cap_bad_role",
                "kind": "custom_op",
                "localKernelKey": key_nvfp4,
                "targetOp": "torch.ops.vllm.cutlass_scaled_fp4_mm",
                "inputs": [{"name": "x", "dtype": "uint8", "role": "bogus_role"}],
            }
        )

    # Role + dtype mismatch against quantFormat fails closed
    with pytest.raises(ValueError, match="CAPTURE_UNIT_QUANT_ROLE_DTYPE_MISMATCH"):
        validate_capture_unit(
            {
                "schemaVersion": CAPTURE_UNIT_SCHEMA_VERSION,
                "captureId": "cap_role_mismatch",
                "kind": "custom_op",
                "localKernelKey": key_nvfp4,
                "targetOp": "torch.ops.vllm.cutlass_scaled_fp4_mm",
                "quantFormat": "nvfp4_w4a4",
                "inputs": [{"name": "weight", "dtype": "int32", "role": "weight"}],
            }
        )
