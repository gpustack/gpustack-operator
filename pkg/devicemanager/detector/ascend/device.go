package ascend

import (
	"bufio"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/dcmi"
	"gpustack.ai/gpustack/pkg/device"
	productascend "gpustack.ai/gpustack/pkg/devicemanager/product/ascend"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
	"gpustack.ai/gpustack/pkg/utils/strconvx"
)

const Manufacturer = nodefeature.ManufacturerAscend

var (
	_ToolkitHome string
	_PciVendor   string
)

func init() {
	_ToolkitHome = os.Getenv("ASCEND_TOOLKIT_HOME")
	if _ToolkitHome == "" {
		_ToolkitHome = "/usr/local/Ascend/cann"
		if s, err := os.Stat(_ToolkitHome); err != nil || !s.IsDir() {
			_ToolkitHome = "/usr/local/Ascend/ascend-toolkit/latest/runtime"
		}
	}

	pciID := nodefeature.GetPciVendorID(Manufacturer)
	p := strings.Split(pciID, "_")
	_PciVendor = p[len(p)-1]
}

type ascendSlotKey struct {
	card int32
	dev  int32
}

func cardLocator(card int32) string {
	return fmt.Sprintf("card:%d", card)
}

func (slot ascendSlotKey) locator() string {
	return fmt.Sprintf("card:%d/device:%d", slot.card, slot.dev)
}

type cachedAccelerator struct {
	group device.DevicesGroup
	accel device.Accelerator
}

type cachedMetrics struct {
	id     string
	memory uint64
}

type ascend struct {
	initMu      sync.Mutex
	initialized bool
	dcmi        *dcmi.DCMI
	// product is the A5 shape this node is, shared with the allocator's own copy of the rule. It is
	// read once per process rather than once per pass: a node cannot change shape while the device
	// manager runs.
	product         *productascend.Resolver
	logger          klog.Logger
	reportCardFault device.CardFaultReporter

	// superPodsMu guards superPods. A detect pass is the only writer, and the preflight command
	// reaches the same detector, so the two are serialized rather than assumed not to overlap.
	superPodsMu sync.Mutex
	// superPods remembers the coordinates each accelerator last answered the super pod query with.
	// See rememberSuperPod for why a failed read reuses them instead of reporting none.
	superPods map[superPodKey]dcmi.SpodInfo

	cacheMu         sync.Mutex
	cachedDetected  map[ascendSlotKey]cachedAccelerator
	cachedMonitored map[ascendSlotKey]cachedMetrics
}

// New creates a new ascend device interface and initializes the DCMI library.
func New(opts device.DetectorOptions) device.Detector {
	logger := opts.Logger.WithName(Manufacturer)
	lib := dcmi.New(binding.WithLogger(logger))
	return &ascend{
		dcmi:            lib,
		product:         productascend.NewResolver(productDriver{lib: lib}),
		logger:          logger,
		reportCardFault: opts.ReportCardFault,
		superPods:       make(map[superPodKey]dcmi.SpodInfo),
		cachedDetected:  make(map[ascendSlotKey]cachedAccelerator),
		cachedMonitored: make(map[ascendSlotKey]cachedMetrics),
	}
}

// device.Detector implementation, in the interface's declaration order.

func (in *ascend) Name() string {
	return Manufacturer
}

