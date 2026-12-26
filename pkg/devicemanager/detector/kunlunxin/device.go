// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package kunlunxin

import (
	"cmp"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"
	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/xpuml"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

const (
	Manufacturer = nodefeature.ManufacturerKunlunxin

	// controlDeviceMinor is reserved for /dev/xpuctrl; card device nodes must have minor < 255.
	controlDeviceMinor uint32 = 255

	// valueNotAvailableU32 matches XPUML_VALUE_NOT_AVAILABLE (-1) when cast to uint32.
	valueNotAvailableU32 = ^uint32(0)

	defaultSysfsPCIDevicesPath = "/sys/bus/pci/devices"
)

var (
	// leadingVendorPrefix strips leading "Kunlunxin ", "XPU ", or "XPU-" prefixes before
	// device.NormalizeName runs so product names such as "XPU P800" and "Kunlunxin P800 PCIe"
	// resolve cleanly to preset keys ("p800", "p800-pcie").
	leadingVendorPrefix = regexp.MustCompile(`(?i)^(?:kunlunxin|xpu)[\s_-]+`)

	_ device.Detector               = (*kunlunxin)(nil)
	_ device.ConfirmedEmptyDetector = (*kunlunxin)(nil)
	_ io.Closer                     = (*kunlunxin)(nil)
)

type cachedAccelerator struct {
	group device.DevicesGroup
	accel device.Accelerator
}

type cachedMetrics struct {
	id     string
	memory uint64
}

type kunlunxin struct {
	reportCardFault     device.CardFaultReporter
	initMu              sync.Mutex
	initialized         bool
	confirmedEmpty      atomic.Bool
	cacheMu             sync.Mutex
	cachedDetected      map[int]cachedAccelerator
	cachedMonitored     map[int]cachedMetrics
	xpuml               *xpuml.XPUML
	logger              klog.Logger
	getPCIDevices       func(vendors, classPrefixes []string) binding.PCIDevices
	sysfsPCIDevicesPath string
	readFile            func(string) ([]byte, error)
}

// New creates a new Kunlunxin XPU detector backed by libxpuml.so.1.
func New(opts device.DetectorOptions) device.Detector {
	logger := opts.Logger.WithName(Manufacturer)
	return &kunlunxin{
		reportCardFault:     opts.ReportCardFault,
		xpuml:               xpuml.New(binding.WithLogger(logger)),
		logger:              logger,
		getPCIDevices:       binding.GetPCIDevices,
		sysfsPCIDevicesPath: defaultSysfsPCIDevicesPath,
		readFile:            os.ReadFile,
	}
}

// Name implements device.Detector.
func (in *kunlunxin) Name() string {
	return Manufacturer
}

// ConfirmedEmpty reports whether the most recent DetectAccelerator pass cleanly initialized
// XPUML and found only excluded Kunlunxin devices (for example SR-IOV PFs split into VFs) with
// zero allocatable whole cards remaining.
func (in *kunlunxin) ConfirmedEmpty() bool {
	return in.confirmedEmpty.Load()
}

type detectedCard struct {
	slot      int
	bdf       string
	name      string
	uuid      string
	memory    uint64
	minor     uint32
	unhealthy bool
	pciDev    binding.PCIDevice
}

type unqueryableFault struct {
	slot int
	id   string
	err  error
}

type tempReading struct {
	value uint32
	valid bool
}

func (in *kunlunxin) DetectAccelerator(noPciCheck bool) (_ device.DevicesGroupList, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.confirmedEmpty.Store(false)
		in.logger.Error(e, "failed to detect kunlunxin devices")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	pciDevs := in.listPCIDevices()
	if !noPciCheck && len(pciDevs) == 0 {
		in.confirmedEmpty.Store(false)
		in.clearCache()
		in.logger.Info("no kunlunxin pci devices found")
		return nil, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		in.confirmedEmpty.Store(false)
		if cErr := classifyInitOrCountError("initialize XPUML library", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return nil, cErr
		}
		in.logger.Info("kunlunxin driver api unavailable", "reason", ret)
		return nil, nil
	}

	cnt, ret := in.xpuml.DeviceGetCount()
	if !ret.IsSuccess() {
		in.confirmedEmpty.Store(false)
		if cErr := classifyInitOrCountError("get kunlunxin device count", ret, noPciCheck, len(pciDevs)); cErr != nil {
			in.logger.Error(ret, "failed to get kunlunxin device count")
			return nil, cErr
		}
		in.logger.Info("no kunlunxin devices found", "reason", ret)
		return nil, nil
	}
	if cnt == 0 {
		in.confirmedEmpty.Store(false)
		in.clearCache()
		in.logger.Info("no kunlunxin devices found")
		return nil, nil
	}

	drVer, _ := in.xpuml.SystemGetDriverVersion()

	cards := make([]detectedCard, 0, cnt)
	seenUUIDs := make(map[string]struct{}, cnt)
	seenMinors := make(map[uint32]struct{}, cnt)
	excludedBDFs := sets.New[string]()
	excludedCount := 0
	unqueryableFaults := make([]unqueryableFault, 0)
	var lastUnqueryableErr error

	for i := 0; i < cnt; i++ {
		logger := in.logger.WithValues("index", i)

		dev, ret := in.xpuml.DeviceGetHandleByIndex(i)
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device handle", ret, &lastUnqueryableErr); qErr != nil {
				in.confirmedEmpty.Store(false)
				return nil, qErr
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, err: lastUnqueryableErr})
			continue
		}

		uuid, ret := dev.GetUUID()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device UUID", ret, &lastUnqueryableErr); qErr != nil {
				in.confirmedEmpty.Store(false)
				return nil, qErr
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, err: lastUnqueryableErr})
			continue
		}
		uuid = strings.TrimSpace(uuid)

		rawName, ret := dev.GetName()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device name", ret, &lastUnqueryableErr); qErr != nil {
				in.confirmedEmpty.Store(false)
				return nil, qErr
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, id: uuid, err: lastUnqueryableErr})
			continue
		}
		name := normalizeDeviceName(rawName)

		pciInfo, ret := dev.GetPciInfo()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device PCI info", ret, &lastUnqueryableErr); qErr != nil {
				in.confirmedEmpty.Store(false)
				return nil, qErr
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, id: uuid, err: lastUnqueryableErr})
			continue
		}
		pciBusID := pciInfo.GetBusId()
		if canon, ok := device.NormalizePCIBDF(pciBusID); ok {
			pciBusID = canon
		}

		numVFs, vfErr := in.readSriovNumVFs(pciBusID)
		if vfErr != nil {
			readErr := fmt.Errorf("failed to read sriov_numvfs for %s at index %d: %w", pciBusID, i, vfErr)
			logger.Error(vfErr, "skipping unqueryable kunlunxin device", "operation", "read sriov_numvfs", "bdf", pciBusID)
			lastUnqueryableErr = readErr
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, id: uuid, err: readErr})
			continue
		}
		if numVFs > 0 {
			excludedCount++
			excludedBDFs.Insert(pciBusID)
			logger.Info("skipping kunlunxin SR-IOV physical function with active virtual functions",
				"bdf", pciBusID, "numVFs", numVFs)
			continue
		}

		memInfo, ret := dev.GetMemoryInfo()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device memory info", ret, &lastUnqueryableErr); qErr != nil {
				in.confirmedEmpty.Store(false)
				return nil, qErr
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, id: uuid, err: lastUnqueryableErr})
			continue
		}
		memory := device.ConvertBytesToMiB(memInfo.TotalGlobalMemory)

		if name == "" || uuid == "" || memory == 0 {
			logger.Info("skipping kunlunxin device with invalid identity",
				"name", name, "uuid", uuid, "memoryMiB", memory)
			continue
		}

		minor, ret := dev.GetMinorNumber()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device minor number", ret, &lastUnqueryableErr); qErr != nil {
				in.confirmedEmpty.Store(false)
				return nil, qErr
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, id: uuid, err: lastUnqueryableErr})
			continue
		}
		if minor >= controlDeviceMinor {
			in.confirmedEmpty.Store(false)
			return nil, fmt.Errorf("invalid XPUML minor number %d at enumeration index %d: minor >= %d is reserved for /dev/xpuctrl",
				minor, i, controlDeviceMinor)
		}
		if err := in.verifySysfsMinor(pciBusID, minor); err != nil {
			in.confirmedEmpty.Store(false)
			return nil, fmt.Errorf("sysfs minor cross-check failed for %s at index %d: %w", pciBusID, i, err)
		}

		pciDev, matchedSysfs := pciDevs[pciBusID]
		if !noPciCheck && !matchedSysfs {
			logger.Info("skipping kunlunxin device without matching sysfs pci entry",
				"uuid", uuid, "bdf", pciBusID)
			continue
		}

		if _, dup := seenUUIDs[uuid]; dup {
			in.confirmedEmpty.Store(false)
			return nil, fmt.Errorf("duplicate XPUML device UUID %q at enumeration index %d", uuid, i)
		}
		if _, dup := seenMinors[minor]; dup {
			in.confirmedEmpty.Store(false)
			return nil, fmt.Errorf("duplicate XPUML physical minor %d at enumeration index %d", minor, i)
		}
		seenUUIDs[uuid] = struct{}{}
		seenMinors[minor] = struct{}{}

		unhealthy := queryCardUnhealthy(logger, dev, memInfo, nil, nil)

		cards = append(cards, detectedCard{
			slot:      i,
			bdf:       pciBusID,
			name:      name,
			uuid:      uuid,
			memory:    memory,
			minor:     minor,
			unhealthy: unhealthy,
			pciDev:    pciDev,
		})
	}

	slices.SortFunc(cards, func(a, b detectedCard) int {
		if c := cmp.Compare(a.bdf, b.bdf); c != 0 {
			return c
		}
		if c := cmp.Compare(a.minor, b.minor); c != 0 {
			return c
		}
		return cmp.Compare(a.uuid, b.uuid)
	})

	grpList := device.DevicesGroupList{}
	nextDetected := make(map[int]cachedAccelerator, cnt)
	nextMonitored := make(map[int]cachedMetrics, cnt)
	unqueryableSlots := make(map[int]struct{}, len(unqueryableFaults))

	for logicalIdx, card := range cards {
		grpIndex := slices.IndexFunc(grpList, func(grp device.DevicesGroup) bool {
			return grp.Name == card.name && grp.Memory == int64(card.memory)
		})
		if grpIndex == -1 {
			grpList = append(grpList, device.DevicesGroup{
				ID:            device.ConstructGroupID(Manufacturer, card.name, card.memory),
				Manufacturer:  Manufacturer,
				Name:          card.name,
				Memory:        int64(card.memory),
				DriverVersion: drVer,
			})
			grpIndex = len(grpList) - 1
		}

		topo := device.ConstructTopology(card.bdf, card.pciDev.Root, card.pciDev.Class, card.pciDev.Switches)
		accel := device.Accelerator{
			ID:              card.uuid,
			Index:           uint32(logicalIdx),
			PhysicalIndexes: []uint32{card.minor},
			Topology:        topo,
			Status: device.AcceleratorStatus{
				Unhealthy: card.unhealthy,
			},
		}
		grpList[grpIndex].Accelerators = append(grpList[grpIndex].Accelerators, accel)

		grpCopy := *grpList[grpIndex].DeepCopy()
		grpCopy.Accelerators = nil
		nextDetected[card.slot] = cachedAccelerator{
			group: grpCopy,
			accel: *accel.DeepCopy(),
		}
		nextMonitored[card.slot] = cachedMetrics{
			id:     card.uuid,
			memory: card.memory,
		}
	}

	for _, fault := range unqueryableFaults {
		in.retainCachedDetected(fault.slot, fault.id, fault.err, unqueryableSlots, seenUUIDs, &grpList)
	}

	if len(cards) == 0 && len(grpList) == 0 {
		if lastUnqueryableErr != nil {
			in.confirmedEmpty.Store(false)
			return nil, lastUnqueryableErr
		}
		in.clearCache()
		confirmed := excludedCount > 0 && (noPciCheck || allPCIDevicesExcluded(pciDevs, excludedBDFs))
		in.confirmedEmpty.Store(confirmed)
		return nil, nil
	}

	in.confirmedEmpty.Store(false)
	in.updateDetectedCache(nextDetected, nextMonitored, unqueryableSlots)
	device.SetGroupSlicedDetails(grpList)
	return grpList, nil
}

