package nvidia

import (
	"time"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/nvml"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

// The partition query is reached by a type assertion on the detector, so a signature that drifts away
// from the interface would disable partition reporting silently rather than failing to build.
var _ device.AcceleratorPartitionDetector = (*nvidia)(nil)

// MonitorAcceleratorPartitions implements device.AcceleratorPartitionDetector: it reports what each
// requested MIG partition holds, reading memory on the partition's own handle and compute utilization
// from the tick's batched MIG GPM cache (falling back to a batched GPM pass only when standalone).
func (in *nvidia) MonitorAcceleratorPartitions(
	noPciCheck bool, requests []device.AcceleratorPartitionRequest,
) (_ device.AcceleratorPartitionsGroup, err error) {
	grp := device.AcceleratorPartitionsGroup{Manufacturer: Manufacturer}

	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to monitor nvidia device partitions")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	if len(requests) == 0 {
		return grp, nil
	}

	grp.Timestamp = time.Now()

	pciDevs := binding.GetPCIDevices([]string{_PciVendor}, nil)
	if !noPciCheck && len(pciDevs) == 0 {
		in.logger.Info("no nvidia pci devices found for allocated partitions",
			"partitions", len(requests))
		grp.Partitions = unreadAcceleratorPartitions(
			requests, device.AcceleratorProcessReasonDriverError,
		)
		return grp, nil
	}

	in.init()

	cnt, ret := in.nvml.DeviceGetCount()
	if !ret.IsSuccess() || cnt == 0 {
		in.logger.V(3).Error(ret, "failed to count devices for allocated partitions",
			"count", cnt, "partitions", len(requests))
		grp.Partitions = unreadAcceleratorPartitions(
			requests, device.AcceleratorProcessReasonDriverError,
		)
		return grp, nil
	}

	tickCache := in.snapshotMigGpmTickCache()
	byCard := partitionRequestsByCard(requests)
	grp.Partitions = make([]device.AcceleratorPartition, 0, len(requests))

	type pendingMigCard struct {
		uuid         string
		dev          nvml.Device
		requests     []device.AcceleratorPartitionRequest
		handles      map[string]nvml.MigDevice
		handleReason device.AcceleratorProcessReason
	}
	pendingCards := make([]pendingMigCard, 0, len(byCard))
	fallbackCards := make([]migGpmCard[nvml.Device], 0)
	var giFailures map[migTickPartitionKey]migGpmMeasurement

	for i := 0; i < cnt; i++ {
		logger := in.logger.WithValues("index", i)

		dev, ret := in.nvml.DeviceGetHandleByIndex(i)
		if !ret.IsSuccess() {
			logger.V(3).Error(ret, "failed to get device handle")
			continue
		}

		uuid, ret := dev.GetUUID()
		if !ret.IsSuccess() {
			logger.V(3).Error(ret, "failed to get device UUID")
			continue
		}
		cardRequests, ok := byCard[uuid]
		if !ok {
			continue
		}
		delete(byCard, uuid)

		current, _, migRet := dev.GetMigMode()
		if !migRet.IsSuccess() {
			grp.Partitions = append(grp.Partitions, unreadAcceleratorPartitions(
				cardRequests, partitionQueryReason(migRet),
			)...)
			continue
		}
		if current != nvml.DEVICE_MIG_ENABLE {
			grp.Partitions = append(grp.Partitions, unreadAcceleratorPartitions(
				cardRequests, device.AcceleratorProcessReasonUnsupported,
			)...)
			continue
		}

		handles, handleReason := migDeviceHandles(dev)
		if handleReason == device.AcceleratorProcessReasonNone {
			var (
				targets     []migGpmTarget
				seenTargets = make(map[string]struct{})
			)
			for _, req := range cardRequests {
				if req.ID == "" {
					continue
				}
				mig, found := handles[req.ID]
				if !found {
					continue
				}
				if _, covered := tickCache.lookup(uuid, req.ID); covered {
					continue
				}
				if _, dup := seenTargets[req.ID]; dup {
					continue
				}
				seenTargets[req.ID] = struct{}{}
				giID, giRet := mig.GetGpuInstanceId()
				if !giRet.IsSuccess() {
					logger.V(3).Error(giRet, "failed to get MIG GPU instance id", "device", uuid, "mig", req.ID)
					if giFailures == nil {
						giFailures = make(map[migTickPartitionKey]migGpmMeasurement)
					}
					giFailures[migTickPartitionKey{parentUUID: uuid, migUUID: req.ID}] = migGpmMeasurement{
						coresReason: partitionQueryReason(giRet),
					}
					continue
				}
				targets = append(targets, migGpmTarget{
					migUUID:       req.ID,
					gpuInstanceID: giID,
				})
			}
			if len(targets) > 0 {
				fallbackCards = append(fallbackCards, migGpmCard[nvml.Device]{
					parentUUID: uuid,
					dev:        dev,
					targets:    targets,
				})
			}
		}

		pendingCards = append(pendingCards, pendingMigCard{
			uuid:         uuid,
			dev:          dev,
			requests:     cardRequests,
			handles:      handles,
			handleReason: handleReason,
		})
	}

	var fallbackCache migGpmTickCache
	if len(fallbackCards) > 0 {
		fallbackCache = cloneMigGpmTickCache(in.migGpm.SampleWithoutPruning(fallbackCards))
	}
	if len(giFailures) > 0 {
		if fallbackCache.partitions == nil {
			fallbackCache.partitions = make(map[migTickPartitionKey]migGpmMeasurement, len(giFailures))
		}
		for k, m := range giFailures {
			fallbackCache.partitions[k] = m
		}
	}

	for _, card := range pendingCards {
		src := migPartitionSourceForHandles(
			card.uuid, card.handles, card.handleReason, tickCache, fallbackCache,
		)
		partitions := resolvePartitions(card.requests, src)
		for j := range partitions {
			if partitions[j].MemoryReason != device.AcceleratorProcessReasonNone {
				in.logger.V(3).Info("no partition memory", "device", card.uuid,
					"profile", partitions[j].Profile, "reason", partitions[j].MemoryReason)
			}
		}
		grp.Partitions = append(grp.Partitions, partitions...)
	}

	// Requests whose card no enumerated handle answered for report transient driver error.
	for _, cardRequests := range byCard {
		grp.Partitions = append(grp.Partitions, unreadAcceleratorPartitions(
			cardRequests, device.AcceleratorProcessReasonDriverError,
		)...)
	}

	return grp, nil
}

