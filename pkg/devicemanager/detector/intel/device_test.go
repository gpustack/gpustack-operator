package intel

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/zes"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/nodefeature"
)

func copyCString[C ~int8 | ~uint8](dst []C, s string) {
	for i := 0; i < len(s) && i < len(dst)-1; i++ {
		dst[i] = C(s[i])
	}
}

type fakeMemModule struct {
	state zes.MemState
	ret   zes.Return
}

func (m *fakeMemModule) GetState() (zes.MemState, zes.Return) {
	return m.state, m.ret
}

type fakeTempSensor struct {
	props zes.TempProperties
	pRet  zes.Return
	temp  float64
	sRet  zes.Return
}

func (s *fakeTempSensor) GetProperties() (zes.TempProperties, zes.Return) {
	return s.props, s.pRet
}

func (s *fakeTempSensor) GetState() (float64, zes.Return) {
	return s.temp, s.sRet
}

type fakeEngine struct {
	props      zes.EngineProperties
	pRet       zes.Return
	activities []zes.EngineStats
	aRet       zes.Return
	mu         sync.Mutex
	calls      int
}

func (e *fakeEngine) GetProperties() (zes.EngineProperties, zes.Return) {
	return e.props, e.pRet
}

func (e *fakeEngine) GetActivity() (zes.EngineStats, zes.Return) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.aRet.IsSuccess() {
		return zes.EngineStats{}, e.aRet
	}
	if len(e.activities) == 0 {
		return zes.EngineStats{}, zes.ZE_RESULT_SUCCESS
	}
	idx := e.calls
	if idx >= len(e.activities) {
		idx = len(e.activities) - 1
	}
	e.calls++
	return e.activities[idx], zes.ZE_RESULT_SUCCESS
}

type fakePowerDomain struct {
	props    zes.PowerProperties
	pRet     zes.Return
	counters []zes.PowerEnergyCounter
	cRet     zes.Return
	mu       sync.Mutex
	calls    int
}

func (p *fakePowerDomain) GetProperties() (zes.PowerProperties, zes.Return) {
	return p.props, p.pRet
}

func (p *fakePowerDomain) GetEnergyCounter() (zes.PowerEnergyCounter, zes.Return) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.cRet.IsSuccess() {
		return zes.PowerEnergyCounter{}, p.cRet
	}
	if len(p.counters) == 0 {
		return zes.PowerEnergyCounter{}, zes.ZE_RESULT_SUCCESS
	}
	idx := p.calls
	if idx >= len(p.counters) {
		idx = len(p.counters) - 1
	}
	p.calls++
	return p.counters[idx], zes.ZE_RESULT_SUCCESS
}

type fakeDevice struct {
	mu       sync.Mutex
	props    zes.DeviceProperties
	propsRet zes.Return
	pciProps zes.PciProperties
	pciRet   zes.Return

	memModules []sysmanMemoryModule
	memRet     zes.Return

	tempSensors []sysmanTemperatureSensor
	tempRet     zes.Return

	engines   []sysmanEngine
	engineRet zes.Return

	powerDomains []sysmanPowerDomain
	powerRet     zes.Return
}

func (d *fakeDevice) GetProperties() (zes.DeviceProperties, zes.Return) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.props, d.propsRet
}

func (d *fakeDevice) PciGetProperties() (zes.PciProperties, zes.Return) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.pciProps, d.pciRet
}

func (d *fakeDevice) EnumMemoryModules() ([]sysmanMemoryModule, zes.Return) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.memModules, d.memRet
}

func (d *fakeDevice) EnumTemperatureSensors() ([]sysmanTemperatureSensor, zes.Return) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.tempSensors, d.tempRet
}

func (d *fakeDevice) EnumEngineGroups() ([]sysmanEngine, zes.Return) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.engines, d.engineRet
}

func (d *fakeDevice) EnumPowerDomains() ([]sysmanPowerDomain, zes.Return) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.powerDomains, d.powerRet
}

type fakeSysman struct {
	mu         sync.Mutex
	initRets   []zes.Return
	initCalls  int
	devices    []sysmanDevice
	devicesRet zes.Return
}

func (s *fakeSysman) Init() zes.Return {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.initRets) == 0 {
		s.initCalls++
		return zes.ZE_RESULT_SUCCESS
	}
	idx := s.initCalls
	if idx >= len(s.initRets) {
		idx = len(s.initRets) - 1
	}
	s.initCalls++
	return s.initRets[idx]
}

func (s *fakeSysman) GetDevices() ([]sysmanDevice, zes.Return) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.devices, s.devicesRet
}

func newArcProB60Device(
	addr zes.PciAddress,
	deviceID uint32,
	flags uint32,
	modelName string,
	memBytes uint64,
	freeBytes uint64,
	health zes.MemHealth,
) *fakeDevice {
	var props zes.DeviceProperties
	props.Core.VendorId = 0x8086
	props.Core.DeviceId = deviceID
	props.Core.Type = uint32(zes.ZE_DEVICE_TYPE_GPU)
	props.Core.Flags = flags
	props.Core.NumSlices = 5
	props.Core.NumSubslicesPerSlice = 4
	props.Core.NumEUsPerSubslice = 8
	copyCString(props.ModelName[:], modelName)
	copyCString(props.DriverVersion[:], "26.40.40196.8")

	return &fakeDevice{
		props:    props,
		propsRet: zes.ZE_RESULT_SUCCESS,
		pciProps: zes.PciProperties{Address: addr},
		pciRet:   zes.ZE_RESULT_SUCCESS,
		memModules: []sysmanMemoryModule{
			&fakeMemModule{
				state: zes.MemState{
					Size:   memBytes,
					Free:   freeBytes,
					Health: uint32(health),
				},
				ret: zes.ZE_RESULT_SUCCESS,
			},
		},
		memRet: zes.ZE_RESULT_SUCCESS,
	}
}

func writeFakeDRMSysfs(t *testing.T, root, bdf string, entries ...string) {
	t.Helper()
	drmDir := filepath.Join(root, bdf, "drm")
	require.NoError(t, os.MkdirAll(drmDir, 0o755))
	for _, name := range entries {
		require.NoError(t, os.MkdirAll(filepath.Join(drmDir, name), 0o755))
	}
}

func TestPCIPreCheckAndClassRestriction(t *testing.T) {
	var gotVendors, gotClasses []string
	lib := &fakeSysman{
		devices: []sysmanDevice{
			newArcProB60Device(
				zes.PciAddress{Domain: 0, Bus: 0x03, Device: 0, Function: 0},
				0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
				24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
			),
		},
	}

	det := newDetector(device.DetectorOptions{Logger: klog.Background()}, lib)
	det.getPCIDevices = func(vendors, classPrefixes []string) binding.PCIDevices {
		gotVendors = append([]string(nil), vendors...)
		gotClasses = append([]string(nil), classPrefixes...)
		return binding.PCIDevices{}
	}

	// With noPciCheck=false and no 03xx:8086 PCI devices, skips Sysman init entirely.
	groups, err := det.DetectAccelerator(false)
	require.NoError(t, err)
	assert.Nil(t, groups)
	assert.False(t, det.ConfirmedEmpty())
	assert.Equal(t, []string{"8086"}, gotVendors)
	assert.Equal(t, []string{"03"}, gotClasses)
	assert.Equal(t, 0, lib.initCalls, "Sysman Init must not be called when PCI pre-check finds no display device")

	// With noPciCheck=true, bypasses empty PCI pre-check and enumerates Sysman devices.
	groups, err = det.DetectAccelerator(true)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	assert.Equal(t, 1, lib.initCalls)
	assert.Len(t, groups[0].Accelerators, 1)
}

