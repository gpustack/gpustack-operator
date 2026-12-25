// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package nvidia

import (
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	"gpustack.ai/gpustack/binding/nvml"
	"gpustack.ai/gpustack/pkg/device"
)

type fakeGpmBackend struct {
	mu sync.Mutex

	nextSampleID uint64
	allocated    map[uint64]bool
	allocCount   atomic.Int64
	freeCount    atomic.Int64

	supportCalls   int
	sampleGetCalls map[migGpmGIKey]int
	metricIDsSeen  []nvml.GpmMetricId

	querySupportFn func(dev string) (nvml.GpmSupport, nvml.Return)
	sampleAllocFn  func(id uint64) nvml.Return
	sampleFreeFn   func(id uint64) nvml.Return
	migSampleGetFn func(dev string, gi uint32, id uint64) nvml.Return
	metricsGetFn   func(s1, s2 uint64, ids ...nvml.GpmMetricId) ([]nvml.GpmMetric, nvml.Return)

	onAnyCall func()
}

func newFakeGpmBackend() *fakeGpmBackend {
	return &fakeGpmBackend{
		allocated:      make(map[uint64]bool),
		sampleGetCalls: make(map[migGpmGIKey]int),
	}
}

func (f *fakeGpmBackend) QueryDeviceSupport(dev string) (nvml.GpmSupport, nvml.Return) {
	if f.onAnyCall != nil {
		f.onAnyCall()
	}
	f.mu.Lock()
	f.supportCalls++
	fn := f.querySupportFn
	f.mu.Unlock()
	if fn != nil {
		return fn(dev)
	}
	return nvml.GpmSupport{Version: nvml.GPM_SUPPORT_VERSION, IsSupportedDevice: 1}, nvml.SUCCESS
}

func (f *fakeGpmBackend) SampleAlloc() (uint64, nvml.Return) {
	if f.onAnyCall != nil {
		f.onAnyCall()
	}
	f.mu.Lock()
	f.nextSampleID++
	id := f.nextSampleID
	fn := f.sampleAllocFn
	f.mu.Unlock()

	if fn != nil {
		if ret := fn(id); !ret.IsSuccess() {
			return 0, ret
		}
	}

	f.mu.Lock()
	f.allocated[id] = true
	f.mu.Unlock()
	f.allocCount.Add(1)
	return id, nvml.SUCCESS
}

func (f *fakeGpmBackend) SampleFree(id uint64) nvml.Return {
	if f.onAnyCall != nil {
		f.onAnyCall()
	}
	if id == 0 {
		return nvml.SUCCESS
	}
	f.mu.Lock()
	if !f.allocated[id] {
		f.mu.Unlock()
		panic("double or unknown free of fake GPM sample")
	}
	delete(f.allocated, id)
	fn := f.sampleFreeFn
	f.mu.Unlock()

	f.freeCount.Add(1)
	if fn != nil {
		return fn(id)
	}
	return nvml.SUCCESS
}

func (f *fakeGpmBackend) MigSampleGet(dev string, gi uint32, id uint64) nvml.Return {
	if f.onAnyCall != nil {
		f.onAnyCall()
	}
	f.mu.Lock()
	f.sampleGetCalls[migGpmGIKey{parentUUID: dev, gpuInstanceID: gi}]++
	fn := f.migSampleGetFn
	f.mu.Unlock()
	if fn != nil {
		return fn(dev, gi, id)
	}
	return nvml.SUCCESS
}

func (f *fakeGpmBackend) MetricsGet(s1, s2 uint64, ids ...nvml.GpmMetricId) ([]nvml.GpmMetric, nvml.Return) {
	if f.onAnyCall != nil {
		f.onAnyCall()
	}
	f.mu.Lock()
	f.metricIDsSeen = append(f.metricIDsSeen, ids...)
	fn := f.metricsGetFn
	f.mu.Unlock()
	if fn != nil {
		return fn(s1, s2, ids...)
	}
	return []nvml.GpmMetric{{
		MetricId:   uint32(nvml.GPM_METRIC_SM_UTIL),
		NvmlReturn: uint32(nvml.SUCCESS),
		Value:      50.0,
	}}, nvml.SUCCESS
}

func (f *fakeGpmBackend) liveHandles() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.allocated)
}

func (f *fakeGpmBackend) resetCallStats() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.supportCalls = 0
	clear(f.sampleGetCalls)
}

