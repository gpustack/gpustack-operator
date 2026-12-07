package modelforger

import (
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

func newTestLaunchTable(arch, sourceDSL string) *KernelLaunchTable {
	return &KernelLaunchTable{
		SchemaVersion:     KernelLaunchTableSchemaVersion,
		SourceDSL:         sourceDSL,
		Architecture:      arch,
		MinDriverVersion:  "550.54",
		ToolkitVersion:    "12.9",
		MaxWorkspaceBytes: 4096,
		ABIBinding: LaunchABIBinding{
			Inputs: []LaunchTensorBinding{
				{Name: "x", Role: LaunchTensorRoleTensor, Dtype: "bf16", MinAlignBytes: ptr.To(int64(16))},
			},
			Outputs: []LaunchTensorBinding{
				{Name: "out", Role: LaunchTensorRoleTensor, Dtype: "bf16", MinAlignBytes: ptr.To(int64(16))},
			},
			Scalars: []LaunchScalarBinding{},
		},
		Buckets: []LaunchBucket{
			{
				Axis:               "num_tokens",
				MinInclusive:       1,
				MaxInclusive:       ptr.To(int64(128)),
				KernelSymbol:       "kernel_small",
				GridExpr:           []string{"num_tokens", "1", "1"},
				BlockDims:          []int64{128, 1, 1},
				ClusterDims:        []int64{1, 1, 1},
				DynamicSmemBytes:   0,
				WorkspaceBytesExpr: "0",
				KernelParams: []LaunchKernelParam{
					{Offset: 0, Size: 8, Source: "input_ptr:0"},
					{Offset: 8, Size: 8, Source: "output_ptr:0"},
				},
			},
			{
				Axis:               "num_tokens",
				MinInclusive:       129,
				MaxInclusive:       nil,
				KernelSymbol:       "kernel_large",
				GridExpr:           []string{"cdiv(num_tokens, 2)", "1", "1"},
				BlockDims:          []int64{256, 1, 1},
				ClusterDims:        []int64{1, 1, 1},
				DynamicSmemBytes:   0,
				WorkspaceBytesExpr: "0",
				KernelParams: []LaunchKernelParam{
					{Offset: 0, Size: 8, Source: "input_ptr:0"},
					{Offset: 8, Size: 8, Source: "output_ptr:0"},
				},
			},
		},
	}
}

func TestValidateKernelLaunchTableParityGuards(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		arch      string
		sourceDSL string
		mutate    func(*KernelLaunchTable)
		wantErr   string
	}{
		{
			name:      "cuda accepts cooperative grid pdl and non-unit cluster dims",
			arch:      "sm_90a",
			sourceDSL: DeviceAOTSourceDSLCUDACPPPTX,
			mutate: func(lt *KernelLaunchTable) {
				lt.Buckets[1].CooperativeGrid = true
				lt.Buckets[1].PDLEnabled = true
				lt.Buckets[1].ClusterDims = []int64{2, 1, 1}
			},
		},
		{
			name:      "cuda accepts cute_dsl",
			arch:      "sm_100a",
			sourceDSL: DeviceAOTSourceDSLCuTeDSL,
		},
		{
			name:      "rocm accepts hip_cpp with unit cluster dims",
			arch:      "gfx942",
			sourceDSL: DeviceAOTSourceDSLHIPCPP,
		},
		{
			name:      "rocm accepts hip_cpp with omitted cluster dims",
			arch:      "gfx942",
			sourceDSL: DeviceAOTSourceDSLHIPCPP,
			mutate: func(lt *KernelLaunchTable) {
				lt.Buckets[0].ClusterDims = nil
				lt.Buckets[1].ClusterDims = nil
			},
		},
		{
			name:      "rocm accepts portable triton dsl",
			arch:      "gfx950",
			sourceDSL: DeviceAOTSourceDSLTriton,
		},
		{
			name:      "rejects multi-axis buckets",
			arch:      "sm_90a",
			sourceDSL: DeviceAOTSourceDSLTriton,
			mutate: func(lt *KernelLaunchTable) {
				lt.Buckets[1].Axis = "batch_size"
			},
			wantErr: "LAUNCH_MULTI_AXIS_UNSUPPORTED",
		},
		{
			name:      "rejects hip_cpp on cuda architecture",
			arch:      "sm_90a",
			sourceDSL: DeviceAOTSourceDSLHIPCPP,
			wantErr:   "LAUNCH_DSL_ARCH_MISMATCH",
		},
		{
			name:      "rejects cuda_cpp_ptx on rocm architecture",
			arch:      "gfx942",
			sourceDSL: DeviceAOTSourceDSLCUDACPPPTX,
			wantErr:   "LAUNCH_DSL_ARCH_MISMATCH",
		},
		{
			name:      "rejects cute_dsl on rocm architecture",
			arch:      "gfx950",
			sourceDSL: DeviceAOTSourceDSLCuTeDSL,
			wantErr:   "LAUNCH_DSL_ARCH_MISMATCH",
		},
		{
			name:      "rejects cooperativeGrid on rocm",
			arch:      "gfx942",
			sourceDSL: DeviceAOTSourceDSLHIPCPP,
			mutate: func(lt *KernelLaunchTable) {
				lt.Buckets[0].CooperativeGrid = true
			},
			wantErr: "LAUNCH_ROCM_UNSUPPORTED_FEATURE",
		},
		{
			name:      "rejects pdlEnabled on rocm",
			arch:      "gfx942",
			sourceDSL: DeviceAOTSourceDSLHIPCPP,
			mutate: func(lt *KernelLaunchTable) {
				lt.Buckets[1].PDLEnabled = true
			},
			wantErr: "LAUNCH_ROCM_UNSUPPORTED_FEATURE",
		},
		{
			name:      "rejects non-unit clusterDims x on rocm",
			arch:      "gfx942",
			sourceDSL: DeviceAOTSourceDSLHIPCPP,
			mutate: func(lt *KernelLaunchTable) {
				lt.Buckets[0].ClusterDims = []int64{2, 1, 1}
			},
			wantErr: "LAUNCH_ROCM_UNSUPPORTED_FEATURE",
		},
		{
			name:      "rejects non-unit clusterDims y on rocm",
			arch:      "gfx950",
			sourceDSL: DeviceAOTSourceDSLTriton,
			mutate: func(lt *KernelLaunchTable) {
				lt.Buckets[1].ClusterDims = []int64{1, 2, 1}
			},
			wantErr: "LAUNCH_ROCM_UNSUPPORTED_FEATURE",
		},
		{
			name:      "rejects non-unit clusterDims z on rocm",
			arch:      "gfx942",
			sourceDSL: DeviceAOTSourceDSLTileLang,
			mutate: func(lt *KernelLaunchTable) {
				lt.Buckets[1].ClusterDims = []int64{1, 1, 4}
			},
			wantErr: "LAUNCH_ROCM_UNSUPPORTED_FEATURE",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			lt := newTestLaunchTable(tc.arch, tc.sourceDSL)
			if tc.mutate != nil {
				tc.mutate(lt)
			}
			err := ValidateKernelLaunchTable(lt, DefaultMaxKernelWorkspaceBytes)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
		})
	}
}
