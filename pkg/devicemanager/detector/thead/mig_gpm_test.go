package thead

import (
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/binding/hgml"
	"gpustack.ai/gpustack/pkg/device"
)

type fakeGpmBackend struct {
	mu sync.Mutex

	nextID         uint64
	live           map[uint64]bool
	allocCount     int
	freeCount      int
	doubleFree     int
	freedOrder     []uint64
	supportCalls   map[string]int
	migSampleCalls map[migGpmGIKey]int
	metricCalls    int
	queriedMetrics []hgml.GpmMetricId

	querySupportFn func(dev string) (hgml.GpmSupport, hgml.Return)
	sampleAllocFn  func(id uint64) (uint64, hgml.Return)
	sampleFreeFn   func(sample uint64) hgml.Return
	migSampleGetFn func(dev string, gi uint32, sample uint64) hgml.Return
	metricsGetFn   func(s1, s2 uint64, metricIDs ...hgml.GpmMetricId) ([]hgml.GpmMetric, hgml.Return)
}

func newFakeGpmBackend() *fakeGpmBackend {
	return &fakeGpmBackend{
		live:           make(map[uint64]bool),
		supportCalls:   make(map[string]int),
		migSampleCalls: make(map[migGpmGIKey]int),
	}
}

func (f *fakeGpmBackend) QueryDeviceSupport(dev string) (hgml.GpmSupport, hgml.Return) {
	f.mu.Lock()
	f.supportCalls[dev]++
	fn := f.querySupportFn
	f.mu.Unlock()

	if fn != nil {
		return fn(dev)
	}
	return hgml.GpmSupport{Version: hgml.GPM_SUPPORT_VERSION, IsSupportedDevice: 1}, hgml.SUCCESS
}

func (f *fakeGpmBackend) SampleAlloc() (uint64, hgml.Return) {
	f.mu.Lock()
	f.nextID++
	id := f.nextID
	fn := f.sampleAllocFn
	f.mu.Unlock()

	if fn != nil {
		got, ret := fn(id)
		if ret.IsSuccess() && got != 0 {
			f.mu.Lock()
			f.allocCount++
			f.live[got] = true
			f.mu.Unlock()
		}
		return got, ret
	}

	f.mu.Lock()
	f.allocCount++
	f.live[id] = true
	f.mu.Unlock()
	return id, hgml.SUCCESS
}

func (f *fakeGpmBackend) SampleFree(sample uint64) hgml.Return {
	if sample == 0 {
		return hgml.SUCCESS
	}

	f.mu.Lock()
	f.freeCount++
	f.freedOrder = append(f.freedOrder, sample)
	if !f.live[sample] {
		f.doubleFree++
	} else {
		delete(f.live, sample)
	}
	fn := f.sampleFreeFn
	f.mu.Unlock()

	if fn != nil {
		return fn(sample)
	}
	return hgml.SUCCESS
}

func (f *fakeGpmBackend) IsZero(sample uint64) bool {
	return sample == 0
}

func (f *fakeGpmBackend) MigSampleGet(dev string, gpuInstanceID uint32, sample uint64) hgml.Return {
	f.mu.Lock()
	f.migSampleCalls[migGpmGIKey{parentUUID: dev, gpuInstanceID: gpuInstanceID}]++
	fn := f.migSampleGetFn
	f.mu.Unlock()

	if fn != nil {
		return fn(dev, gpuInstanceID, sample)
	}
	return hgml.SUCCESS
}

func (f *fakeGpmBackend) MetricsGet(
	sample1, sample2 uint64, metricIDs ...hgml.GpmMetricId,
) ([]hgml.GpmMetric, hgml.Return) {
	f.mu.Lock()
	f.metricCalls++
	f.queriedMetrics = append(f.queriedMetrics, metricIDs...)
	fn := f.metricsGetFn
	f.mu.Unlock()

	if fn != nil {
		return fn(sample1, sample2, metricIDs...)
	}
	out := make([]hgml.GpmMetric, len(metricIDs))
	for i, id := range metricIDs {
		out[i] = hgml.GpmMetric{
			MetricId:   uint32(id),
			HgmlReturn: uint32(hgml.SUCCESS),
			Value:      42.0,
		}
	}
	return out, hgml.SUCCESS
}

func (f *fakeGpmBackend) stats() (allocs, frees, live, doubleFrees int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.allocCount, f.freeCount, len(f.live), f.doubleFree
}