func (in *ascend) DetectAccelerator(noPciCheck bool) (_ device.DevicesGroupList, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect ascend devices")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	pciDevs := binding.GetPCIDevices([]string{_PciVendor}, nil)
	if !noPciCheck && len(pciDevs) == 0 {
		in.logger.Info("no ascend pci devices found")
		return nil, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if err := classifyInitOrCountError("initialize DCMI library", ret, noPciCheck, len(pciDevs)); err != nil {
			return nil, err
		}
		in.logger.Info("ascend driver api unavailable", "reason", ret)
		return nil, nil
	}

	_, cardList, ret := in.dcmi.GetCardList()
	if !ret.IsSuccess() {
		if err := classifyInitOrCountError("get ascend card list", ret, noPciCheck, len(pciDevs)); err != nil {
			in.logger.Error(ret, "failed to get ascend card list")
			return nil, err
		}
		in.logger.Info("no ascend devices found", "reason", ret)
		return nil, nil
	}
	if len(cardList) == 0 {
		in.clearCache()
		in.logger.Info("no ascend devices found")
		return nil, nil
	}

	drVer, _ := in.dcmi.GetDriverVersion()
	rtVer := getToolkitVersion()

	grpList := device.DevicesGroupList{}
	nextDetected := make(map[ascendSlotKey]cachedAccelerator, len(cardList)*2)
	nextMonitored := make(map[ascendSlotKey]cachedMetrics, len(cardList)*2)
	unqueryableSlots := make(map[ascendSlotKey]struct{})
	unqueryableCards := make(map[int32]struct{})
	queriedCount := 0
	var lastUnqueryableErr error
	for _, card := range cardList {
		logger := in.logger.WithValues("card", card)

		cnt, ret := in.dcmi.GetDeviceNumInCard(card)
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, cardLocator(card), "get device count in card", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			in.restoreCachedDetectedCard(card, lastUnqueryableErr, unqueryableCards, unqueryableSlots, &grpList)
			continue
		}

		for i := int32(0); i < cnt; i++ {
			logger := logger.WithValues("index", i)
			slot := ascendSlotKey{card: card, dev: i}

			dev := in.dcmi.GetDeviceHandleByCardAndIndex(card, i)

			typ, ret := dev.GetType()
			if ret.IsSuccess() && typ != dcmi.NPU_TYPE {
				logger.Info("skipping non-NPU device")
				continue
			}

			uuid, ret := deviceUUID(dev)
			if !ret.IsSuccess() {
				if err := handleCardQueryError(logger, slot.locator(), "get device vdie info", ret, &lastUnqueryableErr); err != nil {
					return nil, err
				}
				in.restoreCachedDetected(slot, "", lastUnqueryableErr, unqueryableSlots, &grpList)
				continue
			}

			pciBusId, pciRet := devicePCIBusID(dev)
			if !pciRet.IsSuccess() {
				if isPCIBusIDUnsupported(pciRet) {
					logger.V(3).Info("device reports no PCI info", "reason", pciRet.Error())
				} else {
					logger.Info("could not read device PCI info", "reason", pciRet.Error())
				}
			}
			pciDev := pciDevs[pciBusId]

			var chipInfo dcmi.ChipInfoV2
			{
				infoHandler := dev.GetChipInfoV()
				chipInfo, ret = infoHandler.V2()
				if !ret.IsSuccess() {
					var v1Ret dcmi.Return
					chipInfo, v1Ret = infoHandler.V1()
					ret = selectVersionedReturn(ret, v1Ret)
					if !ret.IsSuccess() {
						if err := handleCardQueryError(logger, slot.locator(), "get device chip info", ret, &lastUnqueryableErr); err != nil {
							return nil, err
						}
						in.restoreCachedDetected(slot, uuid, lastUnqueryableErr, unqueryableSlots, &grpList)
						continue
					}
				}
			}

			name := chipInfo.GetChipName()

			var (
				memory          uint64
				memoryUnhealthy bool
			)
			{
				hbmInfo, hbmRet := dev.GetHbmInfo()
				if selectMemoryType(hbmInfo, hbmRet, in.dcmi.APIVersion()) == dcmi.DEVICE_TYPE_HBM {
					memory = hbmInfo.Memory_size
					memoryUnhealthy = isDeviceUnhealthy(dev, dcmi.DEVICE_TYPE_HBM)
				} else {
					memHandler := dev.GetMemoryInfoV()
					memInfo, ddrRet := memHandler.V2()
					switch {
					case ddrRet.IsSuccess():
						memory = memInfo.Memory_size
						memoryUnhealthy = isDeviceUnhealthy(dev, dcmi.DEVICE_TYPE_DDR)
					case keepOnMissingDDR(hbmRet, ddrRet):
						memory = hbmInfo.Memory_size
						memoryUnhealthy = isDeviceUnhealthy(dev, dcmi.DEVICE_TYPE_HBM)
					default:
						memRet := ddrRet
						if !hbmRet.IsSuccess() {
							memRet = selectVersionedReturn(hbmRet, ddrRet)
						}
						if err := handleCardQueryError(logger, slot.locator(), "get device memory info", memRet, &lastUnqueryableErr); err != nil {
							return nil, err
						}
						in.restoreCachedDetected(slot, uuid, lastUnqueryableErr, unqueryableSlots, &grpList)
						continue
					}
				}
			}

			phyId, ret := dev.GetPhysicalID()
			if !ret.IsSuccess() {
				if err := handleCardQueryError(logger, slot.locator(), "get device physical ID", ret, &lastUnqueryableErr); err != nil {
					return nil, err
				}
				in.restoreCachedDetected(slot, uuid, lastUnqueryableErr, unqueryableSlots, &grpList)
				continue
			}
			// dcmi's own addressing for this accelerator, in the slot order every consumer reads
			// it by:
			//
			//   0 -- the physical id, which vcann-rt keys its quota config by and which a vendor
			//        runtime resolves on every generation but A5;
			//   1 -- the dcmi card id, which on the V2 API is also the device (logic) id: that
			//        generation has no card level and enumerates devices flat, so
			//        cardId == devId == logicId (see binding/dcmi GetCardList). The allocator
			//        names ASCEND_VISIBLE_DEVICES by this slot on A5 (family "950");
			//   2 -- the device's index within the card, always 0 on V2.
			//
			// The allocator's container-share seam addresses a device by slots 1 and 2 together.
			// All three are distinct numbers on real hardware, so a consumer reading the wrong
			// slot names another accelerator rather than failing.
			physicalIndexes := []uint32{phyId, uint32(card), uint32(i)}

			grpIndex := slices.IndexFunc(grpList, func(grp device.DevicesGroup) bool {
				return grp.Name == name && grp.Memory == int64(memory)
			})
			if grpIndex == -1 {
				// New group.
				cores := chipInfo.Aicore_cnt
				family := getFamilyFromSocName(guessSocNameFromDeviceName(name))
				grpList = append(grpList, device.DevicesGroup{
					ID:             device.ConstructGroupID(Manufacturer, name, memory),
					Manufacturer:   Manufacturer,
					Name:           name,
					Memory:         int64(memory),
					Cores:          cores,
					DriverVersion:  drVer,
					RuntimeVersion: device.NormalizeVersion(rtVer),
					Family:         family,
				})
				grpIndex = len(grpList) - 1
			}

			topo := device.ConstructTopology(pciBusId, pciDev.Root, pciDev.Class, pciDev.Switches)
			applyFallbackAffinity(&topo, dev.GetAffinityCPUInfo, binding.MapCPUAffinityStrToNumaNode)

			// RoCE networking belongs to the dcmi card, a hardware level above the
			// accelerator that carries several NPUs; it is recorded on the topology of
			// each accelerator in it.
			if ip, snm, ret := dev.GetIp(dcmi.ROCE_PORT, 0); ret.IsSuccess() {
				if gw, ret := dev.GetGateway(dcmi.ROCE_PORT, 0); ret.IsSuccess() {
					topo.RoCE = &device.Ethernet{
						IP:         ip.String(),
						SubnetMask: snm.String(),
						Gateway:    gw.String(),
					}
				}
			}

			// The UB fabric is an A5 construct and every query behind this is V2-only, so an
			// older generation is not asked: it would refuse once per accelerator per pass.
			if grpList[grpIndex].Family == productascend.Family {
				topo.Fabric = in.readFabric(dev, card, i, logger)
			}

			var status device.AcceleratorStatus
			{
				status.Unhealthy = memoryUnhealthy
				status.LogicalSliced = getLogicalSliced(
					grpList[grpIndex].Family,
					grpList[grpIndex].RuntimeVersion,
				)
			}

			accel := device.Accelerator{
				ID:              uuid,
				Index:           phyId,
				PhysicalIndexes: physicalIndexes,
				Topology:        topo,
				Status:          status,
			}
			grpList[grpIndex].Accelerators = append(grpList[grpIndex].Accelerators, accel)
			nextDetected[slot] = cachedAccelerator{
				group: cloneGroupMetadata(grpList[grpIndex]),
				accel: *accel.DeepCopy(),
			}
			nextMonitored[slot] = cachedMetrics{
				id:     uuid,
				memory: memory,
			}
			queriedCount++
		}
	}

	if queriedCount == 0 {
		if lastUnqueryableErr != nil {
			return nil, lastUnqueryableErr
		}
		in.clearCache()
		return nil, nil
	}

	in.commitDetectedCache(nextDetected, nextMonitored, unqueryableSlots, unqueryableCards)
	device.SetGroupSlicedDetails(grpList)

	return grpList, nil
}

