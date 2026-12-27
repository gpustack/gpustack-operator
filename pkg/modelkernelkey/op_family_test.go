package modelkernelkey

import "testing"

func TestAllowedOpFamilies(t *testing.T) {
	allowed := AllowedOpFamilies()
	if len(allowed) != 15 {
		t.Fatalf("AllowedOpFamilies() len = %d, want 15", len(allowed))
	}

	for _, op := range allowed {
		if !IsAllowedOpFamily(op) {
			t.Fatalf("IsAllowedOpFamily(%q) = false, want true", op)
		}
		if err := ValidateOpFamily(op); err != nil {
			t.Fatalf("ValidateOpFamily(%q) unexpected error: %v", op, err)
		}
		cls := ClassifyOp(op)
		if !cls.Allowed() || cls.Excluded() || cls.Category != OpCategoryAllowed || cls.OpFamily != op {
			t.Fatalf("ClassifyOp(%q) = %+v, want allowed", op, cls)
		}
	}

	if IsAllowedOpFamily(OpFamilyFP8BlockScaledGEMM) {
		t.Fatalf("IsAllowedOpFamily(%q) = true without capabilities, want false", OpFamilyFP8BlockScaledGEMM)
	}
	if !IsCapabilityGatedOpFamily(OpFamilyFP8BlockScaledGEMM) {
		t.Fatalf("IsCapabilityGatedOpFamily(%q) = false, want true", OpFamilyFP8BlockScaledGEMM)
	}
	if IsCapabilityGatedOpFamily(OpFamilyMoEGroupedGEMM) {
		t.Fatalf("IsCapabilityGatedOpFamily(%q) = true, want false", OpFamilyMoEGroupedGEMM)
	}
	if IsAllowedOpFamily(OpFamilyDenseGEMV) {
		t.Fatalf("IsAllowedOpFamily(%q) = true without plugin capabilities, want false", OpFamilyDenseGEMV)
	}
	if err := ValidateOpFamily(OpFamilyDenseGEMV); err == nil {
		t.Fatalf("ValidateOpFamily(%q) = nil without plugin capabilities, want error", OpFamilyDenseGEMV)
	}
}

