package device

import (
	"strconv"
	"strings"
)

// DeviceTopologyEntry holds raw per-device metadata reported by a vendor topology detector.
type DeviceTopologyEntry struct {
	Index            uint32  `json:"index" yaml:"index"`
	BDF              string  `json:"bdf,omitempty" yaml:"bdf,omitempty"`
	UUID             string  `json:"uuid,omitempty" yaml:"uuid,omitempty"`
	ParentUUID       string  `json:"parentUuid,omitempty" yaml:"parentUuid,omitempty"`
	Name             string  `json:"name,omitempty" yaml:"name,omitempty"`
	CPUAffinity      string  `json:"cpuAffinity,omitempty" yaml:"cpuAffinity,omitempty"`
	NUMAAffinity     string  `json:"numaAffinity,omitempty" yaml:"numaAffinity,omitempty"`
	LinksCount       *uint32 `json:"linksCount,omitempty" yaml:"linksCount,omitempty"`
	LinksActiveCount *uint32 `json:"linksActiveCount,omitempty" yaml:"linksActiveCount,omitempty"`
	Degraded         bool    `json:"degraded,omitempty" yaml:"degraded,omitempty"`
}

// DeviceTopologyMatrix holds the raw pairwise interconnect topology produced by a single vendor
// detector before normalization.
type DeviceTopologyMatrix struct {
	Manufacturer       string
	Devices            []DeviceTopologyEntry
	Distances          [][]TopologyDistance
	PeerLinkCounts     map[[2]int]uint32
	PairFastLinkLabels map[[2]int]string
}

// NormalizedTopologyDevice holds normalized per-device identity and interconnect health metadata.
type NormalizedTopologyDevice struct {
	Index            uint32  `json:"index" yaml:"index"`
	BDF              string  `json:"bdf,omitempty" yaml:"bdf,omitempty"`
	UUID             string  `json:"uuid,omitempty" yaml:"uuid,omitempty"`
	ParentUUID       string  `json:"parentUuid,omitempty" yaml:"parentUuid,omitempty"`
	Name             string  `json:"name,omitempty" yaml:"name,omitempty"`
	CPUAffinity      string  `json:"cpuAffinity,omitempty" yaml:"cpuAffinity,omitempty"`
	NUMAAffinity     string  `json:"numaAffinity,omitempty" yaml:"numaAffinity,omitempty"`
	LinksCount       *uint32 `json:"linksCount,omitempty" yaml:"linksCount,omitempty"`
	LinksActiveCount *uint32 `json:"linksActiveCount,omitempty" yaml:"linksActiveCount,omitempty"`
	Degraded         bool    `json:"degraded,omitempty" yaml:"degraded,omitempty"`
}

// NormalizedTopology is the symmetric, validated single-node interconnect topology for one
// manufacturer. All matrix axes and pair indices use 0-based positions into Devices.
type NormalizedTopology struct {
	Manufacturer  string                     `json:"manufacturer" yaml:"manufacturer"`
	Devices       []NormalizedTopologyDevice `json:"devices" yaml:"devices"`
	Distances     [][]TopologyDistance       `json:"distances" yaml:"distances"`
	Tiers         [][]TopologyTier           `json:"tiers" yaml:"tiers"`
	Labels        [][]string                 `json:"labels" yaml:"labels"`
	CrossCPUPairs [][2]int                   `json:"crossCpuPairs,omitempty" yaml:"crossCpuPairs,omitempty"`
	DegradedPairs [][2]int                   `json:"degradedPairs,omitempty" yaml:"degradedPairs,omitempty"`
}

// AcceleratorRDMAAffinity records the locality between one normalized accelerator and one RDMA
// physical port, keyed by stable (Adapter, Port) identity rather than positional NIC index.
type AcceleratorRDMAAffinity struct {
	DevicePosition int              `json:"devicePosition" yaml:"devicePosition"`
	DeviceIndex    uint32           `json:"deviceIndex" yaml:"deviceIndex"`
	Adapter        string           `json:"adapter" yaml:"adapter"`
	Port           uint32           `json:"port" yaml:"port"`
	Distance       TopologyDistance `json:"distance" yaml:"distance"`
	Tier           TopologyTier     `json:"tier" yaml:"tier"`
	Label          string           `json:"label" yaml:"label"`
}

// FormatFastLinkLabel formats the display label for a TopologyDistanceLink edge using an optional
// per-pair override, peer active lane count, and manufacturer name.
func FormatFastLinkLabel(manufacturer string, peerLinks uint32, override string) string {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		return trimmed
	}
	switch strings.ToLower(strings.TrimSpace(manufacturer)) {
	case "nvidia":
		if peerLinks > 0 {
			return "NV" + strconv.FormatUint(uint64(peerLinks), 10)
		}
		return "NVLink"
	case "ascend":
		return "HCCS"
	case "amd", "hygon":
		return "XGMI"
	case "metax":
		return "MetaXLink"
	case "mthreads":
		return "MTLink"
	case "thead":
		return "ICNLink"
	case "cambricon":
		return "MLULink"
	default:
		return TopologyDistanceLink.String()
	}
}

