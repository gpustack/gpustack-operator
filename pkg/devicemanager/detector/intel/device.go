package intel

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/zes"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

const (
	Manufacturer  = nodefeature.ManufacturerIntel
	intelVendorID = 0x8086
)

var (
	_PciVendor        string
	_PciClassPrefixes []string

	trademarkReplacer = strings.NewReplacer("(R)", "", "(r)", "", "(TM)", "", "(tm)", "")

	_ device.Detector               = (*intel)(nil)
	_ device.ConfirmedEmptyDetector = (*intel)(nil)
)

func init() {
	pciID := nodefeature.GetPciVendorID(Manufacturer)
	p := strings.Split(pciID, "_")
	_PciVendor = p[len(p)-1]
	_PciClassPrefixes = nodefeature.GetPciClassPrefixes(Manufacturer)
}

type (
	sysmanLibrary interface {
		Init() zes.Return
		GetDevices() ([]sysmanDevice, zes.Return)
	}

	sysmanDevice interface {
		GetProperties() (zes.DeviceProperties, zes.Return)
		PciGetProperties() (zes.PciProperties, zes.Return)
		EnumMemoryModules() ([]sysmanMemoryModule, zes.Return)
		EnumTemperatureSensors() ([]sysmanTemperatureSensor, zes.Return)
		EnumEngineGroups() ([]sysmanEngine, zes.Return)
		EnumPowerDomains() ([]sysmanPowerDomain, zes.Return)
	}

	sysmanMemoryModule interface {
		GetState() (zes.MemState, zes.Return)
	}

	sysmanTemperatureSensor interface {
		GetProperties() (zes.TempProperties, zes.Return)
		GetState() (float64, zes.Return)
	}

	sysmanEngine interface {
		GetProperties() (zes.EngineProperties, zes.Return)
		GetActivity() (zes.EngineStats, zes.Return)
	}

	sysmanPowerDomain interface {
		GetProperties() (zes.PowerProperties, zes.Return)
		GetEnergyCounter() (zes.PowerEnergyCounter, zes.Return)
	}
)

type zesLibraryAdapter struct {
	lib *zes.ZES
}

func (a *zesLibraryAdapter) Init() zes.Return {
	return a.lib.Init()
}

func (a *zesLibraryAdapter) GetDevices() ([]sysmanDevice, zes.Return) {
	devs, ret := a.lib.GetDevices()
	if !ret.IsSuccess() {
		return nil, ret
	}
	out := make([]sysmanDevice, len(devs))
	for i := range devs {
		out[i] = zesDeviceAdapter{dev: devs[i]}
	}
	return out, ret
}

type zesDeviceAdapter struct {
	dev zes.Device
}

func (a zesDeviceAdapter) GetProperties() (zes.DeviceProperties, zes.Return) {
	return a.dev.GetProperties()
}

func (a zesDeviceAdapter) PciGetProperties() (zes.PciProperties, zes.Return) {
	return a.dev.PciGetProperties()
}

func (a zesDeviceAdapter) EnumMemoryModules() ([]sysmanMemoryModule, zes.Return) {
	mods, ret := a.dev.EnumMemoryModules()
	if !ret.IsSuccess() {
		return nil, ret
	}
	out := make([]sysmanMemoryModule, len(mods))
	for i := range mods {
		out[i] = mods[i]
	}
	return out, ret
}

func (a zesDeviceAdapter) EnumTemperatureSensors() ([]sysmanTemperatureSensor, zes.Return) {
	sensors, ret := a.dev.EnumTemperatureSensors()
	if !ret.IsSuccess() {
		return nil, ret
	}
	out := make([]sysmanTemperatureSensor, len(sensors))
	for i := range sensors {
		out[i] = sensors[i]
	}
	return out, ret
}

func (a zesDeviceAdapter) EnumEngineGroups() ([]sysmanEngine, zes.Return) {
	engines, ret := a.dev.EnumEngineGroups()
	if !ret.IsSuccess() {
		return nil, ret
	}
	out := make([]sysmanEngine, len(engines))
	for i := range engines {
		out[i] = engines[i]
	}
	return out, ret
}