func (in *kunlunxin) MonitorAccelerator(noPciCheck bool) (_ device.MetricsGroupList, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to monitor kunlunxin devices")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	pciDevs := in.listPCIDevices()
	if !noPciCheck && len(pciDevs) == 0 {
		in.clearCache()
		in.logger.Info("no kunlunxin pci devices found")
		return nil, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("initialize XPUML library", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return nil, cErr
		}
		in.logger.Info("kunlunxin driver api unavailable", "reason", ret)
		return nil, nil
	}

	cnt, ret := in.xpuml.DeviceGetCount()
	if !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("get kunlunxin device count", ret, noPciCheck, len(pciDevs)); cErr != nil {
			in.logger.Error(ret, "failed to get kunlunxin device count")
			return nil, cErr
		}
		in.logger.Info("no kunlunxin devices found", "reason", ret)
		return nil, nil
	}
	if cnt == 0 {
		in.clearCache()
		in.logger.Info("no kunlunxin devices found")
		return nil, nil
	}

	metricsGrp := device.MetricsGroup{
		Manufacturer: Manufacturer,
		Timestamp:    time.Now(),
		Accelerators: make([]device.AcceleratorMetrics, 0, cnt),
	}
	nextMonitored := make(map[int]cachedMetrics, cnt)
	unqueryableSlots := make(map[int]struct{})
	seenUUIDs := make(map[string]struct{}, cnt)
	queriedCount := 0
	var lastUnqueryableErr error

	for i := 0; i < cnt; i++ {
		logger := in.logger.WithValues("index", i)

		dev, ret := in.xpuml.DeviceGetHandleByIndex(i)
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device handle", ret, &lastUnqueryableErr); qErr != nil {
				return nil, qErr
			}
			in.retainCachedMonitored(i, unqueryableSlots, seenUUIDs, &metricsGrp)
			continue
		}

		uuid, ret := dev.GetUUID()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device UUID", ret, &lastUnqueryableErr); qErr != nil {
				return nil, qErr
			}
			in.retainCachedMonitored(i, unqueryableSlots, seenUUIDs, &metricsGrp)
			continue
		}
		uuid = strings.TrimSpace(uuid)

		if pciInfo, pRet := dev.GetPciInfo(); pRet.IsSuccess() {
			bdf := pciInfo.GetBusId()
			if canon, ok := device.NormalizePCIBDF(bdf); ok {
				bdf = canon
			}
			if numVFs, vfErr := in.readSriovNumVFs(bdf); vfErr == nil && numVFs > 0 {
				continue
			}
		}

		memInfo, ret := dev.GetMemoryInfo()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device memory info", ret, &lastUnqueryableErr); qErr != nil {
				return nil, qErr
			}
			in.retainCachedMonitored(i, unqueryableSlots, seenUUIDs, &metricsGrp)
			continue
		}

		utilInfo, ret := dev.GetUtilizationRates()
		if !ret.IsSuccess() {
			if qErr := handleCardQueryError(logger, i, "get device utilization rates", ret, &lastUnqueryableErr); qErr != nil {
				return nil, qErr
			}
			in.retainCachedMonitored(i, unqueryableSlots, seenUUIDs, &metricsGrp)
			continue
		}

		memory := device.ConvertBytesToMiB(memInfo.TotalGlobalMemory)
		if uuid == "" || memory == 0 {
			logger.Info("skipping kunlunxin device metrics with invalid identity",
				"uuid", uuid, "memoryMiB", memory)
			continue
		}
		if _, dup := seenUUIDs[uuid]; dup {
			return nil, fmt.Errorf("duplicate XPUML device UUID %q at enumeration index %d", uuid, i)
		}
		seenUUIDs[uuid] = struct{}{}

		memoryUsage := device.ConvertBytesToMiB(memInfo.UsedGlobalMemory)
		memoryUtilization := device.CalculateUtilization(memoryUsage, memory)

		tempSample := readTemperature(logger, dev)

		var powerUsage uint32
		if power, pRet := dev.GetPowerUsage(); pRet.IsSuccess() && power != valueNotAvailableU32 {
			powerUsage = power / 1_000
		} else if !pRet.IsSuccess() {
			logger.V(3).Error(pRet, "failed to get kunlunxin device power usage")
		}

		unhealthy := queryCardUnhealthy(logger, dev, memInfo, &utilInfo, &tempSample)

		metricsGrp.Accelerators = append(
			metricsGrp.Accelerators,
			device.AcceleratorMetrics{
				ID:                uuid,
				Memory:            memory,
				MemoryUsage:       memoryUsage,
				MemoryUtilization: memoryUtilization,
				CoresUtilization:  clampUtilization(utilInfo.Xpu),
				Temperature:       tempSample.value,
				PowerUsage:        powerUsage,
				Unhealthy:         unhealthy,
			},
		)
		nextMonitored[i] = cachedMetrics{
			id:     uuid,
			memory: memory,
		}
		queriedCount++
	}

	if queriedCount == 0 && len(metricsGrp.Accelerators) == 0 {
		if lastUnqueryableErr != nil {
			return nil, lastUnqueryableErr
		}
		in.clearCache()
		return nil, nil
	}

	in.updateMonitoredCache(nextMonitored, unqueryableSlots)
	return device.MetricsGroupList{metricsGrp}, nil
}

