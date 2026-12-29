// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package enflame

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	klog "k8s.io/klog/v2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/deviceplugin"
)

func makeValidHostRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"etc", "proc", "usr"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o755))
	}
	return root
}

func TestPreflightContainerRuntime(t *testing.T) {
	validJSON := `{
		"utilityBins": ["efsmi"],
		"utilityLibs": ["libefml.so"],
		"mainDevice": ["/dev/gcu"],
		"driverDevice": ["/dev/gcuctl"]
	}`

	cases := []struct {
		name           string
		setupHostRoot  func(t *testing.T) string
		wantState      device.PreflightState
		wantDetailSubs []string
		wantReasonSubs []string
	}{
		{
			name: "empty HostRoot reports unavailable with clear reason",
			setupHostRoot: func(*testing.T) string {
				return ""
			},
			wantState:      device.PreflightStateUnavailable,
			wantReasonSubs: []string{"no host root"},
		},
		{
			name: "valid topscloud.json passes and reports configured bins, libs, and devices",
			setupHostRoot: func(t *testing.T) string {
				root := makeValidHostRoot(t)
				cfgPath := filepath.Join(root, "etc", "topscloud", "topscloud.json")
				require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
				require.NoError(t, os.WriteFile(cfgPath, []byte(validJSON), 0o600))
				return root
			},
			wantState:      device.PreflightStateOK,
			wantDetailSubs: []string{"efsmi", "libefml.so", "/dev/gcu"},
		},
		{
			name:           "missing topscloud.json reports unavailable",
			setupHostRoot:  makeValidHostRoot,
			wantState:      device.PreflightStateUnavailable,
			wantReasonSubs: []string{"/etc/topscloud/topscloud.json", "enflame-container-toolkit"},
		},
		{
			name: "invalid JSON reports unavailable",
			setupHostRoot: func(t *testing.T) string {
				root := makeValidHostRoot(t)
				cfgPath := filepath.Join(root, "etc", "topscloud", "topscloud.json")
				require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
				require.NoError(t, os.WriteFile(cfgPath, []byte("{not-json"), 0o600))
				return root
			},
			wantState:      device.PreflightStateUnavailable,
			wantReasonSubs: []string{"not valid JSON"},
		},
		{
			name: "relative symlink escaping host root is blocked by hostfs",
			setupHostRoot: func(t *testing.T) string {
				outside := t.TempDir()
				outsideFile := filepath.Join(outside, "topscloud.json")
				require.NoError(t, os.WriteFile(outsideFile, []byte(validJSON), 0o600))

				root := makeValidHostRoot(t)
				cfgDir := filepath.Join(root, "etc", "topscloud")
				require.NoError(t, os.MkdirAll(cfgDir, 0o755))
				relEscape, err := filepath.Rel(cfgDir, outsideFile)
				require.NoError(t, err)
				require.NoError(t, os.Symlink(relEscape, filepath.Join(cfgDir, "topscloud.json")))
				return root
			},
			wantState:      device.PreflightStateUnavailable,
			wantReasonSubs: []string{"escapes host root"},
		},
		{
			name: "absolute symlink targeting outside file never escapes into container filesystem",
			setupHostRoot: func(t *testing.T) string {
				outside := t.TempDir()
				outsideFile := filepath.Join(outside, "topscloud.json")
				require.NoError(t, os.WriteFile(outsideFile, []byte(validJSON), 0o600))

				root := makeValidHostRoot(t)
				cfgDir := filepath.Join(root, "etc", "topscloud")
				require.NoError(t, os.MkdirAll(cfgDir, 0o755))
				require.NoError(t, os.Symlink(outsideFile, filepath.Join(cfgDir, "topscloud.json")))
				return root
			},
			wantState:      device.PreflightStateUnavailable,
			wantReasonSubs: []string{"not accessible"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pf := NewPreflighter(device.PreflighterOptions{
				Logger:   klog.Background(),
				HostRoot: tc.setupHostRoot(t),
			}).(*preflighter)

			chk := pf.checkContainerRuntime()
			assert.Equal(t, capContainerRuntime, chk.Capability)
			assert.Equal(t, device.PreflightModeOf(workercore.DeviceAllocationModeExclusive), chk.Mode)
			assert.Equal(t, device.PreflightDepthDeclared, chk.Depth)
			assert.Equal(t, tc.wantState, chk.State)
			if tc.wantState == device.PreflightStateOK {
				assert.Empty(t, chk.Reason)
			} else {
				assert.NotEmpty(t, chk.Reason)
			}
			for _, sub := range tc.wantDetailSubs {
				assert.Contains(t, chk.Detail, sub)
			}
			for _, sub := range tc.wantReasonSubs {
				assert.Contains(t, chk.Reason, sub)
			}
		})
	}
}