func TestClassifyOpAndExclusions(t *testing.T) {
	cases := []struct {
		name         string
		op           string
		wantCategory OpCategory
		wantExcluded bool
		wantAllowed  bool
	}{
		// Allowed single-GPU op families
		{name: "rmsnorm", op: "rmsnorm", wantCategory: OpCategoryAllowed, wantAllowed: true},
		{name: "fused_add_rmsnorm", op: "fused_add_rmsnorm", wantCategory: OpCategoryAllowed, wantAllowed: true},
		{name: "layernorm", op: "layernorm", wantCategory: OpCategoryAllowed, wantAllowed: true},
		{name: "rope_kv_append", op: "rope_kv_append", wantCategory: OpCategoryAllowed, wantAllowed: true},
		{name: "activation_quant", op: "activation_quant", wantCategory: OpCategoryAllowed, wantAllowed: true},
		{name: "moe_router_topk", op: "moe_router_topk", wantCategory: OpCategoryAllowed, wantAllowed: true},
		{name: "moe_permute_unpermute", op: "moe_permute_unpermute", wantCategory: OpCategoryAllowed, wantAllowed: true},
		{name: "paged_attention", op: "paged_attention", wantCategory: OpCategoryAllowed, wantAllowed: true},
		{name: "ragged_prefill_attention", op: "ragged_prefill_attention", wantCategory: OpCategoryAllowed, wantAllowed: true},
		{name: "mla_local", op: "mla_local", wantCategory: OpCategoryAllowed, wantAllowed: true},
		{name: "linear_attention_recurrent", op: "linear_attention_recurrent", wantCategory: OpCategoryAllowed, wantAllowed: true},
		{name: "speculative_verify", op: "speculative_verify", wantCategory: OpCategoryAllowed, wantAllowed: true},
		{name: "sampling_logits", op: "sampling_logits", wantCategory: OpCategoryAllowed, wantAllowed: true},
		{name: "custom_elementwise_fusion", op: "custom_elementwise_fusion", wantCategory: OpCategoryAllowed, wantAllowed: true},
		{name: "moe_grouped_gemm allowed", op: "moe_grouped_gemm", wantCategory: OpCategoryAllowed, wantAllowed: true},

		// Regular dense GEMM exclusions
		{name: "dense gemm", op: "gemm", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},
		{name: "linear", op: "linear", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},
		{name: "aten linear", op: "aten::linear", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},
		{name: "torch functional linear", op: "torch.nn.functional.linear", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},
		{name: "matmul", op: "matmul", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},
		{name: "bmm", op: "bmm", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},
		{name: "addmm", op: "addmm", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},
		{name: "cublasLtMatmul", op: "cublasLtMatmul", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},
		{name: "cublasGemmEx", op: "cublasGemmEx", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},
		{name: "hipblaslt", op: "hipblaslt_matmul", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},
		{name: "rocblas", op: "rocblas_gemm_ex", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},
		{name: "aten mm", op: "aten::mm", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},
		{name: "aten addmm", op: "aten::addmm", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},
		{name: "aten bmm", op: "aten::bmm", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},
		{name: "cutlass dense gemm", op: "cutlass::gemm::device::Gemm", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},

		// Block-scaled GEMM exclusions (including fp8_block_scaled_gemm when capability is absent)
		{name: "fp8_block_scaled_gemm without capability fails closed", op: "fp8_block_scaled_gemm", wantCategory: OpCategoryExcludedBlockScaledGEMM, wantExcluded: true},
		{name: "fp8_blockwise_gemm", op: "fp8_blockwise_gemm", wantCategory: OpCategoryExcludedBlockScaledGEMM, wantExcluded: true},
		{name: "blockwise generic gemm", op: "w8a8_blockwise_scaled_gemm", wantCategory: OpCategoryExcludedBlockScaledGEMM, wantExcluded: true},
		{name: "mxfp8_gemm", op: "mxfp8_gemm", wantCategory: OpCategoryExcludedBlockScaledGEMM, wantExcluded: true},
		{name: "mxfp8_mm", op: "mxfp8_linear_mm", wantCategory: OpCategoryExcludedBlockScaledGEMM, wantExcluded: true},
		{name: "nvfp4_gemm", op: "nvfp4_gemm", wantCategory: OpCategoryExcludedBlockScaledGEMM, wantExcluded: true},
		{name: "cutlass_block_scaled_gemm", op: "cutlass_block_scaled_gemm", wantCategory: OpCategoryExcludedBlockScaledGEMM, wantExcluded: true},
		{name: "deep_gemm prefix", op: "deep_gemm_fp8_nt", wantCategory: OpCategoryExcludedBlockScaledGEMM, wantExcluded: true},
		{name: "deep_gemm namespace", op: "vllm::deep_gemm_fp8_nt", wantCategory: OpCategoryExcludedBlockScaledGEMM, wantExcluded: true},

		// Multi-GPU collective exclusions
		{name: "nccl kernel", op: "ncclDevKernel_AllReduce_Sum_bf16", wantCategory: OpCategoryExcludedCollective, wantExcluded: true},
		{name: "rccl kernel", op: "rcclKernel_AllGather", wantCategory: OpCategoryExcludedCollective, wantExcluded: true},
		{name: "hccl kernel", op: "hccl_all_reduce", wantCategory: OpCategoryExcludedCollective, wantExcluded: true},
		{name: "all_reduce", op: "all_reduce", wantCategory: OpCategoryExcludedCollective, wantExcluded: true},
		{name: "all_gather", op: "all_gather", wantCategory: OpCategoryExcludedCollective, wantExcluded: true},
		{name: "reduce_scatter", op: "reduce_scatter", wantCategory: OpCategoryExcludedCollective, wantExcluded: true},
		{name: "all_to_all", op: "all_to_all", wantCategory: OpCategoryExcludedCollective, wantExcluded: true},
		{name: "fused_all_reduce", op: "fused_all_reduce", wantCategory: OpCategoryExcludedCollective, wantExcluded: true},
		{name: "fused_all_reduce_rmsnorm must be excluded as collective", op: "flashinfer::fused_all_reduce_rmsnorm", wantCategory: OpCategoryExcludedCollective, wantExcluded: true},
		{name: "alltoall hybrid with moe_grouped_gemm must be excluded as collective", op: "alltoall_moe_grouped_gemm", wantCategory: OpCategoryExcludedCollective, wantExcluded: true},
		{name: "allreduce compact", op: "allreduce", wantCategory: OpCategoryExcludedCollective, wantExcluded: true},
		{name: "allgather compact", op: "allgather", wantCategory: OpCategoryExcludedCollective, wantExcluded: true},
		{name: "alltoall compact", op: "alltoall", wantCategory: OpCategoryExcludedCollective, wantExcluded: true},

		// Additional dense GEMM token forms
		{name: "standalone mm token", op: "custom_mm", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},
		{name: "sgemm substring", op: "cutlass_sgemm_128x128", wantCategory: OpCategoryExcludedDenseGEMM, wantExcluded: true},

		// Unknown / non-canonical names (neither allowed OpFamily nor excluded)
		{name: "unknown op", op: "gamma_scale_kernel", wantCategory: OpCategoryUnknown},
		{name: "fused linear token is not excluded as dense gemm", op: "fused_linear_rmsnorm", wantCategory: OpCategoryUnknown},
		{name: "derived moe_grouped_gemm definition name", op: "moe_grouped_gemm_0123456789abcdef", wantCategory: OpCategoryUnknown},
		{name: "unregistered alias", op: "rms_norm", wantCategory: OpCategoryUnknown},
		{name: "empty", op: "", wantCategory: OpCategoryUnknown},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cls := ClassifyOp(tc.op)
			if cls.Category != tc.wantCategory {
				t.Fatalf("ClassifyOp(%q).Category = %q, want %q", tc.op, cls.Category, tc.wantCategory)
			}
			if cls.Excluded() != tc.wantExcluded {
				t.Fatalf("ClassifyOp(%q).Excluded() = %v, want %v", tc.op, cls.Excluded(), tc.wantExcluded)
			}
			if cls.Allowed() != tc.wantAllowed {
				t.Fatalf("ClassifyOp(%q).Allowed() = %v, want %v", tc.op, cls.Allowed(), tc.wantAllowed)
			}

			excluded, reason := IsExcluded(tc.op)
			if excluded != tc.wantExcluded {
				t.Fatalf("IsExcluded(%q) = %v, want %v", tc.op, excluded, tc.wantExcluded)
			}
			if excluded && reason == "" {
				t.Fatalf("IsExcluded(%q) returned empty reason", tc.op)
			}

			err := ValidateOpFamily(tc.op)
			if tc.wantAllowed && err != nil {
				t.Fatalf("ValidateOpFamily(%q) unexpected error: %v", tc.op, err)
			}
			if !tc.wantAllowed && err == nil {
				t.Fatalf("ValidateOpFamily(%q) expected error, got nil", tc.op)
			}
		})
	}
}