func TestDetectAccelerator_FilteringSortingOrdinalsAndNormalization(t *testing.T) {
	sysfsRoot := t.TempDir()
	writeFakeDRMSysfs(t, sysfsRoot, "0000:03:00.0", "card1", "card1-DP-1", "renderD128")
	writeFakeDRMSysfs(t, sysfsRoot, "0000:06:00.0", "card2", "renderD129")

	// Non-Intel GPU (should be skipped).
	nonIntel := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x01, Device: 0, Function: 0},
		0x1234, 0, "Other GPU", 8<<30, 8<<30, zes.ZES_MEM_HEALTH_OK,
	)
	nonIntel.props.Core.VendorId = 0x10de

	// Intel non-GPU (CPU/VPU, should be skipped).
	nonGPU := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x02, Device: 0, Function: 0},
		0x5678, 0, "Intel NPU", 0, 0, zes.ZES_MEM_HEALTH_OK,
	)
	nonGPU.props.Core.Type = uint32(zes.ZE_DEVICE_TYPE_VPU)

	// Intel tile sub-device (ZE_DEVICE_FLAG_SUBDEVICE, should be skipped).
	subdev := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x03, Device: 0, Function: 0},
		0xe211, zes.ZE_DEVICE_FLAG_SUBDEVICE, "Intel(R) Arc(TM) Pro B60 Graphics",
		12<<30, 12<<30, zes.ZES_MEM_HEALTH_OK,
	)

	// Integrated Intel GPU at 0000:00:02.0 -> takes Level Zero ordinal 0, excluded from reported accelerators.
	igpu := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x00, Device: 0x02, Function: 0},
		0x4680, zes.ZE_DEVICE_FLAG_INTEGRATED, "Intel(R) UHD Graphics 770",
		2<<30, 2<<30, zes.ZES_MEM_HEALTH_OK,
	)

	// Discrete GPUs returned out of PCI order by Sysman: 06:00.0 first, then 03:00.0.
	dgpuHigh := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x06, Device: 0, Function: 0},
		0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
		24<<30, 22<<30, zes.ZES_MEM_HEALTH_OK,
	)
	dgpuLow := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x03, Device: 0, Function: 0},
		0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
		24<<30, 20<<30, zes.ZES_MEM_HEALTH_DEGRADED,
	)

	lib := &fakeSysman{
		devices: []sysmanDevice{dgpuHigh, nonIntel, subdev, igpu, nonGPU, dgpuLow},
	}

	det := newDetector(device.DetectorOptions{Logger: klog.Background()}, lib)
	det.sysfsPCIDevicesPath = sysfsRoot
	det.getPCIDevices = func(_, _ []string) binding.PCIDevices {
		return binding.PCIDevices{
			"0000:00:02.0": {Address: "0000:00:02.0", Class: "030000", Vendor: "8086", Root: "0000:00:02.0"},
			"0000:03:00.0": {Address: "0000:03:00.0", Class: "030000", Vendor: "8086", Root: "0000:00:01.0", Switches: []string{"0000:01:00.0"}},
			"0000:06:00.0": {Address: "0000:06:00.0", Class: "038000", Vendor: "8086", Root: "0000:00:03.0"},
		}
	}
	det.constructTopology = func(pciBusId, pciRootId, pciClass string, pciSwitches []string) device.Topology {
		return device.Topology{
			PciBusID:     pciBusId,
			PciRootID:    pciRootId,
			PciClass:     pciClass,
			PciSwitches:  pciSwitches,
			NumaAffinity: "0",
			CpuAffinity:  "0-15",
		}
	}

	groups, err := det.DetectAccelerator(false)
	require.NoError(t, err)
	assert.False(t, det.ConfirmedEmpty())
	require.Len(t, groups, 1)

	grp := groups[0]
	assert.Equal(t, Manufacturer, grp.Manufacturer)
	assert.Equal(t, "Intel Arc Pro B60 Graphics", grp.Name)
	assert.Equal(t, "arc-pro-b60-graphics", grp.ID)
	assert.Equal(t, uint64(24576), grp.Memory)
	assert.Equal(t, uint32(160), grp.Cores)
	assert.Equal(t, "26.40.40196.8", grp.DriverVersion)
	assert.Zero(t, grp.AcceleratorSlicedDetail)

	// Verify cleaned product name matches unit_resources_preset.yaml (intel-arc-pro-b60 -> medium: 8 CPU / 64Gi).
	presetCPU, presetRAM := nodefeature.PresetUnitResources(Manufacturer, grp.Name)
	assert.Equal(t, "8", presetCPU)
	assert.Equal(t, "64Gi", presetRAM)

	require.Len(t, grp.Accelerators, 2)

	// Ordinal 0 was occupied by iGPU (0000:00:02.0), so discrete cards keep ordinals 1 and 2.
	a0 := grp.Accelerators[0]
	assert.Equal(t, "0000-03-00-0-0xe211", a0.ID)
	assert.Equal(t, uint32(1), a0.Index)
	assert.Equal(t, []uint32{1, 128}, a0.PhysicalIndexes)
	assert.Equal(t, "0000:03:00.0", a0.Topology.PciBusID)
	assert.Equal(t, "0000:00:01.0", a0.Topology.PciRootID)
	assert.Equal(t, "030000", a0.Topology.PciClass)
	assert.Equal(t, []string{"0000:01:00.0"}, a0.Topology.PciSwitches)
	assert.Equal(t, "0", a0.Topology.NumaAffinity)
	assert.False(t, a0.Status.Unhealthy, "DEGRADED memory health reads healthy")
	assert.Zero(t, a0.Status.LogicalSliced)
	assert.Zero(t, a0.Status.PhysicalSliced)

	a1 := grp.Accelerators[1]
	assert.Equal(t, "0000-06-00-0-0xe211", a1.ID)
	assert.Equal(t, uint32(2), a1.Index)
	assert.Equal(t, []uint32{2, 129}, a1.PhysicalIndexes)
	assert.Equal(t, "0000:06:00.0", a1.Topology.PciBusID)
	assert.False(t, a1.Status.Unhealthy)
	assert.Zero(t, a1.Status.LogicalSliced)
	assert.Zero(t, a1.Status.PhysicalSliced)
}

func TestConfirmedEmptyStates(t *testing.T) {
	pciWithIntel := func(_, _ []string) binding.PCIDevices {
		return binding.PCIDevices{
			"0000:00:02.0": {Address: "0000:00:02.0", Class: "030000", Vendor: "8086"},
		}
	}

	testCases := []struct {
		name               string
		noPciCheck         bool
		pciDevs            func([]string, []string) binding.PCIDevices
		lib                *fakeSysman
		wantErr            bool
		wantConfirmedEmpty bool
		wantGroups         int
	}{
		{
			name:       "clean Sysman init with only integrated GPU confirms empty",
			noPciCheck: false,
			pciDevs:    pciWithIntel,
			lib: &fakeSysman{
				devices: []sysmanDevice{
					newArcProB60Device(
						zes.PciAddress{Domain: 0, Bus: 0, Device: 2, Function: 0},
						0x4680, zes.ZE_DEVICE_FLAG_INTEGRATED, "Intel(R) UHD Graphics",
						2<<30, 2<<30, zes.ZES_MEM_HEALTH_OK,
					),
				},
			},
			wantErr:            false,
			wantConfirmedEmpty: true,
			wantGroups:         0,
		},
		{
			name:       "Sysman init failure returns error and does not confirm empty",
			noPciCheck: false,
			pciDevs:    pciWithIntel,
			lib: &fakeSysman{
				initRets: []zes.Return{zes.ZE_RESULT_ERROR_UNINITIALIZED},
			},
			wantErr:            true,
			wantConfirmedEmpty: false,
			wantGroups:         0,
		},
		{
			name:       "library unavailable with noPciCheck returns empty without confirming empty",
			noPciCheck: true,
			pciDevs:    func(_, _ []string) binding.PCIDevices { return binding.PCIDevices{} },
			lib: &fakeSysman{
				initRets: []zes.Return{zes.ZE_RESULT_ERROR_LIBRARY_NOT_FOUND},
			},
			wantErr:            false,
			wantConfirmedEmpty: false,
			wantGroups:         0,
		},
		{
			name:       "driver error on GetDevices returns error and does not confirm empty",
			noPciCheck: false,
			pciDevs:    pciWithIntel,
			lib: &fakeSysman{
				devicesRet: zes.ZE_RESULT_ERROR_UNKNOWN,
			},
			wantErr:            true,
			wantConfirmedEmpty: false,
			wantGroups:         0,
		},
		{
			name:               "zero Sysman devices despite 03xx:8086 PCI presence does not confirm empty",
			noPciCheck:         false,
			pciDevs:            pciWithIntel,
			lib:                &fakeSysman{devices: nil},
			wantErr:            false,
			wantConfirmedEmpty: false,
			wantGroups:         0,
		},
		{
			name:       "integrated GPU plus unqueryable discrete sibling fails pass and does not confirm empty",
			noPciCheck: false,
			pciDevs:    pciWithIntel,
			lib: &fakeSysman{
				devices: []sysmanDevice{
					newArcProB60Device(
						zes.PciAddress{Domain: 0, Bus: 0, Device: 2, Function: 0},
						0x4680, zes.ZE_DEVICE_FLAG_INTEGRATED, "Intel(R) UHD Graphics",
						2<<30, 2<<30, zes.ZES_MEM_HEALTH_OK,
					),
					&fakeDevice{
						propsRet: zes.ZE_RESULT_ERROR_DEVICE_LOST,
					},
				},
			},
			wantErr:            true,
			wantConfirmedEmpty: false,
			wantGroups:         0,
		},
		{
			name:       "integrated plus discrete GPU reports discrete and does not confirm empty",
			noPciCheck: false,
			pciDevs:    pciWithIntel,
			lib: &fakeSysman{
				devices: []sysmanDevice{
					newArcProB60Device(
						zes.PciAddress{Domain: 0, Bus: 0, Device: 2, Function: 0},
						0x4680, zes.ZE_DEVICE_FLAG_INTEGRATED, "Intel(R) UHD Graphics",
						2<<30, 2<<30, zes.ZES_MEM_HEALTH_OK,
					),
					newArcProB60Device(
						zes.PciAddress{Domain: 0, Bus: 3, Device: 0, Function: 0},
						0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
						24<<30, 24<<30, zes.ZES_MEM_HEALTH_OK,
					),
				},
			},
			wantErr:            false,
			wantConfirmedEmpty: false,
			wantGroups:         1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			det := newDetector(device.DetectorOptions{Logger: klog.Background()}, tc.lib)
			det.getPCIDevices = tc.pciDevs
			det.sysfsPCIDevicesPath = t.TempDir()

			groups, err := det.DetectAccelerator(tc.noPciCheck)
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantConfirmedEmpty, det.ConfirmedEmpty())
			assert.Len(t, groups, tc.wantGroups)
		})
	}
}