func TestExtractGpmSMUtil(t *testing.T) {
	cases := []struct {
		name       string
		metrics    []hgml.GpmMetric
		ret        hgml.Return
		wantVal    uint32
		wantReason device.AcceleratorProcessReason
	}{
		{
			name:       "top-level no permission",
			ret:        hgml.ERROR_NO_PERMISSION,
			wantReason: device.AcceleratorProcessReasonPermission,
		},
		{
			name:       "top-level not supported",
			ret:        hgml.ERROR_NOT_SUPPORTED,
			wantReason: device.AcceleratorProcessReasonUnsupported,
		},
		{
			name:       "top-level function not found",
			ret:        hgml.ERROR_FUNCTION_NOT_FOUND,
			wantReason: device.AcceleratorProcessReasonUnsupported,
		},
		{
			name:       "top-level transient error",
			ret:        hgml.ERROR_NO_DATA,
			wantReason: device.AcceleratorProcessReasonDriverError,
		},
		{
			name:       "empty metrics slice",
			metrics:    nil,
			ret:        hgml.SUCCESS,
			wantReason: device.AcceleratorProcessReasonDriverError,
		},
		{
			name: "per-metric not supported",
			metrics: []hgml.GpmMetric{{
				MetricId:   uint32(hgml.GPM_METRIC_SM_UTIL),
				HgmlReturn: uint32(hgml.ERROR_NOT_SUPPORTED),
				Value:      50,
			}},
			ret:        hgml.SUCCESS,
			wantReason: device.AcceleratorProcessReasonUnsupported,
		},
		{
			name: "per-metric no permission",
			metrics: []hgml.GpmMetric{{
				MetricId:   uint32(hgml.GPM_METRIC_SM_UTIL),
				HgmlReturn: uint32(hgml.ERROR_NO_PERMISSION),
				Value:      50,
			}},
			ret:        hgml.SUCCESS,
			wantReason: device.AcceleratorProcessReasonPermission,
		},
		{
			name: "per-metric transient no data",
			metrics: []hgml.GpmMetric{{
				MetricId:   uint32(hgml.GPM_METRIC_SM_UTIL),
				HgmlReturn: uint32(hgml.ERROR_NO_DATA),
				Value:      50,
			}},
			ret:        hgml.SUCCESS,
			wantReason: device.AcceleratorProcessReasonDriverError,
		},
		{
			name: "NaN rejected",
			metrics: []hgml.GpmMetric{{
				MetricId:   uint32(hgml.GPM_METRIC_SM_UTIL),
				HgmlReturn: uint32(hgml.SUCCESS),
				Value:      math.NaN(),
			}},
			ret:        hgml.SUCCESS,
			wantReason: device.AcceleratorProcessReasonDriverError,
		},
		{
			name: "positive Inf rejected",
			metrics: []hgml.GpmMetric{{
				MetricId:   uint32(hgml.GPM_METRIC_SM_UTIL),
				HgmlReturn: uint32(hgml.SUCCESS),
				Value:      math.Inf(1),
			}},
			ret:        hgml.SUCCESS,
			wantReason: device.AcceleratorProcessReasonDriverError,
		},
		{
			name: "negative Inf rejected",
			metrics: []hgml.GpmMetric{{
				MetricId:   uint32(hgml.GPM_METRIC_SM_UTIL),
				HgmlReturn: uint32(hgml.SUCCESS),
				Value:      math.Inf(-1),
			}},
			ret:        hgml.SUCCESS,
			wantReason: device.AcceleratorProcessReasonDriverError,
		},
		{
			name: "negative finite clamped to 0",
			metrics: []hgml.GpmMetric{{
				MetricId:   uint32(hgml.GPM_METRIC_SM_UTIL),
				HgmlReturn: uint32(hgml.SUCCESS),
				Value:      -5.2,
			}},
			ret:        hgml.SUCCESS,
			wantVal:    0,
			wantReason: device.AcceleratorProcessReasonNone,
		},
		{
			name: "exact zero",
			metrics: []hgml.GpmMetric{{
				MetricId:   uint32(hgml.GPM_METRIC_SM_UTIL),
				HgmlReturn: uint32(hgml.SUCCESS),
				Value:      0.0,
			}},
			ret:        hgml.SUCCESS,
			wantVal:    0,
			wantReason: device.AcceleratorProcessReasonNone,
		},
		{
			name: "rounds down 24.4 to 24",
			metrics: []hgml.GpmMetric{{
				MetricId:   uint32(hgml.GPM_METRIC_SM_UTIL),
				HgmlReturn: uint32(hgml.SUCCESS),
				Value:      24.4,
			}},
			ret:        hgml.SUCCESS,
			wantVal:    24,
			wantReason: device.AcceleratorProcessReasonNone,
		},
		{
			name: "rounds up 24.5 to 25",
			metrics: []hgml.GpmMetric{{
				MetricId:   uint32(hgml.GPM_METRIC_SM_UTIL),
				HgmlReturn: uint32(hgml.SUCCESS),
				Value:      24.5,
			}},
			ret:        hgml.SUCCESS,
			wantVal:    25,
			wantReason: device.AcceleratorProcessReasonNone,
		},
		{
			name: "rounds 99.99 to 100",
			metrics: []hgml.GpmMetric{{
				MetricId:   uint32(hgml.GPM_METRIC_SM_UTIL),
				HgmlReturn: uint32(hgml.SUCCESS),
				Value:      99.99,
			}},
			ret:        hgml.SUCCESS,
			wantVal:    100,
			wantReason: device.AcceleratorProcessReasonNone,
		},
		{
			name: "above 100 clamped to 100",
			metrics: []hgml.GpmMetric{{
				MetricId:   uint32(hgml.GPM_METRIC_SM_UTIL),
				HgmlReturn: uint32(hgml.SUCCESS),
				Value:      125.6,
			}},
			ret:        hgml.SUCCESS,
			wantVal:    100,
			wantReason: device.AcceleratorProcessReasonNone,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := extractGpmSMUtil(tc.metrics, tc.ret)
			assert.Equal(t, tc.wantReason, reason)
			assert.Equal(t, tc.wantVal, got)
		})
	}
}