// partitionRequestsByCard groups the requests by the parent accelerator each one names, so a card is
// enumerated once however many partitions of it the node holds.
func partitionRequestsByCard(
	requests []device.AcceleratorPartitionRequest,
) map[string][]device.AcceleratorPartitionRequest {
	byCard := make(map[string][]device.AcceleratorPartitionRequest)
	for _, req := range requests {
		byCard[req.DeviceID] = append(byCard[req.DeviceID], req)
	}
	return byCard
}

// unreadAcceleratorPartitions answers every request with no figure and the given reason, for the
// paths that never reach a partition's handle at all.
func unreadAcceleratorPartitions(
	requests []device.AcceleratorPartitionRequest, reason device.AcceleratorProcessReason,
) []device.AcceleratorPartition {
	unread := make([]device.AcceleratorPartition, 0, len(requests))
	for _, req := range requests {
		unread = append(unread, device.AcceleratorPartition{
			DeviceID:     req.DeviceID,
			Profile:      req.Profile,
			Placements:   req.Placements,
			MemoryReason: reason,
			CoresReason:  reason,
		})
	}
	return unread
}

// migPartition is what one GPU instance's own MIG device handle and GPM sampler report about it.
type migPartition struct {
	id           string
	totalBytes   uint64
	usedBytes    uint64
	coresPercent *uint32
	coresReason  device.AcceleratorProcessReason
}

// migPartitionSource is the driver-facing half of partition resolution.
type migPartitionSource struct {
	migEnabled    func() (bool, device.AcceleratorProcessReason)
	partitionByID func(id string) (migPartition, device.AcceleratorProcessReason, bool)
}

// resolvePartitions answers every request from one card, in the order they were asked.
func resolvePartitions(
	requests []device.AcceleratorPartitionRequest, src migPartitionSource,
) []device.AcceleratorPartition {
	if enabled, reason := src.migEnabled(); !enabled {
		return unreadAcceleratorPartitions(requests, reason)
	}

	partitions := make([]device.AcceleratorPartition, 0, len(requests))
	for _, req := range requests {
		partition := device.AcceleratorPartition{
			DeviceID:   req.DeviceID,
			Profile:    req.Profile,
			Placements: req.Placements,
		}

		if req.ID == "" {
			partition.MemoryReason = device.AcceleratorProcessReasonDriverError
			partition.CoresReason = device.AcceleratorProcessReasonDriverError
			partitions = append(partitions, partition)
			continue
		}

		read, reason, found := src.partitionByID(req.ID)
		if !found && reason == device.AcceleratorProcessReasonNone {
			reason = device.AcceleratorProcessReasonDriverError
		}
		switch {
		case found && reason == device.AcceleratorProcessReasonNone:
			partition.ID = read.id
			partition.MemoryTotalBytes = &read.totalBytes
			partition.MemoryUsedBytes = &read.usedBytes
			switch {
			case read.coresPercent != nil:
				v := *read.coresPercent
				partition.CoresPercent = &v
				partition.CoresReason = device.AcceleratorProcessReasonNone
			case read.coresReason != device.AcceleratorProcessReasonNone:
				partition.CoresReason = read.coresReason
			default:
				partition.CoresReason = device.AcceleratorProcessReasonDriverError
			}
		case found && read.id != "":
			partition.ID = read.id
			switch {
			case read.coresPercent != nil:
				v := *read.coresPercent
				partition.CoresPercent = &v
				partition.CoresReason = device.AcceleratorProcessReasonNone
			case read.coresReason != device.AcceleratorProcessReasonNone:
				partition.CoresReason = read.coresReason
			default:
				partition.CoresReason = reason
			}
		default:
			partition.CoresReason = reason
		}
		partition.MemoryReason = reason
		partitions = append(partitions, partition)
	}
	return partitions
}

