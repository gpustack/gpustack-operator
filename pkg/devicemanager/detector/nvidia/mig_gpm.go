// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package nvidia

import (
	"maps"
	"math"
	"sync"
	"time"

	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding/nvml"
	"gpustack.ai/gpustack/pkg/device"
)

const (
	migGpmMinInterval = 150 * time.Millisecond
	migGpmMaxInterval = 300 * time.Second
	migGpmColdWait    = 150 * time.Millisecond
)

type migGpmCacheKey struct {
	parentUUID    string
	migUUID       string
	gpuInstanceID uint32
}

type migGpmGIKey struct {
	parentUUID    string
	gpuInstanceID uint32
}

type migGpmTarget struct {
	migUUID       string
	gpuInstanceID uint32
}

type migGpmCard[D any] struct {
	parentUUID string
	dev        D
	targets    []migGpmTarget
}

type migGpmMeasurement struct {
	coresPercent *uint32
	coresReason  device.AcceleratorProcessReason
}

type migGpmPassResult struct {
	cardReasons map[string]device.AcceleratorProcessReason
	partitions  map[migGpmCacheKey]migGpmMeasurement
}

type migTickPartitionKey struct {
	parentUUID string
	migUUID    string
}

type migGpmTickCache struct {
	cardReasons map[string]device.AcceleratorProcessReason
	partitions  map[migTickPartitionKey]migGpmMeasurement
}

func (c migGpmTickCache) lookup(parentUUID, migUUID string) (migGpmMeasurement, bool) {
	if len(c.partitions) > 0 {
		if m, ok := c.partitions[migTickPartitionKey{parentUUID: parentUUID, migUUID: migUUID}]; ok {
			if m.coresPercent != nil {
				v := *m.coresPercent
				m.coresPercent = &v
			}
			return m, true
		}
	}
	if len(c.cardReasons) > 0 {
		if reason, ok := c.cardReasons[parentUUID]; ok && reason != device.AcceleratorProcessReasonNone {
			return migGpmMeasurement{coresReason: reason}, true
		}
	}
	return migGpmMeasurement{}, false
}

func cloneMigGpmTickCache(res migGpmPassResult) migGpmTickCache {
	cache := migGpmTickCache{}
	if len(res.cardReasons) > 0 {
		cache.cardReasons = maps.Clone(res.cardReasons)
	}
	if len(res.partitions) > 0 {
		cache.partitions = make(map[migTickPartitionKey]migGpmMeasurement, len(res.partitions))
		for k, m := range res.partitions {
			copied := migGpmMeasurement{coresReason: m.coresReason}
			if m.coresPercent != nil {
				v := *m.coresPercent
				copied.coresPercent = &v
			}
			cache.partitions[migTickPartitionKey{
				parentUUID: k.parentUUID,
				migUUID:    k.migUUID,
			}] = copied
		}
	}
	return cache
}

type migGpmBackend[D any, S any] interface {
	QueryDeviceSupport(dev D) (nvml.GpmSupport, nvml.Return)
	SampleAlloc() (S, nvml.Return)
	SampleFree(sample S) nvml.Return
	MigSampleGet(dev D, gpuInstanceID uint32, sample S) nvml.Return
	MetricsGet(sample1, sample2 S, metricIDs ...nvml.GpmMetricId) ([]nvml.GpmMetric, nvml.Return)
}

type nvmlGpmBackend struct {
	lib *nvml.NVML
}

func (b nvmlGpmBackend) QueryDeviceSupport(dev nvml.Device) (nvml.GpmSupport, nvml.Return) {
	return dev.GpmQueryDeviceSupport()
}

func (b nvmlGpmBackend) SampleAlloc() (nvml.GpmSample, nvml.Return) {
	return b.lib.GpmSampleAlloc()
}

func (b nvmlGpmBackend) SampleFree(sample nvml.GpmSample) nvml.Return {
	return b.lib.GpmSampleFree(sample)
}