func (a zesDeviceAdapter) EnumPowerDomains() ([]sysmanPowerDomain, zes.Return) {
	domains, ret := a.dev.EnumPowerDomains()
	if !ret.IsSuccess() {
		return nil, ret
	}
	out := make([]sysmanPowerDomain, len(domains))
	for i := range domains {
		out[i] = domains[i]
	}
	return out, ret
}

type cachedAccelerator struct {
	addr  zes.PciAddress
	group device.DevicesGroup
	accel device.Accelerator
}

type cachedMetrics struct {
	addr   zes.PciAddress
	id     string
	memory uint64
}

type intel struct {
	initMu          sync.Mutex
	initialized     bool
	zes             sysmanLibrary
	logger          klog.Logger
	reportCardFault device.CardFaultReporter

	confirmedEmpty atomic.Bool

	cacheMu         sync.Mutex
	cachedDetected  map[int]cachedAccelerator
	cachedMonitored map[int]cachedMetrics

	rateMu  sync.Mutex
	samples map[string]counterSample
	rates   map[string]counterRates

	getPCIDevices       func(vendors, classPrefixes []string) binding.PCIDevices
	constructTopology   func(pciBusId, pciRootId, pciClass string, pciSwitches []string) device.Topology
	sysfsPCIDevicesPath string
	now                 func() time.Time
	sleep               func(time.Duration)
}

// New creates a new Intel XPU detector backed by Level Zero Sysman.
func New(opts device.DetectorOptions) device.Detector {
	logger := opts.Logger.WithName(Manufacturer)
	lib := zes.New(binding.WithLogger(logger))
	return newDetector(opts, &zesLibraryAdapter{lib: lib})
}

func newDetector(opts device.DetectorOptions, lib sysmanLibrary) *intel {
	logger := opts.Logger.WithName(Manufacturer)
	return &intel{
		zes:                 lib,
		logger:              logger,
		reportCardFault:     opts.ReportCardFault,
		samples:             make(map[string]counterSample),
		rates:               make(map[string]counterRates),
		getPCIDevices:       binding.GetPCIDevices,
		constructTopology:   device.ConstructTopology,
		sysfsPCIDevicesPath: "/sys/bus/pci/devices",
		now:                 time.Now,
		sleep:               time.Sleep,
	}
}

// Name implements device.Detector.
func (in *intel) Name() string {
	return Manufacturer
}

// ConfirmedEmpty reports whether the most recent DetectAccelerator pass cleanly initialized
// Sysman and found only non-allocatable Intel devices (integrated GPUs or SR-IOV PFs with active
// VFs) with zero allocatable discrete Intel GPUs.
func (in *intel) ConfirmedEmpty() bool {
	return in.confirmedEmpty.Load()
}

type rootCard struct {
	rawSlot        int
	dev            sysmanDevice
	props          zes.DeviceProperties
	pciProps       zes.PciProperties
	addr           zes.PciAddress
	bdf            string
	uid            string
	integrated     bool
	sriovPFWithVFs bool
	unqueryable    bool
	unqueryableErr error
}

func (c rootCard) excluded() bool {
	return c.integrated || c.sriovPFWithVFs
}

type unqueryableSlot struct {
	slot int
	id   string
	err  error
}