func TestCleanProductName(t *testing.T) {
	testCases := []struct {
		name      string
		modelName string
		coreName  string
		wantName  string
		wantID    string
	}{
		{
			name:      "Arc Pro B60 with trademarks",
			modelName: "Intel(R) Arc(TM) Pro B60 Graphics",
			wantName:  "Intel Arc Pro B60 Graphics",
			wantID:    "arc-pro-b60-graphics",
		},
		{
			name:      "lowercase trademarks and extra whitespace",
			modelName: "  Intel(r)   Data Center GPU  Max(tm)  1550  ",
			wantName:  "Intel Data Center GPU Max 1550",
			wantID:    "data-center-gpu-max-1550",
		},
		{
			name:      "fallback to core name when model name is empty",
			modelName: "",
			coreName:  "Intel(R) Arc(TM) A770 Graphics",
			wantName:  "Intel Arc A770 Graphics",
			wantID:    "arc-a770-graphics",
		},
		{
			name:      "fallback to Intel XPU when both names are empty",
			modelName: "   ",
			coreName:  "(R) (TM)",
			wantName:  "Intel XPU",
			wantID:    "xpu",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := cleanProductName(tc.modelName, tc.coreName)
			assert.Equal(t, tc.wantName, got)
			assert.Equal(t, tc.wantID, device.ConstructGroupID(Manufacturer, got, 24576))
		})
	}
}

func TestFormatAcceleratorID(t *testing.T) {
	testCases := []struct {
		name     string
		addr     zes.PciAddress
		deviceID uint32
		want     string
	}{
		{
			name:     "standard Arc Pro B60 address",
			addr:     zes.PciAddress{Domain: 0, Bus: 0x03, Device: 0, Function: 0},
			deviceID: 0xe211,
			want:     "0000-03-00-0-0xe211",
		},
		{
			name:     "uppercase hex digits normalized to lowercase with zero padding",
			addr:     zes.PciAddress{Domain: 0x000a, Bus: 0x2b, Device: 0x0f, Function: 1},
			deviceID: 0x0bd5,
			want:     "000a-2b-0f-1-0x0bd5",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, formatAcceleratorID(tc.addr, tc.deviceID))
		})
	}
}

func TestMemoryHealthEvaluation(t *testing.T) {
	testCases := []struct {
		name          string
		modules       []sysmanMemoryModule
		memRet        zes.Return
		wantTotalMiB  uint64
		wantUsedMiB   uint64
		wantUnhealthy bool
	}{
		{
			name: "OK memory is healthy",
			modules: []sysmanMemoryModule{
				&fakeMemModule{state: zes.MemState{Size: 12 << 30, Free: 10 << 30, Health: uint32(zes.ZES_MEM_HEALTH_OK)}, ret: zes.ZE_RESULT_SUCCESS},
			},
			memRet:        zes.ZE_RESULT_SUCCESS,
			wantTotalMiB:  12288,
			wantUsedMiB:   2048,
			wantUnhealthy: false,
		},
		{
			name: "UNKNOWN and DEGRADED read healthy",
			modules: []sysmanMemoryModule{
				&fakeMemModule{state: zes.MemState{Size: 12 << 30, Free: 12 << 30, Health: uint32(zes.ZES_MEM_HEALTH_UNKNOWN)}, ret: zes.ZE_RESULT_SUCCESS},
				&fakeMemModule{state: zes.MemState{Size: 12 << 30, Free: 6 << 30, Health: uint32(zes.ZES_MEM_HEALTH_DEGRADED)}, ret: zes.ZE_RESULT_SUCCESS},
			},
			memRet:        zes.ZE_RESULT_SUCCESS,
			wantTotalMiB:  24576,
			wantUsedMiB:   6144,
			wantUnhealthy: false,
		},
		{
			name: "worst module CRITICAL marks card unhealthy",
			modules: []sysmanMemoryModule{
				&fakeMemModule{state: zes.MemState{Size: 12 << 30, Free: 12 << 30, Health: uint32(zes.ZES_MEM_HEALTH_OK)}, ret: zes.ZE_RESULT_SUCCESS},
				&fakeMemModule{state: zes.MemState{Size: 12 << 30, Free: 12 << 30, Health: uint32(zes.ZES_MEM_HEALTH_CRITICAL)}, ret: zes.ZE_RESULT_SUCCESS},
			},
			memRet:        zes.ZE_RESULT_SUCCESS,
			wantTotalMiB:  24576,
			wantUsedMiB:   0,
			wantUnhealthy: true,
		},
		{
			name: "worst module REPLACE marks card unhealthy",
			modules: []sysmanMemoryModule{
				&fakeMemModule{state: zes.MemState{Size: 24 << 30, Free: 20 << 30, Health: uint32(zes.ZES_MEM_HEALTH_REPLACE)}, ret: zes.ZE_RESULT_SUCCESS},
			},
			memRet:        zes.ZE_RESULT_SUCCESS,
			wantTotalMiB:  24576,
			wantUsedMiB:   4096,
			wantUnhealthy: true,
		},
		{
			name:          "unsupported memory enumeration reads healthy with zero memory",
			modules:       nil,
			memRet:        zes.ZE_RESULT_ERROR_UNSUPPORTED_FEATURE,
			wantTotalMiB:  0,
			wantUsedMiB:   0,
			wantUnhealthy: false,
		},
		{
			name: "unreadable module state reads healthy",
			modules: []sysmanMemoryModule{
				&fakeMemModule{state: zes.MemState{Health: uint32(zes.ZES_MEM_HEALTH_CRITICAL)}, ret: zes.ZE_RESULT_ERROR_UNSUPPORTED_FEATURE},
			},
			memRet:        zes.ZE_RESULT_SUCCESS,
			wantTotalMiB:  0,
			wantUsedMiB:   0,
			wantUnhealthy: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dev := &fakeDevice{
				memModules: tc.modules,
				memRet:     tc.memRet,
			}
			total, free, health, ret := readMemory(dev)
			require.True(t, ret.IsSuccess())
			assert.Equal(t, tc.wantTotalMiB, device.ConvertBytesToMiB(total))
			var used uint64
			if total > free {
				used = total - free
			}
			assert.Equal(t, tc.wantUsedMiB, device.ConvertBytesToMiB(used))
			assert.Equal(t, tc.wantUnhealthy, evaluateMemoryUnhealthy(health))
		})
	}
}