func TestMigGpmSampler_ColdSteadyExpiredRapidAndPruning(t *testing.T) {
	backend := newFakeGpmBackend()
	now := time.Unix(1_000, 0)
	var sleeps []time.Duration

	sampler := newMigGpmSampler[string, uint64](backend, klog.Background())
	sampler.now = func() time.Time { return now }
	sampler.sleep = func(d time.Duration) {
		// Verify mutex is NOT held while sleeping.
		assert.True(t, sampler.mu.TryLock(), "mutex must not be held during coldWait sleep")
		sampler.mu.Unlock()
		sleeps = append(sleeps, d)
		now = now.Add(d)
	}

	cards := []migGpmCard[string]{
		{
			parentUUID: "PPU-0",
			dev:        "PPU-0",
			targets: []migGpmTarget{
				{migUUID: "MIG-0a", gpuInstanceID: 1},
				{migUUID: "MIG-0b", gpuInstanceID: 2},
			},
		},
		{
			parentUUID: "PPU-1",
			dev:        "PPU-1",
			targets: []migGpmTarget{
				{migUUID: "MIG-1a", gpuInstanceID: 1},
			},
		},
	}

	// 1. Cold start across 2 cards / 3 MIGs: exactly ONE shared 150ms sleep.
	res := sampler.Sample(cards)
	assert.Equal(t, []time.Duration{migGpmColdWait}, sleeps)
	for _, k := range []migGpmPartitionKey{
		{parentUUID: "PPU-0", migUUID: "MIG-0a"},
		{parentUUID: "PPU-0", migUUID: "MIG-0b"},
		{parentUUID: "PPU-1", migUUID: "MIG-1a"},
	} {
		reading, ok := res.partitions[k]
		require.True(t, ok, "missing reading for %+v", k)
		require.NotNil(t, reading.coresPercent)
		assert.Equal(t, uint32(42), *reading.coresPercent)
		assert.Equal(t, device.AcceleratorProcessReasonNone, reading.reason)
	}
	assert.Equal(t, []hgml.GpmMetricId{
		hgml.GPM_METRIC_SM_UTIL,
		hgml.GPM_METRIC_SM_UTIL,
		hgml.GPM_METRIC_SM_UTIL,
	}, backend.queriedMetrics)
	allocs, frees, live, doubleFrees := backend.stats()
	assert.Equal(t, 6, allocs)
	assert.Equal(t, 3, frees)
	assert.Equal(t, 3, live)
	assert.Equal(t, 0, doubleFrees)

	// 2. Steady state at exact minInterval (150ms): zero sleep.
	sleeps = nil
	now = now.Add(migGpmMinInterval)
	res = sampler.Sample(cards)
	assert.Empty(t, sleeps, "steady state must not sleep")
	assert.Equal(t, uint32(42), *res.partitions[migGpmPartitionKey{"PPU-0", "MIG-0a"}].coresPercent)
	allocs, frees, live, doubleFrees = backend.stats()
	assert.Equal(t, 9, allocs)
	assert.Equal(t, 6, frees)
	assert.Equal(t, 3, live)
	assert.Equal(t, 0, doubleFrees)

	// 3. Steady state at exact maxInterval (300s): zero sleep.
	now = now.Add(migGpmMaxInterval)
	res = sampler.Sample(cards)
	assert.Empty(t, sleeps, "maxInterval boundary must remain steady state")
	assert.Equal(t, uint32(42), *res.partitions[migGpmPartitionKey{"PPU-1", "MIG-1a"}].coresPercent)

	// 4. Rapid poll (elapsed < 150ms): isolated sampling, leaves cached handles untouched.
	cachedBefore := make(map[migGpmKey]uint64)
	sampler.mu.Lock()
	for k, e := range sampler.entries {
		cachedBefore[k] = e.sample
	}
	sampler.mu.Unlock()

	now = now.Add(50 * time.Millisecond)
	res = sampler.Sample(cards)
	assert.Equal(t, []time.Duration{migGpmColdWait}, sleeps)
	assert.Equal(t, uint32(42), *res.partitions[migGpmPartitionKey{"PPU-0", "MIG-0a"}].coresPercent)
	sampler.mu.Lock()
	for k, wantSample := range cachedBefore {
		require.Contains(t, sampler.entries, k)
		assert.Equal(t, wantSample, sampler.entries[k].sample, "rapid poll must leave cached handle untouched")
	}
	sampler.mu.Unlock()

	// 5. Negative elapsed (clock skew / concurrent overlap): isolated sampling, leaves cached handles untouched.
	sleeps = nil
	now = now.Add(-1 * time.Second)
	res = sampler.Sample(cards)
	assert.Equal(t, []time.Duration{migGpmColdWait}, sleeps)
	assert.Equal(t, uint32(42), *res.partitions[migGpmPartitionKey{"PPU-0", "MIG-0b"}].coresPercent)
	sampler.mu.Lock()
	for k, wantSample := range cachedBefore {
		require.Contains(t, sampler.entries, k)
		assert.Equal(t, wantSample, sampler.entries[k].sample, "negative elapsed must leave cached handle untouched")
	}
	sampler.mu.Unlock()

	// 6. Expired (> 300s): frees expired samples and re-bootstraps with one coldWait.
	sleeps = nil
	now = now.Add(2*time.Second + migGpmMaxInterval + time.Millisecond)
	res = sampler.Sample(cards)
	assert.Equal(t, []time.Duration{migGpmColdWait}, sleeps)
	assert.Equal(t, uint32(42), *res.partitions[migGpmPartitionKey{"PPU-0", "MIG-0a"}].coresPercent)
	_, _, live, doubleFrees = backend.stats()
	assert.Equal(t, 3, live)
	assert.Equal(t, 0, doubleFrees)

	// 7. MIG destroy and recreate with same gpuInstanceID and new migUUID prunes stale sample and starts cold.
	sleeps = nil
	now = now.Add(time.Second)
	recreatedCards := []migGpmCard[string]{
		{
			parentUUID: "PPU-0",
			dev:        "PPU-0",
			targets: []migGpmTarget{
				{migUUID: "MIG-0a-new", gpuInstanceID: 1},
				{migUUID: "MIG-0b", gpuInstanceID: 2},
			},
		},
		{
			parentUUID: "PPU-1",
			dev:        "PPU-1",
			targets: []migGpmTarget{
				{migUUID: "MIG-1a", gpuInstanceID: 1},
			},
		},
	}
	res = sampler.Sample(recreatedCards)
	assert.Equal(t, []time.Duration{migGpmColdWait}, sleeps, "recreated MIG must cold-start")
	assert.Equal(t, uint32(42), *res.partitions[migGpmPartitionKey{"PPU-0", "MIG-0a-new"}].coresPercent)
	sampler.mu.Lock()
	assert.NotContains(t, sampler.entries, migGpmKey{parentUUID: "PPU-0", migUUID: "MIG-0a", gpuInstanceID: 1})
	assert.Contains(t, sampler.entries, migGpmKey{parentUUID: "PPU-0", migUUID: "MIG-0a-new", gpuInstanceID: 1})
	sampler.mu.Unlock()

	// 8. Card leaving MIG mode / 0 devices prunes all remaining samples.
	sleeps = nil
	now = now.Add(time.Second)
	_ = sampler.Sample(nil)
	assert.Empty(t, sleeps)
	allocs, frees, live, doubleFrees = backend.stats()
	assert.Equal(t, allocs, frees)
	assert.Equal(t, 0, live)
	assert.Equal(t, 0, doubleFrees)
}

