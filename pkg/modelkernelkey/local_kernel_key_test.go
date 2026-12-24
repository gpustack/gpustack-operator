package modelkernelkey

import (
	"math"
	"testing"
)

func TestBuildParseFormatRoundTripAndHashing(t *testing.T) {
	baseSpec := BuildSpec{
		Engine:        "vLLM",
		EngineVersion: "0.34.0+cu128",
		Manufacturer:  "NVIDIA",
		Arch:          "sm_90a",
		OpFamily:      OpFamilyRMSNorm,
		ConstAxes: map[string]int64{
			"hidden_size": 4096,
			"head_dim":    128,
		},
		VarAxes: map[string]int64{
			"batch_size": 16,
			"seq_len":    512,
			"num_tokens": 8192,
		},
		InputDtypes:  []string{"bfloat16", "bfloat16"},
		OutputDtypes: []string{"bfloat16"},
		Constants: map[string]any{
			"eps":       1e-6,
			"is_causal": false,
			"nested": map[string]any{
				"tags": []any{"a", map[string]string{"k": "v"}},
				"list": []string{"x", "y"},
			},
		},
	}

	k1, err := Build(baseSpec)
	if err != nil {
		t.Fatalf("Build(baseSpec) unexpected error: %v", err)
	}
	if len(k1.SignatureHash16) != 16 {
		t.Fatalf("SignatureHash16 len = %d, want 16", len(k1.SignatureHash16))
	}

	formatted, err := k1.Format()
	if err != nil {
		t.Fatalf("Format() unexpected error: %v", err)
	}
	wantPrefix := "vllm/0.34/nvidia/sm_90a/rmsnorm/"
	if formatted != wantPrefix+k1.SignatureHash16 {
		t.Fatalf("Format() = %q, want prefix %q + hash", formatted, wantPrefix)
	}
	if k1.String() != formatted {
		t.Fatalf("String() = %q, want %q", k1.String(), formatted)
	}

	parsed, err := Parse(formatted)
	if err != nil {
		t.Fatalf("Parse(%q) unexpected error: %v", formatted, err)
	}
	if err := parsed.Validate(); err != nil {
		t.Fatalf("parsed.Validate() unexpected error: %v", err)
	}
	reformatted, err := Format(parsed)
	if err != nil {
		t.Fatalf("Format(parsed) unexpected error: %v", err)
	}
	if reformatted != formatted {
		t.Fatalf("round-trip Format(Parse(%q)) = %q", formatted, reformatted)
	}

	t.Run("dynamic var-axis invariance", func(t *testing.T) {
		varied := baseSpec
		varied.VarAxes = map[string]int64{
			"batch_size": 128,
			"seq_len":    4096,
			"num_tokens": 32768,
		}
		// Even if dynamic var axes are accidentally placed in ConstAxes, hashing ignores them.
		varied.ConstAxes = map[string]int64{
			"hidden_size": 4096,
			"head_dim":    128,
			"batch_size":  128,
			"seq_len":     4096,
			"num_tokens":  32768,
		}
		k2, err := Build(varied)
		if err != nil {
			t.Fatalf("Build(varied) unexpected error: %v", err)
		}
		if k2.SignatureHash16 != k1.SignatureHash16 || k2.String() != k1.String() {
			t.Fatalf("var-axis change mutated key: got %q, want %q", k2.String(), k1.String())
		}
	})

	t.Run("TP/EP local shard dimension changes produce distinct keys", func(t *testing.T) {
		tp1Spec := BuildSpec{
			Engine:        "vLLM",
			EngineVersion: "0.34.0",
			Manufacturer:  "nvidia",
			Arch:          "sm_90a",
			OpFamily:      OpFamilyPagedAttention,
			ConstAxes: map[string]int64{
				"num_heads_local":    32,
				"num_kv_heads_local": 8,
				"head_dim":           128,
				"page_size":          16,
			},
			InputDtypes:  []string{"bfloat16", "bfloat16", "bfloat16"},
			OutputDtypes: []string{"bfloat16"},
		}
		tp2Spec := tp1Spec
		tp2Spec.ConstAxes = map[string]int64{
			"num_heads_local":    16,
			"num_kv_heads_local": 4,
			"head_dim":           128,
			"page_size":          16,
		}

		kTP1, err := Build(tp1Spec)
		if err != nil {
			t.Fatalf("Build(tp1Spec) error: %v", err)
		}
		kTP2, err := Build(tp2Spec)
		if err != nil {
			t.Fatalf("Build(tp2Spec) error: %v", err)
		}
		if kTP1.SignatureHash16 == kTP2.SignatureHash16 {
			t.Fatalf("TP1 and TP2 local shard keys collided: %q", kTP1.String())
		}

		ep1Spec := BuildSpec{
			Engine:        "SGLang",
			EngineVersion: "0.5.15.post1+rocm6.3",
			Manufacturer:  "amd",
			Arch:          "gfx942",
			OpFamily:      OpFamilyMoEPermuteUnpermute,
			ConstAxes: map[string]int64{
				"hidden_size":       4096,
				"num_experts_local": 64,
				"top_k":             8,
			},
			InputDtypes:  []string{"bfloat16"},
			OutputDtypes: []string{"bfloat16"},
		}
		ep4Spec := ep1Spec
		ep4Spec.ConstAxes = map[string]int64{
			"hidden_size":       4096,
			"num_experts_local": 16,
			"top_k":             8,
		}

		kEP1, err := Build(ep1Spec)
		if err != nil {
			t.Fatalf("Build(ep1Spec) error: %v", err)
		}
		kEP4, err := Build(ep4Spec)
		if err != nil {
			t.Fatalf("Build(ep4Spec) error: %v", err)
		}
		if kEP1.SignatureHash16 == kEP4.SignatureHash16 {
			t.Fatalf("EP1 and EP4 local shard keys collided: %q", kEP1.String())
		}
	})

	t.Run("nil vs empty collections produce identical signatureHash16", func(t *testing.T) {
		hNil, err := ComputeSignatureHash(nil, nil, nil, nil)
		if err != nil {
			t.Fatalf("ComputeSignatureHash(nil...) error: %v", err)
		}
		hEmpty, err := ComputeSignatureHash(map[string]int64{}, []string{}, []string{}, map[string]any{})
		if err != nil {
			t.Fatalf("ComputeSignatureHash(empty...) error: %v", err)
		}
		if hNil != hEmpty {
			t.Fatalf("nil hash %q != empty hash %q", hNil, hEmpty)
		}
	})

	t.Run("input dtype order matters", func(t *testing.T) {
		hA, err := ComputeSignatureHash(nil, []string{"bfloat16", "float32"}, []string{"bfloat16"}, nil)
		if err != nil {
			t.Fatalf("ComputeSignatureHash error: %v", err)
		}
		hB, err := ComputeSignatureHash(nil, []string{"float32", "bfloat16"}, []string{"bfloat16"}, nil)
		if err != nil {
			t.Fatalf("ComputeSignatureHash error: %v", err)
		}
		if hA == hB {
			t.Fatalf("swapped input dtypes produced identical hash %q", hA)
		}
	})
}