func (in *intel) enumerateRoots(
	devs []sysmanDevice,
) (roots []rootCard, unmapped []unqueryableSlot, excludedCount int, lastUnqueryableErr, err error) {
	roots = make([]rootCard, 0, len(devs))
	recordUnqueryable := func(slot int, queryErr error) {
		if addr, ok := in.getCachedAddr(slot); ok {
			roots = append(roots, rootCard{
				rawSlot:        slot,
				addr:           addr,
				bdf:            addr.String(),
				unqueryable:    true,
				unqueryableErr: queryErr,
			})
			return
		}
		unmapped = append(unmapped, unqueryableSlot{slot: slot, err: queryErr})
	}

	for i := 0; i < len(devs); i++ {
		logger := in.logger.WithValues("index", i)
		dev := devs[i]

		props, ret := dev.GetProperties()
		if !ret.IsSuccess() {
			if fatalErr := handleCardQueryError(logger, i, "get device properties", ret, &lastUnqueryableErr); fatalErr != nil {
				return nil, nil, 0, nil, fatalErr
			}
			recordUnqueryable(i, lastUnqueryableErr)
			continue
		}

		if props.Core.VendorId != intelVendorID || !props.Core.IsGPU() || props.Core.IsSubdevice() {
			continue
		}

		integrated := props.Core.IsIntegrated()
		pciProps, ret := dev.PciGetProperties()
		if !ret.IsSuccess() {
			if integrated {
				excludedCount++
				continue
			}
			if fatalErr := handleCardQueryError(logger, i, "get device PCI properties", ret, &lastUnqueryableErr); fatalErr != nil {
				return nil, nil, 0, nil, fatalErr
			}
			recordUnqueryable(i, lastUnqueryableErr)
			continue
		}

		bdf := pciProps.Address.String()
		uid := formatAcceleratorID(pciProps.Address, props.Core.DeviceId)
		sriovPF := false
		if !integrated {
			numVFs, vfErr := readSriovNumVFs(in.sysfsPCIDevicesPath, bdf)
			if vfErr != nil {
				readErr := fmt.Errorf("failed to read sriov_numvfs for %s at index %d: %w", bdf, i, vfErr)
				logger.Error(vfErr, "skipping unqueryable device", "operation", "read sriov_numvfs", "bdf", bdf)
				lastUnqueryableErr = readErr
				roots = append(roots, rootCard{
					rawSlot:        i,
					addr:           pciProps.Address,
					bdf:            bdf,
					uid:            uid,
					unqueryable:    true,
					unqueryableErr: readErr,
				})
				continue
			}
			if numVFs > 0 {
				sriovPF = true
				logger.Info("skipping intel SR-IOV physical function with active virtual functions",
					"bdf", bdf, "numVFs", numVFs)
			}
		}
		if integrated || sriovPF {
			excludedCount++
		}
		roots = append(roots, rootCard{
			rawSlot:        i,
			dev:            dev,
			props:          props,
			pciProps:       pciProps,
			addr:           pciProps.Address,
			bdf:            bdf,
			uid:            uid,
			integrated:     integrated,
			sriovPFWithVFs: sriovPF,
		})
	}

	slices.SortStableFunc(roots, func(a, b rootCard) int {
		return comparePciAddress(a.addr, b.addr)
	})
	return roots, unmapped, excludedCount, lastUnqueryableErr, nil
}