func TestMigGpmSampler_MultiCIGIDeduplication(t *testing.T) {
	backend := newFakeGpmBackend()
	now := time.Unix(2_000, 0)
	var sleeps []time.Duration

	sampler := newMigGpmSampler[string, uint64](backend, klog.Background())
	sampler.now = func() time.Time { return now }
	sampler.sleep = func(d time.Duration) {
		sleeps = append(sleeps, d)
		now = now.Add(d)
	}

	cards := []migGpmCard[string]{{
		parentUUID: "PPU-0",
		dev:        "PPU-0",
		targets: []migGpmTarget{
			{migUUID: "MIG-ci-0", gpuInstanceID: 7},
			{migUUID: "MIG-ci-1", gpuInstanceID: 7},
		},
	}}

	// Cold pass: hardware MigSampleGet for GI 7 called only twice (sample1 + sample2), NOT four times.
	res := sampler.Sample(cards)
	assert.Equal(t, []time.Duration{migGpmColdWait}, sleeps)
	assert.Equal(t, 2, backend.migSampleCalls[migGpmGIKey{"PPU-0", 7}])
	assert.Equal(t, 1, backend.metricCalls)
	require.NotNil(t, res.partitions[migGpmPartitionKey{"PPU-0", "MIG-ci-0"}].coresPercent)
	require.NotNil(t, res.partitions[migGpmPartitionKey{"PPU-0", "MIG-ci-1"}].coresPercent)
	assert.Equal(t, uint32(42), *res.partitions[migGpmPartitionKey{"PPU-0", "MIG-ci-0"}].coresPercent)
	assert.Equal(t, uint32(42), *res.partitions[migGpmPartitionKey{"PPU-0", "MIG-ci-1"}].coresPercent)

	allocs, frees, live, doubleFrees := backend.stats()
	assert.Equal(t, 2, allocs)
	assert.Equal(t, 1, frees)
	assert.Equal(t, 1, live)
	assert.Equal(t, 0, doubleFrees)

	// Steady pass with one CI removed: surviving CI keeps steady state with zero sleep!
	sleeps = nil
	now = now.Add(time.Second)
	res = sampler.Sample([]migGpmCard[string]{{
		parentUUID: "PPU-0",
		dev:        "PPU-0",
		targets:    []migGpmTarget{{migUUID: "MIG-ci-1", gpuInstanceID: 7}},
	}})
	assert.Empty(t, sleeps)
	assert.Equal(t, 3, backend.migSampleCalls[migGpmGIKey{"PPU-0", 7}])
	assert.Equal(t, uint32(42), *res.partitions[migGpmPartitionKey{"PPU-0", "MIG-ci-1"}].coresPercent)

	// Close frees the single retained sample without double-freeing.
	require.NoError(t, sampler.Close())
	allocs, frees, live, doubleFrees = backend.stats()
	assert.Equal(t, allocs, frees)
	assert.Equal(t, 0, live)
	assert.Equal(t, 0, doubleFrees)
}