func TestPatchVersionSharingAndMinorOrPrereleaseIsolation(t *testing.T) {
	specFor := func(ver string) BuildSpec {
		return BuildSpec{
			Engine:        "vLLM",
			EngineVersion: ver,
			Manufacturer:  "nvidia",
			Arch:          "sm_90a",
			OpFamily:      OpFamilyRMSNorm,
			ConstAxes:     map[string]int64{"hidden_size": 4096},
			InputDtypes:   []string{"bfloat16"},
			OutputDtypes:  []string{"bfloat16"},
		}
	}

	k085, err := Build(specFor("0.8.5"))
	if err != nil {
		t.Fatalf("Build(0.8.5) error: %v", err)
	}
	k086, err := Build(specFor("0.8.6"))
	if err != nil {
		t.Fatalf("Build(0.8.6) error: %v", err)
	}
	if k085.String() != k086.String() {
		t.Fatalf("0.8.5 key %q != 0.8.6 key %q", k085.String(), k086.String())
	}
	if k085.EngineVersion != "0.8" {
		t.Fatalf("0.8.5 EngineVersion = %q, want 0.8", k085.EngineVersion)
	}

	parsed08, err := Parse(k085.String())
	if err != nil {
		t.Fatalf("Parse(%q) error: %v", k085.String(), err)
	}
	for _, targetVer := range []string{"0.8", "0.8.5", "0.8.6", "v0.8.6+cu128"} {
		target := CompatibilityTarget{
			Engine:        "vLLM",
			EngineVersion: targetVer,
			Manufacturer:  "nvidia",
			Arch:          "sm_90a",
		}
		if err := MatchCompatibility(parsed08, target); err != nil {
			t.Fatalf("MatchCompatibility(%q, %q) unexpected error: %v", parsed08.String(), targetVer, err)
		}
	}

	k090, err := Build(specFor("0.9.0"))
	if err != nil {
		t.Fatalf("Build(0.9.0) error: %v", err)
	}
	if k090.String() == k085.String() {
		t.Fatalf("minor bump 0.9.0 collided with 0.8.5: %q", k090.String())
	}
	if err := MatchCompatibility(parsed08, CompatibilityTarget{
		Engine: "vLLM", EngineVersion: "0.9.0", Manufacturer: "nvidia", Arch: "sm_90a",
	}); err == nil {
		t.Fatal("expected 0.8.5 key not to match 0.9.0 target")
	}

	k090rc1, err := Build(specFor("0.9.0rc1"))
	if err != nil {
		t.Fatalf("Build(0.9.0rc1) error: %v", err)
	}
	if k090rc1.String() == k090.String() {
		t.Fatalf("pre-release 0.9.0rc1 collided with 0.9.0: %q", k090rc1.String())
	}
	if err := MatchCompatibility(k090, CompatibilityTarget{
		Engine: "vLLM", EngineVersion: "0.9.0rc1", Manufacturer: "nvidia", Arch: "sm_90a",
	}); err == nil {
		t.Fatal("expected 0.9.0 key not to match 0.9.0rc1 target")
	}
	if err := MatchCompatibility(k090rc1, CompatibilityTarget{
		Engine: "vLLM", EngineVersion: "0.9.0", Manufacturer: "nvidia", Arch: "sm_90a",
	}); err == nil {
		t.Fatal("expected 0.9.0rc1 key not to match 0.9.0 target")
	}
}