func TestParseGpmSMUtil(t *testing.T) {
	cases := []struct {
		name       string
		metrics    []nvml.GpmMetric
		ret        nvml.Return
		wantPct    *uint32
		wantReason device.AcceleratorProcessReason
	}{
		{
			name:       "top-level no permission",
			ret:        nvml.ERROR_NO_PERMISSION,
			wantReason: device.AcceleratorProcessReasonPermission,
		},
		{
			name:       "top-level api unavailable",
			ret:        nvml.ERROR_FUNCTION_NOT_FOUND,
			wantReason: device.AcceleratorProcessReasonUnsupported,
		},
		{
			name:       "top-level transient error",
			ret:        nvml.ERROR_NO_DATA,
			wantReason: device.AcceleratorProcessReasonDriverError,
		},
		{
			name:       "empty metrics slice",
			metrics:    nil,
			ret:        nvml.SUCCESS,
			wantReason: device.AcceleratorProcessReasonDriverError,
		},
		{
			name: "per-metric unsupported nvmlReturn",
			metrics: []nvml.GpmMetric{{
				MetricId:   uint32(nvml.GPM_METRIC_SM_UTIL),
				NvmlReturn: uint32(nvml.ERROR_NOT_SUPPORTED),
				Value:      50.0,
			}},
			ret:        nvml.SUCCESS,
			wantReason: device.AcceleratorProcessReasonUnsupported,
		},
		{
			name: "per-metric transient error nvmlReturn",
			metrics: []nvml.GpmMetric{{
				MetricId:   uint32(nvml.GPM_METRIC_SM_UTIL),
				NvmlReturn: uint32(nvml.ERROR_NO_DATA),
				Value:      50.0,
			}},
			ret:        nvml.SUCCESS,
			wantReason: device.AcceleratorProcessReasonDriverError,
		},
		{
			name: "NaN rejected as unmeasured",
			metrics: []nvml.GpmMetric{{
				MetricId:   uint32(nvml.GPM_METRIC_SM_UTIL),
				NvmlReturn: uint32(nvml.SUCCESS),
				Value:      math.NaN(),
			}},
			ret:        nvml.SUCCESS,
			wantReason: device.AcceleratorProcessReasonDriverError,
		},
		{
			name: "+Inf rejected as unmeasured",
			metrics: []nvml.GpmMetric{{
				MetricId:   uint32(nvml.GPM_METRIC_SM_UTIL),
				NvmlReturn: uint32(nvml.SUCCESS),
				Value:      math.Inf(1),
			}},
			ret:        nvml.SUCCESS,
			wantReason: device.AcceleratorProcessReasonDriverError,
		},
		{
			name: "-Inf rejected as unmeasured",
			metrics: []nvml.GpmMetric{{
				MetricId:   uint32(nvml.GPM_METRIC_SM_UTIL),
				NvmlReturn: uint32(nvml.SUCCESS),
				Value:      math.Inf(-1),
			}},
			ret:        nvml.SUCCESS,
			wantReason: device.AcceleratorProcessReasonDriverError,
		},
		{
			name: "negative value clamped to 0",
			metrics: []nvml.GpmMetric{{
				MetricId:   uint32(nvml.GPM_METRIC_SM_UTIL),
				NvmlReturn: uint32(nvml.SUCCESS),
				Value:      -5.0,
			}},
			ret:        nvml.SUCCESS,
			wantPct:    ptr.To[uint32](0),
			wantReason: device.AcceleratorProcessReasonNone,
		},
		{
			name: "above 100 clamped to 100",
			metrics: []nvml.GpmMetric{{
				MetricId:   uint32(nvml.GPM_METRIC_SM_UTIL),
				NvmlReturn: uint32(nvml.SUCCESS),
				Value:      105.5,
			}},
			ret:        nvml.SUCCESS,
			wantPct:    ptr.To[uint32](100),
			wantReason: device.AcceleratorProcessReasonNone,
		},
		{
			name: "99.99 rounds to 100",
			metrics: []nvml.GpmMetric{{
				MetricId:   uint32(nvml.GPM_METRIC_SM_UTIL),
				NvmlReturn: uint32(nvml.SUCCESS),
				Value:      99.99,
			}},
			ret:        nvml.SUCCESS,
			wantPct:    ptr.To[uint32](100),
			wantReason: device.AcceleratorProcessReasonNone,
		},
		{
			name: "24.4 rounds to 24",
			metrics: []nvml.GpmMetric{{
				MetricId:   uint32(nvml.GPM_METRIC_SM_UTIL),
				NvmlReturn: uint32(nvml.SUCCESS),
				Value:      24.4,
			}},
			ret:        nvml.SUCCESS,
			wantPct:    ptr.To[uint32](24),
			wantReason: device.AcceleratorProcessReasonNone,
		},
		{
			name: "24.5 rounds to 25",
			metrics: []nvml.GpmMetric{{
				MetricId:   uint32(nvml.GPM_METRIC_SM_UTIL),
				NvmlReturn: uint32(nvml.SUCCESS),
				Value:      24.5,
			}},
			ret:        nvml.SUCCESS,
			wantPct:    ptr.To[uint32](25),
			wantReason: device.AcceleratorProcessReasonNone,
		},
		{
			name: "zero value is measured idle",
			metrics: []nvml.GpmMetric{{
				MetricId:   uint32(nvml.GPM_METRIC_SM_UTIL),
				NvmlReturn: uint32(nvml.SUCCESS),
				Value:      0.0,
			}},
			ret:        nvml.SUCCESS,
			wantPct:    ptr.To[uint32](0),
			wantReason: device.AcceleratorProcessReasonNone,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPct, gotReason := parseGpmSMUtil(tc.metrics, tc.ret)
			assert.Equal(t, tc.wantReason, gotReason)
			assert.Equal(t, tc.wantPct, gotPct)
		})
	}
}

