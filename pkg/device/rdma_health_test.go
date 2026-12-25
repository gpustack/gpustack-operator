package device

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yaml "gopkg.in/yaml.v3"

	"gpustack.ai/gpustack/pkg/utils/json"
)

func u64Ptr(v uint64) *uint64 {
	return &v
}

func f64Ptr(v float64) *float64 {
	return &v
}

func i32Ptr(v int32) *int32 {
	return &v
}

func TestParseRDMAPortState(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		wantState string
		wantCode  uint32
	}{
		{name: "kernel active", raw: "4: ACTIVE", wantState: "ACTIVE", wantCode: RDMAPortStateActive},
		{name: "kernel down", raw: "1: DOWN", wantState: "DOWN", wantCode: RDMAPortStateDown},
		{name: "kernel init", raw: "2: INIT", wantState: "INIT", wantCode: RDMAPortStateInit},
		{name: "kernel armed", raw: "3: ARMED", wantState: "ARMED", wantCode: RDMAPortStateArmed},
		{name: "kernel active defer underscore", raw: "5: ACTIVE_DEFER", wantState: "ACTIVE_DEFER", wantCode: RDMAPortStateActiveDefer},
		{name: "kernel active defer space", raw: "5: ACTIVE DEFER", wantState: "ACTIVE_DEFER", wantCode: RDMAPortStateActiveDefer},
		{name: "kernel nop", raw: "0: NOP", wantState: "UNKNOWN", wantCode: RDMAPortStateUnknown},
		{name: "bare name uppercase", raw: "ACTIVE", wantState: "ACTIVE", wantCode: RDMAPortStateActive},
		{name: "bare name lowercase with spaces", raw: "  armed \n", wantState: "ARMED", wantCode: RDMAPortStateArmed},
		{name: "bare numeric code", raw: "4", wantState: "ACTIVE", wantCode: RDMAPortStateActive},
		{name: "bare numeric code down", raw: "1", wantState: "DOWN", wantCode: RDMAPortStateDown},
		{name: "bare numeric code armed", raw: "3", wantState: "ARMED", wantCode: RDMAPortStateArmed},
		{name: "bare numeric code active defer", raw: "5", wantState: "ACTIVE_DEFER", wantCode: RDMAPortStateActiveDefer},
		{name: "code with empty name", raw: "2:", wantState: "INIT", wantCode: RDMAPortStateInit},
		{name: "empty", raw: "", wantState: "UNKNOWN", wantCode: RDMAPortStateUnknown},
		{name: "out of range code", raw: "6", wantState: "UNKNOWN", wantCode: RDMAPortStateUnknown},
		{name: "negative", raw: "-1", wantState: "UNKNOWN", wantCode: RDMAPortStateUnknown},
		{name: "unknown text", raw: "BOGUS", wantState: "UNKNOWN", wantCode: RDMAPortStateUnknown},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotState, gotCode := ParseRDMAPortState(tc.raw)
			if gotState != tc.wantState || gotCode != tc.wantCode {
				t.Errorf("ParseRDMAPortState(%q) = (%q, %d), want (%q, %d)",
					tc.raw, gotState, gotCode, tc.wantState, tc.wantCode)
			}
		})
	}
}

func TestAllRDMACounterNames(t *testing.T) {
	want := []string{
		RDMACounterLinkDown,
		RDMACounterPCSSymbolErrors,
		RDMACounterFECCorrectedBits,
		RDMACounterFECCorrectedBlocks,
		RDMACounterFECUncorrectableBlocks,
		RDMACounterPortRcvErrors,
		RDMACounterPortXmitDiscards,
		RDMACounterExcessiveBufferOverrunErrors,
		RDMACounterNPCNPSent,
		RDMACounterRPCNPHandled,
		RDMACounterOutOfBuffer,
		RDMACounterRxBytes,
		RDMACounterTxBytes,
	}

	got := AllRDMACounterNames()
	require.Equal(t, want, got)
	require.Len(t, got, 13)

	// Mutating returned slice must not mutate subsequent calls.
	got[0] = "mutated"
	assert.Equal(t, RDMACounterLinkDown, AllRDMACounterNames()[0])
}