func TestParseAndValidateErrors(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantErr bool
	}{
		{name: "valid canonical nvidia", raw: "vllm/0.34/nvidia/sm_90a/rmsnorm/0123456789abcdef"},
		{name: "valid canonical amd", raw: "sglang/0.5/amd/gfx942/paged_attention/fedcba9876543210"},
		{name: "valid canonical ascend", raw: "vllm/0.32/ascend/910b/mla_local/0011223344556677"},
		{name: "valid canonical prerelease", raw: "vllm/0.9rc1/nvidia/sm_90a/rmsnorm/0123456789abcdef"},
		{name: "empty key", raw: "", wantErr: true},
		{name: "too few segments", raw: "vllm/0.34/nvidia/sm_90a/rmsnorm", wantErr: true},
		{name: "too many segments", raw: "vllm/0.34/nvidia/sm_90a/rmsnorm/0123456789abcdef/extra", wantErr: true},
		{name: "non-canonical engine casing", raw: "vLLM/0.34/nvidia/sm_90a/rmsnorm/0123456789abcdef", wantErr: true},
		{name: "unnormalized patch engineVersion", raw: "vllm/0.8.5/nvidia/sm_90a/rmsnorm/0123456789abcdef", wantErr: true},
		{name: "unnormalized engineVersion build suffix", raw: "vllm/0.34+cu128/nvidia/sm_90a/rmsnorm/0123456789abcdef", wantErr: true},
		{name: "unknown manufacturer", raw: "vllm/0.34/unknown/sm_90a/rmsnorm/0123456789abcdef", wantErr: true},
		{name: "unnormalized nvidia arch", raw: "vllm/0.34/nvidia/9.0/rmsnorm/0123456789abcdef", wantErr: true},
		{name: "rejected dense gemm", raw: "vllm/0.34/nvidia/sm_90a/gemm/0123456789abcdef", wantErr: true},
		{name: "rejected block-scaled gemm", raw: "vllm/0.34/nvidia/sm_90a/nvfp4_gemm/0123456789abcdef", wantErr: true},
		{name: "rejected collective", raw: "vllm/0.34/nvidia/sm_90a/all_reduce/0123456789abcdef", wantErr: true},
		{name: "uppercase hex in signatureHash16", raw: "vllm/0.34/nvidia/sm_90a/rmsnorm/0123456789ABCDEF", wantErr: true},
		{name: "short signatureHash16", raw: "vllm/0.34/nvidia/sm_90a/rmsnorm/01234567", wantErr: true},
		{name: "non-hex signatureHash16", raw: "vllm/0.34/nvidia/sm_90a/rmsnorm/0123456789abcdeg", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(tc.raw)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Parse(%q) err = %v, wantErr = %v", tc.raw, err, tc.wantErr)
			}
			vErr := ValidateKey(tc.raw)
			if (vErr != nil) != tc.wantErr {
				t.Fatalf("ValidateKey(%q) err = %v, wantErr = %v", tc.raw, vErr, tc.wantErr)
			}
		})
	}
}

func TestMatchCompatibility(t *testing.T) {
	key, err := Build(BuildSpec{
		Engine:        "vLLM",
		EngineVersion: "0.34.0+cu128",
		Manufacturer:  "nvidia",
		Arch:          "sm_90a",
		OpFamily:      OpFamilyRMSNorm,
		ConstAxes:     map[string]int64{"hidden_size": 4096},
		InputDtypes:   []string{"bfloat16"},
		OutputDtypes:  []string{"bfloat16"},
	})
	if err != nil {
		t.Fatalf("Build error: %v", err)
	}

	cases := []struct {
		name    string
		target  CompatibilityTarget
		wantErr bool
	}{
		{
			name: "exact match with unnormalized target fields",
			target: CompatibilityTarget{
				Engine:        "vLLM",
				EngineVersion: "0.34.0+cu128",
				Manufacturer:  "NVIDIA",
				Arch:          "sm_90a",
			},
		},
		{
			name: "patch release in same major.minor matches",
			target: CompatibilityTarget{
				Engine:        "vllm",
				EngineVersion: "0.34.2",
				Manufacturer:  "nvidia",
				Arch:          "sm_90a",
			},
		},
		{
			name: "nvidia comcap 9.0 matches sm_90a",
			target: CompatibilityTarget{
				Engine:        "vllm",
				EngineVersion: "0.34.0",
				Manufacturer:  "nvidia",
				Arch:          "9.0",
			},
		},
		{
			name: "engine mismatch",
			target: CompatibilityTarget{
				Engine:        "SGLang",
				EngineVersion: "0.34.0",
				Manufacturer:  "nvidia",
				Arch:          "sm_90a",
			},
			wantErr: true,
		},
		{
			name: "engineVersion minor mismatch",
			target: CompatibilityTarget{
				Engine:        "vLLM",
				EngineVersion: "0.35.0",
				Manufacturer:  "nvidia",
				Arch:          "sm_90a",
			},
			wantErr: true,
		},
		{
			name: "manufacturer mismatch",
			target: CompatibilityTarget{
				Engine:        "vLLM",
				EngineVersion: "0.34.0",
				Manufacturer:  "amd",
				Arch:          "gfx942",
			},
			wantErr: true,
		},
		{
			name: "arch mismatch",
			target: CompatibilityTarget{
				Engine:        "vLLM",
				EngineVersion: "0.34.0",
				Manufacturer:  "nvidia",
				Arch:          "8.0",
			},
			wantErr: true,
		},
		{
			name: "invalid target engine",
			target: CompatibilityTarget{
				Engine:        "",
				EngineVersion: "0.34.0",
				Manufacturer:  "nvidia",
				Arch:          "sm_90a",
			},
			wantErr: true,
		},
		{
			name: "invalid target engineVersion",
			target: CompatibilityTarget{
				Engine:        "vLLM",
				EngineVersion: "latest",
				Manufacturer:  "nvidia",
				Arch:          "sm_90a",
			},
			wantErr: true,
		},
		{
			name: "invalid target manufacturer",
			target: CompatibilityTarget{
				Engine:        "vLLM",
				EngineVersion: "0.34.0",
				Manufacturer:  "unknown",
				Arch:          "sm_90a",
			},
			wantErr: true,
		},
		{
			name: "invalid target arch",
			target: CompatibilityTarget{
				Engine:        "vLLM",
				EngineVersion: "0.34.0",
				Manufacturer:  "nvidia",
				Arch:          "",
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := MatchCompatibility(key, tc.target)
			if (err != nil) != tc.wantErr {
				t.Fatalf("MatchCompatibility err = %v, wantErr = %v", err, tc.wantErr)
			}
			mErr := key.MatchesTarget(tc.target)
			if (mErr != nil) != tc.wantErr {
				t.Fatalf("key.MatchesTarget err = %v, wantErr = %v", mErr, tc.wantErr)
			}
		})
	}

	if err := MatchCompatibility(LocalKernelKey{}, cases[0].target); err == nil {
		t.Fatal("MatchCompatibility with invalid key expected error")
	}
}