func TestPreflightAccelerator_VirtDrsAndSimulatedResponders(t *testing.T) {
	hostRoot := makeValidHostRoot(t)
	cfgPath := filepath.Join(hostRoot, "etc", "topscloud", "topscloud.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(cfgPath), 0o755))
	require.NoError(t, os.WriteFile(cfgPath, []byte(`{
		"utilityBins": ["efsmi"],
		"utilityLibs": ["libefml.so"],
		"mainDevice": ["/dev/gcu"]
	}`), 0o600))

	cases := []struct {
		name           string
		hostRoot       string
		physicalIdx    []uint32
		snap           virtDrsSnapshot
		wantRuntime    device.PreflightState
		wantVirtDrs    device.PreflightState
		wantInjection  device.PreflightState
		wantDetailSubs []string
	}{
		{
			name:        "valid hostRoot, DRS enabled, and valid minor pass all five checks",
			hostRoot:    hostRoot,
			physicalIdx: []uint32{2},
			snap: virtDrsSnapshot{
				byUUID: map[string]virtDrsCardProbe{
					testCardID0: {
						virtOK:     true,
						virtMode:   "HOST",
						drsOK:      true,
						drsEnabled: true,
						drsPending: true,
					},
				},
			},
			wantRuntime:    device.PreflightStateOK,
			wantVirtDrs:    device.PreflightStateOK,
			wantInjection:  device.PreflightStateOK,
			wantDetailSubs: []string{"mode=DRS", "drs=enabled", "ENFLAME_VISIBLE_DEVICES=2"},
		},
		{
			name:        "SRIOV_PF with unsupported DRS degrades gracefully",
			hostRoot:    hostRoot,
			physicalIdx: []uint32{0},
			snap: virtDrsSnapshot{
				byBDF: map[string]virtDrsCardProbe{
					"0000:2b:00.0": {
						virtOK:   true,
						virtMode: "SRIOV_PF",
					},
				},
			},
			wantRuntime:    device.PreflightStateOK,
			wantVirtDrs:    device.PreflightStateOK,
			wantInjection:  device.PreflightStateOK,
			wantDetailSubs: []string{"mode=SRIOV_PF", "drs=unsupported"},
		},
		{
			name:        "unsupported virt and DRS reports not-declared cleanly",
			hostRoot:    hostRoot,
			physicalIdx: []uint32{0},
			snap: virtDrsSnapshot{
				unsupported: true,
			},
			wantRuntime:   device.PreflightStateOK,
			wantVirtDrs:   device.PreflightStateNotDeclared,
			wantInjection: device.PreflightStateOK,
		},
		{
			name:        "empty hostRoot, probe init error, and missing minor fail closed as unavailable",
			hostRoot:    "",
			physicalIdx: nil,
			snap: virtDrsSnapshot{
				initErr: errors.New("libefml missing"),
			},
			wantRuntime:   device.PreflightStateUnavailable,
			wantVirtDrs:   device.PreflightStateUnavailable,
			wantInjection: device.PreflightStateUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pf := NewPreflighter(device.PreflighterOptions{
				Logger:   klog.Background(),
				HostRoot: tc.hostRoot,
			}).(*preflighter)
			pf.probeVirtDrs = func() virtDrsSnapshot { return tc.snap }

			grp := pf.PreflightAccelerator(device.DevicesGroupList{{
				ID:           testGroupID,
				Manufacturer: Manufacturer,
				Name:         "S60",
				Memory:       49152,
				Accelerators: []workercore.Accelerator{{
					ID:              testCardID0,
					Index:           0,
					PhysicalIndexes: tc.physicalIdx,
					Topology:        workercore.DeviceTopology{PciBusID: "0000:2b:00.0"},
				}},
			}})

			assert.Equal(t, Manufacturer, grp.Manufacturer)
			assert.False(t, grp.Timestamp.IsZero())
			assert.Contains(t, grp.Note, "does not support logical slicing or hardware partitioning")
			require.Len(t, grp.Checks, 5)

			byKey := make(map[string]device.PreflightCheck, len(grp.Checks))
			var details string
			for _, c := range grp.Checks {
				assert.Equal(t, testCardID0, c.Accelerator)
				byKey[c.Capability+":"+c.Mode] = c
				details += " " + c.Detail
			}

			assert.Equal(t, tc.wantRuntime, byKey[capContainerRuntime+":exclusive"].State)
			assert.Equal(t, tc.wantVirtDrs, byKey[capVirtDrsMode+":partitioned"].State)
			assert.Equal(t, tc.wantInjection, byKey[capDeviceInjection+":exclusive"].State)
			assert.Equal(t, tc.wantInjection, byKey[capDeviceInjection+":shared"].State)
			assert.Equal(t, tc.wantInjection, byKey[capSidecarVisibility+":visibility"].State)

			for _, sub := range tc.wantDetailSubs {
				assert.Contains(t, details, sub)
			}
		})
	}
}