func TestMigGpmSampler_SupportClassification(t *testing.T) {
	cases := []struct {
		name       string
		support    nvml.GpmSupport
		ret        nvml.Return
		wantReason device.AcceleratorProcessReason
	}{
		{
			name:       "no permission",
			ret:        nvml.ERROR_NO_PERMISSION,
			wantReason: device.AcceleratorProcessReasonPermission,
		},
		{
			name:       "not supported return",
			ret:        nvml.ERROR_NOT_SUPPORTED,
			wantReason: device.AcceleratorProcessReasonUnsupported,
		},
		{
			name:       "function not found api unavailable",
			ret:        nvml.ERROR_FUNCTION_NOT_FOUND,
			wantReason: device.AcceleratorProcessReasonUnsupported,
		},
		{
			name:       "supported flag zero",
			support:    nvml.GpmSupport{Version: nvml.GPM_SUPPORT_VERSION, IsSupportedDevice: 0},
			ret:        nvml.SUCCESS,
			wantReason: device.AcceleratorProcessReasonUnsupported,
		},
		{
			name:       "other non-success error",
			ret:        nvml.ERROR_TIMEOUT,
			wantReason: device.AcceleratorProcessReasonDriverError,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend := newFakeGpmBackend()
			backend.querySupportFn = func(string) (nvml.GpmSupport, nvml.Return) {
				return tc.support, tc.ret
			}
			now := time.Unix(1000, 0)
			sleeps := 0
			sampler := newMigGpmSampler[string, uint64](
				backend, klog.Logger{},
				func() time.Time { return now },
				func(time.Duration) { sleeps++ },
			)
			defer sampler.Close()

			res := sampler.Sample([]migGpmCard[string]{{
				parentUUID: "GPU-0",
				dev:        "GPU-0",
				targets: []migGpmTarget{
					{migUUID: "MIG-0", gpuInstanceID: 1},
					{migUUID: "MIG-1", gpuInstanceID: 2},
				},
			}})

			assert.Equal(t, 1, backend.supportCalls, "support must be queried once per card")
			assert.Equal(t, 0, sleeps)
			assert.Equal(t, int64(0), backend.allocCount.Load())
			assert.Equal(t, tc.wantReason, res.cardReasons["GPU-0"])
			for _, target := range []migGpmCacheKey{
				{parentUUID: "GPU-0", migUUID: "MIG-0", gpuInstanceID: 1},
				{parentUUID: "GPU-0", migUUID: "MIG-1", gpuInstanceID: 2},
			} {
				m, ok := res.partitions[target]
				require.True(t, ok)
				assert.Nil(t, m.coresPercent)
				assert.Equal(t, tc.wantReason, m.coresReason)
			}
		})
	}
}

