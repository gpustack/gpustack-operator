// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package thead

import (
	"time"

	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/hgml"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

// The partition query is reached by a type assertion on the detector, so a signature that drifts
// away from the interface would disable the whole feature silently rather than failing to build.
var _ device.AcceleratorPartitionDetector = (*thead)(nil)

// MonitorAcceleratorPartitions implements device.AcceleratorPartitionDetector: it reports what one
// hardware partition of a PPU holds, so an Instance granted a partition reads that partition's own
// capacity, memory usage, and GPM compute utilization rather than the parent card's.
//
// Each partition is addressed by the identifier recorded by the allocation. Compute utilization
// reuses the current monitor tick's batched GPM pass when available, falling back to one batched
// rolling GPM pass across requested cards only when called outside a monitor tick or for partitions
// created after MonitorAccelerator ran.
func (in *thead) MonitorAcceleratorPartitions(
	noPciCheck bool, requests []device.AcceleratorPartitionRequest,
) (_ device.AcceleratorPartitionsGroup, err error) {
	grp := device.AcceleratorPartitionsGroup{Manufacturer: Manufacturer}

	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to monitor thead device partitions")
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
		in.logger.Info("no thead pci devices found for allocated partitions",
			"partitions", len(requests))
		grp.Partitions = unreadAcceleratorPartitions(
			requests, device.AcceleratorProcessReasonDriverError,
		)
		return grp, nil
	}

	in.init()

	cnt, ret := in.hgml.DeviceGetCount()
	if !ret.IsSuccess() || cnt == 0 {
		in.logger.V(3).Error(ret, "failed to count devices for allocated partitions",
			"count", cnt, "partitions", len(requests))
		grp.Partitions = unreadAcceleratorPartitions(
			requests, device.AcceleratorProcessReasonDriverError,
		)
		return grp, nil
	}

	tickCache := in.getMigGpmTickCache()
	byCard := partitionRequestsByCard(requests)

	type collectedPartition struct {
		memInfo   hgml.Memory_v2
		memReason device.AcceleratorProcessReason
		reading   migGpmReading
		hasCores  bool
	}
	type collectedCard struct {
		uuid       string
		logger     klog.Logger
		requests   []device.AcceleratorPartitionRequest
		migEnabled bool
		migReason  device.AcceleratorProcessReason
		walkReason device.AcceleratorProcessReason
		partitions map[string]collectedPartition
	}

	cards := make([]collectedCard, 0, len(byCard))
	var fallbackCards []migGpmCard[hgml.Device]

	for i := 0; i < cnt; i++ {
		logger := in.logger.WithValues("index", i)

		dev, ret := in.hgml.DeviceGetHandleByIndex(i)
		if !ret.IsSuccess() {
			logger.V(3).Error(ret, "failed to get device handle")
			continue
		}

		// The identity is resolved first, so a card holding no partition of ours costs one cheap
		// call and no partition enumeration at all.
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

		card := collectedCard{
			uuid:     uuid,
			logger:   logger,
			requests: cardRequests,
		}

		current, _, migRet := dev.GetMigMode()
		switch {
		case !migRet.IsSuccess():
			card.migReason = partitionQueryReason(migRet)
		case current != hgml.DEVICE_MIG_ENABLE:
			card.migReason = device.AcceleratorProcessReasonUnsupported
		default:
			card.migEnabled = true
			card.migReason = device.AcceleratorProcessReasonNone
		}

		if !card.migEnabled {
			cards = append(cards, card)
			continue
		}

		hasAddressable := false
		for _, req := range cardRequests {
			if req.ID != "" {
				hasAddressable = true
				break
			}
		}
		if !hasAddressable {
			cards = append(cards, card)
			continue
		}

		handles, handleReason := migDeviceHandles(dev)
		card.walkReason = handleReason
		if handleReason != device.AcceleratorProcessReasonNone {
			cards = append(cards, card)
			continue
		}

		card.partitions = make(map[string]collectedPartition, len(cardRequests))
		var fallbackTargets []migGpmTarget
		for _, req := range cardRequests {
			if req.ID == "" {
				continue
			}
			if _, alreadyRead := card.partitions[req.ID]; alreadyRead {
				continue
			}
			mig, found := handles[req.ID]
			if !found {
				continue
			}

			memHandler := mig.GetMemoryInfoV()
			memInfo, memReason := readPartitionMemory(memHandler.V2, memHandler.V1)
			entry := collectedPartition{
				memInfo:   memInfo,
				memReason: memReason,
			}

			// Reuse the current tick's GPM result when available to avoid a second GPM pass.
			partKey := migGpmPartitionKey{parentUUID: uuid, migUUID: req.ID}
			if tickCache.valid {
				if reading, ok := tickCache.partitions[partKey]; ok {
					entry.reading = reading
					entry.hasCores = true
				} else if cardReason, ok := tickCache.cardReasons[uuid]; ok && cardReason != device.AcceleratorProcessReasonNone {
					entry.reading = migGpmReading{reason: cardReason}
					entry.hasCores = true
				}
			}

			if !entry.hasCores {
				giID, giRet := mig.GetGpuInstanceId()
				if giRet.IsSuccess() {
					fallbackTargets = append(fallbackTargets, migGpmTarget{
						migUUID:       req.ID,
						gpuInstanceID: giID,
					})
				} else {
					entry.reading = migGpmReading{reason: partitionQueryReason(giRet)}
					entry.hasCores = true
				}
			}

			card.partitions[req.ID] = entry
		}

		if len(fallbackTargets) > 0 {
			fallbackCards = append(fallbackCards, migGpmCard[hgml.Device]{
				parentUUID: uuid,
				dev:        dev,
				targets:    fallbackTargets,
			})
		}
		cards = append(cards, card)
	}

	// Run at most one batched standalone GPM pass for any uncached partitions across all cards.
	var fallbackResult migGpmPassResult
	if len(fallbackCards) > 0 {
		fallbackResult = in.migGpm.SampleWithoutPruning(fallbackCards)
	}

	grp.Partitions = make([]device.AcceleratorPartition, 0, len(requests))
	for i := range cards {
		card := &cards[i]
		src := migPartitionSource{
			migEnabled: func() (bool, device.AcceleratorProcessReason) {
				return card.migEnabled, card.migReason
			},
			partitionByID: func(id string) (migPartition, device.AcceleratorProcessReason, bool) {
				if card.walkReason != device.AcceleratorProcessReasonNone {
					return migPartition{}, card.walkReason, false
				}
				entry, ok := card.partitions[id]
				if !ok {
					return migPartition{}, device.AcceleratorProcessReasonNone, false
				}
				reading := entry.reading
				if !entry.hasCores {
					key := migGpmPartitionKey{parentUUID: card.uuid, migUUID: id}
					if r, exists := fallbackResult.partitions[key]; exists {
						reading = r
					} else if cardReason, exists := fallbackResult.cardReasons[card.uuid]; exists && cardReason != device.AcceleratorProcessReasonNone {
						reading = migGpmReading{reason: cardReason}
					} else {
						reading = migGpmReading{reason: device.AcceleratorProcessReasonDriverError}
					}
				}
				return migPartition{
					id:           id,
					totalBytes:   entry.memInfo.Total,
					usedBytes:    entry.memInfo.Used,
					coresPercent: reading.coresPercent,
					coresReason:  reading.reason,
				}, entry.memReason, true
			},
		}

		partitions := resolvePartitions(card.requests, src)
		for j := range partitions {
			if partitions[j].MemoryReason != device.AcceleratorProcessReasonNone {
				card.logger.V(3).Info("no partition memory", "device", card.uuid,
					"profile", partitions[j].Profile, "reason", partitions[j].MemoryReason)
			}
		}
		grp.Partitions = append(grp.Partitions, partitions...)
	}

	// A request whose card no enumerated handle answered for — a handle or UUID call that failed, or
	// a card that has left the machine while an allocation still names a partition on it.
	for _, cardRequests := range byCard {
		grp.Partitions = append(grp.Partitions, unreadAcceleratorPartitions(
			cardRequests, device.AcceleratorProcessReasonDriverError,
		)...)
	}

	return grp, nil
}