func TestMigGpmSampler_PerCardSupportAndGracefulDegradation(t *testing.T) {
	backend := newFakeGpmBackend()
	backend.querySupportFn = func(dev string) (hgml.GpmSupport, hgml.Return) {
		switch dev {
		case "PPU-fn-missing":
			return hgml.GpmSupport{}, hgml.ERROR_FUNCTION_NOT_FOUND
		case "PPU-not-supported":
			return hgml.GpmSupport{}, hgml.ERROR_NOT_SUPPORTED
		case "PPU-zero-flag":
			return hgml.GpmSupport{Version: hgml.GPM_SUPPORT_VERSION, IsSupportedDevice: 0}, hgml.SUCCESS
		case "PPU-no-perm":
			return hgml.GpmSupport{}, hgml.ERROR_NO_PERMISSION
		case "PPU-driver-err":
			return hgml.GpmSupport{}, hgml.ERROR_UNKNOWN
		default:
			return hgml.GpmSupport{Version: hgml.GPM_SUPPORT_VERSION, IsSupportedDevice: 1}, hgml.SUCCESS
		}
	}

	now := time.Unix(3_000, 0)
	sampler := newMigGpmSampler[string, uint64](backend, klog.Background())
	sampler.now = func() time.Time { return now }
	sampler.sleep = func(d time.Duration) { now = now.Add(d) }

	cards := []migGpmCard[string]{
		{parentUUID: "PPU-fn-missing", dev: "PPU-fn-missing", targets: []migGpmTarget{{migUUID: "MIG-1", gpuInstanceID: 1}}},
		{parentUUID: "PPU-not-supported", dev: "PPU-not-supported", targets: []migGpmTarget{{migUUID: "MIG-2", gpuInstanceID: 1}}},
		{parentUUID: "PPU-zero-flag", dev: "PPU-zero-flag", targets: []migGpmTarget{{migUUID: "MIG-3", gpuInstanceID: 1}}},
		{parentUUID: "PPU-no-perm", dev: "PPU-no-perm", targets: []migGpmTarget{{migUUID: "MIG-4", gpuInstanceID: 1}}},
		{parentUUID: "PPU-driver-err", dev: "PPU-driver-err", targets: []migGpmTarget{{migUUID: "MIG-5", gpuInstanceID: 1}}},
		{parentUUID: "PPU-ok", dev: "PPU-ok", targets: []migGpmTarget{{migUUID: "MIG-6", gpuInstanceID: 1}}},
	}

	res := sampler.Sample(cards)
	assert.Equal(t, device.AcceleratorProcessReasonUnsupported, res.cardReasons["PPU-fn-missing"])
	assert.Equal(t, device.AcceleratorProcessReasonUnsupported, res.cardReasons["PPU-not-supported"])
	assert.Equal(t, device.AcceleratorProcessReasonUnsupported, res.cardReasons["PPU-zero-flag"])
	assert.Equal(t, device.AcceleratorProcessReasonPermission, res.cardReasons["PPU-no-perm"])
	assert.Equal(t, device.AcceleratorProcessReasonDriverError, res.cardReasons["PPU-driver-err"])
	assert.Equal(t, device.AcceleratorProcessReasonNone, res.cardReasons["PPU-ok"])

	assert.Nil(t, res.partitions[migGpmPartitionKey{"PPU-fn-missing", "MIG-1"}].coresPercent)
	assert.Equal(t, device.AcceleratorProcessReasonUnsupported, res.partitions[migGpmPartitionKey{"PPU-fn-missing", "MIG-1"}].reason)
	assert.Equal(t, device.AcceleratorProcessReasonPermission, res.partitions[migGpmPartitionKey{"PPU-no-perm", "MIG-4"}].reason)
	assert.Equal(t, device.AcceleratorProcessReasonDriverError, res.partitions[migGpmPartitionKey{"PPU-driver-err", "MIG-5"}].reason)
	require.NotNil(t, res.partitions[migGpmPartitionKey{"PPU-ok", "MIG-6"}].coresPercent)
	assert.Equal(t, uint32(42), *res.partitions[migGpmPartitionKey{"PPU-ok", "MIG-6"}].coresPercent)

	// Only PPU-ok allocated samples.
	allocs, frees, live, _ := backend.stats()
	assert.Equal(t, 2, allocs)
	assert.Equal(t, 1, frees)
	assert.Equal(t, 1, live)
	require.NoError(t, sampler.Close())
}