func migPartitionSourceForHandles(
	parentUUID string,
	handles map[string]nvml.MigDevice,
	handleReason device.AcceleratorProcessReason,
	tickCache migGpmTickCache,
	fallbackCache migGpmTickCache,
) migPartitionSource {
	lookupGpm := func(migUUID string) (migGpmMeasurement, bool) {
		if m, ok := tickCache.lookup(parentUUID, migUUID); ok {
			return m, true
		}
		return fallbackCache.lookup(parentUUID, migUUID)
	}

	return migPartitionSource{
		migEnabled: func() (bool, device.AcceleratorProcessReason) {
			return true, device.AcceleratorProcessReasonNone
		},

		partitionByID: func(id string) (migPartition, device.AcceleratorProcessReason, bool) {
			if handleReason != device.AcceleratorProcessReasonNone {
				return migPartition{}, handleReason, false
			}
			mig, ok := handles[id]
			if !ok {
				return migPartition{}, device.AcceleratorProcessReasonNone, false
			}
			uuid, ret := mig.GetUUID()
			if !ret.IsSuccess() {
				return migPartition{}, partitionQueryReason(ret), true
			}

			part := migPartition{
				id:          uuid,
				coresReason: device.AcceleratorProcessReasonDriverError,
			}
			if m, ok := lookupGpm(uuid); ok {
				part.coresPercent = m.coresPercent
				part.coresReason = m.coresReason
			}

			memHandler := mig.GetMemoryInfoV()
			memInfo, reason := readPartitionMemory(memHandler.V2, memHandler.V1)
			if reason != device.AcceleratorProcessReasonNone {
				return part, reason, true
			}

			part.totalBytes = memInfo.Total
			part.usedBytes = memInfo.Used
			return part, device.AcceleratorProcessReasonNone, true
		},
	}
}

// readPartitionMemory reads partition memory with V2 and falls back to V1 while preserving V2
// hardware or permission errors via selectVersionedReturn.
func readPartitionMemory(
	readV2, readV1 func() (nvml.Memory_v2, nvml.Return),
) (nvml.Memory_v2, device.AcceleratorProcessReason) {
	memInfo, v2Ret := readV2()
	if v2Ret.IsSuccess() {
		return memInfo, device.AcceleratorProcessReasonNone
	}
	memInfo, v1Ret := readV1()
	ret := selectVersionedReturn(v2Ret, v1Ret)
	if !ret.IsSuccess() {
		return nvml.Memory_v2{}, partitionQueryReason(ret)
	}
	return memInfo, device.AcceleratorProcessReasonNone
}

// migDeviceHandles maps each of a card's live partition identifiers to the MIG device handle that
// addresses it, which is the handle a partition's own memory is read on.
func migDeviceHandles(dev nvml.Device) (map[string]nvml.MigDevice, device.AcceleratorProcessReason) {
	count, ret := dev.GetMaxMigDeviceCount()
	if !ret.IsSuccess() {
		return nil, partitionQueryReason(ret)
	}

	handles := make(map[string]nvml.MigDevice, count)
	ambiguous := make(map[string]struct{})
	for i := 0; i < count; i++ {
		mig, ret := dev.GetMigDeviceHandleByIndex(i)
		if !ret.IsSuccess() || mig == nil {
			continue
		}
		uuid, ret := mig.GetUUID()
		if !ret.IsSuccess() || uuid == "" {
			continue
		}
		if _, dup := ambiguous[uuid]; dup {
			continue
		}
		if _, dup := handles[uuid]; dup {
			delete(handles, uuid)
			ambiguous[uuid] = struct{}{}
			continue
		}
		handles[uuid] = mig
	}
	return handles, device.AcceleratorProcessReasonNone
}

// partitionQueryReason classifies what a partition read answered.
func partitionQueryReason(ret nvml.Return) device.AcceleratorProcessReason {
	switch {
	case ret.IsSuccess():
		return device.AcceleratorProcessReasonNone
	case ret == nvml.ERROR_NOT_SUPPORTED, ret.IsAPIUnavailable(), ret == nvml.ERROR_FUNCTION_NOT_FOUND:
		return device.AcceleratorProcessReasonUnsupported
	case ret == nvml.ERROR_NO_PERMISSION:
		return device.AcceleratorProcessReasonPermission
	}
	return device.AcceleratorProcessReasonDriverError
}
