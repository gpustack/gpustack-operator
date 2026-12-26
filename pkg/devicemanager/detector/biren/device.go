// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package biren

import (
	"cmp"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/brml"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

const Manufacturer = nodefeature.ManufacturerBiren

var (
	// leadingVendorPrefix strips leading "Birentech " or "Biren " brand prefixes before
	// device.NormalizeName runs, because NormalizeName strips the manufacturer prefix without a
	// word-boundary check and would otherwise turn "Birentech BR104" into "tech-br104".
	leadingVendorPrefix = regexp.MustCompile(`(?i)^(?:birentech|biren)[\s_-]+`)

	_ device.Detector = (*biren)(nil)
	_ io.Closer       = (*biren)(nil)
)

type cachedAccelerator struct {
	group device.DevicesGroup
	accel device.Accelerator
}

type cachedMetrics struct {
	id     string
	memory uint64
}

type biren struct {
	reportCardFault device.CardFaultReporter
	initMu          sync.Mutex
	initialized     bool
	cacheMu         sync.Mutex
	cachedDetected  map[int]cachedAccelerator
	cachedMonitored map[int]cachedMetrics
	brml            *brml.BRML
	logger          klog.Logger
	getPCIDevices   func(vendors, classPrefixes []string) binding.PCIDevices
}

// New creates a new Biren detector backed by libbiren-ml.so.1.
func New(opts device.DetectorOptions) device.Detector {
	logger := opts.Logger.WithName(Manufacturer)
	return &biren{
		reportCardFault: opts.ReportCardFault,
		brml:            brml.New(binding.WithLogger(logger)),
		logger:          logger,
		getPCIDevices:   binding.GetPCIDevices,
	}
}

// Name implements device.Detector.
func (in *biren) Name() string {
	return Manufacturer
}

type detectedCard struct {
	slot      int
	bdf       string
	name      string
	uuid      string
	memory    uint64
	nodeID    uint32
	unhealthy bool
	pciDev    binding.PCIDevice
}

type unqueryableFault struct {
	slot int
	id   string
	err  error
}

func (in *biren) DetectAccelerator(noPciCheck bool) (_ device.DevicesGroupList, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect biren devices")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	pciDevs := in.listPCIDevices()
	if !noPciCheck && len(pciDevs) == 0 {
		in.clearCache()
		in.logger.Info("no biren pci devices found")
		return nil, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("initialize BRML library", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return nil, cErr
		}
		in.logger.Info("biren driver api unavailable", "reason", ret)
		return nil, nil
	}

	cnt, ret := in.brml.DeviceGetCount()
	if !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("get biren device count", ret, noPciCheck, len(pciDevs)); cErr != nil {
			in.logger.Error(ret, "failed to get biren device count")
			return nil, cErr
		}
		in.logger.Info("no biren devices found", "reason", ret)
		return nil, nil
	}
	if cnt == 0 {
		in.clearCache()
		in.logger.Info("no biren devices found")
		return nil, nil
	}

	drVer, _ := in.brml.SystemGetDriverVersion()

	cards := make([]detectedCard, 0, cnt)
	seenUUIDs := make(map[string]struct{}, cnt)
	seenNodeIDs := make(map[uint32]struct{}, cnt)
	unqueryableFaults := make([]unqueryableFault, 0)
	var lastUnqueryableErr error

	for i := 0; i < cnt; i++ {
		logger := in.logger.WithValues("index", i)

		dev, ret := in.brml.DeviceGetHandleByIndex(i)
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

		gpuInfo, ret := dev.GetGpuInfo()
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device GPU info", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, id: uuid, err: lastUnqueryableErr})
			continue
		}
		name := normalizeDeviceName(gpuInfo.GetName())

		pciInfo, ret := dev.GetPciInfo()
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device PCI info", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, id: uuid, err: lastUnqueryableErr})
			continue
		}
		pciBusID := pciInfo.GetBusId()
		if canon, ok := device.NormalizePCIBDF(pciBusID); ok {
			pciBusID = canon
		}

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
			logger.Info("skipping biren device with invalid identity",
				"name", name, "uuid", uuid, "memoryMiB", memory)
			continue
		}

		nodeID, ret := dev.GetNodeId()
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device node ID", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, id: uuid, err: lastUnqueryableErr})
			continue
		}

		pciDev, matchedSysfs := pciDevs[pciBusID]
		if !noPciCheck && !matchedSysfs {
			logger.Info("skipping biren device without matching sysfs pci entry",
				"uuid", uuid, "bdf", pciBusID)
			continue
		}

		if _, dup := seenUUIDs[uuid]; dup {
			return nil, fmt.Errorf("duplicate BRML device UUID %q at enumeration index %d", uuid, i)
		}
		if _, dup := seenNodeIDs[nodeID]; dup {
			return nil, fmt.Errorf("duplicate BRML physical node ID %d at enumeration index %d", nodeID, i)
		}
		seenUUIDs[uuid] = struct{}{}
		seenNodeIDs[nodeID] = struct{}{}

		unhealthy := queryUnhealthy(logger, dev)

		cards = append(cards, detectedCard{
			slot:      i,
			bdf:       pciBusID,
			name:      name,
			uuid:      uuid,
			memory:    memory,
			nodeID:    nodeID,
			unhealthy: unhealthy,
			pciDev:    pciDev,
		})
	}

	slices.SortFunc(cards, func(a, b detectedCard) int {
		if c := cmp.Compare(a.bdf, b.bdf); c != 0 {
			return c
		}
		if c := cmp.Compare(a.nodeID, b.nodeID); c != 0 {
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
			PhysicalIndexes: []uint32{card.nodeID},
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
			return nil, lastUnqueryableErr
		}
		in.clearCache()
		return nil, nil
	}

	in.updateDetectedCache(nextDetected, nextMonitored, unqueryableSlots)
	device.SetGroupSlicedDetails(grpList)
	return grpList, nil
}