func TestReadTemperature(t *testing.T) {
	testCases := []struct {
		name    string
		sensors []sysmanTemperatureSensor
		want    uint32
	}{
		{
			name: "max of GPU sensors wins over hotter non-GPU sensors",
			sensors: []sysmanTemperatureSensor{
				&fakeTempSensor{props: zes.TempProperties{Type: uint32(zes.ZES_TEMP_SENSORS_GPU)}, pRet: zes.ZE_RESULT_SUCCESS, temp: 52.0, sRet: zes.ZE_RESULT_SUCCESS},
				&fakeTempSensor{props: zes.TempProperties{Type: uint32(zes.ZES_TEMP_SENSORS_GPU)}, pRet: zes.ZE_RESULT_SUCCESS, temp: 67.4, sRet: zes.ZE_RESULT_SUCCESS},
				&fakeTempSensor{props: zes.TempProperties{Type: uint32(zes.ZES_TEMP_SENSORS_MEMORY)}, pRet: zes.ZE_RESULT_SUCCESS, temp: 85.0, sRet: zes.ZE_RESULT_SUCCESS},
			},
			want: 67,
		},
		{
			name: "falls back to max of other sensors when no GPU sensor exists",
			sensors: []sysmanTemperatureSensor{
				&fakeTempSensor{props: zes.TempProperties{Type: uint32(zes.ZES_TEMP_SENSORS_GLOBAL)}, pRet: zes.ZE_RESULT_SUCCESS, temp: 44.0, sRet: zes.ZE_RESULT_SUCCESS},
				&fakeTempSensor{props: zes.TempProperties{Type: uint32(zes.ZES_TEMP_SENSORS_MEMORY)}, pRet: zes.ZE_RESULT_SUCCESS, temp: 58.6, sRet: zes.ZE_RESULT_SUCCESS},
			},
			want: 59,
		},
		{
			name: "ignores failed sensor reads",
			sensors: []sysmanTemperatureSensor{
				&fakeTempSensor{props: zes.TempProperties{Type: uint32(zes.ZES_TEMP_SENSORS_GPU)}, pRet: zes.ZE_RESULT_SUCCESS, temp: 99.0, sRet: zes.ZE_RESULT_ERROR_UNSUPPORTED_FEATURE},
				&fakeTempSensor{props: zes.TempProperties{Type: uint32(zes.ZES_TEMP_SENSORS_GLOBAL)}, pRet: zes.ZE_RESULT_SUCCESS, temp: 41.0, sRet: zes.ZE_RESULT_SUCCESS},
			},
			want: 41,
		},
		{
			name:    "no readable sensors returns 0",
			sensors: nil,
			want:    0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			dev := &fakeDevice{
				tempSensors: tc.sensors,
				tempRet:     zes.ZE_RESULT_SUCCESS,
			}
			assert.Equal(t, tc.want, readTemperature(dev))
		})
	}
}

func TestComputeCounterRates(t *testing.T) {
	testCases := []struct {
		name      string
		prev      counterSample
		cur       counterSample
		prevRates counterRates
		want      counterRates
	}{
		{
			name: "normal compute and power deltas",
			prev: counterSample{
				active: counterValue{value: 1_000, timestamp: 10_000, valid: true},
				energy: counterValue{value: 5_000_000, timestamp: 1_000_000, valid: true},
			},
			cur: counterSample{
				active: counterValue{value: 1_750, timestamp: 11_000, valid: true},
				energy: counterValue{value: 35_000_000, timestamp: 2_000_000, valid: true}, // 30e6 uJ / 1e6 us = 30 W
			},
			want: counterRates{hasUtil: true, util: 0.75, hasPower: true, power: 30.0},
		},
		{
			name: "utilization clamped to 1.0 when active delta exceeds timestamp delta",
			prev: counterSample{
				active: counterValue{value: 100, timestamp: 1_000, valid: true},
			},
			cur: counterSample{
				active: counterValue{value: 1_500, timestamp: 2_000, valid: true},
			},
			want: counterRates{hasUtil: true, util: 1.0},
		},
		{
			name: "duplicate timestamp preserves previous rates",
			prev: counterSample{
				active: counterValue{value: 1_000, timestamp: 10_000, valid: true},
				energy: counterValue{value: 5_000_000, timestamp: 1_000_000, valid: true},
			},
			cur: counterSample{
				active: counterValue{value: 1_000, timestamp: 10_000, valid: true},
				energy: counterValue{value: 5_000_000, timestamp: 1_000_000, valid: true},
			},
			prevRates: counterRates{hasUtil: true, util: 0.42, hasPower: true, power: 28.0},
			want:      counterRates{hasUtil: true, util: 0.42, hasPower: true, power: 28.0},
		},
		{
			name: "counter reset or wrap yields no rate instead of underflow or stale value",
			prev: counterSample{
				active: counterValue{value: 5_000, timestamp: 20_000, valid: true},
				energy: counterValue{value: 9_000_000, timestamp: 2_000_000, valid: true},
			},
			cur: counterSample{
				active: counterValue{value: 100, timestamp: 21_000, valid: true},
				energy: counterValue{value: 100, timestamp: 3_000_000, valid: true},
			},
			prevRates: counterRates{hasUtil: true, util: 0.80, hasPower: true, power: 50.0},
			want:      counterRates{},
		},
		{
			name: "timestamp regression yields no rate",
			prev: counterSample{
				active: counterValue{value: 1_000, timestamp: 20_000, valid: true},
				energy: counterValue{value: 1_000, timestamp: 2_000_000, valid: true},
			},
			cur: counterSample{
				active: counterValue{value: 2_000, timestamp: 19_000, valid: true},
				energy: counterValue{value: 2_000, timestamp: 1_000_000, valid: true},
			},
			prevRates: counterRates{hasUtil: true, util: 0.50, hasPower: true, power: 25.0},
			want:      counterRates{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := computeCounterRates(tc.prev, tc.cur, tc.prevRates)
			assert.Equal(t, tc.want.hasUtil, got.hasUtil)
			assert.InDelta(t, tc.want.util, got.util, 1e-9)
			assert.Equal(t, tc.want.hasPower, got.hasPower)
			assert.InDelta(t, tc.want.power, got.power, 1e-9)
		})
	}
}