func TestPreflightResponder_MatchesProductionForSupportedModes(t *testing.T) {
	devs := testDevices(
		workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{1}},
		workercore.Accelerator{ID: testCardID1, Index: 1, PhysicalIndexes: []uint32{3}},
	)
	allocated := testAllocated(testCardID0, testCardID1)

	modes := []workercore.DeviceAllocationMode{
		workercore.DeviceAllocationModeExclusive,
		workercore.DeviceAllocationModeShared,
		workercore.DeviceAllocationModeVisibility,
	}

	for _, mode := range modes {
		t.Run(mode.String(), func(t *testing.T) {
			prodSrv, ok := newServer(klog.Background(), mode).(deviceplugin.ContainerAllocateResponder)
			require.True(t, ok)
			want, err := prodSrv.GetContainerAllocateResponse(
				context.Background(), &core.Pod{}, &core.Container{Name: "main"}, devs, allocated,
			)
			require.NoError(t, err)

			pf, ok := NewPreflighter(device.PreflighterOptions{
				Logger: klog.Background(),
			}).(deviceplugin.AcceleratorInjectionPreflighter)
			require.True(t, ok, "enflame preflighter must implement AcceleratorInjectionPreflighter")

			preSrv, restore, err := pf.PreflightResponder(mode)
			require.NoError(t, err)
			defer restore()

			got, err := preSrv.GetContainerAllocateResponse(
				context.Background(), &core.Pod{}, &core.Container{Name: "main"}, devs, allocated,
			)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestPreflightResponder_RejectsUnsupportedModes(t *testing.T) {
	cases := []struct {
		name string
		mode workercore.DeviceAllocationMode
	}{
		{name: "sliced mode is rejected", mode: workercore.DeviceAllocationModeSliced},
		{name: "partitioned mode is rejected", mode: workercore.DeviceAllocationModePartitioned},
		{name: "none mode is rejected", mode: workercore.DeviceAllocationModeNone},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origLib, origPods := deviceplugin.OperatorLibDir, deviceplugin.OperatorPodsDir

			pf, ok := NewPreflighter(device.PreflighterOptions{
				Logger: klog.Background(),
			}).(deviceplugin.AcceleratorInjectionPreflighter)
			require.True(t, ok)

			responder, restore, err := pf.PreflightResponder(tc.mode)
			require.Error(t, err)
			assert.Nil(t, responder)
			assert.Nil(t, restore)
			assert.Equal(t, origLib, deviceplugin.OperatorLibDir)
			assert.Equal(t, origPods, deviceplugin.OperatorPodsDir)
		})
	}
}

func TestPreflightResponder_RedirectsSharedHostPathsAndRestores(t *testing.T) {
	origLib, origPods := deviceplugin.OperatorLibDir, deviceplugin.OperatorPodsDir

	pf, ok := NewPreflighter(device.PreflighterOptions{
		Logger: klog.Background(),
	}).(deviceplugin.AcceleratorInjectionPreflighter)
	require.True(t, ok)

	_, restore, err := pf.PreflightResponder(workercore.DeviceAllocationModeExclusive)
	require.NoError(t, err)

	assert.NotEqual(t, origLib, deviceplugin.OperatorLibDir)
	assert.NotEqual(t, origPods, deviceplugin.OperatorPodsDir)

	restore()

	assert.Equal(t, origLib, deviceplugin.OperatorLibDir)
	assert.Equal(t, origPods, deviceplugin.OperatorPodsDir)
}