func TestBuildAndValidateEdgeErrors(t *testing.T) {
	valid := BuildSpec{
		Engine:        "vLLM",
		EngineVersion: "0.34.0",
		Manufacturer:  "nvidia",
		Arch:          "sm_90a",
		OpFamily:      OpFamilyRMSNorm,
		ConstAxes:     map[string]int64{"hidden_size": 4096},
		InputDtypes:   []string{"torch.bfloat16"},
		OutputDtypes:  []string{"bfloat16"},
	}

	badBuildCases := []struct {
		name   string
		mutate func(*BuildSpec)
	}{
		{name: "bad engine", mutate: func(s *BuildSpec) { s.Engine = "tgi" }},
		{name: "bad engineVersion", mutate: func(s *BuildSpec) { s.EngineVersion = "bad" }},
		{name: "bad manufacturer", mutate: func(s *BuildSpec) { s.Manufacturer = "unknown" }},
		{name: "bad arch", mutate: func(s *BuildSpec) { s.Arch = "" }},
		{name: "excluded op", mutate: func(s *BuildSpec) { s.OpFamily = "cublasLtMatmul" }},
		{name: "empty constAxis key", mutate: func(s *BuildSpec) { s.ConstAxes = map[string]int64{"": 1} }},
		{name: "empty inputDtype", mutate: func(s *BuildSpec) { s.InputDtypes = []string{""} }},
		{name: "empty outputDtype", mutate: func(s *BuildSpec) { s.OutputDtypes = []string{"  "} }},
		{name: "empty constant key", mutate: func(s *BuildSpec) { s.Constants = map[string]any{"": 1} }},
		{name: "unmarshalable constant", mutate: func(s *BuildSpec) { s.Constants = map[string]any{"x": math.NaN()} }},
	}

	for _, tc := range badBuildCases {
		t.Run(tc.name, func(t *testing.T) {
			spec := valid
			tc.mutate(&spec)
			if _, err := Build(spec); err == nil {
				t.Fatalf("Build(%s) expected error, got nil", tc.name)
			}
		})
	}

	c10Spec := valid
	c10Spec.InputDtypes = []string{"c10::bfloat16"}
	c10Spec.OutputDtypes = []string{"C10::BFloat16"}
	c10Key, err := Build(c10Spec)
	if err != nil {
		t.Fatalf("Build(c10::bfloat16) error: %v", err)
	}
	baseKey, err := Build(valid)
	if err != nil {
		t.Fatalf("Build(valid) error: %v", err)
	}
	if c10Key.SignatureHash16 != baseKey.SignatureHash16 {
		t.Fatalf("c10:: prefix dtype hash %q != torch. prefix hash %q", c10Key.SignatureHash16, baseKey.SignatureHash16)
	}

	if (LocalKernelKey{}).String() != "" {
		t.Fatal("empty LocalKernelKey.String() expected empty string")
	}
	if _, err := (LocalKernelKey{}).Format(); err == nil {
		t.Fatal("empty LocalKernelKey.Format() expected error")
	}

	badKeyCases := []struct {
		name   string
		mutate func(*LocalKernelKey)
	}{
		{name: "non-canonical engine", mutate: func(k *LocalKernelKey) { k.Engine = "vLLM" }},
		{name: "non-canonical patch version", mutate: func(k *LocalKernelKey) { k.EngineVersion = "0.34.0" }},
		{name: "non-canonical version metadata", mutate: func(k *LocalKernelKey) { k.EngineVersion = "0.34+cu128" }},
		{name: "non-canonical manufacturer", mutate: func(k *LocalKernelKey) { k.Manufacturer = "NVIDIA" }},
		{name: "non-canonical arch", mutate: func(k *LocalKernelKey) { k.Arch = "9.0" }},
		{name: "empty constAxis name", mutate: func(k *LocalKernelKey) { k.ConstAxes = map[string]int64{" ": 1} }},
		{name: "dynamic var axis in ConstAxes", mutate: func(k *LocalKernelKey) { k.ConstAxes = map[string]int64{"batch_size": 8} }},
		{name: "mismatched signatureHash16", mutate: func(k *LocalKernelKey) { k.SignatureHash16 = "0000000000000000" }},
		{name: "unmarshalable constant in Validate", mutate: func(k *LocalKernelKey) { k.Constants = map[string]any{"x": math.NaN()} }},
	}

	for _, tc := range badKeyCases {
		t.Run(tc.name, func(t *testing.T) {
			k := baseKey
			tc.mutate(&k)
			if err := k.Validate(); err == nil {
				t.Fatalf("Validate(%s) expected error, got nil", tc.name)
			}
		})
	}

	if _, err := ComputeSignatureHash(map[string]int64{"": 1}, nil, nil, nil); err == nil {
		t.Fatal("ComputeSignatureHash empty axis expected error")
	}
	if _, err := ComputeSignatureHash(nil, []string{""}, nil, nil); err == nil {
		t.Fatal("ComputeSignatureHash empty inputDtype expected error")
	}
	if _, err := ComputeSignatureHash(nil, nil, []string{""}, nil); err == nil {
		t.Fatal("ComputeSignatureHash empty outputDtype expected error")
	}
	if _, err := ComputeSignatureHash(nil, nil, nil, map[string]any{"": 1}); err == nil {
		t.Fatal("ComputeSignatureHash empty constant expected error")
	}
}

