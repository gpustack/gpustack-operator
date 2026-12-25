//go:build linux

package device

const defaultPCISysfsRoot = "/sys"

// GetPCIDeviceDistance computes the PCIe topology distance between two PCI BDFs using /sys.
func GetPCIDeviceDistance(bdfA, bdfB string) TopologyDistance {
	return GetPCIDeviceDistanceAt(defaultPCISysfsRoot, bdfA, bdfB)
}

// ComputeGPUNICDistances computes the PCIe topology distance matrix between gpuBDFs and nicBDFs
// using /sys.
func ComputeGPUNICDistances(gpuBDFs, nicBDFs []string) [][]TopologyDistance {
	return ComputeGPUNICDistancesAt(defaultPCISysfsRoot, gpuBDFs, nicBDFs)
}