func TestMonitorAccelerator_MetricsShortIntervalAndFirstSampleUnlockedWait(t *testing.T) {
	engSubdev := &fakeEngine{
		props:      zes.EngineProperties{Type: uint32(zes.ZES_ENGINE_GROUP_ALL), OnSubdevice: 1},
		pRet:       zes.ZE_RESULT_SUCCESS,
		activities: []zes.EngineStats{{ActiveTime: 0, Timestamp: 100}, {ActiveTime: 100, Timestamp: 200}},
	}
	engComputeOnly := &fakeEngine{
		props:      zes.EngineProperties{Type: uint32(zes.ZES_ENGINE_GROUP_COMPUTE_ALL), OnSubdevice: 0},
		pRet:       zes.ZE_RESULT_SUCCESS,
		activities: []zes.EngineStats{{ActiveTime: 0, Timestamp: 100}, {ActiveTime: 90, Timestamp: 200}},
	}
	engAll := &fakeEngine{
		props: zes.EngineProperties{Type: uint32(zes.ZES_ENGINE_GROUP_ALL), OnSubdevice: 0},
		pRet:  zes.ZE_RESULT_SUCCESS,
		activities: []zes.EngineStats{
			{ActiveTime: 1000, Timestamp: 10000}, // sample 1 (baseline)
			{ActiveTime: 1600, Timestamp: 11000}, // sample 2 (60%)
			{ActiveTime: 1900, Timestamp: 11200}, // sample 3 (short interval -> ignored, keeps 60%)
			{ActiveTime: 1800, Timestamp: 12000}, // sample 4 (200/1000 = 20% from sample 2)
		},
	}

	pwrSubdev := &fakePowerDomain{
		props:    zes.PowerProperties{OnSubdevice: 1},
		pRet:     zes.ZE_RESULT_SUCCESS,
		counters: []zes.PowerEnergyCounter{{Energy: 0, Timestamp: 0}, {Energy: 999_000_000, Timestamp: 1_000_000}},
	}
	pwrRoot := &fakePowerDomain{
		props: zes.PowerProperties{OnSubdevice: 0},
		pRet:  zes.ZE_RESULT_SUCCESS,
		counters: []zes.PowerEnergyCounter{
			{Energy: 10_000_000, Timestamp: 1_000_000}, // sample 1
			{Energy: 13_500_000, Timestamp: 1_100_000}, // sample 2: 3.5e6 / 0.1e6 = 35 W
			{Energy: 99_000_000, Timestamp: 1_110_000}, // sample 3: short interval -> ignored, keeps 35 W
			{Energy: 63_500_000, Timestamp: 2_100_000}, // sample 4: 50e6 / 1e6 = 50 W from sample 2
		},
	}

	dev := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x03, Device: 0, Function: 0},
		0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
		24<<30, 18<<30, zes.ZES_MEM_HEALTH_OK,
	)
	dev.tempSensors = []sysmanTemperatureSensor{
		&fakeTempSensor{props: zes.TempProperties{Type: uint32(zes.ZES_TEMP_SENSORS_GPU)}, pRet: zes.ZE_RESULT_SUCCESS, temp: 55.2, sRet: zes.ZE_RESULT_SUCCESS},
	}
	dev.tempRet = zes.ZE_RESULT_SUCCESS
	dev.engines = []sysmanEngine{engSubdev, engComputeOnly, engAll}
	dev.engineRet = zes.ZE_RESULT_SUCCESS
	dev.powerDomains = []sysmanPowerDomain{pwrSubdev, pwrRoot}
	dev.powerRet = zes.ZE_RESULT_SUCCESS

	lib := &fakeSysman{devices: []sysmanDevice{dev}}

	var clockMu sync.Mutex
	curTime := time.Unix(1000, 0)
	var sleepDurations []time.Duration
	sleepStarted := make(chan struct{})
	sleepRelease := make(chan struct{})
	var blockFirstSleep atomic.Bool
	blockFirstSleep.Store(true)

	sysfsRoot := t.TempDir()
	writeFakeDRMSysfs(t, sysfsRoot, "0000:03:00.0", "card1", "renderD128")
	det := newDetector(device.DetectorOptions{Logger: klog.Background()}, lib)
	det.sysfsPCIDevicesPath = sysfsRoot
	det.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	det.sleep = func(d time.Duration) {
		clockMu.Lock()
		sleepDurations = append(sleepDurations, d)
		curTime = curTime.Add(d)
		clockMu.Unlock()
		if blockFirstSleep.Swap(false) {
			close(sleepStarted)
			<-sleepRelease
		}
	}

	// Run Pass 1 in a goroutine and verify that while it waits in firstSampleWait (0.1s),
	// another goroutine can acquire state without blocking (state lock is NOT held during sleep).
	type monitorRes struct {
		metrics device.MetricsGroupList
		err     error
	}
	resCh := make(chan monitorRes, 1)
	go func() {
		m, err := det.MonitorAccelerator(true)
		resCh <- monitorRes{metrics: m, err: err}
	}()

	<-sleepStarted
	// Concurrent calls while first-sample wait is in progress must complete immediately without deadlocking.
	concurrentDone := make(chan struct{})
	go func() {
		defer close(concurrentDone)
		_ = det.ConfirmedEmpty()
		det.rateMu.Lock()
		_ = len(det.samples)
		det.rateMu.Unlock()
	}()
	select {
	case <-concurrentDone:
	case <-time.After(2 * time.Second):
		t.Fatal("state lock was held during first-sample wait")
	}
	close(sleepRelease)

	res := <-resCh
	require.NoError(t, res.err)
	require.Len(t, sleepDurations, 1)
	assert.Equal(t, firstSampleWait, sleepDurations[0])
	require.Len(t, res.metrics, 1)
	require.Len(t, res.metrics[0].Accelerators, 1)

	m1 := res.metrics[0].Accelerators[0]
	assert.Equal(t, "0000-03-00-0-0xe211", m1.ID)
	assert.Equal(t, uint64(24576), m1.Memory)
	assert.Equal(t, uint64(6144), m1.MemoryUsage)
	assert.Equal(t, uint32(25), m1.MemoryUtilization)
	assert.Equal(t, uint32(60), m1.CoresUtilization)
	assert.Equal(t, uint32(55), m1.Temperature)
	assert.Equal(t, uint32(35), m1.PowerUsage)
	assert.False(t, m1.Unhealthy)

	// Pass 2: after only 20ms (< 50ms minSampleInterval) -> returns previous rates (60%, 35W) without sleeping.
	clockMu.Lock()
	curTime = curTime.Add(20 * time.Millisecond)
	clockMu.Unlock()
	m2List, err := det.MonitorAccelerator(true)
	require.NoError(t, err)
	require.Len(t, sleepDurations, 1, "subsequent polls must not sleep")
	m2 := m2List[0].Accelerators[0]
	assert.Equal(t, uint32(60), m2.CoresUtilization)
	assert.Equal(t, uint32(35), m2.PowerUsage)

	// Pass 3: after 1s (>= 50ms minSampleInterval) -> computes fresh rates (20%, 50W) from Pass 1 baseline.
	clockMu.Lock()
	curTime = curTime.Add(1 * time.Second)
	clockMu.Unlock()
	m3List, err := det.MonitorAccelerator(true)
	require.NoError(t, err)
	m3 := m3List[0].Accelerators[0]
	assert.Equal(t, uint32(20), m3.CoresUtilization)
	assert.Equal(t, uint32(50), m3.PowerUsage)
}

func TestUnqueryableCardRetentionAndRecovery(t *testing.T) {
	dev0 := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x03, Device: 0, Function: 0},
		0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
		24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
	)
	dev1 := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x04, Device: 0, Function: 0},
		0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
		24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
	)
	dev2 := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x05, Device: 0, Function: 0},
		0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
		24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
	)

	lib := &fakeSysman{devices: []sysmanDevice{dev0, dev1, dev2}}

	var faultMu sync.Mutex
	var faultIDs []string
	var faultErrs []error
	det := newDetector(device.DetectorOptions{
		Logger: klog.Background(),
		ReportCardFault: func(manufacturer, accelerator string, err error) {
			assert.Equal(t, Manufacturer, manufacturer)
			faultMu.Lock()
			defer faultMu.Unlock()
			faultIDs = append(faultIDs, accelerator)
			faultErrs = append(faultErrs, err)
		},
	}, lib)
	sysfsRoot := t.TempDir()
	writeFakeDRMSysfs(t, sysfsRoot, "0000:03:00.0", "card1", "renderD128")
	writeFakeDRMSysfs(t, sysfsRoot, "0000:04:00.0", "card2", "renderD129")
	writeFakeDRMSysfs(t, sysfsRoot, "0000:05:00.0", "card3", "renderD130")
	det.sysfsPCIDevicesPath = sysfsRoot
	det.sleep = func(time.Duration) {}

	// Pass 1: all 3 cards healthy.
	groups, err := det.DetectAccelerator(true)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Len(t, groups[0].Accelerators, 3)
	for i, wantID := range []string{"0000-03-00-0-0xe211", "0000-04-00-0-0xe211", "0000-05-00-0-0xe211"} {
		assert.Equal(t, wantID, groups[0].Accelerators[i].ID)
		assert.Equal(t, uint32(i), groups[0].Accelerators[i].Index)
		assert.False(t, groups[0].Accelerators[i].Status.Unhealthy)
	}

	// Pass 2: card 1 loses device on GetProperties; Monitor and Detect both retain it as Unhealthy
	// while siblings preserve their indices.
	dev1.propsRet = zes.ZE_RESULT_ERROR_DEVICE_LOST

	metrics, err := det.MonitorAccelerator(true)
	require.NoError(t, err)
	require.Len(t, metrics, 1)
	require.Len(t, metrics[0].Accelerators, 3)
	assert.Equal(t, "0000-03-00-0-0xe211", metrics[0].Accelerators[0].ID)
	assert.False(t, metrics[0].Accelerators[0].Unhealthy)
	assert.Equal(t, "0000-04-00-0-0xe211", metrics[0].Accelerators[1].ID)
	assert.Equal(t, uint64(24576), metrics[0].Accelerators[1].Memory)
	assert.True(t, metrics[0].Accelerators[1].Unhealthy)
	assert.Equal(t, "0000-05-00-0-0xe211", metrics[0].Accelerators[2].ID)
	assert.False(t, metrics[0].Accelerators[2].Unhealthy)

	groups, err = det.DetectAccelerator(true)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Len(t, groups[0].Accelerators, 3)
	assert.Equal(t, "0000-03-00-0-0xe211", groups[0].Accelerators[0].ID)
	assert.Equal(t, uint32(0), groups[0].Accelerators[0].Index)
	assert.False(t, groups[0].Accelerators[0].Status.Unhealthy)
	assert.Equal(t, "0000-04-00-0-0xe211", groups[0].Accelerators[1].ID)
	assert.Equal(t, uint32(1), groups[0].Accelerators[1].Index)
	assert.True(t, groups[0].Accelerators[1].Status.Unhealthy)
	assert.Equal(t, "0000-05-00-0-0xe211", groups[0].Accelerators[2].ID)
	assert.Equal(t, uint32(2), groups[0].Accelerators[2].Index)
	assert.False(t, groups[0].Accelerators[2].Status.Unhealthy)

	require.Equal(t, []string{"0000-04-00-0-0xe211"}, faultIDs)
	assert.ErrorIs(t, faultErrs[0], zes.ZE_RESULT_ERROR_DEVICE_LOST)

	// Pass 3: all cards become unqueryable -> returns error without mutating cache.
	dev0.memRet = zes.ZE_RESULT_ERROR_DEVICE_LOST
	dev2.pciRet = zes.ZE_RESULT_ERROR_DEVICE_REQUIRES_RESET

	groups, err = det.DetectAccelerator(true)
	require.Error(t, err)
	assert.Nil(t, groups)

	metrics, err = det.MonitorAccelerator(true)
	require.Error(t, err)
	assert.Nil(t, metrics)

	// Pass 4: cards 0 and 2 recover while card 1 stays unqueryable -> cache was preserved.
	dev0.memRet = zes.ZE_RESULT_SUCCESS
	dev2.pciRet = zes.ZE_RESULT_SUCCESS

	groups, err = det.DetectAccelerator(true)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Len(t, groups[0].Accelerators, 3)
	assert.Equal(t, "0000-04-00-0-0xe211", groups[0].Accelerators[1].ID)
	assert.True(t, groups[0].Accelerators[1].Status.Unhealthy)

	// Pass 5: card 1 recovers -> all 3 cards healthy again.
	dev1.propsRet = zes.ZE_RESULT_SUCCESS
	groups, err = det.DetectAccelerator(true)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Len(t, groups[0].Accelerators, 3)
	for i := range groups[0].Accelerators {
		assert.False(t, groups[0].Accelerators[i].Status.Unhealthy)
	}

	// Pass 6: fatal per-card error (INSUFFICIENT_PERMISSIONS) fails pass immediately.
	dev1.propsRet = zes.ZE_RESULT_ERROR_INSUFFICIENT_PERMISSIONS
	groups, err = det.DetectAccelerator(true)
	require.Error(t, err)
	assert.ErrorIs(t, err, zes.ZE_RESULT_ERROR_INSUFFICIENT_PERMISSIONS)
	assert.Nil(t, groups)
}