// migPartition is what one partition reports about itself: its identifier, memory figures,
// and GPM compute utilization reading.
type migPartition struct {
	id           string
	totalBytes   uint64
	usedBytes    uint64
	coresPercent *uint32
	coresReason  device.AcceleratorProcessReason
}

// migPartitionSource is the driver-facing half of partition resolution. Each read is a closure so
// matching stays hardware-free and unit-testable.
type migPartitionSource struct {
	// migEnabled reports whether the card is partitioned at all.
	migEnabled func() (bool, device.AcceleratorProcessReason)
	// partitionByID reads the partition the allocation named. The bool reports whether the card
	// carries a partition under that identifier at all.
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

		read, memReason, found := src.partitionByID(req.ID)
		if !found {
			if memReason == device.AcceleratorProcessReasonNone {
				memReason = device.AcceleratorProcessReasonDriverError
			}
			partition.MemoryReason = memReason
			partition.CoresReason = memReason
			partitions = append(partitions, partition)
			continue
		}

		if memReason == device.AcceleratorProcessReasonNone {
			total := read.totalBytes
			used := read.usedBytes
			partition.ID = read.id
			partition.MemoryTotalBytes = &total
			partition.MemoryUsedBytes = &used
		}
		partition.MemoryReason = memReason

		if read.coresPercent != nil {
			if partition.ID == "" {
				partition.ID = read.id
			}
			cores := *read.coresPercent
			partition.CoresPercent = &cores
			partition.CoresReason = device.AcceleratorProcessReasonNone
		} else {
			coresReason := read.coresReason
			if coresReason == device.AcceleratorProcessReasonNone {
				coresReason = device.AcceleratorProcessReasonDriverError
			}
			partition.CoresReason = coresReason
		}

		partitions = append(partitions, partition)
	}
	return partitions
}

