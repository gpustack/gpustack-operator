// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package denglin

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/dlml"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

const Manufacturer = nodefeature.ManufacturerDenglin

var (
	_PciVendor string

	// trailingNumericSuffix matches a trailing "-<digits>" chip index suffix such as
	// "-0" through "-3" in "KS38 QUAD-0" .. "KS38 QUAD-3".
	trailingNumericSuffix = regexp.MustCompile(`-[0-9]+$`)

	// trailingMultiChipBoardSuffix matches a trailing multi-chip carrier board token such as
	// " QUAD" or " DUAL" so all chips on a multi-chip board share the common model name.
	trailingMultiChipBoardSuffix = regexp.MustCompile(`(?i)\s+(?:DUAL|QUAD)$`)
)

func init() {
	pciID := nodefeature.GetPciVendorID(Manufacturer)
	p := strings.Split(pciID, "_")
	_PciVendor = p[len(p)-1]
}

type cachedAccelerator struct {
	group device.DevicesGroup
	accel device.Accelerator
}

type cachedMetrics struct {
	id     string
	memory uint64
}

type denglin struct {
	reportCardFault device.CardFaultReporter
	initMu          sync.Mutex
	initialized     bool
	cacheMu         sync.Mutex
	cachedDetected  map[int]cachedAccelerator
	cachedMonitored map[int]cachedMetrics
	dlml            *dlml.DLML
	logger          klog.Logger
	getPCIDevices   func(vendors, classPrefixes []string) binding.PCIDevices
}

// New creates a new Denglin detector backed by libdlml.so.
func New(opts device.DetectorOptions) device.Detector {
	logger := opts.Logger.WithName(Manufacturer)
	return &denglin{
		reportCardFault: opts.ReportCardFault,
		dlml:            dlml.New(binding.WithLogger(logger)),
		logger:          logger,
		getPCIDevices:   binding.GetPCIDevices,
	}
}

// Name implements device.Detector.
func (in *denglin) Name() string {
	return Manufacturer
}

type detectedCard struct {
	slot   int
	bdf    string
	name   string
	uuid   string
	memory uint64
	minor  uint32
	pciDev binding.PCIDevice
}

type unqueryableFault struct {
	slot int
	id   string
	err  error
}