func (in *ascend) MonitorAccelerator(noPciCheck bool) (_ device.MetricsGroupList, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to monitor ascend devices")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	pciDevs := binding.GetPCIDevices([]string{_PciVendor}, nil)
	if !noPciCheck && len(pciDevs) == 0 {
		in.logger.Info("no ascend pci devices found")
		return nil, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if err := classifyInitOrCountError("initialize DCMI library", ret, noPciCheck, len(pciDevs)); err != nil {
			return nil, err
		}
		in.logger.Info("ascend driver api unavailable", "reason", ret)
		return nil, nil
	}

	_, cardList, ret := in.dcmi.GetCardList()
	if !ret.IsSuccess() {
		if err := classifyInitOrCountError("get ascend card list", ret, noPciCheck, len(pciDevs)); err != nil {
			in.logger.Error(ret, "failed to get ascend card list")
			return nil, err
		}
		in.logger.Info("no ascend devices found", "reason", ret)
		return nil, nil
	}
	if len(cardList) == 0 {
		in.clearCache()
		in.logger.Info("no ascend devices found")
		return nil, nil
	}

	metricsGrp := device.MetricsGroup{
		Manufacturer: Manufacturer,
		Timestamp:    time.Now(),
		Accelerators: make([]device.AcceleratorMetrics, 0, len(cardList)*2),
	}
	nextMonitored := make(map[ascendSlotKey]cachedMetrics, len(cardList)*2)
	unqueryableSlots := make(map[ascendSlotKey]struct{})
	unqueryableCards := make(map[int32]struct{})
	queriedCount := 0
	var lastUnqueryableErr error
	for _, card := range cardList {
		logger := in.logger.WithValues("card", card)

		cnt, ret := in.dcmi.GetDeviceNumInCard(card)
		if !ret.IsSuccess() {
			if err := handleCardQueryError(logger, cardLocator(card), "get device count in card", ret, &lastUnqueryableErr); err != nil {
				return nil, err
			}
			in.restoreCachedMonitoredCard(card, unqueryableCards, unqueryableSlots, &metricsGrp.Accelerators)
			continue
		}

		for i := int32(0); i < cnt; i++ {
			logger := logger.WithValues("index", i)
			slot := ascendSlotKey{card: card, dev: i}

			dev := in.dcmi.GetDeviceHandleByCardAndIndex(card, i)

			typ, ret := dev.GetType()
			if ret.IsSuccess() && typ != dcmi.NPU_TYPE {
				logger.Info("skipping non-NPU device")
				continue
			}

			uuid, ret := deviceUUID(dev)
			if !ret.IsSuccess() {
				if err := handleCardQueryError(logger, slot.locator(), "get device vdie info", ret, &lastUnqueryableErr); err != nil {
					return nil, err
				}
				in.restoreCachedMonitored(slot, unqueryableSlots, &metricsGrp.Accelerators)
				continue
			}

			var (
				memory            uint64
				memoryUsage       uint64
				memoryUtilization uint32
				memoryUnhealthy   bool
			)
			{
				hbmInfo, hbmRet := dev.GetHbmInfo()
				if selectMemoryType(hbmInfo, hbmRet, in.dcmi.APIVersion()) == dcmi.DEVICE_TYPE_HBM {
					memory = hbmInfo.Memory_size
					memoryUsage = hbmInfo.Memory_usage
					memoryUtilization = device.CalculateUtilization(memoryUsage, memory)
					memoryUnhealthy = isDeviceUnhealthy(dev, dcmi.DEVICE_TYPE_HBM)
				} else {
					memHandler := dev.GetMemoryInfoV()
					memInfo, ddrRet := memHandler.V2()
					switch {
					case ddrRet.IsSuccess():
						memory = memInfo.Memory_size
						memoryUsage = memInfo.Memory_size - memInfo.Memory_available
						memoryUtilization = device.CalculateUtilization(memoryUsage, memory)
						memoryUnhealthy = isDeviceUnhealthy(dev, dcmi.DEVICE_TYPE_DDR)
					case keepOnMissingDDR(hbmRet, ddrRet):
						memory = hbmInfo.Memory_size
						memoryUsage = hbmInfo.Memory_usage
						memoryUtilization = device.CalculateUtilization(memoryUsage, memory)
						memoryUnhealthy = isDeviceUnhealthy(dev, dcmi.DEVICE_TYPE_HBM)
					default:
						memRet := ddrRet
						if !hbmRet.IsSuccess() {
							memRet = selectVersionedReturn(hbmRet, ddrRet)
						}
						if err := handleCardQueryError(logger, slot.locator(), "get device memory info", memRet, &lastUnqueryableErr); err != nil {
							return nil, err
						}
						in.restoreCachedMonitored(slot, unqueryableSlots, &metricsGrp.Accelerators)
						continue
					}
				}
			}

			var (
				coresUtilization uint32
				temperature      uint32
				powerUsage       uint32
			)
			{
				utilHandler := dev.GetUtilizationRateV()
				utilInfo, ret := utilHandler.V2()
				if !ret.IsSuccess() {
					utilInfo, ret = utilHandler.V1()
					if !ret.IsSuccess() {
						logger.V(3).Error(ret, "failed to get device cores utilization")
					} else {
						coresUtilization = utilInfo.Aicore_util
					}
				} else {
					coresUtilization = utilInfo.Aicore_util
				}

				temp, ret := dev.GetTemperature()
				if !ret.IsSuccess() {
					logger.V(3).Error(ret, "failed to get device temperature")
				} else if temp > 0 {
					temperature = uint32(temp)
				}

				power, ret := dev.GetPowerInfo()
				if !ret.IsSuccess() {
					logger.V(3).Error(ret, "failed to get device power usage")
				} else if power > 0 {
					powerUsage = uint32(power) / 10 // Convert from deciwatts to watts.
				}
			}

			metricsGrp.Accelerators = append(
				metricsGrp.Accelerators,
				device.AcceleratorMetrics{
					ID:                uuid,
					Memory:            memory,
					MemoryUsage:       memoryUsage,
					MemoryUtilization: memoryUtilization,
					CoresUtilization:  coresUtilization,
					Temperature:       temperature,
					PowerUsage:        powerUsage,
					Unhealthy:         memoryUnhealthy,
				},
			)
			nextMonitored[slot] = cachedMetrics{
				id:     uuid,
				memory: memory,
			}
			queriedCount++
		}
	}

	if queriedCount == 0 {
		if lastUnqueryableErr != nil {
			return nil, lastUnqueryableErr
		}
		in.clearCache()
		return nil, nil
	}

	in.commitMonitoredCache(nextMonitored, unqueryableSlots, unqueryableCards)

	return device.MetricsGroupList{metricsGrp}, nil
}