func TestFilterConstAxes(t *testing.T) {
	in := map[string]int64{
		"hidden_size":       4096,
		"head_dim":          128,
		"num_heads_local":   8,
		"batch_size":        16,
		"seq_len":           1024,
		"num_tokens":        2048,
		"num_seqs":          4,
		"max_seq_len":       4096,
		"page_size":         16,
		"num_experts_local": 32,
	}

	got, err := FilterConstAxes(in)
	if err != nil {
		t.Fatalf("FilterConstAxes unexpected error: %v", err)
	}
	want := map[string]int64{
		"hidden_size":       4096,
		"head_dim":          128,
		"num_heads_local":   8,
		"page_size":         16,
		"num_experts_local": 32,
	}
	if len(got) != len(want) {
		t.Fatalf("FilterConstAxes len = %d, want %d (got=%v)", len(got), len(want), got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("FilterConstAxes[%q] = %d, want %d", k, got[k], v)
		}
	}

	if _, err := FilterConstAxes(map[string]int64{" ": 1}); err == nil {
		t.Fatal("FilterConstAxes with empty key expected error, got nil")
	}
	if err := ValidateOpFamily("RMSNorm"); err == nil {
		t.Fatal("ValidateOpFamily uppercase expected error, got nil")
	}
	if err := ValidateOpFamily(" rmsnorm "); err == nil {
		t.Fatal("ValidateOpFamily whitespace expected error, got nil")
	}
}

