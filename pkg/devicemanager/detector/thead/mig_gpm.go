package thead

import (
	"errors"
	"math"
	"sync"
	"time"

	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding/hgml"
	"gpustack.ai/gpustack/pkg/device"
)

const (
	migGpmMinInterval = 150 * time.Millisecond
	migGpmMaxInterval = 300 * time.Second
	migGpmColdWait    = 150 * time.Millisecond
)

// migGpmBackend abstracts the HGML GPM primitives so the rolling sampler can be tested
// deterministically without loading a shared library.
type migGpmBackend[D, S any] interface {
	QueryDeviceSupport(dev D) (hgml.GpmSupport, hgml.Return)
	SampleAlloc() (S, hgml.Return)
	SampleFree(sample S) hgml.Return
	IsZero(sample S) bool
	MigSampleGet(dev D, gpuInstanceID uint32, sample S) hgml.Return
	MetricsGet(sample1, sample2 S, metricIDs ...hgml.GpmMetricId) ([]hgml.GpmMetric, hgml.Return)
}

type hgmlGpmBackend struct {
	lib *hgml.HGML
}

func (b hgmlGpmBackend) QueryDeviceSupport(dev hgml.Device) (hgml.GpmSupport, hgml.Return) {
	return dev.GpmQueryDeviceSupport()
}

func (b hgmlGpmBackend) SampleAlloc() (hgml.GpmSample, hgml.Return) {
	return b.lib.GpmSampleAlloc()
}

func (b hgmlGpmBackend) SampleFree(sample hgml.GpmSample) hgml.Return {
	return b.lib.GpmSampleFree(sample)
}

func (b hgmlGpmBackend) IsZero(sample hgml.GpmSample) bool {
	return sample.IsZero()
}

func (b hgmlGpmBackend) MigSampleGet(dev hgml.Device, gpuInstanceID uint32, sample hgml.GpmSample) hgml.Return {
	return dev.GpmMigSampleGet(gpuInstanceID, sample)
}

func (b hgmlGpmBackend) MetricsGet(
	sample1, sample2 hgml.GpmSample, metricIDs ...hgml.GpmMetricId,
) ([]hgml.GpmMetric, hgml.Return) {
	return b.lib.GpmMetricsGet(sample1, sample2, metricIDs...)
}

// migGpmKey tracks MIG instance lifecycle membership so destroying and recreating a MIG
// with the same GPU instance ID and a new MIG UUID prunes the stale sample.
type migGpmKey struct {
	parentUUID    string
	migUUID       string
	gpuInstanceID uint32
}

// migGpmGIKey deduplicates hardware GpmMigSampleGet calls within one pass across
// compute instances sharing a GPU instance.
type migGpmGIKey struct {
	parentUUID    string
	gpuInstanceID uint32
}

