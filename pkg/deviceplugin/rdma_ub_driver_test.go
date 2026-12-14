package deviceplugin

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/utils/hostfs"
)

func newTestHostRootFS(t *testing.T) (string, *hostfs.ReadOnlyHostFS) {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"etc", "proc", "usr"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o755))
	}
	hfs, err := hostfs.OpenHostRoot(root)
	require.NoError(t, err)
	t.Cleanup(func() { _ = hfs.Close() })
	return root, hfs
}

func writeHostFile(t *testing.T, root, hostPath, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(hostPath))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
}

func symlinkHostPath(t *testing.T, root, linkHostPath, target string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(linkHostPath))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.Symlink(target, full))
}

func addRDMADeviceHardwareID(
	f *verbsFixture,
	hca, parentRel, vendor, device, classCode string,
) {
	f.t.Helper()
	f.addRDMADevice(hca, parentRel)
	if vendor != "" {
		f.write(filepath.Join(parentRel, "vendor"), vendor)
	}
	if device != "" {
		f.write(filepath.Join(parentRel, "device"), device)
	}
	if classCode != "" {
		f.write(filepath.Join(parentRel, "class_code"), classCode)
	}
}

func TestReadRDMAHardwareID(t *testing.T) {
	const ubParent = "devices/ub0/00015"

	cases := []struct {
		name    string
		hca     string
		build   func(f *verbsFixture)
		wantID  rdmaHardwareID
		wantOK  bool
		wantErr bool
	}{
		{
			name: "uppercase 0x prefix and trailing newline normalized",
			hca:  "hrn5_0",
			build: func(f *verbsFixture) {
				addRDMADeviceHardwareID(f, "hrn5_0", ubParent, " 0xCC08 \n", "0X8200\n", "0x0200\n")
			},
			wantID: rdmaHardwareID{
				vendor:       0xcc08,
				device:       0x8200,
				classCode:    0x0200,
				hasClassCode: true,
			},
			wantOK: true,
		},
		{
			name: "bare hex without 0x prefix and absent class_code",
			hca:  "hrn5_1",
			build: func(f *verbsFixture) {
				addRDMADeviceHardwareID(f, "hrn5_1", ubParent, "cc08\n", "8200\n", "")
			},
			wantID: rdmaHardwareID{
				vendor:       0xcc08,
				device:       0x8200,
				hasClassCode: false,
			},
			wantOK: true,
		},
		{
			name: "virtual HCA without device symlink returns ok false",
			hca:  "rxe0",
			build: func(f *verbsFixture) {
				f.mkdir(filepath.Join(sysfsInfinibandDir, "rxe0"))
			},
			wantOK: false,
		},
		{
			name: "missing vendor or device attribute returns ok false",
			hca:  "hrn5_2",
			build: func(f *verbsFixture) {
				addRDMADeviceHardwareID(f, "hrn5_2", ubParent, "0xcc08\n", "", "")
			},
			wantOK: false,
		},
		{
			name: "malformed hex vendor returns error",
			hca:  "hrn5_bad",
			build: func(f *verbsFixture) {
				addRDMADeviceHardwareID(f, "hrn5_bad", ubParent, "not-hex\n", "0x8200\n", "")
			},
			wantErr: true,
		},
		{
			name: "device symlink escaping sysfs root is rejected",
			hca:  "hrn5_escape",
			build: func(f *verbsFixture) {
				outside := f.t.TempDir()
				require.NoError(f.t, os.WriteFile(filepath.Join(outside, "vendor"), []byte("0xcc08\n"), 0o644))
				require.NoError(f.t, os.WriteFile(filepath.Join(outside, "device"), []byte("0x8200\n"), 0o644))
				f.mkdir(filepath.Join(sysfsInfinibandDir, "hrn5_escape"))
				f.symlink(outside, filepath.Join(sysfsInfinibandDir, "hrn5_escape", "device"))
			},
			wantErr: true,
		},
		{
			name: "class_code symlink escaping sysfs root is rejected",
			hca:  "hrn5_cc_escape",
			build: func(f *verbsFixture) {
				outside := f.t.TempDir()
				ccFile := filepath.Join(outside, "class_code")
				require.NoError(f.t, os.WriteFile(ccFile, []byte("0x0200\n"), 0o644))
				addRDMADeviceHardwareID(f, "hrn5_cc_escape", ubParent, "0xcc08\n", "0x8200\n", "")
				f.symlink(ccFile, filepath.Join(ubParent, "class_code"))
			},
			wantErr: true,
		},
		{
			name:    "invalid HCA name with path traversal is rejected",
			hca:     "../escape",
			build:   func(*verbsFixture) {},
			wantErr: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newVerbsFixture(t)
			c.build(f)
			realRoot, err := filepath.EvalSymlinks(f.root)
			require.NoError(t, err)

			got, ok, err := readRDMAHardwareID(logr.Discard(), realRoot, c.hca)
			if c.wantErr {
				require.Error(t, err)
				assert.False(t, ok)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.wantOK, ok)
			assert.Equal(t, c.wantID, got)
		})
	}
}