func TestFP8BlockScaledGEMMCapabilityAndArchGating(t *testing.T) {
	cases := []struct {
		name         string
		caps         OpCapabilities
		wantArchOK   bool
		wantAllowed  bool
		wantFamilyCt int
	}{
		{
			name:         "nvidia sm_90a with boolean capability",
			caps:         OpCapabilities{Manufacturer: "nvidia", Arch: "sm_90a", FP8BlockScaledGEMM: true},
			wantArchOK:   true,
			wantAllowed:  true,
			wantFamilyCt: 16,
		},
		{
			name:         "nvidia sm_100a with hook capability map",
			caps:         OpCapabilities{Manufacturer: "NVIDIA", Arch: "SM_100A", OpHooks: map[string]string{"fp8_block_scaled_gemm": "serving_hooked"}},
			wantArchOK:   true,
			wantAllowed:  true,
			wantFamilyCt: 16,
		},
		{
			name:         "amd gfx942 with target features and capability",
			caps:         OpCapabilities{Manufacturer: "amd", Arch: "gfx942:sramecc+:xnack-", FP8BlockScaledGEMM: true},
			wantArchOK:   true,
			wantAllowed:  true,
			wantFamilyCt: 16,
		},
		{
			name:         "amd gfx950 with capability",
			caps:         OpCapabilities{Manufacturer: "amd", Arch: "gfx950", FP8BlockScaledGEMM: true},
			wantArchOK:   true,
			wantAllowed:  true,
			wantFamilyCt: 16,
		},
		{
			name:         "supported arch sm_90a but capability absent fails closed",
			caps:         OpCapabilities{Manufacturer: "nvidia", Arch: "sm_90a"},
			wantArchOK:   true,
			wantAllowed:  false,
			wantFamilyCt: 15,
		},
		{
			name:         "supported arch gfx942 but hook is no-production-hook fails closed",
			caps:         OpCapabilities{Manufacturer: "amd", Arch: "gfx942", OpHooks: map[string]string{"fp8_block_scaled_gemm": "no-production-hook"}},
			wantArchOK:   true,
			wantAllowed:  false,
			wantFamilyCt: 15,
		},
		{
			name:         "future arch sm_120 with capability is admitted (no closed arch wall)",
			caps:         OpCapabilities{Manufacturer: "nvidia", Arch: "sm_120", FP8BlockScaledGEMM: true},
			wantArchOK:   true,
			wantAllowed:  true,
			wantFamilyCt: 16,
		},
		{
			name:         "arch sm_89 with capability is admitted",
			caps:         OpCapabilities{Manufacturer: "nvidia", Arch: "sm_89", FP8BlockScaledGEMM: true},
			wantArchOK:   true,
			wantAllowed:  true,
			wantFamilyCt: 16,
		},
		{
			name:         "amd gfx1201 with capability is admitted",
			caps:         OpCapabilities{Manufacturer: "amd", Arch: "gfx1201", FP8BlockScaledGEMM: true},
			wantArchOK:   true,
			wantAllowed:  true,
			wantFamilyCt: 16,
		},
		{
			name:         "mismatched manufacturer amd with sm_90a fails closed",
			caps:         OpCapabilities{Manufacturer: "amd", Arch: "sm_90a", FP8BlockScaledGEMM: true},
			wantArchOK:   false,
			wantAllowed:  false,
			wantFamilyCt: 15,
		},
		{
			name:         "missing arch with capability fails closed",
			caps:         OpCapabilities{Manufacturer: "nvidia", Arch: "", FP8BlockScaledGEMM: true},
			wantArchOK:   false,
			wantAllowed:  false,
			wantFamilyCt: 15,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if gotArch := SupportsFP8BlockScaledGEMMArch(tc.caps.Manufacturer, tc.caps.Arch); gotArch != tc.wantArchOK {
				t.Fatalf("SupportsFP8BlockScaledGEMMArch(%q, %q) = %v, want %v",
					tc.caps.Manufacturer, tc.caps.Arch, gotArch, tc.wantArchOK)
			}
			if gotAllow := tc.caps.AllowsFP8BlockScaledGEMM(); gotAllow != tc.wantAllowed {
				t.Fatalf("caps.AllowsFP8BlockScaledGEMM() = %v, want %v", gotAllow, tc.wantAllowed)
			}
			families := AllowedOpFamiliesWithCapabilities(tc.caps)
			if len(families) != tc.wantFamilyCt {
				t.Fatalf("AllowedOpFamiliesWithCapabilities len = %d, want %d", len(families), tc.wantFamilyCt)
			}
			if got := IsAllowedOpFamilyWithCapabilities(OpFamilyFP8BlockScaledGEMM, tc.caps); got != tc.wantAllowed {
				t.Fatalf("IsAllowedOpFamilyWithCapabilities = %v, want %v", got, tc.wantAllowed)
			}

			cls := ClassifyOpWithCapabilities(OpFamilyFP8BlockScaledGEMM, tc.caps)
			if cls.Allowed() != tc.wantAllowed {
				t.Fatalf("ClassifyOpWithCapabilities.Allowed() = %v, want %v (cls=%+v)", cls.Allowed(), tc.wantAllowed, cls)
			}
			if cls.Excluded() == tc.wantAllowed {
				t.Fatalf("ClassifyOpWithCapabilities.Excluded() = %v, want %v (cls=%+v)", cls.Excluded(), !tc.wantAllowed, cls)
			}

			excluded, reason := IsExcludedWithCapabilities(OpFamilyFP8BlockScaledGEMM, tc.caps)
			if excluded == tc.wantAllowed {
				t.Fatalf("IsExcludedWithCapabilities = %v, want %v", excluded, !tc.wantAllowed)
			}
			if excluded && reason == "" {
				t.Fatal("expected non-empty exclusion reason when gated off")
			}

			err := ValidateOpFamilyWithCapabilities(OpFamilyFP8BlockScaledGEMM, tc.caps)
			if tc.wantAllowed && err != nil {
				t.Fatalf("ValidateOpFamilyWithCapabilities unexpected error: %v", err)
			}
			if !tc.wantAllowed && err == nil {
				t.Fatal("ValidateOpFamilyWithCapabilities expected error, got nil")
			}

			// Dense GEMMs, non-allowlisted block-scaled GEMMs, and collectives must stay excluded even when capabilities are enabled.
			for _, stillExcluded := range []string{
				"gemm", "matmul", "linear", "aten::linear", "cublasLtMatmul",
				"fp8_blockwise_gemm", "mxfp8_gemm", "nvfp4_gemm", "deep_gemm_fp8_nt", "block_scaled_gemm",
				"all_reduce", "allreduce", "all_gather", "allgather", "all_to_all", "alltoall",
				"nccl_fp8_block_scaled_gemm",
			} {
				ex, _ := IsExcludedWithCapabilities(stillExcluded, tc.caps)
				if !ex {
					t.Fatalf("expected %q to remain excluded under caps %+v", stillExcluded, tc.caps)
				}
			}
		})
	}
}