// migGpmPartitionKey indexes per-partition GPM readings in pass results and the tick cache.
type migGpmPartitionKey struct {
	parentUUID string
	migUUID    string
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

type migGpmReading struct {
	coresPercent *uint32
	reason       device.AcceleratorProcessReason
}

type migGpmPassResult struct {
	cardReasons map[string]device.AcceleratorProcessReason
	partitions  map[migGpmPartitionKey]migGpmReading
}

type migGpmTickCache struct {
	valid       bool
	cardReasons map[string]device.AcceleratorProcessReason
	partitions  map[migGpmPartitionKey]migGpmReading
}

type cachedMigSample[S any] struct {
	sample     S
	capturedAt time.Time
	refs       int
}

type migGpmSampler[D, S any] struct {
	backend     migGpmBackend[D, S]
	logger      klog.Logger
	minInterval time.Duration
	maxInterval time.Duration
	coldWait    time.Duration
	now         func() time.Time
	sleep       func(time.Duration)

	mu         sync.Mutex
	closed     bool
	generation uint64
	entries    map[migGpmKey]*cachedMigSample[S]
}

func newMigGpmSampler[D, S any](backend migGpmBackend[D, S], logger klog.Logger) *migGpmSampler[D, S] {
	return &migGpmSampler[D, S]{
		backend:     backend,
		logger:      logger,
		minInterval: migGpmMinInterval,
		maxInterval: migGpmMaxInterval,
		coldWait:    migGpmColdWait,
		now:         time.Now,
		sleep:       time.Sleep,
		entries:     make(map[migGpmKey]*cachedMigSample[S]),
	}
}

type giSamplingMode int

const (
	giModeSteady giSamplingMode = iota
	giModeCold
	giModeIsolated
)

type giSamplingGroup[D any] struct {
	giKey      migGpmGIKey
	dev        D
	memberKeys []migGpmKey
}

type giSamplingWork[D, S any] struct {
	group      giSamplingGroup[D]
	mode       giSamplingMode
	sample1    S
	hasSample1 bool
	sample2    S
	hasSample2 bool
	capturedAt time.Time
	reading    migGpmReading
	failed     bool
}

// Sample runs one batched rolling GPM pass across all live MIG targets on the given cards
// and prunes any cached samples whose keys are absent from this pass.
func (s *migGpmSampler[D, S]) Sample(cards []migGpmCard[D]) migGpmPassResult {
	return s.sample(cards, true)
}

// SampleWithoutPruning runs one batched rolling GPM pass for a subset of MIG targets
// without pruning cached entries belonging to other cards or partitions.
func (s *migGpmSampler[D, S]) SampleWithoutPruning(cards []migGpmCard[D]) migGpmPassResult {
	return s.sample(cards, false)
}

// Reset discards and frees all retained GPM samples while keeping the sampler usable.
func (s *migGpmSampler[D, S]) Reset() {
	if s == nil {
		return
	}

	s.mu.Lock()
	s.generation++
	toFree := s.drainEntriesLocked()
	s.mu.Unlock()

	_ = s.freeSamples(toFree)
}

// Close marks the sampler closed and frees all retained GPM samples.
// Safe to call multiple times or before any sample has been allocated.
func (s *migGpmSampler[D, S]) Close() error {
	if s == nil {
		return nil
	}

	s.mu.Lock()
	s.closed = true
	s.generation++
	toFree := s.drainEntriesLocked()
	s.mu.Unlock()

	return s.freeSamples(toFree)
}

func (s *migGpmSampler[D, S]) sample(cards []migGpmCard[D], prune bool) migGpmPassResult {
	res := migGpmPassResult{
		cardReasons: make(map[string]device.AcceleratorProcessReason, len(cards)),
		partitions:  make(map[migGpmPartitionKey]migGpmReading),
	}
	if s == nil {
		return res
	}

	// Fast check before making driver calls if the sampler is already closed.
	s.mu.Lock()
	isClosed := s.closed
	s.mu.Unlock()
	if isClosed {
		for _, card := range cards {
			res.cardReasons[card.parentUUID] = device.AcceleratorProcessReasonDriverError
			for _, t := range card.targets {
				res.partitions[migGpmPartitionKey{parentUUID: card.parentUUID, migUUID: t.migUUID}] = migGpmReading{
					reason: device.AcceleratorProcessReasonDriverError,
				}
			}
		}
		return res
	}

	// Query GPM support once per MIG-enabled physical card outside the mutex.
	activeKeys := make(map[migGpmKey]struct{})
	giIndex := make(map[migGpmGIKey]int)
	var giGroups []giSamplingGroup[D]
	memberSeen := make(map[migGpmKey]struct{})

	for _, card := range cards {
		cardReason, seen := res.cardReasons[card.parentUUID]
		if !seen {
			support, ret := s.backend.QueryDeviceSupport(card.dev)
			cardReason = classifyGpmSupportReturn(support, ret)
			res.cardReasons[card.parentUUID] = cardReason
		}
		if cardReason != device.AcceleratorProcessReasonNone {
			for _, t := range card.targets {
				res.partitions[migGpmPartitionKey{parentUUID: card.parentUUID, migUUID: t.migUUID}] = migGpmReading{
					reason: cardReason,
				}
			}
			continue
		}

		for _, t := range card.targets {
			if t.migUUID == "" {
				continue
			}
			key := migGpmKey{
				parentUUID:    card.parentUUID,
				migUUID:       t.migUUID,
				gpuInstanceID: t.gpuInstanceID,
			}
			activeKeys[key] = struct{}{}
			if _, dup := memberSeen[key]; dup {
				continue
			}
			memberSeen[key] = struct{}{}

			giKey := migGpmGIKey{
				parentUUID:    card.parentUUID,
				gpuInstanceID: t.gpuInstanceID,
			}
			idx, ok := giIndex[giKey]
			if !ok {
				idx = len(giGroups)
				giIndex[giKey] = idx
				giGroups = append(giGroups, giSamplingGroup[D]{
					giKey: giKey,
					dev:   card.dev,
				})
			}
			giGroups[idx].memberKeys = append(giGroups[idx].memberKeys, key)
		}
	}

	// Lock mutex to prune stale entries, snapshot generation, and classify each GI group.
	var (
		gen    uint64
		toFree []S
		work   []*giSamplingWork[D, S]
	)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		for _, grp := range giGroups {
			for _, k := range grp.memberKeys {
				res.partitions[migGpmPartitionKey{parentUUID: k.parentUUID, migUUID: k.migUUID}] = migGpmReading{
					reason: device.AcceleratorProcessReasonDriverError,
				}
			}
		}
		return res
	}

	if prune {
		if len(activeKeys) == 0 {
			s.generation++
			toFree = append(toFree, s.drainEntriesLocked()...)
		} else {
			for k := range s.entries {
				if _, alive := activeKeys[k]; !alive {
					toFree = s.deleteEntryLocked(k, toFree)
				}
			}
		}
	}

	gen = s.generation
	now := s.now()
	work = make([]*giSamplingWork[D, S], 0, len(giGroups))
	for _, grp := range giGroups {
		w := &giSamplingWork[D, S]{group: grp}

		var existing *cachedMigSample[S]
		for _, k := range grp.memberKeys {
			entry, ok := s.entries[k]
			if !ok {
				continue
			}
			if existing == nil || entry.capturedAt.After(existing.capturedAt) {
				existing = entry
			}
		}

		if existing == nil {
			w.mode = giModeCold
		} else {
			elapsed := now.Sub(existing.capturedAt)
			switch {
			case elapsed < s.minInterval:
				// Rapid or negative-elapsed poll: leave cached entries untouched.
				w.mode = giModeIsolated
			case elapsed > s.maxInterval:
				// Expired entry: remove and free old cached sample, then cold-start.
				w.mode = giModeCold
				for _, k := range grp.memberKeys {
					toFree = s.deleteEntryLocked(k, toFree)
				}
			default:
				// Steady state: only pop existing if this pass owns all remaining references to it.
				// A partial SampleWithoutPruning query covering a subset of CIs on a shared GI
				// falls back to isolated sampling rather than freeing a sample another CI still holds.
				memberRefs := 0
				for _, k := range grp.memberKeys {
					if s.entries[k] == existing {
						memberRefs++
					}
				}
				if memberRefs != existing.refs {
					w.mode = giModeIsolated
					break
				}
				w.mode = giModeSteady
				w.sample1 = existing.sample
				w.hasSample1 = true
				for _, k := range grp.memberKeys {
					entry, ok := s.entries[k]
					if !ok {
						continue
					}
					delete(s.entries, k)
					entry.refs--
					if entry != existing && entry.refs == 0 {
						toFree = append(toFree, entry.sample)
					}
				}
			}
		}
		work = append(work, w)
	}
	s.mu.Unlock()

	// Ensure every owned sample (popped sample1, newly allocated sample1/sample2, or pruned handles)
	// is freed even on error or panic.
	defer func() {
		owned := make([]S, 0, len(toFree)+len(work)*2)
		if len(toFree) > 0 {
			owned = append(owned, toFree...)
			toFree = nil
		}
		for _, w := range work {
			if w.hasSample1 {
				owned = append(owned, w.sample1)
				w.hasSample1 = false
			}
			if w.hasSample2 {
				owned = append(owned, w.sample2)
				w.hasSample2 = false
			}
		}
		_ = s.freeSamples(owned)
	}()

	if len(toFree) > 0 {
		_ = s.freeSamples(toFree)
		toFree = nil
	}

	if len(work) == 0 {
		return res
	}

	// Capture sample1 for all cold, expired, and isolated targets outside the mutex.
	needWait := false
	for _, w := range work {
		if w.mode == giModeSteady {
			continue
		}
		s1, ret := s.backend.SampleAlloc()
		if !ret.IsSuccess() || s.backend.IsZero(s1) {
			w.failed = true
			w.reading = migGpmReading{reason: classifyGpmAllocReturn(ret)}
			continue
		}
		w.sample1 = s1
		w.hasSample1 = true

		ret = s.backend.MigSampleGet(w.group.dev, w.group.giKey.gpuInstanceID, w.sample1)
		if !ret.IsSuccess() {
			w.failed = true
			w.reading = migGpmReading{reason: classifyGpmReturn(ret)}
			continue
		}
		needWait = true
	}

	// Single shared coldWait sleep outside the mutex for the entire batch.
	if needWait {
		s.sleep(s.coldWait)
	}

	// Capture sample2 and compute GPM_METRIC_SM_UTIL for every active target.
	for _, w := range work {
		if w.failed {
			continue
		}
		s2, ret := s.backend.SampleAlloc()
		if !ret.IsSuccess() || s.backend.IsZero(s2) {
			w.failed = true
			w.reading = migGpmReading{reason: classifyGpmAllocReturn(ret)}
			continue
		}
		w.sample2 = s2
		w.hasSample2 = true

		ret = s.backend.MigSampleGet(w.group.dev, w.group.giKey.gpuInstanceID, w.sample2)
		if !ret.IsSuccess() {
			w.failed = true
			w.reading = migGpmReading{reason: classifyGpmReturn(ret)}
			continue
		}
		w.capturedAt = s.now()

		metrics, ret := s.backend.MetricsGet(w.sample1, w.sample2, hgml.GPM_METRIC_SM_UTIL)
		val, reason := extractGpmSMUtil(metrics, ret)
		if reason != device.AcceleratorProcessReasonNone {
			w.failed = true
			w.reading = migGpmReading{reason: reason}
			continue
		}
		w.reading = migGpmReading{
			coresPercent: &val,
			reason:       device.AcceleratorProcessReasonNone,
		}
	}

	// Reacquire mutex to store valid sample2 handles, guarding against Close/Reset races
	// and newer entries written by concurrent callers.
	var replacedToFree []S
	s.mu.Lock()
	if !s.closed && s.generation == gen {
		for _, w := range work {
			if w.failed || !w.hasSample2 || w.mode == giModeIsolated {
				continue
			}
			superseded := false
			for _, k := range w.group.memberKeys {
				if existing, ok := s.entries[k]; ok && !w.capturedAt.After(existing.capturedAt) {
					superseded = true
					break
				}
			}
			if superseded {
				continue
			}

			entry := &cachedMigSample[S]{
				sample:     w.sample2,
				capturedAt: w.capturedAt,
			}
			for _, k := range w.group.memberKeys {
				replacedToFree = s.putEntryLocked(k, entry, replacedToFree)
			}
			// Ownership transferred to cache; defer will not free w.sample2.
			w.hasSample2 = false
		}
	}
	s.mu.Unlock()

	if len(replacedToFree) > 0 {
		_ = s.freeSamples(replacedToFree)
	}

	for _, w := range work {
		for _, k := range w.group.memberKeys {
			reading := w.reading
			if reading.coresPercent != nil {
				v := *reading.coresPercent
				reading.coresPercent = &v
			}
			res.partitions[migGpmPartitionKey{parentUUID: k.parentUUID, migUUID: k.migUUID}] = reading
		}
	}

	return res
}