func TestMigGpmSampler_SampleWithoutPruningPreservesSiblings(t *testing.T) {
	backend := newFakeGpmBackend()
	now := time.Unix(4_000, 0)
	var sleeps []time.Duration

	sampler := newMigGpmSampler[string, uint64](backend, klog.Background())
	sampler.now = func() time.Time { return now }
	sampler.sleep = func(d time.Duration) {
		sleeps = append(sleeps, d)
		now = now.Add(d)
	}

	allCards := []migGpmCard[string]{{
		parentUUID: "PPU-0",
		dev:        "PPU-0",
		targets: []migGpmTarget{
			{migUUID: "MIG-a", gpuInstanceID: 1},
			{migUUID: "MIG-b", gpuInstanceID: 2},
		},
	}}
	_ = sampler.Sample(allCards)
	require.Len(t, sleeps, 1)

	// Standalone partial pass for MIG-a only must NOT prune MIG-b.
	sleeps = nil
	now = now.Add(time.Second)
	_ = sampler.SampleWithoutPruning([]migGpmCard[string]{{
		parentUUID: "PPU-0",
		dev:        "PPU-0",
		targets:    []migGpmTarget{{migUUID: "MIG-a", gpuInstanceID: 1}},
	}})
	assert.Empty(t, sleeps)

	// Subsequent full pass must find MIG-b still cached (zero sleep).
	now = now.Add(time.Second)
	_ = sampler.Sample(allCards)
	assert.Empty(t, sleeps)

	require.NoError(t, sampler.Close())
	allocs, frees, live, doubleFrees := backend.stats()
	assert.Equal(t, allocs, frees)
	assert.Equal(t, 0, live)
	assert.Equal(t, 0, doubleFrees)
}