func (b nvmlGpmBackend) MigSampleGet(dev nvml.Device, gpuInstanceID uint32, sample nvml.GpmSample) nvml.Return {
	return dev.GpmMigSampleGet(gpuInstanceID, sample)
}

func (b nvmlGpmBackend) MetricsGet(
	sample1, sample2 nvml.GpmSample, metricIDs ...nvml.GpmMetricId,
) ([]nvml.GpmMetric, nvml.Return) {
	return b.lib.GpmMetricsGet(sample1, sample2, metricIDs...)
}

type migGpmCacheEntry[S any] struct {
	sample     S
	capturedAt time.Time
	keys       map[migGpmCacheKey]struct{}
}

type migGpmSampler[D any, S any] struct {
	backend migGpmBackend[D, S]
	logger  klog.Logger
	now     func() time.Time
	sleep   func(time.Duration)

	mu         sync.Mutex
	closed     bool
	generation uint64
	entries    map[migGpmGIKey]*migGpmCacheEntry[S]
}

func newNVMLMigGpmSampler(lib *nvml.NVML, logger klog.Logger) *migGpmSampler[nvml.Device, nvml.GpmSample] {
	return newMigGpmSampler[nvml.Device, nvml.GpmSample](
		nvmlGpmBackend{lib: lib},
		logger,
		time.Now,
		time.Sleep,
	)
}

func newMigGpmSampler[D, S any](
	backend migGpmBackend[D, S],
	logger klog.Logger,
	now func() time.Time,
	sleep func(time.Duration),
) *migGpmSampler[D, S] {
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = time.Sleep
	}
	return &migGpmSampler[D, S]{
		backend: backend,
		logger:  logger,
		now:     now,
		sleep:   sleep,
		entries: make(map[migGpmGIKey]*migGpmCacheEntry[S]),
	}
}

type migGpmSampleState int

const (
	migGpmStateCold migGpmSampleState = iota
	migGpmStateSteady
	migGpmStateRapid
)

type migGpmSampleSlot[S any] struct {
	sample S
	active bool
}

type migGpmGIWork[D any, S any] struct {
	giKey         migGpmGIKey
	dev           D
	keys          []migGpmCacheKey
	preservedKeys map[migGpmCacheKey]struct{}
	state         migGpmSampleState
	sample1       *migGpmSampleSlot[S]
	sample2       *migGpmSampleSlot[S]
	sample2At     time.Time
	result        migGpmMeasurement
	hasResult     bool
}

// Sample performs one batched rolling GPM SM_UTIL pass across all supplied MIG-enabled cards.
// It queries GPM support once per physical card, prunes stale cached samples, deduplicates
// hardware captures per (parentUUID, gpuInstanceID), executes at most one shared cold-start
// wait outside the sampler mutex, and frees every unretained sample on all exit and panic paths.
func (s *migGpmSampler[D, S]) Sample(cards []migGpmCard[D]) migGpmPassResult {
	return s.sample(cards, true)
}

// SampleWithoutPruning performs a batched rolling GPM SM_UTIL pass for a partial subset of
// partitions (such as standalone fallback in MonitorAcceleratorPartitions) without evicting
// retained samples belonging to unrelated cards or GPU instances.
func (s *migGpmSampler[D, S]) SampleWithoutPruning(cards []migGpmCard[D]) migGpmPassResult {
	return s.sample(cards, false)
}

