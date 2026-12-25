package device

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const pciSysfsAttrMaxBytes = 64 << 10

type pciDevicePathInfo struct {
	rootComplex string
	bridges     []string
	numaNode    int
	hasNUMA     bool
}

// GetPCIDeviceDistanceAt computes the PCIe topology distance between two PCI BDFs by inspecting
// symlink-confined sysfs paths under sysfsRoot.
//
// It returns TopologyDistanceSelf for identical valid BDFs, TopologyDistancePIX when the pair
// shares an identical non-empty bridge chain under one root complex, TopologyDistancePXB when the
// pair shares a root complex and at least one ancestor bridge, TopologyDistancePHB when the pair
// shares a root complex with no shared bridge, TopologyDistanceNode when devices under different
// root complexes share a valid non-negative numa_node, TopologyDistanceSys when devices under
// different root complexes sit on different or unknown NUMA nodes, and TopologyDistanceUnknown for
// invalid or unresolvable BDFs.
func GetPCIDeviceDistanceAt(sysfsRoot, bdfA, bdfB string) TopologyDistance {
	canonA, okA := NormalizePCIBDF(bdfA)
	canonB, okB := NormalizePCIBDF(bdfB)
	if !okA || !okB {
		return TopologyDistanceUnknown
	}
	if canonA == canonB {
		return TopologyDistanceSelf
	}
	if sysfsRoot == "" {
		return TopologyDistanceUnknown
	}

	realRoot, err := filepath.EvalSymlinks(sysfsRoot)
	if err != nil {
		return TopologyDistanceUnknown
	}

	infoA, ok := resolvePCIDevicePathInfo(realRoot, canonA)
	if !ok {
		return TopologyDistanceUnknown
	}
	infoB, ok := resolvePCIDevicePathInfo(realRoot, canonB)
	if !ok {
		return TopologyDistanceUnknown
	}

	return comparePCIDevicePathInfo(infoA, infoB)
}

// ComputeGPUNICDistancesAt computes the len(gpuBDFs) x len(nicBDFs) PCIe topology distance matrix
// under sysfsRoot, caching per-BDF sysfs lookups across the call.
func ComputeGPUNICDistancesAt(sysfsRoot string, gpuBDFs, nicBDFs []string) [][]TopologyDistance {
	if len(gpuBDFs) == 0 {
		return nil
	}

	var realRoot string
	if sysfsRoot != "" {
		if resolved, err := filepath.EvalSymlinks(sysfsRoot); err == nil {
			realRoot = resolved
		}
	}

	cache := make(map[string]*pciDevicePathInfo, len(gpuBDFs)+len(nicBDFs))
	lookup := func(canonBDF string) *pciDevicePathInfo {
		if info, seen := cache[canonBDF]; seen {
			return info
		}
		if realRoot == "" {
			cache[canonBDF] = nil
			return nil
		}
		info, ok := resolvePCIDevicePathInfo(realRoot, canonBDF)
		if !ok {
			cache[canonBDF] = nil
			return nil
		}
		cache[canonBDF] = info
		return info
	}

	out := make([][]TopologyDistance, len(gpuBDFs))
	for i, gpuBDF := range gpuBDFs {
		row := make([]TopologyDistance, len(nicBDFs))
		canonGPU, okGPU := NormalizePCIBDF(gpuBDF)
		for j, nicBDF := range nicBDFs {
			canonNIC, okNIC := NormalizePCIBDF(nicBDF)
			if !okGPU || !okNIC {
				row[j] = TopologyDistanceUnknown
				continue
			}
			if canonGPU == canonNIC {
				row[j] = TopologyDistanceSelf
				continue
			}
			infoGPU := lookup(canonGPU)
			infoNIC := lookup(canonNIC)
			if infoGPU == nil || infoNIC == nil {
				row[j] = TopologyDistanceUnknown
				continue
			}
			row[j] = comparePCIDevicePathInfo(infoGPU, infoNIC)
		}
		out[i] = row
	}
	return out
}

func resolvePCIDevicePathInfo(realRoot, canonBDF string) (*pciDevicePathInfo, bool) {
	devLink := filepath.Join(realRoot, "bus", "pci", "devices", canonBDF)
	resolved, err := filepath.EvalSymlinks(devLink)
	if err != nil || !isWithinSysfsRoot(realRoot, resolved) {
		return nil, false
	}

	rel, err := filepath.Rel(realRoot, resolved)
	if err != nil {
		return nil, false
	}
	parts := strings.Split(rel, string(os.PathSeparator))
	if len(parts) < 2 {
		return nil, false
	}

	var rootComplex string
	var bridges []string
	for i := len(parts) - 2; i >= 0; i-- {
		seg := parts[i]
		if strings.Count(seg, ":") == 2 {
			if bdf, ok := NormalizePCIBDF(seg); ok {
				bridges = append(bridges, bdf)
				continue
			}
		}
		if strings.HasPrefix(seg, "pci") && strings.Count(seg, ":") == 1 {
			rootComplex = strings.ToLower(seg)
			break
		}
		break
	}
	if rootComplex == "" {
		return nil, false
	}
	slices.Reverse(bridges)

	info := &pciDevicePathInfo{
		rootComplex: rootComplex,
		bridges:     bridges,
	}
	if numaRaw, ok := readConfinedSysfsAttr(realRoot, filepath.Join(resolved, "numa_node")); ok {
		if n, parseErr := strconv.Atoi(numaRaw); parseErr == nil && n >= 0 {
			info.numaNode = n
			info.hasNUMA = true
		}
	}
	return info, true
}

func comparePCIDevicePathInfo(a, b *pciDevicePathInfo) TopologyDistance {
	if a.rootComplex == b.rootComplex {
		if len(a.bridges) > 0 && slices.Equal(a.bridges, b.bridges) {
			return TopologyDistancePIX
		}
		for _, br := range a.bridges {
			if slices.Contains(b.bridges, br) {
				return TopologyDistancePXB
			}
		}
		return TopologyDistancePHB
	}
	if a.hasNUMA && b.hasNUMA && a.numaNode == b.numaNode {
		return TopologyDistanceNode
	}
	return TopologyDistanceSys
}

// MapPCIeHopsToDistance maps a driver-reported PCIe hop count and optional NUMA
// node affinities to a TopologyDistance when sysfs PCI bridge walking is unavailable.
func MapPCIeHopsToDistance(hops uint64, numaA, numaB string) TopologyDistance {
	if numaA != "" && numaB != "" && numaA != numaB {
		return TopologyDistanceSys
	}
	switch hops {
	case 1:
		return TopologyDistancePIX
	case 2:
		return TopologyDistancePXB
	case 3:
		return TopologyDistancePHB
	default:
		if hops > 3 {
			if numaA != "" && numaB != "" && numaA == numaB {
				return TopologyDistanceNode
			}
			return TopologyDistanceSys
		}
		return TopologyDistanceUnknown
	}
}

func isWithinSysfsRoot(realRoot, candidate string) bool {
	return candidate == realRoot || strings.HasPrefix(candidate, realRoot+string(os.PathSeparator))
}

func readConfinedSysfsAttr(realRoot, path string) (string, bool) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || !isWithinSysfsRoot(realRoot, resolved) {
		return "", false
	}
	f, err := os.Open(resolved)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()

	buf, err := io.ReadAll(io.LimitReader(f, pciSysfsAttrMaxBytes+1))
	if err != nil || len(buf) > pciSysfsAttrMaxBytes {
		return "", false
	}
	return strings.TrimSpace(string(buf)), true
}