func TestMigGpmSampler_LifecycleAndTimingStates(t *testing.T) {
	backend := newFakeGpmBackend()
	currentTime := time.Unix(1000, 0)
	var sleepDurations []time.Duration

	var sampler *migGpmSampler[string, uint64]
	assertMutexUnlocked := func() {
		require.True(t, sampler.mu.TryLock(), "sampler mutex must not be held during sleep or driver I/O")
		sampler.mu.Unlock()
	}

	backend.onAnyCall = assertMutexUnlocked
	sampler = newMigGpmSampler[string, uint64](
		backend, klog.Logger{},
		func() time.Time { return currentTime },
		func(d time.Duration) {
			assertMutexUnlocked()
			sleepDurations = append(sleepDurations, d)
			currentTime = currentTime.Add(d)
		},
	)

	// Distinct values per pass so we can confirm fresh calculation.
	nextVal := 33.4
	backend.metricsGetFn = func(s1, s2 uint64, ids ...nvml.GpmMetricId) ([]nvml.GpmMetric, nvml.Return) {
		require.Equal(t, []nvml.GpmMetricId{nvml.GPM_METRIC_SM_UTIL}, ids)
		return []nvml.GpmMetric{{
			MetricId:   uint32(nvml.GPM_METRIC_SM_UTIL),
			NvmlReturn: uint32(nvml.SUCCESS),
			Value:      nextVal,
		}}, nvml.SUCCESS
	}

	cards := []migGpmCard[string]{
		{
			parentUUID: "GPU-0",
			dev:        "GPU-0",
			targets: []migGpmTarget{
				{migUUID: "MIG-0a", gpuInstanceID: 1},
				{migUUID: "MIG-0b", gpuInstanceID: 2},
			},
		},
		{
			parentUUID: "GPU-1",
			dev:        "GPU-1",
			targets: []migGpmTarget{
				{migUUID: "MIG-1a", gpuInstanceID: 1},
				{migUUID: "MIG-1b", gpuInstanceID: 2},
			},
		},
	}

	// 1. Cold start across 2 cards x 2 MIGs: exactly ONE batched 150ms sleep.
	res := sampler.Sample(cards)
	require.Equal(t, []time.Duration{migGpmColdWait}, sleepDurations)
	assert.Equal(t, 2, backend.supportCalls)
	assert.Equal(t, 4, backend.liveHandles(), "4 sample2 handles retained")
	for _, k := range []migGpmCacheKey{
		{parentUUID: "GPU-0", migUUID: "MIG-0a", gpuInstanceID: 1},
		{parentUUID: "GPU-0", migUUID: "MIG-0b", gpuInstanceID: 2},
		{parentUUID: "GPU-1", migUUID: "MIG-1a", gpuInstanceID: 1},
		{parentUUID: "GPU-1", migUUID: "MIG-1b", gpuInstanceID: 2},
	} {
		m := res.partitions[k]
		require.NotNil(t, m.coresPercent)
		assert.Equal(t, uint32(33), *m.coresPercent)
		assert.Equal(t, device.AcceleratorProcessReasonNone, m.coresReason)
	}

	// 2. Steady state at exact lower boundary (150ms): zero sleep, old samples freed, new retained.
	sleepDurations = nil
	nextVal = 66.6
	currentTime = currentTime.Add(migGpmMinInterval)
	allocBefore := backend.allocCount.Load()
	freeBefore := backend.freeCount.Load()
	res = sampler.Sample(cards)
	assert.Empty(t, sleepDurations)
	assert.Equal(t, int64(4), backend.allocCount.Load()-allocBefore)
	assert.Equal(t, int64(4), backend.freeCount.Load()-freeBefore)
	assert.Equal(t, 4, backend.liveHandles())
	assert.Equal(t, uint32(67), *res.partitions[migGpmCacheKey{parentUUID: "GPU-0", migUUID: "MIG-0a", gpuInstanceID: 1}].coresPercent)

	// 3. Steady state at exact upper boundary (300s): still zero sleep.
	sleepDurations = nil
	nextVal = 71.0
	currentTime = currentTime.Add(migGpmMaxInterval)
	res = sampler.Sample(cards)
	assert.Empty(t, sleepDurations)
	assert.Equal(t, 4, backend.liveHandles())
	assert.Equal(t, uint32(71), *res.partitions[migGpmCacheKey{parentUUID: "GPU-1", migUUID: "MIG-1b", gpuInstanceID: 2}].coresPercent)

	// 4. Rapid poll (< 150ms): isolated pair, both samples freed, cached sample untouched.
	cachedSnapshot := make(map[migGpmGIKey]uint64)
	for k, e := range sampler.entries {
		cachedSnapshot[k] = e.sample
	}
	sleepDurations = nil
	nextVal = 88.0
	currentTime = currentTime.Add(50 * time.Millisecond)
	allocBefore = backend.allocCount.Load()
	freeBefore = backend.freeCount.Load()
	res = sampler.Sample(cards)
	require.Equal(t, []time.Duration{migGpmColdWait}, sleepDurations)
	assert.Equal(t, int64(8), backend.allocCount.Load()-allocBefore, "4 isolated pairs = 8 allocs")
	assert.Equal(t, int64(8), backend.freeCount.Load()-freeBefore, "both samples of every isolated pair freed")
	assert.Equal(t, 4, backend.liveHandles())
	for k, wantSample := range cachedSnapshot {
		assert.Equal(t, wantSample, sampler.entries[k].sample, "cached sample must stay untouched")
	}
	assert.Equal(t, uint32(88), *res.partitions[migGpmCacheKey{parentUUID: "GPU-0", migUUID: "MIG-0a", gpuInstanceID: 1}].coresPercent)

	// 5. Negative elapsed time (clock skew / overlapping caller): treated as rapid poll.
	sleepDurations = nil
	savedTime := currentTime
	currentTime = sampler.entries[migGpmGIKey{parentUUID: "GPU-0", gpuInstanceID: 1}].capturedAt.Add(-20 * time.Millisecond)
	nextVal = 19.0
	res = sampler.Sample(cards)
	require.Equal(t, []time.Duration{migGpmColdWait}, sleepDurations)
	assert.Equal(t, 4, backend.liveHandles())
	for k, wantSample := range cachedSnapshot {
		assert.Equal(t, wantSample, sampler.entries[k].sample, "cached sample untouched on negative elapsed")
	}
	assert.Equal(t, uint32(19), *res.partitions[migGpmCacheKey{parentUUID: "GPU-0", migUUID: "MIG-0a", gpuInstanceID: 1}].coresPercent)
	currentTime = savedTime

	// 6. Expired (> 300s): old samples freed, re-bootstrapped with one coldWait.
	sleepDurations = nil
	currentTime = currentTime.Add(migGpmMaxInterval + time.Millisecond)
	nextVal = 45.0
	allocBefore = backend.allocCount.Load()
	freeBefore = backend.freeCount.Load()
	res = sampler.Sample(cards)
	require.Equal(t, []time.Duration{migGpmColdWait}, sleepDurations)
	assert.Equal(t, int64(8), backend.allocCount.Load()-allocBefore, "re-bootstrap allocates 4 pairs")
	assert.Equal(t, int64(8), backend.freeCount.Load()-freeBefore, "4 expired + 4 sample1 freed")
	assert.Equal(t, 4, backend.liveHandles())
	assert.Equal(t, uint32(45), *res.partitions[migGpmCacheKey{parentUUID: "GPU-0", migUUID: "MIG-0a", gpuInstanceID: 1}].coresPercent)

	// 7. Card leaving MIG mode / 0 devices prunes and frees all retained samples.
	sleepDurations = nil
	sampler.Sample(nil)
	assert.Empty(t, sleepDurations)
	assert.Equal(t, 0, backend.liveHandles())
	assert.Equal(t, backend.allocCount.Load(), backend.freeCount.Load())

	sampler.Close()
	assert.Equal(t, backend.allocCount.Load(), backend.freeCount.Load())
}

