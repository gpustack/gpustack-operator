// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package enflame

import (
	"cmp"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/efml"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

const (
	Manufacturer = nodefeature.ManufacturerEnflame

	defaultDriverAccessPoint = "/sys/bus/pci/devices/"
	uuidPrefix               = "GCU-"
)

var (
	// leadingVendorPrefix strips leading "Enflame " brand prefixes before device.NormalizeName
	// runs so product names match unit-resource presets cleanly.
	leadingVendorPrefix = regexp.MustCompile(`(?i)^enflame[\s_-]+`)

	_ device.Detector = (*enflame)(nil)
	_ io.Closer       = (*enflame)(nil)
)

type cachedAccelerator struct {
	group device.DevicesGroup
	accel device.Accelerator
}

type cachedMetrics struct {
	id     string
	memory uint64
}

type enflame struct {
	reportCardFault   device.CardFaultReporter
	initMu            sync.Mutex
	initialized       bool
	cacheMu           sync.Mutex
	cachedDetected    map[int]cachedAccelerator
	cachedMonitored   map[int]cachedMetrics
	healthWarnOnce    sync.Once
	efml              *efml.EFML
	logger            klog.Logger
	getPCIDevices     func(vendors, classPrefixes []string) binding.PCIDevices
	readSysfsDevEntry func(path string) ([]byte, error)
}

// New creates a new Enflame detector backed by libefml.so.
func New(opts device.DetectorOptions) device.Detector {
	logger := opts.Logger.WithName(Manufacturer)
	return &enflame{
		reportCardFault:   opts.ReportCardFault,
		efml:              efml.New(binding.WithLogger(logger)),
		logger:            logger,
		getPCIDevices:     binding.GetPCIDevices,
		readSysfsDevEntry: os.ReadFile,
	}
}

// Name implements device.Detector.
func (in *enflame) Name() string {
	return Manufacturer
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

func (in *enflame) DetectAccelerator(noPciCheck bool) (_ device.DevicesGroupList, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect enflame devices")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	pciDevs := in.listPCIDevices()
	if !noPciCheck && len(pciDevs) == 0 {
		in.clearCache()
		in.logger.Info("no enflame pci devices found")
		return nil, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("initialize EFML library", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return nil, cErr
		}
		in.logger.Info("enflame driver api unavailable", "reason", ret)
		return nil, nil
	}

	cnt, ret := in.efml.GetDevCount()
	if !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("get enflame device count", ret, noPciCheck, len(pciDevs)); cErr != nil {
			in.logger.Error(ret, "failed to get enflame device count")
			return nil, cErr
		}
		in.logger.Info("no enflame devices found", "reason", ret)
		return nil, nil
	}
	if cnt == 0 {
		in.clearCache()
		in.logger.Info("no enflame devices found")
		return nil, nil
	}

	drVer, _ := in.efml.GetDriverVer()
	driverAP := in.driverAccessPoint()

	cards := make([]detectedCard, 0, cnt)
	seenUUIDs := make(map[string]struct{}, cnt)
	seenMinors := make(map[uint32]struct{}, cnt)
	unqueryableFaults := make([]unqueryableFault, 0)
	var lastUnqueryableErr error

	for i := 0; i < cnt; i++ {
		devIdx := uint32(i)
		logger := in.logger.WithValues("index", i)

		info, ret := in.efml.GetDevInfo(devIdx)
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device info", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, err: lastUnqueryableErr})
			continue
		}

		uuidRaw, ret := in.efml.GetDevUuid(devIdx)
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device UUID", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, err: lastUnqueryableErr})
			continue
		}
		uuid := normalizeUUID(uuidRaw)

		name, ret := in.queryDeviceName(devIdx, info)
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device SKU", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, id: uuid, err: lastUnqueryableErr})
			continue
		}

		pciBusID := info.GetBusId()
		if canon, ok := device.NormalizePCIBDF(pciBusID); ok {
			pciBusID = canon
		}

		memInfo, ret := in.efml.GetDevMemInfo(devIdx)
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device memory info", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, id: uuid, err: lastUnqueryableErr})
			continue
		}
		memory := device.ConvertBytesToMiB(memInfo.Total_size)

		if name == "" || uuid == "" || memory == 0 {
			logger.Info("skipping enflame device with invalid identity",
				"name", name, "uuid", uuid, "memoryMiB", memory)
			continue
		}

		logicID := info.Logic_id
		if id, idRet := in.efml.GetDevLogicId(devIdx); idRet.IsSuccess() {
			logicID = id
		}
		minor, minorErr := in.resolvePhysicalMinor(driverAP, pciBusID, logicID)
		if minorErr != nil {
			logger.Error(minorErr, "failed to resolve enflame physical minor",
				"index", i, "uuid", uuid, "bdf", pciBusID, "logicID", logicID)
			lastUnqueryableErr = minorErr
			unqueryableFaults = append(unqueryableFaults, unqueryableFault{slot: i, id: uuid, err: minorErr})
			continue
		}

		pciDev, matchedSysfs := pciDevs[pciBusID]
		if !noPciCheck && !matchedSysfs {
			logger.Info("skipping enflame device without matching sysfs pci entry",
				"uuid", uuid, "bdf", pciBusID)
			continue
		}

		if _, dup := seenUUIDs[uuid]; dup {
			return nil, fmt.Errorf("duplicate EFML device UUID %q at enumeration index %d", uuid, i)
		}
		if _, dup := seenMinors[minor]; dup {
			return nil, fmt.Errorf("duplicate EFML physical minor %d at enumeration index %d", minor, i)
		}
		seenUUIDs[uuid] = struct{}{}
		seenMinors[minor] = struct{}{}

		unhealthy := in.queryUnhealthy(logger, devIdx)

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
			return nil, lastUnqueryableErr
		}
		in.clearCache()
		return nil, nil
	}

	in.updateDetectedCache(nextDetected, nextMonitored, unqueryableSlots)
	device.SetGroupSlicedDetails(grpList)
	return grpList, nil
}