// DetectAccelerator discovers discrete Intel GPUs via Level Zero Sysman.
func (in *intel) DetectAccelerator(noPciCheck bool) (_ device.DevicesGroupList, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.confirmedEmpty.Store(false)
		in.logger.Error(e, "failed to detect intel devices")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	pciDevs := in.getPCIDevices([]string{_PciVendor}, _PciClassPrefixes)
	if !noPciCheck && len(pciDevs) == 0 {
		in.confirmedEmpty.Store(false)
		in.clearCache()
		in.logger.Info("no intel display pci devices found")
		return nil, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		in.confirmedEmpty.Store(false)
		if err := classifyInitOrCountError("initialize ZES library", ret, noPciCheck, len(pciDevs)); err != nil {
			return nil, err
		}
		in.logger.Info("intel driver api unavailable", "reason", ret)
		return nil, nil
	}

	devs, ret := in.zes.GetDevices()
	if !ret.IsSuccess() {
		in.confirmedEmpty.Store(false)
		if err := classifyInitOrCountError("get intel devices", ret, noPciCheck, len(pciDevs)); err != nil {
			in.logger.Error(ret, "failed to get intel devices")
			return nil, err
		}
		in.logger.Info("no intel devices found", "reason", ret)
		return nil, nil
	}
	if len(devs) == 0 {
		in.confirmedEmpty.Store(false)
		in.clearCache()
		in.logger.Info("no intel devices found")
		return nil, nil
	}

	roots, unmapped, excludedCount, lastUnqueryableErr, enumErr := in.enumerateRoots(devs)
	if enumErr != nil {
		in.confirmedEmpty.Store(false)
		return nil, enumErr
	}

	grpList := device.DevicesGroupList{}
	queriedCount := 0
	nextDetected := make(map[int]cachedAccelerator, len(roots))
	nextMonitored := make(map[int]cachedMetrics, len(roots))
	unqueryableSlots := make(map[int]struct{})

	for _, u := range unmapped {
		in.retainUnqueryableDetected(&grpList, unqueryableSlots, u.slot, u.id, u.err)
	}

	for ordinal, card := range roots {
		if card.excluded() {
			continue
		}
		if card.unqueryable {
			in.retainUnqueryableDetected(&grpList, unqueryableSlots, card.rawSlot, card.uid, card.unqueryableErr)
			continue
		}

		logger := in.logger.WithValues("index", card.rawSlot, "bdf", card.bdf)

		totalBytes, _, worstHealth, memRet := readMemory(card.dev)
		if !memRet.IsSuccess() {
			if fatalErr := handleCardQueryError(logger, card.rawSlot, "get device memory state", memRet, &lastUnqueryableErr); fatalErr != nil {
				in.confirmedEmpty.Store(false)
				return nil, fatalErr
			}
			in.retainUnqueryableDetected(&grpList, unqueryableSlots, card.rawSlot, card.uid, lastUnqueryableErr)
			continue
		}

		memory := device.ConvertBytesToMiB(totalBytes)
		physicalIndexes := getPhysicalIndexes(in.sysfsPCIDevicesPath, card.bdf)
		unhealthy := evaluateMemoryUnhealthy(worstHealth)
		if !device.HasValidDRMMinors(physicalIndexes) {
			unhealthy = true
			logger.Info("intel card lacks valid DRM card/renderD minor pair, marking unhealthy",
				"physicalIndexes", physicalIndexes)
		}
		name := cleanProductName(card.props.GetModelName(), card.props.Core.GetName())
		drVer := strings.TrimSpace(card.props.GetDriverVersion())
		cores := card.props.Core.NumSlices * card.props.Core.NumSubslicesPerSlice * card.props.Core.NumEUsPerSubslice

		grpIndex := slices.IndexFunc(grpList, func(grp device.DevicesGroup) bool {
			return grp.Name == name && grp.Memory == int64(memory)
		})
		if grpIndex == -1 {
			grpList = append(grpList, device.DevicesGroup{
				ID:            device.ConstructGroupID(Manufacturer, name, memory),
				Manufacturer:  Manufacturer,
				Name:          name,
				Memory:        int64(memory),
				Cores:         cores,
				DriverVersion: drVer,
			})
			grpIndex = len(grpList) - 1
		}

		pciDev := pciDevs[card.bdf]
		topo := in.constructTopology(card.bdf, pciDev.Root, pciDev.Class, pciDev.Switches)

		accel := device.Accelerator{
			ID:              card.uid,
			Index:           uint32(ordinal),
			PhysicalIndexes: physicalIndexes,
			Topology:        topo,
			Status: device.AcceleratorStatus{
				Unhealthy: unhealthy,
			},
		}
		grpList[grpIndex].Accelerators = append(grpList[grpIndex].Accelerators, accel)
		queriedCount++

		grpHeader := grpList[grpIndex]
		grpHeader.Accelerators = nil
		nextDetected[card.rawSlot] = cachedAccelerator{
			addr:  card.addr,
			group: *grpHeader.DeepCopy(),
			accel: *accel.DeepCopy(),
		}
		nextMonitored[card.rawSlot] = cachedMetrics{
			addr:   card.addr,
			id:     card.uid,
			memory: memory,
		}
	}

	if queriedCount == 0 {
		if lastUnqueryableErr != nil {
			in.confirmedEmpty.Store(false)
			return nil, lastUnqueryableErr
		}
		in.clearCache()
		confirmed := excludedCount > 0 && (noPciCheck || allPCIDevicesExcluded(pciDevs, roots))
		in.confirmedEmpty.Store(confirmed)
		return nil, nil
	}

	in.confirmedEmpty.Store(false)
	in.updateDetectedCache(nextDetected, nextMonitored, unqueryableSlots)
	device.SetGroupSlicedDetails(grpList)

	return grpList, nil
}

