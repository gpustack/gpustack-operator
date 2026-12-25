//go:build !linux

package device

// GetPCIDeviceDistance returns TopologyDistanceSelf for identical valid BDFs and
// TopologyDistanceUnknown otherwise on non-Linux hosts where /sys is unavailable.
func GetPCIDeviceDistance(bdfA, bdfB string) TopologyDistance {
	canonA, okA := NormalizePCIBDF(bdfA)
	canonB, okB := NormalizePCIBDF(bdfB)
	if !okA || !okB {
		return TopologyDistanceUnknown
	}
	if canonA == canonB {
		return TopologyDistanceSelf
	}
	return TopologyDistanceUnknown
}

// ComputeGPUNICDistances computes the PCIe topology distance matrix on non-Linux hosts where /sys
// is unavailable.
func ComputeGPUNICDistances(gpuBDFs, nicBDFs []string) [][]TopologyDistance {
	if len(gpuBDFs) == 0 {
		return nil
	}
	out := make([][]TopologyDistance, len(gpuBDFs))
	for i, gpuBDF := range gpuBDFs {
		row := make([]TopologyDistance, len(nicBDFs))
		for j, nicBDF := range nicBDFs {
			row[j] = GetPCIDeviceDistance(gpuBDF, nicBDF)
		}
		out[i] = row
	}
	return out
}
