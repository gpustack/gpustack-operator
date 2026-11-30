#!/usr/bin/env bash
# generate.sh — regenerates the synthetic golden forgevo output fixture in this directory.
#
# The fixture is data for tests, never a program: it exists so the schema validators in
# pkg/modelforger and the ingest acceptance rules in pkg/modelmanager/ingest run against a
# checked-in tree. Run it from anywhere; it writes only inside this directory.
#
# Usage: bash pkg/modelforger/testdata/forgevo-output/generate.sh
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"

python3 - <<'PY'
import hashlib
import json
import os

OUTPUT = "forge-output"
VERIFIED = "forge-verified"

# Compatibility envelope: vLLM 0.8.5 on NVIDIA sm_90a. The key's segments are the canonical
# normalized form the operator derives (engine lowercase, engineVersion major.minor).
KEY = "vllm/0.8/nvidia/sm_90a/rmsnorm/" + hashlib.sha256(json.dumps(
    {
        "constAxes": {"hidden_size": 4096},
        "constants": {},
        "inputDtypes": ["bfloat16", "bfloat16"],
        "outputDtypes": ["bfloat16"],
    },
    separators=(",", ":"),
    sort_keys=True,
).encode("utf-8")).hexdigest()[:16]

KERNEL = '''"""Fused RMSNorm over hidden_size=4096 for the synthetic golden fixture."""

import torch
import triton
import triton.language as tl


@triton.jit
def _rmsnorm_kernel(x_ptr, weight_ptr, out_ptr, hidden_size, eps, BLOCK: tl.constexpr):
    row = tl.program_id(0)
    col = tl.arange(0, BLOCK)
    mask = col < hidden_size
    x = tl.load(x_ptr + row * hidden_size + col, mask=mask, other=0.0).to(tl.float32)
    rms = tl.sqrt(tl.sum(x * x, axis=0) / hidden_size + eps)
    weight = tl.load(weight_ptr + col, mask=mask, other=0.0).to(tl.float32)
    tl.store(out_ptr + row * hidden_size + col, (x / rms) * weight, mask=mask)


def rmsnorm(x: torch.Tensor, weight: torch.Tensor, eps: float = 1e-5) -> torch.Tensor:
    """Entry point mapped by dispatch-manifest.json and the solution spec."""
    rows = x.shape[0]
    out = torch.empty_like(x)
    _rmsnorm_kernel[(rows,)](x, weight, out, 4096, eps, BLOCK=4096, num_warps=8)
    return out
'''


def write(path, text):
    raw = text.encode("utf-8")
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "wb") as f:
        f.write(raw)
    return "sha256:" + hashlib.sha256(raw).hexdigest()


def dump(obj):
    return json.dumps(obj, indent=2, sort_keys=True) + "\n"


solution_digest = write(
    os.path.join(OUTPUT, "solutions", "rmsnorm_v1.json"),
    dump(
        {
            "author": "gpustack-fixture",
            "definition": "rmsnorm_hidden4096",
            "description": "Synthetic golden fixture solution: fused RMSNorm, hidden_size=4096, sm_90a.",
            "local_kernel_key": KEY,
            "name": "rmsnorm_v1",
            "sources": [{"path": "kernels/rmsnorm_v1/kernel.py"}],
            "spec": {
                "dependencies": ["torch", "triton"],
                "entry_point": "rmsnorm",
                "language": "triton",
                "target_hardware": ["nvidia:sm_90a"],
            },
        }
    ),
)

library_digest = write(os.path.join(OUTPUT, "kernels", "rmsnorm_v1", "kernel.py"), KERNEL)

trace_digest = write(
    os.path.join(OUTPUT, "traces", "rmsnorm_v1.json"),
    dump(
        {
            "definition": "rmsnorm_hidden4096",
            "evaluation": {
                "correctness": {
                    "allclose_passed": True,
                    "max_abs_error": 0.0001,
                    "max_relative_error": 0.001,
                },
                "environment": {
                    "hardware": "nvidia:sm_90a",
                    "libs": {"torch": "2.5.1", "triton": "3.1.0"},
                },
                "performance": {
                    "latency_ms": 0.08,
                    "reference_latency_ms": 0.1,
                    "speedup_factor": 1.25,
                },
                "status": "PASSED",
                "timestamp": "2026-11-30T00:00:00Z",
            },
            "solution": "rmsnorm_v1",
            "workload": {
                "axes": {"hidden_size": 4096, "num_tokens": 64},
                "call_count": 4,
                "definition": "rmsnorm_hidden4096",
                "inputs": {
                    "weight": {"type": "random"},
                    "x": {"type": "random"},
                },
                "local_kernel_key": KEY,
                "observed_duration_us": 32.1,
                "uuid": "wl-rmsnorm-hidden4096-tokens64",
            },
        }
    ),
)

manifest = {
    "checksums": {
        "kernels/rmsnorm_v1/kernel.py": library_digest,
        "solutions/rmsnorm_v1.json": solution_digest,
        "traces/rmsnorm_v1.json": trace_digest,
    },
    "compatibility": {
        "architecture": "sm_90a",
        "engine": "vLLM",
        "engineVersion": "0.8.5",
        "manufacturer": "nvidia",
    },
    "entries": [
        {
            "baselineLatencyUs": 100.0,
            "definition": "rmsnorm_hidden4096",
            "entrypoint": "rmsnorm",
            "forgedLatencyUs": 80.0,
            "libraryPath": "kernels/rmsnorm_v1/kernel.py",
            "librarySha256": library_digest,
            "localKernelKey": KEY,
            "solutionPath": "solutions/rmsnorm_v1.json",
            "solutionSha256": solution_digest,
            "speedupRatio": 1.25,
            "tracePath": "traces/rmsnorm_v1.json",
            "traceSha256": trace_digest,
        }
    ],
    "schemaVersion": "gpustack-forge-dispatch/v1",
}
manifest_raw = dump(manifest).encode("utf-8")
manifest_path = os.path.join(OUTPUT, "dispatch-manifest.json")
os.makedirs(os.path.dirname(manifest_path), exist_ok=True)
with open(manifest_path, "wb") as f:
    f.write(manifest_raw)
manifest_digest = "sha256:" + hashlib.sha256(manifest_raw).hexdigest()

write(
    os.path.join(VERIFIED, "verification-report.json"),
    dump(
        {
            "dispatchManifestDigest": manifest_digest,
            "entries": [
                {
                    "definition": "rmsnorm_hidden4096",
                    "evaluation": {
                        "correctness": {
                            "allclose_passed": True,
                            "max_abs_error": 0.0001,
                            "max_relative_error": 0.001,
                        },
                        "performance": {
                            "latency_ms": 0.08,
                            "reference_latency_ms": 0.1,
                            "speedup_factor": 1.25,
                        },
                        "status": "PASSED",
                    },
                    "index": 0,
                    "localKernelKey": KEY,
                    "passed": True,
                    "reason": "allclose within atol=0.01 rtol=0.01; speedup 1.25 >= 1.05",
                }
            ],
            "failedCount": 0,
            "overallStatus": "PASSED",
            "passedCount": 1,
            "schemaVersion": "gpustack-forge-verification/v1",
            "thresholds": {"atol": 0.01, "minSpeedupRatio": 1.05, "rtol": 0.01},
        }
    ),
)

print("fixture regenerated: " + os.path.dirname(os.path.abspath(__file__)))
print("kernel key: " + KEY)
PY