// MonitorAccelerator collects per-card metrics for discrete Intel GPUs via Level Zero Sysman.
func (in *intel) MonitorAccelerator(noPciCheck bool) (_ device.MetricsGroupList, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to monitor intel devices")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	pciDevs := in.getPCIDevices([]string{_PciVendor}, _PciClassPrefixes)
	if !noPciCheck && len(pciDevs) == 0 {
		in.clearCache()
		in.logger.Info("no intel display pci devices found")
		return nil, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if err := classifyInitOrCountError("initialize ZES library", ret, noPciCheck, len(pciDevs)); err != nil {
			return nil, err
		}
		in.logger.Info("intel driver api unavailable", "reason", ret)
		return nil, nil
	}

	devs, ret := in.zes.GetDevices()
	if !ret.IsSuccess() {
		if err := classifyInitOrCountError("get intel devices", ret, noPciCheck, len(pciDevs)); err != nil {
			in.logger.Error(ret, "failed to get intel devices")
			return nil, err
		}
		in.logger.Info("no intel devices found", "reason", ret)
		return nil, nil
	}
	if len(devs) == 0 {
		in.clearCache()
		in.logger.Info("no intel devices found")
		return nil, nil
	}

	roots, unmapped, _, lastUnqueryableErr, enumErr := in.enumerateRoots(devs)
	if enumErr != nil {
		return nil, enumErr
	}

	queryable := make([]monitoredCard, 0, len(roots))
	for _, card := range roots {
		if card.excluded() || card.unqueryable {
			continue
		}
		queryable = append(queryable, monitoredCard{bdf: card.bdf, dev: card.dev})
	}
	rates := in.sampleRates(queryable)

	metricsGrp := device.MetricsGroup{
		Manufacturer: Manufacturer,
		Timestamp:    in.now(),
		Accelerators: make([]device.AcceleratorMetrics, 0, len(roots)),
	}
	queriedCount := 0
	nextMonitored := make(map[int]cachedMetrics, len(roots))
	unqueryableSlots := make(map[int]struct{})

	for _, u := range unmapped {
		in.retainUnqueryableMonitored(&metricsGrp, unqueryableSlots, u.slot)
	}

	for _, card := range roots {
		if card.excluded() {
			continue
		}
		if card.unqueryable {
			in.retainUnqueryableMonitored(&metricsGrp, unqueryableSlots, card.rawSlot)
			continue
		}

		logger := in.logger.WithValues("index", card.rawSlot, "bdf", card.bdf)

		totalBytes, freeBytes, worstHealth, memRet := readMemory(card.dev)
		if !memRet.IsSuccess() {
			if fatalErr := handleCardQueryError(logger, card.rawSlot, "get device memory state", memRet, &lastUnqueryableErr); fatalErr != nil {
				return nil, fatalErr
			}
			in.retainUnqueryableMonitored(&metricsGrp, unqueryableSlots, card.rawSlot)
			continue
		}

		memory := device.ConvertBytesToMiB(totalBytes)
		var usedBytes uint64
		if totalBytes > freeBytes {
			usedBytes = totalBytes - freeBytes
		}
		memoryUsage := device.ConvertBytesToMiB(usedBytes)
		memoryUtilization := device.CalculateUtilization(memoryUsage, memory)
		unhealthy := evaluateMemoryUnhealthy(worstHealth) ||
			!device.HasValidDRMMinors(getPhysicalIndexes(in.sysfsPCIDevicesPath, card.bdf))
		temperature := readTemperature(card.dev)
		cardRates := rates[card.bdf]

		metricsGrp.Accelerators = append(
			metricsGrp.Accelerators,
			device.AcceleratorMetrics{
				ID:                card.uid,
				Memory:            memory,
				MemoryUsage:       memoryUsage,
				MemoryUtilization: memoryUtilization,
				CoresUtilization:  cardRates.utilizationPercent(),
				Temperature:       temperature,
				PowerUsage:        cardRates.powerWatts(),
				Unhealthy:         unhealthy,
			},
		)
		queriedCount++
		nextMonitored[card.rawSlot] = cachedMetrics{
			addr:   card.addr,
			id:     card.uid,
			memory: memory,
		}
	}

	if queriedCount == 0 {
		if lastUnqueryableErr != nil {
			return nil, lastUnqueryableErr
		}
		in.clearCache()
		return nil, nil
	}

	in.updateMonitoredCache(nextMonitored, unqueryableSlots)

	return device.MetricsGroupList{metricsGrp}, nil
}