func TestTransientInitErrorRecovers(t *testing.T) {
	lib := &fakeSysman{
		initRets: []zes.Return{
			zes.ZE_RESULT_ERROR_UNINITIALIZED,
			zes.ZE_RESULT_SUCCESS,
		},
		devices: []sysmanDevice{
			newArcProB60Device(
				zes.PciAddress{Domain: 0, Bus: 0x03, Device: 0, Function: 0},
				0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
				24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
			),
		},
	}

	det := newDetector(device.DetectorOptions{Logger: klog.Background()}, lib)
	det.sysfsPCIDevicesPath = t.TempDir()

	groups, err := det.DetectAccelerator(true)
	require.Error(t, err)
	assert.Nil(t, groups)
	assert.False(t, det.ConfirmedEmpty())

	groups, err = det.DetectAccelerator(true)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Len(t, groups[0].Accelerators, 1)
	assert.Equal(t, "0000-03-00-0-0xe211", groups[0].Accelerators[0].ID)
}

func TestClassifyInitOrCountError(t *testing.T) {
	testCases := []struct {
		name        string
		ret         zes.Return
		noPciCheck  bool
		pciDevCount int
		wantErr     bool
	}{
		{name: "success", ret: zes.ZE_RESULT_SUCCESS, noPciCheck: false, pciDevCount: 1, wantErr: false},
		{name: "library not found with noPciCheck", ret: zes.ZE_RESULT_ERROR_LIBRARY_NOT_FOUND, noPciCheck: true, pciDevCount: 1, wantErr: false},
		{name: "dependency unavailable with no pci devices", ret: zes.ZE_RESULT_ERROR_DEPENDENCY_UNAVAILABLE, noPciCheck: false, pciDevCount: 0, wantErr: false},
		{name: "dependency unavailable with pci devices present", ret: zes.ZE_RESULT_ERROR_DEPENDENCY_UNAVAILABLE, noPciCheck: false, pciDevCount: 1, wantErr: true},
		{name: "insufficient permissions fails pass", ret: zes.ZE_RESULT_ERROR_INSUFFICIENT_PERMISSIONS, noPciCheck: true, pciDevCount: 0, wantErr: true},
		{name: "uninitialized fails pass", ret: zes.ZE_RESULT_ERROR_UNINITIALIZED, noPciCheck: false, pciDevCount: 1, wantErr: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := classifyInitOrCountError("initialize ZES", tc.ret, tc.noPciCheck, tc.pciDevCount)
			if tc.wantErr {
				require.Error(t, err)
				assert.ErrorIs(t, err, tc.ret)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestGetPhysicalIndexes(t *testing.T) {
	testCases := []struct {
		name    string
		entries []string
		want    []uint32
	}{
		{
			name:    "card and renderD minors parsed while connector dirs ignored",
			entries: []string{"card1", "card1-DP-1", "card1-HDMI-A-1", "renderD128", "version"},
			want:    []uint32{1, 128},
		},
		{
			name:    "card only returns single minor",
			entries: []string{"card0"},
			want:    []uint32{0},
		},
		{
			name:    "renderD without card returns nil",
			entries: []string{"renderD128"},
			want:    nil,
		},
		{
			name:    "missing drm directory returns nil",
			entries: nil,
			want:    nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			const bdf = "0000:03:00.0"
			if tc.entries != nil {
				writeFakeDRMSysfs(t, root, bdf, tc.entries...)
			}
			assert.Equal(t, tc.want, getPhysicalIndexes(root, bdf))
		})
	}
}

func TestCleanShrinkPrunesCacheAndFirstPassUnqueryableFallback(t *testing.T) {
	dev0 := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x03, Device: 0, Function: 0},
		0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
		24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
	)
	dev1 := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x04, Device: 0, Function: 0},
		0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
		24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
	)
	dev2 := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x05, Device: 0, Function: 0},
		0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
		24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
	)

	var faultIDs []string
	lib := &fakeSysman{devices: []sysmanDevice{dev0, dev1, dev2}}
	det := newDetector(device.DetectorOptions{
		Logger: klog.Background(),
		ReportCardFault: func(_, accelerator string, _ error) {
			faultIDs = append(faultIDs, accelerator)
		},
	}, lib)
	det.sysfsPCIDevicesPath = t.TempDir()
	det.sleep = func(time.Duration) {}

	// Pass 1: 3 healthy cards.
	groups, err := det.DetectAccelerator(true)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Len(t, groups[0].Accelerators, 3)

	// Pass 2: clean shrink to 2 cards prunes slot 2.
	lib.devices = []sysmanDevice{dev0, dev1}
	groups, err = det.DetectAccelerator(true)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Len(t, groups[0].Accelerators, 2)

	// Pass 3: slot 2 returns unqueryable -> must NOT resurrect from stale cache, reports index:2.
	dev2.propsRet = zes.ZE_RESULT_ERROR_DEVICE_LOST
	lib.devices = []sysmanDevice{dev0, dev1, dev2}
	groups, err = det.DetectAccelerator(true)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Len(t, groups[0].Accelerators, 2)
	assert.Equal(t, []string{"index:2"}, faultIDs)
}

func TestNew_MissingLibraryReturnsEmptyAndNotConfirmedEmpty(t *testing.T) {
	t.Setenv("ZE_LOADER_LIB_PATH", filepath.Join(t.TempDir(), "nonexistent.so"))
	t.Setenv("LD_LIBRARY_PATH", "")

	det := New(device.DetectorOptions{Logger: klog.Background()})
	require.NotNil(t, det)
	assert.Equal(t, Manufacturer, det.Name())

	ce, ok := det.(device.ConfirmedEmptyDetector)
	require.True(t, ok, "Intel detector must implement device.ConfirmedEmptyDetector")

	groups, err := det.DetectAccelerator(true)
	require.NoError(t, err)
	assert.Nil(t, groups)
	assert.False(t, ce.ConfirmedEmpty())
}

