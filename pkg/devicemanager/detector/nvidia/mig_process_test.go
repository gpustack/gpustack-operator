package nvidia

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"

	"gpustack.ai/gpustack/binding/nvml"
	"gpustack.ai/gpustack/pkg/device"
)

func placement(start, length int32) []device.AcceleratorPlacement {
	return []device.AcceleratorPlacement{{Start: start, Length: length}}
}

// request is an allocation that recorded no partition identifier — everything one made before the
// field existed, and the shape the paths that never reach a driver are exercised with.
func request(profile string, start, length int32) device.AcceleratorPartitionRequest {
	return device.AcceleratorPartitionRequest{
		DeviceID:   "GPU-0",
		Profile:    profile,
		Placements: placement(start, length),
	}
}

// addressed is the same allocation with the identifier the device plugin recorded when the partition
// was created.
func addressed(id, profile string, start, length int32) device.AcceleratorPartitionRequest {
	req := request(profile, start, length)
	req.ID = id
	return req
}

// read is one partition's answer about itself, as its own MIG device handle reports it.
func read(id string, totalBytes, usedBytes uint64, cores *uint32, coresReason device.AcceleratorProcessReason) migPartition {
	return migPartition{
		id:           id,
		totalBytes:   totalBytes,
		usedBytes:    usedBytes,
		coresPercent: cores,
		coresReason:  coresReason,
	}
}

// addressableSource is a partitioned card that answers for the partitions it carries and for no
// others, so a case states only what it changes.
func addressableSource(carried map[string]migPartition) migPartitionSource {
	return migPartitionSource{
		migEnabled: func() (bool, device.AcceleratorProcessReason) {
			return true, device.AcceleratorProcessReasonNone
		},
		partitionByID: func(id string) (migPartition, device.AcceleratorProcessReason, bool) {
			partition, ok := carried[id]
			if !ok {
				return migPartition{}, device.AcceleratorProcessReasonNone, false
			}
			return partition, device.AcceleratorProcessReasonNone, true
		},
	}
}