func TestMigGpmSampler_MultiCIDeduplicationAndRecreatePruning(t *testing.T) {
	backend := newFakeGpmBackend()
	currentTime := time.Unix(2000, 0)
	sleeps := 0
	sampler := newMigGpmSampler[string, uint64](
		backend, klog.Logger{},
		func() time.Time { return currentTime },
		func(d time.Duration) {
			sleeps++
			currentTime = currentTime.Add(d)
		},
	)
	defer sampler.Close()

	// Two CIs sharing one GI (GPU-0, gi=1).
	multiCI := []migGpmCard[string]{{
		parentUUID: "GPU-0",
		dev:        "GPU-0",
		targets: []migGpmTarget{
			{migUUID: "MIG-ci0", gpuInstanceID: 1},
			{migUUID: "MIG-ci1", gpuInstanceID: 1},
		},
	}}

	res := sampler.Sample(multiCI)
	assert.Equal(t, 1, sleeps)
	assert.Equal(t, 2, backend.sampleGetCalls[migGpmGIKey{parentUUID: "GPU-0", gpuInstanceID: 1}],
		"cold start captures sample1 and sample2 once each for the shared GI")
	assert.Equal(t, 1, backend.liveHandles(), "only one sample handle retained per GI")
	for _, migUUID := range []string{"MIG-ci0", "MIG-ci1"} {
		m := res.partitions[migGpmCacheKey{parentUUID: "GPU-0", migUUID: migUUID, gpuInstanceID: 1}]
		require.NotNil(t, m.coresPercent)
		assert.Equal(t, uint32(50), *m.coresPercent)
	}

	// Steady-state pass: single MigSampleGet for shared GI, zero sleep.
	backend.resetCallStats()
	sleeps = 0
	currentTime = currentTime.Add(time.Second)
	res = sampler.Sample(multiCI)
	assert.Equal(t, 0, sleeps)
	assert.Equal(t, 1, backend.sampleGetCalls[migGpmGIKey{parentUUID: "GPU-0", gpuInstanceID: 1}],
		"steady state captures sample2 once for the shared GI")
	for _, migUUID := range []string{"MIG-ci0", "MIG-ci1"} {
		m := res.partitions[migGpmCacheKey{parentUUID: "GPU-0", migUUID: migUUID, gpuInstanceID: 1}]
		require.NotNil(t, m.coresPercent)
		assert.Equal(t, uint32(50), *m.coresPercent)
	}

	// Destroy and recreate MIG with the same gpuInstanceID=1 and a brand-new migUUID.
	oldSampleID := sampler.entries[migGpmGIKey{parentUUID: "GPU-0", gpuInstanceID: 1}].sample
	backend.resetCallStats()
	sleeps = 0
	currentTime = currentTime.Add(time.Second)
	recreated := []migGpmCard[string]{{
		parentUUID: "GPU-0",
		dev:        "GPU-0",
		targets: []migGpmTarget{
			{migUUID: "MIG-recreated", gpuInstanceID: 1},
		},
	}}
	res = sampler.Sample(recreated)
	assert.Equal(t, 1, sleeps, "recreated MIG must cold-bootstrap instead of reusing stale GI sample")
	assert.NotEqual(t, oldSampleID, sampler.entries[migGpmGIKey{parentUUID: "GPU-0", gpuInstanceID: 1}].sample)
	assert.Equal(t, 1, backend.liveHandles())
	require.NotNil(t, res.partitions[migGpmCacheKey{parentUUID: "GPU-0", migUUID: "MIG-recreated", gpuInstanceID: 1}].coresPercent)

	sampler.Close()
	assert.Equal(t, backend.allocCount.Load(), backend.freeCount.Load())
}