func (in *enflame) MonitorAccelerator(noPciCheck bool) (_ device.MetricsGroupList, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to monitor enflame devices")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	pciDevs := in.listPCIDevices()
	if !noPciCheck && len(pciDevs) == 0 {
		in.clearCache()
		in.logger.Info("no enflame pci devices found")
		return nil, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("initialize EFML library", ret, noPciCheck, len(pciDevs)); cErr != nil {
			return nil, cErr
		}
		in.logger.Info("enflame driver api unavailable", "reason", ret)
		return nil, nil
	}

	cnt, ret := in.efml.GetDevCount()
	if !ret.IsSuccess() {
		if cErr := classifyInitOrCountError("get enflame device count", ret, noPciCheck, len(pciDevs)); cErr != nil {
			in.logger.Error(ret, "failed to get enflame device count")
			return nil, cErr
		}
		in.logger.Info("no enflame devices found", "reason", ret)
		return nil, nil
	}
	if cnt == 0 {
		in.clearCache()
		in.logger.Info("no enflame devices found")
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
		devIdx := uint32(i)
		logger := in.logger.WithValues("index", i)

		uuidRaw, ret := in.efml.GetDevUuid(devIdx)
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device UUID", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			in.retainCachedMonitored(i, unqueryableSlots, seenUUIDs, &metricsGrp)
			continue
		}
		uuid := normalizeUUID(uuidRaw)

		memInfo, ret := in.efml.GetDevMemInfo(devIdx)
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device memory info", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			in.retainCachedMonitored(i, unqueryableSlots, seenUUIDs, &metricsGrp)
			continue
		}

		dtuUsage, ret := in.efml.GetDevDtuUsage(devIdx)
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, i, "get device DTU utilization", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			in.retainCachedMonitored(i, unqueryableSlots, seenUUIDs, &metricsGrp)
			continue
		}

		memory := device.ConvertBytesToMiB(memInfo.Total_size)
		if uuid == "" || memory == 0 {
			logger.Info("skipping enflame device metrics with invalid identity",
				"uuid", uuid, "memoryMiB", memory)
			continue
		}
		if _, dup := seenUUIDs[uuid]; dup {
			return nil, fmt.Errorf("duplicate EFML device UUID %q at enumeration index %d", uuid, i)
		}
		seenUUIDs[uuid] = struct{}{}

		// Per efml.h, DevMemInfo.Total_size is in bytes while DevMemInfo.Used is already in MiB.
		memoryUsage := uint64(memInfo.Used)
		memoryUtilization := device.CalculateUtilization(memoryUsage, memory)

		var temperature uint32
		if thermal, tRet := in.efml.GetDevTempV2(devIdx); tRet.IsSuccess() {
			temperature = roundNonNegativeFloat32(thermal.Asic_temp)
		} else {
			logger.V(3).Error(tRet, "failed to get enflame device temperature")
		}

		var powerUsage uint32
		if power, pRet := in.efml.GetDevPowerInfo(devIdx); pRet.IsSuccess() {
			// Per efml.h, Cur_pwr_consumption is already in Watts.
			powerUsage = roundNonNegativeFloat32(power.Cur_pwr_consumption)
		} else {
			logger.V(3).Error(pRet, "failed to get enflame device power usage")
		}

		unhealthy := in.queryUnhealthy(logger, devIdx)

		metricsGrp.Accelerators = append(
			metricsGrp.Accelerators,
			device.AcceleratorMetrics{
				ID:                uuid,
				Memory:            memory,
				MemoryUsage:       memoryUsage,
				MemoryUtilization: memoryUtilization,
				CoresUtilization:  roundUtilizationPercent(dtuUsage),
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

func (in *enflame) getCachedDetected(slot int) (cachedAccelerator, bool) {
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

func (in *enflame) getCachedMonitored(slot int) (cachedMetrics, bool) {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	cached, ok := in.cachedMonitored[slot]
	return cached, ok
}

func (in *enflame) retainCachedDetected(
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

func (in *enflame) retainCachedMonitored(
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

func (in *enflame) clearCache() {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	in.cachedDetected = nil
	in.cachedMonitored = nil
}

func (in *enflame) updateDetectedCache(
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

func (in *enflame) updateMonitoredCache(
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

func (in *enflame) listPCIDevices() binding.PCIDevices {
	vendors := pciVendors()
	classPrefixes := nodefeature.GetPciClassPrefixes(Manufacturer)
	if in.getPCIDevices == nil {
		return binding.GetPCIDevices(vendors, classPrefixes)
	}
	return in.getPCIDevices(vendors, classPrefixes)
}

func (in *enflame) ensureInit() efml.Return {
	in.initMu.Lock()
	defer in.initMu.Unlock()

	if in.initialized {
		return efml.SUCCESS
	}

	ret := in.efml.Init(false)
	if ret.IsSuccess() {
		in.initialized = true
		return efml.SUCCESS
	}

	in.logger.Error(ret, "failed to initialize EFML library")
	return ret
}

// Close releases the native EFML session owned by this detector when Detector.Close runs.
func (in *enflame) Close() error {
	if ret := in.shutdown(); !ret.IsSuccess() {
		return ret
	}
	return nil
}

// shutdown releases the native EFML session owned by this detector.
// Only detector lifecycle code calls Shutdown; preflight probes must never invoke it.
func (in *enflame) shutdown() efml.Return {
	in.initMu.Lock()
	defer in.initMu.Unlock()

	if !in.initialized {
		return efml.SUCCESS
	}
	in.initialized = false
	return in.efml.Shutdown()
}

func (in *enflame) driverAccessPoint() string {
	ap, ret := in.efml.GetDriverAccessPoint()
	if ret.IsSuccess() {
		if trimmed := strings.TrimSpace(ap); trimmed != "" {
			return trimmed
		}
	}
	return defaultDriverAccessPoint
}

func (in *enflame) queryDeviceName(devIdx uint32, info efml.DeviceInfo) (string, efml.Return) {
	sku, ret := in.efml.GetDevSKU(devIdx)
	if !ret.IsSuccess() && ret != efml.ERROR_NOT_SUPPORTED && ret != efml.ERROR_FUNCTION_NOT_FOUND {
		return "", ret
	}
	if name := normalizeDeviceName(sku); name != "" {
		return name, efml.SUCCESS
	}
	return normalizeDeviceName(info.GetName()), efml.SUCCESS
}

// resolvePhysicalMinor reads <driverAP><bdf>/enflame/gcu<logic_id>/dev and parses major:minor
// to recover the kernel character-device minor number. When the sysfs file is absent (ENOENT),
// it logs a warning and falls back to logicID. Non-ENOENT read errors or malformed content fail
// closed with an error so corrupted sysfs state never publishes an unverified minor.
func (in *enflame) resolvePhysicalMinor(driverAP, bdf string, logicID uint32) (uint32, error) {
	if strings.TrimSpace(driverAP) == "" {
		driverAP = defaultDriverAccessPoint
	}
	path := filepath.Join(driverAP, bdf, "enflame", fmt.Sprintf("gcu%d", logicID), "dev")
	readFn := in.readSysfsDevEntry
	if readFn == nil {
		readFn = os.ReadFile
	}
	data, err := readFn(path)
	if err != nil {
		if os.IsNotExist(err) {
			in.logger.Info("enflame sysfs dev entry absent; falling back to logic ID as physical minor",
				"bdf", bdf, "logicID", logicID, "path", path)
			return logicID, nil
		}
		return 0, fmt.Errorf("read enflame sysfs dev entry %s: %w", path, err)
	}
	minor, ok := parseMajorMinor(string(data))
	if !ok {
		return 0, fmt.Errorf("parse enflame sysfs dev entry %s (%q): invalid major:minor", path, strings.TrimSpace(string(data)))
	}
	return minor, nil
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

// normalizeDeviceName trims whitespace and strips any leading "Enflame " brand prefix when a
// non-empty model name remains, so device.NormalizeName matches unit-resource presets.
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

// normalizeUUID trims whitespace and prefixes non-empty UUIDs with "GCU-" when not already prefixed.
func normalizeUUID(raw string) string {
	uuid := strings.TrimSpace(raw)
	if uuid == "" {
		return ""
	}
	if strings.HasPrefix(uuid, uuidPrefix) {
		return uuid
	}
	return uuidPrefix + uuid
}

func isUnsupportedHealthError(ret efml.Return) bool {
	return ret == efml.ERROR_NOT_SUPPORTED || ret == efml.ERROR_FUNCTION_NOT_FOUND
}

func (in *enflame) queryUnhealthy(logger klog.Logger, devIdx uint32) bool {
	healthy, ret := in.efml.GetDevHealth(devIdx)
	if ret.IsSuccess() {
		return !healthy
	}
	if !isUnsupportedHealthError(ret) {
		logger.V(3).Error(ret, "failed to get enflame device health")
		return false
	}

	healthy, ret = in.efml.GetDevIsHealth(devIdx)
	if ret.IsSuccess() {
		return !healthy
	}
	if !isUnsupportedHealthError(ret) {
		logger.V(3).Error(ret, "failed to get enflame device health status")
		return false
	}

	ecc, eccRet := in.efml.GetDevEccStatus(devIdx)
	if eccRet.IsSuccess() {
		return ecc.Db > 0
	}
	if isUnsupportedHealthError(eccRet) {
		in.healthWarnOnce.Do(func() {
			in.logger.Info("enflame health and ECC queries are unsupported by this libefml; failing open as healthy",
				"healthReturn", ret, "eccReturn", eccRet)
		})
		return false
	}

	logger.V(3).Error(eccRet, "failed to get enflame device ECC status")
	return false
}

func roundNonNegativeFloat32(v float32) uint32 {
	if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) || v <= 0 {
		return 0
	}
	return uint32(math.Round(float64(v)))
}

func roundUtilizationPercent(v float32) uint32 {
	if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) || v <= 0 {
		return 0
	}
	if v >= 100 {
		return 100
	}
	return uint32(math.Round(float64(v)))
}

// classifyInitOrCountError distinguishes an absent driver or library on a node without detected PCI
// devices from an operational failure that must fail the pass.
func classifyInitOrCountError(op string, ret efml.Return, noPciCheck bool, pciDevCount int) error {
	if ret.IsSuccess() {
		return nil
	}
	if ret.IsAPIUnavailable() && (noPciCheck || pciDevCount == 0) {
		return nil
	}
	return fmt.Errorf("failed to %s: %w", op, ret)
}

func isUnqueryableDeviceError(ret efml.Return) bool {
	switch ret {
	case efml.ERROR_TIMEOUT, efml.ERROR_FAIL:
		return true
	default:
		return false
	}
}

func handleCardQueryError(
	logger klog.Logger, index int, op string, ret efml.Return, lastUnqueryableErr *error,
) error {
	err := fmt.Errorf("failed to %s at index %d: %w", op, index, ret)
	if isUnqueryableDeviceError(ret) {
		logger.Error(ret, "skipping unqueryable enflame device", "operation", op)
		*lastUnqueryableErr = err
		return nil
	}
	logger.Error(ret, "failed to "+op)
	return err
}
