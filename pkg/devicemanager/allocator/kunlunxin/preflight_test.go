// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package kunlunxin

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	klog "k8s.io/klog/v2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/deviceplugin"
)

type fakeDeviceInfo struct {
	name string
	mode fs.FileMode
}

func (f fakeDeviceInfo) Name() string       { return f.name }
func (f fakeDeviceInfo) Size() int64        { return 0 }
func (f fakeDeviceInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeDeviceInfo) ModTime() time.Time { return time.Time{} }
func (f fakeDeviceInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeDeviceInfo) Sys() any           { return nil }

func TestPreflightResponder_SupportedAndUnsupportedModes(t *testing.T) {
	redirectKunlunxinDevicePaths(t, true, 0)
	pf := NewPreflighter(device.PreflighterOptions{Logger: klog.Background()}).(*preflighter)

	for _, mode := range []workercore.DeviceAllocationMode{
		workercore.DeviceAllocationModeExclusive,
		workercore.DeviceAllocationModeShared,
		workercore.DeviceAllocationModeVisibility,
	} {
		t.Run("supports "+mode.String(), func(t *testing.T) {
			resp, restore, err := pf.PreflightResponder(mode)
			require.NoError(t, err)
			require.NotNil(t, resp)
			require.NotNil(t, restore)
			defer restore()

			devs := testDevices(workercore.Accelerator{ID: testCardID0, Index: 0, PhysicalIndexes: []uint32{0}})
			allocResp, allocErr := resp.GetContainerAllocateResponse(
				context.Background(), nil, &core.Container{Name: "main"}, devs, testAllocated(testCardID0),
			)
			require.NoError(t, allocErr)
			assert.Equal(t, "0", allocResp.GetEnvs()[visibleDevicesEnv])
		})
	}

	origLib, origPods := deviceplugin.OperatorLibDir, deviceplugin.OperatorPodsDir
	for _, mode := range []workercore.DeviceAllocationMode{
		workercore.DeviceAllocationModeSliced,
		workercore.DeviceAllocationModePartitioned,
		workercore.DeviceAllocationModeNone,
	} {
		t.Run("rejects "+mode.String(), func(t *testing.T) {
			resp, restore, err := pf.PreflightResponder(mode)
			require.Error(t, err)
			assert.Nil(t, resp)
			assert.Nil(t, restore)
			assert.Equal(t, origLib, deviceplugin.OperatorLibDir, "unsupported mode must leave OperatorLibDir untouched")
			assert.Equal(t, origPods, deviceplugin.OperatorPodsDir, "unsupported mode must leave OperatorPodsDir untouched")
		})
	}
}

