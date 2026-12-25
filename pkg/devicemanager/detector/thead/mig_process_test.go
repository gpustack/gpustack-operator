package thead

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/binding/hgml"
	"gpustack.ai/gpustack/pkg/device"
)

func partitionRequest(id, profile string, start, length int32) device.AcceleratorPartitionRequest {
	return device.AcceleratorPartitionRequest{
		DeviceID:   "PPU-0",
		ID:         id,
		Profile:    profile,
		Placements: []device.AcceleratorPlacement{{Start: start, Length: length}},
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
			read, ok := carried[id]
			if !ok {
				return migPartition{}, device.AcceleratorProcessReasonNone, false
			}
			return read, device.AcceleratorProcessReasonNone, true
		},
	}
}

// TestResolvePartitions verifies partition addressing by recorded identifier, independent
// memory and GPM compute resolution, and accurate reason propagation for missing or refused reads.
func TestResolvePartitions(t *testing.T) {
	carried := map[string]migPartition{
		"MIG-aaa": {
			id:           "MIG-aaa",
			totalBytes:   10 << 30,
			usedBytes:    1 << 30,
			coresPercent: ptrTo[uint32](47),
			coresReason:  device.AcceleratorProcessReasonNone,
		},
		"MIG-bbb": {
			id:           "MIG-bbb",
			totalBytes:   10 << 30,
			usedBytes:    0,
			coresPercent: ptrTo[uint32](0),
			coresReason:  device.AcceleratorProcessReasonNone,
		},
		"MIG-unsup": {
			id:          "MIG-unsup",
			totalBytes:  10 << 30,
			usedBytes:   2 << 30,
			coresReason: device.AcceleratorProcessReasonUnsupported,
		},
		"MIG-perm": {
			id:          "MIG-perm",
			totalBytes:  10 << 30,
			usedBytes:   2 << 30,
			coresReason: device.AcceleratorProcessReasonPermission,
		},
		"MIG-err": {
			id:          "MIG-err",
			totalBytes:  10 << 30,
			usedBytes:   2 << 30,
			coresReason: device.AcceleratorProcessReasonDriverError,
		},
	}

	cases := []struct {
		name     string
		requests []device.AcceleratorPartitionRequest
		source   func() migPartitionSource
		want     []device.AcceleratorPartition
	}{
		{
			name:     "a recorded identifier reads its own partition memory and GPM compute",
			requests: []device.AcceleratorPartitionRequest{partitionRequest("MIG-aaa", "1g.10gb", 0, 1)},
			source:   func() migPartitionSource { return addressableSource(carried) },
			want: []device.AcceleratorPartition{{
				DeviceID:         "PPU-0",
				ID:               "MIG-aaa",
				Profile:          "1g.10gb",
				Placements:       []device.AcceleratorPlacement{{Start: 0, Length: 1}},
				MemoryTotalBytes: ptrTo[uint64](10 << 30),
				MemoryUsedBytes:  ptrTo[uint64](1 << 30),
				CoresPercent:     ptrTo[uint32](47),
				CoresReason:      device.AcceleratorProcessReasonNone,
			}},
		},
		{
			name:     "an idle partition reads zero memory and zero compute, not an absence",
			requests: []device.AcceleratorPartitionRequest{partitionRequest("MIG-bbb", "1g.10gb", 1, 1)},
			source:   func() migPartitionSource { return addressableSource(carried) },
			want: []device.AcceleratorPartition{{
				DeviceID:         "PPU-0",
				ID:               "MIG-bbb",
				Profile:          "1g.10gb",
				Placements:       []device.AcceleratorPlacement{{Start: 1, Length: 1}},
				MemoryTotalBytes: ptrTo[uint64](10 << 30),
				MemoryUsedBytes:  ptrTo[uint64](0),
				CoresPercent:     ptrTo[uint32](0),
				CoresReason:      device.AcceleratorProcessReasonNone,
			}},
		},
		{
			name:     "card without GPM support preserves memory and reports unsupported compute",
			requests: []device.AcceleratorPartitionRequest{partitionRequest("MIG-unsup", "1g.10gb", 2, 1)},
			source:   func() migPartitionSource { return addressableSource(carried) },
			want: []device.AcceleratorPartition{{
				DeviceID:         "PPU-0",
				ID:               "MIG-unsup",
				Profile:          "1g.10gb",
				Placements:       []device.AcceleratorPlacement{{Start: 2, Length: 1}},
				MemoryTotalBytes: ptrTo[uint64](10 << 30),
				MemoryUsedBytes:  ptrTo[uint64](2 << 30),
				CoresReason:      device.AcceleratorProcessReasonUnsupported,
			}},
		},
		{
			name:     "GPM permission refusal reports permission reason",
			requests: []device.AcceleratorPartitionRequest{partitionRequest("MIG-perm", "1g.10gb", 3, 1)},
			source:   func() migPartitionSource { return addressableSource(carried) },
			want: []device.AcceleratorPartition{{
				DeviceID:         "PPU-0",
				ID:               "MIG-perm",
				Profile:          "1g.10gb",
				Placements:       []device.AcceleratorPlacement{{Start: 3, Length: 1}},
				MemoryTotalBytes: ptrTo[uint64](10 << 30),
				MemoryUsedBytes:  ptrTo[uint64](2 << 30),
				CoresReason:      device.AcceleratorProcessReasonPermission,
			}},
		},
		{
			name:     "transient GPM sampling failure reports driver error reason",
			requests: []device.AcceleratorPartitionRequest{partitionRequest("MIG-err", "1g.10gb", 4, 1)},
			source:   func() migPartitionSource { return addressableSource(carried) },
			want: []device.AcceleratorPartition{{
				DeviceID:         "PPU-0",
				ID:               "MIG-err",
				Profile:          "1g.10gb",
				Placements:       []device.AcceleratorPlacement{{Start: 4, Length: 1}},
				MemoryTotalBytes: ptrTo[uint64](10 << 30),
				MemoryUsedBytes:  ptrTo[uint64](2 << 30),
				CoresReason:      device.AcceleratorProcessReasonDriverError,
			}},
		},
		{
			name:     "an allocation that recorded no identifier reports transient driver error for memory and cores",
			requests: []device.AcceleratorPartitionRequest{partitionRequest("", "1g.10gb", 0, 1)},
			source:   func() migPartitionSource { return addressableSource(carried) },
			want: []device.AcceleratorPartition{{
				DeviceID:     "PPU-0",
				Profile:      "1g.10gb",
				Placements:   []device.AcceleratorPlacement{{Start: 0, Length: 1}},
				MemoryReason: device.AcceleratorProcessReasonDriverError,
				CoresReason:  device.AcceleratorProcessReasonDriverError,
			}},
		},
		{
			name:     "an identifier the card no longer carries reports transient driver error for memory and cores",
			requests: []device.AcceleratorPartitionRequest{partitionRequest("MIG-zzz", "1g.10gb", 0, 1)},
			source:   func() migPartitionSource { return addressableSource(carried) },
			want: []device.AcceleratorPartition{{
				DeviceID:     "PPU-0",
				Profile:      "1g.10gb",
				Placements:   []device.AcceleratorPlacement{{Start: 0, Length: 1}},
				MemoryReason: device.AcceleratorProcessReasonDriverError,
				CoresReason:  device.AcceleratorProcessReasonDriverError,
			}},
		},
		{
			name:     "a card whose MIG mode is off reports unsupported for memory and cores",
			requests: []device.AcceleratorPartitionRequest{partitionRequest("MIG-aaa", "1g.10gb", 0, 1)},
			source: func() migPartitionSource {
				src := addressableSource(carried)
				src.migEnabled = func() (bool, device.AcceleratorProcessReason) {
					return false, device.AcceleratorProcessReasonUnsupported
				}
				return src
			},
			want: []device.AcceleratorPartition{{
				DeviceID:     "PPU-0",
				Profile:      "1g.10gb",
				Placements:   []device.AcceleratorPlacement{{Start: 0, Length: 1}},
				MemoryReason: device.AcceleratorProcessReasonUnsupported,
				CoresReason:  device.AcceleratorProcessReasonUnsupported,
			}},
		},
		{
			name:     "a card whose MIG mode query failed transiently reports driver error for memory and cores",
			requests: []device.AcceleratorPartitionRequest{partitionRequest("MIG-aaa", "1g.10gb", 0, 1)},
			source: func() migPartitionSource {
				src := addressableSource(carried)
				src.migEnabled = func() (bool, device.AcceleratorProcessReason) {
					return false, device.AcceleratorProcessReasonDriverError
				}
				return src
			},
			want: []device.AcceleratorPartition{{
				DeviceID:     "PPU-0",
				Profile:      "1g.10gb",
				Placements:   []device.AcceleratorPlacement{{Start: 0, Length: 1}},
				MemoryReason: device.AcceleratorProcessReasonDriverError,
				CoresReason:  device.AcceleratorProcessReasonDriverError,
			}},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, resolvePartitions(c.requests, c.source()))
		})
	}
}