func TestMoEGroupedAndFP8BlockScaledKernelKeys(t *testing.T) {
	moeSpec := BuildSpec{
		Engine:        "vLLM",
		EngineVersion: "0.34.0",
		Manufacturer:  "nvidia",
		Arch:          "sm_80",
		OpFamily:      OpFamilyMoEGroupedGEMM,
		ConstAxes: map[string]int64{
			"hidden_size":             4096,
			"intermediate_size_local": 14336,
			"num_experts_local":       8,
		},
		VarAxes: map[string]int64{
			"num_tokens": 128,
		},
		InputDtypes:  []string{"bfloat16", "bfloat16", "int32"},
		OutputDtypes: []string{"bfloat16"},
	}
	moeKey, err := Build(moeSpec)
	if err != nil {
		t.Fatalf("Build(moe_grouped_gemm) unexpected error: %v", err)
	}
	moeRaw, err := moeKey.Format()
	if err != nil {
		t.Fatalf("moeKey.Format() unexpected error: %v", err)
	}
	parsedMoE, err := Parse(moeRaw)
	if err != nil {
		t.Fatalf("Parse(%q) unexpected error: %v", moeRaw, err)
	}
	if parsedMoE.OpFamily != OpFamilyMoEGroupedGEMM {
		t.Fatalf("parsedMoE.OpFamily = %q, want %q", parsedMoE.OpFamily, OpFamilyMoEGroupedGEMM)
	}

	acceptedArchs := []struct {
		manufacturer string
		arch         string
	}{
		{manufacturer: "nvidia", arch: "sm_90a"},
		{manufacturer: "nvidia", arch: "sm_100a"},
		{manufacturer: "amd", arch: "gfx942"},
		{manufacturer: "amd", arch: "gfx950"},
	}

	for _, tc := range acceptedArchs {
		t.Run("accepted_"+tc.manufacturer+"_"+tc.arch, func(t *testing.T) {
			caps := OpCapabilities{
				Manufacturer:       tc.manufacturer,
				Arch:               tc.arch,
				FP8BlockScaledGEMM: true,
			}
			spec := BuildSpec{
				Engine:        "SGLang",
				EngineVersion: "0.5.23",
				Manufacturer:  tc.manufacturer,
				Arch:          tc.arch,
				OpFamily:      OpFamilyFP8BlockScaledGEMM,
				ConstAxes: map[string]int64{
					"hidden_size": 4096,
					"out_dim":     4096,
					"block_n":     128,
					"block_k":     128,
				},
				InputDtypes:  []string{"float8_e4m3fn", "float8_e4m3fn", "float32", "float32"},
				OutputDtypes: []string{"bfloat16"},
			}

			// Without capabilities, Build fails closed.
			if _, noCapErr := Build(spec); noCapErr == nil {
				t.Fatalf("Build(%s/%s) without capabilities expected fail-closed error", tc.manufacturer, tc.arch)
			}

			// With capabilities, BuildWithCapabilities and Build(spec with Capabilities) succeed.
			built, buildErr := BuildWithCapabilities(spec, caps)
			if buildErr != nil {
				t.Fatalf("BuildWithCapabilities(%s/%s) unexpected error: %v", tc.manufacturer, tc.arch, buildErr)
			}
			specWithCaps := spec
			specWithCaps.Capabilities = &caps
			builtViaSpec, viaSpecErr := Build(specWithCaps)
			if viaSpecErr != nil || builtViaSpec.String() != built.String() {
				t.Fatalf("Build(specWithCaps) = (%q, %v), want %q", builtViaSpec.String(), viaSpecErr, built.String())
			}

			raw, fmtErr := FormatWithCapabilities(built, caps)
			if fmtErr != nil {
				t.Fatalf("FormatWithCapabilities unexpected error: %v", fmtErr)
			}
			if _, parseNoCapErr := Parse(raw); parseNoCapErr == nil {
				t.Fatalf("Parse(%q) without capabilities expected fail-closed error", raw)
			}
			if err := ValidateKeyWithCapabilities(raw, caps); err != nil {
				t.Fatalf("ValidateKeyWithCapabilities(%q) unexpected error: %v", raw, err)
			}
			target := CompatibilityTarget{
				Engine:        "sglang",
				EngineVersion: "0.5.23",
				Manufacturer:  tc.manufacturer,
				Arch:          tc.arch,
			}
			if err := built.MatchesTargetWithCapabilities(target, caps); err != nil {
				t.Fatalf("MatchesTargetWithCapabilities unexpected error: %v", err)
			}
		})
	}

	// Future and non-hardcoded architectures (sm_120, gfx1201, ascend/910b) are admitted
	// when capability is advertised, while missing capability still fails closed.
	openArchs := []struct {
		manufacturer string
		arch         string
	}{
		{manufacturer: "nvidia", arch: "sm_89"},
		{manufacturer: "nvidia", arch: "sm_120"},
		{manufacturer: "amd", arch: "gfx1201"},
		{manufacturer: "ascend", arch: "910b"},
	}

	for _, tc := range openArchs {
		t.Run("open_arch_"+tc.manufacturer+"_"+tc.arch, func(t *testing.T) {
			caps := OpCapabilities{
				Manufacturer:       tc.manufacturer,
				Arch:               tc.arch,
				FP8BlockScaledGEMM: true,
			}
			spec := BuildSpec{
				Engine:        "vLLM",
				EngineVersion: "0.34.0",
				Manufacturer:  tc.manufacturer,
				Arch:          tc.arch,
				OpFamily:      OpFamilyFP8BlockScaledGEMM,
				ConstAxes:     map[string]int64{"hidden_size": 4096},
				InputDtypes:   []string{"float8_e4m3fn"},
				OutputDtypes:  []string{"bfloat16"},
			}
			built, err := BuildWithCapabilities(spec, caps)
			if err != nil {
				t.Fatalf("BuildWithCapabilities(%s/%s) unexpected error: %v", tc.manufacturer, tc.arch, err)
			}
			raw, err := FormatWithCapabilities(built, caps)
			if err != nil {
				t.Fatalf("FormatWithCapabilities(%s/%s) unexpected error: %v", tc.manufacturer, tc.arch, err)
			}
			if _, err := ParseWithCapabilities(raw, caps); err != nil {
				t.Fatalf("ParseWithCapabilities(%q) unexpected error: %v", raw, err)
			}

			// Without FP8BlockScaledGEMM capability advertised, parsing still fails closed.
			noCaps := OpCapabilities{Manufacturer: tc.manufacturer, Arch: tc.arch}
			if _, err := ParseWithCapabilities(raw, noCaps); err == nil {
				t.Fatalf("ParseWithCapabilities(%q) without capability expected error, got nil", raw)
			}
		})
	}
}