func TestMigGpmSampler_ErrorFreeResilienceAndPanicCleanup(t *testing.T) {
	t.Run("SampleFree error does not abort freeing sibling handles", func(t *testing.T) {
		backend := newFakeGpmBackend()
		var freeCalls int
		backend.sampleFreeFn = func(_ uint64) hgml.Return {
			freeCalls++
			if freeCalls == 1 {
				return hgml.ERROR_UNKNOWN
			}
			return hgml.SUCCESS
		}

		now := time.Unix(5_000, 0)
		sampler := newMigGpmSampler[string, uint64](backend, klog.Background())
		sampler.now = func() time.Time { return now }
		sampler.sleep = func(d time.Duration) { now = now.Add(d) }

		_ = sampler.Sample([]migGpmCard[string]{{
			parentUUID: "PPU-0",
			dev:        "PPU-0",
			targets: []migGpmTarget{
				{migUUID: "MIG-a", gpuInstanceID: 1},
				{migUUID: "MIG-b", gpuInstanceID: 2},
				{migUUID: "MIG-c", gpuInstanceID: 3},
			},
		}})

		// Close must attempt freeing all 3 retained handles even if one fails.
		freeCalls = 0
		err := sampler.Close()
		assert.Error(t, err)
		allocs, frees, live, doubleFrees := backend.stats()
		assert.Equal(t, allocs, frees)
		assert.Equal(t, 0, live)
		assert.Equal(t, 0, doubleFrees)
	})

	t.Run("panic during MetricsGet frees all owned handles", func(t *testing.T) {
		backend := newFakeGpmBackend()
		backend.metricsGetFn = func(_, _ uint64, _ ...hgml.GpmMetricId) ([]hgml.GpmMetric, hgml.Return) {
			panic("boom inside hgmlGpmMetricsGet")
		}

		now := time.Unix(6_000, 0)
		sampler := newMigGpmSampler[string, uint64](backend, klog.Background())
		sampler.now = func() time.Time { return now }
		sampler.sleep = func(d time.Duration) { now = now.Add(d) }

		assert.Panics(t, func() {
			_ = sampler.Sample([]migGpmCard[string]{{
				parentUUID: "PPU-0",
				dev:        "PPU-0",
				targets: []migGpmTarget{
					{migUUID: "MIG-a", gpuInstanceID: 1},
					{migUUID: "MIG-b", gpuInstanceID: 2},
				},
			}})
		})

		allocs, frees, live, doubleFrees := backend.stats()
		assert.Equal(t, allocs, frees)
		assert.Equal(t, 0, live)
		assert.Equal(t, 0, doubleFrees)
	})

	t.Run("MetricsGet failure frees sample1 and sample2 immediately", func(t *testing.T) {
		backend := newFakeGpmBackend()
		backend.metricsGetFn = func(_, _ uint64, _ ...hgml.GpmMetricId) ([]hgml.GpmMetric, hgml.Return) {
			return nil, hgml.ERROR_NO_DATA
		}

		now := time.Unix(7_000, 0)
		sampler := newMigGpmSampler[string, uint64](backend, klog.Background())
		sampler.now = func() time.Time { return now }
		sampler.sleep = func(d time.Duration) { now = now.Add(d) }

		res := sampler.Sample([]migGpmCard[string]{{
			parentUUID: "PPU-0",
			dev:        "PPU-0",
			targets:    []migGpmTarget{{migUUID: "MIG-a", gpuInstanceID: 1}},
		}})
		assert.Nil(t, res.partitions[migGpmPartitionKey{"PPU-0", "MIG-a"}].coresPercent)
		assert.Equal(t, device.AcceleratorProcessReasonDriverError, res.partitions[migGpmPartitionKey{"PPU-0", "MIG-a"}].reason)

		allocs, frees, live, doubleFrees := backend.stats()
		assert.Equal(t, allocs, frees)
		assert.Equal(t, 0, live)
		assert.Equal(t, 0, doubleFrees)
	})

	t.Run("SampleAlloc and MigSampleGet errors free all allocated handles", func(t *testing.T) {
		cases := []struct {
			name       string
			setup      func(b *fakeGpmBackend)
			wantReason device.AcceleratorProcessReason
		}{
			{
				name: "sample1 alloc error",
				setup: func(b *fakeGpmBackend) {
					b.sampleAllocFn = func(_ uint64) (uint64, hgml.Return) {
						return 0, hgml.ERROR_MEMORY
					}
				},
				wantReason: device.AcceleratorProcessReasonDriverError,
			},
			{
				name: "sample1 alloc returns zero handle with SUCCESS",
				setup: func(b *fakeGpmBackend) {
					b.sampleAllocFn = func(_ uint64) (uint64, hgml.Return) {
						return 0, hgml.SUCCESS
					}
				},
				wantReason: device.AcceleratorProcessReasonDriverError,
			},
			{
				name: "sample2 alloc error frees sample1",
				setup: func(b *fakeGpmBackend) {
					b.sampleAllocFn = func(id uint64) (uint64, hgml.Return) {
						if id == 2 {
							return 0, hgml.ERROR_NO_PERMISSION
						}
						return id, hgml.SUCCESS
					}
				},
				wantReason: device.AcceleratorProcessReasonPermission,
			},
			{
				name: "sample1 MigSampleGet error frees sample1",
				setup: func(b *fakeGpmBackend) {
					b.migSampleGetFn = func(_ string, _ uint32, _ uint64) hgml.Return {
						return hgml.ERROR_GPU_IS_LOST
					}
				},
				wantReason: device.AcceleratorProcessReasonDriverError,
			},
			{
				name: "sample2 MigSampleGet error frees sample1 and sample2",
				setup: func(b *fakeGpmBackend) {
					var calls int
					b.migSampleGetFn = func(_ string, _ uint32, _ uint64) hgml.Return {
						calls++
						if calls == 2 {
							return hgml.ERROR_NOT_SUPPORTED
						}
						return hgml.SUCCESS
					}
				},
				wantReason: device.AcceleratorProcessReasonUnsupported,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				backend := newFakeGpmBackend()
				tc.setup(backend)
				now := time.Unix(7_500, 0)
				sampler := newMigGpmSampler[string, uint64](backend, klog.Background())
				sampler.now = func() time.Time { return now }
				sampler.sleep = func(d time.Duration) { now = now.Add(d) }

				res := sampler.Sample([]migGpmCard[string]{{
					parentUUID: "PPU-0",
					dev:        "PPU-0",
					targets:    []migGpmTarget{{migUUID: "MIG-a", gpuInstanceID: 1}},
				}})
				reading := res.partitions[migGpmPartitionKey{"PPU-0", "MIG-a"}]
				assert.Nil(t, reading.coresPercent)
				assert.Equal(t, tc.wantReason, reading.reason)

				allocs, frees, live, doubleFrees := backend.stats()
				assert.Equal(t, allocs, frees)
				assert.Equal(t, 0, live)
				assert.Equal(t, 0, doubleFrees)
			})
		}
	})

	t.Run("Close is idempotent and post-Close Sample allocates nothing", func(t *testing.T) {
		backend := newFakeGpmBackend()
		sampler := newMigGpmSampler[string, uint64](backend, klog.Background())
		sampler.sleep = func(time.Duration) {}

		require.NoError(t, sampler.Close())
		require.NoError(t, sampler.Close())

		res := sampler.Sample([]migGpmCard[string]{{
			parentUUID: "PPU-0",
			dev:        "PPU-0",
			targets:    []migGpmTarget{{migUUID: "MIG-a", gpuInstanceID: 1}},
		}})
		assert.Equal(t, device.AcceleratorProcessReasonDriverError, res.partitions[migGpmPartitionKey{"PPU-0", "MIG-a"}].reason)
		allocs, frees, live, _ := backend.stats()
		assert.Equal(t, 0, allocs)
		assert.Equal(t, 0, frees)
		assert.Equal(t, 0, live)
	})
}

