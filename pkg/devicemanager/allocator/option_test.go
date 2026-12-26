package allocator

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOptions_SplitAllocatorFlagsAndKubeSocketValidation(t *testing.T) {
	sockDir := shortSocketDir(t)
	kubeSock, _ := startFakeKubelet(t, sockDir)
	missingSock := filepath.Join(t.TempDir(), "missing.sock")
	validSpec := writeTempMockFile(t, "preset: nvidia-h100\ncount: 1\n")
	missingSpec := filepath.Join(t.TempDir(), "missing.yaml")

	cases := []struct {
		name              string
		args              []string
		wantErr           string
		wantNoAccelerator bool
		wantNoRDMA        bool
	}{
		{
			name:              "defaults keep both allocators enabled and require kube-socket",
			args:              []string{"--kube-socket=" + kubeSock},
			wantNoAccelerator: false,
			wantNoRDMA:        false,
		},
		{
			name:    "default fails when kube-socket is empty",
			args:    []string{"--kube-socket="},
			wantErr: "--kube-socket: empty",
		},
		{
			name:    "default fails when kube-socket does not exist",
			args:    []string{"--kube-socket=" + missingSock},
			wantErr: "--kube-socket: not existed or not a socket",
		},
		{
			name:              "no-accelerator-allocator alone still requires existing kube-socket",
			args:              []string{"--no-accelerator-allocator", "--kube-socket=" + missingSock},
			wantErr:           "--kube-socket: not existed or not a socket",
			wantNoAccelerator: true,
		},
		{
			name:              "no-accelerator-allocator alone succeeds with valid kube-socket",
			args:              []string{"--no-accelerator-allocator", "--kube-socket=" + kubeSock},
			wantNoAccelerator: true,
			wantNoRDMA:        false,
		},
		{
			name:       "no-rdma-allocator alone still requires existing kube-socket",
			args:       []string{"--no-rdma-allocator", "--kube-socket="},
			wantErr:    "--kube-socket: empty",
			wantNoRDMA: true,
		},
		{
			name:              "no-rdma-allocator alone succeeds with valid kube-socket",
			args:              []string{"--no-rdma-allocator", "--kube-socket=" + kubeSock},
			wantNoAccelerator: false,
			wantNoRDMA:        true,
		},
		{
			name:              "both allocators disabled skips empty kube-socket check",
			args:              []string{"--no-accelerator-allocator", "--no-rdma-allocator", "--kube-socket="},
			wantNoAccelerator: true,
			wantNoRDMA:        true,
		},
		{
			name:              "both allocators disabled skips missing kube-socket check",
			args:              []string{"--no-accelerator-allocator", "--no-rdma-allocator", "--kube-socket=" + missingSock},
			wantNoAccelerator: true,
			wantNoRDMA:        true,
		},
		{
			name: "both allocators disabled still validates mock-devices-file",
			args: []string{
				"--no-accelerator-allocator",
				"--no-rdma-allocator",
				"--kube-socket=" + missingSock,
				"--mock-devices-file=" + missingSpec,
			},
			wantErr: "--mock-devices-file",
		},
		{
			name: "both allocators disabled succeeds with valid mock-devices-file",
			args: []string{
				"--no-accelerator-allocator",
				"--no-rdma-allocator",
				"--kube-socket=" + missingSock,
				"--mock-devices-file=" + validSpec,
			},
			wantNoAccelerator: true,
			wantNoRDMA:        true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(MockDevicesFileEnv, "")
			opts := NewOptions()
			fs := pflag.NewFlagSet("allocator-opt-out-test", pflag.ContinueOnError)
			opts.AddFlags(fs)
			require.NoError(t, fs.Parse(tc.args))

			err := opts.Validate(context.Background())
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)

			cfg, err := opts.Complete(context.Background())
			require.NoError(t, err)
			assert.Equal(t, tc.wantNoAccelerator, cfg.NoAcceleratorAllocator)
			assert.Equal(t, tc.wantNoRDMA, cfg.NoRDMAAllocator)

			alc, err := cfg.Apply(context.Background())
			require.NoError(t, err)
			assert.Equal(t, tc.wantNoAccelerator, alc.NoAcceleratorAllocator())
			assert.Equal(t, tc.wantNoRDMA, alc.NoRDMAAllocator())
		})
	}
}