func TestPreflightAccelerator_Checks(t *testing.T) {
	charStat := func(path string) (fs.FileInfo, error) {
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
		return fakeDeviceInfo{name: filepath.Base(path), mode: os.ModeDevice | os.ModeCharDevice}, nil
	}
	regularStat := func(path string) (fs.FileInfo, error) {
		if _, err := os.Stat(path); err != nil {
			return nil, err
		}
		return fakeDeviceInfo{name: filepath.Base(path), mode: 0o644}, nil
	}

	cases := []struct {
		name           string
		withCtrl       bool
		statFn         func(string) (fs.FileInfo, error)
		devMaj         uint32
		devMin         uint32
		sysfsCtrlDev   string
		sysfsNumVFs    string
		sysfsTotalVFs  string
		snap           xpumlSnapshot
		wantCtrl       device.PreflightState
		wantCxpu       device.PreflightState
		wantSriov      device.PreflightState
		wantExclusive  device.PreflightState
		wantShared     device.PreflightState
		wantVisibility device.PreflightState
		wantDetailSubs map[string]string
		wantReasonSubs map[string]string
	}{
		{
			name:          "healthy whole PF with cXPU support passes all six checks",
			withCtrl:      true,
			statFn:        charStat,
			devMaj:        240,
			devMin:        255,
			sysfsCtrlDev:  "240:255\n",
			sysfsNumVFs:   "0\n",
			sysfsTotalVFs: "4\n",
			snap: xpumlSnapshot{
				byUUID: map[string]xpumlCardProbe{
					testCardID0: {
						cxpuMaxOK:        true,
						cxpuMaxInstances: 4,
						cxpuCoresOK:      true,
						cxpuTotalCores:   64,
						cxpuUsedCores:    16,
						cxpuFreeCores:    48,
						cxpuMemOK:        true,
						cxpuTotalMemMiB:  98304,
						cxpuUsedMemMiB:   24576,
						cxpuFreeMemMiB:   73728,
						vxpuOK:           true,
						vxpuMode:         "SRIOV_OFF",
					},
				},
			},
			wantCtrl:       device.PreflightStateOK,
			wantCxpu:       device.PreflightStateOK,
			wantSriov:      device.PreflightStateOK,
			wantExclusive:  device.PreflightStateOK,
			wantShared:     device.PreflightStateOK,
			wantVisibility: device.PreflightStateOK,
			wantDetailSubs: map[string]string{
				capControlDevice + ":exclusive":      "240:255",
				capCxpuCapability + ":sliced":        "maxInstances=4",
				capSriovVxpuMode + ":exclusive":      "state=whole-pf (vxpuMode=SRIOV_OFF, sriov_numvfs=0, sriov_totalvfs=4)",
				capDeviceInjection + ":exclusive":    "XPU_VISIBLE_DEVICES=0",
				capSidecarVisibility + ":visibility": "sidecar allocation matches",
			},
		},
		{
			name:          "unsupported cXPU reports not-declared and split PF reports sriov-split detail",
			withCtrl:      true,
			statFn:        charStat,
			devMaj:        240,
			devMin:        255,
			sysfsCtrlDev:  "240:255\n",
			sysfsNumVFs:   "2\n",
			sysfsTotalVFs: "4\n",
			snap: xpumlSnapshot{
				cxpuUnsupported: true,
				byUUID: map[string]xpumlCardProbe{
					testCardID0: {
						vxpuOK:   true,
						vxpuMode: "SRIOV_ON",
					},
				},
			},
			wantCtrl:       device.PreflightStateOK,
			wantCxpu:       device.PreflightStateNotDeclared,
			wantSriov:      device.PreflightStateOK,
			wantExclusive:  device.PreflightStateOK,
			wantShared:     device.PreflightStateOK,
			wantVisibility: device.PreflightStateOK,
			wantDetailSubs: map[string]string{
				capSriovVxpuMode + ":exclusive": "state=sriov-split (vxpuMode=SRIOV_ON, sriov_numvfs=2, sriov_totalvfs=4)",
			},
		},
		{
			name:           "mismatched control device major:minor fails control-device check",
			withCtrl:       true,
			statFn:         charStat,
			devMaj:         240,
			devMin:         255,
			sysfsCtrlDev:   "241:255\n",
			snap:           xpumlSnapshot{initErr: errors.New("libxpuml unavailable")},
			wantCtrl:       device.PreflightStateUnavailable,
			wantCxpu:       device.PreflightStateUnavailable,
			wantSriov:      device.PreflightStateOK,
			wantExclusive:  device.PreflightStateOK,
			wantShared:     device.PreflightStateOK,
			wantVisibility: device.PreflightStateOK,
			wantReasonSubs: map[string]string{
				capControlDevice + ":exclusive": "does not match",
				capCxpuCapability + ":sliced":   "libxpuml unavailable",
			},
		},
		{
			name:           "non-char control device fails control-device and injection checks",
			withCtrl:       true,
			statFn:         regularStat,
			devMaj:         240,
			devMin:         255,
			sysfsCtrlDev:   "240:255\n",
			snap:           xpumlSnapshot{cxpuUnsupported: true},
			wantCtrl:       device.PreflightStateUnavailable,
			wantCxpu:       device.PreflightStateNotDeclared,
			wantSriov:      device.PreflightStateOK,
			wantExclusive:  device.PreflightStateUnavailable,
			wantShared:     device.PreflightStateUnavailable,
			wantVisibility: device.PreflightStateOK,
			wantReasonSubs: map[string]string{
				capControlDevice + ":exclusive": "not a character device",
			},
		},
		{
			name:           "missing control device fails control-device and all simulated allocations",
			withCtrl:       false,
			statFn:         charStat,
			devMaj:         240,
			devMin:         255,
			sysfsCtrlDev:   "240:255\n",
			snap:           xpumlSnapshot{cxpuUnsupported: true},
			wantCtrl:       device.PreflightStateUnavailable,
			wantCxpu:       device.PreflightStateNotDeclared,
			wantSriov:      device.PreflightStateOK,
			wantExclusive:  device.PreflightStateUnavailable,
			wantShared:     device.PreflightStateUnavailable,
			wantVisibility: device.PreflightStateUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			redirectKunlunxinDevicePaths(t, tc.withCtrl, 0)
			sysfsDir := t.TempDir()
			ctrlSysfs := filepath.Join(sysfsDir, "xpuctrl_dev")
			require.NoError(t, os.WriteFile(ctrlSysfs, []byte(tc.sysfsCtrlDev), 0o600))

			bdf := "0000:3a:00.0"
			if tc.sysfsNumVFs != "" || tc.sysfsTotalVFs != "" {
				bdfDir := filepath.Join(sysfsDir, bdf)
				require.NoError(t, os.MkdirAll(bdfDir, 0o755))
				if tc.sysfsNumVFs != "" {
					require.NoError(t, os.WriteFile(filepath.Join(bdfDir, "sriov_numvfs"), []byte(tc.sysfsNumVFs), 0o600))
				}
				if tc.sysfsTotalVFs != "" {
					require.NoError(t, os.WriteFile(filepath.Join(bdfDir, "sriov_totalvfs"), []byte(tc.sysfsTotalVFs), 0o600))
				}
			}

			pf := NewPreflighter(device.PreflighterOptions{Logger: klog.Background()}).(*preflighter)
			pf.statDevice = tc.statFn
			pf.deviceMajorMinor = func(_ string, _ fs.FileInfo) (uint32, uint32, error) {
				return tc.devMaj, tc.devMin, nil
			}
			pf.controlSysfsDevPath = ctrlSysfs
			pf.sysfsPCIDevicesPath = sysfsDir
			pf.probeXPUML = func() xpumlSnapshot { return tc.snap }

			grp := pf.PreflightAccelerator(device.DevicesGroupList{{
				ID:           testGroupID,
				Manufacturer: Manufacturer,
				Name:         "P800",
				Memory:       98304,
				Accelerators: []workercore.Accelerator{{
					ID:              testCardID0,
					Index:           0,
					PhysicalIndexes: []uint32{0},
					Topology:        workercore.DeviceTopology{PciBusID: bdf},
				}},
			}})

			assert.Equal(t, Manufacturer, grp.Manufacturer)
			assert.Equal(t, unsupportedSlicingNote, grp.Note)
			require.Len(t, grp.Checks, 6)

			byKey := make(map[string]device.PreflightCheck, len(grp.Checks))
			for _, c := range grp.Checks {
				byKey[c.Capability+":"+c.Mode] = c
			}

			assert.Equal(t, tc.wantCtrl, byKey[capControlDevice+":exclusive"].State)
			assert.Equal(t, tc.wantCxpu, byKey[capCxpuCapability+":sliced"].State)
			assert.Equal(t, tc.wantSriov, byKey[capSriovVxpuMode+":exclusive"].State)
			assert.Equal(t, tc.wantExclusive, byKey[capDeviceInjection+":exclusive"].State)
			assert.Equal(t, tc.wantShared, byKey[capDeviceInjection+":shared"].State)
			assert.Equal(t, tc.wantVisibility, byKey[capSidecarVisibility+":visibility"].State)

			for key, sub := range tc.wantDetailSubs {
				assert.Contains(t, byKey[key].Detail, sub, "detail for %s", key)
			}
			for key, sub := range tc.wantReasonSubs {
				assert.Contains(t, byKey[key].Reason, sub, "reason for %s", key)
			}
		})
	}
}