func TestMigGpmSampler_CloseAndResetRaceSafety(t *testing.T) {
	t.Run("Close racing with in-flight sampling leaks zero handles", func(t *testing.T) {
		backend := newFakeGpmBackend()
		enteredSleep := make(chan struct{})
		releaseSleep := make(chan struct{})

		sampler := newMigGpmSampler[string, uint64](backend, klog.Background())
		sampler.sleep = func(time.Duration) {
			close(enteredSleep)
			<-releaseSleep
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = sampler.Sample([]migGpmCard[string]{{
				parentUUID: "PPU-0",
				dev:        "PPU-0",
				targets:    []migGpmTarget{{migUUID: "MIG-a", gpuInstanceID: 1}},
			}})
		}()

		<-enteredSleep
		require.NoError(t, sampler.Close())
		close(releaseSleep)
		wg.Wait()

		allocs, frees, live, doubleFrees := backend.stats()
		assert.Equal(t, 2, allocs)
		assert.Equal(t, 2, frees)
		assert.Equal(t, 0, live)
		assert.Equal(t, 0, doubleFrees)
	})

	t.Run("Reset racing with in-flight sampling discards stale sample2", func(t *testing.T) {
		backend := newFakeGpmBackend()
		enteredSleep := make(chan struct{})
		releaseSleep := make(chan struct{})

		sampler := newMigGpmSampler[string, uint64](backend, klog.Background())
		sampler.sleep = func(time.Duration) {
			close(enteredSleep)
			<-releaseSleep
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = sampler.Sample([]migGpmCard[string]{{
				parentUUID: "PPU-0",
				dev:        "PPU-0",
				targets:    []migGpmTarget{{migUUID: "MIG-a", gpuInstanceID: 1}},
			}})
		}()

		<-enteredSleep
		sampler.Reset()
		close(releaseSleep)
		wg.Wait()

		allocs, frees, live, doubleFrees := backend.stats()
		assert.Equal(t, 2, allocs)
		assert.Equal(t, 2, frees)
		assert.Equal(t, 0, live)
		assert.Equal(t, 0, doubleFrees)
	})

	t.Run("older in-flight Sample discards sample2 when newer entry occupies key", func(t *testing.T) {
		backend := newFakeGpmBackend()
		tOld := time.Unix(9_000, 0)
		tNew := tOld.Add(5 * time.Second)

		olderEnteredSleep := make(chan struct{})
		releaseOlder := make(chan struct{})
		var sleepCount atomic.Int32

		sampler := newMigGpmSampler[string, uint64](backend, klog.Background())
		sampler.now = func() time.Time {
			if sleepCount.Load() >= 2 {
				return tNew
			}
			return tOld
		}
		sampler.sleep = func(time.Duration) {
			if sleepCount.Add(1) == 1 {
				close(olderEnteredSleep)
				<-releaseOlder
			}
		}

		cards := []migGpmCard[string]{{
			parentUUID: "PPU-0",
			dev:        "PPU-0",
			targets:    []migGpmTarget{{migUUID: "MIG-a", gpuInstanceID: 1}},
		}}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = sampler.Sample(cards)
		}()

		<-olderEnteredSleep
		// Newer caller completes first and caches its sample at tNew.
		_ = sampler.Sample(cards)
		sampler.mu.Lock()
		newerSample := sampler.entries[migGpmKey{"PPU-0", "MIG-a", 1}].sample
		sampler.mu.Unlock()

		// Release older caller whose sample2 is stamped tOld (actually tNew in this clock,
		// so test equal/older timestamp: !capturedAt.After(existing.capturedAt)).
		close(releaseOlder)
		wg.Wait()

		sampler.mu.Lock()
		assert.Equal(t, newerSample, sampler.entries[migGpmKey{"PPU-0", "MIG-a", 1}].sample)
		sampler.mu.Unlock()

		require.NoError(t, sampler.Close())
		allocs, frees, live, doubleFrees := backend.stats()
		assert.Equal(t, allocs, frees)
		assert.Equal(t, 0, live)
		assert.Equal(t, 0, doubleFrees)
	})

	t.Run("concurrent Sample, Reset, and Close under race detector", func(t *testing.T) {
		backend := newFakeGpmBackend()
		var clockNs atomic.Int64
		clockNs.Store(time.Unix(10_000, 0).UnixNano())

		sampler := newMigGpmSampler[string, uint64](backend, klog.Background())
		sampler.now = func() time.Time {
			return time.Unix(0, clockNs.Add(int64(200*time.Millisecond)))
		}
		sampler.sleep = func(time.Duration) {
			clockNs.Add(int64(migGpmColdWait))
		}

		cards := []migGpmCard[string]{{
			parentUUID: "PPU-0",
			dev:        "PPU-0",
			targets: []migGpmTarget{
				{migUUID: "MIG-a", gpuInstanceID: 1},
				{migUUID: "MIG-b", gpuInstanceID: 2},
			},
		}}

		var wg sync.WaitGroup
		for g := 0; g < 6; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; i < 20; i++ {
					if id == 0 && i%5 == 0 {
						sampler.Reset()
						continue
					}
					_ = sampler.Sample(cards)
				}
			}(g)
		}
		wg.Wait()
		require.NoError(t, sampler.Close())

		allocs, frees, live, doubleFrees := backend.stats()
		assert.Equal(t, allocs, frees)
		assert.Equal(t, 0, live)
		assert.Equal(t, 0, doubleFrees)
	})
}