func (s *migGpmSampler[D, S]) sample(cards []migGpmCard[D], prune bool) migGpmPassResult {
	res := migGpmPassResult{
		cardReasons: make(map[string]device.AcceleratorProcessReason, len(cards)),
		partitions:  make(map[migGpmCacheKey]migGpmMeasurement),
	}
	if s == nil {
		return res
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return res
	}
	s.mu.Unlock()

	var (
		activeGIs       = make(map[migGpmGIKey]int)
		activeCacheKeys = make(map[migGpmCacheKey]struct{})
		works           = make([]migGpmGIWork[D, S], 0)
		seenCards       = make(map[string]struct{}, len(cards))
	)

	// Phase 1: Query GPM support once per MIG-enabled physical card outside the mutex.
	for _, card := range cards {
		if _, dup := seenCards[card.parentUUID]; dup {
			continue
		}
		seenCards[card.parentUUID] = struct{}{}

		support, ret := s.backend.QueryDeviceSupport(card.dev)
		if reason := classifyGpmSupport(support, ret); reason != device.AcceleratorProcessReasonNone {
			res.cardReasons[card.parentUUID] = reason
			for _, target := range card.targets {
				key := migGpmCacheKey{
					parentUUID:    card.parentUUID,
					migUUID:       target.migUUID,
					gpuInstanceID: target.gpuInstanceID,
				}
				res.partitions[key] = migGpmMeasurement{coresReason: reason}
			}
			continue
		}

		res.cardReasons[card.parentUUID] = device.AcceleratorProcessReasonNone
		for _, target := range card.targets {
			key := migGpmCacheKey{
				parentUUID:    card.parentUUID,
				migUUID:       target.migUUID,
				gpuInstanceID: target.gpuInstanceID,
			}
			if _, dup := activeCacheKeys[key]; dup {
				continue
			}
			activeCacheKeys[key] = struct{}{}

			giKey := migGpmGIKey{
				parentUUID:    card.parentUUID,
				gpuInstanceID: target.gpuInstanceID,
			}
			idx, exists := activeGIs[giKey]
			if !exists {
				idx = len(works)
				activeGIs[giKey] = idx
				works = append(works, migGpmGIWork[D, S]{
					giKey: giKey,
					dev:   card.dev,
				})
			}
			works[idx].keys = append(works[idx].keys, key)
		}
	}

	var owned []*migGpmSampleSlot[S]
	own := func(sample S) *migGpmSampleSlot[S] {
		slot := &migGpmSampleSlot[S]{sample: sample, active: true}
		owned = append(owned, slot)
		return slot
	}
	freeSlot := func(slot *migGpmSampleSlot[S]) {
		if slot == nil || !slot.active {
			return
		}
		slot.active = false
		if ret := s.backend.SampleFree(slot.sample); !ret.IsSuccess() {
			s.logger.V(4).Error(ret, "failed to free NVML GPM sample")
		}
	}
	defer func() {
		for _, slot := range owned {
			freeSlot(slot)
		}
	}()

	// Phase 2: Prune stale entries and classify active GI work items under the mutex.
	var staleSlots []*migGpmSampleSlot[S]
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return res
	}
	gen := s.generation
	now := s.now()

	if prune {
		for giKey, entry := range s.entries {
			if _, activeGI := activeGIs[giKey]; !activeGI {
				staleSlots = append(staleSlots, own(entry.sample))
				delete(s.entries, giKey)
				continue
			}
			for k := range entry.keys {
				if _, ok := activeCacheKeys[k]; !ok {
					delete(entry.keys, k)
				}
			}
			if len(entry.keys) == 0 {
				staleSlots = append(staleSlots, own(entry.sample))
				delete(s.entries, giKey)
			}
		}
	}

	for i := range works {
		w := &works[i]
		entry, ok := s.entries[w.giKey]
		if !ok {
			w.state = migGpmStateCold
			continue
		}
		if !prune {
			allKnown := true
			for _, k := range w.keys {
				if _, found := entry.keys[k]; !found {
					allKnown = false
					break
				}
			}
			if !allKnown {
				staleSlots = append(staleSlots, own(entry.sample))
				delete(s.entries, w.giKey)
				w.state = migGpmStateCold
				continue
			}
		}
		elapsed := now.Sub(entry.capturedAt)
		switch {
		case elapsed > migGpmMaxInterval:
			staleSlots = append(staleSlots, own(entry.sample))
			delete(s.entries, w.giKey)
			if !prune {
				w.preservedKeys = maps.Clone(entry.keys)
			}
			w.state = migGpmStateCold
		case elapsed < migGpmMinInterval:
			w.state = migGpmStateRapid
		default:
			w.sample1 = own(entry.sample)
			delete(s.entries, w.giKey)
			if !prune {
				w.preservedKeys = maps.Clone(entry.keys)
			}
			w.state = migGpmStateSteady
		}
	}
	s.mu.Unlock()

	// Free pruned and expired handles outside the mutex before allocating new buffers.
	for _, slot := range staleSlots {
		freeSlot(slot)
	}

	if len(works) == 0 {
		return res
	}

	// Phase 3a: Capture sample1 for all cold/expired and rapid-poll targets outside the mutex.
	needColdWait := false
	for i := range works {
		w := &works[i]
		if w.state != migGpmStateCold && w.state != migGpmStateRapid {
			continue
		}
		s1, ret := s.backend.SampleAlloc()
		if !ret.IsSuccess() {
			w.result = migGpmMeasurement{coresReason: classifyGpmRuntimeError(ret)}
			w.hasResult = true
			continue
		}
		w.sample1 = own(s1)

		if ret := s.backend.MigSampleGet(w.dev, w.giKey.gpuInstanceID, w.sample1.sample); !ret.IsSuccess() {
			w.result = migGpmMeasurement{coresReason: classifyGpmRuntimeError(ret)}
			w.hasResult = true
			freeSlot(w.sample1)
			continue
		}
		needColdWait = true
	}

	// Phase 3b: One shared cold wait across the entire batch, outside the mutex.
	if needColdWait {
		s.sleep(migGpmColdWait)
	}

	// Phase 3c: Capture sample2 and compute GPM_METRIC_SM_UTIL for all active targets.
	for i := range works {
		w := &works[i]
		if w.hasResult {
			continue
		}

		s2, ret := s.backend.SampleAlloc()
		if !ret.IsSuccess() {
			w.result = migGpmMeasurement{coresReason: classifyGpmRuntimeError(ret)}
			w.hasResult = true
			freeSlot(w.sample1)
			continue
		}
		w.sample2 = own(s2)

		if ret := s.backend.MigSampleGet(w.dev, w.giKey.gpuInstanceID, w.sample2.sample); !ret.IsSuccess() {
			w.result = migGpmMeasurement{coresReason: classifyGpmRuntimeError(ret)}
			w.hasResult = true
			freeSlot(w.sample1)
			freeSlot(w.sample2)
			continue
		}
		w.sample2At = s.now()

		metrics, ret := s.backend.MetricsGet(w.sample1.sample, w.sample2.sample, nvml.GPM_METRIC_SM_UTIL)
		freeSlot(w.sample1)

		pct, reason := parseGpmSMUtil(metrics, ret)
		w.result = migGpmMeasurement{
			coresPercent: pct,
			coresReason:  reason,
		}
		w.hasResult = true

		if w.state == migGpmStateRapid || pct == nil {
			freeSlot(w.sample2)
		}
	}

	// Phase 4: Store retained sample2 handles under the mutex, guarding against Close/Reset/races.
	s.mu.Lock()
	if !s.closed && s.generation == gen {
		for i := range works {
			w := &works[i]
			if w.state == migGpmStateRapid || w.sample2 == nil || !w.sample2.active {
				continue
			}
			if existing, exists := s.entries[w.giKey]; exists {
				if !w.sample2At.After(existing.capturedAt) {
					continue
				}
				own(existing.sample)
			}
			keySet := make(map[migGpmCacheKey]struct{}, len(w.keys)+len(w.preservedKeys))
			maps.Copy(keySet, w.preservedKeys)
			for _, k := range w.keys {
				keySet[k] = struct{}{}
			}
			s.entries[w.giKey] = &migGpmCacheEntry[S]{
				sample:     w.sample2.sample,
				capturedAt: w.sample2At,
				keys:       keySet,
			}
			w.sample2.active = false
		}
	}
	s.mu.Unlock()

	for i := range works {
		w := &works[i]
		for _, k := range w.keys {
			m := migGpmMeasurement{coresReason: w.result.coresReason}
			if w.result.coresPercent != nil {
				v := *w.result.coresPercent
				m.coresPercent = &v
			}
			res.partitions[k] = m
		}
	}

	return res
}