func TestCaptureUnitOpFamiliesAndHostSyncExclusions(t *testing.T) {
	for _, op := range []string{OpFamilyCustomOp, OpFamilyFXSubgraph} {
		if IsAllowedOpFamily(op) {
			t.Fatalf("IsAllowedOpFamily(%q) = true without capabilities, want false", op)
		}
		if !IsCapabilityGatedOpFamily(op) {
			t.Fatalf("IsCapabilityGatedOpFamily(%q) = false, want true", op)
		}
		if !IsCaptureUnitOpFamily(op) {
			t.Fatalf("IsCaptureUnitOpFamily(%q) = false, want true", op)
		}
		if err := ValidateOpFamily(op); err == nil {
			t.Fatalf("ValidateOpFamily(%q) expected fail-closed error, got nil", op)
		}
	}

	cases := []struct {
		name         string
		op           string
		caps         OpCapabilities
		wantAllowed  bool
		wantFamilyCt int
	}{
		{
			name:         "custom_op admitted when AllowCaptureUnits is true",
			op:           OpFamilyCustomOp,
			caps:         OpCapabilities{AllowCaptureUnits: true},
			wantAllowed:  true,
			wantFamilyCt: 18,
		},
		{
			name:         "fx_subgraph admitted when AllowCaptureUnits is true",
			op:           OpFamilyFXSubgraph,
			caps:         OpCapabilities{AllowCaptureUnits: true},
			wantAllowed:  true,
			wantFamilyCt: 18,
		},
		{
			name:         "custom_op admitted via OpHooks",
			op:           OpFamilyCustomOp,
			caps:         OpCapabilities{OpHooks: map[string]string{OpFamilyCustomOp: "serving_hooked"}},
			wantAllowed:  true,
			wantFamilyCt: 16,
		},
		{
			name:         "fx_subgraph denied when only custom_op hook enabled",
			op:           OpFamilyFXSubgraph,
			caps:         OpCapabilities{OpHooks: map[string]string{OpFamilyCustomOp: "serving_hooked"}},
			wantAllowed:  false,
			wantFamilyCt: 16,
		},
		{
			name:         "custom_op denied with empty capabilities",
			op:           OpFamilyCustomOp,
			caps:         OpCapabilities{},
			wantAllowed:  false,
			wantFamilyCt: 15,
		},
		{
			name:         "fx_subgraph denied with empty capabilities",
			op:           OpFamilyFXSubgraph,
			caps:         OpCapabilities{},
			wantAllowed:  false,
			wantFamilyCt: 15,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAllowedOpFamilyWithCapabilities(tc.op, tc.caps); got != tc.wantAllowed {
				t.Fatalf("IsAllowedOpFamilyWithCapabilities(%q) = %v, want %v", tc.op, got, tc.wantAllowed)
			}
			if got := len(AllowedOpFamiliesWithCapabilities(tc.caps)); got != tc.wantFamilyCt {
				t.Fatalf("AllowedOpFamiliesWithCapabilities len = %d, want %d", got, tc.wantFamilyCt)
			}
			cls := ClassifyOpWithCapabilities(tc.op, tc.caps)
			if cls.Allowed() != tc.wantAllowed {
				t.Fatalf("ClassifyOpWithCapabilities(%q).Allowed() = %v, want %v", tc.op, cls.Allowed(), tc.wantAllowed)
			}
			err := ValidateOpFamilyWithCapabilities(tc.op, tc.caps)
			if tc.wantAllowed && err != nil {
				t.Fatalf("ValidateOpFamilyWithCapabilities(%q) unexpected error: %v", tc.op, err)
			}
			if !tc.wantAllowed && err == nil {
				t.Fatalf("ValidateOpFamilyWithCapabilities(%q) expected error, got nil", tc.op)
			}
		})
	}

	// Host-sync, collective, and dense-GEMM operators must remain fail-closed even when AllowCaptureUnits is true.
	captureCaps := OpCapabilities{Manufacturer: "nvidia", Arch: "sm_90a", AllowCaptureUnits: true}
	excludedCases := []struct {
		op           string
		wantCategory OpCategory
	}{
		{op: "aten::item", wantCategory: OpCategoryExcludedHostSync},
		{op: "aten::item.default", wantCategory: OpCategoryExcludedHostSync},
		{op: "aten._local_scalar_dense", wantCategory: OpCategoryExcludedHostSync},
		{op: "aten::nonzero", wantCategory: OpCategoryExcludedHostSync},
		{op: "aten::nonzero.default", wantCategory: OpCategoryExcludedHostSync},
		{op: "torch.cuda.synchronize", wantCategory: OpCategoryExcludedHostSync},
		{op: "cudaMemcpy", wantCategory: OpCategoryExcludedHostSync},
		{op: "hipMemcpy", wantCategory: OpCategoryExcludedHostSync},
		{op: "memcpy_d2h", wantCategory: OpCategoryExcludedHostSync},
		{op: "tensor_h2d_copy", wantCategory: OpCategoryExcludedHostSync},
		{op: "nccl_all_reduce", wantCategory: OpCategoryExcludedCollective},
		{op: "aten::mm", wantCategory: OpCategoryExcludedDenseGEMM},
		{op: "cublasLtMatmul", wantCategory: OpCategoryExcludedDenseGEMM},
	}
	for _, tc := range excludedCases {
		cls := ClassifyOpWithCapabilities(tc.op, captureCaps)
		if cls.Category != tc.wantCategory || !cls.Excluded() || cls.Allowed() {
			t.Fatalf("ClassifyOpWithCapabilities(%q) = %+v, want excluded category %q", tc.op, cls, tc.wantCategory)
		}
	}

	// Async device copies and distinct operator names must not be falsely matched as host-sync.
	for _, nonSyncOp := range []string{"cudaMemcpyAsync", "hipMemcpyAsync", "aten::nonzero_numpy"} {
		cls := ClassifyOpWithCapabilities(nonSyncOp, captureCaps)
		if cls.Category == OpCategoryExcludedHostSync {
			t.Fatalf("ClassifyOpWithCapabilities(%q) falsely excluded as host-sync: %+v", nonSyncOp, cls)
		}
	}

	// Plugin mode (AllowCaptureUnits=true) accepts arbitrary valid non-excluded snake_case op slugs.
	for _, slug := range []string{"situ_and_mul", "mla_absorb_decode", "nvfp4_moe_experts"} {
		cls := ClassifyOpWithCapabilities(slug, captureCaps)
		if !cls.Allowed() || cls.OpFamily != slug {
			t.Fatalf("ClassifyOpWithCapabilities(%q, captureCaps) = %+v, want allowed", slug, cls)
		}
		if err := ValidateOpFamilyWithCapabilities(slug, captureCaps); err != nil {
			t.Fatalf("ValidateOpFamilyWithCapabilities(%q, captureCaps) unexpected err: %v", slug, err)
		}
	}

	// Degenerate plugin slugs with trailing or consecutive underscores must be rejected.
	for _, badSlug := range []string{"a_", "custom__op", "op__v2_"} {
		cls := ClassifyOpWithCapabilities(badSlug, captureCaps)
		if cls.Allowed() {
			t.Fatalf("ClassifyOpWithCapabilities(%q, captureCaps) unexpectedly allowed: %+v", badSlug, cls)
		}
		if err := ValidateOpFamilyWithCapabilities(badSlug, captureCaps); err == nil {
			t.Fatalf("ValidateOpFamilyWithCapabilities(%q, captureCaps) expected error, got nil", badSlug)
		}
	}
}