func TestValidateRDMADriverTargetPath(t *testing.T) {
	cases := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{name: "valid driver file", path: "/etc/libibverbs.d/hrn5.driver"},
		{name: "valid shared library in usr lib64", path: "/usr/lib64/libhrn5.so.1"},
		{name: "valid shared library in usr lib", path: "/usr/lib/aarch64-linux-gnu/libibverbs/libhrn5-rdmav34.so"},
		{name: "valid shared library in lib64", path: "/lib64/libhrn5.so"},
		{name: "valid ascend runtime library", path: "/usr/local/Ascend/driver/lib64/libhrn5.so"},
		{name: "disallowed devices prefix", path: "/devices/custom.so", wantErr: true},
		{name: "disallowed etc shadow", path: "/etc/shadow", wantErr: true},
		{name: "disallowed etc ssh key", path: "/etc/ssh/ssh_host_rsa_key", wantErr: true},
		{name: "disallowed root file", path: "/root/.ssh/id_rsa", wantErr: true},
		{name: "disallowed allowlist dir itself", path: "/usr/lib64", wantErr: true},
		{name: "empty path", path: "", wantErr: true},
		{name: "relative path", path: "usr/lib64/libhrn5.so", wantErr: true},
		{name: "root path", path: "/", wantErr: true},
		{name: "trailing slash non-canonical", path: "/usr/lib64/", wantErr: true},
		{name: "double slash non-canonical", path: "/usr//lib64/libhrn5.so", wantErr: true},
		{name: "dot segment non-canonical", path: "/usr/./lib64/libhrn5.so", wantErr: true},
		{name: "dotdot traversal", path: "/usr/lib64/../lib/libhrn5.so", wantErr: true},
		{name: "asterisk wildcard", path: "/usr/lib64/libhrn5.so*", wantErr: true},
		{name: "question wildcard", path: "/usr/lib64/libhrn5.so.?", wantErr: true},
		{name: "bracket wildcard", path: "/usr/lib64/libhrn[5].so", wantErr: true},
		{name: "dev root", path: "/dev", wantErr: true},
		{name: "dev child", path: "/dev/infiniband/uverbs0", wantErr: true},
		{name: "proc root", path: "/proc", wantErr: true},
		{name: "proc child", path: "/proc/self/environ", wantErr: true},
		{name: "sys root", path: "/sys", wantErr: true},
		{name: "sys child", path: "/sys/class/infiniband", wantErr: true},
		{name: "nul byte", path: "/usr/lib64/libhrn5\x00.so", wantErr: true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateRDMADriverTargetPath(c.path)
			if c.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestParseAndSelectRDMADriverRules(t *testing.T) {
	conf := `
# Comment line
   
0xcc08 *      *      vendor_only
0xcc08 0x8200 *      hrn5_base
0xCC08 8200   *      hrn5_extra
0xcc08 0x8200 *      hrn5_base
0xcc08 0x8200 0x0200 hrn5_exact
0x1234 *      0x0300 tie_first
0x1234 0x5678 *      tie_second
0x1234 *      0x0300 tie_first_extra
# Invalid lines ignored
0xcc08 0x8200 * ../escape
0xcc08 0x8200 * bad/name
0xcc08 0x8200 * bad*name
0xcc08 0x8200 * 9starts_with_digit
0xcc08 0x8200 only_three
nothex 0x8200 * bad_hex
`
	rules := parseRDMADriverConfig(logr.Discard(), []byte(conf))

	cases := []struct {
		name      string
		hwID      rdmaHardwareID
		wantCols  []string
		wantMatch bool
	}{
		{
			name: "three exact fields beat two exact fields",
			hwID: rdmaHardwareID{
				vendor:       0xcc08,
				device:       0x8200,
				classCode:    0x0200,
				hasClassCode: true,
			},
			wantCols:  []string{"hrn5_exact"},
			wantMatch: true,
		},
		{
			name: "absent class_code matches wildcard triple and loads all deduplicated collections",
			hwID: rdmaHardwareID{
				vendor:       0xcc08,
				device:       0x8200,
				hasClassCode: false,
			},
			wantCols:  []string{"hrn5_base", "hrn5_extra"},
			wantMatch: true,
		},
		{
			name: "specificity tie between distinct triples breaks by table order",
			hwID: rdmaHardwareID{
				vendor:       0x1234,
				device:       0x5678,
				classCode:    0x0300,
				hasClassCode: true,
			},
			wantCols:  []string{"tie_first", "tie_first_extra"},
			wantMatch: true,
		},
		{
			name: "unmatched hardware ID returns false",
			hwID: rdmaHardwareID{
				vendor: 0x15b3,
				device: 0x1017,
			},
			wantMatch: false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cols, matched := selectRDMADriverCollections(rules, c.hwID)
			assert.Equal(t, c.wantMatch, matched)
			assert.Equal(t, c.wantCols, cols)
		})
	}
}

func TestAppendRDMADriverMounts(t *testing.T) {
	const (
		primaryDir   = "/usr/local/Ascend/Ascend-Docker-Runtime"
		secondaryDir = "/etc/ascend-docker-runtime.d"
	)

	cases := []struct {
		name         string
		grants       []string
		setupSysfs   func(f *verbsFixture)
		setupHost    func(t *testing.T, root string)
		nilHostFS    bool
		initialMount []*Mount
		wantMounts   []string
	}{
		{
			name:   "built-in fallback mounts verified hrn5 regular files and in-root symlinks",
			grants: []string{"hrn5_0"},
			setupSysfs: func(f *verbsFixture) {
				addRDMADeviceHardwareID(f, "hrn5_0", "devices/ub0/00015", "0xCC08\n", "8200\n", "")
			},
			setupHost: func(t *testing.T, root string) {
				writeHostFile(t, root, "/etc/libibverbs.d/hrn5.driver", "driver hrn5\n")
				writeHostFile(t, root, "/usr/lib64/libhrn5.so.1", "elf")
				symlinkHostPath(t, root, "/usr/lib64/libhrn5.so", "libhrn5.so.1")
				// Dangling symlink is skipped cleanly.
				symlinkHostPath(t, root, "/usr/lib64/libc_sec.so", "libc_sec.so.missing")
			},
			wantMounts: []string{
				"ro:/etc/libibverbs.d/hrn5.driver",
				"ro:/usr/lib64/libhrn5.so",
				"ro:/usr/lib64/libhrn5.so.1",
			},
		},
		{
			name:   "host rdma_devices.conf overrides built-in rule for matching vendor and device",
			grants: []string{"hrn5_0"},
			setupSysfs: func(f *verbsFixture) {
				addRDMADeviceHardwareID(f, "hrn5_0", "devices/ub0/00015", "0xcc08\n", "0x8200\n", "")
			},
			setupHost: func(t *testing.T, root string) {
				writeHostFile(t, root, primaryDir+"/rdma_devices.conf", "0xcc08 0x8200 * custom_hrn5\n")
				writeHostFile(t, root, primaryDir+"/custom_hrn5.list", "# override\n/usr/lib64/libcustom_hrn5.so\n")
				writeHostFile(t, root, "/usr/lib64/libcustom_hrn5.so", "elf")
				// Built-in library also exists on host, but host config must win.
				writeHostFile(t, root, "/etc/libibverbs.d/hrn5.driver", "driver hrn5\n")
			},
			wantMounts: []string{"ro:/usr/lib64/libcustom_hrn5.so"},
		},
		{
			name:   "secondary config directory is used when primary is absent",
			grants: []string{"hrn5_0"},
			setupSysfs: func(f *verbsFixture) {
				addRDMADeviceHardwareID(f, "hrn5_0", "devices/ub0/00015", "0xcc08\n", "0x8200\n", "")
			},
			setupHost: func(t *testing.T, root string) {
				writeHostFile(t, root, secondaryDir+"/rdma_devices.conf", "0xcc08 0x8200 * alt_driver\n")
				writeHostFile(t, root, secondaryDir+"/alt_driver.list", "/usr/lib64/libalt.so\n")
				writeHostFile(t, root, "/usr/lib64/libalt.so", "elf")
			},
			wantMounts: []string{"ro:/usr/lib64/libalt.so"},
		},
		{
			name:   "per-device fallback applies when host config only defines another vendor/device",
			grants: []string{"custom_0", "hrn5_0"},
			setupSysfs: func(f *verbsFixture) {
				addRDMADeviceHardwareID(f, "custom_0", "devices/pci0/0000:01:00.0", "0x1234\n", "0x5678\n", "")
				addRDMADeviceHardwareID(f, "hrn5_0", "devices/ub0/00015", "0xcc08\n", "0x8200\n", "")
			},
			setupHost: func(t *testing.T, root string) {
				writeHostFile(t, root, primaryDir+"/rdma_devices.conf", "0x1234 0x5678 * custom_nic\n")
				writeHostFile(t, root, primaryDir+"/custom_nic.list", "/usr/lib64/libcustom_nic.so\n")
				writeHostFile(t, root, "/usr/lib64/libcustom_nic.so", "elf")
				writeHostFile(t, root, "/etc/libibverbs.d/hrn5.driver", "driver hrn5\n")
			},
			wantMounts: []string{
				"ro:/usr/lib64/libcustom_nic.so",
				"ro:/etc/libibverbs.d/hrn5.driver",
			},
		},
		{
			name:   "symlink rdma_devices.conf is rejected and falls back cleanly",
			grants: []string{"mlx5_0"},
			setupSysfs: func(f *verbsFixture) {
				addRDMADeviceHardwareID(f, "mlx5_0", "devices/pci0/0000:02:00.0", "0x15b3\n", "0x1017\n", "")
			},
			setupHost: func(t *testing.T, root string) {
				writeHostFile(t, root, "/tmp/evil.conf", "0x15b3 0x1017 * evil\n")
				symlinkHostPath(t, root, primaryDir+"/rdma_devices.conf", "/tmp/evil.conf")
				writeHostFile(t, root, primaryDir+"/evil.list", "/usr/lib64/libevil.so\n")
				writeHostFile(t, root, "/usr/lib64/libevil.so", "elf")
			},
			wantMounts: nil,
		},
		{
			name:   "symlink collection list is rejected without mounting its targets",
			grants: []string{"hrn5_0"},
			setupSysfs: func(f *verbsFixture) {
				addRDMADeviceHardwareID(f, "hrn5_0", "devices/ub0/00015", "0xcc08\n", "0x8200\n", "")
			},
			setupHost: func(t *testing.T, root string) {
				writeHostFile(t, root, primaryDir+"/rdma_devices.conf", "0xcc08 0x8200 * evil\n")
				writeHostFile(t, root, "/tmp/evil.list", "/usr/lib64/libevil.so\n")
				symlinkHostPath(t, root, primaryDir+"/evil.list", "/tmp/evil.list")
				writeHostFile(t, root, "/usr/lib64/libevil.so", "elf")
			},
			wantMounts: nil,
		},
		{
			name:   "invalid target paths, directories, and host-root escaping symlinks are rejected",
			grants: []string{"hrn5_0"},
			setupSysfs: func(f *verbsFixture) {
				addRDMADeviceHardwareID(f, "hrn5_0", "devices/ub0/00015", "0xcc08\n", "0x8200\n", "")
			},
			setupHost: func(t *testing.T, root string) {
				outside := filepath.Join(t.TempDir(), "secret.so")
				require.NoError(t, os.WriteFile(outside, []byte("secret"), 0o644))

				writeHostFile(t, root, primaryDir+"/rdma_devices.conf", "0xcc08 0x8200 * mixed\n")
				writeHostFile(t, root, primaryDir+"/mixed.list",
					"/\n"+
						"/dev/null\n"+
						"/proc/cpuinfo\n"+
						"/sys/class/infiniband\n"+
						"/etc/shadow\n"+
						"/root/secret\n"+
						"/usr/lib64/../lib/libgood.so\n"+
						"/usr/lib64/lib*.so\n"+
						"/usr/lib64\n"+
						"/usr/lib64/escape.so\n"+
						"/usr/lib64/proc_leak.so\n"+
						"/usr/lib64/sys_leak.so\n"+
						"/usr/lib64/shadow_leak.so\n"+
						"/usr/lib64/dir_link\n"+
						"/usr/lib64/libgood.so\n"+
						"/usr/lib64/libgood.so\n",
				)
				require.NoError(t, os.MkdirAll(filepath.Join(root, "usr/lib64/subdir"), 0o755))
				symlinkHostPath(t, root, "/usr/lib64/dir_link", "subdir")
				symlinkHostPath(t, root, "/usr/lib64/escape.so", "../../../../../../../../"+outside)
				writeHostFile(t, root, "/proc/1/environ", "secret")
				symlinkHostPath(t, root, "/usr/lib64/proc_leak.so", "/proc/1/environ")
				writeHostFile(t, root, "/sys/kernel/notes", "kernel")
				symlinkHostPath(t, root, "/usr/lib64/sys_leak.so", "/sys/kernel/notes")
				writeHostFile(t, root, "/etc/shadow", "root:*:0:0:::")
				writeHostFile(t, root, "/root/secret", "secret")
				symlinkHostPath(t, root, "/usr/lib64/shadow_leak.so", "/etc/shadow")
				writeHostFile(t, root, "/usr/lib64/libgood.so", "elf")
			},
			wantMounts: []string{"ro:/usr/lib64/libgood.so"},
		},
		{
			name:   "non-matching mlx5 HCA mounts zero hrn5 files",
			grants: []string{"mlx5_0"},
			setupSysfs: func(f *verbsFixture) {
				addRDMADeviceHardwareID(f, "mlx5_0", "devices/pci0/0000:02:00.0", "0x15b3\n", "0x1017\n", "")
			},
			setupHost: func(t *testing.T, root string) {
				writeHostFile(t, root, "/etc/libibverbs.d/hrn5.driver", "driver hrn5\n")
				writeHostFile(t, root, "/usr/lib64/libhrn5.so.1", "elf")
			},
			wantMounts: nil,
		},
		{
			name:   "existing mounts are never overwritten or duplicated",
			grants: []string{"hrn5_0", "hrn5_1"},
			setupSysfs: func(f *verbsFixture) {
				addRDMADeviceHardwareID(f, "hrn5_0", "devices/ub0/00015", "0xcc08\n", "0x8200\n", "")
				addRDMADeviceHardwareID(f, "hrn5_1", "devices/ub0/00016", "0xcc08\n", "0x8200\n", "")
			},
			setupHost: func(t *testing.T, root string) {
				writeHostFile(t, root, "/etc/libibverbs.d/hrn5.driver", "driver hrn5\n")
				writeHostFile(t, root, "/usr/lib64/libhrn5.so.1", "elf")
			},
			initialMount: []*Mount{{
				HostPath:      "/etc/libibverbs.d/hrn5.driver",
				ContainerPath: "/etc/libibverbs.d/hrn5.driver",
				ReadOnly:      false,
			}},
			wantMounts: []string{
				"rw:/etc/libibverbs.d/hrn5.driver",
				"ro:/usr/lib64/libhrn5.so.1",
			},
		},
		{
			name:   "nil hostFS degrades cleanly with zero mounts",
			grants: []string{"hrn5_0"},
			setupSysfs: func(f *verbsFixture) {
				addRDMADeviceHardwareID(f, "hrn5_0", "devices/ub0/00015", "0xcc08\n", "0x8200\n", "")
			},
			nilHostFS:  true,
			wantMounts: nil,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newVerbsFixture(t)
			c.setupSysfs(f)

			var hfs *hostfs.ReadOnlyHostFS
			if !c.nilHostFS {
				root, opened := newTestHostRootFS(t)
				hfs = opened
				if c.setupHost != nil {
					c.setupHost(t, root)
				}
			}

			resp := &ContainerAllocateResponse{Mounts: append([]*Mount(nil), c.initialMount...)}
			appendRDMADriverMounts(logr.Discard(), hfs, f.root, c.grants, resp)

			if len(c.wantMounts) == 0 {
				assert.Empty(t, resp.Mounts)
				return
			}
			assert.Equal(t, c.wantMounts, mountSpecsOf(resp))
			for _, m := range resp.Mounts {
				assert.Equal(t, m.HostPath, m.ContainerPath)
			}
		})
	}
}