// Reset invalidates in-flight sample stores and frees all retained GPM sample handles.
func (s *migGpmSampler[D, S]) Reset() {
	if s == nil {
		return
	}
	drained := s.drain(false)
	s.freeDrained(drained)
}

// Close permanently disables caching, invalidates in-flight stores, and frees all retained samples.
func (s *migGpmSampler[D, S]) Close() {
	if s == nil {
		return
	}
	drained := s.drain(true)
	s.freeDrained(drained)
}

func (s *migGpmSampler[D, S]) drain(markClosed bool) []S {
	s.mu.Lock()
	defer s.mu.Unlock()

	if markClosed {
		s.closed = true
	}
	s.generation++
	if len(s.entries) == 0 {
		return nil
	}
	drained := make([]S, 0, len(s.entries))
	for k, entry := range s.entries {
		drained = append(drained, entry.sample)
		delete(s.entries, k)
	}
	return drained
}

func (s *migGpmSampler[D, S]) freeDrained(samples []S) {
	for _, sample := range samples {
		if ret := s.backend.SampleFree(sample); !ret.IsSuccess() {
			s.logger.V(4).Error(ret, "failed to free NVML GPM sample")
		}
	}
}

func classifyGpmSupport(support nvml.GpmSupport, ret nvml.Return) device.AcceleratorProcessReason {
	switch {
	case ret == nvml.ERROR_NO_PERMISSION:
		return device.AcceleratorProcessReasonPermission
	case ret.IsAPIUnavailable(), ret == nvml.ERROR_NOT_SUPPORTED:
		return device.AcceleratorProcessReasonUnsupported
	case !ret.IsSuccess():
		return device.AcceleratorProcessReasonDriverError
	case support.IsSupportedDevice == 0:
		return device.AcceleratorProcessReasonUnsupported
	default:
		return device.AcceleratorProcessReasonNone
	}
}