// TestResolvePartitionsWalksOnceForManyPartitions pins the cost this design exists for: however many
// partitions of one card the node holds, each is one addressed read and nothing enumerates the
// library's profile catalog, which this manufacturer publishes in 85 ids.
func TestResolvePartitionsWalksOnceForManyPartitions(t *testing.T) {
	carried := map[string]migPartition{
		"MIG-aaa": {id: "MIG-aaa", totalBytes: 10 << 30, usedBytes: 1 << 30},
		"MIG-bbb": {id: "MIG-bbb", totalBytes: 10 << 30, usedBytes: 2 << 30},
		"MIG-ccc": {id: "MIG-ccc", totalBytes: 10 << 30, usedBytes: 3 << 30},
	}
	src := addressableSource(carried)
	reads := 0
	inner := src.partitionByID
	src.partitionByID = func(id string) (migPartition, device.AcceleratorProcessReason, bool) {
		reads++
		return inner(id)
	}

	got := resolvePartitions([]device.AcceleratorPartitionRequest{
		partitionRequest("MIG-aaa", "1g.10gb", 0, 1),
		partitionRequest("MIG-bbb", "1g.10gb", 1, 1),
		partitionRequest("MIG-ccc", "1g.10gb", 2, 1),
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
// manager's partition pass will use — the pass reaches it by a type assertion, so a drifted
// signature would silently disable partition reporting rather than fail to build.
func TestDetectorServesPartitions(t *testing.T) {
	det := New(device.DetectorOptions{})
	assert.Implements(t, (*device.AcceleratorPartitionDetector)(nil), det)
	assert.Implements(t, (*io.Closer)(nil), det)

	closer, ok := det.(io.Closer)
	require.True(t, ok)
	require.NoError(t, closer.Close())
	require.NoError(t, closer.Close())
}

func TestUnreadAcceleratorPartitionsPropagatesReason(t *testing.T) {
	reqs := []device.AcceleratorPartitionRequest{
		partitionRequest("MIG-aaa", "1g.10gb", 0, 1),
	}
	for _, reason := range []device.AcceleratorProcessReason{
		device.AcceleratorProcessReasonDriverError,
		device.AcceleratorProcessReasonPermission,
		device.AcceleratorProcessReasonUnsupported,
	} {
		t.Run(string(reason), func(t *testing.T) {
			got := unreadAcceleratorPartitions(reqs, reason)
			require.Len(t, got, 1)
			assert.Equal(t, reason, got[0].MemoryReason)
			assert.Equal(t, reason, got[0].CoresReason)
		})
	}
}

func TestReadPartitionMemory(t *testing.T) {
	v2Sample := hgml.Memory_v2{Total: 10 << 30, Used: 4 << 30}
	v1Sample := hgml.Memory_v2{Total: 10 << 30, Used: 2 << 30}

	cases := []struct {
		name       string
		v2Mem      hgml.Memory_v2
		v2Ret      hgml.Return
		v1Mem      hgml.Memory_v2
		v1Ret      hgml.Return
		wantMem    hgml.Memory_v2
		wantReason device.AcceleratorProcessReason
	}{
		{
			name:       "v2 succeeds directly",
			v2Mem:      v2Sample,
			v2Ret:      hgml.SUCCESS,
			wantMem:    v2Sample,
			wantReason: device.AcceleratorProcessReasonNone,
		},
		{
			name:       "v2 unsupported falls back to v1 success",
			v2Ret:      hgml.ERROR_NOT_SUPPORTED,
			v1Mem:      v1Sample,
			v1Ret:      hgml.SUCCESS,
			wantMem:    v1Sample,
			wantReason: device.AcceleratorProcessReasonNone,
		},
		{
			name:       "v2 GPU_IS_LOST is preserved when v1 returns NOT_SUPPORTED",
			v2Ret:      hgml.ERROR_GPU_IS_LOST,
			v1Ret:      hgml.ERROR_NOT_SUPPORTED,
			wantReason: device.AcceleratorProcessReasonDriverError,
		},
		{
			name:       "v2 NO_PERMISSION is preserved when v1 returns FUNCTION_NOT_FOUND",
			v2Ret:      hgml.ERROR_NO_PERMISSION,
			v1Ret:      hgml.ERROR_FUNCTION_NOT_FOUND,
			wantReason: device.AcceleratorProcessReasonPermission,
		},
		{
			name:       "both unsupported reports unsupported",
			v2Ret:      hgml.ERROR_NOT_SUPPORTED,
			v1Ret:      hgml.ERROR_NOT_SUPPORTED,
			wantReason: device.AcceleratorProcessReasonUnsupported,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mem, reason := readPartitionMemory(
				func() (hgml.Memory_v2, hgml.Return) { return c.v2Mem, c.v2Ret },
				func() (hgml.Memory_v2, hgml.Return) { return c.v1Mem, c.v1Ret },
			)
			assert.Equal(t, c.wantReason, reason)
			assert.Equal(t, c.wantMem, mem)
		})
	}
}

func ptrTo[T any](v T) *T { return &v }