func TestPrecisionAgnosticGroupedAndBlockScaledGEMMAdmission(t *testing.T) {
	captureCaps := OpCapabilities{Manufacturer: "nvidia", Arch: "sm_100a", AllowCaptureUnits: true}

	// Precision-agnostic grouped MoE and block-scaled GEMM targets admit in plugin mode with zero enum churn.
	admittedTargets := []string{
		"vllm::cutlass_fp4_moe_mm",
		"sgl_kernel::fp8_blockwise_scaled_grouped_mm",
		"mxfp4_grouped_gemm",
		"nvfp4_grouped_gemm",
		"mxfp8_moe_gemm",
		"int4_grouped_mm",
		"fp8_blockwise_gemm",
		"mxfp8_gemm",
		"nvfp4_gemm",
		"mxfp4_gemm",
		"block_scaled_gemm",
		"vllm::deep_gemm_fp8_nt",
	}
	for _, op := range admittedTargets {
		if excluded, reason := IsExcludedWithCapabilities(op, captureCaps); excluded {
			t.Fatalf("IsExcludedWithCapabilities(%q, captureCaps) = true (%s), want false", op, reason)
		}
	}

	// Collectives, host-sync, vendor dense BLAS, and unqualified dense GEMMs stay hard-excluded even with AllowCaptureUnits.
	hardExcluded := []struct {
		op           string
		wantCategory OpCategory
	}{
		{op: "nccl_cutlass_fp4_moe_mm", wantCategory: OpCategoryExcludedCollective},
		{op: "alltoall_moe_grouped_gemm", wantCategory: OpCategoryExcludedCollective},
		{op: "c10d::allreduce_", wantCategory: OpCategoryExcludedCollective},
		{op: "aten::item", wantCategory: OpCategoryExcludedHostSync},
		{op: "torch.ops.aten.item.default", wantCategory: OpCategoryExcludedHostSync},
		{op: "torch.ops.aten.nonzero.default", wantCategory: OpCategoryExcludedHostSync},
		{op: "torch.ops.aten.tolist.default", wantCategory: OpCategoryExcludedHostSync},
		{op: "torch.ops.aten.cpu.default", wantCategory: OpCategoryExcludedHostSync},
		{op: "cublas_moe_gemm", wantCategory: OpCategoryExcludedDenseGEMM},
		{op: "cublasLtMatmul", wantCategory: OpCategoryExcludedDenseGEMM},
		{op: "rocblas_gemm_ex", wantCategory: OpCategoryExcludedDenseGEMM},
		{op: "torch.ops.aten.mm.default", wantCategory: OpCategoryExcludedDenseGEMM},
		{op: "aten.addmm.default", wantCategory: OpCategoryExcludedDenseGEMM},
		{op: "aten::linear", wantCategory: OpCategoryExcludedDenseGEMM},
		{op: "cutlass::gemm::device::Gemm", wantCategory: OpCategoryExcludedDenseGEMM},
		{op: "custom_mm", wantCategory: OpCategoryExcludedDenseGEMM},
		{op: "aten::_scaled_mm", wantCategory: OpCategoryExcludedDenseGEMM},
	}
	for _, tc := range hardExcluded {
		cls := ClassifyOpWithCapabilities(tc.op, captureCaps)
		if cls.Category != tc.wantCategory || !cls.Excluded() {
			t.Fatalf("ClassifyOpWithCapabilities(%q, captureCaps) = %+v, want excluded %q", tc.op, cls, tc.wantCategory)
		}
	}

	// Invalid manufacturer/arch pairing still fails closed for fp8_block_scaled_gemm even when AllowCaptureUnits is set.
	badArchCaps := OpCapabilities{Manufacturer: "amd", Arch: "sm_90a", AllowCaptureUnits: true}
	if cls := ClassifyOpWithCapabilities(OpFamilyFP8BlockScaledGEMM, badArchCaps); cls.Allowed() {
		t.Fatalf("ClassifyOpWithCapabilities(%q, badArchCaps) unexpectedly allowed: %+v", OpFamilyFP8BlockScaledGEMM, cls)
	}
}