type cachedDetectedEntry struct {
	key    ascendSlotKey
	cached cachedAccelerator
}

type cachedMonitoredEntry struct {
	key    ascendSlotKey
	cached cachedMetrics
}

func cloneGroupMetadata(grp device.DevicesGroup) device.DevicesGroup {
	grp.Accelerators = nil
	return *grp.DeepCopy()
}

func appendCachedAccelerator(grpList *device.DevicesGroupList, cached cachedAccelerator) {
	grpIndex := slices.IndexFunc(*grpList, func(grp device.DevicesGroup) bool {
		return grp.Name == cached.group.Name && grp.Memory == cached.group.Memory
	})
	if grpIndex == -1 {
		*grpList = append(*grpList, cloneGroupMetadata(cached.group))
		grpIndex = len(*grpList) - 1
	}
	accel := *cached.accel.DeepCopy()
	accel.Status.Unhealthy = true
	(*grpList)[grpIndex].Accelerators = append((*grpList)[grpIndex].Accelerators, accel)
}

func (in *ascend) getCachedDetected(slot ascendSlotKey) (cachedAccelerator, bool) {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	cached, ok := in.cachedDetected[slot]
	return cached, ok
}

func (in *ascend) getCachedMonitored(slot ascendSlotKey) (cachedMetrics, bool) {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	cached, ok := in.cachedMonitored[slot]
	return cached, ok
}

func (in *ascend) getCachedDetectedForCard(card int32) []cachedDetectedEntry {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	var entries []cachedDetectedEntry
	for k, v := range in.cachedDetected {
		if k.card == card {
			entries = append(entries, cachedDetectedEntry{key: k, cached: v})
		}
	}
	slices.SortFunc(entries, func(a, b cachedDetectedEntry) int {
		return cmp.Compare(a.key.dev, b.key.dev)
	})
	return entries
}