func TestRDMAPortCountersHelpers(t *testing.T) {
	allPopulated := RDMAPortCounters{
		Adapter:                      "mlx5_0",
		Port:                         1,
		LinkLayer:                    "Ethernet",
		State:                        "ACTIVE",
		StateCode:                    RDMAPortStateActive,
		LinkDown:                     u64Ptr(0),
		PCSSymbolErrors:              u64Ptr(1),
		FECCorrectedBits:             u64Ptr(2),
		FECCorrectedBlocks:           u64Ptr(3),
		FECUncorrectableBlocks:       u64Ptr(4),
		PortRcvErrors:                u64Ptr(5),
		PortXmitDiscards:             u64Ptr(6),
		ExcessiveBufferOverrunErrors: u64Ptr(7),
		NPCNPSent:                    u64Ptr(8),
		RPCNPHandled:                 u64Ptr(9),
		OutOfBuffer:                  u64Ptr(10),
		RxBytes:                      u64Ptr(11),
		TxBytes:                      u64Ptr(12),
	}

	for idx, name := range AllRDMACounterNames() {
		v, ok := allPopulated.CounterValue(name)
		require.True(t, ok, "counter %s should be present", name)
		require.NotNil(t, v)
		assert.Equal(t, uint64(idx), *v)
	}
	assert.Equal(t, AllRDMACounterNames(), allPopulated.ComputeSupportedCounters())

	// Unknown counter name returns (nil, false).
	v, ok := allPopulated.CounterValue("nonexistent_counter")
	assert.False(t, ok)
	assert.Nil(t, v)

	// Partial counters: measured zero is preserved, nil is omitted and never substituted with 0.
	partial := RDMAPortCounters{
		Adapter:          "hrn5_0",
		Port:             1,
		LinkDown:         u64Ptr(0),
		FECCorrectedBits: u64Ptr(100),
		RxBytes:          u64Ptr(4096),
	}
	assert.Equal(t, []string{
		RDMACounterLinkDown,
		RDMACounterFECCorrectedBits,
		RDMACounterRxBytes,
	}, partial.ComputeSupportedCounters())

	zeroVal, ok := partial.CounterValue(RDMACounterLinkDown)
	require.True(t, ok)
	require.NotNil(t, zeroVal)
	assert.Equal(t, uint64(0), *zeroVal)

	nilBlocks, ok := partial.CounterValue(RDMACounterFECCorrectedBlocks)
	assert.False(t, ok)
	assert.Nil(t, nilBlocks)

	// All nil produces empty supported list.
	empty := RDMAPortCounters{Adapter: "mlx5_1", Port: 1}
	assert.Empty(t, empty.ComputeSupportedCounters())
}

func TestRDMAHealthSerialization(t *testing.T) {
	snap := RDMAPortHealthSnapshot{
		Timestamp: time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC),
		Ports: []RDMAPortInfo{
			{
				Adapter:           "mlx5_0",
				Port:              1,
				Bus:               RDMABusPCI,
				AllocationUnit:    "0000:07:00.0",
				LinkLayer:         "Ethernet",
				State:             "ACTIVE",
				StateCode:         RDMAPortStateActive,
				PhysState:         "LinkUp",
				RateGbps:          f64Ptr(400),
				Netdev:            "eth0",
				PCIBDF:            "0000:07:00.0",
				NUMANode:          i32Ptr(0),
				SupportedCounters: []string{RDMACounterLinkDown, RDMACounterFECCorrectedBits},
			},
			{
				Adapter:        "hrn5_0",
				Port:           1,
				Bus:            RDMABusUB,
				AllocationUnit: "00015",
				LinkLayer:      "Ethernet",
				State:          "UNKNOWN",
				StateCode:      RDMAPortStateUnknown,
			},
		},
		Counters: []RDMAPortCounters{
			{
				Adapter:                "mlx5_0",
				Port:                   1,
				LinkLayer:              "Ethernet",
				State:                  "ACTIVE",
				StateCode:              RDMAPortStateActive,
				LinkDown:               u64Ptr(0),
				FECCorrectedBits:       u64Ptr(50),
				FECUncorrectableBlocks: nil,
				SupportedCounters:      []string{RDMACounterLinkDown, RDMACounterFECCorrectedBits},
			},
		},
	}

	rawJSON, err := json.Marshal(snap)
	require.NoError(t, err)
	var gotJSON map[string]any
	require.NoError(t, json.Unmarshal(rawJSON, &gotJSON))

	rawYAML, err := yaml.Marshal(snap)
	require.NoError(t, err)
	var gotYAML map[string]any
	require.NoError(t, yaml.Unmarshal(rawYAML, &gotYAML))

	for _, doc := range []map[string]any{gotJSON, gotYAML} {
		ports := doc["ports"].([]any)
		require.Len(t, ports, 2)

		p0 := ports[0].(map[string]any)
		assert.Equal(t, "0000:07:00.0", p0["pciBdf"])
		assert.EqualValues(t, 0, p0["numaNode"])
		assert.EqualValues(t, 400, p0["rateGbps"])
		assert.EqualValues(t, RDMAPortStateActive, p0["stateCode"])

		p1 := ports[1].(map[string]any)
		assert.Equal(t, "ub", p1["bus"])
		assert.Equal(t, "00015", p1["allocationUnit"])
		assert.NotContains(t, p1, "pciBdf")
		assert.NotContains(t, p1, "numaNode")
		assert.EqualValues(t, 0, p1["stateCode"])

		counters := doc["counters"].([]any)
		require.Len(t, counters, 1)
		c0 := counters[0].(map[string]any)
		assert.EqualValues(t, 0, c0["linkDown"])
		assert.EqualValues(t, 50, c0["fecCorrectedBits"])
		assert.NotContains(t, c0, "fecCorrectedBlocks")
		assert.NotContains(t, c0, "fecUncorrectableBlocks")
	}
}
