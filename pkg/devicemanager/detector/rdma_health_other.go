//go:build !linux

package detector

import "gpustack.ai/gpustack/pkg/device"

// DetectRDMAPortHealth returns an empty snapshot off Linux where host sysfs RDMA counters are
// unavailable.
func DetectRDMAPortHealth() (device.RDMAPortHealthSnapshot, error) {
	return device.RDMAPortHealthSnapshot{}, nil
}

// DetectRDMAPortInfo returns no RDMA ports off Linux where host sysfs is unavailable.
func DetectRDMAPortInfo() ([]device.RDMAPortInfo, error) {
	return nil, nil
}