func (in *denglin) DetectAccelerator(noPciCheck bool) (_ device.DevicesGroupList, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect denglin devices")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	pciDevs := in.listPCIDevices()
	if !noPciCheck && len(pciDevs) == 0 {
		in.clearCache()
		in.logger.Info("no denglin pci devices found")
		return nil, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if ret.IsAPIUnavailable() {
			in.logger.Info("denglin driver api unavailable", "reason", ret)
			return nil, nil
		}
		return nil, fmt.Errorf("failed to initialize DLML library: %w", ret)
	}

	cnt, ret := in.dlml.DeviceGetCount()
	if !ret.IsSuccess() {
		if ret.IsAPIUnavailable() {
			in.logger.Info("no denglin devices found", "reason", ret)
			return nil, nil
		}
		in.logger.Error(ret, "failed to get denglin device count")
		return nil, fmt.Errorf("failed to get denglin device count: %w", ret)
	}
	if cnt == 0 {
		in.clearCache()
		in.logger.Info("no denglin devices found")
		return nil, nil
	}

	drVer, _ := in.dlml.SystemGetDriverVersion()

	cards := make([]detectedCard, 0, cnt)
	seenUUIDs := make(map[string]struct{}, cnt)
	seenMinors := make(map[uint32]struct{}, cnt)
	unqueryableFaults := make([]unqueryableFault, 0)
	var lastUnqueryableErr error

	for i := 0; i < cnt; i++ {
		logger := in.logger.WithValues("index", i)

		dev, ret := in.dlml.DeviceGetHandleByIndex(i)
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device handle", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, err: lastUnqueryableErr})
			continue
		}

		uuid, ret := dev.GetUUID()
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device UUID", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, err: lastUnqueryableErr})
			continue
		}
		uuid = strings.TrimSpace(uuid)

		rawName, ret := dev.GetName()
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device name", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, id: uuid, err: lastUnqueryableErr})
			continue
		}
		name := normalizeDeviceName(rawName)

		pciInfo, ret := dev.GetPciInfo()
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device PCI info", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, id: uuid, err: lastUnqueryableErr})
			continue
		}
		pciBusID := pciInfo.GetBusId()

		memInfo, ret := dev.GetMemoryInfo()
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device memory info", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, id: uuid, err: lastUnqueryableErr})
			continue
		}
		memory := device.ConvertBytesToMiB(memInfo.Total)

		if name == "" || uuid == "" || memory == 0 {
			logger.Info("skipping denglin device with invalid identity",
				"name", name, "uuid", uuid, "memoryMiB", memory)
			continue
		}

		minor, ret := dev.GetMinorNumber()
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device minor number", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, id: uuid, err: lastUnqueryableErr})
			continue
		}

		pciDev, matchedSysfs := pciDevs[pciBusID]
		if !noPciCheck && !matchedSysfs {
			logger.Info("skipping denglin device without matching sysfs pci entry",
				"uuid", uuid, "bdf", pciBusID)
			continue
		}

		if _, dup := seenUUIDs[uuid]; dup {
			return nil, fmt.Errorf("duplicate DLML device UUID %q at enumeration index %d", uuid, i)
		}
		if _, dup := seenMinors[minor]; dup {
			return nil, fmt.Errorf("duplicate DLML physical minor %d at enumeration index %d", minor, i)
		}
		seenUUIDs[uuid] = struct{}{}
		seenMinors[minor] = struct{}{}

		cards = append(cards, detectedCard{
			slot:   i,
			bdf:    pciBusID,
			name:   name,
			uuid:   uuid,
			memory: memory,
			minor:  minor,
			pciDev: pciDev,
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
				Unhealthy: false,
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

	if len(cards) == 0 {
		if lastUnqueryableErr != nil {
			return nil, lastUnqueryableErr
		}
		in.clearCache()
		return nil, nil
	}

	in.updateDetectedCache(nextDetected, nextMonitored, unqueryableSlots)
	device.SetGroupSlicedDetails(grpList)
	return grpList, nil
}

func (in *denglin) MonitorAccelerator(noPciCheck bool) (_ device.MetricsGroupList, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to monitor denglin devices")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	pciDevs := in.listPCIDevices()
	if !noPciCheck && len(pciDevs) == 0 {
		in.clearCache()
		in.logger.Info("no denglin pci devices found")
		return nil, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if ret.IsAPIUnavailable() {
			in.logger.Info("denglin driver api unavailable", "reason", ret)
			return nil, nil
		}
		return nil, fmt.Errorf("failed to initialize DLML library: %w", ret)
	}

	cnt, ret := in.dlml.DeviceGetCount()
	if !ret.IsSuccess() {
		if ret.IsAPIUnavailable() {
			in.logger.Info("no denglin devices found", "reason", ret)
			return nil, nil
		}
		in.logger.Error(ret, "failed to get denglin device count")
		return nil, fmt.Errorf("failed to get denglin device count: %w", ret)
	}
	if cnt == 0 {
		in.clearCache()
		in.logger.Info("no denglin devices found")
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

		dev, ret := in.dlml.DeviceGetHandleByIndex(i)
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device handle", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			in.retainCachedMonitored(i, unqueryableSlots, seenUUIDs, &metricsGrp)
			continue
		}

		uuid, ret := dev.GetUUID()
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device UUID", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			in.retainCachedMonitored(i, unqueryableSlots, seenUUIDs, &metricsGrp)
			continue
		}
		uuid = strings.TrimSpace(uuid)

		memInfo, ret := dev.GetMemoryInfo()
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device memory info", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			in.retainCachedMonitored(i, unqueryableSlots, seenUUIDs, &metricsGrp)
			continue
		}

		utilInfo, ret := dev.GetUtilizationRates()
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device utilization rates", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			in.retainCachedMonitored(i, unqueryableSlots, seenUUIDs, &metricsGrp)
			continue
		}

		memory := device.ConvertBytesToMiB(memInfo.Total)
		if uuid == "" || memory == 0 {
			logger.Info("skipping denglin device metrics with invalid identity",
				"uuid", uuid, "memoryMiB", memory)
			continue
		}
		if _, dup := seenUUIDs[uuid]; dup {
			return nil, fmt.Errorf("duplicate DLML device UUID %q at enumeration index %d", uuid, i)
		}
		seenUUIDs[uuid] = struct{}{}

		memoryUsage := device.ConvertBytesToMiB(memInfo.Used)
		memoryUtilization := device.CalculateUtilization(memoryUsage, memory)

		var temperature uint32
		if temp, tRet := dev.GetTemperature(); tRet.IsSuccess() {
			temperature = temp
		} else {
			logger.V(3).Error(tRet, "failed to get denglin device temperature")
		}

		var powerUsage uint32
		if power, pRet := dev.GetPowerUsage(); pRet.IsSuccess() {
			powerUsage = power / 1_000
		} else {
			logger.V(3).Error(pRet, "failed to get denglin device power usage")
		}

		metricsGrp.Accelerators = append(
			metricsGrp.Accelerators,
			device.AcceleratorMetrics{
				ID:                uuid,
				Memory:            memory,
				MemoryUsage:       memoryUsage,
				MemoryUtilization: memoryUtilization,
				CoresUtilization:  utilInfo.Gpu,
				Temperature:       temperature,
				PowerUsage:        powerUsage,
				Unhealthy:         false,
			},
		)
		nextMonitored[i] = cachedMetrics{
			id:     uuid,
			memory: memory,
		}
		queriedCount++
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

