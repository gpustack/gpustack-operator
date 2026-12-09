// Package modelkernelkey implements the canonical single-GPU LocalKernelKey algebra,
// deterministic signature hashing, hardware/engine compatibility matching,
// allowed operator-family registry (including moe_grouped_gemm and capability-gated
// fp8_block_scaled_gemm), and strict exclusion of regular dense GEMM and multi-GPU collective kernels.
package modelkernelkey