// TestResolvePartitions is the task's core: a partition is addressed by the identifier its
// allocation recorded, and every request is answered whether or not anything could be read from it.
func TestResolvePartitions(t *testing.T) {
	// Two 1g partitions of one card and one 3g, as the driver names them.
	carried := map[string]migPartition{
		"MIG-aaa": read("MIG-aaa", 10<<30, 0, ptr.To[uint32](0), device.AcceleratorProcessReasonNone),
		"MIG-bbb": read("MIG-bbb", 10<<30, 6<<30, ptr.To[uint32](64), device.AcceleratorProcessReasonNone),
		"MIG-ccc": read("MIG-ccc", 40<<30, 2<<30, nil, device.AcceleratorProcessReasonUnsupported),
		"MIG-ddd": read("MIG-ddd", 10<<30, 1<<30, nil, device.AcceleratorProcessReasonPermission),
		"MIG-eee": read("MIG-eee", 10<<30, 1<<30, nil, device.AcceleratorProcessReasonDriverError),
	}

	cases := []struct {
		name     string
		requests []device.AcceleratorPartitionRequest
		source   func() migPartitionSource
		want     []device.AcceleratorPartition
	}{
		{
			name:     "a busy partition names and sizes itself with GPM compute utilization",
			requests: []device.AcceleratorPartitionRequest{addressed("MIG-bbb", "1g.10gb", 1, 1)},
			source:   func() migPartitionSource { return addressableSource(carried) },
			want: []device.AcceleratorPartition{{
				DeviceID:         "GPU-0",
				Profile:          "1g.10gb",
				Placements:       placement(1, 1),
				ID:               "MIG-bbb",
				MemoryTotalBytes: ptr.To[uint64](10 << 30),
				MemoryUsedBytes:  ptr.To[uint64](6 << 30),
				CoresPercent:     ptr.To[uint32](64),
				CoresReason:      device.AcceleratorProcessReasonNone,
			}},
		},
		{
			name:     "an idle partition reports zero memory and zero compute, not absent",
			requests: []device.AcceleratorPartitionRequest{addressed("MIG-aaa", "1g.10gb", 0, 1)},
			source:   func() migPartitionSource { return addressableSource(carried) },
			want: []device.AcceleratorPartition{{
				DeviceID:         "GPU-0",
				Profile:          "1g.10gb",
				Placements:       placement(0, 1),
				ID:               "MIG-aaa",
				MemoryTotalBytes: ptr.To[uint64](10 << 30),
				MemoryUsedBytes:  ptr.To[uint64](0),
				CoresPercent:     ptr.To[uint32](0),
				CoresReason:      device.AcceleratorProcessReasonNone,
			}},
		},
		{
			name: "two partitions of one card preserve per-partition GPM measurements and reasons",
			requests: []device.AcceleratorPartitionRequest{
				addressed("MIG-bbb", "1g.10gb", 1, 1),
				addressed("MIG-ccc", "3g.40gb", 4, 4),
			},
			source: func() migPartitionSource { return addressableSource(carried) },
			want: []device.AcceleratorPartition{
				{
					DeviceID:         "GPU-0",
					Profile:          "1g.10gb",
					Placements:       placement(1, 1),
					ID:               "MIG-bbb",
					MemoryTotalBytes: ptr.To[uint64](10 << 30),
					MemoryUsedBytes:  ptr.To[uint64](6 << 30),
					CoresPercent:     ptr.To[uint32](64),
					CoresReason:      device.AcceleratorProcessReasonNone,
				},
				{
					DeviceID:         "GPU-0",
					Profile:          "3g.40gb",
					Placements:       placement(4, 4),
					ID:               "MIG-ccc",
					MemoryTotalBytes: ptr.To[uint64](40 << 30),
					MemoryUsedBytes:  ptr.To[uint64](2 << 30),
					CoresReason:      device.AcceleratorProcessReasonUnsupported,
				},
			},
		},
		{
			name:     "GPM permission refusal reports permission CoresReason",
			requests: []device.AcceleratorPartitionRequest{addressed("MIG-ddd", "1g.10gb", 0, 1)},
			source:   func() migPartitionSource { return addressableSource(carried) },
			want: []device.AcceleratorPartition{{
				DeviceID:         "GPU-0",
				Profile:          "1g.10gb",
				Placements:       placement(0, 1),
				ID:               "MIG-ddd",
				MemoryTotalBytes: ptr.To[uint64](10 << 30),
				MemoryUsedBytes:  ptr.To[uint64](1 << 30),
				CoresReason:      device.AcceleratorProcessReasonPermission,
			}},
		},
		{
			name:     "transient GPM failure reports transient driver error CoresReason",
			requests: []device.AcceleratorPartitionRequest{addressed("MIG-eee", "1g.10gb", 0, 1)},
			source:   func() migPartitionSource { return addressableSource(carried) },
			want: []device.AcceleratorPartition{{
				DeviceID:         "GPU-0",
				Profile:          "1g.10gb",
				Placements:       placement(0, 1),
				ID:               "MIG-eee",
				MemoryTotalBytes: ptr.To[uint64](10 << 30),
				MemoryUsedBytes:  ptr.To[uint64](1 << 30),
				CoresReason:      device.AcceleratorProcessReasonDriverError,
			}},
		},
		{
			name:     "an allocation that recorded no identifier reports transient driver error for memory and cores",
			requests: []device.AcceleratorPartitionRequest{request("1g.10gb", 0, 1)},
			source:   func() migPartitionSource { return addressableSource(carried) },
			want: []device.AcceleratorPartition{{
				DeviceID:     "GPU-0",
				Profile:      "1g.10gb",
				Placements:   placement(0, 1),
				MemoryReason: device.AcceleratorProcessReasonDriverError,
				CoresReason:  device.AcceleratorProcessReasonDriverError,
			}},
		},
		{
			name:     "an identifier the card no longer carries reports transient driver error for memory and cores",
			requests: []device.AcceleratorPartitionRequest{addressed("MIG-zzz", "1g.10gb", 0, 1)},
			source:   func() migPartitionSource { return addressableSource(carried) },
			want: []device.AcceleratorPartition{{
				DeviceID:     "GPU-0",
				Profile:      "1g.10gb",
				Placements:   placement(0, 1),
				MemoryReason: device.AcceleratorProcessReasonDriverError,
				CoresReason:  device.AcceleratorProcessReasonDriverError,
			}},
		},
		{
			name:     "a card whose MIG mode is off holds no partition to read",
			requests: []device.AcceleratorPartitionRequest{addressed("MIG-aaa", "1g.10gb", 0, 1)},
			source: func() migPartitionSource {
				src := addressableSource(carried)
				src.migEnabled = func() (bool, device.AcceleratorProcessReason) {
					return false, device.AcceleratorProcessReasonUnsupported
				}
				return src
			},
			want: []device.AcceleratorPartition{{
				DeviceID:     "GPU-0",
				Profile:      "1g.10gb",
				Placements:   placement(0, 1),
				MemoryReason: device.AcceleratorProcessReasonUnsupported,
				CoresReason:  device.AcceleratorProcessReasonUnsupported,
			}},
		},
		{
			name:     "a card whose partitions could not be listed reports permission for both memory and cores",
			requests: []device.AcceleratorPartitionRequest{addressed("MIG-aaa", "1g.10gb", 0, 1)},
			source: func() migPartitionSource {
				src := addressableSource(carried)
				src.partitionByID = func(string) (migPartition, device.AcceleratorProcessReason, bool) {
					return migPartition{}, device.AcceleratorProcessReasonPermission, false
				}
				return src
			},
			want: []device.AcceleratorPartition{{
				DeviceID:     "GPU-0",
				Profile:      "1g.10gb",
				Placements:   placement(0, 1),
				MemoryReason: device.AcceleratorProcessReasonPermission,
				CoresReason:  device.AcceleratorProcessReasonPermission,
			}},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, resolvePartitions(c.requests, c.source()))
		})
	}
}