func (in *biren) MonitorAccelerator(noPciCheck bool) (_ device.MetricsGroupList, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to monitor biren devices")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	pciDevs := in.listPCIDevices()
	if !noPciCheck && len(pciDevs) == 0 {
		in.clearCache()
		in.logger.Info("no biren pci devices found")
		return nil, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("initialize BRML library", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return nil, cErr
		}
		in.logger.Info("biren driver api unavailable", "reason", ret)
		return nil, nil
	}

	cnt, ret := in.brml.DeviceGetCount()
	if !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("get biren device count", ret, noPciCheck, len(pciDevs)); cErr != nil {
			in.logger.Error(ret, "failed to get biren device count")
			return nil, cErr
		}
		in.logger.Info("no biren devices found", "reason", ret)
		return nil, nil
	}
	if cnt == 0 {
		in.clearCache()
		in.logger.Info("no biren devices found")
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

		dev, ret := in.brml.DeviceGetHandleByIndex(i)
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
			logger.Info("skipping biren device metrics with invalid identity",
				"uuid", uuid, "memoryMiB", memory)
			continue
		}
		if _, dup := seenUUIDs[uuid]; dup {
			return nil, fmt.Errorf("duplicate BRML device UUID %q at enumeration index %d", uuid, i)
		}
		seenUUIDs[uuid] = struct{}{}

		memoryUsage := device.ConvertBytesToMiB(memInfo.Used)
		memoryUtilization := device.CalculateUtilization(memoryUsage, memory)

		var temperature uint32
		if temp, tRet := dev.GetTemperature(brml.TEMPERATURE_GPU); tRet.IsSuccess() {
			temperature = temp
		} else {
			logger.V(3).Error(tRet, "failed to get biren device temperature")
		}

		var powerUsage uint32
		if power, pRet := dev.GetPowerUsage(); pRet.IsSuccess() {
			powerUsage = power / 1_000
		} else {
			logger.V(3).Error(pRet, "failed to get biren device power usage")
		}

		unhealthy := queryUnhealthy(logger, dev)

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