func (s *migGpmSampler[D, S]) putEntryLocked(
	k migGpmKey, entry *cachedMigSample[S], toFree []S,
) []S {
	if old, ok := s.entries[k]; ok {
		old.refs--
		if old.refs == 0 {
			toFree = append(toFree, old.sample)
		}
	}
	s.entries[k] = entry
	entry.refs++
	return toFree
}

func (s *migGpmSampler[D, S]) deleteEntryLocked(k migGpmKey, toFree []S) []S {
	old, ok := s.entries[k]
	if !ok {
		return toFree
	}
	delete(s.entries, k)
	old.refs--
	if old.refs == 0 {
		toFree = append(toFree, old.sample)
	}
	return toFree
}

func (s *migGpmSampler[D, S]) drainEntriesLocked() []S {
	if len(s.entries) == 0 {
		return nil
	}
	toFree := make([]S, 0, len(s.entries))
	for k, entry := range s.entries {
		delete(s.entries, k)
		entry.refs--
		if entry.refs == 0 {
			toFree = append(toFree, entry.sample)
		}
	}
	return toFree
}

func (s *migGpmSampler[D, S]) freeSamples(samples []S) error {
	var errs []error
	for _, sample := range samples {
		if s.backend.IsZero(sample) {
			continue
		}
		if ret := s.backend.SampleFree(sample); !ret.IsSuccess() {
			s.logger.V(3).Error(ret, "failed to free HGML GPM sample")
			errs = append(errs, ret)
		}
	}
	return errors.Join(errs...)
}