func TestSampleRates_ConcurrentClearCacheDoesNotPanic(t *testing.T) {
	dev := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x03, Device: 0, Function: 0},
		0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
		24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
	)
	dev.engines = []sysmanEngine{
		&fakeEngine{
			props: zes.EngineProperties{Type: uint32(zes.ZES_ENGINE_GROUP_ALL)},
			activities: []zes.EngineStats{
				{ActiveTime: 50_000, Timestamp: 100_000},
				{ActiveTime: 100_000, Timestamp: 200_000},
			},
		},
	}

	det := newDetector(device.DetectorOptions{Logger: klog.Background()}, &fakeSysman{devices: []sysmanDevice{dev}})
	now := time.Unix(1000, 0)
	det.now = func() time.Time { return now }
	det.sleep = func(d time.Duration) {
		// Simulate a concurrent pass observing zero devices while sampleRates sleeps unlocked.
		det.clearCache()
		now = now.Add(d)
	}

	require.NotPanics(t, func() {
		rates := det.sampleRates([]monitoredCard{{bdf: "0000:03:00.0", dev: dev}})
		require.Contains(t, rates, "0000:03:00.0")
	})
}

func TestConfirmedEmpty_UnboundDiscretePCIAndIntegratedPCIFailure(t *testing.T) {
	t.Run("iGPU plus unbound discrete class-03 PCI device keeps ConfirmedEmpty false", func(t *testing.T) {
		igpu := newArcProB60Device(
			zes.PciAddress{Domain: 0, Bus: 0x00, Device: 0x02, Function: 0},
			0x7d55, zes.ZE_DEVICE_FLAG_INTEGRATED, "Intel(R) Graphics",
			0, 0, zes.ZES_MEM_HEALTH_OK,
		)
		det := newDetector(device.DetectorOptions{Logger: klog.Background()}, &fakeSysman{devices: []sysmanDevice{igpu}})
		det.getPCIDevices = func(_, _ []string) binding.PCIDevices {
			return binding.PCIDevices{
				"0000:00:02.0": {Address: "0000:00:02.0", Class: "030000", Vendor: "8086"},
				"0000:03:00.0": {Address: "0000:03:00.0", Class: "030000", Vendor: "8086"},
			}
		}

		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		assert.Nil(t, groups)
		assert.False(t, det.ConfirmedEmpty())
	})

	t.Run("all class-03 PCI BDFs matched by integrated roots sets ConfirmedEmpty true", func(t *testing.T) {
		igpu := newArcProB60Device(
			zes.PciAddress{Domain: 0, Bus: 0x00, Device: 0x02, Function: 0},
			0x7d55, zes.ZE_DEVICE_FLAG_INTEGRATED, "Intel(R) Graphics",
			0, 0, zes.ZES_MEM_HEALTH_OK,
		)
		det := newDetector(device.DetectorOptions{Logger: klog.Background()}, &fakeSysman{devices: []sysmanDevice{igpu}})
		det.getPCIDevices = func(_, _ []string) binding.PCIDevices {
			return binding.PCIDevices{
				"0000:00:02.0": {Address: "0000:00:02.0", Class: "030000", Vendor: "8086"},
			}
		}

		groups, err := det.DetectAccelerator(false)
		require.NoError(t, err)
		assert.Nil(t, groups)
		assert.True(t, det.ConfirmedEmpty())
	})

	t.Run("iGPU failing PciGetProperties does not fire card fault or error", func(t *testing.T) {
		igpu := newArcProB60Device(
			zes.PciAddress{Domain: 0, Bus: 0x00, Device: 0x02, Function: 0},
			0x7d55, zes.ZE_DEVICE_FLAG_INTEGRATED, "Intel(R) Graphics",
			0, 0, zes.ZES_MEM_HEALTH_OK,
		)
		igpu.pciRet = zes.ZE_RESULT_ERROR_NOT_AVAILABLE

		faults := 0
		det := newDetector(device.DetectorOptions{
			Logger: klog.Background(),
			ReportCardFault: func(_, _ string, _ error) {
				faults++
			},
		}, &fakeSysman{devices: []sysmanDevice{igpu}})

		groups, err := det.DetectAccelerator(true)
		require.NoError(t, err)
		assert.Nil(t, groups)
		assert.Equal(t, 0, faults)
		assert.True(t, det.ConfirmedEmpty())
	})
}

func TestDetectAndMonitor_MissingDRMRenderMarksUnhealthy(t *testing.T) {
	dev := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x03, Device: 0, Function: 0},
		0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
		24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
	)

	sysfsRoot := t.TempDir()
	// Card node present, renderD node absent -> must surface Unhealthy in both Detect and Monitor.
	writeFakeDRMSysfs(t, sysfsRoot, "0000:03:00.0", "card1")

	det := newDetector(device.DetectorOptions{Logger: klog.Background()}, &fakeSysman{devices: []sysmanDevice{dev}})
	det.sysfsPCIDevicesPath = sysfsRoot
	det.sleep = func(time.Duration) {}

	groups, err := det.DetectAccelerator(true)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Len(t, groups[0].Accelerators, 1)
	assert.Equal(t, []uint32{1}, groups[0].Accelerators[0].PhysicalIndexes)
	assert.True(t, groups[0].Accelerators[0].Status.Unhealthy)

	metrics, err := det.MonitorAccelerator(true)
	require.NoError(t, err)
	require.Len(t, metrics, 1)
	require.Len(t, metrics[0].Accelerators, 1)
	assert.True(t, metrics[0].Accelerators[0].Unhealthy)

	// Once renderD128 appears, both Detect and Monitor report healthy.
	writeFakeDRMSysfs(t, sysfsRoot, "0000:03:00.0", "renderD128")

	groups, err = det.DetectAccelerator(true)
	require.NoError(t, err)
	require.Len(t, groups[0].Accelerators, 1)
	assert.Equal(t, []uint32{1, 128}, groups[0].Accelerators[0].PhysicalIndexes)
	assert.False(t, groups[0].Accelerators[0].Status.Unhealthy)

	metrics, err = det.MonitorAccelerator(true)
	require.NoError(t, err)
	assert.False(t, metrics[0].Accelerators[0].Unhealthy)
}

func TestSampleRates_PrunesDepartedBDFs(t *testing.T) {
	devA := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x03, Device: 0, Function: 0},
		0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
		24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
	)
	devB := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x06, Device: 0, Function: 0},
		0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
		24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
	)

	det := newDetector(device.DetectorOptions{Logger: klog.Background()}, &fakeSysman{devices: []sysmanDevice{devA, devB}})
	now := time.Unix(1000, 0)
	det.now = func() time.Time { return now }
	det.sleep = func(d time.Duration) { now = now.Add(d) }

	_ = det.sampleRates([]monitoredCard{
		{bdf: "0000:03:00.0", dev: devA},
		{bdf: "0000:06:00.0", dev: devB},
	})
	assert.Contains(t, det.samples, "0000:03:00.0")
	assert.Contains(t, det.samples, "0000:06:00.0")

	now = now.Add(time.Second)
	_ = det.sampleRates([]monitoredCard{
		{bdf: "0000:03:00.0", dev: devA},
	})
	assert.Contains(t, det.samples, "0000:03:00.0")
	assert.NotContains(t, det.samples, "0000:06:00.0")
	assert.NotContains(t, det.rates, "0000:06:00.0")

	// When all discrete cards depart, the remaining BDF state must also be cleared.
	now = now.Add(time.Second)
	assert.Nil(t, det.sampleRates(nil))
	assert.Empty(t, det.samples)
	assert.Empty(t, det.rates)
}