func (in *kunlunxin) getCachedDetected(slot int) (cachedAccelerator, bool) {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	cached, ok := in.cachedDetected[slot]
	if !ok {
		return cachedAccelerator{}, false
	}
	grpCopy := *cached.group.DeepCopy()
	grpCopy.Accelerators = nil
	return cachedAccelerator{
		group: grpCopy,
		accel: *cached.accel.DeepCopy(),
	}, true
}

func (in *kunlunxin) getCachedMonitored(slot int) (cachedMetrics, bool) {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	cached, ok := in.cachedMonitored[slot]
	return cached, ok
}

func (in *kunlunxin) retainCachedDetected(
	slot int,
	id string,
	err error,
	unqueryableSlots map[int]struct{},
	seenUUIDs map[string]struct{},
	grpList *device.DevicesGroupList,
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
	if _, alreadySeen := seenUUIDs[cached.accel.ID]; alreadySeen {
		return
	}
	seenUUIDs[cached.accel.ID] = struct{}{}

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

func (in *kunlunxin) retainCachedMonitored(
	slot int,
	unqueryableSlots map[int]struct{},
	seenUUIDs map[string]struct{},
	metricsGrp *device.MetricsGroup,
) {
	unqueryableSlots[slot] = struct{}{}
	cached, ok := in.getCachedMonitored(slot)
	if !ok {
		return
	}
	if _, alreadySeen := seenUUIDs[cached.id]; alreadySeen {
		return
	}
	seenUUIDs[cached.id] = struct{}{}

	metricsGrp.Accelerators = append(
		metricsGrp.Accelerators,
		device.AcceleratorMetrics{
			ID:        cached.id,
			Memory:    cached.memory,
			Unhealthy: true,
		},
	)
}

func (in *kunlunxin) clearCache() {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	in.cachedDetected = nil
	in.cachedMonitored = nil
}

func (in *kunlunxin) updateDetectedCache(
	nextDetected map[int]cachedAccelerator,
	nextMonitored map[int]cachedMetrics,
	unqueryableSlots map[int]struct{},
) {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	for slot := range unqueryableSlots {
		if _, ok := nextDetected[slot]; !ok {
			if prev, ok := in.cachedDetected[slot]; ok {
				nextDetected[slot] = prev
			}
		}
		if _, ok := nextMonitored[slot]; !ok {
			if prev, ok := in.cachedMonitored[slot]; ok {
				nextMonitored[slot] = prev
			}
		}
	}
	in.cachedDetected = nextDetected
	in.cachedMonitored = nextMonitored
}

func (in *kunlunxin) updateMonitoredCache(
	nextMonitored map[int]cachedMetrics,
	unqueryableSlots map[int]struct{},
) {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	for slot := range unqueryableSlots {
		if _, ok := nextMonitored[slot]; !ok {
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

func pciVendors() []string {
	rawIDs := nodefeature.GetPciVendorIDs(Manufacturer)
	vendors := make([]string, 0, len(rawIDs))
	for _, id := range rawIDs {
		parts := strings.Split(id, "_")
		if v := strings.TrimSpace(parts[len(parts)-1]); v != "" {
			vendors = append(vendors, v)
		}
	}
	return vendors
}

func (in *kunlunxin) listPCIDevices() binding.PCIDevices {
	vendors := pciVendors()
	classPrefixes := nodefeature.GetPciClassPrefixes(Manufacturer)
	if in.getPCIDevices == nil {
		return binding.GetPCIDevices(vendors, classPrefixes)
	}
	return in.getPCIDevices(vendors, classPrefixes)
}

func (in *kunlunxin) ensureInit() xpuml.Return {
	in.initMu.Lock()
	defer in.initMu.Unlock()

	if in.initialized {
		return xpuml.SUCCESS
	}

	ret := in.xpuml.Init()
	if ret.IsSuccess() {
		in.initialized = true
		return xpuml.SUCCESS
	}

	in.logger.Error(ret, "failed to initialize XPUML library")
	return ret
}

// Close releases the native XPUML session owned by this detector when Detector.Close runs.
func (in *kunlunxin) Close() error {
	if ret := in.shutdown(); !ret.IsSuccess() {
		return ret
	}
	return nil
}

func (in *kunlunxin) shutdown() xpuml.Return {
	in.initMu.Lock()
	defer in.initMu.Unlock()

	if !in.initialized {
		return xpuml.SUCCESS
	}
	in.initialized = false
	return in.xpuml.Shutdown()
}

func (in *kunlunxin) readHostFile(path string) ([]byte, error) {
	if in.readFile == nil {
		return os.ReadFile(path)
	}
	return in.readFile(path)
}

func (in *kunlunxin) sysfsRoot() string {
	if in.sysfsPCIDevicesPath == "" {
		return defaultSysfsPCIDevicesPath
	}
	return in.sysfsPCIDevicesPath
}

// readSriovNumVFs reads /sys/bus/pci/devices/<bdf>/sriov_numvfs. A missing file is normal on
// hardware without SR-IOV and returns (0, nil).
func (in *kunlunxin) readSriovNumVFs(bdf string) (int, error) {
	if bdf == "" {
		return 0, nil
	}
	raw, err := in.readHostFile(filepath.Join(in.sysfsRoot(), bdf, "sriov_numvfs"))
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

// verifySysfsMinor cross-checks /sys/bus/pci/devices/<bdf>/kunlun/xpu<minor>/dev when present.
// If the sysfs file is absent, the check is a no-op so hosts with alternate kernel layouts still
// enumerate cleanly.
func (in *kunlunxin) verifySysfsMinor(bdf string, minor uint32) error {
	if bdf == "" {
		return nil
	}
	path := filepath.Join(in.sysfsRoot(), bdf, "kunlun", fmt.Sprintf("xpu%d", minor), "dev")
	raw, err := in.readHostFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read %s: %w", path, err)
	}
	sysfsMinor, ok := parseMajorMinor(string(raw))
	if !ok {
		return fmt.Errorf("invalid major:minor format in %s: %q", path, strings.TrimSpace(string(raw)))
	}
	if sysfsMinor != minor {
		return fmt.Errorf("sysfs %s reports minor %d, expected %d", path, sysfsMinor, minor)
	}
	return nil
}

func parseMajorMinor(raw string) (uint32, bool) {
	trimmed := strings.TrimSpace(raw)
	majorStr, minorStr, ok := strings.Cut(trimmed, ":")
	if !ok || strings.TrimSpace(majorStr) == "" || strings.TrimSpace(minorStr) == "" {
		return 0, false
	}
	if _, err := strconv.ParseUint(strings.TrimSpace(majorStr), 10, 32); err != nil {
		return 0, false
	}
	minor, err := strconv.ParseUint(strings.TrimSpace(minorStr), 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(minor), true
}

func allPCIDevicesExcluded(pciDevs binding.PCIDevices, excludedBDFs sets.Set[string]) bool {
	if len(pciDevs) == 0 {
		return false
	}
	for bdf := range pciDevs {
		if !excludedBDFs.Has(bdf) {
			return false
		}
	}
	return true
}

// normalizeDeviceName trims whitespace and strips any leading "Kunlunxin ", "XPU ", or "XPU-"
// prefixes when a non-empty product name remains so device.NormalizeName resolves cleanly to
// unit-resource presets.
func normalizeDeviceName(raw string) string {
	name := strings.TrimSpace(raw)
	if name == "" {
		return ""
	}
	for {
		trimmed := strings.TrimSpace(leadingVendorPrefix.ReplaceAllString(name, ""))
		if trimmed == "" || trimmed == name {
			break
		}
		name = trimmed
	}
	return name
}

func clampUtilization(v uint32) uint32 {
	if v == valueNotAvailableU32 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func readTemperature(logger klog.Logger, dev xpuml.Device) tempReading {
	temp, ret := dev.GetTemperature(xpuml.TEMPERATURE_XPU)
	if ret.IsSuccess() && temp != valueNotAvailableU32 {
		return tempReading{value: temp, valid: true}
	}
	if !ret.IsSuccess() {
		logger.V(3).Error(ret, "failed to get kunlunxin device temperature")
	}
	return tempReading{}
}

func isUnhealthyState(state xpuml.DeviceState) bool {
	return state == xpuml.DEVICE_STATE_ERROR || state == xpuml.DEVICE_STATE_IN_EXCEPTION
}

// isIdleSensorFault detects the P800 idle sensor-fault signature: zero global memory used,
// zero active compute processes, unreadable temperature sensor, and pinned 100% XPU utilization.
func isIdleSensorFault(
	usedGlobalMemory uint64,
	utilOK bool,
	xpuUtil uint32,
	tempReadable bool,
	procsOK bool,
	procCount int,
) bool {
	return usedGlobalMemory == 0 &&
		utilOK && xpuUtil == 100 &&
		!tempReadable &&
		procsOK && procCount == 0
}

func queryCardUnhealthy(
	logger klog.Logger,
	dev xpuml.Device,
	memInfo xpuml.Memory,
	cachedUtil *xpuml.Utilization,
	cachedTemp *tempReading,
) bool {
	if state, ret := dev.GetState(); ret.IsSuccess() {
		if isUnhealthyState(state) {
			return true
		}
	} else if ret != xpuml.ERROR_NOT_SUPPORTED && !ret.IsAPIUnavailable() {
		logger.V(3).Error(ret, "failed to get kunlunxin device state")
	}

	if ecc, ret := dev.GetTotalEccErrors(xpuml.MEMORY_ERROR_TYPE_UNCORRECTED, xpuml.VOLATILE_ECC); ret.IsSuccess() {
		if ecc > 0 {
			return true
		}
	} else if ret != xpuml.ERROR_NOT_SUPPORTED && ret != xpuml.ERROR_VXPU_ECC_NOT_SUPPORTED && !ret.IsAPIUnavailable() {
		logger.V(3).Error(ret, "failed to get kunlunxin volatile uncorrectable ECC errors")
	}

	// Only evaluate the P800 idle sensor-fault signature when used memory is zero.
	if memInfo.UsedGlobalMemory != 0 {
		return false
	}

	var (
		util   xpuml.Utilization
		utilOK bool
	)
	if cachedUtil != nil {
		util = *cachedUtil
		utilOK = true
	} else if u, uRet := dev.GetUtilizationRates(); uRet.IsSuccess() {
		util = u
		utilOK = true
	}
	if !utilOK || util.Xpu != 100 {
		return false
	}

	var temp tempReading
	if cachedTemp != nil {
		temp = *cachedTemp
	} else {
		temp = readTemperature(logger, dev)
	}
	if temp.valid {
		return false
	}

	procs, pRet := dev.GetComputeRunningProcesses()
	procsOK := pRet.IsSuccess() || pRet == xpuml.ERROR_NOT_FOUND || pRet == xpuml.ERROR_NO_DATA
	return isIdleSensorFault(memInfo.UsedGlobalMemory, utilOK, util.Xpu, temp.valid, procsOK, len(procs))
}

// classifyInitOrCountError distinguishes an absent driver or library on a node without detected PCI
// devices from an operational failure that must fail the pass.
func classifyInitOrCountError(op string, ret xpuml.Return, noPciCheck bool, pciDevCount int) error {
	if ret.IsSuccess() {
		return nil
	}
	if ret.IsAPIUnavailable() && (noPciCheck || pciDevCount == 0) {
		return nil
	}
	return fmt.Errorf("failed to %s: %w", op, ret)
}

func isUnqueryableDeviceError(ret xpuml.Return) bool {
	switch ret {
	case xpuml.ERROR_XPU_IS_LOST,
		xpuml.ERROR_RESET_REQUIRED,
		xpuml.ERROR_TIMEOUT,
		xpuml.ERROR_IRQ_ISSUE,
		xpuml.ERROR_CORRUPTED_INFOROM,
		xpuml.ERROR_IN_USE,
		xpuml.ERROR_OPERATING_SYSTEM,
		xpuml.ERROR_UNKNOWN:
		return true
	default:
		return false
	}
}

func handleCardQueryError(
	logger klog.Logger, index int, op string, ret xpuml.Return, lastUnqueryableErr *error,
) error {
	err := fmt.Errorf("failed to %s at index %d: %w", op, index, ret)
	if isUnqueryableDeviceError(ret) {
		logger.Error(ret, "skipping unqueryable kunlunxin device", "operation", op)
		*lastUnqueryableErr = err
		return nil
	}
	logger.Error(ret, "failed to "+op)
	return err
}