func classifyGpmRuntimeError(ret nvml.Return) device.AcceleratorProcessReason {
	switch {
	case ret.IsSuccess():
		return device.AcceleratorProcessReasonNone
	case ret == nvml.ERROR_NO_PERMISSION:
		return device.AcceleratorProcessReasonPermission
	case ret.IsAPIUnavailable(), ret == nvml.ERROR_NOT_SUPPORTED:
		return device.AcceleratorProcessReasonUnsupported
	default:
		return device.AcceleratorProcessReasonDriverError
	}
}

func parseGpmSMUtil(metrics []nvml.GpmMetric, ret nvml.Return) (*uint32, device.AcceleratorProcessReason) {
	if !ret.IsSuccess() {
		return nil, classifyGpmRuntimeError(ret)
	}
	if len(metrics) == 0 {
		return nil, device.AcceleratorProcessReasonDriverError
	}
	if !nvml.Return(metrics[0].NvmlReturn).IsSuccess() {
		return nil, classifyGpmRuntimeError(nvml.Return(metrics[0].NvmlReturn))
	}
	v := metrics[0].Value
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil, device.AcceleratorProcessReasonDriverError
	}
	if v < 0 {
		v = 0
	} else if v > 100 {
		v = 100
	}
	pct := uint32(math.Round(v))
	return &pct, device.AcceleratorProcessReasonNone
}