func (in *denglin) getCachedDetected(slot int) (cachedAccelerator, bool) {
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

func (in *denglin) getCachedMonitored(slot int) (cachedMetrics, bool) {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	cached, ok := in.cachedMonitored[slot]
	return cached, ok
}

func (in *denglin) retainCachedDetected(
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

func (in *denglin) retainCachedMonitored(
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

func (in *denglin) clearCache() {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	in.cachedDetected = nil
	in.cachedMonitored = nil
}

func (in *denglin) updateDetectedCache(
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

func (in *denglin) updateMonitoredCache(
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

func (in *denglin) listPCIDevices() binding.PCIDevices {
	if in.getPCIDevices == nil {
		return binding.GetPCIDevices([]string{_PciVendor}, nil)
	}
	return in.getPCIDevices([]string{_PciVendor}, nil)
}

func (in *denglin) ensureInit() dlml.Return {
	in.initMu.Lock()
	defer in.initMu.Unlock()

	if in.initialized {
		return dlml.SUCCESS
	}

	ret := in.dlml.Init()
	if ret.IsSuccess() || ret == dlml.ERROR_ALREADY_INITIALIZED {
		in.initialized = true
		return dlml.SUCCESS
	}

	in.logger.Error(ret, "failed to initialize DLML library")
	return ret
}

// normalizeDeviceName trims whitespace, strips a trailing "-<digits>" chip index suffix, and
// strips a trailing multi-chip board token ("DUAL" or "QUAD") when a non-empty model prefix
// remains, so chips on a quad-chip board ("KS38 QUAD-0".."KS38 QUAD-3") share one "KS38" group.
func normalizeDeviceName(raw string) string {
	name := strings.TrimSpace(raw)
	if name == "" {
		return ""
	}
	if trimmed := strings.TrimSpace(trailingNumericSuffix.ReplaceAllString(name, "")); trimmed != "" {
		name = trimmed
	}
	if trimmed := strings.TrimSpace(trailingMultiChipBoardSuffix.ReplaceAllString(name, "")); trimmed != "" {
		name = trimmed
	}
	return name
}

func isUnqueryableDeviceError(ret dlml.Return) bool {
	switch ret {
	case dlml.ERROR_GPU_IS_LOST,
		dlml.ERROR_UNKNOWN,
		dlml.ERROR_RESET_REQUIRED,
		dlml.ERROR_INSUFFICIENT_POWER,
		dlml.ERROR_IRQ_ISSUE:
		return true
	default:
		return false
	}
}

func handleCardQueryError(
	logger klog.Logger, index int, op string, ret dlml.Return, lastUnqueryableErr *error,
) error {
	err := fmt.Errorf("failed to %s at index %d: %w", op, index, ret)
	if isUnqueryableDeviceError(ret) {
		logger.Error(ret, "skipping unqueryable denglin device", "operation", op)
		*lastUnqueryableErr = err
		return nil
	}
	logger.Error(ret, "failed to "+op)
	return err
}