func (in *ascend) getCachedMonitoredForCard(card int32) []cachedMonitoredEntry {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	var entries []cachedMonitoredEntry
	for k, v := range in.cachedMonitored {
		if k.card == card {
			entries = append(entries, cachedMonitoredEntry{key: k, cached: v})
		}
	}
	slices.SortFunc(entries, func(a, b cachedMonitoredEntry) int {
		return cmp.Compare(a.key.dev, b.key.dev)
	})
	return entries
}

func (in *ascend) restoreCachedDetected(
	slot ascendSlotKey, id string, err error, unqueryableSlots map[ascendSlotKey]struct{}, grpList *device.DevicesGroupList,
) {
	unqueryableSlots[slot] = struct{}{}
	if cached, ok := in.getCachedDetected(slot); ok {
		appendCachedAccelerator(grpList, cached)
		id = cmp.Or(cached.accel.ID, id)
	}
	in.reportCardFault.Report(Manufacturer, int(slot.card), cmp.Or(id, slot.locator()), err)
}

func (in *ascend) restoreCachedDetectedCard(
	card int32, err error,
	unqueryableCards map[int32]struct{},
	unqueryableSlots map[ascendSlotKey]struct{},
	grpList *device.DevicesGroupList,
) {
	unqueryableCards[card] = struct{}{}
	entries := in.getCachedDetectedForCard(card)
	if len(entries) == 0 {
		in.reportCardFault.Report(Manufacturer, int(card), cardLocator(card), err)
	}
	for _, entry := range entries {
		in.reportCardFault.Report(Manufacturer, int(card), cmp.Or(entry.cached.accel.ID, entry.key.locator()), err)
		unqueryableSlots[entry.key] = struct{}{}
		appendCachedAccelerator(grpList, entry.cached)
	}
}

func (in *ascend) restoreCachedMonitored(
	slot ascendSlotKey, unqueryableSlots map[ascendSlotKey]struct{}, accels *[]device.AcceleratorMetrics,
) {
	unqueryableSlots[slot] = struct{}{}
	if cached, ok := in.getCachedMonitored(slot); ok {
		*accels = append(*accels, device.AcceleratorMetrics{
			ID:        cached.id,
			Memory:    cached.memory,
			Unhealthy: true,
		})
	}
}

func (in *ascend) restoreCachedMonitoredCard(
	card int32,
	unqueryableCards map[int32]struct{},
	unqueryableSlots map[ascendSlotKey]struct{},
	accels *[]device.AcceleratorMetrics,
) {
	unqueryableCards[card] = struct{}{}
	for _, entry := range in.getCachedMonitoredForCard(card) {
		unqueryableSlots[entry.key] = struct{}{}
		*accels = append(*accels, device.AcceleratorMetrics{
			ID:        entry.cached.id,
			Memory:    entry.cached.memory,
			Unhealthy: true,
		})
	}
}

func shouldKeepSlot(
	slot ascendSlotKey,
	unqueryableSlots map[ascendSlotKey]struct{},
	unqueryableCards map[int32]struct{},
) bool {
	if _, keep := unqueryableSlots[slot]; keep {
		return true
	}
	_, keepCard := unqueryableCards[slot.card]
	return keepCard
}

func (in *ascend) commitDetectedCache(
	nextDetected map[ascendSlotKey]cachedAccelerator,
	nextMonitored map[ascendSlotKey]cachedMetrics,
	unqueryableSlots map[ascendSlotKey]struct{},
	unqueryableCards map[int32]struct{},
) {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	if len(unqueryableSlots) > 0 || len(unqueryableCards) > 0 {
		for slot, cached := range in.cachedDetected {
			if _, exists := nextDetected[slot]; !exists && shouldKeepSlot(slot, unqueryableSlots, unqueryableCards) {
				nextDetected[slot] = cached
			}
		}
		for slot, cached := range in.cachedMonitored {
			if _, exists := nextMonitored[slot]; !exists && shouldKeepSlot(slot, unqueryableSlots, unqueryableCards) {
				nextMonitored[slot] = cached
			}
		}
	}
	in.cachedDetected = nextDetected
	in.cachedMonitored = nextMonitored
}

func (in *ascend) commitMonitoredCache(
	nextMonitored map[ascendSlotKey]cachedMetrics,
	unqueryableSlots map[ascendSlotKey]struct{},
	unqueryableCards map[int32]struct{},
) {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	if len(unqueryableSlots) > 0 || len(unqueryableCards) > 0 {
		for slot, cached := range in.cachedMonitored {
			if _, exists := nextMonitored[slot]; !exists && shouldKeepSlot(slot, unqueryableSlots, unqueryableCards) {
				nextMonitored[slot] = cached
			}
		}
	}
	in.cachedMonitored = nextMonitored

	for slot := range in.cachedDetected {
		if _, ok := nextMonitored[slot]; ok {
			continue
		}
		if shouldKeepSlot(slot, unqueryableSlots, unqueryableCards) {
			continue
		}
		delete(in.cachedDetected, slot)
	}
}

func (in *ascend) clearCache() {
	in.cacheMu.Lock()
	defer in.cacheMu.Unlock()

	clear(in.cachedDetected)
	clear(in.cachedMonitored)
}

func (in *ascend) init() {
	_ = in.ensureInit()
}