func TestFusedAddRMSNormAndLinearAttentionVariantKeys(t *testing.T) {
	fusedSpec := BuildSpec{
		Engine:        "vLLM",
		EngineVersion: "0.8.5",
		Manufacturer:  "nvidia",
		Arch:          "sm_90a",
		OpFamily:      OpFamilyFusedAddRMSNorm,
		ConstAxes:     map[string]int64{"hidden_size": 4096},
		InputDtypes:   []string{"bfloat16", "bfloat16", "bfloat16"},
		OutputDtypes:  []string{"bfloat16", "bfloat16"},
		Constants:     map[string]any{"eps": 1e-6},
	}
	fusedKey, err := Build(fusedSpec)
	if err != nil {
		t.Fatalf("Build(fused_add_rmsnorm) unexpected error: %v", err)
	}
	fusedRaw, err := fusedKey.Format()
	if err != nil {
		t.Fatalf("fusedKey.Format() unexpected error: %v", err)
	}
	if _, err := Parse(fusedRaw); err != nil {
		t.Fatalf("Parse(%q) unexpected error: %v", fusedRaw, err)
	}

	variants := []string{
		LinearAttentionVariantGDN,
		LinearAttentionVariantKDA,
		LinearAttentionVariantMamba2,
	}
	seenHashes := make(map[string]string, len(variants))
	for _, variant := range variants {
		spec := BuildSpec{
			Engine:        "SGLang",
			EngineVersion: "0.5.15",
			Manufacturer:  "nvidia",
			Arch:          "sm_90a",
			OpFamily:      OpFamilyLinearAttentionRecurrent,
			ConstAxes: map[string]int64{
				"num_heads_local": 16,
				"head_dim":        128,
				"state_dim":       128,
			},
			InputDtypes:  []string{"bfloat16", "bfloat16", "bfloat16", "float32", "float32", "float32"},
			OutputDtypes: []string{"bfloat16", "float32"},
			Constants:    map[string]any{"variant": variant},
		}
		k, buildErr := Build(spec)
		if buildErr != nil {
			t.Fatalf("Build(linear_attention_recurrent, %q) unexpected error: %v", variant, buildErr)
		}
		if prev, dup := seenHashes[k.SignatureHash16]; dup {
			t.Fatalf("variant %q collided with %q on signatureHash16 %q", variant, prev, k.SignatureHash16)
		}
		seenHashes[k.SignatureHash16] = variant

		raw, fmtErr := k.Format()
		if fmtErr != nil {
			t.Fatalf("Format(%q) unexpected error: %v", variant, fmtErr)
		}
		if _, parseErr := Parse(raw); parseErr != nil {
			t.Fatalf("Parse(%q) unexpected error: %v", raw, parseErr)
		}

		// Uppercase / whitespace variant canonicalizes to identical hash.
		upperSpec := spec
		upperSpec.Constants = map[string]any{"variant": " " + variant + " "}
		upperKey, upperErr := Build(upperSpec)
		if upperErr != nil {
			t.Fatalf("Build trimmed variant %q error: %v", variant, upperErr)
		}
		if upperKey.SignatureHash16 != k.SignatureHash16 || upperKey.Constants["variant"] != variant {
			t.Fatalf("canonicalized variant key mismatch: got %+v want %+v", upperKey, k)
		}
	}

	// Missing variant fails closed on Build and on Validate when signature inputs are populated.
	missingVariantSpec := BuildSpec{
		Engine:        "vLLM",
		EngineVersion: "0.8.5",
		Manufacturer:  "nvidia",
		Arch:          "sm_90a",
		OpFamily:      OpFamilyLinearAttentionRecurrent,
		ConstAxes:     map[string]int64{"num_heads_local": 16, "head_dim": 128, "state_dim": 128},
		InputDtypes:   []string{"bfloat16"},
		OutputDtypes:  []string{"bfloat16", "float32"},
	}
	if _, err := Build(missingVariantSpec); err == nil {
		t.Fatal("Build(linear_attention_recurrent without variant) expected error, got nil")
	}

	// Disallowed variant values fail closed for linear_attention_recurrent, while ComputeSignatureHash
	// remains op-agnostic so other op families (custom_op, moe_grouped_gemm) can hash arbitrary variants.
	for _, badVariant := range []any{"", "gla", "rwkv", 42, true} {
		badSpec := missingVariantSpec
		badSpec.Constants = map[string]any{"variant": badVariant}
		if _, err := Build(badSpec); err == nil {
			t.Fatalf("Build(linear_attention_recurrent, variant=%v) expected error, got nil", badVariant)
		}
		if _, err := ComputeSignatureHash(badSpec.ConstAxes, badSpec.InputDtypes, badSpec.OutputDtypes, badSpec.Constants); err != nil {
			t.Fatalf("ComputeSignatureHash(variant=%v) unexpected error: %v", badVariant, err)
		}
	}

	// Non-linear-attention ops (e.g. moe_grouped_gemm) accept arbitrary constant variant strings.
	moeWithVariant, err := Build(BuildSpec{
		Engine:        "vLLM",
		EngineVersion: "0.34.0",
		Manufacturer:  "nvidia",
		Arch:          "sm_100a",
		OpFamily:      OpFamilyMoEGroupedGEMM,
		ConstAxes:     map[string]int64{"hidden_size": 2048, "num_experts": 128},
		InputDtypes:   []string{"float4_e2m1fn_x2"},
		OutputDtypes:  []string{"bfloat16"},
		Constants:     map[string]any{"variant": "nvfp4_block16"},
	})
	if err != nil {
		t.Fatalf("Build(moe_grouped_gemm with custom variant) unexpected error: %v", err)
	}
	if err := moeWithVariant.Validate(); err != nil {
		t.Fatalf("moeWithVariant.Validate() unexpected error: %v", err)
	}

	// Validate rejects a key with signature inputs when linear_attention_recurrent lacks variant.
	noVariantHash, err := ComputeSignatureHash(map[string]int64{"head_dim": 128}, []string{"bfloat16"}, []string{"bfloat16", "float32"}, nil)
	if err != nil {
		t.Fatalf("ComputeSignatureHash unexpected error: %v", err)
	}
	badKey := LocalKernelKey{
		Engine:          "vllm",
		EngineVersion:   "0.8",
		Manufacturer:    "nvidia",
		Arch:            "sm_90a",
		OpFamily:        OpFamilyLinearAttentionRecurrent,
		ConstAxes:       map[string]int64{"head_dim": 128},
		InputDtypes:     []string{"bfloat16"},
		OutputDtypes:    []string{"bfloat16", "float32"},
		SignatureHash16: noVariantHash,
	}
	if err := badKey.Validate(); err == nil {
		t.Fatal("LocalKernelKey.Validate() for linear_attention_recurrent without variant expected error, got nil")
	}

	// Validate rejects non-canonical mixed-case or padded variant values on struct-literal keys.
	nonCanonHash, err := ComputeSignatureHash(
		map[string]int64{"head_dim": 128},
		[]string{"bfloat16"},
		[]string{"bfloat16", "float32"},
		map[string]any{"variant": "gdn"},
	)
	if err != nil {
		t.Fatalf("ComputeSignatureHash unexpected error: %v", err)
	}
	for _, nonCanon := range []string{"GDN", " gdn ", "Kda", "MAMBA2"} {
		nonCanonKey := LocalKernelKey{
			Engine:          "vllm",
			EngineVersion:   "0.8",
			Manufacturer:    "nvidia",
			Arch:            "sm_90a",
			OpFamily:        OpFamilyLinearAttentionRecurrent,
			ConstAxes:       map[string]int64{"head_dim": 128},
			InputDtypes:     []string{"bfloat16"},
			OutputDtypes:    []string{"bfloat16", "float32"},
			Constants:       map[string]any{"variant": nonCanon},
			SignatureHash16: nonCanonHash,
		}
		if err := nonCanonKey.Validate(); err == nil {
			t.Fatalf("LocalKernelKey.Validate() with non-canonical variant %q expected error, got nil", nonCanon)
		}
	}
}

