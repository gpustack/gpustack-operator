package device

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// RDMABusType identifies the underlying hardware bus of a physical RDMA adapter.
type RDMABusType string

const (
	// RDMABusPCI marks a PCIe-attached RDMA adapter.
	RDMABusPCI RDMABusType = "pci"
	// RDMABusUB marks an Ascend UB-bus Host RoCE adapter (such as hrn5_*).
	RDMABusUB RDMABusType = "ub"
	// RDMABusUnknown marks an adapter whose bus type could not be determined.
	RDMABusUnknown RDMABusType = "unknown"
)

const (
	// RDMAPortStateUnknown indicates an unknown or unmapped RDMA port state.
	RDMAPortStateUnknown uint32 = 0
	// RDMAPortStateDown indicates the port link is down.
	RDMAPortStateDown uint32 = 1
	// RDMAPortStateInit indicates the port is initializing.
	RDMAPortStateInit uint32 = 2
	// RDMAPortStateArmed indicates the port is armed and awaiting activation.
	RDMAPortStateArmed uint32 = 3
	// RDMAPortStateActive indicates the port is active and passing traffic.
	RDMAPortStateActive uint32 = 4
	// RDMAPortStateActiveDefer indicates the port is in ACTIVE_DEFER state.
	RDMAPortStateActiveDefer uint32 = 5
)

const (
	// RDMACounterLinkDown is the canonical counter name for physical link-down transitions.
	RDMACounterLinkDown = "link_down"
	// RDMACounterPCSSymbolErrors is the canonical counter name for PCS/PHY symbol errors.
	RDMACounterPCSSymbolErrors = "pcs_symbol_errors"
	// RDMACounterFECCorrectedBits is the canonical counter name for FEC corrected bits.
	RDMACounterFECCorrectedBits = "fec_corrected_bits"
	// RDMACounterFECCorrectedBlocks is the canonical counter name for FEC corrected blocks.
	RDMACounterFECCorrectedBlocks = "fec_corrected_blocks"
	// RDMACounterFECUncorrectableBlocks is the canonical counter name for uncorrectable FEC blocks.
	RDMACounterFECUncorrectableBlocks = "fec_uncorrectable_blocks"
	// RDMACounterPortRcvErrors is the canonical counter name for RDMA port receive errors.
	RDMACounterPortRcvErrors = "port_rcv_errors"
	// RDMACounterPortXmitDiscards is the canonical counter name for RDMA port transmit discards.
	RDMACounterPortXmitDiscards = "port_xmit_discards"
	// RDMACounterExcessiveBufferOverrunErrors is the canonical counter name for excessive buffer overrun errors.
	RDMACounterExcessiveBufferOverrunErrors = "excessive_buffer_overrun_errors"
	// RDMACounterNPCNPSent is the canonical counter name for RoCE notification point CNPs sent.
	RDMACounterNPCNPSent = "np_cnp_sent"
	// RDMACounterRPCNPHandled is the canonical counter name for RoCE reaction point CNPs handled.
	RDMACounterRPCNPHandled = "rp_cnp_handled"
	// RDMACounterOutOfBuffer is the canonical counter name for RDMA out-of-buffer drops.
	RDMACounterOutOfBuffer = "out_of_buffer"
	// RDMACounterRxBytes is the canonical counter name for received bytes.
	RDMACounterRxBytes = "rx_bytes"
	// RDMACounterTxBytes is the canonical counter name for transmitted bytes.
	RDMACounterTxBytes = "tx_bytes"
)

var allRDMACounterNames = []string{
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

// AllRDMACounterNames returns all 13 canonical RDMA counter names in deterministic order.
func AllRDMACounterNames() []string {
	return slices.Clone(allRDMACounterNames)
}

// ParseRDMAPortState parses kernel sysfs RDMA port state strings (such as "4: ACTIVE", "1: DOWN",
// "ACTIVE", or "4") into a canonical uppercase state name and numeric code in [0, 5].
func ParseRDMAPortState(raw string) (state string, code uint32) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "UNKNOWN", RDMAPortStateUnknown
	}

	if left, right, hasColon := strings.Cut(trimmed, ":"); hasColon {
		if st, cd, ok := parseRDMAPortStateName(right); ok {
			return st, cd
		}
		if st, cd, ok := parseRDMAPortStateCode(left); ok {
			return st, cd
		}
		return "UNKNOWN", RDMAPortStateUnknown
	}

	if st, cd, ok := parseRDMAPortStateName(trimmed); ok {
		return st, cd
	}
	if st, cd, ok := parseRDMAPortStateCode(trimmed); ok {
		return st, cd
	}
	return "UNKNOWN", RDMAPortStateUnknown
}