func (in *ascend) ensureInit() dcmi.Return {
	in.initMu.Lock()
	defer in.initMu.Unlock()

	if in.initialized {
		return dcmi.SUCCESS
	}

	ret := in.dcmi.Init(in.logger)
	if ret.IsSuccess() {
		in.initialized = true
		return dcmi.SUCCESS
	}

	in.logger.Error(ret, "failed to initialize DCMI library")
	return ret
}

// isUnqueryableDeviceError reports whether a non-success DCMI return indicates a card-specific
// hardware or bus fault where skipping the affected card allows healthy sibling cards to remain
// queryable.
func isUnqueryableDeviceError(ret dcmi.Return) bool {
	switch ret {
	case dcmi.ERROR_MEM_OPERATE_FAIL,
		dcmi.ERROR_SECURE_FUN_FAIL,
		dcmi.ERROR_INNER_ERR,
		dcmi.ERROR_INVALID_DEVICE_ID,
		dcmi.ERROR_DEVICE_NOT_EXIST,
		dcmi.ERROR_IOCTL_FAIL,
		dcmi.ERROR_SEND_MSG_FAIL,
		dcmi.ERROR_RECV_MSG_FAIL,
		dcmi.ERROR_NOT_REDAY,
		dcmi.ERROR_RESET_FAIL,
		dcmi.ERROR_ABORT_OPERATE,
		dcmi.ERROR_IS_UPGRADING,
		dcmi.ERROR_RESOURCE_OCCUPIED,
		dcmi.ERROR_UNKNOWN:
		return true
	default:
		return false
	}
}

// classifyInitOrCountError distinguishes an absent driver or library on a node without detected PCI
// devices from an operational failure that must fail the pass.
func classifyInitOrCountError(op string, ret dcmi.Return, noPciCheck bool, pciDevCount int) error {
	if ret.IsSuccess() {
		return nil
	}
	if ret.IsAPIUnavailable() && (noPciCheck || pciDevCount == 0) {
		return nil
	}
	return fmt.Errorf("failed to %s: %w", op, ret)
}

// selectVersionedReturn resolves the return code after a V2 query fails and falls back to V1.
// When V1 is unsupported or absent (as on V2 drivers), V2's return is preserved; when V2 is
// unsupported or absent (as on V1 drivers), V1's return is used.
func selectVersionedReturn(v2Ret, v1Ret dcmi.Return) dcmi.Return {
	if v1Ret.IsSuccess() {
		return v1Ret
	}
	if v1Ret == dcmi.ERROR_NOT_SUPPORT || v1Ret.IsAPIUnavailable() {
		return v2Ret
	}
	if v2Ret == dcmi.ERROR_NOT_SUPPORT || v2Ret.IsAPIUnavailable() {
		return v1Ret
	}
	return v2Ret
}

// handleCardQueryError classifies a fatal per-card query error. Card-specific unqueryable errors
// are logged, recorded in lastUnqueryableErr, and skipped; other errors fail the pass immediately.
func handleCardQueryError(
	logger klog.Logger, locator, op string, ret dcmi.Return, lastUnqueryableErr *error,
) error {
	err := fmt.Errorf("failed to %s on %s: %w", op, locator, ret)
	if isUnqueryableDeviceError(ret) {
		logger.Error(ret, "skipping unqueryable device", "operation", op)
		*lastUnqueryableErr = err
		return nil
	}
	logger.Error(ret, "failed to "+op)
	return err
}

// Borrowed from https://gitcode.com/Ascend/pytorch/blob/master/torch_npu/csrc/core/npu/NpuVariables.cpp#L13-L40 and
// https://gitcode.com/Ascend/pytorch/blob/master/torch_npu/csrc/core/npu/NpuVariables.h#L5-L34.
// Ascend product category, please refer to:
// https://www.hiascend.com/document/detail/zh/AscendFAQ/ProduTech/productform/hardwaredesc_0001.html and
// https://blog.csdn.net/fuhanghang/article/details/146411242.
var socNameVersionMap = map[string]int{
	"Ascend910PremiumA": 100,
	"Ascend910ProA":     101,
	"Ascend910A":        102,
	"Ascend910ProB":     103,
	"Ascend910B":        104,
	"Ascend310P1":       200,
	"Ascend310P2":       201,
	"Ascend310P3":       202,
	"Ascend310P4":       203,
	"Ascend310P5":       204,
	"Ascend310P7":       205,
	"Ascend910B1":       220,
	"Ascend910B2":       221,
	"Ascend910B2C":      222,
	"Ascend910B3":       223,
	"Ascend910B4":       224,
	"Ascend910B4-1":     225,
	"Ascend310B1":       240,
	"Ascend310B2":       241,
	"Ascend310B3":       242,
	"Ascend310B4":       243,
	"Ascend910_9391":    250,
	"Ascend910":         250,
	"Ascend910_9392":    251,
	"Ascend910_9381":    252,
	"Ascend910_9382":    253,
	"Ascend910_9372":    254,
	"Ascend910_9362":    255,
	"Ascend910_9363":    256,
	"Ascend910_9579":    260,
	"Ascend910_95":      260,
	"Ascend950":         260,
}