func TestMigGpmSampler_FreeFailureResilienceAndPanicCleanup(t *testing.T) {
	t.Run("SampleFree failure does not abort freeing sibling handles", func(t *testing.T) {
		backend := newFakeGpmBackend()
		firstFail := true
		backend.sampleFreeFn = func(uint64) nvml.Return {
			if firstFail {
				firstFail = false
				return nvml.ERROR_UNKNOWN
			}
			return nvml.SUCCESS
		}
		currentTime := time.Unix(3000, 0)
		sampler := newMigGpmSampler[string, uint64](
			backend, klog.Logger{},
			func() time.Time { return currentTime },
			func(d time.Duration) { currentTime = currentTime.Add(d) },
		)

		sampler.Sample([]migGpmCard[string]{{
			parentUUID: "GPU-0",
			dev:        "GPU-0",
			targets: []migGpmTarget{
				{migUUID: "MIG-0", gpuInstanceID: 1},
				{migUUID: "MIG-1", gpuInstanceID: 2},
				{migUUID: "MIG-2", gpuInstanceID: 3},
			},
		}})
		assert.Equal(t, 3, backend.liveHandles())

		firstFail = true
		sampler.Close()
		assert.Equal(t, 0, backend.liveHandles())
		assert.Equal(t, backend.allocCount.Load(), backend.freeCount.Load())
	})

	t.Run("panic during MigSampleGet frees all allocated and popped samples", func(t *testing.T) {
		backend := newFakeGpmBackend()
		currentTime := time.Unix(4000, 0)
		sampler := newMigGpmSampler[string, uint64](
			backend, klog.Logger{},
			func() time.Time { return currentTime },
			func(d time.Duration) { currentTime = currentTime.Add(d) },
		)

		cards := []migGpmCard[string]{{
			parentUUID: "GPU-0",
			dev:        "GPU-0",
			targets: []migGpmTarget{
				{migUUID: "MIG-0", gpuInstanceID: 1},
				{migUUID: "MIG-1", gpuInstanceID: 2},
			},
		}}
		// Seed steady state first.
		sampler.Sample(cards)
		assert.Equal(t, 2, backend.liveHandles())

		// Panic on second GI during steady-state capture.
		currentTime = currentTime.Add(time.Second)
		backend.migSampleGetFn = func(_ string, gi uint32, _ uint64) nvml.Return {
			if gi == 2 {
				panic("simulated driver panic")
			}
			return nvml.SUCCESS
		}
		assert.Panics(t, func() {
			sampler.Sample(cards)
		})
		assert.Equal(t, 0, backend.liveHandles())
		assert.Equal(t, backend.allocCount.Load(), backend.freeCount.Load())

		sampler.Close()
		assert.Equal(t, backend.allocCount.Load(), backend.freeCount.Load())
	})
}