func TestMoEFusedBlockCapabilityGating(t *testing.T) {
	if IsAllowedOpFamily(OpFamilyMoEFusedBlock) {
		t.Fatalf("IsAllowedOpFamily(%q) = true without capabilities, want false", OpFamilyMoEFusedBlock)
	}
	if !IsCapabilityGatedOpFamily(OpFamilyMoEFusedBlock) {
		t.Fatalf("IsCapabilityGatedOpFamily(%q) = false, want true", OpFamilyMoEFusedBlock)
	}
	if err := ValidateOpFamily(OpFamilyMoEFusedBlock); err == nil {
		t.Fatalf("ValidateOpFamily(%q) expected fail-closed error, got nil", OpFamilyMoEFusedBlock)
	}

	cases := []struct {
		name         string
		caps         OpCapabilities
		wantAllowed  bool
		wantFamilyCt int
	}{
		{
			name:         "admitted when MoEFusedBlock is true",
			caps:         OpCapabilities{MoEFusedBlock: true},
			wantAllowed:  true,
			wantFamilyCt: 16,
		},
		{
			name:         "admitted via OpHooks serving_hooked",
			caps:         OpCapabilities{OpHooks: map[string]string{OpFamilyMoEFusedBlock: "serving_hooked"}},
			wantAllowed:  true,
			wantFamilyCt: 16,
		},
		{
			name:         "admitted when AllowCaptureUnits is true",
			caps:         OpCapabilities{AllowCaptureUnits: true},
			wantAllowed:  true,
			wantFamilyCt: 18,
		},
		{
			name:         "admitted alongside FP8BlockScaledGEMM",
			caps:         OpCapabilities{Manufacturer: "nvidia", Arch: "sm_90a", FP8BlockScaledGEMM: true, MoEFusedBlock: true},
			wantAllowed:  true,
			wantFamilyCt: 17,
		},
		{
			name:         "denied when OpHooks disabled",
			caps:         OpCapabilities{OpHooks: map[string]string{OpFamilyMoEFusedBlock: "no-production-hook"}},
			wantAllowed:  false,
			wantFamilyCt: 15,
		},
		{
			name:         "denied with empty capabilities",
			caps:         OpCapabilities{},
			wantAllowed:  false,
			wantFamilyCt: 15,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.caps.AllowsMoEFusedBlock(); got != tc.wantAllowed {
				t.Fatalf("caps.AllowsMoEFusedBlock() = %v, want %v", got, tc.wantAllowed)
			}
			if got := IsAllowedOpFamilyWithCapabilities(OpFamilyMoEFusedBlock, tc.caps); got != tc.wantAllowed {
				t.Fatalf("IsAllowedOpFamilyWithCapabilities(%q) = %v, want %v", OpFamilyMoEFusedBlock, got, tc.wantAllowed)
			}
			if got := len(AllowedOpFamiliesWithCapabilities(tc.caps)); got != tc.wantFamilyCt {
				t.Fatalf("AllowedOpFamiliesWithCapabilities len = %d, want %d", got, tc.wantFamilyCt)
			}
			cls := ClassifyOpWithCapabilities(OpFamilyMoEFusedBlock, tc.caps)
			if cls.Allowed() != tc.wantAllowed {
				t.Fatalf("ClassifyOpWithCapabilities(%q).Allowed() = %v, want %v (cls=%+v)", OpFamilyMoEFusedBlock, cls.Allowed(), tc.wantAllowed, cls)
			}
			err := ValidateOpFamilyWithCapabilities(OpFamilyMoEFusedBlock, tc.caps)
			if tc.wantAllowed && err != nil {
				t.Fatalf("ValidateOpFamilyWithCapabilities(%q) unexpected error: %v", OpFamilyMoEFusedBlock, err)
			}
			if !tc.wantAllowed && err == nil {
				t.Fatalf("ValidateOpFamilyWithCapabilities(%q) expected error, got nil", OpFamilyMoEFusedBlock)
			}
		})
	}

	if cls := ClassifyOpWithCapabilities("moe_fused_block_0123456789abcdef", OpCapabilities{MoEFusedBlock: true}); cls.Category != OpCategoryUnknown {
		t.Fatalf("derived moe_fused_block identifier = %+v, want unknown", cls)
	}
	if cls := ClassifyOpWithCapabilities("alltoall_moe_fused_block", OpCapabilities{MoEFusedBlock: true, AllowCaptureUnits: true}); cls.Category != OpCategoryExcludedCollective {
		t.Fatalf("collective hybrid moe_fused_block = %+v, want excluded_collective", cls)
	}
}