// deviceUUID reads the die id identifying a device, which is what the Devices API carries as the
// accelerator's id.
//
// Both driver generations are covered without a branch here, because the binding orders the two
// entry points: on a V2 driver the first is that generation's die query — which asks for the virtual
// die and then the DDie, the type the vendor names as the A5 chip's uuid — and the second is a V1
// entry point a V2 driver refuses. On a V1 driver the DDie is never asked for.
//
// A device whose die cannot be read is dropped by the caller rather than identified some other way.
// Accelerator.ID is universally unique by contract, and the only other per-device number to hand is
// the PCI address, which repeats on every node of a fleet — substituting it would make two nodes'
// accelerators collide on identity, which is worse than a missing device.
func deviceUUID(dev dcmi.Device) (string, dcmi.Return) {
	dieHandler := dev.GetVDieV()

	die, ret := dieHandler.V2()
	if ret.IsSuccess() {
		return die.String(), ret
	}

	die, v1Ret := dieHandler.V1()
	if v1Ret.IsSuccess() {
		return die.String(), v1Ret
	}

	// Which of the two failures is worth carrying out depends on whether the second call was
	// served at all, which is a question its own return code answers -- so neither generation has
	// to be named here. A V2 driver refuses the V1 entry point outright, and letting that refusal
	// out would bury what the die queries above reported: a permission error or a timeout would
	// reach the log as "this driver does not serve that call". A V1 driver does serve it, and
	// there the second failure is the specific one, the first being an older driver turning down
	// the newer die query.
	if v1Ret == dcmi.ERROR_NOT_SUPPORT || v1Ret == dcmi.ERROR_FUNCTION_NOT_FOUND {
		return "", ret
	}

	return "", v1Ret
}

// devicePCIBusID reads the device's PCIe BDF across DCMI V2 and V1.
// Callers keep the accelerator with an empty bus ID when this query fails,
// because UB-attached parts such as Ascend950DT expose no PCIe address.
func devicePCIBusID(dev dcmi.Device) (string, dcmi.Return) {
	pciHandler := dev.GetPcieInfoV()
	v2Info, v2Ret := pciHandler.V2()
	return selectPCIBusID(v2Info, v2Ret, pciHandler.V1)
}

func selectPCIBusID(
	v2Info dcmi.PcieInfoAll,
	v2Ret dcmi.Return,
	readV1 func() (dcmi.PcieInfoAll, dcmi.Return),
) (string, dcmi.Return) {
	if v2Ret.IsSuccess() {
		return v2Info.GetBusId(), v2Ret
	}

	v1Info, v1Ret := readV1()
	if v1Ret.IsSuccess() {
		return v1Info.GetBusId(), v1Ret
	}

	if v1Ret == dcmi.ERROR_NOT_SUPPORT || v1Ret.IsAPIUnavailable() {
		return "", v2Ret
	}
	return "", v1Ret
}

func isPCIBusIDUnsupported(ret dcmi.Return) bool {
	return ret.IsAPIUnavailable() ||
		ret == dcmi.ERROR_NOT_SUPPORT ||
		ret == dcmi.ERROR_NOT_SUPPORT_IN_CONTAINER
}

// applyFallbackAffinity populates CPU and NUMA affinity from DCMI when sysfs
// had no PCI BDF or reported no NUMA node for the device.
func applyFallbackAffinity(
	topo *device.Topology,
	readCPU func() (string, dcmi.Return),
	mapNuma func(string) string,
) {
	if topo.NumaAffinity != "" {
		return
	}
	raw, ret := readCPU()
	if !ret.IsSuccess() {
		return
	}
	cpus := binding.ListToStrRange(binding.StrRangeToList(raw))
	if cpus == "" {
		return
	}
	if topo.CpuAffinity == "" {
		topo.CpuAffinity = cpus
	}
	if numa := mapNuma(cpus); numa != "" {
		topo.NumaAffinity = numa
	}
}

var (
	_910ARegex = regexp.MustCompile(`^910`)
	_910BRegex = regexp.MustCompile(`^(910B\d|A2G\d)`)
	_310PRegex = regexp.MustCompile(`^(310P\d?|I2\d?)`)
)

func guessSocNameFromDeviceName(devName string) string {
	devName = strings.TrimPrefix(strings.TrimSpace(devName), "Ascend")
	socName := "Ascend" + strings.TrimSpace(devName)
	if _, ok := socNameVersionMap[socName]; ok {
		return socName
	}
	// The 950 generation is matched by prefix, not by name. Its suffixes are an open set -- 950PR
	// and 950DT ship today -- and every vendor reader treats them as one soc: ascend-common's
	// Is910A5Chip, ascend-docker-runtime's own type mapper and torch_npu's SetSocVersion all test
	// HasPrefix("Ascend950") and collapse whatever follows onto the single Ascend950 soc version.
	// Listing the suffixes instead would leave the next one resolving to no family at all, since
	// none of the fallbacks below match a name starting with 950.
	if strings.HasPrefix(devName, "950") {
		return "Ascend950"
	}
	// https://gitcode.com/Ascend/mind-cluster/blob/master/component/ascend-common/devmanager/common/utils.go#L159-L176
	if _310PRegex.MatchString(devName) {
		return "Ascend310P1"
	}
	if strings.Contains(devName, "310B") {
		return "Ascend310B1"
	}
	// if strings.Contains(devName, "310") {
	// 	return "Ascend310"
	// }
	if _910BRegex.MatchString(devName) {
		return "Ascend910B1"
	}
	if _910ARegex.MatchString(devName) {
		return "Ascend910A"
	}
	return ""
}