func TestCaptureUnitKernelKeys(t *testing.T) {
	caps := OpCapabilities{
		Manufacturer:      "nvidia",
		Arch:              "sm_90a",
		AllowCaptureUnits: true,
	}
	target := CompatibilityTarget{
		Engine:        "vllm",
		EngineVersion: "0.8.5",
		Manufacturer:  "nvidia",
		Arch:          "sm_90a",
	}

	for _, opFamily := range []string{OpFamilyCustomOp, OpFamilyFXSubgraph} {
		t.Run(opFamily, func(t *testing.T) {
			spec := BuildSpec{
				Engine:        "vLLM",
				EngineVersion: "0.8.5",
				Manufacturer:  "nvidia",
				Arch:          "sm_90a",
				OpFamily:      opFamily,
				ConstAxes:     map[string]int64{"hidden_size": 4096},
				InputDtypes:   []string{"bfloat16"},
				OutputDtypes:  []string{"bfloat16"},
			}

			// Default Build fails closed without AllowCaptureUnits.
			if _, err := Build(spec); err == nil {
				t.Fatalf("Build(%q) without AllowCaptureUnits expected error, got nil", opFamily)
			}

			built, err := BuildWithCapabilities(spec, caps)
			if err != nil {
				t.Fatalf("BuildWithCapabilities(%q) unexpected error: %v", opFamily, err)
			}
			raw, err := FormatWithCapabilities(built, caps)
			if err != nil {
				t.Fatalf("FormatWithCapabilities(%q) unexpected error: %v", opFamily, err)
			}

			// Default Parse fails closed without AllowCaptureUnits.
			if _, err := Parse(raw); err == nil {
				t.Fatalf("Parse(%q) without AllowCaptureUnits expected error, got nil", raw)
			}

			parsed, err := ParseWithCapabilities(raw, caps)
			if err != nil {
				t.Fatalf("ParseWithCapabilities(%q) unexpected error: %v", raw, err)
			}
			if parsed.OpFamily != opFamily {
				t.Fatalf("parsed.OpFamily = %q, want %q", parsed.OpFamily, opFamily)
			}
			if err := parsed.MatchesTargetWithCapabilities(target, CapabilitiesFromTargetArch(target)); err != nil {
				t.Fatalf("MatchesTargetWithCapabilities(%q) unexpected error: %v", raw, err)
			}
			if err := ValidateKeyWithCapabilities(raw, CapabilitiesFromRawKeyArch(raw)); err != nil {
				t.Fatalf("ValidateKeyWithCapabilities(%q) unexpected error: %v", raw, err)
			}
		})
	}
}