func (in *intel) ensureInit() zes.Return {
	in.initMu.Lock()
	defer in.initMu.Unlock()

	if in.initialized {
		return zes.ZE_RESULT_SUCCESS
	}

	ret := in.zes.Init()
	if !ret.IsSuccess() {
		in.logger.Error(ret, "failed to initialize ZES library")
		return ret
	}
	in.initialized = true
	return zes.ZE_RESULT_SUCCESS
}

func (in *intel) getCachedAddr(slot int) (zes.PciAddress, bool) {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	if cached, ok := in.cachedDetected[slot]; ok {
		return cached.addr, true
	}
	if cached, ok := in.cachedMonitored[slot]; ok {
		return cached.addr, true
	}
	return zes.PciAddress{}, false
}

func (in *intel) getCachedDetected(slot int) (cachedAccelerator, bool) {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	cached, ok := in.cachedDetected[slot]
	if !ok {
		return cachedAccelerator{}, false
	}
	grp := *cached.group.DeepCopy()
	grp.Accelerators = nil
	return cachedAccelerator{
		addr:  cached.addr,
		group: grp,
		accel: *cached.accel.DeepCopy(),
	}, true
}

func (in *intel) getCachedMonitored(slot int) (cachedMetrics, bool) {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	cached, ok := in.cachedMonitored[slot]
	return cached, ok
}

func (in *intel) clearCache() {
	in.cacheMu.Lock()
	in.cachedDetected = nil
	in.cachedMonitored = nil
	in.cacheMu.Unlock()

	in.rateMu.Lock()
	clear(in.samples)
	clear(in.rates)
	in.rateMu.Unlock()
}

func (in *intel) updateDetectedCache(
	nextDetected map[int]cachedAccelerator,
	nextMonitored map[int]cachedMetrics,
	unqueryableSlots map[int]struct{},
) {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	for slot := range unqueryableSlots {
		if _, exists := nextDetected[slot]; !exists {
			if prev, ok := in.cachedDetected[slot]; ok {
				nextDetected[slot] = prev
			}
		}
		if _, exists := nextMonitored[slot]; !exists {
			if prev, ok := in.cachedMonitored[slot]; ok {
				nextMonitored[slot] = prev
			}
		}
	}
	in.cachedDetected = nextDetected
	in.cachedMonitored = nextMonitored
}

func (in *intel) updateMonitoredCache(
	nextMonitored map[int]cachedMetrics,
	unqueryableSlots map[int]struct{},
) {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	for slot := range unqueryableSlots {
		if _, exists := nextMonitored[slot]; !exists {
			if prev, ok := in.cachedMonitored[slot]; ok {
				nextMonitored[slot] = prev
			}
		}
	}
	in.cachedMonitored = nextMonitored

	for slot := range in.cachedDetected {
		if _, ok := nextMonitored[slot]; ok {
			continue
		}
		delete(in.cachedDetected, slot)
	}
}