// readPartitionMemory reads partition memory with V2 and falls back to V1 while preserving V2
// hardware or permission errors via selectVersionedReturn.
func readPartitionMemory(
	readV2, readV1 func() (hgml.Memory_v2, hgml.Return),
) (hgml.Memory_v2, device.AcceleratorProcessReason) {
	memInfo, v2Ret := readV2()
	if v2Ret.IsSuccess() {
		return memInfo, device.AcceleratorProcessReasonNone
	}
	memInfo, v1Ret := readV1()
	ret := selectVersionedReturn(v2Ret, v1Ret)
	if !ret.IsSuccess() {
		return hgml.Memory_v2{}, partitionQueryReason(ret)
	}
	return memInfo, device.AcceleratorProcessReasonNone
}

// migDeviceHandles maps each of a card's live partition identifiers to the MIG device handle that
// addresses it.
func migDeviceHandles(dev hgml.Device) (map[string]hgml.MigDevice, device.AcceleratorProcessReason) {
	count, ret := dev.GetMaxMigDeviceCount()
	if !ret.IsSuccess() {
		return nil, partitionQueryReason(ret)
	}

	handles := make(map[string]hgml.MigDevice, count)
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

// partitionRequestsByCard groups the requests by the parent accelerator each one names.
func partitionRequestsByCard(
	requests []device.AcceleratorPartitionRequest,
) map[string][]device.AcceleratorPartitionRequest {
	byCard := make(map[string][]device.AcceleratorPartitionRequest)
	for _, req := range requests {
		byCard[req.DeviceID] = append(byCard[req.DeviceID], req)
	}
	return byCard
}

// unreadAcceleratorPartitions answers every request with no figure and the given reason for both
// memory and compute, for paths that never reach a partition's handle at all.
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

// partitionQueryReason classifies what a partition read answered.
func partitionQueryReason(ret hgml.Return) device.AcceleratorProcessReason {
	switch {
	case ret.IsSuccess():
		return device.AcceleratorProcessReasonNone
	case ret == hgml.ERROR_NOT_SUPPORTED, ret.IsAPIUnavailable(), ret == hgml.ERROR_FUNCTION_NOT_FOUND:
		return device.AcceleratorProcessReasonUnsupported
	case ret == hgml.ERROR_NO_PERMISSION:
		return device.AcceleratorProcessReasonPermission
	}
	return device.AcceleratorProcessReasonDriverError
}
