package devicemanager

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/devicemanager/allocator"
)

func TestOptions_AllocatorOptOutPropagatesToDetector(t *testing.T) {
	sockDir := shortIntegrationSocketDir(t)
	kubeSock, _, _ := startMockIntegrationKubelet(t, sockDir)
	missingSock := filepath.Join(t.TempDir(), "missing.sock")

	cases := []struct {
		name                    string
		args                    []string
		wantValidateErr         string
		wantNoAccelerator       bool
		wantNoRDMA              bool
		wantDetectorExternalMod bool
	}{
		{
			name:                    "default keeps both allocators enabled and detector in managed mode",
			args:                    []string{"--kube-socket=" + kubeSock},
			wantNoAccelerator:       false,
			wantNoRDMA:              false,
			wantDetectorExternalMod: false,
		},
		{
			name:            "no-accelerator-allocator alone still requires kube-socket",
			args:            []string{"--no-accelerator-allocator", "--kube-socket=" + missingSock},
			wantValidateErr: "--kube-socket",
		},
		{
			name:                    "no-accelerator-allocator alone succeeds with kube-socket and enables external mode on detector",
			args:                    []string{"--no-accelerator-allocator", "--kube-socket=" + kubeSock},
			wantNoAccelerator:       true,
			wantNoRDMA:              false,
			wantDetectorExternalMod: true,
		},
		{
			name:                    "no-rdma-allocator alone keeps detector in managed mode",
			args:                    []string{"--no-rdma-allocator", "--kube-socket=" + kubeSock},
			wantNoAccelerator:       false,
			wantNoRDMA:              true,
			wantDetectorExternalMod: false,
		},
		{
			name:                    "both opt-out flags pass validation without kube-socket and set external mode on detector",
			args:                    []string{"--no-accelerator-allocator", "--no-rdma-allocator", "--kube-socket=" + missingSock},
			wantNoAccelerator:       true,
			wantNoRDMA:              true,
			wantDetectorExternalMod: true,
		},
	}

	// Nil subconfigs must be a safe no-op.
	(&Config{}).wireAllocatorMode()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(allocator.MockDevicesFileEnv, "")
			opts := NewOptions()
			fs := pflag.NewFlagSet("dm-opt-out-test", pflag.ContinueOnError)
			opts.AddFlags(fs)
			require.NoError(t, fs.Parse(tc.args))

			err := opts.Validate(context.Background())
			if tc.wantValidateErr != "" {
				require.Error(t, err)
				assert.ErrorContains(t, err, tc.wantValidateErr)
				return
			}
			require.NoError(t, err)

			detCfg, err := opts.DetectorOptions.Complete(context.Background())
			require.NoError(t, err)
			alcCfg, err := opts.AllocatorOptions.Complete(context.Background())
			require.NoError(t, err)

			cfg := &Config{
				DetectorConfig:  detCfg,
				AllocatorConfig: alcCfg,
			}
			cfg.wireAllocatorMode()

			assert.Equal(t, tc.wantNoAccelerator, cfg.AllocatorConfig.NoAcceleratorAllocator)
			assert.Equal(t, tc.wantNoRDMA, cfg.AllocatorConfig.NoRDMAAllocator)
			assert.Equal(t, tc.wantDetectorExternalMod, cfg.DetectorConfig.ExternalAcceleratorAllocator)

			det, err := cfg.DetectorConfig.Apply(context.Background())
			require.NoError(t, err)
			assert.Equal(t, tc.wantDetectorExternalMod, det.ExternalAcceleratorAllocator())
		})
	}
}