// TestResolvePartitionsReadsEachPartitionOnce pins the cost recording the identifier buys: each
// partition is one addressed read, and nothing walks the driver's profile catalog to translate a
// recorded profile name back into a profile id.
func TestResolvePartitionsReadsEachPartitionOnce(t *testing.T) {
	carried := map[string]migPartition{
		"MIG-aaa": read("MIG-aaa", 10<<30, 1<<30, ptr.To[uint32](10), device.AcceleratorProcessReasonNone),
		"MIG-bbb": read("MIG-bbb", 10<<30, 2<<30, ptr.To[uint32](20), device.AcceleratorProcessReasonNone),
		"MIG-ccc": read("MIG-ccc", 10<<30, 3<<30, ptr.To[uint32](30), device.AcceleratorProcessReasonNone),
	}
	src := addressableSource(carried)
	reads := 0
	inner := src.partitionByID
	src.partitionByID = func(id string) (migPartition, device.AcceleratorProcessReason, bool) {
		reads++
		return inner(id)
	}

	got := resolvePartitions([]device.AcceleratorPartitionRequest{
		addressed("MIG-aaa", "1g.10gb", 0, 1),
		addressed("MIG-bbb", "1g.10gb", 1, 1),
		addressed("MIG-ccc", "1g.10gb", 2, 1),
	}, src)

	require.Len(t, got, 3)
	assert.Equal(t, 3, reads, "one addressed read per partition, and nothing else")
	for i, want := range []uint64{1 << 30, 2 << 30, 3 << 30} {
		require.NotNil(t, got[i].MemoryUsedBytes)
		assert.Equal(t, want, *got[i].MemoryUsedBytes, "each partition reads its own handle")
	}
	assert.Equal(t, []string{"MIG-aaa", "MIG-bbb", "MIG-ccc"},
		[]string{got[0].ID, got[1].ID, got[2].ID})
}

// TestDetectorServesPartitions pins that the detector this package constructs is the one the device
// manager's partition pass will use.
func TestDetectorServesPartitions(t *testing.T) {
	assert.Implements(t, (*device.AcceleratorPartitionDetector)(nil), New(device.DetectorOptions{}))
}

// TestMonitorAcceleratorPartitionsUnread pins the interface's promise — one answer per request — on
// the path where nothing can be read at all: no NVIDIA PCI device answers while an allocation still
// names a partition on one. It runs on any host, with or without a GPU.
func TestMonitorAcceleratorPartitionsUnread(t *testing.T) {
	detector, ok := New(device.DetectorOptions{}).(device.AcceleratorPartitionDetector)
	require.True(t, ok)

	requests := []device.AcceleratorPartitionRequest{
		request("1g.10gb", 0, 1),
		{DeviceID: "GPU-1", Profile: "3g.40gb", Placements: placement(4, 4)},
	}

	t.Run("no request costs no call", func(t *testing.T) {
		grp, err := detector.MonitorAcceleratorPartitions(false, nil)
		require.NoError(t, err)
		assert.Equal(t, Manufacturer, grp.Manufacturer)
		assert.Empty(t, grp.Partitions)
	})

	t.Run("no pci device answers for an allocated partition", func(t *testing.T) {
		grp, err := detector.MonitorAcceleratorPartitions(false, requests)
		require.NoError(t, err)
		assert.Equal(t, Manufacturer, grp.Manufacturer)
		require.Len(t, grp.Partitions, len(requests))
		for i := range grp.Partitions {
			assert.Equal(t, requests[i].DeviceID, grp.Partitions[i].DeviceID)
			assert.Equal(t, requests[i].Profile, grp.Partitions[i].Profile)
			assert.Empty(t, grp.Partitions[i].ID)
			assert.Nil(t, grp.Partitions[i].MemoryTotalBytes)
			assert.Nil(t, grp.Partitions[i].MemoryUsedBytes)
			assert.Equal(t, device.AcceleratorProcessReasonDriverError, grp.Partitions[i].MemoryReason)
			assert.Equal(t, device.AcceleratorProcessReasonDriverError, grp.Partitions[i].CoresReason)
		}
	})
}