func (in *intel) retainUnqueryableDetected(
	grpList *device.DevicesGroupList,
	unqueryableSlots map[int]struct{},
	slot int,
	id string,
	err error,
) {
	unqueryableSlots[slot] = struct{}{}
	cached, ok := in.getCachedDetected(slot)
	if ok && cached.accel.ID != "" {
		id = cached.accel.ID
	}
	in.reportCardFault.Report(Manufacturer, slot, id, err)
	if !ok {
		return
	}
	cached.accel.Status.Unhealthy = true

	grpIndex := slices.IndexFunc(*grpList, func(grp device.DevicesGroup) bool {
		return grp.Name == cached.group.Name && grp.Memory == cached.group.Memory
	})
	if grpIndex == -1 {
		*grpList = append(*grpList, cached.group)
		grpIndex = len(*grpList) - 1
	}
	(*grpList)[grpIndex].Accelerators = append((*grpList)[grpIndex].Accelerators, cached.accel)
}

func (in *intel) retainUnqueryableMonitored(
	metricsGrp *device.MetricsGroup,
	unqueryableSlots map[int]struct{},
	slot int,
) {
	unqueryableSlots[slot] = struct{}{}
	cached, ok := in.getCachedMonitored(slot)
	if !ok {
		return
	}
	metricsGrp.Accelerators = append(metricsGrp.Accelerators, device.AcceleratorMetrics{
		ID:        cached.id,
		Memory:    cached.memory,
		Unhealthy: true,
	})
}

func readMemory(dev sysmanDevice) (totalBytes, freeBytes uint64, worstHealth *zes.MemHealth, ret zes.Return) {
	modules, ret := dev.EnumMemoryModules()
	if !ret.IsSuccess() {
		if ret == zes.ZE_RESULT_ERROR_UNSUPPORTED_FEATURE {
			return 0, 0, nil, zes.ZE_RESULT_SUCCESS
		}
		return 0, 0, nil, ret
	}
	if len(modules) == 0 {
		return 0, 0, nil, zes.ZE_RESULT_SUCCESS
	}

	queried := 0
	var lastErr zes.Return
	for _, mod := range modules {
		state, mRet := mod.GetState()
		if !mRet.IsSuccess() {
			if mRet == zes.ZE_RESULT_ERROR_UNSUPPORTED_FEATURE {
				continue
			}
			if !isUnqueryableDeviceError(mRet) {
				return 0, 0, nil, mRet
			}
			lastErr = mRet
			continue
		}
		queried++
		totalBytes += state.Size
		freeBytes += state.Free
		h := state.MemHealth()
		if worstHealth == nil || h > *worstHealth {
			worstHealth = &h
		}
	}
	if queried == 0 && lastErr != zes.ZE_RESULT_SUCCESS {
		return 0, 0, nil, lastErr
	}
	return totalBytes, freeBytes, worstHealth, zes.ZE_RESULT_SUCCESS
}

// evaluateMemoryUnhealthy reports whether the worst Sysman memory health state condemns the card.
// Unreadable, unknown, OK, and degraded states read healthy; critical and replace read unhealthy.
func evaluateMemoryUnhealthy(health *zes.MemHealth) bool {
	if health == nil {
		return false
	}
	switch *health {
	case zes.ZES_MEM_HEALTH_CRITICAL, zes.ZES_MEM_HEALTH_REPLACE:
		return true
	default:
		return false
	}
}

func cleanProductName(modelName, coreName string) string {
	raw := strings.TrimSpace(modelName)
	if raw == "" {
		raw = strings.TrimSpace(coreName)
	}
	cleaned := strings.Join(strings.Fields(trademarkReplacer.Replace(raw)), " ")
	if cleaned == "" {
		return "Intel XPU"
	}
	return cleaned
}

func allPCIDevicesExcluded(pciDevs binding.PCIDevices, roots []rootCard) bool {
	if len(pciDevs) == 0 {
		return false
	}
	excludedBDFs := make(map[string]struct{}, len(roots))
	for _, card := range roots {
		if card.excluded() && card.bdf != "" {
			excludedBDFs[strings.ToLower(card.bdf)] = struct{}{}
		}
	}
	for bdf := range pciDevs {
		if _, ok := excludedBDFs[strings.ToLower(bdf)]; !ok {
			return false
		}
	}
	return true
}