func TestMigGpmSampler_ConcurrentCloseAndResetRace(t *testing.T) {
	t.Run("deterministic close while sample is in flight leaks zero handles", func(t *testing.T) {
		backend := newFakeGpmBackend()
		inSleep := make(chan struct{})
		releaseSleep := make(chan struct{})

		now := time.Unix(5000, 0)
		sampler := newMigGpmSampler[string, uint64](
			backend, klog.Logger{},
			func() time.Time { return now },
			func(time.Duration) {
				close(inSleep)
				<-releaseSleep
			},
		)

		cards := []migGpmCard[string]{{
			parentUUID: "GPU-0",
			dev:        "GPU-0",
			targets:    []migGpmTarget{{migUUID: "MIG-0", gpuInstanceID: 1}},
		}}

		done := make(chan struct{})
		go func() {
			defer close(done)
			sampler.Sample(cards)
		}()

		<-inSleep
		sampler.Close()
		close(releaseSleep)
		<-done

		assert.Equal(t, 0, backend.liveHandles())
		assert.Equal(t, backend.allocCount.Load(), backend.freeCount.Load())

		// Close is idempotent and subsequent Sample after Close allocates nothing.
		allocBefore := backend.allocCount.Load()
		sampler.Close()
		sampler.Sample(cards)
		assert.Equal(t, allocBefore, backend.allocCount.Load())
		assert.Equal(t, backend.allocCount.Load(), backend.freeCount.Load())
	})

	t.Run("deterministic reset while sample is in flight discards sample2 and stays usable", func(t *testing.T) {
		backend := newFakeGpmBackend()
		inSleep := make(chan struct{})
		releaseSleep := make(chan struct{})
		blockFirst := true

		now := time.Unix(5100, 0)
		sampler := newMigGpmSampler[string, uint64](
			backend, klog.Logger{},
			func() time.Time { return now },
			func(time.Duration) {
				if blockFirst {
					blockFirst = false
					close(inSleep)
					<-releaseSleep
				}
			},
		)
		defer sampler.Close()

		cards := []migGpmCard[string]{{
			parentUUID: "GPU-0",
			dev:        "GPU-0",
			targets:    []migGpmTarget{{migUUID: "MIG-0", gpuInstanceID: 1}},
		}}

		done := make(chan migGpmPassResult, 1)
		go func() {
			done <- sampler.Sample(cards)
		}()

		<-inSleep
		sampler.Reset()
		close(releaseSleep)
		res := <-done

		m := res.partitions[migGpmCacheKey{parentUUID: "GPU-0", migUUID: "MIG-0", gpuInstanceID: 1}]
		require.NotNil(t, m.coresPercent)
		assert.Equal(t, uint32(50), *m.coresPercent)
		assert.Equal(t, 0, backend.liveHandles(), "in-flight sample2 must be freed when generation changed")
		assert.Equal(t, backend.allocCount.Load(), backend.freeCount.Load())

		// Unlike Close, Reset leaves the sampler usable for subsequent ticks.
		res = sampler.Sample(cards)
		require.NotNil(t, res.partitions[migGpmCacheKey{parentUUID: "GPU-0", migUUID: "MIG-0", gpuInstanceID: 1}].coresPercent)
		assert.Equal(t, 1, backend.liveHandles())
	})

	t.Run("SampleWithoutPruning preserves unrelated card handles and sibling CI keys", func(t *testing.T) {
		backend := newFakeGpmBackend()
		now := time.Unix(6000, 0)
		var sleeps int
		sampler := newMigGpmSampler[string, uint64](
			backend, klog.Logger{},
			func() time.Time { return now },
			func(d time.Duration) {
				sleeps++
				now = now.Add(d)
			},
		)
		defer sampler.Close()

		allCards := []migGpmCard[string]{
			{
				parentUUID: "GPU-0",
				dev:        "GPU-0",
				targets: []migGpmTarget{
					{migUUID: "MIG-0-CI0", gpuInstanceID: 1},
					{migUUID: "MIG-0-CI1", gpuInstanceID: 1},
				},
			},
			{
				parentUUID: "GPU-1",
				dev:        "GPU-1",
				targets:    []migGpmTarget{{migUUID: "MIG-1-CI0", gpuInstanceID: 2}},
			},
		}

		// Cold bootstrap for both cards (1 batched sleep, 2 retained GI handles).
		sampler.Sample(allCards)
		assert.Equal(t, 1, sleeps)
		assert.Equal(t, 2, backend.liveHandles())

		// Partial fallback on only GPU-0 CI0 after steady interval must NOT prune GPU-1 or drop CI1.
		now = now.Add(time.Second)
		partialRes := sampler.SampleWithoutPruning([]migGpmCard[string]{{
			parentUUID: "GPU-0",
			dev:        "GPU-0",
			targets:    []migGpmTarget{{migUUID: "MIG-0-CI0", gpuInstanceID: 1}},
		}})
		require.NotNil(t, partialRes.partitions[migGpmCacheKey{parentUUID: "GPU-0", migUUID: "MIG-0-CI0", gpuInstanceID: 1}].coresPercent)
		assert.Equal(t, 1, sleeps, "partial steady fallback must not sleep")
		assert.Equal(t, 2, backend.liveHandles(), "unrelated GPU-1 handle must remain retained")

		// Next full tick after steady interval must also stay zero-sleep for both GPU-0 (both CIs) and GPU-1.
		now = now.Add(time.Second)
		fullRes := sampler.Sample(allCards)
		assert.Equal(t, 1, sleeps, "full tick after partial fallback must remain steady with zero sleep")
		require.NotNil(t, fullRes.partitions[migGpmCacheKey{parentUUID: "GPU-0", migUUID: "MIG-0-CI1", gpuInstanceID: 1}].coresPercent)
		require.NotNil(t, fullRes.partitions[migGpmCacheKey{parentUUID: "GPU-1", migUUID: "MIG-1-CI0", gpuInstanceID: 2}].coresPercent)
	})

	t.Run("driver capture and validation failures free all samples", func(t *testing.T) {
		cases := []struct {
			name       string
			configure  func(b *fakeGpmBackend)
			wantReason device.AcceleratorProcessReason
		}{
			{
				name: "sample1 alloc failure",
				configure: func(b *fakeGpmBackend) {
					b.sampleAllocFn = func(uint64) nvml.Return { return nvml.ERROR_MEMORY }
				},
				wantReason: device.AcceleratorProcessReasonDriverError,
			},
			{
				name: "sample2 alloc failure",
				configure: func(b *fakeGpmBackend) {
					b.sampleAllocFn = func(id uint64) nvml.Return {
						if id == 2 {
							return nvml.ERROR_MEMORY
						}
						return nvml.SUCCESS
					}
				},
				wantReason: device.AcceleratorProcessReasonDriverError,
			},
			{
				name: "sample1 capture failure",
				configure: func(b *fakeGpmBackend) {
					b.migSampleGetFn = func(string, uint32, uint64) nvml.Return { return nvml.ERROR_GPU_IS_LOST }
				},
				wantReason: device.AcceleratorProcessReasonDriverError,
			},
			{
				name: "sample2 capture permission error",
				configure: func(b *fakeGpmBackend) {
					b.migSampleGetFn = func(_ string, _ uint32, id uint64) nvml.Return {
						if id == 2 {
							return nvml.ERROR_NO_PERMISSION
						}
						return nvml.SUCCESS
					}
				},
				wantReason: device.AcceleratorProcessReasonPermission,
			},
			{
				name: "per-metric NaN frees both samples",
				configure: func(b *fakeGpmBackend) {
					b.metricsGetFn = func(uint64, uint64, ...nvml.GpmMetricId) ([]nvml.GpmMetric, nvml.Return) {
						return []nvml.GpmMetric{{
							MetricId:   uint32(nvml.GPM_METRIC_SM_UTIL),
							NvmlReturn: uint32(nvml.SUCCESS),
							Value:      math.NaN(),
						}}, nvml.SUCCESS
					}
				},
				wantReason: device.AcceleratorProcessReasonDriverError,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				backend := newFakeGpmBackend()
				tc.configure(backend)
				now := time.Unix(5200, 0)
				sampler := newMigGpmSampler[string, uint64](
					backend, klog.Logger{},
					func() time.Time { return now },
					func(d time.Duration) { now = now.Add(d) },
				)
				defer sampler.Close()

				res := sampler.Sample([]migGpmCard[string]{{
					parentUUID: "GPU-0",
					dev:        "GPU-0",
					targets:    []migGpmTarget{{migUUID: "MIG-0", gpuInstanceID: 1}},
				}})
				m := res.partitions[migGpmCacheKey{parentUUID: "GPU-0", migUUID: "MIG-0", gpuInstanceID: 1}]
				assert.Nil(t, m.coresPercent)
				assert.Equal(t, tc.wantReason, m.coresReason)
				assert.Equal(t, 0, backend.liveHandles())
				assert.Equal(t, backend.allocCount.Load(), backend.freeCount.Load())
			})
		}
	})

	t.Run("concurrent Sample Reset and Close stress under race detector", func(t *testing.T) {
		backend := newFakeGpmBackend()
		sampler := newMigGpmSampler[string, uint64](
			backend, klog.Logger{},
			time.Now,
			func(time.Duration) { time.Sleep(time.Millisecond) },
		)

		cards := []migGpmCard[string]{{
			parentUUID: "GPU-0",
			dev:        "GPU-0",
			targets: []migGpmTarget{
				{migUUID: "MIG-0", gpuInstanceID: 1},
				{migUUID: "MIG-1", gpuInstanceID: 2},
			},
		}}

		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 10 {
					sampler.Sample(cards)
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5 {
				time.Sleep(time.Millisecond)
				sampler.Reset()
			}
			sampler.Close()
		}()

		wg.Wait()
		sampler.Close()
		assert.Equal(t, 0, backend.liveHandles())
		assert.Equal(t, backend.allocCount.Load(), backend.freeCount.Load())
	})
}