// TestUnreadAcceleratorPartitions pins the shape of an answer nothing could be read into.
func TestUnreadAcceleratorPartitions(t *testing.T) {
	cases := []struct {
		name   string
		reason device.AcceleratorProcessReason
	}{
		{name: "permission", reason: device.AcceleratorProcessReasonPermission},
		{name: "driver error", reason: device.AcceleratorProcessReasonDriverError},
		{name: "unsupported", reason: device.AcceleratorProcessReasonUnsupported},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := unreadAcceleratorPartitions(
				[]device.AcceleratorPartitionRequest{request("1g.10gb", 0, 1)},
				tc.reason,
			)
			assert.Equal(t, []device.AcceleratorPartition{{
				DeviceID:     "GPU-0",
				Profile:      "1g.10gb",
				Placements:   placement(0, 1),
				MemoryReason: tc.reason,
				CoresReason:  tc.reason,
			}}, got)
		})
	}
}

func TestReadPartitionMemory(t *testing.T) {
	v2Sample := nvml.Memory_v2{Total: 10 << 30, Used: 4 << 30}
	v1Sample := nvml.Memory_v2{Total: 10 << 30, Used: 2 << 30}

	cases := []struct {
		name       string
		v2Mem      nvml.Memory_v2
		v2Ret      nvml.Return
		v1Mem      nvml.Memory_v2
		v1Ret      nvml.Return
		wantMem    nvml.Memory_v2
		wantReason device.AcceleratorProcessReason
	}{
		{
			name:       "v2 succeeds directly",
			v2Mem:      v2Sample,
			v2Ret:      nvml.SUCCESS,
			wantMem:    v2Sample,
			wantReason: device.AcceleratorProcessReasonNone,
		},
		{
			name:       "v2 unsupported falls back to v1 success",
			v2Ret:      nvml.ERROR_NOT_SUPPORTED,
			v1Mem:      v1Sample,
			v1Ret:      nvml.SUCCESS,
			wantMem:    v1Sample,
			wantReason: device.AcceleratorProcessReasonNone,
		},
		{
			name:       "v2 GPU_IS_LOST is preserved when v1 returns NOT_SUPPORTED",
			v2Ret:      nvml.ERROR_GPU_IS_LOST,
			v1Ret:      nvml.ERROR_NOT_SUPPORTED,
			wantReason: device.AcceleratorProcessReasonDriverError,
		},
		{
			name:       "v2 NO_PERMISSION is preserved when v1 returns FUNCTION_NOT_FOUND",
			v2Ret:      nvml.ERROR_NO_PERMISSION,
			v1Ret:      nvml.ERROR_FUNCTION_NOT_FOUND,
			wantReason: device.AcceleratorProcessReasonPermission,
		},
		{
			name:       "both unsupported reports unsupported",
			v2Ret:      nvml.ERROR_NOT_SUPPORTED,
			v1Ret:      nvml.ERROR_NOT_SUPPORTED,
			wantReason: device.AcceleratorProcessReasonUnsupported,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mem, reason := readPartitionMemory(
				func() (nvml.Memory_v2, nvml.Return) { return c.v2Mem, c.v2Ret },
				func() (nvml.Memory_v2, nvml.Return) { return c.v1Mem, c.v1Ret },
			)
			assert.Equal(t, c.wantReason, reason)
			assert.Equal(t, c.wantMem, mem)
		})
	}
}