func parseRDMAPortStateName(raw string) (string, uint32, bool) {
	norm := strings.ToUpper(strings.TrimSpace(raw))
	norm = strings.ReplaceAll(norm, " ", "_")
	switch norm {
	case "DOWN":
		return "DOWN", RDMAPortStateDown, true
	case "INIT":
		return "INIT", RDMAPortStateInit, true
	case "ARMED":
		return "ARMED", RDMAPortStateArmed, true
	case "ACTIVE":
		return "ACTIVE", RDMAPortStateActive, true
	case "ACTIVE_DEFER":
		return "ACTIVE_DEFER", RDMAPortStateActiveDefer, true
	default:
		return "", RDMAPortStateUnknown, false
	}
}

func parseRDMAPortStateCode(raw string) (string, uint32, bool) {
	n, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 32)
	if err != nil {
		return "", RDMAPortStateUnknown, false
	}
	switch uint32(n) {
	case RDMAPortStateDown:
		return "DOWN", RDMAPortStateDown, true
	case RDMAPortStateInit:
		return "INIT", RDMAPortStateInit, true
	case RDMAPortStateArmed:
		return "ARMED", RDMAPortStateArmed, true
	case RDMAPortStateActive:
		return "ACTIVE", RDMAPortStateActive, true
	case RDMAPortStateActiveDefer:
		return "ACTIVE_DEFER", RDMAPortStateActiveDefer, true
	default:
		return "", RDMAPortStateUnknown, false
	}
}

// RDMAPortInfo describes the static and operational metadata of one physical Linux RDMA port.
type RDMAPortInfo struct {
	Adapter           string      `json:"adapter" yaml:"adapter"`
	Port              uint32      `json:"port" yaml:"port"`
	Bus               RDMABusType `json:"bus" yaml:"bus"`
	AllocationUnit    string      `json:"allocationUnit,omitempty" yaml:"allocationUnit,omitempty"`
	LinkLayer         string      `json:"linkLayer,omitempty" yaml:"linkLayer,omitempty"`
	State             string      `json:"state,omitempty" yaml:"state,omitempty"`
	StateCode         uint32      `json:"stateCode" yaml:"stateCode"`
	PhysState         string      `json:"physState,omitempty" yaml:"physState,omitempty"`
	RateGbps          *float64    `json:"rateGbps,omitempty" yaml:"rateGbps,omitempty"`
	Netdev            string      `json:"netdev,omitempty" yaml:"netdev,omitempty"`
	PCIBDF            string      `json:"pciBdf,omitempty" yaml:"pciBdf,omitempty"`
	NUMANode          *int32      `json:"numaNode,omitempty" yaml:"numaNode,omitempty"`
	SupportedCounters []string    `json:"supportedCounters,omitempty" yaml:"supportedCounters,omitempty"`
}