func (in *biren) getCachedDetected(slot int) (cachedAccelerator, bool) {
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

func (in *biren) getCachedMonitored(slot int) (cachedMetrics, bool) {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	cached, ok := in.cachedMonitored[slot]
	return cached, ok
}

func (in *biren) retainCachedDetected(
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

func (in *biren) retainCachedMonitored(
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

func (in *biren) clearCache() {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	in.cachedDetected = nil
	in.cachedMonitored = nil
}

func (in *biren) updateDetectedCache(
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

func (in *biren) updateMonitoredCache(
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

func (in *biren) listPCIDevices() binding.PCIDevices {
	vendors := pciVendors()
	classPrefixes := nodefeature.GetPciClassPrefixes(Manufacturer)
	if in.getPCIDevices == nil {
		return binding.GetPCIDevices(vendors, classPrefixes)
	}
	return in.getPCIDevices(vendors, classPrefixes)
}

func (in *biren) ensureInit() brml.Return {
	in.initMu.Lock()
	defer in.initMu.Unlock()

	if in.initialized {
		return brml.SUCCESS
	}

	ret := in.brml.Init()
	if ret.IsSuccess() {
		in.initialized = true
		return brml.SUCCESS
	}

	in.logger.Error(ret, "failed to initialize BRML library")
	return ret
}

// Close releases the BRML session owned by this detector when Detector.Close runs.
func (in *biren) Close() error {
	if ret := in.shutdown(); !ret.IsSuccess() {
		return ret
	}
	return nil
}

func (in *biren) shutdown() brml.Return {
	in.initMu.Lock()
	defer in.initMu.Unlock()

	if !in.initialized {
		return brml.SUCCESS
	}
	in.initialized = false
	return in.brml.Shutdown()
}

// normalizeDeviceName trims whitespace and strips any leading "Birentech " or "Biren " brand
// prefix when a non-empty model name remains, so device.NormalizeName produces "br104" instead
// of truncating "Birentech BR104" to "tech-br104".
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

func isUnhealthyStatus(status brml.GpuHealthStatus) bool {
	switch status {
	case brml.HEALTH_STATUS_CRITICAL_WARNING, brml.HEALTH_STATUS_ERROR:
		return true
	default:
		return false
	}
}

func queryUnhealthy(logger klog.Logger, dev brml.Device) bool {
	status, ret := dev.GetHealthStatus()
	if !ret.IsSuccess() {
		logger.V(3).Error(ret, "failed to get biren device health status")
		return false
	}
	return isUnhealthyStatus(status)
}

// classifyInitOrCountError distinguishes an absent driver or library on a node without detected PCI
// devices from an operational failure that must fail the pass.
func classifyInitOrCountError(op string, ret brml.Return, noPciCheck bool, pciDevCount int) error {
	if ret.IsSuccess() {
		return nil
	}
	if ret.IsAPIUnavailable() && (noPciCheck || pciDevCount == 0) {
		return nil
	}
	return fmt.Errorf("failed to %s: %w", op, ret)
}

func isUnqueryableDeviceError(ret brml.Return) bool {
	switch ret {
	case brml.ERROR_TIMEOUT,
		brml.ERROR_FILE_ERROR,
		brml.ERROR_INTERRUPT,
		brml.ERROR_BUSY,
		brml.ERROR_IN_USE,
		brml.ERROR_UNKNOWN:
		return true
	default:
		return false
	}
}

func handleCardQueryError(
	logger klog.Logger, index int, op string, ret brml.Return, lastUnqueryableErr *error,
) error {
	err := fmt.Errorf("failed to %s at index %d: %w", op, index, ret)
	if isUnqueryableDeviceError(ret) {
		logger.Error(ret, "skipping unqueryable biren device", "operation", op)
		*lastUnqueryableErr = err
		return nil
	}
	logger.Error(ret, "failed to "+op)
	return err
}