func TestNVFP4AndMXFP4KernelKeys(t *testing.T) {
	nvfp4Spec := BuildSpec{
		Engine:        "vLLM",
		EngineVersion: "0.34.0",
		Manufacturer:  "nvidia",
		Arch:          "sm_100a",
		OpFamily:      OpFamilyCustomOp,
		ConstAxes: map[string]int64{
			"n_local": 1024,
			"k_local": 4096,
		},
		InputDtypes: []string{
			"float4_e2m1fn_x2",
			"float4_e2m1fn_x2",
			"float8_e4m3fn",
			"float8_e4m3fn",
			"float32",
		},
		OutputDtypes: []string{"bfloat16"},
		Constants: map[string]any{
			"quant_format": "nvfp4_w4a4",
			"group_size":   int64(16),
		},
	}
	nvfp4Caps := OpCapabilities{
		Manufacturer:      "nvidia",
		Arch:              "sm_100a",
		AllowCaptureUnits: true,
	}
	kNVFP4, err := BuildWithCapabilities(nvfp4Spec, nvfp4Caps)
	if err != nil {
		t.Fatalf("BuildWithCapabilities(nvfp4) unexpected error: %v", err)
	}
	wantNVFP4Hash, err := ComputeSignatureHash(
		nvfp4Spec.ConstAxes,
		nvfp4Spec.InputDtypes,
		nvfp4Spec.OutputDtypes,
		nvfp4Spec.Constants,
	)
	if err != nil {
		t.Fatalf("ComputeSignatureHash(nvfp4) unexpected error: %v", err)
	}
	if kNVFP4.SignatureHash16 != wantNVFP4Hash {
		t.Fatalf("NVFP4 SignatureHash16 = %q, want %q", kNVFP4.SignatureHash16, wantNVFP4Hash)
	}

	// Prefixed torch./c10:: dtype tokens canonicalize identically to the same SignatureHash16.
	prefixedNVFP4 := nvfp4Spec
	prefixedNVFP4.InputDtypes = []string{
		"torch.float4_e2m1fn_x2",
		"c10::float4_e2m1fn_x2",
		"torch.float8_e4m3fn",
		"float8_e4m3fn",
		"torch.float32",
	}
	kNVFP4Prefixed, err := BuildWithCapabilities(prefixedNVFP4, nvfp4Caps)
	if err != nil {
		t.Fatalf("BuildWithCapabilities(prefixed nvfp4) unexpected error: %v", err)
	}
	if kNVFP4Prefixed.SignatureHash16 != kNVFP4.SignatureHash16 {
		t.Fatalf("prefixed NVFP4 hash %q != %q", kNVFP4Prefixed.SignatureHash16, kNVFP4.SignatureHash16)
	}

	mxfp4Spec := BuildSpec{
		Engine:        "vLLM",
		EngineVersion: "0.34.0",
		Manufacturer:  "amd",
		Arch:          "gfx950",
		OpFamily:      OpFamilyCustomOp,
		ConstAxes: map[string]int64{
			"n_local": 1024,
			"k_local": 4096,
		},
		InputDtypes: []string{
			"float4_e2m1fn_x2",
			"float4_e2m1fn_x2",
			"float8_e8m0fnu",
			"float8_e8m0fnu",
		},
		OutputDtypes: []string{"bfloat16"},
		Constants: map[string]any{
			"quant_format": "mxfp4_w4a4",
			"group_size":   int64(32),
		},
	}
	mxfp4Caps := OpCapabilities{
		Manufacturer:      "amd",
		Arch:              "gfx950",
		AllowCaptureUnits: true,
	}
	kMXFP4, err := BuildWithCapabilities(mxfp4Spec, mxfp4Caps)
	if err != nil {
		t.Fatalf("BuildWithCapabilities(mxfp4) unexpected error: %v", err)
	}
	if kMXFP4.SignatureHash16 == kNVFP4.SignatureHash16 {
		t.Fatalf("MXFP4 and NVFP4 keys collided on SignatureHash16 %q", kMXFP4.SignatureHash16)
	}
	rawMXFP4, err := FormatWithCapabilities(kMXFP4, mxfp4Caps)
	if err != nil {
		t.Fatalf("FormatWithCapabilities(mxfp4) unexpected error: %v", err)
	}
	parsedMXFP4, err := ParseWithCapabilities(rawMXFP4, mxfp4Caps)
	if err != nil {
		t.Fatalf("ParseWithCapabilities(%q) unexpected error: %v", rawMXFP4, err)
	}
	if parsedMXFP4.SignatureHash16 != kMXFP4.SignatureHash16 {
		t.Fatalf("round-trip MXFP4 SignatureHash16 = %q, want %q", parsedMXFP4.SignatureHash16, kMXFP4.SignatureHash16)
	}
}