// NormalizeTopology normalizes a raw vendor topology matrix into a symmetric, validated
// NormalizedTopology with canonical BDFs, coarse tiers, formatted labels, cross-CPU pairs, and
// degraded interconnect pairs.
func NormalizeTopology(raw DeviceTopologyMatrix) NormalizedTopology {
	n := len(raw.Devices)
	out := NormalizedTopology{
		Manufacturer: strings.TrimSpace(raw.Manufacturer),
		Devices:      make([]NormalizedTopologyDevice, n),
		Distances:    make([][]TopologyDistance, n),
		Tiers:        make([][]TopologyTier, n),
		Labels:       make([][]string, n),
	}
	if n == 0 {
		return out
	}

	for i, entry := range raw.Devices {
		var bdf string
		if canon, ok := NormalizePCIBDF(entry.BDF); ok {
			bdf = canon
		}
		linksCount := cloneUint32Ptr(entry.LinksCount)
		linksActive := cloneUint32Ptr(entry.LinksActiveCount)
		degraded := entry.Degraded ||
			(linksCount != nil && linksActive != nil && *linksCount > 0 && *linksActive < *linksCount)

		out.Devices[i] = NormalizedTopologyDevice{
			Index:            entry.Index,
			BDF:              bdf,
			UUID:             strings.TrimSpace(entry.UUID),
			ParentUUID:       strings.TrimSpace(entry.ParentUUID),
			Name:             strings.TrimSpace(entry.Name),
			CPUAffinity:      strings.TrimSpace(entry.CPUAffinity),
			NUMAAffinity:     strings.TrimSpace(entry.NUMAAffinity),
			LinksCount:       linksCount,
			LinksActiveCount: linksActive,
			Degraded:         degraded,
		}
		out.Distances[i] = make([]TopologyDistance, n)
		out.Tiers[i] = make([]TopologyTier, n)
		out.Labels[i] = make([]string, n)
	}

	for i := 0; i < n; i++ {
		out.Distances[i][i] = TopologyDistanceSelf
		out.Tiers[i][i] = TopologyTierSelf
		out.Labels[i][i] = TopologyDistanceSelf.String()

		for j := i + 1; j < n; j++ {
			eff := resolveEffectivePairDistance(raw.Distances, out.Devices[i], out.Devices[j], i, j)
			tier := DistanceToTopologyTier(eff)
			label := formatPairLabel(raw, eff, i, j)

			out.Distances[i][j] = eff
			out.Distances[j][i] = eff
			out.Tiers[i][j] = tier
			out.Tiers[j][i] = tier
			out.Labels[i][j] = label
			out.Labels[j][i] = label

			if eff == TopologyDistanceNode || eff == TopologyDistanceSys {
				out.CrossCPUPairs = append(out.CrossCPUPairs, [2]int{i, j})
			}
			if isPairDegraded(out.Devices[i], out.Devices[j], eff) {
				out.DegradedPairs = append(out.DegradedPairs, [2]int{i, j})
			}
		}
	}

	return out
}

func resolveEffectivePairDistance(
	matrix [][]TopologyDistance,
	devA, devB NormalizedTopologyDevice,
	i, j int,
) TopologyDistance {
	sameCard := (devA.BDF != "" && devA.BDF == devB.BDF) ||
		(devA.ParentUUID != "" && devA.ParentUUID == devB.ParentUUID)

	dIJ := normalizeRawOffDiagDistance(readMatrixDistance(matrix, i, j))
	dJI := normalizeRawOffDiagDistance(readMatrixDistance(matrix, j, i))

	switch {
	case dIJ != TopologyDistanceUnknown && dJI != TopologyDistanceUnknown:
		return min(dIJ, dJI)
	case dIJ != TopologyDistanceUnknown:
		return dIJ
	case dJI != TopologyDistanceUnknown:
		return dJI
	case sameCard:
		return TopologyDistanceSelf
	default:
		return TopologyDistanceUnknown
	}
}

func readMatrixDistance(matrix [][]TopologyDistance, r, c int) TopologyDistance {
	if r < len(matrix) && c < len(matrix[r]) {
		return matrix[r][c]
	}
	return TopologyDistanceSelf
}

func normalizeRawOffDiagDistance(d TopologyDistance) TopologyDistance {
	switch d {
	case TopologyDistanceLink,
		TopologyDistancePIX,
		TopologyDistancePXB,
		TopologyDistancePHB,
		TopologyDistanceNode,
		TopologyDistanceSys:
		return d
	default:
		return TopologyDistanceUnknown
	}
}

func formatPairLabel(raw DeviceTopologyMatrix, eff TopologyDistance, i, j int) string {
	if eff != TopologyDistanceLink {
		return eff.String()
	}
	override := strings.TrimSpace(raw.PairFastLinkLabels[[2]int{i, j}])
	if override == "" {
		override = strings.TrimSpace(raw.PairFastLinkLabels[[2]int{j, i}])
	}
	peerLinks := max(raw.PeerLinkCounts[[2]int{i, j}], raw.PeerLinkCounts[[2]int{j, i}])
	return FormatFastLinkLabel(raw.Manufacturer, peerLinks, override)
}

func isPairDegraded(devA, devB NormalizedTopologyDevice, eff TopologyDistance) bool {
	if eff == TopologyDistanceSelf {
		return false
	}
	if !devA.Degraded && !devB.Degraded {
		return false
	}
	if eff == TopologyDistanceLink {
		return true
	}
	bothHaveLinks := devA.LinksCount != nil && *devA.LinksCount > 0 &&
		devB.LinksCount != nil && *devB.LinksCount > 0
	if !bothHaveLinks {
		return false
	}
	return (devA.LinksActiveCount != nil && *devA.LinksActiveCount == 0) ||
		(devB.LinksActiveCount != nil && *devB.LinksActiveCount == 0)
}

func cloneUint32Ptr(in *uint32) *uint32 {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}