func classifyGpmSupportReturn(support hgml.GpmSupport, ret hgml.Return) device.AcceleratorProcessReason {
	switch {
	case ret == hgml.ERROR_NO_PERMISSION:
		return device.AcceleratorProcessReasonPermission
	case ret.IsAPIUnavailable(), ret == hgml.ERROR_NOT_SUPPORTED:
		return device.AcceleratorProcessReasonUnsupported
	case ret.IsSuccess() && support.IsSupportedDevice == 0:
		return device.AcceleratorProcessReasonUnsupported
	case ret.IsSuccess():
		return device.AcceleratorProcessReasonNone
	default:
		return device.AcceleratorProcessReasonDriverError
	}
}

func classifyGpmReturn(ret hgml.Return) device.AcceleratorProcessReason {
	switch {
	case ret.IsSuccess():
		return device.AcceleratorProcessReasonNone
	case ret == hgml.ERROR_NO_PERMISSION:
		return device.AcceleratorProcessReasonPermission
	case ret.IsAPIUnavailable(), ret == hgml.ERROR_NOT_SUPPORTED:
		return device.AcceleratorProcessReasonUnsupported
	default:
		return device.AcceleratorProcessReasonDriverError
	}
}

func classifyGpmAllocReturn(ret hgml.Return) device.AcceleratorProcessReason {
	if ret.IsSuccess() {
		return device.AcceleratorProcessReasonDriverError
	}
	return classifyGpmReturn(ret)
}

func extractGpmSMUtil(metrics []hgml.GpmMetric, ret hgml.Return) (uint32, device.AcceleratorProcessReason) {
	if !ret.IsSuccess() {
		return 0, classifyGpmReturn(ret)
	}
	if len(metrics) == 0 {
		return 0, device.AcceleratorProcessReasonDriverError
	}
	metricRet := hgml.Return(metrics[0].HgmlReturn)
	if !metricRet.IsSuccess() {
		return 0, classifyGpmReturn(metricRet)
	}
	v := metrics[0].Value
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, device.AcceleratorProcessReasonDriverError
	}
	clamped := math.Max(0, math.Min(100, v))
	return uint32(math.Round(clamped)), device.AcceleratorProcessReasonNone
}