func TestDetectAndMonitor_ExcludesSriovPFWithActiveVFs(t *testing.T) {
	testCases := []struct {
		name               string
		pfNumVFs           string
		writePFFile        bool
		makePFDir          bool
		includeSibling     bool
		wantErr            bool
		wantIDs            []string
		wantOrdinals       []uint32
		wantConfirmedEmpty bool
	}{
		{
			name:               "PF with active VFs is skipped while sibling card stays allocatable",
			pfNumVFs:           "4\n",
			writePFFile:        true,
			includeSibling:     true,
			wantIDs:            []string{"0000-06-00-0-0xe211"},
			wantOrdinals:       []uint32{1},
			wantConfirmedEmpty: false,
		},
		{
			name:               "PF with zero VFs stays detected alongside sibling",
			pfNumVFs:           "0\n",
			writePFFile:        true,
			includeSibling:     true,
			wantIDs:            []string{"0000-03-00-0-0xe211", "0000-06-00-0-0xe211"},
			wantOrdinals:       []uint32{0, 1},
			wantConfirmedEmpty: false,
		},
		{
			name:               "PF without sriov_numvfs file stays detected",
			writePFFile:        false,
			includeSibling:     false,
			wantIDs:            []string{"0000-03-00-0-0xe211"},
			wantOrdinals:       []uint32{0},
			wantConfirmedEmpty: false,
		},
		{
			name:               "sole card with unparseable sriov_numvfs fails closed without confirming empty",
			pfNumVFs:           "not-a-number\n",
			writePFFile:        true,
			includeSibling:     false,
			wantErr:            true,
			wantConfirmedEmpty: false,
		},
		{
			name:               "sole card with negative sriov_numvfs fails closed without confirming empty",
			pfNumVFs:           "-1\n",
			writePFFile:        true,
			includeSibling:     false,
			wantErr:            true,
			wantConfirmedEmpty: false,
		},
		{
			name:               "non-ENOENT sriov_numvfs read error skips card and preserves sibling ordinal",
			makePFDir:          true,
			includeSibling:     true,
			wantIDs:            []string{"0000-06-00-0-0xe211"},
			wantOrdinals:       []uint32{1},
			wantConfirmedEmpty: false,
		},
		{
			name:               "sole card with non-ENOENT sriov_numvfs read error fails closed without confirming empty",
			makePFDir:          true,
			includeSibling:     false,
			wantErr:            true,
			wantConfirmedEmpty: false,
		},
		{
			name:               "PF with active VFs as sole PCI device confirms empty",
			pfNumVFs:           "2\n",
			writePFFile:        true,
			includeSibling:     false,
			wantIDs:            nil,
			wantOrdinals:       nil,
			wantConfirmedEmpty: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sysfsRoot := t.TempDir()
			writeFakeDRMSysfs(t, sysfsRoot, "0000:03:00.0", "card1", "renderD128")
			sriovPath := filepath.Join(sysfsRoot, "0000:03:00.0", "sriov_numvfs")
			if tc.makePFDir {
				require.NoError(t, os.Mkdir(sriovPath, 0o755))
			} else if tc.writePFFile {
				require.NoError(t, os.WriteFile(sriovPath, []byte(tc.pfNumVFs), 0o644))
			}

			pf := newArcProB60Device(
				zes.PciAddress{Domain: 0, Bus: 0x03, Device: 0, Function: 0},
				0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
				24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
			)
			devices := []sysmanDevice{pf}
			pciDevs := binding.PCIDevices{
				"0000:03:00.0": {Address: "0000:03:00.0", Class: "030000", Vendor: "8086"},
			}

			if tc.includeSibling {
				writeFakeDRMSysfs(t, sysfsRoot, "0000:06:00.0", "card2", "renderD129")
				require.NoError(t, os.WriteFile(
					filepath.Join(sysfsRoot, "0000:06:00.0", "sriov_numvfs"),
					[]byte("0\n"), 0o644,
				))
				sibling := newArcProB60Device(
					zes.PciAddress{Domain: 0, Bus: 0x06, Device: 0, Function: 0},
					0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
					24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
				)
				devices = append(devices, sibling)
				pciDevs["0000:06:00.0"] = binding.PCIDevice{Address: "0000:06:00.0", Class: "030000", Vendor: "8086"}
			}

			det := newDetector(device.DetectorOptions{Logger: klog.Background()}, &fakeSysman{devices: devices})
			det.sysfsPCIDevicesPath = sysfsRoot
			det.getPCIDevices = func(_, _ []string) binding.PCIDevices { return pciDevs }
			det.constructTopology = func(pciBusId, pciRootId, pciClass string, pciSwitches []string) device.Topology {
				return device.Topology{PciBusID: pciBusId, PciRootID: pciRootId, PciClass: pciClass, PciSwitches: pciSwitches}
			}
			now := time.Unix(1000, 0)
			det.now = func() time.Time { return now }
			det.sleep = func(d time.Duration) { now = now.Add(d) }

			groups, err := det.DetectAccelerator(false)
			if tc.wantErr {
				require.Error(t, err)
				assert.Nil(t, groups)
				assert.False(t, det.ConfirmedEmpty())

				metrics, monErr := det.MonitorAccelerator(false)
				require.Error(t, monErr)
				assert.Nil(t, metrics)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantConfirmedEmpty, det.ConfirmedEmpty())

			var gotIDs []string
			var gotOrdinals []uint32
			for _, g := range groups {
				for _, a := range g.Accelerators {
					gotIDs = append(gotIDs, a.ID)
					gotOrdinals = append(gotOrdinals, a.Index)
				}
			}
			assert.Equal(t, tc.wantIDs, gotIDs)
			assert.Equal(t, tc.wantOrdinals, gotOrdinals)

			metrics, err := det.MonitorAccelerator(false)
			require.NoError(t, err)
			var monitoredIDs []string
			for _, m := range metrics {
				for _, a := range m.Accelerators {
					monitoredIDs = append(monitoredIDs, a.ID)
				}
			}
			assert.Equal(t, tc.wantIDs, monitoredIDs)
		})
	}
}

func TestDetectAndMonitor_SriovReadErrorRetainsCachedCardUnhealthy(t *testing.T) {
	sysfsRoot := t.TempDir()
	writeFakeDRMSysfs(t, sysfsRoot, "0000:03:00.0", "card1", "renderD128")
	writeFakeDRMSysfs(t, sysfsRoot, "0000:06:00.0", "card2", "renderD129")
	pfSriovPath := filepath.Join(sysfsRoot, "0000:03:00.0", "sriov_numvfs")
	require.NoError(t, os.WriteFile(pfSriovPath, []byte("0\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(sysfsRoot, "0000:06:00.0", "sriov_numvfs"), []byte("0\n"), 0o644))

	pf := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x03, Device: 0, Function: 0},
		0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
		24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
	)
	sibling := newArcProB60Device(
		zes.PciAddress{Domain: 0, Bus: 0x06, Device: 0, Function: 0},
		0xe211, 0, "Intel(R) Arc(TM) Pro B60 Graphics",
		24<<30, 20<<30, zes.ZES_MEM_HEALTH_OK,
	)
	pciDevs := binding.PCIDevices{
		"0000:03:00.0": {Address: "0000:03:00.0", Class: "030000", Vendor: "8086"},
		"0000:06:00.0": {Address: "0000:06:00.0", Class: "030000", Vendor: "8086"},
	}

	det := newDetector(device.DetectorOptions{Logger: klog.Background()}, &fakeSysman{devices: []sysmanDevice{pf, sibling}})
	det.sysfsPCIDevicesPath = sysfsRoot
	det.getPCIDevices = func(_, _ []string) binding.PCIDevices { return pciDevs }
	det.constructTopology = func(pciBusId, pciRootId, pciClass string, pciSwitches []string) device.Topology {
		return device.Topology{PciBusID: pciBusId, PciRootID: pciRootId, PciClass: pciClass, PciSwitches: pciSwitches}
	}
	now := time.Unix(1000, 0)
	det.now = func() time.Time { return now }
	det.sleep = func(d time.Duration) { now = now.Add(d) }

	// Seed the warm cache with both cards healthy.
	groups, err := det.DetectAccelerator(false)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Len(t, groups[0].Accelerators, 2)

	// Simulate a non-ENOENT read error on sriov_numvfs (EISDIR works identically under root).
	require.NoError(t, os.Remove(pfSriovPath))
	require.NoError(t, os.Mkdir(pfSriovPath, 0o755))

	groups, err = det.DetectAccelerator(false)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Len(t, groups[0].Accelerators, 2)

	byID := map[string]bool{}
	for _, a := range groups[0].Accelerators {
		byID[a.ID] = a.Status.Unhealthy
	}
	assert.True(t, byID["0000-03-00-0-0xe211"], "card with unreadable sriov_numvfs must be marked unhealthy")
	assert.False(t, byID["0000-06-00-0-0xe211"], "healthy sibling card must stay healthy")

	metrics, err := det.MonitorAccelerator(false)
	require.NoError(t, err)
	require.Len(t, metrics, 1)
	monByID := map[string]bool{}
	for _, a := range metrics[0].Accelerators {
		monByID[a.ID] = a.Unhealthy
	}
	assert.True(t, monByID["0000-03-00-0-0xe211"])
	assert.False(t, monByID["0000-06-00-0-0xe211"])
}