// TestMonitorAcceleratorPartitionsStandaloneGPM verifies standalone MonitorAcceleratorPartitions
// falls back to the batched GPM sampler and classifies refusal reasons accurately.
func TestMonitorAcceleratorPartitionsStandaloneGPM(t *testing.T) {
	if scenario := os.Getenv("GPUSTACK_TEST_NVML_STANDALONE_PART"); scenario != "" {
		logPath := os.Getenv("GPUSTACK_TEST_NVML_CALL_LOG")
		d := New(device.DetectorOptions{})
		closer, ok := d.(io.Closer)
		require.True(t, ok)
		partitioner, ok := d.(device.AcceleratorPartitionDetector)
		require.True(t, ok)

		reqs := []device.AcceleratorPartitionRequest{
			{DeviceID: "GPU-0", ID: "MIG-GPU-0-0", Profile: "1g.10gb", Placements: placement(0, 1)},
			{DeviceID: "GPU-1", ID: "MIG-GPU-1-0", Profile: "1g.10gb", Placements: placement(0, 1)},
			{DeviceID: "GPU-0", ID: "MIG-missing", Profile: "1g.10gb", Placements: placement(2, 1)},
		}
		grp, err := partitioner.MonitorAcceleratorPartitions(true, reqs)
		require.NoError(t, err)
		require.Len(t, grp.Partitions, 3)

		byID := make(map[string]device.AcceleratorPartition, len(grp.Partitions))
		for _, p := range grp.Partitions {
			key := p.DeviceID + "/" + p.ID
			if p.ID == "" {
				key = p.DeviceID + "/missing"
			}
			byID[key] = p
		}

		switch scenario {
		case "supported":
			p0 := byID["GPU-0/MIG-GPU-0-0"]
			require.NotNil(t, p0.CoresPercent)
			assert.Equal(t, uint32(57), *p0.CoresPercent)
			assert.Equal(t, device.AcceleratorProcessReasonNone, p0.CoresReason)

			p1 := byID["GPU-1/MIG-GPU-1-0"]
			require.NotNil(t, p1.CoresPercent)
			assert.Equal(t, uint32(57), *p1.CoresPercent)
			assert.Equal(t, device.AcceleratorProcessReasonNone, p1.CoresReason)

			pMiss := byID["GPU-0/missing"]
			assert.Nil(t, pMiss.CoresPercent)
			assert.Equal(t, device.AcceleratorProcessReasonDriverError, pMiss.MemoryReason)
			assert.Equal(t, device.AcceleratorProcessReasonDriverError, pMiss.CoresReason)

		case "no_permission":
			p0 := byID["GPU-0/MIG-GPU-0-0"]
			assert.Nil(t, p0.CoresPercent)
			assert.Equal(t, device.AcceleratorProcessReasonPermission, p0.CoresReason)
			assert.Equal(t, device.AcceleratorProcessReasonNone, p0.MemoryReason)

		default:
			t.Fatalf("unknown scenario %q", scenario)
		}

		require.NoError(t, closer.Close())
		assert.Equal(t,
			countCallLogLines(t, logPath, "gpm_sample_alloc:"),
			countCallLogLines(t, logPath, "gpm_sample_free:"),
			"Close must free all GPM samples")
		return
	}

	dir := compileNVMLFixture(t)
	cases := []struct {
		name       string
		scenario   string
		gpmSupport string
	}{
		{name: "standalone batched GPM succeeds across 2 cards", scenario: "supported", gpmSupport: "1"},
		{name: "standalone GPM no permission reports permission reason", scenario: "no_permission", gpmSupport: "no_permission"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logPath := filepath.Join(t.TempDir(), "nvml_part_calls.log")
			cmd := exec.Command(os.Args[0], "-test.run=^TestMonitorAcceleratorPartitionsStandaloneGPM$", "-test.count=1")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(),
				"GPUSTACK_TEST_NVML_STANDALONE_PART="+tc.scenario,
				"GPUSTACK_TEST_NVML_CALL_LOG="+logPath,
				"GPUSTACK_TEST_NVML_COUNT=2",
				"GPUSTACK_TEST_NVML_MIG_MODE=enabled",
				"GPUSTACK_TEST_NVML_MIG_COUNT=1",
				"GPUSTACK_TEST_NVML_GPM_SUPPORT="+tc.gpmSupport,
				"GPUSTACK_TEST_NVML_GPM_SM_UTIL=57.2",
				"LD_LIBRARY_PATH="+dir,
				"DYLD_LIBRARY_PATH="+dir,
			)
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
		})
	}
}