// slicedRuntimeMajors lists, per family, the CANN runtime majors the operator image actually
// builds a vcann-rt for -- one entry per xbuild-ascend-cann-<major>-<family> stage. Nothing
// downstream re-checks the pairing: the allocator composes the library path as
// "cann-<major>-<family>" and mounts it, so a family/major this map does not cover would be
// offered slicing and then fail to start the container on a directory that was never built.
// Adding a build stage means adding its major here.
var slicedRuntimeMajors = map[string][]int{
	"910B": {8, 9},
	"910C": {8, 9},
	"950":  {9},
	"310P": {9}, // upstream added the 310P dcmi adapter in CANN 9.1.0.
}

// getLogicalSliced reports the logical (software) slicing a family supports on a host running
// the given CANN runtime version: temporal compute sharing plus software VRAM partitioning
// through vcann-rt's preloaded runtime, with the per-accelerator slice count capped at the maximum
// user processes a device serves (63). A family/major pair the image ships no runtime for yields
// the zero value, so slicing is simply not offered rather than offered and then unstartable.
//
// The major is compared as a number because it arrives as a string, in which "10" sorts below
// "9".
func getLogicalSliced(family, runtimeVersion string) device.AcceleratorLogicalSliced {
	majors, supported := slicedRuntimeMajors[family]
	if !supported {
		return device.AcceleratorLogicalSliced{}
	}
	major, err := strconvx.Atoi[int](device.RuntimeMajor(runtimeVersion, "8"))
	if err != nil || !slices.Contains(majors, major) {
		return device.AcceleratorLogicalSliced{}
	}

	return device.AcceleratorLogicalSliced{
		Count:                     63,
		CoresPercentageOvercommit: true,
	}
}

// isDeviceUnhealthy checks the DCMI device health state first (0 = Normal, 1 = Minor alarm,
// >= 2 = Major/Critical/Not-Found) and falls back to uncorrectable double-bit ECC errors
// only when the health query fails.
func isDeviceUnhealthy(dev dcmi.Device, memType dcmi.DeviceType) bool {
	health, ret := dev.GetHealth()
	return evaluateDeviceUnhealthy(health, ret, func() (dcmi.EccInfo, dcmi.Return) {
		return dev.GetEccInfo(memType)
	})
}

// selectMemoryType reports which memory a device's readings must come from: HBM when the driver
// answers the HBM query with capacity, and the DDR query otherwise. A successful answer of zero
// size carries no HBM reading, so trusting it reports zero capacity and checks the wrong ECC
// counters; the vendor runtime selects on the same two conditions. The V2 API is the exception:
// it declares no DDR query at all -- the V1 call passes through and a V2 driver refuses it -- so
// its HBM answer is used as reported, whatever size it carries.
func selectMemoryType(hbmInfo dcmi.HbmInfo, hbmRet dcmi.Return, apiVersion dcmi.APIVersion) dcmi.DeviceType {
	if hbmRet.IsSuccess() && (hbmInfo.Memory_size > 0 || apiVersion == dcmi.APIVersionV2) {
		return dcmi.DEVICE_TYPE_HBM
	}
	return dcmi.DEVICE_TYPE_DDR
}

// keepOnMissingDDR reports whether a device stays in the output when its DDR query cannot be
// made at all. A silence of the library -- the entry point is missing from the shared object,
// or the library and driver are an incompatible pair -- is not the driver's answer about the
// device, so one the HBM query did answer keeps that answer; a refusal the driver itself
// returned drops the device as it always has.
func keepOnMissingDDR(hbmRet, ddrRet dcmi.Return) bool {
	return hbmRet.IsSuccess() && ddrRet.IsAPIUnavailable()
}

// evaluateDeviceUnhealthy reports whether the vendor's device health state or uncorrectable
// double-bit ECC fallback makes the accelerator unhealthy. A query the driver could not answer
// is not a fault, so it reads healthy.
func evaluateDeviceUnhealthy(health uint32, healthRet dcmi.Return, readECC func() (dcmi.EccInfo, dcmi.Return)) bool {
	if healthRet.IsSuccess() {
		return health >= 2
	}

	eccInfo, eccRet := readECC()
	return eccRet.IsSuccess() && eccInfo.Enable_flag > 0 && eccInfo.Double_bit_error_cnt > 0
}

func getFamilyFromSocName(socName string) string {
	if socName != "" {
		socVersion, ok := socNameVersionMap[socName]
		if ok {
			switch {
			case socVersion < 200:
				return "910"
			case socVersion < 220:
				return "310P"
			case socVersion < 240:
				return "910B" // 910B/A2
			case socVersion < 250:
				return "310B"
			case socVersion < 260:
				return "910C" // 910C/A3
			case socVersion < 270:
				return "950" // 950/A5
			}
		}
	}

	return ""
}

func getToolkitVersion() string {
	const prefix = "Version="

	for _, path := range []string{
		filepath.Join(_ToolkitHome, "version.info"),
		filepath.Join(_ToolkitHome, "share", "info", "runtime", "version.info"),
	} {
		if s, err := os.Stat(path); err == nil && s.Mode().IsRegular() {
			f, err := os.Open(path)
			if err != nil {
				continue
			}

			sc := bufio.NewScanner(f)
			for sc.Scan() {
				line := sc.Text()
				if strings.HasPrefix(line, prefix) {
					_ = f.Close()
					return strings.TrimPrefix(line, prefix)
				}
			}
			_ = f.Close()
		}
	}
	return ""
}