// readSriovNumVFs reads the active SR-IOV virtual function count for bdf from sysfs. A missing
// sriov_numvfs file is normal on hardware without SR-IOV and returns (0, nil).
func readSriovNumVFs(sysfsPCIDevicesPath, bdf string) (int, error) {
	if sysfsPCIDevicesPath == "" || bdf == "" {
		return 0, nil
	}
	raw, err := os.ReadFile(filepath.Join(sysfsPCIDevicesPath, bdf, "sriov_numvfs"))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	text := strings.TrimSpace(string(raw))
	n, err := strconv.Atoi(text)
	if err != nil {
		return 0, fmt.Errorf("parse sriov_numvfs %q: %w", text, err)
	}
	if n < 0 {
		return 0, fmt.Errorf("unexpected negative sriov_numvfs %d", n)
	}
	return n, nil
}

func formatAcceleratorID(addr zes.PciAddress, deviceID uint32) string {
	return fmt.Sprintf("%04x-%02x-%02x-%x-0x%04x", addr.Domain, addr.Bus, addr.Device, addr.Function, deviceID)
}

func comparePciAddress(a, b zes.PciAddress) int {
	return cmp.Or(
		cmp.Compare(a.Domain, b.Domain),
		cmp.Compare(a.Bus, b.Bus),
		cmp.Compare(a.Device, b.Device),
		cmp.Compare(a.Function, b.Function),
	)
}

func getPhysicalIndexes(sysfsPCIDevicesPath, bdf string) []uint32 {
	if sysfsPCIDevicesPath == "" || bdf == "" {
		return nil
	}
	drmPath := filepath.Join(sysfsPCIDevicesPath, bdf, "drm")
	entries, err := os.ReadDir(drmPath)
	if err != nil {
		return nil
	}

	var (
		cardID    *uint32
		renderDID *uint32
	)
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case strings.HasPrefix(name, "card"):
			if v, err := strconv.ParseUint(name[4:], 10, 32); err == nil {
				id := uint32(v)
				cardID = &id
			}
		case strings.HasPrefix(name, "renderD"):
			if v, err := strconv.ParseUint(name[7:], 10, 32); err == nil {
				id := uint32(v)
				renderDID = &id
			}
		}
	}

	if cardID != nil {
		if renderDID != nil {
			return []uint32{*cardID, *renderDID}
		}
		return []uint32{*cardID}
	}
	return nil
}

// isUnqueryableDeviceError reports whether a non-success Sysman return indicates a card-specific
// fault where skipping the affected card allows healthy sibling cards to remain queryable.
func isUnqueryableDeviceError(ret zes.Return) bool {
	switch ret {
	case zes.ZE_RESULT_ERROR_DEVICE_LOST,
		zes.ZE_RESULT_ERROR_DEVICE_REQUIRES_RESET,
		zes.ZE_RESULT_ERROR_DEVICE_IN_LOW_POWER_STATE,
		zes.ZE_RESULT_ERROR_NOT_AVAILABLE,
		zes.ZE_RESULT_ERROR_HANDLE_OBJECT_IN_USE,
		zes.ZE_RESULT_ERROR_SURVIVABILITY_MODE_DETECTED,
		zes.ZE_RESULT_ERROR_UNKNOWN:
		return true
	default:
		return false
	}
}

// classifyInitOrCountError distinguishes an absent driver or library on a node without detected PCI
// devices from an operational failure that must fail the pass.
func classifyInitOrCountError(op string, ret zes.Return, noPciCheck bool, pciDevCount int) error {
	if ret.IsSuccess() {
		return nil
	}
	if ret.IsAPIUnavailable() && (noPciCheck || pciDevCount == 0) {
		return nil
	}
	return fmt.Errorf("failed to %s: %w", op, ret)
}

func handleCardQueryError(
	logger klog.Logger, index int, op string, ret zes.Return, lastUnqueryableErr *error,
) error {
	err := fmt.Errorf("failed to %s at index %d: %w", op, index, ret)
	if isUnqueryableDeviceError(ret) {
		logger.Error(ret, "skipping unqueryable device", "operation", op)
		*lastUnqueryableErr = err
		return nil
	}
	logger.Error(ret, "failed to "+op)
	return err
}