// RDMAPortCounters holds the 13 canonical nullable counters for one physical Linux RDMA port.
// Unsupported, unreadable, or sentinel counter readings remain nil and are never substituted with 0.
type RDMAPortCounters struct {
	Adapter                      string   `json:"adapter" yaml:"adapter"`
	Port                         uint32   `json:"port" yaml:"port"`
	LinkLayer                    string   `json:"linkLayer,omitempty" yaml:"linkLayer,omitempty"`
	State                        string   `json:"state,omitempty" yaml:"state,omitempty"`
	StateCode                    uint32   `json:"stateCode" yaml:"stateCode"`
	LinkDown                     *uint64  `json:"linkDown,omitempty" yaml:"linkDown,omitempty"`
	PCSSymbolErrors              *uint64  `json:"pcsSymbolErrors,omitempty" yaml:"pcsSymbolErrors,omitempty"`
	FECCorrectedBits             *uint64  `json:"fecCorrectedBits,omitempty" yaml:"fecCorrectedBits,omitempty"`
	FECCorrectedBlocks           *uint64  `json:"fecCorrectedBlocks,omitempty" yaml:"fecCorrectedBlocks,omitempty"`
	FECUncorrectableBlocks       *uint64  `json:"fecUncorrectableBlocks,omitempty" yaml:"fecUncorrectableBlocks,omitempty"`
	PortRcvErrors                *uint64  `json:"portRcvErrors,omitempty" yaml:"portRcvErrors,omitempty"`
	PortXmitDiscards             *uint64  `json:"portXmitDiscards,omitempty" yaml:"portXmitDiscards,omitempty"`
	ExcessiveBufferOverrunErrors *uint64  `json:"excessiveBufferOverrunErrors,omitempty" yaml:"excessiveBufferOverrunErrors,omitempty"`
	NPCNPSent                    *uint64  `json:"npCnpSent,omitempty" yaml:"npCnpSent,omitempty"`
	RPCNPHandled                 *uint64  `json:"rpCnpHandled,omitempty" yaml:"rpCnpHandled,omitempty"`
	OutOfBuffer                  *uint64  `json:"outOfBuffer,omitempty" yaml:"outOfBuffer,omitempty"`
	RxBytes                      *uint64  `json:"rxBytes,omitempty" yaml:"rxBytes,omitempty"`
	TxBytes                      *uint64  `json:"txBytes,omitempty" yaml:"txBytes,omitempty"`
	SupportedCounters            []string `json:"supportedCounters,omitempty" yaml:"supportedCounters,omitempty"`
}

// CounterValue returns the counter pointer for canonical counter name and reports whether that
// counter is present (non-nil). Unknown names and unsupported (nil) counters both return
// (nil, false); nil is never substituted with 0.
func (c RDMAPortCounters) CounterValue(name string) (*uint64, bool) {
	var ptr *uint64
	switch name {
	case RDMACounterLinkDown:
		ptr = c.LinkDown
	case RDMACounterPCSSymbolErrors:
		ptr = c.PCSSymbolErrors
	case RDMACounterFECCorrectedBits:
		ptr = c.FECCorrectedBits
	case RDMACounterFECCorrectedBlocks:
		ptr = c.FECCorrectedBlocks
	case RDMACounterFECUncorrectableBlocks:
		ptr = c.FECUncorrectableBlocks
	case RDMACounterPortRcvErrors:
		ptr = c.PortRcvErrors
	case RDMACounterPortXmitDiscards:
		ptr = c.PortXmitDiscards
	case RDMACounterExcessiveBufferOverrunErrors:
		ptr = c.ExcessiveBufferOverrunErrors
	case RDMACounterNPCNPSent:
		ptr = c.NPCNPSent
	case RDMACounterRPCNPHandled:
		ptr = c.RPCNPHandled
	case RDMACounterOutOfBuffer:
		ptr = c.OutOfBuffer
	case RDMACounterRxBytes:
		ptr = c.RxBytes
	case RDMACounterTxBytes:
		ptr = c.TxBytes
	default:
		return nil, false
	}
	if ptr == nil {
		return nil, false
	}
	return ptr, true
}

// ComputeSupportedCounters returns the canonical names of all non-nil counters on c in
// deterministic order.
func (c RDMAPortCounters) ComputeSupportedCounters() []string {
	var supported []string
	for _, name := range allRDMACounterNames {
		if _, ok := c.CounterValue(name); ok {
			supported = append(supported, name)
		}
	}
	return supported
}

// RDMAPortHealthSnapshot captures one point-in-time read of physical RDMA port metadata and
// link-health counters on a node.
type RDMAPortHealthSnapshot struct {
	Timestamp time.Time          `json:"timestamp" yaml:"timestamp"`
	Ports     []RDMAPortInfo     `json:"ports,omitempty" yaml:"ports,omitempty"`
	Counters  []RDMAPortCounters `json:"counters,omitempty" yaml:"counters,omitempty"`
}
