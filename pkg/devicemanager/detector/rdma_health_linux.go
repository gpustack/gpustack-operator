//go:build linux

package detector

import "gpustack.ai/gpustack/pkg/device"

// DetectRDMAPortHealth reads physical RDMA port metadata and all 13 canonical link-health counters
// from the host sysfs tree and Generic Netlink ethtool interface.
func DetectRDMAPortHealth() (device.RDMAPortHealthSnapshot, error) {
	return readRDMAPortHealth(sysfsRoot, true, queryEthtoolLinkStats)
}

// DetectRDMAPortInfo reads physical RDMA port metadata from the host sysfs tree without reading
// counters or opening Generic Netlink sockets.
func DetectRDMAPortInfo() ([]device.RDMAPortInfo, error) {
	return ReadRDMAPortInfo(sysfsRoot)
}
